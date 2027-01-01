package archive

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
)

// PackTransfer builds a signed `sdx-transfer/1` manifest for bundles in
// cfg.EffectiveArchiveDir() (or archiveRootOverride if non-empty).
func PackTransfer(cfg *config.Config, opts PackTransferOptions, archiveRootOverride ...string) (*TransferManifestResult, error) {
	root := ""
	if len(archiveRootOverride) > 0 && strings.TrimSpace(archiveRootOverride[0]) != "" {
		root = strings.TrimSpace(archiveRootOverride[0])
	} else if cfg != nil {
		root = cfg.EffectiveArchiveDir()
	}
	if root == "" {
		return nil, fmt.Errorf("archive root is required")
	}
	return PackTransferManifest(root, opts)
}

// ExportBatch packs manifest bundles from cfg.EffectiveArchiveDir() into
// uncompressed `.tar` chunks <= splitGB GiB.
func ExportBatch(cfg *config.Config, manifestPath, outDir string, splitGB float64, archiveRootOverride ...string) (*ExportBatchResult, error) {
	root := ""
	if len(archiveRootOverride) > 0 && strings.TrimSpace(archiveRootOverride[0]) != "" {
		root = strings.TrimSpace(archiveRootOverride[0])
	} else if cfg != nil {
		root = cfg.EffectiveArchiveDir()
	}
	if root == "" {
		return nil, fmt.Errorf("archive root is required")
	}
	return ExportBatchTarChunks(root, manifestPath, outDir, splitGB)
}

// ReceiveBatchOptions configures ReceiveBatch.
type ReceiveBatchOptions struct {
	InstallBatchOptions
	DestArchiveRoot string
	// RescanFn optionally runs a full archive rescan after installation instead
	// of incremental per-bundle indexing.
	RescanFn func() error
}

// ReceiveBatchResult extends TransferReceiptResult with index update counts.
type ReceiveBatchResult struct {
	TransferReceiptResult
	IndexedSessions int `json:"indexed_sessions"`
	IndexedMessages int `json:"indexed_messages"`
}

// ReceiveBatch verifies and atomically installs transferred `.sdx` bundles into
// the destination archive root, emits `sdx-receipt/1`, and (when idx != nil)
// indexes the newly verified bundles into idx.
func ReceiveBatch(
	idx *index.Index,
	cfg *config.Config,
	manifestPath, sourcePath string,
	opts *ReceiveBatchOptions,
) (*ReceiveBatchResult, error) {
	var opt ReceiveBatchOptions
	if opts != nil {
		opt = *opts
	}
	destRoot := strings.TrimSpace(opt.DestArchiveRoot)
	if destRoot == "" && cfg != nil {
		destRoot = cfg.EffectiveArchiveDir()
	}
	if destRoot == "" {
		return nil, fmt.Errorf("destination archive root is required")
	}

	receipt, err := VerifyAndInstallBatch(destRoot, manifestPath, sourcePath, &opt.InstallBatchOptions)
	if err != nil {
		return nil, err
	}

	out := &ReceiveBatchResult{TransferReceiptResult: *receipt}
	if opt.RescanFn != nil {
		if err := opt.RescanFn(); err != nil {
			return out, err
		}
		return out, nil
	}

	if idx == nil || receipt.VerifiedCount == 0 {
		return out, nil
	}

	destMount := ProbeMount(destRoot, &MountOptions{
		FallbackID: receipt.DestMountID,
		Label:      receipt.DestLabel,
		Primary:    true,
	})
	if err := idx.UpsertArchiveMount(destMount); err != nil {
		return out, fmt.Errorf("upsert destination archive mount: %w", err)
	}

	var msgOpts index.UpsertMessageOptions
	var thrArgs []int
	if cfg != nil {
		msgOpts.TextCap = cfg.ArchiveStoreExcerptCap
		msgOpts.ToolOutputCap = cfg.ArchiveIndexToolOutputCap
		thrArgs = []int{cfg.CacheMissThreshold}
	}

	for _, entry := range receipt.Bundles {
		if entry.Status != "verified" {
			continue
		}
		normRel, err := SafeRelPath(entry.Relpath)
		if err != nil {
			continue
		}
		bundlePath := filepath.Join(destRoot, filepath.FromSlash(normRel))
		st, err := os.Stat(bundlePath)
		if err != nil {
			continue
		}
		manifest, err := ReadManifest(bundlePath)
		if err != nil {
			continue
		}
		uri, err := MakeSDXURI(destMount.MountID, normRel)
		if err != nil {
			continue
		}
		agent := strings.ToLower(strings.TrimSpace(manifest.Agent))
		if agent == "" {
			agent = strings.ToLower(strings.TrimSpace(entry.Agent))
		}

		// Respect live-vs-archive & archive-vs-archive precedence before opening
		// the write transaction so a received bundle never clobbers a fresher
		// live session or richer existing archive.
		sessionsToIndex := make([]ManifestSession, 0, len(manifest.Sessions))
		for _, s := range manifest.Sessions {
			if s.SessionID == "" {
				continue
			}
			existing, _ := idx.GetSession(agent, s.SessionID)
			if existing != nil {
				if existing.Storage == "live" {
					if existing.LastTS > s.LastTS || existing.MsgCount > s.MsgCount {
						continue
					}
				} else if existing.ArchiveMount != destMount.MountID || existing.ArchiveRelpath != normRel {
					if existing.MsgCount > s.MsgCount || (existing.MsgCount == s.MsgCount && existing.LastTS > s.LastTS) {
						continue
					}
				}
			}
			sessionsToIndex = append(sessionsToIndex, s)
		}

		if err := idx.WithTx(context.Background(), func(tx *index.Tx) error {
			srowBySID := make(map[string]int64, len(sessionsToIndex))
			for _, s := range sessionsToIndex {
				meta := model.SessionMeta{
					Agent:           agent,
					SessionID:       s.SessionID,
					Title:           s.Title,
					Cwd:             s.Cwd,
					FilePath:        uri,
					FirstTS:         s.FirstTS,
					LastTS:          s.LastTS,
					Subagent:        s.Subagent,
					ParentSessionID: s.ParentSessionID,
					Sources:         []string{uri},
					Storage:         "archive",
					ArchiveMount:    destMount.MountID,
					ArchiveRelpath:  normRel,
					ArchivedAt:      manifest.ArchivedAt,
					SourceHost:      manifest.SourceHost,
					RootSessionID:   manifest.RootSessionID,
					ContentSHA256:   s.CanonicalSHA256,
				}
				srow, err := tx.UpsertSession(meta, true)
				if err != nil {
					return err
				}
				if _, err := tx.DeleteMessagesForSession(srow); err != nil {
					return err
				}
				srowBySID[s.SessionID] = srow
			}

			readOpts := &ReadMessagesOptions{
				Agent:   agent,
				MountID: destMount.MountID,
				Relpath: normRel,
			}
			for _, s := range sessionsToIndex {
				srow, ok := srowBySID[s.SessionID]
				if !ok {
					continue
				}
				if err := IterCanonicalMessages(bundlePath, s.Idx, readOpts, func(rec model.MessageRecord, _ map[string]any) error {
					if _, err := tx.UpsertMessage(rec, srow, msgOpts); err != nil {
						return err
					}
					out.IndexedMessages++
					return nil
				}); err != nil {
					return err
				}
				if err := tx.RefreshSessionStats(srow, thrArgs...); err != nil {
					return err
				}
				if err := tx.FillSessionTitle(srow); err != nil {
					return err
				}
				out.IndexedSessions++
			}

			rootSID := manifest.RootSessionID
			if rootSID == "" && len(manifest.Sessions) > 0 {
				rootSID = manifest.Sessions[0].SessionID
			}
			state := map[string]any{
				"schema":                SDXSchema,
				"archive_id":            manifest.ArchiveID,
				"sessions":              len(manifest.Sessions),
				"canonical_tree_sha256": manifest.CanonicalTreeSHA256,
			}
			return tx.SetSource(uri, agent, agent+":"+rootSID, st.Size(), st.ModTime().UnixNano(), state, "archive", destMount.MountID)
		}); err != nil {
			return out, fmt.Errorf("index received bundle %s: %w", normRel, err)
		}
	}

	_ = idx.MarkScan()
	return out, nil
}

// PurgeCloudOptions configures PurgeCloud.
type PurgeCloudOptions struct {
	PurgeOptions
	ArchiveRoot  string
	CompactIndex bool
}

// PurgeCloudResult extends PurgeResult with index deletion & compaction outcomes.
type PurgeCloudResult struct {
	PurgeResult
	IndexSessionsDeleted int64 `json:"index_sessions_deleted"`
	IndexCompacted       bool  `json:"index_compacted"`
}

// PurgeCloud verifies receiptPath against local bundles, unlinks verified `.sdx`
// files, appends `moved_off_host` stubs to ledger.jsonl, deletes purged archive
// session rows from idx, and optionally compacts idx.
func PurgeCloud(
	idx *index.Index,
	cfg *config.Config,
	receiptPath string,
	opts *PurgeCloudOptions,
) (*PurgeCloudResult, error) {
	var opt PurgeCloudOptions
	if opts != nil {
		opt = *opts
	}
	root := strings.TrimSpace(opt.ArchiveRoot)
	if root == "" && cfg != nil {
		root = cfg.EffectiveArchiveDir()
	}
	if root == "" {
		return nil, fmt.Errorf("archive root is required")
	}

	// Read receipt and pre-resolve per-bundle agent/session IDs (falling back
	// to bundle manifest.json while files still exist on disk) so index cleanup
	// works even for minimal receipts that omit agent or session_ids.
	receiptObj, err := loadAndVerifyTransferReceipt(receiptPath)
	if err != nil {
		return nil, err
	}
	srcMount := ProbeMount(root, nil)

	type resolvedBundleMeta struct {
		agent string
		sids  []string
	}
	resolvedByRel := make(map[string]resolvedBundleMeta, len(receiptObj.Bundles))
	for _, b := range receiptObj.Bundles {
		if b.Status != "verified" {
			continue
		}
		normRel, rerr := SafeRelPath(b.Relpath)
		if rerr != nil {
			continue
		}
		ag := strings.ToLower(strings.TrimSpace(b.Agent))
		var sids []string
		seen := make(map[string]struct{})
		addSID := func(s string) {
			if s == "" {
				return
			}
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				sids = append(sids, s)
			}
		}
		addSID(b.RootSessionID)
		for _, s := range b.SessionIDs {
			addSID(s)
		}
		if ag == "" || len(sids) == 0 {
			localPath := filepath.Join(root, filepath.FromSlash(normRel))
			if bMan, merr := ReadManifest(localPath); merr == nil && bMan != nil {
				if ag == "" {
					ag = strings.ToLower(strings.TrimSpace(bMan.Agent))
				}
				addSID(bMan.RootSessionID)
				for _, s := range bMan.Sessions {
					addSID(s.SessionID)
				}
			}
		}
		if ag != "" && len(sids) > 0 {
			resolvedByRel[normRel] = resolvedBundleMeta{agent: ag, sids: sids}
		}
	}

	purgeRes, err := VerifyReceiptForPurge(root, receiptPath, &opt.PurgeOptions)
	if err != nil {
		return nil, err
	}

	out := &PurgeCloudResult{PurgeResult: *purgeRes}
	if opt.DryRun || idx == nil || purgeRes.PurgedCount == 0 {
		return out, nil
	}

	sidsByAgent := make(map[string][]string)
	srcsByAgent := make(map[string][]string)
	for _, normRel := range purgeRes.PurgedBundles {
		meta, ok := resolvedByRel[normRel]
		if !ok || meta.agent == "" {
			continue
		}
		sidsByAgent[meta.agent] = append(sidsByAgent[meta.agent], meta.sids...)
		if srcMount.MountID != "" {
			if uri, err := MakeSDXURI(srcMount.MountID, normRel); err == nil {
				srcsByAgent[meta.agent] = append(srcsByAgent[meta.agent], uri)
			}
		}
	}

	for ag, sids := range sidsByAgent {
		deleted, err := idx.DeleteSessions(ag, sids, "archive", srcsByAgent[ag])
		if err != nil {
			return out, fmt.Errorf("delete purged archive sessions for %s: %w", ag, err)
		}
		out.IndexSessionsDeleted += deleted
	}

	if opt.CompactIndex {
		if err := idx.Compact(); err != nil {
			return out, fmt.Errorf("compact index after purge: %w", err)
		}
		out.IndexCompacted = true
	}
	return out, nil
}

// DedupArchives identifies (and when apply=true, removes) duplicate and
// strict-prefix superseded `.sdx` bundles across all configured archive mounts,
// pruning removed archive sources from idx when idx != nil.
func DedupArchives(idx *index.Index, cfg *config.Config, apply bool) (*DedupResult, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is required")
	}
	mounts := cfg.ResolvedArchiveMounts()
	res, err := DedupBundles(mounts, apply)
	if err != nil {
		return nil, err
	}
	if apply && idx != nil && (len(res.ExactDuplicates) > 0 || len(res.PrefixSuperseded) > 0) {
		onlineRoots := make(map[string]string)
		for _, m := range mounts {
			if m.Online && m.MountID != "" && m.RootPath != "" {
				onlineRoots[m.MountID] = m.RootPath
			}
		}
		if _, err := idx.PruneMissingSources(onlineRoots); err != nil {
			return res, fmt.Errorf("prune deduplicated archive sources: %w", err)
		}
	}
	return res, nil
}
