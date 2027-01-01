package archive_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/model"
)

func createTestBundle(t *testing.T, root, agent, sid string, msgs []model.MessageRecord) (*archive.BundleWriteResult, model.ArchiveMount) {
	t.Helper()
	mount, err := archive.EnsureArchiveRoot(root, &archive.MountOptions{Label: "test-mount"})
	if err != nil {
		t.Fatalf("EnsureArchiveRoot: %v", err)
	}
	res, err := archive.WriteBundle(
		root,
		agent,
		[]archive.CanonicalSessionInput{
			{
				Meta: model.SessionMeta{
					Agent:     agent,
					SessionID: sid,
					Title:     "Test Archived Session",
					Cwd:       "/work/app",
					FirstTS:   msgs[0].TSMs,
					LastTS:    msgs[len(msgs)-1].TSMs,
				},
				Messages: msgs,
			},
		},
		[]archive.RawEntry{
			{
				Category: "transcript",
				Relpath:  "main.jsonl",
				Data:     []byte(`{"hello":"world"}` + "\n"),
			},
		},
		&archive.WriteBundleOptions{SourceHost: "testhost"},
	)
	if err != nil {
		t.Fatalf("WriteBundle: %v", err)
	}
	return res, mount
}

func TestArchiveProviderDiscoverScanReadAndOffline(t *testing.T) {
	root := t.TempDir()
	msgs := []model.MessageRecord{
		{
			Agent: "claude", SessionID: "arc-sess-1", TSMs: 1700000001000, Role: "user",
			Text: "帮我优化 ch011 启动速度 " + strings.Repeat("z", 2500) + " DEEP_SDX_TAIL",
		},
		{
			Agent: "claude", SessionID: "arc-sess-1", TSMs: 1700000002000, Role: "assistant",
			Text: "done optimizing", Model: "claude-sonnet-4",
			Tools: []model.ToolCall{{Name: "Bash", InputSummary: "go test", Output: "PASS ALL"}},
		},
	}
	_, mount := createTestBundle(t, root, "claude", "arc-sess-1", msgs)

	ap := archive.NewArchiveProvider([]model.ArchiveMount{mount})
	if !ap.HasStorage() || ap.Name() != "archive" || ap.Kind() != "sdx" || ap.SupportsAppend() {
		t.Fatalf("unexpected ArchiveProvider properties")
	}

	discovered, err := ap.Discover()
	if err != nil || len(discovered) != 1 {
		t.Fatalf("Discover = (%+v, %v), want 1 session", discovered, err)
	}
	meta := discovered[0]
	if meta.Storage != "archive" || meta.ArchiveMount != mount.MountID || !strings.HasPrefix(meta.FilePath, "sdx://") {
		t.Fatalf("unexpected discovered meta: %+v", meta)
	}

	// Only-agent filter excludes non-matching agents
	apOther := archive.NewArchiveProvider([]model.ArchiveMount{mount}, "kimi")
	if d, err := apOther.Discover(); err != nil || len(d) != 0 {
		t.Fatalf("Discover with only=kimi = (%d, %v), want 0", len(d), err)
	}

	// Fingerprint + ScanSource
	size, mtime, err := ap.SourceFingerprint(meta.FilePath)
	if err != nil || size <= 0 || mtime <= 0 {
		t.Fatalf("SourceFingerprint = (%d, %d, %v)", size, mtime, err)
	}
	var scanned []model.MessageRecord
	state, err := ap.ScanSource(meta.FilePath, &meta, nil, func(rec model.MessageRecord) error {
		scanned = append(scanned, rec)
		return nil
	})
	if err != nil || len(scanned) != 2 || state["schema"] != archive.SDXSchema {
		t.Fatalf("ScanSource = (%d msgs, state=%v, err=%v)", len(scanned), state, err)
	}

	// IterMessages + ReadRaw + ReadContextText + Artifacts
	iterItems, err := ap.IterMessages(meta, true)
	if err != nil || len(iterItems) != 2 || iterItems[0].Raw == nil {
		t.Fatalf("IterMessages = (%d, %v)", len(iterItems), err)
	}
	raw0, err := ap.ReadRaw(iterItems[0].Record.Locator)
	if err != nil || !strings.Contains(raw0["text"].(string), "DEEP_SDX_TAIL") {
		t.Fatalf("ReadRaw = (%+v, %v)", raw0, err)
	}
	ctxText := ap.ReadContextText(iterItems[0].Record.Locator)
	if !strings.Contains(ctxText, "DEEP_SDX_TAIL") {
		t.Fatalf("ReadContextText missing tail: %q", ctxText)
	}
	arts, err := ap.ListArtifacts(meta)
	if err != nil || len(arts) != 1 {
		t.Fatalf("ListArtifacts = (%+v, %v)", arts, err)
	}
	artData, _, err := ap.ReadArtifact(meta, arts[0].Key, 1024*1024)
	if err != nil || !strings.Contains(string(artData), `"hello":"world"`) {
		t.Fatalf("ReadArtifact = (%q, %v)", string(artData), err)
	}

	// Offline mount: IterMessages & ReadRaw return *model.ArchiveOfflineError; ReadContextText degrades to ""
	offlineMount := mount
	offlineMount.Online = false
	apOff := archive.NewArchiveProvider([]model.ArchiveMount{offlineMount})
	if _, err := apOff.IterMessages(meta, false); !errors.Is(err, model.ErrArchiveOffline) {
		t.Fatalf("offline IterMessages err = %v, want ErrArchiveOffline", err)
	}
	if _, err := apOff.ReadRaw(iterItems[0].Record.Locator); !errors.Is(err, model.ErrArchiveOffline) {
		t.Fatalf("offline ReadRaw err = %v, want ErrArchiveOffline", err)
	}
	if got := apOff.ReadContextText(iterItems[0].Record.Locator); got != "" {
		t.Fatalf("offline ReadContextText = %q, want empty", got)
	}

	// Hot-unplug sentinel removal also triggers ArchiveOfflineError
	if err := os.Remove(filepath.Join(root, archive.SentinelFilename)); err != nil {
		t.Fatal(err)
	}
	if _, err := ap.ReadRaw(iterItems[0].Record.Locator); !errors.Is(err, model.ErrArchiveOffline) {
		t.Fatalf("missing sentinel ReadRaw err = %v, want ErrArchiveOffline", err)
	}
}
