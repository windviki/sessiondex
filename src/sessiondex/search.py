"""Query layer: combined filters + FTS5 full-text matching over the index."""
from __future__ import annotations

import datetime as _dt
import html
import re
import time
import unicodedata
from typing import TYPE_CHECKING, Any

from . import AGENTS, model as model_mod, tokenize
from .config import _home
from .index import Index, usage_summary_dict

if TYPE_CHECKING:
    from .config import Config


def _normalize_storage(storage: str | None) -> str | None:
    """Normalize optional storage filter (``all`` | ``live`` | ``archived`` | ``archive``)."""
    if storage is None:
        return None
    val = str(storage).strip().lower()
    if not val or val == "all":
        return None
    if val == "live":
        return "live"
    if val in ("archive", "archived"):
        return "archive"
    raise ValueError(
        f"invalid storage filter: {storage!r}; expected one of: all, live, archived"
    )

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


# -- harness-injected "user" rows ----------------------------------------------
#
# ZCode/Claude Code store session bootstrap (environment, skill catalogs,
# AGENTS.md, hook output) as role="user" messages. They match almost any
# tool/skill-name query and bury the real prompts (73% of zcode user rows in
# the 2026-12 audit), so agent-facing search excludes them on request.

_INJECTED_KEY = 20
_injected_cache: dict[str, tuple[str, list]] = {}
# Standalone XML wrapper tags that harnesses store as role="user" rows.
# Only excluded when nothing real follows the closing tag (or the block was
# truncated past the 2048-char index excerpt), so mixed `<tag>...</tag>\nprompt`
# messages remain searchable.
_INJECTED_XML_WRAPPERS = (
    ("<system-reminder>", "</system-reminder>"),
    ("<task-notification>", "</task-notification>"),
    ("<local-command-caveat>", "</local-command-caveat>"),
    ("<SYSTEM_MESSAGE>", "</SYSTEM_MESSAGE>"),
    ("The following is a <SYSTEM_MESSAGE> not actually sent by the user.", "</SYSTEM_MESSAGE>"),
)


def _injected_predicate(alias: str = "m") -> tuple[str, list]:
    """SQL mirror of ``exporter.strip_system_reminders``'s injected-message
    test (prefix list, pure XML reminder wrappers, and hook/terminal notices)."""
    if alias in _injected_cache:
        return _injected_cache[alias]
    from .exporter import _INJECTED_USER_PREFIXES

    txt = f"ltrim({alias}.text, char(9,10,13,32))"
    long_pfx = [p[:_INJECTED_KEY] for p in _INJECTED_USER_PREFIXES if len(p) >= _INJECTED_KEY]
    short_pfx = [p for p in _INJECTED_USER_PREFIXES if len(p) < _INJECTED_KEY]
    first_line = (
        f"CASE WHEN instr({txt},char(10))>0"
        f" THEN substr({txt},1,instr({txt},char(10)))"
        f" ELSE {txt} END"
    )
    parts: list[str] = []
    params: list[Any] = []
    if long_pfx:
        parts.append(f"substr({txt},1,{_INJECTED_KEY}) IN ({','.join('?' * len(long_pfx))})")
        params.extend(long_pfx)
    for p in short_pfx:
        parts.append(f"substr({txt},1,{len(p)}) = ?")
        params.append(p)
    parts.append(f"{first_line} LIKE '% hook additional context:%'")
    parts.append(f"(substr({txt},1,10)='[Terminal ' AND {first_line} LIKE '[Terminal % notification:%')")
    for open_tag, close_tag in _INJECTED_XML_WRAPPERS:
        after_close = f"substr({txt}, instr({txt}, ?) + {len(close_tag)})"
        parts.append(
            f"(substr({txt},1,{len(open_tag)})=? AND ("
            f"instr({txt}, ?)=0"
            f" OR trim({after_close}, char(9,10,13,32))=''"
            f" OR substr(ltrim({after_close}, char(9,10,13,32)),1,{len(open_tag)})=?))"
        )
        params.extend([open_tag, close_tag, close_tag, close_tag, open_tag])
    inner = " OR ".join(parts)
    clause = f"NOT ({alias}.role='user' AND ({inner}))"
    _injected_cache[alias] = (clause, params)
    return clause, params


# -- result shaping ------------------------------------------------------------


def plain_snippet(snippet: str) -> str:
    """Snippet for agent consumption: HTML marks/entities become ``**bold**``."""
    if not snippet:
        return ""
    return html.unescape(snippet.replace("<mark>", "**").replace("</mark>", "**"))


def _compact_msg_row(full: dict) -> dict:
    """Search hit as an agent needs it to judge relevance and read on: where
    (ids), who/when, and the matched snippet — not the full text, every
    tool's output preview, locator and usage of the heavy web-UI row."""
    sess = full.get("session") or {}
    out: dict[str, Any] = {"id": full["id"], "agent": full["agent"]}
    if sess.get("session_id"):
        out["session_id"] = sess["session_id"]
    if sess.get("title"):
        out["title"] = sess["title"]
    out["role"] = full["role"]
    if full.get("ts"):
        out["ts"] = full["ts"]
    if full.get("subagent") or sess.get("subagent"):
        out["subagent"] = True
    if sess.get("storage") == "archive":
        out["storage"] = "archive"
        if sess.get("archive_online") is False:
            out["archive_online"] = False
    out["snippet"] = plain_snippet(full.get("snippet"))
    return out


_SESSION_COMPACT_KEYS = (
    "agent", "session_id", "title", "cwd", "first_ts", "last_ts", "msg_count",
    "matched_messages", "models", "best_message_id", "best_snippet",
)


def _compact_session_row(full: dict, *, include_usage: bool = False) -> dict:
    out = {k: full[k] for k in _SESSION_COMPACT_KEYS if full.get(k) not in (None, "")}
    if full.get("best_snippet"):
        out["best_snippet"] = plain_snippet(full["best_snippet"])
    if full.get("subagent"):
        out["subagent"] = True
    if full.get("parent_session_id"):
        out["parent_session_id"] = full["parent_session_id"]
    if full.get("storage") == "archive":
        out["storage"] = "archive"
        if full.get("archive_online") is False:
            out["archive_online"] = False
    if include_usage and full.get("usage"):
        out["usage"] = full["usage"]
    return out


def index_envelope(
    idx: Index, *, ts_from: int | None = None, total: int | None = None
) -> dict[str, Any]:
    """Index freshness for agent-facing results: how old the index is and,
    when it can explain a surprising result, what to do about it."""
    last_scan = int(idx.get_meta("last_scan", "0") or 0)
    age_s = max(0, (int(time.time() * 1000) - last_scan) // 1000) if last_scan else None
    env: dict[str, Any] = {"last_scan": _iso(last_scan) if last_scan else None, "age_s": age_s}
    hints: list[str] = []
    if not last_scan and total == 0:
        hints.append(
            "the index has never been scanned; call refresh_index (or run `sessiondex scan`) and retry"
        )
    if last_scan and ts_from is not None and ts_from > last_scan:
        hints.append(
            f"date_from is after the index's last scan ({env['last_scan']}), so nothing "
            "that new is indexed yet; call refresh_index (or `sessiondex scan`) and retry"
        )
    if total == 0 and age_s is not None and age_s > 900:
        hints.append(
            f"the index is {age_s // 60} min old; if the target session is recent or "
            "still running, call refresh_index (or `sessiondex scan`) and retry"
        )
    if hints:
        env["hint"] = "; ".join(hints)
    return env


def not_found_payload(
    idx: Index,
    agent: str | None,
    session_id: str,
    scanned: list[str] | None = None,
    *,
    cfg: Config | None = None,
) -> dict[str, Any]:
    """A ``session not found`` the caller can act on: the index age, what
    was rescanned, relocated archive ledger stubs, and ids that look like
    what they meant."""
    sid = (session_id or "").strip()
    ag = (agent or "").strip().lower()
    out: dict[str, Any] = {"error": f"session not found: {ag or 'auto'}/{sid}"}
    out["index"] = index_envelope(idx)
    if cfg is not None and sid:
        from . import reader

        relocated = reader.check_relocated_session(cfg, ag or None, sid)
        if relocated is not None:
            out["relocated"] = relocated
            out["hint"] = relocated["message"]
            return out
    unknown_agent = ag not in ("", "auto", "*") and ag not in AGENTS
    suggestions: list[str] = []
    if sid and ag not in ("", "auto", "*"):
        try:
            other = idx.resolve_session(None, sid)
        except ValueError as exc:
            other = None
            suggestions.append(f"{exc} (omit agent or pass a longer prefix)")
        if other is not None:
            suggestions.append(
                f"{other['agent']}/{other['session_id']} (exists under another agent: omit agent)"
            )
    frag = re.sub(r"^(sess_|session[-_])", "", sid).rstrip(".…")
    if len(frag) >= 6:
        esc = frag.replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_")
        for row in idx.conn.execute(
            "SELECT agent, session_id FROM sessions WHERE session_id LIKE ? ESCAPE '\\' "
            "ORDER BY last_ts DESC LIMIT 3",
            (f"%{esc}%",),
        ):
            if not any(row[1] in text for text in suggestions):
                suggestions.append(f"{row[0]}/{row[1]}")
    if suggestions:
        out["suggestions"] = suggestions[:4]
    if not sid:
        out["hint"] = "session_id is empty; pass a full id or unambiguous prefix."
    elif unknown_agent:
        alias_note = " (use 'antigravity' for agy)" if ag == "agy" else ""
        out["hint"] = (
            f"unknown agent {ag!r}{alias_note}; valid agents: {', '.join(AGENTS)} "
            "(or omit agent to resolve by id)."
        )
    elif scanned:
        out["rescanned"] = scanned
        out["hint"] = (
            "One incremental rescan of the index was run and still found nothing: the id is "
            "incomplete or wrong, or the session belongs to an agent that is not configured."
        )
    else:
        out["hint"] = (
            "No rescan was possible (the index was locked by another scan). Call refresh_index "
            "(or run `sessiondex scan`) and retry if this is a recent or still-running session."
        )
    return out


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
        exclude_injected: bool = False,
        storage: str | None = None,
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
        self.exclude_injected = bool(exclude_injected)
        self.storage = _normalize_storage(storage)

    def sql(self, msg_alias: str = "m", sess_alias: str = "s") -> tuple[str, list]:
        where: list[str] = []
        params: list = []
        if self.agents:
            where.append(f"{msg_alias}.agent IN ({','.join('?' * len(self.agents))})")
            params.extend(self.agents)
        if self.roles:
            where.append(f"{msg_alias}.role IN ({','.join('?' * len(self.roles))})")
            params.extend(self.roles)
        if self.exclude_injected:
            clause, inj_params = _injected_predicate(msg_alias)
            where.append(clause)
            params.extend(inj_params)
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
        if self.storage:
            where.append(f"{sess_alias}.storage = ?")
            params.append(self.storage)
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


def _msg_row(row: Any, query: str | None, *, cfg: Config | None = None) -> dict:
    import orjson

    d = dict(row)
    sess_storage = str(d.pop("session_storage", "live") or "live")
    sess_archived_at = int(d.pop("session_archived_at", 0) or 0)
    sess_source_host = str(d.pop("session_source_host", "") or "")
    sess_archive_mount = str(d.pop("session_archive_mount", "") or "")
    raw_online = d.pop("session_archive_online", 1)
    sess_archive_online = True if sess_storage != "archive" else bool(raw_online)
    session = {
        "session_id": d.pop("session_id", None),
        "title": d.pop("title", None),
        "cwd": d.pop("session_cwd", None),
        "subagent": bool(d.pop("session_sub", 0)),
        "storage": sess_storage,
        "archived_at": sess_archived_at,
        "source_host": sess_source_host,
        "archive_mount": sess_archive_mount,
        "archive_online": sess_archive_online,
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
        deep = _deep_snippet(d.get("agent"), locator, query, cfg=cfg)
        if deep:
            snippet = deep
    if not snippet:
        if tools:
            summary = "; ".join(
                f"{t.get('name', '')} {t.get('input_summary', '')}".strip()
                for t in tools[:5]
                if t.get("name")
            )
            if summary:
                snippet = "[tools] " + make_snippet(summary, None)
        elif reasoning:
            snippet = "[thinking] " + make_snippet(reasoning, None)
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


def _deep_snippet(
    agent: str | None, locator: dict, query: str, *, cfg: Config | None = None
) -> str:
    """Snippet from the original storage for hits outside stored excerpts."""
    if not agent or not locator:
        return ""
    from . import reader

    try:
        context = reader.context_text(agent, locator, cfg=cfg)
    except Exception:  # noqa: BLE001 - snippet is best-effort
        return ""
    snip = make_snippet(context, query)
    return f"[source] {snip}" if "<mark>" in snip else ""


# -- public search API ----------------------------------------------------------


_MAX_TERM_HITS = 10


def _term_hits(
    idx: Index,
    terms: list[tuple[str, list[str]]],
    norm_fields: list[str],
    join: str,
    where: str,
    params: list,
) -> dict[str, int]:
    """Per-term hit counts under the same filters. Returned on a zero-hit or
    any-term-relaxed query so the caller sees which term killed the strict AND."""
    out: dict[str, int] = {}
    for term in terms:
        label = tokenize.fts_term_label(term)
        if label in out:
            continue
        if len(out) >= _MAX_TERM_HITS:
            break
        # counted loosely (bigrams anywhere) so a near-match still shows up
        expr = tokenize.fts_scope(tokenize.fts_term_expr(term, adjacent=False), norm_fields)
        n = idx.conn.execute(
            f"SELECT COUNT(*) {join} WHERE messages_fts MATCH ? AND {where}",
            [expr, *params],
        ).fetchone()[0]
        out[label] = int(n)
    return out


def _resolve_session_filter(
    idx: Index, agents: list[str] | None, session_id: str | None
) -> str | None:
    """Allow unambiguous session-id prefixes/suffixes in search filters too."""
    sid = (session_id or "").strip()
    if not sid:
        return None
    norm_agents = [a.strip().lower() for a in (agents or []) if a.strip()]
    ag_hint = norm_agents[0] if len(norm_agents) == 1 else None
    row = idx.resolve_session(ag_hint, sid)
    if row is not None and (not norm_agents or row["agent"] in norm_agents):
        return str(row["session_id"])
    return sid


def _relaxed_candidates(
    q: str, terms: list[tuple[str, list[str]]], norm_fields: list[str], match: str
) -> list[tuple[str, str]]:
    """Build only genuinely distinct relaxed FTS expressions in order."""
    out: list[tuple[str, str]] = []
    tried = {match}
    has_cjk_phrase = any(kind == "cjk" and len(toks) > 1 for kind, toks in terms)
    if has_cjk_phrase:
        expr = tokenize.fts_query_loose(q, fields=norm_fields)
        if expr and expr not in tried:
            out.append(("loose", expr))
            tried.add(expr)
    if len(terms) > 1:
        expr = tokenize.fts_query_any(q, fields=norm_fields)
        if expr and expr not in tried:
            out.append(("any", expr))
            tried.add(expr)
    return out


def _count_injected_hits(
    idx: Index,
    match: str | None,
    f: Filters,
    join_sessions: str,
    *,
    distinct_sessions: bool = False,
) -> int:
    """Count hits that exist ONLY because harness-injected user rows were excluded."""
    unfiltered = Filters(
        f.agents, f.roles, f.ts_from, f.ts_to, f.tools, f.cwd, f.session_id,
        f.subagent, f.models, use_tools_index=f.use_tools_index,
        cwd_exact=f.cwd_exact, exclude_injected=False, storage=f.storage,
    )
    where_all, params_all = unfiltered.sql()
    join = (
        "FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid"
        if match
        else "FROM messages m"
    ) + join_sessions
    cond = ("messages_fts MATCH ? AND " + where_all) if match else where_all
    mparams = ([match] if match else []) + params_all
    agg = "COUNT(DISTINCT s.id)" if distinct_sessions else "COUNT(*)"
    return int(
        idx.conn.execute(f"SELECT {agg} {join} WHERE {cond}", mparams).fetchone()[0]
    )


_RELAXED_NOTES = {
    "loose": "no message contains every CJK term as an exact substring; showing messages "
             "whose bigrams all appear (not necessarily adjacent)",
    "any": "no message contains every term; showing the best matches for ANY term",
}


def _annotate_zero_hits(
    result: dict[str, Any], q: str | None, match: str | None, total: int, relaxed: str | None
) -> None:
    """Explain a non-strict result up front (before the rows): what was
    relaxed, or — for a true zero — nothing here (``term_hits`` is added by
    the caller)."""
    if relaxed:
        result["relaxed"] = relaxed
        result["strict_total"] = 0
        result["note"] = _RELAXED_NOTES[relaxed]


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
    compact: bool = False,
    fallback: bool = False,
    exclude_injected: bool = False,
    storage: str | None = None,
    cfg: Config | None = None,
) -> dict:
    """Message-level search.

    ``order``: ``bm25`` (relevance, default with a query) or ``ts`` (newest
    first). ``prefer`` ("user"/"assistant") does NOT filter — it moves the
    preferred roles to the top of the result list ("search everything, but
    rank these first"). ``fields`` optionally scopes full-text matching to a
    subset of ``text``, ``reasoning``, ``tools``, ``outputs``.

    ``compact`` returns slim rows (ids, role, ts, snippet) for agent
    consumption. ``fallback`` relaxes a zero-hit AND query (``loose`` then
    ``any``) and tags the result with ``relaxed``; a true zero or any-relaxed
    result gets ``term_hits``. ``exclude_injected`` drops harness-injected
    role=user rows. ``storage`` filters by ``all`` | ``live`` | ``archived``.
    """
    norm_fields = tokenize.normalize_fields(fields)
    resolved_sid = _resolve_session_filter(idx, agents, session_id)
    f = Filters(
        agents, roles, ts_from, ts_to, tools, cwd, resolved_sid, subagent,
        models, use_tools_index=idx.tools_indexed(),
        exclude_injected=exclude_injected, storage=storage,
    )
    where, params = f.sql()
    join_sessions = " JOIN sessions s ON s.id = m.session_rowid"
    join_mounts = " LEFT JOIN archive_mounts am ON am.mount_id = s.archive_mount"
    terms = tokenize.fts_terms(q) if q and q.strip() else []
    match = tokenize.fts_query(q, fields=norm_fields) if terms else None
    prefer_clause = ""
    if prefer:
        wanted = [p.lower() for p in prefer if p.lower() in ("user", "assistant")]
        if wanted:
            cases = " ".join(f"WHEN m.role='{r}' THEN 0" for r in wanted)
            prefer_clause = f"CASE {cases} ELSE 1 END ASC, "

    def _run(expr: str | None) -> tuple[int, list]:
        join = (
            "FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid"
            if expr
            else "FROM messages m"
        ) + join_sessions
        cond = ("messages_fts MATCH ? AND " + where) if expr else where
        mparams = ([expr] if expr else []) + params
        # column weights: text > tool calls > reasoning > tool outputs
        rank = "bm25(messages_fts, 1.0, 0.5, 0.8, 0.2)" if expr else "m.ts_ms"
        order_sql = prefer_clause + (f"{rank} ASC" if (expr and order != "ts") else "m.ts_ms DESC")
        total = idx.conn.execute(
            f"SELECT COUNT(*) {join} WHERE {cond}", mparams
        ).fetchone()[0]
        rows = idx.conn.execute(
            f"""
            SELECT m.*, s.session_id, s.title, s.cwd AS session_cwd,
                   s.subagent AS session_sub,
                   s.storage AS session_storage,
                   s.archived_at AS session_archived_at,
                   s.source_host AS session_source_host,
                   s.archive_mount AS session_archive_mount,
                   CASE WHEN s.storage = 'archive' THEN COALESCE(am.online, 0) ELSE 1 END AS session_archive_online
                   {f', {rank} AS score' if expr else ''}
            {join}{join_mounts} WHERE {cond}
            ORDER BY {order_sql}
            LIMIT ? OFFSET ?
            """,
            mparams + [int(limit), int(offset)],
        ).fetchall()
        return int(total), rows

    total, rows = _run(match)
    relaxed = None
    ran_loose = False
    if match and fallback and total == 0:
        for mode, expr in _relaxed_candidates(q or "", terms, norm_fields, match):
            if mode == "loose":
                ran_loose = True
            total, rows = _run(expr)
            if total:
                relaxed = mode
                break

    result: dict[str, Any] = {"total": total}
    _annotate_zero_hits(result, q, match, total, relaxed)
    if match and (total == 0 or relaxed == "any"):
        if total == 0 and len(terms) == 1 and (
            ran_loose or not (terms[0][0] == "cjk" and len(terms[0][1]) > 1)
        ):
            result["term_hits"] = {tokenize.fts_term_label(terms[0]): 0}
        else:
            fts_join = "FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid" + join_sessions
            result["term_hits"] = _term_hits(idx, terms, norm_fields, fts_join, where, params)
    if total == 0 and exclude_injected:
        inj_hits = _count_injected_hits(idx, match, f, join_sessions, distinct_sessions=False)
        if inj_hits:
            result["injected_hits"] = inj_hits
            result["note"] = (
                f"{inj_hits} match(es) exist in harness-injected user rows (excluded by default); "
                "pass include_injected=true (CLI: --include-injected) to include them"
            )
    items = [_msg_row(r, q, cfg=cfg) for r in rows]
    result["items"] = [_compact_msg_row(it) for it in items] if compact else items
    return result


def _snippet_for_message(
    idx: Index, msg_id: int, query: str | None, *, cfg: Config | None = None
) -> str:
    row = idx.conn.execute(
        """
        SELECT m.*, s.session_id, s.title, s.cwd AS session_cwd,
               s.subagent AS session_sub,
               s.storage AS session_storage,
               s.archived_at AS session_archived_at,
               s.source_host AS session_source_host,
               s.archive_mount AS session_archive_mount,
               CASE WHEN s.storage = 'archive' THEN COALESCE(am.online, 0) ELSE 1 END AS session_archive_online
        FROM messages m
        JOIN sessions s ON s.id = m.session_rowid
        LEFT JOIN archive_mounts am ON am.mount_id = s.archive_mount
        WHERE m.id = ?
        """,
        (msg_id,),
    ).fetchone()
    if row is None:
        return ""
    return _msg_row(row, query, cfg=cfg).get("snippet") or ""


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
    compact: bool = False,
    fallback: bool = False,
    exclude_injected: bool = False,
    storage: str | None = None,
    cfg: Config | None = None,
) -> dict:
    """Session-level search: sessions are returned when at least one message
    matches every filter (including full-text *q*).

    Filter-only queries aggregate directly in SQL (exact total across the full
    index). Full-text queries aggregate lightweight FTS hits (up to 5000
    messages) without hydrating snippets/disk reads for non-returned rows,
    honoring ``prefer`` and computing ``best_message_id`` + ``best_snippet``
    only for the returned page. ``compact``/``fallback``/``exclude_injected``/
    ``storage`` behave as in :func:`search_messages`.
    """
    norm_fields = tokenize.normalize_fields(fields)
    resolved_sid = _resolve_session_filter(idx, agents, session_id)
    f = Filters(
        agents, roles, ts_from, ts_to, tools, cwd, resolved_sid, subagent,
        models, use_tools_index=idx.tools_indexed(), cwd_exact=cwd_exact,
        exclude_injected=exclude_injected, storage=storage,
    )
    where, params = f.sql()
    join_sessions = " JOIN sessions s ON s.id = m.session_rowid"
    terms = tokenize.fts_terms(q) if q and q.strip() else []
    match = tokenize.fts_query(q, fields=norm_fields) if terms else None
    keep_usage_in_compact = (order or "").lower() in ("tokens", "misses", "cost")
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
                   s.storage, s.archived_at, s.source_host, s.archive_mount,
                   CASE WHEN s.storage = 'archive' THEN COALESCE(am.online, 0) ELSE 1 END AS archive_online,
                   s.input_tokens, s.fresh_input_tokens, s.cache_read_tokens,
                   s.cache_write_tokens, s.output_tokens, s.reasoning_tokens,
                   s.cost_usd, s.large_cache_misses, s.large_cache_miss_tokens,
                   COUNT(*) AS matched, MAX(m.ts_ms) AS latest_ts,
                   MAX(m.id) AS latest_msg_id,
                   {pref_expr} AS pref_rank
            FROM messages m
            JOIN sessions s ON s.id = m.session_rowid
            LEFT JOIN archive_mounts am ON am.mount_id = s.archive_mount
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
                "storage": str(r["storage"] or "live"),
                "archived_at": int(r["archived_at"] or 0),
                "source_host": str(r["source_host"] or ""),
                "archive_mount": str(r["archive_mount"] or ""),
                "archive_online": True if str(r["storage"] or "live") != "archive" else bool(r["archive_online"]),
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
        if compact:
            items = [_compact_session_row(it, include_usage=keep_usage_in_compact) for it in items]
        result_plain: dict[str, Any] = {"total": total, "items": items}
        if total == 0 and exclude_injected:
            inj_hits = _count_injected_hits(idx, None, f, join_sessions, distinct_sessions=True)
            if inj_hits:
                result_plain["injected_hits"] = inj_hits
                result_plain["note"] = (
                    f"{inj_hits} session(s) match only in harness-injected user rows (excluded by default); "
                    "pass include_injected=true (CLI: --include-injected) to include them"
                )
        return result_plain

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
    fts_join = (
        "FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid"
        " JOIN sessions s ON s.id = m.session_rowid"
    )

    def _hits(expr: str) -> list:
        return idx.conn.execute(
            f"""
            SELECT m.id, m.session_rowid, m.agent, m.role, m.ts_ms, {rank} AS score
            {fts_join}
            WHERE messages_fts MATCH ? AND {where}
            ORDER BY {order_sql}
            LIMIT 5000
            """,
            [expr] + params,
        ).fetchall()

    hit_rows = _hits(match)
    relaxed = None
    ran_loose = False
    if fallback and not hit_rows:
        for mode, expr in _relaxed_candidates(q or "", terms, norm_fields, match):
            if mode == "loose":
                ran_loose = True
            hit_rows = _hits(expr)
            if hit_rows:
                relaxed = mode
                break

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
    mount_online_map = {
        m["mount_id"]: bool(m["online"]) for m in idx.list_archive_mounts()
    }
    items = []
    for g in page:
        row = idx.get_session_row(g["srow"]) or {}
        st = str(row.get("storage") or "live")
        am_id = str(row.get("archive_mount") or "")
        am_online = True if st != "archive" else bool(mount_online_map.get(am_id, False))
        items.append(
            {
                "agent": row.get("agent") or g["agent"],
                "session_id": row.get("session_id") or "",
                "title": row.get("title") or "",
                "cwd": row.get("cwd") or "",
                "subagent": bool(row.get("subagent", False)),
                "parent_session_id": row.get("parent_session_id") or "",
                "storage": st,
                "archived_at": int(row.get("archived_at") or 0),
                "source_host": str(row.get("source_host") or ""),
                "archive_mount": am_id,
                "archive_online": am_online,
                "first_ts": _iso(row.get("first_ts") or 0),
                "last_ts": _iso(row.get("last_ts") or g["latest"]),
                "msg_count": row.get("msg_count", g["matched"]),
                "matched_messages": g["matched"],
                "models": [
                    m for m in str(row.get("models") or "").split(",") if m
                ],
                "best_message_id": g["best_msg_id"],
                "best_snippet": _snippet_for_message(idx, g["best_msg_id"], q, cfg=cfg),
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
    result: dict[str, Any] = {"total": total}
    _annotate_zero_hits(result, q, match, total, relaxed)
    if total == 0 or relaxed == "any":
        if total == 0 and len(terms) == 1 and (
            ran_loose or not (terms[0][0] == "cjk" and len(terms[0][1]) > 1)
        ):
            result["term_hits"] = {tokenize.fts_term_label(terms[0]): 0}
        else:
            result["term_hits"] = _term_hits(idx, terms, norm_fields, fts_join, where, params)
    if total == 0 and exclude_injected:
        inj_hits = _count_injected_hits(idx, match, f, join_sessions, distinct_sessions=True)
        if inj_hits:
            result["injected_hits"] = inj_hits
            result["note"] = (
                f"{inj_hits} session(s) match only in harness-injected user rows (excluded by default); "
                "pass include_injected=true (CLI: --include-injected) to include them"
            )
    result["items"] = (
        [_compact_session_row(it, include_usage=keep_usage_in_compact) for it in items]
        if compact
        else items
    )
    return result


def list_models(
    idx: Index,
    *,
    agents: list[str] | None = None,
    cwd: str | None = None,
    ts_from: int | None = None,
    ts_to: int | None = None,
    storage: str | None = None,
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
    norm_storage = _normalize_storage(storage)
    if norm_storage:
        where.append("s.storage = ?")
        params.append(norm_storage)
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


def list_agents(idx: Index, *, storage: str | None = None) -> list[dict]:
    norm_storage = _normalize_storage(storage)
    where = "WHERE storage = ?" if norm_storage else ""
    params = [norm_storage] if norm_storage else []
    rows = idx.conn.execute(
        f"""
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
        FROM sessions {where} GROUP BY agent ORDER BY agent
        """,
        params,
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


def list_tools(
    idx: Index, agent: str | None = None, *, storage: str | None = None
) -> list[dict]:
    ag = (agent or "").strip().lower() or None
    norm_storage = _normalize_storage(storage)
    if idx.tools_indexed():
        if norm_storage:
            where_parts = ["s.storage = ?"]
            params: list = [norm_storage]
            if ag:
                where_parts.append("mt.agent = ?")
                params.append(ag)
            rows = idx.conn.execute(
                f"""
                SELECT mt.tool_name AS name, COUNT(*) AS n
                FROM message_tools mt
                JOIN messages m ON m.id = mt.message_id
                JOIN sessions s ON s.id = m.session_rowid
                WHERE {' AND '.join(where_parts)}
                GROUP BY mt.tool_name ORDER BY n DESC LIMIT 500
                """,
                params,
            ).fetchall()
            return [{"tool": r["name"], "count": r["n"]} for r in rows]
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
    where_parts = []
    params = []
    if ag:
        where_parts.append("m.agent = ?")
        params.append(ag)
    join_s = ""
    if norm_storage:
        join_s = " JOIN sessions s ON s.id = m.session_rowid"
        where_parts.append("s.storage = ?")
        params.append(norm_storage)
    cond = " AND ".join(where_parts) if where_parts else "1=1"
    rows = idx.conn.execute(
        f"""
        SELECT json_extract(je.value, '$.name') AS name, COUNT(*) AS n
        FROM messages m{join_s}, json_each(m.tools) je
        WHERE {cond} AND json_extract(je.value, '$.name') IS NOT NULL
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
    storage: str | None = None,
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
    norm_storage = _normalize_storage(storage)
    if norm_storage:
        where.append("s.storage = ?")
        params.append(norm_storage)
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
    storage: str | None = None,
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
    norm_storage = _normalize_storage(storage)
    if norm_storage:
        where.append("s.storage = ?")
        params.append(norm_storage)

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
    if norm_storage:
        s_where.append("s.storage = ?")
        s_params.append(norm_storage)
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
    if norm_storage:
        kw_where.append("s.storage = ?")
        kw_params.append(norm_storage)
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
        "agents": list_agents(idx, storage=norm_storage),
        "models": list_models(idx, agents=norm_agents or None, cwd=cwd, storage=norm_storage)[:15],
        "tools": list_tools(idx, agent=single_agent, storage=norm_storage)[:20],
        "workspaces": list_workspaces(idx, agents=norm_agents or None, storage=norm_storage, limit=15),
        "top_cache_miss_sessions": top_cache_miss_sessions,
        "keywords": keywords,
    }
