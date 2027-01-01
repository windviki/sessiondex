package collectors

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/provider"
)

func writeSimpleClaudeSession(t *testing.T, claudeDir, sid, token string, ageSec int64, cwd string) string {
	t.Helper()
	if cwd == "" {
		cwd = "/tmp/demo"
	}
	p := filepath.Join(claudeDir, "projects", "-tmp-demo", sid+".jsonl")
	writeJSONLFile(t, p, []map[string]any{
		{
			"type": "user", "timestamp": "2023-11-14T10:00:00Z", "cwd": cwd,
			"message": map[string]any{"role": "user", "content": "User prompt for " + token},
		},
		{
			"type": "assistant", "timestamp": "2023-11-14T10:01:00Z", "cwd": cwd,
			"message": map[string]any{
				"id": "msg_" + sid[:min(8, len(sid))], "role": "assistant", "model": "claude-sonnet-4",
				"content": []any{map[string]any{"type": "text", "text": "Assistant reply for " + token}},
			},
		},
	})
	mt := time.Now().Add(-time.Duration(ageSec) * time.Second)
	_ = os.Chtimes(p, mt, mt)
	return p
}

func indexLiveClaudeSessions(t *testing.T, idx *index.Index, claudeDir string) {
	t.Helper()
	p := provider.NewClaudeProvider(claudeDir)
	metas, err := p.Discover()
	if err != nil {
		t.Fatalf("claude discover: %v", err)
	}
	for _, m := range metas {
		m.Storage = "live"
		rowID, err := idx.UpsertSession(m, true)
		if err != nil {
			t.Fatalf("UpsertSession: %v", err)
		}
		msgs, err := p.IterMessages(m, false)
		if err != nil {
			t.Fatalf("IterMessages: %v", err)
		}
		for _, mr := range msgs {
			if _, err := idx.UpsertMessage(mr.Record, rowID); err != nil {
				t.Fatalf("UpsertMessage: %v", err)
			}
		}
		if err := idx.RefreshSessionStats(rowID); err != nil {
			t.Fatalf("RefreshSessionStats: %v", err)
		}
	}
}

func makeSampleCanonical(agent, sid, text string) archive.CanonicalSessionInput {
	t0 := testOldTSMs
	meta := model.SessionMeta{
		Agent: agent, SessionID: sid, Title: "Title " + sid, Cwd: "/tmp/demo",
		FilePath: "/tmp/" + sid + ".jsonl", FirstTS: t0, LastTS: t0 + 2000,
	}
	recs := []model.MessageRecord{
		{
			Agent: agent, SessionID: sid, Role: "user", TSMs: t0,
			Text: "Question " + text, Cwd: "/tmp/demo",
			Locator: model.NewJSONLLocator("/tmp/"+sid+".jsonl", 1),
		},
		{
			Agent: agent, SessionID: sid, Role: "assistant", TSMs: t0 + 2000,
			Text: "Answer " + text, Model: "claude-sonnet-4", Cwd: "/tmp/demo",
			Locator: model.NewJSONLLocator("/tmp/"+sid+".jsonl", 2),
		},
	}
	return archive.CanonicalSessionInput{Meta: meta, Messages: recs}
}

func TestRunArchiveRebindTwoPhasePurgeDriftAndCleanCaches(t *testing.T) {
	cfg := makeTestConfig(t)
	croot := cfg.ProviderPath("claude")
	sClean := "clean-sess-1"
	sDrift := "drift-sess-2"

	fClean := writeSimpleClaudeSession(t, croot, sClean, "CLEAN", 7200, "/home/user/two")
	fDrift := writeSimpleClaudeSession(t, croot, sDrift, "DRIFT", 7200, "/home/user/two")

	// Also seed caches across dsh & kimi.
	dshBk := filepath.Join(cfg.ProviderPath("dsh"), "backups", "upgrade-20261231")
	writeBytesFile(t, filepath.Join(dshBk, "sessions.tar"), bytes.Repeat([]byte("b"), 1000))
	kimiSI := filepath.Join(cfg.ProviderPath("kimi"), "search-index")
	writeBytesFile(t, filepath.Join(kimiSI, "idx.bin"), bytes.Repeat([]byte("k"), 500))

	// Open real v7 SQLite index and index both live sessions before archiving.
	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	indexLiveClaudeSessions(t, idx, croot)

	cleanRowBefore, err := idx.GetSession("claude", sClean)
	if err != nil || cleanRowBefore == nil || cleanRowBefore.Storage != "live" {
		t.Fatalf("expected live indexed session %s, got %+v err=%v", sClean, cleanRowBefore, err)
	}
	msgIDsBefore, err := idx.MessageIDsForSession(cleanRowBefore.ID)
	if err != nil || len(msgIDsBefore) != 2 {
		t.Fatalf("expected 2 message IDs before archive, got %v err=%v", msgIDsBefore, err)
	}
	beforeRowIDSet := make(map[int64]bool, len(msgIDsBefore))
	for _, id := range msgIDsBefore {
		beforeRowIDSet[id] = true
	}

	// Phase 1: archive without purging -> zero-orphan in-place rebind!
	archiveRoot := filepath.Join(t.TempDir(), "archive-2p")
	res1, err := RunArchive(idx, cfg, RunArchiveOptions{
		PlanOptions: PlanArchiveOptions{Agents: []string{"claude"}},
		ArchiveRoot: archiveRoot,
		PurgeSource: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res1.ArchivedCount != 2 || res1.PurgedCount != 0 {
		t.Fatalf("unexpected phase 1 result: %+v", res1)
	}
	for _, arc := range res1.Archived {
		if !arc.IndexRebound {
			t.Fatalf("expected IndexRebound=true for %s", arc.RootSessionID)
		}
	}
	// Verify zero-orphan rebind preserved message rowids AND flipped storage -> "archive"!
	cleanRowAfter, err := idx.GetSession("claude", sClean)
	if err != nil || cleanRowAfter == nil || cleanRowAfter.Storage != "archive" {
		t.Fatalf("expected session rebound to archive, got %+v err=%v", cleanRowAfter, err)
	}
	msgIDsAfter, err := idx.MessageIDsForSession(cleanRowAfter.ID)
	if err != nil || len(msgIDsAfter) != len(msgIDsBefore) {
		t.Fatalf("zero-orphan rebind count mismatch: before=%v after=%v err=%v", msgIDsBefore, msgIDsAfter, err)
	}
	for key, id := range msgIDsAfter {
		if !strings.HasPrefix(key, "sdx:claude:") {
			t.Fatalf("expected sdx:claude: msg_key after rebind, got %q", key)
		}
		if !beforeRowIDSet[id] {
			t.Fatalf("zero-orphan rebind changed message rowid: got %d not in %v", id, beforeRowIDSet)
		}
	}

	// Mutate sDrift AFTER archiving -> fingerprint drift MUST abort purging sDrift!
	f, err := os.OpenFile(fDrift, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"user","sessionId":"drift-sess-2","timestamp":"2023-11-14T11:00:00Z","message":{"role":"user","content":"new message"}}` + "\n")
	_ = f.Close()
	oldT := time.Unix(testOldMtime+5, 0)
	_ = os.Chtimes(fDrift, oldT, oldT)

	// Phase 2: deferred PurgeSourcesForBatch.
	res2, err := PurgeSourcesForBatch(idx, cfg, res1.BatchID, PurgeBatchOptions{ArchiveRoot: archiveRoot})
	if err != nil {
		t.Fatal(err)
	}
	if res2.PurgedCount != 1 || res2.Purged[0].RootSessionID != sClean {
		t.Fatalf("expected only %s purged, got %+v", sClean, res2)
	}
	if len(res2.Skipped) != 1 || res2.Skipped[0].RootSessionID != sDrift || !strings.Contains(res2.Skipped[0].Reason, "modified") {
		t.Fatalf("expected %s skipped for drift, got %+v", sDrift, res2.Skipped)
	}
	if pathExistsAny(fClean) {
		t.Fatalf("expected %s deleted", fClean)
	}
	if !isRegularFile(fDrift) {
		t.Fatalf("drift-protected %s must survive!", fDrift)
	}

	// Ledger has 2 archived + 1 source_purged entries.
	ledger, err := archive.ReadLedger(archiveRoot)
	if err != nil {
		t.Fatal(err)
	}
	archivedEvs, purgedEvs := 0, 0
	for _, ev := range ledger {
		switch strVal(ev["event"]) {
		case "archived":
			archivedEvs++
		case "source_purged":
			purgedEvs++
		}
	}
	if archivedEvs != 2 || purgedEvs != 1 {
		t.Fatalf("ledger counts archived=%d purged=%d, want 2 and 1", archivedEvs, purgedEvs)
	}

	// Cache advisory & opt-in cleaner: DryRun=true vs DryRun=false.
	advisories, err := ScanCaches(cfg)
	if err != nil || len(advisories) != 2 {
		t.Fatalf("ScanCaches got %+v err=%v, want 2", advisories, err)
	}
	dry, err := CleanCaches(cfg, CleanCachesOptions{}) // default DryRun=true
	if err != nil || !dry.DryRun || dry.CleanedCount != 2 || dry.ReclaimedBytes != 1500 {
		t.Fatalf("CleanCaches dry_run got %+v err=%v", dry, err)
	}
	if !isExistingDir(dshBk) || !isExistingDir(kimiSI) {
		t.Fatal("DryRun must not delete caches")
	}
	realClean, err := CleanCaches(cfg, CleanCachesOptions{IDs: []string{"dsh/backups"}, DryRun: BoolPtr(false)})
	if err != nil || realClean.DryRun || realClean.CleanedCount != 1 || realClean.ReclaimedBytes != 1000 {
		t.Fatalf("CleanCaches real got %+v err=%v", realClean, err)
	}
	if pathExistsAny(dshBk) || !isExistingDir(kimiSI) {
		t.Fatal("CleanCaches should delete only dsh/backups and preserve kimi/search-index")
	}
}

func TestPlanFiltersMtimeGraceAndTamperedBundlePurgeRefusal(t *testing.T) {
	cfg := makeTestConfig(t)
	croot := cfg.ProviderPath("claude")
	proj := filepath.Join(croot, "projects", "-home-user-filter")
	sOld := "filter-old-1"
	sRecent := "filter-recent-2"

	pOld := filepath.Join(proj, sOld+".jsonl")
	writeJSONLFile(t, pOld, []map[string]any{
		{
			"type": "user", "sessionId": sOld, "timestamp": "2023-01-01T00:00:00Z",
			"cwd":     "/home/user/alpha",
			"message": map[string]any{"role": "user", "content": strings.Repeat("X", 2000)},
		},
	})
	_ = os.Chtimes(pOld, time.Unix(testOldMtime, 0), time.Unix(testOldMtime, 0))

	pRecent := filepath.Join(proj, sRecent+".jsonl")
	writeJSONLFile(t, pRecent, []map[string]any{
		{
			"type": "user", "sessionId": sRecent, "timestamp": time.Now().UTC().Format(time.RFC3339),
			"cwd":     "/home/user/beta",
			"message": map[string]any{"role": "user", "content": "hi"},
		},
	})

	// Default 300s mtime grace blocks sRecent.
	pGrace, err := PlanArchive(nil, cfg, PlanArchiveOptions{Agents: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(pGrace.Items) != 1 || pGrace.Items[0].RootSessionID != sOld {
		t.Fatalf("expected only %s eligible, got %+v", sOld, pGrace.Items)
	}
	if len(pGrace.SkippedActive) != 1 || pGrace.SkippedActive[0].RootSessionID != sRecent {
		t.Fatalf("expected %s skipped by mtime grace, got %+v", sRecent, pGrace.SkippedActive)
	}

	// OlderThanDays + BeforeTS + MinBytes + CwdGlob ("*/alpha" crossing slashes!).
	pFiltered, err := PlanArchive(nil, cfg, PlanArchiveOptions{
		Agents:        []string{"claude"},
		OlderThanDays: Float64Ptr(30),
		BeforeTS:      Int64Ptr(1700000000000),
		MinBytes:      1000,
		CwdGlob:       "*/alpha",
		Archive:       ArchiveOptions{ActiveGraceSeconds: IntPtr(0)},
	})
	if err != nil || len(pFiltered.Items) != 1 || pFiltered.Items[0].RootSessionID != sOld {
		t.Fatalf("filtered plan mismatch: %+v err=%v", pFiltered, err)
	}

	pTiny, err := PlanArchive(nil, cfg, PlanArchiveOptions{
		Agents:   []string{"claude"},
		MinBytes: 999999,
		Archive:  ArchiveOptions{ActiveGraceSeconds: IntPtr(0)},
	})
	if err != nil || len(pTiny.Items) != 0 {
		t.Fatalf("expected empty plan for huge MinBytes, got %+v err=%v", pTiny, err)
	}

	// Archive sOld without purge, then tamper with .sdx -> PurgeSourcesForBatch MUST REFUSE!
	archiveRoot := filepath.Join(t.TempDir(), "archive-tamper")
	res, err := RunArchive(nil, cfg, RunArchiveOptions{
		Plan:        pFiltered,
		ArchiveRoot: archiveRoot,
		PurgeSource: false,
	})
	if err != nil || res.ArchivedCount != 1 {
		t.Fatalf("RunArchive failed: %+v err=%v", res, err)
	}
	bundlePath := res.Archived[0].Path
	rawB, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	rawB[len(rawB)-5] ^= 0xFF
	if err := os.WriteFile(bundlePath, rawB, 0o644); err != nil {
		t.Fatal(err)
	}

	purgeRes, err := PurgeSourcesForBatch(nil, cfg, res.BatchID, PurgeBatchOptions{ArchiveRoot: archiveRoot})
	if err != nil {
		t.Fatal(err)
	}
	if purgeRes.PurgedCount != 0 || len(purgeRes.Errors) != 1 {
		t.Fatalf("expected tampered bundle refused, got %+v", purgeRes)
	}
	if !isRegularFile(pOld) {
		t.Fatal("live source must remain untouched when bundle verification fails")
	}
}

func TestDeleteLiveArchivedDualResidentActiveOfflineStaleBatchAndCompact(t *testing.T) {
	cfg := makeTestConfig(t)
	tmp := t.TempDir()
	archDir := filepath.Join(tmp, "archive")
	coldDir := filepath.Join(tmp, "cold_usb")
	coldDetached := filepath.Join(tmp, "cold_usb_detached")

	if _, err := archive.EnsureArchiveRoot(archDir, &archive.MountOptions{Label: "Primary", MountID: "pri-del-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.EnsureArchiveRoot(coldDir, &archive.MountOptions{Label: "Cold USB", Removable: true, MountID: "cold-del-1"}); err != nil {
		t.Fatal(err)
	}
	cfg.ArchiveDir = archDir
	cfg.ArchiveMounts = map[string]string{"cold": coldDir}
	claudeDir := cfg.ProviderPath("claude")

	sidLiveOnly := "aaaa1111-0000-0000-0000-000000000001"
	sidArchOnly := "bbbb2222-0000-0000-0000-000000000002"
	sidDualLive := "cccc3333-0000-0000-0000-000000000003"
	sidDualArch := "dddd4444-0000-0000-0000-000000000004"
	sidDualBoth := "eeee5555-0000-0000-0000-000000000005"
	sidActive := "ffff6666-0000-0000-0000-000000000006"
	sidStale := "12347777-0000-0000-0000-000000000007"
	sidOffline := "88889999-0000-0000-0000-000000000008"
	sidBatch := "99990000-0000-0000-0000-000000000009"

	fLive := writeSimpleClaudeSession(t, claudeDir, sidLiveOnly, "LIVEONLY", 7200, "")
	fArchSrc := writeSimpleClaudeSession(t, claudeDir, sidArchOnly, "ARCHONLY", 7200, "")
	fDualLive := writeSimpleClaudeSession(t, claudeDir, sidDualLive, "DUALLIVE", 7200, "")
	fDualArch := writeSimpleClaudeSession(t, claudeDir, sidDualArch, "DUALARCH", 7200, "")
	fDualBoth := writeSimpleClaudeSession(t, claudeDir, sidDualBoth, "DUALBOTH", 7200, "")
	fActive := writeSimpleClaudeSession(t, claudeDir, sidActive, "ACTIVESESS", 5, "")
	fStale := writeSimpleClaudeSession(t, claudeDir, sidStale, "STALEONLY", 7200, "")
	fBatch := writeSimpleClaudeSession(t, claudeDir, sidBatch, "BATCHONLY", 7200, "")

	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	indexLiveClaudeSessions(t, idx, claudeDir)

	// Archive sidArchOnly (purge source) and 3 dual-resident sessions (keep source).
	if _, err := RunArchive(idx, cfg, RunArchiveOptions{
		PlanOptions: PlanArchiveOptions{Agents: []string{"claude"}, SessionIDs: []string{sidArchOnly}},
		ArchiveRoot: archDir,
		PurgeSource: true,
	}); err != nil {
		t.Fatal(err)
	}
	if pathExistsAny(fArchSrc) {
		t.Fatal("expected fArchSrc purged")
	}

	if _, err := RunArchive(idx, cfg, RunArchiveOptions{
		PlanOptions: PlanArchiveOptions{Agents: []string{"claude"}, SessionIDs: []string{sidDualLive, sidDualArch, sidDualBoth}},
		ArchiveRoot: archDir,
		PurgeSource: false,
	}); err != nil {
		t.Fatal(err)
	}
	if !isRegularFile(fDualLive) || !isRegularFile(fDualArch) || !isRegularFile(fDualBoth) {
		t.Fatal("dual-resident live files must remain after archive without purge")
	}

	// Archive sidBatch in its own batch to test BatchID deletion.
	batchArcRes, err := RunArchive(idx, cfg, RunArchiveOptions{
		PlanOptions: PlanArchiveOptions{Agents: []string{"claude"}, SessionIDs: []string{sidBatch}},
		ArchiveRoot: archDir,
		PurgeSource: true,
	})
	if err != nil || batchArcRes.ArchivedCount != 1 {
		t.Fatalf("archive sidBatch failed: %+v err=%v", batchArcRes, err)
	}
	if pathExistsAny(fBatch) {
		t.Fatal("expected fBatch purged")
	}

	// Write one bundle onto removable cold mount and index it.
	coldRes, err := archive.WriteBundle(coldDir, "claude", []archive.CanonicalSessionInput{
		makeSampleCanonical("claude", sidOffline, "OFFLINE"),
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	reindexSurvivingArchiveBundles(idx, cfg, []ArchivedBundleRef{{
		MountID:       "cold-del-1",
		MountLabel:    "Cold USB",
		MountRoot:     coldDir,
		Relpath:       coldRes.Relpath,
		Path:          coldRes.Path,
		ArchiveID:     coldRes.ArchiveID,
		RootSessionID: sidOffline,
		SessionIDs:    []string{sidOffline},
		BundleBytes:   coldRes.BundleBytes,
		ArchivedAt:    coldRes.Manifest.ArchivedAt,
		Restorable:    true,
		Online:        true,
	}})

	// Externally delete fStale so it becomes a stale index entry.
	_ = os.Remove(fStale)

	// 0. DryRun preview leaves files untouched.
	dryRes, err := DeleteSessions(idx, cfg, DeleteOptions{
		Agents: []string{"claude"}, SessionIDs: []string{sidLiveOnly}, DryRun: true,
	})
	if err != nil || !dryRes.DryRun || dryRes.Plan == nil || len(dryRes.Plan.Items) != 1 || !isRegularFile(fLive) {
		t.Fatalf("DryRun delete failed: %+v err=%v", dryRes, err)
	}

	// 1. Live-only delete removes file & index row immediately.
	res1, err := DeleteSessions(idx, cfg, DeleteOptions{
		Agents: []string{"claude"}, SessionIDs: []string{sidLiveOnly},
	})
	if err != nil || res1.DeletedCount != 1 || res1.LiveDeletedCount != 1 || pathExistsAny(fLive) {
		t.Fatalf("live-only delete failed: %+v err=%v", res1, err)
	}
	if row, _ := idx.GetSession("claude", sidLiveOnly); row != nil {
		t.Fatalf("expected index row gone for %s", sidLiveOnly)
	}

	// 2. Archived-only delete unlinks .sdx bundle, writes ledger, removes index row.
	dp2, err := PlanDelete(idx, cfg, DeleteOptions{Agents: []string{"claude"}, SessionIDs: []string{sidArchOnly}})
	if err != nil || len(dp2.Items) != 1 || dp2.Items[0].HasLive || !dp2.Items[0].HasArchive {
		t.Fatalf("archived-only plan failed: %+v err=%v", dp2, err)
	}
	b2 := dp2.Items[0].ArchiveBundles[0].Path
	res2, err := DeleteSessions(idx, cfg, DeleteOptions{Plan: dp2})
	if err != nil || res2.DeletedCount != 1 || res2.ArchiveDeletedCount != 1 || pathExistsAny(b2) {
		t.Fatalf("archived-only delete failed: %+v err=%v", res2, err)
	}
	if row, _ := idx.GetSession("claude", sidArchOnly); row != nil {
		t.Fatalf("expected index row gone for %s", sidArchOnly)
	}
	ledger, _ := archive.ReadLedger(archDir)
	foundDelEv := false
	for _, ev := range ledger {
		if strVal(ev["event"]) == "session_deleted" && strVal(ev["root_session_id"]) == sidArchOnly {
			foundDelEv = true
		}
	}
	if !foundDelEv {
		t.Fatal("expected session_deleted ledger event")
	}

	// 3. Dual-resident scope="live" deletes live file, preserves .sdx & archived index row.
	dp3, err := PlanDelete(idx, cfg, DeleteOptions{Agents: []string{"claude"}, SessionIDs: []string{sidDualLive}, Scope: "live"})
	if err != nil || len(dp3.Items) != 1 || !dp3.Items[0].HasLive || !dp3.Items[0].HasArchive {
		t.Fatalf("dual-live plan failed: %+v err=%v", dp3, err)
	}
	b3 := dp3.Items[0].ArchiveBundles[0].Path
	res3, err := DeleteSessions(idx, cfg, DeleteOptions{Plan: dp3})
	if err != nil || res3.DeletedCount != 1 || res3.Deleted[0].SurvivingStorage != "archive" || pathExistsAny(fDualLive) || !isRegularFile(b3) {
		t.Fatalf("dual-live delete failed: %+v err=%v", res3, err)
	}
	if row3, _ := idx.GetSession("claude", sidDualLive); row3 == nil || row3.Storage != "archive" {
		t.Fatalf("expected surviving archive index row, got %+v", row3)
	}

	// 4. Dual-resident scope="archive" deletes .sdx, preserves live file & flips index back to storage="live".
	dp4, err := PlanDelete(idx, cfg, DeleteOptions{Agents: []string{"claude"}, SessionIDs: []string{sidDualArch}, Scope: "archive"})
	if err != nil || len(dp4.Items) != 1 {
		t.Fatalf("dual-arch plan failed: %+v err=%v", dp4, err)
	}
	b4 := dp4.Items[0].ArchiveBundles[0].Path
	res4, err := DeleteSessions(idx, cfg, DeleteOptions{Plan: dp4})
	if err != nil || res4.DeletedCount != 1 || res4.Deleted[0].SurvivingStorage != "live" || pathExistsAny(b4) || !isRegularFile(fDualArch) {
		t.Fatalf("dual-arch delete failed: %+v err=%v", res4, err)
	}
	if row4, _ := idx.GetSession("claude", sidDualArch); row4 == nil || row4.Storage != "live" {
		t.Fatalf("expected surviving live index row, got %+v", row4)
	}

	// 5. Dual-resident scope="all" deletes BOTH live file and .sdx bundle.
	dp5, err := PlanDelete(idx, cfg, DeleteOptions{Agents: []string{"claude"}, SessionIDs: []string{sidDualBoth}, Scope: "all"})
	if err != nil || len(dp5.Items) != 1 {
		t.Fatalf("dual-both plan failed: %+v err=%v", dp5, err)
	}
	b5 := dp5.Items[0].ArchiveBundles[0].Path
	res5, err := DeleteSessions(idx, cfg, DeleteOptions{Plan: dp5})
	if err != nil || res5.DeletedCount != 1 || !res5.Deleted[0].LiveDeleted || !res5.Deleted[0].ArchiveDeleted || pathExistsAny(fDualBoth) || pathExistsAny(b5) {
		t.Fatalf("dual-both delete failed: %+v err=%v", res5, err)
	}
	if row5, _ := idx.GetSession("claude", sidDualBoth); row5 != nil {
		t.Fatalf("expected index row gone for %s", sidDualBoth)
	}

	// 6. Active session is blocked in SkippedActive.
	dpAct, err := PlanDelete(idx, cfg, DeleteOptions{Agents: []string{"claude"}, SessionIDs: []string{sidActive}})
	if err != nil || len(dpAct.Items) != 0 || len(dpAct.SkippedActive) != 1 || !isRegularFile(fActive) {
		t.Fatalf("expected active session blocked, got %+v err=%v", dpAct, err)
	}

	// 7. Stale index entry cleanly pruned.
	dpStale, err := PlanDelete(idx, cfg, DeleteOptions{Agents: []string{"claude"}, SessionIDs: []string{sidStale}})
	if err != nil || len(dpStale.Items) != 1 || !dpStale.Items[0].StaleIndexOnly {
		t.Fatalf("expected stale index item, got %+v err=%v", dpStale, err)
	}
	resStale, err := DeleteSessions(idx, cfg, DeleteOptions{Plan: dpStale})
	if err != nil || resStale.StalePrunedCount != 1 {
		t.Fatalf("stale prune failed: %+v err=%v", resStale, err)
	}
	if row, _ := idx.GetSession("claude", sidStale); row != nil {
		t.Fatalf("expected stale index row gone")
	}

	// 8. Delete by BatchID + CompactIndex=true!
	resBatch, err := DeleteSessions(idx, cfg, DeleteOptions{
		BatchID:      batchArcRes.BatchID,
		ArchiveRoot:  archDir,
		CompactIndex: true,
	})
	if err != nil || resBatch.DeletedCount != 1 || !resBatch.IndexCompacted {
		t.Fatalf("batch delete + compact failed: %+v err=%v", resBatch, err)
	}
	if row, _ := idx.GetSession("claude", sidBatch); row != nil {
		t.Fatalf("expected batch session %s gone", sidBatch)
	}

	// 9. Detach removable mount -> OfflineBlocked, never mutated!
	if err := os.Rename(coldDir, coldDetached); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Rename(coldDetached, coldDir) }()

	dpOff, err := PlanDelete(idx, cfg, DeleteOptions{Agents: []string{"claude"}, SessionIDs: []string{sidOffline}})
	if err != nil || len(dpOff.Items) != 0 || len(dpOff.OfflineBlocked) != 1 || dpOff.OfflineBlocked[0].OfflineMountID != "cold-del-1" {
		t.Fatalf("expected offline_blocked for detached mount, got %+v err=%v", dpOff, err)
	}
	if row, _ := idx.GetSession("claude", sidOffline); row == nil {
		t.Fatalf("offline session row must remain preserved in index")
	}
}

func TestPlanRestoreAndRestoreSessionLifecycle(t *testing.T) {
	cfg := makeTestConfig(t)
	tmp := t.TempDir()
	archDir := filepath.Join(tmp, "archive")
	coldDir := filepath.Join(tmp, "cold")
	coldDetached := filepath.Join(tmp, "cold-off")
	if _, err := archive.EnsureArchiveRoot(archDir, &archive.MountOptions{Label: "Primary", MountID: "pri-res-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.EnsureArchiveRoot(coldDir, &archive.MountOptions{Label: "Cold", Removable: true, MountID: "cold-res-1"}); err != nil {
		t.Fatal(err)
	}
	cfg.ArchiveDir = archDir
	cfg.ArchiveMounts = map[string]string{"cold": coldDir}

	claudeDir := cfg.ProviderPath("claude")
	sid := "rest1111-0000-0000-0000-000000000001"
	sidLive := "live2222-0000-0000-0000-000000000002"
	sidOff := "off33333-0000-0000-0000-000000000003"
	sidReloc := "rel44444-0000-0000-0000-000000000004"

	srcPath := writeSimpleClaudeSession(t, claudeDir, sid, "RESTORE_ME", 7200, "")
	writeSimpleClaudeSession(t, claudeDir, sidLive, "LIVE_STAY", 7200, "")

	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	indexLiveClaudeSessions(t, idx, claudeDir)

	// Archive + purge sid.
	arcRes, err := RunArchive(idx, cfg, RunArchiveOptions{
		PlanOptions: PlanArchiveOptions{Agents: []string{"claude"}, SessionIDs: []string{sid}},
		ArchiveRoot: archDir,
		PurgeSource: true,
	})
	if err != nil || arcRes.PurgedCount != 1 || pathExistsAny(srcPath) {
		t.Fatalf("archive+purge sid failed: %+v err=%v", arcRes, err)
	}

	// PlanRestore on archived session (accepts short prefix via idx.ResolveSession!).
	rp, err := PlanRestore(idx, cfg, "claude", sid[:8], RestoreOptions{})
	if err != nil {
		t.Fatalf("PlanRestore failed: %v", err)
	}
	if rp.RootSessionID != sid || !rp.Restorable || rp.HasLive || rp.MountID != "pri-res-1" {
		t.Fatalf("unexpected PlanRestore result: %+v", rp)
	}

	// PlanRestore on live session fails with ErrArchive.
	if _, err := PlanRestore(idx, cfg, "claude", sidLive, RestoreOptions{}); !errors.Is(err, model.ErrArchive) {
		t.Fatalf("expected ErrArchive for already-live session, got %v", err)
	}

	// RestoreSession restores live file back to default claudeDir and appends ledger event!
	rr, err := RestoreSession(idx, cfg, "claude", sid[:8], RestoreOptions{})
	if err != nil {
		t.Fatalf("RestoreSession failed: %v", err)
	}
	if rr.RootSessionID != sid || rr.Agent != "claude" || !isRegularFile(srcPath) {
		t.Fatalf("RestoreSession did not restore live file: %+v", rr)
	}
	ledger, _ := archive.ReadLedger(archDir)
	hasRestored := false
	for _, ev := range ledger {
		if strVal(ev["event"]) == "restored" && strVal(ev["root_session_id"]) == sid {
			hasRestored = true
		}
	}
	if !hasRestored {
		t.Fatal("expected restored event in ledger.jsonl")
	}

	// PlanRestore now warns that live copy already exists!
	rp2, err := PlanRestore(idx, cfg, "claude", sid, RestoreOptions{})
	if err != nil || !rp2.HasLive || len(rp2.Warnings) == 0 {
		t.Fatalf("expected HasLive=true + warning after restore, got %+v err=%v", rp2, err)
	}

	// Offline mount -> ErrArchiveOffline.
	coldRes, err := archive.WriteBundle(coldDir, "claude", []archive.CanonicalSessionInput{
		makeSampleCanonical("claude", sidOff, "OFF"),
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	reindexSurvivingArchiveBundles(idx, cfg, []ArchivedBundleRef{{
		MountID: "cold-res-1", MountLabel: "Cold", MountRoot: coldDir,
		Relpath: coldRes.Relpath, Path: coldRes.Path, ArchiveID: coldRes.ArchiveID,
		RootSessionID: sidOff, SessionIDs: []string{sidOff}, BundleBytes: coldRes.BundleBytes,
		ArchivedAt: coldRes.Manifest.ArchivedAt, Restorable: true, Online: true,
	}})
	if err := os.Rename(coldDir, coldDetached); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Rename(coldDetached, coldDir) }()
	if _, err := PlanRestore(idx, cfg, "claude", sidOff, RestoreOptions{}); !errors.Is(err, model.ErrArchiveOffline) {
		t.Fatalf("expected ErrArchiveOffline for detached mount, got %v", err)
	}

	// Relocated stub -> ErrArchiveRelocated.
	if err := archive.RecordRelocationStub(archDir, archive.RelocationStub{
		Agent: "claude", RootSessionID: sidReloc, SessionIDs: []string{sidReloc},
		DestLabel: "NAS-Cold", MountID: "nas-1", MovedAt: time.Now().UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanRestore(idx, cfg, "claude", sidReloc, RestoreOptions{}); !errors.Is(err, model.ErrArchiveRelocated) {
		t.Fatalf("expected ErrArchiveRelocated for relocated session, got %v", err)
	}
}
