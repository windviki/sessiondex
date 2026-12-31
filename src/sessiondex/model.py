"""Normalized data model shared by all providers.

Caps are read dynamically (module attributes) so tests can patch them; each
defaults from an env var. They bound what is *stored* for display and how
much of a tool output enters the index — full-text coverage itself is not
capped (the FTS index sees complete message text and reasoning).
"""
from __future__ import annotations

import os
from dataclasses import dataclass, field
from typing import Any


def _cap_env(name: str, default: int) -> int:
    try:
        return int(os.environ.get(name, default))
    except ValueError:
        return default


TEXT_CAP = _cap_env("SESSIONDEX_TEXT_CAP", 2048)
REASONING_CAP = _cap_env("SESSIONDEX_REASONING_CAP", 1024)
TOOL_INPUT_CAP = _cap_env("SESSIONDEX_TOOL_INPUT_CAP", 200)
#: max chars of a single tool output fed into the index (0 = unlimited);
#: guards against pathological blobs (base64 dumps) while covering real
#: command/file outputs. Tool outputs are indexed by default.
TOOL_OUTPUT_CAP = _cap_env("SESSIONDEX_TOOL_OUTPUT_CAP", 65536)
#: stored per-call output preview in the messages table (display only)
TOOL_OUTPUT_PREVIEW_CAP = 1000
#: fresh (uncached + cache-write) input tokens threshold to flag a large cache miss
LARGE_CACHE_MISS_TOKENS = _cap_env("SESSIONDEX_CACHE_MISS_THRESHOLD", 20000)


@dataclass
class UsageStats:
    """Normalized per-message LLM token & native cost telemetry.

    Semantics are unified across providers (Anthropic, OpenAI, Gemini, DeepSeek):

    * ``fresh_input_tokens`` = uncached prompt tokens + ``cache_write_tokens``
      (all input tokens NOT served from prompt cache).
    * ``cache_read_tokens`` = prompt tokens served from cache.
    * ``input_tokens`` = total prompt tokens (``fresh_input_tokens + cache_read_tokens``).
    * ``output_tokens`` = total completion tokens (including reasoning when reported).
    * ``reasoning_tokens`` = thinking/reasoning token subset when reported.
    * ``cost_usd`` = natively reported cost in USD (``None`` when the source
      format does not record pricing or reports unpriced ``0``).
    """

    input_tokens: int = 0
    fresh_input_tokens: int = 0
    cache_read_tokens: int = 0
    cache_write_tokens: int = 0
    output_tokens: int = 0
    reasoning_tokens: int = 0
    cost_usd: float | None = None

    @property
    def total_tokens(self) -> int:
        return self.input_tokens + self.output_tokens

    @property
    def cache_hit_rate(self) -> float | None:
        if self.input_tokens <= 0:
            return None
        return round(self.cache_read_tokens / self.input_tokens, 4)

    def has_data(self) -> bool:
        return bool(
            self.input_tokens
            or self.fresh_input_tokens
            or self.cache_read_tokens
            or self.cache_write_tokens
            or self.output_tokens
            or self.reasoning_tokens
            or (self.cost_usd is not None and self.cost_usd > 0)
        )

    def add(self, other: UsageStats | None) -> None:
        if other is None:
            return
        self.input_tokens += other.input_tokens
        self.fresh_input_tokens += other.fresh_input_tokens
        self.cache_read_tokens += other.cache_read_tokens
        self.cache_write_tokens += other.cache_write_tokens
        self.output_tokens += other.output_tokens
        self.reasoning_tokens += other.reasoning_tokens
        if other.cost_usd is not None and other.cost_usd > 0:
            self.cost_usd = round((self.cost_usd or 0.0) + other.cost_usd, 8)

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "input_tokens": self.input_tokens,
            "fresh_input_tokens": self.fresh_input_tokens,
            "cache_read_tokens": self.cache_read_tokens,
            "cache_write_tokens": self.cache_write_tokens,
            "output_tokens": self.output_tokens,
            "total_tokens": self.total_tokens,
        }
        if self.reasoning_tokens:
            out["reasoning_tokens"] = self.reasoning_tokens
        if self.input_tokens > 0:
            out["cache_hit_rate"] = self.cache_hit_rate
        if self.cost_usd is not None and self.cost_usd > 0:
            out["cost_usd"] = round(self.cost_usd, 6)
        return out


def make_usage(
    *,
    uncached_input: int = 0,
    total_input: int = 0,
    cache_read: int = 0,
    cache_write: int = 0,
    output: int = 0,
    reasoning: int = 0,
    cost_usd: float | None = None,
    input_includes_cache: bool = False,
) -> UsageStats | None:
    """Build a canonical :class:`UsageStats` from either Anthropic-style
    (disjoint uncached + cache_read + cache_write) or OpenAI-style
    (total prompt includes cache_read) counters."""
    uncached = max(0, int(uncached_input or 0))
    tot_in = max(0, int(total_input or 0))
    c_read = max(0, int(cache_read or 0))
    c_write = max(0, int(cache_write or 0))
    out_tok = max(0, int(output or 0))
    reas_tok = max(0, int(reasoning or 0))
    cost: float | None = None
    if isinstance(cost_usd, (int, float)) and not isinstance(cost_usd, bool) and cost_usd > 0:
        cost = float(cost_usd)

    if input_includes_cache:
        # OpenAI / DeepSeek / Copilot-OpenAI: total prompt includes cache_read.
        # Guard against edge cases where reported total < cache_read.
        eff_total = max(tot_in, c_read + c_write)
        fresh = max(eff_total - c_read, c_write)
        eff_total = fresh + c_read
    else:
        # Anthropic / OpenCode / Antigravity: uncached input is disjoint from cache_read/write.
        base_uncached = uncached or tot_in
        fresh = base_uncached + c_write
        eff_total = fresh + c_read

    stats = UsageStats(
        input_tokens=eff_total,
        fresh_input_tokens=fresh,
        cache_read_tokens=c_read,
        cache_write_tokens=c_write,
        output_tokens=out_tok,
        reasoning_tokens=reas_tok,
        cost_usd=cost,
    )
    return stats if stats.has_data() else None


def is_large_cache_miss(
    input_tokens: int,
    fresh_input_tokens: int,
    cache_read_tokens: int,
    *,
    threshold: int | None = None,
) -> bool:
    """Return True when a single LLM call incurred a large cache miss.

    Triggered when uncached/fresh prompt tokens reach *threshold* (default
    20,000, configurable via ``SESSIONDEX_CACHE_MISS_THRESHOLD``) and less than
    50% of total prompt tokens were served from cache.
    """
    thr = LARGE_CACHE_MISS_TOKENS if threshold is None else int(threshold)
    if thr <= 0 or input_tokens <= 0 or fresh_input_tokens < thr:
        return False
    return (cache_read_tokens / input_tokens) < 0.5


@dataclass
class ToolCall:
    name: str
    input_summary: str = ""
    result_preview: str = ""  # short head of the output, for display
    output: str = ""  # full (capped in index mode; untruncated in reader mode)
    #: reader-only fields; never stored in the index
    input: Any = None
    call_id: str = ""
    is_error: bool = False


@dataclass
class MessageRecord:
    """One user or assistant message, normalized across agent formats."""

    agent: str
    session_id: str
    ts_ms: int  # epoch milliseconds
    role: str  # "user" | "assistant"
    text: str = ""
    reasoning: str = ""
    tools: list[ToolCall] = field(default_factory=list)
    locator: dict[str, Any] = field(default_factory=dict)
    subagent: bool = False
    subagent_id: str = ""
    cwd: str = ""
    #: model that produced this message, when the agent format records it
    #: (e.g. "GLM-5.3", "deepseek-flash", "claude-opus-4-...").
    model: str = ""
    #: normalized per-call token & native cost telemetry (when recorded by the agent)
    usage: UsageStats | None = None
    #: reader-only previews of tool results; never stored in the index
    tool_results: list[dict[str, Any]] = field(default_factory=list)

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "agent": self.agent,
            "session_id": self.session_id,
            "ts_ms": self.ts_ms,
            "role": self.role,
            "text": self.text,
            "reasoning": self.reasoning,
            "tools": [
                {
                    "name": t.name,
                    "input_summary": t.input_summary,
                    **({"result_preview": t.result_preview} if t.result_preview else {}),
                }
                for t in self.tools
            ],
            "tool_results": self.tool_results,
            "locator": self.locator,
            "subagent": self.subagent,
            "cwd": self.cwd,
            "model": self.model,
        }
        if self.subagent_id:
            out["subagent_id"] = self.subagent_id
        if self.usage is not None and self.usage.has_data():
            out["usage"] = self.usage.to_dict()
        return out


@dataclass
class SessionMeta:
    """A conversation session discovered on disk."""

    agent: str
    session_id: str
    title: str = ""
    cwd: str = ""
    file_path: str = ""  # primary storage path (file or sqlite db)
    first_ts: int = 0
    last_ts: int = 0
    subagent: bool = False
    parent_session_id: str = ""
    sources: list[str] = field(default_factory=list)  # all files feeding this session
    storage: str = "live"
    archive_mount: str = ""
    archive_relpath: str = ""
    archived_at: int = 0
    source_host: str = ""
    root_session_id: str = ""
    content_sha256: str = ""

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "agent": self.agent,
            "session_id": self.session_id,
            "title": self.title,
            "cwd": self.cwd,
            "file_path": self.file_path,
            "first_ts": self.first_ts,
            "last_ts": self.last_ts,
            "subagent": self.subagent,
            "sources": self.sources,
        }
        if self.parent_session_id:
            out["parent_session_id"] = self.parent_session_id
        if self.storage and self.storage != "live":
            out["storage"] = self.storage
        if self.archive_mount:
            out["archive_mount"] = self.archive_mount
        if self.archive_relpath:
            out["archive_relpath"] = self.archive_relpath
        if self.archived_at:
            out["archived_at"] = self.archived_at
        if self.source_host:
            out["source_host"] = self.source_host
        if self.root_session_id:
            out["root_session_id"] = self.root_session_id
        if self.content_sha256:
            out["content_sha256"] = self.content_sha256
        return out
