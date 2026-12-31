"""Comprehensive Wave 2 integration tests for `.sdx` archive core wiring.

Covers:
- Schema v6 creation, columns/indexes, and migration from v5
- Config `[archive]` & `[archive.mounts]` TOML/fallback/env loading & user-confirmed defaults
- Archiving sessions -> scanner.scan -> unified FTS5 search (`storage=all|live|archived`)
- O(1) deep FTS5 snippet regeneration via `sdx` `context_text` & thin-index caps
- Full `reader` & `exporter` (markdown/html/json/jsonl/text/outline) after deleting live files
- Offline cold mount protection (`scan --prune` + `scan --full --agent`, graceful search,
  `ArchiveOfflineError` on full read, re-attach recovery, online-only pruning)
- Live vs Archive and Archive vs Archive collision precedence
- Mount path relocation with zero re-indexing
- Zero-orphan in-place `rebind_session_to_archive` and `check_relocated_session` stubs
"""
from __future__ import annotations

import dataclasses
import os
import sqlite3
import time
import zipfile
from pathlib import Path

import orjson
import pytest

from sessiondex import config as config_mod, exporter, reader, search as search_mod
from sessiondex.archive import (
    ArchiveOfflineError,
    CanonicalSessionInput,
    RawEntry,
    append_ledger,
    ensure_archive_root,
    write_bundle,
)
from sessiondex.config import (
    Config,
    _default_archive_dir,
    _parse_toml_fallback,
    get_config_entry,
    inspect_config,
    load_config,
    render_default_config,
    set_archive_mount,
    set_config_value,
    unset_archive_mount,
    unset_config_value,
)
from sessiondex.index import SCHEMA_VERSION, Index, message_key
from sessiondex.model import MessageRecord, SessionMeta, ToolCall, UsageStats
from sessiondex.provider import (
    build_archive_provider,
    build_providers,
    provider_for_locator,
    provider_for_session,
)
from sessiondex.scanner import prune_missing_sources, scan

T_BASE = 1760000000000  # 2025-10-09 UTC


def _make_sample_session(
    *,
    agent: str = "claude",
    session_id: str = "arch-sess-0001",
    title: str = "Archived Performance Audit",
    cwd: str = "/home/user/arch-proj",
    first_ts: int = T_BASE,
    messages: list[MessageRecord] | None = None,
) -> CanonicalSessionInput:
    if messages is None:
        long_text = (
            "Detailed architecture review. "
            + ("filler text padding " * 160)
            + "Tail keyword SDXTAIL9f2a appears far beyond TEXT_CAP."
        )
        long_output = (
            "HEADOUT1111 start\n"
            + ("x" * 1600)
            + "\nDEEPTOOLOUT4c8e deep inside tool output\n"
            + ("z" * 200)
        )
        messages = [
            MessageRecord(
                agent=agent,
                session_id=session_id,
                ts_ms=first_ts,
                role="user",
                text="Please audit the archive pipeline ARCHKEY771",
                cwd=cwd,
            ),
            MessageRecord(
                agent=agent,
                session_id=session_id,
                ts_ms=first_ts + 5000,
                role="assistant",
                text=long_text,
                reasoning="Checking frame offsets and Zstd integrity THINKKEY882",
                model="claude-arch-test",
                cwd=cwd,
                tools=[
                    ToolCall(
                        name="Bash",
                        input_summary="pytest -q archive",
                        input={"command": "pytest -q archive"},
                        output=long_output,
                        call_id="call_arch_1",
                    )
                ],
                usage=UsageStats(
                    input_tokens=1000,
                    fresh_input_tokens=200,
                    cache_read_tokens=800,
                    output_tokens=150,
                    cost_usd=0.012,
                ),
            ),
        ]
    last_ts = max((m.ts_ms for m in messages), default=first_ts)
    meta = SessionMeta(
        agent=agent,
        session_id=session_id,
        title=title,
        cwd=cwd,
        first_ts=first_ts,
        last_ts=last_ts,
    )
    return CanonicalSessionInput(meta=meta, messages=messages)


def _archive_cfg(
    tmp_path: Path,
    *,
    archive_dir: Path | None = None,
    archive_mounts: dict[str, Path] | None = None,
    providers: dict[str, Path] | None = None,
    index_tool_output_cap: int = 0,
    store_excerpt_cap: int = 0,
) -> Config:
    return Config(
        index_path=tmp_path / "index" / "index.sqlite",
        cache_dir=tmp_path / "cache",
        host="127.0.0.1",
        port=0,
        token=None,
        scan_interval=0,
        providers=providers or {},
        archive_dir=archive_dir,
        archive_mounts=dict(archive_mounts or {}),
        archive_index_tool_output_cap=index_tool_output_cap,
        archive_store_excerpt_cap=store_excerpt_cap,
    )


# ---------------------------------------------------------------------------
# 1. Schema v6 creation & migration from v5
# ---------------------------------------------------------------------------


def test_schema_v6_creation_and_migration_from_v5(tmp_path):
    assert SCHEMA_VERSION == 6
    db = tmp_path / "v5.sqlite"
    conn = sqlite3.connect(db)
    conn.executescript(
        """
        CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
        INSERT INTO meta VALUES('schema_version', '5');
        CREATE TABLE sessions(
          id INTEGER PRIMARY KEY, agent TEXT NOT NULL, session_id TEXT NOT NULL,
          title TEXT NOT NULL DEFAULT ''
        );
        INSERT INTO sessions VALUES(1, 'claude', 'old-v5-session', 'Legacy');
        CREATE TABLE sources(
          path TEXT PRIMARY KEY, agent TEXT NOT NULL, session_key TEXT NOT NULL,
          size INTEGER NOT NULL, mtime_ns INTEGER NOT NULL, state TEXT NOT NULL DEFAULT '{}'
        );
        CREATE TABLE messages(id INTEGER PRIMARY KEY, agent TEXT NOT NULL);
        """
    )
    conn.commit()
    conn.close()

    idx = Index(db)
    try:
        assert idx.rebuilt_on_open is True
        assert idx.get_meta("schema_version") == "6"
        assert idx.conn.execute("SELECT COUNT(*) FROM sessions").fetchone()[0] == 0

        sess_cols = {r["name"] for r in idx.conn.execute("PRAGMA table_info(sessions)")}
        assert {
            "storage",
            "archive_mount",
            "archive_relpath",
            "archived_at",
            "source_host",
            "root_session_id",
            "content_sha256",
        } <= sess_cols

        src_cols = {r["name"] for r in idx.conn.execute("PRAGMA table_info(sources)")}
        assert {"storage", "mount_id"} <= src_cols

        mount_cols = {r["name"] for r in idx.conn.execute("PRAGMA table_info(archive_mounts)")}
        assert {"mount_id", "label", "root_path", "removable", "online", "last_seen_ts"} <= mount_cols

        indexes = {
            r["name"]
            for r in idx.conn.execute("SELECT name FROM sqlite_master WHERE type='index'")
        }
        assert {"idx_sessions_storage", "idx_sessions_mount", "idx_sessions_root"} <= indexes

        # sdx message_key format
        rec = MessageRecord(
            agent="claude",
            session_id="s-123",
            ts_ms=T_BASE,
            role="user",
            locator={
                "kind": "sdx",
                "mount_id": "m1",
                "relpath": "claude/2025/10/x.sdx",
                "session_idx": 0,
                "session_id": "s-123",
                "seq": 7,
                "frame": 0,
                "line_in_frame": 7,
            },
        )
        assert message_key(rec) == "sdx:claude:s-123:7"
    finally:
        idx.close()


# ---------------------------------------------------------------------------
# 2. Config [archive] & [archive.mounts], fallback parser, env, defaults
# ---------------------------------------------------------------------------


def test_archive_config_defaults_toml_fallback_and_editing(tmp_path, monkeypatch):
    home = tmp_path / "home"
    home.mkdir()
    for var in (
        "SESSIONDEX_CONFIG",
        "SESSIONDEX_ARCHIVE_DIR",
        "SESSIONDEX_ARCHIVE_MOUNTS",
        "SESSIONDEX_ARCHIVE_COMPRESSION_LEVEL",
        "SESSIONDEX_ARCHIVE_FRAME_TARGET_KB",
        "SESSIONDEX_ARCHIVE_INCLUDE_ANTIGRAVITY_DB",
        "SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS",
        "SESSIONDEX_ARCHIVE_INCLUDE_KIMI_SERVER_EVENTS",
        "SESSIONDEX_ARCHIVE_INDEX_TOOL_OUTPUT_CAP",
        "SESSIONDEX_ARCHIVE_STORE_EXCERPT_CAP",
    ):
        monkeypatch.delenv(var, raising=False)
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(home))
    cfg_file = tmp_path / "config.toml"
    monkeypatch.setenv("SESSIONDEX_CONFIG", str(cfg_file))

    # User-confirmed defaults
    cfg0 = load_config(cfg_file)
    assert cfg0.archive_include_antigravity_db is False
    assert cfg0.archive_include_opencode_events is False
    assert cfg0.archive_include_kimi_server_events is False
    assert cfg0.archive_compression_level == 6
    assert cfg0.archive_frame_target_kb == 1024
    assert cfg0.archive_index_tool_output_cap == 0
    assert cfg0.archive_store_excerpt_cap == 0
    assert cfg0.effective_archive_dir() == home / ".local" / "share" / "sessiondex" / "archive"
    assert cfg0.archive_mounts == {}

    # Default config template documents [archive] & [archive.mounts] with confirmed defaults
    rendered = render_default_config()
    assert "[archive]" in rendered
    assert "[archive.mounts]" in rendered
    assert "include_antigravity_db = false" in rendered
    assert "include_opencode_events = false" in rendered
    assert "include_kimi_server_events = false" in rendered

    # Platform default archive dirs (POSIX XDG_DATA_HOME & Windows LOCALAPPDATA)
    monkeypatch.delenv("SESSIONDEX_FAKE_HOME", raising=False)
    monkeypatch.setenv("XDG_DATA_HOME", str(tmp_path / "xdg_data"))
    assert _default_archive_dir(home, "linux") == tmp_path / "xdg_data" / "sessiondex" / "archive"
    monkeypatch.setenv("LOCALAPPDATA", str(tmp_path / "LocalAppData"))
    assert _default_archive_dir(home, "win32") == tmp_path / "LocalAppData" / "sessiondex" / "archive"
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(home))

    # [archive] & [archive.mounts] TOML loading + Python 3.10 fallback parser
    toml_text = (
        "[archive]\n"
        'dir = "~/my-archives"\n'
        "compression_level = 9\n"
        "frame_target_kb = 512\n"
        "include_antigravity_db = true\n"
        "include_opencode_events = false\n"
        "include_kimi_server_events = true\n"
        "index_tool_output_cap = 16384\n"
        "store_excerpt_cap = 1024\n\n"
        "[archive.mounts]\n"
        'cold_hdd = "~/cold-hdd"\n'
        'usb_bak = "/mnt/usb/archive"\n'
    )
    cfg_file.write_text(toml_text, encoding="utf-8")

    # Verify fallback parser handles [archive.mounts] AND multi-line string arrays
    fb_dict = _parse_toml_fallback(toml_text)
    assert fb_dict["archive"]["compression_level"] == 9
    assert fb_dict["archive"]["mounts"]["cold_hdd"] == "~/cold-hdd"
    fb_arr = _parse_toml_fallback(
        "[archive]\n"
        "mounts = [\n"
        '  "~/cold-1", # first drive\n'
        '  "/mnt/cold-2",\n'
        "]\n"
    )
    assert fb_arr["archive"]["mounts"] == ["~/cold-1", "/mnt/cold-2"]

    cfg1 = load_config(cfg_file)
    assert cfg1.effective_archive_dir() == home / "my-archives"
    assert cfg1.archive_compression_level == 9
    assert cfg1.archive_frame_target_kb == 512
    assert cfg1.archive_include_antigravity_db is True
    assert cfg1.archive_include_opencode_events is False
    assert cfg1.archive_include_kimi_server_events is True
    assert cfg1.archive_index_tool_output_cap == 16384
    assert cfg1.archive_store_excerpt_cap == 1024
    assert cfg1.archive_mounts == {
        "cold_hdd": home / "cold-hdd",
        "usb_bak": Path("/mnt/usb/archive"),
    }

    # [archive] mounts = [...] string-array config file works too
    arr_cfg_file = tmp_path / "arr_config.toml"
    arr_cfg_file.write_text(
        '[archive]\nmounts = ["~/cold-a", "/tmp/cold-b"]\n', encoding="utf-8"
    )
    cfg_arr = load_config(arr_cfg_file)
    assert set(cfg_arr.archive_mounts.values()) == {home / "cold-a", Path("/tmp/cold-b")}

    # Single-key config edit / inspect / unset & mount helpers
    set_config_value("archive.compression_level", "12", config_path=cfg_file)
    assert get_config_entry("archive.compression_level", config_path=cfg_file)["value"] == 12
    set_config_value("archive.include_antigravity_db", "false", config_path=cfg_file)
    assert get_config_entry("archive.include_antigravity_db", config_path=cfg_file)["value"] is False
    with pytest.raises(ValueError):
        set_config_value("archive.compression_level", 99, config_path=cfg_file)
    with pytest.raises(ValueError):
        set_config_value("archive.frame_target_kb", 16, config_path=cfg_file)

    unset_res = unset_config_value("archive.compression_level", config_path=cfg_file)
    assert unset_res["existed"] is True and unset_res["value"] == 6

    set_archive_mount("nas_cold", "/srv/nas/sdx", config_path=cfg_file)
    assert load_config(cfg_file).archive_mounts["nas_cold"] == Path("/srv/nas/sdx")
    un_m = unset_archive_mount("nas_cold", config_path=cfg_file)
    assert un_m["existed"] is True and "nas_cold" not in load_config(cfg_file).archive_mounts

    info = inspect_config(cfg_file)
    assert info["archive"]["include_antigravity_db"] is False
    assert info["archive"]["compression_level"] == 6
    assert any(e["key"] == "archive.dir" for e in info["entries"])

    # Env var overrides (including SESSIONDEX_ARCHIVE_MOUNTS with pathsep & commas)
    m_a = tmp_path / "env_dira"
    m_b = tmp_path / "env_dirb"
    monkeypatch.setenv("SESSIONDEX_ARCHIVE_DIR", str(tmp_path / "env_primary"))
    monkeypatch.setenv(
        "SESSIONDEX_ARCHIVE_MOUNTS", f"alpha={m_a}{os.pathsep}{m_b},gamma={m_a}"
    )
    monkeypatch.setenv("SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS", "true")
    cfg_env = load_config(cfg_file)
    assert cfg_env.effective_archive_dir() == tmp_path / "env_primary"
    assert cfg_env.archive_include_opencode_events is True
    assert cfg_env.archive_mounts["alpha"] == m_a
    assert m_b in cfg_env.archive_mounts.values()

    # Drive-letter preservation inside POSIX colon splitting
    win_parsed = config_mod._parse_archive_mounts_env(r"win=C:/Backups/sdx,other=D:\Cold")
    assert str(win_parsed["win"]) == "C:/Backups/sdx"
    assert str(win_parsed["other"]) == r"D:\Cold"

    # resolved_archive_mounts deduplicates identical paths and marks primary vs removable
    ensure_archive_root(tmp_path / "env_primary", label="Primary", mount_id="primary-01")
    ensure_archive_root(m_a, label="Alpha Cold", mount_id="alpha-01", removable=True)
    mounts = cfg_env.resolved_archive_mounts()
    by_id = {m.mount_id: m for m in mounts}
    assert by_id["primary-01"].primary is True
    assert by_id["primary-01"].online is True
    assert by_id["alpha-01"].removable is True
    assert by_id["alpha-01"].online is True
    # Duplicate path "gamma" pointing to m_a was deduplicated
    assert len([m for m in mounts if m.root_path.resolve(strict=False) == m_a.resolve(strict=False)]) == 1


# ---------------------------------------------------------------------------
# 3 & 4 & 5. Archive -> Scan -> Unified Search, Deep Snippets, Reader, Exporter
# ---------------------------------------------------------------------------


def test_archive_scan_search_deep_snippets_reader_and_exporter(cfg, built, tmp_path):
    primary_arch = tmp_path / "primary_archive"
    mount = ensure_archive_root(primary_arch, label="Local SSD", mount_id="ssd-main-01")

    # Write a synthetic archived Claude session with long tail + long tool output + raw artifact
    sample = _make_sample_session(
        agent="claude",
        session_id="arch-claude-9001",
        title="Archived Claude Perf",
        cwd="/home/user/arch-proj",
    )
    bundle_res = write_bundle(
        primary_arch,
        "claude",
        [sample],
        [
            RawEntry(
                relpath="projects/-home-user-arch-proj/arch-claude-9001.jsonl",
                data=b'{"type":"user","text":"raw backup"}\n',
                category="transcript",
            ),
            RawEntry(
                relpath="notes/report.md",
                data=b"# Archived Report\nAll checks passed.\n",
                category="sidecar",
            ),
        ],
        source_host="cloud-box-01",
    )

    test_cfg = dataclasses.replace(cfg, archive_dir=primary_arch)
    idx = Index(test_cfg.index_path)
    try:
        # 1. Unified scan indexes both live fixtures AND archived bundle
        stats = scan(idx, cfg=test_cfg)
        assert stats.archive["mounts_online"] == 1
        assert stats.archive["sources_scanned"] == 1
        assert stats.archive["messages"] == 2
        assert stats.total_messages >= 2

        # Incremental scan skips unchanged .sdx bundle
        stats2 = scan(idx, cfg=test_cfg)
        assert stats2.archive["sources_scanned"] == 0
        assert stats2.archive["sources_skipped"] == 1

        # 2. Storage filters: all | live | archived | archive
        all_sess = search_mod.search_sessions(idx, storage="all", limit=100)
        live_sess = search_mod.search_sessions(idx, storage="live", limit=100)
        arch_sess = search_mod.search_sessions(idx, storage="archived", limit=100)
        arch_sess2 = search_mod.search_sessions(idx, storage="archive", limit=100)

        assert arch_sess["total"] == 1
        assert arch_sess2["total"] == 1
        assert all_sess["total"] == live_sess["total"] + arch_sess["total"]

        arow = arch_sess["items"][0]
        assert arow["agent"] == "claude"
        assert arow["session_id"] == "arch-claude-9001"
        assert arow["storage"] == "archive"
        assert arow["archive_mount"] == mount.mount_id
        assert arow["source_host"] == "cloud-box-01"
        assert arow["archived_at"] > 0
        assert arow["archive_online"] is True

        # Live sessions default to storage="live", archive_online=True
        assert all(s["storage"] == "live" and s["archive_online"] is True for s in live_sess["items"])

        # Invalid storage filter raises ValueError
        with pytest.raises(ValueError):
            search_mod.search_messages(idx, "ARCHKEY771", storage="bogus")

        # Aggregations respect storage filter
        assert [a["agent"] for a in search_mod.list_agents(idx, storage="archived")] == ["claude"]
        assert any(m["model"] == "claude-arch-test" for m in search_mod.list_models(idx, storage="archived"))
        assert not any(m["model"] == "claude-arch-test" for m in search_mod.list_models(idx, storage="live"))
        assert [w["cwd"] for w in search_mod.list_workspaces(idx, storage="archived")] == ["/home/user/arch-proj"]
        assert any(t["tool"] == "Bash" for t in search_mod.list_tools(idx, storage="archived"))
        ins_arch = search_mod.get_insights(idx, storage="archived")
        assert [a["agent"] for a in ins_arch["agents"]] == ["claude"]

        # 3. Deep FTS5 snippet regeneration via O(1) sdx context_text (NO live files exist!)
        tail_hits = search_mod.search_messages(idx, "SDXTAIL9f2a", storage="archived", cfg=test_cfg)
        assert tail_hits["total"] == 1
        assert "<mark>SDXTAIL9f2a</mark>" in tail_hits["items"][0]["snippet"]
        assert tail_hits["items"][0]["snippet"].startswith("[source]")
        assert tail_hits["items"][0]["session"]["storage"] == "archive"
        assert tail_hits["items"][0]["session"]["archive_online"] is True

        tool_hits = search_mod.search_messages(idx, "DEEPTOOLOUT4c8e", storage="archived", cfg=test_cfg)
        assert tool_hits["total"] == 1
        assert "<mark>DEEPTOOLOUT4c8e</mark>" in tool_hits["items"][0]["snippet"]

        sess_hits = search_mod.search_sessions(idx, "SDXTAIL9f2a", storage="archived", cfg=test_cfg)
        assert sess_hits["total"] == 1
        assert "<mark>SDXTAIL9f2a</mark>" in sess_hits["items"][0]["best_snippet"]
        assert sess_hits["items"][0]["archive_online"] is True

        # 4. Provider dispatchers
        db_row = idx.get_session("claude", "arch-claude-9001")
        assert db_row is not None
        assert provider_for_session(db_row, cfg=test_cfg).kind == "sdx"
        assert provider_for_locator("claude", tail_hits["items"][0]["locator"], cfg=test_cfg).kind == "sdx"
        assert build_archive_provider(test_cfg) is not None

        # 5. Full reader & exporter work seamlessly with ZERO live source files
        read_res = reader.session_messages(
            idx, "claude", "arch-claude-9001", include_raw=True, cfg=test_cfg
        )
        assert read_res is not None
        assert read_res["total"] == 2
        assert read_res["session"]["storage"] == "archive"
        assert read_res["session"]["archive_mount"] == mount.mount_id
        assert read_res["session"]["source_host"] == "cloud-box-01"
        assert read_res["session"]["archive_online"] is True
        assert "SDXTAIL9f2a" in read_res["messages"][1]["text"]
        assert read_res["messages"][1]["raw"]["seq"] == 1

        # around_message_id works with sdx msg_key
        mid = tail_hits["items"][0]["id"]
        around_res = reader.session_messages(
            idx, "claude", "arch-claude-9001", around_message_id=mid, context=0, cfg=test_cfg
        )
        assert around_res is not None and around_res["returned"] == 1
        assert "SDXTAIL9f2a" in around_res["messages"][0]["text"]

        # read_raw works via O(1) sdx locator
        raw_rec = reader.read_raw("claude", tail_hits["items"][0]["locator"], cfg=test_cfg)
        assert raw_rec["seq"] == 1
        assert "SDXTAIL9f2a" in raw_rec["text"]

        # All exporter formats (markdown, html, json, jsonl, text, outline)
        ext = exporter.extract_session(
            idx, "claude", "arch-claude-9001", parts="full", cfg=test_cfg
        )
        assert ext is not None
        assert ext["session"]["storage"] == "archive"
        assert ext["session"]["archive_online"] is True
        assert "DEEPTOOLOUT4c8e" in ext["messages"][1]["tools"][0]["output"]

        for fmt in ("markdown", "html", "json", "jsonl", "text", "outline"):
            exp = exporter.export_session(
                idx, "claude", "arch-claude-9001", fmt=fmt, parts="full", cfg=test_cfg
            )
            assert exp is not None
            assert exp["format"] == fmt
            assert exp["bytes"] > 0
            if fmt != "outline":
                assert "SDXTAIL9f2a" in exp["content"]
            else:
                assert "Archived Claude Perf" in exp["content"]

        # archive_only=True skips live providers
        idx_arch_only = Index(tmp_path / "arch_only.sqlite")
        try:
            st_only = scan(idx_arch_only, cfg=test_cfg, archive_only=True)
            assert st_only.agents == {}
            assert st_only.archive["sessions"] == 1
            assert search_mod.search_sessions(idx_arch_only)["total"] == 1
        finally:
            idx_arch_only.close()

        assert bundle_res.path.is_file()
    finally:
        idx.close()


def test_archive_thin_index_caps(tmp_path):
    arch_root = tmp_path / "thin_archive"
    ensure_archive_root(arch_root, label="Thin SSD", mount_id="thin-01")
    sample = _make_sample_session(agent="claude", session_id="thin-sess-1")
    write_bundle(arch_root, "claude", [sample], [])

    cfg_thin = _archive_cfg(
        tmp_path,
        archive_dir=arch_root,
        index_tool_output_cap=64,
        store_excerpt_cap=40,
    )
    idx = Index(cfg_thin.index_path)
    try:
        scan(idx, cfg=cfg_thin)
        rows = idx.conn.execute("SELECT text, tools FROM messages ORDER BY ts_ms ASC").fetchall()
        assert len(rows) == 2
        # Stored excerpt capped at 40 chars
        assert len(rows[1]["text"]) <= 40
        # Full text STILL indexed in FTS5 and deep snippet regenerated from .sdx
        hits = search_mod.search_messages(idx, "SDXTAIL9f2a", cfg=cfg_thin)
        assert hits["total"] == 1
        assert "<mark>SDXTAIL9f2a</mark>" in hits["items"][0]["snippet"]
        # Tool output within 64 chars IS indexed, beyond 64 chars is NOT indexed
        assert search_mod.search_messages(idx, "HEADOUT1111", cfg=cfg_thin)["total"] == 1
        assert search_mod.search_messages(idx, "DEEPTOOLOUT4c8e", cfg=cfg_thin)["total"] == 0
    finally:
        idx.close()


# ---------------------------------------------------------------------------
# 6. Offline cold mount lifecycle & online-only pruning
# ---------------------------------------------------------------------------


def test_offline_cold_mount_protection_and_reattach(tmp_path):
    primary_dir = tmp_path / "primary"
    cold_dir = tmp_path / "cold_drive"
    cold_unplugged = tmp_path / "cold_drive_unplugged"

    ensure_archive_root(primary_dir, label="Primary SSD", mount_id="primary-ssd")
    ensure_archive_root(cold_dir, label="Cold USB HDD", mount_id="cold-usb-01", removable=True)

    hot_sample = _make_sample_session(
        agent="claude", session_id="hot-sess-1", title="Hot Archived"
    )
    cold_sample = _make_sample_session(
        agent="claude",
        session_id="cold-sess-1",
        title="Cold USB Session",
        messages=[
            MessageRecord(
                agent="claude",
                session_id="cold-sess-1",
                ts_ms=T_BASE + 1000,
                role="user",
                text="Cold mount unique marker COLDMARKER551 " + ("pad " * 600) + "COLDDEEP992",
                cwd="/home/user/cold-proj",
            )
        ],
    )
    hot_bundle = write_bundle(primary_dir, "claude", [hot_sample], [])
    write_bundle(cold_dir, "claude", [cold_sample], [])

    cfg = _archive_cfg(
        tmp_path,
        archive_dir=primary_dir,
        archive_mounts={"cold_usb": cold_dir},
    )
    idx = Index(cfg.index_path)
    try:
        # 1. Both mounts online -> scan indexes both
        scan(idx, cfg=cfg)
        mounts_before = {m["mount_id"]: m for m in idx.list_archive_mounts()}
        assert mounts_before["primary-ssd"]["online"] is True
        assert mounts_before["cold-usb-01"]["online"] is True
        assert search_mod.search_messages(idx, "COLDMARKER551", cfg=cfg)["total"] == 1
        assert reader.session_messages(idx, "claude", "cold-sess-1", cfg=cfg) is not None

        # 2. Unplug the cold drive (rename directory away)
        cold_dir.rename(cold_unplugged)

        # scan --prune MUST NOT prune offline cold sessions!
        scan(idx, cfg=cfg, prune=True)
        mounts_offline = {m["mount_id"]: m for m in idx.list_archive_mounts()}
        assert mounts_offline["cold-usb-01"]["online"] is False
        assert mounts_offline["primary-ssd"]["online"] is True
        assert idx.get_session("claude", "cold-sess-1") is not None

        # scan --full --agent claude MUST preserve offline cold archive sessions!
        scan(idx, cfg=cfg, full=True, only=["claude"])
        assert idx.get_session("claude", "cold-sess-1") is not None

        # Search still hits offline cold session via cached excerpts AND marks archive_online=False
        hits = search_mod.search_messages(idx, "COLDMARKER551", cfg=cfg)
        assert hits["total"] == 1
        assert "<mark>COLDMARKER551</mark>" in hits["items"][0]["snippet"]
        assert hits["items"][0]["session"]["archive_online"] is False

        sess_list = search_mod.search_sessions(idx, "COLDMARKER551", cfg=cfg)
        assert sess_list["total"] == 1
        assert sess_list["items"][0]["archive_online"] is False

        # Deep hit on offline cold session degrades gracefully (no crash, falls back to stored excerpt)
        deep_offline = search_mod.search_messages(idx, "COLDDEEP992", cfg=cfg)
        assert deep_offline["total"] == 1
        assert deep_offline["items"][0]["snippet"]  # falls back to excerpt without raising
        assert reader.context_text("claude", deep_offline["items"][0]["locator"], cfg=cfg) == ""

        # Full read & export raise ArchiveOfflineError while drive is detached
        with pytest.raises(ArchiveOfflineError):
            reader.session_messages(idx, "claude", "cold-sess-1", cfg=cfg)
        with pytest.raises(ArchiveOfflineError):
            exporter.extract_session(idx, "claude", "cold-sess-1", cfg=cfg)

        # 3. Re-attach cold mount -> full read succeeds again & online flips back to True
        cold_unplugged.rename(cold_dir)
        scan(idx, cfg=cfg)
        mounts_back = {m["mount_id"]: m for m in idx.list_archive_mounts()}
        assert mounts_back["cold-usb-01"]["online"] is True
        full_again = reader.session_messages(idx, "claude", "cold-sess-1", cfg=cfg)
        assert full_again is not None
        assert "COLDDEEP992" in full_again["messages"][0]["text"]
        assert full_again["session"]["archive_online"] is True

        # 4. Deleting a specific .sdx on an ONLINE mount + prune DOES prune it cleanly
        hot_bundle.path.unlink()
        pruned = prune_missing_sources(idx, cfg=cfg)
        assert pruned == 1
        assert idx.get_session("claude", "hot-sess-1") is None
        assert idx.get_session("claude", "cold-sess-1") is not None
    finally:
        idx.close()


# ---------------------------------------------------------------------------
# 7. Collision precedence (Live vs Archive & Archive vs Archive)
# ---------------------------------------------------------------------------


def test_collision_precedence_live_vs_archive_and_archive_vs_archive(cfg, built, tmp_path):
    primary_arch = tmp_path / "arch_collision"
    extra_arch = tmp_path / "arch_collision_extra"
    ensure_archive_root(primary_arch, label="Primary", mount_id="col-primary")
    ensure_archive_root(extra_arch, label="Extra", mount_id="col-extra", removable=True)

    claude_sid = built["claude"]["session_id"]
    test_cfg = dataclasses.replace(
        cfg, archive_dir=primary_arch, archive_mounts={"extra": extra_arch}
    )

    # First scan live Claude to get exact live msg_count & last_ts
    idx = Index(test_cfg.index_path)
    try:
        scan(idx, cfg=test_cfg, only=["claude"])
        live_row = idx.get_session("claude", claude_sid)
        assert live_row is not None
        assert live_row["storage"] == "live"
        live_count = int(live_row["msg_count"])
        live_last_ts = int(live_row["last_ts"])

        # Case A: Archive has FEWER messages & OLDER last_ts -> Live WINS
        stale_msgs = [
            MessageRecord(
                agent="claude",
                session_id=claude_sid,
                ts_ms=live_last_ts - 60_000,
                role="user",
                text="older archived copy STALEARCH111",
            )
        ]
        stale_bundle = write_bundle(
            primary_arch,
            "claude",
            [_make_sample_session(agent="claude", session_id=claude_sid, first_ts=live_last_ts - 60_000, messages=stale_msgs)],
            [],
        )
        scan(idx, cfg=test_cfg, only=["claude"])
        row_a = idx.get_session("claude", claude_sid)
        assert row_a is not None
        assert row_a["storage"] == "live"
        assert row_a["msg_count"] == live_count
        assert search_mod.search_messages(idx, "STALEARCH111", cfg=test_cfg)["total"] == 0

        # Case B: Archive has SAME msg_count & SAME last_ts -> Archive WINS & replaces live messages cleanly
        stale_bundle.path.unlink()
        prune_missing_sources(idx, cfg=test_cfg)
        equal_msgs = [
            MessageRecord(
                agent="claude",
                session_id=claude_sid,
                ts_ms=live_last_ts - (live_count - 1 - i) * 1000,
                role="user" if i % 2 == 0 else "assistant",
                text=f"archived copy message {i} EQUALARCH222",
            )
            for i in range(live_count)
        ]
        write_bundle(
            primary_arch,
            "claude",
            [_make_sample_session(agent="claude", session_id=claude_sid, first_ts=equal_msgs[0].ts_ms, messages=equal_msgs)],
            [],
        )
        scan(idx, cfg=test_cfg, only=["claude"])
        row_b = idx.get_session("claude", claude_sid)
        assert row_b is not None
        assert row_b["storage"] == "archive"
        assert row_b["archive_mount"] == "col-primary"
        assert row_b["msg_count"] == live_count
        # Zero duplicate live+archive message mixing
        actual_msgs = idx.conn.execute(
            "SELECT COUNT(*) FROM messages WHERE session_rowid=?", (row_b["id"],)
        ).fetchone()[0]
        assert actual_msgs == live_count
        assert search_mod.search_messages(idx, "EQUALARCH222", cfg=test_cfg)["total"] == live_count

        # Case C: Archive vs Archive -> higher msg_count on extra mount wins deterministically
        richer_msgs = equal_msgs + [
            MessageRecord(
                agent="claude",
                session_id=claude_sid,
                ts_ms=live_last_ts + 10_000,
                role="user",
                text="extra archived message RICHERARCH333",
            )
        ]
        write_bundle(
            extra_arch,
            "claude",
            [_make_sample_session(agent="claude", session_id=claude_sid, first_ts=richer_msgs[0].ts_ms, messages=richer_msgs)],
            [],
        )
        scan(idx, cfg=test_cfg, only=["claude"])
        row_c = idx.get_session("claude", claude_sid)
        assert row_c is not None
        assert row_c["storage"] == "archive"
        assert row_c["archive_mount"] == "col-extra"
        assert row_c["msg_count"] == live_count + 1
        assert search_mod.search_messages(idx, "RICHERARCH333", cfg=test_cfg)["total"] == 1

        # Case D: Live session resumed with newer timestamp -> Live takes back over cleanly!
        main_jsonl = Path(built["claude"]["main"])
        with open(main_jsonl, "ab") as fh:
            fh.write(
                orjson.dumps(
                    {
                        "type": "user",
                        "uuid": "u-resumed-live",
                        "sessionId": claude_sid,
                        "timestamp": "2026-12-30T12:00:00.000Z",
                        "cwd": "/home/user/proj",
                        "message": {"role": "user", "content": "resumed live RESUMEDLIVE444"},
                    }
                )
                + b"\n"
            )
        os.utime(main_jsonl, ns=(0, time.time_ns() + 2_000_000_000))
        scan(idx, cfg=test_cfg, only=["claude"])
        row_d = idx.get_session("claude", claude_sid)
        assert row_d is not None
        assert row_d["storage"] == "live"
        assert row_d["archive_mount"] == ""
        assert search_mod.search_messages(idx, "RESUMEDLIVE444", cfg=test_cfg)["total"] == 1
        assert search_mod.search_messages(idx, "RICHERARCH333", cfg=test_cfg)["total"] == 0
    finally:
        idx.close()


# ---------------------------------------------------------------------------
# 8. Mount path relocation with ZERO re-indexing
# ---------------------------------------------------------------------------


def test_mount_path_relocation_requires_zero_reindexing(tmp_path):
    mount_v1 = tmp_path / "drive_E" / "sdx"
    mount_v2 = tmp_path / "drive_F" / "sdx"
    ensure_archive_root(mount_v1, label="Portable Drive", mount_id="portable-hdd-01", removable=True)

    sample = _make_sample_session(agent="claude", session_id="reloc-sess-1")
    write_bundle(mount_v1, "claude", [sample], [])

    cfg_v1 = _archive_cfg(tmp_path, archive_mounts={"portable": mount_v1})
    idx = Index(cfg_v1.index_path)
    try:
        scan(idx, cfg=cfg_v1)
        hits = search_mod.search_messages(idx, "SDXTAIL9f2a", cfg=cfg_v1)
        assert hits["total"] == 1
        loc = hits["items"][0]["locator"]

        # Relocate drive from drive_E -> drive_F and update config path ONLY (NO rescan!)
        mount_v2.parent.mkdir(parents=True, exist_ok=True)
        mount_v1.rename(mount_v2)
        cfg_v2 = _archive_cfg(tmp_path, archive_mounts={"portable": mount_v2})

        # Immediate full reads, raw reads, export, and deep snippets work with ZERO re-indexing!
        res = reader.session_messages(idx, "claude", "reloc-sess-1", cfg=cfg_v2)
        assert res is not None and "SDXTAIL9f2a" in res["messages"][1]["text"]
        raw = reader.read_raw("claude", loc, cfg=cfg_v2)
        assert "SDXTAIL9f2a" in raw["text"]
        hits_v2 = search_mod.search_messages(idx, "SDXTAIL9f2a", cfg=cfg_v2)
        assert "<mark>SDXTAIL9f2a</mark>" in hits_v2["items"][0]["snippet"]

        # Subsequent scan updates archive_mounts.root_path without re-scanning any bundle!
        st_after = scan(idx, cfg=cfg_v2)
        assert st_after.archive["sources_scanned"] == 0
        assert st_after.archive["sources_skipped"] == 1
        m_info = idx.get_archive_mount("portable-hdd-01")
        assert m_info is not None and Path(m_info["root_path"]) == mount_v2
    finally:
        idx.close()


# ---------------------------------------------------------------------------
# 9. Zero-orphan in-place rebind_session_to_archive & check_relocated_session
# ---------------------------------------------------------------------------


def test_rebind_session_to_archive_and_relocated_stub(cfg, built, tmp_path):
    arch_root = tmp_path / "rebind_archive"
    mount = ensure_archive_root(arch_root, label="Cloud Archive", mount_id="cloud-01")
    test_cfg = dataclasses.replace(cfg, archive_dir=arch_root)

    qoder_sid = built["qoder"]["session_id"]
    idx = Index(test_cfg.index_path)
    try:
        scan(idx, cfg=test_cfg, only=["qoder"])
        sess_before = idx.get_session("qoder", qoder_sid)
        assert sess_before is not None and sess_before["storage"] == "live"
        ids_before = [
            int(r["id"])
            for r in idx.conn.execute(
                "SELECT id FROM messages WHERE session_rowid=? ORDER BY ts_ms ASC, id ASC",
                (sess_before["id"],),
            ).fetchall()
        ]
        assert len(ids_before) == 2

        # Export the live messages into a .sdx bundle
        live_msgs = list(provider_for_session(sess_before, cfg=test_cfg).iter_messages(reader._meta_from_row(sess_before)))
        bundle = write_bundle(
            arch_root,
            "qoder",
            [CanonicalSessionInput(meta=reader._meta_from_row(sess_before), messages=live_msgs)],
            [],
            source_host="cloud-01",
        )
        with zipfile.ZipFile(bundle.path, "r") as zf:
            frames = orjson.loads(zf.read("canonical/s/0.frames.json"))

        # Mismatched frame_map returns False without mutating
        assert (
            idx.rebind_session_to_archive(
                "qoder",
                qoder_sid,
                archive_mount=mount.mount_id,
                archive_relpath=bundle.relpath,
                archived_at=bundle.manifest["archived_at"],
                source_host="cloud-01",
                root_session_id=qoder_sid,
                content_sha256=bundle.canonical_tree_sha256,
                session_idx=0,
                frame_map=[[0, 99, 0, 10]],
            )
            is False
        )
        assert idx.get_session("qoder", qoder_sid)["storage"] == "live"

        # Matching frame_map rebinds in-place with ZERO new message rowids (0 FTS5 orphans)
        ok = idx.rebind_session_to_archive(
            "qoder",
            qoder_sid,
            archive_mount=mount.mount_id,
            archive_relpath=bundle.relpath,
            archived_at=bundle.manifest["archived_at"],
            source_host="cloud-01",
            root_session_id=qoder_sid,
            content_sha256=bundle.canonical_tree_sha256,
            session_idx=0,
            frame_map=frames,
        )
        assert ok is True

        sess_after = idx.get_session("qoder", qoder_sid)
        assert sess_after is not None and sess_after["storage"] == "archive"
        ids_after = [
            int(r["id"])
            for r in idx.conn.execute(
                "SELECT id FROM messages WHERE session_rowid=? ORDER BY ts_ms ASC, id ASC",
                (sess_after["id"],),
            ).fetchall()
        ]
        assert ids_after == ids_before

        # Delete live source file and verify FTS search + reader still work via .sdx
        Path(built["qoder"]["main"]).unlink()
        hits = search_mod.search_messages(idx, "优惠券", agents=["qoder"], cfg=test_cfg)
        assert hits["total"] == 1
        assert hits["items"][0]["id"] in ids_before
        assert hits["items"][0]["locator"]["kind"] == "sdx"
        read_res = reader.session_messages(idx, "qoder", qoder_sid, cfg=test_cfg)
        assert read_res is not None and read_res["session"]["storage"] == "archive"
        assert any("优惠券" in m["text"] for m in read_res["messages"])

        # Relocated ledger stub helper + not_found_payload integration
        append_ledger(
            arch_root,
            {
                "event": "moved_off_host",
                "agent": "zcode",
                "root_session_id": "sess_moved_pc_001",
                "session_ids": ["sess_moved_pc_001", "sess_moved_sub_002"],
                "dest_label": "Local PC Archive",
                "mount_id": "pc-main-01",
                "moved_at": 1798689600000,
            },
        )
        stub = reader.check_relocated_session(test_cfg, "zcode", "sess_moved_pc_001")
        assert stub is not None
        assert stub["dest_label"] == "Local PC Archive"
        assert "Local PC Archive" in stub["message"]
        assert "2026-12-31" in stub["message"]

        nf = search_mod.not_found_payload(idx, "zcode", "sess_moved_sub_002", cfg=test_cfg)
        assert nf["relocated"]["dest_label"] == "Local PC Archive"
        assert "Local PC Archive" in nf["hint"]
    finally:
        idx.close()


def test_end_to_end_collector_archive_purge_scan_and_read(cfg, built, tmp_path):
    """Full pipeline across Wave 1 collectors + Wave 2 core integration."""
    from sessiondex.archive.collectors import ArchiveOptions, plan_archive, run_archive

    arch_root = tmp_path / "e2e_archive"
    test_cfg = dataclasses.replace(cfg, archive_dir=arch_root)
    qoder_sid = built["qoder"]["session_id"]

    # Backdate Qoder file mtime so active-session grace guard allows archival
    qoder_main = Path(built["qoder"]["main"])
    old_t = time.time() - 7200
    os.utime(qoder_main, (old_t, old_t))

    plan = plan_archive(
        test_cfg,
        agents=["qoder"],
        options=ArchiveOptions(active_grace_seconds=60),
    )
    assert len(plan.items) == 1
    assert plan.items[0].root_session_id == qoder_sid

    res = run_archive(
        test_cfg,
        plan,
        archive_root=arch_root,
        purge_source=True,
        options=ArchiveOptions(active_grace_seconds=60),
    )
    assert len(res["archived"]) == 1
    assert not qoder_main.exists()  # Live source purged cleanly!

    idx = Index(test_cfg.index_path)
    try:
        scan(idx, cfg=test_cfg, only=["qoder"], prune=True)
        row = idx.get_session("qoder", qoder_sid)
        assert row is not None
        assert row["storage"] == "archive"
        assert row["msg_count"] == 2

        hits = search_mod.search_messages(idx, "优惠券", storage="archived", cfg=test_cfg)
        assert hits["total"] == 1
        assert hits["items"][0]["session"]["storage"] == "archive"

        full = reader.session_messages(idx, "qoder", qoder_sid, cfg=test_cfg)
        assert full is not None
        assert any("优惠券" in m["text"] for m in full["messages"])

        exp = exporter.export_session(idx, "qoder", qoder_sid, fmt="markdown", cfg=test_cfg)
        assert exp is not None and "优惠券" in exp["content"]
    finally:
        idx.close()

