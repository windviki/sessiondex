package search_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/search"
)

func boolPtr(v bool) *bool        { return &v }
func floatPtr(v float64) *float64 { return &v }

func seedSearchIndex(t *testing.T) *index.Index {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "search.sqlite")
	idx, err := index.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })

	nowMs := time.Now().UnixMilli()
	dayAgo := nowMs - 24*3600*1000

	// Mounts
	_ = idx.UpsertArchiveMount(model.ArchiveMount{MountID: "arc-on", Label: "OnlineArc", RootPath: "/mnt/on", Online: true})
	_ = idx.UpsertArchiveMount(model.ArchiveMount{MountID: "arc-off", Label: "ColdArc", RootPath: "/mnt/off", Online: false})

	// 1. Claude session (live, CJK + ASCII + deep tail + thinking + tools + injected user row)
	sClaude, _ := idx.UpsertSession(model.SessionMeta{
		Agent: "claude", SessionID: "claude-sess-001", Title: "优化启动速度",
		Cwd: "/home/user/proj", FilePath: "/tmp/claude1.jsonl",
	}, false)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "claude-sess-001", TSMs: dayAgo + 1000, Role: "user",
		Text:    "帮我优化 ch011 模块的启动速度 Kubernetes deployment",
		Locator: model.NewJSONLLocator("/tmp/claude1.jsonl", 1),
	}, sClaude)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "claude-sess-001", TSMs: dayAgo + 2000, Role: "assistant",
		Text:      "已优化加载逻辑",
		Reasoning: "先查看启动链路并分析性能瓶颈",
		Model:     "claude-test-1",
		Tools: []model.ToolCall{
			{Name: "Bash", InputSummary: "pytest -q", Output: "OUTNEAR3c1d " + strings.Repeat("x", 2000) + " OUTFAR9d31"},
		},
		Locator: model.NewJSONLLocator("/tmp/claude1.jsonl", 2),
		Usage:   model.MakeUsage(model.UsageInput{UncachedInput: 25000, CacheRead: 1000, Output: 500, CostUSD: floatPtr(0.12)}),
	}, sClaude)
	// Long user text with tail marker past 2 KB excerpt
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "claude-sess-001", TSMs: dayAgo + 3000, Role: "user",
		Text:    strings.Repeat("b", 2600) + " TAILMARKER7f3a",
		Locator: model.NewJSONLLocator("/tmp/claude1.jsonl", 3),
	}, sClaude)
	// Harness-injected boilerplate user row
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "claude-sess-001", TSMs: dayAgo + 4000, Role: "user",
		Text:    "<system-reminder>INJECTED_ONLY_TOKEN_999</system-reminder>",
		Locator: model.NewJSONLLocator("/tmp/claude1.jsonl", 4),
	}, sClaude)
	_ = idx.RefreshSessionStats(sClaude)

	// 2. ZCode session (live, assistant hit on ch011, Read tool, GLM model, cheaper cost)
	sZcode, _ := idx.UpsertSession(model.SessionMeta{
		Agent: "zcode", SessionID: "zcode-sess-002", Title: "Fix ch011",
		Cwd: "/home/user/dsh-proj", FilePath: "/tmp/zcode.sqlite",
	}, false)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "zcode", SessionID: "zcode-sess-002", TSMs: nowMs - 3600*1000, Role: "assistant",
		Text:    "fixing ch011 bug in worker",
		Model:   "GLM-test-1",
		Tools:   []model.ToolCall{{Name: "Read", InputSummary: "worker.go", Output: "ERROR at ch011"}},
		Locator: model.NewSQLiteLocator("zcode", "/tmp/zcode.sqlite", "m_z1"),
		Usage:   model.MakeUsage(model.UsageInput{UncachedInput: 4000, CacheRead: 16000, Output: 400, CostUSD: floatPtr(0.02)}),
	}, sZcode)
	_ = idx.RefreshSessionStats(sZcode)

	// 3. Qoder archived session on offline mount (CJK loose match test "宇宙 宙深 深处" + Unicode NFC cwd)
	sQoder, _ := idx.UpsertSession(model.SessionMeta{
		Agent: "qoder", SessionID: "qoder-arc-003", Title: "优惠券逻辑",
		Cwd:     "/Users/alice/\u1112\u1161\u11ab\u1100\u1173\u11af", // NFD Hangul -> normalized NFC in index
		Storage: "archive", ArchiveMount: "arc-off", ArchiveRelpath: "qoder/2026/q3.sdx",
		FilePath: "sdx://arc-off/qoder/2026/q3.sdx", ArchivedAt: dayAgo, SourceHost: "macbook",
	}, false)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "qoder", SessionID: "qoder-arc-003", TSMs: nowMs - 1000, Role: "user",
		Text:    "探索宇宙 aaa 宙深 bbb 深处和优惠券 Kubernetes deployment",
		Model:   "qwen-coder",
		Tools:   []model.ToolCall{{Name: "EnterWorktree", InputSummary: "wt1"}},
		Locator: model.NewSDXLocator("arc-off", "qoder/2026/q3.sdx", 0, "qoder-arc-003", 0, 0, 0),
		Usage:   model.MakeUsage(model.UsageInput{UncachedInput: 1000, CacheRead: 50000, Output: 1000, CostUSD: floatPtr(0.50)}),
	}, sQoder)
	_ = idx.RefreshSessionStats(sQoder)

	_ = idx.MarkScan()
	return idx
}

func TestDateParsing(t *testing.T) {
	now := time.Now().UnixMilli()
	today, err := search.ParseDate("today", false)
	if err != nil || today == nil || now-*today < 0 || now-*today >= 36*3600*1000 {
		t.Fatalf("ParseDate(today) = (%v, %v)", today, err)
	}
	todayEnd, err := search.ParseDate("today", true)
	if err != nil || todayEnd == nil || *todayEnd-*today != 24*3600*1000-1 {
		t.Fatalf("ParseDate(today, end=true) delta = %d, err=%v", *todayEnd-*today, err)
	}
	yday, err := search.ParseDate("yesterday", false)
	if err != nil || yday == nil || *today-*yday <= 0 || *today-*yday > 25*3600*1000 {
		t.Fatalf("ParseDate(yesterday) = (%v, %v)", yday, err)
	}
	for _, tc := range []struct {
		expr    string
		minDiff int64
		maxDiff int64
	}{
		{"-30m", 29 * 60 * 1000, 31 * 60 * 1000},
		{"-2h", 115 * 60 * 1000, 125 * 60 * 1000},
		{"-7d", 6*86400*1000 + 80000*1000, 7*86400*1000 + 10000*1000},
		{"-2w", 13*86400*1000 + 80000*1000, 14*86400*1000 + 10000*1000},
	} {
		v, err := search.ParseDate(tc.expr, false)
		if err != nil || v == nil {
			t.Fatalf("ParseDate(%q): %v", tc.expr, err)
		}
		diff := now - *v
		if diff < tc.minDiff || diff > tc.maxDiff {
			t.Fatalf("ParseDate(%q) diff=%d outside [%d,%d]", tc.expr, diff, tc.minDiff, tc.maxDiff)
		}
	}
	f, to, err := search.ParseSinceUntil("2026-10-19", "2026-10-23")
	if err != nil || f == nil || to == nil || *to <= *f {
		t.Fatalf("ParseSinceUntil = (%v, %v, %v)", f, to, err)
	}
	iso, err := search.ParseDate("2026-10-20T12:30:00Z", false)
	if err != nil || iso == nil || *iso != 1792499400000 {
		t.Fatalf("ParseDate ISO Z = (%v, %v)", iso, err)
	}
	if _, err := search.ParseDate("not-a-date", false); err == nil {
		t.Fatal("expected error for invalid date")
	}
}

func TestSearchMessagesFiltersFieldsPreferAndSnippets(t *testing.T) {
	idx := seedSearchIndex(t)

	// ASCII + CJK strict AND
	res, err := search.SearchMessages(idx, search.SearchOptions{Query: "ch011 模块"})
	if err != nil || res.Total != 1 || res.Items[0].Agent != "claude" {
		t.Fatalf("multi-term search = (%+v, %v)", res, err)
	}
	if !strings.Contains(res.Items[0].Snippet, "<mark>") {
		t.Fatalf("expected <mark> in snippet: %q", res.Items[0].Snippet)
	}

	// Field scoping: outputs vs text, thinking vs text
	if r, err := search.SearchMessages(idx, search.SearchOptions{Query: "OUTFAR9d31", Fields: []string{"outputs"}}); err != nil || r.Total != 1 {
		t.Fatalf("outputs field search = (%+v, %v)", r, err)
	}
	if r, err := search.SearchMessages(idx, search.SearchOptions{Query: "OUTFAR9d31", Fields: []string{"text"}}); err != nil || r.Total != 0 {
		t.Fatalf("text field search should miss OUTFAR9d31: (%+v, %v)", r, err)
	}
	rThink, err := search.SearchMessages(idx, search.SearchOptions{Query: "先查看", Fields: []string{"thinking"}})
	if err != nil || rThink.Total != 1 || !strings.HasPrefix(rThink.Items[0].Snippet, "[thinking] ") {
		t.Fatalf("thinking field snippet = (%+v, %v)", rThink, err)
	}

	// Deep snippet fallback via ContextTextFn for hit beyond 2 KB stored text excerpt!
	rDeep, err := search.SearchMessages(idx, search.SearchOptions{
		Query: "TAILMARKER7f3a",
		ContextText: func(agent string, loc model.Locator) string {
			return "raw context containing TAILMARKER7f3a here"
		},
	})
	if err != nil || rDeep.Total != 1 || !strings.HasPrefix(rDeep.Items[0].Snippet, "[source] ") || !strings.Contains(rDeep.Items[0].Snippet, "<mark>TAILMARKER7f3a</mark>") {
		t.Fatalf("deep snippet = (%+v, %v)", rDeep, err)
	}

	// Tool preview fallback snippet
	rToolPrev, err := search.SearchMessages(idx, search.SearchOptions{Query: "OUTNEAR3c1d"})
	if err != nil || rToolPrev.Total != 1 || !strings.HasPrefix(rToolPrev.Items[0].Snippet, "[tools] ") {
		t.Fatalf("tool preview snippet = (%+v, %v)", rToolPrev, err)
	}

	// Prefer boosts without filtering!
	plain, _ := search.SearchMessages(idx, search.SearchOptions{Query: "ch011"})
	prefUser, _ := search.SearchMessages(idx, search.SearchOptions{Query: "ch011", Prefer: []string{"user"}})
	prefAsst, _ := search.SearchMessages(idx, search.SearchOptions{Query: "ch011", Prefer: []string{"assistant"}})
	if prefUser.Total != plain.Total || prefUser.Total != 2 {
		t.Fatalf("prefer should not filter: plain=%d prefUser=%d", plain.Total, prefUser.Total)
	}
	if prefUser.Items[0].Role != "user" || prefAsst.Items[0].Role != "assistant" {
		t.Fatalf("prefer ordering failed: userFirst=%q asstFirst=%q", prefUser.Items[0].Role, prefAsst.Items[0].Role)
	}

	// Model filter: case-insensitive + glob
	if r, _ := search.SearchMessages(idx, search.SearchOptions{Models: []string{"CLAUDE-TEST-1"}}); r.Total != 1 {
		t.Fatalf("case-insensitive model = %d", r.Total)
	}
	if r, _ := search.SearchMessages(idx, search.SearchOptions{Models: []string{"glm-*"}}); r.Total != 1 || r.Items[0].Agent != "zcode" {
		t.Fatalf("glob model = %+v", r)
	}

	// CWD filter: trailing slash stripped, glob, NFC Hangul matching, ~ expansion
	if r, _ := search.SearchMessages(idx, search.SearchOptions{Cwd: "/home/user/proj/"}); r.Total != 4 {
		t.Fatalf("trailing slash cwd total = %d, want 4", r.Total)
	}
	if r, _ := search.SearchMessages(idx, search.SearchOptions{Cwd: "/home/user/*proj"}); r.Total != 5 {
		t.Fatalf("glob cwd total = %d, want 5", r.Total)
	}
	if r, _ := search.SearchMessages(idx, search.SearchOptions{Cwd: "/Users/alice/한글"}); r.Total != 1 || r.Items[0].Agent != "qoder" {
		t.Fatalf("NFC Hangul cwd match = %+v", r)
	}

	// Storage filter + offline archive flag in compact mode
	rArc, err := search.SearchMessages(idx, search.SearchOptions{Storage: "archived", Compact: true})
	if err != nil || rArc.Total != 1 || len(rArc.CompactItems) != 1 {
		t.Fatalf("storage=archived compact = (%+v, %v)", rArc, err)
	}
	if rArc.CompactItems[0].Storage != "archive" || rArc.CompactItems[0].ArchiveOnline == nil || *rArc.CompactItems[0].ArchiveOnline {
		t.Fatalf("expected offline archive flag in compact item: %+v", rArc.CompactItems[0])
	}
	rawJSON, _ := json.Marshal(rArc)
	if !strings.Contains(string(rawJSON), `"archive_online":false`) {
		t.Fatalf("compact JSON missing archive_online:false: %s", rawJSON)
	}
}

func TestRelaxationZeroHitDiagnosticsAndInjectedFiltering(t *testing.T) {
	idx := seedSearchIndex(t)

	// 1. Loose CJK relaxation: "宇宙深处" matches "宇宙的深处" when Relaxed/Fallback=true!
	strict, _ := search.SearchMessages(idx, search.SearchOptions{Query: "宇宙深处"})
	if strict.Total != 0 || strict.TermHits["宇宙深处"] != 1 {
		t.Fatalf("strict CJK mismatch = %+v", strict)
	}
	loose, _ := search.SearchMessages(idx, search.SearchOptions{Query: "宇宙深处", Fallback: true})
	if loose.Total != 1 || loose.Relaxed != "loose" || loose.StrictTotal == nil || *loose.StrictTotal != 0 {
		t.Fatalf("loose relaxation = %+v", loose)
	}

	// 2. Any-term relaxation + per-term diagnostics
	anyRes, _ := search.SearchMessages(idx, search.SearchOptions{Query: "ch011 nonexistentxyz", Relaxed: true})
	if anyRes.Total < 2 || anyRes.Relaxed != "any" || anyRes.TermHits["ch011"] < 2 || anyRes.TermHits["nonexistentxyz"] != 0 {
		t.Fatalf("any relaxation + term_hits = %+v", anyRes)
	}

	// 3. Harness-injected user row exclusion + injected_hits hint
	excluded, _ := search.SearchMessages(idx, search.SearchOptions{
		Query:           "INJECTED_ONLY_TOKEN_999",
		ExcludeInjected: true,
	})
	if excluded.Total != 0 || excluded.InjectedHits != 1 || !strings.Contains(excluded.Note, "include_injected=true") {
		t.Fatalf("exclude_injected diagnostics = %+v", excluded)
	}
	included, _ := search.SearchMessages(idx, search.SearchOptions{
		Query:           "INJECTED_ONLY_TOKEN_999",
		ExcludeInjected: false,
	})
	if included.Total != 1 {
		t.Fatalf("include injected should find 1, got %d", included.Total)
	}

	// 4. IndexEnvelope & NotFoundPayload
	future := time.Now().UnixMilli() + 60_000
	zero := 0
	env := search.IndexEnvelope(idx, &future, &zero)
	if env.LastScan == nil || !strings.Contains(env.Hint, "date_from is after") {
		t.Fatalf("IndexEnvelope = %+v", env)
	}
	nf := search.NotFoundPayload(idx, "zcode", "claude-sess-001", nil, nil)
	if !strings.Contains(nf["error"].(string), "zcode/claude-sess-001") {
		t.Fatalf("NotFoundPayload = %+v", nf)
	}
	if sugg, ok := nf["suggestions"].([]string); !ok || len(sugg) == 0 || !strings.Contains(sugg[0], "claude/claude-sess-001") {
		t.Fatalf("expected cross-agent suggestion in NotFoundPayload: %+v", nf)
	}
}

func TestSearchSessionsOrderingPreferAndScoreIntegrity(t *testing.T) {
	idx := seedSearchIndex(t)

	// Filter-only SQL ordering: tokens, misses, cost
	byTokens, err := search.SearchSessions(idx, search.SearchOptions{Order: "tokens"})
	if err != nil || byTokens.Total != 3 || byTokens.Items[0].SessionID != "qoder-arc-003" {
		t.Fatalf("order=tokens = (%+v, %v)", byTokens, err)
	}
	byMisses, _ := search.SearchSessions(idx, search.SearchOptions{Order: "misses"})
	if byMisses.Items[0].SessionID != "claude-sess-001" {
		t.Fatalf("order=misses top = %q, want claude-sess-001", byMisses.Items[0].SessionID)
	}
	byCost, _ := search.SearchSessions(idx, search.SearchOptions{Order: "cost", Compact: true})
	if byCost.CompactItems[0].SessionID != "qoder-arc-003" || byCost.CompactItems[0].Usage == nil {
		t.Fatalf("order=cost compact should include usage: %+v", byCost.CompactItems[0])
	}

	// Full-text session search with prefer=user
	ftPref, err := search.SearchSessions(idx, search.SearchOptions{Query: "ch011", Prefer: []string{"user"}})
	if err != nil || ftPref.Total != 2 || ftPref.Items[0].Agent != "claude" || !strings.Contains(ftPref.Items[0].BestSnippet, "<mark>") {
		t.Fatalf("full-text session search prefer=user = (%+v, %v)", ftPref, err)
	}

	// Regression: prefer must not let non-preferred assistant decoy corrupt g.best
	db2 := filepath.Join(t.TempDir(), "pref.sqlite")
	idx2, err := index.Open(db2)
	if err != nil {
		t.Fatal(err)
	}
	defer idx2.Close()

	s1, _ := idx2.UpsertSession(model.SessionMeta{Agent: "claude", SessionID: "s1"}, false)
	_, _ = idx2.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "s1", Role: "assistant", TSMs: 1700000001000,
		Text:    "ranktoken ranktoken ranktoken ranktoken ranktoken",
		Locator: model.NewJSONLLocator("/tmp/s1.jsonl", 1),
	}, s1)
	userMid, _ := idx2.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "s1", Role: "user", TSMs: 1700000002000,
		Text:    "ranktoken please fix this long unrelated filler sentence",
		Locator: model.NewJSONLLocator("/tmp/s1.jsonl", 2),
	}, s1)

	s2, _ := idx2.UpsertSession(model.SessionMeta{Agent: "claude", SessionID: "s2"}, false)
	_, _ = idx2.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "s2", Role: "user", TSMs: 1700000003000,
		Text:    "ranktoken ranktoken ranktoken",
		Locator: model.NewJSONLLocator("/tmp/s2.jsonl", 1),
	}, s2)

	res, err := search.SearchSessions(idx2, search.SearchOptions{Query: "ranktoken", Prefer: []string{"user"}})
	if err != nil || len(res.Items) != 2 {
		t.Fatalf("prefer score integrity: %+v err=%v", res, err)
	}
	if res.Items[0].SessionID != "s2" || res.Items[1].SessionID != "s1" || *res.Items[1].BestMessageID != userMid {
		t.Fatalf("unexpected prefer ranking: %+v", res.Items)
	}
}

func TestMakeSnippetHTMLEntitySafety(t *testing.T) {
	raw := `say "hello" & <world>`
	snip := search.MakeSnippet(raw, "quot", 40)
	if strings.Contains(snip, "<mark>") {
		t.Fatalf("must not match HTML entity &quot;: %q", snip)
	}
	if !strings.Contains(snip, "&#34;") && !strings.Contains(snip, "&quot;") {
		t.Fatalf("expected escaped quote in %q", snip)
	}
	if !strings.Contains(snip, "&amp;") || !strings.Contains(snip, "&lt;world&gt;") {
		t.Fatalf("expected escaped & and <> in %q", snip)
	}
	snip2 := search.MakeSnippet("prefix "+strings.Repeat(`"`, 20)+" needle "+strings.Repeat("&", 20), "needle", 16)
	if !strings.Contains(snip2, "<mark>needle</mark>") {
		t.Fatalf("expected highlighted needle in %q", snip2)
	}
	if plain := search.PlainSnippet("hello <mark>world</mark> &amp; all"); plain != "hello **world** & all" {
		t.Fatalf("PlainSnippet = %q", plain)
	}
}

func TestWorkspacesAndInsights(t *testing.T) {
	idx := seedSearchIndex(t)

	ws, err := search.ListWorkspaces(idx, search.WorkspaceOptions{})
	if err != nil || len(ws) != 3 {
		t.Fatalf("ListWorkspaces = (%+v, %v)", ws, err)
	}

	ins, err := search.BuildInsights(idx, search.InsightsOptions{Days: 30})
	if err != nil {
		t.Fatalf("BuildInsights: %v", err)
	}
	if ins.Days != 30 || len(ins.Activity) != 30 {
		t.Fatalf("expected 30 activity days, got %d (%d)", ins.Days, len(ins.Activity))
	}
	if len(ins.TopCacheMissSessions) != 1 || ins.TopCacheMissSessions[0].SessionID != "claude-sess-001" {
		t.Fatalf("TopCacheMissSessions = %+v", ins.TopCacheMissSessions)
	}
	// "Kubernetes" appears in 2 user snippets -> must surface in keywords!
	foundK8s := false
	for _, kw := range ins.Keywords {
		if strings.EqualFold(kw.Word, "Kubernetes") && kw.Count >= 2 {
			foundK8s = true
		}
	}
	if !foundK8s {
		t.Fatalf("expected Kubernetes keyword in %+v", ins.Keywords)
	}
	if len(ins.Agents) != 3 || len(ins.Models) != 3 || len(ins.Tools) != 3 || len(ins.Workspaces) != 3 {
		t.Fatalf("unexpected insights breakdown counts: agents=%d models=%d tools=%d ws=%d",
			len(ins.Agents), len(ins.Models), len(ins.Tools), len(ins.Workspaces))
	}
}
