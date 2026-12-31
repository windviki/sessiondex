"""Comprehensive synthetic & sandbox tests for all 8 agent lossless collectors,
active-session guards, safe source purgers, cache advisor/cleaner, and native restorers.

STRICT SAFETY: Every test operates exclusively inside ``tmp_path`` with explicit
``Config`` paths and ``SESSIONDEX_FAKE_HOME`` isolation — real user agent directories
are never touched.
"""
from __future__ import annotations

import hashlib
import http.server
import json
import os
import sqlite3
import stat
import subprocess
import sys
import threading
import time
from pathlib import Path
from typing import Any

import orjson
import pytest
import zstandard

from sessiondex.archive.collectors import (
    AntigravityArchiver,
    ArchiveOptions,
    ClaudeArchiver,
    CopilotArchiver,
    DshArchiver,
    KimiArchiver,
    OpencodeArchiver,
    QoderArchiver,
    ZcodeArchiver,
    clean_caches,
    plan_archive,
    purge_sources_for_batch,
    restore_session,
    run_archive,
    scan_caches,
)
from sessiondex.archive.errors import ArchiveActiveSessionError, ArchiveError
from sessiondex.archive.format import (
    iter_canonical_messages,
    read_manifest,
    read_raw_manifest,
    verify_bundle,
)
from sessiondex.archive.mounts import read_ledger
from sessiondex.config import Config

OLD_TS_MS = 1700000000000  # 2023-11-14 (safely old)
OLD_MTIME = 1700000000.0


# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------


def _make_cfg(tmp_path: Path, *, zcode_real_layout: bool = False, agy_cli_root: bool = False) -> Config:
    root = tmp_path / "agents"
    zcode_db = (
        root / "zcode" / "cli" / "db" / "db.sqlite"
        if zcode_real_layout
        else root / "zcode" / "db.sqlite"
    )
    agy_root = (
        tmp_path / ".gemini" / "antigravity-cli"
        if agy_cli_root
        else root / "antigravity"
    )
    return Config(
        index_path=tmp_path / "index" / "index.sqlite",
        cache_dir=tmp_path / "cache",
        host="127.0.0.1",
        port=0,
        token=None,
        scan_interval=0,
        providers={
            "claude": root / "claude",
            "zcode": zcode_db,
            "kimi": root / "kimi",
            "dsh": root / "dsh",
            "qoder": root / "qoder",
            "opencode": root / "opencode" / "opencode.db",
            "antigravity": agy_root,
            "copilot": root / "copilot",
        },
    )


def _age_tree(path: Path, mtime: float = OLD_MTIME) -> None:
    """Set old mtime on all files under *path* so grace checks pass cleanly."""
    if path.is_file():
        os.utime(path, (mtime, mtime))
        return
    if not path.is_dir():
        return
    for p in path.rglob("*"):
        if p.is_file() and not p.is_symlink():
            try:
                os.utime(p, (mtime, mtime))
            except OSError:
                pass


def _write_jsonl(path: Path, rows: list[dict[str, Any]]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    with open(path, "wb") as fh:
        for r in rows:
            fh.write(orjson.dumps(r) + b"\n")


def _spawn_flock_holder(lock_file: Path) -> subprocess.Popen[str]:
    """Spawn a helper subprocess that holds an exclusive POSIX flock on *lock_file*."""
    code = (
        "import fcntl, sys, time\n"
        "fh = open(sys.argv[1], 'a+b')\n"
        "fcntl.flock(fh.fileno(), fcntl.LOCK_EX)\n"
        "print('LOCKED', flush=True)\n"
        "sys.stdin.read()\n"
    )
    proc = subprocess.Popen(
        [sys.executable, "-c", code, str(lock_file)],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    line = proc.stdout.readline().strip() if proc.stdout else ""
    assert line == "LOCKED", f"flock helper failed: {proc.stderr.read() if proc.stderr else ''}"
    return proc


def _spawn_fd_holder(target_file: Path) -> subprocess.Popen[str]:
    """Spawn a helper subprocess holding an open file descriptor on *target_file*."""
    code = (
        "import sys\n"
        "fh = open(sys.argv[1], 'rb')\n"
        "print('OPENED', flush=True)\n"
        "sys.stdin.read()\n"
    )
    proc = subprocess.Popen(
        [sys.executable, "-c", code, str(target_file)],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
    )
    line = proc.stdout.readline().strip() if proc.stdout else ""
    assert line == "OPENED", f"fd helper failed: {proc.stderr.read() if proc.stderr else ''}"
    return proc


def _stop_proc(proc: subprocess.Popen[str]) -> None:
    try:
        if proc.stdin:
            proc.stdin.close()
        proc.wait(timeout=5)
    except Exception:
        proc.kill()
        proc.wait(timeout=5)


@pytest.fixture(autouse=True)
def _isolate_env(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    """Guarantee zero access to real user home or Language Server env vars."""
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(tmp_path / "fakehome"))
    monkeypatch.delenv("ANTIGRAVITY_LS_ADDRESS", raising=False)
    monkeypatch.delenv("ANTIGRAVITY_LS_CSRF_TOKEN", raising=False)
    monkeypatch.delenv("SESSIONDEX_PROVIDERS_DIR", raising=False)


# ---------------------------------------------------------------------------
# 1. Claude Code Tests
# ---------------------------------------------------------------------------


def test_claude_archive_purge_memory_protection_orphan_subagents_and_restore(tmp_path: Path) -> None:
    cfg = _make_cfg(tmp_path)
    croot = cfg.providers["claude"]
    proj = croot / "projects" / "-home-user-proj"
    sid = "claude-main-1111"
    orphan_sid = "claude-orphan-2222"

    # Main session + sidecars + protected project memory/aliases + shared paste-cache
    _write_jsonl(
        proj / f"{sid}.jsonl",
        [
            {"type": "custom-title", "customTitle": "Claude Refactor"},
            {
                "type": "user",
                "uuid": "u1",
                "sessionId": sid,
                "timestamp": "2023-11-14T10:00:00Z",
                "cwd": "/home/user/proj",
                "message": {"role": "user", "content": "Refactor parser"},
            },
            {
                "type": "assistant",
                "uuid": "a1",
                "parentUuid": "u1",
                "sessionId": sid,
                "timestamp": "2023-11-14T10:00:05Z",
                "cwd": "/home/user/proj",
                "message": {
                    "id": "msg_c1",
                    "role": "assistant",
                    "model": "claude-opus-4-6",
                    "usage": {"input_tokens": 100, "cache_read_input_tokens": 500, "output_tokens": 50},
                    "content": [
                        {"type": "thinking", "thinking": "Inspect parser"},
                        {"type": "text", "text": "Checking parser"},
                        {"type": "tool_use", "id": "tu1", "name": "Read", "input": {"file_path": "a.py"}},
                    ],
                },
            },
            {
                "type": "user",
                "uuid": "u2",
                "sessionId": sid,
                "timestamp": "2023-11-14T10:00:06Z",
                "cwd": "/home/user/proj",
                "toolUseResult": {"structuredPatch": "@@ -1 +1 @@"},
                "message": {
                    "role": "user",
                    "content": [{"type": "tool_result", "tool_use_id": "tu1", "content": "print(1)"}],
                },
            },
        ],
    )
    (proj / f"{sid}.cast").write_text("asciicast v2\n", encoding="utf-8")
    _write_jsonl(
        proj / sid / "subagents" / "agent-sub1.jsonl",
        [
            {
                "type": "assistant",
                "sessionId": sid,
                "isSidechain": True,
                "timestamp": "2023-11-14T10:00:03Z",
                "cwd": "/home/user/proj",
                "message": {"role": "assistant", "content": [{"type": "text", "text": "subagent done"}]},
            }
        ],
    )
    (proj / sid / "tool-results" / "out.txt").parent.mkdir(parents=True, exist_ok=True)
    (proj / sid / "tool-results" / "out.txt").write_text("big result", encoding="utf-8")
    (proj / sid / "session-memory" / "summary.md").parent.mkdir(parents=True, exist_ok=True)
    (proj / sid / "session-memory" / "summary.md").write_text("session summary", encoding="utf-8")
    for folder in ("file-history", "tasks", "session-env"):
        d = croot / folder / sid
        d.mkdir(parents=True, exist_ok=True)
        (d / "item.txt").write_text(f"{folder} data", encoding="utf-8")
    img_dir = croot / "image-cache" / sid
    img_dir.mkdir(parents=True, exist_ok=True)
    (img_dir / "shot.png").write_bytes(b"\x89PNG\r\n\x1a\nfake-png")
    (croot / "debug").mkdir(parents=True, exist_ok=True)
    (croot / "debug" / f"{sid}.txt").write_text("debug trace", encoding="utf-8")

    # Protected project-level memory, .session-aliases, shared paste-cache, legacy sessions-index.json
    (proj / "memory").mkdir(parents=True, exist_ok=True)
    (proj / "memory" / "MEMORY.md").write_text("KEEP THIS MEMORY!", encoding="utf-8")
    (proj / ".session-aliases").write_text("/home/user/other\n", encoding="utf-8")
    (proj / "sessions-index.json").write_text(
        json.dumps({"entries": [{"sessionId": sid}, {"sessionId": "other-live"}]}),
        encoding="utf-8",
    )
    (croot / "paste-cache").mkdir(parents=True, exist_ok=True)
    (croot / "paste-cache" / "abc123def456.txt").write_text("shared pasted text", encoding="utf-8")
    _write_jsonl(
        croot / "history.jsonl",
        [
            {
                "display": "Refactor parser",
                "sessionId": sid,
                "pastedContents": {"1": {"contentHash": "abc123def456"}},
            },
            {"display": "Keep other history", "sessionId": "other-live"},
        ],
    )

    # Orphan subagents/ directory (main .jsonl deleted by Claude cleanup bug!)
    _write_jsonl(
        proj / orphan_sid / "subagents" / "agent-orphan.jsonl",
        [
            {
                "type": "assistant",
                "sessionId": orphan_sid,
                "isSidechain": True,
                "timestamp": "2023-11-10T09:00:00Z",
                "cwd": "/home/user/proj",
                "message": {"role": "assistant", "content": [{"type": "text", "text": "orphan output"}]},
            }
        ],
    )
    _age_tree(croot)

    # Active PID guard test: put live PID in sessions/<pid>.json for sid
    (croot / "sessions").mkdir(parents=True, exist_ok=True)
    lock_json = croot / "sessions" / f"{os.getpid()}.json"
    lock_json.write_text(json.dumps({"pid": os.getpid(), "sessionId": sid}), encoding="utf-8")

    plan_locked = plan_archive(cfg, agents=["claude"])
    assert [i.root_session_id for i in plan_locked.skipped_active] == [sid]
    assert [i.root_session_id for i in plan_locked.items] == [orphan_sid]
    assert plan_locked.items[0].orphan_subagent is True

    # Remove live lock -> both sessions eligible
    lock_json.unlink()
    plan = plan_archive(cfg, agents=["claude"], cwd_glob="/home/user/*")
    assert {i.root_session_id for i in plan.items} == {sid, orphan_sid}

    archive_root = tmp_path / "archive"
    res = run_archive(cfg, plan, archive_root=archive_root, purge_source=True)
    assert res["archived_count"] == 2
    assert res["purged_count"] == 2
    assert not res["failed"]

    # Verify purge removed main, orphan subagents, sidecars, updated legacy index & history.jsonl
    assert not (proj / f"{sid}.jsonl").exists()
    assert not (proj / sid).exists()
    assert not (proj / orphan_sid).exists()
    assert not (croot / "file-history" / sid).exists()
    assert not (croot / "debug" / f"{sid}.txt").exists()
    # CRITICAL PROTECTIONS: memory/, .session-aliases, shared paste-cache/ MUST survive!
    assert (proj / "memory" / "MEMORY.md").read_text(encoding="utf-8") == "KEEP THIS MEMORY!"
    assert (proj / ".session-aliases").is_file()
    assert (croot / "paste-cache" / "abc123def456.txt").is_file()
    # Legacy sessions-index.json and history.jsonl kept other-live
    legacy = json.loads((proj / "sessions-index.json").read_text(encoding="utf-8"))
    assert [e["sessionId"] for e in legacy["entries"]] == ["other-live"]
    hist_lines = [orjson.loads(l) for l in (croot / "history.jsonl").read_bytes().splitlines()]
    assert [h["sessionId"] for h in hist_lines] == ["other-live"]

    # Verify bundle contents & restore to fresh directory
    main_rec = next(r for r in res["archived"] if r["root_session_id"] == sid)
    bundle = Path(main_rec["path"])
    verify_bundle(bundle, deep=True)
    raw_manifest = read_raw_manifest(bundle)
    rels = {e["relpath"] for e in raw_manifest["entries"]}
    assert f"projects/-home-user-proj/{sid}.jsonl" in rels
    assert f"projects/-home-user-proj/{sid}/session-memory/summary.md" in rels
    assert "paste-cache/abc123def456.txt" in rels
    assert f"image-cache/{sid}/shot.png" in rels
    assert not any("/memory/" in r or r.endswith("/MEMORY.md") for r in rels)

    restored_root = tmp_path / "restored-claude"
    rres = restore_session(cfg, bundle, target_root=restored_root)
    assert (restored_root / "projects" / "-home-user-proj" / f"{sid}.jsonl").is_file()
    assert (restored_root / "projects" / "-home-user-proj" / sid / "session-memory" / "summary.md").is_file()
    assert (restored_root / "file-history" / sid / "item.txt").is_file()
    assert (restored_root / "history.jsonl").is_file()
    assert rres["agent"] == "claude"

    # Conflict guard: restore without force refuses to overwrite existing files
    with pytest.raises(ArchiveError):
        restore_session(cfg, bundle, target_root=restored_root, force=False)
    restore_session(cfg, bundle, target_root=restored_root, force=True)


# ---------------------------------------------------------------------------
# 2. Qoder Cross-Worktree & 6 Leak Locations Tests
# ---------------------------------------------------------------------------


def test_qoder_cross_worktree_guards_purge_and_restore(tmp_path: Path) -> None:
    cfg = _make_cfg(tmp_path)
    qroot = cfg.providers["qoder"]
    sid = "qoder-wt-3333"
    main_proj = qroot / "projects" / "-home-user-repo"
    wt_proj = qroot / "projects" / "-home-user-repo--qoder-worktrees-feat"

    _write_jsonl(
        main_proj / f"{sid}.jsonl",
        [
            {"type": "workspace-directories", "sessionId": sid, "directories": ["/home/user/repo"]},
            {
                "type": "user",
                "sessionId": sid,
                "timestamp": "2023-11-14T08:00:00Z",
                "cwd": "/home/user/repo",
                "message": {"role": "user", "content": "Add feature"},
            },
        ],
    )
    # Cross-worktree subagents + state.json + compression-v2
    _write_jsonl(
        wt_proj / sid / "subagents" / "agent-Explore-1.jsonl",
        [
            {
                "type": "assistant",
                "sessionId": sid,
                "isSidechain": True,
                "timestamp": "2023-11-14T08:01:00Z",
                "cwd": "/home/user/repo",
                "message": {"role": "assistant", "content": [{"type": "text", "text": "explored"}]},
            }
        ],
    )
    (main_proj / sid).mkdir(parents=True, exist_ok=True)
    (main_proj / sid / "state.json").write_text(json.dumps({"sessionId": sid}), encoding="utf-8")
    (main_proj / sid / "compression-v2").mkdir(parents=True, exist_ok=True)
    (main_proj / sid / "compression-v2" / "state.json").write_text("{}", encoding="utf-8")

    # All 6 leak locations
    for folder in ("file-history", "tasks", "session-env"):
        d = qroot / folder / sid
        d.mkdir(parents=True, exist_ok=True)
        (d / "data.json").write_text("{}", encoding="utf-8")
    tproj = qroot / "tmp" / "-home-user-repo"
    (tproj / "logs").mkdir(parents=True, exist_ok=True)
    (tproj / "logs" / f"session-{sid}.jsonl").write_text("{}\n", encoding="utf-8")
    (tproj / "tool-outputs" / f"session-{sid}").mkdir(parents=True, exist_ok=True)
    (tproj / "tool-outputs" / f"session-{sid}" / "out.txt").write_text("big", encoding="utf-8")
    (tproj / sid).mkdir(parents=True, exist_ok=True)
    (tproj / sid / "scratch.txt").write_text("tmp", encoding="utf-8")
    (tproj / "logs.json").write_text(
        json.dumps([{"sessionId": sid, "prompt": "Add feature"}, {"sessionId": "keep-other", "prompt": "keep"}]),
        encoding="utf-8",
    )
    _age_tree(qroot)

    # Guard test: active-runs marker
    ar = qroot / "tmp" / "telemetry" / "active-runs"
    ar.mkdir(parents=True, exist_ok=True)
    ar_file = ar / f"{sid}.json"
    ar_file.write_text(json.dumps({"sessionId": sid, "pid": os.getpid()}), encoding="utf-8")
    assert len(plan_archive(cfg, agents=["qoder"]).skipped_active) == 1
    ar_file.unlink()

    # Guard test: tasks/<id>/.lock with live PID
    tlock = qroot / "tasks" / sid / ".lock"
    tlock.write_text(str(os.getpid()), encoding="utf-8")
    assert len(plan_archive(cfg, agents=["qoder"]).skipped_active) == 1
    tlock.unlink()

    # Archive + purge all 6 leak locations
    plan = plan_archive(cfg, agents=["qoder"])
    assert len(plan.items) == 1
    archive_root = tmp_path / "archive"
    res = run_archive(cfg, plan, archive_root=archive_root, purge_source=True)
    assert res["purged_count"] == 1

    # Verify ALL 6 leak locations cleaned across BOTH worktrees!
    assert not (main_proj / f"{sid}.jsonl").exists()
    assert not (main_proj / sid).exists()
    assert not (wt_proj / sid).exists()
    assert not (qroot / "file-history" / sid).exists()
    assert not (qroot / "tasks" / sid).exists()
    assert not (qroot / "session-env" / sid).exists()
    assert not (tproj / "logs" / f"session-{sid}.jsonl").exists()
    assert not (tproj / "tool-outputs" / f"session-{sid}").exists()
    assert not (tproj / sid).exists()
    remaining_logs = json.loads((tproj / "logs.json").read_text(encoding="utf-8"))
    assert [r["sessionId"] for r in remaining_logs] == ["keep-other"]

    # Verify canonical merged both main + cross-worktree subagent!
    bundle = Path(res["archived"][0]["path"])
    msgs = [m for m, _ in iter_canonical_messages(bundle, 0)]
    assert len(msgs) == 2
    assert any("explored" in m.text for m in msgs)

    # Restore & verify cross-worktree files + logs.json restored
    rroot = tmp_path / "restored-qoder"
    restore_session(cfg, bundle, target_root=rroot)
    assert (rroot / "projects" / "-home-user-repo" / f"{sid}.jsonl").is_file()
    assert (rroot / "projects" / "-home-user-repo--qoder-worktrees-feat" / sid / "subagents" / "agent-Explore-1.jsonl").is_file()
    assert (rroot / "tmp" / "-home-user-repo" / "logs.json").is_file()


# ---------------------------------------------------------------------------
# 3. Kimi Code Tests
# ---------------------------------------------------------------------------


def test_kimi_archive_server_events_toggle_locks_purge_and_restore(tmp_path: Path) -> None:
    cfg = _make_cfg(tmp_path)
    kroot = cfg.providers["kimi"]
    sid = "session_44444444-aaaa-4bbb-8ccc-000000000004"
    wd_key = "wd_demo_1234"
    sdir = kroot / "sessions" / wd_key / sid
    sdir.mkdir(parents=True, exist_ok=True)

    (sdir / "state.json").write_text(
        json.dumps(
            {
                "id": sid,
                "cwd": "/home/user/kimi-proj",
                "title": "Kimi Demo",
                "archived": True,
                "createdAt": OLD_TS_MS,
                "updatedAt": OLD_TS_MS + 5000,
                "agents": {"main": {"homedir": str(kroot)}},
            }
        ),
        encoding="utf-8",
    )
    _write_jsonl(
        sdir / "agents" / "main" / "wire.jsonl",
        [
            {
                "type": "agent.message.appended",
                "agentId": "main",
                "time": OLD_TS_MS + 1000,
                "message": {
                    "createdAt": OLD_TS_MS + 1000,
                    "message": {
                        "role": "user",
                        "content": [{"type": "text", "text": "Analyze f_11223344-aaaa-bbbb"}],
                    },
                },
            },
            {
                "type": "agent.message.appended",
                "agentId": "main",
                "time": OLD_TS_MS + 2000,
                "message": {
                    "createdAt": OLD_TS_MS + 2000,
                    "message": {
                        "role": "assistant",
                        "content": [{"type": "text", "text": "Done"}],
                    },
                },
            },
            {
                "type": "usage.record",
                "agentId": "main",
                "model": "kimi-code/k3.1-pro",
                "usage": {
                    "inputOther": 1200,
                    "inputCacheRead": 8000,
                    "inputCacheCreation": 300,
                    "output": 250,
                },
            },
        ],
    )
    # Redundant presence/ & image-fit-cache/ (must be excluded!)
    (sdir / "presence").mkdir()
    (sdir / "presence" / "live.json").write_text("{}", encoding="utf-8")
    (sdir / "image-fit-cache").mkdir()
    (sdir / "image-fit-cache" / "thumb.png").write_bytes(b"\x89PNGfake")
    # Essential sidecar + global upload + server events + SQLite index + search-index cache
    (sdir / "file-history").mkdir()
    (sdir / "file-history" / "abc@v1").write_text("old version", encoding="utf-8")
    (kroot / "files").mkdir(parents=True, exist_ok=True)
    (kroot / "files" / "f_11223344-aaaa-bbbb").write_text("uploaded doc", encoding="utf-8")
    (kroot / "server" / "events").mkdir(parents=True, exist_ok=True)
    (kroot / "server" / "events" / f"{sid}.jsonl").write_text('{"sse":1}\n', encoding="utf-8")
    _write_jsonl(kroot / "session_index.jsonl", [{"sessionId": sid, "title": "Kimi Demo"}])
    (kroot / "file-history").mkdir(parents=True, exist_ok=True)
    (kroot / "file-history" / wd_key).write_text(
        json.dumps({"sessions": [{"id": sid, "touchedAt": OLD_TS_MS}, {"id": "other", "touchedAt": OLD_TS_MS}]}),
        encoding="utf-8",
    )
    db_path = kroot / "database" / "session-index-v5.sqlite"
    db_path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(db_path)
    conn.execute("CREATE TABLE session_summary (id TEXT PRIMARY KEY, archived INTEGER, title TEXT)")
    conn.execute("INSERT INTO session_summary VALUES (?, 1, 'Kimi Demo')", (sid,))
    conn.execute("INSERT INTO session_summary VALUES ('other', 0, 'Other')")
    conn.commit()
    conn.close()
    (kroot / "search-index").mkdir(parents=True, exist_ok=True)
    (kroot / "search-index" / "db.wal").write_bytes(b"x" * 2048)
    _age_tree(kroot)

    # Lock guard: session lock with live PID
    slock = kroot / "locks" / "sessions" / f"{sid}.lock"
    slock.parent.mkdir(parents=True, exist_ok=True)
    slock.write_text(json.dumps({"pid": os.getpid(), "hostname": ""}), encoding="utf-8")
    assert len(plan_archive(cfg, agents=["kimi"]).skipped_active) == 1
    slock.unlink()

    # Lock guard: search-index/db.lock with live PID
    silock = kroot / "search-index" / "db.lock"
    silock.write_text(json.dumps({"pid": os.getpid()}), encoding="utf-8")
    assert len(plan_archive(cfg, agents=["kimi"]).skipped_active) == 1
    # Cache cleaner also skips locked search-index!
    cc_locked = clean_caches(cfg, agents=["kimi"], dry_run=False)
    assert len(cc_locked["skipped"]) == 1
    assert (kroot / "search-index").is_dir()
    silock.unlink()

    # Default include_kimi_server_events=False -> excludes server/events from bundle!
    plan = plan_archive(cfg, agents=["kimi"], native_archived_only=True)
    assert len(plan.items) == 1
    assert any(a.id == "kimi/search-index" for a in plan.cache_advisories)

    archive_root = tmp_path / "archive-no-sev"
    res = run_archive(cfg, plan, archive_root=archive_root, purge_source=False)
    bundle = Path(res["archived"][0]["path"])
    raw_rels = {e["relpath"] for e in read_raw_manifest(bundle)["entries"]}
    assert f"server/events/{sid}.jsonl" not in raw_rels
    assert not any("presence/" in r or "image-fit-cache/" in r for r in raw_rels)
    assert "files/f_11223344-aaaa-bbbb" in raw_rels
    # Verify Kimi inputOther/inputCacheRead/inputCacheCreation tokens preserved!
    m0 = read_manifest(bundle)
    assert m0["sessions"][0]["usage"]["input_tokens"] == 1200 + 300 + 8000
    assert m0["sessions"][0]["usage"]["cache_read_tokens"] == 8000

    # With include_kimi_server_events=True -> includes server/events AND purges everything cleanly!
    opts_sev = ArchiveOptions(include_kimi_server_events=True)
    plan2 = plan_archive(cfg, agents=["kimi"], options=opts_sev)
    archive_root2 = tmp_path / "archive-with-sev"
    res2 = run_archive(cfg, plan2, archive_root=archive_root2, purge_source=True, options=opts_sev)
    bundle2 = Path(res2["archived"][0]["path"])
    raw_rels2 = {e["relpath"] for e in read_raw_manifest(bundle2)["entries"]}
    assert f"server/events/{sid}.jsonl" in raw_rels2

    # Verify purge effects
    assert not sdir.exists()
    assert not (kroot / "server" / "events" / f"{sid}.jsonl").exists()
    assert (kroot / "files" / "f_11223344-aaaa-bbbb").is_file()  # shared upload NOT blindly deleted!
    idx_lines = [orjson.loads(l) for l in (kroot / "session_index.jsonl").read_bytes().splitlines()]
    assert {"sessionId": sid, "deleted": True} in idx_lines
    conn = sqlite3.connect(db_path)
    assert [r[0] for r in conn.execute("SELECT id FROM session_summary").fetchall()] == ["other"]
    conn.close()
    fh_doc = json.loads((kroot / "file-history" / wd_key).read_text(encoding="utf-8"))
    assert [s["id"] for s in fh_doc["sessions"]] == ["other"]

    # Restore to new root and verify state.json path rewriting
    rroot = tmp_path / "restored-kimi"
    restore_session(cfg, bundle2, target_root=rroot)
    restored_state = json.loads((rroot / "sessions" / wd_key / sid / "state.json").read_text(encoding="utf-8"))
    assert restored_state["agents"]["main"]["homedir"] == str(rroot)
    assert (rroot / "server" / "events" / f"{sid}.jsonl").is_file()


# ---------------------------------------------------------------------------
# 4. dsh Tests (v3/v4 unwrap, parentSession family, flock, .segments guard, caches)
# ---------------------------------------------------------------------------


def _write_dsh_multiframe(path: Path, records: list[dict[str, Any]]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    cctx = zstandard.ZstdCompressor(level=3)
    chunks = [cctx.compress(orjson.dumps(r) + b"\n") for r in records]
    path.write_bytes(b"".join(chunks))


def test_dsh_v3_v4_family_flock_segments_guard_purge_restore_and_caches(tmp_path: Path) -> None:
    cfg = _make_cfg(tmp_path)
    droot = cfg.providers["dsh"]
    root_uuid = "55555555-aaaa-4bbb-8ccc-000000000005"
    root_dir_id = f"session-{root_uuid}"
    child_uuid = "66666666-aaaa-4bbb-8ccc-000000000006"

    # Shared content-addressed attachment referenced by root
    att_bytes = b"\x89PNG\r\n\x1a\nattachment-image"
    att_hash = hashlib.sha256(att_bytes).hexdigest()
    att_file = droot / "attachments" / "v1" / "objects" / att_hash[:2] / att_hash
    att_file.parent.mkdir(parents=True, exist_ok=True)
    att_file.write_bytes(att_bytes)

    # Root in projA (v3!), child in projB (v4!) linked via parentSession!
    root_sdir = droot / "sessions" / "--home-user-projA" / root_dir_id
    child_sdir = droot / "sessions" / "--home-user-projB" / child_uuid
    _write_dsh_multiframe(
        root_sdir / "session.v3.jsonl.zstd",
        [
            {"type": "session", "version": 3, "id": root_uuid, "createdAt": OLD_TS_MS, "cwd": "/home/user/projA", "origin": "main"},
            {"type": "session/title", "seq": 1, "time": OLD_TS_MS + 100, "data": {"title": "DSH Family Title"}},
            {"type": "user/message", "seq": 2, "time": OLD_TS_MS + 200, "data": {"content": [{"type": "text", "text": f"Check image {att_hash}"}]}},
            {"type": "assistant/message", "seq": 3, "time": OLD_TS_MS + 300, "data": {"message": {"role": "assistant", "content": [{"type": "text", "text": "Spawning subagent"}]}}},
        ],
    )
    (root_sdir / "session.lock").write_bytes(b"")

    _write_dsh_multiframe(
        child_sdir / "session.v4.jsonl.zstd",
        [
            {"type": "session", "version": 4, "id": child_uuid, "createdAt": OLD_TS_MS + 400, "cwd": "/home/user/projB", "origin": "subagent", "parentSession": root_dir_id},
            {"type": "user/message", "seq": 1, "time": OLD_TS_MS + 450, "data": {"content": [{"type": "text", "text": "Subtask"}]}},
            {"type": "assistant/message", "seq": 2, "time": OLD_TS_MS + 500, "data": {"message": {"role": "assistant", "content": [{"type": "text", "text": "Subtask done"}]}}},
        ],
    )
    (child_sdir / "session.lock").write_bytes(b"")

    # Projcache, workspace.json, archive-ledger.json, plus non-session caches
    (droot / "storages" / "session_projcache" / "sessions").mkdir(parents=True, exist_ok=True)
    (droot / "storages" / "session_projcache" / "sessions" / f"{root_uuid}.json").write_text(
        json.dumps({"title": "DSH Family Title"}), encoding="utf-8"
    )
    (droot / "storages" / "workspace.json").write_text(
        json.dumps({"global": {"archivedSessionIds": [root_dir_id], "pinnedSessionIds": []}, "tables": {"workspaces": {"w1": {"sessionIds": [root_dir_id, "other"]}}}}),
        encoding="utf-8",
    )
    (droot / "dsh-session-archive").mkdir(parents=True, exist_ok=True)
    (droot / "dsh-session-archive" / "archive-ledger.json").write_text(
        json.dumps({"version": 1, "entries": {root_dir_id: {"archivedAt": OLD_TS_MS}}}),
        encoding="utf-8",
    )
    (droot / "backups" / "upgrade-20261228").mkdir(parents=True, exist_ok=True)
    (droot / "backups" / "upgrade-20261228" / "sessions.tar").write_bytes(b"tar" * 512)
    (droot / "cache" / "session-search").mkdir(parents=True, exist_ok=True)
    (droot / "cache" / "session-search" / "idx.sqlite").write_bytes(b"cache" * 256)
    _age_tree(droot)

    # Guard 1: .segments/sessions.sqlite MUST refuse!
    seg_db = droot / "sessions" / ".segments" / "sessions.sqlite"
    seg_db.parent.mkdir(parents=True, exist_ok=True)
    seg_db.write_bytes(b"")
    assert len(plan_archive(cfg, agents=["dsh"]).skipped_active) == 1
    seg_db.unlink()

    # Guard 2: flock held on CHILD session.lock MUST block ENTIRE family!
    proc = _spawn_flock_holder(child_sdir / "session.lock")
    try:
        plan_flocked = plan_archive(cfg, agents=["dsh"])
        assert len(plan_flocked.items) == 0
        assert len(plan_flocked.skipped_active) == 1
        assert "session.lock" in plan_flocked.skipped_active[0].active_reason
    finally:
        _stop_proc(proc)

    # Now unlocked: plan discovers single connected family across both projects!
    plan = plan_archive(cfg, agents=["dsh"])
    assert len(plan.items) == 1
    item = plan.items[0]
    assert item.root_session_id == root_dir_id
    assert item.session_ids == [root_dir_id, child_uuid]
    assert item.native_archived is True
    assert {a.id for a in plan.cache_advisories} == {
        "dsh/backups/upgrade-20261228",
        "dsh/cache/session-search",
    }

    archive_root = tmp_path / "archive"
    res = run_archive(cfg, plan, archive_root=archive_root, purge_source=True)
    assert res["archived_count"] == 1
    assert res["purged_count"] == 1

    # Verify raw unwrapped codec_unwrapped="zstd" & original_sha256 & attachment captured!
    bundle = Path(res["archived"][0]["path"])
    rm = read_raw_manifest(bundle)
    by_rel = {e["relpath"]: e for e in rm["entries"]}
    v3_entry = by_rel[f"sessions/--home-user-projA/{root_dir_id}/session.v3.jsonl"]
    assert v3_entry["codec_unwrapped"] == "zstd"
    assert len(v3_entry["original_sha256"]) == 64
    assert f"attachments/v1/objects/{att_hash[:2]}/{att_hash}" in by_rel

    # Verify purge removed family & projcache & workspace entry, NEVER deleted shared attachments/v1/!
    assert not root_sdir.exists()
    assert not child_sdir.exists()
    assert not (droot / "storages" / "session_projcache" / "sessions" / f"{root_uuid}.json").exists()
    assert att_file.is_file()
    ws_after = json.loads((droot / "storages" / "workspace.json").read_text(encoding="utf-8"))
    assert ws_after["global"]["archivedSessionIds"] == []
    assert ws_after["tables"]["workspaces"]["w1"]["sessionIds"] == ["other"]

    # Verify restore re-compresses back to valid .jsonl.zstd!
    rroot = tmp_path / "restored-dsh"
    restore_session(cfg, bundle, target_root=rroot)
    restored_v3 = rroot / "sessions" / "--home-user-projA" / root_dir_id / "session.v3.jsonl.zstd"
    restored_v4 = rroot / "sessions" / "--home-user-projB" / child_uuid / "session.v4.jsonl.zstd"
    assert restored_v3.is_file() and restored_v4.is_file()
    dctx = zstandard.ZstdDecompressor()
    decomp = dctx.decompress(restored_v3.read_bytes())
    assert b"DSH Family Title" in decomp


# ---------------------------------------------------------------------------
# 5. ZCode Tests (fork exclusion, cross-session artifact retention, VACUUM INTO, restore)
# ---------------------------------------------------------------------------


def _build_full_zcode_fixture(cfg: Config) -> dict[str, str]:
    db_path = cfg.providers["zcode"]
    db_path.parent.mkdir(parents=True, exist_ok=True)
    cli_dir = db_path.parent.parent
    zroot = cli_dir.parent

    conn = sqlite3.connect(db_path)
    conn.execute("PRAGMA journal_mode = WAL")
    conn.execute("PRAGMA foreign_keys = ON")
    conn.executescript(
        """
        CREATE TABLE session (
            id TEXT PRIMARY KEY,
            directory TEXT,
            title TEXT,
            time_created INTEGER,
            time_updated INTEGER,
            time_archived INTEGER,
            time_deleted INTEGER,
            task_type TEXT DEFAULT 'interactive',
            parent_id TEXT,
            revert TEXT
        );
        CREATE TABLE message (
            id TEXT PRIMARY KEY,
            session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
            time_created INTEGER,
            data TEXT,
            sequence INTEGER
        );
        CREATE TABLE part (
            id TEXT PRIMARY KEY,
            message_id TEXT NOT NULL REFERENCES message(id) ON DELETE CASCADE,
            session_id TEXT NOT NULL,
            time_created INTEGER,
            data TEXT,
            sequence INTEGER
        );
        CREATE TABLE session_entry (
            id TEXT PRIMARY KEY,
            session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
            type TEXT,
            data TEXT
        );
        CREATE TABLE todo (
            id TEXT PRIMARY KEY,
            session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
            content TEXT
        );
        CREATE TABLE input_history (
            id TEXT PRIMARY KEY,
            session_id TEXT,
            attachments TEXT
        );
        CREATE TABLE session_input (
            id TEXT PRIMARY KEY,
            session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
            status TEXT,
            payload TEXT
        );
        CREATE TABLE session_target (
            id TEXT PRIMARY KEY,
            session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
            status TEXT
        );
        CREATE TABLE session_runtime_presence (
            session_id TEXT PRIMARY KEY,
            pid INTEGER
        );
        CREATE TABLE session_task_link (
            id TEXT PRIMARY KEY,
            parent_session_id TEXT,
            child_session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE
        );
        CREATE TABLE workflow_run (
            id TEXT PRIMARY KEY,
            parent_session_id TEXT,
            data TEXT
        );
        CREATE TABLE workflow_event (
            id TEXT PRIMARY KEY,
            run_id TEXT NOT NULL REFERENCES workflow_run(id) ON DELETE CASCADE,
            data TEXT
        );
        CREATE TABLE dwf_run (
            id TEXT PRIMARY KEY,
            parent_session_id TEXT,
            data TEXT
        );
        CREATE TABLE session_purge (
            session_id TEXT PRIMARY KEY,
            state TEXT NOT NULL
        );
        """
    )

    root_sid = "sess_root_z1"
    sub_sid = "sess_sub_z2"
    wf_sid = "sess_wf_z3"
    fork_sid = "sess_fork_z4"
    live_sid = "sess_live_z5"

    # Root + owned subagent + owned workflow_child + INDEPENDENT FORK + unrelated live session
    conn.executemany(
        "INSERT INTO session(id, directory, title, time_created, time_updated, task_type, parent_id) VALUES(?,?,?,?,?,?,?)",
        [
            (root_sid, "/home/user/zproj", "Root Task", OLD_TS_MS, OLD_TS_MS + 1000, "interactive", None),
            (sub_sid, "/home/user/zproj", "Sub Task", OLD_TS_MS + 100, OLD_TS_MS + 500, "subagent_child", root_sid),
            (wf_sid, "/home/user/zproj", "WF Child", OLD_TS_MS + 200, OLD_TS_MS + 600, "workflow_child", root_sid),
            (fork_sid, "/home/user/zproj", "Independent Fork", OLD_TS_MS + 300, OLD_TS_MS + 700, "fork", root_sid),
            (live_sid, "/home/user/zproj", "Live Session", int(time.time() * 1000), int(time.time() * 1000), "interactive", None),
        ],
    )
    # Add hefty payloads to root_sid so VACUUM INTO visibly shrinks db.sqlite!
    big_blob = "ZCODE_PAYLOAD_" + ("X" * 120_000)
    conn.executemany(
        "INSERT INTO message(id, session_id, time_created, data, sequence) VALUES(?,?,?,?,?)",
        [
            ("m_root", root_sid, OLD_TS_MS + 10, json.dumps({"role": "user"}), 1),
            ("m_sub", sub_sid, OLD_TS_MS + 110, json.dumps({"role": "assistant"}), 1),
            ("m_fork", fork_sid, OLD_TS_MS + 310, json.dumps({"role": "user"}), 1),
            ("m_live", live_sid, int(time.time() * 1000), json.dumps({"role": "user"}), 1),
        ],
    )
    conn.executemany(
        "INSERT INTO part(id, message_id, session_id, time_created, data, sequence) VALUES(?,?,?,?,?,?)",
        [
            ("p_root_1", "m_root", root_sid, OLD_TS_MS + 11, json.dumps({"type": "text", "text": big_blob}), 1),
            ("p_root_2", "m_root", root_sid, OLD_TS_MS + 12, json.dumps({"type": "text", "text": big_blob}), 2),
            ("p_sub_1", "m_sub", sub_sid, OLD_TS_MS + 111, json.dumps({"type": "text", "text": "sub reply"}), 1),
            ("p_fork_1", "m_fork", fork_sid, OLD_TS_MS + 311, json.dumps({"type": "text", "text": "fork stays!"}), 1),
            # Cross-session reference from live_sid -> zcode-artifact://sess_root_z1/shared.json!
            ("p_live_1", "m_live", live_sid, int(time.time() * 1000), json.dumps({"type": "text", "text": f"Ref zcode-artifact://{root_sid}/shared.json"}), 1),
        ],
    )
    conn.execute("INSERT INTO input_history VALUES('ih1', ?, '[]')", (root_sid,))
    conn.execute("INSERT INTO workflow_run VALUES('wfr1', ?, '{}')", (root_sid,))
    conn.execute("INSERT INTO workflow_event VALUES('wfe1', 'wfr1', '{}')")
    conn.execute("INSERT INTO dwf_run VALUES('dwf1', ?, '{}')", (root_sid,))
    conn.execute("INSERT INTO session_entry VALUES('se1', ?, 'runtime/prompt_snapshot', '{}')", (root_sid,))
    conn.execute("INSERT INTO todo VALUES('td1', ?, 'ship it')", (root_sid,))
    conn.commit()
    conn.close()

    # tasks-index.sqlite marking root_sid archived=1 (while db.sqlite time_archived stays NULL!)
    ti_db = zroot / "v2" / "tasks-index.sqlite"
    ti_db.parent.mkdir(parents=True, exist_ok=True)
    tconn = sqlite3.connect(ti_db)
    tconn.execute("PRAGMA journal_mode = WAL")
    tconn.execute("CREATE TABLE tasks (task_id TEXT PRIMARY KEY, archived INTEGER, title TEXT)")
    tconn.execute("INSERT INTO tasks VALUES (?, 1, 'Root Task')", (root_sid,))
    tconn.execute("INSERT INTO tasks VALUES (?, 0, 'Independent Fork')", (fork_sid,))
    tconn.commit()
    tconn.close()

    # Sibling dirs under cli/: artifacts (1 shared + 1 unreferenced), agents, exec, image-cache, debug, rollout
    art_dir = cli_dir / "artifacts" / root_sid
    art_dir.mkdir(parents=True, exist_ok=True)
    (art_dir / "shared.json").write_text('{"keep":true}', encoding="utf-8")
    (art_dir / "private.json").write_text('{"purge":true}', encoding="utf-8")
    (cli_dir / "agents" / root_sid).mkdir(parents=True, exist_ok=True)
    (cli_dir / "agents" / root_sid / "output.txt").write_text("agent out", encoding="utf-8")
    (cli_dir / "exec" / root_sid).mkdir(parents=True, exist_ok=True)
    (cli_dir / "exec" / root_sid / "call_1-stdout.log").write_text("stdout", encoding="utf-8")
    (cli_dir / "image-cache" / root_sid).mkdir(parents=True, exist_ok=True)
    (cli_dir / "image-cache" / root_sid / "img.png").write_bytes(b"\x89PNGfake")
    (cli_dir / "debug").mkdir(parents=True, exist_ok=True)
    (cli_dir / "debug" / f"model-io-{root_sid}.jsonl").write_text("{}\n", encoding="utf-8")
    (cli_dir / "rollout").mkdir(parents=True, exist_ok=True)
    (cli_dir / "rollout" / f"model-io-{root_sid}.jsonl").write_text("{}\n", encoding="utf-8")

    # Cache advisory: v2/repo-snapshot-quarantine-20260918
    q_dir = zroot / "v2" / "repo-snapshot-quarantine-20260918"
    q_dir.mkdir(parents=True, exist_ok=True)
    (q_dir / "snap.tar.gz.enc").write_bytes(b"enc" * 1024)

    _age_tree(zroot)
    return {
        "root": root_sid,
        "sub": sub_sid,
        "wf": wf_sid,
        "fork": fork_sid,
        "live": live_sid,
    }


def test_zcode_fork_exclusion_cross_artifact_vacuum_into_guards_and_restore(tmp_path: Path) -> None:
    cfg = _make_cfg(tmp_path, zcode_real_layout=True)
    ids = _build_full_zcode_fixture(cfg)
    db_path = cfg.providers["zcode"]
    cli_dir = db_path.parent.parent
    zroot = cli_dir.parent

    # Guard tests: runtime_presence live PID, session_input='admitted', session_target='active'
    conn = sqlite3.connect(db_path)
    conn.execute("INSERT INTO session_runtime_presence VALUES(?, ?)", (ids["root"], os.getpid()))
    conn.commit()
    conn.close()
    p_rp = plan_archive(cfg, agents=["zcode"], session_ids=[ids["root"]])
    assert len(p_rp.skipped_active) == 1 and "runtime_presence" in p_rp.skipped_active[0].active_reason

    conn = sqlite3.connect(db_path)
    conn.execute("DELETE FROM session_runtime_presence")
    conn.execute("INSERT INTO session_input VALUES('si1', ?, 'admitted', '{}')", (ids["root"],))
    conn.commit()
    conn.close()
    p_si = plan_archive(cfg, agents=["zcode"], session_ids=[ids["root"]])
    assert len(p_si.skipped_active) == 1 and "admitted" in p_si.skipped_active[0].active_reason

    conn = sqlite3.connect(db_path)
    conn.execute("DELETE FROM session_input")
    conn.execute("INSERT INTO session_target VALUES('st1', ?, 'active')", (ids["root"],))
    conn.commit()
    conn.close()
    p_st = plan_archive(cfg, agents=["zcode"], session_ids=[ids["root"]])
    assert len(p_st.skipped_active) == 1 and "active" in p_st.skipped_active[0].active_reason

    conn = sqlite3.connect(db_path)
    conn.execute("DELETE FROM session_target")
    conn.commit()
    conn.close()

    # Guard test: open FD on db.sqlite (Linux /proc/*/fd check!)
    if sys.platform.startswith("linux"):
        proc = _spawn_fd_holder(db_path)
        try:
            p_fd = plan_archive(cfg, agents=["zcode"], session_ids=[ids["root"]])
            assert len(p_fd.skipped_active) == 1 and "open by live process" in p_fd.skipped_active[0].active_reason
        finally:
            _stop_proc(proc)

    # Plan for root only: verify OWNED tree contains root+sub+wf and STRICTLY EXCLUDES fork!
    plan_all = plan_archive(cfg, agents=["zcode"])
    assert any(a.id == "zcode/v2/repo-snapshot-quarantine-20260918" for a in plan_all.cache_advisories)
    root_items = [i for i in plan_all.items if i.root_session_id == ids["root"]]
    fork_items = [i for i in plan_all.items if i.root_session_id == ids["fork"]]
    assert len(root_items) == 1 and len(fork_items) == 1
    assert set(root_items[0].session_ids) == {ids["root"], ids["sub"], ids["wf"]}
    assert ids["fork"] not in root_items[0].session_ids
    assert root_items[0].native_archived is True  # detected from tasks-index.sqlite!

    # Archive & purge ONLY root_sid (native_archived_only=True selects root, leaving fork & live untouched!)
    plan_arch = plan_archive(cfg, agents=["zcode"], native_archived_only=True)
    assert [i.root_session_id for i in plan_arch.items] == [ids["root"]]

    size_before = db_path.stat().st_size + (
        db_path.with_name(db_path.name + "-wal").stat().st_size
        if db_path.with_name(db_path.name + "-wal").is_file()
        else 0
    )
    archive_root = tmp_path / "archive"
    res = run_archive(cfg, plan_arch, archive_root=archive_root, purge_source=True)
    assert res["archived_count"] == 1
    assert res["purged_count"] == 1

    # Verify batch VACUUM INTO shrank db.sqlite & re-enabled WAL & left NO session_purge tombstones!
    comp = res["purge_details"]["zcode"]["db_compaction"]
    assert comp["compacted"] is True
    assert comp["bytes_after"] < size_before

    conn = sqlite3.connect(db_path)
    assert conn.execute("PRAGMA journal_mode").fetchone()[0].lower() == "wal"
    remaining_sids = {r[0] for r in conn.execute("SELECT id FROM session").fetchall()}
    assert remaining_sids == {ids["fork"], ids["live"]}  # fork survived untouched!
    assert conn.execute("SELECT COUNT(*) FROM input_history").fetchone()[0] == 0
    assert conn.execute("SELECT COUNT(*) FROM workflow_run").fetchone()[0] == 0
    assert conn.execute("SELECT COUNT(*) FROM dwf_run").fetchone()[0] == 0
    assert conn.execute("SELECT COUNT(*) FROM session_purge").fetchone()[0] == 0  # NO tombstones!
    conn.close()

    # Verify tasks-index.sqlite cleaned root_sid while keeping fork_sid
    tconn = sqlite3.connect(zroot / "v2" / "tasks-index.sqlite")
    assert [r[0] for r in tconn.execute("SELECT task_id FROM tasks").fetchall()] == [ids["fork"]]
    tconn.close()

    # Verify cross-session artifact retention!
    assert (cli_dir / "artifacts" / ids["root"] / "shared.json").is_file()
    assert not (cli_dir / "artifacts" / ids["root"] / "private.json").exists()
    assert not (cli_dir / "agents" / ids["root"]).exists()
    assert not (cli_dir / "image-cache" / ids["root"]).exists()
    assert not (cli_dir / "debug" / f"model-io-{ids['root']}.jsonl").exists()

    # Restore back into live db.sqlite (works because NO session_purge tombstones were written!)
    bundle = Path(res["archived"][0]["path"])
    rres = restore_session(cfg, bundle, force=True)
    assert rres["restored_tables"]["session"] == 3
    conn = sqlite3.connect(db_path)
    restored_sids = {r[0] for r in conn.execute("SELECT id FROM session").fetchall()}
    assert {ids["root"], ids["sub"], ids["wf"]}.issubset(restored_sids)
    conn.close()
    assert (cli_dir / "artifacts" / ids["root"] / "private.json").is_file()
    assert (cli_dir / "exec" / ids["root"] / "call_1-stdout.log").is_file()


# ---------------------------------------------------------------------------
# 6. OpenCode Tests (event deletion, tool-output cleanup, auth/snapshot protection, VACUUM INTO)
# ---------------------------------------------------------------------------


def test_opencode_events_toggle_tool_output_cleanup_vacuum_and_restore(tmp_path: Path) -> None:
    cfg = _make_cfg(tmp_path)
    db_path = cfg.providers["opencode"]
    data_dir = db_path.parent
    data_dir.mkdir(parents=True, exist_ok=True)

    # Protected auth.json and shared snapshot/
    (data_dir / "auth.json").write_text('{"token":"secret"}', encoding="utf-8")
    (data_dir / "snapshot" / "proj1" / "abc").mkdir(parents=True, exist_ok=True)
    (data_dir / "snapshot" / "proj1" / "abc" / "HEAD").write_text("ref: refs/heads/main\n", encoding="utf-8")
    (data_dir / "tool-output").mkdir(parents=True, exist_ok=True)
    (data_dir / "tool-output" / "tool_onlyold").write_text("FULL_SPILLED_OUTPUT_BODY", encoding="utf-8")
    (data_dir / "tool-output" / "tool_shared").write_text("SHARED_TOOL_OUTPUT", encoding="utf-8")
    (data_dir / "plans").mkdir(parents=True, exist_ok=True)
    (data_dir / "plans" / f"{OLD_TS_MS}-my-plan.md").write_text("# Plan", encoding="utf-8")

    conn = sqlite3.connect(db_path)
    conn.execute("PRAGMA journal_mode = WAL")
    conn.execute("PRAGMA foreign_keys = ON")
    conn.executescript(
        """
        CREATE TABLE project (id TEXT PRIMARY KEY, worktree TEXT);
        CREATE TABLE session (
            id TEXT PRIMARY KEY,
            project_id TEXT REFERENCES project(id) ON DELETE CASCADE,
            parent_id TEXT,
            slug TEXT,
            directory TEXT,
            title TEXT,
            time_created INTEGER,
            time_updated INTEGER,
            time_archived INTEGER
        );
        CREATE TABLE message (
            id TEXT PRIMARY KEY,
            session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
            time_created INTEGER,
            data TEXT
        );
        CREATE TABLE part (
            id TEXT PRIMARY KEY,
            message_id TEXT NOT NULL REFERENCES message(id) ON DELETE CASCADE,
            session_id TEXT NOT NULL,
            data TEXT
        );
        CREATE TABLE todo (
            id TEXT PRIMARY KEY,
            session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
            content TEXT
        );
        CREATE TABLE event_sequence (aggregate_id TEXT PRIMARY KEY, seq INTEGER);
        CREATE TABLE event (
            id TEXT PRIMARY KEY,
            aggregate_id TEXT NOT NULL REFERENCES event_sequence(aggregate_id) ON DELETE CASCADE,
            type TEXT,
            data TEXT
        );
        """
    )
    root_sid = "ses_oc_root1"
    child_sid = "ses_oc_child1"
    keep_sid = "ses_oc_keep"
    conn.execute("INSERT INTO project VALUES('p1', '/home/user/oc')")
    conn.executemany(
        "INSERT INTO session VALUES(?,?,?,?,?,?,?,?,?)",
        [
            (root_sid, "p1", None, "my-plan", "/home/user/oc", "OC Root", OLD_TS_MS, OLD_TS_MS + 1000, OLD_TS_MS + 2000),
            (child_sid, "p1", root_sid, "sub", "/home/user/oc", "OC Sub", OLD_TS_MS + 200, OLD_TS_MS + 800, None),
            (keep_sid, "p1", None, "keep", "/home/user/oc", "OC Keep", OLD_TS_MS + 500, OLD_TS_MS + 600, None),
        ],
    )
    conn.executemany(
        "INSERT INTO message VALUES(?,?,?,?)",
        [
            ("om1", root_sid, OLD_TS_MS + 10, json.dumps({"role": "assistant"})),
            ("om2", child_sid, OLD_TS_MS + 210, json.dumps({"role": "user"})),
            ("om3", keep_sid, OLD_TS_MS + 510, json.dumps({"role": "assistant"})),
        ],
    )
    conn.executemany(
        "INSERT INTO part VALUES(?,?,?,?)",
        [
            (
                "op1",
                "om1",
                root_sid,
                json.dumps(
                    {
                        "type": "tool",
                        "callID": "c1",
                        "tool": "bash",
                        "state": {
                            "status": "completed",
                            "output": f"Truncated... Full output saved to: {data_dir}/tool-output/tool_onlyold",
                        },
                    }
                ),
            ),
            (
                "op2",
                "om2",
                child_sid,
                json.dumps({"type": "text", "text": f"See {data_dir}/tool-output/tool_shared"}),
            ),
            (
                "op3",
                "om3",
                keep_sid,
                json.dumps({"type": "text", "text": f"Still using {data_dir}/tool-output/tool_shared"}),
            ),
        ],
    )
    conn.execute("INSERT INTO todo VALUES('ot1', ?, 'check events')", (root_sid,))
    conn.execute("INSERT INTO event_sequence VALUES(?, 2)", (root_sid,))
    conn.execute("INSERT INTO event_sequence VALUES(?, 1)", (keep_sid,))
    # Large event bloat (67% of DB!)
    conn.execute("INSERT INTO event VALUES('ev1', ?, 'message.part.updated.1', ?)", (root_sid, "E" * 180_000))
    conn.execute("INSERT INTO event VALUES('ev2', ?, 'session.created.1', '{}')", (keep_sid,))
    conn.commit()
    conn.close()
    _age_tree(data_dir)

    # Default include_opencode_events=False -> excludes event tables from bundle, STILL deletes them on purge!
    plan = plan_archive(cfg, agents=["opencode"], native_archived_only=True)
    assert len(plan.items) == 1
    assert set(plan.items[0].session_ids) == {root_sid, child_sid}

    archive_root = tmp_path / "archive-oc"
    res = run_archive(cfg, plan, archive_root=archive_root, purge_source=True)
    assert res["purged_count"] == 1
    bundle = Path(res["archived"][0]["path"])

    # Verify event tables NOT in raw bundle when include_opencode_events=False, AND canonical hydrated tool-output!
    raw_rels = {e["relpath"] for e in read_raw_manifest(bundle)["entries"]}
    assert "db/event.jsonl" not in raw_rels
    assert "auth.json" not in raw_rels
    assert "tool-output/tool_onlyold" in raw_rels
    msgs = [m for m, _ in iter_canonical_messages(bundle, 0)]
    assert msgs[0].tools[0].output == "FULL_SPILLED_OUTPUT_BODY"

    # Verify purge deleted event_sequence + event (67% bloat!) + tool_onlyold, kept tool_shared + auth.json + snapshot/!
    comp = res["purge_details"]["opencode"]["db_compaction"]
    assert comp["compacted"] is True
    assert comp["bytes_after"] < comp["bytes_before"]
    conn = sqlite3.connect(db_path)
    assert [r[0] for r in conn.execute("SELECT id FROM session").fetchall()] == [keep_sid]
    assert [r[0] for r in conn.execute("SELECT aggregate_id FROM event").fetchall()] == [keep_sid]
    assert [r[0] for r in conn.execute("SELECT aggregate_id FROM event_sequence").fetchall()] == [keep_sid]
    conn.close()
    assert not (data_dir / "tool-output" / "tool_onlyold").exists()
    assert (data_dir / "tool-output" / "tool_shared").is_file()
    assert (data_dir / "auth.json").is_file()
    assert (data_dir / "snapshot" / "proj1" / "abc" / "HEAD").is_file()

    # Restore to fresh DB + verify include_opencode_events=True path as well
    rdir = tmp_path / "restored-oc"
    restore_session(cfg, bundle, target_root=rdir)
    assert (rdir / "tool-output" / "tool_onlyold").is_file()
    rconn = sqlite3.connect(rdir / "opencode.db")
    assert {r[0] for r in rconn.execute("SELECT id FROM session").fetchall()} == {root_sid, child_sid}
    rconn.close()

    # Also test include_opencode_events=True on keep_sid
    opts_ev = ArchiveOptions(include_opencode_events=True)
    plan_ev = plan_archive(cfg, agents=["opencode"], options=opts_ev)
    res_ev = run_archive(cfg, plan_ev, archive_root=tmp_path / "archive-oc-ev", purge_source=False, options=opts_ev)
    raw_rels_ev = {e["relpath"] for e in read_raw_manifest(Path(res_ev["archived"][0]["path"]))["entries"]}
    assert "db/event.jsonl" in raw_rels_ev and "db/event_sequence.jsonl" in raw_rels_ev


# ---------------------------------------------------------------------------
# 7. Antigravity Tests (dual-root dedup, chunks exclusion, step hydration, db WAL backup, guards, LS/offline purge)
# ---------------------------------------------------------------------------


def _make_wal_sqlite_db(db_path: Path, payload: str) -> None:
    """Create a WAL-mode SQLite DB with uncommitted WAL frames (wal_autocheckpoint=0)."""
    db_path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(db_path)
    conn.execute("PRAGMA journal_mode = WAL")
    conn.execute("PRAGMA wal_autocheckpoint = 0")
    conn.execute("CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_payload TEXT)")
    conn.execute("INSERT INTO steps VALUES (0, 'initial')")
    conn.commit()
    conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    # Write a second row that lives ONLY in -wal!
    conn.execute("INSERT INTO steps VALUES (1, ?)", (payload,))
    conn.commit()
    # Keep -wal intact without checkpointing by closing with checkpoint disabled?
    # SQLite checkpoints on last close unless another reader holds a read txn during close,
    # OR we hold a temporary read connection while closing the writer so -wal stays on disk!
    ro = sqlite3.connect(db_path)
    ro.execute("BEGIN")
    ro.execute("SELECT COUNT(*) FROM steps").fetchone()
    conn.close()
    # Now copy db + wal out or keep ro open? Wait: if we copy raw bytes while ro is open,
    # closing ro afterwards leaves -wal if we write directly; better: test backup works when -wal exists!
    wal_path = db_path.with_name(db_path.name + "-wal")
    assert wal_path.is_file() and wal_path.stat().st_size > 0
    saved_db = db_path.read_bytes()
    saved_wal = wal_path.read_bytes()
    ro.close()
    # Re-write the uncheckpointed db + wal pair so WAL-only row genuinely lives only in -wal!
    db_path.write_bytes(saved_db)
    wal_path.write_bytes(saved_wal)
    db_path.with_name(db_path.name + "-shm").unlink(missing_ok=True)


def test_antigravity_dual_root_chunks_hydration_db_wal_toggle_guards_and_purge(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    cfg = _make_cfg(tmp_path, agy_cli_root=True)
    cli_root = cfg.providers["antigravity"]  # tmp/.gemini/antigravity-cli
    app_root = cli_root.parent / "antigravity"  # tmp/.gemini/antigravity

    root_cid = "aaaa1111-1111-4111-8111-000000000001"
    child_cid = "aaaa1111-1111-4111-8111-000000000002"

    # Split root across BOTH roots:
    # - .db exists in BOTH roots (duplicate!) with WAL-only row in app_root!
    # - brain/ lives in cli_root (split db/brain!)
    _make_wal_sqlite_db(app_root / "conversations" / f"{root_cid}.db", "WAL_ONLY_SECRET_STEP")
    (cli_root / "conversations").mkdir(parents=True, exist_ok=True)
    (cli_root / "conversations" / f"{root_cid}.db").write_bytes(
        (app_root / "conversations" / f"{root_cid}.db").read_bytes()
    )
    os.utime(cli_root / "conversations" / f"{root_cid}.db", (OLD_MTIME - 100, OLD_MTIME - 100))

    brain_root = cli_root / "brain" / root_cid
    step_out = brain_root / ".system_generated" / "steps" / "5" / "output.txt"
    step_out.parent.mkdir(parents=True, exist_ok=True)
    step_out.write_text("HYDRATED_FULL_STEP_OUTPUT_12345", encoding="utf-8")

    # Truncated tool output pointing to steps/5/output.txt
    _write_jsonl(
        brain_root / ".system_generated" / "logs" / "transcript_full.jsonl",
        [
            {
                "step_index": 0,
                "source": "USER_EXPLICIT",
                "type": "USER_INPUT",
                "created_at": "2023-11-14T09:00:00Z",
                "content": "<USER_REQUEST>\nRun benchmark\n</USER_REQUEST>",
            },
            {
                "step_index": 1,
                "source": "MODEL",
                "type": "PLANNER_RESPONSE",
                "created_at": "2023-11-14T09:00:02Z",
                "model": "gemini-test",
                "thinking": "Running tool",
                "tool_calls": [{"name": "run_command", "args": {"CommandLine": "bench"}}],
            },
            {
                "step_index": 2,
                "source": "MODEL",
                "type": "GENERIC",
                "created_at": "2023-11-14T09:00:03Z",
                "content": f"Output truncated. Full output at file://{step_out}",
            },
        ],
    )
    # 100% redundant transcript.jsonl & logs/chunks/* (MUST be excluded!)
    (brain_root / ".system_generated" / "logs" / "transcript.jsonl").write_text("{}\n", encoding="utf-8")
    (brain_root / ".system_generated" / "logs" / "chunks" / "transcript_full").mkdir(parents=True, exist_ok=True)
    (brain_root / ".system_generated" / "logs" / "chunks" / "transcript_full" / "0.jsonl").write_text("dup\n", encoding="utf-8")
    # Essential artifacts, scratch, tasks, media + read-only file test!
    (brain_root / ".system_generated" / "tasks").mkdir(parents=True, exist_ok=True)
    (brain_root / ".system_generated" / "tasks" / "bg.log").write_text("bg log", encoding="utf-8")
    (brain_root / "scratch").mkdir(parents=True, exist_ok=True)
    ro_file = brain_root / "scratch" / "readonly.txt"
    ro_file.write_text("ro scratch", encoding="utf-8")
    os.chmod(ro_file, stat.S_IREAD)
    (brain_root / "report.md").write_text("# Report", encoding="utf-8")
    (brain_root / ".user_uploaded").mkdir(parents=True, exist_ok=True)
    (brain_root / ".user_uploaded" / "pic.png").write_bytes(b"\x89PNGpic")

    # Child subagent in app_root
    child_brain = app_root / "brain" / child_cid
    _write_jsonl(
        child_brain / ".system_generated" / "logs" / "transcript_full.jsonl",
        [
            {
                "step_index": 0,
                "source": "SYSTEM",
                "type": "SYSTEM_MESSAGE",
                "created_at": "2023-11-14T09:01:00Z",
                "content": f"[Message] timestamp=2023-11-14T09:01:00Z sender={root_cid} priority=HIGH content=Subtask",
            },
            {
                "step_index": 1,
                "source": "MODEL",
                "type": "PLANNER_RESPONSE",
                "created_at": "2023-11-14T09:01:05Z",
                "content": "Subtask complete",
            },
        ],
    )
    (app_root / "annotations").mkdir(parents=True, exist_ok=True)
    (app_root / "annotations" / f"{root_cid}.pbtxt").write_text(
        'title:"Benchmark Run"\narchived: true\n', encoding="utf-8"
    )
    # Stale 0-byte presence lock (NOT flocked -> MUST NOT block!)
    (app_root / "presence").mkdir(parents=True, exist_ok=True)
    stale_lock = app_root / "presence" / f"{root_cid}.lock"
    stale_lock.write_bytes(b"")

    # conversation_summaries.db in app_root (with binary raw_summary blob + FTS + parents)
    sdb = app_root / "conversation_summaries.db"
    sconn = sqlite3.connect(sdb)
    sconn.executescript(
        """
        CREATE TABLE conversation_summaries (
            conversation_id TEXT PRIMARY KEY,
            title TEXT,
            workspace_uris TEXT,
            parent_conversation_id TEXT,
            status TEXT,
            not_fully_idle INTEGER,
            last_modified_time TEXT,
            agent_name TEXT,
            raw_summary BLOB
        );
        CREATE VIRTUAL TABLE conversations_fts USING fts5(conversation_id UNINDEXED, archived UNINDEXED, title);
        CREATE TABLE conversation_parents (conversation_id TEXT PRIMARY KEY, parent_id TEXT);
        """
    )
    sconn.executemany(
        "INSERT INTO conversation_summaries VALUES(?,?,?,?,?,?,?,?,?)",
        [
            (root_cid, "Benchmark Run", json.dumps(["file:///home/user/agy"]), "", "CASCADE_RUN_STATUS_IDLE", 0, "2023-11-14T09:00:03Z", "", b"\x0a\x0brawproto"),
            (child_cid, "", json.dumps(["file:///home/user/agy"]), root_cid, "CASCADE_RUN_STATUS_IDLE", 0, "2023-11-14T09:01:05Z", "judge", b"\x0c\x0d"),
        ],
    )
    sconn.execute("INSERT INTO conversations_fts VALUES(?, 1, 'Benchmark Run')", (root_cid,))
    sconn.execute("INSERT INTO conversation_parents VALUES(?, ?)", (child_cid, root_cid))
    sconn.commit()
    sconn.close()

    _age_tree(cli_root)
    _age_tree(app_root)
    # Keep app_root .db strictly newer than cli_root duplicate so WAL DB is authoritative
    os.utime(app_root / "conversations" / f"{root_cid}.db", (OLD_MTIME + 10, OLD_MTIME + 10))
    os.utime(app_root / "conversations" / f"{root_cid}.db-wal", (OLD_MTIME + 10, OLD_MTIME + 10))

    # Guard 1: active flock on presence/<id>.lock blocks!
    proc = _spawn_flock_holder(stale_lock)
    try:
        p_lock = plan_archive(cfg, agents=["antigravity"])
        assert len(p_lock.skipped_active) == 1
    finally:
        _stop_proc(proc)

    # Guard 2: status == RUNNING or not_fully_idle == 1 blocks!
    sconn = sqlite3.connect(sdb)
    sconn.execute("UPDATE conversation_summaries SET status = 'CASCADE_RUN_STATUS_RUNNING' WHERE conversation_id = ?", (root_cid,))
    sconn.commit()
    sconn.close()
    assert len(plan_archive(cfg, agents=["antigravity"]).skipped_active) == 1

    sconn = sqlite3.connect(sdb)
    sconn.execute("UPDATE conversation_summaries SET status = 'CASCADE_RUN_STATUS_IDLE', not_fully_idle = 1 WHERE conversation_id = ?", (root_cid,))
    sconn.commit()
    sconn.close()
    assert len(plan_archive(cfg, agents=["antigravity"]).skipped_active) == 1

    sconn = sqlite3.connect(sdb)
    sconn.execute("UPDATE conversation_summaries SET not_fully_idle = 0 WHERE conversation_id = ?", (root_cid,))
    sconn.commit()
    sconn.close()

    # Default include_antigravity_db=False: unified tree, chunks excluded, step output hydrated, NO .db!
    plan_default = plan_archive(cfg, agents=["antigravity"])
    assert len(plan_default.items) == 1
    assert plan_default.items[0].root_session_id == root_cid
    assert plan_default.items[0].session_ids == [root_cid, child_cid]
    assert plan_default.items[0].native_archived is True

    res_nodb = run_archive(cfg, plan_default, archive_root=tmp_path / "arch-nodb", purge_source=False)
    b_nodb = Path(res_nodb["archived"][0]["path"])
    m_nodb = read_manifest(b_nodb)
    assert m_nodb["raw_summary"]["include_native_db"] is False
    rels_nodb = {e["relpath"] for e in read_raw_manifest(b_nodb)["entries"]}
    assert f"conversations/{root_cid}.db" not in rels_nodb
    assert not any("logs/chunks/" in r for r in rels_nodb)
    assert f"brain/{root_cid}/.system_generated/logs/transcript.jsonl" not in rels_nodb
    assert f"brain/{root_cid}/.system_generated/logs/transcript_full.jsonl" in rels_nodb
    assert f"brain/{root_cid}/.system_generated/steps/5/output.txt" in rels_nodb
    assert f"brain/{root_cid}/report.md" in rels_nodb

    # Verify canonical hydration of truncated ~10 KB tool output!
    msgs = [m for m, _ in iter_canonical_messages(b_nodb, 0)]
    tool_msg = next(m for m in msgs if m.tools)
    assert tool_msg.tools[0].output == "HYDRATED_FULL_STEP_OUTPUT_12345"

    # With include_antigravity_db=True: merges -wal via SQLite Connection.backup()!
    opts_db = ArchiveOptions(include_antigravity_db=True)
    plan_db = plan_archive(cfg, agents=["antigravity"], options=opts_db)
    res_db = run_archive(cfg, plan_db, archive_root=tmp_path / "arch-withdb", purge_source=True, options=opts_db)
    assert res_db["purged_count"] == 1
    b_db = Path(res_db["archived"][0]["path"])
    assert read_manifest(b_db)["raw_summary"]["include_native_db"] is True

    # Offline purge cleaned BOTH roots (including read-only file!) & summaries DB!
    assert not (app_root / "conversations" / f"{root_cid}.db").exists()
    assert not (cli_root / "conversations" / f"{root_cid}.db").exists()
    assert not brain_root.exists()
    assert not child_brain.exists()
    assert not stale_lock.exists()
    sconn = sqlite3.connect(sdb)
    assert sconn.execute("SELECT COUNT(*) FROM conversation_summaries").fetchone()[0] == 0
    assert sconn.execute("SELECT COUNT(*) FROM conversation_parents").fetchone()[0] == 0
    sconn.close()

    # Restore and verify WAL-only row was merged into restored .db AND binary raw_summary preserved!
    rroot = tmp_path / "restored-agy"
    restore_session(cfg, b_db, target_root=rroot)
    restored_db = rroot / "conversations" / f"{root_cid}.db"
    assert restored_db.is_file()
    rconn = sqlite3.connect(restored_db)
    payloads = [r[0] for r in rconn.execute("SELECT step_payload FROM steps ORDER BY idx").fetchall()]
    rconn.close()
    assert payloads == ["initial", "WAL_ONLY_SECRET_STEP"]
    rsconn = sqlite3.connect(rroot / "conversation_summaries.db")
    raw_blob = rsconn.execute(
        "SELECT raw_summary FROM conversation_summaries WHERE conversation_id = ?", (root_cid,)
    ).fetchone()[0]
    rsconn.close()
    assert raw_blob == b"\x0a\x0brawproto"


def test_antigravity_online_ls_delete_conversation_path(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """When $ANTIGRAVITY_LS_ADDRESS is reachable, purge calls DeleteConversation HTTP POST."""
    called_paths: list[str] = []

    class _Handler(http.server.BaseHTTPRequestHandler):
        def do_POST(self) -> None:
            length = int(self.headers.get("Content-Length", "0"))
            _ = self.rfile.read(length)
            called_paths.append(self.path)
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"{}")

        def log_message(self, fmt: str, *args: Any) -> None:
            return

    server = http.server.HTTPServer(("127.0.0.1", 0), _Handler)
    port = server.server_address[1]
    t = threading.Thread(target=server.serve_forever, daemon=True)
    t.start()
    try:
        monkeypatch.setenv("ANTIGRAVITY_LS_ADDRESS", f"127.0.0.1:{port}")
        cfg = _make_cfg(tmp_path)
        aroot = cfg.providers["antigravity"]
        cid = "bbbb2222-2222-4222-8222-000000000001"
        _write_jsonl(
            aroot / "brain" / cid / ".system_generated" / "logs" / "transcript_full.jsonl",
            [{"step_index": 0, "source": "USER_EXPLICIT", "type": "USER_INPUT", "created_at": "2023-11-14T09:00:00Z", "content": "<USER_REQUEST>hi</USER_REQUEST>"}],
        )
        _age_tree(aroot)
        plan = plan_archive(cfg, agents=["antigravity"])
        res = run_archive(cfg, plan, archive_root=tmp_path / "arch-ls", purge_source=True)
        assert res["purged_count"] == 1
        assert called_paths and "DeleteConversation" in called_paths[0]
        assert cid in res["purge_details"]["antigravity"]["ls_deleted_ids"]
    finally:
        server.shutdown()
        server.server_close()


# ---------------------------------------------------------------------------
# 8. Copilot Tests (VS Code Chat + vscode.lock + state.vscdb & Copilot CLI + session-store.db)
# ---------------------------------------------------------------------------


def test_copilot_vscode_lock_refusal_state_vscdb_cleanup_and_cli_fk_purge(tmp_path: Path) -> None:
    cfg = _make_cfg(tmp_path)
    croot = cfg.providers["copilot"]

    # --- A. VS Code Copilot Chat fixture ---
    vs_sid = "cccc3333-3333-4333-8333-000000000001"
    ws_dir = croot / "workspaceStorage" / "hash46f3"
    chat_file = ws_dir / "chatSessions" / f"{vs_sid}.jsonl"
    _write_jsonl(
        chat_file,
        [
            {
                "kind": 0,
                "v": {
                    "version": 3,
                    "creationDate": OLD_TS_MS,
                    "customTitle": "VSCode Chat",
                    "sessionId": vs_sid,
                    "requests": [
                        {
                            "requestId": "req1",
                            "timestamp": OLD_TS_MS + 100,
                            "modelId": "copilot/auto",
                            "message": {"text": "Read config"},
                            "response": [
                                {
                                    "kind": "toolInvocationSerialized",
                                    "toolId": "copilot_readFile",
                                    "toolCallId": "tc_read_1",
                                    "invocationMessage": {"value": "Reading config.toml"},
                                },
                                {"value": "Here is config."},
                            ],
                        }
                    ],
                },
            },
            # Large result line with PromptElement AST toolCallResults + completionTokens + details model
            {
                "kind": 1,
                "k": ["requests", 0, "result"],
                "v": {
                    "details": "Grok Code Fast 1 • 1x",
                    "usage": {"promptTokens": 1200, "completionTokens": 340},
                    "metadata": {
                        "toolCallResults": {
                            "tc_read_1": {
                                "type": "node",
                                "children": [{"text": "FULL_TOOL_CALL_RESULT_CONTENT"}],
                            }
                        }
                    },
                },
            },
        ],
    )
    (ws_dir / "workspace.json").write_text(json.dumps({"folder": "file:///home/user/vsproj"}), encoding="utf-8")
    (ws_dir / "meta.json").write_text(json.dumps({"id": "hash46f3", "name": "vsproj"}), encoding="utf-8")
    ed_dir = ws_dir / "chatEditingSessions" / vs_sid
    (ed_dir / "contents").mkdir(parents=True, exist_ok=True)
    (ed_dir / "state.json").write_text('{"version":2}', encoding="utf-8")
    (ed_dir / "contents" / "da39a3e").write_text("file snapshot", encoding="utf-8")

    # state.vscdb with archived session + another session that MUST remain!
    vscdb = ws_dir / "state.vscdb"
    vconn = sqlite3.connect(vscdb)
    vconn.execute("CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)")
    vconn.execute(
        "INSERT INTO ItemTable VALUES('chat.ChatSessionStore.index', ?)",
        (
            json.dumps(
                {
                    "version": 1,
                    "entries": {
                        vs_sid: {"sessionId": vs_sid, "title": "VSCode Chat", "isArchived": True, "lastMessageDate": OLD_TS_MS + 500},
                        "keep-other-vs": {"sessionId": "keep-other-vs", "title": "Keep"},
                    },
                }
            ),
        ),
    )
    vconn.commit()
    vconn.close()

    # --- B. Copilot CLI fixture ---
    cli_sid = "dddd4444-4444-4444-8444-000000000002"
    sdir = croot / "session-state" / cli_sid
    (sdir / "checkpoints").mkdir(parents=True, exist_ok=True)
    (sdir / "checkpoints" / "1-init.md").write_text("# Checkpoint 1", encoding="utf-8")
    (sdir / "files").mkdir(parents=True, exist_ok=True)
    (sdir / "files" / "note.txt").write_text("cli file", encoding="utf-8")
    (sdir / "rewind-file-snapshots").mkdir(parents=True, exist_ok=True)
    (sdir / "rewind-file-snapshots" / "snap.bak").write_text("old", encoding="utf-8")
    (sdir / "research").mkdir(parents=True, exist_ok=True)
    (sdir / "research" / "findings.md").write_text("research", encoding="utf-8")
    (sdir / "workspace.yaml").write_text(
        f"id: {cli_sid}\ncwd: /home/user/cli-proj\nname: CLI Session\ncreated_at: 2023-11-14T10:00:00Z\nupdated_at: 2023-11-14T10:05:00Z\n",
        encoding="utf-8",
    )
    _write_jsonl(
        sdir / "events.jsonl",
        [
            {"type": "session.start", "timestamp": "2023-11-14T10:00:00Z", "data": {"context": {"cwd": "/home/user/cli-proj"}}},
            {"type": "user.message", "timestamp": "2023-11-14T10:00:01Z", "data": {"content": "Help me"}},
            {"type": "assistant.message", "timestamp": "2023-11-14T10:00:02Z", "data": {"content": "Sure!"}},
        ],
    )
    # session-store.db with strict FKs!
    store_db = croot / "session-store.db"
    sconn = sqlite3.connect(store_db)
    sconn.execute("PRAGMA foreign_keys = ON")
    sconn.executescript(
        """
        CREATE TABLE sessions (id TEXT PRIMARY KEY, cwd TEXT, summary TEXT);
        CREATE TABLE turns (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL REFERENCES sessions(id), turn_index INTEGER, user_message TEXT);
        CREATE TABLE checkpoints (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL REFERENCES sessions(id), checkpoint_number INTEGER, title TEXT);
        CREATE TABLE session_files (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL REFERENCES sessions(id), file_path TEXT);
        CREATE TABLE session_refs (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL REFERENCES sessions(id), ref_type TEXT, ref_value TEXT);
        CREATE VIRTUAL TABLE search_index USING fts5(content, session_id UNINDEXED);
        """
    )
    sconn.execute("INSERT INTO sessions VALUES(?, '/home/user/cli-proj', 'CLI Session')", (cli_sid,))
    sconn.execute("INSERT INTO sessions VALUES('other-cli', '/home/user/other', 'Other')")
    sconn.execute("INSERT INTO turns(session_id, turn_index, user_message) VALUES(?, 0, 'Help me')", (cli_sid,))
    sconn.execute("INSERT INTO checkpoints(session_id, checkpoint_number, title) VALUES(?, 1, 'Init')", (cli_sid,))
    sconn.execute("INSERT INTO session_files(session_id, file_path) VALUES(?, 'a.py')", (cli_sid,))
    sconn.execute("INSERT INTO session_refs(session_id, ref_type, ref_value) VALUES(?, 'pr', '12')", (cli_sid,))
    sconn.execute("INSERT INTO search_index VALUES('Help me', ?)", (cli_sid,))
    sconn.commit()
    sconn.close()
    _age_tree(croot)

    # Guard 1: VS Code vscode.lock refuses archiving/mutation of state.vscdb!
    vlock = ws_dir / "vscode.lock"
    vlock.write_bytes(b"")
    # Guard 2: Copilot CLI ide/*.lock with live PID refuses CLI session!
    ilock = croot / "ide" / "ide1.lock"
    ilock.parent.mkdir(parents=True, exist_ok=True)
    ilock.write_text(json.dumps({"pid": os.getpid()}), encoding="utf-8")

    p_locked = plan_archive(cfg, agents=["copilot"])
    assert len(p_locked.items) == 0
    assert {i.root_session_id for i in p_locked.skipped_active} == {vs_sid, cli_sid}

    # Unlock both -> plan, archive, purge!
    vlock.unlink()
    ilock.unlink()
    plan = plan_archive(cfg, agents=["copilot"])
    assert {i.root_session_id for i in plan.items} == {vs_sid, cli_sid}

    archive_root = tmp_path / "archive-copilot"
    res = run_archive(cfg, plan, archive_root=archive_root, purge_source=True)
    assert res["archived_count"] == 2
    assert res["purged_count"] == 2

    # Verify VS Code canonical enrichment (toolCallResults + resolved model + completionTokens!)
    vs_bundle = Path(next(r["path"] for r in res["archived"] if r["root_session_id"] == vs_sid))
    vs_msgs = [m for m, _ in iter_canonical_messages(vs_bundle, 0)]
    asst = next(m for m in vs_msgs if m.role == "assistant")
    assert asst.tools[0].output == "FULL_TOOL_CALL_RESULT_CONTENT"
    assert asst.model == "Grok Code Fast 1"
    assert asst.usage is not None and asst.usage.output_tokens == 340

    # Verify VS Code purge: chat & editing deleted, state.vscdb cleaned, workspace.json/meta.json PRESERVED!
    assert not chat_file.exists()
    assert not ed_dir.exists()
    assert (ws_dir / "workspace.json").is_file()
    assert (ws_dir / "meta.json").is_file()
    vconn = sqlite3.connect(vscdb)
    idx_after = json.loads(
        vconn.execute("SELECT value FROM ItemTable WHERE key = 'chat.ChatSessionStore.index'").fetchone()[0]
    )
    vconn.close()
    assert set(idx_after["entries"].keys()) == {"keep-other-vs"}

    # Verify CLI purge: session-state/<id> deleted & FK-ordered delete succeeded in session-store.db!
    assert not sdir.exists()
    sconn = sqlite3.connect(store_db)
    assert [r[0] for r in sconn.execute("SELECT id FROM sessions").fetchall()] == ["other-cli"]
    assert sconn.execute("SELECT COUNT(*) FROM turns").fetchone()[0] == 0
    assert sconn.execute("SELECT COUNT(*) FROM checkpoints").fetchone()[0] == 0
    assert sconn.execute("SELECT COUNT(*) FROM search_index").fetchone()[0] == 0
    sconn.close()

    # Restore BOTH VS Code & CLI bundles!
    restore_session(cfg, vs_bundle, target_root=ws_dir)
    assert (ws_dir / "chatSessions" / f"{vs_sid}.jsonl").is_file()
    assert (ws_dir / "chatEditingSessions" / vs_sid / "contents" / "da39a3e").is_file()
    vconn = sqlite3.connect(vscdb)
    idx_restored = json.loads(
        vconn.execute("SELECT value FROM ItemTable WHERE key = 'chat.ChatSessionStore.index'").fetchone()[0]
    )
    vconn.close()
    assert vs_sid in idx_restored["entries"]

    cli_bundle = Path(next(r["path"] for r in res["archived"] if r["root_session_id"] == cli_sid))
    restore_session(cfg, cli_bundle, target_root=croot)
    assert (croot / "session-state" / cli_sid / "checkpoints" / "1-init.md").is_file()
    sconn = sqlite3.connect(store_db)
    assert {r[0] for r in sconn.execute("SELECT id FROM sessions").fetchall()} == {"other-cli", cli_sid}
    assert sconn.execute("SELECT COUNT(*) FROM turns WHERE session_id = ?", (cli_sid,)).fetchone()[0] == 1
    sconn.close()


# ---------------------------------------------------------------------------
# 9. Two-Phase Deferred Purge (`purge_sources_for_batch`), Drift Guard & `clean_caches`
# ---------------------------------------------------------------------------


def test_two_phase_deferred_purge_fingerprint_drift_and_clean_caches(tmp_path: Path) -> None:
    cfg = _make_cfg(tmp_path)
    croot = cfg.providers["claude"]
    proj = croot / "projects" / "-home-user-two"
    s_clean = "clean-sess-1"
    s_drift = "drift-sess-2"
    for sid in (s_clean, s_drift):
        _write_jsonl(
            proj / f"{sid}.jsonl",
            [
                {
                    "type": "user",
                    "sessionId": sid,
                    "timestamp": "2023-11-14T10:00:00Z",
                    "cwd": "/home/user/two",
                    "message": {"role": "user", "content": f"hello {sid}"},
                }
            ],
        )
    _age_tree(croot)

    # Also create caches across dsh & kimi
    dsh_bk = cfg.providers["dsh"] / "backups" / "upgrade-20261231"
    dsh_bk.mkdir(parents=True, exist_ok=True)
    (dsh_bk / "sessions.tar").write_bytes(b"b" * 1000)
    kimi_si = cfg.providers["kimi"] / "search-index"
    kimi_si.mkdir(parents=True, exist_ok=True)
    (kimi_si / "idx.bin").write_bytes(b"k" * 500)

    # Phase 1: archive without purging
    plan = plan_archive(cfg, agents=["claude"])
    archive_root = tmp_path / "archive-2p"
    res1 = run_archive(cfg, plan, archive_root=archive_root, purge_source=False)
    assert res1["archived_count"] == 2
    assert res1["purged_count"] == 0
    batch_id = res1["batch_id"]

    # Mutate s_drift AFTER archiving -> fingerprint drift MUST abort purging s_drift!
    with open(proj / f"{s_drift}.jsonl", "ab") as fh:
        fh.write(
            orjson.dumps(
                {
                    "type": "user",
                    "sessionId": s_drift,
                    "timestamp": "2023-11-14T11:00:00Z",
                    "message": {"role": "user", "content": "new message after archive!"},
                }
            )
            + b"\n"
        )
    os.utime(proj / f"{s_drift}.jsonl", (OLD_MTIME + 5, OLD_MTIME + 5))

    # Phase 2: deferred purge_sources_for_batch
    res2 = purge_sources_for_batch(cfg, archive_root, batch_id=batch_id)
    assert res2["purged_count"] == 1
    assert res2["purged"][0]["root_session_id"] == s_clean
    assert any(s["root_session_id"] == s_drift and "modified" in s["reason"] for s in res2["skipped"])
    assert not (proj / f"{s_clean}.jsonl").exists()
    assert (proj / f"{s_drift}.jsonl").is_file()  # drift-protected!

    # Ledger has both archived and source_purged entries
    ledger = read_ledger(archive_root)
    assert sum(1 for e in ledger if e["event"] == "archived") == 2
    assert sum(1 for e in ledger if e["event"] == "source_purged") == 1

    # Cache advisory & opt-in cleaner: dry_run=True vs dry_run=False
    advisories = scan_caches(cfg)
    assert len(advisories) == 2
    dry = clean_caches(cfg, dry_run=True)
    assert dry["dry_run"] is True and dry["cleaned_count"] == 2 and dry["reclaimed_bytes"] == 1500
    assert dsh_bk.is_dir() and kimi_si.is_dir()

    real = clean_caches(cfg, ids=["dsh/backups"], dry_run=False)
    assert real["cleaned_count"] == 1 and real["reclaimed_bytes"] == 1000
    assert not dsh_bk.exists()
    assert kimi_si.is_dir()  # untouched because not in ids!


# ---------------------------------------------------------------------------
# 10. Extra Edge Cases: Filters, Mtime Grace, Tampered Bundle Refusal, dsh v0, OpenCode FD
# ---------------------------------------------------------------------------


def test_plan_filters_mtime_grace_and_tampered_bundle_purge_refusal(tmp_path: Path) -> None:
    cfg = _make_cfg(tmp_path)
    croot = cfg.providers["claude"]
    proj = croot / "projects" / "-home-user-filter"
    s_old = "filter-old-1"
    s_recent = "filter-recent-2"

    now_iso = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    _write_jsonl(
        proj / f"{s_old}.jsonl",
        [
            {
                "type": "user",
                "sessionId": s_old,
                "timestamp": "2023-01-01T00:00:00Z",
                "cwd": "/home/user/alpha",
                "message": {"role": "user", "content": "X" * 2000},
            }
        ],
    )
    _write_jsonl(
        proj / f"{s_recent}.jsonl",
        [
            {
                "type": "user",
                "sessionId": s_recent,
                "timestamp": now_iso,
                "cwd": "/home/user/beta",
                "message": {"role": "user", "content": "hi"},
            }
        ],
    )
    os.utime(proj / f"{s_old}.jsonl", (OLD_MTIME, OLD_MTIME))
    # Leave s_recent with fresh mtime -> blocked by default 300s mtime grace!

    p_grace = plan_archive(cfg, agents=["claude"])
    assert [i.root_session_id for i in p_grace.items] == [s_old]
    assert [i.root_session_id for i in p_grace.skipped_active] == [s_recent]

    # older_than_days & before_ts & min_bytes & cwd_glob filters
    p_old = plan_archive(
        cfg,
        agents=["claude"],
        older_than_days=30,
        before_ts=1700000000000,
        min_bytes=1000,
        cwd_glob="*/alpha",
        options=ArchiveOptions(active_grace_seconds=0),
    )
    assert [i.root_session_id for i in p_old.items] == [s_old]

    p_tiny = plan_archive(
        cfg,
        agents=["claude"],
        min_bytes=999_999,
        options=ArchiveOptions(active_grace_seconds=0),
    )
    assert p_tiny.items == []

    # Archive s_old without purge, then tamper with the .sdx on disk -> purge_sources_for_batch MUST REFUSE!
    archive_root = tmp_path / "archive-tamper"
    res = run_archive(cfg, p_old, archive_root=archive_root, purge_source=False)
    assert res["archived_count"] == 1
    bundle = Path(res["archived"][0]["path"])
    # Corrupt last bytes of bundle
    raw_b = bytearray(bundle.read_bytes())
    raw_b[-5] ^= 0xFF
    bundle.write_bytes(bytes(raw_b))

    purge_res = purge_sources_for_batch(cfg, archive_root, batch_id=res["batch_id"])
    assert purge_res["purged_count"] == 0
    assert len(purge_res["errors"]) == 1
    assert (proj / f"{s_old}.jsonl").is_file()  # live source untouched!


def test_dsh_v0_nested_tool_result_and_opencode_open_fd_guard(tmp_path: Path) -> None:
    cfg = _make_cfg(tmp_path)
    # dsh legacy v0 nested tool-result
    droot = cfg.providers["dsh"]
    v0_id = "session-77777777-aaaa-4bbb-8ccc-000000000007"
    v0_dir = droot / "sessions" / "--home-user-v0" / v0_id
    _write_dsh_multiframe(
        v0_dir / "session.jsonl.zstd",
        [
            {"type": "session", "version": 0, "id": v0_id, "createdAt": OLD_TS_MS, "cwd": "/home/user/v0", "origin": "main"},
            {
                "type": "assistant/message",
                "seq": 1,
                "time": OLD_TS_MS + 100,
                "data": {
                    "message": {
                        "role": "assistant",
                        "content": [{"type": "tool-call", "id": "tc_v0", "name": "bash", "arguments": '{"command":"ls"}'}],
                    }
                },
            },
            {
                "type": "tool/result",
                "seq": 2,
                "time": OLD_TS_MS + 200,
                "data": {
                    "message": {
                        "role": "tool",
                        "content": [
                            {"type": "tool-result", "toolCallId": "tc_v0", "content": [{"type": "text", "text": "V0_NESTED_OUT"}]}
                        ],
                    }
                },
            },
        ],
    )
    _age_tree(droot)
    plan_v0 = plan_archive(cfg, agents=["dsh"])
    res_v0 = run_archive(cfg, plan_v0, archive_root=tmp_path / "arch-v0", purge_source=False)
    msgs_v0 = [m for m, _ in iter_canonical_messages(Path(res_v0["archived"][0]["path"]), 0)]
    assert msgs_v0[0].tools[0].output == "V0_NESTED_OUT"

    # OpenCode live open-FD refusal (Linux)
    oc_db = cfg.providers["opencode"]
    oc_db.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(oc_db)
    conn.executescript(
        "CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);"
        "CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT);"
        "CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, data TEXT);"
    )
    conn.execute("INSERT INTO session VALUES('ses_fd', '/p', 'T', ?, ?)", (OLD_TS_MS, OLD_TS_MS))
    conn.commit()
    conn.close()
    _age_tree(oc_db.parent)

    if sys.platform.startswith("linux"):
        proc = _spawn_fd_holder(oc_db)
        try:
            p_oc = plan_archive(cfg, agents=["opencode"])
            assert len(p_oc.skipped_active) == 1
            assert "open by live process" in p_oc.skipped_active[0].active_reason
        finally:
            _stop_proc(proc)

