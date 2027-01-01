// Package scanner orchestrates incremental and full indexing across live AI
// coding-agent providers and immutable `.sdx` archive mounts.
package scanner

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/provider"
)

// ProgressFn receives human-readable scan progress lines.
type ProgressFn func(msg string)

// ScanOptions configures Scan and ScanConfig.
type ScanOptions struct {
	Ctx         context.Context
	Providers   map[string]provider.Provider
	Full        bool
	Only        []string // optional agent subset; merged with Agents
	Agents      []string // alias for Only
	Prune       bool
	ArchiveOnly bool
	Progress    ProgressFn
	Concurrency int // max parallel provider/source parse workers (0 = auto)
}

func (o ScanOptions) effectiveOnly() []string {
	seen := map[string]struct{}{}
	var out []string
	for _, list := range [][]string{o.Only, o.Agents} {
		for _, raw := range list {
			for _, part := range strings.Split(raw, ",") {
				a := strings.ToLower(strings.TrimSpace(part))
				if a == "" {
					continue
				}
				if _, ok := seen[a]; !ok {
					seen[a] = struct{}{}
					out = append(out, a)
				}
			}
		}
	}
	return out
}

func (o ScanOptions) effectiveConcurrency() int {
	if o.Concurrency > 0 {
		return o.Concurrency
	}
	n := runtime.NumCPU()
	if n > 4 {
		n = 4
	}
	if n < 1 {
		n = 1
	}
	return n
}

// AgentScanStat summarizes scan counters for one live provider.
type AgentScanStat struct {
	Sessions       int `json:"sessions"`
	SourcesScanned int `json:"sources_scanned"`
	SourcesSkipped int `json:"sources_skipped"`
	Messages       int `json:"messages"`
	Errors         int `json:"errors"`
}

// ArchiveScanStat summarizes scan counters across `.sdx` archive mounts.
type ArchiveScanStat struct {
	MountsOnline   int `json:"mounts_online"`
	MountsOffline  int `json:"mounts_offline"`
	Sessions       int `json:"sessions"`
	SourcesScanned int `json:"sources_scanned"`
	SourcesSkipped int `json:"sources_skipped"`
	Messages       int `json:"messages"`
	Errors         int `json:"errors"`
}

// ScanStats holds complete scan metrics matching Python ScanStats.to_dict().
type ScanStats struct {
	Agents    map[string]*AgentScanStat `json:"agents"`
	Archive   *ArchiveScanStat          `json:"archive,omitempty"`
	StartedAt float64                   `json:"-"`
	DurationS float64                   `json:"duration_s"`
}

// TotalMessages returns the sum of newly indexed messages across live agents and archives.
func (s *ScanStats) TotalMessages() int {
	if s == nil {
		return 0
	}
	total := 0
	for _, a := range s.Agents {
		if a != nil {
			total += a.Messages
		}
	}
	if s.Archive != nil {
		total += s.Archive.Messages
	}
	return total
}

// ToMap returns a map matching Python ScanStats.to_dict().
func (s *ScanStats) ToMap() map[string]any {
	out := map[string]any{
		"duration_s":       math.Round(s.DurationS*100) / 100,
		"agents":           s.Agents,
		"messages_indexed": s.TotalMessages(),
	}
	if s.Archive != nil {
		out["archive"] = s.Archive
	}
	return out
}

// ProviderOptionsFromConfig builds provider.Options from a resolved *config.Config.
func ProviderOptionsFromConfig(cfg *config.Config) provider.Options {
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

func normPathKey(p string) string {
	if p == "" {
		return ""
	}
	exp := config.ExpandPath(p)
	if abs, err := filepath.Abs(exp); err == nil {
		exp = abs
	}
	if eval, err := filepath.EvalSymlinks(exp); err == nil {
		return eval
	}
	return filepath.Clean(exp)
}

// SyncArchiveMounts probes configured archive mounts and synchronizes their
// online/offline status in the index's archive_mounts table.
func SyncArchiveMounts(idx *index.Index, cfg *config.Config) (online []model.ArchiveMount, offline []model.ArchiveMount, err error) {
	if cfg == nil {
		return nil, nil, nil
	}
	probed := cfg.ResolvedArchiveMounts()
	onlineIDs := make(map[string]struct{})
	for _, m := range probed {
		if m.Online {
			online = append(online, m)
			onlineIDs[m.MountID] = struct{}{}
		} else {
			offline = append(offline, m)
		}
	}

	existing, err := idx.ListArchiveMounts()
	if err != nil {
		return online, offline, err
	}
	existingByPath := make(map[string][]index.ArchiveMountRow)
	for _, row := range existing {
		if row.RootPath != "" {
			pk := normPathKey(row.RootPath)
			existingByPath[pk] = append(existingByPath[pk], row)
		}
	}

	err = idx.WithTx(context.Background(), func(tx *index.Tx) error {
		for _, row := range existing {
			if _, ok := onlineIDs[row.MountID]; !ok {
				if err := tx.SetMountOnline(row.MountID, false); err != nil {
					return err
				}
			}
		}
		for _, m := range online {
			pk := normPathKey(m.RootPath)
			for _, oldRow := range existingByPath[pk] {
				if oldRow.MountID != m.MountID && oldRow.Sessions == 0 {
					var dummy int
					srcErr := tx.SQLTx().QueryRow("SELECT 1 FROM sources WHERE mount_id = ? LIMIT 1", oldRow.MountID).Scan(&dummy)
					if srcErr == sql.ErrNoRows {
						if _, err := tx.SQLTx().Exec("DELETE FROM archive_mounts WHERE mount_id = ?", oldRow.MountID); err != nil {
							return err
						}
					}
				}
			}
			if err := tx.UpsertArchiveMount(m); err != nil {
				return err
			}
		}
		for _, m := range offline {
			pk := normPathKey(m.RootPath)
			if _, exists := existingByPath[pk]; !exists {
				if err := tx.UpsertArchiveMount(m); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return online, offline, err
}

// Scan runs an incremental (or full) scan across live providers and `.sdx` archive mounts.
func Scan(idx *index.Index, cfg *config.Config, opts ScanOptions) (*ScanStats, error) {
	ctx := opts.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	progress := opts.Progress
	if progress == nil {
		progress = func(string) {}
	}
	only := opts.effectiveOnly()
	onlySet := make(map[string]struct{}, len(only))
	for _, a := range only {
		onlySet[a] = struct{}{}
	}

	var onlineMounts, offlineMounts []model.ArchiveMount
	var err error
	if opts.Full {
		if len(only) > 0 {
			onlineMounts, offlineMounts, err = SyncArchiveMounts(idx, cfg)
			if err != nil {
				return nil, err
			}
			for _, name := range only {
				if err := idx.DeleteAgentOnline(name, false); err != nil {
					return nil, err
				}
			}
		} else {
			if err := idx.Rebuild(); err != nil {
				return nil, err
			}
			onlineMounts, offlineMounts, err = SyncArchiveMounts(idx, cfg)
			if err != nil {
				return nil, err
			}
		}
	} else {
		onlineMounts, offlineMounts, err = SyncArchiveMounts(idx, cfg)
		if err != nil {
			return nil, err
		}
	}

	stats := &ScanStats{
		Agents:    make(map[string]*AgentScanStat),
		StartedAt: float64(time.Now().UnixNano()) / 1e9,
	}
	var thrArgs []int
	if cfg != nil {
		thrArgs = []int{cfg.CacheMissThreshold}
	}

	if !opts.ArchiveOnly {
		provs := opts.Providers
		if provs == nil {
			provs = provider.BuildProviders(ProviderOptionsFromConfig(cfg), only...)
		}
		names := make([]string, 0, len(provs))
		for name := range provs {
			if len(onlySet) > 0 {
				if _, ok := onlySet[name]; !ok {
					continue
				}
			}
			names = append(names, name)
		}
		sort.Strings(names)

		// Parallel discovery across all selected providers.
		type discResult struct {
			name     string
			sessions []model.SessionMeta
			err      error
		}
		discCh := make(chan discResult, len(names))
		sem := make(chan struct{}, opts.effectiveConcurrency())
		var wg sync.WaitGroup
		for _, name := range names {
			p := provs[name]
			wg.Add(1)
			go func(agentName string, prov provider.Provider) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					discCh <- discResult{name: agentName, err: ctx.Err()}
					return
				}
				sess, derr := prov.Discover()
				discCh <- discResult{name: agentName, sessions: sess, err: derr}
			}(name, p)
		}
		wg.Wait()
		close(discCh)

		discovered := make(map[string]discResult, len(names))
		for r := range discCh {
			discovered[r.name] = r
		}

		for _, name := range names {
			if ctx.Err() != nil {
				return stats, ctx.Err()
			}
			progress(fmt.Sprintf("[%s] scanning", name))
			dr := discovered[name]
			if dr.err != nil {
				progress(fmt.Sprintf("[%s] discover failed: %v", name, dr.err))
				stats.Agents[name] = &AgentScanStat{Errors: 1}
				continue
			}
			stats.Agents[name] = scanProvider(
				ctx,
				provs[name],
				dr.sessions,
				idx,
				opts.Full,
				opts.Prune,
				opts.effectiveConcurrency(),
				progress,
				thrArgs,
			)
		}
	}

	if len(onlineMounts) > 0 || len(offlineMounts) > 0 {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		if len(onlineMounts) > 0 {
			progress(fmt.Sprintf("[archive] scanning %d online mount(s)", len(onlineMounts)))
		}
		stats.Archive = scanArchives(ctx, idx, onlineMounts, offlineMounts, cfg, opts.Full, only, progress, thrArgs)
	}

	if opts.Prune && ctx.Err() == nil {
		pruned, perr := PruneMissingSources(idx, cfg)
		if perr != nil {
			progress(fmt.Sprintf("[prune] failed: %v", perr))
		} else if pruned > 0 {
			progress(fmt.Sprintf("[prune] removed %d missing source(s)", pruned))
		}
	}

	if ok, _ := idx.ToolsIndexed(); !ok && ctx.Err() == nil {
		progress("[index] building tool lookup index")
		_, _ = idx.BackfillMessageTools()
	}

	stats.DurationS = float64(time.Now().UnixNano())/1e9 - stats.StartedAt
	if len(only) == 0 || len(stats.Agents) > 0 || stats.Archive != nil {
		_ = idx.MarkScan()
	}
	return stats, nil
}

type archivedSnap struct {
	id       int64
	msgCount int
	lastTS   int64
}

type sourceWorkItem struct {
	sessionIdx int
	meta       model.SessionMeta
	srow       int64
	src        string
	size       int64
	mtimeNS    int64
	resume     bool
	prevState  map[string]any
	isArchived bool
}

type sourceParseResult struct {
	item         sourceWorkItem
	enrichedMeta model.SessionMeta
	records      []model.MessageRecord
	newState     map[string]any
	err          error
}

func scanProvider(
	ctx context.Context,
	prov provider.Provider,
	sessions []model.SessionMeta,
	idx *index.Index,
	full bool,
	prune bool,
	concurrency int,
	progress ProgressFn,
	thrArgs []int,
) *AgentScanStat {
	stat := &AgentScanStat{}

	// Snapshot sessions currently stored as 'archive' so live scanning never
	// mixes live messages into an archived row unless live strictly wins.
	archivedSnapshot := make(map[string]archivedSnap)
	if rows, err := idx.ReadConn().Query(
		"SELECT id, session_id, msg_count, last_ts FROM sessions WHERE agent=? AND storage='archive'",
		prov.Name(),
	); err == nil {
		for rows.Next() {
			var sid string
			var snap archivedSnap
			if rows.Scan(&snap.id, &sid, &snap.msgCount, &snap.lastTS) == nil {
				archivedSnapshot[sid] = snap
			}
		}
		_ = rows.Close()
	}

	metaBySID := make(map[string]model.SessionMeta, len(sessions))
	for _, m := range sessions {
		metaBySID[m.SessionID] = m
	}

	// Phase 1: Upsert non-archived sessions (batched in one transaction) and
	// collect changed sources to parse (deduplicating shared sources like SQLite
	// DBs so each source scans ONCE).
	srows := make([]int64, len(sessions))
	isArchFlags := make([]bool, len(sessions))
	failedSessions := make([]bool, len(sessions))
	handledSources := make(map[string]struct{})
	var work []sourceWorkItem

	if len(sessions) > 0 {
		if err := idx.WithTx(ctx, func(tx *index.Tx) error {
			for i, meta := range sessions {
				stat.Sessions++
				if snap, ok := archivedSnapshot[meta.SessionID]; ok {
					srows[i] = snap.id
					isArchFlags[i] = true
				} else {
					srow, uerr := tx.UpsertSession(meta, false)
					if uerr != nil {
						progress(fmt.Sprintf("[%s] upsert session %s failed: %v", prov.Name(), meta.SessionID, uerr))
						stat.Errors++
						failedSessions[i] = true
						continue
					}
					srows[i] = srow
				}
			}
			return nil
		}); err != nil {
			progress(fmt.Sprintf("[%s] upsert sessions batch failed: %v", prov.Name(), err))
			stat.Errors++
			return stat
		}
	}

	for i, meta := range sessions {
		if failedSessions[i] {
			continue
		}
		srcs := meta.Sources
		if len(srcs) == 0 && meta.FilePath != "" {
			srcs = []string{meta.FilePath}
		}
		for _, src := range srcs {
			if src == "" {
				continue
			}
			if _, seen := handledSources[src]; seen {
				stat.SourcesSkipped++
				continue
			}
			size, mtimeNS, err := prov.SourceFingerprint(src)
			if err != nil {
				stat.Errors++
				continue
			}
			var prev *index.SourceRow
			if !full {
				prev, _ = idx.GetSource(src)
			}
			if prev != nil && prev.Size == size && prev.MtimeNS == mtimeNS {
				stat.SourcesSkipped++
				handledSources[src] = struct{}{}
				continue
			}
			handledSources[src] = struct{}{}
			resume := prev != nil &&
				prov.SupportsAppend() &&
				(prov.Kind() != "jsonl" || size > prev.Size) &&
				!isArchFlags[i] &&
				!(prov.Kind() == "sqlite" && len(archivedSnapshot) > 0)
			var prevState map[string]any
			if resume && prev != nil {
				prevState = prev.State
			}
			work = append(work, sourceWorkItem{
				sessionIdx: i,
				meta:       meta,
				srow:       srows[i],
				src:        src,
				size:       size,
				mtimeNS:    mtimeNS,
				resume:     resume,
				prevState:  prevState,
				isArchived: isArchFlags[i],
			})
		}
	}

	// Phase 2 & 3: Stream-parse changed sources with a bounded worker pool and
	// commit each parsed source sequentially into SQLite as it finishes so peak
	// memory stays O(workers) rather than buffering the entire provider corpus.
	touchedSessions := make([]bool, len(sessions))
	boundRows := make(map[int64]struct{})

	commitResult := func(res sourceParseResult) {
		item := res.item
		if res.err != nil {
			progress(fmt.Sprintf("[%s] scan %s failed: %v", prov.Name(), item.src, res.err))
			stat.Errors++
			return
		}

		var bufferedForArchived map[string][]model.MessageRecord
		var liveRecords []model.MessageRecord
		for _, rec := range res.records {
			if _, isArch := archivedSnapshot[rec.SessionID]; isArch {
				if bufferedForArchived == nil {
					bufferedForArchived = make(map[string][]model.MessageRecord)
				}
				bufferedForArchived[rec.SessionID] = append(bufferedForArchived[rec.SessionID], rec)
			} else {
				liveRecords = append(liveRecords, rec)
			}
		}

		sessionKey := prov.Name() + ":" + item.meta.SessionID
		var txMsgs int
		var txBoundRows []int64
		var promotedSIDs []string
		err := idx.WithTx(ctx, func(tx *index.Tx) error {
			txMsgs = 0
			txBoundRows = txBoundRows[:0]
			promotedSIDs = promotedSIDs[:0]
			if !item.resume {
				if _, err := tx.DeleteMessagesForSrc(item.src); err != nil {
					return err
				}
			}
			for _, rec := range liveRecords {
				target, err := tx.EnsureSessionRow(rec.Agent, rec.SessionID, item.srow)
				if err != nil {
					return err
				}
				if _, err := tx.UpsertMessage(rec, target); err != nil {
					return err
				}
				txBoundRows = append(txBoundRows, target)
				txMsgs++
			}
			for sid, recs := range bufferedForArchived {
				arch, ok := archivedSnapshot[sid]
				if !ok {
					continue
				}
				liveCount := len(recs)
				var liveLastTS int64
				for _, r := range recs {
					if r.TSMs > liveLastTS {
						liveLastTS = r.TSMs
					}
				}
				if liveLastTS > arch.lastTS || liveCount > arch.msgCount {
					// Live strictly wins over archive.
					if _, err := tx.DeleteMessagesForSession(arch.id); err != nil {
						return err
					}
					if liveMeta, ok := metaBySID[sid]; ok {
						if _, err := tx.UpsertSession(liveMeta, true); err != nil {
							return err
						}
					} else {
						if _, err := tx.SQLTx().Exec(
							"UPDATE sessions SET storage='live', archive_mount='', archive_relpath='', archived_at=0, source_host='', root_session_id='', content_sha256='' WHERE id=?",
							arch.id,
						); err != nil {
							return err
						}
					}
					for _, rec := range recs {
						if _, err := tx.UpsertMessage(rec, arch.id); err != nil {
							return err
						}
						txMsgs++
					}
					txBoundRows = append(txBoundRows, arch.id)
					promotedSIDs = append(promotedSIDs, sid)
				}
			}
			return tx.SetSource(item.src, prov.Name(), sessionKey, item.size, item.mtimeNS, res.newState, "live", "")
		})
		if err != nil {
			progress(fmt.Sprintf("[%s] commit %s failed: %v", prov.Name(), item.src, err))
			stat.Errors++
			return
		}
		stat.Messages += txMsgs
		for _, rid := range txBoundRows {
			boundRows[rid] = struct{}{}
		}
		for _, sid := range promotedSIDs {
			delete(archivedSnapshot, sid)
			if sid == item.meta.SessionID {
				isArchFlags[item.sessionIdx] = false
			}
		}
		stat.SourcesScanned++
		touchedSessions[item.sessionIdx] = true
		sessions[item.sessionIdx] = mergeEnrichedMeta(sessions[item.sessionIdx], res.enrichedMeta)
	}

	workers := min(concurrency, len(work))
	if workers <= 1 {
		for _, item := range work {
			if ctx.Err() != nil {
				commitResult(sourceParseResult{item: item, err: ctx.Err()})
				continue
			}
			commitResult(parseOneSource(prov, item))
		}
	} else {
		buf := workers * 2
		jobs := make(chan int, buf)
		resultsCh := make(chan sourceParseResult, buf)
		go func() {
			defer close(jobs)
			for idxW := range work {
				select {
				case jobs <- idxW:
				case <-ctx.Done():
					return
				}
			}
		}()
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idxW := range jobs {
					if ctx.Err() != nil {
						resultsCh <- sourceParseResult{item: work[idxW], err: ctx.Err()}
						continue
					}
					resultsCh <- parseOneSource(prov, work[idxW])
				}
			}()
		}
		go func() {
			wg.Wait()
			close(resultsCh)
		}()
		for res := range resultsCh {
			commitResult(res)
		}
	}

	// Refresh session metadata/stats/titles in one batched transaction.
	_ = idx.WithTx(ctx, func(tx *index.Tx) error {
		refreshed := make(map[int64]struct{}, len(sessions)+len(boundRows))
		for i, meta := range sessions {
			if isArchFlags[i] || srows[i] <= 0 {
				continue
			}
			if touchedSessions[i] {
				if _, err := tx.UpsertSession(meta, false); err != nil {
					return err
				}
			} else if row, err := tx.GetSessionRow(srows[i]); err == nil && row != nil && row.MsgCount == 0 && row.LastTS == 0 && row.FirstTS == 0 {
				_, _ = tx.UpsertSession(meta, false)
			}
			if err := tx.RefreshSessionStats(srows[i], thrArgs...); err != nil {
				return err
			}
			if err := tx.FillSessionTitle(srows[i]); err != nil {
				return err
			}
			refreshed[srows[i]] = struct{}{}
		}
		for rowID := range boundRows {
			if _, done := refreshed[rowID]; done {
				continue
			}
			if err := tx.RefreshSessionStats(rowID, thrArgs...); err != nil {
				return err
			}
			if err := tx.FillSessionTitle(rowID); err != nil {
				return err
			}
		}
		return nil
	})

	// Drop stale live sessions for multi-session SQLite providers when prune=true.
	if prune && prov.Kind() == "sqlite" && stat.Errors == 0 {
		var staleLive []string
		if rows, err := idx.ReadConn().Query(
			"SELECT session_id FROM sessions WHERE agent=? AND storage='live'",
			prov.Name(),
		); err == nil {
			for rows.Next() {
				var sid string
				if rows.Scan(&sid) == nil {
					if _, ok := metaBySID[sid]; !ok {
						staleLive = append(staleLive, sid)
					}
				}
			}
			_ = rows.Close()
		}
		if len(staleLive) > 0 {
			_, _ = idx.DeleteSessions(prov.Name(), staleLive, "live", nil)
		}
	}

	return stat
}

func mergeEnrichedMeta(base, enriched model.SessionMeta) model.SessionMeta {
	if enriched.Title != "" {
		base.Title = enriched.Title
	}
	if enriched.Cwd != "" {
		base.Cwd = enriched.Cwd
	}
	if enriched.ParentSessionID != "" {
		base.ParentSessionID = enriched.ParentSessionID
	}
	if enriched.Subagent {
		base.Subagent = true
	}
	if enriched.FirstTS > 0 && (base.FirstTS == 0 || enriched.FirstTS < base.FirstTS) {
		base.FirstTS = enriched.FirstTS
	}
	if enriched.LastTS > base.LastTS {
		base.LastTS = enriched.LastTS
	}
	return base
}

func parseOneSource(prov provider.Provider, item sourceWorkItem) sourceParseResult {
	metaCopy := item.meta
	var recs []model.MessageRecord
	newState, err := prov.ScanSource(item.src, &metaCopy, item.prevState, func(rec model.MessageRecord) error {
		recs = append(recs, rec)
		return nil
	})
	return sourceParseResult{
		item:         item,
		enrichedMeta: metaCopy,
		records:      recs,
		newState:     newState,
		err:          err,
	}
}

type archiveCand struct {
	meta       model.SessionMeta
	uri        string
	mount      model.ArchiveMount
	mountID    string
	relpath    string
	size       int64
	mtimeNS    int64
	msgCount   int
	lastTS     int64
	archivedAt int64
}

func archiveCandidateBetter(a, b archiveCand) bool {
	if a.msgCount != b.msgCount {
		return a.msgCount > b.msgCount
	}
	if a.lastTS != b.lastTS {
		return a.lastTS > b.lastTS
	}
	if a.archivedAt != b.archivedAt {
		return a.archivedAt > b.archivedAt
	}
	if a.size != b.size {
		return a.size > b.size
	}
	if a.mount.Primary != b.mount.Primary {
		return a.mount.Primary
	}
	if a.mount.Removable != b.mount.Removable {
		return !a.mount.Removable
	}
	if a.mountID != b.mountID {
		return a.mountID > b.mountID
	}
	return a.relpath > b.relpath
}

func archiveExistingBetter(cand archiveCand, existing *index.SessionRow, prevSize int64, prevOnline bool) bool {
	if cand.msgCount != existing.MsgCount {
		return cand.msgCount > existing.MsgCount
	}
	if cand.lastTS != existing.LastTS {
		return cand.lastTS > existing.LastTS
	}
	if cand.archivedAt != existing.ArchivedAt {
		return cand.archivedAt > existing.ArchivedAt
	}
	if cand.size != prevSize {
		return cand.size > prevSize
	}
	return !prevOnline
}

func scanArchives(
	ctx context.Context,
	idx *index.Index,
	onlineMounts []model.ArchiveMount,
	offlineMounts []model.ArchiveMount,
	cfg *config.Config,
	full bool,
	only []string,
	progress ProgressFn,
	thrArgs []int,
) *ArchiveScanStat {
	stat := &ArchiveScanStat{
		MountsOnline:  len(onlineMounts),
		MountsOffline: len(offlineMounts),
	}
	if len(onlineMounts) == 0 {
		return stat
	}

	ap := archive.NewArchiveProvider(onlineMounts, only...)
	mountsByID := make(map[string]model.ArchiveMount, len(onlineMounts))
	for _, m := range onlineMounts {
		mountsByID[m.MountID] = m
	}

	discovered, err := ap.Discover()
	if err != nil {
		progress(fmt.Sprintf("[archive] discover failed: %v", err))
		stat.Errors++
		return stat
	}

	type bundleInfo struct {
		mount     model.ArchiveMount
		mountID   string
		relpath   string
		size      int64
		mtimeNS   int64
		msgCounts map[string]int
		failed    bool
	}
	bundleCache := make(map[string]*bundleInfo)
	type sessKey struct{ agent, sid string }
	winners := make(map[sessKey]archiveCand)
	allURIs := make(map[string]struct{})

	for _, meta := range discovered {
		uri := meta.FilePath
		allURIs[uri] = struct{}{}
		binfo, ok := bundleCache[uri]
		if !ok {
			binfo = &bundleInfo{}
			mid, rel, perr := archive.ParseSDXURI(uri)
			if perr != nil {
				binfo.failed = true
				stat.Errors++
			} else if m, mOK := mountsByID[mid]; !mOK {
				binfo.failed = true
				stat.Errors++
			} else {
				bp := filepath.Join(m.RootPath, filepath.FromSlash(rel))
				st, serr := os.Stat(bp)
				man, merr := archive.ReadManifest(bp)
				if serr != nil || merr != nil {
					progress(fmt.Sprintf("[archive] inspect %s failed: %v %v", uri, serr, merr))
					binfo.failed = true
					stat.Errors++
				} else {
					counts := make(map[string]int, len(man.Sessions))
					for _, s := range man.Sessions {
						if s.SessionID != "" {
							counts[s.SessionID] = s.MsgCount
						}
					}
					binfo.mount = m
					binfo.mountID = mid
					binfo.relpath = rel
					binfo.size = st.Size()
					binfo.mtimeNS = st.ModTime().UnixNano()
					binfo.msgCounts = counts
				}
			}
			bundleCache[uri] = binfo
		}
		if binfo.failed {
			continue
		}
		cand := archiveCand{
			meta:       meta,
			uri:        uri,
			mount:      binfo.mount,
			mountID:    binfo.mountID,
			relpath:    binfo.relpath,
			size:       binfo.size,
			mtimeNS:    binfo.mtimeNS,
			msgCount:   binfo.msgCounts[meta.SessionID],
			lastTS:     meta.LastTS,
			archivedAt: meta.ArchivedAt,
		}
		k := sessKey{agent: meta.Agent, sid: meta.SessionID}
		if prev, exists := winners[k]; !exists || archiveCandidateBetter(cand, prev) {
			winners[k] = cand
		}
	}

	bundlesToScan := make(map[string]map[sessKey]archiveCand)
	unchangedSessions := 0

	for k, cand := range winners {
		existing, _ := idx.GetSession(k.agent, k.sid)
		if existing == nil {
			if bundlesToScan[cand.uri] == nil {
				bundlesToScan[cand.uri] = make(map[sessKey]archiveCand)
			}
			bundlesToScan[cand.uri][k] = cand
			continue
		}
		if existing.Storage == "live" {
			// Live wins ONLY when strictly newer or larger.
			if existing.LastTS > cand.lastTS || existing.MsgCount > cand.msgCount {
				continue
			}
			if bundlesToScan[cand.uri] == nil {
				bundlesToScan[cand.uri] = make(map[sessKey]archiveCand)
			}
			bundlesToScan[cand.uri][k] = cand
		} else {
			sameBundle := existing.ArchiveMount == cand.mountID && existing.ArchiveRelpath == cand.relpath
			if sameBundle {
				var prevSrc *index.SourceRow
				if !full {
					prevSrc, _ = idx.GetSource(cand.uri)
				}
				if prevSrc != nil && prevSrc.Size == cand.size && prevSrc.MtimeNS == cand.mtimeNS {
					unchangedSessions++
					continue
				}
				if bundlesToScan[cand.uri] == nil {
					bundlesToScan[cand.uri] = make(map[sessKey]archiveCand)
				}
				bundlesToScan[cand.uri][k] = cand
			} else {
				var prevSize int64
				if existing.FilePath != "" {
					if ps, _ := idx.GetSource(existing.FilePath); ps != nil {
						prevSize = ps.Size
					}
				}
				_, prevOnline := mountsByID[existing.ArchiveMount]
				if archiveExistingBetter(cand, existing, prevSize, prevOnline) {
					if bundlesToScan[cand.uri] == nil {
						bundlesToScan[cand.uri] = make(map[sessKey]archiveCand)
					}
					bundlesToScan[cand.uri][k] = cand
				} else {
					unchangedSessions++
				}
			}
		}
	}

	var msgOpts index.UpsertMessageOptions
	if cfg != nil {
		msgOpts.TextCap = cfg.ArchiveStoreExcerptCap
		msgOpts.ToolOutputCap = cfg.ArchiveIndexToolOutputCap
	}

	scanURIs := make([]string, 0, len(bundlesToScan))
	for uri := range bundlesToScan {
		scanURIs = append(scanURIs, uri)
	}
	sort.Strings(scanURIs)

	for _, uri := range scanURIs {
		if ctx.Err() != nil {
			break
		}
		sessMap := bundlesToScan[uri]
		var firstCand archiveCand
		for _, c := range sessMap {
			firstCand = c
			break
		}
		metaCopy := firstCand.meta
		var recs []model.MessageRecord
		newState, scanErr := ap.ScanSource(uri, &metaCopy, nil, func(rec model.MessageRecord) error {
			recs = append(recs, rec)
			return nil
		})
		if scanErr != nil {
			progress(fmt.Sprintf("[archive] scan %s failed: %v", uri, scanErr))
			stat.Errors++
			continue
		}

		var txMsgs int
		err := idx.WithTx(ctx, func(tx *index.Tx) error {
			txMsgs = 0
			srowByKey := make(map[sessKey]int64, len(sessMap))
			for k, c := range sessMap {
				srow, err := tx.UpsertSession(c.meta, true)
				if err != nil {
					return err
				}
				if _, err := tx.DeleteMessagesForSession(srow); err != nil {
					return err
				}
				srowByKey[k] = srow
			}
			for _, rec := range recs {
				target, ok := srowByKey[sessKey{agent: rec.Agent, sid: rec.SessionID}]
				if !ok {
					continue
				}
				if _, err := tx.UpsertMessage(rec, target, msgOpts); err != nil {
					return err
				}
				txMsgs++
			}
			rootSID := firstCand.meta.RootSessionID
			if rootSID == "" {
				rootSID = firstCand.meta.SessionID
			}
			if err := tx.SetSource(uri, firstCand.meta.Agent, firstCand.meta.Agent+":"+rootSID, firstCand.size, firstCand.mtimeNS, newState, "archive", firstCand.mountID); err != nil {
				return err
			}
			for _, srow := range srowByKey {
				if err := tx.RefreshSessionStats(srow, thrArgs...); err != nil {
					return err
				}
				if err := tx.FillSessionTitle(srow); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			progress(fmt.Sprintf("[archive] commit %s failed: %v", uri, err))
			stat.Errors++
			continue
		}
		stat.Messages += txMsgs
		stat.SourcesScanned++
		stat.Sessions += len(sessMap)
	}

	stat.Sessions += unchangedSessions
	if skipped := len(allURIs) - stat.SourcesScanned; skipped > 0 {
		stat.SourcesSkipped += skipped
	}
	return stat
}

// ScanConfig opens cfg.IndexPath, runs Scan, and closes the index cleanly.
func ScanConfig(cfg *config.Config, opts ScanOptions) (*ScanStats, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is required")
	}
	idx, err := index.Open(cfg.IndexPath, index.WithCacheMissThreshold(cfg.CacheMissThreshold))
	if err != nil {
		return nil, err
	}
	defer idx.Close()
	return Scan(idx, cfg, opts)
}

// PruneMissingSources removes watermark rows, indexed messages, FTS5 postings,
// and orphaned sessions for source files that no longer exist on disk while
// guaranteeing offline archive mounts are NEVER pruned.
func PruneMissingSources(idx *index.Index, cfg *config.Config) (int, error) {
	verified := make(map[string]string)
	if cfg != nil {
		online, _, err := SyncArchiveMounts(idx, cfg)
		if err != nil {
			return 0, err
		}
		for _, m := range online {
			sentinel := filepath.Join(m.RootPath, archive.SentinelFilename)
			if fi, err := os.Stat(sentinel); err == nil && !fi.IsDir() {
				verified[m.MountID] = m.RootPath
			}
		}
	} else {
		mounts, err := idx.ListArchiveMounts()
		if err != nil {
			return 0, err
		}
		for _, row := range mounts {
			if row.RootPath == "" || row.MountID == "" {
				continue
			}
			m := archive.ProbeMount(row.RootPath, &archive.MountOptions{FallbackID: row.MountID})
			if m.Online && m.MountID == row.MountID {
				verified[row.MountID] = m.RootPath
				_ = idx.SetMountOnline(row.MountID, true)
			} else {
				_ = idx.SetMountOnline(row.MountID, false)
			}
		}
	}
	return idx.PruneMissingSources(verified)
}

// ResolveOrRefresh resolves (agent, sessionID) in idx, triggering one scoped
// incremental scan on a miss before retrying. Ambiguous ID errors are returned
// immediately without rescanning.
func ResolveOrRefresh(
	idx *index.Index,
	cfg *config.Config,
	agent, sessionID string,
	opts ...ScanOptions,
) (*index.SessionRow, []string, error) {
	row, err := idx.ResolveSession(agent, sessionID)
	if err != nil || row != nil {
		return row, nil, err
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil, nil, nil
	}
	ag := strings.ToLower(strings.TrimSpace(agent))
	if ag != "" && ag != "auto" && ag != "*" && !model.IsValidAgent(ag) {
		return nil, nil, nil
	}

	var scanOpts ScanOptions
	if len(opts) > 0 {
		scanOpts = opts[0]
	}
	if ag != "" && ag != "auto" && ag != "*" {
		scanOpts.Only = []string{ag}
	}
	stats, scanErr := Scan(idx, cfg, scanOpts)
	if scanErr != nil {
		// Best-effort refresh: return plain not-found rather than crashing on lock contention.
		return nil, nil, nil
	}
	scanned := make([]string, 0, len(stats.Agents))
	for name := range stats.Agents {
		scanned = append(scanned, name)
	}
	sort.Strings(scanned)

	row, err = idx.ResolveSession(agent, sessionID)
	return row, scanned, err
}
