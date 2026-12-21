"""Tests for session/subagent token, cache hit, fresh input, large cache miss, and native cost telemetry."""
from __future__ import annotations

import json
import sqlite3
from pathlib import Path

import orjson
import pytest
import zstandard
from fastapi.testclient import TestClient
from typer.testing import CliRunner

from sessiondex import exporter, model as model_mod, search as search_mod
from sessiondex.api import create_app
from sessiondex.cli import app as cli_app
from sessiondex.config import Config
from sessiondex.index import Index
from sessiondex.provider import build_providers
from sessiondex.scanner import scan

runner = CliRunner()


def _write_jsonl(path: Path, records: list[dict]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    with open(path, "wb") as fh:
        for r in records:
            fh.write(orjson.dumps(r) + b"\n")


def _make_cfg(tmp_path: Path) -> Config:
    root = tmp_path / "agents"
    return Config(
        index_path=tmp_path / "index" / "index.sqlite",
        cache_dir=tmp_path / "cache",
        host="127.0.0.1",
        port=0,
        token=None,
        scan_interval=0,
        providers={
            "claude": root / "claude",
            "zcode": root / "zcode" / "db.sqlite",
            "kimi": root / "kimi",
            "dsh": root / "dsh",
            "qoder": root / "qoder",
            "opencode": root / "opencode" / "opencode.db",
            "antigravity": root / "antigravity",
            "copilot": root / "copilot",
        },
        cache_miss_threshold=20000,
    )


def test_claude_usage_dedup_cache_invalidation_and_inline_subagent(tmp_path):
    """Claude Code emits multiple JSONL lines per API message.id with identical usage;
    telemetry must deduplicate them, flag large cache misses, and split inline subagents."""
    cfg = _make_cfg(tmp_path)
    root = tmp_path / "agents"
    sid = "aaaaaaaa-1111-4222-8333-000000000001"
    main = root / "claude" / "projects" / "-work-demo" / f"{sid}.jsonl"

    # Turn 1 (msg_1): split across thinking + text + tool_use -> MUST count ONCE!
    # Warm cache: 2,000 uncached + 3,000 cache_write (= 5,000 fresh) + 45,000 cache_read (= 50,000 in), 90% hit
    usage_1 = {
        "input_tokens": 2000,
        "cache_creation_input_tokens": 3000,
        "cache_read_input_tokens": 45000,
        "output_tokens": 300,
        "output_tokens_details": {"thinking_tokens": 80},
    }
    # Turn 2 (msg_2): large cache invalidation! 60,000 uncached + 2,000 cache_read (= 62,000 in, 3.2% hit)
    usage_2 = {
        "input_tokens": 60000,
        "cache_creation_input_tokens": 0,
        "cache_read_input_tokens": 2000,
        "output_tokens": 500,
    }
    _write_jsonl(main, [
        {
            "type": "user", "uuid": "u1", "sessionId": sid, "cwd": "/work/demo",
            "timestamp": "2026-11-01T10:00:00Z",
            "message": {"role": "user", "content": "Analyze cache performance"},
        },
        {
            "type": "assistant", "uuid": "a1a", "sessionId": sid, "cwd": "/work/demo",
            "timestamp": "2026-11-01T10:00:01Z", "costUSD": 0.015,
            "message": {
                "id": "msg_api_1", "role": "assistant", "model": "claude-sonnet-4",
                "content": [{"type": "thinking", "thinking": "checking"}],
                "usage": usage_1,
            },
        },
        {
            "type": "assistant", "uuid": "a1b", "sessionId": sid, "cwd": "/work/demo",
            "timestamp": "2026-11-01T10:00:02Z", "costUSD": 0.015,
            "message": {
                "id": "msg_api_1", "role": "assistant", "model": "claude-sonnet-4",
                "content": [{"type": "text", "text": "Checking files"}],
                "usage": usage_1,
            },
        },
        {
            "type": "assistant", "uuid": "a1c", "sessionId": sid, "cwd": "/work/demo",
            "timestamp": "2026-11-01T10:00:03Z", "costUSD": 0.015,
            "message": {
                "id": "msg_api_1", "role": "assistant", "model": "claude-sonnet-4",
                "content": [{"type": "tool_use", "id": "t1", "name": "Read", "input": {"file_path": "a.py"}}],
                "usage": usage_1,
            },
        },
        {
            "type": "user", "uuid": "u2", "sessionId": sid, "cwd": "/work/demo",
            "timestamp": "2026-11-01T10:05:00Z",
            "message": {"role": "user", "content": "Continue after TTL"},
        },
        {
            "type": "assistant", "uuid": "a2", "sessionId": sid, "cwd": "/work/demo",
            "timestamp": "2026-11-01T10:05:05Z", "costUSD": 0.21,
            "message": {
                "id": "msg_api_2", "role": "assistant", "model": "claude-sonnet-4",
                "content": [{"type": "text", "text": "Rebuilding context"}],
                "usage": usage_2,
            },
        },
    ])

    # Inline subagent transcript
    sub = root / "claude" / "projects" / "-work-demo" / sid / "subagents" / "agent-sub99.jsonl"
    _write_jsonl(sub, [
        {
            "type": "assistant", "uuid": "s1", "sessionId": sid, "agentId": "sub99",
            "isSidechain": True, "cwd": "/work/demo",
            "timestamp": "2026-11-01T10:02:00Z", "costUSD": 0.025,
            "message": {
                "id": "msg_sub_1", "role": "assistant", "model": "claude-haiku-4",
                "content": [{"type": "text", "text": "Subagent summary"}],
                "usage": {
                    "input_tokens": 25000,
                    "cache_creation_input_tokens": 0,
                    "cache_read_input_tokens": 0,
                    "output_tokens": 200,
                },
            },
        },
    ])

    idx = Index(cfg.index_path)
    try:
        scan(idx, cfg=cfg, providers=build_providers(cfg))
        row = idx.get_session("claude", sid)
        assert row is not None
        # Total = msg_1 (50k in, 5k fresh, 45k cache_read, 3k cache_write, 300 out, 80 think, $0.015)
        #       + msg_2 (62k in, 60k fresh, 2k cache_read, 0 write, 500 out, $0.21)
        #       + sub   (25k in, 25k fresh, 0 cache_read, 0 write, 200 out, $0.025)
        assert row["input_tokens"] == 137000
        assert row["fresh_input_tokens"] == 90000
        assert row["cache_read_tokens"] == 47000
        assert row["cache_write_tokens"] == 3000
        assert row["output_tokens"] == 1000
        assert row["reasoning_tokens"] == 80
        assert row["cost_usd"] == pytest.approx(0.25, abs=1e-6)
        assert row["large_cache_misses"] == 2
        assert row["large_cache_miss_tokens"] == 85000

        bd = idx.session_usage_breakdown(int(row["id"]), cache_miss_threshold=20000)
        assert bd["main_usage"]["input_tokens"] == 112000
        assert bd["main_usage"]["large_cache_misses"] == 1
        assert bd["subagent_usage"]["input_tokens"] == 25000
        assert bd["subagent_usage"]["large_cache_misses"] == 1
        assert len(bd["subagents"]) == 1
        assert bd["subagents"][0]["id"] == "sub99"
        assert bd["subagents"][0]["kind"] == "inline"

        reasons = {ev["subagent_id"] or "main": ev["reason"] for ev in bd["cache_miss_events"]}
        # Main turn 2 followed a cached turn (prev_cache_read=45000) -> invalidation!
        # Subagent turn 1 had no prior cache -> cold_start!
        assert reasons["main"] == "invalidation"
        assert reasons["sub99"] == "cold_start"

        # Verify Markdown, Text, Outline, and HTML exports include telemetry
        md = exporter.export_session(idx, "claude", sid, fmt="md", cfg=cfg)
        assert md is not None
        assert "input_tokens: 137000" in md["content"]
        assert "fresh_input_tokens: 90000" in md["content"]
        assert "large_cache_misses: 2" in md["content"]
        assert "cost_usd: 0.25" in md["content"]
        assert "`sub99`" in md["content"]
        assert "LARGE CACHE MISS" in md["content"]

        outline = exporter.export_session(idx, "claude", sid, fmt="outline", cfg=cfg)
        assert outline is not None
        assert "Large cache misses" in outline["content"]
        assert "invalidation" in outline["content"]
        assert outline["outline"]["turns"][0]["usage"]["large_cache_misses"] == 0
        # Turn 2 contains both the main invalidation and the trailing subagent miss
        assert outline["outline"]["turns"][1]["usage"]["large_cache_misses"] == 2

        html = exporter.export_session(idx, "claude", sid, fmt="html", cfg=cfg)
        assert html is not None
        assert "LARGE CACHE MISS" in html["content"]
        assert "$0.2500" in html["content"]
    finally:
        idx.close()


def test_opencode_step_finish_copilot_events_dsh_and_antigravity_children(tmp_path):
    """Verify native token/cache/cost extraction across OpenCode (step-finish),
    Copilot (session.usage_record + chat metadata), dsh (DeepSeek cache hit/miss),
    and Antigravity (parent -> judge child session rollup)."""
    cfg = _make_cfg(tmp_path)
    root = tmp_path / "agents"

    # 1. OpenCode with step-finish tokens + parent/child sessions
    oc_db = root / "opencode" / "opencode.db"
    oc_db.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(oc_db)
    conn.executescript(
        """
        CREATE TABLE session(id TEXT PRIMARY KEY, directory TEXT, title TEXT,
                             time_created INTEGER, time_updated INTEGER, parent_id TEXT);
        CREATE TABLE message(id TEXT PRIMARY KEY, session_id TEXT, data TEXT, time_created INTEGER);
        CREATE TABLE part(id INTEGER PRIMARY KEY AUTOINCREMENT, message_id TEXT, data TEXT);
        """
    )
    conn.execute("INSERT INTO session VALUES('ses_main','/work/oc','OC Main',1000,5000,NULL)")
    conn.execute("INSERT INTO session VALUES('ses_child','/work/oc','OC Sub',2000,4000,'ses_main')")
    conn.execute(
        "INSERT INTO message VALUES('m1','ses_main',?,1100)",
        (orjson.dumps({"role": "assistant", "modelID": "glm-5", "cost": 0, "tokens": {"input": 0, "output": 0}}).decode(),),
    )
    conn.execute(
        "INSERT INTO part(message_id,data) VALUES('m1',?)",
        (orjson.dumps({"type": "text", "text": "OpenCode main reply"}).decode(),),
    )
    conn.execute(
        "INSERT INTO part(message_id,data) VALUES('m1',?)",
        (orjson.dumps({
            "type": "step-finish", "reason": "stop", "cost": 0.12,
            "tokens": {"total": 252327, "input": 250384, "output": 28, "reasoning": 123, "cache": {"read": 1792, "write": 0}},
        }).decode(),),
    )
    conn.execute(
        "INSERT INTO message VALUES('m2','ses_child',?,2100)",
        (orjson.dumps({"role": "assistant", "modelID": "glm-5-mini", "cost": 0.03,
                       "tokens": {"input": 1000, "output": 200, "cache": {"read": 9000, "write": 0}}}).decode(),),
    )
    conn.execute(
        "INSERT INTO part(message_id,data) VALUES('m2',?)",
        (orjson.dumps({"type": "text", "text": "OpenCode child reply"}).decode(),),
    )
    conn.commit()
    conn.close()

    # 2. Copilot CLI events with session.usage_record
    ev = root / "copilot" / "session-state" / "cop-1" / "events.jsonl"
    _write_jsonl(ev, [
        {"type": "session.start", "timestamp": "2026-11-01T09:00:00Z", "data": {"sessionId": "cop-1", "context": {"cwd": "/work/cop"}}},
        {"type": "user.message", "timestamp": "2026-11-01T09:00:01Z", "data": {"content": "Check copilot usage"}},
        {"type": "assistant.message", "timestamp": "2026-11-01T09:00:02Z", "data": {"content": "Checked", "model": "gpt-5", "apiCallId": "call_1"}},
        {"type": "session.usage_record", "timestamp": "2026-11-01T09:00:03Z", "data": {"usage": {
            "providerType": "openai", "apiCallId": "call_1",
            "inputTokens": 40000, "cacheReadTokens": 10000, "cacheWriteTokens": 0,
            "outputTokens": 400, "reasoningTokens": 100, "cost": 0.08,
        }}},
    ])

    # 3. dsh with DeepSeek prompt_cache_hit_tokens / prompt_cache_miss_tokens
    dsh_file = root / "dsh" / "sessions" / "--work-dsh" / "session-d1" / "session.v4.jsonl.zstd"
    dsh_file.parent.mkdir(parents=True, exist_ok=True)
    dsh_lines = b"".join(orjson.dumps(r) + b"\n" for r in [
        {"type": "session", "version": 4, "id": "d1", "createdAt": 1730000000000, "cwd": "/work/dsh", "origin": "main"},
        {"type": "assistant/message", "seq": 1, "time": 1730000001000, "data": {
            "usage": {"prompt_cache_hit_tokens": 30000, "prompt_cache_miss_tokens": 2000, "completion_tokens": 350, "cost_usd": 0.01},
            "message": {"role": "assistant", "source": {"model": "deepseek-v4"}, "content": [{"type": "text", "text": "dsh answer"}]},
        }},
    ])
    dsh_file.write_bytes(zstandard.ZstdCompressor().compress(dsh_lines))

    idx = Index(cfg.index_path)
    try:
        scan(idx, cfg=cfg, providers=build_providers(cfg))

        # OpenCode main + child linkage & rollup
        oc_main = idx.get_session("opencode", "ses_main")
        assert oc_main is not None
        assert oc_main["input_tokens"] == 252176  # 250384 + 1792
        assert oc_main["fresh_input_tokens"] == 250384
        assert oc_main["cache_read_tokens"] == 1792
        assert oc_main["output_tokens"] == 151  # 28 + 123 reasoning
        assert oc_main["large_cache_misses"] == 1
        assert oc_main["cost_usd"] == pytest.approx(0.12, abs=1e-6)

        bd = idx.session_usage_breakdown(int(oc_main["id"]))
        assert len(bd["subagents"]) == 1
        assert bd["subagents"][0]["kind"] == "session"
        assert bd["subagents"][0]["session_id"] == "ses_child"
        assert bd["usage_with_children"]["input_tokens"] == 252176 + 10000
        assert bd["usage_with_children"]["cost_usd"] == pytest.approx(0.15, abs=1e-6)

        # Child links back to parent
        oc_child = idx.get_session("opencode", "ses_child")
        child_bd = idx.session_usage_breakdown(int(oc_child["id"]))
        assert child_bd["parent_session"]["session_id"] == "ses_main"
        assert child_bd["parent_session"]["indexed"] is True

        # Copilot OpenAI-style: 40k total input - 10k cache_read = 30k fresh (25% hit -> large cache miss!)
        cop = idx.get_session("copilot", "cop-1")
        assert cop is not None
        assert cop["input_tokens"] == 40000
        assert cop["fresh_input_tokens"] == 30000
        assert cop["cache_read_tokens"] == 10000
        assert cop["output_tokens"] == 400
        assert cop["large_cache_misses"] == 1
        assert cop["cost_usd"] == pytest.approx(0.08, abs=1e-6)

        # dsh DeepSeek cache hit/miss
        dsh = idx.get_session("dsh", "session-d1")
        assert dsh is not None
        assert dsh["input_tokens"] == 32000
        assert dsh["fresh_input_tokens"] == 2000
        assert dsh["cache_read_tokens"] == 30000
        assert dsh["large_cache_misses"] == 0
    finally:
        idx.close()

    # REST API + CLI verification
    client = TestClient(create_app(cfg))
    r_stats = client.get("/api/sessions/opencode/ses_main/stats")
    assert r_stats.status_code == 200
    sb = r_stats.json()
    assert sb["usage"]["large_cache_misses"] == 1
    assert len(sb["subagents"]) == 1

    # Order sessions by misses / tokens / cost
    by_misses = client.get("/api/sessions", params={"order": "misses"}).json()["items"]
    assert by_misses[0]["session_id"] == "ses_main"
    by_cost = client.get("/api/sessions", params={"order": "cost"}).json()["items"]
    assert by_cost[0]["session_id"] == "ses_main"

    # Insights reports aggregate usage and top_cache_miss_sessions
    ins = client.get("/api/insights").json()
    assert ins["usage"]["has_usage"] is True
    assert ins["usage"]["large_cache_misses"] == 2
    assert len(ins["top_cache_miss_sessions"]) == 2

    # CLI `sessiondex stats`
    env = {
        "SESSIONDEX_INDEX": str(cfg.index_path),
        "SESSIONDEX_CACHE_DIR": str(cfg.cache_dir),
        "SESSIONDEX_PROVIDERS_DIR": str(root),
    }
    res = runner.invoke(cli_app, ["stats", "opencode", "ses_main", "--json"], env=env)
    assert res.exit_code == 0, res.output
    cli_data = json.loads(res.output)
    assert cli_data["usage"]["fresh_input_tokens"] == 250384
    assert cli_data["subagents"][0]["session_id"] == "ses_child"
