package stress

import (
	"context"
	"fmt"
	"strconv"
	"time"
)

// idlePhase is used for both `baseline` and `cooldown`: a clean before/after
// window for the workload sensor. Sleeps in 1s ticks so cancellation is
// responsive.
func idlePhase(ctx context.Context, name string, durationS float64) PhaseRecord {
	start := time.Now()
	deadline := start.Add(time.Duration(durationS * float64(time.Second)))
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		tick := remaining
		if tick > time.Second {
			tick = time.Second
		}
		select {
		case <-time.After(tick):
		case <-ctx.Done():
			end := time.Now()
			return PhaseRecord{
				Name:       name,
				StartedAt:  isoUTC(start),
				FinishedAt: isoUTC(end),
				DurationS:  end.Sub(start).Seconds(),
				Params: map[string]interface{}{
					"type":      "idle",
					"cancelled": true,
				},
			}
		}
	}
	end := time.Now()
	return PhaseRecord{
		Name:       name,
		StartedAt:  isoUTC(start),
		FinishedAt: isoUTC(end),
		DurationS:  end.Sub(start).Seconds(),
		Params:     map[string]interface{}{"type": "idle"},
	}
}

func cpuPhase(ctx context.Context, bin string, workers int, durationS float64, dryRun bool) PhaseRecord {
	cmd := []string{
		bin,
		"--cpu", strconv.Itoa(workers),
		"--cpu-method", "matrixprod",
		"--metrics-brief",
		"--timeout", stressNGTimeoutArg(durationS),
	}
	start := time.Now()
	rc, stderr, _ := runStressNG(ctx, cmd, dryRun)
	end := time.Now()
	return PhaseRecord{
		Name:       "cpu",
		StartedAt:  isoUTC(start),
		FinishedAt: isoUTC(end),
		DurationS:  end.Sub(start).Seconds(),
		Params: map[string]interface{}{
			"workers": workers,
			"method":  "matrixprod",
			"rc":      rc,
		},
		StressNGCmd: cmd,
		BogoOps:     parseBogoOps(stderr),
	}
}

func memoryPhase(ctx context.Context, bin string, workers, bytesPerWorker int, durationS float64, dryRun bool) PhaseRecord {
	cmd := []string{
		bin,
		"--vm", strconv.Itoa(workers),
		"--vm-bytes", strconv.Itoa(bytesPerWorker),
		"--vm-method", "all",
		"--metrics-brief",
		"--timeout", stressNGTimeoutArg(durationS),
	}
	start := time.Now()
	rc, stderr, _ := runStressNG(ctx, cmd, dryRun)
	end := time.Now()
	return PhaseRecord{
		Name:       "memory",
		StartedAt:  isoUTC(start),
		FinishedAt: isoUTC(end),
		DurationS:  end.Sub(start).Seconds(),
		Params: map[string]interface{}{
			"workers":          workers,
			"bytes_per_worker": bytesPerWorker,
			"rc":               rc,
		},
		StressNGCmd: cmd,
		BogoOps:     parseBogoOps(stderr),
	}
}

func ioPhase(ctx context.Context, bin string, workers int, tempDir string, durationS float64, dryRun bool) PhaseRecord {
	cmd := []string{
		bin,
		"--iomix", strconv.Itoa(workers),
		"--temp-path", tempDir,
		"--metrics-brief",
		"--timeout", stressNGTimeoutArg(durationS),
	}
	start := time.Now()
	rc, stderr, _ := runStressNG(ctx, cmd, dryRun)
	end := time.Now()
	return PhaseRecord{
		Name:       "io",
		StartedAt:  isoUTC(start),
		FinishedAt: isoUTC(end),
		DurationS:  end.Sub(start).Seconds(),
		Params: map[string]interface{}{
			"workers":  workers,
			"temp_dir": tempDir,
			"rc":       rc,
		},
		StressNGCmd: cmd,
		BogoOps:     parseBogoOps(stderr),
	}
}

func mixedPhase(ctx context.Context, bin string, workers, bytesPerWorker int, tempDir string, durationS float64, dryRun bool) PhaseRecord {
	half := workers / 2
	if half < 1 {
		half = 1
	}
	ioWorkers := half / 2
	if ioWorkers < 1 {
		ioWorkers = 1
	}
	cmd := []string{
		bin,
		"--cpu", strconv.Itoa(half),
		"--cpu-method", "matrixprod",
		"--vm", strconv.Itoa(half),
		"--vm-bytes", strconv.Itoa(bytesPerWorker),
		"--iomix", strconv.Itoa(ioWorkers),
		"--temp-path", tempDir,
		"--metrics-brief",
		"--timeout", stressNGTimeoutArg(durationS),
	}
	start := time.Now()
	rc, stderr, _ := runStressNG(ctx, cmd, dryRun)
	end := time.Now()
	return PhaseRecord{
		Name:       "mixed",
		StartedAt:  isoUTC(start),
		FinishedAt: isoUTC(end),
		DurationS:  end.Sub(start).Seconds(),
		Params: map[string]interface{}{
			"cpu_workers":      half,
			"vm_workers":       half,
			"io_workers":       ioWorkers,
			"bytes_per_worker": bytesPerWorker,
			"rc":               rc,
		},
		StressNGCmd: cmd,
		BogoOps:     parseBogoOps(stderr),
	}
}

// soakPhase mirrors stress_test.py's soak_phase: full cores on cpu, half on
// vm (so a long run won't OOM memory-tight hosts), quarter on iomix.
func soakPhase(ctx context.Context, bin string, workers, bytesPerWorker int, tempDir string, durationS float64, dryRun bool) PhaseRecord {
	cpuW := workers
	vmW := workers / 2
	if vmW < 1 {
		vmW = 1
	}
	ioW := workers / 4
	if ioW < 1 {
		ioW = 1
	}
	cmd := []string{
		bin,
		"--cpu", strconv.Itoa(cpuW),
		"--cpu-method", "matrixprod",
		"--vm", strconv.Itoa(vmW),
		"--vm-bytes", strconv.Itoa(bytesPerWorker),
		"--vm-method", "all",
		"--iomix", strconv.Itoa(ioW),
		"--temp-path", tempDir,
		"--metrics-brief",
		"--timeout", stressNGTimeoutArg(durationS),
	}
	start := time.Now()
	rc, stderr, _ := runStressNG(ctx, cmd, dryRun)
	end := time.Now()
	return PhaseRecord{
		Name:       "soak",
		StartedAt:  isoUTC(start),
		FinishedAt: isoUTC(end),
		DurationS:  end.Sub(start).Seconds(),
		Params: map[string]interface{}{
			"cpu_workers":      cpuW,
			"vm_workers":       vmW,
			"io_workers":       ioW,
			"bytes_per_worker": bytesPerWorker,
			"rc":               rc,
		},
		StressNGCmd: cmd,
		BogoOps:     parseBogoOps(stderr),
	}
}

// rampLevels computes the worker-count series for the ramp phase: linear
// 1 → max in `steps` increments, deduplicated, with `max` always the final
// element. Mirrors stress_test.py's logic so a Go run produces the same
// shape as a Python run with the same args.
func rampLevels(maxWorkers, steps int) []int {
	if steps < 1 {
		steps = 1
	}
	if maxWorkers < 1 {
		maxWorkers = 1
	}
	seen := make(map[int]bool, steps)
	out := []int{}
	div := steps - 1
	if div < 1 {
		div = 1
	}
	for i := 0; i < steps; i++ {
		// match Python's round-half-to-even via math.Round semantics is
		// not necessary here — at 1 step we get 1, at N steps we get max
		// at i = steps-1, and the middle samples land on the nearest int.
		v := 1 + float64(maxWorkers-1)*float64(i)/float64(div)
		level := int(v + 0.5)
		if level < 1 {
			level = 1
		}
		if !seen[level] {
			seen[level] = true
			out = append(out, level)
		}
	}
	// Sort ascending. Levels are produced in increasing order already, but
	// dedup may have dropped the final max; re-append if missing.
	if len(out) == 0 || out[len(out)-1] != maxWorkers {
		out = append(out, maxWorkers)
	}
	return out
}

func rampPhase(ctx context.Context, bin string, maxWorkers, steps int, stepDurationS float64, dryRun bool) PhaseRecord {
	outerStart := time.Now()
	stepRecords := []map[string]interface{}{}
	aggregate := map[string]BogoOpsEntry{}
	finalRC := 0

	for _, level := range rampLevels(maxWorkers, steps) {
		cmd := []string{
			bin,
			"--cpu", strconv.Itoa(level),
			"--cpu-method", "matrixprod",
			"--metrics-brief",
			"--timeout", stressNGTimeoutArg(stepDurationS),
		}
		s := time.Now()
		rc, stderr, _ := runStressNG(ctx, cmd, dryRun)
		e := time.Now()
		for k, v := range parseBogoOps(stderr) {
			agg := aggregate[k]
			agg.BogoOps += v.BogoOps
			agg.WallS += v.WallS
			agg.UserS += v.UserS
			agg.SysS += v.SysS
			aggregate[k] = agg
		}
		stepRecords = append(stepRecords, map[string]interface{}{
			"workers":     level,
			"started_at":  isoUTC(s),
			"finished_at": isoUTC(e),
			"rc":          rc,
		})
		if finalRC == 0 {
			finalRC = rc
		}
		if ctx.Err() != nil {
			break
		}
	}

	outerEnd := time.Now()
	return PhaseRecord{
		Name:       "ramp",
		StartedAt:  isoUTC(outerStart),
		FinishedAt: isoUTC(outerEnd),
		DurationS:  outerEnd.Sub(outerStart).Seconds(),
		Params: map[string]interface{}{
			"max_workers": maxWorkers,
			"steps":       stepRecords,
			"method":      "matrixprod",
			"rc":          finalRC,
		},
		BogoOps: aggregate,
	}
}

// failedPhaseRecord captures a phase that aborted before stress-ng could run
// (e.g. temp-dir setup failed). Mirrors stress_test.py's failure record so
// the timeline shape is consistent.
func failedPhaseRecord(name string, err error) PhaseRecord {
	now := isoUTC(time.Now())
	return PhaseRecord{
		Name:       name,
		StartedAt:  now,
		FinishedAt: now,
		DurationS:  0,
		Params: map[string]interface{}{
			"error": fmt.Sprintf("%v", err),
		},
	}
}
