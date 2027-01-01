"""SQLite storage for the search index.

Design guarantees (the "index layer only" contract):

* The FTS5 index is **contentless** (``content=''``): it stores only the
  inverted index — full-text search covers *complete* message text,
  reasoning and tool outputs, while no reconstructable document text is
  kept on disk.
* ``messages.text`` / ``reasoning`` hold only truncated excerpts for display
  and snippet previews; tool calls store name + short input summary + a
  short output preview. When a hit falls outside the stored excerpt, the
  snippet is regenerated from the original storage via locators.
* Deletion: contentless FTS rows cannot be deleted without their original
  text, so re-parsed/removed messages leave orphan postings behind. Queries
  always INNER JOIN ``messages`` on the FTS rowid, so orphans never surface;
  their space is reclaimed by ``--full`` rebuilds. ``messages.id`` is
  AUTOINCREMENT to guarantee rowids are never reused (a reused rowid would
  attach stale postings to a new message).

Storage caps live in :mod:`sessiondex.model` (SESSIONDEX_*_CAP env vars).
"""
from __future__ import annotations

import json
import sqlite3
import time
import unicodedata
from pathlib import Path
from typing import TYPE_CHECKING, Any

import orjson

from . import model, tokenize
from .model import MessageRecord, SessionMeta

if TYPE_CHECKING:
    from .archive.mounts import ArchiveMount

#: bump on incompatible index/parser-format changes; an older index is wiped on
#: open (it is fully rebuildable from the agent storage in minutes)
SCHEMA_VERSION = 6

SCHEMA = """
CREATE TABLE IF NOT EXISTS meta(
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions(
  id INTEGER PRIMARY KEY,
  agent TEXT NOT NULL,
  session_id TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  cwd TEXT NOT NULL DEFAULT '',
  file_path TEXT NOT NULL DEFAULT '',
  sources TEXT NOT NULL DEFAULT '[]',
  subagent INTEGER NOT NULL DEFAULT 0,
  parent_session_id TEXT NOT NULL DEFAULT '',
  first_ts INTEGER NOT NULL DEFAULT 0,
  last_ts INTEGER NOT NULL DEFAULT 0,
  msg_count INTEGER NOT NULL DEFAULT 0,
  models TEXT NOT NULL DEFAULT '',
  input_tokens INTEGER NOT NULL DEFAULT 0,
  fresh_input_tokens INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens INTEGER NOT NULL DEFAULT 0,
  cache_write_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0,
  reasoning_tokens INTEGER NOT NULL DEFAULT 0,
  cost_usd REAL,
  large_cache_misses INTEGER NOT NULL DEFAULT 0,
  large_cache_miss_tokens INTEGER NOT NULL DEFAULT 0,
  storage TEXT NOT NULL DEFAULT 'live',
  archive_mount TEXT NOT NULL DEFAULT '',
  archive_relpath TEXT NOT NULL DEFAULT '',
  archived_at INTEGER NOT NULL DEFAULT 0,
  source_host TEXT NOT NULL DEFAULT '',
  root_session_id TEXT NOT NULL DEFAULT '',
  content_sha256 TEXT NOT NULL DEFAULT '',
  UNIQUE(agent, session_id)
);
CREATE INDEX IF NOT EXISTS idx_sessions_agent ON sessions(agent, last_ts);
CREATE INDEX IF NOT EXISTS idx_sessions_cwd ON sessions(cwd);
CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions(agent, parent_session_id);
CREATE INDEX IF NOT EXISTS idx_sessions_storage ON sessions(storage, last_ts);
CREATE INDEX IF NOT EXISTS idx_sessions_mount ON sessions(archive_mount);
CREATE INDEX IF NOT EXISTS idx_sessions_root ON sessions(agent, root_session_id);
CREATE TABLE IF NOT EXISTS sources(
  path TEXT PRIMARY KEY,
  agent TEXT NOT NULL,
  session_key TEXT NOT NULL,
  size INTEGER NOT NULL,
  mtime_ns INTEGER NOT NULL,
  state TEXT NOT NULL DEFAULT '{}',
  storage TEXT NOT NULL DEFAULT 'live',
  mount_id TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS archive_mounts(
  mount_id TEXT PRIMARY KEY,
  label TEXT NOT NULL DEFAULT '',
  root_path TEXT NOT NULL,
  removable INTEGER NOT NULL DEFAULT 0,
  online INTEGER NOT NULL DEFAULT 1,
  last_seen_ts INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS messages(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  agent TEXT NOT NULL,
  session_rowid INTEGER NOT NULL,
  src TEXT NOT NULL,
  msg_key TEXT NOT NULL UNIQUE,
  role TEXT NOT NULL,
  ts_ms INTEGER NOT NULL,
  subagent INTEGER NOT NULL DEFAULT 0,
  subagent_id TEXT NOT NULL DEFAULT '',
  tools TEXT NOT NULL DEFAULT '[]',
  locator TEXT NOT NULL DEFAULT '{}',
  model TEXT NOT NULL DEFAULT '',
  input_tokens INTEGER NOT NULL DEFAULT 0,
  fresh_input_tokens INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens INTEGER NOT NULL DEFAULT 0,
  cache_write_tokens INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0,
  reasoning_tokens INTEGER NOT NULL DEFAULT 0,
  cost_usd REAL,
  snippet TEXT NOT NULL DEFAULT '',
  text TEXT NOT NULL DEFAULT '',
  reasoning TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_rowid);
CREATE INDEX IF NOT EXISTS idx_messages_agent_ts ON messages(agent, ts_ms);
CREATE INDEX IF NOT EXISTS idx_messages_ts ON messages(ts_ms);
CREATE INDEX IF NOT EXISTS idx_messages_model ON messages(model);
CREATE TABLE IF NOT EXISTS message_tools(
  message_id INTEGER NOT NULL,
  agent TEXT NOT NULL,
  tool_name TEXT NOT NULL,
  tool_lower TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_message_tools_msg ON message_tools(message_id);
CREATE INDEX IF NOT EXISTS idx_message_tools_lower ON message_tools(tool_lower, message_id);
CREATE INDEX IF NOT EXISTS idx_message_tools_agent ON message_tools(agent, tool_name);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
  text, reasoning, tools, outputs,
  content='',
  tokenize='unicode61'
);
"""


def usage_summary_dict(
    *,
    input_tokens: int = 0,
    fresh_input_tokens: int = 0,
    cache_read_tokens: int = 0,
    cache_write_tokens: int = 0,
    output_tokens: int = 0,
    reasoning_tokens: int = 0,
    cost_usd: float | None = None,
    large_cache_misses: int = 0,
    large_cache_miss_tokens: int = 0,
) -> dict[str, Any]:
    """Canonical JSON shape for session / model / agent / subagent usage rollups."""
    inp = int(input_tokens or 0)
    fresh = int(fresh_input_tokens or 0)
    c_read = int(cache_read_tokens or 0)
    c_write = int(cache_write_tokens or 0)
    out = int(output_tokens or 0)
    reas = int(reasoning_tokens or 0)
    misses = int(large_cache_misses or 0)
    miss_toks = int(large_cache_miss_tokens or 0)
    total = inp + out
    hit_rate = round(c_read / inp, 4) if inp > 0 else None
    cost = round(float(cost_usd), 6) if (cost_usd is not None and float(cost_usd) > 0) else None
    return {
        "input_tokens": inp,
        "fresh_input_tokens": fresh,
        "cache_read_tokens": c_read,
        "cache_write_tokens": c_write,
        "output_tokens": out,
        "reasoning_tokens": reas,
        "total_tokens": total,
        "cache_hit_rate": hit_rate,
        "large_cache_misses": misses,
        "large_cache_miss_tokens": miss_toks,
        "cost_usd": cost,
        "has_usage": bool(total or c_read or c_write or reas or (cost is not None)),
    }


def message_key(rec: MessageRecord) -> str:
    loc = rec.locator
    kind = loc.get("kind")
    if kind == "sdx":
        sid = loc.get("session_id") or rec.session_id
        return f"sdx:{rec.agent}:{sid}:{loc.get('seq')}"
    if kind == "sqlite":
        return f"{rec.agent}:{loc.get('message_id')}"
    return f"{loc.get('path')}:{loc.get('line')}"


class Index:
    """Thin data-access layer over the index database."""

    def __init__(self, path: Path | str):
        self.path = Path(path)
        self.path.parent.mkdir(parents=True, exist_ok=True)
        self.conn = sqlite3.connect(self.path, timeout=15, check_same_thread=False)
        self.conn.row_factory = sqlite3.Row
        self.conn.execute("PRAGMA journal_mode=WAL")
        self.conn.execute("PRAGMA synchronous=NORMAL")
        # Schema migration must run before SCHEMA: CREATE INDEX on a column
        # added by a newer version would fail against an older table.
        self.conn.execute(
            "CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT NOT NULL)"
        )
        self.conn.commit()
        self.rebuilt_on_open = self._check_schema_version()
        self.conn.executescript(SCHEMA)
        if not self.get_meta("tools_indexed", ""):
            has_msgs = (
                self.conn.execute("SELECT 1 FROM messages LIMIT 1").fetchone()
                is not None
            )
            if not has_msgs:
                self.set_meta("tools_indexed", "1")
        self.conn.commit()

    def _check_schema_version(self) -> bool:
        """Wipe incompatible indexes; returns True if content was dropped."""
        version = self.get_meta("schema_version", "0")
        if version == str(SCHEMA_VERSION):
            return False
        try:
            had_content = (
                self.conn.execute("SELECT COUNT(*) FROM sessions").fetchone()[0] > 0
            )
        except sqlite3.OperationalError:
            had_content = False
        if version != "0" or had_content:
            # an index written by an older sessiondex: not readable with the
            # current schema — reset and let the next scan repopulate it
            self.conn.executescript(
                "DROP TABLE IF EXISTS messages_fts;"
                "DROP TABLE IF EXISTS message_tools;"
                "DROP TABLE IF EXISTS messages;"
                "DROP TABLE IF EXISTS sources;"
                "DROP TABLE IF EXISTS archive_mounts;"
                "DROP TABLE IF EXISTS sessions;"
                "DROP TABLE IF EXISTS meta;"
            )
            self._reclaim_space()
            self.conn.executescript(SCHEMA)
            self.set_meta("tools_indexed", "1")
        self.set_meta("schema_version", str(SCHEMA_VERSION))
        return had_content

    def _reclaim_space(self) -> None:
        """Compact an empty/rebuilt database so dropped pages actually shrink on disk."""
        try:
            self.conn.commit()
            self.conn.execute("VACUUM")
            self.conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
        except sqlite3.OperationalError:
            pass

    def tools_indexed(self) -> bool:
        """Whether the auxiliary ``message_tools`` lookup table is populated."""
        return self.get_meta("tools_indexed", "0") == "1"

    def backfill_message_tools(self) -> int:
        """Populate ``message_tools`` in-place from existing ``messages.tools``
        rows without wiping the index."""
        with self.conn:
            self.conn.execute("DELETE FROM message_tools")
            cur = self.conn.execute(
                """
                INSERT INTO message_tools(message_id, agent, tool_name, tool_lower)
                SELECT m.id, m.agent, json_extract(je.value, '$.name'),
                       lower(json_extract(je.value, '$.name'))
                FROM messages m, json_each(m.tools) je
                WHERE m.tools <> '[]'
                  AND json_extract(je.value, '$.name') IS NOT NULL
                  AND json_extract(je.value, '$.name') <> ''
                """
            )
            self.set_meta("tools_indexed", "1")
        return cur.rowcount

    # -- meta --------------------------------------------------------------

    def get_meta(self, key: str, default: str = "") -> str:
        row = self.conn.execute(
            "SELECT value FROM meta WHERE key = ?", (key,)
        ).fetchone()
        return row["value"] if row else default

    def set_meta(self, key: str, value: str) -> None:
        self.conn.execute(
            "INSERT INTO meta(key, value) VALUES(?, ?)"
            " ON CONFLICT(key) DO UPDATE SET value = excluded.value",
            (key, value),
        )

    # -- sessions ----------------------------------------------------------

    def upsert_session(
        self, meta: SessionMeta, *, replace_storage: bool = False
    ) -> int:
        cwd = (
            unicodedata.normalize("NFC", meta.cwd)
            if meta.cwd and not meta.cwd.isascii()
            else meta.cwd
        )
        storage = str(getattr(meta, "storage", "live") or "live")
        archive_mount = str(getattr(meta, "archive_mount", "") or "")
        archive_relpath = str(getattr(meta, "archive_relpath", "") or "")
        archived_at = int(getattr(meta, "archived_at", 0) or 0)
        source_host = str(getattr(meta, "source_host", "") or "")
        root_session_id = str(getattr(meta, "root_session_id", "") or "")
        content_sha256 = str(getattr(meta, "content_sha256", "") or "")

        if replace_storage:
            update_clause = """
              title=CASE WHEN excluded.title <> '' THEN excluded.title ELSE sessions.title END,
              cwd=CASE WHEN excluded.cwd <> '' THEN excluded.cwd ELSE sessions.cwd END,
              file_path=excluded.file_path,
              sources=excluded.sources,
              subagent=CASE WHEN excluded.subagent <> 0 THEN excluded.subagent ELSE sessions.subagent END,
              parent_session_id=CASE WHEN excluded.parent_session_id <> '' THEN excluded.parent_session_id ELSE sessions.parent_session_id END,
              first_ts=CASE WHEN excluded.first_ts <> 0 THEN excluded.first_ts ELSE sessions.first_ts END,
              last_ts=CASE WHEN excluded.last_ts <> 0 THEN excluded.last_ts ELSE sessions.last_ts END,
              storage=excluded.storage,
              archive_mount=excluded.archive_mount,
              archive_relpath=excluded.archive_relpath,
              archived_at=excluded.archived_at,
              source_host=excluded.source_host,
              root_session_id=excluded.root_session_id,
              content_sha256=excluded.content_sha256
            """
        else:
            update_clause = """
              title=CASE WHEN excluded.title <> '' THEN excluded.title ELSE sessions.title END,
              cwd=CASE WHEN excluded.cwd <> '' THEN excluded.cwd ELSE sessions.cwd END,
              file_path=CASE WHEN excluded.file_path <> '' THEN excluded.file_path ELSE sessions.file_path END,
              sources=CASE WHEN excluded.sources <> '[]' THEN excluded.sources ELSE sessions.sources END,
              subagent=CASE WHEN excluded.subagent <> 0 THEN excluded.subagent ELSE sessions.subagent END,
              parent_session_id=CASE WHEN excluded.parent_session_id <> '' THEN excluded.parent_session_id ELSE sessions.parent_session_id END,
              first_ts=CASE WHEN excluded.first_ts <> 0 THEN excluded.first_ts ELSE sessions.first_ts END,
              last_ts=CASE WHEN excluded.last_ts <> 0 THEN excluded.last_ts ELSE sessions.last_ts END,
              storage=CASE WHEN excluded.storage <> 'live' THEN excluded.storage ELSE sessions.storage END,
              archive_mount=CASE WHEN excluded.archive_mount <> '' THEN excluded.archive_mount ELSE sessions.archive_mount END,
              archive_relpath=CASE WHEN excluded.archive_relpath <> '' THEN excluded.archive_relpath ELSE sessions.archive_relpath END,
              archived_at=CASE WHEN excluded.archived_at <> 0 THEN excluded.archived_at ELSE sessions.archived_at END,
              source_host=CASE WHEN excluded.source_host <> '' THEN excluded.source_host ELSE sessions.source_host END,
              root_session_id=CASE WHEN excluded.root_session_id <> '' THEN excluded.root_session_id ELSE sessions.root_session_id END,
              content_sha256=CASE WHEN excluded.content_sha256 <> '' THEN excluded.content_sha256 ELSE sessions.content_sha256 END
            """

        self.conn.execute(
            f"""
            INSERT INTO sessions(agent, session_id, title, cwd, file_path, sources,
                                 subagent, parent_session_id, first_ts, last_ts,
                                 storage, archive_mount, archive_relpath, archived_at,
                                 source_host, root_session_id, content_sha256)
            VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
            ON CONFLICT(agent, session_id) DO UPDATE SET
              {update_clause}
            """,
            (
                meta.agent,
                meta.session_id,
                meta.title,
                cwd,
                meta.file_path,
                orjson.dumps(meta.sources).decode(),
                int(meta.subagent),
                meta.parent_session_id,
                int(meta.first_ts),
                int(meta.last_ts),
                storage,
                archive_mount,
                archive_relpath,
                archived_at,
                source_host,
                root_session_id,
                content_sha256,
            ),
        )
        row = self.conn.execute(
            "SELECT id FROM sessions WHERE agent=? AND session_id=?",
            (meta.agent, meta.session_id),
        ).fetchone()
        return int(row["id"])

    def get_session(self, agent: str, session_id: str) -> dict[str, Any] | None:
        row = self.conn.execute(
            "SELECT * FROM sessions WHERE agent=? AND session_id=?",
            (agent, session_id),
        ).fetchone()
        return dict(row) if row else None

    def resolve_session(
        self, agent: str | None, session_id: str
    ) -> dict[str, Any] | None:
        """Look up a session by exact id, unambiguous prefix, or unambiguous
        suffix (len >= 8). Pass ``agent`` as None / "" / "auto" to resolve
        across all agents when the id uniquely identifies one session."""
        sid = (session_id or "").strip()
        if not sid:
            return None
        ag = (agent or "").strip().lower()
        any_agent = ag in ("", "auto", "*")

        def _query(sql: str, params: tuple) -> list[dict[str, Any]]:
            return [dict(r) for r in self.conn.execute(sql, params).fetchall()]

        def _check(rows: list[dict[str, Any]], mode: str) -> dict[str, Any] | None:
            if len(rows) == 1:
                return rows[0]
            if len(rows) > 1:
                choices = ", ".join(
                    f"{r['agent']}/{r['session_id']}" for r in rows[:5]
                )
                more = f" (+{len(rows) - 5} more)" if len(rows) > 5 else ""
                raise ValueError(
                    f"ambiguous session {mode} {sid!r}: matches {choices}{more}"
                )
            return None

        # 1. Exact match
        if any_agent:
            exact = _query("SELECT * FROM sessions WHERE session_id=?", (sid,))
        else:
            exact = _query(
                "SELECT * FROM sessions WHERE agent=? AND session_id=?", (ag, sid)
            )
        hit = _check(exact, "id")
        if hit is not None:
            return hit

        # 2. Prefix match
        escaped = sid.replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_")
        if any_agent:
            pref = _query(
                "SELECT * FROM sessions WHERE session_id LIKE ? ESCAPE '\\' LIMIT 6",
                (escaped + "%",),
            )
        else:
            pref = _query(
                "SELECT * FROM sessions WHERE agent=? AND session_id LIKE ? ESCAPE '\\' LIMIT 6",
                (ag, escaped + "%"),
            )
        hit = _check(pref, "prefix")
        if hit is not None:
            return hit

        # 3. Suffix match (useful for CLI-truncated IDs)
        if len(sid) >= 8:
            if any_agent:
                suff = _query(
                    "SELECT * FROM sessions WHERE session_id LIKE ? ESCAPE '\\' LIMIT 6",
                    ("%" + escaped,),
                )
            else:
                suff = _query(
                    "SELECT * FROM sessions WHERE agent=? AND session_id LIKE ? ESCAPE '\\' LIMIT 6",
                    (ag, "%" + escaped),
                )
            hit = _check(suff, "suffix")
            if hit is not None:
                return hit

        return None

    def message_ids_for_session(self, session_rowid: int) -> dict[str, int]:
        """Return ``{msg_key: message.id}`` for all indexed messages in a session."""
        rows = self.conn.execute(
            "SELECT msg_key, id FROM messages WHERE session_rowid=?",
            (session_rowid,),
        ).fetchall()
        return {str(r["msg_key"]): int(r["id"]) for r in rows}

    def get_session_row(self, rowid: int) -> dict[str, Any] | None:
        row = self.conn.execute(
            "SELECT * FROM sessions WHERE id=?", (rowid,)
        ).fetchone()
        return dict(row) if row else None

    def ensure_session_row(
        self, agent: str, session_id: str, fallback: int | None = None
    ) -> int:
        """Row id for (agent, session_id), creating a placeholder when needed.

        A single-pass source (the SQLite providers read a whole database at once)
        emits records for sessions the scanner may not have visited yet, so the
        row is created here and filled in — title, cwd, sources — when that
        session's own meta is processed later in the same run.
        """
        if not session_id:
            return int(fallback or 0)
        cache = getattr(self, "_session_row_cache", None)
        if cache is None:
            cache = self._session_row_cache = {}
        key = (agent, session_id)
        if key in cache:
            return cache[key]
        row = self.conn.execute(
            "SELECT id FROM sessions WHERE agent=? AND session_id=?",
            (agent, session_id),
        ).fetchone()
        if row:
            cache[key] = int(row["id"])
            return int(row["id"])
        self.conn.execute(
            "INSERT INTO sessions(agent, session_id) VALUES(?,?)"
            " ON CONFLICT(agent, session_id) DO NOTHING",
            (agent, session_id),
        )
        row = self.conn.execute(
            "SELECT id FROM sessions WHERE agent=? AND session_id=?",
            (agent, session_id),
        ).fetchone()
        resolved = int(row["id"]) if row else int(fallback or 0)
        cache[key] = resolved
        return resolved

    def refresh_session_stats(
        self, session_rowid: int, *, cache_miss_threshold: int | None = None
    ) -> None:
        thr = (
            model.LARGE_CACHE_MISS_TOKENS
            if cache_miss_threshold is None
            else int(cache_miss_threshold)
        )
        miss_cond = (
            "input_tokens > 0 AND fresh_input_tokens >= ? AND CAST(cache_read_tokens AS REAL) / input_tokens < 0.5"
            if thr > 0
            else "0"
        )
        params: tuple = (thr, thr, session_rowid) if thr > 0 else (session_rowid,)
        row = self.conn.execute(
            f"""
            SELECT COUNT(*) AS n, COALESCE(MIN(ts_ms),0) AS first_ts,
                   COALESCE(MAX(ts_ms),0) AS last_ts,
                   COALESCE(GROUP_CONCAT(DISTINCT NULLIF(model,'')), '') AS models,
                   COALESCE(SUM(input_tokens), 0) AS input_tokens,
                   COALESCE(SUM(fresh_input_tokens), 0) AS fresh_input_tokens,
                   COALESCE(SUM(cache_read_tokens), 0) AS cache_read_tokens,
                   COALESCE(SUM(cache_write_tokens), 0) AS cache_write_tokens,
                   COALESCE(SUM(output_tokens), 0) AS output_tokens,
                   COALESCE(SUM(reasoning_tokens), 0) AS reasoning_tokens,
                   SUM(cost_usd) AS cost_usd,
                   COALESCE(SUM(CASE WHEN {miss_cond} THEN 1 ELSE 0 END), 0) AS large_cache_misses,
                   COALESCE(SUM(CASE WHEN {miss_cond} THEN fresh_input_tokens ELSE 0 END), 0) AS large_cache_miss_tokens
            FROM messages WHERE session_rowid=?
            """,
            params,
        ).fetchone()
        if row["n"]:
            cost_val = (
                round(float(row["cost_usd"]), 6)
                if row["cost_usd"] is not None and float(row["cost_usd"]) > 0
                else None
            )
            self.conn.execute(
                """
                UPDATE sessions SET
                  msg_count=?, first_ts=?, last_ts=?, models=?,
                  input_tokens=?, fresh_input_tokens=?, cache_read_tokens=?,
                  cache_write_tokens=?, output_tokens=?, reasoning_tokens=?,
                  cost_usd=?, large_cache_misses=?, large_cache_miss_tokens=?
                WHERE id=?
                """,
                (
                    row["n"], row["first_ts"], row["last_ts"], row["models"],
                    row["input_tokens"], row["fresh_input_tokens"], row["cache_read_tokens"],
                    row["cache_write_tokens"], row["output_tokens"], row["reasoning_tokens"],
                    cost_val, row["large_cache_misses"], row["large_cache_miss_tokens"],
                    session_rowid,
                ),
            )
        else:
            # no indexable messages: keep discovered timestamps (e.g. kimi
            # state.json / sqlite session rows), never zero them out
            self.conn.execute(
                """
                UPDATE sessions SET
                  msg_count=0, input_tokens=0, fresh_input_tokens=0,
                  cache_read_tokens=0, cache_write_tokens=0, output_tokens=0,
                  reasoning_tokens=0, cost_usd=NULL, large_cache_misses=0,
                  large_cache_miss_tokens=0
                WHERE id=?
                """,
                (session_rowid,),
            )

    def session_usage_breakdown(
        self, session_rowid: int, *, cache_miss_threshold: int | None = None
    ) -> dict[str, Any]:
        """Return detailed session telemetry: total, main vs subagent breakdown,
        linked child sessions, parent link, and large cache invalidation events."""
        import datetime as _dt

        def _iso_ms(ms: int | None) -> str | None:
            if not ms:
                return None
            return (
                _dt.datetime.fromtimestamp(ms / 1000, tz=_dt.timezone.utc)
                .astimezone()
                .isoformat(timespec="seconds")
            )

        thr = (
            model.LARGE_CACHE_MISS_TOKENS
            if cache_miss_threshold is None
            else int(cache_miss_threshold)
        )
        sess = self.get_session_row(session_rowid)
        if sess is None:
            return {}

        rows = self.conn.execute(
            """
            SELECT id, role, ts_ms, subagent, subagent_id, model,
                   input_tokens, fresh_input_tokens, cache_read_tokens,
                   cache_write_tokens, output_tokens, reasoning_tokens, cost_usd
            FROM messages
            WHERE session_rowid=?
            ORDER BY ts_ms ASC, id ASC
            """,
            (session_rowid,),
        ).fetchall()

        def _empty_acc() -> dict[str, Any]:
            return {
                "input_tokens": 0,
                "fresh_input_tokens": 0,
                "cache_read_tokens": 0,
                "cache_write_tokens": 0,
                "output_tokens": 0,
                "reasoning_tokens": 0,
                "cost_usd": 0.0,
                "has_cost": False,
                "large_cache_misses": 0,
                "large_cache_miss_tokens": 0,
            }

        def _acc_add(acc: dict[str, Any], r: Any, is_miss: bool) -> None:
            acc["input_tokens"] += int(r["input_tokens"] or 0)
            acc["fresh_input_tokens"] += int(r["fresh_input_tokens"] or 0)
            acc["cache_read_tokens"] += int(r["cache_read_tokens"] or 0)
            acc["cache_write_tokens"] += int(r["cache_write_tokens"] or 0)
            acc["output_tokens"] += int(r["output_tokens"] or 0)
            acc["reasoning_tokens"] += int(r["reasoning_tokens"] or 0)
            c = r["cost_usd"]
            if c is not None and float(c) > 0:
                acc["cost_usd"] += float(c)
                acc["has_cost"] = True
            if is_miss:
                acc["large_cache_misses"] += 1
                acc["large_cache_miss_tokens"] += int(r["fresh_input_tokens"] or 0)

        def _to_summary(acc: dict[str, Any]) -> dict[str, Any]:
            return usage_summary_dict(
                input_tokens=acc["input_tokens"],
                fresh_input_tokens=acc["fresh_input_tokens"],
                cache_read_tokens=acc["cache_read_tokens"],
                cache_write_tokens=acc["cache_write_tokens"],
                output_tokens=acc["output_tokens"],
                reasoning_tokens=acc["reasoning_tokens"],
                cost_usd=acc["cost_usd"] if acc["has_cost"] else None,
                large_cache_misses=acc["large_cache_misses"],
                large_cache_miss_tokens=acc["large_cache_miss_tokens"],
            )

        total_acc = _empty_acc()
        main_acc = _empty_acc()
        sub_acc = _empty_acc()
        inline_subs: dict[str, dict[str, Any]] = {}
        # Track previous cache_read per stream (main vs each subagent_id) to classify
        # cold_start vs mid-session cache_invalidation accurately.
        prev_stream_state: dict[str, tuple[int, int]] = {}
        cache_miss_events: list[dict[str, Any]] = []

        for r in rows:
            inp = int(r["input_tokens"] or 0)
            fresh = int(r["fresh_input_tokens"] or 0)
            c_read = int(r["cache_read_tokens"] or 0)
            c_write = int(r["cache_write_tokens"] or 0)
            out_tok = int(r["output_tokens"] or 0)
            is_sub = bool(r["subagent"])
            sid_label = str(r["subagent_id"] or ("subagent" if is_sub else ""))
            stream_key = f"sub:{sid_label}" if is_sub else "main"

            miss = model.is_large_cache_miss(inp, fresh, c_read, threshold=thr)
            prev_inp, prev_c_read = prev_stream_state.get(stream_key, (0, 0))
            if miss:
                reason = (
                    "invalidation"
                    if (prev_c_read > 0 or prev_inp >= thr)
                    else "cold_start"
                )
                cache_miss_events.append({
                    "msg_id": int(r["id"]),
                    "ts": _iso_ms(r["ts_ms"]),
                    "ts_ms": int(r["ts_ms"] or 0),
                    "model": str(r["model"] or ""),
                    "subagent": is_sub,
                    "subagent_id": sid_label if is_sub else "",
                    "input_tokens": inp,
                    "fresh_input_tokens": fresh,
                    "cache_read_tokens": c_read,
                    "cache_write_tokens": c_write,
                    "output_tokens": out_tok,
                    "cache_hit_rate": round(c_read / inp, 4) if inp > 0 else 0.0,
                    "prev_cache_read_tokens": prev_c_read,
                    "reason": reason,
                })
            if inp > 0:
                prev_stream_state[stream_key] = (inp, c_read)

            _acc_add(total_acc, r, miss)
            if is_sub:
                _acc_add(sub_acc, r, miss)
                ent = inline_subs.get(sid_label)
                if ent is None:
                    ent = {
                        "kind": "inline",
                        "id": sid_label,
                        "msg_count": 0,
                        "models": [],
                        "first_ts": int(r["ts_ms"] or 0),
                        "last_ts": int(r["ts_ms"] or 0),
                        "acc": _empty_acc(),
                    }
                    inline_subs[sid_label] = ent
                ent["msg_count"] += 1
                mname = str(r["model"] or "")
                if mname and mname not in ent["models"]:
                    ent["models"].append(mname)
                ts_val = int(r["ts_ms"] or 0)
                if ts_val:
                    if not ent["first_ts"] or ts_val < ent["first_ts"]:
                        ent["first_ts"] = ts_val
                    if ts_val > ent["last_ts"]:
                        ent["last_ts"] = ts_val
                _acc_add(ent["acc"], r, miss)
            else:
                _acc_add(main_acc, r, miss)

        # Linked child subagent sessions (e.g., Antigravity judge, OpenCode child)
        child_rows = self.conn.execute(
            """
            SELECT agent, session_id, title, msg_count, models, first_ts, last_ts,
                   input_tokens, fresh_input_tokens, cache_read_tokens,
                   cache_write_tokens, output_tokens, reasoning_tokens,
                   cost_usd, large_cache_misses, large_cache_miss_tokens
            FROM sessions
            WHERE agent=? AND parent_session_id=?
            ORDER BY first_ts ASC, id ASC
            """,
            (sess["agent"], sess["session_id"]),
        ).fetchall()

        subagents: list[dict[str, Any]] = []
        for ent in inline_subs.values():
            subagents.append({
                "kind": "inline",
                "id": ent["id"],
                "agent": sess["agent"],
                "session_id": sess["session_id"],
                "title": ent["id"],
                "msg_count": ent["msg_count"],
                "models": ent["models"],
                "first_ts": _iso_ms(ent["first_ts"]),
                "last_ts": _iso_ms(ent["last_ts"]),
                "usage": _to_summary(ent["acc"]),
            })

        with_children_acc = dict(total_acc)
        for cr in child_rows:
            c_usage = usage_summary_dict(
                input_tokens=cr["input_tokens"],
                fresh_input_tokens=cr["fresh_input_tokens"],
                cache_read_tokens=cr["cache_read_tokens"],
                cache_write_tokens=cr["cache_write_tokens"],
                output_tokens=cr["output_tokens"],
                reasoning_tokens=cr["reasoning_tokens"],
                cost_usd=cr["cost_usd"],
                large_cache_misses=cr["large_cache_misses"],
                large_cache_miss_tokens=cr["large_cache_miss_tokens"],
            )
            subagents.append({
                "kind": "session",
                "id": cr["session_id"],
                "agent": cr["agent"],
                "session_id": cr["session_id"],
                "title": cr["title"] or cr["session_id"],
                "msg_count": int(cr["msg_count"] or 0),
                "models": [m for m in str(cr["models"] or "").split(",") if m],
                "first_ts": _iso_ms(cr["first_ts"]),
                "last_ts": _iso_ms(cr["last_ts"]),
                "usage": c_usage,
            })
            for acc in (sub_acc, with_children_acc):
                acc["input_tokens"] += int(cr["input_tokens"] or 0)
                acc["fresh_input_tokens"] += int(cr["fresh_input_tokens"] or 0)
                acc["cache_read_tokens"] += int(cr["cache_read_tokens"] or 0)
                acc["cache_write_tokens"] += int(cr["cache_write_tokens"] or 0)
                acc["output_tokens"] += int(cr["output_tokens"] or 0)
                acc["reasoning_tokens"] += int(cr["reasoning_tokens"] or 0)
                acc["large_cache_misses"] += int(cr["large_cache_misses"] or 0)
                acc["large_cache_miss_tokens"] += int(cr["large_cache_miss_tokens"] or 0)
                if cr["cost_usd"] is not None and float(cr["cost_usd"]) > 0:
                    acc["cost_usd"] += float(cr["cost_usd"])
                    acc["has_cost"] = True

        parent_info: dict[str, Any] | None = None
        parent_id = str(sess.get("parent_session_id") or "")
        if parent_id:
            prow = self.get_session(str(sess["agent"]), parent_id)
            parent_info = {
                "agent": str(sess["agent"]),
                "session_id": parent_id,
                "title": str(prow["title"] or "") if prow else "",
                "indexed": prow is not None,
            }

        return {
            "cache_miss_threshold": thr,
            "usage": _to_summary(total_acc),
            "usage_with_children": _to_summary(with_children_acc),
            "main_usage": _to_summary(main_acc),
            "subagent_usage": _to_summary(sub_acc),
            "subagents": subagents,
            "parent_session": parent_info,
            "cache_miss_events": cache_miss_events,
        }

    def fill_session_title(self, session_rowid: int) -> None:
        """If a session has no title, use its first user message text."""
        sess = self.conn.execute(
            "SELECT title FROM sessions WHERE id=?", (session_rowid,)
        ).fetchone()
        if not sess or sess["title"]:
            return
        row = self.conn.execute(
            "SELECT snippet FROM messages WHERE session_rowid=? AND role='user'"
            " ORDER BY ts_ms LIMIT 1",
            (session_rowid,),
        ).fetchone()
        if row and row["snippet"]:
            self.conn.execute(
                "UPDATE sessions SET title=? WHERE id=?",
                (row["snippet"][:120], session_rowid),
            )

    # -- messages ----------------------------------------------------------

    def upsert_message(
        self,
        rec: MessageRecord,
        session_rowid: int,
        *,
        commit: bool = True,
        text_cap: int | None = None,
        tool_output_cap: int | None = None,
    ) -> int | None:
        """Index one message. Stored columns are capped excerpts; the FTS
        feed covers the *complete* text/reasoning/tool outputs (contentless
        — nothing reconstructable is stored).

        Optional *text_cap* and *tool_output_cap* (positive ints) override
        ``model.TEXT_CAP`` / ``model.TOOL_OUTPUT_CAP`` for thin-index mode
        (e.g. cold-archive indexing).
        """
        key = message_key(rec)
        eff_text_cap = (
            int(text_cap)
            if text_cap is not None and int(text_cap) > 0
            else model.TEXT_CAP
        )
        eff_reasoning_cap = (
            min(model.REASONING_CAP, int(text_cap))
            if text_cap is not None and int(text_cap) > 0
            else model.REASONING_CAP
        )
        eff_tool_output_cap = (
            int(tool_output_cap)
            if tool_output_cap is not None and int(tool_output_cap) > 0
            else model.TOOL_OUTPUT_CAP
        )
        eff_preview_cap = (
            min(model.TOOL_OUTPUT_PREVIEW_CAP, eff_tool_output_cap)
            if eff_tool_output_cap > 0
            else model.TOOL_OUTPUT_PREVIEW_CAP
        )

        text = rec.text[:eff_text_cap]
        reasoning = rec.reasoning[:eff_reasoning_cap]
        tools = [
            {
                "name": t.name,
                "input_summary": t.input_summary[: model.TOOL_INPUT_CAP],
                "output_preview": t.output[:eff_preview_cap],
            }
            for t in rec.tools
        ]
        tools_text = " ".join(
            f"{t.name} {t.input_summary}"[: model.TOOL_INPUT_CAP * 2]
            for t in rec.tools
        )[:1200]
        if eff_tool_output_cap > 0:
            outputs_text = "\n".join(
                t.output[:eff_tool_output_cap] for t in rec.tools if t.output
            )[:512_000]
        else:
            outputs_text = "\n".join(t.output for t in rec.tools if t.output)[:512_000]
        snippet = " ".join((text or reasoning).split())[:200]

        if rec.locator.get("kind") == "sdx":
            m_id = str(rec.locator.get("mount_id") or "")
            rel = str(rec.locator.get("relpath") or "")
            src_val = (
                f"sdx://{m_id}/{rel}"
                if (m_id and rel)
                else str(rec.locator.get("path") or "")
            )
        else:
            src_val = str(rec.locator.get("path") or rec.locator.get("db") or "")

        old = self.conn.execute(
            "SELECT id FROM messages WHERE msg_key=?", (key,)
        ).fetchone()

        def _write() -> int:
            if old:
                # contentless FTS rows cannot be deleted without their
                # original text: drop the messages row and leave an orphan
                # posting (filtered by the INNER JOIN on every query)
                self.conn.execute(
                    "DELETE FROM message_tools WHERE message_id=?", (old["id"],)
                )
                self.conn.execute("DELETE FROM messages WHERE id=?", (old["id"],))
            u = rec.usage
            in_tok = u.input_tokens if u is not None else 0
            fresh_tok = u.fresh_input_tokens if u is not None else 0
            c_read = u.cache_read_tokens if u is not None else 0
            c_write = u.cache_write_tokens if u is not None else 0
            out_tok = u.output_tokens if u is not None else 0
            reas_tok = u.reasoning_tokens if u is not None else 0
            cost_val = u.cost_usd if (u is not None and u.cost_usd is not None and u.cost_usd > 0) else None
            cur = self.conn.execute(
                """
                INSERT INTO messages(agent, session_rowid, src, msg_key, role, ts_ms,
                                     subagent, subagent_id, tools, locator, snippet, text,
                                     reasoning, model, input_tokens, fresh_input_tokens,
                                     cache_read_tokens, cache_write_tokens, output_tokens,
                                     reasoning_tokens, cost_usd)
                VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
                """,
                (
                    rec.agent,
                    session_rowid,
                    src_val,
                    key,
                    rec.role,
                    int(rec.ts_ms),
                    int(rec.subagent),
                    rec.subagent_id,
                    orjson.dumps(tools).decode(),
                    orjson.dumps(rec.locator).decode(),
                    snippet,
                    text,
                    reasoning,
                    rec.model,
                    in_tok,
                    fresh_tok,
                    c_read,
                    c_write,
                    out_tok,
                    reas_tok,
                    cost_val,
                ),
            )
            mid = int(cur.lastrowid)
            self.conn.execute(
                "INSERT INTO messages_fts(rowid, text, reasoning, tools, outputs)"
                " VALUES(?,?,?,?,?)",
                (
                    mid,
                    tokenize.index_text(rec.text),
                    tokenize.index_text(rec.reasoning),
                    tokenize.index_text(tools_text)[:4000],
                    tokenize.index_text(outputs_text),
                ),
            )
            tool_rows = [
                (mid, rec.agent, t.name, t.name.lower())
                for t in rec.tools
                if t.name
            ]
            if tool_rows:
                self.conn.executemany(
                    "INSERT INTO message_tools(message_id, agent, tool_name, tool_lower)"
                    " VALUES(?,?,?,?)",
                    tool_rows,
                )
            return mid

        if commit:
            with self.conn:
                return _write()
        return _write()

    def delete_messages_for_src(self, src: str, *, commit: bool = True) -> int:
        """Remove all messages of one source file; FTS postings are orphaned
        (see module docstring) and reclaimed on the next full rebuild."""
        def _delete() -> int:
            self.conn.execute(
                "DELETE FROM message_tools WHERE message_id IN"
                " (SELECT id FROM messages WHERE src=?)",
                (src,),
            )
            cur = self.conn.execute("DELETE FROM messages WHERE src=?", (src,))
            return cur.rowcount

        if commit:
            with self.conn:
                return _delete()
        return _delete()

    def delete_messages_for_session(
        self, session_rowid: int, *, commit: bool = True
    ) -> int:
        """Remove all indexed messages belonging to *session_rowid*."""
        def _delete() -> int:
            self.conn.execute(
                "DELETE FROM message_tools WHERE message_id IN"
                " (SELECT id FROM messages WHERE session_rowid=?)",
                (session_rowid,),
            )
            cur = self.conn.execute(
                "DELETE FROM messages WHERE session_rowid=?", (session_rowid,)
            )
            return cur.rowcount

        if commit:
            with self.conn:
                return _delete()
        return _delete()

    def delete_sessions(
        self,
        agent: str,
        session_ids: list[str] | tuple[str, ...] | set[str],
        *,
        storage: str | None = None,
        remove_sources: list[str] | tuple[str, ...] | set[str] | None = None,
    ) -> int:
        """Atomically delete specific sessions and their messages/tool rows from the index.

        When *storage* is set (``'live'`` or ``'archive'``), only sessions matching
        that storage tier are deleted. Candidate ``sources`` rows are pruned only
        when no surviving message or session still references them, so shared
        SQLite source watermarks are never broken while sibling sessions survive.
        """
        sids = sorted({str(s) for s in session_ids if s})
        if not sids and not remove_sources:
            return 0
        deleted_rows = 0
        cand_sources: set[str] = {str(s) for s in (remove_sources or ()) if s}
        deleted_sids: list[str] = []

        with self.conn:
            if sids:
                for i in range(0, len(sids), 400):
                    chunk = sids[i : i + 400]
                    ph = ",".join("?" * len(chunk))
                    sql = (
                        f"SELECT id, session_id, file_path, sources FROM sessions "
                        f"WHERE agent=? AND session_id IN ({ph})"
                    )
                    params: list[Any] = [agent, *chunk]
                    if storage is not None:
                        sql += " AND storage=?"
                        params.append(str(storage))
                    rows = self.conn.execute(sql, params).fetchall()
                    if not rows:
                        continue
                    row_ids = [int(r["id"]) for r in rows]
                    deleted_sids.extend(str(r["session_id"]) for r in rows)
                    for r in rows:
                        if r["file_path"]:
                            cand_sources.add(str(r["file_path"]))
                        try:
                            srcs = orjson.loads(r["sources"] or "[]")
                            if isinstance(srcs, list):
                                for sp in srcs:
                                    if sp:
                                        cand_sources.add(str(sp))
                        except orjson.JSONDecodeError:
                            pass
                    rph = ",".join("?" * len(row_ids))
                    for mr in self.conn.execute(
                        f"SELECT DISTINCT src FROM messages WHERE session_rowid IN ({rph})",
                        row_ids,
                    ).fetchall():
                        if mr["src"]:
                            cand_sources.add(str(mr["src"]))
                    self.conn.execute(
                        f"DELETE FROM message_tools WHERE message_id IN"
                        f" (SELECT id FROM messages WHERE session_rowid IN ({rph}))",
                        row_ids,
                    )
                    self.conn.execute(
                        f"DELETE FROM messages WHERE session_rowid IN ({rph})",
                        row_ids,
                    )
                    cur = self.conn.execute(
                        f"DELETE FROM sessions WHERE id IN ({rph})",
                        row_ids,
                    )
                    deleted_rows += cur.rowcount

            for src in sorted(cand_sources):
                has_msg = self.conn.execute(
                    "SELECT 1 FROM messages WHERE src=? LIMIT 1", (src,)
                ).fetchone()
                if has_msg is not None:
                    continue
                has_sess = self.conn.execute(
                    "SELECT 1 FROM sessions WHERE file_path=? LIMIT 1", (src,)
                ).fetchone()
                if has_sess is not None:
                    continue
                self.conn.execute("DELETE FROM sources WHERE path=?", (src,))

        cache = getattr(self, "_session_row_cache", None)
        if cache and deleted_sids:
            for sid in deleted_sids:
                cache.pop((agent, sid), None)
        return deleted_rows

    def clear_live_sources_for_sessions(
        self, agent: str, session_ids: list[str] | tuple[str, ...] | set[str]
    ) -> int:
        """Clear live ``sources`` watermarks for *agent* / *session_ids* so the next
        incremental scan re-indexes surviving live transcripts (e.g. after deleting
        only the `.sdx` archive copy of a dual-resident session)."""
        sids = {str(s) for s in session_ids if s}
        removed = 0
        with self.conn:
            if agent in ("zcode", "opencode"):
                cur = self.conn.execute(
                    "DELETE FROM sources WHERE agent=? AND storage='live'", (agent,)
                )
                removed += cur.rowcount
            elif sids:
                keys = [f"{agent}:{sid}" for sid in sorted(sids)]
                for i in range(0, len(keys), 400):
                    chunk = keys[i : i + 400]
                    ph = ",".join("?" * len(chunk))
                    cur = self.conn.execute(
                        f"DELETE FROM sources WHERE agent=? AND storage='live'"
                        f" AND session_key IN ({ph})",
                        [agent, *chunk],
                    )
                    removed += cur.rowcount
        return removed

    def delete_agent(self, agent: str) -> None:
        """Remove all indexed data for a single agent (live + archive, online + offline)."""
        with self.conn:
            self.conn.execute("DELETE FROM message_tools WHERE agent=?", (agent,))
            self.conn.execute("DELETE FROM messages WHERE agent=?", (agent,))
            self.conn.execute("DELETE FROM sources WHERE agent=?", (agent,))
            self.conn.execute("DELETE FROM sessions WHERE agent=?", (agent,))
        cache = getattr(self, "_session_row_cache", None)
        if cache:
            for k in [k for k in cache if k[0] == agent]:
                del cache[k]

    def delete_agent_online(
        self, agent: str, *, include_offline_archives: bool = False
    ) -> None:
        """Remove indexed data for *agent*, preserving sessions on offline archive mounts
        unless *include_offline_archives* is True."""
        if include_offline_archives:
            self.delete_agent(agent)
            return
        offline_session_clause = (
            "storage = 'archive' AND archive_mount <> ''"
            " AND NOT EXISTS ("
            "   SELECT 1 FROM archive_mounts am"
            "   WHERE am.mount_id = sessions.archive_mount AND am.online = 1"
            " )"
        )
        offline_source_clause = (
            "storage = 'archive' AND mount_id <> ''"
            " AND NOT EXISTS ("
            "   SELECT 1 FROM archive_mounts am"
            "   WHERE am.mount_id = sources.mount_id AND am.online = 1"
            " )"
        )
        with self.conn:
            self.conn.execute(
                f"""
                DELETE FROM message_tools
                WHERE agent = ?
                  AND message_id IN (
                    SELECT m.id FROM messages m
                    WHERE m.agent = ?
                      AND m.session_rowid NOT IN (
                        SELECT id FROM sessions WHERE agent = ? AND ({offline_session_clause})
                      )
                  )
                """,
                (agent, agent, agent),
            )
            self.conn.execute(
                f"""
                DELETE FROM messages
                WHERE agent = ?
                  AND session_rowid NOT IN (
                    SELECT id FROM sessions WHERE agent = ? AND ({offline_session_clause})
                  )
                """,
                (agent, agent),
            )
            self.conn.execute(
                f"DELETE FROM sources WHERE agent = ? AND NOT ({offline_source_clause})",
                (agent,),
            )
            self.conn.execute(
                f"DELETE FROM sessions WHERE agent = ? AND NOT ({offline_session_clause})",
                (agent,),
            )
        cache = getattr(self, "_session_row_cache", None)
        if cache:
            for k in [k for k in cache if k[0] == agent]:
                del cache[k]

    def get_message(self, msg_id: int) -> dict[str, Any] | None:
        row = self.conn.execute(
            "SELECT * FROM messages WHERE id=?", (msg_id,)
        ).fetchone()
        return dict(row) if row else None

    # -- archive mounts & zero-orphan rebind --------------------------------

    def upsert_archive_mount(
        self, mount: ArchiveMount | dict[str, Any], *, commit: bool = True
    ) -> None:
        """Insert or update a row in ``archive_mounts``."""
        if isinstance(mount, dict):
            mount_id = str(mount["mount_id"])
            label = str(mount.get("label") or "")
            root_path = str(mount.get("root_path") or "")
            removable = 1 if mount.get("removable") else 0
            online = 1 if mount.get("online", True) else 0
            last_seen_ts = int(mount.get("last_seen_ts") or (int(time.time() * 1000) if online else 0))
        else:
            mount_id = str(mount.mount_id)
            label = str(mount.label or "")
            root_path = str(mount.root_path)
            removable = 1 if mount.removable else 0
            online = 1 if mount.online else 0
            last_seen_ts = int(time.time() * 1000) if online else 0

        def _write() -> None:
            self.conn.execute(
                """
                INSERT INTO archive_mounts(mount_id, label, root_path, removable, online, last_seen_ts)
                VALUES(?,?,?,?,?,?)
                ON CONFLICT(mount_id) DO UPDATE SET
                  label=CASE WHEN excluded.label <> '' THEN excluded.label ELSE archive_mounts.label END,
                  root_path=CASE WHEN excluded.root_path <> '' THEN excluded.root_path ELSE archive_mounts.root_path END,
                  removable=excluded.removable,
                  online=excluded.online,
                  last_seen_ts=CASE WHEN excluded.online = 1 THEN excluded.last_seen_ts ELSE archive_mounts.last_seen_ts END
                """,
                (mount_id, label, root_path, removable, online, last_seen_ts),
            )

        if commit:
            with self.conn:
                _write()
        else:
            _write()

    def set_mount_online(
        self, mount_id: str, online: bool, *, commit: bool = True
    ) -> None:
        """Update the ``online`` flag for an existing archive mount."""
        now_ms = int(time.time() * 1000)
        on_val = 1 if online else 0

        def _write() -> None:
            if online:
                self.conn.execute(
                    "UPDATE archive_mounts SET online=?, last_seen_ts=? WHERE mount_id=?",
                    (on_val, now_ms, mount_id),
                )
            else:
                self.conn.execute(
                    "UPDATE archive_mounts SET online=? WHERE mount_id=?",
                    (on_val, mount_id),
                )

        if commit:
            with self.conn:
                _write()
        else:
            _write()

    def list_archive_mounts(self) -> list[dict[str, Any]]:
        """List all known archive mounts with online status and indexed session counts."""
        rows = self.conn.execute(
            """
            SELECT am.mount_id, am.label, am.root_path, am.removable,
                   am.online, am.last_seen_ts,
                   COUNT(s.id) AS sessions
            FROM archive_mounts am
            LEFT JOIN sessions s
              ON s.storage = 'archive' AND s.archive_mount = am.mount_id
            GROUP BY am.mount_id
            ORDER BY am.online DESC, am.removable ASC, am.mount_id ASC
            """
        ).fetchall()
        return [
            {
                "mount_id": str(r["mount_id"]),
                "label": str(r["label"] or ""),
                "root_path": str(r["root_path"] or ""),
                "removable": bool(r["removable"]),
                "online": bool(r["online"]),
                "last_seen_ts": int(r["last_seen_ts"] or 0),
                "sessions": int(r["sessions"] or 0),
            }
            for r in rows
        ]

    def get_archive_mount(self, mount_id: str) -> dict[str, Any] | None:
        """Return a single mount record by *mount_id*, or ``None``."""
        r = self.conn.execute(
            """
            SELECT am.mount_id, am.label, am.root_path, am.removable,
                   am.online, am.last_seen_ts,
                   COUNT(s.id) AS sessions
            FROM archive_mounts am
            LEFT JOIN sessions s
              ON s.storage = 'archive' AND s.archive_mount = am.mount_id
            WHERE am.mount_id = ?
            GROUP BY am.mount_id
            """,
            (mount_id,),
        ).fetchone()
        if r is None:
            return None
        return {
            "mount_id": str(r["mount_id"]),
            "label": str(r["label"] or ""),
            "root_path": str(r["root_path"] or ""),
            "removable": bool(r["removable"]),
            "online": bool(r["online"]),
            "last_seen_ts": int(r["last_seen_ts"] or 0),
            "sessions": int(r["sessions"] or 0),
        }

    def rebind_session_to_archive(
        self,
        agent: str,
        session_id: str,
        *,
        archive_mount: str,
        archive_relpath: str,
        archived_at: int,
        source_host: str,
        root_session_id: str,
        content_sha256: str,
        session_idx: int,
        frame_map: list[list[int]] | dict[int, tuple[int, int]],
    ) -> bool:
        """Zero-orphan in-place rebinding of an indexed live session to an `.sdx` bundle.

        Updates ``sessions`` metadata and ``messages.{src, locator, msg_key}`` while
        preserving ``messages.id`` (hence ``messages_fts.rowid``) whenever the indexed
        message count matches the canonical stream described by *frame_map*.

        Returns ``True`` if rebound in place, or ``False`` if the session is missing or
        its indexed message count differs from *frame_map* (caller should fall back to
        normal archive scan).
        """
        from .archive.format import normalize_archive_relpath
        from .archive.provider import make_sdx_uri

        sess = self.get_session(agent, session_id)
        if sess is None:
            return False
        srow = int(sess["id"])

        seq_to_fl: dict[int, tuple[int, int]] = {}
        if isinstance(frame_map, dict):
            for seq, fl in frame_map.items():
                seq_to_fl[int(seq)] = (int(fl[0]), int(fl[1]))
        else:
            for f_idx, f_entry in enumerate(frame_map):
                start_seq, count = int(f_entry[0]), int(f_entry[1])
                for offset in range(count):
                    seq_to_fl[start_seq + offset] = (f_idx, offset)

        msg_rows = self.conn.execute(
            "SELECT id, msg_key FROM messages WHERE session_rowid=? ORDER BY ts_ms ASC, id ASC",
            (srow,),
        ).fetchall()
        if len(msg_rows) != len(seq_to_fl):
            return False
        if any(i not in seq_to_fl for i in range(len(msg_rows))):
            return False

        norm_rel = normalize_archive_relpath(archive_relpath)
        sdx_uri = make_sdx_uri(archive_mount, norm_rel)
        sources_json = orjson.dumps([sdx_uri]).decode()

        with self.conn:
            self.conn.execute(
                """
                UPDATE sessions SET
                  storage='archive',
                  file_path=?,
                  sources=?,
                  archive_mount=?,
                  archive_relpath=?,
                  archived_at=?,
                  source_host=?,
                  root_session_id=?,
                  content_sha256=?
                WHERE id=?
                """,
                (
                    sdx_uri,
                    sources_json,
                    str(archive_mount),
                    norm_rel,
                    int(archived_at or 0),
                    str(source_host or ""),
                    str(root_session_id or session_id),
                    str(content_sha256 or ""),
                    srow,
                ),
            )
            # Guard against transient msg_key collisions during re-rebind
            if any(str(r["msg_key"]).startswith("sdx:") for r in msg_rows):
                self.conn.execute(
                    "UPDATE messages SET msg_key = '__rebind__' || id WHERE session_rowid=?",
                    (srow,),
                )
            for seq, mrow in enumerate(msg_rows):
                frame, line_in_frame = seq_to_fl[seq]
                new_loc = {
                    "kind": "sdx",
                    "mount_id": str(archive_mount),
                    "relpath": norm_rel,
                    "session_idx": int(session_idx),
                    "session_id": str(session_id),
                    "seq": seq,
                    "frame": frame,
                    "line_in_frame": line_in_frame,
                }
                new_key = f"sdx:{agent}:{session_id}:{seq}"
                self.conn.execute(
                    "UPDATE messages SET src=?, locator=?, msg_key=? WHERE id=?",
                    (sdx_uri, orjson.dumps(new_loc).decode(), new_key, int(mrow["id"])),
                )
        return True

    # -- sources (scan watermarks) ------------------------------------------

    def get_source(self, path: str) -> dict[str, Any] | None:
        row = self.conn.execute(
            "SELECT * FROM sources WHERE path=?", (path,)
        ).fetchone()
        if not row:
            return None
        out = dict(row)
        try:
            out["state"] = json.loads(out.get("state") or "{}")
        except json.JSONDecodeError:
            out["state"] = {}
        return out

    def set_source(
        self,
        path: str,
        agent: str,
        session_key: str,
        size: int,
        mtime_ns: int,
        state: dict,
        *,
        storage: str = "live",
        mount_id: str = "",
    ) -> None:
        self.conn.execute(
            """
            INSERT INTO sources(path, agent, session_key, size, mtime_ns, state, storage, mount_id)
            VALUES(?,?,?,?,?,?,?,?)
            ON CONFLICT(path) DO UPDATE SET agent=excluded.agent,
              session_key=excluded.session_key, size=excluded.size,
              mtime_ns=excluded.mtime_ns, state=excluded.state,
              storage=excluded.storage, mount_id=excluded.mount_id
            """,
            (
                path,
                agent,
                session_key,
                size,
                mtime_ns,
                json.dumps(state),
                str(storage or "live"),
                str(mount_id or ""),
            ),
        )

    # -- misc ---------------------------------------------------------------

    def stats(self) -> dict[str, Any]:
        def one(sql: str, params: tuple = ()) -> int:
            return int(self.conn.execute(sql, params).fetchone()[0])

        agents = [
            dict(r)
            for r in self.conn.execute(
                """
                SELECT s.agent AS agent, COUNT(DISTINCT s.id) AS sessions,
                       SUM(s.msg_count) AS messages, MAX(s.last_ts) AS last_ts
                FROM sessions s GROUP BY s.agent ORDER BY s.agent
                """
            )
        ]
        u_row = self.conn.execute(
            """
            SELECT COALESCE(SUM(input_tokens), 0) AS input_tokens,
                   COALESCE(SUM(fresh_input_tokens), 0) AS fresh_input_tokens,
                   COALESCE(SUM(cache_read_tokens), 0) AS cache_read_tokens,
                   COALESCE(SUM(cache_write_tokens), 0) AS cache_write_tokens,
                   COALESCE(SUM(output_tokens), 0) AS output_tokens,
                   COALESCE(SUM(reasoning_tokens), 0) AS reasoning_tokens,
                   SUM(cost_usd) AS cost_usd,
                   COALESCE(SUM(large_cache_misses), 0) AS large_cache_misses,
                   COALESCE(SUM(large_cache_miss_tokens), 0) AS large_cache_miss_tokens
            FROM sessions
            """
        ).fetchone()
        return {
            "index_path": str(self.path),
            "index_size_bytes": self.path.stat().st_size if self.path.exists() else 0,
            "sessions": one("SELECT COUNT(*) FROM sessions"),
            "live_sessions": one("SELECT COUNT(*) FROM sessions WHERE storage = 'live'"),
            "archived_sessions": one("SELECT COUNT(*) FROM sessions WHERE storage = 'archive'"),
            "messages": one("SELECT COUNT(*) FROM messages"),
            "tools_indexed": self.tools_indexed(),
            "agents": agents,
            "archive_mounts": self.list_archive_mounts(),
            "usage": usage_summary_dict(
                input_tokens=u_row["input_tokens"],
                fresh_input_tokens=u_row["fresh_input_tokens"],
                cache_read_tokens=u_row["cache_read_tokens"],
                cache_write_tokens=u_row["cache_write_tokens"],
                output_tokens=u_row["output_tokens"],
                reasoning_tokens=u_row["reasoning_tokens"],
                cost_usd=u_row["cost_usd"],
                large_cache_misses=u_row["large_cache_misses"],
                large_cache_miss_tokens=u_row["large_cache_miss_tokens"],
            ),
            "last_scan": int(self.get_meta("last_scan", "0") or 0),
        }

    def mark_scan(self) -> None:
        self.set_meta("last_scan", str(int(time.time() * 1000)))
        self.conn.commit()

    def close(self) -> None:
        self.conn.close()

    def rebuild(self) -> None:
        """Drop all index content (cheaper than row-by-row deletes on large
        FTS tables; keeps the database file). Reclaims orphan postings and
        truncates freed pages on disk."""
        with self.conn:
            self.conn.execute("DROP TABLE IF EXISTS messages_fts")
            self.conn.execute("DROP TABLE IF EXISTS message_tools")
            self.conn.execute("DROP TABLE IF EXISTS messages")
            self.conn.execute("DROP TABLE IF EXISTS sources")
            self.conn.execute("DROP TABLE IF EXISTS archive_mounts")
            self.conn.execute("DROP TABLE IF EXISTS sessions")
            self.conn.execute("DROP TABLE IF EXISTS meta")
        self._reclaim_space()
        with self.conn:
            self.conn.executescript(SCHEMA)
            self.set_meta("schema_version", str(SCHEMA_VERSION))
            self.set_meta("tools_indexed", "1")
        self._session_row_cache = {}
