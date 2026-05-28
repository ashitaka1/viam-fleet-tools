# analyze/

CLI tooling for analyzing workload-sensor data captured by the Viam data
manager. Python-only (separate from the Go module binary); runs on operator
workstations, not on the Viam machines themselves.

## One-time setup

### 1. Create a Viam API key

The Python `viam-sdk` authenticates with an org-level API key, **not** with
the browser-flow token from `viam login`. Create one at:

- https://app.viam.com → Organization settings → API keys → Create

Save the resulting `key_id` and `key`.

### 2. Install Python dependencies

```bash
python3 -m venv analyze/venv
source analyze/venv/bin/activate
pip install -r analyze/requirements.txt
```

### 3. Export env vars (once per shell, or in `.zshrc` / `.envrc`)

The tools take auth + machine identity entirely through env vars:

```bash
export VIAM_API_KEY=<key>
export VIAM_API_KEY_ID=<key_id>
export VIAM_PART_ID=<part_id_of_machine_to_query>
```

`VIAM_PART_ID` is the only one that changes per machine. Look it up in
`viam-cli-data.json` by alias (e.g. the `lab sander` role maps to
`viam-lab-sanding-25-1` → `part_id`).

## Per-run workflow

A *run* = one operational episode (a sanding pass, a stress test, etc.) on
one machine, segmented into named phases. Each run produces three files in
its own directory:

```
runs/<machine>/<run-start>_<slug>/
  timeline.json   # phase windows + label + run metadata (hand-authored or generated)
  data.json       # raw workload-sensor rows for the run window (fetch.py output)
  graph.png       # per-core CPU% + temperature time-series (graph.py output)
```

`runs/` is gitignored — these artifacts stay on the operator workstation.

### Labels

Every run needs a `label` in `timeline.json` — a free-form human-readable
string identifying what made *this* run distinct (the experimental
condition, the workload variant, etc.). Examples:

- `"IPC - open air"`
- `"IPC - enclosed"`
- `"new heatsink, ambient 22°C"`
- `"baseline – default config"`

Labels show up in graph titles and console output, and (once `compare.py`
lands) drive comparison-table column headers. The dir-name suffix is a
slug of the label — lowercased, alphanumeric + hyphens — but the rich
human label lives only in the timeline.

### Step 1 — write `timeline.json`

Today: paste the sanding-history-app page into a chat, ask Claude to extract
phase windows + metadata into the schema below, then save to the run
directory. (A direct JSON export from the sanding-history app is planned
upstream; once it lands, this step gets automated.)

Schema (only `started_at`, `finished_at`, and `phases[]` are strictly
required; include `label` so comparisons and titles make sense):

```json
{
  "machine": "viam-lab-sanding-25-1",
  "label": "IPC - open air",
  "part_id": "3bbcbb9c-dbc3-4005-bf2f-b9b934a50e63",
  "component_name": "workload-sensor",
  "started_at": "2026-05-13T21:31:35Z",
  "finished_at": "2026-05-13T22:22:13Z",
  "source": "sanding-history-app paste",
  "run_metadata": { "mode": "curvature_untargeted", "...": "..." },
  "phases": [
    { "name": "CapturingAndMergingPointClouds",
      "started_at": "2026-05-13T21:31:35Z",
      "finished_at": "2026-05-13T21:35:16Z",
      "duration_s": 221 }
  ]
}
```

Timestamps are RFC3339 UTC. If the source app shows local time, convert
(EDT = UTC-4 in summer; EST = UTC-5 in winter). `part_id` and
`component_name` in the timeline override the env var / CLI default if
present, so a run is reproducible without re-exporting env per machine.

### Step 2 — fetch the data

```bash
analyze/fetch.py runs/<machine>/<run>/timeline.json
```

One MQL-style window fetch over `[started_at, finished_at)`, written to
`data.json` alongside the timeline. Idempotent — re-running is a no-op
unless `--force` is passed.

### Step 3 — render

```bash
analyze/graph.py runs/<machine>/<run>/timeline.json
```

Reads `data.json` if it exists (instant); else fetches live (slow) and
caches. PNG lands at `graph.png` next to the timeline by default.

## fetch.py

| Flag | Default | Notes |
|------|---------|-------|
| (positional) | — | path to `timeline.json` |
| `--component-name` | from timeline, else `workload-sensor` | sensor resource name in machine config |
| `--out` | `data.json` alongside timeline | output JSON path |
| `--force` | off | re-fetch and overwrite |

## graph.py

Reads `data.json` from the timeline's directory if present (instant);
otherwise fetches live and caches it. Render is two stacked panels sharing
a time axis: per-core CPU% on top, per-core temperature on bottom. Lines
are colored by core index (viridis when keys are integer-parseable, e.g.
Intel `coretemp`; categorical palette when keys are sensor labels, e.g.
AMD `Tdie`/`Tccd*`). Phase windows are translucent shaded regions across
both panels with names labeled along the top.

| Flag | Default | Notes |
|------|---------|-------|
| (positional) | — | path to `timeline.json` |
| `--bucket` | `10s` | pandas offset alias; buckets are clipped at phase boundaries |
| `--agg` | `max` | `max`/`mean`/`min`/`median` within each bucket |
| `--component-name` | from timeline, else `workload-sensor` | only consulted on live-fetch |
| `--time-field` | `time_received` | or `time_requested` for sensor wall-clock |
| `--out` | `graph.png` alongside timeline | output PNG path |

## compare.py — N-way comparison across runs

```bash
analyze/compare.py runs/<machine>/<run-A> runs/<machine>/<run-B> runs/<machine>/<run-C>
analyze/compare.py runs/.../A runs/.../B --md runs/compare.md --png runs/compare.png
```

Reads each run's `timeline.json` + `data.json`, produces a markdown table
(overview + Executing-only distributions for cpu_pct_avg, cpu_temp_max_c,
pkg_watts, mem_used_mb) and a stacked-panel PNG of those signals across
runs. X-axis on the PNG is cumulative-executing-minutes with stops
omitted, so multi-Executing runs (operator interruptions) line up
comparably with single-Executing runs.

| Flag | Default | Notes |
|------|---------|-------|
| (positional) | — | one or more run directories |
| `--md` | stdout | markdown output path |
| `--png` | `compare.png` (CWD) | side-by-side plot path |

Today's table reports raw distributions; per-second / per-meter
normalization (to factor out commanded-workload differences across runs)
is a planned refinement.

## Notes

- The standalone stress-test orchestrator in `../stress-test/` writes
  exactly this `timeline.json` schema (with `bogo_ops` per phase, which
  graph.py ignores). The same workflow handles both stress runs and
  operational runs.
- The on-disk `data.json` shape (`{time_received, time_requested, data}`
  per row, timestamps as ISO strings) matches what `tabular_data_by_mql`
  returns, so MQL-fetched JSON can be substituted for fetch.py output
  without code changes elsewhere.
