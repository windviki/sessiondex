package scanner_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	_ "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/search"
)

func buildLiveFixtures(t *testing.T) (*config.Config, map[string]string) {
	t.Helper()
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, "claude")
	dshDir := filepath.Join(dir, "dsh")
	zcodeDB := filepath.Join(dir, "zcode", "db.sqlite")
	archiveDir := filepath.Join(dir, "archive")

	// 1. Claude JSONL session
	claudeProj := filepath.Join(claudeDir, "projects", "-home-user-proj")
	if err := os.MkdirAll(claudeProj, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeFile := filepath.Join(claudeProj, "claude-s1.jsonl")
	claudeLines := []string{
		`{"type":"user","uuid":"u1","sessionId":"claude-s1","timestamp":"2026-10-20T10:00:00.000Z","cwd":"/home/user/proj","message":{"role":"user","content":"帮我优化 ch011 模块的启动速度"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"claude-s1","timestamp":"2026-10-20T10:01:00.000Z","cwd":"/home/user/proj","message":{"role":"assistant","model":"claude-test-1","usage":{"input_tokens":1000,"cache_read_input_tokens":4000,"output_tokens":200},"content":[{"type":"thinking","thinking":"先查看启动链路"},{"type":"text","text":"优化完成"},{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"pytest -q"}}]}}`,
		`{"type":"user","uuid":"u2","sessionId":"claude-s1","timestamp":"2026-10-20T10:01:05.000Z","cwd":"/home/user/proj","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"boot ok"}]}}`,
	}
	if err := os.WriteFile(claudeFile, []byte(strings.Join(claudeLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. dsh zstd JSONL session (<dsh>/sessions/<proj>/<sessionID>/session.v4.jsonl.zstd)
	dshSessDir := filepath.Join(dshDir, "sessions", "proj1", "dsh-s1")
	if err := os.MkdirAll(dshSessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dshFile := filepath.Join(dshSessDir, "session.v4.jsonl.zstd")
	dshRaw := strings.Join([]string{
		`{"type":"session","cwd":"/home/user/dsh-proj","time":"2026-10-21T08:00:00Z"}`,
		`{"type":"user/message","time":"2026-10-21T08:00:01Z","data":{"content":"deploy script check"}}`,
		`{"type":"assistant/message","time":"2026-10-21T08:00:05Z","data":{"message":{"role":"assistant","source":{"model":"deepseek-test-1"},"content":[{"type":"text","text":"running deploy"},{"type":"tool-call","id":"tc1","name":"bash","arguments":{"command":"echo deploy"}}]}}}`,
		`{"type":"tool/result","time":"2026-10-21T08:00:06Z","data":{"toolCallId":"tc1","message":{"content":[{"type":"tool-result","toolCallId":"tc1","content":"echo deploy ok"}]}}}`,
	}, "\n") + "\n"
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	compressed := enc.EncodeAll([]byte(dshRaw), nil)
	_ = enc.Close()
	if err := os.WriteFile(dshFile, compressed, 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. ZCode SQLite database (2 sessions in 1 DB: main + subagent)
	if err := os.MkdirAll(filepath.Dir(zcodeDB), 0o755); err != nil {
		t.Fatal(err)
	}
	zdb, err := sql.Open("sqlite3", zcodeDB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = zdb.Exec(`
		CREATE TABLE session (id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
		CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT);
		CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT);
		INSERT INTO session VALUES('zc-main', '', '/home/user/zproj', 'ZCode Main', 1792490000000, 1792490010000);
		INSERT INTO session VALUES('sess_subagent_1', 'zc-main', '/home/user/zproj', 'ZCode Sub', 1792490005000, 1792490006000);
		INSERT INTO message VALUES('zm1', 'zc-main', 1792490001000, '{"role":"user"}');
		INSERT INTO part VALUES('zp1', 'zm1', 'zc-main', 1792490001000, '{"type":"text","text":"构建失败 ch011"}');
		INSERT INTO message VALUES('zm2', 'zc-main', 1792490002000, '{"role":"assistant","modelID":"GLM-test-1"}');
		INSERT INTO part VALUES('zp2', 'zm2', 'zc-main', 1792490002000, '{"type":"tool","tool":"Read","state":{"input":{"file_path":"a.go"},"output":"ERROR at ch011"}}');
		INSERT INTO message VALUES('zm3', 'sess_subagent_1', 1792490005000, '{"role":"assistant","modelID":"GLM-test-1"}');
		INSERT INTO part VALUES('zp3', 'zm3', 'sess_subagent_1', 1792490005000, '{"type":"text","text":"zqxsub subagent result"}');
	`)
	if err != nil {
		t.Fatal(err)
	}
	_ = zdb.Close()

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
	return cfg, map[string]string{
		"dir":         dir,
		"claude_file": claudeFile,
		"dsh_file":    dshFile,
		"zcode_db":    zcodeDB,
		"archive_dir": archiveDir,
	}
}

func TestScanIncrementalAppendPruneAndResolveOrRefresh(t *testing.T) {
	cfg, paths := buildLiveFixtures(t)
	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// 1. Initial multi-core scan
	stats, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Concurrency: 4})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if stats.Agents["claude"].Messages != 2 || stats.Agents["dsh"].Messages != 2 || stats.Agents["zcode"].Messages != 3 {
		t.Fatalf("unexpected initial scan stats: claude=%+v dsh=%+v zcode=%+v",
			stats.Agents["claude"], stats.Agents["dsh"], stats.Agents["zcode"])
	}

	// Verify ZCode SQLite single-pass bound messages to their own sessions (2 main + 1 subagent)
	zcMain, _ := idx.GetSession("zcode", "zc-main")
	zcSub, _ := idx.GetSession("zcode", "sess_subagent_1")
	if zcMain == nil || zcMain.MsgCount != 2 || zcSub == nil || zcSub.MsgCount != 1 || !zcSub.Subagent {
		t.Fatalf("zcode session binding wrong: main=%+v sub=%+v", zcMain, zcSub)
	}

	// Verify search works immediately across all 3 scanned agents
	hits, err := search.SearchMessages(idx, search.SearchOptions{Query: "ch011"})
	if err != nil || hits.Total < 2 {
		t.Fatalf("SearchMessages ch011 = (%+v, %v)", hits, err)
	}
	dshHits, err := search.SearchMessages(idx, search.SearchOptions{Query: "echo deploy", Agents: []string{"dsh"}, Fields: []string{"outputs"}})
	if err != nil || dshHits.Total != 1 {
		t.Fatalf("dsh tool output search = (%+v, %v)", dshHits, err)
	}

	// 2. Unchanged rescan skips everything
	stats2, err := scanner.Scan(idx, cfg, scanner.ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if stats2.Agents["claude"].SourcesScanned != 0 || stats2.Agents["claude"].SourcesSkipped < 1 {
		t.Fatalf("unchanged scan should skip claude: %+v", stats2.Agents["claude"])
	}

	// 3. Incremental append to Claude JSONL resumes cleanly
	f, err := os.OpenFile(paths["claude_file"], os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	appendRec, _ := json.Marshal(map[string]any{
		"type": "user", "uuid": "u9", "sessionId": "claude-s1",
		"timestamp": "2026-10-20T11:00:00.000Z", "cwd": "/home/user/proj",
		"message": map[string]any{"role": "user", "content": "新增的增量消息 incremental-marker"},
	})
	_, _ = f.Write(append(appendRec, '\n'))
	_ = f.Close()
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(paths["claude_file"], future, future)

	stats3, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Only: []string{"claude"}})
	if err != nil || stats3.Agents["claude"].SourcesScanned != 1 || stats3.Agents["claude"].Messages != 1 {
		t.Fatalf("incremental append scan = (%+v, %v)", stats3.Agents["claude"], err)
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "incremental-marker"}); h.Total != 1 {
		t.Fatalf("incremental-marker hits = %d, want 1", h.Total)
	}

	// 4. ResolveOrRefresh picks up a brand-new session created after last scan
	newClaude := filepath.Join(filepath.Dir(paths["claude_file"]), "claude-fresh-999.jsonl")
	if err := os.WriteFile(newClaude, []byte(
		`{"type":"user","uuid":"uf1","sessionId":"claude-fresh-999","timestamp":"2026-10-20T12:00:00.000Z","cwd":"/home/user/proj","message":{"role":"user","content":"fresh session"}}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	resolved, scanned, err := scanner.ResolveOrRefresh(idx, cfg, "claude", "claude-fresh")
	if err != nil || resolved == nil || resolved.SessionID != "claude-fresh-999" || len(scanned) != 1 {
		t.Fatalf("ResolveOrRefresh = (%+v, scanned=%v, err=%v)", resolved, scanned, err)
	}

	// 5. Prune removes deleted live source while preserving surviving sessions
	if err := os.Remove(newClaude); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Prune: true}); err != nil {
		t.Fatal(err)
	}
	if s, _ := idx.GetSession("claude", "claude-fresh-999"); s != nil {
		t.Fatal("deleted live file session should be pruned")
	}
}

func TestArchiveScanningCollisionPrecedenceOfflineProtectionAndThinCaps(t *testing.T) {
	cfg, paths := buildLiveFixtures(t)
	onlineRoot := paths["archive_dir"]
	offlineRoot := filepath.Join(paths["dir"], "removable-usb")

	// Create an archive bundle in onlineRoot with thin-index caps configured
	_, err := archive.EnsureArchiveRoot(onlineRoot, &archive.MountOptions{Label: "primary-arc"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = archive.WriteBundle(
		onlineRoot,
		"kimi",
		[]archive.CanonicalSessionInput{{
			Meta: model.SessionMeta{
				Agent: "kimi", SessionID: "kimi-arc-1", Title: "Archived Kimi", FirstTS: 1700000001000, LastTS: 1700000002000,
			},
			Messages: []model.MessageRecord{
				{Agent: "kimi", SessionID: "kimi-arc-1", TSMs: 1700000001000, Role: "user", Text: "0123456789abcdef_TAIL"},
				{Agent: "kimi", SessionID: "kimi-arc-1", TSMs: 1700000002000, Role: "assistant", Text: "ok", Tools: []model.ToolCall{{Name: "Bash", Output: "HEAD_123456_TAILOUT"}}},
			},
		}},
		nil,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	// Create a second mount (currently online, will go offline before --full --agent kimi + prune!)
	_, err = archive.EnsureArchiveRoot(offlineRoot, &archive.MountOptions{Label: "cold-usb", Removable: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = archive.WriteBundle(
		offlineRoot,
		"kimi",
		[]archive.CanonicalSessionInput{{
			Meta: model.SessionMeta{
				Agent: "kimi", SessionID: "kimi-cold-only", Title: "Cold Only", FirstTS: 1700000001000, LastTS: 1700000002000,
			},
			Messages: []model.MessageRecord{
				{Agent: "kimi", SessionID: "kimi-cold-only", TSMs: 1700000001000, Role: "user", Text: "COLD_USB_SURVIVOR"},
			},
		}},
		nil,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	cfg.ArchiveMounts = map[string]string{"usb": offlineRoot}
	cfg.ArchiveStoreExcerptCap = 16
	cfg.ArchiveIndexToolOutputCap = 11

	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	stats, err := scanner.Scan(idx, cfg, scanner.ScanOptions{ArchiveOnly: true})
	if err != nil || stats.Archive == nil || stats.Archive.MountsOnline != 2 || stats.Archive.Sessions != 2 {
		t.Fatalf("ArchiveOnly scan = (%+v, %v)", stats.Archive, err)
	}

	// Verify thin-index caps applied to archived messages
	h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "HEAD_123456"})
	if h.Total != 1 || h.Items[0].Tools[0].OutputPreview != "HEAD_123456" {
		t.Fatalf("thin archive tool cap not applied: %+v", h)
	}
	if hTail, _ := search.SearchMessages(idx, search.SearchOptions{Query: "TAILOUT"}); hTail.Total != 0 {
		t.Fatalf("thin ArchiveIndexToolOutputCap should cap indexed tool output")
	}

	// Unplug removable USB (remove dir) and run --full --agent kimi + Prune:
	// offline cold archive MUST survive untouched!
	if err := os.RemoveAll(offlineRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Full: true, Only: []string{"kimi"}, Prune: true}); err != nil {
		t.Fatalf("full+prune with offline mount: %v", err)
	}
	if cold, _ := idx.GetSession("kimi", "kimi-cold-only"); cold == nil {
		t.Fatal("offline cold USB session MUST survive --full --agent kimi + prune")
	}
	if hCold, _ := search.SearchMessages(idx, search.SearchOptions{Query: "COLD_USB_SURVIVOR"}); hCold.Total != 1 {
		t.Fatalf("offline cold USB session MUST remain searchable: %+v", hCold)
	}
}
