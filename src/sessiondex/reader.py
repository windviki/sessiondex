"""On-demand reader: fetch full message content from the original storage.

The index only keeps truncated text; anything richer (full message, raw
record, surrounding conversation context) is read from the agent's own
files/databases — or immutable `.sdx` archive bundles — via locators.
"""
from __future__ import annotations

import datetime as _dt
from typing import Any

from .config import Config
from .index import Index, message_key, usage_summary_dict
from .model import MessageRecord, SessionMeta
from .provider import provider_for_locator, provider_for_session


def _meta_from_row(row: dict[str, Any]) -> SessionMeta:
    import orjson

    return SessionMeta(
        agent=row["agent"],
        session_id=row["session_id"],
        title=row.get("title") or "",
        cwd=row.get("cwd") or "",
        file_path=row.get("file_path") or "",
        first_ts=int(row.get("first_ts") or 0),
        last_ts=int(row.get("last_ts") or 0),
        subagent=bool(row.get("subagent")),
        parent_session_id=row.get("parent_session_id") or "",
        sources=orjson.loads(row.get("sources") or "[]"),
        storage=str(row.get("storage") or "live"),
        archive_mount=str(row.get("archive_mount") or ""),
        archive_relpath=str(row.get("archive_relpath") or ""),
        archived_at=int(row.get("archived_at") or 0),
        source_host=str(row.get("source_host") or ""),
        root_session_id=str(row.get("root_session_id") or ""),
        content_sha256=str(row.get("content_sha256") or ""),
    )


def _archive_session_meta(
    idx: Index, row: dict[str, Any], *, online_hint: bool | None = None
) -> dict[str, Any]:
    """Build standard archive metadata fields for a session payload."""
    storage = str(row.get("storage") or "live")
    archive_mount = str(row.get("archive_mount") or "")
    if storage != "archive":
        archive_online = True
    elif online_hint is not None:
        archive_online = bool(online_hint)
    else:
        mount_row = idx.get_archive_mount(archive_mount) if archive_mount else None
        archive_online = bool(mount_row["online"]) if mount_row is not None else False
    return {
        "storage": storage,
        "archived_at": int(row.get("archived_at") or 0),
        "source_host": str(row.get("source_host") or ""),
        "archive_mount": archive_mount,
        "archive_online": archive_online,
    }


def check_relocated_session(
    cfg: Config | None, agent: str | None, session_id: str
) -> dict[str, Any] | None:
    """Check archive ledgers for a ``moved_off_host`` stub when a session is not indexed.

    Returns an enriched ledger stub dict (including a formatted ``message``
    such as ``"Session ... was losslessly moved off-host to '...' on YYYY-MM-DD."``)
    or ``None`` if no matching stub exists.
    """
    from .archive.errors import ArchiveRelocatedError
    from .archive.mounts import lookup_relocated
    from .config import load_config

    eff_cfg = cfg if cfg is not None else load_config()
    roots = eff_cfg.all_archive_roots()
    if not roots:
        return None
    stub = lookup_relocated(roots, agent, session_id)
    if stub is None:
        return None
    err = ArchiveRelocatedError(
        agent=str(stub.get("agent") or agent or ""),
        session_id=str(stub.get("session_id") or session_id or ""),
        dest_label=str(stub.get("dest_label") or ""),
        moved_at=int(stub.get("moved_at") or 0),
        mount_id=str(stub.get("mount_id") or ""),
    )
    out = dict(stub)
    out["message"] = str(err)
    return out


def get_session(idx: Index, agent: str | None, session_id: str) -> dict | None:
    return idx.resolve_session(agent, session_id)


def session_messages(
    idx: Index,
    agent: str | None,
    session_id: str,
    *,
    role: str | None = None,
    subagent: bool | None = None,
    tools: list[str] | None = None,
    ts_from: int | None = None,
    ts_to: int | None = None,
    grep: str | None = None,
    around_message_id: int | None = None,
    context: int = 0,
    start: int | None = None,
    end: int | None = None,
    tail: int | None = None,
    limit: int | None = None,
    offset: int = 0,
    include_raw: bool = False,
    parts: str | list[str] | tuple[str, ...] | None = None,
    max_text_chars: int | None = None,
    max_thinking_chars: int | None = None,
    max_tool_output_chars: int | None = None,
    strip_reminders: bool = False,
    cfg: Config | None = None,
) -> dict[str, Any] | None:
    """Return normalized messages of a session, optionally filtered/sliced or
    projected to specific *parts*, reading from the original storage."""
    if parts is not None:
        from . import exporter

        eff_parts = exporter.parse_parts(parts, default="standard")
        if include_raw and "raw" not in eff_parts:
            eff_parts = (*eff_parts, "raw")
        return exporter.extract_session(
            idx,
            agent,
            session_id,
            parts=eff_parts,
            role=role,
            subagent=subagent,
            tools=tools,
            ts_from=ts_from,
            ts_to=ts_to,
            grep=grep,
            around_message_id=around_message_id,
            context=context,
            start=start,
            end=end,
            tail=tail,
            offset=offset,
            limit=limit,
            max_text_chars=max_text_chars,
            max_thinking_chars=max_thinking_chars,
            max_tool_output_chars=max_tool_output_chars,
            strip_reminders=strip_reminders,
            cfg=cfg,
        )

    row = idx.resolve_session(agent, session_id)
    if row is None:
        return None
    resolved_agent = str(row["agent"])
    resolved_sid = str(row["session_id"])
    provider = provider_for_session(row, cfg=cfg)
    meta = _meta_from_row(row)

    target_key: str | None = None
    if around_message_id is not None:
        mrow = idx.get_message(int(around_message_id))
        if (
            mrow is None
            or mrow["agent"] != resolved_agent
            or mrow["session_rowid"] != row["id"]
        ):
            raise ValueError("around_message_id does not belong to this session")
        target_key = mrow["msg_key"]

    msg_ids = idx.message_ids_for_session(int(row["id"]))
    all_records: list[tuple[int, int | None, MessageRecord, dict | None]] = []
    for pos, item in enumerate(provider.iter_messages(meta, include_raw=include_raw)):
        if include_raw:
            rec, raw = item  # type: ignore[misc]
        else:
            rec, raw = item, None  # type: ignore[assignment]
        all_records.append((pos, msg_ids.get(message_key(rec)), rec, raw))

    total_all = len(all_records)
    candidates = all_records

    if target_key is not None:
        center = next(
            (
                i
                for i, (_pos, _mid, rec, _raw) in enumerate(candidates)
                if message_key(rec) == target_key
            ),
            None,
        )
        if center is not None:
            ctx = max(0, int(context))
            lo = max(0, center - ctx)
            hi = center + ctx + 1
            candidates = candidates[lo:hi]
            offset = 0
            limit = None
            tail = None

    if start is not None or end is not None:
        s_idx = int(start) if start is not None else 0
        e_idx = int(end) if end is not None else total_all
        if s_idx < 0:
            s_idx = max(0, total_all + s_idx)
        if e_idx < 0:
            e_idx = max(0, total_all + e_idx)
        candidates = [c for c in candidates if s_idx <= c[0] < e_idx]

    want_role = (role or "").strip().lower() or None
    want_tools = {t.strip().lower() for t in (tools or []) if t.strip()}
    if want_role or subagent is not None or want_tools or ts_from is not None or ts_to is not None:
        filtered = []
        for entry in candidates:
            _pos, _mid, rec, _raw = entry
            if want_role and rec.role != want_role:
                continue
            if subagent is not None and bool(rec.subagent) != bool(subagent):
                continue
            if want_tools and not any(t.name.lower() in want_tools for t in rec.tools):
                continue
            if ts_from is not None and rec.ts_ms < ts_from:
                continue
            if ts_to is not None and rec.ts_ms > ts_to:
                continue
            filtered.append(entry)
        candidates = filtered

    if grep and grep.strip():
        from .exporter import _compile_grep, _record_matches_grep

        rx = _compile_grep(grep.strip())
        hit_positions = [
            i for i, (_pos, _mid, rec, _raw) in enumerate(candidates)
            if _record_matches_grep(rec, rx)
        ]
        ctx = max(0, int(context)) if around_message_id is None else 0
        keep_indices: set[int] = set()
        for hi in hit_positions:
            for k in range(max(0, hi - ctx), min(len(candidates), hi + ctx + 1)):
                keep_indices.add(k)
        candidates = [candidates[i] for i in sorted(keep_indices)]

    matched_count = len(candidates)
    if tail is not None and int(tail) > 0:
        out_records = candidates[-int(tail) :]
    elif limit is not None:
        out_records = candidates[offset : offset + limit]
    else:
        out_records = candidates[offset:]

    from .exporter import _clip, strip_system_reminders

    messages = []
    for pos, mid, rec, raw in out_records:
        item = rec.to_dict()
        item["index"] = pos
        item["msg_id"] = mid
        if strip_reminders and item.get("text"):
            item["text"] = strip_system_reminders(item["text"])
        if max_text_chars and item.get("text"):
            item["text"], _ = _clip(item["text"], max_text_chars)
        if max_thinking_chars and item.get("reasoning"):
            item["reasoning"], _ = _clip(item["reasoning"], max_thinking_chars)
        if max_tool_output_chars and item.get("tools"):
            for t in item["tools"]:
                if t.get("result_preview"):
                    t["result_preview"], _ = _clip(t["result_preview"], max_tool_output_chars)
        item["ts"] = (
            _dt.datetime.fromtimestamp(rec.ts_ms / 1000, tz=_dt.timezone.utc)
            .astimezone()
            .isoformat(timespec="seconds")
            if rec.ts_ms
            else None
        )
        if include_raw:
            item["raw"] = raw
        messages.append(item)
    return {
        "agent": resolved_agent,
        "session_id": resolved_sid,
        "session": {
            "title": row.get("title") or "",
            "cwd": row.get("cwd") or "",
            "subagent": bool(row.get("subagent")),
            "parent_session_id": row.get("parent_session_id") or "",
            "msg_count": row.get("msg_count"),
            **_archive_session_meta(idx, row, online_hint=True),
            "usage": usage_summary_dict(
                input_tokens=row.get("input_tokens") or 0,
                fresh_input_tokens=row.get("fresh_input_tokens") or 0,
                cache_read_tokens=row.get("cache_read_tokens") or 0,
                cache_write_tokens=row.get("cache_write_tokens") or 0,
                output_tokens=row.get("output_tokens") or 0,
                reasoning_tokens=row.get("reasoning_tokens") or 0,
                cost_usd=row.get("cost_usd"),
                large_cache_misses=row.get("large_cache_misses") or 0,
                large_cache_miss_tokens=row.get("large_cache_miss_tokens") or 0,
            ),
        },
        "total": matched_count if (role or subagent is not None or tools or grep or ts_from or ts_to) else total_all,
        "returned": len(messages),
        "messages": messages,
    }


def _rec_key(rec: MessageRecord, agent: str) -> str:
    return message_key(rec)


def read_raw(
    agent: str, locator: dict[str, Any], *, cfg: Config | None = None
) -> dict[str, Any]:
    """Read the complete original record addressed by a search-result locator."""
    provider = provider_for_locator(agent, locator, cfg=cfg)
    return provider.read_raw(locator)


_SKIP_KEYS = {"signature", "uuid", "parentUuid", "sessionId", "tool_use_id"}


def _walk_strings(obj: Any, out: list[str], budget: list[int]) -> None:
    if budget[0] <= 0:
        return
    if isinstance(obj, str):
        if len(obj) > 1 and not obj.startswith(("data:", "base64:")):
            out.append(obj)
            budget[0] -= len(obj)
    elif isinstance(obj, dict):
        for key, value in obj.items():
            if key in _SKIP_KEYS:
                continue
            _walk_strings(value, out, budget)
    elif isinstance(obj, (list, tuple)):
        for item in obj:
            _walk_strings(item, out, budget)


def context_text(
    agent: str,
    locator: dict[str, Any],
    *,
    max_chars: int = 200_000,
    cfg: Config | None = None,
) -> str:
    """Best-effort full searchable text of the original record addressed by
    *locator* (the hit message plus, for JSONL agents, the records right
    after it — where tool outputs live). Used to regenerate snippets for
    hits that fall outside the stored excerpts."""
    kind = locator.get("kind")
    if kind == "sdx":
        from .archive.errors import ArchiveOfflineError

        try:
            provider = provider_for_locator(agent, locator, cfg=cfg)
            return provider.read_context_text(locator, max_chars=max_chars)  # type: ignore[attr-defined]
        except (ArchiveOfflineError, FileNotFoundError):
            return ""
    out: list[str] = []
    budget = [max_chars]
    if kind in ("jsonl", "jsonl_zst", "copilot_events"):
        import orjson

        path = locator["path"]
        start = int(locator.get("line", 0))
        if kind in ("jsonl", "copilot_events"):
            with open(path, "rb") as fh:
                for idx, raw in enumerate(fh, start=1):
                    if idx < start:
                        continue
                    if idx > start + 80 or budget[0] <= 0:
                        break
                    if idx == 1:
                        raw = raw.removeprefix(b"\xef\xbb\xbf")
                    try:
                        _walk_strings(orjson.loads(raw), out, budget)
                    except orjson.JSONDecodeError:
                        continue
        else:
            from .provider.dsh import _decompress_lines

            lines = _decompress_lines(path)
            for idx in range(start - 1, min(start + 80, len(lines))):
                if budget[0] <= 0:
                    break
                try:
                    _walk_strings(orjson.loads(lines[idx]), out, budget)
                except orjson.JSONDecodeError:
                    continue
    else:
        _walk_strings(read_raw(agent, locator, cfg=cfg), out, budget)
    return "\n".join(out)
