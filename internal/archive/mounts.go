package archive

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/windviki/sessiondex/internal/model"
)

// Mount sentinel and audit ledger constants (matching Python mounts.py).
const (
	SentinelFilename = ".sessiondex-archive.json"
	LedgerFilename   = "ledger.jsonl"
	SentinelSchema   = "sdx-mount/1"
)

var ledgerProcessMu sync.Mutex

// MountOptions configures EnsureArchiveRoot and ProbeMount.
type MountOptions struct {
	MountID    string
	FallbackID string
	Label      string
	Removable  bool
	Primary    bool
}

// ScannedBundleInfo describes one `.sdx` bundle found on an online archive mount.
type ScannedBundleInfo struct {
	Mount               model.ArchiveMount
	Relpath             string
	Path                string
	BundleBytes         int64
	Manifest            *BundleManifest
	Agent               string
	RootSessionID       string
	CanonicalTreeSHA256 string
	ArchivedAt          int64
	TotalMessages       int
	SessionMap          map[string]ManifestSession
}

// RelocationStub represents a `moved_off_host` audit record in `ledger.jsonl`.
type RelocationStub struct {
	Event         string   `json:"event"`
	TS            int64    `json:"ts"`
	MovedAt       int64    `json:"moved_at"`
	BatchID       string   `json:"batch_id,omitempty"`
	Agent         string   `json:"agent"`
	RootSessionID string   `json:"root_session_id,omitempty"`
	SessionID     string   `json:"session_id,omitempty"`
	SessionIDs    []string `json:"session_ids,omitempty"`
	Relpath       string   `json:"relpath,omitempty"`
	BundleSHA256  string   `json:"bundle_sha256,omitempty"`
	Bytes         int64    `json:"bytes,omitempty"`
	DestLabel     string   `json:"dest_label"`
	MountID       string   `json:"mount_id"`
	VerifierHost  string   `json:"verifier_host,omitempty"`
}

// ToError converts a RelocationStub into a typed *model.ArchiveRelocatedError.
func (r RelocationStub) ToError() *model.ArchiveRelocatedError {
	sid := r.SessionID
	if sid == "" {
		sid = r.RootSessionID
	}
	return model.NewArchiveRelocatedError(r.Agent, sid, r.DestLabel, r.MovedAt, r.MountID, "")
}

// ExactDuplicateInfo records a duplicate bundle identified by DedupBundles.
type ExactDuplicateInfo struct {
	Agent               string `json:"agent"`
	RootSessionID       string `json:"root_session_id"`
	MountID             string `json:"mount_id"`
	Relpath             string `json:"relpath"`
	Path                string `json:"path"`
	Bytes               int64  `json:"bytes"`
	CanonicalTreeSHA256 string `json:"canonical_tree_sha256"`
	KeptMountID         string `json:"kept_mount_id"`
	KeptRelpath         string `json:"kept_relpath"`
	KeptPath            string `json:"kept_path"`
	Reason              string `json:"reason"`
}

// PrefixSupersededInfo records an older prefix snapshot superseded by a superset bundle.
type PrefixSupersededInfo struct {
	Agent                string `json:"agent"`
	RootSessionID        string `json:"root_session_id"`
	MountID              string `json:"mount_id"`
	Relpath              string `json:"relpath"`
	Path                 string `json:"path"`
	Bytes                int64  `json:"bytes"`
	MsgCount             int    `json:"msg_count"`
	SupersededByMountID  string `json:"superseded_by_mount_id"`
	SupersededByRelpath  string `json:"superseded_by_relpath"`
	SupersededByPath     string `json:"superseded_by_path"`
	SupersededByMsgCount int    `json:"superseded_by_msg_count"`
	Reason               string `json:"reason"`
}

// DivergedBundleRef identifies one surviving bundle inside a DivergedGroup.
type DivergedBundleRef struct {
	MountID             string `json:"mount_id"`
	Relpath             string `json:"relpath"`
	Path                string `json:"path"`
	MsgCount            int    `json:"msg_count"`
	CanonicalTreeSHA256 string `json:"canonical_tree_sha256"`
}

// DivergedGroup records multiple incompatible branches sharing (agent, root_session_id).
type DivergedGroup struct {
	Agent         string              `json:"agent"`
	RootSessionID string              `json:"root_session_id"`
	Bundles       []DivergedBundleRef `json:"bundles"`
}

// DedupResult is returned by DedupBundles.
type DedupResult struct {
	Apply            bool                   `json:"apply"`
	ScannedBundles   int                    `json:"scanned_bundles"`
	ExactDuplicates  []ExactDuplicateInfo   `json:"exact_duplicates"`
	PrefixSuperseded []PrefixSupersededInfo `json:"prefix_superseded"`
	DivergedGroups   []DivergedGroup        `json:"diverged_groups"`
	RemovedCount     int                    `json:"removed_count"`
	RemovedPaths     []string               `json:"removed_paths"`
	ReclaimedBytes   int64                  `json:"reclaimed_bytes"`
}

// ---------------------------------------------------------------------------
// Mount Sentinel & Probing
// ---------------------------------------------------------------------------

func expandUserPath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func readSentinelDict(sentinelPath string) map[string]any {
	fi, err := os.Stat(sentinelPath)
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	raw, err := os.ReadFile(sentinelPath)
	if err != nil {
		return nil
	}
	obj, err := decodeJSONObjectUseNumber(raw)
	if err != nil {
		return nil
	}
	if anyToString(obj["mount_id"]) == "" {
		return nil
	}
	return obj
}

func writeJSONAtomic(targetPath string, payload any) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := marshalCanonicalJSON(payload, true)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmpPath := filepath.Join(dir, fmt.Sprintf(".%s.tmp.%d.%s", filepath.Base(targetPath), os.Getpid(), randHex(4)))
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	fsyncDir(dir)
	return nil
}

// EnsureArchiveRoot idempotently initializes an archive root directory and its
// `.sessiondex-archive.json` (`sdx-mount/1`) sentinel.
func EnsureArchiveRoot(root string, opts *MountOptions) (model.ArchiveMount, error) {
	var opt MountOptions
	if opts != nil {
		opt = *opts
	}
	rootPath := expandUserPath(root)
	if err := os.MkdirAll(rootPath, 0o755); err != nil {
		return model.ArchiveMount{}, err
	}
	sentinelPath := filepath.Join(rootPath, SentinelFilename)
	existing := readSentinelDict(sentinelPath)

	var effID, effLabel string
	var effRemovable bool

	if existing != nil {
		existingID := anyToString(existing["mount_id"])
		existingLabel := anyToString(existing["label"])
		existingRemovable := anyToBool(existing["removable"], false)

		effID = opt.MountID
		if effID == "" {
			effID = existingID
		}
		effLabel = opt.Label
		if effLabel == "" {
			effLabel = existingLabel
			if effLabel == "" {
				effLabel = effID
			}
		}
		effRemovable = opt.Removable || existingRemovable

		if effID != existingID || effLabel != existingLabel || effRemovable != existingRemovable {
			updated := make(map[string]any, len(existing)+4)
			for k, v := range existing {
				updated[k] = v
			}
			updated["schema"] = SentinelSchema
			updated["mount_id"] = effID
			updated["label"] = effLabel
			updated["removable"] = effRemovable
			if err := writeJSONAtomic(sentinelPath, updated); err != nil {
				return model.ArchiveMount{}, err
			}
		}
	} else {
		baseName := opt.Label
		if baseName == "" {
			baseName = filepath.Base(rootPath)
		}
		if baseName == "" || baseName == "." || baseName == string(filepath.Separator) {
			baseName = "archive"
		}
		effID = opt.MountID
		if effID == "" {
			effID = fmt.Sprintf("%s-%s", SanitizeID(baseName, 24), randHex(4))
		}
		effLabel = opt.Label
		if effLabel == "" {
			b := filepath.Base(rootPath)
			if b != "" && b != "." && b != string(filepath.Separator) {
				effLabel = b
			} else {
				effLabel = effID
			}
		}
		effRemovable = opt.Removable
		sentinelDoc := map[string]any{
			"schema":     SentinelSchema,
			"mount_id":   effID,
			"label":      effLabel,
			"removable":  effRemovable,
			"created_at": time.Now().UnixMilli(),
		}
		if err := writeJSONAtomic(sentinelPath, sentinelDoc); err != nil {
			return model.ArchiveMount{}, err
		}
	}

	return model.ArchiveMount{
		MountID:   effID,
		Label:     effLabel,
		RootPath:  rootPath,
		Removable: effRemovable,
		Online:    true,
		Primary:   opt.Primary,
	}, nil
}

// ProbeMount inspects an archive root directory WITHOUT creating any directories
// or files. If the directory or `.sessiondex-archive.json` sentinel is absent,
// it cleanly returns an ArchiveMount with Online=false.
func ProbeMount(root string, opts *MountOptions) model.ArchiveMount {
	var opt MountOptions
	if opts != nil {
		opt = *opts
	}
	rootPath := expandUserPath(root)
	if fi, err := os.Stat(rootPath); err == nil && fi.IsDir() {
		if existing := readSentinelDict(filepath.Join(rootPath, SentinelFilename)); existing != nil {
			mid := anyToString(existing["mount_id"])
			effLabel := opt.Label
			if effLabel == "" {
				effLabel = anyToString(existing["label"])
			}
			if effLabel == "" {
				effLabel = mid
			}
			effRemovable := opt.Removable || anyToBool(existing["removable"], false)
			return model.ArchiveMount{
				MountID:   mid,
				Label:     effLabel,
				RootPath:  rootPath,
				Removable: effRemovable,
				Online:    true,
				Primary:   opt.Primary,
			}
		}
	}

	baseName := filepath.Base(rootPath)
	if baseName == "." || baseName == string(filepath.Separator) {
		baseName = ""
	}
	effID := opt.FallbackID
	if effID == "" {
		seed := opt.Label
		if seed == "" {
			seed = baseName
		}
		if seed == "" {
			seed = "offline"
		}
		effID = SanitizeID(seed, 32)
	}
	effLabel := opt.Label
	if effLabel == "" {
		effLabel = opt.FallbackID
	}
	if effLabel == "" {
		effLabel = baseName
	}
	if effLabel == "" {
		effLabel = effID
	}
	return model.ArchiveMount{
		MountID:   effID,
		Label:     effLabel,
		RootPath:  rootPath,
		Removable: opt.Removable,
		Online:    false,
		Primary:   opt.Primary,
	}
}

// ResolveBundlePath resolves `(mountID, relpath)` to a live filesystem path,
// re-verifying the sentinel file to catch hot-unplugged removable drives.
// Returns `*model.ArchiveOfflineError` if the mount is unknown, offline, or its
// sentinel is absent; returns an `os.ErrNotExist`-wrapped error if the mount is
// online but the bundle file is missing.
func ResolveBundlePath(mountID, relpath string, mounts map[string]model.ArchiveMount) (string, error) {
	normRel, err := SafeRelPath(relpath)
	if err != nil {
		return "", err
	}
	mount, ok := mounts[mountID]
	if !ok {
		return "", model.NewArchiveOfflineError(mountID, mountID, "", normRel, "")
	}
	if !mount.Online {
		return "", model.NewArchiveOfflineError(mount.MountID, mount.Label, mount.RootPath, normRel, "")
	}
	// Live sentinel check catches hot-unplugged removable drives.
	fi, err := os.Stat(filepath.Join(mount.RootPath, SentinelFilename))
	if err != nil || !fi.Mode().IsRegular() {
		return "", model.NewArchiveOfflineError(mount.MountID, mount.Label, mount.RootPath, normRel, "")
	}

	bundlePath := filepath.Join(mount.RootPath, filepath.FromSlash(normRel))
	bfi, err := os.Stat(bundlePath)
	if err != nil || !bfi.Mode().IsRegular() {
		return "", fmt.Errorf("%w: archive bundle not found on online mount %q: %s", os.ErrNotExist, mount.Label, bundlePath)
	}
	return bundlePath, nil
}

func walkSDXFiles(root string) ([]string, error) {
	fi, err := os.Stat(root)
	if err != nil || !fi.IsDir() {
		return nil, nil
	}
	var out []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (name == ".staging" || name == "transfers") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".sdx") {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// ScanMountBundles walks an online archive mount for valid `sdx/1` `.sdx`
// bundles (skipping `.staging`, `transfers`, and unreadable/corrupt bundles).
func ScanMountBundles(mount model.ArchiveMount) ([]ScannedBundleInfo, error) {
	if !mount.Online {
		return nil, nil
	}
	fi, err := os.Stat(filepath.Join(mount.RootPath, SentinelFilename))
	if err != nil || !fi.Mode().IsRegular() {
		return nil, nil
	}
	paths, err := walkSDXFiles(mount.RootPath)
	if err != nil {
		return nil, err
	}
	out := make([]ScannedBundleInfo, 0, len(paths))
	for _, bPath := range paths {
		manifest, err := ReadManifest(bPath)
		if err != nil || manifest.Schema != SDXSchema {
			continue
		}
		rel, err := filepath.Rel(mount.RootPath, bPath)
		if err != nil {
			continue
		}
		normRel, err := SafeRelPath(filepath.ToSlash(rel))
		if err != nil {
			continue
		}
		st, err := os.Stat(bPath)
		if err != nil {
			continue
		}
		sMap := make(map[string]ManifestSession, len(manifest.Sessions))
		totalMsgs := 0
		for _, s := range manifest.Sessions {
			if s.SessionID != "" {
				sMap[s.SessionID] = s
			}
			totalMsgs += s.MsgCount
		}
		out = append(out, ScannedBundleInfo{
			Mount:               mount,
			Relpath:             normRel,
			Path:                bPath,
			BundleBytes:         st.Size(),
			Manifest:            manifest,
			Agent:               strings.ToLower(strings.TrimSpace(manifest.Agent)),
			RootSessionID:       manifest.RootSessionID,
			CanonicalTreeSHA256: manifest.CanonicalTreeSHA256,
			ArchivedAt:          manifest.ArchivedAt,
			TotalMessages:       totalMsgs,
			SessionMap:          sMap,
		})
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Append-Only Audit Ledger (Cross-Platform File Locking)
// ---------------------------------------------------------------------------

// AppendLedger atomically appends one JSON event line to `<archiveRoot>/ledger.jsonl`
// protected by both an in-process mutex and an OS-level exclusive file lock.
func AppendLedger(archiveRoot string, event map[string]any) error {
	if err := os.MkdirAll(archiveRoot, 0o755); err != nil {
		return err
	}
	ledgerPath := filepath.Join(archiveRoot, LedgerFilename)

	record := make(map[string]any, len(event)+1)
	for k, v := range event {
		record[k] = v
	}
	if _, hasTS := record["ts"]; !hasTS {
		record["ts"] = time.Now().UnixMilli()
	}
	line, err := marshalCanonicalJSON(record, false)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	ledgerProcessMu.Lock()
	defer ledgerProcessMu.Unlock()

	f, err := os.OpenFile(ledgerPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	_ = lockFileExclusive(f)
	defer func() { _ = unlockFile(f) }()

	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	var prefix []byte
	if size > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], size-1); err == nil && last[0] != '\n' {
			prefix = []byte{'\n'}
		}
		if _, err := f.Seek(0, io.SeekEnd); err != nil {
			return err
		}
	}
	if len(prefix) > 0 {
		if _, err := f.Write(prefix); err != nil {
			return err
		}
	}
	if _, err := f.Write(line); err != nil {
		return err
	}
	return f.Sync()
}

// ReadLedger reads all valid JSON object events from `<archiveRoot>/ledger.jsonl`,
// resiliently skipping blank lines or partial/corrupt lines from interrupted writes.
func ReadLedger(archiveRoot string) ([]map[string]any, error) {
	ledgerPath := filepath.Join(archiveRoot, LedgerFilename)
	f, err := os.Open(ledgerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []map[string]any{}, nil
		}
		return nil, err
	}
	defer f.Close()

	events := make([]map[string]any, 0)
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		rawLine, readErr := reader.ReadBytes('\n')
		stripped := bytes.TrimSpace(rawLine)
		if len(stripped) > 0 {
			if obj, err := decodeJSONObjectUseNumber(stripped); err == nil {
				events = append(events, obj)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	return events, nil
}

// RecordRelocationStub appends a `moved_off_host` relocation stub to `<archiveRoot>/ledger.jsonl`.
func RecordRelocationStub(archiveRoot string, stub RelocationStub) error {
	now := time.Now().UnixMilli()
	ts := stub.TS
	if ts <= 0 {
		ts = stub.MovedAt
	}
	if ts <= 0 {
		ts = now
	}
	movedAt := stub.MovedAt
	if movedAt <= 0 {
		movedAt = ts
	}
	sids := stub.SessionIDs
	if sids == nil {
		sids = []string{}
	}
	ev := map[string]any{
		"event":           "moved_off_host",
		"ts":              ts,
		"moved_at":        movedAt,
		"batch_id":        stub.BatchID,
		"agent":           strings.ToLower(strings.TrimSpace(stub.Agent)),
		"root_session_id": stub.RootSessionID,
		"session_ids":     sids,
		"relpath":         stub.Relpath,
		"bundle_sha256":   stub.BundleSHA256,
		"bytes":           stub.Bytes,
		"dest_label":      stub.DestLabel,
		"mount_id":        stub.MountID,
		"verifier_host":   stub.VerifierHost,
	}
	if stub.SessionID != "" {
		ev["session_id"] = stub.SessionID
	}
	return AppendLedger(archiveRoot, ev)
}

// CheckRelocatedSession finds the latest `moved_off_host` ledger stub matching
// sessionID across archiveRoots (exact match or unambiguous prefix match,
// optionally filtered by agent). Returns (nil, nil) if not found or ambiguous.
func CheckRelocatedSession(archiveRoots []string, agent, sessionID string) (*RelocationStub, error) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil, nil
	}
	wantAgent := strings.ToLower(strings.TrimSpace(agent))
	if wantAgent == "auto" || wantAgent == "*" {
		wantAgent = ""
	}

	type matchKey struct {
		agent string
		sid   string
	}
	type matchVal struct {
		movedAt int64
		stub    RelocationStub
	}
	exactMatches := make(map[matchKey]matchVal)
	prefixMatches := make(map[matchKey]matchVal)

	for _, root := range archiveRoots {
		events, err := ReadLedger(root)
		if err != nil {
			continue
		}
		for _, ev := range events {
			if anyToString(ev["event"]) != "moved_off_host" {
				continue
			}
			evAgent := strings.ToLower(strings.TrimSpace(anyToString(ev["agent"])))
			if wantAgent != "" && evAgent != wantAgent {
				continue
			}

			candSet := make(map[string]struct{})
			var candSIDs []string
			addCand := func(s string) {
				if s == "" {
					return
				}
				if _, ok := candSet[s]; !ok {
					candSet[s] = struct{}{}
					candSIDs = append(candSIDs, s)
				}
			}
			if rawList, ok := ev["session_ids"].([]any); ok {
				for _, item := range rawList {
					addCand(anyToString(item))
				}
			}
			addCand(anyToString(ev["root_session_id"]))
			addCand(anyToString(ev["session_id"]))

			movedAt, _ := anyToInt64(ev["moved_at"])
			if movedAt <= 0 {
				movedAt, _ = anyToInt64(ev["ts"])
			}
			tsVal, _ := anyToInt64(ev["ts"])
			bytesVal, _ := anyToInt64(ev["bytes"])
			mountID := anyToString(ev["mount_id"])
			if mountID == "" {
				mountID = anyToString(ev["dest_mount_id"])
			}

			for _, cand := range candSIDs {
				makeStub := func() RelocationStub {
					return RelocationStub{
						Event:         "moved_off_host",
						TS:            tsVal,
						MovedAt:       movedAt,
						BatchID:       anyToString(ev["batch_id"]),
						Agent:         evAgent,
						RootSessionID: anyToString(ev["root_session_id"]),
						SessionID:     cand,
						SessionIDs:    candSIDs,
						Relpath:       anyToString(ev["relpath"]),
						BundleSHA256:  anyToString(ev["bundle_sha256"]),
						Bytes:         bytesVal,
						DestLabel:     anyToString(ev["dest_label"]),
						MountID:       mountID,
						VerifierHost:  anyToString(ev["verifier_host"]),
					}
				}
				if cand == sid {
					k := matchKey{agent: evAgent, sid: cand}
					if prev, ok := exactMatches[k]; !ok || movedAt >= prev.movedAt {
						exactMatches[k] = matchVal{movedAt: movedAt, stub: makeStub()}
					}
				} else if strings.HasPrefix(cand, sid) {
					k := matchKey{agent: evAgent, sid: cand}
					if prev, ok := prefixMatches[k]; !ok || movedAt >= prev.movedAt {
						prefixMatches[k] = matchVal{movedAt: movedAt, stub: makeStub()}
					}
				}
			}
		}
	}

	if len(exactMatches) > 0 {
		var best matchVal
		first := true
		for _, mv := range exactMatches {
			if first || mv.movedAt > best.movedAt ||
				(mv.movedAt == best.movedAt && (mv.stub.Agent < best.stub.Agent ||
					(mv.stub.Agent == best.stub.Agent && mv.stub.SessionID < best.stub.SessionID))) {
				best = mv
				first = false
			}
		}
		res := best.stub
		return &res, nil
	}
	if len(prefixMatches) == 1 {
		for _, mv := range prefixMatches {
			res := mv.stub
			return &res, nil
		}
	}
	return nil, nil
}

// ---------------------------------------------------------------------------
// DedupBundles (Exact Duplicates + Strict-Prefix Supersets; Diverged Preserved)
// ---------------------------------------------------------------------------

func canonicalMessageSignature(rawObj map[string]any) ([]byte, error) {
	sigObj := map[string]any{
		"seq":         rawObj["seq"],
		"role":        rawObj["role"],
		"ts_ms":       rawObj["ts_ms"],
		"model":       rawObj["model"],
		"subagent":    rawObj["subagent"],
		"subagent_id": rawObj["subagent_id"],
		"text":        rawObj["text"],
		"reasoning":   rawObj["reasoning"],
		"tools":       rawObj["tools"],
		"usage":       rawObj["usage"],
	}
	return marshalCanonicalJSON(sigObj, false)
}

func isStrictPrefix(older, newer ScannedBundleInfo) bool {
	if older.CanonicalTreeSHA256 == newer.CanonicalTreeSHA256 {
		return false
	}
	for sid, oldS := range older.SessionMap {
		newS, ok := newer.SessionMap[sid]
		if !ok || newS.MsgCount < oldS.MsgCount {
			return false
		}
	}
	if !(newer.TotalMessages > older.TotalMessages || len(newer.SessionMap) > len(older.SessionMap)) {
		return false
	}

	for sid, oldS := range older.SessionMap {
		newS := newer.SessionMap[sid]
		if oldS.CanonicalSHA256 == newS.CanonicalSHA256 {
			continue
		}
		if oldS.MsgCount == 0 {
			continue
		}
		oldMsgs, err := ReadCanonicalMessages(older.Path, oldS.Idx, nil)
		if err != nil || len(oldMsgs) < oldS.MsgCount {
			return false
		}
		newMsgs, err := ReadCanonicalMessages(newer.Path, newS.Idx, nil)
		if err != nil || len(newMsgs) < oldS.MsgCount {
			return false
		}
		for i := 0; i < oldS.MsgCount; i++ {
			oldSig, err1 := canonicalMessageSignature(oldMsgs[i].Raw)
			newSig, err2 := canonicalMessageSignature(newMsgs[i].Raw)
			if err1 != nil || err2 != nil || !bytes.Equal(oldSig, newSig) {
				return false
			}
		}
	}
	return true
}

func compareWinnerRank(a, b ScannedBundleInfo) int {
	// Lower rank wins (keep preferred mount / latest archive).
	aPrim, bPrim := 1, 1
	if a.Mount.Primary {
		aPrim = 0
	}
	if b.Mount.Primary {
		bPrim = 0
	}
	if aPrim != bPrim {
		return aPrim - bPrim
	}
	aRem, bRem := 0, 0
	if a.Mount.Removable {
		aRem = 1
	}
	if b.Mount.Removable {
		bRem = 1
	}
	if aRem != bRem {
		return aRem - bRem
	}
	if a.Mount.MountID != b.Mount.MountID {
		if a.Mount.MountID < b.Mount.MountID {
			return -1
		}
		return 1
	}
	if a.ArchivedAt != b.ArchivedAt {
		if a.ArchivedAt > b.ArchivedAt {
			return -1
		}
		return 1
	}
	if a.BundleBytes != b.BundleBytes {
		if a.BundleBytes > b.BundleBytes {
			return -1
		}
		return 1
	}
	if a.Relpath < b.Relpath {
		return -1
	}
	if a.Relpath > b.Relpath {
		return 1
	}
	return 0
}

func pruneEmptyParents(filePath, stopRoot string) {
	stopAbs, err := filepath.Abs(stopRoot)
	if err != nil {
		return
	}
	if eval, err := filepath.EvalSymlinks(stopAbs); err == nil {
		stopAbs = eval
	}
	cur := filepath.Dir(filePath)
	for {
		curAbs, err := filepath.Abs(cur)
		if err != nil {
			break
		}
		if eval, err := filepath.EvalSymlinks(curAbs); err == nil {
			curAbs = eval
		}
		if curAbs == stopAbs {
			break
		}
		rel, err := filepath.Rel(stopAbs, curAbs)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			break
		}
		if err := os.Remove(cur); err != nil {
			break
		}
		cur = filepath.Dir(cur)
	}
}

// DedupBundles identifies (and when apply=true removes) exact duplicate `.sdx`
// bundles and strict-prefix superseded snapshots deterministically across
// mounts, while always preserving diverged branches sharing (agent, root_session_id).
func DedupBundles(mounts []model.ArchiveMount, apply bool) (*DedupResult, error) {
	scanned := make([]ScannedBundleInfo, 0)
	for _, mount := range mounts {
		items, err := ScanMountBundles(mount)
		if err != nil {
			return nil, err
		}
		scanned = append(scanned, items...)
	}

	// Phase 1: Exact duplicates (same agent, root_session_id, canonical_tree_sha256)
	type exactKey struct {
		agent               string
		rootSessionID       string
		canonicalTreeSHA256 string
	}
	byExact := make(map[exactKey][]ScannedBundleInfo)
	for _, b := range scanned {
		k := exactKey{b.Agent, b.RootSessionID, b.CanonicalTreeSHA256}
		byExact[k] = append(byExact[k], b)
	}
	exactKeys := make([]exactKey, 0, len(byExact))
	for k := range byExact {
		exactKeys = append(exactKeys, k)
	}
	sort.Slice(exactKeys, func(i, j int) bool {
		if exactKeys[i].agent != exactKeys[j].agent {
			return exactKeys[i].agent < exactKeys[j].agent
		}
		if exactKeys[i].rootSessionID != exactKeys[j].rootSessionID {
			return exactKeys[i].rootSessionID < exactKeys[j].rootSessionID
		}
		return exactKeys[i].canonicalTreeSHA256 < exactKeys[j].canonicalTreeSHA256
	})

	type rootKey struct {
		agent         string
		rootSessionID string
	}
	survivorsByRoot := make(map[rootKey][]ScannedBundleInfo)
	exactDuplicates := make([]ExactDuplicateInfo, 0)
	type removalItem struct {
		victim ScannedBundleInfo
		reason string
		kept   ScannedBundleInfo
	}
	var toRemove []removalItem

	for _, k := range exactKeys {
		group := byExact[k]
		sort.Slice(group, func(i, j int) bool {
			return compareWinnerRank(group[i], group[j]) < 0
		})
		winner := group[0]
		rk := rootKey{winner.Agent, winner.RootSessionID}
		survivorsByRoot[rk] = append(survivorsByRoot[rk], winner)
		for _, dup := range group[1:] {
			exactDuplicates = append(exactDuplicates, ExactDuplicateInfo{
				Agent:               dup.Agent,
				RootSessionID:       dup.RootSessionID,
				MountID:             dup.Mount.MountID,
				Relpath:             dup.Relpath,
				Path:                dup.Path,
				Bytes:               dup.BundleBytes,
				CanonicalTreeSHA256: dup.CanonicalTreeSHA256,
				KeptMountID:         winner.Mount.MountID,
				KeptRelpath:         winner.Relpath,
				KeptPath:            winner.Path,
				Reason:              "exact_duplicate",
			})
			toRemove = append(toRemove, removalItem{victim: dup, reason: "exact_duplicate", kept: winner})
		}
	}

	// Phase 2: Strict-prefix superseded snapshots for same (agent, root_session_id)
	rootKeys := make([]rootKey, 0, len(survivorsByRoot))
	for rk := range survivorsByRoot {
		rootKeys = append(rootKeys, rk)
	}
	sort.Slice(rootKeys, func(i, j int) bool {
		if rootKeys[i].agent != rootKeys[j].agent {
			return rootKeys[i].agent < rootKeys[j].agent
		}
		return rootKeys[i].rootSessionID < rootKeys[j].rootSessionID
	})

	prefixSuperseded := make([]PrefixSupersededInfo, 0)
	divergedGroups := make([]DivergedGroup, 0)

	for _, rk := range rootKeys {
		group := survivorsByRoot[rk]
		if len(group) <= 1 {
			continue
		}
		sort.Slice(group, func(i, j int) bool {
			if group[i].TotalMessages != group[j].TotalMessages {
				return group[i].TotalMessages > group[j].TotalMessages
			}
			if len(group[i].SessionMap) != len(group[j].SessionMap) {
				return len(group[i].SessionMap) > len(group[j].SessionMap)
			}
			return compareWinnerRank(group[i], group[j]) < 0
		})

		supersededPaths := make(map[string]struct{})
		for i, cand := range group {
			for j := 0; j < i; j++ {
				sup := group[j]
				if _, already := supersededPaths[sup.Path]; already {
					continue
				}
				if isStrictPrefix(cand, sup) {
					supersededPaths[cand.Path] = struct{}{}
					prefixSuperseded = append(prefixSuperseded, PrefixSupersededInfo{
						Agent:                cand.Agent,
						RootSessionID:        cand.RootSessionID,
						MountID:              cand.Mount.MountID,
						Relpath:              cand.Relpath,
						Path:                 cand.Path,
						Bytes:                cand.BundleBytes,
						MsgCount:             cand.TotalMessages,
						SupersededByMountID:  sup.Mount.MountID,
						SupersededByRelpath:  sup.Relpath,
						SupersededByPath:     sup.Path,
						SupersededByMsgCount: sup.TotalMessages,
						Reason:               "prefix_superseded",
					})
					toRemove = append(toRemove, removalItem{victim: cand, reason: "prefix_superseded", kept: sup})
					break
				}
			}
		}

		remaining := make([]ScannedBundleInfo, 0, len(group))
		for _, b := range group {
			if _, sup := supersededPaths[b.Path]; !sup {
				remaining = append(remaining, b)
			}
		}
		if len(remaining) > 1 {
			refs := make([]DivergedBundleRef, len(remaining))
			for i, b := range remaining {
				refs[i] = DivergedBundleRef{
					MountID:             b.Mount.MountID,
					Relpath:             b.Relpath,
					Path:                b.Path,
					MsgCount:            b.TotalMessages,
					CanonicalTreeSHA256: b.CanonicalTreeSHA256,
				}
			}
			divergedGroups = append(divergedGroups, DivergedGroup{
				Agent:         rk.agent,
				RootSessionID: rk.rootSessionID,
				Bundles:       refs,
			})
		}
	}

	removedPaths := make([]string, 0)
	var reclaimedBytes int64
	if apply {
		nowMs := time.Now().UnixMilli()
		for _, item := range toRemove {
			fi, err := os.Stat(item.victim.Path)
			if err != nil || !fi.Mode().IsRegular() {
				continue
			}
			if err := os.Remove(item.victim.Path); err != nil {
				return nil, err
			}
			pruneEmptyParents(item.victim.Path, item.victim.Mount.RootPath)
			if err := AppendLedger(item.victim.Mount.RootPath, map[string]any{
				"event":           "dedup_removed",
				"ts":              nowMs,
				"reason":          item.reason,
				"agent":           item.victim.Agent,
				"root_session_id": item.victim.RootSessionID,
				"relpath":         item.victim.Relpath,
				"bytes":           item.victim.BundleBytes,
				"kept_mount_id":   item.kept.Mount.MountID,
				"kept_relpath":    item.kept.Relpath,
			}); err != nil {
				return nil, err
			}
			removedPaths = append(removedPaths, item.victim.Path)
			reclaimedBytes += item.victim.BundleBytes
		}
	}

	return &DedupResult{
		Apply:            apply,
		ScannedBundles:   len(scanned),
		ExactDuplicates:  exactDuplicates,
		PrefixSuperseded: prefixSuperseded,
		DivergedGroups:   divergedGroups,
		RemovedCount:     len(removedPaths),
		RemovedPaths:     removedPaths,
		ReclaimedBytes:   reclaimedBytes,
	}, nil
}
