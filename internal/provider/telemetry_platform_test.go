package provider

import (
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/model"
)

// =============================================================================
// Telemetry Tests (from tests/test_telemetry.py)
// =============================================================================

func TestClaudeUsageDedupAndInlineSubagentTelemetry(t *testing.T) {
	tmp := t.TempDir()
	sid := "aaaaaaaa-1111-4222-8333-000000000001"
	mainPath := filepath.Join(tmp, "projects", "-work-demo", sid+".jsonl")
	subPath := filepath.Join(tmp, "projects", "-work-demo", sid, "subagents", "agent-sub99.jsonl")

	usage1 := map[string]any{
		"input_tokens": 2000, "cache_creation_input_tokens": 3000, "cache_read_input_tokens": 45000,
		"output_tokens": 300, "output_tokens_details": map[string]any{"thinking_tokens": 80},
	}
	usage2 := map[string]any{
		"input_tokens": 60000, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 2000,
		"output_tokens": 500,
	}

	writeJSONL(t, mainPath, []map[string]any{
		{"type": "user", "uuid": "u1", "sessionId": sid, "cwd": "/work/demo", "timestamp": "2026-11-01T10:00:00Z", "message": map[string]any{"role": "user", "content": "Analyze cache performance"}},
		{"type": "assistant", "uuid": "a1a", "sessionId": sid, "cwd": "/work/demo", "timestamp": "2026-11-01T10:00:01Z", "costUSD": 0.015, "message": map[string]any{"id": "msg_api_1", "role": "assistant", "model": "claude-sonnet-4", "content": []any{map[string]any{"type": "thinking", "thinking": "checking"}}, "usage": usage1}},
		{"type": "assistant", "uuid": "a1b", "sessionId": sid, "cwd": "/work/demo", "timestamp": "2026-11-01T10:00:02Z", "costUSD": 0.015, "message": map[string]any{"id": "msg_api_1", "role": "assistant", "model": "claude-sonnet-4", "content": []any{map[string]any{"type": "text", "text": "Checking files"}}, "usage": usage1}},
		{"type": "assistant", "uuid": "a1c", "sessionId": sid, "cwd": "/work/demo", "timestamp": "2026-11-01T10:00:03Z", "costUSD": 0.015, "message": map[string]any{"id": "msg_api_1", "role": "assistant", "model": "claude-sonnet-4", "content": []any{map[string]any{"type": "tool_use", "id": "t1", "name": "Read", "input": map[string]any{"file_path": "a.py"}}}, "usage": usage1}},
		{"type": "user", "uuid": "u2", "sessionId": sid, "cwd": "/work/demo", "timestamp": "2026-11-01T10:05:00Z", "message": map[string]any{"role": "user", "content": "Continue after TTL"}},
		{"type": "assistant", "uuid": "a2", "sessionId": sid, "cwd": "/work/demo", "timestamp": "2026-11-01T10:05:05Z", "costUSD": 0.21, "message": map[string]any{"id": "msg_api_2", "role": "assistant", "model": "claude-sonnet-4", "content": []any{map[string]any{"type": "text", "text": "Rebuilding context"}}, "usage": usage2}},
	})
	writeJSONL(t, subPath, []map[string]any{
		{"type": "assistant", "uuid": "s1", "sessionId": sid, "agentId": "sub99", "isSidechain": true, "cwd": "/work/demo", "timestamp": "2026-11-01T10:02:00Z", "costUSD": 0.025, "message": map[string]any{"id": "msg_sub_1", "role": "assistant", "model": "claude-haiku-4", "content": []any{map[string]any{"type": "text", "text": "Subagent summary"}}, "usage": map[string]any{"input_tokens": 25000, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0, "output_tokens": 200}}},
	})

	cp := NewClaudeProvider(tmp)
	metas, err := cp.Discover()
	if err != nil || len(metas) != 1 {
		t.Fatalf("discover: %+v %v", metas, err)
	}
	meta := metas[0]
	var tot, mainTot, subTot model.UsageStats
	for _, src := range meta.Sources {
		recs, _ := scanCollect(t, cp, src, &meta, nil)
		for _, r := range recs {
			tot.Add(r.Usage)
			if r.Subagent {
				if r.SubagentID != "sub99" {
					t.Fatalf("expected sub99, got %q", r.SubagentID)
				}
				subTot.Add(r.Usage)
			} else {
				mainTot.Add(r.Usage)
			}
		}
	}
	if tot.InputTokens != 137000 || tot.FreshInputTokens != 90000 || tot.CacheReadTokens != 47000 ||
		tot.CacheWriteTokens != 3000 || tot.OutputTokens != 1000 || tot.ReasoningTokens != 80 ||
		tot.CostUSD == nil || math.Abs(*tot.CostUSD-0.25) > 1e-6 {
		t.Fatalf("unexpected total telemetry: %+v", tot)
	}
	if mainTot.InputTokens != 112000 || subTot.InputTokens != 25000 {
		t.Fatalf("unexpected split: main=%+v sub=%+v", mainTot, subTot)
	}
	// Verify large cache miss detection matches Python test_telemetry.py expectations:
	// Turn 1: 50k in, 5k fresh, 45k cache_read (90% hit) -> NOT a miss.
	// Turn 2: 62k in, 60k fresh, 2k cache_read (3.2% hit) -> large cache miss!
	// Subagent: 25k in, 25k fresh, 0 cache_read -> large cache miss!
	if model.IsLargeCacheMiss(50000, 5000, 45000, 20000) {
		t.Fatal("turn 1 warm cache must not be flagged as miss")
	}
	if !model.IsLargeCacheMiss(62000, 60000, 2000, 20000) || !model.IsLargeCacheMiss(25000, 25000, 0, 20000) {
		t.Fatal("turn 2 and subagent must be flagged as large cache misses")
	}
}

func TestOpenCodeStepFinishCopilotEventsAndDSHUsage(t *testing.T) {
	tmp := t.TempDir()

	// 1. OpenCode step-finish + parent/child sessions.
	ocDB := filepath.Join(tmp, "opencode", "opencode.db")
	_ = os.MkdirAll(filepath.Dir(ocDB), 0o755)
	db, err := sql.Open("sqlite3", ocDB)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`
		CREATE TABLE session(id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER, parent_id TEXT);
		CREATE TABLE message(id TEXT PRIMARY KEY, session_id TEXT, data TEXT, time_created INTEGER);
		CREATE TABLE part(id INTEGER PRIMARY KEY AUTOINCREMENT, message_id TEXT, data TEXT);
	`)
	_, _ = db.Exec("INSERT INTO session VALUES('ses_main','/work/oc','OC Main',1000,5000,NULL)")
	_, _ = db.Exec("INSERT INTO session VALUES('ses_child','/work/oc','OC Sub',2000,4000,'ses_main')")
	_, _ = db.Exec("INSERT INTO message VALUES('m1','ses_main',?,1100)", string(mustJSON(t, map[string]any{"role": "assistant", "modelID": "glm-5", "cost": 0, "tokens": map[string]any{"input": 0, "output": 0}})))
	_, _ = db.Exec("INSERT INTO part(message_id,data) VALUES('m1',?)", string(mustJSON(t, map[string]any{"type": "text", "text": "OpenCode main reply"})))
	_, _ = db.Exec("INSERT INTO part(message_id,data) VALUES('m1',?)", string(mustJSON(t, map[string]any{"type": "step-finish", "reason": "stop", "cost": 0.12, "tokens": map[string]any{"total": 252327, "input": 250384, "output": 28, "reasoning": 123, "cache": map[string]any{"read": 1792, "write": 0}}})))
	_, _ = db.Exec("INSERT INTO message VALUES('m2','ses_child',?,2100)", string(mustJSON(t, map[string]any{"role": "assistant", "modelID": "glm-5-mini", "cost": 0.03, "tokens": map[string]any{"input": 1000, "output": 200, "cache": map[string]any{"read": 9000, "write": 0}}})))
	_, _ = db.Exec("INSERT INTO part(message_id,data) VALUES('m2',?)", string(mustJSON(t, map[string]any{"type": "text", "text": "OpenCode child reply"})))
	db.Close()

	op := NewOpenCodeProvider(ocDB, filepath.Join(tmp, "cache"))
	ocRecs, _ := scanCollect(t, op, ocDB, nil, nil)
	bySession := map[string]model.MessageRecord{}
	for _, r := range ocRecs {
		bySession[r.SessionID] = r
	}
	uMain := bySession["ses_main"].Usage
	if uMain == nil || uMain.InputTokens != 252176 || uMain.FreshInputTokens != 250384 || uMain.CacheReadTokens != 1792 || uMain.OutputTokens != 151 || uMain.CostUSD == nil || math.Abs(*uMain.CostUSD-0.12) > 1e-6 {
		t.Fatalf("unexpected oc main usage: %+v", uMain)
	}
	uChild := bySession["ses_child"].Usage
	if uChild == nil || uChild.InputTokens != 10000 || uChild.CostUSD == nil || math.Abs(*uChild.CostUSD-0.03) > 1e-6 {
		t.Fatalf("unexpected oc child usage: %+v", uChild)
	}

	// 2. Copilot CLI events with session.usage_record (OpenAI-style).
	evPath := filepath.Join(tmp, "copilot", "session-state", "cop-1", "events.jsonl")
	writeJSONL(t, evPath, []map[string]any{
		{"type": "session.start", "timestamp": "2026-11-01T09:00:00Z", "data": map[string]any{"sessionId": "cop-1", "context": map[string]any{"cwd": "/work/cop"}}},
		{"type": "user.message", "timestamp": "2026-11-01T09:00:01Z", "data": map[string]any{"content": "Check copilot usage"}},
		{"type": "assistant.message", "timestamp": "2026-11-01T09:00:02Z", "data": map[string]any{"content": "Checked", "model": "gpt-5", "apiCallId": "call_1"}},
		{"type": "session.usage_record", "timestamp": "2026-11-01T09:00:03Z", "data": map[string]any{"usage": map[string]any{
			"providerType": "openai", "apiCallId": "call_1",
			"inputTokens": 40000, "cacheReadTokens": 10000, "cacheWriteTokens": 0,
			"outputTokens": 400, "reasoningTokens": 100, "cost": 0.08,
		}}},
	})
	cp := NewCopilotProvider(filepath.Join(tmp, "copilot"))
	cpMeta := findMeta(t, cp, "cop-1")
	cpRecs, _ := scanCollect(t, cp, evPath, &cpMeta, nil)
	uCop := cpRecs[1].Usage
	if uCop == nil || uCop.InputTokens != 40000 || uCop.FreshInputTokens != 30000 || uCop.CacheReadTokens != 10000 || uCop.OutputTokens != 400 || uCop.CostUSD == nil || math.Abs(*uCop.CostUSD-0.08) > 1e-6 {
		t.Fatalf("unexpected copilot usage: %+v", uCop)
	}

	// 3. dsh DeepSeek prompt_cache_hit_tokens / prompt_cache_miss_tokens.
	dshFile := filepath.Join(tmp, "dsh", "sessions", "--work-dsh", "session-d1", "session.v4.jsonl.zstd")
	writeZstJSONL(t, dshFile, []map[string]any{
		{"type": "session", "version": 4, "id": "d1", "createdAt": fixtureT0, "cwd": "/work/dsh", "origin": "main"},
		{"type": "assistant/message", "seq": 1, "time": fixtureT0 + 1000, "data": map[string]any{
			"usage":   map[string]any{"prompt_cache_hit_tokens": 30000, "prompt_cache_miss_tokens": 2000, "completion_tokens": 350, "cost_usd": 0.01},
			"message": map[string]any{"role": "assistant", "source": map[string]any{"model": "deepseek-v4"}, "content": []any{map[string]any{"type": "text", "text": "dsh answer"}}},
		}},
	}, false)
	dp := NewDSHProvider(filepath.Join(tmp, "dsh"))
	dMeta := findMeta(t, dp, "session-d1")
	dRecs, _ := scanCollect(t, dp, dshFile, &dMeta, nil)
	uDSH := dRecs[0].Usage
	if uDSH == nil || uDSH.InputTokens != 32000 || uDSH.FreshInputTokens != 2000 || uDSH.CacheReadTokens != 30000 {
		t.Fatalf("unexpected dsh usage: %+v", uDSH)
	}
}

// =============================================================================
// macOS & Platform Compatibility Tests (from tests/test_macos.py)
// =============================================================================

func TestMacOSPlatformPathsEnvPrecedenceAndIsolation(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")

	// Default cache dir on darwin & XDG_CACHE_HOME.
	env := map[string]string{}
	opts := Options{HomeDir: home, Platform: "darwin", EnvLookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok }}
	if got := DefaultCacheDir(opts); got != filepath.Join(home, ".cache", "sessiondex") {
		t.Fatalf("darwin default cache = %q", got)
	}
	env["XDG_CACHE_HOME"] = filepath.Join(tmp, "xdg-cache")
	if got := DefaultCacheDir(opts); got != filepath.Join(tmp, "xdg-cache", "sessiondex") {
		t.Fatalf("darwin xdg cache = %q", got)
	}
	env["XDG_CACHE_HOME"] = ""
	if got := DefaultCacheDir(opts); got != filepath.Join(home, ".cache", "sessiondex") {
		t.Fatalf("empty XDG_CACHE_HOME = %q", got)
	}

	// CLAUDE_CONFIG_DIR / XDG_DATA_HOME / OPENCODE_DB / SESSIONDEX_* precedence.
	claudeCfg := filepath.Join(tmp, "claude-work")
	xdgData := filepath.Join(tmp, "xdg-data")
	env["CLAUDE_CONFIG_DIR"] = claudeCfg
	env["XDG_DATA_HOME"] = xdgData
	paths := DefaultProviderPaths(opts)
	if paths["claude"] != claudeCfg || paths["opencode"] != filepath.Join(xdgData, "opencode", "opencode.db") {
		t.Fatalf("native env paths = %+v", paths)
	}
	nativeOC := filepath.Join(tmp, "native-opencode.db")
	env["OPENCODE_DB"] = nativeOC
	if DefaultProviderPaths(opts)["opencode"] != nativeOC {
		t.Fatalf("OPENCODE_DB override failed")
	}
	explicitClaude := filepath.Join(tmp, "explicit-claude")
	explicitOC := filepath.Join(tmp, "explicit-opencode.db")
	env["SESSIONDEX_CLAUDE_DIR"] = explicitClaude
	env["SESSIONDEX_OPENCODE_DB"] = explicitOC
	paths = DefaultProviderPaths(opts)
	if paths["claude"] != explicitClaude || paths["opencode"] != explicitOC {
		t.Fatalf("SESSIONDEX_* override failed: %+v", paths)
	}

	// SESSIONDEX_FAKE_HOME isolates from host CLAUDE_CONFIG_DIR and XDG_DATA_HOME.
	fakeHome := filepath.Join(tmp, "fake-home")
	delete(env, "SESSIONDEX_CLAUDE_DIR")
	delete(env, "SESSIONDEX_OPENCODE_DB")
	delete(env, "OPENCODE_DB")
	env["SESSIONDEX_FAKE_HOME"] = fakeHome
	optsFake := Options{Platform: "darwin", EnvLookup: opts.EnvLookup}
	isolated := DefaultProviderPaths(optsFake)
	if isolated["claude"] != filepath.Join(fakeHome, ".claude") || isolated["opencode"] != filepath.Join(fakeHome, ".local", "share", "opencode", "opencode.db") {
		t.Fatalf("SESSIONDEX_FAKE_HOME isolation failed: %+v", isolated)
	}
}

func TestMacOSVSCodeEmptyWindowProfilesAndClaudeNestedSubagents(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "fake-home")
	appSupport := filepath.Join(fakeHome, "Library", "Application Support")

	ewChat := filepath.Join(appSupport, "Code", "User", "globalStorage", "emptyWindowChatSessions", "ew-session-1.json")
	_ = os.MkdirAll(filepath.Dir(ewChat), 0o755)
	_ = os.WriteFile(ewChat, mustJSON(t, map[string]any{
		"version": 3, "sessionId": "ew-session-1", "creationDate": 1000, "customTitle": "Empty Window Chat",
		"requests": []any{map[string]any{"requestId": "r1", "timestamp": 1000, "modelId": "copilot/gpt-5", "message": map[string]any{"text": "MACEMPTYWINDOWMARKER"}, "response": []any{map[string]any{"value": "reply"}}}},
	}), 0o644)

	profChat := filepath.Join(appSupport, "Code", "User", "profiles", "work-profile", "globalStorage", "emptyWindowChatSessions", "prof-session-1.json")
	_ = os.MkdirAll(filepath.Dir(profChat), 0o755)
	_ = os.WriteFile(profChat, mustJSON(t, map[string]any{
		"version": 3, "sessionId": "prof-session-1", "creationDate": 2000, "customTitle": "Profile Chat",
		"requests": []any{map[string]any{"requestId": "r1", "timestamp": 2000, "message": map[string]any{"text": "MACPROFILEMARKER"}, "response": []any{map[string]any{"value": "reply"}}}},
	}), 0o644)

	insWS := filepath.Join(appSupport, "Code - Insiders", "User", "workspaceStorage", "ws1")
	insChat := filepath.Join(insWS, "chatSessions", "ins-session-1.jsonl")
	writeJSONL(t, insChat, []map[string]any{
		{"kind": 0, "v": map[string]any{
			"version": 3, "sessionId": "ins-session-1", "creationDate": 3000, "customTitle": "Insiders macOS Chat",
			"requests": []any{map[string]any{"requestId": "r1", "timestamp": 3000, "message": map[string]any{"text": "MACINSIDERSMARKER"}, "response": []any{map[string]any{"value": "reply"}}}},
		}},
	})
	_ = os.WriteFile(filepath.Join(insWS, "workspace.json"), []byte(`{"folder":"file:///Users/alice/My%20Project"}`), 0o644)

	env := map[string]string{"SESSIONDEX_FAKE_HOME": fakeHome}
	opts := Options{EnvLookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok }}
	provs := BuildProviders(opts, "copilot")
	metas, err := provs["copilot"].Discover()
	if err != nil || len(metas) != 3 {
		t.Fatalf("macOS copilot discover: %+v %v", metas, err)
	}
	byID := map[string]model.SessionMeta{}
	for _, m := range metas {
		byID[m.SessionID] = m
	}
	if byID["ew-session-1"].Cwd != "" || byID["ew-session-1"].Title != "Empty Window Chat" ||
		byID["prof-session-1"].Cwd != "" || byID["ins-session-1"].Cwd != "/Users/alice/My Project" {
		t.Fatalf("unexpected macOS copilot metas: %+v", byID)
	}

	// Pointing directly at Code/User finds both emptyWindow + profiles.
	userProvs := NewCopilotProvider(filepath.Join(appSupport, "Code", "User"))
	uMetas, _ := userProvs.Discover()
	if len(uMetas) != 2 {
		t.Fatalf("Code/User direct discover = %d, want 2", len(uMetas))
	}

	// Code - Exploration is included in macOS VS Code User dirs.
	wantExploration := filepath.Join(appSupport, "Code - Exploration", "User")
	foundExp := false
	for _, d := range VSCodeUserDirs(fakeHome, opts.EnvLookup) {
		if d == wantExploration {
			foundExp = true
		}
	}
	if !foundExp {
		t.Fatalf("expected %q in VSCodeUserDirs", wantExploration)
	}

	// Python parity: test_macos.py::test_copilot_has_storage_when_only_empty_window_exists
	ewOnlyHome := filepath.Join(tmp, "ew-only-home")
	_ = os.MkdirAll(filepath.Join(ewOnlyHome, "Library", "Application Support", "Code", "User", "globalStorage", "emptyWindowChatSessions"), 0o755)
	ewEnv := map[string]string{"SESSIONDEX_FAKE_HOME": ewOnlyHome}
	ewOpts := Options{EnvLookup: func(k string) (string, bool) { v, ok := ewEnv[k]; return v, ok }}
	if _, ok := BuildProviders(ewOpts, "copilot")["copilot"]; !ok {
		t.Fatal("expected copilot HasStorage=true when only emptyWindowChatSessions exists")
	}

	// Claude nested workflow subagents + title precedence + ancestor dir named "subagents".
	claudeRoot := filepath.Join(tmp, "claude")
	sid := "aaaaaaaa-1111-4222-8333-000000000001"
	proj := filepath.Join(claudeRoot, "projects", "-Users-alice-demo")
	main := filepath.Join(proj, sid+".jsonl")
	flatSub := filepath.Join(proj, sid, "subagents", "agent-flat.jsonl")
	nestedSub := filepath.Join(proj, sid, "subagents", "workflows", "wf_abc123", "agent-nested.jsonl")

	writeJSONL(t, main, []map[string]any{
		{"type": "user", "sessionId": sid, "timestamp": "2026-10-20T10:00:00Z", "cwd": "/Users/alice/demo", "message": map[string]any{"role": "user", "content": "main prompt"}},
		{"type": "ai-title", "sessionId": sid, "aiTitle": "Auto AI Title"},
		{"type": "custom-title", "sessionId": sid, "customTitle": "Pinned Custom Title"},
		{"type": "ai-title", "sessionId": sid, "aiTitle": "Later AI Title"},
	})
	writeJSONL(t, flatSub, []map[string]any{
		{"type": "assistant", "sessionId": sid, "isSidechain": true, "timestamp": "2026-10-20T10:01:00Z", "cwd": "/Users/alice/demo", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "FLATSUBMARKER"}}}},
	})
	writeJSONL(t, nestedSub, []map[string]any{
		{"type": "assistant", "sessionId": sid, "isSidechain": true, "timestamp": "2026-10-20T10:02:00Z", "cwd": "/Users/alice/demo", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "NESTEDSUBMARKER"}}}},
	})

	cp := NewClaudeProvider(claudeRoot)
	cMetas, err := cp.Discover()
	if err != nil || len(cMetas) != 1 || len(cMetas[0].Sources) != 3 {
		t.Fatalf("claude nested discover: %+v %v", cMetas, err)
	}
	cm := cMetas[0]
	_, st := scanCollect(t, cp, main, &cm, nil)
	if cm.Title != "Pinned Custom Title" || !stateBool(st, "has_custom_title") {
		t.Fatalf("title/state mismatch: title=%q st=%+v", cm.Title, st)
	}
	// Appended ai-title must NOT overwrite custom-title.
	appendJSONL(t, main, []map[string]any{{"type": "ai-title", "sessionId": sid, "aiTitle": "Appended AI Title"}})
	_, _ = scanCollect(t, cp, main, &cm, st)
	if cm.Title != "Pinned Custom Title" {
		t.Fatalf("custom-title overwritten on incremental append: %q", cm.Title)
	}

	// Ancestor directory literally named "subagents" stays non-subagent.
	trickyRoot := filepath.Join(tmp, "subagents", "claude-root")
	trickySID := "bbbbbbbb-1111-4222-8333-000000000003"
	trickyMain := filepath.Join(trickyRoot, "projects", "-Users-alice-demo", trickySID+".jsonl")
	writeJSONL(t, trickyMain, []map[string]any{
		{"type": "user", "sessionId": trickySID, "timestamp": "2026-10-20T12:00:00Z", "cwd": "/Users/alice/demo", "message": map[string]any{"role": "user", "content": "NOTSUBAGENTMARKER"}},
	})
	trickyP := NewClaudeProvider(trickyRoot)
	tMetas, _ := trickyP.Discover()
	tOut, _ := scanCollect(t, trickyP, trickyMain, &tMetas[0], nil)
	if len(tOut) != 1 || tOut[0].Subagent || tOut[0].SessionID != trickySID {
		t.Fatalf("ancestor subagents dir misclassified: %+v", tOut)
	}

	// Session with only ai-title uses it (Python test_macos.py parity).
	sid2 := "aaaaaaaa-1111-4222-8333-000000000002"
	aiOnlyPath := filepath.Join(proj, sid2+".jsonl")
	writeJSONL(t, aiOnlyPath, []map[string]any{
		{"type": "user", "sessionId": sid2, "timestamp": "2026-10-20T11:00:00Z", "cwd": "/Users/alice/demo", "message": map[string]any{"role": "user", "content": "second prompt"}},
		{"type": "ai-title", "sessionId": sid2, "aiTitle": "Only AI Title"},
	})
	aiMeta := findMeta(t, cp, sid2)
	_, _ = scanCollect(t, cp, aiOnlyPath, &aiMeta, nil)
	if aiMeta.Title != "Only AI Title" {
		t.Fatalf("ai-only title = %q, want Only AI Title", aiMeta.Title)
	}
}

func TestMacOSKimiWorkDirCopilotSummaryNFDCWDAndWALSnapshot(t *testing.T) {
	tmp := t.TempDir()

	// Kimi workDir fallback.
	kimiRoot := filepath.Join(tmp, "kimi")
	sessDir := filepath.Join(kimiRoot, "sessions", "wd_alice_1234", "session_mac1")
	wire := filepath.Join(sessDir, "agents", "main", "wire.jsonl")
	_ = os.MkdirAll(filepath.Dir(wire), 0o755)
	_ = os.WriteFile(filepath.Join(sessDir, "state.json"), mustJSON(t, map[string]any{
		"id": "session_mac1", "title": "macOS Kimi Session", "workDir": "/Users/alice/Documents/repo",
		"createdAt": "2026-10-22T03:00:00Z", "updatedAt": "2026-10-22T03:05:00Z", "agents": map[string]any{"main": map[string]any{}},
	}), 0o644)
	_ = os.WriteFile(wire, nil, 0o644)
	km := NewKimiProvider(kimiRoot)
	kMetas, _ := km.Discover()
	if len(kMetas) != 1 || kMetas[0].Cwd != "/Users/alice/Documents/repo" || kMetas[0].Title != "macOS Kimi Session" {
		t.Fatalf("kimi workDir meta: %+v", kMetas)
	}

	// Copilot workspace.yaml summary fallback.
	cpRoot := filepath.Join(tmp, "copilot")
	ev := filepath.Join(cpRoot, "session-state", "state-mac-1", "events.jsonl")
	_ = os.MkdirAll(filepath.Dir(ev), 0o755)
	_ = os.WriteFile(filepath.Join(filepath.Dir(ev), "workspace.yaml"), []byte("id: state-mac-1\ncwd: /Users/alice/Documents/repo\nsummary: macOS CLI Summary\n"), 0o644)
	_ = os.WriteFile(ev, nil, 0o644)
	cpMetas, _ := NewCopilotProvider(cpRoot).Discover()
	if len(cpMetas) != 1 || cpMetas[0].Title != "macOS CLI Summary" {
		t.Fatalf("copilot yaml summary: %+v", cpMetas)
	}

	// NFD -> NFC normalization on file:// and vscode-remote:// URIs.
	if got := FileURIPath("file:///Users/alice/Cafe%CC%81/proj"); got != "/Users/alice/Café/proj" {
		t.Fatalf("FileURIPath NFD->NFC = %q", got)
	}
	remoteWS := filepath.Join(tmp, "workspaceStorage", "nfd-remote")
	remoteChat := filepath.Join(remoteWS, "chatSessions", "s1.jsonl")
	_ = os.MkdirAll(filepath.Dir(remoteChat), 0o755)
	_ = os.WriteFile(filepath.Join(remoteWS, "workspace.json"), []byte(`{"folder":"vscode-remote://ssh-remote%2Bhost/Users/alice/Cafe%CC%81"}`), 0o644)
	if got := WorkspaceCwd(remoteChat); got != "/Users/alice/Café" {
		t.Fatalf("WorkspaceCwd NFD->NFC = %q", got)
	}

	// Antigravity summaries WAL snapshot fallback + OpenSnapshot collision safety.
	agyRoot := filepath.Join(tmp, "antigravity")
	convID := "mac-wal-conv-1"
	tr := filepath.Join(agyRoot, "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
	writeJSONL(t, tr, []map[string]any{
		{"type": "USER_INPUT", "created_at": "2026-10-23T09:00:00Z", "content": "<USER_REQUEST>\nmacOS WAL test\n</USER_REQUEST>"},
	})
	_ = os.MkdirAll(filepath.Join(agyRoot, "conversations"), 0o755)
	_ = os.WriteFile(filepath.Join(agyRoot, "conversations", convID+".db"), nil, 0o644)
	sumDB := filepath.Join(agyRoot, "conversation_summaries.db")
	db, _ := sql.Open("sqlite3", sumDB)
	_, _ = db.Exec("PRAGMA journal_mode=WAL")
	_, _ = db.Exec("CREATE TABLE conversation_summaries (conversation_id TEXT, title TEXT, workspace_uris TEXT, parent_conversation_id TEXT)")
	_, _ = db.Exec("INSERT INTO conversation_summaries VALUES(?,?,?,?)", convID, "Recovered WAL Title", `["file:///Users/alice/proj"]`, "")
	db.Close()

	origOpen := agyOpenSummariesReadonly
	agyOpenSummariesReadonly = func(string) (*sql.DB, error) {
		return nil, errors.New("unable to open database file (stale WAL)")
	}
	defer func() { agyOpenSummariesReadonly = origOpen }()

	cacheDir := filepath.Join(tmp, "cache")
	ap := NewAntigravityProvider(agyRoot, cacheDir)
	aMetas, err := ap.Discover()
	if err != nil || len(aMetas) != 1 || aMetas[0].Title != "Recovered WAL Title" || aMetas[0].Cwd != "/Users/alice/proj" {
		t.Fatalf("WAL snapshot fallback failed: %+v %v", aMetas, err)
	}
	if matches, _ := filepath.Glob(filepath.Join(cacheDir, "snapshots", "conversation_summaries-*")); len(matches) == 0 {
		t.Fatalf("expected snapshot directory created in %s", cacheDir)
	}
	// Without cacheDir, gracefully returns nil summaries.
	if s := NewAntigravityProvider(agyRoot, "").summaries(""); s != nil {
		t.Fatalf("expected nil summaries without cacheDir, got %+v", s)
	}

	// OpenSnapshot isolates two DBs with identical filename ("db.sqlite").
	db1 := filepath.Join(tmp, "a", "db.sqlite")
	db2 := filepath.Join(tmp, "b", "db.sqlite")
	for _, pair := range []struct{ p, v string }{{db1, "from_a"}, {db2, "from_b"}} {
		_ = os.MkdirAll(filepath.Dir(pair.p), 0o755)
		c, _ := sql.Open("sqlite3", pair.p)
		_, _ = c.Exec("CREATE TABLE t(v TEXT); INSERT INTO t VALUES(?)", pair.v)
		c.Close()
	}
	c1, err := OpenSnapshot(db1, cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, err := OpenSnapshot(db2, cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	var v1, v2 string
	_ = c1.QueryRow("SELECT v FROM t").Scan(&v1)
	_ = c2.QueryRow("SELECT v FROM t").Scan(&v2)
	if v1 != "from_a" || v2 != "from_b" {
		t.Fatalf("snapshot collision: v1=%q v2=%q", v1, v2)
	}
}

// =============================================================================
// Windows Path / URI / SQLite Special-Character Tests (from tests/test_windows.py)
// =============================================================================

func TestWindowsPathsURIsSQLiteAndPortableVSCode(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")

	// Windows cache dir with LOCALAPPDATA, fallback, and SESSIONDEX_FAKE_HOME isolation.
	localAppData := filepath.Join(tmp, "Local App Data")
	env := map[string]string{"LOCALAPPDATA": localAppData}
	winOpts := Options{HomeDir: home, Platform: "win32", EnvLookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok }}
	if got := DefaultCacheDir(winOpts); got != filepath.Join(localAppData, "sessiondex") {
		t.Fatalf("win LOCALAPPDATA cache = %q", got)
	}
	delete(env, "LOCALAPPDATA")
	if got := DefaultCacheDir(winOpts); got != filepath.Join(home, "AppData", "Local", "sessiondex") {
		t.Fatalf("win fallback cache = %q", got)
	}
	env["LOCALAPPDATA"] = filepath.Join(tmp, "real-local")
	env["SESSIONDEX_FAKE_HOME"] = filepath.Join(tmp, "fake-home")
	if got := DefaultCacheDir(winOpts); got != filepath.Join(home, "AppData", "Local", "sessiondex") {
		t.Fatalf("fake-home cache isolation = %q", got)
	}

	// Native OPENCODE_DB & COPILOT_HOME overrides.
	delete(env, "SESSIONDEX_FAKE_HOME")
	customOC := filepath.Join(tmp, "custom opencode", "custom.db")
	env["OPENCODE_DB"] = customOC
	if got := DefaultProviderPaths(winOpts)["opencode"]; got != customOC {
		t.Fatalf("OPENCODE_DB = %q", got)
	}
	customCP := filepath.Join(tmp, "Copilot Home")
	env["COPILOT_HOME"] = customCP
	if got := DefaultProviderPaths(winOpts)["copilot"]; got != customCP {
		t.Fatalf("COPILOT_HOME = %q", got)
	}
	explicitCP := filepath.Join(tmp, "Explicit Copilot")
	env["SESSIONDEX_COPILOT_DIR"] = explicitCP
	if got := DefaultProviderPaths(winOpts)["copilot"]; got != explicitCP {
		t.Fatalf("SESSIONDEX_COPILOT_DIR override = %q", got)
	}
	delete(env, "SESSIONDEX_COPILOT_DIR")

	// FileURIPath Windows drive / UNC / POSIX / non-file cases.
	uriCases := []struct {
		uri  string
		want string
	}{
		{"file:///C:/Users/Alice/My%20Project", "C:/Users/Alice/My Project"},
		{"file:///c%3A/Users/Alice", "c:/Users/Alice"},
		{"file://C:/Users/Alice/Proj", "C:/Users/Alice/Proj"},
		{"file://server/share/Project", "//server/share/Project"},
		{"file:////server/share/Project", "//server/share/Project"},
		{"file:///home/user/proj", "/home/user/proj"},
		{"https://example.com/file", ""},
		{"not a uri", ""},
	}
	for _, tc := range uriCases {
		if got := FileURIPath(tc.uri); got != tc.want {
			t.Errorf("FileURIPath(%q) = %q, want %q", tc.uri, got, tc.want)
		}
	}

	// SQLiteReadonlyURI handles Windows drive, UNC, and extended \\?\ paths.
	if got := SQLiteReadonlyURI(`C:\Users\Alice\db #100%.sqlite`); got != "file:///C:/Users/Alice/db%20%23100%25.sqlite?mode=ro" {
		t.Fatalf("drive URI = %q", got)
	}
	uncURI := SQLiteReadonlyURI(`\\server\share\dir\db #1%.sqlite`)
	if uncURI != "file:////server/share/dir/db%20%231%25.sqlite?mode=ro" {
		t.Fatalf("UNC URI = %q", uncURI)
	}
	// Verify SQLite driver does NOT reject UNC URI with "invalid uri authority".
	if uncDB, err := sql.Open("sqlite3", uncURI); err == nil {
		var dummy int
		err = uncDB.QueryRow("SELECT 1").Scan(&dummy)
		uncDB.Close()
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "invalid uri authority") {
			t.Fatalf("SQLite rejected UNC URI authority: %v", err)
		}
	}
	if got := SQLiteReadonlyURI(`\\?\C:\Users\Alice\db.sqlite`); got != "file:///C:/Users/Alice/db.sqlite?mode=ro" {
		t.Fatalf("extended drive URI = %q", got)
	}
	if got := SQLiteReadonlyURI(`\\?\UNC\server\share\db.sqlite`); got != "file:////server/share/db.sqlite?mode=ro" {
		t.Fatalf("extended UNC URI = %q", got)
	}

	// ConnectReadonly handles spaces, Unicode, #, % and rejects writes!
	specialDB := filepath.Join(tmp, "数据库 #1100%", "opencode.db")
	_ = os.MkdirAll(filepath.Dir(specialDB), 0o755)
	c, err := sql.Open("sqlite3", specialDB)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Exec("CREATE TABLE message(id TEXT); INSERT INTO message VALUES('m1')")
	c.Close()

	ro, err := ConnectReadonly(specialDB, "")
	if err != nil {
		t.Fatalf("ConnectReadonly special chars: %v", err)
	}
	var gotID string
	if err := ro.QueryRow("SELECT id FROM message").Scan(&gotID); err != nil || gotID != "m1" {
		t.Fatalf("ro query: %q %v", gotID, err)
	}
	if _, err := ro.Exec("CREATE TABLE should_not_write(id INTEGER)"); err == nil {
		t.Fatalf("expected write to fail on read-only SQLite connection")
	}
	ro.Close()

	// ConnectReadonly returns error without cacheDir on corrupt DB.
	broken := filepath.Join(tmp, "broken.sqlite")
	_ = os.WriteFile(broken, []byte("not a sqlite database"), 0o644)
	if _, err := ConnectReadonly(broken, ""); err == nil {
		t.Fatalf("expected error on corrupt db without cacheDir")
	}

	// Antigravity reads special-char paths and UTF-8 annotations.
	agySpecial := filepath.Join(tmp, "agy #1100%")
	_ = os.MkdirAll(filepath.Join(agySpecial, "annotations"), 0o755)
	sdb, _ := sql.Open("sqlite3", filepath.Join(agySpecial, "conversation_summaries.db"))
	_, _ = sdb.Exec("CREATE TABLE conversation_summaries (conversation_id TEXT, title TEXT, workspace_uris TEXT, parent_conversation_id TEXT)")
	_, _ = sdb.Exec("INSERT INTO conversation_summaries VALUES(?,?,?,?)", "sid", "覆盖率检查", `["file:///C:/work/项目"]`, "")
	sdb.Close()
	_ = os.WriteFile(filepath.Join(agySpecial, "annotations", "sid.pbtxt"), []byte(`title:"中文标题"`+"\n"), 0o644)
	ap := NewAntigravityProvider(agySpecial, "")
	sums := ap.summaries("")
	if sums == nil || sums["sid"].title != "覆盖率检查" || sums["sid"].cwd != "C:/work/项目" || ap.annotationTitle("sid", "") != "中文标题" {
		t.Fatalf("antigravity special paths failed: %+v", sums)
	}

	// VS Code APPDATA + VSCODE_PORTABLE + ignoring empty env vars.
	appdata := filepath.Join(tmp, "Roaming Custom")
	portable := filepath.Join(tmp, "VS Code Portable")
	wsDirs := VSCodeWorkspaceStorageDirs(home, func(k string) (string, bool) {
		switch k {
		case "APPDATA":
			return appdata, true
		case "VSCODE_PORTABLE":
			return portable, true
		}
		return "", false
	})
	has := func(list []string, target string) bool {
		for _, d := range list {
			if d == target {
				return true
			}
		}
		return false
	}
	if !has(wsDirs, filepath.Join(appdata, "Code", "User", "workspaceStorage")) ||
		!has(wsDirs, filepath.Join(appdata, "Code - Insiders", "User", "workspaceStorage")) ||
		!has(wsDirs, filepath.Join(portable, "user-data", "User", "workspaceStorage")) {
		t.Fatalf("missing APPDATA/VSCODE_PORTABLE dirs in %v", wsDirs)
	}

	emptyDirs := VSCodeWorkspaceStorageDirs(home, func(k string) (string, bool) {
		return "", true // empty string for APPDATA, XDG_CONFIG_HOME, VSCODE_PORTABLE
	})
	if !has(emptyDirs, filepath.Join(home, "AppData", "Roaming", "Code", "User", "workspaceStorage")) ||
		!has(emptyDirs, filepath.Join(home, ".config", "Code", "User", "workspaceStorage")) ||
		has(emptyDirs, filepath.Join("Code", "User", "workspaceStorage")) {
		t.Fatalf("empty env vars mishandled: %v", emptyDirs)
	}

	// BuildProviders discovers Windows VS Code Copilot without ~/.copilot.
	fakeWinHome := filepath.Join(tmp, "fake-win-home")
	vsChat := filepath.Join(fakeWinHome, "AppData", "Roaming", "Code", "User", "workspaceStorage", "ws1", "chatSessions", "vscode-only.json")
	_ = os.MkdirAll(filepath.Dir(vsChat), 0o755)
	_ = os.WriteFile(vsChat, mustJSON(t, map[string]any{
		"version": 3, "sessionId": "vscode-only", "creationDate": 1000, "customTitle": "VS Code Only Session",
		"requests": []any{map[string]any{"requestId": "r1", "timestamp": 1000, "message": map[string]any{"text": "VSCODEONLYMARKER"}, "response": []any{map[string]any{"value": "hello"}}}},
	}), 0o644)
	winEnv := map[string]string{"SESSIONDEX_FAKE_HOME": fakeWinHome}
	winBuildOpts := Options{EnvLookup: func(k string) (string, bool) { v, ok := winEnv[k]; return v, ok }}
	cpProvs := BuildProviders(winBuildOpts, "copilot")
	if _, ok := cpProvs["copilot"]; !ok {
		t.Fatalf("expected copilot discovered without ~/.copilot")
	}
	cpMetas, _ := cpProvs["copilot"].Discover()
	if len(cpMetas) != 1 || cpMetas[0].SessionID != "vscode-only" {
		t.Fatalf("unexpected win vscode-only metas: %+v", cpMetas)
	}

	// SESSIONDEX_PROVIDERS_DIR isolates copilot from AppData VS Code storage.
	isoWinDir := filepath.Join(tmp, "isolated-win-providers")
	_ = os.MkdirAll(filepath.Join(isoWinDir, "copilot"), 0o755)
	winEnv["SESSIONDEX_PROVIDERS_DIR"] = isoWinDir
	isoProvs := BuildProviders(winBuildOpts, "copilot")
	if m, _ := isoProvs["copilot"].Discover(); len(m) != 0 {
		t.Fatalf("expected 0 metas when isolated via SESSIONDEX_PROVIDERS_DIR, got %+v", m)
	}
}
