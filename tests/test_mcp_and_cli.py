"""MCP server and CLI tests."""
from __future__ import annotations

import asyncio
import json
import re
from datetime import datetime, timedelta
from pathlib import Path

import pytest
from typer.testing import CliRunner

from sessiondex import __version__
from sessiondex.cli import app as cli_app
from sessiondex.config import Config
from sessiondex.index import Index
from sessiondex.mcp_server import build_mcp
from sessiondex.provider import build_providers
from sessiondex.scanner import scan

runner = CliRunner()


@pytest.fixture()
def scanned(cfg, built):
    index = Index(cfg.index_path)
    scan(index, cfg=cfg, providers=build_providers(cfg))
    index.close()
    return cfg


def _env_for(cfg: Config):
    env = {
        "SESSIONDEX_INDEX": str(cfg.index_path),
        "SESSIONDEX_CACHE_DIR": str(cfg.cache_dir),
    }
    env.update({f"SESSIONDEX_{a.upper()}_DIR": str(p) for a, p in cfg.providers.items()
                if a not in ("zcode", "opencode")})
    env["SESSIONDEX_ZCODE_DB"] = str(cfg.providers["zcode"])
    env["SESSIONDEX_OPENCODE_DB"] = str(cfg.providers["opencode"])
    return env


# -- MCP ----------------------------------------------------------------------


def test_mcp_tools_listed(scanned):
    mcp = build_mcp(scanned)
    names = {t.name for t in asyncio.run(mcp.list_tools())}
    assert names == {
        "ensure_service",
        "search_sessions", "list_sessions", "read_session",
        "list_agents", "list_tools", "list_models", "refresh_index",
    }


def _call_raw(mcp, name, args):
    """Invoke a tool and return the raw result across mcp SDK majors."""
    return asyncio.run(mcp.call_tool(name, args))


def _call(mcp, name, args) -> str:
    """Invoke a tool and return its text output across mcp SDK majors."""
    res = _call_raw(mcp, name, args)
    if isinstance(res, tuple):  # mcp 1.x: (content_blocks, structured)
        return res[0][0].text
    return res.content[0].text  # mcp 2.x: CallToolResult


def _structured(mcp, name, args):
    res = _call_raw(mcp, name, args)
    if isinstance(res, tuple):  # mcp 1.x
        return res[1]
    return getattr(res, "structured_content", None)


def _append_claude(built, content: str, *, sid: str | None = None) -> None:
    with open(built["claude"]["main"], "ab") as fh:
        fh.write(
            (
                json.dumps({
                    "type": "user",
                    "timestamp": "2026-10-22T12:00:00Z",
                    "cwd": "/home/user/proj",
                    "sessionId": sid or built["claude"]["session_id"],
                    "message": {"role": "user", "content": content},
                })
                + "\n"
            ).encode("utf-8")
        )


def test_mcp_hidden_aliases_still_callable(scanned, built):
    """Older tool names are not advertised but keep working for agents that
    learned them from older skill text; nothing is published twice."""
    mcp = build_mcp(scanned)
    listed = {t.name for t in asyncio.run(mcp.list_tools())}
    assert not ({"export_session", "get_session_messages"} & listed)
    sid = built["claude"]["session_id"]

    outline = _call(mcp, "export_session", {"agent": "claude", "session_id": sid, "format": "outline"})
    assert "# Outline:" in outline
    # a legacy extra argument is ignored rather than rejected
    legacy = _call(mcp, "get_session_messages",
                   {"agent": "claude", "session_id": sid, "limit": 1, "include_raw": True})
    assert "claude" in legacy
    for name, args in (
        ("read_session", {"session_id": sid}),
        ("export_session", {"session_id": sid}),
        ("get_session_messages", {"session_id": sid}),
        ("search_sessions", {"q": "ch011"}),
    ):
        assert _structured(mcp, name, args) is None


def test_mcp_search_and_read(scanned, built):
    mcp = build_mcp(scanned)
    result = json.loads(_call(mcp, "search_sessions", {"q": "ch011", "agent": "zcode"}))
    assert result["total"] == 1
    item = result["items"][0]
    # compact row: just what is needed to judge the hit and read on
    assert set(item) == {"id", "agent", "session_id", "title", "role", "ts", "snippet"}
    assert item["agent"] == "zcode" and "<mark>" not in item["snippet"]
    assert "age_s" in result["index"]
    sid = item["session_id"]

    # read_session defaults: markdown, compact parts, reminders stripped, no telemetry
    text = _call(mcp, "read_session", {"session_id": sid})
    assert f"session_id: {sid}" in text and "构建失败" in text
    assert "**Usage**" not in text and "LARGE CACHE MISS" not in text
    # agent is optional: the id alone (even a prefix) resolves across agents
    assert "构建失败" in _call(mcp, "read_session", {"session_id": sid[:12]})

    agents = json.loads(_call(mcp, "list_agents", {}))
    assert {a["agent"] for a in agents} == {
        "claude", "zcode", "kimi", "dsh", "qoder", "opencode", "antigravity",
        "copilot"
    }

    tools = json.loads(_call(mcp, "list_tools", {"agent": "qoder"}))
    assert tools[0]["tool"] == "EnterWorktree"

    sessions = json.loads(_call(mcp, "list_sessions", {"q": "优惠券"}))
    assert sessions["total"] == 1
    assert set(sessions["items"][0]) >= {"agent", "session_id", "title", "best_message_id", "best_snippet"}
    assert "usage" not in sessions["items"][0]

    # without the background service the refresh runs in-process and completes
    refreshed = json.loads(_call(mcp, "refresh_index", {}))
    assert refreshed["mode"] == "in-process" and refreshed["done"] is True
    assert "agents" in refreshed and "age_s" in refreshed["index"]


def test_mcp_search_verbose_rows_keep_web_ui_shape(scanned):
    mcp = build_mcp(scanned)
    full = json.loads(_call(mcp, "search_sessions", {"q": "ch011", "agent": "zcode", "verbose": True}))
    item = full["items"][0]
    assert {"text", "tools", "locator", "session", "snippet", "model"} <= set(item)
    assert "<mark>" in item["snippet"]


def test_mcp_antigravity(scanned, built):
    """The tools cover agy's own conversations, judges included."""
    mcp = build_mcp(scanned)
    agents = {a["agent"] for a in json.loads(_call(mcp, "list_agents", {}))}
    assert "antigravity" in agents

    result = json.loads(_call(mcp, "list_sessions", {"q": "评审包", "agent": "antigravity"}))
    assert result["total"] == 1
    assert result["items"][0]["subagent"] is True
    judge_id = result["items"][0]["session_id"]

    detail = json.loads(_call(mcp, "read_session", {
        "session_id": judge_id, "format": "json", "parts": "standard",
    }))
    assert detail["total"] == 2
    assert detail["messages"][0]["role"] == "user"  # the delegated task
    assert "AGYJUDGE5d0a" in detail["messages"][1]["tools"][0]["result_preview"]

    tools = json.loads(_call(mcp, "list_tools", {"agent": "antigravity"}))
    assert {t["tool"] for t in tools} == {"read_file", "run_command"}


def test_mcp_today_filter(scanned):
    mcp = build_mcp(scanned)
    result = json.loads(_call(mcp, "search_sessions", {"date_from": "today"}))
    assert result["total"] == 0  # fixtures are dated 2026-10-20..22
    assert "hint" not in result["index"]  # today started before the scan: nothing to explain


def test_mcp_model_fields_and_errors(scanned, built):
    mcp = build_mcp(scanned)
    # Regression: search_sessions used to silently ignore `model`
    by_model = json.loads(_call(mcp, "search_sessions", {"q": "ch011", "model": "claude-test-1", "verbose": True}))
    assert by_model["total"] >= 1
    assert all(it["model"] == "claude-test-1" for it in by_model["items"])
    assert json.loads(_call(mcp, "search_sessions", {"q": "ch011", "model": "no-such-model"}))["total"] == 0

    # Field-scoped FTS search
    in_out = json.loads(_call(mcp, "search_sessions", {"q": "OUTFAR9d31", "fields": "outputs"}))
    assert in_out["total"] == 1
    in_text = json.loads(_call(mcp, "search_sessions", {"q": "OUTFAR9d31", "fields": "text"}))
    assert in_text["total"] == 0

    # list_models tool
    models = json.loads(_call(mcp, "list_models", {}))
    assert any(m["model"] == "GLM-test-1" for m in models)

    # list_sessions with tool filter + best_snippet
    by_tool = json.loads(_call(mcp, "list_sessions", {"q": "deploy", "tool": "bash", "verbose": True}))
    assert by_tool["total"] == 1
    assert by_tool["items"][0]["agent"] == "dsh"
    assert by_tool["items"][0]["best_message_id"] is not None
    assert "<mark>" in by_tool["items"][0]["best_snippet"]

    # Invalid date returns JSON error instead of raising
    bad = json.loads(_call(mcp, "search_sessions", {"date_from": "not-a-date"}))
    assert "error" in bad


def test_mcp_zero_hit_diagnostics_and_relaxation(scanned, built):
    """A zero-hit AND query is retried loose and says so; a true zero reports
    which term killed it; a window past the last scan is flagged."""
    mcp = build_mcp(scanned)
    _append_claude(built, "启动速度，优化度优秀，但毫无关系的词")
    _call(mcp, "refresh_index", {"agent": "claude"})

    # bigram phrase misses (the run is not an exact substring); the loose retry
    # (same bigrams, any adjacency) hits and tags the result
    loose = json.loads(_call(mcp, "search_sessions", {"q": "启动速度优化", "agent": "claude"}))
    assert loose["strict_total"] == 0 and loose["relaxed"] == "loose" and loose["total"] == 1
    assert loose["note"]

    # one term is nowhere: falls through to any-term matching
    anyhit = json.loads(_call(mcp, "search_sessions", {"q": "启动速度优化 完全无关词", "agent": "claude"}))
    assert anyhit["relaxed"] == "any" and anyhit["total"] >= 1

    # strict=true keeps the plain AND semantics
    strict = json.loads(_call(mcp, "search_sessions", {"q": "启动速度优化", "agent": "claude", "strict": True}))
    assert strict["total"] == 0 and "relaxed" not in strict

    # a true zero is explained instead of being an empty list
    zero = json.loads(_call(mcp, "search_sessions", {"q": "不存在词汇 虚构词条", "agent": "claude"}))
    assert zero["total"] == 0 and "relaxed" not in zero
    assert zero["term_hits"] == {"不存在词汇": 0, "虚构词条": 0}
    assert "age_s" in zero["index"]

    # a window that starts after the last scan cannot be in the index yet
    future = (datetime.now() + timedelta(hours=1)).isoformat()
    hint = json.loads(_call(mcp, "search_sessions", {"date_from": future}))["index"]["hint"]
    assert "refresh_index" in hint


def test_mcp_injected_user_rows_excluded_by_default(scanned, built):
    """Harness-injected environment/skill rows are neither matched nor read
    back as prompts unless asked for."""
    mcp = build_mcp(scanned)
    _append_claude(built, "# Environment\nYou have been invoked in the following environment: INJECTEDMARKER\n")
    _call(mcp, "refresh_index", {"agent": "claude"})

    assert json.loads(_call(mcp, "search_sessions", {"q": "INJECTEDMARKER"}))["total"] == 0
    assert json.loads(_call(mcp, "search_sessions", {"q": "INJECTEDMARKER", "include_injected": True}))["total"] == 1
    text = _call(mcp, "read_session", {
        "agent": "claude", "session_id": built["claude"]["session_id"], "format": "dialogue",
    })
    assert "INJECTEDMARKER" not in text
    raw = _call(mcp, "read_session", {
        "agent": "claude", "session_id": built["claude"]["session_id"], "format": "dialogue",
        "strip_reminders": False,
    })
    assert "INJECTEDMARKER" in raw


def test_mcp_hook_result_stripped_with_reminders(scanned, built):
    """Kimi's UserPromptSubmit hook block is dropped from the prompt."""
    mcp = build_mcp(scanned)
    wire = Path(built["kimi"]["dir"]) / "agents" / "main" / "wire.jsonl"
    with open(wire, "ab") as fh:
        fh.write(
            (
                json.dumps({
                    "type": "agent.message.appended",
                    "agentId": "main",
                    "time": 1730000030000,
                    "message": {
                        "tracked": True,
                        "createdAt": "2026-10-22T03:00:30.000Z",
                        "message": {
                            "role": "user",
                            "content": [{
                                "type": "text",
                                "text": '<hook_result hook_event="UserPromptSubmit">\n[agentbus] HOOKNOISE\n</hook_result>\n\n真正的问题 HOOKPROMPT',
                            }],
                        },
                    },
                })
                + "\n"
            ).encode("utf-8")
        )
    _call(mcp, "refresh_index", {"agent": "kimi"})
    args = {"agent": "kimi", "session_id": built["kimi"]["session_id"], "format": "dialogue"}
    text = _call(mcp, "read_session", args)
    assert "HOOKPROMPT" in text and "HOOKNOISE" not in text and "<hook_result" not in text
    assert "HOOKNOISE" in _call(mcp, "read_session", {**args, "strip_reminders": False})


def test_mcp_usage_telemetry_is_opt_in(scanned, built):
    mcp = build_mcp(scanned)
    sid = built["claude"]["session_id"]
    outline = _call(mcp, "read_session", {"session_id": sid, "format": "outline"})
    assert "**Usage**" not in outline and "Large cache misses" not in outline
    data = json.loads(_call(mcp, "read_session", {"session_id": sid, "format": "json"}))
    assert data["session"]["stats"] is None
    assert all("usage" not in m for m in data["messages"])
    data = json.loads(_call(mcp, "read_session", {"session_id": sid, "format": "json", "include_usage": True}))
    assert data["session"]["stats"] is not None


def test_mcp_read_session_truncates_at_message_boundary(scanned, built):
    mcp = build_mcp(scanned)
    sid = built["claude"]["session_id"]
    full = _call(mcp, "read_session", {"agent": "claude", "session_id": sid, "parts": "full"})
    assert len(full) > 2500
    cut = _call(mcp, "read_session", {"agent": "claude", "session_id": sid, "parts": "full", "max_inline_chars": 2500})
    assert len(cut) <= 2500 + 120 and "inline output truncated at a message boundary" in cut
    m = re.search(r"Continue with start=(\d+)", cut)
    assert m, cut[-300:]
    shown = [int(h) for h in re.findall(r"^## \[#(\d+)\]", cut, re.M)]
    assert shown and max(shown) < int(m.group(1))  # the note points past every shown message
    rest = _call(mcp, "read_session", {"agent": "claude", "session_id": sid, "parts": "full", "start": int(m.group(1))})
    assert f"[#{m.group(1)}]" in rest


def test_mcp_read_session_not_found_rescans_and_explains(scanned, built):
    mcp = build_mcp(scanned)
    # a session written after the last scan: the automatic rescan finds it
    new_sid = "22222222-aaaa-4bbb-8ccc-000000000009"
    _append_claude(built, "FRESHSESSION just written", sid=new_sid)
    out = _call(mcp, "read_session", {"agent": "claude", "session_id": new_sid, "format": "dialogue"})
    assert "FRESHSESSION" in out

    # unknown id: an actionable error, not a bare "not found"
    err = json.loads(_call(mcp, "read_session", {"agent": "claude", "session_id": "99999999-aaaa-4bbb-8ccc-000000000009"}))
    assert err["error"].startswith("session not found")
    assert err["rescanned"] == ["claude"] and "hint" in err and "age_s" in err["index"]

    # wrong agent: the id is reported where it actually lives
    wrong = json.loads(_call(mcp, "read_session", {"agent": "kimi", "session_id": built["claude"]["session_id"]}))
    assert any("exists under another agent" in s for s in wrong["suggestions"])


def test_mcp_enum_arguments_are_validated(scanned, built):
    mcp = build_mcp(scanned)
    sid = built["claude"]["session_id"]
    with pytest.raises(Exception, match="Input should be"):
        _call(mcp, "read_session", {"session_id": sid, "format": "bogus"})
    with pytest.raises(Exception, match="'bm25' or 'ts'"):
        _call(mcp, "search_sessions", {"q": "x", "order": "tokens"})
    with pytest.raises(Exception, match="'bm25', 'ts'"):
        _call(mcp, "list_sessions", {"q": "x", "order": "weird"})
    # a parts preset is accepted as the format: markdown rendered with it
    md = _call(mcp, "read_session", {"session_id": sid, "format": "dialogue"})
    assert "帮我优化 ch011" in md and "<summary>Thinking" not in md


def test_mcp_rows_are_emitted_one_per_line(scanned):
    """Large payloads stay valid JSON but put each row on its own line, so a
    client that truncates long lines keeps whole rows."""
    mcp = build_mcp(scanned)
    raw = _call(mcp, "search_sessions", {"q": "ch011", "verbose": True})
    assert len(raw) > 1800
    body = json.loads(raw)
    lines = raw.splitlines()
    assert len(lines) == len(body["items"]) + 2
    assert lines[0].endswith("[") and lines[-1] == "]}"
    small = _call(mcp, "search_sessions", {"q": "ch011", "agent": "zcode"})
    assert "\n" not in small  # small payloads stay on one line


def test_mcp_read_session_inline_and_file(scanned, built, tmp_path):
    mcp = build_mcp(scanned)
    sid = built["claude"]["session_id"]

    outline = _call(mcp, "read_session", {"session_id": sid[:12], "format": "outline"})
    assert "# Outline:" in outline and "Turn 1" in outline

    md = _call(mcp, "read_session", {"agent": "auto", "session_id": sid[:12], "format": "md", "parts": "dialogue"})
    assert "agent: claude" in md and "帮我优化 ch011" in md
    assert "<summary>Thinking" not in md

    # Writing to a file returns a compact JSON manifest, not the transcript
    out_file = tmp_path / "dump.txt"
    manifest = json.loads(_call(mcp, "read_session", {
        "agent": "claude", "session_id": sid, "parts": "full", "output_path": str(out_file),
    }))
    assert manifest["format"] == "text"
    assert manifest["path"] == str(out_file.resolve())
    assert manifest["bytes"] > 1500
    assert "OUTFAR9d31" in out_file.read_text(encoding="utf-8")

    tail = json.loads(_call(mcp, "read_session", {
        "agent": "claude", "session_id": sid, "parts": "dialogue", "tail": 1, "format": "json",
    }))
    assert tail["returned"] == 1
    assert "tools" not in tail["messages"][0]


def test_mcp_read_session_date_filter(scanned, built):
    mcp = build_mcp(scanned)
    sid = built["claude"]["session_id"]
    empty = json.loads(_call(mcp, "read_session", {
        "agent": "claude", "session_id": sid, "date_from": "2099-01-01", "format": "json",
    }))
    assert empty["returned"] == 0
    bad = json.loads(_call(mcp, "read_session", {
        "agent": "claude", "session_id": sid, "date_from": "not-a-date", "format": "json",
    }))
    assert "error" in bad


# -- CLI ----------------------------------------------------------------------


def test_cli_scan_and_search(scanned, built, monkeypatch):
    for k, v in _env_for(scanned).items():
        monkeypatch.setenv(k, v)
    r = runner.invoke(cli_app, ["scan"])
    assert r.exit_code == 0, r.output
    assert "messages indexed" in r.output

    r = runner.invoke(cli_app, ["search", "ch011", "--agent", "zcode", "--json"])
    assert r.exit_code == 0, r.output
    body = json.loads(r.stdout)
    assert body["total"] == 1

    r = runner.invoke(cli_app, ["search", "优惠券", "--role", "user"])
    assert r.exit_code == 0 and "qoder" in r.output

    r = runner.invoke(cli_app, ["sessions", "启动", "--json"])
    assert r.exit_code == 0
    assert json.loads(r.stdout)["total"] == 1

    sid = built["claude"]["session_id"]
    r = runner.invoke(cli_app, ["show", "claude", sid, "--json"])
    assert r.exit_code == 0, r.output
    body = json.loads(r.stdout)
    assert body["total"] == 7

    r = runner.invoke(cli_app, ["status", "--json"])
    assert r.exit_code == 0
    assert json.loads(r.stdout)["sessions"] >= 7

    r = runner.invoke(cli_app, ["agents"])
    assert r.exit_code == 0 and "opencode" in r.output

    r = runner.invoke(cli_app, ["tools"])
    assert r.exit_code == 0 and "Bash" in r.output

    r = runner.invoke(cli_app, ["version"])
    assert __version__ in r.output


def test_cli_antigravity(scanned, built, monkeypatch):
    for k, v in _env_for(scanned).items():
        monkeypatch.setenv(k, v)
    r = runner.invoke(cli_app, ["tools", "--agent", "antigravity"])
    assert r.exit_code == 0 and "run_command" in r.output

    r = runner.invoke(cli_app, ["sessions", "agycover", "--agent", "antigravity", "--json"])
    assert r.exit_code == 0, r.output
    body = json.loads(r.stdout)
    assert body["total"] == 1 and body["items"][0]["title"] == "Coverage Review"

    sid = built["antigravity"]["session_id"]
    r = runner.invoke(cli_app, ["show", "antigravity", sid, "--json"])
    assert r.exit_code == 0, r.output
    assert json.loads(r.stdout)["total"] == 3


def test_cli_export_and_enhancements(scanned, built, monkeypatch, tmp_path):
    for k, v in _env_for(scanned).items():
        monkeypatch.setenv(k, v)
    sid = built["claude"]["session_id"]

    # export to stdout in text / jsonl / outline
    r = runner.invoke(cli_app, ["export", "claude", sid[:12], "-f", "txt", "-P", "dialogue"])
    assert r.exit_code == 0, r.output
    assert "帮我优化 ch011" in r.stdout

    r = runner.invoke(cli_app, ["export", "auto", sid[:12], "-f", "outline"])
    assert r.exit_code == 0, r.output
    assert "# Outline:" in r.stdout

    # export to file with --json manifest
    out_md = tmp_path / "claude.md"
    r = runner.invoke(cli_app, [
        "export", "claude", sid, "-P", "full", "-o", str(out_md), "--json",
    ])
    assert r.exit_code == 0, r.output
    manifest = json.loads(r.stdout)
    assert manifest["format"] == "markdown"
    assert out_md.is_file() and "OUTFAR9d31" in out_md.read_text(encoding="utf-8")

    # comma-separated filters & --in & sessions --tool & agents/tools --json
    r = runner.invoke(cli_app, ["search", "OUTFAR9d31", "--in", "outputs", "--json"])
    assert r.exit_code == 0 and json.loads(r.stdout)["total"] == 1

    r = runner.invoke(cli_app, ["search", "--tool", "Bash,EnterWorktree", "--json"])
    assert r.exit_code == 0
    assert {"claude", "qoder"} <= {it["agent"] for it in json.loads(r.stdout)["items"]}

    r = runner.invoke(cli_app, ["sessions", "--tool", "EnterWorktree", "--json"])
    assert r.exit_code == 0
    s_body = json.loads(r.stdout)
    assert s_body["total"] == 1 and s_body["items"][0]["agent"] == "qoder"

    r = runner.invoke(cli_app, ["agents", "--json"])
    assert r.exit_code == 0 and len(json.loads(r.stdout)) == 8

    r = runner.invoke(cli_app, ["tools", "--json"])
    assert r.exit_code == 0 and any(t["tool"] == "Bash" for t in json.loads(r.stdout))

    # scan --full --agent claude must NOT wipe other agents
    r = runner.invoke(cli_app, ["scan", "--full", "--agent", "claude", "--quiet"])
    assert r.exit_code == 0, r.output
    r = runner.invoke(cli_app, ["agents", "--json"])
    assert len(json.loads(r.stdout)) == 8


def test_cli_compact_relaxed_and_no_usage(scanned, built, monkeypatch):
    for k, v in _env_for(scanned).items():
        monkeypatch.setenv(k, v)
    sid = built["claude"]["session_id"]

    r = runner.invoke(cli_app, ["search", "ch011", "--agent", "zcode", "--json", "--compact"])
    assert r.exit_code == 0, r.output
    body = json.loads(r.stdout)
    assert body["total"] == 1
    assert set(body["items"][0]) == {"id", "agent", "session_id", "title", "role", "ts", "snippet"}
    assert "age_s" in body["index"]

    # a true zero reports per-term hits and the index age
    r = runner.invoke(cli_app, ["search", "zzqqxx zzqqyy", "--json", "--relaxed"])
    assert r.exit_code == 0, r.output
    body = json.loads(r.stdout)
    assert body["total"] == 0 and body["term_hits"] == {"zzqqxx": 0, "zzqqyy": 0}

    r = runner.invoke(cli_app, ["sessions", "优惠券", "--json", "--compact"])
    assert r.exit_code == 0 and json.loads(r.stdout)["total"] == 1
    assert "usage" not in json.loads(r.stdout)["items"][0]

    # telemetry stays in CLI exports unless asked off
    r = runner.invoke(cli_app, ["export", "claude", sid, "-f", "outline", "--no-usage"])
    assert r.exit_code == 0, r.output
    assert "**Usage**" not in r.stdout

    # `session not found` says what it tried
    r = runner.invoke(cli_app, ["show", "claude", "99999999-aaaa-4bbb-8ccc-000000000009"])
    assert r.exit_code == 1
    assert "session not found" in r.output and "rescan" in r.output


def test_mcp_truncate_inline_oversized_fenced_and_preset_output_path(scanned, built, tmp_path):
    """Single oversized message never loops on start=<same>; fenced headers
    inside a body are ignored; format='dialogue' respects output_path ext."""
    from sessiondex import exporter

    # 1. Single oversized message #0 followed by #1: must show head of #0 and point to #1
    body0 = "A" * 2600
    md_doc = (
        "---\nagent: claude\nsession_id: s1\n---\n\n# s1\n\n"
        f"## [#0] User · 2026-10-22 00:00:00\n\n{body0}\n\n"
        "## [#1] Assistant · 2026-10-22 00:00:01\n\nsecond message\n"
    )
    head, cut = exporter.truncate_inline(md_doc, "markdown", 1800)
    assert cut is not None
    assert cut["boundary"] is False
    assert cut["oversized_index"] == 0
    assert cut["next_start"] == 1
    assert "## [#0] User" in head and len(head) <= 1800 - 700

    # 2. Fake header inside a Markdown code fence must NOT be treated as a boundary
    fenced_doc = (
        "---\nagent: claude\n---\n\n# s1\n\n"
        "## [#0] User · 2026-10-22 00:00:00\n\nfirst\n\n"
        "## [#1] Assistant · 2026-10-22 00:00:01\n\n"
        "```markdown\n## [#99] Assistant · 2026-10-22 00:00:02\nquoted\n```\n"
        + ("B" * 2000) + "\n\n"
        "## [#2] User · 2026-10-22 00:00:03\n\nthird\n"
    )
    head2, cut2 = exporter.truncate_inline(fenced_doc, "markdown", 1800)
    assert cut2 is not None and cut2["boundary"] is True and cut2["next_start"] == 1
    assert "## [#99]" not in head2

    # 3. Outline truncates cleanly at a turn boundary
    outline_doc = (
        "# Outline: big\n\n## Turns\n\n"
        + "\n".join(
            f"### Turn {i + 1} [#{i * 2}..#{i * 2 + 1}] 2026-10-22 00:00:00\n"
            f"- **User**: {'x' * 300}\n"
            for i in range(10)
        )
    )
    o_head, o_cut = exporter.truncate_inline(outline_doc, "outline", 1800)
    assert o_cut is not None and o_cut["boundary"] is True
    assert o_cut["next_start"] and o_cut["next_start"] > 0 and "### Turn 1" in o_head

    # 4. Oversized single message via MCP reports mid-message (not message boundary)
    mcp = build_mcp(scanned)
    big_sid = "33333333-aaaa-4bbb-8ccc-000000000001"
    big_file = Path(built["claude"]["main"]).with_name(f"{big_sid}.jsonl")
    big_file.write_text(
        "\n".join(
            json.dumps({
                "type": "user",
                "timestamp": f"2026-10-22T12:00:0{i}Z",
                "cwd": "/home/user/proj",
                "sessionId": big_sid,
                "message": {"role": "user", "content": content},
            })
            for i, content in enumerate(["OVERSIZED_MSG " + ("Z" * 2500), "FOLLOWUP_AFTER_OVERSIZED"])
        ) + "\n",
        encoding="utf-8",
    )
    out = _call(mcp, "read_session", {"agent": "claude", "session_id": big_sid, "max_inline_chars": 1500})
    assert "mid-message (#0 alone exceeds cap)" in out
    assert "start=1" in out and "OVERSIZED_MSG" in out

    # 5. Preset shorthand as format + output_path infers format from extension
    txt_out = tmp_path / "chat.txt"
    manifest = json.loads(_call(mcp, "read_session", {
        "session_id": built["claude"]["session_id"],
        "format": "dialogue",
        "output_path": str(txt_out),
    }))
    assert manifest["format"] == "text"
    assert manifest["parts"] == ["text"]
    assert txt_out.read_text(encoding="utf-8").startswith("# Session:")


def test_mcp_injected_xml_kimi_dsh_and_mixed_prompt_preserved(scanned, built):
    """Pure XML reminder/task blocks, Kimi/DSH harness prefixes, and single-line
    hook notices are excluded (with zero-hit `injected_hits` transparency),
    while mixed `<system-reminder>...</system-reminder>\\nPrompt` stays searchable."""
    mcp = build_mcp(scanned)
    _append_claude(built, "<system-reminder>\nPURE_XML_REMINDER_TOKEN\n</system-reminder>")
    _append_claude(built, "<system-reminder>\nTRUNCATED_XML_TOKEN " + ("x" * 2400) + "\n</system-reminder>")
    _append_claude(built, "<task-notification>\nTASK_NOTIF_TOKEN\n</task-notification>")
    _append_claude(built, "Skill tool loaded instructions for this request. SKILL_LOAD_TOKEN")
    _append_claude(built, "Current runtime context. This snapshot supersedes DSH_CTX_TOKEN")
    _append_claude(built, "Time sampled while preparing turn 1, step 1: DSH_TIME_TOKEN")
    _append_claude(built, "PreToolUse hook additional context: SINGLELINE_HOOK_TOKEN")
    _append_claude(built, "<system-reminder>short note</system-reminder>\nMIXED_REAL_PROMPT_TOKEN")
    _call(mcp, "refresh_index", {"agent": "claude"})

    for tok in (
        "PURE_XML_REMINDER_TOKEN",
        "TRUNCATED_XML_TOKEN",
        "TASK_NOTIF_TOKEN",
        "SKILL_LOAD_TOKEN",
        "DSH_CTX_TOKEN",
        "DSH_TIME_TOKEN",
        "SINGLELINE_HOOK_TOKEN",
    ):
        hidden = json.loads(_call(mcp, "search_sessions", {"q": tok, "agent": "claude"}))
        assert hidden["total"] == 0, tok
        assert hidden["injected_hits"] == 1, (tok, hidden)
        assert "include_injected" in hidden["note"]
        shown = json.loads(_call(mcp, "search_sessions", {"q": tok, "agent": "claude", "include_injected": True}))
        assert shown["total"] == 1, tok

    # Mixed message with real prompt text after </system-reminder> must stay searchable
    mixed = json.loads(_call(mcp, "search_sessions", {"q": "MIXED_REAL_PROMPT_TOKEN", "agent": "claude"}))
    assert mixed["total"] == 1


def test_mcp_relaxed_term_hits_stale_hint_prefix_session_and_plain_snippet(scanned, built):
    """Covers: term_hits on relaxed='any', stale hint preserved on relaxed hits,
    plain_snippet escaping order, prefix session_id in search_sessions, tool
    snippet for filter-only browse, and usage preserved for order='tokens'."""
    import time
    from sessiondex import search as search_mod
    from sessiondex.index import Index

    # plain_snippet must not turn escaped literal &lt;mark&gt; into **
    assert search_mod.plain_snippet("use &lt;mark&gt; around <mark>hit</mark>") == "use <mark> around **hit**"

    mcp = build_mcp(scanned)
    # Age last_scan by 2 hours to test staleness hint even when relaxed='any' finds rows
    idx = Index(scanned.index_path)
    idx.set_meta("last_scan", str(int((time.time() - 7200) * 1000)))
    idx.conn.commit()
    idx.close()

    res = json.loads(_call(mcp, "search_sessions", {"q": "ch011 NEVEREXISTTERM99", "agent": "zcode"}))
    assert res["relaxed"] == "any" and res["strict_total"] == 0 and res["total"] >= 1
    assert res["term_hits"]["ch011"] >= 1 and res["term_hits"]["neverexistterm99"] == 0
    assert "refresh_index" in res["index"]["hint"]

    # Prefix session_id works in search_sessions and tool-only rows get non-empty snippet
    sid = built["claude"]["session_id"]
    chron = json.loads(_call(mcp, "search_sessions", {"session_id": sid[:12], "order": "ts", "limit": 20}))
    assert chron["total"] >= 2
    assert all(it["snippet"] for it in chron["items"])

    # list_sessions(order='tokens') keeps usage even in compact mode
    by_tok = json.loads(_call(mcp, "list_sessions", {"order": "tokens", "limit": 3}))
    assert by_tok["total"] >= 1 and "usage" in by_tok["items"][0]


def test_mcp_not_found_unknown_agent_ellipsized_id_and_dumps_list_choice(scanned, built):
    from sessiondex.mcp_server import _dumps

    mcp = build_mcp(scanned)
    sid = built["claude"]["session_id"]

    # Unknown agent ('agy') must NOT say 'index was locked'; gives valid agent list + suggestion
    err = json.loads(_call(mcp, "read_session", {"agent": "agy", "session_id": sid}))
    assert "unknown agent" in err["hint"] and "antigravity" in err["hint"]
    assert "locked" not in err["hint"]
    assert any("exists under another agent" in s for s in err["suggestions"])

    # Copy-pasted ellipsized id still produces suggestions
    ell = json.loads(_call(mcp, "read_session", {"session_id": sid[:10] + "…"}))
    assert any(sid in s for s in ell.get("suggestions", []))

    # _dumps splits 'items' even when an earlier short list key exists
    payload = {"warnings": ["one"], "items": [{"id": i, "text": "x" * 200} for i in range(15)]}
    dumped = _dumps(payload)
    assert json.loads(dumped) == payload
    lines = dumped.splitlines()
    assert len(lines) == 17 and lines[0].endswith('"items": [')


def test_cli_compact_table_no_crash_and_single_rescan_on_not_found(scanned, built, monkeypatch):
    """CLI --compact without --json renders cleanly; show/export/stats each
    call resolve_or_refresh at most once on a miss; show supports --no-usage."""
    import sessiondex.cli as cli_mod

    for k, v in _env_for(scanned).items():
        monkeypatch.setenv(k, v)
    sid = built["claude"]["session_id"]

    # --compact without --json must NOT crash Rich table rendering
    r1 = runner.invoke(cli_app, ["search", "ch011", "--compact"])
    assert r1.exit_code == 0, r1.output
    r2 = runner.invoke(cli_app, ["sessions", "优惠券", "--compact"])
    assert r2.exit_code == 0, r2.output

    # show -f outline --no-usage omits Usage
    r3 = runner.invoke(cli_app, ["show", "claude", sid, "-f", "outline", "--no-usage"])
    assert r3.exit_code == 0 and "**Usage**" not in r3.stdout

    # show / export / stats must each call resolve_or_refresh ONCE on a miss
    calls: list[str] = []
    real_ror = cli_mod.resolve_or_refresh

    def spy_ror(idx, agent, session_id, *, cfg=None):
        calls.append(session_id)
        return real_ror(idx, agent, session_id, cfg=cfg)

    monkeypatch.setattr(cli_mod, "resolve_or_refresh", spy_ror)
    missing = "99999999-aaaa-4bbb-8ccc-000000000099"
    for cmd in (["show", "claude", missing], ["export", "claude", missing], ["stats", "claude", missing]):
        calls.clear()
        r = runner.invoke(cli_app, cmd)
        assert r.exit_code == 1, (cmd, r.output)
        assert len(calls) == 1, (cmd, calls)
        assert "session not found" in r.output and "rescan" in r.output


def test_mcp_refresh_via_service_409_and_error(scanned, monkeypatch):
    """MCP refresh_index handles HTTP 409 (already running) and surfaced
    background scan errors cleanly without colliding in-process scans."""
    import httpx
    from sessiondex import daemon

    mcp = build_mcp(scanned)
    monkeypatch.setattr(
        daemon, "read_server_state",
        lambda _cfg: {"url": "http://127.0.0.1:9999", "host": "127.0.0.1", "port": 9999},
    )

    class FakeResp:
        def __init__(self, status_code: int, data: dict):
            self.status_code = status_code
            self._data = data

        def json(self) -> dict:
            return self._data

    # Case 1: 409 already running -> waits until health shows scanning=False + new last_scan
    health_seq = [
        {"scanning": True, "last_scan": 1000, "sessions": 1, "messages": 2},
        {"scanning": True, "last_scan": 1000, "sessions": 1, "messages": 2},
        {"scanning": False, "last_scan": 2000, "sessions": 2, "messages": 5},
    ]

    class FakeClient409:
        def __init__(self, **kwargs):
            self._i = 0

        def __enter__(self):
            return self

        def __exit__(self, *a):
            return False

        def get(self, url, **kw):
            d = health_seq[min(self._i, len(health_seq) - 1)]
            self._i += 1
            return FakeResp(200, d)

        def post(self, url, **kw):
            return FakeResp(409, {"detail": "a scan is already running"})

    monkeypatch.setattr(httpx, "Client", FakeClient409)
    res = json.loads(_call(mcp, "refresh_index", {"wait_seconds": 3}))
    assert res["mode"] == "service" and res["already_running"] is True and res["done"] is True
    assert res["messages"] == 5

    # Case 2: background scan errors -> returns immediately with done=False, still_running=False, error=...
    err_seq = [
        {"scanning": False, "last_scan": 2000, "sessions": 2, "messages": 5},
        {"scanning": False, "last_scan": 2000, "last_scan_error": "disk full", "sessions": 2, "messages": 5},
    ]

    class FakeClientErr(FakeClient409):
        def get(self, url, **kw):
            d = err_seq[min(self._i, len(err_seq) - 1)]
            self._i += 1
            return FakeResp(200, d)

        def post(self, url, **kw):
            return FakeResp(200, {"started": True, "already_running": False, "last_scan": 2000})

    monkeypatch.setattr(httpx, "Client", FakeClientErr)
    res2 = json.loads(_call(mcp, "refresh_index", {"wait_seconds": 3}))
    assert res2["mode"] == "service" and res2["done"] is False and res2["still_running"] is False
    assert res2["error"] == "disk full"


def test_skill_copies_stay_in_sync():
    from pathlib import Path

    root = Path(__file__).resolve().parent.parent
    src = root / "integrations" / "skills" / "search-sessions" / "SKILL.md"
    plugin = (
        root / "integrations" / "antigravity" / "plugin"
        / "skills" / "search-sessions" / "SKILL.md"
    )
    assert src.read_bytes() == plugin.read_bytes()
    manifest = json.loads(
        (root / "integrations" / "antigravity" / "plugin" / "plugin.json").read_text(
            encoding="utf-8"
        )
    )
    assert manifest["version"] == __version__


def test_cli_show_with_rich_markup_brackets_and_json_no_ansi(scanned, built, monkeypatch):
    for k, v in _env_for(scanned).items():
        monkeypatch.setenv(k, v)
    monkeypatch.setenv("FORCE_COLOR", "1")
    # Write a message containing Rich-like invalid closing markup tags
    claude_file = built["claude"]["main"]
    with open(claude_file, "ab") as fh:
        fh.write(
            (
                json.dumps({
                    "type": "user",
                    "timestamp": "2026-10-22T12:00:00Z",
                    "cwd": "/home/user/proj",
                    "sessionId": built["claude"]["session_id"],
                    "message": {
                        "role": "user",
                        "content": "[bold]bracket[/invalid] MARKUPTEST",
                    },
                })
                + "\n"
            ).encode("utf-8")
        )
    r = runner.invoke(cli_app, ["scan", "--agent", "claude", "--quiet"])
    assert r.exit_code == 0, r.output

    sid = built["claude"]["session_id"]
    r_show = runner.invoke(cli_app, ["show", "claude", sid, "--main-only", "--tail", "1"])
    assert r_show.exit_code == 0, r_show.output
    assert "[bold]bracket[/invalid] MARKUPTEST" in r_show.output

    r_json = runner.invoke(cli_app, ["search", "MARKUPTEST", "--json"])
    assert r_json.exit_code == 0, r_json.output
    assert "\x1b[" not in r_json.stdout
    assert json.loads(r_json.stdout)["total"] == 1


def test_cli_serve_passes_asgi_app(scanned, monkeypatch):
    import fastapi
    import uvicorn

    for k, v in _env_for(scanned).items():
        monkeypatch.setenv(k, v)
    captured = {}

    def fake_run(target, **kwargs):
        captured["target"] = target
        captured["kwargs"] = kwargs

    monkeypatch.setattr(uvicorn, "run", fake_run)
    r = runner.invoke(cli_app, ["serve", "--no-scan", "--port", "18999"])
    assert r.exit_code == 0, r.output
    assert isinstance(captured["target"], fastapi.FastAPI)
    assert captured["kwargs"]["port"] == 18999


def test_mcp_ensure_service_and_empty_index_hint(tmp_path, monkeypatch):
    import dataclasses
    import socket

    from sessiondex import service as svc_mod

    home = tmp_path / "home"
    cfg_file = tmp_path / "config.toml"
    cfg_file.write_text("[service]\nautostart = false\n", encoding="utf-8")
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(home))
    monkeypatch.setenv("SESSIONDEX_CONFIG", str(cfg_file))

    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        free_port = s.getsockname()[1]

    empty_cfg = Config(
        index_path=tmp_path / "empty" / "index.sqlite",
        cache_dir=tmp_path / "cache",
        host="127.0.0.1",
        port=free_port,
        token=None,
        scan_interval=0,
        providers={},
        web_enabled=True,
        config_path=cfg_file,
        autostart=False,
    )
    mcp = build_mcp(empty_cfg)

    # Empty index + stopped service includes actionable service_hint for the agent
    empty_res = json.loads(_call(mcp, "search_sessions", {"q": "anything"}))
    assert empty_res["total"] == 0
    assert empty_res["service_running"] is False
    assert "ensure_service" in empty_res["service_hint"]

    # Read-only status probe does not start the server
    probe = json.loads(_call(mcp, "ensure_service", {"start": False}))
    assert probe["running"] is False
    assert probe["started"] is False
    assert probe["autostart_enabled"] is False
    assert probe["autostart_installed"] is False

    # On-demand ensure_service(start=True) starts daemon without installing OS autostart
    try:
        started = json.loads(_call(mcp, "ensure_service", {"start": True}))
        assert started["running"] is True
        assert started["started"] is True
        assert started["autostart_enabled"] is False
        assert started["autostart_installed"] is False

        # Second call is an idempotent no-op
        again = json.loads(_call(mcp, "ensure_service", {"start": True}))
        assert again["running"] is True
        assert again["started"] is False
    finally:
        ok, _ = svc_mod.stop_service(empty_cfg)
        assert ok
        assert not (empty_cfg.cache_dir / "server.json").exists()
