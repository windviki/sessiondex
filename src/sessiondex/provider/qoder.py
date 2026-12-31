"""Qoder session provider (``~/.qoder-cn/projects``).

Qoder stores Claude-Code-style JSONL transcripts, including flat and nested
subagent transcripts (which may live under a separate git worktree project
slug directory).
"""
from __future__ import annotations

from .claude_style import ClaudeStyleProvider


class QoderProvider(ClaudeStyleProvider):
    name = "qoder"
    file_globs = [
        ("*/*.jsonl", False),
        ("*/*/subagents/**/*.jsonl", True),
    ]
