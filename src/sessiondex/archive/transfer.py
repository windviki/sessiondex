"""Cloud-to-PC transfer lifecycle, receipt-gated cloud purge, and cross-host dedup.

Schemas:
* ``sdx-transfer/1``: Transfer batch manifest (per-bundle whole-file SHA-256 + ``manifest_sha256``).
* ``sdx-receipt/1``:  Verified reception receipt (per-bundle verification status + ``receipt_sha256``).
"""
from __future__ import annotations

import datetime as _dt
import hashlib
import os
import shutil
import socket
import tarfile
import time
import uuid
from dataclasses import dataclass
from pathlib import Path
from typing import Any

import orjson

from .errors import ArchiveCorruptError, ArchiveVerificationError
from .format import (
    SDX_SCHEMA,
    _CHUNK_SIZE,
    _fsync_dir,
    _json_dumps_bytes,
    _sha256_file,
    iter_canonical_messages,
    normalize_archive_relpath,
    read_manifest,
    verify_bundle,
)
from .mounts import (
    SENTINEL_FILENAME,
    ArchiveMount,
    append_ledger,
    ensure_archive_root,
    probe_mount,
    read_ledger,
)

TRANSFER_MANIFEST_SCHEMA = "sdx-transfer/1"
TRANSFER_RECEIPT_SCHEMA = "sdx-receipt/1"


# ---------------------------------------------------------------------------
# Integrity helpers
# ---------------------------------------------------------------------------


def _canonical_digest(obj: dict[str, Any], *, exclude_key: str) -> str:
    payload = {k: v for k, v in obj.items() if k != exclude_key}
    return hashlib.sha256(_json_dumps_bytes(payload)).hexdigest()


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


def _load_and_verify_manifest(manifest_path: Path) -> dict[str, Any]:
    p = Path(manifest_path)
    if not p.is_file():
        raise ArchiveVerificationError(f"Transfer manifest not found: {p}")
    try:
        manifest = orjson.loads(p.read_bytes())
    except (OSError, orjson.JSONDecodeError) as exc:
        raise ArchiveVerificationError(f"Cannot parse transfer manifest {p}: {exc}") from exc
    if not isinstance(manifest, dict):
        raise ArchiveVerificationError(f"Transfer manifest {p} is not a JSON object")
    if manifest.get("schema") != TRANSFER_MANIFEST_SCHEMA:
        raise ArchiveVerificationError(
            f"Unsupported transfer manifest schema {manifest.get('schema')!r} in {p}"
        )
    exp_sha = str(manifest.get("manifest_sha256") or "")
    actual_sha = _canonical_digest(manifest, exclude_key="manifest_sha256")
    if not exp_sha or actual_sha != exp_sha:
        raise ArchiveVerificationError(
            f"Transfer manifest integrity check failed (tampered manifest_sha256) in {p}"
        )
    if not isinstance(manifest.get("bundles"), list):
        raise ArchiveVerificationError(f"Invalid bundles list in transfer manifest {p}")
    return manifest


def _load_and_verify_receipt(receipt_path: Path) -> dict[str, Any]:
    p = Path(receipt_path)
    if not p.is_file():
        raise ArchiveVerificationError(f"Transfer receipt not found: {p}")
    try:
        receipt = orjson.loads(p.read_bytes())
    except (OSError, orjson.JSONDecodeError) as exc:
        raise ArchiveVerificationError(f"Cannot parse transfer receipt {p}: {exc}") from exc
    if not isinstance(receipt, dict):
        raise ArchiveVerificationError(f"Transfer receipt {p} is not a JSON object")
    if receipt.get("schema") != TRANSFER_RECEIPT_SCHEMA:
        raise ArchiveVerificationError(
            f"Unsupported receipt schema {receipt.get('schema')!r} in {p}"
        )
    exp_sha = str(receipt.get("receipt_sha256") or "")
    actual_sha = _canonical_digest(receipt, exclude_key="receipt_sha256")
    if not exp_sha or actual_sha != exp_sha:
        raise ArchiveVerificationError(
            f"Transfer receipt integrity check failed (tampered receipt_sha256) in {p}"
        )
    if not isinstance(receipt.get("bundles"), list):
        raise ArchiveVerificationError(f"Invalid bundles list in transfer receipt {p}")
    return receipt


def _walk_sdx_files(root: Path) -> list[Path]:
    out: list[Path] = []
    if not root.is_dir():
        return out
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(d for d in dirnames if d not in (".staging", "transfers"))
        for fname in sorted(filenames):
            if fname.endswith(".sdx"):
                out.append(Path(dirpath) / fname)
    return out


def _prune_empty_parents(path: Path, stop_root: Path) -> None:
    stop = stop_root.resolve()
    cur = path.parent
    while True:
        try:
            if cur.resolve() == stop or stop not in cur.resolve().parents:
                break
            cur.rmdir()
            cur = cur.parent
        except OSError:
            break


def _copy_file_atomic(src: Path, dest: Path, staging_dir: Path) -> None:
    staging_dir.mkdir(parents=True, exist_ok=True)
    tmp = staging_dir / f"{dest.name}.recv.{os.getpid()}.{uuid.uuid4().hex[:8]}"
    try:
        with open(src, "rb") as in_fh, open(tmp, "wb") as out_fh:
            while True:
                chunk = in_fh.read(_CHUNK_SIZE)
                if not chunk:
                    break
                out_fh.write(chunk)
            out_fh.flush()
            os.fsync(out_fh.fileno())
        dest.parent.mkdir(parents=True, exist_ok=True)
        os.replace(tmp, dest)
        _fsync_dir(dest.parent)
    except BaseException:
        try:
            if tmp.exists():
                tmp.unlink()
        except OSError:
            pass
        raise


# ---------------------------------------------------------------------------
# 1. pack_transfer
# ---------------------------------------------------------------------------


def pack_transfer(
    archive_root: Path,
    *,
    dest_label: str,
    out_path: Path | None = None,
    agents: list[str] | None = None,
    include_already_transferred: bool = False,
) -> dict[str, Any]:
    """Build a signed ``sdx-transfer/1`` batch manifest for bundles in *archive_root*."""
    root = Path(archive_root)
    mount = probe_mount(root)
    want_agents = (
        {a.strip().lower() for a in agents if a and a.strip()} if agents else None
    )

    already_relpaths: set[str] = set()
    already_hashes: set[str] = set()
    if not include_already_transferred:
        for ev in read_ledger(root):
            ev_type = ev.get("event")
            if ev_type == "moved_off_host" or (
                ev_type == "transferred" and ev.get("dest_label") == dest_label
            ):
                if ev.get("relpath"):
                    already_relpaths.add(str(ev["relpath"]))
                if ev.get("bundle_sha256"):
                    already_hashes.add(str(ev["bundle_sha256"]))

    bundles: list[dict[str, Any]] = []
    for bundle_path in _walk_sdx_files(root):
        relpath = normalize_archive_relpath(bundle_path.relative_to(root).as_posix())
        b_manifest = read_manifest(bundle_path)
        if b_manifest.get("schema") != SDX_SCHEMA:
            continue
        agent = str(b_manifest.get("agent") or "").strip().lower()
        if want_agents is not None and agent not in want_agents:
            continue
        sha, size = _sha256_file(bundle_path)
        if not include_already_transferred and (
            relpath in already_relpaths or sha in already_hashes
        ):
            continue
        bundles.append(
            {
                "relpath": relpath,
                "agent": agent,
                "archive_id": str(b_manifest.get("archive_id") or ""),
                "root_session_id": str(b_manifest.get("root_session_id") or ""),
                "session_ids": [
                    str(s["session_id"])
                    for s in b_manifest.get("sessions") or []
                    if isinstance(s, dict) and s.get("session_id")
                ],
                "canonical_tree_sha256": str(
                    b_manifest.get("canonical_tree_sha256") or ""
                ),
                "sha256": sha,
                "bytes": size,
            }
        )

    now_ms = int(time.time() * 1000)
    ts_slug = _dt.datetime.fromtimestamp(now_ms / 1000.0, tz=_dt.timezone.utc).strftime(
        "%Y%m%dT%H%M%SZ"
    )
    batch_id = f"batch-{ts_slug}-{uuid.uuid4().hex[:8]}"

    manifest: dict[str, Any] = {
        "schema": TRANSFER_MANIFEST_SCHEMA,
        "batch_id": batch_id,
        "created_at": now_ms,
        "source_host": socket.gethostname(),
        "source_mount_id": mount.mount_id,
        "dest_label": str(dest_label),
        "bundle_count": len(bundles),
        "total_bytes": sum(int(b["bytes"]) for b in bundles),
        "bundles": bundles,
    }
    manifest["manifest_sha256"] = _canonical_digest(
        manifest, exclude_key="manifest_sha256"
    )

    target_path = (
        Path(out_path)
        if out_path is not None
        else (root / "transfers" / f"{batch_id}.manifest.json")
    )
    _write_json_atomic(target_path, manifest)

    return {**manifest, "manifest_path": str(target_path)}


# ---------------------------------------------------------------------------
# 2. export_batch (split uncompressed .tar chunks for filesctl / manual transfer)
# ---------------------------------------------------------------------------


def export_batch(
    archive_root: Path,
    manifest_path: Path,
    out_dir: Path,
    *,
    split_gb: float = 2.0,
) -> dict[str, Any]:
    """Pack manifest bundles into uncompressed `.tar` chunks <= ``split_gb`` GiB."""
    root = Path(archive_root)
    manifest_p = Path(manifest_path)
    out = Path(out_dir)
    out.mkdir(parents=True, exist_ok=True)

    manifest = _load_and_verify_manifest(manifest_p)
    batch_id = str(manifest["batch_id"])
    split_bytes = max(1, int(float(split_gb) * (1024**3)))
    manifest_bytes = manifest_p.read_bytes()

    # Write standalone manifest copy into out_dir
    out_manifest_path = out / f"{batch_id}.manifest.json"
    if out_manifest_path.resolve() != manifest_p.resolve():
        tmp_m = out / f".{out_manifest_path.name}.tmp.{os.getpid()}"
        with open(tmp_m, "wb") as fh:
            fh.write(manifest_bytes)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp_m, out_manifest_path)

    # Pre-verify every bundle exists & matches manifest SHA-256 before writing chunks
    verified_inputs: list[tuple[str, Path, int]] = []
    for entry in manifest["bundles"]:
        relpath = normalize_archive_relpath(str(entry["relpath"]))
        src_file = root / relpath
        if not src_file.is_file():
            raise ArchiveVerificationError(
                f"Bundle listed in manifest is missing: {src_file}"
            )
        actual_sha, actual_size = _sha256_file(src_file)
        if actual_sha != str(entry["sha256"]) or actual_size != int(entry["bytes"]):
            raise ArchiveVerificationError(
                f"Bundle integrity mismatch before export: {relpath}"
            )
        verified_inputs.append((relpath, src_file, actual_size))

    chunks_meta: list[dict[str, Any]] = []
    part_idx = 0
    cur_tf: tarfile.TarFile | None = None
    cur_tmp_path: Path | None = None
    cur_final_path: Path | None = None
    cur_bytes = 0
    cur_bundles: list[str] = []

    def _open_chunk() -> None:
        nonlocal part_idx, cur_tf, cur_tmp_path, cur_final_path, cur_bytes, cur_bundles
        part_idx += 1
        fname = f"{batch_id}.part{part_idx:03d}.tar"
        cur_final_path = out / fname
        cur_tmp_path = out / f".{fname}.tmp.{os.getpid()}.{uuid.uuid4().hex[:6]}"
        cur_tf = tarfile.open(cur_tmp_path, mode="w", format=tarfile.PAX_FORMAT)
        cur_bytes = 0
        cur_bundles = []
        if part_idx == 1:
            import io

            ti = tarfile.TarInfo(name="manifest.json")
            ti.size = len(manifest_bytes)
            ti.mode = 0o644
            ti.mtime = int(manifest.get("created_at", 0) // 1000)
            cur_tf.addfile(ti, io.BytesIO(manifest_bytes))
            cur_bytes += 1024 + ((len(manifest_bytes) + 511) // 512) * 512

    def _close_chunk() -> None:
        nonlocal cur_tf, cur_tmp_path, cur_final_path, cur_bytes, cur_bundles
        if cur_tf is None or cur_tmp_path is None or cur_final_path is None:
            return
        cur_tf.close()
        cur_tf = None
        os.replace(cur_tmp_path, cur_final_path)
        _fsync_dir(out)
        c_sha, c_size = _sha256_file(cur_final_path)
        chunks_meta.append(
            {
                "part": part_idx,
                "filename": cur_final_path.name,
                "path": str(cur_final_path),
                "bytes": c_size,
                "sha256": c_sha,
                "bundles": list(cur_bundles),
            }
        )
        cur_tmp_path = None
        cur_final_path = None

    try:
        if not verified_inputs:
            _open_chunk()
            _close_chunk()
        else:
            _open_chunk()
            for relpath, src_file, file_size in verified_inputs:
                # Tar PAX header (~1024B) + 512B-padded data + 1024B EOF trailer
                est_entry = 1024 + ((file_size + 511) // 512) * 512
                if cur_bundles and (cur_bytes + est_entry + 1024 > split_bytes):
                    _close_chunk()
                    _open_chunk()
                assert cur_tf is not None
                cur_tf.add(src_file, arcname=relpath, recursive=False)
                cur_bytes += est_entry
                cur_bundles.append(relpath)
            _close_chunk()
    except BaseException:
        if cur_tf is not None:
            try:
                cur_tf.close()
            except Exception:
                pass
        if cur_tmp_path is not None and cur_tmp_path.exists():
            try:
                cur_tmp_path.unlink()
            except OSError:
                pass
        raise

    return {
        "batch_id": batch_id,
        "manifest_path": str(out_manifest_path),
        "out_dir": str(out),
        "split_gb": float(split_gb),
        "chunk_count": len(chunks_meta),
        "chunks": chunks_meta,
        "bundle_count": len(verified_inputs),
        "total_bytes": sum(int(c["bytes"]) for c in chunks_meta),
    }


# ---------------------------------------------------------------------------
# 3. receive_batch (supports directory of .sdx OR .tar chunks)
# ---------------------------------------------------------------------------


def _stage_tar_sources(tar_paths: list[Path], stage_dir: Path) -> dict[str, Path]:
    """Safely extract `.sdx` entries from transfer `.tar` chunks into *stage_dir*."""
    staged: dict[str, Path] = {}
    stage_root = stage_dir.resolve()
    for tar_p in sorted(tar_paths):
        try:
            with tarfile.open(tar_p, mode="r:*") as tf:
                for ti in tf:
                    if ti.issym() or ti.islnk() or ti.isdev() or ti.isfifo():
                        raise ArchiveCorruptError(
                            f"Refusing non-regular tar entry {ti.name!r} in transfer tar {tar_p}"
                        )
                    if not ti.isfile():
                        continue
                    try:
                        norm = normalize_archive_relpath(ti.name)
                    except ValueError as exc:
                        raise ArchiveCorruptError(
                            f"Unsafe path in transfer tar {tar_p}: {exc}"
                        ) from exc
                    if not norm.endswith(".sdx"):
                        continue
                    dest = (stage_root / norm).resolve()
                    if dest != stage_root and stage_root not in dest.parents:
                        raise ArchiveCorruptError(
                            f"Tar traversal blocked in {tar_p}: {ti.name!r}"
                        )
                    dest.parent.mkdir(parents=True, exist_ok=True)
                    ef = tf.extractfile(ti)
                    if ef is None:
                        continue
                    with open(dest, "wb") as out_fh:
                        while True:
                            chunk = ef.read(_CHUNK_SIZE)
                            if not chunk:
                                break
                            out_fh.write(chunk)
                    staged[norm] = dest
        except tarfile.TarError as exc:
            raise ArchiveCorruptError(f"Corrupt transfer tar {tar_p}: {exc}") from exc
    return staged


def receive_batch(
    dest_archive_root: Path,
    manifest_path: Path,
    source_path: Path,
    *,
    receipt_out: Path | None = None,
    verifier_host: str = "",
) -> dict[str, Any]:
    """Verify and atomically install transferred `.sdx` bundles, issuing an `sdx-receipt/1`."""
    dest_root = Path(dest_archive_root)
    src = Path(source_path)
    manifest = _load_and_verify_manifest(Path(manifest_path))

    dest_mount = ensure_archive_root(
        dest_root, label=str(manifest.get("dest_label") or dest_root.name)
    )
    batch_id = str(manifest["batch_id"])
    staging_dir = dest_root / ".staging" / f"recv-{batch_id}-{os.getpid()}-{uuid.uuid4().hex[:6]}"
    staging_dir.mkdir(parents=True, exist_ok=True)

    # Index available candidate files from tar chunks and/or directory
    staged_from_tar: dict[str, Path] = {}
    direct_by_basename: dict[str, list[Path]] = {}
    try:
        if src.is_file() and src.suffix.lower() == ".tar":
            staged_from_tar = _stage_tar_sources([src], staging_dir / "tar")
        elif src.is_dir():
            tar_files = sorted(src.glob("*.tar"))
            if tar_files:
                staged_from_tar = _stage_tar_sources(tar_files, staging_dir / "tar")
            for sdx_p in _walk_sdx_files(src):
                direct_by_basename.setdefault(sdx_p.name, []).append(sdx_p)

        bundle_results: list[dict[str, Any]] = []
        verified_now = int(time.time() * 1000)

        for entry in manifest["bundles"]:
            relpath = normalize_archive_relpath(str(entry["relpath"]))
            exp_sha = str(entry["sha256"])
            exp_bytes = int(entry["bytes"])
            dest_file = dest_root / relpath

            status = "missing"
            deduped = False
            err_msg = ""

            # Fast dedup check: already installed with matching SHA-256 and valid deep check?
            if dest_file.is_file():
                cur_sha, cur_bytes = _sha256_file(dest_file)
                if cur_sha == exp_sha and cur_bytes == exp_bytes:
                    try:
                        verify_bundle(dest_file, deep=True)
                        status = "verified"
                        deduped = True
                    except (ArchiveCorruptError, ArchiveVerificationError):
                        status = "missing"  # fall through to reinstall from source

            if status != "verified":
                # Locate candidate source file
                cand: Path | None = None
                if relpath in staged_from_tar:
                    cand = staged_from_tar[relpath]
                elif src.is_dir() and (src / relpath).is_file():
                    cand = src / relpath
                else:
                    bname = Path(relpath).name
                    matches = direct_by_basename.get(bname) or []
                    if len(matches) == 1:
                        cand = matches[0]
                    elif len(matches) > 1:
                        for m_p in matches:
                            if _sha256_file(m_p)[0] == exp_sha:
                                cand = m_p
                                break

                if cand is None or not cand.is_file():
                    status = "missing"
                    err_msg = f"Bundle {relpath} not found in {src}"
                else:
                    actual_sha, actual_bytes = _sha256_file(cand)
                    if actual_sha != exp_sha or actual_bytes != exp_bytes:
                        status = "mismatch"
                        err_msg = (
                            f"Whole-file checksum/size mismatch: expected "
                            f"{exp_sha[:12]} ({exp_bytes} B), got {actual_sha[:12]} ({actual_bytes} B)"
                        )
                    else:
                        # Deep verify before installing atomically into dest_archive_root
                        try:
                            verify_bundle(cand, deep=True)
                        except (ArchiveCorruptError, ArchiveVerificationError) as exc:
                            status = "corrupt"
                            err_msg = str(exc)
                        else:
                            _copy_file_atomic(cand, dest_file, staging_dir / "install")
                            status = "verified"
                            deduped = False

            bundle_results.append(
                {
                    "relpath": relpath,
                    "agent": str(entry.get("agent") or ""),
                    "archive_id": str(entry.get("archive_id") or ""),
                    "root_session_id": str(entry.get("root_session_id") or ""),
                    "session_ids": list(entry.get("session_ids") or []),
                    "sha256": exp_sha,
                    "bytes": exp_bytes,
                    "status": status,
                    "deduplicated": deduped,
                    "error": err_msg,
                }
            )

        verified_count = sum(1 for r in bundle_results if r["status"] == "verified")
        failed_count = len(bundle_results) - verified_count

        receipt: dict[str, Any] = {
            "schema": TRANSFER_RECEIPT_SCHEMA,
            "batch_id": batch_id,
            "manifest_sha256": str(manifest["manifest_sha256"]),
            "verified_at": verified_now,
            "verifier_host": verifier_host or socket.gethostname(),
            "dest_label": str(manifest.get("dest_label") or dest_mount.label),
            "dest_mount_id": dest_mount.mount_id,
            "all_verified": (failed_count == 0),
            "verified_count": verified_count,
            "failed_count": failed_count,
            "bundles": bundle_results,
        }
        receipt["receipt_sha256"] = _canonical_digest(
            receipt, exclude_key="receipt_sha256"
        )

        receipt_path = (
            Path(receipt_out)
            if receipt_out is not None
            else (dest_root / "transfers" / f"{batch_id}.receipt.json")
        )
        _write_json_atomic(receipt_path, receipt)

        if verified_count > 0:
            append_ledger(
                dest_root,
                {
                    "event": "received_batch",
                    "ts": verified_now,
                    "batch_id": batch_id,
                    "verified_count": verified_count,
                    "failed_count": failed_count,
                    "source_host": str(manifest.get("source_host") or ""),
                    "dest_mount_id": dest_mount.mount_id,
                },
            )

        return {**receipt, "receipt_path": str(receipt_path)}
    finally:
        shutil.rmtree(staging_dir, ignore_errors=True)


# ---------------------------------------------------------------------------
# 4. purge_cloud (receipt-gated deletion + ledger moved_off_host stubs)
# ---------------------------------------------------------------------------


def purge_cloud(
    archive_root: Path,
    receipt_path: Path,
    *,
    manifest_path: Path | None = None,
    dry_run: bool = False,
) -> dict[str, Any]:
    """Safely delete verified `.sdx` bundles from cloud storage using a verified receipt.

    Validates ``receipt_sha256`` (and optional ``manifest_path`` linkage),
    re-hashes every local `.sdx` asserting ``local_sha256 == receipt.sha256``
    BEFORE deleting any file, unlinks verified bundles, appends lightweight
    ``moved_off_host`` stubs to ``ledger.jsonl``, and returns reclaimed bytes
    plus purged session IDs so the CLI can trigger ``scan --full``.
    """
    root = Path(archive_root)
    receipt = _load_and_verify_receipt(Path(receipt_path))

    if manifest_path is not None:
        manifest = _load_and_verify_manifest(Path(manifest_path))
        if receipt.get("batch_id") != manifest.get("batch_id") or receipt.get(
            "manifest_sha256"
        ) != manifest.get("manifest_sha256"):
            raise ArchiveVerificationError(
                "Receipt batch_id / manifest_sha256 does not match transfer manifest"
            )

    # Pre-check pass: re-hash all existing verified local bundles BEFORE unlinking anything
    to_purge: list[tuple[dict[str, Any], str, Path, int]] = []
    skipped_unverified: list[str] = []
    already_missing: list[str] = []

    for entry in receipt["bundles"]:
        relpath = normalize_archive_relpath(str(entry["relpath"]))
        if entry.get("status") != "verified":
            skipped_unverified.append(relpath)
            continue
        local_path = root / relpath
        if not local_path.is_file():
            already_missing.append(relpath)
            continue
        local_sha, local_bytes = _sha256_file(local_path)
        exp_sha = str(entry.get("sha256") or "")
        if local_sha != exp_sha:
            raise ArchiveVerificationError(
                f"Local bundle SHA-256 mismatch for {relpath}: "
                f"local={local_sha[:12]} != receipt={exp_sha[:12]}. Aborting purge."
            )
        to_purge.append((entry, relpath, local_path, local_bytes))

    moved_at = int(time.time() * 1000)
    purged_bundles: list[str] = []
    purged_session_ids: list[str] = []
    reclaimed_bytes = 0

    for entry, relpath, local_path, local_bytes in to_purge:
        sids = [str(s) for s in (entry.get("session_ids") or []) if s]
        agent = str(entry.get("agent") or "")
        root_sid = str(entry.get("root_session_id") or "")
        if not sids or not agent:
            try:
                b_man = read_manifest(local_path)
                agent = agent or str(b_man.get("agent") or "")
                root_sid = root_sid or str(b_man.get("root_session_id") or "")
                if not sids:
                    sids = [
                        str(s["session_id"])
                        for s in b_man.get("sessions") or []
                        if isinstance(s, dict) and s.get("session_id")
                    ]
            except ArchiveCorruptError:
                pass
        if root_sid and root_sid not in sids:
            sids.insert(0, root_sid)

        if not dry_run:
            local_path.unlink()
            _prune_empty_parents(local_path, root)
            append_ledger(
                root,
                {
                    "event": "moved_off_host",
                    "ts": moved_at,
                    "moved_at": moved_at,
                    "batch_id": str(receipt["batch_id"]),
                    "agent": agent,
                    "root_session_id": root_sid,
                    "session_ids": sids,
                    "relpath": relpath,
                    "bundle_sha256": str(entry["sha256"]),
                    "bytes": local_bytes,
                    "dest_label": str(receipt.get("dest_label") or ""),
                    "mount_id": str(receipt.get("dest_mount_id") or ""),
                    "verifier_host": str(receipt.get("verifier_host") or ""),
                },
            )

        purged_bundles.append(relpath)
        purged_session_ids.extend(sids)
        reclaimed_bytes += local_bytes

    return {
        "batch_id": str(receipt["batch_id"]),
        "dry_run": bool(dry_run),
        "dest_label": str(receipt.get("dest_label") or ""),
        "dest_mount_id": str(receipt.get("dest_mount_id") or ""),
        "purged_count": len(purged_bundles),
        "purged_bundles": purged_bundles,
        "purged_session_ids": purged_session_ids,
        "reclaimed_bytes": reclaimed_bytes,
        "skipped_unverified": skipped_unverified,
        "already_missing": already_missing,
        "compact_index_recommended": (not dry_run and len(purged_bundles) > 0),
    }


# ---------------------------------------------------------------------------
# 5. dedup_archives (exact content_sha256 + strict-prefix supersets)
# ---------------------------------------------------------------------------


@dataclass
class _ScannedBundle:
    mount: ArchiveMount
    relpath: str
    path: Path
    bundle_bytes: int
    manifest: dict[str, Any]
    agent: str
    root_session_id: str
    canonical_tree_sha256: str
    archived_at: int
    total_messages: int
    session_map: dict[str, dict[str, Any]]


def _canonical_message_signature(raw_obj: dict[str, Any]) -> bytes:
    """Stable content signature of a canonical message (ignoring volatile raw_ref)."""
    sig_obj = {
        "seq": raw_obj.get("seq"),
        "role": raw_obj.get("role"),
        "ts_ms": raw_obj.get("ts_ms"),
        "model": raw_obj.get("model"),
        "subagent": raw_obj.get("subagent"),
        "subagent_id": raw_obj.get("subagent_id"),
        "text": raw_obj.get("text"),
        "reasoning": raw_obj.get("reasoning"),
        "tools": raw_obj.get("tools"),
        "usage": raw_obj.get("usage"),
    }
    return _json_dumps_bytes(sig_obj)


def _is_strict_prefix(older: _ScannedBundle, newer: _ScannedBundle) -> bool:
    """Return True iff *older* is a strict canonical prefix snapshot of *newer*."""
    if older.canonical_tree_sha256 == newer.canonical_tree_sha256:
        return False
    # Every session in older must exist in newer
    for sid, old_s in older.session_map.items():
        new_s = newer.session_map.get(sid)
        if new_s is None:
            return False
        if int(new_s.get("msg_count", 0)) < int(old_s.get("msg_count", 0)):
            return False

    # Newer must have strictly more messages or strictly more sessions
    if not (
        newer.total_messages > older.total_messages
        or len(newer.session_map) > len(older.session_map)
    ):
        return False

    # Compare overlapping messages session by session
    for sid, old_s in older.session_map.items():
        new_s = newer.session_map[sid]
        if old_s.get("canonical_sha256") == new_s.get("canonical_sha256"):
            continue
        old_count = int(old_s.get("msg_count", 0))
        if old_count == 0:
            continue
        old_iter = iter_canonical_messages(older.path, int(old_s["idx"]))
        new_iter = iter_canonical_messages(newer.path, int(new_s["idx"]))
        for _ in range(old_count):
            try:
                _old_rec, old_raw = next(old_iter)
                _new_rec, new_raw = next(new_iter)
            except StopIteration:
                return False
            if _canonical_message_signature(old_raw) != _canonical_message_signature(
                new_raw
            ):
                return False
    return True


def _winner_rank(b: _ScannedBundle) -> tuple[Any, ...]:
    """Lower tuple wins (keep preferred mount / latest archive)."""
    return (
        0 if b.mount.primary else 1,
        0 if not b.mount.removable else 1,
        b.mount.mount_id,
        -b.archived_at,
        -b.bundle_bytes,
        b.relpath,
    )


def dedup_archives(
    mounts: list[ArchiveMount], *, apply: bool = False
) -> dict[str, Any]:
    """Detect (and optionally remove) exact duplicates & strict-prefix superseded snapshots.

    Diverged branches sharing ``(agent, root_session_id)`` are always preserved.
    """
    scanned: list[_ScannedBundle] = []
    for mount in mounts:
        if not mount.online:
            continue
        try:
            if not (mount.root_path / SENTINEL_FILENAME).is_file():
                continue
        except OSError:
            continue
        for b_path in _walk_sdx_files(mount.root_path):
            try:
                manifest = read_manifest(b_path)
            except ArchiveCorruptError:
                continue
            if manifest.get("schema") != SDX_SCHEMA:
                continue
            relpath = normalize_archive_relpath(
                b_path.relative_to(mount.root_path).as_posix()
            )
            sessions = manifest.get("sessions") or []
            s_map = {
                str(s["session_id"]): s
                for s in sessions
                if isinstance(s, dict) and s.get("session_id")
            }
            scanned.append(
                _ScannedBundle(
                    mount=mount,
                    relpath=relpath,
                    path=b_path,
                    bundle_bytes=b_path.stat().st_size,
                    manifest=manifest,
                    agent=str(manifest.get("agent") or "").strip().lower(),
                    root_session_id=str(manifest.get("root_session_id") or ""),
                    canonical_tree_sha256=str(
                        manifest.get("canonical_tree_sha256") or ""
                    ),
                    archived_at=int(manifest.get("archived_at") or 0),
                    total_messages=sum(int(s.get("msg_count") or 0) for s in sessions),
                    session_map=s_map,
                )
            )

    # Phase 1: Exact duplicates (same agent, root_session_id, canonical_tree_sha256)
    by_exact: dict[tuple[str, str, str], list[_ScannedBundle]] = {}
    for b in scanned:
        by_exact.setdefault(
            (b.agent, b.root_session_id, b.canonical_tree_sha256), []
        ).append(b)

    survivors_by_root: dict[tuple[str, str], list[_ScannedBundle]] = {}
    exact_duplicates: list[dict[str, Any]] = []
    to_remove: list[tuple[_ScannedBundle, str, _ScannedBundle]] = []

    for _key, group in sorted(by_exact.items()):
        ordered = sorted(group, key=_winner_rank)
        winner = ordered[0]
        survivors_by_root.setdefault((winner.agent, winner.root_session_id), []).append(
            winner
        )
        for dup in ordered[1:]:
            exact_duplicates.append(
                {
                    "agent": dup.agent,
                    "root_session_id": dup.root_session_id,
                    "mount_id": dup.mount.mount_id,
                    "relpath": dup.relpath,
                    "path": str(dup.path),
                    "bytes": dup.bundle_bytes,
                    "canonical_tree_sha256": dup.canonical_tree_sha256,
                    "kept_mount_id": winner.mount.mount_id,
                    "kept_relpath": winner.relpath,
                    "kept_path": str(winner.path),
                    "reason": "exact_duplicate",
                }
            )
            to_remove.append((dup, "exact_duplicate", winner))

    # Phase 2: Strict-prefix superseded snapshots for same (agent, root_session_id)
    prefix_superseded: list[dict[str, Any]] = []
    diverged_groups: list[dict[str, Any]] = []

    for (agent, root_sid), group in sorted(survivors_by_root.items()):
        if len(group) <= 1:
            continue
        # Sort largest first so maximal supersets are checked cleanly
        ordered = sorted(
            group,
            key=lambda b: (-b.total_messages, -len(b.session_map), _winner_rank(b)),
        )
        superseded_paths: set[Path] = set()
        for i, cand in enumerate(ordered):
            for sup in ordered[:i]:
                if sup.path in superseded_paths:
                    continue
                if _is_strict_prefix(cand, sup):
                    superseded_paths.add(cand.path)
                    prefix_superseded.append(
                        {
                            "agent": cand.agent,
                            "root_session_id": cand.root_session_id,
                            "mount_id": cand.mount.mount_id,
                            "relpath": cand.relpath,
                            "path": str(cand.path),
                            "bytes": cand.bundle_bytes,
                            "msg_count": cand.total_messages,
                            "superseded_by_mount_id": sup.mount.mount_id,
                            "superseded_by_relpath": sup.relpath,
                            "superseded_by_path": str(sup.path),
                            "superseded_by_msg_count": sup.total_messages,
                            "reason": "prefix_superseded",
                        }
                    )
                    to_remove.append((cand, "prefix_superseded", sup))
                    break

        remaining = [b for b in ordered if b.path not in superseded_paths]
        if len(remaining) > 1:
            diverged_groups.append(
                {
                    "agent": agent,
                    "root_session_id": root_sid,
                    "bundles": [
                        {
                            "mount_id": b.mount.mount_id,
                            "relpath": b.relpath,
                            "path": str(b.path),
                            "msg_count": b.total_messages,
                            "canonical_tree_sha256": b.canonical_tree_sha256,
                        }
                        for b in remaining
                    ],
                }
            )

    removed_paths: list[str] = []
    reclaimed_bytes = 0
    if apply:
        now_ms = int(time.time() * 1000)
        for victim, reason, kept in to_remove:
            if victim.path.is_file():
                victim.path.unlink()
                _prune_empty_parents(victim.path, victim.mount.root_path)
                append_ledger(
                    victim.mount.root_path,
                    {
                        "event": "dedup_removed",
                        "ts": now_ms,
                        "reason": reason,
                        "agent": victim.agent,
                        "root_session_id": victim.root_session_id,
                        "relpath": victim.relpath,
                        "bytes": victim.bundle_bytes,
                        "kept_mount_id": kept.mount.mount_id,
                        "kept_relpath": kept.relpath,
                    },
                )
                removed_paths.append(str(victim.path))
                reclaimed_bytes += victim.bundle_bytes

    return {
        "apply": bool(apply),
        "scanned_bundles": len(scanned),
        "exact_duplicates": exact_duplicates,
        "prefix_superseded": prefix_superseded,
        "diverged_groups": diverged_groups,
        "removed_count": len(removed_paths),
        "removed_paths": removed_paths,
        "reclaimed_bytes": reclaimed_bytes,
    }
