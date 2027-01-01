package provider

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	_ "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/model"
)

// =============================================================================
// Regression Tests for Parity Bugs Discovered During Go-vs-Python Audit
// =============================================================================

func TestAuditRegressionFixes(t *testing.T) {
	t.Run("sqlite_open_snapshot_special_chars_in_cache_dir", func(t *testing.T) {
		tmp := t.TempDir()
		dbPath := filepath.Join(tmp, "src #100%", "opencode.db")
		db := initZCodeTestDB(t, dbPath, false, false)
		_, _ = db.Exec("PRAGMA journal_mode=WAL")
		_, _ = db.Exec("INSERT INTO session VALUES('s1','/work','T',1000,2000,NULL,NULL)")
		_, _ = db.Exec(`INSERT INTO message VALUES('m1','s1','{"role":"user"}',1000)`)
		_, _ = db.Exec(`INSERT INTO part VALUES('p1','m1','{"type":"text","text":"snap ok"}')`)
		db.Close()

		// Cache dir itself contains #, %, spaces, and CJK characters (plus ? on non-Windows, where NTFS forbids ?).
		cacheName := "cache #100% ?中文"
		if runtime.GOOS == "windows" {
			cacheName = "cache #100% 中文"
		}
		cacheDir := filepath.Join(tmp, cacheName)
		snap, err := OpenSnapshot(dbPath, cacheDir)
		if err != nil {
			t.Fatalf("OpenSnapshot with special-char cacheDir failed: %v", err)
		}
		defer snap.Close()
		var cnt int
		if err := snap.QueryRow("SELECT COUNT(*) FROM message").Scan(&cnt); err != nil || cnt != 1 {
			t.Fatalf("snapshot query: cnt=%d err=%v", cnt, err)
		}
	})

	t.Run("sqlite_empty_tokens_map_falls_back_to_usage", func(t *testing.T) {
		tmp := t.TempDir()
		dbPath := filepath.Join(tmp, "zcode", "db.sqlite")
		db := initZCodeTestDB(t, dbPath, false, false)
		_, _ = db.Exec("INSERT INTO session VALUES('s1','/work','T',1000,2000,'root',NULL)")
		// Empty tokens: {} must fall back to usage: {...} on both step-finish and message data.
		_, _ = db.Exec(`INSERT INTO message VALUES('m1','s1',?,1000)`, string(mustJSON(t, map[string]any{
			"role":           "assistant",
			"modelSelection": map[string]any{"modelId": "zcode-sel-3.16"},
			"tokens":         map[string]any{},
			"usage":          map[string]any{"input_tokens": 500, "output_tokens": 50},
		})))
		_, _ = db.Exec(`INSERT INTO part VALUES('p1','m1',?)`, string(mustJSON(t, map[string]any{"type": "text", "text": "msg1"})))

		_, _ = db.Exec(`INSERT INTO message VALUES('m2','s1',?,2000)`, string(mustJSON(t, map[string]any{
			"role":  "assistant",
			"model": map[string]any{"modelID": "zcode-obj-model"},
		})))
		_, _ = db.Exec(`INSERT INTO part VALUES('p2a','m2',?)`, string(mustJSON(t, map[string]any{"type": "text", "text": "msg2"})))
		_, _ = db.Exec(`INSERT INTO part VALUES('p2b','m2',?)`, string(mustJSON(t, map[string]any{
			"type":   "step-finish",
			"tokens": map[string]any{},
			"usage":  map[string]any{"input_tokens": 700, "output_tokens": 70},
		})))
		_, _ = db.Exec(`INSERT INTO part VALUES('p2c','m2',?)`, string(mustJSON(t, map[string]any{
			"type": "tool", "callId": "c-err", "tool": "Bash",
			"state": map[string]any{"status": "error", "input": map[string]any{"command": "false"}, "error": "boom"},
		})))
		db.Close()

		zp := NewZCodeProvider(dbPath, filepath.Join(tmp, "cache"))
		metas, err := zp.Discover()
		if err != nil || len(metas) != 1 {
			t.Fatalf("discover: %+v %v", metas, err)
		}
		items, err := zp.IterMessages(metas[0], true)
		if err != nil || len(items) != 2 {
			t.Fatalf("IterMessages: %+v %v", items, err)
		}
		if items[0].Record.Model != "zcode-sel-3.16" || items[0].Record.Usage == nil || items[0].Record.Usage.InputTokens != 500 {
			t.Fatalf("m1 empty tokens fallback failed: %+v", items[0].Record)
		}
		if items[1].Record.Model != "zcode-obj-model" || items[1].Record.Usage == nil || items[1].Record.Usage.InputTokens != 700 {
			t.Fatalf("m2 step-finish empty tokens fallback failed: %+v", items[1].Record)
		}
		if len(items[1].Record.Tools) != 1 || items[1].Record.Tools[0].Output != "error: boom" || !items[1].Record.Tools[0].IsError {
			t.Fatalf("m2 tool error output failed: %+v", items[1].Record.Tools)
		}
		if items[0].Raw["message"] == nil || items[0].Raw["parts"] == nil {
			t.Fatalf("expected raw message+parts, got %+v", items[0].Raw)
		}
	})

	t.Run("dsh_empty_data_usage_falls_back_to_msg_usage", func(t *testing.T) {
		tmp := t.TempDir()
		f := filepath.Join(tmp, "sessions", "--work", "session-u1", "session.v4.jsonl.zstd")
		writeZstJSONL(t, f, []map[string]any{
			{"type": "session", "version": 4, "id": "u1", "cwd": "/work"},
			{
				"type": "assistant/message", "seq": 1, "time": 1000,
				"data": map[string]any{
					"usage": map[string]any{},
					"message": map[string]any{
						"role":    "assistant",
						"content": "hello",
						"usage":   map[string]any{"prompt_cache_hit_tokens": 300, "prompt_cache_miss_tokens": 100, "completion_tokens": 25},
					},
				},
			},
			{
				"type": "response/usage", "seq": 2, "time": 1100,
				"data": map[string]any{"usage": map[string]any{"prompt_cache_hit_tokens": 50, "prompt_cache_miss_tokens": 10, "completion_tokens": 5}},
			},
		}, false)
		dp := NewDSHProvider(tmp)
		meta := findMeta(t, dp, "session-u1")
		items, err := dp.IterMessages(meta, true)
		if err != nil || len(items) != 1 || items[0].Record.Usage == nil {
			t.Fatalf("dsh fallback: %+v %v", items, err)
		}
		if items[0].Record.Usage.InputTokens != 460 || items[0].Record.Usage.OutputTokens != 30 {
			t.Fatalf("expected accumulated fallback+response usage (460/30), got %+v", items[0].Record.Usage)
		}
	})

	t.Run("antigravity_resolve_step_output_cjk_runes_and_invalid_utf8", func(t *testing.T) {
		tmp := t.TempDir()
		brainDir := filepath.Join(tmp, "brain", "conv-cjk")
		stepOut := filepath.Join(brainDir, ".system_generated", "steps", "42", "output.txt")
		_ = os.MkdirAll(filepath.Dir(stepOut), 0o755)
		// Write valid text + invalid UTF-8 byte sequence (0xFF, 0xFE)
		_ = os.WriteFile(stepOut, append([]byte("前文"), 0xFF, 0xFE, 'o', 'k'), 0o644)

		// 800 CJK runes = 2400 bytes (>2048 bytes, <2048 runes): rune truncation must still find pointer!
		cjkPrefix := strings.Repeat("中", 800)
		content := cjkPrefix + " see file:///x/.system_generated/steps/42/output.txt"
		got, ok := ResolveStepOutputFile(brainDir, content)
		if !ok {
			t.Fatal("ResolveStepOutputFile failed on >2048-byte (<2048-rune) CJK prefix")
		}
		if !utf8.ValidString(got) || !strings.Contains(got, "\uFFFD") || !strings.HasPrefix(got, "前文") || !strings.HasSuffix(got, "ok") {
			t.Fatalf("expected valid UTF-8 with replacement char, got %q", got)
		}
	})

	t.Run("copilot_norm_tool_token_chained_prefixes_and_no_slice_mutation_and_zero_completedAt", func(t *testing.T) {
		// Chained prefix stripping: copilot_run_in_terminal -> terminal (matches Python)
		if got := normToolToken("copilot_run_in_terminal"); got != "terminal" {
			t.Fatalf("normToolToken(copilot_run_in_terminal) = %q, want terminal", got)
		}
		if !toolsCompatible("copilot_run_in_terminal", "terminal") {
			t.Fatal("copilot_run_in_terminal should be compatible with terminal")
		}
		if !toolsCompatible("copilot_findFiles", "file_search") || !toolsCompatible("copilot_findTextInFiles", "grep_search") || !toolsCompatible("copilot_listDirectory", "list_dir") {
			t.Fatal("alias compatibility failed")
		}

		// ExtractSkippedResultMeta must NOT mutate caller byte buffer
		raw := []byte(`{"kind":1,"k":["requests",0,"result"],"v":{"details":"Model X • 1x","usage":{"promptTokens":100,"outputTokens":20}}}`)
		orig := append([]byte(nil), raw...)
		idx, stub, ok := ExtractSkippedResultMeta(raw)
		if !ok || idx != 0 || stub["details"] != "Model X • 1x" {
			t.Fatalf("ExtractSkippedResultMeta: ok=%v idx=%d stub=%+v", ok, idx, stub)
		}
		if !bytes.Equal(raw, orig) {
			t.Fatal("ExtractSkippedResultMeta mutated input buffer")
		}

		// completedAt=0 falls back to startedAt
		_, _, _, toolTS := cpExtractResponse([]any{
			map[string]any{
				"kind": "toolInvocationSerialized", "toolId": "run_in_terminal", "toolCallId": "c1",
				"completedAt": 0, "startedAt": 1761000005000,
			},
		}, true)
		if toolTS != 1761000005000 {
			t.Fatalf("toolTS with completedAt=0 = %d, want 1761000005000", toolTS)
		}
	})
}

// =============================================================================
// Table-Driven Corner-Case Matrix Across ALL 8 Agents
// =============================================================================

func TestAll8AgentsProviderMetadataAndDefaultConstructors(t *testing.T) {
	tmp := t.TempDir()
	env := map[string]string{"SESSIONDEX_FAKE_HOME": tmp}
	opts := Options{
		Platform:  "linux",
		EnvLookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
	}

	cases := []struct {
		name           string
		ctor           func() Provider
		wantKind       string
		wantAppend     bool
	}{
		{"claude", func() Provider { return NewClaudeProvider("", opts) }, "jsonl", true},
		{"zcode", func() Provider { return NewZCodeProvider("", "", opts) }, "sqlite", true},
		{"kimi", func() Provider { return NewKimiProvider("", opts) }, "jsonl", true},
		{"dsh", func() Provider { return NewDSHProvider("", opts) }, "jsonl_zst", false},
		{"qoder", func() Provider { return NewQoderProvider("", opts) }, "jsonl", true},
		{"opencode", func() Provider { return NewOpenCodeProvider("", "", opts) }, "sqlite", true},
		{"antigravity", func() Provider { return NewAntigravityProvider("", "", opts) }, "jsonl", true},
		{"copilot", func() Provider { return NewCopilotProvider("", opts) }, "jsonl", false},
	}

	sampleFile := filepath.Join(tmp, "fp.txt")
	_ = os.WriteFile(sampleFile, []byte("hello"), 0o644)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.ctor()
			if p.Name() != tc.name {
				t.Fatalf("Name() = %q, want %q", p.Name(), tc.name)
			}
			if p.Kind() != tc.wantKind {
				t.Fatalf("Kind() = %q, want %q", p.Kind(), tc.wantKind)
			}
			if p.SupportsAppend() != tc.wantAppend {
				t.Fatalf("SupportsAppend() = %v, want %v", p.SupportsAppend(), tc.wantAppend)
			}
			if p.HasStorage() {
				t.Fatalf("empty fake home should not have storage for %s", tc.name)
			}
			sz, mt, err := p.SourceFingerprint(sampleFile)
			if err != nil || sz != 5 || mt == 0 {
				t.Fatalf("SourceFingerprint = (%d, %d, %v)", sz, mt, err)
			}
			if _, _, err := p.SourceFingerprint(filepath.Join(tmp, "missing")); err == nil {
				t.Fatal("expected error for missing fingerprint file")
			}
		})
	}
}

func TestAll8AgentsCorruptEmptyUnicodeTimestampsAndReadRaw(t *testing.T) {
	deepText := "深层中文测试 🚀 café naïve 日本語テスト 한국어\nline2"

	// Table-driven tests over all 8 agents for:
	// 1. Corrupt / malformed JSON / JSONL lines interleaved with valid records
	// 2. Empty / zero-message sessions
	// 3. Duplicate & out-of-order timestamps
	// 4. Deep CJK / Unicode / emoji content
	// 5. ReadRaw locator accuracy & invalid locator error handling
	// 6. Incremental append vs file rewrite
	agents := []string{"claude", "qoder", "kimi", "dsh", "zcode", "opencode", "antigravity", "copilot"}

	for _, agent := range agents {
		agent := agent
		t.Run(agent, func(t *testing.T) {
			tmp := t.TempDir()
			switch agent {
			case "claude", "qoder":
				var p Provider
				if agent == "claude" {
					p = NewClaudeProvider(tmp)
				} else {
					p = NewQoderProvider(tmp)
				}
				proj := filepath.Join(tmp, "projects", "-work-edge")
				emptyFile := filepath.Join(proj, "empty-sess.jsonl")
				_ = os.MkdirAll(proj, 0o755)
				_ = os.WriteFile(emptyFile, []byte("\n{\"type\":\"system\"}\n{bad json\n"), 0o644)

				mainFile := filepath.Join(proj, "edge-sess.jsonl")
				// BOM + corrupt line + duplicate/out-of-order timestamps + deep Unicode + multi-block error tool_result
				var buf bytes.Buffer
				buf.Write([]byte{0xEF, 0xBB, 0xBF})
				buf.WriteString("{not valid json}\n")
				buf.WriteString("42\n")
				buf.WriteString(`{"type":"user","sessionId":"edge-sess","timestamp":"2026-10-20T12:00:00Z","message":{"role":"user","content":` + string(mustJSON(t, deepText)) + `}}` + "\n")
				buf.WriteString(`{"type":"assistant","sessionId":"edge-sess","timestamp":"2026-10-20T11:00:00Z","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"earlier ts"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}],"usage":{"input_tokens":100,"output_tokens":10}}}` + "\n")
				// Higher-output duplicate message.id wins usage; lower-output duplicate loses usage.
				buf.WriteString(`{"type":"assistant","sessionId":"edge-sess","timestamp":"2026-10-20T11:00:00Z","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"dup ts richer"}],"usage":{"input_tokens":100,"output_tokens":50}}}` + "\n")
				buf.WriteString(`{"type":"assistant","sessionId":"edge-sess","timestamp":"2026-10-20T11:00:00Z","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"dup ts poorer"}],"usage":{"input_tokens":100,"output_tokens":20}}}` + "\n")
				buf.WriteString(`{"type":"user","sessionId":"edge-sess","timestamp":"2026-10-20T12:05:00Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":[{"type":"text","text":"err1"},{"type":"text","text":"err2"}]}]}}` + "\n")
				_ = os.WriteFile(mainFile, buf.Bytes(), 0o644)

				metas, err := p.Discover()
				if err != nil || len(metas) != 2 {
					t.Fatalf("discover: %+v %v", metas, err)
				}
				emptyMeta := findMeta(t, p, "empty-sess")
				emptyOut, _ := scanCollect(t, p, emptyFile, &emptyMeta, nil)
				if len(emptyOut) != 0 {
					t.Fatalf("expected 0 messages for empty session, got %+v", emptyOut)
				}

				edgeMeta := findMeta(t, p, "edge-sess")
				out, st := scanCollect(t, p, mainFile, &edgeMeta, nil)
				if len(out) != 4 || out[0].Text != deepText || out[1].Tools[0].Output != "err1\nerr2" || !out[1].Tools[0].IsError {
					t.Fatalf("unexpected edge out: %+v", out)
				}
				// Richer usage kept only on out[2]
				if out[1].Usage != nil || out[2].Usage == nil || out[2].Usage.OutputTokens != 50 || out[3].Usage != nil {
					t.Fatalf("usage dedup higher-output priority failed: %+v %+v %+v", out[1].Usage, out[2].Usage, out[3].Usage)
				}
				// IterMessages(includeRaw=true) includes tool_result carrier record with tool_results preview
				items, err := p.IterMessages(edgeMeta, true)
				if err != nil || len(items) != 5 || len(items[4].Record.ToolResults) != 1 {
					t.Fatalf("IterMessages includeRaw: len=%d err=%v", len(items), err)
				}
				// ReadRaw accuracy & error cases
				raw, err := p.ReadRaw(out[0].Locator)
				if err != nil || raw["type"] != "user" {
					t.Fatalf("ReadRaw: %v %v", raw, err)
				}
				if _, err := p.ReadRaw(model.NewJSONLLocator(mainFile, 0)); !errors.Is(err, ErrNotFound) {
					t.Fatalf("expected ErrNotFound for line 0, got %v", err)
				}
				if _, err := p.ReadRaw(model.NewJSONLLocator(mainFile, 999)); !errors.Is(err, ErrNotFound) {
					t.Fatalf("expected ErrNotFound for line 999, got %v", err)
				}

				// Truncated trailing line + incremental append + full file rewrite
				appendBytes := `{"type":"user","sessionId":"edge-sess","timestamp":"2026-10-20T12:10:00Z","message":{"role":"user","content":"reappended"}}` + "\n"
				fh, _ := os.OpenFile(mainFile, os.O_APPEND|os.O_WRONLY, 0o644)
				_, _ = fh.WriteString(appendBytes[:25])
				fh.Close()
				outPartial, stPartial := scanCollect(t, p, mainFile, &edgeMeta, st)
				if len(outPartial) != 0 {
					t.Fatalf("partial line emitted prematurely: %+v", outPartial)
				}
				fh, _ = os.OpenFile(mainFile, os.O_APPEND|os.O_WRONLY, 0o644)
				_, _ = fh.WriteString(appendBytes[25:])
				fh.Close()
				outApp, _ := scanCollect(t, p, mainFile, &edgeMeta, stPartial)
				if len(outApp) != 1 || outApp[0].Text != "reappended" {
					t.Fatalf("append resume failed: %+v", outApp)
				}
				// Full rewrite (reset state=nil)
				writeJSONL(t, mainFile, []map[string]any{
					{"type": "user", "sessionId": "edge-sess", "timestamp": "2026-10-20T13:00:00Z", "message": map[string]any{"role": "user", "content": "rewritten"}},
				})
				outRW, _ := scanCollect(t, p, mainFile, &edgeMeta, nil)
				if len(outRW) != 1 || outRW[0].Text != "rewritten" {
					t.Fatalf("rewrite rescan failed: %+v", outRW)
				}

			case "kimi":
				kp := NewKimiProvider(tmp)
				// Empty session with corrupt state.json skipped; valid state.json without agents falls back to glob
				badDir := filepath.Join(tmp, "sessions", "wd_1", "session_bad")
				_ = os.MkdirAll(badDir, 0o755)
				_ = os.WriteFile(filepath.Join(badDir, "state.json"), []byte("{bad"), 0o644)

				emptyDir := filepath.Join(tmp, "sessions", "wd_1", "session_empty")
				emptyWire := filepath.Join(emptyDir, "agents", "main", "wire.jsonl")
				_ = os.MkdirAll(filepath.Dir(emptyWire), 0o755)
				_ = os.WriteFile(filepath.Join(emptyDir, "state.json"), mustJSON(t, map[string]any{"id": "session_empty", "cwd": "/w"}), 0o644)
				_ = os.WriteFile(emptyWire, []byte("{corrupt\n"), 0o644)

				edgeDir := filepath.Join(tmp, "sessions", "wd_1", "session_edge")
				wire := filepath.Join(edgeDir, "agents", "main", "wire.jsonl")
				_ = os.MkdirAll(filepath.Dir(wire), 0o755)
				_ = os.WriteFile(filepath.Join(edgeDir, "state.json"), mustJSON(t, map[string]any{"id": "session_edge", "cwd": "/w"}), 0o644)
				var buf bytes.Buffer
				buf.WriteString("{malformed json\n")
				buf.WriteString("123\n")
				buf.Write(mustJSON(t, map[string]any{"type": "context.append_message", "agentId": "main", "time": 2000, "message": map[string]any{"role": "user", "content": deepText}}))
				buf.WriteByte('\n')
				// Out-of-order earlier timestamp + empty step.end + error tool result + orphan tool result
				buf.Write(mustJSON(t, map[string]any{"type": "context.append_loop_event", "agentId": "main", "time": 1000, "event": map[string]any{"type": "step.begin", "turnId": "t1", "step": 1}}))
				buf.WriteByte('\n')
				buf.Write(mustJSON(t, map[string]any{"type": "context.append_loop_event", "agentId": "main", "time": 1000, "event": map[string]any{"type": "tool.call", "turnId": "t1", "step": 1, "toolCallId": "k-err", "name": "Bash", "args": map[string]any{"cmd": "fail"}}}))
				buf.WriteByte('\n')
				buf.Write(mustJSON(t, map[string]any{"type": "context.append_loop_event", "agentId": "main", "time": 1000, "event": map[string]any{"type": "tool.result", "toolCallId": "k-err", "result": map[string]any{"error": "cmd failed"}}}))
				buf.WriteByte('\n')
				buf.Write(mustJSON(t, map[string]any{"type": "context.append_loop_event", "agentId": "main", "time": 1000, "event": map[string]any{"type": "tool.result", "toolCallId": "orphan-id", "result": "orphan output"}}))
				buf.WriteByte('\n')
				buf.Write(mustJSON(t, map[string]any{"type": "context.append_loop_event", "agentId": "main", "time": 1000, "event": map[string]any{"type": "step.end", "turnId": "t1", "step": 1}}))
				buf.WriteByte('\n')
				// Empty step (no text/reasoning/tools) must restore lastAssistant cleanly
				buf.Write(mustJSON(t, map[string]any{"type": "context.append_loop_event", "agentId": "main", "time": 1001, "event": map[string]any{"type": "step.begin", "turnId": "t1", "step": 2}}))
				buf.WriteByte('\n')
				buf.Write(mustJSON(t, map[string]any{"type": "context.append_loop_event", "agentId": "main", "time": 1002, "event": map[string]any{"type": "step.end", "turnId": "t1", "step": 2}}))
				buf.WriteByte('\n')
				_ = os.WriteFile(wire, buf.Bytes(), 0o644)

				metas, err := kp.Discover()
				if err != nil || len(metas) != 2 {
					t.Fatalf("kimi discover: %+v %v", metas, err)
				}
				emptyMeta := findMeta(t, kp, "session_empty")
				if eOut, _ := scanCollect(t, kp, emptyWire, &emptyMeta, nil); len(eOut) != 0 {
					t.Fatalf("expected 0 messages for empty kimi session, got %+v", eOut)
				}
				edgeMeta := findMeta(t, kp, "session_edge")
				out, st := scanCollect(t, kp, wire, &edgeMeta, nil)
				if len(out) != 2 || out[0].Text != deepText || out[1].Tools[0].Output != "error: cmd failed" || len(out[1].ToolResults) != 1 {
					t.Fatalf("unexpected kimi edge out: %+v", out)
				}
				items, err := kp.IterMessages(edgeMeta, true)
				if err != nil || len(items) != 2 || items[0].Raw["type"] != "context.append_message" {
					t.Fatalf("kimi IterMessages includeRaw: %+v %v", items, err)
				}
				raw, err := kp.ReadRaw(out[0].Locator)
				if err != nil || raw["type"] != "context.append_message" {
					t.Fatalf("kimi ReadRaw: %v %v", raw, err)
				}
				if _, err := kp.ReadRaw(model.NewJSONLLocator(wire, 999)); !errors.Is(err, ErrNotFound) {
					t.Fatalf("expected ErrNotFound, got %v", err)
				}
				// Partial trailing line ignored until completed
				part := string(mustJSON(t, map[string]any{"type": "context.append_message", "agentId": "main", "time": 3000, "message": map[string]any{"role": "user", "content": "tail-done"}})) + "\n"
				fh, _ := os.OpenFile(wire, os.O_APPEND|os.O_WRONLY, 0o644)
				_, _ = fh.WriteString(part[:20])
				fh.Close()
				if pOut, stP := scanCollect(t, kp, wire, &edgeMeta, st); len(pOut) != 0 {
					t.Fatalf("partial kimi emitted: %+v", pOut)
				} else {
					fh, _ = os.OpenFile(wire, os.O_APPEND|os.O_WRONLY, 0o644)
					_, _ = fh.WriteString(part[20:])
					fh.Close()
					if fOut, _ := scanCollect(t, kp, wire, &edgeMeta, stP); len(fOut) != 1 || fOut[0].Text != "tail-done" {
						t.Fatalf("resumed kimi failed: %+v", fOut)
					}
				}

			case "dsh":
				dp := NewDSHProvider(tmp)
				emptyPath := filepath.Join(tmp, "sessions", "--w", "session-empty", "session.v4.jsonl.zstd")
				writeZstJSONL(t, emptyPath, []map[string]any{
					{"type": "session", "version": 4, "id": "empty", "cwd": "/w"},
				}, false)

				edgePath := filepath.Join(tmp, "sessions", "--w", "session-edge", "session.v4.jsonl.zstd")
				// Write compressed stream containing malformed JSON + BOM + nested tool-result with nested content + duplicate timestamps
				_ = os.MkdirAll(filepath.Dir(edgePath), 0o755)
				rawLines := []string{
					"\xef\xbb\xbf" + `{"type":"session","version":4,"id":"edge","cwd":"/w"}`,
					`{corrupt json line`,
					`{"type":"user/message","seq":1,"time":2000,"data":{"content":` + string(mustJSON(t, deepText)) + `}}`,
					`{"type":"assistant/message","seq":2,"time":1000,"data":{"message":{"role":"assistant","content":[{"type":"text","text":"reply"},{"type":"tool-call","id":"d1","name":"bash","arguments":"{not-json-args"}]}}}`,
					`{"type":"tool/result","seq":3,"time":1000,"data":{"message":{"toolCallId":"d1","isError":true,"content":[{"content":["nested-a",{"text":"nested-b"}]}]}}}`,
				}
				writeRawZst(t, edgePath, []byte(strings.Join(rawLines, "\r\n")+"\r\n"))

				metas, err := dp.Discover()
				if err != nil || len(metas) != 2 {
					t.Fatalf("dsh discover: %+v %v", metas, err)
				}
				eMeta := findMeta(t, dp, "session-empty")
				if eOut, _ := scanCollect(t, dp, emptyPath, &eMeta, nil); len(eOut) != 0 {
					t.Fatalf("dsh empty: %+v", eOut)
				}
				meta := findMeta(t, dp, "session-edge")
				out, _ := scanCollect(t, dp, edgePath, &meta, nil)
				if len(out) != 2 || out[0].Text != deepText || out[1].Tools[0].Output != "nested-a\nnested-b" || !out[1].Tools[0].IsError {
					t.Fatalf("dsh edge out: %+v", out)
				}
				raw, err := dp.ReadRaw(out[0].Locator)
				if err != nil || raw["type"] != "user/message" {
					t.Fatalf("dsh ReadRaw: %v %v", raw, err)
				}
				// Rewrite compressed file -> cache invalidates on new fingerprint
				time.Sleep(5 * time.Millisecond)
				writeZstJSONL(t, edgePath, []map[string]any{
					{"type": "session", "version": 4, "id": "edge", "cwd": "/w"},
					{"type": "user/message", "seq": 1, "time": 5000, "data": map[string]any{"content": "rewritten dsh"}},
				}, false)
				outRW, _ := scanCollect(t, dp, edgePath, &meta, nil)
				if len(outRW) != 1 || outRW[0].Text != "rewritten dsh" {
					t.Fatalf("dsh rewrite failed: %+v", outRW)
				}

			case "zcode", "opencode":
				dbPath := filepath.Join(tmp, agent+".db")
				db := initZCodeTestDB(t, dbPath, agent == "zcode", agent == "zcode")
				if agent == "zcode" {
					_, _ = db.Exec("INSERT INTO session VALUES('empty','/w','Empty',1000,1000,'root',NULL,NULL)")
					_, _ = db.Exec("INSERT INTO session VALUES('edge','/w','Edge',1000,2000,'root',NULL,NULL)")
					_, _ = db.Exec("INSERT INTO session VALUES('sub_child','/w','Sub',1500,2000,'subagent_child','edge',NULL)")
					_, _ = db.Exec(`INSERT INTO message VALUES('m_corrupt','edge','{bad json',1000)`)
					_, _ = db.Exec(`INSERT INTO message VALUES('m1','edge','{"role":"user"}',2000)`)
					_, _ = db.Exec(`INSERT INTO part VALUES('p1_bad','m1','{bad part',0,1000)`)
					_, _ = db.Exec(`INSERT INTO part VALUES('p1_ok','m1',?,1,1000)`, string(mustJSON(t, map[string]any{"type": "text", "text": deepText})))
					_, _ = db.Exec(`INSERT INTO message VALUES('m2','sub_child','{"role":"assistant"}',1500)`)
					_, _ = db.Exec(`INSERT INTO part VALUES('p2','m2','{"type":"text","text":"sub text"}',0,1500)`)
				} else {
					_, _ = db.Exec("INSERT INTO session VALUES('empty','/w','Empty',1000,1000,NULL,NULL)")
					_, _ = db.Exec("INSERT INTO session VALUES('edge','/w','Edge',1000,2000,NULL,NULL)")
					_, _ = db.Exec("INSERT INTO session VALUES('sub_child','/w','Sub',1500,2000,NULL,'edge')")
					_, _ = db.Exec(`INSERT INTO message VALUES('m_corrupt','edge','{bad json',1000)`)
					_, _ = db.Exec(`INSERT INTO message VALUES('m1','edge','{"role":"user"}',2000)`)
					_, _ = db.Exec(`INSERT INTO part VALUES('p1_bad','m1','{bad part')`)
					_, _ = db.Exec(`INSERT INTO part VALUES('p1_ok','m1',?)`, string(mustJSON(t, map[string]any{"type": "text", "text": deepText})))
					_, _ = db.Exec(`INSERT INTO message VALUES('m2','sub_child','{"role":"assistant"}',1500)`)
					_, _ = db.Exec(`INSERT INTO part VALUES('p2','m2','{"type":"text","text":"sub text"}')`)
				}
				db.Close()

				var p Provider
				if agent == "zcode" {
					p = NewZCodeProvider(dbPath, filepath.Join(tmp, "cache"))
				} else {
					p = NewOpenCodeProvider(dbPath, filepath.Join(tmp, "cache"))
				}
				metas, err := p.Discover()
				if err != nil || len(metas) != 3 {
					t.Fatalf("%s discover: %+v %v", agent, metas, err)
				}
				subMeta := findMeta(t, p, "sub_child")
				if !subMeta.Subagent || subMeta.ParentSessionID != "edge" {
					t.Fatalf("%s subagent meta: %+v", agent, subMeta)
				}
				out, st := scanCollect(t, p, dbPath, nil, nil)
				if len(out) != 2 || out[0].Text != deepText || !out[1].Subagent {
					t.Fatalf("%s edge out: %+v", agent, out)
				}
				raw, err := p.ReadRaw(out[0].Locator)
				if err != nil || raw["message"].(map[string]any)["id"] != "m1" {
					t.Fatalf("%s ReadRaw: %v %v", agent, raw, err)
				}
				// Non-existent message_id returns empty map/parts matching Python
				missingRaw, err := p.ReadRaw(model.NewSQLiteLocator(agent, dbPath, "no_such_msg"))
				if err != nil || len(missingRaw["message"].(map[string]any)) != 0 {
					t.Fatalf("%s missing ReadRaw: %v %v", agent, missingRaw, err)
				}
				// Incremental part append re-emits existing message m1!
				db, _ = sql.Open("sqlite3", dbPath)
				if agent == "zcode" {
					_, _ = db.Exec(`INSERT INTO part VALUES('p1_extra','m1','{"type":"text","text":"appended part"}',2,2500)`)
				} else {
					_, _ = db.Exec(`INSERT INTO part VALUES('p1_extra','m1','{"type":"text","text":"appended part"}')`)
				}
				db.Close()
				out2, _ := scanCollect(t, p, dbPath, nil, st)
				if len(out2) != 1 || !strings.Contains(out2[0].Text, "appended part") {
					t.Fatalf("%s incremental part update failed: %+v", agent, out2)
				}

			case "antigravity":
				ap := NewAntigravityProvider(tmp, filepath.Join(tmp, "cache"))
				emptyConv := filepath.Join(tmp, "brain", "empty-conv", ".system_generated", "logs", "transcript_full.jsonl")
				_ = os.MkdirAll(filepath.Dir(emptyConv), 0o755)
				_ = os.WriteFile(emptyConv, []byte("{corrupt\n"), 0o644)

				edgeConv := filepath.Join(tmp, "brain", "edge-conv", ".system_generated", "logs", "transcript_full.jsonl")
				_ = os.MkdirAll(filepath.Dir(edgeConv), 0o755)
				var buf bytes.Buffer
				buf.WriteString("{corrupt\n")
				buf.Write(mustJSON(t, map[string]any{"type": "USER_INPUT", "created_at": "2026-10-23T12:00:00Z", "content": deepText}))
				buf.WriteByte('\n')
				// Out-of-order timestamp + non-JSON string tool args + extra orphan GENERIC in reader mode
				buf.Write(mustJSON(t, map[string]any{
					"type": "PLANNER_RESPONSE", "created_at": "2026-10-23T11:00:00Z", "model": "gemini-test",
					"tool_calls": []any{map[string]any{"id": "c1", "name": "cmd", "args": "raw non-json args"}},
				}))
				buf.WriteByte('\n')
				buf.Write(mustJSON(t, map[string]any{"type": "GENERIC", "created_at": "2026-10-23T11:00:01Z", "content": "out1"}))
				buf.WriteByte('\n')
				_ = os.WriteFile(edgeConv, buf.Bytes(), 0o644)

				metas, err := ap.Discover()
				if err != nil || len(metas) != 2 {
					t.Fatalf("agy discover: %+v %v", metas, err)
				}
				eMeta := findMeta(t, ap, "empty-conv")
				if eOut, _ := scanCollect(t, ap, emptyConv, &eMeta, nil); len(eOut) != 0 {
					t.Fatalf("agy empty: %+v", eOut)
				}
				meta := findMeta(t, ap, "edge-conv")
				out, _ := scanCollect(t, ap, edgeConv, &meta, nil)
				if len(out) != 2 || out[0].Text != deepText || out[1].Tools[0].InputSummary != `{"input":"raw non-json args"}` {
					t.Fatalf("agy edge out: %+v", out)
				}
				raw, err := ap.ReadRaw(out[0].Locator)
				if err != nil || raw["type"] != "USER_INPUT" {
					t.Fatalf("agy ReadRaw: %v %v", raw, err)
				}
				// Rewrite file cleanly
				writeJSONL(t, edgeConv, []map[string]any{
					{"type": "USER_INPUT", "created_at": "2026-10-23T13:00:00Z", "content": "<USER_REQUEST>\nrewritten agy\n</USER_REQUEST>"},
				})
				outRW, _ := scanCollect(t, ap, edgeConv, &meta, nil)
				if len(outRW) != 1 || outRW[0].Text != "rewritten agy" {
					t.Fatalf("agy rewrite: %+v", outRW)
				}

			case "copilot":
				cp := NewCopilotProvider(tmp)
				chatDir := filepath.Join(tmp, "workspaceStorage", "ws1", "chatSessions")
				_ = os.MkdirAll(chatDir, 0o755)
				// Corrupt JSON snapshot recovers to 0 messages
				corruptSnap := filepath.Join(chatDir, "corrupt-snap.json")
				_ = os.WriteFile(corruptSnap, []byte("{broken json"), 0o644)

				// Patch stream with corrupt line, kind=3 delete, duplicate text replay dedup, inlineReference, todoList, input tool, terminal nonzero exit
				patchFile := filepath.Join(chatDir, "edge-chat.jsonl")
				var buf bytes.Buffer
				buf.WriteString("{corrupt line\n")
				buf.Write(mustJSON(t, map[string]any{
					"kind": 0,
					"v": map[string]any{
						"sessionId": "edge-chat", "creationDate": 2000, "customTitle": "To Delete",
						"requests": []any{
							map[string]any{
								"requestId": "r1", "timestamp": 2000,
								"message": map[string]any{"parts": []any{map[string]any{"text": deepText}}},
								"response": []any{
									"plain ",
									map[string]any{"kind": "inlineReference", "inlineReference": map[string]any{"name": "refName"}},
									map[string]any{"kind": "inlineReference", "inlineReference": map[string]any{"location": map[string]any{"uri": map[string]any{"path": "/a/b/loc.go"}}}},
									map[string]any{"kind": "inlineReference", "inlineReference": map[string]any{"fsPath": "/a/b/fs.go"}},
									map[string]any{"kind": "toolInvocationSerialized", "toolId": "todo", "toolCallId": "td1", "toolSpecificData": map[string]any{"kind": "todoList", "todoList": []any{map[string]any{"title": "T1"}, map[string]any{"title": "T2"}}}},
									map[string]any{"kind": "toolInvocationSerialized", "toolId": "inp", "toolCallId": "in1", "toolSpecificData": map[string]any{"kind": "input", "rawInput": map[string]any{"query": "findme"}}},
									map[string]any{"kind": "toolInvocationSerialized", "toolId": "term", "toolCallId": "tm1", "toolSpecificData": map[string]any{"kind": "terminal", "commandLine": map[string]any{"toolEdited": "exit 2"}, "terminalCommandState": map[string]any{"exitCode": 2}, "terminalCommandOutput": map[string]any{"text": "fail out\n"}}, "resultDetails": []any{"str-line", map[string]any{"path": "/x/y.go", "range": map[string]any{"startLineNumber": 42}}, map[string]any{"uri": map[string]any{"fsPath": "/z.go"}}}},
								},
							},
							map[string]any{"requestId": "r_deleted", "timestamp": 1000, "message": "delete me", "response": "bye"},
						},
					},
				}))
				buf.WriteByte('\n')
				// kind=3 deletes customTitle and request[1]
				buf.Write(mustJSON(t, map[string]any{"kind": 3, "k": []any{"customTitle"}}))
				buf.WriteByte('\n')
				buf.Write(mustJSON(t, map[string]any{"kind": 3, "k": []any{"requests", 1}}))
				buf.WriteByte('\n')
				_ = os.WriteFile(patchFile, buf.Bytes(), 0o644)

				metas, err := cp.Discover()
				if err != nil || len(metas) != 2 {
					t.Fatalf("copilot discover: %+v %v", metas, err)
				}
				cMeta := findMeta(t, cp, "corrupt-snap")
				if cOut, _ := scanCollect(t, cp, corruptSnap, &cMeta, nil); len(cOut) != 0 {
					t.Fatalf("corrupt snap should emit 0, got %+v", cOut)
				}
				pMeta := findMeta(t, cp, "edge-chat")
				out, _ := scanCollect(t, cp, patchFile, &pMeta, nil)
				if len(out) != 2 || out[0].Text != deepText || !strings.Contains(out[1].Text, "refName") || !strings.Contains(out[1].Text, "loc.go") || !strings.Contains(out[1].Text, "fs.go") {
					t.Fatalf("copilot edge out: %+v", out)
				}
				if len(out[1].Tools) != 3 || out[1].Tools[0].InputSummary != "T1; T2" || out[1].Tools[1].InputSummary != "findme" || !out[1].Tools[2].IsError || !strings.Contains(out[1].Tools[2].Output, "exit code 2") || !strings.Contains(out[1].Tools[2].Output, "/x/y.go:42") {
					t.Fatalf("copilot edge tools: %+v", out[1].Tools)
				}
				raw, err := cp.ReadRaw(out[0].Locator)
				if err != nil || raw["requestId"] != "r1" {
					t.Fatalf("copilot ReadRaw: %v %v", raw, err)
				}
				// Invalid / unknown locator errors
				if _, err := cp.ReadRaw(model.Locator{Kind: "unknown_kind", Path: patchFile}); !errors.Is(err, ErrNotFound) {
					t.Fatalf("expected ErrNotFound for unknown copilot kind, got %v", err)
				}
				if _, err := cp.ReadRaw(model.Locator{Kind: model.LocatorKindCopilotChat}); !errors.Is(err, ErrNotFound) {
					t.Fatalf("expected ErrNotFound for missing path, got %v", err)
				}
			}
		})
	}
}

func writeRawZst(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd writer: %v", err)
	}
	defer enc.Close()
	if err := os.WriteFile(path, enc.EncodeAll(raw, nil), 0o644); err != nil {
		t.Fatal(err)
	}
}

// =============================================================================
// Deep Branch Coverage: dshLRU, Base Helpers, Options, Copilot Events & Rounds
// =============================================================================

func TestDSHLRUEvictionAndRefresh(t *testing.T) {
	lru := newDshLRU(20)
	fp1 := dshFingerprint{size: 10, mtimeNS: 1}
	fp2 := dshFingerprint{size: 10, mtimeNS: 2}
	lru.put("a", fp1, [][]byte{[]byte("0123456789")})
	lru.put("b", fp1, [][]byte{[]byte("0123456789")})
	// Access "a" so "b" becomes LRU
	if lines, ok := lru.get("a", fp1); !ok || len(lines) != 1 {
		t.Fatal("expected hit for a")
	}
	// Insert "c" (10 bytes) -> total 30 > 20 -> evicts "b"
	lru.put("c", fp1, [][]byte{[]byte("0123456789")})
	if _, ok := lru.get("b", fp1); ok {
		t.Fatal("expected b to be evicted")
	}
	// Update "a" with new fingerprint
	lru.put("a", fp2, [][]byte{[]byte("12345")})
	if _, ok := lru.get("a", fp1); ok {
		t.Fatal("stale fingerprint should miss")
	}
	if lines, ok := lru.get("a", fp2); !ok || string(lines[0]) != "12345" {
		t.Fatal("updated fingerprint should hit")
	}
}

func TestBaseAndOptionsEdgeBranches(t *testing.T) {
	// unquotePercent with malformed percent sequence triggers byte-by-byte fallback
	if got := unquotePercent("a%20b%ZZc%23"); got != "a b%ZZc#" {
		t.Fatalf("unquotePercent fallback = %q", got)
	}
	// ParseUsageDict non-dict with positive cost, OpenAI providerType, json.Number, invalid cost
	uCostOnly := ParseUsageDict("not-a-map", floatPtr(0.25), nil)
	if uCostOnly == nil || uCostOnly.CostUSD == nil || *uCostOnly.CostUSD != 0.25 {
		t.Fatalf("cost-only ParseUsageDict = %+v", uCostOnly)
	}
	if ParseUsageDict(nil, nil, nil) != nil {
		t.Fatal("nil usage & nil cost must return nil")
	}
	uOAI := ParseUsageDict(map[string]any{
		"providerType": "openai",
		"inputTokens":  json.Number("1000"),
		"cachedTokens": int64(400),
		"outputTokens": 50,
		"cost":         json.Number("0.02"),
	}, nil, nil)
	if uOAI == nil || uOAI.FreshInputTokens != 600 || uOAI.CacheReadTokens != 400 || *uOAI.CostUSD != 0.02 {
		t.Fatalf("OpenAI providerType ParseUsageDict = %+v", uOAI)
	}
	if _, ok := asPosInt(math.NaN()); ok {
		t.Fatal("NaN must not be positive int")
	}
	if _, ok := asPosFloat(math.Inf(1)); ok {
		t.Fatal("Inf must not be positive float")
	}
	if !isTruthy(int(1)) || !isTruthy(int64(2)) || !isTruthy(float64(3)) || !isTruthy(json.Number("4")) || !isTruthy([]any{1}) || !isTruthy(struct{}{}) || isTruthy(false) || isTruthy("") {
		t.Fatal("isTruthy branches failed")
	}
	if !asBool(1) || !asBool(int64(1)) || !asBool(1.5) || !asBool("x") || !asBool(struct{}{}) || asBool(nil) {
		t.Fatal("asBool branches failed")
	}
	if stateInt64(map[string]any{"a": int(1), "b": int64(2), "c": float64(3), "d": json.Number("4"), "e": "5", "f": true}, "a") != 1 ||
		stateInt64(map[string]any{"b": int64(2)}, "b") != 2 ||
		stateInt64(map[string]any{"c": float64(3)}, "c") != 3 ||
		stateInt64(map[string]any{"d": json.Number("4")}, "d") != 4 ||
		stateInt64(map[string]any{"e": "5"}, "e") != 5 ||
		stateInt64(map[string]any{"f": true}, "f") != 0 {
		t.Fatal("stateInt64 branches failed")
	}
	if formatScalar(nil) != "" || formatScalar(1.25) != "1.25" || formatScalar(int(7)) != "7" || formatScalar(int64(8)) != "8" || formatScalar(json.Number("9")) != "9" || formatScalar(true) != "true" {
		t.Fatal("formatScalar branches failed")
	}
	if ParseISOMS(int64(1234)) != 1234 || ParseISOMS(float64(1234)) != 1234 || ParseISOMS(json.Number("1234")) != 1234 || ParseISOMS(math.NaN()) != 0 {
		t.Fatal("ParseISOMS numeric branches failed")
	}
	if expandTilde("", "/h") != "" || expandTilde("~", "/h") != "/h" || expandTilde("~/sub", "/h") != filepath.Join("/h", "sub") || expandTilde(`~\sub`, "/h") != filepath.Join("/h", "sub") {
		t.Fatal("expandTilde branches failed")
	}
	if sameResolvedPath("", "/a") {
		t.Fatal("sameResolvedPath empty should be false")
	}
}

func TestCopilotEventsAndToolCallRoundsAdvancedBranches(t *testing.T) {
	tmp := t.TempDir()

	// 1. Copilot CLI events: session.resume, session.model_change, reasoningBlocks,
	//    out-of-order assistant.usage before assistant.message, anthropic providerType,
	//    unmatched pending usage flushed to fallback, tool error object.
	evPath := filepath.Join(tmp, "session-state", "adv-events", "events.jsonl")
	writeJSONL(t, evPath, []map[string]any{
		{"type": "session.resume", "timestamp": "2026-11-01T10:00:00Z", "data": map[string]any{"selectedModel": "m-resume", "context": map[string]any{"cwd": "/work/ev"}}},
		{"type": "session.model_change", "timestamp": "2026-11-01T10:00:01Z", "data": map[string]any{"newModel": "m-changed"}},
		// Usage arrives BEFORE assistant.message with apiCallId="api_early"
		{"type": "assistant.usage", "timestamp": "2026-11-01T10:00:02Z", "data": map[string]any{
			"apiCallId": "api_early",
			"usage":     map[string]any{"providerType": "anthropic", "inputTokens": 1000, "cacheReadTokens": 2000, "outputTokens": 100},
		}},
		// Unmatched apiCallId queued -> flushed at end to lastAssistant
		{"type": "assistant.usage", "timestamp": "2026-11-01T10:00:02Z", "data": map[string]any{
			"apiCallId": "api_orphan",
			"usage":     map[string]any{"providerType": "anthropic", "inputTokens": 50, "outputTokens": 10},
		}},
		{"type": "assistant.message", "timestamp": "2026-11-01T10:00:03Z", "data": map[string]any{
			"apiCallId": "api_early",
			"content":   "hello with reasoning blocks",
			"reasoningBlocks": map[string]any{
				"blocks": []any{map[string]any{"summary": []any{map[string]any{"text": "RB1"}, map[string]any{"text": "RB2"}}}},
			},
			"toolRequests": []any{map[string]any{"toolCallId": "tc_err", "name": "bash", "arguments": map[string]any{"cmd": "fail"}}},
		}},
		{"type": "tool.execution_complete", "timestamp": "2026-11-01T10:00:04Z", "data": map[string]any{
			"toolCallId": "tc_err", "success": false, "error": map[string]any{"message": "permission denied"},
		}},
		// Usage with no apiCallId attaches to lastAssistant
		{"type": "session.usage_record", "timestamp": "2026-11-01T10:00:05Z", "data": map[string]any{
			"providerType": "anthropic", "inputTokens": 20, "outputTokens": 5,
		}},
	})

	cp := NewCopilotProvider(tmp)
	meta := findMeta(t, cp, "adv-events")
	items, err := cp.IterMessages(meta, true)
	if err != nil || len(items) != 1 {
		t.Fatalf("IterMessages adv-events: %+v %v", items, err)
	}
	rec := items[0].Record
	if rec.Model != "m-changed" || rec.Reasoning != "RB1\nRB2" || rec.Cwd != "/work/ev" {
		t.Fatalf("unexpected adv-events rec: %+v", rec)
	}
	if rec.Tools[0].Output != "error: permission denied" || !rec.Tools[0].IsError {
		t.Fatalf("unexpected tool error: %+v", rec.Tools[0])
	}
	// Total anthropic usage: early (3000 in, 100 out) + no-id (20 in, 5 out) + orphan flush (50 in, 10 out) = 3070 in, 115 out
	if rec.Usage == nil || rec.Usage.InputTokens != 3070 || rec.Usage.OutputTokens != 115 {
		t.Fatalf("unexpected accumulated usage: %+v", rec.Usage)
	}

	// 2. attachToolCallResults unequal-count compatibility cursor pass
	tools := []model.ToolCall{
		{Name: "copilot_findFiles", CallID: "ui-1"},
		{Name: "copilot_findTextInFiles", CallID: "ui-2"},
	}
	md := map[string]any{
		"toolCallRounds": []any{
			map[string]any{
				"toolCalls": []any{
					map[string]any{"id": "llm-0", "name": "unrelated_tool"},
					map[string]any{"id": "llm-1", "name": "file_search"},
					map[string]any{"id": "llm-2", "name": "grep_search"},
				},
			},
		},
		"toolCallResults": map[string]any{
			"llm-0": "ignored",
			"llm-1": "found files",
			"llm-2": "found matches",
		},
	}
	attachToolCallResults(tools, md, false)
	if tools[0].Output != "found files" || tools[1].Output != "found matches" {
		t.Fatalf("compatibility cursor matching failed: %+v", tools)
	}

	// 3. Antigravity dual-root metadata merge (both newer-wins and older-wins backfill)
	agyHome := filepath.Join(tmp, "agy-home")
	cliRoot := filepath.Join(agyHome, ".gemini", "antigravity-cli")
	deskRoot := filepath.Join(agyHome, ".gemini", "antigravity")
	cid := "merge-conv"
	for _, r := range []string{cliRoot, deskRoot} {
		tr := filepath.Join(r, "brain", cid, ".system_generated", "logs", "transcript_full.jsonl")
		writeJSONL(t, tr, []map[string]any{{"type": "USER_INPUT", "created_at": "2026-10-23T09:00:00Z", "content": "hi"}})
		_ = os.MkdirAll(filepath.Join(r, "conversations"), 0o755)
		_ = os.WriteFile(filepath.Join(r, "conversations", cid+".db"), nil, 0o644)
	}
	// Put metadata only on desktop root and make desktop newer
	sdb, _ := sql.Open("sqlite3", filepath.Join(deskRoot, "conversation_summaries.db"))
	_, _ = sdb.Exec("CREATE TABLE conversation_summaries (conversation_id TEXT, title TEXT, workspace_uris TEXT, parent_conversation_id TEXT)")
	_, _ = sdb.Exec("INSERT INTO conversation_summaries VALUES(?,?,?,?)", cid, "Desktop Title", `["file:///desk/proj"]`, "parent-1")
	sdb.Close()
	cliTr := filepath.Join(cliRoot, "brain", cid, ".system_generated", "logs", "transcript_full.jsonl")
	deskTr := filepath.Join(deskRoot, "brain", cid, ".system_generated", "logs", "transcript_full.jsonl")
	now := time.Now()
	_ = os.Chtimes(cliTr, now.Add(-10*time.Second), now.Add(-10*time.Second))
	_ = os.Chtimes(deskTr, now, now)

	agyEnv := map[string]string{"SESSIONDEX_FAKE_HOME": agyHome}
	agyOpts := Options{EnvLookup: func(k string) (string, bool) { v, ok := agyEnv[k]; return v, ok }}
	ap := NewAntigravityProvider("", "", agyOpts)
	aMetas, err := ap.Discover()
	if err != nil || len(aMetas) != 1 || aMetas[0].Title != "Desktop Title" || aMetas[0].Cwd != "/desk/proj" || !aMetas[0].Subagent || aMetas[0].ParentSessionID != "parent-1" {
		t.Fatalf("dual-root newer-wins merge: %+v %v", aMetas, err)
	}
	// Flip mtimes so CLI is newer (has no metadata) -> must backfill from older desktop root!
	_ = os.Chtimes(cliTr, now.Add(10*time.Second), now.Add(10*time.Second))
	aMetas2, err := ap.Discover()
	if err != nil || len(aMetas2) != 1 || aMetas2[0].FilePath != cliTr || aMetas2[0].Title != "Desktop Title" || aMetas2[0].Cwd != "/desk/proj" || !aMetas2[0].Subagent {
		t.Fatalf("dual-root backfill merge: %+v %v", aMetas2, err)
	}
}
