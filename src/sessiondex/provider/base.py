"""Provider abstraction: one adapter per agent storage format.

A provider discovers sessions on disk and turns them into normalized
:class:`~sessiondex.model.MessageRecord` objects plus locators that can be
used later to re-read the full original record from the source of truth.
"""
from __future__ import annotations

import abc
import datetime as _dt
import json
import unicodedata
from pathlib import Path
from typing import Any, Callable, Iterator
from urllib.parse import unquote, urlsplit

from ..model import TOOL_INPUT_CAP, MessageRecord, SessionMeta, ToolCall, UsageStats, make_usage


def _int_val(obj: dict[str, Any], *keys: str) -> int:
    for key in keys:
        val = obj.get(key)
        if isinstance(val, (int, float)) and not isinstance(val, bool) and val > 0:
            return int(val)
    return 0


def _float_val(obj: dict[str, Any], *keys: str) -> float | None:
    for key in keys:
        val = obj.get(key)
        if isinstance(val, (int, float)) and not isinstance(val, bool) and val > 0:
            return float(val)
    return None


def parse_usage_dict(
    usage: Any,
    *,
    cost_usd: float | None = None,
    input_includes_cache: bool | None = None,
) -> UsageStats | None:
    """Normalize diverse LLM usage dicts (Anthropic, OpenAI, DeepSeek, OpenCode,
    Copilot, Gemini) into a single :class:`~sessiondex.model.UsageStats`."""
    if not isinstance(usage, dict):
        if isinstance(cost_usd, (int, float)) and cost_usd > 0:
            return make_usage(cost_usd=float(cost_usd))
        return None

    # Nested detail objects (OpenAI prompt_tokens_details / completion_tokens_details,
    # Anthropic output_tokens_details, OpenCode cache)
    prompt_details = (
        usage.get("prompt_tokens_details")
        or usage.get("input_tokens_details")
        or usage.get("inputTokensDetails")
        or {}
    )
    if not isinstance(prompt_details, dict):
        prompt_details = {}
    comp_details = (
        usage.get("completion_tokens_details")
        or usage.get("output_tokens_details")
        or usage.get("outputTokensDetails")
        or {}
    )
    if not isinstance(comp_details, dict):
        comp_details = {}
    cache_obj = usage.get("cache") if isinstance(usage.get("cache"), dict) else {}

    # DeepSeek explicit hit/miss split
    ds_hit = _int_val(usage, "prompt_cache_hit_tokens")
    ds_miss = _int_val(usage, "prompt_cache_miss_tokens")

    cache_read = (
        ds_hit
        or _int_val(
            usage,
            "cache_read_input_tokens",
            "cache_read_tokens",
            "cacheReadTokens",
            "inputCacheRead",
            "cached_tokens",
            "cachedTokens",
            "cached_input_tokens",
        )
        or _int_val(cache_obj, "read")
        or _int_val(prompt_details, "cached_tokens", "cachedTokens", "cache_read_tokens")
    )
    cache_write = (
        _int_val(
            usage,
            "cache_creation_input_tokens",
            "cache_write_input_tokens",
            "cache_write_tokens",
            "cacheWriteTokens",
            "inputCacheCreation",
        )
        or _int_val(cache_obj, "write")
    )
    reasoning = (
        _int_val(usage, "reasoning_tokens", "reasoningTokens", "thinking_tokens", "thinkingTokens", "reasoning")
        or _int_val(comp_details, "reasoning_tokens", "reasoningTokens", "thinking_tokens", "thinkingTokens")
    )
    output = _int_val(usage, "output_tokens", "outputTokens", "completion_tokens", "completionTokens", "output")

    # OpenCode step-finish keeps reasoning disjoint from output (total == input + cache + output + reasoning)
    reported_total = _int_val(usage, "total", "total_tokens", "totalTokens")
    raw_in = _int_val(
        usage,
        "input_tokens",
        "inputTokens",
        "prompt_tokens",
        "promptTokens",
        "inputOther",
        "input",
    )

    if ds_hit or ds_miss:
        eff_cost = cost_usd if cost_usd is not None else _float_val(usage, "cost_usd", "costUSD", "cost", "costUsd")
        return make_usage(
            uncached_input=ds_miss,
            cache_read=ds_hit,
            cache_write=cache_write,
            output=output,
            reasoning=reasoning,
            cost_usd=eff_cost,
            input_includes_cache=False,
        )

    # OpenCode check: if cache is a dict {read, write} and total == input + read + write + output + reasoning
    if cache_obj and reported_total and reasoning and (
        raw_in + cache_read + cache_write + output + reasoning == reported_total
    ):
        output = output + reasoning

    # Decide whether raw_in includes cache_read when caller did not specify
    if input_includes_cache is None:
        if (
            "cache_read_input_tokens" in usage
            or "cache_creation_input_tokens" in usage
            or "inputOther" in usage
            or "inputCacheRead" in usage
            or "inputCacheCreation" in usage
            or bool(cache_obj)
        ):
            includes_cache = False
        elif (
            "prompt_tokens" in usage
            or "promptTokens" in usage
            or "prompt_tokens_details" in usage
            or "input_tokens_details" in usage
        ):
            includes_cache = True
        else:
            # Heuristic: if providerType is explicitly anthropic -> False, openai -> True
            ptype = str(usage.get("providerType") or "").lower()
            if ptype == "anthropic":
                includes_cache = False
            elif ptype == "openai":
                includes_cache = True
            else:
                includes_cache = False
    else:
        includes_cache = bool(input_includes_cache)

    eff_cost = cost_usd if cost_usd is not None else _float_val(usage, "cost_usd", "costUSD", "cost", "costUsd")
    return make_usage(
        uncached_input=0 if includes_cache else raw_in,
        total_input=raw_in if includes_cache else 0,
        cache_read=cache_read,
        cache_write=cache_write,
        output=output,
        reasoning=reasoning,
        cost_usd=eff_cost,
        input_includes_cache=includes_cache,
    )


def file_uri_path(value: Any) -> str:
    """Convert a file URI to a usable POSIX, Windows-drive, or UNC path."""
    if not isinstance(value, str) or not value.lower().startswith("file://"):
        return ""
    try:
        parts = urlsplit(value)
        path = unquote(parts.path)
    except (TypeError, ValueError):
        return ""
    if path and not path.isascii():
        path = unicodedata.normalize("NFC", path)
    if parts.netloc and parts.netloc.lower() != "localhost":
        netloc = unquote(parts.netloc)
        if len(netloc) == 2 and netloc[0].isalpha() and netloc[1] == ":":
            return f"{netloc}{path}"
        return f"//{netloc}{path}"
    if len(path) >= 3 and path[0] == "/" and path[1].isalpha() and path[2] == ":":
        path = path[1:]
    return path


def parse_iso_ms(value: Any) -> int:
    """Parse an ISO-8601 timestamp (or epoch ms int) to epoch milliseconds."""
    if value is None:
        return 0
    if isinstance(value, (int, float)):
        return int(value)
    s = str(value).strip()
    if not s:
        return 0
    if s.isdigit():
        return int(s)
    try:
        if s.endswith(("Z", "z")):
            s = s[:-1] + "+00:00"
        dt = _dt.datetime.fromisoformat(s)
    except ValueError:
        return 0
    if dt.tzinfo is None:
        dt = dt.replace(tzinfo=_dt.timezone.utc)
    return int(dt.timestamp() * 1000)


_INPUT_PRIORITY_KEYS = (
    "command",
    "cmd",
    "file_path",
    "filePath",
    "path",
    "pattern",
    "url",
    "query",
    "prompt",
    "name",
    "description",
)


def summarize_input(raw: Any, cap: int = TOOL_INPUT_CAP) -> str:
    """Short human-readable summary of a tool call input (never the output)."""
    if raw is None:
        return ""
    if isinstance(raw, str):
        text = raw
    elif isinstance(raw, dict):
        text = ""
        for key in _INPUT_PRIORITY_KEYS:
            if key in raw and raw[key]:
                text = str(raw[key])
                break
        else:
            try:
                text = json.dumps(raw, ensure_ascii=False, default=str)
            except (TypeError, ValueError):
                text = str(raw)
    else:
        try:
            text = json.dumps(raw, ensure_ascii=False, default=str)
        except (TypeError, ValueError):
            text = str(raw)
    text = " ".join(text.split())
    return text[:cap]


def first_text(blocks: Any, text_key: str = "text") -> str:
    """Concatenate text blocks from a content array; pass through strings."""
    if isinstance(blocks, str):
        return blocks
    if not isinstance(blocks, list):
        return ""
    parts: list[str] = []
    for block in blocks:
        if isinstance(block, str):
            parts.append(block)
        elif isinstance(block, dict) and isinstance(block.get(text_key), str):
            parts.append(block[text_key])
    return "\n".join(p for p in parts if p)


class Provider(abc.ABC):
    """Base class for agent storage adapters."""

    #: provider name, equals the agent key ("claude", "zcode", ...)
    name: str = ""
    #: "jsonl", "jsonl_zst" or "sqlite"
    kind: str = ""
    #: whether incremental appends can resume from a byte offset
    supports_append: bool = False

    def __init__(self, root: Path | str | None = None):
        if root is not None:
            self.root = Path(root)

    # -- discovery / iteration -------------------------------------------

    @abc.abstractmethod
    def discover(self) -> list[SessionMeta]:
        """Find all sessions for this agent."""

    @abc.abstractmethod
    def iter_messages(
        self, session: SessionMeta, include_raw: bool = False
    ) -> Iterator[MessageRecord | tuple[MessageRecord, dict]]:
        """Yield every message of *session* in chronological file order.

        With ``include_raw=True`` yields ``(record, raw_record)`` tuples where
        ``raw_record`` is the original parsed JSON of the underlying storage.
        """

    @abc.abstractmethod
    def scan_source(
        self,
        path: str,
        session: SessionMeta,
        state: dict | None,
        emit: Callable[[MessageRecord], None],
    ) -> dict:
        """(Re)index one source file, emitting normalized messages.

        *state* is the previously stored watermark for this source (or None
        for a first scan). Returns the new watermark dict to persist.
        """

    @abc.abstractmethod
    def read_raw(self, locator: dict[str, Any]) -> dict[str, Any]:
        """Read the full original record addressed by *locator*."""

    # -- helpers ---------------------------------------------------------

    def source_fingerprint(self, path: str) -> tuple[int, int]:
        """(size, mtime_ns) used to detect changes; sqlite providers also
        account for the -wal sidecar file."""
        st = Path(path).stat()
        return st.st_size, st.st_mtime_ns

    def has_storage(self) -> bool:
        """Whether any storage root for this provider exists on disk."""
        return hasattr(self, "root") and self.root.exists()

    def emit_title(self) -> bool:
        return True
