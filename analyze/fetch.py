#!/usr/bin/env python3
"""Fetch workload-sensor data for a run window into a local data.json.

Splits the slow network fetch from rendering: graph.py can then iterate on
bucket / agg / styling without re-querying the Viam data service.

Reads `timeline.json` for the run window + part identity, paginates the
data service over [started_at, finished_at), and writes the rows to
`data.json` alongside the timeline. Subsequent graph.py invocations
read from disk.

Auth + identity (env vars; same as graph.py):
  VIAM_API_KEY         org-level API key (app.viam.com → Organization → API keys)
  VIAM_API_KEY_ID      the corresponding key ID
  VIAM_PART_ID         the machine-part ID whose sensor data to query
                       (overridden by `part_id` in timeline.json if present)

Usage:
  analyze/fetch.py runs/<machine>/<run>/timeline.json
  analyze/fetch.py runs/<machine>/<run>/timeline.json --component-name workload-sensor
  analyze/fetch.py runs/<machine>/<run>/timeline.json --force      # re-fetch even if data.json exists
"""
from __future__ import annotations

import argparse
import asyncio
import json
import os
import sys
from datetime import datetime, timezone
from pathlib import Path

from viam.app.viam_client import ViamClient
from viam.utils import create_filter


def parse_args() -> argparse.Namespace:
    p = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    p.add_argument("timeline", type=Path, help="Path to timeline.json")
    p.add_argument("--component-name", default=None,
                   help="Sensor resource name. Defaults to 'component_name' in timeline.json, "
                        "else 'workload-sensor'.")
    p.add_argument("--out", type=Path, default=None,
                   help="Output JSON path. Default: data.json alongside the timeline.")
    p.add_argument("--force", action="store_true",
                   help="Re-fetch and overwrite even if data.json already exists.")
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


def resolve_component_name(cli_value: str | None, timeline: dict) -> str:
    if cli_value:
        return cli_value
    if "component_name" in timeline:
        return timeline["component_name"]
    return "workload-sensor"


async def fetch_rows(
    client: ViamClient,
    *,
    part_id: str,
    component_name: str,
    started_at: datetime,
    finished_at: datetime,
) -> list:
    """Paginate tabular_data_by_filter until the service stops returning rows.

    Returns a list of `TabularData` instances; the caller converts to the
    on-disk JSON shape via `row_to_dict`.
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


def row_to_dict(row) -> dict:
    """Serialize one TabularData into the on-disk JSON shape.

    Matches the relevant subset of Brad's MQL-output shape so graph.py
    (and any downstream tools) can read fetch.py output and MQL output
    interchangeably. Timestamps are ISO strings to keep the file
    JSON-portable (no custom encoders, no BSON).
    """
    return {
        "time_received": row.time_received.isoformat(),
        "time_requested": row.time_requested.isoformat() if row.time_requested else None,
        "data": row.data,
    }


async def main_async(args: argparse.Namespace) -> int:
    if not args.timeline.exists():
        raise SystemExit(f"timeline not found: {args.timeline}")

    out = args.out or args.timeline.parent / "data.json"
    if out.exists() and not args.force:
        try:
            existing = json.loads(out.read_text())
            n = len(existing)
        except Exception:
            n = "?"
        print(
            f"data.json already exists ({n} rows); pass --force to re-fetch.\n"
            f"  {out}",
            file=sys.stderr,
        )
        return 0

    auth_hint = (
        "create one at app.viam.com (Organization → API keys), then export "
        "VIAM_API_KEY, VIAM_API_KEY_ID, and VIAM_PART_ID."
    )
    require_env("VIAM_API_KEY", hint=auth_hint)
    require_env("VIAM_API_KEY_ID", hint=auth_hint)
    env_part_id = require_env("VIAM_PART_ID", hint=auth_hint)

    timeline = json.loads(args.timeline.read_text())
    part_id = timeline.get("part_id", env_part_id)
    component_name = resolve_component_name(args.component_name, timeline)
    started_at = parse_iso(timeline["started_at"])
    finished_at = parse_iso(timeline["finished_at"])
    label = timeline.get("label", "(unlabeled)")

    print(
        f"label={label}\n"
        f"part_id={part_id} component={component_name}\n"
        f"window: {started_at.isoformat()} → {finished_at.isoformat()}",
        file=sys.stderr,
    )

    async with await ViamClient.create_from_env_vars() as client:
        rows = await fetch_rows(
            client,
            part_id=part_id,
            component_name=component_name,
            started_at=started_at,
            finished_at=finished_at,
        )

    serializable = [row_to_dict(r) for r in rows]
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(json.dumps(serializable))
    print(f"wrote {len(serializable)} rows → {out}", file=sys.stderr)
    return 0


def main():
    args = parse_args()
    sys.exit(asyncio.run(main_async(args)))


if __name__ == "__main__":
    main()
