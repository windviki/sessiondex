package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/archive/collectors"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/reader"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/search"
)

type archiveFlagOverrides struct {
	includeAntigravityDB    *bool
	includeOpenCodeEvents   *bool
	includeKimiServerEvents *bool
	compressionLevel        *int
	frameTargetKB           *int
	activeGrace             *int
	forceOnlineSQLite       bool
}

func buildArchiveOptions(cfg *config.Config, ov archiveFlagOverrides) collectors.ArchiveOptions {
	opts := collectors.ArchiveOptionsFromConfig(cfg)
	if ov.includeAntigravityDB != nil {
		opts.IncludeAntigravityDB = *ov.includeAntigravityDB
	}
	if ov.includeOpenCodeEvents != nil {
		opts.IncludeOpenCodeEvents = *ov.includeOpenCodeEvents
	}
	if ov.includeKimiServerEvents != nil {
		opts.IncludeKimiServerEvents = *ov.includeKimiServerEvents
	}
	if ov.compressionLevel != nil {
		opts.CompressionLevel = *ov.compressionLevel
	}
	if ov.frameTargetKB != nil {
		opts.FrameTargetKB = *ov.frameTargetKB
	}
	if ov.activeGrace != nil {
		g := *ov.activeGrace
		if g < 0 {
			g = 0
		}
		opts.ActiveGraceSeconds = &g
	}
	opts.ForceOnlineSQLite = ov.forceOnlineSQLite
	return opts
}

func (a *App) newArchiveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "archive",
		Short: "Lossless .sdx session archiving, transfer, verification, and lifecycle management.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}

	cmd.AddCommand(
		a.newArchiveStatusCmd(),
		a.newArchivePlanCmd(),
		a.newArchiveRunCmd(),
		a.newArchiveVerifyCmd(),
		a.newArchivePurgeSourceCmd(),
		a.newArchivePackTransferCmd(),
		a.newArchiveExportBatchCmd(),
		a.newArchiveReceiveCmd(),
		a.newArchivePurgeCloudCmd(),
		a.newArchiveDedupCmd(),
		a.newArchiveRestoreCmd(),
		a.newArchiveMountsCmd(),
		a.newArchiveCleanCachesCmd(),
		a.newArchiveLedgerCmd(),
	)
	return cmd
}

func (a *App) newArchiveStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show primary archive directory, mounts (online/offline + bundles), ledger stats, and policy flags.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			var idx *index.Index
			liveSessions := 0
			archivedSessions := 0
			if fi, serr := os.Stat(cfg.IndexPath); serr == nil && !fi.IsDir() {
				if opened, oerr := index.Open(cfg.IndexPath, index.WithReadOnly(true)); oerr == nil {
					idx = opened
					defer idx.Close()
					if st, stErr := idx.Stats(); stErr == nil {
						liveSessions = st.LiveSessions
						archivedSessions = st.ArchivedSessions
					}
				}
			}
			mounts := collectArchiveMountsSummary(cfg, idx)

			ledgerCounts := make(map[string]int)
			totalEvents := 0
			for _, root := range cfg.AllArchiveRoots() {
				events, _ := archive.ReadLedger(root)
				for _, ev := range events {
					evType := strMapVal(ev, "event")
					if evType == "" {
						evType = "unknown"
					}
					ledgerCounts[evType]++
					totalEvents++
				}
			}

			cfgSummary := map[string]any{
				"include_antigravity_db":     cfg.ArchiveIncludeAntigravityDB,
				"include_opencode_events":    cfg.ArchiveIncludeOpenCodeEvents,
				"include_kimi_server_events": cfg.ArchiveIncludeKimiServerEvents,
				"compression_level":          cfg.ArchiveCompressionLevel,
				"frame_target_kb":            cfg.ArchiveFrameTargetKB,
				"index_tool_output_cap":      cfg.ArchiveIndexToolOutputCap,
				"store_excerpt_cap":          cfg.ArchiveStoreExcerptCap,
			}
			payload := map[string]any{
				"archive_dir":       cfg.EffectiveArchiveDir(),
				"live_sessions":     liveSessions,
				"archived_sessions": archivedSessions,
				"mounts":            mounts,
				"ledger": map[string]any{
					"total_events": totalEvents,
					"by_event":     ledgerCounts,
				},
				"config": cfgSummary,
			}
			if asJSON {
				return a.writeJSON(payload)
			}

			a.outf("archive dir: %s\n", cfg.EffectiveArchiveDir())
			a.outf("indexed sessions: live=%d  archived=%d\n", liveSessions, archivedSessions)
			if len(mounts) > 0 {
				mt := newTable("archive mounts",
					colSpec{header: "mount_id"},
					colSpec{header: "label"},
					colSpec{header: "status"},
					colSpec{header: "type"},
					colSpec{header: "bundles", right: true},
					colSpec{header: "disk", right: true},
					colSpec{header: "indexed", right: true},
					colSpec{header: "path"},
				)
				for _, m := range mounts {
					stDisp := a.styleOK("online")
					diskDisp := fmtBytes(m.BundleBytes)
					if !m.Online {
						stDisp = a.styleWarnOut("offline")
						diskDisp = "-"
					}
					kindDisp := "mount"
					if m.Primary {
						kindDisp = "primary"
					} else if m.Removable {
						kindDisp = "removable"
					}
					lbl := m.Label
					if lbl == "" {
						lbl = "-"
					}
					mt.addRow(
						a.styleCyan(m.MountID),
						lbl,
						stDisp,
						kindDisp,
						strconv.Itoa(m.Bundles),
						diskDisp,
						strconv.Itoa(m.Sessions),
						a.styleDim(m.RootPath),
					)
				}
				mt.render(a, a.Stdout)
			} else {
				a.outf("%s\n", a.styleDim("no archive mounts configured"))
			}

			if totalEvents > 0 {
				keys := make([]string, 0, len(ledgerCounts))
				for k := range ledgerCounts {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				parts := make([]string, 0, len(keys))
				for _, k := range keys {
					parts = append(parts, fmt.Sprintf("%s=%d", k, ledgerCounts[k]))
				}
				a.outf("ledger: %d event(s) (%s)\n", totalEvents, strings.Join(parts, ", "))
			} else {
				a.outf("ledger: %s\n", a.styleDim("empty"))
			}
			a.outf("defaults: include_antigravity_db=%t  include_opencode_events=%t  include_kimi_server_events=%t  zstd=L%d  frame=%dKiB\n",
				cfg.ArchiveIncludeAntigravityDB,
				cfg.ArchiveIncludeOpenCodeEvents,
				cfg.ArchiveIncludeKimiServerEvents,
				cfg.ArchiveCompressionLevel,
				cfg.ArchiveFrameTargetKB,
			)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchivePlanCmd() *cobra.Command {
	var (
		agents                []string
		olderThan             string
		before                string
		cwd                   string
		sessions              []string
		nativeArchived        bool
		minSize               string
		incAgDB, noIncAgDB    bool
		incOCEv, noIncOCEv    bool
		incKimiEv, noIncKimi  bool
		activeGrace           int
		asJSON                bool
	)

	cmd := &cobra.Command{
		Use:   "plan",
		Short: "Dry-run discovery of eligible session trees, skipped active sessions, and cache advisories.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			agDB, err := triStateBool(cmd, "include-antigravity-db", "no-include-antigravity-db")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			ocEv, err := triStateBool(cmd, "include-opencode-events", "no-include-opencode-events")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			kimiEv, err := triStateBool(cmd, "include-kimi-server-events", "no-include-kimi-server-events")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			var olderDays *float64
			if strings.TrimSpace(olderThan) != "" {
				d, derr := ParseDurationDays(olderThan)
				if derr != nil {
					a.errf("%s\n", a.styleErr(derr.Error()))
					return exitErr(2)
				}
				olderDays = &d
			}
			var beforeTS *int64
			if strings.TrimSpace(before) != "" {
				ts, berr := search.ParseDate(before, true)
				if berr != nil {
					a.errf("%s\n", a.styleErr(berr.Error()))
					return exitErr(2)
				}
				beforeTS = ts
			}
			var minBytes int64
			if strings.TrimSpace(minSize) != "" {
				b, serr := ParseSizeBytes(minSize)
				if serr != nil {
					a.errf("%s\n", a.styleErr(serr.Error()))
					return exitErr(2)
				}
				minBytes = b
			}

			archOpts := buildArchiveOptions(cfg, archiveFlagOverrides{
				includeAntigravityDB:    agDB,
				includeOpenCodeEvents:   ocEv,
				includeKimiServerEvents: kimiEv,
				activeGrace:             &activeGrace,
			})
			effAgents, effSessions, err := resolveArchiveSessionFilters(cfg, splitCSV(agents), splitCSV(sessions))
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			var idx *index.Index
			if fi, serr := os.Stat(cfg.IndexPath); serr == nil && !fi.IsDir() {
				if opened, oerr := index.Open(cfg.IndexPath, index.WithReadOnly(true)); oerr == nil {
					idx = opened
					defer idx.Close()
				}
			}

			plan, err := collectors.PlanArchive(idx, cfg, collectors.PlanArchiveOptions{
				Agents:             effAgents,
				OlderThanDays:      olderDays,
				BeforeTS:           beforeTS,
				CwdGlob:            cwd,
				SessionIDs:         effSessions,
				NativeArchivedOnly: nativeArchived,
				MinBytes:           minBytes,
				Archive:            archOpts,
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			if asJSON {
				if plan.Items == nil {
					plan.Items = []collectors.ArchivePlanItem{}
				}
				if plan.SkippedActive == nil {
					plan.SkippedActive = []collectors.ArchivePlanItem{}
				}
				if plan.CacheAdvisories == nil {
					plan.CacheAdvisories = []collectors.CacheAdvisory{}
				}
				return a.writeJSON(plan)
			}

			tbl := newTable(
				fmt.Sprintf("archive plan: %d eligible tree(s) (%s)", len(plan.Items), fmtBytes(plan.TotalEstimatedBytes)),
				colSpec{header: "agent"},
				colSpec{header: "root_session_id", maxW: 32},
				colSpec{header: "trees", right: true},
				colSpec{header: "est. size", right: true},
				colSpec{header: "last activity"},
				colSpec{header: "cwd", maxW: 28},
				colSpec{header: "title", maxW: 32},
			)
			for _, it := range plan.Items {
				ts := it.LastTS
				if ts == 0 {
					ts = it.FirstTS
				}
				cwdDisp := it.Cwd
				if cwdDisp == "" {
					cwdDisp = "-"
				}
				title := it.Title
				if title == "" {
					title = "-"
				}
				tbl.addRow(
					it.Agent,
					a.styleCyan(tailRunes(it.RootSessionID, 32)),
					strconv.Itoa(len(it.SessionIDs)),
					fmtBytes(it.EstimatedBytes),
					a.styleDim(fmtTSMs(ts)),
					ellipsizeRunes(cwdDisp, 28),
					ellipsizeRunes(singleLine(title), 32),
				)
			}
			tbl.render(a, a.Stdout)

			if len(plan.SkippedActive) > 0 {
				st := newTable(
					fmt.Sprintf("skipped active/locked: %d tree(s) (%s)", len(plan.SkippedActive), fmtBytes(plan.SkippedBytes)),
					colSpec{header: "agent"},
					colSpec{header: "root_session_id", maxW: 32},
					colSpec{header: "est. size", right: true},
					colSpec{header: "reason"},
				)
				for _, it := range plan.SkippedActive {
					st.addRow(
						it.Agent,
						a.styleWarnOut(tailRunes(it.RootSessionID, 32)),
						fmtBytes(it.EstimatedBytes),
						it.ActiveReason,
					)
				}
				st.render(a, a.Stdout)
			}

			if len(plan.CacheAdvisories) > 0 {
				ct := newTable(
					fmt.Sprintf("non-session cache advisories (%d)", len(plan.CacheAdvisories)),
					colSpec{header: "id"},
					colSpec{header: "agent"},
					colSpec{header: "size", right: true},
					colSpec{header: "description"},
					colSpec{header: "path"},
				)
				for _, adv := range plan.CacheAdvisories {
					ct.addRow(
						a.styleCyan(adv.ID),
						adv.Agent,
						fmtBytes(adv.Bytes),
						adv.Description,
						a.styleDim(adv.Path),
					)
				}
				ct.render(a, a.Stdout)
				a.outf("%s\n", a.styleDim("tip: clean non-session caches explicitly with `sessiondex archive clean-caches --apply`"))
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringArrayVarP(&agents, "agent", "a", nil, "limit to agent(s), repeatable or comma-separated")
	f.StringVar(&olderThan, "older-than", "", "only sessions older than duration (e.g. 30d, 12h, 2w)")
	f.StringVar(&before, "before", "", "only sessions before date (YYYY-MM-DD, -30d, ISO datetime)")
	f.StringVar(&cwd, "cwd", "", "working directory glob")
	f.StringArrayVar(&sessions, "session", nil, "specific session id(s), repeatable or comma-separated")
	f.BoolVar(&nativeArchived, "native-archived", false, "only sessions marked archived natively by their agent")
	f.StringVar(&minSize, "min-size", "", "minimum estimated source size (e.g. 1M, 500K)")
	f.BoolVar(&incAgDB, "include-antigravity-db", false, "include Antigravity native SQLite .db files")
	f.BoolVar(&noIncAgDB, "no-include-antigravity-db", false, "exclude Antigravity native SQLite .db files")
	f.BoolVar(&incOCEv, "include-opencode-events", false, "include OpenCode streaming event tables")
	f.BoolVar(&noIncOCEv, "no-include-opencode-events", false, "exclude OpenCode streaming event tables")
	f.BoolVar(&incKimiEv, "include-kimi-server-events", false, "include Kimi server/events SSE replay logs")
	f.BoolVar(&noIncKimi, "no-include-kimi-server-events", false, "exclude Kimi server/events SSE replay logs")
	f.IntVar(&activeGrace, "active-grace", 300, "active-session mtime grace window in seconds")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchiveRunCmd() *cobra.Command {
	var (
		agents               []string
		olderThan            string
		before               string
		cwd                  string
		sessions             []string
		nativeArchived       bool
		minSize              string
		archiveDir           string
		purgeSourceFlag      bool
		noPurgeFlag          bool
		yes                  bool
		incAgDB, noIncAgDB   bool
		incOCEv, noIncOCEv   bool
		incKimiEv, noIncKimi bool
		compressionLevel     int
		frameTargetKB        int
		activeGrace          int
		forceOnlineSQLite    bool
		noScan               bool
		asJSON               bool
	)

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Losslessly archive eligible sessions into `.sdx` bundles (and optionally purge verified sources).",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			purgeTri, err := triStateBool(cmd, "purge-source", "no-purge")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			purgeSource := false
			if purgeTri != nil {
				purgeSource = *purgeTri
			}
			agDB, err := triStateBool(cmd, "include-antigravity-db", "no-include-antigravity-db")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			ocEv, err := triStateBool(cmd, "include-opencode-events", "no-include-opencode-events")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			kimiEv, err := triStateBool(cmd, "include-kimi-server-events", "no-include-kimi-server-events")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			var olderDays *float64
			if strings.TrimSpace(olderThan) != "" {
				d, derr := ParseDurationDays(olderThan)
				if derr != nil {
					a.errf("%s\n", a.styleErr(derr.Error()))
					return exitErr(2)
				}
				olderDays = &d
			}
			var beforeTS *int64
			if strings.TrimSpace(before) != "" {
				ts, berr := search.ParseDate(before, true)
				if berr != nil {
					a.errf("%s\n", a.styleErr(berr.Error()))
					return exitErr(2)
				}
				beforeTS = ts
			}
			var minBytes int64
			if strings.TrimSpace(minSize) != "" {
				b, serr := ParseSizeBytes(minSize)
				if serr != nil {
					a.errf("%s\n", a.styleErr(serr.Error()))
					return exitErr(2)
				}
				minBytes = b
			}

			var compPtr, framePtr *int
			if cmd.Flags().Changed("compression-level") {
				if compressionLevel < 1 || compressionLevel > 22 {
					a.errf("%s\n", a.styleErr("compression-level must be between 1 and 22"))
					return exitErr(2)
				}
				v := compressionLevel
				compPtr = &v
			}
			if cmd.Flags().Changed("frame-target-kb") {
				if frameTargetKB < 64 || frameTargetKB > 16384 {
					a.errf("%s\n", a.styleErr("frame-target-kb must be between 64 and 16384"))
					return exitErr(2)
				}
				v := frameTargetKB
				framePtr = &v
			}

			archOpts := buildArchiveOptions(cfg, archiveFlagOverrides{
				includeAntigravityDB:    agDB,
				includeOpenCodeEvents:   ocEv,
				includeKimiServerEvents: kimiEv,
				compressionLevel:        compPtr,
				frameTargetKB:           framePtr,
				activeGrace:             &activeGrace,
				forceOnlineSQLite:       forceOnlineSQLite,
			})
			effAgents, effSessions, err := resolveArchiveSessionFilters(cfg, splitCSV(agents), splitCSV(sessions))
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			var idx *index.Index
			if fi, serr := os.Stat(cfg.IndexPath); serr == nil && !fi.IsDir() {
				if opened, oerr := index.Open(cfg.IndexPath, index.WithCacheMissThreshold(cfg.CacheMissThreshold)); oerr == nil {
					idx = opened
				}
			}
			closeIdx := func() {
				if idx != nil {
					_ = idx.Close()
					idx = nil
				}
			}
			defer closeIdx()

			plan, err := collectors.PlanArchive(idx, cfg, collectors.PlanArchiveOptions{
				Agents:             effAgents,
				OlderThanDays:      olderDays,
				BeforeTS:           beforeTS,
				CwdGlob:            cwd,
				SessionIDs:         effSessions,
				NativeArchivedOnly: nativeArchived,
				MinBytes:           minBytes,
				Archive:            archOpts,
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			if purgeSource && len(plan.Items) > 0 {
				prompt := fmt.Sprintf(
					"Archive and PERMANENTLY PURGE live sources for %d session tree(s) (%s)?",
					len(plan.Items), fmtBytes(plan.TotalEstimatedBytes),
				)
				if err := a.confirmDestructive(prompt, yes); err != nil {
					return err
				}
			}

			destRoot := cfg.EffectiveArchiveDir()
			if strings.TrimSpace(archiveDir) != "" {
				destRoot = config.ExpandPath(strings.TrimSpace(archiveDir))
			}

			res, err := collectors.RunArchive(idx, cfg, collectors.RunArchiveOptions{
				Plan:        plan,
				ArchiveRoot: destRoot,
				PurgeSource: purgeSource,
				Archive:     archOpts,
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			closeIdx()

			var scanMap map[string]any
			if !noScan && (res.ArchivedCount > 0 || res.PurgedCount > 0) {
				effCfg := cfgWithArchiveDir(cfg, destRoot)
				didPurge := purgeSource && res.PurgedCount > 0
				scanStats, serr := scanner.ScanConfig(effCfg, scanner.ScanOptions{
					Ctx:         cmd.Context(),
					Prune:       didPurge,
					ArchiveOnly: !didPurge,
				})
				if serr == nil && scanStats != nil {
					scanMap = scanStats.ToMap()
				}
			}

			if asJSON {
				if res.Archived == nil {
					res.Archived = []collectors.ArchivedRecord{}
				}
				if res.SkippedActive == nil {
					res.SkippedActive = []collectors.ArchiveSkipItem{}
				}
				if res.Failed == nil {
					res.Failed = []collectors.ArchiveFailureItem{}
				}
				if res.Purged == nil {
					res.Purged = []collectors.PurgeRecord{}
				}
				if res.PurgeSkipped == nil {
					res.PurgeSkipped = []collectors.PurgeSkipItem{}
				}
				if res.PurgeDetails == nil {
					res.PurgeDetails = map[string]*collectors.PurgeAgentResult{}
				}
				out, err := structToMapWithExtra(res, "scan", scanMap)
				if err != nil {
					return err
				}
				return a.writeJSON(out)
			}

			ratio := ""
			if res.TotalSourceBytes > 0 {
				ratio = fmt.Sprintf(" (%.1f%%)", float64(res.TotalBundleBytes)/float64(res.TotalSourceBytes)*100.0)
			}
			a.outf("%s %d session tree(s) -> %s  batch=%s\n",
				a.styleOK("archived"), res.ArchivedCount, res.ArchiveRoot, res.BatchID)
			a.outf("  size: %s -> %s%s  purged=%d  skipped_active=%d  failed=%d\n",
				fmtBytes(res.TotalSourceBytes), fmtBytes(res.TotalBundleBytes), ratio,
				res.PurgedCount, len(res.SkippedActive), len(res.Failed))
			for _, fItem := range res.Failed {
				a.errf("%s %s/%s: %s\n", a.styleErr("failed"), fItem.Agent, fItem.RootSessionID, fItem.Error)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringArrayVarP(&agents, "agent", "a", nil, "limit to agent(s), repeatable or comma-separated")
	f.StringVar(&olderThan, "older-than", "", "only sessions older than duration (e.g. 30d, 12h, 2w)")
	f.StringVar(&before, "before", "", "only sessions before date (YYYY-MM-DD, -30d, ISO datetime)")
	f.StringVar(&cwd, "cwd", "", "working directory glob")
	f.StringArrayVar(&sessions, "session", nil, "specific session id(s), repeatable or comma-separated")
	f.BoolVar(&nativeArchived, "native-archived", false, "only sessions marked archived natively by their agent")
	f.StringVar(&minSize, "min-size", "", "minimum estimated source size (e.g. 1M, 500K)")
	f.StringVar(&archiveDir, "archive-dir", "", "override destination archive root directory")
	f.BoolVar(&purgeSourceFlag, "purge-source", false, "purge verified live sources after deep verification")
	f.BoolVar(&noPurgeFlag, "no-purge", false, "archive only without purging live sources (default)")
	f.BoolVarP(&yes, "yes", "y", false, "confirm destructive source purge without interactive prompt")
	f.BoolVar(&incAgDB, "include-antigravity-db", false, "include Antigravity native SQLite .db files")
	f.BoolVar(&noIncAgDB, "no-include-antigravity-db", false, "exclude Antigravity native SQLite .db files")
	f.BoolVar(&incOCEv, "include-opencode-events", false, "include OpenCode streaming event tables")
	f.BoolVar(&noIncOCEv, "no-include-opencode-events", false, "exclude OpenCode streaming event tables")
	f.BoolVar(&incKimiEv, "include-kimi-server-events", false, "include Kimi server/events SSE replay logs")
	f.BoolVar(&noIncKimi, "no-include-kimi-server-events", false, "exclude Kimi server/events SSE replay logs")
	f.IntVar(&compressionLevel, "compression-level", 0, "Zstd compression level (1-22)")
	f.IntVar(&frameTargetKB, "frame-target-kb", 0, "Zstd frame size in KiB (64-16384)")
	f.IntVar(&activeGrace, "active-grace", 300, "active-session mtime grace window in seconds")
	f.BoolVar(&forceOnlineSQLite, "force-online-sqlite", false, "skip SQLite VACUUM swap when live writer holds FD (passive checkpoint instead)")
	f.BoolVar(&noScan, "no-scan", false, "skip automatic index update after archiving")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchiveVerifyCmd() *cobra.Command {
	var (
		verifyAll bool
		deepFlag  bool
		quick     bool
		asJSON    bool
	)
	cmd := &cobra.Command{
		Use:   "verify [path_or_id]",
		Short: "Verify integrity of one `.sdx` bundle (or archived session ID) or all bundles across online archive mounts.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			hasTarget := len(args) > 0
			if hasTarget && verifyAll {
				a.errf("%s\n", a.styleErr("cannot combine PATH and --all"))
				return exitErr(2)
			}
			if !hasTarget && !verifyAll {
				a.errf("%s\n", a.styleErr("specify a bundle PATH or pass --all"))
				return exitErr(2)
			}

			deep := true
			if cmd.Flags().Changed("deep") {
				deep = deepFlag
			}
			if quick {
				deep = false
			}

			var targets []string
			if hasTarget {
				raw := strings.TrimSpace(args[0])
				p := config.ExpandPath(raw)
				fi, err := os.Stat(p)
				if err == nil && !fi.IsDir() {
					targets = []string{p}
				} else if err == nil && fi.IsDir() {
					targets = walkSDXBundles(p)
				} else {
					// Attempt archived session ID lookup in index.
					resolved := ""
					if cfg, cerr := a.loadConfig(""); cerr == nil {
						if ifi, ierr := os.Stat(cfg.IndexPath); ierr == nil && !ifi.IsDir() {
							if idx, oerr := index.Open(cfg.IndexPath, index.WithReadOnly(true)); oerr == nil {
								ag, sid := parseAgentSessionArgs([]string{raw})
								row, rerr := idx.ResolveSession(ag, sid)
								if rerr == nil && row != nil && row.Storage == "archive" && row.ArchiveRelpath != "" {
									mountsByID := make(map[string]model.ArchiveMount)
									for _, m := range cfg.ResolvedArchiveMounts() {
										mountsByID[m.MountID] = m
									}
									bp, berr := archive.ResolveBundlePath(row.ArchiveMount, row.ArchiveRelpath, mountsByID)
									if berr != nil {
										var offErr *model.ArchiveOfflineError
										if errors.As(berr, &offErr) {
											a.printOfflineError(offErr, idx)
											_ = idx.Close()
											return exitErr(2)
										}
									} else {
										resolved = bp
									}
								}
								_ = idx.Close()
							}
						}
					}
					if resolved != "" {
						targets = []string{resolved}
					} else {
						a.errf("%s\n", a.styleErr(fmt.Sprintf("path not found: %s", p)))
						return exitErr(2)
					}
				}
			} else {
				cfg, err := a.loadConfig("")
				if err != nil {
					a.errf("%s\n", a.styleErr(err.Error()))
					return exitErr(2)
				}
				for _, m := range cfg.ResolvedArchiveMounts() {
					if m.Online {
						targets = append(targets, walkSDXBundles(m.RootPath)...)
					}
				}
			}

			results := make([]map[string]any, 0, len(targets))
			verifiedCount := 0
			failedCount := 0
			for _, target := range targets {
				info, verr := archive.VerifyBundle(target, deep)
				if verr != nil {
					results = append(results, map[string]any{
						"ok":    false,
						"path":  target,
						"deep":  deep,
						"error": verr.Error(),
					})
					failedCount++
				} else {
					results = append(results, map[string]any{
						"ok":              true,
						"path":            target,
						"archive_id":      info.ArchiveID,
						"agent":           info.Agent,
						"root_session_id": info.RootSessionID,
						"bundle_sha256":   info.BundleSHA256,
						"bundle_bytes":    info.BundleBytes,
						"session_count":   info.SessionCount,
						"member_count":    info.MemberCount,
						"deep":            deep,
					})
					verifiedCount++
				}
			}

			payload := map[string]any{
				"ok":       failedCount == 0,
				"deep":     deep,
				"total":    len(targets),
				"verified": verifiedCount,
				"failed":   failedCount,
				"results":  results,
			}
			if asJSON {
				if err := a.writeJSON(payload); err != nil {
					return err
				}
				if failedCount > 0 {
					return exitErr(1)
				}
				return nil
			}

			mode := "deep"
			if !deep {
				mode = "quick"
			}
			for _, r := range results {
				if ok, _ := r["ok"].(bool); ok {
					bb, _ := r["bundle_bytes"].(int64)
					sc, _ := r["session_count"].(int)
					a.outf("%s (%s) %s  [%s/%s, %d sess, %s]\n",
						a.styleOK("OK"), mode, strMapVal(r, "path"),
						strMapVal(r, "agent"), strMapVal(r, "root_session_id"),
						sc, fmtBytes(bb))
				} else {
					a.errf("%s (%s) %s: %s\n",
						a.styleErr("FAIL"), mode, strMapVal(r, "path"), strMapVal(r, "error"))
				}
			}
			a.outf("verified %d/%d bundle(s) (%s, failed=%d)\n",
				verifiedCount, len(targets), mode, failedCount)
			if failedCount > 0 {
				return exitErr(1)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&verifyAll, "all", false, "verify all .sdx bundles across all online archive mounts")
	f.BoolVar(&deepFlag, "deep", true, "decompress and verify all frames and payloads (default true)")
	f.BoolVar(&quick, "quick", false, "skip deep decompression; check ZIP + manifest SHA-256 only")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchivePurgeSourceCmd() *cobra.Command {
	var (
		batch             string
		archiveIDs        []string
		archiveDir        string
		yes               bool
		activeGrace       int
		forceOnlineSQLite bool
		noScan            bool
		asJSON            bool
	)
	cmd := &cobra.Command{
		Use:   "purge-source",
		Short: "Deferred second-phase purge of live agent sources for already-verified `.sdx` bundles.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			destRoot := cfg.EffectiveArchiveDir()
			if strings.TrimSpace(archiveDir) != "" {
				destRoot = config.ExpandPath(strings.TrimSpace(archiveDir))
			}
			aids := splitCSV(archiveIDs)
			scope := "all unpurged archived sessions"
			if batch != "" {
				scope = "batch=" + batch
			} else if len(aids) > 0 {
				scope = "archive_id=" + strings.Join(aids, ",")
			}
			if err := a.confirmDestructive(
				fmt.Sprintf("Re-verify `.sdx` bundles and PERMANENTLY PURGE live agent sources (%s)?", scope),
				yes,
			); err != nil {
				return err
			}

			archOpts := buildArchiveOptions(cfg, archiveFlagOverrides{
				activeGrace:       &activeGrace,
				forceOnlineSQLite: forceOnlineSQLite,
			})

			var idx *index.Index
			if fi, serr := os.Stat(cfg.IndexPath); serr == nil && !fi.IsDir() {
				if opened, oerr := index.Open(cfg.IndexPath, index.WithCacheMissThreshold(cfg.CacheMissThreshold)); oerr == nil {
					idx = opened
				}
			}
			closeIdx := func() {
				if idx != nil {
					_ = idx.Close()
					idx = nil
				}
			}
			defer closeIdx()

			res, err := collectors.PurgeSourcesForBatch(idx, cfg, batch, collectors.PurgeBatchOptions{
				ArchiveRoot: destRoot,
				ArchiveIDs:  aids,
				Archive:     archOpts,
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			closeIdx()

			var scanMap map[string]any
			if !noScan && res.PurgedCount > 0 {
				effCfg := cfgWithArchiveDir(cfg, destRoot)
				scanStats, serr := scanner.ScanConfig(effCfg, scanner.ScanOptions{
					Ctx:   cmd.Context(),
					Prune: true,
				})
				if serr == nil && scanStats != nil {
					scanMap = scanStats.ToMap()
				}
			}

			if asJSON {
				if res.Purged == nil {
					res.Purged = []collectors.PurgeRecord{}
				}
				if res.Skipped == nil {
					res.Skipped = []collectors.PurgeSkipItem{}
				}
				if res.Errors == nil {
					res.Errors = []collectors.ArchiveFailureItem{}
				}
				if res.PurgeDetails == nil {
					res.PurgeDetails = map[string]*collectors.PurgeAgentResult{}
				}
				out, err := structToMapWithExtra(res, "scan", scanMap)
				if err != nil {
					return err
				}
				return a.writeJSON(out)
			}

			a.outf("%s %d live session tree(s)  skipped=%d  errors=%d\n",
				a.styleOK("purged"), res.PurgedCount, len(res.Skipped), len(res.Errors))
			for _, e := range res.Errors {
				aid := e.ArchiveID
				if aid == "" {
					aid = "-"
				}
				a.errf("%s %s: %s\n", a.styleErr("error"), aid, e.Error)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&batch, "batch", "", "restrict purge to a specific archive batch_id")
	f.StringArrayVar(&archiveIDs, "archive-id", nil, "restrict purge to specific archive_id(s), repeatable or csv")
	f.StringVar(&archiveDir, "archive-dir", "", "archive root containing ledger.jsonl")
	f.BoolVarP(&yes, "yes", "y", false, "confirm destructive source purge without interactive prompt")
	f.IntVar(&activeGrace, "active-grace", 300, "active-session mtime grace window in seconds")
	f.BoolVar(&forceOnlineSQLite, "force-online-sqlite", false, "allow SQLite purge with passive WAL checkpoint when live writer holds FD")
	f.BoolVar(&noScan, "no-scan", false, "skip automatic index update/prune after purge")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchivePackTransferCmd() *cobra.Command {
	var (
		destLabel                 string
		out                       string
		agents                    []string
		includeAlreadyTransferred bool
		archiveDir                string
		asJSON                    bool
	)
	cmd := &cobra.Command{
		Use:   "pack-transfer",
		Short: "Create a signed `sdx-transfer/1` batch manifest for Cloud-to-PC transfer.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(destLabel) == "" {
				a.errf("%s\n", a.styleErr("--dest-label is required"))
				return exitErr(2)
			}
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			srcRoot := cfg.EffectiveArchiveDir()
			if strings.TrimSpace(archiveDir) != "" {
				srcRoot = config.ExpandPath(strings.TrimSpace(archiveDir))
			}
			outPath := ""
			if strings.TrimSpace(out) != "" {
				outPath = config.ExpandPath(strings.TrimSpace(out))
			}
			res, err := archive.PackTransferManifest(srcRoot, archive.PackTransferOptions{
				DestLabel:                 destLabel,
				OutPath:                   outPath,
				Agents:                    splitCSV(agents),
				IncludeAlreadyTransferred: includeAlreadyTransferred,
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			if asJSON {
				return a.writeJSON(res)
			}
			a.outf("%s %s\n  dest: %s  bundles: %d  size: %s\n  manifest: %s\n",
				a.styleOK("packed transfer manifest"), res.BatchID,
				res.DestLabel, res.BundleCount, fmtBytes(res.TotalBytes), res.ManifestPath)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&destLabel, "dest-label", "", "destination label (e.g. 'Local PC Archive')")
	f.StringVarP(&out, "out", "o", "", "output sdx-transfer/1 manifest JSON path")
	f.StringArrayVarP(&agents, "agent", "a", nil, "limit to agent(s), repeatable or comma-separated")
	f.BoolVar(&includeAlreadyTransferred, "include-already-transferred", false, "include bundles already recorded as transferred in ledger.jsonl")
	f.StringVar(&archiveDir, "archive-dir", "", "source archive root directory")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchiveExportBatchCmd() *cobra.Command {
	var (
		manifest   string
		outDir     string
		splitGB    float64
		archiveDir string
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:   "export-batch",
		Short: "Export a transfer batch into split uncompressed `.tar` chunks for `filesctl` or manual copy.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(manifest) == "" || strings.TrimSpace(outDir) == "" {
				a.errf("%s\n", a.styleErr("--manifest and --out-dir are required"))
				return exitErr(2)
			}
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			srcRoot := cfg.EffectiveArchiveDir()
			if strings.TrimSpace(archiveDir) != "" {
				srcRoot = config.ExpandPath(strings.TrimSpace(archiveDir))
			}
			res, err := archive.ExportBatchTarChunks(
				srcRoot,
				config.ExpandPath(manifest),
				config.ExpandPath(outDir),
				splitGB,
			)
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			if asJSON {
				return a.writeJSON(res)
			}
			a.outf("%s %s -> %s (%d chunk(s), %d bundle(s), %s)\n",
				a.styleOK("exported batch"), res.BatchID, res.OutDir,
				res.ChunkCount, res.BundleCount, fmtBytes(res.TotalBytes))
			for _, c := range res.Chunks {
				a.outf("  part %03d: %s (%s, %d bundle(s))\n",
					c.Part, c.Filename, fmtBytes(c.Bytes), len(c.Bundles))
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&manifest, "manifest", "", "path to signed sdx-transfer/1 manifest JSON")
	f.StringVar(&outDir, "out-dir", "", "output directory for split uncompressed .tar chunks")
	f.Float64Var(&splitGB, "split-gb", 2.0, "max chunk size in GiB (uncompressed tar for filesctl/manual copy)")
	f.StringVar(&archiveDir, "archive-dir", "", "source archive root directory")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchiveReceiveCmd() *cobra.Command {
	var (
		manifest   string
		source     string
		receiptOut string
		archiveDir string
		noScan     bool
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:   "receive",
		Short: "Deep-verify and install transferred `.sdx` bundles, emit `sdx-receipt/1`, and index them.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(manifest) == "" || strings.TrimSpace(source) == "" {
				a.errf("%s\n", a.styleErr("--manifest and --source are required"))
				return exitErr(2)
			}
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			destRoot := cfg.EffectiveArchiveDir()
			if strings.TrimSpace(archiveDir) != "" {
				destRoot = config.ExpandPath(strings.TrimSpace(archiveDir))
			}
			var opts *archive.InstallBatchOptions
			if strings.TrimSpace(receiptOut) != "" {
				opts = &archive.InstallBatchOptions{
					ReceiptOut: config.ExpandPath(receiptOut),
				}
			}
			res, err := archive.VerifyAndInstallBatch(
				destRoot,
				config.ExpandPath(manifest),
				config.ExpandPath(source),
				opts,
			)
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			var scanMap map[string]any
			if !noScan && res.VerifiedCount > 0 {
				effCfg := cfgWithArchiveDir(cfg, destRoot)
				scanStats, serr := scanner.ScanConfig(effCfg, scanner.ScanOptions{
					Ctx:         cmd.Context(),
					ArchiveOnly: true,
				})
				if serr == nil && scanStats != nil {
					scanMap = scanStats.ToMap()
				}
			}

			if asJSON {
				out, err := structToMapWithExtra(res, "scan", scanMap)
				if err != nil {
					return err
				}
				if err := a.writeJSON(out); err != nil {
					return err
				}
				if !res.AllVerified {
					return exitErr(1)
				}
				return nil
			}

			badge := a.styleOK("ALL VERIFIED")
			if !res.AllVerified {
				badge = a.styleRedOut("PARTIAL/FAILED")
			}
			a.outf("%s batch=%s  verified=%d  failed=%d\n  receipt: %s\n",
				badge, res.BatchID, res.VerifiedCount, res.FailedCount, res.ReceiptPath)
			for _, b := range res.Bundles {
				if b.Status != "verified" {
					a.errf("%s %s: %s\n", a.styleErr(b.Status), b.Relpath, b.Error)
				}
			}
			if !res.AllVerified {
				return exitErr(1)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&manifest, "manifest", "", "path to signed sdx-transfer/1 manifest JSON")
	f.StringVar(&source, "source", "", "directory of .sdx/.tar chunks or single .tar file")
	f.StringVar(&receiptOut, "receipt-out", "", "output path for signed sdx-receipt/1 JSON")
	f.StringVar(&archiveDir, "archive-dir", "", "destination local archive root directory")
	f.BoolVar(&noScan, "no-scan", false, "skip indexing received .sdx bundles into local index.sqlite")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchivePurgeCloudCmd() *cobra.Command {
	var (
		receipt          string
		manifest         string
		archiveDir       string
		compactIndexFlag bool
		noCompactFlag    bool
		dryRun           bool
		yes              bool
		asJSON           bool
	)
	cmd := &cobra.Command{
		Use:   "purge-cloud",
		Short: "Receipt-gated deletion of transferred `.sdx` bundles + `moved_off_host` stubs + index compaction.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(receipt) == "" {
				a.errf("%s\n", a.styleErr("--receipt is required"))
				return exitErr(2)
			}
			compactTri, err := triStateBool(cmd, "compact-index", "no-compact-index")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			compactIndex := true
			if compactTri != nil {
				compactIndex = *compactTri
			}

			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			root := cfg.EffectiveArchiveDir()
			if strings.TrimSpace(archiveDir) != "" {
				root = config.ExpandPath(strings.TrimSpace(archiveDir))
			}

			if !dryRun {
				if err := a.confirmDestructive(
					fmt.Sprintf("Verify receipt and delete transferred `.sdx` bundles from %s?", root),
					yes,
				); err != nil {
					return err
				}
			}

			manPath := ""
			if strings.TrimSpace(manifest) != "" {
				manPath = config.ExpandPath(manifest)
			}
			res, err := archive.VerifyReceiptForPurge(root, config.ExpandPath(receipt), &archive.PurgeOptions{
				ManifestPath: manPath,
				DryRun:       dryRun,
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			compacted := false
			var scanMap map[string]any
			if !dryRun && compactIndex && res.PurgedCount > 0 {
				effCfg := cfgWithArchiveDir(cfg, root)
				scanStats, serr := scanner.ScanConfig(effCfg, scanner.ScanOptions{
					Ctx:  cmd.Context(),
					Full: true,
				})
				if serr == nil && scanStats != nil {
					scanMap = scanStats.ToMap()
				}
				compacted = true
			}

			if asJSON {
				out, err := structToMapWithExtra(res, "scan", scanMap)
				if err != nil {
					return err
				}
				out["compacted"] = compacted
				return a.writeJSON(out)
			}

			verb := a.styleOK("purged")
			if dryRun {
				verb = a.styleWarnOut("dry-run")
			}
			dest := res.DestLabel
			if dest == "" {
				dest = "-"
			}
			a.outf("%s %d bundle(s) (%s) -> dest=%s  compacted_index=%t\n",
				verb, res.PurgedCount, fmtBytes(res.ReclaimedBytes), dest, compacted)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&receipt, "receipt", "", "path to verified sdx-receipt/1 JSON from receiving host")
	f.StringVar(&manifest, "manifest", "", "optional matching sdx-transfer/1 manifest JSON")
	f.StringVar(&archiveDir, "archive-dir", "", "cloud archive root directory")
	f.BoolVar(&compactIndexFlag, "compact-index", true, "rebuild and VACUUM index.sqlite after unlinking bundles")
	f.BoolVar(&noCompactFlag, "no-compact-index", false, "skip index compaction after unlinking bundles")
	f.BoolVar(&dryRun, "dry-run", false, "preview bundles to purge without deleting anything")
	f.BoolVarP(&yes, "yes", "y", false, "confirm cloud bundle deletion without interactive prompt")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchiveDedupCmd() *cobra.Command {
	var (
		apply  bool
		yes    bool
		noScan bool
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "dedup",
		Short: "Detect and optionally remove exact duplicate & strict-prefix superseded `.sdx` bundles.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			mounts := cfg.ResolvedArchiveMounts()
			if apply {
				if err := a.confirmDestructive(
					"Delete exact duplicate and strict-prefix superseded archive bundles across online mounts?",
					yes,
				); err != nil {
					return err
				}
			}
			res, err := archive.DedupBundles(mounts, apply)
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			var scanMap map[string]any
			if apply && !noScan && res.RemovedCount > 0 {
				scanStats, serr := scanner.ScanConfig(cfg, scanner.ScanOptions{
					Ctx:         cmd.Context(),
					Prune:       true,
					ArchiveOnly: true,
				})
				if serr == nil && scanStats != nil {
					scanMap = scanStats.ToMap()
				}
			}

			if asJSON {
				if res.ExactDuplicates == nil {
					res.ExactDuplicates = []archive.ExactDuplicateInfo{}
				}
				if res.PrefixSuperseded == nil {
					res.PrefixSuperseded = []archive.PrefixSupersededInfo{}
				}
				if res.DivergedGroups == nil {
					res.DivergedGroups = []archive.DivergedGroup{}
				}
				if res.RemovedPaths == nil {
					res.RemovedPaths = []string{}
				}
				out, err := structToMapWithExtra(res, "scan", scanMap)
				if err != nil {
					return err
				}
				return a.writeJSON(out)
			}

			a.outf("scanned=%d  exact_dups=%d  prefix_superseded=%d  diverged_kept=%d\n",
				res.ScannedBundles, len(res.ExactDuplicates),
				len(res.PrefixSuperseded), len(res.DivergedGroups))
			if apply {
				a.outf("%s %d bundle(s) (%s reclaimed)\n",
					a.styleOK("removed"), res.RemovedCount, fmtBytes(res.ReclaimedBytes))
			} else {
				var candBytes int64
				for _, d := range res.ExactDuplicates {
					candBytes += d.Bytes
				}
				for _, d := range res.PrefixSuperseded {
					candBytes += d.Bytes
				}
				a.outf("%s\n", a.styleDim(fmt.Sprintf("dry-run: %s reclaimable (pass --apply --yes to delete)", fmtBytes(candBytes))))
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&apply, "apply", false, "delete exact duplicates and strict-prefix superseded bundles (default: dry-run preview)")
	f.BoolVarP(&yes, "yes", "y", false, "confirm deletion when --apply is set")
	f.BoolVar(&noScan, "no-scan", false, "skip pruning index.sqlite after --apply")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchiveRestoreCmd() *cobra.Command {
	var (
		agent      string
		targetRoot string
		force      bool
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:   "restore <bundle_or_session> [session_id]",
		Short: "Restore a verified `.sdx` bundle (or archived session_id) back to native agent storage.",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			bundlePath := ""
			if len(args) == 1 {
				cand := config.ExpandPath(args[0])
				if fi, serr := os.Stat(cand); serr == nil && !fi.IsDir() {
					bundlePath = cand
				}
			}

			if bundlePath == "" {
				var effAgent, effSID string
				if len(args) == 2 {
					effAgent = agent
					if effAgent == "" {
						effAgent = args[0]
					}
					effSID = args[1]
				} else {
					effAgent = agent
					effSID = args[0]
					if effAgent == "" && strings.Contains(effSID, "/") && !strings.HasSuffix(effSID, ".sdx") {
						parts := strings.SplitN(effSID, "/", 2)
						first := strings.ToLower(strings.TrimSpace(parts[0]))
						rest := strings.TrimSpace(parts[1])
						if model.IsValidAgent(first) && rest != "" {
							effAgent = first
							effSID = rest
						}
					}
				}

				idx, err := a.openIndex(cfg)
				if err != nil {
					return err
				}
				row, rerr := idx.ResolveSession(effAgent, effSID)
				if rerr != nil {
					_ = idx.Close()
					a.errf("%s\n", a.styleErr(rerr.Error()))
					return exitErr(2)
				}
				if row == nil {
					_ = idx.Close()
					if stub := reader.CheckRelocatedSession(cfg, effAgent, effSID); stub != nil {
						a.errf("%s\n", a.styleWarn("relocated: "+stub.ToError().Error()))
						return exitErr(1)
					}
					refStr := effSID
					if effAgent != "" {
						refStr = effAgent + "/" + effSID
					}
					a.errf("%s\n", a.styleErr("archived session or bundle not found: "+refStr))
					return exitErr(1)
				}
				rowStorage := row.Storage
				if rowStorage == "" {
					rowStorage = "live"
				}
				if rowStorage != "archive" {
					_ = idx.Close()
					a.errf("%s\n", a.styleWarn(fmt.Sprintf("session %s/%s is already live (not archived)", row.Agent, row.SessionID)))
					return exitErr(2)
				}

				mountsByID := make(map[string]model.ArchiveMount)
				for _, m := range cfg.ResolvedArchiveMounts() {
					mountsByID[m.MountID] = m
				}
				bp, berr := archive.ResolveBundlePath(row.ArchiveMount, row.ArchiveRelpath, mountsByID)
				if berr != nil {
					var offErr *model.ArchiveOfflineError
					if errors.As(berr, &offErr) {
						a.printOfflineError(offErr, idx)
						_ = idx.Close()
						return exitErr(2)
					}
					_ = idx.Close()
					a.errf("%s\n", a.styleErr(berr.Error()))
					return exitErr(2)
				}
				_ = idx.Close()
				bundlePath = bp
			}

			effTarget := ""
			if strings.TrimSpace(targetRoot) != "" {
				effTarget = config.ExpandPath(strings.TrimSpace(targetRoot))
			}
			res, err := collectors.RestoreBundleFile(cfg, bundlePath, collectors.RestoreOptions{
				TargetRoot: effTarget,
				Force:      force,
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			if asJSON {
				if res.RestoredPaths == nil {
					res.RestoredPaths = []string{}
				}
				return a.writeJSON(res)
			}
			agDisp := res.Agent
			if agDisp == "" {
				agDisp = "-"
			}
			sidDisp := res.RootSessionID
			if sidDisp == "" {
				sidDisp = "-"
			}
			a.outf("%s %s/%s from %s\n", a.styleOK("restored"), agDisp, sidDisp, bundlePath)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVarP(&agent, "agent", "a", "", "agent name when restoring by session_id")
	f.StringVar(&targetRoot, "target-root", "", "override target native agent root directory")
	f.BoolVar(&force, "force", false, "overwrite existing target files or DB rows")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchiveMountsCmd() *cobra.Command {
	var (
		label      string
		removable  bool
		configFile string
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:   "mounts [list|add|remove|init] [arg1] [arg2]",
		Short: "List, initialize, add, or remove archive.mounts entries and .sessiondex-archive.json sentinels.",
		Args:  cobra.RangeArgs(0, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			action := "list"
			if len(args) >= 1 && strings.TrimSpace(args[0]) != "" {
				action = strings.ToLower(strings.TrimSpace(args[0]))
			}
			arg1 := ""
			if len(args) >= 2 {
				arg1 = args[1]
			}
			arg2 := ""
			if len(args) >= 3 {
				arg2 = args[2]
			}
			targetCfg := a.resolveConfigPath(configFile)

			switch action {
			case "list":
				cfg, err := a.loadConfig(targetCfg)
				if err != nil {
					a.errf("%s\n", a.styleErr(err.Error()))
					return exitErr(2)
				}
				var idx *index.Index
				if fi, serr := os.Stat(cfg.IndexPath); serr == nil && !fi.IsDir() {
					if opened, oerr := index.Open(cfg.IndexPath, index.WithReadOnly(true)); oerr == nil {
						idx = opened
						defer idx.Close()
					}
				}
				mounts := collectArchiveMountsSummary(cfg, idx)
				if asJSON {
					return a.writeJSON(map[string]any{
						"archive_dir": cfg.EffectiveArchiveDir(),
						"config_path": targetCfg,
						"mounts":      mounts,
					})
				}
				tbl := newTable("archive mounts",
					colSpec{header: "mount_id"},
					colSpec{header: "label"},
					colSpec{header: "status"},
					colSpec{header: "type"},
					colSpec{header: "bundles", right: true},
					colSpec{header: "indexed", right: true},
					colSpec{header: "path"},
				)
				for _, m := range mounts {
					stDisp := a.styleOK("online")
					if !m.Online {
						stDisp = a.styleWarnOut("offline")
					}
					kindDisp := "mount"
					if m.Primary {
						kindDisp = "primary"
					} else if m.Removable {
						kindDisp = "removable"
					}
					lbl := m.Label
					if lbl == "" {
						lbl = "-"
					}
					tbl.addRow(
						a.styleCyan(m.MountID),
						lbl,
						stDisp,
						kindDisp,
						strconv.Itoa(m.Bundles),
						strconv.Itoa(m.Sessions),
						a.styleDim(m.RootPath),
					)
				}
				tbl.render(a, a.Stdout)
				return nil

			case "init":
				if arg1 == "" {
					a.errf("%s\n", a.styleErr("`archive mounts init` requires a directory PATH"))
					return exitErr(2)
				}
				m, err := archive.EnsureArchiveRoot(config.ExpandPath(arg1), &archive.MountOptions{
					Label:     label,
					Removable: removable,
				})
				if err != nil {
					a.errf("%s\n", a.styleErr(err.Error()))
					return exitErr(2)
				}
				if asJSON {
					return a.writeJSON(map[string]any{
						"mount_id":  m.MountID,
						"label":     m.Label,
						"root_path": m.RootPath,
						"removable": m.Removable,
						"online":    m.Online,
						"sentinel":  filepath.Join(m.RootPath, archive.SentinelFilename),
					})
				}
				a.outf("%s %s  mount_id=%s  label=%s  removable=%t\n",
					a.styleOK("initialized archive root"), m.RootPath, m.MountID, m.Label, m.Removable)
				return nil

			case "add":
				if arg1 == "" || arg2 == "" {
					a.errf("%s\n", a.styleErr("`archive mounts add` requires <name> <path>"))
					return exitErr(2)
				}
				res, err := config.SetArchiveMount(arg1, arg2, targetCfg)
				if err != nil {
					a.errf("%s\n", a.styleErr(err.Error()))
					return exitErr(2)
				}
				mountPath := config.ExpandPath(res.Path)
				var m model.ArchiveMount
				if fi, serr := os.Stat(mountPath); serr == nil && fi.IsDir() {
					_, sentErr := os.Stat(filepath.Join(mountPath, archive.SentinelFilename))
					sentinelExists := sentErr == nil
					initLabel := label
					if initLabel == "" && !sentinelExists {
						initLabel = arg1
					}
					m, err = archive.EnsureArchiveRoot(mountPath, &archive.MountOptions{
						Label:     initLabel,
						Removable: removable,
					})
					if err != nil {
						a.errf("%s\n", a.styleErr(err.Error()))
						return exitErr(2)
					}
				} else {
					lbl := label
					if lbl == "" {
						lbl = arg1
					}
					m = archive.ProbeMount(mountPath, &archive.MountOptions{
						FallbackID: arg1,
						Label:      lbl,
						Removable:  true,
					})
				}
				if asJSON {
					return a.writeJSON(map[string]any{
						"name":        res.Name,
						"path":        res.Path,
						"config_path": res.ConfigPath,
						"mounts":      res.Mounts,
						"mount_id":    m.MountID,
						"label":       m.Label,
						"removable":   m.Removable,
						"online":      m.Online,
					})
				}
				stDisp := a.styleOK("online")
				if !m.Online {
					stDisp = a.styleWarnOut("offline")
				}
				a.outf("%s %s -> %s (%s, mount_id=%s)\n",
					a.styleOK("added mount"), arg1, res.Path, stDisp, m.MountID)
				return nil

			case "remove", "rm", "del":
				if arg1 == "" {
					a.errf("%s\n", a.styleErr("`archive mounts remove` requires <name>"))
					return exitErr(2)
				}
				res, err := config.UnsetArchiveMount(arg1, targetCfg)
				if err != nil {
					a.errf("%s\n", a.styleErr(err.Error()))
					return exitErr(2)
				}
				if asJSON {
					return a.writeJSON(res)
				}
				if res.Existed {
					a.outf("%s %s from %s\n", a.styleOK("removed mount"), arg1, res.ConfigPath)
				} else {
					a.outf("%s %s\n", a.styleWarnOut("mount not found in config:"), arg1)
				}
				return nil

			default:
				a.errf("%s\n", a.styleErr(fmt.Sprintf("unknown mounts action %q; expected: list, add, remove, init", action)))
				return exitErr(2)
			}
		},
	}
	f := cmd.Flags()
	f.StringVar(&label, "label", "", "human-readable mount label (for add/init)")
	f.BoolVar(&removable, "removable", false, "mark mount as removable cold storage (for add/init)")
	f.StringVarP(&configFile, "file", "f", "", "target config.toml file")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchiveCleanCachesCmd() *cobra.Command {
	var (
		agents   []string
		cacheIDs []string
		apply    bool
		yes      bool
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "clean-caches",
		Short: "Inspect or explicitly clean large non-session agent caches and upgrade backups.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			agentsList := splitCSV(agents)
			idsList := splitCSV(cacheIDs)

			if apply {
				dry := true
				preview, err := collectors.CleanCaches(cfg, collectors.CleanCachesOptions{
					Agents: agentsList,
					IDs:    idsList,
					DryRun: &dry,
				})
				if err != nil {
					a.errf("%s\n", a.styleErr(err.Error()))
					return exitErr(2)
				}
				if preview.CleanedCount > 0 {
					prompt := fmt.Sprintf(
						"Delete %d non-session cache/backup item(s) (%s)?",
						preview.CleanedCount, fmtBytes(preview.ReclaimedBytes),
					)
					if err := a.confirmDestructive(prompt, yes); err != nil {
						return err
					}
				}
			}

			dryRun := !apply
			res, err := collectors.CleanCaches(cfg, collectors.CleanCachesOptions{
				Agents: agentsList,
				IDs:    idsList,
				DryRun: &dryRun,
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			if asJSON {
				if res.Cleaned == nil {
					res.Cleaned = []collectors.CacheAdvisory{}
				}
				if res.Skipped == nil {
					res.Skipped = []collectors.CacheSkipItem{}
				}
				return a.writeJSON(res)
			}

			title := fmt.Sprintf("reclaimable non-session caches (%d item(s), %s)",
				res.CleanedCount, fmtBytes(res.ReclaimedBytes))
			if apply {
				title = fmt.Sprintf("cleaned caches (%d item(s), %s)",
					res.CleanedCount, fmtBytes(res.ReclaimedBytes))
			}
			tbl := newTable(title,
				colSpec{header: "id"},
				colSpec{header: "agent"},
				colSpec{header: "size", right: true},
				colSpec{header: "description"},
				colSpec{header: "path"},
			)
			for _, c := range res.Cleaned {
				tbl.addRow(
					a.styleCyan(c.ID),
					c.Agent,
					fmtBytes(c.Bytes),
					c.Description,
					a.styleDim(c.Path),
				)
			}
			tbl.render(a, a.Stdout)
			for _, sk := range res.Skipped {
				a.errf("%s %s: %s\n", a.styleWarn("skipped"), sk.ID, sk.Reason)
			}
			if !apply && res.CleanedCount > 0 {
				a.outf("%s\n", a.styleDim("dry-run only: pass --apply --yes to delete these caches"))
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringArrayVarP(&agents, "agent", "a", nil, "limit to agent(s), repeatable or comma-separated")
	f.StringArrayVar(&cacheIDs, "id", nil, "limit to specific cache advisory id(s), repeatable or csv")
	f.BoolVar(&apply, "apply", false, "delete eligible non-session cache/backup dirs (default: dry-run)")
	f.BoolVarP(&yes, "yes", "y", false, "confirm deletion when --apply is set")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newArchiveLedgerCmd() *cobra.Command {
	var (
		eventsFilter []string
		agents       []string
		limit        int
		asJSON       bool
	)
	cmd := &cobra.Command{
		Use:   "ledger",
		Short: "Inspect recent session lifecycle audit events across archive ledger files.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if limit < 1 || limit > 500 {
				a.errf("%s\n", a.styleErr("--limit must be between 1 and 500"))
				return exitErr(2)
			}
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			wantEvents := make(map[string]bool)
			for _, e := range splitCSV(eventsFilter) {
				wantEvents[e] = true
			}
			wantAgents := make(map[string]bool)
			for _, ag := range splitCSV(agents) {
				wantAgents[strings.ToLower(ag)] = true
			}

			allEvents := make([]map[string]any, 0)
			byEvent := make(map[string]int)

			for _, root := range cfg.AllArchiveRoots() {
				evList, _ := archive.ReadLedger(root)
				for _, ev := range evList {
					evType := strMapVal(ev, "event")
					if evType == "" {
						evType = "unknown"
					}
					byEvent[evType]++
					if len(wantEvents) > 0 && !wantEvents[evType] {
						continue
					}
					evAg := strings.ToLower(strMapVal(ev, "agent"))
					if len(wantAgents) > 0 && !wantAgents[evAg] {
						continue
					}
					cp := make(map[string]any, len(ev)+1)
					for k, v := range ev {
						cp[k] = v
					}
					cp["mount_root"] = root
					allEvents = append(allEvents, cp)
				}
			}

			sort.SliceStable(allEvents, func(i, j int) bool {
				return int64MapVal(allEvents[i], "ts") > int64MapVal(allEvents[j], "ts")
			})

			sliced := allEvents
			if len(sliced) > limit {
				sliced = sliced[:limit]
			}
			payload := map[string]any{
				"total":    len(allEvents),
				"by_event": byEvent,
				"items":    sliced,
			}
			if asJSON {
				return a.writeJSON(payload)
			}

			if len(sliced) == 0 {
				a.outf("%s\n", a.styleDim("no matching ledger events"))
				return nil
			}
			tbl := newTable(
				fmt.Sprintf("lifecycle ledger (%d of %d event(s))", len(sliced), len(allEvents)),
				colSpec{header: "time"},
				colSpec{header: "event"},
				colSpec{header: "agent"},
				colSpec{header: "root_session_id", maxW: 32},
				colSpec{header: "size", right: true},
				colSpec{header: "details", maxW: 44},
			)
			for _, ev := range sliced {
				evType := strMapVal(ev, "event")
				if evType == "" {
					evType = "unknown"
				}
				var evDisp string
				switch evType {
				case "session_deleted", "bundle_deleted":
					evDisp = a.styleRedOut(evType)
				case "source_purged", "moved_off_host", "dedup_removed":
					evDisp = a.styleWarnOut(evType)
				default:
					evDisp = a.styleOK(evType)
				}
				sz := int64MapVal(ev, "bundle_bytes")
				if sz == 0 {
					sz = int64MapVal(ev, "bytes")
				}
				szDisp := "-"
				if sz > 0 {
					szDisp = fmtBytes(sz)
				}
				agDisp := strMapVal(ev, "agent")
				if agDisp == "" {
					agDisp = "-"
				}
				sidDisp := strMapVal(ev, "root_session_id")
				if sidDisp == "" {
					sidDisp = strMapVal(ev, "batch_id")
				}
				if sidDisp == "" {
					sidDisp = "-"
				}
				var details []string
				if sc := strMapVal(ev, "scope"); sc != "" {
					details = append(details, "scope="+sc)
				}
				if dl := strMapVal(ev, "dest_label"); dl != "" {
					details = append(details, "dest="+dl)
				}
				if rp := strMapVal(ev, "relpath"); rp != "" {
					details = append(details, rp)
				}
				if rs := strMapVal(ev, "reason"); rs != "" {
					details = append(details, rs)
				}
				detStr := strings.Join(details, " · ")
				if detStr == "" {
					detStr = "-"
				}
				tbl.addRow(
					a.styleDim(fmtTSMs(int64MapVal(ev, "ts"))),
					evDisp,
					agDisp,
					a.styleCyan(tailRunes(sidDisp, 32)),
					szDisp,
					ellipsizeRunes(detStr, 44),
				)
			}
			tbl.render(a, a.Stdout)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringArrayVarP(&eventsFilter, "event", "e", nil, "filter event type(s), repeatable or csv")
	f.StringArrayVarP(&agents, "agent", "a", nil, "filter by agent(s), repeatable or csv")
	f.IntVarP(&limit, "limit", "l", 50, "max recent events to show (1-500)")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

// -- Small JSON/Map Helpers --------------------------------------------------

func structToMapWithExtra(v any, extraKey string, extraVal any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any)
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if extraKey != "" && extraVal != nil {
		out[extraKey] = extraVal
	}
	return out, nil
}

func strMapVal(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func int64MapVal(m map[string]any, key string) int64 {
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	case json.Number:
		i, _ := n.Int64()
		return i
	case string:
		i, _ := strconv.ParseInt(n, 10, 64)
		return i
	default:
		return 0
	}
}
