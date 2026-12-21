"""Query layer: combined filters + FTS5 full-text matching over the index."""
from __future__ import annotations

import datetime as _dt
import html
import re
import unicodedata
from typing import Any

from . import model as model_mod, tokenize
from .config import _home
from .index import Index, usage_summary_dict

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
        cwd_exact: bool = False,
    ):
        self.agents = [a.strip().lower() for a in agents or [] if a.strip()]
        self.roles = [r.strip().lower() for r in roles or [] if r.strip()]
        self.ts_from = ts_from
        self.ts_to = ts_to
        self.tools = [t.strip() for t in tools or [] if t.strip()]
        self.cwd_exact = bool(cwd_exact)
        self.cwd = (cwd or "").strip() if self.cwd_exact and cwd is not None else ((cwd or "").strip() or None)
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
        if self.cwd is not None:
            if self.cwd_exact:
                norm_cwd = (
                    unicodedata.normalize("NFC", self.cwd)
                    if self.cwd and not self.cwd.isascii()
                    else self.cwd
                )
                where.append(f"{sess_alias}.cwd = ?")
                params.append(norm_cwd)
            else:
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
    in_tok = int(d.get("input_tokens") or 0)
    fresh_tok = int(d.get("fresh_input_tokens") or 0)
    c_read = int(d.get("cache_read_tokens") or 0)
    c_write = int(d.get("cache_write_tokens") or 0)
    out_tok = int(d.get("output_tokens") or 0)
    reas_tok = int(d.get("reasoning_tokens") or 0)
    cost_val = d.get("cost_usd")
    has_u = bool(in_tok or out_tok or c_read or c_write or reas_tok or (cost_val is not None and float(cost_val) > 0))
    out: dict[str, Any] = {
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
    if d.get("subagent_id"):
        out["subagent_id"] = d["subagent_id"]
    if has_u:
        is_miss = model_mod.is_large_cache_miss(in_tok, fresh_tok, c_read)
        out["usage"] = usage_summary_dict(
            input_tokens=in_tok,
            fresh_input_tokens=fresh_tok,
            cache_read_tokens=c_read,
            cache_write_tokens=c_write,
            output_tokens=out_tok,
            reasoning_tokens=reas_tok,
            cost_usd=cost_val,
            large_cache_misses=1 if is_miss else 0,
            large_cache_miss_tokens=fresh_tok if is_miss else 0,
        )
    return out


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
    cwd_exact: bool = False,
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
        models, use_tools_index=idx.tools_indexed(), cwd_exact=cwd_exact,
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
        eff_order = (order or "ts").lower()
        if eff_order == "tokens":
            sess_order_sql = "(s.input_tokens + s.output_tokens) DESC, latest_ts DESC"
        elif eff_order == "misses":
            sess_order_sql = "s.large_cache_misses DESC, s.large_cache_miss_tokens DESC, latest_ts DESC"
        elif eff_order == "cost":
            sess_order_sql = "COALESCE(s.cost_usd, -1) DESC, (s.input_tokens + s.output_tokens) DESC, latest_ts DESC"
        else:
            sess_order_sql = "latest_ts DESC"
        rows = idx.conn.execute(
            f"""
            SELECT s.id AS srow, s.agent, s.session_id, s.title, s.cwd,
                   s.subagent, s.parent_session_id, s.first_ts, s.last_ts,
                   s.msg_count, s.models,
                   s.input_tokens, s.fresh_input_tokens, s.cache_read_tokens,
                   s.cache_write_tokens, s.output_tokens, s.reasoning_tokens,
                   s.cost_usd, s.large_cache_misses, s.large_cache_miss_tokens,
                   COUNT(*) AS matched, MAX(m.ts_ms) AS latest_ts,
                   MAX(m.id) AS latest_msg_id,
                   {pref_expr} AS pref_rank
            FROM messages m JOIN sessions s ON s.id = m.session_rowid
            WHERE {where}
            GROUP BY s.id
            ORDER BY pref_rank ASC, {sess_order_sql}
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
                "parent_session_id": r["parent_session_id"] or "",
                "first_ts": _iso(r["first_ts"] or 0),
                "last_ts": _iso(r["last_ts"] or r["latest_ts"]),
                "msg_count": r["msg_count"] or r["matched"],
                "matched_messages": int(r["matched"]),
                "models": [m for m in str(r["models"] or "").split(",") if m],
                "best_message_id": int(r["latest_msg_id"]) if r["latest_msg_id"] else None,
                "usage": usage_summary_dict(
                    input_tokens=r["input_tokens"],
                    fresh_input_tokens=r["fresh_input_tokens"],
                    cache_read_tokens=r["cache_read_tokens"],
                    cache_write_tokens=r["cache_write_tokens"],
                    output_tokens=r["output_tokens"],
                    reasoning_tokens=r["reasoning_tokens"],
                    cost_usd=r["cost_usd"],
                    large_cache_misses=r["large_cache_misses"],
                    large_cache_miss_tokens=r["large_cache_miss_tokens"],
                ),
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
    elif effective_order in ("tokens", "misses", "cost"):
        row_cache = {
            g["srow"]: (idx.get_session_row(g["srow"]) or {})
            for g in groups.values()
        }
        if effective_order == "tokens":
            ranked = sorted(
                groups.values(),
                key=lambda g: (
                    0 if g["preferred"] else 1,
                    -(int(row_cache[g["srow"]].get("input_tokens") or 0)
                      + int(row_cache[g["srow"]].get("output_tokens") or 0)),
                    -g["latest"],
                ),
            )
        elif effective_order == "misses":
            ranked = sorted(
                groups.values(),
                key=lambda g: (
                    0 if g["preferred"] else 1,
                    -int(row_cache[g["srow"]].get("large_cache_misses") or 0),
                    -int(row_cache[g["srow"]].get("large_cache_miss_tokens") or 0),
                    -g["latest"],
                ),
            )
        else:
            ranked = sorted(
                groups.values(),
                key=lambda g: (
                    0 if g["preferred"] else 1,
                    -float(row_cache[g["srow"]].get("cost_usd") or -1.0),
                    -g["latest"],
                ),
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
                "parent_session_id": row.get("parent_session_id") or "",
                "first_ts": _iso(row.get("first_ts") or 0),
                "last_ts": _iso(row.get("last_ts") or g["latest"]),
                "msg_count": row.get("msg_count", g["matched"]),
                "matched_messages": g["matched"],
                "models": [
                    m for m in str(row.get("models") or "").split(",") if m
                ],
                "best_message_id": g["best_msg_id"],
                "best_snippet": _snippet_for_message(idx, g["best_msg_id"], q),
                "usage": usage_summary_dict(
                    input_tokens=row.get("input_tokens") or 0,
                    fresh_input_tokens=row.get("fresh_input_tokens") or 0,
                    cache_read_tokens=row.get("cache_read_tokens") or 0,
                    cache_write_tokens=row.get("cache_write_tokens") or 0,
                    output_tokens=row.get("output_tokens") or 0,
                    reasoning_tokens=row.get("reasoning_tokens") or 0,
                    cost_usd=row.get("cost_usd"),
                    large_cache_misses=row.get("large_cache_misses") or 0,
                    large_cache_miss_tokens=row.get("large_cache_miss_tokens") or 0,
                ),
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
    """Distinct models in the index, with message/session/token/cost counts."""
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
    thr = model_mod.LARGE_CACHE_MISS_TOKENS
    miss_cond = (
        "m.input_tokens > 0 AND m.fresh_input_tokens >= ? AND CAST(m.cache_read_tokens AS REAL) / m.input_tokens < 0.5"
        if thr > 0
        else "0"
    )
    qparams = ([thr, thr] if thr > 0 else []) + params
    rows = idx.conn.execute(
        f"""
        SELECT m.model AS model, COUNT(*) AS messages,
               COUNT(DISTINCT m.session_rowid) AS sessions,
               MIN(m.ts_ms) AS first_ts, MAX(m.ts_ms) AS last_ts,
               COALESCE(SUM(m.input_tokens), 0) AS input_tokens,
               COALESCE(SUM(m.fresh_input_tokens), 0) AS fresh_input_tokens,
               COALESCE(SUM(m.cache_read_tokens), 0) AS cache_read_tokens,
               COALESCE(SUM(m.cache_write_tokens), 0) AS cache_write_tokens,
               COALESCE(SUM(m.output_tokens), 0) AS output_tokens,
               COALESCE(SUM(m.reasoning_tokens), 0) AS reasoning_tokens,
               SUM(m.cost_usd) AS cost_usd,
               COALESCE(SUM(CASE WHEN {miss_cond} THEN 1 ELSE 0 END), 0) AS large_cache_misses,
               COALESCE(SUM(CASE WHEN {miss_cond} THEN m.fresh_input_tokens ELSE 0 END), 0) AS large_cache_miss_tokens
        FROM messages m JOIN sessions s ON s.id = m.session_rowid
        WHERE {' AND '.join(where)}
        GROUP BY m.model ORDER BY messages DESC, model
        """,
        qparams,
    ).fetchall()
    return [
        {
            "model": r["model"],
            "messages": r["messages"],
            "sessions": r["sessions"],
            "first_ts": _iso(r["first_ts"]),
            "last_ts": _iso(r["last_ts"]),
            "usage": usage_summary_dict(
                input_tokens=r["input_tokens"],
                fresh_input_tokens=r["fresh_input_tokens"],
                cache_read_tokens=r["cache_read_tokens"],
                cache_write_tokens=r["cache_write_tokens"],
                output_tokens=r["output_tokens"],
                reasoning_tokens=r["reasoning_tokens"],
                cost_usd=r["cost_usd"],
                large_cache_misses=r["large_cache_misses"],
                large_cache_miss_tokens=r["large_cache_miss_tokens"],
            ),
        }
        for r in rows
    ]


def list_agents(idx: Index) -> list[dict]:
    rows = idx.conn.execute(
        """
        SELECT agent, COUNT(*) AS sessions, SUM(msg_count) AS messages,
               MAX(last_ts) AS last_ts,
               COALESCE(SUM(input_tokens), 0) AS input_tokens,
               COALESCE(SUM(fresh_input_tokens), 0) AS fresh_input_tokens,
               COALESCE(SUM(cache_read_tokens), 0) AS cache_read_tokens,
               COALESCE(SUM(cache_write_tokens), 0) AS cache_write_tokens,
               COALESCE(SUM(output_tokens), 0) AS output_tokens,
               COALESCE(SUM(reasoning_tokens), 0) AS reasoning_tokens,
               SUM(cost_usd) AS cost_usd,
               COALESCE(SUM(large_cache_misses), 0) AS large_cache_misses,
               COALESCE(SUM(large_cache_miss_tokens), 0) AS large_cache_miss_tokens
        FROM sessions GROUP BY agent ORDER BY agent
        """
    ).fetchall()
    return [
        {
            "agent": r["agent"],
            "sessions": r["sessions"],
            "messages": r["messages"] or 0,
            "last_activity": _iso(r["last_ts"]),
            "usage": usage_summary_dict(
                input_tokens=r["input_tokens"],
                fresh_input_tokens=r["fresh_input_tokens"],
                cache_read_tokens=r["cache_read_tokens"],
                cache_write_tokens=r["cache_write_tokens"],
                output_tokens=r["output_tokens"],
                reasoning_tokens=r["reasoning_tokens"],
                cost_usd=r["cost_usd"],
                large_cache_misses=r["large_cache_misses"],
                large_cache_miss_tokens=r["large_cache_miss_tokens"],
            ),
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


def list_workspaces(
    idx: Index,
    *,
    agents: list[str] | None = None,
    subagent: bool | None = None,
    ts_from: int | None = None,
    ts_to: int | None = None,
    limit: int = 200,
) -> list[dict]:
    """Aggregate sessions by working directory (real NFC-normalized cwd)."""
    where: list[str] = []
    params: list = []
    norm_agents = [a.strip().lower() for a in (agents or []) if a.strip()]
    if norm_agents:
        where.append(f"s.agent IN ({','.join('?' * len(norm_agents))})")
        params.extend(norm_agents)
    if subagent is not None:
        where.append("s.subagent = ?")
        params.append(int(subagent))
    if ts_from is not None:
        where.append("s.last_ts >= ?")
        params.append(ts_from)
    if ts_to is not None:
        where.append("s.first_ts <= ?")
        params.append(ts_to)
    cond = " AND ".join(where) if where else "1=1"
    rows = idx.conn.execute(
        f"""
        SELECT s.cwd AS cwd,
               COUNT(*) AS sessions,
               COALESCE(SUM(s.msg_count), 0) AS messages,
               GROUP_CONCAT(DISTINCT s.agent) AS agents,
               MAX(s.last_ts) AS last_ts,
               COALESCE(SUM(s.input_tokens), 0) AS input_tokens,
               COALESCE(SUM(s.fresh_input_tokens), 0) AS fresh_input_tokens,
               COALESCE(SUM(s.cache_read_tokens), 0) AS cache_read_tokens,
               COALESCE(SUM(s.cache_write_tokens), 0) AS cache_write_tokens,
               COALESCE(SUM(s.output_tokens), 0) AS output_tokens,
               COALESCE(SUM(s.reasoning_tokens), 0) AS reasoning_tokens,
               SUM(s.cost_usd) AS cost_usd,
               COALESCE(SUM(s.large_cache_misses), 0) AS large_cache_misses,
               COALESCE(SUM(s.large_cache_miss_tokens), 0) AS large_cache_miss_tokens
        FROM sessions s
        WHERE {cond}
        GROUP BY s.cwd
        ORDER BY last_ts DESC, sessions DESC
        LIMIT ?
        """,
        params + [max(1, min(int(limit), 1000))],
    ).fetchall()
    return [
        {
            "cwd": r["cwd"] or "",
            "sessions": int(r["sessions"]),
            "messages": int(r["messages"] or 0),
            "agents": sorted(a for a in str(r["agents"] or "").split(",") if a),
            "last_activity": _iso(r["last_ts"]),
            "last_ts_ms": int(r["last_ts"] or 0),
            "usage": usage_summary_dict(
                input_tokens=r["input_tokens"],
                fresh_input_tokens=r["fresh_input_tokens"],
                cache_read_tokens=r["cache_read_tokens"],
                cache_write_tokens=r["cache_write_tokens"],
                output_tokens=r["output_tokens"],
                reasoning_tokens=r["reasoning_tokens"],
                cost_usd=r["cost_usd"],
                large_cache_misses=r["large_cache_misses"],
                large_cache_miss_tokens=r["large_cache_miss_tokens"],
            ),
        }
        for r in rows
    ]


_EN_STOP = {
    "the", "and", "for", "that", "this", "with", "from", "have", "has", "had",
    "not", "but", "are", "was", "were", "been", "being", "will", "would", "could",
    "should", "can", "may", "might", "you", "your", "our", "their", "they", "them",
    "his", "her", "its", "what", "when", "where", "which", "who", "why", "how",
    "all", "each", "some", "any", "only", "also", "just", "more", "most", "very",
    "into", "about", "after", "before", "over", "under", "between", "through",
    "out", "off", "then", "than", "here", "there", "now", "still", "already",
    "please", "need", "want", "use", "using", "used", "make", "made", "see",
    "look", "check", "help", "like", "know", "think", "file", "files", "code",
    "true", "false", "null", "none", "http", "https", "www", "com", "org",
    "user", "assistant", "system", "message", "session", "error", "warning",
}
_CN_STOP_WORDS = {
    "一个", "这个", "那个", "可以", "还是", "已经", "因为", "所以", "但是", "如果",
    "什么", "怎么", "为什么", "然后", "能够", "应该", "需要", "进行", "出来", "起来",
    "过来", "过去", "就是", "的话", "没有", "自己", "我们", "你们", "他们", "一下",
    "一些", "现在", "目前", "这里", "那里", "问题", "帮我", "请问", "看看", "帮忙",
    "实现", "使用", "支持", "添加", "修改", "更新", "处理", "检查", "确认", "是否",
}
_CN_SPLIT_RE = re.compile(
    r"[的了在是我有和就不人都一上也很到说要去你会着没看把被让给用对从向跟与及或更最比等吗呢吧啊哦嗯这那它他她个们为以请帮再又只很挺太]"
)
_CN_RUN_RE = re.compile(r"[\u4e00-\u9fff]+")
_EN_WORD_RE = re.compile(r"\b[A-Za-z][A-Za-z0-9_.-]{2,30}\b")
_LOG_LINE_RE = re.compile(
    r"^\d{4}[-/]\d{2}[-/]\d{2}|^\d{2}:\d{2}:\d{2}|\|\s*(?:INFO|DEBUG|WARN|ERROR|TRACE)\s*\|"
)


def _extract_keywords(texts: list[str], top_n: int = 60) -> list[dict]:
    """Fast, zero-dependency CJK + English keyword frequency extraction."""
    import collections

    counts: collections.Counter[str] = collections.Counter()
    display_form: dict[str, collections.Counter[str]] = {}

    for raw in texts:
        if not raw:
            continue
        for line in raw.splitlines():
            s = line.strip()
            if not s or _LOG_LINE_RE.match(s):
                continue
            # English / technical identifiers
            for m in _EN_WORD_RE.finditer(s):
                tok = m.group(0).strip("._-")
                low = tok.lower()
                if len(low) < 3 or low in _EN_STOP or low.isdigit():
                    continue
                if low.startswith(("http", "0x")) or low.count(".") > 2:
                    continue
                counts[low] += 1
                df = display_form.get(low)
                if df is None:
                    df = display_form[low] = collections.Counter()
                df[tok] += 1
            # Chinese phrases split on common grammatical particles
            for run in _CN_RUN_RE.findall(s):
                for seg in _CN_SPLIT_RE.split(run):
                    n = len(seg)
                    if n < 2:
                        continue
                    if n <= 6:
                        if seg not in _CN_STOP_WORDS:
                            counts[seg] += 1
                    else:
                        for i in range(0, n - 1):
                            bg = seg[i : i + 2]
                            if bg not in _CN_STOP_WORDS:
                                counts[bg] += 1

    out: list[dict] = []
    for key, freq in counts.most_common(top_n * 2):
        if freq < 2 and len(counts) > top_n:
            continue
        label = (
            display_form[key].most_common(1)[0][0]
            if key in display_form
            else key
        )
        out.append({"word": label, "count": int(freq)})
        if len(out) >= top_n:
            break
    return out


def get_insights(
    idx: Index,
    *,
    agents: list[str] | None = None,
    cwd: str | None = None,
    days: int = 90,
) -> dict:
    """Lightweight analytics snapshot over the index for the Web UI Insights view."""
    import collections

    eff_days = max(7, min(int(days), 365))
    now_dt = _dt.datetime.now().astimezone()
    start_day = (now_dt - _dt.timedelta(days=eff_days - 1)).replace(
        hour=0, minute=0, second=0, microsecond=0
    )
    start_ms = int(start_day.timestamp() * 1000)

    where: list[str] = ["m.ts_ms >= ?"]
    params: list = [start_ms]
    norm_agents = [a.strip().lower() for a in (agents or []) if a.strip()]
    if norm_agents:
        where.append(f"m.agent IN ({','.join('?' * len(norm_agents))})")
        params.extend(norm_agents)
    if cwd and cwd.strip():
        clause, glob = _cwd_sql(cwd.strip(), "s.cwd")
        where.append(clause)
        params.append(glob)

    rows = idx.conn.execute(
        f"""
        SELECT m.ts_ms, m.session_rowid, m.input_tokens, m.fresh_input_tokens,
               m.cache_read_tokens, m.output_tokens, m.cost_usd
        FROM messages m JOIN sessions s ON s.id = m.session_rowid
        WHERE {' AND '.join(where)}
        """,
        params,
    ).fetchall()

    msg_by_day: collections.Counter[str] = collections.Counter()
    sess_by_day: dict[str, set[int]] = collections.defaultdict(set)
    tok_by_day: collections.Counter[str] = collections.Counter()
    fresh_by_day: collections.Counter[str] = collections.Counter()
    cache_by_day: collections.Counter[str] = collections.Counter()
    miss_by_day: collections.Counter[str] = collections.Counter()
    thr = model_mod.LARGE_CACHE_MISS_TOKENS
    for r in rows:
        ts_ms = int(r["ts_ms"] or 0)
        if ts_ms <= 0:
            continue
        day_str = (
            _dt.datetime.fromtimestamp(ts_ms / 1000, tz=_dt.timezone.utc)
            .astimezone()
            .strftime("%Y-%m-%d")
        )
        msg_by_day[day_str] += 1
        sess_by_day[day_str].add(int(r["session_rowid"]))
        inp = int(r["input_tokens"] or 0)
        fresh = int(r["fresh_input_tokens"] or 0)
        c_read = int(r["cache_read_tokens"] or 0)
        out_t = int(r["output_tokens"] or 0)
        tok_by_day[day_str] += inp + out_t
        fresh_by_day[day_str] += fresh
        cache_by_day[day_str] += c_read
        if model_mod.is_large_cache_miss(inp, fresh, c_read, threshold=thr):
            miss_by_day[day_str] += 1

    activity = []
    for offset in range(eff_days):
        d = (start_day + _dt.timedelta(days=offset)).strftime("%Y-%m-%d")
        activity.append({
            "date": d,
            "messages": int(msg_by_day.get(d, 0)),
            "sessions": len(sess_by_day.get(d, ())),
            "tokens": int(tok_by_day.get(d, 0)),
            "fresh_input_tokens": int(fresh_by_day.get(d, 0)),
            "cache_read_tokens": int(cache_by_day.get(d, 0)),
            "large_cache_misses": int(miss_by_day.get(d, 0)),
        })

    # Filtered session-level usage totals + top cache-miss / heaviest sessions
    s_where: list[str] = []
    s_params: list = []
    if norm_agents:
        s_where.append(f"s.agent IN ({','.join('?' * len(norm_agents))})")
        s_params.extend(norm_agents)
    if cwd and cwd.strip():
        clause, glob = _cwd_sql(cwd.strip(), "s.cwd")
        s_where.append(clause)
        s_params.append(glob)
    s_cond = " AND ".join(s_where) if s_where else "1=1"
    u_tot = idx.conn.execute(
        f"""
        SELECT COALESCE(SUM(input_tokens), 0) AS input_tokens,
               COALESCE(SUM(fresh_input_tokens), 0) AS fresh_input_tokens,
               COALESCE(SUM(cache_read_tokens), 0) AS cache_read_tokens,
               COALESCE(SUM(cache_write_tokens), 0) AS cache_write_tokens,
               COALESCE(SUM(output_tokens), 0) AS output_tokens,
               COALESCE(SUM(reasoning_tokens), 0) AS reasoning_tokens,
               SUM(cost_usd) AS cost_usd,
               COALESCE(SUM(large_cache_misses), 0) AS large_cache_misses,
               COALESCE(SUM(large_cache_miss_tokens), 0) AS large_cache_miss_tokens
        FROM sessions s WHERE {s_cond}
        """,
        s_params,
    ).fetchone()

    miss_sess_rows = idx.conn.execute(
        f"""
        SELECT agent, session_id, title, cwd, last_ts,
               input_tokens, fresh_input_tokens, cache_read_tokens,
               cache_write_tokens, output_tokens, reasoning_tokens,
               cost_usd, large_cache_misses, large_cache_miss_tokens
        FROM sessions s
        WHERE {s_cond} AND large_cache_misses > 0
        ORDER BY large_cache_miss_tokens DESC, large_cache_misses DESC
        LIMIT 8
        """,
        s_params,
    ).fetchall()
    top_cache_miss_sessions = [
        {
            "agent": r["agent"],
            "session_id": r["session_id"],
            "title": r["title"] or r["session_id"],
            "cwd": r["cwd"] or "",
            "last_ts": _iso(r["last_ts"]),
            "usage": usage_summary_dict(
                input_tokens=r["input_tokens"],
                fresh_input_tokens=r["fresh_input_tokens"],
                cache_read_tokens=r["cache_read_tokens"],
                cache_write_tokens=r["cache_write_tokens"],
                output_tokens=r["output_tokens"],
                reasoning_tokens=r["reasoning_tokens"],
                cost_usd=r["cost_usd"],
                large_cache_misses=r["large_cache_misses"],
                large_cache_miss_tokens=r["large_cache_miss_tokens"],
            ),
        }
        for r in miss_sess_rows
    ]

    # Sample recent user snippets for fast keyword cloud
    kw_where = ["m.role = 'user'", "m.snippet <> ''"]
    kw_params: list = []
    if norm_agents:
        kw_where.append(f"m.agent IN ({','.join('?' * len(norm_agents))})")
        kw_params.extend(norm_agents)
    if cwd and cwd.strip():
        clause, glob = _cwd_sql(cwd.strip(), "s.cwd")
        kw_where.append(clause)
        kw_params.append(glob)
    kw_rows = idx.conn.execute(
        f"""
        SELECT m.snippet
        FROM messages m JOIN sessions s ON s.id = m.session_rowid
        WHERE {' AND '.join(kw_where)}
        ORDER BY m.ts_ms DESC
        LIMIT 3000
        """,
        kw_params,
    ).fetchall()
    keywords = _extract_keywords([str(r["snippet"]) for r in kw_rows], top_n=60)

    single_agent = norm_agents[0] if len(norm_agents) == 1 else None
    return {
        "days": eff_days,
        "cache_miss_threshold": thr,
        "usage": usage_summary_dict(
            input_tokens=u_tot["input_tokens"],
            fresh_input_tokens=u_tot["fresh_input_tokens"],
            cache_read_tokens=u_tot["cache_read_tokens"],
            cache_write_tokens=u_tot["cache_write_tokens"],
            output_tokens=u_tot["output_tokens"],
            reasoning_tokens=u_tot["reasoning_tokens"],
            cost_usd=u_tot["cost_usd"],
            large_cache_misses=u_tot["large_cache_misses"],
            large_cache_miss_tokens=u_tot["large_cache_miss_tokens"],
        ),
        "activity": activity,
        "agents": list_agents(idx),
        "models": list_models(idx, agents=norm_agents or None, cwd=cwd)[:15],
        "tools": list_tools(idx, agent=single_agent)[:20],
        "workspaces": list_workspaces(idx, agents=norm_agents or None, limit=15),
        "top_cache_miss_sessions": top_cache_miss_sessions,
        "keywords": keywords,
    }
