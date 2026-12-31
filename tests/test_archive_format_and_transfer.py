"""Comprehensive unit tests for the core `.sdx` (`sdx/1`) archive engine."""
from __future__ import annotations

import hashlib
import io
import json
import os
import tarfile
import threading
import time
import unicodedata
import zipfile
from pathlib import Path

import orjson
import pytest
import zstandard as zstd

from sessiondex.archive import (
    LEDGER_FILENAME,
    MEDIA_EXTENSIONS,
    SDX_SCHEMA,
    SENTINEL_FILENAME,
    TRANSFER_MANIFEST_SCHEMA,
    TRANSFER_RECEIPT_SCHEMA,
    ArchiveActiveSessionError,
    ArchiveCorruptError,
    ArchiveError,
    ArchiveMount,
    ArchiveOfflineError,
    ArchiveProvider,
    ArchiveRelocatedError,
    ArchiveVerificationError,
    BundleWriteResult,
    CanonicalSessionInput,
    RawEntry,
    append_ledger,
    bundle_relpath,
    clear_frame_cache,
    dedup_archives,
    ensure_archive_root,
    export_batch,
    extract_raw_tree,
    iter_canonical_messages,
    list_bundle_artifacts,
    lookup_relocated,
    make_sdx_uri,
    pack_transfer,
    parse_sdx_uri,
    probe_mount,
    purge_cloud,
    read_bundle_artifact,
    read_canonical_line,
    read_ledger,
    read_manifest,
    read_raw_manifest,
    read_raw_member_entry,
    receive_batch,
    resolve_bundle_path,
    sanitize_id,
    verify_bundle,
    write_bundle,
)
from sessiondex.archive.format import normalize_archive_relpath
from sessiondex.model import MessageRecord, SessionMeta, ToolCall, UsageStats


def _make_msg(
    agent: str,
    session_id: str,
    seq: int,
    *,
    role: str = "assistant",
    text: str = "",
    reasoning: str = "",
    ts_ms: int = 1_767_139_200_000,
    model: str = "claude-opus-4-6",
    cwd: str = "/home/coder/project",
    subagent: bool = False,
    subagent_id: str = "",
    tools: list[ToolCall] | None = None,
    usage: UsageStats | None = None,
) -> MessageRecord:
    return MessageRecord(
        agent=agent,
        session_id=session_id,
        ts_ms=ts_ms + seq * 1000,
        role=role,
        text=text or f"message-{seq}",
        reasoning=reasoning,
        tools=tools or [],
        subagent=subagent,
        subagent_id=subagent_id,
        cwd=cwd,
        model=model,
        usage=usage,
    )


def _make_simple_session(
    agent: str = "claude",
    session_id: str = "sess-root-001",
    n_msgs: int = 4,
    *,
    first_ts: int = 1_767_139_200_000,
    title: str = "Test Session",
    cwd: str = "/home/coder/project",
    subagent: bool = False,
    parent_session_id: str = "",
) -> CanonicalSessionInput:
    msgs = [
        _make_msg(
            agent,
            session_id,
            i,
            role="user" if i % 2 == 0 else "assistant",
            text=f"turn {i} body for {session_id}",
            reasoning=f"thinking step {i}" if i % 2 == 1 else "",
            ts_ms=first_ts,
            cwd=cwd,
            subagent=subagent,
            usage=UsageStats(
                input_tokens=1000 + i * 10,
                fresh_input_tokens=200,
                cache_read_tokens=800 + i * 10,
                output_tokens=150,
                reasoning_tokens=30 if i % 2 == 1 else 0,
                cost_usd=0.0042,
            )
            if i % 2 == 1
            else None,
        )
        for i in range(n_msgs)
    ]
    meta = SessionMeta(
        agent=agent,
        session_id=session_id,
        title=title,
        cwd=cwd,
        first_ts=first_ts,
        last_ts=first_ts + max(0, n_msgs - 1) * 1000,
        subagent=subagent,
        parent_session_id=parent_session_id,
    )
    return CanonicalSessionInput(meta=meta, messages=msgs)


# ---------------------------------------------------------------------------
# 1. Cross-platform naming, NFC normalization, path safety, symlink rejection
# ---------------------------------------------------------------------------


def test_sanitize_id_windows_reserved_and_edge_cases():
    for reserved in (
        "CON",
        "con",
        "PRN",
        "AUX",
        "NUL",
        "COM1",
        "COM9",
        "LPT1",
        "LPT9",
        "con.txt",
        "NUL.sdx",
    ):
        safe = sanitize_id(reserved)
        assert safe.startswith("s_"), f"{reserved} -> {safe}"
        assert safe.isascii()

    # Normal UUID stays intact
    uid = "00918bca-4bd7-4391-aa8b-712a34c910f2"
    assert sanitize_id(uid) == uid

    # Non-ASCII, traversal, trailing dots, empty
    assert sanitize_id("../etc/passwd") == "etc_passwd"
    assert sanitize_id("abc...") == "abc"
    assert sanitize_id("") == "session"
    assert sanitize_id("...") != ""
    assert sanitize_id("...") not in (".", "..")
    zh1 = sanitize_id("中文会话一")
    zh2 = sanitize_id("中文会话二")
    assert zh1.isascii() and zh2.isascii() and zh1 != zh2
    assert len(sanitize_id("x" * 200, max_len=48)) == 48


def test_path_normalization_nfc_and_rejection():
    # NFD -> NFC
    nfd = "dir/cafe\u0301/re\u0301sume\u0301.txt"
    nfc = normalize_archive_relpath(nfd)
    assert nfc == unicodedata.normalize("NFC", "dir/café/résumé.txt")
    assert unicodedata.is_normalized("NFC", nfc)

    # Backslashes normalized to POSIX
    assert normalize_archive_relpath(r"a\b\c.txt") == "a/b/c.txt"

    # Rejections
    for bad in (
        "",
        "/etc/passwd",
        r"\Windows\system32",
        "C:/Users/foo",
        "C:\\Users\\foo",
        "../secret",
        "a/../../secret",
        "a/b\x00c.txt",
        ".",
        "./",
    ):
        with pytest.raises(ValueError):
            normalize_archive_relpath(bad)


def test_bundle_relpath_deterministic_across_machines(tmp_path: Path):
    s_root = _make_simple_session("claude", "root-abc", 3)
    s_sub_a = _make_simple_session(
        "claude", "sub-a", 2, subagent=True, parent_session_id="root-abc"
    )
    s_sub_b = _make_simple_session(
        "claude", "sub-b", 2, subagent=True, parent_session_id="root-abc"
    )

    root1 = tmp_path / "host1"
    root2 = tmp_path / "host2"

    res1 = write_bundle(
        root1,
        "claude",
        [s_root, s_sub_a, s_sub_b],
        [RawEntry(relpath="root.jsonl", data=b"{}\n", category="transcript")],
        source_host="cloud-01",
    )
    # Different subagent ordering and different source_host -> identical canonical_tree_sha256 & relpath!
    res2 = write_bundle(
        root2,
        "claude",
        [s_root, s_sub_b, s_sub_a],
        [RawEntry(relpath="root.jsonl", data=b"{}\n", category="transcript")],
        source_host="macbook-pro",
    )

    assert res1.canonical_tree_sha256 == res2.canonical_tree_sha256
    assert res1.relpath == res2.relpath
    assert res1.relpath == bundle_relpath(
        "claude",
        "root-abc",
        s_root.meta.first_ts,
        res1.manifest["archived_at"],
        res1.canonical_tree_sha256,
    )
    assert res1.relpath.startswith("claude/2025/12/20251231__root-abc__")
    assert res1.relpath.endswith(".sdx")
    # Staging directory must have no leftover .tmp files
    assert list((root1 / ".staging").glob("*.tmp*")) == []


def test_symlinks_never_stored_and_nfc_enforced(tmp_path: Path):
    # Create a real OS symlink on disk plus an explicit symlink_target RawEntry
    real_target = tmp_path / "target.txt"
    real_target.write_text("secret data", encoding="utf-8")
    os_link = tmp_path / "os_link.txt"
    os_link.symlink_to(real_target)

    nfd_name = "sidecar/cafe\u0301/note.txt"
    archive_root = tmp_path / "archive"
    res = write_bundle(
        archive_root,
        "claude",
        [_make_simple_session("claude", "CON", 2, cwd="/tmp/cafe\u0301")],
        [
            RawEntry(relpath=nfd_name, data=b"hello nfc", category="sidecar"),
            RawEntry(relpath="debug/latest", symlink_target="../other.log", category="sidecar"),
            RawEntry(relpath="debug/os_link", src_path=os_link, category="sidecar"),
        ],
    )

    # Windows reserved session ID "CON" guarded with s_ prefix
    assert "__s_CON__" in res.relpath

    # Deep verify passes
    v = verify_bundle(res.path, deep=True)
    assert v["ok"] is True

    # Confirm ZERO symlinks inside ZIP or tar
    with zipfile.ZipFile(res.path, "r") as zf:
        for zi in zf.infolist():
            assert ((zi.external_attr >> 16) & 0o170000) != 0o120000
            assert unicodedata.is_normalized("NFC", zi.filename)
        raw_m = orjson.loads(zf.read("raw/manifest.json"))
        by_rel = {e["relpath"]: e for e in raw_m["entries"]}
        nfc_key = unicodedata.normalize("NFC", nfd_name)
        assert nfc_key in by_rel
        assert by_rel["debug/latest"]["symlink_target"] == "../other.log"
        assert by_rel["debug/latest"]["stored_member"] == ""
        assert by_rel["debug/os_link"]["symlink_target"] == str(real_target)
        assert by_rel["debug/os_link"]["stored_member"] == ""

    # Extract raw tree: real file extracted in NFC, symlinks NOT created
    out_dir = tmp_path / "extracted"
    ext_info = extract_raw_tree(res.path, out_dir)
    assert ext_info["extracted_count"] == 1
    assert (out_dir / unicodedata.normalize("NFC", nfd_name)).read_bytes() == b"hello nfc"
    assert not (out_dir / "debug/latest").exists()
    assert not (out_dir / "debug/os_link").exists()
    assert len(ext_info["symlinks_skipped"]) == 2


def test_malicious_symlink_and_traversal_in_zip_or_tar_rejected(tmp_path: Path):
    # 1. ZIP with a symlink member
    bad_zip = tmp_path / "bad_symlink.sdx"
    with zipfile.ZipFile(bad_zip, "w", compression=zipfile.ZIP_STORED) as zf:
        zi = zipfile.ZipInfo("evil_link")
        zi.external_attr = (0o120777 << 16)
        zf.writestr(zi, "/etc/passwd")
    with pytest.raises(ArchiveCorruptError):
        verify_bundle(bad_zip, deep=False)

    # 2. ZIP with traversal member name
    bad_trav = tmp_path / "bad_trav.sdx"
    with zipfile.ZipFile(bad_trav, "w", compression=zipfile.ZIP_STORED) as zf:
        zf.writestr("../escape.txt", b"boom")
    with pytest.raises(ArchiveCorruptError):
        verify_bundle(bad_trav, deep=False)

    # 3. Tar inside sidecars.tar.zst containing a symlink & traversal path
    archive_root = tmp_path / "arch"
    res = write_bundle(
        archive_root,
        "claude",
        [_make_simple_session()],
        [RawEntry(relpath="ok.txt", data=b"ok", category="sidecar")],
    )
    # Tamper sidecars.tar.zst to inject a tar symlink AND update manifest member sha
    tampered = tmp_path / "tar_symlink.sdx"
    tar_buf = io.BytesIO()
    with tarfile.open(fileobj=tar_buf, mode="w", format=tarfile.PAX_FORMAT) as tf:
        ti = tarfile.TarInfo(name="evil_sym")
        ti.type = tarfile.SYMTYPE
        ti.linkname = "/etc/passwd"
        tf.addfile(ti)
    evil_zst = zstd.ZstdCompressor(level=3, write_checksum=True).compress(tar_buf.getvalue())

    with zipfile.ZipFile(res.path, "r") as src_zf, zipfile.ZipFile(
        tampered, "w", compression=zipfile.ZIP_STORED
    ) as dst_zf:
        man = orjson.loads(src_zf.read("manifest.json"))
        for name in src_zf.namelist():
            if name == "manifest.json":
                continue
            if name == "raw/sidecars.tar.zst":
                dst_zf.writestr(name, evil_zst)
                man["members"][name] = {
                    "sha256": hashlib.sha256(evil_zst).hexdigest(),
                    "bytes": len(evil_zst),
                }
            else:
                dst_zf.writestr(name, src_zf.read(name))
        dst_zf.writestr("manifest.json", orjson.dumps(man))

    with pytest.raises(ArchiveCorruptError):
        verify_bundle(tampered, deep=True)
    with pytest.raises(ArchiveCorruptError):
        extract_raw_tree(tampered, tmp_path / "extract_fail")


# ---------------------------------------------------------------------------
# 2. Multi-frame (>1 MiB) seek accuracy, latency, LRU cache & full raw layers
# ---------------------------------------------------------------------------


def test_multiframe_seek_accuracy_latency_and_all_raw_layers(tmp_path: Path):
    clear_frame_cache()
    archive_root = tmp_path / "archive"

    # Build >2.5 MiB of uncompressed canonical JSONL across 60 messages
    # so default 1024 KiB frame target splits into 3+ frames!
    n_msgs = 60
    msgs: list[MessageRecord] = []
    raw_refs: list[dict] = []
    extra_per: list[dict] = []
    for i in range(n_msgs):
        # Distinct, compressible yet varied payload ~90 KiB per message
        big_output = f"[TOOL_OUT_SEQ_{i:03d}] " + (f"chunk-{i:03d}-abcdef0123456789 " * 3200)
        msgs.append(
            MessageRecord(
                agent="antigravity",
                session_id="ag-root-uuid-1234",
                ts_ms=1_767_139_200_000 + i * 5000,
                role="assistant" if i % 2 else "user",
                text=f"Message #{i} headline: marker_TOKEN_{i:03d}",
                reasoning=f"Deep chain of thought for turn {i}",
                tools=[
                    ToolCall(
                        name="run_command",
                        call_id=f"call_{i}",
                        input_summary=f"pytest -k test_{i}",
                        input={"command": f"pytest -k test_{i}", "idx": i},
                        output=big_output,
                        is_error=(i == 17),
                    )
                ]
                if i % 2
                else [],
                cwd="/home/coder/sessiondex",
                model="gemini-4-neon",
                usage=UsageStats(
                    input_tokens=50000,
                    fresh_input_tokens=4000,
                    cache_read_tokens=46000,
                    output_tokens=1200,
                    reasoning_tokens=400,
                    cost_usd=0.015,
                )
                if i % 2
                else None,
                tool_results=[{"call_id": f"call_{i}", "ok": True}] if i % 2 else [],
            )
        )
        raw_refs.append(
            {
                "member": "raw/transcripts.tar.zst",
                "entry": "brain/transcript_full.jsonl",
                "line": i + 1,
            }
        )
        extra_per.append({"step_index": i})

    sub_sess = _make_simple_session(
        "antigravity",
        "ag-sub-uuid-9999",
        3,
        subagent=True,
        parent_session_id="ag-root-uuid-1234",
    )
    root_sess = CanonicalSessionInput(
        meta=SessionMeta(
            agent="antigravity",
            session_id="ag-root-uuid-1234",
            title="Multi-frame stress test",
            cwd="/home/coder/sessiondex",
            first_ts=msgs[0].ts_ms,
            last_ts=msgs[-1].ts_ms,
        ),
        messages=msgs,
        raw_refs=raw_refs,
        extra_per_msg=extra_per,
    )

    # Create all 4 raw categories (including file-backed native_db & duplicate media dedup!)
    transcript_jsonl = "\n".join(
        json.dumps({"line": i + 1, "raw_marker": f"RAW_{i:03d}"}) for i in range(n_msgs)
    ).encode("utf-8")
    fake_db_path = tmp_path / "conv.db"
    fake_db_bytes = b"SQLite format 3\x00" + (b"\x11\x22\x33\x44" * 4096)
    fake_db_path.write_bytes(fake_db_bytes)
    fake_png = b"\x89PNG\r\n\x1a\n" + os.urandom(4096)

    res = write_bundle(
        archive_root,
        "antigravity",
        [root_sess, sub_sess],
        [
            RawEntry(
                relpath="brain/transcript_full.jsonl",
                data=transcript_jsonl,
                category="transcript",
            ),
            RawEntry(
                relpath="brain/steps/1/output.txt",
                data=b"full step 1 output text",
                category="sidecar",
            ),
            RawEntry(
                relpath="conversations/ag-root-uuid-1234.db",
                src_path=fake_db_path,
                category="native_db",
            ),
            RawEntry(
                relpath="brain/media/shot1.png",
                data=fake_png,
                category="media",
            ),
            # Identical media bytes at second relpath (also auto-routed from default sidecar!)
            RawEntry(
                relpath="brain/logs/media/shot1_dup.png",
                data=fake_png,
            ),
        ],
        excluded_redundant=["brain/.../logs/chunks/*"],
        include_native_db=True,
        restore_spec={"agent": "antigravity", "version": 1},
        frame_target_kb=1024,
    )

    # Verify deep integrity
    verified = verify_bundle(res.path, deep=True)
    assert verified["ok"] is True
    assert verified["session_count"] == 2
    assert res.manifest["raw_summary"]["include_native_db"] is True

    # Confirm multi-frame splitting (>=3 frames)
    with zipfile.ZipFile(res.path, "r") as zf:
        frames = orjson.loads(zf.read("canonical/s/0.frames.json"))
        assert len(frames) >= 3, f"Expected >=3 frames, got {len(frames)}"
        # Media must be ZIP_STORED uncompressed and deduplicated to 1 member
        media_members = [n for n in zf.namelist() if n.startswith("raw/media/")]
        assert len(media_members) == 1
        assert zf.getinfo(media_members[0]).compress_type == zipfile.ZIP_STORED

    # Stream all canonical messages and verify untruncated fidelity + locators
    streamed = list(
        iter_canonical_messages(
            res.path, 0, agent="antigravity", mount_id="m1", relpath=res.relpath
        )
    )
    assert len(streamed) == n_msgs
    assert streamed[17][0].tools[0].is_error is True
    assert len(streamed[17][0].tools[0].output) > 80_000
    assert streamed[17][0].tool_results == [{"call_id": "call_17", "ok": True}]

    # O(1) seek accuracy across first, middle, and last frame (including latency check!)
    probe_indices = [0, n_msgs // 2, n_msgs - 1]
    for idx in probe_indices:
        rec, _raw = streamed[idx]
        loc = rec.locator
        assert loc["kind"] == "sdx"
        assert loc["seq"] == idx
        t0 = time.perf_counter()
        fetched = read_canonical_line(res.path, 0, loc["frame"], loc["line_in_frame"])
        elapsed_ms = (time.perf_counter() - t0) * 1000.0
        assert fetched["seq"] == idx
        assert f"marker_TOKEN_{idx:03d}" in fetched["text"]
        assert fetched["extra"]["step_index"] == idx
        assert elapsed_ms < 50.0  # O(1) frame seek should be a few ms (typically <2 ms)

    # Warm LRU cache hit should be sub-millisecond
    last_loc = streamed[-1][0].locator
    t0 = time.perf_counter()
    for _ in range(20):
        got = read_canonical_line(res.path, 0, last_loc["frame"], last_loc["line_in_frame"])
        assert got["seq"] == n_msgs - 1
    avg_warm_ms = ((time.perf_counter() - t0) * 1000.0) / 20
    assert avg_warm_ms < 5.0

    # Concurrent thread-safety check on LRU cache
    errors: list[Exception] = []

    def _worker(tid: int) -> None:
        try:
            for k in range(n_msgs):
                loc = streamed[(k + tid) % n_msgs][0].locator
                obj = read_canonical_line(res.path, 0, loc["frame"], loc["line_in_frame"])
                assert obj["seq"] == (k + tid) % n_msgs
        except Exception as exc:  # noqa: BLE001
            errors.append(exc)

    threads = [threading.Thread(target=_worker, args=(t,)) for t in range(6)]
    for th in threads:
        th.start()
    for th in threads:
        th.join()
    assert not errors

    # Raw member lookup via raw_ref
    raw_line_18 = read_raw_member_entry(
        res.path, "raw/transcripts.tar.zst", "brain/transcript_full.jsonl", line=18
    )
    assert raw_line_18 == {"line": 18, "raw_marker": "RAW_017"}

    # Artifact listing & reading across all categories
    arts = list_bundle_artifacts(res.path)
    art_keys = {a["key"] for a in arts}
    assert {
        "brain/transcript_full.jsonl",
        "brain/steps/1/output.txt",
        "conversations/ag-root-uuid-1234.db",
        "brain/media/shot1.png",
        "brain/logs/media/shot1_dup.png",
    } == art_keys

    png_bytes, png_mime = read_bundle_artifact(res.path, "brain/media/shot1.png")
    assert png_bytes == fake_png
    assert png_mime == "image/png"

    db_bytes, db_mime = read_bundle_artifact(
        res.path, "conversations/ag-root-uuid-1234.db"
    )
    assert db_bytes == fake_db_bytes
    assert "sqlite" in db_mime

    with pytest.raises(ValueError):
        read_bundle_artifact(res.path, "brain/media/shot1.png", max_bytes=100)

    # Full safe extraction of raw tree
    restore_dir = tmp_path / "restored"
    ext = extract_raw_tree(res.path, restore_dir)
    assert ext["extracted_count"] == 5
    assert ext["restore_spec"] == {"agent": "antigravity", "version": 1}
    assert (restore_dir / "conversations/ag-root-uuid-1234.db").read_bytes() == fake_db_bytes
    assert (restore_dir / "brain/media/shot1.png").read_bytes() == fake_png
    assert (restore_dir / "brain/logs/media/shot1_dup.png").read_bytes() == fake_png
    assert (restore_dir / "brain/steps/1/output.txt").read_bytes() == b"full step 1 output text"


def test_empty_session_bundle_roundtrip(tmp_path: Path):
    empty_sess = CanonicalSessionInput(
        meta=SessionMeta(agent="claude", session_id="empty-001", title="Empty"),
        messages=[],
    )
    res = write_bundle(tmp_path / "arch", "claude", [empty_sess], [])
    assert verify_bundle(res.path, deep=True)["ok"] is True
    assert list(iter_canonical_messages(res.path, 0)) == []


# ---------------------------------------------------------------------------
# 3. Corrupt ZIP & SHA-256 / deep verification tamper detection
# ---------------------------------------------------------------------------


def test_corrupt_zip_and_sha256_tamper_detection(tmp_path: Path):
    # Not a zip at all
    garbage = tmp_path / "garbage.sdx"
    garbage.write_bytes(b"not a zip container at all")
    with pytest.raises(ArchiveCorruptError):
        verify_bundle(garbage)

    # Build a valid bundle
    res = write_bundle(
        tmp_path / "arch",
        "claude",
        [_make_simple_session("claude", "tamper-01", 4)],
        [RawEntry(relpath="raw.jsonl", data=b'{"a":1}\n', category="transcript")],
    )

    # 1. Flip a byte inside the Zstd payload of canonical/s/0.jsonl.zst -> CRC/corrupt error
    flipped = tmp_path / "flipped.sdx"
    raw_bytes = bytearray(res.path.read_bytes())
    zstd_pos = raw_bytes.find(b"\x28\xb5\x2f\xfd")
    assert zstd_pos > 0
    raw_bytes[zstd_pos + 10] ^= 0xFF
    flipped.write_bytes(raw_bytes)
    with pytest.raises((ArchiveCorruptError, ArchiveVerificationError)):
        verify_bundle(flipped, deep=True)

    # 2. Valid ZIP re-pack with modified sidecar/frames bytes but stale manifest SHA-256
    bad_sha = tmp_path / "bad_sha.sdx"
    with zipfile.ZipFile(res.path, "r") as src, zipfile.ZipFile(
        bad_sha, "w", compression=zipfile.ZIP_STORED
    ) as dst:
        for name in src.namelist():
            data = src.read(name)
            if name == "canonical/s/0.frames.json":
                data = data + b" "
            dst.writestr(name, data)
    with pytest.raises(ArchiveVerificationError):
        verify_bundle(bad_sha, deep=False)

    # 3. Extra unlisted stealth file injected into ZIP
    extra_member = tmp_path / "extra_member.sdx"
    with zipfile.ZipFile(res.path, "r") as src, zipfile.ZipFile(
        extra_member, "w", compression=zipfile.ZIP_STORED
    ) as dst:
        for name in src.namelist():
            dst.writestr(name, src.read(name))
        dst.writestr("stealth.txt", b"injected")
    with pytest.raises(ArchiveVerificationError):
        verify_bundle(extra_member, deep=False)

    # 4. Unsupported schema version
    bad_schema = tmp_path / "bad_schema.sdx"
    with zipfile.ZipFile(res.path, "r") as src, zipfile.ZipFile(
        bad_schema, "w", compression=zipfile.ZIP_STORED
    ) as dst:
        for name in src.namelist():
            if name == "manifest.json":
                m = orjson.loads(src.read(name))
                m["schema"] = "sdx/99"
                dst.writestr(name, orjson.dumps(m))
            else:
                dst.writestr(name, src.read(name))
    with pytest.raises(ArchiveVerificationError):
        verify_bundle(bad_schema, deep=False)

    # 5. Corrupt Zstd frame inside canonical stream even if manifest['members'] SHA was recomputed
    bad_zstd = tmp_path / "bad_zstd.sdx"
    with zipfile.ZipFile(res.path, "r") as src, zipfile.ZipFile(
        bad_zstd, "w", compression=zipfile.ZIP_STORED
    ) as dst:
        m = orjson.loads(src.read("manifest.json"))
        for name in src.namelist():
            if name == "manifest.json":
                continue
            data = src.read(name)
            if name == "canonical/s/0.jsonl.zst":
                corrupt = b"\x00" * len(data)
                dst.writestr(name, corrupt)
                m["members"][name] = {
                    "sha256": hashlib.sha256(corrupt).hexdigest(),
                    "bytes": len(corrupt),
                }
            else:
                dst.writestr(name, data)
        dst.writestr("manifest.json", orjson.dumps(m))
    # Shallow check passes member SHA, deep check MUST catch corrupt Zstd frame!
    assert verify_bundle(bad_zstd, deep=False)["ok"] is True
    with pytest.raises(ArchiveCorruptError):
        verify_bundle(bad_zstd, deep=True)


# ---------------------------------------------------------------------------
# 4. Multi-mount offline detection & ArchiveProvider
# ---------------------------------------------------------------------------


def test_mounts_offline_detection_and_archive_provider(tmp_path: Path):
    ssd_dir = tmp_path / "ssd_archive"
    hdd_dir = tmp_path / "cold_hdd_archive"
    missing_dir = tmp_path / "unmounted_usb"

    ssd_mount = ensure_archive_root(ssd_dir, label="local-ssd", mount_id="ssd-01")
    ssd_mount.primary = True
    hdd_mount = ensure_archive_root(
        hdd_dir, label="cold-hdd", removable=True, mount_id="hdd-01"
    )

    # Idempotent ensure_archive_root preserves mount_id
    ssd_again = ensure_archive_root(ssd_dir)
    assert ssd_again.mount_id == "ssd-01"
    assert ssd_again.label == "local-ssd"

    # Missing directory cleanly probes offline
    offline_mount = probe_mount(missing_dir, fallback_id="usb-01", label="usb-cold", removable=True)
    assert offline_mount.online is False
    assert offline_mount.mount_id == "usb-01"

    # Write bundles onto both online mounts
    res_ssd = write_bundle(
        ssd_dir,
        "claude",
        [
            _make_simple_session("claude", "c-root-1", 3, title="SSD Claude"),
            _make_simple_session(
                "claude", "c-sub-1", 2, subagent=True, parent_session_id="c-root-1"
            ),
        ],
        [RawEntry(relpath="notes.md", data=b"# SSD note", category="sidecar")],
    )
    res_hdd = write_bundle(
        hdd_dir,
        "zcode",
        [_make_simple_session("zcode", "z-root-1", 4, title="HDD ZCode")],
        [RawEntry(relpath="artifact.txt", data=b"hdd artifact", category="sidecar")],
    )

    provider = ArchiveProvider([ssd_mount, hdd_mount, offline_mount])
    assert provider.name == "archive"
    assert provider.kind == "sdx"
    assert provider.supports_append is False
    assert provider.has_storage() is True

    discovered = provider.discover()
    assert len(discovered) == 3
    by_sid = {m.session_id: m for m in discovered}
    assert set(by_sid.keys()) == {"c-root-1", "c-sub-1", "z-root-1"}

    # Check Archive attributes & logical sdx:// URIs
    c_meta = by_sid["c-root-1"]
    assert c_meta.file_path == make_sdx_uri("ssd-01", res_ssd.relpath)
    assert parse_sdx_uri(c_meta.file_path) == ("ssd-01", res_ssd.relpath)
    assert getattr(c_meta, "storage") == "archive"
    assert getattr(c_meta, "archive_mount") == "ssd-01"
    assert getattr(c_meta, "archive_relpath") == res_ssd.relpath
    assert getattr(c_meta, "root_session_id") == "c-root-1"
    assert getattr(c_meta, "content_sha256") != ""

    # only_agents filter
    claude_only = ArchiveProvider([ssd_mount, hdd_mount], only_agents=["claude"])
    assert {m.session_id for m in claude_only.discover()} == {"c-root-1", "c-sub-1"}

    # source_fingerprint + scan_source scans ALL sessions in bundle in one pass
    fp = provider.source_fingerprint(c_meta.file_path)
    assert fp[0] == res_ssd.bundle_bytes
    emitted: list[MessageRecord] = []
    wm = provider.scan_source(c_meta.file_path, c_meta, None, emitted.append)
    assert wm["sessions"] == 2
    assert len(emitted) == 5  # 3 root + 2 subagent
    assert {m.session_id for m in emitted} == {"c-root-1", "c-sub-1"}

    # iter_messages, read_raw (direct + seq fallback), read_context_text, artifacts
    z_meta = by_sid["z-root-1"]
    z_msgs = list(provider.iter_messages(z_meta, include_raw=False))
    assert len(z_msgs) == 4
    z_raw_pairs = list(provider.iter_messages(z_meta, include_raw=True))
    assert len(z_raw_pairs) == 4 and isinstance(z_raw_pairs[0][1], dict)

    loc = z_msgs[2].locator
    raw_obj = provider.read_raw(loc)
    assert raw_obj["seq"] == 2
    # seq-only fallback locator
    raw_seq_only = provider.read_raw(
        {
            "kind": "sdx",
            "mount_id": loc["mount_id"],
            "relpath": loc["relpath"],
            "session_idx": loc["session_idx"],
            "seq": 2,
        }
    )
    assert raw_seq_only["seq"] == 2

    ctx = provider.read_context_text(loc)
    assert "turn 2 body for z-root-1" in ctx
    assert len(provider.list_artifacts(z_meta)) == 1
    art_data, _mime = provider.read_artifact(z_meta, "artifact.txt")
    assert art_data == b"hdd artifact"

    # Simulate hot-unplugging the removable cold HDD (remove sentinel file)
    (hdd_dir / SENTINEL_FILENAME).unlink()
    reprobed = probe_mount(hdd_dir, fallback_id="hdd-01", label="cold-hdd", removable=True)
    assert reprobed.online is False

    # Even before re-probing, live sentinel check triggers ArchiveOfflineError!
    with pytest.raises(ArchiveOfflineError) as exc_info:
        list(provider.iter_messages(z_meta))
    err = exc_info.value
    assert err.mount_id == "hdd-01"
    assert err.label == "cold-hdd"
    assert err.relpath == res_hdd.relpath
    assert str(hdd_dir) in err.root_path

    with pytest.raises(ArchiveOfflineError):
        provider.read_raw(loc)
    with pytest.raises(ArchiveOfflineError):
        provider.read_context_text(loc)
    with pytest.raises(ArchiveOfflineError):
        provider.list_artifacts(z_meta)
    with pytest.raises(ArchiveOfflineError):
        provider.read_artifact(z_meta, "artifact.txt")
    with pytest.raises(ArchiveOfflineError):
        resolve_bundle_path("unknown-mount", res_hdd.relpath, {"ssd-01": ssd_mount})


# ---------------------------------------------------------------------------
# 5. Full Cloud -> PC Transfer, Split Tar, Receipt, Purge-Cloud & Relocated Stub
# ---------------------------------------------------------------------------


def test_full_transfer_split_tar_receive_purge_cloud_and_relocated_stub(tmp_path: Path):
    cloud_root = tmp_path / "cloud_archive"
    pc_root = tmp_path / "pc_archive"
    export_dir = tmp_path / "export_chunks"

    ensure_archive_root(cloud_root, label="cloud-dev", mount_id="cloud-01")

    # Create 3 bundles (~40 KiB each) so a small split_gb forces multiple .tar chunks
    b1 = write_bundle(
        cloud_root,
        "claude",
        [
            _make_simple_session("claude", "cloud-sess-aaa111", 4),
            _make_simple_session(
                "claude", "cloud-sub-aaa222", 2, subagent=True, parent_session_id="cloud-sess-aaa111"
            ),
        ],
        [RawEntry(relpath="blob1.bin", data=os.urandom(35_000), category="media")],
    )
    b2 = write_bundle(
        cloud_root,
        "kimi",
        [_make_simple_session("kimi", "cloud-sess-bbb111", 4)],
        [RawEntry(relpath="blob2.bin", data=os.urandom(35_000), category="media")],
    )
    b3 = write_bundle(
        cloud_root,
        "kimi",
        [_make_simple_session("kimi", "cloud-sess-bbb999", 4)],
        [RawEntry(relpath="blob3.bin", data=os.urandom(35_000), category="media")],
    )

    # 1. pack_transfer (also verify agents filter)
    claude_only_pack = pack_transfer(
        cloud_root,
        dest_label="local-pc",
        out_path=tmp_path / "claude_only.manifest.json",
        agents=["claude"],
    )
    assert claude_only_pack["bundle_count"] == 1
    assert claude_only_pack["schema"] == TRANSFER_MANIFEST_SCHEMA

    packed = pack_transfer(cloud_root, dest_label="local-pc")
    assert packed["bundle_count"] == 3
    manifest_path = Path(packed["manifest_path"])
    assert manifest_path.is_file()

    # 2. export_batch with ~60 KiB split threshold -> MUST create >= 2 uncompressed .tar chunks
    split_gb = 60_000 / (1024**3)
    exported = export_batch(cloud_root, manifest_path, export_dir, split_gb=split_gb)
    assert exported["bundle_count"] == 3
    assert exported["chunk_count"] >= 2
    for chunk in exported["chunks"]:
        cp = Path(chunk["path"])
        assert cp.is_file() and cp.suffix == ".tar"
    # Verify manifest.json is embedded inside part001.tar
    with tarfile.open(exported["chunks"][0]["path"], "r:") as tf:
        assert "manifest.json" in tf.getnames()

    # 3. receive_batch from .tar chunks directory
    receipt_path = tmp_path / "batch.receipt.json"
    receipt = receive_batch(
        pc_root,
        manifest_path,
        export_dir,
        receipt_out=receipt_path,
        verifier_host="local-workstation",
    )
    assert receipt["schema"] == TRANSFER_RECEIPT_SCHEMA
    assert receipt["all_verified"] is True
    assert receipt["verified_count"] == 3
    assert receipt["failed_count"] == 0
    assert receipt_path.is_file()
    for rel in (b1.relpath, b2.relpath, b3.relpath):
        assert (pc_root / rel).is_file()
        assert verify_bundle(pc_root / rel, deep=True)["ok"] is True

    # 4. Re-running receive_batch from direct directory of .sdx deduplicates cleanly
    receipt2 = receive_batch(pc_root, manifest_path, cloud_root)
    assert receipt2["all_verified"] is True
    assert all(b["deduplicated"] is True for b in receipt2["bundles"])

    # 5. Tampered receipt MUST be rejected by purge_cloud with ZERO deletions
    tampered_receipt_path = tmp_path / "tampered.receipt.json"
    tampered_doc = orjson.loads(receipt_path.read_bytes())
    tampered_doc["dest_label"] = "evil-host"
    tampered_receipt_path.write_bytes(orjson.dumps(tampered_doc))
    with pytest.raises(ArchiveVerificationError):
        purge_cloud(cloud_root, tampered_receipt_path, manifest_path=manifest_path)
    assert b1.path.is_file() and b2.path.is_file() and b3.path.is_file()

    # Mismatched manifest_path rejected
    with pytest.raises(ArchiveVerificationError):
        purge_cloud(
            cloud_root,
            receipt_path,
            manifest_path=tmp_path / "claude_only.manifest.json",
        )

    # 6. dry_run=True reports what would be reclaimed without deleting anything
    dry = purge_cloud(cloud_root, receipt_path, manifest_path=manifest_path, dry_run=True)
    assert dry["dry_run"] is True
    assert dry["purged_count"] == 3
    assert dry["reclaimed_bytes"] == b1.bundle_bytes + b2.bundle_bytes + b3.bundle_bytes
    assert dry["compact_index_recommended"] is False
    assert b1.path.is_file() and b2.path.is_file() and b3.path.is_file()
    assert read_ledger(cloud_root) == []

    # 7. Real purge_cloud unlinks verified bundles & writes moved_off_host stubs
    purged = purge_cloud(cloud_root, receipt_path, manifest_path=manifest_path, dry_run=False)
    assert purged["purged_count"] == 3
    assert purged["reclaimed_bytes"] == b1.bundle_bytes + b2.bundle_bytes + b3.bundle_bytes
    assert purged["compact_index_recommended"] is True
    assert set(purged["purged_session_ids"]) == {
        "cloud-sess-aaa111",
        "cloud-sub-aaa222",
        "cloud-sess-bbb111",
        "cloud-sess-bbb999",
    }
    assert not b1.path.exists()
    assert not b2.path.exists()
    assert not b3.path.exists()

    # 8. lookup_relocated finds exact root, exact subagent, unambiguous prefix; rejects ambiguous prefix
    stub_root = lookup_relocated([cloud_root], "claude", "cloud-sess-aaa111")
    assert stub_root is not None
    assert stub_root["dest_label"] == "local-pc"
    assert stub_root["agent"] == "claude"
    assert stub_root["session_id"] == "cloud-sess-aaa111"

    stub_sub = lookup_relocated([cloud_root], None, "cloud-sub-aaa222")
    assert stub_sub is not None
    assert stub_sub["dest_label"] == "local-pc"

    # Unambiguous prefix
    stub_pref = lookup_relocated([cloud_root], "kimi", "cloud-sess-bbb9")
    assert stub_pref is not None
    assert stub_pref["session_id"] == "cloud-sess-bbb999"

    # Ambiguous prefix ("cloud-sess-bbb" matches both bbb111 and bbb999)
    assert lookup_relocated([cloud_root], "kimi", "cloud-sess-bbb") is None

    # Wrong agent returns None
    assert lookup_relocated([cloud_root], "zcode", "cloud-sess-aaa111") is None

    # ArchiveRelocatedError carries attributes cleanly
    reloc_err = ArchiveRelocatedError(
        agent=stub_root["agent"],
        session_id=stub_root["session_id"],
        dest_label=stub_root["dest_label"],
        moved_at=stub_root["moved_at"],
        mount_id=stub_root["mount_id"],
    )
    assert reloc_err.dest_label == "local-pc"
    assert "local-pc" in str(reloc_err)


def test_receive_batch_mismatch_and_purge_cloud_local_tamper_guard(tmp_path: Path):
    cloud_root = tmp_path / "cloud"
    pc_root = tmp_path / "pc"
    staging_copy = tmp_path / "transfer_dir"

    ensure_archive_root(cloud_root, label="cloud")
    b_ok = write_bundle(cloud_root, "claude", [_make_simple_session("claude", "ok-1", 2)], [])
    b_bad = write_bundle(cloud_root, "claude", [_make_simple_session("claude", "bad-2", 2)], [])

    packed = pack_transfer(cloud_root, dest_label="pc")
    m_path = Path(packed["manifest_path"])

    # Copy b_ok intact, corrupt b_bad in transit
    (staging_copy / b_ok.relpath).parent.mkdir(parents=True, exist_ok=True)
    (staging_copy / b_ok.relpath).write_bytes(b_ok.path.read_bytes())
    corrupt_bytes = bytearray(b_bad.path.read_bytes())
    corrupt_bytes[-1] ^= 0xAA
    (staging_copy / b_bad.relpath).parent.mkdir(parents=True, exist_ok=True)
    (staging_copy / b_bad.relpath).write_bytes(corrupt_bytes)

    receipt = receive_batch(pc_root, m_path, staging_copy)
    assert receipt["all_verified"] is False
    assert receipt["verified_count"] == 1
    assert receipt["failed_count"] == 1
    by_rel = {b["relpath"]: b for b in receipt["bundles"]}
    assert by_rel[b_ok.relpath]["status"] == "verified"
    assert by_rel[b_bad.relpath]["status"] == "mismatch"
    assert (pc_root / b_ok.relpath).is_file()
    assert not (pc_root / b_bad.relpath).exists()

    # If local cloud file is modified after receipt was issued, purge_cloud MUST abort!
    orig_ok_bytes = b_ok.path.read_bytes()
    b_ok.path.write_bytes(orig_ok_bytes + b"tamper")
    with pytest.raises(ArchiveVerificationError):
        purge_cloud(cloud_root, Path(receipt["receipt_path"]))
    assert b_ok.path.is_file() and b_bad.path.is_file()

    # Restore original b_ok bytes -> purge_cloud deletes ONLY verified b_ok and preserves unverified b_bad!
    b_ok.path.write_bytes(orig_ok_bytes)
    res = purge_cloud(cloud_root, Path(receipt["receipt_path"]))
    assert res["purged_count"] == 1
    assert res["purged_bundles"] == [b_ok.relpath]
    assert res["skipped_unverified"] == [b_bad.relpath]
    assert not b_ok.path.exists()
    assert b_bad.path.is_file()


# ---------------------------------------------------------------------------
# 6. dedup_archives (exact + prefix-superset + diverged branches preserved)
# ---------------------------------------------------------------------------


def test_dedup_archives_exact_prefix_superset_and_diverged_preserved(tmp_path: Path):
    m1_dir = tmp_path / "mount_primary"
    m2_dir = tmp_path / "mount_cold"

    m1 = ensure_archive_root(m1_dir, label="ssd", mount_id="ssd-1")
    m1.primary = True
    m2 = ensure_archive_root(m2_dir, label="hdd", removable=True, mount_id="hdd-2")

    # 1. Exact duplicate across m1 (primary) and m2 (removable)
    exact_sess = _make_simple_session("claude", "dup-exact-1", 4)
    b_exact_m1 = write_bundle(m1_dir, "claude", [exact_sess], [])
    b_exact_m2 = write_bundle(m2_dir, "claude", [exact_sess], [])
    assert b_exact_m1.canonical_tree_sha256 == b_exact_m2.canonical_tree_sha256

    # 2. Strict-prefix snapshot (3 msgs) vs continued superset (6 msgs) for same root_session_id
    base_msgs = [
        _make_msg("zcode", "sess-grow", i, text=f"shared turn {i}") for i in range(3)
    ]
    cont_msgs = list(base_msgs) + [
        _make_msg("zcode", "sess-grow", i, text=f"continued turn {i}") for i in range(3, 6)
    ]
    # 3. Diverged branch (shares first 2 msgs, diverges at msg 2!)
    div_msgs = list(base_msgs[:2]) + [
        _make_msg("zcode", "sess-grow", 2, text="DIVERGED branch turn 2"),
        _make_msg("zcode", "sess-grow", 3, text="DIVERGED branch turn 3"),
    ]

    meta_grow = SessionMeta(
        agent="zcode", session_id="sess-grow", first_ts=1_767_139_200_000
    )
    b_prefix = write_bundle(
        m2_dir, "zcode", [CanonicalSessionInput(meta=meta_grow, messages=base_msgs)], []
    )
    b_superset = write_bundle(
        m1_dir, "zcode", [CanonicalSessionInput(meta=meta_grow, messages=cont_msgs)], []
    )
    b_diverged = write_bundle(
        m2_dir, "zcode", [CanonicalSessionInput(meta=meta_grow, messages=div_msgs)], []
    )

    # Dry run (apply=False) detects exact dup, prefix superseded, and diverged group without deleting!
    dry = dedup_archives([m1, m2], apply=False)
    assert dry["apply"] is False
    assert dry["scanned_bundles"] == 5
    assert len(dry["exact_duplicates"]) == 1
    assert dry["exact_duplicates"][0]["path"] == str(b_exact_m2.path)
    assert dry["exact_duplicates"][0]["kept_path"] == str(b_exact_m1.path)
    assert len(dry["prefix_superseded"]) == 1
    assert dry["prefix_superseded"][0]["path"] == str(b_prefix.path)
    assert dry["prefix_superseded"][0]["superseded_by_path"] == str(b_superset.path)
    assert len(dry["diverged_groups"]) == 1
    div_paths = {b["path"] for b in dry["diverged_groups"][0]["bundles"]}
    assert div_paths == {str(b_superset.path), str(b_diverged.path)}
    assert dry["removed_count"] == 0
    assert b_exact_m2.path.is_file() and b_prefix.path.is_file()

    # Apply (apply=True) deletes exact dup + prefix superseded, preserves primary + superset + diverged!
    applied = dedup_archives([m1, m2], apply=True)
    assert applied["apply"] is True
    assert applied["removed_count"] == 2
    assert set(applied["removed_paths"]) == {str(b_exact_m2.path), str(b_prefix.path)}
    assert applied["reclaimed_bytes"] == b_exact_m2.bundle_bytes + b_prefix.bundle_bytes

    assert b_exact_m1.path.is_file()
    assert not b_exact_m2.path.exists()
    assert b_superset.path.is_file()
    assert not b_prefix.path.exists()
    assert b_diverged.path.is_file()  # Diverged branch MUST survive!

    # Ledger on m2 recorded dedup_removed events
    ledger_m2 = read_ledger(m2_dir)
    assert sum(1 for e in ledger_m2 if e.get("event") == "dedup_removed") == 2


def test_lru_cache_eviction_and_ledger_resilience(tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    import sessiondex.archive.format as fmt

    clear_frame_cache()
    # Tight 400 KiB cache bound to exercise real LRU eviction across frames
    monkeypatch.setattr(fmt, "_FRAME_CACHE_MAX_BYTES", 400 * 1024)

    n_msgs = 40
    msgs = [
        _make_msg(
            "claude",
            "lru-sess",
            i,
            text=f"seq={i:03d} " + ("payload-" * 3500),  # ~28 KiB per msg
        )
        for i in range(n_msgs)
    ]
    res = write_bundle(
        tmp_path / "arch",
        "claude",
        [CanonicalSessionInput(meta=SessionMeta(agent="claude", session_id="lru-sess"), messages=msgs)],
        [],
        frame_target_kb=128,  # ~9 frames of ~140 KiB each
    )
    streamed = list(iter_canonical_messages(res.path, 0))
    frames_seen = sorted({rec.locator["frame"] for rec, _ in streamed})
    assert len(frames_seen) >= 5

    # Read from every frame; cache byte footprint must never exceed cap
    for rec, _ in streamed:
        loc = rec.locator
        obj = read_canonical_line(res.path, 0, loc["frame"], loc["line_in_frame"])
        assert obj["seq"] == loc["seq"]
        assert fmt._frame_cache_bytes <= fmt._FRAME_CACHE_MAX_BYTES

    # Ledger: append valid events + inject truncated trailing line -> read_ledger stays resilient
    arch = tmp_path / "ledger_arch"
    ensure_archive_root(arch, label="cloud")
    append_ledger(
        arch,
        {
            "event": "moved_off_host",
            "moved_at": 1_700_000_000_000,
            "agent": "claude",
            "session_ids": ["sess-reloc-1"],
            "dest_label": "old-pc",
            "mount_id": "m-old",
        },
    )
    append_ledger(
        arch,
        {
            "event": "moved_off_host",
            "moved_at": 1_760_000_000_000,
            "agent": "claude",
            "session_ids": ["sess-reloc-1"],
            "dest_label": "new-pc",
            "mount_id": "m-new",
        },
    )
    # Simulate mid-write crash leaving a partial JSON line
    with open(arch / LEDGER_FILENAME, "ab") as fh:
        fh.write(b'{"event":"moved_off_host","truncated":')

    events = read_ledger(arch)
    assert len(events) == 2
    latest = lookup_relocated([arch], "claude", "sess-reloc-1")
    assert latest is not None
    assert latest["dest_label"] == "new-pc"
    assert latest["mount_id"] == "m-new"

    # pack_transfer include_already_transferred flag
    b = write_bundle(arch, "claude", [_make_simple_session("claude", "xfer-1", 2)], [])
    append_ledger(
        arch,
        {
            "event": "transferred",
            "dest_label": "pc-a",
            "relpath": b.relpath,
            "bundle_sha256": b.bundle_sha256,
        },
    )
    p_skip = pack_transfer(arch, dest_label="pc-a", include_already_transferred=False)
    assert p_skip["bundle_count"] == 0
    p_inc = pack_transfer(arch, dest_label="pc-a", include_already_transferred=True)
    assert p_inc["bundle_count"] == 1

