package cli

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/exporter"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/reader"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/search"
)

// parseAgentSessionArgs parses either `<session_id>`, `<agent>/<session_id>`,
// or `<agent> <session_id>`.
func parseAgentSessionArgs(args []string) (agent, sessionID string) {
	if len(args) >= 2 {
		return strings.TrimSpace(args[0]), strings.TrimSpace(args[1])
	}
	raw := strings.TrimSpace(args[0])
	if idx := strings.IndexByte(raw, '/'); idx > 0 {
		first := strings.TrimSpace(raw[:idx])
		rest := strings.TrimSpace(raw[idx+1:])
		low := strings.ToLower(first)
		if (model.IsValidAgent(low) || low == "auto" || low == "*") && rest != "" {
			return low, rest
		}
	}
	return "auto", raw
}

// resolveOrExit resolves (agent, sessionID) with at most one automatic
// incremental rescan on a miss, or prints actionable diagnostics and exits.
func (a *App) resolveOrExit(idx *index.Index, cfg *config.Config, agent, sessionID string) (*index.SessionRow, error) {
	row, scanned, err := scanner.ResolveOrRefresh(idx, cfg, agent, sessionID)
	if err != nil {
		a.errf("%s\n", a.styleErr(err.Error()))
		return nil, exitErr(2)
	}
	if row != nil {
		return row, nil
	}
	payload := search.NotFoundPayload(idx, agent, sessionID, scanned, reader.RelocatedCheckFunc(cfg))
	if msg, ok := payload["error"].(string); ok && msg != "" {
		a.errf("%s\n", a.styleErr(msg))
	} else {
		a.errf("%s\n", a.styleErr(fmt.Sprintf("session not found: %s/%s", agent, sessionID)))
	}
	if rel, ok := payload["relocated"].(map[string]any); ok && rel != nil {
		if msg, ok := rel["message"].(string); ok && msg != "" {
			a.errf("%s\n", a.styleWarn("relocated: "+msg))
		}
	} else if hint, ok := payload["hint"].(string); ok && hint != "" {
		a.errf("%s\n", a.styleWarn(hint))
	}
	if suggs, ok := payload["suggestions"].([]string); ok && len(suggs) > 0 {
		a.errf("suggestions: %s\n", strings.Join(suggs, "; "))
	}
	return nil, exitErr(1)
}

func (a *App) handleSessionReadErr(err error, idx *index.Index) error {
	var offErr *model.ArchiveOfflineError
	if errors.As(err, &offErr) {
		a.printOfflineError(offErr, idx)
		return exitErr(2)
	}
	var relErr *model.ArchiveRelocatedError
	if errors.As(err, &relErr) {
		a.errf("%s\n", a.styleWarn("relocated: "+relErr.Error()))
		return exitErr(1)
	}
	a.errf("%s\n", a.styleErr(err.Error()))
	return exitErr(2)
}

func exportManifestMap(res *exporter.ExportResult) map[string]any {
	parts := res.Parts
	if parts == nil {
		parts = []string{}
	}
	m := map[string]any{
		"agent":      res.Agent,
		"session_id": res.SessionID,
		"title":      res.Title,
		"format":     string(res.Format),
		"mime_type":  res.MIMEType,
		"parts":      parts,
		"total":      res.Total,
		"matched":    res.Matched,
		"returned":   res.Returned,
		"offset":     res.Offset,
		"bytes":      res.Bytes,
		"lines":      res.Lines,
	}
	if res.Turns > 0 {
		m["turns"] = res.Turns
	}
	if res.Path != "" {
		m["path"] = res.Path
	}
	return m
}

func (a *App) newShowCmd() *cobra.Command {
	var (
		role           string
		subagentFlag   bool
		mainOnlyFlag   bool
		tools          []string
		grep           string
		dateFrom       string
		dateTo         string
		around         int64
		contextN       int
		startIdx       int
		endIdx         int
		tailN          int
		lastN          int
		offset         int
		limit          int
		showAll        bool
		parts          string
		fmtFlag        string
		output         string
		maxText        int
		maxThinking    int
		maxToolOutput  int
		stripReminders bool
		noUsage        bool
		asJSON         bool
	)

	cmd := &cobra.Command{
		Use:   "show [agent] <session_id>",
		Short: "Print a session's messages read from the original storage (live or `.sdx` archive).",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			agent, sessionID := parseAgentSessionArgs(args)
			subagent, err := triStateBool(cmd, "subagent", "main-only")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			tsFrom, tsTo, err := a.parseDates(dateFrom, dateTo)
			if err != nil {
				return err
			}
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			var aroundPtr *int64
			if cmd.Flags().Changed("around") {
				v := around
				aroundPtr = &v
			}
			var startPtr, endPtr, tailPtr *int
			if cmd.Flags().Changed("start") {
				v := startIdx
				startPtr = &v
			}
			if cmd.Flags().Changed("end") {
				v := endIdx
				endPtr = &v
			}
			if cmd.Flags().Changed("tail") {
				v := tailN
				tailPtr = &v
			} else if cmd.Flags().Changed("last") {
				v := lastN
				tailPtr = &v
			}
			var effLimit *int
			if !showAll && tailPtr == nil {
				v := limit
				effLimit = &v
			}
			effCtx := 0
			if aroundPtr != nil || strings.TrimSpace(grep) != "" {
				effCtx = contextN
			}

			idx, err := a.openIndex(cfg)
			if err != nil {
				return err
			}
			defer idx.Close()

			row, err := a.resolveOrExit(idx, cfg, agent, sessionID)
			if err != nil {
				return err
			}

			// Formatted or file-targeted output delegates directly to the exporter.
			if cmd.Flags().Changed("format") || cmd.Flags().Changed("output") {
				effFmt := fmtFlag
				if effFmt == "" {
					effFmt = "auto"
				}
				incUsage := !noUsage
				thresh := cfg.CacheMissThreshold
				res, err := reader.ExportSession(idx, cfg, row.Agent, row.SessionID, exporter.Options{
					Format:             effFmt,
					Parts:              parts,
					OutputPath:         output,
					Role:               role,
					Subagent:           subagent,
					Tools:              splitCSV(tools),
					TSFrom:             tsFrom,
					TSTo:               tsTo,
					Grep:               grep,
					AroundMessageID:    aroundPtr,
					Context:            effCtx,
					Start:              startPtr,
					End:                endPtr,
					Tail:               tailPtr,
					Offset:             offset,
					Limit:              effLimit,
					MaxText:            maxText,
					MaxThinking:        maxThinking,
					MaxToolOutput:      maxToolOutput,
					StripReminders:     stripReminders,
					IncludeUsage:       &incUsage,
					CacheMissThreshold: &thresh,
				})
				if err != nil {
					return a.handleSessionReadErr(err, idx)
				}
				if res == nil {
					a.errf("%s\n", a.styleErr(fmt.Sprintf("session not found: %s/%s", agent, sessionID)))
					return exitErr(1)
				}
				if output != "" {
					manifest := exportManifestMap(res)
					if asJSON {
						return a.writeJSON(manifest)
					}
					a.outf("%s %d item(s) (%d bytes, %s) -> %s\n",
						a.styleOK("wrote"), res.Returned, res.Bytes, res.Format, res.Path)
					return nil
				}
				_, err = a.Stdout.Write([]byte(res.Content))
				return err
			}

			// When --parts is explicitly set without --format/--output, project via exporter.
			if strings.TrimSpace(parts) != "" {
				incUsage := !noUsage
				thresh := cfg.CacheMissThreshold
				res, err := reader.ExportSession(idx, cfg, row.Agent, row.SessionID, exporter.Options{
					Format:             "json",
					Parts:              parts,
					Role:               role,
					Subagent:           subagent,
					Tools:              splitCSV(tools),
					TSFrom:             tsFrom,
					TSTo:               tsTo,
					Grep:               grep,
					AroundMessageID:    aroundPtr,
					Context:            effCtx,
					Start:              startPtr,
					End:                endPtr,
					Tail:               tailPtr,
					Offset:             offset,
					Limit:              effLimit,
					MaxText:            maxText,
					MaxThinking:        maxThinking,
					MaxToolOutput:      maxToolOutput,
					StripReminders:     stripReminders,
					IncludeUsage:       &incUsage,
					CacheMissThreshold: &thresh,
				})
				if err != nil {
					return a.handleSessionReadErr(err, idx)
				}
				if res == nil || res.Data == nil {
					a.errf("%s\n", a.styleErr(fmt.Sprintf("session not found: %s/%s", agent, sessionID)))
					return exitErr(1)
				}
				if asJSON {
					return a.writeJSON(res.Data)
				}
				a.renderExtractedSession(res.Data)
				return nil
			}

			result, err := reader.ReadSessionMessages(idx, cfg, row.Agent, row.SessionID, reader.ReadSessionOptions{
				Role:               role,
				Subagent:           subagent,
				Tools:              splitCSV(tools),
				TSFrom:             tsFrom,
				TSTo:               tsTo,
				Grep:               grep,
				AroundMessageID:    aroundPtr,
				Context:            effCtx,
				Start:              startPtr,
				End:                endPtr,
				Tail:               tailPtr,
				Offset:             offset,
				Limit:              effLimit,
				MaxTextChars:       maxText,
				MaxThinkingChars:   maxThinking,
				MaxToolOutputChars: maxToolOutput,
				StripReminders:     stripReminders,
			})
			if err != nil {
				return a.handleSessionReadErr(err, idx)
			}
			if result == nil {
				a.errf("%s\n", a.styleErr(fmt.Sprintf("session not found: %s/%s", agent, sessionID)))
				return exitErr(1)
			}
			if asJSON {
				return a.writeJSON(result.ToMap())
			}

			storageNote := ""
			if result.Meta.EffectiveStorage() == "archive" {
				m := result.Meta.ArchiveMount
				if m == "" {
					m = "-"
				}
				storageNote = fmt.Sprintf("  storage: archive (mount=%s)", m)
			}
			title := result.Meta.Title
			if title == "" {
				title = "-"
			}
			cwdDisp := result.Meta.Cwd
			if cwdDisp == "" {
				cwdDisp = "-"
			}
			a.outf("%s/%s\n  title: %s\n  cwd: %s  messages: %d (showing %d)%s\n",
				a.styleBold(result.Agent), result.SessionID, title, cwdDisp,
				result.Total, result.Returned, storageNote)

			for _, m := range result.Messages {
				who := a.styleOK("agent")
				if m.Record.Role == "user" {
					who = a.styleBlue("user")
				}
				locRef := locatorRefString(m.Record.Locator)
				modDisp := m.Record.Model
				if modDisp == "" {
					modDisp = "-"
				}
				a.outf("--- [#%d] %s %s %s #%s ---\n",
					m.Index, who, fmtISOPrefix(m.TS), a.styleMagenta(modDisp), locRef)

				text := m.Record.Text
				if text == "" && m.Record.Reasoning != "" {
					text = ellipsizeRunes(m.Record.Reasoning, 400)
				}
				if text != "" {
					a.outf("%s\n", text)
				} else {
					a.outf("%s\n", a.styleDim("(tool call)"))
				}
				for _, t := range m.Record.Tools {
					a.outf("  %s %s\n", a.styleMagenta(t.Name), ellipsizeRunes(t.InputSummary, 120))
					out := t.Output
					if out == "" {
						out = t.ResultPreview
					}
					if out != "" {
						a.outf("    %s\n", a.styleDim(ellipsizeRunes(out, 200)))
					}
				}
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVarP(&role, "role", "r", "", "user | assistant")
	f.BoolVar(&subagentFlag, "subagent", false, "include only subagent messages")
	f.BoolVar(&mainOnlyFlag, "main-only", false, "exclude subagent messages")
	f.StringArrayVarP(&tools, "tool", "t", nil, "only messages calling these tools (repeatable or csv)")
	f.StringVar(&grep, "grep", "", "filter messages matching regex/substring")
	f.StringVar(&dateFrom, "from", "", "start time filter within session")
	f.StringVar(&dateTo, "to", "", "end time filter within session")
	f.Int64Var(&around, "around", 0, "message id to center on")
	f.IntVarP(&contextN, "context", "c", 3, "messages around --around / --grep")
	f.IntVar(&startIdx, "start", 0, "0-based start message index (inclusive)")
	f.IntVar(&endIdx, "end", 0, "0-based end message index (exclusive)")
	f.IntVar(&tailN, "tail", 0, "show last N matching messages")
	f.IntVar(&lastN, "last", 0, "alias for --tail")
	f.IntVar(&offset, "offset", 0, "pagination offset")
	f.IntVarP(&limit, "limit", "l", 20, "maximum messages to show")
	f.BoolVar(&showAll, "all", false, "return all messages (ignore --limit)")
	f.StringVarP(&parts, "parts", "P", "", "content parts/preset: dialogue|compact|standard|full|tools_only or comma-separated parts")
	f.StringVarP(&fmtFlag, "format", "f", "", "render format: markdown|text|json|jsonl|html|outline")
	f.StringVarP(&output, "output", "o", "", "write formatted output directly to this file")
	f.IntVar(&maxText, "max-text", 0, "max chars per message text")
	f.IntVar(&maxThinking, "max-thinking", 0, "max chars per thinking block")
	f.IntVar(&maxToolOutput, "max-tool-output", 0, "max chars per tool output")
	f.BoolVar(&stripReminders, "strip-reminders", false, "strip injected system reminders / skill catalogs")
	f.BoolVar(&noUsage, "no-usage", false, "with --format/--output: omit token/cache telemetry")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}

func locatorRefString(loc model.Locator) string {
	if loc.Line > 0 {
		return strconv.Itoa(loc.Line)
	}
	if loc.MessageID != "" {
		return loc.MessageID
	}
	if loc.Kind == model.LocatorKindSDX {
		return strconv.Itoa(loc.Seq)
	}
	return ""
}

func (a *App) renderExtractedSession(data *exporter.ExtractedSession) {
	storageNote := ""
	if data.Session.Storage == "archive" {
		m := data.Session.ArchiveMount
		if m == "" {
			m = "-"
		}
		storageNote = fmt.Sprintf("  storage: archive (mount=%s)", m)
	}
	title := data.Session.Title
	if title == "" {
		title = "-"
	}
	cwdDisp := data.Session.Cwd
	if cwdDisp == "" {
		cwdDisp = "-"
	}
	a.outf("%s/%s\n  title: %s\n  cwd: %s  messages: %d (showing %d)%s\n",
		a.styleBold(data.Agent), data.SessionID, title, cwdDisp,
		data.Total, data.Returned, storageNote)

	for _, m := range data.Messages {
		who := a.styleOK("agent")
		if m.Role == "user" {
			who = a.styleBlue("user")
		}
		modDisp := m.Model
		if modDisp == "" {
			modDisp = "-"
		}
		a.outf("--- [#%d] %s %s %s #%s ---\n",
			m.Index, who, fmtISOPrefix(m.TS), a.styleMagenta(modDisp), locatorRefString(m.Locator))

		text := ""
		if m.Text != nil && *m.Text != "" {
			text = *m.Text
		} else if m.Thinking != nil && *m.Thinking != "" {
			text = ellipsizeRunes(*m.Thinking, 400)
		}
		if text != "" {
			a.outf("%s\n", text)
		} else {
			a.outf("%s\n", a.styleDim("(tool call)"))
		}
		if m.Tools != nil {
			for _, t := range *m.Tools {
				a.outf("  %s %s\n", a.styleMagenta(t.Name), ellipsizeRunes(t.InputSummary, 120))
				out := t.Output
				if out == "" {
					out = t.ResultPreview
				}
				if out != "" {
					a.outf("    %s\n", a.styleDim(ellipsizeRunes(out, 200)))
				}
			}
		}
	}
}

func (a *App) newExportCmd() *cobra.Command {
	var (
		fmtFlag        string
		parts          string
		output         string
		role           string
		subagentFlag   bool
		mainOnlyFlag   bool
		tools          []string
		grep           string
		dateFrom       string
		dateTo         string
		around         int64
		contextN       int
		startIdx       int
		endIdx         int
		tailN          int
		lastN          int
		offset         int
		limit          int
		maxText        int
		maxThinking    int
		maxToolOutput  int
		stripReminders bool
		keepEmpty      bool
		noUsage        bool
		asJSON         bool
	)

	cmd := &cobra.Command{
		Use:   "export [agent] <session_id>",
		Short: "Export all or part of a session in markdown, text, json, jsonl, html, or outline format.",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			agent, sessionID := parseAgentSessionArgs(args)
			subagent, err := triStateBool(cmd, "subagent", "main-only")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			tsFrom, tsTo, err := a.parseDates(dateFrom, dateTo)
			if err != nil {
				return err
			}
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			effFmt := fmtFlag
			if asJSON && output == "" && fmtFlag == "auto" {
				effFmt = "json"
			}

			var aroundPtr *int64
			if cmd.Flags().Changed("around") {
				v := around
				aroundPtr = &v
			}
			effCtx := 0
			if cmd.Flags().Changed("context") {
				effCtx = contextN
			} else if aroundPtr != nil {
				effCtx = 3
			}

			var startPtr, endPtr, tailPtr, limitPtr *int
			if cmd.Flags().Changed("start") {
				v := startIdx
				startPtr = &v
			}
			if cmd.Flags().Changed("end") {
				v := endIdx
				endPtr = &v
			}
			if cmd.Flags().Changed("tail") {
				v := tailN
				tailPtr = &v
			} else if cmd.Flags().Changed("last") {
				v := lastN
				tailPtr = &v
			}
			if cmd.Flags().Changed("limit") {
				v := limit
				limitPtr = &v
			}

			var skipEmptyPtr *bool
			if keepEmpty {
				f := false
				skipEmptyPtr = &f
			}
			incUsage := !noUsage

			idx, err := a.openIndex(cfg)
			if err != nil {
				return err
			}
			defer idx.Close()

			row, err := a.resolveOrExit(idx, cfg, agent, sessionID)
			if err != nil {
				return err
			}

			thresh := cfg.CacheMissThreshold
			res, err := reader.ExportSession(idx, cfg, row.Agent, row.SessionID, exporter.Options{
				Format:             effFmt,
				Parts:              parts,
				OutputPath:         output,
				Role:               role,
				Subagent:           subagent,
				Tools:              splitCSV(tools),
				TSFrom:             tsFrom,
				TSTo:               tsTo,
				Grep:               grep,
				AroundMessageID:    aroundPtr,
				Context:            effCtx,
				Start:              startPtr,
				End:                endPtr,
				Tail:               tailPtr,
				Offset:             offset,
				Limit:              limitPtr,
				MaxText:            maxText,
				MaxThinking:        maxThinking,
				MaxToolOutput:      maxToolOutput,
				StripReminders:     stripReminders,
				SkipEmpty:          skipEmptyPtr,
				IncludeUsage:       &incUsage,
				CacheMissThreshold: &thresh,
			})
			if err != nil {
				return a.handleSessionReadErr(err, idx)
			}
			if res == nil {
				a.errf("%s\n", a.styleErr(fmt.Sprintf("session not found: %s/%s", agent, sessionID)))
				return exitErr(1)
			}

			if output != "" {
				manifest := exportManifestMap(res)
				if asJSON {
					return a.writeJSON(manifest)
				}
				a.outf("%s %s/%s (%d/%d items, %s, parts=%s, %d bytes) -> %s\n",
					a.styleOK("exported"), res.Agent, res.SessionID,
					res.Returned, res.Total, res.Format,
					strings.Join(res.Parts, ","), res.Bytes, res.Path)
				return nil
			}
			_, err = a.Stdout.Write([]byte(res.Content))
			return err
		},
	}

	f := cmd.Flags()
	f.StringVarP(&fmtFlag, "format", "f", "auto", "auto (by -o ext, default markdown) | markdown/md | text/txt | json | jsonl | html | outline")
	f.StringVarP(&parts, "parts", "P", "", "preset (dialogue|compact|standard|full|tools_only|all) or comma-separated parts")
	f.StringVarP(&output, "output", "o", "", "write directly to this file (stdout if omitted)")
	f.StringVarP(&role, "role", "r", "", "user | assistant")
	f.BoolVar(&subagentFlag, "subagent", false, "include only subagent messages")
	f.BoolVar(&mainOnlyFlag, "main-only", false, "exclude subagent messages")
	f.StringArrayVarP(&tools, "tool", "t", nil, "only messages calling these tools (repeatable or csv)")
	f.StringVar(&grep, "grep", "", "filter messages matching regex/substring")
	f.StringVar(&dateFrom, "from", "", "start time filter within session")
	f.StringVar(&dateTo, "to", "", "end time filter within session")
	f.Int64Var(&around, "around", 0, "message id to center on")
	f.IntVarP(&contextN, "context", "c", 0, "surrounding messages around --around (default 3) or --grep (default 0)")
	f.IntVar(&startIdx, "start", 0, "0-based start message index (inclusive)")
	f.IntVar(&endIdx, "end", 0, "0-based end message index (exclusive)")
	f.IntVar(&tailN, "tail", 0, "last N matching messages")
	f.IntVar(&lastN, "last", 0, "alias for --tail")
	f.IntVar(&offset, "offset", 0, "pagination offset")
	f.IntVarP(&limit, "limit", "l", 0, "max messages (default: all)")
	f.IntVar(&maxText, "max-text", 0, "max chars per message text")
	f.IntVar(&maxThinking, "max-thinking", 0, "max chars per thinking block")
	f.IntVar(&maxToolOutput, "max-tool-output", 0, "max chars per tool output")
	f.BoolVar(&stripReminders, "strip-reminders", false, "strip injected system reminders / skill catalogs")
	f.BoolVar(&keepEmpty, "keep-empty", false, "keep messages whose selected parts are empty")
	f.BoolVar(&noUsage, "no-usage", false, "omit token/cache telemetry (usage tables, per-turn markers, stats payload)")
	f.BoolVar(&asJSON, "json", false, "print manifest as JSON (with -o) or export as JSON (stdout)")
	return cmd
}

func (a *App) newStatsCmd() *cobra.Command {
	var (
		threshold int
		storage   string
		asJSON    bool
	)
	cmd := &cobra.Command{
		Use:   "stats [agent] <session_id>",
		Short: "Show session token, cache hit, fresh input, large cache invalidation, subagent, and cost stats.",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			agent, sessionID := parseAgentSessionArgs(args)
			cfg, err := a.loadConfig("")
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}
			effThr := cfg.CacheMissThreshold
			if cmd.Flags().Changed("threshold") {
				effThr = threshold
			}
			wantStorage, err := search.NormalizeStorage(storage)
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(2)
			}

			idx, err := a.openIndex(cfg)
			if err != nil {
				return err
			}
			defer idx.Close()

			row, err := a.resolveOrExit(idx, cfg, agent, sessionID)
			if err != nil {
				return err
			}
			rowStorage := row.Storage
			if rowStorage == "" {
				rowStorage = "live"
			}
			if wantStorage != "" && rowStorage != wantStorage {
				a.errf("%s\n", a.styleErr(fmt.Sprintf(
					"session %s/%s is stored as '%s', not '%s'",
					row.Agent, row.SessionID, rowStorage, wantStorage,
				)))
				return exitErr(1)
			}

			bd, err := idx.SessionUsageBreakdown(row.ID, effThr)
			if err != nil {
				a.errf("%s\n", a.styleErr(err.Error()))
				return exitErr(1)
			}

			archOnline := true
			if rowStorage == "archive" && row.ArchiveMount != "" {
				if mrow, merr := idx.GetArchiveMount(row.ArchiveMount); merr == nil && mrow != nil {
					archOnline = mrow.Online
				}
			}

			modelsList := []string{}
			for _, m := range strings.Split(row.Models, ",") {
				if m != "" {
					modelsList = append(modelsList, m)
				}
			}

			if asJSON {
				subagents := bd.Subagents
				if subagents == nil {
					subagents = []index.SubagentBreakdown{}
				}
				missEvents := bd.CacheMissEvents
				if missEvents == nil {
					missEvents = []index.CacheMissEvent{}
				}
				var archivedAt any
				var archOnlineVal any
				if rowStorage == "archive" {
					if row.ArchivedAt > 0 {
						archivedAt = row.ArchivedAt
					}
					archOnlineVal = archOnline
				}
				payload := map[string]any{
					"agent":                row.Agent,
					"session_id":           row.SessionID,
					"title":                row.Title,
					"cwd":                  row.Cwd,
					"subagent":             row.Subagent,
					"parent_session_id":    row.ParentSessionID,
					"msg_count":            row.MsgCount,
					"models":               modelsList,
					"storage":              rowStorage,
					"archive_mount":        row.ArchiveMount,
					"archive_relpath":      row.ArchiveRelpath,
					"archived_at":          archivedAt,
					"source_host":          row.SourceHost,
					"archive_online":       archOnlineVal,
					"cache_miss_threshold": bd.CacheMissThreshold,
					"usage":                bd.Usage,
					"usage_with_children":  bd.UsageWithChildren,
					"main_usage":           bd.MainUsage,
					"subagent_usage":       bd.SubagentUsage,
					"subagents":            subagents,
					"parent_session":       bd.ParentSession,
					"cache_miss_events":    missEvents,
				}
				return a.writeJSON(payload)
			}

			title := row.Title
			if title == "" {
				title = "-"
			}
			u := bd.Usage
			a.outf("%s/%s  %s\n", a.styleBold(row.Agent), row.SessionID, title)
			a.outf("  input=%s  fresh=%s  cache_read=%s (%s)  cache_write=%s  output=%s  cost=%s\n",
				fmtTok(u.InputTokens), fmtTok(u.FreshInputTokens),
				fmtTok(u.CacheReadTokens), fmtPct(u.CacheHitRate),
				fmtTok(u.CacheWriteTokens), fmtTok(u.OutputTokens), fmtCost(u.CostUSD))
			a.outf("  large_cache_misses=%d (fresh=%s, threshold>=%s)\n",
				u.LargeCacheMisses, fmtTok(u.LargeCacheMissTokens), fmtIntWithCommas(effThr))

			if len(bd.Subagents) > 0 {
				st := newTable("subagents breakdown",
					colSpec{header: "scope"},
					colSpec{header: "kind"},
					colSpec{header: "msgs", right: true},
					colSpec{header: "input", right: true},
					colSpec{header: "fresh", right: true},
					colSpec{header: "cache%", right: true},
					colSpec{header: "output", right: true},
					colSpec{header: "misses", right: true},
					colSpec{header: "cost", right: true},
				)
				mu := bd.MainUsage
				st.addRow(
					"main", "main", "-",
					fmtTok(mu.InputTokens), fmtTok(mu.FreshInputTokens),
					fmtPct(mu.CacheHitRate), fmtTok(mu.OutputTokens),
					strconv.Itoa(mu.LargeCacheMisses), fmtCost(mu.CostUSD),
				)
				for _, sa := range bd.Subagents {
					su := sa.Usage
					st.addRow(
						tailRunes(sa.ID, 28), sa.Kind, strconv.Itoa(sa.MsgCount),
						fmtTok(su.InputTokens), fmtTok(su.FreshInputTokens),
						fmtPct(su.CacheHitRate), fmtTok(su.OutputTokens),
						strconv.Itoa(su.LargeCacheMisses), fmtCost(su.CostUSD),
					)
				}
				st.render(a, a.Stdout)
			}

			if len(bd.CacheMissEvents) > 0 {
				mt := newTable(fmt.Sprintf("large cache miss events (%d)", len(bd.CacheMissEvents)),
					colSpec{header: "msg_id", right: true},
					colSpec{header: "ts"},
					colSpec{header: "reason"},
					colSpec{header: "scope"},
					colSpec{header: "input", right: true},
					colSpec{header: "fresh", right: true},
					colSpec{header: "cache%", right: true},
					colSpec{header: "prev_cache", right: true},
				)
				maxEv := len(bd.CacheMissEvents)
				if maxEv > 20 {
					maxEv = 20
				}
				for _, ev := range bd.CacheMissEvents[:maxEv] {
					scope := ev.SubagentID
					if scope == "" {
						if ev.Subagent {
							scope = "subagent"
						} else {
							scope = "main"
						}
					}
					mt.addRow(
						strconv.FormatInt(ev.MsgID, 10),
						a.styleDim(fmtISOPrefix(ev.TS)),
						ev.Reason,
						scope,
						fmtTok(ev.InputTokens),
						fmtTok(ev.FreshInputTokens),
						fmtPctFloat(ev.CacheHitRate),
						fmtTok(ev.PrevCacheReadTokens),
					)
				}
				mt.render(a, a.Stdout)
			}
			return nil
		},
	}

	f := cmd.Flags()
	f.IntVar(&threshold, "threshold", 0, "override large cache miss fresh-token threshold")
	f.StringVar(&storage, "storage", "", "require matching storage: all | live | archived")
	f.BoolVar(&asJSON, "json", false, "machine-readable JSON output")
	return cmd
}
