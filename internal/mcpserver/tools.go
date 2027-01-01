package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/windviki/sessiondex/internal/daemon"
	"github.com/windviki/sessiondex/internal/exporter"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/reader"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/search"
	"github.com/windviki/sessiondex/internal/service"
)

var (
	validRoles         = map[string]bool{"user": true, "assistant": true}
	validStorage       = map[string]bool{"all": true, "live": true, "archived": true, "archive": true}
	validSearchOrders  = map[string]bool{"bm25": true, "ts": true}
	validSessionOrders = map[string]bool{"bm25": true, "ts": true, "tokens": true, "misses": true, "cost": true}
	validFormats       = map[string]bool{
		"auto": true, "markdown": true, "md": true, "text": true, "txt": true,
		"json": true, "jsonl": true, "html": true, "outline": true,
		"dialogue": true, "compact": true, "standard": true, "full": true, "tools_only": true,
	}
)

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}

func errorToolResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: msg}},
		IsError: true,
	}
}

func jsonErrorString(err error) string {
	b, _ := marshalNoEscape(map[string]string{"error": err.Error()})
	return string(b)
}

func parseArgs(req *mcp.CallToolRequest, dst any) error {
	if req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return nil
	}
	raw := strings.TrimSpace(string(req.Params.Arguments))
	if raw == "" || raw == "null" {
		return nil
	}
	return json.Unmarshal(req.Params.Arguments, dst)
}

func splitCSV(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(v, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func validateEnum(name, val string, allowed map[string]bool) error {
	if val == "" {
		return nil
	}
	if !allowed[val] {
		keys := make([]string, 0, len(allowed))
		for k := range allowed {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return fmt.Errorf("invalid %s %q; expected one of: %s", name, val, strings.Join(keys, ", "))
	}
	return nil
}

func (s *Server) openIndex() (*index.Index, error) {
	return index.Open(s.cfg.IndexPath, index.WithCacheMissThreshold(s.cfg.CacheMissThreshold))
}

func (s *Server) maybeAddServiceHint(idx *index.Index, out map[string]any, total int) {
	if total != 0 {
		return
	}
	if daemon.ReadServerState(s.cfg) != nil {
		return
	}
	st, err := idx.Stats()
	if err == nil && st != nil && st.Sessions == 0 {
		out["service_running"] = false
		out["service_hint"] = "Local sessiondex background service is not running (e.g. service.autostart=false " +
			"or not started yet) and the index has no sessions. Call ensure_service() " +
			"(or run `sessiondex service ensure`) and refresh_index() first."
	}
}

func (s *Server) registerTools() {
	s.registerSearchSessionsTool()
	s.registerListSessionsTool()
	s.registerReadSessionTool()
	s.registerListAgentsTool()
	s.registerListToolsTool()
	s.registerListModelsTool()
	s.registerRefreshIndexTool()
	s.registerEnsureServiceTool()
}

// -- 1. search_sessions -------------------------------------------------------

type searchSessionsArgs struct {
	Q               string `json:"q"`
	Agent           string `json:"agent"`
	Role            string `json:"role"`
	DateFrom        string `json:"date_from"`
	DateTo          string `json:"date_to"`
	Tool            string `json:"tool"`
	Model           string `json:"model"`
	Fields          string `json:"fields"`
	Cwd             string `json:"cwd"`
	SessionID       string `json:"session_id"`
	Subagent        *bool  `json:"subagent"`
	Storage         string `json:"storage"`
	Order           string `json:"order"`
	Prefer          string `json:"prefer"`
	Limit           *int   `json:"limit"`
	Offset          int    `json:"offset"`
	Verbose         bool   `json:"verbose"`
	Strict          bool   `json:"strict"`
	IncludeInjected bool   `json:"include_injected"`
}

func (s *Server) registerSearchSessionsTool() {
	s.mcpServer.AddTool(&mcp.Tool{
		Name: "search_sessions",
		Description: "Find messages by keyword across local AI-agent session histories, then read_session to continue.\n\n" +
			"q: keywords (CJK supported). All terms must match, but a zero-hit query is retried loose and tagged `relaxed` unless strict=true; " +
			"a true zero reports per-term `term_hits`.\n" +
			"agent: comma-separated names (claude, zcode, kimi, dsh, qoder, opencode, antigravity, copilot). Omit = all.\n" +
			"role: \"user\" or \"assistant\" (filters). prefer: rank that role first without filtering.\n" +
			"date_from/date_to: \"today\", \"yesterday\", \"-2h\", \"-7d\", \"YYYY-MM-DD\" or ISO datetime.\n" +
			"tool: comma-separated tool names. model: ids or globs. fields: text, reasoning, tools, outputs.\n" +
			"cwd: working directory glob/prefix. session_id: restrict to one session. subagent: true/false.\n" +
			"storage: \"all\" (default), \"live\", or \"archived\". order: \"bm25\" or \"ts\".\n" +
			"verbose=true returns full web-UI rows; include_injected=true includes harness-injected user rows.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"q":                map[string]any{"type": "string"},
				"agent":            map[string]any{"type": "string"},
				"role":             map[string]any{"type": "string", "enum": []string{"user", "assistant"}},
				"date_from":        map[string]any{"type": "string"},
				"date_to":          map[string]any{"type": "string"},
				"tool":             map[string]any{"type": "string"},
				"model":            map[string]any{"type": "string"},
				"fields":           map[string]any{"type": "string"},
				"cwd":              map[string]any{"type": "string"},
				"session_id":       map[string]any{"type": "string"},
				"subagent":         map[string]any{"type": "boolean"},
				"storage":          map[string]any{"type": "string", "enum": []string{"all", "live", "archived", "archive"}},
				"order":            map[string]any{"type": "string", "enum": []string{"bm25", "ts"}},
				"prefer":           map[string]any{"type": "string", "enum": []string{"user", "assistant"}},
				"limit":            map[string]any{"type": "integer", "default": 20},
				"offset":           map[string]any{"type": "integer", "default": 0},
				"verbose":          map[string]any{"type": "boolean", "default": false},
				"strict":           map[string]any{"type": "boolean", "default": false},
				"include_injected": map[string]any{"type": "boolean", "default": false},
			},
		},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args searchSessionsArgs
		if err := parseArgs(req, &args); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if err := validateEnum("role", args.Role, validRoles); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if err := validateEnum("prefer", args.Prefer, validRoles); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if err := validateEnum("storage", args.Storage, validStorage); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if err := validateEnum("order", args.Order, validSearchOrders); err != nil {
			return errorToolResult(err.Error()), nil
		}

		tsFrom, tsTo, err := search.ParseSinceUntil(args.DateFrom, args.DateTo)
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		limit := 20
		if args.Limit != nil {
			limit = *args.Limit
		}
		limit = max(1, min(limit, 100))
		offset := max(0, args.Offset)
		order := args.Order
		if order == "" {
			order = "bm25"
		}
		var roles []string
		if args.Role != "" {
			roles = []string{args.Role}
		}

		idx, err := s.openIndex()
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		defer idx.Close()

		res, err := search.SearchMessages(idx, search.SearchOptions{
			Query:           args.Q,
			Agents:          splitCSV(args.Agent),
			Roles:           roles,
			TSFrom:          tsFrom,
			TSTo:            tsTo,
			Tools:           splitCSV(args.Tool),
			Models:          splitCSV(args.Model),
			Fields:          splitCSV(args.Fields),
			Cwd:             args.Cwd,
			SessionID:       args.SessionID,
			Subagent:        args.Subagent,
			Order:           order,
			Prefer:          splitCSV(args.Prefer),
			Limit:           limit,
			Offset:          offset,
			Compact:         !args.Verbose,
			Fallback:        !args.Strict,
			ExcludeInjected: !args.IncludeInjected,
			Storage:         args.Storage,
			ContextText:     reader.ContextTextFunc(s.cfg),
		})
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}

		raw, err := json.Marshal(res)
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		effTotal := res.Total
		if res.StrictTotal != nil {
			effTotal = *res.StrictTotal
		}
		out["index"] = search.IndexEnvelope(idx, tsFrom, &effTotal)
		s.maybeAddServiceHint(idx, out, res.Total)
		return textResult(FormatJSON(out)), nil
	})
}

// -- 2. list_sessions ---------------------------------------------------------

type listSessionsArgs struct {
	Q               string `json:"q"`
	Agent           string `json:"agent"`
	Role            string `json:"role"`
	DateFrom        string `json:"date_from"`
	DateTo          string `json:"date_to"`
	Tool            string `json:"tool"`
	Cwd             string `json:"cwd"`
	Model           string `json:"model"`
	Fields          string `json:"fields"`
	Subagent        *bool  `json:"subagent"`
	Storage         string `json:"storage"`
	Order           string `json:"order"`
	Prefer          string `json:"prefer"`
	Limit           *int   `json:"limit"`
	Offset          int    `json:"offset"`
	Verbose         bool   `json:"verbose"`
	Strict          bool   `json:"strict"`
	IncludeInjected bool   `json:"include_injected"`
}

func (s *Server) registerListSessionsTool() {
	s.mcpServer.AddTool(&mcp.Tool{
		Name: "list_sessions",
		Description: "List sessions (one row per conversation) matching filters; q matches any message full-text.\n\n" +
			"Filters combine freely: agent, role, tool, model, fields, cwd, date_from/date_to, subagent, " +
			"storage (\"all\" | \"live\" | \"archived\"), prefer.\n" +
			"order: \"bm25\" (default with q) | \"ts\" | \"tokens\" | \"misses\" | \"cost\".\n" +
			"verbose=true adds full token/cache/cost telemetry; strict=true disables relaxed retry; " +
			"include_injected=true includes harness-injected user rows.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"q":                map[string]any{"type": "string"},
				"agent":            map[string]any{"type": "string"},
				"role":             map[string]any{"type": "string", "enum": []string{"user", "assistant"}},
				"date_from":        map[string]any{"type": "string"},
				"date_to":          map[string]any{"type": "string"},
				"tool":             map[string]any{"type": "string"},
				"cwd":              map[string]any{"type": "string"},
				"model":            map[string]any{"type": "string"},
				"fields":           map[string]any{"type": "string"},
				"subagent":         map[string]any{"type": "boolean"},
				"storage":          map[string]any{"type": "string", "enum": []string{"all", "live", "archived", "archive"}},
				"order":            map[string]any{"type": "string", "enum": []string{"bm25", "ts", "tokens", "misses", "cost"}},
				"prefer":           map[string]any{"type": "string", "enum": []string{"user", "assistant"}},
				"limit":            map[string]any{"type": "integer", "default": 20},
				"offset":           map[string]any{"type": "integer", "default": 0},
				"verbose":          map[string]any{"type": "boolean", "default": false},
				"strict":           map[string]any{"type": "boolean", "default": false},
				"include_injected": map[string]any{"type": "boolean", "default": false},
			},
		},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args listSessionsArgs
		if err := parseArgs(req, &args); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if err := validateEnum("role", args.Role, validRoles); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if err := validateEnum("prefer", args.Prefer, validRoles); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if err := validateEnum("storage", args.Storage, validStorage); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if err := validateEnum("order", args.Order, validSessionOrders); err != nil {
			return errorToolResult(err.Error()), nil
		}

		tsFrom, tsTo, err := search.ParseSinceUntil(args.DateFrom, args.DateTo)
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		limit := 20
		if args.Limit != nil {
			limit = *args.Limit
		}
		limit = max(1, min(limit, 100))
		offset := max(0, args.Offset)
		var roles []string
		if args.Role != "" {
			roles = []string{args.Role}
		}

		idx, err := s.openIndex()
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		defer idx.Close()

		res, err := search.SearchSessions(idx, search.SearchOptions{
			Query:           args.Q,
			Agents:          splitCSV(args.Agent),
			Roles:           roles,
			TSFrom:          tsFrom,
			TSTo:            tsTo,
			Tools:           splitCSV(args.Tool),
			Cwd:             args.Cwd,
			Subagent:        args.Subagent,
			Models:          splitCSV(args.Model),
			Fields:          splitCSV(args.Fields),
			Order:           args.Order,
			Prefer:          splitCSV(args.Prefer),
			Limit:           limit,
			Offset:          offset,
			Compact:         !args.Verbose,
			Fallback:        !args.Strict,
			ExcludeInjected: !args.IncludeInjected,
			Storage:         args.Storage,
			ContextText:     reader.ContextTextFunc(s.cfg),
		})
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}

		raw, err := json.Marshal(res)
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		effTotal := res.Total
		if res.StrictTotal != nil {
			effTotal = *res.StrictTotal
		}
		out["index"] = search.IndexEnvelope(idx, tsFrom, &effTotal)
		s.maybeAddServiceHint(idx, out, res.Total)
		return textResult(FormatJSON(out)), nil
	})
}

// -- 3. read_session ----------------------------------------------------------

type readSessionArgs struct {
	SessionID          string `json:"session_id"`
	Agent              string `json:"agent"`
	Format             string `json:"format"`
	Parts              string `json:"parts"`
	OutputPath         string `json:"output_path"`
	Role               string `json:"role"`
	Subagent           *bool  `json:"subagent"`
	Tool               string `json:"tool"`
	Grep               string `json:"grep"`
	DateFrom           string `json:"date_from"`
	DateTo             string `json:"date_to"`
	AroundMessageID    *int64 `json:"around_message_id"`
	Context            *int   `json:"context"`
	Start              *int   `json:"start"`
	End                *int   `json:"end"`
	Tail               *int   `json:"tail"`
	Offset             int    `json:"offset"`
	Limit              *int   `json:"limit"`
	MaxTextChars       int    `json:"max_text_chars"`
	MaxThinkingChars   int    `json:"max_thinking_chars"`
	MaxToolOutputChars int    `json:"max_tool_output_chars"`
	StripReminders     *bool  `json:"strip_reminders"`
	IncludeUsage       *bool  `json:"include_usage"`
	MaxInlineChars     *int   `json:"max_inline_chars"`
}

func (s *Server) registerReadSessionTool() {
	s.mcpServer.AddTool(&mcp.Tool{
		Name: "read_session",
		Description: "Read a session - whole, sliced, or written to disk (replaces get_session_messages and export_session).\n\n" +
			"session_id: full id or unambiguous prefix/suffix. agent: omit to resolve by id.\n" +
			"format=\"outline\" first for a long session, then read turns with start=/end=, around_message_id= + context=, tail=, grep=, role=, tool=.\n" +
			"format: auto, markdown/md, text/txt, json, jsonl, html, outline, or preset shorthand (dialogue, compact, standard, full, tools_only).\n" +
			"parts: dialogue, compact (default), standard, full, tools_only, or comma list with +/- modifiers.\n" +
			"output_path: write render to disk and return compact JSON manifest. strip_reminders defaults true; include_usage defaults false.\n" +
			"An unknown session_id triggers one automatic rescan before returning not-found diagnostics.",
		InputSchema: map[string]any{
			"type":     "object",
			"required": []string{"session_id"},
			"properties": map[string]any{
				"session_id":            map[string]any{"type": "string"},
				"agent":                 map[string]any{"type": "string"},
				"format":                map[string]any{"type": "string", "default": "auto", "enum": []string{"auto", "markdown", "md", "text", "txt", "json", "jsonl", "html", "outline", "dialogue", "compact", "standard", "full", "tools_only"}},
				"parts":                 map[string]any{"type": "string"},
				"output_path":           map[string]any{"type": "string"},
				"role":                  map[string]any{"type": "string", "enum": []string{"user", "assistant"}},
				"subagent":              map[string]any{"type": "boolean"},
				"tool":                  map[string]any{"type": "string"},
				"grep":                  map[string]any{"type": "string"},
				"date_from":             map[string]any{"type": "string"},
				"date_to":               map[string]any{"type": "string"},
				"around_message_id":     map[string]any{"type": "integer"},
				"context":               map[string]any{"type": "integer", "default": 3},
				"start":                 map[string]any{"type": "integer"},
				"end":                   map[string]any{"type": "integer"},
				"tail":                  map[string]any{"type": "integer"},
				"offset":                map[string]any{"type": "integer", "default": 0},
				"limit":                 map[string]any{"type": "integer"},
				"max_text_chars":        map[string]any{"type": "integer"},
				"max_thinking_chars":    map[string]any{"type": "integer"},
				"max_tool_output_chars": map[string]any{"type": "integer"},
				"strip_reminders":       map[string]any{"type": "boolean", "default": true},
				"include_usage":         map[string]any{"type": "boolean", "default": false},
				"max_inline_chars":      map[string]any{"type": "integer", "default": 120000},
			},
		},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args readSessionArgs
		if err := parseArgs(req, &args); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if args.Format == "" {
			args.Format = "auto"
		}
		if err := validateEnum("format", args.Format, validFormats); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if err := validateEnum("role", args.Role, validRoles); err != nil {
			return errorToolResult(err.Error()), nil
		}

		tsFrom, tsTo, err := search.ParseSinceUntil(args.DateFrom, args.DateTo)
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		ctxVal := 3
		if args.Context != nil {
			ctxVal = *args.Context
		}
		effCtx := 0
		if args.AroundMessageID != nil || strings.TrimSpace(args.Grep) != "" {
			effCtx = max(0, min(ctxVal, 50))
		}
		stripReminders := true
		if args.StripReminders != nil {
			stripReminders = *args.StripReminders
		}
		includeUsage := false
		if args.IncludeUsage != nil {
			includeUsage = *args.IncludeUsage
		}
		maxInline := 120000
		if args.MaxInlineChars != nil {
			maxInline = *args.MaxInlineChars
		}
		var tailPtr *int
		if args.Tail != nil {
			v := max(1, *args.Tail)
			tailPtr = &v
		}
		var limitPtr *int
		if args.Limit != nil {
			v := max(1, *args.Limit)
			limitPtr = &v
		}

		idx, err := s.openIndex()
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		defer idx.Close()

		row, scanned, err := scanner.ResolveOrRefresh(idx, s.cfg, args.Agent, args.SessionID)
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		if row == nil {
			payload := search.NotFoundPayload(idx, args.Agent, args.SessionID, scanned, reader.RelocatedCheckFunc(s.cfg))
			return textResult(FormatJSON(payload)), nil
		}

		thresh := s.cfg.CacheMissThreshold
		expRes, err := reader.ExportSession(idx, s.cfg, row.Agent, row.SessionID, exporter.Options{
			Format:             args.Format,
			Parts:              args.Parts,
			OutputPath:         args.OutputPath,
			Role:               args.Role,
			Subagent:           args.Subagent,
			Tools:              splitCSV(args.Tool),
			Grep:               args.Grep,
			TSFrom:             tsFrom,
			TSTo:               tsTo,
			AroundMessageID:    args.AroundMessageID,
			Context:            effCtx,
			Start:              args.Start,
			End:                args.End,
			Tail:               tailPtr,
			Offset:             max(0, args.Offset),
			Limit:              limitPtr,
			MaxText:            args.MaxTextChars,
			MaxThinking:        args.MaxThinkingChars,
			MaxToolOutput:      args.MaxToolOutputChars,
			StripReminders:     stripReminders,
			IncludeUsage:       &includeUsage,
			CacheMissThreshold: &thresh,
		})
		if err != nil {
			var offErr *model.ArchiveOfflineError
			if errors.As(err, &offErr) {
				mountID := offErr.MountID
				label := offErr.Label
				rootPath := offErr.RootPath
				if mountID != "" && (rootPath == "" || label == "" || label == mountID) {
					if mrow, merr := idx.GetArchiveMount(mountID); merr == nil && mrow != nil {
						if rootPath == "" && mrow.RootPath != "" {
							rootPath = mrow.RootPath
						}
						if (label == "" || label == mountID) && mrow.Label != "" {
							label = mrow.Label
						}
					}
				}
				mountDesc := label
				if mountDesc == "" {
					mountDesc = mountID
				}
				if mountDesc == "" {
					mountDesc = "unknown"
				}
				loc := ""
				if rootPath != "" {
					loc = " at " + rootPath
				}
				effMID := mountID
				if effMID == "" {
					effMID = "unknown"
				}
				effLabel := label
				if effLabel == "" {
					effLabel = mountID
				}
				return textResult(FormatJSON(map[string]any{
					"error":     "archive_offline",
					"message":   offErr.Error(),
					"mount_id":  mountID,
					"label":     effLabel,
					"root_path": rootPath,
					"relpath":   offErr.Relpath,
					"hint": fmt.Sprintf(
						"Archive mount '%s' (mount_id=%s)%s is offline. Reconnect/mount the archive volume and retry read_session.",
						mountDesc, effMID, loc,
					),
				})), nil
			}
			var relErr *model.ArchiveRelocatedError
			if errors.As(err, &relErr) {
				msg := relErr.Error()
				return textResult(FormatJSON(map[string]any{
					"error":      "session_relocated",
					"message":    msg,
					"agent":      relErr.Agent,
					"session_id": relErr.SessionID,
					"dest_label": relErr.DestLabel,
					"mount_id":   relErr.MountID,
					"moved_at":   relErr.MovedAt,
					"relocated": map[string]any{
						"agent":      relErr.Agent,
						"session_id": relErr.SessionID,
						"dest_label": relErr.DestLabel,
						"mount_id":   relErr.MountID,
						"moved_at":   relErr.MovedAt,
						"message":    msg,
					},
					"hint": msg,
				})), nil
			}
			return textResult(jsonErrorString(err)), nil
		}
		if expRes == nil {
			ag := args.Agent
			if ag == "" {
				ag = "auto"
			}
			return textResult(jsonErrorString(fmt.Errorf("session not found: %s/%s", ag, args.SessionID))), nil
		}

		if strings.TrimSpace(args.OutputPath) != "" {
			partsOut := expRes.Parts
			if partsOut == nil {
				partsOut = []string{}
			}
			manifest := map[string]any{
				"agent":      expRes.Agent,
				"session_id": expRes.SessionID,
				"title":      expRes.Title,
				"format":     string(expRes.Format),
				"mime_type":  expRes.MIMEType,
				"parts":      partsOut,
				"total":      expRes.Total,
				"matched":    expRes.Matched,
				"returned":   expRes.Returned,
				"offset":     expRes.Offset,
				"path":       expRes.Path,
				"bytes":      expRes.Bytes,
				"lines":      expRes.Lines,
			}
			if expRes.Format == exporter.FormatOutline {
				manifest["turns"] = expRes.Turns
			}
			b, _ := marshalNoEscape(manifest)
			return textResult(string(b)), nil
		}

		content := expRes.Content
		// Match Python exporter JSON shape when include_usage=false: keep explicit "stats": null on session.
		if expRes.Format == exporter.FormatJSON && !includeUsage && content != "" {
			var doc map[string]any
			if err := json.Unmarshal([]byte(content), &doc); err == nil {
				if sessObj, ok := doc["session"].(map[string]any); ok {
					if _, hasStats := sessObj["stats"]; !hasStats {
						sessObj["stats"] = nil
						if nb, merr := marshalIndentNoEscape(doc, "  "); merr == nil {
							content = string(nb) + "\n"
						}
					}
				}
			}
		}
		capChars := 0
		if maxInline > 0 {
			capChars = max(1000, maxInline)
		}
		if capChars > 0 {
			trimmed, cut := exporter.TruncateInline(content, expRes.Format, capChars)
			if cut != nil {
				var kind, how string
				switch {
				case cut.Boundary:
					if expRes.Format == exporter.FormatOutline {
						kind = "at a turn boundary"
					} else {
						kind = "at a message boundary"
					}
					if cut.NextStart != nil {
						drop := " (same filters)"
						if args.Offset > 0 || args.Tail != nil {
							drop = " (drop offset/tail)"
						}
						how = fmt.Sprintf("Continue with start=%d%s", *cut.NextStart, drop)
					} else {
						how = "Narrow the slice (start/end, tail, around_message_id) or max_*_chars"
					}
				case cut.OversizedIndex != nil:
					oi := *cut.OversizedIndex
					kind = fmt.Sprintf("mid-message (#%d alone exceeds cap)", oi)
					skipBit := ""
					if cut.NextStart != nil {
						skipBit = fmt.Sprintf(", or continue past it with start=%d", *cut.NextStart)
					}
					how = fmt.Sprintf("Pass max_tool_output_chars/max_text_chars or output_path='/tmp/session.md' to read #%d cleanly%s", oi, skipBit)
				default:
					kind = "(hard cut)"
					how = "Narrow the slice (start/end, tail, around_message_id), switch to format='markdown'/'text'/'jsonl', or set max_*_chars"
				}
				content = trimmed + fmt.Sprintf(
					"\n\n[sessiondex: inline output truncated %s - %d of %d chars shown (cap %d). %s, or pass output_path='/tmp/session.md' to write the full export to disk.]\n",
					kind, cut.ShownChars, cut.TotalChars, cut.Cap, how,
				)
			}
		}

		return textResult(content), nil
	})
}

// -- 4. list_agents -----------------------------------------------------------

type listAgentsArgs struct {
	Storage string `json:"storage"`
}

func (s *Server) registerListAgentsTool() {
	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "list_agents",
		Description: "List agents present in the index with session/message counts.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"storage": map[string]any{"type": "string", "enum": []string{"all", "live", "archived", "archive"}},
			},
		},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args listAgentsArgs
		if err := parseArgs(req, &args); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if err := validateEnum("storage", args.Storage, validStorage); err != nil {
			return errorToolResult(err.Error()), nil
		}
		idx, err := s.openIndex()
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		defer idx.Close()
		rows, err := search.ListAgents(idx, args.Storage)
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		if rows == nil {
			rows = []index.AgentStats{}
		}
		return textResult(FormatJSON(rows)), nil
	})
}

// -- 5. list_tools ------------------------------------------------------------

type listToolsArgs struct {
	Agent   string `json:"agent"`
	Storage string `json:"storage"`
}

func (s *Server) registerListToolsTool() {
	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "list_tools",
		Description: "List tool names (Bash/Read/Edit/...) appearing in the index.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent":   map[string]any{"type": "string"},
				"storage": map[string]any{"type": "string", "enum": []string{"all", "live", "archived", "archive"}},
			},
		},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args listToolsArgs
		if err := parseArgs(req, &args); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if err := validateEnum("storage", args.Storage, validStorage); err != nil {
			return errorToolResult(err.Error()), nil
		}
		idx, err := s.openIndex()
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		defer idx.Close()
		rows, err := search.ListTools(idx, args.Agent, args.Storage)
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		if rows == nil {
			rows = []index.ToolCount{}
		}
		return textResult(FormatJSON(rows)), nil
	})
}

// -- 6. list_models -----------------------------------------------------------

type listModelsArgs struct {
	Agent    string `json:"agent"`
	Cwd      string `json:"cwd"`
	DateFrom string `json:"date_from"`
	DateTo   string `json:"date_to"`
	Storage  string `json:"storage"`
}

func (s *Server) registerListModelsTool() {
	s.mcpServer.AddTool(&mcp.Tool{
		Name:        "list_models",
		Description: "List distinct models recorded in the index with message/session counts and time span.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent":     map[string]any{"type": "string"},
				"cwd":       map[string]any{"type": "string"},
				"date_from": map[string]any{"type": "string"},
				"date_to":   map[string]any{"type": "string"},
				"storage":   map[string]any{"type": "string", "enum": []string{"all", "live", "archived", "archive"}},
			},
		},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args listModelsArgs
		if err := parseArgs(req, &args); err != nil {
			return errorToolResult(err.Error()), nil
		}
		if err := validateEnum("storage", args.Storage, validStorage); err != nil {
			return errorToolResult(err.Error()), nil
		}
		tsFrom, tsTo, err := search.ParseSinceUntil(args.DateFrom, args.DateTo)
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		idx, err := s.openIndex()
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		defer idx.Close()
		rows, err := search.ListModels(idx, search.ListModelsOptions{
			Agents:  splitCSV(args.Agent),
			Cwd:     args.Cwd,
			TSFrom:  tsFrom,
			TSTo:    tsTo,
			Storage: args.Storage,
		})
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		if rows == nil {
			rows = []index.ModelStat{}
		}
		return textResult(FormatJSON(rows)), nil
	})
}

// -- 7. refresh_index ---------------------------------------------------------

type refreshIndexArgs struct {
	Agent       string `json:"agent"`
	Full        bool   `json:"full"`
	Prune       bool   `json:"prune"`
	ArchiveOnly bool   `json:"archive_only"`
	WaitSeconds *int   `json:"wait_seconds"`
}

func (s *Server) serviceEndpoint() (baseURL string, authHeader string, ok bool) {
	st := daemon.ReadServerState(s.cfg)
	if st == nil {
		return "", "", false
	}
	base := strings.TrimSpace(st.URL)
	if base == "" {
		host := st.Host
		if host == "" {
			host = s.cfg.Host
		}
		port := st.Port
		if port == 0 {
			port = s.cfg.Port
		}
		base = daemon.ServerURL(host, port)
	}
	auth := ""
	if s.cfg.Token != "" {
		auth = "Bearer " + s.cfg.Token
	}
	return strings.TrimRight(base, "/"), auth, true
}

func (s *Server) refreshViaService(ctx context.Context, only []string, prune bool, waitSeconds int) map[string]any {
	base, auth, ok := s.serviceEndpoint()
	if !ok {
		return nil
	}

	getHealth := func() (map[string]any, bool) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/health", nil)
		if err != nil {
			return nil, false
		}
		resp, err := s.opts.httpClient.Do(req)
		if err != nil {
			return nil, false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, false
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, false
		}
		var m map[string]any
		if json.Unmarshal(body, &m) != nil {
			return nil, false
		}
		return m, true
	}

	health, ok := getHealth()
	if !ok {
		return nil
	}
	before := jsonInt64(health["last_scan"])

	q := url.Values{}
	q.Set("wait", "false")
	if prune {
		q.Set("prune", "true")
	} else {
		q.Set("prune", "false")
	}
	if len(only) > 0 {
		q.Set("agent", strings.Join(only, ","))
	}

	scanReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/scan?"+q.Encode(), nil)
	if err != nil {
		return nil
	}
	if auth != "" {
		scanReq.Header.Set("Authorization", auth)
	}

	var started map[string]any
	resp, err := s.opts.httpClient.Do(scanReq)
	if err != nil {
		// Timeout against older synchronous server: poll /api/health instead of colliding.
		started = map[string]any{"started": true, "already_running": false}
	} else {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusConflict:
			started = map[string]any{"started": false, "already_running": true}
		case resp.StatusCode >= 400:
			return nil
		default:
			if json.Unmarshal(body, &started) != nil || started == nil {
				started = map[string]any{"started": true}
			}
		}
	}

	_, hasStartedKey := started["started"]
	deadline := time.Now().Add(time.Duration(max(0, waitSeconds)) * time.Second)
	var done, stillRunning bool
	scanErr := ""
	curHealth := health
	for {
		h, ok := getHealth()
		if !ok {
			return nil
		}
		curHealth = h
		scanning, _ := h["scanning"].(bool)
		if !scanning {
			if errStr, _ := h["last_scan_error"].(string); errStr != "" {
				done = false
				stillRunning = false
				scanErr = errStr
				break
			}
			if jsonInt64(h["last_scan"]) > before || hasStartedKey {
				done = true
				stillRunning = false
				break
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			done = false
			stillRunning = true
			break
		}
		select {
		case <-ctx.Done():
			done = false
			stillRunning = true
		case <-time.After(400 * time.Millisecond):
		}
		if stillRunning {
			break
		}
	}

	lastMs := jsonInt64(curHealth["last_scan"])
	var agePtr *int64
	if lastMs > 0 {
		a := max(int64(0), (time.Now().UnixMilli()-lastMs)/1000)
		agePtr = &a
	}
	startedFlag := true
	if v, ok := started["started"].(bool); ok {
		startedFlag = v
	}
	alreadyRunning, _ := started["already_running"].(bool)

	out := map[string]any{
		"mode":            "service",
		"started":         startedFlag,
		"already_running": alreadyRunning,
		"done":            done,
		"still_running":   stillRunning,
		"sessions":        curHealth["sessions"],
		"messages":        curHealth["messages"],
		"index": map[string]any{
			"last_scan": search.FormatISO(lastMs),
			"age_s":     agePtr,
		},
	}
	if scanErr != "" {
		out["error"] = scanErr
	}
	if stillRunning {
		out["hint"] = "scan still running; results may be partial - call refresh_index again to wait for it"
	}
	return out
}

func jsonInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	default:
		return 0
	}
}

func (s *Server) registerRefreshIndexTool() {
	s.mcpServer.AddTool(&mcp.Tool{
		Name: "refresh_index",
		Description: "Incrementally rescan agent storage so recent or still-running sessions become searchable.\n\n" +
			"agent='zcode,claude' limits the scope; prune=true also drops deleted sources; " +
			"archive_only=true scans only `.sdx` archive mounts; full=true rebuilds. " +
			"Delegates to the running local background service when available (returning within wait_seconds), " +
			"else runs a bounded local scan.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent":        map[string]any{"type": "string"},
				"full":         map[string]any{"type": "boolean", "default": false},
				"prune":        map[string]any{"type": "boolean", "default": false},
				"archive_only": map[string]any{"type": "boolean", "default": false},
				"wait_seconds": map[string]any{"type": "integer", "default": 10},
			},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args refreshIndexArgs
		if err := parseArgs(req, &args); err != nil {
			return errorToolResult(err.Error()), nil
		}
		waitSec := 10
		if args.WaitSeconds != nil {
			waitSec = *args.WaitSeconds
		}
		only := splitCSV(args.Agent)

		if !args.Full && !args.ArchiveOnly {
			if viaSvc := s.refreshViaService(ctx, only, args.Prune, waitSec); viaSvc != nil {
				return textResult(FormatJSON(viaSvc)), nil
			}
		}

		idx, err := s.openIndex()
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		defer idx.Close()

		stats, err := scanner.Scan(idx, s.cfg, scanner.ScanOptions{
			Ctx:         ctx,
			Full:        args.Full,
			Only:        only,
			Prune:       args.Prune,
			ArchiveOnly: args.ArchiveOnly,
		})
		if err != nil {
			return textResult(jsonErrorString(err)), nil
		}
		out := stats.ToMap()
		out["mode"] = "in-process"
		out["done"] = true
		out["index"] = search.IndexEnvelope(idx, nil, nil)
		return textResult(FormatJSON(out)), nil
	})
}

// -- 8. ensure_service --------------------------------------------------------

type ensureServiceArgs struct {
	Start *bool `json:"start"`
}

func (s *Server) registerEnsureServiceTool() {
	s.mcpServer.AddTool(&mcp.Tool{
		Name: "ensure_service",
		Description: "Check or start the local sessiondex background service (HTTP API + Web UI + periodic auto-scan).\n\n" +
			"Only needed for the Web UI, HTTP API, or background auto-scanning - search and read tools work directly on the index.\n" +
			"- start=true (default): idempotently starts the local service if stopped without re-enabling OS autostart when service.autostart=false.\n" +
			"- start=false: read-only runtime & autostart status check.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"start": map[string]any{"type": "boolean", "default": true},
			},
		},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args ensureServiceArgs
		if err := parseArgs(req, &args); err != nil {
			return errorToolResult(err.Error()), nil
		}
		start := true
		if args.Start != nil {
			start = *args.Start
		}

		var res service.ServiceStatus
		var err error
		if s.opts.ensureServiceFn != nil {
			res, err = s.opts.ensureServiceFn(s.cfg, start)
		} else {
			syncFalse := false
			res, err = service.EnsureServiceMode(s.cfg, start, service.Options{
				SyncIfEnabled: &syncFalse,
			})
		}
		if err != nil {
			b, _ := marshalNoEscape(map[string]any{
				"running": false,
				"started": false,
				"error":   err.Error(),
			})
			return textResult(string(b)), nil
		}
		return textResult(FormatJSON(res)), nil
	})
}
