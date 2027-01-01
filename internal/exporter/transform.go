package exporter

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/windviki/sessiondex/internal/model"
)

// Patterns stripped when StripReminders is enabled (matching Python exporter.py).
var reminderPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?si)<system-reminder>.*?</system-reminder>`),
	regexp.MustCompile(`(?s)<SYSTEM_MESSAGE>.*?</SYSTEM_MESSAGE>`),
	regexp.MustCompile(`(?s)<ADDITIONAL_METADATA>.*?</ADDITIONAL_METADATA>`),
	// Kimi Code prepends UserPromptSubmit hook output to the real prompt
	regexp.MustCompile(`(?s)<hook_result\b[^>]*>.*?</hook_result>\s*`),
	regexp.MustCompile(`(?si)<task-notification>.*?</task-notification>`),
	regexp.MustCompile(`(?si)<local-command-caveat>.*?</local-command-caveat>`),
	regexp.MustCompile(`(?si)<command-name>.*?</command-name>`),
	regexp.MustCompile(`(?si)<command-message>.*?</command-message>`),
	regexp.MustCompile(`(?si)<command-args>.*?</command-args>`),
	regexp.MustCompile(`(?si)<local-command-stdout>.*?</local-command-stdout>`),
	regexp.MustCompile(`(?si)<bash-input>.*?</bash-input>`),
	regexp.MustCompile(`(?si)<bash-stdout>.*?</bash-stdout>`),
	regexp.MustCompile(`(?si)<bash-stderr>.*?</bash-stderr>`),
	regexp.MustCompile(`(?i)The following is a <SYSTEM_MESSAGE> not actually sent by the user\.[^\n]*\n*`),
	regexp.MustCompile(`(?m)^The following skills are available for use with the Skill tool:\s*\n(?:\s*-\s+[^\n]+\n?)+`),
}

// Standalone harness-injected user context prefixes.
var injectedUserPrefixes = []string{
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

var (
	injectedHookRe = regexp.MustCompile(
		`^(?:` +
			`[A-Za-z0-9_:-]+ hook additional context:` +
			`|\[Terminal\s+[0-9a-fA-F-]+\s+notification:` +
			`|\[(rank\d+|op:\w+|transformers)\][:\]]` +
			`)`,
	)
	multiBlankRe = regexp.MustCompile(`\n{3,}`)
	backtickRe   = regexp.MustCompile("`+")

	msgHeaderRegex = map[Format]*regexp.Regexp{
		FormatMarkdown: regexp.MustCompile(`^## \[#(\d+)\] (?:User|Assistant)(?: · |$)`),
		FormatText:     regexp.MustCompile(`^\[#(\d+)\] (?:USER|ASSISTANT)(?: \(|$)`),
		FormatOutline:  regexp.MustCompile(`^### Turn \d+ \[#(\d+)(?:\.\.#\d+)?\]`),
	}
	fenceLineRe = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})")
)

const inlineNoteRoom = 700 // chars reserved for caller-appended truncation hint

// InlineTruncationInfo describes where TruncateInline cut an inline export so
// MCP/CLI callers can emit accurate pagination hints (e.g. start=<NextStart>).
type InlineTruncationInfo struct {
	NextStart      *int `json:"next_start"`
	Boundary       bool `json:"boundary"`
	OversizedIndex *int `json:"oversized_index"`
	Cap            int  `json:"cap"`
	TotalChars     int  `json:"total_chars"`
	ShownChars     int  `json:"shown_chars"`
}

// StripSystemReminders removes injected system reminders, hook notices, and
// harness skill/environment boilerplate.
func StripSystemReminders(text string) string {
	if text == "" {
		return ""
	}
	stripped := strings.TrimLeftFunc(text, unicode.IsSpace)
	for _, prefix := range injectedUserPrefixes {
		if strings.HasPrefix(stripped, prefix) {
			return ""
		}
	}
	if injectedHookRe.MatchString(stripped) {
		return ""
	}
	cleaned := text
	for _, rx := range reminderPatterns {
		cleaned = rx.ReplaceAllString(cleaned, "")
	}
	cleaned = multiBlankRe.ReplaceAllString(cleaned, "\n\n")
	return strings.TrimSpace(cleaned)
}

// ClipText truncates text to maxChars Unicode runes and appends a truncation note.
func ClipText(text string, maxChars int) (string, bool) {
	return model.Clip(text, maxChars)
}

// MarkdownFence wraps text in a Markdown code fence longer than any backtick
// sequence inside text so tool output can never break the fence.
func MarkdownFence(text, lang string) string {
	longest := 0
	for _, m := range backtickRe.FindAllString(text, -1) {
		if len(m) > longest {
			longest = len(m)
		}
	}
	n := longest + 1
	if n < 3 {
		n = 3
	}
	ticks := strings.Repeat("`", n)
	body := strings.TrimRight(text, "\n")
	return fmt.Sprintf("%s%s\n%s\n%s", ticks, lang, body, ticks)
}

type scannedHeader struct {
	byteOffset int
	runeOffset int
	index      int
}

func splitLinesKeepEnds(s string) []string {
	if s == "" {
		return nil
	}
	var lines []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i+1])
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

func scanHeaders(content string, format Format) []scannedHeader {
	rx, ok := msgHeaderRegex[format]
	if !ok {
		return nil
	}
	var out []scannedHeader
	bytePos := 0
	runePos := 0
	var fenceChar byte
	fenceLen := 0
	lastIdx := -1
	trackFences := format == FormatMarkdown

	for _, line := range splitLinesKeepEnds(content) {
		strippedNL := strings.TrimRight(line, "\r\n")
		if trackFences {
			if fm := fenceLineRe.FindStringSubmatchIndex(strippedNL); fm != nil {
				marker := strippedNL[fm[2]:fm[3]]
				if fenceChar == 0 {
					fenceChar = marker[0]
					fenceLen = len(marker)
				} else if marker[0] == fenceChar && len(marker) >= fenceLen && strings.TrimSpace(strippedNL[fm[1]:]) == "" {
					fenceChar = 0
					fenceLen = 0
				}
				bytePos += len(line)
				runePos += utf8.RuneCountInString(line)
				continue
			}
		}
		if fenceChar == 0 {
			if m := rx.FindStringSubmatch(strippedNL); m != nil {
				if idx, err := strconv.Atoi(m[1]); err == nil && idx > lastIdx {
					out = append(out, scannedHeader{
						byteOffset: bytePos,
						runeOffset: runePos,
						index:      idx,
					})
					lastIdx = idx
				}
			}
		}
		bytePos += len(line)
		runePos += utf8.RuneCountInString(line)
	}
	return out
}

func byteOffsetForRunes(s string, maxRunes int) int {
	if maxRunes <= 0 {
		return 0
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return i
		}
		count++
	}
	return len(s)
}

func parseJSONLLineIndex(line string) *int {
	var row struct {
		Index *int `json:"index"`
	}
	if err := json.Unmarshal([]byte(line), &row); err != nil {
		return nil
	}
	return row.Index
}

// TruncateInline cuts content to roughly maxChars Unicode runes at a clean
// message/turn/JSONL boundary, returning nil info when no truncation occurred.
func TruncateInline(content string, format Format, maxChars int) (string, *InlineTruncationInfo) {
	totalChars := utf8.RuneCountInString(content)
	if maxChars <= 0 || totalChars <= maxChars {
		return content, nil
	}
	budget := maxChars - inlineNoteRoom
	if budget < 1 {
		budget = 1
	}

	cutByte := -1
	var nextStart *int
	var oversizedIndex *int
	boundary := false

	if _, ok := msgHeaderRegex[format]; ok {
		headers := scanHeaders(content, format)
		var before, after []scannedHeader
		for _, h := range headers {
			if h.runeOffset < budget {
				before = append(before, h)
			} else {
				after = append(after, h)
			}
		}
		switch {
		case len(before) >= 2:
			last := before[len(before)-1]
			cutByte = last.byteOffset
			idx := last.index
			nextStart = &idx
			boundary = true
		case len(before) == 1:
			cutByte = byteOffsetForRunes(content, budget)
			ov := before[0].index
			oversizedIndex = &ov
			if len(after) > 0 {
				nx := after[0].index
				nextStart = &nx
			}
		case len(after) > 0:
			cutByte = byteOffsetForRunes(content, budget)
			nx := after[0].index
			nextStart = &nx
		}
	} else if format == FormatJSONL {
		lines := splitLinesKeepEnds(content)
		bytePos := 0
		runePos := 0
		lineIdx := 0
		for _, line := range lines {
			lr := utf8.RuneCountInString(line)
			if runePos+lr > budget {
				break
			}
			bytePos += len(line)
			runePos += lr
			lineIdx++
		}
		if bytePos > 0 {
			cutByte = bytePos
			boundary = true
			if lineIdx < len(lines) {
				nextStart = parseJSONLLineIndex(lines[lineIdx])
			}
		} else {
			cutByte = byteOffsetForRunes(content, budget)
			if len(lines) > 0 {
				oversizedIndex = parseJSONLLineIndex(lines[0])
			}
			if len(lines) > 1 {
				nextStart = parseJSONLLineIndex(lines[1])
			}
		}
	}

	if cutByte < 0 {
		cutByte = byteOffsetForRunes(content, budget)
	}
	head := strings.TrimRightFunc(content[:cutByte], unicode.IsSpace)
	return head, &InlineTruncationInfo{
		NextStart:      nextStart,
		Boundary:       boundary,
		OversizedIndex: oversizedIndex,
		Cap:            maxChars,
		TotalChars:     totalChars,
		ShownChars:     utf8.RuneCountInString(head),
	}
}

func fmtTok(n int) string {
	if n >= 1_000_000 {
		return fmt.Sprintf("%.2fM", float64(n)/1_000_000.0)
	}
	if n >= 10_000 {
		return fmt.Sprintf("%.1fk", float64(n)/1_000.0)
	}
	if n >= 1_000 {
		return fmt.Sprintf("%.2fk", float64(n)/1_000.0)
	}
	return strconv.Itoa(n)
}

func fmtUsageSummaryLine(u *model.UsageSummary) string {
	if u == nil || !u.HasUsage {
		return ""
	}
	var bits []string
	if u.InputTokens > 0 {
		hitS := ""
		if u.CacheHitRate != nil {
			hitS = fmt.Sprintf(", %.1f%% cache", *u.CacheHitRate*100)
		}
		cwS := ""
		if u.CacheWriteTokens > 0 {
			cwS = fmt.Sprintf(", %s cwrite", fmtTok(u.CacheWriteTokens))
		}
		bits = append(bits, fmt.Sprintf("in %s (fresh %s, cached %s%s%s)",
			fmtTok(u.InputTokens), fmtTok(u.FreshInputTokens), fmtTok(u.CacheReadTokens), cwS, hitS))
	}
	if u.OutputTokens > 0 {
		bits = append(bits, fmt.Sprintf("out %s", fmtTok(u.OutputTokens)))
	}
	if u.LargeCacheMisses > 0 {
		bits = append(bits, fmt.Sprintf("large cache misses: %d (%s fresh)",
			u.LargeCacheMisses, fmtTok(u.LargeCacheMissTokens)))
	}
	if u.CostUSD != nil && *u.CostUSD > 0 {
		bits = append(bits, fmt.Sprintf("$%.4f", *u.CostUSD))
	}
	return strings.Join(bits, " · ")
}

func fmtMessageUsageLine(u *ProjectedUsage) string {
	if u == nil {
		return ""
	}
	hasData := u.TotalTokens > 0 || (u.CostUSD != nil && *u.CostUSD > 0) || u.InputTokens > 0 || u.OutputTokens > 0
	if !hasData {
		return ""
	}
	var bits []string
	if u.InputTokens > 0 {
		hitS := ""
		if u.CacheHitRate != nil {
			hitS = fmt.Sprintf(", %.1f%% cache", *u.CacheHitRate*100)
		}
		cwS := ""
		if u.CacheWriteTokens > 0 {
			cwS = fmt.Sprintf(", %s cwrite", fmtTok(u.CacheWriteTokens))
		}
		bits = append(bits, fmt.Sprintf("in %s (fresh %s, cached %s%s%s)",
			fmtTok(u.InputTokens), fmtTok(u.FreshInputTokens), fmtTok(u.CacheReadTokens), cwS, hitS))
	}
	if u.OutputTokens > 0 {
		bits = append(bits, fmt.Sprintf("out %s", fmtTok(u.OutputTokens)))
	}
	if u.CostUSD != nil && *u.CostUSD > 0 {
		bits = append(bits, fmt.Sprintf("$%.4f", *u.CostUSD))
	}
	return strings.Join(bits, " · ")
}
