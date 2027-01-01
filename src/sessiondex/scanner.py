"""Incremental scan orchestration.

For every discovered session the scanner checks each source file against the
persisted watermark (size + mtime): unchanged sources are skipped, appended
files resume from the stored byte offset, and rewritten/compressed files are
fully reparsed. SQLite sources use rowid watermarks maintained by the
providers themselves. Configured `.sdx` archive mounts are probed, tracked in
``archive_mounts``, scanned with deterministic collision precedence, and
protected from pruning while offline.
"""
from __future__ import annotations

import sqlite3
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any, Callable

from . import AGENTS
from .config import Config
from .index import Index
from .model import MessageRecord, SessionMeta
from .provider import Provider, build_providers

if TYPE_CHECKING:
    from .archive.mounts import ArchiveMount


@dataclass
class ScanStats:
    agents: dict[str, dict] = field(default_factory=dict)
    archive: dict[str, Any] = field(default_factory=dict)
    started_at: float = 0.0
    duration_s: float = 0.0

    @property
    def total_messages(self) -> int:
        total = sum(a.get("messages", 0) for a in self.agents.values())
        if self.archive:
            total += int(self.archive.get("messages", 0))
        return total

    def to_dict(self) -> dict:
        out: dict[str, Any] = {
            "duration_s": round(self.duration_s, 2),
            "agents": self.agents,
            "messages_indexed": self.total_messages,
        }
        if self.archive:
            out["archive"] = self.archive
        return out


ProgressFn = Callable[[str], None]


def _norm_path_key(p: Path | str) -> str:
    try:
        return str(Path(p).expanduser().resolve(strict=False))
    except OSError:
        return str(p)


def _sync_archive_mounts(
    idx: Index, cfg: Config | None
) -> tuple[list[ArchiveMount], list[ArchiveMount]]:
    """Probe configured archive mounts and sync online/offline status in ``archive_mounts``."""
    if cfg is None:
        return [], []
    probed = cfg.resolved_archive_mounts()
    online = [m for m in probed if m.online]
    offline = [m for m in probed if not m.online]
    online_ids = {m.mount_id for m in online}

    existing = idx.list_archive_mounts()
    existing_by_path: dict[str, list[dict[str, Any]]] = {}
    for row in existing:
        pk = _norm_path_key(row["root_path"]) if row.get("root_path") else ""
        if pk:
            existing_by_path.setdefault(pk, []).append(row)
        if row["mount_id"] not in online_ids:
            idx.set_mount_online(row["mount_id"], False, commit=False)

    for m in online:
        pk = _norm_path_key(m.root_path)
        for old_row in existing_by_path.get(pk, []):
            old_id = old_row["mount_id"]
            if old_id != m.mount_id and old_row["sessions"] == 0:
                has_src = idx.conn.execute(
                    "SELECT 1 FROM sources WHERE mount_id = ? LIMIT 1", (old_id,)
                ).fetchone()
                if has_src is None:
                    idx.conn.execute(
                        "DELETE FROM archive_mounts WHERE mount_id = ?", (old_id,)
                    )
        idx.upsert_archive_mount(m, commit=False)

    for m in offline:
        pk = _norm_path_key(m.root_path)
        if pk not in existing_by_path:
            idx.upsert_archive_mount(m, commit=False)

    idx.conn.commit()
    return online, offline


def _scan_provider(
    provider: Provider,
    idx: Index,
    full: bool,
    progress: ProgressFn,
    *,
    cache_miss_threshold: int | None = None,
    prune: bool = False,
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

    # Snapshot sessions already stored as 'archive' so live scanning never
    # mixes live messages into an archived row unless live strictly wins.
    archived_snapshot: dict[str, dict[str, Any]] = {}
    for r in idx.conn.execute(
        "SELECT id, session_id, msg_count, last_ts FROM sessions"
        " WHERE agent=? AND storage='archive'",
        (provider.name,),
    ).fetchall():
        archived_snapshot[str(r["session_id"])] = {
            "id": int(r["id"]),
            "msg_count": int(r["msg_count"] or 0),
            "last_ts": int(r["last_ts"] or 0),
        }
    meta_by_sid: dict[str, SessionMeta] = {m.session_id: m for m in sessions}

    handled_sources: set[str] = set()
    last_refreshed = -1
    for meta in sessions:
        session_key = f"{provider.name}:{meta.session_id}"
        is_archived_now = meta.session_id in archived_snapshot
        if is_archived_now:
            srow = archived_snapshot[meta.session_id]["id"]
        else:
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
                and not is_archived_now
                and not (provider.kind == "sqlite" and archived_snapshot)
            )
            if not resume:
                idx.delete_messages_for_src(src)
            state = prev["state"] if (resume and prev) else None
            buffered_for_archived: dict[str, list[MessageRecord]] = {}

            def _emit_live(rec: MessageRecord, _srow: int = srow) -> None:
                if rec.session_id in archived_snapshot:
                    buffered_for_archived.setdefault(rec.session_id, []).append(rec)
                    return
                _emit(idx, rec, _srow, stat, bound_rows)

            try:
                new_state = provider.scan_source(
                    src,
                    meta,
                    state,
                    _emit_live,
                )
                # Resolve any buffered live records that collided with archived sessions
                for sid, recs in buffered_for_archived.items():
                    arch = archived_snapshot.get(sid)
                    if arch is None:
                        continue
                    live_count = len(recs)
                    live_last_ts = max((int(r.ts_ms or 0) for r in recs), default=0)
                    if live_last_ts > arch["last_ts"] or live_count > arch["msg_count"]:
                        # Live strictly wins over archive
                        idx.delete_messages_for_session(arch["id"], commit=False)
                        live_meta = meta_by_sid.get(sid)
                        if live_meta is not None:
                            idx.upsert_session(live_meta, replace_storage=True)
                        else:
                            idx.conn.execute(
                                "UPDATE sessions SET storage='live', archive_mount='',"
                                " archive_relpath='', archived_at=0, source_host='',"
                                " root_session_id='', content_sha256='' WHERE id=?",
                                (arch["id"],),
                            )
                        for rec in recs:
                            idx.upsert_message(rec, arch["id"], commit=False)
                            stat["messages"] += 1
                            if stat["messages"] % 500 == 0:
                                idx.conn.commit()
                        bound_rows.add(arch["id"])
                        del archived_snapshot[sid]
                        if sid == meta.session_id:
                            is_archived_now = False
                idx.set_source(
                    src,
                    provider.name,
                    session_key,
                    size,
                    mtime_ns,
                    new_state,
                    storage="live",
                    mount_id="",
                )
                idx.conn.commit()
                stat["sources_scanned"] += 1
                touched = True
                handled_sources.add(src)
            except Exception as exc:  # noqa: BLE001
                idx.conn.rollback()
                progress(f"[{provider.name}] scan {src} failed: {exc}")
                stat["errors"] += 1
        if not is_archived_now:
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

    # For multi-session SQLite providers (zcode / opencode), a deleted or
    # soft-deleted session leaves the shared .sqlite file present on disk, so
    # file-existence pruning alone cannot drop it. When prune=True and the scan
    # completed cleanly, drop live sessions no longer returned by discover().
    if prune and provider.kind == "sqlite" and stat["errors"] == 0:
        stale_live = [
            str(r["session_id"])
            for r in idx.conn.execute(
                "SELECT session_id FROM sessions WHERE agent=? AND storage='live'",
                (provider.name,),
            ).fetchall()
            if str(r["session_id"]) not in meta_by_sid
        ]
        if stale_live:
            idx.delete_sessions(provider.name, stale_live, storage="live")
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


def _archive_candidate_rank(cand: dict[str, Any]) -> tuple:
    """Deterministic Archive-vs-Archive precedence:
    ``(msg_count DESC, last_ts DESC, archived_at DESC, bundle_bytes DESC)``,
    with primary/non-removable mount tie-breaker.
    """
    m = cand["mount"]
    return (
        int(cand["msg_count"]),
        int(cand["last_ts"]),
        int(cand["archived_at"]),
        int(cand["size"]),
        1 if m.primary else 0,
        0 if m.removable else 1,
        str(cand["mount_id"]),
        str(cand["relpath"]),
    )


def _scan_archives(
    idx: Index,
    online_mounts: list[ArchiveMount],
    offline_mounts: list[ArchiveMount],
    cfg: Config | None,
    full: bool,
    only: list[str] | None,
    progress: ProgressFn,
    *,
    cache_miss_threshold: int | None = None,
) -> dict[str, Any]:
    """Scan all online `.sdx` archive mounts with deterministic collision precedence."""
    from .archive.format import read_manifest
    from .archive.provider import ArchiveProvider, parse_sdx_uri

    stat: dict[str, Any] = {
        "mounts_online": len(online_mounts),
        "mounts_offline": len(offline_mounts),
        "sessions": 0,
        "sources_scanned": 0,
        "sources_skipped": 0,
        "messages": 0,
        "errors": 0,
    }
    if not online_mounts:
        return stat

    provider = ArchiveProvider(online_mounts, only_agents=only)
    mounts_by_id = {m.mount_id: m for m in online_mounts}
    try:
        discovered = provider.discover()
    except Exception as exc:  # noqa: BLE001
        progress(f"[archive] discover failed: {exc}")
        stat["errors"] += 1
        return stat

    # Read per-bundle stat + O(1) manifest once per unique bundle URI
    bundle_cache: dict[str, dict[str, Any] | None] = {}
    winners: dict[tuple[str, str], dict[str, Any]] = {}
    all_uris: set[str] = set()

    for meta in discovered:
        uri = meta.file_path
        all_uris.add(uri)
        if uri not in bundle_cache:
            try:
                mount_id, relpath = parse_sdx_uri(uri)
                mount = mounts_by_id[mount_id]
                bundle_path = mount.root_path / relpath
                st = bundle_path.stat()
                manifest = read_manifest(bundle_path)
                msg_counts = {
                    str(s["session_id"]): int(s.get("msg_count") or 0)
                    for s in (manifest.get("sessions") or [])
                    if isinstance(s, dict) and s.get("session_id")
                }
                bundle_cache[uri] = {
                    "mount": mount,
                    "mount_id": mount_id,
                    "relpath": relpath,
                    "size": st.st_size,
                    "mtime_ns": st.st_mtime_ns,
                    "msg_counts": msg_counts,
                }
            except Exception as exc:  # noqa: BLE001
                progress(f"[archive] inspect {uri} failed: {exc}")
                stat["errors"] += 1
                bundle_cache[uri] = None
        binfo = bundle_cache[uri]
        if binfo is None:
            continue

        cand = {
            "meta": meta,
            "uri": uri,
            "mount": binfo["mount"],
            "mount_id": binfo["mount_id"],
            "relpath": binfo["relpath"],
            "size": int(binfo["size"]),
            "mtime_ns": int(binfo["mtime_ns"]),
            "msg_count": int(binfo["msg_counts"].get(meta.session_id, 0)),
            "last_ts": int(meta.last_ts or 0),
            "archived_at": int(meta.archived_at or 0),
        }
        key = (meta.agent, meta.session_id)
        prev_win = winners.get(key)
        if prev_win is None or _archive_candidate_rank(cand) > _archive_candidate_rank(prev_win):
            winners[key] = cand

    # Resolve each winning archive session against the existing DB row
    bundles_to_scan: dict[str, dict[tuple[str, str], dict[str, Any]]] = {}
    unchanged_sessions = 0

    for key, cand in winners.items():
        agent, sid = key
        uri = cand["uri"]
        existing = idx.get_session(agent, sid)

        if existing is None:
            bundles_to_scan.setdefault(uri, {})[key] = cand
            continue

        existing_storage = str(existing.get("storage") or "live")
        if existing_storage == "live":
            # Live vs Archive precedence: live wins only when strictly newer or larger
            live_wins = (
                int(existing.get("last_ts") or 0) > cand["last_ts"]
                or int(existing.get("msg_count") or 0) > cand["msg_count"]
            )
            if live_wins:
                continue
            bundles_to_scan.setdefault(uri, {})[key] = cand
        else:
            same_bundle = (
                str(existing.get("archive_mount") or "") == cand["mount_id"]
                and str(existing.get("archive_relpath") or "") == cand["relpath"]
            )
            if same_bundle:
                prev_src = None if full else idx.get_source(uri)
                if (
                    prev_src is not None
                    and int(prev_src["size"]) == cand["size"]
                    and int(prev_src["mtime_ns"]) == cand["mtime_ns"]
                ):
                    unchanged_sessions += 1
                    continue
                bundles_to_scan.setdefault(uri, {})[key] = cand
            else:
                prev_uri = str(existing.get("file_path") or "")
                prev_src_row = idx.get_source(prev_uri) if prev_uri else None
                prev_size = int(prev_src_row["size"]) if prev_src_row else 0
                prev_online = 1 if str(existing.get("archive_mount") or "") in mounts_by_id else 0
                existing_rank = (
                    int(existing.get("msg_count") or 0),
                    int(existing.get("last_ts") or 0),
                    int(existing.get("archived_at") or 0),
                    prev_size,
                    prev_online,
                )
                cand_rank = (
                    cand["msg_count"],
                    cand["last_ts"],
                    cand["archived_at"],
                    cand["size"],
                    1,
                )
                if cand_rank > existing_rank:
                    bundles_to_scan.setdefault(uri, {})[key] = cand
                else:
                    unchanged_sessions += 1

    text_cap = (
        cfg.archive_store_excerpt_cap
        if cfg is not None and cfg.archive_store_excerpt_cap > 0
        else None
    )
    tool_output_cap = (
        cfg.archive_index_tool_output_cap
        if cfg is not None and cfg.archive_index_tool_output_cap > 0
        else None
    )

    for uri, sess_map in bundles_to_scan.items():
        first_cand = next(iter(sess_map.values()))
        first_meta: SessionMeta = first_cand["meta"]
        srow_by_key: dict[tuple[str, str], int] = {}
        try:
            for key, cand in sess_map.items():
                srow = idx.upsert_session(cand["meta"], replace_storage=True)
                srow_by_key[key] = srow
                idx.delete_messages_for_session(srow, commit=False)

            def _emit_archive(rec: MessageRecord) -> None:
                k = (rec.agent, rec.session_id)
                target = srow_by_key.get(k)
                if target is None:
                    return
                idx.upsert_message(
                    rec,
                    target,
                    commit=False,
                    text_cap=text_cap,
                    tool_output_cap=tool_output_cap,
                )
                stat["messages"] += 1
                if stat["messages"] % 500 == 0:
                    idx.conn.commit()

            new_state = provider.scan_source(uri, first_meta, None, _emit_archive)
            session_key = (
                f"{first_meta.agent}:{first_meta.root_session_id or first_meta.session_id}"
            )
            idx.set_source(
                uri,
                first_meta.agent,
                session_key,
                first_cand["size"],
                first_cand["mtime_ns"],
                new_state,
                storage="archive",
                mount_id=first_cand["mount_id"],
            )
            for srow in srow_by_key.values():
                idx.refresh_session_stats(srow, cache_miss_threshold=cache_miss_threshold)
                idx.fill_session_title(srow)
            idx.conn.commit()
            stat["sources_scanned"] += 1
            stat["sessions"] += len(srow_by_key)
        except Exception as exc:  # noqa: BLE001
            idx.conn.rollback()
            progress(f"[archive] scan {uri} failed: {exc}")
            stat["errors"] += 1

    stat["sessions"] += unchanged_sessions
    stat["sources_skipped"] += max(0, len(all_uris) - stat["sources_scanned"])
    return stat


def scan(
    idx: Index,
    cfg: Config | None = None,
    providers: dict[str, Provider] | None = None,
    full: bool = False,
    only: list[str] | None = None,
    prune: bool = False,
    archive_only: bool = False,
    progress: ProgressFn | None = None,
) -> ScanStats:
    """Run an incremental (or full) scan across live providers and `.sdx` archives."""
    progress = progress or (lambda _msg: None)

    online_mounts: list[ArchiveMount] = []
    offline_mounts: list[ArchiveMount] = []

    if full:
        if only:
            online_mounts, offline_mounts = _sync_archive_mounts(idx, cfg)
            for name in only:
                idx.delete_agent_online(name)
        else:
            idx.rebuild()
            online_mounts, offline_mounts = _sync_archive_mounts(idx, cfg)
    else:
        online_mounts, offline_mounts = _sync_archive_mounts(idx, cfg)

    stats = ScanStats(started_at=time.time())
    thr = cfg.cache_miss_threshold if cfg is not None else None

    if not archive_only:
        if providers is None:
            providers = build_providers(cfg, only=only)
        for name, provider in providers.items():
            if only and name not in only:
                continue
            progress(f"[{name}] scanning")
            stats.agents[name] = _scan_provider(
                provider,
                idx,
                full,
                progress,
                cache_miss_threshold=thr,
                prune=prune,
            )
            idx.conn.commit()

    if online_mounts or offline_mounts:
        if online_mounts:
            progress(f"[archive] scanning {len(online_mounts)} online mount(s)")
        stats.archive = _scan_archives(
            idx,
            online_mounts,
            offline_mounts,
            cfg,
            full,
            only,
            progress,
            cache_miss_threshold=thr,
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
    if not only or stats.agents or stats.archive:
        idx.mark_scan()
    return stats


def scan_config(
    cfg: Config,
    full: bool = False,
    only: list[str] | None = None,
    prune: bool = False,
    archive_only: bool = False,
    progress: ProgressFn | None = None,
) -> ScanStats:
    idx = Index(cfg.index_path)
    try:
        return scan(
            idx,
            cfg=cfg,
            full=full,
            only=only,
            prune=prune,
            archive_only=archive_only,
            progress=progress,
        )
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


def _online_mounts_for_prune(
    idx: Index, cfg: Config | None
) -> dict[str, Path]:
    """Return ``{mount_id: root_path}`` ONLY for archive mounts verified online
    via their ``.sessiondex-archive.json`` sentinel."""
    from .archive.mounts import SENTINEL_FILENAME, probe_mount

    verified: dict[str, Path] = {}
    if cfg is not None:
        online, _offline = _sync_archive_mounts(idx, cfg)
        for m in online:
            try:
                if (m.root_path / SENTINEL_FILENAME).is_file():
                    verified[m.mount_id] = m.root_path
            except OSError:
                continue
        return verified

    for row in idx.list_archive_mounts():
        root_str = str(row.get("root_path") or "")
        mid = str(row.get("mount_id") or "")
        if not root_str or not mid:
            continue
        m = probe_mount(Path(root_str), fallback_id=mid)
        if m.online and m.mount_id == mid:
            verified[mid] = m.root_path
            idx.set_mount_online(mid, True, commit=False)
        else:
            idx.set_mount_online(mid, False, commit=False)
    return verified


def prune_missing_sources(idx: Index, cfg: Config | None = None) -> int:
    """Remove watermark rows, indexed messages, and orphaned sessions for
    source files that no longer exist on disk.

    Archive sources (``storage == 'archive'`` / ``sdx://``) are ONLY pruned
    when their mount is currently verified **online** (sentinel present) AND
    the specific ``.sdx`` bundle is missing on that online mount. Offline
    mounts are never pruned.
    """
    from .archive.mounts import SENTINEL_FILENAME
    from .archive.provider import SDX_URI_PREFIX, parse_sdx_uri

    online_mounts = _online_mounts_for_prune(idx, cfg)
    removed = 0
    rows = idx.conn.execute("SELECT path, storage, mount_id FROM sources").fetchall()
    for row in rows:
        src = str(row["path"])
        storage = str(row["storage"] or "live")
        if storage == "archive" or src.startswith(SDX_URI_PREFIX):
            try:
                mount_id, relpath = parse_sdx_uri(src)
            except ValueError:
                continue
            mount_root = online_mounts.get(mount_id)
            if mount_root is None:
                # Mount is offline or unmounted — NEVER prune!
                continue
            try:
                if not (mount_root / SENTINEL_FILENAME).is_file():
                    continue
                exists = (mount_root / relpath).is_file()
            except OSError:
                continue
            if not exists:
                idx.delete_messages_for_src(src, commit=False)
                idx.conn.execute("DELETE FROM sources WHERE path=?", (src,))
                removed += 1
        else:
            if not Path(src).exists():
                idx.delete_messages_for_src(src, commit=False)
                idx.conn.execute("DELETE FROM sources WHERE path=?", (src,))
                removed += 1

    if removed:
        # drop sessions whose primary file vanished and now have no messages left
        dead_sessions = idx.conn.execute(
            """
            SELECT s.id, s.file_path, s.storage, s.archive_mount, s.archive_relpath
            FROM sessions s
            WHERE NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_rowid = s.id)
            """
        ).fetchall()
        for s in dead_sessions:
            fp = str(s["file_path"] or "")
            storage = str(s["storage"] or "live")
            if storage == "archive" or fp.startswith(SDX_URI_PREFIX):
                mount_id = str(s["archive_mount"] or "")
                relpath = str(s["archive_relpath"] or "")
                if (not mount_id or not relpath) and fp.startswith(SDX_URI_PREFIX):
                    try:
                        mount_id, relpath = parse_sdx_uri(fp)
                    except ValueError:
                        continue
                mount_root = online_mounts.get(mount_id)
                if mount_root is None:
                    # Offline mount — keep session row intact
                    continue
                try:
                    if not (mount_root / SENTINEL_FILENAME).is_file():
                        continue
                    still_there = bool(relpath) and (mount_root / relpath).is_file()
                except OSError:
                    continue
                if not still_there:
                    idx.conn.execute("DELETE FROM sessions WHERE id=?", (s["id"],))
            elif fp and not Path(fp).exists():
                idx.conn.execute("DELETE FROM sessions WHERE id=?", (s["id"],))
        # refresh counts for any surviving sessions that lost messages
        for s in idx.conn.execute(
            "SELECT id FROM sessions WHERE msg_count <>"
            " (SELECT COUNT(*) FROM messages WHERE session_rowid = sessions.id)"
        ).fetchall():
            idx.refresh_session_stats(int(s["id"]))
    idx.conn.commit()
    return removed
