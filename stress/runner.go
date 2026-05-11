package stress

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// runState owns one in-flight run. The runner goroutine writes phaseRecords
// + currentPhase under s.mu, so callers reading status see partial-progress
// timelines too.
type runState struct {
	id           string
	args         *startArgs
	presetName   string // snapshotted at start so a Reconfigure mid-run can't rewrite history
	startedAt    time.Time
	currentPhase string
	phaseStarted time.Time
	cancel       context.CancelFunc
	done         chan struct{}
	phases       []PhaseRecord // appended as each phase finishes
	hostInfo     hostInfo
}

type hostInfo struct {
	host     string
	kernel   string
	cpuCount int
}

// handleStart kicks off a run. Single-flight: returns an error if another
// run is in progress.
func (s *Service) handleStart(_ context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	args, err := s.resolveStartArgs(cmd)
	if err != nil {
		return nil, err
	}

	bin := s.stressNGBinary()
	if !args.dryRun && bin == "" {
		return nil, fmt.Errorf("stress-ng not found on PATH; install it (apt/dnf/pacman install stress-ng) or set stress_ng_path in config")
	}

	tempDir, cleanup, err := resolveTempDir(args.tempDir)
	if err != nil {
		return nil, fmt.Errorf("temp_dir: %w", err)
	}

	s.mu.Lock()
	if s.run != nil {
		s.mu.Unlock()
		cleanup()
		return nil, fmt.Errorf("a run is already in progress (id=%s); call stop first", s.run.id)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	rs := &runState{
		id:         newRunID(),
		args:       args,
		presetName: s.presetName,
		startedAt:  time.Now(),
		cancel:     cancel,
		done:       make(chan struct{}),
		hostInfo:   resolveHostInfo(),
	}
	s.run = rs
	s.lastTimeline = nil
	s.mu.Unlock()

	if rs.presetName != "" {
		s.logger.Infof("stress run %s starting: preset=%s phases=%v workers=%d memory=%dB scale=%g",
			rs.id, rs.presetName, args.phases, args.workers, args.memoryBytes, args.durationScale)
	} else {
		s.logger.Infof("stress run %s starting: phases=%v workers=%d memory=%dB scale=%g",
			rs.id, args.phases, args.workers, args.memoryBytes, args.durationScale)
	}

	go s.executeRun(runCtx, rs, bin, tempDir, cleanup)

	out := map[string]interface{}{
		"run_id":     rs.id,
		"phases":     args.phases,
		"started_at": isoUTC(rs.startedAt),
	}
	if rs.presetName != "" {
		out["preset"] = rs.presetName
	}
	return out, nil
}

func (s *Service) handleStop() (map[string]interface{}, error) {
	s.mu.Lock()
	rs := s.run
	s.mu.Unlock()
	if rs == nil {
		return map[string]interface{}{"stopped": false, "reason": "no run in progress"}, nil
	}
	rs.cancel()
	s.logger.Infof("stress run %s stop requested", rs.id)
	return map[string]interface{}{"stopped": true, "run_id": rs.id}, nil
}

func (s *Service) handleStatus() map[string]interface{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run == nil {
		out := map[string]interface{}{"state": "idle"}
		if s.presetName != "" {
			out["preset"] = s.presetName
		}
		if s.lastTimeline != nil {
			out["last_run_finished_at"] = s.lastTimeline.FinishedAt
		}
		return out
	}
	out := map[string]interface{}{
		"state":           "running",
		"run_id":          s.run.id,
		"started_at":      isoUTC(s.run.startedAt),
		"phases":          s.run.args.phases,
		"phases_finished": len(s.run.phases),
	}
	if s.run.presetName != "" {
		out["preset"] = s.run.presetName
	}
	if s.run.currentPhase != "" {
		out["current_phase"] = s.run.currentPhase
		out["current_phase_started_at"] = isoUTC(s.run.phaseStarted)
		out["current_phase_elapsed_s"] = time.Since(s.run.phaseStarted).Seconds()
	}
	return out
}

func (s *Service) handleTimeline() (map[string]interface{}, error) {
	s.mu.Lock()
	tl := s.lastTimeline
	rs := s.run
	s.mu.Unlock()

	if tl == nil && rs == nil {
		return map[string]interface{}{"available": false}, nil
	}

	var rec *RunRecord
	if rs != nil {
		// Snapshot in-progress run so a partial timeline is observable.
		s.mu.Lock()
		phasesCopy := append([]PhaseRecord{}, rs.phases...)
		s.mu.Unlock()
		rec = &RunRecord{
			Host:       rs.hostInfo.host,
			Kernel:     rs.hostInfo.kernel,
			CPUCount:   rs.hostInfo.cpuCount,
			StartedAt:  isoUTC(rs.startedAt),
			FinishedAt: "", // empty until run finishes
			Args:       argsToMap(rs.args, rs.presetName),
			Phases:     phasesCopy,
		}
	} else {
		rec = tl
	}

	// Round-trip through JSON so the returned map matches timeline.json byte
	// for byte (PhaseRecord -> map[string]interface{} via json tags).
	buf, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	out := map[string]interface{}{}
	if err := json.Unmarshal(buf, &out); err != nil {
		return nil, err
	}
	out["available"] = true
	return out, nil
}

// executeRun is the run goroutine: walks phases sequentially, captures each
// PhaseRecord, finalizes the timeline, and (optionally) writes timeline.json
// to disk if cfg.TimelinePath is set.
func (s *Service) executeRun(ctx context.Context, rs *runState, bin, tempDir string, cleanup func()) {
	defer close(rs.done)
	defer cleanup()

	for _, phase := range rs.args.phases {
		if ctx.Err() != nil {
			break
		}
		started := time.Now()
		s.touchPhase(phase, started)

		rec := s.runPhase(ctx, rs, bin, tempDir, phase)

		s.mu.Lock()
		rs.phases = append(rs.phases, rec)
		s.mu.Unlock()

		s.logger.Debugf("stress run %s phase %s finished in %.1fs", rs.id, rec.Name, rec.DurationS)
	}

	finishedAt := time.Now()
	tl := &RunRecord{
		Host:       rs.hostInfo.host,
		Kernel:     rs.hostInfo.kernel,
		CPUCount:   rs.hostInfo.cpuCount,
		StartedAt:  isoUTC(rs.startedAt),
		FinishedAt: isoUTC(finishedAt),
		Args:       argsToMap(rs.args, rs.presetName),
		Phases:     rs.phases,
	}

	if rs.args.timelinePath != "" {
		if err := writeTimeline(rs.args.timelinePath, tl); err != nil {
			s.logger.Warnf("stress run %s: timeline write failed: %v", rs.id, err)
		}
	}

	s.mu.Lock()
	s.lastTimeline = tl
	s.run = nil
	s.mu.Unlock()

	s.logger.Infof("stress run %s done: %d phases over %.1fs",
		rs.id, len(tl.Phases), finishedAt.Sub(rs.startedAt).Seconds())
}

// runPhase dispatches to the right phase function. Defended against
// implementation panics so a buggy phase can't crash the module process.
func (s *Service) runPhase(ctx context.Context, rs *runState, bin, tempDir, phase string) (rec PhaseRecord) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.Errorf("stress run %s phase %s panic: %v", rs.id, phase, r)
			rec = failedPhaseRecord(phase, fmt.Errorf("panic: %v", r))
		}
	}()

	a := rs.args
	scale := a.durationScale

	switch phase {
	case "baseline":
		return idlePhase(ctx, "baseline", a.baseline*scale)
	case "cooldown":
		return idlePhase(ctx, "cooldown", a.cooldown*scale)
	case "cpu":
		return cpuPhase(ctx, bin, a.workers, a.cpuDuration*scale, a.dryRun)
	case "memory":
		return memoryPhase(ctx, bin, a.workers, a.memoryBytes, a.memoryDuration*scale, a.dryRun)
	case "io":
		ioWorkers := a.workers / 2
		if ioWorkers < 1 {
			ioWorkers = 1
		}
		return ioPhase(ctx, bin, ioWorkers, tempDir, a.ioDuration*scale, a.dryRun)
	case "mixed":
		return mixedPhase(ctx, bin, a.workers, a.memoryBytes, tempDir, a.mixedDuration*scale, a.dryRun)
	case "ramp":
		return rampPhase(ctx, bin, a.workers, a.rampSteps, a.rampStepDuration*scale, a.dryRun)
	case "soak":
		return soakPhase(ctx, bin, a.workers, a.memoryBytes, tempDir, a.soakDuration*scale, a.dryRun)
	default:
		return failedPhaseRecord(phase, fmt.Errorf("unknown phase"))
	}
}

func newRunID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fall back to a coarse timestamp; collision risk is fine for a
		// purely informational ID.
		return fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	return "run-" + hex.EncodeToString(b[:])
}

func resolveHostInfo() hostInfo {
	host, _ := os.Hostname()
	return hostInfo{
		host:     host,
		kernel:   detectKernel(),
		cpuCount: runtime.NumCPU(),
	}
}

func resolveTempDir(configured string) (string, func(), error) {
	if configured != "" {
		if err := os.MkdirAll(configured, 0o755); err != nil {
			return "", func() {}, err
		}
		return configured, func() {}, nil
	}
	dir, err := os.MkdirTemp("", "stress-test-io-")
	if err != nil {
		return "", func() {}, err
	}
	return dir, func() { _ = os.RemoveAll(dir) }, nil
}

func argsToMap(a *startArgs, presetName string) map[string]interface{} {
	out := map[string]interface{}{
		"workers":            a.workers,
		"memory":             a.memoryBytes,
		"baseline":           a.baseline,
		"cooldown":           a.cooldown,
		"cpu_duration":       a.cpuDuration,
		"memory_duration":    a.memoryDuration,
		"io_duration":        a.ioDuration,
		"mixed_duration":     a.mixedDuration,
		"ramp_steps":         a.rampSteps,
		"ramp_step_duration": a.rampStepDuration,
		"soak_duration":      a.soakDuration,
		"duration_scale":     a.durationScale,
		"phases":             a.phases,
		"temp_dir":           a.tempDir,
		"timeline":           a.timelinePath,
		"dry_run":            a.dryRun,
	}
	if presetName != "" {
		out["preset"] = presetName
	}
	return out
}

func writeTimeline(path string, tl *RunRecord) error {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	buf, err := json.MarshalIndent(tl, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, buf, 0o644)
}

// detectKernel reads /proc/sys/kernel/osrelease (Linux) and falls back to
// runtime.GOOS so the timeline still has a kernel field on non-Linux dev
// machines.
func detectKernel() string {
	if data, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		s := string(data)
		// Trim trailing whitespace.
		for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r' || s[len(s)-1] == ' ') {
			s = s[:len(s)-1]
		}
		return s
	}
	return runtime.GOOS
}

// Wait blocks until the active run completes; intended for tests.
func (s *Service) Wait() {
	s.mu.Lock()
	rs := s.run
	s.mu.Unlock()
	if rs == nil {
		return
	}
	<-rs.done
}
