// Package presets implements preset-provider services for the stress
// executor. Each preset is a thin Viam generic service that responds to
// DoCommand({"command": stress.PresetCommand}) with a JSON-tagged
// stress.Config payload (plus a "name" field for status/logging). The
// stress executor consumes a preset by name as a dependency and merges
// its values into the resolved start-time arg set.
//
// Adding a new preset is a single registration:
//
//	var FrobModel = resource.NewModel("avery", "fleet-tools", "stress-frob")
//	func init() {
//	    register(FrobModel, "frob", &stress.Config{...})
//	}
package presets

import (
	"context"
	"encoding/json"
	"fmt"

	"fleet-tools/stress"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/generic"
)

type preset struct {
	resource.Named
	resource.TriviallyReconfigurable
	resource.TriviallyCloseable

	name   string
	config *stress.Config
}

func (p *preset) DoCommand(_ context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	verb, _ := cmd["command"].(string)
	if verb != stress.PresetCommand {
		return nil, fmt.Errorf("unknown command %q; expected %q", verb, stress.PresetCommand)
	}
	buf, err := json.Marshal(p.config)
	if err != nil {
		return nil, err
	}
	out := map[string]interface{}{}
	if err := json.Unmarshal(buf, &out); err != nil {
		return nil, err
	}
	out["name"] = p.name
	return out, nil
}

func register(model resource.Model, name string, cfg *stress.Config) {
	resource.RegisterService(generic.API, model,
		resource.Registration[resource.Resource, resource.NoNativeConfig]{
			Constructor: func(
				_ context.Context,
				_ resource.Dependencies,
				raw resource.Config,
				_ logging.Logger,
			) (resource.Resource, error) {
				return &preset{
					Named:  raw.ResourceName().AsNamed(),
					name:   name,
					config: cfg,
				}, nil
			},
		},
	)
}

// ThermalSoakModel is the v1 preset roster: a 30-minute sustained CPU+vm
// load test with memory dialed down to 64M/worker so the vm-stressor
// footprint stays under 1GB even with high worker counts — keeping the
// CPU as the dominant heat source rather than letting swap pressure
// confound thermal data. The 10-minute cooldown is long enough to read
// the recovery curve for time-constant estimation. Designed for
// evaluating whether a sealed/fanless/passively-cooled chassis can
// radiate the heat its SoC produces at full power density.
var ThermalSoakModel = resource.NewModel("avery", "fleet-tools", "stress-thermal-soak")

func init() {
	register(ThermalSoakModel, "thermal-soak", &stress.Config{
		Phases:       []string{"baseline", "soak", "cooldown"},
		Baseline:     60,
		SoakDuration: 1800,
		Cooldown:     600,
		Memory:       "64M",
	})
}
