package collectors

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/exporter"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/reader"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/search"
)

const integrationTBase int64 = 1760000000000

func makeRichSampleSession(agent, sid, title, cwd string, firstTS int64, msgs []model.MessageRecord) archive.CanonicalSessionInput {
	if msgs == nil {
		longText := "Detailed architecture review. " +
			strings.Repeat("filler text padding ", 160) +
			"Tail keyword SDXTAIL9f2a appears far beyond TEXT_CAP."
		longOut := "HEADOUT1111 start\n" +
			strings.Repeat("x", 1600) +
			"\nDEEPTOOLOUT4c8e deep inside tool output\n" +
			strings.Repeat("z", 200)
		msgs = []model.MessageRecord{
			{
				Agent: agent, SessionID: sid, TSMs: firstTS, Role: "user",
				Text: "Please audit the archive pipeline ARCHKEY771", Cwd: cwd,
			},
			{
				Agent: agent, SessionID: sid, TSMs: firstTS + 5000, Role: "assistant",
				Text: longText, Reasoning: "Checking frame offsets and Zstd integrity THINKKEY882",
				Model: "claude-arch-test", Cwd: cwd,
				Tools: []model.ToolCall{{
					Name: "Bash", InputSummary: "go test ./...",
					Input:  map[string]any{"command": "go test ./..."},
					Output: longOut, CallID: "call_arch_1",
				}},
				Usage: &model.UsageStats{
					InputTokens: 1000, FreshInputTokens: 200, CacheReadTokens: 800,
					OutputTokens: 150, CostUSD: Float64Ptr(0.012),
				},
			},
		}
	}
	lastTS := firstTS
	for _, m := range msgs {
		if m.TSMs > lastTS {
			lastTS = m.TSMs
		}
	}
	return archive.CanonicalSessionInput{
		Meta: model.SessionMeta{
			Agent: agent, SessionID: sid, Title: title, Cwd: cwd,
			FirstTS: firstTS, LastTS: lastTS,
		},
		Messages: msgs,
	}
}

func makeIntegrationConfig(t *testing.T, archiveDir string, mounts map[string]string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SESSIONDEX_FAKE_HOME", filepath.Join(dir, "fakehome"))
	t.Setenv("SESSIONDEX_PROVIDERS_DIR", "")
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "")
	t.Setenv("ANTIGRAVITY_LS_CSRF_TOKEN", "")
	return &config.Config{
		IndexPath:     filepath.Join(dir, "index", "index.sqlite"),
		CacheDir:      filepath.Join(dir, "cache"),
		Host:          "127.0.0.1",
		Port:          0,
		Providers:     map[string]string{},
		ArchiveDir:    archiveDir,
		ArchiveMounts: mounts,
	}
}

func TestArchiveScanSearchDeepSnippetsReaderAndExporter(t *testing.T) {
	dir := t.TempDir()
	primaryArch := filepath.Join(dir, "primary_archive")
	mount, err := archive.EnsureArchiveRoot(primaryArch, &archive.MountOptions{
		Label:   "Local SSD",
		MountID: "ssd-main-01",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed a live Claude session alongside the archived bundle.
	claudeRoot := filepath.Join(dir, "agents", "claude")
	writeSimpleClaudeSession(t, claudeRoot, "live-claude-1", "LIVEONLY", 7200, "/home/user/live-proj")

	sample := makeRichSampleSession("claude", "arch-claude-9001", "Archived Claude Perf", "/home/user/arch-proj", integrationTBase, nil)
	bundleRes, err := archive.WriteBundle(
		primaryArch,
		"claude",
		[]archive.CanonicalSessionInput{sample},
		[]archive.RawEntry{
			{Relpath: "projects/-home-user-arch-proj/arch-claude-9001.jsonl", Data: []byte(`{"type":"user","text":"raw backup"}` + "\n"), Category: "transcript"},
			{Relpath: "notes/report.md", Data: []byte("# Archived Report\nAll checks passed.\n"), Category: "sidecar"},
		},
		&archive.WriteBundleOptions{SourceHost: "cloud-box-01"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archive.VerifyBundle(bundleRes.Path, true); err != nil {
		t.Fatal(err)
	}

	cfg := makeIntegrationConfig(t, primaryArch, nil)
	cfg.Providers["claude"] = claudeRoot
	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// 1. Unified scan indexes both live and archived sessions.
	st, err := scanner.Scan(idx, cfg, scanner.ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st.Archive == nil || st.Archive.MountsOnline != 1 || st.Archive.SourcesScanned != 1 || st.Archive.Messages != 2 {
		t.Fatalf("unexpected archive scan stats: %+v", st.Archive)
	}

	// Incremental scan skips unchanged .sdx bundle.
	st2, err := scanner.Scan(idx, cfg, scanner.ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st2.Archive.SourcesScanned != 0 || st2.Archive.SourcesSkipped != 1 {
		t.Fatalf("expected incremental scan skip, got %+v", st2.Archive)
	}

	// 2. Storage filters: all | live | archived | archive.
	allSess, err := search.SearchSessions(idx, search.SearchOptions{Storage: "all", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	liveSess, err := search.SearchSessions(idx, search.SearchOptions{Storage: "live", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	archSess, err := search.SearchSessions(idx, search.SearchOptions{Storage: "archived", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	archSess2, err := search.SearchSessions(idx, search.SearchOptions{Storage: "archive", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if archSess.Total != 1 || archSess2.Total != 1 || allSess.Total != liveSess.Total+archSess.Total {
		t.Fatalf("storage totals mismatch: all=%d live=%d arch=%d arch2=%d", allSess.Total, liveSess.Total, archSess.Total, archSess2.Total)
	}
	arow := archSess.Items[0]
	if arow.SessionID != "arch-claude-9001" || arow.Storage != "archive" || arow.ArchiveMount != mount.MountID || arow.SourceHost != "cloud-box-01" || !arow.ArchiveOnline {
		t.Fatalf("unexpected archived session hit: %+v", arow)
	}

	// Invalid storage filter returns error.
	if _, err := search.SearchMessages(idx, search.SearchOptions{Query: "ARCHKEY771", Storage: "bogus"}); err == nil {
		t.Fatal("expected error for invalid storage='bogus'")
	}

	// Aggregations respect storage filter.
	if ags, err := search.ListAgents(idx, "archived"); err != nil || len(ags) != 1 || ags[0].Agent != "claude" {
		t.Fatalf("ListAgents(archived) = %+v err=%v", ags, err)
	}
	if mods, err := search.ListModels(idx, search.ListModelsOptions{Storage: "archived"}); err != nil || len(mods) == 0 || mods[0].Model != "claude-arch-test" {
		t.Fatalf("ListModels(archived) = %+v err=%v", mods, err)
	}
	if ws, err := search.ListWorkspaces(idx, search.WorkspaceOptions{Storage: "archived"}); err != nil || len(ws) != 1 || ws[0].Cwd != "/home/user/arch-proj" {
		t.Fatalf("ListWorkspaces(archived) = %+v err=%v", ws, err)
	}
	if tools, err := search.ListTools(idx, "", "archived"); err != nil || len(tools) == 0 || tools[0].Tool != "Bash" {
		t.Fatalf("ListTools(archived) = %+v err=%v", tools, err)
	}

	// 3. Deep FTS5 snippet regeneration via O(1) sdx ContextTextFunc.
	ctxFn := reader.ContextTextFunc(cfg)
	tailHits, err := search.SearchMessages(idx, search.SearchOptions{
		Query: "SDXTAIL9f2a", Storage: "archived", ContextText: ctxFn,
	})
	if err != nil || tailHits.Total != 1 {
		t.Fatalf("tail hit search failed: %+v err=%v", tailHits, err)
	}
	if !strings.Contains(tailHits.Items[0].Snippet, "<mark>SDXTAIL9f2a</mark>") || !strings.HasPrefix(tailHits.Items[0].Snippet, "[source]") {
		t.Fatalf("expected [source] deep snippet, got %q", tailHits.Items[0].Snippet)
	}
	toolHits, err := search.SearchMessages(idx, search.SearchOptions{
		Query: "DEEPTOOLOUT4c8e", Storage: "archived", ContextText: ctxFn,
	})
	if err != nil || toolHits.Total != 1 || !strings.Contains(toolHits.Items[0].Snippet, "<mark>DEEPTOOLOUT4c8e</mark>") {
		t.Fatalf("deep tool output hit failed: %+v err=%v", toolHits, err)
	}

	// 4. Full reader & exporter work with ZERO live source files!
	readRes, err := reader.ReadSessionMessages(idx, cfg, "claude", "arch-claude-9001", reader.ReadSessionOptions{IncludeRaw: true})
	if err != nil || readRes == nil || readRes.Total != 2 || !readRes.ArchiveOnline {
		t.Fatalf("ReadSessionMessages failed: %+v err=%v", readRes, err)
	}
	if !strings.Contains(readRes.Messages[1].Record.Text, "SDXTAIL9f2a") {
		t.Fatalf("expected full untruncated text in ReadSessionMessages")
	}

	mid := tailHits.Items[0].ID
	aroundRes, err := reader.ReadSessionMessages(idx, cfg, "claude", "arch-claude-9001", reader.ReadSessionOptions{
		AroundMessageID: &mid, Context: 0,
	})
	if err != nil || aroundRes == nil || aroundRes.Returned != 1 || !strings.Contains(aroundRes.Messages[0].Record.Text, "SDXTAIL9f2a") {
		t.Fatalf("AroundMessageID read failed: %+v err=%v", aroundRes, err)
	}

	rawRec, err := reader.ReadRaw(cfg, "claude", tailHits.Items[0].Locator)
	if err != nil || !strings.Contains(strVal(rawRec["text"]), "SDXTAIL9f2a") {
		t.Fatalf("ReadRaw via sdx locator failed: %+v err=%v", rawRec, err)
	}

	for _, fmtName := range []string{"markdown", "html", "json", "jsonl", "text", "outline"} {
		exp, err := reader.ExportSession(idx, cfg, "claude", "arch-claude-9001", exporter.Options{
			Format: fmtName, Parts: "full",
		})
		if err != nil || exp == nil || exp.Bytes == 0 {
			t.Fatalf("ExportSession(%s) failed: %+v err=%v", fmtName, exp, err)
		}
		if fmtName != "outline" && !strings.Contains(exp.Content, "SDXTAIL9f2a") {
			t.Fatalf("ExportSession(%s) missing deep tail", fmtName)
		}
	}

	// ArchiveOnly=true skips live providers.
	idxOnly, err := index.Open(filepath.Join(dir, "arch_only.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer idxOnly.Close()
	stOnly, err := scanner.Scan(idxOnly, cfg, scanner.ScanOptions{ArchiveOnly: true})
	if err != nil || len(stOnly.Agents) != 0 || stOnly.Archive.Sessions != 1 {
		t.Fatalf("ArchiveOnly scan mismatch: %+v err=%v", stOnly, err)
	}
}

func TestArchiveThinIndexCaps(t *testing.T) {
	dir := t.TempDir()
	archRoot := filepath.Join(dir, "thin_archive")
	if _, err := archive.EnsureArchiveRoot(archRoot, &archive.MountOptions{Label: "Thin SSD", MountID: "thin-01"}); err != nil {
		t.Fatal(err)
	}
	sample := makeRichSampleSession("claude", "thin-sess-1", "Thin", "/home/user/thin", integrationTBase, nil)
	if _, err := archive.WriteBundle(archRoot, "claude", []archive.CanonicalSessionInput{sample}, nil, nil); err != nil {
		t.Fatal(err)
	}

	cfg := makeIntegrationConfig(t, archRoot, nil)
	cfg.ArchiveIndexToolOutputCap = 64
	cfg.ArchiveStoreExcerptCap = 40

	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{}); err != nil {
		t.Fatal(err)
	}
	hits, err := search.SearchMessages(idx, search.SearchOptions{
		Query: "SDXTAIL9f2a", ContextText: reader.ContextTextFunc(cfg),
	})
	if err != nil || hits.Total != 1 || !strings.Contains(hits.Items[0].Snippet, "<mark>SDXTAIL9f2a</mark>") {
		t.Fatalf("expected deep tail hit under thin caps, got %+v err=%v", hits, err)
	}
	if len([]rune(hits.Items[0].Text)) > 40 {
		t.Fatalf("expected stored text excerpt <= 40 runes, got %d", len([]rune(hits.Items[0].Text)))
	}
	// Tool output within 64 chars IS indexed, beyond 64 chars is NOT indexed.
	if h, err := search.SearchMessages(idx, search.SearchOptions{Query: "HEADOUT1111"}); err != nil || h.Total != 1 {
		t.Fatalf("expected HEADOUT1111 indexed, got %+v err=%v", h, err)
	}
	if h, err := search.SearchMessages(idx, search.SearchOptions{Query: "DEEPTOOLOUT4c8e"}); err != nil || h.Total != 0 {
		t.Fatalf("expected DEEPTOOLOUT4c8e excluded by 64-char cap, got %+v err=%v", h, err)
	}
}

func TestOfflineColdMountProtectionAndReattach(t *testing.T) {
	dir := t.TempDir()
	primaryDir := filepath.Join(dir, "primary")
	coldDir := filepath.Join(dir, "cold_drive")
	coldUnplugged := filepath.Join(dir, "cold_drive_unplugged")

	if _, err := archive.EnsureArchiveRoot(primaryDir, &archive.MountOptions{Label: "Primary SSD", MountID: "primary-ssd"}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.EnsureArchiveRoot(coldDir, &archive.MountOptions{Label: "Cold USB HDD", MountID: "cold-usb-01", Removable: true}); err != nil {
		t.Fatal(err)
	}

	hotBundle, err := archive.WriteBundle(primaryDir, "claude", []archive.CanonicalSessionInput{
		makeRichSampleSession("claude", "hot-sess-1", "Hot Archived", "/home/user/hot", integrationTBase, nil),
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	coldMsgs := []model.MessageRecord{{
		Agent: "claude", SessionID: "cold-sess-1", TSMs: integrationTBase + 1000, Role: "user",
		Text: "Cold mount unique marker COLDMARKER551 " + strings.Repeat("pad ", 600) + "COLDDEEP992",
		Cwd:  "/home/user/cold-proj",
	}}
	if _, err := archive.WriteBundle(coldDir, "claude", []archive.CanonicalSessionInput{
		makeRichSampleSession("claude", "cold-sess-1", "Cold USB Session", "/home/user/cold-proj", integrationTBase+1000, coldMsgs),
	}, nil, nil); err != nil {
		t.Fatal(err)
	}

	cfg := makeIntegrationConfig(t, primaryDir, map[string]string{"cold_usb": coldDir})
	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// 1. Both mounts online.
	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{}); err != nil {
		t.Fatal(err)
	}
	if r, err := reader.ReadSessionMessages(idx, cfg, "claude", "cold-sess-1", reader.ReadSessionOptions{}); err != nil || r == nil {
		t.Fatalf("expected online cold read to succeed, err=%v", err)
	}

	// 2. Unplug cold drive -> scan --prune AND scan --full MUST preserve cold session!
	if err := os.Rename(coldDir, coldUnplugged); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Prune: true}); err != nil {
		t.Fatal(err)
	}
	if row, err := idx.GetSession("claude", "cold-sess-1"); err != nil || row == nil {
		t.Fatalf("offline cold session was wrongly pruned! err=%v", err)
	}
	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Full: true, Only: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	if row, err := idx.GetSession("claude", "cold-sess-1"); err != nil || row == nil {
		t.Fatalf("offline cold session was wiped on full scan! err=%v", err)
	}

	// Search still hits offline session via cached excerpt and flags ArchiveOnline=false.
	hits, err := search.SearchMessages(idx, search.SearchOptions{Query: "COLDMARKER551", ContextText: reader.ContextTextFunc(cfg)})
	if err != nil || hits.Total != 1 || hits.Items[0].Session.ArchiveOnline {
		t.Fatalf("expected offline search hit with ArchiveOnline=false, got %+v err=%v", hits, err)
	}
	// Full read & export return ErrArchiveOffline while detached!
	if _, err := reader.ReadSessionMessages(idx, cfg, "claude", "cold-sess-1", reader.ReadSessionOptions{}); !errors.Is(err, model.ErrArchiveOffline) {
		t.Fatalf("expected ErrArchiveOffline on detached read, got %v", err)
	}
	if _, err := reader.ExportSession(idx, cfg, "claude", "cold-sess-1", exporter.Options{Format: "markdown"}); !errors.Is(err, model.ErrArchiveOffline) {
		t.Fatalf("expected ErrArchiveOffline on detached export, got %v", err)
	}

	// 3. Re-attach cold mount -> full read works again!
	if err := os.Rename(coldUnplugged, coldDir); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{}); err != nil {
		t.Fatal(err)
	}
	fullAgain, err := reader.ReadSessionMessages(idx, cfg, "claude", "cold-sess-1", reader.ReadSessionOptions{})
	if err != nil || fullAgain == nil || !fullAgain.ArchiveOnline || !strings.Contains(fullAgain.Messages[0].Record.Text, "COLDDEEP992") {
		t.Fatalf("expected reattached read to succeed, got %+v err=%v", fullAgain, err)
	}

	// 4. Deleting a specific .sdx on an ONLINE mount + prune DOES prune it cleanly.
	if err := os.Remove(hotBundle.Path); err != nil {
		t.Fatal(err)
	}
	pruned, err := scanner.PruneMissingSources(idx, cfg)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneMissingSources = %d err=%v, want 1", pruned, err)
	}
	if row, _ := idx.GetSession("claude", "hot-sess-1"); row != nil {
		t.Fatal("hot-sess-1 should be pruned after online bundle deletion")
	}
	if row, _ := idx.GetSession("claude", "cold-sess-1"); row == nil {
		t.Fatal("cold-sess-1 must remain indexed")
	}
}

func TestCollisionPrecedenceAndMountPathRelocationZeroReindex(t *testing.T) {
	dir := t.TempDir()
	primaryArch := filepath.Join(dir, "arch_collision")
	extraArch := filepath.Join(dir, "arch_collision_extra")
	if _, err := archive.EnsureArchiveRoot(primaryArch, &archive.MountOptions{Label: "Primary", MountID: "col-primary"}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.EnsureArchiveRoot(extraArch, &archive.MountOptions{Label: "Extra", MountID: "col-extra", Removable: true}); err != nil {
		t.Fatal(err)
	}

	claudeRoot := filepath.Join(dir, "agents", "claude")
	sid := "collide-claude-1"
	livePath := writeSimpleClaudeSession(t, claudeRoot, sid, "LIVETOK", 7200, "/home/user/col")

	cfg := makeIntegrationConfig(t, primaryArch, map[string]string{"extra": extraArch})
	cfg.Providers["claude"] = claudeRoot
	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Only: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	liveRow, err := idx.GetSession("claude", sid)
	if err != nil || liveRow == nil || liveRow.Storage != "live" {
		t.Fatalf("expected live session, got %+v err=%v", liveRow, err)
	}

	// Case A: Stale archive (fewer messages & older ts) -> Live WINS!
	staleBundle, err := archive.WriteBundle(primaryArch, "claude", []archive.CanonicalSessionInput{
		makeRichSampleSession("claude", sid, "Stale", "/home/user/col", liveRow.LastTS-60_000, []model.MessageRecord{
			{Agent: "claude", SessionID: sid, TSMs: liveRow.LastTS - 60_000, Role: "user", Text: "older STALEARCH111"},
		}),
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Only: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	if r, _ := idx.GetSession("claude", sid); r == nil || r.Storage != "live" {
		t.Fatalf("Case A: live should win over stale archive, got %+v", r)
	}

	// Case B: Equal archive -> Archive WINS!
	_ = os.Remove(staleBundle.Path)
	_, _ = scanner.PruneMissingSources(idx, cfg)
	equalMsgs := []model.MessageRecord{
		{Agent: "claude", SessionID: sid, TSMs: liveRow.LastTS - 1000, Role: "user", Text: "archived msg 0 EQUALARCH222"},
		{Agent: "claude", SessionID: sid, TSMs: liveRow.LastTS, Role: "assistant", Text: "archived msg 1 EQUALARCH222"},
	}
	if _, err := archive.WriteBundle(primaryArch, "claude", []archive.CanonicalSessionInput{
		makeRichSampleSession("claude", sid, "Equal", "/home/user/col", equalMsgs[0].TSMs, equalMsgs),
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Only: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	if r, _ := idx.GetSession("claude", sid); r == nil || r.Storage != "archive" || r.ArchiveMount != "col-primary" {
		t.Fatalf("Case B: equal archive should win, got %+v", r)
	}

	// Case C: Richer archive on extra mount -> Extra archive WINS!
	richerMsgs := append(append([]model.MessageRecord{}, equalMsgs...), model.MessageRecord{
		Agent: "claude", SessionID: sid, TSMs: liveRow.LastTS + 10_000, Role: "user", Text: "extra RICHERARCH333",
	})
	if _, err := archive.WriteBundle(extraArch, "claude", []archive.CanonicalSessionInput{
		makeRichSampleSession("claude", sid, "Richer", "/home/user/col", richerMsgs[0].TSMs, richerMsgs),
	}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Only: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	if r, _ := idx.GetSession("claude", sid); r == nil || r.Storage != "archive" || r.ArchiveMount != "col-extra" {
		t.Fatalf("Case C: richer archive on col-extra should win, got %+v", r)
	}

	// Mount path relocation requires ZERO re-indexing!
	relocArch := filepath.Join(dir, "drive_F", "extra_moved")
	if err := os.MkdirAll(filepath.Dir(relocArch), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(extraArch, relocArch); err != nil {
		t.Fatal(err)
	}
	cfgV2 := cfg.Clone()
	cfgV2.ArchiveMounts["extra"] = relocArch
	readReloc, err := reader.ReadSessionMessages(idx, cfgV2, "claude", sid, reader.ReadSessionOptions{})
	if err != nil || readReloc == nil || !strings.Contains(readReloc.Messages[2].Record.Text, "RICHERARCH333") {
		t.Fatalf("relocated mount read failed without rescan: %+v err=%v", readReloc, err)
	}

	// Case D: Live session resumed with newer timestamp -> Live takes back over!
	f, err := os.OpenFile(livePath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"user","uuid":"u-resumed","sessionId":"collide-claude-1","timestamp":"2026-12-30T12:00:00.000Z","cwd":"/home/user/col","message":{"role":"user","content":"resumed live RESUMEDLIVE444"}}` + "\n")
	_ = f.Close()
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(livePath, future, future)

	if _, err := scanner.Scan(idx, cfgV2, scanner.ScanOptions{Only: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	if r, _ := idx.GetSession("claude", sid); r == nil || r.Storage != "live" {
		t.Fatalf("Case D: resumed live session should win back, got %+v", r)
	}
}

func TestEndToEndCollectorsRebindSearchRestoreAndTransferLifecycle(t *testing.T) {
	cfg := makeSQLiteTestConfig(t, true)
	zIDs := buildFullZCodeFixture(t, cfg)

	// Also add an OpenCode archived session and a Copilot CLI session!
	ocDB := cfg.ProviderPath("opencode")
	if err := os.MkdirAll(filepath.Dir(ocDB), 0o755); err != nil {
		t.Fatal(err)
	}
	odb, err := OpenSQLiteReadWrite(ocDB, 5000)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = odb.Exec(`
		CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER, time_archived INTEGER);
		CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT);
		CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, data TEXT);
	`)
	ocSID := "ses_e2e_oc1"
	_, _ = odb.Exec("INSERT INTO session VALUES(?, '/home/user/e2e', 'E2E OpenCode', ?, ?, ?)", ocSID, testOldTSMs, testOldTSMs+500, testOldTSMs+600)
	_, _ = odb.Exec("INSERT INTO message VALUES('m1', ?, ?, '{\"role\":\"user\"}')", ocSID, testOldTSMs+10)
	_, _ = odb.Exec("INSERT INTO part VALUES('p1', 'm1', ?, '{\"type\":\"text\",\"text\":\"E2E_OPENCODE_UNIQUE_TOKEN_77\"}')", ocSID)
	_ = odb.Close()
	ageTree(t, filepath.Dir(ocDB), testOldMtime)

	// Index live sessions first so RunArchive exercises zero-orphan in-place rebinding!
	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Only: []string{"zcode", "opencode"}}); err != nil {
		t.Fatal(err)
	}
	ocBefore, err := idx.GetSession("opencode", ocSID)
	if err != nil || ocBefore == nil || ocBefore.Storage != "live" {
		t.Fatalf("expected live indexed opencode session, got %+v err=%v", ocBefore, err)
	}
	ocIDsBefore, err := idx.MessageIDsForSession(ocBefore.ID)
	if err != nil || len(ocIDsBefore) != 1 {
		t.Fatalf("expected 1 opencode message before archive, got %v err=%v", ocIDsBefore, err)
	}

	// Archive + verify + rebind + purge both ZCode (native_archived_only) and OpenCode!
	cloudArchive := filepath.Join(t.TempDir(), "cloud-archive")
	cfg.ArchiveDir = cloudArchive

	runRes, err := RunArchive(idx, cfg, RunArchiveOptions{
		PlanOptions: PlanArchiveOptions{
			Agents:             []string{"zcode", "opencode"},
			NativeArchivedOnly: true,
		},
		ArchiveRoot: cloudArchive,
		PurgeSource: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if runRes.ArchivedCount != 2 || runRes.PurgedCount != 2 || len(runRes.Failed) != 0 {
		t.Fatalf("unexpected E2E RunArchive result: %+v", runRes)
	}

	// Verify zero-orphan rebinding preserved OpenCode message rowid and switched storage -> "archive"!
	ocAfter, err := idx.GetSession("opencode", ocSID)
	if err != nil || ocAfter == nil || ocAfter.Storage != "archive" {
		t.Fatalf("expected opencode rebound to archive, got %+v err=%v", ocAfter, err)
	}
	ocIDsAfter, err := idx.MessageIDsForSession(ocAfter.ID)
	if err != nil || len(ocIDsAfter) != 1 {
		t.Fatalf("expected 1 opencode message after rebind, got %v err=%v", ocIDsAfter, err)
	}
	var beforeID, afterID int64
	for _, id := range ocIDsBefore {
		beforeID = id
	}
	for _, id := range ocIDsAfter {
		afterID = id
	}
	if beforeID != afterID {
		t.Fatalf("zero-orphan rebind changed rowid: before=%d after=%d", beforeID, afterID)
	}

	// Unified search + reader + exporter work strictly from `.sdx` after live purge!
	hits, err := search.SearchMessages(idx, search.SearchOptions{
		Query: "E2E_OPENCODE_UNIQUE_TOKEN_77", Storage: "archived", ContextText: reader.ContextTextFunc(cfg),
	})
	if err != nil || hits.Total != 1 || hits.Items[0].ID != beforeID {
		t.Fatalf("archived FTS search after purge failed: %+v err=%v", hits, err)
	}
	readRes, err := reader.ReadSessionMessages(idx, cfg, "opencode", ocSID, reader.ReadSessionOptions{})
	if err != nil || readRes == nil || len(readRes.Messages) != 1 || !strings.Contains(readRes.Messages[0].Record.Text, "E2E_OPENCODE_UNIQUE_TOKEN_77") {
		t.Fatalf("ReadSessionMessages from archive failed: %+v err=%v", readRes, err)
	}
	expRes, err := reader.ExportSession(idx, cfg, "opencode", ocSID, exporter.Options{Format: "markdown"})
	if err != nil || expRes == nil || !strings.Contains(expRes.Content, "E2E_OPENCODE_UNIQUE_TOKEN_77") {
		t.Fatalf("ExportSession from archive failed: %+v err=%v", expRes, err)
	}

	// RestoreSession restores ZCode session tree cleanly to a fresh target directory.
	restoredZDir := filepath.Join(t.TempDir(), "restored-e2e-zcode")
	restRes, err := RestoreSession(idx, cfg, "zcode", zIDs["root"], RestoreOptions{TargetRoot: restoredZDir})
	if err != nil || restRes.Agent != "zcode" {
		t.Fatalf("RestoreSession(zcode) failed: %+v err=%v", restRes, err)
	}
	if !isRegularFile(filepath.Join(restoredZDir, "cli", "db", "db.sqlite")) {
		t.Fatal("restored zcode db.sqlite missing")
	}

	// Full transfer lifecycle: PackTransfer -> ReceiveBatch (PC archive) -> PurgeCloud -> RelocationStub!
	pcArchive := filepath.Join(t.TempDir(), "pc-archive")
	if _, err := archive.EnsureArchiveRoot(pcArchive, &archive.MountOptions{Label: "Local PC Archive", MountID: "pc-main-01"}); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(t.TempDir(), "transfer-manifest.json")
	packRes, err := archive.PackTransfer(cfg, archive.PackTransferOptions{
		DestLabel: "Local PC Archive",
		OutPath:   manifestPath,
	}, cloudArchive)
	if err != nil || packRes.BundleCount != 2 {
		t.Fatalf("PackTransfer failed: %+v err=%v", packRes, err)
	}

	pcCfg := makeIntegrationConfig(t, pcArchive, nil)
	pcIdx, err := index.Open(pcCfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer pcIdx.Close()
	receiptPath := filepath.Join(t.TempDir(), "transfer-receipt.json")
	recvRes, err := archive.ReceiveBatch(pcIdx, pcCfg, manifestPath, cloudArchive, &archive.ReceiveBatchOptions{
		DestArchiveRoot: pcArchive,
		InstallBatchOptions: archive.InstallBatchOptions{
			ReceiptOut: receiptPath,
		},
	})
	if err != nil || !recvRes.AllVerified || recvRes.VerifiedCount != 2 {
		t.Fatalf("ReceiveBatch failed: %+v err=%v", recvRes, err)
	}

	// Cloud purges transferred bundles using verified receipt -> records moved_off_host relocation stub!
	purgeCloudRes, err := archive.PurgeCloud(idx, cfg, receiptPath, &archive.PurgeCloudOptions{
		ArchiveRoot: cloudArchive,
	})
	if err != nil || purgeCloudRes.PurgedCount != 2 {
		t.Fatalf("PurgeCloud failed: %+v err=%v", purgeCloudRes, err)
	}

	// Verify relocation stub & NotFoundPayload integration on cloud host!
	stub := reader.CheckRelocatedSession(cfg, "opencode", ocSID)
	if stub == nil || stub.DestLabel != "Local PC Archive" {
		t.Fatalf("expected relocation stub pointing to Local PC Archive, got %+v", stub)
	}
	nf := search.NotFoundPayload(idx, "opencode", ocSID, nil, reader.RelocatedCheckFunc(cfg))
	hint := fmt.Sprint(nf["hint"])
	if !strings.Contains(hint, "Local PC Archive") {
		t.Fatalf("expected NotFoundPayload hint to mention Local PC Archive, got %+v", nf)
	}
}
