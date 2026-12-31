"""VS Code Copilot / Copilot CLI session provider.

Two local stores are covered:

* **VS Code Copilot Chat** — a JSONL patch stream or a complete JSON snapshot
  per conversation under ``<workspaceStorage>/<hash>/chatSessions/`` (Windows:
  ``%APPDATA%/Code/User/workspaceStorage/...``; macOS:
  ``~/Library/Application Support/Code/User/workspaceStorage/...``; Linux:
  ``~/.config/Code/User/workspaceStorage/...``). Each JSONL line is a patch op
  (``kind`` 0 = initial state, 1 = set, 2 = push/truncate, 3 = delete).
  A conversation is rebuilt by replaying the ops: ``requests[]`` holds the
  user ``message`` and
  the assistant ``response`` items (thinking, streamed text chunks, tool
  invocations).  The workspace folder comes from the sibling
  ``workspace.json``.
* **Copilot agent host / CLI events** — ``~/.copilot/session-state/<uuid>/``
  with a sibling ``workspace.yaml`` and an append-only ``events.jsonl``
  (``session.start``, ``user.message``, ``assistant.message``,
  ``tool.execution_complete``, ...).

Everything is opened read-only. Chat sources are re-parsed in full when they
change; unchanged files are skipped by the scanner watermark. Large unrelated
patch lines (e.g. a request's ``result``/``outputBuffer`` metadata) are skipped
without JSON parsing.
"""
from __future__ import annotations

import json
import os
import re
import unicodedata
from pathlib import Path
from typing import Any, Callable, Iterator
from urllib.parse import unquote, urlsplit

import orjson

from .. import model
from ..config import _home, default_provider_paths
from ..model import MessageRecord, SessionMeta, ToolCall, UsageStats
from .base import Provider, file_uri_path, parse_iso_ms, parse_usage_dict, summarize_input

_PROMPT_TOKENS_RE = re.compile(rb'"promptTokens"\s*:\s*(\d+)')
_OUTPUT_TOKENS_RE = re.compile(rb'"outputTokens"\s*:\s*(\d+)')
_COMPLETION_TOKENS_RE = re.compile(rb'"completionTokens"\s*:\s*(\d+)')
_CACHE_READ_RE = re.compile(rb'"cacheReadTokens"\s*:\s*(\d+)')
_CACHE_WRITE_RE = re.compile(rb'"cacheWriteTokens"\s*:\s*(\d+)')
_COST_RE = re.compile(rb'"cost"\s*:\s*([0-9]+(?:\.[0-9]+)?)')
_DETAILS_RE = re.compile(rb'"details"\s*:\s*"((?:[^"\\]|\\.)*)"')
_MODEL_DETAILS_SEP_RE = re.compile(r"\s*[•·|]\s*")
_MAX_RESULT_PARSE_BYTES = 8 * 1024 * 1024

_HEADER_BYTES = 262144
_TAIL_BYTES = 65536
_SESSION_ID_RE = re.compile(rb'"sessionId"\s*:\s*"([^"\\]+)"')
_CREATION_RE = re.compile(rb'"creationDate"\s*:\s*(\d+)')
_CUSTOM_TITLE_RE = re.compile(rb'"customTitle"\s*:\s*"((?:[^"\\]|\\.)*)"')
_CUSTOM_TITLE_PATCH_RE = re.compile(
    rb'"k"\s*:\s*\[\s*"customTitle"\s*\]\s*,\s*"v"\s*:\s*"((?:[^"\\]|\\.)*)"'
)
_KIND1_KEY_RE = re.compile(
    rb'^\{\s*"kind"\s*:\s*1\s*,\s*"k"\s*:\s*(\[[^\]]{1,200}\])'
)


def _vscode_user_dirs(home: Path) -> list[Path]:
    """Default VS Code (and compatible forks) User data directories."""
    isolated = bool(os.environ.get("SESSIONDEX_FAKE_HOME"))
    xdg_config = None if isolated else os.environ.get("XDG_CONFIG_HOME")
    xdg_data = None if isolated else os.environ.get("XDG_DATA_HOME")
    appdata_env = None if isolated else os.environ.get("APPDATA")
    config_home = Path(xdg_config).expanduser() if xdg_config else home / ".config"
    data_home = Path(xdg_data).expanduser() if xdg_data else home / ".local" / "share"
    appdata = Path(appdata_env).expanduser() if appdata_env else home / "AppData" / "Roaming"
    dirs: list[Path] = []
    for base in (home / "Library" / "Application Support", config_home, appdata):
        for edition in ("Code", "Code - Insiders", "Code - Exploration", "VSCodium"):
            dirs.append(base / edition / "User")
    # Linux code-server and VS Code Remote Server user data directories
    dirs.append(data_home / "code-server" / "User")
    dirs.append(home / ".vscode-server" / "data" / "User")
    dirs.append(home / ".vscode-server-insiders" / "data" / "User")
    portable = None if isolated else os.environ.get("VSCODE_PORTABLE")
    if portable:
        dirs.append(Path(portable).expanduser() / "user-data" / "User")
    return list(dict.fromkeys(dirs))


def _vscode_workspace_storage_dirs(home: Path) -> list[Path]:
    """Default VS Code (and compatible forks) workspaceStorage directories."""
    return [user_dir / "workspaceStorage" for user_dir in _vscode_user_dirs(home)]


def _uri_path(value: Any) -> str:
    return file_uri_path(value)


def _normalize_vscode_path(value: Any) -> str:
    if not isinstance(value, str) or not value:
        return ""
    if len(value) >= 3 and value[0] == "/" and value[1].isalpha() and value[2] == ":":
        return value[1:]
    return value


def _workspace_cwd(chat_file: Path) -> str:
    """cwd from workspaceStorage/<hash>/workspace.json (or meta.json fallback)
    next to chatSessions/."""
    if chat_file.parent.name == "emptyWindowChatSessions":
        return ""
    ws_dir = chat_file.parent.parent
    try:
        obj = json.loads((ws_dir / "workspace.json").read_text(encoding="utf-8-sig"))
    except (OSError, ValueError):
        obj = None
    if isinstance(obj, dict):
        for key in ("folder", "workspace"):
            val = obj.get(key)
            cwd = _uri_path(val)
            if not cwd and isinstance(val, str) and val.lower().startswith("vscode-remote://"):
                try:
                    cwd = _normalize_vscode_path(unquote(urlsplit(val).path))
                    if cwd and not cwd.isascii():
                        cwd = unicodedata.normalize("NFC", cwd)
                except (TypeError, ValueError):
                    cwd = ""
            if cwd:
                return cwd
    # Fallback for code-server workspaceStorage/<hash>/meta.json
    try:
        meta = json.loads((ws_dir / "meta.json").read_text(encoding="utf-8-sig"))
    except (OSError, ValueError):
        return ""
    if isinstance(meta, dict):
        for key in ("folder", "workspace"):
            val = meta.get(key)
            cwd = _uri_path(val)
            if cwd:
                return cwd
            if isinstance(val, str) and val.strip():
                return _normalize_vscode_path(val.strip())
        for key in ("name", "id"):
            val = meta.get(key)
            if isinstance(val, str) and val.strip():
                return val.strip()
    return ""


def _parse_workspace_yaml(path: Path) -> dict[str, str]:
    out: dict[str, str] = {}
    try:
        text = path.read_text(encoding="utf-8-sig", errors="replace")
    except OSError:
        return out
    for line in text.splitlines():
        if ":" not in line or line.lstrip().startswith("#"):
            continue
        key, value = line.split(":", 1)
        out[key.strip()] = value.strip().strip('"').strip("'")
    return out


def _text_of(value: Any) -> str:
    if isinstance(value, str):
        return value
    if isinstance(value, dict):
        v = value.get("value")
        if isinstance(v, str):
            return v
    return ""


def _tool_message_text(item: dict) -> str:
    for key in ("pastTenseMessage", "invocationMessage"):
        text = _text_of(item.get(key))
        if text:
            return text
    return ""


def _uri_from_item(item: dict) -> str:
    for key in ("pastTenseMessage", "invocationMessage"):
        msg = item.get(key)
        if not isinstance(msg, dict):
            continue
        uris = msg.get("uris")
        if isinstance(uris, dict):
            for value in uris.values():
                if isinstance(value, dict):
                    path = _normalize_vscode_path(value.get("path") or value.get("fsPath"))
                    if path:
                        return path
    return ""


def _inline_ref_text(item: dict) -> str:
    ref = item.get("inlineReference")
    if not isinstance(ref, dict):
        return ""
    name = ref.get("name")
    if isinstance(name, str) and name:
        return name
    loc = ref.get("location")
    if isinstance(loc, dict):
        uri = loc.get("uri")
        if isinstance(uri, dict):
            path = uri.get("path") or uri.get("fsPath")
            if isinstance(path, str) and path:
                return Path(path).name or path
    path = ref.get("path") or ref.get("fsPath")
    if isinstance(path, str) and path:
        return Path(path).name or path
    return ""


def _result_details_text(details: Any) -> str:
    if isinstance(details, dict):
        details = details.get("output")
    if isinstance(details, (str, dict)):
        details = [details]
    if not isinstance(details, list):
        return ""
    lines: list[str] = []
    for entry in details[:5000]:
        if isinstance(entry, str):
            lines.append(entry)
            continue
        if not isinstance(entry, dict):
            continue
        for key in ("value", "text"):
            text = entry.get(key)
            if isinstance(text, str) and text:
                lines.append(text)
                break
        else:
            path = entry.get("fsPath") or entry.get("path")
            if not path and isinstance(entry.get("uri"), dict):
                path = entry["uri"].get("fsPath") or entry["uri"].get("path")
            rng = entry.get("range")
            if isinstance(path, str) and path:
                if isinstance(rng, dict) and rng.get("startLineNumber") is not None:
                    lines.append(f"{path}:{rng.get('startLineNumber')}")
                else:
                    lines.append(path)
    return "\n".join(lines)


def _make_tool(item: dict, for_index: bool) -> ToolCall:
    tsd = item.get("toolSpecificData")
    if not isinstance(tsd, dict):
        tsd = {}
    kind = tsd.get("kind")
    tool_id = str(item.get("toolId") or kind or "tool")
    call_id = str(item.get("toolCallId") or "")
    args: Any = None
    if kind == "terminal":
        cmd = tsd.get("commandLine")
        command = ""
        if isinstance(cmd, dict):
            command = (
                cmd.get("forDisplay") or cmd.get("original") or cmd.get("toolEdited") or ""
            )
        args = {"command": str(command)}
        cwd = tsd.get("cwd")
        if isinstance(cwd, dict):
            path = _normalize_vscode_path(cwd.get("path") or cwd.get("fsPath"))
            if path:
                args["cwd"] = path
    elif kind == "subagent":
        args = {
            "prompt": str(tsd.get("prompt") or ""),
            "description": str(tsd.get("description") or ""),
            "name": str(tsd.get("agentName") or ""),
        }
    elif kind == "todoList":
        todos = tsd.get("todoList") or []
        titles = [
            str(t.get("title") or "")
            for t in todos
            if isinstance(t, dict) and t.get("title")
        ]
        args = {"name": "; ".join(titles)}
    elif kind == "input":
        raw = tsd.get("rawInput")
        args = raw if raw is not None else {}
    else:
        path = _uri_from_item(item)
        text = _tool_message_text(item)
        if path:
            args = {"file_path": path}
            if text:
                args["description"] = text
        elif text:
            args = text

    if isinstance(args, dict) and not any(args.values()):
        args = _tool_message_text(item) or None
    if args is None:
        fallback = _tool_message_text(item)
        if fallback:
            args = fallback

    output_parts: list[str] = []
    details = item.get("resultDetails")
    is_error = bool(item.get("resultError")) or (
        isinstance(details, dict) and bool(details.get("isError"))
    )
    if kind == "terminal":
        state = tsd.get("terminalCommandState")
        code = state.get("exitCode") if isinstance(state, dict) else None
        out_obj = tsd.get("terminalCommandOutput")
        text = out_obj.get("text") if isinstance(out_obj, dict) else ""
        text = text if isinstance(text, str) else ""
        if text.strip() or code in (None, 0):
            if text:
                output_parts.append(text.rstrip("\n"))
        if code not in (None, 0):
            output_parts.append(f"exit code {code}")
            is_error = True
    detail_text = _result_details_text(details)
    if detail_text:
        output_parts.append(detail_text)

    output = "\n".join(p for p in output_parts if p)
    if for_index and model.TOOL_OUTPUT_CAP and len(output) > model.TOOL_OUTPUT_CAP:
        output = output[: model.TOOL_OUTPUT_CAP]
    call = ToolCall(
        name=tool_id,
        input_summary=summarize_input(args),
        input=None if for_index else args,
        call_id=call_id,
        is_error=is_error,
    )
    if output:
        call.output = output
        call.result_preview = output[:500]
    return call


def _merge_tool(existing: ToolCall, newer: ToolCall) -> None:
    if newer.input_summary:
        existing.input_summary = newer.input_summary
    if newer.input is not None:
        existing.input = newer.input
    if newer.output:
        existing.output = newer.output
        existing.result_preview = newer.result_preview
    if newer.is_error:
        existing.is_error = True


def _extract_response(
    items: Any, for_index: bool
) -> tuple[str, str, list[ToolCall], int]:
    reasoning_parts: list[str] = []
    seen_thinking_ids: set[str] = set()
    text_parts: list[str] = []
    text_len = 0
    tools: list[ToolCall] = []
    call_map: dict[str, ToolCall] = {}
    last_ts = 0

    def add_text(chunk: str) -> None:
        nonlocal text_len
        if not chunk:
            return
        # VS Code may re-emit a retried response into an appended patch:
        # drop a chunk that is just a verbatim replay of everything so far.
        if text_parts and len(chunk) == text_len and chunk == "".join(text_parts):
            return
        text_parts.append(chunk)
        text_len += len(chunk)

    if isinstance(items, str):
        return items, "", [], 0
    if not isinstance(items, list):
        return "", "", [], 0
    for item in items:
        if isinstance(item, str):
            add_text(item)
            continue
        if not isinstance(item, dict):
            continue
        kind = item.get("kind")
        if kind == "thinking":
            value = item.get("value")
            if isinstance(value, list):
                value = "\n".join(v for v in value if isinstance(v, str) and v)
            if not isinstance(value, str) or not value:
                continue
            tid = item.get("id")
            if isinstance(tid, str) and tid:
                if tid in seen_thinking_ids:
                    continue
                seen_thinking_ids.add(tid)
            if reasoning_parts and reasoning_parts[-1] == value:
                continue
            reasoning_parts.append(value)
        elif kind == "inlineReference":
            add_text(_inline_ref_text(item))
        elif kind == "toolInvocationSerialized":
            call = _make_tool(item, for_index)
            cid = call.call_id
            if cid and cid in call_map:
                _merge_tool(call_map[cid], call)
            else:
                if cid:
                    call_map[cid] = call
                tools.append(call)
            ts = item.get("completedAt") or item.get("startedAt")
            if isinstance(ts, (int, float)) and int(ts) > last_ts:
                last_ts = int(ts)
        elif kind in (None, "value", "markdownContent"):
            value = item.get("value")
            if not isinstance(value, str) and isinstance(item.get("content"), dict):
                value = item["content"].get("value")
            if isinstance(value, str):
                add_text(value)

    return "".join(text_parts), "\n".join(reasoning_parts), tools, last_ts


def _child(value: Any, key: Any) -> Any:
    if isinstance(value, dict) and isinstance(key, str):
        return value.get(key)
    if isinstance(value, list) and isinstance(key, int) and 0 <= key < len(value):
        return value[key]
    return None


def _chat_parts(session: dict[str, Any]) -> tuple[dict[str, Any], list[dict]]:
    creation = session.get("creationDate")
    title = session.get("customTitle")
    requests = session.get("requests")
    meta = {
        "session_id": str(session.get("sessionId") or ""),
        "creation": int(creation) if isinstance(creation, (int, float)) else 0,
        "title": title if isinstance(title, str) else "",
    }
    if not isinstance(requests, list):
        requests = []
    return meta, [r for r in requests if isinstance(r, dict)]


def _should_skip_large_kind1(raw: bytes) -> bool:
    """Skip huge unrelated kind=1 metadata patches (result, outputBuffer, ...)
    without dropping large customTitle / requests / message / response updates."""
    if len(raw) <= 100_000:
        return False
    match = _KIND1_KEY_RE.match(raw[:240])
    if not match:
        return False
    try:
        keys = orjson.loads(match.group(1))
    except orjson.JSONDecodeError:
        return False
    if not isinstance(keys, list) or not keys:
        return False
    if keys[0] == "customTitle":
        return False
    if keys[0] == "requests":
        if len(keys) <= 2:
            return False
        if keys[2] in ("message", "response", "modelId", "timestamp", "responseTimestamp"):
            return False
        return True
    return True


def _flatten_prompt_element(obj: Any, *, max_nodes: int = 200_000) -> str:
    """Flatten VS Code ``toolCallResults`` (nested ``PromptElement`` AST nodes,
    strings, arrays, or wrapper envelopes) into plain text iteratively."""
    if obj is None:
        return ""
    if isinstance(obj, str):
        return obj
    parts: list[str] = []
    stack: list[tuple[Any, bool]] = [(obj, False)]
    visited = 0
    while stack and visited < max_nodes:
        node, break_before = stack.pop()
        visited += 1
        if node is None:
            continue
        if isinstance(node, str):
            if node:
                if break_before and parts and not parts[-1].endswith("\n"):
                    parts.append("\n")
                parts.append(node)
            continue
        if isinstance(node, list):
            for i in range(len(node) - 1, -1, -1):
                item = node[i]
                sep = break_before if i == 0 else (
                    isinstance(item, str)
                    or (isinstance(item, dict) and "$mid" in item)
                )
                stack.append((item, sep))
            continue
        if not isinstance(node, dict):
            continue
        lbb = break_before or bool(node.get("lineBreakBefore"))
        text = node.get("text")
        children = node.get("children")
        if isinstance(text, str) and text:
            if lbb and parts and not parts[-1].endswith("\n"):
                parts.append("\n")
            parts.append(text)
            lbb = False
        if isinstance(children, list) and children:
            for i in range(len(children) - 1, -1, -1):
                stack.append((children[i], lbb if i == 0 else False))
            continue
        if isinstance(text, str):
            continue
        if "node" in node and node["node"] is not None:
            stack.append((node["node"], lbb))
        elif "value" in node and node["value"] is not None:
            stack.append((node["value"], lbb))
        elif "content" in node and node["content"] is not None:
            stack.append((node["content"], lbb))
    return "".join(parts)


def _resolve_model_from_details(details: Any) -> str:
    """Extract resolved model name from VS Code ``result.details`` strings like
    ``"Grok Code Fast 1 • 1x"`` -> ``"Grok Code Fast 1"``."""
    if not isinstance(details, str):
        return ""
    text = details.strip()
    if not text:
        return ""
    head = _MODEL_DETAILS_SEP_RE.split(text, maxsplit=1)[0].strip()
    return head


def _tcr_is_error(entry: Any) -> bool:
    return isinstance(entry, dict) and bool(entry.get("isError") or entry.get("is_error"))


def _slim_result_obj(val: Any) -> dict[str, Any]:
    """Keep only lightweight usage, resolved-model details, compact toolCallRounds,
    and pre-flattened toolCallResults from a VS Code ``request.result`` dict so
    multi-hundred-KB prompt/AST payloads are not retained in memory."""
    if not isinstance(val, dict):
        return {}
    out: dict[str, Any] = {}
    details = val.get("details")
    if isinstance(details, str) and details.strip():
        out["details"] = details
    usage = val.get("usage")
    if isinstance(usage, dict):
        slim_u = {k: v for k, v in usage.items() if k != "promptTokenDetails"}
        if slim_u:
            out["usage"] = slim_u
    if isinstance(val.get("cost"), (int, float)) and not isinstance(val.get("cost"), bool):
        out["cost"] = val["cost"]

    md = val.get("metadata")
    if isinstance(md, dict):
        slim_md: dict[str, Any] = {}
        for key in (
            "usage",
            "resolvedModel",
            "details",
            "promptTokens",
            "outputTokens",
            "completionTokens",
            "cacheReadTokens",
            "cacheWriteTokens",
            "cost",
        ):
            if key in md and md[key] is not None:
                slim_md[key] = md[key]
        rounds = md.get("toolCallRounds")
        if isinstance(rounds, list):
            slim_rounds: list[dict[str, Any]] = []
            for rnd in rounds:
                if not isinstance(rnd, dict):
                    continue
                tcs = rnd.get("toolCalls")
                if isinstance(tcs, list) and tcs:
                    slim_tcs = [
                        {
                            "id": tc.get("id"),
                            "name": tc.get("name"),
                        }
                        for tc in tcs
                        if isinstance(tc, dict) and tc.get("id")
                    ]
                    if slim_tcs:
                        slim_rounds.append({"toolCalls": slim_tcs})
            if slim_rounds:
                slim_md["toolCallRounds"] = slim_rounds
        tcr = md.get("toolCallResults")
        if isinstance(tcr, dict) and tcr:
            flat_tcr: dict[str, dict[str, Any]] = {}
            for cid, entry in tcr.items():
                if not isinstance(cid, str) or not cid:
                    continue
                flat_text = _flatten_prompt_element(entry)
                is_err = _tcr_is_error(entry)
                if flat_text or is_err:
                    flat_tcr[cid] = {"text": flat_text, "isError": is_err}
            if flat_tcr:
                slim_md["toolCallResults"] = flat_tcr
        if slim_md:
            out["metadata"] = slim_md
    return out


def _norm_tool_token(name: str) -> str:
    s = name.lower()
    for prefix in ("copilot_", "vscode_", "run_in_"):
        if s.startswith(prefix):
            s = s[len(prefix) :]
    return re.sub(r"[^a-z0-9]", "", s)


def _tools_compatible(inv_name: str, round_name: str) -> bool:
    a, b = _norm_tool_token(inv_name), _norm_tool_token(round_name)
    if not a or not b:
        return True
    if a == b or a in b or b in a:
        return True
    # Common VS Code internal toolId -> LLM tool name aliases
    aliases = {
        "listdirectory": "listdir",
        "listdir": "listdirectory",
        "findfiles": "filesearch",
        "findtextinfiles": "grepsearch",
    }
    return aliases.get(a) == b


def _attach_tool_call_results(
    tools: list[ToolCall], md: dict[str, Any], *, for_index: bool
) -> None:
    """Attach outputs from ``request.result.metadata.toolCallResults`` to the
    corresponding :class:`ToolCall` entries on the assistant message."""
    tcr = md.get("toolCallResults")
    if not isinstance(tcr, dict) or not tcr or not tools:
        return

    def _apply(call: ToolCall, entry: Any) -> None:
        text = _flatten_prompt_element(entry)
        is_err = _tcr_is_error(entry)
        if text and not call.output:
            out = (
                text[: model.TOOL_OUTPUT_CAP]
                if for_index and model.TOOL_OUTPUT_CAP and len(text) > model.TOOL_OUTPUT_CAP
                else text
            )
            call.output = out
            call.result_preview = out[:500]
        if is_err:
            call.is_error = True

    attached: set[int] = set()
    used_keys: set[str] = set()

    # Pass 1: direct match by toolCallId
    for idx, call in enumerate(tools):
        if call.call_id and call.call_id in tcr:
            _apply(call, tcr[call.call_id])
            attached.add(idx)
            used_keys.add(call.call_id)

    # Pass 2: real VS Code Copilot Chat uses UI UUIDs on toolInvocationSerialized
    # while toolCallResults is keyed by toolCallRounds[].toolCalls[].id in execution order.
    rounds = md.get("toolCallRounds")
    if not isinstance(rounds, list) or len(attached) == len(tools):
        return
    round_calls: list[dict[str, Any]] = []
    for rnd in rounds:
        if not isinstance(rnd, dict):
            continue
        tcs = rnd.get("toolCalls")
        if isinstance(tcs, list):
            for tc in tcs:
                if isinstance(tc, dict) and isinstance(tc.get("id"), str) and tc["id"]:
                    round_calls.append(tc)
    if not round_calls:
        return

    if len(tools) == len(round_calls):
        for idx, (call, rc) in enumerate(zip(tools, round_calls)):
            if idx in attached:
                continue
            rc_id = rc["id"]
            if rc_id in tcr and rc_id not in used_keys:
                _apply(call, tcr[rc_id])
                attached.add(idx)
                used_keys.add(rc_id)
        return

    unmatched_tools = [(idx, call) for idx, call in enumerate(tools) if idx not in attached]
    unmatched_rcs = [
        rc for rc in round_calls if rc["id"] in tcr and rc["id"] not in used_keys
    ]
    if len(unmatched_tools) == len(unmatched_rcs):
        for (idx, call), rc in zip(unmatched_tools, unmatched_rcs):
            _apply(call, tcr[rc["id"]])
            attached.add(idx)
            used_keys.add(rc["id"])
        return

    rc_cursor = 0
    for idx, call in unmatched_tools:
        while rc_cursor < len(unmatched_rcs):
            rc = unmatched_rcs[rc_cursor]
            rc_name = str(rc.get("name") or "")
            if _tools_compatible(call.name, rc_name):
                _apply(call, tcr[rc["id"]])
                attached.add(idx)
                used_keys.add(rc["id"])
                rc_cursor += 1
                break
            rc_cursor += 1


def _extract_skipped_result_meta(raw: bytes) -> tuple[int, dict[str, Any]] | None:
    """Pull lightweight token/cost/model metadata out of oversized or unparseable
    kind=1 result lines without full JSON decoding."""
    match = _KIND1_KEY_RE.match(raw[:240])
    if not match:
        return None
    try:
        keys = orjson.loads(match.group(1))
    except orjson.JSONDecodeError:
        return None
    if (
        not isinstance(keys, list)
        or len(keys) != 3
        or keys[0] != "requests"
        or not isinstance(keys[1], int)
        or keys[2] != "result"
    ):
        return None
    # Prefer the tail of the line where VS Code writes `details` and `usage`
    # after `metadata.toolCallResults`, avoiding false matches inside file text.
    tail = raw[-16384:] if len(raw) > 16384 else raw
    md: dict[str, Any] = {}
    for rx, name, cast in (
        (_PROMPT_TOKENS_RE, "promptTokens", int),
        (_OUTPUT_TOKENS_RE, "outputTokens", int),
        (_COMPLETION_TOKENS_RE, "completionTokens", int),
        (_CACHE_READ_RE, "cacheReadTokens", int),
        (_CACHE_WRITE_RE, "cacheWriteTokens", int),
        (_COST_RE, "cost", float),
    ):
        m = rx.search(tail) or rx.search(raw)
        if m:
            try:
                md[name] = cast(m.group(1))
            except ValueError:
                pass
    details_str = ""
    dm_list = list(_DETAILS_RE.finditer(tail)) or list(_DETAILS_RE.finditer(raw))
    if dm_list:
        try:
            parsed = orjson.loads(b'"' + dm_list[-1].group(1) + b'"')
            if isinstance(parsed, str) and parsed.strip():
                details_str = parsed
        except orjson.JSONDecodeError:
            pass
    res_stub: dict[str, Any] = {}
    if md:
        res_stub["metadata"] = md
    if details_str:
        res_stub["details"] = details_str
    return (keys[1], res_stub) if res_stub else None


def _extract_large_result_patch(raw: bytes) -> tuple[int, dict[str, Any]] | None:
    """For oversized kind=1 ``["requests", idx, "result"]`` lines, decode and
    retain only compact usage/details/toolCallResults (bounded by
    ``_MAX_RESULT_PARSE_BYTES``), falling back to regex extraction for truly
    huge or unparseable lines."""
    match = _KIND1_KEY_RE.match(raw[:240])
    if not match:
        return None
    try:
        keys = orjson.loads(match.group(1))
    except orjson.JSONDecodeError:
        return None
    if (
        not isinstance(keys, list)
        or len(keys) != 3
        or keys[0] != "requests"
        or not isinstance(keys[1], int)
        or keys[2] != "result"
    ):
        return None
    if len(raw) <= _MAX_RESULT_PARSE_BYTES:
        try:
            op = orjson.loads(raw)
        except orjson.JSONDecodeError:
            return _extract_skipped_result_meta(raw)
        if isinstance(op, dict):
            slim = _slim_result_obj(op.get("v"))
            return (keys[1], slim) if slim else None
        return None
    return _extract_skipped_result_meta(raw)


def _parse_patch_chat_file(path: str | Path) -> tuple[dict[str, Any], list[dict]]:
    """Replay the chatSessions JSONL patch stream into its session meta + requests."""
    session: dict[str, Any] = {}
    with open(path, "rb") as fh:
        for idx, raw in enumerate(fh):
            if idx == 0:
                raw = raw.removeprefix(b"\xef\xbb\xbf")
            if not raw.strip():
                continue
            # huge unrelated patch lines (outputBuffer / inputState / ...);
            # for request result lines extract compact usage, details & toolCallResults
            if _should_skip_large_kind1(raw):
                extracted = _extract_large_result_patch(raw)
                if extracted is not None:
                    req_idx, res_stub = extracted
                    reqs = session.get("requests")
                    if isinstance(reqs, list) and 0 <= req_idx < len(reqs) and isinstance(reqs[req_idx], dict):
                        reqs[req_idx]["result"] = res_stub
                continue
            try:
                op = orjson.loads(raw)
            except orjson.JSONDecodeError:
                continue
            if not isinstance(op, dict):
                continue
            kind = op.get("kind")
            if kind == 0:
                value = op.get("v")
                if isinstance(value, dict):
                    session = value
                continue
            keys = op.get("k")
            if not isinstance(keys, list) or not keys:
                continue
            node: Any = session
            for key in keys[:-1]:
                node = _child(node, key)
                if node is None:
                    break
            else:
                last = keys[-1]
                value = op.get("v")
                if kind == 1:
                    if isinstance(node, dict) and isinstance(last, str):
                        node[last] = value
                    elif (
                        isinstance(node, list)
                        and isinstance(last, int)
                        and 0 <= last < len(node)
                    ):
                        node[last] = value
                elif kind == 2:
                    target = _child(node, last)
                    if target is None and isinstance(node, dict) and isinstance(last, str):
                        target = []
                        node[last] = target
                    if isinstance(target, list):
                        start = op.get("i")
                        if isinstance(start, int) and 0 <= start <= len(target):
                            del target[start:]
                        if isinstance(value, list):
                            target.extend(value)
                elif kind == 3:
                    if isinstance(node, dict) and isinstance(last, str):
                        node[last] = None
                    elif (
                        isinstance(node, list)
                        and isinstance(last, int)
                        and 0 <= last < len(node)
                    ):
                        node[last] = None

    return _chat_parts(session)


def _parse_chat_file(path: str | Path) -> tuple[dict[str, Any], list[dict]]:
    """Read a VS Code JSON snapshot or replay a JSONL patch stream."""
    if Path(path).suffix.lower() != ".json":
        return _parse_patch_chat_file(path)
    try:
        raw = Path(path).read_bytes().removeprefix(b"\xef\xbb\xbf")
        session = orjson.loads(raw)
    except (OSError, orjson.JSONDecodeError):
        session = {}
    if not isinstance(session, dict):
        session = {}
    return _chat_parts(session)


def _user_text(message: Any) -> str:
    if isinstance(message, str):
        return message
    if not isinstance(message, dict):
        return ""
    text = message.get("text")
    if isinstance(text, str):
        return text
    parts = message.get("parts")
    if isinstance(parts, list):
        chunks = [
            p.get("text", "")
            for p in parts
            if isinstance(p, dict) and isinstance(p.get("text"), str)
        ]
        return "\n".join(c for c in chunks if c)
    return ""


def _chat_records(
    path: str,
    request: dict,
    request_index: int,
    session: SessionMeta,
    *,
    for_index: bool,
    include_raw: bool,
) -> list[Any]:
    user_text = _user_text(request.get("message"))
    ts = request.get("timestamp")
    ts = int(ts) if isinstance(ts, (int, float)) else 0
    ts = ts or session.first_ts
    response_ts = request.get("responseTimestamp")
    response_ts = int(response_ts) if isinstance(response_ts, (int, float)) else 0
    model = str(request.get("modelId") or "")
    text, reasoning, tools, tool_ts = _extract_response(
        request.get("response"), for_index
    )
    records: list[MessageRecord] = []
    base_line = (request_index + 1) * 10
    if user_text.strip():
        records.append(
            MessageRecord(
                agent="copilot",
                session_id=session.session_id,
                ts_ms=ts,
                role="user",
                text=user_text,
                locator={
                    "kind": "copilot_chat",
                    "path": path,
                    "line": base_line,
                    "request_index": request_index,
                    "role": "user",
                },
                subagent=session.subagent,
                cwd=session.cwd,
            )
        )
    if text or reasoning or tools:
        assistant_ts = max(ts, response_ts, tool_ts) if (ts or response_ts or tool_ts) else 0
        req_usage: UsageStats | None = None
        result_obj = request.get("result")
        if isinstance(result_obj, dict):
            md = result_obj.get("metadata") if isinstance(result_obj.get("metadata"), dict) else {}
            _attach_tool_call_results(tools, md, for_index=for_index)
            u_src = result_obj.get("usage") or md.get("usage") or md
            fallback_cost = result_obj.get("cost")
            if fallback_cost is None:
                fallback_cost = md.get("cost")
            cost_val = (
                float(fallback_cost)
                if isinstance(fallback_cost, (int, float))
                and not isinstance(fallback_cost, bool)
                and fallback_cost > 0
                else None
            )
            req_usage = parse_usage_dict(
                u_src, cost_usd=cost_val, input_includes_cache=True
            )
            resolved = ""
            if isinstance(md.get("resolvedModel"), str) and md["resolvedModel"].strip():
                resolved = md["resolvedModel"].strip()
            if not resolved:
                resolved = _resolve_model_from_details(
                    result_obj.get("details") or md.get("details")
                )
            if resolved and (not model or model.lower() in ("copilot/auto", "auto")):
                model = resolved
        records.append(
            MessageRecord(
                agent="copilot",
                session_id=session.session_id,
                ts_ms=assistant_ts,
                role="assistant",
                text=text,
                reasoning=reasoning,
                tools=tools,
                locator={
                    "kind": "copilot_chat",
                    "path": path,
                    "line": base_line + 1,
                    "request_index": request_index,
                    "role": "assistant",
                },
                subagent=session.subagent,
                cwd=session.cwd,
                model=model,
                usage=req_usage,
            )
        )
    if include_raw:
        return [(rec, request) for rec in records]
    return records


def _events_reasoning(data: dict) -> str:
    text = data.get("reasoningText")
    if isinstance(text, str) and text:
        return text
    blocks = data.get("reasoningBlocks")
    if isinstance(blocks, dict):
        blocks = blocks.get("blocks")
    if isinstance(blocks, list):
        out: list[str] = []
        for block in blocks:
            if not isinstance(block, dict):
                continue
            summary = block.get("summary")
            if isinstance(summary, list):
                for entry in summary:
                    if isinstance(entry, dict) and isinstance(entry.get("text"), str):
                        if entry["text"]:
                            out.append(entry["text"])
        return "\n".join(out)
    return ""


def _iter_events(
    path: str,
    session: SessionMeta,
    *,
    for_index: bool,
    include_raw: bool,
) -> Iterator[Any]:
    records: list[MessageRecord] = []
    raws: dict[int, dict] = {}
    calls: dict[str, ToolCall] = {}
    by_api_call: dict[str, MessageRecord] = {}
    pending_usage: dict[str, tuple[UsageStats, MessageRecord | None]] = {}
    last_assistant: MessageRecord | None = None
    cwd = session.cwd
    model_name = ""

    def _add_usage(target: MessageRecord, u: UsageStats) -> None:
        if target.usage is None:
            target.usage = u
        else:
            target.usage.add(u)

    def add(rec: MessageRecord, raw: dict) -> None:
        nonlocal last_assistant
        records.append(rec)
        if include_raw:
            raws[id(rec)] = raw
        if rec.role == "assistant":
            last_assistant = rec

    with open(path, "rb") as fh:
        for line_no, raw in enumerate(fh, 1):
            if line_no == 1:
                raw = raw.removeprefix(b"\xef\xbb\xbf")
            if not raw.strip():
                continue
            try:
                ev = orjson.loads(raw)
            except orjson.JSONDecodeError:
                continue
            if not isinstance(ev, dict):
                continue
            etype = ev.get("type")
            data = ev.get("data")
            if not isinstance(data, dict):
                data = {}
            ts = parse_iso_ms(ev.get("timestamp")) or session.first_ts
            locator = {
                "kind": "copilot_events",
                "path": path,
                "line": line_no,
            }
            if etype == "session.start":
                ctx = data.get("context")
                if isinstance(ctx, dict) and isinstance(ctx.get("cwd"), str):
                    cwd = ctx["cwd"]
                    if cwd and not session.cwd:
                        session.cwd = cwd
                selected = data.get("selectedModel")
                if isinstance(selected, str) and selected:
                    model_name = selected
            elif etype == "session.resume":
                ctx = data.get("context")
                if isinstance(ctx, dict) and isinstance(ctx.get("cwd"), str):
                    cwd = ctx["cwd"]
                    if cwd and not session.cwd:
                        session.cwd = cwd
                selected = data.get("selectedModel")
                if isinstance(selected, str) and selected:
                    model_name = selected
            elif etype == "session.model_change":
                new_model = data.get("newModel")
                if isinstance(new_model, str) and new_model:
                    model_name = new_model
            elif etype == "user.message":
                content = data.get("content")
                text = content if isinstance(content, str) else ""
                if text.strip():
                    add(
                        MessageRecord(
                            agent="copilot",
                            session_id=session.session_id,
                            ts_ms=ts,
                            role="user",
                            text=text,
                            locator=locator,
                            subagent=session.subagent,
                            cwd=cwd,
                        ),
                        ev,
                    )
            elif etype == "assistant.message":
                content = data.get("content")
                text = content if isinstance(content, str) else ""
                reasoning = _events_reasoning(data)
                tools: list[ToolCall] = []
                requests = data.get("toolRequests")
                if isinstance(requests, list):
                    for req in requests:
                        if not isinstance(req, dict):
                            continue
                        args = req.get("arguments")
                        call = ToolCall(
                            name=str(req.get("name") or ""),
                            input_summary=summarize_input(args),
                            input=None if for_index else args,
                            call_id=str(req.get("toolCallId") or ""),
                        )
                        tools.append(call)
                        if call.call_id:
                            calls[call.call_id] = call
                if text or reasoning or tools:
                    msg_model = data.get("model")
                    api_call_id = str(data.get("apiCallId") or "")
                    rec = MessageRecord(
                        agent="copilot",
                        session_id=session.session_id,
                        ts_ms=ts,
                        role="assistant",
                        text=text,
                        reasoning=reasoning,
                        tools=tools,
                        locator=locator,
                        subagent=session.subagent,
                        cwd=cwd,
                        model=str(msg_model) if isinstance(msg_model, str) and msg_model else model_name,
                    )
                    if api_call_id:
                        by_api_call[api_call_id] = rec
                        queued = pending_usage.pop(api_call_id, None)
                        if queued is not None:
                            _add_usage(rec, queued[0])
                    add(rec, ev)
            elif etype in ("session.usage_record", "assistant.usage"):
                u_obj = data.get("usage") if isinstance(data.get("usage"), dict) else data
                ptype = str(u_obj.get("providerType") or "").lower()
                u = parse_usage_dict(
                    u_obj,
                    input_includes_cache=False if ptype == "anthropic" else True,
                )
                if u is not None:
                    api_call_id = str(u_obj.get("apiCallId") or data.get("apiCallId") or "")
                    target = by_api_call.get(api_call_id) if api_call_id else None
                    if target is not None:
                        _add_usage(target, u)
                    elif api_call_id:
                        existing_pair = pending_usage.get(api_call_id)
                        if existing_pair is None:
                            pending_usage[api_call_id] = (u, last_assistant)
                        else:
                            existing_pair[0].add(u)
                    elif last_assistant is not None:
                        _add_usage(last_assistant, u)
            elif etype == "tool.execution_complete":
                call = calls.get(str(data.get("toolCallId") or ""))
                if call is None:
                    continue
                result = data.get("result")
                out = ""
                if isinstance(result, dict):
                    content = result.get("content")
                    if isinstance(content, str):
                        out = content
                    elif content is not None:
                        out = str(content)
                elif isinstance(result, str):
                    out = result
                error = data.get("error")
                if not out and isinstance(error, dict):
                    message = error.get("message")
                    if isinstance(message, str):
                        out = f"error: {message}"
                if out:
                    if for_index and model.TOOL_OUTPUT_CAP:
                        out = out[: model.TOOL_OUTPUT_CAP]
                    call.output = out
                    call.result_preview = out[:500]
                if data.get("success") is False or error:
                    call.is_error = True

    # Flush any usage records whose apiCallId did not match an assistant.message
    for u, fallback_rec in pending_usage.values():
        target_rec = fallback_rec or last_assistant
        if target_rec is not None:
            _add_usage(target_rec, u)

    for rec in records:
        if include_raw:
            yield rec, raws.get(id(rec), {})  # type: ignore[misc]
        else:
            yield rec


class CopilotProvider(Provider):
    name = "copilot"
    kind = "jsonl"
    supports_append = False

    def __init__(self, root: Path | str | None = None):
        if root is None:
            root = default_provider_paths()["copilot"]
        super().__init__(root)

    # -- discovery ---------------------------------------------------------

    def _extra_chat_stores(self) -> list[Path]:
        """VS Code workspaceStorage, emptyWindowChatSessions, and profile roots
        when using the built-in ~/.copilot default."""
        if os.environ.get("SESSIONDEX_COPILOT_DIR") or os.environ.get("SESSIONDEX_PROVIDERS_DIR"):
            return []
        default_root = default_provider_paths().get("copilot")
        if default_root is None:
            return []
        try:
            if Path(self.root).resolve() != Path(default_root).resolve():
                return []
        except OSError:
            return []
        home = _home()
        candidates: list[Path] = []
        for user_dir in _vscode_user_dirs(home):
            candidates.append(user_dir / "workspaceStorage")
            candidates.append(user_dir / "globalStorage" / "emptyWindowChatSessions")
            candidates.append(user_dir / "profiles")
        # the ~/.copilot default itself is one of the scanned roots already
        return [d for d in dict.fromkeys(candidates) if d.is_dir()]

    def has_storage(self) -> bool:
        return self.root.exists() or bool(self._extra_chat_stores())

    def _chat_files(self) -> list[Path]:
        roots: list[Path] = [self.root] + self._extra_chat_stores()
        files: list[Path] = []
        seen: set[str] = set()
        for root in roots:
            if not root.is_dir():
                continue
            if root.name in ("chatSessions", "emptyWindowChatSessions"):
                patterns: tuple[str, ...] = (".",)
            elif root.name == "workspaceStorage":
                patterns = ("*/chatSessions", "chatSessions")
            elif root.name == "profiles":
                patterns = (
                    "*/globalStorage/emptyWindowChatSessions",
                    "*/workspaceStorage/*/chatSessions",
                )
            else:
                patterns = (
                    "chatSessions",
                    "*/chatSessions",
                    "workspaceStorage/*/chatSessions",
                    "workspaceStorage/chatSessions",
                    "emptyWindowChatSessions",
                    "globalStorage/emptyWindowChatSessions",
                    "*/globalStorage/emptyWindowChatSessions",
                    "*/workspaceStorage/*/chatSessions",
                    "profiles/*/globalStorage/emptyWindowChatSessions",
                    "profiles/*/workspaceStorage/*/chatSessions",
                )
            for directory in patterns:
                for extension in ("jsonl", "json"):
                    glob_pat = (
                        f"*.{extension}"
                        if directory == "."
                        else f"{directory}/*.{extension}"
                    )
                    for path in sorted(root.glob(glob_pat)):
                        if not path.is_file():
                            continue
                        key = str(path.resolve())
                        if key in seen:
                            continue
                        seen.add(key)
                        files.append(path)
        return files

    def _state_files(self) -> list[Path]:
        dirs = [self.root / "session-state"]
        if self.root.name == "session-state":
            dirs.append(self.root)
        files: list[Path] = []
        for directory in dirs:
            if not directory.is_dir():
                continue
            for path in sorted(directory.glob("*/events.jsonl")):
                if path.is_file():
                    files.append(path)
        return files

    def _chat_meta(self, path: Path) -> SessionMeta:
        sid, creation, title = "", 0, ""
        try:
            file_size = path.stat().st_size
            with open(path, "rb") as fh:
                prefix = fh.read(_HEADER_BYTES)
                if b'"sessionId"' not in prefix:
                    fh.seek(0)
                    first_line = fh.readline()
                    if b'"sessionId"' in first_line:
                        prefix = first_line
                tail = b""
                if file_size > _HEADER_BYTES:
                    fh.seek(max(0, file_size - _TAIL_BYTES))
                    tail = fh.read(_TAIL_BYTES)
            sample = prefix + b"\n" + tail if tail else prefix
            m = _SESSION_ID_RE.search(sample)
            if m:
                sid = m.group(1).decode("utf-8", "replace")
            m = _CREATION_RE.search(sample)
            if m:
                creation = int(m.group(1))
            title_matches = list(_CUSTOM_TITLE_PATCH_RE.finditer(sample))
            if not title_matches:
                title_matches = list(_CUSTOM_TITLE_RE.finditer(sample))
            if title_matches:
                try:
                    parsed = orjson.loads(b'"' + title_matches[-1].group(1) + b'"')
                    if isinstance(parsed, str):
                        title = parsed
                except orjson.JSONDecodeError:
                    pass
        except OSError:
            pass
        if not sid:
            sid = path.stem
        try:
            mtime = int(path.stat().st_mtime * 1000)
        except OSError:
            mtime = 0
        return SessionMeta(
            agent=self.name,
            session_id=sid,
            title=title,
            cwd=_workspace_cwd(path),
            file_path=str(path),
            first_ts=creation or mtime,
            last_ts=mtime,
            subagent=False,
            sources=[str(path)],
        )

    def _state_meta(self, events: Path) -> SessionMeta:
        info = _parse_workspace_yaml(events.parent / "workspace.yaml")
        try:
            mtime = int(events.stat().st_mtime * 1000)
        except OSError:
            mtime = 0
        return SessionMeta(
            agent=self.name,
            session_id=info.get("id") or events.parent.name,
            title=info.get("name") or info.get("summary") or info.get("title") or "",
            cwd=info.get("cwd") or "",
            file_path=str(events),
            first_ts=parse_iso_ms(info.get("created_at")) or mtime,
            last_ts=parse_iso_ms(info.get("updated_at")) or mtime,
            subagent=False,
            sources=[str(events)],
        )

    def discover(self) -> list[SessionMeta]:
        by_id: dict[str, SessionMeta] = {}
        for path in self._chat_files():
            meta = self._chat_meta(path)
            existing = by_id.get(meta.session_id)
            if existing is not None:
                # Each VS Code chat file is a complete conversation; when both
                # a legacy .json snapshot and a migrated .jsonl patch stream
                # coexist for the same session, pick the newer authoritative
                # copy (tie-breaking in favor of .jsonl) to avoid duplicates.
                new_rank = (meta.last_ts, 1 if path.suffix.lower() == ".jsonl" else 0)
                old_rank = (
                    existing.last_ts,
                    1 if Path(existing.file_path).suffix.lower() == ".jsonl" else 0,
                )
                if new_rank > old_rank:
                    if not meta.title and existing.title:
                        meta.title = existing.title
                    if not meta.cwd and existing.cwd:
                        meta.cwd = existing.cwd
                    by_id[meta.session_id] = meta
                else:
                    if not existing.title and meta.title:
                        existing.title = meta.title
                    if not existing.cwd and meta.cwd:
                        existing.cwd = meta.cwd
                continue
            by_id[meta.session_id] = meta
        for events in self._state_files():
            meta = self._state_meta(events)
            if meta.session_id in by_id:
                continue
            by_id[meta.session_id] = meta
        return list(by_id.values())

    # -- record iteration ----------------------------------------------------

    def _iter_source(
        self, path: str, session: SessionMeta, *, for_index: bool, include_raw: bool
    ) -> Iterator[Any]:
        if Path(path).name == "events.jsonl" or Path(path).parent.name == "session-state":
            yield from _iter_events(path, session, for_index=for_index, include_raw=include_raw)
            return
        chat_meta, requests = _parse_chat_file(path)
        if chat_meta.get("title"):
            session.title = chat_meta["title"]
        creation = chat_meta.get("creation")
        if isinstance(creation, int) and creation and (
            not session.first_ts or creation < session.first_ts
        ):
            session.first_ts = creation
        for request_index, request in enumerate(requests):
            yield from _chat_records(
                path,
                request,
                request_index,
                session,
                for_index=for_index,
                include_raw=include_raw,
            )

    def scan_source(
        self,
        path: str,
        session: SessionMeta,
        state: dict | None,
        emit: Callable[[MessageRecord], None],
    ) -> dict:
        for record in self._iter_source(
            path, session, for_index=True, include_raw=False
        ):
            emit(record)
        return {}

    def iter_messages(
        self, session: SessionMeta, include_raw: bool = False
    ) -> Iterator[MessageRecord | tuple[MessageRecord, dict]]:
        for source in session.sources or (
            [session.file_path] if session.file_path else []
        ):
            yield from self._iter_source(
                source, session, for_index=False, include_raw=include_raw
            )

    def read_raw(self, locator: dict[str, Any]) -> dict[str, Any]:
        kind = locator.get("kind")
        path = locator.get("path")
        if not path:
            raise KeyError("locator missing path")
        if kind == "copilot_chat":
            _meta, requests = _parse_chat_file(path)
            idx = int(locator.get("request_index", -1))
            if 0 <= idx < len(requests):
                return requests[idx]
            raise KeyError(f"request {idx} not found in {path}")
        if kind in ("copilot_events", "jsonl"):
            want = int(locator.get("line", 0))
            with open(path, "rb") as fh:
                for line_no, raw in enumerate(fh, 1):
                    if line_no == want:
                        if line_no == 1:
                            raw = raw.removeprefix(b"\xef\xbb\xbf")
                        return orjson.loads(raw)
            raise KeyError(f"line {want} not found in {path}")
        raise KeyError(f"unknown copilot locator kind: {kind!r}")
