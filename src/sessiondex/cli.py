"""Command-line interface: scan / search / sessions / show / export / models / serve / status / mcp."""
from __future__ import annotations

import json
import os
import re
import sys
import time
from contextlib import contextmanager
from typing import Iterator, Optional

import typer
from rich.console import Console
from rich.markup import escape as rich_escape
from rich.table import Table

from . import __version__, exporter, reader, search as search_mod
from .config import load_config
from .index import Index
from .scanner import scan_config

app = typer.Typer(
    name="sessiondex",
    help="Local full-text search & export over AI coding-agent session histories.",
    no_args_is_help=True,
    add_completion=False,
)
console = Console()
err = Console(stderr=True)

_MARK = re.compile(r"</?mark>")


@contextmanager
def _open_index() -> Iterator[Index]:
    cfg = load_config()
    if not cfg.index_path.exists():
        err.print(
            f"[yellow]index not found at {rich_escape(str(cfg.index_path))};"
            " run `sessiondex scan` first[/yellow]"
        )
        raise typer.Exit(1)
    idx = Index(cfg.index_path)
    try:
        yield idx
    finally:
        idx.close()


def _split_csv(values: Optional[list[str]]) -> list[str] | None:
    if not values:
        return None
    out: list[str] = []
    for raw in values:
        for item in raw.split(","):
            s = item.strip()
            if s:
                out.append(s)
    return out or None


def _parse_dates(date_from: Optional[str], date_to: Optional[str]):
    try:
        return (
            search_mod.parse_date(date_from) if date_from else None,
            search_mod.parse_date(date_to, end=True) if date_to else None,
        )
    except ValueError as exc:
        err.print(f"[red]{exc}[/red]")
        raise typer.Exit(2) from None


def _print_json(data: object) -> None:
    """Write clean UTF-8 JSON directly to stdout (no Rich wrapping or ANSI)."""
    sys.stdout.write(json.dumps(data, ensure_ascii=False, indent=2, default=str) + "\n")


@app.command()
def scan(
    full: bool = typer.Option(False, "--full", help="rebuild the index (or specified agents) from scratch"),
    agent: Optional[list[str]] = typer.Option(
        None, "--agent", "-a", help="limit scan to these agents (repeatable or comma-separated)"
    ),
    prune: bool = typer.Option(
        False, "--prune", help="remove watermarks/messages for deleted source files"
    ),
    quiet: bool = typer.Option(False, "--quiet", "-q"),
) -> None:
    """Scan agent session directories and update the index incrementally."""
    cfg = load_config()
    progress = None if quiet else (lambda msg: err.print(f"[dim]{rich_escape(msg)}[/dim]"))
    stats = scan_config(
        cfg, full=full, only=_split_csv(agent), prune=prune, progress=progress
    )
    table = Table(title="scan complete")
    table.add_column("agent")
    table.add_column("sessions", justify="right")
    table.add_column("sources", justify="right")
    table.add_column("skipped", justify="right")
    table.add_column("messages", justify="right")
    table.add_column("errors", justify="right")
    for name, s in sorted(stats.agents.items()):
        table.add_row(
            name, str(s["sessions"]), str(s["sources_scanned"]),
            str(s["sources_skipped"]), str(s["messages"]), str(s["errors"]),
        )
    console.print(table)
    console.print(
        f"[green]{stats.total_messages}[/green] messages indexed in"
        f" {stats.duration_s:.1f}s -> {rich_escape(str(cfg.index_path))}"
    )


@app.command()
def search(
    q: Optional[str] = typer.Argument(None, help="keyword(s), CJK supported"),
    agent: Optional[list[str]] = typer.Option(
        None, "--agent", "-a", help="agent name(s), repeatable or comma-separated"
    ),
    role: Optional[str] = typer.Option(None, "--role", "-r", help="user | assistant"),
    date_from: Optional[str] = typer.Option(
        None, "--from", help="today | yesterday | -2h | -7d | YYYY-MM-DD | ISO datetime"
    ),
    date_to: Optional[str] = typer.Option(None, "--to"),
    tool: Optional[list[str]] = typer.Option(
        None, "--tool", "-t", help="tool name(s), repeatable or comma-separated"
    ),
    model: Optional[list[str]] = typer.Option(
        None, "--model", "-m", help="model id or glob (repeatable or comma-separated)"
    ),
    fields: Optional[list[str]] = typer.Option(
        None, "--in", help="scope full-text search to fields: text, reasoning/thinking, tools, outputs"
    ),
    cwd: Optional[str] = typer.Option(None, "--cwd", help="working dir glob/prefix"),
    session: Optional[str] = typer.Option(None, "--session", help="session id"),
    subagent: Optional[bool] = typer.Option(None, "--subagent/--main-only"),
    order: str = typer.Option("bm25", "--order", help="bm25 | ts"),
    prefer: Optional[str] = typer.Option(
        None, "--prefer", "-p", help="rank these roles first (user|assistant), no filtering"
    ),
    limit: int = typer.Option(50, "--limit", "-l"),
    offset: int = typer.Option(0, "--offset"),
    as_json: bool = typer.Option(False, "--json", help="machine-readable output"),
) -> None:
    """Full-text search across indexed agent messages."""
    ts_from, ts_to = _parse_dates(date_from, date_to)
    with _open_index() as idx:
        try:
            result = search_mod.search_messages(
                idx, q,
                agents=_split_csv(agent),
                roles=[role] if role else None,
                ts_from=ts_from, ts_to=ts_to,
                tools=_split_csv(tool),
                models=_split_csv(model),
                fields=_split_csv(fields),
                cwd=cwd, session_id=session, subagent=subagent,
                order=order,
                prefer=[p for p in (prefer or "").split(",") if p] or None,
                limit=limit, offset=offset,
            )
        except ValueError as exc:
            err.print(f"[red]{exc}[/red]")
            raise typer.Exit(2) from None
    if as_json:
        _print_json(result)
        return
    table = Table(title=f"{result['total']} match(es) for {rich_escape(repr(q))}")
    table.add_column("id", style="dim", justify="right")
    table.add_column("ts", style="dim")
    table.add_column("agent")
    table.add_column("role")
    table.add_column("model", max_width=20, overflow="ellipsis")
    table.add_column("session", style="cyan", max_width=30)
    table.add_column("snippet", max_width=76, overflow="ellipsis")
    for item in result["items"]:
        table.add_row(
            str(item["id"]),
            (item["ts"] or "")[:19],
            rich_escape(item["agent"]),
            "[blue]user[/blue]" if item["role"] == "user" else "[green]agent[/green]",
            rich_escape(item.get("model") or "-"),
            rich_escape((item["session"]["session_id"] or "")[-30:]),
            rich_escape(_MARK.sub("", item["snippet"]).replace("\n", " ")),
        )
    console.print(table)


@app.command("sessions")
def sessions_cmd(
    q: Optional[str] = typer.Argument(None),
    agent: Optional[list[str]] = typer.Option(
        None, "--agent", "-a", help="agent name(s), repeatable or comma-separated"
    ),
    role: Optional[str] = typer.Option(None, "--role", "-r", help="user | assistant"),
    date_from: Optional[str] = typer.Option(None, "--from"),
    date_to: Optional[str] = typer.Option(None, "--to"),
    tool: Optional[list[str]] = typer.Option(
        None, "--tool", "-t", help="tool name(s), repeatable or comma-separated"
    ),
    cwd: Optional[str] = typer.Option(None, "--cwd"),
    model: Optional[list[str]] = typer.Option(
        None, "--model", "-m", help="model id or glob (repeatable or comma-separated)"
    ),
    fields: Optional[list[str]] = typer.Option(
        None, "--in", help="scope full-text search to fields: text, reasoning/thinking, tools, outputs"
    ),
    subagent: Optional[bool] = typer.Option(None, "--subagent/--main-only"),
    order: Optional[str] = typer.Option(None, "--order", help="bm25 | ts"),
    prefer: Optional[str] = typer.Option(
        None, "--prefer", "-p", help="rank these roles first (user|assistant)"
    ),
    limit: int = typer.Option(30, "--limit", "-l"),
    offset: int = typer.Option(0, "--offset"),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """List sessions matching filters (q = any-message full-text)."""
    ts_from, ts_to = _parse_dates(date_from, date_to)
    with _open_index() as idx:
        try:
            result = search_mod.search_sessions(
                idx, q,
                agents=_split_csv(agent),
                roles=[role] if role else None,
                ts_from=ts_from, ts_to=ts_to,
                tools=_split_csv(tool),
                cwd=cwd, subagent=subagent,
                models=_split_csv(model),
                fields=_split_csv(fields),
                order=order,
                prefer=[p for p in (prefer or "").split(",") if p] or None,
                limit=limit, offset=offset,
            )
        except ValueError as exc:
            err.print(f"[red]{exc}[/red]")
            raise typer.Exit(2) from None
    if as_json:
        _print_json(result)
        return
    table = Table(title=f"{result['total']} session(s)")
    table.add_column("agent")
    table.add_column("session", style="cyan", max_width=36)
    table.add_column("last activity", style="dim")
    table.add_column("msgs", justify="right")
    table.add_column("model", max_width=22, overflow="ellipsis")
    table.add_column("cwd", max_width=32, overflow="ellipsis")
    table.add_column("title", max_width=40, overflow="ellipsis")
    for s in result["items"]:
        table.add_row(
            rich_escape(s["agent"]),
            rich_escape(s["session_id"][-36:]),
            (s["last_ts"] or "")[:19],
            str(s["matched_messages"]),
            rich_escape(", ".join(s.get("models") or []) or "-"),
            rich_escape(s["cwd"]),
            rich_escape(_MARK.sub("", s["title"] or "")),
        )
    console.print(table)


@app.command()
def show(
    agent: str = typer.Argument(..., help="agent name (or 'auto' to resolve by session id)"),
    session_id: str = typer.Argument(..., help="session id (full or unambiguous prefix)"),
    role: Optional[str] = typer.Option(None, "--role", "-r", help="user | assistant"),
    subagent: Optional[bool] = typer.Option(None, "--subagent/--main-only"),
    tool: Optional[list[str]] = typer.Option(None, "--tool", "-t"),
    grep: Optional[str] = typer.Option(None, "--grep", help="filter messages matching regex/substring"),
    date_from: Optional[str] = typer.Option(None, "--from"),
    date_to: Optional[str] = typer.Option(None, "--to"),
    around: Optional[int] = typer.Option(None, "--around", help="message id to center on"),
    context: int = typer.Option(3, "--context", "-c", help="messages around --around / --grep"),
    start: Optional[int] = typer.Option(None, "--start", help="0-based start message index (inclusive)"),
    end: Optional[int] = typer.Option(None, "--end", help="0-based end message index (exclusive)"),
    tail: Optional[int] = typer.Option(None, "--tail", "--last", help="show last N matching messages"),
    offset: int = typer.Option(0, "--offset"),
    limit: int = typer.Option(20, "--limit", "-l"),
    show_all: bool = typer.Option(False, "--all", help="return all messages (ignore --limit)"),
    parts: Optional[str] = typer.Option(
        None, "--parts", "-P",
        help="content parts/preset: dialogue|compact|standard|full|tools_only or comma-separated parts",
    ),
    fmt: Optional[str] = typer.Option(
        None, "--format", "-f",
        help="render format: markdown|text|json|jsonl|html|outline",
    ),
    output: Optional[str] = typer.Option(
        None, "--output", "-o", help="write formatted output directly to this file"
    ),
    max_text: Optional[int] = typer.Option(None, "--max-text", help="max chars per message text"),
    max_thinking: Optional[int] = typer.Option(None, "--max-thinking", help="max chars per thinking block"),
    max_tool_output: Optional[int] = typer.Option(
        None, "--max-tool-output", help="max chars per tool output"
    ),
    strip_reminders: bool = typer.Option(
        False, "--strip-reminders", help="strip injected system reminders / skill catalogs"
    ),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """Print a session's messages read from the original storage."""
    ts_from, ts_to = _parse_dates(date_from, date_to)
    eff_limit: int | None = None if (show_all or tail is not None) else limit

    # Formatted or file-targeted output delegates directly to the exporter
    if fmt is not None or output is not None:
        with _open_index() as idx:
            try:
                res = exporter.export_session(
                    idx, agent, session_id,
                    fmt=fmt or "auto",
                    parts=parts,
                    output_path=output,
                    role=role, subagent=subagent, tools=_split_csv(tool),
                    ts_from=ts_from, ts_to=ts_to, grep=grep,
                    around_message_id=around,
                    context=context if (around is not None or grep) else 0,
                    start=start, end=end, tail=tail, offset=offset, limit=eff_limit,
                    max_text_chars=max_text, max_thinking_chars=max_thinking,
                    max_tool_output_chars=max_tool_output,
                    strip_reminders=strip_reminders,
                )
            except ValueError as exc:
                err.print(f"[red]{exc}[/red]")
                raise typer.Exit(2) from None
        if res is None:
            err.print(f"[red]session not found: {agent}/{session_id}[/red]")
            raise typer.Exit(1)
        if output is not None:
            manifest = {k: v for k, v in res.items() if k not in ("content", "data", "outline")}
            if as_json:
                _print_json(manifest)
            else:
                console.print(
                    f"[green]wrote[/green] {res['returned']} item(s) "
                    f"({res['bytes']} bytes, {res['format']}) -> {rich_escape(str(res['path']))}"
                )
            return
        sys.stdout.write(res["content"])
        return

    with _open_index() as idx:
        try:
            result = reader.session_messages(
                idx, agent, session_id,
                role=role, subagent=subagent, tools=_split_csv(tool),
                ts_from=ts_from, ts_to=ts_to, grep=grep,
                around_message_id=around,
                context=context if (around is not None or grep) else 0,
                start=start, end=end, tail=tail,
                offset=offset, limit=eff_limit,
                parts=parts,
                max_text_chars=max_text, max_thinking_chars=max_thinking,
                max_tool_output_chars=max_tool_output,
                strip_reminders=strip_reminders,
            )
        except ValueError as exc:
            err.print(f"[red]{exc}[/red]")
            raise typer.Exit(2) from None
    if result is None:
        err.print(f"[red]session not found: {agent}/{session_id}[/red]")
        raise typer.Exit(1)
    if as_json:
        _print_json(result)
        return
    sess = result["session"]
    console.print(
        f"[bold]{rich_escape(result['agent'])}[/bold]/{rich_escape(result['session_id'])}\n"
        f"  title: {rich_escape(sess['title'] or '-')}\n"
        f"  cwd: {rich_escape(sess['cwd'] or '-')}"
        f"  messages: {result['total']} (showing {result['returned']})"
    )
    for m in result["messages"]:
        who = "[blue]user[/blue]" if m["role"] == "user" else "[green]agent[/green]"
        idx_tag = f"[#{m['index']}] " if "index" in m else ""
        head = (
            f"{idx_tag}{who} {(m['ts'] or '')[:19]} "
            f"[magenta]{rich_escape(m.get('model') or '-')}[/magenta] "
            f"#{rich_escape(str(m['locator'].get('line', m['locator'].get('message_id', ''))))}"
        )
        console.rule(head)
        thinking = m.get("thinking") or m.get("reasoning") or ""
        text = m.get("text") or (thinking[:400] + ("…" if len(thinking) > 400 else ""))
        if text:
            console.print(text, markup=False)
        else:
            console.print("[dim](tool call)[/dim]")
        for t in m.get("tools") or []:
            console.print(
                f"  [magenta]{rich_escape(t['name'])}[/magenta]"
                f" {rich_escape(str(t.get('input_summary', '')[:120]))}"
            )
            out = t.get("output") or t.get("result_preview") or ""
            if out:
                console.print(f"    [dim]{rich_escape(str(out)[:200])}[/dim]")


@app.command("export")
def export_cmd(
    agent: str = typer.Argument(..., help="agent name (or 'auto' to resolve by session id)"),
    session_id: str = typer.Argument(..., help="session id (full or unambiguous prefix)"),
    fmt: str = typer.Option(
        "auto", "--format", "-f",
        help="auto (by -o ext, default markdown) | markdown/md | text/txt | json | jsonl | html | outline",
    ),
    parts: Optional[str] = typer.Option(
        None, "--parts", "-P",
        help="preset (dialogue|compact|standard|full|tools_only|all) or comma-separated parts "
             "(text,thinking,tools,tool_inputs,tool_outputs,tool_previews,raw; supports +/- modifiers)",
    ),
    output: Optional[str] = typer.Option(
        None, "--output", "-o", help="write directly to this file (stdout if omitted)"
    ),
    role: Optional[str] = typer.Option(None, "--role", "-r", help="user | assistant"),
    subagent: Optional[bool] = typer.Option(None, "--subagent/--main-only"),
    tool: Optional[list[str]] = typer.Option(
        None, "--tool", "-t", help="only messages calling these tools (repeatable or csv)"
    ),
    grep: Optional[str] = typer.Option(None, "--grep", help="filter messages matching regex/substring"),
    date_from: Optional[str] = typer.Option(None, "--from", help="start time filter within session"),
    date_to: Optional[str] = typer.Option(None, "--to", help="end time filter within session"),
    around: Optional[int] = typer.Option(None, "--around", help="message id to center on"),
    context: Optional[int] = typer.Option(
        None, "--context", "-c",
        help="surrounding messages around --around (default 3) or --grep (default 0)",
    ),
    start: Optional[int] = typer.Option(None, "--start", help="0-based start message index (inclusive)"),
    end: Optional[int] = typer.Option(None, "--end", help="0-based end message index (exclusive)"),
    tail: Optional[int] = typer.Option(None, "--tail", "--last", help="last N matching messages"),
    offset: int = typer.Option(0, "--offset"),
    limit: Optional[int] = typer.Option(None, "--limit", "-l", help="max messages (default: all)"),
    max_text: Optional[int] = typer.Option(None, "--max-text", help="max chars per message text"),
    max_thinking: Optional[int] = typer.Option(None, "--max-thinking", help="max chars per thinking block"),
    max_tool_output: Optional[int] = typer.Option(
        None, "--max-tool-output", help="max chars per tool output"
    ),
    strip_reminders: bool = typer.Option(
        False, "--strip-reminders", help="strip injected system reminders / skill catalogs"
    ),
    keep_empty: bool = typer.Option(
        False, "--keep-empty", help="keep messages whose selected parts are empty"
    ),
    as_json: bool = typer.Option(
        False, "--json", help="print manifest as JSON (with -o) or export as JSON (stdout)"
    ),
) -> None:
    """Export all or part of a session in markdown, text, json, jsonl, html, or outline format."""
    ts_from, ts_to = _parse_dates(date_from, date_to)
    eff_fmt = "json" if (as_json and output is None and fmt == "auto") else fmt
    eff_ctx = context if context is not None else (3 if around is not None else 0)

    with _open_index() as idx:
        try:
            res = exporter.export_session(
                idx, agent, session_id,
                fmt=eff_fmt,
                parts=parts,
                output_path=output,
                role=role, subagent=subagent, tools=_split_csv(tool),
                ts_from=ts_from, ts_to=ts_to, grep=grep,
                around_message_id=around, context=eff_ctx,
                start=start, end=end, tail=tail, offset=offset, limit=limit,
                max_text_chars=max_text, max_thinking_chars=max_thinking,
                max_tool_output_chars=max_tool_output,
                strip_reminders=strip_reminders,
                skip_empty=False if keep_empty else None,
            )
        except ValueError as exc:
            err.print(f"[red]{exc}[/red]")
            raise typer.Exit(2) from None
    if res is None:
        err.print(f"[red]session not found: {agent}/{session_id}[/red]")
        raise typer.Exit(1)

    if output is not None:
        manifest = {k: v for k, v in res.items() if k not in ("content", "data", "outline")}
        if as_json:
            _print_json(manifest)
        else:
            console.print(
                f"[green]exported[/green] {rich_escape(res['agent'])}/{rich_escape(res['session_id'])} "
                f"({res['returned']}/{res['total']} items, {res['format']}, "
                f"parts={','.join(res['parts'])}, {res['bytes']} bytes) -> {rich_escape(str(res['path']))}"
            )
        return

    # Write clean UTF-8 directly to stdout (no Rich wrapping or ANSI escapes)
    sys.stdout.write(res["content"])


@app.command()
def status(as_json: bool = typer.Option(False, "--json")) -> None:
    """Show index statistics and last scan time."""
    with _open_index() as idx:
        st = idx.stats()
        st["last_scan"] = time.strftime(
            "%Y-%m-%d %H:%M:%S", time.localtime(st["last_scan"] / 1000)
        ) if st["last_scan"] else None
        agents_list = search_mod.list_agents(idx)
    if as_json:
        st["agents"] = agents_list
        _print_json(st)
        return
    table = Table(title="sessiondex index")
    table.add_column("agent")
    table.add_column("sessions", justify="right")
    table.add_column("messages", justify="right")
    table.add_column("last activity", style="dim")
    for a in agents_list:
        table.add_row(a["agent"], str(a["sessions"]), str(a["messages"]),
                      (a["last_activity"] or "")[:19])
    console.print(table)
    t_idx = "ready" if st.get("tools_indexed") else "pending (run `sessiondex scan`)"
    console.print(
        f"path: {rich_escape(str(st['index_path']))}  size: {st['index_size_bytes']/1e6:.1f}MB"
        f"  tool-index: {t_idx}  last scan: {st['last_scan'] or '-'}"
    )


@app.command()
def models(
    agent: Optional[list[str]] = typer.Option(None, "--agent", "-a"),
    cwd: Optional[str] = typer.Option(None, "--cwd"),
    date_from: Optional[str] = typer.Option(None, "--from"),
    date_to: Optional[str] = typer.Option(None, "--to"),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """List models recorded in the index with message/session counts."""
    ts_from, ts_to = _parse_dates(date_from, date_to)
    with _open_index() as idx:
        rows = search_mod.list_models(
            idx, agents=_split_csv(agent), cwd=cwd,
            ts_from=ts_from, ts_to=ts_to,
        )
    if as_json:
        _print_json({"items": rows})
        return
    table = Table(title="models")
    table.add_column("model", style="cyan")
    table.add_column("messages", justify="right")
    table.add_column("sessions", justify="right")
    table.add_column("first", style="dim")
    table.add_column("last", style="dim")
    for r in rows:
        table.add_row(rich_escape(r["model"]), str(r["messages"]), str(r["sessions"]),
                      (r["first_ts"] or "")[:19], (r["last_ts"] or "")[:19])
    console.print(table)


@app.command()
def agents(as_json: bool = typer.Option(False, "--json")) -> None:
    """List agents present in the index."""
    with _open_index() as idx:
        items = search_mod.list_agents(idx)
    if as_json:
        _print_json(items)
        return
    for a in items:
        console.print(
            f"{rich_escape(a['agent']):<12} sessions={a['sessions']:<6} messages={a['messages']:<8}"
            f" last={a['last_activity']}"
        )


@app.command()
def tools(
    agent: Optional[str] = typer.Option(None, "--agent", "-a"),
    limit: int = typer.Option(50, "--limit", "-l"),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """List tool names appearing in the index (for tool-type filters)."""
    with _open_index() as idx:
        items = search_mod.list_tools(idx, agent)[:limit]
    if as_json:
        _print_json(items)
        return
    for t in items:
        console.print(f"{rich_escape(t['tool']):<30} {t['count']}")


@app.command()
def serve(
    host: Optional[str] = typer.Option(None, "--host"),
    port: Optional[int] = typer.Option(None, "--port"),
    no_scan: bool = typer.Option(False, "--no-scan", help="disable background scanning"),
) -> None:
    """Run the local HTTP (+MCP) search service."""
    import uvicorn

    from .api import create_app

    if no_scan:
        os.environ["SESSIONDEX_SCAN_INTERVAL"] = "0"
    cfg = load_config()
    uvicorn.run(
        create_app(cfg, start_background_scan=not no_scan),
        host=host or cfg.host,
        port=port or cfg.port,
        log_level="info",
    )


@app.command()
def mcp() -> None:
    """Run the MCP server over stdio (for agent tool registration)."""
    from .mcp_server import run_stdio

    run_stdio()


@app.command()
def version() -> None:
    console.print(f"sessiondex {__version__}")


def _configure_windows_stdio() -> None:
    """Use UTF-8 for JSON, exports, and MCP when Windows agents use pipes."""
    if os.name != "nt":
        return
    for stream in (sys.stdin, sys.stdout, sys.stderr):
        try:
            if not stream.isatty():
                stream.reconfigure(encoding="utf-8")
        except (AttributeError, OSError, ValueError):
            pass


def main() -> None:  # console_scripts entry point
    _configure_windows_stdio()
    app()


if __name__ == "__main__":
    main()
