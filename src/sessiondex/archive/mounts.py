"""Archive mount sentinel management, offline detection, and append-only audit ledger."""
from __future__ import annotations

import os
import threading
import time
import uuid
from dataclasses import dataclass
from pathlib import Path
from typing import Any

import orjson

from .errors import ArchiveOfflineError
from .format import _fsync_dir, _json_dumps_bytes, normalize_archive_relpath, sanitize_id

SENTINEL_FILENAME = ".sessiondex-archive.json"
LEDGER_FILENAME = "ledger.jsonl"
SENTINEL_SCHEMA = "sdx-mount/1"

_ledger_lock = threading.Lock()

try:
    import fcntl as _fcntl
except ImportError:  # Windows
    _fcntl = None  # type: ignore[assignment]


@dataclass
class ArchiveMount:
    mount_id: str
    label: str
    root_path: Path
    removable: bool = False
    online: bool = True
    primary: bool = False

    def __post_init__(self) -> None:
        self.root_path = Path(self.root_path)


def _read_sentinel_dict(sentinel_path: Path) -> dict[str, Any] | None:
    try:
        if not sentinel_path.is_file():
            return None
        raw = sentinel_path.read_bytes()
        data = orjson.loads(raw)
        if isinstance(data, dict) and data.get("mount_id"):
            return data
    except (OSError, orjson.JSONDecodeError):
        return None
    return None


def _write_json_atomic(path: Path, payload: dict[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.parent / f".{path.name}.tmp.{os.getpid()}.{uuid.uuid4().hex[:8]}"
    try:
        data = _json_dumps_bytes(payload, indent=True) + b"\n"
        with open(tmp, "wb") as fh:
            fh.write(data)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp, path)
        _fsync_dir(path.parent)
    except BaseException:
        try:
            if tmp.exists():
                tmp.unlink()
        except OSError:
            pass
        raise


def ensure_archive_root(
    root: Path,
    *,
    label: str = "",
    removable: bool = False,
    mount_id: str | None = None,
) -> ArchiveMount:
    """Initialize an archive root directory and its identity sentinel idempotently."""
    root_path = Path(root).expanduser()
    root_path.mkdir(parents=True, exist_ok=True)
    sentinel_path = root_path / SENTINEL_FILENAME
    existing = _read_sentinel_dict(sentinel_path)

    if existing is not None:
        eff_id = str(mount_id) if mount_id else str(existing["mount_id"])
        eff_label = label if label else str(existing.get("label") or eff_id)
        eff_removable = bool(removable) if removable else bool(existing.get("removable", False))
        needs_update = (
            eff_id != existing.get("mount_id")
            or eff_label != existing.get("label")
            or eff_removable != bool(existing.get("removable", False))
        )
        if needs_update:
            updated = dict(existing)
            updated["schema"] = SENTINEL_SCHEMA
            updated["mount_id"] = eff_id
            updated["label"] = eff_label
            updated["removable"] = eff_removable
            _write_json_atomic(sentinel_path, updated)
    else:
        base_name = sanitize_id(label or root_path.name or "archive", max_len=24)
        eff_id = str(mount_id) if mount_id else f"{base_name}-{uuid.uuid4().hex[:8]}"
        eff_label = label or root_path.name or eff_id
        eff_removable = bool(removable)
        sentinel_doc = {
            "schema": SENTINEL_SCHEMA,
            "mount_id": eff_id,
            "label": eff_label,
            "removable": eff_removable,
            "created_at": int(time.time() * 1000),
        }
        _write_json_atomic(sentinel_path, sentinel_doc)

    return ArchiveMount(
        mount_id=eff_id,
        label=eff_label,
        root_path=root_path,
        removable=eff_removable,
        online=True,
        primary=False,
    )


def probe_mount(
    root: Path,
    *,
    fallback_id: str = "",
    label: str = "",
    removable: bool = False,
    primary: bool = False,
) -> ArchiveMount:
    """Probe an archive root directory; cleanly marks ``online=False`` if dir or sentinel is absent."""
    root_path = Path(root).expanduser()
    try:
        is_dir = root_path.is_dir()
    except OSError:
        is_dir = False

    if is_dir:
        existing = _read_sentinel_dict(root_path / SENTINEL_FILENAME)
        if existing is not None:
            mid = str(existing["mount_id"])
            eff_label = label or str(existing.get("label") or mid)
            eff_removable = bool(removable or existing.get("removable", False))
            return ArchiveMount(
                mount_id=mid,
                label=eff_label,
                root_path=root_path,
                removable=eff_removable,
                online=True,
                primary=primary,
            )

    eff_id = fallback_id or sanitize_id(label or root_path.name or "offline", max_len=32)
    eff_label = label or fallback_id or root_path.name or eff_id
    return ArchiveMount(
        mount_id=eff_id,
        label=eff_label,
        root_path=root_path,
        removable=bool(removable),
        online=False,
        primary=primary,
    )


def resolve_bundle_path(
    mount_id: str, relpath: str, mounts: dict[str, ArchiveMount]
) -> Path:
    """Resolve ``(mount_id, relpath)`` to a live filesystem path.

    Raises :class:`ArchiveOfflineError` if the mount is unknown, offline, or its
    sentinel has disappeared (e.g. an external drive was detached).
    """
    norm_rel = normalize_archive_relpath(relpath)
    mount = mounts.get(mount_id)
    if mount is None:
        raise ArchiveOfflineError(
            mount_id=mount_id,
            label=mount_id,
            root_path="",
            relpath=norm_rel,
        )
    if not mount.online:
        raise ArchiveOfflineError(
            mount_id=mount.mount_id,
            label=mount.label,
            root_path=str(mount.root_path),
            relpath=norm_rel,
        )
    # Re-verify sentinel presence to catch hot-unplugged removable drives
    try:
        sentinel_ok = (mount.root_path / SENTINEL_FILENAME).is_file()
    except OSError:
        sentinel_ok = False
    if not sentinel_ok:
        raise ArchiveOfflineError(
            mount_id=mount.mount_id,
            label=mount.label,
            root_path=str(mount.root_path),
            relpath=norm_rel,
        )

    bundle_path = mount.root_path / norm_rel
    if not bundle_path.is_file():
        raise FileNotFoundError(
            f"Archive bundle not found on online mount '{mount.label}': {bundle_path}"
        )
    return bundle_path


def append_ledger(archive_root: Path, event: dict[str, Any]) -> None:
    """Atomically append one JSON event line to ``<archive_root>/ledger.jsonl``."""
    root_path = Path(archive_root)
    root_path.mkdir(parents=True, exist_ok=True)
    ledger_path = root_path / LEDGER_FILENAME

    record = dict(event)
    record.setdefault("ts", int(time.time() * 1000))
    line = _json_dumps_bytes(record) + b"\n"

    with _ledger_lock:
        with open(ledger_path, "a+b") as fh:
            if _fcntl is not None:
                try:
                    _fcntl.flock(fh.fileno(), _fcntl.LOCK_EX)
                except OSError:
                    pass
            try:
                fh.seek(0, os.SEEK_END)
                size = fh.tell()
                prefix = b""
                if size > 0:
                    fh.seek(size - 1)
                    if fh.read(1) != b"\n":
                        prefix = b"\n"
                    fh.seek(0, os.SEEK_END)
                fh.write(prefix + line)
                fh.flush()
                os.fsync(fh.fileno())
            finally:
                if _fcntl is not None:
                    try:
                        _fcntl.flock(fh.fileno(), _fcntl.LOCK_UN)
                    except OSError:
                        pass


def read_ledger(archive_root: Path) -> list[dict[str, Any]]:
    """Read all valid event dicts from ``<archive_root>/ledger.jsonl``."""
    ledger_path = Path(archive_root) / LEDGER_FILENAME
    if not ledger_path.is_file():
        return []
    events: list[dict[str, Any]] = []
    with open(ledger_path, "rb") as fh:
        for raw_line in fh:
            stripped = raw_line.strip()
            if not stripped:
                continue
            try:
                obj = orjson.loads(stripped)
            except orjson.JSONDecodeError:
                continue
            if isinstance(obj, dict):
                events.append(obj)
    return events


def lookup_relocated(
    archive_roots: list[Path], agent: str | None, session_id: str
) -> dict[str, Any] | None:
    """Find the latest ``moved_off_host`` ledger stub matching *session_id*.

    Supports exact session ID match or unambiguous prefix match, optionally
    filtered by *agent*. Returns ``None`` if no stub matches or if a prefix
    matches multiple distinct sessions.
    """
    sid = (session_id or "").strip()
    if not sid:
        return None
    want_agent = (agent or "").strip().lower()
    if want_agent in ("", "auto", "*"):
        want_agent = ""

    exact_matches: dict[tuple[str, str], tuple[int, dict[str, Any]]] = {}
    prefix_matches: dict[tuple[str, str], tuple[int, dict[str, Any]]] = {}

    for root in archive_roots:
        for ev in read_ledger(Path(root)):
            if ev.get("event") != "moved_off_host":
                continue
            ev_agent = str(ev.get("agent") or "").strip().lower()
            if want_agent and ev_agent != want_agent:
                continue

            # Collect all session IDs covered by this ledger stub
            cand_sids: list[str] = []
            if isinstance(ev.get("session_ids"), list):
                cand_sids.extend(str(s) for s in ev["session_ids"] if s)
            if ev.get("root_session_id"):
                r_sid = str(ev["root_session_id"])
                if r_sid not in cand_sids:
                    cand_sids.append(r_sid)
            if ev.get("session_id"):
                s_sid = str(ev["session_id"])
                if s_sid not in cand_sids:
                    cand_sids.append(s_sid)

            moved_at = int(ev.get("moved_at") or ev.get("ts") or 0)
            for cand in cand_sids:
                if cand == sid:
                    key = (ev_agent, cand)
                    prev = exact_matches.get(key)
                    if prev is None or moved_at >= prev[0]:
                        enriched = dict(ev)
                        enriched["agent"] = ev_agent
                        enriched["session_id"] = cand
                        enriched["moved_at"] = moved_at
                        enriched.setdefault("dest_label", str(ev.get("dest_label") or ""))
                        enriched.setdefault(
                            "mount_id",
                            str(ev.get("mount_id") or ev.get("dest_mount_id") or ""),
                        )
                        exact_matches[key] = (moved_at, enriched)
                elif cand.startswith(sid):
                    key = (ev_agent, cand)
                    prev = prefix_matches.get(key)
                    if prev is None or moved_at >= prev[0]:
                        enriched = dict(ev)
                        enriched["agent"] = ev_agent
                        enriched["session_id"] = cand
                        enriched["moved_at"] = moved_at
                        enriched.setdefault("dest_label", str(ev.get("dest_label") or ""))
                        enriched.setdefault(
                            "mount_id",
                            str(ev.get("mount_id") or ev.get("dest_mount_id") or ""),
                        )
                        prefix_matches[key] = (moved_at, enriched)

    if exact_matches:
        if len(exact_matches) == 1:
            return next(iter(exact_matches.values()))[1]
        # Multiple agents with identical exact session_id: return most recent
        return max(exact_matches.values(), key=lambda x: x[0])[1]

    if len(prefix_matches) == 1:
        return next(iter(prefix_matches.values()))[1]

    return None
