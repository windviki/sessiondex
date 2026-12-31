"""Shared parser for Claude-Code-style JSONL transcripts.

Claude Code and Qoder both store one JSONL file per session under
``projects/<sanitized-cwd>/<session-uuid>.jsonl`` with records shaped like
``{"type": "user"|"assistant", "timestamp": ISO, "cwd": ..., "message":
{"role": ..., "content": str | [blocks]}}``. Tool calls are ``tool_use``
blocks; tool results come back inside subsequent ``user`` records as
``tool_result`` blocks.
"""
from __future__ import annotations

from pathlib import Path
from typing import Any, Callable, Iterator

import orjson

from ..model import MessageRecord, SessionMeta, ToolCall, UsageStats
from .base import Provider, parse_iso_ms, parse_usage_dict, summarize_input


def parse_claude_line(
    raw: bytes | str,
    *,
    agent: str,
    path: str,
    line_no: int,
    session: SessionMeta,
    for_index: bool,
) -> tuple[MessageRecord | None, list[tuple[str, ToolCall]], list[tuple[str, str, bool]], str]:
    """Parse one JSONL record.

    Returns ``(record, tool_uses, tool_results, usage_dedup_key)`` where
    *tool_uses* is a list of ``(tool_use_id, call)``, *tool_results* is a list
    of ``(tool_use_id, output_text, is_error)``, and *usage_dedup_key* is the
    API message/request identifier used to prevent counting the same turn's
    usage multiple times across split thinking/text/tool_use JSONL lines.
    """
    if line_no == 1 and isinstance(raw, bytes):
        raw = raw.removeprefix(b"\xef\xbb\xbf")
    try:
        rec = orjson.loads(raw)
    except orjson.JSONDecodeError:
        return None, [], [], ""
    if not isinstance(rec, dict):
        return None, [], [], ""
    rtype = rec.get("type")
    if rtype not in ("user", "assistant"):
        return None, [], [], ""

    msg = rec.get("message") or {}
    if not isinstance(msg, dict):
        return None, [], [], ""
    role = msg.get("role") or rtype
    content = msg.get("content")

    texts: list[str] = []
    reasoning: list[str] = []
    tools: list[ToolCall] = []
    tool_results: list[dict[str, Any]] = []
    uses: list[tuple[str, ToolCall]] = []
    results: list[tuple[str, str, bool]] = []

    if isinstance(content, str):
        texts.append(content)
    elif isinstance(content, list):
        for block in content:
            if not isinstance(block, dict):
                continue
            btype = block.get("type")
            if btype == "text":
                if isinstance(block.get("text"), str):
                    texts.append(block["text"])
            elif btype == "thinking":
                if isinstance(block.get("thinking"), str):
                    reasoning.append(block["thinking"])
            elif btype == "tool_use":
                call_id = str(block.get("id") or "")
                raw_input = block.get("input")
                call = ToolCall(
                    name=str(block.get("name") or ""),
                    input_summary=summarize_input(raw_input),
                    input=None if for_index else raw_input,
                    call_id=call_id,
                )
                tools.append(call)
                uses.append((call_id, call))
            elif btype == "tool_result":
                preview = block.get("content")
                if isinstance(preview, list):
                    preview = "\n".join(
                        b.get("text", "") for b in preview if isinstance(b, dict)
                    )
                text = str(preview or "")
                is_err = bool(block.get("is_error"))
                results.append((str(block.get("tool_use_id") or ""), text, is_err))
                if not for_index:
                    tool_results.append(
                        {
                            "tool_use_id": block.get("tool_use_id"),
                            "preview": text[:500],
                            "is_error": is_err,
                        }
                    )

    is_sub = bool(rec.get("isSidechain")) or session.subagent
    sub_id = ""
    if is_sub:
        raw_aid = rec.get("agentId")
        sub_id = str(raw_aid) if isinstance(raw_aid, str) and raw_aid else Path(path).stem

    usage: UsageStats | None = None
    dedup_key = ""
    if role == "assistant" or rtype == "assistant":
        top_cost = rec.get("costUSD")
        if top_cost is None:
            top_cost = rec.get("cost_usd")
        cost_val = (
            float(top_cost)
            if isinstance(top_cost, (int, float)) and not isinstance(top_cost, bool) and top_cost > 0
            else None
        )
        usage = parse_usage_dict(
            msg.get("usage"), cost_usd=cost_val, input_includes_cache=False
        )
        dedup_key = str(msg.get("id") or rec.get("requestId") or "")

    record = MessageRecord(
        agent=agent,
        session_id=str(rec.get("sessionId") or session.session_id),
        ts_ms=parse_iso_ms(rec.get("timestamp")) or session.first_ts,
        role=role if role in ("user", "assistant") else rtype,
        text="\n".join(t for t in texts if t),
        reasoning="\n".join(r for r in reasoning if r),
        tools=tools,
        locator={"kind": "jsonl", "path": path, "line": line_no},
        subagent=is_sub,
        subagent_id=sub_id,
        cwd=str(rec.get("cwd") or session.cwd),
        tool_results=tool_results,
        model=str(msg.get("model") or rec.get("model") or ""),
        usage=usage,
    )
    if for_index and not record.text and not record.reasoning and not record.tools:
        return None, uses, results, dedup_key  # carrier records still carry results
    return record, uses, results, dedup_key


def _dedup_claude_usage(
    record: MessageRecord,
    dedup_key: str,
    owners: dict[str, MessageRecord],
    prev_seen_key: str = "",
) -> None:
    """Attach usage to only ONE sibling line per API ``message.id``."""
    if not dedup_key or record.usage is None:
        return
    prev = owners.get(dedup_key)
    if prev is not None:
        # Keep the richer (later/higher-output) usage snapshot on the newer record
        prev_u = prev.usage
        if prev_u is not None and (
            prev_u.output_tokens > record.usage.output_tokens
            or (
                prev_u.output_tokens == record.usage.output_tokens
                and prev_u.total_tokens > record.usage.total_tokens
            )
        ):
            record.usage = None
            return
        prev.usage = None
        owners[dedup_key] = record
        return
    if prev_seen_key and dedup_key == prev_seen_key:
        # Already counted on the previous incremental scan batch
        record.usage = None
        return
    owners[dedup_key] = record


def _subagent_session_id(path: Path, projects_dir: Path | None = None) -> str:
    """Return the parent session UUID for flat or nested subagent transcripts."""
    if projects_dir is not None:
        try:
            rel_parts = path.relative_to(projects_dir).parts
            for idx in range(len(rel_parts) - 1, 0, -1):
                if rel_parts[idx] == "subagents":
                    return rel_parts[idx - 1]
        except ValueError:
            pass
    parts = path.parts
    for idx in range(len(parts) - 1, 0, -1):
        if parts[idx] == "subagents":
            return parts[idx - 1]
    return path.parent.parent.name


class ClaudeStyleProvider(Provider):
    """Base implementation for JSONL transcripts in Claude Code layout."""

    name = ""
    kind = "jsonl"
    supports_append = True

    #: glob patterns relative to ``<root>/projects`` for session files; the
    #: second element of each tuple marks subagent transcripts.
    file_globs: list[tuple[str, bool]] = [("*/*.jsonl", False)]

    def __init__(self, root: Path | str | None = None):
        super().__init__(root)

    def _projects_dir(self) -> Path:
        return self.root / "projects"

    def discover(self) -> list[SessionMeta]:
        projects = self._projects_dir()
        if not projects.is_dir():
            return []
        sessions: dict[str, SessionMeta] = {}
        seen_sources: dict[str, set[str]] = {}
        for pattern, is_sub in self.file_globs:
            for path in sorted(projects.glob(pattern)):
                if not path.is_file():
                    continue
                if is_sub:
                    session_id = _subagent_session_id(path, projects)
                else:
                    session_id = path.stem
                meta = sessions.get(session_id)
                if meta is None:
                    meta = SessionMeta(
                        agent=self.name,
                        session_id=session_id,
                        file_path=str(path),
                        subagent=is_sub,
                    )
                    sessions[session_id] = meta
                    seen_sources[session_id] = set()
                elif not is_sub and meta.subagent:
                    meta.file_path = str(path)
                    meta.subagent = False
                src = str(path)
                if src not in seen_sources[session_id]:
                    seen_sources[session_id].add(src)
                    meta.sources.append(src)
        return list(sessions.values())

    def _session_of(self, path: str) -> SessionMeta:
        p = Path(path)
        projects = self._projects_dir()
        try:
            check_parts = p.relative_to(projects).parts
        except ValueError:
            check_parts = p.parts
        if "subagents" in check_parts:
            parent_id = _subagent_session_id(p, projects)
            session = SessionMeta(
                agent=self.name,
                session_id=parent_id,
                subagent=True,
                parent_session_id=parent_id,
            )
        else:
            session = SessionMeta(agent=self.name, session_id=p.stem)
        return session

    def scan_source(
        self,
        path: str,
        session: SessionMeta,
        state: dict | None,
        emit: Callable[[MessageRecord], None],
    ) -> dict:
        """Index mode: buffer the file so tool results (which arrive in
        later ``user`` records) can be attached back to the assistant
        message that issued the call, then emit each record once."""
        offset = int((state or {}).get("offset", 0))
        line_no = int((state or {}).get("line", 0))
        local = self._session_of(path)
        local.cwd, local.subagent = session.cwd, session.subagent or local.subagent
        local.first_ts = session.first_ts
        pending: list[MessageRecord] = []
        calls: dict[str, ToolCall] = {}
        usage_owners: dict[str, MessageRecord] = {}
        prev_usage_key = str((state or {}).get("last_usage_key") or "")
        last_usage_key = prev_usage_key
        has_custom_title = bool((state or {}).get("has_custom_title"))
        from .. import model

        with open(path, "rb") as fh:
            fh.seek(offset)
            for raw in fh:
                if not raw.endswith(b"\n"):
                    break  # partially written trailing line; retry next scan
                line_no += 1
                offset += len(raw)
                if not local.subagent and (
                    b'"custom-title"' in raw or b'"ai-title"' in raw or b'"forkedFrom"' in raw
                ):
                    try:
                        trec = orjson.loads(
                            raw.removeprefix(b"\xef\xbb\xbf") if line_no == 1 else raw
                        )
                    except orjson.JSONDecodeError:
                        trec = None
                    if isinstance(trec, dict):
                        ttype = trec.get("type")
                        if ttype == "custom-title":
                            ct = trec.get("customTitle") or trec.get("title")
                            if isinstance(ct, str) and ct.strip():
                                session.title = ct.strip()
                                has_custom_title = True
                        elif ttype == "ai-title" and not has_custom_title:
                            at = trec.get("aiTitle") or trec.get("title")
                            if isinstance(at, str) and at.strip():
                                session.title = at.strip()
                        fork = trec.get("forkedFrom")
                        if isinstance(fork, dict) and fork.get("sessionId") and not session.parent_session_id:
                            session.parent_session_id = str(fork["sessionId"])
                rec, uses, results, dedup_key = parse_claude_line(
                    raw,
                    agent=self.name,
                    path=path,
                    line_no=line_no,
                    session=local,
                    for_index=True,
                )
                for use_id, call in uses:
                    if use_id:
                        calls[use_id] = call
                for res_id, text, is_err in results:
                    call = calls.get(res_id)
                    if call is not None:
                        if text:
                            call.output = text[: model.TOOL_OUTPUT_CAP] \
                                if model.TOOL_OUTPUT_CAP else text
                            call.result_preview = call.output[:500]
                        if is_err:
                            call.is_error = True
                if rec is not None:
                    _dedup_claude_usage(rec, dedup_key, usage_owners, prev_usage_key)
                    if dedup_key and rec.usage is not None:
                        last_usage_key = dedup_key
                    if rec.cwd and not session.cwd:
                        session.cwd = rec.cwd  # enrich session meta while parsing
                    if rec.ts_ms and not session.first_ts:
                        session.first_ts = rec.ts_ms
                    if rec.ts_ms and rec.ts_ms > session.last_ts:
                        session.last_ts = rec.ts_ms
                    pending.append(rec)
        for rec in pending:
            emit(rec)
        out_state: dict[str, Any] = {"offset": offset, "line": line_no}
        if has_custom_title:
            out_state["has_custom_title"] = True
        if last_usage_key:
            out_state["last_usage_key"] = last_usage_key
        return out_state

    def iter_messages(
        self, session: SessionMeta, include_raw: bool = False
    ) -> Iterator[MessageRecord | tuple[MessageRecord, dict]]:
        for source in session.sources or ([session.file_path] if session.file_path else []):
            local = self._session_of(source)
            local.cwd, local.subagent = session.cwd, session.subagent or local.subagent
            local.first_ts = session.first_ts
            try:
                fh = open(source, "rb")
            except OSError:
                continue
            line_no = 0
            calls: dict[str, ToolCall] = {}
            usage_owners: dict[str, MessageRecord] = {}
            pending: list[tuple[MessageRecord, dict | None]] = []
            with fh:
                for raw in fh:
                    line_no += 1
                    rec, uses, results, dedup_key = parse_claude_line(
                        raw,
                        agent=self.name,
                        path=source,
                        line_no=line_no,
                        session=local,
                        for_index=False,
                    )
                    for use_id, call in uses:
                        if use_id:
                            calls[use_id] = call
                    for res_id, text, is_err in results:
                        call = calls.get(res_id)
                        if call is not None:
                            if text:
                                call.output = text
                                call.result_preview = text[:500]
                            if is_err:
                                call.is_error = True
                    if rec is None:
                        continue
                    _dedup_claude_usage(rec, dedup_key, usage_owners)
                    if include_raw:
                        try:
                            raw_obj = orjson.loads(raw)
                        except orjson.JSONDecodeError:
                            raw_obj = {}
                        pending.append((rec, raw_obj))
                    else:
                        pending.append((rec, None))
            for rec, raw_obj in pending:
                if include_raw:
                    yield rec, raw_obj or {}  # type: ignore[misc]
                else:
                    yield rec

    def read_raw(self, locator: dict[str, Any]) -> dict[str, Any]:
        path = locator["path"]
        want = int(locator.get("line", 0))
        with open(path, "rb") as fh:
            for idx, raw in enumerate(fh, start=1):
                if idx == want:
                    if idx == 1:
                        raw = raw.removeprefix(b"\xef\xbb\xbf")
                    return orjson.loads(raw)
        raise KeyError(f"line {want} not found in {path}")
