"""Incremental scan orchestration.

For every discovered session the scanner checks each source file against the
persisted watermark (size + mtime): unchanged sources are skipped, appended
files resume from the stored byte offset, and rewritten/compressed files are
fully reparsed. SQLite sources use rowid watermarks maintained by the
providers themselves.
"""
from __future__ import annotations

import sqlite3
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable

from . import AGENTS
from .config import Config
from .index import Index
from .model import MessageRecord
from .provider import Provider, build_providers


@dataclass
class ScanStats:
    agents: dict[str, dict] = field(default_factory=dict)
    started_at: float = 0.0
    duration_s: float = 0.0

    @property
    def total_messages(self) -> int:
        return sum(a.get("messages", 0) for a in self.agents.values())

    def to_dict(self) -> dict:
        return {
            "duration_s": round(self.duration_s, 2),
            "agents": self.agents,
            "messages_indexed": self.total_messages,
        }


ProgressFn = Callable[[str], None]


def _scan_provider(
    provider: Provider,
    idx: Index,
    full: bool,
    progress: ProgressFn,
    *,
    cache_miss_threshold: int | None = None,
) -> dict:
    stat = {"sessions": 0, "sources_scanned": 0, "sources_skipped": 0,
            "messages": 0, "errors": 0}
    # One source file can serve MANY sessions (the SQLite providers scan the
    # whole database in a single pass), so the record's own session id — not the
    # session whose turn triggered the scan — decides which row it lands on.
    bound_rows: set[int] = set()
    try:
        sessions = provider.discover()
    except Exception as exc:  # noqa: BLE001 - keep scanning other providers
        progress(f"[{provider.name}] discover failed: {exc}")
        stat["errors"] += 1
        return stat
    handled_sources: set[str] = set()
    last_refreshed = -1
    for meta in sessions:
        session_key = f"{provider.name}:{meta.session_id}"
        srow = idx.upsert_session(meta)
        stat["sessions"] += 1
        touched = False
        for src in meta.sources or ([meta.file_path] if meta.file_path else []):
            # ONE source can serve every session of an agent (the SQLite
            # providers read a whole database in a single pass). Handling it once
            # per run is what makes that pass O(db) instead of O(sessions × db) —
            # a --full scan used to delete + rescan the entire database for EACH
            # session, so a 1500-session ZCode DB never finished.
            if src in handled_sources:
                stat["sources_skipped"] += 1
                continue
            try:
                size, mtime_ns = provider.source_fingerprint(src)
            except OSError:
                stat["errors"] += 1
                continue
            prev = None if full else idx.get_source(src)
            if (
                prev is not None
                and int(prev["size"]) == size
                and int(prev["mtime_ns"]) == mtime_ns
            ):
                stat["sources_skipped"] += 1
                handled_sources.add(src)
                continue
            resume = (
                prev is not None
                and provider.supports_append
                and (provider.kind != "jsonl" or size > int(prev["size"]))
            )
            if not resume:
                idx.delete_messages_for_src(src)
            state = prev["state"] if (resume and prev) else None
            try:
                new_state = provider.scan_source(
                    src,
                    meta,
                    state,
                    lambda rec, _srow=srow: _emit(idx, rec, _srow, stat, bound_rows),
                )
                idx.set_source(src, provider.name, session_key, size, mtime_ns, new_state)
                idx.conn.commit()
                stat["sources_scanned"] += 1
                touched = True
                handled_sources.add(src)
            except Exception as exc:  # noqa: BLE001
                idx.conn.rollback()
                progress(f"[{provider.name}] scan {src} failed: {exc}")
                stat["errors"] += 1
        if touched:
            # sessions meta may have been enriched during parsing (e.g. dsh cwd)
            idx.upsert_session(meta)
        else:
            row = idx.get_session_row(srow)
            if row and row["msg_count"] == 0 and row["last_ts"] == 0 and row["first_ts"] == 0:
                idx.upsert_session(meta)  # repair rows left empty by past errors
        idx.refresh_session_stats(srow, cache_miss_threshold=cache_miss_threshold)
        idx.fill_session_title(srow)
        last_refreshed = srow
    # stats for every row that actually received messages (a single-pass source
    # can bind records to sessions that are not the one whose turn ran this scan)
    for row_id in bound_rows:
        if row_id == last_refreshed:
            continue
        idx.refresh_session_stats(row_id, cache_miss_threshold=cache_miss_threshold)
        idx.fill_session_title(row_id)
    return stat


def _emit(
    idx: Index, rec: MessageRecord, srow: int, stat: dict, bound_rows: set[int]
) -> None:
    target = idx.ensure_session_row(rec.agent, rec.session_id, fallback=srow)
    idx.upsert_message(rec, target, commit=False)
    bound_rows.add(target)
    stat["messages"] += 1
    if stat["messages"] % 500 == 0:
        idx.conn.commit()


def scan(
    idx: Index,
    cfg: Config | None = None,
    providers: dict[str, Provider] | None = None,
    full: bool = False,
    only: list[str] | None = None,
    prune: bool = False,
    progress: ProgressFn | None = None,
) -> ScanStats:
    """Run an incremental (or full) scan and return statistics."""
    progress = progress or (lambda _msg: None)
    if full:
        if only:
            for name in only:
                idx.delete_agent(name)
        else:
            idx.rebuild()
    if providers is None:
        providers = build_providers(cfg, only=only)
    stats = ScanStats(started_at=time.time())
    thr = cfg.cache_miss_threshold if cfg is not None else None
    for name, provider in providers.items():
        if only and name not in only:
            continue
        progress(f"[{name}] scanning")
        stats.agents[name] = _scan_provider(
            provider, idx, full, progress, cache_miss_threshold=thr
        )
        idx.conn.commit()
    if prune:
        pruned = prune_missing_sources(idx, cfg=cfg)
        if pruned:
            progress(f"[prune] removed {pruned} missing source(s)")
    if not idx.tools_indexed():
        progress("[index] building tool lookup index")
        idx.backfill_message_tools()
    stats.duration_s = time.time() - stats.started_at
    if not only or stats.agents:
        idx.mark_scan()
    return stats


def scan_config(cfg: Config, full: bool = False, only: list[str] | None = None,
                prune: bool = False,
                progress: ProgressFn | None = None) -> ScanStats:
    idx = Index(cfg.index_path)
    try:
        return scan(idx, cfg=cfg, full=full, only=only, prune=prune, progress=progress)
    finally:
        idx.close()


def resolve_or_refresh(
    idx: Index,
    agent: str | None,
    session_id: str,
    *,
    cfg: Config | None = None,
) -> tuple[dict[str, Any] | None, list[str]]:
    """Resolve a session id, running one incremental scan on a miss.

    A miss is usually a stale index rather than a wrong id: the caller holds
    the id of a live or just-finished session the periodic scan has not
    picked up yet (2026-12 audit: every ``session not found`` in the usage
    history resolved after a manual ``scan``). The refresh is scoped to the
    hinted agent when one is given, else covers every configured agent
    (~0.6 s / ~3 s on the audit machine). Returns ``(row, scanned_agents)``;
    ``row`` stays None when the id is unknown even after refreshing.
    Ambiguous ids still raise ``ValueError`` from ``resolve_session``.
    """
    row = idx.resolve_session(agent, session_id)
    if row is not None:
        return row, []
    sid = (session_id or "").strip()
    if not sid:
        return None, []
    ag = (agent or "").strip().lower()
    if ag not in ("", "auto", "*") and ag not in AGENTS:
        return None, []
    only = [ag] if ag not in ("", "auto", "*") else None
    prev_timeout: int | None = None
    try:
        trow = idx.conn.execute("PRAGMA busy_timeout").fetchone()
        if trow is not None:
            prev_timeout = int(trow[0])
        # Keep the opportunistic miss-rescan bounded if the background service
        # already holds the write lock (avoid stalling a miss for 15 s).
        idx.conn.execute("PRAGMA busy_timeout = 2000")
        stats = scan(idx, cfg=cfg, only=only)
    except sqlite3.OperationalError:
        # another writer (typically the background service's scan) holds the
        # lock; the plain not-found answer beats a crash here
        return None, []
    finally:
        if prev_timeout is not None:
            try:
                idx.conn.execute(f"PRAGMA busy_timeout = {prev_timeout}")
            except sqlite3.Error:
                pass
    return idx.resolve_session(agent, session_id), sorted(stats.agents)


def prune_missing_sources(idx: Index, cfg: Config | None = None) -> int:
    """Remove watermark rows, indexed messages, and orphaned sessions for
    source files that no longer exist on disk."""
    removed = 0
    rows = idx.conn.execute("SELECT path FROM sources").fetchall()
    for row in rows:
        src = str(row["path"])
        if not Path(src).exists():
            idx.delete_messages_for_src(src, commit=False)
            idx.conn.execute("DELETE FROM sources WHERE path=?", (src,))
            removed += 1
    if removed:
        # drop sessions whose primary file vanished and now have no messages left
        dead_sessions = idx.conn.execute(
            """
            SELECT s.id, s.file_path FROM sessions s
            WHERE NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_rowid = s.id)
            """
        ).fetchall()
        for s in dead_sessions:
            fp = str(s["file_path"] or "")
            if fp and not Path(fp).exists():
                idx.conn.execute("DELETE FROM sessions WHERE id=?", (s["id"],))
        # refresh counts for any surviving sessions that lost messages
        for s in idx.conn.execute(
            "SELECT id FROM sessions WHERE msg_count <>"
            " (SELECT COUNT(*) FROM messages WHERE session_rowid = sessions.id)"
        ).fetchall():
            idx.refresh_session_stats(int(s["id"]))
    idx.conn.commit()
    return removed
