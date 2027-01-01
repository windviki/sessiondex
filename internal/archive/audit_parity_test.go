package archive

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
)

func TestSeqOnlyLocatorFallbackInProviderAndFormat(t *testing.T) {
	ClearFrameCache()
	tmp := t.TempDir()
	root := filepath.Join(tmp, "arch")
	mount, err := EnsureArchiveRoot(root, &MountOptions{Label: "seq-test", MountID: "seq-m1"})
	if err != nil {
		t.Fatal(err)
	}

	const nMsgs = 16
	msgs := make([]model.MessageRecord, nMsgs)
	for i := 0; i < nMsgs; i++ {
		msgs[i] = makeTestMsg("claude", "seq-sess-1", i, func(m *model.MessageRecord) {
			m.Role = "assistant"
			if i%2 == 0 {
				m.Role = "user"
			}
			m.Text = fmt.Sprintf("SEQ_BODY_%02d ", i) + strings.Repeat("pad-", 4000)
			m.Reasoning = fmt.Sprintf("SEQ_THINK_%02d", i)
		})
	}
	res, err := WriteBundle(
		root, "claude",
		[]CanonicalSessionInput{{
			Meta: model.SessionMeta{
				Agent: "claude", SessionID: "seq-sess-1", Title: "Seq Fallback",
				Cwd: "/tmp/seq", FirstTS: msgs[0].TSMs, LastTS: msgs[nMsgs-1].TSMs,
			},
			Messages: msgs,
		}},
		nil,
		&WriteBundleOptions{FrameTargetKB: 32},
	)
	if err != nil {
		t.Fatal(err)
	}
	frames, err := ReadFramesIndex(res.Path, 0)
	if err != nil || len(frames) < 3 {
		t.Fatalf("expected >=3 frames, got %d err=%v", len(frames), err)
	}

	// Direct ReadCanonicalFrame + ReadContextText (both frame>=0 and frame<0 seq fallback)
	fLines, err := ReadCanonicalFrame(res.Path, 0, len(frames)-1)
	if err != nil || len(fLines) == 0 {
		t.Fatalf("ReadCanonicalFrame failed: len=%d err=%v", len(fLines), err)
	}
	ctxDirect, err := ReadContextText(res.Path, 0, 0, 0, 0, 500)
	if err != nil || !strings.Contains(ctxDirect, "SEQ_BODY_00") {
		t.Fatalf("ReadContextText direct failed: %q err=%v", ctxDirect, err)
	}
	ctxNegFrame, err := ReadContextText(res.Path, 0, -1, -1, nMsgs-1, 500)
	if err != nil || !strings.Contains(ctxNegFrame, fmt.Sprintf("SEQ_BODY_%02d", nMsgs-1)) {
		t.Fatalf("ReadContextText seq fallback failed: %q err=%v", ctxNegFrame, err)
	}

	ap := NewArchiveProvider([]model.ArchiveMount{mount})
	if len(ap.Mounts()) != 1 || ap.Mounts()[0].MountID != "seq-m1" {
		t.Fatalf("unexpected Mounts(): %+v", ap.Mounts())
	}

	// Regression test: seq-only locator (Frame=0, LineInFrame=0, Seq=last) MUST return seq=last, NOT seq=0!
	for _, targetSeq := range []int{0, 2, nMsgs / 2, nMsgs - 1} {
		seqOnlyLoc := model.Locator{
			Kind:       model.LocatorKindSDX,
			MountID:    mount.MountID,
			Relpath:    res.Relpath,
			SessionIdx: 0,
			SessionID:  "seq-sess-1",
			Seq:        targetSeq,
		}
		raw, err := ap.ReadRaw(seqOnlyLoc)
		if err != nil {
			t.Fatalf("ReadRaw(seq-only=%d) failed: %v", targetSeq, err)
		}
		if gotSeq, _ := anyToInt64(raw["seq"]); int(gotSeq) != targetSeq {
			t.Fatalf("ReadRaw(seq-only=%d) returned seq=%d!", targetSeq, gotSeq)
		}
		if !strings.Contains(anyToString(raw["text"]), fmt.Sprintf("SEQ_BODY_%02d", targetSeq)) {
			t.Fatalf("ReadRaw(seq-only=%d) text mismatch: %q", targetSeq, anyToString(raw["text"]))
		}

		ctx := ap.ReadContextText(seqOnlyLoc, 500)
		if !strings.Contains(ctx, fmt.Sprintf("SEQ_BODY_%02d", targetSeq)) {
			t.Fatalf("ReadContextText(seq-only=%d) returned wrong record: %q", targetSeq, ctx)
		}

		ctxFmt, err := ReadContextTextByLocator(res.Path, seqOnlyLoc, 500)
		if err != nil || !strings.Contains(ctxFmt, fmt.Sprintf("SEQ_BODY_%02d", targetSeq)) {
			t.Fatalf("ReadContextTextByLocator(seq-only=%d) mismatch: %q err=%v", targetSeq, ctxFmt, err)
		}
	}

	// Stale frame/line coordinates with valid Seq fall back to ReadCanonicalBySeq.
	staleLoc := model.NewSDXLocator(mount.MountID, res.Relpath, 0, "seq-sess-1", nMsgs-1, 99, 99)
	rawStale, err := ap.ReadRaw(staleLoc)
	if err != nil {
		t.Fatalf("ReadRaw(stale frame) failed: %v", err)
	}
	if gotSeq, _ := anyToInt64(rawStale["seq"]); int(gotSeq) != nMsgs-1 {
		t.Fatalf("ReadRaw(stale frame) returned seq=%d want %d", gotSeq, nMsgs-1)
	}

	// Out-of-range seq-only MUST fail rather than silently returning seq=0!
	oobLoc := model.Locator{
		Kind:       model.LocatorKindSDX,
		MountID:    mount.MountID,
		Relpath:    res.Relpath,
		SessionIdx: 0,
		SessionID:  "seq-sess-1",
		Seq:        999,
	}
	if got, err := ap.ReadRaw(oobLoc); err == nil {
		t.Fatalf("expected error for out-of-range seq=999, got %+v", got)
	}
	if _, err := ReadContextTextByLocator(res.Path, oobLoc, 500); err == nil {
		t.Fatalf("expected error from ReadContextTextByLocator for out-of-range seq=999")
	}

	// BoolPtr helper coverage
	if bp := BoolPtr(true); bp == nil || !*bp {
		t.Fatalf("BoolPtr(true) failed")
	}
}

func TestVerifyBundleRejectsMissingRequiredFieldsAndTamperedRaw(t *testing.T) {
	tmp := t.TempDir()

	// 1. Empty session + 0-byte raw file: stripping required msg_count, canonical_raw_bytes, or raw size MUST fail deep verification!
	emptyRes, err := WriteBundle(
		filepath.Join(tmp, "arch_empty"),
		"claude",
		[]CanonicalSessionInput{{
			Meta:     model.SessionMeta{Agent: "claude", SessionID: "empty-req-1", Title: "Empty"},
			Messages: nil,
		}},
		[]RawEntry{{Relpath: "empty.txt", Data: []byte{}, Category: "sidecar"}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := VerifyBundle(emptyRes.Path, true); err != nil || !v.OK {
		t.Fatalf("baseline empty bundle VerifyBundle failed: %+v err=%v", v, err)
	}

	// Strip msg_count from sessions[0]
	noMsgCount := filepath.Join(tmp, "no_msg_count.sdx")
	repackZipWithOverride(t, emptyRes.Path, noMsgCount, func(name string, data []byte, man map[string]any) ([]byte, bool) {
		if name == "manifest.json" {
			sess := man["sessions"].([]any)[0].(map[string]any)
			delete(sess, "msg_count")
			b, _ := marshalCanonicalJSON(man, true)
			return b, true
		}
		return data, true
	})
	if _, err := VerifyBundle(noMsgCount, true); !errors.Is(err, model.ErrArchiveVerification) {
		t.Fatalf("expected ErrArchiveVerification when msg_count missing, got %v", err)
	}

	// Strip canonical_raw_bytes from sessions[0]
	noCanonBytes := filepath.Join(tmp, "no_canon_bytes.sdx")
	repackZipWithOverride(t, emptyRes.Path, noCanonBytes, func(name string, data []byte, man map[string]any) ([]byte, bool) {
		if name == "manifest.json" {
			sess := man["sessions"].([]any)[0].(map[string]any)
			delete(sess, "canonical_raw_bytes")
			b, _ := marshalCanonicalJSON(man, true)
			return b, true
		}
		return data, true
	})
	if _, err := VerifyBundle(noCanonBytes, true); !errors.Is(err, model.ErrArchiveVerification) {
		t.Fatalf("expected ErrArchiveVerification when canonical_raw_bytes missing, got %v", err)
	}

	// Strip size from raw/manifest.json entry (recomputing manifest member SHA so shallow passes)
	noRawSize := filepath.Join(tmp, "no_raw_size.sdx")
	repackZipWithOverride(t, emptyRes.Path, noRawSize, func(name string, data []byte, man map[string]any) ([]byte, bool) {
		if name == "raw/manifest.json" {
			rmMap, _ := decodeJSONObjectUseNumber(data)
			ent := rmMap["entries"].([]any)[0].(map[string]any)
			delete(ent, "size")
			newRM, _ := marshalCanonicalJSON(rmMap, true)
			members := man["members"].(map[string]any)
			members[name] = map[string]any{
				"sha256": sha256Bytes(newRM),
				"bytes":  len(newRM),
			}
			return newRM, true
		}
		return data, true
	})
	if _, err := VerifyBundle(noRawSize, true); !errors.Is(err, model.ErrArchiveVerification) {
		t.Fatalf("expected ErrArchiveVerification when raw entry size missing, got %v", err)
	}

	// 2. Tampered native_db & media + ReadRawMemberEntry across all raw layers!
	fakePNG := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0xAB}, 128)...)
	fakeDB := append([]byte("SQLite format 3\x00"), bytes.Repeat([]byte{0xCD}, 128)...)
	richRes, err := WriteBundle(
		filepath.Join(tmp, "arch_rich"),
		"claude",
		[]CanonicalSessionInput{makeSimpleSession("claude", "rich-raw-1", 2, 0, "Rich", false, "")},
		[]RawEntry{
			{Relpath: "conv.jsonl", Data: []byte(`{"k":"v1"}` + "\n" + `{"k":"v2"}` + "\n"), Category: "transcript"},
			{Relpath: "note.txt", Data: []byte("plain sidecar text"), Category: "sidecar"},
			{Relpath: "state.db", Data: fakeDB, Category: "native_db"},
			{Relpath: "img.png", Data: fakePNG, Category: "media"},
		},
		&WriteBundleOptions{IncludeNativeDB: true},
	)
	if err != nil {
		t.Fatal(err)
	}

	// ReadRawMemberEntry across tar listing, sidecar text, manifest.json, native_db bytes, and media bytes
	tarList, err := ReadRawMemberEntry(richRes.Path, "raw/sidecars.tar.zst", "", 0)
	if err != nil || len(tarList.([]string)) != 1 || tarList.([]string)[0] != "note.txt" {
		t.Fatalf("ReadRawMemberEntry tar listing failed: %#v err=%v", tarList, err)
	}
	sideVal, err := ReadRawMemberEntry(richRes.Path, "raw/sidecars.tar.zst", "note.txt", 0)
	if err != nil || anyToString(sideVal) != "plain sidecar text" {
		t.Fatalf("ReadRawMemberEntry sidecar failed: %#v err=%v", sideVal, err)
	}
	manVal, err := ReadRawMemberEntry(richRes.Path, "manifest.json", "", 0)
	if err != nil || manVal == nil {
		t.Fatalf("ReadRawMemberEntry manifest.json failed: %#v err=%v", manVal, err)
	}
	rm, err := ReadRawManifest(richRes.Path)
	if err != nil {
		t.Fatal(err)
	}
	var dbMember, mediaMember string
	for _, e := range rm.Entries {
		if e.Relpath == "state.db" {
			dbMember = e.StoredMember
		}
		if e.Relpath == "img.png" {
			mediaMember = e.StoredMember
		}
	}
	dbVal, err := ReadRawMemberEntry(richRes.Path, dbMember, "", 0)
	if err != nil || !bytes.Equal(dbVal.([]byte), fakeDB) {
		t.Fatalf("ReadRawMemberEntry native_db failed: err=%v", err)
	}
	mediaVal, err := ReadRawMemberEntry(richRes.Path, mediaMember, "", 0)
	if err != nil || !bytes.Equal(mediaVal.([]byte), fakePNG) {
		t.Fatalf("ReadRawMemberEntry media failed: err=%v", err)
	}

	// Corrupt media member bytes (updating ZIP member SHA so shallow passes, deep catches raw/manifest mismatch!)
	badMedia := filepath.Join(tmp, "bad_media.sdx")
	repackZipWithOverride(t, richRes.Path, badMedia, func(name string, data []byte, man map[string]any) ([]byte, bool) {
		if name == mediaMember {
			corrupt := append([]byte(nil), data...)
			corrupt[len(corrupt)-1] ^= 0xFF
			members := man["members"].(map[string]any)
			members[name] = map[string]any{
				"sha256": sha256Bytes(corrupt),
				"bytes":  len(corrupt),
			}
			return corrupt, true
		}
		return data, true
	})
	if v, err := VerifyBundle(badMedia, false); err != nil || !v.OK {
		t.Fatalf("expected shallow VerifyBundle to pass on re-hashed media member, got err=%v", err)
	}
	if _, err := VerifyBundle(badMedia, true); !errors.Is(err, model.ErrArchiveVerification) {
		t.Fatalf("expected deep VerifyBundle to reject media SHA mismatch, got %v", err)
	}
}

func TestCheckRelocatedSessionDeterministicTieBreakAndDedupTieBreakers(t *testing.T) {
	tmp := t.TempDir()
	arch := filepath.Join(tmp, "tie_arch")
	if _, err := EnsureArchiveRoot(arch, &MountOptions{Label: "tie"}); err != nil {
		t.Fatal(err)
	}
	const sameTS int64 = 1_760_000_000_000
	if err := RecordRelocationStub(arch, RelocationStub{
		MovedAt: sameTS, Agent: "zcode", SessionIDs: []string{"shared-id"}, DestLabel: "host-z", MountID: "mz",
	}); err != nil {
		t.Fatal(err)
	}
	if err := RecordRelocationStub(arch, RelocationStub{
		MovedAt: sameTS, Agent: "claude", SessionIDs: []string{"shared-id"}, DestLabel: "host-c", MountID: "mc",
	}); err != nil {
		t.Fatal(err)
	}

	// Deterministic across repeated calls: "claude" < "zcode" when movedAt ties.
	for i := 0; i < 30; i++ {
		stub, err := CheckRelocatedSession([]string{arch}, "*", "shared-id")
		if err != nil || stub == nil {
			t.Fatalf("iter %d: CheckRelocatedSession failed: %+v err=%v", i, stub, err)
		}
		if stub.Agent != "claude" || stub.DestLabel != "host-c" {
			t.Fatalf("iter %d: non-deterministic tie-break got agent=%s label=%s, want claude/host-c", i, stub.Agent, stub.DestLabel)
		}
	}

	// Test DedupBundles tie-breaker between two non-primary removable mounts:
	// lower MountID ("rem-a" < "rem-b") wins cleanly, matching Python _winner_rank.
	mA := filepath.Join(tmp, "rem_a")
	mB := filepath.Join(tmp, "rem_b")
	mountA, err := EnsureArchiveRoot(mA, &MountOptions{Label: "RemA", Removable: true, MountID: "rem-a"})
	if err != nil {
		t.Fatal(err)
	}
	mountB, err := EnsureArchiveRoot(mB, &MountOptions{Label: "RemB", Removable: true, MountID: "rem-b"})
	if err != nil {
		t.Fatal(err)
	}
	s := makeSimpleSession("kimi", "tie-dup-1", 3, 1_767_139_200_000, "Tie", false, "")
	bA, err := WriteBundle(mA, "kimi", []CanonicalSessionInput{s}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	bB, err := WriteBundle(mB, "kimi", []CanonicalSessionInput{s}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	dedupRes, err := DedupBundles([]model.ArchiveMount{mountA, mountB}, false)
	if err != nil || len(dedupRes.ExactDuplicates) != 1 {
		t.Fatalf("DedupBundles tie-breaker unexpected: %+v err=%v", dedupRes, err)
	}
	if dedupRes.ExactDuplicates[0].KeptPath != bA.Path || dedupRes.ExactDuplicates[0].Path != bB.Path {
		t.Fatalf("expected mount rem-a (%s) to win over rem-b (%s), got %+v", bA.Path, bB.Path, dedupRes.ExactDuplicates[0])
	}

	// Exhaustive compareWinnerRank coverage across all 6 precedence keys.
	base := ScannedBundleInfo{
		Mount:       model.ArchiveMount{MountID: "m1", Primary: false, Removable: false},
		ArchivedAt:  1000,
		BundleBytes: 500,
		Relpath:     "a.sdx",
	}
	prim := base
	prim.Mount.Primary = true
	if compareWinnerRank(prim, base) >= 0 || compareWinnerRank(base, prim) <= 0 {
		t.Fatal("primary mount must outrank non-primary")
	}
	rem := base
	rem.Mount.Removable = true
	if compareWinnerRank(base, rem) >= 0 || compareWinnerRank(rem, base) <= 0 {
		t.Fatal("non-removable mount must outrank removable")
	}
	m2 := base
	m2.Mount.MountID = "m2"
	if compareWinnerRank(base, m2) >= 0 || compareWinnerRank(m2, base) <= 0 {
		t.Fatal("lower MountID must win")
	}
	newer := base
	newer.ArchivedAt = 2000
	if compareWinnerRank(newer, base) >= 0 || compareWinnerRank(base, newer) <= 0 {
		t.Fatal("newer ArchivedAt must win")
	}
	larger := base
	larger.BundleBytes = 900
	if compareWinnerRank(larger, base) >= 0 || compareWinnerRank(base, larger) <= 0 {
		t.Fatal("larger BundleBytes must win")
	}
	relB := base
	relB.Relpath = "b.sdx"
	if compareWinnerRank(base, relB) >= 0 || compareWinnerRank(relB, base) <= 0 || compareWinnerRank(base, base) != 0 {
		t.Fatal("lexicographically lower Relpath must win")
	}
}

func TestReceiveBatchCollisionGuardRescanFnAndPurgeCloudMinimalReceipt(t *testing.T) {
	tmp := t.TempDir()
	cloudRoot := filepath.Join(tmp, "cloud")
	pcRoot := filepath.Join(tmp, "pc")
	if _, err := EnsureArchiveRoot(cloudRoot, &MountOptions{Label: "cloud", MountID: "cloud-c1"}); err != nil {
		t.Fatal(err)
	}

	// Write a 2-message bundle on cloud for "sess-collide".
	bCloud, err := WriteBundle(
		cloudRoot, "claude",
		[]CanonicalSessionInput{makeSimpleSession("claude", "sess-collide", 2, 1_700_000_000_000, "Cloud Copy", false, "")},
		nil,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	packed, err := PackTransferManifest(cloudRoot, PackTransferOptions{DestLabel: "PC"})
	if err != nil {
		t.Fatal(err)
	}

	// Seed PC index with a FRESHER LIVE session (5 messages, newer LastTS)!
	pcCfg := &config.Config{IndexPath: filepath.Join(tmp, "pc.sqlite"), ArchiveDir: pcRoot}
	pcIdx, err := index.Open(pcCfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer pcIdx.Close()
	liveRowID, err := pcIdx.UpsertSession(model.SessionMeta{
		Agent: "claude", SessionID: "sess-collide", Title: "Fresher Live",
		Storage: "live", FilePath: "/live/sess-collide.jsonl",
		FirstTS: 1_700_000_000_000, LastTS: 1_760_000_000_000,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		_, _ = pcIdx.UpsertMessage(makeTestMsg("claude", "sess-collide", i, func(m *model.MessageRecord) {
			m.TSMs = 1_760_000_000_000 + int64(i)*1000
			m.Text = fmt.Sprintf("live fresh msg %d", i)
			m.Locator = model.NewJSONLLocator("/live/sess-collide.jsonl", i+1)
		}), liveRowID)
	}
	_ = pcIdx.RefreshSessionStats(liveRowID)

	// ReceiveBatch installs the .sdx file on disk, MUST NOT clobber the fresher live session in index!
	recvRes, err := ReceiveBatch(pcIdx, pcCfg, packed.ManifestPath, cloudRoot, nil)
	if err != nil || !recvRes.AllVerified || recvRes.VerifiedCount != 1 {
		t.Fatalf("ReceiveBatch failed: %+v err=%v", recvRes, err)
	}
	if recvRes.IndexedSessions != 0 {
		t.Fatalf("expected IndexedSessions=0 because live session is fresher, got %d", recvRes.IndexedSessions)
	}
	afterSess, err := pcIdx.GetSession("claude", "sess-collide")
	if err != nil || afterSess == nil || afterSess.Storage != "live" || afterSess.MsgCount != 5 {
		t.Fatalf("fresher live session was clobbered by ReceiveBatch! got %+v err=%v", afterSess, err)
	}

	// Test ReceiveBatch with custom RescanFn
	rescanCalled := false
	recvRescan, err := ReceiveBatch(pcIdx, pcCfg, packed.ManifestPath, cloudRoot, &ReceiveBatchOptions{
		RescanFn: func() error {
			rescanCalled = true
			return nil
		},
	})
	if err != nil || !recvRescan.AllVerified || !rescanCalled {
		t.Fatalf("ReceiveBatch with RescanFn failed: rescanCalled=%v res=%+v err=%v", rescanCalled, recvRescan, err)
	}

	// Test PurgeCloud with a MINIMAL signed receipt that omits `agent`, `root_session_id`, and `session_ids`!
	cloudCfg := &config.Config{IndexPath: filepath.Join(tmp, "cloud.sqlite"), ArchiveDir: cloudRoot}
	cloudIdx, err := index.Open(cloudCfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cloudIdx.Close()
	uri, _ := MakeSDXURI("cloud-c1", bCloud.Relpath)
	srow, _ := cloudIdx.UpsertSession(model.SessionMeta{
		Agent: "claude", SessionID: "sess-collide", Storage: "archive",
		ArchiveMount: "cloud-c1", ArchiveRelpath: bCloud.Relpath, FilePath: uri,
	}, true)
	_, _ = cloudIdx.UpsertMessage(makeTestMsg("claude", "sess-collide", 0, func(m *model.MessageRecord) {
		m.Locator = model.NewSDXLocator("cloud-c1", bCloud.Relpath, 0, "sess-collide", 0, 0, 0)
	}), srow)

	// Craft a valid minimal receipt with empty agent/session_ids (re-signing receipt_sha256)
	rawRec, err := os.ReadFile(recvRes.ReceiptPath)
	if err != nil {
		t.Fatal(err)
	}
	var recObj TransferReceipt
	if err := json.Unmarshal(rawRec, &recObj); err != nil {
		t.Fatal(err)
	}
	recObj.Bundles[0].Agent = ""
	recObj.Bundles[0].RootSessionID = ""
	recObj.Bundles[0].SessionIDs = nil
	recObj.ReceiptSHA256 = ""
	recBytes, _ := marshalCanonicalJSON(recObj, false)
	recMap, _ := decodeJSONObjectUseNumber(recBytes)
	recObj.ReceiptSHA256, _ = canonicalDigestObject(recMap, "receipt_sha256")
	minReceiptPath := filepath.Join(tmp, "minimal.receipt.json")
	if err := writeJSONAtomic(minReceiptPath, recObj); err != nil {
		t.Fatal(err)
	}

	purgeRes, err := PurgeCloud(cloudIdx, cloudCfg, minReceiptPath, &PurgeCloudOptions{
		ArchiveRoot:  cloudRoot,
		CompactIndex: true,
	})
	if err != nil {
		t.Fatalf("PurgeCloud with minimal receipt failed: %v", err)
	}
	if purgeRes.PurgedCount != 1 || purgeRes.IndexSessionsDeleted != 1 || !purgeRes.IndexCompacted {
		t.Fatalf("PurgeCloud minimal receipt did not clean index: %+v", purgeRes)
	}
	if s, _ := cloudIdx.GetSession("claude", "sess-collide"); s != nil {
		t.Fatalf("expected cloud index row deleted even with minimal receipt, got %+v", s)
	}
}
