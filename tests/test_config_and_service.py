"""Tests for git-style config CLI/API, Web UI settings, and cross-platform autostart service."""
from __future__ import annotations

import dataclasses
import json
import plistlib
import socket
import subprocess
from pathlib import Path

import pytest
from fastapi.testclient import TestClient
from typer.testing import CliRunner

from sessiondex import daemon, service
from sessiondex.api import create_app
from sessiondex.cli import app as cli_app
from sessiondex.config import (
    CONFIG_SCHEMA_MAP,
    get_config_entry,
    inspect_config,
    load_config,
    set_config_value,
    unset_config_value,
    update_config_values,
    write_default_config,
)
from sessiondex.index import Index
from sessiondex.provider import build_providers
from sessiondex.scanner import scan

runner = CliRunner()

_CLEAR_ENV_VARS = (
    "SESSIONDEX_CONFIG",
    "SESSIONDEX_HOST",
    "SESSIONDEX_PORT",
    "SESSIONDEX_TOKEN",
    "SESSIONDEX_SCAN_INTERVAL",
    "SESSIONDEX_WEB",
    "SESSIONDEX_AUTOSTART",
    "SESSIONDEX_CACHE_MISS_THRESHOLD",
    "SESSIONDEX_CACHE_DIR",
    "SESSIONDEX_INDEX",
    "SESSIONDEX_PROVIDERS_DIR",
    "SESSIONDEX_CLAUDE_DIR",
    "SESSIONDEX_ZCODE_DB",
    "SESSIONDEX_KIMI_DIR",
    "SESSIONDEX_DSH_DIR",
    "SESSIONDEX_QODER_DIR",
    "SESSIONDEX_OPENCODE_DB",
    "SESSIONDEX_ANTIGRAVITY_DIR",
    "SESSIONDEX_COPILOT_DIR",
    "SESSIONDEX_NO_SERVICE_SYNC",
)


@pytest.fixture()
def isolated_env(tmp_path, monkeypatch):
    home = tmp_path / "home"
    home.mkdir()
    for var in _CLEAR_ENV_VARS:
        monkeypatch.delenv(var, raising=False)
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(home))
    cfg_file = tmp_path / "config.toml"
    monkeypatch.setenv("SESSIONDEX_CONFIG", str(cfg_file))
    return {"home": home, "cfg_file": cfg_file, "tmp_path": tmp_path}


# -- Git-style TOML config editor & CLI ---------------------------------------


def test_git_style_config_read_write_unset_preserves_comments(isolated_env, monkeypatch):
    cfg_file: Path = isolated_env["cfg_file"]
    write_default_config(cfg_file, web_enabled=True, autostart=True)
    # Add a custom user comment to make sure single-key edits preserve it
    orig = cfg_file.read_text(encoding="utf-8")
    cfg_file.write_text("# my personal header comment\n" + orig, encoding="utf-8")

    # Single-key write updates in-place and preserves inline comments
    res = set_config_value("server.port", "9123", config_path=cfg_file)
    assert res["value"] == 9123
    assert res["previous_value"] == 8765
    assert res["source"] == f"file:{cfg_file}"

    text = cfg_file.read_text(encoding="utf-8")
    assert "# my personal header comment" in text
    assert "port = 9123" in text
    assert "seconds between background scans" in text

    # Windows backslash path round-trips cleanly through TOML escaping
    win_path = r"C:\Users\Alice\.claude"
    set_config_value("providers.claude", win_path, config_path=cfg_file)
    assert get_config_entry("providers.claude", config_path=cfg_file)["file_value"] == win_path

    # Setting a value with '#' inside quotes does not corrupt TOML
    set_config_value("server.token", "tok#with#hash", config_path=cfg_file)
    assert get_config_entry("server.token", config_path=cfg_file, include_secrets=True)["value"] == "tok#with#hash"
    # Masked when include_secrets=False
    assert get_config_entry("server.token", config_path=cfg_file, include_secrets=False)["value"] == "********"

    # Unset removes the key and falls back to default
    u_tok = unset_config_value("server.token", config_path=cfg_file)
    assert u_tok["existed"] is True
    assert u_tok["value"] is None
    assert load_config(cfg_file).token is None

    u_port = unset_config_value("server.port", config_path=cfg_file)
    assert u_port["existed"] is True
    assert u_port["value"] == 8765
    assert u_port["source"] == "default"

    # Environment variable override is reported accurately
    monkeypatch.setenv("SESSIONDEX_PORT", "9876")
    res_ov = set_config_value("server.port", 9001, config_path=cfg_file)
    assert res_ov["file_value"] == 9001
    assert res_ov["value"] == 9876
    assert res_ov["env_override"] is True
    assert res_ov["source"] == "env:SESSIONDEX_PORT"


def test_cli_config_print_list_get_set_unset_and_validation(isolated_env, monkeypatch):
    cfg_file: Path = isolated_env["cfg_file"]

    # Default print (before file exists)
    r = runner.invoke(cli_app, ["config"])
    assert r.exit_code == 0, r.output
    assert "service.autostart" in r.output
    assert "web.enabled" in r.output

    # --list prints flat key=value lines (git-config style)
    r_list = runner.invoke(cli_app, ["config", "--list"])
    assert r_list.exit_code == 0, r_list.output
    lines = dict(line.split("=", 1) for line in r_list.stdout.strip().splitlines())
    assert lines["server.host"] == "127.0.0.1"
    assert lines["server.port"] == "8765"
    assert lines["web.enabled"] == "true"
    assert lines["service.autostart"] == "true"
    assert lines["stats.large_cache_miss_tokens"] == "20000"

    # Single-key read (positional & --get)
    r_get1 = runner.invoke(cli_app, ["config", "server.port"])
    assert r_get1.exit_code == 0 and r_get1.stdout.strip() == "8765"
    r_get2 = runner.invoke(cli_app, ["config", "--get", "service.autostart"])
    assert r_get2.exit_code == 0 and r_get2.stdout.strip() == "true"

    # Unset optional key (server.token) exits 1 like git config
    r_tok_unset = runner.invoke(cli_app, ["config", "server.token"])
    assert r_tok_unset.exit_code == 1
    r_tok_json = runner.invoke(cli_app, ["config", "server.token", "--json"])
    assert r_tok_json.exit_code == 0
    assert json.loads(r_tok_json.stdout)["value"] is None

    # Single-key write creates config.toml cleanly
    r_set = runner.invoke(cli_app, ["config", "server.port", "9090"])
    assert r_set.exit_code == 0, r_set.output
    assert cfg_file.is_file()
    r_check = runner.invoke(cli_app, ["config", "server.port", "--show-origin"])
    assert r_check.exit_code == 0
    assert r_check.stdout.strip() == f"file:{cfg_file}\t9090"

    # --raw prints raw TOML
    r_raw = runner.invoke(cli_app, ["config", "--raw"])
    assert r_raw.exit_code == 0 and "port = 9090" in r_raw.stdout

    # --list --show-origin distinguishes default / file / env
    monkeypatch.setenv("SESSIONDEX_WEB", "0")
    r_orig = runner.invoke(cli_app, ["config", "--list", "--show-origin"])
    assert r_orig.exit_code == 0
    assert f"file:{cfg_file}\tserver.port=9090" in r_orig.stdout
    assert "env:SESSIONDEX_WEB\tweb.enabled=false" in r_orig.stdout
    assert "default\tserver.host=127.0.0.1" in r_orig.stdout

    # Secret masking in --list vs --show-secrets
    r_set_tok = runner.invoke(cli_app, ["config", "server.token", "super-secret"])
    assert r_set_tok.exit_code == 0, r_set_tok.output
    r_list_masked = runner.invoke(cli_app, ["config", "--list"])
    assert "super-secret" not in r_list_masked.stdout
    assert "server.token=********" in r_list_masked.stdout
    r_list_reveal = runner.invoke(cli_app, ["config", "--list", "--show-secrets"])
    assert "server.token=super-secret" in r_list_reveal.stdout

    # --unset reverts key
    r_unset = runner.invoke(cli_app, ["config", "--unset", "server.port", "--json"])
    assert r_unset.exit_code == 0, r_unset.output
    assert json.loads(r_unset.stdout)["value"] == 8765

    # -f / --file targets a separate config file
    alt = isolated_env["tmp_path"] / "alt.toml"
    r_alt = runner.invoke(cli_app, ["config", "-f", str(alt), "server.host", "0.0.0.0"])
    assert r_alt.exit_code == 0, r_alt.output
    assert runner.invoke(cli_app, ["config", "-f", str(alt), "server.host"]).stdout.strip() == "0.0.0.0"

    # Validation errors exit 2 and never corrupt config.toml
    assert runner.invoke(cli_app, ["config", "unknown.key"]).exit_code == 2
    assert runner.invoke(cli_app, ["config", "server.port", "0"]).exit_code == 2
    assert runner.invoke(cli_app, ["config", "server.port", "70000"]).exit_code == 2
    assert runner.invoke(cli_app, ["config", "server.port", "notanint"]).exit_code == 2
    assert runner.invoke(cli_app, ["config", "web.enabled", "maybe"]).exit_code == 2
    assert runner.invoke(cli_app, ["config", "--unset"]).exit_code == 2
    assert runner.invoke(cli_app, ["config", "--list", "server.port"]).exit_code == 2
    # Config still parses cleanly
    load_config(cfg_file)


# -- REST API /api/config, /api/service/sync & Web UI Settings ----------------


def test_config_and_service_rest_api_and_web_settings_shell(cfg, built, isolated_env):
    cfg_file: Path = isolated_env["cfg_file"]
    index = Index(cfg.index_path)
    scan(index, cfg=cfg, providers=build_providers(cfg))
    index.close()

    app_cfg = dataclasses.replace(cfg, config_path=cfg_file, token="api-tok", web_enabled=True)
    c = TestClient(create_app(app_cfg))

    # Web UI HTML contains Settings button & relative API endpoints
    html = c.get("/").text
    assert 'id="btnSettings"' in html
    assert "./api/config" in html
    assert "./api/service/sync" in html

    # Auth required for /api/config & /api/service/sync
    assert c.get("/api/config").status_code == 401
    assert c.put("/api/config", json={"key": "server.port", "value": 9001}).status_code == 401

    auth_h = {"Authorization": "Bearer api-tok"}

    # GET /api/config returns full schema, masks token, includes service_status
    r_get = c.get("/api/config", headers=auth_h)
    assert r_get.status_code == 200
    body = r_get.json()
    assert body["config_path"] == str(cfg_file)
    assert len(body["entries"]) == len(CONFIG_SCHEMA_MAP)
    assert "service_status" in body
    assert body["service"]["autostart"] is True

    # Cross-origin PUT /api/config and POST /api/service/sync rejected with 403
    assert c.put(
        "/api/config",
        headers={**auth_h, "Origin": "https://evil.example"},
        json={"key": "server.port", "value": 9001},
    ).status_code == 403
    assert c.post(
        "/api/service/sync",
        headers={**auth_h, "Origin": "https://evil.example"},
        json={"autostart": False},
    ).status_code == 403

    # Batch PUT updates stats threshold (live) + service.autostart (synced immediately!)
    r_put = c.put(
        "/api/config",
        headers={**auth_h, "Origin": "http://127.0.0.1:8765"},
        json={
            "updates": {
                "stats.large_cache_miss_tokens": 12345,
                "service.autostart": False,
            }
        },
    )
    assert r_put.status_code == 200, r_put.text
    pb = r_put.json()
    assert pb["restart_required"] is False
    assert pb["autostart_touched"] is True
    assert pb["service_sync"]["action"] == "uninstalled"
    assert pb["config"]["stats"]["large_cache_miss_tokens"] == 12345
    assert pb["config"]["service"]["autostart"] is False
    assert c.get("/api/health").json()["autostart_enabled"] is False

    # Live cache_miss_threshold applies immediately on /api/sessions/.../stats
    sid = built["claude"]["session_id"]
    st_res = c.get(f"/api/sessions/claude/{sid}/stats", headers=auth_h).json()
    assert st_res["cache_miss_threshold"] == 12345

    # Single-key unset + POST /api/service/sync installs autostart in fake home
    r_sync = c.post(
        "/api/service/sync",
        headers={**auth_h, "Origin": "http://127.0.0.1:8765"},
        json={"autostart": True},
    )
    assert r_sync.status_code == 200
    assert r_sync.json()["service_sync"]["action"] == "installed"
    assert r_sync.json()["config"]["service_status"]["installed"] is True

    # Invalid update returns 422
    r_bad = c.put(
        "/api/config",
        headers=auth_h,
        json={"updates": {"server.port": 99999}},
    )
    assert r_bad.status_code == 422


# -- Cross-platform autostart service rendering & lifecycle -------------------


def test_linux_systemd_and_xdg_autostart(isolated_env, monkeypatch):
    cfg = load_config(isolated_env["cfg_file"])

    # 1. Linux systemd (isolated home -> writes unit & wants symlink without calling host systemctl)
    monkeypatch.setattr(service, "_has_systemctl", lambda: True)
    unit_text = service.render_systemd_unit(cfg, executable="/opt/my venv/bin/python")
    assert '"/opt/my venv/bin/python" -m sessiondex.cli serve --log-to-file' in unit_text
    assert "WantedBy=default.target" in unit_text
    assert "Restart=on-failure" in unit_text

    inst = service.install_autostart(cfg, start=False, platform="linux")
    assert inst["backend"] == "systemd"
    assert inst["installed"] is True
    assert service.systemd_unit_path().is_file()
    assert service.systemd_wants_path().is_symlink() or service.systemd_wants_path().is_file()

    st = service.autostart_status(cfg, platform="linux")
    assert st["installed"] is True

    un = service.uninstall_autostart(cfg, stop=False, platform="linux")
    assert un["installed"] is False
    assert un["removed"] is True
    assert not service.systemd_unit_path().exists()
    assert not service.systemd_wants_path().exists()

    # 2. Linux non-systemd fallback -> XDG desktop autostart
    monkeypatch.setattr(service, "_has_systemctl", lambda: False)
    inst_xdg = service.install_autostart(cfg, start=False, platform="linux")
    assert inst_xdg["backend"] == "xdg-autostart"
    assert inst_xdg["installed"] is True
    desk = service.xdg_autostart_path()
    assert desk.is_file()
    content = desk.read_text(encoding="utf-8")
    assert "[Desktop Entry]" in content
    assert "X-GNOME-Autostart-enabled=true" in content

    un_xdg = service.uninstall_autostart(cfg, stop=False, platform="linux")
    assert un_xdg["installed"] is False
    assert not desk.exists()


def test_linux_systemd_live_manager_commands_mocked(isolated_env, monkeypatch):
    """Verify exact systemctl --user invocations when systemd user bus is active."""
    cfg = load_config(isolated_env["cfg_file"])
    calls: list[list[str]] = []

    def fake_run(args, timeout=10.0):
        calls.append(list(args))
        return subprocess.CompletedProcess(args, returncode=0, stdout="enabled\n", stderr="")

    monkeypatch.setattr(service, "_has_systemctl", lambda: True)
    monkeypatch.setattr(service, "_systemd_user_available", lambda: True)
    monkeypatch.setattr(service, "_run_cmd", fake_run)

    res = service.install_autostart(cfg, start=False, platform="linux")
    assert res["installed"] is True
    assert ["systemctl", "--user", "daemon-reload"] in calls
    assert ["systemctl", "--user", "enable", service.SYSTEMD_UNIT_NAME] in calls

    calls.clear()
    un = service.uninstall_autostart(cfg, stop=False, platform="linux")
    assert un["installed"] is False
    assert ["systemctl", "--user", "disable", service.SYSTEMD_UNIT_NAME] in calls
    # Without stop=True, --now must NOT be passed
    assert not any("--now" in c for c in calls)


def test_macos_launchd_plist_and_lifecycle(isolated_env, monkeypatch):
    cfg = load_config(isolated_env["cfg_file"])

    raw_plist = service.render_launchd_plist(cfg, executable="/Users/me/.venv/bin/python")
    parsed = plistlib.loads(raw_plist)
    assert parsed["Label"] == "com.sessiondex.server"
    assert parsed["RunAtLoad"] is True
    assert parsed["KeepAlive"] == {"SuccessfulExit": False}
    assert parsed["ProgramArguments"][:4] == [
        "/Users/me/.venv/bin/python", "-m", "sessiondex.cli", "serve",
    ]
    assert "--log-to-file" in parsed["ProgramArguments"]
    assert parsed["StandardOutPath"].endswith("server.log")

    inst = service.install_autostart(cfg, start=False, platform="darwin")
    assert inst["backend"] == "launchd"
    assert inst["installed"] is True
    plist_file = service.launchd_plist_path()
    assert plist_file.is_file()
    assert plistlib.loads(plist_file.read_bytes())["Label"] == "com.sessiondex.server"

    un = service.uninstall_autostart(cfg, stop=False, platform="darwin")
    assert un["installed"] is False
    assert un["removed"] is True
    assert not plist_file.exists()


def test_windows_autostart_startup_and_mocked_registry(isolated_env, monkeypatch):
    cfg = load_config(isolated_env["cfg_file"])

    # Prefer pythonw.exe when sibling exists
    fake_scripts = isolated_env["tmp_path"] / "Scripts"
    fake_scripts.mkdir()
    py = fake_scripts / "python.exe"
    pyw = fake_scripts / "pythonw.exe"
    py.write_bytes(b"")
    pyw.write_bytes(b"")
    monkeypatch.setattr(service.sys, "executable", str(py))
    assert service._resolve_executable("win32") == str(pyw)

    # Isolated home uses Startup folder .cmd launcher
    inst = service.install_autostart(cfg, start=False, platform="win32")
    assert inst["backend"] == "windows-startup"
    assert inst["installed"] is True
    cmd_file = service.windows_startup_path()
    assert cmd_file.is_file()
    cmd_text = cmd_file.read_text(encoding="utf-8")
    assert "@echo off" in cmd_text
    assert "pythonw.exe" in cmd_text
    assert "-m sessiondex.cli serve --log-to-file" in cmd_text

    un = service.uninstall_autostart(cfg, stop=False, platform="win32")
    assert un["installed"] is False
    assert not cmd_file.exists()

    # Mocked Windows Registry HKCU\...\Run flow
    reg_store: dict[str, str] = {}
    monkeypatch.setattr(service, "_winreg_supported", lambda plat: plat == "win32")
    monkeypatch.setattr(service, "_winreg_get", lambda: reg_store.get("sessiondex"))
    monkeypatch.setattr(service, "_winreg_set", lambda val: reg_store.__setitem__("sessiondex", val))
    monkeypatch.setattr(service, "_winreg_delete", lambda: reg_store.pop("sessiondex", None) is not None)

    inst_reg = service.install_autostart(cfg, start=False, platform="win32")
    assert inst_reg["backend"] == "windows-registry"
    assert inst_reg["installed"] is True
    assert "pythonw.exe" in reg_store["sessiondex"]

    st_reg = service.autostart_status(cfg, platform="win32")
    assert st_reg["installed"] is True and st_reg["backend"] == "windows-registry"

    un_reg = service.uninstall_autostart(cfg, stop=False, platform="win32")
    assert un_reg["installed"] is False
    assert "sessiondex" not in reg_store


# -- Config <-> Autostart sync & Agent on-demand `service ensure` -------------


def test_config_autostart_toggle_syncs_os_service_and_cli_ensure(isolated_env, monkeypatch):
    cfg_file: Path = isolated_env["cfg_file"]

    # 1. `config --init` enables autostart by default and installs OS autostart entry
    r_init = runner.invoke(cli_app, ["config", "--init"])
    assert r_init.exit_code == 0, r_init.output
    assert load_config(cfg_file).autostart is True
    assert service.autostart_status(load_config(cfg_file))["installed"] is True

    # 2. `config service.autostart false` writes config AND uninstalls OS autostart entry
    r_off = runner.invoke(cli_app, ["config", "service.autostart", "false"])
    assert r_off.exit_code == 0, r_off.output
    assert load_config(cfg_file).autostart is False
    assert service.autostart_status(load_config(cfg_file))["installed"] is False

    # 3. `service status --json` clearly tells agents how to start it when stopped & autostart=false
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        free_port = s.getsockname()[1]
    set_config_value("server.port", free_port, config_path=cfg_file)

    r_st = runner.invoke(cli_app, ["service", "status", "--json"])
    assert r_st.exit_code == 0, r_st.output
    st = json.loads(r_st.stdout)
    assert st["running"] is False
    assert st["autostart_enabled"] is False
    assert st["autostart_installed"] is False
    assert st["ensure_command"] == "sessiondex service ensure"
    assert "sessiondex service ensure" in st["hint"]

    # 4. `service ensure --no-scan --json` starts daemon on demand WITHOUT re-enabling OS autostart
    try:
        r_ens = runner.invoke(cli_app, ["service", "ensure", "--no-scan", "--json"])
        assert r_ens.exit_code == 0, r_ens.output
        ens = json.loads(r_ens.stdout)
        assert ens["running"] is True
        assert ens["started"] is True
        assert ens["autostart_enabled"] is False
        assert ens["autostart_installed"] is False
        assert daemon.probe_health("127.0.0.1", free_port) is not None

        # Second call is idempotent
        r_ens2 = runner.invoke(cli_app, ["service", "ensure", "--no-scan", "--json"])
        assert r_ens2.exit_code == 0, r_ens2.output
        ens2 = json.loads(r_ens2.stdout)
        assert ens2["running"] is True
        assert ens2["started"] is False
    finally:
        r_stop = runner.invoke(cli_app, ["service", "stop", "--json"])
        assert r_stop.exit_code == 0, r_stop.output
        assert json.loads(r_stop.stdout)["stopped"] is True

    # 5. `service enable --no-start` flips config back to true and reinstalls OS autostart
    r_en = runner.invoke(cli_app, ["service", "enable", "--no-start", "--json"])
    assert r_en.exit_code == 0, r_en.output
    en_data = json.loads(r_en.stdout)
    assert en_data["value"] is True
    assert en_data["service"]["installed"] is True

    # 6. `service disable` flips config back to false and removes OS autostart
    r_dis = runner.invoke(cli_app, ["service", "disable", "--json"])
    assert r_dis.exit_code == 0, r_dis.output
    dis_data = json.loads(r_dis.stdout)
    assert dis_data["value"] is False
    assert dis_data["service"]["installed"] is False
