"""Kimi Code session provider (``~/.kimi-code``).

Layout::

    sessions/wd_<name>_<hash>/session_<uuid>/
        state.json                     # session metadata (id, cwd, timestamps)
        agents/main/wire.jsonl         # main conversation event stream
        agents/agent-<N>/wire.jsonl    # subagent streams
        logs/ ...

``wire.jsonl`` is an event stream. Records of interest:

* ``agent.message.appended`` -- ``message.message`` holds ``{role, content}``
  with blocks ``{"type": "text"|"think", ...}`` (note: Kimi uses ``think``).
* ``context.append_loop_event`` wrapping ``event.type == "tool.call"`` with
  the tool name in ``event.name`` (and ``tool.result`` for outputs).
* Newer streams use ``context.append_message`` for user messages and group
  assistant output into ``step.begin`` / ``content.part`` / ``step.end``;
  a step can contain text, thinking, tool calls, or only tool calls.

Legacy tool calls attach to the most recent assistant message. Step-based
calls attach to their own step, which is emitted only when complete during
incremental scans so later tool results are preserved.
"""
from __future__ import annotations

import json
from pathlib import Path
from typing import Any, Callable, Iterator

import orjson

from ..model import MessageRecord, SessionMeta, ToolCall, UsageStats
from .base import Provider, parse_iso_ms, parse_usage_dict, summarize_input


def _iter_wire_lines(path: str) -> Iterator[tuple[int, int, bytes]]:
    try:
        fh = open(path, "rb")
    except OSError:
        return
    with fh:
        line_no = 0
        while True:
            offset = fh.tell()
            raw = fh.readline()
            if not raw:
                break
            line_no += 1
            yield line_no, offset, raw


def _parse_events(
    lines: Iterator[tuple[int, int, bytes]],
    *,
    agent: str,
    path: str,
    session: SessionMeta,
    subagent: bool,
    for_index: bool,
    include_raw: bool,
    marks: dict[str, int] | None = None,
    initial_models: dict[str, str] | None = None,
    out_models: dict[str, str] | None = None,
) -> Iterator[MessageRecord | tuple[MessageRecord, dict]]:
    """Buffer one wire.jsonl stream so tool calls can attach to messages."""
    pending: list[MessageRecord] = []
    last_assistant: dict[str, MessageRecord] = {}
    last_call: dict[str, ToolCall] = {}
    raw_by_line: dict[int, dict] = {}
    current_model: dict[str, str] = dict(initial_models or {})
    open_steps: dict[tuple[str, str, str], MessageRecord] = {}
    step_offsets: dict[tuple[str, str, str], tuple[int, int]] = {}
    step_end_usage: dict[int, tuple[int, int, int, int, int, int]] = {}
    sub_id = Path(path).parent.name if subagent else ""

    def _usage_sig(u: UsageStats) -> tuple[int, int, int, int, int, int]:
        return (
            u.input_tokens,
            u.fresh_input_tokens,
            u.cache_read_tokens,
            u.cache_write_tokens,
            u.output_tokens,
            u.reasoning_tokens,
        )

    def _attach_usage(target: MessageRecord | None, usage: UsageStats | None) -> None:
        if target is None or usage is None:
            return
        if target.usage is None:
            target.usage = usage
        else:
            target.usage.add(usage)

    def flush() -> Iterator[MessageRecord | tuple[MessageRecord, dict]]:
        for rec in pending:
            if include_raw:
                yield rec, raw_by_line.get(rec.locator.get("line", 0), {})
            else:
                yield rec
        pending.clear()

    def update_rewind() -> None:
        if marks is None:
            return
        if step_offsets:
            marks["rewind_offset"], marks["rewind_line"] = min(
                step_offsets.values(), key=lambda value: value[0]
            )
        else:
            marks["rewind_offset"], marks["rewind_line"] = 0, 0

    def step_key(event: dict, agent_id: str) -> tuple[str, str, str]:
        step = event.get("step")
        return agent_id, str(event.get("turnId") or ""), "" if step is None else str(step)

    def close_agent_steps(agent_id: str, *, keep_turn: str | None = None) -> None:
        stale = [
            k
            for k in open_steps
            if k[0] == agent_id and (keep_turn is None or k[1] != keep_turn)
        ]
        if not stale:
            return
        for k in stale:
            rec = open_steps.pop(k, None)
            step_offsets.pop(k, None)
            if rec is not None and (rec.text or rec.reasoning or rec.tools):
                pending.append(rec)
        update_rewind()

    def start_step(
        event: dict,
        agent_id: str,
        ts: int,
        line_no: int,
        offset: int,
        raw: dict,
    ) -> MessageRecord:
        turn_id = str(event.get("turnId") or "")
        if turn_id:
            close_agent_steps(agent_id, keep_turn=turn_id)
        key = step_key(event, agent_id)
        existing = open_steps.get(key)
        if existing is not None:
            return existing
        record = MessageRecord(
            agent=agent,
            session_id=session.session_id,
            ts_ms=parse_iso_ms(event.get("startedAt")) or ts,
            role="assistant",
            locator={"kind": "jsonl", "path": path, "line": line_no},
            subagent=subagent,
            subagent_id=sub_id,
            cwd=session.cwd,
            model=current_model.get(agent_id, ""),
        )
        open_steps[key] = record
        step_offsets[key] = offset, line_no
        last_assistant[agent_id] = record
        if include_raw:
            raw_by_line[line_no] = raw
        update_rewind()
        return record

    for line_no, offset, raw in lines:
        if marks is not None:
            marks["end_offset"], marks["end_line"] = offset + len(raw), line_no
        if line_no == 1:
            raw = raw.removeprefix(b"\xef\xbb\xbf")
        try:
            rec = orjson.loads(raw)
        except orjson.JSONDecodeError:
            continue
        if not isinstance(rec, dict):
            continue
        rtype = rec.get("type")
        ts = parse_iso_ms(rec.get("time"))
        agent_id = str(rec.get("agentId") or "main")

        if rtype in ("profile.bind", "llm.request", "usage.record"):
            alias = rec.get("modelAlias") or rec.get("model") or ""
            if isinstance(alias, str) and alias:
                current_model[agent_id] = alias
                if rtype == "usage.record":
                    for k, open_rec in open_steps.items():
                        if k[0] == agent_id and not open_rec.model:
                            open_rec.model = alias
            if rtype == "usage.record":
                u_obj = rec.get("usage") if isinstance(rec.get("usage"), dict) else rec
                raw_cost = rec.get("costUSD")
                if raw_cost is None:
                    raw_cost = rec.get("cost_usd")
                if raw_cost is None:
                    raw_cost = rec.get("cost")
                cost_val = (
                    float(raw_cost)
                    if isinstance(raw_cost, (int, float))
                    and not isinstance(raw_cost, bool)
                    and raw_cost > 0
                    else None
                )
                u = parse_usage_dict(u_obj, cost_usd=cost_val)
                if u is not None:
                    open_for_agent = [v for k, v in open_steps.items() if k[0] == agent_id]
                    if open_for_agent:
                        _attach_usage(open_for_agent[-1], u)
                    else:
                        target = last_assistant.get(agent_id)
                        if target is not None:
                            # Kimi emits identical usage on both `step.end` and the
                            # immediately following `usage.record` (usageScope=turn);
                            # skip the duplicate instead of double-counting it.
                            prev_sig = step_end_usage.pop(id(target), None)
                            if prev_sig is None or prev_sig != _usage_sig(u):
                                _attach_usage(target, u)
            continue

        if rtype in ("agent.message.appended", "context.append_message"):
            envelope = rec.get("message")
            if not isinstance(envelope, dict):
                continue
            msg = (
                envelope.get("message")
                if rtype == "agent.message.appended"
                else envelope
            )
            if not isinstance(msg, dict):
                continue
            role = msg.get("role")
            if role not in ("user", "assistant"):
                continue
            if role == "user":
                # A new user turn settles any earlier step that never got step.end.
                close_agent_steps(agent_id)
            texts: list[str] = []
            thinks: list[str] = []
            content = msg.get("content")
            if isinstance(content, str):
                texts.append(content)
            elif isinstance(content, list):
                for block in content:
                    if not isinstance(block, dict):
                        continue
                    if block.get("type") == "text" and isinstance(block.get("text"), str):
                        texts.append(block["text"])
                    elif block.get("type") == "think" and isinstance(block.get("think"), str):
                        thinks.append(block["think"])
            ts_ms = parse_iso_ms(envelope.get("createdAt")) or ts
            record = MessageRecord(
                agent=agent,
                session_id=session.session_id,
                ts_ms=ts_ms,
                role=role,
                text="\n".join(t for t in texts if t),
                reasoning="\n".join(t for t in thinks if t),
                locator={"kind": "jsonl", "path": path, "line": line_no},
                subagent=subagent,
                subagent_id=sub_id,
                cwd=session.cwd,
                model=current_model.get(agent_id, ""),
            )
            pending.append(record)
            if include_raw:
                raw_by_line[line_no] = rec
            if role == "assistant":
                last_assistant[agent_id] = record

        elif rtype == "context.append_loop_event":
            event = rec.get("event")
            if not isinstance(event, dict):
                continue
            etype = event.get("type")
            has_step = event.get("turnId") is not None or event.get("step") is not None
            key = step_key(event, agent_id)
            if etype == "step.begin":
                start_step(event, agent_id, ts, line_no, offset, rec)
            elif etype == "content.part":
                target = open_steps.get(key) if has_step else last_assistant.get(agent_id)
                if target is None and has_step:
                    target = start_step(event, agent_id, ts, line_no, offset, rec)
                part = event.get("part") or {}
                if target is not None and isinstance(part, dict):
                    text = part.get("text") if part.get("type") == "text" else ""
                    thinking = part.get("think") if part.get("type") == "think" else ""
                    if isinstance(text, str) and text:
                        target.text = "\n".join(x for x in (target.text, text) if x)
                    if isinstance(thinking, str) and thinking:
                        target.reasoning = "\n".join(
                            x for x in (target.reasoning, thinking) if x
                        )
            elif etype == "tool.call":
                call_id = str(event.get("toolCallId") or "")
                raw_args = event.get("args")
                call = ToolCall(
                    name=str(event.get("name") or ""),
                    input_summary=summarize_input(raw_args),
                    input=None if for_index else raw_args,
                    call_id=call_id,
                )
                target = open_steps.get(key) if has_step else last_assistant.get(agent_id)
                if target is None and has_step:
                    target = start_step(event, agent_id, ts, line_no, offset, rec)
                if target is not None:
                    target.tools.append(call)
                if call_id:
                    last_call[call_id] = call
            elif etype == "tool.result":
                from .. import model

                call = last_call.get(str(event.get("toolCallId") or ""))
                result = event.get("result")
                if isinstance(result, dict):
                    raw_out = result.get("output")
                    if raw_out is None and result.get("error"):
                        raw_out = f"error: {result.get('error')}"
                    output = str(raw_out or "")
                    is_err = bool(
                        result.get("isError") or result.get("is_error") or event.get("isError")
                    )
                elif isinstance(result, str):
                    output = result
                    is_err = bool(event.get("isError"))
                else:
                    output = ""
                    is_err = bool(event.get("isError"))
                if for_index and model.TOOL_OUTPUT_CAP:
                    output = output[: model.TOOL_OUTPUT_CAP]
                if call is not None:
                    call.output = output
                    call.result_preview = output[:500]
                    if is_err:
                        call.is_error = True
                else:
                    target = last_assistant.get(agent_id)
                    if target is not None and output:
                        target.tool_results.append({"preview": output[:500]})
            elif etype == "step.end":
                record = open_steps.pop(key, None)
                step_offsets.pop(key, None)
                model_name = str(event.get("model") or "")
                if model_name:
                    current_model[agent_id] = model_name
                    if record is not None:
                        record.model = model_name
                if record is not None and record.usage is None and event.get("usage"):
                    step_u = parse_usage_dict(event.get("usage"))
                    if step_u is not None:
                        _attach_usage(record, step_u)
                        step_end_usage[id(record)] = _usage_sig(step_u)
                if record is not None:
                    if record.text or record.reasoning or record.tools:
                        pending.append(record)
                    elif last_assistant.get(agent_id) is record:
                        previous = next(
                            (r for r in reversed(pending) if r.role == "assistant"), None
                        )
                        if previous is None:
                            last_assistant.pop(agent_id, None)
                        else:
                            last_assistant[agent_id] = previous
                update_rewind()
    if out_models is not None:
        out_models.clear()
        out_models.update(current_model)
    if not for_index or marks is None:
        pending.extend(
            rec for rec in open_steps.values() if rec.text or rec.reasoning or rec.tools
        )
    yield from flush()


class KimiProvider(Provider):
    name = "kimi"
    kind = "jsonl"
    supports_append = True

    def discover(self) -> list[SessionMeta]:
        sessions_root = self.root / "sessions"
        if not sessions_root.is_dir():
            return []
        out: list[SessionMeta] = []
        for state_file in sorted(sessions_root.glob("*/*/state.json")):
            try:
                data = orjson.loads(state_file.read_bytes().removeprefix(b"\xef\xbb\xbf"))
            except (OSError, orjson.JSONDecodeError):
                continue
            if not isinstance(data, dict):
                continue
            session_dir = state_file.parent
            sources: list[str] = []
            agents = data.get("agents") or {}
            for agent_name in agents if isinstance(agents, dict) else []:
                wire = session_dir / "agents" / str(agent_name) / "wire.jsonl"
                if wire.is_file():
                    sources.append(str(wire))
            if not sources:
                for wire in sorted(session_dir.glob("agents/*/wire.jsonl")):
                    sources.append(str(wire))
            # main stream first
            sources.sort(key=lambda p: 0 if Path(p).parent.name == "main" else 1)
            out.append(
                SessionMeta(
                    agent=self.name,
                    session_id=str(data.get("id") or session_dir.name),
                    title=str(data.get("title") or ""),
                    cwd=str(data.get("cwd") or data.get("workDir") or ""),
                    file_path=str(session_dir),
                    first_ts=parse_iso_ms(data.get("createdAt")),
                    last_ts=parse_iso_ms(data.get("updatedAt")),
                    sources=sources,
                )
            )
        return out

    def _subagent_flag(self, path: str) -> bool:
        return Path(path).parent.name != "main"

    def scan_source(
        self,
        path: str,
        session: SessionMeta,
        state: dict | None,
        emit: Callable[[MessageRecord], None],
    ) -> dict:
        state = state or {}
        offset, line_no = int(state.get("offset", 0)), int(state.get("line", 0))
        rewind_line = int(state.get("rewind_line", 0))
        if rewind_line:
            offset, line_no = int(state.get("rewind_offset", 0)), rewind_line - 1
        subagent = self._subagent_flag(path)
        marks: dict[str, int] = {"end_offset": offset, "end_line": line_no}
        saved_models = state.get("models")
        models: dict[str, str] = (
            {str(k): str(v) for k, v in saved_models.items() if isinstance(v, str) and v}
            if isinstance(saved_models, dict)
            else {}
        )

        def line_iter():
            nonlocal line_no
            with open(path, "rb") as fh:
                fh.seek(offset)
                while True:
                    start = fh.tell()
                    raw = fh.readline()
                    if not raw or not raw.endswith(b"\n"):
                        break
                    line_no += 1
                    yield line_no, start, raw

        for rec in _parse_events(
            line_iter(),
            agent=self.name,
            path=path,
            session=session,
            subagent=subagent,
            for_index=True,
            include_raw=False,
            marks=marks,
            initial_models=models,
            out_models=models,
        ):
            if rec.text or rec.reasoning or rec.tools:
                emit(rec)
        return {
            "offset": marks["end_offset"],
            "line": marks["end_line"],
            **({"rewind_offset": marks["rewind_offset"], "rewind_line": marks["rewind_line"]}
               if marks.get("rewind_line") else {}),
            **({"models": models} if models else {}),
        }

    def iter_messages(
        self, session: SessionMeta, include_raw: bool = False
    ) -> Iterator[MessageRecord | tuple[MessageRecord, dict]]:
        for source in session.sources:
            yield from _parse_events(
                _iter_wire_lines(source),
                agent=self.name,
                path=source,
                session=session,
                subagent=self._subagent_flag(source),
                for_index=False,
                include_raw=include_raw,
            )

    def read_raw(self, locator: dict[str, Any]) -> dict[str, Any]:
        for idx, _offset, raw in _iter_wire_lines(locator["path"]):
            if idx == int(locator.get("line", 0)):
                if idx == 1:
                    raw = raw.removeprefix(b"\xef\xbb\xbf")
                return orjson.loads(raw)
        raise KeyError(f"line {locator.get('line')} not found in {locator['path']}")
