"""Path discovery, optional TOML config file, and runtime configuration.

Defaults are derived from the user's home and platform data directories at
runtime so the repository contains no machine-specific paths. Settings follow
the precedence::

    CLI flags > SESSIONDEX_* environment variables > config.toml > defaults

Default config file location (override via ``SESSIONDEX_CONFIG``):

* POSIX: ``$XDG_CONFIG_HOME/sessiondex/config.toml`` (default ``~/.config/sessiondex/config.toml``)
* Windows: ``%APPDATA%\\sessiondex\\config.toml``

Set ``[web] enabled = false`` in ``config.toml`` (or ``SESSIONDEX_WEB=0``) to
opt out of hosting the local Web UI while keeping the REST API and MCP intact.
"""
from __future__ import annotations

import ast
import os
import re
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import Any

APP_NAME = "sessiondex"

_FALSE_STRINGS = {"0", "false", "no", "off", "disable", "disabled"}
_TRUE_STRINGS = {"1", "true", "yes", "on", "enable", "enabled"}


def _home() -> Path:
    return Path(os.environ.get("SESSIONDEX_FAKE_HOME", Path.home())).expanduser()


@dataclass(frozen=True)
class Config:
    """Resolved runtime configuration."""

    index_path: Path
    cache_dir: Path
    host: str
    port: int
    token: str | None
    scan_interval: int  # seconds between background scans in `serve`; 0 disables
    providers: dict[str, Path]  # agent name -> storage root/file
    web_enabled: bool = True
    config_path: Path | None = None
    cache_miss_threshold: int = 20000

    def provider_path(self, agent: str) -> Path | None:
        return self.providers.get(agent)


def _env(name: str, default: str) -> str:
    return os.environ.get(name) or default


def _parse_bool(value: Any, default: bool) -> bool:
    if value is None:
        return default
    if isinstance(value, bool):
        return value
    if isinstance(value, int):
        return value != 0
    s = str(value).strip().lower()
    if not s:
        return default
    if s in _FALSE_STRINGS:
        return False
    if s in _TRUE_STRINGS:
        return True
    raise ValueError(f"invalid boolean value: {value!r}")


def _parse_toml_fallback(text: str) -> dict[str, Any]:
    """Minimal TOML subset parser for Python 3.10 without tomllib/tomli."""
    data: dict[str, Any] = {}
    current: dict[str, Any] = data
    for raw_line in text.splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        if line.startswith("[") and "]" in line:
            sec = line[1 : line.index("]")].strip()
            if not sec:
                continue
            target = data
            for part in sec.split("."):
                part = part.strip().strip('"').strip("'")
                nxt = target.get(part)
                if not isinstance(nxt, dict):
                    nxt = {}
                    target[part] = nxt
                target = nxt
            current = target
            continue
        if "=" not in line:
            continue
        key, val = line.split("=", 1)
        key = key.strip().strip('"').strip("'")
        val = val.strip()
        # Strip trailing comment outside quotes
        if val and val[0] in ('"', "'"):
            q = val[0]
            end = -1
            escaped = False
            for idx in range(1, len(val)):
                ch = val[idx]
                if escaped:
                    escaped = False
                elif ch == "\\" and q == '"':
                    escaped = True
                elif ch == q:
                    end = idx
                    break
            raw_val = val[: end + 1] if end != -1 else val
            try:
                parsed: Any = ast.literal_eval(raw_val)
            except (SyntaxError, ValueError):
                parsed = raw_val.strip(q)
        else:
            raw_val = val.split("#", 1)[0].strip()
            low = raw_val.lower()
            if low == "true":
                parsed = True
            elif low == "false":
                parsed = False
            elif re.fullmatch(r"[+-]?\d+", raw_val):
                parsed = int(raw_val)
            else:
                parsed = raw_val
        current[key] = parsed
    return data


def _loads_toml(text: str) -> dict[str, Any]:
    try:
        import tomllib  # type: ignore[import-not-found]

        return tomllib.loads(text)
    except ModuleNotFoundError:
        try:
            import tomli  # type: ignore[import-not-found]

            return tomli.loads(text)
        except ModuleNotFoundError:
            return _parse_toml_fallback(text)


def _default_config_dir(home: Path, platform: str | None = None) -> Path:
    platform = sys.platform if platform is None else platform
    isolated = bool(os.environ.get("SESSIONDEX_FAKE_HOME"))
    if platform.startswith("win"):
        configured = None if isolated else os.environ.get("APPDATA")
        base = Path(configured).expanduser() if configured else home / "AppData" / "Roaming"
    else:
        configured = None if isolated else os.environ.get("XDG_CONFIG_HOME")
        base = Path(configured).expanduser() if configured else home / ".config"
    return base / APP_NAME


def default_config_path() -> Path:
    """Path to the TOML config file (override with ``SESSIONDEX_CONFIG``)."""
    explicit = os.environ.get("SESSIONDEX_CONFIG")
    if explicit:
        return Path(explicit).expanduser()
    return _default_config_dir(_home()) / "config.toml"


def _read_config_file(path: Path) -> dict[str, Any]:
    if not path.is_file():
        return {}
    try:
        text = path.read_text(encoding="utf-8-sig")
        parsed = _loads_toml(text)
    except Exception as exc:  # noqa: BLE001
        raise ValueError(f"failed to parse config file {path}: {exc}") from None
    if not isinstance(parsed, dict):
        return {}
    return parsed


def _expand_path(raw: str) -> Path:
    if raw == "~" or raw.startswith(("~/", "~\\")):
        return _home() / raw[2:] if len(raw) > 2 else _home()
    return Path(raw).expanduser()


def default_provider_paths(
    config_providers: dict[str, Any] | None = None,
) -> dict[str, Path]:
    """Default session-storage locations for each supported agent."""
    home = _home()
    isolated = bool(os.environ.get("SESSIONDEX_FAKE_HOME"))
    override = os.environ.get("SESSIONDEX_PROVIDERS_DIR")
    xdg_data = None if (isolated or override) else os.environ.get("XDG_DATA_HOME")
    opencode_base = Path(xdg_data).expanduser() if xdg_data else home / ".local" / "share"
    paths = {
        "claude": home / ".claude",
        "zcode": home / ".zcode" / "cli" / "db" / "db.sqlite",
        "kimi": home / ".kimi-code",
        "dsh": home / ".dsh",
        "qoder": home / ".qoder-cn",
        "opencode": opencode_base / "opencode" / "opencode.db",
        "antigravity": home / ".gemini" / "antigravity-cli",
        "copilot": home / ".copilot",
    }
    if override:  # tests / multi-machine setups: SESSIONDEX_PROVIDERS_DIR=<root>
        root = Path(override).expanduser()
        paths = {
            "claude": root / "claude",
            "zcode": root / "zcode" / "db.sqlite",
            "kimi": root / "kimi",
            "dsh": root / "dsh",
            "qoder": root / "qoder",
            "opencode": root / "opencode" / "opencode.db",
            "antigravity": root / "antigravity",
            "copilot": root / "copilot",
        }
    resolved: dict[str, Path] = {}
    env_names = {
        "claude": "SESSIONDEX_CLAUDE_DIR",
        "zcode": "SESSIONDEX_ZCODE_DB",
        "kimi": "SESSIONDEX_KIMI_DIR",
        "dsh": "SESSIONDEX_DSH_DIR",
        "qoder": "SESSIONDEX_QODER_DIR",
        "opencode": "SESSIONDEX_OPENCODE_DB",
        "antigravity": "SESSIONDEX_ANTIGRAVITY_DIR",
        "copilot": "SESSIONDEX_COPILOT_DIR",
    }
    native_env = {
        "claude": "CLAUDE_CONFIG_DIR",
        "opencode": "OPENCODE_DB",
        "copilot": "COPILOT_HOME",
    }
    cfg_map = config_providers if isinstance(config_providers, dict) else {}
    for agent, path in paths.items():
        env_val = os.environ.get(env_names[agent])
        if env_val:
            resolved[agent] = Path(env_val).expanduser()
            continue
        cfg_val = cfg_map.get(agent)
        if isinstance(cfg_val, str) and cfg_val.strip() and not override:
            resolved[agent] = _expand_path(cfg_val.strip())
            continue
        if agent in native_env and not override and not isolated:
            nat = os.environ.get(native_env[agent])
            if nat:
                resolved[agent] = Path(nat).expanduser()
                continue
        resolved[agent] = path
    return resolved


def _default_cache_dir(home: Path, platform: str | None = None) -> Path:
    platform = sys.platform if platform is None else platform
    isolated = bool(os.environ.get("SESSIONDEX_FAKE_HOME"))
    if platform.startswith("win"):
        configured = None if isolated else os.environ.get("LOCALAPPDATA")
        base = Path(configured).expanduser() if configured else home / "AppData" / "Local"
    else:
        configured = None if isolated else os.environ.get("XDG_CACHE_HOME")
        base = Path(configured).expanduser() if configured else home / ".cache"
    return base / APP_NAME


def render_default_config(
    *,
    web_enabled: bool = True,
    host: str = "127.0.0.1",
    port: int = 8765,
    scan_interval: int = 300,
) -> str:
    """Return a documented starter ``config.toml``."""
    web_val = "true" if web_enabled else "false"
    return (
        "# sessiondex configuration\n"
        "# Precedence: CLI flags > SESSIONDEX_* environment variables > this file > defaults\n\n"
        "[server]\n"
        f'host = "{host}"\n'
        f"port = {int(port)}\n"
        f"scan_interval = {int(scan_interval)}  # seconds between background scans in `serve`; 0 disables\n"
        '# token = ""  # optional bearer token for REST API, Web UI, and MCP\n\n'
        "[web]\n"
        "# Set enabled = false to disable hosting the local Web UI page at /\n"
        f"enabled = {web_val}\n\n"
        "[stats]\n"
        "# Fresh (uncached + cache-write) prompt tokens threshold to flag a large cache miss\n"
        "large_cache_miss_tokens = 20000\n\n"
        "[index]\n"
        '# cache_dir = "~/.cache/sessiondex"\n'
        '# path = "~/.cache/sessiondex/index.sqlite"\n\n'
        "[providers]\n"
        '# claude = "~/.claude"\n'
        '# zcode = "~/.zcode/cli/db/db.sqlite"\n'
        '# kimi = "~/.kimi-code"\n'
        '# dsh = "~/.dsh"\n'
        '# qoder = "~/.qoder-cn"\n'
        '# opencode = "~/.local/share/opencode/opencode.db"\n'
        '# antigravity = "~/.gemini/antigravity-cli"\n'
        '# copilot = "~/.copilot"\n'
    )


def write_default_config(
    path: Path | str | None = None,
    *,
    web_enabled: bool = True,
    host: str = "127.0.0.1",
    port: int = 8765,
    scan_interval: int = 300,
    overwrite: bool = False,
) -> Path:
    """Create a starter ``config.toml`` at *path* (or the platform default)."""
    target = Path(path).expanduser() if path else default_config_path()
    if target.exists() and not overwrite:
        raise FileExistsError(f"config file already exists: {target}")
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(
        render_default_config(
            web_enabled=web_enabled,
            host=host,
            port=port,
            scan_interval=scan_interval,
        ),
        encoding="utf-8",
    )
    return target


def load_config(config_path: Path | str | None = None) -> Config:
    cfg_path = Path(config_path).expanduser() if config_path else default_config_path()
    file_cfg = _read_config_file(cfg_path)
    server_sec = file_cfg.get("server") if isinstance(file_cfg.get("server"), dict) else {}
    web_sec = file_cfg.get("web") if isinstance(file_cfg.get("web"), dict) else {}
    stats_sec = file_cfg.get("stats") if isinstance(file_cfg.get("stats"), dict) else {}
    index_sec = file_cfg.get("index") if isinstance(file_cfg.get("index"), dict) else {}
    providers_sec = (
        file_cfg.get("providers") if isinstance(file_cfg.get("providers"), dict) else {}
    )

    cfg_cache_raw = index_sec.get("cache_dir")
    default_cache = (
        _expand_path(cfg_cache_raw.strip())
        if isinstance(cfg_cache_raw, str) and cfg_cache_raw.strip()
        else _default_cache_dir(_home())
    )
    cache_dir = Path(_env("SESSIONDEX_CACHE_DIR", str(default_cache))).expanduser()

    cfg_index_raw = index_sec.get("path")
    default_index = (
        _expand_path(cfg_index_raw.strip())
        if isinstance(cfg_index_raw, str) and cfg_index_raw.strip()
        else cache_dir / "index.sqlite"
    )
    index_path = Path(_env("SESSIONDEX_INDEX", str(default_index))).expanduser()

    cfg_host = server_sec.get("host")
    default_host = cfg_host.strip() if isinstance(cfg_host, str) and cfg_host.strip() else "127.0.0.1"
    host = _env("SESSIONDEX_HOST", default_host)

    cfg_port = server_sec.get("port")
    default_port = str(cfg_port) if isinstance(cfg_port, int) and not isinstance(cfg_port, bool) else "8765"
    port = int(_env("SESSIONDEX_PORT", default_port))

    cfg_token = server_sec.get("token")
    default_token = cfg_token.strip() if isinstance(cfg_token, str) and cfg_token.strip() else None
    token = os.environ.get("SESSIONDEX_TOKEN") or default_token

    cfg_interval = server_sec.get("scan_interval")
    default_interval = (
        str(cfg_interval)
        if isinstance(cfg_interval, int) and not isinstance(cfg_interval, bool)
        else "300"
    )
    scan_interval = int(_env("SESSIONDEX_SCAN_INTERVAL", default_interval))

    cfg_web_raw = web_sec.get("enabled") if "enabled" in web_sec else server_sec.get("web")
    web_from_file = _parse_bool(cfg_web_raw, True)
    env_web = os.environ.get("SESSIONDEX_WEB")
    web_enabled = _parse_bool(env_web, web_from_file) if env_web else web_from_file

    cfg_cm_thr = stats_sec.get("large_cache_miss_tokens")
    default_cm_thr = (
        str(cfg_cm_thr)
        if isinstance(cfg_cm_thr, int) and not isinstance(cfg_cm_thr, bool)
        else "20000"
    )
    cache_miss_threshold = int(_env("SESSIONDEX_CACHE_MISS_THRESHOLD", default_cm_thr))

    return Config(
        index_path=index_path,
        cache_dir=cache_dir,
        host=host,
        port=port,
        token=token,
        scan_interval=scan_interval,
        providers=default_provider_paths(providers_sec),
        web_enabled=web_enabled,
        config_path=cfg_path if cfg_path.is_file() else None,
        cache_miss_threshold=cache_miss_threshold,
    )
