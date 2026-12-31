"""Lossless archivers for IDE & complex-store agents: Antigravity and Copilot (VS Code Chat + CLI).

Antigravity highlights:
- Dual-root discovery & unification across ``antigravity`` and ``antigravity-cli``
- Deduplication of shared ``.db`` files & unification of split ``.db`` / ``brain/``
- BFS over ``parent_conversation_id``
- Canonical hydration of truncated ``~10 KB`` tool outputs from ``.system_generated/steps/<n>/output.txt``
- Excludes 100% redundant ``logs/chunks/*`` & ``transcript.jsonl``
- ``include_antigravity_db`` defaults to ``False``; when ``True``, copies ``.db`` via
  SQLite online ``Connection.backup()`` (cleanly merging ``-wal``!)
- Active guards: ``presence/<id>.lock`` (flock/open-FD), ``conversation_summaries.db``
  ``status == 'CASCADE_RUN_STATUS_IDLE'`` & ``not_fully_idle == 0``, mtime grace
- Online purge via ``$ANTIGRAVITY_LS_ADDRESS`` HTTP POST fallback to dual-root offline purge

Copilot highlights:
- Handles BOTH VS Code Copilot Chat (including ``code-server`` & ``meta.json``) and Copilot CLI
- Enriches canonical tool outputs from ``request.result.metadata.toolCallResults`` & resolved model
- Guards: ``workspaceStorage/<hash>/vscode.lock`` (refuses ``state.vscdb`` mutation!) & CLI ``ide/*.lock``
- Purge: offline delete + atomic ``state.vscdb`` ``ItemTable`` update (NEVER deletes ``workspace.json``/``meta.json``),
  and CLI FK-ordered ``session-store.db`` delete (children before ``sessions``)
"""
from __future__ import annotations

import json
import os
import re
import sqlite3
import tempfile
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any

import orjson

from ...config import Config, _home, default_provider_paths
from ...model import MessageRecord, SessionMeta, ToolCall, UsageStats
from ...provider.antigravity import (
    _ANNOTATION_TITLE,
    _parse_transcript,
    _read_lines,
    _workspace,
    resolve_step_output_file,
)
from ...provider.base import file_uri_path, parse_iso_ms, parse_usage_dict
from ...provider.copilot import (
    CopilotProvider,
    _chat_records,
    _iter_events,
    _parse_workspace_yaml,
    _vscode_user_dirs,
    _workspace_cwd,
)
from ..errors import ArchiveActiveSessionError, ArchiveError
from ..format import CanonicalSessionInput, RawEntry
from .base import (
    AgentArchiver,
    ArchiveOptions,
    ArchivePlanItem,
    check_open_fds_for_paths,
    collect_dir_entries,
    collect_file_entry,
    copy_restored_file,
    decode_sqlite_value,
    dir_size_bytes,
    encode_sqlite_value,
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
    safe_rmtree,
    safe_unlink,
    sqlite_apply_ddl,
    sqlite_backup_to_file,
    sqlite_dump_ddl,
    sqlite_dump_table_jsonl,
    sqlite_insert_jsonl_rows,
    sqlite_table_columns,
    sqlite_table_exists,
)

_ANNOTATION_ARCHIVED_RE = re.compile(r"(?m)^\s*archived\s*:\s*true\b")
_STEP_OUTPUT_REF_RE = re.compile(
    r"(?:file://[^\s\"'<>]*?)?\.system_generated[/\\]steps[/\\](\d+)[/\\]output\.txt"
)
_SQLITE_MAGIC = b"SQLite format 3\x00"


# ---------------------------------------------------------------------------
# 7. Antigravity Archiver
# ---------------------------------------------------------------------------


def _hydrate_antigravity_step_output(brain_dir: Path | None, output: str) -> tuple[str, str | None]:
    """If *output* references ``.system_generated/steps/<n>/output.txt``, hydrate full text."""
    if brain_dir is None or not output or "output.txt" not in output:
        return output, None
    m = _STEP_OUTPUT_REF_RE.search(output)
    if not m:
        return output, None
    step_num = m.group(1)
    rel_label = f".system_generated/steps/{step_num}/output.txt"
    hydrated = resolve_step_output_file(brain_dir, output)
    if hydrated is not None:
        return hydrated, rel_label
    # Fallback when pointer appears beyond the first 2048 chars (e.g. after ~10 KB head)
    step_file = brain_dir / ".system_generated" / "steps" / step_num / "output.txt"
    try:
        resolved_base = brain_dir.resolve()
        resolved_target = step_file.resolve()
        if not resolved_target.is_relative_to(resolved_base) or not resolved_target.is_file():
            return output, None
        return resolved_target.read_text(encoding="utf-8", errors="replace"), rel_label
    except OSError:
        return output, None


@register_archiver
class AntigravityArchiver(AgentArchiver):
    agent = "antigravity"

    def _roots(self, cfg: Config) -> list[Path]:
        """Return all existing Antigravity roots (uniting ``antigravity`` and ``antigravity-cli``)."""
        primary = cfg.provider_path("antigravity")
        if primary is None:
            return []
        roots: list[Path] = []
        seen: set[str] = set()

        def _add(p: Path) -> None:
            if not p.is_dir():
                return
            try:
                key = str(p.resolve())
            except OSError:
                key = str(p)
            if key not in seen:
                seen.add(key)
                roots.append(p)

        _add(primary)
        # Unite sibling root in the SAME parent directory (works identically in ~/.gemini and tmp_path!)
        if primary.name == "antigravity-cli":
            _add(primary.parent / "antigravity")
        elif primary.name == "antigravity":
            _add(primary.parent / "antigravity-cli")
        return roots

    def _read_summaries_db(
        self, root: Path, cache_dir: Path | None
    ) -> tuple[dict[str, dict[str, Any]], set[str], dict[str, str]] | None:
        """Read ``conversation_summaries``, ``conversations_fts.archived``, and ``conversation_parents``."""
        db = root / "conversation_summaries.db"
        if not db.is_file():
            return None
        wal = db.with_name(db.name + "-wal")
        db_fp = path_fingerprint(db) or (0, 0)
        wal_fp = path_fingerprint(wal) or (0, 0)
        cache_key = (str(db), db_fp[0], db_fp[1], wal_fp[0], wal_fp[1])
        cache = getattr(self, "_summaries_cache", None)
        if cache is not None and cache_key in cache:
            return cache[cache_key]
        try:
            conn = open_sqlite_readonly(db, cache_dir)
        except sqlite3.Error:
            return None
        try:
            summaries: dict[str, dict[str, Any]] = {}
            archived_fts: set[str] = set()
            parents_tbl: dict[str, str] = {}

            if sqlite_table_exists(conn, "conversation_summaries"):
                cols = sqlite_table_columns(conn, "conversation_summaries")
                col_set = set(cols)
                if "conversation_id" in col_set:
                    for row in conn.execute("SELECT * FROM conversation_summaries").fetchall():
                        obj = {col: row[idx] for idx, col in enumerate(cols)}
                        cid = str(obj.get("conversation_id") or "")
                        if cid:
                            summaries[cid] = obj

            if sqlite_table_exists(conn, "conversations_fts"):
                fcols = set(sqlite_table_columns(conn, "conversations_fts"))
                if {"conversation_id", "archived"}.issubset(fcols):
                    try:
                        for row in conn.execute(
                            "SELECT DISTINCT conversation_id FROM conversations_fts WHERE archived = 1"
                        ).fetchall():
                            if row[0]:
                                archived_fts.add(str(row[0]))
                    except sqlite3.Error:
                        pass

            if sqlite_table_exists(conn, "conversation_parents"):
                pcols = set(sqlite_table_columns(conn, "conversation_parents"))
                if {"conversation_id", "parent_id"}.issubset(pcols):
                    for row in conn.execute(
                        "SELECT conversation_id, parent_id FROM conversation_parents"
                    ).fetchall():
                        if row[0] and row[1]:
                            parents_tbl[str(row[0])] = str(row[1])

            res = (summaries, archived_fts, parents_tbl)
            if cache is None:
                cache = {}
                setattr(self, "_summaries_cache", cache)
            cache[cache_key] = res
            return res
        except sqlite3.Error:
            return None
        finally:
            conn.close()

    def _read_annotation(self, pbtxt: Path) -> tuple[str, bool]:
        try:
            text = pbtxt.read_text(encoding="utf-8", errors="replace")
        except OSError:
            return "", False
        title = ""
        m = _ANNOTATION_TITLE.search(text)
        if m:
            try:
                title = str(orjson.loads(f'"{m.group(1)}"'))
            except orjson.JSONDecodeError:
                title = m.group(1)
        archived = bool(_ANNOTATION_ARCHIVED_RE.search(text))
        return title, archived

    def _parse_summary_ts(self, val: Any) -> int:
        if isinstance(val, (int, float)) and not isinstance(val, bool):
            ival = int(val)
            return ival * 1000 if 0 < ival < 10_000_000_000 else ival
        return parse_iso_ms(val)

    def _brain_size_excluding_redundant(self, brain_dir: Path) -> int:
        total = 0
        has_full = (brain_dir / ".system_generated" / "logs" / "transcript_full.jsonl").is_file()
        for r, dirs, files in os.walk(brain_dir, followlinks=False):
            rp = Path(r)
            rel_r = rp.relative_to(brain_dir).as_posix()
            if rel_r == ".system_generated/logs":
                dirs[:] = [d for d in dirs if d != "chunks"]
            for fn in files:
                rel_f = f"{rel_r}/{fn}" if rel_r != "." else fn
                if rel_f.startswith(".system_generated/logs/chunks/"):
                    continue
                if has_full and rel_f == ".system_generated/logs/transcript.jsonl":
                    continue
                try:
                    total += (rp / fn).lstat().st_size
                except OSError:
                    pass
        return total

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
        session_ids: set[str] | None = None,
    ) -> list[ArchivePlanItem]:
        roots = self._roots(cfg)
        if not roots:
            return []

        # Collect unified per-conversation records across ALL roots
        convs: dict[str, dict[str, Any]] = {}
        any_summaries_db = False

        def _slot(cid: str) -> dict[str, Any]:
            return convs.setdefault(
                cid,
                {
                    "id": cid,
                    "brain_dirs": [],
                    "db_files": [],
                    "annotations": [],
                    "locks": [],
                    "summary": None,
                    "title": "",
                    "cwd": "",
                    "parent_id": "",
                    "native_archived": False,
                    "status": "",
                    "not_fully_idle": False,
                    "first_ts": 0,
                    "last_ts": 0,
                },
            )

        for root in roots:
            sum_res = self._read_summaries_db(root, cfg.cache_dir)
            summaries_map: dict[str, dict[str, Any]] = {}
            archived_fts: set[str] = set()
            parents_tbl: dict[str, str] = {}
            if sum_res is not None:
                any_summaries_db = True
                summaries_map, archived_fts, parents_tbl = sum_res
                for cid, srow in summaries_map.items():
                    sl = _slot(cid)
                    if sl["summary"] is None:
                        sl["summary"] = srow
                    if not sl["title"] and srow.get("title"):
                        sl["title"] = str(srow["title"])
                    if not sl["cwd"] and srow.get("workspace_uris"):
                        sl["cwd"] = _workspace(srow["workspace_uris"])
                    if not sl["parent_id"] and srow.get("parent_conversation_id"):
                        sl["parent_id"] = str(srow["parent_conversation_id"])
                    if srow.get("status") and srow["status"] != "CASCADE_RUN_STATUS_IDLE":
                        sl["status"] = str(srow["status"])
                    elif not sl["status"] and srow.get("status"):
                        sl["status"] = str(srow["status"])
                    if srow.get("not_fully_idle"):
                        sl["not_fully_idle"] = True
                    ts_mod = self._parse_summary_ts(srow.get("last_modified_time"))
                    if ts_mod > sl["last_ts"]:
                        sl["last_ts"] = ts_mod
                    if cid in archived_fts:
                        sl["native_archived"] = True
                for cid, pid in parents_tbl.items():
                    if cid in convs or pid in convs:
                        sl = _slot(cid)
                        if not sl["parent_id"]:
                            sl["parent_id"] = pid

            # Scan conversations/*.db
            conv_dir = root / "conversations"
            if conv_dir.is_dir():
                for db_f in sorted(conv_dir.glob("*.db")):
                    if db_f.is_file():
                        sl = _slot(db_f.stem)
                        sl["db_files"].append(db_f)

            # Scan brain/<id>/
            brain_root = root / "brain"
            if brain_root.is_dir():
                for bdir in sorted(brain_root.iterdir()):
                    if not bdir.is_dir() or bdir.is_symlink():
                        continue
                    cid = bdir.name
                    logs = bdir / ".system_generated" / "logs"
                    has_tr = (logs / "transcript_full.jsonl").is_file() or (
                        logs / "transcript.jsonl"
                    ).is_file()
                    has_db = (root / "conversations" / f"{cid}.db").is_file()
                    in_sum = cid in summaries_map
                    # Skip empty/temp non-conversation dirs (e.g. tempmediaStorage)
                    if not (has_tr or has_db or in_sum):
                        continue
                    sl = _slot(cid)
                    sl["brain_dirs"].append(bdir)

            # Scan annotations/*.pbtxt & presence/*.lock for known convs
            ann_dir = root / "annotations"
            if ann_dir.is_dir():
                for cid, sl in convs.items():
                    af = ann_dir / f"{cid}.pbtxt"
                    if af.is_file():
                        sl["annotations"].append(af)
                        atitle, aarch = self._read_annotation(af)
                        if atitle and not sl["title"]:
                            sl["title"] = atitle
                        if aarch:
                            sl["native_archived"] = True

            pres_dir = root / "presence"
            if pres_dir.is_dir():
                for cid, sl in convs.items():
                    lf = pres_dir / f"{cid}.lock"
                    if lf.exists():
                        sl["locks"].append(lf)

        # Keep conversations that have at least a transcript, a .db, or a summary row
        live_convs: dict[str, dict[str, Any]] = {}
        for cid, sl in convs.items():
            # Deduplicate paths and pick authoritative brain + db
            sl["brain_dirs"] = list(dict.fromkeys(sl["brain_dirs"]))
            sl["db_files"] = list(dict.fromkeys(sl["db_files"]))
            sl["annotations"] = list(dict.fromkeys(sl["annotations"]))
            sl["locks"] = list(dict.fromkeys(sl["locks"]))

            # Filter out orphan brain dirs cleaned by `agy conversations clean` when summaries DB is valid
            if any_summaries_db and not sl["db_files"] and sl["summary"] is None:
                continue

            live_convs[cid] = sl

        # Build parent -> children graph (BFS over parent_conversation_id)
        children_map: dict[str, set[str]] = {cid: set() for cid in live_convs}
        child_set: set[str] = set()
        for cid, sl in live_convs.items():
            pid = sl["parent_id"]
            if pid and pid in live_convs and pid != cid:
                children_map[pid].add(cid)
                child_set.add(cid)

        root_ids = [cid for cid in sorted(live_convs) if cid not in child_set]

        # Resolve tree membership first so single-session lookups skip I/O on unrelated trees
        selected_trees: list[tuple[str, list[str]]] = []
        for root_id in root_ids:
            tree_ids: list[str] = []
            queue = [root_id]
            seen: set[str] = set()
            while queue:
                cur = queue.pop(0)
                if cur in seen:
                    continue
                seen.add(cur)
                tree_ids.append(cur)
                for ch in sorted(children_map.get(cur, ())):
                    if ch not in seen:
                        queue.append(ch)
            if session_ids is not None:
                if root_id not in session_ids and not any(cid in session_ids for cid in tree_ids):
                    continue
            selected_trees.append((root_id, tree_ids))

        # Populate transcript metadata only for conversations inside selected trees
        for _root_id, tree_ids in selected_trees:
            for cid in tree_ids:
                sl = live_convs[cid]
                auth_tr: Path | None = None
                best_tr_mt = -1
                for bdir in sl["brain_dirs"]:
                    logs = bdir / ".system_generated" / "logs"
                    for name in ("transcript_full.jsonl", "transcript.jsonl"):
                        cand = logs / name
                        if cand.is_file():
                            try:
                                mt = cand.stat().st_mtime_ns
                            except OSError:
                                mt = 0
                            if mt > best_tr_mt:
                                best_tr_mt = mt
                                auth_tr = cand
                            break
                sl["auth_transcript"] = auth_tr
                if auth_tr is not None:
                    try:
                        with open(auth_tr, "rb") as fh:
                            first_ln = fh.readline()
                        if first_ln:
                            rec0 = orjson.loads(first_ln.removeprefix(b"\xef\xbb\xbf"))
                            if isinstance(rec0, dict):
                                ts0 = parse_iso_ms(rec0.get("created_at"))
                                if ts0:
                                    sl["first_ts"] = ts0
                        mt_ms = int(auth_tr.stat().st_mtime * 1000)
                        if not sl["first_ts"]:
                            sl["first_ts"] = mt_ms
                        if mt_ms > sl["last_ts"]:
                            sl["last_ts"] = mt_ms
                    except (OSError, orjson.JSONDecodeError):
                        pass
                if not sl["last_ts"] and sl["db_files"]:
                    mt_ns = max_mtime_ns(sl["db_files"])
                    if mt_ns:
                        sl["last_ts"] = mt_ns // 1_000_000
                        sl["first_ts"] = sl["first_ts"] or sl["last_ts"]
                if not sl["first_ts"]:
                    sl["first_ts"] = sl["last_ts"]

        items: list[ArchivePlanItem] = []

        for root_id, tree_ids in selected_trees:

            rsl = live_convs[root_id]
            orphan_sub = bool(rsl["parent_id"]) and rsl["parent_id"] not in live_convs
            first_ts = rsl["first_ts"]
            last_ts = rsl["last_ts"]
            native_arch = bool(rsl["native_archived"])
            est_bytes = 0
            fps: dict[str, tuple[int, int]] = {}
            convs_meta: dict[str, dict[str, Any]] = {}

            for cid in tree_ids:
                sl = live_convs[cid]
                if sl["native_archived"]:
                    native_arch = True
                if sl["first_ts"] and (not first_ts or sl["first_ts"] < first_ts):
                    first_ts = sl["first_ts"]
                if sl["last_ts"] > last_ts:
                    last_ts = sl["last_ts"]

                # Dedupe shared DBs: pick single authoritative DB for size & archive
                auth_db: Path | None = None
                if sl["db_files"]:
                    auth_db = max(
                        sl["db_files"],
                        key=lambda p: (
                            p.stat().st_mtime_ns if p.is_file() else 0,
                            p.stat().st_size if p.is_file() else 0,
                        ),
                    )
                    if options.include_antigravity_db and auth_db.is_file():
                        est_bytes += auth_db.stat().st_size
                        wal = auth_db.with_name(auth_db.name + "-wal")
                        if wal.is_file():
                            est_bytes += wal.stat().st_size
                    for dbf in sl["db_files"]:
                        fp = path_fingerprint(dbf)
                        if fp is not None:
                            fps[str(dbf)] = fp
                        wal = dbf.with_name(dbf.name + "-wal")
                        wfp = path_fingerprint(wal)
                        if wfp is not None:
                            fps[str(wal)] = wfp

                # Pick primary brain dir (with newest transcript), estimate excluding chunks/
                auth_brain: Path | None = None
                if sl["auth_transcript"] is not None:
                    auth_brain = sl["auth_transcript"].parent.parent.parent
                elif sl["brain_dirs"]:
                    auth_brain = sl["brain_dirs"][0]
                if auth_brain is not None:
                    est_bytes += self._brain_size_excluding_redundant(auth_brain)
                if sl["auth_transcript"] is not None:
                    fp = path_fingerprint(sl["auth_transcript"])
                    if fp is not None:
                        fps[str(sl["auth_transcript"])] = fp
                for af in sl["annotations"]:
                    est_bytes += dir_size_bytes(af)

                convs_meta[cid] = {
                    "id": cid,
                    "title": sl["title"],
                    "cwd": sl["cwd"],
                    "parent_id": sl["parent_id"],
                    "first_ts": sl["first_ts"],
                    "last_ts": sl["last_ts"],
                    "native_archived": sl["native_archived"],
                    "auth_brain": str(auth_brain) if auth_brain else "",
                    "brain_dirs": [str(p) for p in sl["brain_dirs"]],
                    "auth_db": str(auth_db) if auth_db else "",
                    "db_files": [str(p) for p in sl["db_files"]],
                    "auth_transcript": str(sl["auth_transcript"]) if sl["auth_transcript"] else "",
                    "annotations": [str(p) for p in sl["annotations"]],
                    "locks": [str(p) for p in sl["locks"]],
                }

            items.append(
                ArchivePlanItem(
                    agent=self.agent,
                    root_session_id=root_id,
                    session_ids=tree_ids,
                    title=rsl["title"],
                    cwd=rsl["cwd"],
                    first_ts=first_ts,
                    last_ts=last_ts,
                    estimated_bytes=est_bytes,
                    native_archived=native_arch,
                    orphan_subagent=orphan_sub,
                    source_fingerprints=fps,
                    meta={
                        "roots": [str(r) for r in roots],
                        "convs": convs_meta,
                    },
                )
            )
        return items

    def check_active(self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions) -> str:
        roots = [Path(r) for r in item.meta.get("roots", [])] or self._roots(cfg)
        convs_meta = item.meta.get("convs") or {}
        sids = list(item.session_ids)

        # 1. Active FD / flock check on presence/<id>.lock across ALL roots
        for root in roots:
            pres_dir = root / "presence"
            if not pres_dir.is_dir():
                continue
            for cid in sids:
                lf = pres_dir / f"{cid}.lock"
                if not lf.exists():
                    continue
                if is_flock_held(lf):
                    return f"antigravity presence/{cid}.lock held by live flock"
                holders = check_open_fds_for_paths([lf])
                if holders:
                    return f"antigravity presence/{cid}.lock open by pids {holders}"

        # 2. conversation_summaries.db status == CASCADE_RUN_STATUS_IDLE & not_fully_idle == 0
        for root in roots:
            sum_res = self._read_summaries_db(root, cfg.cache_dir)
            if sum_res is None:
                continue
            summaries_map, _, _ = sum_res
            for cid in sids:
                srow = summaries_map.get(cid)
                if not srow:
                    continue
                status = str(srow.get("status") or "")
                if status and status != "CASCADE_RUN_STATUS_IDLE":
                    return f"antigravity conversation {cid} status={status}"
                nfi = srow.get("not_fully_idle")
                if nfi is not None and bool(int(nfi) if isinstance(nfi, (int, float, str)) and str(nfi).isdigit() else nfi):
                    return f"antigravity conversation {cid} not_fully_idle={nfi}"

        # 3. Mtime grace on .db, .db-wal, and transcripts
        watch: list[Path] = []
        for cid in sids:
            cm = convs_meta.get(cid) or {}
            if cm.get("auth_transcript"):
                watch.append(Path(cm["auth_transcript"]))
            for dbf_s in cm.get("db_files", []):
                dbf = Path(dbf_s)
                watch.append(dbf)
                wal = dbf.with_name(dbf.name + "-wal")
                if wal.is_file():
                    watch.append(wal)
        if watch and is_recent_mtime(max_mtime_ns(watch), options.active_grace_seconds):
            return f"antigravity conversation modified within {options.active_grace_seconds}s grace window"
        return ""

    def collect_tree(
        self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions
    ) -> tuple[list[CanonicalSessionInput], list[RawEntry], dict[str, Any]]:
        roots = [Path(r) for r in item.meta.get("roots", [])] or self._roots(cfg)
        convs_meta = item.meta.get("convs") or {}

        # Load fresh summary rows across roots for raw capture
        summary_rows: dict[str, dict[str, Any]] = {}
        archived_fts_all: set[str] = set()
        for root in roots:
            res = self._read_summaries_db(root, cfg.cache_dir)
            if res is None:
                continue
            smap, afts, _ = res
            archived_fts_all.update(afts)
            for cid, srow in smap.items():
                if cid not in summary_rows:
                    summary_rows[cid] = srow

        canonical_sessions: list[CanonicalSessionInput] = []
        raw_entries: list[RawEntry] = []
        seen_rel: set[str] = set()
        excluded: list[str] = []
        included_native_db = False

        def _add(entry: RawEntry | None) -> None:
            if entry is None or entry.relpath in seen_rel:
                return
            seen_rel.add(entry.relpath)
            raw_entries.append(entry)

        for cid in item.session_ids:
            cm = convs_meta.get(cid) or {}
            is_sub = (cid != item.root_session_id) or item.orphan_subagent
            auth_brain = Path(cm["auth_brain"]) if cm.get("auth_brain") else None
            auth_tr = Path(cm["auth_transcript"]) if cm.get("auth_transcript") else None

            # 1. Canonical messages + step output hydration
            smeta = SessionMeta(
                agent=self.agent,
                session_id=cid,
                title=str(cm.get("title") or ""),
                cwd=str(cm.get("cwd") or ""),
                file_path=str(auth_tr) if auth_tr else "",
                first_ts=int(cm.get("first_ts") or 0),
                last_ts=int(cm.get("last_ts") or 0),
                subagent=is_sub,
                parent_session_id=str(cm.get("parent_id") or "") if is_sub else "",
                sources=[str(auth_tr)] if auth_tr else [],
            )
            messages: list[MessageRecord] = []
            raw_refs: list[dict[str, Any]] = []
            extras: list[dict[str, Any]] = []

            if auth_tr is not None and auth_tr.is_file():
                tr_rel = f"brain/{cid}/.system_generated/logs/{auth_tr.name}"
                for rec, raw_obj in _parse_transcript(
                    _read_lines(str(auth_tr), 0, 0),
                    agent=self.agent,
                    path=str(auth_tr),
                    session=smeta,
                    for_index=False,
                    include_raw=True,
                ):
                    hydrated_files: list[str] = []
                    for tc in rec.tools:
                        if tc.output:
                            new_out, step_rel = _hydrate_antigravity_step_output(auth_brain, tc.output)
                            if step_rel is not None:
                                tc.output = new_out
                                tc.result_preview = new_out[:500]
                                hydrated_files.append(step_rel)
                    if rec.ts_ms:
                        if not smeta.first_ts or rec.ts_ms < smeta.first_ts:
                            smeta.first_ts = rec.ts_ms
                        if rec.ts_ms > smeta.last_ts:
                            smeta.last_ts = rec.ts_ms
                    messages.append(rec)
                    raw_refs.append(
                        {
                            "member": "raw/transcripts.tar.zst",
                            "entry": tr_rel,
                            "line": int(rec.locator.get("line", 0)),
                        }
                    )
                    extra: dict[str, Any] = {}
                    if isinstance(raw_obj, dict) and raw_obj.get("step_index") is not None:
                        extra["step_index"] = raw_obj["step_index"]
                    if hydrated_files:
                        extra["hydrated_step_outputs"] = hydrated_files
                    extras.append(extra)

            srow = summary_rows.get(cid)
            agent_name = str(srow.get("agent_name") or "") if isinstance(srow, dict) else ""
            canonical_sessions.append(
                CanonicalSessionInput(
                    meta=smeta,
                    messages=messages,
                    raw_refs=raw_refs,
                    extra_per_msg=extras,
                    subagent_kind=agent_name or ("subagent" if is_sub else ""),
                )
            )

            # 2. Raw brain/<cid>/ capture across all roots (auth_brain first so newest wins)
            brain_dirs_ordered: list[Path] = []
            if auth_brain is not None and auth_brain.is_dir():
                brain_dirs_ordered.append(auth_brain)
            for bd_s in cm.get("brain_dirs", []):
                bd = Path(bd_s)
                if bd.is_dir() and bd not in brain_dirs_ordered:
                    brain_dirs_ordered.append(bd)

            has_full_tr = any(
                (bd / ".system_generated" / "logs" / "transcript_full.jsonl").is_file()
                for bd in brain_dirs_ordered
            )
            excluded.append(f"brain/{cid}/.system_generated/logs/chunks/*")
            if has_full_tr:
                excluded.append(f"brain/{cid}/.system_generated/logs/transcript.jsonl")

            def _skip_ag_brain(p: Path, rel_sub: str, *, _has_full: bool = has_full_tr) -> bool:
                if rel_sub == ".system_generated/logs/chunks" or rel_sub.startswith(
                    ".system_generated/logs/chunks/"
                ):
                    return True
                if _has_full and rel_sub == ".system_generated/logs/transcript.jsonl":
                    return True
                return False

            for bdir in brain_dirs_ordered:
                for entry in collect_dir_entries(
                    bdir, f"brain/{cid}", category="sidecar", skip_predicate=_skip_ag_brain
                ):
                    sub_rel = entry.relpath.removeprefix(f"brain/{cid}/")
                    if sub_rel in (
                        ".system_generated/logs/transcript_full.jsonl",
                        ".system_generated/logs/transcript.jsonl",
                    ):
                        entry.category = "transcript"
                    elif sub_rel.startswith(
                        (
                            ".system_generated/logs/media/",
                            "media/",
                            "tempmediaStorage/",
                            ".user_uploaded/",
                        )
                    ):
                        entry.category = "media"
                    _add(entry)

            # 3. annotations/<cid>.pbtxt
            for af_s in cm.get("annotations", []):
                af = Path(af_s)
                if af.is_file():
                    _add(collect_file_entry(af, f"annotations/{cid}.pbtxt", category="transcript"))
                    break

            # 4. conversation_summaries row (with lossless BLOB encoding for raw_summary!)
            if srow is not None:
                encoded_row = {k: encode_sqlite_value(v) for k, v in srow.items()}
                summary_doc = {
                    "conversation_id": cid,
                    "archived_fts": cid in archived_fts_all,
                    "summary": encoded_row,
                }
                _add(
                    RawEntry(
                        relpath=f"summaries/{cid}.json",
                        data=orjson.dumps(summary_doc, option=orjson.OPT_INDENT_2),
                        category="transcript",
                    )
                )

            # 5. Native .db ONLY if options.include_antigravity_db=True (default False!)
            auth_db = Path(cm["auth_db"]) if cm.get("auth_db") else None
            if auth_db is not None and auth_db.is_file():
                if options.include_antigravity_db:
                    with open(auth_db, "rb") as fh:
                        magic = fh.read(16)
                    if magic == _SQLITE_MAGIC:
                        with tempfile.TemporaryDirectory(prefix="sdx-agydb-") as tmpdir:
                            staged_db = Path(tmpdir) / f"{cid}.db"
                            sqlite_backup_to_file(auth_db, staged_db)
                            db_bytes = staged_db.read_bytes()
                    else:
                        db_bytes = auth_db.read_bytes()
                    _add(
                        RawEntry(
                            relpath=f"conversations/{cid}.db",
                            data=db_bytes,
                            category="native_db",
                            mtime_ns=int(auth_db.stat().st_mtime_ns),
                        )
                    )
                    included_native_db = True
                else:
                    excluded.append(f"conversations/{cid}.db")

        meta_info = {
            "excluded_redundant": excluded,
            "native_archived": item.native_archived,
            "orphan_subagent": item.orphan_subagent,
            "include_native_db": included_native_db,
            "restorable": True,
            "restore_spec": {
                "agent": self.agent,
                "root_session_id": item.root_session_id,
                "session_ids": list(item.session_ids),
                "include_native_db": included_native_db,
            },
        }
        return canonical_sessions, raw_entries, meta_info

    def _try_ls_delete_conversation(self, conv_id: str) -> bool:
        """Attempt online deletion via Antigravity Language Server HTTP API if reachable."""
        addr = os.environ.get("ANTIGRAVITY_LS_ADDRESS", "").strip()
        if not addr:
            return False
        base_url = addr if addr.startswith(("http://", "https://")) else f"http://{addr}"
        base_url = base_url.rstrip("/")
        headers = {"Content-Type": "application/json"}
        csrf = os.environ.get("ANTIGRAVITY_LS_CSRF_TOKEN", "").strip()
        if csrf:
            headers["x-codeium-csrf-token"] = csrf
        payload = json.dumps({"cascadeId": conv_id, "conversationId": conv_id}).encode("utf-8")

        for endpoint in (
            "/exa.language_server_pb.LanguageServerService/DeleteConversation",
            "/ConversationService/DeleteConversation",
        ):
            req = urllib.request.Request(
                base_url + endpoint, data=payload, headers=headers, method="POST"
            )
            try:
                with urllib.request.urlopen(req, timeout=3.0) as resp:
                    if 200 <= resp.status < 300:
                        return True
            except (urllib.error.URLError, OSError, TimeoutError):
                continue
        return False

    def purge_trees(
        self, items: list[ArchivePlanItem], cfg: Config, options: ArchiveOptions
    ) -> dict[str, Any]:
        roots = self._roots(cfg)
        if not roots and items:
            roots = [Path(r) for r in items[0].meta.get("roots", [])]

        purged_roots: list[str] = []
        skipped: list[dict[str, Any]] = []
        offline_summary_ids: list[str] = []
        ls_deleted_ids: list[str] = []

        for item in items:
            reason = self.check_active(item, cfg, options)
            if reason:
                skipped.append({"root_session_id": item.root_session_id, "reason": reason})
                continue

            item_roots = list(
                dict.fromkeys(roots + [Path(r) for r in item.meta.get("roots", []) if Path(r).is_dir()])
            )
            ls_ok = self._try_ls_delete_conversation(item.root_session_id)
            if ls_ok:
                ls_deleted_ids.extend(item.session_ids)
                # Sweep leftover brain/, presence/, and duplicate copies in BOTH roots without touching LS summaries DB
                for root in item_roots:
                    for cid in item.session_ids:
                        safe_rmtree(root / "brain" / cid)
                        safe_unlink(root / "presence" / f"{cid}.lock")
                        safe_unlink(root / "annotations" / f"{cid}.pbtxt")
                        for suf in ("", "-wal", "-shm"):
                            safe_unlink(root / "conversations" / f"{cid}.db{suf}")
                        safe_unlink(root / "conversations_precompact" / f"{cid}.db")
            else:
                for root in item_roots:
                    for cid in item.session_ids:
                        for suf in ("", "-wal", "-shm"):
                            safe_unlink(root / "conversations" / f"{cid}.db{suf}")
                        safe_unlink(root / "conversations_precompact" / f"{cid}.db")
                        safe_rmtree(root / "brain" / cid)
                        safe_unlink(root / "annotations" / f"{cid}.pbtxt")
                        safe_unlink(root / "presence" / f"{cid}.lock")
                offline_summary_ids.extend(item.session_ids)

            purged_roots.append(item.root_session_id)

        # Offline cleanup of conversation_summaries.db across BOTH roots
        if offline_summary_ids:
            uniq_ids = sorted(set(offline_summary_ids))
            all_roots = list(
                dict.fromkeys(
                    roots
                    + [
                        Path(r)
                        for it in items
                        for r in it.meta.get("roots", [])
                        if Path(r).is_dir()
                    ]
                )
            )
            for root in all_roots:
                sdb = root / "conversation_summaries.db"
                if not sdb.is_file():
                    continue
                if not options.force_online_sqlite:
                    holders = check_open_fds_for_paths([sdb, sdb.with_name(sdb.name + "-wal")])
                    if holders:
                        continue
                conn = sqlite3.connect(str(sdb), timeout=10)
                try:
                    conn.execute("PRAGMA busy_timeout=5000")
                    for i in range(0, len(uniq_ids), 400):
                        chunk = uniq_ids[i : i + 400]
                        ph = ",".join("?" * len(chunk))
                        conn.execute("BEGIN IMMEDIATE")
                        if sqlite_table_exists(conn, "conversation_summaries"):
                            conn.execute(
                                f"DELETE FROM conversation_summaries WHERE conversation_id IN ({ph})",
                                chunk,
                            )
                        if sqlite_table_exists(conn, "conversations_fts"):
                            try:
                                conn.execute(
                                    f"DELETE FROM conversations_fts WHERE conversation_id IN ({ph})",
                                    chunk,
                                )
                            except sqlite3.Error:
                                pass
                        if sqlite_table_exists(conn, "conversation_parents"):
                            conn.execute(
                                f"DELETE FROM conversation_parents WHERE conversation_id IN ({ph}) OR parent_id IN ({ph})",
                                chunk + chunk,
                            )
                        conn.commit()
                finally:
                    conn.close()

        return {
            "purged_root_ids": purged_roots,
            "ls_deleted_ids": ls_deleted_ids,
            "skipped": skipped,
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
        dest = target_root or cfg.provider_path("antigravity")
        if dest is None:
            raise ArchiveError("no target root for antigravity restore")
        dest.mkdir(parents=True, exist_ok=True)
        restored: list[str] = []

        # 1. Restore brain/, annotations/, conversations/*.db (if included!)
        summary_files: list[Path] = []
        for rel, src_path in iter_extracted_files(raw_dir):
            if rel.startswith("summaries/") and rel.endswith(".json"):
                summary_files.append(src_path)
                continue
            if rel.startswith(("brain/", "annotations/", "conversations/")):
                dst = dest / rel
                copy_restored_file(src_path, dst, force=force)
                restored.append(str(dst))

        # 2. Upsert conversation_summaries (+ conversation_parents) if summaries exist
        if summary_files:
            sdb = dest / "conversation_summaries.db"
            conn = sqlite3.connect(str(sdb), timeout=10)
            try:
                if not sqlite_table_exists(conn, "conversation_summaries"):
                    conn.execute(
                        "CREATE TABLE conversation_summaries ("
                        "conversation_id TEXT PRIMARY KEY, "
                        "title TEXT NOT NULL DEFAULT '', "
                        "workspace_uris TEXT NOT NULL DEFAULT '[]', "
                        "parent_conversation_id TEXT NOT NULL DEFAULT '', "
                        "status TEXT NOT NULL DEFAULT 'CASCADE_RUN_STATUS_IDLE', "
                        "not_fully_idle INTEGER NOT NULL DEFAULT 0, "
                        "last_modified_time TEXT NOT NULL DEFAULT '', "
                        "agent_name TEXT NOT NULL DEFAULT '', "
                        "raw_summary BLOB)"
                    )
                existing_cols = set(sqlite_table_columns(conn, "conversation_summaries"))
                has_parents_tbl = sqlite_table_exists(conn, "conversation_parents")
                conn.execute("BEGIN IMMEDIATE")
                for sf in summary_files:
                    doc = orjson.loads(sf.read_bytes())
                    srow = doc.get("summary")
                    if not isinstance(srow, dict):
                        continue
                    cols = [c for c in srow.keys() if c in existing_cols]
                    if not cols:
                        continue
                    col_sql = ", ".join(f'"{c}"' for c in cols)
                    ph_sql = ", ".join("?" for _ in cols)
                    vals = [decode_sqlite_value(srow[c]) for c in cols]
                    conn.execute(
                        f'INSERT OR REPLACE INTO conversation_summaries ({col_sql}) VALUES ({ph_sql})',
                        vals,
                    )
                    cid = str(srow.get("conversation_id") or "")
                    pid = str(srow.get("parent_conversation_id") or "")
                    if has_parents_tbl and cid and pid:
                        conn.execute(
                            "INSERT OR REPLACE INTO conversation_parents (conversation_id, parent_id) VALUES (?, ?)",
                            (cid, pid),
                        )
                conn.commit()
                restored.append(str(sdb))
            finally:
                conn.close()

        return {"restored_paths": restored, "target_root": str(dest)}


# ---------------------------------------------------------------------------
# 8. Copilot Archiver (VS Code Copilot Chat + Copilot CLI)
# ---------------------------------------------------------------------------


def _flatten_prompt_element_ast(node: Any) -> str:
    """Flatten VS Code ``toolCallResults`` nested PromptElement AST nodes to text."""
    if node is None:
        return ""
    if isinstance(node, str):
        return node
    if isinstance(node, list):
        parts = [_flatten_prompt_element_ast(x) for x in node]
        return "".join(p for p in parts if p)
    if isinstance(node, dict):
        if isinstance(node.get("text"), str) and node["text"]:
            return node["text"]
        if isinstance(node.get("value"), str) and node["value"]:
            return node["value"]
        for key in ("content", "children", "node"):
            sub = node.get(key)
            if sub is not None:
                res = _flatten_prompt_element_ast(sub)
                if res:
                    return res
    return ""


def _parse_vscode_chat_lossless(path: Path) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    """Replay VS Code chat JSONL patch stream (or JSON snapshot) WITHOUT dropping large result lines!"""
    if path.suffix.lower() == ".json":
        try:
            session = orjson.loads(path.read_bytes().removeprefix(b"\xef\xbb\xbf"))
        except (OSError, orjson.JSONDecodeError):
            session = {}
    else:
        session = {}
        try:
            with open(path, "rb") as fh:
                for idx, raw in enumerate(fh):
                    if idx == 0:
                        raw = raw.removeprefix(b"\xef\xbb\xbf")
                    if not raw.strip():
                        continue
                    try:
                        op = orjson.loads(raw)
                    except orjson.JSONDecodeError:
                        continue
                    if not isinstance(op, dict):
                        continue
                    kind = op.get("kind")
                    if kind == 0:
                        val = op.get("v")
                        if isinstance(val, dict):
                            session = val
                        continue
                    keys = op.get("k")
                    if not isinstance(keys, list) or not keys:
                        continue
                    # Skip noisy inputState draft patches during archival replay
                    if keys[0] == "inputState":
                        continue
                    node: Any = session
                    for key in keys[:-1]:
                        if isinstance(node, dict) and isinstance(key, str):
                            node = node.get(key)
                        elif isinstance(node, list) and isinstance(key, int) and 0 <= key < len(node):
                            node = node[key]
                        else:
                            node = None
                            break
                    if node is None:
                        continue
                    last = keys[-1]
                    value = op.get("v")
                    if kind == 1:
                        if isinstance(node, dict) and isinstance(last, str):
                            node[last] = value
                        elif isinstance(node, list) and isinstance(last, int) and 0 <= last < len(node):
                            node[last] = value
                    elif kind == 2:
                        target = None
                        if isinstance(node, dict) and isinstance(last, str):
                            target = node.get(last)
                            if target is None:
                                target = []
                                node[last] = target
                        elif isinstance(node, list) and isinstance(last, int) and 0 <= last < len(node):
                            target = node[last]
                        if isinstance(target, list):
                            start = op.get("i")
                            if isinstance(start, int) and 0 <= start <= len(target):
                                del target[start:]
                            if isinstance(value, list):
                                target.extend(value)
                    elif kind == 3:
                        if isinstance(node, dict) and isinstance(last, str):
                            node[last] = None
                        elif isinstance(node, list) and isinstance(last, int) and 0 <= last < len(node):
                            node[last] = None
        except OSError:
            session = {}

    if not isinstance(session, dict):
        session = {}
    creation = session.get("creationDate")
    meta = {
        "session_id": str(session.get("sessionId") or ""),
        "creation": int(creation) if isinstance(creation, (int, float)) else 0,
        "title": str(session.get("customTitle") or ""),
    }
    reqs = session.get("requests")
    return meta, [r for r in reqs if isinstance(r, dict)] if isinstance(reqs, list) else []


def _enrich_vscode_records(
    request: dict[str, Any], records: list[MessageRecord]
) -> None:
    """Enrich assistant MessageRecord with ``toolCallResults``, ``completionTokens``, and resolved model."""
    result_obj = request.get("result")
    if not isinstance(result_obj, dict):
        return
    md = result_obj.get("metadata") if isinstance(result_obj.get("metadata"), dict) else {}
    tcr = md.get("toolCallResults")
    details_str = result_obj.get("details")
    usage_obj = result_obj.get("usage") or md.get("usage")

    for rec in records:
        if rec.role != "assistant":
            continue
        # 1. Hydrate tool outputs from request.result.metadata.toolCallResults
        if isinstance(tcr, dict):
            for tc in rec.tools:
                if tc.call_id and tc.call_id in tcr and not tc.output:
                    text = _flatten_prompt_element_ast(tcr[tc.call_id])
                    if text:
                        tc.output = text
                        tc.result_preview = text[:500]
        # 2. Resolve model from result.details when model is empty or copilot/auto
        if (not rec.model or rec.model == "copilot/auto") and isinstance(details_str, str) and details_str.strip():
            resolved = details_str.split("•", 1)[0].strip()
            if resolved:
                rec.model = resolved
        # 3. Ensure completionTokens from result.usage is captured
        if isinstance(usage_obj, dict):
            u = parse_usage_dict(usage_obj, input_includes_cache=True)
            if u is not None and (rec.usage is None or rec.usage.output_tokens < u.output_tokens):
                rec.usage = u


def _vscode_cwd_with_meta_fallback(chat_file: Path) -> str:
    cwd = _workspace_cwd(chat_file)
    if cwd:
        return cwd
    if chat_file.parent.name == "emptyWindowChatSessions":
        return ""
    meta_json = chat_file.parent.parent / "meta.json"
    if meta_json.is_file():
        try:
            obj = json.loads(meta_json.read_text(encoding="utf-8-sig"))
            if isinstance(obj, dict):
                return str(obj.get("folder") or obj.get("name") or obj.get("id") or "")
        except (OSError, ValueError):
            pass
    return ""


def _read_vscdb_chat_index(state_vscdb: Path, cache_dir: Path | None = None) -> dict[str, Any]:
    if not state_vscdb.is_file():
        return {}
    try:
        conn = open_sqlite_readonly(state_vscdb, cache_dir)
    except sqlite3.Error:
        return {}
    try:
        if not sqlite_table_exists(conn, "ItemTable"):
            return {}
        row = conn.execute(
            "SELECT value FROM ItemTable WHERE key = 'chat.ChatSessionStore.index'"
        ).fetchone()
        if not row or not row[0]:
            return {}
        raw = row[0] if isinstance(row[0], str) else bytes(row[0]).decode("utf-8", errors="replace")
        doc = json.loads(raw)
        return doc if isinstance(doc, dict) else {}
    except (sqlite3.Error, ValueError):
        return {}
    finally:
        conn.close()


@register_archiver
class CopilotArchiver(AgentArchiver):
    agent = "copilot"

    def _cli_root(self, cfg: Config) -> Path | None:
        p = cfg.provider_path("copilot")
        return p if p is not None and p.exists() else None

    def _all_vscode_user_dirs(self, cfg: Config) -> list[Path]:
        """Include code-server & vscode-server when using default ~/.copilot, never leaking in tests."""
        cli_root = cfg.provider_path("copilot")
        if cli_root is None:
            return []
        if os.environ.get("SESSIONDEX_COPILOT_DIR") or os.environ.get("SESSIONDEX_PROVIDERS_DIR"):
            return []
        default_root = default_provider_paths().get("copilot")
        if default_root is None:
            return []
        try:
            if cli_root.resolve() != default_root.resolve():
                return []
        except OSError:
            return []
        home = _home()
        dirs = list(_vscode_user_dirs(home))
        isolated = bool(os.environ.get("SESSIONDEX_FAKE_HOME"))
        xdg_data = None if isolated else os.environ.get("XDG_DATA_HOME")
        data_home = Path(xdg_data).expanduser() if xdg_data else home / ".local" / "share"
        dirs.append(data_home / "code-server" / "User")
        dirs.append(home / ".vscode-server" / "data" / "User")
        return [d for d in dict.fromkeys(dirs) if d.is_dir()]

    def _find_vscode_chat_groups(self, cfg: Config) -> list[dict[str, Any]]:
        """Group VS Code chat files (both .jsonl & .json) by (workspace_dir, session_id)."""
        cli_root = cfg.provider_path("copilot")
        scan_roots: list[Path] = []
        if cli_root is not None and cli_root.is_dir():
            scan_roots.append(cli_root)
        scan_roots.extend(self._all_vscode_user_dirs(cfg))

        # Collect all chatSessions / emptyWindowChatSessions files
        grouped: dict[tuple[str, str], dict[str, Any]] = {}
        seen_files: set[str] = set()
        patterns = (
            "chatSessions",
            "*/chatSessions",
            "workspaceStorage/*/chatSessions",
            "emptyWindowChatSessions",
            "globalStorage/emptyWindowChatSessions",
            "profiles/*/workspaceStorage/*/chatSessions",
            "profiles/*/globalStorage/emptyWindowChatSessions",
        )

        for sroot in scan_roots:
            for pat in patterns:
                for ext in ("jsonl", "json"):
                    for fpath in sorted(sroot.glob(f"{pat}/*.{ext}")):
                        if not fpath.is_file():
                            continue
                        try:
                            fkey = str(fpath.resolve())
                        except OSError:
                            fkey = str(fpath)
                        if fkey in seen_files:
                            continue
                        seen_files.add(fkey)
                        sid = fpath.stem
                        chat_dir = fpath.parent
                        ws_dir = chat_dir.parent
                        is_empty_win = chat_dir.name == "emptyWindowChatSessions"
                        # Locate User dir (parent of workspaceStorage or globalStorage)
                        if is_empty_win:
                            user_dir = ws_dir.parent if ws_dir.name == "globalStorage" else ws_dir
                        elif ws_dir.parent.name == "workspaceStorage":
                            user_dir = ws_dir.parent.parent
                        else:
                            user_dir = ws_dir
                        gkey = (str(ws_dir), sid)
                        grp = grouped.setdefault(
                            gkey,
                            {
                                "sid": sid,
                                "ws_dir": ws_dir,
                                "user_dir": user_dir,
                                "is_empty_win": is_empty_win,
                                "chat_files": [],
                            },
                        )
                        grp["chat_files"].append(fpath)
        return list(grouped.values())

    def _find_cli_sessions(self, cfg: Config) -> list[Path]:
        cli_root = cfg.provider_path("copilot")
        if cli_root is None or not cli_root.is_dir():
            return []
        dirs = [cli_root / "session-state"]
        if cli_root.name == "session-state":
            dirs.append(cli_root)
        out: list[Path] = []
        seen: set[str] = set()
        for d in dirs:
            if not d.is_dir():
                continue
            for ev in sorted(d.glob("*/events.jsonl")):
                if ev.is_file():
                    k = str(ev.resolve())
                    if k not in seen:
                        seen.add(k)
                        out.append(ev)
        return out

    def _vscode_lock_reason(self, ws_dir: Path, state_vscdb: Path | None, options: ArchiveOptions) -> str:
        lock_file = ws_dir / "vscode.lock"
        if lock_file.exists():
            if is_flock_held(lock_file):
                return f"VS Code vscode.lock flocked in {ws_dir.name}"
            holders = check_open_fds_for_paths([lock_file])
            if holders:
                return f"VS Code vscode.lock open by pids {holders}"
            try:
                raw = lock_file.read_text(encoding="utf-8", errors="replace").strip()
            except OSError:
                return f"VS Code vscode.lock present in {ws_dir.name}"
            if raw.isdigit():
                if pid_is_alive(int(raw)):
                    return f"VS Code vscode.lock live pid={raw}"
                # Dead PID -> stale lock
            elif raw.startswith("{"):
                try:
                    obj = json.loads(raw)
                    pid = obj.get("pid")
                    if isinstance(pid, int):
                        if pid_is_alive(pid):
                            return f"VS Code vscode.lock live pid={pid}"
                    else:
                        return f"VS Code vscode.lock present in {ws_dir.name}"
                except ValueError:
                    return f"VS Code vscode.lock present in {ws_dir.name}"
            else:
                # 0-byte or opaque vscode.lock presence marker -> refuse state.vscdb mutation!
                return f"VS Code vscode.lock present in {ws_dir.name}"

        if state_vscdb is not None and state_vscdb.is_file() and not options.force_online_sqlite:
            holders = check_open_fds_for_paths(
                [state_vscdb, state_vscdb.with_name(state_vscdb.name + "-wal")]
            )
            if holders:
                return f"VS Code state.vscdb open by live process {holders}"
        return ""

    def _cli_ide_lock_reason(self, cli_root: Path, options: ArchiveOptions) -> str:
        ide_dir = cli_root / "ide"
        if not ide_dir.is_dir():
            return ""
        for lf in sorted(ide_dir.glob("*.lock")):
            if is_flock_held(lf):
                return f"copilot CLI ide lock flocked: {lf.name}"
            try:
                raw = lf.read_text(encoding="utf-8", errors="replace").strip()
            except OSError:
                return f"copilot CLI ide lock unreadable: {lf.name}"
            if raw.startswith("{"):
                try:
                    obj = json.loads(raw)
                    pid = obj.get("pid")
                    if isinstance(pid, int):
                        if pid_is_alive(pid):
                            return f"copilot CLI ide lock live pid={pid} ({lf.name})"
                        continue
                except ValueError:
                    pass
            elif raw.isdigit():
                if pid_is_alive(int(raw)):
                    return f"copilot CLI ide lock live pid={raw} ({lf.name})"
                continue
            else:
                if is_recent_mtime(lf.stat().st_mtime_ns, options.active_grace_seconds) or not raw:
                    return f"copilot CLI ide lock present: {lf.name}"
        return ""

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
        session_ids: set[str] | None = None,
    ) -> list[ArchivePlanItem]:
        items: list[ArchivePlanItem] = []
        provider = CopilotProvider(cfg.provider_path("copilot"))

        # 1. VS Code Copilot Chat sessions
        for grp in self._find_vscode_chat_groups(cfg):
            ws_dir: Path = grp["ws_dir"]
            user_dir: Path = grp["user_dir"]
            chat_files: list[Path] = sorted(
                grp["chat_files"], key=lambda p: (0 if p.suffix.lower() == ".jsonl" else 1, str(p))
            )
            auth_chat = chat_files[0]
            meta = provider._chat_meta(auth_chat)
            sid = meta.session_id or grp["sid"]
            cwd = _vscode_cwd_with_meta_fallback(auth_chat)

            state_vscdb = ws_dir / "state.vscdb"
            if not state_vscdb.is_file() and grp["is_empty_win"]:
                cand = user_dir / "globalStorage" / "state.vscdb"
                if cand.is_file():
                    state_vscdb = cand
            vscdb_idx = _read_vscdb_chat_index(state_vscdb, cfg.cache_dir) if state_vscdb.is_file() else {}
            entries = vscdb_idx.get("entries") if isinstance(vscdb_idx.get("entries"), dict) else {}
            entry = entries.get(sid) if isinstance(entries.get(sid), dict) else {}
            native_arch = bool(entry.get("isArchived"))
            title = meta.title or str(entry.get("title") or "")
            last_ts = max(
                meta.last_ts,
                int(entry.get("lastMessageDate") or 0)
                if isinstance(entry.get("lastMessageDate"), (int, float))
                else 0,
            )

            editing_dir = ws_dir / "chatEditingSessions" / sid
            agent_host_db = user_dir / "globalStorage" / "agent-host.db"
            transcript_file = user_dir / "globalStorage" / "github.copilot-chat" / "transcripts" / f"{sid}.jsonl"

            # Check agent-host.db archived flag if present
            if not native_arch and agent_host_db.is_file():
                try:
                    aconn = open_sqlite_readonly(agent_host_db, cfg.cache_dir)
                    try:
                        for tbl in ("chats_v2", "session_chats"):
                            if sqlite_table_exists(aconn, tbl):
                                acols = set(sqlite_table_columns(aconn, tbl))
                                if "archived" in acols:
                                    id_col = next(
                                        (c for c in ("chat_id", "session_id", "id", "chat_uri") if c in acols),
                                        None,
                                    )
                                    if id_col:
                                        r = aconn.execute(
                                            f'SELECT archived FROM "{tbl}" WHERE "{id_col}" LIKE ? LIMIT 1',
                                            (f"%{sid}%",),
                                        ).fetchone()
                                        if r and r[0]:
                                            native_arch = True
                                            break
                    finally:
                        aconn.close()
                except sqlite3.Error:
                    pass

            owned: list[Path] = list(chat_files)
            if editing_dir.is_dir():
                owned.append(editing_dir)
            if transcript_file.is_file():
                owned.append(transcript_file)
            est = sum(dir_size_bytes(p) for p in owned)
            fps: dict[str, tuple[int, int]] = {}
            for cf in chat_files:
                fp = path_fingerprint(cf)
                if fp is not None:
                    fps[str(cf)] = fp
            if transcript_file.is_file():
                fp = path_fingerprint(transcript_file)
                if fp is not None:
                    fps[str(transcript_file)] = fp

            items.append(
                ArchivePlanItem(
                    agent=self.agent,
                    root_session_id=sid,
                    session_ids=[sid],
                    title=title,
                    cwd=cwd,
                    first_ts=meta.first_ts,
                    last_ts=last_ts,
                    estimated_bytes=est,
                    native_archived=native_arch,
                    orphan_subagent=False,
                    source_fingerprints=fps,
                    meta={
                        "kind": "vscode",
                        "ws_dir": str(ws_dir),
                        "user_dir": str(user_dir),
                        "is_empty_win": grp["is_empty_win"],
                        "chat_files": [str(p) for p in chat_files],
                        "auth_chat": str(auth_chat),
                        "editing_dir": str(editing_dir) if editing_dir.is_dir() else "",
                        "state_vscdb": str(state_vscdb) if state_vscdb.is_file() else "",
                        "agent_host_db": str(agent_host_db) if agent_host_db.is_file() else "",
                        "transcript_file": str(transcript_file) if transcript_file.is_file() else "",
                    },
                )
            )

        # 2. Copilot CLI sessions (~/.copilot/session-state/<id>/)
        cli_root = cfg.provider_path("copilot")
        for ev_path in self._find_cli_sessions(cfg):
            sdir = ev_path.parent
            info = _parse_workspace_yaml(sdir / "workspace.yaml")
            sid = info.get("id") or sdir.name
            try:
                mtime_ms = int(ev_path.stat().st_mtime * 1000)
            except OSError:
                mtime_ms = 0
            first_ts = parse_iso_ms(info.get("created_at")) or mtime_ms
            last_ts = parse_iso_ms(info.get("updated_at")) or mtime_ms

            store_dbs: list[Path] = []
            if cli_root is not None:
                c_db = cli_root / "session-store.db"
                if c_db.is_file():
                    store_dbs.append(c_db)
            for udir in self._all_vscode_user_dirs(cfg):
                v_db = udir / "globalStorage" / "github.copilot-chat" / "session-store.db"
                if v_db.is_file():
                    store_dbs.append(v_db)
            # Also check test-fixture local globalStorage/github.copilot-chat/session-store.db
            if cli_root is not None:
                local_vdb = cli_root / "globalStorage" / "github.copilot-chat" / "session-store.db"
                if local_vdb.is_file() and local_vdb not in store_dbs:
                    store_dbs.append(local_vdb)

            fps = {}
            for f in (ev_path, sdir / "workspace.yaml"):
                fp = path_fingerprint(f)
                if fp is not None:
                    fps[str(f)] = fp

            items.append(
                ArchivePlanItem(
                    agent=self.agent,
                    root_session_id=sid,
                    session_ids=[sid],
                    title=info.get("name") or info.get("summary") or info.get("title") or "",
                    cwd=info.get("cwd") or "",
                    first_ts=first_ts,
                    last_ts=last_ts,
                    estimated_bytes=dir_size_bytes(sdir),
                    native_archived=False,
                    orphan_subagent=False,
                    source_fingerprints=fps,
                    meta={
                        "kind": "cli",
                        "cli_root": str(cli_root) if cli_root else str(sdir.parent.parent),
                        "state_dir": str(sdir),
                        "events_file": str(ev_path),
                        "session_store_dbs": [str(p) for p in store_dbs],
                    },
                )
            )
        return items

    def check_active(self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions) -> str:
        kind = item.meta.get("kind")
        if kind == "vscode":
            ws_dir = Path(item.meta["ws_dir"])
            vscdb_s = item.meta.get("state_vscdb")
            vscdb = Path(vscdb_s) if vscdb_s else None
            lock_r = self._vscode_lock_reason(ws_dir, vscdb, options)
            if lock_r:
                return lock_r
            watch = [Path(p) for p in item.meta.get("chat_files", [])]
            if item.meta.get("editing_dir"):
                watch.append(Path(item.meta["editing_dir"]))
            if is_recent_mtime(max_mtime_ns(watch), options.active_grace_seconds):
                return f"VS Code copilot session modified within {options.active_grace_seconds}s grace window"
            return ""

        if kind == "cli":
            cli_root = Path(item.meta["cli_root"])
            ide_r = self._cli_ide_lock_reason(cli_root, options)
            if ide_r:
                return ide_r
            if not options.force_online_sqlite:
                for db_s in item.meta.get("session_store_dbs", []):
                    dbp = Path(db_s)
                    holders = check_open_fds_for_paths([dbp, dbp.with_name(dbp.name + "-wal")])
                    if holders:
                        return f"copilot session-store.db open by live process {holders}"
            ev = Path(item.meta["events_file"])
            if is_recent_mtime(max_mtime_ns([ev]), options.active_grace_seconds):
                return f"copilot CLI session modified within {options.active_grace_seconds}s grace window"
            return ""
        return ""

    def collect_tree(
        self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions
    ) -> tuple[list[CanonicalSessionInput], list[RawEntry], dict[str, Any]]:
        kind = item.meta.get("kind")
        sid = item.root_session_id
        raw_entries: list[RawEntry] = []
        seen_rel: set[str] = set()

        def _add(entry: RawEntry | None) -> None:
            if entry is None or entry.relpath in seen_rel:
                return
            seen_rel.add(entry.relpath)
            raw_entries.append(entry)

        if kind == "vscode":
            ws_dir = Path(item.meta["ws_dir"])
            auth_chat = Path(item.meta["auth_chat"])
            chat_files = [Path(p) for p in item.meta.get("chat_files", []) if Path(p).is_file()]

            # 1. Canonical replay WITH full toolCallResults / completionTokens / resolved model!
            chat_meta, requests = _parse_vscode_chat_lossless(auth_chat)
            smeta = SessionMeta(
                agent=self.agent,
                session_id=sid,
                title=chat_meta.get("title") or item.title,
                cwd=item.cwd,
                file_path=str(auth_chat),
                first_ts=chat_meta.get("creation") or item.first_ts,
                last_ts=item.last_ts,
                sources=[str(auth_chat)],
            )
            messages: list[MessageRecord] = []
            raw_refs: list[dict[str, Any]] = []
            for req_idx, req in enumerate(requests):
                recs = _chat_records(
                    str(auth_chat), req, req_idx, smeta, for_index=False, include_raw=False
                )
                _enrich_vscode_records(req, recs)
                for r in recs:
                    if r.ts_ms and r.ts_ms > smeta.last_ts:
                        smeta.last_ts = r.ts_ms
                    messages.append(r)
                    raw_refs.append(
                        {
                            "member": "raw/transcripts.tar.zst",
                            "entry": f"chatSessions/{auth_chat.name}",
                            "request_index": req_idx,
                        }
                    )

            # 2. Raw capture: chatSessions/*.{jsonl,json}
            for cf in chat_files:
                _add(collect_file_entry(cf, f"chatSessions/{cf.name}", category="transcript"))

            # workspace.json / meta.json
            for meta_name in ("workspace.json", "meta.json"):
                mf = ws_dir / meta_name
                if mf.is_file():
                    _add(collect_file_entry(mf, meta_name, category="transcript"))

            # chatEditingSessions/<id>/
            ed_s = item.meta.get("editing_dir")
            if ed_s and Path(ed_s).is_dir():
                for e in collect_dir_entries(
                    Path(ed_s), f"chatEditingSessions/{sid}", category="sidecar"
                ):
                    _add(e)

            # transcripts/<id>.jsonl
            tr_s = item.meta.get("transcript_file")
            if tr_s and Path(tr_s).is_file():
                _add(collect_file_entry(Path(tr_s), f"transcripts/{sid}.jsonl", category="transcript"))

            # Extracted state.vscdb entries
            vscdb_s = item.meta.get("state_vscdb")
            if vscdb_s and Path(vscdb_s).is_file():
                idx_doc = _read_vscdb_chat_index(Path(vscdb_s), cfg.cache_dir)
                entries = idx_doc.get("entries") if isinstance(idx_doc.get("entries"), dict) else {}
                if sid in entries:
                    _add(
                        RawEntry(
                            relpath="vscdb/chat_session_index.json",
                            data=json.dumps(
                                {"session_id": sid, "entry": entries[sid]},
                                ensure_ascii=False,
                                indent=2,
                            ).encode("utf-8"),
                            category="transcript",
                        )
                    )

            # Extracted agent-host.db rows if present
            ah_s = item.meta.get("agent_host_db")
            if ah_s and Path(ah_s).is_file():
                try:
                    aconn = open_sqlite_readonly(Path(ah_s), cfg.cache_dir)
                    try:
                        for tbl in (
                            "sessions",
                            "sessions_v2",
                            "session_chats",
                            "chats_v2",
                            "session_chat_state",
                            "chat_row_mirror",
                        ):
                            if not sqlite_table_exists(aconn, tbl):
                                continue
                            acols = sqlite_table_columns(aconn, tbl)
                            id_cols = [
                                c
                                for c in ("chat_id", "session_id", "id", "chat_uri", "session_uri")
                                if c in acols
                            ]
                            if not id_cols:
                                continue
                            where = " OR ".join(f'"{c}" LIKE ?' for c in id_cols)
                            params = [f"%{sid}%" for _ in id_cols]
                            data, cnt = sqlite_dump_table_jsonl(aconn, tbl, where, params)
                            if cnt > 0:
                                _add(
                                    RawEntry(
                                        relpath=f"agent_host/{tbl}.jsonl",
                                        data=data,
                                        category="transcript",
                                    )
                                )
                    finally:
                        aconn.close()
                except sqlite3.Error:
                    pass

            meta_info = {
                "excluded_redundant": ["commandEmbeddings.json", "settingEmbeddings.json"],
                "native_archived": item.native_archived,
                "orphan_subagent": False,
                "include_native_db": False,
                "restorable": True,
                "restore_spec": {
                    "agent": self.agent,
                    "copilot_kind": "vscode",
                    "root_session_id": sid,
                    "ws_hash": ws_dir.name,
                    "is_empty_win": bool(item.meta.get("is_empty_win")),
                    "source_ws_dir": str(ws_dir),
                },
            }
            return (
                [CanonicalSessionInput(meta=smeta, messages=messages, raw_refs=raw_refs)],
                raw_entries,
                meta_info,
            )

        # Copilot CLI
        sdir = Path(item.meta["state_dir"])
        ev_file = Path(item.meta["events_file"])
        smeta = SessionMeta(
            agent=self.agent,
            session_id=sid,
            title=item.title,
            cwd=item.cwd,
            file_path=str(ev_file),
            first_ts=item.first_ts,
            last_ts=item.last_ts,
            sources=[str(ev_file)],
        )
        messages = []
        raw_refs = []
        for rec, _raw_ev in _iter_events(str(ev_file), smeta, for_index=False, include_raw=True):
            messages.append(rec)
            raw_refs.append(
                {
                    "member": "raw/transcripts.tar.zst",
                    "entry": f"session-state/{sid}/events.jsonl",
                    "line": int(rec.locator.get("line", 0)),
                }
            )

        # Collect entire session-state/<id>/ directory
        for entry in collect_dir_entries(sdir, f"session-state/{sid}", category="sidecar"):
            sub_rel = entry.relpath.removeprefix(f"session-state/{sid}/")
            if sub_rel in ("workspace.yaml", "events.jsonl"):
                entry.category = "transcript"
            _add(entry)

        # Extract session-store.db rows if present
        for db_s in item.meta.get("session_store_dbs", []):
            dbp = Path(db_s)
            if not dbp.is_file():
                continue
            try:
                sconn = open_sqlite_readonly(dbp, cfg.cache_dir)
                try:
                    _add(
                        RawEntry(
                            relpath="session_store/ddl.json",
                            data=sqlite_dump_ddl(sconn),
                            category="transcript",
                        )
                    )
                    for tbl, col in (
                        ("sessions", "id"),
                        ("turns", "session_id"),
                        ("checkpoints", "session_id"),
                        ("session_files", "session_id"),
                        ("session_refs", "session_id"),
                    ):
                        if sqlite_table_exists(sconn, tbl) and col in sqlite_table_columns(sconn, tbl):
                            data, cnt = sqlite_dump_table_jsonl(sconn, tbl, f'"{col}" = ?', (sid,))
                            if cnt > 0:
                                _add(
                                    RawEntry(
                                        relpath=f"session_store/{tbl}.jsonl",
                                        data=data,
                                        category="transcript",
                                    )
                                )
                finally:
                    sconn.close()
                break
            except sqlite3.Error:
                continue

        meta_info = {
            "excluded_redundant": ["logs/process-*.log"],
            "native_archived": False,
            "orphan_subagent": False,
            "include_native_db": False,
            "restorable": True,
            "restore_spec": {
                "agent": self.agent,
                "copilot_kind": "cli",
                "root_session_id": sid,
            },
        }
        return (
            [CanonicalSessionInput(meta=smeta, messages=messages, raw_refs=raw_refs)],
            raw_entries,
            meta_info,
        )

    def purge_trees(
        self, items: list[ArchivePlanItem], cfg: Config, options: ArchiveOptions
    ) -> dict[str, Any]:
        purged_roots: list[str] = []
        skipped: list[dict[str, Any]] = []

        vscdb_removals: dict[Path, set[str]] = {}
        agent_host_removals: dict[Path, set[str]] = {}
        cli_store_removals: dict[Path, set[str]] = {}

        for item in items:
            sid = item.root_session_id
            reason = self.check_active(item, cfg, options)
            if reason:
                skipped.append({"root_session_id": sid, "reason": reason})
                continue

            kind = item.meta.get("kind")
            if kind == "vscode":
                ws_dir = Path(item.meta["ws_dir"])
                vscdb_s = item.meta.get("state_vscdb")
                vscdb = Path(vscdb_s) if vscdb_s else None
                # Double-check vscode.lock strictly before ANY mutation!
                lock_r = self._vscode_lock_reason(ws_dir, vscdb, options)
                if lock_r:
                    skipped.append({"root_session_id": sid, "reason": lock_r})
                    continue

                # Delete chatSessions/<id>.{jsonl,json} (NEVER workspace.json / meta.json!)
                for cf_s in item.meta.get("chat_files", []):
                    safe_unlink(Path(cf_s))
                ed_s = item.meta.get("editing_dir")
                if ed_s:
                    safe_rmtree(Path(ed_s))
                tr_s = item.meta.get("transcript_file")
                if tr_s:
                    safe_unlink(Path(tr_s))
                if vscdb is not None and vscdb.is_file():
                    vscdb_removals.setdefault(vscdb, set()).add(sid)
                ah_s = item.meta.get("agent_host_db")
                if ah_s and Path(ah_s).is_file():
                    agent_host_removals.setdefault(Path(ah_s), set()).add(sid)
                purged_roots.append(sid)

            elif kind == "cli":
                sdir = Path(item.meta["state_dir"])
                safe_rmtree(sdir)
                for db_s in item.meta.get("session_store_dbs", []):
                    dbp = Path(db_s)
                    if dbp.is_file():
                        cli_store_removals.setdefault(dbp, set()).add(sid)
                purged_roots.append(sid)

        # Atomic batch update of VS Code state.vscdb ItemTable JSON
        for vscdb, sids in vscdb_removals.items():
            conn = sqlite3.connect(str(vscdb), timeout=10)
            try:
                conn.execute("PRAGMA busy_timeout=5000")
                if not sqlite_table_exists(conn, "ItemTable"):
                    continue
                conn.execute("BEGIN IMMEDIATE")
                row = conn.execute(
                    "SELECT value FROM ItemTable WHERE key = 'chat.ChatSessionStore.index'"
                ).fetchone()
                if row and row[0]:
                    raw = row[0] if isinstance(row[0], str) else bytes(row[0]).decode("utf-8", errors="replace")
                    try:
                        doc = json.loads(raw)
                        entries = doc.get("entries") if isinstance(doc, dict) else None
                        if isinstance(entries, dict):
                            changed = False
                            for sid in sids:
                                if sid in entries:
                                    del entries[sid]
                                    changed = True
                            if changed:
                                new_val = json.dumps(doc, ensure_ascii=False, separators=(",", ":"))
                                conn.execute(
                                    "UPDATE ItemTable SET value = ? WHERE key = 'chat.ChatSessionStore.index'",
                                    (new_val,),
                                )
                    except ValueError:
                        pass

                # Also clean agentSessions.state.cache if present
                arow = conn.execute(
                    "SELECT value FROM ItemTable WHERE key = 'agentSessions.state.cache'"
                ).fetchone()
                if arow and arow[0]:
                    raw_a = (
                        arow[0]
                        if isinstance(arow[0], str)
                        else bytes(arow[0]).decode("utf-8", errors="replace")
                    )
                    try:
                        adoc = json.loads(raw_a)
                        changed_a = False
                        if isinstance(adoc, dict):
                            for k in list(adoc.keys()):
                                if any(sid in k for sid in sids):
                                    del adoc[k]
                                    changed_a = True
                        elif isinstance(adoc, list):
                            new_l = [
                                x
                                for x in adoc
                                if not (
                                    isinstance(x, dict)
                                    and any(
                                        sid in str(x.get(f) or "")
                                        for sid in sids
                                        for f in ("id", "sessionId", "resource")
                                    )
                                )
                            ]
                            if len(new_l) != len(adoc):
                                adoc = new_l
                                changed_a = True
                        if changed_a:
                            conn.execute(
                                "UPDATE ItemTable SET value = ? WHERE key = 'agentSessions.state.cache'",
                                (json.dumps(adoc, ensure_ascii=False, separators=(",", ":")),),
                            )
                    except ValueError:
                        pass
                conn.commit()
            finally:
                conn.close()

        # Clean agent-host.db rows if present
        for ah_db, sids in agent_host_removals.items():
            conn = sqlite3.connect(str(ah_db), timeout=10)
            try:
                conn.execute("PRAGMA foreign_keys = ON")
                conn.execute("BEGIN IMMEDIATE")
                for tbl in (
                    "chat_row_mirror",
                    "session_chat_state",
                    "chats_v2",
                    "session_chats",
                    "sessions_v2",
                    "sessions",
                ):
                    if not sqlite_table_exists(conn, tbl):
                        continue
                    cols = sqlite_table_columns(conn, tbl)
                    id_cols = [
                        c for c in ("chat_id", "session_id", "id", "chat_uri", "session_uri") if c in cols
                    ]
                    for sid in sids:
                        for col in id_cols:
                            conn.execute(f'DELETE FROM "{tbl}" WHERE "{col}" LIKE ?', (f"%{sid}%",))
                conn.commit()
            finally:
                conn.close()

        # FK-ordered delete from Copilot CLI session-store.db (children before sessions!)
        for store_db, sids in cli_store_removals.items():
            slist = sorted(sids)
            conn = sqlite3.connect(str(store_db), timeout=10)
            try:
                conn.execute("PRAGMA foreign_keys = ON")
                conn.execute("PRAGMA busy_timeout=5000")
                conn.execute("BEGIN IMMEDIATE")
                for i in range(0, len(slist), 400):
                    chunk = slist[i : i + 400]
                    ph = ",".join("?" * len(chunk))
                    for tbl, col in (
                        ("search_index", "session_id"),
                        ("turns", "session_id"),
                        ("checkpoints", "session_id"),
                        ("session_files", "session_id"),
                        ("session_refs", "session_id"),
                        ("sessions", "id"),
                    ):
                        if sqlite_table_exists(conn, tbl):
                            conn.execute(f'DELETE FROM "{tbl}" WHERE "{col}" IN ({ph})', chunk)
                conn.commit()
            finally:
                conn.close()

        return {"purged_root_ids": purged_roots, "skipped": skipped}

    def restore_bundle(
        self,
        manifest: dict[str, Any],
        raw_dir: Path,
        cfg: Config,
        *,
        target_root: Path | None = None,
        force: bool = False,
    ) -> dict[str, Any]:
        # Inspect restore_spec from raw manifest to distinguish vscode vs cli
        rm = load_extracted_raw_manifest(raw_dir)
        rs = rm.get("restore_spec") or {}
        copilot_kind = str(rs.get("copilot_kind") or "") if isinstance(rs, dict) else ""
        ws_hash = str(rs.get("ws_hash") or "restored") if isinstance(rs, dict) else "restored"
        source_ws_dir = str(rs.get("source_ws_dir") or "") if isinstance(rs, dict) else ""

        if not copilot_kind:
            if find_extracted_file(raw_dir, f"session-state/{manifest.get('root_session_id', '')}/events.jsonl"):
                copilot_kind = "cli"
            else:
                copilot_kind = "vscode"

        restored: list[str] = []

        if copilot_kind == "vscode":
            if target_root is not None:
                ws_dest = (
                    target_root
                    if (target_root / "chatSessions").is_dir()
                    or (target_root / "state.vscdb").is_file()
                    or (target_root / "workspace.json").is_file()
                    or (target_root / "meta.json").is_file()
                    else target_root / "workspaceStorage" / ws_hash
                )
            elif source_ws_dir:
                ws_dest = Path(source_ws_dir)
            else:
                base = cfg.provider_path("copilot")
                if base is None:
                    raise ArchiveError("no target root for copilot vscode restore")
                ws_dest = base / "workspaceStorage" / ws_hash

            # Refuse state.vscdb mutation if vscode.lock active!
            vscdb = ws_dest / "state.vscdb"
            lock_r = self._vscode_lock_reason(ws_dest, vscdb if vscdb.is_file() else None, ArchiveOptions())
            if lock_r:
                raise ArchiveActiveSessionError(lock_r)

            ws_dest.mkdir(parents=True, exist_ok=True)
            for rel, src_path in iter_extracted_files(raw_dir):
                if rel.startswith(("vscdb/", "agent_host/")):
                    continue
                if rel in ("workspace.json", "meta.json"):
                    dst = ws_dest / rel
                    if not dst.exists():
                        copy_restored_file(src_path, dst, force=True)
                        restored.append(str(dst))
                    continue
                dst = ws_dest / rel
                copy_restored_file(src_path, dst, force=force)
                restored.append(str(dst))

            # Upsert chat.ChatSessionStore.index entry back into state.vscdb
            vsc_slice = find_extracted_file(raw_dir, "vscdb/chat_session_index.json")
            if vsc_slice is not None and vscdb.is_file():
                try:
                    sdoc = json.loads(vsc_slice.read_text(encoding="utf-8"))
                    rsid = str(sdoc.get("session_id") or "")
                    rentry = sdoc.get("entry")
                    if rsid and isinstance(rentry, dict):
                        conn = sqlite3.connect(str(vscdb), timeout=10)
                        try:
                            if sqlite_table_exists(conn, "ItemTable"):
                                conn.execute("BEGIN IMMEDIATE")
                                row = conn.execute(
                                    "SELECT value FROM ItemTable WHERE key = 'chat.ChatSessionStore.index'"
                                ).fetchone()
                                if row and row[0]:
                                    raw = (
                                        row[0]
                                        if isinstance(row[0], str)
                                        else bytes(row[0]).decode("utf-8", errors="replace")
                                    )
                                    idoc = json.loads(raw)
                                else:
                                    idoc = {"version": 1, "entries": {}}
                                idoc.setdefault("entries", {})[rsid] = rentry
                                conn.execute(
                                    "INSERT OR REPLACE INTO ItemTable(key, value) VALUES('chat.ChatSessionStore.index', ?)",
                                    (json.dumps(idoc, ensure_ascii=False, separators=(",", ":")),),
                                )
                                conn.commit()
                                restored.append(str(vscdb))
                        finally:
                            conn.close()
                except (OSError, ValueError, sqlite3.Error):
                    pass

            return {"restored_paths": restored, "target_root": str(ws_dest), "copilot_kind": "vscode"}

        # Copilot CLI restore
        dest = target_root or cfg.provider_path("copilot")
        if dest is None:
            raise ArchiveError("no target root for copilot CLI restore")
        dest.mkdir(parents=True, exist_ok=True)
        for rel, src_path in iter_extracted_files(raw_dir):
            if rel.startswith("session_store/"):
                continue
            dst = dest / rel
            copy_restored_file(src_path, dst, force=force)
            restored.append(str(dst))

        # Restore session-store.db rows (parent `sessions` before children!)
        store_db = dest / "session-store.db"
        sess_dump = find_extracted_file(raw_dir, "session_store/sessions.jsonl")
        if sess_dump is not None and (store_db.is_file() or find_extracted_file(raw_dir, "session_store/ddl.json")):
            conn = sqlite3.connect(str(store_db), timeout=10)
            try:
                ddl = find_extracted_file(raw_dir, "session_store/ddl.json")
                if ddl is not None:
                    sqlite_apply_ddl(conn, ddl.read_bytes())
                conn.execute("PRAGMA foreign_keys = ON")
                conn.execute("BEGIN IMMEDIATE")
                for tbl in ("sessions", "turns", "checkpoints", "session_files", "session_refs"):
                    tf = find_extracted_file(raw_dir, f"session_store/{tbl}.jsonl")
                    if tf is not None:
                        sqlite_insert_jsonl_rows(conn, tbl, tf.read_bytes(), force=force)
                conn.commit()
                restored.append(str(store_db))
            finally:
                conn.close()

        return {"restored_paths": restored, "target_root": str(dest), "copilot_kind": "cli"}
