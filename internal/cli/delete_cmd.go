package cli

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/windviki/sessiondex/internal/archive/collectors"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/reader"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/search"
)

func (a *App) renderDeleteDangerWarning(treeCount, sessionCount int, liveBytes, archiveBytes int64, scope string) {
	totalB := liveBytes + archiveBytes
	scopeDesc := scope
	switch scope {
	case "all":
		scopeDesc = "Live agent storage AND .sdx archive bundles"
	case "live":
		scopeDesc = "Live agent storage ONLY (.sdx archives kept intact)"
	case "archive":
		scopeDesc = ".sdx archive bundles ONLY (live agent storage kept intact)"
	}

	title := " PERMANENT DELETION — IRREVERSIBLE "
	lines := []string{
		a.styleBoldErr("WARNING: This action PERMANENTLY deletes session data from disk and CANNOT be undone!"),
		"",
		fmt.Sprintf("  Scope:        %s", a.colorize(a.Stderr, "1", scopeDesc)),
		fmt.Sprintf("  Targets:      %s (%d total session(s) incl. subagents)",
			a.styleBoldErr(fmt.Sprintf("%d session tree(s)", treeCount)), sessionCount),
		fmt.Sprintf("  Reclaiming:   %s  (live=%s, archive=%s)",
			a.styleBoldErr(fmtBytes(totalB)), fmtBytes(liveBytes), fmtBytes(archiveBytes)),
		"",
		a.styleDimErr("Tip: To free space safely while keeping a searchable lossless backup, use `sessiondex archive run --purge-source` instead."),
	}

	maxW := visibleLen(title) + 4
	for _, l := range lines {
		if vl := visibleLen(l); vl > maxW {
			maxW = vl
		}
	}
	borderColor := func(s string) string { return a.styleBoldErr(s) }

	leftDash := (maxW - visibleLen(title)) / 2
	if leftDash < 2 {
		leftDash = 2
	}
	rightDash := maxW - visibleLen(title) - leftDash
	if rightDash < 2 {
		rightDash = 2
	}

	a.errf("%s%s%s%s%s\n",
		borderColor("+"+strings.Repeat("-", leftDash+1)),
		borderColor(title),
		borderColor(strings.Repeat("-", rightDash+1)+"+"),
		"", "",
	)
	for _, l := range lines {
		pad := maxW - visibleLen(l)
		if pad < 0 {
			pad = 0
		}
		a.errf("%s %s%s %s\n", borderColor("|"), l, strings.Repeat(" ", pad), borderColor("|"))
	}
	a.errf("%s\n", borderColor("+"+strings.Repeat("-", maxW+2)+"+"))
}

// resolveArchiveSessionFilters expands unambiguous short session-id prefixes via
// index.sqlite when available, matching Python's _resolve_archive_session_filters.
func resolveArchiveSessionFilters(cfg *config.Config, agents, sessions []string) ([]string, []string, error) {
	if len(sessions) == 0 {
		return agents, sessions, nil
	}
	fi, err := os.Stat(cfg.IndexPath)
	if err != nil || fi.IsDir() {
		return agents, sessions, nil
	}
	idx, err := index.Open(cfg.IndexPath, index.WithReadOnly(true))
	if err != nil {
		return agents, sessions, nil
	}
	defer idx.Close()

	hintAgent := ""
	if len(agents) == 1 {
		hintAgent = agents[0]
	}
	resolvedIDs := make([]string, 0, len(sessions))
	resolvedAgents := make([]string, 0)
	seenAgents := make(map[string]bool)
	allResolved := true

	for _, rawSID := range sessions {
		row, rerr := idx.ResolveSession(hintAgent, rawSID)
		if rerr != nil {
			return nil, nil, rerr
		}
		if row != nil {
			resolvedIDs = append(resolvedIDs, row.SessionID)
			if !seenAgents[row.Agent] {
				seenAgents[row.Agent] = true
				resolvedAgents = append(resolvedAgents, row.Agent)
			}
		} else {
			resolvedIDs = append(resolvedIDs, rawSID)
			allResolved = false
		}
	}

	effAgents := agents
	if len(effAgents) == 0 && allResolved && len(resolvedAgents) > 0 {
		effAgents = resolvedAgents
	}
	return effAgents, resolvedIDs, nil
}

func deletePlanToMap(plan *collectors.DeletePlanResult) map[string]any {
	items := plan.Items
	if items == nil {
		items = []collectors.DeletePlanItem{}
	}
	skipped := plan.SkippedActive
	if skipped == nil {
		skipped = []collectors.DeletePlanItem{}
	}
	offline := plan.OfflineBlocked
	if offline == nil {
		offline = []collectors.DeletePlanItem{}
	}
	return map[string]any{
		"scope":               plan.Scope,
		"items":               items,
		"skipped_active":      skipped,
		"offline_blocked":     offline,
		"total_live_bytes":    plan.TotalLiveBytes,
		"total_archive_bytes": plan.TotalArchiveBytes,
		"total_bytes":         plan.TotalBytes,
		"skipped_bytes":       plan.SkippedBytes,
	}
}

func (a *App) newDeleteCmd() *cobra.Command {
	var (
		agents            []string
		sessions          []string
		olderThan         string
		before            string
		cwd               string
		scope             string
		storageAlias      string
		nativeArchived    bool
		minSize           string
		dryRun            bool
		activeGrace       int
		forceOnlineSQLite bool
		compactIndex      bool
		noScan            bool
		yes               bool
		asJSON            bool
	)

	cmd := &cobra.Command{
		Use:   "delete [target] [session_id]",
		Short: "PERMANENTLY delete session(s) from live agent storage and/or `.sdx` archives (irreversible).",
		Long: `PERMANENTLY delete session(s) from live agent storage and/or .sdx archives (irreversible).

Examples:
  sessiondex delete 169dea0b --dry-run
  sessiondex delete claude 169dea0b
  sessiondex delete claude/169dea0b --scope live --yes
  sessiondex delete --agent claude --older-than 60d --dry-run`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			effScope := scope
			if cmd.Flags().Changed("storage") && !cmd.Flags().Changed("scope") {
				effScope = storageAlias
			}

			agentsList := splitCSV(agents)
			sessionsList := splitCSV(sessions)

			if len(args) >= 1 {
				if len(args) == 2 {
					ag := strings.ToLower(strings.TrimSpace(args[0]))
					if ag != "auto" && ag != "*" && ag != "" {
						agentsList = append(agentsList, ag)
					}
					sessionsList = append(sessionsList, strings.TrimSpace(args[1]))
				} else {
					rawT := strings.TrimSpace(args[0])
					if slash := strings.IndexByte(rawT, '/'); slash > 0 {
						first := strings.ToLower(strings.TrimSpace(rawT[:slash]))
						rest := strings.TrimSpace(rawT[slash+1:])
						if model.IsValidAgent(first) && rest != "" {
							agentsList = append(agentsList, first)
							sessionsList = append(sessionsList, rest)
						} else {
							sessionsList = append(sessionsList, rawT)
						}
					} else {
						sessionsList = append(sessionsList, rawT)
					}
				}
			}

			hasSelector := len(agentsList) > 0 ||
				len(sessionsList) > 0 ||
				strings.TrimSpace(olderThan) != "" ||
				strings.TrimSpace(before) != "" ||
				strings.TrimSpace(cwd) != "" ||
				nativeArchived ||
				strings.TrimSpace(minSize) != ""

			if !hasSelector {
				a.errf("%s\nSpecify a session ID (`sessiondex delete <id>`) or filter flags (`--agent`, `--older-than`, `--before`, `--cwd`, `--session`). Use `--dry-run` first to preview.\n",
					a.styleBoldErr("refusing bare `sessiondex delete` without target or filters"))
				return exitErr(2)
			}

			var olderDays *float64
			if strings.TrimSpace(olderThan) != "" {
				d, derr := ParseDurationDays(olderThan)
				if derr != nil {
					a.errf("%s\n", a.styleBoldErr(derr.Error()))
					return exitErr(2)
				}
				olderDays = &d
			}
			var beforeTS *int64
			if strings.TrimSpace(before) != "" {
				ts, berr := search.ParseDate(before, true)
				if berr != nil {
					a.errf("%s\n", a.styleBoldErr(berr.Error()))
					return exitErr(2)
				}
				beforeTS = ts
			}
			var minBytes int64
			if strings.TrimSpace(minSize) != "" {
				b, serr := ParseSizeBytes(minSize)
				if serr != nil {
					a.errf("%s\n", a.styleBoldErr(serr.Error()))
					return exitErr(2)
				}
				minBytes = b
			}

			archOpts := buildArchiveOptions(cfg, archiveFlagOverrides{
				activeGrace:       &activeGrace,
				forceOnlineSQLite: forceOnlineSQLite,
			})

			effAgents, effSessions, err := resolveArchiveSessionFilters(cfg, agentsList, sessionsList)
			if err != nil {
				a.errf("%s\n", a.styleBoldErr(err.Error()))
				return exitErr(2)
			}

			var idx *index.Index
			if fi, serr := os.Stat(cfg.IndexPath); serr == nil && !fi.IsDir() {
				idx, err = index.Open(cfg.IndexPath, index.WithCacheMissThreshold(cfg.CacheMissThreshold))
				if err != nil {
					a.errf("%s\n", a.styleBoldErr(err.Error()))
					return exitErr(2)
				}
				defer func() {
					if idx != nil {
						_ = idx.Close()
					}
				}()
			}

			plan, err := collectors.PlanDelete(idx, cfg, collectors.DeleteOptions{
				Agents:             effAgents,
				OlderThanDays:      olderDays,
				BeforeTS:           beforeTS,
				CwdGlob:            cwd,
				SessionIDs:         effSessions,
				NativeArchivedOnly: nativeArchived,
				MinBytes:           minBytes,
				Scope:              effScope,
				Archive:            archOpts,
			})
			if err != nil {
				a.errf("%s\n", a.styleBoldErr(err.Error()))
				return exitErr(2)
			}

			if len(plan.Items) == 0 {
				if asJSON {
					out := deletePlanToMap(plan)
					out["dry_run"] = dryRun
					out["deleted_count"] = 0
					if err := a.writeJSON(out); err != nil {
						return err
					}
				} else {
					if len(plan.SkippedActive) > 0 {
						a.errf("%s %d session tree(s) are currently active/locked:\n",
							a.styleWarn("blocked:"), len(plan.SkippedActive))
						for _, it := range plan.SkippedActive {
							a.errf("  %s: %s\n",
								a.styleWarn(it.Agent+"/"+it.RootSessionID), it.ActiveReason)
						}
					}
					if len(plan.OfflineBlocked) > 0 {
						for _, it := range plan.OfflineBlocked {
							lbl := it.OfflineMountLabel
							if lbl == "" {
								lbl = it.OfflineMountID
							}
							mp := it.OfflineMountPath
							if mp == "" {
								mp = "-"
							}
							a.errf("%s %s (%s) — mount the archive volume before deleting\n",
								a.styleBoldErr("archive mount offline:"), lbl, mp)
						}
					}
					if len(plan.SkippedActive) == 0 && len(plan.OfflineBlocked) == 0 {
						if len(sessionsList) == 1 {
							agHint := ""
							if len(effAgents) == 1 {
								agHint = effAgents[0]
							}
							if stub := reader.CheckRelocatedSession(cfg, agHint, sessionsList[0]); stub != nil {
								a.errf("%s\n", a.styleWarn("relocated: "+stub.ToError().Error()))
								return exitErr(1)
							}
						}
						a.errf("%s\n", a.styleWarn("no matching sessions found to delete"))
					}
				}
				if len(plan.SkippedActive) > 0 || len(plan.OfflineBlocked) > 0 || len(sessionsList) > 0 {
					return exitErr(1)
				}
				return nil
			}

			totalTrees := len(plan.Items)
			totalSessions := 0
			for _, it := range plan.Items {
				if len(it.SessionIDs) > 0 {
					totalSessions += len(it.SessionIDs)
				} else {
					totalSessions++
				}
			}

			if dryRun {
				if asJSON {
					out := deletePlanToMap(plan)
					out["dry_run"] = true
					return a.writeJSON(out)
				}
				tbl := newTable(
					fmt.Sprintf("DELETE PREVIEW (dry-run): %d tree(s), %d session(s), %s  [scope=%s]",
						totalTrees, totalSessions, fmtBytes(plan.TotalBytes), plan.Scope),
					colSpec{header: "agent"},
					colSpec{header: "root_session_id", maxW: 32},
					colSpec{header: "trees", right: true},
					colSpec{header: "live", right: true},
					colSpec{header: "archive", right: true},
					colSpec{header: "last activity"},
					colSpec{header: "title", maxW: 32},
				)
				for _, it := range plan.Items {
					liveDisp := "-"
					if it.HasLive {
						liveDisp = fmtBytes(it.LiveBytes)
					} else if it.StaleIndexOnly {
						liveDisp = "stale-idx"
					}
					archDisp := "-"
					if it.HasArchive {
						archDisp = fmtBytes(it.ArchiveBytes)
					}
					ts := it.LastTS
					if ts == 0 {
						ts = it.FirstTS
					}
					title := it.Title
					if title == "" {
						title = "-"
					}
					tc := len(it.SessionIDs)
					if tc < 1 {
						tc = 1
					}
					tbl.addRow(
						it.Agent,
						a.styleCyan(tailRunes(it.RootSessionID, 32)),
						strconv.Itoa(tc),
						a.styleRedOut(liveDisp),
						a.styleRedOut(archDisp),
						a.styleDim(fmtTSMs(ts)),
						ellipsizeRunes(singleLine(title), 32),
					)
				}
				tbl.render(a, a.Stdout)
				if len(plan.SkippedActive) > 0 {
					a.errf("%s\n", a.styleWarn(fmt.Sprintf("skipped %d active/locked tree(s)", len(plan.SkippedActive))))
				}
				if len(plan.OfflineBlocked) > 0 {
					a.errf("%s\n", a.styleErr(fmt.Sprintf("blocked %d tree(s) on offline archive mount(s)", len(plan.OfflineBlocked))))
				}
				a.outf("%s\n", a.styleDim("dry-run only: nothing was deleted. Re-run without --dry-run (or add --yes) to permanently delete."))
				return nil
			}

			if !asJSON {
				tbl := newTable(
					fmt.Sprintf("Sessions queued for PERMANENT DELETION [scope=%s]", plan.Scope),
					colSpec{header: "agent"},
					colSpec{header: "root_session_id", maxW: 32},
					colSpec{header: "trees", right: true},
					colSpec{header: "live", right: true},
					colSpec{header: "archive", right: true},
					colSpec{header: "title", maxW: 34},
				)
				limitShow := totalTrees
				if limitShow > 25 {
					limitShow = 25
				}
				for _, it := range plan.Items[:limitShow] {
					liveDisp := "-"
					if it.HasLive {
						liveDisp = fmtBytes(it.LiveBytes)
					} else if it.StaleIndexOnly {
						liveDisp = "stale-idx"
					}
					archDisp := "-"
					if it.HasArchive {
						archDisp = fmtBytes(it.ArchiveBytes)
					}
					title := it.Title
					if title == "" {
						title = "-"
					}
					tc := len(it.SessionIDs)
					if tc < 1 {
						tc = 1
					}
					tbl.addRow(
						it.Agent,
						a.styleCyan(tailRunes(it.RootSessionID, 32)),
						strconv.Itoa(tc),
						a.styleRedOut(liveDisp),
						a.styleRedOut(archDisp),
						ellipsizeRunes(singleLine(title), 34),
					)
				}
				if totalTrees > 25 {
					tbl.addRow("...", fmt.Sprintf("+%d more", totalTrees-25), "", "", "", "")
				}
				tbl.render(a, a.Stdout)
				a.renderDeleteDangerWarning(
					totalTrees, totalSessions, plan.TotalLiveBytes, plan.TotalArchiveBytes, plan.Scope,
				)
			}

			if !yes {
				if a.Stdin == nil || a.IsStdinTTY == nil || !a.IsStdinTTY(a.Stdin) {
					a.errf("%s\n", a.styleBoldErr("refusing permanent deletion in non-interactive mode; re-run with --yes to confirm"))
					return exitErr(2)
				}
				a.errf("%s\n", a.styleBoldErr(fmt.Sprintf(
					"PERMANENTLY DELETE %d session tree(s) (%d session(s), %s)?",
					totalTrees, totalSessions, fmtBytes(plan.TotalBytes),
				)))
				a.errf("Proceed with irreversible deletion? [y/N]: ")
				rd := bufio.NewReader(a.Stdin)
				line, rerr := rd.ReadString('\n')
				ans := strings.ToLower(strings.TrimSpace(line))
				if (rerr != nil && len(line) == 0) || (ans != "y" && ans != "yes") {
					a.errf("%s\n", a.styleWarn("aborted — nothing was deleted"))
					return exitErr(1)
				}
			}

			effIdx := idx
			if noScan {
				effIdx = nil
			}
			res, err := collectors.DeleteSessions(effIdx, cfg, collectors.DeleteOptions{
				Plan:    plan,
				Scope:   effScope,
				Archive: archOpts,
			})
			if err != nil {
				a.errf("%s\n", a.styleBoldErr(err.Error()))
				return exitErr(2)
			}

			compacted := false
			var scanMap map[string]any
			if compactIndex && !noScan && res.DeletedCount > 0 {
				if idx != nil {
					_ = idx.Close()
					idx = nil
				}
				scanStats, serr := scanner.ScanConfig(cfg, scanner.ScanOptions{
					Ctx:  cmd.Context(),
					Full: true,
				})
				if serr != nil {
					a.errf("%s\n", a.styleErr(fmt.Sprintf("compact index rescan failed: %v", serr)))
					return exitErr(1)
				}
				scanMap = scanStats.ToMap()
				compacted = true
			}

			if asJSON {
				deleted := res.Deleted
				if deleted == nil {
					deleted = []collectors.DeletedRecord{}
				}
				skippedActive := res.SkippedActive
				if skippedActive == nil {
					skippedActive = []collectors.ArchiveSkipItem{}
				}
				offlineBlocked := res.OfflineBlocked
				if offlineBlocked == nil {
					offlineBlocked = []collectors.OfflineBlockedItem{}
				}
				errs := res.Errors
				if errs == nil {
					errs = []collectors.ArchiveFailureItem{}
				}
				liveDetails := res.LiveDetails
				if liveDetails == nil {
					liveDetails = map[string]*collectors.PurgeAgentResult{}
				}
				out := map[string]any{
					"scope":                     res.Scope,
					"deleted":                   deleted,
					"deleted_count":             res.DeletedCount,
					"live_deleted_count":        res.LiveDeletedCount,
					"archive_deleted_count":     res.ArchiveDeletedCount,
					"stale_pruned_count":        res.StalePrunedCount,
					"reclaimed_live_bytes":      res.ReclaimedLiveBytes,
					"reclaimed_archive_bytes":   res.ReclaimedArchiveBytes,
					"reclaimed_bytes":           res.ReclaimedBytes,
					"skipped_active":            skippedActive,
					"offline_blocked":           offlineBlocked,
					"errors":                    errs,
					"live_details":              liveDetails,
					"compact_index_recommended": res.CompactIndexRecommended,
					"compacted_index":           compacted,
				}
				if scanMap != nil {
					out["scan"] = scanMap
				}
				if err := a.writeJSON(out); err != nil {
					return err
				}
				if res.DeletedCount == 0 && (len(res.Errors) > 0 || len(res.SkippedActive) > 0) {
					return exitErr(1)
				}
				return nil
			}

			a.outf("%s %d session tree(s)  reclaimed=%s (live=%s, archive=%s)  skipped_active=%d  errors=%d\n",
				a.styleRedOut("deleted"), res.DeletedCount,
				fmtBytes(res.ReclaimedBytes), fmtBytes(res.ReclaimedLiveBytes), fmtBytes(res.ReclaimedArchiveBytes),
				len(res.SkippedActive), len(res.Errors))
			for _, sk := range res.SkippedActive {
				a.errf("%s %s/%s: %s\n", a.styleWarn("skipped (active)"), sk.Agent, sk.RootSessionID, sk.Reason)
			}
			for _, e := range res.Errors {
				a.errf("%s %s/%s: %s\n", a.styleErr("error"), e.Agent, e.RootSessionID, e.Error)
			}
			if !compacted && res.DeletedCount > 0 {
				a.outf("%s\n", a.styleDim("tip: run `sessiondex scan --full` (or pass `--compact-index`) to reclaim FTS5 orphan space in index.sqlite"))
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringArrayVarP(&agents, "agent", "a", nil, "limit to agent(s), repeatable or comma-separated")
	f.StringArrayVarP(&sessions, "session", "s", nil, "specific session id(s) or prefixes, repeatable or csv")
	f.StringVar(&olderThan, "older-than", "", "only sessions older than duration (e.g. 30d, 12h, 2w)")
	f.StringVar(&before, "before", "", "only sessions before date (YYYY-MM-DD, -30d, ISO datetime)")
	f.StringVar(&cwd, "cwd", "", "working directory glob")
	f.StringVar(&scope, "scope", "all", "what storage copies to delete: all (default) | live | archive")
	f.StringVar(&storageAlias, "storage", "", "alias for --scope")
	f.BoolVar(&nativeArchived, "native-archived", false, "only sessions marked archived natively by their agent")
	f.StringVar(&minSize, "min-size", "", "minimum estimated size to match (e.g. 1M, 500K)")
	f.BoolVarP(&dryRun, "dry-run", "n", false, "preview blast radius without deleting anything")
	f.IntVar(&activeGrace, "active-grace", 300, "active-session mtime grace window in seconds")
	f.BoolVar(&forceOnlineSQLite, "force-online-sqlite", false, "allow SQLite delete with passive WAL checkpoint when live writer holds FD")
	f.BoolVar(&compactIndex, "compact-index", false, "rebuild and VACUUM index.sqlite after deleting to reclaim orphan FTS5 space")
	f.BoolVar(&noScan, "no-scan", false, "skip updating index.sqlite after deletion")
	f.BoolVarP(&yes, "yes", "y", false, "confirm permanent deletion without interactive prompt")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}
