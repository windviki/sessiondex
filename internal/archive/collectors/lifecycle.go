package collectors

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/provider"
)

// ---------------------------------------------------------------------------
// High-Level Lifecycle Orchestrators (Plan / Run / Purge / Delete / Restore / Caches)
// ---------------------------------------------------------------------------

// PlanArchive discovers eligible session trees across the selected agents,
// applies age/cwd/size/native-archived/session filters, evaluates active-session
// safety guards, and optionally scans non-session cache advisories.
func PlanArchive(idx *index.Index, cfg *config.Config, opts PlanArchiveOptions) (*ArchivePlanResult, error) {
	archOpts := opts.Archive
	archivers, err := AllArchivers(cfg, opts.Agents...)
	if err != nil {
		return nil, err
	}

	nowMs := time.Now().UnixMilli()
	var cutoffTS *int64
	if opts.OlderThanDays != nil {
		c := nowMs - int64((*opts.OlderThanDays)*86400*1000)
		cutoffTS = &c
	}
	if opts.BeforeTS != nil {
		if cutoffTS == nil || *opts.BeforeTS < *cutoffTS {
			c := *opts.BeforeTS
			cutoffTS = &c
		}
	}

	var wantedIDs map[string]struct{}
	if len(opts.SessionIDs) > 0 {
		wantedIDs = make(map[string]struct{}, len(opts.SessionIDs))
		for _, sid := range opts.SessionIDs {
			s := strings.TrimSpace(sid)
			if s != "" {
				wantedIDs[s] = struct{}{}
			}
		}
		// If an index is available, also expand short prefixes/suffixes or child IDs.
		if idx != nil && len(wantedIDs) > 0 {
			wantAgent := ""
			if len(opts.Agents) == 1 {
				wantAgent = opts.Agents[0]
			}
			for _, rawSID := range opts.SessionIDs {
				row, rerr := idx.ResolveSession(wantAgent, rawSID)
				if rerr != nil || row == nil {
					continue
				}
				wantedIDs[row.SessionID] = struct{}{}
				if row.RootSessionID != "" {
					wantedIDs[row.RootSessionID] = struct{}{}
				}
				if row.ParentSessionID != "" {
					wantedIDs[row.ParentSessionID] = struct{}{}
				}
			}
		}
	}

	includeCaches := true
	if opts.IncludeCaches != nil {
		includeCaches = *opts.IncludeCaches
	}

	eligible := make([]ArchivePlanItem, 0)
	skippedActive := make([]ArchivePlanItem, 0)
	advisories := make([]CacheAdvisory, 0)

	for _, archiver := range archivers {
		discovered, derr := archiver.DiscoverTrees(archOpts, wantedIDs)
		if derr != nil {
			return nil, derr
		}
		archiver.BeginPlanBatch(archOpts)
		for i := range discovered {
			item := discovered[i]
			if wantedIDs != nil {
				if !planItemMatchesAny(item, wantedIDs) {
					continue
				}
			}
			if cutoffTS != nil {
				effTS := item.LastTS
				if effTS == 0 {
					effTS = item.FirstTS
				}
				if effTS <= 0 || effTS > *cutoffTS {
					continue
				}
			}
			if opts.CwdGlob != "" {
				if item.Cwd == "" || !cwdMatchesGlob(item.Cwd, opts.CwdGlob) {
					continue
				}
			}
			if opts.NativeArchivedOnly && !item.NativeArchived {
				continue
			}
			if opts.MinBytes > 0 && item.EstimatedBytes < opts.MinBytes {
				continue
			}

			reason := archiver.CheckActive(&item, archOpts)
			if reason != "" {
				item.ActiveReason = reason
				skippedActive = append(skippedActive, item)
			} else {
				item.ActiveReason = ""
				eligible = append(eligible, item)
			}
		}
		archiver.EndPlanBatch()

		if includeCaches {
			if advs, serr := archiver.ScanCaches(); serr == nil && len(advs) > 0 {
				advisories = append(advisories, advs...)
			}
		}
	}

	var totalEst, skippedBytes int64
	for _, it := range eligible {
		totalEst += it.EstimatedBytes
	}
	for _, it := range skippedActive {
		skippedBytes += it.EstimatedBytes
	}

	return &ArchivePlanResult{
		Items:               eligible,
		SkippedActive:       skippedActive,
		CacheAdvisories:     advisories,
		TotalEstimatedBytes: totalEst,
		SkippedBytes:        skippedBytes,
	}, nil
}

// RunArchive executes a two-phase lossless archive commit:
//
// Phase 1:
//   - Re-checks active guards before reading.
//   - Collects canonical sessions + verbatim raw entries -> atomic archive.WriteBundle.
//   - Independently runs archive.VerifyBundle(path, true) (deep checksum + stream check).
//   - When idx != nil, upserts the archive mount and performs zero-orphan
//     idx.RebindSessionToArchive for each indexed session in the bundle.
//   - Appends an `archived` audit event to `<archiveRoot>/ledger.jsonl`.
//
// Phase 2 (ONLY when opts.PurgeSource == true):
//   - Re-verifies bundle presence on disk, active guards, AND source fingerprints.
//   - Batch-calls archiver.PurgeTrees per agent (enabling single SQLite VACUUM INTO).
//   - Appends a `source_purged` audit event to `<archiveRoot>/ledger.jsonl`.
func RunArchive(idx *index.Index, cfg *config.Config, opts RunArchiveOptions) (*ArchiveRunResult, error) {
	archOpts := opts.Archive
	plan := opts.Plan
	if plan == nil {
		planOpts := opts.PlanOptions
		// Bidirectionally reconcile unset ArchiveOptions fields between
		// opts.Archive and opts.PlanOptions.Archive so callers may supply
		// options on either field without mismatch between plan & execution.
		if planOpts.Archive.ActiveGraceSeconds == nil && archOpts.ActiveGraceSeconds != nil {
			planOpts.Archive.ActiveGraceSeconds = archOpts.ActiveGraceSeconds
		} else if archOpts.ActiveGraceSeconds == nil && planOpts.Archive.ActiveGraceSeconds != nil {
			archOpts.ActiveGraceSeconds = planOpts.Archive.ActiveGraceSeconds
		}
		if planOpts.Archive.IncludeAntigravityDB || archOpts.IncludeAntigravityDB {
			planOpts.Archive.IncludeAntigravityDB = true
			archOpts.IncludeAntigravityDB = true
		}
		if planOpts.Archive.IncludeOpenCodeEvents || archOpts.IncludeOpenCodeEvents {
			planOpts.Archive.IncludeOpenCodeEvents = true
			archOpts.IncludeOpenCodeEvents = true
		}
		if planOpts.Archive.IncludeKimiServerEvents || archOpts.IncludeKimiServerEvents {
			planOpts.Archive.IncludeKimiServerEvents = true
			archOpts.IncludeKimiServerEvents = true
		}
		if planOpts.Archive.ForceOnlineSQLite || archOpts.ForceOnlineSQLite {
			planOpts.Archive.ForceOnlineSQLite = true
			archOpts.ForceOnlineSQLite = true
		}
		if planOpts.Archive.SourceHost == "" && archOpts.SourceHost != "" {
			planOpts.Archive.SourceHost = archOpts.SourceHost
		} else if archOpts.SourceHost == "" && planOpts.Archive.SourceHost != "" {
			archOpts.SourceHost = planOpts.Archive.SourceHost
		}
		if planOpts.Archive.FrameTargetKB == 0 && archOpts.FrameTargetKB != 0 {
			planOpts.Archive.FrameTargetKB = archOpts.FrameTargetKB
		} else if archOpts.FrameTargetKB == 0 && planOpts.Archive.FrameTargetKB != 0 {
			archOpts.FrameTargetKB = planOpts.Archive.FrameTargetKB
		}
		if planOpts.Archive.CompressionLevel == 0 && archOpts.CompressionLevel != 0 {
			planOpts.Archive.CompressionLevel = archOpts.CompressionLevel
		} else if archOpts.CompressionLevel == 0 && planOpts.Archive.CompressionLevel != 0 {
			archOpts.CompressionLevel = planOpts.Archive.CompressionLevel
		}
		var err error
		plan, err = PlanArchive(idx, cfg, planOpts)
		if err != nil {
			return nil, err
		}
	}

	archiveRoot := strings.TrimSpace(opts.ArchiveRoot)
	if archiveRoot == "" && cfg != nil {
		archiveRoot = cfg.EffectiveArchiveDir()
	}
	if archiveRoot == "" {
		return nil, model.NewArchiveError("archive root directory is required")
	}
	mount, err := archive.EnsureArchiveRoot(archiveRoot, nil)
	if err != nil {
		return nil, err
	}
	if idx != nil {
		_ = idx.UpsertArchiveMount(mount)
	}

	sourceHost := archOpts.SourceHost
	if sourceHost == "" {
		sourceHost, _ = os.Hostname()
	}
	batchID := fmt.Sprintf(
		"batch-%s-%s",
		time.Now().UTC().Format("20060102T150405Z"),
		randomHex(4),
	)

	archivedRecords := make([]ArchivedRecord, 0, len(plan.Items))
	skippedActive := make([]ArchiveSkipItem, 0)
	failed := make([]ArchiveFailureItem, 0)

	type verifiedPair struct {
		item   ArchivePlanItem
		result *archive.BundleWriteResult
	}
	verifiedByAgent := make(map[string][]verifiedPair)
	agentOrder := make([]string, 0)

	totalItems := len(plan.Items)
	for i := range plan.Items {
		item := plan.Items[i]
		if opts.Progress != nil {
			opts.Progress("archiving", i, totalItems, item)
		}
		archiver, aerr := GetArchiver(cfg, item.Agent)
		if aerr != nil {
			failed = append(failed, ArchiveFailureItem{
				Agent:         item.Agent,
				RootSessionID: item.RootSessionID,
				Error:         aerr.Error(),
			})
			continue
		}
		if reason := archiver.CheckActive(&item, archOpts); reason != "" {
			skippedActive = append(skippedActive, ArchiveSkipItem{
				Agent:         item.Agent,
				RootSessionID: item.RootSessionID,
				Reason:        reason,
			})
			continue
		}

		collected, cerr := archiver.CollectTree(&item, archOpts)
		if cerr != nil {
			failed = append(failed, ArchiveFailureItem{
				Agent:         item.Agent,
				RootSessionID: item.RootSessionID,
				Error:         cerr.Error(),
			})
			continue
		}

		writeRes, werr := archive.WriteBundle(
			archiveRoot,
			item.Agent,
			collected.Sessions,
			collected.RawEntries,
			&archive.WriteBundleOptions{
				SourceHost:        sourceHost,
				NativeArchived:    collected.NativeArchived,
				OrphanSubagent:    collected.OrphanSubagent,
				ExcludedRedundant: collected.ExcludedRedundant,
				IncludeNativeDB:   collected.IncludeNativeDB,
				Restorable:        archive.BoolPtr(collected.Restorable),
				RestoreSpec:       collected.RestoreSpec,
				CompressionLevel:  archOpts.EffectiveCompressionLevel(),
				FrameTargetKB:     archOpts.EffectiveFrameTargetKB(),
			},
		)
		if werr != nil {
			failed = append(failed, ArchiveFailureItem{
				Agent:         item.Agent,
				RootSessionID: item.RootSessionID,
				Error:         werr.Error(),
			})
			continue
		}

		// Independent deep read-back verification before committing ledger or purging.
		if _, verr := archive.VerifyBundle(writeRes.Path, true); verr != nil {
			failed = append(failed, ArchiveFailureItem{
				Agent:         item.Agent,
				RootSessionID: item.RootSessionID,
				Error:         verr.Error(),
			})
			continue
		}

		// Zero-orphan in-place rebinding when an index is provided.
		reboundAll := false
		if idx != nil && writeRes.Manifest != nil {
			reboundAll = rebindBundleInIndex(idx, mount, writeRes, sourceHost)
		}

		fpsJSON := make(map[string][2]int64, len(item.SourceFingerprints))
		for k, fp := range item.SourceFingerprints {
			fpsJSON[k] = [2]int64{fp.Size, fp.MtimeNS}
		}

		ledgerEntry := map[string]any{
			"event":                  "archived",
			"ts":                     time.Now().UnixMilli(),
			"batch_id":               batchID,
			"archive_id":             writeRes.ArchiveID,
			"agent":                  item.Agent,
			"root_session_id":        item.RootSessionID,
			"session_ids":            copyStrings(item.SessionIDs),
			"relpath":                writeRes.Relpath,
			"bundle_sha256":          writeRes.BundleSHA256,
			"canonical_tree_sha256":  writeRes.CanonicalTreeSHA256,
			"bundle_bytes":           writeRes.BundleBytes,
			"estimated_source_bytes": item.EstimatedBytes,
			"source_host":            sourceHost,
			"mount_id":               mount.MountID,
			"source_fingerprints":    fpsJSON,
		}
		if lerr := archive.AppendLedger(archiveRoot, ledgerEntry); lerr != nil {
			failed = append(failed, ArchiveFailureItem{
				ArchiveID:     writeRes.ArchiveID,
				Agent:         item.Agent,
				RootSessionID: item.RootSessionID,
				Error:         fmt.Sprintf("append ledger: %v", lerr),
			})
			continue
		}

		if _, exists := verifiedByAgent[item.Agent]; !exists {
			agentOrder = append(agentOrder, item.Agent)
		}
		verifiedByAgent[item.Agent] = append(verifiedByAgent[item.Agent], verifiedPair{
			item:   item,
			result: writeRes,
		})
		archivedRecords = append(archivedRecords, ArchivedRecord{
			ArchiveID:            writeRes.ArchiveID,
			Agent:                item.Agent,
			RootSessionID:        item.RootSessionID,
			SessionIDs:           copyStrings(item.SessionIDs),
			Path:                 writeRes.Path,
			Relpath:              writeRes.Relpath,
			BundleSHA256:         writeRes.BundleSHA256,
			CanonicalTreeSHA256:  writeRes.CanonicalTreeSHA256,
			BundleBytes:          writeRes.BundleBytes,
			EstimatedSourceBytes: item.EstimatedBytes,
			IndexRebound:         reboundAll,
		})
	}

	purgedRecords := make([]PurgeRecord, 0)
	purgeSkipped := make([]PurgeSkipItem, 0)
	purgeDetails := make(map[string]*PurgeAgentResult)

	if opts.PurgeSource && len(verifiedByAgent) > 0 {
		for _, agent := range agentOrder {
			pairs := verifiedByAgent[agent]
			archiver, aerr := GetArchiver(cfg, agent)
			if aerr != nil {
				continue
			}
			readyPairs := make([]verifiedPair, 0, len(pairs))
			for _, p := range pairs {
				if !isRegularFile(p.result.Path) {
					purgeSkipped = append(purgeSkipped, PurgeSkipItem{
						Agent:         agent,
						RootSessionID: p.item.RootSessionID,
						Reason:        "verified bundle missing before purge",
					})
					continue
				}
				if reason := archiver.CheckActive(&p.item, archOpts); reason != "" {
					purgeSkipped = append(purgeSkipped, PurgeSkipItem{
						Agent:         agent,
						RootSessionID: p.item.RootSessionID,
						Reason:        reason,
					})
					continue
				}
				if fpReason := VerifyFingerprintsUnchanged(p.item.SourceFingerprints); fpReason != "" {
					purgeSkipped = append(purgeSkipped, PurgeSkipItem{
						Agent:         agent,
						RootSessionID: p.item.RootSessionID,
						Reason:        fpReason,
					})
					continue
				}
				readyPairs = append(readyPairs, p)
			}
			if len(readyPairs) == 0 {
				continue
			}
			if opts.Progress != nil {
				opts.Progress("purging", 0, len(readyPairs), agent)
			}

			readyItems := make([]ArchivePlanItem, len(readyPairs))
			resByRoot := make(map[string]*archive.BundleWriteResult, len(readyPairs))
			itemByRoot := make(map[string]ArchivePlanItem, len(readyPairs))
			for j, rp := range readyPairs {
				readyItems[j] = rp.item
				resByRoot[rp.item.RootSessionID] = rp.result
				itemByRoot[rp.item.RootSessionID] = rp.item
			}

			agentPurge, perr := archiver.PurgeTrees(readyItems, archOpts)
			if perr != nil {
				if errors.Is(perr, model.ErrArchiveActiveSession) {
					for _, it := range readyItems {
						purgeSkipped = append(purgeSkipped, PurgeSkipItem{
							Agent:         agent,
							RootSessionID: it.RootSessionID,
							Reason:        perr.Error(),
						})
					}
					continue
				}
				for _, it := range readyItems {
					failed = append(failed, ArchiveFailureItem{
						Agent:         agent,
						RootSessionID: it.RootSessionID,
						Error:         perr.Error(),
					})
				}
				continue
			}

			if agentPurge == nil {
				agentPurge = &PurgeAgentResult{}
			}
			purgeDetails[agent] = agentPurge
			skippedRoots := make(map[string]bool, len(agentPurge.Skipped))
			for _, sk := range agentPurge.Skipped {
				skippedRoots[sk.RootSessionID] = true
				skCopy := sk
				if skCopy.Agent == "" {
					skCopy.Agent = agent
				}
				purgeSkipped = append(purgeSkipped, skCopy)
			}

			purgedRoots := agentPurge.PurgedRootIDs
			if purgedRoots == nil {
				for _, it := range readyItems {
					if !skippedRoots[it.RootSessionID] {
						purgedRoots = append(purgedRoots, it.RootSessionID)
					}
				}
			}

			for _, rootID := range purgedRoots {
				writeRes := resByRoot[rootID]
				item, ok := itemByRoot[rootID]
				if writeRes == nil || !ok {
					continue
				}
				_ = archive.AppendLedger(archiveRoot, map[string]any{
					"event":           "source_purged",
					"ts":              time.Now().UnixMilli(),
					"batch_id":        batchID,
					"archive_id":      writeRes.ArchiveID,
					"agent":           agent,
					"root_session_id": rootID,
					"session_ids":     copyStrings(item.SessionIDs),
					"relpath":         writeRes.Relpath,
					"bundle_sha256":   writeRes.BundleSHA256,
				})
				if idx != nil {
					_, _ = idx.ClearLiveSourcesForSessions(agent, item.SessionIDs)
				}
				purgedRecords = append(purgedRecords, PurgeRecord{
					ArchiveID:     writeRes.ArchiveID,
					Agent:         agent,
					RootSessionID: rootID,
					SessionIDs:    copyStrings(item.SessionIDs),
					Relpath:       writeRes.Relpath,
				})
			}
		}
	}

	var totalBundleBytes, totalSourceBytes int64
	for _, r := range archivedRecords {
		totalBundleBytes += r.BundleBytes
		totalSourceBytes += r.EstimatedSourceBytes
	}

	return &ArchiveRunResult{
		BatchID:          batchID,
		MountID:          mount.MountID,
		ArchiveRoot:      archiveRoot,
		Archived:         archivedRecords,
		ArchivedCount:    len(archivedRecords),
		SkippedActive:    skippedActive,
		Failed:           failed,
		PurgeSource:      opts.PurgeSource,
		Purged:           purgedRecords,
		PurgedCount:      len(purgedRecords),
		PurgeSkipped:     purgeSkipped,
		PurgeDetails:     purgeDetails,
		TotalBundleBytes: totalBundleBytes,
		TotalSourceBytes: totalSourceBytes,
	}, nil
}

// PurgeSourcesForBatch executes second-phase source purging for already-archived
// bundles recorded in `<archiveRoot>/ledger.jsonl`.
//
// Independently re-verifies every `.sdx` bundle on disk (SHA-256 + deep verify)
// AND re-checks active guards + saved source fingerprints before touching live data.
func PurgeSourcesForBatch(
	idx *index.Index,
	cfg *config.Config,
	batchID string,
	opts PurgeBatchOptions,
) (*PurgeBatchResult, error) {
	archOpts := opts.Archive
	archiveRoot := strings.TrimSpace(opts.ArchiveRoot)
	if archiveRoot == "" && cfg != nil {
		archiveRoot = cfg.EffectiveArchiveDir()
	}
	if archiveRoot == "" {
		return nil, model.NewArchiveError("archive root directory is required")
	}

	entries, err := archive.ReadLedger(archiveRoot)
	if err != nil {
		return nil, err
	}

	alreadyPurged := make(map[string]bool)
	for _, e := range entries {
		if strVal(e["event"]) == "source_purged" {
			if aid := strVal(e["archive_id"]); aid != "" {
				alreadyPurged[aid] = true
			}
		}
	}

	var wantedArchiveIDs map[string]bool
	if len(opts.ArchiveIDs) > 0 {
		wantedArchiveIDs = make(map[string]bool, len(opts.ArchiveIDs))
		for _, id := range opts.ArchiveIDs {
			if id != "" {
				wantedArchiveIDs[id] = true
			}
		}
	}

	var candidates []map[string]any
	for _, e := range entries {
		if strVal(e["event"]) != "archived" {
			continue
		}
		aid := strVal(e["archive_id"])
		if aid == "" || alreadyPurged[aid] {
			continue
		}
		if batchID != "" && strVal(e["batch_id"]) != batchID {
			continue
		}
		if wantedArchiveIDs != nil && !wantedArchiveIDs[aid] {
			continue
		}
		candidates = append(candidates, e)
	}

	purged := make([]PurgeRecord, 0)
	skipped := make([]PurgeSkipItem, 0)
	errList := make([]ArchiveFailureItem, 0)
	purgeDetails := make(map[string]*PurgeAgentResult)

	byAgent := make(map[string][]map[string]any)
	agentOrder := make([]string, 0)

	for _, entry := range candidates {
		agent := strVal(entry["agent"])
		aid := strVal(entry["archive_id"])
		rootSID := strVal(entry["root_session_id"])
		relpath := strVal(entry["relpath"])
		bundlePath := filepath.Join(archiveRoot, filepath.FromSlash(relpath))

		if !isRegularFile(bundlePath) {
			errList = append(errList, ArchiveFailureItem{
				ArchiveID:     aid,
				Agent:         agent,
				RootSessionID: rootSID,
				Error:         fmt.Sprintf("archive bundle not found: %s", bundlePath),
			})
			continue
		}
		expectedSHA := strVal(entry["bundle_sha256"])
		actualSHA, serr := FileSHA256(bundlePath)
		if serr != nil {
			errList = append(errList, ArchiveFailureItem{
				ArchiveID:     aid,
				Agent:         agent,
				RootSessionID: rootSID,
				Error:         fmt.Sprintf("cannot hash bundle: %v", serr),
			})
			continue
		}
		if expectedSHA != "" && actualSHA != expectedSHA {
			errList = append(errList, ArchiveFailureItem{
				ArchiveID:     aid,
				Agent:         agent,
				RootSessionID: rootSID,
				Error:         fmt.Sprintf("bundle SHA-256 mismatch (%s != %s)", actualSHA, expectedSHA),
			})
			continue
		}
		if _, verr := archive.VerifyBundle(bundlePath, true); verr != nil {
			errList = append(errList, ArchiveFailureItem{
				ArchiveID:     aid,
				Agent:         agent,
				RootSessionID: rootSID,
				Error:         fmt.Sprintf("bundle verification failed: %v", verr),
			})
			continue
		}
		if _, exists := byAgent[agent]; !exists {
			agentOrder = append(agentOrder, agent)
		}
		byAgent[agent] = append(byAgent[agent], entry)
	}

	for _, agent := range agentOrder {
		agentEntries := byAgent[agent]
		archiver, aerr := GetArchiver(cfg, agent)
		if aerr != nil {
			for _, e := range agentEntries {
				errList = append(errList, ArchiveFailureItem{
					ArchiveID:     strVal(e["archive_id"]),
					Agent:         agent,
					RootSessionID: strVal(e["root_session_id"]),
					Error:         aerr.Error(),
				})
			}
			continue
		}

		wantedRoots := make(map[string]struct{}, len(agentEntries))
		for _, e := range agentEntries {
			if r := strVal(e["root_session_id"]); r != "" {
				wantedRoots[r] = struct{}{}
			}
		}
		if len(wantedRoots) == 0 {
			wantedRoots = nil
		}

		discovered, derr := archiver.DiscoverTrees(archOpts, wantedRoots)
		if derr != nil {
			for _, e := range agentEntries {
				errList = append(errList, ArchiveFailureItem{
					ArchiveID:     strVal(e["archive_id"]),
					Agent:         agent,
					RootSessionID: strVal(e["root_session_id"]),
					Error:         derr.Error(),
				})
			}
			continue
		}

		liveByRoot := make(map[string]ArchivePlanItem, len(discovered))
		for _, it := range discovered {
			liveByRoot[it.RootSessionID] = it
		}

		readyItems := make([]ArchivePlanItem, 0, len(agentEntries))
		entryByRoot := make(map[string]map[string]any, len(agentEntries))

		for _, entry := range agentEntries {
			rootID := strVal(entry["root_session_id"])
			aid := strVal(entry["archive_id"])
			item, ok := liveByRoot[rootID]
			if !ok {
				skipped = append(skipped, PurgeSkipItem{
					ArchiveID:     aid,
					Agent:         agent,
					RootSessionID: rootID,
					Reason:        "live source already absent",
				})
				continue
			}
			if reason := archiver.CheckActive(&item, archOpts); reason != "" {
				skipped = append(skipped, PurgeSkipItem{
					ArchiveID:     aid,
					Agent:         agent,
					RootSessionID: rootID,
					Reason:        reason,
				})
				continue
			}
			if savedFPs := parseLedgerFingerprints(entry["source_fingerprints"]); len(savedFPs) > 0 {
				if fpReason := VerifyFingerprintsUnchanged(savedFPs); fpReason != "" {
					skipped = append(skipped, PurgeSkipItem{
						ArchiveID:     aid,
						Agent:         agent,
						RootSessionID: rootID,
						Reason:        fpReason,
					})
					continue
				}
			}
			readyItems = append(readyItems, item)
			entryByRoot[rootID] = entry
		}

		if len(readyItems) == 0 {
			continue
		}
		if opts.Progress != nil {
			opts.Progress("purging", 0, len(readyItems), agent)
		}

		agentPurge, perr := archiver.PurgeTrees(readyItems, archOpts)
		if perr != nil {
			if errors.Is(perr, model.ErrArchiveActiveSession) {
				for _, it := range readyItems {
					skipped = append(skipped, PurgeSkipItem{
						ArchiveID:     strVal(entryByRoot[it.RootSessionID]["archive_id"]),
						Agent:         agent,
						RootSessionID: it.RootSessionID,
						Reason:        perr.Error(),
					})
				}
				continue
			}
			for _, it := range readyItems {
				errList = append(errList, ArchiveFailureItem{
					ArchiveID:     strVal(entryByRoot[it.RootSessionID]["archive_id"]),
					Agent:         agent,
					RootSessionID: it.RootSessionID,
					Error:         perr.Error(),
				})
			}
			continue
		}

		if agentPurge == nil {
			agentPurge = &PurgeAgentResult{}
		}
		purgeDetails[agent] = agentPurge
		skippedRoots := make(map[string]bool, len(agentPurge.Skipped))
		for _, sk := range agentPurge.Skipped {
			skippedRoots[sk.RootSessionID] = true
			skCopy := sk
			if skCopy.Agent == "" {
				skCopy.Agent = agent
			}
			skipped = append(skipped, skCopy)
		}

		purgedRoots := agentPurge.PurgedRootIDs
		if purgedRoots == nil {
			for _, it := range readyItems {
				if !skippedRoots[it.RootSessionID] {
					purgedRoots = append(purgedRoots, it.RootSessionID)
				}
			}
		}

		for _, rootID := range purgedRoots {
			entry, ok := entryByRoot[rootID]
			if !ok {
				continue
			}
			sids := parseStringSlice(entry["session_ids"])
			if len(sids) == 0 {
				sids = []string{rootID}
			}
			_ = archive.AppendLedger(archiveRoot, map[string]any{
				"event":           "source_purged",
				"ts":              time.Now().UnixMilli(),
				"batch_id":        strVal(entry["batch_id"]),
				"archive_id":      strVal(entry["archive_id"]),
				"agent":           agent,
				"root_session_id": rootID,
				"session_ids":     sids,
				"relpath":         strVal(entry["relpath"]),
				"bundle_sha256":   strVal(entry["bundle_sha256"]),
			})
			if idx != nil {
				_, _ = idx.ClearLiveSourcesForSessions(agent, sids)
			}
			purged = append(purged, PurgeRecord{
				ArchiveID:     strVal(entry["archive_id"]),
				Agent:         agent,
				RootSessionID: rootID,
				SessionIDs:    sids,
				Relpath:       strVal(entry["relpath"]),
			})
		}
	}

	return &PurgeBatchResult{
		BatchID:      batchID,
		Purged:       purged,
		PurgedCount:  len(purged),
		Skipped:      skipped,
		Errors:       errList,
		PurgeDetails: purgeDetails,
	}, nil
}

// PlanDelete discovers and previews session trees eligible for permanent deletion
// across BOTH live agent storage and `.sdx` archive mounts.
func PlanDelete(idx *index.Index, cfg *config.Config, opts DeleteOptions) (*DeletePlanResult, error) {
	effScope, err := normalizeDeleteScope(opts.Scope)
	if err != nil {
		return nil, err
	}
	archOpts := opts.Archive
	archivers, err := AllArchivers(cfg, opts.Agents...)
	if err != nil {
		return nil, err
	}
	var wantAgents map[string]bool
	if len(opts.Agents) > 0 {
		wantAgents = make(map[string]bool, len(archivers))
		for _, a := range archivers {
			wantAgents[a.Agent()] = true
		}
	}

	nowMs := time.Now().UnixMilli()
	var cutoffTS *int64
	if opts.OlderThanDays != nil {
		c := nowMs - int64((*opts.OlderThanDays)*86400*1000)
		cutoffTS = &c
	}
	if opts.BeforeTS != nil {
		if cutoffTS == nil || *opts.BeforeTS < *cutoffTS {
			c := *opts.BeforeTS
			cutoffTS = &c
		}
	}

	var wantedIDs map[string]struct{}
	if len(opts.SessionIDs) > 0 {
		wantedIDs = make(map[string]struct{}, len(opts.SessionIDs))
		for _, s := range opts.SessionIDs {
			if s != "" {
				wantedIDs[s] = struct{}{}
			}
		}
	}
	if opts.BatchID != "" {
		batchSIDs := sessionIDsForBatch(cfg, opts.ArchiveRoot, opts.BatchID)
		if wantedIDs == nil {
			wantedIDs = batchSIDs
		} else {
			filtered := make(map[string]struct{})
			for s := range wantedIDs {
				if _, ok := batchSIDs[s]; ok {
					filtered[s] = struct{}{}
				}
			}
			wantedIDs = filtered
		}
		if len(wantedIDs) == 0 {
			return &DeletePlanResult{
				Scope:          effScope,
				Items:          []DeletePlanItem{},
				SkippedActive:  []DeletePlanItem{},
				OfflineBlocked: []DeletePlanItem{},
			}, nil
		}
	}

	var expandedWanted map[string]struct{}
	if wantedIDs != nil {
		expandedWanted = make(map[string]struct{}, len(wantedIDs))
		for s := range wantedIDs {
			expandedWanted[s] = struct{}{}
		}
	}

	type agentSID struct {
		agent string
		sid   string
	}
	indexedTargets := make(map[agentSID]*index.SessionRow)
	if wantedIDs != nil && idx != nil {
		singleAgent := ""
		if len(wantAgents) == 1 {
			for a := range wantAgents {
				singleAgent = a
			}
		}
		for sid := range wantedIDs {
			row, rerr := idx.ResolveSession(singleAgent, sid)
			if rerr != nil || row == nil {
				continue
			}
			if wantAgents != nil && !wantAgents[row.Agent] {
				continue
			}
			indexedTargets[agentSID{agent: row.Agent, sid: row.SessionID}] = row
			expandedWanted[row.SessionID] = struct{}{}
			if row.RootSessionID != "" {
				expandedWanted[row.RootSessionID] = struct{}{}
			}
			if row.ParentSessionID != "" {
				expandedWanted[row.ParentSessionID] = struct{}{}
			}
		}
	}

	merged := make(map[agentSID]*DeletePlanItem)
	sidToKey := make(map[agentSID]agentSID)

	registerKeys := func(key agentSID, item *DeletePlanItem) {
		item.syncDerived()
		merged[key] = item
		sidToKey[agentSID{agent: item.Agent, sid: item.RootSessionID}] = key
		for _, s := range item.SessionIDs {
			sidToKey[agentSID{agent: item.Agent, sid: s}] = key
		}
	}

	// 1. Discover live trees (always when scope includes live OR targeted lookup).
	if effScope == "all" || effScope == "live" || expandedWanted != nil {
		for _, archiver := range archivers {
			discovered, derr := archiver.DiscoverTrees(archOpts, expandedWanted)
			if derr != nil {
				return nil, derr
			}
			archiver.BeginPlanBatch(archOpts)
			for i := range discovered {
				it := discovered[i]
				if expandedWanted != nil && !planItemMatchesAny(it, expandedWanted) {
					continue
				}
				if opts.NativeArchivedOnly && !it.NativeArchived {
					continue
				}
				reason := archiver.CheckActive(&it, archOpts)
				it.ActiveReason = reason

				isChild := false
				if wantedIDs != nil {
					_, rootWanted := wantedIDs[it.RootSessionID]
					if !rootWanted {
						for _, s := range it.SessionIDs {
							if _, ok := wantedIDs[s]; ok {
								isChild = true
								break
							}
						}
					}
				}
				itCopy := it
				key := agentSID{agent: it.Agent, sid: it.RootSessionID}
				ditem := &DeletePlanItem{
					Agent:          it.Agent,
					RootSessionID:  it.RootSessionID,
					SessionIDs:     uniqueOrderedStrings(append([]string{it.RootSessionID}, it.SessionIDs...)),
					Title:          it.Title,
					Cwd:            it.Cwd,
					FirstTS:        it.FirstTS,
					LastTS:         it.LastTS,
					HasLive:        true,
					LiveBytes:      it.EstimatedBytes,
					ActiveReason:   reason,
					IsChildLookup:  isChild,
					ArchiveBundles: []ArchivedBundleRef{},
					LiveItem:       &itCopy,
				}
				registerKeys(key, ditem)
			}
			archiver.EndPlanBatch()
		}
	}

	// 2. Discover online `.sdx` archive bundles.
	var mounts []model.ArchiveMount
	if cfg != nil {
		mounts = cfg.ResolvedArchiveMounts()
	}
	onlineMountIDs := make(map[string]bool)
	var onlineMounts []model.ArchiveMount
	for _, m := range mounts {
		if m.Online {
			onlineMounts = append(onlineMounts, m)
			onlineMountIDs[m.MountID] = true
		}
	}

	if effScope == "all" || effScope == "archive" || expandedWanted != nil {
		for _, mount := range onlineMounts {
			if !isRegularFile(filepath.Join(mount.RootPath, archive.SentinelFilename)) {
				continue
			}
			for _, bPath := range walkMountSDXFiles(mount.RootPath) {
				manifest, merr := archive.ReadManifest(bPath)
				if merr != nil || manifest == nil || manifest.Schema != archive.SDXSchema {
					continue
				}
				ag := strings.ToLower(strings.TrimSpace(manifest.Agent))
				if ag == "" {
					continue
				}
				if wantAgents != nil && !wantAgents[ag] {
					continue
				}
				if opts.NativeArchivedOnly && !manifest.NativeArchived {
					continue
				}
				rootSID := manifest.RootSessionID
				var treeSIDs []string
				if rootSID != "" {
					treeSIDs = append(treeSIDs, rootSID)
				}
				for _, s := range manifest.Sessions {
					if s.SessionID != "" {
						treeSIDs = append(treeSIDs, s.SessionID)
					}
				}
				treeSIDs = uniqueOrderedStrings(treeSIDs)
				if rootSID == "" && len(treeSIDs) > 0 {
					rootSID = treeSIDs[0]
				}
				if rootSID == "" {
					continue
				}
				if expandedWanted != nil {
					matched := false
					if _, ok := expandedWanted[rootSID]; ok {
						matched = true
					} else {
						for _, s := range treeSIDs {
							if _, ok := expandedWanted[s]; ok {
								matched = true
								break
							}
						}
					}
					if !matched {
						continue
					}
				}

				rel, rerr := filepath.Rel(mount.RootPath, bPath)
				if rerr != nil {
					continue
				}
				normRel, serr := archive.SafeRelPath(filepath.ToSlash(rel))
				if serr != nil {
					continue
				}
				var bSize int64
				if st, stErr := os.Stat(bPath); stErr == nil {
					bSize = st.Size()
				}
				mountLabel := mount.Label
				if mountLabel == "" {
					mountLabel = mount.MountID
				}
				bRef := ArchivedBundleRef{
					MountID:       mount.MountID,
					MountLabel:    mountLabel,
					MountRoot:     mount.RootPath,
					Relpath:       normRel,
					Path:          bPath,
					ArchiveID:     manifest.ArchiveID,
					RootSessionID: rootSID,
					SessionIDs:    copyStrings(treeSIDs),
					BundleBytes:   bSize,
					ArchivedAt:    manifest.ArchivedAt,
					Restorable:    manifest.RawSummary.Restorable,
					Online:        true,
				}

				var bTitle, bCwd string
				var bFirst, bLast int64
				if len(manifest.Sessions) > 0 {
					rootSess := manifest.Sessions[0]
					for _, s := range manifest.Sessions {
						if s.SessionID == rootSID {
							rootSess = s
							break
						}
					}
					bTitle = rootSess.Title
					bCwd = rootSess.Cwd
					for _, s := range manifest.Sessions {
						if s.FirstTS > 0 && (bFirst == 0 || s.FirstTS < bFirst) {
							bFirst = s.FirstTS
						}
						if s.LastTS > bLast {
							bLast = s.LastTS
						}
					}
				}

				isChild := false
				if wantedIDs != nil {
					if _, rootWanted := wantedIDs[rootSID]; !rootWanted {
						for _, s := range treeSIDs {
							if _, ok := wantedIDs[s]; ok {
								isChild = true
								break
							}
						}
					}
				}

				existingKey, hasExisting := sidToKey[agentSID{agent: ag, sid: rootSID}]
				if !hasExisting {
					for _, s := range treeSIDs {
						if k, ok := sidToKey[agentSID{agent: ag, sid: s}]; ok {
							existingKey = k
							hasExisting = true
							break
						}
					}
				}

				if hasExisting {
					ditem := merged[existingKey]
					ditem.HasArchive = true
					ditem.ArchiveBytes += bSize
					ditem.ArchiveBundles = append(ditem.ArchiveBundles, bRef)
					ditem.SessionIDs = uniqueOrderedStrings(append(ditem.SessionIDs, treeSIDs...))
					if ditem.Title == "" && bTitle != "" {
						ditem.Title = bTitle
					}
					if ditem.Cwd == "" && bCwd != "" {
						ditem.Cwd = bCwd
					}
					if bFirst > 0 && (ditem.FirstTS == 0 || bFirst < ditem.FirstTS) {
						ditem.FirstTS = bFirst
					}
					if bLast > ditem.LastTS {
						ditem.LastTS = bLast
					}
					if isChild {
						ditem.IsChildLookup = true
					}
					registerKeys(existingKey, ditem)
				} else {
					key := agentSID{agent: ag, sid: rootSID}
					ditem := &DeletePlanItem{
						Agent:          ag,
						RootSessionID:  rootSID,
						SessionIDs:     treeSIDs,
						Title:          bTitle,
						Cwd:            bCwd,
						FirstTS:        bFirst,
						LastTS:         bLast,
						HasArchive:     true,
						ArchiveBytes:   bSize,
						IsChildLookup:  isChild,
						ArchiveBundles: []ArchivedBundleRef{bRef},
					}
					registerKeys(key, ditem)
				}
			}
		}
	}

	// 3. Check index for offline archived targets OR stale live index entries.
	if idx != nil && len(indexedTargets) > 0 {
		mountsByIDCfg := make(map[string]model.ArchiveMount, len(mounts))
		for _, m := range mounts {
			mountsByIDCfg[m.MountID] = m
		}
		for k, row := range indexedTargets {
			ag, rsid := k.agent, k.sid
			existingKey, hasExisting := sidToKey[agentSID{agent: ag, sid: rsid}]
			rowStorage := row.Storage
			if rowStorage == "" {
				rowStorage = "live"
			}
			if rowStorage == "archive" {
				mid := row.ArchiveMount
				isOffline := mid != "" && !onlineMountIDs[mid]
				if isOffline {
					mInfo, _ := idx.GetArchiveMount(mid)
					mCfg, hasMCfg := mountsByIDCfg[mid]
					mLabel := mid
					if mInfo != nil && mInfo.Label != "" {
						mLabel = mInfo.Label
					} else if hasMCfg && mCfg.Label != "" {
						mLabel = mCfg.Label
					}
					mRoot := ""
					if mInfo != nil && mInfo.RootPath != "" {
						mRoot = mInfo.RootPath
					} else if hasMCfg {
						mRoot = mCfg.RootPath
					}

					if hasExisting {
						ditem := merged[existingKey]
						ditem.HasArchive = true
						ditem.ArchiveOffline = true
						ditem.OfflineMountID = mid
						ditem.OfflineMountLabel = mLabel
						ditem.OfflineMountPath = mRoot
					} else {
						rootID := row.RootSessionID
						if rootID == "" {
							rootID = rsid
						}
						sibSIDs := []string{rootID, rsid}
						if rdb := idx.ReadConn(); rdb != nil {
							sRows, qerr := rdb.Query(
								"SELECT session_id FROM sessions WHERE agent=? AND storage='archive' AND archive_mount=? AND archive_relpath=?",
								ag, mid, row.ArchiveRelpath,
							)
							if qerr == nil {
								for sRows.Next() {
									var s string
									if sRows.Scan(&s) == nil && s != "" {
										sibSIDs = append(sibSIDs, s)
									}
								}
								_ = sRows.Close()
							}
						}
						sibSIDs = uniqueOrderedStrings(sibSIDs)
						key := agentSID{agent: ag, sid: rootID}
						ditem := &DeletePlanItem{
							Agent:             ag,
							RootSessionID:     rootID,
							SessionIDs:        sibSIDs,
							Title:             row.Title,
							Cwd:               row.Cwd,
							FirstTS:           row.FirstTS,
							LastTS:            row.LastTS,
							HasArchive:        true,
							ArchiveOffline:    true,
							OfflineMountID:    mid,
							OfflineMountLabel: mLabel,
							OfflineMountPath:  mRoot,
							IsChildLookup:     rsid != rootID,
							ArchiveBundles:    []ArchivedBundleRef{},
						}
						registerKeys(key, ditem)
					}
				}
			} else if !hasExisting {
				// Indexed live session whose files no longer exist on disk -> stale index entry.
				key := agentSID{agent: ag, sid: rsid}
				ditem := &DeletePlanItem{
					Agent:          ag,
					RootSessionID:  rsid,
					SessionIDs:     []string{rsid},
					Title:          row.Title,
					Cwd:            row.Cwd,
					FirstTS:        row.FirstTS,
					LastTS:         row.LastTS,
					StaleIndexOnly: true,
					ArchiveBundles: []ArchivedBundleRef{},
				}
				registerKeys(key, ditem)
			}
		}
	}

	// 4. Apply common filters and partition into eligible / skipped_active / offline_blocked.
	keys := make([]agentSID, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].agent != keys[j].agent {
			return keys[i].agent < keys[j].agent
		}
		return keys[i].sid < keys[j].sid
	})

	eligible := make([]DeletePlanItem, 0)
	skippedActive := make([]DeletePlanItem, 0)
	offlineBlocked := make([]DeletePlanItem, 0)

	for _, k := range keys {
		it := merged[k]
		it.syncDerived()
		if effScope == "live" && !(it.HasLive || it.StaleIndexOnly) {
			continue
		}
		if effScope == "archive" && !(it.HasArchive || it.ArchiveOffline) {
			continue
		}
		if cutoffTS != nil {
			effTS := it.LastTS
			if effTS == 0 {
				effTS = it.FirstTS
			}
			if effTS <= 0 || effTS > *cutoffTS {
				continue
			}
		}
		if opts.CwdGlob != "" {
			if it.Cwd == "" || !cwdMatchesGlob(it.Cwd, opts.CwdGlob) {
				continue
			}
		}
		scopedBytes := it.TotalBytes
		if effScope == "live" {
			scopedBytes = it.LiveBytes
		} else if effScope == "archive" {
			scopedBytes = it.ArchiveBytes
		}
		if opts.MinBytes > 0 && scopedBytes < opts.MinBytes {
			continue
		}

		if (effScope == "all" || effScope == "live") && it.HasLive && it.ActiveReason != "" {
			skippedActive = append(skippedActive, *it)
			continue
		}
		if (effScope == "all" || effScope == "archive") && it.ArchiveOffline {
			offlineBlocked = append(offlineBlocked, *it)
			continue
		}
		eligible = append(eligible, *it)
	}

	var totLive, totArch, skippedBytes int64
	if effScope == "all" || effScope == "live" {
		for _, i := range eligible {
			if i.HasLive {
				totLive += i.LiveBytes
			}
		}
	}
	if effScope == "all" || effScope == "archive" {
		for _, i := range eligible {
			if i.HasArchive {
				totArch += i.ArchiveBytes
			}
		}
	}
	for _, i := range skippedActive {
		if effScope == "live" {
			skippedBytes += i.LiveBytes
		} else {
			skippedBytes += i.TotalBytes
		}
	}

	return &DeletePlanResult{
		Scope:             effScope,
		Items:             eligible,
		SkippedActive:     skippedActive,
		OfflineBlocked:    offlineBlocked,
		TotalLiveBytes:    totLive,
		TotalArchiveBytes: totArch,
		TotalBytes:        totLive + totArch,
		SkippedBytes:      skippedBytes,
	}, nil
}

// DeleteSessions permanently deletes live and/or archived session trees.
//
// When opts.DryRun is true, returns the computed preview without mutating disk,
// ledger, or index. When opts.CompactIndex is true and idx != nil, compacts the
// SQLite index after deleting sessions.
func DeleteSessions(idx *index.Index, cfg *config.Config, opts DeleteOptions) (*DeleteResult, error) {
	plan := opts.Plan
	if plan == nil {
		var err error
		plan, err = PlanDelete(idx, cfg, opts)
		if err != nil {
			return nil, err
		}
	}
	scope, err := normalizeDeleteScope(plan.Scope)
	if err != nil {
		return nil, err
	}

	skippedActive := make([]ArchiveSkipItem, 0, len(plan.SkippedActive))
	for _, it := range plan.SkippedActive {
		skippedActive = append(skippedActive, ArchiveSkipItem{
			Agent:         it.Agent,
			RootSessionID: it.RootSessionID,
			Reason:        it.ActiveReason,
		})
	}
	offlineBlocked := make([]OfflineBlockedItem, 0, len(plan.OfflineBlocked))
	for _, it := range plan.OfflineBlocked {
		offlineBlocked = append(offlineBlocked, OfflineBlockedItem{
			Agent:         it.Agent,
			RootSessionID: it.RootSessionID,
			MountID:       it.OfflineMountID,
			Label:         it.OfflineMountLabel,
			RootPath:      it.OfflineMountPath,
		})
	}

	if opts.DryRun {
		return &DeleteResult{
			DryRun:         true,
			Scope:          scope,
			Plan:           plan,
			Deleted:        []DeletedRecord{},
			SkippedActive:  skippedActive,
			OfflineBlocked: offlineBlocked,
			Errors:         []ArchiveFailureItem{},
			LiveDetails:    map[string]*PurgeAgentResult{},
		}, nil
	}

	archOpts := opts.Archive
	deletedRecords := make([]DeletedRecord, 0, len(plan.Items))
	errList := make([]ArchiveFailureItem, 0)
	liveDetails := make(map[string]*PurgeAgentResult)

	type agentRoot struct {
		agent string
		root  string
	}
	livePurgedKeys := make(map[agentRoot]bool)
	liveFailedKeys := make(map[agentRoot]bool)

	// Phase A: Batch-delete live agent sources.
	if scope == "all" || scope == "live" {
		byAgent := make(map[string][]DeletePlanItem)
		agentOrder := make([]string, 0)
		for _, it := range plan.Items {
			if it.HasLive && it.LiveItem != nil {
				if _, exists := byAgent[it.Agent]; !exists {
					agentOrder = append(agentOrder, it.Agent)
				}
				byAgent[it.Agent] = append(byAgent[it.Agent], it)
			}
		}

		for _, agent := range agentOrder {
			items := byAgent[agent]
			archiver, aerr := GetArchiver(cfg, agent)
			if aerr != nil {
				for _, it := range items {
					errList = append(errList, ArchiveFailureItem{
						Agent:         agent,
						RootSessionID: it.RootSessionID,
						Error:         aerr.Error(),
					})
					liveFailedKeys[agentRoot{agent: agent, root: it.RootSessionID}] = true
				}
				continue
			}

			readyItems := make([]ArchivePlanItem, 0, len(items))
			for _, it := range items {
				if reason := archiver.CheckActive(it.LiveItem, archOpts); reason != "" {
					skippedActive = append(skippedActive, ArchiveSkipItem{
						Agent:         agent,
						RootSessionID: it.RootSessionID,
						Reason:        reason,
					})
					liveFailedKeys[agentRoot{agent: agent, root: it.RootSessionID}] = true
					continue
				}
				if fpReason := VerifyFingerprintsUnchanged(it.LiveItem.SourceFingerprints); fpReason != "" {
					skippedActive = append(skippedActive, ArchiveSkipItem{
						Agent:         agent,
						RootSessionID: it.RootSessionID,
						Reason:        fpReason,
					})
					liveFailedKeys[agentRoot{agent: agent, root: it.RootSessionID}] = true
					continue
				}
				readyItems = append(readyItems, *it.LiveItem)
			}

			if len(readyItems) == 0 {
				continue
			}
			if opts.Progress != nil {
				opts.Progress("deleting_live", 0, len(readyItems), agent)
			}

			agentRes, perr := archiver.PurgeTrees(readyItems, archOpts)
			if perr != nil {
				if errors.Is(perr, model.ErrArchiveActiveSession) {
					for _, lit := range readyItems {
						skippedActive = append(skippedActive, ArchiveSkipItem{
							Agent:         agent,
							RootSessionID: lit.RootSessionID,
							Reason:        perr.Error(),
						})
						liveFailedKeys[agentRoot{agent: agent, root: lit.RootSessionID}] = true
					}
					continue
				}
				for _, lit := range readyItems {
					errList = append(errList, ArchiveFailureItem{
						Agent:         agent,
						RootSessionID: lit.RootSessionID,
						Error:         perr.Error(),
					})
					liveFailedKeys[agentRoot{agent: agent, root: lit.RootSessionID}] = true
				}
				continue
			}

			if agentRes == nil {
				agentRes = &PurgeAgentResult{}
			}
			liveDetails[agent] = agentRes
			skippedRoots := make(map[string]bool, len(agentRes.Skipped))
			for _, sk := range agentRes.Skipped {
				skippedRoots[sk.RootSessionID] = true
				skippedActive = append(skippedActive, ArchiveSkipItem{
					Agent:         agent,
					RootSessionID: sk.RootSessionID,
					Reason:        sk.Reason,
				})
				liveFailedKeys[agentRoot{agent: agent, root: sk.RootSessionID}] = true
			}

			purgedRoots := agentRes.PurgedRootIDs
			if purgedRoots == nil {
				for _, lit := range readyItems {
					if !skippedRoots[lit.RootSessionID] {
						purgedRoots = append(purgedRoots, lit.RootSessionID)
					}
				}
			}
			for _, rsid := range purgedRoots {
				livePurgedKeys[agentRoot{agent: agent, root: rsid}] = true
			}
		}
	}

	// Phase B & C: Delete `.sdx` archive bundles + append ledger + sync index.
	primaryRoot := ""
	primaryHasLedger := false
	if cfg != nil {
		primaryRoot = cfg.EffectiveArchiveDir()
		primaryHasLedger = isRegularFile(filepath.Join(primaryRoot, archive.SentinelFilename)) ||
			isRegularFile(filepath.Join(primaryRoot, archive.LedgerFilename))
	}

	liveDeletedCount := 0
	archiveDeletedCount := 0
	stalePrunedCount := 0
	var reclaimedLiveBytes, reclaimedArchiveBytes int64
	agentsNeedingLiveRescan := make(map[string]bool)
	agentsNeedingArchiveRescan := make(map[string]bool)
	var survivingArchivesToReindex []ArchivedBundleRef
	survivingLiveToReindex := make(map[string][]string)
	nowMs := time.Now().UnixMilli()

	for _, it := range plan.Items {
		key := agentRoot{agent: it.Agent, root: it.RootSessionID}
		didLive := livePurgedKeys[key]
		didArchive := false
		didStale := false
		var deletedSDXURIs []string
		deletedBundlePaths := make([]string, 0)
		var itemArchBytes int64

		if (scope == "all" || scope == "archive") && len(it.ArchiveBundles) > 0 {
			// Safety: if scope=="all" and live delete was blocked/failed, keep archive intact.
			if scope == "all" && it.HasLive && liveFailedKeys[key] {
				continue
			}
			for _, bRef := range it.ArchiveBundles {
				if !isRegularFile(filepath.Join(bRef.MountRoot, archive.SentinelFilename)) {
					errList = append(errList, ArchiveFailureItem{
						Agent:         it.Agent,
						RootSessionID: it.RootSessionID,
						Error:         fmt.Sprintf("archive mount '%s' went offline before delete", bRef.MountLabel),
					})
					continue
				}
				if isRegularFile(bRef.Path) {
					if rerr := os.Remove(bRef.Path); rerr != nil {
						errList = append(errList, ArchiveFailureItem{
							Agent:         it.Agent,
							RootSessionID: it.RootSessionID,
							Error:         fmt.Sprintf("failed to unlink archive bundle %s: %v", bRef.Path, rerr),
						})
						continue
					}
					pruneEmptyArchiveParents(bRef.Path, bRef.MountRoot)
				}
				didArchive = true
				itemArchBytes += bRef.BundleBytes
				deletedBundlePaths = append(deletedBundlePaths, bRef.Path)
				if uri, uerr := archive.MakeSDXURI(bRef.MountID, bRef.Relpath); uerr == nil {
					deletedSDXURIs = append(deletedSDXURIs, uri)
				}
				evName := "session_deleted"
				if scope == "archive" && it.HasLive {
					evName = "bundle_deleted"
				}
				liveB := int64(0)
				if didLive {
					liveB = it.LiveBytes
				}
				_ = archive.AppendLedger(bRef.MountRoot, map[string]any{
					"event":           evName,
					"ts":              nowMs,
					"agent":           it.Agent,
					"root_session_id": it.RootSessionID,
					"session_ids":     copyStrings(it.SessionIDs),
					"archive_id":      bRef.ArchiveID,
					"relpath":         bRef.Relpath,
					"bytes":           bRef.BundleBytes,
					"live_bytes":      liveB,
					"scope":           scope,
					"live_deleted":    didLive,
					"archive_deleted": true,
				})
			}
		}

		if didLive && !didArchive && primaryHasLedger {
			evName := "session_deleted"
			if scope == "live" && it.HasArchive {
				evName = "source_purged"
			}
			_ = archive.AppendLedger(primaryRoot, map[string]any{
				"event":           evName,
				"ts":              nowMs,
				"agent":           it.Agent,
				"root_session_id": it.RootSessionID,
				"session_ids":     copyStrings(it.SessionIDs),
				"bytes":           it.LiveBytes,
				"scope":           scope,
				"live_deleted":    true,
				"archive_deleted": false,
			})
		}

		if it.StaleIndexOnly && (scope == "all" || scope == "live") {
			didStale = true
		}

		if !(didLive || didArchive || didStale) {
			continue
		}

		if didLive {
			liveDeletedCount++
			reclaimedLiveBytes += it.LiveBytes
		}
		if didArchive {
			archiveDeletedCount++
			reclaimedArchiveBytes += itemArchBytes
		}
		if didStale {
			stalePrunedCount++
		}

		// Immediate index synchronization.
		if idx != nil {
			if scope == "all" || didStale || (scope == "live" && !it.HasArchive) {
				_, _ = idx.DeleteSessions(it.Agent, it.SessionIDs, "", deletedSDXURIs)
			} else if scope == "live" && it.HasArchive {
				removedLive, _ := idx.DeleteSessions(it.Agent, it.SessionIDs, "live", nil)
				if removedLive > 0 {
					agentsNeedingArchiveRescan[it.Agent] = true
					survivingArchivesToReindex = append(survivingArchivesToReindex, it.ArchiveBundles...)
				}
			} else if scope == "archive" {
				_, _ = idx.DeleteSessions(it.Agent, it.SessionIDs, "archive", deletedSDXURIs)
				if it.HasLive {
					_, _ = idx.ClearLiveSourcesForSessions(it.Agent, it.SessionIDs)
					agentsNeedingLiveRescan[it.Agent] = true
					survivingLiveToReindex[it.Agent] = append(survivingLiveToReindex[it.Agent], it.SessionIDs...)
				}
			}
		}

		surviving := "none"
		if scope == "live" && it.HasArchive {
			surviving = "archive"
		} else if scope == "archive" && it.HasLive {
			surviving = "live"
		}
		liveRecBytes := int64(0)
		if didLive {
			liveRecBytes = it.LiveBytes
		}
		treeCount := len(it.SessionIDs)
		if treeCount < 1 {
			treeCount = 1
		}
		deletedRecords = append(deletedRecords, DeletedRecord{
			Agent:            it.Agent,
			RootSessionID:    it.RootSessionID,
			SessionIDs:       copyStrings(it.SessionIDs),
			TreeCount:        treeCount,
			Title:            it.Title,
			LiveDeleted:      didLive,
			ArchiveDeleted:   didArchive,
			StaleIndexPruned: didStale,
			LiveBytes:        liveRecBytes,
			ArchiveBytes:     itemArchBytes,
			DeletedBundles:   deletedBundlePaths,
			SurvivingStorage: surviving,
		})
	}

	needsLive := sortedMapKeys(agentsNeedingLiveRescan)
	needsArchive := sortedMapKeys(agentsNeedingArchiveRescan)

	// Re-index surviving copies when user deleted only one side of a dual-resident session.
	if idx != nil {
		if opts.RescanHook != nil {
			if len(needsLive) > 0 {
				_ = opts.RescanHook(needsLive, false)
			}
			if len(needsArchive) > 0 {
				_ = opts.RescanHook(needsArchive, true)
			}
		} else {
			if len(survivingArchivesToReindex) > 0 {
				reindexSurvivingArchiveBundles(idx, cfg, survivingArchivesToReindex)
			}
			if len(survivingLiveToReindex) > 0 && cfg != nil {
				reindexSurvivingLiveSessions(idx, cfg, survivingLiveToReindex)
			}
		}
	}

	indexCompacted := false
	if opts.CompactIndex && idx != nil && len(deletedRecords) > 0 {
		if cerr := idx.Compact(); cerr == nil {
			indexCompacted = true
		}
	}

	return &DeleteResult{
		Scope:                   scope,
		Deleted:                 deletedRecords,
		DeletedCount:            len(deletedRecords),
		LiveDeletedCount:        liveDeletedCount,
		ArchiveDeletedCount:     archiveDeletedCount,
		StalePrunedCount:        stalePrunedCount,
		ReclaimedLiveBytes:      reclaimedLiveBytes,
		ReclaimedArchiveBytes:   reclaimedArchiveBytes,
		ReclaimedBytes:          reclaimedLiveBytes + reclaimedArchiveBytes,
		SkippedActive:           skippedActive,
		OfflineBlocked:          offlineBlocked,
		Errors:                  errList,
		LiveDetails:             liveDetails,
		CompactIndexRecommended: len(deletedRecords) > 0,
		IndexCompacted:          indexCompacted,
		NeedsLiveRescan:         needsLive,
		NeedsArchiveRescan:      needsArchive,
	}, nil
}

// PlanRestore generates a read-only preview for restoring an archived session
// back to native agent storage, checking mount availability, native DB inclusion,
// and whether a live copy already exists on disk.
func PlanRestore(
	idx *index.Index,
	cfg *config.Config,
	agent, sessionID string,
	opts RestoreOptions,
) (*RestorePlanResult, error) {
	resolved, err := resolveArchiveForRestore(idx, cfg, agent, sessionID, opts)
	if err != nil {
		return nil, err
	}

	manifest, err := archive.ReadManifest(resolved.bundlePath)
	if err != nil {
		return nil, err
	}
	var bSize int64
	if st, serr := os.Stat(resolved.bundlePath); serr == nil {
		bSize = st.Size()
	}

	resolvedAgent := resolved.agent
	if resolvedAgent == "" {
		resolvedAgent = strings.ToLower(strings.TrimSpace(manifest.Agent))
	}
	rootSID := manifest.RootSessionID
	if rootSID == "" {
		rootSID = resolved.sessionID
	}
	treeSIDs := make([]string, 0, len(manifest.Sessions))
	for _, s := range manifest.Sessions {
		if s.SessionID != "" {
			treeSIDs = append(treeSIDs, s.SessionID)
		}
	}
	if len(treeSIDs) == 0 && rootSID != "" {
		treeSIDs = []string{rootSID}
	}

	// Detect whether a live copy already exists on disk.
	hasLive := false
	if archiver, aerr := GetArchiver(cfg, resolvedAgent); aerr == nil {
		sidSet := make(map[string]struct{}, len(treeSIDs))
		for _, s := range treeSIDs {
			sidSet[s] = struct{}{}
		}
		if liveFound, derr := archiver.DiscoverTrees(opts.Archive, sidSet); derr == nil && len(liveFound) > 0 {
			hasLive = true
		}
	}

	warnings := make([]string, 0)
	if resolvedAgent == "antigravity" && !manifest.RawSummary.IncludeNativeDB {
		warnings = append(warnings,
			"This Antigravity archive was created without native SQLite `.db` files "+
				"(default). Brain artifacts/logs and summaries will restore, but native "+
				"`agy -r` resume requires `include_antigravity_db = true`.",
		)
	}
	if !manifest.RawSummary.Restorable {
		warnings = append(warnings, "Bundle manifest marks this archive as partial/non-native-restorable.")
	}
	if hasLive {
		warnings = append(warnings,
			"A live copy of this session already exists in native storage; enable "+
				"Force overwrite to replace existing files/rows.",
		)
	}
	if resolvedAgent == "zcode" || resolvedAgent == "opencode" {
		warnings = append(warnings,
			"Stop the agent before restoring into SQLite storage to avoid database lock conflicts.",
		)
	}

	defaultTarget := ""
	if cfg != nil {
		defaultTarget = cfg.ProviderPath(resolvedAgent)
	}
	effSID := resolved.sessionID
	if effSID == "" {
		effSID = rootSID
	}

	return &RestorePlanResult{
		Agent:             resolvedAgent,
		SessionID:         effSID,
		RootSessionID:     rootSID,
		SessionIDs:        treeSIDs,
		TreeCount:         len(treeSIDs),
		ArchiveID:         manifest.ArchiveID,
		MountID:           resolved.mountID,
		Relpath:           resolved.relpath,
		BundlePath:        resolved.bundlePath,
		BundleBytes:       bSize,
		Restorable:        manifest.RawSummary.Restorable,
		IncludeNativeDB:   manifest.RawSummary.IncludeNativeDB,
		HasLive:           hasLive,
		DefaultTargetRoot: defaultTarget,
		Warnings:          warnings,
	}, nil
}

// RestoreSession resolves an archived session (via opts.BundlePath, idx, or
// online mounts), independently verifies the `.sdx` bundle, and restores it back
// into native agent storage.
func RestoreSession(
	idx *index.Index,
	cfg *config.Config,
	agent, sessionID string,
	opts RestoreOptions,
) (*RestoreResult, error) {
	resolved, err := resolveArchiveForRestore(idx, cfg, agent, sessionID, opts)
	if err != nil {
		return nil, err
	}
	res, err := RestoreBundleFile(cfg, resolved.bundlePath, opts)
	if err != nil {
		return nil, err
	}
	if res.SessionID == "" {
		res.SessionID = resolved.sessionID
	}
	if res.MountID == "" {
		res.MountID = resolved.mountID
	}
	if res.Relpath == "" {
		res.Relpath = resolved.relpath
	}
	return res, nil
}

// RestoreBundleFile independently verifies and restores a `.sdx` bundle file
// directly back into its native agent storage layout (no index required).
func RestoreBundleFile(cfg *config.Config, bundlePath string, opts RestoreOptions) (*RestoreResult, error) {
	if _, err := archive.VerifyBundle(bundlePath, true); err != nil {
		return nil, err
	}
	manifest, err := archive.ReadManifest(bundlePath)
	if err != nil {
		return nil, err
	}
	agent := strings.ToLower(strings.TrimSpace(manifest.Agent))
	archiver, err := GetArchiver(cfg, agent)
	if err != nil {
		return nil, err
	}

	tmpDir, err := os.MkdirTemp("", "sdx-restore-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	extracted, err := archive.ExtractRawEntries(bundlePath, tmpDir)
	if err != nil {
		return nil, err
	}
	if extracted != nil && extracted.RawManifest != nil {
		if rmBytes, merr := json.Marshal(extracted.RawManifest); merr == nil {
			_ = os.WriteFile(filepath.Join(tmpDir, RawManifestSidecar), rmBytes, 0o600)
		}
	}

	rbRes, err := archiver.RestoreBundle(manifest, tmpDir, RestoreBundleOptions{
		TargetRoot: opts.TargetRoot,
		Force:      opts.Force,
	})
	if err != nil {
		return nil, err
	}
	if rbRes == nil {
		rbRes = &RestoreBundleResult{}
	}

	targetRoot := rbRes.TargetRoot
	if targetRoot == "" {
		targetRoot = opts.TargetRoot
	}

	var mountID, relpath string
	if mountRoot := findMountRootForBundle(bundlePath); mountRoot != "" {
		absBundle, _ := filepath.Abs(bundlePath)
		absMount, _ := filepath.Abs(mountRoot)
		if rel, rerr := filepath.Rel(absMount, absBundle); rerr == nil {
			if normRel, serr := archive.SafeRelPath(filepath.ToSlash(rel)); serr == nil {
				relpath = normRel
			} else {
				relpath = filepath.Base(bundlePath)
			}
		} else {
			relpath = filepath.Base(bundlePath)
		}
		m := archive.ProbeMount(mountRoot, nil)
		mountID = m.MountID
		_ = archive.AppendLedger(mountRoot, map[string]any{
			"event":           "restored",
			"ts":              time.Now().UnixMilli(),
			"agent":           agent,
			"root_session_id": manifest.RootSessionID,
			"archive_id":      manifest.ArchiveID,
			"relpath":         relpath,
			"target_root":     targetRoot,
			"force":           opts.Force,
		})
	}

	return &RestoreResult{
		Agent:         agent,
		SessionID:     manifest.RootSessionID,
		RootSessionID: manifest.RootSessionID,
		ArchiveID:     manifest.ArchiveID,
		MountID:       mountID,
		Relpath:       relpath,
		TargetRoot:    targetRoot,
		Force:         opts.Force,
		RestoredPaths: rbRes.RestoredPaths,
		Extra:         rbRes.Extra,
	}, nil
}

// ScanCaches scans all selected agents (or all registered agents when agents is
// empty) for reclaimable non-session caches and upgrade backups.
func ScanCaches(cfg *config.Config, agents ...string) ([]CacheAdvisory, error) {
	archivers, err := AllArchivers(cfg, agents...)
	if err != nil {
		return nil, err
	}
	out := make([]CacheAdvisory, 0)
	for _, archiver := range archivers {
		advs, serr := archiver.ScanCaches()
		if serr != nil {
			return nil, serr
		}
		out = append(out, advs...)
	}
	return out, nil
}

// CleanCaches is an explicit opt-in cleaner for non-session agent caches &
// upgrade backups. Defaults to DryRun=true unless explicitly set to false.
func CleanCaches(cfg *config.Config, opts CleanCachesOptions) (*CacheCleanResult, error) {
	dryRun := true
	if opts.DryRun != nil {
		dryRun = *opts.DryRun
	}
	archivers, err := AllArchivers(cfg, opts.Agents...)
	if err != nil {
		return nil, err
	}

	cleaned := make([]CacheAdvisory, 0)
	skipped := make([]CacheSkipItem, 0)
	var reclaimedBytes int64

	for _, archiver := range archivers {
		advs, serr := archiver.ScanCaches()
		if serr != nil {
			return nil, serr
		}
		for _, adv := range advs {
			if len(opts.IDs) > 0 && !cacheIDMatches(adv.ID, opts.IDs) {
				continue
			}
			if reason := archiver.CheckCacheSafe(adv); reason != "" {
				skipped = append(skipped, CacheSkipItem{
					CacheAdvisory: adv,
					Reason:        reason,
				})
				continue
			}
			if !dryRun {
				if isExistingDir(adv.Path) {
					_ = SafeRmtree(adv.Path)
				} else if pathExistsAny(adv.Path) {
					SafeUnlink(adv.Path)
				}
			}
			cleaned = append(cleaned, adv)
			reclaimedBytes += adv.Bytes
		}
	}

	return &CacheCleanResult{
		DryRun:         dryRun,
		Cleaned:        cleaned,
		CleanedCount:   len(cleaned),
		Skipped:        skipped,
		ReclaimedBytes: reclaimedBytes,
	}, nil
}

// ---------------------------------------------------------------------------
// Internal Lifecycle Helpers
// ---------------------------------------------------------------------------

type resolvedRestoreTarget struct {
	agent      string
	sessionID  string
	bundlePath string
	mountID    string
	relpath    string
}

func resolveArchiveForRestore(
	idx *index.Index,
	cfg *config.Config,
	agent, sessionID string,
	opts RestoreOptions,
) (*resolvedRestoreTarget, error) {
	if opts.BundlePath != "" {
		return &resolvedRestoreTarget{
			agent:      strings.ToLower(strings.TrimSpace(agent)),
			sessionID:  strings.TrimSpace(sessionID),
			bundlePath: opts.BundlePath,
		}, nil
	}

	mountsByID := make(map[string]model.ArchiveMount)
	var allRoots []string
	if cfg != nil {
		for _, m := range cfg.ResolvedArchiveMounts() {
			mountsByID[m.MountID] = m
		}
		allRoots = cfg.AllArchiveRoots()
	}

	if idx != nil {
		row, err := idx.ResolveSession(agent, sessionID)
		if err != nil {
			return nil, err
		}
		if row == nil {
			if stub, serr := archive.CheckRelocatedSession(allRoots, agent, sessionID); serr == nil && stub != nil {
				return nil, stub.ToError()
			}
			return nil, fmt.Errorf("%w: session %s/%s not found", os.ErrNotExist, agent, sessionID)
		}
		storage := row.Storage
		if storage == "" {
			storage = "live"
		}
		if storage != "archive" {
			return nil, model.NewArchiveError(
				fmt.Sprintf("session %s/%s is already live (not archived)", row.Agent, row.SessionID),
			)
		}
		bPath, rerr := archive.ResolveBundlePath(row.ArchiveMount, row.ArchiveRelpath, mountsByID)
		if rerr != nil {
			return nil, rerr
		}
		return &resolvedRestoreTarget{
			agent:      row.Agent,
			sessionID:  row.SessionID,
			bundlePath: bPath,
			mountID:    row.ArchiveMount,
			relpath:    row.ArchiveRelpath,
		}, nil
	}

	// Fallback without index: search online mounts for a bundle containing (agent, sessionID).
	wantAgent := strings.ToLower(strings.TrimSpace(agent))
	wantSID := strings.TrimSpace(sessionID)
	for _, m := range mountsByID {
		if !m.Online {
			continue
		}
		scanned, err := archive.ScanMountBundles(m)
		if err != nil {
			continue
		}
		for _, sb := range scanned {
			if wantAgent != "" && wantAgent != "auto" && wantAgent != "*" && sb.Agent != wantAgent {
				continue
			}
			if sb.RootSessionID == wantSID {
				return &resolvedRestoreTarget{
					agent:      sb.Agent,
					sessionID:  sb.RootSessionID,
					bundlePath: sb.Path,
					mountID:    sb.Mount.MountID,
					relpath:    sb.Relpath,
				}, nil
			}
			if _, ok := sb.SessionMap[wantSID]; ok {
				return &resolvedRestoreTarget{
					agent:      sb.Agent,
					sessionID:  wantSID,
					bundlePath: sb.Path,
					mountID:    sb.Mount.MountID,
					relpath:    sb.Relpath,
				}, nil
			}
		}
	}
	if stub, serr := archive.CheckRelocatedSession(allRoots, agent, sessionID); serr == nil && stub != nil {
		return nil, stub.ToError()
	}
	return nil, fmt.Errorf("%w: archived bundle for %s/%s not found", os.ErrNotExist, agent, sessionID)
}

func rebindBundleInIndex(
	idx *index.Index,
	mount model.ArchiveMount,
	res *archive.BundleWriteResult,
	sourceHost string,
) bool {
	if idx == nil || res == nil || res.Manifest == nil || len(res.Manifest.Sessions) == 0 {
		return false
	}
	allRebound := true
	for _, ms := range res.Manifest.Sessions {
		frames, err := archive.ReadFramesIndex(res.Path, ms.Idx)
		if err != nil {
			allRebound = false
			continue
		}
		frameEntries := make([][]int, len(frames))
		for i, f := range frames {
			frameEntries[i] = []int{f.StartSeq, f.Count}
		}
		ok, err := idx.RebindSessionToArchive(res.Manifest.Agent, ms.SessionID, index.RebindParams{
			ArchiveMount:   mount.MountID,
			ArchiveRelpath: res.Relpath,
			ArchivedAt:     res.Manifest.ArchivedAt,
			SourceHost:     sourceHost,
			RootSessionID:  res.Manifest.RootSessionID,
			ContentSHA256:  ms.CanonicalSHA256,
			SessionIdx:     ms.Idx,
			FrameEntries:   frameEntries,
		})
		if err != nil || !ok {
			allRebound = false
		}
	}
	if allRebound {
		if sdxURI, err := archive.MakeSDXURI(mount.MountID, res.Relpath); err == nil {
			var mtimeNS int64
			if st, serr := os.Stat(res.Path); serr == nil {
				mtimeNS = st.ModTime().UnixNano()
			}
			rootSID := res.Manifest.RootSessionID
			if rootSID == "" && len(res.Manifest.Sessions) > 0 {
				rootSID = res.Manifest.Sessions[0].SessionID
			}
			state := map[string]any{
				"schema":                archive.SDXSchema,
				"archive_id":            res.Manifest.ArchiveID,
				"sessions":              len(res.Manifest.Sessions),
				"canonical_tree_sha256": res.Manifest.CanonicalTreeSHA256,
			}
			_ = idx.SetSource(
				sdxURI,
				res.Manifest.Agent,
				res.Manifest.Agent+":"+rootSID,
				res.BundleBytes,
				mtimeNS,
				state,
				"archive",
				mount.MountID,
			)
		}
	}
	return allRebound
}

func reindexSurvivingArchiveBundles(idx *index.Index, cfg *config.Config, bundles []ArchivedBundleRef) {
	var msgOpts index.UpsertMessageOptions
	var thrArgs []int
	if cfg != nil {
		msgOpts.TextCap = cfg.ArchiveStoreExcerptCap
		msgOpts.ToolOutputCap = cfg.ArchiveIndexToolOutputCap
		thrArgs = []int{cfg.CacheMissThreshold}
	}
	seen := make(map[string]bool)
	for _, bRef := range bundles {
		if seen[bRef.Path] || !isRegularFile(bRef.Path) {
			continue
		}
		seen[bRef.Path] = true
		manifest, err := archive.ReadManifest(bRef.Path)
		if err != nil || manifest == nil {
			continue
		}
		sdxURI, err := archive.MakeSDXURI(bRef.MountID, bRef.Relpath)
		if err != nil {
			continue
		}
		_ = idx.UpsertArchiveMount(model.ArchiveMount{
			MountID:  bRef.MountID,
			Label:    bRef.MountLabel,
			RootPath: bRef.MountRoot,
			Online:   true,
		})
		for _, ms := range manifest.Sessions {
			meta := model.SessionMeta{
				Agent:           manifest.Agent,
				SessionID:       ms.SessionID,
				Title:           ms.Title,
				Cwd:             ms.Cwd,
				FilePath:        sdxURI,
				FirstTS:         ms.FirstTS,
				LastTS:          ms.LastTS,
				Subagent:        ms.Subagent,
				ParentSessionID: ms.ParentSessionID,
				Sources:         []string{sdxURI},
				Storage:         "archive",
				ArchiveMount:    bRef.MountID,
				ArchiveRelpath:  bRef.Relpath,
				ArchivedAt:      manifest.ArchivedAt,
				SourceHost:      manifest.SourceHost,
				RootSessionID:   manifest.RootSessionID,
				ContentSHA256:   ms.CanonicalSHA256,
			}
			rowID, err := idx.UpsertSession(meta, true)
			if err != nil {
				continue
			}
			_ = archive.IterCanonicalMessages(
				bRef.Path,
				ms.Idx,
				&archive.ReadMessagesOptions{
					Agent:   manifest.Agent,
					MountID: bRef.MountID,
					Relpath: bRef.Relpath,
				},
				func(rec model.MessageRecord, _ map[string]any) error {
					_, uerr := idx.UpsertMessage(rec, rowID, msgOpts)
					return uerr
				},
			)
			_ = idx.RefreshSessionStats(rowID, thrArgs...)
			_ = idx.FillSessionTitle(rowID)
		}
		if st, serr := os.Stat(bRef.Path); serr == nil {
			rootSID := manifest.RootSessionID
			if rootSID == "" && len(manifest.Sessions) > 0 {
				rootSID = manifest.Sessions[0].SessionID
			}
			state := map[string]any{
				"schema":                archive.SDXSchema,
				"archive_id":            manifest.ArchiveID,
				"sessions":              len(manifest.Sessions),
				"canonical_tree_sha256": manifest.CanonicalTreeSHA256,
			}
			_ = idx.SetSource(
				sdxURI,
				manifest.Agent,
				manifest.Agent+":"+rootSID,
				st.Size(),
				st.ModTime().UnixNano(),
				state,
				"archive",
				bRef.MountID,
			)
		}
	}
}

func reindexSurvivingLiveSessions(idx *index.Index, cfg *config.Config, byAgent map[string][]string) {
	var thrArgs []int
	if cfg != nil {
		thrArgs = []int{cfg.CacheMissThreshold}
	}
	pOpts := providerOptionsFromConfig(cfg)
	for agent, sids := range byAgent {
		p, err := provider.GetProvider(pOpts, agent)
		if err != nil || !p.HasStorage() {
			continue
		}
		want := make(map[string]bool, len(sids))
		for _, s := range sids {
			want[s] = true
		}
		metas, err := p.Discover()
		if err != nil {
			continue
		}
		for _, meta := range metas {
			if !want[meta.SessionID] {
				continue
			}
			meta.Storage = "live"
			rowID, err := idx.UpsertSession(meta, true)
			if err != nil {
				continue
			}
			msgs, err := p.IterMessages(meta, false)
			if err != nil {
				continue
			}
			for _, m := range msgs {
				_, _ = idx.UpsertMessage(m.Record, rowID)
			}
			_ = idx.RefreshSessionStats(rowID, thrArgs...)
			_ = idx.FillSessionTitle(rowID)
		}
	}
}

func providerOptionsFromConfig(cfg *config.Config) provider.Options {
	if cfg == nil {
		return provider.Options{}
	}
	return provider.Options{
		CacheDir:       cfg.CacheDir,
		ClaudeDir:      cfg.ProviderPath("claude"),
		ZCodeDB:        cfg.ProviderPath("zcode"),
		KimiDir:        cfg.ProviderPath("kimi"),
		DSHDir:         cfg.ProviderPath("dsh"),
		QoderDir:       cfg.ProviderPath("qoder"),
		OpenCodeDB:     cfg.ProviderPath("opencode"),
		AntigravityDir: cfg.ProviderPath("antigravity"),
		CopilotDir:     cfg.ProviderPath("copilot"),
	}
}

func sessionIDsForBatch(cfg *config.Config, archiveRoot, batchID string) map[string]struct{} {
	out := make(map[string]struct{})
	var roots []string
	if strings.TrimSpace(archiveRoot) != "" {
		roots = append(roots, strings.TrimSpace(archiveRoot))
	} else if cfg != nil {
		roots = append(roots, cfg.EffectiveArchiveDir())
		for _, r := range cfg.AllArchiveRoots() {
			roots = append(roots, r)
		}
	}
	seenRoots := make(map[string]bool)
	for _, root := range roots {
		if root == "" || seenRoots[root] {
			continue
		}
		seenRoots[root] = true
		events, err := archive.ReadLedger(root)
		if err != nil {
			continue
		}
		for _, ev := range events {
			if strVal(ev["event"]) != "archived" || strVal(ev["batch_id"]) != batchID {
				continue
			}
			if r := strVal(ev["root_session_id"]); r != "" {
				out[r] = struct{}{}
			}
			for _, s := range parseStringSlice(ev["session_ids"]) {
				if s != "" {
					out[s] = struct{}{}
				}
			}
		}
	}
	return out
}

func normalizeDeleteScope(scope string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(scope))
	if s == "" || s == "all" {
		return "all", nil
	}
	if s == "archived" || s == "archive" {
		return "archive", nil
	}
	if s == "live" {
		return "live", nil
	}
	return "", fmt.Errorf("invalid delete scope %q; expected all, live, or archive", scope)
}

func walkMountSDXFiles(root string) []string {
	if !isExistingDir(root) {
		return nil
	}
	var out []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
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
	return out
}

func pruneEmptyArchiveParents(bundlePath, stopRoot string) {
	stop, err := filepath.Abs(stopRoot)
	if err != nil {
		return
	}
	if eval, eerr := filepath.EvalSymlinks(stop); eerr == nil {
		stop = eval
	}
	cur := filepath.Dir(bundlePath)
	for {
		curAbs, err := filepath.Abs(cur)
		if err != nil {
			break
		}
		if eval, eerr := filepath.EvalSymlinks(curAbs); eerr == nil {
			curAbs = eval
		}
		if curAbs == stop || !isSubpath(stop, curAbs) {
			break
		}
		if err := os.Remove(cur); err != nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
}

func isSubpath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func findMountRootForBundle(bundlePath string) string {
	abs, err := filepath.Abs(bundlePath)
	if err != nil {
		return ""
	}
	if eval, eerr := filepath.EvalSymlinks(abs); eerr == nil {
		abs = eval
	}
	cur := filepath.Dir(abs)
	for i := 0; i < 6; i++ {
		if isRegularFile(filepath.Join(cur, archive.SentinelFilename)) {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

func planItemMatchesAny(item ArchivePlanItem, wanted map[string]struct{}) bool {
	if _, ok := wanted[item.RootSessionID]; ok {
		return true
	}
	for _, s := range item.SessionIDs {
		if _, ok := wanted[s]; ok {
			return true
		}
	}
	return false
}

func cacheIDMatches(advID string, wanted []string) bool {
	for _, w := range wanted {
		if advID == w || strings.HasPrefix(advID, w+"/") || strings.HasPrefix(advID, w+"-") {
			return true
		}
	}
	return false
}

// cwdMatchesGlob implements Python fnmatch-style glob matching where `*` matches
// any characters including `/`, `?` matches any single character, and `[...]`
// character classes work across forward-slash-normalized paths.
func cwdMatchesGlob(cwd, pattern string) bool {
	normCwd := strings.ReplaceAll(cwd, `\`, "/")
	normPat := strings.ReplaceAll(pattern, `\`, "/")
	re, err := fnmatchToRegexp(normPat)
	if err != nil {
		return false
	}
	return re.MatchString(normCwd)
}

func fnmatchToRegexp(pat string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("(?s)^")
	i := 0
	n := len(pat)
	for i < n {
		c := pat[i]
		i++
		switch c {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteByte('.')
		case '[':
			j := i
			if j < n && pat[j] == '!' {
				j++
			}
			if j < n && pat[j] == ']' {
				j++
			}
			for j < n && pat[j] != ']' {
				j++
			}
			if j >= n {
				b.WriteString(`\[`)
			} else {
				stuff := pat[i:j]
				if strings.HasPrefix(stuff, "!") {
					stuff = "^" + stuff[1:]
				} else if strings.HasPrefix(stuff, "^") {
					stuff = `\` + stuff
				}
				b.WriteByte('[')
				b.WriteString(stuff)
				b.WriteByte(']')
				i = j + 1
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

func parseLedgerFingerprints(raw any) map[string]Fingerprint {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]Fingerprint, len(m))
	for k, v := range m {
		arr, ok := v.([]any)
		if !ok || len(arr) < 2 {
			continue
		}
		sz, ok1 := anyToInt64(arr[0])
		mt, ok2 := anyToInt64(arr[1])
		if ok1 && ok2 {
			out[k] = Fingerprint{Size: sz, MtimeNS: mt}
		}
	}
	return out
}

func parseStringSlice(raw any) []string {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, v := range arr {
		if s := strVal(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func anyToInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
		return 0, false
	case string:
		if i, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return i, true
		}
		return 0, false
	default:
		return 0, false
	}
}

func uniqueOrderedStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func copyStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func sortedMapKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
