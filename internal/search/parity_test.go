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

// Port of tests/test_macos.py::test_unicode_nfd_nfc_tokenization_search_and_file_uri
// and tests/test_macos.py::test_cwd_filter_tilde_and_trailing_slash.
func TestMacOSUnicodeNFDAndCwdTildeTrailingSlash(t *testing.T) {
	t.Setenv("SESSIONDEX_FAKE_HOME", "/Users/alice")
	idx, err := index.Open(filepath.Join(t.TempDir(), "macos.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	koreanNFC := "한글문서"
	koreanNFD := "\u1112\u1161\u11ab\u1100\u1173\u11af\u1106\u116e\u11ab\u1109\u1165"
	japaneseNFC := "がんばる"
	japaneseNFD := "\u304b\u3099\u3093\u306f\u3099\u308b"
	accentNFC := "Caf\u00e9"
	accentNFD := "Cafe\u0301"

	sNFD, _ := idx.UpsertSession(model.SessionMeta{
		Agent: "claude", SessionID: "nfd-test", Cwd: "/Users/alice/" + accentNFD,
	}, false)
	_, _ = idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "nfd-test", Role: "user", TSMs: 1000,
		Text:    "Opened " + koreanNFD + " and " + japaneseNFD + " in " + accentNFD,
		Locator: model.NewJSONLLocator("/tmp/nfd.jsonl", 1),
	}, sNFD)

	// NFC queries match NFD text + <mark> highlight + NFC cwd
	kHits, err := search.SearchMessages(idx, search.SearchOptions{
		Query: koreanNFC,
		Cwd:   "/Users/alice/" + accentNFC,
	})
	if err != nil || kHits.Total != 1 || !strings.Contains(kHits.Items[0].Snippet, "<mark>") {
		t.Fatalf("Korean NFC vs NFD = (%+v, %v)", kHits, err)
	}
	jHits, err := search.SearchMessages(idx, search.SearchOptions{Query: japaneseNFC})
	if err != nil || jHits.Total != 1 || !strings.Contains(jHits.Items[0].Snippet, "<mark>") {
		t.Fatalf("Japanese NFC vs NFD = (%+v, %v)", jHits, err)
	}
	if r, _ := search.SearchMessages(idx, search.SearchOptions{Query: koreanNFD}); r.Total != 1 {
		t.Fatalf("Korean NFD query = %d, want 1", r.Total)
	}

	// Tilde expansion & zsh trailing slash & explicit wildcard & root "/" & POSIX case-sensitivity
	samples := []struct{ sid, cwd string }{
		{"s1", "/Users/alice/Documents/proj"},
		{"s2", "/Users/alice/Documents/proj/sub"},
		{"s3", "/Users/alice/Other"},
	}
	for i, s := range samples {
		srow, _ := idx.UpsertSession(model.SessionMeta{Agent: "claude", SessionID: s.sid, Cwd: s.cwd}, false)
		_, _ = idx.UpsertMessage(model.MessageRecord{
			Agent: "claude", SessionID: s.sid, Role: "user", TSMs: int64(2000 + i*1000),
			Text: "cwddemo", Locator: model.NewJSONLLocator("/tmp/"+s.sid+".jsonl", 1),
		}, srow)
	}

	for _, qCwd := range []string{"~/Documents/proj", "~/Documents/proj/", "/Users/alice/Documents/proj/"} {
		res, err := search.SearchMessages(idx, search.SearchOptions{Query: "cwddemo", Cwd: qCwd})
		if err != nil || res.Total != 2 {
			t.Fatalf("cwd=%q total=%d err=%v, want 2", qCwd, res.Total, err)
		}
	}
	resSub, _ := search.SearchMessages(idx, search.SearchOptions{Query: "cwddemo", Cwd: "~/Documents/proj/*"})
	if resSub.Total != 1 || resSub.Items[0].Session.SessionID != "s2" {
		t.Fatalf("wildcard cwd ~/Documents/proj/* = %+v", resSub)
	}
	if resRoot, _ := search.SearchMessages(idx, search.SearchOptions{Query: "cwddemo", Cwd: "/"}); resRoot.Total != 3 {
		t.Fatalf("root / cwd total = %d, want 3", resRoot.Total)
	}
	// POSIX case sensitivity preserved
	if resCase, _ := search.SearchMessages(idx, search.SearchOptions{Query: "cwddemo", Cwd: "/Users/alice/documents/proj"}); resCase.Total != 0 {
		t.Fatalf("POSIX lowercase cwd should match 0, got %d", resCase.Total)
	}
}

// Port of tests/test_windows.py::test_windows_cwd_filter_normalizes_slashes_and_case.
func TestWindowsCwdFilterNormalizesSlashesAndCase(t *testing.T) {
	idx, err := index.Open(filepath.Join(t.TempDir(), "win.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	samples := []struct{ agent, sid, cwd, modelName string }{
		{"claude", "win-backslash", `C:\work\My Project`, "m-bs"},
		{"copilot", "win-forward", "C:/work/My Project", "m-fw"},
		{"antigravity", "win-lower", "c:/work/My Project", "m-lo"},
		{"copilot", "win-unc", "//server/share/Repo", "m-unc"},
		{"claude", "posix-case", "/home/user/Proj", "m-posix"},
	}
	for i, s := range samples {
		srow, _ := idx.UpsertSession(model.SessionMeta{Agent: s.agent, SessionID: s.sid, Cwd: s.cwd}, false)
		_, _ = idx.UpsertMessage(model.MessageRecord{
			Agent: s.agent, SessionID: s.sid, Role: "assistant", TSMs: int64(1000 * (i + 1)),
			Text: "cwdtest " + s.sid, Model: s.modelName,
			Locator: model.NewJSONLLocator("/tmp/"+s.sid+".jsonl", 1),
		}, srow)
	}

	gotIDs := func(res *search.MessageSearchResult) map[string]bool {
		m := map[string]bool{}
		for _, it := range res.Items {
			m[it.Session.SessionID] = true
		}
		return m
	}

	byBS, _ := search.SearchMessages(idx, search.SearchOptions{Query: "cwdtest", Cwd: `C:\work\My Project`})
	if ids := gotIDs(byBS); len(ids) != 3 || !ids["win-backslash"] || !ids["win-forward"] || !ids["win-lower"] {
		t.Fatalf("Windows backslash cwd = %v", ids)
	}
	byFW, _ := search.SearchMessages(idx, search.SearchOptions{Query: "cwdtest", Cwd: "C:/work/my project"})
	if ids := gotIDs(byFW); len(ids) != 3 {
		t.Fatalf("Windows forward-slash lowercase cwd = %v", ids)
	}
	byUNC, _ := search.SearchMessages(idx, search.SearchOptions{Query: "cwdtest", Cwd: `\\SERVER\share\repo`})
	if byUNC.Total != 1 || byUNC.Items[0].Session.SessionID != "win-unc" {
		t.Fatalf("Windows UNC cwd = %+v", byUNC)
	}

	// ListModels uses the same Windows cwd normalization
	models, err := search.ListModels(idx, search.ListModelsOptions{Cwd: `C:\work\My Project`})
	if err != nil || len(models) != 3 {
		t.Fatalf("ListModels Windows cwd = (%+v, %v)", models, err)
	}

	// Drive root "C:/" preserves trailing slash
	clause, glob := search.CWDSQL(`C:\`, "s.cwd")
	if clause != `lower(replace(s.cwd, '\', '/')) GLOB ?` || glob != "c:/*" {
		t.Fatalf("CWDSQL(C:\\) = (%q, %q)", clause, glob)
	}

	// POSIX remains case-sensitive
	if r, _ := search.SearchMessages(idx, search.SearchOptions{Query: "cwdtest", Cwd: "/home/user/proj"}); r.Total != 0 {
		t.Fatalf("POSIX wrong case should match 0, got %d", r.Total)
	}
	if r, _ := search.SearchMessages(idx, search.SearchOptions{Query: "cwdtest", Cwd: "/home/user/Proj"}); r.Total != 1 {
		t.Fatalf("POSIX exact case should match 1, got %d", r.Total)
	}
}

func TestWeightedBM25ExtBSnippetsDateVariantsAndSpecialFTSQueries(t *testing.T) {
	idx, err := index.Open(filepath.Join(t.TempDir(), "bm25.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// Verify BM25 column weight ordering: text (1.0) > tools (0.8) > reasoning (0.5) > outputs (0.2)
	// Use identical 2-token lengths per column so BM25 length normalization is equal.
	srow, _ := idx.UpsertSession(model.SessionMeta{Agent: "claude", SessionID: "bm25-s1"}, false)
	idOutput, _ := idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "bm25-s1", Role: "assistant", TSMs: 1000,
		Tools:   []model.ToolCall{{Name: "pad", InputSummary: "pad", Output: "pad weightneedle"}},
		Locator: model.NewJSONLLocator("/tmp/b.jsonl", 1),
	}, srow)
	idReasoning, _ := idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "bm25-s1", Role: "assistant", TSMs: 2000,
		Reasoning: "pad weightneedle",
		Locator:   model.NewJSONLLocator("/tmp/b.jsonl", 2),
	}, srow)
	idTools, _ := idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "bm25-s1", Role: "assistant", TSMs: 3000,
		Tools:   []model.ToolCall{{Name: "pad", InputSummary: "weightneedle"}},
		Locator: model.NewJSONLLocator("/tmp/b.jsonl", 3),
	}, srow)
	idText, _ := idx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "bm25-s1", Role: "user", TSMs: 4000,
		Text:    "pad weightneedle",
		Locator: model.NewJSONLLocator("/tmp/b.jsonl", 4),
	}, srow)

	res, err := search.SearchMessages(idx, search.SearchOptions{Query: "weightneedle", Order: "bm25"})
	if err != nil || len(res.Items) != 4 {
		t.Fatalf("BM25 weighted search = (%+v, %v)", res, err)
	}
	gotOrder := []int64{res.Items[0].ID, res.Items[1].ID, res.Items[2].ID, res.Items[3].ID}
	wantOrder := []int64{idText, idTools, idReasoning, idOutput}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("BM25 column weight order = %v, want %v (text > tools > reasoning > outputs)", gotOrder, wantOrder)
		}
	}

	// Order=ts returns newest first
	resTS, _ := search.SearchMessages(idx, search.SearchOptions{Query: "weightneedle", Order: "ts"})
	if resTS.Items[0].TSMs != 4000 || resTS.Items[3].TSMs != 1000 {
		t.Fatalf("order=ts failed: %+v", resTS.Items)
	}

	// CJK Extension B supplementary plane snippet highlighting (regression for HasCJK)
	extB := "\U00020000\U00020001\U00020002"
	snipExtB := search.MakeSnippet("prefix "+extB+" suffix", extB, 80)
	if !strings.Contains(snipExtB, "<mark>") {
		t.Fatalf("MakeSnippet failed to highlight CJK Ext-B: %q", snipExtB)
	}
	if !search.HasCJK(extB) {
		t.Fatal("HasCJK should return true for CJK Ext-B")
	}

	// FTS5 special characters & operator queries execute cleanly against SQLite
	for _, q := range []string{`AND OR NOT NEAR`, `"weightneedle"*`, `weightneedle:foo-bar`, `*** --- :::`} {
		if _, err := search.SearchMessages(idx, search.SearchOptions{Query: q}); err != nil {
			t.Errorf("SearchMessages(%q) failed: %v", q, err)
		}
	}

	// Date parsing corner cases: lowercase 't', compact +0800 offset, naive local datetime, ParseDateBound
	for _, expr := range []string{
		"2026-10-20t12:30:00Z",
		"2026-10-20T12:30:00+0800",
		"2026-10-20 12:30:00",
		"2026-10-20T12:30",
	} {
		v, err := search.ParseDateBound(expr, false)
		if err != nil || v == nil || *v <= 0 {
			t.Errorf("ParseDateBound(%q) = (%v, %v)", expr, v, err)
		}
	}
	if v, err := search.ParseDate("", false); err != nil || v != nil {
		t.Fatalf("ParseDate('') = (%v, %v)", v, err)
	}
	if _, err := search.NormalizeStorage("bogus"); err == nil {
		t.Fatal("NormalizeStorage('bogus') expected error")
	}
	if st, err := search.NormalizeStorage("archive"); err != nil || st != "archive" {
		t.Fatalf("NormalizeStorage('archive') = (%q, %v)", st, err)
	}
}

func TestSearchSessionsFallbackInjectedNotFoundEnvelopeAndInsightsEdges(t *testing.T) {
	idx := seedSearchIndex(t)

	// 1. SearchSessions FTS ordering: ts, tokens, misses, cost + compact JSON marshaling
	for _, ord := range []string{"ts", "tokens", "misses", "cost", "bm25"} {
		res, err := search.SearchSessions(idx, search.SearchOptions{
			Query:   "Kubernetes",
			Order:   ord,
			Compact: true,
		})
		if err != nil || res.Total != 2 || len(res.CompactItems) != 2 {
			t.Fatalf("SearchSessions(FTS, order=%s) = (%+v, %v)", ord, res, err)
		}
		raw, err := json.Marshal(res)
		if err != nil || !strings.Contains(string(raw), `"items"`) {
			t.Fatalf("MarshalJSON SearchSessions(order=%s): %v", ord, err)
		}
	}

	// 2. SearchSessions fallback: loose CJK and any-term relaxation + term_hits
	looseSess, err := search.SearchSessions(idx, search.SearchOptions{
		Query:    "宇宙深处",
		Fallback: true,
	})
	if err != nil || looseSess.Total != 1 || looseSess.Relaxed != "loose" {
		t.Fatalf("SearchSessions loose = (%+v, %v)", looseSess, err)
	}
	anySess, err := search.SearchSessions(idx, search.SearchOptions{
		Query:    "ch011 nevermatchesxyz",
		Fallback: true,
	})
	if err != nil || anySess.Total != 2 || anySess.Relaxed != "any" || anySess.TermHits["nevermatchesxyz"] != 0 {
		t.Fatalf("SearchSessions any = (%+v, %v)", anySess, err)
	}

	// 3. SearchSessions ExcludeInjected (FTS + filter-only) reports injected_hits
	injFTS, err := search.SearchSessions(idx, search.SearchOptions{
		Query:           "INJECTED_ONLY_TOKEN_999",
		ExcludeInjected: true,
	})
	if err != nil || injFTS.Total != 0 || injFTS.InjectedHits != 1 {
		t.Fatalf("SearchSessions FTS injected_hits = (%+v, %v)", injFTS, err)
	}

	// 4. CwdExact=true + SessionID prefix resolution + DateFrom/DateTo strings
	exactCwd, err := search.SearchSessions(idx, search.SearchOptions{
		Cwd:      "/home/user/proj",
		CwdExact: true,
	})
	if err != nil || exactCwd.Total != 1 || exactCwd.Items[0].SessionID != "claude-sess-001" {
		t.Fatalf("CwdExact = (%+v, %v)", exactCwd, err)
	}
	byPrefix, err := search.SearchMessages(idx, search.SearchOptions{
		SessionID: "claude-sess-",
		DateFrom:  "-7d",
		DateTo:    "today",
	})
	if err != nil || byPrefix.Total != 4 {
		t.Fatalf("SessionID prefix + DateFrom/DateTo = (%+v, %v)", byPrefix, err)
	}

	// 5. NotFoundPayload branches: empty ID, unknown agent ("agy" alias hint), relocated stub, rescanned, locked
	nfEmpty := search.NotFoundPayload(idx, "claude", "", nil, nil)
	if !strings.Contains(nfEmpty["hint"].(string), "empty") {
		t.Fatalf("nfEmpty = %+v", nfEmpty)
	}
	nfAgy := search.NotFoundPayload(idx, "agy", "missing-123456", nil, nil)
	if !strings.Contains(nfAgy["hint"].(string), "antigravity") {
		t.Fatalf("nfAgy = %+v", nfAgy)
	}
	nfReloc := search.NotFoundPayload(idx, "claude", "moved-1", nil, func(a, s string) map[string]any {
		return map[string]any{"dest_label": "NAS", "message": "moved to NAS"}
	})
	if nfReloc["hint"] != "moved to NAS" || nfReloc["relocated"] == nil {
		t.Fatalf("nfReloc = %+v", nfReloc)
	}
	nfScanned := search.NotFoundPayload(idx, "claude", "sess-001", []string{"claude"}, nil)
	if !strings.Contains(nfScanned["hint"].(string), "incremental rescan") {
		t.Fatalf("nfScanned = %+v", nfScanned)
	}
	if sugg, ok := nfScanned["suggestions"].([]string); !ok || len(sugg) == 0 {
		t.Fatalf("expected substring suggestion for sess-001: %+v", nfScanned)
	}

	// 6. IndexEnvelope: never scanned & stale > 900s
	emptyIdx, _ := index.Open(filepath.Join(t.TempDir(), "empty.sqlite"))
	defer emptyIdx.Close()
	zero := 0
	envNever := search.IndexEnvelope(emptyIdx, nil, &zero)
	if envNever.LastScan != nil || !strings.Contains(envNever.Hint, "never been scanned") {
		t.Fatalf("envNever = %+v", envNever)
	}
	_ = emptyIdx.SetMeta("last_scan", "1000")
	envStale := search.IndexEnvelope(emptyIdx, nil, &zero)
	if !strings.Contains(envStale.Hint, "min old") {
		t.Fatalf("envStale = %+v", envStale)
	}

	// 7. ListWorkspaces filters + GetInsights (clamping days < 7 and > 365 + filters)
	subFalse := false
	wsLive, err := search.ListWorkspaces(idx, search.WorkspaceOptions{
		Agents:   []string{"claude", "zcode"},
		Subagent: &subFalse,
		Storage:  "live",
		Limit:    2000,
	})
	if err != nil || len(wsLive) != 2 {
		t.Fatalf("ListWorkspaces filtered = (%+v, %v)", wsLive, err)
	}

	insLow, err := search.GetInsights(idx, search.InsightsOptions{
		Agents:  []string{"claude"},
		Cwd:     "/home/user/proj",
		Days:    3,
		Storage: "live",
	})
	if err != nil || insLow.Days != 7 || len(insLow.Activity) != 7 {
		t.Fatalf("GetInsights days<7 clamp = (%+v, %v)", insLow, err)
	}
	insHigh, err := search.BuildInsights(idx, search.InsightsOptions{Days: 999})
	if err != nil || insHigh.Days != 365 {
		t.Fatalf("BuildInsights days>365 clamp = (%+v, %v)", insHigh, err)
	}

	// 8. ListTools json_each fallback (when tools_indexed=0) + storage filter
	_ = idx.SetMeta("tools_indexed", "0")
	if tools, err := search.ListTools(idx, "claude", "live"); err != nil || len(tools) != 1 || tools[0].Tool != "Bash" {
		t.Fatalf("ListTools fallback = (%+v, %v)", tools, err)
	}
	if _, err := idx.BackfillMessageTools(); err != nil {
		t.Fatal(err)
	}
	if tools, err := search.ListTools(idx, "", "archived"); err != nil || len(tools) != 1 || tools[0].Tool != "EnterWorktree" {
		t.Fatalf("ListTools indexed archived = (%+v, %v)", tools, err)
	}

	// 9. Compact MessageSearchResult with nil CompactItems marshals "items": []
	emptyCompact := search.MessageSearchResult{Compact: true}
	rawEmpty, _ := json.Marshal(emptyCompact)
	if !strings.Contains(string(rawEmpty), `"items":[]`) {
		t.Fatalf("empty compact JSON = %s", rawEmpty)
	}

	// 10. SearchMessages using SnippetProvider interface
	spRes, err := search.SearchMessages(idx, search.SearchOptions{
		Query:           "TAILMARKER7f3a",
		SnippetProvider: staticSnippetProvider("from provider TAILMARKER7f3a end"),
	})
	if err != nil || spRes.Total != 1 || !strings.HasPrefix(spRes.Items[0].Snippet, "[source] ") {
		t.Fatalf("SnippetProvider = (%+v, %v)", spRes, err)
	}
	_ = time.Now()
}

type staticSnippetProvider string

func (s staticSnippetProvider) ContextText(string, model.Locator) string { return string(s) }
