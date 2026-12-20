"""Provider parsing tests against synthetic fixtures."""
from __future__ import annotations

from pathlib import Path

import orjson
import pytest

from sessiondex.model import SessionMeta
from sessiondex.provider import PROVIDER_CLASSES, build_providers


@pytest.fixture()
def providers(cfg, built):
    return build_providers(cfg)


def _collect(provider, session):
    out = []
    provider.scan_source(
        session.sources[0] if session.sources else session.file_path,
        session,
        None,
        out.append,
    )
    return out


def test_all_providers_discovered(providers):
    assert set(providers) == {"claude", "zcode", "kimi", "dsh", "qoder", "opencode",
                            "antigravity", "copilot"}
    for name, provider in providers.items():
        sessions = provider.discover()
        assert sessions, f"{name} found no sessions"


def test_claude_parse(providers, built):
    provider = providers["claude"]
    metas = provider.discover()
    assert len(metas) == 1  # subagent transcripts group under the parent session
    meta = metas[0]
    assert meta.session_id == built["claude"]["session_id"]
    assert len(meta.sources) == 2  # main + subagents/agent-*.jsonl

    out = []
    provider.scan_source(meta.sources[0], meta, None, out.append)
    # tool_result carriers are skipped as standalone messages
    assert [m.role for m in out] == ["user", "assistant", "user", "assistant"]
    assert "ch011" in out[0].text
    assert out[0].cwd == "/home/user/proj"
    assert out[1].reasoning.startswith("先查看")
    assert out[1].model == "claude-test-1"
    assert out[1].tools[0].name == "Bash"
    assert "ch011.log" in out[1].tools[0].input_summary
    assert out[1].locator["line"] == 2
    # tool output attached back to the issuing assistant message
    grep_call = next(m for m in out if m.tools and m.tools[0].name == "Grep")
    assert "OUTNEAR3c1d" in grep_call.tools[0].output
    assert "OUTFAR9d31" in grep_call.tools[0].output

    sub_out = []
    provider.scan_source(meta.sources[1], meta, None, sub_out.append)
    assert sub_out and sub_out[0].subagent is True

    raw = provider.read_raw(out[0].locator)
    assert raw["message"]["content"].startswith("帮我优化")


def test_qoder_parse(providers, built):
    provider = providers["qoder"]
    meta = provider.discover()[0]
    msgs = _collect(provider, meta)
    assert msgs[0].role == "user" and "优惠券" in msgs[0].text
    assert msgs[1].tools[0].name == "EnterWorktree"


def test_kimi_parse(providers, built):
    provider = providers["kimi"]
    meta = provider.discover()[0]
    assert meta.cwd == "/home/user/kimi-demo"
    main = [s for s in meta.sources if Path(s).parent.name == "main"][0]
    out = []
    provider.scan_source(main, meta, None, out.append)
    assert [m.role for m in out] == ["user", "assistant"]
    assert "vBookmarks" in out[0].text
    assert out[1].reasoning == "需要读取数据库"
    assert out[1].model == "kimi-code/k9"
    # tool.call attached to the last assistant message
    assert out[1].tools[0].name == "Bash"
    assert "sqlite3" in out[1].tools[0].input_summary

    sub = [s for s in meta.sources if "agent-35" in s][0]
    sub_out = []
    provider.scan_source(sub, meta, None, sub_out.append)
    assert sub_out[0].subagent is True
    assert "ch011" in sub_out[0].text

    # reader mode: tool result preview attached
    recs = list(provider.iter_messages(meta))
    assistant = next(r for r in recs if r.role == "assistant" and r.tools)
    assert assistant.tools[0].result_preview == "42 bookmarks"


def test_kimi_step_protocol_and_incremental_rewind(tmp_path):
    from sessiondex.provider.kimi import KimiProvider

    wire = tmp_path / "agents" / "main" / "wire.jsonl"
    wire.parent.mkdir(parents=True)
    meta = SessionMeta(
        agent="kimi",
        session_id="kimi-v2",
        cwd="C:/work/kimi-v2",
        file_path=str(wire),
        sources=[str(wire)],
    )

    def event(line_type: str, **fields) -> dict:
        return {
            "type": "context.append_loop_event",
            "agentId": "main",
            "time": 1700000001000,
            "event": {"type": line_type, "turnId": "turn-1", **fields},
        }

    initial = [
        {"type": "profile.bind", "agentId": "main", "modelAlias": "kimi-v2-profile"},
        {
            "type": "context.append_message",
            "agentId": "main",
            "time": 1700000000000,
            "message": {
                "role": "user",
                "content": [{"type": "text", "text": "KIMIV2USER"}],
            },
        },
        event("step.begin", step=1),
        event(
            "content.part", step=1, block=0,
            part={"type": "think", "think": "KIMIV2THINK"},
        ),
        event(
            "content.part", step=1, block=1,
            part={"type": "text", "text": "KIMIV2TEXT"},
        ),
        event(
            "tool.call", step=1, toolCallId="call-v2-1",
            name="Bash", args={"command": "pytest"},
        ),
    ]
    wire.write_bytes(b"".join(orjson.dumps(rec) + b"\n" for rec in initial))

    provider = KimiProvider(tmp_path)
    out = []
    state = provider.scan_source(str(wire), meta, None, out.append)
    assert [(rec.role, rec.text) for rec in out] == [("user", "KIMIV2USER")]
    assert state["rewind_line"] == 3

    remaining = [
        event("tool.result", toolCallId="call-v2-1", result={"output": "KIMIV2OUTPUT"}),
        event("step.end", step=1, model="kimi-v2-model"),
        event("step.begin", step=2),
        event("tool.call", step=2, toolCallId="call-v2-2", name="Read", args={"path": "C:/work/a.py"}),
        event("tool.result", toolCallId="call-v2-2", result={"output": "KIMIV2TOOLOUTPUT"}),
        event("step.end", step=2, model="kimi-v2-model"),
    ]
    with wire.open("ab") as fh:
        fh.write(b"".join(orjson.dumps(rec) + b"\n" for rec in remaining))

    resumed = []
    state = provider.scan_source(str(wire), meta, state, resumed.append)
    assert len(resumed) == 2
    first, second = resumed
    assert first.text == "KIMIV2TEXT" and first.reasoning == "KIMIV2THINK"
    assert first.model == "kimi-v2-model"
    assert first.tools[0].output == "KIMIV2OUTPUT"
    assert second.text == "" and second.tools[0].name == "Read"
    assert second.tools[0].output == "KIMIV2TOOLOUTPUT"
    assert "rewind_line" not in state

    records = list(provider.iter_messages(meta))
    assert len(records) == 3
    assert records[1].tools[0].input == {"command": "pytest"}
    assert provider.read_raw(first.locator)["event"]["type"] == "step.begin"


def test_kimi_aborted_step_flushes_and_preserves_model_across_resume(tmp_path):
    from sessiondex.provider.kimi import KimiProvider

    wire = tmp_path / "agents" / "main" / "wire.jsonl"
    wire.parent.mkdir(parents=True)
    meta = SessionMeta(
        agent="kimi",
        session_id="kimi-aborted",
        cwd="C:/work/kimi-v2",
        file_path=str(wire),
        sources=[str(wire)],
    )

    def ev(turn_id: str, line_type: str, **fields) -> dict:
        return {
            "type": "context.append_loop_event",
            "agentId": "main",
            "time": 1700000001000,
            "event": {"type": line_type, "turnId": turn_id, **fields},
        }

    # Turn 1 starts a step with ISO startedAt and never gets step.end (aborted)
    part1 = [
        {"type": "profile.bind", "agentId": "main", "modelAlias": "kimi-v2-profile"},
        {
            "type": "context.append_message",
            "agentId": "main",
            "time": 1700000000000,
            "message": {"role": "user", "content": "TURN1_USER"},
        },
        ev("turn-1", "step.begin", step=1, startedAt="2026-10-22T03:00:01Z"),
        ev("turn-1", "content.part", step=1, part={"type": "text", "text": "ABORTED_STEP_TEXT"}),
    ]
    wire.write_bytes(b"".join(orjson.dumps(r) + b"\n" for r in part1))

    provider = KimiProvider(tmp_path)
    out1 = []
    state = provider.scan_source(str(wire), meta, None, out1.append)
    assert [r.text for r in out1] == ["TURN1_USER"]
    assert state["rewind_line"] == 3
    assert state["models"] == {"main": "kimi-v2-profile"}

    # Turn 2 arrives: new user turn + completed step without model on step.end + string tool.result
    part2 = [
        {
            "type": "context.append_message",
            "agentId": "main",
            "time": 1700000005000,
            "message": {"role": "user", "content": "TURN2_USER"},
        },
        ev("turn-2", "step.begin", step="step-a"),
        ev("turn-2", "content.part", step="step-a", part={"type": "text", "text": "TURN2_DONE"}),
        ev("turn-2", "tool.call", step="step-a", toolCallId="c-str", name="Bash", args={"cmd": "ls"}),
        ev("turn-2", "tool.result", toolCallId="c-str", result="plain string output"),
        ev("turn-2", "step.end", step="step-a"),
    ]
    with wire.open("ab") as fh:
        fh.write(b"".join(orjson.dumps(r) + b"\n" for r in part2))

    out2 = []
    state = provider.scan_source(str(wire), meta, state, out2.append)
    assert [(r.role, r.text, r.model) for r in out2] == [
        ("assistant", "ABORTED_STEP_TEXT", "kimi-v2-profile"),
        ("user", "TURN2_USER", "kimi-v2-profile"),
        ("assistant", "TURN2_DONE", "kimi-v2-profile"),
    ]
    assert out2[2].tools[0].output == "plain string output"
    assert "rewind_line" not in state


def test_dsh_parse(providers, built):
    provider = providers["dsh"]
    meta = provider.discover()[0]
    assert meta.session_id == built["dsh"]["session_id"]
    out = []
    provider.scan_source(meta.file_path, meta, None, out.append)
    assert [m.role for m in out] == ["user", "assistant"]
    assert out[0].cwd == "/home/user/dsh-proj"
    assert "deploy" in out[0].text
    assert out[1].reasoning == "先读脚本"
    assert out[1].model == "deepseek-test-1"
    assert out[1].tools[0].name == "bash"
    assert "deploy.sh" in out[1].tools[0].input_summary
    assert out[1].locator["line"] == 4

    recs = list(provider.iter_messages(meta))
    assistant = next(r for r in recs if r.tools)
    assert "deploy" in assistant.tools[0].result_preview

    raw = provider.read_raw(out[0].locator)
    assert raw["type"] == "user/message"


def test_zcode_parse(providers, built):
    provider = providers["zcode"]
    sessions = provider.discover()
    main = next(s for s in sessions if not s.subagent)
    sub = next(s for s in sessions if s.subagent)
    assert main.cwd == "/home/user/zcode-work"
    assert main.title == "数据库会话标题"
    out = []
    provider.scan_source(str(Path(built["zcode"]["db"])), main, None, out.append)
    # one pass reads the whole database: the subagent's message is emitted too,
    # and each record carries its OWN session id — the scanner binds rows by
    # that id, never by the session whose turn happened to trigger the scan
    assert [m.role for m in out] == ["user", "assistant", "user"]
    assert "构建失败" in out[0].text
    assert out[1].reasoning == "查看 CI 日志"
    assert out[1].model == "GLM-test-1"
    assert out[1].tools[0].name == "Read"
    assert "ci.log" in out[1].tools[0].input_summary
    assert out[1].locator["kind"] == "sqlite"
    assert out[1].locator["db"] == built["zcode"]["db"]
    assert out[0].session_id == main.session_id
    assert out[2].session_id == sub.session_id
    assert sub.subagent is True
    assert out[2].subagent is True

    raw = provider.read_raw(out[0].locator)
    assert raw["message"]["session_id"] == main.session_id
    assert raw["parts"]


def test_opencode_parse(providers, built):
    provider = providers["opencode"]
    meta = provider.discover()[0]
    out = []
    provider.scan_source(built["opencode"]["db"], meta, None, out.append)
    assert len(out) == 2
    assert out[1].tools[0].name == "Read"


def test_unknown_agent_raises():
    with pytest.raises(KeyError):
        PROVIDER_CLASSES["nope"]


def test_claude_iter_messages_attaches_tool_output_before_yielding(providers):
    """Streaming callers must see tool_result already attached when each record is yielded."""
    provider = providers["claude"]
    meta = provider.discover()[0]
    it = provider.iter_messages(meta)
    first = next(it)
    second = next(it)  # first assistant message with Bash call
    assert first.role == "user"
    assert second.role == "assistant" and second.tools[0].name == "Bash"
    assert second.tools[0].output == "boot ok"
    assert second.tools[0].result_preview == "boot ok"
    assert second.tools[0].input == {"command": "cat ch011.log | head -50"}


def test_kimi_reads_state_title_and_usage_record_model(tmp_path):
    from sessiondex.provider.kimi import KimiProvider

    session_dir = tmp_path / "sessions" / "wm_test" / "session_kimi_title"
    wire = session_dir / "agents" / "main" / "wire.jsonl"
    wire.parent.mkdir(parents=True)
    (session_dir / "state.json").write_bytes(
        orjson.dumps({
            "id": "session_kimi_title",
            "title": "Kimi 状态标题",
            "cwd": "C:/work/kimi-proj",
            "createdAt": "2026-10-22T03:00:00Z",
            "updatedAt": "2026-10-22T03:01:00Z",
            "agents": {"main": {}},
        })
    )
    events = [
        {
            "type": "context.append_message",
            "agentId": "main",
            "time": "2026-10-22T03:00:01Z",
            "message": {"role": "user", "content": [{"type": "text", "text": "hello kimi"}]},
        },
        {
            "type": "context.append_loop_event",
            "agentId": "main",
            "time": "2026-10-22T03:00:02Z",
            "event": {"type": "step.begin", "turnId": "t1", "step": 1},
        },
        {
            "type": "usage.record",
            "agentId": "main",
            "model": "kimi-code/k3.1-pro",
            "time": "2026-10-22T03:00:03Z",
        },
        {
            "type": "context.append_loop_event",
            "agentId": "main",
            "time": "2026-10-22T03:00:04Z",
            "event": {"type": "content.part", "turnId": "t1", "step": 1, "part": {"type": "text", "text": "hi"}},
        },
        {
            "type": "context.append_loop_event",
            "agentId": "main",
            "time": "2026-10-22T03:00:05Z",
            "event": {"type": "step.end", "turnId": "t1", "step": 1},
        },
    ]
    wire.write_bytes(b"\xef\xbb\xbf" + b"".join(orjson.dumps(e) + b"\n" for e in events))

    provider = KimiProvider(tmp_path)
    meta = provider.discover()[0]
    assert meta.title == "Kimi 状态标题"
    out = []
    provider.scan_source(str(wire), meta, None, out.append)
    assert out[1].model == "kimi-code/k3.1-pro"
    assert provider.read_raw({"path": str(wire), "line": 1})["type"] == "context.append_message"


def test_dsh_read_raw_out_of_bounds_raises_keyerror(providers, built):
    provider = providers["dsh"]
    meta = provider.discover()[0]
    with pytest.raises(KeyError):
        provider.read_raw({"path": meta.file_path, "line": 0})
    with pytest.raises(KeyError):
        provider.read_raw({"path": meta.file_path, "line": 9999})
