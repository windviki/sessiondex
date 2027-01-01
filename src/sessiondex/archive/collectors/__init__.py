"""Lossless per-agent archive collectors, guards, purgers, cache advisors, and restorers."""
from __future__ import annotations

from .base import (
    AgentArchiver,
    ArchiveOptions,
    ArchivePlan,
    ArchivePlanItem,
    ArchivedBundleRef,
    CacheAdvisory,
    DeletePlan,
    DeletePlanItem,
    all_archivers,
    clean_caches,
    delete_sessions,
    get_archiver,
    plan_archive,
    plan_delete,
    purge_sources_for_batch,
    restore_session,
    run_archive,
    scan_caches,
)
from .ide_agents import AntigravityArchiver, CopilotArchiver
from .jsonl_agents import ClaudeArchiver, DshArchiver, KimiArchiver, QoderArchiver
from .sqlite_agents import OpencodeArchiver, ZcodeArchiver

__all__ = [
    "AgentArchiver",
    "AntigravityArchiver",
    "ArchiveOptions",
    "ArchivePlan",
    "ArchivePlanItem",
    "ArchivedBundleRef",
    "CacheAdvisory",
    "ClaudeArchiver",
    "CopilotArchiver",
    "DeletePlan",
    "DeletePlanItem",
    "DshArchiver",
    "KimiArchiver",
    "OpencodeArchiver",
    "QoderArchiver",
    "ZcodeArchiver",
    "all_archivers",
    "clean_caches",
    "delete_sessions",
    "get_archiver",
    "plan_archive",
    "plan_delete",
    "purge_sources_for_batch",
    "restore_session",
    "run_archive",
    "scan_caches",
]
