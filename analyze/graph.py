#!/usr/bin/env python3
"""Render per-core CPU% and per-core temperature time-series with stress-test phase callouts.

Reads a `timeline.json` (from the stress-test orchestrator), queries the Viam
data service for the corresponding workload-sensor readings within the run
window, buckets them, and saves a PNG with two stacked panels (CPU% on top,
temperature on bottom) and translucent shaded regions marking each phase.

Auth:
  Required env vars: `VIAM_API_KEY`, `VIAM_API_KEY_ID`. Create them at
  app.viam.com under Organization → API keys. The `viam` CLI's browser-flow
  login token is *not* the same — the SDK wants an org-level API key.

Usage:
  analyze/graph.py timeline.json --machine testbed
  analyze/graph.py /path/to/timeline.json --machine lab-sander --bucket 5s --agg mean
"""
from __future__ import annotations

import argparse
import asyncio
import json
import os
import sys
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path

import matplotlib as mpl
import matplotlib.dates as mdates
import matplotlib.pyplot as plt
import pandas as pd
from google.protobuf.timestamp_pb2 import Timestamp
from viam.app.viam_client import ViamClient
from viam.proto.app.data import CaptureInterval, Filter
from viam.rpc.dial import Credentials, DialOptions


@dataclass
class MachineInfo:
    machine_id: str
    location_id: str
    organization_id: str
    part_id: str
    part_name: str


@dataclass
class Phase:
    name: str
    started_at: datetime
    finished_at: datetime


def parse_args() -> argparse.Namespace:
    p = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    p.add_argument("timeline", type=Path, help="Path to timeline.json")
    p.add_argument("--machine", required=True,
                   help="Machine role or key from viam-cli-data.json")
    p.add_argument("--bucket", default="10s",
                   help="Resample bucket size (pandas offset alias). Default: 10s")
    p.add_argument("--agg", default="max",
                   choices=["max", "mean", "min", "median"],
                   help="Aggregator within each bucket. Default: max")
    p.add_argument("--component-name", default="workload-monitor",
                   help="Resource name of the workload sensor in the machine config")
    p.add_argument("--time-field", default="time_received",
                   choices=["time_received", "time_requested"],
                   help="Which timestamp to plot against. Default: time_received")
    p.add_argument("--out", type=Path, default=Path("workload-graph.png"),
                   help="Output PNG path. Default: workload-graph.png")
    p.add_argument("--viam-cli-data", type=Path, default=Path("viam-cli-data.json"),
                   help="Path to viam-cli-data.json. Default: ./viam-cli-data.json")
    return p.parse_args()


def require_env(name: str) -> str:
    val = os.environ.get(name)
    if not val:
        raise SystemExit(
            f"missing required env var {name}.\n"
            f"create one at app.viam.com (Organization → API keys), then export "
            f"VIAM_API_KEY and VIAM_API_KEY_ID. note: `viam login` (browser flow) "
            f"is not the same as an SDK API key."
        )
    return val


def resolve_machine(viam_cli_data: Path, name: str) -> MachineInfo:
    data = json.loads(viam_cli_data.read_text())
    machines = data.get("machines", {})
    roles = data.get("roles", {})

    machine_key = roles.get(name, name)
    if machine_key not in machines:
        raise SystemExit(
            f"machine/role '{name}' not found in {viam_cli_data}.\n"
            f"  roles:    {sorted(roles.keys())}\n"
            f"  machines: {sorted(machines.keys())}"
        )
    m = machines[machine_key]
    return MachineInfo(
        machine_id=m["machine_id"],
        location_id=m["location_id"],
        organization_id=m["organization_id"],
        part_id=m["part_id"],
        part_name=m["part_name"],
    )


def parse_iso(s: str) -> datetime:
    """Parse RFC3339/ISO 8601 with a Z suffix into a tz-aware datetime."""
    return datetime.fromisoformat(s.replace("Z", "+00:00"))


def load_timeline(path: Path) -> tuple[datetime, datetime, list[Phase]]:
    raw = json.loads(path.read_text())
    started = parse_iso(raw["started_at"])
    finished = parse_iso(raw["finished_at"])
    phases = [
        Phase(
            name=p["name"],
            started_at=parse_iso(p["started_at"]),
            finished_at=parse_iso(p["finished_at"]),
        )
        for p in raw["phases"]
    ]
    return started, finished, phases


async def fetch_readings(
    client: ViamClient,
    *,
    machine: MachineInfo,
    component_name: str,
    started_at: datetime,
    finished_at: datetime,
) -> list:
    """Query Viam's data service for sensor readings in the run window.

    Paginates internally until the service stops returning rows.
    """
    start_ts = Timestamp(); start_ts.FromDatetime(started_at.astimezone(timezone.utc))
    end_ts = Timestamp(); end_ts.FromDatetime(finished_at.astimezone(timezone.utc))

    filt = Filter(
        component_name=component_name,
        component_type="rdk:component:sensor",
        method="Readings",
        organization_ids=[machine.organization_id],
        location_ids=[machine.location_id],
        part_id=machine.part_id,
        interval=CaptureInterval(start=start_ts, end=end_ts),
    )

    data_client = client.data_client
    rows: list = []
    last = None
    while True:
        chunk, _, last = await data_client.tabular_data_by_filter(
            filter=filt, last=last, count_only=False,
        )
        if not chunk:
            break
        rows.extend(chunk)
        if last is None:
            break
    return rows


def _row_field(row, name: str):
    """Pull a field from a TabularData row, tolerating attribute or dict access."""
    if hasattr(row, name):
        return getattr(row, name)
    if isinstance(row, dict):
        return row.get(name)
    return None


def _row_readings(row) -> dict:
    data = _row_field(row, "data")
    if data is None:
        return {}
    # TabularData rows may expose .data as either a Struct-like with .readings
    # or as a plain dict; getattr handles both without attribute-typing pain.
    readings = getattr(data, "readings", None)
    if readings is not None:
        return readings or {}
    if isinstance(data, dict):
        return data.get("readings") or {}
    return {}


def rows_to_frames(rows: list, time_field: str) -> tuple[pd.DataFrame, pd.DataFrame]:
    """Pivot reading records into (cpu_pct_df, temp_df).

    Each frame is indexed by the chosen time field (tz-aware UTC); columns are
    the per-core keys from the readings (e.g. "0".."31" for Intel coretemp,
    "Tdie"/"Tccd1" for AMD k10temp).
    """
    cpu_records: list[dict] = []
    temp_records: list[dict] = []

    for row in rows:
        ts = _row_field(row, time_field)
        if ts is None:
            continue
        if isinstance(ts, datetime) and ts.tzinfo is None:
            ts = ts.replace(tzinfo=timezone.utc)

        readings = _row_readings(row)
        per_cpu = readings.get("cpu_pct_per_core") or {}
        per_temp = readings.get("cpu_temp_per_core_c") or {}
        if per_cpu:
            cpu_records.append({"_t": ts, **per_cpu})
        if per_temp:
            temp_records.append({"_t": ts, **per_temp})

    cpu_df = (pd.DataFrame(cpu_records).set_index("_t").sort_index()
              if cpu_records else pd.DataFrame())
    temp_df = (pd.DataFrame(temp_records).set_index("_t").sort_index()
               if temp_records else pd.DataFrame())
    return cpu_df, temp_df


def bucket_clipped_to_phases(
    df: pd.DataFrame, *, bucket: str, agg: str, phases: list[Phase],
) -> pd.DataFrame:
    """Resample within each phase window so buckets don't straddle phase edges."""
    if df.empty:
        return df
    pieces = []
    for ph in phases:
        sl = df[(df.index >= ph.started_at) & (df.index < ph.finished_at)]
        if sl.empty:
            continue
        # origin=phase start aligns bucket edges to the phase boundary.
        pieces.append(sl.resample(bucket, origin=ph.started_at).agg(agg))
    if not pieces:
        return pd.DataFrame()
    return pd.concat(pieces).sort_index()


def _sort_columns_numerically(columns) -> list[str] | None:
    """Sort columns by integer value if all keys parse, else None."""
    try:
        return sorted(columns, key=int)
    except ValueError:
        return None


def _plot_panel(ax, df: pd.DataFrame, *, ylabel: str, color_label: str):
    if df.empty:
        ax.text(0.5, 0.5, f"no {ylabel} data", ha="center", va="center",
                transform=ax.transAxes, fontsize=10, alpha=0.6)
        ax.set_ylabel(ylabel)
        return

    cols = list(df.columns)
    sorted_cols = _sort_columns_numerically(cols)
    if sorted_cols is not None:
        # sequential: viridis indexed by integer order; colorbar instead of legend
        cmap = mpl.colormaps["viridis"].resampled(len(sorted_cols))
        for i, col in enumerate(sorted_cols):
            ax.plot(df.index, df[col], color=cmap(i),
                    linewidth=0.8, alpha=0.55, label=col)
        norm = mpl.colors.Normalize(vmin=0, vmax=len(sorted_cols) - 1)
        sm = mpl.cm.ScalarMappable(cmap=cmap, norm=norm)
        sm.set_array([])
        cb = plt.colorbar(sm, ax=ax, pad=0.02, fraction=0.02)
        cb.set_label(color_label, rotation=90, labelpad=4)
        cb.set_ticks([0, len(sorted_cols) - 1])
        cb.set_ticklabels([sorted_cols[0], sorted_cols[-1]])
    else:
        # categorical: small N (e.g. AMD Tdie/Tccd*); legend works
        for col in cols:
            ax.plot(df.index, df[col], linewidth=0.9, alpha=0.75, label=col)
        ax.legend(loc="upper right", fontsize=8, ncol=min(4, len(cols)))

    ax.set_ylabel(ylabel)
    ax.grid(True, alpha=0.3)


def _draw_phases(ax, phases: list[Phase], *, label_top: bool):
    """Shade phase regions; optionally label them at the top of the panel."""
    palette = plt.get_cmap("tab10").colors
    y_lim = ax.get_ylim()
    for i, ph in enumerate(phases):
        color = palette[i % len(palette)]
        ax.axvspan(ph.started_at, ph.finished_at, alpha=0.13, color=color, zorder=0)
        if label_top:
            mid = ph.started_at + (ph.finished_at - ph.started_at) / 2
            ax.text(mid, y_lim[1], f" {ph.name}",
                    ha="center", va="top", fontsize=8, alpha=0.75)
    ax.set_ylim(y_lim)


def render(
    cpu_df: pd.DataFrame,
    temp_df: pd.DataFrame,
    phases: list[Phase],
    *,
    out: Path,
    title_suffix: str,
):
    fig, (ax_cpu, ax_temp) = plt.subplots(2, 1, figsize=(14, 8), sharex=True)
    fig.suptitle(f"workload-sensor • {title_suffix}", fontsize=12)

    _plot_panel(ax_cpu, cpu_df, ylabel="CPU %", color_label="core")
    _plot_panel(ax_temp, temp_df, ylabel="°C", color_label="sensor")

    _draw_phases(ax_cpu, phases, label_top=True)
    _draw_phases(ax_temp, phases, label_top=False)

    ax_temp.xaxis.set_major_formatter(mdates.DateFormatter("%H:%M:%S"))
    ax_temp.set_xlabel("time (UTC)")

    fig.tight_layout()
    fig.savefig(out, dpi=120)
    print(f"wrote {out}", file=sys.stderr)


async def main_async(args: argparse.Namespace) -> int:
    if not args.timeline.exists():
        raise SystemExit(f"timeline not found: {args.timeline}")

    api_key = require_env("VIAM_API_KEY")
    api_key_id = require_env("VIAM_API_KEY_ID")

    machine = resolve_machine(args.viam_cli_data, args.machine)
    started_at, finished_at, phases = load_timeline(args.timeline)

    print(
        f"machine={machine.part_name} part_id={machine.part_id}\n"
        f"window: {started_at.isoformat()} → {finished_at.isoformat()} ({len(phases)} phases)",
        file=sys.stderr,
    )

    dial_options = DialOptions(
        auth_entity=api_key_id,
        credentials=Credentials(type="api-key", payload=api_key),
    )
    client = await ViamClient.create_from_dial_options(dial_options)
    try:
        rows = await fetch_readings(
            client,
            machine=machine,
            component_name=args.component_name,
            started_at=started_at,
            finished_at=finished_at,
        )
    finally:
        client.close()

    print(f"fetched {len(rows)} readings", file=sys.stderr)
    if not rows:
        raise SystemExit(
            "no readings in run window — wrong machine, wrong component name, "
            "wrong --time-field, or data capture not enabled on the sensor?"
        )

    cpu_df, temp_df = rows_to_frames(rows, time_field=args.time_field)
    cpu_b = bucket_clipped_to_phases(cpu_df, bucket=args.bucket, agg=args.agg, phases=phases)
    temp_b = bucket_clipped_to_phases(temp_df, bucket=args.bucket, agg=args.agg, phases=phases)

    print(
        f"cpu: {cpu_b.shape[0]} rows × {cpu_b.shape[1]} cores; "
        f"temp: {temp_b.shape[0]} rows × {temp_b.shape[1]} sensors",
        file=sys.stderr,
    )

    render(
        cpu_b, temp_b, phases,
        out=args.out,
        title_suffix=f"{machine.part_name} • {args.bucket} {args.agg} buckets",
    )
    return 0


def main():
    args = parse_args()
    sys.exit(asyncio.run(main_async(args)))


if __name__ == "__main__":
    main()
