package index_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
)

// Port of tests/test_macos.py::test_index_rebuild_reclaims_disk_space.
func TestIndexRebuildReclaimsDiskSpace(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "index.sqlite")
	idx, err := index.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer idx.Close()

	err = idx.WithTx(context.Background(), func(tx *index.Tx) error {
		srow, err := tx.UpsertSession(model.SessionMeta{Agent: "claude", SessionID: "bloat"}, false)
		if err != nil {
			return err
		}
		for i := 0; i < 120; i++ {
			if _, err := tx.UpsertMessage(model.MessageRecord{
				Agent:     "claude",
				SessionID: "bloat",
				Role:      "assistant",
				TSMs:      int64(1000 + i),
				Text:      fmt.Sprintf("unique_token_%d %s", i, strings.Repeat("alpha beta gamma delta ", 80)),
				Locator:   model.NewJSONLLocator("/tmp/bloat.jsonl", i+1),
			}, srow); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed bloat: %v", err)
	}
	if err := idx.Compact(); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	stBefore, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	bloatedSize := stBefore.Size()
	if bloatedSize <= 150_000 {
		t.Fatalf("expected bloated index > 150 KB, got %d", bloatedSize)
	}

	if err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	stAfter, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if stAfter.Size() >= bloatedSize/2 {
		t.Fatalf("Rebuild did not reclaim space: before=%d after=%d", bloatedSize, stAfter.Size())
	}
	stats, err := idx.Stats()
	if err != nil || stats.Messages != 0 {
		t.Fatalf("post-rebuild stats = (%+v, %v)", stats, err)
	}

	// Operational after VACUUM
	srow2, err := idx.UpsertSession(model.SessionMeta{Agent: "claude", SessionID: "fresh"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "fresh", Role: "user", TSMs: 2000,
		Text: "POSTREBUILDMARKER", Locator: model.NewJSONLLocator("/tmp/fresh.jsonl", 1),
	}, srow2); err != nil {
		t.Fatal(err)
	}
	if ftsMatchCount(t, idx, "POSTREBUILDMARKER") != 1 {
		t.Fatal("index not searchable after Rebuild")
	}
}

// Port of tests/test_index_migration.py (full column checks) + v1 upgrade + zero-session v6 upgrade.
func TestSchemaMigrationColumnsAndZeroSessionUpgrade(t *testing.T) {
	dir := t.TempDir()

	// 1. Legacy v5 DB with session verifies all v7 columns and tables exist after rebuild.
	v5Path := filepath.Join(dir, "v5_full.sqlite")
	raw, err := sql.Open("sqlite3", v5Path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`
		CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO meta VALUES('schema_version', '5');
		CREATE TABLE sessions(id INTEGER PRIMARY KEY, agent TEXT, session_id TEXT);
		INSERT INTO sessions VALUES(1, 'claude', 'legacy-v5');
		CREATE TABLE sources(path TEXT PRIMARY KEY, agent TEXT, session_key TEXT, size INTEGER, mtime_ns INTEGER, state TEXT);
		CREATE TABLE messages(id INTEGER PRIMARY KEY, agent TEXT, model TEXT);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	idx, err := index.Open(v5Path)
	if err != nil {
		t.Fatalf("Open v5: %v", err)
	}
	defer idx.Close()

	if !idx.RebuiltOnOpen() {
		t.Fatal("expected RebuiltOnOpen == true")
	}

	getCols := func(table string) map[string]bool {
		rows, err := idx.ReadConn().Query("PRAGMA table_info(" + table + ")")
		if err != nil {
			t.Fatalf("PRAGMA table_info(%s): %v", table, err)
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var cid, nn, pk int
			var name, ctype string
			var dflt sql.NullString
			_ = rows.Scan(&cid, &name, &ctype, &nn, &dflt, &pk)
			out[name] = true
		}
		return out
	}

	sessCols := getCols("sessions")
	for _, want := range []string{"storage", "archive_mount", "archive_relpath", "archived_at", "source_host", "root_session_id", "content_sha256"} {
		if !sessCols[want] {
			t.Fatalf("sessions table missing column %q", want)
		}
	}
	srcCols := getCols("sources")
	for _, want := range []string{"storage", "mount_id"} {
		if !srcCols[want] {
			t.Fatalf("sources table missing column %q", want)
		}
	}
	var tbl string
	if err := idx.ReadConn().QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name='archive_mounts'").Scan(&tbl); err != nil {
		t.Fatalf("archive_mounts table missing: %v", err)
	}

	// 2. Empty v6 DB upgrades cleanly with RebuiltOnOpen() == false.
	v6Empty := filepath.Join(dir, "v6_empty.sqlite")
	raw2, _ := sql.Open("sqlite3", v6Empty)
	_, _ = raw2.Exec(`
		CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO meta VALUES('schema_version', '6');
		CREATE TABLE sessions(id INTEGER PRIMARY KEY, agent TEXT, session_id TEXT);
	`)
	_ = raw2.Close()

	idx2, err := index.Open(v6Empty)
	if err != nil {
		t.Fatalf("Open empty v6: %v", err)
	}
	defer idx2.Close()
	if idx2.RebuiltOnOpen() {
		t.Fatal("empty v6 DB should report RebuiltOnOpen() == false")
	}
	if ver, _ := idx2.GetMeta("schema_version", ""); ver != "7" {
		t.Fatalf("schema_version = %q, want 7", ver)
	}
}

func TestInMemoryTxGetSessionRowAndZeroOrphanDeletions(t *testing.T) {
	// Opening :memory: exercises single-connection readDB==writeDB and verifies
	// Tx.GetSessionRow does not deadlock!
	idx, err := index.Open(
		":memory:",
		index.WithBusyTimeoutMs(3000),
		index.WithTextCap(512),
		index.WithReasoningCap(256),
		index.WithToolInputCap(64),
		index.WithToolOutputCap(0), // unlimited
		index.WithToolOutputPreviewCap(128),
	)
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	defer idx.Close()

	if idx.Path() != ":memory:" {
		t.Fatalf("Path() = %q", idx.Path())
	}

	var s1ID, s2ID int64
	err = idx.WithTx(context.Background(), func(tx *index.Tx) error {
		var err error
		s1ID, err = tx.UpsertSession(model.SessionMeta{
			Agent: "zcode", SessionID: "shared-s1", FilePath: "/tmp/shared.sqlite", Sources: []string{"/tmp/shared.sqlite"},
		}, false)
		if err != nil {
			return err
		}
		s2ID, err = tx.UpsertSession(model.SessionMeta{
			Agent: "zcode", SessionID: "shared-s2", FilePath: "/tmp/shared.sqlite", Sources: []string{"/tmp/shared.sqlite"},
		}, false)
		if err != nil {
			return err
		}
		// Must NOT deadlock on :memory: DB inside WithTx!
		gotRow, err := tx.GetSessionRow(s1ID)
		if err != nil || gotRow == nil || gotRow.SessionID != "shared-s1" {
			t.Fatalf("tx.GetSessionRow = (%+v, %v)", gotRow, err)
		}
		if _, err := tx.UpsertMessage(model.MessageRecord{
			Agent: "zcode", SessionID: "shared-s1", TSMs: 1000, Role: "user",
			Text: "SHARED_S1_ONLY", Locator: model.NewSQLiteLocator("zcode", "/tmp/shared.sqlite", "m1"),
		}, s1ID); err != nil {
			return err
		}
		if _, err := tx.UpsertMessage(model.MessageRecord{
			Agent: "zcode", SessionID: "shared-s2", TSMs: 2000, Role: "user",
			Text: "SHARED_S2_ONLY", Locator: model.NewSQLiteLocator("zcode", "/tmp/shared.sqlite", "m2"),
		}, s2ID); err != nil {
			return err
		}
		if err := tx.SetSource("/tmp/shared.sqlite", "zcode", "zcode:shared-s1", 100, 100, map[string]any{"rowid": 2}, "live", ""); err != nil {
			return err
		}
		return tx.SetMeta("custom_k", "custom_v")
	})
	if err != nil {
		t.Fatalf("WithTx: %v", err)
	}
	if v, _ := idx.GetMeta("custom_k", ""); v != "custom_v" {
		t.Fatalf("GetMeta custom_k = %q", v)
	}

	// Delete only shared-s1 -> shared.sqlite source watermark MUST survive because shared-s2 still references it!
	n, err := idx.DeleteSessions("zcode", []string{"shared-s1"}, "live", nil)
	if err != nil || n != 1 {
		t.Fatalf("DeleteSessions(shared-s1) = (%d, %v)", n, err)
	}
	if ftsMatchCount(t, idx, "SHARED_S1_ONLY") != 0 {
		t.Fatal("deleted session FTS posting leaked")
	}
	if ftsMatchCount(t, idx, "SHARED_S2_ONLY") != 1 {
		t.Fatal("surviving sibling FTS posting missing")
	}
	if src, _ := idx.GetSource("/tmp/shared.sqlite"); src == nil {
		t.Fatal("shared SQLite source watermark should survive while sibling session exists")
	}

	// ClearLiveSourcesForSessions for zcode clears live SQLite watermark
	cleared, err := idx.ClearLiveSourcesForSessions("zcode", []string{"shared-s2"})
	if err != nil || cleared != 1 {
		t.Fatalf("ClearLiveSourcesForSessions(zcode) = (%d, %v)", cleared, err)
	}
	if src, _ := idx.GetSource("/tmp/shared.sqlite"); src != nil {
		t.Fatalf("expected cleared source, got %+v", src)
	}

	// DeleteMessagesForSession clears FTS postings without leaving orphans
	delMsgs, err := idx.DeleteMessagesForSession(s2ID)
	if err != nil || delMsgs != 1 {
		t.Fatalf("DeleteMessagesForSession = (%d, %v)", delMsgs, err)
	}
	if ftsMatchCount(t, idx, "SHARED_S2_ONLY") != 0 {
		t.Fatal("DeleteMessagesForSession leaked FTS posting")
	}

	// ClearLiveSourcesForSessions for file-based agent + DeleteSource + DeleteAgent
	_ = idx.SetSource("/tmp/c1.jsonl", "claude", "claude:c1", 10, 10, nil, "live", "")
	_ = idx.SetSource("/tmp/c2.jsonl", "claude", "claude:c2", 10, 10, nil, "live", "")
	cCleared, err := idx.ClearLiveSourcesForSessions("claude", []string{"c1"})
	if err != nil || cCleared != 1 {
		t.Fatalf("ClearLiveSourcesForSessions(claude) = (%d, %v)", cCleared, err)
	}
	if err := idx.DeleteSource("/tmp/c2.jsonl"); err != nil {
		t.Fatalf("DeleteSource: %v", err)
	}
	if src, _ := idx.GetSource("/tmp/c2.jsonl"); src != nil {
		t.Fatalf("DeleteSource did not remove c2.jsonl")
	}
	if err := idx.DeleteAgent("zcode"); err != nil {
		t.Fatalf("DeleteAgent: %v", err)
	}
	if s, _ := idx.GetSession("zcode", "shared-s2"); s != nil {
		t.Fatal("DeleteAgent did not remove zcode session")
	}
}

func TestSessionUsageBreakdownInvalidationAndModelStatsCwdParity(t *testing.T) {
	t.Setenv("SESSIONDEX_FAKE_HOME", "/Users/alice")
	idx, err := index.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// Session with cold_start miss -> cached turn -> mid-session cache invalidation + unindexed parent
	s1, _ := idx.UpsertSession(model.SessionMeta{
		Agent: "claude", SessionID: "miss-sess", Cwd: `C:\work\My Project`, ParentSessionID: "missing-parent",
	}, false)
	// Turn 1: cold_start large cache miss (fresh 25000 >= 20000, cache_read 0 -> 0% < 50%)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "miss-sess", TSMs: 1000, Role: "assistant", Model: "claude-opus-4",
		Text: "turn 1", Locator: model.NewJSONLLocator("/tmp/m.jsonl", 1),
		Usage: model.MakeUsage(model.UsageInput{UncachedInput: 25000, CacheRead: 0, Output: 100, CostUSD: floatPtr(0.10)}),
	}, s1)
	// Turn 2: high cache hit (fresh 500, cache_read 24500 -> 98% hit)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "miss-sess", TSMs: 2000, Role: "assistant", Model: "claude-opus-4",
		Text: "turn 2", Locator: model.NewJSONLLocator("/tmp/m.jsonl", 2),
		Usage: model.MakeUsage(model.UsageInput{UncachedInput: 500, CacheRead: 24500, Output: 100, CostUSD: floatPtr(0.02)}),
	}, s1)
	// Turn 3: cache invalidation (fresh 30000 >= 20000, cache_read 1000 -> 3.2% < 50%, prev_cache_read 24500 > 0)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "miss-sess", TSMs: 3000, Role: "assistant", Model: "claude-opus-4",
		Text: "turn 3", Locator: model.NewJSONLLocator("/tmp/m.jsonl", 3),
		Usage: model.MakeUsage(model.UsageInput{UncachedInput: 30000, CacheRead: 1000, Output: 150, CostUSD: floatPtr(0.12)}),
	}, s1)
	_ = idx.RefreshSessionStats(s1)

	bd, err := idx.SessionUsageBreakdown(s1)
	if err != nil || bd == nil {
		t.Fatalf("SessionUsageBreakdown: %v", err)
	}
	if len(bd.CacheMissEvents) != 2 {
		t.Fatalf("expected 2 cache miss events, got %+v", bd.CacheMissEvents)
	}
	if bd.CacheMissEvents[0].Reason != "cold_start" || bd.CacheMissEvents[1].Reason != "invalidation" || bd.CacheMissEvents[1].PrevCacheReadTokens != 24500 {
		t.Fatalf("unexpected cache miss events: %+v", bd.CacheMissEvents)
	}
	if bd.ParentSession == nil || bd.ParentSession.Indexed || bd.ParentSession.SessionID != "missing-parent" {
		t.Fatalf("expected unindexed ParentSession, got %+v", bd.ParentSession)
	}

	// POSIX session with tilde/case-sensitivity check for Index.ModelStats
	s2, _ := idx.UpsertSession(model.SessionMeta{
		Agent: "claude", SessionID: "posix-sess", Cwd: "/Users/alice/Proj",
	}, false)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "posix-sess", TSMs: 4000, Role: "assistant", Model: "claude-sonnet-4",
		Text: "posix", Locator: model.NewJSONLLocator("/tmp/p.jsonl", 1),
	}, s2)

	// Windows CWD case-insensitive + slash normalized
	winModels, err := idx.ModelStats(index.ModelStatsOptions{Cwd: "c:/work/my project"})
	if err != nil || len(winModels) != 1 || winModels[0].Model != "claude-opus-4" {
		t.Fatalf("Windows ModelStats = (%+v, %v)", winModels, err)
	}
	// Tilde expansion + trailing slash
	tildeModels, err := idx.ModelStats(index.ModelStatsOptions{Cwd: "~/Proj/"})
	if err != nil || len(tildeModels) != 1 || tildeModels[0].Model != "claude-sonnet-4" {
		t.Fatalf("tilde ModelStats = (%+v, %v)", tildeModels, err)
	}
	// POSIX remains case-sensitive
	if caseModels, err := idx.ModelStats(index.ModelStatsOptions{Cwd: "/Users/alice/proj"}); err != nil || len(caseModels) != 0 {
		t.Fatalf("POSIX case-sensitive ModelStats = (%+v, %v)", caseModels, err)
	}
	// Timestamp window + custom CacheMissThreshold=0 (disables miss counting)
	tsFrom, tsTo := int64(1500), int64(3500)
	zero := 0
	winRange, err := idx.ModelStats(index.ModelStatsOptions{TSFrom: &tsFrom, TSTo: &tsTo, CacheMissThreshold: &zero})
	if err != nil || len(winRange) != 1 || winRange[0].Messages != 2 || winRange[0].Usage.LargeCacheMisses != 0 {
		t.Fatalf("ModelStats ts range + threshold=0 = (%+v, %v)", winRange, err)
	}
}

func TestArchivePathHelpersValidationAndRebindSeqMap(t *testing.T) {
	// NormalizeArchiveRelpath rejects bad inputs and normalizes valid ones
	badPaths := []string{
		"",
		"a\x00b",
		"/etc/passwd",
		`\windows\sys`,
		"C:/Users/alice/x.sdx",
		"claude/../escape.sdx",
		"././",
	}
	for _, p := range badPaths {
		if _, err := index.NormalizeArchiveRelpath(p); err == nil {
			t.Errorf("NormalizeArchiveRelpath(%q) expected error", p)
		}
	}
	norm, err := index.NormalizeArchiveRelpath(`claude\2026\.\a.sdx`)
	if err != nil || norm != "claude/2026/a.sdx" {
		t.Fatalf("NormalizeArchiveRelpath = (%q, %v)", norm, err)
	}

	uri, err := index.MakeSDXURI("m1", "claude/2026/a.sdx")
	if err != nil || uri != "sdx://m1/claude/2026/a.sdx" {
		t.Fatalf("MakeSDXURI = (%q, %v)", uri, err)
	}
	if _, err := index.MakeSDXURI("", "claude/a.sdx"); err == nil {
		t.Fatal("MakeSDXURI empty mount should error")
	}
	mid, rel, err := index.ParseSDXURI(uri)
	if err != nil || mid != "m1" || rel != "claude/2026/a.sdx" {
		t.Fatalf("ParseSDXURI = (%q, %q, %v)", mid, rel, err)
	}
	for _, badURI := range []string{"http://m1/a.sdx", "sdx://", "sdx://m1/", "sdx:///a.sdx", "sdx://m1/../a.sdx"} {
		if _, _, err := index.ParseSDXURI(badURI); err == nil {
			t.Errorf("ParseSDXURI(%q) expected error", badURI)
		}
	}

	// RebindSessionToArchive with explicit SeqMap + missing session -> (false, nil) + read-only -> ErrReadOnly
	dbPath := filepath.Join(t.TempDir(), "seqmap.sqlite")
	idx, err := index.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	if ok, err := idx.RebindSessionToArchive("claude", "no-such", index.RebindParams{
		ArchiveMount: "m1", ArchiveRelpath: "claude/x.sdx", SeqMap: map[int][2]int{0: {0, 0}},
	}); err != nil || ok {
		t.Fatalf("missing session rebind = (%v, %v)", ok, err)
	}

	srow, _ := idx.UpsertSession(model.SessionMeta{Agent: "claude", SessionID: "s-seq"}, false)
	id0, _ := idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "s-seq", TSMs: 1000, Role: "user", Text: "hello",
		Locator: model.NewJSONLLocator("/tmp/s.jsonl", 1),
	}, srow)
	ok, err := idx.RebindSessionToArchive("claude", "s-seq", index.RebindParams{
		ArchiveMount: "m1", ArchiveRelpath: "claude/x.sdx",
		SeqMap: map[int][2]int{0: {2, 5}},
	})
	if err != nil || !ok {
		t.Fatalf("SeqMap rebind = (%v, %v)", ok, err)
	}
	m0, _ := idx.GetMessage(id0)
	if m0 == nil || m0.Locator.Frame != 2 || m0.Locator.LineInFrame != 5 {
		t.Fatalf("rebound SeqMap locator = %+v", m0)
	}

	// Read-only write rejection across methods
	ro, err := index.Open(dbPath, index.WithReadOnly(true))
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err := ro.BeginTx(context.Background()); !errors.Is(err, index.ErrReadOnly) {
		t.Fatalf("ro BeginTx err = %v", err)
	}
	if err := ro.Compact(); !errors.Is(err, index.ErrReadOnly) {
		t.Fatalf("ro Compact err = %v", err)
	}
	if err := ro.Rebuild(); !errors.Is(err, index.ErrReadOnly) {
		t.Fatalf("ro Rebuild err = %v", err)
	}
	if _, err := ro.BackfillMessageTools(); !errors.Is(err, index.ErrReadOnly) {
		t.Fatalf("ro BackfillMessageTools err = %v", err)
	}
}
