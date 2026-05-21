#!/usr/bin/env python3
"""Render per-core CPU% and per-core temperature time-series with stress-test phase callouts.

Reads a `timeline.json` (from the stress-test orchestrator), queries the Viam
data service for the corresponding workload-sensor readings within the run
window, buckets them, and saves a PNG with two stacked panels (CPU% on top,
temperature on bottom) and translucent shaded regions marking each phase.

Auth + identity (all env vars):
  VIAM_API_KEY         org-level API key (create at app.viam.com, Organization → API keys)
  VIAM_API_KEY_ID      the corresponding key ID
  VIAM_PART_ID         the machine-part ID whose sensor data to query

The `viam` CLI's browser-flow login token is *not* the same as an SDK API key.

Usage:
  analyze/graph.py timeline.json
  analyze/graph.py /path/to/timeline.json --bucket 5s --agg mean --out run-1.png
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
from viam.app.viam_client import ViamClient
from viam.utils import create_filter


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
    p.add_argument("--bucket", default="10s",
                   help="Resample bucket size (pandas offset alias). Default: 10s")
    p.add_argument("--agg", default="max",
                   choices=["max", "mean", "min", "median"],
                   help="Aggregator within each bucket. Default: max")
    p.add_argument("--component-name", default=None,
                   help="Resource name of the workload sensor in the machine config. "
                        "Defaults to 'component_name' in timeline.json, else 'workload-sensor'.")
    p.add_argument("--time-field", default="time_received",
                   choices=["time_received", "time_requested"],
                   help="Which timestamp to plot against. Default: time_received")
    p.add_argument("--out", type=Path, default=None,
                   help="Output PNG path. Default: graph.png alongside the timeline.")
    return p.parse_args()


def require_env(name: str, *, hint: str = "") -> str:
    val = os.environ.get(name)
    if not val:
        msg = f"missing required env var {name}."
        if hint:
            msg += f" {hint}"
        raise SystemExit(msg)
    return val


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
    part_id: str,
    component_name: str,
    started_at: datetime,
    finished_at: datetime,
) -> list:
    """Query Viam's data service for sensor readings in the run window.

    Paginates internally until the service stops returning rows. Returns a
    list of `DataClient.TabularData` instances (each carries `.data`,
    `.time_received`, `.time_requested`).

    `part_id` alone scopes to one machine; the API key in env is already
    org-scoped, so additional organization/location filtering is redundant.
    """
    filt = create_filter(
        component_name=component_name,
        component_type="rdk:component:sensor",
        method="Readings",
        part_id=part_id,
        start_time=started_at.astimezone(timezone.utc),
        end_time=finished_at.astimezone(timezone.utc),
    )

    rows: list = []
    last = None
    while True:
        chunk, _, last = await client.data_client.tabular_data_by_filter(
            filter=filt, last=last,
        )
        if not chunk:
            break
        rows.extend(chunk)
    return rows


def tabular_data_to_dict(row) -> dict:
    """Serialize a live `TabularData` instance into the on-disk JSON shape
    used by fetch.py — keeps live-fetch and cached-fetch paths uniform."""
    return {
        "time_received": row.time_received.isoformat(),
        "time_requested": row.time_requested.isoformat() if row.time_requested else None,
        "data": row.data,
    }


def rows_to_frames(rows: list, time_field: str) -> tuple[pd.DataFrame, pd.DataFrame]:
    """Pivot reading records into (cpu_pct_df, temp_df).

    Operates on the on-disk dict shape (`{time_received, time_requested,
    data}` with timestamps as ISO strings) — both fetch.py's data.json and
    a live fetch converted via `tabular_data_to_dict` feed the same path.

    Each frame is indexed by the chosen time field (tz-aware UTC); columns
    are the per-core keys from the readings (e.g. "0".."31" for Intel
    coretemp, "Tdie"/"Tccd1" for AMD k10temp).
    """
    cpu_records: list[dict] = []
    temp_records: list[dict] = []

    for row in rows:
        ts_val = row.get(time_field)
        if not ts_val:
            continue
        ts = datetime.fromisoformat(ts_val.replace("Z", "+00:00"))
        if ts.tzinfo is None:
            ts = ts.replace(tzinfo=timezone.utc)
        readings = (row.get("data") or {}).get("readings") or {}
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
    label: str | None = None,
):
    fig, (ax_cpu, ax_temp) = plt.subplots(2, 1, figsize=(14, 8), sharex=True)
    title_parts = ["workload-sensor"]
    if label:
        title_parts.append(label)
    title_parts.append(title_suffix)
    fig.suptitle(" • ".join(title_parts), fontsize=12)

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

    out_path = args.out or args.timeline.parent / "graph.png"
    started_at, finished_at, phases = load_timeline(args.timeline)
    timeline_raw = json.loads(args.timeline.read_text())
    component_name = (
        args.component_name
        or timeline_raw.get("component_name")
        or "workload-sensor"
    )
    label = timeline_raw.get("label", "(unlabeled)")

    data_path = args.timeline.parent / "data.json"
    rows: list[dict]
    if data_path.exists():
        rows = json.loads(data_path.read_text())
        print(
            f"label={label}\n"
            f"using cached {data_path} ({len(rows)} rows)\n"
            f"window: {started_at.isoformat()} → {finished_at.isoformat()} ({len(phases)} phases)",
            file=sys.stderr,
        )
    else:
        auth_hint = (
            "create one at app.viam.com (Organization → API keys), then export "
            "VIAM_API_KEY, VIAM_API_KEY_ID, and VIAM_PART_ID. "
            "note: `viam login` (browser flow) is not the same as an SDK API key."
        )
        require_env("VIAM_API_KEY", hint=auth_hint)
        require_env("VIAM_API_KEY_ID", hint=auth_hint)
        env_part_id = require_env("VIAM_PART_ID", hint=auth_hint)
        part_id = timeline_raw.get("part_id", env_part_id)

        print(
            f"label={label}\n"
            f"no cached data; fetching live\n"
            f"part_id={part_id} component={component_name}\n"
            f"window: {started_at.isoformat()} → {finished_at.isoformat()} ({len(phases)} phases)",
            file=sys.stderr,
        )
        async with await ViamClient.create_from_env_vars() as client:
            raw_rows = await fetch_readings(
                client,
                part_id=part_id,
                component_name=component_name,
                started_at=started_at,
                finished_at=finished_at,
            )
        rows = [tabular_data_to_dict(r) for r in raw_rows]
        data_path.write_text(json.dumps(rows))
        print(f"fetched {len(rows)} readings, cached → {data_path}", file=sys.stderr)

    if not rows:
        raise SystemExit(
            "no readings in run window — wrong part_id, wrong component name, "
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
        out=out_path,
        title_suffix=f"{args.bucket} {args.agg} buckets",
        label=timeline_raw.get("label"),
    )
    return 0


def main():
    args = parse_args()
    sys.exit(asyncio.run(main_async(args)))


if __name__ == "__main__":
    main()
