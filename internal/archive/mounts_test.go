package archive

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/windviki/sessiondex/internal/model"
)

func TestMountsSentinelOfflineProbeAndResolve(t *testing.T) {
	tmp := t.TempDir()
	ssdDir := filepath.Join(tmp, "ssd_archive")
	hddDir := filepath.Join(tmp, "cold_hdd_archive")
	missingDir := filepath.Join(tmp, "unmounted_usb")

	ssdMount, err := EnsureArchiveRoot(ssdDir, &MountOptions{Label: "local-ssd", MountID: "ssd-01", Primary: true})
	if err != nil {
		t.Fatalf("EnsureArchiveRoot ssd failed: %v", err)
	}
	hddMount, err := EnsureArchiveRoot(hddDir, &MountOptions{Label: "cold-hdd", Removable: true, MountID: "hdd-01"})
	if err != nil {
		t.Fatalf("EnsureArchiveRoot hdd failed: %v", err)
	}

	// Idempotent EnsureArchiveRoot preserves mount_id & label
	ssdAgain, err := EnsureArchiveRoot(ssdDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ssdAgain.MountID != "ssd-01" || ssdAgain.Label != "local-ssd" {
		t.Fatalf("EnsureArchiveRoot not idempotent: %+v", ssdAgain)
	}

	// ProbeMount on missing directory marks offline WITHOUT creating the directory!
	offlineMount := ProbeMount(missingDir, &MountOptions{FallbackID: "usb-01", Label: "usb-cold", Removable: true})
	if offlineMount.Online {
		t.Fatalf("expected offline mount for missing dir")
	}
	if offlineMount.MountID != "usb-01" || offlineMount.Label != "usb-cold" {
		t.Fatalf("unexpected offline mount metadata: %+v", offlineMount)
	}
	if _, err := os.Stat(missingDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ProbeMount MUST NOT create missing directory, stat err=%v", err)
	}

	// Write bundles onto both mounts and scan
	resSSD, err := WriteBundle(
		ssdDir, "claude",
		[]CanonicalSessionInput{
			makeSimpleSession("claude", "c-root-1", 3, 0, "SSD Claude", false, ""),
			makeSimpleSession("claude", "c-sub-1", 2, 0, "SSD Sub", true, "c-root-1"),
		},
		[]RawEntry{{Relpath: "notes.md", Data: []byte("# SSD note"), Category: "sidecar"}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	resHDD, err := WriteBundle(
		hddDir, "zcode",
		[]CanonicalSessionInput{makeSimpleSession("zcode", "z-root-1", 4, 0, "HDD ZCode", false, "")},
		[]RawEntry{{Relpath: "artifact.txt", Data: []byte("hdd artifact"), Category: "sidecar"}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	// Place a corrupt .sdx and a .staging/.sdx to ensure ScanMountBundles skips both
	_ = os.WriteFile(filepath.Join(ssdDir, "corrupt.sdx"), []byte("bad"), 0o644)
	_ = os.MkdirAll(filepath.Join(ssdDir, ".staging"), 0o755)
	_ = os.WriteFile(filepath.Join(ssdDir, ".staging", "ignored.sdx"), []byte("bad"), 0o644)

	scannedSSD, err := ScanMountBundles(ssdMount)
	if err != nil || len(scannedSSD) != 1 || scannedSSD[0].Relpath != resSSD.Relpath {
		t.Fatalf("ScanMountBundles ssd unexpected: %+v err=%v", scannedSSD, err)
	}

	mountsMap := map[string]model.ArchiveMount{
		ssdMount.MountID:     ssdMount,
		hddMount.MountID:     hddMount,
		offlineMount.MountID: offlineMount,
	}
	resolved, err := ResolveBundlePath("hdd-01", resHDD.Relpath, mountsMap)
	if err != nil || resolved != resHDD.Path {
		t.Fatalf("ResolveBundlePath online failed: %q err=%v", resolved, err)
	}

	// Missing bundle on online mount -> os.ErrNotExist
	if _, err := ResolveBundlePath("ssd-01", "claude/2025/12/nonexistent.sdx", mountsMap); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for missing file on online mount, got %v", err)
	}

	// Unknown mount -> ArchiveOfflineError
	if _, err := ResolveBundlePath("unknown-mount", resHDD.Relpath, mountsMap); !errors.Is(err, model.ErrArchiveOffline) {
		t.Fatalf("expected ErrArchiveOffline for unknown mount, got %v", err)
	}

	// Hot-unplug cold HDD (remove sentinel file) -> live check triggers ArchiveOfflineError!
	if err := os.Remove(filepath.Join(hddDir, SentinelFilename)); err != nil {
		t.Fatal(err)
	}
	reprobed := ProbeMount(hddDir, &MountOptions{FallbackID: "hdd-01", Label: "cold-hdd", Removable: true})
	if reprobed.Online {
		t.Fatalf("expected reprobed mount to be offline after sentinel removal")
	}
	_, err = ResolveBundlePath("hdd-01", resHDD.Relpath, mountsMap)
	var offErr *model.ArchiveOfflineError
	if !errors.As(err, &offErr) {
		t.Fatalf("expected *model.ArchiveOfflineError after sentinel removal, got %v", err)
	}
	if offErr.MountID != "hdd-01" || offErr.Label != "cold-hdd" || offErr.Relpath != resHDD.Relpath || !strings.Contains(offErr.RootPath, hddDir) {
		t.Fatalf("ArchiveOfflineError fields mismatch: %+v", offErr)
	}
}

func TestLedgerConcurrencyResilienceAndRelocation(t *testing.T) {
	tmp := t.TempDir()
	arch := filepath.Join(tmp, "ledger_arch")
	if _, err := EnsureArchiveRoot(arch, &MountOptions{Label: "cloud"}); err != nil {
		t.Fatal(err)
	}

	// Concurrent appends under -race
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if err := AppendLedger(arch, map[string]any{
					"event": "test_event",
					"g":     i,
					"seq":   j,
				}); err != nil {
					t.Errorf("AppendLedger failed: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()

	// Append two moved_off_host stubs for the same session with different timestamps
	if err := RecordRelocationStub(arch, RelocationStub{
		MovedAt:    1_700_000_000_000,
		Agent:      "claude",
		SessionIDs: []string{"sess-reloc-1"},
		DestLabel:  "old-pc",
		MountID:    "m-old",
	}); err != nil {
		t.Fatal(err)
	}
	if err := RecordRelocationStub(arch, RelocationStub{
		MovedAt:    1_760_000_000_000,
		Agent:      "claude",
		SessionIDs: []string{"sess-reloc-1", "sess-reloc-sub-9"},
		DestLabel:  "new-pc",
		MountID:    "m-new",
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate mid-write crash leaving a partial JSON line without newline
	f, err := os.OpenFile(filepath.Join(arch, LedgerFilename), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte(`{"event":"moved_off_host","truncated":`))
	_ = f.Close()

	// Subsequent AppendLedger must insert a leading newline so the new record is not corrupted!
	if err := RecordRelocationStub(arch, RelocationStub{
		MovedAt:    1_761_000_000_000,
		Agent:      "kimi",
		SessionIDs: []string{"kimi-unique-999", "kimi-unique-111"},
		DestLabel:  "nas-box",
		MountID:    "m-nas",
	}); err != nil {
		t.Fatal(err)
	}

	events, err := ReadLedger(arch)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 40+3 {
		t.Fatalf("expected 43 valid events (skipping 1 truncated line), got %d", len(events))
	}

	// Latest moved_off_host wins
	latest, err := CheckRelocatedSession([]string{arch}, "claude", "sess-reloc-1")
	if err != nil || latest == nil {
		t.Fatalf("CheckRelocatedSession failed: stub=%+v err=%v", latest, err)
	}
	if latest.DestLabel != "new-pc" || latest.MountID != "m-new" {
		t.Fatalf("expected latest stub new-pc/m-new, got %+v", latest)
	}
	relocErr := latest.ToError()
	if !errors.Is(relocErr, model.ErrArchiveRelocated) || !strings.Contains(relocErr.Error(), "new-pc") {
		t.Fatalf("ToError mismatch: %v", relocErr)
	}

	// Unambiguous prefix match & wildcard agent
	subStub, err := CheckRelocatedSession([]string{arch}, "auto", "sess-reloc-sub")
	if err != nil || subStub == nil || subStub.SessionID != "sess-reloc-sub-9" {
		t.Fatalf("prefix lookup failed: %+v err=%v", subStub, err)
	}

	// Ambiguous prefix returns nil
	ambig, err := CheckRelocatedSession([]string{arch}, "kimi", "kimi-unique-")
	if err != nil || ambig != nil {
		t.Fatalf("expected nil for ambiguous prefix, got %+v err=%v", ambig, err)
	}

	// Wrong agent returns nil
	wrongAgent, err := CheckRelocatedSession([]string{arch}, "zcode", "sess-reloc-1")
	if err != nil || wrongAgent != nil {
		t.Fatalf("expected nil for wrong agent, got %+v err=%v", wrongAgent, err)
	}
}

func TestDedupBundlesExactPrefixSupersetAndDivergedPreserved(t *testing.T) {
	tmp := t.TempDir()
	m1Dir := filepath.Join(tmp, "mount_primary")
	m2Dir := filepath.Join(tmp, "mount_cold")

	m1, err := EnsureArchiveRoot(m1Dir, &MountOptions{Label: "ssd", MountID: "ssd-1", Primary: true})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := EnsureArchiveRoot(m2Dir, &MountOptions{Label: "hdd", Removable: true, MountID: "hdd-2"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Exact duplicate across m1 (primary) and m2 (removable)
	exactSess := makeSimpleSession("claude", "dup-exact-1", 4, 1_767_139_200_000, "Exact", false, "")
	bExactM1, err := WriteBundle(m1Dir, "claude", []CanonicalSessionInput{exactSess}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	bExactM2, err := WriteBundle(m2Dir, "claude", []CanonicalSessionInput{exactSess}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bExactM1.CanonicalTreeSHA256 != bExactM2.CanonicalTreeSHA256 {
		t.Fatalf("exact duplicate SHA mismatch")
	}

	// 2. Strict-prefix snapshot (3 msgs) vs continued superset (6 msgs)
	baseMsgs := make([]model.MessageRecord, 3)
	for i := 0; i < 3; i++ {
		baseMsgs[i] = makeTestMsg("zcode", "sess-grow", i, func(m *model.MessageRecord) {
			m.Text = "shared turn " + string(rune('0'+i))
		})
	}
	contMsgs := append([]model.MessageRecord(nil), baseMsgs...)
	for i := 3; i < 6; i++ {
		contMsgs = append(contMsgs, makeTestMsg("zcode", "sess-grow", i, func(m *model.MessageRecord) {
			m.Text = "continued turn " + string(rune('0'+i))
		}))
	}
	// 3. Diverged branch (shares first 2 msgs, diverges at msg 2!)
	divMsgs := append([]model.MessageRecord(nil), baseMsgs[:2]...)
	divMsgs = append(divMsgs,
		makeTestMsg("zcode", "sess-grow", 2, func(m *model.MessageRecord) { m.Text = "DIVERGED branch turn 2" }),
		makeTestMsg("zcode", "sess-grow", 3, func(m *model.MessageRecord) { m.Text = "DIVERGED branch turn 3" }),
	)

	metaGrow := model.SessionMeta{Agent: "zcode", SessionID: "sess-grow", FirstTS: 1_767_139_200_000}
	bPrefix, err := WriteBundle(m2Dir, "zcode", []CanonicalSessionInput{{Meta: metaGrow, Messages: baseMsgs}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	bSuperset, err := WriteBundle(m1Dir, "zcode", []CanonicalSessionInput{{Meta: metaGrow, Messages: contMsgs}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	bDiverged, err := WriteBundle(m2Dir, "zcode", []CanonicalSessionInput{{Meta: metaGrow, Messages: divMsgs}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Dry run (apply=false)
	dry, err := DedupBundles([]model.ArchiveMount{m1, m2}, false)
	if err != nil {
		t.Fatalf("DedupBundles dry run failed: %v", err)
	}
	if dry.Apply || dry.ScannedBundles != 5 || len(dry.ExactDuplicates) != 1 || len(dry.PrefixSuperseded) != 1 || len(dry.DivergedGroups) != 1 || dry.RemovedCount != 0 {
		t.Fatalf("unexpected dry run result: %+v", dry)
	}
	if dry.ExactDuplicates[0].Path != bExactM2.Path || dry.ExactDuplicates[0].KeptPath != bExactM1.Path {
		t.Fatalf("unexpected exact dup decision: %+v", dry.ExactDuplicates[0])
	}
	if dry.PrefixSuperseded[0].Path != bPrefix.Path || dry.PrefixSuperseded[0].SupersededByPath != bSuperset.Path {
		t.Fatalf("unexpected prefix superseded decision: %+v", dry.PrefixSuperseded[0])
	}
	divPaths := map[string]bool{}
	for _, b := range dry.DivergedGroups[0].Bundles {
		divPaths[b.Path] = true
	}
	if !divPaths[bSuperset.Path] || !divPaths[bDiverged.Path] || len(divPaths) != 2 {
		t.Fatalf("unexpected diverged group: %+v", dry.DivergedGroups[0])
	}

	// Apply (apply=true)
	applied, err := DedupBundles([]model.ArchiveMount{m1, m2}, true)
	if err != nil {
		t.Fatalf("DedupBundles apply failed: %v", err)
	}
	if !applied.Apply || applied.RemovedCount != 2 {
		t.Fatalf("unexpected apply result: %+v", applied)
	}
	if applied.ReclaimedBytes != bExactM2.BundleBytes+bPrefix.BundleBytes {
		t.Fatalf("reclaimed=%d want %d", applied.ReclaimedBytes, bExactM2.BundleBytes+bPrefix.BundleBytes)
	}
	if _, err := os.Stat(bExactM1.Path); err != nil {
		t.Fatalf("primary exact bundle missing: %v", err)
	}
	if _, err := os.Stat(bExactM2.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("duplicate bundle should be removed")
	}
	if _, err := os.Stat(bSuperset.Path); err != nil {
		t.Fatalf("superset bundle missing: %v", err)
	}
	if _, err := os.Stat(bPrefix.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prefix bundle should be removed")
	}
	if _, err := os.Stat(bDiverged.Path); err != nil {
		t.Fatalf("diverged branch MUST survive: %v", err)
	}

	ledgerM2, err := ReadLedger(m2Dir)
	if err != nil {
		t.Fatal(err)
	}
	dedupCount := 0
	for _, ev := range ledgerM2 {
		if anyToString(ev["event"]) == "dedup_removed" {
			dedupCount++
		}
	}
	if dedupCount != 2 {
		t.Fatalf("expected 2 dedup_removed ledger events on m2, got %d", dedupCount)
	}
}
