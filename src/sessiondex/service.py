"""Cross-platform login autostart & local service lifecycle manager.

Supports user-level (no admin/root required) login autostart on all three
desktop/server platforms:

* **Linux**: ``systemd --user`` unit (``~/.config/systemd/user/sessiondex.service``)
  with automatic symlink fallback when no user D-Bus is active, and XDG desktop
  autostart (``~/.config/autostart/sessiondex.desktop``) on non-systemd systems.
* **macOS**: ``launchd`` User Agent
  (``~/Library/LaunchAgents/com.sessiondex.server.plist``).
* **Windows**: ``HKCU\\Software\\Microsoft\\Windows\\CurrentVersion\\Run``
  (using ``pythonw.exe`` when present so no console window flashes on login)
  with Startup folder ``sessiondex.cmd`` fallback (also used when isolated via
  ``SESSIONDEX_FAKE_HOME``).

Autostart is enabled by default in configuration (``[service] autostart = true``)
and can be turned off via ``sessiondex config service.autostart false``,
``SESSIONDEX_AUTOSTART=0``, or the Web UI Settings dialog. When autostart is
disabled (or the service has not started yet), agents and users can call
``ensure_service()`` / ``sessiondex service ensure`` to start the local
background server on demand without re-enabling OS login autostart.
"""
from __future__ import annotations

import os
import plistlib
import shutil
import subprocess
import sys
import time
from pathlib import Path
from typing import Any

from . import daemon
from .config import Config, _default_config_dir, _home, default_config_path

SERVICE_NAME = "sessiondex"
SYSTEMD_UNIT_NAME = "sessiondex.service"
MACOS_LABEL = "com.sessiondex.server"
WINDOWS_RUN_KEY = r"Software\Microsoft\Windows\CurrentVersion\Run"
WINDOWS_VALUE_NAME = "sessiondex"


def _norm_platform(platform: str | None = None) -> str:
    plat = (sys.platform if platform is None else platform).lower()
    if plat.startswith("win"):
        return "win32"
    if plat == "darwin":
        return "darwin"
    return "linux"


def _is_isolated() -> bool:
    return bool(os.environ.get("SESSIONDEX_FAKE_HOME"))


def should_auto_install(cfg: Config) -> bool:
    """Whether implicit CLI entry points should auto-register login autostart."""
    if not cfg.autostart:
        return False
    if os.environ.get("SESSIONDEX_NO_SERVICE_SYNC"):
        return False
    # Never pollute the developer's real home directory during pytest runs
    if os.environ.get("PYTEST_CURRENT_TEST") and not _is_isolated():
        return False
    return True


def _run_cmd(args: list[str], *, timeout: float = 10.0) -> subprocess.CompletedProcess[str]:
    try:
        return subprocess.run(
            args,
            capture_output=True,
            text=True,
            timeout=timeout,
            check=False,
        )
    except (OSError, subprocess.SubprocessError) as exc:
        return subprocess.CompletedProcess(args, returncode=127, stdout="", stderr=str(exc))


def _resolve_executable(platform: str, executable: str | None = None) -> str:
    if executable:
        return executable
    exe = sys.executable
    if platform == "win32":
        p = Path(exe)
        if p.name.lower() == "python.exe":
            pythonw = p.with_name("pythonw.exe")
            if pythonw.is_file():
                return str(pythonw)
    return exe


def _custom_config_path(cfg: Config, *, platform: str) -> Path | None:
    """Return an explicit config path only if it differs from the platform default."""
    explicit_env = os.environ.get("SESSIONDEX_CONFIG")
    target = Path(explicit_env).expanduser() if explicit_env else cfg.config_path
    if target is None:
        return None
    default_std = _default_config_dir(_home(), platform) / "config.toml"
    try:
        if target.resolve() == default_std.resolve():
            return None
    except OSError:
        if str(target) == str(default_std):
            return None
    return target


def service_command(
    cfg: Config,
    *,
    platform: str | None = None,
    executable: str | None = None,
) -> list[str]:
    """Command line executed by the OS login autostart manager."""
    plat = _norm_platform(platform)
    exe = _resolve_executable(plat, executable)
    cmd = [exe, "-m", "sessiondex.cli", "serve", "--log-to-file"]
    custom_cfg = _custom_config_path(cfg, platform=plat)
    if custom_cfg is not None:
        cmd.extend(["--config", str(custom_cfg)])
    return cmd


# -- Platform paths & artifact renderers --------------------------------------


def _linux_config_base(home: Path | None = None) -> Path:
    h = _home() if home is None else home
    configured = None if _is_isolated() else os.environ.get("XDG_CONFIG_HOME")
    return Path(configured).expanduser() if configured else h / ".config"


def systemd_unit_path(home: Path | None = None) -> Path:
    return _linux_config_base(home) / "systemd" / "user" / SYSTEMD_UNIT_NAME


def systemd_wants_path(home: Path | None = None) -> Path:
    return (
        _linux_config_base(home)
        / "systemd"
        / "user"
        / "default.target.wants"
        / SYSTEMD_UNIT_NAME
    )


def xdg_autostart_path(home: Path | None = None) -> Path:
    return _linux_config_base(home) / "autostart" / f"{SERVICE_NAME}.desktop"


def launchd_plist_path(home: Path | None = None) -> Path:
    h = _home() if home is None else home
    return h / "Library" / "LaunchAgents" / f"{MACOS_LABEL}.plist"


def windows_startup_path(home: Path | None = None) -> Path:
    h = _home() if home is None else home
    configured = None if _is_isolated() else os.environ.get("APPDATA")
    base = Path(configured).expanduser() if configured else h / "AppData" / "Roaming"
    return (
        base
        / "Microsoft"
        / "Windows"
        / "Start Menu"
        / "Programs"
        / "Startup"
        / f"{SERVICE_NAME}.cmd"
    )


def _systemd_quote(arg: str) -> str:
    escaped = arg.replace("\\", "\\\\").replace('"', '\\"').replace("%", "%%")
    if any(ch.isspace() or ch in "\"'\\;$`" for ch in arg) or not arg:
        return f'"{escaped}"'
    return escaped


def _desktop_quote(arg: str) -> str:
    escaped = (
        arg.replace("\\", "\\\\")
        .replace('"', '\\"')
        .replace("$", "\\$")
        .replace("`", "\\`")
        .replace("%", "%%")
    )
    if any(ch.isspace() or ch in "\"'\\$`<>~|&;*?()[]" for ch in arg) or not arg:
        return f'"{escaped}"'
    return escaped


def render_systemd_unit(cfg: Config, *, executable: str | None = None) -> str:
    cmd = service_command(cfg, platform="linux", executable=executable)
    exec_start = " ".join(_systemd_quote(a) for a in cmd)
    lines = [
        "[Unit]",
        "Description=sessiondex local AI agent session search service",
        "After=network.target",
        "",
        "[Service]",
        "Type=simple",
        f"ExecStart={exec_start}",
        "Restart=on-failure",
        "RestartSec=3",
        "Environment=PYTHONUNBUFFERED=1",
    ]
    custom_cfg = _custom_config_path(cfg, platform="linux")
    if custom_cfg is not None:
        lines.append(f'Environment={_systemd_quote(f"SESSIONDEX_CONFIG={custom_cfg}")}')
    lines.extend(
        [
            "",
            "[Install]",
            "WantedBy=default.target",
            "",
        ]
    )
    return "\n".join(lines)


def render_xdg_desktop(cfg: Config, *, executable: str | None = None) -> str:
    cmd = service_command(cfg, platform="linux", executable=executable)
    exec_line = " ".join(_desktop_quote(a) for a in cmd)
    return (
        "[Desktop Entry]\n"
        "Type=Application\n"
        "Version=1.0\n"
        "Name=sessiondex\n"
        "Comment=Local full-text index & search service for AI coding-agent sessions\n"
        f"Exec={exec_line}\n"
        "Terminal=false\n"
        "X-GNOME-Autostart-enabled=true\n"
    )


def render_launchd_plist(cfg: Config, *, executable: str | None = None) -> bytes:
    cmd = service_command(cfg, platform="darwin", executable=executable)
    lp = str(daemon.log_path(cfg))
    payload: dict[str, Any] = {
        "Label": MACOS_LABEL,
        "ProgramArguments": cmd,
        "RunAtLoad": True,
        "KeepAlive": {"SuccessfulExit": False},
        "WorkingDirectory": str(_home()),
        "StandardOutPath": lp,
        "StandardErrorPath": lp,
    }
    env_vars: dict[str, str] = {"PYTHONUNBUFFERED": "1"}
    custom_cfg = _custom_config_path(cfg, platform="darwin")
    if custom_cfg is not None:
        env_vars["SESSIONDEX_CONFIG"] = str(custom_cfg)
    payload["EnvironmentVariables"] = env_vars
    return plistlib.dumps(payload, fmt=plistlib.FMT_XML)


def render_windows_command(cfg: Config, *, executable: str | None = None) -> str:
    cmd = service_command(cfg, platform="win32", executable=executable)
    return subprocess.list2cmdline(cmd)


def render_windows_startup_cmd(cfg: Config, *, executable: str | None = None) -> str:
    cmd_line = render_windows_command(cfg, executable=executable)
    return f'@echo off\r\nstart "" /B {cmd_line}\r\n'


# -- Windows Registry helpers (lazy import, never touched when isolated) ------


def _winreg_supported(platform: str) -> bool:
    return platform == "win32" and os.name == "nt" and not _is_isolated()


def _winreg_get() -> str | None:
    import winreg  # type: ignore[import-not-found]

    try:
        with winreg.OpenKey(winreg.HKEY_CURRENT_USER, WINDOWS_RUN_KEY, 0, winreg.KEY_READ) as key:
            val, _ = winreg.QueryValueEx(key, WINDOWS_VALUE_NAME)
            return str(val)
    except OSError:
        return None


def _winreg_set(command_line: str) -> None:
    import winreg  # type: ignore[import-not-found]

    with winreg.CreateKey(winreg.HKEY_CURRENT_USER, WINDOWS_RUN_KEY) as key:
        winreg.SetValueEx(key, WINDOWS_VALUE_NAME, 0, winreg.REG_SZ, command_line)


def _winreg_delete() -> bool:
    import winreg  # type: ignore[import-not-found]

    try:
        with winreg.OpenKey(
            winreg.HKEY_CURRENT_USER, WINDOWS_RUN_KEY, 0, winreg.KEY_SET_VALUE
        ) as key:
            winreg.DeleteValue(key, WINDOWS_VALUE_NAME)
            return True
    except FileNotFoundError:
        return False
    except OSError:
        return False


# -- Backend detection & status -----------------------------------------------


def _has_systemctl() -> bool:
    return bool(shutil.which("systemctl"))


def _has_launchctl() -> bool:
    return bool(shutil.which("launchctl"))


def _systemd_user_available() -> bool:
    if _is_isolated() or not _has_systemctl():
        return False
    res = _run_cmd(["systemctl", "--user", "show-environment"], timeout=3.0)
    return res.returncode == 0


def _launchd_domain() -> str:
    uid = os.getuid() if hasattr(os, "getuid") else 0
    return f"gui/{uid}"


def _linux_backend() -> str:
    if _has_systemctl() or systemd_unit_path().is_file():
        return "systemd"
    return "xdg-autostart"


def autostart_status(
    cfg: Config,
    *,
    platform: str | None = None,
    executable: str | None = None,
) -> dict[str, Any]:
    """Inspect OS login autostart registration state on the current (or target) platform."""
    plat = _norm_platform(platform)
    cmd = service_command(cfg, platform=plat, executable=executable)

    if plat == "darwin":
        plist = launchd_plist_path()
        installed = plist.is_file()
        mgr = (not _is_isolated()) and _has_launchctl()
        return {
            "platform": "darwin",
            "backend": "launchd",
            "configured": bool(cfg.autostart),
            "installed": installed,
            "service_path": str(plist),
            "command": cmd,
            "manager_available": mgr,
        }

    if plat == "win32":
        startup_file = windows_startup_path()
        if _winreg_supported(plat):
            reg_val = _winreg_get()
            if reg_val:
                return {
                    "platform": "win32",
                    "backend": "windows-registry",
                    "configured": bool(cfg.autostart),
                    "installed": True,
                    "service_path": f"HKCU\\{WINDOWS_RUN_KEY}\\{WINDOWS_VALUE_NAME}",
                    "command": cmd,
                    "manager_available": True,
                }
            if startup_file.is_file():
                return {
                    "platform": "win32",
                    "backend": "windows-startup",
                    "configured": bool(cfg.autostart),
                    "installed": True,
                    "service_path": str(startup_file),
                    "command": cmd,
                    "manager_available": True,
                }
            return {
                "platform": "win32",
                "backend": "windows-registry",
                "configured": bool(cfg.autostart),
                "installed": False,
                "service_path": f"HKCU\\{WINDOWS_RUN_KEY}\\{WINDOWS_VALUE_NAME}",
                "command": cmd,
                "manager_available": True,
            }
        return {
            "platform": "win32",
            "backend": "windows-startup",
            "configured": bool(cfg.autostart),
            "installed": startup_file.is_file(),
            "service_path": str(startup_file),
            "command": cmd,
            "manager_available": False,
        }

    # Linux
    backend = _linux_backend()
    if backend == "systemd":
        unit = systemd_unit_path()
        wants = systemd_wants_path()
        mgr = _systemd_user_available()
        installed = unit.is_file() and (wants.exists() or wants.is_symlink())
        if mgr and unit.is_file():
            chk = _run_cmd(["systemctl", "--user", "is-enabled", SYSTEMD_UNIT_NAME], timeout=3.0)
            if chk.returncode == 0:
                installed = True
        return {
            "platform": "linux",
            "backend": "systemd",
            "configured": bool(cfg.autostart),
            "installed": installed,
            "service_path": str(unit),
            "command": cmd,
            "manager_available": mgr,
        }

    desk = xdg_autostart_path()
    return {
        "platform": "linux",
        "backend": "xdg-autostart",
        "configured": bool(cfg.autostart),
        "installed": desk.is_file(),
        "service_path": str(desk),
        "command": cmd,
        "manager_available": False,
    }


# -- Install / Uninstall / Sync ----------------------------------------------


def _wait_for_health(cfg: Config, wait_seconds: float) -> dict[str, Any] | None:
    deadline = time.monotonic() + wait_seconds
    while time.monotonic() < deadline:
        health = daemon.probe_health(cfg.host, cfg.port, timeout=0.5)
        if health is not None:
            return health
        time.sleep(0.15)
    return None


def install_autostart(
    cfg: Config,
    *,
    start: bool = False,
    wait_seconds: float = 8.0,
    platform: str | None = None,
    executable: str | None = None,
) -> dict[str, Any]:
    """Install/update the OS login autostart service (and optionally start it now)."""
    plat = _norm_platform(platform)
    notes: list[str] = []
    started_by_manager = False

    if plat == "darwin":
        plist = launchd_plist_path()
        plist.parent.mkdir(parents=True, exist_ok=True)
        daemon.log_path(cfg).parent.mkdir(parents=True, exist_ok=True)
        plist.write_bytes(render_launchd_plist(cfg, executable=executable))

        if not _is_isolated() and _has_launchctl():
            if start:
                domain = _launchd_domain()
                _run_cmd(["launchctl", "bootout", f"{domain}/{MACOS_LABEL}"])
                res = _run_cmd(["launchctl", "bootstrap", domain, str(plist)])
                if res.returncode != 0:
                    res = _run_cmd(["launchctl", "load", "-w", str(plist)])
                if res.returncode == 0:
                    started_by_manager = _wait_for_health(cfg, wait_seconds) is not None
                else:
                    notes.append(f"launchctl bootstrap failed ({res.stderr.strip()}); wrote plist")
            else:
                notes.append("wrote LaunchAgent plist (loads automatically at next login)")
        else:
            notes.append("wrote LaunchAgent plist (launchctl skipped in isolated/non-macOS environment)")

    elif plat == "win32":
        startup_file = windows_startup_path()
        if _winreg_supported(plat):
            try:
                _winreg_set(render_windows_command(cfg, executable=executable))
                # Clean any legacy Startup folder fallback so it never launches twice
                if startup_file.is_file():
                    try:
                        startup_file.unlink()
                    except OSError:
                        pass
            except OSError as exc:
                startup_file.parent.mkdir(parents=True, exist_ok=True)
                startup_file.write_text(
                    render_windows_startup_cmd(cfg, executable=executable),
                    encoding="utf-8",
                )
                notes.append(f"registry write failed ({exc}); fell back to Startup folder script")
        else:
            startup_file.parent.mkdir(parents=True, exist_ok=True)
            startup_file.write_text(
                render_windows_startup_cmd(cfg, executable=executable),
                encoding="utf-8",
            )
            notes.append("wrote Windows Startup folder launcher")

    else:
        # Linux
        backend = _linux_backend()
        if backend == "systemd":
            unit = systemd_unit_path()
            wants = systemd_wants_path()
            unit.parent.mkdir(parents=True, exist_ok=True)
            unit.write_text(render_systemd_unit(cfg, executable=executable), encoding="utf-8")

            if _systemd_user_available():
                _run_cmd(["systemctl", "--user", "daemon-reload"])
                enable_cmd = ["systemctl", "--user", "enable"]
                if start:
                    enable_cmd.append("--now")
                enable_cmd.append(SYSTEMD_UNIT_NAME)
                res = _run_cmd(enable_cmd)
                if res.returncode == 0:
                    if start:
                        started_by_manager = _wait_for_health(cfg, wait_seconds) is not None
                else:
                    notes.append(f"systemctl enable returned {res.returncode}: {res.stderr.strip()}")
            else:
                wants.parent.mkdir(parents=True, exist_ok=True)
                try:
                    if wants.is_symlink() or wants.exists():
                        wants.unlink()
                    wants.symlink_to(f"../{SYSTEMD_UNIT_NAME}")
                except OSError:
                    # Fallback if symlinks are unsupported
                    shutil.copyfile(unit, wants)
                notes.append(
                    "systemd user bus unavailable; wrote unit and default.target.wants symlink"
                )
        else:
            desk = xdg_autostart_path()
            desk.parent.mkdir(parents=True, exist_ok=True)
            desk.write_text(render_xdg_desktop(cfg, executable=executable), encoding="utf-8")
            notes.append("wrote XDG desktop autostart entry")

    result = autostart_status(cfg, platform=plat, executable=executable)
    result["action"] = "installed"
    result["started"] = started_by_manager
    if start and not started_by_manager:
        srv = start_service(cfg, wait_seconds=wait_seconds, platform=plat)
        result["started"] = bool(srv.get("started"))
        result["running"] = bool(srv.get("running"))
        result["url"] = srv.get("url")
        result["pid"] = srv.get("pid")
    if notes:
        result["note"] = "; ".join(notes)
    return result


def uninstall_autostart(
    cfg: Config,
    *,
    stop: bool = False,
    platform: str | None = None,
) -> dict[str, Any]:
    """Remove OS login autostart registration (does not kill running server unless *stop=True*)."""
    plat = _norm_platform(platform)
    notes: list[str] = []
    removed = False

    if plat == "darwin":
        plist = launchd_plist_path()
        if not _is_isolated() and _has_launchctl() and stop:
            domain = _launchd_domain()
            _run_cmd(["launchctl", "bootout", f"{domain}/{MACOS_LABEL}"])
        if plist.is_file():
            try:
                plist.unlink()
                removed = True
            except OSError as exc:
                notes.append(f"failed to remove {plist}: {exc}")

    elif plat == "win32":
        if _winreg_supported(plat):
            if _winreg_delete():
                removed = True
        startup_file = windows_startup_path()
        if startup_file.is_file():
            try:
                startup_file.unlink()
                removed = True
            except OSError as exc:
                notes.append(f"failed to remove {startup_file}: {exc}")

    else:
        unit = systemd_unit_path()
        wants = systemd_wants_path()
        desk = xdg_autostart_path()
        if _systemd_user_available() and (unit.is_file() or wants.is_symlink() or wants.exists()):
            disable_cmd = ["systemctl", "--user", "disable"]
            if stop:
                disable_cmd.append("--now")
            disable_cmd.append(SYSTEMD_UNIT_NAME)
            _run_cmd(disable_cmd)
        for p in (wants, unit, desk):
            if p.is_symlink() or p.is_file():
                try:
                    p.unlink()
                    removed = True
                except OSError as exc:
                    notes.append(f"failed to remove {p}: {exc}")
        if _systemd_user_available() and removed:
            _run_cmd(["systemctl", "--user", "daemon-reload"])

    stopped_msg = None
    if stop:
        ok, msg = daemon.stop_server(cfg)
        if ok:
            stopped_msg = msg

    result = autostart_status(cfg, platform=plat)
    result["action"] = "uninstalled"
    result["removed"] = removed
    if stopped_msg:
        result["stopped"] = stopped_msg
    if notes:
        result["note"] = "; ".join(notes)
    return result


def sync_autostart(
    cfg: Config,
    *,
    start: bool = False,
    stop: bool = False,
    platform: str | None = None,
    executable: str | None = None,
) -> dict[str, Any]:
    """Reconcile OS login autostart registration with ``cfg.autostart``."""
    if cfg.autostart:
        return install_autostart(cfg, start=start, platform=platform, executable=executable)
    return uninstall_autostart(cfg, stop=stop, platform=platform)


# -- Runtime start / stop / restart / status / ensure -------------------------


def start_service(
    cfg: Config,
    *,
    wait_seconds: float = 8.0,
    no_scan: bool = False,
    platform: str | None = None,
) -> dict[str, Any]:
    """Start the local sessiondex service if not already running."""
    plat = _norm_platform(platform)
    existing = daemon.server_status(cfg, probe=True)
    if existing["running"] and existing["port"] == int(cfg.port):
        out = service_status(cfg, probe=False, platform=plat)
        out.update(existing)
        out["started"] = False
        return out

    auto = autostart_status(cfg, platform=plat)
    # Prefer the active OS service manager if installed and compatible with options
    if not no_scan and auto["installed"] and auto["manager_available"]:
        if plat == "linux" and auto["backend"] == "systemd":
            res = _run_cmd(["systemctl", "--user", "start", SYSTEMD_UNIT_NAME])
            if res.returncode == 0 and _wait_for_health(cfg, wait_seconds) is not None:
                out = service_status(cfg, probe=True, platform=plat)
                out["started"] = True
                return out
        elif plat == "darwin" and auto["backend"] == "launchd":
            domain = _launchd_domain()
            plist = launchd_plist_path()
            res = _run_cmd(["launchctl", "kickstart", "-k", f"{domain}/{MACOS_LABEL}"])
            if res.returncode != 0 and plist.is_file():
                res = _run_cmd(["launchctl", "bootstrap", domain, str(plist)])
            if res.returncode == 0 and _wait_for_health(cfg, wait_seconds) is not None:
                out = service_status(cfg, probe=True, platform=plat)
                out["started"] = True
                return out

    info = daemon.spawn_detached(
        cfg,
        host=cfg.host,
        port=cfg.port,
        web_enabled=cfg.web_enabled,
        no_scan=no_scan,
        wait_seconds=wait_seconds,
    )
    out = service_status(cfg, probe=False, platform=plat)
    out.update(info)
    out["started"] = True
    return out


def stop_service(
    cfg: Config,
    *,
    timeout: float = 5.0,
    platform: str | None = None,
) -> tuple[bool, str]:
    """Stop the running sessiondex service (OS-managed or detached)."""
    plat = _norm_platform(platform)
    auto = autostart_status(cfg, platform=plat)

    if plat == "linux" and auto["backend"] == "systemd" and auto["manager_available"] and auto["installed"]:
        res = _run_cmd(["systemctl", "--user", "stop", SYSTEMD_UNIT_NAME])
        if res.returncode == 0:
            # Also ensure any non-systemd detached daemon is cleaned up
            if daemon.read_server_state(cfg) is not None:
                daemon.stop_server(cfg, timeout=timeout)
            return True, f"stopped {SYSTEMD_UNIT_NAME}"

    if plat == "darwin" and auto["backend"] == "launchd" and auto["manager_available"] and auto["installed"]:
        domain = _launchd_domain()
        st = daemon.read_server_state(cfg)
        if st is not None:
            ok, msg = daemon.stop_server(cfg, timeout=timeout)
            if ok:
                return True, msg
        res = _run_cmd(["launchctl", "bootout", f"{domain}/{MACOS_LABEL}"])
        if res.returncode == 0:
            daemon.clear_server_state(cfg)
            return True, f"stopped {MACOS_LABEL}"

    return daemon.stop_server(cfg, timeout=timeout)


def restart_service(
    cfg: Config,
    *,
    wait_seconds: float = 8.0,
    no_scan: bool = False,
    platform: str | None = None,
) -> dict[str, Any]:
    """Restart the local sessiondex service (picks up config.toml changes)."""
    stop_service(cfg, platform=platform)
    return start_service(cfg, wait_seconds=wait_seconds, no_scan=no_scan, platform=platform)


def service_status(
    cfg: Config,
    *,
    probe: bool = True,
    platform: str | None = None,
) -> dict[str, Any]:
    """Return combined runtime + OS autostart status for CLI, REST API, and MCP."""
    plat = _norm_platform(platform)
    srv = daemon.server_status(cfg, probe=probe)
    auto = autostart_status(cfg, platform=plat)
    cfg_path = cfg.config_path or default_config_path()

    out: dict[str, Any] = {
        **srv,
        "platform": auto["platform"],
        "backend": auto["backend"],
        "autostart_enabled": auto["configured"],
        "autostart_installed": auto["installed"],
        "service_path": auto["service_path"],
        "manager_available": auto["manager_available"],
        "index_exists": cfg.index_path.is_file(),
        "index_path": str(cfg.index_path),
        "config_path": str(cfg_path),
        "ensure_command": "sessiondex service ensure",
    }
    if not srv["running"]:
        if not auto["configured"]:
            out["hint"] = (
                "Local sessiondex service is stopped (service.autostart is disabled in config). "
                "Start it before use with `sessiondex service ensure` (or MCP `ensure_service`)."
            )
        else:
            out["hint"] = (
                "Local sessiondex service is stopped. "
                "Start it with `sessiondex service ensure` (or MCP `ensure_service`)."
            )
    return out


def ensure_service(
    cfg: Config,
    *,
    start: bool = True,
    sync_if_enabled: bool = True,
    wait_seconds: float = 8.0,
    no_scan: bool = False,
    platform: str | None = None,
) -> dict[str, Any]:
    """Idempotently ensure the local background service is running.

    Designed for AI agents and scripts when ``service.autostart = false`` or the
    service has not started yet:

    * If already running -> returns immediately (``started = False``).
    * If ``cfg.autostart`` is ``True`` and ``sync_if_enabled`` is ``True`` and
      not yet registered -> installs OS login autostart first.
    * If ``cfg.autostart`` is ``False`` -> **never** installs OS login autostart;
      starts the local server on demand for the current session only.
    * If ``start=False`` -> read-only status probe.
    """
    plat = _norm_platform(platform)
    st = service_status(cfg, probe=True, platform=plat)

    if sync_if_enabled and cfg.autostart and not st["autostart_installed"]:
        install_autostart(cfg, start=False, platform=plat)
        st = service_status(cfg, probe=True, platform=plat)

    if st["running"] or not start:
        st["started"] = False
        return st

    started = start_service(cfg, wait_seconds=wait_seconds, no_scan=no_scan, platform=plat)
    started.pop("hint", None)
    return started
