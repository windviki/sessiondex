package collectors

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/model"
)

func makeAgyCLITestConfig(t *testing.T) (*config.Config, string, string) {
	t.Helper()
	cfg := makeTestConfig(t)
	gemDir := filepath.Join(filepath.Dir(cfg.IndexPath), ".gemini")
	cliRoot := filepath.Join(gemDir, "antigravity-cli")
	appRoot := filepath.Join(gemDir, "antigravity")
	cfg.Providers["antigravity"] = cliRoot
	return cfg, cliRoot, appRoot
}

// makeWALSQLiteDB creates a WAL-mode SQLite DB where a second row lives ONLY
// inside the uncheckpointed `-wal` sidecar (verifying BackupSQLiteToFile merges WAL!).
func makeWALSQLiteDB(t *testing.T, dbPath, payload string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := OpenSQLiteReadWrite(dbPath, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		PRAGMA journal_mode = WAL;
		PRAGMA wal_autocheckpoint = 0;
		CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_payload TEXT);
		INSERT INTO steps VALUES (0, 'initial');
		PRAGMA wal_checkpoint(TRUNCATE);
	`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO steps VALUES (1, ?)", payload); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	// Hold a read transaction open while closing writer so SQLite does not checkpoint -wal.
	ro, err := OpenSQLiteReadWrite(dbPath, 5000)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_, _ = ro.Exec("BEGIN")
	var cnt int
	_ = ro.QueryRow("SELECT COUNT(*) FROM steps").Scan(&cnt)
	_ = db.Close()

	walPath := dbPath + "-wal"
	savedDB, err := os.ReadFile(dbPath)
	if err != nil {
		_ = ro.Close()
		t.Fatal(err)
	}
	savedWAL, err := os.ReadFile(walPath)
	if err != nil || len(savedWAL) == 0 {
		_ = ro.Close()
		t.Fatalf("expected non-empty -wal file, err=%v len=%d", err, len(savedWAL))
	}
	_ = ro.Close()
	// Re-write the uncheckpointed db + wal pair so WAL-only row genuinely lives only in -wal!
	if err := os.WriteFile(dbPath, savedDB, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(walPath, savedWAL, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(dbPath + "-shm")
}

func TestAntigravityDualRootChunksHydrationDBWALToggleGuardsWorktreesAndPurge(t *testing.T) {
	cfg, cliRoot, appRoot := makeAgyCLITestConfig(t)

	rootCID := "aaaa1111-1111-4111-8111-000000000001"
	childCID := "aaaa1111-1111-4111-8111-000000000002"

	// Split root across BOTH roots:
	// - .db exists in BOTH roots (duplicate!) with WAL-only row in appRoot!
	// - brain/ lives in cliRoot (split db/brain!)
	appDB := filepath.Join(appRoot, "conversations", rootCID+".db")
	makeWALSQLiteDB(t, appDB, "WAL_ONLY_SECRET_STEP")
	cliDB := filepath.Join(cliRoot, "conversations", rootCID+".db")
	appDBBytes, err := os.ReadFile(appDB)
	if err != nil {
		t.Fatal(err)
	}
	writeBytesFile(t, cliDB, appDBBytes)

	brainRoot := filepath.Join(cliRoot, "brain", rootCID)
	stepOut := filepath.Join(brainRoot, ".system_generated", "steps", "5", "output.txt")
	writeTextFile(t, stepOut, "HYDRATED_FULL_STEP_OUTPUT_12345")

	writeJSONLFile(t, filepath.Join(brainRoot, ".system_generated", "logs", "transcript_full.jsonl"), []map[string]any{
		{
			"step_index": 0, "source": "USER_EXPLICIT", "type": "USER_INPUT",
			"created_at": "2023-11-14T09:00:00Z", "content": "<USER_REQUEST>\nRun benchmark\n</USER_REQUEST>",
		},
		{
			"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE",
			"created_at": "2023-11-14T09:00:02Z", "model": "gemini-test", "thinking": "Running tool",
			"tool_calls": []any{map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "bench"}}},
		},
		{
			"step_index": 2, "source": "MODEL", "type": "GENERIC",
			"created_at": "2023-11-14T09:00:03Z", "content": fmt.Sprintf("Output truncated. Full output at file://%s", filepath.ToSlash(stepOut)),
		},
	})
	// 100% redundant transcript.jsonl & logs/chunks/* (MUST be excluded!).
	writeTextFile(t, filepath.Join(brainRoot, ".system_generated", "logs", "transcript.jsonl"), "{}\n")
	writeTextFile(t, filepath.Join(brainRoot, ".system_generated", "logs", "chunks", "transcript_full", "0.jsonl"), "dup\n")
	// Essential artifacts, scratch (with read-only file!), tasks, media.
	writeTextFile(t, filepath.Join(brainRoot, ".system_generated", "tasks", "bg.log"), "bg log")
	roFile := filepath.Join(brainRoot, "scratch", "readonly.txt")
	writeTextFile(t, roFile, "ro scratch")
	_ = os.Chmod(roFile, 0o444)
	writeTextFile(t, filepath.Join(brainRoot, "report.md"), "# Report")
	writeBytesFile(t, filepath.Join(brainRoot, ".user_uploaded", "pic.png"), []byte("\x89PNGpic"))

	// Git worktree directory that MUST NEVER be deleted by purge!
	wtFile := filepath.Join(appRoot, "worktrees", rootCID, "feature-branch", "README.md")
	writeTextFile(t, wtFile, "KEEP THIS WORKTREE!")

	// Child subagent in appRoot.
	childBrain := filepath.Join(appRoot, "brain", childCID)
	writeJSONLFile(t, filepath.Join(childBrain, ".system_generated", "logs", "transcript_full.jsonl"), []map[string]any{
		{
			"step_index": 0, "source": "SYSTEM", "type": "SYSTEM_MESSAGE",
			"created_at": "2023-11-14T09:01:00Z",
			"content":    fmt.Sprintf("[Message] timestamp=2023-11-14T09:01:00Z sender=%s priority=HIGH content=Subtask", rootCID),
		},
		{
			"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE",
			"created_at": "2023-11-14T09:01:05Z", "content": "Subtask complete",
		},
	})
	writeTextFile(t, filepath.Join(appRoot, "annotations", rootCID+".pbtxt"), "title:\"Benchmark Run\"\narchived: true\n")

	// Stale 0-byte presence lock (NOT flocked -> MUST NOT block!).
	staleLock := filepath.Join(appRoot, "presence", rootCID+".lock")
	writeBytesFile(t, staleLock, []byte{})

	// conversation_summaries.db in appRoot (with binary raw_summary BLOB + FTS + parents).
	sdb := filepath.Join(appRoot, "conversation_summaries.db")
	sconn, err := OpenSQLiteReadWrite(sdb, 5000)
	if err != nil {
		t.Fatal(err)
	}
	_, err = sconn.Exec(`
		CREATE TABLE conversation_summaries (
			conversation_id TEXT PRIMARY KEY,
			title TEXT,
			workspace_uris TEXT,
			parent_conversation_id TEXT,
			status TEXT,
			not_fully_idle INTEGER,
			last_modified_time TEXT,
			agent_name TEXT,
			raw_summary BLOB
		);
		CREATE VIRTUAL TABLE conversations_fts USING fts5(conversation_id UNINDEXED, archived UNINDEXED, title);
		CREATE TABLE conversation_parents (conversation_id TEXT PRIMARY KEY, parent_id TEXT);
	`)
	if err != nil {
		_ = sconn.Close()
		t.Fatal(err)
	}
	rawProto := []byte{0x0a, 0x0b, 'r', 'a', 'w', 'p', 'r', 'o', 't', 'o'}
	if _, err := sconn.Exec(
		"INSERT INTO conversation_summaries VALUES(?,?,?,?,?,?,?,?,?)",
		rootCID, "Benchmark Run", `["file:///home/user/agy"]`, "", "CASCADE_RUN_STATUS_IDLE", 0, "2023-11-14T09:00:03Z", "", rawProto,
	); err != nil {
		_ = sconn.Close()
		t.Fatal(err)
	}
	if _, err := sconn.Exec(
		"INSERT INTO conversation_summaries VALUES(?,?,?,?,?,?,?,?,?)",
		childCID, "", `["file:///home/user/agy"]`, rootCID, "CASCADE_RUN_STATUS_IDLE", 0, "2023-11-14T09:01:05Z", "judge", []byte{0x0c, 0x0d},
	); err != nil {
		_ = sconn.Close()
		t.Fatal(err)
	}
	_, _ = sconn.Exec("INSERT INTO conversations_fts VALUES(?, 1, 'Benchmark Run')", rootCID)
	_, _ = sconn.Exec("INSERT INTO conversation_parents VALUES(?, ?)", childCID, rootCID)
	_ = sconn.Close()

	ageTree(t, cliRoot, testOldMtime)
	ageTree(t, appRoot, testOldMtime)
	// Keep appRoot .db strictly newer than cliRoot duplicate so WAL DB is authoritative!
	newerT := time.Unix(testOldMtime+10, 0)
	_ = os.Chtimes(appDB, newerT, newerT)
	_ = os.Chtimes(appDB+"-wal", newerT, newerT)
	olderT := time.Unix(testOldMtime-100, 0)
	_ = os.Chtimes(cliDB, olderT, olderT)

	// Guard 1: active flock on presence/<id>.lock blocks!
	hp := spawnHelperProcess(t, "flock", staleLock, "LOCKED")
	pLock, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"antigravity"}})
	hp.Stop()
	if err != nil {
		t.Fatal(err)
	}
	if len(pLock.SkippedActive) != 1 {
		t.Fatalf("expected presence flock to block, got %+v", pLock)
	}

	// Guard 2: status == RUNNING or not_fully_idle == 1 blocks!
	updSummary := func(q string, args ...any) {
		c, e := OpenSQLiteReadWrite(sdb, 5000)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = c.Exec(q, args...); e != nil {
			_ = c.Close()
			t.Fatal(e)
		}
		_ = c.Close()
	}
	updSummary("UPDATE conversation_summaries SET status = 'CASCADE_RUN_STATUS_RUNNING' WHERE conversation_id = ?", rootCID)
	if p, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"antigravity"}}); err != nil || len(p.SkippedActive) != 1 {
		t.Fatalf("expected RUNNING status to block, got %+v err=%v", p, err)
	}
	updSummary("UPDATE conversation_summaries SET status = 'CASCADE_RUN_STATUS_IDLE', not_fully_idle = 1 WHERE conversation_id = ?", rootCID)
	if p, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"antigravity"}}); err != nil || len(p.SkippedActive) != 1 {
		t.Fatalf("expected not_fully_idle=1 to block, got %+v err=%v", p, err)
	}
	updSummary("UPDATE conversation_summaries SET not_fully_idle = 0 WHERE conversation_id = ?", rootCID)

	// Default IncludeAntigravityDB=false: unified tree, chunks excluded, step output hydrated, NO .db!
	planDef, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"antigravity"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(planDef.Items) != 1 || planDef.Items[0].RootSessionID != rootCID || len(planDef.Items[0].SessionIDs) != 2 || !planDef.Items[0].NativeArchived {
		t.Fatalf("unexpected default antigravity plan: %+v", planDef.Items)
	}

	resNoDB, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        planDef,
		ArchiveRoot: filepath.Join(t.TempDir(), "arch-nodb"),
		PurgeSource: false,
	})
	if err != nil || resNoDB.ArchivedCount != 1 {
		t.Fatalf("RunArchive(no db) failed: res=%+v err=%v", resNoDB, err)
	}
	bNoDB := resNoDB.Archived[0].Path
	mNoDB, err := archive.ReadManifest(bNoDB)
	if err != nil {
		t.Fatal(err)
	}
	if mNoDB.RawSummary.IncludeNativeDB {
		t.Fatalf("expected IncludeNativeDB=false by default")
	}
	rmNoDB, err := archive.ReadRawManifest(bNoDB)
	if err != nil {
		t.Fatal(err)
	}
	relsNoDB := make(map[string]bool)
	for _, e := range rmNoDB.Entries {
		relsNoDB[e.Relpath] = true
		if strings.Contains(e.Relpath, "logs/chunks/") {
			t.Fatalf("redundant chunks leaked into bundle: %s", e.Relpath)
		}
	}
	if relsNoDB["conversations/"+rootCID+".db"] {
		t.Fatal("conversations/*.db must NOT be included when IncludeAntigravityDB=false")
	}
	if relsNoDB["brain/"+rootCID+"/.system_generated/logs/transcript.jsonl"] {
		t.Fatal("redundant transcript.jsonl must be excluded when transcript_full.jsonl exists")
	}
	for _, wantRel := range []string{
		"brain/" + rootCID + "/.system_generated/logs/transcript_full.jsonl",
		"brain/" + rootCID + "/.system_generated/steps/5/output.txt",
		"brain/" + rootCID + "/report.md",
		"annotations/" + rootCID + ".pbtxt",
	} {
		if !relsNoDB[wantRel] {
			t.Fatalf("missing expected raw relpath %q in %v", wantRel, relsNoDB)
		}
	}

	// Verify canonical hydration of truncated tool output!
	msgs, err := archive.ReadCanonicalMessages(bNoDB, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	foundHydrated := false
	for _, m := range msgs {
		for _, tc := range m.Record.Tools {
			if tc.Output == "HYDRATED_FULL_STEP_OUTPUT_12345" {
				foundHydrated = true
			}
		}
	}
	if !foundHydrated {
		t.Fatalf("expected hydrated step output in canonical messages, got %+v", msgs)
	}

	// With IncludeAntigravityDB=true: merges -wal via BackupSQLiteToFile!
	optsDB := DefaultArchiveOptions()
	optsDB.IncludeAntigravityDB = true
	planDB, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"antigravity"}, Archive: optsDB})
	if err != nil {
		t.Fatal(err)
	}
	resDB, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        planDB,
		ArchiveRoot: filepath.Join(t.TempDir(), "arch-withdb"),
		PurgeSource: true,
		Archive:     optsDB,
	})
	if err != nil || resDB.PurgedCount != 1 {
		t.Fatalf("RunArchive(with db + purge) failed: res=%+v err=%v", resDB, err)
	}
	bDB := resDB.Archived[0].Path
	mDB, err := archive.ReadManifest(bDB)
	if err != nil || !mDB.RawSummary.IncludeNativeDB {
		t.Fatalf("expected IncludeNativeDB=true, got %+v err=%v", mDB, err)
	}

	// Offline purge cleaned BOTH roots (including read-only file!) & all 3 summaries DB tables,
	// AND preserved git worktrees/!
	for _, gone := range []string{appDB, cliDB, brainRoot, childBrain, staleLock} {
		if pathExistsAny(gone) {
			t.Fatalf("expected %s purged", gone)
		}
	}
	if gotWT, err := os.ReadFile(wtFile); err != nil || string(gotWT) != "KEEP THIS WORKTREE!" {
		t.Fatalf("git worktree MUST survive purge! err=%v got=%q", err, string(gotWT))
	}
	sChk, err := OpenSQLiteReadonly(sdb, cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"conversation_summaries", "conversations_fts", "conversation_parents"} {
		var cnt int
		if err := sChk.QueryRow("SELECT COUNT(*) FROM " + tbl).Scan(&cnt); err != nil || cnt != 0 {
			_ = sChk.Close()
			t.Fatalf("%s count = %d err=%v, want 0", tbl, cnt, err)
		}
	}
	_ = sChk.Close()

	// Restore and verify WAL-only row merged into restored .db AND binary raw_summary preserved!
	rroot := filepath.Join(t.TempDir(), "restored-agy")
	if _, err := RestoreBundleFile(cfg, bDB, RestoreOptions{TargetRoot: rroot}); err != nil {
		t.Fatalf("Antigravity restore failed: %v", err)
	}
	restoredDB := filepath.Join(rroot, "conversations", rootCID+".db")
	if !isRegularFile(restoredDB) {
		t.Fatalf("restored .db missing at %s", restoredDB)
	}
	rConn, err := OpenSQLiteReadonly(restoredDB, cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := rConn.Query("SELECT step_payload FROM steps ORDER BY idx")
	if err != nil {
		_ = rConn.Close()
		t.Fatal(err)
	}
	var payloads []string
	for rows.Next() {
		var p string
		if rows.Scan(&p) == nil {
			payloads = append(payloads, p)
		}
	}
	_ = rows.Close()
	_ = rConn.Close()
	if len(payloads) != 2 || payloads[0] != "initial" || payloads[1] != "WAL_ONLY_SECRET_STEP" {
		t.Fatalf("restored .db payloads = %v, want [initial WAL_ONLY_SECRET_STEP]", payloads)
	}

	rsConn, err := OpenSQLiteReadonly(filepath.Join(rroot, "conversation_summaries.db"), cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var gotBlob []byte
	if err := rsConn.QueryRow("SELECT raw_summary FROM conversation_summaries WHERE conversation_id = ?", rootCID).Scan(&gotBlob); err != nil {
		_ = rsConn.Close()
		t.Fatal(err)
	}
	_ = rsConn.Close()
	if !bytes.Equal(gotBlob, rawProto) {
		t.Fatalf("restored raw_summary BLOB = %x, want %x", gotBlob, rawProto)
	}
}

func TestAntigravityOnlineLSDeleteConversationPath(t *testing.T) {
	var mu sync.Mutex
	var calledPaths []string
	var gotCSRF string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		calledPaths = append(calledPaths, r.URL.Path)
		gotCSRF = r.Header.Get("x-codeium-csrf-token")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	cfg := makeTestConfig(t)
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", srv.URL)
	t.Setenv("ANTIGRAVITY_LS_CSRF_TOKEN", "tok-123")

	aroot := cfg.ProviderPath("antigravity")
	cid := "bbbb2222-2222-4222-8222-000000000001"
	writeJSONLFile(t, filepath.Join(aroot, "brain", cid, ".system_generated", "logs", "transcript_full.jsonl"), []map[string]any{
		{"step_index": 0, "source": "USER_EXPLICIT", "type": "USER_INPUT", "created_at": "2023-11-14T09:00:00Z", "content": "<USER_REQUEST>hi</USER_REQUEST>"},
	})
	ageTree(t, aroot, testOldMtime)

	res, err := RunArchive(nil, cfg, RunArchiveOptions{
		PlanOptions: PlanArchiveOptions{Agents: []string{"antigravity"}},
		ArchiveRoot: filepath.Join(t.TempDir(), "arch-ls"),
		PurgeSource: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.PurgedCount != 1 {
		t.Fatalf("expected PurgedCount=1, got %+v", res)
	}
	mu.Lock()
	paths := append([]string(nil), calledPaths...)
	csrf := gotCSRF
	mu.Unlock()
	if len(paths) == 0 || !strings.Contains(paths[0], "DeleteConversation") || csrf != "tok-123" {
		t.Fatalf("expected LS DeleteConversation POST with CSRF token, got paths=%v csrf=%q", paths, csrf)
	}
	lsIDs, _ := res.PurgeDetails["antigravity"].Extra["ls_deleted_ids"].([]string)
	if len(lsIDs) != 1 || lsIDs[0] != cid {
		t.Fatalf("expected ls_deleted_ids=[%s], got %v", cid, lsIDs)
	}
}

func TestCopilotVSCodeLockRefusalStateVSCDBCleanupEmptyWindowAgentHostAndCLIFKPurge(t *testing.T) {
	cfg := makeTestConfig(t)
	croot := cfg.ProviderPath("copilot")

	// --- A. VS Code Copilot Chat fixture ---
	vsSID := "cccc3333-3333-4333-8333-000000000001"
	wsDir := filepath.Join(croot, "workspaceStorage", "hash46f3")
	chatFile := filepath.Join(wsDir, "chatSessions", vsSID+".jsonl")
	writeJSONLFile(t, chatFile, []map[string]any{
		{
			"kind": 0,
			"v": map[string]any{
				"version":      3,
				"creationDate": testOldTSMs,
				"customTitle":  "VSCode Chat",
				"sessionId":    vsSID,
				"requests": []any{
					map[string]any{
						"requestId": "req1",
						"timestamp": testOldTSMs + 100,
						"modelId":   "copilot/auto",
						"message":   map[string]any{"text": "Read config"},
						"response": []any{
							map[string]any{
								"kind":              "toolInvocationSerialized",
								"toolId":            "copilot_readFile",
								"toolCallId":        "tc_read_1",
								"invocationMessage": map[string]any{"value": "Reading config.toml"},
							},
							map[string]any{"value": "Here is config."},
						},
					},
				},
			},
		},
		// Result patch with PromptElement AST toolCallResults + completionTokens + details model.
		{
			"kind": 1,
			"k":    []any{"requests", 0, "result"},
			"v": map[string]any{
				"details": "Grok Code Fast 1 • 1x",
				"usage":   map[string]any{"promptTokens": 1200, "completionTokens": 340},
				"metadata": map[string]any{
					"toolCallResults": map[string]any{
						"tc_read_1": map[string]any{
							"type":     "node",
							"children": []any{map[string]any{"text": "FULL_TOOL_CALL_RESULT_CONTENT"}},
						},
					},
				},
			},
		},
	})
	writeTextFile(t, filepath.Join(wsDir, "workspace.json"), `{"folder":"file:///home/user/vsproj"}`)
	writeTextFile(t, filepath.Join(wsDir, "meta.json"), `{"id":"hash46f3","name":"vsproj"}`)
	edDir := filepath.Join(wsDir, "chatEditingSessions", vsSID)
	writeTextFile(t, filepath.Join(edDir, "state.json"), `{"version":2}`)
	writeTextFile(t, filepath.Join(edDir, "contents", "da39a3e"), "file snapshot")

	// state.vscdb with archived session + another session that MUST remain!
	vscdb := filepath.Join(wsDir, "state.vscdb")
	vconn, err := OpenSQLiteReadWrite(vscdb, 5000)
	if err != nil {
		t.Fatal(err)
	}
	vIdxBytes, _ := json.Marshal(map[string]any{
		"version": 1,
		"entries": map[string]any{
			vsSID:           map[string]any{"sessionId": vsSID, "title": "VSCode Chat", "isArchived": true, "lastMessageDate": testOldTSMs + 500},
			"keep-other-vs": map[string]any{"sessionId": "keep-other-vs", "title": "Keep"},
		},
	})
	_, err = vconn.Exec("CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)")
	if err != nil {
		_ = vconn.Close()
		t.Fatal(err)
	}
	_, err = vconn.Exec("INSERT INTO ItemTable VALUES('chat.ChatSessionStore.index', ?)", string(vIdxBytes))
	if err != nil {
		_ = vconn.Close()
		t.Fatal(err)
	}
	_ = vconn.Close()

	// agent-host.db in globalStorage + emptyWindowChatSessions JSON session.
	ahDB := filepath.Join(croot, "globalStorage", "agent-host.db")
	if err := os.MkdirAll(filepath.Dir(ahDB), 0o755); err != nil {
		t.Fatal(err)
	}
	aconn, err := OpenSQLiteReadWrite(ahDB, 5000)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = aconn.Exec("CREATE TABLE chats_v2 (chat_id TEXT PRIMARY KEY, archived INTEGER)")
	_, _ = aconn.Exec("INSERT INTO chats_v2 VALUES(?, 1)", "chat://"+vsSID)
	_, _ = aconn.Exec("INSERT INTO chats_v2 VALUES('chat://keep-other-vs', 0)")
	_ = aconn.Close()

	emptySID := "eeee5555-5555-4555-8555-000000000003"
	emptyChat := filepath.Join(croot, "globalStorage", "emptyWindowChatSessions", emptySID+".json")
	emptyDoc, _ := json.Marshal(map[string]any{
		"sessionId":    emptySID,
		"creationDate": testOldTSMs,
		"customTitle":  "Empty Window Chat",
		"requests": []any{
			map[string]any{
				"timestamp": testOldTSMs + 50,
				"message":   map[string]any{"text": "Hello empty window"},
				"response":  []any{map[string]any{"value": "Hi from empty window"}},
			},
		},
	})
	writeBytesFile(t, emptyChat, emptyDoc)

	// --- B. Copilot CLI fixture ---
	cliSID := "dddd4444-4444-4444-8444-000000000002"
	sdir := filepath.Join(croot, "session-state", cliSID)
	writeTextFile(t, filepath.Join(sdir, "checkpoints", "1-init.md"), "# Checkpoint 1")
	writeTextFile(t, filepath.Join(sdir, "files", "note.txt"), "cli file")
	writeTextFile(t, filepath.Join(sdir, "rewind-file-snapshots", "snap.bak"), "old")
	writeTextFile(t, filepath.Join(sdir, "research", "findings.md"), "research")
	writeTextFile(t, filepath.Join(sdir, "workspace.yaml"), fmt.Sprintf(
		"id: %s\ncwd: /home/user/cli-proj\nname: CLI Session\ncreated_at: 2023-11-14T10:00:00Z\nupdated_at: 2023-11-14T10:05:00Z\n",
		cliSID,
	))
	writeJSONLFile(t, filepath.Join(sdir, "events.jsonl"), []map[string]any{
		{"type": "session.start", "timestamp": "2023-11-14T10:00:00Z", "data": map[string]any{"context": map[string]any{"cwd": "/home/user/cli-proj"}}},
		{"type": "user.message", "timestamp": "2023-11-14T10:00:01Z", "data": map[string]any{"content": "Help me"}},
		{"type": "assistant.message", "timestamp": "2023-11-14T10:00:02Z", "data": map[string]any{"content": "Sure!"}},
	})

	// session-store.db with strict FKs!
	storeDB := filepath.Join(croot, "session-store.db")
	sconn, err := OpenSQLiteReadWrite(storeDB, 5000)
	if err != nil {
		t.Fatal(err)
	}
	_, err = sconn.Exec(`
		PRAGMA foreign_keys = ON;
		CREATE TABLE sessions (id TEXT PRIMARY KEY, cwd TEXT, summary TEXT);
		CREATE TABLE turns (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL REFERENCES sessions(id), turn_index INTEGER, user_message TEXT);
		CREATE TABLE checkpoints (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL REFERENCES sessions(id), checkpoint_number INTEGER, title TEXT);
		CREATE TABLE session_files (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL REFERENCES sessions(id), file_path TEXT);
		CREATE TABLE session_refs (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL REFERENCES sessions(id), ref_type TEXT, ref_value TEXT);
		CREATE VIRTUAL TABLE search_index USING fts5(content, session_id UNINDEXED);
	`)
	if err != nil {
		_ = sconn.Close()
		t.Fatal(err)
	}
	_, _ = sconn.Exec("INSERT INTO sessions VALUES(?, '/home/user/cli-proj', 'CLI Session')", cliSID)
	_, _ = sconn.Exec("INSERT INTO sessions VALUES('other-cli', '/home/user/other', 'Other')")
	_, _ = sconn.Exec("INSERT INTO turns(session_id, turn_index, user_message) VALUES(?, 0, 'Help me')", cliSID)
	_, _ = sconn.Exec("INSERT INTO checkpoints(session_id, checkpoint_number, title) VALUES(?, 1, 'Init')", cliSID)
	_, _ = sconn.Exec("INSERT INTO session_files(session_id, file_path) VALUES(?, 'a.py')", cliSID)
	_, _ = sconn.Exec("INSERT INTO session_refs(session_id, ref_type, ref_value) VALUES(?, 'pr', '12')", cliSID)
	_, _ = sconn.Exec("INSERT INTO search_index VALUES('Help me', ?)", cliSID)
	_ = sconn.Close()

	ageTree(t, croot, testOldMtime)

	// Guard 1: VS Code vscode.lock refuses archiving/mutation of state.vscdb!
	vlock := filepath.Join(wsDir, "vscode.lock")
	writeBytesFile(t, vlock, []byte{})
	// Guard 2: Copilot CLI ide/*.lock with live PID refuses CLI session!
	ilock := filepath.Join(croot, "ide", "ide1.lock")
	writeTextFile(t, ilock, fmt.Sprintf(`{"pid":%d}`, os.Getpid()))

	pLocked, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"copilot"}})
	if err != nil {
		t.Fatal(err)
	}
	// vsSID and cliSID skipped; emptySID has no lock so it is eligible.
	skippedIDs := make(map[string]bool)
	for _, s := range pLocked.SkippedActive {
		skippedIDs[s.RootSessionID] = true
	}
	if !skippedIDs[vsSID] || !skippedIDs[cliSID] {
		t.Fatalf("expected vsSID and cliSID skipped by locks, got %+v", pLocked.SkippedActive)
	}

	// Dead PID in vscode.lock is treated as stale lock (does NOT block).
	writeTextFile(t, vlock, "999999999")
	_ = os.Remove(ilock)

	// Open-FD guard on session-store.db (Linux).
	if runtime.GOOS == "linux" {
		hp := spawnHelperProcess(t, "openfd", storeDB, "OPENED")
		pFD, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"copilot"}, SessionIDs: []string{cliSID}})
		hp.Stop()
		if err != nil {
			t.Fatal(err)
		}
		if len(pFD.SkippedActive) != 1 || !strings.Contains(pFD.SkippedActive[0].ActiveReason, "session-store.db") {
			t.Fatalf("expected session-store.db open-FD guard, got %+v", pFD.SkippedActive)
		}
	}

	// Unlock both -> plan, archive, purge all 3 (VS Code workspace, emptyWindow, CLI)!
	_ = os.Remove(vlock)
	plan, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"copilot"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 3 {
		t.Fatalf("expected 3 copilot items (vscode + emptyWindow + cli), got %+v", plan.Items)
	}

	archiveRoot := filepath.Join(t.TempDir(), "archive-copilot")
	res, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        plan,
		ArchiveRoot: archiveRoot,
		PurgeSource: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ArchivedCount != 3 || res.PurgedCount != 3 {
		t.Fatalf("expected 3 archived & 3 purged, got %+v", res)
	}

	bundlesByRoot := make(map[string]string)
	for _, arc := range res.Archived {
		bundlesByRoot[arc.RootSessionID] = arc.Path
	}

	// Verify VS Code canonical enrichment (toolCallResults + resolved model + completionTokens!).
	vsMsgs, err := archive.ReadCanonicalMessages(bundlesByRoot[vsSID], 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	var asst *model.MessageRecord
	for i := range vsMsgs {
		if vsMsgs[i].Record.Role == "assistant" {
			asst = &vsMsgs[i].Record
			break
		}
	}
	if asst == nil || len(asst.Tools) != 1 || asst.Tools[0].Output != "FULL_TOOL_CALL_RESULT_CONTENT" {
		t.Fatalf("expected enriched VS Code tool output, got %+v", asst)
	}
	if asst.Model != "Grok Code Fast 1" {
		t.Fatalf("resolved model = %q, want 'Grok Code Fast 1'", asst.Model)
	}
	if asst.Usage == nil || asst.Usage.OutputTokens != 340 {
		t.Fatalf("expected OutputTokens=340, got %+v", asst.Usage)
	}

	// Verify VS Code purge: chat & editing deleted, state.vscdb & agent-host.db cleaned, workspace.json/meta.json PRESERVED!
	if pathExistsAny(chatFile) || pathExistsAny(edDir) || pathExistsAny(emptyChat) {
		t.Fatal("expected VS Code chat files and editing dir purged")
	}
	if !isRegularFile(filepath.Join(wsDir, "workspace.json")) || !isRegularFile(filepath.Join(wsDir, "meta.json")) {
		t.Fatal("workspace.json and meta.json MUST be preserved on purge!")
	}
	vChk, err := OpenSQLiteReadonly(vscdb, cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var rawIdx string
	if err := vChk.QueryRow("SELECT value FROM ItemTable WHERE key = 'chat.ChatSessionStore.index'").Scan(&rawIdx); err != nil {
		_ = vChk.Close()
		t.Fatal(err)
	}
	_ = vChk.Close()
	var idxAfter map[string]any
	_ = json.Unmarshal([]byte(rawIdx), &idxAfter)
	entriesAfter, _ := idxAfter["entries"].(map[string]any)
	if len(entriesAfter) != 1 || entriesAfter["keep-other-vs"] == nil {
		t.Fatalf("state.vscdb entries after purge = %v, want only keep-other-vs", entriesAfter)
	}
	aChk, err := OpenSQLiteReadonly(ahDB, cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var ahCount int
	_ = aChk.QueryRow("SELECT COUNT(*) FROM chats_v2").Scan(&ahCount)
	_ = aChk.Close()
	if ahCount != 1 {
		t.Fatalf("agent-host.db remaining rows = %d, want 1", ahCount)
	}

	// Verify CLI purge: session-state/<id> deleted & FK-ordered delete succeeded in session-store.db!
	if pathExistsAny(sdir) {
		t.Fatal("CLI session-state/<id> should be purged")
	}
	sChk, err := OpenSQLiteReadonly(storeDB, cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var remCLI string
	if err := sChk.QueryRow("SELECT id FROM sessions").Scan(&remCLI); err != nil || remCLI != "other-cli" {
		_ = sChk.Close()
		t.Fatalf("remaining CLI session = %q err=%v, want other-cli", remCLI, err)
	}
	for _, tbl := range []string{"turns", "checkpoints", "search_index"} {
		var cnt int
		if err := sChk.QueryRow("SELECT COUNT(*) FROM " + tbl).Scan(&cnt); err != nil || cnt != 0 {
			_ = sChk.Close()
			t.Fatalf("session-store %s count = %d err=%v, want 0", tbl, cnt, err)
		}
	}
	_ = sChk.Close()

	// Restore refusal when vscode.lock is active!
	writeBytesFile(t, vlock, []byte{})
	if _, err := RestoreBundleFile(cfg, bundlesByRoot[vsSID], RestoreOptions{TargetRoot: wsDir}); !errors.Is(err, model.ErrArchiveActiveSession) {
		t.Fatalf("expected ErrArchiveActiveSession restoring VS Code while vscode.lock present, got %v", err)
	}
	_ = os.Remove(vlock)

	// Restore BOTH VS Code & CLI bundles!
	if _, err := RestoreBundleFile(cfg, bundlesByRoot[vsSID], RestoreOptions{TargetRoot: wsDir}); err != nil {
		t.Fatalf("VS Code restore failed: %v", err)
	}
	if !isRegularFile(filepath.Join(wsDir, "chatSessions", vsSID+".jsonl")) ||
		!isRegularFile(filepath.Join(wsDir, "chatEditingSessions", vsSID, "contents", "da39a3e")) {
		t.Fatal("expected VS Code chat and editing files restored")
	}
	vRest, err := OpenSQLiteReadonly(vscdb, cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var rawRest string
	_ = vRest.QueryRow("SELECT value FROM ItemTable WHERE key = 'chat.ChatSessionStore.index'").Scan(&rawRest)
	_ = vRest.Close()
	var idxRest map[string]any
	_ = json.Unmarshal([]byte(rawRest), &idxRest)
	entriesRest, _ := idxRest["entries"].(map[string]any)
	if entriesRest[vsSID] == nil {
		t.Fatalf("expected %s restored into state.vscdb index, got %v", vsSID, entriesRest)
	}

	if _, err := RestoreBundleFile(cfg, bundlesByRoot[cliSID], RestoreOptions{TargetRoot: croot}); err != nil {
		t.Fatalf("CLI restore failed: %v", err)
	}
	if !isRegularFile(filepath.Join(croot, "session-state", cliSID, "checkpoints", "1-init.md")) {
		t.Fatal("expected CLI checkpoints restored")
	}
	sRest, err := OpenSQLiteReadonly(storeDB, cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var sessCnt, turnCnt int
	_ = sRest.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&sessCnt)
	_ = sRest.QueryRow("SELECT COUNT(*) FROM turns WHERE session_id = ?", cliSID).Scan(&turnCnt)
	_ = sRest.Close()
	if sessCnt != 2 || turnCnt != 1 {
		t.Fatalf("CLI session-store restore mismatch: sessions=%d turns=%d", sessCnt, turnCnt)
	}
}
