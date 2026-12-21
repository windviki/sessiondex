"""Tests for TOML config, Web UI hosting/opt-out, analytics/outline APIs, security, and daemon lifecycle."""
from __future__ import annotations

import dataclasses
import json
import os
import socket
import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient
from typer.testing import CliRunner

from sessiondex import daemon, exporter
from sessiondex.api import create_app
from sessiondex.cli import app as cli_app
from sessiondex.config import (
    _default_config_dir,
    _parse_toml_fallback,
    load_config,
    write_default_config,
)
from sessiondex.index import Index
from sessiondex.model import MessageRecord, SessionMeta
from sessiondex.provider import build_providers
from sessiondex.scanner import scan

runner = CliRunner()


@pytest.fixture()
def scanned_cfg(cfg, built):
    index = Index(cfg.index_path)
    scan(index, cfg=cfg, providers=build_providers(cfg))
    index.close()
    return cfg


@pytest.fixture()
def client(scanned_cfg):
    app = create_app(scanned_cfg)
    return TestClient(app)


# -- TOML config & precedence -------------------------------------------------


def test_toml_config_loading_and_env_precedence(tmp_path, monkeypatch):
    home = tmp_path / "home"
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(home))
    for var in (
        "SESSIONDEX_CONFIG", "SESSIONDEX_HOST", "SESSIONDEX_PORT",
        "SESSIONDEX_TOKEN", "SESSIONDEX_SCAN_INTERVAL", "SESSIONDEX_WEB",
        "SESSIONDEX_CACHE_DIR", "SESSIONDEX_INDEX", "SESSIONDEX_CLAUDE_DIR",
        "SESSIONDEX_PROVIDERS_DIR",
    ):
        monkeypatch.delenv(var, raising=False)

    # Defaults before config file exists
    cfg0 = load_config()
    assert cfg0.web_enabled is True
    assert cfg0.config_path is None
    assert cfg0.host == "127.0.0.1"
    assert cfg0.port == 8765

    # Write config.toml with web disabled & custom server settings
    cfg_file = tmp_path / "custom.toml"
    cfg_file.write_text(
        '[server]\n'
        'host = "127.0.0.2"\n'
        'port = 9123\n'
        'scan_interval = 45\n'
        'token = "file-secret"\n\n'
        '[web]\n'
        'enabled = false\n\n'
        '[index]\n'
        'cache_dir = "~/my-cache"\n\n'
        '[providers]\n'
        'claude = "~/custom-claude"\n',
        encoding="utf-8",
    )
    monkeypatch.setenv("SESSIONDEX_CONFIG", str(cfg_file))

    cfg1 = load_config()
    assert cfg1.config_path == cfg_file
    assert cfg1.host == "127.0.0.2"
    assert cfg1.port == 9123
    assert cfg1.scan_interval == 45
    assert cfg1.token == "file-secret"
    assert cfg1.web_enabled is False
    assert cfg1.cache_dir == home / "my-cache"
    assert cfg1.index_path == home / "my-cache" / "index.sqlite"
    assert cfg1.providers["claude"] == home / "custom-claude"

    # Environment variables override config.toml
    monkeypatch.setenv("SESSIONDEX_WEB", "1")
    monkeypatch.setenv("SESSIONDEX_PORT", "9999")
    monkeypatch.setenv("SESSIONDEX_TOKEN", "env-secret")
    cfg2 = load_config()
    assert cfg2.web_enabled is True
    assert cfg2.port == 9999
    assert cfg2.token == "env-secret"

    monkeypatch.setenv("SESSIONDEX_WEB", "0")
    assert load_config().web_enabled is False


def test_toml_fallback_parser_and_default_config_writer(tmp_path, monkeypatch):
    sample = (
        "# comment\n"
        "[server]\n"
        'host = "127.0.0.1" # inline\n'
        "port = 8765\n"
        "scan_interval = 0\n\n"
        "[web]\n"
        "enabled = false\n"
    )
    parsed = _parse_toml_fallback(sample)
    assert parsed["server"]["host"] == "127.0.0.1"
    assert parsed["server"]["port"] == 8765
    assert parsed["server"]["scan_interval"] == 0
    assert parsed["web"]["enabled"] is False

    out = tmp_path / "cfg" / "config.toml"
    written = write_default_config(out, web_enabled=False)
    assert written == out
    assert "enabled = false" in out.read_text(encoding="utf-8")
    with pytest.raises(FileExistsError):
        write_default_config(out)
    write_default_config(out, web_enabled=True, overwrite=True)
    assert "enabled = true" in out.read_text(encoding="utf-8")

    # Malformed config raises clear ValueError
    bad = tmp_path / "bad.toml"
    bad.write_text("[server\nbroken = [", encoding="utf-8")
    with pytest.raises(ValueError, match="failed to parse config file"):
        load_config(bad)

    # Platform default config dir
    monkeypatch.delenv("SESSIONDEX_FAKE_HOME", raising=False)
    monkeypatch.setenv("APPDATA", str(tmp_path / "AppData"))
    assert _default_config_dir(tmp_path / "h", "win32") == tmp_path / "AppData" / "sessiondex"
    monkeypatch.setenv("XDG_CONFIG_HOME", str(tmp_path / "xdg"))
    assert _default_config_dir(tmp_path / "h", "darwin") == tmp_path / "xdg" / "sessiondex"


# -- Web UI hosting, opt-out, auth & CSRF protection --------------------------


def test_web_ui_enabled_and_disabled(scanned_cfg):
    # Enabled by default
    c_on = TestClient(create_app(dataclasses.replace(scanned_cfg, web_enabled=True)))
    r = c_on.get("/")
    assert r.status_code == 200
    assert "text/html" in r.headers["content-type"]
    assert "sessiondex" in r.text
    # Proxy-safe relative API fetches & zero external CDN links
    assert "./api/health" in r.text
    assert "fonts.googleapis.com" not in r.text
    assert c_on.get("/api/health").json()["web_enabled"] is True

    # Opt-out via web_enabled=False
    c_off = TestClient(create_app(dataclasses.replace(scanned_cfg, web_enabled=False)))
    assert c_off.get("/").status_code == 404
    assert c_off.get("/index.html").status_code == 404
    assert c_off.get("/api/health").json()["web_enabled"] is False
    assert c_off.get("/api/agents").status_code == 200


def test_web_auth_and_origin_protection(scanned_cfg):
    protected = dataclasses.replace(scanned_cfg, token="tok-xyz", web_enabled=True)
    c = TestClient(create_app(protected))

    # HTML shell and health remain accessible so the UI can unlock
    assert c.get("/").status_code == 200
    health = c.get("/api/health").json()
    assert health["auth_required"] is True

    # APIs reject missing token and accept Bearer, X-Sessiondex-Token, or ?token=
    assert c.get("/api/workspaces").status_code == 401
    assert c.get("/api/insights").status_code == 401
    assert c.get("/api/workspaces", headers={"Authorization": "Bearer tok-xyz"}).status_code == 200
    assert c.get("/api/workspaces", headers={"X-Sessiondex-Token": "tok-xyz"}).status_code == 200
    assert c.get("/api/workspaces", params={"token": "tok-xyz"}).status_code == 200

    # Cross-origin POST rejected even when unauthenticated
    c_open = TestClient(create_app(scanned_cfg))
    bad = c_open.post("/api/scan", headers={"Origin": "https://evil.example"})
    assert bad.status_code == 403
    ok_same = c_open.post(
        "/api/scan",
        headers={"Origin": "https://proxy.internal", "Sec-Fetch-Site": "same-origin"},
    )
    assert ok_same.status_code == 200
    ok_local = c_open.post("/api/scan", headers={"Origin": "http://127.0.0.1:8765"})
    assert ok_local.status_code == 200


# -- Workspaces, exact cwd, outline & insights endpoints ----------------------


def test_workspaces_outline_insights_and_exact_cwd(client, scanned_cfg, built):
    # Workspaces aggregates all 8 agents with real cwds
    ws = client.get("/api/workspaces").json()
    cwds = {w["cwd"] for w in ws}
    assert "/home/user/proj" in cwds
    assert "/home/user/zcode-work" in cwds
    assert "/home/user/copilot-proj" in cwds

    # Exact cwd matching avoids prefix overlap (/home/user/proj vs /home/user/proj-other)
    idx = Index(scanned_cfg.index_path)
    try:
        sr = idx.upsert_session(SessionMeta(
            agent="claude", session_id="prefix-overlap-sess",
            title="Overlap", cwd="/home/user/proj-other",
        ))
        idx.upsert_message(MessageRecord(
            agent="claude", session_id="prefix-overlap-sess",
            role="user", ts_ms=1799999999000, text="overlap text",
            locator={"kind": "jsonl", "path": "/tmp/overlap.jsonl", "line": 1},
        ), sr)
        idx.refresh_session_stats(sr)
        idx.conn.commit()
    finally:
        idx.close()

    prefix_res = client.get("/api/sessions", params={"cwd": "/home/user/proj"}).json()
    exact_res = client.get(
        "/api/sessions", params={"cwd": "/home/user/proj", "cwd_exact": "true"}
    ).json()
    assert any(s["cwd"] == "/home/user/proj-other" for s in prefix_res["items"])
    assert all(s["cwd"] == "/home/user/proj" for s in exact_res["items"])
    assert exact_res["total"] >= 1

    # Structured JSON outline endpoint
    sid = built["claude"]["session_id"]
    out = client.get(f"/api/sessions/claude/{sid}/outline")
    assert out.status_code == 200
    body = out.json()
    assert body["agent"] == "claude"
    assert body["total_messages"] == 7
    assert len(body["turns"]) >= 2
    assert "Bash" in body["tool_counts"]

    # Insights endpoint (heatmap + breakdowns + pure-Python keywords)
    ins = client.get("/api/insights", params={"days": 30})
    assert ins.status_code == 200
    ib = ins.json()
    assert ib["days"] == 30
    assert len(ib["activity"]) == 30
    assert len(ib["agents"]) == 8
    assert isinstance(ib["keywords"], list) and len(ib["keywords"]) >= 1
    assert any(k["word"].lower() == "ch011" or "启动" in k["word"] for k in ib["keywords"])


# -- Noise stripping upgrades (from old chat-session audit) -------------------


def test_strip_system_reminders_covers_claude_local_and_copilot_terminal_noise():
    assert exporter.strip_system_reminders(
        "<local-command-caveat>Caveat: local command</local-command-caveat>\n"
        "<command-name>/clear</command-name>\n"
        "<local-command-stdout>cleared</local-command-stdout>"
    ) == ""
    assert exporter.strip_system_reminders(
        "[Terminal 1234abcd-5678 notification: command exited with code 0]"
    ) == ""
    assert exporter.strip_system_reminders(
        "[rank0]: step 100 loss=0.42"
    ) == ""
    assert exporter.strip_system_reminders(
        "<bash-input>ls</bash-input>\nReal user follow-up"
    ) == "Real user follow-up"


# -- CLI config / web / stop & daemon lifecycle -------------------------------


def test_cli_config_and_web_opt_out(tmp_path, monkeypatch):
    home = tmp_path / "home"
    cfg_file = tmp_path / "sessiondex.toml"
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(home))
    monkeypatch.setenv("SESSIONDEX_CONFIG", str(cfg_file))
    monkeypatch.delenv("SESSIONDEX_WEB", raising=False)

    # config --init --no-web
    res = runner.invoke(cli_app, ["config", "--init", "--no-web"])
    assert res.exit_code == 0, res.output
    assert cfg_file.is_file()

    # config --json reflects web.enabled = false
    res_json = runner.invoke(cli_app, ["config", "--json"])
    assert res_json.exit_code == 0
    payload = json.loads(res_json.output)
    assert payload["config_exists"] is True
    assert payload["web"]["enabled"] is False

    # `sessiondex web` respects [web] enabled = false
    res_web = runner.invoke(cli_app, ["web"])
    assert res_web.exit_code == 1
    assert "disabled" in res_web.output.lower()

    # `sessiondex stop` when nothing is running
    res_stop = runner.invoke(cli_app, ["stop"])
    assert res_stop.exit_code == 1


def test_daemon_state_stale_cleanup_and_live_detached_cycle(scanned_cfg, monkeypatch):
    # Stale PID gets automatically pruned
    daemon.write_server_state(
        scanned_cfg, host="127.0.0.1", port=18765, web_enabled=True, pid=99999999
    )
    assert daemon.read_server_state(scanned_cfg) is None
    assert not daemon.state_path(scanned_cfg).exists()

    # Real detached spawn + live Web UI GET + clean stop
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        free_port = s.getsockname()[1]

    monkeypatch.setenv("SESSIONDEX_INDEX", str(scanned_cfg.index_path))
    monkeypatch.setenv("SESSIONDEX_CACHE_DIR", str(scanned_cfg.cache_dir))

    info = daemon.spawn_detached(
        scanned_cfg,
        host="127.0.0.1",
        port=free_port,
        web_enabled=True,
        no_scan=True,
    )
    try:
        assert info["running"] is True
        assert info["web_enabled"] is True
        assert daemon.pid_alive(info["pid"])
        health = daemon.probe_health("127.0.0.1", free_port)
        assert health is not None and health["web_enabled"] is True

        import httpx

        with httpx.Client(timeout=3.0, trust_env=False) as hc:
            page = hc.get(info["url"])
            assert page.status_code == 200
            assert "sessiondex" in page.text
    finally:
        ok, msg = daemon.stop_server(scanned_cfg)
        assert ok, msg
        assert not daemon.state_path(scanned_cfg).exists()
