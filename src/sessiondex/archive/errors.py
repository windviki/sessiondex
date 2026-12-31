"""Exception hierarchy for the lossless .sdx archive engine."""
from __future__ import annotations

import datetime as _dt


class ArchiveError(Exception):
    """Base exception for all sessiondex archive operations."""


class ArchiveOfflineError(ArchiveError):
    """Raised when an archive bundle lives on a missing or unmounted archive root."""

    def __init__(
        self,
        mount_id: str = "",
        label: str = "",
        root_path: str = "",
        relpath: str = "",
        message: str | None = None,
    ) -> None:
        self.mount_id = str(mount_id or "")
        self.label = str(label or mount_id or "")
        self.root_path = str(root_path or "")
        self.relpath = str(relpath or "")
        if message is None:
            desc = self.label or self.mount_id or "unknown"
            loc = f" at {self.root_path}" if self.root_path else ""
            target = f" ({self.relpath})" if self.relpath else ""
            message = (
                f"Archive mount '{desc}'{loc} is offline or unavailable{target}. "
                "Attach/mount the archive volume and retry."
            )
        super().__init__(message)


class ArchiveCorruptError(ArchiveError):
    """Raised when a .sdx container or internal structure is malformed or corrupt."""


class ArchiveActiveSessionError(ArchiveError):
    """Raised when refusing to mutate or purge an active/locked live session."""


class ArchiveVerificationError(ArchiveError):
    """Raised when checksum, schema, manifest, or receipt verification fails."""


class ArchiveRelocatedError(ArchiveError):
    """Raised when a session was migrated off-host and only a ledger stub remains."""

    def __init__(
        self,
        agent: str = "",
        session_id: str = "",
        dest_label: str = "",
        moved_at: int = 0,
        mount_id: str = "",
        message: str | None = None,
    ) -> None:
        self.agent = str(agent or "")
        self.session_id = str(session_id or "")
        self.dest_label = str(dest_label or "")
        self.moved_at = int(moved_at or 0)
        self.mount_id = str(mount_id or "")
        if message is None:
            when = ""
            if self.moved_at > 0:
                dt = _dt.datetime.fromtimestamp(
                    self.moved_at / 1000.0, tz=_dt.timezone.utc
                )
                when = f" on {dt.strftime('%Y-%m-%d')}"
            dest = self.dest_label or self.mount_id or "external archive"
            sid_ref = f"{self.agent}/{self.session_id}" if self.agent else self.session_id
            message = (
                f"Session {sid_ref} was losslessly moved off-host to '{dest}'{when}."
            )
        super().__init__(message)
