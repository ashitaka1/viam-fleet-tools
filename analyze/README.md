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

### 2. Export env vars

```bash
export VIAM_API_KEY_ID=<key_id>
export VIAM_API_KEY=<key>
```

(Convenience wrapper that reads `viam-cli-data.json` and exports the right
vars per role is planned; for now, export by hand.)

### 3. Install Python dependencies

```bash
python3 -m venv analyze/venv
source analyze/venv/bin/activate
pip install -r analyze/requirements.txt
```

## graph.py — per-core CPU% and temperature time-series

Reads a `timeline.json` (from the stress-test orchestrator at
`../stress-test/`), queries the workload-sensor readings captured during the
run window, buckets them, and renders a two-panel PNG with phase callouts.

```bash
analyze/graph.py timeline.json --machine testbed
analyze/graph.py /path/to/timeline.json --machine lab-sander --bucket 5s --agg mean --out run-1.png
```

| Flag | Default | Notes |
|------|---------|-------|
| `--machine` | (required) | Role label or machine key from `viam-cli-data.json` |
| `--bucket` | `10s` | pandas offset alias for resampling; buckets are clipped at phase boundaries |
| `--agg` | `max` | `max`/`mean`/`min`/`median` within each bucket |
| `--component-name` | `workload-monitor` | Resource name in machine config |
| `--time-field` | `time_received` | Or `time_requested` for sensor wall-clock |
| `--out` | `workload-graph.png` | Output PNG path |
| `--viam-cli-data` | `./viam-cli-data.json` | Path to the local CLI-data file |

The chart shows two stacked panels sharing a time axis: per-core CPU% on top,
per-core temperature on bottom. Lines are colored by core index (viridis when
keys are integer-parseable, e.g. Intel `coretemp`; categorical palette when
keys are sensor labels, e.g. AMD `Tdie`/`Tccd*`). Stress-test phases are
shaded translucent regions across both panels with names labeled along the
top.
