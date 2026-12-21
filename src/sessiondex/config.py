"""Path discovery and runtime configuration.

Defaults are derived from the user's home and platform data directories at
runtime so the repository contains no machine-specific paths. Every location
can be overridden with a ``SESSIONDEX_<NAME>`` environment variable.
"""
from __future__ import annotations

import os
import sys
from dataclasses import dataclass
from pathlib import Path

APP_NAME = "sessiondex"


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

    def provider_path(self, agent: str) -> Path | None:
        return self.providers.get(agent)


def _env(name: str, default: str) -> str:
    return os.environ.get(name) or default


def default_provider_paths() -> dict[str, Path]:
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
    for agent, path in paths.items():
        env_val = os.environ.get(env_names[agent])
        if agent in native_env and not env_val and not override and not isolated:
            env_val = os.environ.get(native_env[agent])
        resolved[agent] = Path(env_val).expanduser() if env_val else path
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


def load_config() -> Config:
    cache_dir = Path(
        _env("SESSIONDEX_CACHE_DIR", str(_default_cache_dir(_home())))
    ).expanduser()
    index_path = Path(_env("SESSIONDEX_INDEX", str(cache_dir / "index.sqlite"))).expanduser()
    return Config(
        index_path=index_path,
        cache_dir=cache_dir,
        host=_env("SESSIONDEX_HOST", "127.0.0.1"),
        port=int(_env("SESSIONDEX_PORT", "8765")),
        token=os.environ.get("SESSIONDEX_TOKEN") or None,
        scan_interval=int(_env("SESSIONDEX_SCAN_INTERVAL", "300")),
        providers=default_provider_paths(),
    )
