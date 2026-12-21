"""Command-line interface: scan / search / sessions / show / export / models / serve / web / stop / config / status / mcp."""
from __future__ import annotations

import dataclasses
import json
import os
import re
import sys
import time
import webbrowser
from contextlib import contextmanager
from typing import Iterator, Optional

import typer
from rich.console import Console
from rich.markup import escape as rich_escape
from rich.table import Table

from . import __version__, daemon, exporter, reader, search as search_mod
from .config import default_config_path, load_config, write_default_config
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


def _fmt_tok(n: int | None) -> str:
    v = int(n or 0)
    if v <= 0:
        return "-"
    if v >= 1_000_000:
        return f"{v / 1_000_000:.2f}M"
    if v >= 10_000:
        return f"{v / 1_000:.1f}k"
    if v >= 1_000:
        return f"{v / 1_000:.2f}k"
    return str(v)


def _fmt_pct(rate: float | None) -> str:
    return f"{rate * 100:.0f}%" if rate is not None else "-"


def _fmt_cost(cost: float | None) -> str:
    if cost is None or float(cost) <= 0:
        return "-"
    return f"${float(cost):.4f}" if float(cost) < 1 else f"${float(cost):.2f}"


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
    order: Optional[str] = typer.Option(None, "--order", help="bm25 | ts | tokens | misses | cost"),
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
    table.add_column("session", style="cyan", max_width=32)
    table.add_column("last activity", style="dim")
    table.add_column("msgs", justify="right")
    table.add_column("tokens", justify="right")
    table.add_column("cache", justify="right")
    table.add_column("miss", justify="right")
    table.add_column("cost", justify="right")
    table.add_column("model", max_width=20, overflow="ellipsis")
    table.add_column("title", max_width=36, overflow="ellipsis")
    for s in result["items"]:
        u = s.get("usage") or {}
        misses = int(u.get("large_cache_misses") or 0)
        table.add_row(
            rich_escape(s["agent"]),
            rich_escape(s["session_id"][-32:]),
            (s["last_ts"] or "")[:19],
            str(s["matched_messages"]),
            _fmt_tok(u.get("total_tokens")),
            _fmt_pct(u.get("cache_hit_rate")),
            f"[yellow]{misses}[/yellow]" if misses else "-",
            _fmt_cost(u.get("cost_usd")),
            rich_escape(", ".join(s.get("models") or []) or "-"),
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
    """Show index statistics, config path, and local HTTP/Web server status."""
    cfg = load_config()
    srv = daemon.server_status(cfg, probe=True)
    with _open_index() as idx:
        st = idx.stats()
        st["last_scan"] = time.strftime(
            "%Y-%m-%d %H:%M:%S", time.localtime(st["last_scan"] / 1000)
        ) if st["last_scan"] else None
        agents_list = search_mod.list_agents(idx)
    if as_json:
        st["agents"] = agents_list
        st["server"] = srv
        st["config_path"] = str(cfg.config_path) if cfg.config_path else None
        st["web_enabled"] = cfg.web_enabled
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
    u = st.get("usage") or {}
    if u.get("has_usage"):
        console.print(
            f"tokens: in={_fmt_tok(u.get('input_tokens'))} (fresh={_fmt_tok(u.get('fresh_input_tokens'))}, "
            f"cache={_fmt_tok(u.get('cache_read_tokens'))}, hit={_fmt_pct(u.get('cache_hit_rate'))})  "
            f"out={_fmt_tok(u.get('output_tokens'))}  "
            f"large-cache-misses={u.get('large_cache_misses', 0)}  "
            f"cost={_fmt_cost(u.get('cost_usd'))}"
        )
    if srv["running"]:
        web_note = "Web UI on" if srv["web_enabled"] else "Web UI off (API/MCP only)"
        pid_note = f"  pid={srv['pid']}" if srv.get("pid") else ""
        console.print(
            f"server: [green]running[/green] at {rich_escape(srv['url'])} ({web_note}){pid_note}"
        )
    else:
        cfg_note = "enabled" if cfg.web_enabled else "disabled in config"
        console.print(
            f"server: [dim]stopped[/dim] (web UI {cfg_note}; start with `sessiondex web` or `sessiondex serve`)"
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
    table.add_column("input", justify="right")
    table.add_column("fresh", justify="right")
    table.add_column("cache%", justify="right")
    table.add_column("output", justify="right")
    table.add_column("misses", justify="right")
    table.add_column("cost", justify="right")
    table.add_column("last", style="dim")
    for r in rows:
        u = r.get("usage") or {}
        misses = int(u.get("large_cache_misses") or 0)
        table.add_row(
            rich_escape(r["model"]),
            str(r["messages"]),
            str(r["sessions"]),
            _fmt_tok(u.get("input_tokens")),
            _fmt_tok(u.get("fresh_input_tokens")),
            _fmt_pct(u.get("cache_hit_rate")),
            _fmt_tok(u.get("output_tokens")),
            f"[yellow]{misses}[/yellow]" if misses else "-",
            _fmt_cost(u.get("cost_usd")),
            (r["last_ts"] or "")[:19],
        )
    console.print(table)


@app.command("stats")
def stats_cmd(
    agent: str = typer.Argument(..., help="agent name (or 'auto' to resolve by session id)"),
    session_id: str = typer.Argument(..., help="session id (full or unambiguous prefix)"),
    threshold: Optional[int] = typer.Option(
        None, "--threshold", help="override large cache miss fresh-token threshold"
    ),
    as_json: bool = typer.Option(False, "--json"),
) -> None:
    """Show session token, cache hit, fresh input, large cache invalidation, subagent, and cost stats."""
    cfg = load_config()
    eff_thr = cfg.cache_miss_threshold if threshold is None else threshold
    with _open_index() as idx:
        try:
            row = idx.resolve_session(agent, session_id)
        except ValueError as exc:
            err.print(f"[red]{exc}[/red]")
            raise typer.Exit(2) from None
        if row is None:
            err.print(f"[red]session not found: {agent}/{session_id}[/red]")
            raise typer.Exit(1)
        bd = idx.session_usage_breakdown(int(row["id"]), cache_miss_threshold=eff_thr)
    payload = {
        "agent": row["agent"],
        "session_id": row["session_id"],
        "title": row.get("title") or "",
        "cwd": row.get("cwd") or "",
        "subagent": bool(row.get("subagent")),
        "parent_session_id": row.get("parent_session_id") or "",
        "msg_count": int(row.get("msg_count") or 0),
        "models": [m for m in str(row.get("models") or "").split(",") if m],
        **bd,
    }
    if as_json:
        _print_json(payload)
        return
    u = bd["usage"]
    console.print(
        f"[bold]{rich_escape(row['agent'])}[/bold]/{rich_escape(row['session_id'])}  "
        f"{rich_escape(row.get('title') or '-')}"
    )
    console.print(
        f"  input={_fmt_tok(u['input_tokens'])}  fresh={_fmt_tok(u['fresh_input_tokens'])}  "
        f"cache_read={_fmt_tok(u['cache_read_tokens'])} ({_fmt_pct(u['cache_hit_rate'])})  "
        f"cache_write={_fmt_tok(u['cache_write_tokens'])}  output={_fmt_tok(u['output_tokens'])}  "
        f"cost={_fmt_cost(u['cost_usd'])}"
    )
    console.print(
        f"  large_cache_misses={u['large_cache_misses']} "
        f"(fresh={_fmt_tok(u['large_cache_miss_tokens'])}, threshold>={eff_thr:,})"
    )
    if bd["subagents"]:
        st = Table(title="subagents breakdown")
        st.add_column("scope")
        st.add_column("kind")
        st.add_column("msgs", justify="right")
        st.add_column("input", justify="right")
        st.add_column("fresh", justify="right")
        st.add_column("cache%", justify="right")
        st.add_column("output", justify="right")
        st.add_column("misses", justify="right")
        st.add_column("cost", justify="right")
        mu = bd["main_usage"]
        st.add_row(
            "main", "main", "-", _fmt_tok(mu["input_tokens"]), _fmt_tok(mu["fresh_input_tokens"]),
            _fmt_pct(mu["cache_hit_rate"]), _fmt_tok(mu["output_tokens"]),
            str(mu["large_cache_misses"]), _fmt_cost(mu["cost_usd"]),
        )
        for sa in bd["subagents"]:
            su = sa["usage"]
            st.add_row(
                rich_escape(str(sa["id"])[-28:]), str(sa["kind"]), str(sa["msg_count"]),
                _fmt_tok(su["input_tokens"]), _fmt_tok(su["fresh_input_tokens"]),
                _fmt_pct(su["cache_hit_rate"]), _fmt_tok(su["output_tokens"]),
                str(su["large_cache_misses"]), _fmt_cost(su["cost_usd"]),
            )
        console.print(st)
    if bd["cache_miss_events"]:
        mt = Table(title=f"large cache miss events ({len(bd['cache_miss_events'])})")
        mt.add_column("msg_id", justify="right")
        mt.add_column("ts", style="dim")
        mt.add_column("reason")
        mt.add_column("scope")
        mt.add_column("input", justify="right")
        mt.add_column("fresh", justify="right")
        mt.add_column("cache%", justify="right")
        mt.add_column("prev_cache", justify="right")
        for ev in bd["cache_miss_events"][:20]:
            mt.add_row(
                str(ev["msg_id"]), (ev["ts"] or "")[:19], ev["reason"],
                ev["subagent_id"] or ("subagent" if ev["subagent"] else "main"),
                _fmt_tok(ev["input_tokens"]), _fmt_tok(ev["fresh_input_tokens"]),
                _fmt_pct(ev["cache_hit_rate"]), _fmt_tok(ev["prev_cache_read_tokens"]),
            )
        console.print(mt)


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
    web: Optional[bool] = typer.Option(
        None, "--web/--no-web",
        help="enable or disable the embedded Web UI at / (overrides config.toml and SESSIONDEX_WEB)",
    ),
    no_scan: bool = typer.Option(False, "--no-scan", help="disable background scanning"),
    detach: bool = typer.Option(False, "--detach", "-d", help="run in the background as a local daemon"),
) -> None:
    """Run the local HTTP (+Web UI +MCP) search service."""
    import uvicorn

    from .api import create_app

    cfg = load_config()
    eff_host = host or cfg.host
    eff_port = port if port is not None else cfg.port
    eff_web = cfg.web_enabled if web is None else bool(web)
    eff_interval = 0 if no_scan else cfg.scan_interval
    eff_cfg = dataclasses.replace(
        cfg,
        host=eff_host,
        port=eff_port,
        web_enabled=eff_web,
        scan_interval=eff_interval,
    )

    if detach:
        try:
            info = daemon.spawn_detached(
                eff_cfg,
                host=eff_host,
                port=eff_port,
                web_enabled=eff_web,
                no_scan=no_scan,
            )
        except RuntimeError as exc:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
            raise typer.Exit(1) from None
        web_note = "Web UI + REST + MCP" if info["web_enabled"] else "REST + MCP (Web UI disabled)"
        console.print(
            f"[green]sessiondex server running[/green] ({web_note}) at {rich_escape(info['url'])}"
            f"  pid={info['pid']}  log={rich_escape(info['log_path'])}"
        )
        return

    url = daemon.server_url(eff_host, eff_port)
    if eff_web:
        err.print(f"[green]sessiondex Web UI[/green] -> {rich_escape(url)}  (REST: /api, MCP: /mcp)")
    else:
        err.print(
            f"[yellow]sessiondex API/MCP[/yellow] -> {rich_escape(url)}api/health"
            "  (Web UI disabled; enable via config.toml [web] enabled = true or --web)"
        )
    daemon.write_server_state(eff_cfg, host=eff_host, port=eff_port, web_enabled=eff_web)
    try:
        uvicorn.run(
            create_app(eff_cfg, start_background_scan=not no_scan),
            host=eff_host,
            port=eff_port,
            log_level="info",
        )
    finally:
        daemon.clear_server_state(eff_cfg, pid=os.getpid())


@app.command()
def web(
    host: Optional[str] = typer.Option(None, "--host"),
    port: Optional[int] = typer.Option(None, "--port"),
    detach: bool = typer.Option(False, "--detach", "-d", help="start in the background and return immediately"),
    open_browser: bool = typer.Option(False, "--open", "-o", help="open the Web UI in your default browser"),
    no_scan: bool = typer.Option(False, "--no-scan", help="disable background scanning"),
    force: bool = typer.Option(False, "--force", help="host Web UI even if [web] enabled = false in config.toml"),
) -> None:
    """Start (or connect to) the local Web UI for human session search and browsing."""
    cfg = load_config()
    if not cfg.web_enabled and not force:
        cfg_loc = cfg.config_path or default_config_path()
        err.print(
            "[yellow]Web UI hosting is disabled in configuration[/yellow]"
            f" ({rich_escape(str(cfg_loc))} or SESSIONDEX_WEB=0).\n"
            "Set `[web] enabled = true` in config.toml, unset SESSIONDEX_WEB, or pass `--force`."
        )
        raise typer.Exit(1)

    eff_host = host or cfg.host
    eff_port = port if port is not None else cfg.port
    eff_cfg = dataclasses.replace(cfg, host=eff_host, port=eff_port, web_enabled=True)

    srv = daemon.server_status(eff_cfg, probe=True)
    if srv["running"] and srv["port"] == eff_port and srv["web_enabled"]:
        console.print(f"[green]sessiondex Web UI already running[/green] -> {rich_escape(srv['url'])}")
        if open_browser:
            webbrowser.open(srv["url"])
        return

    if detach:
        try:
            info = daemon.spawn_detached(
                eff_cfg,
                host=eff_host,
                port=eff_port,
                web_enabled=True,
                no_scan=no_scan,
            )
        except RuntimeError as exc:
            err.print(f"[red]{rich_escape(str(exc))}[/red]")
            raise typer.Exit(1) from None
        console.print(
            f"[green]sessiondex Web UI running[/green] -> {rich_escape(info['url'])}"
            f"  pid={info['pid']}"
        )
        if open_browser:
            webbrowser.open(info["url"])
        return

    if open_browser:
        import threading

        url = daemon.server_url(eff_host, eff_port)

        def _open_when_ready() -> None:
            for _ in range(30):
                if daemon.probe_health(eff_host, eff_port, timeout=0.3) is not None:
                    webbrowser.open(url)
                    return
                time.sleep(0.15)

        threading.Thread(target=_open_when_ready, daemon=True).start()

    serve(host=eff_host, port=eff_port, web=True, no_scan=no_scan, detach=False)


@app.command()
def stop() -> None:
    """Stop a background server started with `sessiondex serve --detach` or `sessiondex web --detach`."""
    cfg = load_config()
    ok, msg = daemon.stop_server(cfg)
    if ok:
        console.print(f"[green]{rich_escape(msg)}[/green]")
    else:
        err.print(f"[yellow]{rich_escape(msg)}[/yellow]")
        raise typer.Exit(1)


@app.command("config")
def config_cmd(
    init: bool = typer.Option(False, "--init", help="write a starter config.toml"),
    no_web: bool = typer.Option(
        False, "--no-web", help="with --init: write [web] enabled = false (disable local Web UI hosting)"
    ),
    force: bool = typer.Option(False, "--force", help="with --init: overwrite an existing config.toml"),
    show_path: bool = typer.Option(False, "--path", help="print only the config file path"),
    as_json: bool = typer.Option(False, "--json", help="print resolved config as JSON"),
) -> None:
    """Inspect or initialize the sessiondex TOML configuration file."""
    target = default_config_path()
    if show_path:
        sys.stdout.write(str(target) + "\n")
        return
    if init:
        try:
            written = write_default_config(target, web_enabled=not no_web, overwrite=force)
        except FileExistsError as exc:
            err.print(f"[yellow]{rich_escape(str(exc))}[/yellow] (pass --force to overwrite)")
            raise typer.Exit(1) from None
        console.print(
            f"[green]wrote[/green] {rich_escape(str(written))}"
            f" (web.enabled={'false' if no_web else 'true'})"
        )
        return

    cfg = load_config()
    payload = {
        "config_path": str(target),
        "config_exists": target.is_file(),
        "server": {
            "host": cfg.host,
            "port": cfg.port,
            "scan_interval": cfg.scan_interval,
            "token_set": bool(cfg.token),
        },
        "web": {
            "enabled": cfg.web_enabled,
        },
        "index": {
            "cache_dir": str(cfg.cache_dir),
            "path": str(cfg.index_path),
        },
        "providers": {k: str(v) for k, v in cfg.providers.items()},
    }
    if as_json:
        _print_json(payload)
        return
    exists_tag = "[green]loaded[/green]" if target.is_file() else "[dim]not created (run `sessiondex config --init`)[/dim]"
    console.print(f"config file: {rich_escape(str(target))} ({exists_tag})")
    console.print(
        f"server: host={rich_escape(cfg.host)}  port={cfg.port}"
        f"  scan_interval={cfg.scan_interval}s  token={'set' if cfg.token else 'none'}"
    )
    console.print(f"web UI: {'[green]enabled[/green]' if cfg.web_enabled else '[yellow]disabled[/yellow]'}")
    console.print(f"index:  {rich_escape(str(cfg.index_path))}")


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
