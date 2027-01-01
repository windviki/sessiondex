// Package collectors implements lossless per-agent `.sdx/1` archive collectors,
// active-session safety guards, safe source purgers, native restorers, cache
// advisors, and high-level archive/delete/restore lifecycle orchestration.
package collectors

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/model"
)

// Default archive & safety constants (matching Python base.py).
const (
	DefaultActiveGraceSeconds = 300
	DefaultCompressionLevel   = 6
	DefaultFrameTargetKB      = 1024
	RawManifestSidecar        = ".sdx-raw-manifest.json"
)

// ErrFileLocked is returned by TryNonBlockingFileLock when another process
// currently holds an exclusive OS lock on the target path.
var ErrFileLocked = errors.New("file is locked by another process")

// Convenience pointer helpers for optional fields.
func IntPtr(v int) *int             { return &v }
func Int64Ptr(v int64) *int64       { return &v }
func Float64Ptr(v float64) *float64 { return &v }
func BoolPtr(v bool) *bool          { return &v }

// ---------------------------------------------------------------------------
// Core Data Models
// ---------------------------------------------------------------------------

// Fingerprint records a non-symlink-following file `(size, mtime_ns)` snapshot
// used to detect mid-archive file drift before purging live sources.
// JSON encoding uses a 2-element array `[size, mtime_ns]` for exact ledger
// wire parity with Python sessiondex.
type Fingerprint struct {
	Size    int64
	MtimeNS int64
}

func (f Fingerprint) MarshalJSON() ([]byte, error) {
	return json.Marshal([2]int64{f.Size, f.MtimeNS})
}

func (f *Fingerprint) UnmarshalJSON(data []byte) error {
	var arr []int64
	if err := json.Unmarshal(data, &arr); err != nil {
		return err
	}
	if len(arr) < 2 {
		return fmt.Errorf("fingerprint must have at least 2 elements, got %d", len(arr))
	}
	f.Size = arr[0]
	f.MtimeNS = arr[1]
	return nil
}

// OpenFDHolder identifies another live OS process holding a file descriptor open.
type OpenFDHolder struct {
	PID  int    `json:"pid"`
	Comm string `json:"comm"`
}

func (h OpenFDHolder) String() string {
	if h.Comm != "" {
		return fmt.Sprintf("pid=%d(%s)", h.PID, h.Comm)
	}
	return fmt.Sprintf("pid=%d", h.PID)
}

// FileLock holds an open OS file descriptor with an acquired exclusive lock.
// Callers MUST call Unlock() (or ReleaseFileLock) when done.
type FileLock struct {
	file *os.File
}

// Unlock releases the OS lock and closes the underlying file handle.
func (l *FileLock) Unlock() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	uErr := unlockFileHandle(f)
	cErr := f.Close()
	if uErr != nil {
		return uErr
	}
	return cErr
}

// ReleaseFileLock safely releases a FileLock acquired by TryNonBlockingFileLock.
func ReleaseFileLock(lk *FileLock) error {
	if lk == nil {
		return nil
	}
	return lk.Unlock()
}

// ArchiveOptions holds user-configurable archival and active-guard knobs.
type ArchiveOptions struct {
	IncludeAntigravityDB    bool   `json:"include_antigravity_db"`
	IncludeOpenCodeEvents   bool   `json:"include_opencode_events"`
	IncludeKimiServerEvents bool   `json:"include_kimi_server_events"`
	CompressionLevel        int    `json:"compression_level"`
	FrameTargetKB           int    `json:"frame_target_kb"`
	ActiveGraceSeconds      *int   `json:"active_grace_seconds,omitempty"`
	SourceHost              string `json:"source_host,omitempty"`
	ForceOnlineSQLite       bool   `json:"force_online_sqlite"`
}

// DefaultArchiveOptions returns ArchiveOptions populated with safe defaults.
func DefaultArchiveOptions() ArchiveOptions {
	return ArchiveOptions{
		CompressionLevel:   DefaultCompressionLevel,
		FrameTargetKB:      DefaultFrameTargetKB,
		ActiveGraceSeconds: IntPtr(DefaultActiveGraceSeconds),
	}
}

// ArchiveOptionsFromConfig builds ArchiveOptions from resolved config settings.
func ArchiveOptionsFromConfig(cfg *config.Config) ArchiveOptions {
	opts := DefaultArchiveOptions()
	if cfg == nil {
		return opts
	}
	opts.IncludeAntigravityDB = cfg.ArchiveIncludeAntigravityDB
	opts.IncludeOpenCodeEvents = cfg.ArchiveIncludeOpenCodeEvents
	opts.IncludeKimiServerEvents = cfg.ArchiveIncludeKimiServerEvents
	if cfg.ArchiveCompressionLevel > 0 {
		opts.CompressionLevel = cfg.ArchiveCompressionLevel
	}
	if cfg.ArchiveFrameTargetKB > 0 {
		opts.FrameTargetKB = cfg.ArchiveFrameTargetKB
	}
	return opts
}

// EffectiveGraceSeconds returns the active-session mtime grace window in seconds.
// A nil ActiveGraceSeconds defaults to DefaultActiveGraceSeconds (300); an
// explicit pointer to 0 disables the grace check.
func (o ArchiveOptions) EffectiveGraceSeconds() int {
	if o.ActiveGraceSeconds == nil {
		return DefaultActiveGraceSeconds
	}
	if *o.ActiveGraceSeconds < 0 {
		return 0
	}
	return *o.ActiveGraceSeconds
}

// EffectiveCompressionLevel returns the zstd compression level (default 6).
func (o ArchiveOptions) EffectiveCompressionLevel() int {
	if o.CompressionLevel <= 0 {
		return DefaultCompressionLevel
	}
	return o.CompressionLevel
}

// EffectiveFrameTargetKB returns the canonical frame target size in KiB (default 1024).
func (o ArchiveOptions) EffectiveFrameTargetKB() int {
	if o.FrameTargetKB <= 0 {
		return DefaultFrameTargetKB
	}
	return o.FrameTargetKB
}

// ArchivePlanItem describes one atomic root session tree discovered for archival.
type ArchivePlanItem struct {
	Agent              string                 `json:"agent"`
	RootSessionID      string                 `json:"root_session_id"`
	SessionIDs         []string               `json:"session_ids"`
	Title              string                 `json:"title"`
	Cwd                string                 `json:"cwd"`
	FirstTS            int64                  `json:"first_ts"`
	LastTS             int64                  `json:"last_ts"`
	EstimatedBytes     int64                  `json:"estimated_bytes"`
	NativeArchived     bool                   `json:"native_archived"`
	OrphanSubagent     bool                   `json:"orphan_subagent"`
	ActiveReason       string                 `json:"active_reason"`
	SourceFingerprints map[string]Fingerprint `json:"source_fingerprints"`
	Meta               map[string]any         `json:"-"`
}

// CacheAdvisory describes a large rebuildable non-session cache or upgrade backup.
type CacheAdvisory struct {
	ID              string `json:"id"`
	Agent           string `json:"agent"`
	Path            string `json:"path"`
	Bytes           int64  `json:"bytes"`
	Description     string `json:"description"`
	SafeWhenOffline bool   `json:"safe_when_offline"`
}

// ArchivePlanResult is the output of PlanArchive.
type ArchivePlanResult struct {
	Items               []ArchivePlanItem `json:"items"`
	SkippedActive       []ArchivePlanItem `json:"skipped_active"`
	CacheAdvisories     []CacheAdvisory   `json:"cache_advisories"`
	TotalEstimatedBytes int64             `json:"total_estimated_bytes"`
	SkippedBytes        int64             `json:"skipped_bytes"`
}

// CollectResult is returned by AgentArchiver.CollectTree.
type CollectResult struct {
	Sessions          []archive.CanonicalSessionInput
	RawEntries        []archive.RawEntry
	ExcludedRedundant []string
	NativeArchived    bool
	OrphanSubagent    bool
	IncludeNativeDB   bool
	Restorable        bool
	RestoreSpec       map[string]any
}

// PurgeSkipItem records one root session skipped during purge.
type PurgeSkipItem struct {
	ArchiveID     string `json:"archive_id,omitempty"`
	Agent         string `json:"agent,omitempty"`
	RootSessionID string `json:"root_session_id"`
	Reason        string `json:"reason"`
}

// PurgeAgentResult is returned by AgentArchiver.PurgeTrees.
type PurgeAgentResult struct {
	PurgedRootIDs []string        `json:"purged_root_ids"`
	Skipped       []PurgeSkipItem `json:"skipped"`
	RemovedCount  int             `json:"removed_count,omitempty"`
	Extra         map[string]any  `json:"extra,omitempty"`
}

// RestoreBundleOptions configures AgentArchiver.RestoreBundle.
type RestoreBundleOptions struct {
	TargetRoot string
	Force      bool
}

// RestoreBundleResult is returned by AgentArchiver.RestoreBundle.
type RestoreBundleResult struct {
	RestoredPaths []string       `json:"restored_paths"`
	TargetRoot    string         `json:"target_root"`
	Extra         map[string]any `json:"extra,omitempty"`
}

// ArchivedRecord describes one published `.sdx` bundle from RunArchive.
type ArchivedRecord struct {
	ArchiveID            string   `json:"archive_id"`
	Agent                string   `json:"agent"`
	RootSessionID        string   `json:"root_session_id"`
	SessionIDs           []string `json:"session_ids"`
	Path                 string   `json:"path"`
	Relpath              string   `json:"relpath"`
	BundleSHA256         string   `json:"bundle_sha256"`
	CanonicalTreeSHA256  string   `json:"canonical_tree_sha256"`
	BundleBytes          int64    `json:"bundle_bytes"`
	EstimatedSourceBytes int64    `json:"estimated_source_bytes"`
	IndexRebound         bool     `json:"index_rebound,omitempty"`
}

// ArchiveSkipItem records one session skipped during RunArchive because it became active.
type ArchiveSkipItem struct {
	Agent         string `json:"agent"`
	RootSessionID string `json:"root_session_id"`
	Reason        string `json:"reason"`
}

// ArchiveFailureItem records one session that failed during RunArchive or PurgeSourcesForBatch.
type ArchiveFailureItem struct {
	ArchiveID     string `json:"archive_id,omitempty"`
	Agent         string `json:"agent"`
	RootSessionID string `json:"root_session_id"`
	Error         string `json:"error"`
}

// PurgeRecord describes one root session tree whose live source was safely purged.
type PurgeRecord struct {
	ArchiveID     string   `json:"archive_id"`
	Agent         string   `json:"agent"`
	RootSessionID string   `json:"root_session_id"`
	SessionIDs    []string `json:"session_ids,omitempty"`
	Relpath       string   `json:"relpath"`
}

// ArchiveRunResult is returned by RunArchive.
type ArchiveRunResult struct {
	BatchID          string                       `json:"batch_id"`
	MountID          string                       `json:"mount_id"`
	ArchiveRoot      string                       `json:"archive_root"`
	Archived         []ArchivedRecord             `json:"archived"`
	ArchivedCount    int                          `json:"archived_count"`
	SkippedActive    []ArchiveSkipItem            `json:"skipped_active"`
	Failed           []ArchiveFailureItem         `json:"failed"`
	PurgeSource      bool                         `json:"purge_source"`
	Purged           []PurgeRecord                `json:"purged"`
	PurgedCount      int                          `json:"purged_count"`
	PurgeSkipped     []PurgeSkipItem              `json:"purge_skipped"`
	PurgeDetails     map[string]*PurgeAgentResult `json:"purge_details"`
	TotalBundleBytes int64                        `json:"total_bundle_bytes"`
	TotalSourceBytes int64                        `json:"total_source_bytes"`
}

// PurgeBatchResult is returned by PurgeSourcesForBatch.
type PurgeBatchResult struct {
	BatchID      string                       `json:"batch_id"`
	Purged       []PurgeRecord                `json:"purged"`
	PurgedCount  int                          `json:"purged_count"`
	Skipped      []PurgeSkipItem              `json:"skipped"`
	Errors       []ArchiveFailureItem         `json:"errors"`
	PurgeDetails map[string]*PurgeAgentResult `json:"purge_details"`
}

// ArchivedBundleRef identifies one on-disk `.sdx` bundle covering a session tree.
type ArchivedBundleRef struct {
	MountID       string   `json:"mount_id"`
	MountLabel    string   `json:"mount_label"`
	MountRoot     string   `json:"mount_root"`
	Relpath       string   `json:"relpath"`
	Path          string   `json:"path"`
	ArchiveID     string   `json:"archive_id"`
	RootSessionID string   `json:"root_session_id"`
	SessionIDs    []string `json:"session_ids"`
	BundleBytes   int64    `json:"bundle_bytes"`
	ArchivedAt    int64    `json:"archived_at"`
	Restorable    bool     `json:"restorable"`
	Online        bool     `json:"online"`
}

// DeletePlanItem describes one atomic session tree (live, archived, dual-resident,
// or stale-index-only) evaluated for permanent deletion.
type DeletePlanItem struct {
	Agent             string              `json:"agent"`
	RootSessionID     string              `json:"root_session_id"`
	SessionIDs        []string            `json:"session_ids"`
	TreeCount         int                 `json:"tree_count"`
	Title             string              `json:"title"`
	Cwd               string              `json:"cwd"`
	FirstTS           int64               `json:"first_ts"`
	LastTS            int64               `json:"last_ts"`
	HasLive           bool                `json:"has_live"`
	LiveBytes         int64               `json:"live_bytes"`
	HasArchive        bool                `json:"has_archive"`
	ArchiveBytes      int64               `json:"archive_bytes"`
	TotalBytes        int64               `json:"total_bytes"`
	ArchiveOffline    bool                `json:"archive_offline"`
	OfflineMountID    string              `json:"offline_mount_id"`
	OfflineMountLabel string              `json:"offline_mount_label"`
	OfflineMountPath  string              `json:"offline_mount_path"`
	StaleIndexOnly    bool                `json:"stale_index_only"`
	ActiveReason      string              `json:"active_reason"`
	IsChildLookup     bool                `json:"is_child_lookup"`
	ArchiveBundles    []ArchivedBundleRef `json:"archive_bundles"`
	LiveItem          *ArchivePlanItem    `json:"-"`
}

// syncDerived recomputes TreeCount and TotalBytes.
func (d *DeletePlanItem) syncDerived() {
	d.TotalBytes = d.LiveBytes + d.ArchiveBytes
	if len(d.SessionIDs) > 0 {
		d.TreeCount = len(d.SessionIDs)
	} else {
		d.TreeCount = 1
	}
}

// DeletePlanResult is the output of PlanDelete.
type DeletePlanResult struct {
	Scope             string           `json:"scope"`
	Items             []DeletePlanItem `json:"items"`
	SkippedActive     []DeletePlanItem `json:"skipped_active"`
	OfflineBlocked    []DeletePlanItem `json:"offline_blocked"`
	TotalLiveBytes    int64            `json:"total_live_bytes"`
	TotalArchiveBytes int64            `json:"total_archive_bytes"`
	TotalBytes        int64            `json:"total_bytes"`
	SkippedBytes      int64            `json:"skipped_bytes"`
}

// ProgressFunc receives optional lifecycle progress callbacks.
type ProgressFunc func(phase string, current, total int, item any)

// PlanArchiveOptions configures PlanArchive.
type PlanArchiveOptions struct {
	Agents             []string
	OlderThanDays      *float64
	BeforeTS           *int64
	CwdGlob            string
	SessionIDs         []string
	NativeArchivedOnly bool
	MinBytes           int64
	IncludeCaches      *bool // nil defaults to true
	Archive            ArchiveOptions
}

// RunArchiveOptions configures RunArchive.
type RunArchiveOptions struct {
	Plan        *ArchivePlanResult // If nil, PlanArchive(idx, cfg, PlanOptions) is computed automatically.
	PlanOptions PlanArchiveOptions // Used only when Plan == nil.
	ArchiveRoot string             // Defaults to cfg.EffectiveArchiveDir().
	PurgeSource bool               // Safe default: false.
	Archive     ArchiveOptions
	Progress    ProgressFunc
}

// PurgeBatchOptions configures PurgeSourcesForBatch.
type PurgeBatchOptions struct {
	ArchiveRoot string   // Defaults to cfg.EffectiveArchiveDir().
	ArchiveIDs  []string // Optional subset of archive IDs.
	Archive     ArchiveOptions
	Progress    ProgressFunc
}

// DeleteOptions configures both PlanDelete and DeleteSessions.
type DeleteOptions struct {
	Plan               *DeletePlanResult // Optional precomputed plan (DeleteSessions only).
	Agents             []string
	OlderThanDays      *float64
	BeforeTS           *int64
	CwdGlob            string
	SessionIDs         []string
	BatchID            string // Optional archive batch_id from ledger.jsonl.
	ArchiveRoot        string // Optional archive root for BatchID lookup.
	NativeArchivedOnly bool
	MinBytes           int64
	Scope              string // "all" (default), "live", "archive" (alias "archived")
	DryRun             bool   // DeleteSessions only: preview without mutating disk or index.
	CompactIndex       bool   // DeleteSessions only: compact index after deletion.
	RescanHook         func(agents []string, archiveOnly bool) error
	Archive            ArchiveOptions
	Progress           ProgressFunc
}

// DeletedRecord describes one deleted session tree in DeleteResult.
type DeletedRecord struct {
	Agent            string   `json:"agent"`
	RootSessionID    string   `json:"root_session_id"`
	SessionIDs       []string `json:"session_ids"`
	TreeCount        int      `json:"tree_count"`
	Title            string   `json:"title"`
	LiveDeleted      bool     `json:"live_deleted"`
	ArchiveDeleted   bool     `json:"archive_deleted"`
	StaleIndexPruned bool     `json:"stale_index_pruned"`
	LiveBytes        int64    `json:"live_bytes"`
	ArchiveBytes     int64    `json:"archive_bytes"`
	DeletedBundles   []string `json:"deleted_bundles"`
	SurvivingStorage string   `json:"surviving_storage"`
}

// OfflineBlockedItem records a session tree blocked from deletion due to an offline mount.
type OfflineBlockedItem struct {
	Agent         string `json:"agent"`
	RootSessionID string `json:"root_session_id"`
	MountID       string `json:"mount_id"`
	Label         string `json:"label"`
	RootPath      string `json:"root_path"`
}

// DeleteResult is returned by DeleteSessions.
type DeleteResult struct {
	DryRun                  bool                         `json:"dry_run,omitempty"`
	Scope                   string                       `json:"scope"`
	Plan                    *DeletePlanResult            `json:"plan,omitempty"`
	Deleted                 []DeletedRecord              `json:"deleted"`
	DeletedCount            int                          `json:"deleted_count"`
	LiveDeletedCount        int                          `json:"live_deleted_count"`
	ArchiveDeletedCount     int                          `json:"archive_deleted_count"`
	StalePrunedCount        int                          `json:"stale_pruned_count"`
	ReclaimedLiveBytes      int64                        `json:"reclaimed_live_bytes"`
	ReclaimedArchiveBytes   int64                        `json:"reclaimed_archive_bytes"`
	ReclaimedBytes          int64                        `json:"reclaimed_bytes"`
	SkippedActive           []ArchiveSkipItem            `json:"skipped_active"`
	OfflineBlocked          []OfflineBlockedItem         `json:"offline_blocked"`
	Errors                  []ArchiveFailureItem         `json:"errors"`
	LiveDetails             map[string]*PurgeAgentResult `json:"live_details"`
	CompactIndexRecommended bool                         `json:"compact_index_recommended"`
	IndexCompacted          bool                         `json:"index_compacted,omitempty"`
	NeedsLiveRescan         []string                     `json:"needs_live_rescan,omitempty"`
	NeedsArchiveRescan      []string                     `json:"needs_archive_rescan,omitempty"`
}

// RestoreOptions configures PlanRestore, RestoreSession, and RestoreBundleFile.
type RestoreOptions struct {
	BundlePath string // Optional explicit `.sdx` path (bypasses index lookup when set).
	TargetRoot string // Optional override destination directory.
	Force      bool
	Archive    ArchiveOptions
}

// RestorePlanResult is returned by PlanRestore.
type RestorePlanResult struct {
	Agent             string   `json:"agent"`
	SessionID         string   `json:"session_id"`
	RootSessionID     string   `json:"root_session_id"`
	SessionIDs        []string `json:"session_ids"`
	TreeCount         int      `json:"tree_count"`
	ArchiveID         string   `json:"archive_id"`
	MountID           string   `json:"mount_id"`
	Relpath           string   `json:"relpath"`
	BundlePath        string   `json:"bundle_path"`
	BundleBytes       int64    `json:"bundle_bytes"`
	Restorable        bool     `json:"restorable"`
	IncludeNativeDB   bool     `json:"include_native_db"`
	HasLive           bool     `json:"has_live"`
	DefaultTargetRoot string   `json:"default_target_root"`
	Warnings          []string `json:"warnings"`
}

// RestoreResult is returned by RestoreSession and RestoreBundleFile.
type RestoreResult struct {
	Agent         string         `json:"agent"`
	SessionID     string         `json:"session_id,omitempty"`
	RootSessionID string         `json:"root_session_id"`
	ArchiveID     string         `json:"archive_id"`
	MountID       string         `json:"mount_id,omitempty"`
	Relpath       string         `json:"relpath,omitempty"`
	TargetRoot    string         `json:"target_root"`
	Force         bool           `json:"force"`
	RestoredPaths []string       `json:"restored_paths"`
	Extra         map[string]any `json:"extra,omitempty"`
}

// CleanCachesOptions configures CleanCaches.
type CleanCachesOptions struct {
	Agents []string
	IDs    []string
	DryRun *bool // nil defaults to true
}

// CacheSkipItem records a cache advisory skipped because it is currently active/locked.
type CacheSkipItem struct {
	CacheAdvisory
	Reason string `json:"reason"`
}

// CacheCleanResult is returned by CleanCaches.
type CacheCleanResult struct {
	DryRun         bool            `json:"dry_run"`
	Cleaned        []CacheAdvisory `json:"cleaned"`
	CleanedCount   int             `json:"cleaned_count"`
	Skipped        []CacheSkipItem `json:"skipped"`
	ReclaimedBytes int64           `json:"reclaimed_bytes"`
}

// ---------------------------------------------------------------------------
// AgentArchiver Interface & Default BaseArchiver
// ---------------------------------------------------------------------------

// AgentArchiver defines the per-agent lossless archival, active-session guard,
// safe batch purge, native restore, and non-session cache advisory contract.
//
// Implementations (JSONL agents in jsonl_agents.go, SQLite agents in
// sqlite_agents.go, IDE agents in ide_agents.go) register themselves via
// RegisterArchiver in init() and may embed BaseArchiver for default no-op
// ScanCaches, CheckCacheSafe, BeginPlanBatch, and EndPlanBatch methods.
type AgentArchiver interface {
	// Agent returns the canonical lowercase agent identifier (e.g. "claude").
	Agent() string
	// DiscoverTrees discovers all root session trees on disk for this agent.
	// When sessionIDs is non-nil, discovery may narrow to matching session trees.
	DiscoverTrees(opts ArchiveOptions, sessionIDs map[string]struct{}) ([]ArchivePlanItem, error)
	// CheckActive returns a non-empty reason string when item is active/locked, or "".
	CheckActive(item *ArchivePlanItem, opts ArchiveOptions) string
	// CollectTree collects canonical sessions, verbatim raw entries, and archive metadata.
	CollectTree(item *ArchivePlanItem, opts ArchiveOptions) (*CollectResult, error)
	// PurgeTrees safely purges verified source trees in a single batch per agent
	// (enabling single SQLite VACUUM INTO compaction for DB-backed agents).
	PurgeTrees(items []ArchivePlanItem, opts ArchiveOptions) (*PurgeAgentResult, error)
	// RestoreBundle restores an extracted, verified `.sdx` bundle back to native storage.
	RestoreBundle(manifest *archive.BundleManifest, rawDir string, opts RestoreBundleOptions) (*RestoreBundleResult, error)
	// ScanCaches returns advisories for large rebuildable caches/backups.
	ScanCaches() ([]CacheAdvisory, error)
	// CheckCacheSafe returns a non-empty reason if advisory cannot be safely deleted right now.
	CheckCacheSafe(advisory CacheAdvisory) string
	// BeginPlanBatch is called once before checking active guards across a batch of items.
	BeginPlanBatch(opts ArchiveOptions)
	// EndPlanBatch is called after PlanArchive / PlanDelete finishes checking this archiver.
	EndPlanBatch()
}

// BaseArchiver provides default no-op implementations for optional AgentArchiver
// hooks (ScanCaches, CheckCacheSafe, BeginPlanBatch, EndPlanBatch) and holds Cfg.
type BaseArchiver struct {
	Cfg *config.Config
}

func (BaseArchiver) ScanCaches() ([]CacheAdvisory, error) { return nil, nil }
func (BaseArchiver) CheckCacheSafe(CacheAdvisory) string  { return "" }
func (BaseArchiver) BeginPlanBatch(ArchiveOptions)        {}
func (BaseArchiver) EndPlanBatch()                        {}

// ---------------------------------------------------------------------------
// Cross-Platform Safety, Fingerprint, Hash, and Filesystem Helpers
// ---------------------------------------------------------------------------

// IsRecentMTime reports whether mtimeNS falls within graceSeconds of time.Now().
func IsRecentMTime(mtimeNS int64, graceSeconds int) bool {
	return IsRecentMTimeAt(mtimeNS, graceSeconds, time.Now().UnixNano())
}

// IsRecentMTimeAt reports whether mtimeNS falls within graceSeconds of nowNS.
func IsRecentMTimeAt(mtimeNS int64, graceSeconds int, nowNS int64) bool {
	if graceSeconds <= 0 || mtimeNS <= 0 {
		return false
	}
	return (nowNS - mtimeNS) < int64(graceSeconds)*int64(time.Second)
}

// IsRecentTSMs reports whether epoch-ms tsMs falls within graceSeconds of time.Now().
func IsRecentTSMs(tsMs int64, graceSeconds int) bool {
	return IsRecentTSMsAt(tsMs, graceSeconds, time.Now().UnixMilli())
}

// IsRecentTSMsAt reports whether epoch-ms tsMs falls within graceSeconds of nowMs.
func IsRecentTSMsAt(tsMs int64, graceSeconds int, nowMs int64) bool {
	if graceSeconds <= 0 || tsMs <= 0 {
		return false
	}
	return (nowMs - tsMs) < int64(graceSeconds)*1000
}

// PathFingerprint returns (size, mtime_ns) via os.Lstat (never follows symlinks).
func PathFingerprint(path string) (Fingerprint, bool) {
	st, err := os.Lstat(path)
	if err != nil {
		return Fingerprint{}, false
	}
	return Fingerprint{
		Size:    st.Size(),
		MtimeNS: st.ModTime().UnixNano(),
	}, true
}

// VerifyFingerprintsUnchanged checks that every recorded path still has the
// exact same (size, mtime_ns). Returns "" when unchanged, or a reason on drift.
func VerifyFingerprintsUnchanged(fps map[string]Fingerprint) string {
	if len(fps) == 0 {
		return ""
	}
	paths := make([]string, 0, len(fps))
	for p := range fps {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, rawPath := range paths {
		exp := fps[rawPath]
		cur, ok := PathFingerprint(rawPath)
		if !ok {
			return fmt.Sprintf("source file missing since plan: %s", rawPath)
		}
		if cur != exp {
			return fmt.Sprintf("source file modified during archive: %s", rawPath)
		}
	}
	return ""
}

// FileSHA256 streams a file and returns its lowercase hex SHA-256 digest.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// BytesSHA256 returns the lowercase hex SHA-256 digest of data.
func BytesSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// DirSizeBytes sums regular file sizes under path without following symlinks.
func DirSizeBytes(path string) int64 {
	st, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return 0
	}
	if st.Mode().IsRegular() {
		return st.Size()
	}
	if !st.IsDir() {
		return 0
	}
	var total int64
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// MaxMTimeNS returns the maximum mtime (in nanoseconds) across regular files
// and directory trees without following symlinks.
func MaxMTimeNS(paths []string) int64 {
	var best int64
	for _, p := range paths {
		if p == "" {
			continue
		}
		st, err := os.Lstat(p)
		if err != nil {
			continue
		}
		if st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if st.Mode().IsRegular() {
			if ns := st.ModTime().UnixNano(); ns > best {
				best = ns
			}
			continue
		}
		if !st.IsDir() {
			continue
		}
		_ = filepath.WalkDir(p, func(_ string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type().IsRegular() {
				if info, err := d.Info(); err == nil {
					if ns := info.ModTime().UnixNano(); ns > best {
						best = ns
					}
				}
			}
			return nil
		})
	}
	return best
}

// SafeUnlink removes a single file or symlink without following it (and refuses
// directories). Clears read-only bits on regular files before removal.
// Returns true if the path was removed.
func SafeUnlink(path string) bool {
	st, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if st.IsDir() {
		return false
	}
	if st.Mode()&os.ModeSymlink == 0 {
		_ = os.Chmod(path, st.Mode()|0o600)
	}
	if err := os.Remove(path); err != nil {
		return false
	}
	return true
}

// SafeRmtree recursively removes path, clearing read-only permission bits on
// files and directories when needed, and NEVER follows symlinks outside root.
func SafeRmtree(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		if st.Mode()&os.ModeSymlink == 0 {
			_ = os.Chmod(path, st.Mode()|0o600)
		}
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	// Ensure the root directory itself is traversable and writable before walking.
	_ = os.Chmod(path, st.Mode()|0o700)

	// Walk without following symlinks, relaxing permissions top-down so read-only
	// nested directories and files can always be entered and unlinked cleanly.
	var chmodDir func(dir string)
	chmodDir = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			_ = os.Chmod(dir, 0o700)
			entries, err = os.ReadDir(dir)
			if err != nil {
				return
			}
		}
		for _, ent := range entries {
			child := filepath.Join(dir, ent.Name())
			cst, lerr := os.Lstat(child)
			if lerr != nil {
				continue
			}
			if cst.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if cst.IsDir() {
				_ = os.Chmod(child, cst.Mode()|0o700)
				chmodDir(child)
			} else {
				_ = os.Chmod(child, cst.Mode()|0o600)
			}
		}
	}
	chmodDir(path)

	if err := os.RemoveAll(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return nil
}

// AtomicWriteBytes atomically writes data to path via temp sibling + fsync + rename.
func AtomicWriteBytes(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, fmt.Sprintf(".%s.*.tmp", filepath.Base(path)))
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// CollectFileEntry builds an archive.RawEntry for srcPath without following symlinks.
// Returns nil if srcPath does not exist or is neither a regular file nor a symlink.
func CollectFileEntry(srcPath, relpath, category string, extra map[string]any) *archive.RawEntry {
	st, err := os.Lstat(srcPath)
	if err != nil {
		return nil
	}
	normRel := strings.TrimLeft(strings.ReplaceAll(relpath, `\`, "/"), "/")
	effCat := category
	if effCat == "" {
		effCat = "sidecar"
	}
	var extraCopy map[string]any
	if len(extra) > 0 {
		extraCopy = make(map[string]any, len(extra))
		for k, v := range extra {
			extraCopy[k] = v
		}
	}
	if st.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(srcPath)
		if err != nil {
			target = ""
		}
		return &archive.RawEntry{
			Relpath:       normRel,
			Category:      effCat,
			SymlinkTarget: &target,
			MtimeNs:       st.ModTime().UnixNano(),
			Extra:         extraCopy,
		}
	}
	if !st.Mode().IsRegular() {
		return nil
	}
	if effCat == "sidecar" {
		ext := strings.ToLower(filepath.Ext(srcPath))
		if _, isMedia := archive.MediaExtensions[ext]; isMedia {
			effCat = "media"
		}
	}
	return &archive.RawEntry{
		Relpath:  normRel,
		SrcPath:  srcPath,
		Category: effCat,
		MtimeNs:  st.ModTime().UnixNano(),
		Extra:    extraCopy,
	}
}

// CollectDirEntries deterministically walks baseDir (never following symlinks)
// and collects regular files and symlink records into archive.RawEntry values.
// If skipFn is non-nil and returns true for an entry, that file or directory
// subtree is omitted.
func CollectDirEntries(
	baseDir, relPrefix, category string,
	skipFn func(absPath, relSub string) bool,
) []archive.RawEntry {
	st, err := os.Stat(baseDir)
	if err != nil || !st.IsDir() {
		return nil
	}
	prefix := strings.Trim(strings.ReplaceAll(relPrefix, `\`, "/"), "/")
	var entries []archive.RawEntry

	var walk func(curDir string)
	walk = func(curDir string) {
		dirEntries, err := os.ReadDir(curDir)
		if err != nil {
			return
		}
		sort.Slice(dirEntries, func(i, j int) bool {
			return dirEntries[i].Name() < dirEntries[j].Name()
		})
		var subDirs []string
		for _, de := range dirEntries {
			fullPath := filepath.Join(curDir, de.Name())
			rel, rerr := filepath.Rel(baseDir, fullPath)
			if rerr != nil {
				continue
			}
			relSub := filepath.ToSlash(rel)
			if skipFn != nil && skipFn(fullPath, relSub) {
				continue
			}
			fullRel := relSub
			if prefix != "" {
				fullRel = prefix + "/" + relSub
			}
			lst, lerr := os.Lstat(fullPath)
			if lerr != nil {
				continue
			}
			if lst.Mode()&os.ModeSymlink != 0 {
				if e := CollectFileEntry(fullPath, fullRel, category, nil); e != nil {
					entries = append(entries, *e)
				}
				continue
			}
			if lst.IsDir() {
				subDirs = append(subDirs, fullPath)
				continue
			}
			if e := CollectFileEntry(fullPath, fullRel, category, nil); e != nil {
				entries = append(entries, *e)
			}
		}
		for _, sd := range subDirs {
			walk(sd)
		}
	}
	walk(baseDir)
	return entries
}

// CopyRestoredFile copies src to dst preserving file permissions and timestamps.
// Refuses to overwrite an existing destination unless force is true.
func CopyRestoredFile(src, dst string, force bool) error {
	if _, err := os.Lstat(dst); err == nil {
		if !force {
			return model.NewArchiveError(
				fmt.Sprintf("restore target already exists (use force=true to overwrite): %s", dst),
			)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	perm := info.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Chtimes(dst, info.ModTime(), info.ModTime())
	return nil
}

// LoadExtractedRawManifest reads the raw manifest sidecar written by RestoreBundleFile.
func LoadExtractedRawManifest(rawDir string) *archive.RawManifest {
	candidates := []string{
		filepath.Join(rawDir, RawManifestSidecar),
		filepath.Join(rawDir, "manifest.json"),
		filepath.Join(rawDir, "raw", "manifest.json"),
	}
	for _, cand := range candidates {
		data, err := os.ReadFile(cand)
		if err != nil {
			continue
		}
		var rm archive.RawManifest
		if err := json.Unmarshal(data, &rm); err == nil && (rm.Schema != "" || len(rm.Entries) > 0 || len(rm.RestoreSpec) > 0) {
			return &rm
		}
	}
	return nil
}

// FindExtractedFile locates relpath inside rawDir regardless of extraction layout.
// Returns "" if not found.
func FindExtractedFile(rawDir, relpath string) string {
	norm := strings.TrimLeft(strings.ReplaceAll(relpath, `\`, "/"), "/")
	if norm == "" {
		return ""
	}
	direct := filepath.Join(rawDir, filepath.FromSlash(norm))
	if isRegularFile(direct) {
		return direct
	}
	for _, sub := range []string{"transcripts", "sidecars", "native_db", "media"} {
		cand := filepath.Join(rawDir, sub, filepath.FromSlash(norm))
		if isRegularFile(cand) {
			return cand
		}
	}
	if rm := LoadExtractedRawManifest(rawDir); rm != nil {
		for _, ent := range rm.Entries {
			if ent.Relpath != norm {
				continue
			}
			for _, candidate := range []string{ent.StoredMember, ent.TarPath} {
				if candidate == "" {
					continue
				}
				c1 := filepath.Join(rawDir, filepath.FromSlash(strings.TrimPrefix(candidate, "raw/")))
				if isRegularFile(c1) {
					return c1
				}
				c2 := filepath.Join(rawDir, filepath.FromSlash(candidate))
				if isRegularFile(c2) {
					return c2
				}
			}
		}
	}
	return ""
}

// ExtractedFile pairs a normalized forward-slash relpath with its absolute path in rawDir.
type ExtractedFile struct {
	Relpath string
	AbsPath string
}

// IterExtractedFiles walks rawDir and returns all extracted files matching prefix,
// sorted deterministically by Relpath and omitting raw manifest metadata sidecars.
func IterExtractedFiles(rawDir, prefix string) []ExtractedFile {
	normPrefix := strings.Trim(strings.ReplaceAll(prefix, `\`, "/"), "/")
	skipMeta := map[string]bool{
		RawManifestSidecar:  true,
		"manifest.json":     true,
		"raw/manifest.json": true,
	}
	seen := make(map[string]bool)
	var out []ExtractedFile
	_ = filepath.WalkDir(rawDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(rawDir, p)
		if err != nil {
			return nil
		}
		relN := strings.TrimLeft(filepath.ToSlash(rel), "/")
		if seen[relN] || skipMeta[relN] {
			return nil
		}
		if normPrefix != "" && relN != normPrefix && !strings.HasPrefix(relN, normPrefix+"/") {
			return nil
		}
		seen[relN] = true
		out = append(out, ExtractedFile{Relpath: relN, AbsPath: p})
		return nil
	})
	sort.Slice(out, func(i, j int) bool {
		return out[i].Relpath < out[j].Relpath
	})
	return out
}

func isRegularFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func isExistingDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func pathExistsAny(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}
