"""Command-line interface: scan / search / sessions / show / export / delete / archive / models / serve / web / stop / service / config / status / mcp."""
from __future__ import annotations

import dataclasses
import datetime as _dt
import json
import os
import re
import sys
import time
import webbrowser
from contextlib import contextmanager
from pathlib import Path
from typing import Any, Iterator, Optional

import typer
from rich.console import Console
from rich.markup import escape as rich_escape
from rich.panel import Panel
from rich.table import Table

from . import AGENTS, __version__, daemon, exporter, reader, search as search_mod, service
from .archive import (
    SENTINEL_FILENAME,
    ArchiveError,
    ArchiveOfflineError,
    dedup_archives,
    ensure_archive_root,
    export_batch,
    pack_transfer,
    probe_mount,
    purge_cloud,
    read_ledger,
    receive_batch,
    resolve_bundle_path,
    verify_bundle,
)
from .archive.collectors import (
    ArchiveOptions,
    clean_caches,
    delete_sessions,
    plan_archive,
    plan_delete,
    purge_sources_for_batch,
    restore_session,
    run_archive,
)
from .config import (
    Config,
    default_config_path,
    format_scalar,
    get_config_entry,
    inspect_config,
    load_config,
    resolve_config_path,
    set_archive_mount,
    set_config_value,
    unset_archive_mount,
    unset_config_value,
    write_default_config,
)
from .index import Index
from .scanner import resolve_or_refresh, scan_config

app = typer.Typer(
    name="sessiondex",
    help="Local full-text search & export over AI coding-agent session histories.",
    no_args_is_help=True,
    add_completion=False,
)
service_app = typer.Typer(
    name="service",
    help="Manage the local background service and cross-platform login autostart.",
    no_args_is_help=True,
    add_completion=False,
)
archive_app = typer.Typer(
    name="archive",
    help="Lossless .sdx session archiving, transfer, verification, and lifecycle management.",
    no_args_is_help=True,
    add_completion=False,
)
app.add_typer(service_app, name="service")
app.add_typer(archive_app, name="archive")
console = Console()
err = Console(stderr=True)

_MARK = re.compile(r"</?mark>")
_DURATION_RE = re.compile(
    r"^\s*(\d+(?:\.\d+)?)\s*(s|sec|secs|m|min|mins|h|hr|hrs|d|day|days|w|wk|wks|week|weeks|mo|month|months|y|yr|yrs|year|years)?\s*$",
    re.IGNORECASE,
)
_SIZE_RE = re.compile(
    r"^\s*(\d+(?:\.\d+)?)\s*(b|k|kb|kib|m|mb|mib|g|gb|gib|t|tb|tib)?\s*$",
    re.IGNORECASE,
)


@contextmanager
def _open_index(cfg: Config | None = None) -> Iterator[Index]:
    eff_cfg = cfg if cfg is not None else load_config()
    if not eff_cfg.index_path.exists():
        err.print(
            f"[yellow]index not found at {rich_escape(str(eff_cfg.index_path))};"
            " start the local service with `sessiondex service ensure` or run `sessiondex scan` first[/yellow]"
        )
        raise typer.Exit(1)
    idx = Index(eff_cfg.index_path)
    try:
        yield idx
    finally:
        idx.close()


def _parse_duration_days(raw: str) -> float:
    """Parse a human duration such as ``30d``, ``12h``, ``2w``, ``90d`` into days."""
    m = _DURATION_RE.fullmatch(str(raw or ""))
    if not m:
        raise ValueError(
            f"invalid duration {raw!r}; expected e.g. 30d, 12h, 2w, 90d, 6mo"
        )
    val = float(m.group(1))
    unit = (m.group(2) or "d").lower()
    if unit in ("s", "sec", "secs"):
        return val / 86400.0
    if unit in ("m", "min", "mins"):
        return val / 1440.0
    if unit in ("h", "hr", "hrs"):
        return val / 24.0
    if unit in ("d", "day", "days"):
        return val
    if unit in ("w", "wk", "wks", "week", "weeks"):
        return val * 7.0
    if unit in ("mo", "month", "months"):
        return val * 30.0
    if unit in ("y", "yr", "yrs", "year", "years"):
        return val * 365.0
    raise ValueError(f"unsupported duration unit in {raw!r}")


def _parse_size_bytes(raw: str) -> int:
    """Parse a human byte size such as ``10M``, ``500K``, ``1.5G``, ``4096``."""
    m = _SIZE_RE.fullmatch(str(raw or ""))
    if not m:
        raise ValueError(f"invalid size {raw!r}; expected e.g. 500K, 10M, 1G, 4096")
    val = float(m.group(1))
    unit = (m.group(2) or "b").lower()
    mult = {
        "b": 1,
        "k": 1024,
        "kb": 1024,
        "kib": 1024,
        "m": 1024**2,
        "mb": 1024**2,
        "mib": 1024**2,
        "g": 1024**3,
        "gb": 1024**3,
        "gib": 1024**3,
        "t": 1024**4,
        "tb": 1024**4,
        "tib": 1024**4,
    }[unit]
    return int(val * mult)


def _fmt_bytes(n: int | float | None) -> str:
    v = float(n or 0)
    if v < 1024:
        return f"{int(v)} B"
    for unit in ("KiB", "MiB", "GiB", "TiB"):
        v /= 1024.0
        if v < 1024.0 or unit == "TiB":
            return f"{v:.1f} {unit}"
    return f"{v:.1f} TiB"


def _fmt_ts_ms(ts_ms: int | None) -> str:
    if not ts_ms:
        return "-"
    try:
        return (
            _dt.datetime.fromtimestamp(int(ts_ms) / 1000.0, tz=_dt.timezone.utc)
            .astimezone()
            .strftime("%Y-%m-%d %H:%M")
        )
    except (OSError, OverflowError, ValueError):
        return "-"


def _walk_sdx_bundles(root: Path) -> list[Path]:
    out: list[Path] = []
    if not root.is_dir():
        return out
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(d for d in dirnames if d not in (".staging", "transfers"))
        for fname in sorted(filenames):
            if fname.endswith(".sdx"):
                out.append(Path(dirpath) / fname)
    return out


def _confirm_destructive(prompt: str, *, yes: bool) -> None:
    """Require explicit ``--yes`` in non-interactive mode or interactive confirmation."""
    if yes:
        return
    if sys.stdin is None or not sys.stdin.isatty():
        err.print(
            "[red]refusing destructive operation in non-interactive mode; "
            "re-run with --yes to confirm[/red]"
        )
        raise typer.Exit(2)
    if not typer.confirm(prompt, default=False):
        err.print("[yellow]aborted[/yellow]")
        raise typer.Exit(1)


def _print_offline_error(
    exc: ArchiveOfflineError, idx: Index | None = None
) -> None:
    mount_id = exc.mount_id
    label = exc.label
    root_path = exc.root_path
    if idx is not None and mount_id and (not root_path or not label or label == mount_id):
        try:
            mrow = idx.get_archive_mount(mount_id)
        except Exception:  # noqa: BLE001
            mrow = None
        if mrow:
            if not root_path and mrow.get("root_path"):
                root_path = str(mrow["root_path"])
            if (not label or label == mount_id) and mrow.get("label"):
                label = str(mrow["label"])
    desc = label or mount_id or "unknown"
    err.print(
        f"[red]archive mount offline:[/red] {rich_escape(desc)}"
        f" (mount_id={rich_escape(mount_id or '-')},"
        f" path={rich_escape(root_path or '-')})"
    )
    err.print(f"[yellow]{rich_escape(str(exc))}[/yellow]")


def _norm_mount_path(path: Path | str) -> str:
    try:
        return str(Path(path).expanduser().resolve(strict=False))
    except OSError:
        return str(path)


def _collect_archive_mounts_summary(
    cfg: Config, idx: Index | None = None
) -> list[dict[str, Any]]:
    """Combine live-probed configured mounts with indexed mount counts and on-disk bundle counts."""
    db_mounts = idx.list_archive_mounts() if idx is not None else []
    db_by_id = {m["mount_id"]: m for m in db_mounts}
    db_by_path: dict[str, dict[str, Any]] = {}
    for m in db_mounts:
        if m.get("root_path"):
            db_by_path[_norm_mount_path(m["root_path"])] = m

    seen_db_ids: set[str] = set()
    rows: list[dict[str, Any]] = []

    for probed in cfg.resolved_archive_mounts():
        db_row = db_by_id.get(probed.mount_id)
        if db_row is None and not probed.online:
            cand = db_by_path.get(_norm_mount_path(probed.root_path))
            if cand is not None and cand["mount_id"] not in seen_db_ids:
                db_row = cand

        eff_id = (
            str(db_row["mount_id"])
            if (db_row is not None and not probed.online)
            else probed.mount_id
        )
        eff_label = (
            probed.label
            if probed.online
            else (
                str(db_row["label"])
                if (db_row and db_row.get("label"))
                else probed.label
            )
        )
        if db_row is not None:
            seen_db_ids.add(str(db_row["mount_id"]))

        bundles_count = 0
        bundle_bytes = 0
        if probed.online:
            for bp in _walk_sdx_bundles(probed.root_path):
                bundles_count += 1
                try:
                    bundle_bytes += bp.stat().st_size
                except OSError:
                    pass

        rows.append(
            {
                "mount_id": eff_id,
                "label": eff_label,
                "root_path": str(probed.root_path),
                "removable": bool(probed.removable),
                "primary": bool(probed.primary),
                "online": bool(probed.online),
                "last_seen_ts": int(db_row["last_seen_ts"]) if db_row else 0,
                "sessions": int(db_row["sessions"]) if db_row else 0,
                "bundles": bundles_count,
                "bundle_bytes": bundle_bytes,
            }
        )

    for db_row in db_mounts:
        mid = str(db_row["mount_id"])
        if mid in seen_db_ids:
            continue
        rows.append(
            {
                "mount_id": mid,
                "label": str(db_row.get("label") or ""),
                "root_path": str(db_row.get("root_path") or ""),
                "removable": bool(db_row.get("removable")),
                "primary": False,
                "online": False,
                "last_seen_ts": int(db_row.get("last_seen_ts") or 0),
                "sessions": int(db_row.get("sessions") or 0),
                "bundles": 0,
                "bundle_bytes": 0,
            }
        )

    rows.sort(
        key=lambda m: (
            0 if m.get("primary") else 1,
            0 if m.get("online") else 1,
            1 if m.get("removable") else 0,
            str(m.get("mount_id") or ""),
        )
    )
    return rows


def _cfg_with_archive_dir(cfg: Config, archive_dir: Path) -> Config:
    if _norm_mount_path(archive_dir) == _norm_mount_path(cfg.effective_archive_dir()):
        return cfg
    return dataclasses.replace(cfg, archive_dir=archive_dir)


def _build_archive_options(
    cfg: Config,
    *,
    include_antigravity_db: bool | None = None,
    include_opencode_events: bool | None = None,
    include_kimi_server_events: bool | None = None,
    compression_level: int | None = None,
    frame_target_kb: int | None = None,
    active_grace_seconds: int = 300,
    force_online_sqlite: bool = False,
) -> ArchiveOptions:
    return ArchiveOptions(
        include_antigravity_db=(
            cfg.archive_include_antigravity_db
            if include_antigravity_db is None
            else bool(include_antigravity_db)
        ),
        include_opencode_events=(
            cfg.archive_include_opencode_events
            if include_opencode_events is None
            else bool(include_opencode_events)
        ),
        include_kimi_server_events=(
            cfg.archive_include_kimi_server_events
            if include_kimi_server_events is None
            else bool(include_kimi_server_events)
        ),
        compression_level=(
            cfg.archive_compression_level
            if compression_level is None
            else int(compression_level)
        ),
        frame_target_kb=(
            cfg.archive_frame_target_kb
            if frame_target_kb is None
            else int(frame_target_kb)
        ),
        active_grace_seconds=max(0, int(active_grace_seconds)),
        force_online_sqlite=bool(force_online_sqlite),
    )


def _split_csv(values: Optional[list[str]]) -> list[str] | None:
    if not values:
        return None
    out: list[str] = []
    for raw in values:
        for item in raw.split(","):
            s = item.strip()
            if s:
                out.append(s)
    return out or None


def _parse_dates(date_from: Optional[str], date_to: Optional[str]):
    try:
        return (
            search_mod.parse_date(date_from) if date_from else None,
            search_mod.parse_date(date_to, end=True) if date_to else None,
        )
    except ValueError as exc:
        err.print(f"[red]{exc}[/red]")
        raise typer.Exit(2) from None


def _print_json(data: object) -> None:
    """Write clean UTF-8 JSON directly to stdout (no Rich wrapping or ANSI)."""
    sys.stdout.write(json.dumps(data, ensure_ascii=False, indent=2, default=str) + "\n")


def _fmt_tok(n: int | None) -> str:
    v = int(n or 0)
    if v <= 0:
        return "-"
    if v >= 1_000_000:
        return f"{v / 1_000_000:.2f}M"
    if v >= 10_000:
        return f"{v / 1_000:.1f}k"
    if v >= 1_000:
        return f"{v / 1_000:.2f}k"
    return str(v)


def _fmt_pct(rate: float | None) -> str:
    return f"{rate * 100:.0f}%" if rate is not None else "-"


def _fmt_cost(cost: float | None) -> str:
    if cost is None or float(cost) <= 0:
        return "-"
    return f"${float(cost):.4f}" if float(cost) < 1 else f"${float(cost):.2f}"


@app.command()
def scan(
    full: bool = typer.Option(False, "--full", help="rebuild the index (or specified agents) from scratch"),
    agent: Optional[list[str]] = typer.Option(
        None, "--agent", "-a", help="limit scan to these agents (repeatable or comma-separated)"
    ),
    prune: bool = typer.Option(
        False, "--prune", help="remove watermarks/messages for deleted source files"
    ),
    archive_only: bool = typer.Option(
        False, "--archive-only", help="scan only configured .sdx archive mounts (skip live providers)"
    ),
    quiet: bool = typer.Option(False, "--quiet", "-q"),
) -> None:
    """Scan agent session directories and `.sdx` archive mounts to update the index incrementally."""
    cfg = load_config()
    progress = None if quiet else (lambda msg: err.print(f"[dim]{rich_escape(msg)}[/dim]"))
    stats = scan_config(
        cfg,
        full=full,
        only=_split_csv(agent),
        prune=prune,
        archive_only=archive_only,
        progress=progress,
    )
    table = Table(title="scan complete")
    table.add_column("agent")
    table.add_column("sessions", justify="right")
    table.add_column("sources", justify="right")
    table.add_column("skipped", justify="right")
    table.add_column("messages", justify="right")
    table.add_column("errors", justify="right")
    for name, s in sorted(stats.agents.items()):
        table.add_row(
            name, str(s["sessions"]), str(s["sources_scanned"]),
            str(s["sources_skipped"]), str(s["messages"]), str(s["errors"]),
        )
    if stats.archive:
        a = stats.archive
        m_label = f"archive ({a.get('mounts_online', 0)} online"
        if a.get("mounts_offline"):
            m_label += f", {a['mounts_offline']} offline"
        m_label += ")"
        table.add_row(
            m_label,
            str(a.get("sessions", 0)),
            str(a.get("sources_scanned", 0)),
            str(a.get("sources_skipped", 0)),
            str(a.get("messages", 0)),
            str(a.get("errors", 0)),
        )
    console.print(table)
    console.print(
        f"[green]{stats.total_messages}[/green] messages indexed in"
        f" {stats.duration_s:.1f}s -> {rich_escape(str(cfg.index_path))}"
    )


def _print_result_notes(result: dict) -> None:
    """Echo the diagnostics the JSON output carries (relaxed match, per-term
    hits, stale-index hint) under the human table."""
    if result.get("note"):
        console.print(f"[dim]note: {rich_escape(result['note'])}[/dim]")
    if result.get("term_hits"):
        hits = ", ".join(f"{k}={v}" for k, v in result["term_hits"].items())
        console.print(f"[dim]term hits: {rich_escape(hits)}[/dim]")
    hint = (result.get("index") or {}).get("hint")
    if hint:
        console.print(f"[yellow]{rich_escape(hint)}[/yellow]")


def _resolve_or_exit(idx: Index, agent: str, session_id: str, cfg: Config) -> dict:
    """Resolve a session id with one automatic incremental rescan on a miss,
    or print actionable diagnostics (including relocated archive stubs) and exit."""
    try:
        row, scanned = resolve_or_refresh(idx, agent, session_id, cfg=cfg)
    except ValueError as exc:
        err.print(f"[red]{exc}[/red]")
        raise typer.Exit(2) from None
    if row is not None:
        return row
    payload = search_mod.not_found_payload(idx, agent, session_id, scanned, cfg=cfg)
    err.print(f"[red]{rich_escape(payload['error'])}[/red]")
    if payload.get("relocated"):
        err.print(f"[yellow]relocated: {rich_escape(payload['relocated']['message'])}[/yellow]")
    else:
        err.print(f"[yellow]{rich_escape(payload['hint'])}[/yellow]")
    if payload.get("suggestions"):
        err.print("suggestions: " + rich_escape("; ".join(payload["suggestions"])))
    raise typer.Exit(1)


@app.command()
def search(
    q: Optional[str] = typer.Argument(None, help="keyword(s), CJK supported"),
    agent: Optional[list[str]] = typer.Option(
        None, "--agent", "-a", help="agent name(s), repeatable or comma-separated"
    ),
    role: Optional[str] = typer.Option(None, "--role", "-r", help="user | assistant"),
    date_from: Optional[str] = typer.Option(
        None, "--from", help="today | yesterday | -2h | -7d | YYYY-MM-DD | ISO datetime"
    ),
    date_to: Optional[str] = typer.Option(None, "--to"),
    tool: Optional[list[str]] = typer.Option(
        None, "--tool", "-t", help="tool name(s), repeatable or comma-separated"
    ),
    model: Optional[list[str]] = typer.Option(
        None, "--model", "-m", help="model id or glob (repeatable or comma-separated)"
    ),
    fields: Optional[list[str]] = typer.Option(
        None, "--in", help="scope full-text search to fields: text, reasoning/thinking, tools, outputs"
    ),
    cwd: Optional[str] = typer.Option(None, "--cwd", help="working dir glob/prefix"),
    session: Optional[str] = typer.Option(None, "--session", help="session id"),
    subagent: Optional[bool] = typer.Option(None, "--subagent/--main-only"),
    storage: Optional[str] = typer.Option(
        None, "--storage", help="storage filter: all | live | archived"
    ),
    order: str = typer.Option("bm25", "--order", help="bm25 | ts"),
    prefer: Optional[str] = typer.Option(
        None, "--prefer", "-p", help="rank these roles first (user|assistant), no filtering"
    ),
    limit: int = typer.Option(50, "--limit", "-l"),
    offset: int = typer.Option(0, "--offset"),
    compact: bool = typer.Option(
        False, "--compact", help="with --json: slim rows (ids, role, ts, snippet) like the MCP tools"
    ),
    relaxed: bool = typer.Option(
        False, "--relaxed", help="retry a zero-hit AND query loose (tagged `relaxed`) and report per-term hits"
    ),
    include_injected: bool = typer.Option(
        False, "--include-injected",
        help="also match harness-injected user rows (environment, skill catalogs, hook output)",
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable output"),
) -> None:
    """Full-text search across indexed agent messages."""
    cfg = load_config()
    ts_from, ts_to = _parse_dates(date_from, date_to)
    with _open_index(cfg) as idx:
        try:
            result = search_mod.search_messages(
                idx, q,
                agents=_split_csv(agent),
                roles=[role] if role else None,
                ts_from=ts_from, ts_to=ts_to,
                tools=_split_csv(tool),
                models=_split_csv(model),
                fields=_split_csv(fields),
                cwd=cwd, session_id=session, subagent=subagent,
                order=order,
                prefer=[p for p in (prefer or "").split(",") if p] or None,
                limit=limit, offset=offset,
                compact=compact and as_json,
                fallback=relaxed,
                exclude_injected=not include_injected,
                storage=storage,
                cfg=cfg,
            )
            result["index"] = search_mod.index_envelope(
                idx, ts_from=ts_from, total=result.get("strict_total", result["total"])
            )
        except ValueError as exc:
            err.print(f"[red]{exc}[/red]")
            raise typer.Exit(2) from None
    if as_json:
        _print_json(result)
        return
    _print_result_notes(result)
    table = Table(title=f"{result['total']} match(es) for {rich_escape(repr(q))}")
    table.add_column("id", style="dim", justify="right")
    table.add_column("ts", style="dim")
    table.add_column("agent")
    table.add_column("role")
    table.add_column("model", max_width=20, overflow="ellipsis")
    table.add_column("session", style="cyan", max_width=30)
    table.add_column("snippet", max_width=76, overflow="ellipsis")
    for item in result["items"]:
        sess_meta = item["session"]
        ag_disp = rich_escape(item["agent"])
        if sess_meta.get("storage") == "archive":
            ag_disp += " [dim](arch)[/dim]" if sess_meta.get("archive_online", True) else " [yellow](offline)[/yellow]"
        table.add_row(
            str(item["id"]),
            (item["ts"] or "")[:19],
            ag_disp,
            "[blue]user[/blue]" if item["role"] == "user" else "[green]agent[/green]",
            rich_escape(item.get("model") or "-"),
            rich_escape((sess_meta["session_id"] or "")[-30:]),
            rich_escape(_MARK.sub("", item["snippet"]).replace("\n", " ")),
        )
    console.print(table)


@app.command("sessions")
def sessions_cmd(
    q: Optional[str] = typer.Argument(None),
    agent: Optional[list[str]] = typer.Option(
        None, "--agent", "-a", help="agent name(s), repeatable or comma-separated"
    ),
    role: Optional[str] = typer.Option(None, "--role", "-r", help="user | assistant"),
    date_from: Optional[str] = typer.Option(None, "--from"),
    date_to: Optional[str] = typer.Option(None, "--to"),
    tool: Optional[list[str]] = typer.Option(
        None, "--tool", "-t", help="tool name(s), repeatable or comma-separated"
    ),
    cwd: Optional[str] = typer.Option(None, "--cwd"),
    model: Optional[list[str]] = typer.Option(
        None, "--model", "-m", help="model id or glob (repeatable or comma-separated)"
    ),
    fields: Optional[list[str]] = typer.Option(
        None, "--in", help="scope full-text search to fields: text, reasoning/thinking, tools, outputs"
    ),
    subagent: Optional[bool] = typer.Option(None, "--subagent/--main-only"),
    storage: Optional[str] = typer.Option(
        None, "--storage", help="storage filter: all | live | archived"
    ),
    order: Optional[str] = typer.Option(None, "--order", help="bm25 | ts | tokens | misses | cost"),
    prefer: Optional[str] = typer.Option(
        None, "--prefer", "-p", help="rank these roles first (user|assistant)"
    ),
    limit: int = typer.Option(30, "--limit", "-l"),
    offset: int = typer.Option(0, "--offset"),
    compact: bool = typer.Option(
        False, "--compact", help="with --json: slim rows without token/cache telemetry"
    ),
    relaxed: bool = typer.Option(
        False, "--relaxed", help="retry a zero-hit AND query loose (tagged `relaxed`) and report per-term hits"
    ),
    include_injected: bool = typer.Option(
        False, "--include-injected",
        help="also match harness-injected user rows (environment, skill catalogs, hook output)",
    ),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """List sessions matching filters (q = any-message full-text)."""
    cfg = load_config()
    ts_from, ts_to = _parse_dates(date_from, date_to)
    with _open_index(cfg) as idx:
        try:
            result = search_mod.search_sessions(
                idx, q,
                agents=_split_csv(agent),
                roles=[role] if role else None,
                ts_from=ts_from, ts_to=ts_to,
                tools=_split_csv(tool),
                cwd=cwd, subagent=subagent,
                models=_split_csv(model),
                fields=_split_csv(fields),
                order=order,
                prefer=[p for p in (prefer or "").split(",") if p] or None,
                limit=limit, offset=offset,
                compact=compact and as_json,
                fallback=relaxed,
                exclude_injected=not include_injected,
                storage=storage,
                cfg=cfg,
            )
            result["index"] = search_mod.index_envelope(
                idx, ts_from=ts_from, total=result.get("strict_total", result["total"])
            )
        except ValueError as exc:
            err.print(f"[red]{exc}[/red]")
            raise typer.Exit(2) from None
    if as_json:
        _print_json(result)
        return
    _print_result_notes(result)
    table = Table(title=f"{result['total']} session(s)")
    table.add_column("agent")
    table.add_column("session", style="cyan", max_width=32)
    table.add_column("last activity", style="dim")
    table.add_column("msgs", justify="right")
    table.add_column("tokens", justify="right")
    table.add_column("cache", justify="right")
    table.add_column("miss", justify="right")
    table.add_column("cost", justify="right")
    table.add_column("model", max_width=20, overflow="ellipsis")
    table.add_column("title", max_width=36, overflow="ellipsis")
    for s in result["items"]:
        u = s.get("usage") or {}
        misses = int(u.get("large_cache_misses") or 0)
        ag_disp = rich_escape(s["agent"])
        if s.get("storage") == "archive":
            ag_disp += " [dim](arch)[/dim]" if s.get("archive_online", True) else " [yellow](offline)[/yellow]"
        table.add_row(
            ag_disp,
            rich_escape(s["session_id"][-32:]),
            (s.get("last_ts") or "")[:19],
            str(s["matched_messages"]),
            _fmt_tok(u.get("total_tokens")),
            _fmt_pct(u.get("cache_hit_rate")),
            f"[yellow]{misses}[/yellow]" if misses else "-",
            _fmt_cost(u.get("cost_usd")),
            rich_escape(", ".join(s.get("models") or []) or "-"),
            rich_escape(_MARK.sub("", s.get("title") or "")),
        )
    console.print(table)


@app.command()
def show(
    agent: str = typer.Argument(..., help="agent name (or 'auto' to resolve by session id)"),
    session_id: str = typer.Argument(..., help="session id (full or unambiguous prefix)"),
    role: Optional[str] = typer.Option(None, "--role", "-r", help="user | assistant"),
    subagent: Optional[bool] = typer.Option(None, "--subagent/--main-only"),
    tool: Optional[list[str]] = typer.Option(None, "--tool", "-t"),
    grep: Optional[str] = typer.Option(None, "--grep", help="filter messages matching regex/substring"),
    date_from: Optional[str] = typer.Option(None, "--from"),
    date_to: Optional[str] = typer.Option(None, "--to"),
    around: Optional[int] = typer.Option(None, "--around", help="message id to center on"),
    context: int = typer.Option(3, "--context", "-c", help="messages around --around / --grep"),
    start: Optional[int] = typer.Option(None, "--start", help="0-based start message index (inclusive)"),
    end: Optional[int] = typer.Option(None, "--end", help="0-based end message index (exclusive)"),
    tail: Optional[int] = typer.Option(None, "--tail", "--last", help="show last N matching messages"),
    offset: int = typer.Option(0, "--offset"),
    limit: int = typer.Option(20, "--limit", "-l"),
    show_all: bool = typer.Option(False, "--all", help="return all messages (ignore --limit)"),
    parts: Optional[str] = typer.Option(
        None, "--parts", "-P",
        help="content parts/preset: dialogue|compact|standard|full|tools_only or comma-separated parts",
    ),
    fmt: Optional[str] = typer.Option(
        None, "--format", "-f",
        help="render format: markdown|text|json|jsonl|html|outline",
    ),
    output: Optional[str] = typer.Option(
        None, "--output", "-o", help="write formatted output directly to this file"
    ),
    max_text: Optional[int] = typer.Option(None, "--max-text", help="max chars per message text"),
    max_thinking: Optional[int] = typer.Option(None, "--max-thinking", help="max chars per thinking block"),
    max_tool_output: Optional[int] = typer.Option(
        None, "--max-tool-output", help="max chars per tool output"
    ),
    strip_reminders: bool = typer.Option(
        False, "--strip-reminders", help="strip injected system reminders / skill catalogs"
    ),
    no_usage: bool = typer.Option(
        False, "--no-usage", help="with --format/--output: omit token/cache telemetry"
    ),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """Print a session's messages read from the original storage (live or `.sdx` archive)."""
    ts_from, ts_to = _parse_dates(date_from, date_to)
    eff_limit: int | None = None if (show_all or tail is not None) else limit
    cfg = load_config()

    # Formatted or file-targeted output delegates directly to the exporter
    if fmt is not None or output is not None:
        with _open_index(cfg) as idx:
            row = _resolve_or_exit(idx, agent, session_id, cfg)
            try:
                res = exporter.export_session(
                    idx, str(row["agent"]), str(row["session_id"]),
                    fmt=fmt or "auto",
                    parts=parts,
                    output_path=output,
                    role=role, subagent=subagent, tools=_split_csv(tool),
                    ts_from=ts_from, ts_to=ts_to, grep=grep,
                    around_message_id=around,
                    context=context if (around is not None or grep) else 0,
                    start=start, end=end, tail=tail, offset=offset, limit=eff_limit,
                    max_text_chars=max_text, max_thinking_chars=max_thinking,
                    max_tool_output_chars=max_tool_output,
                    strip_reminders=strip_reminders,
                    include_usage=not no_usage,
                    cfg=cfg,
                )
            except ArchiveOfflineError as exc:
                _print_offline_error(exc, idx=idx)
                raise typer.Exit(2) from None
            except ValueError as exc:
                err.print(f"[red]{exc}[/red]")
                raise typer.Exit(2) from None
        if res is None:
            err.print(f"[red]session not found: {agent}/{session_id}[/red]")
            raise typer.Exit(1)
        if output is not None:
            manifest = {k: v for k, v in res.items() if k not in ("content", "data", "outline")}
            if as_json:
                _print_json(manifest)
            else:
                console.print(
                    f"[green]wrote[/green] {res['returned']} item(s) "
                    f"({res['bytes']} bytes, {res['format']}) -> {rich_escape(str(res['path']))}"
                )
            return
        sys.stdout.write(res["content"])
        return

    with _open_index(cfg) as idx:
        row = _resolve_or_exit(idx, agent, session_id, cfg)
        try:
            result = reader.session_messages(
                idx, str(row["agent"]), str(row["session_id"]),
                role=role, subagent=subagent, tools=_split_csv(tool),
                ts_from=ts_from, ts_to=ts_to, grep=grep,
                around_message_id=around,
                context=context if (around is not None or grep) else 0,
                start=start, end=end, tail=tail,
                offset=offset, limit=eff_limit,
                parts=parts,
                max_text_chars=max_text, max_thinking_chars=max_thinking,
                max_tool_output_chars=max_tool_output,
                strip_reminders=strip_reminders,
                cfg=cfg,
            )
        except ArchiveOfflineError as exc:
            _print_offline_error(exc, idx=idx)
            raise typer.Exit(2) from None
        except ValueError as exc:
            err.print(f"[red]{exc}[/red]")
            raise typer.Exit(2) from None
    if result is None:
        err.print(f"[red]session not found: {agent}/{session_id}[/red]")
        raise typer.Exit(1)
    if as_json:
        _print_json(result)
        return
    sess = result["session"]
    storage_note = (
        f"  storage: archive (mount={rich_escape(sess.get('archive_mount') or '-')})"
        if sess.get("storage") == "archive"
        else ""
    )
    console.print(
        f"[bold]{rich_escape(result['agent'])}[/bold]/{rich_escape(result['session_id'])}\n"
        f"  title: {rich_escape(sess['title'] or '-')}\n"
        f"  cwd: {rich_escape(sess['cwd'] or '-')}"
        f"  messages: {result['total']} (showing {result['returned']}){storage_note}"
    )
    for m in result["messages"]:
        who = "[blue]user[/blue]" if m["role"] == "user" else "[green]agent[/green]"
        idx_tag = f"[#{m['index']}] " if "index" in m else ""
        loc = m.get("locator") or {}
        loc_ref = loc.get("line", loc.get("message_id", loc.get("seq", "")))
        head = (
            f"{idx_tag}{who} {(m['ts'] or '')[:19]} "
            f"[magenta]{rich_escape(m.get('model') or '-')}[/magenta] "
            f"#{rich_escape(str(loc_ref))}"
        )
        console.rule(head)
        thinking = m.get("thinking") or m.get("reasoning") or ""
        text = m.get("text") or (thinking[:400] + ("…" if len(thinking) > 400 else ""))
        if text:
            console.print(text, markup=False)
        else:
            console.print("[dim](tool call)[/dim]")
        for t in m.get("tools") or []:
            console.print(
                f"  [magenta]{rich_escape(t['name'])}[/magenta]"
                f" {rich_escape(str(t.get('input_summary', '')[:120]))}"
            )
            out = t.get("output") or t.get("result_preview") or ""
            if out:
                console.print(f"    [dim]{rich_escape(str(out)[:200])}[/dim]")


@app.command("export")
def export_cmd(
    agent: str = typer.Argument(..., help="agent name (or 'auto' to resolve by session id)"),
    session_id: str = typer.Argument(..., help="session id (full or unambiguous prefix)"),
    fmt: str = typer.Option(
        "auto", "--format", "-f",
        help="auto (by -o ext, default markdown) | markdown/md | text/txt | json | jsonl | html | outline",
    ),
    parts: Optional[str] = typer.Option(
        None, "--parts", "-P",
        help="preset (dialogue|compact|standard|full|tools_only|all) or comma-separated parts "
             "(text,thinking,tools,tool_inputs,tool_outputs,tool_previews,raw; supports +/- modifiers)",
    ),
    output: Optional[str] = typer.Option(
        None, "--output", "-o", help="write directly to this file (stdout if omitted)"
    ),
    role: Optional[str] = typer.Option(None, "--role", "-r", help="user | assistant"),
    subagent: Optional[bool] = typer.Option(None, "--subagent/--main-only"),
    tool: Optional[list[str]] = typer.Option(
        None, "--tool", "-t", help="only messages calling these tools (repeatable or csv)"
    ),
    grep: Optional[str] = typer.Option(None, "--grep", help="filter messages matching regex/substring"),
    date_from: Optional[str] = typer.Option(None, "--from", help="start time filter within session"),
    date_to: Optional[str] = typer.Option(None, "--to", help="end time filter within session"),
    around: Optional[int] = typer.Option(None, "--around", help="message id to center on"),
    context: Optional[int] = typer.Option(
        None, "--context", "-c",
        help="surrounding messages around --around (default 3) or --grep (default 0)",
    ),
    start: Optional[int] = typer.Option(None, "--start", help="0-based start message index (inclusive)"),
    end: Optional[int] = typer.Option(None, "--end", help="0-based end message index (exclusive)"),
    tail: Optional[int] = typer.Option(None, "--tail", "--last", help="last N matching messages"),
    offset: int = typer.Option(0, "--offset"),
    limit: Optional[int] = typer.Option(None, "--limit", "-l", help="max messages (default: all)"),
    max_text: Optional[int] = typer.Option(None, "--max-text", help="max chars per message text"),
    max_thinking: Optional[int] = typer.Option(None, "--max-thinking", help="max chars per thinking block"),
    max_tool_output: Optional[int] = typer.Option(
        None, "--max-tool-output", help="max chars per tool output"
    ),
    strip_reminders: bool = typer.Option(
        False, "--strip-reminders", help="strip injected system reminders / skill catalogs"
    ),
    keep_empty: bool = typer.Option(
        False, "--keep-empty", help="keep messages whose selected parts are empty"
    ),
    no_usage: bool = typer.Option(
        False, "--no-usage", help="omit token/cache telemetry (usage tables, per-turn markers, stats payload)"
    ),
    as_json: bool = typer.Option(
        False, "--json", help="print manifest as JSON (with -o) or export as JSON (stdout)"
    ),
) -> None:
    """Export all or part of a session in markdown, text, json, jsonl, html, or outline format."""
    ts_from, ts_to = _parse_dates(date_from, date_to)
    eff_fmt = "json" if (as_json and output is None and fmt == "auto") else fmt
    eff_ctx = context if context is not None else (3 if around is not None else 0)
    cfg = load_config()

    with _open_index(cfg) as idx:
        row = _resolve_or_exit(idx, agent, session_id, cfg)
        try:
            res = exporter.export_session(
                idx, str(row["agent"]), str(row["session_id"]),
                fmt=eff_fmt,
                parts=parts,
                output_path=output,
                role=role, subagent=subagent, tools=_split_csv(tool),
                ts_from=ts_from, ts_to=ts_to, grep=grep,
                around_message_id=around, context=eff_ctx,
                start=start, end=end, tail=tail, offset=offset, limit=limit,
                max_text_chars=max_text, max_thinking_chars=max_thinking,
                max_tool_output_chars=max_tool_output,
                strip_reminders=strip_reminders,
                skip_empty=False if keep_empty else None,
                include_usage=not no_usage,
                cfg=cfg,
            )
        except ArchiveOfflineError as exc:
            _print_offline_error(exc, idx=idx)
            raise typer.Exit(2) from None
        except ValueError as exc:
            err.print(f"[red]{exc}[/red]")
            raise typer.Exit(2) from None
    if res is None:
        err.print(f"[red]session not found: {agent}/{session_id}[/red]")
        raise typer.Exit(1)

    if output is not None:
        manifest = {k: v for k, v in res.items() if k not in ("content", "data", "outline")}
        if as_json:
            _print_json(manifest)
        else:
            console.print(
                f"[green]exported[/green] {rich_escape(res['agent'])}/{rich_escape(res['session_id'])} "
                f"({res['returned']}/{res['total']} items, {res['format']}, "
                f"parts={','.join(res['parts'])}, {res['bytes']} bytes) -> {rich_escape(str(res['path']))}"
            )
        return

    # Write clean UTF-8 directly to stdout (no Rich wrapping or ANSI escapes)
    sys.stdout.write(res["content"])


@app.command()
def status(as_json: bool = typer.Option(False, "--json")) -> None:
    """Show index statistics, archive mounts, config path, autostart state, and local server status."""
    cfg = load_config()
    srv = service.service_status(cfg, probe=True)
    with _open_index(cfg) as idx:
        st = idx.stats()
        st["last_scan"] = time.strftime(
            "%Y-%m-%d %H:%M:%S", time.localtime(st["last_scan"] / 1000)
        ) if st["last_scan"] else None
        agents_list = search_mod.list_agents(idx)
        mounts_list = _collect_archive_mounts_summary(cfg, idx)
    if as_json:
        st["agents"] = agents_list
        st["archive_dir"] = str(cfg.effective_archive_dir())
        st["archive_mounts"] = mounts_list
        st["server"] = srv
        st["service"] = srv
        st["config_path"] = str(cfg.config_path) if cfg.config_path else None
        st["web_enabled"] = cfg.web_enabled
        st["autostart_enabled"] = cfg.autostart
        _print_json(st)
        return
    table = Table(title="sessiondex index")
    table.add_column("agent")
    table.add_column("sessions", justify="right")
    table.add_column("messages", justify="right")
    table.add_column("last activity", style="dim")
    for a in agents_list:
        table.add_row(a["agent"], str(a["sessions"]), str(a["messages"]),
                      (a["last_activity"] or "")[:19])
    console.print(table)
    t_idx = "ready" if st.get("tools_indexed") else "pending (run `sessiondex scan`)"
    console.print(
        f"path: {rich_escape(str(st['index_path']))}  size: {st['index_size_bytes']/1e6:.1f}MB"
        f"  tool-index: {t_idx}  last scan: {st['last_scan'] or '-'}"
    )
    console.print(
        f"sessions: total={st.get('sessions', 0)}  "
        f"live={st.get('live_sessions', 0)}  "
        f"archived={st.get('archived_sessions', 0)}"
    )
    if mounts_list:
        m_parts = []
        for m in mounts_list:
            st_tag = "[green]online[/green]" if m["online"] else "[yellow]offline[/yellow]"
            m_parts.append(
                f"{rich_escape(m['label'] or m['mount_id'])}({st_tag}, {m['sessions']} sess)"
            )
        console.print("archive mounts: " + ", ".join(m_parts))
    u = st.get("usage") or {}
    if u.get("has_usage"):
        console.print(
            f"tokens: in={_fmt_tok(u.get('input_tokens'))} (fresh={_fmt_tok(u.get('fresh_input_tokens'))}, "
            f"cache={_fmt_tok(u.get('cache_read_tokens'))}, hit={_fmt_pct(u.get('cache_hit_rate'))})  "
            f"out={_fmt_tok(u.get('output_tokens'))}  "
            f"large-cache-misses={u.get('large_cache_misses', 0)}  "
            f"cost={_fmt_cost(u.get('cost_usd'))}"
        )
    if srv["running"]:
        web_note = "Web UI on" if srv["web_enabled"] else "Web UI off (API/MCP only)"
        pid_note = f"  pid={srv['pid']}" if srv.get("pid") else ""
        console.print(
            f"server: [green]running[/green] at {rich_escape(srv['url'])} ({web_note}){pid_note}"
        )
    else:
        cfg_note = "enabled" if cfg.web_enabled else "disabled in config"
        console.print(
            f"server: [dim]stopped[/dim] (web UI {cfg_note}; start with `sessiondex service ensure` or `sessiondex web`)"
        )
    auto_cfg = "[green]enabled[/green]" if srv["autostart_enabled"] else "[yellow]disabled[/yellow]"
    auto_inst = "installed" if srv["autostart_installed"] else "not installed"
    console.print(
        f"autostart: {auto_cfg} ({rich_escape(srv['backend'])}: {auto_inst};"
        f" toggle via `sessiondex config service.autostart true|false`)"
    )


@app.command()
def models(
    agent: Optional[list[str]] = typer.Option(None, "--agent", "-a"),
    cwd: Optional[str] = typer.Option(None, "--cwd"),
    date_from: Optional[str] = typer.Option(None, "--from"),
    date_to: Optional[str] = typer.Option(None, "--to"),
    storage: Optional[str] = typer.Option(
        None, "--storage", help="storage filter: all | live | archived"
    ),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """List models recorded in the index with message/session counts."""
    ts_from, ts_to = _parse_dates(date_from, date_to)
    with _open_index() as idx:
        try:
            rows = search_mod.list_models(
                idx, agents=_split_csv(agent), cwd=cwd,
                ts_from=ts_from, ts_to=ts_to,
                storage=storage,
            )
        except ValueError as exc:
            err.print(f"[red]{exc}[/red]")
            raise typer.Exit(2) from None
    if as_json:
        _print_json({"items": rows})
        return
    table = Table(title="models")
    table.add_column("model", style="cyan")
    table.add_column("messages", justify="right")
    table.add_column("sessions", justify="right")
    table.add_column("input", justify="right")
    table.add_column("fresh", justify="right")
    table.add_column("cache%", justify="right")
    table.add_column("output", justify="right")
    table.add_column("misses", justify="right")
    table.add_column("cost", justify="right")
    table.add_column("last", style="dim")
    for r in rows:
        u = r.get("usage") or {}
        misses = int(u.get("large_cache_misses") or 0)
        table.add_row(
            rich_escape(r["model"]),
            str(r["messages"]),
            str(r["sessions"]),
            _fmt_tok(u.get("input_tokens")),
            _fmt_tok(u.get("fresh_input_tokens")),
            _fmt_pct(u.get("cache_hit_rate")),
            _fmt_tok(u.get("output_tokens")),
            f"[yellow]{misses}[/yellow]" if misses else "-",
            _fmt_cost(u.get("cost_usd")),
            (r["last_ts"] or "")[:19],
        )
    console.print(table)


@app.command("stats")
def stats_cmd(
    agent: str = typer.Argument(..., help="agent name (or 'auto' to resolve by session id)"),
    session_id: str = typer.Argument(..., help="session id (full or unambiguous prefix)"),
    threshold: Optional[int] = typer.Option(
        None, "--threshold", help="override large cache miss fresh-token threshold"
    ),
    storage: Optional[str] = typer.Option(
        None, "--storage", help="require matching storage: all | live | archived"
    ),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """Show session token, cache hit, fresh input, large cache invalidation, subagent, and cost stats."""
    cfg = load_config()
    eff_thr = cfg.cache_miss_threshold if threshold is None else threshold
    try:
        want_storage = search_mod._normalize_storage(storage)
    except ValueError as exc:
        err.print(f"[red]{exc}[/red]")
        raise typer.Exit(2) from None
    with _open_index(cfg) as idx:
        row = _resolve_or_exit(idx, agent, session_id, cfg)
        row_storage = str(row.get("storage") or "live")
        if want_storage and row_storage != want_storage:
            err.print(
                f"[red]session {rich_escape(row['agent'])}/{rich_escape(row['session_id'])} "
                f"is stored as '{row_storage}', not '{want_storage}'[/red]"
            )
            raise typer.Exit(1)
        bd = idx.session_usage_breakdown(int(row["id"]), cache_miss_threshold=eff_thr)
        arch_meta = reader._archive_session_meta(idx, row)
    payload = {
        "agent": row["agent"],
        "session_id": row["session_id"],
        "title": row.get("title") or "",
        "cwd": row.get("cwd") or "",
        "subagent": bool(row.get("subagent")),
        "parent_session_id": row.get("parent_session_id") or "",
        "msg_count": int(row.get("msg_count") or 0),
        "models": [m for m in str(row.get("models") or "").split(",") if m],
        **arch_meta,
        **bd,
    }
    if as_json:
        _print_json(payload)
        return
    u = bd["usage"]
    console.print(
        f"[bold]{rich_escape(row['agent'])}[/bold]/{rich_escape(row['session_id'])}  "
        f"{rich_escape(row.get('title') or '-')}"
    )
    console.print(
        f"  input={_fmt_tok(u['input_tokens'])}  fresh={_fmt_tok(u['fresh_input_tokens'])}  "
        f"cache_read={_fmt_tok(u['cache_read_tokens'])} ({_fmt_pct(u['cache_hit_rate'])})  "
        f"cache_write={_fmt_tok(u['cache_write_tokens'])}  output={_fmt_tok(u['output_tokens'])}  "
        f"cost={_fmt_cost(u['cost_usd'])}"
    )
    console.print(
        f"  large_cache_misses={u['large_cache_misses']} "
        f"(fresh={_fmt_tok(u['large_cache_miss_tokens'])}, threshold>={eff_thr:,})"
    )
    if bd["subagents"]:
        st = Table(title="subagents breakdown")
        st.add_column("scope")
        st.add_column("kind")
        st.add_column("msgs", justify="right")
        st.add_column("input", justify="right")
        st.add_column("fresh", justify="right")
        st.add_column("cache%", justify="right")
        st.add_column("output", justify="right")
        st.add_column("misses", justify="right")
        st.add_column("cost", justify="right")
        mu = bd["main_usage"]
        st.add_row(
            "main", "main", "-", _fmt_tok(mu["input_tokens"]), _fmt_tok(mu["fresh_input_tokens"]),
            _fmt_pct(mu["cache_hit_rate"]), _fmt_tok(mu["output_tokens"]),
            str(mu["large_cache_misses"]), _fmt_cost(mu["cost_usd"]),
        )
        for sa in bd["subagents"]:
            su = sa["usage"]
            st.add_row(
                rich_escape(str(sa["id"])[-28:]), str(sa["kind"]), str(sa["msg_count"]),
                _fmt_tok(su["input_tokens"]), _fmt_tok(su["fresh_input_tokens"]),
                _fmt_pct(su["cache_hit_rate"]), _fmt_tok(su["output_tokens"]),
                str(su["large_cache_misses"]), _fmt_cost(su["cost_usd"]),
            )
        console.print(st)
    if bd["cache_miss_events"]:
        mt = Table(title=f"large cache miss events ({len(bd['cache_miss_events'])})")
        mt.add_column("msg_id", justify="right")
        mt.add_column("ts", style="dim")
        mt.add_column("reason")
        mt.add_column("scope")
        mt.add_column("input", justify="right")
        mt.add_column("fresh", justify="right")
        mt.add_column("cache%", justify="right")
        mt.add_column("prev_cache", justify="right")
        for ev in bd["cache_miss_events"][:20]:
            mt.add_row(
                str(ev["msg_id"]), (ev["ts"] or "")[:19], ev["reason"],
                ev["subagent_id"] or ("subagent" if ev["subagent"] else "main"),
                _fmt_tok(ev["input_tokens"]), _fmt_tok(ev["fresh_input_tokens"]),
                _fmt_pct(ev["cache_hit_rate"]), _fmt_tok(ev["prev_cache_read_tokens"]),
            )
        console.print(mt)


@app.command()
def agents(
    storage: Optional[str] = typer.Option(
        None, "--storage", help="storage filter: all | live | archived"
    ),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """List agents present in the index."""
    with _open_index() as idx:
        try:
            items = search_mod.list_agents(idx, storage=storage)
        except ValueError as exc:
            err.print(f"[red]{exc}[/red]")
            raise typer.Exit(2) from None
    if as_json:
        _print_json(items)
        return
    for a in items:
        console.print(
            f"{rich_escape(a['agent']):<12} sessions={a['sessions']:<6} messages={a['messages']:<8}"
            f" last={a['last_activity']}"
        )


@app.command()
def tools(
    agent: Optional[str] = typer.Option(None, "--agent", "-a"),
    storage: Optional[str] = typer.Option(
        None, "--storage", help="storage filter: all | live | archived"
    ),
    limit: int = typer.Option(50, "--limit", "-l"),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """List tool names appearing in the index (for tool-type filters)."""
    with _open_index() as idx:
        try:
            items = search_mod.list_tools(idx, agent, storage=storage)[:limit]
        except ValueError as exc:
            err.print(f"[red]{exc}[/red]")
            raise typer.Exit(2) from None
    if as_json:
        _print_json(items)
        return
    for t in items:
        console.print(f"{rich_escape(t['tool']):<30} {t['count']}")


def _can_sync_service_implicitly() -> bool:
    if os.environ.get("SESSIONDEX_NO_SERVICE_SYNC"):
        return False
    if os.environ.get("PYTEST_CURRENT_TEST") and not os.environ.get("SESSIONDEX_FAKE_HOME"):
        return False
    return True


def _redirect_stdio_to_log(cfg) -> object | None:
    """Redirect stdout/stderr to server.log when running headless (e.g. pythonw.exe / OS autostart)."""
    lp = daemon.log_path(cfg)
    lp.parent.mkdir(parents=True, exist_ok=True)
    fh = open(lp, "a", encoding="utf-8", buffering=1)
    sys.stdout = fh
    sys.stderr = fh
    return fh


@app.command()
def serve(
    host: Optional[str] = typer.Option(None, "--host"),
    port: Optional[int] = typer.Option(None, "--port"),
    web: Optional[bool] = typer.Option(
        None, "--web/--no-web",
        help="enable or disable the embedded Web UI at / (overrides config.toml and SESSIONDEX_WEB)",
    ),
    no_scan: bool = typer.Option(False, "--no-scan", help="disable background scanning"),
    detach: bool = typer.Option(False, "--detach", "-d", help="run in the background as a local daemon"),
    config_file: Optional[str] = typer.Option(
        None, "--config", help="explicit path to config.toml"
    ),
    no_autostart: bool = typer.Option(
        False, "--no-autostart", help="with --detach: skip automatic login autostart registration"
    ),
    log_to_file: bool = typer.Option(
        False, "--log-to-file", hidden=True, help="redirect stdout/stderr to server.log"
    ),
) -> None:
    """Run the local HTTP (+Web UI +MCP) search service."""
    import uvicorn

    from .api import create_app

    cfg = load_config(config_file)
    eff_host = host or cfg.host
    eff_port = port if port is not None else cfg.port
    eff_web = cfg.web_enabled if web is None else bool(web)
    eff_interval = 0 if no_scan else cfg.scan_interval
    eff_cfg = dataclasses.replace(
        cfg,
        host=eff_host,
        port=eff_port,
        web_enabled=eff_web,
        scan_interval=eff_interval,
    )

    if detach:
        auto_note = ""
        if (
            not no_autostart
            and host is None
            and port is None
            and web is None
            and service.should_auto_install(eff_cfg)
        ):
            cur_auto = service.autostart_status(eff_cfg)
            if not cur_auto["installed"]:
                inst = service.install_autostart(eff_cfg, start=False)
                auto_note = (
                    f"  autostart={inst['backend']}"
                    " (disable: `sessiondex config service.autostart false`)"
                )
        try:
            info = daemon.spawn_detached(
                eff_cfg,
                host=eff_host,
                port=eff_port,
                web_enabled=eff_web,
                no_scan=no_scan,
            )
        except RuntimeError as exc:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
            raise typer.Exit(1) from None
        web_note = "Web UI + REST + MCP" if info["web_enabled"] else "REST + MCP (Web UI disabled)"
        console.print(
            f"[green]sessiondex server running[/green] ({web_note}) at {rich_escape(info['url'])}"
            f"  pid={info['pid']}  log={rich_escape(info['log_path'])}{rich_escape(auto_note)}"
        )
        return

    log_fh = None
    if log_to_file or sys.stdout is None or sys.stderr is None:
        log_fh = _redirect_stdio_to_log(eff_cfg)

    url = daemon.server_url(eff_host, eff_port)
    if log_fh is not None:
        print(f"sessiondex serving at {url} (web_enabled={eff_web})", flush=True)
    elif eff_web:
        err.print(f"[green]sessiondex Web UI[/green] -> {rich_escape(url)}  (REST: /api, MCP: /mcp)")
    else:
        err.print(
            f"[yellow]sessiondex API/MCP[/yellow] -> {rich_escape(url)}api/health"
            "  (Web UI disabled; enable via config.toml [web] enabled = true or --web)"
        )
    daemon.write_server_state(eff_cfg, host=eff_host, port=eff_port, web_enabled=eff_web)
    try:
        uvicorn.run(
            create_app(eff_cfg, start_background_scan=not no_scan),
            host=eff_host,
            port=eff_port,
            log_level="info",
            use_colors=log_fh is None,
        )
    finally:
        daemon.clear_server_state(eff_cfg, pid=os.getpid())
        if log_fh is not None:
            try:
                log_fh.close()
            except OSError:
                pass


@app.command()
def web(
    host: Optional[str] = typer.Option(None, "--host"),
    port: Optional[int] = typer.Option(None, "--port"),
    detach: bool = typer.Option(False, "--detach", "-d", help="start in the background and return immediately"),
    open_browser: bool = typer.Option(False, "--open", "-o", help="open the Web UI in your default browser"),
    no_scan: bool = typer.Option(False, "--no-scan", help="disable background scanning"),
    no_autostart: bool = typer.Option(
        False, "--no-autostart", help="skip automatic login autostart registration"
    ),
    force: bool = typer.Option(False, "--force", help="host Web UI even if web.enabled = false in config.toml"),
) -> None:
    """Start (or connect to) the local Web UI for human session search and browsing."""
    cfg = load_config()
    if not cfg.web_enabled and not force:
        cfg_loc = cfg.config_path or default_config_path()
        err.print(
            "[yellow]Web UI hosting is disabled in configuration[/yellow]"
            f" ({rich_escape(str(cfg_loc))} or SESSIONDEX_WEB=0).\n"
            "Set `[web] enabled = true` (or run `sessiondex config web.enabled true`), unset SESSIONDEX_WEB, or pass `--force`."
        )
        raise typer.Exit(1)

    eff_host = host or cfg.host
    eff_port = port if port is not None else cfg.port
    eff_cfg = dataclasses.replace(cfg, host=eff_host, port=eff_port, web_enabled=True)

    srv = daemon.server_status(eff_cfg, probe=True)
    if srv["running"] and srv["port"] == eff_port and srv["web_enabled"]:
        console.print(f"[green]sessiondex Web UI already running[/green] -> {rich_escape(srv['url'])}")
        if open_browser:
            webbrowser.open(srv["url"])
        return

    if detach:
        if (
            not no_autostart
            and host is None
            and port is None
            and service.should_auto_install(eff_cfg)
            and not service.autostart_status(eff_cfg)["installed"]
        ):
            service.install_autostart(eff_cfg, start=False)
        try:
            info = daemon.spawn_detached(
                eff_cfg,
                host=eff_host,
                port=eff_port,
                web_enabled=True,
                no_scan=no_scan,
            )
        except RuntimeError as exc:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
            raise typer.Exit(1) from None
        console.print(
            f"[green]sessiondex Web UI running[/green] -> {rich_escape(info['url'])}"
            f"  pid={info['pid']}"
        )
        if open_browser:
            webbrowser.open(info["url"])
        return

    if open_browser:
        import threading

        url = daemon.server_url(eff_host, eff_port)

        def _open_when_ready() -> None:
            for _ in range(30):
                if daemon.probe_health(eff_host, eff_port, timeout=0.3) is not None:
                    webbrowser.open(url)
                    return
                time.sleep(0.15)

        threading.Thread(target=_open_when_ready, daemon=True).start()

    serve(
        host=eff_host,
        port=eff_port,
        web=True,
        no_scan=no_scan,
        detach=False,
        config_file=None,
        no_autostart=no_autostart,
        log_to_file=False,
    )


@app.command()
def stop() -> None:
    """Stop a running background service (`sessiondex service start/ensure`, `serve -d`, or `web -d`)."""
    cfg = load_config()
    ok, msg = service.stop_service(cfg)
    if ok:
        console.print(f"[green]{rich_escape(msg)}[/green]")
    else:
        err.print(f"[yellow]{rich_escape(msg)}[/yellow]")
        raise typer.Exit(1)


# -- `sessiondex service` subcommands -----------------------------------------


@service_app.command("status")
def service_status_cmd(
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Show local service runtime state and OS login autostart registration."""
    cfg = load_config()
    st = service.service_status(cfg, probe=True)
    if as_json:
        _print_json(st)
        return
    if st["running"]:
        web_note = "Web UI on" if st["web_enabled"] else "Web UI off"
        pid_note = f"  pid={st['pid']}" if st.get("pid") else ""
        console.print(
            f"service:   [green]running[/green] at {rich_escape(st['url'])} ({web_note}){pid_note}"
        )
    else:
        console.print("service:   [yellow]stopped[/yellow]")
    auto_cfg = "[green]enabled[/green]" if st["autostart_enabled"] else "[yellow]disabled[/yellow]"
    auto_inst = "[green]installed[/green]" if st["autostart_installed"] else "[dim]not installed[/dim]"
    console.print(f"autostart: {auto_cfg} in config ({rich_escape(st['backend'])}: {auto_inst})")
    console.print(f"unit/key:  {rich_escape(st['service_path'])}")
    console.print(f"config:    {rich_escape(st['config_path'])}")
    console.print(f"index:     {rich_escape(st['index_path'])} ({'present' if st['index_exists'] else 'missing'})")
    if st.get("hint"):
        console.print(f"[dim]{rich_escape(st['hint'])}[/dim]")


@service_app.command("ensure")
def service_ensure_cmd(
    no_scan: bool = typer.Option(False, "--no-scan", help="disable background scan if starting a new server"),
    no_sync: bool = typer.Option(
        False, "--no-sync", help="do not register OS autostart even if service.autostart=true"
    ),
    wait: float = typer.Option(8.0, "--wait", help="seconds to wait for /api/health readiness"),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Idempotently ensure the local background service is running (agent-friendly).

    Starts the server on demand when stopped (including when `service.autostart = false`,
    without re-enabling OS login autostart).
    """
    cfg = load_config()
    sync_flag = (not no_sync) and _can_sync_service_implicitly()
    try:
        res = service.ensure_service(
            cfg,
            start=True,
            sync_if_enabled=sync_flag,
            wait_seconds=wait,
            no_scan=no_scan,
        )
    except RuntimeError as exc:
        if as_json:
            _print_json({"running": False, "started": False, "error": str(exc)})
        else:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(1) from None
    if as_json:
        _print_json(res)
        return
    verb = "started" if res.get("started") else "already running"
    pid_note = f"  pid={res['pid']}" if res.get("pid") else ""
    console.print(
        f"[green]sessiondex service {verb}[/green] -> {rich_escape(res['url'])}{pid_note}"
        f"  (autostart={'on' if res['autostart_enabled'] else 'off'})"
    )


@service_app.command("start")
def service_start_cmd(
    no_scan: bool = typer.Option(False, "--no-scan", help="disable background scanning"),
    wait: float = typer.Option(8.0, "--wait", help="seconds to wait for /api/health readiness"),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """Start the local background service."""
    cfg = load_config()
    try:
        res = service.start_service(cfg, wait_seconds=wait, no_scan=no_scan)
    except RuntimeError as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(1) from None
    if as_json:
        _print_json(res)
        return
    verb = "started" if res.get("started") else "already running"
    pid_note = f"  pid={res['pid']}" if res.get("pid") else ""
    console.print(f"[green]sessiondex service {verb}[/green] -> {rich_escape(res['url'])}{pid_note}")


@service_app.command("stop")
def service_stop_cmd(
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """Stop the running local background service."""
    cfg = load_config()
    ok, msg = service.stop_service(cfg)
    if as_json:
        _print_json({"stopped": ok, "message": msg})
        if not ok:
            raise typer.Exit(1)
        return
    if ok:
        console.print(f"[green]{rich_escape(msg)}[/green]")
    else:
        err.print(f"[yellow]{rich_escape(msg)}[/yellow]")
        raise typer.Exit(1)


@service_app.command("restart")
def service_restart_cmd(
    no_scan: bool = typer.Option(False, "--no-scan", help="disable background scanning"),
    wait: float = typer.Option(8.0, "--wait", help="seconds to wait for /api/health readiness"),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """Restart the local background service to pick up config.toml changes."""
    cfg = load_config()
    try:
        res = service.restart_service(cfg, wait_seconds=wait, no_scan=no_scan)
    except RuntimeError as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(1) from None
    if as_json:
        _print_json(res)
        return
    pid_note = f"  pid={res['pid']}" if res.get("pid") else ""
    console.print(f"[green]sessiondex service restarted[/green] -> {rich_escape(res['url'])}{pid_note}")


@service_app.command("install")
def service_install_cmd(
    no_start: bool = typer.Option(False, "--no-start", help="register login autostart without starting now"),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """Install/register the platform login autostart service (systemd / launchd / Windows)."""
    cfg = load_config()
    try:
        res = service.install_autostart(cfg, start=not no_start)
    except RuntimeError as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(1) from None
    if as_json:
        _print_json(res)
        return
    console.print(
        f"[green]autostart installed[/green] ({rich_escape(res['backend'])})"
        f" -> {rich_escape(res['service_path'])}"
    )
    if res.get("note"):
        console.print(f"[dim]{rich_escape(res['note'])}[/dim]")


@service_app.command("uninstall")
def service_uninstall_cmd(
    stop_running: bool = typer.Option(False, "--stop", help="also stop the currently running server"),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """Remove the platform login autostart service registration."""
    cfg = load_config()
    res = service.uninstall_autostart(cfg, stop=stop_running)
    if as_json:
        _print_json(res)
        return
    console.print(
        f"[green]autostart uninstalled[/green] ({rich_escape(res['backend'])})"
        f"  removed={res.get('removed', False)}"
    )
    if res.get("stopped"):
        console.print(f"[dim]{rich_escape(res['stopped'])}[/dim]")


@service_app.command("enable")
def service_enable_cmd(
    no_start: bool = typer.Option(False, "--no-start", help="enable login autostart without starting now"),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """Set `service.autostart = true` in config.toml and install the OS autostart service."""
    target = default_config_path()
    cfg_res = set_config_value("service.autostart", True, config_path=target)
    try:
        sync_res = service.install_autostart(load_config(target), start=not no_start)
    except RuntimeError as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(1) from None
    payload = {**cfg_res, "service": sync_res}
    if as_json:
        _print_json(payload)
        return
    console.print(
        f"[green]autostart enabled[/green] ({rich_escape(sync_res['backend'])})"
        f" -> {rich_escape(sync_res['service_path'])}"
    )


@service_app.command("disable")
def service_disable_cmd(
    stop_running: bool = typer.Option(False, "--stop", help="also stop the currently running server"),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """Set `service.autostart = false` in config.toml and remove the OS autostart service."""
    target = default_config_path()
    cfg_res = set_config_value("service.autostart", False, config_path=target)
    sync_res = service.uninstall_autostart(load_config(target), stop=stop_running)
    payload = {**cfg_res, "service": sync_res}
    if as_json:
        _print_json(payload)
        return
    console.print(
        f"[yellow]autostart disabled[/yellow] ({rich_escape(sync_res['backend'])});"
        " agents can still start on demand via `sessiondex service ensure`"
    )


@service_app.command("sync")
def service_sync_cmd(
    start_now: bool = typer.Option(False, "--start", help="start now if service.autostart=true"),
    stop_now: bool = typer.Option(False, "--stop", help="stop now if service.autostart=false"),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """Reconcile OS login autostart registration with config.toml (`service.autostart`)."""
    cfg = load_config()
    try:
        res = service.sync_autostart(cfg, start=start_now, stop=stop_now)
    except RuntimeError as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(1) from None
    if as_json:
        _print_json(res)
        return
    console.print(
        f"[green]autostart synced[/green] ({res['action']}, {rich_escape(res['backend'])})"
        f" -> {rich_escape(res['service_path'])}"
    )


# -- `sessiondex archive` subcommands -----------------------------------------


@archive_app.command("status")
def archive_status_cmd(
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Show primary archive directory, mounts (online/offline + bundles), ledger stats, and policy flags."""
    cfg = load_config()
    idx: Index | None = None
    live_sessions = 0
    archived_sessions = 0
    try:
        if cfg.index_path.exists():
            idx = Index(cfg.index_path)
            st = idx.stats()
            live_sessions = int(st.get("live_sessions") or 0)
            archived_sessions = int(st.get("archived_sessions") or 0)
        mounts = _collect_archive_mounts_summary(cfg, idx)
    finally:
        if idx is not None:
            idx.close()

    ledger_counts: dict[str, int] = {}
    total_events = 0
    for root in cfg.all_archive_roots():
        for ev in read_ledger(root):
            ev_type = str(ev.get("event") or "unknown")
            ledger_counts[ev_type] = ledger_counts.get(ev_type, 0) + 1
            total_events += 1

    payload: dict[str, Any] = {
        "archive_dir": str(cfg.effective_archive_dir()),
        "live_sessions": live_sessions,
        "archived_sessions": archived_sessions,
        "mounts": mounts,
        "ledger": {
            "total_events": total_events,
            "by_event": ledger_counts,
        },
        "config": {
            "include_antigravity_db": cfg.archive_include_antigravity_db,
            "include_opencode_events": cfg.archive_include_opencode_events,
            "include_kimi_server_events": cfg.archive_include_kimi_server_events,
            "compression_level": cfg.archive_compression_level,
            "frame_target_kb": cfg.archive_frame_target_kb,
            "index_tool_output_cap": cfg.archive_index_tool_output_cap,
            "store_excerpt_cap": cfg.archive_store_excerpt_cap,
        },
    }
    if as_json:
        _print_json(payload)
        return

    console.print(f"archive dir: {rich_escape(payload['archive_dir'])}")
    console.print(
        f"indexed sessions: live={live_sessions}  archived={archived_sessions}"
    )
    if mounts:
        mt = Table(title="archive mounts")
        mt.add_column("mount_id", style="cyan")
        mt.add_column("label")
        mt.add_column("status")
        mt.add_column("type")
        mt.add_column("bundles", justify="right")
        mt.add_column("disk", justify="right")
        mt.add_column("indexed", justify="right")
        mt.add_column("path", style="dim")
        for m in mounts:
            st_disp = "[green]online[/green]" if m["online"] else "[yellow]offline[/yellow]"
            kind_disp = "primary" if m["primary"] else ("removable" if m["removable"] else "mount")
            mt.add_row(
                rich_escape(m["mount_id"]),
                rich_escape(m["label"] or "-"),
                st_disp,
                kind_disp,
                str(m["bundles"]),
                _fmt_bytes(m["bundle_bytes"]) if m["online"] else "-",
                str(m["sessions"]),
                rich_escape(m["root_path"]),
            )
        console.print(mt)
    else:
        console.print("[dim]no archive mounts configured[/dim]")

    if total_events:
        ev_summary = ", ".join(f"{k}={v}" for k, v in sorted(ledger_counts.items()))
        console.print(f"ledger: {total_events} event(s) ({rich_escape(ev_summary)})")
    else:
        console.print("ledger: [dim]empty[/dim]")

    c = payload["config"]
    console.print(
        f"defaults: include_antigravity_db={str(c['include_antigravity_db']).lower()}  "
        f"include_opencode_events={str(c['include_opencode_events']).lower()}  "
        f"include_kimi_server_events={str(c['include_kimi_server_events']).lower()}  "
        f"zstd=L{c['compression_level']}  frame={c['frame_target_kb']}KiB"
    )


def _resolve_archive_session_filters(
    cfg: Config,
    agents: list[str] | None,
    sessions: list[str] | None,
) -> tuple[list[str] | None, list[str] | None]:
    """Expand unambiguous short session-id prefixes via ``index.sqlite`` when available.

    When ``--agent`` is omitted and every ``--session`` resolves cleanly in the
    index, narrows ``agents`` to only those resolved agents so single-session
    ``archive plan`` / ``archive run`` runs in milliseconds.
    """
    if not sessions:
        return agents, sessions
    if not cfg.index_path.exists():
        return agents, sessions

    idx: Index | None = None
    try:
        idx = Index(cfg.index_path)
        hint_agent = agents[0] if (agents and len(agents) == 1) else None
        resolved_ids: list[str] = []
        resolved_agents: list[str] = []
        all_resolved = True
        for raw_sid in sessions:
            row = idx.resolve_session(hint_agent, raw_sid)
            if row is not None:
                resolved_ids.append(str(row["session_id"]))
                ag = str(row["agent"])
                if ag not in resolved_agents:
                    resolved_agents.append(ag)
            else:
                resolved_ids.append(raw_sid)
                all_resolved = False
        eff_agents = agents if agents else (resolved_agents if (all_resolved and resolved_agents) else None)
        return eff_agents, resolved_ids
    except ValueError:
        raise
    except Exception:  # noqa: BLE001 - fall back to raw IDs if index unreadable
        return agents, sessions
    finally:
        if idx is not None:
            idx.close()


@archive_app.command("plan")
def archive_plan_cmd(
    agent: Optional[list[str]] = typer.Option(
        None, "--agent", "-a", help="limit to agent(s), repeatable or comma-separated"
    ),
    older_than: Optional[str] = typer.Option(
        None, "--older-than", help="only sessions older than duration (e.g. 30d, 12h, 2w)"
    ),
    before: Optional[str] = typer.Option(
        None, "--before", help="only sessions before date (YYYY-MM-DD, -30d, ISO datetime)"
    ),
    cwd: Optional[str] = typer.Option(None, "--cwd", help="working directory glob"),
    session: Optional[list[str]] = typer.Option(
        None, "--session", help="specific session id(s), repeatable or comma-separated"
    ),
    native_archived: bool = typer.Option(
        False, "--native-archived", help="only sessions marked archived natively by their agent"
    ),
    min_size: Optional[str] = typer.Option(
        None, "--min-size", help="minimum estimated source size (e.g. 1M, 500K)"
    ),
    include_antigravity_db: Optional[bool] = typer.Option(
        None,
        "--include-antigravity-db/--no-include-antigravity-db",
        help="include Antigravity native SQLite .db files",
    ),
    include_opencode_events: Optional[bool] = typer.Option(
        None,
        "--include-opencode-events/--no-include-opencode-events",
        help="include OpenCode streaming event tables",
    ),
    include_kimi_server_events: Optional[bool] = typer.Option(
        None,
        "--include-kimi-server-events/--no-include-kimi-server-events",
        help="include Kimi server/events SSE replay logs",
    ),
    active_grace: int = typer.Option(
        300, "--active-grace", help="active-session mtime grace window in seconds"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Dry-run discovery of eligible session trees, skipped active sessions, and cache advisories."""
    cfg = load_config()
    try:
        older_days = _parse_duration_days(older_than) if older_than else None
        before_ts = search_mod.parse_date(before, end=True) if before else None
        min_bytes = _parse_size_bytes(min_size) if min_size else 0
        opts = _build_archive_options(
            cfg,
            include_antigravity_db=include_antigravity_db,
            include_opencode_events=include_opencode_events,
            include_kimi_server_events=include_kimi_server_events,
            active_grace_seconds=active_grace,
        )
        eff_agents, eff_sessions = _resolve_archive_session_filters(
            cfg, _split_csv(agent), _split_csv(session)
        )
        plan = plan_archive(
            cfg,
            agents=eff_agents,
            older_than_days=older_days,
            before_ts=before_ts,
            cwd_glob=cwd,
            session_ids=eff_sessions,
            native_archived_only=native_archived,
            min_bytes=min_bytes,
            options=opts,
        )
    except (ValueError, KeyError, ArchiveError) as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(2) from None

    if as_json:
        _print_json(plan.to_dict())
        return

    table = Table(
        title=f"archive plan: {len(plan.items)} eligible tree(s) ({_fmt_bytes(plan.total_estimated_bytes)})"
    )
    table.add_column("agent")
    table.add_column("root_session_id", style="cyan", max_width=32)
    table.add_column("trees", justify="right")
    table.add_column("est. size", justify="right")
    table.add_column("last activity", style="dim")
    table.add_column("cwd", max_width=28, overflow="ellipsis")
    table.add_column("title", max_width=32, overflow="ellipsis")
    for it in plan.items:
        table.add_row(
            rich_escape(it.agent),
            rich_escape(it.root_session_id[-32:]),
            str(len(it.session_ids)),
            _fmt_bytes(it.estimated_bytes),
            _fmt_ts_ms(it.last_ts or it.first_ts),
            rich_escape(it.cwd or "-"),
            rich_escape(it.title or "-"),
        )
    console.print(table)

    if plan.skipped_active:
        st = Table(
            title=f"skipped active/locked: {len(plan.skipped_active)} tree(s) ({_fmt_bytes(plan.skipped_bytes)})"
        )
        st.add_column("agent")
        st.add_column("root_session_id", style="yellow", max_width=32)
        st.add_column("est. size", justify="right")
        st.add_column("reason")
        for it in plan.skipped_active:
            st.add_row(
                rich_escape(it.agent),
                rich_escape(it.root_session_id[-32:]),
                _fmt_bytes(it.estimated_bytes),
                rich_escape(it.active_reason),
            )
        console.print(st)

    if plan.cache_advisories:
        ct = Table(title=f"non-session cache advisories ({len(plan.cache_advisories)})")
        ct.add_column("id", style="cyan")
        ct.add_column("agent")
        ct.add_column("size", justify="right")
        ct.add_column("description")
        ct.add_column("path", style="dim")
        for adv in plan.cache_advisories:
            ct.add_row(
                rich_escape(adv.id),
                rich_escape(adv.agent),
                _fmt_bytes(adv.bytes),
                rich_escape(adv.description),
                rich_escape(str(adv.path)),
            )
        console.print(ct)
        console.print(
            "[dim]tip: clean non-session caches explicitly with `sessiondex archive clean-caches --apply`[/dim]"
        )


@archive_app.command("run")
def archive_run_cmd(
    agent: Optional[list[str]] = typer.Option(
        None, "--agent", "-a", help="limit to agent(s), repeatable or comma-separated"
    ),
    older_than: Optional[str] = typer.Option(
        None, "--older-than", help="only sessions older than duration (e.g. 30d, 12h, 2w)"
    ),
    before: Optional[str] = typer.Option(
        None, "--before", help="only sessions before date (YYYY-MM-DD, -30d, ISO datetime)"
    ),
    cwd: Optional[str] = typer.Option(None, "--cwd", help="working directory glob"),
    session: Optional[list[str]] = typer.Option(
        None, "--session", help="specific session id(s), repeatable or comma-separated"
    ),
    native_archived: bool = typer.Option(
        False, "--native-archived", help="only sessions marked archived natively by their agent"
    ),
    min_size: Optional[str] = typer.Option(
        None, "--min-size", help="minimum estimated source size (e.g. 1M, 500K)"
    ),
    archive_dir: Optional[str] = typer.Option(
        None, "--archive-dir", help="override destination archive root directory"
    ),
    purge_source: bool = typer.Option(
        False,
        "--purge-source/--no-purge",
        help="purge verified live sources after deep verification (default: archive-only)",
    ),
    yes: bool = typer.Option(
        False, "--yes", "-y", help="confirm destructive source purge without interactive prompt"
    ),
    include_antigravity_db: Optional[bool] = typer.Option(
        None,
        "--include-antigravity-db/--no-include-antigravity-db",
        help="include Antigravity native SQLite .db files",
    ),
    include_opencode_events: Optional[bool] = typer.Option(
        None,
        "--include-opencode-events/--no-include-opencode-events",
        help="include OpenCode streaming event tables",
    ),
    include_kimi_server_events: Optional[bool] = typer.Option(
        None,
        "--include-kimi-server-events/--no-include-kimi-server-events",
        help="include Kimi server/events SSE replay logs",
    ),
    compression_level: Optional[int] = typer.Option(
        None, "--compression-level", min=1, max=22, help="Zstd compression level (1-22)"
    ),
    frame_target_kb: Optional[int] = typer.Option(
        None, "--frame-target-kb", min=64, max=16384, help="Zstd frame size in KiB"
    ),
    active_grace: int = typer.Option(
        300, "--active-grace", help="active-session mtime grace window in seconds"
    ),
    force_online_sqlite: bool = typer.Option(
        False,
        "--force-online-sqlite",
        help="skip SQLite VACUUM swap when live writer holds FD (passive checkpoint instead)",
    ),
    no_scan: bool = typer.Option(
        False, "--no-scan", help="skip automatic index update after archiving"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Losslessly archive eligible sessions into `.sdx` bundles (and optionally purge verified sources)."""
    cfg = load_config()
    try:
        older_days = _parse_duration_days(older_than) if older_than else None
        before_ts = search_mod.parse_date(before, end=True) if before else None
        min_bytes = _parse_size_bytes(min_size) if min_size else 0
        opts = _build_archive_options(
            cfg,
            include_antigravity_db=include_antigravity_db,
            include_opencode_events=include_opencode_events,
            include_kimi_server_events=include_kimi_server_events,
            compression_level=compression_level,
            frame_target_kb=frame_target_kb,
            active_grace_seconds=active_grace,
            force_online_sqlite=force_online_sqlite,
        )
        eff_agents, eff_sessions = _resolve_archive_session_filters(
            cfg, _split_csv(agent), _split_csv(session)
        )
        plan = plan_archive(
            cfg,
            agents=eff_agents,
            older_than_days=older_days,
            before_ts=before_ts,
            cwd_glob=cwd,
            session_ids=eff_sessions,
            native_archived_only=native_archived,
            min_bytes=min_bytes,
            options=opts,
        )
    except (ValueError, KeyError, ArchiveError) as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(2) from None

    if purge_source and plan.items:
        _confirm_destructive(
            f"Archive and PERMANENTLY PURGE live sources for {len(plan.items)} session tree(s) "
            f"({_fmt_bytes(plan.total_estimated_bytes)})?",
            yes=yes,
        )

    dest_root = (
        Path(archive_dir).expanduser() if archive_dir else cfg.effective_archive_dir()
    )
    try:
        res = run_archive(
            cfg,
            plan,
            archive_root=dest_root,
            purge_source=purge_source,
            options=opts,
        )
    except (ArchiveError, OSError, ValueError) as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(2) from None

    if not no_scan and (res.get("archived_count", 0) > 0 or res.get("purged_count", 0) > 0):
        eff_cfg = _cfg_with_archive_dir(cfg, dest_root)
        did_purge = bool(purge_source and res.get("purged_count", 0) > 0)
        scan_stats = scan_config(
            eff_cfg,
            prune=did_purge,
            archive_only=not did_purge,
        )
        res["scan"] = scan_stats.to_dict()

    if as_json:
        _print_json(res)
        return

    src_b = int(res.get("total_source_bytes") or 0)
    bun_b = int(res.get("total_bundle_bytes") or 0)
    ratio = f" ({bun_b / src_b * 100:.1f}%)" if src_b > 0 else ""
    console.print(
        f"[green]archived[/green] {res['archived_count']} session tree(s) -> "
        f"{rich_escape(res['archive_root'])}  batch={rich_escape(res['batch_id'])}"
    )
    console.print(
        f"  size: {_fmt_bytes(src_b)} -> {_fmt_bytes(bun_b)}{ratio}"
        f"  purged={res['purged_count']}  skipped_active={len(res['skipped_active'])}"
        f"  failed={len(res['failed'])}"
    )
    for f in res.get("failed") or []:
        err.print(
            f"[red]failed[/red] {rich_escape(str(f.get('agent')))}/"
            f"{rich_escape(str(f.get('root_session_id')))}: {rich_escape(str(f.get('error')))}"
        )


@archive_app.command("verify")
def archive_verify_cmd(
    path: Optional[str] = typer.Argument(
        None, help="path to a .sdx bundle file or directory containing .sdx bundles"
    ),
    verify_all: bool = typer.Option(
        False, "--all", help="verify all .sdx bundles across all online archive mounts"
    ),
    quick: bool = typer.Option(
        False, "--quick", help="skip deep decompression; check ZIP + manifest SHA-256 only"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Verify integrity of one `.sdx` bundle or all bundles across online archive mounts."""
    if path is not None and verify_all:
        err.print("[red]cannot combine PATH and --all[/red]")
        raise typer.Exit(2)
    if path is None and not verify_all:
        err.print("[red]specify a bundle PATH or pass --all[/red]")
        raise typer.Exit(2)

    targets: list[Path] = []
    if path is not None:
        p = Path(path).expanduser()
        if p.is_file():
            targets = [p]
        elif p.is_dir():
            targets = _walk_sdx_bundles(p)
        else:
            err.print(f"[red]path not found: {rich_escape(str(p))}[/red]")
            raise typer.Exit(2)
    else:
        cfg = load_config()
        for m in cfg.resolved_archive_mounts():
            if m.online:
                targets.extend(_walk_sdx_bundles(m.root_path))

    results: list[dict[str, Any]] = []
    verified_count = 0
    failed_count = 0
    for target in targets:
        try:
            info = verify_bundle(target, deep=not quick)
            results.append(
                {
                    "ok": True,
                    "path": str(target),
                    "archive_id": info.get("archive_id", ""),
                    "agent": info.get("agent", ""),
                    "root_session_id": info.get("root_session_id", ""),
                    "bundle_sha256": info.get("bundle_sha256", ""),
                    "bundle_bytes": info.get("bundle_bytes", 0),
                    "session_count": info.get("session_count", 0),
                    "member_count": info.get("member_count", 0),
                    "deep": not quick,
                }
            )
            verified_count += 1
        except (ArchiveError, OSError, ValueError) as exc:
            results.append(
                {
                    "ok": False,
                    "path": str(target),
                    "deep": not quick,
                    "error": str(exc),
                }
            )
            failed_count += 1

    payload = {
        "ok": failed_count == 0,
        "deep": not quick,
        "total": len(targets),
        "verified": verified_count,
        "failed": failed_count,
        "results": results,
    }
    if as_json:
        _print_json(payload)
        if failed_count > 0:
            raise typer.Exit(1)
        return

    mode = "quick" if quick else "deep"
    for r in results:
        if r["ok"]:
            console.print(
                f"[green]OK[/green] ({mode}) {rich_escape(r['path'])}  "
                f"[{rich_escape(r['agent'])}/{rich_escape(r['root_session_id'])}, "
                f"{r['session_count']} sess, {_fmt_bytes(r['bundle_bytes'])}]"
            )
        else:
            err.print(
                f"[red]FAIL[/red] ({mode}) {rich_escape(r['path'])}: {rich_escape(r['error'])}"
            )
    console.print(
        f"verified {verified_count}/{len(targets)} bundle(s) ({mode}, failed={failed_count})"
    )
    if failed_count > 0:
        raise typer.Exit(1)


@archive_app.command("purge-source")
def archive_purge_source_cmd(
    batch: Optional[str] = typer.Option(
        None, "--batch", help="restrict purge to a specific archive batch_id"
    ),
    archive_id: Optional[list[str]] = typer.Option(
        None, "--archive-id", help="restrict purge to specific archive_id(s), repeatable or csv"
    ),
    archive_dir: Optional[str] = typer.Option(
        None, "--archive-dir", help="archive root containing ledger.jsonl"
    ),
    yes: bool = typer.Option(
        False, "--yes", "-y", help="confirm destructive source purge without interactive prompt"
    ),
    active_grace: int = typer.Option(
        300, "--active-grace", help="active-session mtime grace window in seconds"
    ),
    force_online_sqlite: bool = typer.Option(
        False,
        "--force-online-sqlite",
        help="allow SQLite purge with passive WAL checkpoint when live writer holds FD",
    ),
    no_scan: bool = typer.Option(
        False, "--no-scan", help="skip automatic index update/prune after purge"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Deferred second-phase purge of live agent sources for already-verified `.sdx` bundles."""
    cfg = load_config()
    dest_root = (
        Path(archive_dir).expanduser() if archive_dir else cfg.effective_archive_dir()
    )
    scope = f"batch={batch}" if batch else (f"archive_id={','.join(_split_csv(archive_id) or [])}" if archive_id else "all unpurged archived sessions")
    _confirm_destructive(
        f"Re-verify `.sdx` bundles and PERMANENTLY PURGE live agent sources ({scope})?",
        yes=yes,
    )
    opts = _build_archive_options(
        cfg,
        active_grace_seconds=active_grace,
        force_online_sqlite=force_online_sqlite,
    )
    try:
        res = purge_sources_for_batch(
            cfg,
            dest_root,
            batch_id=batch,
            archive_ids=_split_csv(archive_id),
            options=opts,
        )
    except (ArchiveError, OSError, ValueError) as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(2) from None

    if not no_scan and res.get("purged_count", 0) > 0:
        eff_cfg = _cfg_with_archive_dir(cfg, dest_root)
        scan_stats = scan_config(eff_cfg, prune=True)
        res["scan"] = scan_stats.to_dict()

    if as_json:
        _print_json(res)
        return

    console.print(
        f"[green]purged[/green] {res['purged_count']} live session tree(s)  "
        f"skipped={len(res.get('skipped') or [])}  errors={len(res.get('errors') or [])}"
    )
    for e in res.get("errors") or []:
        err.print(
            f"[red]error[/red] {rich_escape(str(e.get('archive_id') or '-'))}: "
            f"{rich_escape(str(e.get('error')))}"
        )


@archive_app.command("pack-transfer")
def archive_pack_transfer_cmd(
    dest_label: str = typer.Option(
        ..., "--dest-label", help="destination label (e.g. 'Local PC Archive')"
    ),
    out: Optional[str] = typer.Option(
        None, "--out", "-o", help="output sdx-transfer/1 manifest JSON path"
    ),
    agent: Optional[list[str]] = typer.Option(
        None, "--agent", "-a", help="limit to agent(s), repeatable or comma-separated"
    ),
    include_already_transferred: bool = typer.Option(
        False,
        "--include-already-transferred",
        help="include bundles already recorded as transferred in ledger.jsonl",
    ),
    archive_dir: Optional[str] = typer.Option(
        None, "--archive-dir", help="source archive root directory"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Create a signed `sdx-transfer/1` batch manifest for Cloud-to-PC transfer."""
    cfg = load_config()
    src_root = (
        Path(archive_dir).expanduser() if archive_dir else cfg.effective_archive_dir()
    )
    try:
        res = pack_transfer(
            src_root,
            dest_label=dest_label,
            out_path=Path(out).expanduser() if out else None,
            agents=_split_csv(agent),
            include_already_transferred=include_already_transferred,
        )
    except (ArchiveError, OSError, ValueError) as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(2) from None

    if as_json:
        _print_json(res)
        return
    console.print(
        f"[green]packed transfer manifest[/green] {rich_escape(res['batch_id'])}\n"
        f"  dest: {rich_escape(res['dest_label'])}  bundles: {res['bundle_count']}  "
        f"size: {_fmt_bytes(res['total_bytes'])}\n"
        f"  manifest: {rich_escape(res['manifest_path'])}"
    )


@archive_app.command("export-batch")
def archive_export_batch_cmd(
    manifest: str = typer.Option(
        ..., "--manifest", help="path to signed sdx-transfer/1 manifest JSON"
    ),
    out_dir: str = typer.Option(
        ..., "--out-dir", help="output directory for split uncompressed .tar chunks"
    ),
    split_gb: float = typer.Option(
        2.0, "--split-gb", help="max chunk size in GiB (uncompressed tar for filesctl/manual copy)"
    ),
    archive_dir: Optional[str] = typer.Option(
        None, "--archive-dir", help="source archive root directory"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Export a transfer batch into split uncompressed `.tar` chunks for `filesctl` or manual copy."""
    cfg = load_config()
    src_root = (
        Path(archive_dir).expanduser() if archive_dir else cfg.effective_archive_dir()
    )
    try:
        res = export_batch(
            src_root,
            Path(manifest).expanduser(),
            Path(out_dir).expanduser(),
            split_gb=split_gb,
        )
    except (ArchiveError, OSError, ValueError) as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(2) from None

    if as_json:
        _print_json(res)
        return
    console.print(
        f"[green]exported batch[/green] {rich_escape(res['batch_id'])} -> "
        f"{rich_escape(res['out_dir'])} ({res['chunk_count']} chunk(s), "
        f"{res['bundle_count']} bundle(s), {_fmt_bytes(res['total_bytes'])})"
    )
    for c in res.get("chunks") or []:
        console.print(
            f"  part {c['part']:03d}: {rich_escape(c['filename'])} "
            f"({_fmt_bytes(c['bytes'])}, {len(c['bundles'])} bundle(s))"
        )


@archive_app.command("receive")
def archive_receive_cmd(
    manifest: str = typer.Option(
        ..., "--manifest", help="path to signed sdx-transfer/1 manifest JSON"
    ),
    source: str = typer.Option(
        ..., "--source", help="directory of .sdx/.tar chunks or single .tar file"
    ),
    receipt_out: Optional[str] = typer.Option(
        None, "--receipt-out", help="output path for signed sdx-receipt/1 JSON"
    ),
    archive_dir: Optional[str] = typer.Option(
        None, "--archive-dir", help="destination local archive root directory"
    ),
    no_scan: bool = typer.Option(
        False, "--no-scan", help="skip indexing received .sdx bundles into local index.sqlite"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Deep-verify and install transferred `.sdx` bundles, emit `sdx-receipt/1`, and index them."""
    cfg = load_config()
    dest_root = (
        Path(archive_dir).expanduser() if archive_dir else cfg.effective_archive_dir()
    )
    try:
        res = receive_batch(
            dest_root,
            Path(manifest).expanduser(),
            Path(source).expanduser(),
            receipt_out=Path(receipt_out).expanduser() if receipt_out else None,
        )
    except (ArchiveError, OSError, ValueError) as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(2) from None

    if not no_scan and res.get("verified_count", 0) > 0:
        eff_cfg = _cfg_with_archive_dir(cfg, dest_root)
        scan_stats = scan_config(eff_cfg, archive_only=True)
        res["scan"] = scan_stats.to_dict()

    if as_json:
        _print_json(res)
        if not res.get("all_verified"):
            raise typer.Exit(1)
        return

    badge = "[green]ALL VERIFIED[/green]" if res.get("all_verified") else "[red]PARTIAL/FAILED[/red]"
    console.print(
        f"{badge} batch={rich_escape(res['batch_id'])}  "
        f"verified={res['verified_count']}  failed={res['failed_count']}\n"
        f"  receipt: {rich_escape(res['receipt_path'])}"
    )
    for b in res.get("bundles") or []:
        if b.get("status") != "verified":
            err.print(
                f"[red]{rich_escape(str(b.get('status')))}[/red] "
                f"{rich_escape(str(b.get('relpath')))}: {rich_escape(str(b.get('error')))}"
            )
    if not res.get("all_verified"):
        raise typer.Exit(1)


@archive_app.command("purge-cloud")
def archive_purge_cloud_cmd(
    receipt: str = typer.Option(
        ..., "--receipt", help="path to verified sdx-receipt/1 JSON from receiving host"
    ),
    manifest: Optional[str] = typer.Option(
        None, "--manifest", help="optional matching sdx-transfer/1 manifest JSON"
    ),
    archive_dir: Optional[str] = typer.Option(
        None, "--archive-dir", help="cloud archive root directory"
    ),
    compact_index: bool = typer.Option(
        True,
        "--compact-index/--no-compact-index",
        help="rebuild and VACUUM index.sqlite after unlinking bundles to reclaim FTS5 orphan space",
    ),
    dry_run: bool = typer.Option(
        False, "--dry-run", help="preview bundles to purge without deleting anything"
    ),
    yes: bool = typer.Option(
        False, "--yes", "-y", help="confirm cloud bundle deletion without interactive prompt"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Receipt-gated deletion of transferred `.sdx` bundles + `moved_off_host` stubs + index compaction."""
    cfg = load_config()
    root = (
        Path(archive_dir).expanduser() if archive_dir else cfg.effective_archive_dir()
    )
    if not dry_run:
        _confirm_destructive(
            f"Verify receipt and delete transferred `.sdx` bundles from {root}?",
            yes=yes,
        )
    try:
        res = purge_cloud(
            root,
            Path(receipt).expanduser(),
            manifest_path=Path(manifest).expanduser() if manifest else None,
            dry_run=dry_run,
        )
    except (ArchiveError, OSError, ValueError) as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(2) from None

    compacted = False
    if not dry_run and compact_index and res.get("purged_count", 0) > 0:
        eff_cfg = _cfg_with_archive_dir(cfg, root)
        scan_stats = scan_config(eff_cfg, full=True)
        res["scan"] = scan_stats.to_dict()
        compacted = True
    res["compacted"] = compacted

    if as_json:
        _print_json(res)
        return

    verb = "[yellow]dry-run[/yellow]" if dry_run else "[green]purged[/green]"
    console.print(
        f"{verb} {res['purged_count']} bundle(s) ({_fmt_bytes(res['reclaimed_bytes'])}) "
        f"-> dest={rich_escape(res.get('dest_label') or '-')}"
        f"  compacted_index={compacted}"
    )


@archive_app.command("dedup")
def archive_dedup_cmd(
    apply: bool = typer.Option(
        False,
        "--apply",
        help="delete exact duplicates and strict-prefix superseded bundles (default: dry-run preview)",
    ),
    yes: bool = typer.Option(
        False, "--yes", "-y", help="confirm deletion when --apply is set"
    ),
    no_scan: bool = typer.Option(
        False, "--no-scan", help="skip pruning index.sqlite after --apply"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Detect and optionally remove exact duplicate & strict-prefix superseded `.sdx` bundles."""
    cfg = load_config()
    mounts = cfg.resolved_archive_mounts()
    if apply:
        _confirm_destructive(
            "Delete exact duplicate and strict-prefix superseded archive bundles across online mounts?",
            yes=yes,
        )
    try:
        res = dedup_archives(mounts, apply=apply)
    except (ArchiveError, OSError, ValueError) as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(2) from None

    if apply and not no_scan and res.get("removed_count", 0) > 0:
        scan_stats = scan_config(cfg, prune=True, archive_only=True)
        res["scan"] = scan_stats.to_dict()

    if as_json:
        _print_json(res)
        return

    console.print(
        f"scanned={res['scanned_bundles']}  exact_dups={len(res['exact_duplicates'])}  "
        f"prefix_superseded={len(res['prefix_superseded'])}  "
        f"diverged_kept={len(res['diverged_groups'])}"
    )
    if apply:
        console.print(
            f"[green]removed[/green] {res['removed_count']} bundle(s) "
            f"({_fmt_bytes(res['reclaimed_bytes'])} reclaimed)"
        )
    else:
        cand_bytes = sum(
            int(d.get("bytes") or 0)
            for d in (res["exact_duplicates"] + res["prefix_superseded"])
        )
        console.print(
            f"[dim]dry-run: {_fmt_bytes(cand_bytes)} reclaimable (pass --apply --yes to delete)[/dim]"
        )


@archive_app.command("restore")
def archive_restore_cmd(
    bundle_or_session: str = typer.Argument(
        ..., help="path to a .sdx bundle, archived session_id, agent/session_id, or agent name"
    ),
    session_id_arg: Optional[str] = typer.Argument(
        None, help="session_id when invoked as `archive restore <agent> <session_id>`"
    ),
    agent: Optional[str] = typer.Option(
        None, "--agent", "-a", help="agent name when restoring by session_id"
    ),
    target_root: Optional[str] = typer.Option(
        None, "--target-root", help="override target native agent root directory"
    ),
    force: bool = typer.Option(
        False, "--force", help="overwrite existing target files or DB rows"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Restore a verified `.sdx` bundle (or archived session_id) back to native agent storage."""
    cfg = load_config()
    bundle_path: Path | None = None
    if session_id_arg is None:
        cand_path = Path(bundle_or_session).expanduser()
        if cand_path.is_file():
            bundle_path = cand_path

    if bundle_path is None:
        if session_id_arg is not None:
            eff_agent = agent or bundle_or_session
            eff_sid = session_id_arg
        else:
            eff_agent = agent
            eff_sid = bundle_or_session
            if eff_agent is None and "/" in eff_sid and not eff_sid.endswith(".sdx"):
                first, rest = eff_sid.split("/", 1)
                if first.strip().lower() in AGENTS and rest.strip():
                    eff_agent = first.strip().lower()
                    eff_sid = rest.strip()
        with _open_index(cfg) as idx:
            try:
                row = idx.resolve_session(eff_agent, eff_sid)
            except ValueError as exc:
                err.print(f"[red]{rich_escape(str(exc))}[/red]")
                raise typer.Exit(2) from None
        if row is None:
            stub = reader.check_relocated_session(cfg, eff_agent, eff_sid)
            if stub is not None:
                err.print(f"[yellow]relocated: {rich_escape(stub['message'])}[/yellow]")
                raise typer.Exit(1)
            ref_str = f"{eff_agent}/{eff_sid}" if eff_agent else eff_sid
            err.print(
                f"[red]archived session or bundle not found: {rich_escape(ref_str)}[/red]"
            )
            raise typer.Exit(1)
        if str(row.get("storage") or "live") != "archive":
            err.print(
                f"[yellow]session {rich_escape(row['agent'])}/{rich_escape(row['session_id'])} "
                "is already live (not archived)[/yellow]"
            )
            raise typer.Exit(2)
        mounts_by_id = {m.mount_id: m for m in cfg.resolved_archive_mounts()}
        try:
            bundle_path = resolve_bundle_path(
                str(row.get("archive_mount") or ""),
                str(row.get("archive_relpath") or ""),
                mounts_by_id,
            )
        except ArchiveOfflineError as exc:
            with _open_index(cfg) as idx_err:
                _print_offline_error(exc, idx=idx_err)
            raise typer.Exit(2) from None
        except (FileNotFoundError, ValueError) as exc:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
            raise typer.Exit(2) from None

    try:
        res = restore_session(
            cfg,
            bundle_path,
            target_root=Path(target_root).expanduser() if target_root else None,
            force=force,
        )
    except (ArchiveError, OSError, ValueError, KeyError) as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(2) from None

    if as_json:
        _print_json(res)
        return
    console.print(
        f"[green]restored[/green] {rich_escape(str(res.get('agent') or '-'))}/"
        f"{rich_escape(str(res.get('root_session_id') or '-'))} from "
        f"{rich_escape(str(bundle_path))}"
    )


@archive_app.command("mounts")
def archive_mounts_cmd(
    action: str = typer.Argument("list", help="list | add | remove | init"),
    arg1: Optional[str] = typer.Argument(
        None, help="mount name (add/remove) or archive directory path (init)"
    ),
    arg2: Optional[str] = typer.Argument(None, help="archive directory path (for add)"),
    label: str = typer.Option(
        "", "--label", help="human-readable mount label (for add/init)"
    ),
    removable: bool = typer.Option(
        False, "--removable", help="mark mount as removable cold storage (for add/init)"
    ),
    config_file: Optional[str] = typer.Option(
        None, "--file", "-f", help="target config.toml file"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """List, initialize, add, or remove archive.mounts entries and .sessiondex-archive.json sentinels."""
    act = (action or "list").strip().lower()
    target_cfg = resolve_config_path(config_file)

    if act == "list":
        cfg = load_config(target_cfg)
        idx: Index | None = None
        try:
            if cfg.index_path.exists():
                idx = Index(cfg.index_path)
            mounts = _collect_archive_mounts_summary(cfg, idx)
        finally:
            if idx is not None:
                idx.close()
        payload = {
            "archive_dir": str(cfg.effective_archive_dir()),
            "config_path": str(target_cfg),
            "mounts": mounts,
        }
        if as_json:
            _print_json(payload)
            return
        table = Table(title="archive mounts")
        table.add_column("mount_id", style="cyan")
        table.add_column("label")
        table.add_column("status")
        table.add_column("type")
        table.add_column("bundles", justify="right")
        table.add_column("indexed", justify="right")
        table.add_column("path", style="dim")
        for m in mounts:
            table.add_row(
                rich_escape(m["mount_id"]),
                rich_escape(m["label"] or "-"),
                "[green]online[/green]" if m["online"] else "[yellow]offline[/yellow]",
                "primary" if m["primary"] else ("removable" if m["removable"] else "mount"),
                str(m["bundles"]),
                str(m["sessions"]),
                rich_escape(m["root_path"]),
            )
        console.print(table)
        return

    if act == "init":
        if not arg1:
            err.print("[red]`archive mounts init` requires a directory PATH[/red]")
            raise typer.Exit(2)
        try:
            m = ensure_archive_root(
                Path(arg1).expanduser(), label=label, removable=removable
            )
        except (OSError, ValueError) as exc:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
            raise typer.Exit(2) from None
        payload = {
            "mount_id": m.mount_id,
            "label": m.label,
            "root_path": str(m.root_path),
            "removable": m.removable,
            "online": m.online,
            "sentinel": str(m.root_path / SENTINEL_FILENAME),
        }
        if as_json:
            _print_json(payload)
            return
        console.print(
            f"[green]initialized archive root[/green] {rich_escape(str(m.root_path))}  "
            f"mount_id={rich_escape(m.mount_id)}  label={rich_escape(m.label)}  "
            f"removable={m.removable}"
        )
        return

    if act == "add":
        if not arg1 or not arg2:
            err.print("[red]`archive mounts add` requires <name> <path>[/red]")
            raise typer.Exit(2)
        try:
            res = set_archive_mount(arg1, arg2, config_path=target_cfg)
        except ValueError as exc:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
            raise typer.Exit(2) from None
        mount_path = Path(res["path"]).expanduser()
        if mount_path.is_dir():
            sentinel_exists = (mount_path / SENTINEL_FILENAME).is_file()
            init_label = label or ("" if sentinel_exists else arg1)
            m = ensure_archive_root(
                mount_path, label=init_label, removable=removable
            )
        else:
            m = probe_mount(
                mount_path,
                fallback_id=arg1,
                label=label or arg1,
                removable=True,
            )
        payload = {
            **res,
            "mount_id": m.mount_id,
            "label": m.label,
            "removable": m.removable,
            "online": m.online,
        }
        if as_json:
            _print_json(payload)
            return
        st_disp = "[green]online[/green]" if m.online else "[yellow]offline[/yellow]"
        console.print(
            f"[green]added mount[/green] {rich_escape(arg1)} -> {rich_escape(res['path'])} "
            f"({st_disp}, mount_id={rich_escape(m.mount_id)})"
        )
        return

    if act in ("remove", "rm", "del"):
        if not arg1:
            err.print("[red]`archive mounts remove` requires <name>[/red]")
            raise typer.Exit(2)
        try:
            res = unset_archive_mount(arg1, config_path=target_cfg)
        except ValueError as exc:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
            raise typer.Exit(2) from None
        if as_json:
            _print_json(res)
            return
        if res["existed"]:
            console.print(
                f"[green]removed mount[/green] {rich_escape(arg1)} from {rich_escape(res['config_path'])}"
            )
        else:
            console.print(f"[yellow]mount not found in config:[/yellow] {rich_escape(arg1)}")
        return

    err.print(
        f"[red]unknown mounts action {rich_escape(repr(action))}; expected: list, add, remove, init[/red]"
    )
    raise typer.Exit(2)


@archive_app.command("clean-caches")
def archive_clean_caches_cmd(
    agent: Optional[list[str]] = typer.Option(
        None, "--agent", "-a", help="limit to agent(s), repeatable or comma-separated"
    ),
    cache_id: Optional[list[str]] = typer.Option(
        None, "--id", help="limit to specific cache advisory id(s), repeatable or csv"
    ),
    apply: bool = typer.Option(
        False, "--apply", help="delete eligible non-session cache/backup dirs (default: dry-run)"
    ),
    yes: bool = typer.Option(
        False, "--yes", "-y", help="confirm deletion when --apply is set"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Inspect or explicitly clean large non-session agent caches and upgrade backups."""
    cfg = load_config()
    agents_list = _split_csv(agent)
    ids_list = _split_csv(cache_id)

    try:
        if apply:
            preview = clean_caches(cfg, agents=agents_list, ids=ids_list, dry_run=True)
            if preview["cleaned_count"] > 0:
                _confirm_destructive(
                    f"Delete {preview['cleaned_count']} non-session cache/backup item(s) "
                    f"({_fmt_bytes(preview['reclaimed_bytes'])})?",
                    yes=yes,
                )
        res = clean_caches(cfg, agents=agents_list, ids=ids_list, dry_run=not apply)
    except (KeyError, ValueError, ArchiveError, OSError) as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(2) from None

    if as_json:
        _print_json(res)
        return

    title = (
        f"cleaned caches ({res['cleaned_count']} item(s), {_fmt_bytes(res['reclaimed_bytes'])})"
        if apply
        else f"reclaimable non-session caches ({res['cleaned_count']} item(s), {_fmt_bytes(res['reclaimed_bytes'])})"
    )
    table = Table(title=title)
    table.add_column("id", style="cyan")
    table.add_column("agent")
    table.add_column("size", justify="right")
    table.add_column("description")
    table.add_column("path", style="dim")
    for c in res.get("cleaned") or []:
        table.add_row(
            rich_escape(str(c["id"])),
            rich_escape(str(c["agent"])),
            _fmt_bytes(c.get("bytes")),
            rich_escape(str(c.get("description") or "")),
            rich_escape(str(c.get("path") or "")),
        )
    console.print(table)
    for sk in res.get("skipped") or []:
        err.print(
            f"[yellow]skipped[/yellow] {rich_escape(str(sk.get('id')))}: "
            f"{rich_escape(str(sk.get('reason')))}"
        )
    if not apply and res["cleaned_count"] > 0:
        console.print("[dim]dry-run only: pass --apply --yes to delete these caches[/dim]")


@archive_app.command("ledger")
def archive_ledger_cmd(
    event: Optional[list[str]] = typer.Option(
        None, "--event", "-e", help="filter event type(s), repeatable or csv (e.g. archived,session_deleted,restored)"
    ),
    agent: Optional[list[str]] = typer.Option(
        None, "--agent", "-a", help="filter by agent(s), repeatable or csv"
    ),
    limit: int = typer.Option(50, "--limit", "-l", min=1, max=500, help="max recent events to show"),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """Inspect recent session lifecycle audit events across archive ledger files."""
    cfg = load_config()
    want_events = set(_split_csv(event) or [])
    want_agents = {a.lower() for a in (_split_csv(agent) or [])}
    events: list[dict[str, Any]] = []
    by_event: dict[str, int] = {}

    for root in cfg.all_archive_roots():
        for ev in read_ledger(root):
            ev_type = str(ev.get("event") or "unknown")
            by_event[ev_type] = by_event.get(ev_type, 0) + 1
            if want_events and ev_type not in want_events:
                continue
            ev_ag = str(ev.get("agent") or "").lower()
            if want_agents and ev_ag not in want_agents:
                continue
            events.append({**ev, "mount_root": str(root)})

    events.sort(key=lambda e: int(e.get("ts") or 0), reverse=True)
    sliced = events[:limit]
    payload = {"total": len(events), "by_event": by_event, "items": sliced}
    if as_json:
        _print_json(payload)
        return

    if not sliced:
        console.print("[dim]no matching ledger events[/dim]")
        return

    table = Table(title=f"lifecycle ledger ({len(sliced)} of {len(events)} event(s))")
    table.add_column("time", style="dim", no_wrap=True)
    table.add_column("event", no_wrap=True)
    table.add_column("agent", no_wrap=True)
    table.add_column("root_session_id", style="cyan", max_width=32)
    table.add_column("size", justify="right", no_wrap=True)
    table.add_column("details", max_width=44, overflow="ellipsis")
    for ev in sliced:
        ev_type = str(ev.get("event") or "unknown")
        if ev_type in ("session_deleted", "bundle_deleted"):
            ev_disp = f"[bold red]{rich_escape(ev_type)}[/bold red]"
        elif ev_type in ("source_purged", "moved_off_host", "dedup_removed"):
            ev_disp = f"[yellow]{rich_escape(ev_type)}[/yellow]"
        else:
            ev_disp = f"[green]{rich_escape(ev_type)}[/green]"
        sz = ev.get("bundle_bytes") or ev.get("bytes") or 0
        detail_parts = []
        if ev.get("scope"):
            detail_parts.append(f"scope={ev['scope']}")
        if ev.get("dest_label"):
            detail_parts.append(f"dest={ev['dest_label']}")
        if ev.get("relpath"):
            detail_parts.append(str(ev["relpath"]))
        if ev.get("reason"):
            detail_parts.append(str(ev["reason"]))
        table.add_row(
            _fmt_ts_ms(ev.get("ts")),
            ev_disp,
            rich_escape(str(ev.get("agent") or "-")),
            rich_escape(str(ev.get("root_session_id") or ev.get("batch_id") or "-")[-32:]),
            _fmt_bytes(sz) if sz else "-",
            rich_escape(" · ".join(detail_parts) or "-"),
        )
    console.print(table)


# -- `sessiondex delete`: permanent session deletion (with prominent red warning) --


def _render_delete_danger_warning(
    *,
    tree_count: int,
    session_count: int,
    live_bytes: int,
    archive_bytes: int,
    scope: str,
) -> None:
    total_b = live_bytes + archive_bytes
    scope_desc = {
        "all": "Live agent storage AND .sdx archive bundles",
        "live": "Live agent storage ONLY (.sdx archives kept intact)",
        "archive": ".sdx archive bundles ONLY (live agent storage kept intact)",
    }.get(scope, scope)
    lines = [
        "[bold red]WARNING: This action PERMANENTLY deletes session data from disk and CANNOT be undone![/bold red]",
        "",
        f"  Scope:        [bold]{rich_escape(scope_desc)}[/bold]",
        f"  Targets:      [bold red]{tree_count} session tree(s)[/bold red] ({session_count} total session(s) incl. subagents)",
        f"  Reclaiming:   [bold red]{_fmt_bytes(total_b)}[/bold red]  "
        f"(live={_fmt_bytes(live_bytes)}, archive={_fmt_bytes(archive_bytes)})",
        "",
        "[dim]Tip: To free space safely while keeping a searchable lossless backup, use "
        "`sessiondex archive run --purge-source` instead.[/dim]",
    ]
    err.print(
        Panel(
            "\n".join(lines),
            title="[bold red]PERMANENT DELETION — IRREVERSIBLE[/bold red]",
            border_style="bold red",
            expand=False,
        )
    )


@app.command("delete")
def delete_cmd(
    target: Optional[str] = typer.Argument(
        None,
        help="session_id, agent/session_id, or agent name (paired with second argument)",
    ),
    session_id_arg: Optional[str] = typer.Argument(
        None,
        help="session_id when invoked as `sessiondex delete <agent> <session_id>`",
    ),
    agent: Optional[list[str]] = typer.Option(
        None, "--agent", "-a", help="limit to agent(s), repeatable or comma-separated"
    ),
    session: Optional[list[str]] = typer.Option(
        None, "--session", "-s", help="specific session id(s) or prefixes, repeatable or csv"
    ),
    older_than: Optional[str] = typer.Option(
        None, "--older-than", help="only sessions older than duration (e.g. 30d, 12h, 2w)"
    ),
    before: Optional[str] = typer.Option(
        None, "--before", help="only sessions before date (YYYY-MM-DD, -30d, ISO datetime)"
    ),
    cwd: Optional[str] = typer.Option(None, "--cwd", help="working directory glob"),
    scope: str = typer.Option(
        "all",
        "--scope",
        "--storage",
        help="what storage copies to delete: all (default) | live | archive",
    ),
    native_archived: bool = typer.Option(
        False, "--native-archived", help="only sessions marked archived natively by their agent"
    ),
    min_size: Optional[str] = typer.Option(
        None, "--min-size", help="minimum estimated size to match (e.g. 1M, 500K)"
    ),
    dry_run: bool = typer.Option(
        False, "--dry-run", "-n", help="preview blast radius without deleting anything"
    ),
    active_grace: int = typer.Option(
        300, "--active-grace", help="active-session mtime grace window in seconds"
    ),
    force_online_sqlite: bool = typer.Option(
        False,
        "--force-online-sqlite",
        help="allow SQLite delete with passive WAL checkpoint when live writer holds FD",
    ),
    compact_index: bool = typer.Option(
        False,
        "--compact-index",
        help="rebuild and VACUUM index.sqlite after deleting to reclaim orphan FTS5 space",
    ),
    no_scan: bool = typer.Option(
        False, "--no-scan", help="skip updating index.sqlite after deletion"
    ),
    yes: bool = typer.Option(
        False, "--yes", "-y", help="confirm permanent deletion without interactive prompt"
    ),
    as_json: bool = typer.Option(False, "--json", help="machine-readable JSON output"),
) -> None:
    """PERMANENTLY delete session(s) from live agent storage and/or `.sdx` archives (irreversible).

    Examples:
      sessiondex delete 169dea0b --dry-run
      sessiondex delete claude 169dea0b
      sessiondex delete claude/169dea0b --scope live --yes
      sessiondex delete --agent claude --older-than 60d --dry-run
    """
    cfg = load_config()
    agents_list = _split_csv(agent) or []
    sessions_list = _split_csv(session) or []

    # Parse positional target(s)
    if target is not None:
        if session_id_arg is not None:
            if target.strip().lower() not in ("auto", "*"):
                agents_list.append(target.strip().lower())
            sessions_list.append(session_id_arg.strip())
        else:
            raw_t = target.strip()
            if "/" in raw_t:
                first, rest = raw_t.split("/", 1)
                if first.strip().lower() in AGENTS and rest.strip():
                    agents_list.append(first.strip().lower())
                    sessions_list.append(rest.strip())
                else:
                    sessions_list.append(raw_t)
            else:
                sessions_list.append(raw_t)

    has_selector = bool(
        agents_list
        or sessions_list
        or older_than
        or before
        or cwd
        or native_archived
        or min_size
    )
    if not has_selector:
        err.print(
            "[bold red]refusing bare `sessiondex delete` without target or filters[/bold red]\n"
            "Specify a session ID (`sessiondex delete <id>`) or filter flags "
            "(`--agent`, `--older-than`, `--before`, `--cwd`, `--session`). "
            "Use `--dry-run` first to preview."
        )
        raise typer.Exit(2)

    idx: Index | None = None
    try:
        older_days = _parse_duration_days(older_than) if older_than else None
        before_ts = search_mod.parse_date(before, end=True) if before else None
        min_bytes = _parse_size_bytes(min_size) if min_size else 0
        opts = _build_archive_options(
            cfg,
            active_grace_seconds=active_grace,
            force_online_sqlite=force_online_sqlite,
        )
        eff_agents, eff_sessions = _resolve_archive_session_filters(
            cfg, agents_list or None, sessions_list or None
        )
        if cfg.index_path.exists():
            idx = Index(cfg.index_path)

        plan = plan_delete(
            cfg,
            agents=eff_agents,
            older_than_days=older_days,
            before_ts=before_ts,
            cwd_glob=cwd,
            session_ids=eff_sessions,
            native_archived_only=native_archived,
            min_bytes=min_bytes,
            scope=scope,
            idx=idx,
            options=opts,
        )
    except (ValueError, KeyError, ArchiveError) as exc:
        if idx is not None:
            idx.close()
        err.print(f"[bold red]{rich_escape(str(exc))}[/bold red]")
        raise typer.Exit(2) from None

    try:
        if not plan.items:
            if as_json:
                _print_json(
                    {
                        "dry_run": bool(dry_run),
                        "deleted_count": 0,
                        **plan.to_dict(),
                    }
                )
            else:
                if plan.skipped_active:
                    err.print(
                        f"[bold yellow]blocked:[/bold yellow] {len(plan.skipped_active)} session tree(s) "
                        "are currently active/locked:"
                    )
                    for it in plan.skipped_active:
                        err.print(
                            f"  [yellow]{rich_escape(it.agent)}/{rich_escape(it.root_session_id)}[/yellow]: "
                            f"{rich_escape(it.active_reason)}"
                        )
                if plan.offline_blocked:
                    for it in plan.offline_blocked:
                        err.print(
                            f"[bold red]archive mount offline:[/bold red] "
                            f"{rich_escape(it.offline_mount_label or it.offline_mount_id)} "
                            f"({rich_escape(it.offline_mount_path or '-')}) — mount the archive volume before deleting"
                        )
                if not plan.skipped_active and not plan.offline_blocked:
                    if sessions_list and len(sessions_list) == 1:
                        stub = reader.check_relocated_session(
                            cfg,
                            eff_agents[0] if eff_agents and len(eff_agents) == 1 else None,
                            sessions_list[0],
                        )
                        if stub is not None:
                            err.print(
                                f"[yellow]relocated: {rich_escape(stub['message'])}[/yellow]"
                            )
                            raise typer.Exit(1)
                    err.print("[yellow]no matching sessions found to delete[/yellow]")
            if plan.skipped_active or plan.offline_blocked or sessions_list:
                raise typer.Exit(1)
            return

        total_trees = len(plan.items)
        total_sessions = sum(max(1, len(it.session_ids)) for it in plan.items)

        if dry_run:
            if as_json:
                _print_json({"dry_run": True, **plan.to_dict()})
                return
            tbl = Table(
                title=f"[bold red]DELETE PREVIEW (dry-run)[/bold red]: {total_trees} tree(s), "
                f"{total_sessions} session(s), {_fmt_bytes(plan.total_bytes)}  [scope={plan.scope}]",
                border_style="red",
            )
            tbl.add_column("agent")
            tbl.add_column("root_session_id", style="cyan", max_width=32)
            tbl.add_column("trees", justify="right")
            tbl.add_column("live", justify="right", style="red")
            tbl.add_column("archive", justify="right", style="red")
            tbl.add_column("last activity", style="dim")
            tbl.add_column("title", max_width=32, overflow="ellipsis")
            for it in plan.items:
                live_disp = _fmt_bytes(it.live_bytes) if it.has_live else ("stale-idx" if it.stale_index_only else "-")
                arch_disp = _fmt_bytes(it.archive_bytes) if it.has_archive else "-"
                tbl.add_row(
                    rich_escape(it.agent),
                    rich_escape(it.root_session_id[-32:]),
                    str(max(1, len(it.session_ids))),
                    live_disp,
                    arch_disp,
                    _fmt_ts_ms(it.last_ts or it.first_ts),
                    rich_escape(it.title or "-"),
                )
            console.print(tbl)
            if plan.skipped_active:
                err.print(
                    f"[yellow]skipped {len(plan.skipped_active)} active/locked tree(s)[/yellow]"
                )
            if plan.offline_blocked:
                err.print(
                    f"[red]blocked {len(plan.offline_blocked)} tree(s) on offline archive mount(s)[/red]"
                )
            console.print(
                "[dim]dry-run only: nothing was deleted. Re-run without --dry-run (or add --yes) to permanently delete.[/dim]"
            )
            return

        if not as_json:
            tbl = Table(
                title=f"[bold red]Sessions queued for PERMANENT DELETION[/bold red] [scope={plan.scope}]",
                border_style="red",
            )
            tbl.add_column("agent")
            tbl.add_column("root_session_id", style="cyan", max_width=32)
            tbl.add_column("trees", justify="right")
            tbl.add_column("live", justify="right", style="bold red")
            tbl.add_column("archive", justify="right", style="bold red")
            tbl.add_column("title", max_width=34, overflow="ellipsis")
            for it in plan.items[:25]:
                live_disp = _fmt_bytes(it.live_bytes) if it.has_live else ("stale-idx" if it.stale_index_only else "-")
                arch_disp = _fmt_bytes(it.archive_bytes) if it.has_archive else "-"
                tbl.add_row(
                    rich_escape(it.agent),
                    rich_escape(it.root_session_id[-32:]),
                    str(max(1, len(it.session_ids))),
                    live_disp,
                    arch_disp,
                    rich_escape(it.title or "-"),
                )
            if total_trees > 25:
                tbl.add_row("...", f"+{total_trees - 25} more", "", "", "", "")
            console.print(tbl)
            _render_delete_danger_warning(
                tree_count=total_trees,
                session_count=total_sessions,
                live_bytes=plan.total_live_bytes,
                archive_bytes=plan.total_archive_bytes,
                scope=plan.scope,
            )

        if not yes:
            if sys.stdin is None or not sys.stdin.isatty():
                err.print(
                    "[bold red]refusing permanent deletion in non-interactive mode; "
                    "re-run with --yes to confirm[/bold red]"
                )
                raise typer.Exit(2)
            err.print(
                f"[bold red]PERMANENTLY DELETE {total_trees} session tree(s) "
                f"({total_sessions} session(s), {_fmt_bytes(plan.total_bytes)})?[/bold red]"
            )
            if not typer.confirm("Proceed with irreversible deletion?", default=False):
                err.print("[yellow]aborted — nothing was deleted[/yellow]")
                raise typer.Exit(1)

        res = delete_sessions(
            cfg,
            plan,
            options=opts,
            idx=None if no_scan else idx,
        )

        compacted = False
        if compact_index and not no_scan and int(res.get("deleted_count") or 0) > 0:
            if idx is not None:
                idx.close()
                idx = None
            scan_stats = scan_config(cfg, full=True)
            res["scan"] = scan_stats.to_dict()
            compacted = True
        res["compacted_index"] = compacted

        if as_json:
            _print_json(res)
            if int(res.get("deleted_count") or 0) == 0 and (res.get("errors") or res.get("skipped_active")):
                raise typer.Exit(1)
            return

        console.print(
            f"[bold red]deleted[/bold red] {res['deleted_count']} session tree(s)  "
            f"reclaimed={_fmt_bytes(res['reclaimed_bytes'])} "
            f"(live={_fmt_bytes(res['reclaimed_live_bytes'])}, archive={_fmt_bytes(res['reclaimed_archive_bytes'])})  "
            f"skipped_active={len(res.get('skipped_active') or [])}  "
            f"errors={len(res.get('errors') or [])}"
        )
        for sk in res.get("skipped_active") or []:
            err.print(
                f"[yellow]skipped (active)[/yellow] {rich_escape(str(sk.get('agent')))}/"
                f"{rich_escape(str(sk.get('root_session_id')))}: {rich_escape(str(sk.get('reason')))}"
            )
        for e in res.get("errors") or []:
            err.print(
                f"[red]error[/red] {rich_escape(str(e.get('agent')))}/"
                f"{rich_escape(str(e.get('root_session_id')))}: {rich_escape(str(e.get('error')))}"
            )
        if not compacted and int(res.get("deleted_count") or 0) > 0:
            console.print(
                "[dim]tip: run `sessiondex scan --full` (or pass `--compact-index`) to reclaim FTS5 orphan space in index.sqlite[/dim]"
            )
    finally:
        if idx is not None:
            idx.close()


# -- `sessiondex config`: print + git-style single-key read/write/unset -------


@app.command("config")
def config_cmd(
    key: Optional[str] = typer.Argument(
        None, help="dotted key (e.g. web.enabled, server.port, service.autostart)"
    ),
    value: Optional[str] = typer.Argument(
        None, help="new value to write to config.toml (omit to read)"
    ),
    list_all: bool = typer.Option(
        False, "--list", "-l", help="list all config keys as key=value (git-config style)"
    ),
    get_mode: bool = typer.Option(
        False, "--get", help="read a single config key (git-config style alias)"
    ),
    unset: bool = typer.Option(
        False, "--unset", help="remove a key from config.toml (falls back to default/env)"
    ),
    show_origin: bool = typer.Option(
        False, "--show-origin", help="prefix values with their source (default / file:... / env:...)"
    ),
    show_secrets: bool = typer.Option(
        False, "--show-secrets", help="reveal sensitive values such as server.token"
    ),
    config_file: Optional[str] = typer.Option(
        None, "--file", "-f", help="target a specific config.toml file"
    ),
    init: bool = typer.Option(False, "--init", help="write a starter config.toml"),
    no_web: bool = typer.Option(
        False, "--no-web", help="with --init: write web.enabled = false (disable local Web UI hosting)"
    ),
    no_autostart: bool = typer.Option(
        False, "--no-autostart", help="with --init: write service.autostart = false (disable OS autostart)"
    ),
    no_sync: bool = typer.Option(
        False, "--no-sync", help="skip syncing OS autostart when changing service.autostart or running --init"
    ),
    force: bool = typer.Option(False, "--force", help="with --init: overwrite an existing config.toml"),
    show_path: bool = typer.Option(False, "--path", help="print only the config file path"),
    raw: bool = typer.Option(False, "--raw", help="print the raw config.toml file contents"),
    as_json: bool = typer.Option(False, "--json", help="print machine-readable JSON"),
) -> None:
    """Print, initialize, or read/write individual sessiondex settings (git-config style).

    Examples:
      sessiondex config                          # print full resolved config summary
      sessiondex config --list [--show-origin]   # print all key=value pairs
      sessiondex config web.enabled              # read one setting
      sessiondex config server.port 9000         # write one setting to config.toml
      sessiondex config service.autostart false  # disable OS login autostart
      sessiondex config --unset server.port      # revert a setting to default
    """
    target = resolve_config_path(config_file)

    if show_path:
        sys.stdout.write(str(target) + "\n")
        return

    if raw:
        if not target.is_file():
            err.print(
                f"[yellow]config file does not exist yet: {rich_escape(str(target))}[/yellow]"
                " (run `sessiondex config --init`)"
            )
            raise typer.Exit(1)
        sys.stdout.write(target.read_text(encoding="utf-8-sig"))
        return

    if init:
        if key is not None or value is not None or list_all or unset or get_mode:
            err.print("[red]--init cannot be combined with key/value, --list, --get, or --unset[/red]")
            raise typer.Exit(2)
        try:
            written = write_default_config(
                target,
                web_enabled=not no_web,
                autostart=not no_autostart,
                overwrite=force,
            )
        except FileExistsError as exc:
            err.print(f"[yellow]{rich_escape(str(exc))}[/yellow] (pass --force to overwrite)")
            raise typer.Exit(1) from None
        sync_note = ""
        if not no_sync and _can_sync_service_implicitly():
            sync_res = service.sync_autostart(load_config(written), start=False, stop=False)
            sync_note = f", autostart_service={sync_res['action']}:{sync_res['backend']}"
        console.print(
            f"[green]wrote[/green] {rich_escape(str(written))}"
            f" (web.enabled={'false' if no_web else 'true'},"
            f" service.autostart={'false' if no_autostart else 'true'}{rich_escape(sync_note)})"
        )
        return

    if unset:
        if key is None or value is not None:
            err.print("[red]--unset requires exactly one <key> argument[/red]")
            raise typer.Exit(2)
        try:
            res = unset_config_value(key, config_path=target)
        except (KeyError, ValueError) as exc:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
            raise typer.Exit(2) from None
        if res["autostart_touched"] and not no_sync and _can_sync_service_implicitly():
            res["service_sync"] = service.sync_autostart(
                load_config(target), start=False, stop=False
            )
        if as_json:
            _print_json(res)
            return
        eff = format_scalar(res["value"]) or "(unset)"
        console.print(
            f"[green]unset[/green] {rich_escape(res['key'])}"
            f" (effective: {rich_escape(eff)}, source: {rich_escape(res['source'])})"
        )
        return

    if list_all:
        if key is not None or value is not None or get_mode:
            err.print("[red]--list cannot be combined with <key>/<value> or --get[/red]")
            raise typer.Exit(2)
        try:
            info = inspect_config(target, include_secrets=show_secrets)
        except ValueError as exc:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
            raise typer.Exit(2) from None
        if as_json:
            _print_json(info["entries"])
            return
        for entry in info["entries"]:
            val_str = format_scalar(entry["value"], kind=entry["type"])
            if show_origin:
                sys.stdout.write(f"{entry['source']}\t{entry['key']}={val_str}\n")
            else:
                sys.stdout.write(f"{entry['key']}={val_str}\n")
        return

    if get_mode:
        if key is None or value is not None:
            err.print("[red]--get requires exactly one <key> argument[/red]")
            raise typer.Exit(2)

    # Single-key read: `sessiondex config <key>` or `sessiondex config --get <key>`
    if key is not None and value is None:
        try:
            entry = get_config_entry(
                key,
                config_path=target,
                include_secrets=True if (not as_json or show_secrets) else False,
            )
        except (KeyError, ValueError) as exc:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
            raise typer.Exit(2) from None
        if as_json:
            _print_json(entry)
            return
        if entry["value"] is None:
            raise typer.Exit(1)
        val_str = format_scalar(entry["value"], kind=entry["type"])
        if show_origin:
            sys.stdout.write(f"{entry['source']}\t{val_str}\n")
        else:
            sys.stdout.write(f"{val_str}\n")
        return

    # Single-key write: `sessiondex config <key> <value>`
    if key is not None and value is not None:
        try:
            res = set_config_value(key, value, config_path=target)
        except (KeyError, ValueError) as exc:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
            raise typer.Exit(2) from None
        if res["autostart_touched"] and not no_sync and _can_sync_service_implicitly():
            res["service_sync"] = service.sync_autostart(
                load_config(target), start=False, stop=False
            )
        if as_json:
            _print_json(res)
            return
        shown_val = format_scalar(res["file_value"]) if res["file_value"] is not None else "(unset)"
        console.print(
            f"[green]set[/green] {rich_escape(res['key'])} = {rich_escape(shown_val)}"
            f" -> {rich_escape(res['config_path'])}"
        )
        if res["env_override"]:
            err.print(
                f"[yellow]note:[/yellow] {rich_escape(res['source'])} currently overrides"
                f" config.toml (effective value: {rich_escape(format_scalar(res['value']))})"
            )
        sync_info = res.get("service_sync")
        if isinstance(sync_info, dict):
            console.print(
                f"[dim]autostart {sync_info['action']} ({rich_escape(sync_info['backend'])})"
                f" -> {rich_escape(sync_info['service_path'])}[/dim]"
            )
        return

    # Default: print full resolved configuration summary
    try:
        info = inspect_config(target, include_secrets=show_secrets)
        cfg = load_config(target)
    except ValueError as exc:
        err.print(f"[red]{rich_escape(str(exc))}[/red]")
        raise typer.Exit(2) from None
    auto = service.autostart_status(cfg)
    info["autostart_status"] = auto
    if as_json:
        _print_json(info)
        return

    exists_tag = (
        "[green]loaded[/green]"
        if target.is_file()
        else "[dim]not created (run `sessiondex config --init` or `sessiondex config <key> <val>`)[/dim]"
    )
    console.print(f"config file: {rich_escape(str(target))} ({exists_tag})")
    table = Table(title="sessiondex configuration")
    table.add_column("key", style="cyan")
    table.add_column("value")
    table.add_column("source", style="dim")
    for entry in info["entries"]:
        if entry["sensitive"]:
            val_disp = (
                (format_scalar(entry["value"]) or "(unset)")
                if show_secrets
                else ("[green]set[/green]" if cfg.token else "[dim]none[/dim]")
            )
        else:
            val_disp = rich_escape(format_scalar(entry["value"], kind=entry["type"]))
        src = entry["source"]
        if src.startswith("file:"):
            src_disp = "file"
        else:
            src_disp = rich_escape(src)
        table.add_row(rich_escape(entry["key"]), val_disp, src_disp)
    console.print(table)
    auto_inst = "installed" if auto["installed"] else "not installed"
    console.print(
        f"autostart service: {rich_escape(auto['backend'])} ({auto_inst})"
        f" -> {rich_escape(auto['service_path'])}"
    )
    console.print(
        "[dim]tip: `sessiondex config --list` · `sessiondex config <key>` ·"
        " `sessiondex config <key> <value>` · `sessiondex config --unset <key>`[/dim]"
    )


@app.command()
def mcp() -> None:
    """Run the MCP server over stdio (for agent tool registration)."""
    from .mcp_server import run_stdio

    run_stdio()


@app.command()
def version() -> None:
    console.print(f"sessiondex {__version__}")


def _configure_windows_stdio() -> None:
    """Use UTF-8 for JSON, exports, and MCP when Windows agents use pipes."""
    if os.name != "nt":
        return
    for stream in (sys.stdin, sys.stdout, sys.stderr):
        try:
            if not stream.isatty():
                stream.reconfigure(encoding="utf-8")
        except (AttributeError, OSError, ValueError):
            pass


def main() -> None:  # console_scripts entry point
    _configure_windows_stdio()
    app()


if __name__ == "__main__":
    main()
