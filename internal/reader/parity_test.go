package reader_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/exporter"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/reader"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/search"
)

func intPtr(v int) *int       { return &v }
func boolPtr(v bool) *bool    { return &v }

// Covers all remaining tests/test_reader.py scenarios (Kimi around_message_id pulling
// main+subagent context, Qoder untruncated 优惠券 text, around+role filter centering),
// ReadSessionMessages full filter/slice/grep(incl. tool input)/clip/ToMap matrix,
// ReadContextText BOM/zstd/sqlite/offline graceful "", and ExportSession full/raw/no-usage.
func TestReaderParityFullOptionsAndAllStorageTypes(t *testing.T) {
	idx, cfg, dir := seedReaderEnv(t)

	// Add a Kimi session (main + subagent) and a Qoder session (优惠券) into the same env
	kimiDir := filepath.Join(dir, "kimi")
	kimiSID := "session_kimi_read_1"
	kimiSessDir := filepath.Join(kimiDir, "sessions", "wd_1", kimiSID)
	_ = os.MkdirAll(filepath.Join(kimiSessDir, "agents", "main"), 0o755)
	_ = os.MkdirAll(filepath.Join(kimiSessDir, "agents", "agent-35"), 0o755)
	_ = os.WriteFile(filepath.Join(kimiSessDir, "state.json"), []byte(
		`{"id":"`+kimiSID+`","version":2,"cwd":"/home/user/kimi-demo","createdAt":1730000000000,"updatedAt":1730000060000,"agents":{"main":{"type":"main"},"agent-35":{"type":"sub","parentAgentId":"main"}}}`,
	), 0o644)
	_ = os.WriteFile(filepath.Join(kimiSessDir, "agents", "main", "wire.jsonl"), []byte(strings.Join([]string{
		`{"type":"agent.message.appended","agentId":"main","time":1730000001000,"message":{"tracked":true,"createdAt":"2026-10-22T03:00:01.000Z","message":{"role":"user","content":[{"type":"text","text":"统计 vBookmarks 的书签数量"}]}}}`,
		`{"type":"agent.message.appended","agentId":"main","time":1730000002000,"message":{"tracked":true,"createdAt":"2026-10-22T03:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"查询书签表"}]}}}`,
	}, "\n")+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(kimiSessDir, "agents", "agent-35", "wire.jsonl"), []byte(
		`{"type":"agent.message.appended","agentId":"agent-35","time":1730000009000,"message":{"tracked":true,"createdAt":"2026-10-22T03:00:09.000Z","message":{"role":"assistant","content":[{"type":"text","text":"子代理完成检索 ch011"}]}}}`+"\n",
	), 0o644)

	qoderDir := filepath.Join(dir, "qoder")
	qoderSID := "qoder-read-1"
	qoderFile := filepath.Join(qoderDir, "projects", "-home-user-shop", qoderSID+".jsonl")
	_ = os.MkdirAll(filepath.Dir(qoderFile), 0o755)
	// Prefix with UTF-8 BOM to also exercise ReadContextText BOM stripping!
	qoderLong := "给购物车加个优惠券入口 " + strings.Repeat("b", 2600) + " QODER_TAIL_99"
	_ = os.WriteFile(qoderFile, append([]byte{0xEF, 0xBB, 0xBF}, []byte(
		`{"type":"user","uuid":"q1","sessionId":"`+qoderSID+`","timestamp":"2026-10-21T08:30:00.000Z","cwd":"/home/user/shop","message":{"role":"user","content":"`+qoderLong+`"}}`+"\n"+
			`{"type":"assistant","uuid":"q2","sessionId":"`+qoderSID+`","timestamp":"2026-10-21T08:30:10.000Z","cwd":"/home/user/shop","message":{"role":"assistant","content":[{"type":"text","text":"<system-reminder>hide me</system-reminder>\n好的，先看组件"},{"type":"tool_use","id":"tq1","name":"EnterWorktree","input":{"secret_key":"TOOL_INPUT_NEEDLE_77"}}]}}`+"\n",
	)...), 0o644)

	cfg.Providers["kimi"] = kimiDir
	cfg.Providers["qoder"] = qoderDir
	cfg.KimiDir = kimiDir
	cfg.QoderDir = qoderDir

	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Only: []string{"kimi", "qoder"}}); err != nil {
		t.Fatalf("Scan kimi+qoder: %v", err)
	}

	// 1. Port of test_reader.py::test_around_context_window (Kimi subagent hit pulls main flow!)
	kHits, err := search.SearchMessages(idx, search.SearchOptions{Query: "ch011", Agents: []string{"kimi"}})
	if err != nil || kHits.Total != 1 {
		t.Fatalf("kimi ch011 search = (%+v, %v)", kHits, err)
	}
	kMid := kHits.Items[0].ID
	kAround, err := reader.ReadSessionMessages(idx, cfg, "kimi", kimiSID, reader.ReadSessionOptions{
		AroundMessageID: &kMid,
		Context:         5,
	})
	if err != nil || kAround == nil {
		t.Fatalf("kimi around = (%+v, %v)", kAround, err)
	}
	hasMain, hasSub := false, false
	for _, m := range kAround.Messages {
		if strings.Contains(m.Record.Text, "vBookmarks") {
			hasMain = true
		}
		if strings.Contains(m.Record.Text, "ch011") {
			hasSub = true
		}
	}
	if !hasMain || !hasSub {
		t.Fatalf("expected both main vBookmarks and subagent ch011 in around window: %+v", kAround.Messages)
	}

	// 2. Port of test_reader.py::test_session_messages_full_text_not_truncated_by_index (Qoder)
	qHits, _ := search.SearchMessages(idx, search.SearchOptions{Query: "优惠券", Agents: []string{"qoder"}})
	qMid := qHits.Items[0].ID
	qAround, err := reader.ReadSessionMessages(idx, cfg, "qoder", qoderSID, reader.ReadSessionOptions{
		AroundMessageID: &qMid,
		Context:         2,
	})
	if err != nil || qAround == nil || !strings.HasPrefix(qAround.Messages[0].Record.Text, "给购物车加个优惠券入口") || !strings.HasSuffix(qAround.Messages[0].Record.Text, "QODER_TAIL_99") {
		t.Fatalf("qoder full text = (%+v, %v)", qAround, err)
	}

	// 3. Port of test_exporter.py::test_reader_around_with_role_filter_still_centers
	cHits, _ := search.SearchMessages(idx, search.SearchOptions{Query: "TAILMARKER7f3a", Agents: []string{"claude"}})
	cUserMid := cHits.Items[0].ID
	cCentered, err := reader.ReadSessionMessages(idx, cfg, "claude", "c-read-1", reader.ReadSessionOptions{
		Role:            "assistant",
		AroundMessageID: &cUserMid,
		Context:         1,
	})
	if err != nil || cCentered == nil || cCentered.Returned != 1 || cCentered.Messages[0].Record.Role != "assistant" || cCentered.Messages[0].Index != 1 {
		t.Fatalf("around + role filter centering = (%+v, %v)", cCentered, err)
	}

	// Wrong-session AroundMessageID must return an error
	if _, err := reader.ReadSessionMessages(idx, cfg, "qoder", qoderSID, reader.ReadSessionOptions{
		AroundMessageID: &cUserMid,
	}); err == nil {
		t.Fatal("expected error when around_message_id belongs to another session")
	}

	// 4. Full ReadSessionMessages options: Grep matching tool.Input (parity fix!), Context, invalid regex,
	// Start/End (negative), Tail, Offset/Limit, Subagent, Tools, TSFrom/TSTo, IncludeRaw, StripReminders, Max*Chars, ToMap()
	grepIn, err := reader.ReadSessionMessages(idx, cfg, "qoder", qoderSID, reader.ReadSessionOptions{
		Grep:           "TOOL_INPUT_NEEDLE_77",
		Context:        1,
		StripReminders: true,
		IncludeRaw:     true,
	})
	if err != nil || grepIn == nil || grepIn.Returned != 2 {
		t.Fatalf("grep matching tool.Input + context = (%+v, %v)", grepIn, err)
	}
	if strings.Contains(grepIn.Messages[1].Record.Text, "<system-reminder>") {
		t.Fatalf("StripReminders did not strip reminder: %q", grepIn.Messages[1].Record.Text)
	}
	if grepIn.Messages[0].Raw == nil {
		t.Fatal("expected Raw record when IncludeRaw=true")
	}
	// Verify ToMap() JSON shape
	payload := grepIn.ToMap()
	rawJSON, err := json.Marshal(payload)
	if err != nil || !strings.Contains(string(rawJSON), `"archive_online":true`) || !strings.Contains(string(rawJSON), `"raw":`) {
		t.Fatalf("ToMap JSON shape = %s err=%v", rawJSON, err)
	}

	// Invalid grep regex falls back to literal safely
	if rLit, err := reader.ReadSessionMessages(idx, cfg, "qoder", qoderSID, reader.ReadSessionOptions{Grep: "[unclosed"}); err != nil || rLit.Returned != 0 {
		t.Fatalf("invalid grep regex fallback = (%+v, %v)", rLit, err)
	}
	// Negative start/end, tail, offset/limit, tools, subagent, ts_from/ts_to, Max*Chars clipping
	negStart, negEnd := -2, -1
	if rSlice, err := reader.ReadSessionMessages(idx, cfg, "claude", "c-read-1", reader.ReadSessionOptions{
		Start: &negStart, End: &negEnd, MaxTextChars: 5, MaxThinkingChars: 5, MaxToolOutputChars: 5,
	}); err != nil || rSlice.Returned != 1 || !strings.Contains(rSlice.Messages[0].Record.Text, "truncated") || !strings.Contains(rSlice.Messages[0].Record.Reasoning, "truncated") {
		t.Fatalf("negative slice + clip = (%+v, %v)", rSlice, err)
	}
	if rTail, err := reader.ReadSessionMessages(idx, cfg, "claude", "c-read-1", reader.ReadSessionOptions{Tail: intPtr(1)}); err != nil || rTail.Returned != 1 || rTail.Messages[0].Index != 2 {
		t.Fatalf("tail=1 = (%+v, %v)", rTail, err)
	}
	if rLim, err := reader.ReadSessionMessages(idx, cfg, "claude", "c-read-1", reader.ReadSessionOptions{Offset: 1, Limit: intPtr(1), Tools: []string{"bash"}, Subagent: boolPtr(false)}); err != nil || rLim.Total != 1 || rLim.Returned != 0 {
		t.Fatalf("offset+limit+tools+subagent = (%+v, %v)", rLim, err)
	}
	tsFrom := int64(1792490000000)
	tsTo := int64(1792500000000)
	if rTS, err := reader.ReadSessionMessages(idx, cfg, "zcode", "zc-read-1", reader.ReadSessionOptions{TSFrom: &tsFrom, TSTo: &tsTo}); err != nil || rTS.Returned != 1 {
		t.Fatalf("ts_from/ts_to = (%+v, %v)", rTS, err)
	}

	// 5. ReadContextText across BOM JSONL, zstd (dsh), SQLite (zcode), and offline SDX (must return "", NOT error!)
	qTailHits, _ := search.SearchMessages(idx, search.SearchOptions{
		Query: "QODER_TAIL_99", Agents: []string{"qoder"}, ContextText: reader.ContextTextFunc(cfg),
	})
	if qTailHits.Total != 1 || !strings.HasPrefix(qTailHits.Items[0].Snippet, "[source] ") {
		t.Fatalf("BOM JSONL deep snippet = %+v", qTailHits)
	}
	dHits, _ := search.SearchMessages(idx, search.SearchOptions{Query: "deploy", Agents: []string{"dsh"}})
	if ctxZstd := reader.ReadContextText(cfg, "dsh", dHits.Items[0].Locator, 5000); !strings.Contains(ctxZstd, "deploy") {
		t.Fatalf("ReadContextText zstd = %q", ctxZstd)
	}
	zHits, _ := search.SearchMessages(idx, search.SearchOptions{Query: "构建失败", Agents: []string{"zcode"}})
	if ctxSQL := reader.ReadContextText(cfg, "zcode", zHits.Items[0].Locator); !strings.Contains(ctxSQL, "构建失败") {
		t.Fatalf("ReadContextText sqlite = %q", ctxSQL)
	}

	// 6. ExportSession with preset "all" (raw included), --no-usage, and RelocatedCheckFunc
	expAll, err := reader.ExportSession(idx, cfg, "claude", "c-read-1", exporter.Options{
		Format: "json", Parts: "all", IncludeUsage: boolPtr(false),
	})
	if err != nil || expAll == nil || !strings.Contains(expAll.Content, `"raw"`) || strings.Contains(expAll.Content, `"cache_miss_events"`) {
		t.Fatalf("ExportSession(all, --no-usage) = (%+v, %v)", expAll, err)
	}

	// RelocatedCheckFunc & ExportSession relocated error
	_ = archive.RecordRelocationStub(cfg.ArchiveDir, archive.RelocationStub{
		Agent: "claude", SessionID: "moved-exp-1", DestLabel: "HomeNAS", MovedAt: 1735689600000,
	})
	relMap := reader.RelocatedCheckFunc(cfg)("claude", "moved-exp-1")
	if relMap == nil || relMap["dest_label"] != "HomeNAS" || !strings.Contains(relMap["message"].(string), "HomeNAS") {
		t.Fatalf("RelocatedCheckFunc = %+v", relMap)
	}
	if _, err := reader.ExportSession(idx, cfg, "claude", "moved-exp-1", exporter.Options{Format: "markdown"}); !errors.Is(err, model.ErrArchiveRelocated) {
		t.Fatalf("ExportSession relocated err = %v", err)
	}
	if resNil, err := reader.ExportSession(idx, cfg, "claude", "definitely-missing", exporter.Options{Format: "markdown"}); err != nil || resNil != nil {
		t.Fatalf("ExportSession missing = (%+v, %v)", resNil, err)
	}

	// Offline SDX ReadContextText degrades gracefully to "" (unlike ReadSessionMessages which returns ArchiveOfflineError)
	arcHits, _ := search.SearchMessages(idx, search.SearchOptions{Query: "ARC_DEEP_TOKEN"})
	_ = os.Remove(filepath.Join(cfg.ArchiveDir, archive.SentinelFilename))
	if offCtx := reader.ReadContextText(cfg, "kimi", arcHits.Items[0].Locator); offCtx != "" {
		t.Fatalf("offline SDX ReadContextText should return empty string, got %q", offCtx)
	}
	if reader.CheckRelocatedSession(nil, "claude", "x") != nil {
		t.Fatal("CheckRelocatedSession(nil) should return nil")
	}
	_ = &config.Config{}
}
