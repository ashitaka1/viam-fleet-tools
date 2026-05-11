// Package stress implements the avery:fleet-tools:stress generic service —
// a Viam-side translation of the standalone stress-test orchestrator. It
// drives stress-ng through labeled phases (baseline, cpu, memory, io, mixed,
// ramp, soak, cooldown) on demand via DoCommand verbs and exposes the
// resulting timeline (RFC3339 phase windows + bogo-ops counters) so it can be
// joined against `workload` sensor captures downstream.
package stress

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"sync"
	"time"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/generic"
)

var Model = resource.NewModel("avery", "fleet-tools", "stress")

const (
	defaultWorkers          = 4
	defaultMemoryBytes      = 256 * 1024 * 1024
	defaultBaselineDuration = 15.0
	defaultCooldownDuration = 60.0
	defaultPhaseDuration    = 30.0
	defaultRampSteps        = 4
	defaultRampStepDuration = 15.0
	defaultSoakDuration     = 900.0
	defaultDurationScale    = 1.0
	defaultStressNG         = "stress-ng"
)

var phasesDefault = []string{"baseline", "cpu", "memory", "io", "mixed", "ramp", "cooldown"}
var phasesAll = append(append([]string{}, phasesDefault...), "soak")

type Config struct {
	Workers          int      `json:"workers,omitempty"`
	Memory           string   `json:"memory,omitempty"`
	Baseline         float64  `json:"baseline,omitempty"`
	Cooldown         float64  `json:"cooldown,omitempty"`
	CPUDuration      float64  `json:"cpu_duration,omitempty"`
	MemoryDuration   float64  `json:"memory_duration,omitempty"`
	IODuration       float64  `json:"io_duration,omitempty"`
	MixedDuration    float64  `json:"mixed_duration,omitempty"`
	RampSteps        int      `json:"ramp_steps,omitempty"`
	RampStepDuration float64  `json:"ramp_step_duration,omitempty"`
	SoakDuration     float64  `json:"soak_duration,omitempty"`
	DurationScale    float64  `json:"duration_scale,omitempty"`
	Phases           []string `json:"phases,omitempty"`
	TempDir          string   `json:"temp_dir,omitempty"`
	TimelinePath     string   `json:"timeline_path,omitempty"`
	StressNGPath     string   `json:"stress_ng_path,omitempty"`

	// Preset is the resource name of a preset-provider service (any service
	// that responds to DoCommand({"command": PresetCommand}) with a
	// stress.Config-shaped JSON payload). Preset values back-fill any field
	// not explicitly set in this config block; fields set here always win.
	Preset string `json:"preset,omitempty"`
}

// PresetCommand is the DoCommand verb a preset-provider service must
// respond to. The response is a JSON object whose keys match
// stress.Config json tags, plus a "name" field used for status reporting.
// Exported so external preset providers (in this repo or elsewhere) can
// reference the same constant.
const PresetCommand = "preset"

func (cfg *Config) Validate(path string) ([]string, []string, error) {
	if cfg.Workers < 0 {
		return nil, nil, fmt.Errorf("%s: workers must be >= 0", path)
	}
	if cfg.RampSteps < 0 {
		return nil, nil, fmt.Errorf("%s: ramp_steps must be >= 0", path)
	}
	durations := map[string]float64{
		"baseline":           cfg.Baseline,
		"cooldown":           cfg.Cooldown,
		"cpu_duration":       cfg.CPUDuration,
		"memory_duration":    cfg.MemoryDuration,
		"io_duration":        cfg.IODuration,
		"mixed_duration":     cfg.MixedDuration,
		"ramp_step_duration": cfg.RampStepDuration,
		"soak_duration":      cfg.SoakDuration,
		"duration_scale":     cfg.DurationScale,
	}
	for name, dur := range durations {
		if dur < 0 {
			return nil, nil, fmt.Errorf("%s: %s must be >= 0", path, name)
		}
	}
	if cfg.Memory != "" {
		if _, err := parseSize(cfg.Memory); err != nil {
			return nil, nil, fmt.Errorf("%s: memory: %w", path, err)
		}
	}
	if len(cfg.Phases) > 0 {
		if err := validatePhases(cfg.Phases); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	var deps []string
	if cfg.Preset != "" {
		deps = append(deps, cfg.Preset)
	}
	return deps, nil, nil
}

type Service struct {
	resource.Named

	logger logging.Logger

	mu           sync.Mutex
	cfg          *Config // operator config merged with preset values (operator wins)
	presetName   string  // empty unless a preset dep is bound
	stressNGPath string

	// Active run state. Non-nil run means a goroutine is executing phases.
	run *runState

	// Latest finished or in-progress timeline. Replaced when a new run starts.
	lastTimeline *RunRecord
}

func init() {
	resource.RegisterService(generic.API, Model,
		resource.Registration[resource.Resource, *Config]{
			Constructor: func(
				ctx context.Context,
				deps resource.Dependencies,
				raw resource.Config,
				logger logging.Logger,
			) (resource.Resource, error) {
				conf, err := resource.NativeConfig[*Config](raw)
				if err != nil {
					return nil, err
				}
				s := &Service{
					Named:  raw.ResourceName().AsNamed(),
					logger: logger,
				}
				if err := s.applyConfig(ctx, deps, conf); err != nil {
					return nil, err
				}
				return s, nil
			},
		},
	)
}

func (s *Service) Reconfigure(ctx context.Context, deps resource.Dependencies, raw resource.Config) error {
	conf, err := resource.NativeConfig[*Config](raw)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyConfig(ctx, deps, conf)
}

// applyConfig fetches the preset (if any), merges it under the operator
// config, and resolves the stress-ng binary path. Emits a single info-level
// capability line. Caller must hold s.mu (constructor invocation excepted —
// no other goroutine holds a reference yet).
func (s *Service) applyConfig(ctx context.Context, deps resource.Dependencies, conf *Config) error {
	presetCfg, presetName, err := s.fetchPreset(ctx, deps, conf.Preset)
	if err != nil {
		return err
	}
	s.cfg = mergeConfigs(presetCfg, conf)
	s.presetName = presetName

	bin := defaultStressNG
	if s.cfg.StressNGPath != "" {
		bin = s.cfg.StressNGPath
	}
	resolved, lookErr := exec.LookPath(bin)
	if lookErr != nil {
		s.stressNGPath = ""
		s.logger.Warnf("stress service ready: stress-ng=%q NOT FOUND on PATH; runs will fail until installed (apt/dnf/pacman install stress-ng)", bin)
		return nil
	}
	s.stressNGPath = resolved
	if presetName != "" {
		s.logger.Infof("stress service ready: stress-ng=%s preset=%s", resolved, presetName)
	} else {
		s.logger.Infof("stress service ready: stress-ng=%s", resolved)
	}
	return nil
}

// fetchPreset looks up the configured preset dep, calls its DoCommand to
// retrieve the params payload, and decodes it into a Config. Returns
// (nil, "", nil) when no preset is configured.
func (s *Service) fetchPreset(ctx context.Context, deps resource.Dependencies, name string) (*Config, string, error) {
	if name == "" {
		return nil, "", nil
	}
	dep, err := resource.FromDependencies[resource.Resource](deps, generic.Named(name))
	if err != nil {
		return nil, "", fmt.Errorf("preset dep %q not found: %w", name, err)
	}
	resp, err := dep.DoCommand(ctx, map[string]interface{}{"command": PresetCommand})
	if err != nil {
		return nil, "", fmt.Errorf("preset %q DoCommand failed: %w", name, err)
	}
	presetName, _ := resp["name"].(string)
	if presetName == "" {
		presetName = name
	}
	delete(resp, "name")
	buf, err := json.Marshal(resp)
	if err != nil {
		return nil, "", fmt.Errorf("preset %q marshal: %w", name, err)
	}
	cfg := &Config{}
	if err := json.Unmarshal(buf, cfg); err != nil {
		return nil, "", fmt.Errorf("preset %q decode: %w", name, err)
	}
	return cfg, presetName, nil
}

// mergeConfigs overlays operator-set fields on top of preset values. A
// "set" field is one whose Go zero-value is unlikely to be the operator's
// intent: non-zero numeric, non-empty string, non-nil slice. Same
// convention as the existing pickInt/pickFloat resolution chain.
func mergeConfigs(preset, operator *Config) *Config {
	if preset == nil {
		if operator == nil {
			return &Config{}
		}
		out := *operator
		return &out
	}
	out := *preset
	if operator == nil {
		return &out
	}
	if operator.Workers != 0 {
		out.Workers = operator.Workers
	}
	if operator.Memory != "" {
		out.Memory = operator.Memory
	}
	if operator.Baseline != 0 {
		out.Baseline = operator.Baseline
	}
	if operator.Cooldown != 0 {
		out.Cooldown = operator.Cooldown
	}
	if operator.CPUDuration != 0 {
		out.CPUDuration = operator.CPUDuration
	}
	if operator.MemoryDuration != 0 {
		out.MemoryDuration = operator.MemoryDuration
	}
	if operator.IODuration != 0 {
		out.IODuration = operator.IODuration
	}
	if operator.MixedDuration != 0 {
		out.MixedDuration = operator.MixedDuration
	}
	if operator.RampSteps != 0 {
		out.RampSteps = operator.RampSteps
	}
	if operator.RampStepDuration != 0 {
		out.RampStepDuration = operator.RampStepDuration
	}
	if operator.SoakDuration != 0 {
		out.SoakDuration = operator.SoakDuration
	}
	if operator.DurationScale != 0 {
		out.DurationScale = operator.DurationScale
	}
	if len(operator.Phases) > 0 {
		out.Phases = operator.Phases
	}
	if operator.TempDir != "" {
		out.TempDir = operator.TempDir
	}
	if operator.TimelinePath != "" {
		out.TimelinePath = operator.TimelinePath
	}
	if operator.StressNGPath != "" {
		out.StressNGPath = operator.StressNGPath
	}
	// Preset itself never merges — operator config decides whether a preset
	// is bound; chained-preset semantics aren't useful.
	out.Preset = operator.Preset
	return &out
}

func (s *Service) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	verb, _ := cmd["command"].(string)
	if verb == "" {
		return nil, fmt.Errorf("missing 'command' field; expected one of: start, stop, status, timeline")
	}
	switch verb {
	case "start":
		return s.handleStart(ctx, cmd)
	case "stop":
		return s.handleStop()
	case "status":
		return s.handleStatus(), nil
	case "timeline":
		return s.handleTimeline()
	default:
		return nil, fmt.Errorf("unknown command %q; expected one of: start, stop, status, timeline", verb)
	}
}

// resolveStartArgs merges DoCommand input over the configured defaults,
// falling back to the same baked-in defaults the Python CLI uses.
func (s *Service) resolveStartArgs(cmd map[string]interface{}) (*startArgs, error) {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	if cfg == nil {
		cfg = &Config{}
	}
	args := &startArgs{}

	args.workers = pickInt(cmd, "workers", cfg.Workers, defaultWorkers)

	memBytes := defaultMemoryBytes
	if cfg.Memory != "" {
		n, err := parseSize(cfg.Memory)
		if err != nil {
			return nil, err
		}
		memBytes = n
	}
	if v, ok := cmd["memory"]; ok {
		switch m := v.(type) {
		case string:
			n, err := parseSize(m)
			if err != nil {
				return nil, fmt.Errorf("memory: %w", err)
			}
			memBytes = n
		case float64:
			memBytes = int(m)
		case int:
			memBytes = m
		default:
			return nil, fmt.Errorf("memory: unsupported type %T", v)
		}
	}
	args.memoryBytes = memBytes

	args.baseline = pickFloat(cmd, "baseline", cfg.Baseline, defaultBaselineDuration)
	args.cooldown = pickFloat(cmd, "cooldown", cfg.Cooldown, defaultCooldownDuration)
	args.cpuDuration = pickFloat(cmd, "cpu_duration", cfg.CPUDuration, defaultPhaseDuration)
	args.memoryDuration = pickFloat(cmd, "memory_duration", cfg.MemoryDuration, defaultPhaseDuration)
	args.ioDuration = pickFloat(cmd, "io_duration", cfg.IODuration, defaultPhaseDuration)
	args.mixedDuration = pickFloat(cmd, "mixed_duration", cfg.MixedDuration, defaultPhaseDuration)
	args.rampSteps = pickInt(cmd, "ramp_steps", cfg.RampSteps, defaultRampSteps)
	args.rampStepDuration = pickFloat(cmd, "ramp_step_duration", cfg.RampStepDuration, defaultRampStepDuration)
	args.soakDuration = pickFloat(cmd, "soak_duration", cfg.SoakDuration, defaultSoakDuration)
	args.durationScale = pickFloat(cmd, "duration_scale", cfg.DurationScale, defaultDurationScale)

	args.phases = cfg.Phases
	if len(args.phases) == 0 {
		args.phases = phasesDefault
	}
	if v, ok := cmd["phases"]; ok {
		ps, err := coercePhases(v)
		if err != nil {
			return nil, err
		}
		args.phases = ps
	}
	if err := validatePhases(args.phases); err != nil {
		return nil, err
	}

	args.tempDir = pickString(cmd, "temp_dir", cfg.TempDir, "")
	args.timelinePath = pickString(cmd, "timeline_path", cfg.TimelinePath, "")
	args.dryRun = pickBool(cmd, "dry_run", false, false)

	if args.workers <= 0 {
		args.workers = defaultWorkers
	}
	if args.durationScale <= 0 {
		args.durationScale = defaultDurationScale
	}
	if args.rampSteps <= 0 {
		args.rampSteps = defaultRampSteps
	}
	return args, nil
}

// startArgs is the resolved per-run parameter set. Durations are pre-scale —
// scaling is applied at phase-execution time so the timeline params record
// the un-scaled requested duration alongside the scale factor.
type startArgs struct {
	workers          int
	memoryBytes      int
	baseline         float64
	cooldown         float64
	cpuDuration      float64
	memoryDuration   float64
	ioDuration       float64
	mixedDuration    float64
	rampSteps        int
	rampStepDuration float64
	soakDuration     float64
	durationScale    float64
	phases           []string
	tempDir          string
	timelinePath     string
	dryRun           bool
}

func validatePhases(phases []string) error {
	known := make(map[string]bool, len(phasesAll))
	for _, p := range phasesAll {
		known[p] = true
	}
	for _, p := range phases {
		if !known[p] {
			return fmt.Errorf("unknown phase %q; valid: %v", p, phasesAll)
		}
	}
	return nil
}

func coercePhases(v interface{}) ([]string, error) {
	switch x := v.(type) {
	case []string:
		return x, nil
	case []interface{}:
		out := make([]string, 0, len(x))
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("phases: element %v is not a string", e)
			}
			out = append(out, s)
		}
		return out, nil
	case string:
		return splitCSV(x), nil
	default:
		return nil, fmt.Errorf("phases: unsupported type %T", v)
	}
}

func splitCSV(s string) []string {
	out := []string{}
	cur := ""
	for _, r := range s {
		if r == ',' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		if r == ' ' || r == '\t' {
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func pickInt(cmd map[string]interface{}, key string, cfgVal, def int) int {
	if v, ok := cmd[key]; ok {
		switch n := v.(type) {
		case float64:
			return int(n)
		case int:
			return n
		case int64:
			return int(n)
		}
	}
	if cfgVal != 0 {
		return cfgVal
	}
	return def
}

func pickFloat(cmd map[string]interface{}, key string, cfgVal, def float64) float64 {
	if v, ok := cmd[key]; ok {
		switch n := v.(type) {
		case float64:
			return n
		case int:
			return float64(n)
		case int64:
			return float64(n)
		}
	}
	if cfgVal != 0 {
		return cfgVal
	}
	return def
}

func pickString(cmd map[string]interface{}, key, cfgVal, def string) string {
	if v, ok := cmd[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	if cfgVal != "" {
		return cfgVal
	}
	return def
}

func pickBool(cmd map[string]interface{}, key string, cfgVal, def bool) bool {
	if v, ok := cmd[key]; ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	if cfgVal {
		return cfgVal
	}
	return def
}

// Close cancels any in-flight run so the goroutine doesn't outlive the
// module process.
func (s *Service) Close(_ context.Context) error {
	s.mu.Lock()
	rs := s.run
	s.mu.Unlock()
	if rs != nil {
		rs.cancel()
		<-rs.done
	}
	return nil
}

// stressNGBinary returns the resolved binary path snapshotted at last
// Reconfigure. Empty string means stress-ng was not on PATH.
func (s *Service) stressNGBinary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stressNGPath
}

// touchPhase records the current phase for status reporting. Caller must
// not hold s.mu.
func (s *Service) touchPhase(name string, started time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run == nil {
		return
	}
	s.run.currentPhase = name
	s.run.phaseStarted = started
}
