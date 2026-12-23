"""MCP server exposing sessiondex as agent tools.

Transport: stdio (``sessiondex mcp``) for on-demand spawning, and
streamable-HTTP mounted at ``/mcp`` when running ``sessiondex serve``.
"""
from __future__ import annotations

import json
from contextlib import contextmanager
from typing import Any, Iterator, Optional

from . import __version__, daemon, exporter, reader, search as search_mod, service
from .config import Config, load_config
from .index import Index
from .scanner import scan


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


def build_mcp(cfg: Config | None = None) -> Any:
    cfg = cfg or load_config()

    mcp: Any = _server_cls()(
        "sessiondex",
        version=__version__,
        instructions=(
            "Search, inspect, and export local AI coding-agent session histories "
            "(claude/zcode/kimi/dsh/qoder/opencode/antigravity/copilot). "
            "sessiondex runs a local background service (REST API, Web UI, periodic auto-scan; "
            "OS login autostart is enabled by default via `service.autostart=true` and can be "
            "disabled in config). If autostart is disabled or the local service is not running, "
            "call `ensure_service` (or run `sessiondex service ensure`) FIRST before relying on "
            "HTTP endpoints, the Web UI, or background scanning. "
            "Search first, then use export_session (with format='outline' for large sessions, "
            "parts= to pick specific fields, or output_path= to write transcripts directly to disk) "
            "or get_session_messages for targeted slices."
        ),
    )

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

    @mcp.tool()
    def search_sessions(
        q: Optional[str] = None,
        agent: Optional[str] = None,
        role: Optional[str] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        tool: Optional[str] = None,
        model: Optional[str] = None,
        fields: Optional[str] = None,
        cwd: Optional[str] = None,
        session_id: Optional[str] = None,
        subagent: Optional[bool] = None,
        order: Optional[str] = None,
        prefer: Optional[str] = None,
        limit: int = 20,
        offset: int = 0,
    ) -> str:
        """Search indexed messages across local AI-agent session histories.

        q: keywords (CJK supported), multiple terms ANDed; empty = filter only.
        agent: comma-separated names: claude, zcode, kimi, dsh, qoder, opencode,
            antigravity (the agy CLI), copilot (VS Code Copilot Chat / Copilot CLI).
        role: "user" or "assistant" (filters OUT the other role).
        date_from/date_to: "today", "yesterday", "-2h", "-7d", "YYYY-MM-DD" or ISO datetime.
        tool: comma-separated tool names (e.g. Bash, Read, Edit).
        model: comma-separated model ids or globs (case-insensitive, e.g. GLM-5*, deepseek-flash).
        fields: comma-separated FTS fields to scope q: text, reasoning (or thinking),
            tools, outputs. Omit to search all fields.
        cwd: session working directory glob/prefix.
        session_id: exact session id from a previous result.
        subagent: true = subagent messages only, false = main only, omit = both.
        order: "bm25" (relevance, default with q) or "ts" (newest first).
        prefer: "user" or "assistant" — does NOT filter; ranks the preferred
            role's matches at the top ("search everything, but these first").

        Returns matched messages with snippets plus session metadata; then use
        export_session or get_session_messages to read or save the session.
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
                )
                _maybe_add_service_hint(idx, result)
        except ValueError as exc:
            return json.dumps({"error": str(exc)})
        return json.dumps(result, ensure_ascii=False)

    @mcp.tool()
    def list_sessions(
        q: Optional[str] = None,
        agent: Optional[str] = None,
        role: Optional[str] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        tool: Optional[str] = None,
        cwd: Optional[str] = None,
        model: Optional[str] = None,
        fields: Optional[str] = None,
        subagent: Optional[bool] = None,
        order: Optional[str] = None,
        prefer: Optional[str] = None,
        limit: int = 20,
        offset: int = 0,
    ) -> str:
        """List sessions (one row per conversation) matching filters; q matches
        any message full-text. Supports agent, role, tool, model, fields, cwd,
        date_from/date_to, subagent, order ("bm25"|"ts"|"tokens"|"misses"|"cost"),
        prefer ("user"|"assistant"). Each session includes usage telemetry
        (input/fresh/cache_read/cache_write/output tokens, cache_hit_rate,
        large_cache_misses, native cost_usd); full-text hits also include
        best_message_id and best_snippet."""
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
                )
                _maybe_add_service_hint(idx, result)
        except ValueError as exc:
            return json.dumps({"error": str(exc)})
        return json.dumps(result, ensure_ascii=False)

    @mcp.tool()
    def get_session_messages(
        agent: str,
        session_id: str,
        role: Optional[str] = None,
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
        limit: int = 50,
        parts: Optional[str] = None,
        max_text_chars: Optional[int] = None,
        max_thinking_chars: Optional[int] = None,
        max_tool_output_chars: Optional[int] = None,
        strip_reminders: bool = False,
        include_raw: bool = False,
    ) -> str:
        """Read a session's messages from the original storage (JSON).

        agent: agent name or "auto" to resolve by session_id.
        session_id: full id or unambiguous prefix.
        parts: optional preset ("dialogue"|"compact"|"standard"|"full"|"tools_only")
            or comma-separated parts ("text,thinking,tools,tool_inputs,tool_outputs,raw").
            Use parts="full" or parts="text,tool_outputs" instead of include_raw=true
            to read complete tool inputs/outputs cleanly without giant raw payloads.
        date_from/date_to: optional time window within the session.
        start/end: 0-based index slice [start:end]; tail: last N matching messages.
        around_message_id + context: center a window around a search hit id.
        grep: regex/substring filter inside the session.
        strip_reminders: remove injected system reminders and skill catalogs.
        """
        try:
            ts_from, ts_to = _dates(date_from, date_to)
            eff_ctx = max(0, min(context, 50)) if (around_message_id is not None or grep) else 0
            with _open_idx() as idx:
                result = reader.session_messages(
                    idx, agent, session_id,
                    role=role, subagent=subagent, tools=_csv(tool), grep=grep,
                    ts_from=ts_from, ts_to=ts_to,
                    around_message_id=around_message_id,
                    context=eff_ctx,
                    start=start, end=end,
                    tail=max(1, min(tail, 500)) if tail is not None else None,
                    offset=max(0, offset),
                    limit=None if tail is not None else max(1, min(limit, 500)),
                    parts=parts,
                    max_text_chars=max_text_chars,
                    max_thinking_chars=max_thinking_chars,
                    max_tool_output_chars=max_tool_output_chars,
                    strip_reminders=strip_reminders,
                    include_raw=include_raw,
                    cfg=cfg,
                )
        except (ValueError, KeyError) as exc:
            return json.dumps({"error": str(exc)})
        if result is None:
            return json.dumps({"error": f"session not found: {agent}/{session_id}"})
        return json.dumps(result, ensure_ascii=False)

    @mcp.tool()
    def export_session(
        agent: str,
        session_id: str,
        format: str = "auto",
        parts: Optional[str] = None,
        output_path: Optional[str] = None,
        role: Optional[str] = None,
        subagent: Optional[bool] = None,
        tool: Optional[str] = None,
        grep: Optional[str] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        around_message_id: Optional[int] = None,
        context: Optional[int] = None,
        start: Optional[int] = None,
        end: Optional[int] = None,
        tail: Optional[int] = None,
        offset: int = 0,
        limit: Optional[int] = None,
        max_text_chars: Optional[int] = None,
        max_thinking_chars: Optional[int] = None,
        max_tool_output_chars: Optional[int] = None,
        strip_reminders: bool = False,
        max_inline_chars: int = 120000,
    ) -> str:
        """Extract and format all or part of a session as markdown, text, json,
        jsonl, html, or outline — returned inline or written directly to disk.

        Use this instead of writing custom dump scripts or calling include_raw=true!
        - For a huge session, call with format="outline" first to get a compact
          table of contents with [#start..#end] turn ranges, then export only the
          needed slice with start=/end= or write the full export to output_path=.
        - parts presets:
            "dialogue"   = text only (clean human-assistant chat, skips empty tool steps)
            "compact"    = text + tool call summaries (default)
            "standard"   = text + thinking + tools + 500-char output previews
            "full"       = text + thinking + tools + full tool inputs & full tool outputs
            "tools_only" = tools + full tool inputs & outputs
          Or combine parts with commas and +/- modifiers: e.g. "text,tool_outputs",
          "standard,-thinking", "compact,+tool_outputs".
        - output_path: if provided, writes the rendered file to disk (auto-inferring
          format from extension when format="auto") and returns a tiny JSON manifest
          ({path, format, parts, bytes, lines, total, matched, returned}).
        """
        try:
            ts_from, ts_to = _dates(date_from, date_to)
            eff_ctx = context if context is not None else (3 if around_message_id is not None else 0)
            with _open_idx() as idx:
                res = exporter.export_session(
                    idx, agent, session_id,
                    fmt=format,
                    parts=parts,
                    output_path=output_path,
                    role=role, subagent=subagent, tools=_csv(tool), grep=grep,
                    ts_from=ts_from, ts_to=ts_to,
                    around_message_id=around_message_id,
                    context=max(0, min(eff_ctx, 50)),
                    start=start, end=end,
                    tail=max(1, tail) if tail is not None else None,
                    offset=max(0, offset),
                    limit=max(1, limit) if limit is not None else None,
                    max_text_chars=max_text_chars,
                    max_thinking_chars=max_thinking_chars,
                    max_tool_output_chars=max_tool_output_chars,
                    strip_reminders=strip_reminders,
                    cfg=cfg,
                )
        except (ValueError, KeyError, OSError) as exc:
            return json.dumps({"error": str(exc)})
        if res is None:
            return json.dumps({"error": f"session not found: {agent}/{session_id}"})

        if output_path is not None:
            manifest = {
                k: v for k, v in res.items()
                if k not in ("content", "data", "outline")
            }
            return json.dumps(manifest, ensure_ascii=False)

        content = res["content"]
        cap = max(1000, int(max_inline_chars)) if max_inline_chars else 0
        if cap and len(content) > cap:
            note = (
                f"\n\n[sessiondex: truncated inline output at {cap} of {len(content)} chars. "
                "Pass output_path='/tmp/session.md' to save the full export to disk, "
                "or narrow via format='outline', parts='dialogue', start/end, tail, or max_tool_output_chars.]\n"
            )
            return content[:cap] + note
        return content

    @mcp.tool()
    def list_agents() -> str:
        """List agents present in the index with session/message counts."""
        with _open_idx() as idx:
            return json.dumps(search_mod.list_agents(idx), ensure_ascii=False)

    @mcp.tool()
    def list_tools(agent: Optional[str] = None) -> str:
        """List tool names (Bash/Read/Edit/...) appearing in the index."""
        with _open_idx() as idx:
            return json.dumps(search_mod.list_tools(idx, agent), ensure_ascii=False)

    @mcp.tool()
    def list_models(
        agent: Optional[str] = None,
        cwd: Optional[str] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
    ) -> str:
        """List distinct models recorded in the index with message/session counts and time span."""
        try:
            ts_from, ts_to = _dates(date_from, date_to)
            with _open_idx() as idx:
                rows = search_mod.list_models(
                    idx, agents=_csv(agent), cwd=cwd, ts_from=ts_from, ts_to=ts_to,
                )
        except ValueError as exc:
            return json.dumps({"error": str(exc)})
        return json.dumps(rows, ensure_ascii=False)

    @mcp.tool()
    def refresh_index(
        full: bool = False,
        agent: Optional[str] = None,
        prune: bool = False,
    ) -> str:
        """Incrementally rescan agent storage (or rebuild with full=true; pass
        agent='zcode,claude' to limit scope, prune=true to clean deleted files)."""
        with _open_idx() as idx:
            stats = scan(idx, cfg=cfg, full=full, only=_csv(agent), prune=prune)
            return json.dumps(stats.to_dict(), ensure_ascii=False)

    @mcp.tool()
    def ensure_service(start: bool = True) -> str:
        """Check or start the local sessiondex background service (HTTP API + Web UI + periodic scan).

        Use this first whenever `service.autostart` is disabled in config or the local
        service is not running yet (e.g. before opening the Web UI, calling HTTP endpoints,
        or relying on background scanning).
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
        return json.dumps(res, ensure_ascii=False)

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
