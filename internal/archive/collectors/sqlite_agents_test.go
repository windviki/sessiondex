package collectors

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/model"
)

func makeSQLiteTestConfig(t *testing.T, zcodeRealLayout bool) *config.Config {
	t.Helper()
	cfg := makeTestConfig(t)
	if zcodeRealLayout {
		agentsRoot := filepath.Dir(cfg.ProviderPath("claude"))
		cfg.Providers["zcode"] = filepath.Join(agentsRoot, "zcode", "cli", "db", "db.sqlite")
	}
	return cfg
}

func buildFullZCodeFixture(t *testing.T, cfg *config.Config) map[string]string {
	t.Helper()
	dbPath := cfg.ProviderPath("zcode")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	cliDir := filepath.Dir(filepath.Dir(dbPath))
	zroot := filepath.Dir(cliDir)

	db, err := OpenSQLiteReadWrite(dbPath, 5000)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		PRAGMA journal_mode = WAL;
		PRAGMA foreign_keys = ON;
		CREATE TABLE session (
			id TEXT PRIMARY KEY,
			directory TEXT,
			title TEXT,
			time_created INTEGER,
			time_updated INTEGER,
			time_archived INTEGER,
			time_deleted INTEGER,
			task_type TEXT DEFAULT 'interactive',
			parent_id TEXT,
			revert TEXT
		);
		CREATE TABLE message (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
			time_created INTEGER,
			data TEXT,
			sequence INTEGER
		);
		CREATE TABLE part (
			id TEXT PRIMARY KEY,
			message_id TEXT NOT NULL REFERENCES message(id) ON DELETE CASCADE,
			session_id TEXT NOT NULL,
			time_created INTEGER,
			data TEXT,
			sequence INTEGER
		);
		CREATE TABLE session_entry (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
			type TEXT,
			data TEXT
		);
		CREATE TABLE todo (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
			content TEXT
		);
		CREATE TABLE input_history (
			id TEXT PRIMARY KEY,
			session_id TEXT,
			attachments TEXT
		);
		CREATE TABLE session_input (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
			status TEXT,
			payload TEXT
		);
		CREATE TABLE session_target (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
			status TEXT
		);
		CREATE TABLE session_runtime_presence (
			session_id TEXT PRIMARY KEY,
			pid INTEGER
		);
		CREATE TABLE session_task_link (
			id TEXT PRIMARY KEY,
			parent_session_id TEXT,
			child_session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE
		);
		CREATE TABLE workflow_run (
			id TEXT PRIMARY KEY,
			parent_session_id TEXT,
			data TEXT
		);
		CREATE TABLE workflow_event (
			id TEXT PRIMARY KEY,
			run_id TEXT NOT NULL REFERENCES workflow_run(id) ON DELETE CASCADE,
			data TEXT
		);
		CREATE TABLE dwf_run (
			id TEXT PRIMARY KEY,
			parent_session_id TEXT,
			data TEXT
		);
		CREATE TABLE session_purge (
			session_id TEXT PRIMARY KEY,
			state TEXT NOT NULL
		);
	`)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	rootSID := "sess_root_z1"
	subSID := "sess_sub_z2"
	wfSID := "sess_wf_z3"
	forkSID := "sess_fork_z4"
	liveSID := "sess_live_z5"
	nowMs := time.Now().UnixMilli()

	// Root + owned subagent + owned workflow_child + INDEPENDENT FORK + unrelated live session.
	sessRows := [][]any{
		{rootSID, "/home/user/zproj", "Root Task", testOldTSMs, testOldTSMs + 1000, "interactive", nil},
		{subSID, "/home/user/zproj", "Sub Task", testOldTSMs + 100, testOldTSMs + 500, "subagent_child", rootSID},
		{wfSID, "/home/user/zproj", "WF Child", testOldTSMs + 200, testOldTSMs + 600, "workflow_child", rootSID},
		{forkSID, "/home/user/zproj", "Independent Fork", testOldTSMs + 300, testOldTSMs + 700, "fork", rootSID},
		{liveSID, "/home/user/zproj", "Live Session", nowMs, nowMs, "interactive", nil},
	}
	for _, r := range sessRows {
		if _, err := db.Exec(
			"INSERT INTO session(id, directory, title, time_created, time_updated, task_type, parent_id) VALUES(?,?,?,?,?,?,?)",
			r...,
		); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	// Also test session_task_link referencing a fork (must still strictly exclude fork!).
	if _, err := db.Exec(
		"INSERT INTO session_task_link(id, parent_session_id, child_session_id) VALUES('lnk_fork', ?, ?)",
		rootSID, forkSID,
	); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	// Hefty payloads on rootSID so VACUUM INTO visibly shrinks db.sqlite, plus reverse sequence check.
	bigBlob := "ZCODE_PAYLOAD_" + strings.Repeat("X", 120_000)
	msgRows := [][]any{
		{"m_root", rootSID, testOldTSMs + 10, `{"role":"user","modelId":"zcode-test-model"}`, 1},
		{"m_sub", subSID, testOldTSMs + 110, `{"role":"assistant"}`, 1},
		{"m_fork", forkSID, testOldTSMs + 310, `{"role":"user"}`, 1},
		{"m_live", liveSID, nowMs, `{"role":"user"}`, 1},
	}
	for _, r := range msgRows {
		if _, err := db.Exec("INSERT INTO message(id, session_id, time_created, data, sequence) VALUES(?,?,?,?,?)", r...); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}

	mustJSON := func(v any) string {
		b, merr := json.Marshal(v)
		if merr != nil {
			t.Fatal(merr)
		}
		return string(b)
	}

	// Deliberately insert p_root_2 before p_root_1 with sequence 2 vs 1 to test sequence ordering.
	partRows := [][]any{
		{"p_root_2", "m_root", rootSID, testOldTSMs + 12, mustJSON(map[string]any{"type": "text", "text": "SECOND_SEQ_" + bigBlob}), 2},
		{"p_root_1", "m_root", rootSID, testOldTSMs + 11, mustJSON(map[string]any{"type": "text", "text": "FIRST_SEQ_" + bigBlob}), 1},
		{"p_sub_1", "m_sub", subSID, testOldTSMs + 111, mustJSON(map[string]any{"type": "text", "text": "sub reply"}), 1},
		{"p_fork_1", "m_fork", forkSID, testOldTSMs + 311, mustJSON(map[string]any{"type": "text", "text": "fork stays!"}), 1},
		// Cross-session reference from liveSID -> zcode-artifact://sess_root_z1/shared.json!
		{"p_live_1", "m_live", liveSID, nowMs, mustJSON(map[string]any{"type": "text", "text": fmt.Sprintf("Ref zcode-artifact://%s/shared.json", rootSID)}), 1},
	}
	for _, r := range partRows {
		if _, err := db.Exec("INSERT INTO part(id, message_id, session_id, time_created, data, sequence) VALUES(?,?,?,?,?,?)", r...); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}

	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{"INSERT INTO input_history VALUES('ih1', ?, '[]')", []any{rootSID}},
		{"INSERT INTO workflow_run VALUES('wfr1', ?, '{}')", []any{rootSID}},
		{"INSERT INTO workflow_event VALUES('wfe1', 'wfr1', '{}')", nil},
		{"INSERT INTO dwf_run VALUES('dwf1', ?, '{}')", []any{rootSID}},
		{"INSERT INTO session_entry VALUES('se1', ?, 'runtime/prompt_snapshot', '{}')", []any{rootSID}},
		{"INSERT INTO todo VALUES('td1', ?, 'ship it')", []any{rootSID}},
	} {
		if _, err := db.Exec(stmt.q, stmt.args...); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	_ = db.Close()

	// tasks-index.sqlite marking rootSID archived=1 (while db.sqlite time_archived stays NULL!).
	tiDB := filepath.Join(zroot, "v2", "tasks-index.sqlite")
	if err := os.MkdirAll(filepath.Dir(tiDB), 0o755); err != nil {
		t.Fatal(err)
	}
	tdb, err := OpenSQLiteReadWrite(tiDB, 5000)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tdb.Exec(`
		PRAGMA journal_mode = WAL;
		CREATE TABLE tasks (task_id TEXT PRIMARY KEY, archived INTEGER, title TEXT);
	`)
	if err != nil {
		_ = tdb.Close()
		t.Fatal(err)
	}
	if _, err := tdb.Exec("INSERT INTO tasks VALUES (?, 1, 'Root Task')", rootSID); err != nil {
		_ = tdb.Close()
		t.Fatal(err)
	}
	if _, err := tdb.Exec("INSERT INTO tasks VALUES (?, 0, 'Independent Fork')", forkSID); err != nil {
		_ = tdb.Close()
		t.Fatal(err)
	}
	_ = tdb.Close()

	// Sibling dirs under cli/: artifacts (1 shared + 1 unreferenced), agents, exec, image-cache, debug, rollout.
	writeTextFile(t, filepath.Join(cliDir, "artifacts", rootSID, "shared.json"), `{"keep":true}`)
	writeTextFile(t, filepath.Join(cliDir, "artifacts", rootSID, "private.json"), `{"purge":true}`)
	writeTextFile(t, filepath.Join(cliDir, "agents", rootSID, "output.txt"), "agent out")
	writeTextFile(t, filepath.Join(cliDir, "exec", rootSID, "call_1-stdout.log"), "stdout")
	writeBytesFile(t, filepath.Join(cliDir, "image-cache", rootSID, "img.png"), []byte("\x89PNGfake"))
	writeTextFile(t, filepath.Join(cliDir, "debug", "model-io-"+rootSID+".jsonl"), "{}\n")
	writeTextFile(t, filepath.Join(cliDir, "rollout", "model-io-"+rootSID+".jsonl"), "{}\n")

	// Cache advisory: v2/repo-snapshot-quarantine-20260918.
	writeBytesFile(t, filepath.Join(zroot, "v2", "repo-snapshot-quarantine-20260918", "snap.tar.gz.enc"), []byte(strings.Repeat("enc", 1024)))

	ageTree(t, zroot, testOldMtime)
	return map[string]string{
		"root": rootSID,
		"sub":  subSID,
		"wf":   wfSID,
		"fork": forkSID,
		"live": liveSID,
	}
}

func TestAllEightAgentsRegisteredViaInit(t *testing.T) {
	got := RegisteredAgents()
	want := []string{"claude", "qoder", "kimi", "dsh", "zcode", "opencode", "antigravity", "copilot"}
	if len(got) < len(want) {
		t.Fatalf("RegisteredAgents() = %v, want all 8 %v", got, want)
	}
	seen := make(map[string]bool, len(got))
	for _, a := range got {
		seen[a] = true
	}
	for _, w := range want {
		if !seen[w] {
			t.Fatalf("agent %q missing from RegisteredAgents() = %v", w, got)
		}
	}
}

func TestZCodeForkExclusionCrossArtifactVacuumIntoGuardsAndRestore(t *testing.T) {
	cfg := makeSQLiteTestConfig(t, true)
	ids := buildFullZCodeFixture(t, cfg)
	dbPath := cfg.ProviderPath("zcode")
	cliDir := filepath.Dir(filepath.Dir(dbPath))
	zroot := filepath.Dir(cliDir)

	execDB := func(q string, args ...any) {
		t.Helper()
		db, err := OpenSQLiteReadWrite(dbPath, 5000)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(q, args...); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_ = db.Close()
	}

	// Guard 1: session_runtime_presence live PID.
	execDB("INSERT INTO session_runtime_presence VALUES(?, ?)", ids["root"], os.Getpid())
	pRP, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"zcode"}, SessionIDs: []string{ids["root"]}})
	if err != nil {
		t.Fatal(err)
	}
	if len(pRP.SkippedActive) != 1 || !strings.Contains(pRP.SkippedActive[0].ActiveReason, "runtime_presence") {
		t.Fatalf("expected runtime_presence active guard, got %+v", pRP.SkippedActive)
	}

	// Guard 2: session_input status='admitted'.
	execDB("DELETE FROM session_runtime_presence")
	execDB("INSERT INTO session_input VALUES('si1', ?, 'admitted', '{}')", ids["root"])
	pSI, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"zcode"}, SessionIDs: []string{ids["root"]}})
	if err != nil {
		t.Fatal(err)
	}
	if len(pSI.SkippedActive) != 1 || !strings.Contains(pSI.SkippedActive[0].ActiveReason, "admitted") {
		t.Fatalf("expected session_input active guard, got %+v", pSI.SkippedActive)
	}

	// Guard 3: session_target status='active'.
	execDB("DELETE FROM session_input")
	execDB("INSERT INTO session_target VALUES('st1', ?, 'active')", ids["root"])
	pST, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"zcode"}, SessionIDs: []string{ids["root"]}})
	if err != nil {
		t.Fatal(err)
	}
	if len(pST.SkippedActive) != 1 || !strings.Contains(pST.SkippedActive[0].ActiveReason, "active") {
		t.Fatalf("expected session_target active guard, got %+v", pST.SkippedActive)
	}
	execDB("DELETE FROM session_target")

	// Guard 4: open FD on db.sqlite (Linux /proc/*/fd check + CheckCacheSafe).
	if runtime.GOOS == "linux" {
		hp := spawnHelperProcess(t, "openfd", dbPath, "OPENED")
		pFD, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"zcode"}, SessionIDs: []string{ids["root"]}})
		if err != nil {
			hp.Stop()
			t.Fatal(err)
		}
		if len(pFD.SkippedActive) != 1 || !strings.Contains(pFD.SkippedActive[0].ActiveReason, "open by live process") {
			hp.Stop()
			t.Fatalf("expected open-FD active guard, got %+v", pFD.SkippedActive)
		}
		// CleanCaches also refuses deleting quarantine cache while db.sqlite is held open!
		ccLocked, cerr := CleanCaches(cfg, CleanCachesOptions{Agents: []string{"zcode"}, DryRun: BoolPtr(false)})
		hp.Stop()
		if cerr != nil || len(ccLocked.Skipped) != 1 {
			t.Fatalf("expected cache skipped while zcode DB open, got %+v err=%v", ccLocked, cerr)
		}
	}

	// Plan all: verify OWNED tree has {root, sub, wf} and STRICTLY EXCLUDES fork!
	planAll, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"zcode"}})
	if err != nil {
		t.Fatal(err)
	}
	foundCache := false
	for _, adv := range planAll.CacheAdvisories {
		if adv.ID == "zcode/v2/repo-snapshot-quarantine-20260918" {
			foundCache = true
		}
	}
	if !foundCache {
		t.Fatalf("expected zcode quarantine cache advisory, got %+v", planAll.CacheAdvisories)
	}

	var rootItem, forkItem *ArchivePlanItem
	for i := range planAll.Items {
		switch planAll.Items[i].RootSessionID {
		case ids["root"]:
			rootItem = &planAll.Items[i]
		case ids["fork"]:
			forkItem = &planAll.Items[i]
		}
	}
	if rootItem == nil || forkItem == nil {
		t.Fatalf("expected both rootItem and independent forkItem, got items=%+v", planAll.Items)
	}
	gotTree := make(map[string]bool)
	for _, s := range rootItem.SessionIDs {
		gotTree[s] = true
	}
	if len(gotTree) != 3 || !gotTree[ids["root"]] || !gotTree[ids["sub"]] || !gotTree[ids["wf"]] || gotTree[ids["fork"]] {
		t.Fatalf("root owned tree = %v, want {root, sub, wf} strictly excluding fork", rootItem.SessionIDs)
	}
	if !rootItem.NativeArchived {
		t.Fatalf("expected rootItem.NativeArchived=true via tasks-index.sqlite")
	}

	// Archive & purge ONLY rootSID (NativeArchivedOnly=true selects root, leaving fork & live untouched!).
	planArch, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"zcode"}, NativeArchivedOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(planArch.Items) != 1 || planArch.Items[0].RootSessionID != ids["root"] {
		t.Fatalf("expected only root in NativeArchivedOnly plan, got %+v", planArch.Items)
	}

	var sizeBefore int64
	if st, err := os.Stat(dbPath); err == nil {
		sizeBefore += st.Size()
	}
	if wst, err := os.Stat(dbPath + "-wal"); err == nil {
		sizeBefore += wst.Size()
	}

	archiveRoot := filepath.Join(t.TempDir(), "archive-zcode")
	res, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        planArch,
		ArchiveRoot: archiveRoot,
		PurgeSource: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ArchivedCount != 1 || res.PurgedCount != 1 || len(res.Failed) != 0 {
		t.Fatalf("unexpected RunArchive result: %+v", res)
	}

	// Verify canonical sequence order & untruncated payload in bundle.
	bundlePath := res.Archived[0].Path
	msgs, err := archive.ReadCanonicalMessages(bundlePath, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || !strings.HasPrefix(msgs[0].Record.Text, "FIRST_SEQ_ZCODE_PAYLOAD_") || !strings.Contains(msgs[0].Record.Text, "SECOND_SEQ_ZCODE_PAYLOAD_") {
		t.Fatalf("canonical message sequence/content mismatch: len=%d", len(msgs))
	}

	// Verify batch VACUUM INTO shrank db.sqlite, re-enabled WAL, left NO session_purge tombstones!
	comp, ok := res.PurgeDetails["zcode"].Extra["db_compaction"].(*SQLiteCompactResult)
	if !ok || !comp.Compacted || comp.BytesAfter >= sizeBefore {
		t.Fatalf("expected db_compaction to shrink DB: before=%d comp=%+v", sizeBefore, comp)
	}

	db, err := OpenSQLiteReadonly(dbPath, cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var jm string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&jm); err != nil || strings.ToLower(jm) != "wal" {
		_ = db.Close()
		t.Fatalf("journal_mode = %q err=%v, want wal", jm, err)
	}
	remRows, err := db.Query("SELECT id FROM session")
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	remSIDs := make(map[string]bool)
	for remRows.Next() {
		var s string
		if err := remRows.Scan(&s); err == nil {
			remSIDs[s] = true
		}
	}
	_ = remRows.Close()
	if len(remSIDs) != 2 || !remSIDs[ids["fork"]] || !remSIDs[ids["live"]] {
		_ = db.Close()
		t.Fatalf("remaining sessions = %v, want {fork, live}", remSIDs)
	}
	for _, tbl := range []string{"input_history", "workflow_run", "dwf_run", "session_purge"} {
		var cnt int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + tbl).Scan(&cnt); err != nil || cnt != 0 {
			_ = db.Close()
			t.Fatalf("%s count = %d err=%v, want 0", tbl, cnt, err)
		}
	}
	_ = db.Close()

	// Verify tasks-index.sqlite cleaned rootSID while keeping forkSID.
	tdb, err := OpenSQLiteReadonly(filepath.Join(zroot, "v2", "tasks-index.sqlite"), cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	var tiRemain []string
	tRows, _ := tdb.Query("SELECT task_id FROM tasks")
	for tRows.Next() {
		var s string
		if tRows.Scan(&s) == nil {
			tiRemain = append(tiRemain, s)
		}
	}
	_ = tRows.Close()
	_ = tdb.Close()
	if len(tiRemain) != 1 || tiRemain[0] != ids["fork"] {
		t.Fatalf("tasks-index remaining = %v, want [%s]", tiRemain, ids["fork"])
	}

	// Verify cross-session artifact retention!
	if !isRegularFile(filepath.Join(cliDir, "artifacts", ids["root"], "shared.json")) {
		t.Fatalf("cross-session referenced shared.json MUST survive purge!")
	}
	if pathExistsAny(filepath.Join(cliDir, "artifacts", ids["root"], "private.json")) {
		t.Fatalf("unreferenced private.json should have been deleted")
	}
	for _, gone := range []string{
		filepath.Join(cliDir, "agents", ids["root"]),
		filepath.Join(cliDir, "image-cache", ids["root"]),
		filepath.Join(cliDir, "debug", "model-io-"+ids["root"]+".jsonl"),
	} {
		if pathExistsAny(gone) {
			t.Fatalf("expected purged path gone: %s", gone)
		}
	}

	// Restore back into live db.sqlite (works because NO session_purge tombstones were written!).
	rres, err := RestoreBundleFile(cfg, bundlePath, RestoreOptions{Force: true})
	if err != nil {
		t.Fatalf("RestoreBundleFile failed: %v", err)
	}
	restoredTables, _ := rres.Extra["restored_tables"].(map[string]int)
	if restoredTables["session"] != 3 {
		t.Fatalf("restored_tables[session] = %d, want 3", restoredTables["session"])
	}
	db2, err := OpenSQLiteReadonly(dbPath, cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	restSIDs := make(map[string]bool)
	rRows, _ := db2.Query("SELECT id FROM session")
	for rRows.Next() {
		var s string
		if rRows.Scan(&s) == nil {
			restSIDs[s] = true
		}
	}
	_ = rRows.Close()
	_ = db2.Close()
	for _, want := range []string{ids["root"], ids["sub"], ids["wf"], ids["fork"], ids["live"]} {
		if !restSIDs[want] {
			t.Fatalf("missing session %s after restore; got %v", want, restSIDs)
		}
	}
	if !isRegularFile(filepath.Join(cliDir, "artifacts", ids["root"], "private.json")) ||
		!isRegularFile(filepath.Join(cliDir, "exec", ids["root"], "call_1-stdout.log")) {
		t.Fatalf("expected sibling sidecar files restored")
	}

	// Conflict guard: restore without Force must fail with ErrArchive!
	if _, err := RestoreBundleFile(cfg, bundlePath, RestoreOptions{Force: false}); !errors.Is(err, model.ErrArchive) {
		t.Fatalf("expected ErrArchive conflict on Force=false restore, got %v", err)
	}

	// CleanCaches offline succeeds on zcode quarantine cache.
	ccRes, err := CleanCaches(cfg, CleanCachesOptions{Agents: []string{"zcode"}, DryRun: BoolPtr(false)})
	if err != nil || ccRes.CleanedCount != 1 {
		t.Fatalf("CleanCaches offline got %+v err=%v", ccRes, err)
	}
	if pathExistsAny(filepath.Join(zroot, "v2", "repo-snapshot-quarantine-20260918")) {
		t.Fatalf("expected zcode quarantine dir cleaned")
	}
}

func TestOpenCodeEventsToggleToolOutputCleanupVacuumAndRestore(t *testing.T) {
	cfg := makeTestConfig(t)
	dbPath := cfg.ProviderPath("opencode")
	dataDir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Protected auth.json and shared snapshot/ shadow git repo!
	writeTextFile(t, filepath.Join(dataDir, "auth.json"), `{"token":"secret"}`)
	writeTextFile(t, filepath.Join(dataDir, "snapshot", "proj1", "abc", "HEAD"), "ref: refs/heads/main\n")
	writeTextFile(t, filepath.Join(dataDir, "tool-output", "tool_onlyold"), "FULL_SPILLED_OUTPUT_BODY")
	writeTextFile(t, filepath.Join(dataDir, "tool-output", "tool_shared"), "SHARED_TOOL_OUTPUT")
	writeTextFile(t, filepath.Join(dataDir, "plans", fmt.Sprintf("%d-my-plan.md", testOldTSMs)), "# Plan")

	db, err := OpenSQLiteReadWrite(dbPath, 5000)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		PRAGMA journal_mode = WAL;
		PRAGMA foreign_keys = ON;
		CREATE TABLE project (id TEXT PRIMARY KEY, worktree TEXT);
		CREATE TABLE session (
			id TEXT PRIMARY KEY,
			project_id TEXT REFERENCES project(id) ON DELETE CASCADE,
			parent_id TEXT,
			slug TEXT,
			directory TEXT,
			title TEXT,
			time_created INTEGER,
			time_updated INTEGER,
			time_archived INTEGER
		);
		CREATE TABLE message (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
			time_created INTEGER,
			data TEXT
		);
		CREATE TABLE part (
			id TEXT PRIMARY KEY,
			message_id TEXT NOT NULL REFERENCES message(id) ON DELETE CASCADE,
			session_id TEXT NOT NULL,
			data TEXT
		);
		CREATE TABLE todo (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
			content TEXT
		);
		CREATE TABLE event_sequence (aggregate_id TEXT PRIMARY KEY, seq INTEGER);
		CREATE TABLE event (
			id TEXT PRIMARY KEY,
			aggregate_id TEXT NOT NULL REFERENCES event_sequence(aggregate_id) ON DELETE CASCADE,
			type TEXT,
			data TEXT
		);
	`)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	rootSID := "ses_oc_root1"
	childSID := "ses_oc_child1"
	keepSID := "ses_oc_keep"
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, e := db.Exec(q, args...); e != nil {
			_ = db.Close()
			t.Fatal(e)
		}
	}
	mustExec("INSERT INTO project VALUES('p1', '/home/user/oc')")
	mustExec("INSERT INTO session VALUES(?,?,?,?,?,?,?,?,?)", rootSID, "p1", nil, "my-plan", "/home/user/oc", "OC Root", testOldTSMs, testOldTSMs+1000, testOldTSMs+2000)
	mustExec("INSERT INTO session VALUES(?,?,?,?,?,?,?,?,?)", childSID, "p1", rootSID, "sub", "/home/user/oc", "OC Sub", testOldTSMs+200, testOldTSMs+800, nil)
	mustExec("INSERT INTO session VALUES(?,?,?,?,?,?,?,?,?)", keepSID, "p1", nil, "keep", "/home/user/oc", "OC Keep", testOldTSMs+500, testOldTSMs+600, nil)

	mustExec("INSERT INTO message VALUES(?,?,?,?)", "om1", rootSID, testOldTSMs+10, `{"role":"assistant"}`)
	mustExec("INSERT INTO message VALUES(?,?,?,?)", "om2", childSID, testOldTSMs+210, `{"role":"user"}`)
	mustExec("INSERT INTO message VALUES(?,?,?,?)", "om3", keepSID, testOldTSMs+510, `{"role":"assistant"}`)

	p1JSON, _ := json.Marshal(map[string]any{
		"type":   "tool",
		"callID": "c1",
		"tool":   "bash",
		"state": map[string]any{
			"status": "completed",
			"output": fmt.Sprintf("Truncated... Full output saved to: %s/tool-output/tool_onlyold", filepath.ToSlash(dataDir)),
		},
	})
	p2JSON, _ := json.Marshal(map[string]any{"type": "text", "text": fmt.Sprintf("See %s/tool-output/tool_shared", filepath.ToSlash(dataDir))})
	p3JSON, _ := json.Marshal(map[string]any{"type": "text", "text": fmt.Sprintf("Still using %s/tool-output/tool_shared", filepath.ToSlash(dataDir))})
	mustExec("INSERT INTO part VALUES(?,?,?,?)", "op1", "om1", rootSID, string(p1JSON))
	mustExec("INSERT INTO part VALUES(?,?,?,?)", "op2", "om2", childSID, string(p2JSON))
	mustExec("INSERT INTO part VALUES(?,?,?,?)", "op3", "om3", keepSID, string(p3JSON))

	mustExec("INSERT INTO todo VALUES('ot1', ?, 'check events')", rootSID)
	mustExec("INSERT INTO event_sequence VALUES(?, 2)", rootSID)
	mustExec("INSERT INTO event_sequence VALUES(?, 1)", keepSID)
	// Large event bloat (67% of DB!).
	mustExec("INSERT INTO event VALUES('ev1', ?, 'message.part.updated.1', ?)", rootSID, strings.Repeat("E", 180_000))
	mustExec("INSERT INTO event VALUES('ev2', ?, 'session.created.1', '{}')", keepSID)
	_ = db.Close()
	ageTree(t, dataDir, testOldMtime)

	// Open-FD guard on Linux.
	if runtime.GOOS == "linux" {
		hp := spawnHelperProcess(t, "openfd", dbPath, "OPENED")
		pOC, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"opencode"}})
		hp.Stop()
		if err != nil {
			t.Fatal(err)
		}
		if len(pOC.SkippedActive) == 0 || !strings.Contains(pOC.SkippedActive[0].ActiveReason, "open by live process") {
			t.Fatalf("expected OpenCode open-FD guard, got %+v", pOC.SkippedActive)
		}
	}

	// Default IncludeOpenCodeEvents=false -> excludes event tables from bundle, STILL deletes them on purge!
	plan, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"opencode"}, NativeArchivedOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 1 || len(plan.Items[0].SessionIDs) != 2 {
		t.Fatalf("expected 1 tree with 2 sessions, got %+v", plan.Items)
	}

	archiveRoot := filepath.Join(t.TempDir(), "archive-oc")
	res, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        plan,
		ArchiveRoot: archiveRoot,
		PurgeSource: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.PurgedCount != 1 {
		t.Fatalf("expected PurgedCount=1, got %+v", res)
	}
	bundlePath := res.Archived[0].Path

	// Verify event tables NOT in raw bundle when IncludeOpenCodeEvents=false, AND canonical hydrated tool-output!
	rm, err := archive.ReadRawManifest(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	rawRels := make(map[string]bool, len(rm.Entries))
	for _, e := range rm.Entries {
		rawRels[e.Relpath] = true
	}
	if rawRels["db/event.jsonl"] || rawRels["auth.json"] || !rawRels["tool-output/tool_onlyold"] {
		t.Fatalf("unexpected raw entries: %v", rawRels)
	}
	msgs, err := archive.ReadCanonicalMessages(bundlePath, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || len(msgs[0].Record.Tools) != 1 || msgs[0].Record.Tools[0].Output != "FULL_SPILLED_OUTPUT_BODY" {
		t.Fatalf("expected hydrated tool output, got %+v", msgs)
	}

	// Verify purge deleted event_sequence + event bloat + tool_onlyold, kept tool_shared + auth.json + snapshot/!
	comp, ok := res.PurgeDetails["opencode"].Extra["db_compaction"].(*SQLiteCompactResult)
	if !ok || !comp.Compacted || comp.BytesAfter >= comp.BytesBefore {
		t.Fatalf("expected opencode DB compaction shrink: %+v", comp)
	}
	chkDB, err := OpenSQLiteReadonly(dbPath, cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	queryIDs := func(conn *sql.DB, q string) []string {
		rows, qerr := conn.Query(q)
		if qerr != nil {
			t.Fatal(qerr)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if rows.Scan(&s) == nil {
				out = append(out, s)
			}
		}
		return out
	}
	if got := queryIDs(chkDB, "SELECT id FROM session"); len(got) != 1 || got[0] != keepSID {
		_ = chkDB.Close()
		t.Fatalf("remaining sessions = %v, want [%s]", got, keepSID)
	}
	if got := queryIDs(chkDB, "SELECT aggregate_id FROM event"); len(got) != 1 || got[0] != keepSID {
		_ = chkDB.Close()
		t.Fatalf("remaining events = %v, want [%s]", got, keepSID)
	}
	if got := queryIDs(chkDB, "SELECT aggregate_id FROM event_sequence"); len(got) != 1 || got[0] != keepSID {
		_ = chkDB.Close()
		t.Fatalf("remaining event_sequence = %v, want [%s]", got, keepSID)
	}
	_ = chkDB.Close()

	if pathExistsAny(filepath.Join(dataDir, "tool-output", "tool_onlyold")) {
		t.Fatal("tool_onlyold should be unlinked")
	}
	if !isRegularFile(filepath.Join(dataDir, "tool-output", "tool_shared")) {
		t.Fatal("tool_shared referenced by keepSID MUST survive!")
	}
	if !isRegularFile(filepath.Join(dataDir, "auth.json")) || !isRegularFile(filepath.Join(dataDir, "snapshot", "proj1", "abc", "HEAD")) {
		t.Fatal("auth.json and shared snapshot/ MUST survive!")
	}

	// Restore to fresh DB cleanly.
	rdir := filepath.Join(t.TempDir(), "restored-oc")
	if _, err := RestoreBundleFile(cfg, bundlePath, RestoreOptions{TargetRoot: rdir}); err != nil {
		t.Fatalf("OpenCode restore failed: %v", err)
	}
	if !isRegularFile(filepath.Join(rdir, "tool-output", "tool_onlyold")) {
		t.Fatal("restored tool-output/tool_onlyold missing")
	}
	rDB, err := OpenSQLiteReadonly(filepath.Join(rdir, "opencode.db"), cfg.CacheDir)
	if err != nil {
		t.Fatal(err)
	}
	restIDs := queryIDs(rDB, "SELECT id FROM session ORDER BY id")
	_ = rDB.Close()
	if len(restIDs) != 2 || restIDs[0] != childSID || restIDs[1] != rootSID {
		t.Fatalf("restored opencode sessions = %v, want [%s %s]", restIDs, childSID, rootSID)
	}

	// Also verify IncludeOpenCodeEvents=true includes event & event_sequence!
	optsEv := DefaultArchiveOptions()
	optsEv.IncludeOpenCodeEvents = true
	planEv, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"opencode"}, Archive: optsEv})
	if err != nil {
		t.Fatal(err)
	}
	resEv, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        planEv,
		ArchiveRoot: filepath.Join(t.TempDir(), "archive-oc-ev"),
		PurgeSource: false,
		Archive:     optsEv,
	})
	if err != nil || resEv.ArchivedCount != 1 {
		t.Fatalf("RunArchive with IncludeOpenCodeEvents=true failed: res=%+v err=%v", resEv, err)
	}
	rmEv, err := archive.ReadRawManifest(resEv.Archived[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	evRels := make(map[string]bool)
	for _, e := range rmEv.Entries {
		evRels[e.Relpath] = true
	}
	if !evRels["db/event.jsonl"] || !evRels["db/event_sequence.jsonl"] {
		t.Fatalf("expected db/event.jsonl and db/event_sequence.jsonl when IncludeOpenCodeEvents=true, got %v", evRels)
	}
}
