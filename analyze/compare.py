#!/usr/bin/env python3
"""Compare N runs side-by-side.

Reads the `timeline.json` + `data.json` from each run directory, computes
per-run aggregates (overview + Executing-only stats), and emits:

  - a markdown table to stdout (or --md PATH)
  - a side-by-side PNG of cpu_pct_avg and cpu_temp_max_c during Executing,
    aligned on cumulative-executing-minutes so calendar-time differences
    don't disrupt the comparison (--png PATH)

The Executing-only focus is deliberate: it's the sustained-load phase
that says the most about hardware capability and thermal headroom. For
runs with multiple Executing intervals (e.g. with Stopped/Resuming in
between), the intervals are stitched on the cumulative time axis with
the stops omitted.

Usage:
  analyze/compare.py runs/.../A runs/.../B runs/.../C
  analyze/compare.py runs/.../A runs/.../B --md compare.md --png compare.png
"""
from __future__ import annotations

import argparse
import json
import sys
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from pathlib import Path
from statistics import median

import matplotlib.pyplot as plt


@dataclass
class Phase:
    name: str
    started_at: datetime
    finished_at: datetime


@dataclass
class Run:
    dir: Path
    label: str
    machine: str
    timeline: dict
    phases: list[Phase]
    data: list[dict]


def parse_args() -> argparse.Namespace:
    p = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    p.add_argument("runs", type=Path, nargs="+",
                   help="Run directories (each must contain timeline.json and data.json)")
    p.add_argument("--md", type=Path, default=None,
                   help="Write markdown table here. Default: stdout.")
    p.add_argument("--png", type=Path, default=Path("compare.png"),
                   help="Side-by-side comparison plot. Default: compare.png in CWD.")
    return p.parse_args()


def parse_iso(s: str) -> datetime:
    t = datetime.fromisoformat(s.replace("Z", "+00:00"))
    if t.tzinfo is None:
        t = t.replace(tzinfo=timezone.utc)
    return t


def load_run(d: Path) -> Run:
    tl_path = d / "timeline.json"
    data_path = d / "data.json"
    if not tl_path.exists():
        raise SystemExit(f"missing timeline.json in {d}")
    if not data_path.exists():
        raise SystemExit(f"missing data.json in {d}; run fetch.py first")
    tl = json.loads(tl_path.read_text())
    data = json.loads(data_path.read_text())
    phases = [
        Phase(p["name"], parse_iso(p["started_at"]), parse_iso(p["finished_at"]))
        for p in tl["phases"]
    ]
    return Run(
        dir=d,
        label=tl.get("label", d.name),
        machine=tl.get("machine", "?"),
        timeline=tl,
        phases=phases,
        data=data,
    )


def executing_samples(run: Run) -> list[tuple[datetime, dict]]:
    """All rows whose time_received falls inside any phase named 'Executing'."""
    execs = [(p.started_at, p.finished_at) for p in run.phases if p.name == "Executing"]
    out = []
    for row in run.data:
        ts_val = row.get("time_received")
        if not ts_val:
            continue
        ts = parse_iso(ts_val)
        if any(s <= ts < e for s, e in execs):
            out.append((ts, row))
    return out


def stats(values: list[float]) -> dict:
    if not values:
        return {"n": 0, "median": None, "p95": None, "max": None, "mean": None}
    s = sorted(values)
    n = len(s)
    return {
        "n": n,
        "median": s[n // 2],
        "p95": s[min(n - 1, int(n * 0.95))],
        "max": s[-1],
        "mean": sum(s) / n,
    }


def fmt(x, places=1) -> str:
    if x is None:
        return "—"
    if isinstance(x, float):
        return f"{x:.{places}f}"
    return str(x)


def collect(run: Run) -> dict:
    """Per-run aggregates: overview + Executing-only distributions."""
    meta = run.timeline.get("run_metadata", {}) or {}

    total_dur = (parse_iso(run.timeline["finished_at"]) - parse_iso(run.timeline["started_at"])).total_seconds()
    exec_phases = [p for p in run.phases if p.name == "Executing"]
    exec_dur = sum((p.finished_at - p.started_at).total_seconds() for p in exec_phases)
    distance = meta.get("sanding_distance_m")
    throughput = (distance / (exec_dur / 60)) if (distance and exec_dur > 0) else None

    cpu_avg, temp_max, watts, mem = [], [], [], []
    for _, row in executing_samples(run):
        r = (row.get("data") or {}).get("readings") or {}
        if r.get("cpu_pct_avg") is not None:
            cpu_avg.append(r["cpu_pct_avg"])
        if r.get("cpu_temp_max_c") is not None:
            temp_max.append(r["cpu_temp_max_c"])
        if r.get("pkg_watts") is not None:
            watts.append(r["pkg_watts"])
        if r.get("mem_used_mb") is not None:
            mem.append(r["mem_used_mb"])

    return {
        "label": run.label,
        "machine": run.machine,
        "date": parse_iso(run.timeline["started_at"]).date().isoformat(),
        "app_version": meta.get("app_version"),
        "sanding_distance_m": distance,
        "sanding_speed_kmh": meta.get("sanding_speed_kmh"),
        "total_min": total_dur / 60,
        "exec_min": exec_dur / 60,
        "exec_intervals": len(exec_phases),
        "throughput_m_per_min": throughput,
        "cpu_pct_avg": stats(cpu_avg),
        "cpu_temp_max_c": stats(temp_max),
        "pkg_watts": stats(watts),
        "mem_used_mb": stats(mem),
    }


def render_md(rows: list[dict]) -> str:
    labels = [r["label"] for r in rows]
    cols = "| " + " | ".join(labels) + " |"
    sep = "|" + "|".join(["---"] * (len(rows) + 1)) + "|"

    def row(name: str, getter) -> str:
        cells = [fmt(getter(r)) for r in rows]
        return f"| {name} | " + " | ".join(cells) + " |"

    out = []
    out.append(f"# Comparison: {', '.join(labels)}\n")

    out.append("## Overview\n")
    out.append(f"| | {' | '.join(labels)} |")
    out.append(sep)
    out.append(row("machine", lambda r: r["machine"]))
    out.append(row("date", lambda r: r["date"]))
    out.append(row("app_version", lambda r: r["app_version"]))
    out.append(row("sanding_distance_m", lambda r: r["sanding_distance_m"]))
    out.append(row("sanding_speed_kmh", lambda r: r["sanding_speed_kmh"]))
    out.append(row("total wall-clock (min)", lambda r: r["total_min"]))
    out.append(row("executing (min)", lambda r: r["exec_min"]))
    out.append(row("executing intervals", lambda r: r["exec_intervals"]))
    out.append(row("throughput (m/min during exec)", lambda r: r["throughput_m_per_min"]))

    def dist_rows(metric: str, label: str):
        out.append(f"\n## {label} during Executing\n")
        out.append(f"| | {' | '.join(labels)} |")
        out.append(sep)
        out.append(row("median", lambda r: r[metric]["median"]))
        out.append(row("mean", lambda r: r[metric]["mean"]))
        out.append(row("p95", lambda r: r[metric]["p95"]))
        out.append(row("max", lambda r: r[metric]["max"]))
        out.append(row("samples", lambda r: r[metric]["n"]))

    dist_rows("cpu_pct_avg", "cpu_pct_avg")
    dist_rows("cpu_temp_max_c", "cpu_temp_max_c")
    dist_rows("pkg_watts", "pkg_watts")
    dist_rows("mem_used_mb", "mem_used_mb")

    return "\n".join(out) + "\n"


def render_png(runs: list[Run], out: Path):
    """Two stacked panels: cpu_pct_avg (top) and cpu_temp_max_c (bottom).
    X-axis = cumulative minutes since first Executing started, with stops
    omitted so different runs sit comparably regardless of calendar time
    or interruption pattern."""
    fig, (ax_cpu, ax_temp) = plt.subplots(2, 1, figsize=(14, 8), sharex=True)
    palette = plt.get_cmap("tab10").colors

    for i, run in enumerate(runs):
        samples = executing_samples(run)
        if not samples:
            continue
        # Sort by ts; build cumulative minutes axis with gaps between intervals collapsed.
        samples.sort(key=lambda x: x[0])
        execs = sorted([(p.started_at, p.finished_at) for p in run.phases if p.name == "Executing"])
        cum_offset = timedelta(0)
        offsets = []  # (interval_start_ts, cum_offset_to_subtract)
        for j, (s, e) in enumerate(execs):
            if j == 0:
                offsets.append((s, s))  # ref point: subtract `s`
            else:
                # cumulative time so far before this interval
                prev_e = execs[j-1][1]
                cum_offset += (s - prev_e)  # gap to skip
                offsets.append((s, s - (prev_e - execs[0][0]) - (s - prev_e) + cum_offset))
        # Simpler: walk samples, for each find which interval it's in, compute cum minutes
        def cum_minutes(ts):
            elapsed_in_execs = timedelta(0)
            for s, e in execs:
                if ts < s:
                    break
                if ts < e:
                    elapsed_in_execs += (ts - s)
                    break
                elapsed_in_execs += (e - s)
            return elapsed_in_execs.total_seconds() / 60

        xs = [cum_minutes(ts) for ts, _ in samples]
        cpu_ys = []
        temp_ys = []
        for _, row in samples:
            r = (row.get("data") or {}).get("readings") or {}
            cpu_ys.append(r.get("cpu_pct_avg"))
            temp_ys.append(r.get("cpu_temp_max_c"))

        color = palette[i % len(palette)]
        ax_cpu.plot(xs, cpu_ys, label=run.label, color=color, linewidth=0.9, alpha=0.85)
        ax_temp.plot(xs, temp_ys, label=run.label, color=color, linewidth=0.9, alpha=0.85)

    ax_cpu.set_ylabel("cpu_pct_avg")
    ax_cpu.grid(True, alpha=0.3)
    ax_cpu.legend(loc="upper right", fontsize=9)
    ax_temp.set_ylabel("cpu_temp_max_c (°C)")
    ax_temp.set_xlabel("cumulative executing time (min; stops omitted)")
    ax_temp.grid(True, alpha=0.3)

    fig.suptitle("Executing-phase comparison • cpu_pct_avg and cpu_temp_max_c",
                 fontsize=12)
    fig.tight_layout()
    fig.savefig(out, dpi=120)
    print(f"wrote {out}", file=sys.stderr)


def main() -> int:
    args = parse_args()
    runs = [load_run(d) for d in args.runs]
    aggs = [collect(r) for r in runs]
    md = render_md(aggs)
    if args.md:
        args.md.write_text(md)
        print(f"wrote {args.md}", file=sys.stderr)
    else:
        print(md)
    render_png(runs, args.png)
    return 0


if __name__ == "__main__":
    sys.exit(main())
