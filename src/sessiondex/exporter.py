"""Standardized session extraction, content projection, and multi-format export.

Replaces ad-hoc dump scripts by letting callers (CLI, REST, MCP, or Python)
choose:

1. **Which messages** — by role, subagent scope, tool name, timestamp window,
   grep pattern (+ surrounding context), ``around_message_id`` (+ context),
   0-based ``start``/``end`` index slice, ``tail`` (last N), or ``offset``/``limit``.
2. **Which parts** — via presets (``dialogue``, ``compact``, ``standard``,
   ``full``, ``tools_only``, ``all``) or composable part names
   (``text``, ``thinking``, ``tools``, ``tool_inputs``, ``tool_outputs``,
   ``tool_previews``, ``raw``) with optional ``+``/``-`` modifiers, per-part
   character caps, and optional reminder/boilerplate stripping.
3. **Which format** — ``markdown``, ``text``, ``json``, ``jsonl``, ``html``,
   or ``outline`` (a compact table of contents with message index ranges).
4. **Where it goes** — inline string or written directly to a file with a
   compact manifest (so agents never blow up their context window).
"""
from __future__ import annotations

import collections
import datetime as _dt
import html as _html
import json
import re
from pathlib import Path
from typing import Any

from . import model as model_mod
from .config import Config
from .index import Index, message_key, usage_summary_dict
from .model import MessageRecord, SessionMeta
from .provider import provider_for


def _fmt_tok(n: int) -> str:
    n = int(n or 0)
    if n >= 1_000_000:
        return f"{n / 1_000_000:.2f}M"
    if n >= 10_000:
        return f"{n / 1_000:.1f}k"
    if n >= 1_000:
        return f"{n / 1_000:.2f}k"
    return str(n)


def _fmt_usage_line(u: dict[str, Any] | None) -> str:
    if not u or not u.get("has_usage", bool(u.get("total_tokens") or u.get("cost_usd"))):
        return ""
    bits: list[str] = []
    inp = int(u.get("input_tokens") or 0)
    fresh = int(u.get("fresh_input_tokens") or 0)
    c_read = int(u.get("cache_read_tokens") or 0)
    c_write = int(u.get("cache_write_tokens") or 0)
    out = int(u.get("output_tokens") or 0)
    if inp:
        hit = u.get("cache_hit_rate")
        hit_s = f", {hit * 100:.1f}% cache" if hit is not None else ""
        cw_s = f", {_fmt_tok(c_write)} cwrite" if c_write else ""
        bits.append(f"in {_fmt_tok(inp)} (fresh {_fmt_tok(fresh)}, cached {_fmt_tok(c_read)}{cw_s}{hit_s})")
    if out:
        bits.append(f"out {_fmt_tok(out)}")
    misses = int(u.get("large_cache_misses") or 0)
    if misses:
        m_tok = int(u.get("large_cache_miss_tokens") or 0)
        bits.append(f"large cache misses: {misses} ({_fmt_tok(m_tok)} fresh)")
    cost = u.get("cost_usd")
    if cost is not None and float(cost) > 0:
        bits.append(f"${float(cost):.4f}")
    return " · ".join(bits)

ALL_PARTS: tuple[str, ...] = (
    "text",
    "thinking",
    "tools",
    "tool_inputs",
    "tool_outputs",
    "tool_previews",
    "raw",
)

PART_PRESETS: dict[str, tuple[str, ...]] = {
    "dialogue": ("text",),
    "chat": ("text",),
    "clean": ("text",),
    "text_only": ("text",),
    "compact": ("text", "tools"),
    "standard": ("text", "thinking", "tools", "tool_previews"),
    "full": ("text", "thinking", "tools", "tool_inputs", "tool_outputs"),
    "tools_only": ("tools", "tool_inputs", "tool_outputs"),
    "tools-only": ("tools", "tool_inputs", "tool_outputs"),
    "commands": ("tools", "tool_inputs", "tool_outputs"),
    "all": ("text", "thinking", "tools", "tool_inputs", "tool_outputs", "raw"),
}

_PART_ALIASES: dict[str, str] = {
    "text": "text",
    "body": "text",
    "content": "text",
    "thinking": "thinking",
    "reasoning": "thinking",
    "think": "thinking",
    "tools": "tools",
    "tool": "tools",
    "tool_calls": "tools",
    "tool_inputs": "tool_inputs",
    "tool_input": "tool_inputs",
    "inputs": "tool_inputs",
    "args": "tool_inputs",
    "tool_outputs": "tool_outputs",
    "tool_output": "tool_outputs",
    "outputs": "tool_outputs",
    "results": "tool_outputs",
    "tool_previews": "tool_previews",
    "tool_preview": "tool_previews",
    "previews": "tool_previews",
    "raw": "raw",
}

FORMAT_ALIASES: dict[str, str] = {
    "markdown": "markdown",
    "md": "markdown",
    "text": "text",
    "txt": "text",
    "plain": "text",
    "json": "json",
    "jsonl": "jsonl",
    "ndjson": "jsonl",
    "html": "html",
    "htm": "html",
    "outline": "outline",
    "toc": "outline",
    "summary": "outline",
}
# Parts presets also accepted as a `format` shorthand (see export_session)
_PRESET_FORMATS = ("dialogue", "compact", "standard", "full", "tools_only")

FORMAT_MIME: dict[str, str] = {
    "markdown": "text/markdown; charset=utf-8",
    "text": "text/plain; charset=utf-8",
    "json": "application/json; charset=utf-8",
    "jsonl": "application/x-ndjson; charset=utf-8",
    "html": "text/html; charset=utf-8",
    "outline": "text/markdown; charset=utf-8",
}

FORMAT_EXT: dict[str, str] = {
    "markdown": ".md",
    "text": ".txt",
    "json": ".json",
    "jsonl": ".jsonl",
    "html": ".html",
    "outline": ".md",
}

_EXT_TO_FORMAT: dict[str, str] = {
    ".md": "markdown",
    ".markdown": "markdown",
    ".txt": "text",
    ".log": "text",
    ".json": "json",
    ".jsonl": "jsonl",
    ".ndjson": "jsonl",
    ".html": "html",
    ".htm": "html",
}

# Patterns stripped when strip_reminders=True
_REMINDER_PATTERNS = (
    re.compile(r"<system-reminder>.*?</system-reminder>", re.S | re.I),
    re.compile(r"<SYSTEM_MESSAGE>.*?</SYSTEM_MESSAGE>", re.S),
    re.compile(r"<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>", re.S),
    # Kimi Code prepends UserPromptSubmit hook output to the real prompt
    re.compile(r'<hook_result\b[^>]*>.*?</hook_result>\s*', re.S),
    re.compile(r"<task-notification>.*?</task-notification>", re.S | re.I),
    re.compile(r"<local-command-caveat>.*?</local-command-caveat>", re.S | re.I),
    re.compile(r"<command-name>.*?</command-name>", re.S | re.I),
    re.compile(r"<command-message>.*?</command-message>", re.S | re.I),
    re.compile(r"<command-args>.*?</command-args>", re.S | re.I),
    re.compile(r"<local-command-stdout>.*?</local-command-stdout>", re.S | re.I),
    re.compile(r"<bash-input>.*?</bash-input>", re.S | re.I),
    re.compile(r"<bash-stdout>.*?</bash-stdout>", re.S | re.I),
    re.compile(r"<bash-stderr>.*?</bash-stderr>", re.S | re.I),
    re.compile(
        r"The following is a <SYSTEM_MESSAGE> not actually sent by the user\.[^\n]*\n*",
        re.I,
    ),
    re.compile(
        r"^The following skills are available for use with the Skill tool:\s*\n(?:\s*-\s+[^\n]+\n?)+",
        re.M,
    ),
)
# Harness-injected standalone system-context messages stored with role="user"
# (e.g., ZCode / Claude Code session bootstrap, hook injections, Copilot terminal notices).
_INJECTED_USER_PREFIXES = (
    "# Environment\nYou have been invoked in the following environment:",
    "# Environment update\n",
    "You are powered by the model named ",
    "Available agent types for the Agent tool:",
    "The following skills are available for use with the Skill tool:",
    "Codebase and user instructions are shown below.",
    "As you answer the user's questions, you can use the following context:",
    "Today's date is ",
    "The user hasn't heard from you in a while.",
    "The TodoWrite tool hasn't been used recently.",
    "Skill tool loaded instructions for this request.",
    "Current runtime context. This snapshot supersedes ",
    "Time sampled while preparing turn ",
)
_INJECTED_HOOK_RE = re.compile(
    r"^(?:"
    r"[A-Za-z0-9_:-]+ hook additional context:"
    r"|\[Terminal\s+[0-9a-fA-F-]+\s+notification:"
    r"|\[(rank\d+|op:\w+|transformers)\][:\]]"
    r")"
)
_MULTI_BLANK = re.compile(r"\n{3,}")


def parse_parts(
    spec: str | list[str] | tuple[str, ...] | None,
    *,
    default: str = "compact",
) -> tuple[str, ...]:
    """Resolve a part preset or comma-separated part list into canonical
    ordered part names.

    Supports presets (``dialogue``, ``compact``, ``standard``, ``full``,
    ``tools_only``, ``all``), individual part names (``text``, ``thinking``,
    ``tools``, ``tool_inputs``, ``tool_outputs``, ``tool_previews``, ``raw``),
    and ``+``/``-`` modifiers (e.g. ``standard,-thinking`` or ``compact,+tool_outputs``).
    """
    tokens: list[str] = []
    if spec is None:
        tokens = [default]
    elif isinstance(spec, str):
        tokens = [t.strip() for t in spec.split(",") if t.strip()]
    else:
        for item in spec:
            tokens.extend(t.strip() for t in str(item).split(",") if t.strip())
    if not tokens:
        tokens = [default]

    selected: set[str] = set()
    # If the user starts with `-part` or `+part`, seed from the default preset.
    if tokens[0].startswith(("+", "-")):
        selected.update(PART_PRESETS[default])

    for raw in tokens:
        op = "add"
        key = raw.lower()
        if key.startswith("-"):
            op = "remove"
            key = key[1:].strip()
        elif key.startswith("+"):
            op = "add"
            key = key[1:].strip()

        if key in PART_PRESETS:
            targets = set(PART_PRESETS[key])
        elif key in _PART_ALIASES:
            targets = {_PART_ALIASES[key]}
        else:
            valid = ", ".join(list(ALL_PARTS) + ["dialogue", "compact", "standard", "full", "tools_only", "all"])
            raise ValueError(f"invalid part {raw!r}; expected one of: {valid}")

        if op == "remove":
            selected -= targets
        else:
            selected |= targets

    if not selected:
        raise ValueError("at least one content part must be selected")

    # tool_inputs / tool_outputs / tool_previews imply tool headers
    if selected & {"tool_inputs", "tool_outputs", "tool_previews"}:
        selected.add("tools")
    # full tool_outputs supersedes redundant 500-char tool_previews
    if "tool_outputs" in selected:
        selected.discard("tool_previews")

    return tuple(p for p in ALL_PARTS if p in selected)


def normalize_format(fmt: str | None, output_path: str | Path | None = None) -> str:
    """Resolve format alias or infer from *output_path* when ``auto``/None."""
    key = (fmt or "auto").strip().lower()
    if key == "auto":
        if output_path is not None:
            ext = Path(output_path).suffix.lower()
            return _EXT_TO_FORMAT.get(ext, "markdown")
        return "markdown"
    resolved = FORMAT_ALIASES.get(key)
    if resolved is None:
        valid = "markdown (md), text (txt), json, jsonl, html, outline"
        raise ValueError(f"invalid format {fmt!r}; expected one of: {valid}")
    return resolved


def strip_system_reminders(text: str) -> str:
    """Remove injected system reminders, hook notices, and skill/env boilerplate."""
    if not text:
        return ""
    stripped = text.lstrip()
    if stripped.startswith(_INJECTED_USER_PREFIXES) or _INJECTED_HOOK_RE.match(stripped):
        return ""
    cleaned = text
    for rx in _REMINDER_PATTERNS:
        cleaned = rx.sub("", cleaned)
    cleaned = _MULTI_BLANK.sub("\n\n", cleaned)
    return cleaned.strip()


def _clip(text: str, max_chars: int | None) -> tuple[str, bool]:
    if not text or not max_chars or max_chars <= 0 or len(text) <= max_chars:
        return text, False
    return text[:max_chars] + f"\n… [truncated {len(text) - max_chars} chars]", True


# Message/turn-header patterns of the line-oriented renderers, used to cut an
# inline render between messages (or turns) rather than mid-message.
_MSG_HEADER = {
    "markdown": re.compile(r"^## \[#(\d+)\] (?:User|Assistant)(?: · |$)"),
    "text": re.compile(r"^\[#(\d+)\] (?:USER|ASSISTANT)(?: \(|$)"),
    "outline": re.compile(r"^### Turn \d+ \[#(\d+)(?:\.\.#\d+)?\]"),
}
_FENCE_LINE = re.compile(r"^ {0,3}(`{3,}|~{3,})")
_NOTE_ROOM = 700  # chars reserved for the truncation note appended by callers


def _scan_headers(content: str, fmt: str) -> list[tuple[int, int]]:
    """Find ``(char_offset, canonical_index)`` for real rendered headers.

    Skips lines inside Markdown fenced code blocks and enforces strictly
    increasing canonical indices so quoted ``## [#55] Assistant`` headers
    embedded inside a message body cannot be mistaken for message boundaries.
    """
    rx = _MSG_HEADER.get(fmt)
    if rx is None:
        return []
    out: list[tuple[int, int]] = []
    pos = 0
    fence_char = ""
    fence_len = 0
    last_idx = -1
    track_fences = fmt == "markdown"
    for line in content.splitlines(keepends=True):
        stripped_nl = line.rstrip("\r\n")
        if track_fences:
            fm = _FENCE_LINE.match(stripped_nl)
            if fm:
                marker = fm.group(1)
                if not fence_char:
                    fence_char, fence_len = marker[0], len(marker)
                elif marker[0] == fence_char and len(marker) >= fence_len and not stripped_nl[fm.end() :].strip():
                    fence_char, fence_len = "", 0
                pos += len(line)
                continue
        if not fence_char:
            m = rx.match(stripped_nl)
            if m:
                idx = int(m.group(1))
                if idx > last_idx:
                    out.append((pos, idx))
                    last_idx = idx
        pos += len(line)
    return out


def truncate_inline(
    content: str, fmt: str, max_chars: int | None
) -> tuple[str, dict[str, Any] | None]:
    """Cut *content* to roughly *max_chars* at a message/turn boundary.

    Returns ``(content, info)`` with ``info`` None when nothing was cut.
    Otherwise ``info`` carries:
    - ``next_start``: canonical index of the first unshown message/turn (or None)
    - ``boundary``: True when cut cleanly between messages/lines, False on a hard cut
    - ``oversized_index``: canonical index of a single message/line that alone
      exceeded the budget (so callers never get stuck looping on ``start=<same>``)
    """
    if not max_chars or max_chars <= 0 or len(content) <= max_chars:
        return content, None
    budget = max(1, max_chars - _NOTE_ROOM)
    cut_at: int | None = None
    next_start: int | None = None
    boundary = False
    oversized_index: int | None = None

    if fmt in _MSG_HEADER:
        headers = _scan_headers(content, fmt)
        before = [h for h in headers if h[0] < budget]
        after = [h for h in headers if h[0] >= budget]
        if len(before) >= 2:
            # Cut before the last header inside budget -> at least one full
            # message/turn is preserved and next_start strictly advances.
            cut_at, next_start = before[-1]
            boundary = True
        elif len(before) == 1:
            # A single message/turn starts before budget and exceeds the whole
            # budget on its own: show its head instead of 0 messages + loop.
            cut_at = budget
            oversized_index = before[0][1]
            next_start = after[0][1] if after else None
        elif after:
            cut_at = budget
            next_start = after[0][1]
    elif fmt == "jsonl":
        pos = 0
        lines = content.splitlines(keepends=True)
        line_idx = 0
        for line in lines:
            if pos + len(line) > budget:
                break
            pos += len(line)
            line_idx += 1
        if pos > 0:
            cut_at = pos
            boundary = True
            try:
                next_start = json.loads(lines[line_idx])["index"]
            except Exception:  # noqa: BLE001 - best effort
                next_start = None
        else:
            cut_at = budget
            try:
                oversized_index = json.loads(lines[0]).get("index")
            except Exception:  # noqa: BLE001 - best effort
                oversized_index = None
            if len(lines) > 1:
                try:
                    next_start = json.loads(lines[1]).get("index")
                except Exception:  # noqa: BLE001 - best effort
                    next_start = None

    if cut_at is None:
        cut_at = budget
    head = content[:cut_at].rstrip()
    return head, {
        "next_start": next_start,
        "boundary": boundary,
        "oversized_index": oversized_index,
        "cap": int(max_chars),
        "total_chars": len(content),
        "shown_chars": len(head),
    }


def _iso(ms: int | None) -> str | None:
    if not ms:
        return None
    return (
        _dt.datetime.fromtimestamp(ms / 1000, tz=_dt.timezone.utc)
        .astimezone()
        .isoformat(timespec="seconds")
    )


def _meta_from_row(row: dict[str, Any]) -> SessionMeta:
    import orjson

    return SessionMeta(
        agent=row["agent"],
        session_id=row["session_id"],
        title=row.get("title") or "",
        cwd=row.get("cwd") or "",
        file_path=row.get("file_path") or "",
        subagent=bool(row.get("subagent")),
        sources=orjson.loads(row.get("sources") or "[]"),
    )


def _compile_grep(pattern: str) -> re.Pattern[str]:
    try:
        return re.compile(pattern, re.IGNORECASE)
    except re.error:
        return re.compile(re.escape(pattern), re.IGNORECASE)


def _record_matches_grep(rec: MessageRecord, rx: re.Pattern[str]) -> bool:
    if rec.text and rx.search(rec.text):
        return True
    if rec.reasoning and rx.search(rec.reasoning):
        return True
    for t in rec.tools:
        if t.name and rx.search(t.name):
            return True
        if t.input_summary and rx.search(t.input_summary):
            return True
        if t.output and rx.search(t.output):
            return True
        if t.input is not None:
            raw_in = t.input if isinstance(t.input, str) else json.dumps(
                t.input, ensure_ascii=False, default=str
            )
            if rx.search(raw_in):
                return True
    return False


def _project_message(
    index: int,
    msg_id: int | None,
    rec: MessageRecord,
    raw: dict[str, Any] | None,
    parts: tuple[str, ...],
    *,
    strip_reminders: bool = False,
    max_text_chars: int | None = None,
    max_thinking_chars: int | None = None,
    max_tool_output_chars: int | None = None,
    include_usage: bool = True,
) -> tuple[dict[str, Any], bool]:
    """Build a projected message dict containing only requested *parts*.

    Returns ``(item_dict, has_content)`` where ``has_content`` is False when
    every requested content part is empty (e.g. a tool-only assistant step
    projected with ``parts=("text",)``).
    """
    pset = set(parts)
    item: dict[str, Any] = {
        "index": index,
        "msg_id": msg_id,
        "role": rec.role,
        "ts": _iso(rec.ts_ms),
        "ts_ms": rec.ts_ms,
        "model": rec.model,
        "subagent": rec.subagent,
        "locator": rec.locator,
    }
    if rec.subagent_id:
        item["subagent_id"] = rec.subagent_id
    if include_usage and rec.usage is not None and rec.usage.has_data():
        u_dict = rec.usage.to_dict()
        if model_mod.is_large_cache_miss(
            rec.usage.input_tokens,
            rec.usage.fresh_input_tokens,
            rec.usage.cache_read_tokens,
        ):
            u_dict["large_cache_miss"] = True
        item["usage"] = u_dict
    has_content = False

    if "text" in pset:
        txt = strip_system_reminders(rec.text) if strip_reminders else rec.text
        txt, _ = _clip(txt, max_text_chars)
        item["text"] = txt
        if txt.strip():
            has_content = True

    if "thinking" in pset:
        thk = rec.reasoning
        thk, _ = _clip(thk, max_thinking_chars)
        item["thinking"] = thk
        if thk.strip():
            has_content = True

    if "tools" in pset:
        projected_tools: list[dict[str, Any]] = []
        for t in rec.tools:
            td: dict[str, Any] = {
                "name": t.name,
                "input_summary": t.input_summary,
            }
            if t.call_id:
                td["call_id"] = t.call_id
            if t.is_error:
                td["is_error"] = True
            if "tool_inputs" in pset and t.input is not None:
                td["input"] = t.input
            if "tool_outputs" in pset:
                out_text = t.output or t.result_preview
                out_text, trunc = _clip(out_text, max_tool_output_chars)
                if out_text:
                    td["output"] = out_text
                if trunc:
                    td["output_truncated"] = True
            elif "tool_previews" in pset and t.result_preview:
                prev, _ = _clip(t.result_preview, max_tool_output_chars)
                td["result_preview"] = prev
            projected_tools.append(td)
        item["tools"] = projected_tools
        if projected_tools:
            has_content = True
        if rec.tool_results and ("tool_outputs" in pset or "tool_previews" in pset):
            item["tool_results"] = rec.tool_results
            has_content = True

    if "raw" in pset:
        item["raw"] = raw or {}
        has_content = True

    return item, has_content


def extract_session(
    idx: Index,
    agent: str | None,
    session_id: str,
    *,
    parts: str | list[str] | tuple[str, ...] | None = None,
    role: str | None = None,
    subagent: bool | None = None,
    tools: list[str] | None = None,
    ts_from: int | None = None,
    ts_to: int | None = None,
    grep: str | None = None,
    around_message_id: int | None = None,
    context: int = 0,
    start: int | None = None,
    end: int | None = None,
    tail: int | None = None,
    offset: int = 0,
    limit: int | None = None,
    max_text_chars: int | None = None,
    max_thinking_chars: int | None = None,
    max_tool_output_chars: int | None = None,
    strip_reminders: bool = False,
    skip_empty: bool | None = None,
    include_usage: bool = True,
    cfg: Config | None = None,
) -> dict[str, Any] | None:
    """Extract and project messages from a session's original storage.

    ``include_usage=False`` drops per-message and session telemetry (usage
    dicts, subagent breakdown, cache-miss events) — for readers that want
    the transcript, not the bill."""
    row = idx.resolve_session(agent, session_id)
    if row is None:
        return None

    resolved_agent = str(row["agent"])
    resolved_sid = str(row["session_id"])
    resolved_parts = parse_parts(parts, default="compact")
    need_raw = "raw" in resolved_parts

    target_key: str | None = None
    if around_message_id is not None:
        mrow = idx.get_message(int(around_message_id))
        if (
            mrow is None
            or mrow["agent"] != resolved_agent
            or mrow["session_rowid"] != row["id"]
        ):
            raise ValueError("around_message_id does not belong to this session")
        target_key = str(mrow["msg_key"])

    msg_ids = idx.message_ids_for_session(int(row["id"]))
    provider = provider_for(resolved_agent, cfg=cfg)
    meta = _meta_from_row(row)

    all_records: list[tuple[int, int | None, MessageRecord, dict[str, Any] | None]] = []
    for pos, item in enumerate(provider.iter_messages(meta, include_raw=need_raw)):
        if need_raw:
            rec, raw = item  # type: ignore[misc]
        else:
            rec, raw = item, None  # type: ignore[assignment]
        mid = msg_ids.get(message_key(rec))
        all_records.append((pos, mid, rec, raw))

    total_all = len(all_records)
    candidates = all_records

    # 1. Context window around a matched message id
    if target_key is not None:
        center = next(
            (
                i
                for i, (_pos, _mid, rec, _raw) in enumerate(candidates)
                if message_key(rec) == target_key
            ),
            None,
        )
        if center is not None:
            ctx = max(0, int(context))
            lo = max(0, center - ctx)
            hi = min(len(candidates), center + ctx + 1)
            candidates = candidates[lo:hi]
            offset = 0
            limit = None
            tail = None

    # 2. Index slice [start:end] using canonical 0-based session positions
    if start is not None or end is not None:
        s_idx = int(start) if start is not None else 0
        e_idx = int(end) if end is not None else total_all
        if s_idx < 0:
            s_idx = max(0, total_all + s_idx)
        if e_idx < 0:
            e_idx = max(0, total_all + e_idx)
        candidates = [c for c in candidates if s_idx <= c[0] < e_idx]

    # 3. Attribute filters (role, subagent, tool names, timestamps)
    want_role = (role or "").strip().lower() or None
    want_tools = {t.strip().lower() for t in (tools or []) if t.strip()}
    if want_role or subagent is not None or want_tools or ts_from is not None or ts_to is not None:
        filtered = []
        for entry in candidates:
            _pos, _mid, rec, _raw = entry
            if want_role and rec.role != want_role:
                continue
            if subagent is not None and bool(rec.subagent) != bool(subagent):
                continue
            if want_tools and not any(t.name.lower() in want_tools for t in rec.tools):
                continue
            if ts_from is not None and rec.ts_ms < ts_from:
                continue
            if ts_to is not None and rec.ts_ms > ts_to:
                continue
            filtered.append(entry)
        candidates = filtered

    # 4. In-session grep (with optional +-context merging)
    if grep and grep.strip():
        rx = _compile_grep(grep.strip())
        hit_positions = [
            i for i, (_pos, _mid, rec, _raw) in enumerate(candidates)
            if _record_matches_grep(rec, rx)
        ]
        ctx = max(0, int(context)) if around_message_id is None else 0
        keep_indices: set[int] = set()
        for hi in hit_positions:
            for k in range(max(0, hi - ctx), min(len(candidates), hi + ctx + 1)):
                keep_indices.add(k)
        candidates = [candidates[i] for i in sorted(keep_indices)]

    # 5. Project requested parts + optionally skip empty carrier/tool-only stubs
    eff_skip_empty = (not need_raw) if skip_empty is None else bool(skip_empty)
    projected: list[dict[str, Any]] = []
    for pos, mid, rec, raw in candidates:
        item, has_content = _project_message(
            pos,
            mid,
            rec,
            raw,
            resolved_parts,
            strip_reminders=strip_reminders,
            max_text_chars=max_text_chars,
            max_thinking_chars=max_thinking_chars,
            max_tool_output_chars=max_tool_output_chars,
            include_usage=include_usage,
        )
        if eff_skip_empty and not has_content:
            continue
        projected.append(item)

    matched_count = len(projected)

    # 6. Tail or offset/limit pagination
    if tail is not None and int(tail) > 0:
        n = int(tail)
        effective_offset = max(0, matched_count - n)
        sliced = projected[-n:]
    else:
        effective_offset = max(0, int(offset))
        if limit is not None:
            sliced = projected[effective_offset : effective_offset + max(0, int(limit))]
        else:
            sliced = projected[effective_offset:]

    models = [m for m in str(row.get("models") or "").split(",") if m]
    thr = cfg.cache_miss_threshold if cfg is not None else None
    stats = (
        idx.session_usage_breakdown(int(row["id"]), cache_miss_threshold=thr)
        if include_usage
        else None
    )
    return {
        "agent": resolved_agent,
        "session_id": resolved_sid,
        "session": {
            "title": row.get("title") or "",
            "cwd": row.get("cwd") or "",
            "subagent": bool(row.get("subagent")),
            "parent_session_id": row.get("parent_session_id") or "",
            "first_ts": _iso(row.get("first_ts") or 0),
            "last_ts": _iso(row.get("last_ts") or 0),
            "msg_count": row.get("msg_count") or total_all,
            "models": models,
            "usage": (stats or {}).get("usage"),
            "stats": stats,
        },
        "parts": list(resolved_parts),
        "total": total_all,
        "matched": matched_count,
        "returned": len(sliced),
        "offset": effective_offset,
        "messages": sliced,
    }


# -- Outline builder ----------------------------------------------------------


def build_outline(
    idx: Index,
    agent: str | None,
    session_id: str,
    *,
    strip_reminders: bool = True,
    preview_chars: int = 160,
    include_usage: bool = True,
    cfg: Config | None = None,
) -> dict[str, Any] | None:
    """Build a compact structural table of contents for a session.

    Groups messages into turns (each user turn + following assistant steps)
    with canonical 0-based ``[start_index, end_index]`` bounds so an agent can
    inspect a large session in ~1-3 KB and then export only the turns it needs.
    """
    row = idx.resolve_session(agent, session_id)
    if row is None:
        return None
    resolved_agent = str(row["agent"])
    resolved_sid = str(row["session_id"])
    msg_ids = idx.message_ids_for_session(int(row["id"]))
    provider = provider_for(resolved_agent, cfg=cfg)
    meta = _meta_from_row(row)
    thr = cfg.cache_miss_threshold if cfg is not None else model_mod.LARGE_CACHE_MISS_TOKENS

    tool_counts: collections.Counter[str] = collections.Counter()
    role_counts: collections.Counter[str] = collections.Counter()
    models_seen: list[str] = []
    subagent_msgs = 0
    turns: list[dict[str, Any]] = []
    cur_turn: dict[str, Any] | None = None
    total = 0

    def _new_turn_usage() -> dict[str, Any]:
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

    def _add_turn_usage(acc: dict[str, Any], rec: MessageRecord) -> None:
        u = rec.usage
        if u is None or not u.has_data():
            return
        acc["input_tokens"] += u.input_tokens
        acc["fresh_input_tokens"] += u.fresh_input_tokens
        acc["cache_read_tokens"] += u.cache_read_tokens
        acc["cache_write_tokens"] += u.cache_write_tokens
        acc["output_tokens"] += u.output_tokens
        acc["reasoning_tokens"] += u.reasoning_tokens
        if u.cost_usd is not None and u.cost_usd > 0:
            acc["cost_usd"] += u.cost_usd
            acc["has_cost"] = True
        if model_mod.is_large_cache_miss(
            u.input_tokens, u.fresh_input_tokens, u.cache_read_tokens, threshold=thr
        ):
            acc["large_cache_misses"] += 1
            acc["large_cache_miss_tokens"] += u.fresh_input_tokens

    def _one_line(s: str) -> str:
        s = strip_system_reminders(s) if strip_reminders else s
        s = " ".join(s.split())
        if len(s) > preview_chars:
            return s[:preview_chars] + "…"
        return s

    for pos, rec in enumerate(provider.iter_messages(meta, include_raw=False)):
        total += 1
        role_counts[rec.role] += 1
        if rec.subagent:
            subagent_msgs += 1
        if rec.model and rec.model not in models_seen:
            models_seen.append(rec.model)
        for t in rec.tools:
            if t.name:
                tool_counts[t.name] += 1

        mid = msg_ids.get(message_key(rec))
        clean_text = strip_system_reminders(rec.text) if strip_reminders else rec.text
        is_user_prompt = rec.role == "user" and bool(clean_text.strip())

        if is_user_prompt:
            cur_turn = {
                "turn": len(turns) + 1,
                "start_index": pos,
                "end_index": pos,
                "msg_id": mid,
                "ts": _iso(rec.ts_ms),
                "subagent": rec.subagent,
                "user_preview": _one_line(rec.text),
                "assistant_steps": 0,
                "tools": collections.Counter(),
                "reply_preview": "",
                "_usage": _new_turn_usage(),
            }
            turns.append(cur_turn)
        elif rec.role == "user":
            if cur_turn is not None:
                cur_turn["end_index"] = pos
        else:
            if cur_turn is None:
                cur_turn = {
                    "turn": len(turns) + 1,
                    "start_index": pos,
                    "end_index": pos,
                    "msg_id": mid,
                    "ts": _iso(rec.ts_ms),
                    "subagent": rec.subagent,
                    "user_preview": "(no preceding user prompt)",
                    "assistant_steps": 0,
                    "tools": collections.Counter(),
                    "reply_preview": "",
                    "_usage": _new_turn_usage(),
                }
                turns.append(cur_turn)
            cur_turn["end_index"] = pos
            if rec.role == "assistant":
                cur_turn["assistant_steps"] += 1
                if include_usage:
                    _add_turn_usage(cur_turn["_usage"], rec)
                for t in rec.tools:
                    if t.name:
                        cur_turn["tools"][t.name] += 1
                if clean_text.strip():
                    cur_turn["reply_preview"] = _one_line(rec.text)

    for turn in turns:
        turn["tools"] = dict(turn["tools"].most_common())
        u_acc = turn.pop("_usage")
        turn["usage"] = usage_summary_dict(
            input_tokens=u_acc["input_tokens"],
            fresh_input_tokens=u_acc["fresh_input_tokens"],
            cache_read_tokens=u_acc["cache_read_tokens"],
            cache_write_tokens=u_acc["cache_write_tokens"],
            output_tokens=u_acc["output_tokens"],
            reasoning_tokens=u_acc["reasoning_tokens"],
            cost_usd=u_acc["cost_usd"] if u_acc["has_cost"] else None,
            large_cache_misses=u_acc["large_cache_misses"],
            large_cache_miss_tokens=u_acc["large_cache_miss_tokens"],
        ) if include_usage else None

    stats = idx.session_usage_breakdown(int(row["id"]), cache_miss_threshold=thr)
    return {
        "agent": resolved_agent,
        "session_id": resolved_sid,
        "session": {
            "title": row.get("title") or "",
            "cwd": row.get("cwd") or "",
            "subagent": bool(row.get("subagent")),
            "parent_session_id": row.get("parent_session_id") or "",
            "first_ts": _iso(row.get("first_ts") or 0),
            "last_ts": _iso(row.get("last_ts") or 0),
            "models": models_seen or [m for m in str(row.get("models") or "").split(",") if m],
        },
        "total_messages": total,
        "role_counts": dict(role_counts),
        "subagent_messages": subagent_msgs,
        "tool_counts": dict(tool_counts.most_common(30)),
        # Structural child-session roster stays available even without usage
        # telemetry (an agent may want to read a subagent by id).
        "subagents": [
            {"id": sa.get("id"), "kind": sa.get("kind"), "msg_count": sa.get("msg_count", 0)}
            for sa in (stats.get("subagents") or [])
        ],
        "usage": stats.get("usage") if include_usage else None,
        "stats": stats if include_usage else None,
        "turns": turns,
    }


# -- Renderers ----------------------------------------------------------------


def _fence(text: str, lang: str = "") -> str:
    """Wrap *text* in a Markdown code fence that cannot collide with inner backticks."""
    longest = 0
    for m in re.finditer(r"`+", text):
        if len(m.group(0)) > longest:
            longest = len(m.group(0))
    ticks = "`" * max(3, longest + 1)
    body = text.rstrip("\n")
    return f"{ticks}{lang}\n{body}\n{ticks}"


def _yaml_scalar(value: str) -> str:
    return json.dumps(value, ensure_ascii=False)


def render_markdown(data: dict[str, Any]) -> str:
    sess = data["session"]
    u = sess.get("usage") or {}
    stats = sess.get("stats") or {}
    lines: list[str] = [
        "---",
        f"agent: {data['agent']}",
        f"session_id: {data['session_id']}",
        f"title: {_yaml_scalar(sess.get('title') or '')}",
        f"cwd: {_yaml_scalar(sess.get('cwd') or '')}",
        f"models: {json.dumps(sess.get('models') or [], ensure_ascii=False)}",
        f"first_ts: {sess.get('first_ts') or ''}",
        f"last_ts: {sess.get('last_ts') or ''}",
        f"total_messages: {data['total']}",
        f"exported_messages: {data['returned']}",
        f"parts: {json.dumps(data['parts'], ensure_ascii=False)}",
    ]
    if sess.get("parent_session_id"):
        lines.append(f"parent_session_id: {sess['parent_session_id']}")
    if u.get("has_usage"):
        lines.append(f"input_tokens: {u['input_tokens']}")
        lines.append(f"fresh_input_tokens: {u['fresh_input_tokens']}")
        lines.append(f"cache_read_tokens: {u['cache_read_tokens']}")
        lines.append(f"cache_write_tokens: {u['cache_write_tokens']}")
        lines.append(f"output_tokens: {u['output_tokens']}")
        if u.get("cache_hit_rate") is not None:
            lines.append(f"cache_hit_rate: {u['cache_hit_rate']}")
        lines.append(f"large_cache_misses: {u['large_cache_misses']}")
        if u.get("cost_usd") is not None:
            lines.append(f"cost_usd: {u['cost_usd']}")
    lines.extend([
        "---",
        "",
        f"# {sess.get('title') or data['session_id']}",
        "",
    ])
    u_line = _fmt_usage_line(u)
    if u_line:
        lines.append(f"> **Usage**: {u_line}")
        subagents = stats.get("subagents") or []
        if subagents:
            lines.append("")
            lines.append("| Scope | Kind | Msgs | Input | Fresh | Cache Read | Hit% | Output | Misses | Cost |")
            lines.append("|---|---|---:|---:|---:|---:|---:|---:|---:|---:|")
            mu = stats.get("main_usage") or {}
            m_hit = f"{mu['cache_hit_rate']*100:.1f}%" if mu.get("cache_hit_rate") is not None else "-"
            m_cost = f"${mu['cost_usd']:.4f}" if mu.get("cost_usd") is not None else "-"
            lines.append(
                f"| main | main | - | {_fmt_tok(mu.get('input_tokens', 0))} | {_fmt_tok(mu.get('fresh_input_tokens', 0))}"
                f" | {_fmt_tok(mu.get('cache_read_tokens', 0))} | {m_hit} | {_fmt_tok(mu.get('output_tokens', 0))}"
                f" | {mu.get('large_cache_misses', 0)} | {m_cost} |"
            )
            for sa in subagents:
                su = sa.get("usage") or {}
                s_hit = f"{su['cache_hit_rate']*100:.1f}%" if su.get("cache_hit_rate") is not None else "-"
                s_cost = f"${su['cost_usd']:.4f}" if su.get("cost_usd") is not None else "-"
                lines.append(
                    f"| `{sa.get('id')}` | {sa.get('kind')} | {sa.get('msg_count', 0)}"
                    f" | {_fmt_tok(su.get('input_tokens', 0))} | {_fmt_tok(su.get('fresh_input_tokens', 0))}"
                    f" | {_fmt_tok(su.get('cache_read_tokens', 0))} | {s_hit} | {_fmt_tok(su.get('output_tokens', 0))}"
                    f" | {su.get('large_cache_misses', 0)} | {s_cost} |"
                )
        lines.append("")

    for m in data["messages"]:
        role_label = "User" if m["role"] == "user" else "Assistant"
        meta_bits = [f"[#{m['index']}] {role_label}"]
        if m.get("ts"):
            meta_bits.append(m["ts"][:19].replace("T", " "))
        if m.get("model"):
            meta_bits.append(m["model"])
        if m.get("subagent"):
            sub_lbl = f"subagent:{m['subagent_id']}" if m.get("subagent_id") else "subagent"
            meta_bits.append(sub_lbl)
        if m.get("msg_id") is not None:
            meta_bits.append(f"id:{m['msg_id']}")
        mu = m.get("usage")
        if mu:
            mu_str = _fmt_usage_line(mu)
            if mu_str:
                meta_bits.append(mu_str)
            if mu.get("large_cache_miss"):
                meta_bits.append("LARGE CACHE MISS")
        lines.append("## " + " · ".join(meta_bits))
        lines.append("")

        thinking = m.get("thinking")
        if thinking:
            lines.append(f"<details>\n<summary>Thinking ({len(thinking)} chars)</summary>\n")
            lines.append(thinking)
            lines.append("\n</details>\n")

        text = m.get("text")
        if text:
            lines.append(text)
            lines.append("")

        tools = m.get("tools") or []
        if tools:
            for t in tools:
                err_tag = " *(error)*" if t.get("is_error") else ""
                summary = f" `{t['input_summary']}`" if t.get("input_summary") else ""
                lines.append(f"- **`{t['name']}`**{err_tag}{summary}")
                if "input" in t and t["input"] is not None:
                    raw_in = (
                        t["input"]
                        if isinstance(t["input"], str)
                        else json.dumps(t["input"], ensure_ascii=False, indent=2, default=str)
                    )
                    lang = "" if isinstance(t["input"], str) else "json"
                    lines.append("")
                    lines.append("<details>")
                    lines.append(f"<summary>Input ({t['name']})</summary>")
                    lines.append("")
                    lines.append(_fence(raw_in, lang))
                    lines.append("</details>")
                out = t.get("output") or t.get("result_preview")
                if out:
                    label = "Output" if "output" in t else "Output preview"
                    lines.append("")
                    lines.append("<details>")
                    lines.append(f"<summary>{label} ({len(out)} chars)</summary>")
                    lines.append("")
                    lines.append(_fence(out))
                    lines.append("</details>")
            lines.append("")

        if "raw" in m:
            lines.append("<details>")
            lines.append("<summary>Raw record</summary>")
            lines.append("")
            lines.append(_fence(json.dumps(m["raw"], ensure_ascii=False, indent=2, default=str), "json"))
            lines.append("</details>")
            lines.append("")

    return "\n".join(lines).rstrip() + "\n"


def render_text(data: dict[str, Any]) -> str:
    sess = data["session"]
    u = sess.get("usage") or {}
    stats = sess.get("stats") or {}
    lines: list[str] = [
        f"# Session: {data['agent']} / {data['session_id']}",
        f"# Title: {sess.get('title') or '-'}",
        f"# CWD: {sess.get('cwd') or '-'}",
        f"# Models: {', '.join(sess.get('models') or []) or '-'}",
        f"# Span: {sess.get('first_ts') or '-'} .. {sess.get('last_ts') or '-'}",
        f"# Messages: {data['returned']} / {data['total']} (parts: {', '.join(data['parts'])})",
    ]
    u_line = _fmt_usage_line(u)
    if u_line:
        lines.append(f"# Usage: {u_line}")
    subagents = stats.get("subagents") or []
    if subagents:
        lines.append(f"# Subagents: {len(subagents)} ({', '.join(str(sa.get('id')) for sa in subagents[:8])})")
    lines.extend(["=" * 80, ""])
    for m in data["messages"]:
        who = "USER" if m["role"] == "user" else "ASSISTANT"
        bits = []
        if m.get("ts"):
            bits.append(m["ts"][:19].replace("T", " "))
        if m.get("model"):
            bits.append(m["model"])
        if m.get("subagent"):
            bits.append(f"subagent:{m['subagent_id']}" if m.get("subagent_id") else "subagent")
        if m.get("msg_id") is not None:
            bits.append(f"id:{m['msg_id']}")
        mu = m.get("usage")
        if mu:
            mu_str = _fmt_usage_line(mu)
            if mu_str:
                bits.append(mu_str)
            if mu.get("large_cache_miss"):
                bits.append("LARGE CACHE MISS")
        meta = f" ({' | '.join(bits)})" if bits else ""
        lines.append(f"[#{m['index']}] {who}{meta}")

        thinking = m.get("thinking")
        if thinking:
            lines.append("[thinking]")
            lines.append(thinking)
            lines.append("[/thinking]")

        text = m.get("text")
        if text:
            lines.append(text)

        for t in m.get("tools") or []:
            err_tag = " [ERROR]" if t.get("is_error") else ""
            summary = f" {t['input_summary']}" if t.get("input_summary") else ""
            lines.append(f"[tool: {t['name']}{err_tag}]{summary}")
            if "input" in t and t["input"] is not None:
                raw_in = (
                    t["input"]
                    if isinstance(t["input"], str)
                    else json.dumps(t["input"], ensure_ascii=False, default=str)
                )
                lines.append(f"[input] {raw_in}")
            out = t.get("output") or t.get("result_preview")
            if out:
                lines.append("[output]")
                lines.append(out)
                lines.append("[/output]")

        if "raw" in m:
            lines.append("[raw] " + json.dumps(m["raw"], ensure_ascii=False, default=str))

        lines.append("")

    return "\n".join(lines).rstrip() + "\n"


def render_json(data: dict[str, Any]) -> str:
    return json.dumps(data, ensure_ascii=False, indent=2, default=str) + "\n"


def render_jsonl(data: dict[str, Any]) -> str:
    out_lines = [
        json.dumps(
            {"agent": data["agent"], "session_id": data["session_id"], **m},
            ensure_ascii=False,
            default=str,
        )
        for m in data["messages"]
    ]
    return ("\n".join(out_lines) + "\n") if out_lines else ""


def render_html(data: dict[str, Any]) -> str:
    sess = data["session"]
    esc = _html.escape
    title = esc(sess.get("title") or data["session_id"])
    models = esc(", ".join(sess.get("models") or []) or "-")
    cwd = esc(sess.get("cwd") or "-")
    span = esc(f"{sess.get('first_ts') or '-'} → {sess.get('last_ts') or '-'}")

    cards: list[str] = []
    for m in data["messages"]:
        role = m["role"]
        cls = "msg user" if role == "user" else "msg assistant"
        role_label = "User" if role == "user" else "Assistant"
        badges = [f'<span class="idx">#{m["index"]}</span>', f'<span class="role">{role_label}</span>']
        if m.get("ts"):
            badges.append(f'<span class="meta">{esc(m["ts"][:19].replace("T", " "))}</span>')
        if m.get("model"):
            badges.append(f'<span class="badge model">{esc(m["model"])}</span>')
        if m.get("subagent"):
            sub_lbl = f"subagent:{m['subagent_id']}" if m.get("subagent_id") else "subagent"
            badges.append(f'<span class="badge sub">{esc(sub_lbl)}</span>')
        if m.get("msg_id") is not None:
            badges.append(f'<span class="meta">id:{m["msg_id"]}</span>')
        mu = m.get("usage")
        if mu:
            mu_str = _fmt_usage_line(mu)
            if mu_str:
                badges.append(f'<span class="badge usage">{esc(mu_str)}</span>')
            if mu.get("large_cache_miss"):
                badges.append('<span class="badge miss">LARGE CACHE MISS</span>')

        body_parts: list[str] = []
        if m.get("thinking"):
            thk = m["thinking"]
            body_parts.append(
                f'<details class="thinking"><summary>Thinking ({len(thk)} chars)</summary>'
                f"<pre>{esc(thk)}</pre></details>"
            )
        if m.get("text"):
            body_parts.append(f'<div class="text">{esc(m["text"])}</div>')

        tools = m.get("tools") or []
        if tools:
            t_items: list[str] = []
            for t in tools:
                err_cls = " tool-error" if t.get("is_error") else ""
                summary = f' <code>{esc(t["input_summary"])}</code>' if t.get("input_summary") else ""
                inner: list[str] = [f'<div class="tool-head{err_cls}"><strong>{esc(t["name"])}</strong>{summary}</div>']
                if "input" in t and t["input"] is not None:
                    raw_in = (
                        t["input"]
                        if isinstance(t["input"], str)
                        else json.dumps(t["input"], ensure_ascii=False, indent=2, default=str)
                    )
                    inner.append(
                        f'<details><summary>Input</summary><pre>{esc(raw_in)}</pre></details>'
                    )
                out = t.get("output") or t.get("result_preview")
                if out:
                    lbl = "Output" if "output" in t else "Output preview"
                    inner.append(
                        f'<details><summary>{lbl} ({len(out)} chars)</summary>'
                        f"<pre>{esc(out)}</pre></details>"
                    )
                t_items.append(f'<div class="tool">{"".join(inner)}</div>')
            body_parts.append(f'<div class="tools">{"".join(t_items)}</div>')

        if "raw" in m:
            raw_json = json.dumps(m["raw"], ensure_ascii=False, indent=2, default=str)
            body_parts.append(
                f'<details><summary>Raw record</summary><pre>{esc(raw_json)}</pre></details>'
            )

        cards.append(
            f'<article id="msg-{m["index"]}" class="{cls}">'
            f'<header>{" ".join(badges)}</header>'
            f'<div class="body">{"".join(body_parts)}</div>'
            "</article>"
        )

    return f"""<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{title} — sessiondex</title>
<style>
:root {{
  --bg: #ffffff; --fg: #1f2328; --muted: #59636e; --border: #d0d7de;
  --user-bg: #f0f6ff; --asst-bg: #f6f8fa; --code-bg: #f3f4f6;
  --accent: #0969da; --err: #cf222e;
}}
@media (prefers-color-scheme: dark) {{
  :root {{
    --bg: #0d1117; --fg: #e6edf3; --muted: #8b949e; --border: #30363d;
    --user-bg: #111d2e; --asst-bg: #161b22; --code-bg: #0b0f14;
    --accent: #58a6ff; --err: #f85149;
  }}
}}
body {{ font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
  background: var(--bg); color: var(--fg); max-width: 960px; margin: 0 auto;
  padding: 24px 16px; line-height: 1.55; }}
.top {{ border-bottom: 1px solid var(--border); padding-bottom: 14px; margin-bottom: 20px; }}
.top h1 {{ margin: 0 0 8px 0; font-size: 1.35rem; }}
.kv {{ color: var(--muted); font-size: 0.88rem; display: flex; flex-wrap: wrap; gap: 12px; }}
.msg {{ border: 1px solid var(--border); border-radius: 8px; margin-bottom: 14px; overflow: hidden; }}
.msg.user > header {{ background: var(--user-bg); }}
.msg.assistant > header {{ background: var(--asst-bg); }}
.msg > header {{ padding: 8px 12px; border-bottom: 1px solid var(--border);
  display: flex; flex-wrap: wrap; align-items: center; gap: 8px; font-size: 0.85rem; }}
.idx {{ font-family: monospace; color: var(--muted); }}
.role {{ font-weight: 600; }}
.meta {{ color: var(--muted); }}
.badge {{ padding: 1px 6px; border-radius: 999px; font-size: 0.78rem;
  border: 1px solid var(--border); }}
.badge.model {{ color: var(--accent); }}
.badge.miss {{ color: var(--err); border-color: var(--err); font-weight: 600; }}
.usage-strip {{ margin-top: 10px; display: flex; flex-wrap: wrap; gap: 10px; font-size: 0.84rem; }}
.usage-strip span {{ background: var(--code-bg); border: 1px solid var(--border); padding: 3px 8px; border-radius: 6px; }}
.body {{ padding: 12px; }}
.text {{ white-space: pre-wrap; word-break: break-word; }}
.tools {{ margin-top: 10px; display: flex; flex-direction: column; gap: 8px; }}
.tool {{ border: 1px solid var(--border); border-radius: 6px; padding: 8px 10px; }}
.tool-error strong {{ color: var(--err); }}
details {{ margin: 6px 0; }}
summary {{ cursor: pointer; color: var(--muted); font-size: 0.86rem; }}
pre {{ background: var(--code-bg); padding: 10px; border-radius: 6px;
  overflow-x: auto; font-size: 0.84rem; white-space: pre-wrap; word-break: break-word; }}
code {{ background: var(--code-bg); padding: 1px 4px; border-radius: 4px; font-size: 0.86rem; }}
</style>
</head>
<body>
<section class="top">
  <h1>{title}</h1>
  <div class="kv">
    <span><strong>Agent:</strong> {esc(data['agent'])}</span>
    <span><strong>Session:</strong> <code>{esc(data['session_id'])}</code></span>
    <span><strong>CWD:</strong> <code>{cwd}</code></span>
    <span><strong>Models:</strong> {models}</span>
    <span><strong>Span:</strong> {span}</span>
    <span><strong>Messages:</strong> {data['returned']} / {data['total']}</span>
  </div>
  {f'<div class="usage-strip"><span><strong>Usage:</strong> {esc(_fmt_usage_line(sess.get("usage")))}</span></div>' if _fmt_usage_line(sess.get("usage")) else ''}
</section>
{"".join(cards)}
</body>
</html>
"""


def render_outline(outline: dict[str, Any]) -> str:
    sess = outline["session"]
    lines: list[str] = [
        f"# Outline: {sess.get('title') or outline['session_id']}",
        "",
        f"- **Agent**: `{outline['agent']}`",
        f"- **Session**: `{outline['session_id']}`",
        f"- **CWD**: `{sess.get('cwd') or '-'}`",
        f"- **Models**: {', '.join(sess.get('models') or []) or '-'}",
        f"- **Span**: {sess.get('first_ts') or '-'} .. {sess.get('last_ts') or '-'}",
        f"- **Messages**: {outline['total_messages']} ("
        + ", ".join(f"{k}: {v}" for k, v in sorted(outline["role_counts"].items()))
        + (f", subagent: {outline['subagent_messages']}" if outline["subagent_messages"] else "")
        + ")",
    ]
    if outline["tool_counts"]:
        top_tools = ", ".join(f"`{k}`×{v}" for k, v in list(outline["tool_counts"].items())[:15])
        lines.append(f"- **Tools**: {top_tools}")
    u_line = _fmt_usage_line(outline.get("usage"))
    if u_line:
        lines.append(f"- **Usage**: {u_line}")
    stats = outline.get("stats") or {}
    subagents = stats.get("subagents") or outline.get("subagents") or []
    if subagents:
        lines.append(f"- **Subagents**: {len(subagents)}")
        for sa in subagents[:10]:
            su_line = _fmt_usage_line(sa.get("usage"))
            lines.append(
                f"  - `{sa.get('id')}` ({sa.get('kind')}, {sa.get('msg_count', 0)} msgs)"
                + (f": {su_line}" if su_line else "")
            )
    miss_events = stats.get("cache_miss_events") or []
    if miss_events:
        lines.append(
            f"- **Large cache misses** (fresh ≥ {_fmt_tok(stats.get('cache_miss_threshold', 0))}, hit < 50%): {len(miss_events)}"
        )
        for ev in miss_events[:10]:
            lines.append(
                f"  - id:{ev['msg_id']} ({ev['reason']}) — fresh {_fmt_tok(ev['fresh_input_tokens'])} / "
                f"in {_fmt_tok(ev['input_tokens'])} ({ev['cache_hit_rate']*100:.1f}% cache)"
            )
    lines.extend(["", "## Turns", ""])
    for t in outline["turns"]:
        rng = (
            f"#{t['start_index']}"
            if t["start_index"] == t["end_index"]
            else f"#{t['start_index']}..#{t['end_index']}"
        )
        ts = (t.get("ts") or "")[:19].replace("T", " ")
        id_bit = f" · id:{t['msg_id']}" if t.get("msg_id") is not None else ""
        sub_bit = " · subagent" if t.get("subagent") else ""
        tu = t.get("usage") or {}
        tu_str = _fmt_usage_line(tu)
        u_bit = f" · {tu_str}" if tu_str else ""
        lines.append(f"### Turn {t['turn']} [{rng}] {ts}{id_bit}{sub_bit}{u_bit}")
        lines.append(f"- **User**: {t['user_preview']}")
        if t["assistant_steps"]:
            t_summary = ", ".join(f"{k}×{v}" for k, v in list(t["tools"].items())[:8])
            step_info = f"{t['assistant_steps']} step(s)" + (f" · tools: {t_summary}" if t_summary else "")
            lines.append(f"- **Assistant** ({step_info}): {t['reply_preview'] or '(tool actions)'}")
        lines.append("")
    return "\n".join(lines).rstrip() + "\n"


def export_session(
    idx: Index,
    agent: str | None,
    session_id: str,
    *,
    fmt: str = "auto",
    parts: str | list[str] | tuple[str, ...] | None = None,
    output_path: str | Path | None = None,
    role: str | None = None,
    subagent: bool | None = None,
    tools: list[str] | None = None,
    ts_from: int | None = None,
    ts_to: int | None = None,
    grep: str | None = None,
    around_message_id: int | None = None,
    context: int = 0,
    start: int | None = None,
    end: int | None = None,
    tail: int | None = None,
    offset: int = 0,
    limit: int | None = None,
    max_text_chars: int | None = None,
    max_thinking_chars: int | None = None,
    max_tool_output_chars: int | None = None,
    strip_reminders: bool = False,
    skip_empty: bool | None = None,
    include_usage: bool = True,
    cfg: Config | None = None,
) -> dict[str, Any] | None:
    """Extract, format, and optionally write a session transcript to disk.

    Returns ``None`` if the session does not exist. Otherwise returns a dict
    containing ``content`` (rendered string), ``format``, ``mime_type``,
    ``agent``, ``session_id``, ``title``, ``parts``, ``total``, ``matched``,
    ``returned``, ``bytes``, ``lines``, and (when *output_path* is given)
    ``path``. ``include_usage=False`` omits token/cache telemetry from the
    render (and the heavy ``data.session.stats`` payload).
    """
    # Shorthand: a parts preset name given as the format (format="dialogue")
    # means that preset rendered as markdown (or inferred from output_path).
    # Agents reach for this naturally — it used to be an "invalid format" error.
    key = (fmt or "").strip().lower()
    if key in _PRESET_FORMATS:
        if parts is None:
            parts = key
        fmt = "auto"
    resolved_fmt = normalize_format(fmt, output_path=output_path)

    if resolved_fmt == "outline":
        outline = build_outline(
            idx,
            agent,
            session_id,
            strip_reminders=True,
            include_usage=include_usage,
            cfg=cfg,
        )
        if outline is None:
            return None
        content = render_outline(outline)
        result: dict[str, Any] = {
            "agent": outline["agent"],
            "session_id": outline["session_id"],
            "title": outline["session"].get("title") or "",
            "format": "outline",
            "mime_type": FORMAT_MIME["outline"],
            "parts": ["outline"],
            "total": outline["total_messages"],
            "matched": outline["total_messages"],
            "returned": len(outline["turns"]),
            "turns": len(outline["turns"]),
            "content": content,
            "outline": outline,
        }
    else:
        data = extract_session(
            idx,
            agent,
            session_id,
            parts=parts,
            role=role,
            subagent=subagent,
            tools=tools,
            ts_from=ts_from,
            ts_to=ts_to,
            grep=grep,
            around_message_id=around_message_id,
            context=context,
            start=start,
            end=end,
            tail=tail,
            offset=offset,
            limit=limit,
            max_text_chars=max_text_chars,
            max_thinking_chars=max_thinking_chars,
            max_tool_output_chars=max_tool_output_chars,
            strip_reminders=strip_reminders,
            skip_empty=skip_empty,
            include_usage=include_usage,
            cfg=cfg,
        )
        if data is None:
            return None
        renderers = {
            "markdown": render_markdown,
            "text": render_text,
            "json": render_json,
            "jsonl": render_jsonl,
            "html": render_html,
        }
        content = renderers[resolved_fmt](data)
        result = {
            "agent": data["agent"],
            "session_id": data["session_id"],
            "title": data["session"].get("title") or "",
            "format": resolved_fmt,
            "mime_type": FORMAT_MIME[resolved_fmt],
            "parts": data["parts"],
            "total": data["total"],
            "matched": data["matched"],
            "returned": data["returned"],
            "offset": data["offset"],
            "content": content,
            "data": data,
        }

    encoded = content.encode("utf-8")
    result["bytes"] = len(encoded)
    result["lines"] = content.count("\n")

    if output_path is not None:
        dest = Path(output_path).expanduser()
        dest.parent.mkdir(parents=True, exist_ok=True)
        dest.write_bytes(encoded)
        result["path"] = str(dest.resolve())

    return result
