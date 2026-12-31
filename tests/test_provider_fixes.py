"""Comprehensive unit & integration tests for the 5 empirical live-provider fixes:

1. Kimi usage token keys (inputOther / inputCacheRead / inputCacheCreation) + no double-count.
2. Copilot Chat toolCallResults (PromptElement AST), >100KB result handling, completionTokens,
   resolved model from details (copilot/auto), code-server/vscode-server discovery, meta.json.
3. dsh session.v3.jsonl.zstd discovery & version precedence, parentSession linkage,
   v0/v3 nested tool-result extraction, and session/title events.
4. Qoder subagents & cross-worktree grouping + credits/billable safety.
5. SQLite VACUUM self-healing rowid watermark, ZCode time_deleted filtering & part sequence
   ordering, and Antigravity resolve_step_output_file helper.
"""
from __future__ import annotations

import json
import os
import sqlite3
import time
from pathlib import Path

import orjson
import pytest
import zstandard

from sessiondex import model as model_mod, search as search_mod
from sessiondex.index import Index
from sessiondex.model import SessionMeta
from sessiondex.provider import build_providers
from sessiondex.provider.antigravity import resolve_step_output_file
from sessiondex.provider.base import parse_usage_dict
from sessiondex.provider.copilot import (
    CopilotProvider,
    _extract_skipped_result_meta,
    _flatten_prompt_element,
    _resolve_model_from_details,
    _vscode_user_dirs,
    _workspace_cwd,
)
from sessiondex.provider.dsh import DshProvider
from sessiondex.provider.kimi import KimiProvider
from sessiondex.provider.opencode import OpencodeProvider
from sessiondex.provider.qoder import QoderProvider
from sessiondex.provider.zcode import ZcodeProvider
from sessiondex.scanner import scan


def _write_jsonl(path: Path, records: list[dict]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(b"".join(orjson.dumps(r) + b"\n" for r in records))


def _write_zst_jsonl(path: Path, records: list[dict]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    raw = b"".join(orjson.dumps(r) + b"\n" for r in records)
    path.write_bytes(zstandard.ZstdCompressor().compress(raw))


# =============================================================================
# 1. Kimi usage tokens (base.py & kimi.py)
# =============================================================================


def test_parse_usage_dict_kimi_keys_disjoint_semantics():
    # Standard Kimi usage.record payload
    u = parse_usage_dict(
        {
            "inputOther": 2186,
            "output": 420,
            "inputCacheRead": 12288,
            "inputCacheCreation": 512,
        }
    )
    assert u is not None
    assert u.fresh_input_tokens == 2186 + 512
    assert u.cache_read_tokens == 12288
    assert u.cache_write_tokens == 512
    assert u.input_tokens == 2186 + 512 + 12288
    assert u.output_tokens == 420

    # Zero inputOther, non-zero cache read & creation
    u2 = parse_usage_dict(
        {
            "inputOther": 0,
            "output": 100,
            "inputCacheRead": 10000,
            "inputCacheCreation": 300,
        }
    )
    assert u2 is not None
    assert u2.fresh_input_tokens == 300
    assert u2.cache_read_tokens == 10000
    assert u2.cache_write_tokens == 300
    assert u2.input_tokens == 10300
    assert u2.output_tokens == 100

    # 100% cache hit (inputOther=0, inputCacheCreation=0)
    u3 = parse_usage_dict(
        {
            "inputOther": 0,
            "output": 50,
            "inputCacheRead": 8192,
            "inputCacheCreation": 0,
        }
    )
    assert u3 is not None
    assert u3.fresh_input_tokens == 0
    assert u3.input_tokens == 8192
    assert u3.cache_hit_rate == 1.0


def test_kimi_provider_usage_record_before_and_after_step_end(tmp_path):
    session_dir = tmp_path / "sessions" / "wd_demo_1234" / "session_kimi_usage"
    wire = session_dir / "agents" / "main" / "wire.jsonl"
    wire.parent.mkdir(parents=True)
    (session_dir / "state.json").write_bytes(
        orjson.dumps(
            {
                "id": "session_kimi_usage",
                "title": "Kimi Usage Test",
                "cwd": "/work/kimi",
                "createdAt": "2026-12-01T10:00:00Z",
                "updatedAt": "2026-12-01T10:05:00Z",
                "agents": {"main": {}},
            }
        )
    )

    u_step1 = {
        "inputOther": 2000,
        "output": 400,
        "inputCacheRead": 12000,
        "inputCacheCreation": 500,
    }
    u_step2 = {
        "inputOther": 1000,
        "output": 200,
        "inputCacheRead": 15000,
        "inputCacheCreation": 0,
    }
    u_compaction = {
        "inputOther": 300,
        "output": 100,
        "inputCacheRead": 5000,
        "inputCacheCreation": 0,
    }

    events = [
        {
            "type": "context.append_message",
            "agentId": "main",
            "time": 1700000000000,
            "message": {"role": "user", "content": [{"type": "text", "text": "Run audit"}]},
        },
        # Step 1: usage.record arrives BEFORE step.end (both carry identical usage -> count ONCE)
        {
            "type": "context.append_loop_event",
            "agentId": "main",
            "time": 1700000001000,
            "event": {"type": "step.begin", "turnId": "t1", "step": 1},
        },
        {
            "type": "usage.record",
            "agentId": "main",
            "model": "kimi-code/k3.2-flash",
            "usage": u_step1,
            "usageScope": "turn",
            "time": 1700000002000,
        },
        {
            "type": "context.append_loop_event",
            "agentId": "main",
            "time": 1700000002500,
            "event": {
                "type": "content.part",
                "turnId": "t1",
                "step": 1,
                "part": {"type": "text", "text": "Step 1 done"},
            },
        },
        {
            "type": "context.append_loop_event",
            "agentId": "main",
            "time": 1700000003000,
            "event": {"type": "step.end", "turnId": "t1", "step": 1, "usage": u_step1},
        },
        # Step 2: step.end arrives BEFORE usage.record (both carry identical usage -> count ONCE)
        {
            "type": "context.append_loop_event",
            "agentId": "main",
            "time": 1700000004000,
            "event": {"type": "step.begin", "turnId": "t1", "step": 2},
        },
        {
            "type": "context.append_loop_event",
            "agentId": "main",
            "time": 1700000004500,
            "event": {
                "type": "content.part",
                "turnId": "t1",
                "step": 2,
                "part": {"type": "text", "text": "Step 2 done"},
            },
        },
        {
            "type": "context.append_loop_event",
            "agentId": "main",
            "time": 1700000005000,
            "event": {"type": "step.end", "turnId": "t1", "step": 2, "usage": u_step2},
        },
        {
            "type": "usage.record",
            "agentId": "main",
            "model": "kimi-code/k3.2-flash",
            "usage": u_step2,
            "usageScope": "turn",
            "time": 1700000005100,
        },
        # Separate compaction usage.record with different counts + outer costUSD -> MUST accumulate
        {
            "type": "usage.record",
            "agentId": "main",
            "model": "kimi-code/k3.2-flash",
            "usage": u_compaction,
            "costUSD": 0.05,
            "usageScope": "session",
            "time": 1700000006000,
        },
    ]
    _write_jsonl(wire, events)

    provider = KimiProvider(tmp_path)
    idx = Index(tmp_path / "index.sqlite")
    try:
        scan(idx, providers={"kimi": provider})
        row = idx.get_session("kimi", "session_kimi_usage")
        assert row is not None
        # Step 1: fresh=2500, cr=12000, cw=500, in=14500, out=400
        # Step 2: fresh=1000, cr=15000, cw=0,   in=16000, out=200
        # Compaction: fresh=300, cr=5000, cw=0, in=5300, out=100, cost=0.05
        assert row["fresh_input_tokens"] == 2500 + 1000 + 300
        assert row["cache_read_tokens"] == 12000 + 15000 + 5000
        assert row["cache_write_tokens"] == 500
        assert row["input_tokens"] == 14500 + 16000 + 5300
        assert row["output_tokens"] == 400 + 200 + 100
        assert row["cost_usd"] == pytest.approx(0.05, abs=1e-6)
    finally:
        idx.close()


# =============================================================================
# 2. Copilot Chat toolCallResults, tokens, resolved model, code-server / meta.json
# =============================================================================


def test_flatten_prompt_element_and_resolve_model_helpers():
    # VS Code list_dir PromptElement AST (lineBreakBefore=True without trailing newlines)
    list_dir_ast = {
        "$mid": 20,
        "content": [
            {
                "$mid": 23,
                "value": {
                    "node": {
                        "type": 1,
                        "ctor": 2,
                        "ctorName": "dFt",
                        "children": [
                            {
                                "type": 1,
                                "ctor": 2,
                                "ctorName": "sBe",
                                "children": [
                                    {"type": 2, "text": ".git/", "lineBreakBefore": True}
                                ],
                            },
                            {
                                "type": 1,
                                "ctor": 2,
                                "ctorName": "sBe",
                                "children": [
                                    {"type": 2, "text": "README.md", "lineBreakBefore": True}
                                ],
                            },
                        ],
                    }
                },
            }
        ],
    }
    assert _flatten_prompt_element(list_dir_ast) == ".git/\nREADME.md"

    # Inline fragments (lineBreakBefore=False) followed by fenced code block (already ending in \n)
    read_file_ast = {
        "$mid": 20,
        "content": [
            {
                "$mid": 23,
                "value": {
                    "node": {
                        "type": 1,
                        "ctor": 2,
                        "ctorName": "oxe",
                        "children": [
                            {"type": 2, "text": "File: `", "lineBreakBefore": False},
                            {"type": 2, "text": "/a.py", "lineBreakBefore": False},
                            {"type": 2, "text": "`\n", "lineBreakBefore": False},
                            {
                                "type": 1,
                                "children": [
                                    {"type": 2, "text": "print(1)\n", "lineBreakBefore": True},
                                    {"type": 2, "text": "print(2)\n", "lineBreakBefore": True},
                                ],
                            },
                        ],
                    }
                },
            }
        ],
    }
    assert _flatten_prompt_element(read_file_ast) == "File: `/a.py`\nprint(1)\nprint(2)\n"

    # Plain string wrapper & raw arrays
    assert _flatten_prompt_element({"$mid": 20, "content": [{"$mid": 21, "value": "plain text"}]}) == "plain text"
    assert _flatten_prompt_element(["line A", "line B"]) == "line A\nline B"
    assert _flatten_prompt_element("raw str") == "raw str"

    # Model resolution from details
    assert _resolve_model_from_details("Grok Code Fast 1 • 1x") == "Grok Code Fast 1"
    assert _resolve_model_from_details("Claude Sonnet 4 · 1x") == "Claude Sonnet 4"
    assert _resolve_model_from_details("GPT-4.1") == "GPT-4.1"
    assert _resolve_model_from_details("") == ""
    assert _resolve_model_from_details(None) == ""


def test_copilot_tool_call_results_direct_match_and_cap(tmp_path, monkeypatch):
    sid = "copilot-tcr-direct"
    chat = tmp_path / "workspaceStorage" / "ws1" / "chatSessions" / f"{sid}.jsonl"
    chat.parent.mkdir(parents=True)
    big_file_text = "LINE_START\n" + ("A" * 500) + "\nLINE_END"
    lines = [
        {
            "kind": 0,
            "v": {
                "version": 3,
                "sessionId": sid,
                "creationDate": 1000,
                "requests": [
                    {
                        "requestId": "req_1",
                        "timestamp": 1000,
                        "modelId": "copilot/auto",
                        "message": {"text": "Read files and run cmd"},
                        "response": [
                            {
                                "kind": "toolInvocationSerialized",
                                "toolCallId": "call_direct_read",
                                "toolId": "copilot_readFile",
                                "pastTenseMessage": {"value": "Read a.py"},
                            },
                            {
                                "kind": "toolInvocationSerialized",
                                "toolCallId": "call_direct_err",
                                "toolId": "copilot_listDirectory",
                                "pastTenseMessage": {"value": "List missing/"},
                            },
                            {
                                "kind": "toolInvocationSerialized",
                                "toolCallId": "call_term",
                                "toolId": "run_in_terminal",
                                "toolSpecificData": {
                                    "kind": "terminal",
                                    "commandLine": {"original": "echo ok"},
                                    "terminalCommandOutput": {"text": "EXISTING_TERM_OUT"},
                                    "terminalCommandState": {"exitCode": 0},
                                },
                            },
                            {"value": "Done checking."},
                        ],
                        "result": {
                            "details": "Grok Code Fast 1 • 1x",
                            "usage": {"promptTokens": 1200, "completionTokens": 150},
                            "metadata": {
                                "toolCallResults": {
                                    "call_direct_read": {
                                        "$mid": 20,
                                        "content": [
                                            {
                                                "$mid": 23,
                                                "value": {
                                                    "node": {
                                                        "type": 1,
                                                        "ctor": 2,
                                                        "ctorName": "oxe",
                                                        "children": [
                                                            {"type": 2, "text": big_file_text}
                                                        ],
                                                    }
                                                },
                                            }
                                        ],
                                    },
                                    "call_direct_err": {
                                        "isError": True,
                                        "$mid": 20,
                                        "content": [{"$mid": 21, "value": "ENOENT: missing/"}],
                                    },
                                    "call_term": {
                                        "$mid": 20,
                                        "content": [{"$mid": 21, "value": "SHOULD_NOT_CLOBBER"}],
                                    },
                                }
                            },
                        },
                    }
                ],
            },
        }
    ]
    _write_jsonl(chat, lines)

    provider = CopilotProvider(tmp_path)
    meta = provider.discover()[0]

    # Full reader mode gets untruncated output
    full_recs = list(provider.iter_messages(meta))
    asst = full_recs[1]
    assert asst.model == "Grok Code Fast 1"
    assert asst.usage is not None
    assert asst.usage.input_tokens == 1200
    assert asst.usage.output_tokens == 150
    assert asst.tools[0].output == big_file_text
    assert asst.tools[1].output == "ENOENT: missing/"
    assert asst.tools[1].is_error is True
    # Existing terminal output is preserved
    assert asst.tools[2].output == "EXISTING_TERM_OUT"

    # Index mode respects dynamic TOOL_OUTPUT_CAP
    monkeypatch.setattr(model_mod, "TOOL_OUTPUT_CAP", 32)
    idx_recs = []
    provider.scan_source(str(chat), meta, None, idx_recs.append)
    assert len(idx_recs[1].tools[0].output) == 32


def test_copilot_large_kind1_result_extracts_tool_outputs_usage_and_model(tmp_path):
    """Oversized (>100KB) kind=1 result patch with UI-UUID vs toolCallRounds ID mapping,
    completionTokens, copilot/auto -> details model resolution, and noise shedding."""
    sid = "copilot-large-result"
    chat = tmp_path / "workspaceStorage" / "ws_big" / "chatSessions" / f"{sid}.jsonl"
    chat.parent.mkdir(parents=True)

    # Create a >130KB kind=1 result line (realistic code-server shape)
    many_entries = [
        {
            "type": 1,
            "ctor": 2,
            "ctorName": "sBe",
            "children": [
                {"type": 2, "text": f"file_{i:03d}.py", "lineBreakBefore": True}
            ],
        }
        for i in range(40)
    ]
    large_result = {
        "details": "Grok Code Fast 1 • 1x",
        "usage": {"promptTokens": 14780, "completionTokens": 225},
        "metadata": {
            "renderedGlobalContext": "GLOBAL_NOISE " + ("Z" * 110_000),
            "toolCallRounds": [
                {
                    "toolCalls": [
                        {"id": "call_llm_1__vscode-1", "name": "list_dir", "arguments": "{}"},
                        {"id": "call_llm_2__vscode-2", "name": "read_file", "arguments": "{}"},
                    ]
                }
            ],
            "toolCallResults": {
                "call_llm_1__vscode-1": {
                    "$mid": 20,
                    "content": [
                        {
                            "$mid": 23,
                            "value": {
                                "node": {
                                    "type": 1,
                                    "ctor": 2,
                                    "ctorName": "dFt",
                                    "children": many_entries,
                                }
                            },
                        }
                    ],
                },
                "call_llm_2__vscode-2": {
                    "$mid": 20,
                    "content": [
                        {
                            "$mid": 23,
                            "value": {
                                "node": {
                                    "type": 1,
                                    "ctor": 2,
                                    "ctorName": "oxe",
                                    "children": [
                                        {"type": 2, "text": "LARGE_READ_MARKER_42"}
                                    ],
                                }
                            },
                        }
                    ],
                },
            },
        },
    }
    patch_line = orjson.dumps(
        {"kind": 1, "k": ["requests", 0, "result"], "v": large_result}
    )
    assert len(patch_line) > 100_000

    init_line = orjson.dumps(
        {
            "kind": 0,
            "v": {
                "version": 3,
                "sessionId": sid,
                "creationDate": 2000,
                "requests": [
                    {
                        "requestId": "r0",
                        "timestamp": 2000,
                        "modelId": "copilot/auto",
                        "message": {"text": "Inspect project"},
                        "response": [
                            {
                                "kind": "toolInvocationSerialized",
                                "toolCallId": "ui-uuid-1111",
                                "toolId": "copilot_listDirectory",
                                "pastTenseMessage": {"value": "List dir"},
                            },
                            {
                                "kind": "toolInvocationSerialized",
                                "toolCallId": "ui-uuid-2222",
                                "toolId": "copilot_readFile",
                                "pastTenseMessage": {"value": "Read file"},
                            },
                            {"value": "Inspected."},
                        ],
                    },
                    {
                        "requestId": "r1",
                        "timestamp": 3000,
                        "modelId": "copilot/gpt-5",
                        "message": {"text": "Explicit model turn"},
                        "response": [{"value": "Explicit reply"}],
                        "result": {"details": "Some Other Model • 1x"},
                    },
                ],
            },
        }
    )
    chat.write_bytes(init_line + b"\n" + patch_line + b"\n")

    provider = CopilotProvider(tmp_path)
    idx = Index(tmp_path / "index.sqlite")
    try:
        scan(idx, providers={"copilot": provider})
        sess = idx.get_session("copilot", sid)
        assert sess is not None
        assert sess["input_tokens"] == 14780
        assert sess["output_tokens"] == 225

        # Tool outputs from >100KB result patch are indexed and searchable
        assert search_mod.search_messages(idx, "LARGE_READ_MARKER_42", fields=["outputs"])["total"] == 1
        assert search_mod.search_messages(idx, "file_039.py", fields=["outputs"])["total"] == 1
        # renderedGlobalContext noise must NOT be indexed
        assert search_mod.search_messages(idx, "GLOBAL_NOISE")["total"] == 0

        recs = list(provider.iter_messages(provider.discover()[0]))
        asst0 = recs[1]
        assert asst0.model == "Grok Code Fast 1"
        assert "file_000.py\nfile_001.py" in asst0.tools[0].output
        assert asst0.tools[1].output == "LARGE_READ_MARKER_42"

        # Explicit non-auto modelId is NOT overwritten by result.details
        asst1 = recs[3]
        assert asst1.model == "copilot/gpt-5"
    finally:
        idx.close()


def test_copilot_extract_skipped_result_meta_fallback(tmp_path, monkeypatch):
    # Direct unit test of _extract_skipped_result_meta with completionTokens + details
    raw = (
        b'{"kind":1,"k":["requests",2,"result"],"v":{"metadata":{"blob":"'
        + (b"x" * 20000)
        + b'"},"details":"Grok Code Fast 1 \xe2\x80\xa2 1x",'
        b'"usage":{"promptTokens":9999,"completionTokens":321,"cacheReadTokens":4000,"cost":0.12}}}'
    )
    res = _extract_skipped_result_meta(raw)
    assert res is not None
    req_idx, stub = res
    assert req_idx == 2
    assert stub["details"] == "Grok Code Fast 1 • 1x"
    assert stub["metadata"]["promptTokens"] == 9999
    assert stub["metadata"]["completionTokens"] == 321
    assert stub["metadata"]["cacheReadTokens"] == 4000
    assert stub["metadata"]["cost"] == pytest.approx(0.12)

    # Also test truly giant line exceeding _MAX_RESULT_PARSE_BYTES triggers fallback cleanly
    from sessiondex.provider import copilot as copilot_mod

    monkeypatch.setattr(copilot_mod, "_MAX_RESULT_PARSE_BYTES", 50_000)
    sid = "copilot-giant-fallback"
    chat = tmp_path / "workspaceStorage" / "ws_giant" / "chatSessions" / f"{sid}.jsonl"
    chat.parent.mkdir(parents=True)
    giant_line = orjson.dumps(
        {
            "kind": 1,
            "k": ["requests", 0, "result"],
            "v": {
                "metadata": {"junk": "A" * 120_000},
                "details": "Claude Sonnet 4 • 1x",
                "usage": {"promptTokens": 5000, "completionTokens": 77},
            },
        }
    )
    init_line = orjson.dumps(
        {
            "kind": 0,
            "v": {
                "version": 3,
                "sessionId": sid,
                "creationDate": 1000,
                "requests": [
                    {
                        "requestId": "r0",
                        "timestamp": 1000,
                        "modelId": "copilot/auto",
                        "message": {"text": "Giant test"},
                        "response": [{"value": "Giant answer"}],
                    }
                ],
            },
        }
    )
    chat.write_bytes(init_line + b"\n" + giant_line + b"\n")
    provider = CopilotProvider(tmp_path)
    recs = list(provider.iter_messages(provider.discover()[0]))
    assert recs[1].model == "Claude Sonnet 4"
    assert recs[1].usage is not None
    assert recs[1].usage.input_tokens == 5000
    assert recs[1].usage.output_tokens == 77


def test_copilot_code_server_vscode_server_meta_json_and_isolation(tmp_path, monkeypatch):
    fake_home = tmp_path / "fake-home"

    # 1. code-server session with meta.json (no workspace.json)
    cs_ws = fake_home / ".local" / "share" / "code-server" / "User" / "workspaceStorage" / "46f37473"
    cs_chat = cs_ws / "chatSessions" / "cs-sess-1.jsonl"
    cs_chat.parent.mkdir(parents=True)
    (cs_ws / "meta.json").write_text(json.dumps({"id": "46f37473", "name": "coder"}), encoding="utf-8")
    _write_jsonl(
        cs_chat,
        [
            {
                "kind": 0,
                "v": {
                    "version": 3,
                    "sessionId": "cs-sess-1",
                    "creationDate": 1000,
                    "requests": [
                        {
                            "requestId": "r1",
                            "timestamp": 1000,
                            "message": {"text": "code-server hello"},
                            "response": [{"value": "hi from code-server"}],
                        }
                    ],
                },
            }
        ],
    )

    # 2. vscode-server session with workspace.json
    vs_ws = fake_home / ".vscode-server" / "data" / "User" / "workspaceStorage" / "abcd1234"
    vs_chat = vs_ws / "chatSessions" / "vs-sess-2.jsonl"
    vs_chat.parent.mkdir(parents=True)
    (vs_ws / "workspace.json").write_text(
        json.dumps({"folder": "file:///home/coder/remote-repo"}), encoding="utf-8"
    )
    _write_jsonl(
        vs_chat,
        [
            {
                "kind": 0,
                "v": {
                    "version": 3,
                    "sessionId": "vs-sess-2",
                    "creationDate": 2000,
                    "requests": [
                        {
                            "requestId": "r1",
                            "timestamp": 2000,
                            "message": {"text": "vscode-server hello"},
                            "response": [{"value": "hi from vscode-server"}],
                        }
                    ],
                },
            }
        ],
    )

    # 3. meta.json fallback to id when name is absent, and workspace.json precedence
    id_only_ws = tmp_path / "ws_id_only" / "chatSessions"
    id_only_ws.mkdir(parents=True)
    (id_only_ws.parent / "meta.json").write_text(json.dumps({"id": "ws-id-99"}), encoding="utf-8")
    assert _workspace_cwd(id_only_ws / "s.jsonl") == "ws-id-99"

    both_ws = tmp_path / "ws_both" / "chatSessions"
    both_ws.mkdir(parents=True)
    (both_ws.parent / "meta.json").write_text(json.dumps({"id": "ignored", "name": "ignored"}), encoding="utf-8")
    (both_ws.parent / "workspace.json").write_text(
        json.dumps({"folder": "file:///work/preferred"}), encoding="utf-8"
    )
    assert _workspace_cwd(both_ws / "s.jsonl") == "/work/preferred"

    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(fake_home))
    monkeypatch.delenv("SESSIONDEX_COPILOT_DIR", raising=False)
    monkeypatch.delenv("SESSIONDEX_PROVIDERS_DIR", raising=False)

    providers = build_providers(only=["copilot"])
    assert "copilot" in providers
    metas = {m.session_id: m for m in providers["copilot"].discover()}
    assert set(metas) == {"cs-sess-1", "vs-sess-2"}
    assert metas["cs-sess-1"].cwd == "coder"
    assert metas["vs-sess-2"].cwd == "/home/coder/remote-repo"

    # XDG_DATA_HOME respected when SESSIONDEX_FAKE_HOME is NOT set
    monkeypatch.delenv("SESSIONDEX_FAKE_HOME", raising=False)
    xdg_data = tmp_path / "custom-xdg-data"
    monkeypatch.setenv("XDG_DATA_HOME", str(xdg_data))
    assert (xdg_data / "code-server" / "User") in _vscode_user_dirs(fake_home)

    # Isolation via SESSIONDEX_COPILOT_DIR and SESSIONDEX_PROVIDERS_DIR remains intact
    monkeypatch.setenv("SESSIONDEX_FAKE_HOME", str(fake_home))
    isolated_cp = tmp_path / "isolated-copilot"
    isolated_cp.mkdir()
    monkeypatch.setenv("SESSIONDEX_COPILOT_DIR", str(isolated_cp))
    assert build_providers(only=["copilot"])["copilot"].discover() == []

    monkeypatch.delenv("SESSIONDEX_COPILOT_DIR", raising=False)
    isolated_all = tmp_path / "isolated-all"
    (isolated_all / "copilot").mkdir(parents=True)
    monkeypatch.setenv("SESSIONDEX_PROVIDERS_DIR", str(isolated_all))
    assert build_providers(only=["copilot"])["copilot"].discover() == []


# =============================================================================
# 3. dsh v3, parentSession, v0 nested tool-result, session/title
# =============================================================================


def test_dsh_discovers_v3_and_prefers_highest_version(tmp_path):
    proj = tmp_path / "sessions" / "--work-dsh"

    # Only v3
    _write_zst_jsonl(
        proj / "session-only-v3" / "session.v3.jsonl.zstd",
        [{"type": "session", "version": 3, "id": "session-only-v3", "cwd": "/work/dsh"}],
    )
    # Coexisting v4 + v3 + v0 -> must pick v4
    for fname in ("session.v4.jsonl.zstd", "session.v3.jsonl.zstd", "session.jsonl.zstd"):
        _write_zst_jsonl(
            proj / "session-all" / fname,
            [{"type": "session", "version": 4, "id": "session-all", "cwd": "/work/dsh"}],
        )
    # Coexisting v3 + v0 -> must pick v3
    for fname in ("session.v3.jsonl.zstd", "session.jsonl.zstd"):
        _write_zst_jsonl(
            proj / "session-v3-v0" / fname,
            [{"type": "session", "version": 3, "id": "session-v3-v0", "cwd": "/work/dsh"}],
        )
    # Only v0
    _write_zst_jsonl(
        proj / "session-only-v0" / "session.jsonl.zstd",
        [{"type": "session", "version": 0, "id": "session-only-v0", "cwd": "/work/dsh"}],
    )

    metas = {m.session_id: m for m in DshProvider(tmp_path).discover()}
    assert set(metas) == {"session-only-v3", "session-all", "session-v3-v0", "session-only-v0"}
    assert Path(metas["session-only-v3"].file_path).name == "session.v3.jsonl.zstd"
    assert Path(metas["session-all"].file_path).name == "session.v4.jsonl.zstd"
    assert Path(metas["session-v3-v0"].file_path).name == "session.v3.jsonl.zstd"
    assert Path(metas["session-only-v0"].file_path).name == "session.jsonl.zstd"


def test_dsh_parent_session_title_and_nested_tool_result(tmp_path):
    proj = tmp_path / "sessions" / "--work-dsh"

    # Main v3 session with fallback title -> LLM title + nested tool-result (both list & str)
    main_id = "session-main-v3"
    _write_zst_jsonl(
        proj / main_id / "session.v3.jsonl.zstd",
        [
            {"type": "session", "version": 3, "id": main_id, "createdAt": 1000, "cwd": "/work/dsh"},
            {
                "type": "user/message",
                "seq": 1,
                "time": 1100,
                "data": {"content": [{"type": "text", "text": "Clean tmp files"}]},
            },
            {
                "type": "session/title",
                "seq": 2,
                "time": 1150,
                "data": {"title": "Fallback title", "source": {"kind": "fallback"}},
            },
            {
                "type": "session/title",
                "seq": 3,
                "time": 1160,
                "data": {"title": "Clean /tmp & Docker caches", "source": {"kind": "provider"}},
            },
            {
                "type": "assistant/message",
                "seq": 4,
                "time": 1200,
                "data": {
                    "usage": {
                        "prompt_cache_hit_tokens": 5000,
                        "prompt_cache_miss_tokens": 1000,
                        "completion_tokens": 80,
                    },
                    "message": {
                        "role": "assistant",
                        "source": {"model": "deepseek-flash"},
                        "content": [
                            {"type": "text", "text": "Checking files"},
                            {"type": "tool-call", "id": "call_nested_1", "name": "bash", "arguments": '{"command":"ls"}'},
                            {"type": "tool-call", "id": "call_nested_2", "name": "bash", "arguments": '{"command":"rm bad"}'},
                        ],
                    },
                },
            },
            # Legacy v0/v3 nested tool-result with content=[{type:text, text:...}]
            {
                "type": "tool/result",
                "seq": 5,
                "time": 1300,
                "data": {
                    "message": {
                        "source": {"kind": "tool", "callId": "call_nested_1"},
                        "content": [
                            {
                                "type": "tool-result",
                                "toolCallId": "call_nested_1",
                                "content": [{"type": "text", "text": "NESTED_LS_OUTPUT_OK"}],
                                "isError": False,
                            }
                        ],
                    }
                },
            },
            # Legacy v0/v3 nested tool-result with plain string content + isError=True
            {
                "type": "tool/result",
                "seq": 6,
                "time": 1400,
                "data": {
                    "message": {
                        "content": [
                            {
                                "type": "tool-result",
                                "toolCallId": "call_nested_2",
                                "content": "PERMISSION_DENIED_STR",
                                "isError": True,
                            }
                        ]
                    }
                },
            },
        ],
    )

    # Subagent v4 session using real `parentSession` field + top-level title event
    sub_id = "0428debb-54b4-4ff5-b022-dc78daf8d99b"
    _write_zst_jsonl(
        proj / sub_id / "session.v4.jsonl.zstd",
        [
            {
                "type": "session",
                "version": 4,
                "id": sub_id,
                "createdAt": 1500,
                "cwd": "/work/dsh",
                "parentSession": main_id,
                "origin": "subagent",
            },
            {"type": "session/title", "seq": 1, "time": 1510, "title": "Subagent Top Title"},
            {
                "type": "assistant/message",
                "seq": 2,
                "time": 1600,
                "data": {
                    "usage": {
                        "prompt_cache_hit_tokens": 2000,
                        "prompt_cache_miss_tokens": 500,
                        "completion_tokens": 40,
                    },
                    "message": {
                        "role": "assistant",
                        "content": [{"type": "text", "text": "Subagent finished"}],
                    },
                },
            },
        ],
    )

    provider = DshProvider(tmp_path)
    idx = Index(tmp_path / "index.sqlite")
    try:
        scan(idx, providers={"dsh": provider})
        main_row = idx.get_session("dsh", main_id)
        sub_row = idx.get_session("dsh", sub_id)
        assert main_row is not None and sub_row is not None
        assert main_row["title"] == "Clean /tmp & Docker caches"
        assert sub_row["title"] == "Subagent Top Title"
        assert sub_row["subagent"] == 1
        assert sub_row["parent_session_id"] == main_id

        # Parent-child linkage works in session_usage_breakdown
        bd = idx.session_usage_breakdown(int(main_row["id"]))
        assert len(bd["subagents"]) == 1
        assert bd["subagents"][0]["session_id"] == sub_id

        # Nested tool-result outputs are searchable and properly attached
        assert search_mod.search_messages(idx, "NESTED_LS_OUTPUT_OK", fields=["outputs"])["total"] == 1
        assert search_mod.search_messages(idx, "PERMISSION_DENIED_STR", fields=["outputs"])["total"] == 1

        meta_main = next(m for m in provider.discover() if m.session_id == main_id)
        recs = list(provider.iter_messages(meta_main))
        asst = next(r for r in recs if r.role == "assistant")
        assert asst.tools[0].output == "NESTED_LS_OUTPUT_OK"
        assert asst.tools[0].is_error is False
        assert asst.tools[1].output == "PERMISSION_DENIED_STR"
        assert asst.tools[1].is_error is True
    finally:
        idx.close()


# =============================================================================
# 4. Qoder subagents, cross-worktree grouping, and credits/billable safety
# =============================================================================


def test_qoder_cross_worktree_subagents_and_credits_safety(tmp_path):
    sid = "9cedf065-ac92-4f48-be86-cb3562879b2c"
    main_file = tmp_path / "projects" / "-home-coder-vBookmarks" / f"{sid}.jsonl"
    wt_sub1 = (
        tmp_path
        / "projects"
        / "-home-coder-vBookmarks--qoder-worktrees-audit"
        / sid
        / "subagents"
        / "agent-aExplore-1eaf.jsonl"
    )
    wt_sub2 = (
        tmp_path
        / "projects"
        / "-home-coder-vBookmarks--qoder-worktrees-audit"
        / sid
        / "subagents"
        / "workflows"
        / "wf1"
        / "agent-nested.jsonl"
    )

    _write_jsonl(
        main_file,
        [
            {
                "type": "user",
                "sessionId": sid,
                "cwd": "/home/coder/vBookmarks",
                "timestamp": "2026-12-10T10:00:00Z",
                "message": {"role": "user", "content": "Audit bookmarks extension"},
            },
            {
                "type": "assistant",
                "sessionId": sid,
                "cwd": "/home/coder/vBookmarks",
                "timestamp": "2026-12-10T10:00:05Z",
                "message": {
                    "id": "qmsg_1",
                    "role": "assistant",
                    "model": "qoder-model",
                    "content": [{"type": "text", "text": "Starting audit"}],
                    "usage": {
                        "input_tokens": 0,
                        "cache_creation_input_tokens": 0,
                        "cache_read_input_tokens": 0,
                        "output_tokens": 0,
                        "credits": 5.06598224,
                        "original_credits": 5.06598224,
                        "billable": True,
                        "context_usage_ratio": 0.238,
                    },
                },
            },
            {
                "type": "assistant",
                "sessionId": sid,
                "cwd": "/home/coder/vBookmarks",
                "timestamp": "2026-12-10T10:00:10Z",
                "message": {
                    "id": "qmsg_2",
                    "role": "assistant",
                    "model": "qoder-model",
                    "content": [{"type": "text", "text": "Detailed report"}],
                    "usage": {
                        "input_tokens": 3000,
                        "cache_read_input_tokens": 10000,
                        "output_tokens": 500,
                        "credits": 9.61,
                        "billable": True,
                    },
                },
            },
        ],
    )
    _write_jsonl(
        wt_sub1,
        [
            {
                "type": "assistant",
                "sessionId": sid,
                "isSidechain": True,
                "agentId": "aExplore-1eaf",
                "cwd": "/home/coder/vBookmarks/.qoder/worktrees/audit",
                "timestamp": "2026-12-10T10:00:06Z",
                "message": {
                    "id": "qsub_1",
                    "role": "assistant",
                    "model": "qoder-fast",
                    "content": [{"type": "text", "text": "CROSSWORKTREE_SUB1_MARKER"}],
                    "usage": {
                        "input_tokens": 1200,
                        "output_tokens": 150,
                        "credits": 1.25,
                        "billable": False,
                    },
                },
            }
        ],
    )
    _write_jsonl(
        wt_sub2,
        [
            {
                "type": "assistant",
                "sessionId": sid,
                "cwd": "/home/coder/vBookmarks/.qoder/worktrees/audit",
                "timestamp": "2026-12-10T10:00:07Z",
                "message": {
                    "id": "qsub_2",
                    "role": "assistant",
                    "content": [{"type": "text", "text": "CROSSWORKTREE_SUB2_MARKER"}],
                },
            }
        ],
    )

    provider = QoderProvider(tmp_path)
    metas = provider.discover()
    assert len(metas) == 1
    meta = metas[0]
    assert meta.session_id == sid
    assert meta.subagent is False
    assert meta.file_path == str(main_file)
    assert len(meta.sources) == 3

    # _session_of resolves parent_session_id and subagent=True for cross-worktree subagents
    sub_meta = provider._session_of(str(wt_sub1))
    assert sub_meta.subagent is True
    assert sub_meta.parent_session_id == sid
    assert sub_meta.session_id == sid

    idx = Index(tmp_path / "index.sqlite")
    try:
        scan(idx, providers={"qoder": provider})
        row = idx.get_session("qoder", sid)
        assert row is not None
        assert row["msg_count"] == 5
        assert row["cwd"] == "/home/coder/vBookmarks"
        # credits must NOT be misinterpreted as USD cost
        assert row["cost_usd"] is None
        assert row["input_tokens"] == (3000 + 10000) + 1200
        assert row["output_tokens"] == 500 + 150

        hits1 = search_mod.search_messages(idx, "CROSSWORKTREE_SUB1_MARKER", agents=["qoder"], subagent=True)
        hits2 = search_mod.search_messages(idx, "CROSSWORKTREE_SUB2_MARKER", agents=["qoder"], subagent=True)
        assert hits1["total"] == 1
        assert hits2["total"] == 1

        bd = idx.session_usage_breakdown(int(row["id"]))
        assert len(bd["subagents"]) == 2
        assert {sa["id"] for sa in bd["subagents"]} == {"aExplore-1eaf", "agent-nested"}
        assert all(sa["kind"] == "inline" for sa in bd["subagents"])
    finally:
        idx.close()


def test_claude_style_orphan_subagent_in_worktree(tmp_path):
    orphan_sid = "orphan-uuid-1234"
    orphan_sub = (
        tmp_path
        / "projects"
        / "-work-wt"
        / orphan_sid
        / "subagents"
        / "agent-orphan.jsonl"
    )
    _write_jsonl(
        orphan_sub,
        [
            {
                "type": "assistant",
                "sessionId": orphan_sid,
                "isSidechain": True,
                "agentId": "orphan-1",
                "cwd": "/work/wt",
                "timestamp": "2026-12-10T11:00:00Z",
                "message": {
                    "id": "om1",
                    "role": "assistant",
                    "content": [{"type": "text", "text": "ORPHAN_SUBAGENT_TEXT"}],
                    "usage": {"input_tokens": 500, "output_tokens": 50},
                },
            }
        ],
    )
    provider = QoderProvider(tmp_path)
    metas = provider.discover()
    assert len(metas) == 1
    assert metas[0].session_id == orphan_sid
    assert metas[0].subagent is True
    assert provider._session_of(str(orphan_sub)).parent_session_id == orphan_sid

    idx = Index(tmp_path / "index.sqlite")
    try:
        scan(idx, providers={"qoder": provider})
        row = idx.get_session("qoder", orphan_sid)
        assert row is not None
        assert row["subagent"] == 1
        # Must NOT self-reference parent_session_id and double-count usage_with_children
        bd = idx.session_usage_breakdown(int(row["id"]))
        assert bd["usage"]["input_tokens"] == 500
        assert bd["usage_with_children"]["input_tokens"] == 500
    finally:
        idx.close()


# =============================================================================
# 5. SQLite VACUUM self-healing watermark, ZCode time_deleted & part ordering,
#    and Antigravity resolve_step_output_file
# =============================================================================


def _init_zcode_db(db_path: Path, *, with_time_deleted: bool = True, with_sequence: bool = True) -> sqlite3.Connection:
    db_path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(db_path)
    td_col = ", time_deleted INTEGER" if with_time_deleted else ""
    seq_col = ", sequence INTEGER DEFAULT 0, time_created INTEGER DEFAULT 0" if with_sequence else ""
    conn.executescript(
        f"""
        CREATE TABLE session(
            id TEXT PRIMARY KEY,
            directory TEXT,
            title TEXT,
            time_created INTEGER,
            time_updated INTEGER,
            task_type TEXT,
            parent_id TEXT
            {td_col}
        );
        CREATE TABLE message(
            id TEXT PRIMARY KEY,
            session_id TEXT,
            data TEXT,
            time_created INTEGER
        );
        CREATE TABLE part(
            id TEXT PRIMARY KEY,
            message_id TEXT,
            data TEXT
            {seq_col}
        );
        """
    )
    return conn


def test_sqlite_vacuum_self_healing_watermark(tmp_path):
    db = tmp_path / "zcode" / "db.sqlite"
    conn = _init_zcode_db(db)
    # Seed 10 messages across 5 sessions so rowids reach 10 / 20
    for s_idx in range(5):
        sid = f"sess_{s_idx}"
        conn.execute(
            "INSERT INTO session VALUES(?,?,?,?,?,?,?,NULL)",
            (sid, "/work/z", f"Session {s_idx}", 1000 + s_idx, 2000 + s_idx, "root", None),
        )
        for m_idx in range(2):
            mid = f"m_{s_idx}_{m_idx}"
            conn.execute(
                "INSERT INTO message VALUES(?,?,?,?)",
                (mid, sid, orjson.dumps({"role": "user" if m_idx == 0 else "assistant"}).decode(), 1100 + s_idx * 10 + m_idx),
            )
            for p_idx in range(2):
                pid = f"p_{s_idx}_{m_idx}_{p_idx}"
                conn.execute(
                    "INSERT INTO part VALUES(?,?,?,?,?)",
                    (pid, mid, orjson.dumps({"type": "text", "text": f"MSG_{s_idx}_{m_idx}_{p_idx}"}).decode(), p_idx, 1100 + p_idx),
                )
    conn.commit()
    conn.close()

    provider = ZcodeProvider(db)
    idx = Index(tmp_path / "index.sqlite")
    try:
        scan(idx, providers={"zcode": provider})
        src = idx.get_source(str(db))
        assert src is not None
        assert src["state"]["msg_wm"] == 10
        assert src["state"]["part_wm"] == 20

        # Delete tail sessions (sess_1..sess_4) and VACUUM -> MAX(rowid) drops from 10/20 to 2/4!
        conn = sqlite3.connect(db)
        conn.execute("DELETE FROM part WHERE message_id NOT LIKE 'm_0_%'")
        conn.execute("DELETE FROM message WHERE session_id <> 'sess_0'")
        conn.execute("DELETE FROM session WHERE id <> 'sess_0'")
        conn.commit()
        conn.execute("VACUUM")
        # Append a brand new message whose new rowid (3) is STILL < old msg_wm (10)!
        conn.execute(
            "INSERT INTO message VALUES(?,?,?,?)",
            ("m_after_vacuum", "sess_0", orjson.dumps({"role": "user"}).decode(), 9000),
        )
        conn.execute(
            "INSERT INTO part VALUES(?,?,?,?,?)",
            ("p_after_vacuum", "m_after_vacuum", orjson.dumps({"type": "text", "text": "POST_VACUUM_HEALED_MARKER"}).decode(), 0, 9000),
        )
        conn.commit()
        conn.close()
        os.utime(db, ns=(0, time.time_ns() + 2_000_000_000))

        # Incremental scan MUST self-heal watermark and index the new message!
        scan(idx, providers={"zcode": provider})
        src2 = idx.get_source(str(db))
        assert src2["state"]["msg_wm"] == 3
        assert src2["state"]["part_wm"] == 5
        hits = search_mod.search_messages(idx, "POST_VACUUM_HEALED_MARKER", agents=["zcode"])
        assert hits["total"] == 1

        # Subsequent incremental append resumes cleanly from the healed watermark
        conn = sqlite3.connect(db)
        conn.execute(
            "INSERT INTO message VALUES(?,?,?,?)",
            ("m_after_heal_2", "sess_0", orjson.dumps({"role": "assistant"}).decode(), 9500),
        )
        conn.execute(
            "INSERT INTO part VALUES(?,?,?,?,?)",
            ("p_after_heal_2", "m_after_heal_2", orjson.dumps({"type": "text", "text": "POST_HEAL_NEXT_MSG"}).decode(), 0, 9500),
        )
        conn.commit()
        conn.close()
        os.utime(db, ns=(0, time.time_ns() + 4_000_000_000))

        scan(idx, providers={"zcode": provider})
        assert search_mod.search_messages(idx, "POST_HEAL_NEXT_MSG", agents=["zcode"])["total"] == 1
        assert idx.get_source(str(db))["state"]["msg_wm"] == 4

        # Emptying all messages/parts + VACUUM resets watermarks to 0 cleanly
        conn = sqlite3.connect(db)
        conn.execute("DELETE FROM part")
        conn.execute("DELETE FROM message")
        conn.commit()
        conn.execute("VACUUM")
        conn.commit()
        conn.close()
        os.utime(db, ns=(0, time.time_ns() + 6_000_000_000))

        scan(idx, providers={"zcode": provider})
        assert idx.get_source(str(db))["state"] == {"msg_wm": 0, "part_wm": 0}
    finally:
        idx.close()


def test_zcode_filters_time_deleted_and_orders_parts_by_sequence(tmp_path):
    db = tmp_path / "zcode" / "db.sqlite"
    conn = _init_zcode_db(db, with_time_deleted=True, with_sequence=True)

    # Active session
    conn.execute(
        "INSERT INTO session VALUES('sess_active','/work/z','Active Session',1000,2000,'root',NULL,NULL)"
    )
    # Soft-deleted session (time_deleted IS NOT NULL)
    conn.execute(
        "INSERT INTO session VALUES('sess_deleted','/work/z','Deleted Session',1000,2000,'root',NULL,1793270961906)"
    )

    # Message in active session with parts inserted OUT OF sequence order
    conn.execute(
        "INSERT INTO message VALUES('m_active','sess_active',?,1500)",
        (orjson.dumps({"role": "assistant"}).decode(),),
    )
    # rowid 1: sequence=2 (must come LAST)
    conn.execute(
        "INSERT INTO part VALUES('p_last','m_active',?,2,300)",
        (orjson.dumps({"type": "text", "text": "THIRD"}).decode(),),
    )
    # rowid 2: sequence=1, time_created=200, id='p_b' (tie on sequence=1 -> second by time_created)
    conn.execute(
        "INSERT INTO part VALUES('p_b','m_active',?,1,200)",
        (orjson.dumps({"type": "text", "text": "SECOND_B"}).decode(),),
    )
    # rowid 3: sequence=1, time_created=100, id='p_a' (tie on sequence=1 -> first by time_created)
    conn.execute(
        "INSERT INTO part VALUES('p_a','m_active',?,1,100)",
        (orjson.dumps({"type": "text", "text": "SECOND_A"}).decode(),),
    )
    # rowid 4: sequence=0 (must come FIRST!)
    conn.execute(
        "INSERT INTO part VALUES('p_first','m_active',?,0,500)",
        (orjson.dumps({"type": "text", "text": "FIRST"}).decode(),),
    )

    # Message in soft-deleted session (must NOT be discovered or indexed!)
    conn.execute(
        "INSERT INTO message VALUES('m_deleted','sess_deleted',?,1600)",
        (orjson.dumps({"role": "user"}).decode(),),
    )
    conn.execute(
        "INSERT INTO part VALUES('p_del','m_deleted',?,0,1600)",
        (orjson.dumps({"type": "text", "text": "SOFT_DELETED_SECRET_MARKER"}).decode(),),
    )
    conn.commit()
    conn.close()

    provider = ZcodeProvider(db)
    metas = provider.discover()
    assert [m.session_id for m in metas] == ["sess_active"]

    idx = Index(tmp_path / "index.sqlite")
    try:
        scan(idx, providers={"zcode": provider})
        assert idx.get_session("zcode", "sess_active") is not None
        assert idx.get_session("zcode", "sess_deleted") is None
        assert search_mod.search_messages(idx, "SOFT_DELETED_SECRET_MARKER")["total"] == 0

        recs = list(provider.iter_messages(metas[0]))
        assert len(recs) == 1
        assert recs[0].text == "FIRST\nSECOND_A\nSECOND_B\nTHIRD"

        raw = provider.read_raw(recs[0].locator)
        assert [p["id"] for p in raw["parts"]] == ["p_first", "p_a", "p_b", "p_last"]
    finally:
        idx.close()

    # OpenCode DB without sequence or time_deleted still works via ORDER BY rowid fallback
    oc_db = tmp_path / "opencode" / "opencode.db"
    conn2 = _init_zcode_db(oc_db, with_time_deleted=False, with_sequence=False)
    conn2.execute(
        "INSERT INTO session VALUES('oc_1','/work/oc','OC',1000,2000,NULL,NULL)"
    )
    conn2.execute(
        "INSERT INTO message VALUES('om_1','oc_1',?,1100)",
        (orjson.dumps({"role": "assistant"}).decode(),),
    )
    conn2.execute(
        "INSERT INTO part VALUES('op_1','om_1',?)",
        (orjson.dumps({"type": "text", "text": "ROWID_1"}).decode(),),
    )
    conn2.execute(
        "INSERT INTO part VALUES('op_2','om_1',?)",
        (orjson.dumps({"type": "text", "text": "ROWID_2"}).decode(),),
    )
    conn2.commit()
    conn2.close()

    oc_provider = OpencodeProvider(oc_db)
    oc_recs = list(oc_provider.iter_messages(oc_provider.discover()[0]))
    assert oc_recs[0].text == "ROWID_1\nROWID_2"


def test_antigravity_resolve_step_output_file(tmp_path):
    brain_dir = tmp_path / "brain" / "06828ff6-640d-4d98-95dd-d22df7ab11d9"
    step_out = brain_dir / ".system_generated" / "steps" / "16" / "output.txt"
    step_out.parent.mkdir(parents=True)
    full_body = "FULL UNTRUNCATED OUTPUT\n" + ("line\n" * 300) + "TAIL_END_MARKER"
    step_out.write_text(full_body, encoding="utf-8")

    # 1. Standard Linux file:// URI (even pointing to an original/moved root!)
    content = (
        "Created At: 2026-12-08T10:11:27Z\n"
        "Completed At: 2026-12-08T10:11:27Z\n"
        "The tool's output was truncated due to being too long. You can find the full output "
        "in a file at file:///home/other/.gemini/antigravity-cli/brain/06828ff6-640d-4d98-95dd-d22df7ab11d9/"
        ".system_generated/steps/16/output.txt.\n\n"
        "Here is a preview with the middle of the output truncated:\n..."
    )
    assert resolve_step_output_file(brain_dir, content) == full_body

    # 2. Windows path / backslash variant
    win_content = (
        r"Output truncated. See C:\Users\alice\.gemini\antigravity\brain\abc\.system_generated\steps\16\output.txt"
    )
    assert resolve_step_output_file(brain_dir, win_content) == full_body

    # 3. Missing step file -> None
    missing_content = (
        "The tool's output was truncated. See file:///tmp/brain/abc/.system_generated/steps/999/output.txt."
    )
    assert resolve_step_output_file(brain_dir, missing_content) is None

    # 4. Normal non-pointer output -> None
    assert resolve_step_output_file(brain_dir, "Command exited with code 0.\nhello") is None
    assert resolve_step_output_file(brain_dir, "") is None

    # 5. Symlink escape outside brain_dir -> blocked (returns None)
    outside = tmp_path / "secret.txt"
    outside.write_text("TOP_SECRET", encoding="utf-8")
    escape_link = brain_dir / ".system_generated" / "steps" / "77" / "output.txt"
    escape_link.parent.mkdir(parents=True)
    escape_link.symlink_to(outside)
    escape_content = "Full output at file:///tmp/brain/x/.system_generated/steps/77/output.txt."
    assert resolve_step_output_file(brain_dir, escape_content) is None
