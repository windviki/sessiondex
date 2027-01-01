package cli

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/reader"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/search"
	"github.com/windviki/sessiondex/internal/service"
)

func (a *App) newScanCmd() *cobra.Command {
	var (
		full        bool
		agents      []string
		prune       bool
		archiveOnly bool
		quiet       bool
		asJSON      bool
	)
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Scan agent session directories and `.sdx` archive mounts to update the index incrementally.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			var progress scanner.ProgressFn
			if !quiet && !asJSON {
				progress = func(msg string) {
					a.errf("%s\n", a.styleDimErr(msg))
				}
			}
			stats, err := scanner.ScanConfig(cfg, scanner.ScanOptions{
				Ctx:         cmd.Context(),
				Full:        full,
				Only:        splitCSV(agents),
				Prune:       prune,
				ArchiveOnly: archiveOnly,
				Progress:    progress,
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(1)
			}
			if asJSON {
				out := stats.ToMap()
				out["index_path"] = cfg.IndexPath
				return a.writeJSON(out)
			}

			tbl := newTable("scan complete",
				colSpec{header: "agent"},
				colSpec{header: "sessions", right: true},
				colSpec{header: "sources", right: true},
				colSpec{header: "skipped", right: true},
				colSpec{header: "messages", right: true},
				colSpec{header: "errors", right: true},
			)
			names := make([]string, 0, len(stats.Agents))
			for name := range stats.Agents {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				s := stats.Agents[name]
				tbl.addRow(
					name,
					strconv.Itoa(s.Sessions),
					strconv.Itoa(s.SourcesScanned),
					strconv.Itoa(s.SourcesSkipped),
					strconv.Itoa(s.Messages),
					strconv.Itoa(s.Errors),
				)
			}
			if stats.Archive != nil {
				ar := stats.Archive
				mLabel := fmt.Sprintf("archive (%d online", ar.MountsOnline)
				if ar.MountsOffline > 0 {
					mLabel += fmt.Sprintf(", %d offline", ar.MountsOffline)
				}
				mLabel += ")"
				tbl.addRow(
					mLabel,
					strconv.Itoa(ar.Sessions),
					strconv.Itoa(ar.SourcesScanned),
					strconv.Itoa(ar.SourcesSkipped),
					strconv.Itoa(ar.Messages),
					strconv.Itoa(ar.Errors),
				)
			}
			tbl.render(a, a.Stdout)
			a.outf("%s messages indexed in %.1fs -> %s\n",
				a.styleOK(strconv.Itoa(stats.TotalMessages())),
				stats.DurationS,
				cfg.IndexPath,
			)
			return nil
		},
	}

	f := cmd.Flags()
	f.BoolVar(&full, "full", false, "rebuild the index (or specified agents) from scratch")
	f.StringArrayVarP(&agents, "agent", "a", nil, "limit scan to these agents (repeatable or comma-separated)")
	f.BoolVar(&prune, "prune", false, "remove watermarks/messages for deleted source files")
	f.BoolVar(&archiveOnly, "archive-only", false, "scan only configured .sdx archive mounts (skip live providers)")
	f.BoolVarP(&quiet, "quiet", "q", false, "suppress progress messages")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) printResultNotes(note string, termHits map[string]int, env search.IndexEnvelopeInfo) {
	if note != "" {
		a.outf("%s\n", a.styleDim("note: "+note))
	}
	if len(termHits) > 0 {
		keys := make([]string, 0, len(termHits))
		for k := range termHits {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%d", k, termHits[k]))
		}
		a.outf("%s\n", a.styleDim("term hits: "+strings.Join(parts, ", ")))
	}
	if env.Hint != "" {
		a.outf("%s\n", a.styleWarnOut(env.Hint))
	}
}

func (a *App) newSearchCmd() *cobra.Command {
	var (
		agents          []string
		role            string
		dateFrom        string
		dateTo          string
		tools           []string
		models          []string
		inFields        []string
		fieldsAlias     []string
		cwd             string
		sessionID       string
		subagentFlag    bool
		mainOnlyFlag    bool
		storage         string
		order           string
		prefer          string
		limit           int
		offset          int
		compact         bool
		relaxed         bool
		includeInjected bool
		asJSON          bool
	)

	cmd := &cobra.Command{
		Use:   "search [query]",
		Short: "Full-text search across indexed agent messages.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			q := ""
			if len(args) > 0 {
				q = args[0]
			}
			subagent, err := triStateBool(cmd, "subagent", "main-only")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			tsFrom, tsTo, err := a.parseDates(dateFrom, dateTo)
			if err != nil {
				return err
			}
			idx, err := a.openIndex(cfg)
			if err != nil {
				return err
			}
			defer idx.Close()

			var roles []string
			if strings.TrimSpace(role) != "" {
				roles = []string{strings.TrimSpace(role)}
			}
			allFields := append(append([]string(nil), inFields...), fieldsAlias...)
			var preferList []string
			if strings.TrimSpace(prefer) != "" {
				preferList = splitCSV([]string{prefer})
			}

			res, err := search.SearchMessages(idx, search.SearchOptions{
				Query:           q,
				Agents:          splitCSV(agents),
				Roles:           roles,
				TSFrom:          tsFrom,
				TSTo:            tsTo,
				Tools:           splitCSV(tools),
				Models:          splitCSV(models),
				Fields:          splitCSV(allFields),
				Cwd:             cwd,
				SessionID:       sessionID,
				Subagent:        subagent,
				Storage:         storage,
				Order:           order,
				Prefer:          preferList,
				Limit:           limit,
				Offset:          offset,
				Compact:         compact && asJSON,
				Fallback:        relaxed,
				ExcludeInjected: !includeInjected,
				ContextText:     reader.ContextTextFunc(cfg),
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			strictTotal := res.Total
			if res.StrictTotal != nil {
				strictTotal = *res.StrictTotal
			}
			env := search.IndexEnvelope(idx, tsFrom, &strictTotal)

			if asJSON {
				type searchJSONOut struct {
					Total        int                     `json:"total"`
					Relaxed      string                  `json:"relaxed,omitempty"`
					StrictTotal  *int                    `json:"strict_total,omitempty"`
					Note         string                  `json:"note,omitempty"`
					TermHits     map[string]int          `json:"term_hits,omitempty"`
					InjectedHits int                     `json:"injected_hits,omitempty"`
					Items        any                     `json:"items"`
					Index        search.IndexEnvelopeInfo `json:"index"`
				}
				var items any = res.Items
				if res.Compact {
					if res.CompactItems == nil {
						items = []search.CompactMessageHit{}
					} else {
						items = res.CompactItems
					}
				} else if res.Items == nil {
					items = []search.MessageHit{}
				}
				return a.writeJSON(searchJSONOut{
					Total:        res.Total,
					Relaxed:      res.Relaxed,
					StrictTotal:  res.StrictTotal,
					Note:         res.Note,
					TermHits:     res.TermHits,
					InjectedHits: res.InjectedHits,
					Items:        items,
					Index:        env,
				})
			}

			a.printResultNotes(res.Note, res.TermHits, env)
			qLabel := "None"
			if len(args) > 0 {
				qLabel = fmt.Sprintf("%q", q)
			}
			tbl := newTable(fmt.Sprintf("%d match(es) for %s", res.Total, qLabel),
				colSpec{header: "id", right: true},
				colSpec{header: "ts"},
				colSpec{header: "agent"},
				colSpec{header: "role"},
				colSpec{header: "model", maxW: 20},
				colSpec{header: "session", maxW: 30},
				colSpec{header: "snippet", maxW: 76},
			)
			for _, item := range res.Items {
				agDisp := item.Agent
				if item.Session.Storage == "archive" {
					if item.Session.ArchiveOnline {
						agDisp += " " + a.styleDim("(arch)")
					} else {
						agDisp += " " + a.styleWarnOut("(offline)")
					}
				}
				roleDisp := a.styleOK("agent")
				if item.Role == "user" {
					roleDisp = a.styleBlue("user")
				}
				modelDisp := item.Model
				if modelDisp == "" {
					modelDisp = "-"
				}
				tbl.addRow(
					a.styleDim(strconv.FormatInt(item.ID, 10)),
					a.styleDim(fmtISOPrefix(item.TS)),
					agDisp,
					roleDisp,
					ellipsizeRunes(modelDisp, 20),
					a.styleCyan(tailRunes(item.Session.SessionID, 30)),
					ellipsizeRunes(singleLine(stripMark(item.Snippet)), 76),
				)
			}
			tbl.render(a, a.Stdout)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringArrayVarP(&agents, "agent", "a", nil, "agent name(s), repeatable or comma-separated")
	f.StringVarP(&role, "role", "r", "", "user | assistant")
	f.StringVar(&dateFrom, "from", "", "today | yesterday | -2h | -7d | YYYY-MM-DD | ISO datetime")
	f.StringVar(&dateTo, "to", "", "end date/time filter")
	f.StringArrayVarP(&tools, "tool", "t", nil, "tool name(s), repeatable or comma-separated")
	f.StringArrayVarP(&models, "model", "m", nil, "model id or glob (repeatable or comma-separated)")
	f.StringArrayVar(&inFields, "in", nil, "scope full-text search to fields: text, reasoning/thinking, tools, outputs")
	f.StringArrayVar(&fieldsAlias, "fields", nil, "alias for --in")
	f.StringVar(&cwd, "cwd", "", "working dir glob/prefix")
	f.StringVar(&sessionID, "session", "", "session id")
	f.BoolVar(&subagentFlag, "subagent", false, "include only subagent messages")
	f.BoolVar(&mainOnlyFlag, "main-only", false, "exclude subagent messages")
	f.StringVar(&storage, "storage", "", "storage filter: all | live | archived")
	f.StringVar(&order, "order", "bm25", "bm25 | ts")
	f.StringVarP(&prefer, "prefer", "p", "", "rank these roles first (user|assistant), no filtering")
	f.IntVarP(&limit, "limit", "l", 50, "maximum matches to return")
	f.IntVar(&offset, "offset", 0, "pagination offset")
	f.BoolVar(&compact, "compact", false, "with --json: slim rows (ids, role, ts, snippet) like the MCP tools")
	f.BoolVar(&relaxed, "relaxed", false, "retry a zero-hit AND query loose (tagged `relaxed`) and report per-term hits")
	f.BoolVar(&includeInjected, "include-injected", false, "also match harness-injected user rows (environment, skill catalogs, hook output)")
	f.BoolVar(&asJSON, "json", false, "machine-readable output")
	return cmd
}

func (a *App) newSessionsCmd() *cobra.Command {
	var (
		agents          []string
		role            string
		dateFrom        string
		dateTo          string
		tools           []string
		cwd             string
		models          []string
		inFields        []string
		fieldsAlias     []string
		subagentFlag    bool
		mainOnlyFlag    bool
		storage         string
		order           string
		prefer          string
		limit           int
		offset          int
		compact         bool
		relaxed         bool
		includeInjected bool
		asJSON          bool
	)

	cmd := &cobra.Command{
		Use:   "sessions [query]",
		Short: "List sessions matching filters (query = any-message full-text).",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			q := ""
			if len(args) > 0 {
				q = args[0]
			}
			subagent, err := triStateBool(cmd, "subagent", "main-only")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			tsFrom, tsTo, err := a.parseDates(dateFrom, dateTo)
			if err != nil {
				return err
			}
			idx, err := a.openIndex(cfg)
			if err != nil {
				return err
			}
			defer idx.Close()

			var roles []string
			if strings.TrimSpace(role) != "" {
				roles = []string{strings.TrimSpace(role)}
			}
			allFields := append(append([]string(nil), inFields...), fieldsAlias...)
			var preferList []string
			if strings.TrimSpace(prefer) != "" {
				preferList = splitCSV([]string{prefer})
			}

			res, err := search.SearchSessions(idx, search.SearchOptions{
				Query:           q,
				Agents:          splitCSV(agents),
				Roles:           roles,
				TSFrom:          tsFrom,
				TSTo:            tsTo,
				Tools:           splitCSV(tools),
				Cwd:             cwd,
				Subagent:        subagent,
				Models:          splitCSV(models),
				Fields:          splitCSV(allFields),
				Storage:         storage,
				Order:           order,
				Prefer:          preferList,
				Limit:           limit,
				Offset:          offset,
				Compact:         compact && asJSON,
				Fallback:        relaxed,
				ExcludeInjected: !includeInjected,
				ContextText:     reader.ContextTextFunc(cfg),
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			strictTotal := res.Total
			if res.StrictTotal != nil {
				strictTotal = *res.StrictTotal
			}
			env := search.IndexEnvelope(idx, tsFrom, &strictTotal)

			if asJSON {
				type sessionsJSONOut struct {
					Total        int                     `json:"total"`
					Relaxed      string                  `json:"relaxed,omitempty"`
					StrictTotal  *int                    `json:"strict_total,omitempty"`
					Note         string                  `json:"note,omitempty"`
					TermHits     map[string]int          `json:"term_hits,omitempty"`
					InjectedHits int                     `json:"injected_hits,omitempty"`
					Items        any                     `json:"items"`
					Index        search.IndexEnvelopeInfo `json:"index"`
				}
				var items any = res.Items
				if res.Compact {
					if res.CompactItems == nil {
						items = []search.CompactSessionHit{}
					} else {
						items = res.CompactItems
					}
				} else if res.Items == nil {
					items = []search.SessionHit{}
				}
				return a.writeJSON(sessionsJSONOut{
					Total:        res.Total,
					Relaxed:      res.Relaxed,
					StrictTotal:  res.StrictTotal,
					Note:         res.Note,
					TermHits:     res.TermHits,
					InjectedHits: res.InjectedHits,
					Items:        items,
					Index:        env,
				})
			}

			a.printResultNotes(res.Note, res.TermHits, env)
			tbl := newTable(fmt.Sprintf("%d session(s)", res.Total),
				colSpec{header: "agent"},
				colSpec{header: "session", maxW: 32},
				colSpec{header: "last activity"},
				colSpec{header: "msgs", right: true},
				colSpec{header: "tokens", right: true},
				colSpec{header: "cache", right: true},
				colSpec{header: "miss", right: true},
				colSpec{header: "cost", right: true},
				colSpec{header: "model", maxW: 20},
				colSpec{header: "title", maxW: 36},
			)
			for _, s := range res.Items {
				u := s.Usage
				agDisp := s.Agent
				if s.Storage == "archive" {
					if s.ArchiveOnline {
						agDisp += " " + a.styleDim("(arch)")
					} else {
						agDisp += " " + a.styleWarnOut("(offline)")
					}
				}
				missDisp := "-"
				if u.LargeCacheMisses > 0 {
					missDisp = a.styleWarnOut(strconv.Itoa(u.LargeCacheMisses))
				}
				modelDisp := strings.Join(s.Models, ", ")
				if modelDisp == "" {
					modelDisp = "-"
				}
				tbl.addRow(
					agDisp,
					a.styleCyan(tailRunes(s.SessionID, 32)),
					a.styleDim(fmtISOPrefix(s.LastTS)),
					strconv.Itoa(s.MatchedMessages),
					fmtTok(u.TotalTokens),
					fmtPct(u.CacheHitRate),
					missDisp,
					fmtCost(u.CostUSD),
					ellipsizeRunes(modelDisp, 20),
					ellipsizeRunes(singleLine(stripMark(s.Title)), 36),
				)
			}
			tbl.render(a, a.Stdout)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringArrayVarP(&agents, "agent", "a", nil, "agent name(s), repeatable or comma-separated")
	f.StringVarP(&role, "role", "r", "", "user | assistant")
	f.StringVar(&dateFrom, "from", "", "start date/time filter")
	f.StringVar(&dateTo, "to", "", "end date/time filter")
	f.StringArrayVarP(&tools, "tool", "t", nil, "tool name(s), repeatable or comma-separated")
	f.StringVar(&cwd, "cwd", "", "working dir glob/prefix")
	f.StringArrayVarP(&models, "model", "m", nil, "model id or glob (repeatable or comma-separated)")
	f.StringArrayVar(&inFields, "in", nil, "scope full-text search to fields: text, reasoning/thinking, tools, outputs")
	f.StringArrayVar(&fieldsAlias, "fields", nil, "alias for --in")
	f.BoolVar(&subagentFlag, "subagent", false, "include only subagent sessions")
	f.BoolVar(&mainOnlyFlag, "main-only", false, "exclude subagent sessions")
	f.StringVar(&storage, "storage", "", "storage filter: all | live | archived")
	f.StringVar(&order, "order", "", "bm25 | ts | tokens | misses | cost")
	f.StringVarP(&prefer, "prefer", "p", "", "rank these roles first (user|assistant)")
	f.IntVarP(&limit, "limit", "l", 30, "maximum sessions to return")
	f.IntVar(&offset, "offset", 0, "pagination offset")
	f.BoolVar(&compact, "compact", false, "with --json: slim rows without token/cache telemetry")
	f.BoolVar(&relaxed, "relaxed", false, "retry a zero-hit AND query loose (tagged `relaxed`) and report per-term hits")
	f.BoolVar(&includeInjected, "include-injected", false, "also match harness-injected user rows (environment, skill catalogs, hook output)")
	f.BoolVar(&asJSON, "json", false, "machine-readable output")
	return cmd
}

func (a *App) newStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show index statistics, archive mounts, config path, autostart state, and local server status.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			srv := service.Status(cfg, true, service.Options{})
			idx, err := a.openIndex(cfg)
			if err != nil {
				return err
			}
			defer idx.Close()

			st, err := idx.Stats()
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(1)
			}
			agentsList, err := search.ListAgents(idx, "")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(1)
			}
			if agentsList == nil {
				agentsList = []index.AgentStats{}
			}
			mountsList := collectArchiveMountsSummary(cfg, idx)

			var lastScanStr *string
			if st.LastScan > 0 {
				s := time.UnixMilli(st.LastScan).In(time.Local).Format("2006-01-02 15:04:05")
				lastScanStr = &s
			}

			if asJSON {
				var cfgPath any
				if cfg.ConfigPath != "" {
					cfgPath = cfg.ConfigPath
				}
				payload := map[string]any{
					"index_path":        st.IndexPath,
					"index_size_bytes":  st.IndexSizeBytes,
					"sessions":          st.Sessions,
					"live_sessions":     st.LiveSessions,
					"archived_sessions": st.ArchivedSessions,
					"messages":          st.Messages,
					"tools_indexed":     st.ToolsIndexed,
					"agents":            agentsList,
					"archive_dir":       cfg.EffectiveArchiveDir(),
					"archive_mounts":    mountsList,
					"usage":             st.Usage,
					"last_scan":         lastScanStr,
					"server":            srv,
					"service":           srv,
					"config_path":       cfgPath,
					"web_enabled":       cfg.WebEnabled,
					"autostart_enabled": cfg.Autostart,
				}
				return a.writeJSON(payload)
			}

			tbl := newTable("sessiondex index",
				colSpec{header: "agent"},
				colSpec{header: "sessions", right: true},
				colSpec{header: "messages", right: true},
				colSpec{header: "last activity"},
			)
			for _, ag := range agentsList {
				tbl.addRow(
					ag.Agent,
					strconv.Itoa(ag.Sessions),
					strconv.Itoa(ag.Messages),
					a.styleDim(fmtISOPrefix(ag.LastActivity)),
				)
			}
			tbl.render(a, a.Stdout)

			tIdx := "ready"
			if !st.ToolsIndexed {
				tIdx = "pending (run `sessiondex scan`)"
			}
			lsDisp := "-"
			if lastScanStr != nil {
				lsDisp = *lastScanStr
			}
			a.outf("path: %s  size: %.1fMB  tool-index: %s  last scan: %s\n",
				st.IndexPath, float64(st.IndexSizeBytes)/1e6, tIdx, lsDisp)
			a.outf("sessions: total=%d  live=%d  archived=%d\n",
				st.Sessions, st.LiveSessions, st.ArchivedSessions)
			if len(mountsList) > 0 {
				parts := make([]string, 0, len(mountsList))
				for _, m := range mountsList {
					stTag := a.styleOK("online")
					if !m.Online {
						stTag = a.styleWarnOut("offline")
					}
					label := m.Label
					if label == "" {
						label = m.MountID
					}
					parts = append(parts, fmt.Sprintf("%s(%s, %d sess)", label, stTag, m.Sessions))
				}
				a.outf("archive mounts: %s\n", strings.Join(parts, ", "))
			}
			if st.Usage.HasUsage {
				a.outf("tokens: in=%s (fresh=%s, cache=%s, hit=%s)  out=%s  large-cache-misses=%d  cost=%s\n",
					fmtTok(st.Usage.InputTokens),
					fmtTok(st.Usage.FreshInputTokens),
					fmtTok(st.Usage.CacheReadTokens),
					fmtPct(st.Usage.CacheHitRate),
					fmtTok(st.Usage.OutputTokens),
					st.Usage.LargeCacheMisses,
					fmtCost(st.Usage.CostUSD),
				)
			}
			if srv.Running {
				webNote := "Web UI on"
				if !srv.WebEnabled {
					webNote = "Web UI off (API/MCP only)"
				}
				pidNote := ""
				if srv.PID != nil {
					pidNote = fmt.Sprintf("  pid=%d", *srv.PID)
				}
				a.outf("server: %s at %s (%s)%s\n", a.styleOK("running"), srv.URL, webNote, pidNote)
			} else {
				cfgNote := "enabled"
				if !cfg.WebEnabled {
					cfgNote = "disabled in config"
				}
				a.outf("server: %s (web UI %s; start with `sessiondex service ensure` or `sessiondex web`)\n",
					a.styleDim("stopped"), cfgNote)
			}
			autoCfg := a.styleOK("enabled")
			if !srv.AutostartEnabled {
				autoCfg = a.styleWarnOut("disabled")
			}
			autoInst := "not installed"
			if srv.AutostartInstalled {
				autoInst = "installed"
			}
			a.outf("autostart: %s (%s: %s; toggle via `sessiondex config service.autostart true|false`)\n",
				autoCfg, srv.Backend, autoInst)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newModelsCmd() *cobra.Command {
	var (
		agents   []string
		cwd      string
		dateFrom string
		dateTo   string
		storage  string
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "models",
		Short: "List models recorded in the index with message/session counts.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			tsFrom, tsTo, err := a.parseDates(dateFrom, dateTo)
			if err != nil {
				return err
			}
			idx, err := a.openIndex(cfg)
			if err != nil {
				return err
			}
			defer idx.Close()

			rows, err := search.ListModels(idx, search.ListModelsOptions{
				Agents:  splitCSV(agents),
				Cwd:     cwd,
				TSFrom:  tsFrom,
				TSTo:    tsTo,
				Storage: storage,
			})
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			if rows == nil {
				rows = []index.ModelStat{}
			}
			if asJSON {
				return a.writeJSON(map[string]any{"items": rows})
			}

			tbl := newTable("models",
				colSpec{header: "model"},
				colSpec{header: "messages", right: true},
				colSpec{header: "sessions", right: true},
				colSpec{header: "input", right: true},
				colSpec{header: "fresh", right: true},
				colSpec{header: "cache%", right: true},
				colSpec{header: "output", right: true},
				colSpec{header: "misses", right: true},
				colSpec{header: "cost", right: true},
				colSpec{header: "last"},
			)
			for _, r := range rows {
				u := r.Usage
				missDisp := "-"
				if u.LargeCacheMisses > 0 {
					missDisp = a.styleWarnOut(strconv.Itoa(u.LargeCacheMisses))
				}
				tbl.addRow(
					a.styleCyan(r.Model),
					strconv.Itoa(r.Messages),
					strconv.Itoa(r.Sessions),
					fmtTok(u.InputTokens),
					fmtTok(u.FreshInputTokens),
					fmtPct(u.CacheHitRate),
					fmtTok(u.OutputTokens),
					missDisp,
					fmtCost(u.CostUSD),
					a.styleDim(fmtISOPrefix(r.LastTS)),
				)
			}
			tbl.render(a, a.Stdout)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringArrayVarP(&agents, "agent", "a", nil, "agent name(s), repeatable or comma-separated")
	f.StringVar(&cwd, "cwd", "", "working dir glob/prefix")
	f.StringVar(&dateFrom, "from", "", "start date/time filter")
	f.StringVar(&dateTo, "to", "", "end date/time filter")
	f.StringVar(&storage, "storage", "", "storage filter: all | live | archived")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newAgentsCmd() *cobra.Command {
	var (
		storage string
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "agents",
		Short: "List agents present in the index.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			idx, err := a.openIndex(cfg)
			if err != nil {
				return err
			}
			defer idx.Close()

			items, err := search.ListAgents(idx, storage)
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			if items == nil {
				items = []index.AgentStats{}
			}
			if asJSON {
				return a.writeJSON(items)
			}
			for _, ag := range items {
				last := ""
				if ag.LastActivity != nil {
					last = *ag.LastActivity
				}
				a.outf("%-12s sessions=%-6d messages=%-8d last=%s\n",
					ag.Agent, ag.Sessions, ag.Messages, last)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&storage, "storage", "", "storage filter: all | live | archived")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func (a *App) newToolsCmd() *cobra.Command {
	var (
		agent   string
		storage string
		limit   int
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "tools",
		Short: "List tool names appearing in the index (for tool-type filters).",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			idx, err := a.openIndex(cfg)
			if err != nil {
				return err
			}
			defer idx.Close()

			items, err := search.ListTools(idx, agent, storage)
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			if items == nil {
				items = []index.ToolCount{}
			}
			if limit > 0 && len(items) > limit {
				items = items[:limit]
			}
			if asJSON {
				return a.writeJSON(items)
			}
			for _, t := range items {
				a.outf("%-30s %d\n", t.Tool, t.Count)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVarP(&agent, "agent", "a", "", "limit to a specific agent")
	f.StringVar(&storage, "storage", "", "storage filter: all | live | archived")
	f.IntVarP(&limit, "limit", "l", 50, "maximum tools to return")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}
