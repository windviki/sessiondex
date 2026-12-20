"""Antigravity (agy) provider: transcripts, judge subagents, resumed scans."""
from __future__ import annotations

import json
import sqlite3
from pathlib import Path

import orjson
import pytest

from sessiondex import reader, search as search_mod
from sessiondex.index import Index
from sessiondex.model import SessionMeta
from sessiondex.provider import build_providers
from sessiondex.provider.antigravity import _workspace
from sessiondex.provider.base import parse_iso_ms
from sessiondex.scanner import scan


@pytest.fixture()
def provider(cfg, built):  # built: the storage has to exist before providers do
    return build_providers(cfg, only=["antigravity"])["antigravity"]


@pytest.fixture()
def idx(cfg, built):
    index = Index(cfg.index_path)
    scan(index, cfg=cfg, providers=build_providers(cfg, only=["antigravity"]))
    yield index
    index.close()


def _meta(provider, session_id):
    return next(m for m in provider.discover() if m.session_id == session_id)


def _rescan(cfg, index):
    scan(index, cfg=cfg, providers=build_providers(cfg, only=["antigravity"]))


def _session_messages(index, session_id):
    return index.conn.execute(
        "SELECT m.* FROM messages m JOIN sessions s ON s.id = m.session_rowid"
        " WHERE s.agent='antigravity' AND s.session_id=? ORDER BY m.ts_ms, m.id",
        (session_id,),
    ).fetchall()


# -- discovery -----------------------------------------------------------------


def test_discover_main_and_judge(provider, built):
    agy = built["antigravity"]
    metas = {m.session_id: m for m in provider.discover()}
    assert set(metas) == {agy["session_id"], agy["judge_id"]}
    main, judge = metas[agy["session_id"]], metas[agy["judge_id"]]
    assert main.title == "Coverage Review"  # summaries database
    assert main.cwd == "/home/user/agy-proj"  # file:// workspace URI
    assert main.subagent is False
    assert main.file_path == agy["main"]  # the untruncated transcript
    assert judge.subagent is True and judge.title == ""  # parent link -> subagent


def test_without_summaries_database(provider, built):
    agy = built["antigravity"]
    Path(agy["db"]).unlink()
    metas = {m.session_id: m for m in provider.discover()}
    assert metas[agy["session_id"]].title == "Coverage Review (annotation)"  # pbtxt
    assert metas[agy["session_id"]].cwd == ""
    judge = metas[agy["judge_id"]]
    assert judge.subagent is False  # no parent link to tell it apart
    out = []
    provider.scan_source(agy["sub"], judge, None, out.append)
    # without the subagent flag the delegated task is just a system notice
    assert [(m.role, m.locator["line"]) for m in out] == [("assistant", 3)]


def test_unreadable_summaries_database(provider, built):
    """A locked, half-written or newer-schema summaries database must not
    take the transcripts down with it."""
    Path(built["antigravity"]["db"]).write_bytes(b"not a database")
    assert len(provider.discover()) == 2


def test_clipped_transcript_stands_in_when_full_is_missing(provider, built):
    agy = built["antigravity"]
    main = Path(agy["main"])
    clipped = main.with_name("transcript.jsonl")
    clipped.write_bytes(main.read_bytes())
    main.unlink()
    meta = _meta(provider, agy["session_id"])
    assert meta.file_path == str(clipped)
    out = []
    provider.scan_source(str(clipped), meta, None, out.append)
    assert "AGYOUT7e2a" in out[1].tools[1].output


def test_deleted_conversation_is_not_indexed(provider, built):
    """`agy conversations clean` drops the database and the summaries row but
    leaves brain/<id>/ with the transcript on disk."""
    agy = built["antigravity"]
    base = Path(agy["db"]).parent
    summaries = base / "conversation_summaries.db"
    # the judge was deleted: no database, not listed any more, transcript kept
    (base / "conversations" / f"{agy['judge_id']}.db").unlink()
    summaries.unlink()
    conn = sqlite3.connect(summaries)
    conn.execute(
        "CREATE TABLE conversation_summaries (conversation_id text, title text,"
        " workspace_uris text, parent_conversation_id text)"
    )
    conn.execute(
        "INSERT INTO conversation_summaries VALUES (?,?,?,?)",
        (agy["session_id"], "Coverage Review",
         orjson.dumps(["file:///home/user/agy-proj"]).decode(), ""),
    )
    conn.commit()
    conn.close()
    assert Path(agy["sub"]).is_file()

    assert [m.session_id for m in provider.discover()] == [agy["session_id"]]

    # a conversation the CLI lists but has not written a database for yet
    (base / "conversations" / f"{agy['session_id']}.db").unlink()
    assert [m.session_id for m in provider.discover()] == [agy["session_id"]]

    # with the summaries unreadable there is no way to tell a deleted
    # conversation from a fresh one: keep indexing rather than lose sessions
    summaries.write_bytes(b"not a database")
    assert len(provider.discover()) == 2


def test_no_storage(tmp_path):
    from sessiondex.provider.antigravity import AntigravityProvider

    assert AntigravityProvider(tmp_path / "nowhere").discover() == []


@pytest.mark.parametrize(
    "raw, expected",
    [
        ('["file:///home/user/a%20b/proj"]', "/home/user/a b/proj"),
        ('["vscode-remote://ssh/x/home", "file:///home/user/proj#frag"]', "/home/user/proj"),
        ('["/plain/path"]', ""),
        ("not json", ""),
        (None, ""),
    ],
)
def test_workspace_uri_decoding(raw, expected):
    assert _workspace(raw) == expected


# -- parsing -------------------------------------------------------------------


def test_parse_main_transcript(provider, built):
    agy = built["antigravity"]
    meta = _meta(provider, agy["session_id"])
    out = []
    provider.scan_source(agy["main"], meta, None, out.append)
    # the SessionStart hook notice is not conversation text
    assert [(m.role, m.locator["line"]) for m in out] == [
        ("user", 1), ("assistant", 3), ("assistant", 6)
    ]
    user = out[0]
    assert user.text == "统计 agycover 模块的测试覆盖率"  # <USER_REQUEST> body only
    assert user.session_id == agy["session_id"]
    assert user.cwd == "/home/user/agy-proj" and user.subagent is False
    assert user.ts_ms == parse_iso_ms("2026-10-23T09:00:00Z")

    planner, final = out[1], out[2]
    assert planner.reasoning == "先看覆盖率报告"
    assert planner.model == "gemini-test-high"
    assert planner.text == ""
    assert [t.name for t in planner.tools] == ["read_file", "run_command"]
    assert planner.tools[0].input_summary == "/home/user/agy-proj/coverage.txt"
    # args arrive as a JSON-encoded string on the clipped transcript
    assert planner.tools[1].input_summary == "pytest agycover --cov"
    # each output line pairs with the call that issued it
    assert "AGYNEAR4b1c" in planner.tools[0].output
    assert "AGYOUT7e2a" in planner.tools[1].output
    assert planner.tools[1].result_preview.startswith("Command exited with code 0.")
    assert final.text.startswith("覆盖率 61%") and final.tools == []


def test_judge_task_is_the_user_turn(provider, built):
    agy = built["antigravity"]
    meta = _meta(provider, agy["judge_id"])
    out = []
    provider.scan_source(agy["sub"], meta, None, out.append)
    assert [(m.role, m.locator["line"]) for m in out] == [("user", 2), ("assistant", 3)]
    assert all(m.subagent for m in out)
    assert out[0].text == "评审包：/home/user/agy-proj/packet.md；只写报告文件。"
    assert out[1].reasoning == "Read the packet"
    assert out[1].tools[0].output == "AGYJUDGE5d0a packet body"


def test_raw_record_round_trip(provider, built):
    meta = _meta(provider, built["antigravity"]["session_id"])
    record, raw = next(iter(provider.iter_messages(meta, include_raw=True)))
    assert raw["type"] == "USER_INPUT" and "<USER_REQUEST>" in raw["content"]
    assert provider.read_raw(record.locator) == raw
    with pytest.raises(KeyError):
        provider.read_raw({**record.locator, "line": 999})


def _lone_session(tmp_path: Path, session_id: str) -> tuple[Path, SessionMeta]:
    """A session whose transcript is a file the test writes line by line."""
    path = tmp_path / "transcript_full.jsonl"
    meta = SessionMeta(agent="antigravity", session_id=session_id, cwd="/home/user/agy-proj",
                       file_path=str(path), sources=[str(path)])
    return path, meta


def _write(path: Path, *rows: dict) -> None:
    path.write_bytes(b"".join(orjson.dumps(r) + b"\n" for r in rows))


def test_error_output_is_kept(provider, built, tmp_path):
    """A tool step that failed carries ``error`` instead of ``content``."""
    agy = built["antigravity"]
    path, meta = _lone_session(tmp_path, agy["session_id"])
    lines = [json.loads(line) for line in Path(agy["main"]).read_bytes().splitlines()]
    failed = {k: v for k, v in lines[4].items() if k != "content"}
    failed["error"] = "file does not exist AGYERR6f4b"
    _write(path, lines[2], lines[3], failed)
    out = []
    provider.scan_source(str(path), meta, None, out.append)
    assert out[0].tools[1].output == "error: file does not exist AGYERR6f4b"
    assert "AGYNEAR4b1c" in out[0].tools[0].output


# -- index / search / read -------------------------------------------------------


def test_search_and_read(idx, built):
    agy = built["antigravity"]
    hits = search_mod.search_messages(idx, "agycover")
    assert {h["agent"] for h in hits["items"]} == {"antigravity"}
    assert {h["role"] for h in hits["items"]} == {"user", "assistant"}

    # the judge conversation is searchable, flagged and filterable as a subagent
    subs = search_mod.search_messages(idx, None, agents=["antigravity"], subagent=True)
    assert {h["session"]["session_id"] for h in subs["items"]} == {agy["judge_id"]}
    by_tool = search_mod.search_messages(idx, None, tools=["read_file"],
                                          agents=["antigravity"])
    assert {h["session"]["session_id"] for h in by_tool["items"]} == {
        agy["session_id"], agy["judge_id"]
    }
    sessions = search_mod.search_sessions(idx, None, agents=["antigravity"],
                                          cwd="/home/user/agy-proj")
    assert sessions["total"] == 2
    # untitled in the summaries database: the delegated task names the session
    assert sessions["items"][0]["title"].startswith("评审包")

    detail = reader.session_messages(idx, "antigravity", agy["session_id"])
    assert detail["total"] == 3
    assert detail["session"]["title"] == "Coverage Review"
    hit = next(h for h in hits["items"] if h["role"] == "assistant")
    around = reader.session_messages(idx, "antigravity", agy["session_id"],
                                     around_message_id=hit["id"], context=1)
    assert [m["locator"]["line"] for m in around["messages"]] == [1, 3, 6]
    assert reader.read_raw("antigravity", hit["locator"])["type"] == "PLANNER_RESPONSE"


def test_incremental_append_updates_tool_outputs(cfg, built):
    """A scan that ends between a planner response and the tool outputs
    belonging to it resumes from that response, so the calls get their
    outputs once the lines arrive."""
    agy = built["antigravity"]
    main = Path(agy["main"])
    lines = main.read_bytes().splitlines(keepends=True)
    main.write_bytes(b"".join(lines[:3]))  # drop everything after the planner response
    index = Index(cfg.index_path)
    _rescan(cfg, index)
    planner = _session_messages(index, agy["session_id"])[1]
    assert [t["output_preview"] for t in orjson.loads(planner["tools"])] == ["", ""]

    with open(main, "ab") as fh:
        fh.writelines(lines[3:])
    _rescan(cfg, index)
    rows = _session_messages(index, agy["session_id"])
    assert [r["role"] for r in rows] == ["user", "assistant", "assistant"]
    previews = [t["output_preview"] for t in orjson.loads(rows[1]["tools"])]
    assert "AGYNEAR4b1c" in previews[0] and "AGYOUT7e2a" in previews[1]
    hits = search_mod.search_messages(index, "AGYFINAL9d3f")
    assert hits["total"] == 1
    index.close()


def test_partial_trailing_line_waits(cfg, built):
    agy = built["antigravity"]
    main = Path(agy["main"])
    tail = orjson.dumps({
        "step_index": 6, "source": "USER_EXPLICIT", "type": "USER_INPUT",
        "content": "<USER_REQUEST>\n继续 AGYTAIL8c2d\n</USER_REQUEST>",
    }) + b"\n"
    with open(main, "ab") as fh:
        fh.write(tail[:40])  # still being written
    index = Index(cfg.index_path)
    _rescan(cfg, index)
    assert len(_session_messages(index, agy["session_id"])) == 3
    assert search_mod.search_messages(index, "AGYTAIL8c2d")["total"] == 0

    with open(main, "ab") as fh:
        fh.write(tail[40:])
    _rescan(cfg, index)
    assert len(_session_messages(index, agy["session_id"])) == 4
    hits = search_mod.search_messages(index, "AGYTAIL8c2d", agents=["antigravity"])
    assert hits["total"] == 1 and hits["items"][0]["text"] == "继续 AGYTAIL8c2d"
    index.close()


def test_resumed_scan_state(provider, built, tmp_path):
    agy = built["antigravity"]
    path, meta = _lone_session(tmp_path, agy["session_id"])
    lines = [json.loads(line) for line in Path(agy["main"]).read_bytes().splitlines()]
    _write(path, lines[2])  # a planner response with two calls, no outputs yet
    out = []
    state = provider.scan_source(str(path), meta, None, out.append)
    assert len(out) == 1 and [t.output for t in out[0].tools] == ["", ""]
    assert (state["line"], state["rewind_line"]) == (1, 1)  # where the response starts

    _write(path, lines[2], lines[3], lines[4])
    out = []
    state = provider.scan_source(str(path), meta, state, out.append)
    assert [(m.role, m.locator["line"]) for m in out] == [("assistant", 1)]
    assert "AGYNEAR4b1c" in out[0].tools[0].output
    assert "AGYOUT7e2a" in out[0].tools[1].output
    assert state == {"offset": path.stat().st_size, "line": 3}  # nothing left open


def test_antigravity_discovers_desktop_dir_without_cli_dir(tmp_path, monkeypatch):
    from sessiondex.provider import build_providers

    fake_home = tmp_path / "fake-home"
    desktop = fake_home / ".gemini" / "antigravity"
    conv_id = "desktop-conv-1"
    transcript = desktop / "brain" / conv_id / ".system_generated" / "logs" / "transcript_full.jsonl"
    transcript.parent.mkdir(parents=True)
    transcript.write_bytes(
        b"\xef\xbb\xbf"
        + orjson.dumps({
            "type": "USER_INPUT",
            "created_at": "2026-10-23T09:00:00Z",
            "content": "<USER_REQUEST>\nDesktop prompt\n</USER_REQUEST>",
        })
        + b"\n"
    )
    (desktop / "conversations").mkdir()
    (desktop / "conversations" / f"{conv_id}.db").write_bytes(b"")

    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(fake_home))
    monkeypatch.delenv("SESSIONDEX_PROVIDERS_DIR", raising=False)
    monkeypatch.delenv("SESSIONDEX_ANTIGRAVITY_DIR", raising=False)
    assert not (fake_home / ".gemini" / "antigravity-cli").exists()

    providers = build_providers(only=["antigravity"])
    assert "antigravity" in providers
    metas = providers["antigravity"].discover()
    assert [m.session_id for m in metas] == [conv_id]
    assert providers["antigravity"].read_raw({"path": str(transcript), "line": 1})["type"] == "USER_INPUT"

    # When both CLI and Desktop directories exist, duplicate conversation IDs are deduped
    cli_transcript = (
        fake_home / ".gemini" / "antigravity-cli" / "brain" / conv_id
        / ".system_generated" / "logs" / "transcript_full.jsonl"
    )
    cli_transcript.parent.mkdir(parents=True)
    cli_transcript.write_bytes(transcript.read_bytes())
    cli_convs = fake_home / ".gemini" / "antigravity-cli" / "conversations"
    cli_convs.mkdir(parents=True)
    (cli_convs / f"{conv_id}.db").write_bytes(b"")
    assert len(build_providers(only=["antigravity"])["antigravity"].discover()) == 1

    # SESSIONDEX_PROVIDERS_DIR isolates from ~/.gemini/antigravity
    isolated = tmp_path / "isolated-providers"
    (isolated / "antigravity").mkdir(parents=True)
    monkeypatch.setenv("SESSIONDEX_PROVIDERS_DIR", str(isolated))
    assert build_providers(only=["antigravity"])["antigravity"].discover() == []
