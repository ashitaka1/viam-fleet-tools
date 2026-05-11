package main

import (
	"fleet-tools/presets"
	"fleet-tools/stress"
	"fleet-tools/workload"

	sensor "go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/module"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/generic"
)

func main() {
	module.ModularMain(
		resource.APIModel{API: sensor.API, Model: workload.Model},
		resource.APIModel{API: generic.API, Model: stress.Model},
		resource.APIModel{API: generic.API, Model: presets.ThermalSoakModel},
	)
}
