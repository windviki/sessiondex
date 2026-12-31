"""ArchiveProvider: Provider adapter reading immutable `.sdx` (`sdx/1`) bundles."""
from __future__ import annotations

import json
from pathlib import Path
from typing import Any, Callable, Iterator

import orjson

from ..model import MessageRecord, SessionMeta
from ..provider.base import Provider
from .errors import ArchiveCorruptError, ArchiveOfflineError
from .format import (
    SDX_SCHEMA,
    iter_canonical_messages,
    list_bundle_artifacts,
    normalize_archive_relpath,
    read_bundle_artifact,
    read_canonical_line,
    read_manifest,
)
from .mounts import SENTINEL_FILENAME, ArchiveMount, resolve_bundle_path

SDX_URI_PREFIX = "sdx://"


def make_sdx_uri(mount_id: str, relpath: str) -> str:
    """Build logical mount-relative source URI ``sdx://<mount_id>/<relpath>``."""
    return f"{SDX_URI_PREFIX}{mount_id}/{normalize_archive_relpath(relpath)}"


def parse_sdx_uri(uri: str) -> tuple[str, str]:
    """Parse ``sdx://<mount_id>/<relpath>`` into ``(mount_id, relpath)``."""
    if not isinstance(uri, str) or not uri.startswith(SDX_URI_PREFIX):
        raise ValueError(f"Not an sdx:// URI: {uri!r}")
    rest = uri[len(SDX_URI_PREFIX) :]
    slash = rest.find("/")
    if slash <= 0 or slash == len(rest) - 1:
        raise ValueError(f"Malformed sdx:// URI: {uri!r}")
    mount_id = rest[:slash]
    relpath = normalize_archive_relpath(rest[slash + 1 :])
    return mount_id, relpath


class ArchiveProvider(Provider):
    """Read-only Provider adapter over one or more `.sdx` archive mounts."""

    name: str = "archive"
    kind: str = "sdx"
    supports_append: bool = False

    def __init__(
        self,
        mounts: list[ArchiveMount],
        *,
        only_agents: list[str] | None = None,
    ) -> None:
        self.mounts: list[ArchiveMount] = list(mounts)
        self._mounts_by_id: dict[str, ArchiveMount] = {
            m.mount_id: m for m in self.mounts
        }
        self.only_agents: set[str] | None = (
            {a.strip().lower() for a in only_agents if a and a.strip()}
            if only_agents
            else None
        )
        if self.mounts:
            self.root = self.mounts[0].root_path

    def has_storage(self) -> bool:
        return any(m.online and m.root_path.is_dir() for m in self.mounts)

    def _resolve_source(self, src: str) -> tuple[str, str, Path]:
        if src.startswith(SDX_URI_PREFIX):
            mount_id, relpath = parse_sdx_uri(src)
            bundle_path = resolve_bundle_path(mount_id, relpath, self._mounts_by_id)
            return mount_id, relpath, bundle_path
        p = Path(src)
        return "", p.name, p

    def _resolve_session_bundle(self, session: SessionMeta) -> tuple[str, str, Path]:
        mount_id = str(getattr(session, "archive_mount", "") or "")
        relpath = str(getattr(session, "archive_relpath", "") or "")
        if mount_id and relpath:
            bundle_path = resolve_bundle_path(mount_id, relpath, self._mounts_by_id)
            return mount_id, normalize_archive_relpath(relpath), bundle_path

        for cand in [session.file_path, *(session.sources or [])]:
            if isinstance(cand, str) and cand.startswith(SDX_URI_PREFIX):
                m_id, r_path = parse_sdx_uri(cand)
                bundle_path = resolve_bundle_path(m_id, r_path, self._mounts_by_id)
                return m_id, r_path, bundle_path

        if session.file_path and Path(session.file_path).is_file():
            p = Path(session.file_path)
            return "", p.name, p

        raise ArchiveOfflineError(
            mount_id=mount_id,
            label=mount_id,
            root_path="",
            relpath=relpath or session.file_path,
        )

    # -- Provider interface --------------------------------------------------

    def discover(self) -> list[SessionMeta]:
        """Walk all online mounts for `*.sdx`, reading root `manifest.json` in O(1)."""
        discovered: list[SessionMeta] = []
        for mount in self.mounts:
            if not mount.online:
                continue
            try:
                if not (mount.root_path / SENTINEL_FILENAME).is_file():
                    continue
            except OSError:
                continue

            bundle_paths: list[Path] = []
            for dirpath, dirnames, filenames in mount.root_path.walk() if hasattr(Path, "walk") else _os_walk(mount.root_path):
                # Skip staging & transfers directories
                dirnames[:] = sorted(
                    d for d in dirnames if d not in (".staging", "transfers")
                )
                for fname in sorted(filenames):
                    if fname.endswith(".sdx"):
                        bundle_paths.append(Path(dirpath) / fname)

            for bundle_path in bundle_paths:
                try:
                    relpath = normalize_archive_relpath(
                        bundle_path.relative_to(mount.root_path).as_posix()
                    )
                    manifest = read_manifest(bundle_path)
                except (ArchiveCorruptError, OSError, ValueError):
                    continue

                if manifest.get("schema") != SDX_SCHEMA:
                    continue

                agent = str(manifest.get("agent") or "").strip().lower()
                if not agent:
                    continue
                if self.only_agents is not None and agent not in self.only_agents:
                    continue

                uri = make_sdx_uri(mount.mount_id, relpath)
                archived_at = int(manifest.get("archived_at") or 0)
                source_host = str(manifest.get("source_host") or "")
                root_session_id = str(manifest.get("root_session_id") or "")

                for s in manifest.get("sessions") or []:
                    if not isinstance(s, dict) or not s.get("session_id"):
                        continue
                    meta = SessionMeta(
                        agent=agent,
                        session_id=str(s["session_id"]),
                        title=str(s.get("title") or ""),
                        cwd=str(s.get("cwd") or ""),
                        file_path=uri,
                        first_ts=int(s.get("first_ts") or 0),
                        last_ts=int(s.get("last_ts") or 0),
                        subagent=bool(s.get("subagent", False)),
                        parent_session_id=str(s.get("parent_session_id") or ""),
                        sources=[uri],
                    )
                    # Attach archive attributes compatibly before & after model.py Wave 2 update
                    setattr(meta, "storage", "archive")
                    setattr(meta, "archive_mount", mount.mount_id)
                    setattr(meta, "archive_relpath", relpath)
                    setattr(meta, "archived_at", archived_at)
                    setattr(meta, "source_host", source_host)
                    setattr(meta, "root_session_id", root_session_id)
                    setattr(meta, "content_sha256", str(s.get("canonical_sha256") or ""))
                    discovered.append(meta)

        return discovered

    def source_fingerprint(self, src: str) -> tuple[int, int]:
        """Return ``(size, mtime_ns)`` for a logical ``sdx://`` source URI or file path."""
        _mount_id, _relpath, bundle_path = self._resolve_source(src)
        st = bundle_path.stat()
        return st.st_size, st.st_mtime_ns

    def scan_source(
        self,
        src: str,
        session: SessionMeta,
        state: dict | None,
        emit: Callable[[MessageRecord], None],
    ) -> dict:
        """Scan ALL sessions inside a `.sdx` bundle in a single pass."""
        mount_id, relpath, bundle_path = self._resolve_source(src)
        manifest = read_manifest(bundle_path)
        agent = str(manifest.get("agent") or session.agent)
        sessions = manifest.get("sessions") or []

        for s in sessions:
            s_idx = int(s["idx"])
            for rec, _raw in iter_canonical_messages(
                bundle_path,
                s_idx,
                agent=agent,
                mount_id=mount_id,
                relpath=relpath,
            ):
                emit(rec)

        return {
            "schema": SDX_SCHEMA,
            "archive_id": str(manifest.get("archive_id") or ""),
            "sessions": len(sessions),
            "canonical_tree_sha256": str(manifest.get("canonical_tree_sha256") or ""),
        }

    def iter_messages(
        self, session: SessionMeta, include_raw: bool = False
    ) -> Iterator[MessageRecord | tuple[MessageRecord, dict]]:
        """Iterate messages for one session inside its `.sdx` bundle."""
        mount_id, relpath, bundle_path = self._resolve_session_bundle(session)
        manifest = read_manifest(bundle_path)
        sessions = manifest.get("sessions") or []
        target = next(
            (s for s in sessions if str(s.get("session_id")) == session.session_id),
            None,
        )
        if target is None:
            return

        s_idx = int(target["idx"])
        agent = str(manifest.get("agent") or session.agent)
        for rec, raw in iter_canonical_messages(
            bundle_path,
            s_idx,
            agent=agent,
            mount_id=mount_id,
            relpath=relpath,
        ):
            if include_raw:
                yield rec, raw
            else:
                yield rec

    def read_raw(self, locator: dict[str, Any]) -> dict[str, Any]:
        """O(1) read of the full canonical message dict addressed by an ``sdx`` locator."""
        mount_id = str(locator.get("mount_id") or "")
        relpath = str(locator.get("relpath") or "")
        if mount_id and relpath:
            bundle_path = resolve_bundle_path(mount_id, relpath, self._mounts_by_id)
        elif locator.get("path"):
            bundle_path = Path(str(locator["path"]))
        else:
            raise ArchiveOfflineError(
                mount_id=mount_id, label=mount_id, root_path="", relpath=relpath
            )

        session_idx = int(locator["session_idx"])
        if "frame" in locator and "line_in_frame" in locator:
            return read_canonical_line(
                bundle_path,
                session_idx,
                int(locator["frame"]),
                int(locator["line_in_frame"]),
            )

        # Fallback: locate frame via seq in frames.json
        seq = int(locator["seq"])
        import zipfile

        with zipfile.ZipFile(bundle_path, "r") as zf:
            frames = orjson.loads(zf.read(f"canonical/s/{session_idx}.frames.json"))
        for f_idx, f_entry in enumerate(frames):
            start_seq, count = int(f_entry[0]), int(f_entry[1])
            if start_seq <= seq < start_seq + count:
                return read_canonical_line(bundle_path, session_idx, f_idx, seq - start_seq)
        raise KeyError(f"Sequence {seq} not found in session {session_idx} of {bundle_path}")

    def read_context_text(
        self, locator: dict[str, Any], *, max_chars: int = 200_000
    ) -> str:
        """O(1) snippet reconstruction using :func:`read_canonical_line`."""
        obj = self.read_raw(locator)
        parts: list[str] = []
        remaining = max(0, int(max_chars))

        def _append(val: str) -> None:
            nonlocal remaining
            if not val or remaining <= 0:
                return
            if len(val) > remaining:
                parts.append(val[:remaining])
                remaining = 0
            else:
                parts.append(val)
                remaining -= len(val)

        _append(str(obj.get("text") or ""))
        _append(str(obj.get("reasoning") or ""))
        for tool in obj.get("tools") or []:
            if remaining <= 0:
                break
            if not isinstance(tool, dict):
                continue
            _append(str(tool.get("name") or ""))
            _append(str(tool.get("input_summary") or ""))
            t_in = tool.get("input")
            if isinstance(t_in, str):
                _append(t_in)
            elif t_in is not None:
                try:
                    _append(json.dumps(t_in, ensure_ascii=False, default=str))
                except (TypeError, ValueError):
                    _append(str(t_in))
            _append(str(tool.get("output") or ""))

        return "\n".join(parts)

    def list_artifacts(self, session: SessionMeta) -> list[dict[str, Any]]:
        """List raw artifacts stored in *session*'s `.sdx` bundle."""
        _m_id, _rel, bundle_path = self._resolve_session_bundle(session)
        return list_bundle_artifacts(bundle_path)

    def read_artifact(
        self,
        session: SessionMeta,
        artifact_key: str,
        *,
        max_bytes: int = 20_000_000,
    ) -> tuple[bytes, str]:
        """Read a single raw artifact from *session*'s `.sdx` bundle."""
        _m_id, _rel, bundle_path = self._resolve_session_bundle(session)
        return read_bundle_artifact(bundle_path, artifact_key, max_bytes=max_bytes)


def _os_walk(root: Path):
    import os

    for dirpath, dirnames, filenames in os.walk(root):
        yield Path(dirpath), dirnames, filenames
