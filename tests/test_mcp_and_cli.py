"""MCP server and CLI tests."""
from __future__ import annotations

import asyncio
import json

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
        "search_sessions", "list_sessions", "get_session_messages",
        "export_session", "list_agents", "list_tools", "list_models",
        "refresh_index",
    }


def _call(mcp, name, args) -> str:
    """Invoke a tool and return its text output across mcp SDK majors."""
    res = asyncio.run(mcp.call_tool(name, args))
    if isinstance(res, tuple):  # mcp 1.x: (content_blocks, structured)
        return res[0][0].text
    return res.content[0].text  # mcp 2.x: CallToolResult


def test_mcp_search_and_read(scanned):
    mcp = build_mcp(scanned)
    result = json.loads(_call(mcp, "search_sessions",
                              {"q": "ch011", "agent": "zcode"}))
    assert result["total"] == 1
    item = result["items"][0]
    sid = item["session"]["session_id"]

    detail = json.loads(_call(mcp, "get_session_messages",
                              {"agent": "zcode", "session_id": sid}))
    assert detail["total"] >= 2
    assert any("构建失败" in (m["text"] or "") for m in detail["messages"])

    agents = json.loads(_call(mcp, "list_agents", {}))
    assert {a["agent"] for a in agents} == {
        "claude", "zcode", "kimi", "dsh", "qoder", "opencode", "antigravity",
        "copilot"
    }

    tools = json.loads(_call(mcp, "list_tools", {"agent": "qoder"}))
    assert tools[0]["tool"] == "EnterWorktree"

    sessions = json.loads(_call(mcp, "list_sessions", {"q": "优惠券"}))
    assert sessions["total"] == 1

    refreshed = json.loads(_call(mcp, "refresh_index", {}))
    assert "agents" in refreshed


def test_mcp_antigravity(scanned, built):
    """The tools cover agy's own conversations, judges included."""
    mcp = build_mcp(scanned)
    agents = {a["agent"] for a in json.loads(_call(mcp, "list_agents", {}))}
    assert "antigravity" in agents

    result = json.loads(_call(mcp, "list_sessions",
                              {"q": "评审包", "agent": "antigravity"}))
    assert result["total"] == 1
    assert result["items"][0]["subagent"] is True
    judge_id = result["items"][0]["session_id"]

    detail = json.loads(_call(mcp, "get_session_messages",
                              {"agent": "antigravity", "session_id": judge_id}))
    assert detail["total"] == 2
    assert detail["messages"][0]["role"] == "user"  # the delegated task
    assert "AGYJUDGE5d0a" in detail["messages"][1]["tools"][0]["result_preview"]

    tools = json.loads(_call(mcp, "list_tools", {"agent": "antigravity"}))
    assert {t["tool"] for t in tools} == {"read_file", "run_command"}


def test_mcp_today_filter(scanned):
    mcp = build_mcp(scanned)
    result = json.loads(_call(mcp, "search_sessions", {"date_from": "today"}))
    assert result["total"] == 0  # fixtures are dated 2026-10-20..22


def test_mcp_model_fields_and_errors(scanned, built):
    mcp = build_mcp(scanned)
    # Regression: search_sessions used to silently ignore `model`
    by_model = json.loads(_call(mcp, "search_sessions", {"q": "ch011", "model": "claude-test-1"}))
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
    by_tool = json.loads(_call(mcp, "list_sessions", {"q": "deploy", "tool": "bash"}))
    assert by_tool["total"] == 1
    assert by_tool["items"][0]["agent"] == "dsh"
    assert by_tool["items"][0]["best_message_id"] is not None
    assert "<mark>" in by_tool["items"][0]["best_snippet"]

    # Invalid date returns JSON error instead of raising
    bad = json.loads(_call(mcp, "search_sessions", {"date_from": "not-a-date"}))
    assert "error" in bad


def test_mcp_export_session_inline_and_file(scanned, built, tmp_path):
    mcp = build_mcp(scanned)
    sid = built["claude"]["session_id"]

    # Outline mode
    outline = _call(mcp, "export_session", {
        "agent": "claude", "session_id": sid[:12], "format": "outline",
    })
    assert "# Outline:" in outline and "Turn 1" in outline

    # Inline markdown with custom parts
    md = _call(mcp, "export_session", {
        "agent": "auto", "session_id": sid[:12], "format": "md", "parts": "dialogue",
    })
    assert "agent: claude" in md and "帮我优化 ch011" in md
    assert "<summary>Thinking" not in md

    # Direct file export returns compact JSON manifest (no transcript dump in tool output)
    out_file = tmp_path / "dump.txt"
    manifest = json.loads(_call(mcp, "export_session", {
        "agent": "claude", "session_id": sid, "parts": "full",
        "output_path": str(out_file),
    }))
    assert manifest["format"] == "text"
    assert manifest["path"] == str(out_file.resolve())
    assert manifest["bytes"] > 1500
    assert "OUTFAR9d31" in out_file.read_text(encoding="utf-8")

    # get_session_messages with parts & tail
    tail = json.loads(_call(mcp, "get_session_messages", {
        "agent": "claude", "session_id": sid, "parts": "dialogue", "tail": 1,
    }))
    assert tail["returned"] == 1
    assert "tools" not in tail["messages"][0]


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


def test_mcp_get_session_messages_date_filter(scanned, built):
    mcp = build_mcp(scanned)
    sid = built["claude"]["session_id"]
    empty = json.loads(_call(mcp, "get_session_messages", {
        "agent": "claude", "session_id": sid, "date_from": "2099-01-01",
    }))
    assert empty["returned"] == 0
    bad = json.loads(_call(mcp, "get_session_messages", {
        "agent": "claude", "session_id": sid, "date_from": "not-a-date",
    }))
    assert "error" in bad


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
