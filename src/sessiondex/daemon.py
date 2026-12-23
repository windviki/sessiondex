"""Background HTTP/Web server lifecycle helpers (PID/state file + health probe).

Keeps ``sessiondex serve --detach``, ``sessiondex stop``, ``sessiondex web``,
and ``sessiondex status`` consistent across macOS, Linux, and Windows.
"""
from __future__ import annotations

import json
import os
import signal
import subprocess
import sys
import time
from pathlib import Path
from typing import Any

import httpx

from .config import Config, _default_cache_dir, _home


def state_path(cfg: Config) -> Path:
    return cfg.cache_dir / "server.json"


def log_path(cfg: Config) -> Path:
    return cfg.cache_dir / "server.log"


def display_host(host: str) -> str:
    h = (host or "127.0.0.1").strip()
    if h in ("0.0.0.0", ""):
        return "127.0.0.1"
    if h in ("::", "[::]"):
        return "[::1]"
    if ":" in h and not h.startswith("["):
        return f"[{h}]"
    return h


def server_url(host: str, port: int) -> str:
    return f"http://{display_host(host)}:{int(port)}/"


def pid_alive(pid: int) -> bool:
    if pid <= 0:
        return False
    if os.name == "nt":
        try:
            import ctypes

            PROCESS_QUERY_LIMITED_INFORMATION = 0x1000
            STILL_ACTIVE = 259
            kernel32 = ctypes.windll.kernel32  # type: ignore[attr-defined]
            handle = kernel32.OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, False, pid)
            if not handle:
                return False
            try:
                code = ctypes.c_ulong()
                if kernel32.GetExitCodeProcess(handle, ctypes.byref(code)):
                    return code.value == STILL_ACTIVE
                return False
            finally:
                kernel32.CloseHandle(handle)
        except Exception:  # noqa: BLE001
            return False
    try:
        os.kill(pid, 0)
        return True
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    except OSError:
        return False


def probe_health(host: str, port: int, *, timeout: float = 1.0) -> dict[str, Any] | None:
    url = f"http://{display_host(host)}:{int(port)}/api/health"
    try:
        with httpx.Client(timeout=timeout, trust_env=False) as client:
            resp = client.get(url)
        if resp.status_code == 200:
            data = resp.json()
            if isinstance(data, dict) and "sessions" in data:
                return data
    except Exception:  # noqa: BLE001
        return None
    return None


def write_server_state(
    cfg: Config,
    *,
    host: str,
    port: int,
    web_enabled: bool,
    pid: int | None = None,
) -> Path:
    path = state_path(cfg)
    path.parent.mkdir(parents=True, exist_ok=True)
    payload = {
        "pid": int(pid if pid is not None else os.getpid()),
        "host": host,
        "port": int(port),
        "web_enabled": bool(web_enabled),
        "url": server_url(host, port),
        "started_at": time.time(),
    }
    tmp = path.with_suffix(".json.tmp")
    tmp.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
    if os.name != "nt":
        try:
            os.chmod(tmp, 0o600)
        except OSError:
            pass
    tmp.replace(path)
    return path


def clear_server_state(cfg: Config, *, pid: int | None = None) -> None:
    path = state_path(cfg)
    if not path.is_file():
        return
    if pid is not None:
        try:
            cur = json.loads(path.read_text(encoding="utf-8"))
            if int(cur.get("pid") or 0) != int(pid):
                return
        except Exception:  # noqa: BLE001
            pass
    try:
        path.unlink()
    except OSError:
        pass


def read_server_state(cfg: Config) -> dict[str, Any] | None:
    path = state_path(cfg)
    if not path.is_file():
        return None
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except Exception:  # noqa: BLE001
        clear_server_state(cfg)
        return None
    if not isinstance(data, dict):
        clear_server_state(cfg)
        return None
    pid = int(data.get("pid") or 0)
    if not pid_alive(pid):
        clear_server_state(cfg)
        return None
    return data


def server_status(cfg: Config, *, probe: bool = True) -> dict[str, Any]:
    """Return runtime status of the local HTTP/Web server."""
    st = read_server_state(cfg)
    if st is not None:
        host = str(st.get("host") or cfg.host)
        port = int(st.get("port") or cfg.port)
        health = probe_health(host, port, timeout=0.8) if probe else None
        web_on = (
            bool(health.get("web_enabled", st.get("web_enabled", cfg.web_enabled)))
            if health is not None
            else bool(st.get("web_enabled", cfg.web_enabled))
        )
        return {
            "running": True,
            "managed": True,
            "pid": int(st["pid"]),
            "host": host,
            "port": port,
            "url": server_url(host, port),
            "web_enabled": web_on,
            "healthy": health is not None,
            "log_path": str(log_path(cfg)),
        }
    if probe:
        health = probe_health(cfg.host, cfg.port, timeout=0.6)
        if health is not None:
            return {
                "running": True,
                "managed": False,
                "pid": None,
                "host": cfg.host,
                "port": cfg.port,
                "url": server_url(cfg.host, cfg.port),
                "web_enabled": bool(health.get("web_enabled", cfg.web_enabled)),
                "healthy": True,
                "log_path": str(log_path(cfg)),
            }
    return {
        "running": False,
        "managed": False,
        "pid": None,
        "host": cfg.host,
        "port": cfg.port,
        "url": server_url(cfg.host, cfg.port),
        "web_enabled": cfg.web_enabled,
        "healthy": False,
        "log_path": str(log_path(cfg)),
    }


def spawn_detached(
    cfg: Config,
    *,
    host: str,
    port: int,
    web_enabled: bool,
    no_scan: bool = False,
    wait_seconds: float = 8.0,
) -> dict[str, Any]:
    """Spawn ``sessiondex serve`` detached in the background and wait for /api/health."""
    existing = server_status(cfg, probe=True)
    if existing["running"] and existing["port"] == int(port):
        return existing

    lp = log_path(cfg)
    lp.parent.mkdir(parents=True, exist_ok=True)
    cmd = [
        sys.executable,
        "-m",
        "sessiondex.cli",
        "serve",
        "--host",
        host,
        "--port",
        str(int(port)),
        "--web" if web_enabled else "--no-web",
    ]
    if no_scan:
        cmd.append("--no-scan")

    env = os.environ.copy()
    if cfg.config_path is not None and not env.get("SESSIONDEX_CONFIG"):
        env["SESSIONDEX_CONFIG"] = str(cfg.config_path)
    if not env.get("SESSIONDEX_CACHE_DIR") and cfg.cache_dir != _default_cache_dir(_home()):
        env["SESSIONDEX_CACHE_DIR"] = str(cfg.cache_dir)
    if not env.get("SESSIONDEX_INDEX") and cfg.index_path != cfg.cache_dir / "index.sqlite":
        env["SESSIONDEX_INDEX"] = str(cfg.index_path)

    popen_kwargs: dict[str, Any] = {
        "stdin": subprocess.DEVNULL,
        "env": env,
        "close_fds": True,
    }
    if os.name == "nt":
        popen_kwargs["creationflags"] = (
            getattr(subprocess, "CREATE_NEW_PROCESS_GROUP", 0)
            | getattr(subprocess, "DETACHED_PROCESS", 0)
            | getattr(subprocess, "CREATE_NO_WINDOW", 0)
        )
    else:
        popen_kwargs["start_new_session"] = True

    with open(lp, "ab") as log_fh:
        proc = subprocess.Popen(cmd, stdout=log_fh, stderr=log_fh, **popen_kwargs)

    deadline = time.monotonic() + wait_seconds
    while time.monotonic() < deadline:
        rc = proc.poll()
        if rc is not None:
            tail = _tail_file(lp)
            raise RuntimeError(
                f"background server exited with code {rc} (see {lp})"
                + (f":\n{tail}" if tail else "")
            )
        health = probe_health(host, port, timeout=0.5)
        if health is not None:
            write_server_state(
                cfg, host=host, port=port, web_enabled=web_enabled, pid=proc.pid
            )
            return {
                "running": True,
                "managed": True,
                "pid": proc.pid,
                "host": host,
                "port": int(port),
                "url": server_url(host, port),
                "web_enabled": bool(health.get("web_enabled", web_enabled)),
                "healthy": True,
                "log_path": str(lp),
            }
        time.sleep(0.15)

    tail = _tail_file(lp)
    raise RuntimeError(
        f"timed out waiting for server at {server_url(host, port)} (pid {proc.pid}, log: {lp})"
        + (f":\n{tail}" if tail else "")
    )


def stop_server(cfg: Config, *, timeout: float = 5.0) -> tuple[bool, str]:
    """Stop a managed background server recorded in ``server.json``."""
    st = read_server_state(cfg)
    if st is None:
        return False, "no managed background server is running"
    pid = int(st["pid"])
    try:
        if os.name == "nt":
            subprocess.run(
                ["taskkill", "/PID", str(pid), "/T", "/F"],
                capture_output=True,
                check=False,
            )
        else:
            os.kill(pid, signal.SIGTERM)
    except ProcessLookupError:
        clear_server_state(cfg, pid=pid)
        return True, f"server (pid {pid}) already exited"
    except OSError as exc:
        return False, f"failed to stop pid {pid}: {exc}"

    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if not pid_alive(pid):
            clear_server_state(cfg, pid=pid)
            return True, f"stopped server (pid {pid})"
        time.sleep(0.1)

    if os.name != "nt":
        try:
            os.kill(pid, signal.SIGKILL)
        except OSError:
            pass
    clear_server_state(cfg, pid=pid)
    return True, f"killed server (pid {pid})"


def _tail_file(path: Path, max_bytes: int = 1200) -> str:
    try:
        data = path.read_bytes()
        return data[-max_bytes:].decode("utf-8", errors="replace").strip()
    except OSError:
        return ""
