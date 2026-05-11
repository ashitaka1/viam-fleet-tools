# viam-fleet-tools

## Purpose

A small Viam module for fleet operators — measure machines, enforce baseline state on them, and drive them under controlled load to characterize their behavior, all through Viam's existing alerting and data infrastructure. Distributed as a single Viam module (`avery:fleet-tools`) declaring multiple models (a `workload` sensor, a `baseline` sensor+service, a `stress` generic service with a per-preset model family); no external services to host; everything flows through the Viam fabric.

## User Profile

**Primary:** A fleet operator running a set of Viam machines — could be Viam's internal lab admins, a robotics company managing deployed bots, an integrator with customer fleets, or a hobbyist with a home cluster. They want fleet-wide visibility and a way to keep their machines uniformly configured without per-machine SSH sessions.

**Secondary:** Downstream enterprise systems that already consume Viam data — BI tools pointing at Viam's MongoDB backend, alert routing services receiving Viam webhook notifications, etc. These integrate with the project transparently because everything it produces is just Viam sensor data.

## Goals

**Goal:** Operators get a per-machine snapshot of system load (CPU, memory, disk, network, power, thermals, top processes) rich enough to characterize any workload against any target machine — and Viam's conditional telemetry alerts can fire on any of those signals out of the box.

**Goal:** Operators add one Viam module to a machine's config and get a baseline applied automatically — `viam` user with their SSH key, Tailscale joined and tagged, hostname normalized, packages installed — with each piece independently opt-in via configuration.

**Goal:** State drift gets corrected on demand and reported through standard Viam channels. A failed reconcile step shows up in Viam's alert engine within one poll cycle.

**Goal:** Adding a new baseline-enforcement step (future: unattended-upgrades, journald retention, fail2ban, etc.) is cheap — the reconcile framework is built for extension.

**Goal:** Logs are quiet by default. A no-op reconcile is one info line. Only real work gets info-level logging.

**Goal:** Operators can drive a machine through labeled load phases on demand (via `DoCommand`) and join the resulting timeline against `workload` sensor captures, so spikes and plateaus in Viam-stored telemetry get labeled with the load condition that produced them. Adding a new named "preset" (a recurring test shape with non-obvious parameter tuning) is a one-model addition.

**Non-Goal:** Hosting an external state store, writing a separate UI, or maintaining a separate auth/integration surface. Viam already has all of those; this project produces data and signals that flow through them.

**Non-Goal:** Fleet-wide aggregation alerts (e.g., "alert if 30% of bots in group X are unhealthy"). Viam's alert engine is per-machine. Cross-machine aggregation is left to whatever downstream system the operator routes alerts into.

**Non-Goal:** Supporting OSes outside Linux (Ubuntu, Debian, Raspberry Pi OS, similar) in v1. Anything else errors loud at Reconfigure. Architectures: amd64 and arm64.

**Non-Goal:** Secret rotation, credential management, or anything beyond passing secrets via module config attributes in v1.

## Features

### Required (v1)

**`workload` model (Go sensor; subpackage `workload/`)**
- Per-poll Readings dict capturing system metrics rich enough for workload characterization (see Data Schema below)
- Cross-platform Linux: works on amd64 and arm64; Intel RAPL, AMD k10temp/zenpower, generic hwmon all detected at runtime; degrades silently when a metric source is unavailable
- Optional config: `top_n_processes` (default 3), `extra_disk_devices` (default empty)
- Polling interval governed by Viam data capture; no internal scheduling
- All polls captured (legitimate time series data)

**`baseline` model (Go sensor + DoCommand; subpackage `baseline/`)**
- Pluggable reconcile framework with per-step structured status
- Root-check at startup; error loud if not running as root
- OS detection (Linux distros listed above); error loud on unsupported
- Built-in reconcile steps, each independently enabled by presence of its config block:
  - `viam_user`: ensure `viam` user exists with the configured authorized_keys entry
  - `tailscale`: ensure Tailscale is installed, up, and joined with the configured auth key
  - `hostname`: normalize OS hostname to match the Viam part name
  - `packages`: ensure the configured apt packages are installed
- `Readings` returns current state + per-step reconcile status; uses `data.ErrNoCaptureToStore` to skip capture on no-change polls (heartbeat threshold forces periodic capture even on no change)
- `DoCommand("reconcile")` re-runs the full reconcile on demand
- Single info line per no-op reconcile; tight info-level summary for actual work; everything else debug
- Single error log on any failed step (drives Viam log-based alerts as backup signal)

**`stress` model (Go generic service; subpackage `stress/`)**
- Drives `stress-ng` through labeled phases (`baseline`, `cpu`, `memory`, `io`, `mixed`, `ramp`, `soak`, `cooldown`) on demand via DoCommand verbs (`start`, `stop`, `status`, `timeline`)
- Single-flight: one run in flight at a time; second `start` while running returns an error
- Records an RFC3339-windowed timeline per run with bogo-ops counters; JSON shape is identical to the standalone `stress-test` Python orchestrator's `timeline.json` so downstream MQL pipelines and `correlate.py` work against either source
- Optional `timeline_path` writes the timeline to disk in addition to making it available via `DoCommand("timeline")`
- Stress-ng presence on PATH resolved at Reconfigure; warns loud (rather than failing construction) so the service can come up on hosts where stress-ng isn't yet installed
- Accepts a `preset` config field naming a preset-provider service dependency; the preset's parameters back-fill any field not set in the executor's own config block

**Preset-provider models (Go generic services; subpackage `presets/`)**
- Each preset is a thin Viam generic service that responds to `DoCommand({"command": "preset"})` with a JSON-tagged `stress.Config` payload (plus a `name` field used for status/logging)
- The contract is the entire surface — anything implementing it can plug into the stress executor (in-tree or third-party modules)
- V1 roster: `stress-thermal-soak` — 30-min sustained CPU+vm+iomix soak with `memory: 64M`, 60s baseline, 10-min cooldown; designed for evaluating sealed/fanless/passively-cooled hardware where the question is "can the chassis radiate the heat the SoC produces under sustained load"

**Documentation**
- README.md: what this is, who it's for, how to install each module, link to per-module docs
- Per-module config reference covering every config block
- Setup guide showing the typical "install on a fleet" flow
- Architecture note explaining the no-external-store design and how Viam data + alerts cover the integration story

### Milestones

Vertical-slice build order:

1. ✅ **`workload` sensor v1** — repo scaffold + Go module + Readings dict + Viam data capture verified on real machines (deployed across multiple, including stress-test aggregation on an IPC)
2. ✅ **`stress` generic service + `stress-thermal-soak` preset** — full Python-stress-test parity translated to Go; preset-provider contract (one DoCommand verb returning a Config payload); thermal-soak as the v1 preset (rest of Python `configs/` roster intentionally dropped — they're start-time overrides, not non-obvious parameter combinations worth a model)
3. ⏳ **`baseline` sensor scaffold** — pluggable reconcile framework + root check + OS detection + DoCommand + Readings emitting `ErrNoCaptureToStore` correctly + single-line logging discipline — no enforcement steps implemented yet
4. ⏳ **`baseline` reconcile steps** — `viam_user` → `hostname` → `packages` → `tailscale`, one at a time
5. ⏳ **Alerting cookbook** — documented webhook + Slack + log-based alert recipes deployers can copy-paste

### Nice-to-Have (v2)

- Viam Application for browsing fleet state via Viam SDK
- Reconcile-trigger button in the app (calls `DoCommand("reconcile")`)
- Stress-run trigger button in the app (calls `stress.DoCommand("start")` with a chosen preset; live status + timeline view)
- Group-level config refactor — secrets and shared state move out of per-machine module config (probably leveraging Viam's org-level secrets API)
- Additional baseline steps: unattended-upgrades, journald retention, SSH hardening, firewall, fail2ban
- Additional workload metrics: context switches, interrupts, fd counts, network errors
- Additional stress presets if a recurring non-obvious parameter combination emerges from operator use (no second preset planned for v1)

### Bonus Round

- Additional OS support (Fedora/RHEL, NixOS, macOS)
- Fleet-wide aggregation alerting via an external evaluator service
- Custom user-supplied reconcile steps loaded as Go plugins or sub-modules

## Tech Stack

### Language(s)
- **Go** — the entire `avery:fleet-tools` module. Cross-compiles to a single static binary per architecture that registers both models; matches the dominant Viam community module pattern; one toolchain across the repo.

### Frameworks/Libraries
- Viam Go SDK (`go.viam.com/rdk/...`) — sensor API, module boilerplate, data manager integration, `data.ErrNoCaptureToStore` sentinel
- `gopsutil` — cross-platform system metrics (CPU, memory, disk, network, processes); covers ~80% of the workload sensor's needs
- Direct `/sys` reads — Intel RAPL, AMD k10temp/zenpower, generic hwmon temperature scanning (filling the gaps gopsutil doesn't cover)

### Platform/Deployment
- Modules distributed via the Viam module registry (or local module during development)
- Runs as root under viam-server on Linux (amd64, arm64)
- Module metadata (`meta.json`) restricts to supported architectures

### Infrastructure
- None hosted by this project. Viam's MongoDB backend serves as the data store; Viam's alert engine handles alerting; Viam's auth handles access control.
- Operator-supplied credentials (Tailscale auth key, SSH public keys) flow through module config attributes.

## Technical Architecture

### Components

- **`workload` sensor** (Go, runs as the regular module user): each `Readings` call samples `/proc`, `/sys`, and `gopsutil` and returns a structured dict. Stateless apart from the small amount of delta tracking needed for rate-style metrics (CPU%, disk I/O, network throughput, RAPL energy).

- **`baseline` sensor + service** (Go, runs as root): on `Reconfigure` and on `DoCommand("reconcile")`, runs each enabled reconcile step idempotently and aggregates results. `Readings` returns the current snapshot of state plus the most recent per-step status. Tracks last-emitted snapshot in memory; returns `data.ErrNoCaptureToStore` when current snapshot equals the last emitted one (with a periodic heartbeat override so "still alive" remains visible in captured data).

- **`stress` generic service** (Go): on `DoCommand("start")`, launches a single goroutine that walks the configured phases sequentially. Each phase shells out to `stress-ng` via `exec.CommandContext` (so a `stop` cancels mid-phase), captures the phase's `--metrics-brief` stderr for bogo-ops, and appends a `PhaseRecord` to the run's timeline. State stored in-memory: current run (single-flight) plus the latest completed timeline. Config-resolution chain at `start` time: DoCommand args > operator config > preset (via `DoCommand({"command": "preset"})` on the bound dep, fetched at Reconfigure) > built-in defaults.

- **Preset-provider services** (Go, `presets/` subpackage): one thin generic service per preset, holding a baked-in `*stress.Config` template and answering `DoCommand({"command": "preset"})` with its JSON-tagged payload. No runtime state, no goroutines — they're parameter publishers. The contract is the entire surface, so external modules can act as preset providers without depending on this module's Go types.

- **Viam data manager** (provided by viam-server): persists captured readings to Viam's MongoDB backend. Operators point BI tools, ETL jobs, or compliance tooling at the same backend.

- **Viam alert engine** (provided by Viam): conditional telemetry alerts fire on workload thresholds and on `baseline` status field transitions; log-based alerts catch reconcile errors via the module's structured error logs; part-online/offline alerts cover machine connectivity.

### Integration points

- Module → System: direct `os/exec` to `useradd`, `apt-get`, `hostnamectl`, `tailscale`, etc. — all assume root in `baseline`. `workload` reads `/proc` and `/sys` only; no privilege beyond what gopsutil needs.
- Module → Tailscale: `tailscale up --authkey ...` with the operator's pre-tagged auth key.
- Module → Viam fabric: standard SDK integration (sensor Readings, DoCommand, reconfigure).
- Operator's enterprise systems → Viam: BI tools query MongoDB; alert routing receives webhook payloads.

### Data Schema

#### `workload` Readings (per poll)

| Group | Field | Notes |
|---|---|---|
| **CPU** | `cpu_pct_avg` | Overall utilization |
| | `cpu_pct_max_core` | Single-thread bottleneck signal |
| | `cpu_pct_per_core` | Per-core object keyed by core index (`"0"`..`"N-1"`) — object form (not array) so each core renders as its own series on Viam dashboard time-series charts |
| | `cpu_freq_mhz_avg` | Turbo/throttle visibility |
| | `cpu_freq_mhz_max` | Peak among cores |
| | `load_avg_1`, `load_avg_5`, `load_avg_15` | Classic Linux signals |
| **Memory** | `mem_used_mb` | Excluding cache (real working set) |
| | `mem_available_mb`, `mem_total_mb` | Headroom context |
| | `swap_used_mb` | Absolute |
| | `swap_in_mb_per_sec`, `swap_out_mb_per_sec` | Activity (more diagnostic than usage) |
| **Disk** (per device) | `disk_read_mbps`, `disk_write_mbps` | Throughput |
| | `disk_read_iops`, `disk_write_iops` | Operations |
| | `disk_util_pct` | iostat-style utilization |
| **Network** (per interface) | `net_rx_mbps`, `net_tx_mbps` | Throughput |
| | `net_rx_pps`, `net_tx_pps` | Packets |
| **Power** | `pkg_watts` | Intel RAPL or AMD energy interfaces |
| **Thermal** | `cpu_temp_max_c` | Hottest core (throttling-proximity signal) |
| | `cpu_temp_avg_c` | Mean across cores (cooling-adequacy / trend signal) |
| | `cpu_temp_per_core_c` | Per-core object; keys are hardware-natural — Intel coretemp uses core indices (`"0"`..`"N-1"`); AMD k10temp/zenpower uses sensor labels (`"Tdie"`, `"Tccd1"`, ...) since indices don't map cleanly to physical cores. Object form (not array) so each entry renders as its own dashboard series. |
| **GPU** (when present) | `gpu_util_pct`, `gpu_mem_mb`, `gpu_watts` | Via `nvidia-smi` |
| **Processes** | `top_procs_by_cpu` | List of `{pid, name, cpu_pct, mem_mb}` (configurable N) |
| | `top_procs_by_mem` | Same shape, top by memory |
| **System** | `uptime_sec` | |
| | `timestamp` | ISO8601, redundant with capture timestamp but useful for standalone analysis |

Thermal source resolution: at startup, the sensor scans `/sys/class/hwmon/*/name` and `/sys/class/thermal/*/type` and selects the first match in priority order — `coretemp` → `zenpower` → `k10temp` → `thermal_zone(type=cpu_thermal)` → `thermal_zone(type=x86_pkg_temp)` — then reads only from that source on every poll. Per-core values come from `temp*_label` entries matching `Core N` (coretemp) or `Tdie`/`Tccd*` (k10temp/zenpower). When no recognized source is present, the `cpu_temp_*` keys are omitted entirely. Multi-socket aggregation is out of scope for v1.

#### `baseline` Readings

| Field | Notes |
|---|---|
| `group` | Free-form string from config; the operator's grouping label |
| `hostname` | Current OS hostname (after normalization, should equal Viam part name) |
| `os` | `/etc/os-release` ID + VERSION |
| `arch` | `runtime.GOARCH` |
| `tailscale_ip` | When tailscale step is enabled and joined |
| `last_reconcile_at` | Timestamp of most recent reconcile attempt |
| `reconcile_status` | Map: `{viam_user: "ok", tailscale: "failed: <reason>", hostname: "ok", packages: "ok"}` — only includes steps that are enabled |

The baseline sensor returns `data.ErrNoCaptureToStore` from `Readings` when the current snapshot matches the last-emitted snapshot, except every Nth poll which forces emission as a heartbeat.

#### `stress` timeline (per run, returned by `DoCommand("timeline")`)

| Field | Notes |
|---|---|
| `host`, `kernel`, `cpu_count` | Captured at run start |
| `started_at`, `finished_at` | RFC3339 / ISO-8601 UTC with `Z` suffix; round-trips through Mongo `$toDate` and `new Date()` without escape-string gymnastics |
| `args` | Resolved per-run parameter set, including `preset` name when one was bound |
| `phases[]` | One `PhaseRecord` per executed phase: `name`, `started_at`, `finished_at`, `duration_s`, `params` (per-phase config snapshot incl. `rc`), `stress_ng_cmd`, `bogo_ops` (stress-ng `--metrics-brief` parsed: per-stressor `bogo_ops`, `wall_s`, `user_s`, `sys_s`) |
| `phases[].params.steps[]` | Ramp phase only — per-step `workers`, `started_at`, `finished_at`, `rc` |

Schema is identical to the standalone `stress-test` Python orchestrator's `timeline.json`; downstream MQL pipelines (e.g. `correlate.py` from the `stress-test` repo) work against either source.

#### `stress-thermal-soak` preset payload (returned by `DoCommand({"command": "preset"})`)

| Field | Value |
|---|---|
| `name` | `"thermal-soak"` |
| `phases` | `["baseline", "soak", "cooldown"]` |
| `baseline` | `60` (seconds) |
| `soak_duration` | `1800` (seconds — 30 min) |
| `cooldown` | `600` (seconds — 10 min) |
| `memory` | `"64M"` (per vm worker — keeps total vm-stressor footprint under ~1GB so swap pressure doesn't confound thermal data) |

### Configuration

#### `baseline`

Each reconcile step has its own config block; presence enables the step, absence disables it.

```json
{
  "group": "warehouse-bots",
  "heartbeat_polls": 120,

  "viam_user": {
    "ssh_authorized_key": "ssh-ed25519 AAAA..."
  },

  "tailscale": {
    "auth_key": "tskey-..."
  },

  "hostname": {},

  "packages": {
    "list": ["htop", "vim", "emacs", "tmux", "git", "curl", "wget", "rsync", "jq", "lsof", "build-essential"]
  }
}
```

Top-level keys:
- `group` — opaque label included in baseline Readings; used by operators for filtering / aggregation downstream
- `heartbeat_polls` — force a baseline capture every N polls even when state hasn't changed (default 120)

Step-block keys are step-specific. An empty object means "enable with defaults" (e.g., `hostname: {}` enables hostname normalization, which has no other configuration).

#### `stress`

Every field is optional. Precedence at start time: **DoCommand args > this config > preset (if bound) > built-in defaults**.

```json
{
  "preset": "thermal-soak-preset",
  "workers": 8,
  "memory": "256M",
  "cpu_duration": 30,
  "soak_duration": 1800,
  "duration_scale": 1.0,
  "phases": ["baseline", "soak", "cooldown"],
  "timeline_path": "/var/lib/viam/stress-timeline.json",
  "stress_ng_path": "stress-ng"
}
```

`preset` is the resource name of any service that responds to `DoCommand({"command": "preset"})` with a `stress.Config`-shaped JSON payload. The preset is declared as a required dependency via `Validate`, so Viam's DI guarantees it's resolved before Reconfigure.

#### Preset-provider services

The in-tree preset models take no config (`NoNativeConfig`); the operator picks a preset by adding its service to the machine config and referencing it from the stress service's `preset` field. Example:

```json
{
  "services": [
    { "name": "thermal-soak-preset", "type": "generic", "model": "avery:fleet-tools:stress-thermal-soak" },
    { "name": "stress",              "type": "generic", "model": "avery:fleet-tools:stress",
      "attributes": { "preset": "thermal-soak-preset" } }
  ]
}
```

## Development Process

**Testing approach:**
- **Unit tests:** reconcile-step logic in isolation; status aggregation; OS detection; the `ErrNoCaptureToStore` decision for the baseline sensor; structured log-line emission. Filesystem and exec calls are abstracted behind an interface so steps can be tested without a real root shell. For `stress`: parser/algorithm logic (size shorthand, ramp-level dedup, bogo-ops regex, RFC3339 format), config-merge precedence, end-to-end run lifecycle via `dry_run` (no real stress-ng process). For preset providers: the DoCommand contract round-trip (catches json-tag drift between preset marshal and executor unmarshal).
- **Integration tests:** reconcile framework end-to-end with fake steps, verifying logging discipline (no-op = one line, work = summary lines, errors surface without stack traces).
- **Manual validation:** each milestone ends with deploying to a real Linux machine and verifying readings appear in Viam data, and at least one Viam alert fires on a synthetic condition. For `stress`: a real run on a target machine producing a timeline that joins cleanly against `workload` captures via `correlate.py`.

**Deployment:**
- Modules built locally or via `viam module build` cloud runners
- Published to the Viam module registry per release (`viam module upload`)
- `viam module reload` for fast iteration on a target machine during development
