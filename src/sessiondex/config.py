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
Set ``[service] autostart = false`` (or ``SESSIONDEX_AUTOSTART=0``) to disable
OS login autostart registration.
"""
from __future__ import annotations

import ast
import json
import os
import re
import sys
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    from .archive.mounts import ArchiveMount

APP_NAME = "sessiondex"

_FALSE_STRINGS = {"0", "false", "no", "off", "disable", "disabled"}
_TRUE_STRINGS = {"1", "true", "yes", "on", "enable", "enabled"}

_PROVIDER_ENV_NAMES: dict[str, str] = {
    "claude": "SESSIONDEX_CLAUDE_DIR",
    "zcode": "SESSIONDEX_ZCODE_DB",
    "kimi": "SESSIONDEX_KIMI_DIR",
    "dsh": "SESSIONDEX_DSH_DIR",
    "qoder": "SESSIONDEX_QODER_DIR",
    "opencode": "SESSIONDEX_OPENCODE_DB",
    "antigravity": "SESSIONDEX_ANTIGRAVITY_DIR",
    "copilot": "SESSIONDEX_COPILOT_DIR",
}

_PROVIDER_NATIVE_ENV: dict[str, str] = {
    "claude": "CLAUDE_CONFIG_DIR",
    "opencode": "OPENCODE_DB",
    "copilot": "COPILOT_HOME",
}


@dataclass(frozen=True)
class ConfigKeySpec:
    """Schema metadata for one dotted configuration key (``section.field``)."""

    key: str
    section: str
    field: str
    kind: str  # "str" | "int" | "bool" | "path"
    env: str
    description: str
    native_env: str | None = None
    sensitive: bool = False
    nullable: bool = False
    min_value: int | None = None
    max_value: int | None = None
    restart_required: bool = True


CONFIG_SCHEMA: tuple[ConfigKeySpec, ...] = (
    ConfigKeySpec(
        key="server.host",
        section="server",
        field="host",
        kind="str",
        env="SESSIONDEX_HOST",
        description="Bind host for the local HTTP/Web/MCP server",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="server.port",
        section="server",
        field="port",
        kind="int",
        env="SESSIONDEX_PORT",
        description="Bind port for the local HTTP/Web/MCP server (1-65535)",
        min_value=1,
        max_value=65535,
        restart_required=True,
    ),
    ConfigKeySpec(
        key="server.scan_interval",
        section="server",
        field="scan_interval",
        kind="int",
        env="SESSIONDEX_SCAN_INTERVAL",
        description="Seconds between background index scans in `serve` (0 disables)",
        min_value=0,
        restart_required=True,
    ),
    ConfigKeySpec(
        key="server.token",
        section="server",
        field="token",
        kind="str",
        env="SESSIONDEX_TOKEN",
        description="Optional bearer token protecting REST API, Web UI APIs, and MCP",
        sensitive=True,
        nullable=True,
        restart_required=True,
    ),
    ConfigKeySpec(
        key="web.enabled",
        section="web",
        field="enabled",
        kind="bool",
        env="SESSIONDEX_WEB",
        description="Host the embedded local Web UI at /",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="service.autostart",
        section="service",
        field="autostart",
        kind="bool",
        env="SESSIONDEX_AUTOSTART",
        description="Register platform login autostart service (systemd / launchd / Windows)",
        restart_required=False,
    ),
    ConfigKeySpec(
        key="stats.large_cache_miss_tokens",
        section="stats",
        field="large_cache_miss_tokens",
        kind="int",
        env="SESSIONDEX_CACHE_MISS_THRESHOLD",
        description="Fresh prompt token threshold to flag a large cache miss event",
        min_value=0,
        restart_required=False,
    ),
    ConfigKeySpec(
        key="index.cache_dir",
        section="index",
        field="cache_dir",
        kind="path",
        env="SESSIONDEX_CACHE_DIR",
        description="Cache directory holding index, server state, and logs",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="index.path",
        section="index",
        field="path",
        kind="path",
        env="SESSIONDEX_INDEX",
        description="Path to the SQLite FTS5 index file",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="providers.claude",
        section="providers",
        field="claude",
        kind="path",
        env="SESSIONDEX_CLAUDE_DIR",
        native_env="CLAUDE_CONFIG_DIR",
        description="Claude Code storage directory (~/.claude)",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="providers.zcode",
        section="providers",
        field="zcode",
        kind="path",
        env="SESSIONDEX_ZCODE_DB",
        description="ZCode SQLite database path (~/.zcode/cli/db/db.sqlite)",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="providers.kimi",
        section="providers",
        field="kimi",
        kind="path",
        env="SESSIONDEX_KIMI_DIR",
        description="Kimi Code storage directory (~/.kimi-code)",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="providers.dsh",
        section="providers",
        field="dsh",
        kind="path",
        env="SESSIONDEX_DSH_DIR",
        description="dsh (DeepSeek CLI) storage directory (~/.dsh)",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="providers.qoder",
        section="providers",
        field="qoder",
        kind="path",
        env="SESSIONDEX_QODER_DIR",
        description="Qoder storage directory (~/.qoder-cn)",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="providers.opencode",
        section="providers",
        field="opencode",
        kind="path",
        env="SESSIONDEX_OPENCODE_DB",
        native_env="OPENCODE_DB",
        description="OpenCode SQLite database path",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="providers.antigravity",
        section="providers",
        field="antigravity",
        kind="path",
        env="SESSIONDEX_ANTIGRAVITY_DIR",
        description="Antigravity (agy) storage directory (~/.gemini/antigravity-cli)",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="providers.copilot",
        section="providers",
        field="copilot",
        kind="path",
        env="SESSIONDEX_COPILOT_DIR",
        native_env="COPILOT_HOME",
        description="Copilot CLI / VS Code Copilot storage root (~/.copilot)",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="archive.dir",
        section="archive",
        field="dir",
        kind="path",
        env="SESSIONDEX_ARCHIVE_DIR",
        description="Primary directory for lossless .sdx session archives",
        restart_required=True,
    ),
    ConfigKeySpec(
        key="archive.compression_level",
        section="archive",
        field="compression_level",
        kind="int",
        env="SESSIONDEX_ARCHIVE_COMPRESSION_LEVEL",
        description="Zstd compression level for .sdx archive bundles (1-22)",
        min_value=1,
        max_value=22,
        restart_required=False,
    ),
    ConfigKeySpec(
        key="archive.frame_target_kb",
        section="archive",
        field="frame_target_kb",
        kind="int",
        env="SESSIONDEX_ARCHIVE_FRAME_TARGET_KB",
        description="Target uncompressed Zstd frame size in KiB for O(1) random reads (64-16384)",
        min_value=64,
        max_value=16384,
        restart_required=False,
    ),
    ConfigKeySpec(
        key="archive.include_antigravity_db",
        section="archive",
        field="include_antigravity_db",
        kind="bool",
        env="SESSIONDEX_ARCHIVE_INCLUDE_ANTIGRAVITY_DB",
        description="Include Antigravity native SQLite .db files in .sdx archives (needed only for native agy -r restore)",
        restart_required=False,
    ),
    ConfigKeySpec(
        key="archive.include_opencode_events",
        section="archive",
        field="include_opencode_events",
        kind="bool",
        env="SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS",
        description="Include OpenCode streaming replay event/event_sequence tables in .sdx archives",
        restart_required=False,
    ),
    ConfigKeySpec(
        key="archive.include_kimi_server_events",
        section="archive",
        field="include_kimi_server_events",
        kind="bool",
        env="SESSIONDEX_ARCHIVE_INCLUDE_KIMI_SERVER_EVENTS",
        description="Include Kimi server/events SSE replay logs in .sdx archives",
        restart_required=False,
    ),
    ConfigKeySpec(
        key="archive.index_tool_output_cap",
        section="archive",
        field="index_tool_output_cap",
        kind="int",
        env="SESSIONDEX_ARCHIVE_INDEX_TOOL_OUTPUT_CAP",
        description="Max chars of archived tool output indexed into FTS5 (0 inherits TOOL_OUTPUT_CAP)",
        min_value=0,
        restart_required=False,
    ),
    ConfigKeySpec(
        key="archive.store_excerpt_cap",
        section="archive",
        field="store_excerpt_cap",
        kind="int",
        env="SESSIONDEX_ARCHIVE_STORE_EXCERPT_CAP",
        description="Max chars of archived message text stored as index excerpt (0 inherits TEXT_CAP)",
        min_value=0,
        restart_required=False,
    ),
)

CONFIG_SCHEMA_MAP: dict[str, ConfigKeySpec] = {spec.key: spec for spec in CONFIG_SCHEMA}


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
    autostart: bool = True
    archive_dir: Path | None = None
    archive_mounts: dict[str, Path] = field(default_factory=dict)
    archive_compression_level: int = 6
    archive_frame_target_kb: int = 1024
    archive_include_antigravity_db: bool = False
    archive_include_opencode_events: bool = False
    archive_include_kimi_server_events: bool = False
    archive_index_tool_output_cap: int = 0
    archive_store_excerpt_cap: int = 0

    def provider_path(self, agent: str) -> Path | None:
        return self.providers.get(agent)

    def effective_archive_dir(self) -> Path:
        """Return the primary archive root directory (explicit or platform default)."""
        if self.archive_dir is not None:
            return Path(self.archive_dir).expanduser()
        env_dir = os.environ.get("SESSIONDEX_ARCHIVE_DIR")
        if env_dir and env_dir.strip():
            return _expand_path(env_dir.strip())
        return _default_archive_dir(_home())

    def all_archive_roots(self) -> list[Path]:
        """Return all configured archive root paths, deduplicated by resolved path."""
        candidates: list[Path] = []
        if self.archive_dir is not None:
            candidates.append(Path(self.archive_dir).expanduser())
        else:
            env_dir = os.environ.get("SESSIONDEX_ARCHIVE_DIR")
            if env_dir and env_dir.strip():
                candidates.append(_expand_path(env_dir.strip()))
        for p in self.archive_mounts.values():
            candidates.append(Path(p).expanduser())

        seen: set[Path] = set()
        out: list[Path] = []
        for path in candidates:
            norm = path.resolve(strict=False)
            if norm in seen:
                continue
            seen.add(norm)
            out.append(path)
        return out

    def resolved_archive_mounts(self) -> list[ArchiveMount]:
        """Probe the primary archive dir and all configured extra mounts.

        Primary dir is probed with ``primary=True, removable=False``; extra
        mounts in ``archive_mounts`` are probed with ``removable=True``.
        Deduplicates by resolved path and (for online mounts) by ``mount_id``.
        """
        from .archive.mounts import probe_mount

        seen_paths: set[Path] = set()
        seen_online_ids: set[str] = set()
        out: list[ArchiveMount] = []

        primary_path: Path | None = None
        if self.archive_dir is not None:
            primary_path = Path(self.archive_dir).expanduser()
        else:
            env_dir = os.environ.get("SESSIONDEX_ARCHIVE_DIR")
            if env_dir and env_dir.strip():
                primary_path = _expand_path(env_dir.strip())

        if primary_path is not None:
            norm_p = primary_path.resolve(strict=False)
            seen_paths.add(norm_p)
            m = probe_mount(
                primary_path,
                fallback_id="primary",
                label="",
                removable=False,
                primary=True,
            )
            if m.online:
                seen_online_ids.add(m.mount_id)
            out.append(m)

        for name, raw_path in self.archive_mounts.items():
            mount_path = Path(raw_path).expanduser()
            norm_p = mount_path.resolve(strict=False)
            if norm_p in seen_paths:
                continue
            m = probe_mount(
                mount_path,
                fallback_id=str(name),
                label="",
                removable=True,
                primary=False,
            )
            if m.online and m.mount_id in seen_online_ids:
                seen_paths.add(norm_p)
                continue
            seen_paths.add(norm_p)
            if m.online:
                seen_online_ids.add(m.mount_id)
            out.append(m)

        return out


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


def _strip_toml_comment(text: str) -> str:
    """Strip a trailing ``#`` comment outside single/double quotes."""
    in_quote: str | None = None
    escaped = False
    for idx, ch in enumerate(text):
        if in_quote is not None:
            if escaped:
                escaped = False
            elif ch == "\\" and in_quote == '"':
                escaped = True
            elif ch == in_quote:
                in_quote = None
        else:
            if ch in ('"', "'"):
                in_quote = ch
            elif ch == "#":
                return text[:idx].rstrip()
    return text.rstrip()


def _bracket_balance(text: str) -> int:
    """Return net ``[`` minus ``]`` count outside quotes."""
    depth = 0
    in_quote: str | None = None
    escaped = False
    for ch in text:
        if in_quote is not None:
            if escaped:
                escaped = False
            elif ch == "\\" and in_quote == '"':
                escaped = True
            elif ch == in_quote:
                in_quote = None
        else:
            if ch in ('"', "'"):
                in_quote = ch
            elif ch == "[":
                depth += 1
            elif ch == "]":
                depth -= 1
    return depth


def _parse_toml_array(raw: str) -> list[Any]:
    """Parse a TOML basic/string array literal (including multi-line & trailing commas)."""
    cleaned = raw.strip()
    try:
        val = ast.literal_eval(cleaned)
        if isinstance(val, list):
            return val
    except (SyntaxError, ValueError):
        pass
    if not (cleaned.startswith("[") and cleaned.endswith("]")):
        raise ValueError(f"invalid TOML array: {raw!r}")
    inner = cleaned[1:-1].strip()
    if not inner:
        return []
    items: list[Any] = []
    buf: list[str] = []
    in_quote: str | None = None
    escaped = False
    for ch in inner:
        if in_quote is not None:
            buf.append(ch)
            if escaped:
                escaped = False
            elif ch == "\\" and in_quote == '"':
                escaped = True
            elif ch == in_quote:
                in_quote = None
        else:
            if ch in ('"', "'"):
                in_quote = ch
                buf.append(ch)
            elif ch == ",":
                tok = "".join(buf).strip()
                buf = []
                if tok:
                    items.append(_parse_toml_scalar(tok))
            else:
                buf.append(ch)
    tail = "".join(buf).strip()
    if tail:
        items.append(_parse_toml_scalar(tail))
    return items


def _parse_toml_scalar(val: str) -> Any:
    val = val.strip()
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
            return ast.literal_eval(raw_val)
        except (SyntaxError, ValueError):
            return raw_val.strip(q)
    raw_val = _strip_toml_comment(val).strip()
    low = raw_val.lower()
    if low == "true":
        return True
    if low == "false":
        return False
    if re.fullmatch(r"[+-]?\d+", raw_val):
        return int(raw_val)
    return raw_val


def _parse_toml_fallback(text: str) -> dict[str, Any]:
    """Minimal TOML subset parser for Python 3.10 without tomllib/tomli."""
    data: dict[str, Any] = {}
    current: dict[str, Any] = data
    lines = text.splitlines()
    i = 0
    while i < len(lines):
        line = lines[i].strip()
        i += 1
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
        if val.startswith("["):
            parts = [_strip_toml_comment(val)]
            depth = _bracket_balance(parts[0])
            while depth > 0 and i < len(lines):
                nxt_line = _strip_toml_comment(lines[i].strip())
                i += 1
                if nxt_line:
                    parts.append(nxt_line)
                    depth += _bracket_balance(nxt_line)
            if depth != 0:
                raise ValueError(f"unterminated TOML array for key {key!r}")
            current[key] = _parse_toml_array(" ".join(parts))
        else:
            current[key] = _parse_toml_scalar(val)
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


def resolve_config_path(config_path: Path | str | None = None) -> Path:
    """Return the target config.toml path (explicit argument or platform default)."""
    if config_path:
        return _expand_path(str(config_path))
    return default_config_path()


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


def _base_provider_paths() -> dict[str, Path]:
    home = _home()
    isolated = bool(os.environ.get("SESSIONDEX_FAKE_HOME"))
    override = os.environ.get("SESSIONDEX_PROVIDERS_DIR")
    xdg_data = None if (isolated or override) else os.environ.get("XDG_DATA_HOME")
    opencode_base = Path(xdg_data).expanduser() if xdg_data else home / ".local" / "share"
    if override:  # tests / multi-machine setups: SESSIONDEX_PROVIDERS_DIR=<root>
        root = Path(override).expanduser()
        return {
            "claude": root / "claude",
            "zcode": root / "zcode" / "db.sqlite",
            "kimi": root / "kimi",
            "dsh": root / "dsh",
            "qoder": root / "qoder",
            "opencode": root / "opencode" / "opencode.db",
            "antigravity": root / "antigravity",
            "copilot": root / "copilot",
        }
    return {
        "claude": home / ".claude",
        "zcode": home / ".zcode" / "cli" / "db" / "db.sqlite",
        "kimi": home / ".kimi-code",
        "dsh": home / ".dsh",
        "qoder": home / ".qoder-cn",
        "opencode": opencode_base / "opencode" / "opencode.db",
        "antigravity": home / ".gemini" / "antigravity-cli",
        "copilot": home / ".copilot",
    }


def default_provider_paths(
    config_providers: dict[str, Any] | None = None,
) -> dict[str, Path]:
    """Default session-storage locations for each supported agent."""
    isolated = bool(os.environ.get("SESSIONDEX_FAKE_HOME"))
    override = os.environ.get("SESSIONDEX_PROVIDERS_DIR")
    paths = _base_provider_paths()
    resolved: dict[str, Path] = {}
    cfg_map = config_providers if isinstance(config_providers, dict) else {}
    for agent, path in paths.items():
        env_val = os.environ.get(_PROVIDER_ENV_NAMES[agent])
        if env_val:
            resolved[agent] = Path(env_val).expanduser()
            continue
        cfg_val = cfg_map.get(agent)
        if isinstance(cfg_val, str) and cfg_val.strip() and not override:
            resolved[agent] = _expand_path(cfg_val.strip())
            continue
        if agent in _PROVIDER_NATIVE_ENV and not override and not isolated:
            nat = os.environ.get(_PROVIDER_NATIVE_ENV[agent])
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


def _default_archive_dir(home: Path, platform: str | None = None) -> Path:
    platform = sys.platform if platform is None else platform
    isolated = bool(os.environ.get("SESSIONDEX_FAKE_HOME"))
    if platform.startswith("win"):
        configured = None if isolated else os.environ.get("LOCALAPPDATA")
        base = Path(configured).expanduser() if configured else home / "AppData" / "Local"
    else:
        configured = None if isolated else os.environ.get("XDG_DATA_HOME")
        base = Path(configured).expanduser() if configured else home / ".local" / "share"
    return base / APP_NAME / "archive"


def default_archive_dir() -> Path:
    """Platform default primary archive root directory."""
    return _default_archive_dir(_home())


def _unique_mount_name(base: str, existing: dict[str, Path]) -> str:
    cleaned = re.sub(r"[^A-Za-z0-9_-]+", "_", base).strip("_") or "mount"
    if cleaned not in existing:
        return cleaned
    idx = 2
    while f"{cleaned}_{idx}" in existing:
        idx += 1
    return f"{cleaned}_{idx}"


def _split_posix_colons(chunk: str) -> list[str]:
    """Split *chunk* on ``:`` while preserving Windows drive prefixes (``C:/`` or ``name=C:\\``)."""
    parts: list[str] = []
    start = 0
    for idx, ch in enumerate(chunk):
        if ch != ":":
            continue
        rel = idx - start
        is_drive = (
            rel >= 1
            and chunk[idx - 1].isalpha()
            and (rel == 1 or chunk[idx - 2] in ("=", " ", "\t"))
            and idx + 1 < len(chunk)
            and chunk[idx + 1] in ("/", "\\")
        )
        if is_drive:
            continue
        parts.append(chunk[start:idx])
        start = idx + 1
    parts.append(chunk[start:])
    return parts


def _parse_archive_mounts_env(raw: str) -> dict[str, Path]:
    """Parse ``SESSIONDEX_ARCHIVE_MOUNTS`` (``os.pathsep`` or comma-separated ``name=path`` / ``path``)."""
    mounts: dict[str, Path] = {}
    if not raw or not raw.strip():
        return mounts
    tokens: list[str] = []
    for comma_chunk in raw.split(","):
        if os.pathsep == ":":
            tokens.extend(_split_posix_colons(comma_chunk))
        else:
            tokens.extend(comma_chunk.split(os.pathsep))
    for tok in tokens:
        item = tok.strip()
        if not item:
            continue
        if "=" in item:
            name_part, path_part = item.split("=", 1)
            name = name_part.strip()
            path_str = path_part.strip()
            if not path_str:
                continue
            p = _expand_path(path_str)
            eff_name = name or _unique_mount_name(p.name or "mount", mounts)
            mounts[eff_name] = p
        else:
            p = _expand_path(item)
            eff_name = _unique_mount_name(p.name or "mount", mounts)
            mounts[eff_name] = p
    return mounts


def _parse_archive_mounts_file(archive_sec: dict[str, Any]) -> dict[str, Path]:
    """Extract extra archive mounts from ``[archive.mounts]`` table or ``[archive] mounts = [...]``."""
    mounts: dict[str, Path] = {}
    raw_mounts = archive_sec.get("mounts")
    if isinstance(raw_mounts, dict):
        for k, v in raw_mounts.items():
            if isinstance(v, str) and v.strip():
                name = str(k).strip() or _unique_mount_name(Path(v.strip()).name or "mount", mounts)
                mounts[name] = _expand_path(v.strip())
    elif isinstance(raw_mounts, list):
        for entry in raw_mounts:
            if isinstance(entry, str) and entry.strip():
                s = entry.strip()
                if "=" in s and not s.startswith(("/", "\\", "~")):
                    name_part, path_part = s.split("=", 1)
                    p = _expand_path(path_part.strip())
                    name = name_part.strip() or _unique_mount_name(p.name or "mount", mounts)
                    mounts[name] = p
                else:
                    p = _expand_path(s)
                    name = _unique_mount_name(p.name or "mount", mounts)
                    mounts[name] = p
    return mounts


def render_default_config(
    *,
    web_enabled: bool = True,
    autostart: bool = True,
    host: str = "127.0.0.1",
    port: int = 8765,
    scan_interval: int = 300,
) -> str:
    """Return a documented starter ``config.toml``."""
    web_val = "true" if web_enabled else "false"
    autostart_val = "true" if autostart else "false"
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
        "[service]\n"
        "# Automatically start the local background service on OS login (systemd / launchd / Windows)\n"
        f"autostart = {autostart_val}\n\n"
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
        '# copilot = "~/.copilot"\n\n'
        "[archive]\n"
        '# dir = "~/.local/share/sessiondex/archive"\n'
        "# compression_level = 6\n"
        "# frame_target_kb = 1024\n"
        "# include_antigravity_db = false\n"
        "# include_opencode_events = false\n"
        "# include_kimi_server_events = false\n"
        "# index_tool_output_cap = 0  # 0 inherits TOOL_OUTPUT_CAP\n"
        "# store_excerpt_cap = 0      # 0 inherits TEXT_CAP\n\n"
        "[archive.mounts]\n"
        "# Extra or removable cold archive mounts (identified by .sessiondex-archive.json)\n"
        '# cold_hdd = "/Volumes/ColdDrive/sessiondex-archive"\n'
    )


def write_default_config(
    path: Path | str | None = None,
    *,
    web_enabled: bool = True,
    autostart: bool = True,
    host: str = "127.0.0.1",
    port: int = 8765,
    scan_interval: int = 300,
    overwrite: bool = False,
) -> Path:
    """Create a starter ``config.toml`` at *path* (or the platform default)."""
    target = resolve_config_path(path)
    if target.exists() and not overwrite:
        raise FileExistsError(f"config file already exists: {target}")
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(
        render_default_config(
            web_enabled=web_enabled,
            autostart=autostart,
            host=host,
            port=port,
            scan_interval=scan_interval,
        ),
        encoding="utf-8",
    )
    return target


def _extract_autostart_raw(
    service_sec: dict[str, Any],
    server_sec: dict[str, Any],
    file_cfg: dict[str, Any],
) -> tuple[Any, bool]:
    if "autostart" in service_sec:
        return service_sec.get("autostart"), True
    if "autostart" in server_sec:
        return server_sec.get("autostart"), True
    auto_sec = file_cfg.get("autostart")
    if isinstance(auto_sec, dict) and "enabled" in auto_sec:
        return auto_sec.get("enabled"), True
    return None, False


def load_config(config_path: Path | str | None = None) -> Config:
    cfg_path = resolve_config_path(config_path)
    file_cfg = _read_config_file(cfg_path)
    server_sec = file_cfg.get("server") if isinstance(file_cfg.get("server"), dict) else {}
    web_sec = file_cfg.get("web") if isinstance(file_cfg.get("web"), dict) else {}
    service_sec = file_cfg.get("service") if isinstance(file_cfg.get("service"), dict) else {}
    stats_sec = file_cfg.get("stats") if isinstance(file_cfg.get("stats"), dict) else {}
    index_sec = file_cfg.get("index") if isinstance(file_cfg.get("index"), dict) else {}
    providers_sec = (
        file_cfg.get("providers") if isinstance(file_cfg.get("providers"), dict) else {}
    )
    archive_sec = (
        file_cfg.get("archive") if isinstance(file_cfg.get("archive"), dict) else {}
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

    cfg_auto_raw, _ = _extract_autostart_raw(service_sec, server_sec, file_cfg)
    autostart_from_file = _parse_bool(cfg_auto_raw, True)
    env_autostart = os.environ.get("SESSIONDEX_AUTOSTART")
    autostart = (
        _parse_bool(env_autostart, autostart_from_file)
        if env_autostart
        else autostart_from_file
    )

    cfg_cm_thr = stats_sec.get("large_cache_miss_tokens")
    default_cm_thr = (
        str(cfg_cm_thr)
        if isinstance(cfg_cm_thr, int) and not isinstance(cfg_cm_thr, bool)
        else "20000"
    )
    cache_miss_threshold = int(_env("SESSIONDEX_CACHE_MISS_THRESHOLD", default_cm_thr))

    # [archive] settings
    cfg_arch_dir_raw = archive_sec.get("dir")
    default_arch_dir = (
        _expand_path(cfg_arch_dir_raw.strip())
        if isinstance(cfg_arch_dir_raw, str) and cfg_arch_dir_raw.strip()
        else _default_archive_dir(_home())
    )
    archive_dir = Path(_env("SESSIONDEX_ARCHIVE_DIR", str(default_arch_dir))).expanduser()

    env_arch_mounts = os.environ.get("SESSIONDEX_ARCHIVE_MOUNTS")
    if env_arch_mounts and env_arch_mounts.strip():
        archive_mounts = _parse_archive_mounts_env(env_arch_mounts)
    else:
        archive_mounts = _parse_archive_mounts_file(archive_sec)

    cfg_comp = archive_sec.get("compression_level")
    default_comp = (
        str(cfg_comp)
        if isinstance(cfg_comp, int) and not isinstance(cfg_comp, bool)
        else "6"
    )
    archive_compression_level = int(_env("SESSIONDEX_ARCHIVE_COMPRESSION_LEVEL", default_comp))

    cfg_frame = archive_sec.get("frame_target_kb")
    default_frame = (
        str(cfg_frame)
        if isinstance(cfg_frame, int) and not isinstance(cfg_frame, bool)
        else "1024"
    )
    archive_frame_target_kb = int(_env("SESSIONDEX_ARCHIVE_FRAME_TARGET_KB", default_frame))

    ag_db_file = _parse_bool(archive_sec.get("include_antigravity_db"), False)
    env_ag_db = os.environ.get("SESSIONDEX_ARCHIVE_INCLUDE_ANTIGRAVITY_DB")
    archive_include_antigravity_db = (
        _parse_bool(env_ag_db, ag_db_file) if env_ag_db else ag_db_file
    )

    oc_ev_file = _parse_bool(archive_sec.get("include_opencode_events"), False)
    env_oc_ev = os.environ.get("SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS")
    archive_include_opencode_events = (
        _parse_bool(env_oc_ev, oc_ev_file) if env_oc_ev else oc_ev_file
    )

    kimi_ev_file = _parse_bool(archive_sec.get("include_kimi_server_events"), False)
    env_kimi_ev = os.environ.get("SESSIONDEX_ARCHIVE_INCLUDE_KIMI_SERVER_EVENTS")
    archive_include_kimi_server_events = (
        _parse_bool(env_kimi_ev, kimi_ev_file) if env_kimi_ev else kimi_ev_file
    )

    cfg_tool_cap = archive_sec.get("index_tool_output_cap")
    default_tool_cap = (
        str(cfg_tool_cap)
        if isinstance(cfg_tool_cap, int) and not isinstance(cfg_tool_cap, bool)
        else "0"
    )
    archive_index_tool_output_cap = max(
        0, int(_env("SESSIONDEX_ARCHIVE_INDEX_TOOL_OUTPUT_CAP", default_tool_cap))
    )

    cfg_excerpt_cap = archive_sec.get("store_excerpt_cap")
    default_excerpt_cap = (
        str(cfg_excerpt_cap)
        if isinstance(cfg_excerpt_cap, int) and not isinstance(cfg_excerpt_cap, bool)
        else "0"
    )
    archive_store_excerpt_cap = max(
        0, int(_env("SESSIONDEX_ARCHIVE_STORE_EXCERPT_CAP", default_excerpt_cap))
    )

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
        autostart=autostart,
        archive_dir=archive_dir,
        archive_mounts=archive_mounts,
        archive_compression_level=archive_compression_level,
        archive_frame_target_kb=archive_frame_target_kb,
        archive_include_antigravity_db=archive_include_antigravity_db,
        archive_include_opencode_events=archive_include_opencode_events,
        archive_include_kimi_server_events=archive_include_kimi_server_events,
        archive_index_tool_output_cap=archive_index_tool_output_cap,
        archive_store_excerpt_cap=archive_store_excerpt_cap,
    )


# -- Git-style single-key config inspection & comment-preserving TOML editor --


def get_key_spec(key: str) -> ConfigKeySpec:
    """Resolve a dotted config key to its schema spec or raise KeyError."""
    norm = key.strip()
    spec = CONFIG_SCHEMA_MAP.get(norm)
    if spec is None:
        valid = ", ".join(s.key for s in CONFIG_SCHEMA)
        raise KeyError(f"unknown config key {key!r}. Valid keys: {valid}")
    return spec


def coerce_config_value(key: str, raw: Any) -> Any:
    """Validate and coerce *raw* to the typed value for *key*.

    Returns ``None`` for nullable keys (e.g. ``server.token``) when given ``None``
    or an empty string so callers can cleanly unset them.
    """
    spec = get_key_spec(key)
    if spec.kind == "bool":
        if isinstance(raw, str) and not raw.strip():
            raise ValueError(f"{spec.key} requires a boolean value (true/false)")
        return _parse_bool(raw, True)
    if spec.kind == "int":
        if isinstance(raw, bool):
            raise ValueError(f"{spec.key} requires an integer, got boolean {raw!r}")
        try:
            if isinstance(raw, int):
                val = raw
            else:
                s = str(raw).strip()
                if not re.fullmatch(r"[+-]?\d+", s):
                    raise ValueError
                val = int(s)
        except (ValueError, TypeError):
            raise ValueError(f"{spec.key} requires an integer value, got {raw!r}") from None
        if spec.min_value is not None and val < spec.min_value:
            raise ValueError(f"{spec.key} must be >= {spec.min_value}, got {val}")
        if spec.max_value is not None and val > spec.max_value:
            raise ValueError(f"{spec.key} must be <= {spec.max_value}, got {val}")
        return val
    if spec.kind in ("str", "path"):
        if raw is None:
            if spec.nullable:
                return None
            raise ValueError(f"{spec.key} cannot be empty")
        s = str(raw).strip()
        if not s:
            if spec.nullable:
                return None
            raise ValueError(f"{spec.key} cannot be empty")
        return s
    raise ValueError(f"unsupported config kind {spec.kind!r}")


def format_scalar(value: Any, *, kind: str | None = None) -> str:
    """Format a resolved config value as a clean git-config style scalar string."""
    if value is None:
        return ""
    if kind == "bool" or isinstance(value, bool):
        return "true" if value else "false"
    return str(value)


def _format_toml_value(value: Any, kind: str) -> str:
    if kind == "bool":
        return "true" if bool(value) else "false"
    if kind == "int":
        return str(int(value))
    # JSON string escaping is valid TOML basic string escaping (handles Windows backslashes safely)
    return json.dumps(str(value), ensure_ascii=False)


def _split_inline_comment(rhs: str) -> tuple[str, str]:
    """Split a TOML value line's RHS into (value_part, trailing_comment_with_ws)."""
    in_quote: str | None = None
    escaped = False
    for idx, ch in enumerate(rhs):
        if in_quote is not None:
            if escaped:
                escaped = False
            elif ch == "\\" and in_quote == '"':
                escaped = True
            elif ch == in_quote:
                in_quote = None
        else:
            if ch in ('"', "'"):
                in_quote = ch
            elif ch == "#":
                # Keep preceding whitespace with the comment
                ws_start = idx
                while ws_start > 0 and rhs[ws_start - 1] in (" ", "\t"):
                    ws_start -= 1
                return rhs[:ws_start], rhs[ws_start:]
    return rhs.rstrip(), ""


_SECTION_HEADER_RE = re.compile(r"^\s*\[([^\[\]]+)\]\s*(?:#.*)?$")
_KEY_ASSIGN_RE = re.compile(r'^(\s*)(?:"([^"]+)"|\'([^\']+)\'|([A-Za-z0-9_-]+))(\s*=\s*)(.*)$')


def _parse_section_name(line: str) -> str | None:
    m = _SECTION_HEADER_RE.match(line)
    if not m:
        return None
    parts = [p.strip().strip('"').strip("'") for p in m.group(1).split(".")]
    return ".".join(parts)


def _match_key_line(line: str, field: str) -> re.Match[str] | None:
    m = _KEY_ASSIGN_RE.match(line)
    if not m:
        return None
    found = m.group(2) or m.group(3) or m.group(4)
    return m if found == field else None


def _edit_toml_key(
    text: str,
    section: str,
    field: str,
    formatted_val: str | None,
) -> tuple[str, bool]:
    """Set (or remove when *formatted_val* is ``None``) ``[section] field`` in TOML text.

    Preserves unrelated sections, ordering, and comments.
    Returns ``(new_text, changed_or_existed)``.
    """
    lines = text.splitlines()
    sec_start: int | None = None
    sec_end = len(lines)
    current_sec: str | None = None

    for idx, line in enumerate(lines):
        parsed_sec = _parse_section_name(line)
        if parsed_sec is not None:
            if current_sec == section:
                sec_end = idx
                break
            current_sec = parsed_sec
            if parsed_sec == section:
                sec_start = idx

    if formatted_val is None:
        # UNSET: remove active assignment lines for `field` inside `[section]`
        if sec_start is None:
            return text, False
        removed = False
        new_lines: list[str] = []
        for idx, line in enumerate(lines):
            if sec_start < idx < sec_end and _match_key_line(line, field):
                removed = True
                continue
            new_lines.append(line)
        if not removed:
            return text, False
        out = "\n".join(new_lines)
        return (out + "\n") if (out and not out.endswith("\n")) else out, True

    # SET: update existing line in-place or insert inside [section] (or append new [section])
    if sec_start is not None:
        for idx in range(sec_start + 1, sec_end):
            m = _match_key_line(lines[idx], field)
            if m is not None:
                indent = m.group(1)
                _, comment = _split_inline_comment(m.group(6))
                lines[idx] = f"{indent}{field} = {formatted_val}{comment}"
                return "\n".join(lines) + "\n", True
        # Insert before trailing blank lines of the section
        insert_at = sec_end
        while insert_at > sec_start + 1 and not lines[insert_at - 1].strip():
            insert_at -= 1
        lines.insert(insert_at, f"{field} = {formatted_val}")
        return "\n".join(lines) + "\n", True

    # Section doesn't exist yet — append cleanly
    while lines and not lines[-1].strip():
        lines.pop()
    if lines:
        lines.append("")
    lines.append(f"[{section}]")
    lines.append(f"{field} = {formatted_val}")
    return "\n".join(lines) + "\n", True


def _write_toml_atomic(path: Path, text: str, *, restrict_perms: bool = False) -> None:
    # Validate round-trip before touching disk
    _loads_toml(text)
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(f".{path.name}.tmp.{os.getpid()}")
    tmp.write_text(text, encoding="utf-8")
    if restrict_perms and os.name != "nt":
        try:
            os.chmod(tmp, 0o600)
        except OSError:
            pass
    tmp.replace(path)


def inspect_config(
    config_path: Path | str | None = None,
    *,
    include_secrets: bool = False,
) -> dict[str, Any]:
    """Return full resolved config with per-key defaults, file values, and origin sources."""
    cfg_path = resolve_config_path(config_path)
    exists = cfg_path.is_file()
    file_cfg = _read_config_file(cfg_path)
    cfg = load_config(cfg_path)

    server_sec = file_cfg.get("server") if isinstance(file_cfg.get("server"), dict) else {}
    web_sec = file_cfg.get("web") if isinstance(file_cfg.get("web"), dict) else {}
    service_sec = file_cfg.get("service") if isinstance(file_cfg.get("service"), dict) else {}
    stats_sec = file_cfg.get("stats") if isinstance(file_cfg.get("stats"), dict) else {}
    index_sec = file_cfg.get("index") if isinstance(file_cfg.get("index"), dict) else {}
    providers_sec = (
        file_cfg.get("providers") if isinstance(file_cfg.get("providers"), dict) else {}
    )
    archive_sec = (
        file_cfg.get("archive") if isinstance(file_cfg.get("archive"), dict) else {}
    )

    file_origin = f"file:{cfg_path}"
    default_cache = _default_cache_dir(_home())
    default_index = cfg.cache_dir / "index.sqlite"
    default_archive = _default_archive_dir(_home())
    base_providers = _base_provider_paths()
    override_dir = os.environ.get("SESSIONDEX_PROVIDERS_DIR")
    isolated = bool(os.environ.get("SESSIONDEX_FAKE_HOME"))

    def _entry(
        key: str,
        value: Any,
        default: Any,
        file_value: Any,
        source: str,
    ) -> dict[str, Any]:
        spec = CONFIG_SCHEMA_MAP[key]
        display_val = value
        display_file = file_value
        if spec.sensitive and not include_secrets:
            display_val = "********" if value else None
            display_file = "********" if file_value else None
        return {
            "key": spec.key,
            "section": spec.section,
            "field": spec.field,
            "type": spec.kind,
            "value": display_val,
            "default": default,
            "file_value": display_file,
            "source": source,
            "env": spec.env,
            "native_env": spec.native_env,
            "description": spec.description,
            "sensitive": spec.sensitive,
            "nullable": spec.nullable,
            "min_value": spec.min_value,
            "max_value": spec.max_value,
            "restart_required": spec.restart_required,
        }

    entries: list[dict[str, Any]] = []

    # server.host
    f_host = server_sec.get("host") if isinstance(server_sec.get("host"), str) and server_sec.get("host").strip() else None
    s_host = "env:SESSIONDEX_HOST" if os.environ.get("SESSIONDEX_HOST") else (file_origin if f_host is not None else "default")
    entries.append(_entry("server.host", cfg.host, "127.0.0.1", f_host, s_host))

    # server.port
    raw_port = server_sec.get("port")
    f_port = raw_port if isinstance(raw_port, int) and not isinstance(raw_port, bool) else None
    s_port = "env:SESSIONDEX_PORT" if os.environ.get("SESSIONDEX_PORT") else (file_origin if f_port is not None else "default")
    entries.append(_entry("server.port", cfg.port, 8765, f_port, s_port))

    # server.scan_interval
    raw_iv = server_sec.get("scan_interval")
    f_iv = raw_iv if isinstance(raw_iv, int) and not isinstance(raw_iv, bool) else None
    s_iv = "env:SESSIONDEX_SCAN_INTERVAL" if os.environ.get("SESSIONDEX_SCAN_INTERVAL") else (file_origin if f_iv is not None else "default")
    entries.append(_entry("server.scan_interval", cfg.scan_interval, 300, f_iv, s_iv))

    # server.token
    raw_tok = server_sec.get("token")
    f_tok = raw_tok.strip() if isinstance(raw_tok, str) and raw_tok.strip() else None
    s_tok = "env:SESSIONDEX_TOKEN" if os.environ.get("SESSIONDEX_TOKEN") else (file_origin if f_tok is not None else "default")
    entries.append(_entry("server.token", cfg.token, None, f_tok, s_tok))

    # web.enabled
    has_f_web = "enabled" in web_sec or "web" in server_sec
    f_web = _parse_bool(web_sec.get("enabled") if "enabled" in web_sec else server_sec.get("web"), True) if has_f_web else None
    s_web = "env:SESSIONDEX_WEB" if os.environ.get("SESSIONDEX_WEB") else (file_origin if has_f_web else "default")
    entries.append(_entry("web.enabled", cfg.web_enabled, True, f_web, s_web))

    # service.autostart
    raw_auto, has_f_auto = _extract_autostart_raw(service_sec, server_sec, file_cfg)
    f_auto = _parse_bool(raw_auto, True) if has_f_auto else None
    s_auto = "env:SESSIONDEX_AUTOSTART" if os.environ.get("SESSIONDEX_AUTOSTART") else (file_origin if has_f_auto else "default")
    entries.append(_entry("service.autostart", cfg.autostart, True, f_auto, s_auto))

    # stats.large_cache_miss_tokens
    raw_cm = stats_sec.get("large_cache_miss_tokens")
    f_cm = raw_cm if isinstance(raw_cm, int) and not isinstance(raw_cm, bool) else None
    s_cm = "env:SESSIONDEX_CACHE_MISS_THRESHOLD" if os.environ.get("SESSIONDEX_CACHE_MISS_THRESHOLD") else (file_origin if f_cm is not None else "default")
    entries.append(_entry("stats.large_cache_miss_tokens", cfg.cache_miss_threshold, 20000, f_cm, s_cm))

    # index.cache_dir
    raw_cd = index_sec.get("cache_dir")
    f_cd = raw_cd.strip() if isinstance(raw_cd, str) and raw_cd.strip() else None
    s_cd = "env:SESSIONDEX_CACHE_DIR" if os.environ.get("SESSIONDEX_CACHE_DIR") else (file_origin if f_cd is not None else "default")
    entries.append(_entry("index.cache_dir", str(cfg.cache_dir), str(default_cache), f_cd, s_cd))

    # index.path
    raw_ip = index_sec.get("path")
    f_ip = raw_ip.strip() if isinstance(raw_ip, str) and raw_ip.strip() else None
    s_ip = "env:SESSIONDEX_INDEX" if os.environ.get("SESSIONDEX_INDEX") else (file_origin if f_ip is not None else "default")
    entries.append(_entry("index.path", str(cfg.index_path), str(default_index), f_ip, s_ip))

    # providers.*
    for agent, env_name in _PROVIDER_ENV_NAMES.items():
        key = f"providers.{agent}"
        raw_p = providers_sec.get(agent)
        f_p = raw_p.strip() if isinstance(raw_p, str) and raw_p.strip() else None
        nat_env = _PROVIDER_NATIVE_ENV.get(agent)
        if os.environ.get(env_name):
            src = f"env:{env_name}"
        elif override_dir:
            src = "env:SESSIONDEX_PROVIDERS_DIR"
        elif f_p is not None:
            src = file_origin
        elif nat_env and not isolated and os.environ.get(nat_env):
            src = f"env:{nat_env}"
        else:
            src = "default"
        entries.append(
            _entry(key, str(cfg.providers[agent]), str(base_providers[agent]), f_p, src)
        )

    # archive.*
    raw_adir = archive_sec.get("dir")
    f_adir = raw_adir.strip() if isinstance(raw_adir, str) and raw_adir.strip() else None
    s_adir = "env:SESSIONDEX_ARCHIVE_DIR" if os.environ.get("SESSIONDEX_ARCHIVE_DIR") else (file_origin if f_adir is not None else "default")
    entries.append(_entry("archive.dir", str(cfg.effective_archive_dir()), str(default_archive), f_adir, s_adir))

    raw_comp = archive_sec.get("compression_level")
    f_comp = raw_comp if isinstance(raw_comp, int) and not isinstance(raw_comp, bool) else None
    s_comp = "env:SESSIONDEX_ARCHIVE_COMPRESSION_LEVEL" if os.environ.get("SESSIONDEX_ARCHIVE_COMPRESSION_LEVEL") else (file_origin if f_comp is not None else "default")
    entries.append(_entry("archive.compression_level", cfg.archive_compression_level, 6, f_comp, s_comp))

    raw_frame = archive_sec.get("frame_target_kb")
    f_frame = raw_frame if isinstance(raw_frame, int) and not isinstance(raw_frame, bool) else None
    s_frame = "env:SESSIONDEX_ARCHIVE_FRAME_TARGET_KB" if os.environ.get("SESSIONDEX_ARCHIVE_FRAME_TARGET_KB") else (file_origin if f_frame is not None else "default")
    entries.append(_entry("archive.frame_target_kb", cfg.archive_frame_target_kb, 1024, f_frame, s_frame))

    has_f_agdb = "include_antigravity_db" in archive_sec
    f_agdb = _parse_bool(archive_sec.get("include_antigravity_db"), False) if has_f_agdb else None
    s_agdb = "env:SESSIONDEX_ARCHIVE_INCLUDE_ANTIGRAVITY_DB" if os.environ.get("SESSIONDEX_ARCHIVE_INCLUDE_ANTIGRAVITY_DB") else (file_origin if has_f_agdb else "default")
    entries.append(_entry("archive.include_antigravity_db", cfg.archive_include_antigravity_db, False, f_agdb, s_agdb))

    has_f_ocev = "include_opencode_events" in archive_sec
    f_ocev = _parse_bool(archive_sec.get("include_opencode_events"), False) if has_f_ocev else None
    s_ocev = "env:SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS" if os.environ.get("SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS") else (file_origin if has_f_ocev else "default")
    entries.append(_entry("archive.include_opencode_events", cfg.archive_include_opencode_events, False, f_ocev, s_ocev))

    has_f_kimiev = "include_kimi_server_events" in archive_sec
    f_kimiev = _parse_bool(archive_sec.get("include_kimi_server_events"), False) if has_f_kimiev else None
    s_kimiev = "env:SESSIONDEX_ARCHIVE_INCLUDE_KIMI_SERVER_EVENTS" if os.environ.get("SESSIONDEX_ARCHIVE_INCLUDE_KIMI_SERVER_EVENTS") else (file_origin if has_f_kimiev else "default")
    entries.append(_entry("archive.include_kimi_server_events", cfg.archive_include_kimi_server_events, False, f_kimiev, s_kimiev))

    raw_tcap = archive_sec.get("index_tool_output_cap")
    f_tcap = raw_tcap if isinstance(raw_tcap, int) and not isinstance(raw_tcap, bool) else None
    s_tcap = "env:SESSIONDEX_ARCHIVE_INDEX_TOOL_OUTPUT_CAP" if os.environ.get("SESSIONDEX_ARCHIVE_INDEX_TOOL_OUTPUT_CAP") else (file_origin if f_tcap is not None else "default")
    entries.append(_entry("archive.index_tool_output_cap", cfg.archive_index_tool_output_cap, 0, f_tcap, s_tcap))

    raw_ecap = archive_sec.get("store_excerpt_cap")
    f_ecap = raw_ecap if isinstance(raw_ecap, int) and not isinstance(raw_ecap, bool) else None
    s_ecap = "env:SESSIONDEX_ARCHIVE_STORE_EXCERPT_CAP" if os.environ.get("SESSIONDEX_ARCHIVE_STORE_EXCERPT_CAP") else (file_origin if f_ecap is not None else "default")
    entries.append(_entry("archive.store_excerpt_cap", cfg.archive_store_excerpt_cap, 0, f_ecap, s_ecap))

    return {
        "config_path": str(cfg_path),
        "config_exists": exists,
        "server": {
            "host": cfg.host,
            "port": cfg.port,
            "scan_interval": cfg.scan_interval,
            "token_set": bool(cfg.token),
        },
        "web": {
            "enabled": cfg.web_enabled,
        },
        "service": {
            "autostart": cfg.autostart,
        },
        "stats": {
            "large_cache_miss_tokens": cfg.cache_miss_threshold,
        },
        "index": {
            "cache_dir": str(cfg.cache_dir),
            "path": str(cfg.index_path),
        },
        "providers": {k: str(v) for k, v in cfg.providers.items()},
        "archive": {
            "dir": str(cfg.effective_archive_dir()),
            "mounts": {k: str(v) for k, v in cfg.archive_mounts.items()},
            "compression_level": cfg.archive_compression_level,
            "frame_target_kb": cfg.archive_frame_target_kb,
            "include_antigravity_db": cfg.archive_include_antigravity_db,
            "include_opencode_events": cfg.archive_include_opencode_events,
            "include_kimi_server_events": cfg.archive_include_kimi_server_events,
            "index_tool_output_cap": cfg.archive_index_tool_output_cap,
            "store_excerpt_cap": cfg.archive_store_excerpt_cap,
        },
        "entries": entries,
    }


def get_config_entry(
    key: str,
    *,
    config_path: Path | str | None = None,
    include_secrets: bool = True,
) -> dict[str, Any]:
    """Return metadata, resolved value, and source for a single config *key*."""
    spec = get_key_spec(key)
    info = inspect_config(config_path, include_secrets=include_secrets)
    for entry in info["entries"]:
        if entry["key"] == spec.key:
            return entry
    raise KeyError(spec.key)  # pragma: no cover


def update_config_values(
    updates: dict[str, Any] | None = None,
    unset: list[str] | None = None,
    *,
    config_path: Path | str | None = None,
) -> dict[str, Any]:
    """Atomically set and/or unset one or more keys in ``config.toml``.

    All keys and values are validated before touching the file on disk.
    """
    updates = dict(updates or {})
    unset_list = list(unset or [])

    # 1. Validate everything upfront
    validated_sets: list[tuple[ConfigKeySpec, Any]] = []
    validated_unsets: list[ConfigKeySpec] = []

    for raw_k in unset_list:
        validated_unsets.append(get_key_spec(raw_k))

    for raw_k, raw_v in updates.items():
        spec = get_key_spec(raw_k)
        coerced = coerce_config_value(spec.key, raw_v)
        if coerced is None and spec.nullable:
            validated_unsets.append(spec)
        else:
            validated_sets.append((spec, coerced))

    target = resolve_config_path(config_path)
    text = target.read_text(encoding="utf-8-sig") if target.is_file() else ""
    if text:
        # Ensure existing file parses before mutating it
        _read_config_file(target)

    updated_keys: list[str] = []
    unset_keys: list[str] = []
    existed_map: dict[str, bool] = {}

    for spec in validated_unsets:
        text, existed = _edit_toml_key(text, spec.section, spec.field, None)
        existed_map[spec.key] = existed
        # Also remove legacy aliases if unsetting web.enabled / service.autostart
        if spec.key == "web.enabled":
            text, ex2 = _edit_toml_key(text, "server", "web", None)
            existed_map[spec.key] = existed or ex2
        elif spec.key == "service.autostart":
            text, ex2 = _edit_toml_key(text, "server", "autostart", None)
            text, ex3 = _edit_toml_key(text, "autostart", "enabled", None)
            existed_map[spec.key] = existed or ex2 or ex3
        if spec.key not in unset_keys:
            unset_keys.append(spec.key)

    has_secret_write = False
    for spec, coerced in validated_sets:
        fmt_val = _format_toml_value(coerced, spec.kind)
        text, _ = _edit_toml_key(text, spec.section, spec.field, fmt_val)
        if spec.key == "server.token":
            has_secret_write = True
        updated_keys.append(spec.key)

    # Write file if we set any key or if file already existed and we removed something
    should_write = bool(validated_sets) or (target.is_file() and any(existed_map.values()))
    if should_write:
        _write_toml_atomic(target, text, restrict_perms=has_secret_write)

    fresh = inspect_config(target, include_secrets=False)
    changed_specs = [spec for spec, _ in validated_sets] + validated_unsets
    restart_required = any(spec.restart_required for spec in changed_specs)
    autostart_touched = any(spec.key == "service.autostart" for spec in changed_specs)

    return {
        "config_path": str(target),
        "updated": updated_keys,
        "unset": unset_keys,
        "existed": existed_map,
        "restart_required": restart_required,
        "autostart_touched": autostart_touched,
        "config": fresh,
    }


def set_config_value(
    key: str,
    raw_value: Any,
    *,
    config_path: Path | str | None = None,
) -> dict[str, Any]:
    """Set a single dotted config *key* in ``config.toml`` (git-config style)."""
    spec = get_key_spec(key)
    before = get_config_entry(spec.key, config_path=config_path, include_secrets=False)
    res = update_config_values({spec.key: raw_value}, config_path=config_path)
    after = get_config_entry(spec.key, config_path=config_path, include_secrets=False)
    return {
        "key": spec.key,
        "previous_value": before["value"],
        "value": after["value"],
        "file_value": after["file_value"],
        "source": after["source"],
        "env_override": after["source"].startswith("env:"),
        "config_path": res["config_path"],
        "restart_required": spec.restart_required,
        "autostart_touched": spec.key == "service.autostart",
    }


def unset_config_value(
    key: str,
    *,
    config_path: Path | str | None = None,
) -> dict[str, Any]:
    """Unset (remove) a single dotted config *key* from ``config.toml``."""
    spec = get_key_spec(key)
    before = get_config_entry(spec.key, config_path=config_path, include_secrets=False)
    res = update_config_values(unset=[spec.key], config_path=config_path)
    after = get_config_entry(spec.key, config_path=config_path, include_secrets=False)
    return {
        "key": spec.key,
        "existed": bool(res["existed"].get(spec.key, False)),
        "previous_value": before["value"],
        "value": after["value"],
        "source": after["source"],
        "config_path": res["config_path"],
        "restart_required": spec.restart_required,
        "autostart_touched": spec.key == "service.autostart",
    }


_MOUNT_NAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$")


def set_archive_mount(
    name: str,
    path: str | Path,
    *,
    config_path: Path | str | None = None,
) -> dict[str, Any]:
    """Add or update an entry under ``[archive.mounts]`` in ``config.toml``."""
    mount_name = str(name or "").strip()
    if not _MOUNT_NAME_RE.fullmatch(mount_name):
        raise ValueError(
            f"invalid archive mount name {name!r}; expected [A-Za-z0-9][A-Za-z0-9_-]{{0,63}}"
        )
    raw_path = str(path or "").strip()
    if not raw_path:
        raise ValueError("archive mount path cannot be empty")
    target = resolve_config_path(config_path)
    text = target.read_text(encoding="utf-8-sig") if target.is_file() else ""
    if text:
        _read_config_file(target)
    fmt_val = _format_toml_value(raw_path, "path")
    new_text, _ = _edit_toml_key(text, "archive.mounts", mount_name, fmt_val)
    _write_toml_atomic(target, new_text)
    cfg = load_config(target)
    return {
        "name": mount_name,
        "path": str(cfg.archive_mounts.get(mount_name, _expand_path(raw_path))),
        "config_path": str(target),
        "mounts": {k: str(v) for k, v in cfg.archive_mounts.items()},
    }


def unset_archive_mount(
    name: str,
    *,
    config_path: Path | str | None = None,
) -> dict[str, Any]:
    """Remove an entry from ``[archive.mounts]`` in ``config.toml``."""
    mount_name = str(name or "").strip()
    if not mount_name:
        raise ValueError("archive mount name cannot be empty")
    target = resolve_config_path(config_path)
    text = target.read_text(encoding="utf-8-sig") if target.is_file() else ""
    existed = False
    if text:
        _read_config_file(target)
        new_text, existed = _edit_toml_key(text, "archive.mounts", mount_name, None)
        if existed:
            _write_toml_atomic(target, new_text)
    cfg = load_config(target)
    return {
        "name": mount_name,
        "existed": existed,
        "config_path": str(target),
        "mounts": {k: str(v) for k, v in cfg.archive_mounts.items()},
    }
