"""Base abstractions, safety guards, SQLite utilities, and high-level archive orchestrators.

All 8 per-agent archivers subclass :class:`AgentArchiver` and plug into
:func:`plan_archive`, :func:`run_archive`, :func:`purge_sources_for_batch`,
:func:`restore_session`, :func:`scan_caches`, and :func:`clean_caches`.
"""
from __future__ import annotations

import abc
import base64
import datetime as _dt
import fnmatch
import hashlib
import json
import os
import shutil
import socket
import sqlite3
import stat
import sys
import tempfile
import time
import uuid
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable, Sequence

import orjson

from ...config import Config
from ...provider.sqlite_provider import sqlite_readonly_uri
from ..errors import (
    ArchiveActiveSessionError,
    ArchiveCorruptError,
    ArchiveError,
    ArchiveOfflineError,
    ArchiveVerificationError,
)
from ..format import (
    MEDIA_EXTENSIONS,
    SDX_SCHEMA,
    BundleWriteResult,
    CanonicalSessionInput,
    RawEntry,
    extract_raw_tree,
    normalize_archive_relpath,
    read_manifest,
    verify_bundle,
    write_bundle,
)
from ..mounts import (
    LEDGER_FILENAME,
    SENTINEL_FILENAME,
    append_ledger,
    ensure_archive_root,
    read_ledger,
)
from ..provider import make_sdx_uri

try:
    import fcntl as _fcntl
except ImportError:  # Windows
    _fcntl = None  # type: ignore[assignment]

try:
    import msvcrt as _msvcrt
except ImportError:  # POSIX
    _msvcrt = None  # type: ignore[assignment]


BLOB_SENTINEL_KEY = "__sdx_blob_b64__"


# ---------------------------------------------------------------------------
# Core Data Models
# ---------------------------------------------------------------------------


@dataclass
class ArchiveOptions:
    """User-configurable archival & safety knobs (user-confirmed defaults)."""

    include_antigravity_db: bool = False
    include_opencode_events: bool = False
    include_kimi_server_events: bool = False
    compression_level: int = 6
    frame_target_kb: int = 1024
    active_grace_seconds: int = 300
    source_host: str = ""
    force_online_sqlite: bool = False


@dataclass
class ArchivePlanItem:
    """One atomic root session tree discovered for potential archival."""

    agent: str
    root_session_id: str
    session_ids: list[str]
    title: str
    cwd: str
    first_ts: int
    last_ts: int
    estimated_bytes: int
    native_archived: bool
    orphan_subagent: bool
    active_reason: str = ""
    source_fingerprints: dict[str, tuple[int, int]] = field(default_factory=dict)
    meta: dict[str, Any] = field(default_factory=dict)

    def to_dict(self) -> dict[str, Any]:
        return {
            "agent": self.agent,
            "root_session_id": self.root_session_id,
            "session_ids": list(self.session_ids),
            "title": self.title,
            "cwd": self.cwd,
            "first_ts": self.first_ts,
            "last_ts": self.last_ts,
            "estimated_bytes": self.estimated_bytes,
            "native_archived": self.native_archived,
            "orphan_subagent": self.orphan_subagent,
            "active_reason": self.active_reason,
            "source_fingerprints": {
                k: [int(v[0]), int(v[1])] for k, v in self.source_fingerprints.items()
            },
        }


@dataclass
class CacheAdvisory:
    """Advisory entry for a large non-session cache or backup directory."""

    id: str
    agent: str
    path: Path
    bytes: int
    description: str
    safe_when_offline: bool

    def to_dict(self) -> dict[str, Any]:
        return {
            "id": self.id,
            "agent": self.agent,
            "path": str(self.path),
            "bytes": self.bytes,
            "description": self.description,
            "safe_when_offline": self.safe_when_offline,
        }


@dataclass
class ArchivePlan:
    """Output of :func:`plan_archive`."""

    items: list[ArchivePlanItem]
    skipped_active: list[ArchivePlanItem]
    cache_advisories: list[CacheAdvisory]
    total_estimated_bytes: int
    skipped_bytes: int

    def to_dict(self) -> dict[str, Any]:
        return {
            "items": [i.to_dict() for i in self.items],
            "skipped_active": [i.to_dict() for i in self.skipped_active],
            "cache_advisories": [c.to_dict() for c in self.cache_advisories],
            "total_estimated_bytes": self.total_estimated_bytes,
            "skipped_bytes": self.skipped_bytes,
        }


@dataclass
class ArchivedBundleRef:
    """Reference to one on-disk `.sdx` bundle covering a session tree."""

    mount_id: str
    mount_label: str
    mount_root: str
    relpath: str
    path: str
    archive_id: str
    root_session_id: str
    session_ids: list[str]
    bundle_bytes: int
    archived_at: int
    restorable: bool = True
    online: bool = True

    def to_dict(self) -> dict[str, Any]:
        return {
            "mount_id": self.mount_id,
            "mount_label": self.mount_label,
            "mount_root": self.mount_root,
            "relpath": self.relpath,
            "path": self.path,
            "archive_id": self.archive_id,
            "root_session_id": self.root_session_id,
            "session_ids": list(self.session_ids),
            "bundle_bytes": self.bundle_bytes,
            "archived_at": self.archived_at,
            "restorable": self.restorable,
            "online": self.online,
        }


@dataclass
class DeletePlanItem:
    """One atomic session tree (live, archived, dual-resident, or stale-index) planned for deletion."""

    agent: str
    root_session_id: str
    session_ids: list[str]
    title: str
    cwd: str
    first_ts: int
    last_ts: int
    has_live: bool = False
    live_bytes: int = 0
    has_archive: bool = False
    archive_bytes: int = 0
    archive_offline: bool = False
    offline_mount_id: str = ""
    offline_mount_label: str = ""
    offline_mount_path: str = ""
    stale_index_only: bool = False
    active_reason: str = ""
    is_child_lookup: bool = False
    archive_bundles: list[ArchivedBundleRef] = field(default_factory=list)
    live_item: ArchivePlanItem | None = None

    @property
    def total_bytes(self) -> int:
        return int(self.live_bytes) + int(self.archive_bytes)

    def to_dict(self) -> dict[str, Any]:
        return {
            "agent": self.agent,
            "root_session_id": self.root_session_id,
            "session_ids": list(self.session_ids),
            "tree_count": max(1, len(self.session_ids)),
            "title": self.title,
            "cwd": self.cwd,
            "first_ts": self.first_ts,
            "last_ts": self.last_ts,
            "has_live": self.has_live,
            "live_bytes": self.live_bytes,
            "has_archive": self.has_archive,
            "archive_bytes": self.archive_bytes,
            "total_bytes": self.total_bytes,
            "archive_offline": self.archive_offline,
            "offline_mount_id": self.offline_mount_id,
            "offline_mount_label": self.offline_mount_label,
            "offline_mount_path": self.offline_mount_path,
            "stale_index_only": self.stale_index_only,
            "active_reason": self.active_reason,
            "is_child_lookup": self.is_child_lookup,
            "archive_bundles": [b.to_dict() for b in self.archive_bundles],
        }


@dataclass
class DeletePlan:
    """Output of :func:`plan_delete`."""

    scope: str
    items: list[DeletePlanItem]
    skipped_active: list[DeletePlanItem]
    offline_blocked: list[DeletePlanItem]
    total_live_bytes: int
    total_archive_bytes: int
    total_bytes: int
    skipped_bytes: int

    def to_dict(self) -> dict[str, Any]:
        return {
            "scope": self.scope,
            "items": [i.to_dict() for i in self.items],
            "skipped_active": [i.to_dict() for i in self.skipped_active],
            "offline_blocked": [i.to_dict() for i in self.offline_blocked],
            "total_live_bytes": self.total_live_bytes,
            "total_archive_bytes": self.total_archive_bytes,
            "total_bytes": self.total_bytes,
            "skipped_bytes": self.skipped_bytes,
        }


# ---------------------------------------------------------------------------
# Cross-Platform Process, Lock, Filesystem, and SQLite Utilities
# ---------------------------------------------------------------------------


def pid_is_alive(pid: int) -> bool:
    """Return True if *pid* refers to a live, non-zombie OS process."""
    if not isinstance(pid, int) or isinstance(pid, bool) or pid <= 0:
        return False
    if sys.platform.startswith("win"):
        try:
            import ctypes

            kernel32 = ctypes.windll.kernel32  # type: ignore[attr-defined]
            handle = kernel32.OpenProcess(0x1000, False, pid)  # PROCESS_QUERY_LIMITED_INFORMATION
            if not handle:
                return False
            try:
                code = ctypes.c_ulong()
                if kernel32.GetExitCodeProcess(handle, ctypes.byref(code)):
                    return int(code.value) == 259  # STILL_ACTIVE
                return False
            finally:
                kernel32.CloseHandle(handle)
        except Exception:
            return False
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    except OSError:
        return False
    # Ignore Linux zombies so dead un-reaped children don't wedge archiving
    if sys.platform.startswith("linux"):
        try:
            stat_text = Path(f"/proc/{pid}/stat").read_text(encoding="utf-8", errors="replace")
            rparen = stat_text.rfind(")")
            if rparen != -1:
                fields = stat_text[rparen + 2 :].split()
                if fields and fields[0] == "Z":
                    return False
        except OSError:
            pass
    return True


def is_recent_mtime(mtime_ns: int, grace_seconds: int, now_ns: int | None = None) -> bool:
    """Return True when *mtime_ns* falls within *grace_seconds* of now."""
    if grace_seconds <= 0 or mtime_ns <= 0:
        return False
    cur = time.time_ns() if now_ns is None else now_ns
    return (cur - mtime_ns) < int(grace_seconds) * 1_000_000_000


def is_recent_ts_ms(ts_ms: int, grace_seconds: int, now_ms: int | None = None) -> bool:
    """Return True when epoch-ms *ts_ms* falls within *grace_seconds* of now."""
    if grace_seconds <= 0 or ts_ms <= 0:
        return False
    cur = int(time.time() * 1000) if now_ms is None else now_ms
    return (cur - ts_ms) < int(grace_seconds) * 1000


def path_fingerprint(path: Path) -> tuple[int, int] | None:
    """Return ``(size, mtime_ns)`` using ``lstat`` (never follows symlinks)."""
    try:
        st = path.lstat()
        return (int(st.st_size), int(st.st_mtime_ns))
    except OSError:
        return None


def verify_fingerprints_unchanged(fingerprints: dict[str, tuple[int, int] | Sequence[int]]) -> str:
    """Verify every recorded path still has identical ``(size, mtime_ns)``.

    Returns empty string when unchanged, or a human-readable reason on drift.
    """
    for raw_path, expected in fingerprints.items():
        if len(expected) < 2:
            continue
        exp_pair = (int(expected[0]), int(expected[1]))
        cur = path_fingerprint(Path(raw_path))
        if cur is None:
            return f"source file missing since plan: {raw_path}"
        if cur != exp_pair:
            return f"source file modified during archive: {raw_path}"
    return ""


def file_sha256(path: Path) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        while True:
            chunk = fh.read(1 << 20)
            if not chunk:
                break
            h.update(chunk)
    return h.hexdigest()


def bytes_sha256(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def dir_size_bytes(path: Path) -> int:
    """Sum regular file sizes under *path* without following symlinks."""
    if not path.exists():
        return 0
    try:
        st = path.lstat()
    except OSError:
        return 0
    if stat.S_ISLNK(st.st_mode):
        return 0
    if stat.S_ISREG(st.st_mode):
        return int(st.st_size)
    total = 0
    for root, _dirs, files in os.walk(path, followlinks=False):
        rpath = Path(root)
        for name in files:
            try:
                fst = (rpath / name).lstat()
                if stat.S_ISREG(fst.st_mode):
                    total += int(fst.st_size)
            except OSError:
                pass
    return total


def max_mtime_ns(paths: Sequence[Path]) -> int:
    """Return the maximum ``mtime_ns`` across files and directory trees."""
    best = 0
    for p in paths:
        try:
            st = p.lstat()
        except OSError:
            continue
        if stat.S_ISLNK(st.st_mode):
            continue
        if stat.S_ISREG(st.st_mode):
            if st.st_mtime_ns > best:
                best = int(st.st_mtime_ns)
        elif stat.S_ISDIR(st.st_mode):
            for root, _dirs, files in os.walk(p, followlinks=False):
                rpath = Path(root)
                for name in files:
                    try:
                        fst = (rpath / name).lstat()
                        if stat.S_ISREG(fst.st_mode) and fst.st_mtime_ns > best:
                            best = int(fst.st_mtime_ns)
                    except OSError:
                        pass
    return best


def safe_rmtree(path: Path) -> None:
    """Recursively remove *path*, clearing read-only bits when necessary."""
    if not path.exists() and not path.is_symlink():
        return
    if path.is_symlink() or path.is_file():
        try:
            if not path.is_symlink():
                os.chmod(path, stat.S_IWRITE | stat.S_IREAD)
        except OSError:
            pass
        path.unlink(missing_ok=True)
        return

    def _handle_readonly(func: Any, target: str, _exc: Any) -> None:
        try:
            tpath = Path(target)
            if tpath.is_dir():
                os.chmod(target, stat.S_IWRITE | stat.S_IREAD | stat.S_IEXEC)
            else:
                os.chmod(target, stat.S_IWRITE | stat.S_IREAD)
            parent = os.path.dirname(target)
            if parent:
                try:
                    os.chmod(parent, stat.S_IWRITE | stat.S_IREAD | stat.S_IEXEC)
                except OSError:
                    pass
        except OSError:
            pass
        func(target)

    # Python 3.12+ uses onexc, 3.10-3.11 uses onerror
    if sys.version_info >= (3, 12):
        shutil.rmtree(path, onexc=_handle_readonly)
    else:
        shutil.rmtree(path, onerror=_handle_readonly)


def safe_unlink(path: Path) -> bool:
    """Remove a single file or symlink without following it; return True if removed."""
    try:
        st = path.lstat()
    except OSError:
        return False
    if stat.S_ISDIR(st.st_mode):
        return False
    try:
        if not stat.S_ISLNK(st.st_mode):
            try:
                os.chmod(path, stat.S_IWRITE | stat.S_IREAD)
            except OSError:
                pass
        path.unlink()
        return True
    except FileNotFoundError:
        return False


def atomic_write_bytes(path: Path, data: bytes) -> None:
    """Atomically write *data* to *path* via temp sibling + fsync + os.replace."""
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=f".{path.name}.", suffix=".tmp", dir=path.parent)
    tmp_path = Path(tmp_name)
    try:
        with os.fdopen(fd, "wb") as fh:
            fh.write(data)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp_path, path)
    except Exception:
        tmp_path.unlink(missing_ok=True)
        raise


def try_acquire_flock(lock_path: Path, *, create: bool = False) -> Any | None:
    """Try to acquire a non-blocking exclusive lock on *lock_path*.

    Returns the open file handle on success, or ``None`` if another process
    holds the lock (or if *create* is False and the file does not exist).
    Caller MUST pass the returned handle to :func:`release_flock`.
    """
    if not create and not lock_path.exists():
        return None
    if _fcntl is not None:
        mode = "a+b" if create else "r+b"
        try:
            fh = open(lock_path, mode)
        except PermissionError:
            try:
                fh = open(lock_path, "rb")
            except OSError:
                return None
        except OSError:
            return None
        try:
            _fcntl.flock(fh.fileno(), _fcntl.LOCK_EX | _fcntl.LOCK_NB)
            return fh
        except BlockingIOError:
            fh.close()
            return None
        except OSError:
            fh.close()
            return None
    if _msvcrt is not None:
        mode = "a+b" if create else "r+b"
        try:
            fh = open(lock_path, mode)
        except OSError:
            return None
        try:
            fh.seek(0)
            _msvcrt.locking(fh.fileno(), _msvcrt.LK_NBLCK, 1)
            return fh
        except OSError:
            fh.close()
            return None
    return None


def release_flock(fh: Any) -> None:
    """Release a lock handle acquired by :func:`try_acquire_flock`."""
    if fh is None:
        return
    try:
        if _fcntl is not None:
            try:
                _fcntl.flock(fh.fileno(), _fcntl.LOCK_UN)
            except OSError:
                pass
        elif _msvcrt is not None:
            try:
                fh.seek(0)
                _msvcrt.locking(fh.fileno(), _msvcrt.LK_UNLCK, 1)
            except OSError:
                pass
    finally:
        try:
            fh.close()
        except OSError:
            pass


def is_flock_held(lock_path: Path) -> bool:
    """Return True if *lock_path* exists and another process holds an exclusive lock."""
    if not lock_path.exists():
        return False
    fh = try_acquire_flock(lock_path, create=False)
    if fh is None:
        # Check whether file disappeared vs genuinely locked
        return lock_path.exists()
    release_flock(fh)
    return False


def check_open_fds_for_paths(paths: Sequence[Path]) -> list[tuple[int, str]]:
    """On Linux, inspect ``/proc/*/fd`` for OTHER live processes holding any path open.

    Returns ``[(pid, comm), ...]`` excluding the current process.
    """
    if not sys.platform.startswith("linux"):
        return []
    targets: set[str] = set()
    target_inodes: set[tuple[int, int]] = set()
    for p in paths:
        try:
            resolved = str(p.resolve())
            targets.add(resolved)
            st = p.stat()
            target_inodes.add((int(st.st_dev), int(st.st_ino)))
        except OSError:
            continue
    if not targets and not target_inodes:
        return []
    my_pid = os.getpid()
    proc_root = Path("/proc")
    if not proc_root.is_dir():
        return []
    holders: list[tuple[int, str]] = []
    seen_pids: set[int] = set()
    try:
        entries = list(os.scandir(proc_root))
    except OSError:
        return []
    for entry in entries:
        if not entry.name.isdigit():
            continue
        pid = int(entry.name)
        if pid == my_pid or pid in seen_pids:
            continue
        fd_dir = Path(entry.path) / "fd"
        try:
            fd_entries = list(os.scandir(fd_dir))
        except OSError:
            continue
        matched = False
        for fd_ent in fd_entries:
            try:
                link_target = os.readlink(fd_ent.path)
            except OSError:
                continue
            clean_target = link_target.removesuffix(" (deleted)")
            if clean_target in targets:
                matched = True
                break
            if target_inodes:
                try:
                    fst = os.stat(fd_ent.path)
                    if (int(fst.st_dev), int(fst.st_ino)) in target_inodes:
                        matched = True
                        break
                except OSError:
                    pass
        if matched:
            seen_pids.add(pid)
            try:
                comm = (Path(entry.path) / "comm").read_text(encoding="utf-8", errors="replace").strip()
            except OSError:
                comm = ""
            holders.append((pid, comm))
    return holders


def collect_file_entry(
    src: Path,
    relpath: str,
    category: str = "sidecar",
    *,
    extra: dict[str, Any] | None = None,
) -> RawEntry | None:
    """Create a :class:`RawEntry` for *src* without following symlinks."""
    try:
        st = src.lstat()
    except OSError:
        return None
    norm_rel = relpath.replace("\\", "/").lstrip("/")
    if stat.S_ISLNK(st.st_mode):
        try:
            target = os.readlink(src)
        except OSError:
            target = ""
        return RawEntry(
            relpath=norm_rel,
            category=category,
            symlink_target=target,
            mtime_ns=int(st.st_mtime_ns),
            extra=dict(extra or {}),
        )
    if not stat.S_ISREG(st.st_mode):
        return None
    eff_cat = category
    if eff_cat == "sidecar" and src.suffix.lower() in MEDIA_EXTENSIONS:
        eff_cat = "media"
    return RawEntry(
        relpath=norm_rel,
        src_path=src,
        category=eff_cat,
        mtime_ns=int(st.st_mtime_ns),
        extra=dict(extra or {}),
    )


def collect_dir_entries(
    base_dir: Path,
    rel_prefix: str,
    *,
    category: str = "sidecar",
    skip_predicate: Callable[[Path, str], bool] | None = None,
) -> list[RawEntry]:
    """Walk *base_dir* deterministically (never following symlinks) into RawEntry list."""
    if not base_dir.is_dir():
        return []
    entries: list[RawEntry] = []
    prefix = rel_prefix.replace("\\", "/").strip("/")
    for root, dirs, files in os.walk(base_dir, followlinks=False):
        dirs.sort()
        files.sort()
        rpath = Path(root)
        # Check for symlinked directories (os.walk puts them in dirs when followlinks=False)
        kept_dirs: list[str] = []
        for d in dirs:
            dpath = rpath / d
            rel_sub = dpath.relative_to(base_dir).as_posix()
            full_rel = f"{prefix}/{rel_sub}" if prefix else rel_sub
            if skip_predicate and skip_predicate(dpath, rel_sub):
                continue
            if dpath.is_symlink():
                entry = collect_file_entry(dpath, full_rel, category=category)
                if entry is not None:
                    entries.append(entry)
                continue
            kept_dirs.append(d)
        dirs[:] = kept_dirs
        for name in files:
            fpath = rpath / name
            rel_sub = fpath.relative_to(base_dir).as_posix()
            if skip_predicate and skip_predicate(fpath, rel_sub):
                continue
            full_rel = f"{prefix}/{rel_sub}" if prefix else rel_sub
            entry = collect_file_entry(fpath, full_rel, category=category)
            if entry is not None:
                entries.append(entry)
    return entries


# ---------------------------------------------------------------------------
# SQLite Helpers (JSONL Dump/Restore, Backup, Batch VACUUM INTO Compaction)
# ---------------------------------------------------------------------------


def encode_sqlite_value(val: Any) -> Any:
    """Encode SQLite scalar/BLOB value for lossless JSON serialization."""
    if isinstance(val, (bytes, bytearray, memoryview)):
        return {BLOB_SENTINEL_KEY: base64.b64encode(bytes(val)).decode("ascii")}
    return val


def decode_sqlite_value(val: Any) -> Any:
    """Decode lossless JSON-encoded SQLite scalar/BLOB value."""
    if isinstance(val, dict) and len(val) == 1 and BLOB_SENTINEL_KEY in val:
        raw = val[BLOB_SENTINEL_KEY]
        if isinstance(raw, str):
            return base64.b64decode(raw)
    return val


def sqlite_table_exists(conn: sqlite3.Connection, table: str) -> bool:
    row = conn.execute(
        "SELECT 1 FROM sqlite_master WHERE type IN ('table', 'view') AND name = ?",
        (table,),
    ).fetchone()
    return row is not None


def sqlite_table_columns(conn: sqlite3.Connection, table: str) -> list[str]:
    try:
        return [str(r[1]) for r in conn.execute(f'PRAGMA table_info("{table}")').fetchall()]
    except sqlite3.Error:
        return []


def sqlite_dump_table_jsonl(
    conn: sqlite3.Connection,
    table: str,
    where_sql: str = "",
    params: Sequence[Any] = (),
) -> tuple[bytes, int]:
    """Dump rows from *table* as UTF-8 JSONL with lossless BLOB encoding."""
    if not sqlite_table_exists(conn, table):
        return b"", 0
    sql = f'SELECT * FROM "{table}"'
    if where_sql:
        sql += f" WHERE {where_sql}"
    cur = conn.execute(sql, tuple(params))
    col_names = [desc[0] for desc in (cur.description or [])]
    lines: list[bytes] = []
    for row in cur:
        obj = {col: encode_sqlite_value(row[idx]) for idx, col in enumerate(col_names)}
        lines.append(orjson.dumps(obj) + b"\n")
    return b"".join(lines), len(lines)


def sqlite_dump_ddl(
    conn: sqlite3.Connection,
    tables: Sequence[str] | None = None,
) -> bytes:
    """Dump SQLite DDL statements (tables, indexes, triggers) as UTF-8 JSON."""
    rows = conn.execute(
        "SELECT type, name, tbl_name, sql FROM sqlite_master "
        "WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%' "
        "ORDER BY CASE type WHEN 'table' THEN 0 WHEN 'index' THEN 1 WHEN 'trigger' THEN 2 ELSE 3 END, name"
    ).fetchall()
    wanted = set(tables) if tables is not None else None
    items = []
    for r in rows:
        tbl_name = str(r[2] or "")
        if wanted is not None and tbl_name not in wanted:
            continue
        items.append(
            {
                "type": str(r[0]),
                "name": str(r[1]),
                "tbl_name": tbl_name,
                "sql": str(r[3]),
            }
        )
    return orjson.dumps({"ddl": items}, option=orjson.OPT_INDENT_2)


def sqlite_apply_ddl(conn: sqlite3.Connection, ddl_bytes: bytes) -> None:
    """Apply DDL entries dumped by :func:`sqlite_dump_ddl` for missing objects."""
    try:
        doc = orjson.loads(ddl_bytes)
    except orjson.JSONDecodeError:
        return
    for entry in doc.get("ddl") or []:
        etype = entry.get("type")
        name = entry.get("name")
        sql = entry.get("sql")
        if not name or not sql:
            continue
        exists = conn.execute(
            "SELECT 1 FROM sqlite_master WHERE type = ? AND name = ?",
            (etype, name),
        ).fetchone()
        if exists:
            continue
        try:
            conn.execute(sql)
        except sqlite3.Error:
            pass


def sqlite_insert_jsonl_rows(
    conn: sqlite3.Connection,
    table: str,
    jsonl_bytes: bytes,
    *,
    force: bool = False,
    ignore_conflicts: bool = False,
    sort_key: Callable[[dict[str, Any]], Any] | None = None,
) -> int:
    """Insert JSONL rows into *table*, projecting onto existing target columns."""
    if not jsonl_bytes.strip() or not sqlite_table_exists(conn, table):
        return 0
    existing_cols = set(sqlite_table_columns(conn, table))
    rows: list[dict[str, Any]] = []
    for raw_line in jsonl_bytes.splitlines():
        if not raw_line.strip():
            continue
        obj = orjson.loads(raw_line)
        if isinstance(obj, dict):
            rows.append(obj)
    if not rows:
        return 0
    if sort_key is not None:
        rows.sort(key=sort_key)
    verb = "INSERT OR REPLACE" if force else ("INSERT OR IGNORE" if ignore_conflicts else "INSERT")
    inserted = 0
    for obj in rows:
        cols = [c for c in obj.keys() if c in existing_cols]
        if not cols:
            continue
        col_sql = ", ".join(f'"{c}"' for c in cols)
        ph_sql = ", ".join("?" for _ in cols)
        vals = [decode_sqlite_value(obj[c]) for c in cols]
        conn.execute(f'{verb} INTO "{table}" ({col_sql}) VALUES ({ph_sql})', vals)
        inserted += 1
    return inserted


def sqlite_backup_to_file(src_db: Path, dst_db: Path) -> None:
    """Safely back up *src_db* (cleanly merging any ``-wal``) into *dst_db*.

    Never mutates or creates files next to *src_db*.
    """
    dst_db.parent.mkdir(parents=True, exist_ok=True)
    if dst_db.exists():
        dst_db.unlink()

    def _run_backup(src_conn: sqlite3.Connection) -> None:
        dst_conn = sqlite3.connect(str(dst_db))
        try:
            src_conn.backup(dst_conn)
            dst_conn.commit()
            chk = dst_conn.execute("PRAGMA integrity_check").fetchone()
            if not chk or str(chk[0]).lower() != "ok":
                raise ArchiveVerificationError(
                    f"SQLite backup integrity_check failed for {src_db}: {chk}"
                )
        finally:
            dst_conn.close()

    # Fast path: atomic online read-only backup directly via SQLite URI
    src_conn: sqlite3.Connection | None = None
    try:
        src_conn = sqlite3.connect(sqlite_readonly_uri(src_db), uri=True, timeout=5)
        src_conn.execute("PRAGMA busy_timeout=3000")
        src_conn.execute("SELECT count(*) FROM sqlite_master").fetchone()
        _run_backup(src_conn)
        return
    except sqlite3.DatabaseError:
        if dst_db.exists():
            dst_db.unlink(missing_ok=True)
    finally:
        if src_conn is not None:
            src_conn.close()

    # Fallback: copy db + wal (+ shm) into isolated temp dir so SQLite can recover
    # a stale WAL without touching the live source directory, then backup() cleanly.
    with tempfile.TemporaryDirectory(prefix="sdx-sqlbackup-") as tmpdir:
        tmp_path = Path(tmpdir)
        staged = tmp_path / src_db.name
        shutil.copy2(src_db, staged)
        for suffix in ("-wal", "-shm"):
            side = src_db.with_name(src_db.name + suffix)
            if side.is_file():
                shutil.copy2(side, tmp_path / (src_db.name + suffix))
        rec_conn = sqlite3.connect(str(staged), timeout=5)
        try:
            rec_conn.execute("PRAGMA busy_timeout=3000")
            _run_backup(rec_conn)
        finally:
            rec_conn.close()


def sqlite_compact_into(
    db_path: Path,
    *,
    reenable_wal: bool = True,
    check_open_fds: bool = True,
    force_online: bool = False,
) -> dict[str, Any]:
    """Compact *db_path* offline via ``VACUUM INTO`` + integrity check + atomic swap.

    Steps:
    1. Refuse compaction if another process holds open FDs on ``db``/``-wal``/``-shm``.
    2. ``VACUUM INTO '<db>.compact.tmp'`` (single pass, crash-safe).
    3. Verify ``PRAGMA integrity_check`` and ``PRAGMA foreign_key_check`` on temp DB.
    4. Remove old ``-wal`` / ``-shm`` and atomically ``os.replace()`` into *db_path*.
    5. Re-enable ``PRAGMA journal_mode = WAL`` when *reenable_wal* is True.
    """
    wal = db_path.with_name(db_path.name + "-wal")
    shm = db_path.with_name(db_path.name + "-shm")
    bytes_before = sum(p.stat().st_size for p in (db_path, wal, shm) if p.is_file())

    if check_open_fds:
        holders = check_open_fds_for_paths([db_path, wal, shm])
        if holders:
            if force_online:
                # Never swap inode while live writers hold the old FD!
                conn = sqlite3.connect(str(db_path), timeout=10)
                try:
                    conn.execute("PRAGMA busy_timeout=10000")
                    conn.execute("PRAGMA wal_checkpoint(PASSIVE)")
                finally:
                    conn.close()
                bytes_after = sum(p.stat().st_size for p in (db_path, wal, shm) if p.is_file())
                return {
                    "compacted": False,
                    "reason": f"open FDs held by {holders}; skipped file swap under force_online",
                    "bytes_before": bytes_before,
                    "bytes_after": bytes_after,
                    "reclaimed_bytes": max(0, bytes_before - bytes_after),
                }
            raise ArchiveActiveSessionError(
                f"refusing SQLite compaction of {db_path}: live process holds open FD ({holders})"
            )

    compact_tmp = db_path.with_name(f"{db_path.name}.compact.{os.getpid()}.tmp")
    compact_tmp.unlink(missing_ok=True)
    escaped = str(compact_tmp).replace("'", "''")

    src_conn = sqlite3.connect(str(db_path), timeout=10)
    try:
        src_conn.execute("PRAGMA busy_timeout=10000")
        src_conn.execute(f"VACUUM INTO '{escaped}'")
    except Exception:
        compact_tmp.unlink(missing_ok=True)
        raise
    finally:
        src_conn.close()

    # Independently verify compacted database before touching live DB
    chk_conn = sqlite3.connect(str(compact_tmp), timeout=10)
    try:
        ic = chk_conn.execute("PRAGMA integrity_check").fetchall()
        if len(ic) != 1 or str(ic[0][0]).lower() != "ok":
            raise ArchiveVerificationError(
                f"compacted SQLite integrity_check failed for {db_path}: {ic}"
            )
        fk = chk_conn.execute("PRAGMA foreign_key_check").fetchall()
        if fk:
            raise ArchiveVerificationError(
                f"compacted SQLite foreign_key_check failed for {db_path}: {fk[:5]}"
            )
    except Exception:
        chk_conn.close()
        compact_tmp.unlink(missing_ok=True)
        raise
    finally:
        try:
            chk_conn.close()
        except sqlite3.Error:
            pass

    # Remove old WAL/SHM before atomic swap so the new DB never replays stale WAL
    for side in (wal, shm):
        side.unlink(missing_ok=True)

    os.replace(compact_tmp, db_path)

    if reenable_wal:
        wconn = sqlite3.connect(str(db_path), timeout=10)
        try:
            wconn.execute("PRAGMA journal_mode = WAL")
        finally:
            wconn.close()

    bytes_after = sum(p.stat().st_size for p in (db_path, wal, shm) if p.is_file())
    return {
        "compacted": True,
        "bytes_before": bytes_before,
        "bytes_after": bytes_after,
        "reclaimed_bytes": max(0, bytes_before - bytes_after),
    }


def open_sqlite_readonly(db_path: Path, cache_dir: Path | None = None) -> sqlite3.Connection:
    """Open any SQLite database read-only, with optional snapshot fallback for stale WALs."""
    from ...provider.sqlite_provider import _open_snapshot

    conn: sqlite3.Connection | None = None
    try:
        conn = sqlite3.connect(sqlite_readonly_uri(db_path), uri=True, timeout=5)
        conn.row_factory = sqlite3.Row
        conn.execute("PRAGMA busy_timeout=3000")
        conn.execute("SELECT count(*) FROM sqlite_master").fetchone()
        return conn
    except sqlite3.DatabaseError:
        if conn is not None:
            conn.close()
        if cache_dir is not None:
            return _open_snapshot(db_path, cache_dir)
        # No cache_dir: fall back to a read-only open of a private temp copy if WAL needs recovery
        raise


RAW_MANIFEST_SIDECAR = ".sdx-raw-manifest.json"


def load_extracted_raw_manifest(raw_dir: Path) -> dict[str, Any]:
    """Read the raw manifest sidecar written by :func:`restore_session` (if present)."""
    for cand in (
        raw_dir / RAW_MANIFEST_SIDECAR,
        raw_dir / "manifest.json",
        raw_dir / "raw" / "manifest.json",
    ):
        if cand.is_file():
            try:
                obj = orjson.loads(cand.read_bytes())
                if isinstance(obj, dict):
                    return obj
            except (OSError, orjson.JSONDecodeError):
                pass
    return {}


def find_extracted_file(raw_dir: Path, relpath: str) -> Path | None:
    """Locate *relpath* inside *raw_dir* regardless of extract_raw_tree layout."""
    norm = relpath.replace("\\", "/").lstrip("/")
    direct = raw_dir / norm
    if direct.is_file():
        return direct
    for sub in ("transcripts", "sidecars", "native_db", "media"):
        cand = raw_dir / sub / norm
        if cand.is_file():
            return cand
    rm = load_extracted_raw_manifest(raw_dir)
    for entry in rm.get("entries") or rm.get("files") or []:
        if not isinstance(entry, dict):
            continue
        if entry.get("relpath") == norm:
            for key in ("extracted_path", "stored_member", "member", "archive_path", "stored_path"):
                val = entry.get(key)
                if isinstance(val, str) and val:
                    c1 = raw_dir / val.removeprefix("raw/")
                    if c1.is_file():
                        return c1
                    c2 = raw_dir / val
                    if c2.is_file():
                        return c2
    return None


def copy_restored_file(src: Path, dst: Path, *, force: bool = False) -> bool:
    """Copy a restored file to *dst*, respecting *force* on conflict."""
    if dst.exists() and not force:
        raise ArchiveError(f"restore target already exists (use force=True to overwrite): {dst}")
    dst.parent.mkdir(parents=True, exist_ok=True)
    shutil.copy2(src, dst)
    return True


def iter_extracted_files(raw_dir: Path, prefix: str = "") -> list[tuple[str, Path]]:
    """Yield ``(relpath, abs_path)`` for extracted raw files matching *prefix*."""
    norm_prefix = prefix.replace("\\", "/").strip("/")
    out: list[tuple[str, Path]] = []
    seen: set[str] = set()
    skip_meta = {RAW_MANIFEST_SIDECAR, "manifest.json", "raw/manifest.json"}

    def _add(rel: str, fpath: Path) -> None:
        rel_n = rel.replace("\\", "/").lstrip("/")
        if rel_n in seen or rel_n in skip_meta:
            return
        if norm_prefix and not (rel_n == norm_prefix or rel_n.startswith(norm_prefix + "/")):
            return
        seen.add(rel_n)
        out.append((rel_n, fpath))

    for root, dirs, files in os.walk(raw_dir, followlinks=False):
        dirs.sort()
        files.sort()
        rpath = Path(root)
        for name in files:
            fpath = rpath / name
            rel = fpath.relative_to(raw_dir).as_posix()
            _add(rel, fpath)

    out.sort(key=lambda x: x[0])
    return out


# ---------------------------------------------------------------------------
# Abstract AgentArchiver
# ---------------------------------------------------------------------------


class AgentArchiver(abc.ABC):
    """Abstract lossless archiver, active guard, purger, and restorer for one agent."""

    agent: str = ""

    @abc.abstractmethod
    def discover_trees(self, cfg: Config, options: ArchiveOptions) -> list[ArchivePlanItem]:
        """Discover all root session trees for this agent on disk."""

    def discover_trees_for(
        self,
        cfg: Config,
        options: ArchiveOptions,
        session_ids: set[str] | None = None,
    ) -> list[ArchivePlanItem]:
        """Discover root session trees, optionally narrowed to *session_ids* for speed."""
        return self.discover_trees(cfg, options)

    @abc.abstractmethod
    def check_active(self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions) -> str:
        """Return a non-empty reason string if *item* is active/locked, else ``""``."""

    @abc.abstractmethod
    def collect_tree(
        self, item: ArchivePlanItem, cfg: Config, options: ArchiveOptions
    ) -> tuple[list[CanonicalSessionInput], list[RawEntry], dict[str, Any]]:
        """Collect canonical sessions, verbatim raw entries, and archive metadata.

        Metadata dict keys:
        ``excluded_redundant``, ``native_archived``, ``orphan_subagent``,
        ``include_native_db``, ``restorable``, ``restore_spec``.
        """

    @abc.abstractmethod
    def purge_trees(
        self, items: list[ArchivePlanItem], cfg: Config, options: ArchiveOptions
    ) -> dict[str, Any]:
        """Safely purge verified source trees in batch (enables single SQLite VACUUM INTO)."""

    @abc.abstractmethod
    def restore_bundle(
        self,
        manifest: dict[str, Any],
        raw_dir: Path,
        cfg: Config,
        *,
        target_root: Path | None = None,
        force: bool = False,
    ) -> dict[str, Any]:
        """Restore a verified archive bundle back into the agent's native layout."""

    def scan_caches(self, cfg: Config) -> list[CacheAdvisory]:
        """Return advisory list of large non-session caches/backups for this agent."""
        return []

    def check_cache_safe(self, advisory: CacheAdvisory, cfg: Config) -> str:
        """Return non-empty reason if *advisory* cannot be safely deleted right now."""
        return ""

    def begin_plan_batch(self, cfg: Config, options: ArchiveOptions) -> None:
        """Optional hook called once before checking active guards in ``plan_archive``."""

    def end_plan_batch(self) -> None:
        """Optional hook called after ``plan_archive`` finishes checking this archiver."""


# ---------------------------------------------------------------------------
# Registry Accessor (populated by collectors/__init__.py)
# ---------------------------------------------------------------------------

_ARCHIVER_REGISTRY: dict[str, type[AgentArchiver]] = {}


def register_archiver(cls: type[AgentArchiver]) -> type[AgentArchiver]:
    if cls.agent:
        _ARCHIVER_REGISTRY[cls.agent] = cls
    return cls


def _ensure_archivers_loaded() -> None:
    if len(_ARCHIVER_REGISTRY) >= 8:
        return
    # Lazy import avoids circular dependencies when modules import base.py
    from . import ide_agents, jsonl_agents, sqlite_agents  # noqa: F401


def get_archiver(agent: str) -> AgentArchiver:
    _ensure_archivers_loaded()
    cls = _ARCHIVER_REGISTRY.get(agent)
    if cls is None:
        raise KeyError(f"unknown archiver agent: {agent!r}")
    return cls()


def all_archivers(agents: Sequence[str] | None = None) -> list[AgentArchiver]:
    _ensure_archivers_loaded()
    if agents is None:
        return [cls() for cls in _ARCHIVER_REGISTRY.values()]
    out: list[AgentArchiver] = []
    for name in agents:
        key = str(name).strip().lower()
        if not key:
            continue
        out.append(get_archiver(key))
    return out


# ---------------------------------------------------------------------------
# High-Level Orchestrators
# ---------------------------------------------------------------------------


def _cwd_matches(cwd: str, pattern: str) -> bool:
    norm_cwd = cwd.replace("\\", "/")
    norm_pat = pattern.replace("\\", "/")
    return fnmatch.fnmatch(norm_cwd, norm_pat)


def plan_archive(
    cfg: Config,
    *,
    agents: Sequence[str] | None = None,
    older_than_days: float | None = None,
    before_ts: int | None = None,
    cwd_glob: str | None = None,
    session_ids: Sequence[str] | None = None,
    native_archived_only: bool = False,
    min_bytes: int = 0,
    include_caches: bool = True,
    options: ArchiveOptions | None = None,
) -> ArchivePlan:
    """Discover eligible session trees, filter, apply active-session guards, and scan caches."""
    opts = options or ArchiveOptions()
    archivers = all_archivers(agents)

    now_ms = int(time.time() * 1000)
    cutoff_ts: int | None = None
    if older_than_days is not None:
        cutoff_ts = now_ms - int(float(older_than_days) * 86400 * 1000)
    if before_ts is not None:
        cutoff_ts = int(before_ts) if cutoff_ts is None else min(cutoff_ts, int(before_ts))

    wanted_ids = set(session_ids) if session_ids else None

    eligible: list[ArchivePlanItem] = []
    skipped_active: list[ArchivePlanItem] = []
    advisories: list[CacheAdvisory] = []

    for archiver in archivers:
        discovered = archiver.discover_trees_for(cfg, opts, wanted_ids)
        archiver.begin_plan_batch(cfg, opts)
        try:
            for item in discovered:
                if wanted_ids is not None:
                    if item.root_session_id not in wanted_ids and not any(
                        sid in wanted_ids for sid in item.session_ids
                    ):
                        continue
                if cutoff_ts is not None:
                    eff_ts = item.last_ts or item.first_ts
                    if eff_ts <= 0 or eff_ts > cutoff_ts:
                        continue
                if cwd_glob:
                    if not item.cwd or not _cwd_matches(item.cwd, cwd_glob):
                        continue
                if native_archived_only and not item.native_archived:
                    continue
                if min_bytes and item.estimated_bytes < int(min_bytes):
                    continue

                reason = archiver.check_active(item, cfg, opts)
                if reason:
                    item.active_reason = reason
                    skipped_active.append(item)
                else:
                    item.active_reason = ""
                    eligible.append(item)
        finally:
            archiver.end_plan_batch()

        if include_caches:
            advisories.extend(archiver.scan_caches(cfg))

    return ArchivePlan(
        items=eligible,
        skipped_active=skipped_active,
        cache_advisories=advisories,
        total_estimated_bytes=sum(i.estimated_bytes for i in eligible),
        skipped_bytes=sum(i.estimated_bytes for i in skipped_active),
    )


def run_archive(
    cfg: Config,
    plan: ArchivePlan,
    *,
    archive_root: Path,
    purge_source: bool = False,
    options: ArchiveOptions | None = None,
    progress: Callable[[str, int, int, Any], None] | None = None,
) -> dict[str, Any]:
    """Execute a two-phase lossless archive commit for *plan*.

    Phase 1:
      - Re-check active guard before reading.
      - Collect canonical + raw entries -> atomic ``write_bundle()``.
      - Independent ``verify_bundle(..., deep=True)``.
      - Append ``archived`` record to ``ledger.jsonl``.

    Phase 2 (only when ``purge_source=True``):
      - Re-verify active guard AND ``source_fingerprints`` for every archived item.
      - Batch-call ``archiver.purge_trees()`` per agent (single SQLite ``VACUUM INTO``).
      - Append ``source_purged`` record to ``ledger.jsonl``.
    """
    opts = options or ArchiveOptions()
    archive_root = Path(archive_root)
    mount = ensure_archive_root(archive_root)
    source_host = opts.source_host or socket.gethostname()
    batch_id = (
        f"batch-{_dt.datetime.now(_dt.timezone.utc).strftime('%Y%m%dT%H%M%SZ')}"
        f"-{uuid.uuid4().hex[:8]}"
    )

    archived_records: list[dict[str, Any]] = []
    skipped_active: list[dict[str, Any]] = []
    failed: list[dict[str, Any]] = []
    verified_by_agent: dict[str, list[tuple[ArchivePlanItem, BundleWriteResult]]] = {}

    total_items = len(plan.items)
    for idx, item in enumerate(plan.items):
        if progress is not None:
            progress("archiving", idx, total_items, item)
        archiver = get_archiver(item.agent)
        active_reason = archiver.check_active(item, cfg, opts)
        if active_reason:
            skipped_active.append(
                {
                    "agent": item.agent,
                    "root_session_id": item.root_session_id,
                    "reason": active_reason,
                }
            )
            continue

        try:
            sessions, raw_entries, meta_info = archiver.collect_tree(item, cfg, opts)
            result = write_bundle(
                archive_root,
                item.agent,
                sessions,
                raw_entries,
                source_host=source_host,
                native_archived=bool(meta_info.get("native_archived", item.native_archived)),
                orphan_subagent=bool(meta_info.get("orphan_subagent", item.orphan_subagent)),
                excluded_redundant=meta_info.get("excluded_redundant"),
                include_native_db=bool(meta_info.get("include_native_db", False)),
                restorable=bool(meta_info.get("restorable", True)),
                restore_spec=meta_info.get("restore_spec"),
                compression_level=opts.compression_level,
                frame_target_kb=opts.frame_target_kb,
            )
            # Independent read-back verification before committing to ledger or purging
            verify_bundle(result.path, deep=True)
        except Exception as exc:
            failed.append(
                {
                    "agent": item.agent,
                    "root_session_id": item.root_session_id,
                    "error": str(exc),
                }
            )
            continue

        ts_now = int(time.time() * 1000)
        ledger_entry = {
            "event": "archived",
            "ts": ts_now,
            "batch_id": batch_id,
            "archive_id": result.archive_id,
            "agent": item.agent,
            "root_session_id": item.root_session_id,
            "session_ids": list(item.session_ids),
            "relpath": result.relpath,
            "bundle_sha256": result.bundle_sha256,
            "canonical_tree_sha256": result.canonical_tree_sha256,
            "bundle_bytes": result.bundle_bytes,
            "estimated_source_bytes": item.estimated_bytes,
            "source_host": source_host,
            "mount_id": mount.mount_id,
            "source_fingerprints": {
                k: [int(v[0]), int(v[1])] for k, v in item.source_fingerprints.items()
            },
        }
        append_ledger(archive_root, ledger_entry)
        verified_by_agent.setdefault(item.agent, []).append((item, result))
        archived_records.append(
            {
                "archive_id": result.archive_id,
                "agent": item.agent,
                "root_session_id": item.root_session_id,
                "session_ids": list(item.session_ids),
                "path": str(result.path),
                "relpath": result.relpath,
                "bundle_sha256": result.bundle_sha256,
                "canonical_tree_sha256": result.canonical_tree_sha256,
                "bundle_bytes": result.bundle_bytes,
                "estimated_source_bytes": item.estimated_bytes,
            }
        )

    purged_records: list[dict[str, Any]] = []
    purge_skipped: list[dict[str, Any]] = []
    purge_details: dict[str, Any] = {}

    if purge_source and verified_by_agent:
        for agent, pairs in verified_by_agent.items():
            archiver = get_archiver(agent)
            ready_pairs: list[tuple[ArchivePlanItem, BundleWriteResult]] = []
            for item, result in pairs:
                if not result.path.is_file():
                    purge_skipped.append(
                        {
                            "agent": agent,
                            "root_session_id": item.root_session_id,
                            "reason": "verified bundle missing before purge",
                        }
                    )
                    continue
                active_reason = archiver.check_active(item, cfg, opts)
                if active_reason:
                    purge_skipped.append(
                        {
                            "agent": agent,
                            "root_session_id": item.root_session_id,
                            "reason": active_reason,
                        }
                    )
                    continue
                fp_reason = verify_fingerprints_unchanged(item.source_fingerprints)
                if fp_reason:
                    purge_skipped.append(
                        {
                            "agent": agent,
                            "root_session_id": item.root_session_id,
                            "reason": fp_reason,
                        }
                    )
                    continue
                ready_pairs.append((item, result))

            if not ready_pairs:
                continue

            if progress is not None:
                progress("purging", 0, len(ready_pairs), agent)

            ready_items = [p[0] for p in ready_pairs]
            res_by_root = {p[0].root_session_id: p[1] for p in ready_pairs}
            item_by_root = {p[0].root_session_id: p[0] for p in ready_pairs}
            try:
                agent_purge = archiver.purge_trees(ready_items, cfg, opts)
            except ArchiveActiveSessionError as exc:
                for it in ready_items:
                    purge_skipped.append(
                        {
                            "agent": agent,
                            "root_session_id": it.root_session_id,
                            "reason": str(exc),
                        }
                    )
                continue

            purge_details[agent] = agent_purge
            for skipped_info in agent_purge.get("skipped") or []:
                purge_skipped.append({"agent": agent, **skipped_info})

            purged_roots = agent_purge.get("purged_root_ids")
            if purged_roots is None:
                skipped_roots = {
                    s.get("root_session_id") for s in (agent_purge.get("skipped") or [])
                }
                purged_roots = [
                    it.root_session_id
                    for it in ready_items
                    if it.root_session_id not in skipped_roots
                ]

            for root_id in purged_roots:
                result = res_by_root.get(root_id)
                item = item_by_root.get(root_id)
                if result is None or item is None:
                    continue
                ts_now = int(time.time() * 1000)
                append_ledger(
                    archive_root,
                    {
                        "event": "source_purged",
                        "ts": ts_now,
                        "batch_id": batch_id,
                        "archive_id": result.archive_id,
                        "agent": agent,
                        "root_session_id": root_id,
                        "session_ids": list(item.session_ids),
                        "relpath": result.relpath,
                        "bundle_sha256": result.bundle_sha256,
                    },
                )
                purged_records.append(
                    {
                        "archive_id": result.archive_id,
                        "agent": agent,
                        "root_session_id": root_id,
                        "session_ids": list(item.session_ids),
                        "relpath": result.relpath,
                    }
                )

    return {
        "batch_id": batch_id,
        "mount_id": mount.mount_id,
        "archive_root": str(archive_root),
        "archived": archived_records,
        "archived_count": len(archived_records),
        "skipped_active": skipped_active,
        "failed": failed,
        "purge_source": purge_source,
        "purged": purged_records,
        "purged_count": len(purged_records),
        "purge_skipped": purge_skipped,
        "purge_details": purge_details,
        "total_bundle_bytes": sum(r["bundle_bytes"] for r in archived_records),
        "total_source_bytes": sum(r["estimated_source_bytes"] for r in archived_records),
    }


def purge_sources_for_batch(
    cfg: Config,
    archive_root: Path,
    *,
    batch_id: str | None = None,
    archive_ids: list[str] | None = None,
    options: ArchiveOptions | None = None,
    progress: Callable[[str, int, int, Any], None] | None = None,
) -> dict[str, Any]:
    """Second-phase source purge for already-archived bundles recorded in ``ledger.jsonl``.

    Independently re-verifies every ``.sdx`` bundle on disk (SHA-256 + deep
    verification) AND re-checks active guards + source fingerprints before
    touching live agent data.
    """
    opts = options or ArchiveOptions()
    archive_root = Path(archive_root)
    entries = read_ledger(archive_root)

    already_purged: set[str] = {
        str(e.get("archive_id"))
        for e in entries
        if e.get("event") == "source_purged" and e.get("archive_id")
    }
    wanted_archive_ids = set(archive_ids) if archive_ids else None

    candidates: list[dict[str, Any]] = []
    for e in entries:
        if e.get("event") != "archived":
            continue
        aid = str(e.get("archive_id") or "")
        if not aid or aid in already_purged:
            continue
        if batch_id is not None and e.get("batch_id") != batch_id:
            continue
        if wanted_archive_ids is not None and aid not in wanted_archive_ids:
            continue
        candidates.append(e)

    purged: list[dict[str, Any]] = []
    skipped: list[dict[str, Any]] = []
    errors: list[dict[str, Any]] = []
    purge_details: dict[str, Any] = {}

    by_agent: dict[str, list[dict[str, Any]]] = {}
    for entry in candidates:
        agent = str(entry.get("agent") or "")
        relpath = str(entry.get("relpath") or "")
        bundle_path = archive_root / relpath
        if not bundle_path.is_file():
            errors.append(
                {
                    "archive_id": entry.get("archive_id"),
                    "agent": agent,
                    "root_session_id": entry.get("root_session_id"),
                    "error": f"archive bundle not found: {bundle_path}",
                }
            )
            continue
        expected_sha = str(entry.get("bundle_sha256") or "")
        actual_sha = file_sha256(bundle_path)
        if expected_sha and actual_sha != expected_sha:
            errors.append(
                {
                    "archive_id": entry.get("archive_id"),
                    "agent": agent,
                    "root_session_id": entry.get("root_session_id"),
                    "error": f"bundle SHA-256 mismatch ({actual_sha} != {expected_sha})",
                }
            )
            continue
        try:
            verify_bundle(bundle_path, deep=True)
        except Exception as exc:
            errors.append(
                {
                    "archive_id": entry.get("archive_id"),
                    "agent": agent,
                    "root_session_id": entry.get("root_session_id"),
                    "error": f"bundle verification failed: {exc}",
                }
            )
            continue
        by_agent.setdefault(agent, []).append(entry)

    for agent, agent_entries in by_agent.items():
        archiver = get_archiver(agent)
        wanted_roots = {
            str(e.get("root_session_id") or "")
            for e in agent_entries
            if e.get("root_session_id")
        }
        live_items = {
            it.root_session_id: it
            for it in archiver.discover_trees_for(cfg, opts, wanted_roots or None)
        }
        ready_items: list[ArchivePlanItem] = []
        entry_by_root: dict[str, dict[str, Any]] = {}

        for entry in agent_entries:
            root_id = str(entry.get("root_session_id") or "")
            item = live_items.get(root_id)
            if item is None:
                skipped.append(
                    {
                        "archive_id": entry.get("archive_id"),
                        "agent": agent,
                        "root_session_id": root_id,
                        "reason": "live source already absent",
                    }
                )
                continue
            active_reason = archiver.check_active(item, cfg, opts)
            if active_reason:
                skipped.append(
                    {
                        "archive_id": entry.get("archive_id"),
                        "agent": agent,
                        "root_session_id": root_id,
                        "reason": active_reason,
                    }
                )
                continue
            saved_fps = entry.get("source_fingerprints")
            if isinstance(saved_fps, dict) and saved_fps:
                fp_reason = verify_fingerprints_unchanged(saved_fps)
                if fp_reason:
                    skipped.append(
                        {
                            "archive_id": entry.get("archive_id"),
                            "agent": agent,
                            "root_session_id": root_id,
                            "reason": fp_reason,
                        }
                    )
                    continue
            ready_items.append(item)
            entry_by_root[root_id] = entry

        if not ready_items:
            continue

        if progress is not None:
            progress("purging", 0, len(ready_items), agent)

        try:
            agent_purge = archiver.purge_trees(ready_items, cfg, opts)
        except ArchiveActiveSessionError as exc:
            for it in ready_items:
                skipped.append(
                    {
                        "archive_id": entry_by_root[it.root_session_id].get("archive_id"),
                        "agent": agent,
                        "root_session_id": it.root_session_id,
                        "reason": str(exc),
                    }
                )
            continue

        purge_details[agent] = agent_purge
        for s_info in agent_purge.get("skipped") or []:
            skipped.append({"agent": agent, **s_info})

        purged_roots = agent_purge.get("purged_root_ids")
        if purged_roots is None:
            skipped_roots = {
                s.get("root_session_id") for s in (agent_purge.get("skipped") or [])
            }
            purged_roots = [
                it.root_session_id
                for it in ready_items
                if it.root_session_id not in skipped_roots
            ]

        for root_id in purged_roots:
            entry = entry_by_root.get(root_id)
            if entry is None:
                continue
            append_ledger(
                archive_root,
                {
                    "event": "source_purged",
                    "ts": int(time.time() * 1000),
                    "batch_id": entry.get("batch_id", ""),
                    "archive_id": entry.get("archive_id", ""),
                    "agent": agent,
                    "root_session_id": root_id,
                    "session_ids": list(entry.get("session_ids") or [root_id]),
                    "relpath": entry.get("relpath", ""),
                    "bundle_sha256": entry.get("bundle_sha256", ""),
                },
            )
            purged.append(
                {
                    "archive_id": entry.get("archive_id"),
                    "agent": agent,
                    "root_session_id": root_id,
                    "relpath": entry.get("relpath"),
                }
            )

    return {
        "batch_id": batch_id,
        "purged": purged,
        "purged_count": len(purged),
        "skipped": skipped,
        "errors": errors,
        "purge_details": purge_details,
    }


def _prune_empty_archive_parents(path: Path, stop_root: Path) -> None:
    stop = stop_root.resolve()
    cur = path.parent
    while True:
        try:
            cur_res = cur.resolve()
            if cur_res == stop or stop not in cur_res.parents:
                break
            cur.rmdir()
            cur = cur.parent
        except OSError:
            break


def _find_mount_root_for_bundle(bundle_path: Path) -> Path | None:
    cur = bundle_path.resolve().parent
    for _ in range(6):
        try:
            if (cur / SENTINEL_FILENAME).is_file():
                return cur
        except OSError:
            pass
        if cur.parent == cur:
            break
        cur = cur.parent
    return None


def _normalize_delete_scope(scope: str | None) -> str:
    s = (scope or "all").strip().lower()
    if s in ("archived", "archive"):
        return "archive"
    if s in ("all", "live"):
        return s
    raise ValueError(f"invalid delete scope {scope!r}; expected all, live, or archive")


def _walk_mount_sdx_files(root: Path) -> list[Path]:
    out: list[Path] = []
    if not root.is_dir():
        return out
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(d for d in dirnames if d not in (".staging", "transfers"))
        for fname in sorted(filenames):
            if fname.endswith(".sdx"):
                out.append(Path(dirpath) / fname)
    return out


def plan_delete(
    cfg: Config,
    *,
    agents: Sequence[str] | None = None,
    older_than_days: float | None = None,
    before_ts: int | None = None,
    cwd_glob: str | None = None,
    session_ids: Sequence[str] | None = None,
    native_archived_only: bool = False,
    min_bytes: int = 0,
    scope: str = "all",
    idx: Any | None = None,
    options: ArchiveOptions | None = None,
) -> DeletePlan:
    """Discover and preview session trees eligible for permanent deletion.

    Inspects BOTH live agent storage AND `.sdx` archive mounts so callers always
    see the full blast radius (root + subagents, dual-resident copies, active
    locks, offline archive mounts, and stale-index-only entries) before deleting.
    """
    eff_scope = _normalize_delete_scope(scope)
    opts = options or ArchiveOptions()
    archivers = all_archivers(agents)
    want_agents = {a.agent for a in archivers} if agents is not None else None

    now_ms = int(time.time() * 1000)
    cutoff_ts: int | None = None
    if older_than_days is not None:
        cutoff_ts = now_ms - int(float(older_than_days) * 86400 * 1000)
    if before_ts is not None:
        cutoff_ts = int(before_ts) if cutoff_ts is None else min(cutoff_ts, int(before_ts))

    wanted_ids = {str(s) for s in session_ids if s} if session_ids else None
    expanded_wanted = set(wanted_ids) if wanted_ids is not None else None

    # If caller gave child session IDs and an index is available, also pull their
    # root_session_id so targeted discovery finds the full owning tree.
    indexed_targets: dict[tuple[str, str], dict[str, Any]] = {}
    if wanted_ids is not None and idx is not None:
        for sid in list(wanted_ids):
            try:
                if want_agents and len(want_agents) == 1:
                    row = idx.resolve_session(next(iter(want_agents)), sid)
                else:
                    row = idx.resolve_session(None, sid)
            except ValueError:
                row = None
            if row is not None:
                ag = str(row["agent"])
                if want_agents is not None and ag not in want_agents:
                    continue
                rsid = str(row["session_id"])
                indexed_targets[(ag, rsid)] = row
                assert expanded_wanted is not None
                expanded_wanted.add(rsid)
                if row.get("root_session_id"):
                    expanded_wanted.add(str(row["root_session_id"]))
                if row.get("parent_session_id"):
                    expanded_wanted.add(str(row["parent_session_id"]))

    merged: dict[tuple[str, str], DeletePlanItem] = {}
    sid_to_key: dict[tuple[str, str], tuple[str, str]] = {}

    def _register_keys(key: tuple[str, str], item: DeletePlanItem) -> None:
        merged[key] = item
        ag = item.agent
        sid_to_key[(ag, item.root_session_id)] = key
        for s in item.session_ids:
            sid_to_key[(ag, s)] = key

    # 1. Discover live trees (always when scope includes live, or for targeted lookups
    #    so dual-resident status is always surfaced accurately)
    if eff_scope in ("all", "live") or expanded_wanted is not None:
        for archiver in archivers:
            discovered = archiver.discover_trees_for(cfg, opts, expanded_wanted)
            archiver.begin_plan_batch(cfg, opts)
            try:
                for it in discovered:
                    if expanded_wanted is not None:
                        if it.root_session_id not in expanded_wanted and not any(
                            s in expanded_wanted for s in it.session_ids
                        ):
                            continue
                    if native_archived_only and not it.native_archived:
                        continue
                    reason = archiver.check_active(it, cfg, opts)
                    it.active_reason = reason
                    is_child = bool(
                        wanted_ids
                        and it.root_session_id not in wanted_ids
                        and any(s in wanted_ids for s in it.session_ids)
                    )
                    key = (it.agent, it.root_session_id)
                    ditem = DeletePlanItem(
                        agent=it.agent,
                        root_session_id=it.root_session_id,
                        session_ids=list(dict.fromkeys([it.root_session_id, *it.session_ids])),
                        title=it.title,
                        cwd=it.cwd,
                        first_ts=it.first_ts,
                        last_ts=it.last_ts,
                        has_live=True,
                        live_bytes=int(it.estimated_bytes),
                        active_reason=reason,
                        is_child_lookup=is_child,
                        live_item=it,
                    )
                    _register_keys(key, ditem)
            finally:
                archiver.end_plan_batch()

    # 2. Discover online .sdx archive bundles (always when scope includes archive, or
    #    for targeted lookups so dual-resident status is always surfaced accurately)
    mounts = cfg.resolved_archive_mounts()
    online_mounts = [m for m in mounts if m.online]
    online_mount_ids = {m.mount_id for m in online_mounts}
    if eff_scope in ("all", "archive") or expanded_wanted is not None:
        for mount in online_mounts:
            try:
                if not (mount.root_path / SENTINEL_FILENAME).is_file():
                    continue
            except OSError:
                continue
            for b_path in _walk_mount_sdx_files(mount.root_path):
                try:
                    manifest = read_manifest(b_path)
                except (ArchiveCorruptError, OSError):
                    continue
                if manifest.get("schema") != SDX_SCHEMA:
                    continue
                ag = str(manifest.get("agent") or "").strip().lower()
                if not ag:
                    continue
                if want_agents is not None and ag not in want_agents:
                    continue
                if native_archived_only and not bool(manifest.get("native_archived", False)):
                    continue
                root_sid = str(manifest.get("root_session_id") or "")
                sessions = [
                    s for s in (manifest.get("sessions") or [])
                    if isinstance(s, dict) and s.get("session_id")
                ]
                tree_sids = list(
                    dict.fromkeys(
                        ([root_sid] if root_sid else [])
                        + [str(s["session_id"]) for s in sessions]
                    )
                )
                if not root_sid and tree_sids:
                    root_sid = tree_sids[0]
                if not root_sid:
                    continue
                if expanded_wanted is not None:
                    if root_sid not in expanded_wanted and not any(
                        s in expanded_wanted for s in tree_sids
                    ):
                        continue

                relpath = normalize_archive_relpath(
                    b_path.relative_to(mount.root_path).as_posix()
                )
                try:
                    b_size = int(b_path.stat().st_size)
                except OSError:
                    b_size = 0
                raw_sum = manifest.get("raw_summary") or {}
                b_ref = ArchivedBundleRef(
                    mount_id=mount.mount_id,
                    mount_label=mount.label or mount.mount_id,
                    mount_root=str(mount.root_path),
                    relpath=relpath,
                    path=str(b_path),
                    archive_id=str(manifest.get("archive_id") or ""),
                    root_session_id=root_sid,
                    session_ids=tree_sids,
                    bundle_bytes=b_size,
                    archived_at=int(manifest.get("archived_at") or 0),
                    restorable=bool(raw_sum.get("restorable", True)),
                    online=True,
                )

                # Extract metadata from root session entry in manifest
                root_s = next(
                    (s for s in sessions if str(s.get("session_id")) == root_sid),
                    sessions[0] if sessions else {},
                )
                b_title = str(root_s.get("title") or "")
                b_cwd = str(root_s.get("cwd") or "")
                b_first = min((int(s.get("first_ts") or 0) for s in sessions if s.get("first_ts")), default=0)
                b_last = max((int(s.get("last_ts") or 0) for s in sessions), default=0)
                is_child = bool(
                    wanted_ids
                    and root_sid not in wanted_ids
                    and any(s in wanted_ids for s in tree_sids)
                )

                # Merge with existing live or sibling-mount item if present
                existing_key = sid_to_key.get((ag, root_sid))
                if existing_key is None:
                    for s in tree_sids:
                        if (ag, s) in sid_to_key:
                            existing_key = sid_to_key[(ag, s)]
                            break
                if existing_key is not None:
                    ditem = merged[existing_key]
                    ditem.has_archive = True
                    ditem.archive_bytes += b_size
                    ditem.archive_bundles.append(b_ref)
                    ditem.session_ids = list(dict.fromkeys([*ditem.session_ids, *tree_sids]))
                    if not ditem.title and b_title:
                        ditem.title = b_title
                    if not ditem.cwd and b_cwd:
                        ditem.cwd = b_cwd
                    if b_first and (not ditem.first_ts or b_first < ditem.first_ts):
                        ditem.first_ts = b_first
                    if b_last > ditem.last_ts:
                        ditem.last_ts = b_last
                    if is_child:
                        ditem.is_child_lookup = True
                    _register_keys(existing_key, ditem)
                else:
                    key = (ag, root_sid)
                    ditem = DeletePlanItem(
                        agent=ag,
                        root_session_id=root_sid,
                        session_ids=tree_sids,
                        title=b_title,
                        cwd=b_cwd,
                        first_ts=b_first,
                        last_ts=b_last,
                        has_live=False,
                        live_bytes=0,
                        has_archive=True,
                        archive_bytes=b_size,
                        is_child_lookup=is_child,
                        archive_bundles=[b_ref],
                    )
                    _register_keys(key, ditem)

    # 3. Check index for offline archived targets OR stale live index entries
    if idx is not None and indexed_targets:
        mounts_by_id_cfg = {m.mount_id: m for m in mounts}
        for (ag, rsid), row in indexed_targets.items():
            existing_key = sid_to_key.get((ag, rsid))
            row_storage = str(row.get("storage") or "live")
            if row_storage == "archive":
                mid = str(row.get("archive_mount") or "")
                is_offline = bool(mid and mid not in online_mount_ids)
                if is_offline:
                    m_info = idx.get_archive_mount(mid) or {}
                    m_cfg = mounts_by_id_cfg.get(mid)
                    m_label = str(
                        m_info.get("label") or (m_cfg.label if m_cfg else "") or mid
                    )
                    m_root = str(
                        m_info.get("root_path") or (str(m_cfg.root_path) if m_cfg else "")
                    )
                    if existing_key is not None:
                        ditem = merged[existing_key]
                        ditem.has_archive = True
                        ditem.archive_offline = True
                        ditem.offline_mount_id = mid
                        ditem.offline_mount_label = m_label
                        ditem.offline_mount_path = m_root
                    else:
                        root_id = str(row.get("root_session_id") or rsid)
                        # Gather sibling session_ids sharing this root/bundle in index
                        sib_rows = idx.conn.execute(
                            "SELECT session_id FROM sessions WHERE agent=? AND storage='archive'"
                            " AND archive_mount=? AND archive_relpath=?",
                            (ag, mid, str(row.get("archive_relpath") or "")),
                        ).fetchall()
                        sib_sids = list(
                            dict.fromkeys([root_id, rsid] + [str(r["session_id"]) for r in sib_rows])
                        )
                        key = (ag, root_id)
                        ditem = DeletePlanItem(
                            agent=ag,
                            root_session_id=root_id,
                            session_ids=sib_sids,
                            title=str(row.get("title") or ""),
                            cwd=str(row.get("cwd") or ""),
                            first_ts=int(row.get("first_ts") or 0),
                            last_ts=int(row.get("last_ts") or 0),
                            has_archive=True,
                            archive_offline=True,
                            offline_mount_id=mid,
                            offline_mount_label=m_label,
                            offline_mount_path=m_root,
                            is_child_lookup=(rsid != root_id),
                        )
                        _register_keys(key, ditem)
            elif existing_key is None:
                # Indexed live session whose files no longer exist on disk -> stale index entry
                key = (ag, rsid)
                ditem = DeletePlanItem(
                    agent=ag,
                    root_session_id=rsid,
                    session_ids=[rsid],
                    title=str(row.get("title") or ""),
                    cwd=str(row.get("cwd") or ""),
                    first_ts=int(row.get("first_ts") or 0),
                    last_ts=int(row.get("last_ts") or 0),
                    has_live=False,
                    live_bytes=0,
                    has_archive=False,
                    archive_bytes=0,
                    stale_index_only=True,
                )
                _register_keys(key, ditem)

    # 4. Apply common filters and partition into eligible / skipped_active / offline_blocked
    eligible: list[DeletePlanItem] = []
    skipped_active: list[DeletePlanItem] = []
    offline_blocked: list[DeletePlanItem] = []

    for key in sorted(merged):
        it = merged[key]
        if eff_scope == "live" and not (it.has_live or it.stale_index_only):
            continue
        if eff_scope == "archive" and not (it.has_archive or it.archive_offline):
            continue
        if cutoff_ts is not None:
            eff_ts = it.last_ts or it.first_ts
            if eff_ts <= 0 or eff_ts > cutoff_ts:
                continue
        if cwd_glob:
            if not it.cwd or not _cwd_matches(it.cwd, cwd_glob):
                continue
        scoped_bytes = (
            it.live_bytes
            if eff_scope == "live"
            else (it.archive_bytes if eff_scope == "archive" else it.total_bytes)
        )
        if min_bytes and scoped_bytes < int(min_bytes):
            continue

        if eff_scope in ("all", "live") and it.has_live and it.active_reason:
            skipped_active.append(it)
            continue
        if eff_scope in ("all", "archive") and it.archive_offline:
            offline_blocked.append(it)
            continue
        eligible.append(it)

    tot_live = (
        sum(i.live_bytes for i in eligible if i.has_live)
        if eff_scope in ("all", "live")
        else 0
    )
    tot_arch = (
        sum(i.archive_bytes for i in eligible if i.has_archive)
        if eff_scope in ("all", "archive")
        else 0
    )
    skipped_b = sum(
        (i.live_bytes if eff_scope == "live" else i.total_bytes)
        for i in skipped_active
    )

    return DeletePlan(
        scope=eff_scope,
        items=eligible,
        skipped_active=skipped_active,
        offline_blocked=offline_blocked,
        total_live_bytes=tot_live,
        total_archive_bytes=tot_arch,
        total_bytes=tot_live + tot_arch,
        skipped_bytes=skipped_b,
    )


def delete_sessions(
    cfg: Config,
    plan: DeletePlan,
    *,
    options: ArchiveOptions | None = None,
    idx: Any | None = None,
    progress: Callable[[str, int, int, Any], None] | None = None,
) -> dict[str, Any]:
    """Permanently delete live and/or archived session trees described by *plan*.

    Safety guarantees:
    * Re-checks active locks AND source fingerprints before calling per-agent
      ``purge_trees()`` (batched per agent for single SQLite ``VACUUM INTO``).
    * Verifies archive mount sentinel before unlinking any ``.sdx`` bundle and
      never touches offline mounts.
    * Appends audit records to ``ledger.jsonl`` when deleting `.sdx` bundles
      (or when primary archive root is initialized).
    * Immediately synchronizes ``index.sqlite`` when *idx* is provided so no
      ghost rows (especially for SQLite agents) remain.
    """
    opts = options or ArchiveOptions()
    scope = _normalize_delete_scope(plan.scope)

    deleted_records: list[dict[str, Any]] = []
    skipped_active: list[dict[str, Any]] = [
        {
            "agent": it.agent,
            "root_session_id": it.root_session_id,
            "reason": it.active_reason,
        }
        for it in plan.skipped_active
    ]
    offline_blocked: list[dict[str, Any]] = [
        {
            "agent": it.agent,
            "root_session_id": it.root_session_id,
            "mount_id": it.offline_mount_id,
            "label": it.offline_mount_label,
            "root_path": it.offline_mount_path,
        }
        for it in plan.offline_blocked
    ]
    errors: list[dict[str, Any]] = []
    live_details: dict[str, Any] = {}

    live_purged_keys: set[tuple[str, str]] = set()
    live_failed_keys: set[tuple[str, str]] = set()

    # Phase A: Batch-delete live agent sources
    if scope in ("all", "live"):
        by_agent: dict[str, list[DeletePlanItem]] = {}
        for it in plan.items:
            if it.has_live and it.live_item is not None:
                by_agent.setdefault(it.agent, []).append(it)

        for agent, items in by_agent.items():
            archiver = get_archiver(agent)
            ready_items: list[ArchivePlanItem] = []
            for it in items:
                assert it.live_item is not None
                reason = archiver.check_active(it.live_item, cfg, opts)
                if reason:
                    skipped_active.append(
                        {
                            "agent": agent,
                            "root_session_id": it.root_session_id,
                            "reason": reason,
                        }
                    )
                    live_failed_keys.add((agent, it.root_session_id))
                    continue
                fp_reason = verify_fingerprints_unchanged(it.live_item.source_fingerprints)
                if fp_reason:
                    skipped_active.append(
                        {
                            "agent": agent,
                            "root_session_id": it.root_session_id,
                            "reason": fp_reason,
                        }
                    )
                    live_failed_keys.add((agent, it.root_session_id))
                    continue
                ready_items.append(it.live_item)

            if not ready_items:
                continue

            if progress is not None:
                progress("deleting_live", 0, len(ready_items), agent)

            try:
                agent_res = archiver.purge_trees(ready_items, cfg, opts)
            except ArchiveActiveSessionError as exc:
                for lit in ready_items:
                    skipped_active.append(
                        {
                            "agent": agent,
                            "root_session_id": lit.root_session_id,
                            "reason": str(exc),
                        }
                    )
                    live_failed_keys.add((agent, lit.root_session_id))
                continue
            except Exception as exc:
                for lit in ready_items:
                    errors.append(
                        {
                            "agent": agent,
                            "root_session_id": lit.root_session_id,
                            "error": str(exc),
                        }
                    )
                    live_failed_keys.add((agent, lit.root_session_id))
                continue

            live_details[agent] = agent_res
            skipped_roots: set[str] = set()
            for sk in agent_res.get("skipped") or []:
                rsid = str(sk.get("root_session_id") or "")
                skipped_roots.add(rsid)
                skipped_active.append({"agent": agent, **sk})
                live_failed_keys.add((agent, rsid))

            purged_roots = agent_res.get("purged_root_ids")
            if purged_roots is None:
                purged_roots = [
                    lit.root_session_id
                    for lit in ready_items
                    if lit.root_session_id not in skipped_roots
                ]
            for rsid in purged_roots:
                live_purged_keys.add((agent, str(rsid)))

    # Phase B & C: Delete .sdx archive bundles + write audit ledger + sync index
    primary_root = cfg.effective_archive_dir()
    primary_has_ledger = (
        (primary_root / SENTINEL_FILENAME).is_file()
        or (primary_root / LEDGER_FILENAME).is_file()
    )

    live_deleted_count = 0
    archive_deleted_count = 0
    stale_pruned_count = 0
    reclaimed_live_bytes = 0
    reclaimed_archive_bytes = 0
    agents_needing_live_rescan: set[str] = set()
    agents_needing_archive_rescan: set[str] = set()
    now_ms = int(time.time() * 1000)

    for it in plan.items:
        key = (it.agent, it.root_session_id)
        did_live = key in live_purged_keys
        did_archive = False
        did_stale = False
        deleted_sdx_uris: list[str] = []
        deleted_bundle_paths: list[str] = []
        item_arch_bytes = 0

        if scope in ("all", "archive") and it.archive_bundles:
            # Safety: if scope=="all" and live delete was blocked/failed, keep archive intact
            if scope == "all" and it.has_live and key in live_failed_keys:
                continue
            for b_ref in it.archive_bundles:
                m_root = Path(b_ref.mount_root)
                b_path = Path(b_ref.path)
                try:
                    sentinel_ok = (m_root / SENTINEL_FILENAME).is_file()
                except OSError:
                    sentinel_ok = False
                if not sentinel_ok:
                    errors.append(
                        {
                            "agent": it.agent,
                            "root_session_id": it.root_session_id,
                            "error": f"archive mount '{b_ref.mount_label}' went offline before delete",
                        }
                    )
                    continue
                try:
                    if b_path.is_file():
                        b_path.unlink()
                        _prune_empty_archive_parents(b_path, m_root)
                    did_archive = True
                    item_arch_bytes += int(b_ref.bundle_bytes)
                    deleted_bundle_paths.append(str(b_path))
                    deleted_sdx_uris.append(make_sdx_uri(b_ref.mount_id, b_ref.relpath))
                    ev_name = (
                        "bundle_deleted"
                        if (scope == "archive" and it.has_live)
                        else "session_deleted"
                    )
                    append_ledger(
                        m_root,
                        {
                            "event": ev_name,
                            "ts": now_ms,
                            "agent": it.agent,
                            "root_session_id": it.root_session_id,
                            "session_ids": list(it.session_ids),
                            "archive_id": b_ref.archive_id,
                            "relpath": b_ref.relpath,
                            "bytes": int(b_ref.bundle_bytes),
                            "live_bytes": int(it.live_bytes) if did_live else 0,
                            "scope": scope,
                            "live_deleted": did_live,
                            "archive_deleted": True,
                        },
                    )
                except OSError as exc:
                    errors.append(
                        {
                            "agent": it.agent,
                            "root_session_id": it.root_session_id,
                            "error": f"failed to unlink archive bundle {b_path}: {exc}",
                        }
                    )

        if did_live and not did_archive and primary_has_ledger:
            append_ledger(
                primary_root,
                {
                    "event": (
                        "source_purged"
                        if (scope == "live" and it.has_archive)
                        else "session_deleted"
                    ),
                    "ts": now_ms,
                    "agent": it.agent,
                    "root_session_id": it.root_session_id,
                    "session_ids": list(it.session_ids),
                    "bytes": int(it.live_bytes),
                    "scope": scope,
                    "live_deleted": True,
                    "archive_deleted": False,
                },
            )

        if it.stale_index_only and scope in ("all", "live"):
            did_stale = True

        if not (did_live or did_archive or did_stale):
            continue

        if did_live:
            live_deleted_count += 1
            reclaimed_live_bytes += int(it.live_bytes)
        if did_archive:
            archive_deleted_count += 1
            reclaimed_archive_bytes += item_arch_bytes
        if did_stale:
            stale_pruned_count += 1

        # Immediate index synchronization
        if idx is not None:
            if scope == "all" or did_stale or (scope == "live" and not it.has_archive):
                idx.delete_sessions(
                    it.agent,
                    it.session_ids,
                    remove_sources=deleted_sdx_uris,
                )
            elif scope == "live" and it.has_archive:
                # Live copy purged while archive copy remains intact
                removed_live_rows = idx.delete_sessions(
                    it.agent, it.session_ids, storage="live"
                )
                if removed_live_rows > 0:
                    agents_needing_archive_rescan.add(it.agent)
            elif scope == "archive":
                idx.delete_sessions(
                    it.agent,
                    it.session_ids,
                    storage="archive",
                    remove_sources=deleted_sdx_uris,
                )
                if it.has_live:
                    idx.clear_live_sources_for_sessions(it.agent, it.session_ids)
                    agents_needing_live_rescan.add(it.agent)

        deleted_records.append(
            {
                "agent": it.agent,
                "root_session_id": it.root_session_id,
                "session_ids": list(it.session_ids),
                "tree_count": max(1, len(it.session_ids)),
                "title": it.title,
                "live_deleted": did_live,
                "archive_deleted": did_archive,
                "stale_index_pruned": did_stale,
                "live_bytes": int(it.live_bytes) if did_live else 0,
                "archive_bytes": item_arch_bytes,
                "deleted_bundles": deleted_bundle_paths,
                "surviving_storage": (
                    "archive"
                    if (scope == "live" and it.has_archive)
                    else ("live" if (scope == "archive" and it.has_live) else "none")
                ),
            }
        )

    # Re-index surviving copies when user deleted only one side of a dual-resident session
    if idx is not None and (agents_needing_live_rescan or agents_needing_archive_rescan):
        from ...scanner import scan as _scan

        if agents_needing_live_rescan:
            _scan(idx, cfg=cfg, only=sorted(agents_needing_live_rescan))
        if agents_needing_archive_rescan:
            _scan(
                idx,
                cfg=cfg,
                only=sorted(agents_needing_archive_rescan),
                archive_only=True,
            )

    return {
        "scope": scope,
        "deleted": deleted_records,
        "deleted_count": len(deleted_records),
        "live_deleted_count": live_deleted_count,
        "archive_deleted_count": archive_deleted_count,
        "stale_pruned_count": stale_pruned_count,
        "reclaimed_live_bytes": reclaimed_live_bytes,
        "reclaimed_archive_bytes": reclaimed_archive_bytes,
        "reclaimed_bytes": reclaimed_live_bytes + reclaimed_archive_bytes,
        "skipped_active": skipped_active,
        "offline_blocked": offline_blocked,
        "errors": errors,
        "live_details": live_details,
        "compact_index_recommended": len(deleted_records) > 0,
    }


def restore_session(
    cfg: Config,
    bundle_path: Path,
    *,
    target_root: Path | None = None,
    force: bool = False,
) -> dict[str, Any]:
    """Verify and restore a `.sdx` bundle back to its native agent storage."""
    bundle_path = Path(bundle_path)
    verify_bundle(bundle_path, deep=True)
    manifest = read_manifest(bundle_path)
    agent = str(manifest.get("agent") or "")
    archiver = get_archiver(agent)
    with tempfile.TemporaryDirectory(prefix="sdx-restore-") as tmpdir:
        raw_dir = Path(tmpdir)
        extracted = extract_raw_tree(bundle_path, raw_dir)
        raw_manifest = extracted.get("raw_manifest")
        if isinstance(raw_manifest, dict):
            (raw_dir / RAW_MANIFEST_SIDECAR).write_bytes(orjson.dumps(raw_manifest))
        result = archiver.restore_bundle(
            manifest,
            raw_dir,
            cfg,
            target_root=Path(target_root) if target_root is not None else None,
            force=force,
        )
    mount_root = _find_mount_root_for_bundle(bundle_path)
    if mount_root is not None:
        try:
            relpath = normalize_archive_relpath(
                bundle_path.resolve().relative_to(mount_root.resolve()).as_posix()
            )
        except ValueError:
            relpath = bundle_path.name
        append_ledger(
            mount_root,
            {
                "event": "restored",
                "ts": int(time.time() * 1000),
                "agent": agent,
                "root_session_id": str(manifest.get("root_session_id") or ""),
                "archive_id": str(manifest.get("archive_id") or ""),
                "relpath": relpath,
                "target_root": str(result.get("target_root") or target_root or ""),
                "force": bool(force),
            },
        )
    return {
        "agent": agent,
        "root_session_id": manifest.get("root_session_id", ""),
        "archive_id": manifest.get("archive_id", ""),
        **result,
    }


def scan_caches(
    cfg: Config, *, agents: Sequence[str] | None = None
) -> list[CacheAdvisory]:
    """Scan all selected agents for reclaimable non-session caches & backups."""
    out: list[CacheAdvisory] = []
    for archiver in all_archivers(agents):
        out.extend(archiver.scan_caches(cfg))
    return out


def clean_caches(
    cfg: Config,
    *,
    agents: Sequence[str] | None = None,
    ids: Sequence[str] | None = None,
    dry_run: bool = True,
) -> dict[str, Any]:
    """Explicit opt-in cleaner for non-session agent caches & upgrade backups."""
    wanted_ids = set(ids) if ids is not None else None
    cleaned: list[dict[str, Any]] = []
    skipped: list[dict[str, Any]] = []
    reclaimed_bytes = 0

    for archiver in all_archivers(agents):
        for adv in archiver.scan_caches(cfg):
            if wanted_ids is not None and not any(
                adv.id == w or adv.id.startswith(w + "/") or adv.id.startswith(w + "-")
                for w in wanted_ids
            ):
                continue
            reason = archiver.check_cache_safe(adv, cfg)
            if reason:
                skipped.append({**adv.to_dict(), "reason": reason})
                continue
            if not dry_run:
                if adv.path.is_dir():
                    safe_rmtree(adv.path)
                elif adv.path.exists() or adv.path.is_symlink():
                    safe_unlink(adv.path)
            cleaned.append(adv.to_dict())
            reclaimed_bytes += adv.bytes

    return {
        "dry_run": bool(dry_run),
        "cleaned": cleaned,
        "cleaned_count": len(cleaned),
        "skipped": skipped,
        "reclaimed_bytes": reclaimed_bytes,
    }
