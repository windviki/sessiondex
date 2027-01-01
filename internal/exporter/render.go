package exporter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"sort"
	"strings"
	"unicode/utf8"
)

func jsonNoEscape(v any, indent bool) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func yamlScalar(value string) string {
	return jsonNoEscape(value, false)
}

func ptrStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func tsShort(p *string) string {
	s := ptrStr(p)
	if len(s) >= 19 {
		return strings.ReplaceAll(s[:19], "T", " ")
	}
	return strings.ReplaceAll(s, "T", " ")
}

func formatToolInput(in any, indent bool) (text string, lang string) {
	if s, ok := in.(string); ok {
		return s, ""
	}
	return jsonNoEscape(in, indent), "json"
}

// RenderMarkdown renders an ExtractedSession as YAML-frontmatter Markdown with
// dynamic code fences and collapsible <details> blocks for thinking/tool I/O.
func RenderMarkdown(data *ExtractedSession) string {
	sess := data.Session
	models := sess.Models
	if models == nil {
		models = []string{}
	}
	parts := data.Parts
	if parts == nil {
		parts = []string{}
	}
	lines := []string{
		"---",
		"agent: " + data.Agent,
		"session_id: " + data.SessionID,
		"title: " + yamlScalar(sess.Title),
		"cwd: " + yamlScalar(sess.Cwd),
		"models: " + jsonNoEscape(models, false),
		"first_ts: " + ptrStr(sess.FirstTS),
		"last_ts: " + ptrStr(sess.LastTS),
		fmt.Sprintf("total_messages: %d", data.Total),
		fmt.Sprintf("exported_messages: %d", data.Returned),
		"parts: " + jsonNoEscape(parts, false),
	}
	if sess.ParentSessionID != "" {
		lines = append(lines, "parent_session_id: "+sess.ParentSessionID)
	}
	if u := sess.Usage; u != nil && u.HasUsage {
		lines = append(lines,
			fmt.Sprintf("input_tokens: %d", u.InputTokens),
			fmt.Sprintf("fresh_input_tokens: %d", u.FreshInputTokens),
			fmt.Sprintf("cache_read_tokens: %d", u.CacheReadTokens),
			fmt.Sprintf("cache_write_tokens: %d", u.CacheWriteTokens),
			fmt.Sprintf("output_tokens: %d", u.OutputTokens),
		)
		if u.CacheHitRate != nil {
			lines = append(lines, fmt.Sprintf("cache_hit_rate: %v", *u.CacheHitRate))
		}
		lines = append(lines, fmt.Sprintf("large_cache_misses: %d", u.LargeCacheMisses))
		if u.CostUSD != nil {
			lines = append(lines, fmt.Sprintf("cost_usd: %v", *u.CostUSD))
		}
	}
	heading := sess.Title
	if heading == "" {
		heading = data.SessionID
	}
	lines = append(lines, "---", "", "# "+heading, "")

	if uLine := fmtUsageSummaryLine(sess.Usage); uLine != "" {
		lines = append(lines, "> **Usage**: "+uLine)
		if sess.Stats != nil && len(sess.Stats.Subagents) > 0 {
			lines = append(lines,
				"",
				"| Scope | Kind | Msgs | Input | Fresh | Cache Read | Hit% | Output | Misses | Cost |",
				"|---|---|---:|---:|---:|---:|---:|---:|---:|---:|",
			)
			mu := sess.Stats.MainUsage
			mHit, mCost := "-", "-"
			var mIn, mFresh, mCR, mOut, mMiss int
			if mu != nil {
				mIn, mFresh, mCR, mOut, mMiss = mu.InputTokens, mu.FreshInputTokens, mu.CacheReadTokens, mu.OutputTokens, mu.LargeCacheMisses
				if mu.CacheHitRate != nil {
					mHit = fmt.Sprintf("%.1f%%", *mu.CacheHitRate*100)
				}
				if mu.CostUSD != nil {
					mCost = fmt.Sprintf("$%.4f", *mu.CostUSD)
				}
			}
			lines = append(lines, fmt.Sprintf(
				"| main | main | - | %s | %s | %s | %s | %s | %d | %s |",
				fmtTok(mIn), fmtTok(mFresh), fmtTok(mCR), mHit, fmtTok(mOut), mMiss, mCost,
			))
			for _, sa := range sess.Stats.Subagents {
				sHit, sCost := "-", "-"
				var sIn, sFresh, sCR, sOut, sMiss int
				if su := sa.Usage; su != nil {
					sIn, sFresh, sCR, sOut, sMiss = su.InputTokens, su.FreshInputTokens, su.CacheReadTokens, su.OutputTokens, su.LargeCacheMisses
					if su.CacheHitRate != nil {
						sHit = fmt.Sprintf("%.1f%%", *su.CacheHitRate*100)
					}
					if su.CostUSD != nil {
						sCost = fmt.Sprintf("$%.4f", *su.CostUSD)
					}
				}
				lines = append(lines, fmt.Sprintf(
					"| `%s` | %s | %d | %s | %s | %s | %s | %s | %d | %s |",
					sa.ID, sa.Kind, sa.MsgCount,
					fmtTok(sIn), fmtTok(sFresh), fmtTok(sCR), sHit, fmtTok(sOut), sMiss, sCost,
				))
			}
		}
		lines = append(lines, "")
	}

	for _, m := range data.Messages {
		roleLabel := "Assistant"
		if m.Role == "user" {
			roleLabel = "User"
		}
		metaBits := []string{fmt.Sprintf("[#%d] %s", m.Index, roleLabel)}
		if ts := tsShort(m.TS); ts != "" {
			metaBits = append(metaBits, ts)
		}
		if m.Model != "" {
			metaBits = append(metaBits, m.Model)
		}
		if m.Subagent {
			if m.SubagentID != "" {
				metaBits = append(metaBits, "subagent:"+m.SubagentID)
			} else {
				metaBits = append(metaBits, "subagent")
			}
		}
		if m.MsgID != nil {
			metaBits = append(metaBits, fmt.Sprintf("id:%d", *m.MsgID))
		}
		if m.Usage != nil {
			if muStr := fmtMessageUsageLine(m.Usage); muStr != "" {
				metaBits = append(metaBits, muStr)
			}
			if m.Usage.LargeCacheMiss {
				metaBits = append(metaBits, "LARGE CACHE MISS")
			}
		}
		lines = append(lines, "## "+strings.Join(metaBits, " · "), "")

		if m.Thinking != nil && *m.Thinking != "" {
			thk := *m.Thinking
			lines = append(lines,
				fmt.Sprintf("<details>\n<summary>Thinking (%d chars)</summary>\n", utf8.RuneCountInString(thk)),
				thk,
				"\n</details>\n",
			)
		}

		if m.Text != nil && *m.Text != "" {
			lines = append(lines, *m.Text, "")
		}

		if m.Tools != nil && len(*m.Tools) > 0 {
			for _, t := range *m.Tools {
				errTag := ""
				if t.IsError {
					errTag = " *(error)*"
				}
				summary := ""
				if t.InputSummary != "" {
					summary = fmt.Sprintf(" `%s`", t.InputSummary)
				}
				lines = append(lines, fmt.Sprintf("- **`%s`**%s%s", t.Name, errTag, summary))
				if t.Input != nil {
					rawIn, lang := formatToolInput(t.Input, true)
					lines = append(lines,
						"",
						"<details>",
						fmt.Sprintf("<summary>Input (%s)</summary>", t.Name),
						"",
						MarkdownFence(rawIn, lang),
						"</details>",
					)
				}
				out := t.Output
				label := "Output"
				if !t.HasOutput {
					out = t.ResultPreview
					label = "Output preview"
				}
				if out != "" {
					lines = append(lines,
						"",
						"<details>",
						fmt.Sprintf("<summary>%s (%d chars)</summary>", label, utf8.RuneCountInString(out)),
						"",
						MarkdownFence(out, ""),
						"</details>",
					)
				}
			}
			lines = append(lines, "")
		}

		if m.HasRaw {
			lines = append(lines,
				"<details>",
				"<summary>Raw record</summary>",
				"",
				MarkdownFence(jsonNoEscape(m.Raw, true), "json"),
				"</details>",
				"",
			)
		}
	}

	return strings.TrimRight(strings.Join(lines, "\n"), " \t\n\r") + "\n"
}

// RenderText renders an ExtractedSession as clean plain text.
func RenderText(data *ExtractedSession) string {
	sess := data.Session
	title := sess.Title
	if title == "" {
		title = "-"
	}
	cwd := sess.Cwd
	if cwd == "" {
		cwd = "-"
	}
	models := strings.Join(sess.Models, ", ")
	if models == "" {
		models = "-"
	}
	firstTS := ptrStr(sess.FirstTS)
	if firstTS == "" {
		firstTS = "-"
	}
	lastTS := ptrStr(sess.LastTS)
	if lastTS == "" {
		lastTS = "-"
	}
	lines := []string{
		fmt.Sprintf("# Session: %s / %s", data.Agent, data.SessionID),
		"# Title: " + title,
		"# CWD: " + cwd,
		"# Models: " + models,
		fmt.Sprintf("# Span: %s .. %s", firstTS, lastTS),
		fmt.Sprintf("# Messages: %d / %d (parts: %s)", data.Returned, data.Total, strings.Join(data.Parts, ", ")),
	}
	if uLine := fmtUsageSummaryLine(sess.Usage); uLine != "" {
		lines = append(lines, "# Usage: "+uLine)
	}
	if sess.Stats != nil && len(sess.Stats.Subagents) > 0 {
		limit := len(sess.Stats.Subagents)
		if limit > 8 {
			limit = 8
		}
		ids := make([]string, limit)
		for i := 0; i < limit; i++ {
			ids[i] = sess.Stats.Subagents[i].ID
		}
		lines = append(lines, fmt.Sprintf("# Subagents: %d (%s)", len(sess.Stats.Subagents), strings.Join(ids, ", ")))
	}
	lines = append(lines, strings.Repeat("=", 80), "")

	for _, m := range data.Messages {
		who := "ASSISTANT"
		if m.Role == "user" {
			who = "USER"
		}
		var bits []string
		if ts := tsShort(m.TS); ts != "" {
			bits = append(bits, ts)
		}
		if m.Model != "" {
			bits = append(bits, m.Model)
		}
		if m.Subagent {
			if m.SubagentID != "" {
				bits = append(bits, "subagent:"+m.SubagentID)
			} else {
				bits = append(bits, "subagent")
			}
		}
		if m.MsgID != nil {
			bits = append(bits, fmt.Sprintf("id:%d", *m.MsgID))
		}
		if m.Usage != nil {
			if muStr := fmtMessageUsageLine(m.Usage); muStr != "" {
				bits = append(bits, muStr)
			}
			if m.Usage.LargeCacheMiss {
				bits = append(bits, "LARGE CACHE MISS")
			}
		}
		meta := ""
		if len(bits) > 0 {
			meta = " (" + strings.Join(bits, " | ") + ")"
		}
		lines = append(lines, fmt.Sprintf("[#%d] %s%s", m.Index, who, meta))

		if m.Thinking != nil && *m.Thinking != "" {
			lines = append(lines, "[thinking]", *m.Thinking, "[/thinking]")
		}
		if m.Text != nil && *m.Text != "" {
			lines = append(lines, *m.Text)
		}
		if m.Tools != nil {
			for _, t := range *m.Tools {
				errTag := ""
				if t.IsError {
					errTag = " [ERROR]"
				}
				summary := ""
				if t.InputSummary != "" {
					summary = " " + t.InputSummary
				}
				lines = append(lines, fmt.Sprintf("[tool: %s%s]%s", t.Name, errTag, summary))
				if t.Input != nil {
					rawIn, _ := formatToolInput(t.Input, false)
					lines = append(lines, "[input] "+rawIn)
				}
				out := t.Output
				if !t.HasOutput {
					out = t.ResultPreview
				}
				if out != "" {
					lines = append(lines, "[output]", out, "[/output]")
				}
			}
		}
		if m.HasRaw {
			lines = append(lines, "[raw] "+jsonNoEscape(m.Raw, false))
		}
		lines = append(lines, "")
	}

	return strings.TrimRight(strings.Join(lines, "\n"), " \t\n\r") + "\n"
}

// RenderJSON renders an ExtractedSession as formatted UTF-8 JSON.
func RenderJSON(data *ExtractedSession) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// RenderJSONL renders each message in ExtractedSession as one JSON line with
// agent and session_id merged onto each row.
func RenderJSONL(data *ExtractedSession) (string, error) {
	if len(data.Messages) == 0 {
		return "", nil
	}
	var out strings.Builder
	for _, m := range data.Messages {
		rawMsg, err := json.Marshal(m)
		if err != nil {
			return "", err
		}
		var row map[string]any
		if err := json.Unmarshal(rawMsg, &row); err != nil {
			return "", err
		}
		row["agent"] = data.Agent
		row["session_id"] = data.SessionID
		out.WriteString(jsonNoEscape(row, false))
		out.WriteByte('\n')
	}
	return out.String(), nil
}

// RenderHTML renders an ExtractedSession as a self-contained single-file HTML5
// viewer with light/dark CSS and strict HTML escaping.
func RenderHTML(data *ExtractedSession) string {
	sess := data.Session
	esc := html.EscapeString

	rawTitle := sess.Title
	if rawTitle == "" {
		rawTitle = data.SessionID
	}
	title := esc(rawTitle)

	rawModels := strings.Join(sess.Models, ", ")
	if rawModels == "" {
		rawModels = "-"
	}
	models := esc(rawModels)

	rawCwd := sess.Cwd
	if rawCwd == "" {
		rawCwd = "-"
	}
	cwd := esc(rawCwd)

	firstTS := ptrStr(sess.FirstTS)
	if firstTS == "" {
		firstTS = "-"
	}
	lastTS := ptrStr(sess.LastTS)
	if lastTS == "" {
		lastTS = "-"
	}
	span := esc(firstTS + " → " + lastTS)

	var cards strings.Builder
	for _, m := range data.Messages {
		cls := "msg assistant"
		roleLabel := "Assistant"
		if m.Role == "user" {
			cls = "msg user"
			roleLabel = "User"
		}
		badges := []string{
			fmt.Sprintf(`<span class="idx">#%d</span>`, m.Index),
			fmt.Sprintf(`<span class="role">%s</span>`, roleLabel),
		}
		if ts := tsShort(m.TS); ts != "" {
			badges = append(badges, fmt.Sprintf(`<span class="meta">%s</span>`, esc(ts)))
		}
		if m.Model != "" {
			badges = append(badges, fmt.Sprintf(`<span class="badge model">%s</span>`, esc(m.Model)))
		}
		if m.Subagent {
			subLbl := "subagent"
			if m.SubagentID != "" {
				subLbl = "subagent:" + m.SubagentID
			}
			badges = append(badges, fmt.Sprintf(`<span class="badge sub">%s</span>`, esc(subLbl)))
		}
		if m.MsgID != nil {
			badges = append(badges, fmt.Sprintf(`<span class="meta">id:%d</span>`, *m.MsgID))
		}
		if m.Usage != nil {
			if muStr := fmtMessageUsageLine(m.Usage); muStr != "" {
				badges = append(badges, fmt.Sprintf(`<span class="badge usage">%s</span>`, esc(muStr)))
			}
			if m.Usage.LargeCacheMiss {
				badges = append(badges, `<span class="badge miss">LARGE CACHE MISS</span>`)
			}
		}

		var body strings.Builder
		if m.Thinking != nil && *m.Thinking != "" {
			thk := *m.Thinking
			fmt.Fprintf(&body,
				`<details class="thinking"><summary>Thinking (%d chars)</summary><pre>%s</pre></details>`,
				utf8.RuneCountInString(thk), esc(thk),
			)
		}
		if m.Text != nil && *m.Text != "" {
			fmt.Fprintf(&body, `<div class="text">%s</div>`, esc(*m.Text))
		}
		if m.Tools != nil && len(*m.Tools) > 0 {
			body.WriteString(`<div class="tools">`)
			for _, t := range *m.Tools {
				errCls := ""
				if t.IsError {
					errCls = " tool-error"
				}
				summary := ""
				if t.InputSummary != "" {
					summary = fmt.Sprintf(` <code>%s</code>`, esc(t.InputSummary))
				}
				fmt.Fprintf(&body, `<div class="tool"><div class="tool-head%s"><strong>%s</strong>%s</div>`,
					errCls, esc(t.Name), summary)
				if t.Input != nil {
					rawIn, _ := formatToolInput(t.Input, true)
					fmt.Fprintf(&body, `<details><summary>Input</summary><pre>%s</pre></details>`, esc(rawIn))
				}
				out := t.Output
				lbl := "Output"
				if !t.HasOutput {
					out = t.ResultPreview
					lbl = "Output preview"
				}
				if out != "" {
					fmt.Fprintf(&body, `<details><summary>%s (%d chars)</summary><pre>%s</pre></details>`,
						lbl, utf8.RuneCountInString(out), esc(out))
				}
				body.WriteString(`</div>`)
			}
			body.WriteString(`</div>`)
		}
		if m.HasRaw {
			fmt.Fprintf(&body, `<details><summary>Raw record</summary><pre>%s</pre></details>`,
				esc(jsonNoEscape(m.Raw, true)))
		}

		fmt.Fprintf(&cards,
			`<article id="msg-%d" class="%s"><header>%s</header><div class="body">%s</div></article>`,
			m.Index, cls, strings.Join(badges, " "), body.String(),
		)
	}

	usageStrip := ""
	if uLine := fmtUsageSummaryLine(sess.Usage); uLine != "" {
		usageStrip = fmt.Sprintf(`<div class="usage-strip"><span><strong>Usage:</strong> %s</span></div>`, esc(uLine))
	}

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>%s — sessiondex</title>
<style>
:root {
  --bg: #ffffff; --fg: #1f2328; --muted: #59636e; --border: #d0d7de;
  --user-bg: #f0f6ff; --asst-bg: #f6f8fa; --code-bg: #f3f4f6;
  --accent: #0969da; --err: #cf222e;
}
@media (prefers-color-scheme: dark) {
  :root {
    --bg: #0d1117; --fg: #e6edf3; --muted: #8b949e; --border: #30363d;
    --user-bg: #111d2e; --asst-bg: #161b22; --code-bg: #0b0f14;
    --accent: #58a6ff; --err: #f85149;
  }
}
body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
  background: var(--bg); color: var(--fg); max-width: 960px; margin: 0 auto;
  padding: 24px 16px; line-height: 1.55; }
.top { border-bottom: 1px solid var(--border); padding-bottom: 14px; margin-bottom: 20px; }
.top h1 { margin: 0 0 8px 0; font-size: 1.35rem; }
.kv { color: var(--muted); font-size: 0.88rem; display: flex; flex-wrap: wrap; gap: 12px; }
.msg { border: 1px solid var(--border); border-radius: 8px; margin-bottom: 14px; overflow: hidden; }
.msg.user > header { background: var(--user-bg); }
.msg.assistant > header { background: var(--asst-bg); }
.msg > header { padding: 8px 12px; border-bottom: 1px solid var(--border);
  display: flex; flex-wrap: wrap; align-items: center; gap: 8px; font-size: 0.85rem; }
.idx { font-family: monospace; color: var(--muted); }
.role { font-weight: 600; }
.meta { color: var(--muted); }
.badge { padding: 1px 6px; border-radius: 999px; font-size: 0.78rem;
  border: 1px solid var(--border); }
.badge.model { color: var(--accent); }
.badge.miss { color: var(--err); border-color: var(--err); font-weight: 600; }
.usage-strip { margin-top: 10px; display: flex; flex-wrap: wrap; gap: 10px; font-size: 0.84rem; }
.usage-strip span { background: var(--code-bg); border: 1px solid var(--border); padding: 3px 8px; border-radius: 6px; }
.body { padding: 12px; }
.text { white-space: pre-wrap; word-break: break-word; }
.tools { margin-top: 10px; display: flex; flex-direction: column; gap: 8px; }
.tool { border: 1px solid var(--border); border-radius: 6px; padding: 8px 10px; }
.tool-error strong { color: var(--err); }
details { margin: 6px 0; }
summary { cursor: pointer; color: var(--muted); font-size: 0.86rem; }
pre { background: var(--code-bg); padding: 10px; border-radius: 6px;
  overflow-x: auto; font-size: 0.84rem; white-space: pre-wrap; word-break: break-word; }
code { background: var(--code-bg); padding: 1px 4px; border-radius: 4px; font-size: 0.86rem; }
</style>
</head>
<body>
<section class="top">
  <h1>%s</h1>
  <div class="kv">
    <span><strong>Agent:</strong> %s</span>
    <span><strong>Session:</strong> <code>%s</code></span>
    <span><strong>CWD:</strong> <code>%s</code></span>
    <span><strong>Models:</strong> %s</span>
    <span><strong>Span:</strong> %s</span>
    <span><strong>Messages:</strong> %d / %d</span>
  </div>
  %s
</section>
%s
</body>
</html>
`, title, title, esc(data.Agent), esc(data.SessionID), cwd, models, span, data.Returned, data.Total, usageStrip, cards.String())
}

// RenderOutline renders a SessionOutline as a compact Markdown table of contents.
func RenderOutline(outline *SessionOutline) string {
	sess := outline.Session
	title := sess.Title
	if title == "" {
		title = outline.SessionID
	}
	cwd := sess.Cwd
	if cwd == "" {
		cwd = "-"
	}
	models := strings.Join(sess.Models, ", ")
	if models == "" {
		models = "-"
	}
	firstTS := ptrStr(sess.FirstTS)
	if firstTS == "" {
		firstTS = "-"
	}
	lastTS := ptrStr(sess.LastTS)
	if lastTS == "" {
		lastTS = "-"
	}

	roleKeys := make([]string, 0, len(outline.RoleCounts))
	for k := range outline.RoleCounts {
		roleKeys = append(roleKeys, k)
	}
	sort.Strings(roleKeys)
	roleParts := make([]string, 0, len(roleKeys))
	for _, k := range roleKeys {
		roleParts = append(roleParts, fmt.Sprintf("%s: %d", k, outline.RoleCounts[k]))
	}
	subSuffix := ""
	if outline.SubagentMessages > 0 {
		subSuffix = fmt.Sprintf(", subagent: %d", outline.SubagentMessages)
	}

	lines := []string{
		"# Outline: " + title,
		"",
		fmt.Sprintf("- **Agent**: `%s`", outline.Agent),
		fmt.Sprintf("- **Session**: `%s`", outline.SessionID),
		fmt.Sprintf("- **CWD**: `%s`", cwd),
		"- **Models**: " + models,
		fmt.Sprintf("- **Span**: %s .. %s", firstTS, lastTS),
		fmt.Sprintf("- **Messages**: %d (%s%s)", outline.TotalMessages, strings.Join(roleParts, ", "), subSuffix),
	}

	if len(outline.ToolCounts) > 0 {
		pairs := sortedCounts(outline.ToolCounts, 15)
		bits := make([]string, len(pairs))
		for i, p := range pairs {
			bits[i] = fmt.Sprintf("`%s`×%d", p.name, p.count)
		}
		lines = append(lines, "- **Tools**: "+strings.Join(bits, ", "))
	}

	if uLine := fmtUsageSummaryLine(outline.Usage); uLine != "" {
		lines = append(lines, "- **Usage**: "+uLine)
	}

	if outline.Stats != nil && len(outline.Stats.Subagents) > 0 {
		lines = append(lines, fmt.Sprintf("- **Subagents**: %d", len(outline.Stats.Subagents)))
		lim := len(outline.Stats.Subagents)
		if lim > 10 {
			lim = 10
		}
		for _, sa := range outline.Stats.Subagents[:lim] {
			suLine := fmtUsageSummaryLine(sa.Usage)
			suffix := ""
			if suLine != "" {
				suffix = ": " + suLine
			}
			lines = append(lines, fmt.Sprintf("  - `%s` (%s, %d msgs)%s", sa.ID, sa.Kind, sa.MsgCount, suffix))
		}
	} else if len(outline.Subagents) > 0 {
		lines = append(lines, fmt.Sprintf("- **Subagents**: %d", len(outline.Subagents)))
		lim := len(outline.Subagents)
		if lim > 10 {
			lim = 10
		}
		for _, sa := range outline.Subagents[:lim] {
			lines = append(lines, fmt.Sprintf("  - `%s` (%s, %d msgs)", sa.ID, sa.Kind, sa.MsgCount))
		}
	}

	if outline.Stats != nil && len(outline.Stats.CacheMissEvents) > 0 {
		lines = append(lines, fmt.Sprintf(
			"- **Large cache misses** (fresh ≥ %s, hit < 50%%): %d",
			fmtTok(outline.Stats.CacheMissThreshold), len(outline.Stats.CacheMissEvents),
		))
		lim := len(outline.Stats.CacheMissEvents)
		if lim > 10 {
			lim = 10
		}
		for _, ev := range outline.Stats.CacheMissEvents[:lim] {
			lines = append(lines, fmt.Sprintf(
				"  - id:%d (%s) — fresh %s / in %s (%.1f%% cache)",
				ev.MsgID, ev.Reason, fmtTok(ev.FreshInputTokens), fmtTok(ev.InputTokens), ev.CacheHitRate*100,
			))
		}
	}

	lines = append(lines, "", "## Turns", "")
	for _, t := range outline.Turns {
		rng := fmt.Sprintf("#%d", t.StartIndex)
		if t.StartIndex != t.EndIndex {
			rng = fmt.Sprintf("#%d..#%d", t.StartIndex, t.EndIndex)
		}
		ts := tsShort(t.TS)
		idBit := ""
		if t.MsgID != nil {
			idBit = fmt.Sprintf(" · id:%d", *t.MsgID)
		}
		subBit := ""
		if t.Subagent {
			subBit = " · subagent"
		}
		uBit := ""
		if tuStr := fmtUsageSummaryLine(t.Usage); tuStr != "" {
			uBit = " · " + tuStr
		}
		lines = append(lines, fmt.Sprintf("### Turn %d [%s] %s%s%s%s", t.Turn, rng, ts, idBit, subBit, uBit))
		lines = append(lines, "- **User**: "+t.UserPreview)
		if t.AssistantSteps > 0 {
			stepInfo := fmt.Sprintf("%d step(s)", t.AssistantSteps)
			if len(t.Tools) > 0 {
				pairs := sortedCounts(t.Tools, 8)
				tb := make([]string, len(pairs))
				for i, p := range pairs {
					tb[i] = fmt.Sprintf("%s×%d", p.name, p.count)
				}
				stepInfo += " · tools: " + strings.Join(tb, ", ")
			}
			reply := t.ReplyPreview
			if reply == "" {
				reply = "(tool actions)"
			}
			lines = append(lines, fmt.Sprintf("- **Assistant** (%s): %s", stepInfo, reply))
		}
		lines = append(lines, "")
	}

	return strings.TrimRight(strings.Join(lines, "\n"), " \t\n\r") + "\n"
}
