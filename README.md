# avery:fleet-tools

Viam module providing fleet-operator tooling for Linux machines.

## Models

### `avery:fleet-tools:workload` (sensor)

Per-poll snapshot of system load — CPU, memory, disk I/O, network throughput,
RAPL package power, CPU temperatures, GPU (NVIDIA), top-N processes, system
info — rich enough to characterize any workload against any target Linux
machine. Reads `/proc`, `/sys`, gopsutil, and `nvidia-smi`; degrades silently
on hosts missing any of those sources (the corresponding keys are simply
omitted from the reading).

#### Configuration

```json
{
  "top_n_processes": 3,
  "extra_disk_devices": []
}
```

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| `top_n_processes` | `int` | `3` | How many processes to include in `top_procs_by_cpu` and `top_procs_by_mem`. `0` keeps the default. |
| `extra_disk_devices` | `[]string` | `[]` | Reserved for future per-device opt-in; all gopsutil-reported devices are emitted by default. |

#### Readings

Floating-point values are rounded to 2 decimal places; `mem_*_mb` are rounded
to whole MB. Keys for thermal / RAPL / GPU are omitted on hosts without those
sources.

| Key | Type | Notes |
|-----|------|-------|
| `cpu_pct_avg`, `cpu_pct_max_core` | float | |
| `cpu_pct_per_core` | map[string]float | Keyed by core index (`"0"`..`"N-1"`) so each core renders as its own dashboard time-series line. |
| `cpu_freq_mhz_avg`, `cpu_freq_mhz_max` | float | |
| `cpu_temp_max_c`, `cpu_temp_avg_c` | float | |
| `cpu_temp_per_core_c` | map[string]float | Keys are hardware-natural — Intel coretemp uses core indices (`"0"`..`"N-1"`); AMD k10temp/zenpower uses sensor labels (`"Tdie"`, `"Tccd1"`, ...); thermal_zone fallback uses the zone type (`"cpu_thermal"` or `"x86_pkg_temp"`). Source priority: `coretemp > zenpower > k10temp > thermal_zone(cpu_thermal) > thermal_zone(x86_pkg_temp)`. AMD `Tctl` is excluded (carries +20°C offset). |
| `mem_used_mb`, `mem_available_mb`, `mem_total_mb` | int | |
| `swap_used_mb`, `swap_in_mb_per_sec`, `swap_out_mb_per_sec` | float | |
| `disk_read_mbps`, `disk_write_mbps`, `disk_read_iops`, `disk_write_iops`, `disk_util_pct` | map[string]float | per device |
| `net_rx_mbps`, `net_tx_mbps`, `net_rx_pps`, `net_tx_pps` | map[string]float | per interface, `lo` skipped |
| `pkg_watts` | float | RAPL package power, sums all package domains |
| `gpu_util_pct`, `gpu_mem_mb`, `gpu_watts` | float | NVIDIA via `nvidia-smi`; omitted otherwise |
| `top_procs_by_cpu`, `top_procs_by_mem` | []object | `{pid, name, cpu_pct, mem_mb}`; ties broken by smaller pid |
| `load_avg_1`, `load_avg_5`, `load_avg_15` | float | |
| `uptime_sec` | int | |
| `timestamp` | string | RFC3339Nano UTC |

### `avery:fleet-tools:stress` (generic service)

On-demand stress-test orchestrator. Drives `stress-ng` through labeled
phases (`baseline`, `cpu`, `memory`, `io`, `mixed`, `ramp`, `soak`,
`cooldown`) and records an RFC3339 phase timeline with bogo-ops counters
per phase. Pair with the `workload` sensor and downstream MQL to label
each captured reading with the load condition that produced it (see
[`analyze/README.md`](analyze/README.md) and the `stress-test` repo's
`scripts/correlate.py`).

`stress-ng` must be on PATH (`apt install stress-ng` / `dnf install stress-ng`).

#### Configuration

```json
{
  "preset": "thermal-soak-preset",
  "workers": 8,
  "memory": "256M",
  "cpu_duration": 30,
  "soak_duration": 1800,
  "duration_scale": 1.0,
  "phases": ["baseline", "soak", "cooldown"],
  "timeline_path": "/var/lib/viam/stress-timeline.json"
}
```

All fields are optional. Field-level precedence at run time is **DoCommand
args > this config block > preset (if bound) > built-in defaults**, so
operator config always wins.

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| `preset` | `string` | none | Resource name of a preset-provider service (e.g. `avery:fleet-tools:stress-thermal-soak`). When set, its parameters back-fill any field not explicitly set here. |
| `workers` | `int` | `nproc` | Worker count for `cpu` / `memory` / `mixed` / `ramp` / `soak` phases. |
| `memory` | `string` | `256M` | Bytes per vm worker for `memory` / `mixed` / `soak`. Accepts `K`/`M`/`G`/`T` suffixes (stress-ng shorthand). |
| `baseline`, `cooldown` | `float` | `15`, `60` | Idle seconds before / after the load phases. The cooldown floor accounts for the tens of seconds load average + CPU temp need to begin recovery. |
| `cpu_duration`, `memory_duration`, `io_duration`, `mixed_duration` | `float` | `30` | Per-phase seconds. |
| `ramp_steps`, `ramp_step_duration` | `int`, `float` | `4`, `15` | Ramp phase: cpu workers stepped 1 → `workers` in `ramp_steps` even increments. |
| `soak_duration` | `float` | `900` | Sustained cpu+vm+iomix run (default 15 min; the soak preset targets 30 min). |
| `duration_scale` | `float` | `1.0` | Multiplier applied to every phase duration; `0.25` for a smoke-test pass. |
| `phases` | `[]string` | `[baseline, cpu, memory, io, mixed, ramp, cooldown]` | Phase subset/order. `soak` is opt-in (not in the default sequence). |
| `temp_dir` | `string` | OS temp | Working dir for the `iomix` stressor. |
| `timeline_path` | `string` | none | If set, the timeline is also written to this path on disk at run completion (in addition to being available via `DoCommand("timeline")`). |
| `stress_ng_path` | `string` | `stress-ng` (PATH) | Override the binary path. |

#### DoCommand verbs

All commands take `{"command": "<verb>", …}`.

| Verb | Payload | Returns |
|------|---------|---------|
| `start` | Any subset of the config fields above. Each one overrides for this run only. | `{run_id, phases, started_at, preset?}` |
| `stop` | — | `{stopped, run_id?}` — cancels the in-flight run after the current stress-ng invocation. |
| `status` | — | `{state: "idle"\|"running", run_id?, started_at?, current_phase?, current_phase_elapsed_s?, phases_finished?, preset?}` |
| `timeline` | — | `{available, host, kernel, cpu_count, started_at, finished_at, args, phases: [...]}` — RFC3339 windows + bogo-ops per phase. Schema matches the standalone [`stress-test`](https://github.com/ashitaka1/stress-test) Python orchestrator's `timeline.json`, so `scripts/correlate.py` works against either source. |

Only one run is in flight at a time; a second `start` while a run is
active returns an error.

#### Preset models

A **preset model** is a separate Viam service whose only job is to
publish a parameter set. The stress service consumes one by name as a
dependency, fetches its parameters via DoCommand at Reconfigure, and
back-fills any field not set in its own config block.

| Preset model | Parameters | Use when |
|--------------|-----------|----------|
| `avery:fleet-tools:stress-thermal-soak` | 30-min sustained CPU+vm+iomix soak with `memory: 64M`, 60s baseline, 10-min cooldown | Evaluating whether a sealed / fanless / passively-cooled chassis can radiate the heat its SoC produces at full power density. The 64M memory dial-down keeps the vm-stressor footprint under ~1GB so swap pressure doesn't confound thermal data; the 30-min duration outlasts typical IPC heatsink+chassis thermal time constants (5–15 min); the 10-min cooldown is long enough to read the recovery curve for time-constant estimation. |

To use a preset:

```json
// service 1: the preset provider
{
  "name": "thermal-soak-preset",
  "type": "generic",
  "model": "avery:fleet-tools:stress-thermal-soak"
}

// service 2: the stress executor, depending on the preset
{
  "name": "stress",
  "type": "generic",
  "model": "avery:fleet-tools:stress",
  "attributes": {
    "preset": "thermal-soak-preset"
  }
}
```

Adding a new preset is one new service model in the registry; the
contract is just `DoCommand({"command": "preset"})` returning a
`Config`-shaped JSON payload. Third-party modules can also act as
preset providers.

## Platforms

`linux/amd64`, `linux/arm64`.

## Analysis tooling

The repo also hosts Python CLI tools for analyzing workload-sensor data
captured by Viam's data manager. See [`analyze/README.md`](analyze/README.md)
for usage. Runs on operator workstations (not on Viam machines).
