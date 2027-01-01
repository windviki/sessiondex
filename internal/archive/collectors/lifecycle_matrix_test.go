package collectors

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/reader"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/search"
)

// ---------------------------------------------------------------------------
// 1. Comprehensive 8-Agent Full Lifecycle Matrix
//    plan -> run -> verify(deep) -> rebind -> search(storage=archived) ->
//    purge-source -> restore -> delete(scope=live|archive|all)
// ---------------------------------------------------------------------------

type matrixAgentFixture struct {
	agent          string
	rootSID        string
	token          string
	liveCheckPath  string // file/dir that vanishes on purge-source & returns on restore (for SQLite agents we also check DB row!)
	sqliteDBPath   string // non-empty for zcode/opencode
	sqliteRowQuery string // returns count of rootSID in DB
}

func seedMatrixAgent(t *testing.T, cfg *config.Config, agent string) matrixAgentFixture {
	t.Helper()
	switch agent {
	case "claude":
		croot := cfg.ProviderPath("claude")
		sid := "mtx-claude-0001"
		tok := "MTX_CLAUDE_TOKEN_101"
		p := writeSimpleClaudeSession(t, croot, sid, tok, 7200, "/home/user/mtx-claude")
		return matrixAgentFixture{agent: "claude", rootSID: sid, token: tok, liveCheckPath: p}

	case "qoder":
		qroot := cfg.ProviderPath("qoder")
		sid := "mtx-qoder-0002"
		tok := "MTX_QODER_TOKEN_202"
		p := filepath.Join(qroot, "projects", "-home-user-mtx-qoder", sid+".jsonl")
		writeJSONLFile(t, p, []map[string]any{
			{
				"type": "user", "sessionId": sid, "timestamp": "2023-11-14T10:00:00Z",
				"cwd": "/home/user/mtx-qoder", "message": map[string]any{"role": "user", "content": "Prompt " + tok},
			},
			{
				"type": "assistant", "sessionId": sid, "timestamp": "2023-11-14T10:01:00Z",
				"cwd": "/home/user/mtx-qoder", "message": map[string]any{
					"id": "qm1", "role": "assistant", "model": "qoder-model",
					"content": []any{map[string]any{"type": "text", "text": "Reply " + tok}},
				},
			},
		})
		ageTree(t, qroot, testOldMtime)
		return matrixAgentFixture{agent: "qoder", rootSID: sid, token: tok, liveCheckPath: p}

	case "kimi":
		kroot := cfg.ProviderPath("kimi")
		sid := "session_33333333-aaaa-4bbb-8ccc-000000000003"
		tok := "MTX_KIMI_TOKEN_303"
		sdir := filepath.Join(kroot, "sessions", "wd_mtx", sid)
		st, _ := json.Marshal(map[string]any{
			"id": sid, "cwd": "/home/user/mtx-kimi", "title": "Matrix Kimi",
			"createdAt": testOldTSMs, "updatedAt": testOldTSMs + 2000,
			"agents": map[string]any{"main": map[string]any{"homedir": kroot}},
		})
		writeBytesFile(t, filepath.Join(sdir, "state.json"), st)
		writeJSONLFile(t, filepath.Join(sdir, "agents", "main", "wire.jsonl"), []map[string]any{
			{
				"type": "agent.message.appended", "agentId": "main", "time": testOldTSMs + 1000,
				"message": map[string]any{
					"createdAt": testOldTSMs + 1000,
					"message":   map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Prompt " + tok}}},
				},
			},
			{
				"type": "agent.message.appended", "agentId": "main", "time": testOldTSMs + 2000,
				"message": map[string]any{
					"createdAt": testOldTSMs + 2000,
					"message":   map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Reply " + tok}}},
				},
			},
		})
		ageTree(t, kroot, testOldMtime)
		return matrixAgentFixture{agent: "kimi", rootSID: sid, token: tok, liveCheckPath: filepath.Join(sdir, "state.json")}

	case "dsh":
		droot := cfg.ProviderPath("dsh")
		uuid := "44444444-aaaa-4bbb-8ccc-000000000004"
		sid := "session-" + uuid
		tok := "MTX_DSH_TOKEN_404"
		sdir := filepath.Join(droot, "sessions", "--home-user-mtx-dsh", sid)
		zfile := filepath.Join(sdir, "session.v4.jsonl.zstd")
		writeDshMultiframe(t, zfile, []map[string]any{
			{"type": "session", "version": 4, "id": uuid, "createdAt": testOldTSMs, "cwd": "/home/user/mtx-dsh", "origin": "main"},
			{"type": "session/title", "seq": 1, "time": testOldTSMs + 100, "data": map[string]any{"title": "Matrix DSH"}},
			{"type": "user/message", "seq": 2, "time": testOldTSMs + 200, "data": map[string]any{"content": []any{map[string]any{"type": "text", "text": "Prompt " + tok}}}},
			{"type": "assistant/message", "seq": 3, "time": testOldTSMs + 300, "data": map[string]any{"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "Reply " + tok}}}}},
		})
		ageTree(t, droot, testOldMtime)
		return matrixAgentFixture{agent: "dsh", rootSID: sid, token: tok, liveCheckPath: zfile}

	case "zcode":
		dbPath := cfg.ProviderPath("zcode")
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			t.Fatal(err)
		}
		sid := "mtx_zcode_0005"
		tok := "MTX_ZCODE_TOKEN_505"
		db, err := OpenSQLiteReadWrite(dbPath, 5000)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`
			PRAGMA journal_mode = WAL;
			PRAGMA foreign_keys = ON;
			CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER, time_archived INTEGER, time_deleted INTEGER, task_type TEXT DEFAULT 'interactive', parent_id TEXT);
			CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE, time_created INTEGER, data TEXT, sequence INTEGER);
			CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT NOT NULL REFERENCES message(id) ON DELETE CASCADE, session_id TEXT NOT NULL, time_created INTEGER, data TEXT, sequence INTEGER);
		`)
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_, _ = db.Exec("INSERT INTO session(id, directory, title, time_created, time_updated, task_type) VALUES(?, '/home/user/mtx-zcode', 'Matrix ZCode', ?, ?, 'interactive')", sid, testOldTSMs, testOldTSMs+2000)
		_, _ = db.Exec("INSERT INTO message VALUES('zm1', ?, ?, '{\"role\":\"user\"}', 1)", sid, testOldTSMs+1000)
		_, _ = db.Exec("INSERT INTO message VALUES('zm2', ?, ?, '{\"role\":\"assistant\"}', 2)", sid, testOldTSMs+2000)
		_, _ = db.Exec("INSERT INTO part VALUES('zp1', 'zm1', ?, ?, ?, 1)", sid, testOldTSMs+1000, fmt.Sprintf(`{"type":"text","text":"Prompt %s"}`, tok))
		_, _ = db.Exec("INSERT INTO part VALUES('zp2', 'zm2', ?, ?, ?, 1)", sid, testOldTSMs+2000, fmt.Sprintf(`{"type":"text","text":"Reply %s"}`, tok))
		_ = db.Close()
		ageTree(t, filepath.Dir(dbPath), testOldMtime)
		return matrixAgentFixture{
			agent: "zcode", rootSID: sid, token: tok,
			sqliteDBPath:   dbPath,
			sqliteRowQuery: fmt.Sprintf("SELECT COUNT(*) FROM session WHERE id = '%s'", sid),
		}

	case "opencode":
		dbPath := cfg.ProviderPath("opencode")
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			t.Fatal(err)
		}
		sid := "ses_mtx_oc_0006"
		tok := "MTX_OPENCODE_TOKEN_606"
		db, err := OpenSQLiteReadWrite(dbPath, 5000)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`
			PRAGMA journal_mode = WAL;
			PRAGMA foreign_keys = ON;
			CREATE TABLE project (id TEXT PRIMARY KEY, worktree TEXT);
			CREATE TABLE session (id TEXT PRIMARY KEY, project_id TEXT REFERENCES project(id), parent_id TEXT, slug TEXT, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER, time_archived INTEGER);
			CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE, time_created INTEGER, data TEXT);
			CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT NOT NULL REFERENCES message(id) ON DELETE CASCADE, session_id TEXT NOT NULL, data TEXT);
		`)
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_, _ = db.Exec("INSERT INTO project VALUES('p1', '/home/user/mtx-oc')")
		_, _ = db.Exec("INSERT INTO session VALUES(?, 'p1', NULL, 'mtx', '/home/user/mtx-oc', 'Matrix OpenCode', ?, ?, NULL)", sid, testOldTSMs, testOldTSMs+2000)
		_, _ = db.Exec("INSERT INTO message VALUES('om1', ?, ?, '{\"role\":\"user\"}')", sid, testOldTSMs+1000)
		_, _ = db.Exec("INSERT INTO message VALUES('om2', ?, ?, '{\"role\":\"assistant\"}')", sid, testOldTSMs+2000)
		_, _ = db.Exec("INSERT INTO part VALUES('op1', 'om1', ?, ?)", sid, fmt.Sprintf(`{"type":"text","text":"Prompt %s"}`, tok))
		_, _ = db.Exec("INSERT INTO part VALUES('op2', 'om2', ?, ?)", sid, fmt.Sprintf(`{"type":"text","text":"Reply %s"}`, tok))
		_ = db.Close()
		ageTree(t, filepath.Dir(dbPath), testOldMtime)
		return matrixAgentFixture{
			agent: "opencode", rootSID: sid, token: tok,
			sqliteDBPath:   dbPath,
			sqliteRowQuery: fmt.Sprintf("SELECT COUNT(*) FROM session WHERE id = '%s'", sid),
		}

	case "antigravity":
		aroot := cfg.ProviderPath("antigravity")
		sid := "77777777-7777-4777-8777-000000000007"
		tok := "MTX_ANTIGRAVITY_TOKEN_707"
		tr := filepath.Join(aroot, "brain", sid, ".system_generated", "logs", "transcript_full.jsonl")
		writeJSONLFile(t, tr, []map[string]any{
			{"step_index": 0, "source": "USER_EXPLICIT", "type": "USER_INPUT", "created_at": "2023-11-14T10:00:00Z", "content": "<USER_REQUEST>\nPrompt " + tok + "\n</USER_REQUEST>"},
			{"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE", "created_at": "2023-11-14T10:01:00Z", "model": "gemini-test", "content": "Reply " + tok},
		})
		writeTextFile(t, filepath.Join(aroot, "annotations", sid+".pbtxt"), "title:\"Matrix Antigravity\"\n")
		ageTree(t, aroot, testOldMtime)
		return matrixAgentFixture{agent: "antigravity", rootSID: sid, token: tok, liveCheckPath: tr}

	case "copilot":
		croot := cfg.ProviderPath("copilot")
		sid := "88888888-8888-4888-8888-000000000008"
		tok := "MTX_COPILOT_TOKEN_808"
		sdir := filepath.Join(croot, "session-state", sid)
		evFile := filepath.Join(sdir, "events.jsonl")
		writeTextFile(t, filepath.Join(sdir, "workspace.yaml"), fmt.Sprintf(
			"id: %s\ncwd: /home/user/mtx-copilot\nname: Matrix Copilot\ncreated_at: 2023-11-14T10:00:00Z\nupdated_at: 2023-11-14T10:01:00Z\n", sid,
		))
		writeJSONLFile(t, evFile, []map[string]any{
			{"type": "session.start", "timestamp": "2023-11-14T10:00:00Z", "data": map[string]any{"context": map[string]any{"cwd": "/home/user/mtx-copilot"}}},
			{"type": "user.message", "timestamp": "2023-11-14T10:00:10Z", "data": map[string]any{"content": "Prompt " + tok}},
			{"type": "assistant.message", "timestamp": "2023-11-14T10:01:00Z", "data": map[string]any{"content": "Reply " + tok}},
		})
		ageTree(t, croot, testOldMtime)
		return matrixAgentFixture{agent: "copilot", rootSID: sid, token: tok, liveCheckPath: evFile}
	}
	t.Fatalf("unknown agent %q", agent)
	return matrixAgentFixture{}
}

func assertLivePresence(t *testing.T, cfg *config.Config, fx matrixAgentFixture, wantPresent bool) {
	t.Helper()
	if fx.sqliteDBPath != "" {
		db, err := OpenSQLiteReadonly(fx.sqliteDBPath, cfg.CacheDir)
		if err != nil {
			t.Fatalf("%s open sqlite %s: %v", fx.agent, fx.sqliteDBPath, err)
		}
		var cnt int
		err = db.QueryRow(fx.sqliteRowQuery).Scan(&cnt)
		_ = db.Close()
		if err != nil {
			t.Fatalf("%s query %q: %v", fx.agent, fx.sqliteRowQuery, err)
		}
		if wantPresent && cnt != 1 {
			t.Fatalf("%s expected live sqlite row present, got count=%d", fx.agent, cnt)
		}
		if !wantPresent && cnt != 0 {
			t.Fatalf("%s expected live sqlite row purged, got count=%d", fx.agent, cnt)
		}
		return
	}
	exists := isRegularFile(fx.liveCheckPath)
	if exists != wantPresent {
		t.Fatalf("%s live path %s exists=%v, want %v", fx.agent, fx.liveCheckPath, exists, wantPresent)
	}
}

func TestEightAgentFullLifecycleMatrix(t *testing.T) {
	agents := []string{"claude", "qoder", "kimi", "dsh", "zcode", "opencode", "antigravity", "copilot"}

	for _, agent := range agents {
		agent := agent
		t.Run(agent, func(t *testing.T) {
			cfg := makeSQLiteTestConfig(t, true)
			archRoot := filepath.Join(t.TempDir(), "archive-"+agent)
			if _, err := archive.EnsureArchiveRoot(archRoot, &archive.MountOptions{
				Label:   "Matrix-" + agent,
				MountID: "mtx-" + agent,
			}); err != nil {
				t.Fatal(err)
			}
			cfg.ArchiveDir = archRoot
			cfg.ArchiveStoreExcerptCap = 120

			fx := seedMatrixAgent(t, cfg, agent)
			assertLivePresence(t, cfg, fx, true)

			idx, err := index.Open(cfg.IndexPath)
			if err != nil {
				t.Fatal(err)
			}
			defer idx.Close()

			// Step 1: Initial live scan
			if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Only: []string{agent}}); err != nil {
				t.Fatalf("live scan failed: %v", err)
			}
			liveRow, err := idx.GetSession(agent, fx.rootSID)
			if err != nil || liveRow == nil || liveRow.Storage != "live" || liveRow.MsgCount < 2 {
				t.Fatalf("live session not indexed: row=%+v err=%v", liveRow, err)
			}
			msgIDsBefore, err := idx.MessageIDsForSession(liveRow.ID)
			if err != nil || len(msgIDsBefore) < 2 {
				t.Fatalf("expected >=2 indexed messages, got %v err=%v", msgIDsBefore, err)
			}

			// Step 2: PlanArchive
			plan, err := PlanArchive(idx, cfg, PlanArchiveOptions{Agents: []string{agent}})
			if err != nil {
				t.Fatalf("PlanArchive: %v", err)
			}
			if len(plan.Items) != 1 || plan.Items[0].RootSessionID != fx.rootSID || len(plan.SkippedActive) != 0 {
				t.Fatalf("unexpected PlanArchive result: items=%+v skipped=%+v", plan.Items, plan.SkippedActive)
			}

			// Step 3: RunArchive (Phase 1: archive + deep verify + zero-orphan rebind, keep live)
			runRes, err := RunArchive(idx, cfg, RunArchiveOptions{
				Plan:        plan,
				ArchiveRoot: archRoot,
				PurgeSource: false,
			})
			if err != nil || runRes.ArchivedCount != 1 || runRes.PurgedCount != 0 || len(runRes.Failed) != 0 {
				t.Fatalf("RunArchive failed: %+v err=%v", runRes, err)
			}
			arcRec := runRes.Archived[0]
			if !arcRec.IndexRebound {
				t.Fatalf("expected IndexRebound=true for %s", agent)
			}

			// Step 4: Independent deep verification & source watermark key check
			vRes, err := archive.VerifyBundle(arcRec.Path, true)
			if err != nil || !vRes.OK {
				t.Fatalf("VerifyBundle(deep=true) failed: %+v err=%v", vRes, err)
			}
			reboundRow, err := idx.GetSession(agent, fx.rootSID)
			if err != nil || reboundRow == nil || reboundRow.Storage != "archive" {
				t.Fatalf("expected session rebound to archive, got %+v err=%v", reboundRow, err)
			}
			sdxURI, _ := archive.MakeSDXURI("mtx-"+agent, arcRec.Relpath)
			if srcRow, serr := idx.GetSource(sdxURI); serr != nil || srcRow == nil || srcRow.SessionKey != agent+":"+fx.rootSID {
				t.Fatalf("rebind SetSource key mismatch: got %+v err=%v, want %q", srcRow, serr, agent+":"+fx.rootSID)
			}

			// Step 5: Search(storage="archived") & deep snippet
			sHits, err := search.SearchSessions(idx, search.SearchOptions{Agents: []string{agent}, Storage: "archived", Limit: 10})
			if err != nil || sHits.Total != 1 || sHits.Items[0].SessionID != fx.rootSID {
				t.Fatalf("SearchSessions(archived) failed: %+v err=%v", sHits, err)
			}
			mHits, err := search.SearchMessages(idx, search.SearchOptions{
				Query: fx.token, Agents: []string{agent}, Storage: "archived",
				ContextText: reader.ContextTextFunc(cfg),
			})
			if err != nil || mHits.Total < 1 || !strings.Contains(mHits.Items[0].Snippet, fx.token) {
				t.Fatalf("SearchMessages(archived) failed: %+v err=%v", mHits, err)
			}

			// Step 6: Deferred PurgeSourcesForBatch (Phase 2) -> live gone, archive still readable!
			purgeRes, err := PurgeSourcesForBatch(idx, cfg, runRes.BatchID, PurgeBatchOptions{ArchiveRoot: archRoot})
			if err != nil || purgeRes.PurgedCount != 1 || len(purgeRes.Errors) != 0 {
				t.Fatalf("PurgeSourcesForBatch failed: %+v err=%v", purgeRes, err)
			}
			assertLivePresence(t, cfg, fx, false)

			readArc, err := reader.ReadSessionMessages(idx, cfg, agent, fx.rootSID, reader.ReadSessionOptions{})
			if err != nil || readArc == nil || readArc.Total < 2 {
				t.Fatalf("ReadSessionMessages from .sdx after purge failed: %+v err=%v", readArc, err)
			}

			// Step 7: PlanRestore + RestoreSession -> live restored!
			rPlan, err := PlanRestore(idx, cfg, agent, fx.rootSID, RestoreOptions{})
			if err != nil || !rPlan.Restorable || rPlan.HasLive {
				t.Fatalf("PlanRestore failed: %+v err=%v", rPlan, err)
			}
			rRes, err := RestoreSession(idx, cfg, agent, fx.rootSID, RestoreOptions{})
			if err != nil || rRes.RootSessionID != fx.rootSID {
				t.Fatalf("RestoreSession failed: %+v err=%v", rRes, err)
			}
			assertLivePresence(t, cfg, fx, true)

			// Step 8: DeleteSessions matrix (DryRun -> scope=live -> restore -> scope=archive -> re-archive -> scope=all)
			// 8a. DryRun leaves both intact
			dryDel, err := DeleteSessions(idx, cfg, DeleteOptions{
				Agents: []string{agent}, SessionIDs: []string{fx.rootSID}, Scope: "all", DryRun: true,
				Archive: ArchiveOptions{ActiveGraceSeconds: IntPtr(0)},
			})
			if err != nil || !dryDel.DryRun || dryDel.Plan == nil || len(dryDel.Plan.Items) != 1 {
				t.Fatalf("DeleteSessions(DryRun) failed: %+v err=%v", dryDel, err)
			}
			assertLivePresence(t, cfg, fx, true)
			if !isRegularFile(arcRec.Path) {
				t.Fatal("DryRun deleted archive bundle!")
			}

			// 8b. scope="live" deletes live copy, keeps .sdx and archive index row!
			delLive, err := DeleteSessions(idx, cfg, DeleteOptions{
				Agents: []string{agent}, SessionIDs: []string{fx.rootSID}, Scope: "live",
				Archive: ArchiveOptions{ActiveGraceSeconds: IntPtr(0)},
			})
			if err != nil || delLive.DeletedCount != 1 || delLive.Deleted[0].SurvivingStorage != "archive" {
				t.Fatalf("DeleteSessions(scope=live) failed: %+v err=%v", delLive, err)
			}
			assertLivePresence(t, cfg, fx, false)
			if !isRegularFile(arcRec.Path) {
				t.Fatal("scope=live deleted archive bundle!")
			}
			if row, _ := idx.GetSession(agent, fx.rootSID); row == nil || row.Storage != "archive" {
				t.Fatalf("expected surviving archive index row after scope=live, got %+v", row)
			}

			// Restore live again so we can test scope="archive" (surviving live copy)!
			if _, err := RestoreSession(idx, cfg, agent, fx.rootSID, RestoreOptions{Force: true}); err != nil {
				t.Fatalf("second RestoreSession failed: %v", err)
			}
			assertLivePresence(t, cfg, fx, true)

			// 8c. scope="archive" deletes .sdx, keeps live copy and flips index back to "live"!
			delArch, err := DeleteSessions(idx, cfg, DeleteOptions{
				Agents: []string{agent}, SessionIDs: []string{fx.rootSID}, Scope: "archive",
				Archive: ArchiveOptions{ActiveGraceSeconds: IntPtr(0)},
			})
			if err != nil || delArch.DeletedCount != 1 || delArch.Deleted[0].SurvivingStorage != "live" {
				t.Fatalf("DeleteSessions(scope=archive) failed: %+v err=%v", delArch, err)
			}
			if pathExistsAny(arcRec.Path) {
				t.Fatal("scope=archive did not remove .sdx bundle")
			}
			assertLivePresence(t, cfg, fx, true)
			if row, _ := idx.GetSession(agent, fx.rootSID); row == nil || row.Storage != "live" {
				t.Fatalf("expected surviving live index row after scope=archive, got %+v", row)
			}

			// Re-archive without purge, then delete scope="all" -> both live & archive + index gone!
			runRes2, err := RunArchive(idx, cfg, RunArchiveOptions{
				PlanOptions: PlanArchiveOptions{
					Agents:  []string{agent},
					Archive: ArchiveOptions{ActiveGraceSeconds: IntPtr(0)},
				},
				ArchiveRoot: archRoot,
				PurgeSource: false,
			})
			if err != nil || runRes2.ArchivedCount != 1 {
				t.Fatalf("re-archive failed: %+v err=%v", runRes2, err)
			}
			bundle2 := runRes2.Archived[0].Path
			delAll, err := DeleteSessions(idx, cfg, DeleteOptions{
				Agents: []string{agent}, SessionIDs: []string{fx.rootSID}, Scope: "all",
				Archive: ArchiveOptions{ActiveGraceSeconds: IntPtr(0)},
			})
			if err != nil || delAll.DeletedCount != 1 || !delAll.Deleted[0].LiveDeleted || !delAll.Deleted[0].ArchiveDeleted {
				t.Fatalf("DeleteSessions(scope=all) failed: %+v err=%v", delAll, err)
			}
			assertLivePresence(t, cfg, fx, false)
			if pathExistsAny(bundle2) {
				t.Fatal("scope=all did not delete .sdx bundle")
			}
			if row, _ := idx.GetSession(agent, fx.rootSID); row != nil {
				t.Fatalf("expected index row deleted after scope=all, got %+v", row)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 2. Python test_session_management.py #2:
//    test_sqlite_zcode_delete_tree_and_prune_ghost_sessions
// ---------------------------------------------------------------------------

func TestSQLiteZCodeDeleteTreeByChildAndPruneGhostSessions(t *testing.T) {
	cfg := makeSQLiteTestConfig(t, true)
	dbPath := cfg.ProviderPath("zcode")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	oldMs := time.Now().Add(-2 * time.Hour).UnixMilli()

	db, err := OpenSQLiteReadWrite(dbPath, 5000)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		PRAGMA journal_mode = WAL;
		PRAGMA foreign_keys = ON;
		CREATE TABLE session (
			id TEXT PRIMARY KEY,
			directory TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			task_type TEXT DEFAULT 'main',
			parent_id TEXT DEFAULT '',
			time_created INTEGER NOT NULL DEFAULT 0,
			time_updated INTEGER NOT NULL DEFAULT 0,
			time_deleted INTEGER DEFAULT NULL
		);
		CREATE TABLE message (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
			time_created INTEGER NOT NULL DEFAULT 0,
			data TEXT NOT NULL DEFAULT '{}'
		);
		CREATE TABLE part (
			id TEXT PRIMARY KEY,
			message_id TEXT NOT NULL REFERENCES message(id) ON DELETE CASCADE,
			session_id TEXT NOT NULL,
			sequence INTEGER NOT NULL DEFAULT 0,
			time_created INTEGER NOT NULL DEFAULT 0,
			data TEXT NOT NULL DEFAULT '{}'
		);
	`)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	seeds := []struct{ sid, cwd, title, ttype, pid string }{
		{"z_root_1", "/tmp/proj", "Root Tree 1", "main", ""},
		{"z_sub_1", "/tmp/proj", "Child Subagent", "subagent_child", "z_root_1"},
		{"z_keep_2", "/tmp/proj", "Independent Keep", "main", ""},
	}
	for _, s := range seeds {
		_, _ = db.Exec(
			"INSERT INTO session(id, directory, title, task_type, parent_id, time_created, time_updated) VALUES(?,?,?,?,?,?,?)",
			s.sid, s.cwd, s.title, s.ttype, s.pid, oldMs, oldMs,
		)
		mid := "msg_" + s.sid
		msgData, _ := json.Marshal(map[string]any{"role": "user", "time": map[string]any{"created": oldMs}})
		partData, _ := json.Marshal(map[string]any{"type": "text", "text": "Hello " + s.sid})
		_, _ = db.Exec("INSERT INTO message(id, session_id, time_created, data) VALUES(?,?,?,?)", mid, s.sid, oldMs, string(msgData))
		_, _ = db.Exec("INSERT INTO part(id, message_id, session_id, sequence, time_created, data) VALUES(?,?,?,?,?,?)", "part_"+s.sid, mid, s.sid, 0, oldMs, string(partData))
	}
	_ = db.Close()
	ageTree(t, filepath.Dir(dbPath), testOldMtime)

	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Only: []string{"zcode"}}); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"z_root_1", "z_sub_1", "z_keep_2"} {
		if row, _ := idx.GetSession("zcode", sid); row == nil {
			t.Fatalf("expected %s indexed", sid)
		}
	}

	// Delete via child subagent ID -> deletes entire tree {z_root_1, z_sub_1}, keeps z_keep_2!
	dp, err := PlanDelete(idx, cfg, DeleteOptions{Agents: []string{"zcode"}, SessionIDs: []string{"z_sub_1"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(dp.Items) != 1 || dp.Items[0].RootSessionID != "z_root_1" || !dp.Items[0].IsChildLookup {
		t.Fatalf("unexpected child-lookup DeletePlan: %+v", dp.Items)
	}
	gotIDs := make(map[string]bool)
	for _, s := range dp.Items[0].SessionIDs {
		gotIDs[s] = true
	}
	if len(gotIDs) != 2 || !gotIDs["z_root_1"] || !gotIDs["z_sub_1"] {
		t.Fatalf("expected {z_root_1, z_sub_1}, got %v", dp.Items[0].SessionIDs)
	}

	res, err := DeleteSessions(idx, cfg, DeleteOptions{Plan: dp})
	if err != nil || res.DeletedCount != 1 {
		t.Fatalf("DeleteSessions failed: %+v err=%v", res, err)
	}
	if r, _ := idx.GetSession("zcode", "z_root_1"); r != nil {
		t.Fatal("z_root_1 should be deleted from index")
	}
	if r, _ := idx.GetSession("zcode", "z_sub_1"); r != nil {
		t.Fatal("z_sub_1 should be deleted from index")
	}
	if r, _ := idx.GetSession("zcode", "z_keep_2"); r == nil {
		t.Fatal("z_keep_2 must survive")
	}

	// Verify DB rows actually gone, then externally delete z_keep_2 -> scan(prune=true) leaves NO ghost!
	chk, err := OpenSQLiteReadWrite(dbPath, 5000)
	if err != nil {
		t.Fatal(err)
	}
	var rem []string
	rows, _ := chk.Query("SELECT id FROM session")
	for rows.Next() {
		var s string
		if rows.Scan(&s) == nil {
			rem = append(rem, s)
		}
	}
	_ = rows.Close()
	if len(rem) != 1 || rem[0] != "z_keep_2" {
		_ = chk.Close()
		t.Fatalf("expected only [z_keep_2] in DB, got %v", rem)
	}
	_, _ = chk.Exec("PRAGMA foreign_keys = ON")
	_, _ = chk.Exec("DELETE FROM session WHERE id = 'z_keep_2'")
	_ = chk.Close()

	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Only: []string{"zcode"}, Prune: true}); err != nil {
		t.Fatal(err)
	}
	if r, _ := idx.GetSession("zcode", "z_keep_2"); r != nil {
		t.Fatalf("ghost session z_keep_2 remained after prune: %+v", r)
	}
}

// ---------------------------------------------------------------------------
// 3. Targeted Regression Tests for All Collector Parity Fixes & Edge Cases
// ---------------------------------------------------------------------------

func TestAuditParityFixesCollectors(t *testing.T) {
	t.Run("ArchiveOptionsFromConfig", func(t *testing.T) {
		cfg := makeTestConfig(t)
		cfg.ArchiveIncludeAntigravityDB = true
		cfg.ArchiveIncludeOpenCodeEvents = true
		cfg.ArchiveIncludeKimiServerEvents = true
		cfg.ArchiveCompressionLevel = 9
		cfg.ArchiveFrameTargetKB = 512
		opts := ArchiveOptionsFromConfig(cfg)
		if !opts.IncludeAntigravityDB || !opts.IncludeOpenCodeEvents || !opts.IncludeKimiServerEvents ||
			opts.CompressionLevel != 9 || opts.FrameTargetKB != 512 || opts.EffectiveGraceSeconds() != DefaultActiveGraceSeconds {
			t.Fatalf("ArchiveOptionsFromConfig mismatch: %+v", opts)
		}
		def := ArchiveOptionsFromConfig(nil)
		if def.CompressionLevel != DefaultCompressionLevel || def.FrameTargetKB != DefaultFrameTargetKB {
			t.Fatalf("ArchiveOptionsFromConfig(nil) mismatch: %+v", def)
		}
	})

	t.Run("RunArchivePropagatesArchiveFlagsWhenPlanNil", func(t *testing.T) {
		cfg := makeTestConfig(t)
		kroot := cfg.ProviderPath("kimi")
		sid := "session_99999999-aaaa-4bbb-8ccc-000000000009"
		sdir := filepath.Join(kroot, "sessions", "wd_prop", sid)
		st, _ := json.Marshal(map[string]any{"id": sid, "cwd": "/tmp/k", "createdAt": testOldTSMs, "updatedAt": testOldTSMs + 1000})
		writeBytesFile(t, filepath.Join(sdir, "state.json"), st)
		writeJSONLFile(t, filepath.Join(sdir, "agents", "main", "wire.jsonl"), []map[string]any{
			{"type": "agent.message.appended", "agentId": "main", "time": testOldTSMs + 500, "message": map[string]any{"createdAt": testOldTSMs + 500, "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "hello"}}}}},
		})
		writeTextFile(t, filepath.Join(kroot, "server", "events", sid+".jsonl"), `{"ev":1}`+"\n")
		ageTree(t, kroot, testOldMtime)

		// ActiveGraceSeconds is nil, Plan is nil, IncludeKimiServerEvents is true on opts.Archive!
		res, err := RunArchive(nil, cfg, RunArchiveOptions{
			PlanOptions: PlanArchiveOptions{Agents: []string{"kimi"}},
			ArchiveRoot: filepath.Join(t.TempDir(), "arch-prop"),
			PurgeSource: false,
			Archive:     ArchiveOptions{IncludeKimiServerEvents: true},
		})
		if err != nil || res.ArchivedCount != 1 {
			t.Fatalf("RunArchive failed: %+v err=%v", res, err)
		}
		rm, err := archive.ReadRawManifest(res.Archived[0].Path)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, e := range rm.Entries {
			if e.Relpath == fmt.Sprintf("server/events/%s.jsonl", sid) {
				found = true
			}
		}
		if !found {
			t.Fatalf("IncludeKimiServerEvents flag was not propagated when Plan==nil and ActiveGraceSeconds==nil")
		}
	})

	t.Run("CopilotCodeServerDiscoveryFallbackTitleAndToolCallRounds", func(t *testing.T) {
		tmp := t.TempDir()
		fakeHome := filepath.Join(tmp, "fakehome")
		t.Setenv("SESSIONDEX_FAKE_HOME", fakeHome)
		t.Setenv("SESSIONDEX_COPILOT_DIR", "")
		t.Setenv("SESSIONDEX_PROVIDERS_DIR", "")
		t.Setenv("ANTIGRAVITY_LS_ADDRESS", "")
		t.Setenv("ANTIGRAVITY_LS_CSRF_TOKEN", "")

		defaultCopilot := config.DefaultProviderPaths(nil)["copilot"]
		cfg := &config.Config{
			IndexPath:  filepath.Join(tmp, "index.sqlite"),
			CacheDir:   filepath.Join(tmp, "cache"),
			ArchiveDir: filepath.Join(tmp, "archive"),
			Providers:  map[string]string{"copilot": defaultCopilot},
		}

		// 1. Put a session in code-server/User AND another in .vscode-server/data/User
		csSID := "1111aaaa-1111-4111-8111-000000000011"
		vsSrvSID := "2222bbbb-2222-4222-8222-000000000022"
		csWs := filepath.Join(fakeHome, ".local", "share", "code-server", "User", "workspaceStorage", "ws1")
		srvWs := filepath.Join(fakeHome, ".vscode-server", "data", "User", "workspaceStorage", "ws2")

		// Session with NO customTitle and NO state.vscdb -> fallback title from user msg,
		// request timestamps drive firstTS/lastTS, AND toolCallId UUID != provider call ID (correlated via toolCallRounds)!
		reqTS := testOldTSMs + 5000
		respTS := testOldTSMs + 9000
		writeJSONLFile(t, filepath.Join(csWs, "chatSessions", csSID+".jsonl"), []map[string]any{
			{
				"kind": 0,
				"v": map[string]any{
					"version":   3,
					"sessionId": csSID,
					"requests": []any{
						map[string]any{
							"requestId":         "r1",
							"timestamp":         reqTS,
							"responseTimestamp": respTS,
							"modelId":           "copilot/auto",
							"message":           map[string]any{"text": "Explain code-server tool rounds"},
							"response": []any{
								map[string]any{
									"kind":       "toolInvocationSerialized",
									"toolId":     "copilot_readFile",
									"toolCallId": "ui-uuid-9999",
								},
								map[string]any{"value": "Explained."},
							},
						},
					},
				},
			},
			{
				"kind": 1,
				"k":    []any{"requests", 0, "result"},
				"v": map[string]any{
					"metadata": map[string]any{
						"resolvedModel": "claude-sonnet-4.5",
						"toolCallRounds": []any{
							map[string]any{
								"toolCalls": []any{
									map[string]any{"id": "provider_call_abc", "name": "read_file"},
								},
							},
						},
						"toolCallResults": map[string]any{
							"provider_call_abc": map[string]any{"text": "CORRELATED_ROUND_OUTPUT_XYZ"},
						},
					},
				},
			},
		})
		writeTextFile(t, filepath.Join(csWs, "workspace.json"), `{"folder":"file:///home/user/cs-proj"}`)

		writeJSONLFile(t, filepath.Join(srvWs, "chatSessions", vsSrvSID+".jsonl"), []map[string]any{
			{
				"kind": 0,
				"v": map[string]any{
					"version":     3,
					"sessionId":   vsSrvSID,
					"customTitle": "VSCode Server Chat",
					"requests": []any{
						map[string]any{"timestamp": testOldTSMs + 100, "message": map[string]any{"text": "Hi server"}, "response": []any{map[string]any{"value": "Hello"}}},
					},
				},
			},
		})
		ageTree(t, fakeHome, testOldMtime)

		plan, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"copilot"}})
		if err != nil {
			t.Fatal(err)
		}
		bySID := make(map[string]ArchivePlanItem)
		for _, it := range plan.Items {
			bySID[it.RootSessionID] = it
		}
		csItem, okCS := bySID[csSID]
		if !okCS {
			t.Fatalf("code-server session %s not discovered! items=%+v", csSID, plan.Items)
		}
		if _, okSrv := bySID[vsSrvSID]; !okSrv {
			t.Fatalf(".vscode-server session %s not discovered! items=%+v", vsSrvSID, plan.Items)
		}
		if csItem.Title != "Explain code-server tool rounds" {
			t.Fatalf("expected fallback title from user request, got %q", csItem.Title)
		}
		if csItem.FirstTS != reqTS || csItem.LastTS < respTS {
			t.Fatalf("expected request timestamps (%d..%d), got (%d..%d)", reqTS, respTS, csItem.FirstTS, csItem.LastTS)
		}

		res, err := RunArchive(nil, cfg, RunArchiveOptions{
			Plan:        plan,
			ArchiveRoot: cfg.ArchiveDir,
			PurgeSource: false,
		})
		if err != nil || res.ArchivedCount != 2 {
			t.Fatalf("RunArchive copilot code-server failed: %+v err=%v", res, err)
		}
		var csBundle string
		for _, a := range res.Archived {
			if a.RootSessionID == csSID {
				csBundle = a.Path
			}
		}
		msgs, err := archive.ReadCanonicalMessages(csBundle, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		foundCorrelated := false
		for _, m := range msgs {
			if m.Record.Role == "assistant" {
				if m.Record.Model != "claude-sonnet-4.5" {
					t.Fatalf("expected resolvedModel claude-sonnet-4.5, got %q", m.Record.Model)
				}
				for _, tc := range m.Record.Tools {
					if tc.Output == "CORRELATED_ROUND_OUTPUT_XYZ" {
						foundCorrelated = true
					}
				}
			}
		}
		if !foundCorrelated {
			t.Fatalf("toolCallRounds Pass 2 correlation failed to hydrate tool output: %+v", msgs)
		}
	})

	t.Run("UnsafeSessionIDGuardInQoderAndKimiPurgeTrees", func(t *testing.T) {
		cfg := makeTestConfig(t)
		qRoot := cfg.ProviderPath("qoder")
		kRoot := cfg.ProviderPath("kimi")
		sentinelQ := filepath.Join(qRoot, "projects", "keep.txt")
		sentinelK := filepath.Join(kRoot, "server", "events", "keep.txt")
		writeTextFile(t, sentinelQ, "keep")
		writeTextFile(t, sentinelK, "keep")

		qa := NewQoderArchiver(cfg)
		ka := NewKimiArchiver(cfg)
		badIDs := []string{"", ".", "..", "../escape", "a/b", `a\b`}
		items := make([]ArchivePlanItem, len(badIDs))
		for i, bad := range badIDs {
			items[i] = ArchivePlanItem{RootSessionID: bad}
		}
		qRes, err := qa.PurgeTrees(items, ArchiveOptions{ActiveGraceSeconds: IntPtr(0)})
		if err != nil || len(qRes.PurgedRootIDs) != 0 || len(qRes.Skipped) != len(badIDs) {
			t.Fatalf("Qoder unsafe SID guard failed: %+v err=%v", qRes, err)
		}
		kRes, err := ka.PurgeTrees(items, ArchiveOptions{ActiveGraceSeconds: IntPtr(0)})
		if err != nil || len(kRes.PurgedRootIDs) != 0 || len(kRes.Skipped) != len(badIDs) {
			t.Fatalf("Kimi unsafe SID guard failed: %+v err=%v", kRes, err)
		}
		if !isRegularFile(sentinelQ) || !isRegularFile(sentinelK) {
			t.Fatal("unsafe SID purge touched sentinel files!")
		}
	})

	t.Run("DeleteOlderThanDaysRescanHookAndCorruptBundleRestoreRefusal", func(t *testing.T) {
		cfg := makeTestConfig(t)
		archDir := filepath.Join(t.TempDir(), "arch-edge")
		if _, err := archive.EnsureArchiveRoot(archDir, &archive.MountOptions{Label: "Edge", MountID: "edge-1"}); err != nil {
			t.Fatal(err)
		}
		cfg.ArchiveDir = archDir
		croot := cfg.ProviderPath("claude")

		// One very old session (2023) and one recent session (yesterday)
		oldSID := "edge-old-1"
		newSID := "edge-new-2"
		writeSimpleClaudeSession(t, croot, oldSID, "OLD", 7200, "")
		pNew := filepath.Join(croot, "projects", "-tmp-demo", newSID+".jsonl")
		recentISO := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)
		writeJSONLFile(t, pNew, []map[string]any{
			{"type": "user", "timestamp": recentISO, "cwd": "/tmp/demo", "message": map[string]any{"role": "user", "content": "Recent msg"}},
		})
		yest := time.Now().Add(-24 * time.Hour)
		_ = os.Chtimes(pNew, yest, yest)

		idx, err := index.Open(cfg.IndexPath)
		if err != nil {
			t.Fatal(err)
		}
		defer idx.Close()
		indexLiveClaudeSessions(t, idx, croot)

		// Delete OlderThanDays=30 deletes ONLY oldSID, keeping newSID!
		delRes, err := DeleteSessions(idx, cfg, DeleteOptions{
			Agents:        []string{"claude"},
			OlderThanDays: Float64Ptr(30),
			Archive:       ArchiveOptions{ActiveGraceSeconds: IntPtr(0)},
		})
		if err != nil || delRes.DeletedCount != 1 || delRes.Deleted[0].RootSessionID != oldSID {
			t.Fatalf("DeleteSessions(OlderThanDays=30) unexpected: %+v err=%v", delRes, err)
		}
		if !isRegularFile(pNew) {
			t.Fatal("recent session should survive OlderThanDays=30")
		}

		// Corrupt bundle refusal on RestoreBundleFile!
		corruptSDX := filepath.Join(archDir, "claude", "2023", "11", "corrupt.sdx")
		writeTextFile(t, corruptSDX, "not a valid sdx zip")
		if _, err := RestoreBundleFile(cfg, corruptSDX, RestoreOptions{}); !errors.Is(err, model.ErrArchiveCorrupt) {
			t.Fatalf("expected ErrArchiveCorrupt restoring corrupt .sdx, got %v", err)
		}

		// RescanHook invoked on dual-resident single-side delete!
		runRes, err := RunArchive(idx, cfg, RunArchiveOptions{
			PlanOptions: PlanArchiveOptions{Agents: []string{"claude"}, Archive: ArchiveOptions{ActiveGraceSeconds: IntPtr(0)}},
			ArchiveRoot: archDir,
			PurgeSource: false,
		})
		if err != nil || runRes.ArchivedCount != 1 {
			t.Fatalf("archive newSID failed: %+v err=%v", runRes, err)
		}
		var hookAgents []string
		var hookArchOnly bool
		_, err = DeleteSessions(idx, cfg, DeleteOptions{
			Agents:     []string{"claude"},
			SessionIDs: []string{newSID},
			Scope:      "archive",
			Archive:    ArchiveOptions{ActiveGraceSeconds: IntPtr(0)},
			RescanHook: func(agents []string, archiveOnly bool) error {
				hookAgents = append([]string(nil), agents...)
				hookArchOnly = archiveOnly
				return nil
			},
		})
		if err != nil || len(hookAgents) != 1 || hookAgents[0] != "claude" || hookArchOnly {
			t.Fatalf("expected RescanHook([claude], false), got (%v, %v) err=%v", hookAgents, hookArchOnly, err)
		}
	})
}
