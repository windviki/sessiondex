package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/model"
)

func jsonUnmarshalRaw(b []byte, dst any) error {
	return json.Unmarshal(b, dst)
}

func TestCopilotDiscoverAndParseChatAndState(t *testing.T) {
	fx := buildAllFixtures(t)
	p := BuildProviders(fx.opts, "copilot")["copilot"]
	metas, err := p.Discover()
	if err != nil || len(metas) != 2 {
		t.Fatalf("discover: %+v %v", metas, err)
	}
	byID := map[string]model.SessionMeta{}
	for _, m := range metas {
		byID[m.SessionID] = m
	}

	chat := byID[fx.copilot["session_id"]]
	if chat.Title != "Copilot 配置检查" || chat.Cwd != fx.copilot["cwd"] || chat.FilePath != fx.copilot["chat"] {
		t.Fatalf("unexpected chat meta: %+v", chat)
	}
	stateMeta := byID[fx.copilot["state_session_id"]]
	if stateMeta.Title != "Copilot state session" || stateMeta.Cwd != fx.copilot["state_cwd"] {
		t.Fatalf("unexpected state meta: %+v", stateMeta)
	}

	// Parse chat patches.
	out, _ := scanCollect(t, p, chat.Sources[0], &chat, nil)
	if len(out) != 4 || out[0].Role != "user" || out[1].Role != "assistant" || out[2].Role != "user" || out[3].Role != "assistant" {
		t.Fatalf("unexpected chat out: %+v", out)
	}
	u1, a1, u2, a2 := out[0], out[1], out[2], out[3]
	if u1.Text != "检查 copilotmarker 配置" || u1.Locator.Kind != model.LocatorKindCopilotChat || u1.Locator.RequestIndex != 0 || u1.Locator.Role != "user" {
		t.Fatalf("unexpected u1: %+v", u1)
	}
	if a1.Reasoning != "先看配置文件\n现在总结" || !strings.Contains(a1.Text, "COPILOTTEXT") || a1.Model != "copilot-test-model" || a1.Locator.Line == u1.Locator.Line {
		t.Fatalf("unexpected a1: %+v", a1)
	}
	if len(a1.Tools) != 2 || a1.Tools[0].Name != "copilot_readFile" || a1.Tools[1].Name != "run_in_terminal" {
		t.Fatalf("unexpected a1 tools: %+v", a1.Tools)
	}
	if a1.Tools[1].CallID != "call_c2" || a1.Tools[1].InputSummary != "pytest copilotmarker" || !strings.Contains(a1.Tools[1].Output, "COPILOTOUT 3 passed") || a1.Tools[1].IsError {
		t.Fatalf("unexpected terminal tool: %+v", a1.Tools[1])
	}
	if u2.Text != "第二个问题 secondprompt" || a2.Text != "第二轮的回复 SECONDTEXT" || a2.Tools[0].Name != "runSubagent" || a2.Tools[0].InputSummary != "检查 subagent marker" {
		t.Fatalf("unexpected round 2: u2=%+v a2=%+v", u2, a2)
	}

	// Raw round-trip + ErrNotFound.
	raw1, err := p.ReadRaw(u1.Locator)
	if err != nil || raw1["requestId"] != "request_1" {
		t.Fatalf("ReadRaw u1: %v %v", raw1, err)
	}
	raw2, err := p.ReadRaw(u2.Locator)
	if err != nil || raw2["requestId"] != "request_2" {
		t.Fatalf("ReadRaw u2: %v %v", raw2, err)
	}
	badLoc := u1.Locator
	badLoc.RequestIndex = 99
	if _, err := p.ReadRaw(badLoc); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// IterMessages carries full untruncated input map.
	recs, err := CollectMessages(p, chat)
	if err != nil {
		t.Fatal(err)
	}
	termInput, ok := recs[1].Tools[1].Input.(map[string]any)
	if !ok || termInput["command"] != "pytest copilotmarker" || termInput["cwd"] != fx.copilot["cwd"] {
		t.Fatalf("unexpected terminal input: %#v", recs[1].Tools[1].Input)
	}

	// Parse state events.
	sOut, _ := scanCollect(t, p, stateMeta.Sources[0], &stateMeta, nil)
	if len(sOut) != 3 || sOut[0].Role != "user" || sOut[1].Role != "assistant" || sOut[2].Role != "assistant" {
		t.Fatalf("unexpected state out: %+v", sOut)
	}
	if sOut[0].Text != "检查 stateeventsmarker 配置" || sOut[1].Reasoning != "STATE_THINK" ||
		sOut[1].Model != "copilot-state-model" || sOut[1].Tools[0].Name != "view" ||
		sOut[1].Tools[0].Output != "STATEOUT file content" || sOut[2].Text != "STATE_FINAL 完成" {
		t.Fatalf("unexpected state records: %+v", sOut)
	}
	rawEv, err := p.ReadRaw(sOut[0].Locator)
	if err != nil || rawEv["type"] != "user.message" {
		t.Fatalf("unexpected raw event: %v %v", rawEv, err)
	}
}

func TestCopilotJSONSnapshotPushTruncateResultDetailsAndDedup(t *testing.T) {
	// 1. Pretty-printed JSON snapshot with Windows workspace.
	tmp := t.TempDir()
	sid := "chat-json-snapshot"
	chat := filepath.Join(tmp, "workspaceStorage", "abc", "chatSessions", sid+".json")
	if err := os.MkdirAll(filepath.Dir(chat), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(filepath.Dir(chat)), "workspace.json"), mustJSON(t, map[string]any{"folder": "file:///C:/work/My%20Project"}), 0o644); err != nil {
		t.Fatal(err)
	}
	pretty, err := json.MarshalIndent(map[string]any{
		"version": 3, "sessionId": sid, "creationDate": 1000, "customTitle": "JSON 快照会话",
		"requests": []any{map[string]any{
			"requestId": "request_json", "timestamp": 1000, "modelId": "copilot-json-model",
			"message":  map[string]any{"text": "读取 JSON 快照"},
			"response": []any{map[string]any{"kind": "thinking", "id": "thinking_json", "value": "检查快照格式"}, map[string]any{"value": "JSON snapshot answer"}},
		}},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(chat, pretty, 0o644); err != nil {
		t.Fatal(err)
	}
	cp := NewCopilotProvider(tmp)
	meta := findMeta(t, cp, sid)
	if meta.Title != "JSON 快照会话" || meta.Cwd != "C:/work/My Project" {
		t.Fatalf("unexpected snapshot meta: %+v", meta)
	}
	out, _ := scanCollect(t, cp, meta.Sources[0], &meta, nil)
	if len(out) != 2 || out[0].Text != "读取 JSON 快照" || out[1].Text != "JSON snapshot answer" || out[1].Reasoning != "检查快照格式" {
		t.Fatalf("unexpected snapshot out: %+v", out)
	}

	// 2. Push patch rewrite & truncate (kind=2 with i).
	tmp2 := t.TempDir()
	sid2 := "chat-push-patch"
	chat2 := filepath.Join(tmp2, "workspaceStorage", "abc", "chatSessions", sid2+".jsonl")
	writeJSONL(t, chat2, []map[string]any{
		{"kind": 0, "v": map[string]any{"sessionId": sid2, "creationDate": 1000, "requests": []any{
			map[string]any{"requestId": "r1", "timestamp": 1000, "message": map[string]any{"text": "original prompt"}, "response": []any{map[string]any{"value": "keep"}, map[string]any{"value": "stale"}}},
			map[string]any{"requestId": "r2", "timestamp": 2000, "message": map[string]any{"text": "replaced prompt"}, "response": []any{map[string]any{"value": "replaced response"}}},
		}}},
		{"kind": 2, "k": []any{"requests", 0, "response"}, "i": 1, "v": []any{map[string]any{"value": "REWRITTEN"}}},
		{"kind": 2, "k": []any{"requests"}, "i": 1, "v": []any{
			map[string]any{"requestId": "r3", "timestamp": 3000, "message": map[string]any{"text": "kept prompt"}, "response": []any{map[string]any{"value": "kept response"}}},
			map[string]any{"requestId": "r4", "timestamp": 4000, "message": map[string]any{"text": "discarded prompt"}, "response": []any{map[string]any{"value": "discarded response"}}},
		}},
		{"kind": 2, "k": []any{"requests"}, "i": 2},
	})
	cp2 := NewCopilotProvider(tmp2)
	meta2 := findMeta(t, cp2, sid2)
	out2, _ := scanCollect(t, cp2, meta2.Sources[0], &meta2, nil)
	gotTexts := []string{out2[0].Text, out2[1].Text, out2[2].Text, out2[3].Text}
	wantTexts := []string{"original prompt", "keepREWRITTEN", "kept prompt", "kept response"}
	if strings.Join(gotTexts, "|") != strings.Join(wantTexts, "|") {
		t.Fatalf("push/truncate texts = %v, want %v", gotTexts, wantTexts)
	}

	// 3. Thinking array & resultDetails object with isError.
	tmp3 := t.TempDir()
	sid3 := "chat-real-response-shapes"
	chat3 := filepath.Join(tmp3, "workspaceStorage", "abc", "chatSessions", sid3+".jsonl")
	writeJSONL(t, chat3, []map[string]any{
		{"kind": 0, "v": map[string]any{"sessionId": sid3, "creationDate": 1000, "requests": []any{
			map[string]any{
				"requestId": "r1", "timestamp": 1000, "responseTimestamp": 9000,
				"message": map[string]any{"text": "run tests"},
				"response": []any{
					map[string]any{"kind": "thinking", "id": "thinking_1", "value": []any{"THINK_A", "THINK_B"}},
					map[string]any{
						"kind": "toolInvocationSerialized", "toolCallId": "call_1", "toolId": "run_in_terminal",
						"toolSpecificData": map[string]any{"kind": "terminal", "commandLine": map[string]any{"original": "pytest"}},
						"resultDetails": map[string]any{
							"input":   "pytest",
							"output":  []any{map[string]any{"type": "embed", "value": "RESULT_A"}, map[string]any{"type": "text", "text": "RESULT_B"}},
							"isError": true,
						},
					},
					map[string]any{"kind": "markdownContent", "value": "finished"},
				},
			},
		}}},
	})
	cp3 := NewCopilotProvider(tmp3)
	meta3 := findMeta(t, cp3, sid3)
	out3, _ := scanCollect(t, cp3, meta3.Sources[0], &meta3, nil)
	a := out3[1]
	if a.Reasoning != "THINK_A\nTHINK_B" || a.Text != "finished" || a.TSMs != 9000 || a.Tools[0].Output != "RESULT_A\nRESULT_B" || !a.Tools[0].IsError {
		t.Fatalf("unexpected real response shapes: %+v", a)
	}

	// 4. Dedup coexisting .json and .jsonl sessions (newer .jsonl wins, preserves title).
	tmp4 := t.TempDir()
	sid4 := "dup-session-id"
	chatDir4 := filepath.Join(tmp4, "workspaceStorage", "abc", "chatSessions")
	if err := os.MkdirAll(chatDir4, 0o755); err != nil {
		t.Fatal(err)
	}
	oldJSON := filepath.Join(chatDir4, sid4+".json")
	newJSONL := filepath.Join(chatDir4, sid4+".jsonl")
	if err := os.WriteFile(oldJSON, mustJSON(t, map[string]any{
		"version": 3, "sessionId": sid4, "creationDate": 1000, "customTitle": "Snapshot Title",
		"requests": []any{map[string]any{"requestId": "r1", "timestamp": 1000, "message": map[string]any{"text": "DEDUPMARKER old"}, "response": []any{map[string]any{"value": "old"}}}},
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	writeJSONL(t, newJSONL, []map[string]any{
		{"kind": 0, "v": map[string]any{
			"version": 3, "sessionId": sid4, "creationDate": 1000,
			"requests": []any{map[string]any{"requestId": "r1", "timestamp": 1000, "message": map[string]any{"text": "DEDUPMARKER new"}, "response": []any{map[string]any{"value": "new"}}}},
		}},
	})
	now := time.Now()
	_ = os.Chtimes(oldJSON, now.Add(-10*time.Second), now.Add(-10*time.Second))
	_ = os.Chtimes(newJSONL, now, now)

	cp4 := NewCopilotProvider(tmp4)
	metas4, err := cp4.Discover()
	if err != nil || len(metas4) != 1 || metas4[0].Sources[0] != newJSONL || metas4[0].Title != "Snapshot Title" {
		t.Fatalf("unexpected dedup metas: %+v %v", metas4, err)
	}
}

func TestCopilotCustomTitlePatchLargeKind1BOMAndDynamicCap(t *testing.T) {
	tmp := t.TempDir()
	chatDir := filepath.Join(tmp, "workspaceStorage", "abc", "chatSessions")
	if err := os.MkdirAll(chatDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. JSONL with BOM, >100KB response update, >100KB result noise, and kind=1 customTitle patch.
	sid1 := "patched-title-session"
	jsonlPath := filepath.Join(chatDir, sid1+".jsonl")
	bigOutput := strings.Repeat("X", 105000) + " LARGEKIND1MARKER"
	bigNoise := strings.Repeat("Y", 105000) + " IGNOREDRESULTNOISE"
	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	for _, line := range []map[string]any{
		{"kind": 0, "v": map[string]any{"version": 3, "sessionId": sid1, "creationDate": 1000, "requests": []any{
			map[string]any{"requestId": "r1", "timestamp": 1000, "message": map[string]any{"text": "first prompt"}, "response": []any{map[string]any{"value": "placeholder"}}},
		}}},
		{"kind": 1, "k": []any{"requests", 0, "response", 0}, "v": map[string]any{"value": bigOutput}},
		{"kind": 1, "k": []any{"requests", 0, "result"}, "v": map[string]any{"metadata": bigNoise}},
		{"kind": 1, "k": []any{"customTitle"}, "v": "动态补丁标题"},
	} {
		buf.Write(mustJSON(t, line))
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(jsonlPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. >256KB JSON snapshot with BOM and customTitle near the tail.
	sid2 := "bom-large-snapshot"
	jsonPath := filepath.Join(chatDir, sid2+".json")
	filler := strings.Repeat("Z", 300000)
	// Write explicit JSON with sessionId & customTitle at the tail so header read misses them.
	tailPayload := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"version":3,"requests":[{"requestId":"r1","timestamp":2000,"message":{"text":"`+filler+` BOMMARKER"},"response":[{"value":"ok"}]}],"sessionId":"`+sid2+`","creationDate":2000,"customTitle":"末尾快照标题"}`)...)
	if err := os.WriteFile(jsonPath, tailPayload, 0o644); err != nil {
		t.Fatal(err)
	}

	cp := NewCopilotProvider(tmp)
	m1 := findMeta(t, cp, sid1)
	m2 := findMeta(t, cp, sid2)
	if m1.Title != "动态补丁标题" || m2.Title != "末尾快照标题" {
		t.Fatalf("titles: m1=%q m2=%q", m1.Title, m2.Title)
	}
	o1, _ := scanCollect(t, cp, jsonlPath, &m1, nil)
	if !strings.Contains(o1[1].Text, "LARGEKIND1MARKER") || strings.Contains(o1[1].Text, "IGNOREDRESULTNOISE") {
		t.Fatalf("unexpected large kind1 text")
	}
	o2, _ := scanCollect(t, cp, jsonPath, &m2, nil)
	if !strings.Contains(o2[0].Text, "BOMMARKER") {
		t.Fatalf("missing BOMMARKER")
	}

	// 3. Events cwd enrichment and dynamic model.ToolOutputIndexCap.
	sid3 := "state-deep-session"
	evPath := filepath.Join(tmp, "session-state", sid3, "events.jsonl")
	writeJSONL(t, evPath, []map[string]any{
		{"type": "session.start", "timestamp": "2026-10-23T10:00:00.000Z", "data": map[string]any{"sessionId": sid3, "selectedModel": "copilot-cli-model", "context": map[string]any{"cwd": `C:\work\CopilotCLI`}}},
		{"type": "assistant.message", "timestamp": "2026-10-23T10:00:02.000Z", "data": map[string]any{"content": "running tool", "toolRequests": []any{map[string]any{"toolCallId": "c1", "name": "bash", "arguments": map[string]any{"cmd": "ls"}}}}},
		{"type": "tool.execution_complete", "timestamp": "2026-10-23T10:00:03.000Z", "data": map[string]any{"toolCallId": "c1", "success": true, "result": map[string]any{"content": "0123456789abcdefghij"}}},
	})
	m3 := findMeta(t, cp, sid3)
	oldCap := model.ToolOutputIndexCap
	model.ToolOutputIndexCap = 12
	defer func() { model.ToolOutputIndexCap = oldCap }()
	o3, _ := scanCollect(t, cp, evPath, &m3, nil)
	if m3.Cwd != `C:\work\CopilotCLI` {
		t.Fatalf("expected session.Cwd enriched to Windows path, got %q", m3.Cwd)
	}
	if len(o3[0].Tools[0].Output) != 12 {
		t.Fatalf("output len = %d, want 12", len(o3[0].Tools[0].Output))
	}

	// 4. vscode-remote:// workspace URI decoding.
	wsDir := filepath.Join(tmp, "workspaceStorage", "remote1")
	rChatDir := filepath.Join(wsDir, "chatSessions")
	if err := os.MkdirAll(rChatDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "workspace.json"), []byte(`{"folder": "vscode-remote://ssh-remote%2Bcoder@example.com/home/coder/my%20proj"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := WorkspaceCwd(filepath.Join(rChatDir, "s1.jsonl")); got != "/home/coder/my proj" {
		t.Fatalf("WorkspaceCwd remote = %q", got)
	}
}

// Python parity: tests/test_copilot.py::test_no_storage & test_incremental_rescan_after_chat_append
func TestCopilotNoStorageAndIncrementalRescanAfterAppend(t *testing.T) {
	// test_no_storage
	nowhere := filepath.Join(t.TempDir(), "nowhere")
	emptyCP := NewCopilotProvider(nowhere)
	if metas, err := emptyCP.Discover(); err != nil || len(metas) != 0 {
		t.Fatalf("expected empty discover for nonexistent dir, got %+v %v", metas, err)
	}

	// test_incremental_rescan_after_chat_append
	fx := buildAllFixtures(t)
	p := BuildProviders(fx.opts, "copilot")["copilot"]
	meta := findMeta(t, p, fx.copilot["session_id"])
	out1, _ := scanCollect(t, p, fx.copilot["chat"], &meta, nil)
	if len(out1) != 4 {
		t.Fatalf("initial len = %d, want 4", len(out1))
	}
	appendJSONL(t, fx.copilot["chat"], []map[string]any{
		{
			"kind": 2, "k": []any{"requests"},
			"v": []any{map[string]any{
				"requestId": "request_3", "timestamp": 1761100000000, "modelId": "copilot-test-model",
				"message":  map[string]any{"text": "新增请求 INCREMENTALCOPILOT"},
				"response": []any{map[string]any{"value": "新增回复"}},
			}},
		},
	})
	out2, _ := scanCollect(t, p, fx.copilot["chat"], &meta, nil)
	if len(out2) != 6 || out2[4].Role != "user" || !strings.Contains(out2[4].Text, "INCREMENTALCOPILOT") || out2[5].Text != "新增回复" {
		t.Fatalf("rescan after append: %+v", out2)
	}
	// Old content still present exactly once in user+assistant turns (indices 0 & 1).
	markerCount := 0
	for _, r := range out2 {
		if strings.Contains(r.Text, "copilotmarker") {
			markerCount++
		}
	}
	if markerCount != 2 {
		t.Fatalf("copilotmarker count = %d, want 2", markerCount)
	}
}
