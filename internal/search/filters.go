package search

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/tokenize"
)

// InjectedUserPrefixes lists standalone harness-injected role="user" prefixes
// (matching src/sessiondex/exporter.py _INJECTED_USER_PREFIXES exactly).
var InjectedUserPrefixes = []string{
	"# Environment\nYou have been invoked in the following environment:",
	"# Environment update\n",
	"You are powered by the model named ",
	"Available agent types for the Agent tool:",
	"The following skills are available for use with the Skill tool:",
	"Codebase and user instructions are shown below.",
	"As you answer the user's questions, you can use the following context:",
	"Today's date is ",
	"The user hasn't heard from you in a while.",
	"The TodoWrite tool hasn't been used recently.",
	"Skill tool loaded instructions for this request.",
	"Current runtime context. This snapshot supersedes ",
	"Time sampled while preparing turn ",
}

const injectedKeyLen = 20

var injectedXMLWrappers = [][2]string{
	{"<system-reminder>", "</system-reminder>"},
	{"<task-notification>", "</task-notification>"},
	{"<local-command-caveat>", "</local-command-caveat>"},
	{"<SYSTEM_MESSAGE>", "</SYSTEM_MESSAGE>"},
	{"The following is a <SYSTEM_MESSAGE> not actually sent by the user.", "</SYSTEM_MESSAGE>"},
}

var winPathRe = regexp.MustCompile(`^(?:[A-Za-z]:/|//)`)

// NormalizeStorage validates and normalizes optional storage filter values
// ("all" | "" -> "", "live" -> "live", "archive" | "archived" -> "archive").
func NormalizeStorage(storage string) (string, error) {
	val := strings.ToLower(strings.TrimSpace(storage))
	switch val {
	case "", "all":
		return "", nil
	case "live":
		return "live", nil
	case "archive", "archived":
		return "archive", nil
	default:
		return "", fmt.Errorf("invalid storage filter: %q; expected one of: all, live, archived", storage)
	}
}

func effectiveHome() string {
	if fake := strings.TrimSpace(os.Getenv("SESSIONDEX_FAKE_HOME")); fake != "" {
		return fake
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

// CWDSQL builds a SQLite GLOB predicate for cwd, expanding leading '~',
// NFC-normalizing non-ASCII paths, stripping bare trailing slashes (common
// from zsh tab-completion), and normalizing Windows slashes/case while keeping
// POSIX paths exact.
func CWDSQL(cwd, col string) (clause string, glob string) {
	cwd = tokenize.NormalizeText(cwd)
	expanded := cwd
	if expanded == "~" || strings.HasPrefix(expanded, "~/") || strings.HasPrefix(expanded, `~\`) {
		if home := effectiveHome(); home != "" {
			expanded = home + expanded[1:]
		}
	}
	norm := strings.ReplaceAll(expanded, `\`, "/")
	hasGlob := strings.ContainsAny(norm, "*?[")
	if !hasGlob {
		// Strip trailing slash unless POSIX root "/" or Windows drive root "C:/".
		for len(norm) > 1 && strings.HasSuffix(norm, "/") {
			if len(norm) == 3 && isASCIIAlpha(norm[0]) && norm[1] == ':' {
				break
			}
			norm = norm[:len(norm)-1]
		}
		glob = norm + "*"
	} else {
		glob = norm
	}
	colNorm := fmt.Sprintf(`replace(%s, '\', '/')`, col)
	if strings.Contains(expanded, `\`) || winPathRe.MatchString(norm) {
		return fmt.Sprintf("lower(%s) GLOB ?", colNorm), strings.ToLower(glob)
	}
	return fmt.Sprintf("%s GLOB ?", colNorm), glob
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func injectedPredicate(alias string) (string, []any) {
	if alias == "" {
		alias = "m"
	}
	txt := fmt.Sprintf("ltrim(%s.text, char(9,10,13,32))", alias)
	var longPfx, shortPfx []string
	for _, p := range InjectedUserPrefixes {
		if len(p) >= injectedKeyLen {
			longPfx = append(longPfx, p[:injectedKeyLen])
		} else {
			shortPfx = append(shortPfx, p)
		}
	}
	firstLine := fmt.Sprintf(
		"CASE WHEN instr(%s,char(10))>0 THEN substr(%s,1,instr(%s,char(10))) ELSE %s END",
		txt, txt, txt, txt,
	)

	var parts []string
	var params []any
	if len(longPfx) > 0 {
		parts = append(parts, fmt.Sprintf("substr(%s,1,%d) IN (%s)", txt, injectedKeyLen, placeholders(len(longPfx))))
		for _, p := range longPfx {
			params = append(params, p)
		}
	}
	for _, p := range shortPfx {
		parts = append(parts, fmt.Sprintf("substr(%s,1,%d) = ?", txt, len(p)))
		params = append(params, p)
	}
	parts = append(parts, fmt.Sprintf("%s LIKE '%% hook additional context:%%'", firstLine))
	parts = append(parts, fmt.Sprintf("(substr(%s,1,10)='[Terminal ' AND %s LIKE '[Terminal %% notification:%%')", txt, firstLine))
	for _, w := range injectedXMLWrappers {
		openTag, closeTag := w[0], w[1]
		afterClose := fmt.Sprintf("substr(%s, instr(%s, ?) + %d)", txt, txt, len(closeTag))
		parts = append(parts, fmt.Sprintf(
			"(substr(%s,1,%d)=? AND (instr(%s, ?)=0 OR trim(%s, char(9,10,13,32))='' OR substr(ltrim(%s, char(9,10,13,32)),1,%d)=?))",
			txt, len(openTag), txt, afterClose, afterClose, len(openTag),
		))
		params = append(params, openTag, closeTag, closeTag, closeTag, openTag)
	}
	clause := fmt.Sprintf("NOT (%s.role='user' AND (%s))", alias, strings.Join(parts, " OR "))
	return clause, params
}

// Filters builds shared SQL WHERE clauses for message-level and session-level search queries.
type Filters struct {
	Agents          []string
	Roles           []string
	TSFrom          *int64
	TSTo            *int64
	Tools           []string
	Cwd             string
	CwdSet          bool
	CwdExact        bool
	SessionID       string
	Subagent        *bool
	Models          []string
	UseToolsIndex   bool
	ExcludeInjected bool
	Storage         string
}

// NewFilters validates and normalizes raw filter parameters.
func NewFilters(
	agents, roles []string,
	tsFrom, tsTo *int64,
	tools []string,
	cwd string,
	cwdExact bool,
	sessionID string,
	subagent *bool,
	models []string,
	useToolsIndex bool,
	excludeInjected bool,
	storage string,
) (Filters, error) {
	normStorage, err := NormalizeStorage(storage)
	if err != nil {
		return Filters{}, err
	}
	var cleanAgents, cleanRoles, cleanTools, cleanModels []string
	for _, a := range agents {
		if v := strings.ToLower(strings.TrimSpace(a)); v != "" {
			cleanAgents = append(cleanAgents, v)
		}
	}
	for _, r := range roles {
		if v := strings.ToLower(strings.TrimSpace(r)); v != "" {
			cleanRoles = append(cleanRoles, v)
		}
	}
	for _, t := range tools {
		if v := strings.TrimSpace(t); v != "" {
			cleanTools = append(cleanTools, v)
		}
	}
	for _, m := range models {
		if v := strings.TrimSpace(m); v != "" {
			cleanModels = append(cleanModels, v)
		}
	}
	trimCwd := strings.TrimSpace(cwd)
	cwdSet := cwdExact || trimCwd != ""
	return Filters{
		Agents:          cleanAgents,
		Roles:           cleanRoles,
		TSFrom:          tsFrom,
		TSTo:            tsTo,
		Tools:           cleanTools,
		Cwd:             trimCwd,
		CwdSet:          cwdSet,
		CwdExact:        cwdExact,
		SessionID:       strings.TrimSpace(sessionID),
		Subagent:        subagent,
		Models:          cleanModels,
		UseToolsIndex:   useToolsIndex,
		ExcludeInjected: excludeInjected,
		Storage:         normStorage,
	}, nil
}

// SQL renders the SQL WHERE predicate and bound parameter list for msgAlias/sessAlias.
func (f Filters) SQL(msgAlias, sessAlias string) (string, []any) {
	if msgAlias == "" {
		msgAlias = "m"
	}
	if sessAlias == "" {
		sessAlias = "s"
	}
	var where []string
	var params []any

	if len(f.Agents) > 0 {
		where = append(where, fmt.Sprintf("%s.agent IN (%s)", msgAlias, placeholders(len(f.Agents))))
		for _, a := range f.Agents {
			params = append(params, a)
		}
	}
	if len(f.Roles) > 0 {
		where = append(where, fmt.Sprintf("%s.role IN (%s)", msgAlias, placeholders(len(f.Roles))))
		for _, r := range f.Roles {
			params = append(params, r)
		}
	}
	if f.ExcludeInjected {
		clause, injParams := injectedPredicate(msgAlias)
		where = append(where, clause)
		params = append(params, injParams...)
	}
	if f.TSFrom != nil {
		where = append(where, fmt.Sprintf("%s.ts_ms >= ?", msgAlias))
		params = append(params, *f.TSFrom)
	}
	if f.TSTo != nil {
		where = append(where, fmt.Sprintf("%s.ts_ms <= ?", msgAlias))
		params = append(params, *f.TSTo)
	}
	if len(f.Tools) > 0 {
		marks := placeholders(len(f.Tools))
		if f.UseToolsIndex {
			where = append(where, fmt.Sprintf(
				"%s.id IN (SELECT mt.message_id FROM message_tools mt WHERE mt.tool_lower IN (%s))",
				msgAlias, marks,
			))
		} else {
			where = append(where, fmt.Sprintf(
				"EXISTS (SELECT 1 FROM json_each(%s.tools) je WHERE lower(json_extract(je.value, '$.name')) IN (%s))",
				msgAlias, marks,
			))
		}
		for _, t := range f.Tools {
			params = append(params, strings.ToLower(t))
		}
	}
	if f.CwdSet {
		if f.CwdExact {
			where = append(where, fmt.Sprintf("%s.cwd = ?", sessAlias))
			params = append(params, tokenize.NormalizeText(f.Cwd))
		} else if f.Cwd != "" {
			clause, glob := CWDSQL(f.Cwd, sessAlias+".cwd")
			where = append(where, clause)
			params = append(params, glob)
		}
	}
	if f.SessionID != "" {
		where = append(where, fmt.Sprintf("%s.session_id = ?", sessAlias))
		params = append(params, f.SessionID)
	}
	if f.Subagent != nil {
		v := 0
		if *f.Subagent {
			v = 1
		}
		where = append(where, fmt.Sprintf("%s.subagent = ?", msgAlias))
		params = append(params, v)
	}
	if f.Storage != "" {
		where = append(where, fmt.Sprintf("%s.storage = ?", sessAlias))
		params = append(params, f.Storage)
	}
	if len(f.Models) > 0 {
		clauses := make([]string, 0, len(f.Models))
		for _, pat := range f.Models {
			low := strings.ToLower(pat)
			if strings.ContainsAny(pat, "*?[") {
				clauses = append(clauses, fmt.Sprintf("lower(%s.model) GLOB ?", msgAlias))
			} else {
				clauses = append(clauses, fmt.Sprintf("lower(%s.model) = ?", msgAlias))
			}
			params = append(params, low)
		}
		where = append(where, "("+strings.Join(clauses, " OR ")+")")
	}

	if len(where) == 0 {
		return "1=1", params
	}
	return strings.Join(where, " AND "), params
}

// IndexEnvelopeInfo summarizes index freshness and actionable hints for agent callers.
type IndexEnvelopeInfo struct {
	LastScan *string `json:"last_scan"`
	AgeS     *int64  `json:"age_s"`
	Hint     string  `json:"hint,omitempty"`
}

// IndexEnvelope computes index freshness metadata matching Python search.index_envelope().
func IndexEnvelope(idx *index.Index, tsFrom *int64, total *int) IndexEnvelopeInfo {
	lastScan, _ := idx.LastScanTS()
	var env IndexEnvelopeInfo
	var ageVal int64
	if lastScan > 0 {
		env.LastScan = FormatISO(lastScan)
		ageVal = (time.Now().UnixMilli() - lastScan) / 1000
		if ageVal < 0 {
			ageVal = 0
		}
		env.AgeS = &ageVal
	}
	var hints []string
	if lastScan == 0 && total != nil && *total == 0 {
		hints = append(hints, "the index has never been scanned; call refresh_index (or run `sessiondex scan`) and retry")
	}
	if lastScan > 0 && tsFrom != nil && *tsFrom > lastScan && env.LastScan != nil {
		hints = append(hints, fmt.Sprintf(
			"date_from is after the index's last scan (%s), so nothing that new is indexed yet; call refresh_index (or `sessiondex scan`) and retry",
			*env.LastScan,
		))
	}
	if total != nil && *total == 0 && env.AgeS != nil && *env.AgeS > 900 {
		hints = append(hints, fmt.Sprintf(
			"the index is %d min old; if the target session is recent or still running, call refresh_index (or `sessiondex scan`) and retry",
			*env.AgeS/60,
		))
	}
	if len(hints) > 0 {
		env.Hint = strings.Join(hints, "; ")
	}
	return env
}

// RelocatedCheckFn optionally checks off-host archive ledger stubs without importing internal/reader.
type RelocatedCheckFn func(agent, sessionID string) map[string]any

var sessionPrefixStripRe = regexp.MustCompile(`^(?:sess_|session[-_])`)

// NotFoundPayload builds an actionable session-not-found response matching Python
// search.not_found_payload().
func NotFoundPayload(idx *index.Index, agent, sessionID string, scanned []string, checkRelocated RelocatedCheckFn) map[string]any {
	sid := strings.TrimSpace(sessionID)
	ag := strings.ToLower(strings.TrimSpace(agent))
	refAgent := ag
	if refAgent == "" {
		refAgent = "auto"
	}
	out := map[string]any{
		"error": fmt.Sprintf("session not found: %s/%s", refAgent, sid),
		"index": IndexEnvelope(idx, nil, nil),
	}
	if checkRelocated != nil && sid != "" {
		if rel := checkRelocated(ag, sid); rel != nil {
			out["relocated"] = rel
			if msg, ok := rel["message"].(string); ok {
				out["hint"] = msg
			}
			return out
		}
	}

	unknownAgent := ag != "" && ag != "auto" && ag != "*" && !model.IsValidAgent(ag)
	var suggestions []string
	if sid != "" && ag != "" && ag != "auto" && ag != "*" {
		other, err := idx.ResolveSession("", sid)
		if err != nil {
			suggestions = append(suggestions, fmt.Sprintf("%v (omit agent or pass a longer prefix)", err))
		} else if other != nil {
			suggestions = append(suggestions, fmt.Sprintf("%s/%s (exists under another agent: omit agent)", other.Agent, other.SessionID))
		}
	}

	frag := strings.TrimRight(sessionPrefixStripRe.ReplaceAllString(sid, ""), ".…")
	if len(frag) >= 6 {
		esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(frag)
		rows, err := idx.ReadConn().Query(
			`SELECT agent, session_id FROM sessions WHERE session_id LIKE ? ESCAPE '\' ORDER BY last_ts DESC LIMIT 3`,
			"%"+esc+"%",
		)
		if err == nil {
			for rows.Next() {
				var ra, rs string
				if rows.Scan(&ra, &rs) == nil {
					dup := false
					for _, s := range suggestions {
						if strings.Contains(s, rs) {
							dup = true
							break
						}
					}
					if !dup {
						suggestions = append(suggestions, ra+"/"+rs)
					}
				}
			}
			_ = rows.Close()
		}
	}
	if len(suggestions) > 0 {
		if len(suggestions) > 4 {
			suggestions = suggestions[:4]
		}
		out["suggestions"] = suggestions
	}

	switch {
	case sid == "":
		out["hint"] = "session_id is empty; pass a full id or unambiguous prefix."
	case unknownAgent:
		aliasNote := ""
		if ag == "agy" {
			aliasNote = " (use 'antigravity' for agy)"
		}
		out["hint"] = fmt.Sprintf(
			"unknown agent %q%s; valid agents: %s (or omit agent to resolve by id).",
			ag, aliasNote, strings.Join(model.Agents, ", "),
		)
	case len(scanned) > 0:
		out["rescanned"] = scanned
		out["hint"] = "One incremental rescan of the index was run and still found nothing: the id is incomplete or wrong, or the session belongs to an agent that is not configured."
	default:
		out["hint"] = "No rescan was possible (the index was locked by another scan). Call refresh_index (or run `sessiondex scan`) and retry if this is a recent or still-running session."
	}
	return out
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}
