# CLAUDE.md

This file provides project-specific guidance to Claude Code (claude.ai/code) for this repository.

## Current Status

Project phase: **Active** — Milestone 1 (`workload` sensor) shipped to main and deployed across multiple machines (tagged 0.0.2 — per-core fields keyed by index/label, not arrays). Milestone 2 (`stress` generic service + `stress-thermal-soak` preset) implemented on `avery/feature-stress-service` branch, awaiting validation on a real machine. Next on deck: Milestone 3 (`baseline` sensor scaffold).

The repo also hosts analysis tooling for workload-sensor data (Python, under `analyze/`). Language split is intentional: Go for the module binary, Python for the analysis CLI.

## About This Project

A toolkit of Viam models for fleet operators, distributed as the single `avery:fleet-tools` module:

- **`workload`** (sensor) — per-poll snapshot of system load (CPU, memory, disk, network, power, thermals, top processes), rich enough to characterize any workload against any target Linux machine.
- **`stress`** (generic service) — on-demand stress-test orchestrator. Drives `stress-ng` through labeled phases (baseline/cpu/memory/io/mixed/ramp/soak/cooldown) via DoCommand verbs (`start`, `stop`, `status`, `timeline`); records an RFC3339 phase timeline with bogo-ops counters that joins cleanly against `workload` captures.
- **Preset-provider models** (generic services, one per preset) — thin services that publish a parameter set to the `stress` executor via a single DoCommand verb. The contract is the entire surface, so external modules can also act as preset providers. V1 roster: `stress-thermal-soak` (sealed/fanless chassis evaluation).
- **`baseline`** (sensor + DoCommand service, planned) — enforces and reports machine baseline state: `viam` user with configured SSH key, Tailscale installed/joined/tagged, OS hostname matching Viam part name, configured apt packages installed. Each step opt-in via presence of its config block.

No external services. Everything flows through the Viam fabric — Viam data manager persists captured readings to MongoDB, Viam's alert engine fires on conditional telemetry / log-based / part-offline alerts, downstream BI and integration systems consume from Viam directly.

See `project_spec.md` for the full architecture, milestones, and design rationale.

## Project-Specific Conventions

### Reconcile logging discipline

The `baseline` module follows a strict logging policy (also captured in memory at `feedback_log_verbosity.md`):

- A no-op reconfigure emits exactly one info line.
- A reconfigure that actually did work emits a tight info-level summary of what changed — never per-step chatter.
- A reconfigure with a failed step emits a single info-level summary line; details go to debug.
- Everything else (intermediate state, "checking X", "X is fine") is debug, off by default.

When adding a new reconcile step, preserve this invariant.

### Sensor data discipline

The `baseline` sensor uses `data.ErrNoCaptureToStore` to skip capture cycles when its state snapshot hasn't changed. A configurable `heartbeat_polls` interval forces periodic capture even on no change so "still alive" remains visible in captured data. The `workload` sensor captures every poll — its data is legitimate time series.

### Stress preset contract

The `stress` executor consumes presets via a one-verb DoCommand contract:
`DoCommand({"command": "preset"})` returns a JSON-tagged `*stress.Config`
payload plus a `name` field. Anything implementing this verb can act as a
preset provider — in-tree, future modules, or third parties.

When adding a new in-tree preset:
- Drop a `register(NewModel, "name", &stress.Config{...})` call in `presets/presets.go`
- Add the model to `cmd/module/main.go`'s `module.ModularMain` call and to `meta.json`
- A preset earns its keep when its parameter combination is **non-obvious** AND its use case **recurs** across operators. If the only thing it does is "default phases with bigger numbers," that's a start-time override, not a preset.

When adding a new field to `stress.Config`:
- Update `mergeConfigs` in `stress/stress.go` so the new field participates in operator-wins merging.
- The omit-empty json tag is what makes preset back-fill work — preserve it.

### Testing

```bash
make test
```

### Build / Run

The repo is a single Viam module (`avery:fleet-tools`) declaring multiple models. `Makefile`, `meta.json`, `go.mod`, `cmd/module/main.go`, and the deploy workflow live at the repo root. Each model's implementation lives in its own subpackage: `workload/` for the workload sensor, `stress/` for the stress executor, `presets/` for preset-provider services, `baseline/` (planned) for the baseline sensor + service.

```bash
make bin/fleet-tools  # builds the module binary (one binary registers all models)
make test             # ./... — tests every subpackage
make module.tar.gz    # tarball for registry upload
```

**Convention:** Viam registry expects one git repo to map to one module. Multiple semantic concepts in this project (workload + stress + presets + baseline) are expressed as *models* within the single `avery:fleet-tools` module, not as separate modules. Adding a model means: subpackage with `init()` registration, `cmd/module/main.go` `APIModel` entry, `meta.json` model entry.
