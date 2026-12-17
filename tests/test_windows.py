"""Windows compatibility and cross-platform path regression tests."""
from __future__ import annotations

import json
import os
import sqlite3
import subprocess
import sys
from pathlib import Path, PureWindowsPath

import orjson
import pytest

from sessiondex import search as search_mod
from sessiondex.config import _default_cache_dir, default_provider_paths
from sessiondex.index import Index, SCHEMA
from sessiondex.model import MessageRecord, SessionMeta
from sessiondex.provider import build_providers
from sessiondex.provider.antigravity import AntigravityProvider, _workspace
from sessiondex.provider.base import file_uri_path
from sessiondex.provider.copilot import _uri_path, _vscode_workspace_storage_dirs
from sessiondex.provider.sqlite_provider import connect_readonly, sqlite_readonly_uri
from sessiondex.scanner import scan


def test_contentless_index_uses_portable_fts5_schema(tmp_path):
    assert "contentless_delete" not in SCHEMA
    index = Index(tmp_path / "index.sqlite")
    try:
        session_row = index.upsert_session(
            SessionMeta(agent="claude", session_id="windows-sqlite")
        )
        index.upsert_message(
            MessageRecord(
                agent="claude",
                session_id="windows-sqlite",
                role="user",
                ts_ms=0,
                text="Windows 中文全文检索",
                locator={"path": "C:/work/session.jsonl", "line": 1},
            ),
            session_row,
        )
        assert search_mod.search_messages(index, "中文")["total"] == 1
    finally:
        index.close()


def test_windows_cache_dir_honors_local_appdata(tmp_path, monkeypatch):
    monkeypatch.delenv("SESSIONDEX_FAKE_HOME", raising=False)
    local = tmp_path / "Local App Data"
    monkeypatch.setenv("LOCALAPPDATA", str(local))
    assert _default_cache_dir(tmp_path / "home", "win32") == local / "sessiondex"


def test_windows_cache_dir_falls_back_to_home(tmp_path, monkeypatch):
    monkeypatch.delenv("SESSIONDEX_FAKE_HOME", raising=False)
    monkeypatch.delenv("LOCALAPPDATA", raising=False)
    home = tmp_path / "home"
    assert _default_cache_dir(home, "win32") == home / "AppData" / "Local" / "sessiondex"


def test_fake_home_isolates_platform_cache(tmp_path, monkeypatch):
    home = tmp_path / "fake-home"
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(home))
    monkeypatch.setenv("LOCALAPPDATA", str(tmp_path / "real-local"))
    assert _default_cache_dir(home, "win32") == home / "AppData" / "Local" / "sessiondex"


def test_opencode_native_db_override(tmp_path, monkeypatch):
    db = tmp_path / "custom opencode" / "custom.db"
    monkeypatch.delenv("SESSIONDEX_FAKE_HOME", raising=False)
    monkeypatch.delenv("SESSIONDEX_PROVIDERS_DIR", raising=False)
    monkeypatch.delenv("SESSIONDEX_OPENCODE_DB", raising=False)
    monkeypatch.setenv("OPENCODE_DB", str(db))
    assert default_provider_paths()["opencode"] == db

    explicit = tmp_path / "explicit.db"
    monkeypatch.setenv("SESSIONDEX_OPENCODE_DB", str(explicit))
    assert default_provider_paths()["opencode"] == explicit


def test_copilot_native_home_override(tmp_path, monkeypatch):
    home = tmp_path / "Copilot Home"
    monkeypatch.delenv("SESSIONDEX_FAKE_HOME", raising=False)
    monkeypatch.delenv("SESSIONDEX_PROVIDERS_DIR", raising=False)
    monkeypatch.delenv("SESSIONDEX_COPILOT_DIR", raising=False)
    monkeypatch.setenv("COPILOT_HOME", str(home))
    assert default_provider_paths()["copilot"] == home

    explicit = tmp_path / "Explicit Copilot"
    monkeypatch.setenv("SESSIONDEX_COPILOT_DIR", str(explicit))
    assert default_provider_paths()["copilot"] == explicit


@pytest.mark.parametrize(
    "uri, expected",
    [
        ("file:///C:/Users/Alice/My%20Project", "C:/Users/Alice/My Project"),
        ("file:///c%3A/Users/Alice", "c:/Users/Alice"),
        ("file://C:/Users/Alice/Proj", "C:/Users/Alice/Proj"),
        ("file://server/share/Project", "//server/share/Project"),
        ("file:////server/share/Project", "//server/share/Project"),
        ("file:///home/user/proj", "/home/user/proj"),
        ("https://example.com/file", ""),
        ("not a uri", ""),
    ],
)
def test_file_uri_paths(uri, expected):
    assert file_uri_path(uri) == expected
    assert _uri_path(uri) == expected


def test_antigravity_windows_workspace_uri():
    raw = json.dumps(["file:///C:/work/My%20Project"])
    assert _workspace(raw) == "C:/work/My Project"
    assert _workspace(json.dumps(["file://server/share/Project"])) == "//server/share/Project"


def test_sqlite_readonly_handles_spaces_unicode_and_uri_characters(tmp_path):
    db = tmp_path / "数据库 #1100%" / "opencode.db"
    db.parent.mkdir()
    conn = sqlite3.connect(db)
    conn.execute("CREATE TABLE message(id TEXT)")
    conn.execute("INSERT INTO message VALUES('m1')")
    conn.commit()
    conn.close()

    readonly = connect_readonly(db)
    try:
        assert readonly.execute("SELECT id FROM message").fetchone()[0] == "m1"
        with pytest.raises(sqlite3.OperationalError):
            readonly.execute("CREATE TABLE should_not_write(id INTEGER)")
    finally:
        readonly.close()


def test_antigravity_reads_special_paths_and_utf8_annotations(tmp_path):
    root = tmp_path / "agy #1100%"
    root.mkdir()
    db = root / "conversation_summaries.db"
    conn = sqlite3.connect(db)
    conn.execute(
        "CREATE TABLE conversation_summaries ("
        "conversation_id TEXT, title TEXT, workspace_uris TEXT, parent_conversation_id TEXT)"
    )
    conn.execute(
        "INSERT INTO conversation_summaries VALUES(?,?,?,?)",
        ("sid", "覆盖率检查", json.dumps(["file:///C:/work/项目"]), ""),
    )
    conn.commit()
    conn.close()
    (root / "annotations").mkdir()
    (root / "annotations" / "sid.pbtxt").write_bytes('title:"中文标题"\n'.encode())

    provider = AntigravityProvider(root)
    summaries = provider._summaries()
    assert summaries is not None
    assert summaries["sid"]["title"] == "覆盖率检查"
    assert summaries["sid"]["cwd"] == "C:/work/项目"
    assert provider._annotation_title("sid") == "中文标题"


def test_vscode_dirs_honor_appdata_and_portable_mode(tmp_path, monkeypatch):
    monkeypatch.delenv("SESSIONDEX_FAKE_HOME", raising=False)
    appdata = tmp_path / "Roaming Custom"
    portable = tmp_path / "VS Code Portable"
    monkeypatch.setenv("APPDATA", str(appdata))
    monkeypatch.setenv("VSCODE_PORTABLE", str(portable))

    dirs = _vscode_workspace_storage_dirs(tmp_path / "home")
    assert appdata / "Code" / "User" / "workspaceStorage" in dirs
    assert appdata / "Code - Insiders" / "User" / "workspaceStorage" in dirs
    assert portable / "user-data" / "User" / "workspaceStorage" in dirs


def test_vscode_dirs_ignore_empty_env_vars(tmp_path, monkeypatch):
    monkeypatch.delenv("SESSIONDEX_FAKE_HOME", raising=False)
    monkeypatch.setenv("APPDATA", "")
    monkeypatch.setenv("XDG_CONFIG_HOME", "")
    monkeypatch.setenv("VSCODE_PORTABLE", "")
    home = tmp_path / "home"
    dirs = _vscode_workspace_storage_dirs(home)
    assert home / "AppData" / "Roaming" / "Code" / "User" / "workspaceStorage" in dirs
    assert home / ".config" / "Code" / "User" / "workspaceStorage" in dirs
    assert Path("Code") / "User" / "workspaceStorage" not in dirs


def test_sqlite_readonly_uri_handles_windows_drive_unc_and_extended_paths():
    assert (
        sqlite_readonly_uri(PureWindowsPath(r"C:\Users\Alice\db #100%.sqlite"))
        == "file:///C:/Users/Alice/db%20%23100%25.sqlite?mode=ro"
    )
    unc_uri = sqlite_readonly_uri(PureWindowsPath(r"\\server\share\dir\db #1%.sqlite"))
    assert unc_uri == "file:////server/share/dir/db%20%231%25.sqlite?mode=ro"
    # SQLite must accept the UNC URI syntax without raising "invalid uri authority"
    with pytest.raises(sqlite3.OperationalError) as exc_info:
        sqlite3.connect(unc_uri, uri=True)
    assert "invalid uri authority" not in str(exc_info.value).lower()
    assert (
        sqlite_readonly_uri(PureWindowsPath(r"\\?\C:\Users\Alice\db.sqlite"))
        == "file:///C:/Users/Alice/db.sqlite?mode=ro"
    )
    assert (
        sqlite_readonly_uri(PureWindowsPath(r"\\?\UNC\server\share\db.sqlite"))
        == "file:////server/share/db.sqlite?mode=ro"
    )


def test_connect_readonly_reraises_database_error_without_cache_dir(tmp_path):
    broken = tmp_path / "broken.sqlite"
    broken.write_bytes(b"not a sqlite database")
    with pytest.raises(sqlite3.DatabaseError):
        connect_readonly(broken, cache_dir=None)


def test_windows_cwd_filter_normalizes_slashes_and_case(tmp_path):
    index = Index(tmp_path / "index.sqlite")
    try:
        samples = [
            ("claude", "win-backslash", r"C:\work\My Project", "m-bs"),
            ("copilot", "win-forward", "C:/work/My Project", "m-fw"),
            ("antigravity", "win-lower", "c:/work/My Project", "m-lo"),
            ("copilot", "win-unc", "//server/share/Repo", "m-unc"),
            ("claude", "posix-case", "/home/user/Proj", "m-posix"),
        ]
        for i, (agent, sid, cwd, model_name) in enumerate(samples, start=1):
            srow = index.upsert_session(SessionMeta(agent=agent, session_id=sid, cwd=cwd))
            index.upsert_message(
                MessageRecord(
                    agent=agent,
                    session_id=sid,
                    role="assistant",
                    ts_ms=1000 * i,
                    text=f"cwdtest {sid}",
                    model=model_name,
                    locator={"kind": "jsonl", "path": f"/tmp/{sid}.jsonl", "line": 1},
                ),
                srow,
            )

        by_bs = search_mod.search_messages(index, "cwdtest", cwd=r"C:\work\My Project")
        assert {it["session"]["session_id"] for it in by_bs["items"]} == {
            "win-backslash", "win-forward", "win-lower"
        }
        by_fw = search_mod.search_messages(index, "cwdtest", cwd="C:/work/my project")
        assert {it["session"]["session_id"] for it in by_fw["items"]} == {
            "win-backslash", "win-forward", "win-lower"
        }
        by_unc = search_mod.search_messages(index, "cwdtest", cwd=r"\\SERVER\share\repo")
        assert [it["session"]["session_id"] for it in by_unc["items"]] == ["win-unc"]

        # list_models uses the same Windows cwd normalization
        models = {m["model"] for m in search_mod.list_models(index, cwd=r"C:\work\My Project")}
        assert models == {"m-bs", "m-fw", "m-lo"}

        # POSIX paths remain case-sensitive
        assert search_mod.search_messages(index, "cwdtest", cwd="/home/user/proj")["total"] == 0
        assert search_mod.search_messages(index, "cwdtest", cwd="/home/user/Proj")["total"] == 1
    finally:
        index.close()


def test_build_providers_discovers_vscode_copilot_without_dot_copilot(tmp_path, monkeypatch):
    fake_home = tmp_path / "fake-home"
    chat = (
        fake_home / "AppData" / "Roaming" / "Code" / "User" / "workspaceStorage"
        / "ws1" / "chatSessions" / "vscode-only.json"
    )
    chat.parent.mkdir(parents=True)
    chat.write_bytes(orjson.dumps({
        "version": 3,
        "sessionId": "vscode-only",
        "creationDate": 1000,
        "customTitle": "VS Code Only Session",
        "requests": [{
            "requestId": "r1",
            "timestamp": 1000,
            "message": {"text": "VSCODEONLYMARKER"},
            "response": [{"value": "hello from vscode"}],
        }],
    }))
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(fake_home))
    monkeypatch.delenv("SESSIONDEX_PROVIDERS_DIR", raising=False)
    monkeypatch.delenv("SESSIONDEX_COPILOT_DIR", raising=False)
    monkeypatch.delenv("COPILOT_HOME", raising=False)
    assert not (fake_home / ".copilot").exists()

    providers = build_providers(only=["copilot"])
    assert "copilot" in providers
    metas = providers["copilot"].discover()
    assert [m.session_id for m in metas] == ["vscode-only"]

    # SESSIONDEX_PROVIDERS_DIR must isolate copilot from host/home VS Code storage
    isolated_dir = tmp_path / "isolated-providers"
    (isolated_dir / "copilot").mkdir(parents=True)
    monkeypatch.setenv("SESSIONDEX_PROVIDERS_DIR", str(isolated_dir))
    isolated = build_providers(only=["copilot"])
    assert isolated["copilot"].discover() == []


@pytest.mark.skipif(os.name != "nt", reason="Windows pipe encoding regression")
def test_cli_json_pipe_is_utf8_under_legacy_locale(cfg, built):
    index = Index(cfg.index_path)
    scan(index, cfg=cfg, providers=build_providers(cfg, only=["claude"]))
    index.close()
    env = os.environ.copy()
    env.update({
        "PYTHONIOENCODING": "gbk",
        "PYTHONUTF8": "0",
        "SESSIONDEX_INDEX": str(cfg.index_path),
        "SESSIONDEX_CACHE_DIR": str(cfg.cache_dir),
        "SESSIONDEX_PROVIDERS_DIR": str(cfg.index_path.parent / "providers"),
        "SESSIONDEX_CLAUDE_DIR": str(cfg.providers["claude"]),
    })
    result = subprocess.run(
        [
            sys.executable,
            "-c",
            "from sessiondex.cli import main; main()",
            "search",
            "ch011",
            "--agent",
            "claude",
            "--json",
        ],
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    assert result.returncode == 0, result.stderr.decode("utf-8", errors="replace")
    assert json.loads(result.stdout)["total"] >= 1
