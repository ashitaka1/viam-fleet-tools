package stress

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// PhaseRecord and RunRecord mirror the JSON shape of stress_test.py's
// timeline.json so downstream tooling (correlate.py / Mongo aggregations)
// works against runs from either source.
type PhaseRecord struct {
	Name        string                  `json:"name"`
	StartedAt   string                  `json:"started_at"`
	FinishedAt  string                  `json:"finished_at"`
	DurationS   float64                 `json:"duration_s"`
	Params      map[string]interface{}  `json:"params,omitempty"`
	StressNGCmd []string                `json:"stress_ng_cmd,omitempty"`
	BogoOps     map[string]BogoOpsEntry `json:"bogo_ops,omitempty"`
}

type BogoOpsEntry struct {
	BogoOps int     `json:"bogo_ops"`
	WallS   float64 `json:"wall_s"`
	UserS   float64 `json:"user_s"`
	SysS    float64 `json:"sys_s"`
}

type RunRecord struct {
	Host       string                 `json:"host"`
	Kernel     string                 `json:"kernel"`
	CPUCount   int                    `json:"cpu_count"`
	StartedAt  string                 `json:"started_at"`
	FinishedAt string                 `json:"finished_at"`
	Args       map[string]interface{} `json:"args"`
	Phases     []PhaseRecord          `json:"phases"`
}

// isoUTC matches stress_test.py's RFC3339 / ISO-8601 UTC formatting (with a
// trailing Z). Microsecond precision keeps the format identical so phase
// windows from either source drop straight into Mongo `$toDate` pipelines.
func isoUTC(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000Z")
}

var sizeRE = regexp.MustCompile(`^\s*(\d+(?:\.\d+)?)\s*([KMGTkmgt]?)\s*$`)

// parseSize accepts stress-ng-style sizes: 512M, 2G, 1024K, or plain bytes.
// Mirrors stress_test.py's parse_size so config files and DoCommand inputs
// share one syntax.
func parseSize(value string) (int, error) {
	m := sizeRE.FindStringSubmatch(value)
	if m == nil {
		return 0, fmt.Errorf("invalid size: %q", value)
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size: %q", value)
	}
	mult := map[string]int64{
		"":  1,
		"K": 1 << 10,
		"M": 1 << 20,
		"G": 1 << 30,
		"T": 1 << 40,
	}[strings.ToUpper(m[2])]
	return int(n * float64(mult)), nil
}

// stressNGTimeoutArg mirrors the Python helper: clamp to >= 1s so a small
// duration_scale never produces a "run forever" stress-ng invocation
// (stress-ng treats `--timeout 0` as infinite).
func stressNGTimeoutArg(durationS float64) string {
	d := int(durationS)
	if d < 1 {
		d = 1
	}
	return fmt.Sprintf("%ds", d)
}
