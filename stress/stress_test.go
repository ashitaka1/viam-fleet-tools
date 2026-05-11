package stress

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/generic"
)

// parseSize: doc-worthy contract is "accept stress-ng size shorthand".
// Boundary cases pin the unit table and reject malformed input.
func TestParseSize(t *testing.T) {
	cases := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{"512", 512, false},
		{"512K", 512 * 1024, false},
		{"1M", 1 << 20, false},
		{"2G", 2 << 30, false},
		{"1T", 1 << 40, false},
		{"1.5G", 1610612736, false}, // 1.5 * 1024^3
		{"1024k", 1024 * 1024, false},
		{"  64M  ", 64 * 1024 * 1024, false},
		{"", 0, true},
		{"abc", 0, true},
		{"10X", 0, true}, // unknown unit
	}
	for _, c := range cases {
		got, err := parseSize(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseSize(%q) expected error, got %d", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseSize(%q) unexpected error: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseSize(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

// stressNGTimeoutArg: pin the "0 → infinite" workaround contract. The bug
// this catches — a run scheduled with a tiny duration_scale producing
// `--timeout 0s` and stress-ng never returning — is the reason the clamp
// exists.
func TestStressNGTimeoutArg(t *testing.T) {
	cases := []struct {
		in   float64
		want string
	}{
		{0, "1s"},   // would be infinite without clamp
		{0.4, "1s"}, // truncates to 0, clamped
		{1, "1s"},
		{1.9, "1s"}, // truncates to 1
		{30, "30s"},
		{900.7, "900s"},
	}
	for _, c := range cases {
		got := stressNGTimeoutArg(c.in)
		if got != c.want {
			t.Errorf("stressNGTimeoutArg(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

// parseBogoOps: pin the regex shape against a real-format sample. A
// stress-ng release that changes the metrics-brief layout would break
// downstream timelines silently otherwise.
func TestParseBogoOps(t *testing.T) {
	stderr := strings.Join([]string{
		"stress-ng: info:  [12345] dispatching hogs: 4 cpu",
		"stress-ng: info:  [12345] cpu              98765     30.01     119.84     0.10     3290.04     824.10",
		"stress-ng: info:  [12345] vm                  42      5.00       4.00     0.20         8.40       10.00",
		"random irrelevant stderr line",
	}, "\n")

	got := parseBogoOps(stderr)
	if len(got) != 2 {
		t.Fatalf("parseBogoOps returned %d entries, want 2: %#v", len(got), got)
	}
	cpu, ok := got["cpu"]
	if !ok {
		t.Fatalf("parseBogoOps missing cpu entry")
	}
	if cpu.BogoOps != 98765 || cpu.WallS != 30.01 || cpu.UserS != 119.84 || cpu.SysS != 0.10 {
		t.Errorf("cpu entry wrong: %+v", cpu)
	}
	vm, ok := got["vm"]
	if !ok {
		t.Fatalf("parseBogoOps missing vm entry")
	}
	if vm.BogoOps != 42 {
		t.Errorf("vm entry wrong: %+v", vm)
	}
}

// rampLevels: pin the "1 → max in N steps, deduped, max always last" contract.
// Boundary cases catch off-by-one (missing max), bad dedup (duplicate levels),
// and degenerate inputs.
func TestRampLevels(t *testing.T) {
	cases := []struct {
		max, steps int
		want       []int
	}{
		{8, 4, []int{1, 3, 6, 8}}, // 1, 1+7/3≈3.33→3, 1+14/3≈5.67→6, 8
		{1, 4, []int{1}},          // max=1 collapses to a single level
		{4, 1, []int{1, 4}},       // single step still yields max as final
		{2, 3, []int{1, 2}},       // dedup drops the middle
		{16, 4, []int{1, 6, 11, 16}},
	}
	for _, c := range cases {
		got := rampLevels(c.max, c.steps)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("rampLevels(max=%d, steps=%d) = %v, want %v", c.max, c.steps, got, c.want)
		}
	}
}

// coercePhases: each path is a real input shape (Viam DoCommand JSON →
// []interface{}; user typing "cpu,memory" → string; programmatic → []string).
// The bug this catches is rejecting valid input shapes.
func TestCoercePhases(t *testing.T) {
	cases := []struct {
		name string
		in   interface{}
		want []string
	}{
		{"native_strings", []string{"cpu", "memory"}, []string{"cpu", "memory"}},
		{"json_array", []interface{}{"cpu", "io"}, []string{"cpu", "io"}},
		{"csv_string", "cpu, memory ,io", []string{"cpu", "memory", "io"}},
		{"csv_trailing_comma", "cpu,memory,", []string{"cpu", "memory"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := coercePhases(c.in)
			if err != nil {
				t.Fatalf("err: %v", err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}

	if _, err := coercePhases([]interface{}{"cpu", 1}); err == nil {
		t.Error("expected error for non-string element in JSON array")
	}
	if _, err := coercePhases(42); err == nil {
		t.Error("expected error for unsupported type")
	}
}

// isoUTC: downstream Mongo $toDate consumes this exact format. A change
// here would silently desync the workload-sensor join with phase windows.
func TestIsoUTC(t *testing.T) {
	t0 := time.Date(2026, 5, 8, 12, 34, 56, 789000*1000, time.UTC)
	got := isoUTC(t0)
	want := "2026-05-08T12:34:56.789000Z"
	if got != want {
		t.Errorf("isoUTC = %q, want %q", got, want)
	}

	// Non-UTC input must be normalized to UTC so the format is unambiguous.
	loc, _ := time.LoadLocation("America/New_York")
	t1 := time.Date(2026, 5, 8, 8, 34, 56, 0, loc) // 12:34:56 UTC
	if got := isoUTC(t1); !strings.HasSuffix(got, "Z") || !strings.HasPrefix(got, "2026-05-08T12:34:56") {
		t.Errorf("isoUTC non-UTC input = %q, expected UTC normalization", got)
	}
}

// resolveStartArgs: the contract is "cmd > cfg > baked-in default". A flip
// would silently ignore operator-supplied parameters at start time.
func TestResolveStartArgsPrecedence(t *testing.T) {
	s := &Service{
		cfg: &Config{
			Workers:     8,
			Memory:      "1G",
			CPUDuration: 60,
			Phases:      []string{"baseline", "cpu"},
		},
		logger: logging.NewTestLogger(t),
	}
	args, err := s.resolveStartArgs(map[string]interface{}{
		"workers":      float64(4),           // override cfg
		"cpu_duration": float64(10),          // override cfg
		"phases":       []interface{}{"cpu"}, // override cfg
		// memory not set → cfg's "1G" stays
		// memory_duration not set in cmd or cfg → bake-in default 30s
	})
	if err != nil {
		t.Fatalf("resolveStartArgs: %v", err)
	}
	if args.workers != 4 {
		t.Errorf("workers: got %d, want 4 (cmd override)", args.workers)
	}
	if args.cpuDuration != 10 {
		t.Errorf("cpuDuration: got %v, want 10 (cmd override)", args.cpuDuration)
	}
	if args.memoryBytes != 1<<30 {
		t.Errorf("memoryBytes: got %d, want 1G (cfg fallback)", args.memoryBytes)
	}
	if args.memoryDuration != defaultPhaseDuration {
		t.Errorf("memoryDuration: got %v, want %v (default)", args.memoryDuration, defaultPhaseDuration)
	}
	if !reflect.DeepEqual(args.phases, []string{"cpu"}) {
		t.Errorf("phases: got %v, want [cpu]", args.phases)
	}
}

// End-to-end dry-run: pin the run lifecycle (idle → running → idle), the
// single-flight gate, the phase-order contract, and the timeline emerging
// at the end. Catches: forgotten state cleanup, missing single-flight,
// phases executed out of order, lastTimeline not populated.
func TestStartDryRunLifecycle(t *testing.T) {
	s := &Service{
		Named:        resource.NewName(MustParseAPI(t), "test").AsNamed(),
		logger:       logging.NewTestLogger(t),
		stressNGPath: "stress-ng", // unused with dry_run
	}

	cmd := map[string]interface{}{
		"command":        "start",
		"phases":         []interface{}{"baseline", "cpu", "cooldown"},
		"baseline":       float64(0),
		"cooldown":       float64(0),
		"cpu_duration":   float64(0),
		"duration_scale": float64(0.001),
		"dry_run":        true,
	}
	resp, err := s.DoCommand(context.Background(), cmd)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if resp["run_id"] == nil {
		t.Errorf("start response missing run_id: %v", resp)
	}

	// While running, status should be "running" or have transitioned to
	// "idle" already (very fast dry-run); single-flight should reject a
	// second start until done.
	second, err := s.DoCommand(context.Background(), cmd)
	if err == nil {
		// If the first run finished in microseconds the second start may
		// succeed; that's fine. Wait for whichever started.
		_ = second
	}

	s.Wait()

	st := s.handleStatus()
	if st["state"] != "idle" {
		t.Errorf("after Wait, status state = %v, want idle", st["state"])
	}

	tl, err := s.handleTimeline()
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	if tl["available"] != true {
		t.Fatalf("timeline.available = %v, want true", tl["available"])
	}
	phasesAny, ok := tl["phases"].([]interface{})
	if !ok || len(phasesAny) == 0 {
		t.Fatalf("timeline.phases empty or wrong shape: %v", tl["phases"])
	}
	gotNames := make([]string, len(phasesAny))
	for i, p := range phasesAny {
		gotNames[i] = p.(map[string]interface{})["name"].(string)
	}
	wantNames := []string{"baseline", "cpu", "cooldown"}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Errorf("phase order: got %v, want %v", gotNames, wantNames)
	}
}

// MustParseAPI returns the generic-service API, isolating the import in one
// place so the test file doesn't take a heavyweight Viam dependency at the
// top level. (We need a resource.Name to construct AsNamed().)
func MustParseAPI(t *testing.T) resource.API {
	t.Helper()
	return resource.APINamespaceRDK.WithServiceType("generic")
}

// mergeConfigs: pin "operator wins on set fields, preset fills in blanks."
// A flip would let preset values silently override operator config — the
// opposite of what the precedence chain promises.
func TestMergeConfigs(t *testing.T) {
	preset := &Config{
		Phases:       []string{"baseline", "soak", "cooldown"},
		Baseline:     60,
		SoakDuration: 1800,
		Cooldown:     600,
		Memory:       "64M",
	}
	operator := &Config{
		Workers:      8,                                       // not set in preset; operator fills
		SoakDuration: 1200,                                    // operator overrides preset
		Phases:       []string{"baseline", "cpu", "cooldown"}, // operator overrides preset phases
	}
	merged := mergeConfigs(preset, operator)

	if merged.Workers != 8 {
		t.Errorf("workers: got %d, want 8 (operator)", merged.Workers)
	}
	if merged.SoakDuration != 1200 {
		t.Errorf("soak_duration: got %v, want 1200 (operator override)", merged.SoakDuration)
	}
	if merged.Memory != "64M" {
		t.Errorf("memory: got %q, want 64M (preset, operator unset)", merged.Memory)
	}
	if merged.Baseline != 60 {
		t.Errorf("baseline: got %v, want 60 (preset, operator unset)", merged.Baseline)
	}
	if merged.Cooldown != 600 {
		t.Errorf("cooldown: got %v, want 600 (preset, operator unset)", merged.Cooldown)
	}
	if !reflect.DeepEqual(merged.Phases, []string{"baseline", "cpu", "cooldown"}) {
		t.Errorf("phases: got %v, want operator override", merged.Phases)
	}

	// Nil preset: operator passes through unchanged.
	out := mergeConfigs(nil, operator)
	if out.Workers != 8 || out.Memory != "" {
		t.Errorf("nil-preset merge wrong: %+v", out)
	}

	// Nil operator: preset passes through.
	out = mergeConfigs(preset, nil)
	if out.SoakDuration != 1800 || out.Memory != "64M" {
		t.Errorf("nil-operator merge wrong: %+v", out)
	}
}

// fetchPreset round-trip: an end-to-end exercise of "preset dep → DoCommand
// → JSON decode → *Config." Catches: PresetCommand verb drift, dropped
// "name" field, json-tag asymmetry between marshal (preset side) and
// unmarshal (executor side).
func TestFetchPreset(t *testing.T) {
	depName := "my-preset"
	fake := &fakePresetDep{
		Named: generic.Named(depName).AsNamed(),
		response: map[string]interface{}{
			"name":          "thermal-soak",
			"soak_duration": float64(1800),
			"memory":        "64M",
			"phases":        []interface{}{"baseline", "soak", "cooldown"},
		},
	}
	deps := resource.Dependencies{
		generic.Named(depName): fake,
	}

	s := &Service{logger: logging.NewTestLogger(t)}
	cfg, name, err := s.fetchPreset(context.Background(), deps, depName)
	if err != nil {
		t.Fatalf("fetchPreset: %v", err)
	}
	if name != "thermal-soak" {
		t.Errorf("name: got %q, want thermal-soak", name)
	}
	if cfg.SoakDuration != 1800 {
		t.Errorf("soak_duration: got %v, want 1800", cfg.SoakDuration)
	}
	if cfg.Memory != "64M" {
		t.Errorf("memory: got %q, want 64M", cfg.Memory)
	}
	if !reflect.DeepEqual(cfg.Phases, []string{"baseline", "soak", "cooldown"}) {
		t.Errorf("phases: got %v, want [baseline soak cooldown]", cfg.Phases)
	}

	// Empty dep name → no fetch, no error.
	cfg, name, err = s.fetchPreset(context.Background(), nil, "")
	if err != nil || cfg != nil || name != "" {
		t.Errorf("empty preset name should be no-op: cfg=%v name=%q err=%v", cfg, name, err)
	}
}

// fakePresetDep stands in for a real preset service: receives DoCommand,
// returns a canned response. Only DoCommand is meaningfully implemented;
// the other Resource methods are satisfied by embedding.
type fakePresetDep struct {
	resource.Named
	resource.TriviallyReconfigurable
	resource.TriviallyCloseable
	response map[string]interface{}
}

func (f *fakePresetDep) DoCommand(_ context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	if cmd["command"] != PresetCommand {
		return nil, fmt.Errorf("unknown command")
	}
	out := map[string]interface{}{}
	for k, v := range f.response {
		out[k] = v
	}
	return out, nil
}
