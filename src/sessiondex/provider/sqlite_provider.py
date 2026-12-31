"""Shared implementation for agents that store sessions in SQLite.

ZCode (``~/.zcode/cli/db/db.sqlite``) and OpenCode
(``~/.local/share/opencode/opencode.db``) both use a ``session`` /
``message`` / ``part`` schema where ``message.data`` and ``part.data`` are
JSON columns: the message carries the role, and its parts carry the text /
reasoning / tool blocks (tool name in ``data.tool``).

Databases are only ever opened read-only. If a read-only open fails (e.g. a
stale WAL that needs recovery), a best-effort snapshot copy is made in the
cache directory and recovered there — the original database is never
written to.

Incremental scanning uses rowid watermarks on ``message`` and ``part``:
any message either new itself or touched by a new part is re-emitted and
upserted by its stable message id.
"""
from __future__ import annotations

import hashlib
import shutil
import sqlite3
import tempfile
from pathlib import Path, PurePath, PureWindowsPath
from typing import Any, Callable, Iterator

import orjson

from ..model import MessageRecord, SessionMeta, ToolCall, UsageStats
from .base import Provider, parse_usage_dict, summarize_input


def sqlite_readonly_uri(db_path: Path | PurePath) -> str:
    """Return a correctly quoted SQLite URI for native and UNC paths."""
    target: Path | PurePath = db_path.resolve() if isinstance(db_path, Path) else db_path
    raw = str(target)
    if raw.startswith("\\\\?\\UNC\\"):
        target = PureWindowsPath("\\\\" + raw[8:])
    elif raw.startswith("\\\\?\\"):
        target = PureWindowsPath(raw[4:])
    uri = target.as_uri()
    # SQLite rejects non-empty URI authorities (e.g. file://server/share/...);
    # UNC paths must use an empty authority (file:////server/share/...).
    if uri.startswith("file://") and not uri.startswith("file:///"):
        uri = "file:////" + uri[len("file://") :]
    return f"{uri}?mode=ro"


def connect_readonly(db_path: Path, cache_dir: Path | None = None) -> sqlite3.Connection:
    """Open *db_path* read-only, falling back to a recovered snapshot copy."""
    conn: sqlite3.Connection | None = None
    try:
        conn = sqlite3.connect(sqlite_readonly_uri(db_path), uri=True, timeout=5)
        conn.row_factory = sqlite3.Row
        conn.execute("PRAGMA busy_timeout=3000")
        conn.execute("SELECT count(*) FROM sqlite_master").fetchone()
        conn.execute("SELECT rowid FROM message LIMIT 1").fetchall()
        return conn
    except sqlite3.DatabaseError:
        if conn is not None:
            conn.close()
        if cache_dir is None:
            raise
    return _open_snapshot(db_path, cache_dir)


def _open_snapshot(db_path: Path, cache_dir: Path) -> sqlite3.Connection:
    st = db_path.stat()
    wal = db_path.with_name(db_path.name + "-wal")
    stamp = st.st_mtime_ns
    wal_size = 0
    if wal.is_file():
        wst = wal.stat()
        stamp = max(stamp, wst.st_mtime_ns)
        wal_size = wst.st_size
    path_hash = hashlib.sha256(str(db_path.resolve()).encode("utf-8", "surrogateescape")).hexdigest()[:8]
    snap_prefix = f"{db_path.stem}-{path_hash}"
    snaps_root = cache_dir / "snapshots"
    snaps_root.mkdir(parents=True, exist_ok=True)
    snap_dir = snaps_root / f"{snap_prefix}-{stamp}-{wal_size}"
    target = snap_dir / db_path.name
    if not target.exists():
        # Copy db + wal into a staging directory first, then rename atomically so
        # concurrent readers never open the snapshot before -wal finishes copying.
        staging = Path(tempfile.mkdtemp(prefix=f".{snap_prefix}-", dir=snaps_root))
        try:
            shutil.copy2(db_path, staging / db_path.name)
            if wal.is_file():
                shutil.copy2(wal, staging / f"{db_path.name}-wal")
            try:
                staging.rename(snap_dir)
            except OSError:
                if not target.exists():
                    raise
                shutil.rmtree(staging, ignore_errors=True)
        except Exception:
            shutil.rmtree(staging, ignore_errors=True)
            raise
    conn = sqlite3.connect(str(target), timeout=5)
    conn.row_factory = sqlite3.Row
    conn.execute("PRAGMA busy_timeout=3000")
    # drop older snapshots of the same database
    for old in snaps_root.glob(f"{snap_prefix}-*"):
        if old != snap_dir:
            shutil.rmtree(old, ignore_errors=True)
    return conn


class SqliteProvider(Provider):
    name = ""
    kind = "sqlite"
    supports_append = True

    def __init__(self, root: Path | str | None = None, cache_dir: Path | None = None):
        super().__init__(root)
        self._db_path = Path(root) if root is not None else None
        self.cache_dir = cache_dir

    @property
    def db_path(self) -> Path:
        return self._db_path or Path.home()  # overridden via constructor in practice

    # -- schema hooks ------------------------------------------------------

    def _is_subagent(self, row: sqlite3.Row) -> bool:
        return False

    def _session_filter_sql(self, cols: set[str]) -> str:
        """Optional SQL WHERE predicate (without ``WHERE``) to filter sessions."""
        return ""

    def _part_order_sql(self, conn: sqlite3.Connection) -> str:
        """Return the ORDER BY expression for ``part`` rows."""
        cols = {r["name"] for r in conn.execute("PRAGMA table_info(part)")}
        if "sequence" in cols:
            order_cols = ["sequence"]
            if "time_created" in cols:
                order_cols.append("time_created")
            if "id" in cols:
                order_cols.append("id")
            return ", ".join(order_cols)
        return "rowid"

    # -- Provider API ------------------------------------------------------

    def source_fingerprint(self, path: str) -> tuple[int, int]:
        """Combine db and -wal/-shm metadata so WAL-only writes are seen."""
        p = Path(path)
        st = p.stat()
        size, mtime = st.st_size, st.st_mtime_ns
        for suffix in ("-wal", "-shm"):
            side = p.with_name(p.name + suffix)
            if side.is_file():
                s2 = side.stat()
                size += s2.st_size
                mtime = max(mtime, s2.st_mtime_ns)
        return size, mtime

    def discover(self) -> list[SessionMeta]:
        if not self.db_path.is_file():
            return []
        conn = connect_readonly(self.db_path, self.cache_dir)
        try:
            cols = {
                r["name"] for r in conn.execute("PRAGMA table_info(session)")
            }
            wanted = [
                c
                for c in ("id", "directory", "title", "time_created", "time_updated",
                          "task_type", "parent_id")
                if c in cols
            ]
            where = self._session_filter_sql(cols)
            sql = f"SELECT {', '.join(wanted)} FROM session"
            if where:
                sql += f" WHERE {where}"
            rows = conn.execute(sql).fetchall()
        finally:
            conn.close()
        out = []
        for row in rows:
            out.append(
                SessionMeta(
                    agent=self.name,
                    session_id=str(row["id"]),
                    title=str(row["title"] or "") if "title" in row.keys() else "",
                    cwd=str(row["directory"] or "") if "directory" in row.keys() else "",
                    file_path=str(self.db_path),
                    first_ts=int(row["time_created"] or 0) if "time_created" in row.keys() else 0,
                    last_ts=int(row["time_updated"] or 0) if "time_updated" in row.keys() else 0,
                    subagent=self._is_subagent(row),
                    parent_session_id=str(row["parent_id"] or "") if "parent_id" in row.keys() else "",
                    sources=[str(self.db_path)],
                )
            )
        return out

    def _connect(self) -> sqlite3.Connection:
        return connect_readonly(self.db_path, self.cache_dir)

    def _session_index(self, conn: sqlite3.Connection) -> dict[str, dict]:
        out: dict[str, dict] = {}
        cols = {r["name"] for r in conn.execute("PRAGMA table_info(session)")}
        where = self._session_filter_sql(cols)
        wanted = [c for c in ("id", "directory", "task_type", "parent_id") if c in cols]
        sql = f"SELECT {', '.join(wanted)} FROM session"
        if where:
            sql += f" WHERE {where}"
        for row in conn.execute(sql):
            out[str(row["id"])] = {
                "cwd": str(row["directory"] or "") if "directory" in row.keys() else "",
                "subagent": self._is_subagent(row),
            }
        if where:
            for row in conn.execute(f"SELECT id FROM session WHERE NOT ({where})"):
                out[str(row["id"])] = {"cwd": "", "subagent": False, "excluded": True}
        return out

    def load_message(
        self,
        conn: sqlite3.Connection,
        message_id: str,
        sessions: dict[str, dict],
        db_path: str,
        for_index: bool,
        *,
        part_order: str | None = None,
    ) -> MessageRecord | None:
        row = conn.execute(
            "SELECT rowid, id, session_id, time_created, data FROM message WHERE id = ?",
            (message_id,),
        ).fetchone()
        if row is None:
            return None
        try:
            data = orjson.loads(row["data"]) if row["data"] else {}
        except orjson.JSONDecodeError:
            data = {}
        role = data.get("role")
        if role not in ("user", "assistant"):
            return None
        ts = 0
        time_obj = data.get("time")
        if isinstance(time_obj, dict):
            ts = int(time_obj.get("created") or 0)
        if not ts and row["time_created"] is not None:
            ts = int(row["time_created"])
        session_id = str(row["session_id"])
        sinfo = sessions.get(session_id, {})
        if for_index and sinfo.get("excluded"):
            return None
        cwd = ""
        path = data.get("path")
        if isinstance(path, dict):
            cwd = str(path.get("cwd") or "")
        model_name = str(data.get("modelId") or data.get("modelID") or "")
        if not model_name:
            model_name = str(data.get("model") or "") if isinstance(data.get("model"), str) else ""
        if not model_name:
            selection = data.get("modelSelection")
            if isinstance(selection, dict):
                model_name = str(selection.get("modelId") or selection.get("modelID") or "")
        if not model_name:
            model_obj = data.get("model")
            if isinstance(model_obj, dict):
                model_name = str(model_obj.get("modelID") or model_obj.get("modelId") or "")
        snapshot = data.get("contextSnapshot")
        if not cwd and isinstance(snapshot, dict):
            env = snapshot.get("envInfo")
            if isinstance(env, dict):
                cwd = str(env.get("cwd") or "")
        if not cwd:
            cwd = sinfo.get("cwd", "")

        texts: list[str] = []
        reasoning: list[str] = []
        tools: list[ToolCall] = []
        step_usage = UsageStats()
        order_sql = part_order or self._part_order_sql(conn)
        parts = conn.execute(
            f"SELECT data FROM part WHERE message_id = ? ORDER BY {order_sql}",
            (message_id,),
        ).fetchall()
        for prow in parts:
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
                    if isinstance(raw_cost, (int, float)) and not isinstance(raw_cost, bool) and raw_cost > 0
                    else None
                )
                u = parse_usage_dict(
                    pdata.get("tokens") or pdata.get("usage"),
                    cost_usd=cost_val,
                    input_includes_cache=False,
                )
                step_usage.add(u)
            elif ptype == "tool":
                from .. import model

                state = pdata.get("state") or {}
                raw_input = state.get("input") if isinstance(state, dict) else None
                call = ToolCall(
                    name=str(pdata.get("tool") or ""),
                    input_summary=summarize_input(raw_input),
                    input=None if for_index else raw_input,
                    call_id=str(pdata.get("callID") or pdata.get("callId") or ""),
                )
                if isinstance(state, dict):
                    out = state.get("output")
                    err = state.get("error")
                    if out is None and err:
                        out = f"error: {err}"
                    out = out if isinstance(out, str) else ("" if out is None else str(out))
                    if for_index and model.TOOL_OUTPUT_CAP:
                        out = out[: model.TOOL_OUTPUT_CAP]
                    call.output = out
                    call.result_preview = out[:500]
                    if state.get("status") == "error" or bool(err):
                        call.is_error = True
                tools.append(call)

        usage: UsageStats | None = step_usage if step_usage.has_data() else None
        if usage is None and role == "assistant":
            raw_cost = data.get("cost")
            cost_val = (
                float(raw_cost)
                if isinstance(raw_cost, (int, float)) and not isinstance(raw_cost, bool) and raw_cost > 0
                else None
            )
            usage = parse_usage_dict(
                data.get("tokens") or data.get("usage"),
                cost_usd=cost_val,
                input_includes_cache=False,
            )

        record = MessageRecord(
            agent=self.name,
            session_id=session_id,
            ts_ms=ts,
            role=role,
            text="\n".join(t for t in texts if t),
            reasoning="\n".join(r for r in reasoning if r),
            tools=tools,
            locator={
                "kind": "sqlite",
                "agent": self.name,
                "db": db_path,
                "message_id": message_id,
            },
            subagent=bool(sinfo.get("subagent")),
            cwd=cwd,
            model=model_name,
            usage=usage,
        )
        if for_index and not record.text and not record.reasoning and not record.tools:
            return None
        return record

    def scan_source(
        self,
        path: str,
        session: SessionMeta,
        state: dict | None,
        emit: Callable[[MessageRecord], None],
    ) -> dict:
        conn = self._connect()
        try:
            state = state or {}
            msg_wm = int(state.get("msg_wm", 0))
            part_wm = int(state.get("part_wm", 0))
            max_msg = conn.execute(
                "SELECT COALESCE(MAX(rowid), 0) FROM message"
            ).fetchone()[0]
            max_part = conn.execute(
                "SELECT COALESCE(MAX(rowid), 0) FROM part"
            ).fetchone()[0]
            # VACUUM renumbers rowids so MAX(rowid) can drop below stored watermarks;
            # self-heal by resetting watermarks so incremental scans never stall.
            if max_msg < msg_wm or max_part < part_wm:
                msg_wm = 0
                part_wm = 0
            affected: set[str] = set()
            for row in conn.execute(
                "SELECT id FROM message WHERE rowid > ? ORDER BY rowid", (msg_wm,)
            ):
                affected.add(str(row["id"]))
            for row in conn.execute(
                "SELECT DISTINCT message_id FROM part WHERE rowid > ?", (part_wm,)
            ):
                if row["message_id"]:
                    affected.add(str(row["message_id"]))
            if affected:
                sessions = self._session_index(conn)
                part_order = self._part_order_sql(conn)
                ids = sorted(affected)
                for i in range(0, len(ids), 500):
                    chunk = ids[i : i + 500]
                    placeholders = ",".join("?" * len(chunk))
                    for row in conn.execute(
                        f"SELECT id FROM message WHERE id IN ({placeholders}) ORDER BY rowid",
                        chunk,
                    ):
                        rec = self.load_message(
                            conn,
                            str(row["id"]),
                            sessions,
                            path,
                            for_index=True,
                            part_order=part_order,
                        )
                        if rec is not None:
                            emit(rec)
            return {"msg_wm": max_msg, "part_wm": max_part}
        finally:
            conn.close()

    def iter_messages(
        self, session: SessionMeta, include_raw: bool = False
    ) -> Iterator[MessageRecord | tuple[MessageRecord, dict]]:
        db = session.file_path or str(self.db_path)
        conn = connect_readonly(Path(db), self.cache_dir)
        try:
            sessions = self._session_index(conn)
            part_order = self._part_order_sql(conn)
            for row in conn.execute(
                "SELECT id, rowid FROM message WHERE session_id = ? ORDER BY rowid",
                (session.session_id,),
            ):
                rec = self.load_message(
                    conn,
                    str(row["id"]),
                    sessions,
                    db,
                    for_index=False,
                    part_order=part_order,
                )
                if rec is None:
                    continue
                if include_raw:
                    raw = self._raw_message(conn, str(row["id"]), part_order=part_order)
                    yield rec, raw  # type: ignore[misc]
                else:
                    yield rec
        finally:
            conn.close()

    def _raw_message(
        self,
        conn: sqlite3.Connection,
        message_id: str,
        *,
        part_order: str | None = None,
    ) -> dict:
        row = conn.execute(
            "SELECT * FROM message WHERE id = ?", (message_id,)
        ).fetchone()
        order_sql = part_order or self._part_order_sql(conn)
        parts = conn.execute(
            f"SELECT * FROM part WHERE message_id = ? ORDER BY {order_sql}",
            (message_id,),
        ).fetchall()
        return {
            "message": {k: row[k] for k in row.keys()} if row else {},
            "parts": [{k: p[k] for k in p.keys()} for p in parts],
        }

    def read_raw(self, locator: dict[str, Any]) -> dict[str, Any]:
        conn = connect_readonly(Path(locator["db"]), self.cache_dir)
        try:
            return self._raw_message(conn, str(locator["message_id"]))
        finally:
            conn.close()
