package archive_test

import (
	"path/filepath"
	"testing"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
)

func TestTransferWorkflowPackExportReceivePurgeAndDedup(t *testing.T) {
	dir := t.TempDir()
	cloudRoot := filepath.Join(dir, "cloud-archive")
	pcRoot := filepath.Join(dir, "pc-archive")
	exportDir := filepath.Join(dir, "export-chunks")

	msgs := []model.MessageRecord{
		{Agent: "claude", SessionID: "xfer-sess-1", TSMs: 1700000001000, Role: "user", Text: "cloud transfer test"},
		{Agent: "claude", SessionID: "xfer-sess-1", TSMs: 1700000002000, Role: "assistant", Text: "verified payload"},
	}
	writeRes, cloudMount := createTestBundle(t, cloudRoot, "claude", "xfer-sess-1", msgs)

	cloudCfg := &config.Config{
		IndexPath:  filepath.Join(dir, "cloud.sqlite"),
		ArchiveDir: cloudRoot,
	}
	pcCfg := &config.Config{
		IndexPath:  filepath.Join(dir, "pc.sqlite"),
		ArchiveDir: pcRoot,
	}

	// Seed cloud index with the archived session so PurgeCloud can remove it
	cloudIdx, err := index.Open(cloudCfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer cloudIdx.Close()
	_ = cloudIdx.UpsertArchiveMount(cloudMount)
	uri, _ := archive.MakeSDXURI(cloudMount.MountID, writeRes.Relpath)
	srow, _ := cloudIdx.UpsertSession(model.SessionMeta{
		Agent: "claude", SessionID: "xfer-sess-1", Storage: "archive",
		ArchiveMount: cloudMount.MountID, ArchiveRelpath: writeRes.Relpath, FilePath: uri,
	}, true)
	_, _ = cloudIdx.UpsertMessage(model.MessageRecord{
		Agent: "claude", SessionID: "xfer-sess-1", TSMs: 1700000001000, Role: "user", Text: "cloud transfer test",
		Locator: model.NewSDXLocator(cloudMount.MountID, writeRes.Relpath, 0, "xfer-sess-1", 0, 0, 0),
	}, srow)

	// 1. PackTransfer + ExportBatch on cloud
	manRes, err := archive.PackTransfer(cloudCfg, archive.PackTransferOptions{DestLabel: "HomePC"})
	if err != nil || manRes.BundleCount != 1 {
		t.Fatalf("PackTransfer = (%+v, %v)", manRes, err)
	}
	expRes, err := archive.ExportBatch(cloudCfg, manRes.ManifestPath, exportDir, 1.0)
	if err != nil || expRes.ChunkCount != 1 || expRes.BundleCount != 1 {
		t.Fatalf("ExportBatch = (%+v, %v)", expRes, err)
	}

	// 2. ReceiveBatch on PC (installs bundle + indexes into PC SQLite index!)
	pcIdx, err := index.Open(pcCfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer pcIdx.Close()

	recvRes, err := archive.ReceiveBatch(pcIdx, pcCfg, expRes.ManifestPath, exportDir, nil)
	if err != nil || !recvRes.AllVerified || recvRes.IndexedSessions != 1 || recvRes.IndexedMessages != 2 {
		t.Fatalf("ReceiveBatch = (%+v, %v)", recvRes, err)
	}
	pcSess, _ := pcIdx.GetSession("claude", "xfer-sess-1")
	if pcSess == nil || pcSess.Storage != "archive" || pcSess.MsgCount != 2 {
		t.Fatalf("PC session not indexed after ReceiveBatch: %+v", pcSess)
	}

	// 3. PurgeCloud on cloud using PC's signed receipt (unlinks bundle, records ledger stub, removes index row, compacts!)
	purgeRes, err := archive.PurgeCloud(cloudIdx, cloudCfg, recvRes.ReceiptPath, &archive.PurgeCloudOptions{
		PurgeOptions: archive.PurgeOptions{ManifestPath: manRes.ManifestPath},
		CompactIndex: true,
	})
	if err != nil || purgeRes.PurgedCount != 1 || purgeRes.IndexSessionsDeleted != 1 || !purgeRes.IndexCompacted {
		t.Fatalf("PurgeCloud = (%+v, %v)", purgeRes, err)
	}
	if s, _ := cloudIdx.GetSession("claude", "xfer-sess-1"); s != nil {
		t.Fatal("purged session should be removed from cloud index")
	}
	// Relocation stub exists in cloud ledger
	stub, err := archive.CheckRelocatedSession([]string{cloudRoot}, "claude", "xfer-sess-1")
	if err != nil || stub == nil || stub.DestLabel != "HomePC" {
		t.Fatalf("expected relocation stub after PurgeCloud: (%+v, %v)", stub, err)
	}

	// 4. DedupArchives across two mounts containing an exact duplicate bundle
	dupRoot := filepath.Join(dir, "dup-mount")
	createTestBundle(t, dupRoot, "claude", "xfer-sess-1", msgs)
	dedupCfg := &config.Config{
		ArchiveDir:    pcRoot,
		ArchiveMounts: map[string]string{"extra": dupRoot},
	}
	dedupDry, err := archive.DedupArchives(pcIdx, dedupCfg, false)
	if err != nil || len(dedupDry.ExactDuplicates) != 1 {
		t.Fatalf("DedupArchives dry-run = (%+v, %v)", dedupDry, err)
	}
	dedupApply, err := archive.DedupArchives(pcIdx, dedupCfg, true)
	if err != nil || len(dedupApply.ExactDuplicates) != 1 {
		t.Fatalf("DedupArchives apply = (%+v, %v)", dedupApply, err)
	}
}
