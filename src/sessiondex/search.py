"""Query layer: combined filters + FTS5 full-text matching over the index."""
from __future__ import annotations

import datetime as _dt
import html
import re
import unicodedata
from typing import Any

from . import tokenize
from .config import _home
from .index import Index

_CJK_CHAR = re.compile(r"[\u2e80-\u9fff\uac00-\ud7af\uf900-\ufaff\uff00-\uffef]")
_WIN_PATH_RE = re.compile(r"^(?:[A-Za-z]:/|//)")


def _cwd_sql(cwd: str, col: str) -> tuple[str, str]:
    """Build a SQLite GLOB predicate for *cwd* expanding leading ``~``,
    stripping bare trailing slashes (common from zsh tab-completion), and
    normalizing Windows slashes and case while keeping POSIX paths exact."""
    if not cwd.isascii():
        cwd = unicodedata.normalize("NFC", cwd)
    expanded = cwd
    if expanded == "~" or expanded.startswith(("~/", "~\\")):
        home = str(_home())
        expanded = home + expanded[1:]
    norm = expanded.replace("\\", "/")
    has_glob = any(c in norm for c in "*?[")
    if not has_glob:
        # Strip trailing slash unless it's POSIX root "/" or Windows drive root "C:/"
        while len(norm) > 1 and norm.endswith("/") and not (
            len(norm) == 3 and norm[0].isalpha() and norm[1] == ":"
        ):
            norm = norm[:-1]
        glob = norm + "*"
    else:
        glob = norm
    col_norm = f"replace({col}, '\\', '/')"
    if "\\" in expanded or _WIN_PATH_RE.match(norm):
        return f"lower({col_norm}) GLOB ?", glob.lower()
    return f"{col_norm} GLOB ?", glob


def has_cjk(s: str) -> bool:
    return bool(_CJK_CHAR.search(s))


# -- date parsing -----------------------------------------------------------


def parse_date(value: str | None, *, end: bool = False) -> int | None:
    """Resolve a date filter to epoch ms. Supports today / yesterday /
    -Nm / -Nh / -Nd / -Nw / YYYY-MM-DD / ISO datetime. Naive datetimes use local time."""
    if not value:
        return None
    v = value.strip().lower()
    now = _dt.datetime.now().astimezone()
    day = None
    if v == "today":
        day = now.replace(hour=0, minute=0, second=0, microsecond=0)
    elif v == "yesterday":
        day = (now - _dt.timedelta(days=1)).replace(
            hour=0, minute=0, second=0, microsecond=0
        )
    elif re.fullmatch(r"-\d+[mhdw]", v):
        n, unit = int(v[1:-1]), v[-1]
        if unit == "m":
            delta = _dt.timedelta(minutes=n)
        elif unit == "h":
            delta = _dt.timedelta(hours=n)
        elif unit == "d":
            delta = _dt.timedelta(days=n)
        else:
            delta = _dt.timedelta(days=n * 7)
        return int((now - delta).timestamp() * 1000)
    elif re.fullmatch(r"\d{4}-\d{2}-\d{2}", v):
        day = _dt.datetime.strptime(v, "%Y-%m-%d").astimezone()
    else:
        s = value.strip()
        if s.endswith(("Z", "z")):
            s = s[:-1] + "+00:00"
        try:
            dt = _dt.datetime.fromisoformat(s)
        except ValueError:
            raise ValueError(f"invalid date filter: {value!r}") from None
        if dt.tzinfo is None:
            dt = dt.astimezone()
        return int(dt.timestamp() * 1000)
    if end:
        day = day + _dt.timedelta(days=1, milliseconds=-1)
    return int(day.timestamp() * 1000)


# -- filter building ----------------------------------------------------------


class Filters:
    """Shared SQL filter builder for message-level queries."""

    def __init__(
        self,
        agents: list[str] | None = None,
        roles: list[str] | None = None,
        ts_from: int | None = None,
        ts_to: int | None = None,
        tools: list[str] | None = None,
        cwd: str | None = None,
        session_id: str | None = None,
        subagent: bool | None = None,
        models: list[str] | None = None,
        use_tools_index: bool = False,
    ):
        self.agents = [a.strip().lower() for a in agents or [] if a.strip()]
        self.roles = [r.strip().lower() for r in roles or [] if r.strip()]
        self.ts_from = ts_from
        self.ts_to = ts_to
        self.tools = [t.strip() for t in tools or [] if t.strip()]
        self.cwd = (cwd or "").strip() or None
        self.session_id = (session_id or "").strip() or None
        self.subagent = subagent
        self.models = [m.strip() for m in models or [] if m.strip()]
        self.use_tools_index = use_tools_index

    def sql(self, msg_alias: str = "m", sess_alias: str = "s") -> tuple[str, list]:
        where: list[str] = []
        params: list = []
        if self.agents:
            where.append(f"{msg_alias}.agent IN ({','.join('?' * len(self.agents))})")
            params.extend(self.agents)
        if self.roles:
            where.append(f"{msg_alias}.role IN ({','.join('?' * len(self.roles))})")
            params.extend(self.roles)
        if self.ts_from is not None:
            where.append(f"{msg_alias}.ts_ms >= ?")
            params.append(self.ts_from)
        if self.ts_to is not None:
            where.append(f"{msg_alias}.ts_ms <= ?")
            params.append(self.ts_to)
        if self.tools:
            marks = ",".join("?" * len(self.tools))
            if self.use_tools_index:
                where.append(
                    f"{msg_alias}.id IN ("
                    f"SELECT mt.message_id FROM message_tools mt"
                    f" WHERE mt.tool_lower IN ({marks}))"
                )
            else:
                where.append(
                    f"EXISTS (SELECT 1 FROM json_each({msg_alias}.tools) je"
                    f" WHERE lower(json_extract(je.value, '$.name')) IN ({marks}))"
                )
            params.extend(t.lower() for t in self.tools)
        if self.cwd:
            clause, glob = _cwd_sql(self.cwd, f"{sess_alias}.cwd")
            where.append(clause)
            params.append(glob)
        if self.session_id:
            where.append(f"{sess_alias}.session_id = ?")
            params.append(self.session_id)
        if self.subagent is not None:
            where.append(f"{msg_alias}.subagent = ?")
            params.append(int(self.subagent))
        if self.models:
            clauses: list[str] = []
            for m_pat in self.models:
                if any(c in m_pat for c in "*?["):
                    clauses.append(f"lower({msg_alias}.model) GLOB ?")
                    params.append(m_pat.lower())
                else:
                    clauses.append(f"lower({msg_alias}.model) = ?")
                    params.append(m_pat.lower())
            where.append("(" + " OR ".join(clauses) + ")")
        return (" AND ".join(where), params) if where else ("1=1", params)


# -- snippets -----------------------------------------------------------------


def make_snippet(text: str, query: str | None, width: int = 160) -> str:
    """HTML snippet of *text* around the first query match, ``<mark>``-ed."""
    if not text:
        return ""
    if not text.isascii():
        text = unicodedata.normalize("NFC", text)
    if query:
        terms = tokenize.tokenize(query)
        patterns = []
        for term in terms:
            if has_cjk(term):
                patterns.append(re.escape(term))
            else:
                patterns.append(rf"\b{re.escape(term)}")
        if patterns:
            rx = re.compile("|".join(patterns), re.IGNORECASE)
            m = rx.search(text)
            if m:
                start = max(0, m.start() - width // 2)
                end = min(len(text), start + width)
                segment = text[start:end]
                parts: list[str] = []
                last = 0
                for mm in rx.finditer(segment):
                    parts.append(html.escape(segment[last : mm.start()]))
                    parts.append(f"<mark>{html.escape(mm.group(0))}</mark>")
                    last = mm.end()
                parts.append(html.escape(segment[last:]))
                prefix = "…" if start > 0 else ""
                suffix = "…" if end < len(text) else ""
                return f"{prefix}{''.join(parts)}{suffix}"
    return html.escape(text[:width]) + ("…" if len(text) > width else "")


def _iso(ms: int | None) -> str | None:
    if not ms:
        return None
    return (
        _dt.datetime.fromtimestamp(ms / 1000, tz=_dt.timezone.utc)
        .astimezone()
        .isoformat(timespec="seconds")
    )


def _msg_row(row: Any, query: str | None) -> dict:
    import orjson

    d = dict(row)
    session = {
        "session_id": d.pop("session_id", None),
        "title": d.pop("title", None),
        "cwd": d.pop("session_cwd", None),
        "subagent": bool(d.pop("session_sub", 0)),
    }
    text = d.get("text") or ""
    reasoning = d.get("reasoning") or ""
    tools = orjson.loads(d.get("tools") or "[]")
    locator = orjson.loads(d.get("locator") or "{}")

    snippet = make_snippet(text, query)
    if query and "<mark>" not in snippet:
        r_snip = make_snippet(reasoning, query)
        if r_snip:
            snippet = "[thinking] " + r_snip
    if query and "<mark>" not in snippet:
        previews = " ".join(
            f"{t.get('name', '')} {t.get('input_summary', '')}"
            f" {t.get('output_preview', '')}"
            for t in tools
        )
        t_snip = make_snippet(previews, query)
        if t_snip and "<mark>" in t_snip:
            snippet = "[tools] " + t_snip
    if query and "<mark>" not in snippet:
        # the hit is beyond the stored excerpts — regenerate from source
        deep = _deep_snippet(d.get("agent"), locator, query)
        if deep:
            snippet = deep
    return {
        "id": d["id"],
        "agent": d["agent"],
        "role": d["role"],
        "model": d.get("model") or "",
        "ts": _iso(d.get("ts_ms")),
        "ts_ms": d.get("ts_ms"),
        "subagent": bool(d.get("subagent")),
        "tools": tools,
        "locator": locator,
        "text": text,
        "reasoning": reasoning,
        "snippet": snippet,
        "score": round(d["score"], 3) if d.get("score") is not None else None,
        "session": session,
    }


def _deep_snippet(agent: str | None, locator: dict, query: str) -> str:
    """Snippet from the original storage for hits outside stored excerpts."""
    if not agent or not locator:
        return ""
    from . import reader

    try:
        context = reader.context_text(agent, locator)
    except Exception:  # noqa: BLE001 - snippet is best-effort
        return ""
    snip = make_snippet(context, query)
    return f"[source] {snip}" if "<mark>" in snip else ""


# -- public search API ----------------------------------------------------------


def search_messages(
    idx: Index,
    q: str | None = None,
    *,
    agents: list[str] | None = None,
    roles: list[str] | None = None,
    ts_from: int | None = None,
    ts_to: int | None = None,
    tools: list[str] | None = None,
    cwd: str | None = None,
    session_id: str | None = None,
    subagent: bool | None = None,
    models: list[str] | None = None,
    fields: list[str] | None = None,
    order: str = "bm25",
    prefer: list[str] | None = None,
    limit: int = 50,
    offset: int = 0,
) -> dict:
    """Message-level search.

    ``order``: ``bm25`` (relevance, default with a query) or ``ts`` (newest
    first). ``prefer`` ("user"/"assistant") does NOT filter — it moves the
    preferred roles to the top of the result list ("search everything, but
    rank these first"). ``fields`` optionally scopes full-text matching to a
    subset of ``text``, ``reasoning``, ``tools``, ``outputs``.
    """
    norm_fields = tokenize.normalize_fields(fields)
    f = Filters(
        agents, roles, ts_from, ts_to, tools, cwd, session_id, subagent,
        models, use_tools_index=idx.tools_indexed(),
    )
    where, params = f.sql()
    match = tokenize.fts_query(q, fields=norm_fields) if q and q.strip() else None
    join = (
        "FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid"
        if match
        else "FROM messages m"
    )
    join += " JOIN sessions s ON s.id = m.session_rowid"
    cond = ("messages_fts MATCH ? AND " + where) if match else where
    mparams = ([match] if match else []) + params
    # column weights: text > tool calls > reasoning > tool outputs
    rank = (
        "bm25(messages_fts, 1.0, 0.5, 0.8, 0.2)"
        if match
        else "m.ts_ms"
    )
    prefer_clause = ""
    if prefer:
        wanted = [p.lower() for p in prefer if p.lower() in ("user", "assistant")]
        if wanted:
            cases = " ".join(f"WHEN m.role='{r}' THEN 0" for r in wanted)
            prefer_clause = f"CASE {cases} ELSE 1 END ASC, "
    order_sql = prefer_clause + (
        f"{rank} ASC" if (match and order != "ts") else "m.ts_ms DESC"
    )
    total = idx.conn.execute(
        f"SELECT COUNT(*) {join} WHERE {cond}", mparams
    ).fetchone()[0]
    rows = idx.conn.execute(
        f"""
        SELECT m.*, s.session_id, s.title, s.cwd AS session_cwd,
               s.subagent AS session_sub
               {f', {rank} AS score' if match else ''}
        {join} WHERE {cond}
        ORDER BY {order_sql}
        LIMIT ? OFFSET ?
        """,
        mparams + [int(limit), int(offset)],
    ).fetchall()
    return {"total": int(total), "items": [_msg_row(r, q) for r in rows]}


def _snippet_for_message(idx: Index, msg_id: int, query: str | None) -> str:
    row = idx.conn.execute(
        """
        SELECT m.*, s.session_id, s.title, s.cwd AS session_cwd,
               s.subagent AS session_sub
        FROM messages m JOIN sessions s ON s.id = m.session_rowid
        WHERE m.id = ?
        """,
        (msg_id,),
    ).fetchone()
    if row is None:
        return ""
    return _msg_row(row, query).get("snippet") or ""


def search_sessions(
    idx: Index,
    q: str | None = None,
    *,
    agents: list[str] | None = None,
    roles: list[str] | None = None,
    ts_from: int | None = None,
    ts_to: int | None = None,
    tools: list[str] | None = None,
    cwd: str | None = None,
    session_id: str | None = None,
    subagent: bool | None = None,
    models: list[str] | None = None,
    fields: list[str] | None = None,
    order: str | None = None,
    prefer: list[str] | None = None,
    limit: int = 50,
    offset: int = 0,
) -> dict:
    """Session-level search: sessions are returned when at least one message
    matches every filter (including full-text *q*).

    Filter-only queries aggregate directly in SQL (exact total across the full
    index). Full-text queries aggregate lightweight FTS hits (up to 5000
    messages) without hydrating snippets/disk reads for non-returned rows,
    honoring ``prefer`` and computing ``best_message_id`` + ``best_snippet``
    only for the returned page.
    """
    norm_fields = tokenize.normalize_fields(fields)
    f = Filters(
        agents, roles, ts_from, ts_to, tools, cwd, session_id, subagent,
        models, use_tools_index=idx.tools_indexed(),
    )
    where, params = f.sql()
    match = tokenize.fts_query(q, fields=norm_fields) if q and q.strip() else None
    wanted_prefer = {
        p.lower() for p in (prefer or []) if p.lower() in ("user", "assistant")
    }

    if not match:
        # Direct SQL aggregation: exact totals and fast pagination over all sessions
        if wanted_prefer:
            cases = " ".join(f"WHEN m.role='{r}' THEN 0" for r in sorted(wanted_prefer))
            pref_expr = f"MIN(CASE {cases} ELSE 1 END)"
        else:
            pref_expr = "1"
        total = int(
            idx.conn.execute(
                f"SELECT COUNT(DISTINCT s.id)"
                f" FROM messages m JOIN sessions s ON s.id = m.session_rowid"
                f" WHERE {where}",
                params,
            ).fetchone()[0]
        )
        rows = idx.conn.execute(
            f"""
            SELECT s.id AS srow, s.agent, s.session_id, s.title, s.cwd,
                   s.subagent, s.first_ts, s.last_ts, s.msg_count, s.models,
                   COUNT(*) AS matched, MAX(m.ts_ms) AS latest_ts,
                   MAX(m.id) AS latest_msg_id,
                   {pref_expr} AS pref_rank
            FROM messages m JOIN sessions s ON s.id = m.session_rowid
            WHERE {where}
            GROUP BY s.id
            ORDER BY pref_rank ASC, latest_ts DESC
            LIMIT ? OFFSET ?
            """,
            params + [int(limit), int(offset)],
        ).fetchall()
        items = [
            {
                "agent": r["agent"],
                "session_id": r["session_id"],
                "title": r["title"] or "",
                "cwd": r["cwd"] or "",
                "subagent": bool(r["subagent"]),
                "first_ts": _iso(r["first_ts"] or 0),
                "last_ts": _iso(r["last_ts"] or r["latest_ts"]),
                "msg_count": r["msg_count"] or r["matched"],
                "matched_messages": int(r["matched"]),
                "models": [m for m in str(r["models"] or "").split(",") if m],
                "best_message_id": int(r["latest_msg_id"]) if r["latest_msg_id"] else None,
            }
            for r in rows
        ]
        return {"total": total, "items": items}

    # Full-text session aggregation: lightweight scan (no snippet hydration yet)
    rank = "bm25(messages_fts, 1.0, 0.5, 0.8, 0.2)"
    effective_order = order or "bm25"
    prefer_clause = ""
    if wanted_prefer:
        cases = " ".join(f"WHEN m.role='{r}' THEN 0" for r in sorted(wanted_prefer))
        prefer_clause = f"CASE {cases} ELSE 1 END ASC, "
    order_sql = prefer_clause + (
        f"{rank} ASC" if effective_order != "ts" else "m.ts_ms DESC"
    )
    hit_rows = idx.conn.execute(
        f"""
        SELECT m.id, m.session_rowid, m.agent, m.role, m.ts_ms, {rank} AS score
        FROM messages_fts
        JOIN messages m ON m.id = messages_fts.rowid
        JOIN sessions s ON s.id = m.session_rowid
        WHERE messages_fts MATCH ? AND {where}
        ORDER BY {order_sql}
        LIMIT 5000
        """,
        [match] + params,
    ).fetchall()

    groups: dict[int, dict] = {}
    for r in hit_rows:
        srow = int(r["session_rowid"])
        is_pref = bool(wanted_prefer and r["role"] in wanted_prefer)
        score = float(r["score"])
        ts_ms = int(r["ts_ms"] or 0)
        mid = int(r["id"])
        g = groups.get(srow)
        if g is None:
            g = {
                "srow": srow,
                "agent": r["agent"],
                "matched": 0,
                "best": score,
                "best_msg_id": mid,
                "best_pref": is_pref,
                "latest": ts_ms,
                "preferred": is_pref,
            }
            groups[srow] = g
        g["matched"] += 1
        if is_pref:
            g["preferred"] = True
        # track best representative message (preferred role beats non-preferred)
        if (is_pref and not g["best_pref"]) or (
            is_pref == g["best_pref"]
            and (
                (effective_order == "ts" and ts_ms > g["latest"])
                or (effective_order != "ts" and score < g["best"])
            )
        ):
            g["best"] = score
            g["best_msg_id"] = mid
            g["best_pref"] = is_pref
        if ts_ms > g["latest"]:
            g["latest"] = ts_ms

    if effective_order == "ts":
        ranked = sorted(
            groups.values(),
            key=lambda g: (0 if g["preferred"] else 1, -g["latest"]),
        )
    else:
        ranked = sorted(
            groups.values(),
            key=lambda g: (0 if g["preferred"] else 1, g["best"], -g["latest"]),
        )
    total = len(ranked)
    page = ranked[int(offset) : int(offset) + int(limit)]
    items = []
    for g in page:
        row = idx.get_session_row(g["srow"]) or {}
        items.append(
            {
                "agent": row.get("agent") or g["agent"],
                "session_id": row.get("session_id") or "",
                "title": row.get("title") or "",
                "cwd": row.get("cwd") or "",
                "subagent": bool(row.get("subagent", False)),
                "first_ts": _iso(row.get("first_ts") or 0),
                "last_ts": _iso(row.get("last_ts") or g["latest"]),
                "msg_count": row.get("msg_count", g["matched"]),
                "matched_messages": g["matched"],
                "models": [
                    m for m in str(row.get("models") or "").split(",") if m
                ],
                "best_message_id": g["best_msg_id"],
                "best_snippet": _snippet_for_message(idx, g["best_msg_id"], q),
            }
        )
    return {"total": total, "items": items}


def list_models(
    idx: Index,
    *,
    agents: list[str] | None = None,
    cwd: str | None = None,
    ts_from: int | None = None,
    ts_to: int | None = None,
) -> list[dict]:
    """Distinct models in the index, with message/session counts and span."""
    where = ["m.model <> ''"]
    params: list = []
    agents = [a.strip().lower() for a in agents or [] if a.strip()]
    if agents:
        where.append(f"m.agent IN ({','.join('?' * len(agents))})")
        params.extend(agents)
    if cwd:
        clause, glob = _cwd_sql(cwd, "s.cwd")
        where.append(clause)
        params.append(glob)
    if ts_from is not None:
        where.append("m.ts_ms >= ?")
        params.append(ts_from)
    if ts_to is not None:
        where.append("m.ts_ms <= ?")
        params.append(ts_to)
    rows = idx.conn.execute(
        f"""
        SELECT m.model AS model, COUNT(*) AS messages,
               COUNT(DISTINCT m.session_rowid) AS sessions,
               MIN(m.ts_ms) AS first_ts, MAX(m.ts_ms) AS last_ts
        FROM messages m JOIN sessions s ON s.id = m.session_rowid
        WHERE {' AND '.join(where)}
        GROUP BY m.model ORDER BY messages DESC, model
        """,
        params,
    ).fetchall()
    return [
        {
            "model": r["model"],
            "messages": r["messages"],
            "sessions": r["sessions"],
            "first_ts": _iso(r["first_ts"]),
            "last_ts": _iso(r["last_ts"]),
        }
        for r in rows
    ]


def list_agents(idx: Index) -> list[dict]:
    rows = idx.conn.execute(
        """
        SELECT agent, COUNT(*) AS sessions, SUM(msg_count) AS messages,
               MAX(last_ts) AS last_ts
        FROM sessions GROUP BY agent ORDER BY agent
        """
    ).fetchall()
    return [
        {
            "agent": r["agent"],
            "sessions": r["sessions"],
            "messages": r["messages"] or 0,
            "last_activity": _iso(r["last_ts"]),
        }
        for r in rows
    ]


def list_tools(idx: Index, agent: str | None = None) -> list[dict]:
    ag = (agent or "").strip().lower() or None
    if idx.tools_indexed():
        where, params = ("agent = ?", [ag]) if ag else ("1=1", [])
        rows = idx.conn.execute(
            f"""
            SELECT tool_name AS name, COUNT(*) AS n
            FROM message_tools
            WHERE {where}
            GROUP BY tool_name ORDER BY n DESC LIMIT 500
            """,
            params,
        ).fetchall()
        return [{"tool": r["name"], "count": r["n"]} for r in rows]
    where, params = ("m.agent = ?", [ag]) if ag else ("1=1", [])
    rows = idx.conn.execute(
        f"""
        SELECT json_extract(je.value, '$.name') AS name, COUNT(*) AS n
        FROM messages m, json_each(m.tools) je
        WHERE {where} AND json_extract(je.value, '$.name') IS NOT NULL
        GROUP BY name ORDER BY n DESC LIMIT 500
        """,
        params,
    ).fetchall()
    return [{"tool": r["name"], "count": r["n"]} for r in rows]
