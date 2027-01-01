"""End-to-end tests for session deletion, restore, verify, batch actions, and storage maintenance."""
from __future__ import annotations

import dataclasses
import json
import os
import sqlite3
import time
from pathlib import Path

import orjson
import pytest
from fastapi.testclient import TestClient
from typer.testing import CliRunner

from sessiondex.api import create_app
from sessiondex.archive import (
    ensure_archive_root,
    read_ledger,
    write_bundle,
)
from sessiondex.archive.collectors import (
    ArchiveOptions,
    delete_sessions,
    plan_archive,
    plan_delete,
    run_archive,
)
from sessiondex.archive.format import CanonicalSessionInput
from sessiondex.cli import app as cli_app
from sessiondex.config import Config
from sessiondex.index import Index
from sessiondex.model import MessageRecord, SessionMeta
from sessiondex.scanner import scan

runner = CliRunner()


def _write_claude_jsonl(
    claude_dir: Path,
    sid: str,
    token: str,
    *,
    age_s: int = 7200,
    proj_slug: str = "-tmp-demo",
    cwd: str = "/tmp/demo",
) -> Path:
    p = claude_dir / "projects" / proj_slug / f"{sid}.jsonl"
    p.parent.mkdir(parents=True, exist_ok=True)
    lines = [
        orjson.dumps(
            {
                "type": "user",
                "timestamp": "2026-10-01T10:00:00Z",
                "cwd": cwd,
                "message": {"role": "user", "content": f"User prompt for {token}"},
            }
        ),
        orjson.dumps(
            {
                "type": "assistant",
                "timestamp": "2026-10-01T10:01:00Z",
                "cwd": cwd,
                "message": {
                    "id": f"msg_{sid[:8]}",
                    "role": "assistant",
                    "model": "claude-sonnet-4",
                    "content": [{"type": "text", "text": f"Assistant reply for {token}"}],
                },
            }
        ),
    ]
    p.write_bytes(b"\n".join(lines) + b"\n")
    ts = time.time() - age_s
    os.utime(p, (ts, ts))
    return p


def _env_for(
    cfg: Config,
    *,
    fake_home: Path,
    config_file: Path,
    archive_dir: Path,
) -> dict[str, str]:
    env = {
        "SESSIONDEX_FAKE_HOME": str(fake_home),
        "SESSIONDEX_CONFIG": str(config_file),
        "SESSIONDEX_INDEX": str(cfg.index_path),
        "SESSIONDEX_CACHE_DIR": str(cfg.cache_dir),
        "SESSIONDEX_ARCHIVE_DIR": str(archive_dir),
        "SESSIONDEX_NO_SERVICE_SYNC": "1",
    }
    for agent_name, path in cfg.providers.items():
        if agent_name == "zcode":
            env["SESSIONDEX_ZCODE_DB"] = str(path)
        elif agent_name == "opencode":
            env["SESSIONDEX_OPENCODE_DB"] = str(path)
        else:
            env[f"SESSIONDEX_{agent_name.upper()}_DIR"] = str(path)
    return env


def _apply_env(monkeypatch: pytest.MonkeyPatch, env: dict[str, str]) -> None:
    for k, v in env.items():
        monkeypatch.setenv(k, v)


def _make_sample_canonical(agent: str, sid: str, text: str = "hello") -> CanonicalSessionInput:
    t0 = 1_700_000_000_000
    meta = SessionMeta(
        agent=agent,
        session_id=sid,
        title=f"Title {sid}",
        cwd="/tmp/demo",
        file_path=f"/tmp/{sid}.jsonl",
        first_ts=t0,
        last_ts=t0 + 2000,
    )
    recs = [
        MessageRecord(
            agent=agent,
            session_id=sid,
            role="user",
            ts_ms=t0,
            text=f"Question {text}",
            cwd="/tmp/demo",
            locator={"kind": "jsonl", "path": f"/tmp/{sid}.jsonl", "line": 1},
        ),
        MessageRecord(
            agent=agent,
            session_id=sid,
            role="assistant",
            ts_ms=t0 + 2000,
            text=f"Answer {text}",
            model="claude-sonnet-4",
            cwd="/tmp/demo",
            locator={"kind": "jsonl", "path": f"/tmp/{sid}.jsonl", "line": 2},
        ),
    ]
    return CanonicalSessionInput(meta=meta, messages=recs)


# ---------------------------------------------------------------------------
# 1. Core Delete Engine: live, archive, dual-resident scopes, active, offline, stale
# ---------------------------------------------------------------------------


def test_delete_live_archived_dual_resident_active_offline_stale(
    cfg: Config, tmp_path: Path
):
    arch_dir = tmp_path / "archive"
    cold_dir = tmp_path / "cold_usb"
    cold_detached = tmp_path / "cold_usb_detached"
    ensure_archive_root(arch_dir, label="Primary", mount_id="pri-del-1")
    ensure_archive_root(cold_dir, label="Cold USB", removable=True, mount_id="cold-del-1")

    test_cfg = dataclasses.replace(
        cfg,
        archive_dir=arch_dir,
        archive_mounts={"cold": cold_dir},
    )

    claude_dir = test_cfg.provider_path("claude")
    assert claude_dir is not None

    sid_live_only = "aaaa1111-0000-0000-0000-000000000001"
    sid_arch_only = "bbbb2222-0000-0000-0000-000000000002"
    sid_dual_live = "cccc3333-0000-0000-0000-000000000003"
    sid_dual_arch = "dddd4444-0000-0000-0000-000000000004"
    sid_dual_both = "eeee5555-0000-0000-0000-000000000005"
    sid_active = "ffff6666-0000-0000-0000-000000000006"
    sid_stale = "12347777-0000-0000-0000-000000000007"
    sid_offline = "88889999-0000-0000-0000-000000000008"

    f_live = _write_claude_jsonl(claude_dir, sid_live_only, "LIVEONLY")
    f_arch_src = _write_claude_jsonl(claude_dir, sid_arch_only, "ARCHONLY")
    f_dual_live = _write_claude_jsonl(claude_dir, sid_dual_live, "DUALLIVE")
    f_dual_arch = _write_claude_jsonl(claude_dir, sid_dual_arch, "DUALARCH")
    f_dual_both = _write_claude_jsonl(claude_dir, sid_dual_both, "DUALBOTH")
    f_active = _write_claude_jsonl(claude_dir, sid_active, "ACTIVESESS", age_s=5)
    f_stale = _write_claude_jsonl(claude_dir, sid_stale, "STALEONLY")

    # Archive sid_arch_only (purge source), and 3 dual-resident sessions (keep source)
    p_purge = plan_archive(test_cfg, agents=["claude"], session_ids=[sid_arch_only])
    run_archive(test_cfg, p_purge, archive_root=arch_dir, purge_source=True)
    assert not f_arch_src.exists()

    p_dual = plan_archive(
        test_cfg,
        agents=["claude"],
        session_ids=[sid_dual_live, sid_dual_arch, sid_dual_both],
    )
    run_archive(test_cfg, p_dual, archive_root=arch_dir, purge_source=False)
    assert f_dual_live.is_file() and f_dual_arch.is_file() and f_dual_both.is_file()

    # Write one bundle onto removable cold mount
    write_bundle(cold_dir, "claude", [_make_sample_canonical("claude", sid_offline, "OFFLINE")], [])

    idx = Index(test_cfg.index_path)
    try:
        scan(idx, cfg=test_cfg)

        # Externally delete f_stale so it becomes a stale index entry
        f_stale.unlink()

        # 1. Live-only delete removes file & index row immediately
        dp1 = plan_delete(test_cfg, agents=["claude"], session_ids=[sid_live_only], idx=idx)
        assert len(dp1.items) == 1
        assert dp1.items[0].has_live is True and dp1.items[0].has_archive is False
        res1 = delete_sessions(test_cfg, dp1, idx=idx)
        assert res1["deleted_count"] == 1
        assert res1["live_deleted_count"] == 1
        assert not f_live.exists()
        assert idx.get_session("claude", sid_live_only) is None

        # 2. Archived-only delete unlinks .sdx bundle, writes ledger, removes index row
        dp2 = plan_delete(test_cfg, agents=["claude"], session_ids=[sid_arch_only], idx=idx)
        assert len(dp2.items) == 1
        assert dp2.items[0].has_live is False and dp2.items[0].has_archive is True
        bundle_path_2 = Path(dp2.items[0].archive_bundles[0].path)
        assert bundle_path_2.is_file()
        res2 = delete_sessions(test_cfg, dp2, idx=idx)
        assert res2["deleted_count"] == 1
        assert res2["archive_deleted_count"] == 1
        assert not bundle_path_2.exists()
        assert idx.get_session("claude", sid_arch_only) is None
        assert any(
            ev.get("event") == "session_deleted" and ev.get("root_session_id") == sid_arch_only
            for ev in read_ledger(arch_dir)
        )

        # 3. Dual-resident scope="live" deletes live file, preserves .sdx & archived index row
        dp3 = plan_delete(
            test_cfg, agents=["claude"], session_ids=[sid_dual_live], scope="live", idx=idx
        )
        assert len(dp3.items) == 1
        assert dp3.items[0].has_live is True and dp3.items[0].has_archive is True
        b3 = Path(dp3.items[0].archive_bundles[0].path)
        res3 = delete_sessions(test_cfg, dp3, idx=idx)
        assert res3["deleted_count"] == 1
        assert res3["deleted"][0]["surviving_storage"] == "archive"
        assert not f_dual_live.exists()
        assert b3.is_file()
        row3 = idx.get_session("claude", sid_dual_live)
        assert row3 is not None and row3["storage"] == "archive"

        # 4. Dual-resident scope="archive" deletes .sdx, preserves live file & restores storage="live"
        dp4 = plan_delete(
            test_cfg, agents=["claude"], session_ids=[sid_dual_arch], scope="archive", idx=idx
        )
        assert len(dp4.items) == 1
        b4 = Path(dp4.items[0].archive_bundles[0].path)
        res4 = delete_sessions(test_cfg, dp4, idx=idx)
        assert res4["deleted_count"] == 1
        assert res4["deleted"][0]["surviving_storage"] == "live"
        assert not b4.exists()
        assert f_dual_arch.is_file()
        row4 = idx.get_session("claude", sid_dual_arch)
        assert row4 is not None and row4["storage"] == "live"
        assert any(
            ev.get("event") == "bundle_deleted" and ev.get("root_session_id") == sid_dual_arch
            for ev in read_ledger(arch_dir)
        )

        # 5. Dual-resident scope="all" deletes BOTH live file and .sdx bundle
        dp5 = plan_delete(
            test_cfg, agents=["claude"], session_ids=[sid_dual_both], scope="all", idx=idx
        )
        assert len(dp5.items) == 1
        b5 = Path(dp5.items[0].archive_bundles[0].path)
        res5 = delete_sessions(test_cfg, dp5, idx=idx)
        assert res5["deleted_count"] == 1
        assert res5["deleted"][0]["live_deleted"] is True
        assert res5["deleted"][0]["archive_deleted"] is True
        assert not f_dual_both.exists() and not b5.exists()
        assert idx.get_session("claude", sid_dual_both) is None

        # 6. Active session is blocked in skipped_active
        dp_act = plan_delete(test_cfg, agents=["claude"], session_ids=[sid_active], idx=idx)
        assert len(dp_act.items) == 0 and len(dp_act.skipped_active) == 1
        assert f_active.is_file()

        # 7. Stale index entry is cleanly pruned without error
        dp_stale = plan_delete(test_cfg, agents=["claude"], session_ids=[sid_stale], idx=idx)
        assert len(dp_stale.items) == 1 and dp_stale.items[0].stale_index_only is True
        res_stale = delete_sessions(test_cfg, dp_stale, idx=idx)
        assert res_stale["stale_pruned_count"] == 1
        assert idx.get_session("claude", sid_stale) is None

        # 8. Detach removable mount -> offline_blocked, never mutated
        cold_dir.rename(cold_detached)
        try:
            dp_off = plan_delete(test_cfg, agents=["claude"], session_ids=[sid_offline], idx=idx)
            assert len(dp_off.items) == 0 and len(dp_off.offline_blocked) == 1
            assert dp_off.offline_blocked[0].offline_mount_id == "cold-del-1"
            assert idx.get_session("claude", sid_offline) is not None
        finally:
            cold_detached.rename(cold_dir)
    finally:
        idx.close()


# ---------------------------------------------------------------------------
# 2. SQLite (ZCode) Delete & Ghost-Session Prune Regression
# ---------------------------------------------------------------------------


def test_sqlite_zcode_delete_tree_and_prune_ghost_sessions(cfg: Config, tmp_path: Path):
    zcode_db = tmp_path / "zcode" / "cli" / "db" / "db.sqlite"
    zcode_db.parent.mkdir(parents=True, exist_ok=True)
    old_ms = int((time.time() - 7200) * 1000)

    conn = sqlite3.connect(str(zcode_db))
    conn.executescript(
        """
        PRAGMA journal_mode = WAL;
        PRAGMA foreign_keys = ON;
        CREATE TABLE session (
            id TEXT PRIMARY KEY,
            directory TEXT NOT NULL DEFAULT '',
            title TEXT NOT NULL DEFAULT '',
            task_type TEXT DEFAULT 'main',
            parent_id TEXT DEFAULT '',
            time_created INTEGER NOT NULL DEFAULT 0,
            time_updated INTEGER NOT NULL DEFAULT 0,
            time_deleted INTEGER DEFAULT NULL
        );
        CREATE TABLE message (
            id TEXT PRIMARY KEY,
            session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
            time_created INTEGER NOT NULL DEFAULT 0,
            data TEXT NOT NULL DEFAULT '{}'
        );
        CREATE TABLE part (
            id TEXT PRIMARY KEY,
            message_id TEXT NOT NULL REFERENCES message(id) ON DELETE CASCADE,
            session_id TEXT NOT NULL,
            sequence INTEGER NOT NULL DEFAULT 0,
            time_created INTEGER NOT NULL DEFAULT 0,
            data TEXT NOT NULL DEFAULT '{}'
        );
        """
    )
    sessions_seed = [
        ("z_root_1", "/tmp/proj", "Root Tree 1", "main", ""),
        ("z_sub_1", "/tmp/proj", "Child Subagent", "subagent_child", "z_root_1"),
        ("z_keep_2", "/tmp/proj", "Independent Keep", "main", ""),
    ]
    for sid, cwd, title, ttype, pid in sessions_seed:
        conn.execute(
            "INSERT INTO session(id, directory, title, task_type, parent_id, time_created, time_updated) VALUES(?,?,?,?,?,?,?)",
            (sid, cwd, title, ttype, pid, old_ms, old_ms),
        )
        mid = f"msg_{sid}"
        conn.execute(
            "INSERT INTO message(id, session_id, time_created, data) VALUES(?,?,?,?)",
            (mid, sid, old_ms, json.dumps({"role": "user", "time": {"created": old_ms}})),
        )
        conn.execute(
            "INSERT INTO part(id, message_id, session_id, sequence, time_created, data) VALUES(?,?,?,?,?,?)",
            (f"part_{sid}", mid, sid, 0, old_ms, json.dumps({"type": "text", "text": f"Hello {sid}"})),
        )
    conn.commit()
    conn.close()

    test_cfg = dataclasses.replace(
        cfg,
        providers={**cfg.providers, "zcode": zcode_db},
    )
    idx = Index(test_cfg.index_path)
    try:
        scan(idx, cfg=test_cfg, only=["zcode"])
        assert idx.get_session("zcode", "z_root_1") is not None
        assert idx.get_session("zcode", "z_sub_1") is not None
        assert idx.get_session("zcode", "z_keep_2") is not None

        # Delete via child subagent ID -> deletes entire tree (z_root_1 + z_sub_1), keeps z_keep_2
        dp = plan_delete(test_cfg, agents=["zcode"], session_ids=["z_sub_1"], idx=idx)
        assert len(dp.items) == 1
        assert dp.items[0].root_session_id == "z_root_1"
        assert dp.items[0].is_child_lookup is True
        assert set(dp.items[0].session_ids) == {"z_root_1", "z_sub_1"}

        res = delete_sessions(test_cfg, dp, idx=idx)
        assert res["deleted_count"] == 1
        assert idx.get_session("zcode", "z_root_1") is None
        assert idx.get_session("zcode", "z_sub_1") is None
        assert idx.get_session("zcode", "z_keep_2") is not None

        # Verify DB rows actually gone & compacted
        chk = sqlite3.connect(str(zcode_db))
        remaining = [r[0] for r in chk.execute("SELECT id FROM session").fetchall()]
        assert remaining == ["z_keep_2"]

        # Externally delete z_keep_2 from ZCode DB and run scan(prune=True) -> NO ghost row left!
        chk.execute("PRAGMA foreign_keys = ON")
        chk.execute("DELETE FROM session WHERE id = 'z_keep_2'")
        chk.commit()
        chk.close()

        scan(idx, cfg=test_cfg, only=["zcode"], prune=True)
        assert idx.get_session("zcode", "z_keep_2") is None
    finally:
        idx.close()


# ---------------------------------------------------------------------------
# 3. REST API: Single Delete, Verify, Restore, Batch Archive/Delete, Maintenance
# ---------------------------------------------------------------------------


def test_rest_api_delete_verify_restore_batch_and_maintenance(
    cfg: Config, tmp_path: Path
):
    arch_dir = tmp_path / "archive"
    cold_dir = tmp_path / "cold"
    cold_detached = tmp_path / "cold_detached"
    ensure_archive_root(arch_dir, label="Main Archive", mount_id="main-api-1")
    ensure_archive_root(cold_dir, label="Cold Disk", removable=True, mount_id="cold-api-1")

    test_cfg = dataclasses.replace(
        cfg,
        config_path=tmp_path / "config.toml",
        archive_dir=arch_dir,
        archive_mounts={"cold": cold_dir},
    )
    claude_dir = test_cfg.provider_path("claude")
    dsh_dir = test_cfg.provider_path("dsh")
    assert claude_dir is not None and dsh_dir is not None

    sid_del = "1010aaaa-1111-2222-3333-444455556666"
    sid_vr = "2020bbbb-1111-2222-3333-444455556666"
    sid_b1 = "3030cccc-1111-2222-3333-444455556666"
    sid_b2 = "4040dddd-1111-2222-3333-444455556666"
    sid_act = "5050eeee-1111-2222-3333-444455556666"
    sid_off = "6060ffff-1111-2222-3333-444455556666"

    f_del = _write_claude_jsonl(claude_dir, sid_del, "DELSINGLE")
    f_vr = _write_claude_jsonl(claude_dir, sid_vr, "VERIFYRESTORE")
    f_b1 = _write_claude_jsonl(claude_dir, sid_b1, "BATCHONE")
    f_b2 = _write_claude_jsonl(claude_dir, sid_b2, "BATCHTWO")
    f_act = _write_claude_jsonl(claude_dir, sid_act, "ACTIVEAPI", age_s=5)

    # Add a dsh upgrade backup cache for maintenance testing
    cache_dir = dsh_dir / "backups" / "upgrade-2026-10"
    cache_dir.mkdir(parents=True, exist_ok=True)
    (cache_dir / "sessions.tar").write_bytes(b"x" * 4096)

    # Add a bundle on cold mount + duplicate bundle on main & cold for dedup
    write_bundle(cold_dir, "claude", [_make_sample_canonical("claude", sid_off, "COLDOFF")], [])
    dup_canon = _make_sample_canonical("claude", "dup-api-sess-1", "DUPTOKEN")
    write_bundle(arch_dir, "claude", [dup_canon], [])
    write_bundle(cold_dir, "claude", [dup_canon], [])

    idx = Index(test_cfg.index_path)
    scan(idx, cfg=test_cfg)
    idx.close()

    client = TestClient(create_app(test_cfg))

    # 1. Single delete-plan (accepts short prefix)
    r_dp = client.get(f"/api/sessions/claude/{sid_del[:8]}/delete-plan")
    assert r_dp.status_code == 200, r_dp.text
    dp_data = r_dp.json()
    assert dp_data["eligible"] is True
    assert dp_data["has_live"] is True and dp_data["has_archive"] is False

    # 2. Cross-origin DELETE rejected with 403
    r_csrf = client.delete(
        f"/api/sessions/claude/{sid_del}",
        headers={"Origin": "https://evil.example"},
    )
    assert r_csrf.status_code == 403

    # 3. Active session DELETE returns 409 session_active
    r_act = client.delete(f"/api/sessions/claude/{sid_act}")
    assert r_act.status_code == 409
    assert r_act.json()["error"] == "session_active"
    assert f_act.is_file()

    # 4. Single DELETE removes live file & index row
    r_del = client.delete(f"/api/sessions/claude/{sid_del[:8]}")
    assert r_del.status_code == 200, r_del.text
    assert r_del.json()["ok"] is True
    assert r_del.json()["live_deleted"] is True
    assert not f_del.exists()
    assert client.get(f"/api/sessions/claude/{sid_del}").status_code == 404

    # 5. Archive sid_vr with purge_source=True -> verify -> restore-plan -> restore -> dual-resident delete(archive only)
    r_arc = client.post(f"/api/sessions/claude/{sid_vr}/archive", json={"purge_source": True})
    assert r_arc.status_code == 200, r_arc.text
    assert not f_vr.exists()

    r_ver = client.post(f"/api/sessions/claude/{sid_vr}/verify", json={"deep": True})
    assert r_ver.status_code == 200, r_ver.text
    assert r_ver.json()["ok"] is True
    assert len(r_ver.json()["bundle_sha256"]) == 64

    r_rp = client.get(f"/api/sessions/claude/{sid_vr}/restore-plan")
    assert r_rp.status_code == 200, r_rp.text
    assert r_rp.json()["restorable"] is True
    assert r_rp.json()["has_live"] is False

    r_res = client.post(f"/api/sessions/claude/{sid_vr}/restore", json={"force": False})
    assert r_res.status_code == 200, r_res.text
    assert r_res.json()["ok"] is True
    assert f_vr.is_file()

    # Now sid_vr is dual-resident; deleting scope="archive" keeps live file & flips storage back to live
    r_dp_dual = client.get(f"/api/sessions/claude/{sid_vr}/delete-plan")
    assert r_dp_dual.status_code == 200
    assert r_dp_dual.json()["has_live"] is True and r_dp_dual.json()["has_archive"] is True

    r_del_arch = client.post(
        f"/api/sessions/claude/{sid_vr}/delete", json={"scope": "archive"}
    )
    assert r_del_arch.status_code == 200, r_del_arch.text
    assert r_del_arch.json()["archive_deleted"] is True
    assert r_del_arch.json()["surviving_storage"] == "live"
    assert f_vr.is_file()
    r_det = client.get(f"/api/sessions/claude/{sid_vr}")
    assert r_det.status_code == 200 and r_det.json()["storage"] == "live"

    # 6. Batch archive-plan + batch archive + batch delete-plan + batch delete
    batch_refs = [
        {"agent": "claude", "session_id": sid_b1},
        {"agent": "claude", "session_id": sid_b2},
        {"agent": "claude", "session_id": sid_act},
    ]
    r_bap = client.post("/api/sessions/batch/archive-plan", json={"sessions": batch_refs})
    assert r_bap.status_code == 200, r_bap.text
    assert r_bap.json()["tree_count"] == 2
    assert len(r_bap.json()["skipped_active"]) == 1

    r_ba = client.post(
        "/api/sessions/batch/archive",
        json={"sessions": batch_refs, "purge_source": False},
    )
    assert r_ba.status_code == 200, r_ba.text
    assert r_ba.json()["archived_count"] == 2
    assert f_b1.is_file() and f_b2.is_file()

    r_bdp = client.post(
        "/api/sessions/batch/delete-plan",
        json={"sessions": batch_refs, "scope": "all"},
    )
    assert r_bdp.status_code == 200, r_bdp.text
    assert r_bdp.json()["tree_count"] == 2
    assert r_bdp.json()["has_dual_resident"] is True
    assert len(r_bdp.json()["skipped_active"]) == 1

    r_bd = client.post(
        "/api/sessions/batch/delete",
        json={"sessions": batch_refs, "scope": "all"},
    )
    assert r_bd.status_code == 200, r_bd.text
    assert r_bd.json()["deleted_count"] == 2
    assert not f_b1.exists() and not f_b2.exists()
    assert f_act.is_file()

    # 7. Maintenance: caches, dedup, ledger, compact-index
    r_caches = client.get("/api/maintenance/caches")
    assert r_caches.status_code == 200
    assert r_caches.json()["count"] >= 1
    cache_id = r_caches.json()["items"][0]["id"]

    r_clean = client.post("/api/maintenance/caches/clean", json={"ids": [cache_id]})
    assert r_clean.status_code == 200, r_clean.text
    assert r_clean.json()["cleaned_count"] == 1
    assert not cache_dir.exists()

    r_dd_pre = client.get("/api/maintenance/dedup")
    assert r_dd_pre.status_code == 200
    assert len(r_dd_pre.json()["exact_duplicates"]) == 1

    r_dd_app = client.post("/api/maintenance/dedup")
    assert r_dd_app.status_code == 200, r_dd_app.text
    assert r_dd_app.json()["removed_count"] == 1

    r_led = client.get("/api/maintenance/ledger")
    assert r_led.status_code == 200
    ev_types = {e["event"] for e in r_led.json()["items"]}
    assert {"archived", "restored", "bundle_deleted", "session_deleted", "dedup_removed"} <= ev_types

    r_led_filt = client.get("/api/maintenance/ledger?event=restored")
    assert r_led_filt.status_code == 200
    assert all(e["event"] == "restored" for e in r_led_filt.json()["items"])

    r_cmp = client.post("/api/maintenance/compact-index")
    assert r_cmp.status_code == 200, r_cmp.text
    assert r_cmp.json()["ok"] is True
    assert r_cmp.json()["size_after"] > 0

    # 8. Detach cold mount -> DELETE returns 503 archive_offline
    cold_dir.rename(cold_detached)
    try:
        r_off = client.delete(f"/api/sessions/claude/{sid_off}")
        assert r_off.status_code == 503, r_off.text
        assert r_off.json()["error"] == "archive_offline"
    finally:
        cold_detached.rename(cold_dir)


# ---------------------------------------------------------------------------
# 4. CLI: `sessiondex delete` & `sessiondex archive ledger`
# ---------------------------------------------------------------------------


def test_cli_delete_and_archive_ledger(
    cfg: Config, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
):
    fake_home = tmp_path / "fake_home"
    fake_home.mkdir(parents=True, exist_ok=True)
    cfg_file = tmp_path / "config.toml"
    arch_dir = tmp_path / "archive"
    ensure_archive_root(arch_dir, label="CLI Arch", mount_id="cli-del-1")
    test_cfg = dataclasses.replace(
        cfg,
        config_path=cfg_file,
        archive_dir=arch_dir,
    )
    _apply_env(
        monkeypatch,
        _env_for(test_cfg, fake_home=fake_home, config_file=cfg_file, archive_dir=arch_dir),
    )

    claude_dir = test_cfg.provider_path("claude")
    assert claude_dir is not None
    sid_one = "7777aaaa-1111-2222-3333-444455556666"
    sid_two = "8888bbbb-1111-2222-3333-444455556666"
    f_one = _write_claude_jsonl(claude_dir, sid_one, "CLIDEL1", age_s=86400 * 5)
    f_two = _write_claude_jsonl(claude_dir, sid_two, "CLIDEL2", age_s=86400 * 10)

    idx = Index(test_cfg.index_path)
    scan(idx, cfg=test_cfg)
    idx.close()

    # 1. Bare `sessiondex delete` without target or filters is refused (exit 2)
    r_bare = runner.invoke(cli_app, ["delete"])
    assert r_bare.exit_code == 2

    # 2. Dry-run preview with short prefix leaves file untouched
    r_dry = runner.invoke(cli_app, ["delete", sid_one[:8], "--dry-run", "--json"])
    assert r_dry.exit_code == 0, r_dry.output
    dry_payload = json.loads(r_dry.stdout)
    assert dry_payload["dry_run"] is True
    assert len(dry_payload["items"]) == 1
    assert dry_payload["items"][0]["root_session_id"] == sid_one
    assert f_one.is_file()

    # 3. Non-interactive delete without --yes refuses (exit 2) and prints bold red warning
    r_no_yes = runner.invoke(cli_app, ["delete", sid_one[:8]])
    assert r_no_yes.exit_code == 2
    assert "PERMANENT DELETION" in r_no_yes.output
    assert "--yes" in r_no_yes.output
    assert f_one.is_file()

    # 4. Delete single session with prefix + --yes + --json
    r_yes = runner.invoke(cli_app, ["delete", sid_one[:8], "--yes", "--json"])
    assert r_yes.exit_code == 0, r_yes.output
    del_payload = json.loads(r_yes.stdout)
    assert del_payload["deleted_count"] == 1
    assert not f_one.exists()
    idx2 = Index(test_cfg.index_path)
    assert idx2.get_session("claude", sid_one) is None
    assert idx2.get_session("claude", sid_two) is not None
    idx2.close()

    # 5. Filter-based delete (--agent claude --older-than 3d --yes) deletes sid_two
    r_filt = runner.invoke(
        cli_app, ["delete", "--agent", "claude", "--older-than", "3d", "--yes", "--json"]
    )
    assert r_filt.exit_code == 0, r_filt.output
    assert json.loads(r_filt.stdout)["deleted_count"] == 1
    assert not f_two.exists()

    # 6. `sessiondex archive ledger` shows session_deleted events
    r_led = runner.invoke(cli_app, ["archive", "ledger", "--json"])
    assert r_led.exit_code == 0, r_led.output
    led_data = json.loads(r_led.stdout)
    assert led_data["total"] >= 2
    assert led_data["by_event"].get("session_deleted", 0) >= 2

    r_led_tbl = runner.invoke(cli_app, ["archive", "ledger", "--event", "session_deleted"])
    assert r_led_tbl.exit_code == 0, r_led_tbl.output
    assert "session_deleted" in r_led_tbl.output
