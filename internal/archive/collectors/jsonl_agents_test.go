package collectors

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/model"
)

const (
	testOldTSMs  int64 = 1700000000000 // 2023-11-14T22:13:20Z
	testOldMtime int64 = 1700000000
)

func makeTestConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SESSIONDEX_FAKE_HOME", filepath.Join(dir, "fakehome"))
	t.Setenv("SESSIONDEX_PROVIDERS_DIR", "")
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "")
	t.Setenv("ANTIGRAVITY_LS_CSRF_TOKEN", "")

	agentsRoot := filepath.Join(dir, "agents")
	return &config.Config{
		IndexPath: filepath.Join(dir, "index", "index.sqlite"),
		CacheDir:  filepath.Join(dir, "cache"),
		Host:      "127.0.0.1",
		Port:      0,
		Providers: map[string]string{
			"claude":      filepath.Join(agentsRoot, "claude"),
			"zcode":       filepath.Join(agentsRoot, "zcode", "db.sqlite"),
			"kimi":        filepath.Join(agentsRoot, "kimi"),
			"dsh":         filepath.Join(agentsRoot, "dsh"),
			"qoder":       filepath.Join(agentsRoot, "qoder"),
			"opencode":    filepath.Join(agentsRoot, "opencode", "opencode.db"),
			"antigravity": filepath.Join(agentsRoot, "antigravity"),
			"copilot":     filepath.Join(agentsRoot, "copilot"),
		},
		ArchiveDir: filepath.Join(dir, "archive"),
	}
}

func ageTree(t *testing.T, root string, unixSec int64) {
	t.Helper()
	mt := time.Unix(unixSec, 0)
	if isRegularFile(root) {
		_ = os.Chtimes(root, mt, mt)
		return
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.Type().IsRegular() {
			_ = os.Chtimes(p, mt, mt)
		}
		return nil
	})
}

func writeJSONLFile(t *testing.T, path string, rows []map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for _, r := range rows {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeTextFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeBytesFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeDshMultiframe(t *testing.T, path string, records []map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(3)))
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()

	var out bytes.Buffer
	for _, r := range records {
		b, merr := json.Marshal(r)
		if merr != nil {
			t.Fatal(merr)
		}
		b = append(b, '\n')
		out.Write(enc.EncodeAll(b, nil))
	}
	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ---------------------------------------------------------------------------
// 1. Claude Code Tests
// ---------------------------------------------------------------------------

func TestClaudeArchivePurgeMemoryProtectionOrphanSubagentsAndRestore(t *testing.T) {
	cfg := makeTestConfig(t)
	croot := cfg.ProviderPath("claude")
	proj := filepath.Join(croot, "projects", "-home-user-proj")
	sid := "claude-main-1111"
	orphanSID := "claude-orphan-2222"

	writeJSONLFile(t, filepath.Join(proj, sid+".jsonl"), []map[string]any{
		{"type": "custom-title", "customTitle": "Claude Refactor"},
		{
			"type": "user", "uuid": "u1", "sessionId": sid,
			"timestamp": "2023-11-14T10:00:00Z", "cwd": "/home/user/proj",
			"message": map[string]any{"role": "user", "content": "Refactor parser"},
		},
		{
			"type": "assistant", "uuid": "a1", "parentUuid": "u1", "sessionId": sid,
			"timestamp": "2023-11-14T10:00:05Z", "cwd": "/home/user/proj",
			"message": map[string]any{
				"id": "msg_c1", "role": "assistant", "model": "claude-opus-4-6",
				"usage": map[string]any{"input_tokens": 100, "cache_read_input_tokens": 500, "output_tokens": 50},
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "Inspect parser"},
					map[string]any{"type": "text", "text": "Checking parser"},
					map[string]any{"type": "tool_use", "id": "tu1", "name": "Read", "input": map[string]any{"file_path": "a.py"}},
				},
			},
		},
		{
			"type": "user", "uuid": "u2", "sessionId": sid,
			"timestamp": "2023-11-14T10:00:06Z", "cwd": "/home/user/proj",
			"toolUseResult": map[string]any{"structuredPatch": "@@ -1 +1 @@"},
			"message": map[string]any{
				"role":    "user",
				"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu1", "content": "print(1)"}},
			},
		},
	})
	writeTextFile(t, filepath.Join(proj, sid+".cast"), "asciicast v2\n")
	// Flat and nested subagents!
	writeJSONLFile(t, filepath.Join(proj, sid, "subagents", "agent-sub1.jsonl"), []map[string]any{
		{
			"type": "assistant", "sessionId": sid, "isSidechain": true,
			"timestamp": "2023-11-14T10:00:03Z", "cwd": "/home/user/proj",
			"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "subagent done"}}},
		},
	})
	writeJSONLFile(t, filepath.Join(proj, sid, "subagents", "workflows", "run-1", "agent-nested.jsonl"), []map[string]any{
		{
			"type": "assistant", "sessionId": sid, "isSidechain": true,
			"timestamp": "2023-11-14T10:00:04Z", "cwd": "/home/user/proj",
			"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "nested subagent"}}},
		},
	})
	writeTextFile(t, filepath.Join(proj, sid, "tool-results", "out.txt"), "big result")
	writeTextFile(t, filepath.Join(proj, sid, "session-memory", "summary.md"), "session summary")
	for _, folder := range []string{"file-history", "tasks", "session-env"} {
		writeTextFile(t, filepath.Join(croot, folder, sid, "item.txt"), folder+" data")
	}
	writeBytesFile(t, filepath.Join(croot, "image-cache", sid, "shot.png"), []byte("\x89PNG\r\n\x1a\nfake-png"))
	writeTextFile(t, filepath.Join(croot, "debug", sid+".txt"), "debug trace")

	// Protected project-level memory, .session-aliases, shared paste-cache, legacy sessions-index.json.
	writeTextFile(t, filepath.Join(proj, "memory", "MEMORY.md"), "KEEP THIS MEMORY!")
	writeTextFile(t, filepath.Join(proj, ".session-aliases"), "/home/user/other\n")
	writeTextFile(t, filepath.Join(proj, "sessions-index.json"),
		fmt.Sprintf(`{"entries":[{"sessionId":%q},{"sessionId":"other-live"}]}`, sid),
	)
	writeTextFile(t, filepath.Join(croot, "paste-cache", "abc123def456.txt"), "shared pasted text")
	writeJSONLFile(t, filepath.Join(croot, "history.jsonl"), []map[string]any{
		{
			"display": "Refactor parser", "sessionId": sid,
			"pastedContents": map[string]any{"1": map[string]any{"contentHash": "abc123def456"}},
		},
		{"display": "Keep other history", "sessionId": "other-live"},
	})

	// Orphan subagents/ directory (no main .jsonl).
	writeJSONLFile(t, filepath.Join(proj, orphanSID, "subagents", "agent-orphan.jsonl"), []map[string]any{
		{
			"type": "assistant", "sessionId": orphanSID, "isSidechain": true,
			"timestamp": "2023-11-10T09:00:00Z", "cwd": "/home/user/proj",
			"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "orphan output"}}},
		},
	})
	ageTree(t, croot, testOldMtime)

	// Active PID guard test: live PID in sessions/<pid>.json for sid.
	lockJSON := filepath.Join(croot, "sessions", fmt.Sprintf("%d.json", os.Getpid()))
	writeTextFile(t, lockJSON, fmt.Sprintf(`{"pid":%d,"sessionId":%q}`, os.Getpid(), sid))

	planLocked, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(planLocked.SkippedActive) != 1 || planLocked.SkippedActive[0].RootSessionID != sid {
		t.Fatalf("expected sid in SkippedActive, got %+v", planLocked.SkippedActive)
	}
	if len(planLocked.Items) != 1 || planLocked.Items[0].RootSessionID != orphanSID || !planLocked.Items[0].OrphanSubagent {
		t.Fatalf("expected orphanSID eligible with OrphanSubagent=true, got %+v", planLocked.Items)
	}

	// Remove live lock -> both sessions eligible.
	_ = os.Remove(lockJSON)
	plan, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"claude"}, CwdGlob: "/home/user/*"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 2 {
		t.Fatalf("expected 2 eligible items, got %d", len(plan.Items))
	}

	archiveRoot := filepath.Join(t.TempDir(), "archive")
	res, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        plan,
		ArchiveRoot: archiveRoot,
		PurgeSource: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ArchivedCount != 2 || res.PurgedCount != 2 || len(res.Failed) != 0 {
		t.Fatalf("unexpected RunArchive result: %+v", res)
	}

	// Verify purge removed session, orphan, sidecars, updated legacy index & history.jsonl.
	for _, gone := range []string{
		filepath.Join(proj, sid+".jsonl"),
		filepath.Join(proj, sid),
		filepath.Join(proj, orphanSID),
		filepath.Join(croot, "file-history", sid),
		filepath.Join(croot, "debug", sid+".txt"),
	} {
		if pathExistsAny(gone) {
			t.Fatalf("expected %s to be purged", gone)
		}
	}
	// CRITICAL PROTECTIONS: memory/, .session-aliases, shared paste-cache/ MUST survive!
	if mem, err := os.ReadFile(filepath.Join(proj, "memory", "MEMORY.md")); err != nil || string(mem) != "KEEP THIS MEMORY!" {
		t.Fatalf("MEMORY.md damaged: err=%v content=%q", err, string(mem))
	}
	if !isRegularFile(filepath.Join(proj, ".session-aliases")) {
		t.Fatal(".session-aliases must survive purge")
	}
	if !isRegularFile(filepath.Join(croot, "paste-cache", "abc123def456.txt")) {
		t.Fatal("shared paste-cache file must survive purge")
	}
	// Legacy sessions-index.json and history.jsonl kept other-live.
	var legacy struct {
		Entries []struct {
			SessionID string `json:"sessionId"`
		} `json:"entries"`
	}
	if raw, err := os.ReadFile(filepath.Join(proj, "sessions-index.json")); err != nil || json.Unmarshal(raw, &legacy) != nil {
		t.Fatalf("read legacy sessions-index.json: %v", err)
	}
	if len(legacy.Entries) != 1 || legacy.Entries[0].SessionID != "other-live" {
		t.Fatalf("legacy sessions-index.json unexpected entries: %+v", legacy.Entries)
	}
	histRaw, _ := os.ReadFile(filepath.Join(croot, "history.jsonl"))
	if strings.Contains(string(histRaw), sid) || !strings.Contains(string(histRaw), "other-live") {
		t.Fatalf("history.jsonl unexpected content: %s", string(histRaw))
	}

	// Verify bundle contents & restore to fresh directory.
	var mainBundle string
	for _, r := range res.Archived {
		if r.RootSessionID == sid {
			mainBundle = r.Path
		}
	}
	if _, err := archive.VerifyBundle(mainBundle, true); err != nil {
		t.Fatalf("VerifyBundle failed: %v", err)
	}
	rm, err := archive.ReadRawManifest(mainBundle)
	if err != nil {
		t.Fatal(err)
	}
	rels := make(map[string]bool)
	for _, e := range rm.Entries {
		rels[e.Relpath] = true
		if strings.Contains(e.Relpath, "/memory/") || strings.HasSuffix(e.Relpath, "/MEMORY.md") {
			t.Fatalf("protected memory file leaked into bundle: %s", e.Relpath)
		}
	}
	for _, wantRel := range []string{
		fmt.Sprintf("projects/-home-user-proj/%s.jsonl", sid),
		fmt.Sprintf("projects/-home-user-proj/%s/session-memory/summary.md", sid),
		fmt.Sprintf("projects/-home-user-proj/%s/subagents/workflows/run-1/agent-nested.jsonl", sid),
		"paste-cache/abc123def456.txt",
		fmt.Sprintf("image-cache/%s/shot.png", sid),
	} {
		if !rels[wantRel] {
			t.Fatalf("expected raw manifest entry %q; got %v", wantRel, rels)
		}
	}

	// Verify canonical tool output linkage!
	msgs, err := archive.ReadCanonicalMessages(mainBundle, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	foundLinkedTool := false
	for _, m := range msgs {
		for _, tc := range m.Record.Tools {
			if tc.CallID == "tu1" && tc.Output == "print(1)" {
				foundLinkedTool = true
			}
		}
	}
	if !foundLinkedTool {
		t.Fatalf("expected linked tool_use tu1 -> output 'print(1)' in canonical stream")
	}

	restoredRoot := filepath.Join(t.TempDir(), "restored-claude")
	rres, err := RestoreBundleFile(cfg, mainBundle, RestoreOptions{TargetRoot: restoredRoot})
	if err != nil {
		t.Fatalf("RestoreBundleFile failed: %v", err)
	}
	if rres.Agent != "claude" {
		t.Fatalf("expected agent claude, got %q", rres.Agent)
	}
	for _, wantFile := range []string{
		filepath.Join(restoredRoot, "projects", "-home-user-proj", sid+".jsonl"),
		filepath.Join(restoredRoot, "projects", "-home-user-proj", sid, "session-memory", "summary.md"),
		filepath.Join(restoredRoot, "file-history", sid, "item.txt"),
		filepath.Join(restoredRoot, "history.jsonl"),
	} {
		if !isRegularFile(wantFile) {
			t.Fatalf("expected restored file %s", wantFile)
		}
	}

	// Conflict guard: force=false fails, force=true succeeds.
	if _, err := RestoreBundleFile(cfg, mainBundle, RestoreOptions{TargetRoot: restoredRoot, Force: false}); !errors.Is(err, model.ErrArchive) {
		t.Fatalf("expected ErrArchive on force=false conflict, got %v", err)
	}
	if _, err := RestoreBundleFile(cfg, mainBundle, RestoreOptions{TargetRoot: restoredRoot, Force: true}); err != nil {
		t.Fatalf("RestoreBundleFile force=true failed: %v", err)
	}
}

// ---------------------------------------------------------------------------
// 2. Qoder Cross-Worktree & 6 Leak Locations Tests
// ---------------------------------------------------------------------------

func TestQoderCrossWorktreeGuardsPurgeAndRestore(t *testing.T) {
	cfg := makeTestConfig(t)
	qroot := cfg.ProviderPath("qoder")
	sid := "qoder-wt-3333"
	mainProj := filepath.Join(qroot, "projects", "-home-user-repo")
	wtProj := filepath.Join(qroot, "projects", "-home-user-repo--qoder-worktrees-feat")

	writeJSONLFile(t, filepath.Join(mainProj, sid+".jsonl"), []map[string]any{
		{"type": "workspace-directories", "sessionId": sid, "directories": []string{"/home/user/repo"}},
		{
			"type": "user", "sessionId": sid,
			"timestamp": "2023-11-14T08:00:00Z", "cwd": "/home/user/repo",
			"message": map[string]any{"role": "user", "content": "Add feature"},
		},
	})
	writeJSONLFile(t, filepath.Join(wtProj, sid, "subagents", "agent-Explore-1.jsonl"), []map[string]any{
		{
			"type": "assistant", "sessionId": sid, "isSidechain": true,
			"timestamp": "2023-11-14T08:01:00Z", "cwd": "/home/user/repo",
			"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "explored"}}},
		},
	})
	writeTextFile(t, filepath.Join(mainProj, sid, "state.json"), fmt.Sprintf(`{"sessionId":%q}`, sid))
	writeTextFile(t, filepath.Join(mainProj, sid, "compression-v2", "state.json"), "{}")

	for _, folder := range []string{"file-history", "tasks", "session-env"} {
		writeTextFile(t, filepath.Join(qroot, folder, sid, "data.json"), "{}")
	}
	tproj := filepath.Join(qroot, "tmp", "-home-user-repo")
	writeTextFile(t, filepath.Join(tproj, "logs", "session-"+sid+".jsonl"), "{}\n")
	writeTextFile(t, filepath.Join(tproj, "tool-outputs", "session-"+sid, "out.txt"), "big")
	writeTextFile(t, filepath.Join(tproj, sid, "scratch.txt"), "tmp")
	writeTextFile(t, filepath.Join(tproj, "logs.json"),
		fmt.Sprintf(`[{"sessionId":%q,"prompt":"Add feature"},{"sessionId":"keep-other","prompt":"keep"}]`, sid),
	)
	ageTree(t, qroot, testOldMtime)

	// Guard 1: active-runs marker.
	arFile := filepath.Join(qroot, "tmp", "telemetry", "active-runs", sid+".json")
	writeTextFile(t, arFile, fmt.Sprintf(`{"sessionId":%q,"pid":%d}`, sid, os.Getpid()))
	p1, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"qoder"}})
	if err != nil || len(p1.SkippedActive) != 1 {
		t.Fatalf("expected active-runs guard to skip qoder session, got %+v err=%v", p1, err)
	}
	_ = os.Remove(arFile)

	// Guard 2: tasks/<sid>/.lock with live PID.
	tlock := filepath.Join(qroot, "tasks", sid, ".lock")
	writeTextFile(t, tlock, fmt.Sprintf("%d", os.Getpid()))
	p2, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"qoder"}})
	if err != nil || len(p2.SkippedActive) != 1 {
		t.Fatalf("expected tasks/.lock guard to skip qoder session, got %+v err=%v", p2, err)
	}
	_ = os.Remove(tlock)

	// Archive + purge all 6 leak locations.
	plan, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"qoder"}})
	if err != nil || len(plan.Items) != 1 {
		t.Fatalf("expected 1 eligible qoder item, got %+v err=%v", plan, err)
	}
	res, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        plan,
		ArchiveRoot: filepath.Join(t.TempDir(), "archive"),
		PurgeSource: true,
	})
	if err != nil || res.PurgedCount != 1 {
		t.Fatalf("RunArchive qoder failed: res=%+v err=%v", res, err)
	}

	// Verify ALL 6 leak locations cleaned across BOTH worktrees!
	for _, gone := range []string{
		filepath.Join(mainProj, sid+".jsonl"),
		filepath.Join(mainProj, sid),
		filepath.Join(wtProj, sid),
		filepath.Join(qroot, "file-history", sid),
		filepath.Join(qroot, "tasks", sid),
		filepath.Join(qroot, "session-env", sid),
		filepath.Join(tproj, "logs", "session-"+sid+".jsonl"),
		filepath.Join(tproj, "tool-outputs", "session-"+sid),
		filepath.Join(tproj, sid),
	} {
		if pathExistsAny(gone) {
			t.Fatalf("expected qoder leak path %s to be cleaned", gone)
		}
	}
	remLogsRaw, _ := os.ReadFile(filepath.Join(tproj, "logs.json"))
	if strings.Contains(string(remLogsRaw), sid) || !strings.Contains(string(remLogsRaw), "keep-other") {
		t.Fatalf("logs.json unexpected content: %s", string(remLogsRaw))
	}

	// Verify canonical merged both main + cross-worktree subagent.
	bundle := res.Archived[0].Path
	msgs, err := archive.ReadCanonicalMessages(bundle, 0, nil)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("expected 2 merged canonical messages, got %d err=%v", len(msgs), err)
	}
	if !strings.Contains(msgs[1].Record.Text, "explored") {
		t.Fatalf("expected cross-worktree subagent message, got %+v", msgs)
	}

	// Restore & verify cross-worktree files + logs.json restored.
	rroot := filepath.Join(t.TempDir(), "restored-qoder")
	if _, err := RestoreBundleFile(cfg, bundle, RestoreOptions{TargetRoot: rroot}); err != nil {
		t.Fatalf("restore qoder failed: %v", err)
	}
	for _, wantF := range []string{
		filepath.Join(rroot, "projects", "-home-user-repo", sid+".jsonl"),
		filepath.Join(rroot, "projects", "-home-user-repo--qoder-worktrees-feat", sid, "subagents", "agent-Explore-1.jsonl"),
		filepath.Join(rroot, "tmp", "-home-user-repo", "logs.json"),
	} {
		if !isRegularFile(wantF) {
			t.Fatalf("expected restored qoder file %s", wantF)
		}
	}
}

// ---------------------------------------------------------------------------
// 3. Kimi Code Tests
// ---------------------------------------------------------------------------

func TestKimiArchiveServerEventsToggleLocksPurgeAndRestore(t *testing.T) {
	cfg := makeTestConfig(t)
	kroot := cfg.ProviderPath("kimi")
	sid := "session_44444444-aaaa-4bbb-8ccc-000000000004"
	wdKey := "wd_demo_1234"
	sdir := filepath.Join(kroot, "sessions", wdKey, sid)

	stateJSON, _ := json.Marshal(map[string]any{
		"id": sid, "cwd": "/home/user/kimi-proj", "title": "Kimi Demo",
		"archived": true, "createdAt": testOldTSMs, "updatedAt": testOldTSMs + 5000,
		"agents": map[string]any{"main": map[string]any{"homedir": kroot}},
	})
	writeBytesFile(t, filepath.Join(sdir, "state.json"), stateJSON)
	writeJSONLFile(t, filepath.Join(sdir, "agents", "main", "wire.jsonl"), []map[string]any{
		{
			"type": "agent.message.appended", "agentId": "main", "time": testOldTSMs + 1000,
			"message": map[string]any{
				"createdAt": testOldTSMs + 1000,
				"message": map[string]any{
					"role":    "user",
					"content": []any{map[string]any{"type": "text", "text": "Analyze f_11223344-aaaa-bbbb"}},
				},
			},
		},
		{
			"type": "agent.message.appended", "agentId": "main", "time": testOldTSMs + 2000,
			"message": map[string]any{
				"createdAt": testOldTSMs + 2000,
				"message": map[string]any{
					"role":    "assistant",
					"content": []any{map[string]any{"type": "text", "text": "Done"}},
				},
			},
		},
		{
			"type": "usage.record", "agentId": "main", "model": "kimi-code/k3.1-pro",
			"usage": map[string]any{
				"inputOther": 1200, "inputCacheRead": 8000, "inputCacheCreation": 300, "output": 250,
			},
		},
	})
	writeTextFile(t, filepath.Join(sdir, "presence", "live.json"), "{}")
	writeBytesFile(t, filepath.Join(sdir, "image-fit-cache", "thumb.png"), []byte("\x89PNGfake"))
	writeTextFile(t, filepath.Join(sdir, "file-history", "abc@v1"), "old version")
	writeTextFile(t, filepath.Join(kroot, "files", "f_11223344-aaaa-bbbb"), "uploaded doc")
	writeTextFile(t, filepath.Join(kroot, "server", "events", sid+".jsonl"), `{"sse":1}`+"\n")
	writeJSONLFile(t, filepath.Join(kroot, "session_index.jsonl"), []map[string]any{
		{"sessionId": sid, "title": "Kimi Demo"},
	})
	writeTextFile(t, filepath.Join(kroot, "file-history", wdKey),
		fmt.Sprintf(`{"sessions":[{"id":%q,"touchedAt":%d},{"id":"other","touchedAt":%d}]}`, sid, testOldTSMs, testOldTSMs),
	)

	dbPath := filepath.Join(kroot, "database", "session-index-v5.sqlite")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := OpenSQLiteReadWrite(dbPath, 5000)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE session_summary (id TEXT PRIMARY KEY, archived INTEGER, title TEXT)")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec("INSERT INTO session_summary VALUES (?, 1, 'Kimi Demo')", sid)
	_, _ = db.Exec("INSERT INTO session_summary VALUES ('other', 0, 'Other')")
	_ = db.Close()

	writeBytesFile(t, filepath.Join(kroot, "search-index", "db.wal"), bytes.Repeat([]byte("x"), 2048))
	ageTree(t, kroot, testOldMtime)

	// Guard 1: session lock with live PID.
	slock := filepath.Join(kroot, "locks", "sessions", sid+".lock")
	writeTextFile(t, slock, fmt.Sprintf(`{"pid":%d,"hostname":""}`, os.Getpid()))
	if p, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"kimi"}}); err != nil || len(p.SkippedActive) != 1 {
		t.Fatalf("expected kimi session lock to skip, got %+v err=%v", p, err)
	}
	_ = os.Remove(slock)

	// Guard 2: search-index/db.lock with live PID blocks both PlanArchive and CleanCaches!
	silock := filepath.Join(kroot, "search-index", "db.lock")
	writeTextFile(t, silock, fmt.Sprintf(`{"pid":%d}`, os.Getpid()))
	if p, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"kimi"}}); err != nil || len(p.SkippedActive) != 1 {
		t.Fatalf("expected kimi search-index lock to skip, got %+v err=%v", p, err)
	}
	ccLocked, err := CleanCaches(cfg, CleanCachesOptions{Agents: []string{"kimi"}, DryRun: BoolPtr(false)})
	if err != nil || len(ccLocked.Skipped) != 1 || !isExistingDir(filepath.Join(kroot, "search-index")) {
		t.Fatalf("expected locked search-index to be skipped by CleanCaches, got %+v err=%v", ccLocked, err)
	}
	_ = os.Remove(silock)

	// Default IncludeKimiServerEvents=false excludes server/events from bundle.
	plan, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"kimi"}, NativeArchivedOnly: true})
	if err != nil || len(plan.Items) != 1 {
		t.Fatalf("expected 1 native-archived kimi item, got %+v err=%v", plan, err)
	}
	if len(plan.CacheAdvisories) != 1 || plan.CacheAdvisories[0].ID != "kimi/search-index" {
		t.Fatalf("expected kimi/search-index cache advisory, got %+v", plan.CacheAdvisories)
	}

	res1, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        plan,
		ArchiveRoot: filepath.Join(t.TempDir(), "archive-no-sev"),
		PurgeSource: false,
	})
	if err != nil || res1.ArchivedCount != 1 {
		t.Fatalf("RunArchive kimi (default) failed: %+v err=%v", res1, err)
	}
	b1 := res1.Archived[0].Path
	rm1, err := archive.ReadRawManifest(b1)
	if err != nil {
		t.Fatal(err)
	}
	rels1 := make(map[string]bool)
	for _, e := range rm1.Entries {
		rels1[e.Relpath] = true
		if strings.Contains(e.Relpath, "presence/") || strings.Contains(e.Relpath, "image-fit-cache/") {
			t.Fatalf("redundant kimi cache leaked into bundle: %s", e.Relpath)
		}
	}
	if rels1[fmt.Sprintf("server/events/%s.jsonl", sid)] {
		t.Fatal("server/events should be excluded by default")
	}
	if !rels1["files/f_11223344-aaaa-bbbb"] {
		t.Fatal("referenced global file files/f_11223344-aaaa-bbbb must be collected")
	}
	m1, err := archive.ReadManifest(b1)
	if err != nil {
		t.Fatal(err)
	}
	if m1.Sessions[0].Usage.InputTokens != 1200+300+8000 || m1.Sessions[0].Usage.CacheReadTokens != 8000 {
		t.Fatalf("kimi usage mismatch: %+v", m1.Sessions[0].Usage)
	}

	// With IncludeKimiServerEvents=true + PurgeSource=true.
	optsSev := ArchiveOptions{IncludeKimiServerEvents: true}
	plan2, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"kimi"}, Archive: optsSev})
	if err != nil || len(plan2.Items) != 1 {
		t.Fatalf("plan2 failed: %+v err=%v", plan2, err)
	}
	res2, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        plan2,
		ArchiveRoot: filepath.Join(t.TempDir(), "archive-with-sev"),
		PurgeSource: true,
		Archive:     optsSev,
	})
	if err != nil || res2.PurgedCount != 1 {
		t.Fatalf("RunArchive kimi with sev+purge failed: %+v err=%v", res2, err)
	}
	b2 := res2.Archived[0].Path
	rm2, _ := archive.ReadRawManifest(b2)
	hasSev := false
	for _, e := range rm2.Entries {
		if e.Relpath == fmt.Sprintf("server/events/%s.jsonl", sid) {
			hasSev = true
		}
	}
	if !hasSev {
		t.Fatal("expected server/events included when IncludeKimiServerEvents=true")
	}

	// Verify purge effects.
	if pathExistsAny(sdir) || pathExistsAny(filepath.Join(kroot, "server", "events", sid+".jsonl")) {
		t.Fatal("expected kimi session dir and server/events to be purged")
	}
	if !isRegularFile(filepath.Join(kroot, "files", "f_11223344-aaaa-bbbb")) {
		t.Fatal("shared files/f_* must NOT be blindly deleted on purge")
	}
	idxRaw, _ := os.ReadFile(filepath.Join(kroot, "session_index.jsonl"))
	if !strings.Contains(string(idxRaw), `"deleted":true`) {
		t.Fatalf("expected deleted tombstone in session_index.jsonl, got %s", string(idxRaw))
	}
	chkDB, err := OpenSQLiteReadonly(dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	var remID string
	if err := chkDB.QueryRow("SELECT id FROM session_summary").Scan(&remID); err != nil || remID != "other" {
		t.Fatalf("expected only 'other' remaining in session-index-v5.sqlite, got %q err=%v", remID, err)
	}
	_ = chkDB.Close()

	fhRaw, _ := os.ReadFile(filepath.Join(kroot, "file-history", wdKey))
	if strings.Contains(string(fhRaw), sid) || !strings.Contains(string(fhRaw), `"other"`) {
		t.Fatalf("kimi file-history unexpected content: %s", string(fhRaw))
	}

	// Restore to new root and verify state.json path rewriting + DB re-insert!
	rroot := filepath.Join(t.TempDir(), "restored-kimi")
	if _, err := RestoreBundleFile(cfg, b2, RestoreOptions{TargetRoot: rroot}); err != nil {
		t.Fatalf("restore kimi failed: %v", err)
	}
	stRaw, err := os.ReadFile(filepath.Join(rroot, "sessions", wdKey, sid, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stObj map[string]any
	if err := json.Unmarshal(stRaw, &stObj); err != nil {
		t.Fatal(err)
	}
	mainAg := stObj["agents"].(map[string]any)["main"].(map[string]any)
	if mainAg["homedir"] != rroot {
		t.Fatalf("expected rewritten homedir=%q in state.json, got %q", rroot, mainAg["homedir"])
	}
	if !isRegularFile(filepath.Join(rroot, "server", "events", sid+".jsonl")) {
		t.Fatal("expected server/events restored")
	}
}

// ---------------------------------------------------------------------------
// 4. dsh Tests (v3/v4 unwrap, parentSession family, flock, .segments guard, caches)
// ---------------------------------------------------------------------------

func TestDshV3V4FamilyFlockSegmentsGuardPurgeRestoreAndCaches(t *testing.T) {
	cfg := makeTestConfig(t)
	droot := cfg.ProviderPath("dsh")
	rootUUID := "55555555-aaaa-4bbb-8ccc-000000000005"
	rootDirID := "session-" + rootUUID
	childUUID := "66666666-aaaa-4bbb-8ccc-000000000006"

	attBytes := []byte("\x89PNG\r\n\x1a\nattachment-image")
	sum := sha256.Sum256(attBytes)
	attHash := hex.EncodeToString(sum[:])
	attFile := filepath.Join(droot, "attachments", "v1", "objects", attHash[:2], attHash)
	writeBytesFile(t, attFile, attBytes)

	rootSDir := filepath.Join(droot, "sessions", "--home-user-projA", rootDirID)
	childSDir := filepath.Join(droot, "sessions", "--home-user-projB", childUUID)
	writeDshMultiframe(t, filepath.Join(rootSDir, "session.v3.jsonl.zstd"), []map[string]any{
		{"type": "session", "version": 3, "id": rootUUID, "createdAt": testOldTSMs, "cwd": "/home/user/projA", "origin": "main"},
		{"type": "session/title", "seq": 1, "time": testOldTSMs + 100, "data": map[string]any{"title": "DSH Family Title"}},
		{"type": "user/message", "seq": 2, "time": testOldTSMs + 200, "data": map[string]any{"content": []any{map[string]any{"type": "text", "text": "Check image " + attHash}}}},
		{"type": "assistant/message", "seq": 3, "time": testOldTSMs + 300, "data": map[string]any{"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Spawning subagent"}}}}},
	})
	writeBytesFile(t, filepath.Join(rootSDir, "session.lock"), nil)

	writeDshMultiframe(t, filepath.Join(childSDir, "session.v4.jsonl.zstd"), []map[string]any{
		{"type": "session", "version": 4, "id": childUUID, "createdAt": testOldTSMs + 400, "cwd": "/home/user/projB", "origin": "subagent", "parentSession": rootDirID},
		{"type": "user/message", "seq": 1, "time": testOldTSMs + 450, "data": map[string]any{"content": []any{map[string]any{"type": "text", "text": "Subtask"}}}},
		{"type": "assistant/message", "seq": 2, "time": testOldTSMs + 500, "data": map[string]any{"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Subtask done"}}}}},
	})
	writeBytesFile(t, filepath.Join(childSDir, "session.lock"), nil)

	writeTextFile(t, filepath.Join(droot, "storages", "session_projcache", "sessions", rootUUID+".json"), `{"title":"DSH Family Title"}`)
	writeTextFile(t, filepath.Join(droot, "storages", "workspace.json"),
		fmt.Sprintf(`{"global":{"archivedSessionIds":[%q],"pinnedSessionIds":[]},"tables":{"workspaces":{"w1":{"sessionIds":[%q,"other"]}}}}`, rootDirID, rootDirID),
	)
	writeTextFile(t, filepath.Join(droot, "dsh-session-archive", "archive-ledger.json"),
		fmt.Sprintf(`{"version":1,"entries":{%q:{"archivedAt":%d}}}`, rootDirID, testOldTSMs),
	)
	writeBytesFile(t, filepath.Join(droot, "backups", "upgrade-20261228", "sessions.tar"), bytes.Repeat([]byte("tar"), 512))
	writeBytesFile(t, filepath.Join(droot, "cache", "session-search", "idx.sqlite"), bytes.Repeat([]byte("cache"), 256))
	ageTree(t, droot, testOldMtime)

	// Guard 1: .segments/sessions.sqlite MUST refuse!
	segDB := filepath.Join(droot, "sessions", ".segments", "sessions.sqlite")
	writeBytesFile(t, segDB, nil)
	if p, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"dsh"}}); err != nil || len(p.SkippedActive) != 1 {
		t.Fatalf("expected .segments/sessions.sqlite guard to skip, got %+v err=%v", p, err)
	}
	_ = os.Remove(segDB)

	// Guard 2: flock held on CHILD session.lock MUST block ENTIRE family!
	hp := spawnHelperProcess(t, "flock", filepath.Join(childSDir, "session.lock"), "LOCKED")
	pFlocked, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"dsh"}})
	hp.Stop()
	if err != nil {
		t.Fatal(err)
	}
	if len(pFlocked.Items) != 0 || len(pFlocked.SkippedActive) != 1 || !strings.Contains(pFlocked.SkippedActive[0].ActiveReason, "session.lock") {
		t.Fatalf("expected child flock to block entire dsh family, got %+v", pFlocked)
	}

	// Unlocked: plan discovers single connected family across both projects!
	plan, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"dsh"}})
	if err != nil || len(plan.Items) != 1 {
		t.Fatalf("expected 1 dsh family item, got %+v err=%v", plan, err)
	}
	item := plan.Items[0]
	if item.RootSessionID != rootDirID || len(item.SessionIDs) != 2 || item.SessionIDs[0] != rootDirID || item.SessionIDs[1] != childUUID || !item.NativeArchived {
		t.Fatalf("unexpected dsh family item: %+v", item)
	}
	advIDs := make(map[string]bool)
	for _, a := range plan.CacheAdvisories {
		advIDs[a.ID] = true
	}
	if !advIDs["dsh/backups/upgrade-20261228"] || !advIDs["dsh/cache/session-search"] {
		t.Fatalf("unexpected dsh cache advisories: %+v", plan.CacheAdvisories)
	}

	res, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        plan,
		ArchiveRoot: filepath.Join(t.TempDir(), "archive"),
		PurgeSource: true,
	})
	if err != nil || res.ArchivedCount != 1 || res.PurgedCount != 1 {
		t.Fatalf("RunArchive dsh failed: %+v err=%v", res, err)
	}

	// Verify unwrapped codec_unwrapped="zstd", original_sha256, and attachment captured.
	bundle := res.Archived[0].Path
	rm, err := archive.ReadRawManifest(bundle)
	if err != nil {
		t.Fatal(err)
	}
	byRel := make(map[string]archive.RawManifestEntry)
	for _, e := range rm.Entries {
		byRel[e.Relpath] = e
	}
	v3Entry, ok := byRel[fmt.Sprintf("sessions/--home-user-projA/%s/session.v3.jsonl", rootDirID)]
	if !ok || v3Entry.CodecUnwrapped != "zstd" || len(v3Entry.OriginalSHA256) != 64 {
		t.Fatalf("unexpected v3 raw manifest entry: %+v", v3Entry)
	}
	if _, ok := byRel[fmt.Sprintf("attachments/v1/objects/%s/%s", attHash[:2], attHash)]; !ok {
		t.Fatalf("expected content-addressed attachment in bundle")
	}

	// Verify purge removed family & projcache & workspace entry, NEVER deleted shared attachments/v1/!
	if pathExistsAny(rootSDir) || pathExistsAny(childSDir) {
		t.Fatal("expected dsh session family dirs purged")
	}
	if pathExistsAny(filepath.Join(droot, "storages", "session_projcache", "sessions", rootUUID+".json")) {
		t.Fatal("expected dsh projcache purged")
	}
	if !isRegularFile(attFile) {
		t.Fatal("shared attachments/v1/ file MUST survive purge!")
	}
	wsRaw, _ := os.ReadFile(filepath.Join(droot, "storages", "workspace.json"))
	if strings.Contains(string(wsRaw), rootDirID) || !strings.Contains(string(wsRaw), `"other"`) {
		t.Fatalf("workspace.json unexpected content: %s", string(wsRaw))
	}

	// Restore re-compresses back to valid .jsonl.zstd!
	rroot := filepath.Join(t.TempDir(), "restored-dsh")
	if _, err := RestoreBundleFile(cfg, bundle, RestoreOptions{TargetRoot: rroot}); err != nil {
		t.Fatalf("restore dsh failed: %v", err)
	}
	restoredV3 := filepath.Join(rroot, "sessions", "--home-user-projA", rootDirID, "session.v3.jsonl.zstd")
	restoredV4 := filepath.Join(rroot, "sessions", "--home-user-projB", childUUID, "session.v4.jsonl.zstd")
	if !isRegularFile(restoredV3) || !isRegularFile(restoredV4) {
		t.Fatalf("expected restored .v3 and .v4 .jsonl.zstd files")
	}
	decomp, err := dshDecompressBytes(restoredV3)
	if err != nil || !bytes.Contains(decomp, []byte("DSH Family Title")) {
		t.Fatalf("restored v3 decompression mismatch: err=%v data=%q", err, string(decomp))
	}
}

func TestDshV0NestedToolResult(t *testing.T) {
	cfg := makeTestConfig(t)
	droot := cfg.ProviderPath("dsh")
	v0ID := "session-77777777-aaaa-4bbb-8ccc-000000000007"
	v0Dir := filepath.Join(droot, "sessions", "--home-user-v0", v0ID)
	writeDshMultiframe(t, filepath.Join(v0Dir, "session.jsonl.zstd"), []map[string]any{
		{"type": "session", "version": 0, "id": v0ID, "createdAt": testOldTSMs, "cwd": "/home/user/v0", "origin": "main"},
		{
			"type": "assistant/message", "seq": 1, "time": testOldTSMs + 100,
			"data": map[string]any{
				"message": map[string]any{
					"role":    "assistant",
					"content": []any{map[string]any{"type": "tool-call", "id": "tc_v0", "name": "bash", "arguments": `{"command":"ls"}`}},
				},
			},
		},
		{
			"type": "tool/result", "seq": 2, "time": testOldTSMs + 200,
			"data": map[string]any{
				"message": map[string]any{
					"role": "tool",
					"content": []any{
						map[string]any{
							"type": "tool-result", "toolCallId": "tc_v0",
							"content": []any{map[string]any{"type": "text", "text": "V0_NESTED_OUT"}},
						},
					},
				},
			},
		},
	})
	ageTree(t, droot, testOldMtime)

	plan, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"dsh"}})
	if err != nil || len(plan.Items) != 1 {
		t.Fatalf("plan dsh v0 failed: %+v err=%v", plan, err)
	}
	res, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        plan,
		ArchiveRoot: filepath.Join(t.TempDir(), "arch-v0"),
		PurgeSource: false,
	})
	if err != nil || res.ArchivedCount != 1 {
		t.Fatalf("RunArchive dsh v0 failed: %+v err=%v", res, err)
	}
	msgs, err := archive.ReadCanonicalMessages(res.Archived[0].Path, 0, nil)
	if err != nil || len(msgs) != 1 || len(msgs[0].Record.Tools) != 1 || msgs[0].Record.Tools[0].Output != "V0_NESTED_OUT" {
		t.Fatalf("expected V0_NESTED_OUT tool output, got %+v err=%v", msgs, err)
	}
}
