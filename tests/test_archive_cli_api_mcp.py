"""Comprehensive Wave 3A tests for CLI (`archive` sub-app + `--storage`),
REST API (`/api/archives`, `/artifacts`, `?storage=`, 503 offline, 410 relocated),
and MCP (`storage=`, offline mount hint, relocated notice).

All tests run strictly inside ``tmp_path`` with isolated ``SESSIONDEX_FAKE_HOME``
and explicit env vars — real user sessions and archives are never touched.
"""
from __future__ import annotations

import asyncio
import dataclasses
import json
import os
import time
from pathlib import Path
from typing import Any

import pytest
from fastapi.testclient import TestClient
from typer.testing import CliRunner

from sessiondex.api import create_app
from sessiondex.archive import (
    SENTINEL_FILENAME,
    CanonicalSessionInput,
    RawEntry,
    append_ledger,
    ensure_archive_root,
    write_bundle,
)
from sessiondex.cli import _parse_duration_days, _parse_size_bytes, app as cli_app
from sessiondex.config import Config
from sessiondex.index import Index
from sessiondex.mcp_server import build_mcp
from sessiondex.model import MessageRecord, SessionMeta, ToolCall, UsageStats
from sessiondex.scanner import scan

runner = CliRunner()

OLD_TS_MS = 1700000000000  # 2023-11-14 UTC (safely older than any grace window)
OLD_MTIME = 1700000000.0


def _age_tree(path: Path, mtime: float = OLD_MTIME) -> None:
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


def _env_for(
    cfg: Config,
    *,
    fake_home: Path,
    config_file: Path,
    archive_dir: Path | None = None,
    archive_mounts: str | None = None,
) -> dict[str, str]:
    env: dict[str, str] = {
        "SESSIONDEX_FAKE_HOME": str(fake_home),
        "SESSIONDEX_CONFIG": str(config_file),
        "SESSIONDEX_INDEX": str(cfg.index_path),
        "SESSIONDEX_CACHE_DIR": str(cfg.cache_dir),
        "SESSIONDEX_NO_SERVICE_SYNC": "1",
    }
    for agent, p in cfg.providers.items():
        if agent == "zcode":
            env["SESSIONDEX_ZCODE_DB"] = str(p)
        elif agent == "opencode":
            env["SESSIONDEX_OPENCODE_DB"] = str(p)
        else:
            env[f"SESSIONDEX_{agent.upper()}_DIR"] = str(p)
    eff_arch = archive_dir if archive_dir is not None else cfg.archive_dir
    if eff_arch is not None:
        env["SESSIONDEX_ARCHIVE_DIR"] = str(eff_arch)
    if archive_mounts is not None:
        env["SESSIONDEX_ARCHIVE_MOUNTS"] = archive_mounts
    return env


def _apply_env(monkeypatch: pytest.MonkeyPatch, env: dict[str, str]) -> None:
    for var in (
        "SESSIONDEX_ARCHIVE_DIR",
        "SESSIONDEX_ARCHIVE_MOUNTS",
        "SESSIONDEX_PROVIDERS_DIR",
        "SESSIONDEX_ARCHIVE_INCLUDE_ANTIGRAVITY_DB",
        "SESSIONDEX_ARCHIVE_INCLUDE_OPENCODE_EVENTS",
        "SESSIONDEX_ARCHIVE_INCLUDE_KIMI_SERVER_EVENTS",
    ):
        monkeypatch.delenv(var, raising=False)
    for k, v in env.items():
        monkeypatch.setenv(k, v)


def _call_mcp(mcp: Any, name: str, args: dict[str, Any]) -> str:
    res = asyncio.run(mcp.call_tool(name, args))
    if isinstance(res, tuple):
        return res[0][0].text
    return res.content[0].text


def _make_sample_session(
    *,
    agent: str = "claude",
    session_id: str = "arch-api-0001",
    title: str = "Archived API Session",
    cwd: str = "/home/user/arch-api",
    first_ts: int = OLD_TS_MS,
    extra_text: str = "ARCHMARKER881",
    model: str = "claude-arch-v3",
    msg_count: int = 2,
) -> CanonicalSessionInput:
    msgs: list[MessageRecord] = [
        MessageRecord(
            agent=agent,
            session_id=session_id,
            ts_ms=first_ts,
            role="user",
            text=f"Please inspect archived pipeline {extra_text}",
            cwd=cwd,
        ),
        MessageRecord(
            agent=agent,
            session_id=session_id,
            ts_ms=first_ts + 4000,
            role="assistant",
            text=(
                "Analysis complete. "
                + ("padding block " * 180)
                + f" DEEPARCHTAIL772 {extra_text}"
            ),
            reasoning="Verified bundle structure",
            model=model,
            cwd=cwd,
            tools=[
                ToolCall(
                    name="ArchiveTool",
                    input_summary="verify --deep",
                    input={"deep": True},
                    output="ok: all frames verified",
                    call_id="call_a1",
                )
            ],
            usage=UsageStats(
                input_tokens=500,
                fresh_input_tokens=100,
                cache_read_tokens=400,
                output_tokens=120,
                cost_usd=0.004,
            ),
        ),
    ]
    for extra_i in range(2, msg_count):
        msgs.append(
            MessageRecord(
                agent=agent,
                session_id=session_id,
                ts_ms=first_ts + (extra_i + 1) * 4000,
                role="user" if extra_i % 2 == 0 else "assistant",
                text=f"Follow-up turn #{extra_i} {extra_text}",
                model=model if extra_i % 2 == 1 else "",
                cwd=cwd,
            )
        )
    meta = SessionMeta(
        agent=agent,
        session_id=session_id,
        title=title,
        cwd=cwd,
        first_ts=first_ts,
        last_ts=msgs[-1].ts_ms,
    )
    return CanonicalSessionInput(meta=meta, messages=msgs)


def _sample_png_bytes() -> bytes:
    # Valid 1x1 PNG header + bytes
    return (
        b"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01"
        b"\x08\x02\x00\x00\x00\x90wS\xde\x00\x00\x00\x0cIDATx\x9cc\xf8\xcf\xc0"
        b"\x00\x00\x03\x01\x01\x00\x18\xdd\x8d\xb0\x00\x00\x00\x00IEND\xaeB`\x82"
    )


# ---------------------------------------------------------------------------
# 1. Helper unit tests (duration & size parsing)
# ---------------------------------------------------------------------------


def test_parse_duration_and_size_helpers():
    assert _parse_duration_days("30d") == pytest.approx(30.0)
    assert _parse_duration_days("12h") == pytest.approx(0.5)
    assert _parse_duration_days("2w") == pytest.approx(14.0)
    assert _parse_duration_days("90d") == pytest.approx(90.0)
    assert _parse_duration_days("1.5d") == pytest.approx(1.5)
    with pytest.raises(ValueError):
        _parse_duration_days("not-a-duration")

    assert _parse_size_bytes("1024") == 1024
    assert _parse_size_bytes("500K") == 500 * 1024
    assert _parse_size_bytes("2M") == 2 * 1024 * 1024
    assert _parse_size_bytes("1.5G") == int(1.5 * 1024**3)
    with pytest.raises(ValueError):
        _parse_size_bytes("nope")


# ---------------------------------------------------------------------------
# 2. REST API Archive Contract Tests
# ---------------------------------------------------------------------------


def test_rest_api_archives_storage_artifacts_offline_and_relocated(cfg, built, tmp_path):
    primary_arch = tmp_path / "primary_archive"
    cold_arch = tmp_path / "cold_drive"
    cold_unplugged = tmp_path / "cold_drive_detached"

    ensure_archive_root(primary_arch, label="Primary SSD", mount_id="ssd-primary-1")
    ensure_archive_root(cold_arch, label="Cold USB HDD", mount_id="usb-cold-9", removable=True)

    hot_sample = _make_sample_session(
        agent="claude",
        session_id="arch-hot-1001",
        title="Hot Archived With Media",
        cwd="/home/user/arch-hot",
        extra_text="HOTARCHKEY901",
        model="claude-arch-hot",
    )
    write_bundle(
        primary_arch,
        "claude",
        [hot_sample],
        [
            RawEntry(
                relpath="projects/-home-user-arch-hot/arch-hot-1001.jsonl",
                data=b'{"type":"user","text":"verbatim"}\n',
                category="transcript",
            ),
            RawEntry(
                relpath="media/shot.png",
                data=_sample_png_bytes(),
                category="media",
            ),
            RawEntry(
                relpath="notes/summary.md",
                data=b"# Summary\nEverything looks clean.\n",
                category="sidecar",
            ),
            RawEntry(
                relpath="preview/page.html",
                data=b"<html><script>alert(1)</script></html>",
                category="sidecar",
            ),
            RawEntry(
                relpath="media/icon.svg",
                data=b'<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>',
                category="sidecar",
            ),
            RawEntry(
                relpath="blobs/dump.bin",
                data=b"\x00\x01\x02\x03binary",
                category="sidecar",
            ),
        ],
        source_host="cloud-vm-1",
    )

    cold_sample = _make_sample_session(
        agent="claude",
        session_id="arch-cold-2002",
        title="Cold USB Archived Session",
        cwd="/home/user/arch-cold",
        extra_text="COLDARCHKEY902",
        model="claude-arch-cold",
    )
    write_bundle(
        cold_arch,
        "claude",
        [cold_sample],
        [
            RawEntry(
                relpath="notes/cold.txt",
                data=b"cold note",
                category="sidecar",
            )
        ],
        source_host="workstation-2",
    )

    # Record a moved_off_host ledger stub for a relocated session
    relocated_sid = "relocated-sess-4100"
    append_ledger(
        primary_arch,
        {
            "event": "moved_off_host",
            "moved_at": 1798689600000,  # 2026-12-31 UTC
            "agent": "zcode",
            "root_session_id": relocated_sid,
            "session_ids": [relocated_sid],
            "relpath": "zcode/2026/12/relocated.sdx",
            "dest_label": "Local PC Archive",
            "mount_id": "pc-ssd-01",
        },
    )

    test_cfg = dataclasses.replace(
        cfg,
        archive_dir=primary_arch,
        archive_mounts={"cold_usb": cold_arch},
    )
    idx = Index(test_cfg.index_path)
    scan(idx, cfg=test_cfg)
    idx.close()

    client = TestClient(create_app(test_cfg))

    # 1. GET /api/archives
    r = client.get("/api/archives")
    assert r.status_code == 200
    arch_info = r.json()
    assert arch_info["archive_dir"] == str(primary_arch)
    assert arch_info["archived_sessions"] == 2
    assert arch_info["live_sessions"] >= 8
    assert arch_info["config"] == {
        "include_antigravity_db": False,
        "include_opencode_events": False,
        "include_kimi_server_events": False,
        "compression_level": 6,
        "frame_target_kb": 1024,
    }
    mounts_by_id = {m["mount_id"]: m for m in arch_info["mounts"]}
    assert mounts_by_id["ssd-primary-1"]["online"] is True
    assert mounts_by_id["ssd-primary-1"]["sessions"] == 1
    assert mounts_by_id["usb-cold-9"]["online"] is True
    assert mounts_by_id["usb-cold-9"]["removable"] is True
    assert mounts_by_id["usb-cold-9"]["sessions"] == 1

    # 2. ?storage=all|live|archived|archive across all query & aggregation endpoints
    all_s = client.get("/api/sessions", params={"storage": "all", "limit": 100}).json()
    live_s = client.get("/api/sessions", params={"storage": "live", "limit": 100}).json()
    arch_s = client.get("/api/sessions", params={"storage": "archived", "limit": 100}).json()
    arch_s2 = client.get("/api/sessions", params={"storage": "archive", "limit": 100}).json()
    assert arch_s["total"] == 2 and arch_s2["total"] == 2
    assert all_s["total"] == live_s["total"] + arch_s["total"]
    assert all(it["storage"] == "archive" and it["archive_online"] is True for it in arch_s["items"])
    assert all(it["storage"] == "live" and it["archive_online"] is True for it in live_s["items"])

    # Invalid storage -> 422
    assert client.get("/api/search", params={"storage": "invalid"}).status_code == 422
    assert client.get("/api/sessions", params={"storage": "invalid"}).status_code == 422
    assert client.get("/api/agents", params={"storage": "invalid"}).status_code == 422

    # Deep snippet search on archived session via ?storage=archived
    r_search = client.get("/api/search", params={"q": "DEEPARCHTAIL772", "storage": "archived"})
    assert r_search.status_code == 200
    s_body = r_search.json()
    assert s_body["total"] == 2
    assert all("<mark>DEEPARCHTAIL772</mark>" in it["snippet"] for it in s_body["items"])
    assert client.get("/api/search", params={"q": "DEEPARCHTAIL772", "storage": "live"}).json()["total"] == 0

    # Aggregation endpoints honor ?storage=archived vs ?storage=live
    assert [a["agent"] for a in client.get("/api/agents", params={"storage": "archived"}).json()] == ["claude"]
    assert any(t["tool"] == "ArchiveTool" for t in client.get("/api/tools", params={"storage": "archived"}).json())
    assert not any(t["tool"] == "ArchiveTool" for t in client.get("/api/tools", params={"storage": "live"}).json())
    assert {m["model"] for m in client.get("/api/models", params={"storage": "archived"}).json()} == {
        "claude-arch-hot", "claude-arch-cold"
    }
    assert {w["cwd"] for w in client.get("/api/workspaces", params={"storage": "archived"}).json()} == {
        "/home/user/arch-hot", "/home/user/arch-cold"
    }
    ins_arch = client.get("/api/insights", params={"storage": "archived"}).json()
    assert [a["agent"] for a in ins_arch["agents"]] == ["claude"]

    # POST /api/scan?archive_only=true
    r_scan = client.post("/api/scan", params={"archive_only": "true"})
    assert r_scan.status_code == 200
    scan_body = r_scan.json()
    assert scan_body["agents"] == {}
    assert scan_body["archive"]["mounts_online"] == 2

    # 3. GET /api/sessions/{agent}/{sid}/artifacts
    live_claude_sid = built["claude"]["session_id"]
    r_live_art = client.get(f"/api/sessions/claude/{live_claude_sid}/artifacts")
    assert r_live_art.status_code == 200
    assert r_live_art.json() == {
        "agent": "claude",
        "session_id": live_claude_sid,
        "storage": "live",
        "artifacts": [],
    }

    r_arch_art = client.get("/api/sessions/claude/arch-hot-1001/artifacts")
    assert r_arch_art.status_code == 200
    art_body = r_arch_art.json()
    assert art_body["storage"] == "archive"
    arts_by_key = {a["key"]: a for a in art_body["artifacts"]}
    assert "media/shot.png" in arts_by_key
    assert arts_by_key["media/shot.png"]["mime"] == "image/png"
    assert arts_by_key["media/shot.png"]["mime_type"] == "image/png"
    assert arts_by_key["notes/summary.md"]["size"] > 0

    # Artifact downloads: nosniff + inline for image/text + attachment for html/svg/binary (XSS safe!)
    r_png = client.get("/api/sessions/claude/arch-hot-1001/artifacts/media/shot.png")
    assert r_png.status_code == 200
    assert r_png.content == _sample_png_bytes()
    assert r_png.headers["content-type"].startswith("image/png")
    assert r_png.headers["x-content-type-options"] == "nosniff"
    assert r_png.headers["content-disposition"].startswith("inline;")

    r_png_dl = client.get(
        "/api/sessions/claude/arch-hot-1001/artifacts/media/shot.png",
        params={"download": "true"},
    )
    assert r_png_dl.status_code == 200
    assert r_png_dl.headers["content-disposition"].startswith("attachment;")

    r_md = client.get("/api/sessions/claude/arch-hot-1001/artifacts/notes/summary.md")
    assert r_md.status_code == 200
    assert b"# Summary" in r_md.content
    assert r_md.headers["x-content-type-options"] == "nosniff"
    assert r_md.headers["content-disposition"].startswith("inline;")

    for unsafe_key in ("preview/page.html", "media/icon.svg", "blobs/dump.bin"):
        r_u = client.get(f"/api/sessions/claude/arch-hot-1001/artifacts/{unsafe_key}")
        assert r_u.status_code == 200, unsafe_key
        assert r_u.headers["x-content-type-options"] == "nosniff"
        assert r_u.headers["content-disposition"].startswith("attachment;"), (
            unsafe_key,
            r_u.headers["content-disposition"],
        )

    assert client.get("/api/sessions/claude/arch-hot-1001/artifacts/no/such/file.txt").status_code == 404

    # GET /api/messages/{msg_id}/raw works on online archived session
    cold_hits = client.get("/api/search", params={"q": "COLDARCHKEY902", "storage": "archived"}).json()
    cold_msg_id = cold_hits["items"][0]["id"]
    cold_locator = cold_hits["items"][0]["locator"]
    r_raw_ok = client.get(f"/api/messages/{cold_msg_id}/raw")
    assert r_raw_ok.status_code == 200
    assert "COLDARCHKEY902" in r_raw_ok.json()["text"]

    # 4. Detach cold mount -> HTTP 503 archive_offline across all read endpoints!
    cold_arch.rename(cold_unplugged)
    try:
        # /api/archives immediately reflects live offline status without losing mount_id/sessions
        r_arch_off = client.get("/api/archives").json()
        off_mounts = {m["mount_id"]: m for m in r_arch_off["mounts"]}
        assert off_mounts["usb-cold-9"]["online"] is False
        assert off_mounts["usb-cold-9"]["sessions"] == 1

        for url in (
            "/api/sessions/claude/arch-cold-2002/messages",
            "/api/sessions/claude/arch-cold-2002/export",
            "/api/sessions/claude/arch-cold-2002/outline",
            "/api/sessions/claude/arch-cold-2002/artifacts",
            "/api/sessions/claude/arch-cold-2002/artifacts/notes/cold.txt",
            f"/api/messages/{cold_msg_id}/raw",
        ):
            resp = client.get(url)
            assert resp.status_code == 503, (url, resp.status_code, resp.text)
            payload = resp.json()
            assert payload["error"] == "archive_offline"
            assert payload["mount_id"] == "usb-cold-9"
            assert payload["detail"]
            assert "root_path" in payload and "relpath" in payload

        resp_post_raw = client.post(
            "/api/messages/read",
            json={"agent": "claude", "locator": cold_locator},
        )
        assert resp_post_raw.status_code == 503
        assert resp_post_raw.json()["error"] == "archive_offline"
    finally:
        cold_unplugged.rename(cold_arch)

    # 5. Relocated session -> HTTP 410 session_relocated; unknown -> HTTP 404
    for url in (
        f"/api/sessions/zcode/{relocated_sid}",
        f"/api/sessions/zcode/{relocated_sid}/messages",
        f"/api/sessions/zcode/{relocated_sid}/export",
        f"/api/sessions/zcode/{relocated_sid}/outline",
        f"/api/sessions/zcode/{relocated_sid}/artifacts",
        f"/api/sessions/zcode/{relocated_sid}/artifacts/foo.txt",
    ):
        resp = client.get(url)
        assert resp.status_code == 410, (url, resp.status_code, resp.text)
        body = resp.json()
        assert body["error"] == "session_relocated"
        assert body["relocated"]["dest_label"] == "Local PC Archive"
        assert "Local PC Archive" in body["detail"]
        assert "2026-12-31" in body["detail"]

    assert client.get("/api/sessions/claude/genuinely-unknown-id/messages").status_code == 404
    assert client.get("/api/sessions/claude/genuinely-unknown-id/artifacts").status_code == 404


# ---------------------------------------------------------------------------
# 3. MCP Archive Integration Tests
# ---------------------------------------------------------------------------


def test_mcp_archive_storage_offline_and_relocated(cfg, built, tmp_path):
    primary_arch = tmp_path / "mcp_primary"
    cold_arch = tmp_path / "mcp_cold"
    cold_detached = tmp_path / "mcp_cold_detached"

    ensure_archive_root(primary_arch, label="MCP Primary", mount_id="mcp-pri-1")
    ensure_archive_root(cold_arch, label="MCP Cold USB", mount_id="mcp-cold-2", removable=True)

    write_bundle(
        primary_arch,
        "claude",
        [
            _make_sample_session(
                agent="claude",
                session_id="mcp-arch-1",
                title="MCP Archived Hot",
                extra_text="MCPHOTKEY501",
                model="mcp-arch-model",
            )
        ],
        [],
        source_host="mcp-box",
    )
    write_bundle(
        cold_arch,
        "claude",
        [
            _make_sample_session(
                agent="claude",
                session_id="mcp-arch-cold-2",
                title="MCP Archived Cold",
                extra_text="MCPCOLDKEY502",
                model="mcp-cold-model",
            )
        ],
        [],
        source_host="mcp-cold-box",
    )
    append_ledger(
        primary_arch,
        {
            "event": "moved_off_host",
            "moved_at": 1798689600000,
            "agent": "claude",
            "root_session_id": "mcp-relocated-99",
            "session_ids": ["mcp-relocated-99"],
            "dest_label": "Home NAS Archive",
            "mount_id": "nas-01",
        },
    )

    test_cfg = dataclasses.replace(
        cfg,
        archive_dir=primary_arch,
        archive_mounts={"cold": cold_arch},
    )
    idx = Index(test_cfg.index_path)
    scan(idx, cfg=test_cfg)
    idx.close()

    mcp = build_mcp(test_cfg)

    # Tool list unchanged (exact 8 tools)
    listed = {t.name for t in asyncio.run(mcp.list_tools())}
    assert listed == {
        "ensure_service",
        "search_sessions",
        "list_sessions",
        "read_session",
        "list_agents",
        "list_tools",
        "list_models",
        "refresh_index",
    }

    # search_sessions(storage=...) — sample session embeds MCPHOTKEY501 in both user & assistant msgs
    arch_hits = json.loads(_call_mcp(mcp, "search_sessions", {"q": "MCPHOTKEY501", "storage": "archived"}))
    assert arch_hits["total"] == 2
    assert all(it["storage"] == "archive" and it["session_id"] == "mcp-arch-1" for it in arch_hits["items"])
    assert json.loads(_call_mcp(mcp, "search_sessions", {"q": "MCPHOTKEY501", "storage": "live"}))["total"] == 0

    # Deep snippet works on archived sessions via cfg=cfg
    deep_hits = json.loads(_call_mcp(mcp, "search_sessions", {"q": "DEEPARCHTAIL772", "storage": "archived"}))
    assert deep_hits["total"] == 2
    assert "**DEEPARCHTAIL772**" in deep_hits["items"][0]["snippet"]

    # list_sessions(storage=...)
    arch_list = json.loads(_call_mcp(mcp, "list_sessions", {"storage": "archived"}))
    assert arch_list["total"] == 2
    assert all(it["storage"] == "archive" for it in arch_list["items"])

    live_list = json.loads(_call_mcp(mcp, "list_sessions", {"storage": "live", "limit": 100}))
    assert all("storage" not in it for it in live_list["items"])  # compact live shape preserved!

    # list_models / list_agents / list_tools with storage filter
    arch_models = json.loads(_call_mcp(mcp, "list_models", {"storage": "archived"}))
    assert {m["model"] for m in arch_models} == {"mcp-arch-model", "mcp-cold-model"}

    # read_session on archived online session succeeds
    md = _call_mcp(mcp, "read_session", {"session_id": "mcp-arch-1", "format": "dialogue"})
    assert "MCPHOTKEY501" in md and "DEEPARCHTAIL772" in md

    # read_session on offline archived session returns graceful actionable JSON (never crashes)
    cold_arch.rename(cold_detached)
    try:
        off_raw = _call_mcp(mcp, "read_session", {"agent": "claude", "session_id": "mcp-arch-cold-2"})
        off_body = json.loads(off_raw)
        assert off_body["error"] == "archive_offline"
        assert off_body["mount_id"] == "mcp-cold-2"
        assert "offline" in off_body["hint"].lower()
        assert str(cold_arch) in off_body["root_path"]
    finally:
        cold_detached.rename(cold_arch)

    # read_session on relocated session surfaces relocation notice cleanly
    rel_body = json.loads(_call_mcp(mcp, "read_session", {"agent": "claude", "session_id": "mcp-relocated-99"}))
    assert rel_body["relocated"]["dest_label"] == "Home NAS Archive"
    assert "Home NAS Archive" in rel_body["hint"]
    assert "2026-12-31" in rel_body["hint"]


# ---------------------------------------------------------------------------
# 4. Full CLI Lifecycle Tests (Archive, Verify, Purge, Transfer, Receive,
#    Purge-Cloud, Dedup, Restore, Mounts, Clean-Caches, Search/Show/Status)
# ---------------------------------------------------------------------------


def test_cli_archive_end_to_end_lifecycle(cfg, built, tmp_path, monkeypatch):
    fake_home = tmp_path / "fake_home"
    fake_home.mkdir()
    config_file = tmp_path / "config.toml"
    cloud_arch = tmp_path / "cloud_archive"
    pc_arch = tmp_path / "pc_archive"
    pc_index = tmp_path / "pc_index" / "index.sqlite"
    export_dir = tmp_path / "export_chunks"

    # Age synthetic agent files so active-grace (300s) passes cleanly
    _age_tree(cfg.providers["claude"])
    _age_tree(cfg.providers["qoder"])
    _age_tree(cfg.providers["dsh"])
    _age_tree(cfg.providers["kimi"])

    # Add synthetic non-session caches for `archive plan` advisories & `clean-caches`
    dsh_backup = cfg.providers["dsh"] / "backups" / "upgrade-20250101"
    dsh_backup.mkdir(parents=True, exist_ok=True)
    (dsh_backup / "old.bak").write_bytes(b"B" * 4096)
    kimi_sidx = cfg.providers["kimi"] / "search-index"
    kimi_sidx.mkdir(parents=True, exist_ok=True)
    (kimi_sidx / "idx.dat").write_bytes(b"K" * 2048)

    # Also create one fresh (recently active) Claude session to verify active-session skip
    active_sid = "aaaaaaaa-bbbb-4ccc-8ddd-000000000099"
    active_file = Path(built["claude"]["main"]).with_name(f"{active_sid}.jsonl")
    active_file.write_text(
        json.dumps(
            {
                "type": "user",
                "uuid": "act1",
                "sessionId": active_sid,
                "timestamp": "2026-12-31T04:00:00Z",
                "cwd": "/home/user/proj",
                "message": {"role": "user", "content": "actively editing right now"},
            }
        )
        + "\n",
        encoding="utf-8",
    )

    base_env = _env_for(
        cfg,
        fake_home=fake_home,
        config_file=config_file,
        archive_dir=cloud_arch,
    )
    _apply_env(monkeypatch, base_env)

    # Initial scan of live sessions
    r = runner.invoke(cli_app, ["scan", "--quiet"])
    assert r.exit_code == 0, r.output

    # 1. `archive status` works before archiving and exposes confirmed defaults
    r = runner.invoke(cli_app, ["archive", "status", "--json"])
    assert r.exit_code == 0, r.output
    st0 = json.loads(r.stdout)
    assert st0["archive_dir"] == str(cloud_arch)
    assert st0["config"]["include_antigravity_db"] is False
    assert st0["config"]["include_opencode_events"] is False
    assert st0["config"]["include_kimi_server_events"] is False
    assert st0["live_sessions"] >= 8
    assert st0["archived_sessions"] == 0

    # 2. `archive plan` discovers eligible trees, skips active session, lists cache advisories
    r = runner.invoke(cli_app, ["archive", "plan", "--agent", "claude,dsh,kimi", "--json"])
    assert r.exit_code == 0, r.output
    plan_data = json.loads(r.stdout)
    eligible_ids = {(it["agent"], it["root_session_id"]) for it in plan_data["items"]}
    claude_sid = built["claude"]["session_id"]
    assert ("claude", claude_sid) in eligible_ids
    assert any(it["root_session_id"] == active_sid and it["active_reason"] for it in plan_data["skipped_active"])
    adv_ids = {a["id"] for a in plan_data["cache_advisories"]}
    assert any(aid.startswith("dsh/backups") for aid in adv_ids)
    assert "kimi/search-index" in adv_ids

    # Human table rendering of `archive plan` succeeds too
    r_plan_txt = runner.invoke(cli_app, ["archive", "plan", "--agent", "claude,dsh"])
    assert r_plan_txt.exit_code == 0, r_plan_txt.output
    assert "archive plan" in r_plan_txt.output

    # 3. `archive run --no-purge` (safe archive-only default)
    r = runner.invoke(
        cli_app,
        ["archive", "run", "--agent", "claude", "--session", claude_sid, "--no-purge", "--json"],
    )
    assert r.exit_code == 0, r.output
    run1 = json.loads(r.stdout)
    assert run1["archived_count"] == 1
    assert run1["purged_count"] == 0
    assert Path(built["claude"]["main"]).is_file()  # live file preserved!
    claude_bundle = Path(run1["archived"][0]["path"])
    assert claude_bundle.is_file()
    batch_id_1 = run1["batch_id"]

    # 4. `archive verify` (single bundle deep, quick, and --all)
    r = runner.invoke(cli_app, ["archive", "verify", str(claude_bundle), "--json"])
    assert r.exit_code == 0, r.output
    v1 = json.loads(r.stdout)
    assert v1["ok"] is True and v1["verified"] == 1 and v1["deep"] is True

    r = runner.invoke(cli_app, ["archive", "verify", "--all", "--quick", "--json"])
    assert r.exit_code == 0, r.output
    v2 = json.loads(r.stdout)
    assert v2["ok"] is True and v2["verified"] == 1 and v2["deep"] is False

    # 5. Deferred `archive purge-source` refuses without `--yes`, succeeds with `--yes`
    r_refuse_ps = runner.invoke(cli_app, ["archive", "purge-source", "--batch", batch_id_1])
    assert r_refuse_ps.exit_code == 2
    assert Path(built["claude"]["main"]).is_file()

    r_ps = runner.invoke(
        cli_app, ["archive", "purge-source", "--batch", batch_id_1, "--yes", "--json"]
    )
    assert r_ps.exit_code == 0, r_ps.output
    ps_res = json.loads(r_ps.stdout)
    assert ps_res["purged_count"] == 1
    assert not Path(built["claude"]["main"]).exists()  # live source safely removed!

    # 6. `archive run --purge-source` refuses without `--yes`, succeeds with `--yes` on qoder
    qoder_sid = built["qoder"]["session_id"]
    r_refuse_run = runner.invoke(
        cli_app,
        ["archive", "run", "--agent", "qoder", "--session", qoder_sid, "--purge-source"],
    )
    assert r_refuse_run.exit_code == 2
    assert Path(built["qoder"]["main"]).is_file()

    r_run_purge = runner.invoke(
        cli_app,
        ["archive", "run", "--agent", "qoder", "--session", qoder_sid, "--purge-source", "--yes", "--json"],
    )
    assert r_run_purge.exit_code == 0, r_run_purge.output
    rp_res = json.loads(r_run_purge.stdout)
    assert rp_res["archived_count"] == 1 and rp_res["purged_count"] == 1
    assert not Path(built["qoder"]["main"]).exists()

    # 7. CLI search / sessions / models / tools / agents / stats / status / show on archived sessions!
    r_srch_arch = runner.invoke(cli_app, ["search", "优惠券", "--storage", "archived", "--json"])
    assert r_srch_arch.exit_code == 0, r_srch_arch.output
    assert json.loads(r_srch_arch.stdout)["total"] == 1

    r_srch_live = runner.invoke(cli_app, ["search", "优惠券", "--storage", "live", "--json"])
    assert r_srch_live.exit_code == 0
    assert json.loads(r_srch_live.stdout)["total"] == 0

    r_sess_arch = runner.invoke(cli_app, ["sessions", "--storage", "archived", "--json"])
    assert r_sess_arch.exit_code == 0
    assert json.loads(r_sess_arch.stdout)["total"] >= 2

    r_ag_arch = runner.invoke(cli_app, ["agents", "--storage", "archived", "--json"])
    assert r_ag_arch.exit_code == 0
    assert {"claude", "qoder"} <= {a["agent"] for a in json.loads(r_ag_arch.stdout)}

    r_tl_arch = runner.invoke(cli_app, ["tools", "--storage", "archived", "--json"])
    assert r_tl_arch.exit_code == 0
    assert any(t["tool"] == "EnterWorktree" for t in json.loads(r_tl_arch.stdout))

    r_md_arch = runner.invoke(cli_app, ["models", "--storage", "archived", "--json"])
    assert r_md_arch.exit_code == 0
    assert any(m["model"] == "claude-test-1" for m in json.loads(r_md_arch.stdout)["items"])

    r_stats_ok = runner.invoke(
        cli_app, ["stats", "qoder", qoder_sid, "--storage", "archived", "--json"]
    )
    assert r_stats_ok.exit_code == 0
    assert json.loads(r_stats_ok.stdout)["storage"] == "archive"
    r_stats_mismatch = runner.invoke(
        cli_app, ["stats", "qoder", qoder_sid, "--storage", "live"]
    )
    assert r_stats_mismatch.exit_code == 1

    r_status = runner.invoke(cli_app, ["status"])
    assert r_status.exit_code == 0, r_status.output
    assert "archived=" in r_status.output and "archive mounts:" in r_status.output

    # `show` and `export` read archived session seamlessly even though live file is deleted!
    r_show = runner.invoke(cli_app, ["show", "qoder", qoder_sid, "--json"])
    assert r_show.exit_code == 0, r_show.output
    show_body = json.loads(r_show.stdout)
    assert show_body["session"]["storage"] == "archive"
    assert any("优惠券" in m["text"] for m in show_body["messages"])

    r_exp = runner.invoke(cli_app, ["export", "claude", claude_sid, "-f", "txt", "-P", "dialogue"])
    assert r_exp.exit_code == 0, r_exp.output
    assert "TAILMARKER7f3a" in r_exp.stdout

    # 8. `archive restore` (by session_id + --agent AND by <agent> <session_id> AND by bundle path)
    restore_target = tmp_path / "restored_qoder"
    r_rest1 = runner.invoke(
        cli_app,
        ["archive", "restore", "qoder", qoder_sid, "--target-root", str(restore_target), "--json"],
    )
    assert r_rest1.exit_code == 0, r_rest1.output
    assert json.loads(r_rest1.stdout)["agent"] == "qoder"
    assert any(restore_target.rglob(f"{qoder_sid}.jsonl"))

    restore_target2 = tmp_path / "restored_claude"
    r_rest2 = runner.invoke(
        cli_app,
        ["archive", "restore", str(claude_bundle), "--target-root", str(restore_target2), "--json"],
    )
    assert r_rest2.exit_code == 0, r_rest2.output
    assert any(restore_target2.rglob(f"{claude_sid}.jsonl"))

    # 9. Cloud -> Local PC transfer lifecycle:
    #    pack-transfer -> export-batch -> receive (on PC) -> purge-cloud (--compact-index --yes)
    r_pack = runner.invoke(
        cli_app, ["archive", "pack-transfer", "--dest-label", "Local PC Archive", "--json"]
    )
    assert r_pack.exit_code == 0, r_pack.output
    pack_res = json.loads(r_pack.stdout)
    assert pack_res["bundle_count"] == 2
    manifest_path = Path(pack_res["manifest_path"])
    assert manifest_path.is_file()

    r_expb = runner.invoke(
        cli_app,
        [
            "archive", "export-batch",
            "--manifest", str(manifest_path),
            "--out-dir", str(export_dir),
            "--split-gb", "0.5",
            "--json",
        ],
    )
    assert r_expb.exit_code == 0, r_expb.output
    expb_res = json.loads(r_expb.stdout)
    assert expb_res["chunk_count"] >= 1 and expb_res["bundle_count"] == 2

    # Receive on simulated Local PC (separate index + archive dir)
    monkeypatch.setenv("SESSIONDEX_INDEX", str(pc_index))
    monkeypatch.setenv("SESSIONDEX_ARCHIVE_DIR", str(pc_arch))
    r_recv = runner.invoke(
        cli_app,
        [
            "archive", "receive",
            "--manifest", str(manifest_path),
            "--source", str(export_dir),
            "--json",
        ],
    )
    assert r_recv.exit_code == 0, r_recv.output
    recv_res = json.loads(r_recv.stdout)
    assert recv_res["all_verified"] is True and recv_res["verified_count"] == 2
    receipt_path = Path(recv_res["receipt_path"])
    assert receipt_path.is_file()
    # Received bundles are immediately searchable on Local PC!
    r_pc_srch = runner.invoke(cli_app, ["search", "TAILMARKER7f3a", "--storage", "archived", "--json"])
    assert r_pc_srch.exit_code == 0 and json.loads(r_pc_srch.stdout)["total"] == 1

    # Switch back to Cloud host: purge-cloud dry-run, refusal without --yes, then purge with --compact-index --yes
    monkeypatch.setenv("SESSIONDEX_INDEX", str(cfg.index_path))
    monkeypatch.setenv("SESSIONDEX_ARCHIVE_DIR", str(cloud_arch))

    r_pc_dry = runner.invoke(
        cli_app, ["archive", "purge-cloud", "--receipt", str(receipt_path), "--dry-run", "--json"]
    )
    assert r_pc_dry.exit_code == 0
    assert json.loads(r_pc_dry.stdout)["purged_count"] == 2
    assert claude_bundle.is_file()  # untouched during dry-run

    r_pc_refuse = runner.invoke(
        cli_app, ["archive", "purge-cloud", "--receipt", str(receipt_path)]
    )
    assert r_pc_refuse.exit_code == 2
    assert claude_bundle.is_file()

    r_pc_go = runner.invoke(
        cli_app,
        [
            "archive", "purge-cloud",
            "--receipt", str(receipt_path),
            "--manifest", str(manifest_path),
            "--compact-index",
            "--yes",
            "--json",
        ],
    )
    assert r_pc_go.exit_code == 0, r_pc_go.output
    pc_go_res = json.loads(r_pc_go.stdout)
    assert pc_go_res["purged_count"] == 2 and pc_go_res["compacted"] is True
    assert not claude_bundle.exists()

    # Now `show` on the purged cloud session surfaces the relocated ledger notice cleanly!
    r_show_rel = runner.invoke(cli_app, ["show", "qoder", qoder_sid])
    assert r_show_rel.exit_code == 1
    assert "Local PC Archive" in r_show_rel.output

    # 10. `archive clean-caches` (dry-run + --apply --yes)
    r_cc_dry = runner.invoke(cli_app, ["archive", "clean-caches", "--json"])
    assert r_cc_dry.exit_code == 0
    cc_dry = json.loads(r_cc_dry.stdout)
    assert cc_dry["dry_run"] is True and cc_dry["cleaned_count"] >= 2
    assert dsh_backup.is_dir() and kimi_sidx.is_dir()

    r_cc_refuse = runner.invoke(cli_app, ["archive", "clean-caches", "--apply"])
    assert r_cc_refuse.exit_code == 2
    assert dsh_backup.is_dir()

    r_cc_apply = runner.invoke(cli_app, ["archive", "clean-caches", "--apply", "--yes", "--json"])
    assert r_cc_apply.exit_code == 0, r_cc_apply.output
    cc_res = json.loads(r_cc_apply.stdout)
    assert cc_res["dry_run"] is False and cc_res["cleaned_count"] >= 2
    assert not dsh_backup.exists() and not kimi_sidx.exists()


def test_cli_mounts_dedup_and_offline_show(cfg, tmp_path, monkeypatch):
    fake_home = tmp_path / "fake_home"
    fake_home.mkdir()
    config_file = tmp_path / "config.toml"
    pri_dir = tmp_path / "pri_arch"
    extra_dir = tmp_path / "extra_arch"
    extra_detached = tmp_path / "extra_arch_detached"
    extra_dir.mkdir()

    env = _env_for(cfg, fake_home=fake_home, config_file=config_file, archive_dir=pri_dir)
    _apply_env(monkeypatch, env)

    # 1. `archive mounts init / add / list / remove`
    r_init = runner.invoke(
        cli_app,
        ["archive", "mounts", "init", str(pri_dir), "--label", "Primary SSD", "--json"],
    )
    assert r_init.exit_code == 0, r_init.output
    assert (pri_dir / SENTINEL_FILENAME).is_file()

    r_add = runner.invoke(
        cli_app,
        [
            "archive", "mounts", "add", "cold_usb", str(extra_dir),
            "--label", "Cold USB", "--removable", "--json",
        ],
    )
    assert r_add.exit_code == 0, r_add.output
    add_res = json.loads(r_add.stdout)
    assert add_res["online"] is True and add_res["removable"] is True
    assert (extra_dir / SENTINEL_FILENAME).is_file()

    r_list = runner.invoke(cli_app, ["archive", "mounts", "list", "--json"])
    assert r_list.exit_code == 0
    listed_mounts = r_list.json() if hasattr(r_list, "json") else json.loads(r_list.stdout)
    assert len(listed_mounts["mounts"]) == 2

    # 2. `archive dedup`: exact duplicate + strict-prefix superset across mounts
    small_sess = _make_sample_session(
        agent="claude", session_id="dedup-root-1", msg_count=2, extra_text="DEDUP1"
    )
    big_sess = _make_sample_session(
        agent="claude", session_id="dedup-root-1", msg_count=4, extra_text="DEDUP1"
    )
    cold_only = _make_sample_session(
        agent="claude", session_id="cold-only-77", msg_count=2, extra_text="COLDONLY77"
    )
    # Write big snapshot on primary + exact copy on extra + strict-prefix snapshot on extra
    write_bundle(pri_dir, "claude", [big_sess], [])
    write_bundle(extra_dir, "claude", [big_sess], [])
    write_bundle(extra_dir, "claude", [small_sess], [])
    write_bundle(extra_dir, "claude", [cold_only], [])

    # Scan archives only via CLI `--archive-only`
    r_sc = runner.invoke(cli_app, ["scan", "--archive-only", "--quiet"])
    assert r_sc.exit_code == 0, r_sc.output

    # Dry-run dedup detects 1 exact dup + 1 prefix superseded
    r_dd_dry = runner.invoke(cli_app, ["archive", "dedup", "--json"])
    assert r_dd_dry.exit_code == 0, r_dd_dry.output
    dd_dry = json.loads(r_dd_dry.stdout)
    assert len(dd_dry["exact_duplicates"]) == 1
    assert len(dd_dry["prefix_superseded"]) == 1
    assert dd_dry["removed_count"] == 0

    # Refusal without --yes
    assert runner.invoke(cli_app, ["archive", "dedup", "--apply"]).exit_code == 2

    # Apply dedup removes both redundant copies
    r_dd_apply = runner.invoke(cli_app, ["archive", "dedup", "--apply", "--yes", "--json"])
    assert r_dd_apply.exit_code == 0, r_dd_apply.output
    dd_apply = json.loads(r_dd_apply.stdout)
    assert dd_apply["removed_count"] == 2
    assert dd_apply["reclaimed_bytes"] > 0

    # 3. Detach cold mount -> `show` and `export` exit code 2 with clear offline message (enriched label + path)!
    extra_dir.rename(extra_detached)
    try:
        r_show_off = runner.invoke(cli_app, ["show", "claude", "cold-only-77"])
        assert r_show_off.exit_code == 2
        assert "offline" in r_show_off.output.lower()
        assert "Cold USB" in r_show_off.output
        assert str(extra_dir) in r_show_off.output

        r_exp_off = runner.invoke(cli_app, ["export", "claude", "cold-only-77"])
        assert r_exp_off.exit_code == 2
        assert "offline" in r_exp_off.output.lower()
        assert "Cold USB" in r_exp_off.output
    finally:
        extra_detached.rename(extra_dir)

    # 4. `archive verify` reports failure (exit code 1) on corrupt bundle
    corrupt_sdx = pri_dir / "claude" / "2023" / "11" / "corrupt.sdx"
    corrupt_sdx.parent.mkdir(parents=True, exist_ok=True)
    corrupt_sdx.write_bytes(b"not a valid zip or sdx bundle")
    r_bad_v = runner.invoke(cli_app, ["archive", "verify", str(corrupt_sdx), "--json"])
    assert r_bad_v.exit_code == 1
    assert json.loads(r_bad_v.stdout)["failed"] == 1
    corrupt_sdx.unlink()

    # 5. `archive mounts remove cold_usb`
    r_rm = runner.invoke(cli_app, ["archive", "mounts", "remove", "cold_usb", "--json"])
    assert r_rm.exit_code == 0, r_rm.output
    rm_res = json.loads(r_rm.stdout)
    assert rm_res["existed"] is True and "cold_usb" not in rm_res["mounts"]


def test_rest_api_special_char_artifact_keys_and_live_archive_config(cfg, tmp_path):
    """Regression: URL-encoded special chars in artifact keys + live PUT /api/config -> GET /api/archives."""
    from urllib.parse import quote

    arch_dir = tmp_path / "arch_special"
    cfg_file = tmp_path / "config.toml"
    ensure_archive_root(arch_dir, label="Special Arch", mount_id="spec-1")

    special_keys = {
        "notes/plan #1?v=2%20+a [ok].md": b"# Special Key Test\n",
        "media/截图 2026 #2+final.png": _sample_png_bytes(),
        "nested/a/b/file%25encoded.txt": b"percent-encoded payload",
    }
    sample = _make_sample_session(
        agent="antigravity",
        session_id="spec-art-0001",
        title="Special Artifact Keys",
    )
    write_bundle(
        arch_dir,
        "antigravity",
        [sample],
        [
            RawEntry(
                relpath=rel,
                data=payload,
                category="media" if rel.endswith(".png") else "sidecar",
            )
            for rel, payload in special_keys.items()
        ],
    )

    test_cfg = dataclasses.replace(
        cfg,
        config_path=cfg_file,
        archive_dir=arch_dir,
    )
    idx = Index(test_cfg.index_path)
    scan(idx, cfg=test_cfg, archive_only=True)
    idx.close()

    client = TestClient(create_app(test_cfg))

    # 1. Special-character artifact keys round-trip cleanly using the exact Web UI segment encoding
    r_list = client.get("/api/sessions/antigravity/spec-art-0001/artifacts")
    assert r_list.status_code == 200
    listed_keys = {a["key"] for a in r_list.json()["artifacts"]}
    assert set(special_keys) <= listed_keys

    for rel, expected_bytes in special_keys.items():
        encoded = "/".join(quote(seg, safe="") for seg in rel.split("/"))
        r_get = client.get(f"/api/sessions/antigravity/spec-art-0001/artifacts/{encoded}")
        assert r_get.status_code == 200, (rel, encoded, r_get.status_code, r_get.text)
        assert r_get.content == expected_bytes
        assert r_get.headers["x-content-type-options"] == "nosniff"

    # 2. Updating restart_required=False archive settings via PUT /api/config reflects live in GET /api/archives
    r_before = client.get("/api/archives")
    assert r_before.status_code == 200
    assert r_before.json()["config"]["include_antigravity_db"] is False
    assert r_before.json()["config"]["compression_level"] == 6

    r_put = client.put(
        "/api/config",
        json={
            "updates": {
                "archive.include_antigravity_db": True,
                "archive.compression_level": 9,
            }
        },
    )
    assert r_put.status_code == 200, r_put.text
    assert r_put.json()["restart_required"] is False

    r_after = client.get("/api/archives")
    assert r_after.status_code == 200
    assert r_after.json()["config"]["include_antigravity_db"] is True
    assert r_after.json()["config"]["compression_level"] == 9


def test_single_session_archive_api_and_cli_prefix(
    cfg: Config, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
):
    """End-to-end single-session archive-plan, POST /archive (CSRF, archive-only,
    purge-source, active-lock 409, already-archived 409), and CLI --session prefix."""
    import orjson

    fake_home = tmp_path / "fake_home"
    fake_home.mkdir(parents=True, exist_ok=True)
    cfg_file = tmp_path / "config.toml"
    arch_dir = tmp_path / "archive"
    test_cfg = dataclasses.replace(
        cfg,
        config_path=cfg_file,
        archive_dir=arch_dir,
    )
    env_map = _env_for(test_cfg, fake_home=fake_home, config_file=cfg_file, archive_dir=arch_dir)
    _apply_env(monkeypatch, env_map)

    sid_keep = "1111aaaa-2222-3333-4444-555566667777"
    sid_purge = "2222bbbb-3333-4444-5555-666677778888"
    sid_cli = "3333cccc-4444-5555-6666-777788889999"
    sid_active = "4444dddd-5555-6666-7777-888899990000"
    old_mtime = time.time() - 7200

    proj_dir = test_cfg.providers["claude"] / "projects" / "-work-demo"
    proj_dir.mkdir(parents=True, exist_ok=True)

    def _write_claude(sid: str, text: str, *, set_old: bool = True) -> Path:
        p = proj_dir / f"{sid}.jsonl"
        lines = [
            orjson.dumps(
                {
                    "type": "user",
                    "sessionId": sid,
                    "cwd": "/work/demo",
                    "timestamp": "2026-10-01T10:00:00Z",
                    "message": {"role": "user", "content": f"Prompt for {text}"},
                }
            ),
            orjson.dumps(
                {
                    "type": "assistant",
                    "sessionId": sid,
                    "cwd": "/work/demo",
                    "timestamp": "2026-10-01T10:01:00Z",
                    "message": {
                        "role": "assistant",
                        "model": "claude-sonnet-4",
                        "content": [{"type": "text", "text": f"Answer for {text}"}],
                    },
                }
            ),
        ]
        p.write_bytes(b"\n".join(lines) + b"\n")
        if set_old:
            os.utime(p, (old_mtime, old_mtime))
        return p

    f_keep = _write_claude(sid_keep, "keep-source-token")
    f_purge = _write_claude(sid_purge, "purge-source-token")
    f_cli = _write_claude(sid_cli, "cli-prefix-token")
    f_active = _write_claude(sid_active, "active-recent-token", set_old=False)

    idx = Index(test_cfg.index_path)
    scan(idx, cfg=test_cfg)
    idx.close()

    client = TestClient(create_app(test_cfg))

    # 1. GET archive-plan on eligible live session (accepts short prefix)
    r_plan = client.get(f"/api/sessions/claude/{sid_keep[:8]}/archive-plan")
    assert r_plan.status_code == 200, r_plan.text
    plan_data = r_plan.json()
    assert plan_data["agent"] == "claude"
    assert plan_data["session_id"] == sid_keep
    assert plan_data["already_archived"] is False
    assert plan_data["eligible"] is True
    assert plan_data["active_reason"] == ""
    assert plan_data["item"]["root_session_id"] == sid_keep
    assert plan_data["item"]["tree_count"] == 1
    assert plan_data["is_sqlite_agent"] is False

    # 2. Cross-origin POST /archive is rejected with 403
    r_csrf = client.post(
        f"/api/sessions/claude/{sid_keep}/archive",
        headers={"Origin": "https://evil.example"},
        json={"purge_source": False},
    )
    assert r_csrf.status_code == 403

    # 3. Active/recent session returns eligible=False in plan and 409 session_active on POST
    r_act_plan = client.get(f"/api/sessions/claude/{sid_active}/archive-plan")
    assert r_act_plan.status_code == 200
    assert r_act_plan.json()["eligible"] is False
    assert r_act_plan.json()["active_reason"]
    r_act_post = client.post(
        f"/api/sessions/claude/{sid_active}/archive",
        json={"purge_source": True},
    )
    assert r_act_post.status_code == 409
    assert r_act_post.json()["error"] == "session_active"
    assert f_active.is_file()

    # 4. POST /archive with purge_source=False keeps live file & flips index to archived
    r_keep = client.post(
        f"/api/sessions/claude/{sid_keep}/archive",
        json={"purge_source": False},
    )
    assert r_keep.status_code == 200, r_keep.text
    keep_res = r_keep.json()
    assert keep_res["ok"] is True
    assert keep_res["purge_source"] is False
    assert keep_res["purged_count"] == 0
    assert keep_res["storage"] == "archive"
    assert f_keep.is_file()

    # Re-plan reports already_archived=True; re-POST returns 409 already_archived
    r_keep_plan2 = client.get(f"/api/sessions/claude/{sid_keep}/archive-plan")
    assert r_keep_plan2.status_code == 200
    assert r_keep_plan2.json()["already_archived"] is True
    r_keep_dup = client.post(
        f"/api/sessions/claude/{sid_keep}/archive",
        json={"purge_source": True},
    )
    assert r_keep_dup.status_code == 409
    assert r_keep_dup.json()["error"] == "already_archived"

    # 5. POST /archive with purge_source=True deletes live file & keeps full messages/artifacts readable
    r_purge = client.post(
        f"/api/sessions/claude/{sid_purge[:8]}/archive",
        json={"purge_source": True},
    )
    assert r_purge.status_code == 200, r_purge.text
    purge_res = r_purge.json()
    assert purge_res["ok"] is True
    assert purge_res["purged_count"] == 1
    assert not f_purge.exists()

    r_msgs = client.get(f"/api/sessions/claude/{sid_purge}/messages")
    assert r_msgs.status_code == 200
    assert r_msgs.json()["session"]["storage"] == "archive"
    assert any("purge-source-token" in (m.get("text") or "") for m in r_msgs.json()["messages"])

    r_arts = client.get(f"/api/sessions/claude/{sid_purge}/artifacts")
    assert r_arts.status_code == 200
    assert r_arts.json()["storage"] == "archive"
    assert len(r_arts.json()["artifacts"]) >= 1

    # 6. CLI `archive plan` & `archive run` support short session-id prefix without --agent
    res_plan = runner.invoke(
        cli_app, ["archive", "plan", "--session", sid_cli[:8], "--json"]
    )
    assert res_plan.exit_code == 0, res_plan.output
    cli_plan = json.loads(res_plan.output)
    assert len(cli_plan["items"]) == 1
    assert cli_plan["items"][0]["root_session_id"] == sid_cli

    res_run = runner.invoke(
        cli_app,
        ["archive", "run", "--session", sid_cli[:8], "--purge-source", "--yes", "--json"],
    )
    assert res_run.exit_code == 0, res_run.output
    cli_run = json.loads(res_run.output)
    assert cli_run["archived_count"] == 1
    assert cli_run["purged_count"] == 1
    assert not f_cli.exists()


