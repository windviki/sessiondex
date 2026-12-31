"""MCP server exposing sessiondex as agent tools.

Transport: stdio (``sessiondex mcp``) for on-demand spawning, and
streamable-HTTP mounted at ``/mcp`` when running ``sessiondex serve``.

The tool surface follows the 2026-12 agent-usage audit
(``docs/audits/2026-12-27-agent-usage-audit.md``): compact search rows
emitted one per line, no structured-output duplicate of every payload,
zero-hit diagnostics (per-term counts, automatic relaxation, index age), a
single ``read_session`` tool, and a ``refresh_index`` that cannot exceed a
client's tool timeout.
"""
from __future__ import annotations

import inspect
import json
import sqlite3
import time
from contextlib import contextmanager
from typing import Any, Iterator, Literal, Optional

import httpx

from . import __version__, daemon, exporter, search as search_mod, service
from .archive import ArchiveOfflineError
from .config import Config, load_config
from .index import Index
from .scanner import resolve_or_refresh, scan

Role = Literal["user", "assistant"]
StorageFilter = Literal["all", "live", "archived", "archive"]
SearchOrder = Literal["bm25", "ts"]
SessionOrder = Literal["bm25", "ts", "tokens", "misses", "cost"]
Order = SessionOrder
# Container formats plus the parts presets accepted as shorthand.
Format = Literal[
    "auto", "markdown", "md", "text", "txt", "json", "jsonl", "html", "outline",
    "dialogue", "compact", "standard", "full", "tools_only",
]

# Older tool names stay callable (but are not advertised in tools/list) so
# agents working from older skill text keep working; both route to
# read_session.
_HIDDEN_ALIASES = {"export_session": "read_session", "get_session_messages": "read_session"}

_INSTRUCTIONS = (
    "Search, read, and export local AI coding-agent session histories "
    "(claude/zcode/kimi/dsh/qoder/opencode/antigravity/copilot).\n"
    "Typical flow: search_sessions (or list_sessions to locate a conversation) -> "
    "read_session. When the user gives a session id, pass it straight to read_session "
    "(omit agent; an id that is not indexed yet triggers one automatic rescan). "
    "For a long session start with read_session(format='outline'), then read just the "
    "turns you need with start=/end=, around_message_id=, or tail=.\n"
    "Zero-hit searches report per-term term_hits and the index age; call refresh_index "
    "when the hint says the index is stale (it returns within seconds). ensure_service "
    "is only for the Web UI / HTTP API / background auto-scanning - the search and read "
    "tools work without it."
)


def _server_cls() -> Any:
    """Return the MCP server class across SDK majors (2.x renamed FastMCP)."""
    try:
        from mcp.server.mcpserver import MCPServer  # mcp 2.x

        return MCPServer
    except ModuleNotFoundError:
        from mcp.server.fastmcp import FastMCP  # mcp 1.x

        return FastMCP


def _csv(value: Optional[str]) -> list[str] | None:
    if not value:
        return None
    out = [x.strip() for x in value.split(",") if x.strip()]
    return out or None


def _tool(mcp: Any) -> Any:
    """``mcp.tool()`` with structured output turned off.

    These tools return agent-facing text; the SDK would otherwise also
    publish ``structuredContent={"result": <the same string>}``, and clients
    that render both (Kimi, older ZCode) pay for every payload twice.
    """
    dec = mcp.tool
    if "structured_output" in inspect.signature(dec).parameters:
        return lambda fn: dec(structured_output=False)(fn)
    return dec


def _dumps(obj: Any) -> str:
    """Agent-facing JSON.

    Small payloads stay on one line. A payload carrying a list of rows is
    emitted with one row per line, so clients that truncate long lines
    (Kimi cuts a line at ~2 KB and spills the rest to a file) keep whole
    rows instead of the head of one giant line. The result is still a single
    valid JSON document.
    """
    inline = json.dumps(obj, ensure_ascii=False, default=str)
    if len(inline) <= 1800:
        return inline
    if isinstance(obj, dict):
        list_keys = [k for k, v in obj.items() if isinstance(v, list) and v]
        if list_keys:
            key = (
                "items"
                if "items" in list_keys
                else max(list_keys, key=lambda k: len(json.dumps(obj[k], ensure_ascii=False, default=str)))
            )
            val = obj[key]
            head = {k: v for k, v in obj.items() if k != key}
            prefix = json.dumps(head, ensure_ascii=False, default=str)[:-1]
            sep = "" if prefix.endswith("{") else ", "
            rows = ",\n".join(json.dumps(v, ensure_ascii=False, default=str) for v in val)
            return prefix + sep + json.dumps(key) + ": [\n" + rows + "\n]}"
    if isinstance(obj, list) and obj:
        return "[\n" + ",\n".join(json.dumps(v, ensure_ascii=False, default=str) for v in obj) + "\n]"
    return json.dumps(obj, ensure_ascii=False, indent=1, default=str)


def _register_hidden_aliases(mcp: Any, aliases: dict[str, str]) -> None:
    """Make *aliases* callable without advertising them in tools/list.

    Relies on the tool manager's public ``add_tool``/``list_tools``; if the
    SDK internals differ the aliases simply do not exist (callers get the
    usual unknown-tool error), which is no worse than not having them.
    """
    tm = getattr(mcp, "_tool_manager", None)
    if tm is None or not hasattr(tm, "add_tool") or not hasattr(tm, "list_tools"):
        return
    add_params = inspect.signature(tm.add_tool).parameters
    for alias, canonical in aliases.items():
        tool = tm.get_tool(canonical) if hasattr(tm, "get_tool") else None
        if tool is None:
            continue
        kwargs: dict[str, Any] = {"name": alias, "description": f"Deprecated alias of {canonical}."}
        if "structured_output" in add_params:
            kwargs["structured_output"] = False
        try:
            tm.add_tool(tool.fn, **kwargs)
        except Exception:  # noqa: BLE001 - aliases are best effort
            continue
    orig_list = tm.list_tools
    hidden = set(aliases)

    def list_tools() -> list[Any]:
        return [t for t in orig_list() if t.name not in hidden]

    tm.list_tools = list_tools  # type: ignore[method-assign]


def build_mcp(cfg: Config | None = None) -> Any:
    cfg = cfg or load_config()

    mcp: Any = _server_cls()("sessiondex", version=__version__, instructions=_INSTRUCTIONS)
    tool = _tool(mcp)

    @contextmanager
    def _open_idx() -> Iterator[Index]:
        idx = Index(cfg.index_path)
        try:
            yield idx
        finally:
            idx.close()

    def _maybe_add_service_hint(idx: Index, result: dict[str, Any]) -> None:
        if result.get("total", 0) == 0 and daemon.read_server_state(cfg) is None:
            st = idx.stats()
            if st.get("sessions", 0) == 0:
                result["service_running"] = False
                result["service_hint"] = (
                    "Local sessiondex background service is not running (e.g. service.autostart=false "
                    "or not started yet) and the index has no sessions. Call ensure_service() "
                    "(or run `sessiondex service ensure`) and refresh_index() first."
                )

    def _dates(date_from: Optional[str], date_to: Optional[str]):
        return (
            search_mod.parse_date(date_from) if date_from else None,
            search_mod.parse_date(date_to, end=True) if date_to else None,
        )

    def _service_endpoint() -> tuple[str, dict[str, str]] | None:
        """Base URL + auth headers of the local background service, or None
        when it is not running."""
        state = daemon.read_server_state(cfg)
        if not state:
            return None
        base = state.get("url") or daemon.server_url(state.get("host", cfg.host), int(state.get("port", cfg.port)))
        headers = {"authorization": f"Bearer {cfg.token}"} if cfg.token else {}
        return base.rstrip("/"), headers

    @tool
    def search_sessions(
        q: Optional[str] = None,
        agent: Optional[str] = None,
        role: Optional[Role] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        tool: Optional[str] = None,
        model: Optional[str] = None,
        fields: Optional[str] = None,
        cwd: Optional[str] = None,
        session_id: Optional[str] = None,
        subagent: Optional[bool] = None,
        storage: Optional[StorageFilter] = None,
        order: Optional[SearchOrder] = None,
        prefer: Optional[Role] = None,
        limit: int = 20,
        offset: int = 0,
        verbose: bool = False,
        strict: bool = False,
        include_injected: bool = False,
    ) -> str:
        """Find messages by keyword across local AI-agent session histories, then read_session to continue.

        q: keywords (CJK supported). All terms must match, but a zero-hit query is retried
        loose and tagged `relaxed` unless strict=true; a true zero reports per-term
        `term_hits` so you can see which term killed it instead of rewording blindly.
        agent: comma-separated names: claude, zcode, kimi, dsh, qoder, opencode,
            antigravity (the agy CLI), copilot (VS Code Copilot Chat / Copilot CLI). Omit = all.
        role: "user" or "assistant" (filters OUT the other role). prefer: rank that role
            first without filtering.
        date_from/date_to: "today", "yesterday", "-2h", "-7d", "YYYY-MM-DD" or ISO datetime.
        tool: comma-separated tool names (Bash, Read, Edit). model: ids or globs (GLM-5*).
        fields: scope q to text, reasoning (thinking), tools, outputs.
        cwd: session working directory glob/prefix.
        session_id: restrict to one session; with order="ts" this is a compact chronological read.
        subagent: true = subagent messages only, false = main only.
        storage: "all" (default), "live", or "archived".
        order: "bm25" (relevance, default with q) or "ts" (newest first).
        Each hit carries id (for around_message_id), agent, session_id, title, role, ts and a
        snippet; verbose=true adds the full text, tool calls, locator and usage.
        Harness-injected user rows (environment, skill catalogs, hook output) are excluded
        unless include_injected=true. Results carry `index.age_s` and a `hint` whenever a
        stale index could explain them.
        """
        try:
            ts_from, ts_to = _dates(date_from, date_to)
            with _open_idx() as idx:
                result = search_mod.search_messages(
                    idx, q,
                    agents=_csv(agent),
                    roles=[role] if role else None,
                    ts_from=ts_from, ts_to=ts_to,
                    tools=_csv(tool),
                    models=_csv(model),
                    fields=_csv(fields),
                    cwd=cwd, session_id=session_id, subagent=subagent,
                    order=order or "bm25",
                    prefer=_csv(prefer),
                    limit=max(1, min(limit, 100)),
                    offset=max(0, offset),
                    compact=not verbose,
                    fallback=not strict,
                    exclude_injected=not include_injected,
                    storage=storage,
                    cfg=cfg,
                )
                result["index"] = search_mod.index_envelope(
                    idx,
                    ts_from=ts_from,
                    total=result.get("strict_total", result["total"]),
                )
                _maybe_add_service_hint(idx, result)
        except (ValueError, sqlite3.Error) as exc:
            return json.dumps({"error": str(exc)})
        return _dumps(result)

    @tool
    def list_sessions(
        q: Optional[str] = None,
        agent: Optional[str] = None,
        role: Optional[Role] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        tool: Optional[str] = None,
        cwd: Optional[str] = None,
        model: Optional[str] = None,
        fields: Optional[str] = None,
        subagent: Optional[bool] = None,
        storage: Optional[StorageFilter] = None,
        order: Optional[SessionOrder] = None,
        prefer: Optional[Role] = None,
        limit: int = 20,
        offset: int = 0,
        verbose: bool = False,
        strict: bool = False,
        include_injected: bool = False,
    ) -> str:
        """List sessions (one row per conversation) matching filters; q matches any message full-text.

        Filters combine freely (see search_sessions): agent, role, tool, model, fields, cwd,
        date_from/date_to, subagent, storage ("all" | "live" | "archived"), prefer.
        order: "bm25" (default with q) | "ts" | "tokens" | "misses" | "cost".
        q supports the same relaxed retry / term_hits diagnostics as search_sessions;
        harness-injected rows are excluded unless include_injected=true.
        Each row: agent, session_id, title, cwd, first_ts/last_ts, msg_count, models, and for a
        full-text query matched_messages, best_message_id and best_snippet; verbose=true adds
        token/cache/cost telemetry. Results carry `index.age_s` (+ `hint` when the index is stale).
        """
        try:
            ts_from, ts_to = _dates(date_from, date_to)
            with _open_idx() as idx:
                result = search_mod.search_sessions(
                    idx, q,
                    agents=_csv(agent),
                    roles=[role] if role else None,
                    ts_from=ts_from, ts_to=ts_to,
                    tools=_csv(tool),
                    cwd=cwd, subagent=subagent,
                    models=_csv(model),
                    fields=_csv(fields),
                    order=order,
                    prefer=_csv(prefer),
                    limit=max(1, min(limit, 100)),
                    offset=max(0, offset),
                    compact=not verbose,
                    fallback=not strict,
                    exclude_injected=not include_injected,
                    storage=storage,
                    cfg=cfg,
                )
                result["index"] = search_mod.index_envelope(
                    idx,
                    ts_from=ts_from,
                    total=result.get("strict_total", result["total"]),
                )
                _maybe_add_service_hint(idx, result)
        except (ValueError, sqlite3.Error) as exc:
            return json.dumps({"error": str(exc)})
        return _dumps(result)

    @tool
    def read_session(
        session_id: str,
        agent: Optional[str] = None,
        format: Format = "auto",
        parts: Optional[str] = None,
        output_path: Optional[str] = None,
        role: Optional[Role] = None,
        subagent: Optional[bool] = None,
        tool: Optional[str] = None,
        grep: Optional[str] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        around_message_id: Optional[int] = None,
        context: int = 3,
        start: Optional[int] = None,
        end: Optional[int] = None,
        tail: Optional[int] = None,
        offset: int = 0,
        limit: Optional[int] = None,
        max_text_chars: Optional[int] = None,
        max_thinking_chars: Optional[int] = None,
        max_tool_output_chars: Optional[int] = None,
        strip_reminders: bool = True,
        include_usage: bool = False,
        max_inline_chars: int = 120000,
    ) -> str:
        """Read a session - whole, sliced, or written to disk (replaces get_session_messages and export_session).

        session_id: full id or unambiguous prefix/suffix. agent: omit to resolve by id.
        format="outline" first for a long session: a compact turn map with [#start..#end]
        ranges and per-turn id:, then read only the turns you need with start=/end= (or
        around_message_id= with context=N, tail=N, grep=, role=, tool=).

        format: auto = markdown (by output_path extension when writing); text (leanest for
        reading); json / jsonl; html; or a parts preset as shorthand - "dialogue", "compact",
        "standard", "full", "tools_only" mean markdown rendered with that preset.
        parts: what each message contains. "dialogue" = text only; "compact" (default) = text +
        tool-call summaries; "standard" = + thinking + 500-char output previews; "full" /
        "tools_only" = full tool inputs & outputs. Or a comma list with +/- modifiers
        ("text,tool_outputs", "standard,-thinking"); add "raw" for the raw records.
        Slices are 0-based session positions [start:end] as printed in headers `[#n]`.
        output_path: write the render to this file and return a small JSON manifest instead.
        Inline renders longer than max_inline_chars are cut at a message boundary and end
        with the index to continue from (start=...). strip_reminders drops harness-injected
        environment / skill-catalog / hook text (on by default); include_usage=true adds
        token/cache telemetry. An id missing from the index triggers one automatic rescan.
        """
        try:
            ts_from, ts_to = _dates(date_from, date_to)
            eff_ctx = max(0, min(context, 50)) if (around_message_id is not None or grep) else 0
            with _open_idx() as idx:
                row, scanned = resolve_or_refresh(idx, agent, session_id, cfg=cfg)
                if row is None:
                    return _dumps(
                        search_mod.not_found_payload(
                            idx, agent, session_id, scanned, cfg=cfg
                        )
                    )
                try:
                    res = exporter.export_session(
                        idx, str(row["agent"]), str(row["session_id"]),
                        fmt=format,
                        parts=parts,
                        output_path=output_path,
                        role=role, subagent=subagent, tools=_csv(tool), grep=grep,
                        ts_from=ts_from, ts_to=ts_to,
                        around_message_id=around_message_id,
                        context=eff_ctx,
                        start=start, end=end,
                        tail=max(1, tail) if tail is not None else None,
                        offset=max(0, offset),
                        limit=max(1, limit) if limit is not None else None,
                        max_text_chars=max_text_chars,
                        max_thinking_chars=max_thinking_chars,
                        max_tool_output_chars=max_tool_output_chars,
                        strip_reminders=strip_reminders,
                        include_usage=include_usage,
                        cfg=cfg,
                    )
                except ArchiveOfflineError as exc:
                    mount_id = exc.mount_id
                    label = exc.label
                    root_path = exc.root_path
                    if mount_id and (not root_path or not label or label == mount_id):
                        mrow = idx.get_archive_mount(mount_id)
                        if mrow:
                            if not root_path and mrow.get("root_path"):
                                root_path = str(mrow["root_path"])
                            if (not label or label == mount_id) and mrow.get("label"):
                                label = str(mrow["label"])
                    mount_desc = label or mount_id or "unknown"
                    loc = f" at {root_path}" if root_path else ""
                    return _dumps({
                        "error": "archive_offline",
                        "message": str(exc),
                        "mount_id": mount_id,
                        "label": label or mount_id,
                        "root_path": root_path,
                        "relpath": exc.relpath,
                        "hint": (
                            f"Archive mount '{mount_desc}' (mount_id={mount_id or 'unknown'}){loc} "
                            "is offline. Reconnect/mount the archive volume and retry read_session."
                        ),
                    })
        except (ValueError, KeyError, OSError, sqlite3.Error) as exc:
            return json.dumps({"error": str(exc)})
        if res is None:
            return json.dumps({"error": f"session not found: {agent or 'auto'}/{session_id}"})

        if output_path is not None:
            manifest = {
                k: v for k, v in res.items()
                if k not in ("content", "data", "outline")
            }
            return json.dumps(manifest, ensure_ascii=False)

        content = res["content"]
        cap = max(1000, int(max_inline_chars)) if max_inline_chars else 0
        if cap:
            content, cut = exporter.truncate_inline(content, res["format"], cap)
            if cut:
                if cut.get("boundary"):
                    kind = "at a turn boundary" if res["format"] == "outline" else "at a message boundary"
                    if cut["next_start"] is not None:
                        drop = " (drop offset/tail)" if (offset or tail is not None) else " (same filters)"
                        how = f"Continue with start={cut['next_start']}{drop}"
                    else:
                        how = "Narrow the slice (start/end, tail, around_message_id) or max_*_chars"
                elif cut.get("oversized_index") is not None:
                    oi = cut["oversized_index"]
                    kind = f"mid-message (#{oi} alone exceeds cap)"
                    skip_bit = f", or continue past it with start={cut['next_start']}" if cut["next_start"] is not None else ""
                    how = (
                        f"Pass max_tool_output_chars/max_text_chars or output_path='/tmp/session.md' "
                        f"to read #{oi} cleanly{skip_bit}"
                    )
                else:
                    kind = "(hard cut)"
                    how = (
                        "Narrow the slice (start/end, tail, around_message_id), "
                        "switch to format='markdown'/'text'/'jsonl', or set max_*_chars"
                    )
                content += (
                    f"\n\n[sessiondex: inline output truncated {kind} - "
                    f"{cut['shown_chars']} of {cut['total_chars']} chars shown (cap {cut['cap']}). "
                    f"{how}, or pass output_path='/tmp/session.md' to write the full export to disk.]\n"
                )
        return content

    @tool
    def list_agents(storage: Optional[StorageFilter] = None) -> str:
        """List agents present in the index with session/message counts."""
        try:
            with _open_idx() as idx:
                return _dumps(search_mod.list_agents(idx, storage=storage))
        except (ValueError, sqlite3.Error) as exc:
            return json.dumps({"error": str(exc)})

    @tool
    def list_tools(
        agent: Optional[str] = None,
        storage: Optional[StorageFilter] = None,
    ) -> str:
        """List tool names (Bash/Read/Edit/...) appearing in the index."""
        try:
            with _open_idx() as idx:
                return _dumps(search_mod.list_tools(idx, agent, storage=storage))
        except (ValueError, sqlite3.Error) as exc:
            return json.dumps({"error": str(exc)})

    @tool
    def list_models(
        agent: Optional[str] = None,
        cwd: Optional[str] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        storage: Optional[StorageFilter] = None,
    ) -> str:
        """List distinct models recorded in the index with message/session counts and time span."""
        try:
            ts_from, ts_to = _dates(date_from, date_to)
            with _open_idx() as idx:
                rows = search_mod.list_models(
                    idx,
                    agents=_csv(agent),
                    cwd=cwd,
                    ts_from=ts_from,
                    ts_to=ts_to,
                    storage=storage,
                )
        except (ValueError, sqlite3.Error) as exc:
            return json.dumps({"error": str(exc)})
        return _dumps(rows)

    def _refresh_via_service(only: list[str] | None, prune: bool, wait_seconds: int) -> dict[str, Any] | None:
        """Trigger the scan on the running background service and wait up to
        *wait_seconds* for it, so this tool stays well inside client tool
        timeouts (3 of 13 historical refresh_index calls exceeded 30 s when
        the scan ran in-process). None when the service is not usable."""
        ep = _service_endpoint()
        if ep is None:
            return None
        base, headers = ep
        params = {"wait": "false", "prune": "true" if prune else "false"}
        if only:
            params["agent"] = ",".join(only)
        scan_error: str | None = None
        try:
            with httpx.Client(timeout=5.0, trust_env=False) as client:
                health = client.get(f"{base}/api/health")
                if health.status_code != 200:
                    return None
                before = int(health.json().get("last_scan") or 0)
                try:
                    trig = client.post(f"{base}/api/scan", params=params, headers=headers)
                    if trig.status_code == 409:
                        started: dict[str, Any] = {"started": False, "already_running": True}
                    elif trig.status_code >= 400:
                        return None
                    else:
                        started = trig.json()
                except httpx.ReadTimeout:
                    # Older service without wait=false is scanning synchronously;
                    # poll /api/health instead of launching a colliding in-process scan.
                    started = {"started": True, "already_running": False}
                sync_flag = "started" in started
                deadline = time.time() + max(0, int(wait_seconds))
                h: dict[str, Any] = health.json()
                while True:
                    h_resp = client.get(f"{base}/api/health")
                    if h_resp.status_code != 200:
                        return None
                    h = h_resp.json()
                    if not h.get("scanning"):
                        if h.get("last_scan_error"):
                            done, running = False, False
                            scan_error = str(h["last_scan_error"])
                            break
                        if int(h.get("last_scan") or 0) > before or sync_flag:
                            done, running = True, False
                            break
                    if time.time() >= deadline:
                        done, running = False, True
                        break
                    time.sleep(0.4)
        except (httpx.HTTPError, ValueError):
            return None
        last_ms = int(h.get("last_scan") or 0)
        return {
            "mode": "service",
            # an older service without the async endpoint scans synchronously
            # and returns plain stats: no "started" key means it did run
            "started": bool(started.get("started", True)),
            "already_running": bool(started.get("already_running")),
            "done": done,
            "still_running": running,
            "sessions": h.get("sessions"),
            "messages": h.get("messages"),
            "index": {
                "last_scan": exporter._iso(last_ms) if last_ms else None,
                "age_s": max(0, (int(time.time() * 1000) - last_ms) // 1000) if last_ms else None,
            },
            **({"error": scan_error} if scan_error else {}),
            **({"hint": "scan still running; results may be partial - call refresh_index again to wait for it"}
               if running else {}),
        }

    @tool
    def refresh_index(
        agent: Optional[str] = None,
        full: bool = False,
        prune: bool = False,
        wait_seconds: int = 10,
    ) -> str:
        """Incrementally rescan agent storage so recent or still-running sessions become searchable.

        agent='zcode,claude' limits the scope; prune=true also drops deleted sources;
        full=true rebuilds (slow, in-process, rarely needed). Returns within wait_seconds:
        with the background service running the scan happens there and `done`/`still_running`
        tells you whether it finished (call again to wait for it); otherwise it runs
        in-process. read_session already rescans automatically for an unknown id - call
        this when a search's `index.hint` says the index is stale.
        """
        only = _csv(agent)
        if not full:
            via_service = _refresh_via_service(only, prune, wait_seconds)
            if via_service is not None:
                return _dumps(via_service)
        try:
            with _open_idx() as idx:
                stats = scan(idx, cfg=cfg, full=full, only=only, prune=prune)
                out: dict[str, Any] = {**stats.to_dict(), "mode": "in-process", "done": True}
                out["index"] = search_mod.index_envelope(idx)
        except (ValueError, OSError, sqlite3.Error) as exc:
            return json.dumps({"error": str(exc)})
        return _dumps(out)

    @tool
    def ensure_service(start: bool = True) -> str:
        """Check or start the local sessiondex background service (HTTP API + Web UI + periodic auto-scan).

        Only needed for the Web UI, the HTTP API, or background auto-scanning - the
        search and read tools work on the index directly and refresh it themselves.
        - start=true (default): idempotently starts the local service in the background if
          stopped, without re-enabling OS login autostart when `service.autostart=false`.
        - start=false: read-only check returning runtime & OS autostart status.
        """
        try:
            res = service.ensure_service(
                cfg,
                start=start,
                sync_if_enabled=False,
            )
        except RuntimeError as exc:
            return json.dumps({"running": False, "started": False, "error": str(exc)}, ensure_ascii=False)
        return _dumps(res)

    _register_hidden_aliases(mcp, _HIDDEN_ALIASES)
    return mcp


def build_mcp_http(cfg: Config | None = None):
    """Return (mcp, starlette_app) for streamable-HTTP mounting, or (None, None)
    when the installed MCP SDK does not support it.

    The sub-app is built with its internal route at "/" so that mounting it
    under "/mcp" exposes exactly that path (mcp 2.x defaults the internal
    route to "/mcp", which would collide into "/mcp/mcp").
    """
    mcp = build_mcp(cfg)
    try:
        http_app = mcp.streamable_http_app(streamable_http_path="/")
    except TypeError:  # older SDK without the path kwarg
        try:
            http_app = mcp.streamable_http_app()
        except Exception:  # noqa: BLE001
            return None, None
    except Exception:  # noqa: BLE001
        return None, None
    return mcp, http_app


def run_stdio() -> None:
    mcp = build_mcp()
    mcp.run()  # stdio transport by default
