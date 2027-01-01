package archive

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/windviki/sessiondex/internal/model"
)

// Transfer manifest and receipt schema identifiers (matching Python transfer.py).
const (
	TransferManifestSchema = "sdx-transfer/1"
	TransferReceiptSchema  = "sdx-receipt/1"
)

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

// TransferBundleEntry describes one `.sdx` bundle listed in an `sdx-transfer/1` manifest.
type TransferBundleEntry struct {
	Agent               string   `json:"agent"`
	ArchiveID           string   `json:"archive_id"`
	Bytes               int64    `json:"bytes"`
	CanonicalTreeSHA256 string   `json:"canonical_tree_sha256"`
	Relpath             string   `json:"relpath"`
	RootSessionID       string   `json:"root_session_id"`
	SHA256              string   `json:"sha256"`
	SessionIDs          []string `json:"session_ids"`
}

// TransferManifest is the signed `sdx-transfer/1` batch manifest.
type TransferManifest struct {
	BatchID        string                `json:"batch_id"`
	BundleCount    int                   `json:"bundle_count"`
	Bundles        []TransferBundleEntry `json:"bundles"`
	CreatedAt      int64                 `json:"created_at"`
	DestLabel      string                `json:"dest_label"`
	ManifestSHA256 string                `json:"manifest_sha256"`
	Schema         string                `json:"schema"`
	SourceHost     string                `json:"source_host"`
	SourceMountID  string                `json:"source_mount_id"`
	TotalBytes     int64                 `json:"total_bytes"`
}

// TransferManifestResult wraps TransferManifest with its written path on disk.
type TransferManifestResult struct {
	TransferManifest
	ManifestPath string `json:"manifest_path"`
}

// PackTransferOptions configures PackTransferManifest.
type PackTransferOptions struct {
	DestLabel                 string
	OutPath                   string
	Agents                    []string
	IncludeAlreadyTransferred bool
	SourceHost                string
}

// ExportChunkInfo describes one uncompressed `.tar` chunk produced by ExportBatchTarChunks.
type ExportChunkInfo struct {
	Part     int      `json:"part"`
	Filename string   `json:"filename"`
	Path     string   `json:"path"`
	Bytes    int64    `json:"bytes"`
	SHA256   string   `json:"sha256"`
	Bundles  []string `json:"bundles"`
}

// ExportBatchResult is returned by ExportBatchTarChunks.
type ExportBatchResult struct {
	BatchID      string            `json:"batch_id"`
	ManifestPath string            `json:"manifest_path"`
	OutDir       string            `json:"out_dir"`
	SplitGB      float64           `json:"split_gb"`
	ChunkCount   int               `json:"chunk_count"`
	Chunks       []ExportChunkInfo `json:"chunks"`
	BundleCount  int               `json:"bundle_count"`
	TotalBytes   int64             `json:"total_bytes"`
}

// ReceiptBundleEntry records the verification outcome of one bundle in `sdx-receipt/1`.
type ReceiptBundleEntry struct {
	Agent         string   `json:"agent"`
	ArchiveID     string   `json:"archive_id"`
	Bytes         int64    `json:"bytes"`
	Deduplicated  bool     `json:"deduplicated"`
	Error         string   `json:"error"`
	Relpath       string   `json:"relpath"`
	RootSessionID string   `json:"root_session_id"`
	SHA256        string   `json:"sha256"`
	SessionIDs    []string `json:"session_ids"`
	Status        string   `json:"status"` // "verified" | "missing" | "mismatch" | "corrupt"
}

// TransferReceipt is the signed `sdx-receipt/1` reception receipt.
type TransferReceipt struct {
	AllVerified    bool                 `json:"all_verified"`
	BatchID        string               `json:"batch_id"`
	Bundles        []ReceiptBundleEntry `json:"bundles"`
	DestLabel      string               `json:"dest_label"`
	DestMountID    string               `json:"dest_mount_id"`
	FailedCount    int                  `json:"failed_count"`
	ManifestSHA256 string               `json:"manifest_sha256"`
	ReceiptSHA256  string               `json:"receipt_sha256"`
	Schema         string               `json:"schema"`
	VerifiedAt     int64                `json:"verified_at"`
	VerifiedCount  int                  `json:"verified_count"`
	VerifierHost   string               `json:"verifier_host"`
}

// TransferReceiptResult wraps TransferReceipt with its written path on disk.
type TransferReceiptResult struct {
	TransferReceipt
	ReceiptPath string `json:"receipt_path"`
}

// InstallBatchOptions configures VerifyAndInstallBatch.
type InstallBatchOptions struct {
	ReceiptOut   string
	VerifierHost string
}

// PurgeOptions configures VerifyReceiptForPurge.
type PurgeOptions struct {
	ManifestPath string
	DryRun       bool
}

// PurgeResult is returned by VerifyReceiptForPurge.
type PurgeResult struct {
	BatchID                 string   `json:"batch_id"`
	DryRun                  bool     `json:"dry_run"`
	DestLabel               string   `json:"dest_label"`
	DestMountID             string   `json:"dest_mount_id"`
	PurgedCount             int      `json:"purged_count"`
	PurgedBundles           []string `json:"purged_bundles"`
	PurgedSessionIDs        []string `json:"purged_session_ids"`
	ReclaimedBytes          int64    `json:"reclaimed_bytes"`
	SkippedUnverified       []string `json:"skipped_unverified"`
	AlreadyMissing          []string `json:"already_missing"`
	CompactIndexRecommended bool     `json:"compact_index_recommended"`
}

// ---------------------------------------------------------------------------
// Integrity & Atomic Copy Helpers
// ---------------------------------------------------------------------------

func canonicalDigestObject(obj map[string]any, excludeKey string) (string, error) {
	payload := make(map[string]any, len(obj))
	for k, v := range obj {
		if k == excludeKey {
			continue
		}
		payload[k] = v
	}
	b, err := marshalCanonicalJSON(payload, false)
	if err != nil {
		return "", err
	}
	return sha256Bytes(b), nil
}

func loadAndVerifyTransferManifest(manifestPath string) (*TransferManifest, error) {
	fi, err := os.Stat(manifestPath)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, model.NewArchiveVerificationError(fmt.Sprintf("transfer manifest not found: %s", manifestPath), err)
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, model.NewArchiveVerificationError(fmt.Sprintf("cannot read transfer manifest %s: %v", manifestPath, err), err)
	}
	rawObj, err := decodeJSONObjectUseNumber(raw)
	if err != nil {
		return nil, model.NewArchiveVerificationError(fmt.Sprintf("cannot parse transfer manifest %s: %v", manifestPath, err), err)
	}
	if anyToString(rawObj["schema"]) != TransferManifestSchema {
		return nil, model.NewArchiveVerificationError(
			fmt.Sprintf("unsupported transfer manifest schema %q in %s", anyToString(rawObj["schema"]), manifestPath),
		)
	}
	expSHA := anyToString(rawObj["manifest_sha256"])
	actualSHA, err := canonicalDigestObject(rawObj, "manifest_sha256")
	if err != nil || expSHA == "" || actualSHA != expSHA {
		return nil, model.NewArchiveVerificationError(
			fmt.Sprintf("transfer manifest integrity check failed (tampered manifest_sha256) in %s", manifestPath),
		)
	}
	if _, ok := rawObj["bundles"].([]any); !ok {
		return nil, model.NewArchiveVerificationError(fmt.Sprintf("invalid bundles list in transfer manifest %s", manifestPath))
	}
	var m TransferManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, model.NewArchiveVerificationError(fmt.Sprintf("cannot decode transfer manifest %s: %v", manifestPath, err), err)
	}
	return &m, nil
}

func loadAndVerifyTransferReceipt(receiptPath string) (*TransferReceipt, error) {
	fi, err := os.Stat(receiptPath)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, model.NewArchiveVerificationError(fmt.Sprintf("transfer receipt not found: %s", receiptPath), err)
	}
	raw, err := os.ReadFile(receiptPath)
	if err != nil {
		return nil, model.NewArchiveVerificationError(fmt.Sprintf("cannot read transfer receipt %s: %v", receiptPath, err), err)
	}
	rawObj, err := decodeJSONObjectUseNumber(raw)
	if err != nil {
		return nil, model.NewArchiveVerificationError(fmt.Sprintf("cannot parse transfer receipt %s: %v", receiptPath, err), err)
	}
	if anyToString(rawObj["schema"]) != TransferReceiptSchema {
		return nil, model.NewArchiveVerificationError(
			fmt.Sprintf("unsupported receipt schema %q in %s", anyToString(rawObj["schema"]), receiptPath),
		)
	}
	expSHA := anyToString(rawObj["receipt_sha256"])
	actualSHA, err := canonicalDigestObject(rawObj, "receipt_sha256")
	if err != nil || expSHA == "" || actualSHA != expSHA {
		return nil, model.NewArchiveVerificationError(
			fmt.Sprintf("transfer receipt integrity check failed (tampered receipt_sha256) in %s", receiptPath),
		)
	}
	if _, ok := rawObj["bundles"].([]any); !ok {
		return nil, model.NewArchiveVerificationError(fmt.Sprintf("invalid bundles list in transfer receipt %s", receiptPath))
	}
	var r TransferReceipt
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, model.NewArchiveVerificationError(fmt.Sprintf("cannot decode transfer receipt %s: %v", receiptPath, err), err)
	}
	return &r, nil
}

func copyFileAtomic(src, dest, stagingDir string) error {
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return err
	}
	tmpPath := filepath.Join(stagingDir, fmt.Sprintf("%s.recv.%d.%s", filepath.Base(dest), os.Getpid(), randHex(4)))
	inF, err := os.Open(src)
	if err != nil {
		return err
	}
	outF, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		_ = inF.Close()
		return err
	}
	_, copyErr := io.CopyBuffer(outF, inF, make([]byte, defaultChunkSize))
	_ = inF.Close()
	if copyErr != nil {
		_ = outF.Close()
		_ = os.Remove(tmpPath)
		return copyErr
	}
	if err := outF.Sync(); err != nil {
		_ = outF.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := outF.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	fsyncDir(filepath.Dir(dest))
	return nil
}

func sameFilePath(a, b string) bool {
	fi1, err1 := os.Stat(a)
	fi2, err2 := os.Stat(b)
	if err1 == nil && err2 == nil {
		return os.SameFile(fi1, fi2)
	}
	abs1, _ := filepath.Abs(a)
	abs2, _ := filepath.Abs(b)
	return abs1 == abs2
}

// ---------------------------------------------------------------------------
// 1. PackTransferManifest (`sdx-transfer/1`)
// ---------------------------------------------------------------------------

// PackTransferManifest builds a signed `sdx-transfer/1` batch manifest for `.sdx`
// bundles under archiveRoot, optionally filtering by agents and skipping already
// transferred/moved_off_host bundles recorded in `ledger.jsonl`.
func PackTransferManifest(archiveRoot string, opts PackTransferOptions) (*TransferManifestResult, error) {
	mount := ProbeMount(archiveRoot, nil)

	var wantAgents map[string]struct{}
	if len(opts.Agents) > 0 {
		wantAgents = make(map[string]struct{}, len(opts.Agents))
		for _, a := range opts.Agents {
			if clean := strings.ToLower(strings.TrimSpace(a)); clean != "" {
				wantAgents[clean] = struct{}{}
			}
		}
	}

	alreadyRelpaths := make(map[string]struct{})
	alreadyHashes := make(map[string]struct{})
	if !opts.IncludeAlreadyTransferred {
		events, err := ReadLedger(archiveRoot)
		if err != nil {
			return nil, err
		}
		for _, ev := range events {
			evType := anyToString(ev["event"])
			if evType == "moved_off_host" || (evType == "transferred" && anyToString(ev["dest_label"]) == opts.DestLabel) {
				if rp := anyToString(ev["relpath"]); rp != "" {
					alreadyRelpaths[rp] = struct{}{}
				}
				if h := anyToString(ev["bundle_sha256"]); h != "" {
					alreadyHashes[h] = struct{}{}
				}
			}
		}
	}

	sdxPaths, err := walkSDXFiles(archiveRoot)
	if err != nil {
		return nil, err
	}

	bundles := make([]TransferBundleEntry, 0, len(sdxPaths))
	var totalBytes int64
	for _, bPath := range sdxPaths {
		rel, err := filepath.Rel(archiveRoot, bPath)
		if err != nil {
			return nil, err
		}
		normRel, err := SafeRelPath(filepath.ToSlash(rel))
		if err != nil {
			return nil, err
		}
		bMan, err := ReadManifest(bPath)
		if err != nil {
			return nil, err
		}
		if bMan.Schema != SDXSchema {
			continue
		}
		agent := strings.ToLower(strings.TrimSpace(bMan.Agent))
		if wantAgents != nil {
			if _, ok := wantAgents[agent]; !ok {
				continue
			}
		}
		sha, size, err := sha256File(bPath)
		if err != nil {
			return nil, err
		}
		if !opts.IncludeAlreadyTransferred {
			if _, skipRel := alreadyRelpaths[normRel]; skipRel {
				continue
			}
			if _, skipHash := alreadyHashes[sha]; skipHash {
				continue
			}
		}
		sids := make([]string, 0, len(bMan.Sessions))
		for _, s := range bMan.Sessions {
			if s.SessionID != "" {
				sids = append(sids, s.SessionID)
			}
		}
		bundles = append(bundles, TransferBundleEntry{
			Relpath:             normRel,
			Agent:               agent,
			ArchiveID:           bMan.ArchiveID,
			RootSessionID:       bMan.RootSessionID,
			SessionIDs:          sids,
			CanonicalTreeSHA256: bMan.CanonicalTreeSHA256,
			SHA256:              sha,
			Bytes:               size,
		})
		totalBytes += size
	}

	nowMs := time.Now().UnixMilli()
	tsSlug := time.UnixMilli(nowMs).UTC().Format("20060102T150405Z")
	batchID := fmt.Sprintf("batch-%s-%s", tsSlug, randHex(4))
	sourceHost := opts.SourceHost
	if sourceHost == "" {
		sourceHost, _ = os.Hostname()
	}

	manifest := TransferManifest{
		Schema:        TransferManifestSchema,
		BatchID:       batchID,
		CreatedAt:     nowMs,
		SourceHost:    sourceHost,
		SourceMountID: mount.MountID,
		DestLabel:     opts.DestLabel,
		BundleCount:   len(bundles),
		TotalBytes:    totalBytes,
		Bundles:       bundles,
	}

	// Compute canonical manifest_sha256 over sorted-key compact JSON without manifest_sha256
	manMapBytes, err := marshalCanonicalJSON(manifest, false)
	if err != nil {
		return nil, err
	}
	manMap, err := decodeJSONObjectUseNumber(manMapBytes)
	if err != nil {
		return nil, err
	}
	manSHA, err := canonicalDigestObject(manMap, "manifest_sha256")
	if err != nil {
		return nil, err
	}
	manifest.ManifestSHA256 = manSHA

	targetPath := opts.OutPath
	if targetPath == "" {
		targetPath = filepath.Join(archiveRoot, "transfers", batchID+".manifest.json")
	}
	if err := writeJSONAtomic(targetPath, manifest); err != nil {
		return nil, err
	}

	return &TransferManifestResult{
		TransferManifest: manifest,
		ManifestPath:     targetPath,
	}, nil
}

// ---------------------------------------------------------------------------
// 2. ExportBatchTarChunks (split uncompressed PAX .tar chunks)
// ---------------------------------------------------------------------------

// ExportBatchTarChunks packs all bundles listed in manifestPath into uncompressed
// PAX `.tar` chunks each bounded by splitGB GiB (embedding `manifest.json` in
// `part001.tar` and placing a standalone manifest copy in outDir).
func ExportBatchTarChunks(archiveRoot, manifestPath, outDir string, splitGB float64) (*ExportBatchResult, error) {
	if splitGB <= 0 {
		splitGB = 2.0
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}

	manifest, err := loadAndVerifyTransferManifest(manifestPath)
	if err != nil {
		return nil, err
	}
	manifestBytes, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, err
	}

	batchID := manifest.BatchID
	splitBytes := int64(splitGB * float64(int64(1)<<30))
	if splitBytes < 1 {
		splitBytes = 1
	}

	// Write standalone manifest copy into outDir if distinct path.
	outManifestPath := filepath.Join(outDir, batchID+".manifest.json")
	if !sameFilePath(outManifestPath, manifestPath) {
		tmpM := filepath.Join(outDir, fmt.Sprintf(".%s.tmp.%d.%s", filepath.Base(outManifestPath), os.Getpid(), randHex(3)))
		f, err := os.OpenFile(tmpM, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return nil, err
		}
		if _, err := f.Write(manifestBytes); err != nil {
			_ = f.Close()
			_ = os.Remove(tmpM)
			return nil, err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(tmpM)
			return nil, err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(tmpM)
			return nil, err
		}
		if err := os.Rename(tmpM, outManifestPath); err != nil {
			_ = os.Remove(tmpM)
			return nil, err
		}
		fsyncDir(outDir)
	}

	// Pre-verify every bundle exists & matches manifest SHA-256 before writing chunks.
	type verifiedInput struct {
		relpath string
		srcPath string
		size    int64
	}
	verifiedInputs := make([]verifiedInput, 0, len(manifest.Bundles))
	for _, entry := range manifest.Bundles {
		normRel, err := SafeRelPath(entry.Relpath)
		if err != nil {
			return nil, model.NewArchiveVerificationError(fmt.Sprintf("unsafe relpath in manifest: %v", err), err)
		}
		srcFile := filepath.Join(archiveRoot, filepath.FromSlash(normRel))
		fi, err := os.Stat(srcFile)
		if err != nil || !fi.Mode().IsRegular() {
			return nil, model.NewArchiveVerificationError(fmt.Sprintf("bundle listed in manifest is missing: %s", srcFile))
		}
		actualSHA, actualSize, err := sha256File(srcFile)
		if err != nil {
			return nil, err
		}
		if actualSHA != entry.SHA256 || actualSize != entry.Bytes {
			return nil, model.NewArchiveVerificationError(fmt.Sprintf("bundle integrity mismatch before export: %s", normRel))
		}
		verifiedInputs = append(verifiedInputs, verifiedInput{relpath: normRel, srcPath: srcFile, size: actualSize})
	}

	chunksMeta := make([]ExportChunkInfo, 0)
	partIdx := 0
	var curFile *os.File
	var curTW *tar.Writer
	var curTmpPath, curFinalPath string
	var curBytes int64
	var curBundles []string
	copyBuf := make([]byte, defaultChunkSize)

	cleanupCurrent := func() {
		if curTW != nil {
			_ = curTW.Close()
			curTW = nil
		}
		if curFile != nil {
			_ = curFile.Close()
			curFile = nil
		}
		if curTmpPath != "" {
			_ = os.Remove(curTmpPath)
			curTmpPath = ""
		}
	}

	openChunk := func() error {
		partIdx++
		fname := fmt.Sprintf("%s.part%03d.tar", batchID, partIdx)
		curFinalPath = filepath.Join(outDir, fname)
		curTmpPath = filepath.Join(outDir, fmt.Sprintf(".%s.tmp.%d.%s", fname, os.Getpid(), randHex(3)))
		f, err := os.OpenFile(curTmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		curFile = f
		curTW = tar.NewWriter(f)
		curBytes = 0
		curBundles = nil

		if partIdx == 1 {
			hdr := &tar.Header{
				Typeflag: tar.TypeReg,
				Name:     "manifest.json",
				Size:     int64(len(manifestBytes)),
				Mode:     0o644,
				ModTime:  time.Unix(manifest.CreatedAt/1000, 0).UTC(),
				Format:   tar.FormatPAX,
			}
			if err := curTW.WriteHeader(hdr); err != nil {
				return err
			}
			if _, err := curTW.Write(manifestBytes); err != nil {
				return err
			}
			curBytes += 1024 + ((int64(len(manifestBytes))+511)/512)*512
		}
		return nil
	}

	closeChunk := func() error {
		if curTW == nil || curFile == nil {
			return nil
		}
		if err := curTW.Close(); err != nil {
			return err
		}
		curTW = nil
		if err := curFile.Sync(); err != nil {
			return err
		}
		if err := curFile.Close(); err != nil {
			return err
		}
		curFile = nil
		if err := os.Rename(curTmpPath, curFinalPath); err != nil {
			return err
		}
		curTmpPath = ""
		fsyncDir(outDir)

		cSHA, cSize, err := sha256File(curFinalPath)
		if err != nil {
			return err
		}
		bCopy := make([]string, len(curBundles))
		copy(bCopy, curBundles)
		chunksMeta = append(chunksMeta, ExportChunkInfo{
			Part:     partIdx,
			Filename: filepath.Base(curFinalPath),
			Path:     curFinalPath,
			Bytes:    cSize,
			SHA256:   cSHA,
			Bundles:  bCopy,
		})
		curFinalPath = ""
		return nil
	}

	if len(verifiedInputs) == 0 {
		if err := openChunk(); err != nil {
			cleanupCurrent()
			return nil, err
		}
		if err := closeChunk(); err != nil {
			cleanupCurrent()
			return nil, err
		}
	} else {
		if err := openChunk(); err != nil {
			cleanupCurrent()
			return nil, err
		}
		for _, in := range verifiedInputs {
			estEntry := 1024 + ((in.size+511)/512)*512
			if len(curBundles) > 0 && curBytes+estEntry+1024 > splitBytes {
				if err := closeChunk(); err != nil {
					cleanupCurrent()
					return nil, err
				}
				if err := openChunk(); err != nil {
					cleanupCurrent()
					return nil, err
				}
			}
			fi, err := os.Stat(in.srcPath)
			if err != nil {
				cleanupCurrent()
				return nil, err
			}
			hdr := &tar.Header{
				Typeflag: tar.TypeReg,
				Name:     in.relpath,
				Size:     in.size,
				Mode:     0o644,
				ModTime:  fi.ModTime().UTC(),
				Format:   tar.FormatPAX,
			}
			if err := curTW.WriteHeader(hdr); err != nil {
				cleanupCurrent()
				return nil, err
			}
			srcF, err := os.Open(in.srcPath)
			if err != nil {
				cleanupCurrent()
				return nil, err
			}
			_, copyErr := io.CopyBuffer(curTW, srcF, copyBuf)
			_ = srcF.Close()
			if copyErr != nil {
				cleanupCurrent()
				return nil, copyErr
			}
			curBytes += estEntry
			curBundles = append(curBundles, in.relpath)
		}
		if err := closeChunk(); err != nil {
			cleanupCurrent()
			return nil, err
		}
	}

	var totalBytes int64
	for _, c := range chunksMeta {
		totalBytes += c.Bytes
	}
	return &ExportBatchResult{
		BatchID:      batchID,
		ManifestPath: outManifestPath,
		OutDir:       outDir,
		SplitGB:      splitGB,
		ChunkCount:   len(chunksMeta),
		Chunks:       chunksMeta,
		BundleCount:  len(verifiedInputs),
		TotalBytes:   totalBytes,
	}, nil
}

// ---------------------------------------------------------------------------
// 3. VerifyAndInstallBatch (`sdx-receipt/1`)
// ---------------------------------------------------------------------------

func stageTarSources(tarPaths []string, stageDir string) (map[string]string, error) {
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return nil, err
	}
	stageRoot, err := filepath.Abs(stageDir)
	if err != nil {
		return nil, err
	}
	if eval, err := filepath.EvalSymlinks(stageRoot); err == nil {
		stageRoot = eval
	}

	sorted := append([]string(nil), tarPaths...)
	sort.Strings(sorted)
	staged := make(map[string]string)
	copyBuf := make([]byte, defaultChunkSize)

	for _, tarP := range sorted {
		if err := func() error {
			f, err := os.Open(tarP)
			if err != nil {
				return model.NewArchiveCorruptError(fmt.Sprintf("cannot open transfer tar %s: %v", tarP, err), err)
			}
			defer f.Close()
			tr := tar.NewReader(f)
			for {
				hdr, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return model.NewArchiveCorruptError(fmt.Sprintf("corrupt transfer tar %s: %v", tarP, err), err)
				}
				if hdr.Typeflag == tar.TypeXGlobalHeader {
					continue
				}
				if isForbiddenTarType(hdr.Typeflag) {
					return model.NewArchiveCorruptError(fmt.Sprintf("refusing non-regular tar entry %q in transfer tar %s", hdr.Name, tarP))
				}
				if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
					continue
				}
				normName, err := SafeRelPath(hdr.Name)
				if err != nil {
					return model.NewArchiveCorruptError(fmt.Sprintf("unsafe path in transfer tar %s: %v", tarP, err), err)
				}
				if !strings.HasSuffix(normName, ".sdx") {
					continue
				}
				dest, err := safeExtractTarget(stageRoot, normName)
				if err != nil {
					return err
				}
				if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
					return err
				}
				outF, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
				if err != nil {
					return err
				}
				_, copyErr := io.CopyBuffer(outF, tr, copyBuf)
				closeErr := outF.Close()
				if copyErr != nil {
					return copyErr
				}
				if closeErr != nil {
					return closeErr
				}
				staged[normName] = dest
			}
			return nil
		}(); err != nil {
			return nil, err
		}
	}
	return staged, nil
}

// VerifyAndInstallBatch verifies transferred `.sdx` bundles (from a `.tar`
// file, a directory of `.tar` chunks, or a directory of `.sdx` files) against
// manifestPath via whole-file SHA-256 + deep VerifyBundle, atomically installs
// verified bundles into destArchiveRoot, emits a signed `sdx-receipt/1`
// receipt, and records `received_batch` in destArchiveRoot's ledger.
func VerifyAndInstallBatch(
	destArchiveRoot, manifestPath, sourcePath string,
	opts *InstallBatchOptions,
) (*TransferReceiptResult, error) {
	var opt InstallBatchOptions
	if opts != nil {
		opt = *opts
	}
	manifest, err := loadAndVerifyTransferManifest(manifestPath)
	if err != nil {
		return nil, err
	}

	destLabel := manifest.DestLabel
	if destLabel == "" {
		destLabel = filepath.Base(destArchiveRoot)
	}
	destMount, err := EnsureArchiveRoot(destArchiveRoot, &MountOptions{Label: destLabel})
	if err != nil {
		return nil, err
	}

	batchID := manifest.BatchID
	stagingDir := filepath.Join(destArchiveRoot, ".staging", fmt.Sprintf("recv-%s-%d-%s", batchID, os.Getpid(), randHex(3)))
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return nil, err
	}
	defer os.RemoveAll(stagingDir)

	stagedFromTar := make(map[string]string)
	directByBasename := make(map[string][]string)

	srcFI, statErr := os.Stat(sourcePath)
	if statErr == nil {
		if srcFI.Mode().IsRegular() && strings.ToLower(filepath.Ext(sourcePath)) == ".tar" {
			stagedFromTar, err = stageTarSources([]string{sourcePath}, filepath.Join(stagingDir, "tar"))
			if err != nil {
				return nil, err
			}
		} else if srcFI.IsDir() {
			entries, err := os.ReadDir(sourcePath)
			if err != nil {
				return nil, err
			}
			var tarFiles []string
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".tar") {
					tarFiles = append(tarFiles, filepath.Join(sourcePath, e.Name()))
				}
			}
			if len(tarFiles) > 0 {
				stagedFromTar, err = stageTarSources(tarFiles, filepath.Join(stagingDir, "tar"))
				if err != nil {
					return nil, err
				}
			}
			sdxPaths, err := walkSDXFiles(sourcePath)
			if err != nil {
				return nil, err
			}
			for _, p := range sdxPaths {
				b := filepath.Base(p)
				directByBasename[b] = append(directByBasename[b], p)
			}
		}
	}

	bundleResults := make([]ReceiptBundleEntry, 0, len(manifest.Bundles))
	verifiedNow := time.Now().UnixMilli()

	for _, entry := range manifest.Bundles {
		normRel, err := SafeRelPath(entry.Relpath)
		if err != nil {
			return nil, model.NewArchiveVerificationError(fmt.Sprintf("unsafe relpath in manifest: %v", err), err)
		}
		destFile := filepath.Join(destArchiveRoot, filepath.FromSlash(normRel))
		status := "missing"
		deduped := false
		errMsg := ""

		// Fast dedup check: already installed with matching SHA-256 & valid deep check.
		if dfi, err := os.Stat(destFile); err == nil && dfi.Mode().IsRegular() {
			curSHA, curBytes, err := sha256File(destFile)
			if err == nil && curSHA == entry.SHA256 && curBytes == entry.Bytes {
				if _, vErr := VerifyBundle(destFile, true); vErr == nil {
					status = "verified"
					deduped = true
				}
			}
		}

		if status != "verified" {
			var cand string
			if p, ok := stagedFromTar[normRel]; ok {
				cand = p
			} else if statErr == nil && srcFI.IsDir() {
				direct := filepath.Join(sourcePath, filepath.FromSlash(normRel))
				if dfi, err := os.Stat(direct); err == nil && dfi.Mode().IsRegular() {
					cand = direct
				}
			}
			if cand == "" {
				bname := path.Base(normRel)
				matches := directByBasename[bname]
				if len(matches) == 1 {
					cand = matches[0]
				} else if len(matches) > 1 {
					for _, mp := range matches {
						if sha, _, err := sha256File(mp); err == nil && sha == entry.SHA256 {
							cand = mp
							break
						}
					}
				}
			}

			if cand == "" {
				status = "missing"
				errMsg = fmt.Sprintf("bundle %s not found in %s", normRel, sourcePath)
			} else if cfi, err := os.Stat(cand); err != nil || !cfi.Mode().IsRegular() {
				status = "missing"
				errMsg = fmt.Sprintf("bundle %s not found in %s", normRel, sourcePath)
			} else {
				actualSHA, actualBytes, err := sha256File(cand)
				if err != nil {
					status = "corrupt"
					errMsg = err.Error()
				} else if actualSHA != entry.SHA256 || actualBytes != entry.Bytes {
					status = "mismatch"
					expShort := entry.SHA256
					if len(expShort) > 12 {
						expShort = expShort[:12]
					}
					actShort := actualSHA
					if len(actShort) > 12 {
						actShort = actShort[:12]
					}
					errMsg = fmt.Sprintf(
						"whole-file checksum/size mismatch: expected %s (%d B), got %s (%d B)",
						expShort, entry.Bytes, actShort, actualBytes,
					)
				} else {
					if _, vErr := VerifyBundle(cand, true); vErr != nil {
						status = "corrupt"
						errMsg = vErr.Error()
					} else {
						if err := copyFileAtomic(cand, destFile, filepath.Join(stagingDir, "install")); err != nil {
							return nil, err
						}
						status = "verified"
						deduped = false
					}
				}
			}
		}

		sids := entry.SessionIDs
		if sids == nil {
			sids = []string{}
		}
		bundleResults = append(bundleResults, ReceiptBundleEntry{
			Relpath:       normRel,
			Agent:         entry.Agent,
			ArchiveID:     entry.ArchiveID,
			RootSessionID: entry.RootSessionID,
			SessionIDs:    sids,
			SHA256:        entry.SHA256,
			Bytes:         entry.Bytes,
			Status:        status,
			Deduplicated:  deduped,
			Error:         errMsg,
		})
	}

	verifiedCount := 0
	for _, r := range bundleResults {
		if r.Status == "verified" {
			verifiedCount++
		}
	}
	failedCount := len(bundleResults) - verifiedCount

	verifierHost := opt.VerifierHost
	if verifierHost == "" {
		verifierHost, _ = os.Hostname()
	}
	effDestLabel := manifest.DestLabel
	if effDestLabel == "" {
		effDestLabel = destMount.Label
	}

	receipt := TransferReceipt{
		Schema:         TransferReceiptSchema,
		BatchID:        batchID,
		ManifestSHA256: manifest.ManifestSHA256,
		VerifiedAt:     verifiedNow,
		VerifierHost:   verifierHost,
		DestLabel:      effDestLabel,
		DestMountID:    destMount.MountID,
		AllVerified:    failedCount == 0,
		VerifiedCount:  verifiedCount,
		FailedCount:    failedCount,
		Bundles:        bundleResults,
	}

	recMapBytes, err := marshalCanonicalJSON(receipt, false)
	if err != nil {
		return nil, err
	}
	recMap, err := decodeJSONObjectUseNumber(recMapBytes)
	if err != nil {
		return nil, err
	}
	recSHA, err := canonicalDigestObject(recMap, "receipt_sha256")
	if err != nil {
		return nil, err
	}
	receipt.ReceiptSHA256 = recSHA

	receiptPath := opt.ReceiptOut
	if receiptPath == "" {
		receiptPath = filepath.Join(destArchiveRoot, "transfers", batchID+".receipt.json")
	}
	if err := writeJSONAtomic(receiptPath, receipt); err != nil {
		return nil, err
	}

	if verifiedCount > 0 {
		if err := AppendLedger(destArchiveRoot, map[string]any{
			"event":          "received_batch",
			"ts":             verifiedNow,
			"batch_id":       batchID,
			"verified_count": verifiedCount,
			"failed_count":   failedCount,
			"source_host":    manifest.SourceHost,
			"dest_mount_id":  destMount.MountID,
		}); err != nil {
			return nil, err
		}
	}

	return &TransferReceiptResult{
		TransferReceipt: receipt,
		ReceiptPath:     receiptPath,
	}, nil
}

// ---------------------------------------------------------------------------
// 4. VerifyReceiptForPurge (receipt-gated deletion + relocation stub ledger)
// ---------------------------------------------------------------------------

// VerifyReceiptForPurge validates a signed `sdx-receipt/1` (and optional
// manifest linkage), re-hashes EVERY verified local `.sdx` bundle BEFORE
// deleting any file, unlinks verified bundles (unless DryRun=true), prunes
// empty parent directories, and writes `moved_off_host` relocation stubs to
// `ledger.jsonl`.
func VerifyReceiptForPurge(archiveRoot, receiptPath string, opts *PurgeOptions) (*PurgeResult, error) {
	var opt PurgeOptions
	if opts != nil {
		opt = *opts
	}
	receipt, err := loadAndVerifyTransferReceipt(receiptPath)
	if err != nil {
		return nil, err
	}

	if opt.ManifestPath != "" {
		manifest, err := loadAndVerifyTransferManifest(opt.ManifestPath)
		if err != nil {
			return nil, err
		}
		if receipt.BatchID != manifest.BatchID || receipt.ManifestSHA256 != manifest.ManifestSHA256 {
			return nil, model.NewArchiveVerificationError(
				"receipt batch_id / manifest_sha256 does not match transfer manifest",
			)
		}
	}

	type purgeTarget struct {
		entry      ReceiptBundleEntry
		relpath    string
		localPath  string
		localBytes int64
	}
	var toPurge []purgeTarget
	skippedUnverified := make([]string, 0)
	alreadyMissing := make([]string, 0)

	// Pre-check pass: re-hash all existing verified local bundles BEFORE unlinking anything.
	for _, entry := range receipt.Bundles {
		normRel, err := SafeRelPath(entry.Relpath)
		if err != nil {
			return nil, model.NewArchiveVerificationError(fmt.Sprintf("unsafe relpath in receipt: %v", err), err)
		}
		if entry.Status != "verified" {
			skippedUnverified = append(skippedUnverified, normRel)
			continue
		}
		localPath := filepath.Join(archiveRoot, filepath.FromSlash(normRel))
		fi, err := os.Stat(localPath)
		if err != nil || !fi.Mode().IsRegular() {
			alreadyMissing = append(alreadyMissing, normRel)
			continue
		}
		localSHA, localBytes, err := sha256File(localPath)
		if err != nil {
			return nil, err
		}
		if localSHA != entry.SHA256 {
			lShort := localSHA
			if len(lShort) > 12 {
				lShort = lShort[:12]
			}
			eShort := entry.SHA256
			if len(eShort) > 12 {
				eShort = eShort[:12]
			}
			return nil, model.NewArchiveVerificationError(
				fmt.Sprintf("local bundle SHA-256 mismatch for %s: local=%s != receipt=%s; aborting purge", normRel, lShort, eShort),
			)
		}
		toPurge = append(toPurge, purgeTarget{
			entry:      entry,
			relpath:    normRel,
			localPath:  localPath,
			localBytes: localBytes,
		})
	}

	movedAt := time.Now().UnixMilli()
	purgedBundles := make([]string, 0, len(toPurge))
	purgedSessionIDs := make([]string, 0)
	var reclaimedBytes int64

	for _, item := range toPurge {
		sids := make([]string, 0, len(item.entry.SessionIDs)+1)
		seenSID := make(map[string]struct{})
		for _, s := range item.entry.SessionIDs {
			if s != "" {
				if _, ok := seenSID[s]; !ok {
					seenSID[s] = struct{}{}
					sids = append(sids, s)
				}
			}
		}
		agent := item.entry.Agent
		rootSID := item.entry.RootSessionID
		if len(sids) == 0 || agent == "" {
			if bMan, err := ReadManifest(item.localPath); err == nil {
				if agent == "" {
					agent = bMan.Agent
				}
				if rootSID == "" {
					rootSID = bMan.RootSessionID
				}
				if len(sids) == 0 {
					for _, s := range bMan.Sessions {
						if s.SessionID != "" {
							if _, ok := seenSID[s.SessionID]; !ok {
								seenSID[s.SessionID] = struct{}{}
								sids = append(sids, s.SessionID)
							}
						}
					}
				}
			}
		}
		if rootSID != "" {
			if _, ok := seenSID[rootSID]; !ok {
				sids = append([]string{rootSID}, sids...)
			}
		}

		if !opt.DryRun {
			if err := os.Remove(item.localPath); err != nil {
				return nil, err
			}
			pruneEmptyParents(item.localPath, archiveRoot)
			if err := RecordRelocationStub(archiveRoot, RelocationStub{
				Event:         "moved_off_host",
				TS:            movedAt,
				MovedAt:       movedAt,
				BatchID:       receipt.BatchID,
				Agent:         agent,
				RootSessionID: rootSID,
				SessionIDs:    sids,
				Relpath:       item.relpath,
				BundleSHA256:  item.entry.SHA256,
				Bytes:         item.localBytes,
				DestLabel:     receipt.DestLabel,
				MountID:       receipt.DestMountID,
				VerifierHost:  receipt.VerifierHost,
			}); err != nil {
				return nil, err
			}
		}

		purgedBundles = append(purgedBundles, item.relpath)
		purgedSessionIDs = append(purgedSessionIDs, sids...)
		reclaimedBytes += item.localBytes
	}

	return &PurgeResult{
		BatchID:                 receipt.BatchID,
		DryRun:                  opt.DryRun,
		DestLabel:               receipt.DestLabel,
		DestMountID:             receipt.DestMountID,
		PurgedCount:             len(purgedBundles),
		PurgedBundles:           purgedBundles,
		PurgedSessionIDs:        purgedSessionIDs,
		ReclaimedBytes:          reclaimedBytes,
		SkippedUnverified:       skippedUnverified,
		AlreadyMissing:          alreadyMissing,
		CompactIndexRecommended: !opt.DryRun && len(purgedBundles) > 0,
	}, nil
}
