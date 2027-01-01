package archive

import (
	"archive/tar"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windviki/sessiondex/internal/model"
)

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func TestFullTransferSplitTarInstallPurgeAndRelocatedStub(t *testing.T) {
	tmp := t.TempDir()
	cloudRoot := filepath.Join(tmp, "cloud_archive")
	pcRoot := filepath.Join(tmp, "pc_archive")
	exportDir := filepath.Join(tmp, "export_chunks")

	if _, err := EnsureArchiveRoot(cloudRoot, &MountOptions{Label: "cloud-dev", MountID: "cloud-01"}); err != nil {
		t.Fatal(err)
	}

	// Create 3 bundles (~35 KiB media each) so small splitGB creates >=2 .tar chunks.
	b1, err := WriteBundle(
		cloudRoot, "claude",
		[]CanonicalSessionInput{
			makeSimpleSession("claude", "cloud-sess-aaa111", 4, 0, "", false, ""),
			makeSimpleSession("claude", "cloud-sub-aaa222", 2, 0, "", true, "cloud-sess-aaa111"),
		},
		[]RawEntry{{Relpath: "blob1.bin", Data: randomBytes(35_000), Category: "media"}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := WriteBundle(
		cloudRoot, "kimi",
		[]CanonicalSessionInput{makeSimpleSession("kimi", "cloud-sess-bbb111", 4, 0, "", false, "")},
		[]RawEntry{{Relpath: "blob2.bin", Data: randomBytes(35_000), Category: "media"}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	b3, err := WriteBundle(
		cloudRoot, "kimi",
		[]CanonicalSessionInput{makeSimpleSession("kimi", "cloud-sess-bbb999", 4, 0, "", false, "")},
		[]RawEntry{{Relpath: "blob3.bin", Data: randomBytes(35_000), Category: "media"}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. PackTransferManifest with agent filter
	claudeOnlyPath := filepath.Join(tmp, "claude_only.manifest.json")
	claudeOnly, err := PackTransferManifest(cloudRoot, PackTransferOptions{
		DestLabel: "local-pc",
		OutPath:   claudeOnlyPath,
		Agents:    []string{"claude"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if claudeOnly.BundleCount != 1 || claudeOnly.Schema != TransferManifestSchema {
		t.Fatalf("unexpected claude-only manifest: %+v", claudeOnly)
	}

	packed, err := PackTransferManifest(cloudRoot, PackTransferOptions{DestLabel: "local-pc"})
	if err != nil {
		t.Fatal(err)
	}
	if packed.BundleCount != 3 {
		t.Fatalf("BundleCount=%d want 3", packed.BundleCount)
	}
	if _, err := os.Stat(packed.ManifestPath); err != nil {
		t.Fatalf("manifest file not written: %v", err)
	}

	// 2. ExportBatchTarChunks with ~60 KiB split threshold -> >= 2 .tar chunks
	splitGB := 60_000.0 / float64(int64(1)<<30)
	exported, err := ExportBatchTarChunks(cloudRoot, packed.ManifestPath, exportDir, splitGB)
	if err != nil {
		t.Fatalf("ExportBatchTarChunks failed: %v", err)
	}
	if exported.BundleCount != 3 || exported.ChunkCount < 2 {
		t.Fatalf("unexpected export result: bundles=%d chunks=%d", exported.BundleCount, exported.ChunkCount)
	}
	// Verify manifest.json is embedded inside part001.tar
	hasManInPart1 := false
	func() {
		f, err := os.Open(exported.Chunks[0].Path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		tr := tar.NewReader(f)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if hdr.Name == "manifest.json" {
				hasManInPart1 = true
			}
		}
	}()
	if !hasManInPart1 {
		t.Fatalf("manifest.json missing from part001.tar")
	}

	// 3. VerifyAndInstallBatch from .tar chunks directory
	receiptPath := filepath.Join(tmp, "batch.receipt.json")
	receipt, err := VerifyAndInstallBatch(pcRoot, packed.ManifestPath, exportDir, &InstallBatchOptions{
		ReceiptOut:   receiptPath,
		VerifierHost: "local-workstation",
	})
	if err != nil {
		t.Fatalf("VerifyAndInstallBatch failed: %v", err)
	}
	if receipt.Schema != TransferReceiptSchema || !receipt.AllVerified || receipt.VerifiedCount != 3 || receipt.FailedCount != 0 {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}
	for _, rel := range []string{b1.Relpath, b2.Relpath, b3.Relpath} {
		dest := filepath.Join(pcRoot, filepath.FromSlash(rel))
		if v, err := VerifyBundle(dest, true); err != nil || !v.OK {
			t.Fatalf("installed bundle %s failed VerifyBundle: %v", rel, err)
		}
	}

	// 4. Re-running VerifyAndInstallBatch from direct .sdx dir deduplicates cleanly
	receipt2, err := VerifyAndInstallBatch(pcRoot, packed.ManifestPath, cloudRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !receipt2.AllVerified {
		t.Fatalf("expected all verified on re-run")
	}
	for _, rb := range receipt2.Bundles {
		if !rb.Deduplicated {
			t.Fatalf("expected Deduplicated=true on re-run for %s", rb.Relpath)
		}
	}

	// 5. Tampered receipt MUST be rejected by VerifyReceiptForPurge with ZERO deletions
	tamperedReceiptPath := filepath.Join(tmp, "tampered.receipt.json")
	rawRec, _ := os.ReadFile(receiptPath)
	recMap, _ := decodeJSONObjectUseNumber(rawRec)
	recMap["dest_label"] = "evil-host"
	tamperedBytes, _ := marshalCanonicalJSON(recMap, true)
	_ = os.WriteFile(tamperedReceiptPath, tamperedBytes, 0o644)

	if _, err := VerifyReceiptForPurge(cloudRoot, tamperedReceiptPath, &PurgeOptions{ManifestPath: packed.ManifestPath}); !errors.Is(err, model.ErrArchiveVerification) {
		t.Fatalf("expected ErrArchiveVerification for tampered receipt, got %v", err)
	}
	for _, p := range []string{b1.Path, b2.Path, b3.Path} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("bundle deleted despite tampered receipt: %s", p)
		}
	}

	// Mismatched manifest_path rejected
	if _, err := VerifyReceiptForPurge(cloudRoot, receiptPath, &PurgeOptions{ManifestPath: claudeOnlyPath}); !errors.Is(err, model.ErrArchiveVerification) {
		t.Fatalf("expected ErrArchiveVerification for mismatched manifest, got %v", err)
	}

	// 6. DryRun=true reports reclaimed bytes without deleting or appending ledger
	dry, err := VerifyReceiptForPurge(cloudRoot, receiptPath, &PurgeOptions{ManifestPath: packed.ManifestPath, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	wantBytes := b1.BundleBytes + b2.BundleBytes + b3.BundleBytes
	if !dry.DryRun || dry.PurgedCount != 3 || dry.ReclaimedBytes != wantBytes || dry.CompactIndexRecommended {
		t.Fatalf("unexpected dry purge result: %+v", dry)
	}
	if evs, _ := ReadLedger(cloudRoot); len(evs) != 0 {
		t.Fatalf("dry run must not write ledger events, got %d", len(evs))
	}

	// 7. Real purge unlinks verified bundles & writes moved_off_host stubs
	purged, err := VerifyReceiptForPurge(cloudRoot, receiptPath, &PurgeOptions{ManifestPath: packed.ManifestPath, DryRun: false})
	if err != nil {
		t.Fatal(err)
	}
	if purged.PurgedCount != 3 || purged.ReclaimedBytes != wantBytes || !purged.CompactIndexRecommended {
		t.Fatalf("unexpected purge result: %+v", purged)
	}
	for _, p := range []string{b1.Path, b2.Path, b3.Path} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("purged bundle still exists: %s", p)
		}
	}
	gotSIDs := map[string]bool{}
	for _, s := range purged.PurgedSessionIDs {
		gotSIDs[s] = true
	}
	for _, want := range []string{"cloud-sess-aaa111", "cloud-sub-aaa222", "cloud-sess-bbb111", "cloud-sess-bbb999"} {
		if !gotSIDs[want] {
			t.Fatalf("missing purged session id %q in %v", want, purged.PurgedSessionIDs)
		}
	}

	// 8. CheckRelocatedSession finds exact root, exact subagent, unambiguous prefix; rejects ambiguous
	stubRoot, err := CheckRelocatedSession([]string{cloudRoot}, "claude", "cloud-sess-aaa111")
	if err != nil || stubRoot == nil || stubRoot.DestLabel != "local-pc" || stubRoot.Agent != "claude" {
		t.Fatalf("root relocation lookup failed: %+v err=%v", stubRoot, err)
	}
	stubSub, err := CheckRelocatedSession([]string{cloudRoot}, "", "cloud-sub-aaa222")
	if err != nil || stubSub == nil || stubSub.DestLabel != "local-pc" {
		t.Fatalf("subagent relocation lookup failed: %+v err=%v", stubSub, err)
	}
	stubPref, err := CheckRelocatedSession([]string{cloudRoot}, "kimi", "cloud-sess-bbb9")
	if err != nil || stubPref == nil || stubPref.SessionID != "cloud-sess-bbb999" {
		t.Fatalf("prefix relocation lookup failed: %+v err=%v", stubPref, err)
	}
	if ambig, err := CheckRelocatedSession([]string{cloudRoot}, "kimi", "cloud-sess-bbb"); err != nil || ambig != nil {
		t.Fatalf("expected nil for ambiguous prefix, got %+v err=%v", ambig, err)
	}
	if wrong, err := CheckRelocatedSession([]string{cloudRoot}, "zcode", "cloud-sess-aaa111"); err != nil || wrong != nil {
		t.Fatalf("expected nil for wrong agent, got %+v err=%v", wrong, err)
	}
	relocErr := stubRoot.ToError()
	if relocErr.DestLabel != "local-pc" || !strings.Contains(relocErr.Error(), "local-pc") {
		t.Fatalf("unexpected ArchiveRelocatedError: %v", relocErr)
	}

	// 9. PackTransferManifest IncludeAlreadyTransferred flag
	xferArch := filepath.Join(tmp, "xfer_flag")
	_, _ = EnsureArchiveRoot(xferArch, &MountOptions{Label: "cloud"})
	bx, err := WriteBundle(xferArch, "claude", []CanonicalSessionInput{makeSimpleSession("claude", "xfer-1", 2, 0, "", false, "")}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = AppendLedger(xferArch, map[string]any{
		"event":         "transferred",
		"dest_label":    "pc-a",
		"relpath":       bx.Relpath,
		"bundle_sha256": bx.BundleSHA256,
	})
	pSkip, err := PackTransferManifest(xferArch, PackTransferOptions{DestLabel: "pc-a", IncludeAlreadyTransferred: false})
	if err != nil || pSkip.BundleCount != 0 {
		t.Fatalf("expected 0 bundles when skipping already transferred, got %+v err=%v", pSkip, err)
	}
	pInc, err := PackTransferManifest(xferArch, PackTransferOptions{DestLabel: "pc-a", IncludeAlreadyTransferred: true})
	if err != nil || pInc.BundleCount != 1 {
		t.Fatalf("expected 1 bundle when including already transferred, got %+v err=%v", pInc, err)
	}
}

func TestInstallBatchMismatchAndLocalTamperGuard(t *testing.T) {
	tmp := t.TempDir()
	cloudRoot := filepath.Join(tmp, "cloud")
	pcRoot := filepath.Join(tmp, "pc")
	stagingCopy := filepath.Join(tmp, "transfer_dir")

	if _, err := EnsureArchiveRoot(cloudRoot, &MountOptions{Label: "cloud"}); err != nil {
		t.Fatal(err)
	}
	bOK, err := WriteBundle(cloudRoot, "claude", []CanonicalSessionInput{makeSimpleSession("claude", "ok-1", 2, 0, "", false, "")}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	bBad, err := WriteBundle(cloudRoot, "claude", []CanonicalSessionInput{makeSimpleSession("claude", "bad-2", 2, 0, "", false, "")}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	packed, err := PackTransferManifest(cloudRoot, PackTransferOptions{DestLabel: "pc"})
	if err != nil {
		t.Fatal(err)
	}

	// Copy bOK intact, corrupt bBad in transit
	okBytes, _ := os.ReadFile(bOK.Path)
	badBytes, _ := os.ReadFile(bBad.Path)
	badBytes[len(badBytes)-1] ^= 0xAA

	dstOK := filepath.Join(stagingCopy, filepath.FromSlash(bOK.Relpath))
	dstBad := filepath.Join(stagingCopy, filepath.FromSlash(bBad.Relpath))
	_ = os.MkdirAll(filepath.Dir(dstOK), 0o755)
	_ = os.MkdirAll(filepath.Dir(dstBad), 0o755)
	_ = os.WriteFile(dstOK, okBytes, 0o644)
	_ = os.WriteFile(dstBad, badBytes, 0o644)

	receipt, err := VerifyAndInstallBatch(pcRoot, packed.ManifestPath, stagingCopy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.AllVerified || receipt.VerifiedCount != 1 || receipt.FailedCount != 1 {
		t.Fatalf("unexpected partial receipt: %+v", receipt)
	}
	byRel := make(map[string]ReceiptBundleEntry)
	for _, b := range receipt.Bundles {
		byRel[b.Relpath] = b
	}
	if byRel[bOK.Relpath].Status != "verified" || byRel[bBad.Relpath].Status != "mismatch" {
		t.Fatalf("unexpected bundle statuses: %+v", byRel)
	}
	if _, err := os.Stat(filepath.Join(pcRoot, filepath.FromSlash(bOK.Relpath))); err != nil {
		t.Fatalf("verified bundle should be installed on pc")
	}
	if _, err := os.Stat(filepath.Join(pcRoot, filepath.FromSlash(bBad.Relpath))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mismatched bundle must not be installed on pc")
	}

	// Modifying local cloud file after receipt MUST abort purge with ZERO deletions!
	_ = os.WriteFile(bOK.Path, append(append([]byte(nil), okBytes...), []byte("tamper")...), 0o644)
	if _, err := VerifyReceiptForPurge(cloudRoot, receipt.ReceiptPath, nil); !errors.Is(err, model.ErrArchiveVerification) {
		t.Fatalf("expected ErrArchiveVerification on local tamper, got %v", err)
	}
	if _, err := os.Stat(bOK.Path); err != nil {
		t.Fatalf("bOK should survive failed purge")
	}

	// Restore original bOK bytes -> purge deletes ONLY verified bOK, preserves unverified bBad!
	_ = os.WriteFile(bOK.Path, okBytes, 0o644)
	res, err := VerifyReceiptForPurge(cloudRoot, receipt.ReceiptPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.PurgedCount != 1 || len(res.PurgedBundles) != 1 || res.PurgedBundles[0] != bOK.Relpath {
		t.Fatalf("unexpected purge result: %+v", res)
	}
	if len(res.SkippedUnverified) != 1 || res.SkippedUnverified[0] != bBad.Relpath {
		t.Fatalf("unexpected skipped list: %+v", res.SkippedUnverified)
	}
	if _, err := os.Stat(bOK.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bOK should be deleted")
	}
	if _, err := os.Stat(bBad.Path); err != nil {
		t.Fatalf("unverified bBad MUST survive")
	}
}

func TestVerifyAndInstallBatchRejectsMaliciousTransferTar(t *testing.T) {
	tmp := t.TempDir()
	cloudRoot := filepath.Join(tmp, "cloud")
	pcRoot := filepath.Join(tmp, "pc")
	if _, err := EnsureArchiveRoot(cloudRoot, &MountOptions{Label: "cloud"}); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteBundle(cloudRoot, "claude", []CanonicalSessionInput{makeSimpleSession("claude", "ok-tar", 2, 0, "", false, "")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	packed, err := PackTransferManifest(cloudRoot, PackTransferOptions{DestLabel: "pc"})
	if err != nil {
		t.Fatal(err)
	}

	// Build a transfer tar containing a symlink entry
	evilTar := filepath.Join(tmp, "evil.tar")
	func() {
		f, _ := os.Create(evilTar)
		defer f.Close()
		tw := tar.NewWriter(f)
		_ = tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeSymlink,
			Name:     "claude/evil.sdx",
			Linkname: "/etc/passwd",
			Format:   tar.FormatPAX,
		})
		_ = tw.Close()
	}()
	if _, err := VerifyAndInstallBatch(pcRoot, packed.ManifestPath, evilTar, nil); !errors.Is(err, model.ErrArchiveCorrupt) {
		t.Fatalf("expected ErrArchiveCorrupt for symlink in transfer tar, got %v", err)
	}
}
