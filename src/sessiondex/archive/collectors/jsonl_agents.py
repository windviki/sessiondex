"""Lossless archivers for JSONL / file-tree agents: Claude Code, Qoder, Kimi Code, and dsh."""
from __future__ import annotations

import hashlib
import json
import os
import re
import socket
import sqlite3
import uuid
from pathlib import Path
from typing import Any

import orjson
import zstandard

from ...config import Config
from ...model import MessageRecord, SessionMeta, ToolCall, UsageStats, make_usage
from ...provider.base import parse_iso_ms, parse_usage_dict, summarize_input
from ...provider.claude_style import (
    _dedup_claude_usage,
    _subagent_session_id,
    parse_claude_line,
)
from ...provider.kimi import _iter_wire_lines, _parse_events as _parse_kimi_events
from ..errors import ArchiveActiveSessionError, ArchiveError
from ..format import CanonicalSessionInput, RawEntry
from .base import (
    AgentArchiver,
    ArchiveOptions,
    ArchivePlanItem,
    CacheAdvisory,
    atomic_write_bytes,
    bytes_sha256,
    collect_dir_entries,
    collect_file_entry,
    copy_restored_file,
    dir_size_bytes,
    find_extracted_file,
    is_flock_held,
    is_recent_mtime,
    iter_extracted_files,
    load_extracted_raw_manifest,
    max_mtime_ns,
    open_sqlite_readonly,
    path_fingerprint,
    pid_is_alive,
    register_archiver,
    release_flock,
    safe_rmtree,
    safe_unlink,
    sqlite_dump_table_jsonl,
    sqlite_insert_jsonl_rows,
    sqlite_table_exists,
    try_acquire_flock,
)

_SHA256_HEX_RE = re.compile(r"\b[0-9a-f]{64}\b")
_KIMI_FILE_ID_RE = re.compile(r"\bf_[0-9a-fA-F-]{8,64}\b")
_DSH_VER_RE = re.compile(r"^session(?:\.v(\d+))?\.jsonl(\.zstd)?$")

# Protected project-level names that MUST NEVER be treated as session IDs or deleted
_CLAUDE_PROTECTED_NAMES = frozenset({"memory", ".session-aliases", "sessions-index.json", ".", ".."})


# ---------------------------------------------------------------------------
# Shared Helpers for Claude-Style Transcripts (Claude Code & Qoder)
# ---------------------------------------------------------------------------


def _scan_claude_style_transcripts(
    agent: str,
    root: Path,
    session_id: str,
    transcript_files: list[Path],
    *,
    orphan_subagent: bool,
) -> tuple[SessionMeta, list[MessageRecord], list[dict[str, Any]], list[dict[str, Any]], str]:
    """Parse all transcripts (main + subagents) for a Claude/Qoder session untruncated."""
    projects = root / "projects"
    title = ""
    has_custom_title = False
    cwd = ""
    first_ts = 0
    last_ts = 0
    forked_from = ""

    all_messages: list[MessageRecord] = []
    all_raw_refs: list[dict[str, Any]] = []
    all_extra: list[dict[str, Any]] = []

    # Sort main transcripts before subagents for deterministic chronological output
    def _sort_key(p: Path) -> tuple[int, str]:
        try:
            rel = p.relative_to(projects).parts
        except ValueError:
            rel = p.parts
        return (1 if "subagents" in rel else 0, str(p))

    ordered = sorted(transcript_files, key=_sort_key)
    primary_file = str(ordered[0]) if ordered else ""

    for src in ordered:
        try:
            rel_to_root = src.relative_to(root).as_posix()
        except ValueError:
            rel_to_root = src.name
        try:
            rel_parts = src.relative_to(projects).parts
        except ValueError:
            rel_parts = src.parts
        is_sub = "subagents" in rel_parts
        local_meta = SessionMeta(
            agent=agent,
            session_id=session_id,
            cwd=cwd,
            file_path=str(src),
            subagent=is_sub,
        )
        calls: dict[str, ToolCall] = {}
        usage_owners: dict[str, MessageRecord] = {}
        pending: list[tuple[MessageRecord, dict[str, Any], int]] = []
        try:
            fh = open(src, "rb")
        except OSError:
            continue
        with fh:
            for line_no, raw in enumerate(fh, start=1):
                clean = raw.removeprefix(b"\xef\xbb\xbf") if line_no == 1 else raw
                raw_obj: dict[str, Any] = {}
                try:
                    parsed = orjson.loads(clean)
                    if isinstance(parsed, dict):
                        raw_obj = parsed
                except orjson.JSONDecodeError:
                    continue
                rtype = raw_obj.get("type")
                if not is_sub:
                    if rtype == "custom-title":
                        ct = raw_obj.get("customTitle") or raw_obj.get("title")
                        if isinstance(ct, str) and ct.strip():
                            title = ct.strip()
                            has_custom_title = True
                    elif rtype == "ai-title" and not has_custom_title:
                        at = raw_obj.get("aiTitle") or raw_obj.get("title")
                        if isinstance(at, str) and at.strip():
                            title = at.strip()
                    fork = raw_obj.get("forkedFrom")
                    if isinstance(fork, dict) and fork.get("sessionId") and not forked_from:
                        forked_from = str(fork["sessionId"])
                    if rtype == "workspace-directories" and not cwd:
                        dirs = raw_obj.get("directories")
                        if isinstance(dirs, list) and dirs and isinstance(dirs[0], str):
                            cwd = dirs[0]

                rec, uses, results, dedup_key = parse_claude_line(
                    clean,
                    agent=agent,
                    path=str(src),
                    line_no=line_no,
                    session=local_meta,
                    for_index=False,
                )
                for use_id, call in uses:
                    if use_id:
                        calls[use_id] = call
                for res_id, text, is_err in results:
                    call = calls.get(res_id)
                    if call is not None:
                        if text:
                            call.output = text
                            call.result_preview = text[:500]
                        if is_err:
                            call.is_error = True
                if rec is None:
                    continue
                _dedup_claude_usage(rec, dedup_key, usage_owners)
                if rec.cwd and not cwd:
                    cwd = rec.cwd
                if rec.ts_ms:
                    if not first_ts or rec.ts_ms < first_ts:
                        first_ts = rec.ts_ms
                    if rec.ts_ms > last_ts:
                        last_ts = rec.ts_ms
                pending.append((rec, raw_obj, line_no))

        for rec, raw_obj, line_no in pending:
            if not rec.cwd and cwd:
                rec.cwd = cwd
            all_messages.append(rec)
            all_raw_refs.append(
                {
                    "member": "raw/transcripts.tar.zst",
                    "entry": rel_to_root,
                    "line": line_no,
                }
            )
            extra: dict[str, Any] = {}
            for key in ("uuid", "parentUuid", "logicalParentUuid", "gitBranch", "isSidechain", "agentId"):
                if raw_obj.get(key) is not None:
                    extra[key] = raw_obj[key]
            if raw_obj.get("toolUseResult") is not None:
                extra["has_tool_use_result"] = True
            msg_obj = raw_obj.get("message")
            if isinstance(msg_obj, dict) and msg_obj.get("stop_reason"):
                extra["finish_reason"] = msg_obj["stop_reason"]
            all_extra.append(extra)

    if not first_ts and ordered:
        try:
            mt = int(min(p.stat().st_mtime for p in ordered) * 1000)
            first_ts = mt
        except OSError:
            pass
    if not last_ts and ordered:
        try:
            mt = int(max(p.stat().st_mtime for p in ordered) * 1000)
            last_ts = mt
        except OSError:
            pass

    meta = SessionMeta(
        agent=agent,
        session_id=session_id,
        title=title,
        cwd=cwd,
        file_path=primary_file,
        first_ts=first_ts,
        last_ts=last_ts,
        subagent=orphan_subagent,
        parent_session_id=forked_from,
        sources=[str(p) for p in ordered],
    )
    return meta, all_messages, all_raw_refs, all_extra, forked_from


def _quick_claude_meta(transcript_files: list[Path]) -> tuple[str, str, int, int]:
    """Extract (title, cwd, first_ts, last_ts) from a session's transcript files."""
    title = ""
    has_custom = False
    cwd = ""
    first_ts = 0
    last_ts = 0
    for src in transcript_files:
        try:
            with open(src, "rb") as fh:
                for idx, raw in enumerate(fh, start=1):
                    clean = raw.removeprefix(b"\xef\xbb\xbf") if idx == 1 else raw
                    try:
                        rec = orjson.loads(clean)
                    except orjson.JSONDecodeError:
                        continue
                    if not isinstance(rec, dict):
                        continue
                    rtype = rec.get("type")
                    if rtype == "custom-title":
                        ct = rec.get("customTitle") or rec.get("title")
                        if isinstance(ct, str) and ct.strip():
                            title = ct.strip()
                            has_custom = True
                    elif rtype == "ai-title" and not has_custom:
                        at = rec.get("aiTitle") or rec.get("title")
                        if isinstance(at, str) and at.strip():
                            title = at.strip()
                    elif rtype == "workspace-directories" and not cwd:
                        dirs = rec.get("directories")
                        if isinstance(dirs, list) and dirs and isinstance(dirs[0], str):
                            cwd = dirs[0]
                    if not cwd and isinstance(rec.get("cwd"), str) and rec["cwd"]:
                        cwd = rec["cwd"]
                    ts = parse_iso_ms(rec.get("timestamp"))
                    if ts:
                        if not first_ts or ts < first_ts:
                            first_ts = ts
                        if ts > last_ts:
                            last_ts = ts
        except OSError:
            continue
    if (not first_ts or not last_ts) and transcript_files:
        mtimes = []
        for p in transcript_files:
            try:
                mtimes.append(int(p.stat().st_mtime * 1000))
            except OSError:
                pass
        if mtimes:
            if not first_ts:
                first_ts = min(mtimes)
            if not last_ts:
                last_ts = max(mtimes)
    return title, cwd, first_ts, last_ts


# ---------------------------------------------------------------------------
# 1. Claude Code Archiver
# ---------------------------------------------------------------------------


@register_archiver
class ClaudeArchiver(AgentArchiver):
    agent = "claude"

    def _root(self, cfg: Config) -> Path | None:
        p = cfg.provider_path("claude")
        return p if p is not None and p.is_dir() else None

    def _live_session_pids(self, root: Path) -> dict[str, int]:
        """Return ``{session_id: pid}`` for live Claude processes in ``sessions/*.json``."""
        out: dict[str, int] = {}
        sess_dir = root / "sessions"
        if not sess_dir.is_dir():
            return out
        for f in sess_dir.glob("*.json"):
            try:
                obj = orjson.loads(f.read_bytes())
            except (OSError, orjson.JSONDecodeError):
                continue
            if not isinstance(obj, dict):
                continue
            pid = obj.get("pid")
            sid = obj.get("sessionId")
            if isinstance(pid, int) and isinstance(sid, str) and sid and pid_is_alive(pid):
                out[sid] = pid
        return out

    def discover_trees_for(
        self,
        cfg: Config,
        options: ArchiveOptions,
        session_ids: set[str] | None = None,
    ) -> list[ArchivePlanItem]:
        return self._discover_trees_impl(cfg, options, session_ids=session_ids)

    def discover_trees(self, cfg: Config, options: ArchiveOptions) -> list[ArchivePlanItem]:
        return self._discover_trees_impl(cfg, options, session_ids=None)

    def _discover_trees_impl(
        self,
        cfg: Config,
        options: ArchiveOptions,
        *,
        session_ids: set[str] | None,
    ) -> list[ArchivePlanItem]:
        root = self._root(cfg)
        if root is None:
            return []
        projects = root / "projects"
        if not projects.is_dir():
            return []

        # Map session_id -> discovered main/subagent files & project dirs across ALL projects/*/
        grouped: dict[str, dict[str, Any]] = {}

        def _slot(sid: str) -> dict[str, Any]:
            return grouped.setdefault(
                sid,
                {
                    "main_files": [],
                    "sub_files": [],
                    "project_dirs": set(),
                    "session_dirs": set(),
                },
            )

        for proj_dir in sorted(projects.iterdir()):
            if not proj_dir.is_dir() or proj_dir.is_symlink():
                continue
            for entry in sorted(proj_dir.iterdir()):
                if entry.name in _CLAUDE_PROTECTED_NAMES:
                    continue
                if entry.is_file() and entry.suffix == ".jsonl":
                    sid = entry.stem
                    if sid in _CLAUDE_PROTECTED_NAMES:
                        continue
                    if session_ids is not None and sid not in session_ids:
                        continue
                    slot = _slot(sid)
                    slot["main_files"].append(entry)
                    slot["project_dirs"].add(proj_dir)
                elif entry.is_dir() and not entry.is_symlink():
                    sid = entry.name
                    if sid in _CLAUDE_PROTECTED_NAMES:
                        continue
                    if session_ids is not None and sid not in session_ids:
                        continue
                    # Check if this directory has subagents/, tool-results/, or session-memory/
                    sub_dir = entry / "subagents"
                    has_session_content = (
                        sub_dir.is_dir()
                        or (entry / "tool-results").is_dir()
                        or (entry / "session-memory").is_dir()
                    )
                    if not has_session_content:
                        continue
                    slot = _slot(sid)
                    slot["session_dirs"].add(entry)
                    slot["project_dirs"].add(proj_dir)
                    if sub_dir.is_dir():
                        for sub_file in sorted(sub_dir.rglob("*.jsonl")):
                            if sub_file.is_file():
                                slot["sub_files"].append(sub_file)

        items: list[ArchivePlanItem] = []
        for sid in sorted(grouped):
            slot = grouped[sid]
            main_files: list[Path] = sorted(set(slot["main_files"]))
            sub_files: list[Path] = sorted(set(slot["sub_files"]))
            all_transcripts = main_files + sub_files
            if not all_transcripts:
                continue
            orphan_sub = len(main_files) == 0 and len(sub_files) > 0
            title, cwd, first_ts, last_ts = _quick_claude_meta(all_transcripts)

            # Collect size & fingerprints across all owned locations
            owned_paths: list[Path] = list(main_files)
            for proj_dir in sorted(slot["project_dirs"]):
                cast_file = proj_dir / f"{sid}.cast"
                if cast_file.is_file():
                    owned_paths.append(cast_file)
                sdir = proj_dir / sid
                if sdir.is_dir():
                    owned_paths.append(sdir)
            for sub_name in ("file-history", "tasks", "session-env", "image-cache"):
                p = root / sub_name / sid
                if p.exists():
                    owned_paths.append(p)
            for dbg in (root / "debug" / f"{sid}.txt", root / "startup-perf" / f"{sid}.txt"):
                if dbg.is_file() and not dbg.is_symlink():
                    owned_paths.append(dbg)

            est_bytes = sum(dir_size_bytes(p) for p in owned_paths)
            fps: dict[str, tuple[int, int]] = {}
            for tf in all_transcripts:
                fp = path_fingerprint(tf)
                if fp is not None:
                    fps[str(tf)] = fp

            items.append(
                ArchivePlanItem(
                    agent=self.agent,
                    root_session_id=sid,
                    session_ids=[sid],
                    title=title,
                    cwd=cwd,
                    first_ts=first_ts,
                    last_ts=last_ts,
                    estimated_bytes=est_bytes,
                    native_archived=False,
                    orphan_subagent=orphan_sub,
                    source_fingerprints=fps,
                    meta={
                        "root": str(root),
                        "main_files": [str(p) for p in main_files],
                        "sub_files": [str(p) for p in sub_files],
                        "project_dirs": [str(p) for p in sorted(slot["project_dirs"])],
                    },
                )
            )
        return items

    def check_active(self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions) -> str:
        root = self._root(cfg)
        if root is None:
            return ""
        live = self._live_session_pids(root)
        pid = live.get(item.root_session_id)
        if pid is not None:
            return f"claude session active in sessions/*.json (pid={pid})"
        transcripts = [Path(p) for p in item.meta.get("main_files", [])] + [
            Path(p) for p in item.meta.get("sub_files", [])
        ]
        mt = max_mtime_ns(transcripts)
        if is_recent_mtime(mt, options.active_grace_seconds):
            return f"claude transcript modified within {options.active_grace_seconds}s grace window"
        return ""

    def collect_tree(
        self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions
    ) -> tuple[list[CanonicalSessionInput], list[RawEntry], dict[str, Any]]:
        root = self._root(cfg)
        if root is None:
            raise ArchiveError("claude root directory not found")
        sid = item.root_session_id
        main_files = [Path(p) for p in item.meta.get("main_files", []) if Path(p).is_file()]
        sub_files = [Path(p) for p in item.meta.get("sub_files", []) if Path(p).is_file()]
        all_transcripts = main_files + sub_files

        meta, messages, raw_refs, extra_per_msg, forked_from = _scan_claude_style_transcripts(
            self.agent,
            root,
            sid,
            all_transcripts,
            orphan_subagent=item.orphan_subagent,
        )
        canonical_sessions = [
            CanonicalSessionInput(
                meta=meta,
                messages=messages,
                raw_refs=raw_refs,
                extra_per_msg=extra_per_msg,
                forked_from_session_id=forked_from,
            )
        ]

        raw_entries: list[RawEntry] = []
        seen_rel: set[str] = set()

        def _add(entry: RawEntry | None) -> None:
            if entry is None or entry.relpath in seen_rel:
                return
            seen_rel.add(entry.relpath)
            raw_entries.append(entry)

        # 1. Transcripts & per-project session dirs across ALL projects/*/
        proj_slugs: list[str] = []
        projects_dir = root / "projects"
        if projects_dir.is_dir():
            for proj_dir in sorted(projects_dir.iterdir()):
                if not proj_dir.is_dir() or proj_dir.is_symlink():
                    continue
                slug = proj_dir.name
                touched = False
                main_jl = proj_dir / f"{sid}.jsonl"
                if main_jl.is_file():
                    _add(collect_file_entry(main_jl, f"projects/{slug}/{sid}.jsonl", category="transcript"))
                    touched = True
                cast_f = proj_dir / f"{sid}.cast"
                if cast_f.is_file():
                    _add(collect_file_entry(cast_f, f"projects/{slug}/{sid}.cast", category="sidecar"))
                    touched = True
                sdir = proj_dir / sid
                if sdir.is_dir() and not sdir.is_symlink():
                    touched = True
                    sub_dir = sdir / "subagents"
                    if sub_dir.is_dir():
                        for e in collect_dir_entries(
                            sub_dir, f"projects/{slug}/{sid}/subagents", category="transcript"
                        ):
                            _add(e)
                    for other_sub in sorted(sdir.iterdir()):
                        if other_sub.name == "subagents":
                            continue
                        if other_sub.is_dir() and not other_sub.is_symlink():
                            for e in collect_dir_entries(
                                other_sub, f"projects/{slug}/{sid}/{other_sub.name}", category="sidecar"
                            ):
                                _add(e)
                        else:
                            _add(
                                collect_file_entry(
                                    other_sub, f"projects/{slug}/{sid}/{other_sub.name}", category="sidecar"
                                )
                            )
                if touched:
                    proj_slugs.append(slug)

        # 2. Global per-session sidecar dirs & debug files
        for folder, cat in (
            ("file-history", "sidecar"),
            ("tasks", "sidecar"),
            ("session-env", "sidecar"),
            ("image-cache", "media"),
        ):
            target_dir = root / folder / sid
            if target_dir.is_dir() and not target_dir.is_symlink():
                for e in collect_dir_entries(target_dir, f"{folder}/{sid}", category=cat):
                    _add(e)

        for dbg_rel in (f"debug/{sid}.txt", f"startup-perf/{sid}.txt"):
            dbg_path = root / dbg_rel
            if dbg_path.exists() or dbg_path.is_symlink():
                _add(collect_file_entry(dbg_path, dbg_rel, category="sidecar"))

        # 3. Filtered history.jsonl slice + referenced paste-cache/<hash>.txt
        paste_hashes: set[str] = set()
        hist_file = root / "history.jsonl"
        if hist_file.is_file():
            slice_lines: list[bytes] = []
            try:
                with open(hist_file, "rb") as fh:
                    for raw in fh:
                        try:
                            rec = orjson.loads(raw)
                        except orjson.JSONDecodeError:
                            continue
                        if isinstance(rec, dict) and rec.get("sessionId") == sid:
                            slice_lines.append(raw if raw.endswith(b"\n") else raw + b"\n")
                            pasted = rec.get("pastedContents")
                            if isinstance(pasted, dict):
                                for pval in pasted.values():
                                    if isinstance(pval, dict) and isinstance(pval.get("contentHash"), str):
                                        paste_hashes.add(pval["contentHash"])
            except OSError:
                pass
            if slice_lines:
                _add(
                    RawEntry(
                        relpath="slices/history.jsonl",
                        data=b"".join(slice_lines),
                        category="transcript",
                    )
                )

        paste_dir = root / "paste-cache"
        if paste_dir.is_dir() and paste_hashes:
            for chash in sorted(paste_hashes):
                # Guard against path traversal in contentHash
                safe_h = Path(chash).name
                for cand in (paste_dir / f"{safe_h}.txt", paste_dir / safe_h):
                    if cand.is_file() and not cand.is_symlink():
                        _add(collect_file_entry(cand, f"paste-cache/{cand.name}", category="sidecar"))
                        break

        meta_info = {
            "excluded_redundant": ["projects/*/memory/*", "projects/*/.session-aliases"],
            "native_archived": False,
            "orphan_subagent": item.orphan_subagent,
            "include_native_db": False,
            "restorable": True,
            "restore_spec": {
                "agent": self.agent,
                "root_session_id": sid,
                "project_slugs": proj_slugs,
                "source_root": str(root),
            },
        }
        return canonical_sessions, raw_entries, meta_info

    def purge_trees(
        self, items: list[ArchivePlanItem], cfg: Config, options: ArchiveOptions
    ) -> dict[str, Any]:
        root = self._root(cfg)
        if root is None:
            return {"purged_root_ids": [], "skipped": []}

        purged_ids: list[str] = []
        skipped: list[dict[str, Any]] = []
        removed_paths: list[str] = []
        projects_dir = root / "projects"

        for item in items:
            sid = item.root_session_id
            if not sid or sid in _CLAUDE_PROTECTED_NAMES or "/" in sid or "\\" in sid:
                skipped.append({"root_session_id": sid, "reason": "unsafe/protected session id"})
                continue
            reason = self.check_active(item, cfg, options)
            if reason:
                skipped.append({"root_session_id": sid, "reason": reason})
                continue

            if projects_dir.is_dir():
                for proj_dir in sorted(projects_dir.iterdir()):
                    if not proj_dir.is_dir() or proj_dir.is_symlink():
                        continue
                    for fname in (f"{sid}.jsonl", f"{sid}.cast"):
                        f = proj_dir / fname
                        if safe_unlink(f):
                            removed_paths.append(str(f))
                    sdir = proj_dir / sid
                    if sdir.exists() and sdir.name not in _CLAUDE_PROTECTED_NAMES:
                        safe_rmtree(sdir)
                        removed_paths.append(str(sdir))
                    # Legacy sessions-index.json cleanup if present
                    legacy_idx = proj_dir / "sessions-index.json"
                    if legacy_idx.is_file():
                        self._prune_legacy_sessions_index(legacy_idx, {sid})

            for folder in ("file-history", "tasks", "session-env", "image-cache"):
                tdir = root / folder / sid
                if tdir.exists():
                    safe_rmtree(tdir)
                    removed_paths.append(str(tdir))
            for dbg in (root / "debug" / f"{sid}.txt", root / "startup-perf" / f"{sid}.txt"):
                if dbg.exists() and not dbg.is_symlink():
                    if safe_unlink(dbg):
                        removed_paths.append(str(dbg))
            purged_ids.append(sid)

        # Prune history.jsonl only when NO claude process is live
        if purged_ids and not self._live_session_pids(root):
            hist_file = root / "history.jsonl"
            if hist_file.is_file():
                purged_set = set(purged_ids)
                try:
                    kept: list[bytes] = []
                    changed = False
                    with open(hist_file, "rb") as fh:
                        for raw in fh:
                            try:
                                rec = orjson.loads(raw)
                            except orjson.JSONDecodeError:
                                kept.append(raw)
                                continue
                            if isinstance(rec, dict) and rec.get("sessionId") in purged_set:
                                changed = True
                                continue
                            kept.append(raw)
                    if changed:
                        atomic_write_bytes(hist_file, b"".join(kept))
                except OSError:
                    pass

        return {
            "purged_root_ids": purged_ids,
            "skipped": skipped,
            "removed_count": len(removed_paths),
        }

    def _prune_legacy_sessions_index(self, idx_path: Path, purged: set[str]) -> None:
        try:
            doc = json.loads(idx_path.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            return
        changed = False
        if isinstance(doc, dict) and isinstance(doc.get("entries"), list):
            new_entries = [
                e
                for e in doc["entries"]
                if not (isinstance(e, dict) and e.get("sessionId") in purged)
            ]
            if len(new_entries) != len(doc["entries"]):
                doc["entries"] = new_entries
                changed = True
        elif isinstance(doc, list):
            new_list = [
                e for e in doc if not (isinstance(e, dict) and e.get("sessionId") in purged)
            ]
            if len(new_list) != len(doc):
                doc = new_list
                changed = True
        elif isinstance(doc, dict):
            for sid in list(purged):
                if sid in doc:
                    del doc[sid]
                    changed = True
        if changed:
            atomic_write_bytes(idx_path, json.dumps(doc, ensure_ascii=False, indent=2).encode("utf-8"))

    def restore_bundle(
        self,
        manifest: dict[str, Any],
        raw_dir: Path,
        cfg: Config,
        *,
        target_root: Path | None = None,
        force: bool = False,
    ) -> dict[str, Any]:
        dest = target_root or cfg.provider_path("claude")
        if dest is None:
            raise ArchiveError("no target root for claude restore")
        dest.mkdir(parents=True, exist_ok=True)
        restored: list[str] = []

        for rel, src_path in iter_extracted_files(raw_dir):
            if rel.startswith("slices/"):
                continue
            # Never overwrite project memory or aliases
            parts = Path(rel).parts
            if "memory" in parts or ".session-aliases" in parts:
                continue
            dst = dest / rel
            if rel.startswith("paste-cache/") and dst.exists() and not force:
                continue
            copy_restored_file(src_path, dst, force=force)
            restored.append(str(dst))

        hist_slice = find_extracted_file(raw_dir, "slices/history.jsonl")
        if hist_slice is not None and hist_slice.is_file():
            hist_dst = dest / "history.jsonl"
            existing_lines = set(hist_dst.read_bytes().splitlines()) if hist_dst.is_file() else set()
            to_append = [
                ln + b"\n"
                for ln in hist_slice.read_bytes().splitlines()
                if ln.strip() and ln not in existing_lines
            ]
            if to_append:
                with open(hist_dst, "ab") as fh:
                    fh.writelines(to_append)
                restored.append(str(hist_dst))

        return {"restored_paths": restored, "target_root": str(dest)}


# ---------------------------------------------------------------------------
# 2. Qoder Archiver
# ---------------------------------------------------------------------------


@register_archiver
class QoderArchiver(AgentArchiver):
    agent = "qoder"

    def _root(self, cfg: Config) -> Path | None:
        p = cfg.provider_path("qoder")
        return p if p is not None and p.is_dir() else None

    def discover_trees_for(
        self,
        cfg: Config,
        options: ArchiveOptions,
        session_ids: set[str] | None = None,
    ) -> list[ArchivePlanItem]:
        return self._discover_trees_impl(cfg, options, session_ids=session_ids)

    def discover_trees(self, cfg: Config, options: ArchiveOptions) -> list[ArchivePlanItem]:
        return self._discover_trees_impl(cfg, options, session_ids=None)

    def _discover_trees_impl(
        self,
        cfg: Config,
        options: ArchiveOptions,
        *,
        session_ids: set[str] | None,
    ) -> list[ArchivePlanItem]:
        root = self._root(cfg)
        if root is None:
            return []
        projects = root / "projects"
        if not projects.is_dir():
            return []

        grouped: dict[str, dict[str, Any]] = {}

        def _slot(sid: str) -> dict[str, Any]:
            return grouped.setdefault(
                sid,
                {
                    "main_files": [],
                    "sub_files": [],
                    "session_dirs": set(),
                    "project_dirs": set(),
                },
            )

        for proj_dir in sorted(projects.iterdir()):
            if not proj_dir.is_dir() or proj_dir.is_symlink():
                continue
            for entry in sorted(proj_dir.iterdir()):
                if entry.is_file() and entry.suffix == ".jsonl":
                    sid = entry.stem
                    if session_ids is not None and sid not in session_ids:
                        continue
                    slot = _slot(sid)
                    slot["main_files"].append(entry)
                    slot["project_dirs"].add(proj_dir)
                elif entry.is_dir() and not entry.is_symlink():
                    sid = entry.name
                    if session_ids is not None and sid not in session_ids:
                        continue
                    has_qoder = (
                        (entry / "subagents").is_dir()
                        or (entry / "state.json").is_file()
                        or (entry / "compression-v2").is_dir()
                    )
                    if not has_qoder:
                        continue
                    slot = _slot(sid)
                    slot["session_dirs"].add(entry)
                    slot["project_dirs"].add(proj_dir)
                    sub_dir = entry / "subagents"
                    if sub_dir.is_dir():
                        for sf in sorted(sub_dir.rglob("*.jsonl")):
                            if sf.is_file():
                                slot["sub_files"].append(sf)

        items: list[ArchivePlanItem] = []
        tmp_root = root / "tmp"
        for sid in sorted(grouped):
            slot = grouped[sid]
            main_files: list[Path] = sorted(set(slot["main_files"]))
            sub_files: list[Path] = sorted(set(slot["sub_files"]))
            all_transcripts = main_files + sub_files
            if not all_transcripts and not slot["session_dirs"]:
                continue
            orphan_sub = len(main_files) == 0
            title, cwd, first_ts, last_ts = _quick_claude_meta(all_transcripts)

            # Fallback timestamps from state.json if transcript missing
            if not last_ts:
                mt_ns = max_mtime_ns(list(slot["session_dirs"]))
                if mt_ns:
                    last_ts = mt_ns // 1_000_000
                    first_ts = first_ts or last_ts

            owned_paths: list[Path] = list(main_files) + sorted(slot["session_dirs"])
            for folder in ("file-history", "tasks", "session-env"):
                p = root / folder / sid
                if p.exists():
                    owned_paths.append(p)
            if tmp_root.is_dir():
                for tproj in sorted(tmp_root.iterdir()):
                    if not tproj.is_dir() or tproj.name == "telemetry":
                        continue
                    for cand in (
                        tproj / "logs" / f"session-{sid}.jsonl",
                        tproj / "tool-outputs" / f"session-{sid}",
                        tproj / sid,
                    ):
                        if cand.exists():
                            owned_paths.append(cand)

            est_bytes = sum(dir_size_bytes(p) for p in owned_paths)
            fps: dict[str, tuple[int, int]] = {}
            for tf in all_transcripts:
                fp = path_fingerprint(tf)
                if fp is not None:
                    fps[str(tf)] = fp
            for sdir in sorted(slot["session_dirs"]):
                st_f = sdir / "state.json"
                if st_f.is_file():
                    fp = path_fingerprint(st_f)
                    if fp is not None:
                        fps[str(st_f)] = fp

            items.append(
                ArchivePlanItem(
                    agent=self.agent,
                    root_session_id=sid,
                    session_ids=[sid],
                    title=title,
                    cwd=cwd,
                    first_ts=first_ts,
                    last_ts=last_ts,
                    estimated_bytes=est_bytes,
                    native_archived=False,
                    orphan_subagent=orphan_sub,
                    source_fingerprints=fps,
                    meta={
                        "root": str(root),
                        "main_files": [str(p) for p in main_files],
                        "sub_files": [str(p) for p in sub_files],
                        "session_dirs": [str(p) for p in sorted(slot["session_dirs"])],
                    },
                )
            )
        return items

    def check_active(self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions) -> str:
        root = self._root(cfg)
        if root is None:
            return ""
        sid = item.root_session_id

        # 1. tmp/telemetry/active-runs/
        active_runs = root / "tmp" / "telemetry" / "active-runs"
        if active_runs.is_dir():
            for entry in active_runs.iterdir():
                if entry.is_file():
                    matched_name = sid in entry.name
                    try:
                        obj = orjson.loads(entry.read_bytes())
                    except (OSError, orjson.JSONDecodeError):
                        obj = None
                    if isinstance(obj, dict):
                        rec_sid = str(obj.get("sessionId") or obj.get("session_id") or "")
                        if rec_sid == sid or matched_name:
                            pid = obj.get("pid")
                            if isinstance(pid, int):
                                if pid_is_alive(pid):
                                    return f"qoder active-run marker live (pid={pid})"
                            else:
                                return f"qoder active-run marker present: {entry.name}"
                    elif matched_name:
                        return f"qoder active-run marker present: {entry.name}"

        # 2. tasks/<sid>/.lock & .task-locks/*.lease
        task_lock = root / "tasks" / sid / ".lock"
        if task_lock.exists():
            if is_flock_held(task_lock):
                return f"qoder tasks/{sid}/.lock held by live process"
            try:
                raw = task_lock.read_text(encoding="utf-8", errors="replace").strip()
                if raw.isdigit():
                    if pid_is_alive(int(raw)):
                        return f"qoder tasks/{sid}/.lock pid={raw} alive"
                elif raw.startswith("{"):
                    obj = json.loads(raw)
                    pid = obj.get("pid")
                    if isinstance(pid, int) and pid_is_alive(pid):
                        return f"qoder tasks/{sid}/.lock pid={pid} alive"
                else:
                    # Non-PID lock marker present: treat as active if recently modified or non-empty
                    st = task_lock.stat()
                    if is_recent_mtime(st.st_mtime_ns, options.active_grace_seconds):
                        return f"qoder tasks/{sid}/.lock recently touched"
            except (OSError, ValueError):
                return f"qoder tasks/{sid}/.lock unreadable"

        lease_dir = root / "tasks" / sid / ".task-locks"
        if lease_dir.is_dir():
            for lease in lease_dir.glob("*.lease"):
                try:
                    obj = orjson.loads(lease.read_bytes())
                    if isinstance(obj, dict) and isinstance(obj.get("pid"), int):
                        if pid_is_alive(obj["pid"]):
                            return f"qoder task lease active (pid={obj['pid']})"
                except (OSError, orjson.JSONDecodeError):
                    if is_flock_held(lease):
                        return f"qoder task lease flocked: {lease.name}"

        # 3. Mtime grace
        watch = (
            [Path(p) for p in item.meta.get("main_files", [])]
            + [Path(p) for p in item.meta.get("sub_files", [])]
            + [Path(p) for p in item.meta.get("session_dirs", [])]
        )
        if is_recent_mtime(max_mtime_ns(watch), options.active_grace_seconds):
            return f"qoder session modified within {options.active_grace_seconds}s grace window"
        return ""

    def collect_tree(
        self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions
    ) -> tuple[list[CanonicalSessionInput], list[RawEntry], dict[str, Any]]:
        root = self._root(cfg)
        if root is None:
            raise ArchiveError("qoder root directory not found")
        sid = item.root_session_id
        main_files = [Path(p) for p in item.meta.get("main_files", []) if Path(p).is_file()]
        sub_files = [Path(p) for p in item.meta.get("sub_files", []) if Path(p).is_file()]
        all_transcripts = main_files + sub_files

        meta, messages, raw_refs, extra_per_msg, forked_from = _scan_claude_style_transcripts(
            self.agent,
            root,
            sid,
            all_transcripts,
            orphan_subagent=item.orphan_subagent,
        )
        canonical_sessions = [
            CanonicalSessionInput(
                meta=meta,
                messages=messages,
                raw_refs=raw_refs,
                extra_per_msg=extra_per_msg,
                forked_from_session_id=forked_from,
            )
        ]

        raw_entries: list[RawEntry] = []
        seen_rel: set[str] = set()

        def _add(entry: RawEntry | None) -> None:
            if entry is None or entry.relpath in seen_rel:
                return
            seen_rel.add(entry.relpath)
            raw_entries.append(entry)

        # 1. Cross-worktree projects/*/<sid>.jsonl & projects/*/<sid>/
        projects_dir = root / "projects"
        proj_slugs: list[str] = []
        if projects_dir.is_dir():
            for proj_dir in sorted(projects_dir.iterdir()):
                if not proj_dir.is_dir() or proj_dir.is_symlink():
                    continue
                slug = proj_dir.name
                touched = False
                main_jl = proj_dir / f"{sid}.jsonl"
                if main_jl.is_file():
                    _add(collect_file_entry(main_jl, f"projects/{slug}/{sid}.jsonl", category="transcript"))
                    touched = True
                sdir = proj_dir / sid
                if sdir.is_dir() and not sdir.is_symlink():
                    touched = True
                    for e in collect_dir_entries(sdir, f"projects/{slug}/{sid}", category="transcript"):
                        _add(e)
                if touched:
                    proj_slugs.append(slug)

        # 2. file-history, tasks, session-env
        for folder in ("file-history", "tasks", "session-env"):
            tdir = root / folder / sid
            if tdir.is_dir() and not tdir.is_symlink():
                for e in collect_dir_entries(tdir, f"{folder}/{sid}", category="sidecar"):
                    _add(e)

        # 3. tmp/<proj>/{logs/session-<id>.jsonl, tool-outputs/session-<id>/, <id>/, logs.json slice}
        tmp_root = root / "tmp"
        if tmp_root.is_dir():
            for tproj in sorted(tmp_root.iterdir()):
                if not tproj.is_dir() or tproj.name == "telemetry" or tproj.is_symlink():
                    continue
                tslug = tproj.name
                log_f = tproj / "logs" / f"session-{sid}.jsonl"
                if log_f.is_file():
                    _add(collect_file_entry(log_f, f"tmp/{tslug}/logs/session-{sid}.jsonl", category="sidecar"))
                tout_d = tproj / "tool-outputs" / f"session-{sid}"
                if tout_d.is_dir():
                    for e in collect_dir_entries(
                        tout_d, f"tmp/{tslug}/tool-outputs/session-{sid}", category="sidecar"
                    ):
                        _add(e)
                tmp_sdir = tproj / sid
                if tmp_sdir.is_dir():
                    for e in collect_dir_entries(tmp_sdir, f"tmp/{tslug}/{sid}", category="sidecar"):
                        _add(e)
                logs_json = tproj / "logs.json"
                if logs_json.is_file():
                    try:
                        doc = json.loads(logs_json.read_text(encoding="utf-8"))
                        if isinstance(doc, list):
                            matched = [
                                r for r in doc if isinstance(r, dict) and r.get("sessionId") == sid
                            ]
                            if matched:
                                _add(
                                    RawEntry(
                                        relpath=f"slices/tmp/{tslug}/logs.json",
                                        data=json.dumps(matched, ensure_ascii=False, indent=2).encode("utf-8"),
                                        category="transcript",
                                    )
                                )
                    except (OSError, ValueError):
                        pass

        meta_info = {
            "excluded_redundant": ["bin/*", "logs/runs/*"],
            "native_archived": False,
            "orphan_subagent": item.orphan_subagent,
            "include_native_db": False,
            "restorable": True,
            "restore_spec": {
                "agent": self.agent,
                "root_session_id": sid,
                "project_slugs": proj_slugs,
                "source_root": str(root),
            },
        }
        return canonical_sessions, raw_entries, meta_info

    def purge_trees(
        self, items: list[ArchivePlanItem], cfg: Config, options: ArchiveOptions
    ) -> dict[str, Any]:
        root = self._root(cfg)
        if root is None:
            return {"purged_root_ids": [], "skipped": []}

        purged_ids: list[str] = []
        skipped: list[dict[str, Any]] = []
        removed_paths: list[str] = []
        projects_dir = root / "projects"
        tmp_root = root / "tmp"

        for item in items:
            sid = item.root_session_id
            reason = self.check_active(item, cfg, options)
            if reason:
                skipped.append({"root_session_id": sid, "reason": reason})
                continue

            # Leak locations 1 & 2: ALL cross-worktree projects/*/<sid>.jsonl & projects/*/<sid>/
            if projects_dir.is_dir():
                for proj_dir in sorted(projects_dir.iterdir()):
                    if not proj_dir.is_dir() or proj_dir.is_symlink():
                        continue
                    jl = proj_dir / f"{sid}.jsonl"
                    if safe_unlink(jl):
                        removed_paths.append(str(jl))
                    sdir = proj_dir / sid
                    if sdir.exists():
                        safe_rmtree(sdir)
                        removed_paths.append(str(sdir))

            # Leak locations 3, 4, 5: file-history, tasks, session-env
            for folder in ("file-history", "tasks", "session-env"):
                tdir = root / folder / sid
                if tdir.exists():
                    safe_rmtree(tdir)
                    removed_paths.append(str(tdir))

            # Leak location 6: tmp/<proj>/{logs/session-<id>.jsonl, tool-outputs/session-<id>/, <id>/}
            if tmp_root.is_dir():
                for tproj in sorted(tmp_root.iterdir()):
                    if not tproj.is_dir() or tproj.name == "telemetry" or tproj.is_symlink():
                        continue
                    log_f = tproj / "logs" / f"session-{sid}.jsonl"
                    if safe_unlink(log_f):
                        removed_paths.append(str(log_f))
                    for d in (tproj / "tool-outputs" / f"session-{sid}", tproj / sid):
                        if d.exists():
                            safe_rmtree(d)
                            removed_paths.append(str(d))

            purged_ids.append(sid)

        # Clean tmp/<proj>/logs.json slices in batch
        if purged_ids and tmp_root.is_dir():
            purged_set = set(purged_ids)
            for tproj in sorted(tmp_root.iterdir()):
                if not tproj.is_dir() or tproj.name == "telemetry":
                    continue
                logs_json = tproj / "logs.json"
                if not logs_json.is_file():
                    continue
                try:
                    doc = json.loads(logs_json.read_text(encoding="utf-8"))
                    if isinstance(doc, list):
                        filtered = [
                            r
                            for r in doc
                            if not (isinstance(r, dict) and r.get("sessionId") in purged_set)
                        ]
                        if len(filtered) != len(doc):
                            atomic_write_bytes(
                                logs_json,
                                json.dumps(filtered, ensure_ascii=False, indent=2).encode("utf-8"),
                            )
                except (OSError, ValueError):
                    pass

        return {
            "purged_root_ids": purged_ids,
            "skipped": skipped,
            "removed_count": len(removed_paths),
        }

    def restore_bundle(
        self,
        manifest: dict[str, Any],
        raw_dir: Path,
        cfg: Config,
        *,
        target_root: Path | None = None,
        force: bool = False,
    ) -> dict[str, Any]:
        dest = target_root or cfg.provider_path("qoder")
        if dest is None:
            raise ArchiveError("no target root for qoder restore")
        dest.mkdir(parents=True, exist_ok=True)
        restored: list[str] = []

        for rel, src_path in iter_extracted_files(raw_dir):
            if rel.startswith("slices/"):
                # Merge slices/tmp/<slug>/logs.json back into tmp/<slug>/logs.json
                if rel.startswith("slices/tmp/") and rel.endswith("/logs.json"):
                    target_rel = rel.removeprefix("slices/")
                    dst = dest / target_rel
                    try:
                        entries = json.loads(src_path.read_text(encoding="utf-8"))
                        existing = json.loads(dst.read_text(encoding="utf-8")) if dst.is_file() else []
                        if isinstance(entries, list) and isinstance(existing, list):
                            existing.extend(entries)
                            atomic_write_bytes(
                                dst, json.dumps(existing, ensure_ascii=False, indent=2).encode("utf-8")
                            )
                            restored.append(str(dst))
                    except (OSError, ValueError):
                        pass
                continue
            dst = dest / rel
            copy_restored_file(src_path, dst, force=force)
            restored.append(str(dst))

        return {"restored_paths": restored, "target_root": str(dest)}


# ---------------------------------------------------------------------------
# 3. Kimi Code Archiver
# ---------------------------------------------------------------------------


def _parse_kimi_usage_fallback(usage: Any) -> UsageStats | None:
    """Parse Kimi usage dicts including ``inputOther``, ``inputCacheRead``, ``inputCacheCreation``."""
    if not isinstance(usage, dict):
        return None
    if any(k in usage for k in ("inputOther", "inputCacheRead", "inputCacheCreation")):
        uncached = int(usage.get("inputOther") or 0)
        c_read = int(usage.get("inputCacheRead") or 0)
        c_write = int(usage.get("inputCacheCreation") or 0)
        out_tok = int(usage.get("output") or usage.get("outputTokens") or usage.get("output_tokens") or 0)
        reas = int(usage.get("reasoning") or usage.get("reasoningTokens") or 0)
        cost = usage.get("cost") or usage.get("cost_usd") or usage.get("costUSD")
        return make_usage(
            uncached_input=uncached,
            cache_read=c_read,
            cache_write=c_write,
            output=out_tok,
            reasoning=reas,
            cost_usd=float(cost) if isinstance(cost, (int, float)) and cost > 0 else None,
            input_includes_cache=False,
        )
    return parse_usage_dict(usage)


@register_archiver
class KimiArchiver(AgentArchiver):
    agent = "kimi"

    def _root(self, cfg: Config) -> Path | None:
        p = cfg.provider_path("kimi")
        return p if p is not None and p.is_dir() else None

    def _search_index_locked_reason(self, root: Path) -> str:
        lock_file = root / "search-index" / "db.lock"
        if not lock_file.exists():
            return ""
        if is_flock_held(lock_file):
            return "kimi search-index/db.lock flocked by live process"
        try:
            obj = orjson.loads(lock_file.read_bytes())
        except (OSError, orjson.JSONDecodeError):
            obj = None
        if isinstance(obj, dict):
            pid = obj.get("pid")
            if isinstance(pid, int) and pid_is_alive(pid):
                return f"kimi search-index/db.lock held by live pid={pid}"
        return ""

    def _session_lock_reason(self, root: Path, sid: str, dir_name: str) -> str:
        locks_dir = root / "locks" / "sessions"
        if not locks_dir.is_dir():
            return ""
        my_host = socket.gethostname()
        for name in dict.fromkeys((f"{sid}.lock", f"{dir_name}.lock")):
            lf = locks_dir / name
            if not lf.exists():
                continue
            if is_flock_held(lf):
                return f"kimi session lock flocked: {name}"
            try:
                obj = orjson.loads(lf.read_bytes())
            except (OSError, orjson.JSONDecodeError):
                obj = None
            if isinstance(obj, dict):
                pid = obj.get("pid")
                host = str(obj.get("hostname") or "")
                if isinstance(pid, int):
                    if (not host or host in (my_host, "localhost")) and pid_is_alive(pid):
                        return f"kimi session lock held by live pid={pid} ({name})"
                    if host and host not in (my_host, "localhost"):
                        return f"kimi session lock held by remote host {host} ({name})"
        return ""

    def _referenced_global_files(self, root: Path, session_dir: Path) -> list[Path]:
        files_dir = root / "files"
        if not files_dir.is_dir():
            return []
        found_ids: set[str] = set()
        candidates = [session_dir / "state.json"] + list(session_dir.glob("agents/*/wire.jsonl"))
        for f in candidates:
            if not f.is_file():
                continue
            try:
                text = f.read_text(encoding="utf-8", errors="ignore")
            except OSError:
                continue
            for m in _KIMI_FILE_ID_RE.findall(text):
                found_ids.add(m)
        out: list[Path] = []
        for fid in sorted(found_ids):
            cand = files_dir / fid
            if cand.is_file() and not cand.is_symlink():
                out.append(cand)
        return out

    def discover_trees_for(
        self,
        cfg: Config,
        options: ArchiveOptions,
        session_ids: set[str] | None = None,
    ) -> list[ArchivePlanItem]:
        return self._discover_trees_impl(cfg, options, session_ids=session_ids)

    def discover_trees(self, cfg: Config, options: ArchiveOptions) -> list[ArchivePlanItem]:
        return self._discover_trees_impl(cfg, options, session_ids=None)

    def _discover_trees_impl(
        self,
        cfg: Config,
        options: ArchiveOptions,
        *,
        session_ids: set[str] | None,
    ) -> list[ArchivePlanItem]:
        root = self._root(cfg)
        if root is None:
            return []
        sessions_root = root / "sessions"
        if not sessions_root.is_dir():
            return []

        items: list[ArchivePlanItem] = []
        for state_file in sorted(sessions_root.glob("*/*/state.json")):
            if not state_file.is_file():
                continue
            session_dir = state_file.parent
            try:
                data = orjson.loads(state_file.read_bytes().removeprefix(b"\xef\xbb\xbf"))
            except (OSError, orjson.JSONDecodeError):
                continue
            if not isinstance(data, dict):
                continue
            wd_key = session_dir.parent.name
            sid = str(data.get("id") or session_dir.name)
            if session_ids is not None and sid not in session_ids and session_dir.name not in session_ids:
                continue
            title = str(data.get("title") or "")
            cwd = str(data.get("cwd") or data.get("workDir") or "")
            first_ts = parse_iso_ms(data.get("createdAt"))
            last_ts = parse_iso_ms(data.get("updatedAt"))
            native_archived = bool(data.get("archived"))

            wires: list[Path] = []
            agents_map = data.get("agents")
            if isinstance(agents_map, dict):
                for aname in agents_map:
                    w = session_dir / "agents" / str(aname) / "wire.jsonl"
                    if w.is_file():
                        wires.append(w)
            if not wires:
                wires = sorted(session_dir.glob("agents/*/wire.jsonl"))
            wires.sort(key=lambda p: (0 if p.parent.name == "main" else 1, str(p)))

            if not last_ts:
                mt = max_mtime_ns([state_file] + wires)
                if mt:
                    last_ts = mt // 1_000_000
                    first_ts = first_ts or last_ts

            # Estimate bytes excluding presence/ and image-fit-cache/
            # Note: avoid full-reading multi-GB wire.jsonl during plan discovery;
            # collect_tree() still scans all wire.jsonl for referenced global files/.
            est = 0
            for r, dirs, files in os.walk(session_dir, followlinks=False):
                rp = Path(r)
                rel_r = rp.relative_to(session_dir).as_posix()
                if rel_r == ".":
                    dirs[:] = [d for d in dirs if d not in ("presence", "image-fit-cache")]
                for fn in files:
                    try:
                        est += (rp / fn).lstat().st_size
                    except OSError:
                        pass
            files_dir = root / "files"
            if files_dir.is_dir():
                try:
                    st_txt = state_file.read_text(encoding="utf-8", errors="ignore")
                except OSError:
                    st_txt = ""
                for fid in set(_KIMI_FILE_ID_RE.findall(st_txt)):
                    gf = files_dir / fid
                    try:
                        if gf.is_file() and not gf.is_symlink():
                            est += gf.lstat().st_size
                    except OSError:
                        pass
            if options.include_kimi_server_events:
                sev = root / "server" / "events" / f"{sid}.jsonl"
                if sev.is_file():
                    est += sev.stat().st_size

            fps: dict[str, tuple[int, int]] = {}
            for p in [state_file] + wires:
                fp = path_fingerprint(p)
                if fp is not None:
                    fps[str(p)] = fp

            items.append(
                ArchivePlanItem(
                    agent=self.agent,
                    root_session_id=sid,
                    session_ids=[sid],
                    title=title,
                    cwd=cwd,
                    first_ts=first_ts,
                    last_ts=last_ts,
                    estimated_bytes=est,
                    native_archived=native_archived,
                    orphan_subagent=False,
                    source_fingerprints=fps,
                    meta={
                        "root": str(root),
                        "session_dir": str(session_dir),
                        "wd_key": wd_key,
                        "dir_name": session_dir.name,
                        "wires": [str(w) for w in wires],
                        "forked_from": str(data.get("forkedFrom") or ""),
                    },
                )
            )
        return items

    def check_active(self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions) -> str:
        root = self._root(cfg)
        if root is None:
            return ""
        lock_reason = self._session_lock_reason(
            root, item.root_session_id, str(item.meta.get("dir_name") or item.root_session_id)
        )
        if lock_reason:
            return lock_reason
        si_reason = self._search_index_locked_reason(root)
        if si_reason:
            return si_reason
        session_dir = Path(item.meta["session_dir"])
        watch = [session_dir / "state.json"] + [Path(p) for p in item.meta.get("wires", [])]
        if is_recent_mtime(max_mtime_ns(watch), options.active_grace_seconds):
            return f"kimi session modified within {options.active_grace_seconds}s grace window"
        return ""

    def _collect_canonical_kimi(
        self, root: Path, item: ArchivePlanItem
    ) -> tuple[SessionMeta, list[MessageRecord], list[dict[str, Any]], list[dict[str, Any]]]:
        session_dir = Path(item.meta["session_dir"])
        wires = [Path(p) for p in item.meta.get("wires", []) if Path(p).is_file()]
        meta = SessionMeta(
            agent=self.agent,
            session_id=item.root_session_id,
            title=item.title,
            cwd=item.cwd,
            file_path=str(session_dir),
            first_ts=item.first_ts,
            last_ts=item.last_ts,
            sources=[str(w) for w in wires],
        )
        messages: list[MessageRecord] = []
        raw_refs: list[dict[str, Any]] = []
        extras: list[dict[str, Any]] = []

        for w in wires:
            sub = w.parent.name != "main"
            try:
                rel = w.relative_to(root).as_posix()
            except ValueError:
                rel = w.name
            # Pre-scan usage.record events with inputOther/inputCacheRead so canonical usage is lossless
            # even if base.parse_usage_dict has not yet been updated.
            stream_msgs: list[tuple[MessageRecord, dict[str, Any]]] = list(
                _parse_kimi_events(
                    _iter_wire_lines(str(w)),
                    agent=self.agent,
                    path=str(w),
                    session=meta,
                    subagent=sub,
                    for_index=False,
                    include_raw=True,
                )
            )
            # Backfill Kimi inputOther/inputCacheRead if any assistant message has 0 input_tokens
            # while wire.jsonl contains inputOther/inputCacheRead usage.record entries
            if stream_msgs and any(
                m.role == "assistant" and (m.usage is None or m.usage.input_tokens == 0)
                for m, _ in stream_msgs
            ):
                usage_by_line: list[tuple[int, UsageStats]] = []
                for lno, _off, raw in _iter_wire_lines(str(w)):
                    try:
                        ev = orjson.loads(raw.removeprefix(b"\xef\xbb\xbf") if lno == 1 else raw)
                    except orjson.JSONDecodeError:
                        continue
                    if isinstance(ev, dict) and ev.get("type") == "usage.record":
                        u_obj = ev.get("usage") if isinstance(ev.get("usage"), dict) else ev
                        if any(k in u_obj for k in ("inputOther", "inputCacheRead", "inputCacheCreation")):
                            u = _parse_kimi_usage_fallback(u_obj)
                            if u is not None:
                                usage_by_line.append((lno, u))
                if usage_by_line:
                    # Attach each usage record to the preceding assistant message if it lacked input tokens
                    assistants = [
                        (int(m.locator.get("line", 0)), m)
                        for m, _ in stream_msgs
                        if m.role == "assistant"
                    ]
                    for u_line, u_stat in usage_by_line:
                        target = None
                        for a_line, a_msg in assistants:
                            if a_line <= u_line:
                                target = a_msg
                            else:
                                break
                        if target is not None and (target.usage is None or target.usage.input_tokens == 0):
                            target.usage = u_stat

            for rec, raw_obj in stream_msgs:
                messages.append(rec)
                raw_refs.append(
                    {
                        "member": "raw/transcripts.tar.zst",
                        "entry": rel,
                        "line": int(rec.locator.get("line", 0)),
                    }
                )
                extra: dict[str, Any] = {}
                if isinstance(raw_obj, dict) and raw_obj.get("agentId"):
                    extra["agent_id"] = raw_obj["agentId"]
                extras.append(extra)
        return meta, messages, raw_refs, extras

    def collect_tree(
        self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions
    ) -> tuple[list[CanonicalSessionInput], list[RawEntry], dict[str, Any]]:
        root = self._root(cfg)
        if root is None:
            raise ArchiveError("kimi root directory not found")
        sid = item.root_session_id
        session_dir = Path(item.meta["session_dir"])
        wd_key = str(item.meta["wd_key"])
        dir_name = str(item.meta["dir_name"])

        meta, messages, raw_refs, extras = self._collect_canonical_kimi(root, item)
        canonical_sessions = [
            CanonicalSessionInput(
                meta=meta,
                messages=messages,
                raw_refs=raw_refs,
                extra_per_msg=extras,
                forked_from_session_id=str(item.meta.get("forked_from") or ""),
            )
        ]

        raw_entries: list[RawEntry] = []
        seen_rel: set[str] = set()
        excluded: list[str] = ["presence/*", "image-fit-cache/*"]

        def _add(entry: RawEntry | None) -> None:
            if entry is None or entry.relpath in seen_rel:
                return
            seen_rel.add(entry.relpath)
            raw_entries.append(entry)

        # 1. Entire session dir excluding presence/ and image-fit-cache/
        base_rel = f"sessions/{wd_key}/{dir_name}"

        def _skip_kimi(p: Path, rel_sub: str) -> bool:
            top = rel_sub.split("/", 1)[0]
            return top in ("presence", "image-fit-cache")

        for entry in collect_dir_entries(
            session_dir, base_rel, category="sidecar", skip_predicate=_skip_kimi
        ):
            sub_rel = entry.relpath.removeprefix(base_rel + "/")
            if sub_rel == "state.json" or (sub_rel.startswith("agents/") and sub_rel.endswith("/wire.jsonl")):
                entry.category = "transcript"
            elif sub_rel.startswith(("media/", "media-originals/")):
                entry.category = "media"
            _add(entry)

        # 2. Filtered session_index.jsonl slice
        idx_jsonl = root / "session_index.jsonl"
        if idx_jsonl.is_file():
            slice_lines: list[bytes] = []
            try:
                with open(idx_jsonl, "rb") as fh:
                    for raw in fh:
                        try:
                            rec = orjson.loads(raw)
                        except orjson.JSONDecodeError:
                            continue
                        if isinstance(rec, dict) and (
                            rec.get("sessionId") == sid or rec.get("id") == sid
                        ):
                            slice_lines.append(raw if raw.endswith(b"\n") else raw + b"\n")
            except OSError:
                pass
            if slice_lines:
                _add(
                    RawEntry(
                        relpath="slices/session_index.jsonl",
                        data=b"".join(slice_lines),
                        category="transcript",
                    )
                )

        # 3. session-index-v5.sqlite row
        idx_db = root / "database" / "session-index-v5.sqlite"
        if idx_db.is_file():
            try:
                conn = open_sqlite_readonly(idx_db, cfg.cache_dir)
                try:
                    data, cnt = sqlite_dump_table_jsonl(conn, "session_summary", "id = ?", (sid,))
                    if cnt > 0:
                        _add(
                            RawEntry(
                                relpath="slices/session-index-v5.jsonl",
                                data=data,
                                category="transcript",
                            )
                        )
                finally:
                    conn.close()
            except sqlite3.Error:
                pass

        # 4. Referenced global files/f_<uuid> + file/index.json slice
        ref_files = self._referenced_global_files(root, session_dir)
        ref_names = {f.name for f in ref_files}
        for gf in ref_files:
            _add(collect_file_entry(gf, f"files/{gf.name}", category="sidecar"))
        file_index = root / "file" / "index.json"
        if ref_names and file_index.is_file():
            try:
                fdoc = json.loads(file_index.read_text(encoding="utf-8"))
                if isinstance(fdoc, dict):
                    sub_doc = {k: v for k, v in fdoc.items() if k in ref_names}
                    if sub_doc:
                        _add(
                            RawEntry(
                                relpath="slices/file_index.json",
                                data=json.dumps(sub_doc, ensure_ascii=False, indent=2).encode("utf-8"),
                                category="transcript",
                            )
                        )
            except (OSError, ValueError):
                pass

        # 5. server/events/<sid>.jsonl ONLY if include_kimi_server_events=True
        sev = root / "server" / "events" / f"{sid}.jsonl"
        if sev.is_file():
            if options.include_kimi_server_events:
                _add(collect_file_entry(sev, f"server/events/{sid}.jsonl", category="transcript"))
            else:
                excluded.append(f"server/events/{sid}.jsonl")

        meta_info = {
            "excluded_redundant": excluded,
            "native_archived": item.native_archived,
            "orphan_subagent": False,
            "include_native_db": False,
            "restorable": True,
            "restore_spec": {
                "agent": self.agent,
                "root_session_id": sid,
                "wd_key": wd_key,
                "dir_name": dir_name,
                "source_root": str(root),
            },
        }
        return canonical_sessions, raw_entries, meta_info

    def purge_trees(
        self, items: list[ArchivePlanItem], cfg: Config, options: ArchiveOptions
    ) -> dict[str, Any]:
        root = self._root(cfg)
        if root is None:
            return {"purged_root_ids": [], "skipped": []}

        # Global search-index lock check: refuse mutating SQLite index while Kimi daemon runs
        si_reason = self._search_index_locked_reason(root)
        if si_reason:
            raise ArchiveActiveSessionError(si_reason)

        purged_ids: list[str] = []
        skipped: list[dict[str, Any]] = []
        wd_purged: dict[str, set[str]] = {}

        for item in items:
            sid = item.root_session_id
            reason = self.check_active(item, cfg, options)
            if reason:
                skipped.append({"root_session_id": sid, "reason": reason})
                continue

            session_dir = Path(item.meta["session_dir"])
            wd_key = str(item.meta["wd_key"])
            dir_name = str(item.meta["dir_name"])

            # 1. Remove session directory
            safe_rmtree(session_dir)

            # 2. Remove server/events/<sid>.jsonl
            sev = root / "server" / "events" / f"{sid}.jsonl"
            safe_unlink(sev)

            # 3. Clean stale lock file ONLY if confirmed dead PID
            locks_dir = root / "locks" / "sessions"
            if locks_dir.is_dir():
                for lname in dict.fromkeys((f"{sid}.lock", f"{dir_name}.lock")):
                    lf = locks_dir / lname
                    if lf.is_file() and not self._session_lock_reason(root, sid, dir_name):
                        safe_unlink(lf)

            purged_ids.append(sid)
            wd_purged.setdefault(wd_key, set()).add(sid)

        if purged_ids:
            # 4. Append deleted tombstones to session_index.jsonl
            idx_jsonl = root / "session_index.jsonl"
            tombstones = b"".join(
                orjson.dumps({"sessionId": sid, "deleted": True}) + b"\n" for sid in purged_ids
            )
            with open(idx_jsonl, "ab") as fh:
                fh.write(tombstones)
                fh.flush()

            # 5. Delete rows from database/session-index-v5.sqlite (offline only)
            idx_db = root / "database" / "session-index-v5.sqlite"
            if idx_db.is_file():
                conn = sqlite3.connect(str(idx_db), timeout=10)
                try:
                    conn.execute("PRAGMA busy_timeout=5000")
                    if sqlite_table_exists(conn, "session_summary"):
                        conn.execute("BEGIN IMMEDIATE")
                        for i in range(0, len(purged_ids), 400):
                            chunk = purged_ids[i : i + 400]
                            ph = ",".join("?" * len(chunk))
                            conn.execute(f"DELETE FROM session_summary WHERE id IN ({ph})", chunk)
                        conn.commit()
                finally:
                    conn.close()

            # 6. Clean file-history/<wd_key> JSON references
            fh_dir = root / "file-history"
            if fh_dir.is_dir():
                for wd_key, sids in wd_purged.items():
                    fh_file = fh_dir / wd_key
                    if not fh_file.is_file():
                        continue
                    try:
                        doc = json.loads(fh_file.read_text(encoding="utf-8"))
                        if isinstance(doc, dict) and isinstance(doc.get("sessions"), list):
                            new_list = [
                                e
                                for e in doc["sessions"]
                                if not (isinstance(e, dict) and e.get("id") in sids)
                            ]
                            if len(new_list) != len(doc["sessions"]):
                                doc["sessions"] = new_list
                                atomic_write_bytes(
                                    fh_file,
                                    json.dumps(doc, ensure_ascii=False, indent=2).encode("utf-8"),
                                )
                    except (OSError, ValueError):
                        pass

        return {"purged_root_ids": purged_ids, "skipped": skipped}

    def scan_caches(self, cfg: Config) -> list[CacheAdvisory]:
        root = self._root(cfg)
        if root is None:
            return []
        si = root / "search-index"
        if si.is_dir():
            sz = dir_size_bytes(si)
            if sz > 0:
                return [
                    CacheAdvisory(
                        id="kimi/search-index",
                        agent=self.agent,
                        path=si,
                        bytes=sz,
                        description="Kimi Code rebuildable generational FTS search index",
                        safe_when_offline=True,
                    )
                ]
        return []

    def check_cache_safe(self, advisory: CacheAdvisory, cfg: Config) -> str:
        root = self._root(cfg)
        if root is None:
            return ""
        return self._search_index_locked_reason(root)

    def restore_bundle(
        self,
        manifest: dict[str, Any],
        raw_dir: Path,
        cfg: Config,
        *,
        target_root: Path | None = None,
        force: bool = False,
    ) -> dict[str, Any]:
        dest = target_root or cfg.provider_path("kimi")
        if dest is None:
            raise ArchiveError("no target root for kimi restore")
        dest.mkdir(parents=True, exist_ok=True)
        restored: list[str] = []

        # Read source_root for path rewriting in state.json
        rm = load_extracted_raw_manifest(raw_dir)
        rs = rm.get("restore_spec") or {}
        source_root = str(rs.get("source_root") or "") if isinstance(rs, dict) else ""

        for rel, src_path in iter_extracted_files(raw_dir):
            if rel.startswith("slices/"):
                continue
            dst = dest / rel
            if rel.startswith("files/") and dst.exists() and not force:
                continue
            copy_restored_file(src_path, dst, force=force)
            # Rewrite absolute paths in state.json when restoring to a different root
            if rel.endswith("/state.json") and source_root and str(dest) != source_root:
                try:
                    raw_txt = dst.read_text(encoding="utf-8")
                    if source_root in raw_txt:
                        dst.write_text(raw_txt.replace(source_root, str(dest)), encoding="utf-8")
                except OSError:
                    pass
            restored.append(str(dst))

        # Re-insert into session_index.jsonl if slice exists
        idx_slice = find_extracted_file(raw_dir, "slices/session_index.jsonl")
        if idx_slice is not None and idx_slice.is_file():
            idx_dst = dest / "session_index.jsonl"
            lines = [
                ln + b"\n"
                for ln in idx_slice.read_bytes().splitlines()
                if ln.strip() and b'"deleted":true' not in ln.replace(b" ", b"")
            ]
            if lines:
                with open(idx_dst, "ab") as fh:
                    fh.writelines(lines)
                restored.append(str(idx_dst))

        # Re-insert into session-index-v5.sqlite if DB and slice exist
        db_slice = find_extracted_file(raw_dir, "slices/session-index-v5.jsonl")
        idx_db = dest / "database" / "session-index-v5.sqlite"
        if db_slice is not None and db_slice.is_file() and idx_db.is_file():
            conn = sqlite3.connect(str(idx_db), timeout=10)
            try:
                conn.execute("BEGIN IMMEDIATE")
                sqlite_insert_jsonl_rows(
                    conn, "session_summary", db_slice.read_bytes(), force=True
                )
                conn.commit()
            finally:
                conn.close()

        return {"restored_paths": restored, "target_root": str(dest)}


# ---------------------------------------------------------------------------
# 4. dsh (DeepSeek Harness) Archiver
# ---------------------------------------------------------------------------


def _dsh_decompress_bytes(path: Path) -> bytes:
    dctx = zstandard.ZstdDecompressor()
    chunks: list[bytes] = []
    with open(path, "rb") as fh:
        reader = dctx.stream_reader(fh, read_across_frames=True)
        while True:
            chunk = reader.read(1 << 20)
            if not chunk:
                break
            chunks.append(chunk)
    return b"".join(chunks)


def _dsh_read_header(path: Path) -> dict[str, Any]:
    """Read the first JSONL line of a dsh .jsonl.zstd or .jsonl file."""
    try:
        if path.suffix == ".zstd":
            dctx = zstandard.ZstdDecompressor()
            with open(path, "rb") as fh:
                reader = dctx.stream_reader(fh, read_across_frames=True)
                buf = b""
                while b"\n" not in buf:
                    chunk = reader.read(65536)
                    if not chunk:
                        break
                    buf += chunk
                first_line = buf.split(b"\n", 1)[0]
        else:
            with open(path, "rb") as fh:
                first_line = fh.readline()
        obj = orjson.loads(first_line.removeprefix(b"\xef\xbb\xbf"))
        return obj if isinstance(obj, dict) else {}
    except (OSError, orjson.JSONDecodeError, zstandard.ZstdError):
        return {}


def _dsh_extract_tool_result_text(content: Any) -> str:
    """Extract tool result text handling BOTH v4 flat text blocks and v0 nested tool-result blocks."""
    if isinstance(content, str):
        return content
    if not isinstance(content, list):
        return ""
    parts: list[str] = []
    for block in content:
        if isinstance(block, str):
            parts.append(block)
            continue
        if not isinstance(block, dict):
            continue
        if isinstance(block.get("text"), str):
            parts.append(block["text"])
        elif block.get("type") == "tool-result":
            nested = _dsh_extract_tool_result_text(block.get("content"))
            if nested:
                parts.append(nested)
    return "\n".join(p for p in parts if p)


def _parse_dsh_raw_jsonl(
    raw_jsonl: bytes,
    *,
    session_meta: SessionMeta,
    rel_entry: str,
) -> tuple[list[MessageRecord], list[dict[str, Any]], list[dict[str, Any]]]:
    """Parse decompressed dsh JSONL (v4/v3/v0) into untruncated canonical MessageRecords."""
    pending: list[tuple[MessageRecord, dict[str, Any], int]] = []
    last_call: dict[str, ToolCall] = {}
    current_model = ""

    for line_no, raw in enumerate(raw_jsonl.splitlines(), start=1):
        if line_no == 1:
            raw = raw.removeprefix(b"\xef\xbb\xbf")
        if not raw.strip():
            continue
        try:
            rec = orjson.loads(raw)
        except orjson.JSONDecodeError:
            continue
        if not isinstance(rec, dict):
            continue
        rtype = rec.get("type")
        ts = int(rec.get("time") or 0)
        if ts:
            if not session_meta.first_ts or ts < session_meta.first_ts:
                session_meta.first_ts = ts
            if ts > session_meta.last_ts:
                session_meta.last_ts = ts

        if rtype == "session":
            if rec.get("cwd"):
                session_meta.cwd = str(rec["cwd"])
            if rec.get("origin") == "subagent":
                session_meta.subagent = True
            parent = rec.get("parentSession") or rec.get("parentId") or rec.get("parentSessionId")
            if isinstance(parent, str) and parent and not session_meta.parent_session_id:
                session_meta.parent_session_id = parent
            created = int(rec.get("createdAt") or 0)
            if created and (not session_meta.first_ts or created < session_meta.first_ts):
                session_meta.first_ts = created
            continue

        if rtype == "session/title":
            data = rec.get("data") if isinstance(rec.get("data"), dict) else {}
            t = data.get("title") or rec.get("title")
            if isinstance(t, str) and t.strip():
                session_meta.title = t.strip()
            continue

        if rtype == "request/header":
            header = (rec.get("data") or {}).get("header") or {}
            config = header.get("config") or {}
            if isinstance(config, dict) and config.get("model"):
                current_model = str(config["model"])
            continue

        data = rec.get("data")
        if not isinstance(data, dict):
            continue

        if rtype in ("response/usage", "usage"):
            u = parse_usage_dict(data.get("usage") if isinstance(data.get("usage"), dict) else data)
            if u is not None:
                for prev_rec, _, _ in reversed(pending):
                    if prev_rec.role == "assistant":
                        if prev_rec.usage is None:
                            prev_rec.usage = u
                        else:
                            prev_rec.usage.add(u)
                        break
            continue

        if rtype == "tool/result":
            msg = data.get("message") or {}
            if isinstance(msg, dict):
                call_id = str(msg.get("toolCallId") or "")
                content = msg.get("content")
                # v0 nests toolCallId inside content[{"type":"tool-result","toolCallId":...,"content":[...]}]
                if not call_id and isinstance(content, list):
                    for blk in content:
                        if isinstance(blk, dict) and blk.get("type") == "tool-result":
                            cid = str(blk.get("toolCallId") or "")
                            call = last_call.get(cid)
                            out = _dsh_extract_tool_result_text(blk.get("content"))
                            if call is not None:
                                call.output = out
                                call.result_preview = out[:500]
                                if blk.get("isError") or msg.get("isError") or data.get("isError"):
                                    call.is_error = True
                    continue
                call = last_call.get(call_id)
                out = _dsh_extract_tool_result_text(content)
                if call is not None:
                    call.output = out
                    call.result_preview = out[:500]
                    if msg.get("isError") or data.get("isError"):
                        call.is_error = True
            continue

        role: str | None = None
        blocks: Any = None
        model_name = ""
        usage: UsageStats | None = None
        if rtype == "user/message":
            role, blocks = "user", data.get("content")
        elif rtype == "assistant/message":
            msg = data.get("message") or {}
            if isinstance(msg, dict):
                role = msg.get("role")
                blocks = msg.get("content")
                source = msg.get("source") or {}
                if isinstance(source, dict):
                    model_name = str(source.get("model") or "")
                model_name = model_name or current_model
                raw_u = data.get("usage") or msg.get("usage")
                if raw_u is not None:
                    usage = parse_usage_dict(raw_u)
        else:
            continue

        if role not in ("user", "assistant"):
            continue

        texts: list[str] = []
        reasoning: list[str] = []
        tools: list[ToolCall] = []
        if isinstance(blocks, str):
            texts.append(blocks)
        elif isinstance(blocks, list):
            for block in blocks:
                if not isinstance(block, dict):
                    continue
                btype = block.get("type")
                if btype == "text" and isinstance(block.get("text"), str):
                    texts.append(block["text"])
                elif btype == "reasoning" and isinstance(block.get("text"), str):
                    reasoning.append(block["text"])
                elif btype == "tool-call":
                    args = block.get("arguments")
                    if isinstance(args, str):
                        try:
                            args = orjson.loads(args)
                        except orjson.JSONDecodeError:
                            pass
                    cid = str(block.get("id") or "")
                    call = ToolCall(
                        name=str(block.get("name") or ""),
                        input_summary=summarize_input(args),
                        input=args,
                        call_id=cid,
                    )
                    tools.append(call)
                    if cid:
                        last_call[cid] = call

        record = MessageRecord(
            agent="dsh",
            session_id=session_meta.session_id,
            ts_ms=ts or session_meta.first_ts,
            role=role,
            text="\n".join(t for t in texts if t),
            reasoning="\n".join(r for r in reasoning if r),
            tools=tools,
            locator={"kind": "jsonl_zst", "path": session_meta.file_path, "line": line_no},
            subagent=session_meta.subagent,
            cwd=session_meta.cwd,
            model=model_name,
            usage=usage,
        )
        pending.append((record, rec, line_no))

    messages: list[MessageRecord] = []
    raw_refs: list[dict[str, Any]] = []
    extras: list[dict[str, Any]] = []
    for rec, raw_obj, lno in pending:
        messages.append(rec)
        raw_refs.append({"member": "raw/transcripts.tar.zst", "entry": rel_entry, "line": lno})
        extra: dict[str, Any] = {}
        if raw_obj.get("seq") is not None:
            extra["seq"] = raw_obj["seq"]
        extras.append(extra)
    return messages, raw_refs, extras


@register_archiver
class DshArchiver(AgentArchiver):
    agent = "dsh"

    def _root(self, cfg: Config) -> Path | None:
        p = cfg.provider_path("dsh")
        return p if p is not None and p.is_dir() else None

    def _sqlite_backend_reason(self, root: Path, session_ids: list[str] | None = None) -> str:
        seg_dir = root / "sessions" / ".segments"
        if (seg_dir / "sessions.sqlite").exists():
            return "dsh SQLite persistence backend (.segments/sessions.sqlite) detected; refusing direct directory mutation"
        if seg_dir.is_dir() and session_ids:
            for sid in session_ids:
                h = hashlib.sha256(sid.encode("utf-8")).hexdigest()
                if (seg_dir / f"{h}.json").exists():
                    return f"dsh .segments marker present for {sid}"
        return ""

    def _search_cache_has_live_writers(self, root: Path) -> bool:
        sc_dir = root / "cache" / "session-search"
        if not sc_dir.is_dir():
            return False
        for db in sc_dir.glob("*.sqlite"):
            try:
                conn = open_sqlite_readonly(db)
                try:
                    if sqlite_table_exists(conn, "writers"):
                        for row in conn.execute("SELECT pid FROM writers").fetchall():
                            if isinstance(row[0], int) and pid_is_alive(row[0]):
                                return True
                finally:
                    conn.close()
            except sqlite3.Error:
                continue
        return False

    def _archived_id_set(self, root: Path) -> set[str]:
        archived: set[str] = set()
        ws = root / "storages" / "workspace.json"
        if ws.is_file():
            try:
                doc = json.loads(ws.read_text(encoding="utf-8"))
                g = doc.get("global") if isinstance(doc, dict) else None
                if isinstance(g, dict) and isinstance(g.get("archivedSessionIds"), list):
                    for sid in g["archivedSessionIds"]:
                        if isinstance(sid, str):
                            archived.add(sid)
            except (OSError, ValueError):
                pass
        ledger = root / "dsh-session-archive" / "archive-ledger.json"
        if ledger.is_file():
            try:
                doc = json.loads(ledger.read_text(encoding="utf-8"))
                entries = doc.get("entries") if isinstance(doc, dict) else None
                if isinstance(entries, dict):
                    archived.update(str(k) for k in entries.keys())
            except (OSError, ValueError):
                pass
        return archived

    def _find_session_files(self, session_dir: Path) -> list[tuple[int, bool, Path]]:
        """Return ``[(version, is_zstd, path), ...]`` sorted highest version first."""
        found: list[tuple[int, bool, Path]] = []
        for entry in session_dir.iterdir():
            if not entry.is_file():
                continue
            m = _DSH_VER_RE.match(entry.name)
            if not m:
                continue
            ver = int(m.group(1)) if m.group(1) else 0
            is_zstd = bool(m.group(2))
            found.append((ver, is_zstd, entry))
        found.sort(key=lambda t: (t[0], 1 if t[1] else 0), reverse=True)
        return found

    def _bare_uuid(self, session_id: str) -> str:
        return session_id.removeprefix("session-")

    def discover_trees_for(
        self,
        cfg: Config,
        options: ArchiveOptions,
        session_ids: set[str] | None = None,
    ) -> list[ArchivePlanItem]:
        return self._discover_trees_impl(cfg, options, session_ids=session_ids)

    def discover_trees(self, cfg: Config, options: ArchiveOptions) -> list[ArchivePlanItem]:
        return self._discover_trees_impl(cfg, options, session_ids=None)

    def _discover_trees_impl(
        self,
        cfg: Config,
        options: ArchiveOptions,
        *,
        session_ids: set[str] | None,
    ) -> list[ArchivePlanItem]:
        root = self._root(cfg)
        if root is None:
            return []
        sessions_root = root / "sessions"
        if not sessions_root.is_dir():
            return []

        archived_ids = self._archived_id_set(root)
        # Step 1: discover every session directory across ALL sessions/*/
        nodes: dict[str, dict[str, Any]] = {}
        alias_to_key: dict[str, str] = {}

        for proj_dir in sorted(sessions_root.iterdir()):
            if not proj_dir.is_dir() or proj_dir.name == ".segments" or proj_dir.is_symlink():
                continue
            for sess_dir in sorted(proj_dir.iterdir()):
                if not sess_dir.is_dir() or "~deleting-" in sess_dir.name or sess_dir.is_symlink():
                    continue
                sfiles = self._find_session_files(sess_dir)
                if not sfiles:
                    continue
                auth_ver, auth_zstd, auth_path = sfiles[0]
                hdr = _dsh_read_header(auth_path)
                dir_id = sess_dir.name
                hdr_id = str(hdr.get("id") or "")
                parent_raw = str(
                    hdr.get("parentSession") or hdr.get("parentId") or hdr.get("parentSessionId") or ""
                )
                origin = str(hdr.get("origin") or "")
                is_sub = origin == "subagent" or (not dir_id.startswith("session-") and bool(parent_raw))
                cwd = str(hdr.get("cwd") or "")
                created_at = int(hdr.get("createdAt") or 0)
                try:
                    mtime_ms = int(auth_path.stat().st_mtime * 1000)
                except OSError:
                    mtime_ms = 0

                # Check projcache for title / timestamps
                title = ""
                bare = self._bare_uuid(hdr_id or dir_id)
                pc_file = root / "storages" / "session_projcache" / "sessions" / f"{bare}.json"
                if pc_file.is_file():
                    try:
                        pc = orjson.loads(pc_file.read_bytes())
                        if isinstance(pc, dict) and isinstance(pc.get("title"), str):
                            title = pc["title"]
                    except (OSError, orjson.JSONDecodeError):
                        pass

                nodes[dir_id] = {
                    "dir_id": dir_id,
                    "hdr_id": hdr_id,
                    "bare_id": bare,
                    "proj_slug": proj_dir.name,
                    "sess_dir": sess_dir,
                    "auth_path": auth_path,
                    "auth_ver": auth_ver,
                    "auth_zstd": auth_zstd,
                    "all_files": [t[2] for t in sfiles],
                    "parent_raw": parent_raw,
                    "is_sub": is_sub,
                    "cwd": cwd,
                    "title": title,
                    "first_ts": created_at or mtime_ms,
                    "last_ts": max(created_at, mtime_ms),
                    "projcache": pc_file if pc_file.is_file() else None,
                }
                alias_to_key[dir_id] = dir_id
                if hdr_id:
                    alias_to_key.setdefault(hdr_id, dir_id)
                    alias_to_key.setdefault(f"session-{hdr_id}", dir_id)
                alias_to_key.setdefault(bare, dir_id)

        # Step 2: build parent -> children graph across ALL projects
        children: dict[str, list[str]] = {k: [] for k in nodes}
        resolved_parent: dict[str, str | None] = {}
        for key, info in nodes.items():
            p_raw = info["parent_raw"]
            pkey = alias_to_key.get(p_raw) if p_raw else None
            if pkey == key:
                pkey = None
            resolved_parent[key] = pkey
            if pkey is not None:
                children[pkey].append(key)

        roots = [k for k, p in resolved_parent.items() if p is None]
        # Handle any cycles defensively
        visited_global: set[str] = set()
        items: list[ArchivePlanItem] = []

        def _build_family(root_key: str) -> None:
            # BFS from root_key
            order: list[str] = []
            queue = [root_key]
            seen_local: set[str] = set()
            while queue:
                cur = queue.pop(0)
                if cur in seen_local:
                    continue
                seen_local.add(cur)
                visited_global.add(cur)
                order.append(cur)
                for ch in sorted(children.get(cur, [])):
                    if ch not in seen_local:
                        queue.append(ch)

            if session_ids is not None:
                matched_any = any(
                    k in session_ids
                    or nodes[k]["hdr_id"] in session_ids
                    or nodes[k]["bare_id"] in session_ids
                    for k in order
                )
                if not matched_any:
                    return

            rinfo = nodes[root_key]
            orphan_sub = bool(rinfo["is_sub"] and rinfo["parent_raw"])
            est = 0
            fps: dict[str, tuple[int, int]] = {}
            first_ts = rinfo["first_ts"]
            last_ts = rinfo["last_ts"]
            members_meta: list[dict[str, Any]] = []
            native_arch = False

            for k in order:
                n = nodes[k]
                if n["dir_id"] in archived_ids or n["bare_id"] in archived_ids or n["hdr_id"] in archived_ids:
                    native_arch = True
                if n["first_ts"] and (not first_ts or n["first_ts"] < first_ts):
                    first_ts = n["first_ts"]
                if n["last_ts"] > last_ts:
                    last_ts = n["last_ts"]
                est += dir_size_bytes(n["sess_dir"])
                if n["projcache"] is not None:
                    est += dir_size_bytes(n["projcache"])
                for f in n["all_files"]:
                    fp = path_fingerprint(f)
                    if fp is not None:
                        fps[str(f)] = fp
                members_meta.append(
                    {
                        "dir_id": n["dir_id"],
                        "hdr_id": n["hdr_id"],
                        "bare_id": n["bare_id"],
                        "proj_slug": n["proj_slug"],
                        "sess_dir": str(n["sess_dir"]),
                        "auth_path": str(n["auth_path"]),
                        "auth_ver": n["auth_ver"],
                        "auth_zstd": n["auth_zstd"],
                        "all_files": [str(f) for f in n["all_files"]],
                        "parent_session_id": resolved_parent.get(k) or n["parent_raw"],
                        "is_sub": k != root_key or orphan_sub,
                        "cwd": n["cwd"],
                        "title": n["title"],
                        "first_ts": n["first_ts"],
                        "last_ts": n["last_ts"],
                        "projcache": str(n["projcache"]) if n["projcache"] else "",
                    }
                )

            items.append(
                ArchivePlanItem(
                    agent=self.agent,
                    root_session_id=root_key,
                    session_ids=order,
                    title=rinfo["title"],
                    cwd=rinfo["cwd"],
                    first_ts=first_ts,
                    last_ts=last_ts,
                    estimated_bytes=est,
                    native_archived=native_arch,
                    orphan_subagent=orphan_sub,
                    source_fingerprints=fps,
                    meta={"root": str(root), "members": members_meta},
                )
            )

        for rk in sorted(roots):
            _build_family(rk)
        for k in sorted(nodes):
            if k not in visited_global:
                _build_family(k)
        return items

    def check_active(self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions) -> str:
        root = self._root(cfg)
        if root is None:
            return ""
        sql_reason = self._sqlite_backend_reason(root, item.session_ids)
        if sql_reason:
            return sql_reason

        # Acquire non-blocking flock across ENTIRE connected family
        acquired: list[Any] = []
        watch_files: list[Path] = []
        try:
            for m in item.meta.get("members", []):
                sdir = Path(m["sess_dir"])
                lock_file = sdir / "session.lock"
                if lock_file.exists():
                    fh = try_acquire_flock(lock_file, create=False)
                    if fh is None and lock_file.exists():
                        return f"dsh session.lock held for {m['dir_id']}"
                    if fh is not None:
                        acquired.append(fh)
                watch_files.extend(Path(p) for p in m.get("all_files", []))
        finally:
            for fh in acquired:
                release_flock(fh)

        if is_recent_mtime(max_mtime_ns(watch_files), options.active_grace_seconds):
            return f"dsh session modified within {options.active_grace_seconds}s grace window"
        return ""

    def _collect_referenced_attachments(
        self, root: Path, raw_jsonl_blobs: list[bytes]
    ) -> list[tuple[Path, str, str]]:
        """Find all ``attachments/v1/{objects,file-objects,files}/`` blobs referenced in JSONL."""
        att_root = root / "attachments" / "v1"
        if not att_root.is_dir():
            return []
        hashes: set[str] = set()
        for blob in raw_jsonl_blobs:
            text = blob.decode("utf-8", errors="ignore")
            for h in _SHA256_HEX_RE.findall(text):
                hashes.add(h)
        out: list[tuple[Path, str, str]] = []
        seen: set[str] = set()
        for h in sorted(hashes):
            prefix = h[:2]
            obj_p = att_root / "objects" / prefix / h
            if obj_p.is_file() and not obj_p.is_symlink():
                rel = f"attachments/v1/objects/{prefix}/{h}"
                if rel not in seen:
                    seen.add(rel)
                    out.append((obj_p, rel, "media"))
            fobj_p = att_root / "file-objects" / prefix / h
            if fobj_p.is_file() and not fobj_p.is_symlink():
                rel = f"attachments/v1/file-objects/{prefix}/{h}"
                if rel not in seen:
                    seen.add(rel)
                    out.append((fobj_p, rel, "media"))
            files_dir = att_root / "files" / prefix / h
            if files_dir.is_dir() and not files_dir.is_symlink():
                for f in sorted(files_dir.iterdir()):
                    if f.is_file() and not f.is_symlink():
                        rel = f"attachments/v1/files/{prefix}/{h}/{f.name}"
                        if rel not in seen:
                            seen.add(rel)
                            out.append((f, rel, "media"))
        return out

    def collect_tree(
        self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions
    ) -> tuple[list[CanonicalSessionInput], list[RawEntry], dict[str, Any]]:
        root = self._root(cfg)
        if root is None:
            raise ArchiveError("dsh root directory not found")

        canonical_sessions: list[CanonicalSessionInput] = []
        raw_entries: list[RawEntry] = []
        seen_rel: set[str] = set()
        all_jsonl_blobs: list[bytes] = []
        unwrapped_map: dict[str, str] = {}
        family_id_aliases: set[str] = set()

        def _add(entry: RawEntry | None) -> None:
            if entry is None or entry.relpath in seen_rel:
                return
            seen_rel.add(entry.relpath)
            raw_entries.append(entry)

        for m in item.meta.get("members", []):
            dir_id = str(m["dir_id"])
            hdr_id = str(m["hdr_id"])
            bare_id = str(m["bare_id"])
            proj_slug = str(m["proj_slug"])
            auth_path = Path(m["auth_path"])
            family_id_aliases.update(x for x in (dir_id, hdr_id, bare_id) if x)

            auth_raw_jsonl = b""
            auth_unwrapped_rel = ""

            for f_str in m.get("all_files", []):
                fpath = Path(f_str)
                if not fpath.is_file():
                    continue
                was_zstd = fpath.suffix == ".zstd"
                raw_bytes = _dsh_decompress_bytes(fpath) if was_zstd else fpath.read_bytes()
                all_jsonl_blobs.append(raw_bytes)
                unwrapped_name = fpath.name.removesuffix(".zstd") if was_zstd else fpath.name
                rel = f"sessions/{proj_slug}/{dir_id}/{unwrapped_name}"
                orig_sha = bytes_sha256(raw_bytes)
                if was_zstd:
                    unwrapped_map[rel] = f"sessions/{proj_slug}/{dir_id}/{fpath.name}"
                _add(
                    RawEntry(
                        relpath=rel,
                        data=raw_bytes,
                        category="transcript",
                        codec_unwrapped="zstd" if was_zstd else "",
                        original_sha256=orig_sha,
                        mtime_ns=int(fpath.stat().st_mtime_ns),
                        extra={"original_filename": fpath.name, "session_id": dir_id},
                    )
                )
                if fpath == auth_path:
                    auth_raw_jsonl = raw_bytes
                    auth_unwrapped_rel = rel

            # Parse canonical messages from authoritative transcript
            smeta = SessionMeta(
                agent=self.agent,
                session_id=dir_id,
                title=str(m.get("title") or ""),
                cwd=str(m.get("cwd") or ""),
                file_path=str(auth_path),
                first_ts=int(m.get("first_ts") or 0),
                last_ts=int(m.get("last_ts") or 0),
                subagent=bool(m.get("is_sub")),
                parent_session_id=str(m.get("parent_session_id") or ""),
                sources=[str(auth_path)],
            )
            msgs, rrefs, extras = _parse_dsh_raw_jsonl(
                auth_raw_jsonl, session_meta=smeta, rel_entry=auth_unwrapped_rel
            )
            canonical_sessions.append(
                CanonicalSessionInput(
                    meta=smeta,
                    messages=msgs,
                    raw_refs=rrefs,
                    extra_per_msg=extras,
                    subagent_kind="subagent" if smeta.subagent else "",
                )
            )

            # Projcache entry
            pc_str = str(m.get("projcache") or "")
            if pc_str and Path(pc_str).is_file():
                _add(
                    collect_file_entry(
                        Path(pc_str),
                        f"storages/session_projcache/sessions/{bare_id}.json",
                        category="transcript",
                    )
                )

        # Referenced content-addressed attachments/v1/*
        for att_path, att_rel, att_cat in self._collect_referenced_attachments(root, all_jsonl_blobs):
            _add(collect_file_entry(att_path, att_rel, category=att_cat))

        # Workspace.json & archive-ledger.json & vision_toolkit_evidence.json slices
        ws_file = root / "storages" / "workspace.json"
        if ws_file.is_file():
            try:
                ws_doc = json.loads(ws_file.read_text(encoding="utf-8"))
                g = ws_doc.get("global") if isinstance(ws_doc, dict) else {}
                ws_slice: dict[str, Any] = {}
                if isinstance(g, dict):
                    for key in ("archivedSessionIds", "pinnedSessionIds"):
                        vals = [x for x in (g.get(key) or []) if x in family_id_aliases]
                        if vals:
                            ws_slice[key] = vals
                if ws_slice:
                    _add(
                        RawEntry(
                            relpath="slices/workspace.json",
                            data=json.dumps(ws_slice, ensure_ascii=False, indent=2).encode("utf-8"),
                            category="transcript",
                        )
                    )
            except (OSError, ValueError):
                pass

        al_file = root / "dsh-session-archive" / "archive-ledger.json"
        if al_file.is_file():
            try:
                al_doc = json.loads(al_file.read_text(encoding="utf-8"))
                entries = al_doc.get("entries") if isinstance(al_doc, dict) else {}
                if isinstance(entries, dict):
                    sub_al = {k: v for k, v in entries.items() if k in family_id_aliases}
                    if sub_al:
                        _add(
                            RawEntry(
                                relpath="slices/archive-ledger.json",
                                data=json.dumps(sub_al, ensure_ascii=False, indent=2).encode("utf-8"),
                                category="transcript",
                            )
                        )
            except (OSError, ValueError):
                pass

        vis_file = root / "storages" / "vision_toolkit_evidence.json"
        if vis_file.is_file():
            try:
                vdoc = json.loads(vis_file.read_text(encoding="utf-8"))
                if isinstance(vdoc, list):
                    matched = [
                        r for r in vdoc if isinstance(r, dict) and r.get("sessionId") in family_id_aliases
                    ]
                    if matched:
                        _add(
                            RawEntry(
                                relpath="slices/vision_toolkit_evidence.json",
                                data=json.dumps(matched, ensure_ascii=False, indent=2).encode("utf-8"),
                                category="sidecar",
                            )
                        )
            except (OSError, ValueError):
                pass

        meta_info = {
            "excluded_redundant": ["backups/upgrade-*", "cache/session-search/*"],
            "native_archived": item.native_archived,
            "orphan_subagent": item.orphan_subagent,
            "include_native_db": False,
            "restorable": True,
            "restore_spec": {
                "agent": self.agent,
                "root_session_id": item.root_session_id,
                "unwrapped_zstd_map": unwrapped_map,
                "source_root": str(root),
            },
        }
        return canonical_sessions, raw_entries, meta_info

    def purge_trees(
        self, items: list[ArchivePlanItem], cfg: Config, options: ArchiveOptions
    ) -> dict[str, Any]:
        root = self._root(cfg)
        if root is None:
            return {"purged_root_ids": [], "skipped": []}

        # Global SQLite persistence backend refusal
        sql_reason = self._sqlite_backend_reason(root)
        if sql_reason:
            raise ArchiveActiveSessionError(sql_reason)

        purged_roots: list[str] = []
        skipped: list[dict[str, Any]] = []
        all_purged_aliases: set[str] = set()

        for item in items:
            members = item.meta.get("members", [])
            sql_m = self._sqlite_backend_reason(root, item.session_ids)
            if sql_m:
                skipped.append({"root_session_id": item.root_session_id, "reason": sql_m})
                continue

            # Acquire exclusive non-blocking flock on EVERY member BEFORE mutating ANY member!
            lock_handles: list[tuple[Path, Any]] = []
            lock_failed_reason = ""
            for m in members:
                sdir = Path(m["sess_dir"])
                if not sdir.is_dir():
                    continue
                lock_file = sdir / "session.lock"
                fh = try_acquire_flock(lock_file, create=True)
                if fh is None:
                    lock_failed_reason = f"dsh session.lock held for {m['dir_id']}"
                    break
                lock_handles.append((sdir, fh))

            if lock_failed_reason:
                for _sdir, fh in lock_handles:
                    release_flock(fh)
                skipped.append({"root_session_id": item.root_session_id, "reason": lock_failed_reason})
                continue

            # Atomic two-step deletion: rename to ~deleting-<12hex> while holding flock -> unlock -> rmtree
            deleting_dirs: list[Path] = []
            try:
                for sdir, fh in lock_handles:
                    del_dir = sdir.with_name(f"{sdir.name}~deleting-{uuid.uuid4().hex[:12]}")
                    try:
                        os.rename(sdir, del_dir)
                        deleting_dirs.append(del_dir)
                    finally:
                        release_flock(fh)
            except OSError as exc:
                for _sdir, fh in lock_handles:
                    release_flock(fh)
                skipped.append({"root_session_id": item.root_session_id, "reason": str(exc)})
                continue

            for ddir in deleting_dirs:
                safe_rmtree(ddir)

            for m in members:
                bare = str(m["bare_id"])
                pc = root / "storages" / "session_projcache" / "sessions" / f"{bare}.json"
                safe_unlink(pc)
                all_purged_aliases.update(
                    x for x in (m.get("dir_id"), m.get("hdr_id"), bare) if x
                )

            purged_roots.append(item.root_session_id)

        # Offline cleanup of workspace.json & archive-ledger.json (never touch shared attachments/v1/!)
        if all_purged_aliases and not self._search_cache_has_live_writers(root):
            ws_file = root / "storages" / "workspace.json"
            if ws_file.is_file():
                try:
                    ws_doc = json.loads(ws_file.read_text(encoding="utf-8"))
                    changed = False
                    g = ws_doc.get("global") if isinstance(ws_doc, dict) else None
                    if isinstance(g, dict):
                        for key in ("archivedSessionIds", "pinnedSessionIds"):
                            if isinstance(g.get(key), list):
                                nl = [x for x in g[key] if x not in all_purged_aliases]
                                if len(nl) != len(g[key]):
                                    g[key] = nl
                                    changed = True
                    tables = ws_doc.get("tables") if isinstance(ws_doc, dict) else None
                    if isinstance(tables, dict) and isinstance(tables.get("workspaces"), dict):
                        for wobj in tables["workspaces"].values():
                            if isinstance(wobj, dict) and isinstance(wobj.get("sessionIds"), list):
                                nl = [x for x in wobj["sessionIds"] if x not in all_purged_aliases]
                                if len(nl) != len(wobj["sessionIds"]):
                                    wobj["sessionIds"] = nl
                                    changed = True
                    if changed:
                        atomic_write_bytes(
                            ws_file, json.dumps(ws_doc, ensure_ascii=False, indent=2).encode("utf-8")
                        )
                except (OSError, ValueError):
                    pass

            al_file = root / "dsh-session-archive" / "archive-ledger.json"
            if al_file.is_file():
                try:
                    al_doc = json.loads(al_file.read_text(encoding="utf-8"))
                    entries = al_doc.get("entries") if isinstance(al_doc, dict) else None
                    if isinstance(entries, dict):
                        changed = False
                        for aid in list(entries.keys()):
                            if aid in all_purged_aliases:
                                del entries[aid]
                                changed = True
                        if changed:
                            atomic_write_bytes(
                                al_file,
                                json.dumps(al_doc, ensure_ascii=False, indent=2).encode("utf-8"),
                            )
                except (OSError, ValueError):
                    pass

        return {"purged_root_ids": purged_roots, "skipped": skipped}

    def scan_caches(self, cfg: Config) -> list[CacheAdvisory]:
        root = self._root(cfg)
        if root is None:
            return []
        advisories: list[CacheAdvisory] = []
        backups_dir = root / "backups"
        if backups_dir.is_dir():
            for up in sorted(backups_dir.glob("upgrade-*")):
                if up.is_dir() or up.is_file():
                    sz = dir_size_bytes(up)
                    if sz > 0:
                        advisories.append(
                            CacheAdvisory(
                                id=f"dsh/backups/{up.name}",
                                agent=self.agent,
                                path=up,
                                bytes=sz,
                                description=f"dsh upgrade backup snapshot ({up.name})",
                                safe_when_offline=True,
                            )
                        )
        sc = root / "cache" / "session-search"
        if sc.is_dir():
            sz = dir_size_bytes(sc)
            if sz > 0:
                advisories.append(
                    CacheAdvisory(
                        id="dsh/cache/session-search",
                        agent=self.agent,
                        path=sc,
                        bytes=sz,
                        description="dsh rebuildable SQLite FTS session search cache",
                        safe_when_offline=True,
                    )
                )
        return advisories

    def check_cache_safe(self, advisory: CacheAdvisory, cfg: Config) -> str:
        root = self._root(cfg)
        if root is None:
            return ""
        if advisory.id == "dsh/cache/session-search" and self._search_cache_has_live_writers(root):
            return "dsh session-search cache has active writer process"
        return ""

    def restore_bundle(
        self,
        manifest: dict[str, Any],
        raw_dir: Path,
        cfg: Config,
        *,
        target_root: Path | None = None,
        force: bool = False,
    ) -> dict[str, Any]:
        dest = target_root or cfg.provider_path("dsh")
        if dest is None:
            raise ArchiveError("no target root for dsh restore")
        dest.mkdir(parents=True, exist_ok=True)
        restored: list[str] = []

        # Read unwrap mapping from raw/manifest.json if present
        unwrapped_map: dict[str, str] = {}
        rm = load_extracted_raw_manifest(raw_dir)
        rs = rm.get("restore_spec") or {}
        if isinstance(rs, dict) and isinstance(rs.get("unwrapped_zstd_map"), dict):
            unwrapped_map = {str(k): str(v) for k, v in rs["unwrapped_zstd_map"].items()}
        for entry in rm.get("entries") or rm.get("files") or []:
            if isinstance(entry, dict) and entry.get("codec_unwrapped") == "zstd":
                rel = str(entry.get("relpath") or "")
                if rel and rel not in unwrapped_map:
                    orig_fn = (entry.get("extra") or {}).get("original_filename")
                    if orig_fn:
                        unwrapped_map[rel] = str(Path(rel).with_name(str(orig_fn)).as_posix())
                    else:
                        unwrapped_map[rel] = rel + ".zstd"

        cctx = zstandard.ZstdCompressor(level=6, write_content_size=True, write_checksum=True)
        for rel, src_path in iter_extracted_files(raw_dir):
            if rel.startswith("slices/"):
                continue
            if rel in unwrapped_map or (
                rel.startswith("sessions/") and rel.endswith(".jsonl")
            ):
                # Re-compress unwrapped JSONL back to .v4.jsonl.zstd (or original .zstd filename)
                if rel in unwrapped_map:
                    target_rel = unwrapped_map[rel]
                elif rel.endswith("/session.jsonl"):
                    target_rel = rel.removesuffix("session.jsonl") + "session.v4.jsonl.zstd"
                else:
                    target_rel = rel + ".zstd"
                dst = dest / target_rel
                if dst.exists() and not force:
                    raise ArchiveError(f"restore target already exists: {dst}")
                dst.parent.mkdir(parents=True, exist_ok=True)
                compressed = cctx.compress(src_path.read_bytes())
                atomic_write_bytes(dst, compressed)
                restored.append(str(dst))
                continue

            dst = dest / rel
            if rel.startswith("attachments/v1/") and dst.exists() and not force:
                continue
            copy_restored_file(src_path, dst, force=force)
            restored.append(str(dst))

        return {"restored_paths": restored, "target_root": str(dest)}
