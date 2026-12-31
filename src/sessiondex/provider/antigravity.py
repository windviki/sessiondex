"""Antigravity CLI (``agy``) session provider (``~/.gemini/antigravity-cli``).

Layout::

    brain/<conversation-uuid>/.system_generated/logs/
        transcript_full.jsonl          # one JSON step per line, untruncated
        transcript.jsonl               # same steps with long fields clipped
    annotations/<conversation-uuid>.pbtxt     # title:"..." fallback
    conversation_summaries.db         # one row per conversation

Each transcript line is a step, told apart by ``source`` / ``type``:

* ``USER_EXPLICIT`` / ``USER_INPUT`` -- ``content`` wraps the prompt in
  ``<USER_REQUEST>`` tags and appends CLI-generated metadata after it.
* ``MODEL`` / ``PLANNER_RESPONSE`` -- ``model``, ``thinking``, ``tool_calls``
  (``args`` is a JSON object or a JSON-encoded string) and, on a final
  answer, ``content``.
* ``MODEL`` / ``GENERIC`` -- one tool output per line, in the order of the
  ``tool_calls`` of the planner response right before it.
* ``SYSTEM`` / ``SYSTEM_MESSAGE`` -- messages passed between agents; in a
  subagent conversation the first one carries the task delegated by the
  parent (``[Message] ... sender=<parent> ... content=...``).

Every conversation owns a directory, subagents (``invoke_subagent``)
included, so each one is a session. The summaries database supplies the
title, the workspace and the parent link; without it a conversation still
indexes, only untitled and not flagged as a subagent.

``agy conversations clean`` removes a conversation's database and its
summaries row but leaves its ``brain/`` directory behind, so a transcript
alone does not mean the conversation still exists: without a database, a
conversation is only indexed while the summaries database is unreadable or
lists it.
"""
from __future__ import annotations

import os
import re
import sqlite3
from pathlib import Path
from typing import Any, Callable, Iterator

import orjson

from ..config import _home, default_provider_paths
from ..model import MessageRecord, SessionMeta, ToolCall
from .base import Provider, file_uri_path, parse_iso_ms, parse_usage_dict, summarize_input
from .sqlite_provider import _open_snapshot, sqlite_readonly_uri

_USER_REQUEST = re.compile(r"<USER_REQUEST>\n?(.*?)\n?</USER_REQUEST>", re.S)
_TASK_MESSAGE = re.compile(
    r"\[Message\] timestamp=\S+ sender=(\S+) priority=\S+\s+content=(.*)", re.S
)
_MESSAGE_END = re.compile(r"\s*</SYSTEM_MESSAGE>\s*$")
_ANNOTATION_TITLE = re.compile(r'^title:"((?:[^"\\]|\\.)*)"', re.M)
_STEP_OUTPUT_POINTER = re.compile(
    r"(?:file://[^\s'\"<>]*|[^\s'\"<>]*)?\.system_generated[/\\]steps[/\\](\d+)[/\\]output\.txt"
)

#: Antigravity tool arguments are PascalCase. Lowercased keys let the shared
#: input summary find ``prompt`` / ``name`` / ``description``; these few are
#: renamed to the generic keys so a call reads as a command or a file path
#: instead of a JSON dump.
_ARG_KEYS = {
    "commandline": "command",
    "path": "file_path",
    "target": "pattern",
    "message": "prompt",
}


def _text(value: Any) -> str:
    return value if isinstance(value, str) else ""


def resolve_step_output_file(brain_dir: Path, content: str) -> str | None:
    """Hydrate truncated Antigravity tool outputs from ``brain_dir`` (read-only).

    Antigravity's ``transcript_full.jsonl`` truncates large tool outputs (~10 KB)
    and embeds a pointer to ``.system_generated/steps/<n>/output.txt``. When
    *content* references such a step output file and it exists safely inside
    *brain_dir*, return its full UTF-8 text; otherwise return ``None``.
    """
    if not isinstance(content, str) or "output.txt" not in content:
        return None
    match = _STEP_OUTPUT_POINTER.search(content[:2048])
    if not match:
        return None
    step_num = match.group(1)
    base = Path(brain_dir)
    target = base / ".system_generated" / "steps" / step_num / "output.txt"
    try:
        resolved_base = base.resolve()
        resolved_target = target.resolve()
        if not resolved_target.is_relative_to(resolved_base):
            return None
        if not resolved_target.is_file():
            return None
        return resolved_target.read_text(encoding="utf-8", errors="replace")
    except OSError:
        return None


def _user_text(content: str) -> str:
    """The prompt as typed: the ``<USER_REQUEST>`` body without the metadata
    the CLI appends (current time, skill bodies, setting changes)."""
    match = _USER_REQUEST.search(content)
    return (match.group(1) if match else content).strip()


def _tool_args(args: Any) -> Any:
    if isinstance(args, str):
        try:
            args = orjson.loads(args)
        except orjson.JSONDecodeError:
            return {"input": args}
    if isinstance(args, dict):
        return {_ARG_KEYS.get(k.lower(), k.lower()): v for k, v in args.items()}
    return args


def _read_lines(path: str, offset: int, line_no: int) -> Iterator[tuple[int, int, bytes]]:
    """Yield ``(line_no, byte_offset, raw)`` for every complete line from
    *offset* on; a partially written trailing line waits for the next scan."""
    try:
        fh = open(path, "rb")
    except OSError:
        return
    with fh:
        fh.seek(offset)
        while True:
            start = fh.tell()
            raw = fh.readline()
            if not raw or not raw.endswith(b"\n"):
                return
            line_no += 1
            yield line_no, start, raw


def _parse_transcript(
    lines: Iterator[tuple[int, int, bytes]],
    *,
    agent: str,
    path: str,
    session: SessionMeta,
    for_index: bool,
    include_raw: bool,
    marks: dict[str, int] | None = None,
) -> Iterator[MessageRecord | tuple[MessageRecord, dict]]:
    """Normalize transcript steps.

    A planner response with tool calls is held back until the ``GENERIC``
    lines carrying its tool outputs have been attached to the calls that
    issued them. *marks*, when given, reports the byte offset and line of the
    last line read (``end_offset`` / ``end_line``) and, if the file ends
    while outputs are still outstanding, where that planner response starts
    (``rewind_offset`` / ``rewind_line``).
    """
    marks = marks if marks is not None else {}
    waiting: MessageRecord | None = None
    waiting_raw: dict = {}
    waiting_calls: list[ToolCall] = []

    def keep(record: MessageRecord, raw: dict) -> list:
        if for_index and not record.text and not record.reasoning and not record.tools:
            return []
        return [(record, raw)] if include_raw else [record]

    def close_waiting(settled: bool = True) -> list:
        """Emit the response being waited on. *settled* says its outputs are
        all in (or will never come); at end of file it is emitted as is and
        the rewind mark stays so the next scan replays it."""
        nonlocal waiting, waiting_calls
        if waiting is None:
            return []
        record, raw = waiting, waiting_raw
        waiting, waiting_calls = None, []
        if settled:
            marks["rewind_offset"], marks["rewind_line"] = 0, 0
        return keep(record, raw)

    for line_no, offset, raw in lines:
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
        common = {
            "agent": agent,
            "session_id": session.session_id,
            "ts_ms": parse_iso_ms(rec.get("created_at")),
            "locator": {"kind": "jsonl", "path": path, "line": line_no},
            "subagent": session.subagent,
            "cwd": session.cwd,
        }
        if rtype == "PLANNER_RESPONSE":
            yield from close_waiting()
            calls = []
            for call in rec.get("tool_calls") or []:
                if isinstance(call, dict):
                    raw_args = call.get("args")
                    parsed_args = None
                    if not for_index:
                        if isinstance(raw_args, str):
                            try:
                                parsed_args = orjson.loads(raw_args)
                            except orjson.JSONDecodeError:
                                parsed_args = raw_args
                        else:
                            parsed_args = raw_args
                    calls.append(
                        ToolCall(
                            name=str(call.get("name") or ""),
                            input_summary=summarize_input(_tool_args(raw_args)),
                            input=parsed_args,
                            call_id=str(call.get("id") or ""),
                        )
                    )
            record = MessageRecord(
                role="assistant",
                text=_text(rec.get("content")),
                reasoning=_text(rec.get("thinking")),
                tools=calls,
                model=str(rec.get("model") or ""),
                usage=parse_usage_dict(rec, input_includes_cache=False),
                **common,
            )
            if calls:
                # a separate queue: popping from it must not drain record.tools
                waiting, waiting_raw, waiting_calls = record, rec, list(calls)
                marks["rewind_offset"], marks["rewind_line"] = offset, line_no
            else:
                yield from keep(record, rec)
        elif rtype == "GENERIC":
            output = _text(rec.get("content"))
            error = _text(rec.get("error"))
            is_err = False
            if not output and error:
                output = f"error: {error}"
                is_err = True
            if waiting_calls:
                from .. import model

                if for_index and model.TOOL_OUTPUT_CAP:
                    output = output[: model.TOOL_OUTPUT_CAP]
                call = waiting_calls.pop(0)
                call.output = output
                call.result_preview = output[:500]
                if is_err:
                    call.is_error = True
                if not waiting_calls:
                    yield from close_waiting()
            elif output and waiting is not None and not for_index:
                # an output with no call left to attach to
                waiting.tool_results.append({"preview": output[:500]})
        elif rtype == "USER_INPUT":
            yield from close_waiting()
            yield from keep(
                MessageRecord(role="user", text=_user_text(_text(rec.get("content"))), **common),
                rec,
            )
        elif rtype == "SYSTEM_MESSAGE" and rec.get("source") == "SYSTEM" and session.subagent:
            # The task a subagent was spawned with is the closest thing to a
            # user turn it has, so it stays searchable as one.
            task = _TASK_MESSAGE.search(_text(rec.get("content")))
            if task and task.group(1) != session.session_id:
                yield from close_waiting()
                # drop the closing tag of the wrapper the CLI puts around it
                body = _MESSAGE_END.sub("", task.group(2)).strip()
                yield from keep(MessageRecord(role="user", text=body, **common), rec)
        # system notices, errors and other steps carry no conversation text
    yield from close_waiting(settled=False)


def _workspace(raw: Any) -> str:
    """First ``file://`` workspace URI of a summaries row, as a path."""
    try:
        uris = orjson.loads(raw) if isinstance(raw, (str, bytes)) else raw
    except orjson.JSONDecodeError:
        return ""
    for uri in uris if isinstance(uris, list) else []:
        path = file_uri_path(uri)
        if path:
            return path
    return ""


class AntigravityProvider(Provider):
    name = "antigravity"
    kind = "jsonl"
    supports_append = True

    def __init__(self, root: Path | str | None = None, cache_dir: Path | None = None):
        if root is None:
            root = default_provider_paths()["antigravity"]
        super().__init__(root)
        self.cache_dir = cache_dir

    def _extra_roots(self) -> list[Path]:
        """Also discover ~/.gemini/antigravity when using the default CLI root."""
        if os.environ.get("SESSIONDEX_ANTIGRAVITY_DIR") or os.environ.get(
            "SESSIONDEX_PROVIDERS_DIR"
        ):
            return []
        default_root = default_provider_paths().get("antigravity")
        if default_root is None:
            return []
        try:
            if Path(self.root).resolve() != Path(default_root).resolve():
                return []
        except OSError:
            return []
        alt = _home() / ".gemini" / "antigravity"
        if not alt.is_dir():
            return []
        try:
            if alt.resolve() == Path(self.root).resolve():
                return []
        except OSError:
            return []
        return [alt]

    def _roots(self) -> list[Path]:
        return [self.root] + self._extra_roots()

    def has_storage(self) -> bool:
        return self.root.exists() or bool(self._extra_roots())

    def _logs_dir(self, conv_dir: Path) -> Path:
        return conv_dir / ".system_generated" / "logs"

    def _summaries(self, root: Path | None = None) -> dict[str, dict] | None:
        """Per-conversation title / workspace / parent link, or None when the
        database cannot be read. It belongs to a running CLI/App, so it is
        opened read-only with an optional snapshot fallback for stale WALs;
        any failure (locked, missing, a newer schema) yields no metadata."""
        base = self.root if root is None else root
        db = base / "conversation_summaries.db"
        if not db.is_file():
            return None
        query = (
            "SELECT conversation_id, title, workspace_uris, parent_conversation_id"
            " FROM conversation_summaries"
        )
        rows = None
        conn: sqlite3.Connection | None = None
        try:
            conn = sqlite3.connect(sqlite_readonly_uri(db), uri=True, timeout=5)
            conn.execute("PRAGMA busy_timeout=3000")
            rows = conn.execute(query).fetchall()
        except sqlite3.DatabaseError:
            if conn is not None:
                conn.close()
                conn = None
            if self.cache_dir is None:
                return None
            try:
                conn = _open_snapshot(db, self.cache_dir)
                rows = conn.execute(query).fetchall()
            except (sqlite3.Error, OSError):
                return None
        except sqlite3.Error:
            return None
        finally:
            if conn is not None:
                conn.close()
        return {
            str(row[0]): {
                "title": str(row[1] or ""),
                "cwd": _workspace(row[2]),
                "subagent": bool(row[3]),
                "parent_session_id": str(row[3] or ""),
            }
            for row in rows
        }

    def _exists(
        self,
        conv_id: str,
        summaries: dict[str, dict] | None,
        root: Path | None = None,
    ) -> bool:
        """Whether the CLI still lists the conversation. The database it
        streams steps from is the certain sign; the summaries list is the
        fallback for a conversation whose database has not been created yet."""
        base = self.root if root is None else root
        if (base / "conversations" / f"{conv_id}.db").is_file():
            return True
        return summaries is None or conv_id in summaries

    def _annotation_title(self, conv_id: str, root: Path | None = None) -> str:
        base = self.root if root is None else root
        try:
            text = (base / "annotations" / f"{conv_id}.pbtxt").read_text(
                encoding="utf-8", errors="replace"
            )
        except OSError:
            return ""
        match = _ANNOTATION_TITLE.search(text)
        if not match:
            return ""
        try:
            return str(orjson.loads(f'"{match.group(1)}"'))
        except orjson.JSONDecodeError:
            return match.group(1)

    def discover(self) -> list[SessionMeta]:
        by_id: dict[str, tuple[int, SessionMeta]] = {}
        for root in self._roots():
            brain = root / "brain"
            if not brain.is_dir():
                continue
            summaries = self._summaries(root)
            for conv_dir in sorted(brain.iterdir()):
                if not conv_dir.is_dir() or not self._exists(
                    conv_dir.name, summaries, root
                ):
                    continue
                logs = self._logs_dir(conv_dir)
                # the clipped transcript only stands in when the full one is absent
                source = next(
                    (
                        logs / name
                        for name in ("transcript_full.jsonl", "transcript.jsonl")
                        if (logs / name).is_file()
                    ),
                    None,
                )
                if source is None:
                    continue
                try:
                    mtime_ns = source.stat().st_mtime_ns
                except OSError:
                    mtime_ns = 0
                info = (summaries or {}).get(conv_dir.name, {})
                meta = SessionMeta(
                    agent=self.name,
                    session_id=conv_dir.name,
                    title=info.get("title")
                    or self._annotation_title(conv_dir.name, root),
                    cwd=info.get("cwd", ""),
                    file_path=str(source),
                    subagent=bool(info.get("subagent")),
                    parent_session_id=str(info.get("parent_session_id") or ""),
                    sources=[str(source)],
                )
                existing = by_id.get(conv_dir.name)
                if existing is None or mtime_ns > existing[0]:
                    if existing is not None:
                        if not meta.title and existing[1].title:
                            meta.title = existing[1].title
                        if not meta.cwd and existing[1].cwd:
                            meta.cwd = existing[1].cwd
                        if not meta.subagent and existing[1].subagent:
                            meta.subagent = existing[1].subagent
                        if not meta.parent_session_id and existing[1].parent_session_id:
                            meta.parent_session_id = existing[1].parent_session_id
                    by_id[conv_dir.name] = (mtime_ns, meta)
                else:
                    if not existing[1].title and meta.title:
                        existing[1].title = meta.title
                    if not existing[1].cwd and meta.cwd:
                        existing[1].cwd = meta.cwd
                    if not existing[1].subagent and meta.subagent:
                        existing[1].subagent = meta.subagent
                    if not existing[1].parent_session_id and meta.parent_session_id:
                        existing[1].parent_session_id = meta.parent_session_id
        return [item[1] for item in by_id.values()]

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
            # The last scan ended between a planner response and the tool
            # outputs that belong to it: replay from that response so its
            # calls get their outputs. Records are keyed by line, so the
            # replayed ones replace themselves.
            offset, line_no = int(state.get("rewind_offset", 0)), rewind_line - 1
        marks: dict[str, int] = {"end_offset": offset, "end_line": line_no}
        for rec in _parse_transcript(
            _read_lines(path, offset, line_no),
            agent=self.name,
            path=path,
            session=session,
            for_index=True,
            include_raw=False,
            marks=marks,
        ):
            if rec.ts_ms and not session.first_ts:
                session.first_ts = rec.ts_ms
            if rec.ts_ms and rec.ts_ms > session.last_ts:
                session.last_ts = rec.ts_ms
            emit(rec)
        return {
            "offset": marks["end_offset"],
            "line": marks["end_line"],
            **({"rewind_offset": marks["rewind_offset"], "rewind_line": marks["rewind_line"]}
               if marks.get("rewind_line") else {}),
        }

    def iter_messages(
        self, session: SessionMeta, include_raw: bool = False
    ) -> Iterator[MessageRecord | tuple[MessageRecord, dict]]:
        for source in session.sources or ([session.file_path] if session.file_path else []):
            yield from _parse_transcript(
                _read_lines(source, 0, 0),
                agent=self.name,
                path=source,
                session=session,
                for_index=False,
                include_raw=include_raw,
            )

    def read_raw(self, locator: dict[str, Any]) -> dict[str, Any]:
        path = locator["path"]
        want = int(locator.get("line", 0))
        for line_no, _offset, raw in _read_lines(path, 0, 0):
            if line_no == want:
                if line_no == 1:
                    raw = raw.removeprefix(b"\xef\xbb\xbf")
                return orjson.loads(raw)
        raise KeyError(f"line {want} not found in {path}")
