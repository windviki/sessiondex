package index_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/tokenize"
)

func floatPtr(v float64) *float64 { return &v }

func ftsMatchCount(t *testing.T, idx *index.Index, query string) int {
	t.Helper()
	q, err := tokenize.FTSQuery(query)
	if err != nil {
		t.Fatalf("FTSQuery(%q): %v", query, err)
	}
	var n int
	if err := idx.ReadConn().QueryRow("SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?", q).Scan(&n); err != nil {
		t.Fatalf("FTS match count %q: %v", q, err)
	}
	return n
}

// Port of tests/test_index_migration.py (v2 -> v7 and v5/v6 -> v7).
func TestSchemaMigrationFromLegacyVersions(t *testing.T) {
	t.Run("v2_without_model_column_is_rebuilt", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "v2.sqlite")
		raw, err := sql.Open("sqlite3", dbPath)
		if err != nil {
			t.Fatalf("open raw db: %v", err)
		}
		_, err = raw.Exec(`
			CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
			INSERT INTO meta VALUES('schema_version', '2');
			CREATE TABLE sessions(id INTEGER PRIMARY KEY, agent TEXT, session_id TEXT);
			INSERT INTO sessions VALUES(1, 'zcode', 's1');
			CREATE TABLE messages(id INTEGER PRIMARY KEY, agent TEXT);
		`)
		if err != nil {
			t.Fatalf("seed v2 db: %v", err)
		}
		_ = raw.Close()

		idx, err := index.Open(dbPath)
		if err != nil {
			t.Fatalf("Open v2 db: %v", err)
		}
		defer idx.Close()

		if !idx.RebuiltOnOpen() {
			t.Fatal("expected RebuiltOnOpen() == true for v2 DB with sessions")
		}
		ver, _ := idx.GetMeta("schema_version", "")
		if ver != strconv.Itoa(index.SchemaVersion) {
			t.Fatalf("schema_version = %q, want %d", ver, index.SchemaVersion)
		}
		// Verify model column exists in messages
		rows, err := idx.ReadConn().Query("PRAGMA table_info(messages)")
		if err != nil {
			t.Fatalf("PRAGMA table_info: %v", err)
		}
		defer rows.Close()
		hasModel := false
		for rows.Next() {
			var cid int
			var name, ctype string
			var notnull, pk int
			var dflt sql.NullString
			_ = rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk)
			if name == "model" {
				hasModel = true
			}
		}
		if !hasModel {
			t.Fatal("expected model column on rebuilt messages table")
		}
		st, err := idx.Stats()
		if err != nil || st.Sessions != 0 {
			t.Fatalf("expected 0 sessions after rebuild, got %+v err=%v", st, err)
		}
	})

	t.Run("v5_and_v6_rebuilt_to_v7_with_contentless_delete", func(t *testing.T) {
		for _, oldVer := range []string{"5", "6"} {
			dbPath := filepath.Join(t.TempDir(), "v"+oldVer+".sqlite")
			raw, err := sql.Open("sqlite3", dbPath)
			if err != nil {
				t.Fatalf("open raw: %v", err)
			}
			_, err = raw.Exec(`
				CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
				INSERT INTO meta VALUES('schema_version', '` + oldVer + `');
				CREATE TABLE sessions(id INTEGER PRIMARY KEY, agent TEXT, session_id TEXT);
				INSERT INTO sessions VALUES(1, 'claude', 'legacy-v` + oldVer + `');
				CREATE TABLE sources(path TEXT PRIMARY KEY, agent TEXT, session_key TEXT, size INTEGER, mtime_ns INTEGER, state TEXT);
				CREATE TABLE messages(id INTEGER PRIMARY KEY, agent TEXT, model TEXT);
			`)
			if err != nil {
				t.Fatalf("seed v%s: %v", oldVer, err)
			}
			_ = raw.Close()

			idx, err := index.Open(dbPath)
			if err != nil {
				t.Fatalf("Open v%s: %v", oldVer, err)
			}
			if !idx.RebuiltOnOpen() {
				t.Fatalf("v%s: expected RebuiltOnOpen() == true", oldVer)
			}
			ver, _ := idx.GetMeta("schema_version", "")
			if ver != "7" {
				t.Fatalf("v%s: schema_version = %q, want 7", oldVer, ver)
			}
			// Verify messages_fts DDL contains contentless_delete=1
			var ftsDDL string
			if err := idx.ReadConn().QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='messages_fts'").Scan(&ftsDDL); err != nil {
				t.Fatalf("read messages_fts DDL: %v", err)
			}
			if !strings.Contains(ftsDDL, "contentless_delete=1") {
				t.Fatalf("messages_fts DDL missing contentless_delete=1: %s", ftsDDL)
			}
			_ = idx.Close()
		}
	})
}

// Port of tests/test_fulltext.py (index layer guarantees) + contentless_delete=1 verification.
func TestFullTextCoverageAndContentlessDelete(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "index.sqlite")
	idx, err := index.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer idx.Close()

	srow, err := idx.UpsertSession(model.SessionMeta{
		Agent:     "claude",
		SessionID: "sess-ft-1",
		Cwd:       "/work/proj",
		FilePath:  "/work/s1.jsonl",
		Sources:   []string{"/work/s1.jsonl"},
	}, false)
	if err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}

	// Keyword living beyond the 2 KB stored text excerpt must still match FTS5!
	longText := strings.Repeat("a", 3000) + " TAILMARKER7f3a 帮我优化启动速度"
	// Keyword living beyond the 1 KB stored tool output preview must still match FTS5!
	longOutput := "OUTNEAR3c1d " + strings.Repeat("x", 2000) + " OUTFAR9d31"

	m1, err := idx.UpsertMessage(model.MessageRecord{
		Agent:     "claude",
		SessionID: "sess-ft-1",
		TSMs:      1700000001000,
		Role:      "user",
		Text:      longText,
		Locator:   model.NewJSONLLocator("/work/s1.jsonl", 1),
	}, srow)
	if err != nil {
		t.Fatalf("UpsertMessage m1: %v", err)
	}

	_, err = idx.UpsertMessage(model.MessageRecord{
		Agent:     "claude",
		SessionID: "sess-ft-1",
		TSMs:      1700000002000,
		Role:      "assistant",
		Text:      "checked logs",
		Tools: []model.ToolCall{
			{Name: "Grep", InputSummary: "pattern", Output: longOutput},
		},
		Locator: model.NewJSONLLocator("/work/s1.jsonl", 2),
		Model:   "claude-sonnet-4",
		Usage:   model.MakeUsage(model.UsageInput{UncachedInput: 1000, CacheRead: 4000, Output: 250, CostUSD: floatPtr(0.01)}),
	}, srow)
	if err != nil {
		t.Fatalf("UpsertMessage m2: %v", err)
	}

	// Stored excerpt is capped to DefaultTextCap, but FTS5 indexes full text + full tool output!
	row1, err := idx.GetMessage(m1)
	if err != nil || row1 == nil {
		t.Fatalf("GetMessage m1: %v", err)
	}
	if strings.Contains(row1.Text, "TAILMARKER7f3a") {
		t.Fatal("stored excerpt should be capped and not contain tail marker")
	}
	if ftsMatchCount(t, idx, "TAILMARKER7f3a") != 1 {
		t.Fatal("expected FTS5 match for TAILMARKER7f3a beyond TEXT_CAP")
	}
	if ftsMatchCount(t, idx, "启动速度") != 1 {
		t.Fatal("expected FTS5 match for CJK phrase beyond TEXT_CAP")
	}
	if ftsMatchCount(t, idx, "OUTNEAR3c1d") != 1 || ftsMatchCount(t, idx, "OUTFAR9d31") != 1 {
		t.Fatal("expected FTS5 match for both near and deep tool outputs")
	}

	// Re-upserting same msg_key replaces old content AND deletes old FTS5 postings (no orphans!).
	_, err = idx.UpsertMessage(model.MessageRecord{
		Agent:     "claude",
		SessionID: "sess-ft-1",
		TSMs:      1700000001000,
		Role:      "user",
		Text:      "replaced message with FRESHMARKER1234",
		Locator:   model.NewJSONLLocator("/work/s1.jsonl", 1),
	}, srow)
	if err != nil {
		t.Fatalf("UpsertMessage replace: %v", err)
	}
	// Directly query messages_fts (without INNER JOIN messages!) to prove contentless_delete=1 removed the posting!
	if got := ftsMatchCount(t, idx, "TAILMARKER7f3a"); got != 0 {
		t.Fatalf("expected 0 raw messages_fts matches after replace, got %d (orphan posting leaked!)", got)
	}
	if got := ftsMatchCount(t, idx, "FRESHMARKER1234"); got != 1 {
		t.Fatalf("expected 1 match for FRESHMARKER1234, got %d", got)
	}

	// Deleting messages for src must also delete raw messages_fts postings cleanly!
	deleted, err := idx.DeleteMessagesForSrc("/work/s1.jsonl")
	if err != nil || deleted != 2 {
		t.Fatalf("DeleteMessagesForSrc = (%d, %v), want (2, nil)", deleted, err)
	}
	if got := ftsMatchCount(t, idx, "FRESHMARKER1234"); got != 0 {
		t.Fatalf("expected 0 raw FTS matches after DeleteMessagesForSrc, got %d", got)
	}
	if got := ftsMatchCount(t, idx, "OUTFAR9d31"); got != 0 {
		t.Fatalf("expected 0 raw FTS matches for tool output after DeleteMessagesForSrc, got %d", got)
	}
}

func TestRebindSessionToArchivePreservesRowIDsAndFTS(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "rebind.sqlite")
	idx, err := index.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer idx.Close()

	srow, err := idx.UpsertSession(model.SessionMeta{
		Agent:     "claude",
		SessionID: "sess-rebind-1",
		Title:     "Archive me",
		FilePath:  "/live/sess-rebind-1.jsonl",
		Sources:   []string{"/live/sess-rebind-1.jsonl"},
	}, false)
	if err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}

	id0, err := idx.UpsertMessage(model.MessageRecord{
		Agent:     "claude",
		SessionID: "sess-rebind-1",
		TSMs:      1700000001000,
		Role:      "user",
		Text:      "UNIQUE_REBIND_ALPHA",
		Locator:   model.NewJSONLLocator("/live/sess-rebind-1.jsonl", 1),
	}, srow)
	if err != nil {
		t.Fatalf("UpsertMessage 0: %v", err)
	}
	id1, err := idx.UpsertMessage(model.MessageRecord{
		Agent:     "claude",
		SessionID: "sess-rebind-1",
		TSMs:      1700000002000,
		Role:      "assistant",
		Text:      "UNIQUE_REBIND_BETA",
		Locator:   model.NewJSONLLocator("/live/sess-rebind-1.jsonl", 2),
	}, srow)
	if err != nil {
		t.Fatalf("UpsertMessage 1: %v", err)
	}

	// Mismatched frame count returns (false, nil) and does not mutate session.
	ok, err := idx.RebindSessionToArchive("claude", "sess-rebind-1", index.RebindParams{
		ArchiveMount:   "nas-1",
		ArchiveRelpath: "claude/2026/sess-rebind-1.sdx",
		FrameEntries:   [][]int{{0, 3}},
	})
	if err != nil || ok {
		t.Fatalf("mismatched frame_map rebind = (%v, %v), want (false, nil)", ok, err)
	}

	// Exact frame_map rebinds in place, preserving message IDs & FTS rowids!
	ok, err = idx.RebindSessionToArchive("claude", "sess-rebind-1", index.RebindParams{
		ArchiveMount:   "nas-1",
		ArchiveRelpath: "claude/2026/sess-rebind-1.sdx",
		ArchivedAt:     1735689600000,
		SourceHost:     "devbox",
		RootSessionID:  "sess-rebind-1",
		ContentSHA256:  "deadbeef",
		SessionIdx:     0,
		FrameEntries:   [][]int{{0, 1}, {1, 1}},
	})
	if err != nil || !ok {
		t.Fatalf("RebindSessionToArchive = (%v, %v), want (true, nil)", ok, err)
	}

	sess, err := idx.GetSession("claude", "sess-rebind-1")
	if err != nil || sess == nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.Storage != "archive" || sess.ArchiveMount != "nas-1" || sess.FilePath != "sdx://nas-1/claude/2026/sess-rebind-1.sdx" {
		t.Fatalf("unexpected rebound session: %+v", sess)
	}

	m0, _ := idx.GetMessage(id0)
	m1, _ := idx.GetMessage(id1)
	if m0 == nil || m1 == nil {
		t.Fatal("original message IDs were not preserved during rebind")
	}
	if m0.Locator.Kind != model.LocatorKindSDX || m0.Locator.Frame != 0 || m0.Locator.Seq != 0 || m0.MsgKey != "sdx:claude:sess-rebind-1:0" {
		t.Fatalf("unexpected rebound m0: %+v", m0)
	}
	if m1.Locator.Kind != model.LocatorKindSDX || m1.Locator.Frame != 1 || m1.Locator.Seq != 1 || m1.MsgKey != "sdx:claude:sess-rebind-1:1" {
		t.Fatalf("unexpected rebound m1: %+v", m1)
	}
	// FTS postings remain intact without re-indexing
	if ftsMatchCount(t, idx, "UNIQUE_REBIND_ALPHA") != 1 || ftsMatchCount(t, idx, "UNIQUE_REBIND_BETA") != 1 {
		t.Fatal("FTS postings lost after in-place archive rebind")
	}

	// Re-rebinding an already-archive session to a new mount must not hit UNIQUE(msg_key) collision.
	ok, err = idx.RebindSessionToArchive("claude", "sess-rebind-1", index.RebindParams{
		ArchiveMount:   "cold-2",
		ArchiveRelpath: "claude/2026/sess-rebind-1.sdx",
		ArchivedAt:     1735776000000,
		FrameEntries:   [][]int{{0, 2}},
	})
	if err != nil || !ok {
		t.Fatalf("re-rebind to cold-2 = (%v, %v), want (true, nil)", ok, err)
	}
	m1After, _ := idx.GetMessage(id1)
	if m1After.Locator.MountID != "cold-2" || m1After.Locator.Frame != 0 || m1After.Locator.LineInFrame != 1 {
		t.Fatalf("unexpected re-rebound m1: %+v", m1After)
	}
}

func TestDeleteAgentOnlinePreservesOfflineArchives(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mounts.sqlite")
	idx, err := index.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer idx.Close()

	if err := idx.UpsertArchiveMount(model.ArchiveMount{
		MountID: "usb-cold", Label: "Cold USB", RootPath: "/mnt/usb", Removable: true, Online: false,
	}); err != nil {
		t.Fatalf("UpsertArchiveMount cold: %v", err)
	}
	if err := idx.UpsertArchiveMount(model.ArchiveMount{
		MountID: "local-arc", Label: "Local Archive", RootPath: "/data/arc", Removable: false, Online: true,
	}); err != nil {
		t.Fatalf("UpsertArchiveMount online: %v", err)
	}

	// 1. Live session
	liveID, _ := idx.UpsertSession(model.SessionMeta{
		Agent: "claude", SessionID: "live-1", Storage: "live", FilePath: "/live/1.jsonl",
	}, false)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "live-1", TSMs: 1000, Role: "user", Text: "LIVE_TOKEN_AAA",
		Locator: model.NewJSONLLocator("/live/1.jsonl", 1),
	}, liveID)
	_ = idx.SetSource("/live/1.jsonl", "claude", "claude:live-1", 10, 10, nil, "live", "")

	// 2. Online archive session
	onID, _ := idx.UpsertSession(model.SessionMeta{
		Agent: "claude", SessionID: "on-arc-1", Storage: "archive",
		ArchiveMount: "local-arc", ArchiveRelpath: "claude/on.sdx", FilePath: "sdx://local-arc/claude/on.sdx",
	}, false)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "on-arc-1", TSMs: 2000, Role: "user", Text: "ONLINE_ARC_BBB",
		Locator: model.NewSDXLocator("local-arc", "claude/on.sdx", 0, "on-arc-1", 0, 0, 0),
	}, onID)
	_ = idx.SetSource("sdx://local-arc/claude/on.sdx", "claude", "claude:on-arc-1", 20, 20, nil, "archive", "local-arc")

	// 3. Offline cold archive session (must survive DeleteAgentOnline!)
	offID, _ := idx.UpsertSession(model.SessionMeta{
		Agent: "claude", SessionID: "off-arc-1", Storage: "archive",
		ArchiveMount: "usb-cold", ArchiveRelpath: "claude/off.sdx", FilePath: "sdx://usb-cold/claude/off.sdx",
	}, false)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "off-arc-1", TSMs: 3000, Role: "user", Text: "OFFLINE_COLD_CCC",
		Locator: model.NewSDXLocator("usb-cold", "claude/off.sdx", 0, "off-arc-1", 0, 0, 0),
	}, offID)
	_ = idx.SetSource("sdx://usb-cold/claude/off.sdx", "claude", "claude:off-arc-1", 30, 30, nil, "archive", "usb-cold")

	if err := idx.DeleteAgentOnline("claude", false); err != nil {
		t.Fatalf("DeleteAgentOnline: %v", err)
	}

	if s, _ := idx.GetSession("claude", "live-1"); s != nil {
		t.Fatal("live session should be deleted")
	}
	if s, _ := idx.GetSession("claude", "on-arc-1"); s != nil {
		t.Fatal("online archive session should be deleted")
	}
	if s, _ := idx.GetSession("claude", "off-arc-1"); s == nil {
		t.Fatal("offline archive session MUST be preserved by DeleteAgentOnline")
	}
	if ftsMatchCount(t, idx, "LIVE_TOKEN_AAA") != 0 || ftsMatchCount(t, idx, "ONLINE_ARC_BBB") != 0 {
		t.Fatal("deleted live/online-archive FTS postings must be removed")
	}
	if ftsMatchCount(t, idx, "OFFLINE_COLD_CCC") != 1 {
		t.Fatal("offline archive FTS posting MUST be preserved")
	}

	mounts, err := idx.ListArchiveMounts()
	if err != nil || len(mounts) != 2 {
		t.Fatalf("ListArchiveMounts = (%+v, %v)", mounts, err)
	}
	if err := idx.SetMountOnline("usb-cold", true); err != nil {
		t.Fatalf("SetMountOnline: %v", err)
	}
	m, err := idx.GetArchiveMount("usb-cold")
	if err != nil || m == nil || !m.Online || m.Sessions != 1 {
		t.Fatalf("GetArchiveMount usb-cold = (%+v, %v)", m, err)
	}
}

func TestPruneMissingSourcesAndCompactAndAnalytics(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "analytics.sqlite")
	idx, err := index.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer idx.Close()

	// Create one existing live file, one missing live file, and one offline archive mount
	liveKeep := filepath.Join(dir, "keep.jsonl")
	if err := os.WriteFile(liveKeep, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	liveGone := filepath.Join(dir, "gone.jsonl")

	onlineMountDir := filepath.Join(dir, "online-mount")
	if err := os.MkdirAll(onlineMountDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(onlineMountDir, index.SentinelFilename), []byte(`{"mount_id":"m-on"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = idx.UpsertArchiveMount(model.ArchiveMount{MountID: "m-on", Label: "Online", RootPath: onlineMountDir, Online: true})
	_ = idx.UpsertArchiveMount(model.ArchiveMount{MountID: "m-off", Label: "Offline", RootPath: filepath.Join(dir, "missing-mount"), Online: false})

	err = idx.WithTx(context.Background(), func(tx *index.Tx) error {
		sKeep, err := tx.UpsertSession(model.SessionMeta{
			Agent: "claude", SessionID: "abcdef1234567890", Cwd: "/repo/app", FilePath: liveKeep,
		}, false)
		if err != nil {
			return err
		}
		if _, err := tx.UpsertMessage(model.MessageRecord{
			Agent: "claude", SessionID: "abcdef1234567890", TSMs: 1700000001000, Role: "user",
			Text: "please fix the build", Locator: model.NewJSONLLocator(liveKeep, 1),
		}, sKeep); err != nil {
			return err
		}
		if _, err := tx.UpsertMessage(model.MessageRecord{
			Agent: "claude", SessionID: "abcdef1234567890", TSMs: 1700000002000, Role: "assistant",
			Text: "fixed it", Model: "claude-opus-4",
			Tools:   []model.ToolCall{{Name: "Bash", InputSummary: "go test", Output: "ok"}},
			Locator: model.NewJSONLLocator(liveKeep, 2),
			Usage:   model.MakeUsage(model.UsageInput{UncachedInput: 25000, CacheRead: 1000, Output: 500, CostUSD: floatPtr(0.15)}),
		}, sKeep); err != nil {
			return err
		}
		if err := tx.RefreshSessionStats(sKeep); err != nil {
			return err
		}
		if err := tx.FillSessionTitle(sKeep); err != nil {
			return err
		}
		if err := tx.SetSource(liveKeep, "claude", "claude:abcdef1234567890", 3, 1, map[string]any{"offset": 3}, "live", ""); err != nil {
			return err
		}

		// Missing live file session
		sGone, _ := tx.UpsertSession(model.SessionMeta{Agent: "kimi", SessionID: "gone-sess", FilePath: liveGone}, false)
		_, _ = tx.UpsertMessage(model.MessageRecord{
			Agent: "kimi", SessionID: "gone-sess", TSMs: 1700000003000, Role: "user",
			Text: "GONE_MARKER_XYZ", Locator: model.NewJSONLLocator(liveGone, 1),
		}, sGone)
		_ = tx.SetSource(liveGone, "kimi", "kimi:gone-sess", 10, 1, nil, "live", "")

		// Offline archive session (must NOT be pruned)
		sOff, _ := tx.UpsertSession(model.SessionMeta{
			Agent: "claude", SessionID: "offline-keep", Storage: "archive",
			ArchiveMount: "m-off", ArchiveRelpath: "claude/off.sdx", FilePath: "sdx://m-off/claude/off.sdx",
		}, false)
		_, _ = tx.UpsertMessage(model.MessageRecord{
			Agent: "claude", SessionID: "offline-keep", TSMs: 1700000004000, Role: "user",
			Text: "OFFLINE_KEEP_MARKER", Locator: model.NewSDXLocator("m-off", "claude/off.sdx", 0, "offline-keep", 0, 0, 0),
		}, sOff)
		_ = tx.SetSource("sdx://m-off/claude/off.sdx", "claude", "claude:offline-keep", 10, 1, nil, "archive", "m-off")

		return tx.MarkScan()
	})
	if err != nil {
		t.Fatalf("WithTx: %v", err)
	}

	// Prune missing sources
	removed, err := idx.PruneMissingSources(nil)
	if err != nil || removed != 1 {
		t.Fatalf("PruneMissingSources = (%d, %v), want (1, nil)", removed, err)
	}
	if s, _ := idx.GetSession("kimi", "gone-sess"); s != nil {
		t.Fatal("gone live session should be pruned")
	}
	if ftsMatchCount(t, idx, "GONE_MARKER_XYZ") != 0 {
		t.Fatal("pruned source FTS postings should be deleted")
	}
	if s, _ := idx.GetSession("claude", "offline-keep"); s == nil {
		t.Fatal("offline archive session must not be pruned")
	}

	// ResolveSession: exact, prefix, suffix, auto agent
	for _, tc := range []struct{ ag, id string }{
		{"claude", "abcdef1234567890"},
		{"auto", "abcdef12"},
		{"", "1234567890"},
	} {
		got, err := idx.ResolveSession(tc.ag, tc.id)
		if err != nil || got == nil || got.SessionID != "abcdef1234567890" {
			t.Fatalf("ResolveSession(%q, %q) = (%+v, %v)", tc.ag, tc.id, got, err)
		}
		if got.Title != "please fix the build" {
			t.Fatalf("FillSessionTitle = %q", got.Title)
		}
	}

	// Usage breakdown + large cache miss detection
	keepRow, _ := idx.GetSession("claude", "abcdef1234567890")
	bd, err := idx.SessionUsageBreakdown(keepRow.ID)
	if err != nil || bd == nil {
		t.Fatalf("SessionUsageBreakdown: %v", err)
	}
	if bd.Usage.LargeCacheMisses != 1 || len(bd.CacheMissEvents) != 1 || bd.CacheMissEvents[0].Reason != "cold_start" {
		t.Fatalf("unexpected breakdown: %+v", bd)
	}

	// Analytics: Stats / AgentCounts / ToolCounts / ModelStats / LastScanTS
	st, err := idx.Status()
	if err != nil || st.Sessions != 2 || st.LiveSessions != 1 || st.ArchivedSessions != 1 || st.Messages != 3 {
		t.Fatalf("Status = %+v, err=%v", st, err)
	}
	if ts, err := idx.LastScanTS(); err != nil || ts == 0 {
		t.Fatalf("LastScanTS = (%d, %v)", ts, err)
	}
	tools, err := idx.ToolCounts("claude", "live")
	if err != nil || len(tools) != 1 || tools[0].Tool != "Bash" || tools[0].Count != 1 {
		t.Fatalf("ToolCounts = (%+v, %v)", tools, err)
	}
	models, err := idx.ModelStats(index.ModelStatsOptions{Agents: []string{"claude"}, Storage: "live"})
	if err != nil || len(models) != 1 || models[0].Model != "claude-opus-4" || models[0].Usage.LargeCacheMisses != 1 {
		t.Fatalf("ModelStats = (%+v, %v)", models, err)
	}
	agents, err := idx.AgentCounts("all")
	if err != nil || len(agents) != 1 || agents[0].Agent != "claude" {
		t.Fatalf("AgentCounts = (%+v, %v)", agents, err)
	}

	// Compact (VACUUM + wal_checkpoint)
	if err := idx.Compact(); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// Read-only open rejects writes cleanly
	ro, err := index.Open(dbPath, index.WithReadOnly(true))
	if err != nil {
		t.Fatalf("Open read-only: %v", err)
	}
	defer ro.Close()
	if err := ro.SetMeta("x", "y"); !errors.Is(err, index.ErrReadOnly) {
		t.Fatalf("read-only SetMeta err = %v, want ErrReadOnly", err)
	}
	if roStats, err := ro.Stats(); err != nil || roStats.Messages != 3 {
		t.Fatalf("read-only Stats = (%+v, %v)", roStats, err)
	}
}

func TestConcurrentReadsAndWritesUnderRace(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "concurrent.sqlite")
	idx, err := index.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer idx.Close()

	srow, err := idx.UpsertSession(model.SessionMeta{Agent: "claude", SessionID: "conc-1"}, false)
	if err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}

	var wg sync.WaitGroup
	// 2 writer goroutines + 4 concurrent reader goroutines
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				line := worker*100 + i + 1
				_, err := idx.UpsertMessage(model.MessageRecord{
					Agent:     "claude",
					SessionID: "conc-1",
					TSMs:      int64(1700000000000 + line),
					Role:      "user",
					Text:      fmt.Sprintf("concurrent msg %d-%d 优化", worker, i),
					Locator:   model.NewJSONLLocator("/tmp/conc.jsonl", line),
				}, srow)
				if err != nil {
					t.Errorf("writer %d iter %d: %v", worker, i, err)
					return
				}
			}
		}(w)
	}

	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := idx.Stats(); err != nil {
					t.Errorf("reader Stats: %v", err)
					return
				}
				if _, err := idx.AgentCounts("all"); err != nil {
					t.Errorf("reader AgentCounts: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	if err := idx.RefreshSessionStats(srow); err != nil {
		t.Fatalf("RefreshSessionStats: %v", err)
	}
	st, err := idx.Stats()
	if err != nil || st.Messages != 40 {
		t.Fatalf("expected 40 messages after concurrent writes, got %+v err=%v", st, err)
	}
}

func TestResolveSessionAmbiguousAndBackfillTools(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ambig.sqlite")
	idx, err := index.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer idx.Close()

	s1, _ := idx.UpsertSession(model.SessionMeta{Agent: "claude", SessionID: "shared-prefix-aaa"}, false)
	_, _ = idx.UpsertSession(model.SessionMeta{Agent: "claude", SessionID: "shared-prefix-bbb"}, false)

	if _, err := idx.ResolveSession("claude", "shared-prefix-"); !errors.Is(err, index.ErrAmbiguousSession) {
		t.Fatalf("expected ErrAmbiguousSession, got %v", err)
	}

	// Test BackfillMessageTools
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "shared-prefix-aaa", TSMs: 1000, Role: "assistant",
		Tools:   []model.ToolCall{{Name: "Read", InputSummary: "a.go"}, {Name: "Edit", InputSummary: "a.go"}},
		Locator: model.NewJSONLLocator("/tmp/a.jsonl", 1),
	}, s1)
	if _, err := idx.Conn().Exec("DELETE FROM message_tools"); err != nil {
		t.Fatal(err)
	}
	_ = idx.SetMeta("tools_indexed", "0")
	// Even before backfill, ToolCounts falls back to json_each(m.tools)
	fallback, err := idx.ToolCounts("claude", "")
	if err != nil || len(fallback) != 2 {
		t.Fatalf("fallback ToolCounts = (%+v, %v)", fallback, err)
	}
	n, err := idx.BackfillMessageTools()
	if err != nil || n != 2 {
		t.Fatalf("BackfillMessageTools = (%d, %v), want (2, nil)", n, err)
	}
	if ok, _ := idx.ToolsIndexed(); !ok {
		t.Fatal("expected ToolsIndexed() == true after backfill")
	}
	// DeleteSession cleanly removes one session and its FTS/tools
	del, err := idx.DeleteSession("claude", "shared-prefix-aaa")
	if err != nil || del != 1 {
		t.Fatalf("DeleteSession = (%d, %v), want (1, nil)", del, err)
	}
	if tools, _ := idx.ToolCounts("claude", ""); len(tools) != 0 {
		t.Fatalf("expected 0 tools after DeleteSession, got %+v", tools)
	}
}

func TestThinIndexCapsSubagentBreakdownRebuildAndSources(t *testing.T) {
	dir := t.TempDir()
	// Opening a missing file read-only must fail and NOT create the file.
	missingDB := filepath.Join(dir, "does-not-exist.sqlite")
	if _, err := index.Open(missingDB, index.WithReadOnly(true)); err == nil {
		t.Fatal("expected error opening missing DB read-only")
	}
	if _, err := os.Stat(missingDB); !os.IsNotExist(err) {
		t.Fatal("read-only Open must not create missing DB file")
	}

	dbPath := filepath.Join(dir, "thin#caps 1.sqlite")
	idx, err := index.Open(
		dbPath,
		index.WithStoreExcerptCap(16),
		index.WithIndexToolOutputCap(12),
		index.WithCacheMissThreshold(1000),
	)
	if err != nil {
		t.Fatalf("Open with thin caps: %v", err)
	}
	defer idx.Close()

	// EnsureSessionRow placeholder + subsequent UpsertSession enrichment
	pRow, err := idx.EnsureSessionRow("claude", "parent-1", 0)
	if err != nil || pRow <= 0 {
		t.Fatalf("EnsureSessionRow = (%d, %v)", pRow, err)
	}
	pRow2, err := idx.UpsertSession(model.SessionMeta{
		Agent: "claude", SessionID: "parent-1", Title: "Parent Session", Cwd: "/proj",
	}, false)
	if err != nil || pRow2 != pRow {
		t.Fatalf("UpsertSession after EnsureSessionRow = (%d, %v), want %d", pRow2, err, pRow)
	}

	// Message stored excerpt capped to 16 runes; tool output capped to 12 runes in BOTH preview & FTS!
	mid, err := idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "parent-1", TSMs: 1000, Role: "assistant",
		Text:      "0123456789abcdef_TAILTEXT",
		Reasoning: "0123456789abcdef_TAILREASON",
		Model:     "claude-sonnet-4",
		Tools:     []model.ToolCall{{Name: "Bash", InputSummary: "cmd", Output: "HEAD_OUTPUT_TAILOUT"}},
		Locator:   model.NewJSONLLocator("/tmp/p1.jsonl", 1),
		Usage:     model.MakeUsage(model.UsageInput{UncachedInput: 1500, CacheRead: 100, Output: 200, CostUSD: floatPtr(0.02)}),
	}, pRow)
	if err != nil {
		t.Fatalf("UpsertMessage thin: %v", err)
	}
	mrow, _ := idx.GetMessage(mid)
	if mrow.Text != "0123456789abcdef" || mrow.Reasoning != "0123456789abcdef" {
		t.Fatalf("thin excerpt caps not applied: text=%q reasoning=%q", mrow.Text, mrow.Reasoning)
	}
	if len(mrow.Tools) != 1 || mrow.Tools[0].OutputPreview != "HEAD_OUTPUT_" {
		t.Fatalf("thin tool output preview cap not applied: %+v", mrow.Tools)
	}
	if ftsMatchCount(t, idx, "HEAD_OUTPUT_") != 1 || ftsMatchCount(t, idx, "TAILOUT") != 0 {
		t.Fatal("thin index_tool_output_cap should bound FTS outputs column")
	}

	// Inline subagent message + linked child subagent session
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "parent-1", TSMs: 2000, Role: "assistant",
		Text: "inline subagent", Model: "claude-haiku", Subagent: true, SubagentID: "sub-inline-1",
		Locator: model.NewJSONLLocator("/tmp/p1.jsonl", 2),
		Usage:   model.MakeUsage(model.UsageInput{UncachedInput: 500, CacheRead: 500, Output: 100, CostUSD: floatPtr(0.005)}),
	}, pRow)
	_ = idx.RefreshSessionStats(pRow)

	cRow, _ := idx.UpsertSession(model.SessionMeta{
		Agent: "claude", SessionID: "child-1", Title: "Child Judge", Subagent: true, ParentSessionID: "parent-1",
	}, false)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "child-1", TSMs: 3000, Role: "assistant",
		Text: "child output", Model: "claude-haiku", Subagent: true,
		Locator: model.NewJSONLLocator("/tmp/c1.jsonl", 1),
		Usage:   model.MakeUsage(model.UsageInput{UncachedInput: 400, CacheRead: 600, Output: 80, CostUSD: floatPtr(0.004)}),
	}, cRow)
	_ = idx.RefreshSessionStats(cRow)

	pBreakdown, err := idx.SessionUsageBreakdown(pRow)
	if err != nil {
		t.Fatalf("parent SessionUsageBreakdown: %v", err)
	}
	if len(pBreakdown.Subagents) != 2 || pBreakdown.UsageWithChildren.InputTokens != 3600 {
		t.Fatalf("unexpected parent breakdown: %+v", pBreakdown)
	}
	cBreakdown, err := idx.SessionUsageBreakdown(cRow)
	if err != nil || cBreakdown.ParentSession == nil || !cBreakdown.ParentSession.Indexed || cBreakdown.ParentSession.Title != "Parent Session" {
		t.Fatalf("unexpected child ParentSession: %+v err=%v", cBreakdown, err)
	}

	// ClearLiveSourcesForSessions (both file-based & sqlite agents)
	_ = idx.SetSource("/tmp/p1.jsonl", "claude", "claude:parent-1", 10, 10, map[string]any{"offset": 10}, "live", "")
	_ = idx.SetSource("/tmp/zcode.sqlite", "zcode", "zcode:all", 10, 10, nil, "live", "")
	if n, err := idx.ClearLiveSourcesForSessions("claude", []string{"parent-1"}); err != nil || n != 1 {
		t.Fatalf("ClearLiveSourcesForSessions claude = (%d, %v)", n, err)
	}
	if n, err := idx.ClearLiveSourcesForSessions("zcode", []string{"any"}); err != nil || n != 1 {
		t.Fatalf("ClearLiveSourcesForSessions zcode = (%d, %v)", n, err)
	}
	if src, _ := idx.GetSource("/tmp/p1.jsonl"); src != nil {
		t.Fatal("expected claude live source cleared")
	}

	// Rebuild drops all content and resets clean v7 schema
	if err := idx.Rebuild(); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	st, err := idx.Stats()
	if err != nil || st.Sessions != 0 || st.Messages != 0 || !st.ToolsIndexed {
		t.Fatalf("post-Rebuild Stats = %+v, err=%v", st, err)
	}
	if ftsMatchCount(t, idx, "HEAD_OUTPUT_") != 0 {
		t.Fatal("FTS table should be empty after Rebuild")
	}
}

func TestMessagesSrcIndexAndFastDelete(t *testing.T) {
	idx, err := index.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer idx.Close()

	rows, err := idx.ReadConn().Query("EXPLAIN QUERY PLAN SELECT id FROM messages WHERE src=?", "/tmp/a.jsonl")
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	if !strings.Contains(plan.String(), "idx_messages_src") {
		t.Fatalf("expected idx_messages_src in query plan, got:\n%s", plan.String())
	}

	if n, err := idx.DeleteMessagesForSrc("/tmp/nonexistent.jsonl"); err != nil || n != 0 {
		t.Fatalf("DeleteMessagesForSrc nonexistent = (%d, %v), want (0, nil)", n, err)
	}
}
