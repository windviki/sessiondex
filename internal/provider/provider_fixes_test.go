package provider

import (
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/model"
)

// =============================================================================
// 1. Kimi usage tokens (base.go & kimi.go)
// =============================================================================

func TestParseUsageDictKimiDisjointKeys(t *testing.T) {
	u := ParseUsageDict(map[string]any{
		"inputOther": 2186, "output": 420, "inputCacheRead": 12288, "inputCacheCreation": 512,
	}, nil, nil)
	if u == nil || u.FreshInputTokens != 2186+512 || u.CacheReadTokens != 12288 || u.CacheWriteTokens != 512 || u.InputTokens != 2186+512+12288 || u.OutputTokens != 420 {
		t.Fatalf("unexpected u: %+v", u)
	}

	u2 := ParseUsageDict(map[string]any{
		"inputOther": 0, "output": 100, "inputCacheRead": 10000, "inputCacheCreation": 300,
	}, nil, nil)
	if u2 == nil || u2.FreshInputTokens != 300 || u2.CacheReadTokens != 10000 || u2.CacheWriteTokens != 300 || u2.InputTokens != 10300 || u2.OutputTokens != 100 {
		t.Fatalf("unexpected u2: %+v", u2)
	}

	u3 := ParseUsageDict(map[string]any{
		"inputOther": 0, "output": 50, "inputCacheRead": 8192, "inputCacheCreation": 0,
	}, nil, nil)
	if u3 == nil || u3.FreshInputTokens != 0 || u3.InputTokens != 8192 || u3.CacheHitRate() == nil || *u3.CacheHitRate() != 1.0 {
		t.Fatalf("unexpected u3: %+v", u3)
	}
}

func TestKimiUsageRecordBeforeAndAfterStepEndNoDoubleCount(t *testing.T) {
	tmp := t.TempDir()
	sessDir := filepath.Join(tmp, "sessions", "wd_demo_1234", "session_kimi_usage")
	wire := filepath.Join(sessDir, "agents", "main", "wire.jsonl")
	if err := os.MkdirAll(filepath.Dir(wire), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "state.json"), mustJSON(t, map[string]any{
		"id": "session_kimi_usage", "title": "Kimi Usage Test", "cwd": "/work/kimi",
		"createdAt": "2026-12-01T10:00:00Z", "updatedAt": "2026-12-01T10:05:00Z",
		"agents": map[string]any{"main": map[string]any{}},
	}), 0o644); err != nil {
		t.Fatal(err)
	}

	uStep1 := map[string]any{"inputOther": 2000, "output": 400, "inputCacheRead": 12000, "inputCacheCreation": 500}
	uStep2 := map[string]any{"inputOther": 1000, "output": 200, "inputCacheRead": 15000, "inputCacheCreation": 0}
	uComp := map[string]any{"inputOther": 300, "output": 100, "inputCacheRead": 5000, "inputCacheCreation": 0}

	writeJSONL(t, wire, []map[string]any{
		{"type": "context.append_message", "agentId": "main", "time": 1700000000000, "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Run audit"}}}},
		{"type": "context.append_loop_event", "agentId": "main", "time": 1700000001000, "event": map[string]any{"type": "step.begin", "turnId": "t1", "step": 1}},
		{"type": "usage.record", "agentId": "main", "model": "kimi-code/k3.2-flash", "usage": uStep1, "usageScope": "turn", "time": 1700000002000},
		{"type": "context.append_loop_event", "agentId": "main", "time": 1700000002500, "event": map[string]any{"type": "content.part", "turnId": "t1", "step": 1, "part": map[string]any{"type": "text", "text": "Step 1 done"}}},
		{"type": "context.append_loop_event", "agentId": "main", "time": 1700000003000, "event": map[string]any{"type": "step.end", "turnId": "t1", "step": 1, "usage": uStep1}},
		{"type": "context.append_loop_event", "agentId": "main", "time": 1700000004000, "event": map[string]any{"type": "step.begin", "turnId": "t1", "step": 2}},
		{"type": "context.append_loop_event", "agentId": "main", "time": 1700000004500, "event": map[string]any{"type": "content.part", "turnId": "t1", "step": 2, "part": map[string]any{"type": "text", "text": "Step 2 done"}}},
		{"type": "context.append_loop_event", "agentId": "main", "time": 1700000005000, "event": map[string]any{"type": "step.end", "turnId": "t1", "step": 2, "usage": uStep2}},
		{"type": "usage.record", "agentId": "main", "model": "kimi-code/k3.2-flash", "usage": uStep2, "usageScope": "turn", "time": 1700000005100},
		{"type": "usage.record", "agentId": "main", "model": "kimi-code/k3.2-flash", "usage": uComp, "costUSD": 0.05, "usageScope": "session", "time": 1700000006000},
	})

	kp := NewKimiProvider(tmp)
	metas, err := kp.Discover()
	if err != nil || len(metas) != 1 {
		t.Fatalf("discover: %v %v", metas, err)
	}
	out, _ := scanCollect(t, kp, wire, &metas[0], nil)
	var tot model.UsageStats
	for _, m := range out {
		tot.Add(m.Usage)
	}
	if tot.FreshInputTokens != 2500+1000+300 ||
		tot.CacheReadTokens != 12000+15000+5000 ||
		tot.CacheWriteTokens != 500 ||
		tot.InputTokens != 14500+16000+5300 ||
		tot.OutputTokens != 400+200+100 ||
		tot.CostUSD == nil || math.Abs(*tot.CostUSD-0.05) > 1e-6 {
		t.Fatalf("unexpected total usage: %+v", tot)
	}
}

// =============================================================================
// 2. Copilot PromptElement AST, large result, fallback, code-server / meta.json
// =============================================================================

func TestFlattenPromptElementAndResolveModel(t *testing.T) {
	listDirAST := map[string]any{
		"$mid": 20,
		"content": []any{
			map[string]any{
				"$mid": 23,
				"value": map[string]any{
					"node": map[string]any{
						"type": 1, "ctor": 2, "ctorName": "dFt",
						"children": []any{
							map[string]any{"type": 1, "ctor": 2, "ctorName": "sBe", "children": []any{map[string]any{"type": 2, "text": ".git/", "lineBreakBefore": true}}},
							map[string]any{"type": 1, "ctor": 2, "ctorName": "sBe", "children": []any{map[string]any{"type": 2, "text": "README.md", "lineBreakBefore": true}}},
						},
					},
				},
			},
		},
	}
	if got := FlattenPromptElement(listDirAST); got != ".git/\nREADME.md" {
		t.Fatalf("listDirAST = %q", got)
	}

	readFileAST := map[string]any{
		"$mid": 20,
		"content": []any{
			map[string]any{
				"$mid": 23,
				"value": map[string]any{
					"node": map[string]any{
						"type": 1, "ctor": 2, "ctorName": "oxe",
						"children": []any{
							map[string]any{"type": 2, "text": "File: `", "lineBreakBefore": false},
							map[string]any{"type": 2, "text": "/a.py", "lineBreakBefore": false},
							map[string]any{"type": 2, "text": "`\n", "lineBreakBefore": false},
							map[string]any{"type": 1, "children": []any{
								map[string]any{"type": 2, "text": "print(1)\n", "lineBreakBefore": true},
								map[string]any{"type": 2, "text": "print(2)\n", "lineBreakBefore": true},
							}},
						},
					},
				},
			},
		},
	}
	if got := FlattenPromptElement(readFileAST); got != "File: `/a.py`\nprint(1)\nprint(2)\n" {
		t.Fatalf("readFileAST = %q", got)
	}

	if got := FlattenPromptElement(map[string]any{"$mid": 20, "content": []any{map[string]any{"$mid": 21, "value": "plain text"}}}); got != "plain text" {
		t.Fatalf("plain wrapper = %q", got)
	}
	if got := FlattenPromptElement([]any{"line A", "line B"}); got != "line A\nline B" {
		t.Fatalf("array = %q", got)
	}
	if got := FlattenPromptElement("raw str"); got != "raw str" {
		t.Fatalf("raw str = %q", got)
	}

	if ResolveModelFromDetails("Grok Code Fast 1 • 1x") != "Grok Code Fast 1" ||
		ResolveModelFromDetails("Claude Sonnet 4 · 1x") != "Claude Sonnet 4" ||
		ResolveModelFromDetails("GPT-4.1") != "GPT-4.1" ||
		ResolveModelFromDetails("") != "" ||
		ResolveModelFromDetails(nil) != "" {
		t.Fatalf("ResolveModelFromDetails mismatch")
	}
}

func TestCopilotToolCallResultsDirectLargeAndFallback(t *testing.T) {
	// Direct match + cap.
	tmp := t.TempDir()
	sid := "copilot-tcr-direct"
	chat := filepath.Join(tmp, "workspaceStorage", "ws1", "chatSessions", sid+".jsonl")
	bigText := "LINE_START\n" + strings.Repeat("A", 500) + "\nLINE_END"
	writeJSONL(t, chat, []map[string]any{
		{"kind": 0, "v": map[string]any{
			"version": 3, "sessionId": sid, "creationDate": 1000,
			"requests": []any{map[string]any{
				"requestId": "req_1", "timestamp": 1000, "modelId": "copilot/auto",
				"message": map[string]any{"text": "Read files and run cmd"},
				"response": []any{
					map[string]any{"kind": "toolInvocationSerialized", "toolCallId": "call_direct_read", "toolId": "copilot_readFile", "pastTenseMessage": map[string]any{"value": "Read a.py"}},
					map[string]any{"kind": "toolInvocationSerialized", "toolCallId": "call_direct_err", "toolId": "copilot_listDirectory", "pastTenseMessage": map[string]any{"value": "List missing/"}},
					map[string]any{
						"kind": "toolInvocationSerialized", "toolCallId": "call_term", "toolId": "run_in_terminal",
						"toolSpecificData": map[string]any{"kind": "terminal", "commandLine": map[string]any{"original": "echo ok"}, "terminalCommandOutput": map[string]any{"text": "EXISTING_TERM_OUT"}, "terminalCommandState": map[string]any{"exitCode": 0}},
					},
					map[string]any{"value": "Done checking."},
				},
				"result": map[string]any{
					"details": "Grok Code Fast 1 • 1x",
					"usage":   map[string]any{"promptTokens": 1200, "completionTokens": 150},
					"metadata": map[string]any{
						"toolCallResults": map[string]any{
							"call_direct_read": map[string]any{"$mid": 20, "content": []any{map[string]any{"$mid": 23, "value": map[string]any{"node": map[string]any{"type": 1, "children": []any{map[string]any{"type": 2, "text": bigText}}}}}}},
							"call_direct_err":  map[string]any{"isError": true, "$mid": 20, "content": []any{map[string]any{"$mid": 21, "value": "ENOENT: missing/"}}},
							"call_term":        map[string]any{"$mid": 20, "content": []any{map[string]any{"$mid": 21, "value": "SHOULD_NOT_CLOBBER"}}},
						},
					},
				},
			}},
		}},
	})

	cp := NewCopilotProvider(tmp)
	meta := findMeta(t, cp, sid)
	fullRecs, err := CollectMessages(cp, meta)
	if err != nil {
		t.Fatal(err)
	}
	asst := fullRecs[1]
	if asst.Model != "Grok Code Fast 1" || asst.Usage == nil || asst.Usage.InputTokens != 1200 || asst.Usage.OutputTokens != 150 {
		t.Fatalf("unexpected direct match assistant: %+v", asst)
	}
	if asst.Tools[0].Output != bigText || asst.Tools[1].Output != "ENOENT: missing/" || !asst.Tools[1].IsError || asst.Tools[2].Output != "EXISTING_TERM_OUT" {
		t.Fatalf("unexpected direct tools: %+v", asst.Tools)
	}

	oldCap := model.ToolOutputIndexCap
	model.ToolOutputIndexCap = 32
	idxOut, _ := scanCollect(t, cp, chat, &meta, nil)
	model.ToolOutputIndexCap = oldCap
	if len(idxOut[1].Tools[0].Output) != 32 {
		t.Fatalf("capped output len = %d, want 32", len(idxOut[1].Tools[0].Output))
	}

	// Oversized (>100KB) kind=1 result patch with UI-UUID vs toolCallRounds mapping.
	tmp2 := t.TempDir()
	sid2 := "copilot-large-result"
	chat2 := filepath.Join(tmp2, "workspaceStorage", "ws_big", "chatSessions", sid2+".jsonl")
	manyEntries := make([]any, 40)
	for i := 0; i < 40; i++ {
		manyEntries[i] = map[string]any{
			"type": 1, "ctor": 2, "ctorName": "sBe",
			"children": []any{map[string]any{"type": 2, "text": fmt.Sprintf("file_%03d.py", i), "lineBreakBefore": true}},
		}
	}
	largeResult := map[string]any{
		"details": "Grok Code Fast 1 • 1x",
		"usage":   map[string]any{"promptTokens": 14780, "completionTokens": 225},
		"metadata": map[string]any{
			"renderedGlobalContext": "GLOBAL_NOISE " + strings.Repeat("Z", 110000),
			"toolCallRounds": []any{map[string]any{
				"toolCalls": []any{
					map[string]any{"id": "call_llm_1__vscode-1", "name": "list_dir", "arguments": "{}"},
					map[string]any{"id": "call_llm_2__vscode-2", "name": "read_file", "arguments": "{}"},
				},
			}},
			"toolCallResults": map[string]any{
				"call_llm_1__vscode-1": map[string]any{"$mid": 20, "content": []any{map[string]any{"$mid": 23, "value": map[string]any{"node": map[string]any{"type": 1, "children": manyEntries}}}}},
				"call_llm_2__vscode-2": map[string]any{"$mid": 20, "content": []any{map[string]any{"$mid": 23, "value": map[string]any{"node": map[string]any{"type": 1, "children": []any{map[string]any{"type": 2, "text": "LARGE_READ_MARKER_42"}}}}}}},
			},
		},
	}
	patchBytes := mustJSON(t, map[string]any{"kind": 1, "k": []any{"requests", 0, "result"}, "v": largeResult})
	if len(patchBytes) <= 100000 {
		t.Fatalf("expected >100KB patch line, got %d", len(patchBytes))
	}
	writeJSONL(t, chat2, []map[string]any{
		{"kind": 0, "v": map[string]any{
			"version": 3, "sessionId": sid2, "creationDate": 2000,
			"requests": []any{
				map[string]any{
					"requestId": "r0", "timestamp": 2000, "modelId": "copilot/auto",
					"message": map[string]any{"text": "Inspect project"},
					"response": []any{
						map[string]any{"kind": "toolInvocationSerialized", "toolCallId": "ui-uuid-1111", "toolId": "copilot_listDirectory", "pastTenseMessage": map[string]any{"value": "List dir"}},
						map[string]any{"kind": "toolInvocationSerialized", "toolCallId": "ui-uuid-2222", "toolId": "copilot_readFile", "pastTenseMessage": map[string]any{"value": "Read file"}},
						map[string]any{"value": "Inspected."},
					},
				},
				map[string]any{
					"requestId": "r1", "timestamp": 3000, "modelId": "copilot/gpt-5",
					"message":  map[string]any{"text": "Explicit model turn"},
					"response": []any{map[string]any{"value": "Explicit reply"}},
					"result":   map[string]any{"details": "Some Other Model • 1x"},
				},
			},
		}},
		{"kind": 1, "k": []any{"requests", 0, "result"}, "v": largeResult},
	})
	cp2 := NewCopilotProvider(tmp2)
	meta2 := findMeta(t, cp2, sid2)
	recs2, err := CollectMessages(cp2, meta2)
	if err != nil {
		t.Fatal(err)
	}
	if recs2[1].Model != "Grok Code Fast 1" || recs2[1].Usage == nil || recs2[1].Usage.InputTokens != 14780 || recs2[1].Usage.OutputTokens != 225 {
		t.Fatalf("unexpected large result assistant: %+v", recs2[1])
	}
	if !strings.Contains(recs2[1].Tools[0].Output, "file_000.py\nfile_001.py") || recs2[1].Tools[1].Output != "LARGE_READ_MARKER_42" {
		t.Fatalf("unexpected large result tools: %+v", recs2[1].Tools)
	}
	if recs2[3].Model != "copilot/gpt-5" {
		t.Fatalf("explicit model overwritten: %q", recs2[3].Model)
	}

	// Regex fallback via ExtractSkippedResultMeta and MaxResultParseBytes cap.
	rawFallback := append(
		append([]byte(`{"kind":1,"k":["requests",2,"result"],"v":{"metadata":{"blob":"`), bytesRepeat('x', 20000)...),
		[]byte(`"},"details":"Grok Code Fast 1 • 1x","usage":{"promptTokens":9999,"completionTokens":321,"cacheReadTokens":4000,"cost":0.12}}}`)...,
	)
	reqIdx, stub, ok := ExtractSkippedResultMeta(rawFallback)
	if !ok || reqIdx != 2 || stub["details"] != "Grok Code Fast 1 • 1x" {
		t.Fatalf("ExtractSkippedResultMeta failed: ok=%v idx=%d stub=%+v", ok, reqIdx, stub)
	}
	md := stub["metadata"].(map[string]any)
	if md["promptTokens"] != 9999 || md["completionTokens"] != 321 || md["cacheReadTokens"] != 4000 {
		t.Fatalf("unexpected fallback metadata: %+v", md)
	}

	oldMax := MaxResultParseBytes
	MaxResultParseBytes = 50000
	defer func() { MaxResultParseBytes = oldMax }()
	tmp3 := t.TempDir()
	sid3 := "copilot-giant-fallback"
	chat3 := filepath.Join(tmp3, "workspaceStorage", "ws_giant", "chatSessions", sid3+".jsonl")
	writeJSONL(t, chat3, []map[string]any{
		{"kind": 0, "v": map[string]any{"version": 3, "sessionId": sid3, "creationDate": 1000, "requests": []any{
			map[string]any{"requestId": "r0", "timestamp": 1000, "modelId": "copilot/auto", "message": map[string]any{"text": "Giant test"}, "response": []any{map[string]any{"value": "Giant answer"}}},
		}}},
		{"kind": 1, "k": []any{"requests", 0, "result"}, "v": map[string]any{
			"metadata": map[string]any{"junk": strings.Repeat("A", 120000)},
			"details":  "Claude Sonnet 4 • 1x",
			"usage":    map[string]any{"promptTokens": 5000, "completionTokens": 77},
		}},
	})
	cp3 := NewCopilotProvider(tmp3)
	recs3, err := CollectMessages(cp3, findMeta(t, cp3, sid3))
	if err != nil {
		t.Fatal(err)
	}
	if recs3[1].Model != "Claude Sonnet 4" || recs3[1].Usage == nil || recs3[1].Usage.InputTokens != 5000 || recs3[1].Usage.OutputTokens != 77 {
		t.Fatalf("unexpected giant fallback: %+v", recs3[1])
	}
}

func bytesRepeat(b byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = b
	}
	return out
}

func TestCopilotCodeServerVSCodeServerMetaJSONAndIsolation(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "fake-home")

	// code-server with meta.json
	csWS := filepath.Join(fakeHome, ".local", "share", "code-server", "User", "workspaceStorage", "46f37473")
	csChat := filepath.Join(csWS, "chatSessions", "cs-sess-1.jsonl")
	writeJSONL(t, csChat, []map[string]any{
		{"kind": 0, "v": map[string]any{"version": 3, "sessionId": "cs-sess-1", "creationDate": 1000, "requests": []any{
			map[string]any{"requestId": "r1", "timestamp": 1000, "message": map[string]any{"text": "code-server hello"}, "response": []any{map[string]any{"value": "hi"}}},
		}}},
	})
	if err := os.WriteFile(filepath.Join(csWS, "meta.json"), mustJSON(t, map[string]any{"id": "46f37473", "name": "coder"}), 0o644); err != nil {
		t.Fatal(err)
	}

	// vscode-server with workspace.json
	vsWS := filepath.Join(fakeHome, ".vscode-server", "data", "User", "workspaceStorage", "abcd1234")
	vsChat := filepath.Join(vsWS, "chatSessions", "vs-sess-2.jsonl")
	writeJSONL(t, vsChat, []map[string]any{
		{"kind": 0, "v": map[string]any{"version": 3, "sessionId": "vs-sess-2", "creationDate": 2000, "requests": []any{
			map[string]any{"requestId": "r1", "timestamp": 2000, "message": map[string]any{"text": "vscode-server hello"}, "response": []any{map[string]any{"value": "hi"}}},
		}}},
	})
	if err := os.WriteFile(filepath.Join(vsWS, "workspace.json"), mustJSON(t, map[string]any{"folder": "file:///home/coder/remote-repo"}), 0o644); err != nil {
		t.Fatal(err)
	}

	// meta.json fallback to id & workspace.json precedence.
	idOnly := filepath.Join(tmp, "ws_id_only", "chatSessions")
	_ = os.MkdirAll(idOnly, 0o755)
	_ = os.WriteFile(filepath.Join(filepath.Dir(idOnly), "meta.json"), []byte(`{"id":"ws-id-99"}`), 0o644)
	if got := WorkspaceCwd(filepath.Join(idOnly, "s.jsonl")); got != "ws-id-99" {
		t.Fatalf("id-only meta.json = %q", got)
	}
	both := filepath.Join(tmp, "ws_both", "chatSessions")
	_ = os.MkdirAll(both, 0o755)
	_ = os.WriteFile(filepath.Join(filepath.Dir(both), "meta.json"), []byte(`{"id":"ignored","name":"ignored"}`), 0o644)
	_ = os.WriteFile(filepath.Join(filepath.Dir(both), "workspace.json"), []byte(`{"folder":"file:///work/preferred"}`), 0o644)
	if got := WorkspaceCwd(filepath.Join(both, "s.jsonl")); got != "/work/preferred" {
		t.Fatalf("workspace.json precedence = %q", got)
	}

	env := map[string]string{"SESSIONDEX_FAKE_HOME": fakeHome}
	opts := Options{EnvLookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok }}
	provs := BuildProviders(opts, "copilot")
	if _, ok := provs["copilot"]; !ok {
		t.Fatalf("expected copilot discovered via code-server/vscode-server")
	}
	metas, err := provs["copilot"].Discover()
	if err != nil || len(metas) != 2 {
		t.Fatalf("discover: %+v %v", metas, err)
	}
	byID := map[string]model.SessionMeta{}
	for _, m := range metas {
		byID[m.SessionID] = m
	}
	if byID["cs-sess-1"].Cwd != "coder" || byID["vs-sess-2"].Cwd != "/home/coder/remote-repo" {
		t.Fatalf("unexpected cwds: %+v", byID)
	}

	// XDG_DATA_HOME respected when SESSIONDEX_FAKE_HOME is NOT set.
	xdgData := filepath.Join(tmp, "custom-xdg-data")
	xdgDirs := VSCodeUserDirs(fakeHome, func(k string) (string, bool) {
		if k == "XDG_DATA_HOME" {
			return xdgData, true
		}
		return "", false
	})
	wantXDG := filepath.Join(xdgData, "code-server", "User")
	foundXDG := false
	for _, d := range xdgDirs {
		if d == wantXDG {
			foundXDG = true
		}
	}
	if !foundXDG {
		t.Fatalf("expected %q in %v", wantXDG, xdgDirs)
	}

	// Isolation via SESSIONDEX_COPILOT_DIR and SESSIONDEX_PROVIDERS_DIR.
	isoCP := filepath.Join(tmp, "isolated-copilot")
	_ = os.MkdirAll(isoCP, 0o755)
	env["SESSIONDEX_COPILOT_DIR"] = isoCP
	if m, _ := BuildProviders(opts, "copilot")["copilot"].Discover(); len(m) != 0 {
		t.Fatalf("expected 0 metas with SESSIONDEX_COPILOT_DIR, got %+v", m)
	}
	delete(env, "SESSIONDEX_COPILOT_DIR")
	isoAll := filepath.Join(tmp, "isolated-all")
	_ = os.MkdirAll(filepath.Join(isoAll, "copilot"), 0o755)
	env["SESSIONDEX_PROVIDERS_DIR"] = isoAll
	if m, _ := BuildProviders(opts, "copilot")["copilot"].Discover(); len(m) != 0 {
		t.Fatalf("expected 0 metas with SESSIONDEX_PROVIDERS_DIR, got %+v", m)
	}
}

// =============================================================================
// 3. dsh v3, parentSession, v0/v3 nested tool-result, session/title
// =============================================================================

func TestDSHVersionPrecedenceParentTitleAndNestedToolResults(t *testing.T) {
	tmp := t.TempDir()
	proj := filepath.Join(tmp, "sessions", "--work-dsh")

	writeZstJSONL(t, filepath.Join(proj, "session-only-v3", "session.v3.jsonl.zstd"), []map[string]any{{"type": "session", "version": 3, "id": "session-only-v3", "cwd": "/work/dsh"}}, false)
	for _, name := range []string{"session.v4.jsonl.zstd", "session.v3.jsonl.zstd", "session.jsonl.zstd"} {
		writeZstJSONL(t, filepath.Join(proj, "session-all", name), []map[string]any{{"type": "session", "version": 4, "id": "session-all", "cwd": "/work/dsh"}}, false)
	}
	for _, name := range []string{"session.v3.jsonl.zstd", "session.jsonl.zstd"} {
		writeZstJSONL(t, filepath.Join(proj, "session-v3-v0", name), []map[string]any{{"type": "session", "version": 3, "id": "session-v3-v0", "cwd": "/work/dsh"}}, false)
	}
	writeZstJSONL(t, filepath.Join(proj, "session-only-v0", "session.jsonl.zstd"), []map[string]any{{"type": "session", "version": 0, "id": "session-only-v0", "cwd": "/work/dsh"}}, false)

	dp := NewDSHProvider(tmp)
	metas, err := dp.Discover()
	if err != nil || len(metas) != 4 {
		t.Fatalf("discover: %+v %v", metas, err)
	}
	byID := map[string]model.SessionMeta{}
	for _, m := range metas {
		byID[m.SessionID] = m
	}
	if filepath.Base(byID["session-only-v3"].FilePath) != "session.v3.jsonl.zstd" ||
		filepath.Base(byID["session-all"].FilePath) != "session.v4.jsonl.zstd" ||
		filepath.Base(byID["session-v3-v0"].FilePath) != "session.v3.jsonl.zstd" ||
		filepath.Base(byID["session-only-v0"].FilePath) != "session.jsonl.zstd" {
		t.Fatalf("wrong version precedence: %+v", byID)
	}

	// Main v3 with session/title + nested tool-results + subagent with parentSession.
	tmp2 := t.TempDir()
	proj2 := filepath.Join(tmp2, "sessions", "--work-dsh")
	mainID := "session-main-v3"
	subID := "0428debb-54b4-4ff5-b022-dc78daf8d99b"
	writeZstJSONL(t, filepath.Join(proj2, mainID, "session.v3.jsonl.zstd"), []map[string]any{
		{"type": "session", "version": 3, "id": mainID, "createdAt": 1000, "cwd": "/work/dsh"},
		{"type": "user/message", "seq": 1, "time": 1100, "data": map[string]any{"content": []any{map[string]any{"type": "text", "text": "Clean tmp files"}}}},
		{"type": "session/title", "seq": 2, "time": 1150, "data": map[string]any{"title": "Fallback title"}},
		{"type": "session/title", "seq": 3, "time": 1160, "data": map[string]any{"title": "Clean /tmp & Docker caches"}},
		{
			"type": "assistant/message", "seq": 4, "time": 1200,
			"data": map[string]any{
				"usage": map[string]any{"prompt_cache_hit_tokens": 5000, "prompt_cache_miss_tokens": 1000, "completion_tokens": 80},
				"message": map[string]any{
					"role": "assistant", "source": map[string]any{"model": "deepseek-flash"},
					"content": []any{
						map[string]any{"type": "text", "text": "Checking files"},
						map[string]any{"type": "tool-call", "id": "call_nested_1", "name": "bash", "arguments": `{"command":"ls"}`},
						map[string]any{"type": "tool-call", "id": "call_nested_2", "name": "bash", "arguments": `{"command":"rm bad"}`},
					},
				},
			},
		},
		{
			"type": "tool/result", "seq": 5, "time": 1300,
			"data": map[string]any{"message": map[string]any{
				"source":  map[string]any{"kind": "tool", "callId": "call_nested_1"},
				"content": []any{map[string]any{"type": "tool-result", "toolCallId": "call_nested_1", "content": []any{map[string]any{"type": "text", "text": "NESTED_LS_OUTPUT_OK"}}, "isError": false}},
			}},
		},
		{
			"type": "tool/result", "seq": 6, "time": 1400,
			"data": map[string]any{"message": map[string]any{
				"content": []any{map[string]any{"type": "tool-result", "toolCallId": "call_nested_2", "content": "PERMISSION_DENIED_STR", "isError": true}},
			}},
		},
	}, false)
	writeZstJSONL(t, filepath.Join(proj2, subID, "session.v4.jsonl.zstd"), []map[string]any{
		{"type": "session", "version": 4, "id": subID, "createdAt": 1500, "cwd": "/work/dsh", "parentSession": mainID, "origin": "subagent"},
		{"type": "session/title", "seq": 1, "time": 1510, "title": "Subagent Top Title"},
		{"type": "assistant/message", "seq": 2, "time": 1600, "data": map[string]any{"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Subagent finished"}}}}},
	}, false)

	dp2 := NewDSHProvider(tmp2)
	mainMeta := findMeta(t, dp2, mainID)
	subMeta := findMeta(t, dp2, subID)
	mainOut, _ := scanCollect(t, dp2, mainMeta.FilePath, &mainMeta, nil)
	_, _ = scanCollect(t, dp2, subMeta.FilePath, &subMeta, nil)

	if mainMeta.Title != "Clean /tmp & Docker caches" || subMeta.Title != "Subagent Top Title" || !subMeta.Subagent || subMeta.ParentSessionID != mainID {
		t.Fatalf("unexpected enriched metas: main=%+v sub=%+v", mainMeta, subMeta)
	}
	asst := mainOut[1]
	if asst.Tools[0].Output != "NESTED_LS_OUTPUT_OK" || asst.Tools[0].IsError || asst.Tools[1].Output != "PERMISSION_DENIED_STR" || !asst.Tools[1].IsError {
		t.Fatalf("unexpected nested tool results: %+v", asst.Tools)
	}
}

// =============================================================================
// 4. Qoder cross-worktree subagents & credits/billable safety
// =============================================================================

func TestQoderCrossWorktreeSubagentsAndCreditsSafety(t *testing.T) {
	tmp := t.TempDir()
	sid := "9cedf065-ac92-4f48-be86-cb3562879b2c"
	mainFile := filepath.Join(tmp, "projects", "-home-coder-vBookmarks", sid+".jsonl")
	wtSub1 := filepath.Join(tmp, "projects", "-home-coder-vBookmarks--qoder-worktrees-audit", sid, "subagents", "agent-aExplore-1eaf.jsonl")
	wtSub2 := filepath.Join(tmp, "projects", "-home-coder-vBookmarks--qoder-worktrees-audit", sid, "subagents", "workflows", "wf1", "agent-nested.jsonl")

	writeJSONL(t, mainFile, []map[string]any{
		{"type": "user", "sessionId": sid, "cwd": "/home/coder/vBookmarks", "timestamp": "2026-12-10T10:00:00Z", "message": map[string]any{"role": "user", "content": "Audit bookmarks extension"}},
		{"type": "assistant", "sessionId": sid, "cwd": "/home/coder/vBookmarks", "timestamp": "2026-12-10T10:00:05Z", "message": map[string]any{
			"id": "qmsg_1", "role": "assistant", "model": "qoder-model", "content": []any{map[string]any{"type": "text", "text": "Starting audit"}},
			"usage": map[string]any{"input_tokens": 0, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 0, "credits": 5.06598224, "original_credits": 5.06598224, "billable": true},
		}},
		{"type": "assistant", "sessionId": sid, "cwd": "/home/coder/vBookmarks", "timestamp": "2026-12-10T10:00:10Z", "message": map[string]any{
			"id": "qmsg_2", "role": "assistant", "model": "qoder-model", "content": []any{map[string]any{"type": "text", "text": "Detailed report"}},
			"usage": map[string]any{"input_tokens": 3000, "cache_read_input_tokens": 10000, "output_tokens": 500, "credits": 9.61, "billable": true},
		}},
	})
	writeJSONL(t, wtSub1, []map[string]any{
		{"type": "assistant", "sessionId": sid, "isSidechain": true, "agentId": "aExplore-1eaf", "cwd": "/home/coder/vBookmarks/.qoder/worktrees/audit", "timestamp": "2026-12-10T10:00:06Z", "message": map[string]any{
			"id": "qsub_1", "role": "assistant", "model": "qoder-fast", "content": []any{map[string]any{"type": "text", "text": "CROSSWORKTREE_SUB1_MARKER"}},
			"usage": map[string]any{"input_tokens": 1200, "output_tokens": 150, "credits": 1.25, "billable": false},
		}},
	})
	writeJSONL(t, wtSub2, []map[string]any{
		{"type": "assistant", "sessionId": sid, "cwd": "/home/coder/vBookmarks/.qoder/worktrees/audit", "timestamp": "2026-12-10T10:00:07Z", "message": map[string]any{
			"id": "qsub_2", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "CROSSWORKTREE_SUB2_MARKER"}},
		}},
	})

	qp := NewQoderProvider(tmp)
	metas, err := qp.Discover()
	if err != nil || len(metas) != 1 {
		t.Fatalf("discover: %+v %v", metas, err)
	}
	meta := metas[0]
	if meta.SessionID != sid || meta.Subagent || meta.FilePath != mainFile || len(meta.Sources) != 3 {
		t.Fatalf("unexpected qoder meta: %+v", meta)
	}
	subMeta := qp.SessionOf(wtSub1)
	if !subMeta.Subagent || subMeta.ParentSessionID != sid || subMeta.SessionID != sid {
		t.Fatalf("unexpected SessionOf: %+v", subMeta)
	}

	var tot model.UsageStats
	var subIDs []string
	for _, src := range meta.Sources {
		recs, _ := scanCollect(t, qp, src, &meta, nil)
		for _, r := range recs {
			tot.Add(r.Usage)
			if r.Subagent {
				subIDs = append(subIDs, r.SubagentID)
			}
		}
	}
	if tot.CostUSD != nil {
		t.Fatalf("credits must not be treated as USD cost, got %v", *tot.CostUSD)
	}
	if tot.InputTokens != 14200 || tot.OutputTokens != 650 {
		t.Fatalf("unexpected totals: %+v", tot)
	}
	if len(subIDs) != 2 || subIDs[0] != "aExplore-1eaf" || subIDs[1] != "agent-nested" {
		t.Fatalf("unexpected subIDs: %v", subIDs)
	}
}

// Python parity: tests/test_provider_fixes.py::test_claude_style_orphan_subagent_in_worktree
func TestClaudeStyleOrphanSubagentInWorktree(t *testing.T) {
	tmp := t.TempDir()
	orphanSID := "orphan-uuid-1234"
	orphanSub := filepath.Join(tmp, "projects", "-work-wt", orphanSID, "subagents", "agent-orphan.jsonl")
	writeJSONL(t, orphanSub, []map[string]any{
		{
			"type": "assistant", "sessionId": orphanSID, "isSidechain": true, "agentId": "orphan-1",
			"cwd": "/work/wt", "timestamp": "2026-12-10T11:00:00Z",
			"message": map[string]any{
				"id": "om1", "role": "assistant",
				"content": []any{map[string]any{"type": "text", "text": "ORPHAN_SUBAGENT_TEXT"}},
				"usage":   map[string]any{"input_tokens": 500, "output_tokens": 50},
			},
		},
	})

	qp := NewQoderProvider(tmp)
	metas, err := qp.Discover()
	if err != nil || len(metas) != 1 {
		t.Fatalf("discover orphan: %+v %v", metas, err)
	}
	if metas[0].SessionID != orphanSID || !metas[0].Subagent {
		t.Fatalf("expected orphan subagent session %q, got %+v", orphanSID, metas[0])
	}
	if got := qp.SessionOf(orphanSub); got.ParentSessionID != orphanSID || !got.Subagent {
		t.Fatalf("SessionOf orphan = %+v", got)
	}
	out, _ := scanCollect(t, qp, orphanSub, &metas[0], nil)
	if len(out) != 1 || out[0].Text != "ORPHAN_SUBAGENT_TEXT" || !out[0].Subagent || out[0].SubagentID != "orphan-1" {
		t.Fatalf("unexpected orphan scan output: %+v", out)
	}
	if out[0].Usage == nil || out[0].Usage.InputTokens != 500 || out[0].Usage.OutputTokens != 50 {
		t.Fatalf("unexpected orphan usage: %+v", out[0].Usage)
	}
}

// =============================================================================
// 5. SQLite VACUUM self-heal, ZCode time_deleted & sequence, ResolveStepOutputFile
// =============================================================================

func initZCodeTestDB(t *testing.T, dbPath string, withTimeDeleted, withSequence bool) *sql.DB {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	tdCol := ""
	if withTimeDeleted {
		tdCol = ", time_deleted INTEGER"
	}
	seqCol := ""
	if withSequence {
		seqCol = ", sequence INTEGER DEFAULT 0, time_created INTEGER DEFAULT 0"
	}
	_, err = db.Exec(`
		CREATE TABLE session(id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER, task_type TEXT, parent_id TEXT` + tdCol + `);
		CREATE TABLE message(id TEXT PRIMARY KEY, session_id TEXT, data TEXT, time_created INTEGER);
		CREATE TABLE part(id TEXT PRIMARY KEY, message_id TEXT, data TEXT` + seqCol + `);
	`)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestSQLiteVacuumSelfHealingWatermark(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "zcode", "db.sqlite")
	db := initZCodeTestDB(t, dbPath, true, true)
	for sIdx := 0; sIdx < 5; sIdx++ {
		sid := fmt.Sprintf("sess_%d", sIdx)
		_, _ = db.Exec("INSERT INTO session VALUES(?,?,?,?,?,?,?,NULL)", sid, "/work/z", fmt.Sprintf("Session %d", sIdx), 1000+sIdx, 2000+sIdx, "root", nil)
		for mIdx := 0; mIdx < 2; mIdx++ {
			mid := fmt.Sprintf("m_%d_%d", sIdx, mIdx)
			role := "user"
			if mIdx == 1 {
				role = "assistant"
			}
			_, _ = db.Exec("INSERT INTO message VALUES(?,?,?,?)", mid, sid, fmt.Sprintf(`{"role":%q}`, role), 1100+sIdx*10+mIdx)
			for pIdx := 0; pIdx < 2; pIdx++ {
				pid := fmt.Sprintf("p_%d_%d_%d", sIdx, mIdx, pIdx)
				_, _ = db.Exec("INSERT INTO part VALUES(?,?,?,?,?)", pid, mid, fmt.Sprintf(`{"type":"text","text":"MSG_%d_%d_%d"}`, sIdx, mIdx, pIdx), pIdx, 1100+pIdx)
			}
		}
	}
	db.Close()

	zp := NewZCodeProvider(dbPath, filepath.Join(tmp, "cache"))
	out1, st1 := scanCollect(t, zp, dbPath, nil, nil)
	if len(out1) != 10 || stateInt64(st1, "msg_wm") != 10 || stateInt64(st1, "part_wm") != 20 {
		t.Fatalf("initial scan: len=%d state=%+v", len(out1), st1)
	}

	// Delete tail sessions + VACUUM + insert new row with rowid 3 (< old msg_wm 10).
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec("DELETE FROM part WHERE message_id NOT LIKE 'm_0_%'")
	_, _ = db.Exec("DELETE FROM message WHERE session_id <> 'sess_0'")
	_, _ = db.Exec("DELETE FROM session WHERE id <> 'sess_0'")
	_, _ = db.Exec("VACUUM")
	_, _ = db.Exec("INSERT INTO message VALUES('m_after_vacuum','sess_0','{\"role\":\"user\"}',9000)")
	_, _ = db.Exec("INSERT INTO part VALUES('p_after_vacuum','m_after_vacuum','{\"type\":\"text\",\"text\":\"POST_VACUUM_HEALED_MARKER\"}',0,9000)")
	db.Close()

	out2, st2 := scanCollect(t, zp, dbPath, nil, st1)
	if stateInt64(st2, "msg_wm") != 3 || stateInt64(st2, "part_wm") != 5 {
		t.Fatalf("post-vacuum state = %+v, want msg_wm=3 part_wm=5", st2)
	}
	found := false
	for _, r := range out2 {
		if r.Text == "POST_VACUUM_HEALED_MARKER" {
			found = true
		}
	}
	if !found {
		t.Fatalf("POST_VACUUM_HEALED_MARKER not emitted after VACUUM self-heal: %+v", out2)
	}

	// Subsequent append resumes incrementally from healed watermark.
	db, _ = sql.Open("sqlite3", dbPath)
	_, _ = db.Exec("INSERT INTO message VALUES('m_after_heal_2','sess_0','{\"role\":\"assistant\"}',9500)")
	_, _ = db.Exec("INSERT INTO part VALUES('p_after_heal_2','m_after_heal_2','{\"type\":\"text\",\"text\":\"POST_HEAL_NEXT_MSG\"}',0,9500)")
	db.Close()
	out3, st3 := scanCollect(t, zp, dbPath, nil, st2)
	if len(out3) != 1 || out3[0].Text != "POST_HEAL_NEXT_MSG" || stateInt64(st3, "msg_wm") != 4 {
		t.Fatalf("post-heal incremental: out=%+v st=%+v", out3, st3)
	}

	// Emptying + VACUUM resets watermarks to 0.
	db, _ = sql.Open("sqlite3", dbPath)
	_, _ = db.Exec("DELETE FROM part")
	_, _ = db.Exec("DELETE FROM message")
	_, _ = db.Exec("VACUUM")
	db.Close()
	out4, st4 := scanCollect(t, zp, dbPath, nil, st3)
	if len(out4) != 0 || stateInt64(st4, "msg_wm") != 0 || stateInt64(st4, "part_wm") != 0 {
		t.Fatalf("empty vacuum: out=%+v st=%+v", out4, st4)
	}
}

func TestZCodeFiltersTimeDeletedAndOrdersPartsBySequence(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "zcode", "db.sqlite")
	db := initZCodeTestDB(t, dbPath, true, true)
	_, _ = db.Exec("INSERT INTO session VALUES('sess_active','/work/z','Active Session',1000,2000,'root',NULL,NULL)")
	_, _ = db.Exec("INSERT INTO session VALUES('sess_deleted','/work/z','Deleted Session',1000,2000,'root',NULL,1793270961906)")
	_, _ = db.Exec(`INSERT INTO message VALUES('m_active','sess_active','{"role":"assistant"}',1500)`)
	_, _ = db.Exec(`INSERT INTO part VALUES('p_last','m_active','{"type":"text","text":"THIRD"}',2,300)`)
	_, _ = db.Exec(`INSERT INTO part VALUES('p_b','m_active','{"type":"text","text":"SECOND_B"}',1,200)`)
	_, _ = db.Exec(`INSERT INTO part VALUES('p_a','m_active','{"type":"text","text":"SECOND_A"}',1,100)`)
	_, _ = db.Exec(`INSERT INTO part VALUES('p_first','m_active','{"type":"text","text":"FIRST"}',0,500)`)
	_, _ = db.Exec(`INSERT INTO message VALUES('m_deleted','sess_deleted','{"role":"user"}',1600)`)
	_, _ = db.Exec(`INSERT INTO part VALUES('p_del','m_deleted','{"type":"text","text":"SOFT_DELETED_SECRET_MARKER"}',0,1600)`)
	db.Close()

	zp := NewZCodeProvider(dbPath, filepath.Join(tmp, "cache"))
	metas, err := zp.Discover()
	if err != nil || len(metas) != 1 || metas[0].SessionID != "sess_active" {
		t.Fatalf("discover: %+v %v", metas, err)
	}
	scanned, _ := scanCollect(t, zp, dbPath, &metas[0], nil)
	if len(scanned) != 1 || scanned[0].SessionID != "sess_active" || scanned[0].Text != "FIRST\nSECOND_A\nSECOND_B\nTHIRD" {
		t.Fatalf("unexpected scanned: %+v", scanned)
	}
	raw, err := zp.ReadRaw(scanned[0].Locator)
	if err != nil {
		t.Fatal(err)
	}
	parts := raw["parts"].([]map[string]any)
	gotPartIDs := []string{parts[0]["id"].(string), parts[1]["id"].(string), parts[2]["id"].(string), parts[3]["id"].(string)}
	if strings.Join(gotPartIDs, ",") != "p_first,p_a,p_b,p_last" {
		t.Fatalf("raw parts order = %v", gotPartIDs)
	}

	// OpenCode without sequence/time_deleted falls back to ORDER BY rowid.
	ocPath := filepath.Join(tmp, "opencode", "opencode.db")
	db2 := initZCodeTestDB(t, ocPath, false, false)
	_, _ = db2.Exec("INSERT INTO session VALUES('oc_1','/work/oc','OC',1000,2000,NULL,NULL)")
	_, _ = db2.Exec(`INSERT INTO message VALUES('om_1','oc_1','{"role":"assistant"}',1100)`)
	_, _ = db2.Exec(`INSERT INTO part VALUES('op_1','om_1','{"type":"text","text":"ROWID_1"}')`)
	_, _ = db2.Exec(`INSERT INTO part VALUES('op_2','om_1','{"type":"text","text":"ROWID_2"}')`)
	db2.Close()

	op := NewOpenCodeProvider(ocPath, filepath.Join(tmp, "cache"))
	ocMetas, err := op.Discover()
	if err != nil || len(ocMetas) != 1 {
		t.Fatalf("oc discover: %+v %v", ocMetas, err)
	}
	ocRecs, err := CollectMessages(op, ocMetas[0])
	if err != nil || len(ocRecs) != 1 || ocRecs[0].Text != "ROWID_1\nROWID_2" {
		t.Fatalf("unexpected oc recs: %+v %v", ocRecs, err)
	}
}

func TestAntigravityResolveStepOutputFile(t *testing.T) {
	tmp := t.TempDir()
	brainDir := filepath.Join(tmp, "brain", "06828ff6-640d-4d98-95dd-d22df7ab11d9")
	stepOut := filepath.Join(brainDir, ".system_generated", "steps", "16", "output.txt")
	if err := os.MkdirAll(filepath.Dir(stepOut), 0o755); err != nil {
		t.Fatal(err)
	}
	fullBody := "FULL UNTRUNCATED OUTPUT\n" + strings.Repeat("line\n", 300) + "TAIL_END_MARKER"
	if err := os.WriteFile(stepOut, []byte(fullBody), 0o644); err != nil {
		t.Fatal(err)
	}

	linuxPtr := "The tool's output was truncated. Find it at file:///home/other/.gemini/antigravity-cli/brain/06828ff6-640d-4d98-95dd-d22df7ab11d9/.system_generated/steps/16/output.txt.\n..."
	if got, ok := ResolveStepOutputFile(brainDir, linuxPtr); !ok || got != fullBody {
		t.Fatalf("linux ptr failed: ok=%v len=%d", ok, len(got))
	}

	winPtr := `Output truncated. See C:\Users\alice\.gemini\antigravity\brain\abc\.system_generated\steps\16\output.txt`
	if got, ok := ResolveStepOutputFile(brainDir, winPtr); !ok || got != fullBody {
		t.Fatalf("win ptr failed: ok=%v", ok)
	}

	if _, ok := ResolveStepOutputFile(brainDir, "file:///tmp/brain/abc/.system_generated/steps/999/output.txt"); ok {
		t.Fatalf("missing step should return false")
	}
	if _, ok := ResolveStepOutputFile(brainDir, "Command exited with code 0.\nhello"); ok {
		t.Fatalf("normal output should return false")
	}
	if _, ok := ResolveStepOutputFile(brainDir, ""); ok {
		t.Fatalf("empty output should return false")
	}

	// Symlink escape outside brain_dir must be blocked.
	outside := filepath.Join(tmp, "secret.txt")
	_ = os.WriteFile(outside, []byte("TOP_SECRET"), 0o644)
	escapeLink := filepath.Join(brainDir, ".system_generated", "steps", "77", "output.txt")
	_ = os.MkdirAll(filepath.Dir(escapeLink), 0o755)
	if err := os.Symlink(outside, escapeLink); err == nil {
		if _, ok := ResolveStepOutputFile(brainDir, "file:///tmp/brain/x/.system_generated/steps/77/output.txt"); ok {
			t.Fatalf("symlink escape outside brainDir was NOT blocked!")
		}
	}
}
