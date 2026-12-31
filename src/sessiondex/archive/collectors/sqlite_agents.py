"""Lossless archivers for SQLite-backed agents: ZCode and OpenCode.

Implements:
- Owned session tree BFS (strictly excluding ZCode ``task_type='fork'``!)
- Cross-session ``zcode-artifact://<sid>/`` reference protection
- Open-FD / runtime presence / active work guards
- Full multi-table JSONL + DDL export & topological FK-safe restore
- OpenCode ``event`` / ``event_sequence`` deletion + ``tool-output/`` cleanup
- Single-batch offline ``VACUUM INTO`` -> integrity/FK verification -> atomic swap -> WAL re-enable
"""
from __future__ import annotations

import re
import sqlite3
from pathlib import Path
from typing import Any, Sequence

import orjson

from ...config import Config
from ...model import MessageRecord, SessionMeta, ToolCall, UsageStats
from ...provider.base import parse_usage_dict, summarize_input
from ...provider.sqlite_provider import connect_readonly
from ..errors import ArchiveActiveSessionError, ArchiveError
from ..format import CanonicalSessionInput, RawEntry
from .base import (
    AgentArchiver,
    ArchiveOptions,
    ArchivePlanItem,
    CacheAdvisory,
    check_open_fds_for_paths,
    collect_dir_entries,
    collect_file_entry,
    copy_restored_file,
    dir_size_bytes,
    find_extracted_file,
    is_recent_mtime,
    is_recent_ts_ms,
    iter_extracted_files,
    max_mtime_ns,
    open_sqlite_readonly,
    path_fingerprint,
    pid_is_alive,
    register_archiver,
    safe_rmtree,
    safe_unlink,
    sqlite_apply_ddl,
    sqlite_compact_into,
    sqlite_dump_ddl,
    sqlite_dump_table_jsonl,
    sqlite_insert_jsonl_rows,
    sqlite_table_columns,
    sqlite_table_exists,
)

ZCODE_OWNED_CHILD_TASK_TYPES = frozenset(
    {
        "subagent_child",
        "selection_side_chat",
        "workflow_child",
        "nested_workflow_child",
    }
)

_ZCODE_ARTIFACT_URI_RE = re.compile(r"zcode-artifact://([^/\s\"'<>]+)/([^\s\"'<>\\]+)")
_OPENCODE_TOOL_OUT_RE = re.compile(r"tool-output/(tool_[A-Za-z0-9_-]+)")


# ---------------------------------------------------------------------------
# Shared SQLite Canonical Loader (handles sequence ordering & full output)
# ---------------------------------------------------------------------------


def _table_has_fk_to(conn: sqlite3.Connection, table: str, target_table: str) -> bool:
    try:
        for row in conn.execute(f'PRAGMA foreign_key_list("{table}")').fetchall():
            if str(row[2]) == target_table:
                return True
    except sqlite3.Error:
        pass
    return False


def _load_sqlite_session_messages(
    conn: sqlite3.Connection,
    agent: str,
    db_path: Path,
    session_meta: SessionMeta,
    *,
    opencode_tool_output_dir: Path | None = None,
) -> tuple[list[MessageRecord], list[dict[str, Any]], list[dict[str, Any]]]:
    """Load untruncated canonical MessageRecords for one ZCode/OpenCode session."""
    msg_cols = set(sqlite_table_columns(conn, "message"))
    part_cols = set(sqlite_table_columns(conn, "part"))

    if "sequence" in msg_cols:
        msg_order = "ORDER BY COALESCE(sequence, rowid), time_created, id"
    else:
        msg_order = "ORDER BY rowid"

    if "sequence" in part_cols and "time_created" in part_cols:
        part_order = "ORDER BY COALESCE(sequence, rowid), time_created, id"
    else:
        part_order = "ORDER BY rowid"

    msg_rows = conn.execute(
        f"SELECT rowid, id, session_id, time_created, data FROM message "
        f"WHERE session_id = ? {msg_order}",
        (session_meta.session_id,),
    ).fetchall()

    messages: list[MessageRecord] = []
    raw_refs: list[dict[str, Any]] = []
    extras: list[dict[str, Any]] = []

    for msg_idx, row in enumerate(msg_rows):
        message_id = str(row["id"])
        try:
            data = orjson.loads(row["data"]) if row["data"] else {}
        except orjson.JSONDecodeError:
            data = {}
        if not isinstance(data, dict):
            continue
        role = data.get("role")
        if role not in ("user", "assistant"):
            continue

        ts = 0
        time_obj = data.get("time")
        if isinstance(time_obj, dict):
            ts = int(time_obj.get("created") or 0)
        if not ts and row["time_created"] is not None:
            ts = int(row["time_created"])

        cwd = ""
        path_obj = data.get("path")
        if isinstance(path_obj, dict):
            cwd = str(path_obj.get("cwd") or "")
        snapshot = data.get("contextSnapshot")
        if not cwd and isinstance(snapshot, dict):
            env = snapshot.get("envInfo")
            if isinstance(env, dict):
                cwd = str(env.get("cwd") or "")
        if not cwd:
            cwd = session_meta.cwd

        model_name = str(data.get("modelId") or data.get("modelID") or "")
        if not model_name and isinstance(data.get("model"), str):
            model_name = str(data["model"])
        if not model_name and isinstance(data.get("modelSelection"), dict):
            sel = data["modelSelection"]
            model_name = str(sel.get("modelId") or sel.get("modelID") or "")
        if not model_name and isinstance(data.get("model"), dict):
            mobj = data["model"]
            model_name = str(mobj.get("modelID") or mobj.get("modelId") or mobj.get("id") or "")

        texts: list[str] = []
        reasoning: list[str] = []
        tools: list[ToolCall] = []
        step_usage = UsageStats()

        part_rows = conn.execute(
            f"SELECT data FROM part WHERE message_id = ? {part_order}",
            (message_id,),
        ).fetchall()
        for prow in part_rows:
            try:
                pdata = orjson.loads(prow["data"]) if prow["data"] else {}
            except orjson.JSONDecodeError:
                continue
            if not isinstance(pdata, dict):
                continue
            ptype = pdata.get("type")
            if ptype == "text" and isinstance(pdata.get("text"), str):
                texts.append(pdata["text"])
            elif ptype == "reasoning" and isinstance(pdata.get("text"), str):
                reasoning.append(pdata["text"])
            elif ptype == "step-finish":
                raw_cost = pdata.get("cost")
                cost_val = (
                    float(raw_cost)
                    if isinstance(raw_cost, (int, float))
                    and not isinstance(raw_cost, bool)
                    and raw_cost > 0
                    else None
                )
                u = parse_usage_dict(
                    pdata.get("tokens") or pdata.get("usage"),
                    cost_usd=cost_val,
                    input_includes_cache=False,
                )
                step_usage.add(u)
            elif ptype == "tool":
                state = pdata.get("state") or {}
                raw_input = state.get("input") if isinstance(state, dict) else None
                call = ToolCall(
                    name=str(pdata.get("tool") or ""),
                    input_summary=summarize_input(raw_input),
                    input=raw_input,
                    call_id=str(pdata.get("callID") or pdata.get("callId") or ""),
                )
                if isinstance(state, dict):
                    out = state.get("output")
                    err = state.get("error")
                    if out is None and err:
                        out = f"error: {err}"
                    out_s = out if isinstance(out, str) else ("" if out is None else str(out))
                    # Hydrate OpenCode spilled tool-output/tool_* files into canonical output
                    if opencode_tool_output_dir is not None and out_s:
                        m = _OPENCODE_TOOL_OUT_RE.search(out_s)
                        if m:
                            spill = opencode_tool_output_dir / m.group(1)
                            if spill.is_file():
                                try:
                                    out_s = spill.read_text(encoding="utf-8", errors="replace")
                                except OSError:
                                    pass
                    call.output = out_s
                    call.result_preview = out_s[:500]
                    if state.get("status") == "error" or bool(err):
                        call.is_error = True
                tools.append(call)

        usage: UsageStats | None = step_usage if step_usage.has_data() else None
        if usage is None and role == "assistant":
            raw_cost = data.get("cost")
            cost_val = (
                float(raw_cost)
                if isinstance(raw_cost, (int, float))
                and not isinstance(raw_cost, bool)
                and raw_cost > 0
                else None
            )
            usage = parse_usage_dict(
                data.get("tokens") or data.get("usage"),
                cost_usd=cost_val,
                input_includes_cache=False,
            )

        rec = MessageRecord(
            agent=agent,
            session_id=session_meta.session_id,
            ts_ms=ts,
            role=role,
            text="\n".join(t for t in texts if t),
            reasoning="\n".join(r for r in reasoning if r),
            tools=tools,
            locator={
                "kind": "sqlite",
                "agent": agent,
                "db": str(db_path),
                "message_id": message_id,
            },
            subagent=session_meta.subagent,
            cwd=cwd,
            model=model_name,
            usage=usage,
        )
        messages.append(rec)
        raw_refs.append(
            {
                "member": "raw/transcripts.tar.zst",
                "entry": "db/message.jsonl",
                "message_id": message_id,
                "line": msg_idx + 1,
            }
        )
        extra: dict[str, Any] = {"native_msg_id": message_id}
        if data.get("parentID"):
            extra["parent_msg_id"] = data["parentID"]
        if data.get("finish"):
            extra["finish_reason"] = data["finish"]
        if data.get("synthetic") is not None:
            extra["synthetic"] = bool(data["synthetic"])
        extras.append(extra)

    return messages, raw_refs, extras


def _topological_session_sort(rows: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """Sort session dicts so every parent precedes its children."""
    by_id = {str(r.get("id")): r for r in rows if r.get("id")}
    depth_cache: dict[str, int] = {}

    def _depth(sid: str, visiting: set[str]) -> int:
        if sid in depth_cache:
            return depth_cache[sid]
        if sid in visiting:
            return 0
        visiting.add(sid)
        row = by_id.get(sid)
        pid = str(row.get("parent_id") or "") if row else ""
        d = (1 + _depth(pid, visiting)) if (pid and pid in by_id) else 0
        visiting.remove(sid)
        depth_cache[sid] = d
        return d

    return sorted(
        rows,
        key=lambda r: (
            _depth(str(r.get("id") or ""), set()),
            int(r.get("time_created") or 0),
            str(r.get("id") or ""),
        ),
    )


def _db_fingerprints_no_shm(db_path: Path) -> dict[str, tuple[int, int]]:
    """Record fingerprints for ``db`` and ``-wal`` (deliberately omitting ``-shm``)."""
    fps: dict[str, tuple[int, int]] = {}
    for p in (db_path, db_path.with_name(db_path.name + "-wal")):
        fp = path_fingerprint(p)
        if fp is not None:
            fps[str(p)] = fp
    return fps


# ---------------------------------------------------------------------------
# 5. ZCode Archiver
# ---------------------------------------------------------------------------


def _zcode_dirs(db_path: Path) -> tuple[Path, Path, Path | None]:
    """Derive ``(zcode_root, cli_dir, tasks_index_db)`` for real or test layouts."""
    if db_path.parent.name == "db" and db_path.parent.parent.name == "cli":
        cli_dir = db_path.parent.parent
        zcode_root = cli_dir.parent
    else:
        zcode_root = db_path.parent
        cli_dir = (zcode_root / "cli") if (zcode_root / "cli").is_dir() else zcode_root

    tasks_db: Path | None = None
    for cand in (zcode_root / "v2" / "tasks-index.sqlite", zcode_root / "tasks-index.sqlite"):
        if cand.is_file():
            tasks_db = cand
            break
    return zcode_root, cli_dir, tasks_db


@register_archiver
class ZcodeArchiver(AgentArchiver):
    agent = "zcode"

    def _db_path(self, cfg: Config) -> Path | None:
        p = cfg.provider_path("zcode")
        return p if p is not None and p.is_file() else None

    def _sibling_paths_for_sid(self, cli_dir: Path, sid: str) -> list[Path]:
        cands = [
            cli_dir / "artifacts" / sid,
            cli_dir / "agents" / sid,
            cli_dir / "exec" / sid,
            cli_dir / "sessions" / sid,
            cli_dir / "image-cache" / sid,
            cli_dir / "debug" / f"model-io-{sid}.jsonl",
            cli_dir / "rollout" / f"model-io-{sid}.jsonl",
        ]
        return [p for p in cands if p.exists()]

    def _tasks_index_archived_set(self, tasks_db: Path | None, cache_dir: Path | None) -> set[str]:
        if tasks_db is None or not tasks_db.is_file():
            return set()
        archived: set[str] = set()
        try:
            conn = open_sqlite_readonly(tasks_db, cache_dir)
            try:
                if sqlite_table_exists(conn, "tasks"):
                    cols = set(sqlite_table_columns(conn, "tasks"))
                    if "task_id" in cols and "archived" in cols:
                        for row in conn.execute(
                            "SELECT task_id FROM tasks WHERE archived = 1"
                        ).fetchall():
                            if row[0]:
                                archived.add(str(row[0]))
            finally:
                conn.close()
        except sqlite3.Error:
            pass
        return archived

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
        db_path = self._db_path(cfg)
        if db_path is None:
            return []
        zcode_root, cli_dir, tasks_db = _zcode_dirs(db_path)
        ti_archived = self._tasks_index_archived_set(tasks_db, cfg.cache_dir)

        conn = connect_readonly(db_path, cfg.cache_dir)
        try:
            if not sqlite_table_exists(conn, "session"):
                return []
            cols = set(sqlite_table_columns(conn, "session"))
            wanted = [
                c
                for c in (
                    "id",
                    "directory",
                    "title",
                    "time_created",
                    "time_updated",
                    "task_type",
                    "parent_id",
                    "time_archived",
                    "time_deleted",
                )
                if c in cols
            ]
            rows = conn.execute(f"SELECT {', '.join(wanted)} FROM session").fetchall()
            if not rows:
                return []

            sessions: dict[str, dict[str, Any]] = {}
            for r in rows:
                sid = str(r["id"])
                sessions[sid] = {
                    "id": sid,
                    "directory": str(r["directory"] or "") if "directory" in cols else "",
                    "title": str(r["title"] or "") if "title" in cols else "",
                    "time_created": int(r["time_created"] or 0) if "time_created" in cols else 0,
                    "time_updated": int(r["time_updated"] or 0) if "time_updated" in cols else 0,
                    "task_type": str(r["task_type"] or "interactive") if "task_type" in cols else "interactive",
                    "parent_id": str(r["parent_id"] or "") if "parent_id" in cols else "",
                    "time_archived": int(r["time_archived"] or 0) if "time_archived" in cols else 0,
                    "time_deleted": int(r["time_deleted"] or 0) if "time_deleted" in cols else 0,
                }

            # Read session_task_link if present
            task_links: dict[str, set[str]] = {}
            if sqlite_table_exists(conn, "session_task_link"):
                lcols = set(sqlite_table_columns(conn, "session_task_link"))
                if {"parent_session_id", "child_session_id"}.issubset(lcols):
                    for lr in conn.execute(
                        "SELECT parent_session_id, child_session_id FROM session_task_link"
                    ).fetchall():
                        p_id = str(lr[0] or "")
                        c_id = str(lr[1] or "")
                        if p_id and c_id and p_id in sessions and c_id in sessions:
                            # Strictly exclude task_type == 'fork'!
                            if sessions[c_id]["task_type"] != "fork":
                                task_links.setdefault(p_id, set()).add(c_id)

            # Build owned parent -> children adjacency (STRICTLY EXCLUDING task_type='fork'!)
            children_map: dict[str, set[str]] = {sid: set() for sid in sessions}
            owned_child_set: set[str] = set()

            for sid, info in sessions.items():
                ttype = info["task_type"]
                pid = info["parent_id"]
                if ttype == "fork":
                    # Forks are ALWAYS independent roots!
                    continue
                is_owned_type = (
                    ttype in ZCODE_OWNED_CHILD_TASK_TYPES
                    or sid.startswith("sess_subagent")
                )
                if pid and pid in sessions and is_owned_type:
                    children_map[pid].add(sid)
                    owned_child_set.add(sid)

            for p_id, c_set in task_links.items():
                for c_id in c_set:
                    if c_id != p_id and sessions[c_id]["task_type"] != "fork":
                        children_map[p_id].add(c_id)
                        owned_child_set.add(c_id)

            # Resolve owned trees first so single-session lookups avoid full-table size scans
            roots = [sid for sid in sorted(sessions) if sid not in owned_child_set]
            selected_trees: list[tuple[str, list[str]]] = []
            target_sids: set[str] = set()
            for root_id in roots:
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
                    if root_id not in session_ids and not any(sid in session_ids for sid in tree_ids):
                        continue
                selected_trees.append((root_id, tree_ids))
                target_sids.update(tree_ids)

            if not selected_trees:
                return []

            # Compute per-session DB payload size estimate (scoped to target_sids when filtered)
            db_bytes_by_sid: dict[str, int] = {}
            if session_ids is not None:
                target_list = sorted(target_sids)
                for i in range(0, len(target_list), 400):
                    chunk = target_list[i : i + 400]
                    ph = ",".join("?" for _ in chunk)
                    if sqlite_table_exists(conn, "message"):
                        for mr in conn.execute(
                            f"SELECT session_id, COALESCE(SUM(LENGTH(data)), 0) FROM message WHERE session_id IN ({ph}) GROUP BY session_id",
                            chunk,
                        ).fetchall():
                            if mr[0]:
                                db_bytes_by_sid[str(mr[0])] = db_bytes_by_sid.get(str(mr[0]), 0) + int(mr[1] or 0)
                    if sqlite_table_exists(conn, "part"):
                        pcols = set(sqlite_table_columns(conn, "part"))
                        if "session_id" in pcols:
                            q = f"SELECT session_id, COALESCE(SUM(LENGTH(data)), 0) FROM part WHERE session_id IN ({ph}) GROUP BY session_id"
                        else:
                            q = (
                                "SELECT m.session_id, COALESCE(SUM(LENGTH(p.data)), 0) "
                                f"FROM part p JOIN message m ON p.message_id = m.id WHERE m.session_id IN ({ph}) GROUP BY m.session_id"
                            )
                        for pr in conn.execute(q, chunk).fetchall():
                            if pr[0]:
                                db_bytes_by_sid[str(pr[0])] = db_bytes_by_sid.get(str(pr[0]), 0) + int(pr[1] or 0)
            else:
                if sqlite_table_exists(conn, "message"):
                    for mr in conn.execute(
                        "SELECT session_id, COALESCE(SUM(LENGTH(data)), 0) FROM message GROUP BY session_id"
                    ).fetchall():
                        if mr[0]:
                            db_bytes_by_sid[str(mr[0])] = db_bytes_by_sid.get(str(mr[0]), 0) + int(mr[1] or 0)
                if sqlite_table_exists(conn, "part"):
                    pcols = set(sqlite_table_columns(conn, "part"))
                    if "session_id" in pcols:
                        q = "SELECT session_id, COALESCE(SUM(LENGTH(data)), 0) FROM part GROUP BY session_id"
                    else:
                        q = (
                            "SELECT m.session_id, COALESCE(SUM(LENGTH(p.data)), 0) "
                            "FROM part p JOIN message m ON p.message_id = m.id GROUP BY m.session_id"
                        )
                    for pr in conn.execute(q).fetchall():
                        if pr[0]:
                            db_bytes_by_sid[str(pr[0])] = db_bytes_by_sid.get(str(pr[0]), 0) + int(pr[1] or 0)
        finally:
            conn.close()

        db_fps = _db_fingerprints_no_shm(db_path)
        items: list[ArchivePlanItem] = []

        for root_id, tree_ids in selected_trees:

            rinfo = sessions[root_id]
            orphan_sub = (
                rinfo["task_type"] in ZCODE_OWNED_CHILD_TASK_TYPES
                or root_id.startswith("sess_subagent")
            ) and bool(rinfo["parent_id"]) and rinfo["parent_id"] not in sessions
            native_arch = bool(rinfo["time_archived"]) or (root_id in ti_archived)

            first_ts = rinfo["time_created"]
            last_ts = rinfo["time_updated"] or rinfo["time_created"]
            est_bytes = 0
            fps = dict(db_fps)
            for sid in tree_ids:
                sinfo = sessions[sid]
                if sinfo["time_created"] and (not first_ts or sinfo["time_created"] < first_ts):
                    first_ts = sinfo["time_created"]
                if sinfo["time_updated"] > last_ts:
                    last_ts = sinfo["time_updated"]
                est_bytes += db_bytes_by_sid.get(sid, 0)
                for sp in self._sibling_paths_for_sid(cli_dir, sid):
                    est_bytes += dir_size_bytes(sp)
                    if sp.is_file():
                        fp = path_fingerprint(sp)
                        if fp is not None:
                            fps[str(sp)] = fp

            items.append(
                ArchivePlanItem(
                    agent=self.agent,
                    root_session_id=root_id,
                    session_ids=tree_ids,
                    title=rinfo["title"],
                    cwd=rinfo["directory"],
                    first_ts=first_ts,
                    last_ts=last_ts,
                    estimated_bytes=est_bytes,
                    native_archived=native_arch,
                    orphan_subagent=orphan_sub,
                    source_fingerprints=fps,
                    meta={
                        "db_path": str(db_path),
                        "zcode_root": str(zcode_root),
                        "cli_dir": str(cli_dir),
                        "tasks_db": str(tasks_db) if tasks_db else "",
                        "root_task_type": rinfo["task_type"],
                        "forked_from": rinfo["parent_id"] if rinfo["task_type"] == "fork" else "",
                        "sessions_meta": {sid: sessions[sid] for sid in tree_ids},
                    },
                )
            )
        return items

    def begin_plan_batch(self, cfg: Config, options: ArchiveOptions) -> None:
        db_path = self._db_path(cfg)
        if db_path is None:
            return
        cache: dict[str, Any] = {
            "db_path": str(db_path),
            "fd_holders": None,
            "presence_reasons": {},
            "input_admitted": set(),
            "target_active": set(),
        }
        if not options.force_online_sqlite:
            wal = db_path.with_name(db_path.name + "-wal")
            cache["fd_holders"] = check_open_fds_for_paths([db_path, wal])
        conn = connect_readonly(db_path, cfg.cache_dir)
        try:
            if sqlite_table_exists(conn, "session_runtime_presence"):
                cols = set(sqlite_table_columns(conn, "session_runtime_presence"))
                if "session_id" in cols:
                    if "pid" in cols:
                        for row in conn.execute(
                            "SELECT session_id, pid FROM session_runtime_presence"
                        ).fetchall():
                            pid = row[1]
                            if isinstance(pid, int) and pid_is_alive(pid):
                                cache["presence_reasons"][str(row[0])] = (
                                    f"zcode session_runtime_presence live pid={pid} ({row[0]})"
                                )
                    else:
                        for row in conn.execute(
                            "SELECT session_id FROM session_runtime_presence"
                        ).fetchall():
                            cache["presence_reasons"][str(row[0])] = (
                                f"zcode session_runtime_presence active ({row[0]})"
                            )
            if sqlite_table_exists(conn, "session_input"):
                cols = set(sqlite_table_columns(conn, "session_input"))
                if {"session_id", "status"}.issubset(cols):
                    for row in conn.execute(
                        "SELECT session_id FROM session_input WHERE status = 'admitted'"
                    ).fetchall():
                        cache["input_admitted"].add(str(row[0]))
            if sqlite_table_exists(conn, "session_target"):
                cols = set(sqlite_table_columns(conn, "session_target"))
                if {"session_id", "status"}.issubset(cols):
                    for row in conn.execute(
                        "SELECT session_id FROM session_target WHERE status = 'active'"
                    ).fetchall():
                        cache["target_active"].add(str(row[0]))
        finally:
            conn.close()
        setattr(self, "_plan_active_cache", cache)

    def end_plan_batch(self) -> None:
        if hasattr(self, "_plan_active_cache"):
            delattr(self, "_plan_active_cache")

    def check_active(self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions) -> str:
        db_path = self._db_path(cfg)
        if db_path is None:
            return ""
        sids = list(item.session_ids)
        if not sids:
            return ""

        batch = getattr(self, "_plan_active_cache", None)
        if batch is not None and batch.get("db_path") == str(db_path):
            if not options.force_online_sqlite and batch.get("fd_holders"):
                return f"zcode db.sqlite open by live process {batch['fd_holders']}"
            pres = batch["presence_reasons"]
            for sid in sids:
                if sid in pres:
                    return pres[sid]
            for sid in sids:
                if sid in batch["input_admitted"]:
                    return f"zcode session_input status='admitted' ({sid})"
            for sid in sids:
                if sid in batch["target_active"]:
                    return f"zcode session_target status='active' ({sid})"
        else:
            # 1. Open-FD check on db.sqlite (refuse while live writer holds it unless force_online_sqlite)
            if not options.force_online_sqlite:
                wal = db_path.with_name(db_path.name + "-wal")
                holders = check_open_fds_for_paths([db_path, wal])
                if holders:
                    return f"zcode db.sqlite open by live process {holders}"

            # 2. DB-level active guards: session_runtime_presence, session_input, session_target
            conn = connect_readonly(db_path, cfg.cache_dir)
            try:
                ph = ",".join("?" * len(sids))
                if sqlite_table_exists(conn, "session_runtime_presence"):
                    cols = set(sqlite_table_columns(conn, "session_runtime_presence"))
                    if "session_id" in cols:
                        pid_col = "pid" if "pid" in cols else None
                        if pid_col:
                            for row in conn.execute(
                                f"SELECT session_id, pid FROM session_runtime_presence WHERE session_id IN ({ph})",
                                sids,
                            ).fetchall():
                                pid = row[1]
                                if isinstance(pid, int) and pid_is_alive(pid):
                                    return f"zcode session_runtime_presence live pid={pid} ({row[0]})"
                        else:
                            row = conn.execute(
                                f"SELECT session_id FROM session_runtime_presence WHERE session_id IN ({ph}) LIMIT 1",
                                sids,
                            ).fetchone()
                            if row:
                                return f"zcode session_runtime_presence active ({row[0]})"

                if sqlite_table_exists(conn, "session_input"):
                    cols = set(sqlite_table_columns(conn, "session_input"))
                    if {"session_id", "status"}.issubset(cols):
                        row = conn.execute(
                            f"SELECT session_id FROM session_input WHERE session_id IN ({ph}) AND status = 'admitted' LIMIT 1",
                            sids,
                        ).fetchone()
                        if row:
                            return f"zcode session_input status='admitted' ({row[0]})"

                if sqlite_table_exists(conn, "session_target"):
                    cols = set(sqlite_table_columns(conn, "session_target"))
                    if {"session_id", "status"}.issubset(cols):
                        row = conn.execute(
                            f"SELECT session_id FROM session_target WHERE session_id IN ({ph}) AND status = 'active' LIMIT 1",
                            sids,
                        ).fetchone()
                        if row:
                            return f"zcode session_target status='active' ({row[0]})"
            finally:
                conn.close()

        # 3. Timestamp / sibling file mtime grace window
        if is_recent_ts_ms(item.last_ts, options.active_grace_seconds):
            return f"zcode session updated within {options.active_grace_seconds}s grace window"
        cli_dir = Path(item.meta.get("cli_dir") or _zcode_dirs(db_path)[1])
        sibs: list[Path] = []
        for sid in sids:
            sibs.extend(self._sibling_paths_for_sid(cli_dir, sid))
        if sibs and is_recent_mtime(max_mtime_ns(sibs), options.active_grace_seconds):
            return f"zcode sibling files modified within {options.active_grace_seconds}s grace window"
        return ""

    def collect_tree(
        self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions
    ) -> tuple[list[CanonicalSessionInput], list[RawEntry], dict[str, Any]]:
        db_path = self._db_path(cfg)
        if db_path is None:
            raise ArchiveError("zcode db.sqlite not found")
        zcode_root, cli_dir, tasks_db = _zcode_dirs(db_path)
        sids = list(item.session_ids)
        sessions_meta = item.meta.get("sessions_meta") or {}

        canonical_sessions: list[CanonicalSessionInput] = []
        raw_entries: list[RawEntry] = []
        dumped_tables: list[str] = []
        dumped_ti_tables: list[str] = []

        conn = connect_readonly(db_path, cfg.cache_dir)
        try:
            # 1. Canonical sessions (root first, then owned descendants)
            for sid in sids:
                sinfo = sessions_meta.get(sid) or {}
                ttype = str(sinfo.get("task_type") or "interactive")
                is_sub = (sid != item.root_session_id) or item.orphan_subagent
                smeta = SessionMeta(
                    agent=self.agent,
                    session_id=sid,
                    title=str(sinfo.get("title") or ""),
                    cwd=str(sinfo.get("directory") or ""),
                    file_path=str(db_path),
                    first_ts=int(sinfo.get("time_created") or 0),
                    last_ts=int(sinfo.get("time_updated") or 0),
                    subagent=is_sub,
                    parent_session_id=str(sinfo.get("parent_id") or "") if is_sub else "",
                    sources=[str(db_path)],
                )
                msgs, rrefs, extras = _load_sqlite_session_messages(
                    conn, self.agent, db_path, smeta
                )
                canonical_sessions.append(
                    CanonicalSessionInput(
                        meta=smeta,
                        messages=msgs,
                        raw_refs=rrefs,
                        extra_per_msg=extras,
                        forked_from_session_id=str(sinfo.get("parent_id") or "")
                        if ttype == "fork"
                        else "",
                        subagent_kind=ttype if is_sub else "",
                    )
                )

            # 2. Schema DDL + ALL 14+ session-linked tables from db.sqlite
            raw_entries.append(
                RawEntry(relpath="db/ddl.json", data=sqlite_dump_ddl(conn), category="transcript")
            )
            ph = ",".join("?" * len(sids))

            def _dump(table: str, where_sql: str, params: Sequence[Any]) -> None:
                data, cnt = sqlite_dump_table_jsonl(conn, table, where_sql, params)
                if cnt > 0:
                    raw_entries.append(
                        RawEntry(relpath=f"db/{table}.jsonl", data=data, category="transcript")
                    )
                    dumped_tables.append(table)

            _dump("session", f"id IN ({ph})", sids)
            _dump("message", f"session_id IN ({ph})", sids)

            if sqlite_table_exists(conn, "part"):
                pcols = set(sqlite_table_columns(conn, "part"))
                if "session_id" in pcols:
                    _dump("part", f"session_id IN ({ph})", sids)
                else:
                    _dump(
                        "part",
                        f"message_id IN (SELECT id FROM message WHERE session_id IN ({ph}))",
                        sids,
                    )

            for tbl in (
                "session_entry",
                "session_input",
                "session_target",
                "todo",
                "model_usage",
                "tool_usage",
                "turn_usage",
                "input_history",
                "session_runtime_presence",
            ):
                if sqlite_table_exists(conn, tbl) and "session_id" in sqlite_table_columns(conn, tbl):
                    _dump(tbl, f"session_id IN ({ph})", sids)

            if sqlite_table_exists(conn, "session_task_link"):
                _dump(
                    "session_task_link",
                    f"child_session_id IN ({ph}) OR parent_session_id IN ({ph})",
                    sids + sids,
                )

            # workflow_* tables
            wf_run_ids: list[str] = []
            if sqlite_table_exists(conn, "workflow_run") and "parent_session_id" in sqlite_table_columns(
                conn, "workflow_run"
            ):
                _dump("workflow_run", f"parent_session_id IN ({ph})", sids)
                wf_run_ids = [
                    str(r[0])
                    for r in conn.execute(
                        f"SELECT id FROM workflow_run WHERE parent_session_id IN ({ph})", sids
                    ).fetchall()
                ]
            if sqlite_table_exists(conn, "workflow_activity"):
                if wf_run_ids:
                    wph = ",".join("?" * len(wf_run_ids))
                    _dump(
                        "workflow_activity",
                        f"run_id IN ({wph}) OR child_session_id IN ({ph})",
                        wf_run_ids + sids,
                    )
                elif "child_session_id" in sqlite_table_columns(conn, "workflow_activity"):
                    _dump("workflow_activity", f"child_session_id IN ({ph})", sids)
            if wf_run_ids and sqlite_table_exists(conn, "workflow_event"):
                wph = ",".join("?" * len(wf_run_ids))
                _dump("workflow_event", f"run_id IN ({wph})", wf_run_ids)

            # dwf_* tables
            dwf_run_ids: list[str] = []
            if sqlite_table_exists(conn, "dwf_run") and "parent_session_id" in sqlite_table_columns(
                conn, "dwf_run"
            ):
                _dump("dwf_run", f"parent_session_id IN ({ph})", sids)
                dwf_run_ids = [
                    str(r[0])
                    for r in conn.execute(
                        f"SELECT id FROM dwf_run WHERE parent_session_id IN ({ph})", sids
                    ).fetchall()
                ]
            if dwf_run_ids:
                dph = ",".join("?" * len(dwf_run_ids))
                for dtbl in ("dwf_actor", "dwf_node", "dwf_event"):
                    if sqlite_table_exists(conn, dtbl):
                        _dump(dtbl, f"run_id IN ({dph})", dwf_run_ids)
        finally:
            conn.close()

        # 3. Dump matching tasks-index.sqlite rows if present
        if tasks_db is not None and tasks_db.is_file():
            try:
                tconn = open_sqlite_readonly(tasks_db, cfg.cache_dir)
                try:
                    raw_entries.append(
                        RawEntry(
                            relpath="tasks_index/ddl.json",
                            data=sqlite_dump_ddl(tconn),
                            category="transcript",
                        )
                    )
                    ph = ",".join("?" * len(sids))
                    for tbl, col in (
                        ("tasks", "task_id"),
                        ("task_group_members", "task_id"),
                        ("task_group_admissions", "task_id"),
                        ("session_creation_commands", "session_id"),
                    ):
                        if sqlite_table_exists(tconn, tbl) and col in sqlite_table_columns(tconn, tbl):
                            data, cnt = sqlite_dump_table_jsonl(tconn, tbl, f"{col} IN ({ph})", sids)
                            if cnt > 0:
                                raw_entries.append(
                                    RawEntry(
                                        relpath=f"tasks_index/{tbl}.jsonl",
                                        data=data,
                                        category="transcript",
                                    )
                                )
                                dumped_ti_tables.append(tbl)
                    if sqlite_table_exists(tconn, "task_group_view_node_orders"):
                        vcols = set(sqlite_table_columns(tconn, "task_group_view_node_orders"))
                        if {"node_type", "node_key"}.issubset(vcols):
                            clauses = " OR ".join("node_key LIKE ?" for _ in sids)
                            params = [f'%"{sid}"]' for sid in sids]
                            data, cnt = sqlite_dump_table_jsonl(
                                tconn,
                                "task_group_view_node_orders",
                                f"node_type = 'task' AND ({clauses})",
                                params,
                            )
                            if cnt > 0:
                                raw_entries.append(
                                    RawEntry(
                                        relpath="tasks_index/task_group_view_node_orders.jsonl",
                                        data=data,
                                        category="transcript",
                                    )
                                )
                                dumped_ti_tables.append("task_group_view_node_orders")
                finally:
                    tconn.close()
            except sqlite3.Error:
                pass

        # 4. Collect sibling dirs & model-io logs
        seen_rel: set[str] = {e.relpath for e in raw_entries}

        def _add(entry: RawEntry | None) -> None:
            if entry is None or entry.relpath in seen_rel:
                return
            seen_rel.add(entry.relpath)
            raw_entries.append(entry)

        for sid in sids:
            for folder, cat in (
                ("artifacts", "sidecar"),
                ("agents", "sidecar"),
                ("exec", "sidecar"),
                ("sessions", "sidecar"),
                ("image-cache", "media"),
            ):
                sdir = cli_dir / folder / sid
                if sdir.is_dir() and not sdir.is_symlink():
                    for e in collect_dir_entries(sdir, f"cli/{folder}/{sid}", category=cat):
                        _add(e)
            for log_folder in ("debug", "rollout"):
                lf = cli_dir / log_folder / f"model-io-{sid}.jsonl"
                if lf.is_file() and not lf.is_symlink():
                    _add(collect_file_entry(lf, f"cli/{log_folder}/model-io-{sid}.jsonl", category="sidecar"))

        meta_info = {
            "excluded_redundant": ["cli/log/*", "cli/plugins/*", "server-*/*", "sandbox-*/*"],
            "native_archived": item.native_archived,
            "orphan_subagent": item.orphan_subagent,
            "include_native_db": False,
            "restorable": True,
            "restore_spec": {
                "agent": self.agent,
                "root_session_id": item.root_session_id,
                "session_ids": sids,
                "tables": dumped_tables,
                "tasks_index_tables": dumped_ti_tables,
            },
        }
        return canonical_sessions, raw_entries, meta_info

    def _scan_cross_session_artifact_refs(
        self, conn: sqlite3.Connection, purged_ids: set[str]
    ) -> dict[str, set[str]]:
        """Scan ALL remaining live sessions across ZCode tables for ``zcode-artifact://<sid>/<art>``."""
        retained: dict[str, set[str]] = {}
        if not purged_ids:
            return retained
        purged_list = sorted(purged_ids)
        ph = ",".join("?" * len(purged_list))

        def _scan_text(val: Any) -> None:
            if not isinstance(val, str) or "zcode-artifact://" not in val:
                return
            for ref_sid, ref_art in _ZCODE_ARTIFACT_URI_RE.findall(val):
                if ref_sid in purged_ids:
                    retained.setdefault(ref_sid, set()).add(ref_art)

        # (table, id_col_to_exclude, text_columns)
        scan_specs: list[tuple[str, str | None, list[str]]] = [
            ("part", "session_id", ["data"]),
            ("message", "session_id", ["data"]),
            ("session", "id", ["revert", "summary_diffs"]),
            ("session_input", "session_id", ["payload", "data", "content"]),
            ("session_entry", "session_id", ["data"]),
            ("input_history", "session_id", ["attachments", "content", "data"]),
            ("workflow_run", "parent_session_id", ["data", "input", "output", "context"]),
            ("workflow_activity", "child_session_id", ["data", "input", "output"]),
            ("workflow_event", None, ["data", "payload"]),
            ("dwf_run", "parent_session_id", ["data", "input", "output"]),
            ("dwf_actor", None, ["data"]),
            ("dwf_node", None, ["data"]),
            ("dwf_event", None, ["data", "payload"]),
        ]

        for table, excl_col, candidate_cols in scan_specs:
            if not sqlite_table_exists(conn, table):
                continue
            cols = set(sqlite_table_columns(conn, table))
            text_cols = [c for c in candidate_cols if c in cols]
            if not text_cols:
                continue
            col_sql = ", ".join(f'"{c}"' for c in text_cols)
            if table == "part" and "session_id" not in cols:
                sql = (
                    f"SELECT {col_sql} FROM part "
                    f"WHERE message_id NOT IN (SELECT id FROM message WHERE session_id IN ({ph}))"
                )
                params: Sequence[Any] = purged_list
            elif excl_col and excl_col in cols:
                sql = f'SELECT {col_sql} FROM "{table}" WHERE "{excl_col}" IS NULL OR "{excl_col}" NOT IN ({ph})'
                params = purged_list
            else:
                sql = f'SELECT {col_sql} FROM "{table}"'
                params = ()
            try:
                for row in conn.execute(sql, params):
                    for cell in row:
                        _scan_text(cell)
            except sqlite3.Error:
                continue
        return retained

    def purge_trees(
        self, items: list[ArchivePlanItem], cfg: Config, options: ArchiveOptions
    ) -> dict[str, Any]:
        db_path = self._db_path(cfg)
        if db_path is None:
            return {"purged_root_ids": [], "skipped": []}
        zcode_root, cli_dir, tasks_db = _zcode_dirs(db_path)

        # Open-FD guard before mutating SQLite
        if not options.force_online_sqlite:
            check_paths = [db_path, db_path.with_name(db_path.name + "-wal")]
            if tasks_db is not None:
                check_paths.extend([tasks_db, tasks_db.with_name(tasks_db.name + "-wal")])
            holders = check_open_fds_for_paths(check_paths)
            if holders:
                raise ArchiveActiveSessionError(
                    f"refusing zcode purge: live process holds SQLite DB open ({holders})"
                )

        eligible: list[ArchivePlanItem] = []
        skipped: list[dict[str, Any]] = []
        for item in items:
            reason = self.check_active(item, cfg, options)
            if reason:
                skipped.append({"root_session_id": item.root_session_id, "reason": reason})
            else:
                eligible.append(item)

        if not eligible:
            return {"purged_root_ids": [], "skipped": skipped}

        all_purged_sids = sorted({sid for it in eligible for sid in it.session_ids})
        all_purged_set = set(all_purged_sids)

        # 1. Cross-session zcode-artifact:// scan + batch DELETE in db.sqlite (NO tombstones!)
        conn = sqlite3.connect(str(db_path), timeout=10)
        try:
            conn.execute("PRAGMA foreign_keys = ON")
            conn.execute("PRAGMA busy_timeout = 10000")
            retained_artifacts = self._scan_cross_session_artifact_refs(conn, all_purged_set)

            msg_has_fk = _table_has_fk_to(conn, "message", "session")
            part_has_fk = _table_has_fk_to(conn, "part", "message")
            wf_act_fk = _table_has_fk_to(conn, "workflow_activity", "workflow_run")
            wf_ev_fk = _table_has_fk_to(conn, "workflow_event", "workflow_run")
            dwf_act_fk = _table_has_fk_to(conn, "dwf_actor", "dwf_run")

            for i in range(0, len(all_purged_sids), 400):
                chunk = all_purged_sids[i : i + 400]
                ph = ",".join("?" * len(chunk))
                conn.execute("BEGIN IMMEDIATE")
                if sqlite_table_exists(conn, "input_history"):
                    conn.execute(f"DELETE FROM input_history WHERE session_id IN ({ph})", chunk)
                if sqlite_table_exists(conn, "dwf_run"):
                    if not dwf_act_fk:
                        rids = [
                            r[0]
                            for r in conn.execute(
                                f"SELECT id FROM dwf_run WHERE parent_session_id IN ({ph})", chunk
                            ).fetchall()
                        ]
                        if rids:
                            rph = ",".join("?" * len(rids))
                            for dt in ("dwf_event", "dwf_node", "dwf_actor"):
                                if sqlite_table_exists(conn, dt):
                                    conn.execute(f'DELETE FROM "{dt}" WHERE run_id IN ({rph})', rids)
                    conn.execute(f"DELETE FROM dwf_run WHERE parent_session_id IN ({ph})", chunk)
                if sqlite_table_exists(conn, "workflow_run"):
                    if not (wf_act_fk and wf_ev_fk):
                        wids = [
                            r[0]
                            for r in conn.execute(
                                f"SELECT id FROM workflow_run WHERE parent_session_id IN ({ph})", chunk
                            ).fetchall()
                        ]
                        if wids:
                            wph = ",".join("?" * len(wids))
                            for wt in ("workflow_event", "workflow_activity"):
                                if sqlite_table_exists(conn, wt):
                                    conn.execute(f'DELETE FROM "{wt}" WHERE run_id IN ({wph})', wids)
                    conn.execute(f"DELETE FROM workflow_run WHERE parent_session_id IN ({ph})", chunk)
                if sqlite_table_exists(conn, "session_runtime_presence"):
                    conn.execute(
                        f"DELETE FROM session_runtime_presence WHERE session_id IN ({ph})", chunk
                    )
                if sqlite_table_exists(conn, "session_task_link"):
                    conn.execute(
                        f"DELETE FROM session_task_link WHERE child_session_id IN ({ph}) OR parent_session_id IN ({ph})",
                        chunk + chunk,
                    )
                # Explicit child cleanup ONLY when schema lacks ON DELETE CASCADE
                if not part_has_fk and sqlite_table_exists(conn, "part"):
                    pcols = set(sqlite_table_columns(conn, "part"))
                    if "session_id" in pcols:
                        conn.execute(f"DELETE FROM part WHERE session_id IN ({ph})", chunk)
                    else:
                        conn.execute(
                            f"DELETE FROM part WHERE message_id IN (SELECT id FROM message WHERE session_id IN ({ph}))",
                            chunk,
                        )
                if not msg_has_fk and sqlite_table_exists(conn, "message"):
                    conn.execute(f"DELETE FROM message WHERE session_id IN ({ph})", chunk)
                # Cascade-deleting parent session rows (NEVER writing session_purge 'deleted' tombstones!)
                conn.execute(f"DELETE FROM session WHERE id IN ({ph})", chunk)
                conn.commit()
        finally:
            conn.close()

        # 2. Clean tasks-index.sqlite (NEVER writing task_purge 'deleted' tombstones!)
        ti_modified = False
        if tasks_db is not None and tasks_db.is_file():
            tconn = sqlite3.connect(str(tasks_db), timeout=10)
            try:
                tconn.execute("PRAGMA foreign_keys = ON")
                tconn.execute("PRAGMA busy_timeout = 10000")
                for i in range(0, len(all_purged_sids), 400):
                    chunk = all_purged_sids[i : i + 400]
                    ph = ",".join("?" * len(chunk))
                    tconn.execute("BEGIN IMMEDIATE")
                    for tbl, col in (
                        ("task_group_members", "task_id"),
                        ("task_group_admissions", "task_id"),
                        ("session_creation_commands", "session_id"),
                    ):
                        if sqlite_table_exists(tconn, tbl) and col in sqlite_table_columns(tconn, tbl):
                            tconn.execute(f'DELETE FROM "{tbl}" WHERE "{col}" IN ({ph})', chunk)
                    if sqlite_table_exists(tconn, "task_group_view_node_orders"):
                        vcols = set(sqlite_table_columns(tconn, "task_group_view_node_orders"))
                        if {"node_type", "node_key"}.issubset(vcols):
                            for sid in chunk:
                                tconn.execute(
                                    "DELETE FROM task_group_view_node_orders "
                                    "WHERE node_type = 'task' AND node_key LIKE ?",
                                    (f'%"{sid}"]',),
                                )
                    if sqlite_table_exists(tconn, "automations") and "target_task_id" in sqlite_table_columns(
                        tconn, "automations"
                    ):
                        tconn.execute(
                            f"UPDATE automations SET target_task_id = NULL WHERE target_task_id IN ({ph})",
                            chunk,
                        )
                    if sqlite_table_exists(tconn, "off_peak_tasks") and "session_id" in sqlite_table_columns(
                        tconn, "off_peak_tasks"
                    ):
                        tconn.execute(
                            f"UPDATE off_peak_tasks SET session_id = NULL WHERE session_id IN ({ph})",
                            chunk,
                        )
                    if sqlite_table_exists(tconn, "tasks") and "task_id" in sqlite_table_columns(
                        tconn, "tasks"
                    ):
                        tconn.execute(f"DELETE FROM tasks WHERE task_id IN ({ph})", chunk)
                    tconn.commit()
                    ti_modified = True
            finally:
                tconn.close()

        # 3. Remove unreferenced sibling dirs (protecting cross-session retained artifacts!)
        retained_list: list[str] = []
        for sid in all_purged_sids:
            art_dir = cli_dir / "artifacts" / sid
            if art_dir.is_dir():
                keep_set = retained_artifacts.get(sid)
                if not keep_set:
                    safe_rmtree(art_dir)
                else:
                    # Keep ONLY files referenced via zcode-artifact://<sid>/<name>
                    for f in sorted(art_dir.rglob("*")):
                        if not f.is_file() and not f.is_symlink():
                            continue
                        rel = f.relative_to(art_dir).as_posix()
                        if rel in keep_set or f.name in keep_set or any(
                            rel.startswith(k.rstrip("/") + "/") for k in keep_set
                        ):
                            retained_list.append(f"zcode-artifact://{sid}/{rel}")
                        else:
                            safe_unlink(f)
                    # Prune any now-empty directories
                    for d in sorted(art_dir.rglob("*"), reverse=True):
                        if d.is_dir():
                            try:
                                d.rmdir()
                            except OSError:
                                pass

            for folder in ("agents", "exec", "sessions", "image-cache"):
                sdir = cli_dir / folder / sid
                if sdir.exists():
                    safe_rmtree(sdir)
            for log_folder in ("debug", "rollout"):
                lf = cli_dir / log_folder / f"model-io-{sid}.jsonl"
                safe_unlink(lf)

        # 4. Single batch VACUUM INTO compaction -> verify -> atomic swap -> WAL!
        db_compact = sqlite_compact_into(
            db_path,
            reenable_wal=True,
            check_open_fds=True,
            force_online=options.force_online_sqlite,
        )
        ti_compact = None
        if ti_modified and tasks_db is not None and tasks_db.is_file():
            ti_compact = sqlite_compact_into(
                tasks_db,
                reenable_wal=True,
                check_open_fds=True,
                force_online=options.force_online_sqlite,
            )

        return {
            "purged_root_ids": [it.root_session_id for it in eligible],
            "purged_session_ids": all_purged_sids,
            "skipped": skipped,
            "retained_artifacts": retained_list,
            "db_compaction": db_compact,
            "tasks_index_compaction": ti_compact,
        }

    def scan_caches(self, cfg: Config) -> list[CacheAdvisory]:
        db_path = self._db_path(cfg)
        if db_path is None:
            return []
        zcode_root, _, _ = _zcode_dirs(db_path)
        v2_dir = zcode_root / "v2"
        if not v2_dir.is_dir():
            return []
        advisories: list[CacheAdvisory] = []
        for entry in sorted(v2_dir.glob("repo-snapshot-quarantine*")):
            sz = dir_size_bytes(entry)
            if sz > 0:
                advisories.append(
                    CacheAdvisory(
                        id=f"zcode/v2/{entry.name}",
                        agent=self.agent,
                        path=entry,
                        bytes=sz,
                        description=f"ZCode legacy encrypted repo snapshot quarantine ({entry.name})",
                        safe_when_offline=True,
                    )
                )
        return advisories

    def restore_bundle(
        self,
        manifest: dict[str, Any],
        raw_dir: Path,
        cfg: Config,
        *,
        target_root: Path | None = None,
        force: bool = False,
    ) -> dict[str, Any]:
        if target_root is not None:
            if target_root.suffix in (".sqlite", ".db"):
                target_db = target_root
            else:
                target_db = target_root / "cli" / "db" / "db.sqlite"
        else:
            p = cfg.provider_path("zcode")
            if p is None:
                raise ArchiveError("no target db path for zcode restore")
            target_db = p

        zcode_root, cli_dir, tasks_db = _zcode_dirs(target_db)
        target_db.parent.mkdir(parents=True, exist_ok=True)
        restored_tables: dict[str, int] = {}

        conn = sqlite3.connect(str(target_db), timeout=10)
        try:
            ddl_file = find_extracted_file(raw_dir, "db/ddl.json")
            if ddl_file is not None:
                sqlite_apply_ddl(conn, ddl_file.read_bytes())

            conn.execute("PRAGMA foreign_keys = ON")
            conn.execute("PRAGMA busy_timeout = 10000")
            conn.execute("BEGIN IMMEDIATE")

            # Topological insert of session rows (parents before children!)
            sess_file = find_extracted_file(raw_dir, "db/session.jsonl")
            if sess_file is not None:
                sess_rows = [
                    orjson.loads(ln)
                    for ln in sess_file.read_bytes().splitlines()
                    if ln.strip()
                ]
                ordered_sess = _topological_session_sort(sess_rows)
                if force and sqlite_table_exists(conn, "session_purge"):
                    sids = [str(r["id"]) for r in ordered_sess if r.get("id")]
                    if sids:
                        ph = ",".join("?" * len(sids))
                        conn.execute(f"DELETE FROM session_purge WHERE session_id IN ({ph})", sids)
                ordered_bytes = b"".join(orjson.dumps(r) + b"\n" for r in ordered_sess)
                restored_tables["session"] = sqlite_insert_jsonl_rows(
                    conn, "session", ordered_bytes, force=force
                )

            # Insert remaining tables in strict FK order
            table_order = (
                "message",
                "part",
                "session_entry",
                "session_input",
                "session_target",
                "todo",
                "model_usage",
                "tool_usage",
                "turn_usage",
                "input_history",
                "workflow_run",
                "workflow_activity",
                "workflow_event",
                "dwf_run",
                "dwf_actor",
                "dwf_node",
                "dwf_event",
                "session_task_link",
            )
            for tbl in table_order:
                tf = find_extracted_file(raw_dir, f"db/{tbl}.jsonl")
                if tf is not None:
                    cnt = sqlite_insert_jsonl_rows(conn, tbl, tf.read_bytes(), force=force)
                    if cnt:
                        restored_tables[tbl] = cnt
            conn.commit()
        except sqlite3.IntegrityError as exc:
            conn.rollback()
            raise ArchiveError(f"zcode restore conflict (use force=True): {exc}") from None
        finally:
            conn.close()

        # Restore tasks-index.sqlite if dumped
        ti_ddl = find_extracted_file(raw_dir, "tasks_index/ddl.json")
        ti_tasks = find_extracted_file(raw_dir, "tasks_index/tasks.jsonl")
        if ti_tasks is not None:
            if tasks_db is None:
                tasks_db = zcode_root / "v2" / "tasks-index.sqlite"
            tasks_db.parent.mkdir(parents=True, exist_ok=True)
            tconn = sqlite3.connect(str(tasks_db), timeout=10)
            try:
                if ti_ddl is not None:
                    sqlite_apply_ddl(tconn, ti_ddl.read_bytes())
                tconn.execute("PRAGMA foreign_keys = ON")
                tconn.execute("BEGIN IMMEDIATE")
                for tbl in (
                    "tasks",
                    "task_group_members",
                    "task_group_admissions",
                    "session_creation_commands",
                    "task_group_view_node_orders",
                ):
                    tf = find_extracted_file(raw_dir, f"tasks_index/{tbl}.jsonl")
                    if tf is not None:
                        sqlite_insert_jsonl_rows(tconn, tbl, tf.read_bytes(), force=force)
                tconn.commit()
            finally:
                tconn.close()

        # Unpack sibling dirs under cli/
        restored_files: list[str] = []
        for rel, src_path in iter_extracted_files(raw_dir, prefix="cli"):
            sub_rel = rel.removeprefix("cli/")
            dst = cli_dir / sub_rel
            copy_restored_file(src_path, dst, force=force)
            restored_files.append(str(dst))

        return {
            "target_db": str(target_db),
            "restored_tables": restored_tables,
            "restored_files": restored_files,
        }


# ---------------------------------------------------------------------------
# 6. OpenCode Archiver
# ---------------------------------------------------------------------------


@register_archiver
class OpencodeArchiver(AgentArchiver):
    agent = "opencode"

    def _db_path(self, cfg: Config) -> Path | None:
        p = cfg.provider_path("opencode")
        return p if p is not None and p.is_file() else None

    def _referenced_tool_outputs(
        self, conn: sqlite3.Connection, session_ids: Sequence[str], tool_out_dir: Path
    ) -> list[str]:
        if not session_ids or not tool_out_dir.is_dir() or not sqlite_table_exists(conn, "part"):
            return []
        ph = ",".join("?" * len(session_ids))
        pcols = set(sqlite_table_columns(conn, "part"))
        if "session_id" in pcols:
            sql = f"SELECT data FROM part WHERE session_id IN ({ph})"
        else:
            sql = (
                f"SELECT p.data FROM part p JOIN message m ON p.message_id = m.id "
                f"WHERE m.session_id IN ({ph})"
            )
        names: set[str] = set()
        for (raw_data,) in conn.execute(sql, list(session_ids)):
            if isinstance(raw_data, str) and "tool-output/" in raw_data:
                for m in _OPENCODE_TOOL_OUT_RE.findall(raw_data):
                    if (tool_out_dir / m).is_file():
                        names.add(m)
        return sorted(names)

    def _matching_plans(
        self, data_dir: Path, sessions_meta: dict[str, dict[str, Any]]
    ) -> list[Path]:
        plans_dir = data_dir / "plans"
        if not plans_dir.is_dir():
            return []
        out: list[Path] = []
        seen: set[Path] = set()
        for sinfo in sessions_meta.values():
            slug = str(sinfo.get("slug") or "")
            created = int(sinfo.get("time_created") or 0)
            if slug and created:
                cand = plans_dir / f"{created}-{slug}.md"
                if cand.is_file() and cand not in seen:
                    seen.add(cand)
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
        session_ids: set[str] | None = None,
    ) -> list[ArchivePlanItem]:
        db_path = self._db_path(cfg)
        if db_path is None:
            return []
        data_dir = db_path.parent
        tool_out_dir = data_dir / "tool-output"

        conn = connect_readonly(db_path, cfg.cache_dir)
        try:
            if not sqlite_table_exists(conn, "session"):
                return []
            cols = set(sqlite_table_columns(conn, "session"))
            wanted = [
                c
                for c in (
                    "id",
                    "parent_id",
                    "project_id",
                    "slug",
                    "directory",
                    "title",
                    "time_created",
                    "time_updated",
                    "time_archived",
                )
                if c in cols
            ]
            rows = conn.execute(f"SELECT {', '.join(wanted)} FROM session").fetchall()
            if not rows:
                return []

            sessions: dict[str, dict[str, Any]] = {}
            for r in rows:
                sid = str(r["id"])
                sessions[sid] = {
                    "id": sid,
                    "parent_id": str(r["parent_id"] or "") if "parent_id" in cols else "",
                    "project_id": str(r["project_id"] or "") if "project_id" in cols else "",
                    "slug": str(r["slug"] or "") if "slug" in cols else "",
                    "directory": str(r["directory"] or "") if "directory" in cols else "",
                    "title": str(r["title"] or "") if "title" in cols else "",
                    "time_created": int(r["time_created"] or 0) if "time_created" in cols else 0,
                    "time_updated": int(r["time_updated"] or 0) if "time_updated" in cols else 0,
                    "time_archived": int(r["time_archived"] or 0) if "time_archived" in cols else 0,
                }

            # Recursive parent_id adjacency
            children_map: dict[str, set[str]] = {sid: set() for sid in sessions}
            child_set: set[str] = set()
            for sid, info in sessions.items():
                pid = info["parent_id"]
                if pid and pid in sessions and pid != sid:
                    children_map[pid].add(sid)
                    child_set.add(sid)

            # Estimate DB bytes per session
            db_bytes: dict[str, int] = {}
            if sqlite_table_exists(conn, "message"):
                for mr in conn.execute(
                    "SELECT session_id, COALESCE(SUM(LENGTH(data)), 0) FROM message GROUP BY session_id"
                ).fetchall():
                    if mr[0]:
                        db_bytes[str(mr[0])] = db_bytes.get(str(mr[0]), 0) + int(mr[1] or 0)
            if sqlite_table_exists(conn, "part"):
                pcols = set(sqlite_table_columns(conn, "part"))
                q = (
                    "SELECT session_id, COALESCE(SUM(LENGTH(data)), 0) FROM part GROUP BY session_id"
                    if "session_id" in pcols
                    else "SELECT m.session_id, COALESCE(SUM(LENGTH(p.data)), 0) FROM part p JOIN message m ON p.message_id = m.id GROUP BY m.session_id"
                )
                for pr in conn.execute(q).fetchall():
                    if pr[0]:
                        db_bytes[str(pr[0])] = db_bytes.get(str(pr[0]), 0) + int(pr[1] or 0)
            if options.include_opencode_events and sqlite_table_exists(conn, "event"):
                ecols = set(sqlite_table_columns(conn, "event"))
                if {"aggregate_id", "data"}.issubset(ecols):
                    for er in conn.execute(
                        "SELECT aggregate_id, COALESCE(SUM(LENGTH(data)), 0) FROM event GROUP BY aggregate_id"
                    ).fetchall():
                        if er[0]:
                            db_bytes[str(er[0])] = db_bytes.get(str(er[0]), 0) + int(er[1] or 0)

            db_fps = _db_fingerprints_no_shm(db_path)
            roots = [sid for sid in sorted(sessions) if sid not in child_set]
            items: list[ArchivePlanItem] = []

            for root_id in roots:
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

                rinfo = sessions[root_id]
                orphan_sub = bool(rinfo["parent_id"]) and rinfo["parent_id"] not in sessions
                first_ts = rinfo["time_created"]
                last_ts = rinfo["time_updated"] or rinfo["time_created"]
                est = 0
                for sid in tree_ids:
                    si = sessions[sid]
                    if si["time_created"] and (not first_ts or si["time_created"] < first_ts):
                        first_ts = si["time_created"]
                    if si["time_updated"] > last_ts:
                        last_ts = si["time_updated"]
                    est += db_bytes.get(sid, 0)

                ref_tools = self._referenced_tool_outputs(conn, tree_ids, tool_out_dir)
                fps = dict(db_fps)
                for tn in ref_tools:
                    tp = tool_out_dir / tn
                    est += dir_size_bytes(tp)
                    fp = path_fingerprint(tp)
                    if fp is not None:
                        fps[str(tp)] = fp

                tree_meta = {sid: sessions[sid] for sid in tree_ids}
                plans = self._matching_plans(data_dir, tree_meta)
                for pl in plans:
                    est += dir_size_bytes(pl)
                    fp = path_fingerprint(pl)
                    if fp is not None:
                        fps[str(pl)] = fp

                items.append(
                    ArchivePlanItem(
                        agent=self.agent,
                        root_session_id=root_id,
                        session_ids=tree_ids,
                        title=rinfo["title"],
                        cwd=rinfo["directory"],
                        first_ts=first_ts,
                        last_ts=last_ts,
                        estimated_bytes=est,
                        native_archived=bool(rinfo["time_archived"]),
                        orphan_subagent=orphan_sub,
                        source_fingerprints=fps,
                        meta={
                            "db_path": str(db_path),
                            "data_dir": str(data_dir),
                            "sessions_meta": tree_meta,
                            "tool_outputs": ref_tools,
                            "plans": [str(p) for p in plans],
                        },
                    )
                )
        finally:
            conn.close()
        return items

    def check_active(self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions) -> str:
        db_path = self._db_path(cfg)
        if db_path is None:
            return ""
        if not options.force_online_sqlite:
            wal = db_path.with_name(db_path.name + "-wal")
            holders = check_open_fds_for_paths([db_path, wal])
            if holders:
                return f"opencode.db open by live process {holders}"
        if is_recent_ts_ms(item.last_ts, options.active_grace_seconds):
            return f"opencode session updated within {options.active_grace_seconds}s grace window"
        return ""

    def collect_tree(
        self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions
    ) -> tuple[list[CanonicalSessionInput], list[RawEntry], dict[str, Any]]:
        db_path = self._db_path(cfg)
        if db_path is None:
            raise ArchiveError("opencode.db not found")
        data_dir = db_path.parent
        tool_out_dir = data_dir / "tool-output"
        sids = list(item.session_ids)
        sessions_meta = item.meta.get("sessions_meta") or {}

        canonical_sessions: list[CanonicalSessionInput] = []
        raw_entries: list[RawEntry] = []
        dumped_tables: list[str] = []
        excluded: list[str] = ["auth.json", "snapshot/*"]

        conn = connect_readonly(db_path, cfg.cache_dir)
        try:
            # 1. Canonical sessions (hydrating spilled tool-output/tool_* files!)
            for sid in sids:
                sinfo = sessions_meta.get(sid) or {}
                is_sub = (sid != item.root_session_id) or item.orphan_subagent
                smeta = SessionMeta(
                    agent=self.agent,
                    session_id=sid,
                    title=str(sinfo.get("title") or ""),
                    cwd=str(sinfo.get("directory") or ""),
                    file_path=str(db_path),
                    first_ts=int(sinfo.get("time_created") or 0),
                    last_ts=int(sinfo.get("time_updated") or 0),
                    subagent=is_sub,
                    parent_session_id=str(sinfo.get("parent_id") or "") if is_sub else "",
                    sources=[str(db_path)],
                )
                msgs, rrefs, extras = _load_sqlite_session_messages(
                    conn,
                    self.agent,
                    db_path,
                    smeta,
                    opencode_tool_output_dir=tool_out_dir,
                )
                canonical_sessions.append(
                    CanonicalSessionInput(
                        meta=smeta,
                        messages=msgs,
                        raw_refs=rrefs,
                        extra_per_msg=extras,
                        subagent_kind="subagent" if is_sub else "",
                    )
                )

            # 2. DDL + session-linked tables
            raw_entries.append(
                RawEntry(relpath="db/ddl.json", data=sqlite_dump_ddl(conn), category="transcript")
            )
            ph = ",".join("?" * len(sids))

            def _dump(table: str, where_sql: str, params: Sequence[Any]) -> None:
                data, cnt = sqlite_dump_table_jsonl(conn, table, where_sql, params)
                if cnt > 0:
                    raw_entries.append(
                        RawEntry(relpath=f"db/{table}.jsonl", data=data, category="transcript")
                    )
                    dumped_tables.append(table)

            # Dump matching project rows (for FK-clean restore)
            project_ids = sorted(
                {str(sinfo.get("project_id")) for sinfo in sessions_meta.values() if sinfo.get("project_id")}
            )
            if project_ids and sqlite_table_exists(conn, "project"):
                pph = ",".join("?" * len(project_ids))
                _dump("project", f"id IN ({pph})", project_ids)

            _dump("session", f"id IN ({ph})", sids)
            _dump("message", f"session_id IN ({ph})", sids)
            if sqlite_table_exists(conn, "part"):
                pcols = set(sqlite_table_columns(conn, "part"))
                if "session_id" in pcols:
                    _dump("part", f"session_id IN ({ph})", sids)
                else:
                    _dump(
                        "part",
                        f"message_id IN (SELECT id FROM message WHERE session_id IN ({ph}))",
                        sids,
                    )

            for tbl in (
                "todo",
                "session_share",
                "session_input",
                "session_message",
                "session_context_epoch",
            ):
                if sqlite_table_exists(conn, tbl) and "session_id" in sqlite_table_columns(conn, tbl):
                    _dump(tbl, f"session_id IN ({ph})", sids)

            # event & event_sequence ONLY when include_opencode_events=True!
            if options.include_opencode_events:
                for etbl in ("event_sequence", "event"):
                    if sqlite_table_exists(conn, etbl) and "aggregate_id" in sqlite_table_columns(
                        conn, etbl
                    ):
                        _dump(etbl, f"aggregate_id IN ({ph})", sids)
            else:
                excluded.extend(["event", "event_sequence"])

            # 3. Referenced tool-output/tool_* files
            ref_tools = self._referenced_tool_outputs(conn, sids, tool_out_dir)
            for tn in ref_tools:
                tp = tool_out_dir / tn
                entry = collect_file_entry(tp, f"tool-output/{tn}", category="sidecar")
                if entry is not None:
                    raw_entries.append(entry)
        finally:
            conn.close()

        # 4. Matching plans/*.md (NEVER auth.json or shared snapshot/!)
        for pl in self._matching_plans(data_dir, sessions_meta):
            entry = collect_file_entry(pl, f"plans/{pl.name}", category="sidecar")
            if entry is not None:
                raw_entries.append(entry)

        meta_info = {
            "excluded_redundant": excluded,
            "native_archived": item.native_archived,
            "orphan_subagent": item.orphan_subagent,
            "include_native_db": False,
            "restorable": True,
            "restore_spec": {
                "agent": self.agent,
                "root_session_id": item.root_session_id,
                "session_ids": sids,
                "tables": dumped_tables,
                "include_opencode_events": options.include_opencode_events,
            },
        }
        return canonical_sessions, raw_entries, meta_info

    def purge_trees(
        self, items: list[ArchivePlanItem], cfg: Config, options: ArchiveOptions
    ) -> dict[str, Any]:
        db_path = self._db_path(cfg)
        if db_path is None:
            return {"purged_root_ids": [], "skipped": []}
        data_dir = db_path.parent
        tool_out_dir = data_dir / "tool-output"

        if not options.force_online_sqlite:
            holders = check_open_fds_for_paths([db_path, db_path.with_name(db_path.name + "-wal")])
            if holders:
                raise ArchiveActiveSessionError(
                    f"refusing opencode purge: live process holds opencode.db open ({holders})"
                )

        eligible: list[ArchivePlanItem] = []
        skipped: list[dict[str, Any]] = []
        for item in items:
            reason = self.check_active(item, cfg, options)
            if reason:
                skipped.append({"root_session_id": item.root_session_id, "reason": reason})
            else:
                eligible.append(item)

        if not eligible:
            return {"purged_root_ids": [], "skipped": skipped}

        all_purged_sids = sorted({sid for it in eligible for sid in it.session_ids})

        conn = sqlite3.connect(str(db_path), timeout=10)
        try:
            conn.execute("PRAGMA foreign_keys = ON")
            conn.execute("PRAGMA busy_timeout = 5000")

            # Compute tool-output files referenced by purged vs remaining live sessions
            purged_tool_outs = set(self._referenced_tool_outputs(conn, all_purged_sids, tool_out_dir))
            still_referenced: set[str] = set()
            if purged_tool_outs and sqlite_table_exists(conn, "part"):
                ph = ",".join("?" * len(all_purged_sids))
                pcols = set(sqlite_table_columns(conn, "part"))
                if "session_id" in pcols:
                    sql = f"SELECT data FROM part WHERE session_id NOT IN ({ph})"
                else:
                    sql = (
                        f"SELECT p.data FROM part p JOIN message m ON p.message_id = m.id "
                        f"WHERE m.session_id NOT IN ({ph})"
                    )
                for (raw_data,) in conn.execute(sql, all_purged_sids):
                    if isinstance(raw_data, str) and "tool-output/" in raw_data:
                        for m in _OPENCODE_TOOL_OUT_RE.findall(raw_data):
                            still_referenced.add(m)

            msg_has_fk = _table_has_fk_to(conn, "message", "session")
            part_has_fk = _table_has_fk_to(conn, "part", "message")

            for i in range(0, len(all_purged_sids), 400):
                chunk = all_purged_sids[i : i + 400]
                ph = ",".join("?" * len(chunk))
                conn.execute("BEGIN IMMEDIATE")
                # CRITICAL: event has NO FK to session! Always delete event_sequence + event!
                if sqlite_table_exists(conn, "event_sequence"):
                    conn.execute(f"DELETE FROM event_sequence WHERE aggregate_id IN ({ph})", chunk)
                if sqlite_table_exists(conn, "event"):
                    conn.execute(f"DELETE FROM event WHERE aggregate_id IN ({ph})", chunk)
                if not part_has_fk and sqlite_table_exists(conn, "part"):
                    pcols = set(sqlite_table_columns(conn, "part"))
                    if "session_id" in pcols:
                        conn.execute(f"DELETE FROM part WHERE session_id IN ({ph})", chunk)
                    else:
                        conn.execute(
                            f"DELETE FROM part WHERE message_id IN (SELECT id FROM message WHERE session_id IN ({ph}))",
                            chunk,
                        )
                if not msg_has_fk and sqlite_table_exists(conn, "message"):
                    conn.execute(f"DELETE FROM message WHERE session_id IN ({ph})", chunk)
                for aux in ("todo", "session_share", "session_input", "session_message", "session_context_epoch"):
                    if sqlite_table_exists(conn, aux) and not _table_has_fk_to(conn, aux, "session"):
                        conn.execute(f'DELETE FROM "{aux}" WHERE session_id IN ({ph})', chunk)
                conn.execute(f"DELETE FROM session WHERE id IN ({ph})", chunk)
                conn.commit()
        finally:
            conn.close()

        # Delete unreferenced tool-output/tool_* files (NEVER touch auth.json or snapshot/!)
        removed_tool_outs: list[str] = []
        retained_tool_outs: list[str] = []
        for tn in sorted(purged_tool_outs):
            if tn in still_referenced:
                retained_tool_outs.append(tn)
            else:
                if safe_unlink(tool_out_dir / tn):
                    removed_tool_outs.append(tn)

        # Delete matching plans/*.md
        for it in eligible:
            for pl_str in it.meta.get("plans", []):
                safe_unlink(Path(pl_str))

        # Single batch VACUUM INTO -> integrity/FK verify -> atomic swap -> WAL
        compaction = sqlite_compact_into(
            db_path,
            reenable_wal=True,
            check_open_fds=True,
            force_online=options.force_online_sqlite,
        )

        return {
            "purged_root_ids": [it.root_session_id for it in eligible],
            "purged_session_ids": all_purged_sids,
            "skipped": skipped,
            "removed_tool_outputs": removed_tool_outs,
            "retained_tool_outputs": retained_tool_outs,
            "db_compaction": compaction,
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
        if target_root is not None:
            target_db = (
                target_root
                if target_root.suffix in (".db", ".sqlite")
                else target_root / "opencode.db"
            )
        else:
            p = cfg.provider_path("opencode")
            if p is None:
                raise ArchiveError("no target db path for opencode restore")
            target_db = p

        data_dir = target_db.parent
        data_dir.mkdir(parents=True, exist_ok=True)
        restored_tables: dict[str, int] = {}

        conn = sqlite3.connect(str(target_db), timeout=10)
        try:
            ddl_file = find_extracted_file(raw_dir, "db/ddl.json")
            if ddl_file is not None:
                sqlite_apply_ddl(conn, ddl_file.read_bytes())

            conn.execute("PRAGMA foreign_keys = ON")
            conn.execute("PRAGMA busy_timeout = 5000")
            conn.execute("BEGIN IMMEDIATE")

            # Insert referenced project rows with IGNORE so existing projects stay intact
            proj_file = find_extracted_file(raw_dir, "db/project.jsonl")
            if proj_file is not None:
                cnt = sqlite_insert_jsonl_rows(
                    conn, "project", proj_file.read_bytes(), ignore_conflicts=True
                )
                if cnt:
                    restored_tables["project"] = cnt

            sess_file = find_extracted_file(raw_dir, "db/session.jsonl")
            if sess_file is not None:
                sess_rows = [
                    orjson.loads(ln)
                    for ln in sess_file.read_bytes().splitlines()
                    if ln.strip()
                ]
                ordered_bytes = b"".join(
                    orjson.dumps(r) + b"\n" for r in _topological_session_sort(sess_rows)
                )
                restored_tables["session"] = sqlite_insert_jsonl_rows(
                    conn, "session", ordered_bytes, force=force
                )

            for tbl in (
                "message",
                "part",
                "todo",
                "session_share",
                "session_input",
                "session_message",
                "session_context_epoch",
                "event_sequence",
                "event",
            ):
                tf = find_extracted_file(raw_dir, f"db/{tbl}.jsonl")
                if tf is not None:
                    cnt = sqlite_insert_jsonl_rows(conn, tbl, tf.read_bytes(), force=force)
                    if cnt:
                        restored_tables[tbl] = cnt
            conn.commit()
        except sqlite3.IntegrityError as exc:
            conn.rollback()
            raise ArchiveError(f"opencode restore conflict (use force=True): {exc}") from None
        finally:
            conn.close()

        restored_files: list[str] = []
        for prefix in ("tool-output", "plans"):
            for rel, src_path in iter_extracted_files(raw_dir, prefix=prefix):
                dst = data_dir / rel
                copy_restored_file(src_path, dst, force=force)
                restored_files.append(str(dst))

        return {
            "target_db": str(target_db),
            "restored_tables": restored_tables,
            "restored_files": restored_files,
        }
