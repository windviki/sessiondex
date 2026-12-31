"""Provider registry: agent name -> adapter instance."""
from __future__ import annotations

from typing import TYPE_CHECKING, Any

from ..config import Config, default_provider_paths, load_config
from ..model import SessionMeta
from .antigravity import AntigravityProvider
from .base import Provider
from .claude import ClaudeProvider
from .copilot import CopilotProvider
from .dsh import DshProvider
from .kimi import KimiProvider
from .opencode import OpencodeProvider
from .qoder import QoderProvider
from .zcode import ZcodeProvider

if TYPE_CHECKING:
    from ..archive.provider import ArchiveProvider

PROVIDER_CLASSES: dict[str, type[Provider]] = {
    "claude": ClaudeProvider,
    "zcode": ZcodeProvider,
    "kimi": KimiProvider,
    "dsh": DshProvider,
    "qoder": QoderProvider,
    "opencode": OpencodeProvider,
    "antigravity": AntigravityProvider,
    "copilot": CopilotProvider,
}


def build_providers(
    cfg: Config | None = None, only: list[str] | None = None
) -> dict[str, Provider]:
    """Instantiate providers for every agent whose storage exists on disk."""
    paths = cfg.providers if cfg else default_provider_paths()
    out: dict[str, Provider] = {}
    for agent, cls in PROVIDER_CLASSES.items():
        if only and agent not in only:
            continue
        path = paths.get(agent)
        if path is None:
            continue
        provider = (
            cls(path, cache_dir=(cfg.cache_dir if cfg else None))
            if agent in ("zcode", "opencode", "antigravity")
            else cls(path)
        )
        if not provider.has_storage():
            continue
        out[agent] = provider
    return out


def build_archive_provider(
    cfg: Config | None = None, *, only_agents: list[str] | None = None
) -> ArchiveProvider | None:
    """Instantiate an :class:`ArchiveProvider` over configured archive mounts.

    Returns ``None`` when no archive mounts are currently online.
    """
    from ..archive.provider import ArchiveProvider

    eff_cfg = cfg if cfg is not None else load_config()
    mounts = eff_cfg.resolved_archive_mounts()
    online_mounts = [m for m in mounts if m.online]
    if not online_mounts:
        return None
    return ArchiveProvider(online_mounts, only_agents=only_agents)


def provider_for(agent: str, cfg: Config | None = None) -> Provider:
    """Build a single provider by agent name (used by the on-demand reader)."""
    cls = PROVIDER_CLASSES.get(agent)
    if cls is None:
        raise KeyError(f"unknown agent: {agent}")
    cfg = cfg or load_config()
    root = cfg.provider_path(agent)
    if agent in ("zcode", "opencode", "antigravity"):
        return cls(root, cache_dir=cfg.cache_dir)
    return cls(root)


def _row_field(row: dict[str, Any] | SessionMeta, name: str, default: Any = "") -> Any:
    if isinstance(row, SessionMeta):
        return getattr(row, name, default)
    try:
        val = row.get(name, default)  # type: ignore[union-attr]
        return default if val is None else val
    except AttributeError:
        try:
            val = row[name]  # type: ignore[index]
            return default if val is None else val
        except (KeyError, IndexError, TypeError):
            return default


def provider_for_session(
    row: dict[str, Any] | SessionMeta, cfg: Config | None = None
) -> Provider:
    """Return the appropriate provider (``ArchiveProvider`` or live agent provider) for *row*."""
    storage = str(_row_field(row, "storage", "live") or "live").strip().lower()
    archive_mount = str(_row_field(row, "archive_mount", "") or "").strip()
    file_path = str(_row_field(row, "file_path", "") or "").strip()
    if storage == "archive" or archive_mount or file_path.startswith("sdx://"):
        from ..archive.provider import ArchiveProvider

        eff_cfg = cfg if cfg is not None else load_config()
        return ArchiveProvider(eff_cfg.resolved_archive_mounts())
    agent = str(_row_field(row, "agent", "") or "")
    return provider_for(agent, cfg=cfg)


def provider_for_locator(
    agent: str, locator: dict[str, Any], cfg: Config | None = None
) -> Provider:
    """Return the appropriate provider for a single message *locator*."""
    if isinstance(locator, dict) and locator.get("kind") == "sdx":
        from ..archive.provider import ArchiveProvider

        eff_cfg = cfg if cfg is not None else load_config()
        return ArchiveProvider(eff_cfg.resolved_archive_mounts())
    return provider_for(agent, cfg=cfg)
