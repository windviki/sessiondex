"""Tests for standardized session extraction, projection, and multi-format export."""
from __future__ import annotations

import json
from pathlib import Path

import pytest

from sessiondex import exporter, model as model_mod, reader
from sessiondex.index import Index
from sessiondex.provider import build_providers
from sessiondex.scanner import scan


@pytest.fixture()
def idx(cfg, built):
    index = Index(cfg.index_path)
    scan(index, cfg=cfg, providers=build_providers(cfg))
    yield index
    index.close()


# -- parse_parts / normalize_format / strip_reminders -------------------------


def test_parse_parts_presets_and_modifiers():
    assert exporter.parse_parts(None) == ("text", "tools")
    assert exporter.parse_parts("dialogue") == ("text",)
    assert exporter.parse_parts("chat") == ("text",)
    assert exporter.parse_parts("standard") == ("text", "thinking", "tools", "tool_previews")
    assert exporter.parse_parts("full") == ("text", "thinking", "tools", "tool_inputs", "tool_outputs")
    assert exporter.parse_parts("tools_only") == ("tools", "tool_inputs", "tool_outputs")
    # modifiers
    assert exporter.parse_parts("standard,-thinking") == ("text", "tools", "tool_previews")
    # tool_outputs implies tools and supersedes tool_previews
    assert exporter.parse_parts("standard,+tool_outputs") == ("text", "thinking", "tools", "tool_outputs")
    assert exporter.parse_parts("text,tool_outputs") == ("text", "tools", "tool_outputs")
    assert exporter.parse_parts("-tools") == ("text",)

    with pytest.raises(ValueError, match="invalid part"):
        exporter.parse_parts("nonexistent_part")
    with pytest.raises(ValueError, match="at least one"):
        exporter.parse_parts("dialogue,-text")


def test_normalize_format_and_extension_inference():
    assert exporter.normalize_format("auto") == "markdown"
    assert exporter.normalize_format("auto", "out.txt") == "text"
    assert exporter.normalize_format("auto", "out.jsonl") == "jsonl"
    assert exporter.normalize_format("auto", "out.json") == "json"
    assert exporter.normalize_format("auto", "out.html") == "html"
    assert exporter.normalize_format("auto", "out.md") == "markdown"
    assert exporter.normalize_format("toc") == "outline"
    assert exporter.normalize_format("ndjson") == "jsonl"
    with pytest.raises(ValueError, match="invalid format"):
        exporter.normalize_format("docx")


def test_strip_system_reminders():
    raw = (
        "<system-reminder>Secret hook text</system-reminder>\n"
        "Actual user question here.\n"
        "<SYSTEM_MESSAGE>[agentbus] ping</SYSTEM_MESSAGE>\n"
        "<ADDITIONAL_METADATA>time: 123</ADDITIONAL_METADATA>"
    )
    assert exporter.strip_system_reminders(raw) == "Actual user question here."
    # Standalone harness-injected user context messages strip completely
    assert exporter.strip_system_reminders(
        "SessionStart hook additional context:\n#1\n[agentbus] hello"
    ) == ""
    assert exporter.strip_system_reminders(
        "The following skills are available for use with the Skill tool:\n\n- a: b\n"
    ) == ""
    assert exporter.strip_system_reminders(
        "# Environment\nYou have been invoked in the following environment:\n- linux"
    ) == ""


# -- extraction & projection --------------------------------------------------


def test_extract_dialogue_skips_empty_carriers_and_strips_tools(idx, built, cfg):
    sid = built["claude"]["session_id"]
    data = exporter.extract_session(idx, "claude", sid, parts="dialogue", cfg=cfg)
    assert data is not None
    assert data["parts"] == ["text"]
    # Claude fixture has 7 raw records (including 2 tool_result carriers);
    # dialogue keeps only the 5 records with actual text.
    assert data["total"] == 7
    assert data["returned"] == 5
    for m in data["messages"]:
        assert "text" in m and m["text"].strip()
        assert "thinking" not in m
        assert "tools" not in m
        assert "raw" not in m


def test_extract_full_carries_untruncated_tool_inputs_and_outputs(
    idx, built, cfg, monkeypatch
):
    """Reader/export mode must preserve full tool inputs and outputs even when
    TOOL_OUTPUT_CAP is small (the cap only applies to indexing)."""
    monkeypatch.setattr(model_mod, "TOOL_OUTPUT_CAP", 32)
    sid = built["claude"]["session_id"]
    data = exporter.extract_session(idx, "claude", sid, parts="full", cfg=cfg)
    assert data is not None
    grep_msg = next(
        m for m in data["messages"]
        if any(t["name"] == "Grep" for t in m.get("tools") or [])
    )
    grep_tool = grep_msg["tools"][0]
    assert grep_tool["input"] == {"pattern": "MARKER"}
    # Both head AND deep tail (> 1500 chars) are present untruncated
    assert "OUTNEAR3c1d" in grep_tool["output"]
    assert "OUTFAR9d31" in grep_tool["output"]
    assert len(grep_tool["output"]) > 1500

    # Explicit max_tool_output_chars clips cleanly
    clipped = exporter.extract_session(
        idx, "claude", sid, parts="full", max_tool_output_chars=50, cfg=cfg
    )
    c_msg = next(
        m for m in clipped["messages"]
        if any(t["name"] == "Grep" for t in m.get("tools") or [])
    )
    assert c_msg["tools"][0]["output_truncated"] is True
    assert "truncated" in c_msg["tools"][0]["output"]


def test_extract_full_across_all_providers(idx, built, cfg):
    """Every provider populates full tool inputs and outputs in reader/export mode."""
    checks = [
        ("claude", built["claude"]["session_id"], "Bash", "boot ok"),
        ("kimi", built["kimi"]["session_id"], "Bash", "42 bookmarks"),
        ("dsh", built["dsh"]["session_id"], "bash", "echo deploy"),
        ("zcode", built["zcode"]["session_id"], "Read", "ERROR at ch011"),
        ("opencode", built["opencode"]["session_id"], "Read", "ERROR at ch011"),
        ("antigravity", built["antigravity"]["session_id"], "run_command", "AGYOUT7e2a"),
        ("copilot", built["copilot"]["session_id"], "run_in_terminal", "COPILOTOUT"),
    ]
    for agent, sid, tool_name, expected_out in checks:
        data = exporter.extract_session(idx, agent, sid, parts="full", cfg=cfg)
        assert data is not None, agent
        found = [
            t
            for m in data["messages"]
            for t in (m.get("tools") or [])
            if t["name"] == tool_name
        ]
        assert found, f"{agent} missing tool {tool_name}"
        assert expected_out in found[0].get("output", ""), f"{agent}: {found[0]}"
        assert found[0].get("input") is not None, f"{agent} missing full input"


def test_extract_slicing_tail_grep_context_and_filters(idx, built, cfg):
    sid = built["claude"]["session_id"]

    # tail=2 returns last 2 matching messages
    tail = exporter.extract_session(idx, "claude", sid, parts="dialogue", tail=2, cfg=cfg)
    assert tail["returned"] == 2
    assert tail["messages"][-1]["subagent"] is True

    # subagent=False excludes the subagent transcript
    main_only = exporter.extract_session(
        idx, "claude", sid, parts="dialogue", subagent=False, cfg=cfg
    )
    assert all(not m["subagent"] for m in main_only["messages"])
    assert main_only["returned"] == 4

    # start/end slice uses canonical 0-based indices
    sliced = exporter.extract_session(
        idx, "claude", sid, parts="standard", start=0, end=2, cfg=cfg
    )
    assert [m["index"] for m in sliced["messages"]] == [0, 1]

    # grep + context expands around matches
    grepped = exporter.extract_session(
        idx, "claude", sid, parts="compact", grep="TAILMARKER7f3a", context=1, cfg=cfg
    )
    assert grepped["returned"] >= 2
    assert any("TAILMARKER7f3a" in (m.get("text") or "") for m in grepped["messages"])

    # tool filter
    only_grep = exporter.extract_session(
        idx, "claude", sid, parts="tools_only", tools=["grep"], cfg=cfg
    )
    assert only_grep["returned"] == 1
    assert only_grep["messages"][0]["tools"][0]["name"] == "Grep"


def test_prefix_and_auto_agent_resolution(idx, built, cfg):
    sid = built["zcode"]["session_id"]
    prefix = sid[:14]  # "sess_55555555-"
    res = exporter.export_session(idx, "zcode", prefix, fmt="text", cfg=cfg)
    assert res is not None
    assert res["session_id"] == sid

    # agent="auto" resolves across all agents when unique
    auto = exporter.export_session(idx, "auto", prefix, fmt="text", cfg=cfg)
    assert auto is not None
    assert auto["agent"] == "zcode" and auto["session_id"] == sid


# -- all renderers & file writing ---------------------------------------------


def test_export_all_formats_and_file_output(idx, built, cfg, tmp_path: Path):
    sid = built["antigravity"]["session_id"]

    # Markdown
    md = exporter.export_session(idx, "antigravity", sid, fmt="md", parts="full", cfg=cfg)
    assert md is not None and md["format"] == "markdown"
    assert "agent: antigravity" in md["content"]
    assert "<details>" in md["content"]
    assert "AGYOUT7e2a" in md["content"]

    # Plain text
    txt = exporter.export_session(idx, "antigravity", sid, fmt="txt", parts="full", cfg=cfg)
    assert txt["format"] == "text"
    assert "[#0] USER" in txt["content"]
    assert "[tool: run_command]" in txt["content"]
    assert "AGYOUT7e2a" in txt["content"]

    # JSON
    js = exporter.export_session(idx, "antigravity", sid, fmt="json", parts="dialogue", cfg=cfg)
    parsed = json.loads(js["content"])
    assert parsed["agent"] == "antigravity"
    assert parsed["parts"] == ["text"]
    assert parsed["returned"] == 2  # user + final assistant text (planner had no text)

    # JSONL
    jl = exporter.export_session(idx, "antigravity", sid, fmt="jsonl", parts="compact", cfg=cfg)
    rows = [json.loads(line) for line in jl["content"].splitlines() if line.strip()]
    assert len(rows) == 3
    assert rows[0]["role"] == "user"
    assert rows[1]["tools"][0]["name"] == "read_file"

    # HTML (self-contained + escaped)
    ht = exporter.export_session(idx, "antigravity", sid, fmt="html", parts="full", cfg=cfg)
    assert "<!DOCTYPE html>" in ht["content"]
    assert 'id="msg-0"' in ht["content"]
    assert "AGYOUT7e2a" in ht["content"]

    # Outline
    ol = exporter.export_session(idx, "antigravity", sid, fmt="outline", cfg=cfg)
    assert ol["format"] == "outline"
    assert "# Outline: Coverage Review" in ol["content"]
    assert "Turn 1 [#0..#2]" in ol["content"]
    assert "`read_file`×1" in ol["content"]

    # Write to disk with auto extension inference
    out_file = tmp_path / "nested" / "session.txt"
    written = exporter.export_session(
        idx, "antigravity", sid, fmt="auto", parts="dialogue",
        output_path=out_file, cfg=cfg,
    )
    assert written["format"] == "text"
    assert written["path"] == str(out_file.resolve())
    assert out_file.is_file()
    assert out_file.read_text(encoding="utf-8") == written["content"]
    assert written["bytes"] == out_file.stat().st_size


def test_markdown_fence_escapes_inner_backticks():
    fenced = exporter._fence("```python\nprint('hi')\n```", "md")
    assert fenced.startswith("````md\n")
    assert fenced.endswith("\n````")


def test_reader_around_with_role_filter_still_centers(idx, built, cfg):
    """When around_message_id points to a user message and role='assistant',
    reader must still center around that message instead of ignoring around."""
    from sessiondex import search as search_mod

    hits = search_mod.search_messages(idx, "TAILMARKER7f3a", agents=["claude"])
    user_mid = hits["items"][0]["id"]
    sid = built["claude"]["session_id"]
    res = reader.session_messages(
        idx, "claude", sid, role="assistant",
        around_message_id=user_mid, context=1, cfg=cfg,
    )
    assert res is not None
    assert res["returned"] >= 1
    assert all(m["role"] == "assistant" for m in res["messages"])
    # The assistant message right after TAILMARKER7f3a is index 4 (Grep)
    assert any(m["index"] == 4 for m in res["messages"])
