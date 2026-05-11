package stress

import (
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// stress-ng emits a YAML-ish summary on stderr with --metrics-brief, e.g.
//
//	stress-ng: info:  [12345] cpu              12345     30.01 0.10 0.05 ...
//
// We capture the bogo-ops counts so each PhaseRecord can show "load actually
// landed". Regex must match the Python orchestrator's so timelines from
// either source render identically.
var bogoRE = regexp.MustCompile(
	`^stress-ng:\s+\w+:\s+\[\d+\]\s+(\S+)\s+(\d+)\s+` +
		`(\d+\.\d+)\s+(\d+\.\d+)\s+(\d+\.\d+)\s+` +
		`(\S+)\s+(\S+)`,
)

func parseBogoOps(stderr string) map[string]BogoOpsEntry {
	out := map[string]BogoOpsEntry{}
	for _, line := range strings.Split(stderr, "\n") {
		m := bogoRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		bogo, _ := strconv.Atoi(m[2])
		wall, _ := strconv.ParseFloat(m[3], 64)
		user, _ := strconv.ParseFloat(m[4], 64)
		sys, _ := strconv.ParseFloat(m[5], 64)
		out[m[1]] = BogoOpsEntry{
			BogoOps: bogo,
			WallS:   wall,
			UserS:   user,
			SysS:    sys,
		}
	}
	return out
}

// runStressNG runs the binary synchronously (it self-terminates via its own
// --timeout flag) and returns its exit code and stderr text. ctx cancellation
// kills the process so DoCommand("stop") interrupts mid-phase.
func runStressNG(ctx context.Context, cmd []string, dryRun bool) (int, string, error) {
	if dryRun {
		return 0, "", nil
	}
	if len(cmd) == 0 {
		return 0, "", errors.New("empty stress-ng command")
	}
	c := exec.CommandContext(ctx, cmd[0], cmd[1:]...)
	stderr := &strings.Builder{}
	c.Stderr = stderr
	err := c.Run()
	rc := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			rc = ee.ExitCode()
			err = nil
		}
	}
	return rc, stderr.String(), err
}
