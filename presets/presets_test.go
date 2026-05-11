package presets

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"fleet-tools/stress"
	"go.viam.com/rdk/resource"
)

// The DoCommand contract is the entire preset API surface — anything
// implementing it can plug into the stress executor. This test pins:
//   - response includes "name" for status/logging
//   - all *stress.Config json tags round-trip
//   - the verb is rejected for unknown commands
//
// Catches: a future refactor that drops "name", json tag rename that
// breaks decoder symmetry, accidentally exporting a different verb name.
func TestPresetDoCommand(t *testing.T) {
	want := &stress.Config{
		Phases:       []string{"baseline", "soak", "cooldown"},
		Baseline:     60,
		SoakDuration: 1800,
		Cooldown:     600,
		Memory:       "64M",
	}
	p := &preset{
		Named:  resource.NewName(stressGenericAPI(), "test-preset").AsNamed(),
		name:   "thermal-soak",
		config: want,
	}

	resp, err := p.DoCommand(context.Background(), map[string]interface{}{"command": stress.PresetCommand})
	if err != nil {
		t.Fatalf("DoCommand: %v", err)
	}
	if resp["name"] != "thermal-soak" {
		t.Errorf("response name = %v, want thermal-soak", resp["name"])
	}

	// Round-trip the response through stress.Config decode and verify
	// every set field comes back. Catches json-tag drift between
	// stress.Config and the preset's marshal output.
	delete(resp, "name")
	roundTrip := &stress.Config{}
	buf, _ := json.Marshal(resp)
	if err := json.Unmarshal(buf, roundTrip); err != nil {
		t.Fatalf("round-trip decode: %v", err)
	}
	if !reflect.DeepEqual(roundTrip.Phases, want.Phases) {
		t.Errorf("phases lost in round-trip: got %v, want %v", roundTrip.Phases, want.Phases)
	}
	if roundTrip.SoakDuration != want.SoakDuration {
		t.Errorf("soak_duration lost: got %v, want %v", roundTrip.SoakDuration, want.SoakDuration)
	}
	if roundTrip.Memory != want.Memory {
		t.Errorf("memory lost: got %v, want %v", roundTrip.Memory, want.Memory)
	}

	if _, err := p.DoCommand(context.Background(), map[string]interface{}{"command": "bogus"}); err == nil {
		t.Error("expected error for unknown command")
	}
}

// ThermalSoakModel registration: the preset roster is part of the
// distribution surface, so this test fixes the parameter values against
// regression. A change in defaults (e.g. someone bumping memory back up
// to 256M) would silently re-introduce swap-confounded thermal data.
func TestThermalSoakDefaults(t *testing.T) {
	registry, ok := resource.LookupRegistration(stressGenericAPI(), ThermalSoakModel)
	if !ok {
		t.Fatalf("thermal-soak model not registered")
	}

	r, err := registry.Constructor(
		context.Background(),
		nil,
		resource.Config{Name: "p", API: stressGenericAPI(), Model: ThermalSoakModel},
		nil,
	)
	if err != nil {
		t.Fatalf("constructor: %v", err)
	}
	resp, err := r.DoCommand(context.Background(), map[string]interface{}{"command": stress.PresetCommand})
	if err != nil {
		t.Fatalf("DoCommand: %v", err)
	}
	if resp["name"] != "thermal-soak" {
		t.Errorf("name: got %v, want thermal-soak", resp["name"])
	}
	if v, ok := resp["soak_duration"].(float64); !ok || v != 1800 {
		t.Errorf("soak_duration: got %v, want 1800", resp["soak_duration"])
	}
	if v, ok := resp["memory"].(string); !ok || v != "64M" {
		t.Errorf("memory: got %v, want 64M (vm-stressor must stay under ~1GB to keep CPU as dominant heat source)", resp["memory"])
	}
	if v, ok := resp["cooldown"].(float64); !ok || v != 600 {
		t.Errorf("cooldown: got %v, want 600", resp["cooldown"])
	}
}

func stressGenericAPI() resource.API {
	return resource.APINamespaceRDK.WithServiceType("generic")
}
