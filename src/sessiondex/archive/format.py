"""Core `.sdx` (`sdx/1`) dual-layer lossless archive container format.

Container layout (ZIP_STORED outer container, allowZip64=True, UTF-8 flag):

    <bundle>.sdx
    ├── manifest.json                   # UTF-8 JSON directory + SHA-256 of every member
    ├── canonical/s/
    │   ├── 0.jsonl.zst                 # 1 MiB target framed Zstd L6 (checksum=True)
    │   ├── 0.frames.json               # [[start_seq, count, byte_offset, comp_size], ...]
    │   └── ...
    └── raw/
        ├── manifest.json               # Per-entry relpath, category, size, sha256, restore_spec
        ├── transcripts.tar.zst         # Single-frame Zstd L6 PAX tar (optional)
        ├── sidecars.tar.zst            # Single-frame Zstd L6 PAX tar (optional)
        ├── native_db/<safe>.db.zst     # Single-frame Zstd L6 native DBs (optional)
        └── media/<sha[:16]>__<name>    # Uncompressed ZIP_STORED media blobs (optional)

Cross-platform guarantees:
* All archive paths are normalized POSIX UTF-8 NFC; absolute paths, Windows
  drive prefixes, NUL bytes, and `..` traversals are strictly rejected.
* ZERO OS symlinks or hardlinks are ever stored in ZIP or tar members; symlink
  entries are recorded solely as metadata (`symlink_target`) in `raw/manifest.json`.
* O(1) frame seeking uses `ZipFile.open(zinfo)` + `seek(byte_offset)` + `read(comp_size)`
  (never broken CDH `extra_len` offset arithmetic) backed by a thread-safe 64 MiB
  bounded LRU cache keyed by `(str(path), mtime_ns, session_idx, frame)`.
"""
from __future__ import annotations

import datetime as _dt
import hashlib
import io
import json
import mimetypes
import os
import re
import socket
import sys
import tarfile
import threading
import time
import unicodedata
import uuid
import zipfile
from collections import OrderedDict
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, BinaryIO, Iterator

import orjson
import zstandard as zstd

from .. import __version__ as _SESSIONDEX_VERSION
from ..model import TOOL_OUTPUT_PREVIEW_CAP, MessageRecord, SessionMeta, ToolCall, UsageStats
from .errors import ArchiveCorruptError, ArchiveVerificationError

SDX_SCHEMA = "sdx/1"
SDX_RAW_SCHEMA = "sdx-raw/1"

MEDIA_EXTENSIONS: set[str] = {
    ".png",
    ".jpg",
    ".jpeg",
    ".webp",
    ".gif",
    ".bmp",
    ".ico",
    ".mp4",
    ".webm",
    ".mov",
    ".mp3",
    ".wav",
    ".ogg",
    ".pdf",
    ".epub",
    ".zip",
    ".gz",
    ".zst",
    ".xz",
    ".7z",
    ".woff2",
}

_WINDOWS_RESERVED_NAMES: frozenset[str] = frozenset(
    {
        "CON",
        "PRN",
        "AUX",
        "NUL",
        *(f"COM{i}" for i in range(1, 10)),
        *(f"LPT{i}" for i in range(1, 10)),
    }
)

_SAFE_ID_DISALLOWED_RE = re.compile(r"[^A-Za-z0-9._-]+")
_CHUNK_SIZE = 256 * 1024  # 256 KiB streaming IO buffer
_ZIP_UTF8_FLAG = 0x800
_UNIX_IFMT_MASK = 0o170000
_UNIX_IFLNK = 0o120000

_EXTRA_MIME_TYPES: dict[str, str] = {
    ".md": "text/markdown; charset=utf-8",
    ".markdown": "text/markdown; charset=utf-8",
    ".jsonl": "application/x-ndjson; charset=utf-8",
    ".ndjson": "application/x-ndjson; charset=utf-8",
    ".json": "application/json; charset=utf-8",
    ".yaml": "application/yaml; charset=utf-8",
    ".yml": "application/yaml; charset=utf-8",
    ".toml": "application/toml; charset=utf-8",
    ".log": "text/plain; charset=utf-8",
    ".txt": "text/plain; charset=utf-8",
    ".pbtxt": "text/plain; charset=utf-8",
    ".zst": "application/zstd",
    ".zstd": "application/zstd",
    ".webp": "image/webp",
    ".db": "application/vnd.sqlite3",
    ".sqlite": "application/vnd.sqlite3",
    ".sqlite3": "application/vnd.sqlite3",
}


# ---------------------------------------------------------------------------
# Dataclasses
# ---------------------------------------------------------------------------


@dataclass
class RawEntry:
    relpath: str
    data: bytes | None = None
    src_path: Path | None = None
    category: str = "sidecar"  # "transcript" | "sidecar" | "native_db" | "media"
    codec_unwrapped: str = ""
    original_sha256: str = ""
    symlink_target: str | None = None
    mtime_ns: int = 0
    extra: dict[str, Any] = field(default_factory=dict)


@dataclass
class CanonicalSessionInput:
    meta: SessionMeta
    messages: list[MessageRecord]
    raw_refs: list[dict[str, Any]] | None = None
    extra_per_msg: list[dict[str, Any]] | None = None
    forked_from_session_id: str = ""
    subagent_kind: str = ""


@dataclass
class BundleWriteResult:
    path: Path
    relpath: str
    archive_id: str
    bundle_sha256: str
    canonical_tree_sha256: str
    bundle_bytes: int
    manifest: dict[str, Any]


# ---------------------------------------------------------------------------
# Naming, path safety, atomic FS, and serialization helpers
# ---------------------------------------------------------------------------


def sanitize_id(raw_id: str, max_len: int = 48) -> str:
    """Sanitize an arbitrary identifier for safe cross-platform filenames.

    Guarantees ASCII-only ``[A-Za-z0-9._-]``, guards Windows reserved device
    names (``CON``, ``PRN``, ``AUX``, ``NUL``, ``COM1``-``COM9``, ``LPT1``-``LPT9``)
    with an ``s_`` prefix, strips trailing dots, bounds length to ``max_len``,
    and always returns a non-empty safe identifier.
    """
    eff_max = max(4, int(max_len))
    raw_str = unicodedata.normalize("NFC", str(raw_id or ""))
    cleaned = _SAFE_ID_DISALLOWED_RE.sub("_", raw_str)
    # Strip leading/trailing dots and underscores (avoid '.', '..', trailing dot on Win)
    cleaned = cleaned.strip("._")
    if not cleaned:
        if raw_str:
            digest = hashlib.sha256(raw_str.encode("utf-8")).hexdigest()[:8]
            cleaned = f"s_{digest}"
        else:
            cleaned = "session"
    if len(cleaned) > eff_max:
        cleaned = cleaned[:eff_max].rstrip(".")
        if not cleaned:
            cleaned = "session"[:eff_max]
    # Guard Windows reserved device names (including dotted forms like "CON.txt")
    stem_upper = cleaned.split(".", 1)[0].upper()
    if stem_upper in _WINDOWS_RESERVED_NAMES:
        cleaned = f"s_{cleaned}"
        if len(cleaned) > eff_max:
            cleaned = cleaned[:eff_max].rstrip(".")
    if not cleaned or cleaned in (".", ".."):
        cleaned = "session"[:eff_max]
    return cleaned


def normalize_archive_relpath(relpath: str) -> str:
    """Normalize and validate an archive-internal relative POSIX NFC path.

    Rejects NUL bytes, absolute paths, Windows drive prefixes, empty paths,
    and ``..`` parent traversals.
    """
    if not isinstance(relpath, str) or not relpath:
        raise ValueError("Archive relative path must be a non-empty string")
    if "\x00" in relpath:
        raise ValueError(f"NUL byte rejected in archive path: {relpath!r}")
    if relpath.startswith(("/", "\\")):
        raise ValueError(f"Absolute path rejected in archive: {relpath!r}")
    if len(relpath) >= 2 and relpath[0].isalpha() and relpath[1] == ":":
        raise ValueError(f"Drive-qualified path rejected in archive: {relpath!r}")
    norm = unicodedata.normalize("NFC", relpath.replace("\\", "/"))
    parts: list[str] = []
    for seg in norm.split("/"):
        if seg == "" or seg == ".":
            continue
        if seg == "..":
            raise ValueError(f"Parent traversal ('..') rejected in archive path: {relpath!r}")
        parts.append(seg)
    if not parts:
        raise ValueError(f"Archive path resolves to empty: {relpath!r}")
    return "/".join(parts)


def bundle_relpath(
    agent: str,
    root_session_id: str,
    first_ts: int,
    archived_at: int,
    canonical_tree_sha256: str,
) -> str:
    """Compute canonical relative bundle path:
    ``<agent>/<YYYY>/<MM>/<YYYYMMDD>__<safe_root_id>__<hash8>.sdx``.
    """
    ts_ms = int(first_ts or 0)
    if ts_ms <= 0:
        ts_ms = int(archived_at or 0)
    if ts_ms <= 0:
        ts_ms = int(time.time() * 1000)
    dt = _dt.datetime.fromtimestamp(ts_ms / 1000.0, tz=_dt.timezone.utc)
    safe_agent = sanitize_id(str(agent or "unknown").strip().lower(), max_len=32)
    safe_root = sanitize_id(root_session_id, max_len=48)
    hash8 = (canonical_tree_sha256 or "00000000")[:8].lower()
    return (
        f"{safe_agent}/{dt.year:04d}/{dt.month:02d}/"
        f"{dt.year:04d}{dt.month:02d}{dt.day:02d}__{safe_root}__{hash8}.sdx"
    )


def _uuid7_str(ts_ms: int) -> str:
    """Generate an RFC 9562 UUIDv7 string from millisecond UTC timestamp."""
    ts_48 = int(ts_ms) & ((1 << 48) - 1)
    rand_bits = int.from_bytes(os.urandom(10), "big")
    rand_a = (rand_bits >> 62) & 0x0FFF
    rand_b = rand_bits & ((1 << 62) - 1)
    val = (ts_48 << 80) | (0x7 << 76) | (rand_a << 64) | (0x2 << 62) | rand_b
    return str(uuid.UUID(int=val))


def _fsync_dir(directory: Path) -> None:
    """Best-effort directory fsync (no-op on platforms such as Windows)."""
    if sys.platform == "win32" or not hasattr(os, "O_RDONLY"):
        return
    fd = -1
    try:
        fd = os.open(str(directory), os.O_RDONLY)
        os.fsync(fd)
    except OSError:
        pass
    finally:
        if fd >= 0:
            try:
                os.close(fd)
            except OSError:
                pass


def _json_dumps_bytes(obj: Any, *, indent: bool = False) -> bytes:
    """Deterministic UTF-8 JSON serialization using orjson with safe fallback."""
    opts = orjson.OPT_SORT_KEYS
    if indent:
        opts |= orjson.OPT_INDENT_2
    try:
        return orjson.dumps(obj, option=opts, default=str)
    except TypeError:
        return json.dumps(
            obj,
            sort_keys=True,
            ensure_ascii=False,
            indent=2 if indent else None,
            default=str,
        ).encode("utf-8")


def _sha256_file(path: Path) -> tuple[str, int]:
    """Stream-compute (hex_sha256, byte_size) of a file."""
    h = hashlib.sha256()
    total = 0
    with open(path, "rb") as fh:
        while True:
            chunk = fh.read(_CHUNK_SIZE)
            if not chunk:
                break
            h.update(chunk)
            total += len(chunk)
    return h.hexdigest(), total


def _guess_mime_type(relpath: str) -> str:
    ext = Path(relpath).suffix.lower()
    if ext in _EXTRA_MIME_TYPES:
        return _EXTRA_MIME_TYPES[ext]
    mime, _ = mimetypes.guess_type(relpath)
    return mime or "application/octet-stream"


def _decompress_zstd_bytes(data: bytes) -> bytes:
    """Decompress one or more Zstd frames robustly (with or without content size)."""
    dctx = zstd.ZstdDecompressor()
    try:
        return dctx.decompress(data)
    except zstd.ZstdError:
        out = io.BytesIO()
        with dctx.stream_reader(io.BytesIO(data), read_across_frames=True) as reader:
            while True:
                chunk = reader.read(_CHUNK_SIZE)
                if not chunk:
                    break
                out.write(chunk)
        return out.getvalue()


class _HashingWriter:
    """File-like wrapper that counts bytes and computes SHA-256 while writing."""

    def __init__(self, wrapped: BinaryIO) -> None:
        self._wrapped = wrapped
        self.hasher = hashlib.sha256()
        self.bytes_written = 0

    def write(self, data: bytes | bytearray | memoryview) -> int:
        b = bytes(data) if not isinstance(data, bytes) else data
        self._wrapped.write(b)
        self.hasher.update(b)
        self.bytes_written += len(b)
        return len(b)

    def flush(self) -> None:
        self._wrapped.flush()


def _make_zip_info(arcname: str, mtime_s: float | None = None) -> zipfile.ZipInfo:
    norm = normalize_archive_relpath(arcname)
    dt = _dt.datetime.fromtimestamp(
        mtime_s if mtime_s is not None else time.time(), tz=_dt.timezone.utc
    )
    # ZIP timestamps require year >= 1980
    year = max(1980, min(2107, dt.year))
    zinfo = zipfile.ZipInfo(
        filename=norm,
        date_time=(year, dt.month, dt.day, dt.hour, dt.minute, dt.second),
    )
    zinfo.compress_type = zipfile.ZIP_STORED
    zinfo.flag_bits |= _ZIP_UTF8_FLAG
    zinfo.external_attr = (0o100644 & 0xFFFF) << 16
    return zinfo


def _write_zip_bytes(
    zf: zipfile.ZipFile,
    arcname: str,
    data: bytes,
    members: dict[str, dict[str, Any]] | None,
    *,
    mtime_s: float | None = None,
) -> tuple[str, int]:
    norm = normalize_archive_relpath(arcname)
    zinfo = _make_zip_info(norm, mtime_s=mtime_s)
    zinfo.file_size = len(data)
    with zf.open(zinfo, "w", force_zip64=True) as fh:
        fh.write(data)
    digest = hashlib.sha256(data).hexdigest()
    size = len(data)
    if members is not None:
        members[norm] = {"sha256": digest, "bytes": size}
    return digest, size


def _compute_canonical_tree_sha256(session_entries: list[dict[str, Any]]) -> str:
    h = hashlib.sha256()
    for sid, c_sha in sorted(
        (str(s["session_id"]), str(s["canonical_sha256"])) for s in session_entries
    ):
        h.update(sid.encode("utf-8"))
        h.update(b"\x00")
        h.update(c_sha.encode("ascii"))
        h.update(b"\n")
    return h.hexdigest()


# ---------------------------------------------------------------------------
# Thread-safe 64 MiB bounded LRU cache for O(1) frame seeking
# ---------------------------------------------------------------------------

_FRAME_CACHE_MAX_BYTES = 64 * 1024 * 1024
_FRAMES_META_MAX_ENTRIES = 512

_cache_lock = threading.Lock()
_frame_cache: OrderedDict[tuple[str, int, int, int], tuple[list[bytes], int]] = OrderedDict()
_frame_cache_bytes = 0
_frames_meta_cache: OrderedDict[tuple[str, int, int], list[list[int]]] = OrderedDict()


def clear_frame_cache() -> None:
    """Clear the module-level canonical frame & frames-index LRU caches."""
    global _frame_cache_bytes
    with _cache_lock:
        _frame_cache.clear()
        _frame_cache_bytes = 0
        _frames_meta_cache.clear()


def _cache_get_frame(key: tuple[str, int, int, int]) -> list[bytes] | None:
    with _cache_lock:
        entry = _frame_cache.get(key)
        if entry is None:
            return None
        _frame_cache.move_to_end(key)
        return entry[0]


def _cache_put_frame(
    key: tuple[str, int, int, int], lines: list[bytes], raw_size: int
) -> None:
    global _frame_cache_bytes
    if raw_size > _FRAME_CACHE_MAX_BYTES:
        return
    with _cache_lock:
        old = _frame_cache.pop(key, None)
        if old is not None:
            _frame_cache_bytes -= old[1]
        while _frame_cache and (_frame_cache_bytes + raw_size > _FRAME_CACHE_MAX_BYTES):
            _, (_, evicted_sz) = _frame_cache.popitem(last=False)
            _frame_cache_bytes -= evicted_sz
        _frame_cache[key] = (lines, raw_size)
        _frame_cache_bytes += raw_size


def _get_frames_index(
    zf: zipfile.ZipFile,
    path_str: str,
    mtime_ns: int,
    session_idx: int,
) -> list[list[int]]:
    meta_key = (path_str, mtime_ns, session_idx)
    with _cache_lock:
        cached = _frames_meta_cache.get(meta_key)
        if cached is not None:
            _frames_meta_cache.move_to_end(meta_key)
            return cached
    frames_member = f"canonical/s/{session_idx}.frames.json"
    try:
        raw_frames = zf.read(frames_member)
        frames = orjson.loads(raw_frames)
    except (KeyError, orjson.JSONDecodeError, zipfile.BadZipFile) as exc:
        raise ArchiveCorruptError(
            f"Invalid or missing frames index {frames_member} in {path_str}: {exc}"
        ) from exc
    if not isinstance(frames, list):
        raise ArchiveCorruptError(f"frames index {frames_member} is not a list")
    with _cache_lock:
        _frames_meta_cache[meta_key] = frames
        while len(_frames_meta_cache) > _FRAMES_META_MAX_ENTRIES:
            _frames_meta_cache.popitem(last=False)
    return frames


# ---------------------------------------------------------------------------
# Canonical message serialization / deserialization
# ---------------------------------------------------------------------------


def _serialize_canonical_message(
    seq: int,
    rec: MessageRecord,
    raw_ref: dict[str, Any] | None,
    extra_in: dict[str, Any] | None,
) -> bytes:
    tools_out: list[dict[str, Any]] = []
    for tc in rec.tools:
        t_obj: dict[str, Any] = {
            "name": tc.name,
            "call_id": tc.call_id or "",
            "input_summary": tc.input_summary or "",
            "input": tc.input,
            "output": tc.output or "",
            "is_error": bool(tc.is_error),
        }
        if tc.result_preview:
            t_obj["result_preview"] = tc.result_preview
        tools_out.append(t_obj)

    usage_out: dict[str, Any] | None = None
    if rec.usage is not None and rec.usage.has_data():
        usage_out = {
            "input_tokens": int(rec.usage.input_tokens),
            "fresh_input_tokens": int(rec.usage.fresh_input_tokens),
            "cache_read_tokens": int(rec.usage.cache_read_tokens),
            "cache_write_tokens": int(rec.usage.cache_write_tokens),
            "output_tokens": int(rec.usage.output_tokens),
            "reasoning_tokens": int(rec.usage.reasoning_tokens),
            "cost_usd": rec.usage.cost_usd,
        }

    extra: dict[str, Any] = dict(extra_in) if extra_in else {}
    if rec.tool_results and "tool_results" not in extra:
        extra["tool_results"] = rec.tool_results

    cwd = rec.cwd or ""
    if cwd and not cwd.isascii():
        cwd = unicodedata.normalize("NFC", cwd)

    obj: dict[str, Any] = {
        "seq": int(seq),
        "role": rec.role or "assistant",
        "ts_ms": int(rec.ts_ms or 0),
        "model": rec.model or "",
        "cwd": cwd,
        "subagent": bool(rec.subagent),
        "subagent_id": rec.subagent_id or "",
        "text": rec.text or "",
        "reasoning": rec.reasoning or "",
        "tools": tools_out,
        "usage": usage_out,
        "raw_ref": raw_ref,
        "extra": extra,
    }
    return _json_dumps_bytes(obj) + b"\n"


def _deserialize_canonical_message(
    raw_obj: dict[str, Any],
    *,
    agent: str,
    session_id: str,
    default_cwd: str,
    default_subagent: bool,
    locator: dict[str, Any],
) -> MessageRecord:
    tools: list[ToolCall] = []
    for t in raw_obj.get("tools") or []:
        if not isinstance(t, dict):
            continue
        output = str(t.get("output") or "")
        preview = str(t.get("result_preview") or "")
        if not preview and output:
            preview = output[:TOOL_OUTPUT_PREVIEW_CAP]
        tools.append(
            ToolCall(
                name=str(t.get("name") or ""),
                input_summary=str(t.get("input_summary") or ""),
                result_preview=preview,
                output=output,
                input=t.get("input"),
                call_id=str(t.get("call_id") or ""),
                is_error=bool(t.get("is_error", False)),
            )
        )

    usage: UsageStats | None = None
    u_raw = raw_obj.get("usage")
    if isinstance(u_raw, dict):
        u = UsageStats(
            input_tokens=int(u_raw.get("input_tokens") or 0),
            fresh_input_tokens=int(u_raw.get("fresh_input_tokens") or 0),
            cache_read_tokens=int(u_raw.get("cache_read_tokens") or 0),
            cache_write_tokens=int(u_raw.get("cache_write_tokens") or 0),
            output_tokens=int(u_raw.get("output_tokens") or 0),
            reasoning_tokens=int(u_raw.get("reasoning_tokens") or 0),
            cost_usd=u_raw.get("cost_usd"),
        )
        if u.has_data():
            usage = u

    extra = raw_obj.get("extra") if isinstance(raw_obj.get("extra"), dict) else {}
    tool_results = (
        list(extra["tool_results"])
        if isinstance(extra.get("tool_results"), list)
        else []
    )

    return MessageRecord(
        agent=agent,
        session_id=session_id,
        ts_ms=int(raw_obj.get("ts_ms") or 0),
        role=str(raw_obj.get("role") or "assistant"),
        text=str(raw_obj.get("text") or ""),
        reasoning=str(raw_obj.get("reasoning") or ""),
        tools=tools,
        locator=locator,
        subagent=bool(raw_obj.get("subagent", default_subagent)),
        subagent_id=str(raw_obj.get("subagent_id") or ""),
        cwd=str(raw_obj.get("cwd") or default_cwd),
        model=str(raw_obj.get("model") or ""),
        usage=usage,
        tool_results=tool_results,
    )


# ---------------------------------------------------------------------------
# Bundle writer
# ---------------------------------------------------------------------------


def _read_raw_entry_bytes_and_meta(
    entry: RawEntry,
) -> tuple[str, bytes | None, Path | None, str | None, int]:
    """Validate and resolve a RawEntry without following symlinks.

    Returns ``(norm_relpath, data_bytes, src_path, symlink_target, mtime_ns)``.
    When ``symlink_target`` is not None, no file payload is read or stored.
    """
    norm_relpath = normalize_archive_relpath(entry.relpath)
    mtime_ns = int(entry.mtime_ns or 0)

    if entry.symlink_target is not None:
        return norm_relpath, None, None, str(entry.symlink_target), mtime_ns

    if entry.src_path is not None:
        src = Path(entry.src_path)
        if os.path.islink(src):
            target = os.readlink(src)
            try:
                st = os.lstat(src)
                if mtime_ns <= 0:
                    mtime_ns = st.st_mtime_ns
            except OSError:
                pass
            return norm_relpath, None, None, target, mtime_ns
        st = src.stat()
        if mtime_ns <= 0:
            mtime_ns = st.st_mtime_ns
        return norm_relpath, None, src, None, mtime_ns

    if entry.data is not None:
        data = bytes(entry.data)
        return norm_relpath, data, None, None, mtime_ns

    raise ValueError(
        f"RawEntry {entry.relpath!r} must specify data, src_path, or symlink_target"
    )


def _write_tar_zst_member(
    zf: zipfile.ZipFile,
    arcname: str,
    items: list[tuple[str, bytes | None, Path | None, int, dict[str, Any]]],
    members: dict[str, dict[str, Any]],
    *,
    compression_level: int,
    mtime_s: float,
) -> None:
    """Stream-build a deterministic PAX tar compressed as single-frame Zstd into ZIP."""
    zinfo = _make_zip_info(arcname, mtime_s=mtime_s)
    cctx = zstd.ZstdCompressor(
        level=compression_level,
        write_checksum=True,
    )
    with zf.open(zinfo, "w", force_zip64=True) as zip_fh:
        hw = _HashingWriter(zip_fh)
        with cctx.stream_writer(hw, closefd=False) as zst_fh:
            with tarfile.open(
                fileobj=zst_fh, mode="w|", format=tarfile.PAX_FORMAT
            ) as tf:
                for norm_relpath, data, src_path, mtime_ns, manifest_entry in items:
                    ti = tarfile.TarInfo(name=norm_relpath)
                    ti.type = tarfile.REGTYPE
                    ti.mode = 0o644
                    ti.uid = 0
                    ti.gid = 0
                    ti.uname = ""
                    ti.gname = ""
                    ti.mtime = int(mtime_ns // 1_000_000_000) if mtime_ns > 0 else 0
                    if data is not None:
                        ti.size = len(data)
                        manifest_entry["size"] = len(data)
                        manifest_entry["sha256"] = hashlib.sha256(data).hexdigest()
                        tf.addfile(ti, io.BytesIO(data))
                    else:
                        assert src_path is not None
                        sha, size = _sha256_file(src_path)
                        ti.size = size
                        manifest_entry["size"] = size
                        manifest_entry["sha256"] = sha
                        with open(src_path, "rb") as src_fh:
                            tf.addfile(ti, src_fh)
    members[arcname] = {"sha256": hw.hasher.hexdigest(), "bytes": hw.bytes_written}


def write_bundle(
    archive_root: Path,
    agent: str,
    sessions: list[CanonicalSessionInput],
    raw_entries: list[RawEntry],
    *,
    source_host: str = "",
    native_archived: bool = False,
    orphan_subagent: bool = False,
    excluded_redundant: list[str] | None = None,
    include_native_db: bool = False,
    restorable: bool = True,
    restore_spec: dict[str, Any] | None = None,
    compression_level: int = 6,
    frame_target_kb: int = 1024,
) -> BundleWriteResult:
    """Atomically write an immutable `.sdx` (`sdx/1`) dual-layer bundle."""
    if not sessions:
        raise ValueError("write_bundle requires at least one CanonicalSessionInput")

    root = Path(archive_root)
    staging_dir = root / ".staging"
    staging_dir.mkdir(parents=True, exist_ok=True)

    archived_at = int(time.time() * 1000)
    mtime_s = archived_at / 1000.0
    archive_id = _uuid7_str(archived_at)
    eff_host = source_host or socket.gethostname()
    eff_agent = str(agent or sessions[0].meta.agent).strip().lower()
    root_meta = sessions[0].meta
    root_session_id = str(root_meta.session_id)
    frame_target_bytes = max(1024, int(frame_target_kb) * 1024)

    # First pass: validate & normalize all raw entries before creating files
    normalized_raws: list[tuple[RawEntry, str, bytes | None, Path | None, str | None, int]] = []
    seen_relpaths: dict[str, int] = {}
    for entry in raw_entries:
        norm_rel, data, src_path, sym_target, mtime_ns = _read_raw_entry_bytes_and_meta(entry)
        if norm_rel in seen_relpaths:
            # Allow harmless exact duplicate raw entry (e.g. from dual-root merge)
            prev_idx = seen_relpaths[norm_rel]
            prev = normalized_raws[prev_idx]
            if prev[4] == sym_target and sym_target is not None:
                continue
            prev_sha = (
                hashlib.sha256(prev[2]).hexdigest()
                if prev[2] is not None
                else (_sha256_file(prev[3])[0] if prev[3] is not None else "")
            )
            cur_sha = (
                hashlib.sha256(data).hexdigest()
                if data is not None
                else (_sha256_file(src_path)[0] if src_path is not None else "")
            )
            if prev_sha == cur_sha:
                continue
            raise ValueError(f"Duplicate conflicting raw relpath: {norm_rel!r}")
        seen_relpaths[norm_rel] = len(normalized_raws)
        normalized_raws.append((entry, norm_rel, data, src_path, sym_target, mtime_ns))

    tmp_name = f"{sanitize_id(root_session_id, 32)}.tmp.{os.getpid()}.{uuid.uuid4().hex[:8]}"
    tmp_path = staging_dir / tmp_name

    members: dict[str, dict[str, Any]] = {}
    session_entries: list[dict[str, Any]] = []
    cctx_framed = zstd.ZstdCompressor(
        level=compression_level,
        write_checksum=True,
        write_content_size=True,
    )

    try:
        with open(tmp_path, "wb") as out_fh:
            with zipfile.ZipFile(
                out_fh, "w", compression=zipfile.ZIP_STORED, allowZip64=True
            ) as zf:
                # 1. Layer 1: Canonical per-session framed JSONL.ZST + frames.json
                for idx, s_in in enumerate(sessions):
                    meta = s_in.meta
                    msgs = s_in.messages
                    raw_refs = s_in.raw_refs
                    extra_per_msg = s_in.extra_per_msg

                    canon_member = f"canonical/s/{idx}.jsonl.zst"
                    frames_member = f"canonical/s/{idx}.frames.json"
                    frames_index: list[list[int]] = []
                    sess_hasher = hashlib.sha256()
                    canon_raw_bytes = 0
                    usage_agg = UsageStats()
                    models_set: set[str] = set()
                    min_ts = int(meta.first_ts or 0)
                    max_ts = int(meta.last_ts or 0)

                    zinfo = _make_zip_info(canon_member, mtime_s=mtime_s)
                    with zf.open(zinfo, "w", force_zip64=True) as z_fh:
                        hw = _HashingWriter(z_fh)
                        buf_chunks: list[bytes] = []
                        buf_size = 0
                        frame_start_seq = 0
                        frame_count = 0
                        cur_offset = 0

                        def _flush_frame() -> None:
                            nonlocal buf_chunks, buf_size, frame_count, cur_offset
                            payload = b"".join(buf_chunks)
                            comp = cctx_framed.compress(payload)
                            hw.write(comp)
                            frames_index.append(
                                [frame_start_seq, frame_count, cur_offset, len(comp)]
                            )
                            cur_offset += len(comp)
                            buf_chunks = []
                            buf_size = 0
                            frame_count = 0

                        for seq, rec in enumerate(msgs):
                            raw_ref = (
                                raw_refs[seq]
                                if (raw_refs is not None and seq < len(raw_refs))
                                else None
                            )
                            extra_m = (
                                extra_per_msg[seq]
                                if (extra_per_msg is not None and seq < len(extra_per_msg))
                                else None
                            )
                            line_bytes = _serialize_canonical_message(
                                seq, rec, raw_ref, extra_m
                            )
                            sess_hasher.update(line_bytes)
                            canon_raw_bytes += len(line_bytes)

                            if rec.model:
                                models_set.add(rec.model)
                            if rec.usage is not None and rec.usage.has_data():
                                usage_agg.add(rec.usage)
                            if rec.ts_ms > 0:
                                if min_ts <= 0 or rec.ts_ms < min_ts:
                                    min_ts = rec.ts_ms
                                if rec.ts_ms > max_ts:
                                    max_ts = rec.ts_ms

                            if buf_chunks and (buf_size + len(line_bytes) > frame_target_bytes):
                                _flush_frame()
                                frame_start_seq = seq
                            buf_chunks.append(line_bytes)
                            buf_size += len(line_bytes)
                            frame_count += 1

                        if buf_chunks:
                            _flush_frame()
                        elif not msgs:
                            # Empty valid Zstd frame so external `zstd -d` succeeds cleanly
                            hw.write(cctx_framed.compress(b""))

                    members[canon_member] = {
                        "sha256": hw.hasher.hexdigest(),
                        "bytes": hw.bytes_written,
                    }
                    _write_zip_bytes(
                        zf,
                        frames_member,
                        _json_dumps_bytes(frames_index),
                        members,
                        mtime_s=mtime_s,
                    )

                    meta_cwd = meta.cwd or ""
                    if meta_cwd and not meta_cwd.isascii():
                        meta_cwd = unicodedata.normalize("NFC", meta_cwd)

                    session_entries.append(
                        {
                            "idx": idx,
                            "session_id": str(meta.session_id),
                            "parent_session_id": str(meta.parent_session_id or ""),
                            "forked_from_session_id": str(s_in.forked_from_session_id or ""),
                            "subagent": bool(meta.subagent),
                            "subagent_kind": str(s_in.subagent_kind or ""),
                            "title": str(meta.title or ""),
                            "cwd": meta_cwd,
                            "first_ts": min_ts,
                            "last_ts": max_ts,
                            "msg_count": len(msgs),
                            "models": sorted(models_set),
                            "usage": {
                                "input_tokens": usage_agg.input_tokens,
                                "fresh_input_tokens": usage_agg.fresh_input_tokens,
                                "cache_read_tokens": usage_agg.cache_read_tokens,
                                "cache_write_tokens": usage_agg.cache_write_tokens,
                                "output_tokens": usage_agg.output_tokens,
                                "reasoning_tokens": usage_agg.reasoning_tokens,
                                "cost_usd": usage_agg.cost_usd,
                            },
                            "canonical_member": canon_member,
                            "frames_member": frames_member,
                            "canonical_sha256": sess_hasher.hexdigest(),
                            "canonical_raw_bytes": canon_raw_bytes,
                        }
                    )

                # 2. Layer 2: Verbatim raw entries
                raw_manifest_entries: list[dict[str, Any]] = []
                transcript_items: list[tuple[str, bytes | None, Path | None, int, dict[str, Any]]] = []
                sidecar_items: list[tuple[str, bytes | None, Path | None, int, dict[str, Any]]] = []
                native_db_entries: list[tuple[str, bytes | None, Path | None, int, dict[str, Any]]] = []
                media_entries: list[tuple[str, bytes | None, Path | None, int, dict[str, Any]]] = []

                for entry, norm_rel, data, src_path, sym_target, mtime_ns in sorted(
                    normalized_raws, key=lambda x: x[1]
                ):
                    cat = (entry.category or "sidecar").strip().lower()
                    if cat not in ("transcript", "sidecar", "native_db", "media"):
                        raise ValueError(f"Unsupported RawEntry category: {entry.category!r}")
                    if sym_target is not None:
                        # Record symlink solely as metadata in raw/manifest.json (NEVER in tar/zip)
                        raw_manifest_entries.append(
                            {
                                "relpath": norm_rel,
                                "category": cat,
                                "stored_member": "",
                                "tar_path": "",
                                "size": 0,
                                "sha256": "",
                                "original_sha256": entry.original_sha256 or "",
                                "codec_unwrapped": entry.codec_unwrapped or "",
                                "symlink_target": sym_target,
                                "mtime_ns": mtime_ns,
                                "extra": dict(entry.extra) if entry.extra else {},
                            }
                        )
                        continue

                    # Automatically route already-compressed media from sidecar -> media
                    ext = Path(norm_rel).suffix.lower()
                    if cat == "sidecar" and ext in MEDIA_EXTENSIONS:
                        cat = "media"

                    m_entry: dict[str, Any] = {
                        "relpath": norm_rel,
                        "category": cat,
                        "stored_member": "",
                        "tar_path": "",
                        "size": 0,
                        "sha256": "",
                        "original_sha256": entry.original_sha256 or "",
                        "codec_unwrapped": entry.codec_unwrapped or "",
                        "symlink_target": None,
                        "mtime_ns": mtime_ns,
                        "extra": dict(entry.extra) if entry.extra else {},
                    }
                    raw_manifest_entries.append(m_entry)

                    if cat == "transcript":
                        m_entry["stored_member"] = "raw/transcripts.tar.zst"
                        m_entry["tar_path"] = norm_rel
                        transcript_items.append((norm_rel, data, src_path, mtime_ns, m_entry))
                    elif cat == "sidecar":
                        m_entry["stored_member"] = "raw/sidecars.tar.zst"
                        m_entry["tar_path"] = norm_rel
                        sidecar_items.append((norm_rel, data, src_path, mtime_ns, m_entry))
                    elif cat == "native_db":
                        native_db_entries.append((norm_rel, data, src_path, mtime_ns, m_entry))
                    elif cat == "media":
                        media_entries.append((norm_rel, data, src_path, mtime_ns, m_entry))

                if transcript_items:
                    _write_tar_zst_member(
                        zf,
                        "raw/transcripts.tar.zst",
                        transcript_items,
                        members,
                        compression_level=compression_level,
                        mtime_s=mtime_s,
                    )

                if sidecar_items:
                    _write_tar_zst_member(
                        zf,
                        "raw/sidecars.tar.zst",
                        sidecar_items,
                        members,
                        compression_level=compression_level,
                        mtime_s=mtime_s,
                    )

                # Native DBs: single-frame Zstd L6 under raw/native_db/<safe>.db.zst
                used_db_names: set[str] = set()
                cctx_single = zstd.ZstdCompressor(
                    level=compression_level, write_checksum=True
                )
                for norm_rel, data, src_path, _mtime_ns, m_entry in native_db_entries:
                    p_obj = Path(norm_rel)
                    base_stem = p_obj.stem if p_obj.suffix.lower() in (".db", ".sqlite", ".sqlite3") else p_obj.name
                    safe_base = sanitize_id(base_stem, max_len=48)
                    candidate = f"raw/native_db/{safe_base}.db.zst"
                    counter = 1
                    while candidate in used_db_names:
                        candidate = f"raw/native_db/{safe_base}_{counter}.db.zst"
                        counter += 1
                    used_db_names.add(candidate)
                    m_entry["stored_member"] = candidate

                    zinfo = _make_zip_info(candidate, mtime_s=mtime_s)
                    uncomp_hasher = hashlib.sha256()
                    uncomp_size = 0
                    with zf.open(zinfo, "w", force_zip64=True) as zip_fh:
                        hw = _HashingWriter(zip_fh)
                        with cctx_single.stream_writer(hw, closefd=False) as zst_fh:
                            if data is not None:
                                uncomp_hasher.update(data)
                                uncomp_size = len(data)
                                zst_fh.write(data)
                            else:
                                assert src_path is not None
                                with open(src_path, "rb") as src_fh:
                                    while True:
                                        chunk = src_fh.read(_CHUNK_SIZE)
                                        if not chunk:
                                            break
                                        uncomp_hasher.update(chunk)
                                        uncomp_size += len(chunk)
                                        zst_fh.write(chunk)
                    m_entry["size"] = uncomp_size
                    m_entry["sha256"] = uncomp_hasher.hexdigest()
                    members[candidate] = {
                        "sha256": hw.hasher.hexdigest(),
                        "bytes": hw.bytes_written,
                    }

                # Media blobs: ZIP_STORED uncompressed under raw/media/<sha256[:16]>__<safe_name>
                written_media_by_sha: dict[str, str] = {}  # full_sha256 -> member_name
                written_media_members: dict[str, str] = {}  # member_name -> full_sha256
                for norm_rel, data, src_path, _mtime_ns, m_entry in media_entries:
                    if data is not None:
                        sha = hashlib.sha256(data).hexdigest()
                        size = len(data)
                    else:
                        assert src_path is not None
                        sha, size = _sha256_file(src_path)
                    m_entry["sha256"] = sha
                    m_entry["size"] = size

                    if sha in written_media_by_sha:
                        m_entry["stored_member"] = written_media_by_sha[sha]
                        continue

                    p_obj = Path(norm_rel)
                    safe_name = sanitize_id(p_obj.name, max_len=48)
                    member_name = f"raw/media/{sha[:16]}__{safe_name}"
                    suffix_idx = 1
                    while (
                        member_name in written_media_members
                        and written_media_members[member_name] != sha
                    ):
                        member_name = f"raw/media/{sha[:16]}_{suffix_idx}__{safe_name}"
                        suffix_idx += 1
                    m_entry["stored_member"] = member_name

                    zinfo = _make_zip_info(member_name, mtime_s=mtime_s)
                    zinfo.file_size = size
                    with zf.open(zinfo, "w", force_zip64=True) as zip_fh:
                        hw = _HashingWriter(zip_fh)
                        if data is not None:
                            hw.write(data)
                        else:
                            assert src_path is not None
                            with open(src_path, "rb") as src_fh:
                                while True:
                                    chunk = src_fh.read(_CHUNK_SIZE)
                                    if not chunk:
                                        break
                                    hw.write(chunk)
                    members[member_name] = {
                        "sha256": hw.hasher.hexdigest(),
                        "bytes": hw.bytes_written,
                    }
                    written_media_members[member_name] = sha
                    written_media_by_sha[sha] = member_name

                # Write raw/manifest.json
                raw_manifest_obj: dict[str, Any] = {
                    "schema": SDX_RAW_SCHEMA,
                    "agent": eff_agent,
                    "root_session_id": root_session_id,
                    "restore_spec": dict(restore_spec) if restore_spec else {},
                    "entries": raw_manifest_entries,
                }
                _write_zip_bytes(
                    zf,
                    "raw/manifest.json",
                    _json_dumps_bytes(raw_manifest_obj, indent=True),
                    members,
                    mtime_s=mtime_s,
                )

                # 3. Root manifest.json
                canonical_tree_sha256 = _compute_canonical_tree_sha256(session_entries)
                raw_uncompressed_bytes = sum(
                    int(e["size"]) for e in raw_manifest_entries if e["symlink_target"] is None
                )
                has_native_db = bool(include_native_db or native_db_entries)

                manifest: dict[str, Any] = {
                    "schema": SDX_SCHEMA,
                    "archive_id": archive_id,
                    "archived_at": archived_at,
                    "archived_by": f"sessiondex/{_SESSIONDEX_VERSION}",
                    "source_host": eff_host,
                    "source_os": sys.platform,
                    "agent": eff_agent,
                    "root_session_id": root_session_id,
                    "orphan_subagent": bool(orphan_subagent),
                    "native_archived": bool(native_archived),
                    "canonical_tree_sha256": canonical_tree_sha256,
                    "sessions": session_entries,
                    "raw_summary": {
                        "manifest_member": "raw/manifest.json",
                        "file_count": len(raw_manifest_entries),
                        "raw_uncompressed_bytes": raw_uncompressed_bytes,
                        "excluded_redundant": list(excluded_redundant or []),
                        "include_native_db": has_native_db,
                        "restorable": bool(restorable),
                    },
                    "members": members,
                }
                _write_zip_bytes(
                    zf,
                    "manifest.json",
                    _json_dumps_bytes(manifest, indent=True),
                    None,
                    mtime_s=mtime_s,
                )

            out_fh.flush()
            os.fsync(out_fh.fileno())

        # Compute whole-bundle SHA-256 & atomically publish to final relpath
        bundle_sha256, bundle_bytes = _sha256_file(tmp_path)
        root_first_ts = int(session_entries[0]["first_ts"] or 0)
        relpath = bundle_relpath(
            eff_agent,
            root_session_id,
            root_first_ts,
            archived_at,
            canonical_tree_sha256,
        )
        dest_path = root / relpath
        dest_path.parent.mkdir(parents=True, exist_ok=True)
        os.replace(tmp_path, dest_path)
        _fsync_dir(dest_path.parent)

        return BundleWriteResult(
            path=dest_path,
            relpath=relpath,
            archive_id=archive_id,
            bundle_sha256=bundle_sha256,
            canonical_tree_sha256=canonical_tree_sha256,
            bundle_bytes=bundle_bytes,
            manifest=manifest,
        )
    except BaseException:
        try:
            if tmp_path.exists():
                tmp_path.unlink()
        except OSError:
            pass
        raise


# ---------------------------------------------------------------------------
# Readers & Verification
# ---------------------------------------------------------------------------


def read_manifest(path: Path) -> dict[str, Any]:
    """Read and parse the root `manifest.json` from a `.sdx` bundle in O(1)."""
    p = Path(path)
    try:
        with zipfile.ZipFile(p, "r") as zf:
            raw = zf.read("manifest.json")
    except (OSError, zipfile.BadZipFile, KeyError, RuntimeError) as exc:
        raise ArchiveCorruptError(f"Cannot read manifest.json from {p}: {exc}") from exc
    try:
        obj = orjson.loads(raw)
    except orjson.JSONDecodeError as exc:
        raise ArchiveCorruptError(f"Malformed manifest.json in {p}: {exc}") from exc
    if not isinstance(obj, dict):
        raise ArchiveCorruptError(f"manifest.json in {p} is not a JSON object")
    return obj


def read_raw_manifest(path: Path) -> dict[str, Any]:
    """Read and parse `raw/manifest.json` from a `.sdx` bundle."""
    p = Path(path)
    try:
        with zipfile.ZipFile(p, "r") as zf:
            raw = zf.read("raw/manifest.json")
    except (OSError, zipfile.BadZipFile, KeyError, RuntimeError) as exc:
        raise ArchiveCorruptError(f"Cannot read raw/manifest.json from {p}: {exc}") from exc
    try:
        obj = orjson.loads(raw)
    except orjson.JSONDecodeError as exc:
        raise ArchiveCorruptError(f"Malformed raw/manifest.json in {p}: {exc}") from exc
    if not isinstance(obj, dict):
        raise ArchiveCorruptError(f"raw/manifest.json in {p} is not a JSON object")
    return obj


def _assert_safe_zip_member(zinfo: zipfile.ZipInfo) -> str:
    mode = (zinfo.external_attr >> 16) & _UNIX_IFMT_MASK
    if mode == _UNIX_IFLNK:
        raise ArchiveCorruptError(
            f"Forbidden symlink member in .sdx ZIP: {zinfo.filename!r}"
        )
    try:
        norm = normalize_archive_relpath(zinfo.filename)
    except ValueError as exc:
        raise ArchiveCorruptError(f"Unsafe ZIP member path: {exc}") from exc
    if norm != zinfo.filename:
        raise ArchiveCorruptError(
            f"Non-normalized ZIP member path {zinfo.filename!r} (expected {norm!r})"
        )
    return norm


def verify_bundle(path: Path, *, deep: bool = True) -> dict[str, Any]:
    """Independently open and verify a `.sdx` bundle's integrity.

    Verifies ZIP container safety (no symlinks, no path traversal, no duplicate
    or unlisted members), `manifest.json` schema (`sdx/1`), and SHA-256 + byte
    size of every member in `manifest["members"]`.

    When ``deep=True``, additionally decompresses and validates every canonical
    frame (`frames.json` alignment, sequential `seq`, `msg_count`,
    `canonical_sha256`, `canonical_tree_sha256`), validates `raw/manifest.json`,
    and tests decompression & checksums of `raw/*.tar.zst` and
    `raw/native_db/*.db.zst`.

    Raises :class:`ArchiveCorruptError` or :class:`ArchiveVerificationError` on
    any fault.
    """
    p = Path(path)
    if not p.is_file():
        raise ArchiveCorruptError(f"Bundle file does not exist: {p}")

    bundle_sha256, bundle_bytes = _sha256_file(p)

    try:
        zf = zipfile.ZipFile(p, "r")
    except (OSError, zipfile.BadZipFile) as exc:
        raise ArchiveCorruptError(f"Invalid ZIP container {p}: {exc}") from exc

    with zf:
        infos = zf.infolist()
        seen_names: set[str] = set()
        for zi in infos:
            norm = _assert_safe_zip_member(zi)
            if norm in seen_names:
                raise ArchiveCorruptError(f"Duplicate ZIP member in {p}: {norm!r}")
            seen_names.add(norm)

        if "manifest.json" not in seen_names:
            raise ArchiveCorruptError(f"Missing manifest.json in {p}")

        try:
            manifest = orjson.loads(zf.read("manifest.json"))
        except (orjson.JSONDecodeError, zipfile.BadZipFile, RuntimeError) as exc:
            raise ArchiveCorruptError(f"Cannot parse manifest.json in {p}: {exc}") from exc

        if not isinstance(manifest, dict):
            raise ArchiveCorruptError(f"manifest.json in {p} is not an object")

        if manifest.get("schema") != SDX_SCHEMA:
            raise ArchiveVerificationError(
                f"Unsupported schema {manifest.get('schema')!r} in {p} (expected {SDX_SCHEMA!r})"
            )

        members = manifest.get("members")
        if not isinstance(members, dict):
            raise ArchiveVerificationError(f"manifest['members'] missing or invalid in {p}")

        expected_names = set(members.keys())
        actual_non_manifest = seen_names - {"manifest.json"}
        if expected_names != actual_non_manifest:
            missing = sorted(expected_names - actual_non_manifest)
            extra = sorted(actual_non_manifest - expected_names)
            raise ArchiveVerificationError(
                f"ZIP member mismatch in {p}: missing={missing}, unexpected={extra}"
            )

        # Verify byte size and SHA-256 of EVERY declared member
        for name, spec in members.items():
            if not isinstance(spec, dict):
                raise ArchiveVerificationError(f"Invalid member spec for {name!r} in {p}")
            exp_sha = str(spec.get("sha256") or "")
            exp_bytes = int(spec.get("bytes", -1))
            try:
                h = hashlib.sha256()
                actual_bytes = 0
                with zf.open(name, "r") as fh:
                    while True:
                        chunk = fh.read(_CHUNK_SIZE)
                        if not chunk:
                            break
                        h.update(chunk)
                        actual_bytes += len(chunk)
            except (zipfile.BadZipFile, RuntimeError, OSError, KeyError) as exc:
                raise ArchiveCorruptError(f"Failed reading member {name!r} in {p}: {exc}") from exc

            if actual_bytes != exp_bytes:
                raise ArchiveVerificationError(
                    f"Byte size mismatch for {name!r} in {p}: expected {exp_bytes}, got {actual_bytes}"
                )
            actual_sha = h.hexdigest()
            if actual_sha != exp_sha:
                raise ArchiveVerificationError(
                    f"SHA-256 mismatch for {name!r} in {p}: expected {exp_sha}, got {actual_sha}"
                )

        if deep:
            sessions = manifest.get("sessions")
            if not isinstance(sessions, list) or not sessions:
                raise ArchiveVerificationError(f"manifest['sessions'] empty or invalid in {p}")

            # Verify every canonical session stream and frame index
            for s_info in sessions:
                canon_member = str(s_info.get("canonical_member") or "")
                frames_member = str(s_info.get("frames_member") or "")
                exp_count = int(s_info.get("msg_count", -1))
                exp_canon_sha = str(s_info.get("canonical_sha256") or "")
                exp_canon_bytes = int(s_info.get("canonical_raw_bytes", -1))

                if canon_member not in members or frames_member not in members:
                    raise ArchiveVerificationError(
                        f"Missing canonical or frames member for session {s_info.get('session_id')!r}"
                    )
                try:
                    frames = orjson.loads(zf.read(frames_member))
                except orjson.JSONDecodeError as exc:
                    raise ArchiveCorruptError(
                        f"Malformed frames index {frames_member!r} in {p}: {exc}"
                    ) from exc
                if not isinstance(frames, list):
                    raise ArchiveVerificationError(f"frames index {frames_member!r} is not a list")

                canon_zinfo = zf.getinfo(canon_member)
                canon_comp_size = int(members[canon_member]["bytes"])
                sess_hasher = hashlib.sha256()
                total_raw_bytes = 0
                total_lines = 0

                if exp_count == 0:
                    if frames:
                        raise ArchiveVerificationError(
                            f"Session {s_info.get('session_id')!r} has msg_count=0 but non-empty frames"
                        )
                    with zf.open(canon_zinfo, "r") as fh:
                        comp_data = fh.read()
                    if comp_data:
                        try:
                            raw_data = _decompress_zstd_bytes(comp_data)
                        except zstd.ZstdError as exc:
                            raise ArchiveCorruptError(
                                f"Zstd error in empty session {canon_member!r}: {exc}"
                            ) from exc
                        if raw_data:
                            raise ArchiveVerificationError(
                                f"Expected 0 bytes for msg_count=0 in {canon_member!r}"
                            )
                else:
                    if not frames:
                        raise ArchiveVerificationError(
                            f"Session {s_info.get('session_id')!r} has msg_count={exp_count} but empty frames"
                        )
                    expected_seq = 0
                    expected_offset = 0
                    with zf.open(canon_zinfo, "r") as fh:
                        for f_idx, f_entry in enumerate(frames):
                            if not isinstance(f_entry, list) or len(f_entry) != 4:
                                raise ArchiveVerificationError(
                                    f"Malformed frame entry {f_idx} in {frames_member!r}"
                                )
                            start_seq, count, byte_offset, comp_size = (
                                int(f_entry[0]),
                                int(f_entry[1]),
                                int(f_entry[2]),
                                int(f_entry[3]),
                            )
                            if start_seq != expected_seq or count <= 0:
                                raise ArchiveVerificationError(
                                    f"Frame {f_idx} sequence gap in {frames_member!r}: "
                                    f"expected start_seq={expected_seq}, got {start_seq} (count={count})"
                                )
                            if (
                                byte_offset != expected_offset
                                or comp_size <= 0
                                or byte_offset + comp_size > canon_comp_size
                            ):
                                raise ArchiveVerificationError(
                                    f"Frame {f_idx} byte range invalid in {frames_member!r}"
                                )
                            fh.seek(byte_offset)
                            frame_comp = fh.read(comp_size)
                            if len(frame_comp) != comp_size:
                                raise ArchiveCorruptError(
                                    f"Truncated frame {f_idx} in {canon_member!r}"
                                )
                            try:
                                frame_raw = _decompress_zstd_bytes(frame_comp)
                            except zstd.ZstdError as exc:
                                raise ArchiveCorruptError(
                                    f"Zstd frame decompression failed in {canon_member!r} frame {f_idx}: {exc}"
                                ) from exc

                            sess_hasher.update(frame_raw)
                            total_raw_bytes += len(frame_raw)
                            lines = frame_raw.splitlines()
                            if len(lines) != count:
                                raise ArchiveVerificationError(
                                    f"Frame {f_idx} line count mismatch in {canon_member!r}: "
                                    f"expected {count}, got {len(lines)}"
                                )
                            for line_i, line_b in enumerate(lines):
                                try:
                                    rec_obj = orjson.loads(line_b)
                                except orjson.JSONDecodeError as exc:
                                    raise ArchiveCorruptError(
                                        f"Invalid JSON line in {canon_member!r} frame {f_idx}:{line_i}: {exc}"
                                    ) from exc
                                if not isinstance(rec_obj, dict):
                                    raise ArchiveCorruptError(
                                        f"Canonical line is not a JSON object at {canon_member!r} frame {f_idx}:{line_i}"
                                    )
                                if int(rec_obj.get("seq", -1)) != start_seq + line_i:
                                    raise ArchiveVerificationError(
                                        f"Sequence mismatch at {canon_member!r} frame {f_idx}:{line_i}"
                                    )
                            total_lines += len(lines)
                            expected_seq += count
                            expected_offset += comp_size

                    if expected_offset != canon_comp_size:
                        raise ArchiveVerificationError(
                            f"Frames do not cover full {canon_member!r}: {expected_offset} != {canon_comp_size}"
                        )

                if total_lines != exp_count:
                    raise ArchiveVerificationError(
                        f"Message count mismatch in {canon_member!r}: expected {exp_count}, got {total_lines}"
                    )
                if total_raw_bytes != exp_canon_bytes:
                    raise ArchiveVerificationError(
                        f"Canonical raw byte size mismatch in {canon_member!r}: "
                        f"expected {exp_canon_bytes}, got {total_raw_bytes}"
                    )
                if sess_hasher.hexdigest() != exp_canon_sha:
                    raise ArchiveVerificationError(
                        f"Canonical SHA-256 mismatch in {canon_member!r}"
                    )

            # Verify canonical_tree_sha256
            recomputed_tree_sha = _compute_canonical_tree_sha256(sessions)
            if recomputed_tree_sha != manifest.get("canonical_tree_sha256"):
                raise ArchiveVerificationError(
                    f"canonical_tree_sha256 mismatch in {p}: "
                    f"expected {manifest.get('canonical_tree_sha256')}, got {recomputed_tree_sha}"
                )

            # Verify raw/manifest.json and raw payloads
            if "raw/manifest.json" not in members:
                raise ArchiveVerificationError(f"Missing raw/manifest.json in {p}")
            try:
                raw_manifest = orjson.loads(zf.read("raw/manifest.json"))
            except orjson.JSONDecodeError as exc:
                raise ArchiveCorruptError(f"Malformed raw/manifest.json in {p}: {exc}") from exc
            if not isinstance(raw_manifest, dict) or not isinstance(
                raw_manifest.get("entries"), list
            ):
                raise ArchiveVerificationError(f"Invalid raw/manifest.json structure in {p}")

            expected_tar_entries: dict[str, dict[str, dict[str, Any]]] = {
                "raw/transcripts.tar.zst": {},
                "raw/sidecars.tar.zst": {},
            }
            expected_db_entries: dict[str, dict[str, Any]] = {}
            expected_media_entries: dict[str, list[dict[str, Any]]] = {}

            for r_ent in raw_manifest["entries"]:
                try:
                    norm_rel = normalize_archive_relpath(str(r_ent.get("relpath") or ""))
                except ValueError as exc:
                    raise ArchiveCorruptError(
                        f"Unsafe relpath in raw/manifest.json: {exc}"
                    ) from exc
                if r_ent.get("symlink_target") is not None:
                    if r_ent.get("stored_member"):
                        raise ArchiveVerificationError(
                            f"Symlink entry {norm_rel!r} must not reference stored_member"
                        )
                    continue
                stored = str(r_ent.get("stored_member") or "")
                if stored not in members:
                    raise ArchiveVerificationError(
                        f"raw/manifest.json references missing member {stored!r} for {norm_rel!r}"
                    )
                if stored in expected_tar_entries:
                    tar_p = str(r_ent.get("tar_path") or norm_rel)
                    expected_tar_entries[stored][tar_p] = r_ent
                elif stored.startswith("raw/native_db/"):
                    expected_db_entries[stored] = r_ent
                elif stored.startswith("raw/media/"):
                    expected_media_entries.setdefault(stored, []).append(r_ent)

            # Decompress & verify raw/*.tar.zst members
            dctx = zstd.ZstdDecompressor()
            for tar_member in ("raw/transcripts.tar.zst", "raw/sidecars.tar.zst"):
                if tar_member not in members:
                    continue
                seen_tar: set[str] = set()
                try:
                    with zf.open(tar_member, "r") as zip_fh:
                        with dctx.stream_reader(zip_fh, read_across_frames=True) as zst_fh:
                            with tarfile.open(fileobj=zst_fh, mode="r|") as tf:
                                for ti in tf:
                                    if ti.issym() or ti.islnk() or ti.isdev() or ti.isfifo():
                                        raise ArchiveCorruptError(
                                            f"Forbidden non-regular tar entry {ti.name!r} in {tar_member!r}"
                                        )
                                    try:
                                        norm_name = normalize_archive_relpath(ti.name)
                                    except ValueError as exc:
                                        raise ArchiveCorruptError(
                                            f"Unsafe tar member path in {tar_member!r}: {exc}"
                                        ) from exc
                                    if norm_name in seen_tar:
                                        raise ArchiveCorruptError(
                                            f"Duplicate tar member {norm_name!r} in {tar_member!r}"
                                        )
                                    seen_tar.add(norm_name)
                                    if not ti.isfile():
                                        continue
                                    ef = tf.extractfile(ti)
                                    h = hashlib.sha256()
                                    sz = 0
                                    if ef is not None:
                                        while True:
                                            chunk = ef.read(_CHUNK_SIZE)
                                            if not chunk:
                                                break
                                            h.update(chunk)
                                            sz += len(chunk)
                                    exp = expected_tar_entries[tar_member].get(norm_name)
                                    if exp is None:
                                        raise ArchiveVerificationError(
                                            f"Unlisted tar member {norm_name!r} in {tar_member!r}"
                                        )
                                    if sz != int(exp.get("size", -1)):
                                        raise ArchiveVerificationError(
                                            f"Tar member size mismatch for {norm_name!r} in {tar_member!r}"
                                        )
                                    if h.hexdigest() != str(exp.get("sha256") or ""):
                                        raise ArchiveVerificationError(
                                            f"Tar member SHA-256 mismatch for {norm_name!r} in {tar_member!r}"
                                        )
                except (zstd.ZstdError, tarfile.TarError) as exc:
                    raise ArchiveCorruptError(
                        f"Failed decompressing/reading {tar_member!r} in {p}: {exc}"
                    ) from exc

                missing_tar = set(expected_tar_entries[tar_member].keys()) - seen_tar
                if missing_tar:
                    raise ArchiveVerificationError(
                        f"Missing tar entries in {tar_member!r}: {sorted(missing_tar)}"
                    )

            # Decompress & verify raw/native_db/*.zst members
            for db_member in sorted(m for m in members if m.startswith("raw/native_db/")):
                exp = expected_db_entries.get(db_member)
                if exp is None:
                    raise ArchiveVerificationError(
                        f"Unlisted native_db member {db_member!r} in {p}"
                    )
                try:
                    h = hashlib.sha256()
                    sz = 0
                    with zf.open(db_member, "r") as zip_fh:
                        with dctx.stream_reader(zip_fh, read_across_frames=True) as zst_fh:
                            while True:
                                chunk = zst_fh.read(_CHUNK_SIZE)
                                if not chunk:
                                    break
                                h.update(chunk)
                                sz += len(chunk)
                except zstd.ZstdError as exc:
                    raise ArchiveCorruptError(
                        f"Zstd decompression failed for {db_member!r} in {p}: {exc}"
                    ) from exc
                if sz != int(exp.get("size", -1)) or h.hexdigest() != str(exp.get("sha256") or ""):
                    raise ArchiveVerificationError(
                        f"native_db uncompressed integrity mismatch for {db_member!r} in {p}"
                    )

            # Cross-check raw/media/* against raw/manifest.json
            for media_member, r_list in expected_media_entries.items():
                m_spec = members[media_member]
                for r_ent in r_list:
                    if (
                        int(r_ent.get("size", -1)) != int(m_spec["bytes"])
                        or str(r_ent.get("sha256") or "") != str(m_spec["sha256"])
                    ):
                        raise ArchiveVerificationError(
                            f"Media integrity mismatch between manifest and raw/manifest for {media_member!r}"
                        )

    return {
        "ok": True,
        "path": str(p),
        "bundle_sha256": bundle_sha256,
        "bundle_bytes": bundle_bytes,
        "schema": manifest["schema"],
        "archive_id": manifest.get("archive_id", ""),
        "agent": manifest.get("agent", ""),
        "root_session_id": manifest.get("root_session_id", ""),
        "canonical_tree_sha256": manifest.get("canonical_tree_sha256", ""),
        "session_count": len(manifest.get("sessions") or []),
        "member_count": len(manifest.get("members") or {}),
        "deep": deep,
        "manifest": manifest,
    }


# ---------------------------------------------------------------------------
# Canonical Iteration & O(1) Frame Seek
# ---------------------------------------------------------------------------


def iter_canonical_messages(
    path: Path,
    session_idx: int,
    *,
    agent: str = "",
    mount_id: str = "",
    relpath: str = "",
) -> Iterator[tuple[MessageRecord, dict[str, Any]]]:
    """Stream canonical messages for *session_idx* from a `.sdx` bundle.

    Yields ``(MessageRecord, canonical_dict)`` tuples with mount-relative
    ``sdx`` locators containing exact ``(frame, line_in_frame)`` coordinates.
    """
    p = Path(path)
    try:
        zf = zipfile.ZipFile(p, "r")
    except (OSError, zipfile.BadZipFile) as exc:
        raise ArchiveCorruptError(f"Cannot open bundle {p}: {exc}") from exc

    with zf:
        try:
            manifest = orjson.loads(zf.read("manifest.json"))
        except (KeyError, orjson.JSONDecodeError, zipfile.BadZipFile) as exc:
            raise ArchiveCorruptError(f"Cannot read manifest.json in {p}: {exc}") from exc

        sessions = manifest.get("sessions") or []
        s_info = next(
            (s for s in sessions if int(s.get("idx", -1)) == int(session_idx)),
            None,
        )
        if s_info is None:
            raise KeyError(f"Session index {session_idx} not found in {p}")

        eff_agent = agent or str(manifest.get("agent") or "")
        session_id = str(s_info["session_id"])
        default_cwd = str(s_info.get("cwd") or "")
        default_subagent = bool(s_info.get("subagent", False))
        canon_member = str(s_info.get("canonical_member") or f"canonical/s/{session_idx}.jsonl.zst")
        frames_member = str(s_info.get("frames_member") or f"canonical/s/{session_idx}.frames.json")

        try:
            frames = orjson.loads(zf.read(frames_member))
        except (KeyError, orjson.JSONDecodeError, zipfile.BadZipFile) as exc:
            raise ArchiveCorruptError(f"Cannot read {frames_member} in {p}: {exc}") from exc

        if not frames:
            return

        zinfo = zf.getinfo(canon_member)
        with zf.open(zinfo, "r") as member_fh:
            for frame_idx, f_entry in enumerate(frames):
                start_seq, _count, byte_offset, comp_size = (
                    int(f_entry[0]),
                    int(f_entry[1]),
                    int(f_entry[2]),
                    int(f_entry[3]),
                )
                member_fh.seek(byte_offset)
                comp_data = member_fh.read(comp_size)
                try:
                    raw_frame = _decompress_zstd_bytes(comp_data)
                except zstd.ZstdError as exc:
                    raise ArchiveCorruptError(
                        f"Failed decompressing frame {frame_idx} of {canon_member} in {p}: {exc}"
                    ) from exc

                for line_i, line_b in enumerate(raw_frame.splitlines()):
                    if not line_b:
                        continue
                    try:
                        raw_obj = orjson.loads(line_b)
                    except orjson.JSONDecodeError as exc:
                        raise ArchiveCorruptError(
                            f"Invalid JSON at {canon_member} frame {frame_idx}:{line_i}: {exc}"
                        ) from exc
                    seq = int(raw_obj.get("seq", start_seq + line_i))
                    locator = {
                        "kind": "sdx",
                        "mount_id": mount_id,
                        "relpath": relpath,
                        "session_idx": int(session_idx),
                        "session_id": session_id,
                        "seq": seq,
                        "frame": int(frame_idx),
                        "line_in_frame": int(line_i),
                    }
                    rec = _deserialize_canonical_message(
                        raw_obj,
                        agent=eff_agent,
                        session_id=session_id,
                        default_cwd=default_cwd,
                        default_subagent=default_subagent,
                        locator=locator,
                    )
                    yield rec, raw_obj


def read_canonical_line(
    path: Path, session_idx: int, frame: int, line_in_frame: int
) -> dict[str, Any]:
    """O(1) spec-safe frame-seek read of a single canonical message record.

    Uses ``ZipFile.open(zinfo)`` + ``seek(byte_offset)`` + ``read(comp_size)``
    with a thread-safe 64 MiB bounded LRU cache keyed by
    ``(str(path), mtime_ns, session_idx, frame)``.
    """
    p = Path(path)
    st = p.stat()
    path_str = str(p)
    s_idx = int(session_idx)
    f_idx = int(frame)
    l_idx = int(line_in_frame)
    cache_key = (path_str, st.st_mtime_ns, s_idx, f_idx)

    lines = _cache_get_frame(cache_key)
    if lines is None:
        try:
            with zipfile.ZipFile(p, "r") as zf:
                frames = _get_frames_index(zf, path_str, st.st_mtime_ns, s_idx)
                if f_idx < 0 or f_idx >= len(frames):
                    raise IndexError(
                        f"Frame {f_idx} out of range (0..{len(frames) - 1}) for session {s_idx}"
                    )
                _start_seq, _count, byte_offset, comp_size = (
                    int(frames[f_idx][0]),
                    int(frames[f_idx][1]),
                    int(frames[f_idx][2]),
                    int(frames[f_idx][3]),
                )
                canon_member = f"canonical/s/{s_idx}.jsonl.zst"
                zinfo = zf.getinfo(canon_member)
                with zf.open(zinfo, "r") as member_fh:
                    member_fh.seek(byte_offset)
                    comp_data = member_fh.read(comp_size)
        except (zipfile.BadZipFile, KeyError, RuntimeError) as exc:
            raise ArchiveCorruptError(
                f"Failed seeking frame {f_idx} in {p}: {exc}"
            ) from exc

        try:
            raw_frame = _decompress_zstd_bytes(comp_data)
        except zstd.ZstdError as exc:
            raise ArchiveCorruptError(
                f"Failed decompressing frame {f_idx} in {p}: {exc}"
            ) from exc

        lines = raw_frame.splitlines()
        _cache_put_frame(cache_key, lines, len(raw_frame))

    if l_idx < 0 or l_idx >= len(lines):
        raise IndexError(
            f"line_in_frame {l_idx} out of range (0..{len(lines) - 1}) in frame {f_idx}"
        )
    try:
        obj = orjson.loads(lines[l_idx])
    except orjson.JSONDecodeError as exc:
        raise ArchiveCorruptError(
            f"Malformed canonical JSON at session {s_idx} frame {f_idx}:{l_idx}: {exc}"
        ) from exc
    if not isinstance(obj, dict):
        raise ArchiveCorruptError("Canonical record is not a JSON object")
    return obj


# ---------------------------------------------------------------------------
# Raw Layer Inspection, Artifact Access & Safe Extraction
# ---------------------------------------------------------------------------


def _extract_tar_zst_entry_bytes(
    zf: zipfile.ZipFile,
    tar_member: str,
    entry_path: str,
    *,
    max_bytes: int | None = None,
) -> bytes:
    target = normalize_archive_relpath(entry_path)
    dctx = zstd.ZstdDecompressor()
    with zf.open(tar_member, "r") as zip_fh:
        with dctx.stream_reader(zip_fh, read_across_frames=True) as zst_fh:
            with tarfile.open(fileobj=zst_fh, mode="r|") as tf:
                for ti in tf:
                    if ti.issym() or ti.islnk() or ti.isdev() or ti.isfifo():
                        raise ArchiveCorruptError(
                            f"Forbidden non-regular tar entry {ti.name!r} in {tar_member!r}"
                        )
                    norm_name = normalize_archive_relpath(ti.name)
                    if norm_name == target:
                        if max_bytes is not None and ti.size > max_bytes:
                            raise ValueError(
                                f"Entry {target!r} ({ti.size} B) exceeds max_bytes ({max_bytes})"
                            )
                        ef = tf.extractfile(ti)
                        if ef is None:
                            return b""
                        if max_bytes is not None:
                            data = ef.read(max_bytes + 1)
                            if len(data) > max_bytes:
                                raise ValueError(
                                    f"Entry {target!r} exceeds max_bytes ({max_bytes})"
                                )
                            return data
                        return ef.read()
    raise KeyError(f"Tar entry {target!r} not found in {tar_member!r}")


def read_raw_member_entry(
    path: Path,
    member: str,
    entry_path: str = "",
    line: int | None = None,
) -> Any:
    """Read an entry from the raw layer of a `.sdx` bundle (for `raw_ref` lookups)."""
    p = Path(path)
    norm_member = normalize_archive_relpath(member)
    with zipfile.ZipFile(p, "r") as zf:
        if norm_member.endswith(".tar.zst"):
            if not entry_path:
                names: list[str] = []
                dctx = zstd.ZstdDecompressor()
                with zf.open(norm_member, "r") as zip_fh:
                    with dctx.stream_reader(zip_fh, read_across_frames=True) as zst_fh:
                        with tarfile.open(fileobj=zst_fh, mode="r|") as tf:
                            for ti in tf:
                                names.append(ti.name)
                return names
            raw_bytes = _extract_tar_zst_entry_bytes(zf, norm_member, entry_path)
        elif norm_member.endswith(".json"):
            return orjson.loads(zf.read(norm_member))
        elif norm_member.endswith(".zst"):
            raw_bytes = _decompress_zstd_bytes(zf.read(norm_member))
        else:
            return zf.read(norm_member)

    if line is not None:
        lines = raw_bytes.splitlines()
        idx = int(line) - 1 if int(line) >= 1 else 0
        if idx < 0 or idx >= len(lines):
            raise IndexError(f"Line {line} out of range (1..{len(lines)})")
        target_line = lines[idx]
        try:
            return orjson.loads(target_line)
        except orjson.JSONDecodeError:
            return target_line.decode("utf-8", errors="replace")

    if entry_path.endswith(".json"):
        try:
            return orjson.loads(raw_bytes)
        except orjson.JSONDecodeError:
            pass
    try:
        return raw_bytes.decode("utf-8")
    except UnicodeDecodeError:
        return raw_bytes


def list_bundle_artifacts(path: Path) -> list[dict[str, Any]]:
    """List raw artifacts (`media`, `sidecar`, `transcript`, `native_db`) from `raw/manifest.json`."""
    raw_manifest = read_raw_manifest(path)
    out: list[dict[str, Any]] = []
    for entry in raw_manifest.get("entries") or []:
        if not isinstance(entry, dict):
            continue
        if entry.get("symlink_target") is not None:
            continue
        relpath = str(entry.get("relpath") or "")
        out.append(
            {
                "key": relpath,
                "relpath": relpath,
                "category": str(entry.get("category") or "sidecar"),
                "stored_member": str(entry.get("stored_member") or ""),
                "size": int(entry.get("size") or 0),
                "sha256": str(entry.get("sha256") or ""),
                "mime_type": _guess_mime_type(relpath),
            }
        )
    return out


def read_bundle_artifact(
    path: Path, artifact_key: str, *, max_bytes: int = 20_000_000
) -> tuple[bytes, str]:
    """Read a single artifact from a `.sdx` bundle, returning ``(bytes, mime_type)``."""
    p = Path(path)
    raw_manifest = read_raw_manifest(p)
    norm_key = normalize_archive_relpath(artifact_key)

    matched: dict[str, Any] | None = None
    for entry in raw_manifest.get("entries") or []:
        if not isinstance(entry, dict):
            continue
        if entry.get("relpath") == norm_key or entry.get("stored_member") == norm_key:
            matched = entry
            break

    if matched is None:
        raise KeyError(f"Artifact {artifact_key!r} not found in {p}")
    if matched.get("symlink_target") is not None:
        raise ValueError(f"Artifact {artifact_key!r} is a symlink metadata record")

    declared_size = int(matched.get("size") or 0)
    if declared_size > max_bytes:
        raise ValueError(
            f"Artifact {artifact_key!r} ({declared_size} B) exceeds max_bytes ({max_bytes})"
        )

    stored = str(matched.get("stored_member") or "")
    relpath = str(matched.get("relpath") or norm_key)
    mime = _guess_mime_type(relpath)

    with zipfile.ZipFile(p, "r") as zf:
        if stored.endswith(".tar.zst"):
            tar_path = str(matched.get("tar_path") or relpath)
            data = _extract_tar_zst_entry_bytes(zf, stored, tar_path, max_bytes=max_bytes)
        elif stored.startswith("raw/native_db/") and stored.endswith(".zst"):
            dctx = zstd.ZstdDecompressor()
            buf = io.BytesIO()
            total = 0
            with zf.open(stored, "r") as zip_fh:
                with dctx.stream_reader(zip_fh, read_across_frames=True) as zst_fh:
                    while True:
                        chunk = zst_fh.read(_CHUNK_SIZE)
                        if not chunk:
                            break
                        total += len(chunk)
                        if total > max_bytes:
                            raise ValueError(
                                f"Artifact {artifact_key!r} exceeds max_bytes ({max_bytes})"
                            )
                        buf.write(chunk)
            data = buf.getvalue()
        else:
            zinfo = zf.getinfo(stored)
            if zinfo.file_size > max_bytes:
                raise ValueError(
                    f"Artifact {artifact_key!r} ({zinfo.file_size} B) exceeds max_bytes ({max_bytes})"
                )
            with zf.open(zinfo, "r") as fh:
                data = fh.read(max_bytes + 1)
                if len(data) > max_bytes:
                    raise ValueError(
                        f"Artifact {artifact_key!r} exceeds max_bytes ({max_bytes})"
                    )

    return data, mime


def _safe_extract_target(dest_root: Path, relpath: str) -> Path:
    try:
        norm = normalize_archive_relpath(relpath)
    except ValueError as exc:
        raise ArchiveCorruptError(f"Unsafe extraction path: {exc}") from exc
    target = (dest_root / norm).resolve()
    if target != dest_root and dest_root not in target.parents:
        raise ArchiveCorruptError(
            f"Path traversal blocked during extraction: {relpath!r} -> {target}"
        )
    return target


def extract_raw_tree(path: Path, dest_dir: Path) -> dict[str, Any]:
    """Zip-slip and tar-traversal safe extraction of the `raw/` layer for restore.

    Never creates OS symlinks or hardlinks (symlink metadata entries are
    returned in ``symlinks_skipped``). Verifies SHA-256 of extracted entries
    against `raw/manifest.json`.
    """
    p = Path(path)
    dest = Path(dest_dir)
    dest.mkdir(parents=True, exist_ok=True)
    dest_root = dest.resolve()

    raw_manifest = read_raw_manifest(p)
    entries = raw_manifest.get("entries") or []

    tar_expected: dict[str, dict[str, dict[str, Any]]] = {
        "raw/transcripts.tar.zst": {},
        "raw/sidecars.tar.zst": {},
    }
    media_entries: list[dict[str, Any]] = []
    db_entries: list[dict[str, Any]] = []
    symlinks_skipped: list[dict[str, Any]] = []

    for ent in entries:
        if not isinstance(ent, dict):
            continue
        norm_rel = normalize_archive_relpath(str(ent.get("relpath") or ""))
        if ent.get("symlink_target") is not None:
            symlinks_skipped.append(
                {
                    "relpath": norm_rel,
                    "symlink_target": str(ent["symlink_target"]),
                    "category": str(ent.get("category") or ""),
                }
            )
            continue
        stored = str(ent.get("stored_member") or "")
        if stored in tar_expected:
            tar_expected[stored][str(ent.get("tar_path") or norm_rel)] = ent
        elif stored.startswith("raw/native_db/"):
            db_entries.append(ent)
        elif stored.startswith("raw/media/"):
            media_entries.append(ent)

    extracted_files: list[str] = []
    total_bytes = 0
    dctx = zstd.ZstdDecompressor()

    with zipfile.ZipFile(p, "r") as zf:
        namelist = set(zf.namelist())

        # 1. Extract tar.zst archives
        for tar_member in ("raw/transcripts.tar.zst", "raw/sidecars.tar.zst"):
            if tar_member not in namelist:
                continue
            with zf.open(tar_member, "r") as zip_fh:
                with dctx.stream_reader(zip_fh, read_across_frames=True) as zst_fh:
                    with tarfile.open(fileobj=zst_fh, mode="r|") as tf:
                        for ti in tf:
                            if ti.issym() or ti.islnk() or ti.isdev() or ti.isfifo():
                                raise ArchiveCorruptError(
                                    f"Refusing to extract non-regular tar entry {ti.name!r}"
                                )
                            if not ti.isfile():
                                continue
                            norm_name = normalize_archive_relpath(ti.name)
                            target = _safe_extract_target(dest_root, norm_name)
                            target.parent.mkdir(parents=True, exist_ok=True)
                            ef = tf.extractfile(ti)
                            h = hashlib.sha256()
                            sz = 0
                            with open(target, "wb") as out_fh:
                                if ef is not None:
                                    while True:
                                        chunk = ef.read(_CHUNK_SIZE)
                                        if not chunk:
                                            break
                                        out_fh.write(chunk)
                                        h.update(chunk)
                                        sz += len(chunk)
                            exp = tar_expected[tar_member].get(norm_name)
                            if exp is not None:
                                exp_sha = str(exp.get("sha256") or "")
                                if exp_sha and h.hexdigest() != exp_sha:
                                    raise ArchiveVerificationError(
                                        f"Checksum mismatch extracting {norm_name!r}"
                                    )
                            extracted_files.append(norm_name)
                            total_bytes += sz

        # 2. Extract media blobs back to their original relpaths
        for ent in media_entries:
            norm_rel = normalize_archive_relpath(str(ent["relpath"]))
            stored = str(ent["stored_member"])
            target = _safe_extract_target(dest_root, norm_rel)
            target.parent.mkdir(parents=True, exist_ok=True)
            h = hashlib.sha256()
            sz = 0
            with zf.open(stored, "r") as in_fh, open(target, "wb") as out_fh:
                while True:
                    chunk = in_fh.read(_CHUNK_SIZE)
                    if not chunk:
                        break
                    out_fh.write(chunk)
                    h.update(chunk)
                    sz += len(chunk)
            exp_sha = str(ent.get("sha256") or "")
            if exp_sha and h.hexdigest() != exp_sha:
                raise ArchiveVerificationError(f"Checksum mismatch extracting media {norm_rel!r}")
            extracted_files.append(norm_rel)
            total_bytes += sz

        # 3. Extract native_db blobs back to their original relpaths
        for ent in db_entries:
            norm_rel = normalize_archive_relpath(str(ent["relpath"]))
            stored = str(ent["stored_member"])
            target = _safe_extract_target(dest_root, norm_rel)
            target.parent.mkdir(parents=True, exist_ok=True)
            h = hashlib.sha256()
            sz = 0
            with zf.open(stored, "r") as zip_fh:
                with dctx.stream_reader(zip_fh, read_across_frames=True) as zst_fh:
                    with open(target, "wb") as out_fh:
                        while True:
                            chunk = zst_fh.read(_CHUNK_SIZE)
                            if not chunk:
                                break
                            out_fh.write(chunk)
                            h.update(chunk)
                            sz += len(chunk)
            exp_sha = str(ent.get("sha256") or "")
            if exp_sha and h.hexdigest() != exp_sha:
                raise ArchiveVerificationError(
                    f"Checksum mismatch extracting native_db {norm_rel!r}"
                )
            extracted_files.append(norm_rel)
            total_bytes += sz

    return {
        "dest_dir": str(dest_root),
        "extracted_files": sorted(extracted_files),
        "extracted_count": len(extracted_files),
        "extracted_bytes": total_bytes,
        "symlinks_skipped": symlinks_skipped,
        "restore_spec": raw_manifest.get("restore_spec") or {},
        "raw_manifest": raw_manifest,
    }
