package archive

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/windviki/sessiondex/internal/model"
)

func float64Ptr(v float64) *float64 { return &v }
func strPtr(v string) *string       { return &v }

func makeTestMsg(agent, sessionID string, seq int, opts ...func(*model.MessageRecord)) model.MessageRecord {
	m := model.MessageRecord{
		Agent:     agent,
		SessionID: sessionID,
		TSMs:      1_767_139_200_000 + int64(seq)*1000,
		Role:      "assistant",
		Text:      fmt.Sprintf("message-%d", seq),
		Model:     "claude-opus-4-6",
		Cwd:       "/home/coder/project",
		Tools:     []model.ToolCall{},
	}
	for _, fn := range opts {
		fn(&m)
	}
	return m
}

func makeSimpleSession(agent, sessionID string, nMsgs int, firstTS int64, title string, subagent bool, parentID string) CanonicalSessionInput {
	if firstTS <= 0 {
		firstTS = 1_767_139_200_000
	}
	if title == "" {
		title = "Test Session"
	}
	msgs := make([]model.MessageRecord, nMsgs)
	for i := 0; i < nMsgs; i++ {
		role := "user"
		reasoning := ""
		var usage *model.UsageStats
		if i%2 == 1 {
			role = "assistant"
			reasoning = fmt.Sprintf("thinking step %d", i)
			usage = &model.UsageStats{
				InputTokens:      1000 + i*10,
				FreshInputTokens: 200,
				CacheReadTokens:  800 + i*10,
				OutputTokens:     150,
				ReasoningTokens:  30,
				CostUSD:          float64Ptr(0.0042),
			}
		}
		msgs[i] = model.MessageRecord{
			Agent:     agent,
			SessionID: sessionID,
			TSMs:      firstTS + int64(i)*1000,
			Role:      role,
			Text:      fmt.Sprintf("turn %d body for %s", i, sessionID),
			Reasoning: reasoning,
			Cwd:       "/home/coder/project",
			Model:     "claude-opus-4-6",
			Subagent:  subagent,
			Usage:     usage,
		}
	}
	lastTS := firstTS
	if nMsgs > 1 {
		lastTS = firstTS + int64(nMsgs-1)*1000
	}
	return CanonicalSessionInput{
		Meta: model.SessionMeta{
			Agent:           agent,
			SessionID:       sessionID,
			Title:           title,
			Cwd:             "/home/coder/project",
			FirstTS:         firstTS,
			LastTS:          lastTS,
			Subagent:        subagent,
			ParentSessionID: parentID,
		},
		Messages: msgs,
	}
}

func TestSanitizeIDWindowsReservedAndEdgeCases(t *testing.T) {
	reserved := []string{
		"CON", "con", "PRN", "AUX", "NUL",
		"COM1", "COM9", "LPT1", "LPT9",
		"con.txt", "NUL.sdx",
	}
	for _, r := range reserved {
		safe := SanitizeID(r, 48)
		if !strings.HasPrefix(safe, "s_") {
			t.Errorf("SanitizeID(%q) = %q, want s_ prefix", r, safe)
		}
		if !isASCII(safe) {
			t.Errorf("SanitizeID(%q) = %q, expected ASCII", r, safe)
		}
	}

	uid := "00918bca-4bd7-4391-aa8b-712a34c910f2"
	if got := SanitizeID(uid, 48); got != uid {
		t.Errorf("UUID mutated: got %q want %q", got, uid)
	}
	if got := SanitizeID("../etc/passwd", 48); got != "etc_passwd" {
		t.Errorf("got %q want etc_passwd", got)
	}
	if got := SanitizeID("abc...", 48); got != "abc" {
		t.Errorf("got %q want abc", got)
	}
	if got := SanitizeID("", 48); got != "session" {
		t.Errorf("got %q want session", got)
	}
	dots := SanitizeID("...", 48)
	if dots == "" || dots == "." || dots == ".." {
		t.Errorf("invalid SanitizeID('...') = %q", dots)
	}
	zh1 := SanitizeID("中文会话一", 48)
	zh2 := SanitizeID("中文会话二", 48)
	if !isASCII(zh1) || !isASCII(zh2) || zh1 == zh2 {
		t.Errorf("non-ASCII sanitize failed: zh1=%q zh2=%q", zh1, zh2)
	}
	if got := len(SanitizeID(strings.Repeat("x", 200), 48)); got != 48 {
		t.Errorf("maxLen not enforced: got %d want 48", got)
	}
}

func TestSafeRelPathNFCAndRejections(t *testing.T) {
	nfd := "dir/cafe\u0301/re\u0301sume\u0301.txt"
	nfc, err := SafeRelPath(nfd)
	if err != nil {
		t.Fatalf("SafeRelPath(%q) unexpected error: %v", nfd, err)
	}
	wantNFC := norm.NFC.String("dir/café/résumé.txt")
	if nfc != wantNFC || !norm.NFC.IsNormalString(nfc) {
		t.Fatalf("got %q want NFC %q", nfc, wantNFC)
	}

	if got, err := SafeRelPath(`a\b\c.txt`); err != nil || got != "a/b/c.txt" {
		t.Fatalf("backslash norm failed: got=%q err=%v", got, err)
	}

	badPaths := []string{
		"",
		"/etc/passwd",
		`\Windows\system32`,
		"C:/Users/foo",
		`C:\Users\foo`,
		"../secret",
		"a/../../secret",
		"a/b\x00c.txt",
		".",
		"./",
		"CON",
		"dir/NUL.txt",
		"COM1/foo.json",
		"a/lpt9.log",
	}
	for _, bad := range badPaths {
		if got, err := SafeRelPath(bad); err == nil {
			t.Errorf("SafeRelPath(%q) succeeded with %q, expected error", bad, got)
		}
	}
}

func TestBundleRelpathDeterministicAcrossMachines(t *testing.T) {
	tmp := t.TempDir()
	sRoot := makeSimpleSession("claude", "root-abc", 3, 1_767_139_200_000, "Root", false, "")
	sSubA := makeSimpleSession("claude", "sub-a", 2, 1_767_139_200_000, "SubA", true, "root-abc")
	sSubB := makeSimpleSession("claude", "sub-b", 2, 1_767_139_200_000, "SubB", true, "root-abc")

	root1 := filepath.Join(tmp, "host1")
	root2 := filepath.Join(tmp, "host2")

	res1, err := WriteBundle(
		root1, "claude",
		[]CanonicalSessionInput{sRoot, sSubA, sSubB},
		[]RawEntry{{Relpath: "root.jsonl", Data: []byte("{}\n"), Category: "transcript"}},
		&WriteBundleOptions{SourceHost: "cloud-01"},
	)
	if err != nil {
		t.Fatalf("WriteBundle 1 failed: %v", err)
	}
	res2, err := WriteBundle(
		root2, "claude",
		[]CanonicalSessionInput{sRoot, sSubB, sSubA},
		[]RawEntry{{Relpath: "root.jsonl", Data: []byte("{}\n"), Category: "transcript"}},
		&WriteBundleOptions{SourceHost: "macbook-pro"},
	)
	if err != nil {
		t.Fatalf("WriteBundle 2 failed: %v", err)
	}

	if res1.CanonicalTreeSHA256 != res2.CanonicalTreeSHA256 {
		t.Fatalf("canonical_tree_sha256 diverged: %s vs %s", res1.CanonicalTreeSHA256, res2.CanonicalTreeSHA256)
	}
	if res1.Relpath != res2.Relpath {
		t.Fatalf("relpath diverged: %s vs %s", res1.Relpath, res2.Relpath)
	}
	wantRel := BundleRelpath("claude", "root-abc", sRoot.Meta.FirstTS, res1.Manifest.ArchivedAt, res1.CanonicalTreeSHA256)
	if res1.Relpath != wantRel {
		t.Fatalf("relpath=%q != BundleRelpath=%q", res1.Relpath, wantRel)
	}
	wantBase := BundleFilename("root-abc", sRoot.Meta.FirstTS, res1.Manifest.ArchivedAt, res1.CanonicalTreeSHA256)
	if !strings.HasSuffix(res1.Relpath, "/"+wantBase) {
		t.Fatalf("relpath=%q does not end with /%s", res1.Relpath, wantBase)
	}
	if !strings.HasPrefix(res1.Relpath, "claude/2025/12/20251231__root-abc__") || !strings.HasSuffix(res1.Relpath, ".sdx") {
		t.Fatalf("unexpected relpath format: %q", res1.Relpath)
	}

	// URI round-trip
	uri, err := MakeSDXURI("ssd-01", res1.Relpath)
	if err != nil {
		t.Fatalf("MakeSDXURI failed: %v", err)
	}
	mid, rel, err := ParseSDXURI(uri)
	if err != nil || mid != "ssd-01" || rel != res1.Relpath {
		t.Fatalf("ParseSDXURI(%q) = (%q, %q, %v)", uri, mid, rel, err)
	}

	// No leftover .tmp files in .staging
	leftover, _ := filepath.Glob(filepath.Join(root1, ".staging", "*.tmp*"))
	if len(leftover) != 0 {
		t.Fatalf("leftover staging temp files: %v", leftover)
	}
}

func TestSymlinksNeverStoredAndNFCEnforced(t *testing.T) {
	tmp := t.TempDir()
	realTarget := filepath.Join(tmp, "target.txt")
	if err := os.WriteFile(realTarget, []byte("secret data"), 0o644); err != nil {
		t.Fatal(err)
	}
	osLink := filepath.Join(tmp, "os_link.txt")
	if err := os.Symlink(realTarget, osLink); err != nil {
		t.Fatal(err)
	}

	nfdName := "sidecar/cafe\u0301/note.txt"
	archiveRoot := filepath.Join(tmp, "archive")
	sess := makeSimpleSession("claude", "CON", 2, 1_767_139_200_000, "CON Test", false, "")
	sess.Meta.Cwd = "/tmp/cafe\u0301"

	res, err := WriteBundle(
		archiveRoot, "claude",
		[]CanonicalSessionInput{sess},
		[]RawEntry{
			{Relpath: nfdName, Data: []byte("hello nfc"), Category: "sidecar"},
			{Relpath: "debug/latest", SymlinkTarget: strPtr("../other.log"), Category: "sidecar"},
			{Relpath: "debug/os_link", SrcPath: osLink, Category: "sidecar"},
		},
		nil,
	)
	if err != nil {
		t.Fatalf("WriteBundle failed: %v", err)
	}

	if !strings.Contains(res.Relpath, "__s_CON__") {
		t.Fatalf("expected Windows reserved session ID guard __s_CON__ in %q", res.Relpath)
	}

	v, err := VerifyBundle(res.Path, true)
	if err != nil || !v.OK {
		t.Fatalf("VerifyBundle(deep=true) failed: %v", err)
	}

	// Confirm ZERO symlinks, NFC filenames, ZIP_STORED, and UTF-8 flag on every member.
	zr, err := zip.OpenReader(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if ((zf.ExternalAttrs >> 16) & unixIFMTMask) == unixIFLNK {
			t.Fatalf("symlink found in ZIP: %q", zf.Name)
		}
		if !norm.NFC.IsNormalString(zf.Name) {
			t.Fatalf("non-NFC member name in ZIP: %q", zf.Name)
		}
		if zf.Method != zip.Store {
			t.Fatalf("member %q method=%d, want zip.Store", zf.Name, zf.Method)
		}
		if zf.Flags&zipUTF8Flag == 0 {
			t.Fatalf("member %q missing UTF-8 flag (0x800), flags=0x%x", zf.Name, zf.Flags)
		}
	}

	rm, err := ReadRawManifest(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	byRel := make(map[string]RawManifestEntry)
	for _, e := range rm.Entries {
		byRel[e.Relpath] = e
	}
	nfcKey := norm.NFC.String(nfdName)
	if _, ok := byRel[nfcKey]; !ok {
		t.Fatalf("missing NFC key %q in raw/manifest.json", nfcKey)
	}
	if e := byRel["debug/latest"]; e.SymlinkTarget == nil || *e.SymlinkTarget != "../other.log" || e.StoredMember != "" {
		t.Fatalf("unexpected debug/latest entry: %+v", e)
	}
	if e := byRel["debug/os_link"]; e.SymlinkTarget == nil || *e.SymlinkTarget != realTarget || e.StoredMember != "" {
		t.Fatalf("unexpected debug/os_link entry: %+v", e)
	}

	outDir := filepath.Join(tmp, "extracted")
	ext, err := ExtractRawEntries(res.Path, outDir)
	if err != nil {
		t.Fatalf("ExtractRawEntries failed: %v", err)
	}
	if ext.ExtractedCount != 1 {
		t.Fatalf("ExtractedCount=%d want 1", ext.ExtractedCount)
	}
	gotBytes, err := os.ReadFile(filepath.Join(outDir, filepath.FromSlash(nfcKey)))
	if err != nil || string(gotBytes) != "hello nfc" {
		t.Fatalf("extracted NFC file mismatch: %q err=%v", string(gotBytes), err)
	}
	if _, err := os.Lstat(filepath.Join(outDir, "debug", "latest")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink debug/latest must not be extracted")
	}
	if _, err := os.Lstat(filepath.Join(outDir, "debug", "os_link")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink debug/os_link must not be extracted")
	}
	if len(ext.SymlinksSkipped) != 2 {
		t.Fatalf("SymlinksSkipped=%d want 2", len(ext.SymlinksSkipped))
	}
}

func TestMaliciousSymlinkAndTraversalInZipOrTarRejected(t *testing.T) {
	tmp := t.TempDir()

	// 1. ZIP with symlink member (even with DOS CreatorVersion=0!)
	badZip := filepath.Join(tmp, "bad_symlink.sdx")
	func() {
		f, _ := os.Create(badZip)
		defer f.Close()
		zw := zip.NewWriter(f)
		fh := &zip.FileHeader{Name: "evil_link", Method: zip.Store}
		fh.ExternalAttrs = 0o120777 << 16
		w, _ := zw.CreateHeader(fh)
		_, _ = w.Write([]byte("/etc/passwd"))
		_ = zw.Close()
	}()
	if _, err := VerifyBundle(badZip, false); !errors.Is(err, model.ErrArchiveCorrupt) {
		t.Fatalf("expected ErrArchiveCorrupt for ZIP symlink, got %v", err)
	}

	// 2. ZIP with traversal member
	badTrav := filepath.Join(tmp, "bad_trav.sdx")
	func() {
		f, _ := os.Create(badTrav)
		defer f.Close()
		zw := zip.NewWriter(f)
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: "../escape.txt", Method: zip.Store})
		_, _ = w.Write([]byte("boom"))
		_ = zw.Close()
	}()
	if _, err := VerifyBundle(badTrav, false); !errors.Is(err, model.ErrArchiveCorrupt) {
		t.Fatalf("expected ErrArchiveCorrupt for ZIP traversal, got %v", err)
	}

	// 3. ZIP with Windows reserved member name
	badWin := filepath.Join(tmp, "bad_win.sdx")
	func() {
		f, _ := os.Create(badWin)
		defer f.Close()
		zw := zip.NewWriter(f)
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: "dir/CON.txt", Method: zip.Store})
		_, _ = w.Write([]byte("boom"))
		_ = zw.Close()
	}()
	if _, err := VerifyBundle(badWin, false); !errors.Is(err, model.ErrArchiveCorrupt) {
		t.Fatalf("expected ErrArchiveCorrupt for Windows reserved name, got %v", err)
	}

	// 4. Tar inside sidecars.tar.zst containing a symlink, with updated manifest SHA
	res, err := WriteBundle(
		filepath.Join(tmp, "arch"), "claude",
		[]CanonicalSessionInput{makeSimpleSession("claude", "ok-sess", 2, 0, "", false, "")},
		[]RawEntry{{Relpath: "ok.txt", Data: []byte("ok"), Category: "sidecar"}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	_ = tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeSymlink,
		Name:     "evil_sym",
		Linkname: "/etc/passwd",
		Format:   tar.FormatPAX,
	})
	_ = tw.Close()
	enc, _ := newZstdFrameEncoder(3)
	evilZst := enc.EncodeAll(tarBuf.Bytes(), nil)
	_ = enc.Close()

	tampered := filepath.Join(tmp, "tar_symlink.sdx")
	repackZipWithOverride(t, res.Path, tampered, func(name string, data []byte, man map[string]any) ([]byte, bool) {
		if name == "raw/sidecars.tar.zst" {
			members := man["members"].(map[string]any)
			members[name] = map[string]any{
				"sha256": sha256Bytes(evilZst),
				"bytes":  len(evilZst),
			}
			return evilZst, true
		}
		return data, true
	})

	if _, err := VerifyBundle(tampered, true); !errors.Is(err, model.ErrArchiveCorrupt) {
		t.Fatalf("expected ErrArchiveCorrupt for tar symlink in VerifyBundle, got %v", err)
	}
	if _, err := ExtractRawEntries(tampered, filepath.Join(tmp, "extract_fail")); !errors.Is(err, model.ErrArchiveCorrupt) {
		t.Fatalf("expected ErrArchiveCorrupt for tar symlink in ExtractRawEntries, got %v", err)
	}
}

func repackZipWithOverride(
	t *testing.T,
	srcPath, dstPath string,
	transform func(name string, data []byte, manifest map[string]any) ([]byte, bool),
	extraMembers ...struct {
		name string
		data []byte
	},
) {
	t.Helper()
	srcZR, err := zip.OpenReader(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer srcZR.Close()

	rawMan, err := readZipMemberBytes(&srcZR.Reader, "manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	manMap, err := decodeJSONObjectUseNumber(rawMan)
	if err != nil {
		t.Fatal(err)
	}

	outF, err := os.Create(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer outF.Close()
	zw := zip.NewWriter(outF)

	for _, zf := range srcZR.File {
		if zf.Name == "manifest.json" {
			continue
		}
		data, err := readZipFileAll(zf)
		if err != nil {
			t.Fatal(err)
		}
		newData, keep := transform(zf.Name, data, manMap)
		if !keep {
			continue
		}
		fh := &zip.FileHeader{Name: zf.Name, Method: zip.Store, Flags: zipUTF8Flag}
		fh.SetMode(0o644)
		w, err := zw.CreateHeader(fh)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(newData)
	}
	for _, em := range extraMembers {
		fh := &zip.FileHeader{Name: em.name, Method: zip.Store, Flags: zipUTF8Flag}
		fh.SetMode(0o644)
		w, err := zw.CreateHeader(fh)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(em.data)
	}
	newMan, err := marshalCanonicalJSON(manMap, true)
	if err != nil {
		t.Fatal(err)
	}
	manData, _ := transform("manifest.json", newMan, manMap)
	fh := &zip.FileHeader{Name: "manifest.json", Method: zip.Store, Flags: zipUTF8Flag}
	fh.SetMode(0o644)
	w, err := zw.CreateHeader(fh)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(manData)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestMultiFrameSeekAccuracyLatencyAndAllRawLayers(t *testing.T) {
	ClearFrameCache()
	tmp := t.TempDir()
	archiveRoot := filepath.Join(tmp, "archive")

	// Build >2.5 MiB of uncompressed canonical JSONL across 60 messages -> >=3 frames at 1 MiB target.
	const nMsgs = 60
	msgs := make([]model.MessageRecord, nMsgs)
	rawRefs := make([]map[string]any, nMsgs)
	extraPer := make([]map[string]any, nMsgs)
	for i := 0; i < nMsgs; i++ {
		bigOutput := fmt.Sprintf("[TOOL_OUT_SEQ_%03d] ", i) + strings.Repeat(fmt.Sprintf("chunk-%03d-abcdef0123456789 ", i), 3200)
		role := "user"
		var tools []model.ToolCall
		var usage *model.UsageStats
		var toolResults []map[string]any
		if i%2 == 1 {
			role = "assistant"
			tools = []model.ToolCall{
				{
					Name:         "run_command",
					CallID:       fmt.Sprintf("call_%d", i),
					InputSummary: fmt.Sprintf("pytest -k test_%d", i),
					Input:        map[string]any{"command": fmt.Sprintf("pytest -k test_%d", i), "idx": i},
					Output:       bigOutput,
					IsError:      i == 17,
				},
			}
			usage = &model.UsageStats{
				InputTokens:      50000,
				FreshInputTokens: 4000,
				CacheReadTokens:  46000,
				OutputTokens:     1200,
				ReasoningTokens:  400,
				CostUSD:          float64Ptr(0.015),
			}
			toolResults = []map[string]any{{"call_id": fmt.Sprintf("call_%d", i), "ok": true}}
		}
		msgs[i] = model.MessageRecord{
			Agent:       "antigravity",
			SessionID:   "ag-root-uuid-1234",
			TSMs:        1_767_139_200_000 + int64(i)*5000,
			Role:        role,
			Text:        fmt.Sprintf("Message #%d headline: marker_TOKEN_%03d", i, i),
			Reasoning:   fmt.Sprintf("Deep chain of thought for turn %d", i),
			Tools:       tools,
			ToolResults: toolResults,
			Cwd:         "/home/coder/sessiondex",
			Model:       "gemini-4-neon",
			Usage:       usage,
		}
		rawRefs[i] = map[string]any{
			"member": "raw/transcripts.tar.zst",
			"entry":  "brain/transcript_full.jsonl",
			"line":   i + 1,
		}
		extraPer[i] = map[string]any{"step_index": i}
	}

	subSess := makeSimpleSession("antigravity", "ag-sub-uuid-9999", 3, 1_767_139_200_000, "Sub", true, "ag-root-uuid-1234")
	rootSess := CanonicalSessionInput{
		Meta: model.SessionMeta{
			Agent:     "antigravity",
			SessionID: "ag-root-uuid-1234",
			Title:     "Multi-frame stress test",
			Cwd:       "/home/coder/sessiondex",
			FirstTS:   msgs[0].TSMs,
			LastTS:    msgs[nMsgs-1].TSMs,
		},
		Messages:    msgs,
		RawRefs:     rawRefs,
		ExtraPerMsg: extraPer,
	}

	var tLines []string
	for i := 0; i < nMsgs; i++ {
		tLines = append(tLines, fmt.Sprintf(`{"line":%d,"raw_marker":"RAW_%03d"}`, i+1, i))
	}
	transcriptJSONL := []byte(strings.Join(tLines, "\n"))

	fakeDBPath := filepath.Join(tmp, "conv.db")
	fakeDBBytes := append([]byte("SQLite format 3\x00"), bytes.Repeat([]byte{0x11, 0x22, 0x33, 0x44}, 4096)...)
	if err := os.WriteFile(fakeDBPath, fakeDBBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	fakePNG := make([]byte, 8+4096)
	copy(fakePNG[:8], []byte("\x89PNG\r\n\x1a\n"))
	_, _ = rand.Read(fakePNG[8:])

	res, err := WriteBundle(
		archiveRoot, "antigravity",
		[]CanonicalSessionInput{rootSess, subSess},
		[]RawEntry{
			{Relpath: "brain/transcript_full.jsonl", Data: transcriptJSONL, Category: "transcript"},
			{Relpath: "brain/steps/1/output.txt", Data: []byte("full step 1 output text"), Category: "sidecar"},
			{Relpath: "conversations/ag-root-uuid-1234.db", SrcPath: fakeDBPath, Category: "native_db"},
			{Relpath: "brain/media/shot1.png", Data: fakePNG, Category: "media"},
			// Identical media bytes at second relpath (also auto-routed from default sidecar!)
			{Relpath: "brain/logs/media/shot1_dup.png", Data: fakePNG},
		},
		&WriteBundleOptions{
			ExcludedRedundant: []string{"brain/.../logs/chunks/*"},
			IncludeNativeDB:   true,
			RestoreSpec:       map[string]any{"agent": "antigravity", "version": 1},
			FrameTargetKB:     1024,
		},
	)
	if err != nil {
		t.Fatalf("WriteBundle failed: %v", err)
	}

	verified, err := VerifyBundle(res.Path, true)
	if err != nil || !verified.OK {
		t.Fatalf("VerifyBundle(deep=true) failed: %v", err)
	}
	if verified.SessionCount != 2 {
		t.Fatalf("SessionCount=%d want 2", verified.SessionCount)
	}
	if !res.Manifest.RawSummary.IncludeNativeDB {
		t.Fatalf("expected IncludeNativeDB=true")
	}

	frames, err := ReadFramesIndex(res.Path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) < 3 {
		t.Fatalf("expected >=3 frames, got %d", len(frames))
	}

	// Media must be ZIP_STORED uncompressed and deduplicated to 1 ZIP member.
	zr, err := zip.OpenReader(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	var mediaMembers []string
	for _, zf := range zr.File {
		if strings.HasPrefix(zf.Name, "raw/media/") {
			mediaMembers = append(mediaMembers, zf.Name)
			if zf.Method != zip.Store {
				t.Fatalf("media member %q must be ZIP_STORED", zf.Name)
			}
		}
	}
	_ = zr.Close()
	if len(mediaMembers) != 1 {
		t.Fatalf("expected 1 deduplicated media member, got %d: %v", len(mediaMembers), mediaMembers)
	}

	// Stream all canonical messages and verify untruncated fidelity + locators.
	streamed, err := ReadCanonicalMessages(res.Path, 0, &ReadMessagesOptions{
		Agent:   "antigravity",
		MountID: "m1",
		Relpath: res.Relpath,
	})
	if err != nil {
		t.Fatalf("ReadCanonicalMessages failed: %v", err)
	}
	if len(streamed) != nMsgs {
		t.Fatalf("got %d messages want %d", len(streamed), nMsgs)
	}
	if !streamed[17].Record.Tools[0].IsError || len(streamed[17].Record.Tools[0].Output) <= 80_000 {
		t.Fatalf("message 17 tool fidelity broken: isErr=%v outLen=%d",
			streamed[17].Record.Tools[0].IsError, len(streamed[17].Record.Tools[0].Output))
	}
	if len(streamed[17].Record.ToolResults) != 1 || streamed[17].Record.ToolResults[0]["call_id"] != "call_17" {
		t.Fatalf("message 17 tool_results mismatch: %+v", streamed[17].Record.ToolResults)
	}

	// O(1) seek accuracy across first, middle, and last frame + ReadContextText.
	for _, idx := range []int{0, nMsgs / 2, nMsgs - 1} {
		loc := streamed[idx].Record.Locator
		if loc.Kind != model.LocatorKindSDX || loc.Seq != idx {
			t.Fatalf("unexpected locator at %d: %+v", idx, loc)
		}
		t0 := time.Now()
		fetched, err := ReadCanonicalLine(res.Path, 0, loc.Frame, loc.LineInFrame)
		elapsed := time.Since(t0)
		if err != nil {
			t.Fatalf("ReadCanonicalLine(%d) failed: %v", idx, err)
		}
		gotSeq, _ := anyToInt64(fetched["seq"])
		if int(gotSeq) != idx {
			t.Fatalf("seq=%d want %d", gotSeq, idx)
		}
		if !strings.Contains(anyToString(fetched["text"]), fmt.Sprintf("marker_TOKEN_%03d", idx)) {
			t.Fatalf("text mismatch at %d: %q", idx, anyToString(fetched["text"]))
		}
		if elapsed > 200*time.Millisecond {
			t.Errorf("cold O(1) seek too slow at %d: %v", idx, elapsed)
		}

		// Seq fallback & context text
		bySeq, err := ReadCanonicalBySeq(res.Path, 0, idx)
		if err != nil {
			t.Fatalf("ReadCanonicalBySeq(%d) failed: %v", idx, err)
		}
		if s, _ := anyToInt64(bySeq["seq"]); int(s) != idx {
			t.Fatalf("ReadCanonicalBySeq(%d) returned seq=%d", idx, s)
		}
		ctx, err := ReadContextTextByLocator(res.Path, loc, 200_000)
		if err != nil || !strings.Contains(ctx, fmt.Sprintf("marker_TOKEN_%03d", idx)) {
			t.Fatalf("ReadContextTextByLocator(%d) failed: err=%v", idx, err)
		}
	}

	// Warm LRU cache hits should be fast.
	lastLoc := streamed[nMsgs-1].Record.Locator
	t0 := time.Now()
	for i := 0; i < 20; i++ {
		got, err := ReadCanonicalLine(res.Path, 0, lastLoc.Frame, lastLoc.LineInFrame)
		if err != nil {
			t.Fatal(err)
		}
		if s, _ := anyToInt64(got["seq"]); int(s) != nMsgs-1 {
			t.Fatalf("warm cache seq mismatch: %d", s)
		}
	}
	if avg := time.Since(t0) / 20; avg > 10*time.Millisecond {
		t.Errorf("warm LRU cache hit too slow: %v", avg)
	}

	// Concurrent thread-safety check on LRU cache (verified under -race).
	var wg sync.WaitGroup
	errCh := make(chan error, 6)
	for tid := 0; tid < 6; tid++ {
		wg.Add(1)
		go func(tid int) {
			defer wg.Done()
			for k := 0; k < nMsgs; k++ {
				target := (k + tid) % nMsgs
				loc := streamed[target].Record.Locator
				obj, err := ReadCanonicalLine(res.Path, 0, loc.Frame, loc.LineInFrame)
				if err != nil {
					errCh <- err
					return
				}
				if s, _ := anyToInt64(obj["seq"]); int(s) != target {
					errCh <- fmt.Errorf("got seq %d want %d", s, target)
					return
				}
			}
		}(tid)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent LRU read error: %v", err)
	}

	// Raw member lookup via raw_ref
	rawLine18, err := ReadRawMemberEntry(res.Path, "raw/transcripts.tar.zst", "brain/transcript_full.jsonl", 18)
	if err != nil {
		t.Fatalf("ReadRawMemberEntry failed: %v", err)
	}
	m18, ok := rawLine18.(map[string]any)
	if !ok || anyToString(m18["raw_marker"]) != "RAW_017" {
		t.Fatalf("unexpected raw line 18: %#v", rawLine18)
	}

	// Artifact listing & reading across all categories
	arts, err := ListArtifacts(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	if len(arts) != 5 {
		t.Fatalf("expected 5 artifacts, got %d", len(arts))
	}
	pngBytes, pngMime, err := ReadArtifact(res.Path, "brain/media/shot1.png", 0)
	if err != nil || !bytes.Equal(pngBytes, fakePNG) || pngMime != "image/png" {
		t.Fatalf("ReadArtifact png failed: mime=%q err=%v", pngMime, err)
	}
	dbBytes, dbMime, err := ReadArtifact(res.Path, "conversations/ag-root-uuid-1234.db", 0)
	if err != nil || !bytes.Equal(dbBytes, fakeDBBytes) || !strings.Contains(dbMime, "sqlite") {
		t.Fatalf("ReadArtifact db failed: mime=%q err=%v", dbMime, err)
	}
	if _, _, err := ReadArtifact(res.Path, "brain/media/shot1.png", 100); err == nil {
		t.Fatalf("expected maxBytes error for ReadArtifact")
	}

	// Full safe extraction of raw tree
	restoreDir := filepath.Join(tmp, "restored")
	ext, err := ExtractRawEntries(res.Path, restoreDir)
	if err != nil {
		t.Fatalf("ExtractRawEntries failed: %v", err)
	}
	if ext.ExtractedCount != 5 {
		t.Fatalf("ExtractedCount=%d want 5", ext.ExtractedCount)
	}
	if got, _ := os.ReadFile(filepath.Join(restoreDir, "conversations", "ag-root-uuid-1234.db")); !bytes.Equal(got, fakeDBBytes) {
		t.Fatalf("restored db bytes mismatch")
	}
	if got, _ := os.ReadFile(filepath.Join(restoreDir, "brain", "media", "shot1.png")); !bytes.Equal(got, fakePNG) {
		t.Fatalf("restored png mismatch")
	}
	if got, _ := os.ReadFile(filepath.Join(restoreDir, "brain", "logs", "media", "shot1_dup.png")); !bytes.Equal(got, fakePNG) {
		t.Fatalf("restored dup png mismatch")
	}
	if got, _ := os.ReadFile(filepath.Join(restoreDir, "brain", "steps", "1", "output.txt")); string(got) != "full step 1 output text" {
		t.Fatalf("restored sidecar mismatch: %q", string(got))
	}
}

func TestEmptySessionBundleRoundtrip(t *testing.T) {
	tmp := t.TempDir()
	emptySess := CanonicalSessionInput{
		Meta:     model.SessionMeta{Agent: "claude", SessionID: "empty-001", Title: "Empty"},
		Messages: nil,
	}
	res, err := WriteBundle(filepath.Join(tmp, "arch"), "claude", []CanonicalSessionInput{emptySess}, nil, nil)
	if err != nil {
		t.Fatalf("WriteBundle empty failed: %v", err)
	}
	v, err := VerifyBundle(res.Path, true)
	if err != nil || !v.OK {
		t.Fatalf("VerifyBundle empty failed: %v", err)
	}
	msgs, err := ReadCanonicalMessages(res.Path, 0, nil)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("ReadCanonicalMessages empty: len=%d err=%v", len(msgs), err)
	}
}

func TestCorruptZipAndSHA256TamperDetection(t *testing.T) {
	tmp := t.TempDir()

	// Not a ZIP
	garbage := filepath.Join(tmp, "garbage.sdx")
	_ = os.WriteFile(garbage, []byte("not a zip container at all"), 0o644)
	if _, err := VerifyBundle(garbage, true); !errors.Is(err, model.ErrArchiveCorrupt) {
		t.Fatalf("expected ErrArchiveCorrupt for garbage, got %v", err)
	}

	res, err := WriteBundle(
		filepath.Join(tmp, "arch"), "claude",
		[]CanonicalSessionInput{makeSimpleSession("claude", "tamper-01", 4, 0, "", false, "")},
		[]RawEntry{{Relpath: "raw.jsonl", Data: []byte("{\"a\":1}\n"), Category: "transcript"}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Bit-flip inside Zstd payload
	origBytes, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatal(err)
	}
	flipped := filepath.Join(tmp, "flipped.sdx")
	rawCopy := append([]byte(nil), origBytes...)
	zstdPos := bytes.Index(rawCopy, []byte{0x28, 0xb5, 0x2f, 0xfd})
	if zstdPos <= 0 {
		t.Fatalf("zstd magic not found in bundle")
	}
	rawCopy[zstdPos+10] ^= 0xFF
	_ = os.WriteFile(flipped, rawCopy, 0o644)
	if _, err := VerifyBundle(flipped, true); !errors.Is(err, model.ErrArchiveCorrupt) && !errors.Is(err, model.ErrArchiveVerification) {
		t.Fatalf("expected corrupt/verification error on bit flip, got %v", err)
	}

	// 2. Modified frames.json with stale manifest SHA-256
	badSHA := filepath.Join(tmp, "bad_sha.sdx")
	repackZipWithOverride(t, res.Path, badSHA, func(name string, data []byte, _ map[string]any) ([]byte, bool) {
		if name == "canonical/s/0.frames.json" {
			return append(data, ' '), true
		}
		return data, true
	})
	if _, err := VerifyBundle(badSHA, false); !errors.Is(err, model.ErrArchiveVerification) {
		t.Fatalf("expected ErrArchiveVerification for bad SHA, got %v", err)
	}

	// 3. Extra unlisted stealth file injected into ZIP
	extraMember := filepath.Join(tmp, "extra_member.sdx")
	repackZipWithOverride(t, res.Path, extraMember,
		func(_ string, data []byte, _ map[string]any) ([]byte, bool) { return data, true },
		struct {
			name string
			data []byte
		}{name: "stealth.txt", data: []byte("injected")},
	)
	if _, err := VerifyBundle(extraMember, false); !errors.Is(err, model.ErrArchiveVerification) {
		t.Fatalf("expected ErrArchiveVerification for stealth member, got %v", err)
	}

	// 4. Unsupported schema version
	badSchema := filepath.Join(tmp, "bad_schema.sdx")
	repackZipWithOverride(t, res.Path, badSchema, func(name string, data []byte, man map[string]any) ([]byte, bool) {
		if name == "manifest.json" {
			man["schema"] = "sdx/99"
			b, _ := marshalCanonicalJSON(man, true)
			return b, true
		}
		return data, true
	})
	if _, err := VerifyBundle(badSchema, false); !errors.Is(err, model.ErrArchiveVerification) {
		t.Fatalf("expected ErrArchiveVerification for bad schema, got %v", err)
	}

	// 5. Corrupt Zstd frame with recomputed manifest member SHA -> shallow passes, deep catches!
	badZstd := filepath.Join(tmp, "bad_zstd.sdx")
	repackZipWithOverride(t, res.Path, badZstd, func(name string, data []byte, man map[string]any) ([]byte, bool) {
		if name == "canonical/s/0.jsonl.zst" {
			corrupt := make([]byte, len(data))
			members := man["members"].(map[string]any)
			members[name] = map[string]any{
				"sha256": sha256Bytes(corrupt),
				"bytes":  len(corrupt),
			}
			return corrupt, true
		}
		return data, true
	})
	if v, err := VerifyBundle(badZstd, false); err != nil || !v.OK {
		t.Fatalf("expected shallow VerifyBundle to pass, got err=%v", err)
	}
	if _, err := VerifyBundle(badZstd, true); !errors.Is(err, model.ErrArchiveCorrupt) {
		t.Fatalf("expected deep VerifyBundle to catch corrupt Zstd with ErrArchiveCorrupt, got %v", err)
	}
}

func TestLRUCacheEvictionBoundedMemory(t *testing.T) {
	ClearFrameCache()
	SetFrameCacheMaxBytes(400 * 1024)
	t.Cleanup(func() {
		SetFrameCacheMaxBytes(defaultFrameCacheMaxBytes)
		ClearFrameCache()
	})

	tmp := t.TempDir()
	const nMsgs = 40
	msgs := make([]model.MessageRecord, nMsgs)
	for i := 0; i < nMsgs; i++ {
		msgs[i] = makeTestMsg("claude", "lru-sess", i, func(m *model.MessageRecord) {
			m.Text = fmt.Sprintf("seq=%03d ", i) + strings.Repeat("payload-", 3500)
		})
	}
	res, err := WriteBundle(
		filepath.Join(tmp, "arch"), "claude",
		[]CanonicalSessionInput{{
			Meta:     model.SessionMeta{Agent: "claude", SessionID: "lru-sess"},
			Messages: msgs,
		}},
		nil,
		&WriteBundleOptions{FrameTargetKB: 128},
	)
	if err != nil {
		t.Fatal(err)
	}
	streamed, err := ReadCanonicalMessages(res.Path, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	framesSeen := make(map[int]struct{})
	for _, cm := range streamed {
		framesSeen[cm.Record.Locator.Frame] = struct{}{}
	}
	if len(framesSeen) < 5 {
		t.Fatalf("expected >=5 frames, got %d", len(framesSeen))
	}

	for _, cm := range streamed {
		loc := cm.Record.Locator
		obj, err := ReadCanonicalLine(res.Path, 0, loc.Frame, loc.LineInFrame)
		if err != nil {
			t.Fatal(err)
		}
		if s, _ := anyToInt64(obj["seq"]); int(s) != loc.Seq {
			t.Fatalf("seq mismatch: got %d want %d", s, loc.Seq)
		}
		if cur := FrameCacheBytes(); cur > 400*1024 {
			t.Fatalf("LRU cache exceeded cap: %d > %d", cur, 400*1024)
		}
	}

	// Ensure MimeTypeForPath covers overrides and defaults cleanly.
	if got := MimeTypeForPath("a/b/notes.md"); got != "text/markdown; charset=utf-8" {
		t.Fatalf("unexpected markdown mime: %q", got)
	}
	if got := MimeTypeForPath("a/b/unknown.xyz123"); got != "application/octet-stream" {
		t.Fatalf("unexpected fallback mime: %q", got)
	}
}
