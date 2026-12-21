"""macOS compatibility and platform-specific regression tests."""
from __future__ import annotations

import json
import sqlite3
import unicodedata
from pathlib import Path

import orjson
import pytest
from typer.testing import CliRunner

from sessiondex import search as search_mod
from sessiondex import tokenize
from sessiondex.cli import app as cli_app
from sessiondex.config import Config, _default_cache_dir, default_provider_paths, load_config
from sessiondex.index import Index
from sessiondex.model import MessageRecord, SessionMeta
from sessiondex.provider import build_providers
from sessiondex.provider.antigravity import AntigravityProvider
from sessiondex.provider.base import file_uri_path
from sessiondex.provider.claude import ClaudeProvider
from sessiondex.provider.copilot import CopilotProvider, _vscode_user_dirs
from sessiondex.provider.kimi import KimiProvider
from sessiondex.provider.sqlite_provider import _open_snapshot
from sessiondex.scanner import scan

runner = CliRunner()


# -- config & environment variables -------------------------------------------


def test_macos_cache_dir_and_empty_env_vars(tmp_path, monkeypatch):
    home = tmp_path / "home"
    monkeypatch.delenv("SESSIONDEX_FAKE_HOME", raising=False)
    monkeypatch.delenv("XDG_CACHE_HOME", raising=False)
    assert _default_cache_dir(home, "darwin") == home / ".cache" / "sessiondex"

    custom_xdg = tmp_path / "xdg-cache"
    monkeypatch.setenv("XDG_CACHE_HOME", str(custom_xdg))
    assert _default_cache_dir(home, "darwin") == custom_xdg / "sessiondex"

    monkeypatch.setenv("XDG_CACHE_HOME", "")
    assert _default_cache_dir(home, "darwin") == home / ".cache" / "sessiondex"

    # Empty SESSIONDEX_* env vars fall back to defaults instead of breaking paths/ints
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(home))
    monkeypatch.setenv("SESSIONDEX_CACHE_DIR", "")
    monkeypatch.setenv("SESSIONDEX_INDEX", "")
    monkeypatch.setenv("SESSIONDEX_HOST", "")
    monkeypatch.setenv("SESSIONDEX_PORT", "")
    monkeypatch.setenv("SESSIONDEX_SCAN_INTERVAL", "")
    cfg = load_config()
    assert cfg.cache_dir == home / ".cache" / "sessiondex"
    assert cfg.index_path == cfg.cache_dir / "index.sqlite"
    assert cfg.host == "127.0.0.1"
    assert cfg.port == 8765
    assert cfg.scan_interval == 300


def test_claude_config_dir_and_xdg_data_home_precedence(tmp_path, monkeypatch):
    monkeypatch.delenv("SESSIONDEX_FAKE_HOME", raising=False)
    monkeypatch.delenv("SESSIONDEX_PROVIDERS_DIR", raising=False)
    monkeypatch.delenv("SESSIONDEX_CLAUDE_DIR", raising=False)
    monkeypatch.delenv("SESSIONDEX_OPENCODE_DB", raising=False)
    monkeypatch.delenv("OPENCODE_DB", raising=False)

    claude_cfg = tmp_path / "claude-work"
    xdg_data = tmp_path / "xdg-data"
    monkeypatch.setenv("CLAUDE_CONFIG_DIR", str(claude_cfg))
    monkeypatch.setenv("XDG_DATA_HOME", str(xdg_data))

    paths = default_provider_paths()
    assert paths["claude"] == claude_cfg
    assert paths["opencode"] == xdg_data / "opencode" / "opencode.db"

    # OPENCODE_DB overrides XDG_DATA_HOME; SESSIONDEX_* overrides native vars
    native_oc = tmp_path / "native-opencode.db"
    monkeypatch.setenv("OPENCODE_DB", str(native_oc))
    assert default_provider_paths()["opencode"] == native_oc

    explicit_claude = tmp_path / "explicit-claude"
    explicit_oc = tmp_path / "explicit-opencode.db"
    monkeypatch.setenv("SESSIONDEX_CLAUDE_DIR", str(explicit_claude))
    monkeypatch.setenv("SESSIONDEX_OPENCODE_DB", str(explicit_oc))
    paths = default_provider_paths()
    assert paths["claude"] == explicit_claude
    assert paths["opencode"] == explicit_oc

    # SESSIONDEX_FAKE_HOME isolates from host CLAUDE_CONFIG_DIR and XDG_DATA_HOME
    fake_home = tmp_path / "fake-home"
    monkeypatch.delenv("SESSIONDEX_CLAUDE_DIR", raising=False)
    monkeypatch.delenv("SESSIONDEX_OPENCODE_DB", raising=False)
    monkeypatch.delenv("OPENCODE_DB", raising=False)
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(fake_home))
    isolated = default_provider_paths()
    assert isolated["claude"] == fake_home / ".claude"
    assert isolated["opencode"] == fake_home / ".local" / "share" / "opencode" / "opencode.db"


# -- macOS VS Code Copilot Chat (emptyWindowChatSessions & profiles) ----------


def test_macos_vscode_copilot_empty_window_and_profiles(tmp_path, monkeypatch):
    fake_home = tmp_path / "fake-home"
    app_support = fake_home / "Library" / "Application Support"

    # 1. Empty-window chat session in Code/User/globalStorage/emptyWindowChatSessions
    ew_chat = (
        app_support / "Code" / "User" / "globalStorage"
        / "emptyWindowChatSessions" / "ew-session-1.json"
    )
    ew_chat.parent.mkdir(parents=True)
    ew_chat.write_bytes(orjson.dumps({
        "version": 3,
        "sessionId": "ew-session-1",
        "creationDate": 1000,
        "customTitle": "Empty Window Chat",
        "requests": [{
            "requestId": "r1",
            "timestamp": 1000,
            "modelId": "copilot/gpt-5",
            "message": {"text": "MACEMPTYWINDOWMARKER"},
            "response": [{"value": "reply in empty window"}],
        }],
    }))

    # 2. Profile-scoped empty-window chat session
    prof_chat = (
        app_support / "Code" / "User" / "profiles" / "work-profile"
        / "globalStorage" / "emptyWindowChatSessions" / "prof-session-1.json"
    )
    prof_chat.parent.mkdir(parents=True)
    prof_chat.write_bytes(orjson.dumps({
        "version": 3,
        "sessionId": "prof-session-1",
        "creationDate": 2000,
        "customTitle": "Profile Chat",
        "requests": [{
            "requestId": "r1",
            "timestamp": 2000,
            "message": {"text": "MACPROFILEMARKER"},
            "response": [{"value": "reply in profile"}],
        }],
    }))

    # 3. Code - Insiders workspaceStorage session with macOS file:// URI
    ins_ws = app_support / "Code - Insiders" / "User" / "workspaceStorage" / "ws1"
    ins_chat = ins_ws / "chatSessions" / "ins-session-1.jsonl"
    ins_chat.parent.mkdir(parents=True)
    (ins_ws / "workspace.json").write_text(
        json.dumps({"folder": "file:///Users/alice/My%20Project"}),
        encoding="utf-8",
    )
    ins_chat.write_bytes(orjson.dumps({
        "kind": 0,
        "v": {
            "version": 3,
            "sessionId": "ins-session-1",
            "creationDate": 3000,
            "customTitle": "Insiders macOS Chat",
            "requests": [{
                "requestId": "r1",
                "timestamp": 3000,
                "message": {"text": "MACINSIDERSMARKER"},
                "response": [{"value": "reply in insiders"}],
            }],
        },
    }) + b"\n")

    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(fake_home))
    monkeypatch.delenv("SESSIONDEX_PROVIDERS_DIR", raising=False)
    monkeypatch.delenv("SESSIONDEX_COPILOT_DIR", raising=False)
    monkeypatch.delenv("COPILOT_HOME", raising=False)
    assert not (fake_home / ".copilot").exists()

    providers = build_providers(only=["copilot"])
    assert "copilot" in providers
    metas = {m.session_id: m for m in providers["copilot"].discover()}
    assert set(metas) == {"ew-session-1", "prof-session-1", "ins-session-1"}
    assert metas["ew-session-1"].cwd == ""
    assert metas["ew-session-1"].title == "Empty Window Chat"
    assert metas["prof-session-1"].cwd == ""
    assert metas["ins-session-1"].cwd == "/Users/alice/My Project"

    idx = Index(tmp_path / "index.sqlite")
    try:
        scan(idx, providers=providers)
        assert search_mod.search_messages(idx, "MACEMPTYWINDOWMARKER")["total"] == 1
        assert search_mod.search_messages(idx, "MACPROFILEMARKER")["total"] == 1
        assert search_mod.search_messages(idx, "MACINSIDERSMARKER")["total"] == 1
    finally:
        idx.close()

    # Pointing SESSIONDEX_COPILOT_DIR directly at a VS Code User directory discovers both
    user_provider = CopilotProvider(app_support / "Code" / "User")
    user_sids = {m.session_id for m in user_provider.discover()}
    assert user_sids == {"ew-session-1", "prof-session-1"}

    # Code - Exploration is included in macOS VS Code User dirs
    assert (
        app_support / "Code - Exploration" / "User"
        in _vscode_user_dirs(fake_home)
    )


def test_copilot_has_storage_when_only_empty_window_exists(tmp_path, monkeypatch):
    fake_home = tmp_path / "fake-home"
    ew_dir = (
        fake_home / "Library" / "Application Support" / "Code" / "User"
        / "globalStorage" / "emptyWindowChatSessions"
    )
    ew_dir.mkdir(parents=True)
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(fake_home))
    monkeypatch.delenv("SESSIONDEX_PROVIDERS_DIR", raising=False)
    monkeypatch.delenv("SESSIONDEX_COPILOT_DIR", raising=False)
    monkeypatch.delenv("COPILOT_HOME", raising=False)

    assert "copilot" in build_providers(only=["copilot"])


# -- Claude nested workflow subagents & title records -------------------------


def test_claude_nested_workflow_subagents_and_title_records(tmp_path):
    sid = "aaaaaaaa-1111-4222-8333-000000000001"
    proj = tmp_path / "projects" / "-Users-alice-demo"
    main = proj / f"{sid}.jsonl"
    flat_sub = proj / sid / "subagents" / "agent-flat.jsonl"
    nested_sub = proj / sid / "subagents" / "workflows" / "wf_abc123" / "agent-nested.jsonl"

    def write_jsonl(path: Path, rows: list[dict]) -> None:
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(b"".join(orjson.dumps(r) + b"\n" for r in rows))

    write_jsonl(main, [
        {
            "type": "user",
            "sessionId": sid,
            "timestamp": "2026-10-20T10:00:00Z",
            "cwd": "/Users/alice/demo",
            "message": {"role": "user", "content": "main prompt"},
        },
        {"type": "ai-title", "sessionId": sid, "aiTitle": "Auto AI Title"},
        {"type": "custom-title", "sessionId": sid, "customTitle": "Pinned Custom Title"},
        # Later ai-title must not overwrite an explicit custom-title
        {"type": "ai-title", "sessionId": sid, "aiTitle": "Later AI Title"},
    ])
    write_jsonl(flat_sub, [
        {
            "type": "assistant",
            "sessionId": sid,
            "isSidechain": True,
            "timestamp": "2026-10-20T10:01:00Z",
            "cwd": "/Users/alice/demo",
            "message": {"role": "assistant", "content": [{"type": "text", "text": "FLATSUBMARKER"}]},
        }
    ])
    write_jsonl(nested_sub, [
        {
            "type": "assistant",
            "sessionId": sid,
            "isSidechain": True,
            "timestamp": "2026-10-20T10:02:00Z",
            "cwd": "/Users/alice/demo",
            "message": {"role": "assistant", "content": [{"type": "text", "text": "NESTEDSUBMARKER"}]},
        }
    ])

    provider = ClaudeProvider(tmp_path)
    metas = provider.discover()
    assert len(metas) == 1
    assert metas[0].session_id == sid
    assert len(metas[0].sources) == 3

    idx = Index(tmp_path / "index.sqlite")
    try:
        scan(idx, providers={"claude": provider})
        sess = idx.get_session("claude", sid)
        assert sess is not None
        assert sess["title"] == "Pinned Custom Title"
        assert sess["msg_count"] == 3

        nested_hits = search_mod.search_messages(idx, "NESTEDSUBMARKER", subagent=True)
        assert nested_hits["total"] == 1
        assert nested_hits["items"][0]["session"]["session_id"] == sid
        assert search_mod.search_messages(idx, "FLATSUBMARKER", subagent=True)["total"] == 1

        # Later ai-title in an incremental append must NOT overwrite custom-title
        with main.open("ab") as fh:
            fh.write(
                orjson.dumps({"type": "ai-title", "sessionId": sid, "aiTitle": "Appended AI Title"})
                + b"\n"
            )
        scan(idx, providers={"claude": provider})
        assert idx.get_session("claude", sid)["title"] == "Pinned Custom Title"
    finally:
        idx.close()

    # Main transcript under an ancestor directory named "subagents" stays non-subagent
    tricky_root = tmp_path / "subagents" / "claude-root"
    tricky_sid = "bbbbbbbb-1111-4222-8333-000000000003"
    tricky_main = tricky_root / "projects" / "-Users-alice-demo" / f"{tricky_sid}.jsonl"
    write_jsonl(tricky_main, [
        {
            "type": "user",
            "sessionId": tricky_sid,
            "timestamp": "2026-10-20T12:00:00Z",
            "cwd": "/Users/alice/demo",
            "message": {"role": "user", "content": "NOTSUBAGENTMARKER"},
        }
    ])
    tricky_provider = ClaudeProvider(tricky_root)
    tricky_out = []
    tricky_provider.scan_source(str(tricky_main), tricky_provider.discover()[0], None, tricky_out.append)
    assert len(tricky_out) == 1
    assert tricky_out[0].subagent is False
    assert tricky_out[0].session_id == tricky_sid

    # Session with only ai-title uses it
    sid2 = "aaaaaaaa-1111-4222-8333-000000000002"
    write_jsonl(proj / f"{sid2}.jsonl", [
        {
            "type": "user",
            "sessionId": sid2,
            "timestamp": "2026-10-20T11:00:00Z",
            "cwd": "/Users/alice/demo",
            "message": {"role": "user", "content": "second prompt"},
        },
        {"type": "ai-title", "sessionId": sid2, "aiTitle": "Only AI Title"},
    ])
    idx2 = Index(tmp_path / "index2.sqlite")
    try:
        scan(idx2, providers={"claude": provider})
        assert idx2.get_session("claude", sid2)["title"] == "Only AI Title"
    finally:
        idx2.close()


# -- Kimi workDir & Copilot workspace.yaml summary ----------------------------


def test_kimi_workdir_fallback_and_copilot_workspace_yaml_summary(tmp_path):
    kimi_root = tmp_path / "kimi"
    sess_dir = kimi_root / "sessions" / "wd_alice_1234" / "session_mac1"
    wire = sess_dir / "agents" / "main" / "wire.jsonl"
    wire.parent.mkdir(parents=True)
    (sess_dir / "state.json").write_text(
        json.dumps({
            "id": "session_mac1",
            "title": "macOS Kimi Session",
            "workDir": "/Users/alice/Documents/repo",
            "createdAt": "2026-10-22T03:00:00Z",
            "updatedAt": "2026-10-22T03:05:00Z",
            "agents": {"main": {}},
        }),
        encoding="utf-8",
    )
    wire.write_bytes(b"")
    meta = KimiProvider(kimi_root).discover()[0]
    assert meta.cwd == "/Users/alice/Documents/repo"
    assert meta.title == "macOS Kimi Session"

    cp_root = tmp_path / "copilot"
    ev = cp_root / "session-state" / "state-mac-1" / "events.jsonl"
    ev.parent.mkdir(parents=True)
    (ev.parent / "workspace.yaml").write_text(
        "id: state-mac-1\ncwd: /Users/alice/Documents/repo\nsummary: macOS CLI Summary\n",
        encoding="utf-8",
    )
    ev.write_bytes(b"")
    cp_meta = CopilotProvider(cp_root).discover()[0]
    assert cp_meta.title == "macOS CLI Summary"
    assert cp_meta.cwd == "/Users/alice/Documents/repo"


# -- Antigravity WAL snapshot fallback & snapshot collision safety ------------


def test_antigravity_summaries_wal_snapshot_fallback(tmp_path, monkeypatch):
    root = tmp_path / "antigravity"
    conv_id = "mac-wal-conv-1"
    transcript = (
        root / "brain" / conv_id / ".system_generated" / "logs" / "transcript_full.jsonl"
    )
    transcript.parent.mkdir(parents=True)
    transcript.write_bytes(
        orjson.dumps({
            "type": "USER_INPUT",
            "created_at": "2026-10-23T09:00:00Z",
            "content": "<USER_REQUEST>\nmacOS WAL test\n</USER_REQUEST>",
        })
        + b"\n"
    )
    (root / "conversations").mkdir()
    (root / "conversations" / f"{conv_id}.db").write_bytes(b"")

    db = root / "conversation_summaries.db"
    conn = sqlite3.connect(db)
    conn.execute("PRAGMA journal_mode=WAL")
    conn.execute(
        "CREATE TABLE conversation_summaries ("
        "conversation_id TEXT, title TEXT, workspace_uris TEXT, parent_conversation_id TEXT)"
    )
    conn.execute(
        "INSERT INTO conversation_summaries VALUES(?,?,?,?)",
        (conv_id, "Recovered WAL Title", json.dumps(["file:///Users/alice/proj"]), ""),
    )
    conn.commit()
    conn.close()

    real_connect = sqlite3.connect

    def flaky_connect(target, *args, **kwargs):
        if kwargs.get("uri") and "mode=ro" in str(target):
            raise sqlite3.OperationalError("unable to open database file (stale WAL)")
        return real_connect(target, *args, **kwargs)

    monkeypatch.setattr(sqlite3, "connect", flaky_connect)

    cache_dir = tmp_path / "cache"
    provider = AntigravityProvider(root, cache_dir=cache_dir)
    metas = provider.discover()
    assert len(metas) == 1
    assert metas[0].title == "Recovered WAL Title"
    assert metas[0].cwd == "/Users/alice/proj"
    assert list((cache_dir / "snapshots").glob("conversation_summaries-*"))

    # Without cache_dir, unreadable DB gracefully yields no metadata without crashing
    no_cache = AntigravityProvider(root, cache_dir=None)
    assert no_cache._summaries() is None


def test_open_snapshot_isolates_same_stem_databases(tmp_path):
    cache_dir = tmp_path / "cache"
    db1 = tmp_path / "a" / "db.sqlite"
    db2 = tmp_path / "b" / "db.sqlite"
    for db, val in ((db1, "from_a"), (db2, "from_b")):
        db.parent.mkdir(parents=True)
        c = sqlite3.connect(db)
        c.execute("CREATE TABLE t(v TEXT)")
        c.execute("INSERT INTO t VALUES(?)", (val,))
        c.commit()
        c.close()

    c1 = _open_snapshot(db1, cache_dir)
    c2 = _open_snapshot(db2, cache_dir)
    try:
        assert c1.execute("SELECT v FROM t").fetchone()[0] == "from_a"
        assert c2.execute("SELECT v FROM t").fetchone()[0] == "from_b"
        snaps = [p for p in (cache_dir / "snapshots").iterdir() if p.is_dir()]
        assert len(snaps) == 2
    finally:
        c1.close()
        c2.close()


# -- Unicode NFD/NFC normalization (macOS filesystem) -------------------------


def test_unicode_nfd_nfc_tokenization_search_and_file_uri(tmp_path):
    # macOS HFS+/APFS filenames and URIs can be NFD while user queries are NFC
    korean_nfc = "한글문서"
    korean_nfd = unicodedata.normalize("NFD", korean_nfc)
    japanese_nfc = "がんばる"
    japanese_nfd = unicodedata.normalize("NFD", japanese_nfc)
    accent_nfc = "Café"
    accent_nfd = unicodedata.normalize("NFD", accent_nfc)

    assert tokenize.tokenize(korean_nfd) == tokenize.tokenize(korean_nfc)
    assert tokenize.tokenize(japanese_nfd) == tokenize.tokenize(japanese_nfc)
    assert tokenize.tokenize(accent_nfd) == tokenize.tokenize(accent_nfc)

    # NFD percent-encoded file:// and vscode-remote:// URIs decode to NFC paths
    assert file_uri_path("file:///Users/alice/Cafe%CC%81/proj") == "/Users/alice/Café/proj"
    from sessiondex.provider.copilot import _workspace_cwd

    remote_ws = tmp_path / "workspaceStorage" / "nfd-remote"
    remote_chat = remote_ws / "chatSessions" / "s1.jsonl"
    remote_chat.parent.mkdir(parents=True)
    (remote_ws / "workspace.json").write_text(
        json.dumps({"folder": "vscode-remote://ssh-remote%2Bhost/Users/alice/Cafe%CC%81"}),
        encoding="utf-8",
    )
    assert _workspace_cwd(remote_chat) == "/Users/alice/Café"

    idx = Index(tmp_path / "index.sqlite")
    try:
        nfd_cwd = f"/Users/alice/{accent_nfd}"
        srow = idx.upsert_session(SessionMeta(agent="claude", session_id="nfd-test", cwd=nfd_cwd))
        idx.upsert_message(
            MessageRecord(
                agent="claude",
                session_id="nfd-test",
                role="user",
                ts_ms=1000,
                text=f"Opened {korean_nfd} and {japanese_nfd} in {accent_nfd}",
                locator={"kind": "jsonl", "path": "/tmp/nfd.jsonl", "line": 1},
            ),
            srow,
        )
        # NFC queries match NFD text AND highlight snippets with <mark>, plus match NFD cwd
        k_hits = search_mod.search_messages(idx, korean_nfc, cwd=f"/Users/alice/{accent_nfc}")
        assert k_hits["total"] == 1
        assert "<mark>" in k_hits["items"][0]["snippet"]
        j_hits = search_mod.search_messages(idx, japanese_nfc)
        assert j_hits["total"] == 1
        assert "<mark>" in j_hits["items"][0]["snippet"]
        assert search_mod.search_messages(idx, korean_nfd)["total"] == 1
    finally:
        idx.close()


# -- macOS zsh --cwd tilde expansion & trailing slash -------------------------


def test_cwd_filter_tilde_and_trailing_slash(tmp_path, monkeypatch):
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", "/Users/alice")
    idx = Index(tmp_path / "index.sqlite")
    try:
        samples = [
            ("s1", "/Users/alice/Documents/proj"),
            ("s2", "/Users/alice/Documents/proj/sub"),
            ("s3", "/Users/alice/Other"),
        ]
        for i, (sid, cwd) in enumerate(samples, start=1):
            srow = idx.upsert_session(SessionMeta(agent="claude", session_id=sid, cwd=cwd))
            idx.upsert_message(
                MessageRecord(
                    agent="claude",
                    session_id=sid,
                    role="user",
                    ts_ms=1000 * i,
                    text="cwddemo",
                    locator={"kind": "jsonl", "path": f"/tmp/{sid}.jsonl", "line": 1},
                ),
                srow,
            )

        # Tilde expansion & zsh tab-completion trailing slash
        for query_cwd in (
            "~/Documents/proj",
            "~/Documents/proj/",
            "/Users/alice/Documents/proj/",
        ):
            res = search_mod.search_messages(idx, "cwddemo", cwd=query_cwd)
            assert {it["session"]["session_id"] for it in res["items"]} == {"s1", "s2"}

        # Explicit trailing wildcard stays exact (only subdirectory matches)
        res_sub = search_mod.search_messages(idx, "cwddemo", cwd="~/Documents/proj/*")
        assert [it["session"]["session_id"] for it in res_sub["items"]] == ["s2"]

        # Root "/" still matches all POSIX paths
        assert search_mod.search_messages(idx, "cwddemo", cwd="/")["total"] == 3

        # POSIX case-sensitivity remains intact
        assert search_mod.search_messages(idx, "cwddemo", cwd="/Users/alice/documents/proj")["total"] == 0
    finally:
        idx.close()


# -- Index.rebuild() disk reclamation (VACUUM) --------------------------------


def test_index_rebuild_reclaims_disk_space(tmp_path):
    db_path = tmp_path / "index.sqlite"
    idx = Index(db_path)
    try:
        srow = idx.upsert_session(SessionMeta(agent="claude", session_id="bloat"))
        for i in range(120):
            idx.upsert_message(
                MessageRecord(
                    agent="claude",
                    session_id="bloat",
                    role="assistant",
                    ts_ms=1000 + i,
                    text=f"unique_token_{i} " + ("alpha beta gamma delta " * 80),
                    locator={"kind": "jsonl", "path": "/tmp/bloat.jsonl", "line": i + 1},
                ),
                srow,
                commit=False,
            )
        idx.conn.commit()
        idx.conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
        bloated_size = db_path.stat().st_size
        assert bloated_size > 150_000

        idx.rebuild()
        reclaimed_size = db_path.stat().st_size
        assert reclaimed_size < bloated_size // 2
        assert idx.stats()["messages"] == 0

        # Index remains fully operational after VACUUM
        srow2 = idx.upsert_session(SessionMeta(agent="claude", session_id="fresh"))
        idx.upsert_message(
            MessageRecord(
                agent="claude",
                session_id="fresh",
                role="user",
                ts_ms=2000,
                text="POSTREBUILDMARKER",
                locator={"kind": "jsonl", "path": "/tmp/fresh.jsonl", "line": 1},
            ),
            srow2,
        )
        assert search_mod.search_messages(idx, "POSTREBUILDMARKER")["total"] == 1
    finally:
        idx.close()


# -- CLI path escaping with brackets ------------------------------------------


def test_cli_handles_brackets_in_index_path(tmp_path, monkeypatch):
    bracket_dir = tmp_path / "cache [v2]"
    index_path = bracket_dir / "index.sqlite"
    monkeypatch.setenv("SESSIONDEX_CACHE_DIR", str(bracket_dir))
    monkeypatch.setenv("SESSIONDEX_INDEX", str(index_path))
    monkeypatch.setenv("SESSIONDEX_PROVIDERS_DIR", str(tmp_path / "empty-providers"))

    # Missing index error prints cleanly
    r_missing = runner.invoke(cli_app, ["status"])
    assert r_missing.exit_code == 1
    assert "cache [v2]" in " ".join(r_missing.output.split())

    # Scan and status succeed with bracketed path
    r_scan = runner.invoke(cli_app, ["scan", "--quiet"])
    assert r_scan.exit_code == 0, r_scan.output
    assert "cache [v2]" in " ".join(r_scan.output.split())

    r_status = runner.invoke(cli_app, ["status"])
    assert r_status.exit_code == 0, r_status.output
    assert "cache [v2]" in " ".join(r_status.output.split())
