"""VS Code Copilot Chat + Copilot session-state provider tests."""
from __future__ import annotations

import os
import time
from pathlib import Path

import orjson
import pytest

from sessiondex import reader, search as search_mod
from sessiondex.exporter import export_session
from sessiondex.index import Index
from sessiondex.provider import build_providers
from sessiondex.scanner import scan


@pytest.fixture()
def provider(cfg, built):
    return build_providers(cfg, only=["copilot"])["copilot"]


@pytest.fixture()
def idx(cfg, built):
    index = Index(cfg.index_path)
    scan(index, cfg=cfg, providers=build_providers(cfg, only=["copilot"]))
    yield index
    index.close()


def _meta(provider, session_id):
    return next(m for m in provider.discover() if m.session_id == session_id)


def _collect(provider, meta):
    out = []
    provider.scan_source(meta.sources[0], meta, None, out.append)
    return out


# -- discovery -----------------------------------------------------------------


def test_discover_chat_and_state_sessions(provider, built):
    cp = built["copilot"]
    metas = {m.session_id: m for m in provider.discover()}
    assert set(metas) == {cp["session_id"], cp["state_session_id"]}
    chat = metas[cp["session_id"]]
    assert chat.title == "Copilot 配置检查"
    assert chat.cwd == cp["cwd"]
    assert chat.file_path == cp["chat"]
    assert chat.subagent is False and chat.sources == [cp["chat"]]

    state = metas[cp["state_session_id"]]
    assert state.title == "Copilot state session"
    assert state.cwd == cp["state_cwd"]
    assert state.file_path == cp["state_events"]


# -- chatSessions parsing --------------------------------------------------------


def test_parse_chat_patches(provider, built):
    cp = built["copilot"]
    meta = _meta(provider, cp["session_id"])
    out = _collect(provider, meta)
    assert [m.role for m in out] == ["user", "assistant", "user", "assistant"]
    user1, assistant1, user2, assistant2 = out

    assert user1.text == "检查 copilotmarker 配置"
    assert user1.cwd == cp["cwd"]
    assert user1.locator["kind"] == "copilot_chat"
    assert user1.locator["request_index"] == 0 and user1.locator["role"] == "user"

    # thinking deduped by id (empty continuation ignored)
    assert assistant1.reasoning == "先看配置文件\n现在总结"
    # streamed text chunks joined; the second request stays separate
    assert "我先检查 copilotmarker 的配置。" in assistant1.text
    assert "COPILOTTEXT" in assistant1.text
    assert assistant1.model == "copilot-test-model"
    assert assistant1.locator["line"] != user1.locator["line"]

    # call_c2 appears twice (in-progress + completed): merged into one tool
    tool_names = [t.name for t in assistant1.tools]
    assert tool_names == ["copilot_readFile", "run_in_terminal"]
    terminal = assistant1.tools[1]
    assert terminal.call_id == "call_c2"
    assert terminal.input_summary == "pytest copilotmarker"
    assert "COPILOTOUT 3 passed" in terminal.output
    assert terminal.is_error is False
    read_file = assistant1.tools[0]
    assert "settings.json" in read_file.input_summary

    # request appended later through kind=2 k=["requests"]
    assert user2.text == "第二个问题 secondprompt"
    assert assistant2.text == "第二轮的回复 SECONDTEXT"
    assert assistant2.tools[0].name == "runSubagent"
    assert assistant2.tools[0].input_summary == "检查 subagent marker"


def test_chat_json_snapshot_with_windows_workspace(tmp_path):
    from sessiondex.provider.copilot import CopilotProvider

    sid = "chat-json-snapshot"
    chat = tmp_path / "workspaceStorage" / "abc" / "chatSessions" / f"{sid}.json"
    chat.parent.mkdir(parents=True)
    (chat.parent.parent / "workspace.json").write_bytes(orjson.dumps({
        "folder": "file:///C:/work/My%20Project",
    }))
    request = {
        "requestId": "request_json",
        "timestamp": 1000,
        "modelId": "copilot-json-model",
        "message": {"text": "读取 JSON 快照"},
        "response": [
            {"kind": "thinking", "id": "thinking_json", "value": "检查快照格式"},
            {"value": "JSON snapshot answer"},
        ],
    }
    chat.write_bytes(orjson.dumps({
        "version": 3,
        "sessionId": sid,
        "creationDate": 1000,
        "customTitle": "JSON 快照会话",
        "requests": [request],
    }, option=orjson.OPT_INDENT_2))

    provider = CopilotProvider(tmp_path)
    meta = _meta(provider, sid)
    assert meta.title == "JSON 快照会话"
    assert meta.cwd == "C:/work/My Project"
    out = _collect(provider, meta)
    assert [(m.role, m.text) for m in out] == [
        ("user", "读取 JSON 快照"),
        ("assistant", "JSON snapshot answer"),
    ]
    assert out[1].reasoning == "检查快照格式"
    assert out[1].model == "copilot-json-model"
    assert provider.read_raw(out[0].locator)["requestId"] == "request_json"


def test_chat_push_patch_rewrites_and_truncates(tmp_path):
    from sessiondex.provider.copilot import CopilotProvider

    sid = "chat-push-patch"
    chat = tmp_path / "workspaceStorage" / "abc" / "chatSessions" / f"{sid}.jsonl"
    chat.parent.mkdir(parents=True)
    requests = [
        {
            "requestId": "request_1",
            "timestamp": 1000,
            "message": {"text": "original prompt"},
            "response": [{"value": "keep"}, {"value": "stale"}],
        },
        {
            "requestId": "request_2",
            "timestamp": 2000,
            "message": {"text": "replaced prompt"},
            "response": [{"value": "replaced response"}],
        },
    ]
    replacement = {
        "requestId": "request_3",
        "timestamp": 3000,
        "message": {"text": "kept prompt"},
        "response": [{"value": "kept response"}],
    }
    discarded = {
        "requestId": "request_4",
        "timestamp": 4000,
        "message": {"text": "discarded prompt"},
        "response": [{"value": "discarded response"}],
    }
    lines = [
        {"kind": 0, "v": {"sessionId": sid, "creationDate": 1000, "requests": requests}},
        {"kind": 2, "k": ["requests", 0, "response"], "i": 1, "v": [{"value": "REWRITTEN"}]},
        {"kind": 2, "k": ["requests"], "i": 1, "v": [replacement, discarded]},
        {"kind": 2, "k": ["requests"], "i": 2},
    ]
    chat.write_bytes(b"".join(orjson.dumps(line) + b"\n" for line in lines))

    provider = CopilotProvider(tmp_path)
    meta = _meta(provider, sid)
    out = _collect(provider, meta)
    assert [m.text for m in out] == [
        "original prompt", "keepREWRITTEN", "kept prompt", "kept response"
    ]


def test_chat_vscode_result_details_and_thinking_arrays(tmp_path):
    from sessiondex.provider.copilot import CopilotProvider

    sid = "chat-real-response-shapes"
    chat = tmp_path / "workspaceStorage" / "abc" / "chatSessions" / f"{sid}.jsonl"
    chat.parent.mkdir(parents=True)
    request = {
        "requestId": "request_1",
        "timestamp": 1000,
        "responseTimestamp": 9000,
        "message": {"text": "run tests"},
        "response": [
            {"kind": "thinking", "id": "thinking_1", "value": ["THINK_A", "THINK_B"]},
            {
                "kind": "toolInvocationSerialized",
                "toolCallId": "call_1",
                "toolId": "run_in_terminal",
                "toolSpecificData": {
                    "kind": "terminal",
                    "commandLine": {"original": "pytest"},
                },
                "resultDetails": {
                    "input": "pytest",
                    "output": [
                        {"type": "embed", "value": "RESULT_A"},
                        {"type": "text", "text": "RESULT_B"},
                    ],
                    "isError": True,
                },
            },
            {"kind": "markdownContent", "value": "finished"},
        ],
    }
    chat.write_bytes(orjson.dumps({
        "kind": 0,
        "v": {"sessionId": sid, "creationDate": 1000, "requests": [request]},
    }) + b"\n")

    provider = CopilotProvider(tmp_path)
    out = _collect(provider, _meta(provider, sid))
    assistant = out[1]
    assert assistant.reasoning == "THINK_A\nTHINK_B"
    assert assistant.text == "finished"
    assert assistant.ts_ms == 9000
    assert assistant.tools[0].output == "RESULT_A\nRESULT_B"
    assert assistant.tools[0].is_error is True


def test_chat_raw_round_trip(provider, built):
    cp = built["copilot"]
    meta = _meta(provider, cp["session_id"])
    out = _collect(provider, meta)
    raw = provider.read_raw(out[0].locator)
    assert raw["requestId"] == "request_1"
    assert raw["message"]["text"] == "检查 copilotmarker 配置"
    assert provider.read_raw(out[2].locator)["requestId"] == "request_2"
    with pytest.raises(KeyError):
        provider.read_raw({**out[0].locator, "request_index": 99})


def test_chat_iter_messages_full_inputs(provider, built):
    cp = built["copilot"]
    meta = _meta(provider, cp["session_id"])
    recs = list(provider.iter_messages(meta))
    assistant = recs[1]
    terminal = assistant.tools[1]
    assert terminal.input == {"command": "pytest copilotmarker", "cwd": cp["cwd"]}
    assert "COPILOTOUT" in terminal.output


# -- session-state events parsing -------------------------------------------------


def test_parse_state_events(provider, built):
    cp = built["copilot"]
    meta = _meta(provider, cp["state_session_id"])
    out = _collect(provider, meta)
    assert [m.role for m in out] == ["user", "assistant", "assistant"]
    user, tool_step, final = out
    # transformedContent (system-reminder noise) is not indexed: content only
    assert user.text == "检查 stateeventsmarker 配置"
    assert user.cwd == cp["state_cwd"]
    assert tool_step.reasoning == "STATE_THINK"
    assert tool_step.model == "copilot-state-model"
    assert tool_step.tools[0].name == "view"
    assert "a.py" in tool_step.tools[0].input_summary
    assert tool_step.tools[0].output == "STATEOUT file content"
    assert final.text == "STATE_FINAL 完成"
    raw = provider.read_raw(user.locator)
    assert raw["type"] == "user.message"


# -- index / search / export -----------------------------------------------------


def test_index_search_and_export(idx, built, cfg):
    cp = built["copilot"]
    hits = search_mod.search_messages(idx, "copilotmarker", agents=["copilot"])
    assert hits["total"] >= 1
    assert {h["role"] for h in hits["items"]} == {"user", "assistant"}
    assert all(h["agent"] == "copilot" for h in hits["items"])

    # tool output is indexed by default and filterable by tool name
    out_hits = search_mod.search_messages(
        idx, "COPILOTOUT", agents=["copilot"], fields=["outputs"]
    )
    assert out_hits["total"] == 1
    by_tool = search_mod.search_messages(idx, None, tools=["run_in_terminal"])
    assert {h["session"]["session_id"] for h in by_tool["items"]} == {cp["session_id"]}

    # state-state session is searchable too, with cwd filter and model
    state_hits = search_mod.search_messages(
        idx, "stateeventsmarker", agents=["copilot"]
    )
    assert state_hits["total"] >= 1
    assert state_hits["items"][0]["session"]["cwd"] == cp["state_cwd"]
    assert any(
        m["model"] == "copilot-state-model"
        for m in search_mod.list_models(idx, agents=["copilot"])
    )

    detail = reader.session_messages(idx, "copilot", cp["session_id"])
    assert detail is not None and detail["total"] == 4
    assert detail["session"]["title"] == "Copilot 配置检查"

    # full export carries untruncated tool input/output
    full = export_session(
        idx, "copilot", cp["session_id"], fmt="json", parts="full", cfg=cfg
    )
    assert full is not None
    tool = next(
        t
        for m in full["data"]["messages"]
        for t in (m.get("tools") or [])
        if t["name"] == "run_in_terminal"
    )
    assert tool["input"]["command"] == "pytest copilotmarker"
    assert "COPILOTOUT 3 passed" in tool["output"]


def test_incremental_rescan_after_chat_append(cfg, built, idx):
    cp = built["copilot"]
    chat = Path(cp["chat"])
    new_request = {
        "kind": 2,
        "k": ["requests"],
        "v": [
            {
                "requestId": "request_3",
                "timestamp": 1761100000000,
                "modelId": "copilot-test-model",
                "message": {"text": "新增请求 INCREMENTALCOPILOT"},
                "response": [{"value": "新增回复"}],
            }
        ],
    }
    with open(chat, "ab") as fh:
        fh.write(orjson.dumps(new_request) + b"\n")
    os.utime(chat, ns=(0, time.time_ns() + 1_000_000_000))
    scan_idx = Index(cfg.index_path)
    try:
        scan(scan_idx, cfg=cfg, providers=build_providers(cfg, only=["copilot"]))
        hits = search_mod.search_messages(scan_idx, "INCREMENTALCOPILOT")
        assert hits["total"] == 1
        assert hits["items"][0]["role"] == "user"
        # old content still present exactly once after the source re-parse
        assert search_mod.search_messages(scan_idx, "copilotmarker")["total"] == 2
    finally:
        scan_idx.close()


def test_no_storage(tmp_path):
    from sessiondex.provider.copilot import CopilotProvider

    assert CopilotProvider(tmp_path / "nowhere").discover() == []


def test_copilot_deduplicates_coexisting_json_and_jsonl_sessions(tmp_path):
    from sessiondex.provider.copilot import CopilotProvider

    sid = "dup-session-id"
    chat_dir = tmp_path / "workspaceStorage" / "abc" / "chatSessions"
    chat_dir.mkdir(parents=True)
    old_json = chat_dir / f"{sid}.json"
    new_jsonl = chat_dir / f"{sid}.jsonl"

    old_json.write_bytes(orjson.dumps({
        "version": 3,
        "sessionId": sid,
        "creationDate": 1000,
        "customTitle": "Snapshot Title",
        "requests": [{
            "requestId": "r1",
            "timestamp": 1000,
            "message": {"text": "DEDUPMARKER old"},
            "response": [{"value": "old answer"}],
        }],
    }))
    new_jsonl.write_bytes(orjson.dumps({
        "kind": 0,
        "v": {
            "version": 3,
            "sessionId": sid,
            "creationDate": 1000,
            "requests": [{
                "requestId": "r1",
                "timestamp": 1000,
                "message": {"text": "DEDUPMARKER new"},
                "response": [{"value": "new answer"}],
            }],
        },
    }) + b"\n")
    now = time.time_ns()
    os.utime(old_json, ns=(now - 10_000_000_000, now - 10_000_000_000))
    os.utime(new_jsonl, ns=(now, now))

    provider = CopilotProvider(tmp_path)
    metas = provider.discover()
    assert len(metas) == 1
    assert metas[0].sources == [str(new_jsonl)]
    assert metas[0].title == "Snapshot Title"

    index = Index(tmp_path / "index.sqlite")
    try:
        scan(index, providers={"copilot": provider})
        hits = search_mod.search_messages(index, "DEDUPMARKER")
        assert hits["total"] == 1
        assert hits["items"][0]["text"] == "DEDUPMARKER new"
    finally:
        index.close()


def test_copilot_custom_title_patch_large_kind1_and_bom_snapshot(tmp_path):
    from sessiondex.provider.copilot import CopilotProvider

    chat_dir = tmp_path / "workspaceStorage" / "abc" / "chatSessions"
    chat_dir.mkdir(parents=True)

    # 1. JSONL with kind=1 customTitle patch, >100KB kind=1 response update, and >100KB result noise
    sid1 = "patched-title-session"
    jsonl_path = chat_dir / f"{sid1}.jsonl"
    big_output = "X" * 105_000 + " LARGEKIND1MARKER"
    big_result_noise = "Y" * 105_000 + " IGNOREDRESULTNOISE"
    lines = [
        {
            "kind": 0,
            "v": {
                "version": 3,
                "sessionId": sid1,
                "creationDate": 1000,
                "requests": [{
                    "requestId": "r1",
                    "timestamp": 1000,
                    "message": {"text": "first prompt"},
                    "response": [{"value": "placeholder"}],
                }],
            },
        },
        {"kind": 1, "k": ["requests", 0, "response", 0], "v": {"value": big_output}},
        {"kind": 1, "k": ["requests", 0, "result"], "v": {"metadata": big_result_noise}},
        {"kind": 1, "k": ["customTitle"], "v": "动态补丁标题"},
    ]
    jsonl_path.write_bytes(b"\xef\xbb\xbf" + b"".join(orjson.dumps(x) + b"\n" for x in lines))

    # 2. >256KB JSON snapshot with UTF-8 BOM and customTitle near the end
    sid2 = "bom-large-snapshot"
    json_path = chat_dir / f"{sid2}.json"
    filler = "Z" * 300_000
    json_path.write_bytes(b"\xef\xbb\xbf" + orjson.dumps({
        "version": 3,
        "requests": [{
            "requestId": "r1",
            "timestamp": 2000,
            "message": {"text": filler + " BOMMARKER"},
            "response": [{"value": "ok"}],
        }],
        "sessionId": sid2,
        "creationDate": 2000,
        "customTitle": "末尾快照标题",
    }))

    provider = CopilotProvider(tmp_path)
    metas = {m.session_id: m for m in provider.discover()}
    assert metas[sid1].title == "动态补丁标题"
    assert metas[sid2].title == "末尾快照标题"

    index = Index(tmp_path / "index.sqlite")
    try:
        scan(index, providers={"copilot": provider})
        assert index.get_session("copilot", sid1)["title"] == "动态补丁标题"
        assert index.get_session("copilot", sid2)["title"] == "末尾快照标题"
        assert search_mod.search_messages(index, "LARGEKIND1MARKER")["total"] == 1
        assert search_mod.search_messages(index, "IGNOREDRESULTNOISE")["total"] == 0
        assert search_mod.search_messages(index, "BOMMARKER")["total"] == 1
    finally:
        index.close()


def test_copilot_events_deep_snippet_cwd_enrichment_and_dynamic_cap(tmp_path, monkeypatch):
    from sessiondex import model
    from sessiondex.provider.copilot import CopilotProvider

    sid = "state-deep-session"
    ev = tmp_path / "session-state" / sid / "events.jsonl"
    ev.parent.mkdir(parents=True)
    long_output = "head\n" + ("a" * 1600) + "\nDEEPSTATE99 tail"
    records = [
        {
            "type": "session.start",
            "timestamp": "2026-10-23T10:00:00.000Z",
            "data": {
                "sessionId": sid,
                "selectedModel": "copilot-cli-model",
                "context": {"cwd": r"C:\work\CopilotCLI"},
            },
        },
        {
            "type": "assistant.message",
            "timestamp": "2026-10-23T10:00:02.000Z",
            "data": {
                "content": "running tool",
                "toolRequests": [{"toolCallId": "c1", "name": "bash", "arguments": {"cmd": "ls"}}],
            },
        },
        {
            "type": "tool.execution_complete",
            "timestamp": "2026-10-23T10:00:03.000Z",
            "data": {
                "toolCallId": "c1",
                "success": True,
                "result": {"content": long_output},
            },
        },
    ]
    ev.write_bytes(b"".join(orjson.dumps(r) + b"\n" for r in records))

    provider = CopilotProvider(tmp_path)
    index = Index(tmp_path / "index.sqlite")
    try:
        scan(index, providers={"copilot": provider})
        # cwd enriched from session.start even without workspace.yaml
        assert index.get_session("copilot", sid)["cwd"] == r"C:\work\CopilotCLI"
        # deep hit past 1000-char preview regenerates highlighted snippet from events.jsonl
        hits = search_mod.search_messages(index, "DEEPSTATE99", cwd="C:/work/copilotcli")
        assert hits["total"] == 1
        assert "<mark>DEEPSTATE99</mark>" in hits["items"][0]["snippet"]
    finally:
        index.close()

    # model.TOOL_OUTPUT_CAP is read dynamically
    monkeypatch.setattr(model, "TOOL_OUTPUT_CAP", 12)
    out = _collect(provider, _meta(provider, sid))
    assert len(out[0].tools[0].output) == 12


def test_copilot_vscode_remote_workspace_cwd(tmp_path):
    from sessiondex.provider.copilot import _workspace_cwd

    ws_dir = tmp_path / "workspaceStorage" / "remote1"
    chat_dir = ws_dir / "chatSessions"
    chat_dir.mkdir(parents=True)
    (ws_dir / "workspace.json").write_text(
        '{"folder": "vscode-remote://ssh-remote%2Bcoder@example.com/home/coder/my%20proj"}',
        encoding="utf-8",
    )
    assert _workspace_cwd(chat_dir / "s1.jsonl") == "/home/coder/my proj"
