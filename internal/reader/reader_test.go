package reader_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	_ "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/exporter"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/reader"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/search"
)

func seedReaderEnv(t *testing.T) (*index.Index, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, "claude")
	dshDir := filepath.Join(dir, "dsh")
	zcodeDB := filepath.Join(dir, "zcode", "db.sqlite")
	archiveDir := filepath.Join(dir, "archive")

	// Claude JSONL with tool_result carrier + long tail message beyond 2 KB excerpt
	claudeProj := filepath.Join(claudeDir, "projects", "-home-user-proj")
	_ = os.MkdirAll(claudeProj, 0o755)
	claudeFile := filepath.Join(claudeProj, "c-read-1.jsonl")
	longPrompt := "给购物车加个优惠券入口 " + strings.Repeat("a", 2500) + " TAILMARKER7f3a"
	lines := []string{
		`{"type":"user","uuid":"u1","sessionId":"c-read-1","timestamp":"2026-10-20T10:00:00.000Z","cwd":"/home/user/proj","message":{"role":"user","content":"` + longPrompt + `"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"c-read-1","timestamp":"2026-10-20T10:01:00.000Z","cwd":"/home/user/proj","message":{"role":"assistant","model":"claude-test-1","usage":{"input_tokens":1000,"cache_read_input_tokens":2000,"output_tokens":300},"content":[{"type":"thinking","thinking":"analyzing cart"},{"type":"text","text":"added coupon"},{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"go test"}}]}}`,
		`{"type":"user","uuid":"u2","sessionId":"c-read-1","timestamp":"2026-10-20T10:01:05.000Z","cwd":"/home/user/proj","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"boot ok"}]}}`,
	}
	_ = os.WriteFile(claudeFile, []byte(strings.Join(lines, "\n")+"\n"), 0o644)

	// dsh zstd session (<dsh>/sessions/<proj>/<sessionID>/session.v4.jsonl.zstd)
	dshSessDir := filepath.Join(dshDir, "sessions", "p1", "dsh-read-1")
	_ = os.MkdirAll(dshSessDir, 0o755)
	dshFile := filepath.Join(dshSessDir, "session.v4.jsonl.zstd")
	dshRaw := strings.Join([]string{
		`{"type":"session","cwd":"/home/user/dsh","time":"2026-10-21T08:00:00Z"}`,
		`{"type":"user/message","time":"2026-10-21T08:00:01Z","data":{"content":"please deploy now"}}`,
		`{"type":"assistant/message","time":"2026-10-21T08:00:05Z","data":{"message":{"role":"assistant","source":{"model":"deepseek-test"},"content":[{"type":"text","text":"deploying"}]}}}`,
	}, "\n") + "\n"
	enc, _ := zstd.NewWriter(nil)
	_ = os.WriteFile(dshFile, enc.EncodeAll([]byte(dshRaw), nil), 0o644)
	_ = enc.Close()

	// ZCode SQLite session
	_ = os.MkdirAll(filepath.Dir(zcodeDB), 0o755)
	zdb, _ := sql.Open("sqlite3", zcodeDB)
	_, _ = zdb.Exec(`
		CREATE TABLE session (id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
		CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT);
		CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT);
		INSERT INTO session VALUES('zc-read-1', '', '/home/user/z', 'ZCode Read', 1792490000000, 1792490005000);
		INSERT INTO message VALUES('zm1', 'zc-read-1', 1792490001000, '{"role":"user"}');
		INSERT INTO part VALUES('zp1', 'zm1', 'zc-read-1', 1792490001000, '{"type":"text","text":"构建失败 in zcode"}');
	`)
	_ = zdb.Close()

	// Archived session in archiveDir
	_, _ = archive.EnsureArchiveRoot(archiveDir, &archive.MountOptions{Label: "local-arc"})
	_, err := archive.WriteBundle(
		archiveDir,
		"kimi",
		[]archive.CanonicalSessionInput{{
			Meta: model.SessionMeta{
				Agent: "kimi", SessionID: "kimi-arc-read", Title: "Archived Kimi", FirstTS: 1700000001000, LastTS: 1700000002000,
			},
			Messages: []model.MessageRecord{
				{Agent: "kimi", SessionID: "kimi-arc-read", TSMs: 1700000001000, Role: "user", Text: "archived question " + strings.Repeat("q", 2500) + " ARC_DEEP_TOKEN"},
				{Agent: "kimi", SessionID: "kimi-arc-read", TSMs: 1700000002000, Role: "assistant", Text: "archived answer"},
			},
		}},
		nil,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		IndexPath:  filepath.Join(dir, "index.sqlite"),
		CacheDir:   filepath.Join(dir, "cache"),
		ArchiveDir: archiveDir,
		Providers: map[string]string{
			"claude":      claudeDir,
			"dsh":         dshDir,
			"zcode":       zcodeDB,
			"kimi":        filepath.Join(dir, "missing-kimi"),
			"qoder":       filepath.Join(dir, "missing-qoder"),
			"opencode":    filepath.Join(dir, "missing-opencode.db"),
			"antigravity": filepath.Join(dir, "missing-agy"),
			"copilot":     filepath.Join(dir, "missing-copilot"),
		},
		ClaudeDir:          claudeDir,
		DSHDir:             dshDir,
		ZCodeDB:            zcodeDB,
		CacheMissThreshold: 20000,
	}

	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{}); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	return idx, cfg, dir
}

func TestReaderFullContentSearchSnippetsRawAndExport(t *testing.T) {
	idx, cfg, _ := seedReaderEnv(t)

	// 1. Deep [source] snippet regeneration wired via reader.ContextTextFunc!
	hits, err := search.SearchMessages(idx, search.SearchOptions{
		Query:       "TAILMARKER7f3a",
		ContextText: reader.ContextTextFunc(cfg),
	})
	if err != nil || hits.Total != 1 || !strings.HasPrefix(hits.Items[0].Snippet, "[source] ") || !strings.Contains(hits.Items[0].Snippet, "<mark>TAILMARKER7f3a</mark>") {
		t.Fatalf("live deep snippet failed: %+v err=%v", hits, err)
	}

	// Same for archived .sdx session beyond 2 KB excerpt!
	arcHits, err := search.SearchMessages(idx, search.SearchOptions{
		Query:       "ARC_DEEP_TOKEN",
		ContextText: reader.ContextTextFunc(cfg),
	})
	if err != nil || arcHits.Total != 1 || !strings.HasPrefix(arcHits.Items[0].Snippet, "[source] ") {
		t.Fatalf("archive deep snippet failed: %+v err=%v", arcHits, err)
	}

	// 2. ReadSessionMessages returns untruncated full text + tool_results carrier
	res, err := reader.ReadSessionMessages(idx, cfg, "claude", "c-read-1", reader.ReadSessionOptions{})
	if err != nil || res == nil {
		t.Fatalf("ReadSessionMessages claude: (%+v, %v)", res, err)
	}
	if !strings.HasSuffix(res.Messages[0].Record.Text, "TAILMARKER7f3a") {
		t.Fatal("reader output must not be truncated by index cap")
	}
	hasCarrier := false
	for _, m := range res.Messages {
		if len(m.Record.ToolResults) > 0 && m.Record.ToolResults[0]["preview"] == "boot ok" {
			hasCarrier = true
		}
	}
	if !hasCarrier {
		t.Fatalf("expected tool_result carrier with preview 'boot ok' in reader view")
	}

	// 3. Role filter on dsh + around_message_id window
	dshUser, err := reader.ReadSessionMessages(idx, cfg, "dsh", "dsh-read-1", reader.ReadSessionOptions{Role: "user"})
	if err != nil || dshUser == nil || len(dshUser.Messages) != 1 || !strings.Contains(dshUser.Messages[0].Record.Text, "deploy") {
		t.Fatalf("dsh role filter = (%+v, %v)", dshUser, err)
	}
	aroundID := hits.Items[0].ID
	aroundRes, err := reader.ReadSessionMessages(idx, cfg, "auto", "c-read", reader.ReadSessionOptions{
		AroundMessageID: &aroundID,
		Context:         1,
	})
	if err != nil || aroundRes == nil || len(aroundRes.Messages) != 2 {
		t.Fatalf("around_message_id = (%+v, %v)", aroundRes, err)
	}

	// 4. ReadRaw across SQLite (zcode), Zstd (dsh), and SDX (kimi archive)
	zHits, _ := search.SearchMessages(idx, search.SearchOptions{Query: "构建失败", Agents: []string{"zcode"}})
	zRaw, err := reader.ReadRaw(cfg, "zcode", zHits.Items[0].Locator)
	if err != nil || zRaw["message"] == nil {
		t.Fatalf("ReadRaw zcode = (%+v, %v)", zRaw, err)
	}
	dHits, _ := search.SearchMessages(idx, search.SearchOptions{Query: "deploy", Agents: []string{"dsh"}})
	dRaw, err := reader.ReadRaw(cfg, "dsh", dHits.Items[0].Locator)
	if err != nil || dRaw["type"] == nil {
		t.Fatalf("ReadRaw dsh = (%+v, %v)", dRaw, err)
	}
	aRaw, err := reader.ReadRaw(cfg, "kimi", arcHits.Items[0].Locator)
	if err != nil || !strings.Contains(aRaw["text"].(string), "ARC_DEEP_TOKEN") {
		t.Fatalf("ReadRaw sdx = (%+v, %v)", aRaw, err)
	}

	// 5. ExportSession glues reader + index telemetry + exporter (markdown + outline)
	expMD, err := reader.ExportSession(idx, cfg, "claude", "c-read-1", exporter.Options{Format: "markdown", Parts: "full"})
	if err != nil || expMD == nil || !strings.Contains(expMD.Content, "TAILMARKER7f3a") || !strings.Contains(expMD.Content, "analyzing cart") {
		t.Fatalf("ExportSession markdown failed: (%+v, %v)", expMD, err)
	}
	expOL, err := reader.ExportSession(idx, cfg, "kimi", "kimi-arc-read", exporter.Options{Format: "outline"})
	if err != nil || expOL == nil || expOL.Turns != 1 {
		t.Fatalf("ExportSession outline failed: (%+v, %v)", expOL, err)
	}

	// 6. Missing session returns (nil, nil); relocated ledger stub returns *model.ArchiveRelocatedError
	if missing, err := reader.ReadSessionMessages(idx, cfg, "claude", "nope-missing", reader.ReadSessionOptions{}); err != nil || missing != nil {
		t.Fatalf("missing session = (%+v, %v), want (nil, nil)", missing, err)
	}
	if err := archive.RecordRelocationStub(cfg.ArchiveDir, archive.RelocationStub{
		Agent: "claude", SessionID: "moved-away-1", DestLabel: "HomePC", MovedAt: 1735689600000,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ReadSessionMessages(idx, cfg, "claude", "moved-away-1", reader.ReadSessionOptions{}); !errors.Is(err, model.ErrArchiveRelocated) {
		t.Fatalf("relocated session err = %v, want ErrArchiveRelocated", err)
	}

	// 7. Offline archive mount propagates *model.ArchiveOfflineError cleanly!
	_ = os.Remove(filepath.Join(cfg.ArchiveDir, archive.SentinelFilename))
	if _, err := reader.ReadSessionMessages(idx, cfg, "kimi", "kimi-arc-read", reader.ReadSessionOptions{}); !errors.Is(err, model.ErrArchiveOffline) {
		t.Fatalf("offline archive ReadSessionMessages err = %v, want ErrArchiveOffline", err)
	}
	if _, err := reader.ExportSession(idx, cfg, "kimi", "kimi-arc-read", exporter.Options{Format: "markdown"}); !errors.Is(err, model.ErrArchiveOffline) {
		t.Fatalf("offline archive ExportSession err = %v, want ErrArchiveOffline", err)
	}
}
