package search

import (
	"html"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/tokenize"
)

// ContextTextFn fetches best-effort full searchable text from original storage
// for hits falling outside stored excerpts (passed in by reader/api/mcp layers).
type ContextTextFn func(agent string, loc model.Locator) string

// SnippetProvider is an optional interface equivalent to ContextTextFn.
type SnippetProvider interface {
	ContextText(agent string, loc model.Locator) string
}

// HasCJK reports whether s contains a CJK character (including supplementary CJK Ext-B..F).
func HasCJK(s string) bool {
	for _, r := range s {
		if (r >= 0x2E80 && r <= 0x9FFF) ||
			(r >= 0xAC00 && r <= 0xD7AF) ||
			(r >= 0xF900 && r <= 0xFAFF) ||
			(r >= 0xFF00 && r <= 0xFFEF) ||
			(r >= 0x20000 && r <= 0x2EBE0) {
			return true
		}
	}
	return false
}

// PlainSnippet converts HTML-highlighted snippets for agent consumption:
// <mark>…</mark> becomes **…** and HTML entities are unescaped.
func PlainSnippet(snippet string) string {
	if snippet == "" {
		return ""
	}
	s := strings.ReplaceAll(snippet, "<mark>", "**")
	s = strings.ReplaceAll(s, "</mark>", "**")
	return html.UnescapeString(s)
}

// MakeSnippet renders an HTML-escaped snippet of text (default width 160 runes)
// centered around the first query term match, wrapping matched spans in <mark>.
// Rune slicing ensures UTF-8 characters and HTML entities are never split or
// falsely matched.
func MakeSnippet(text, query string, width int) string {
	if text == "" {
		return ""
	}
	if width <= 0 {
		width = 160
	}
	text = tokenize.NormalizeText(text)
	runes := []rune(text)

	if query != "" {
		terms := tokenize.Tokenize(query)
		if len(terms) > 0 {
			patterns := make([]string, 0, len(terms))
			for _, term := range terms {
				if HasCJK(term) {
					patterns = append(patterns, regexp.QuoteMeta(term))
				} else {
					patterns = append(patterns, `\b`+regexp.QuoteMeta(term))
				}
			}
			rx, err := regexp.Compile("(?i)" + strings.Join(patterns, "|"))
			if err == nil {
				if loc := rx.FindStringIndex(text); loc != nil {
					matchRune := utf8.RuneCountInString(text[:loc[0]])
					startRune := matchRune - width/2
					if startRune < 0 {
						startRune = 0
					}
					endRune := startRune + width
					if endRune > len(runes) {
						endRune = len(runes)
					}
					segment := string(runes[startRune:endRune])
					matches := rx.FindAllStringIndex(segment, -1)

					var b strings.Builder
					if startRune > 0 {
						b.WriteString("…")
					}
					last := 0
					for _, mm := range matches {
						b.WriteString(html.EscapeString(segment[last:mm[0]]))
						b.WriteString("<mark>")
						b.WriteString(html.EscapeString(segment[mm[0]:mm[1]]))
						b.WriteString("</mark>")
						last = mm[1]
					}
					b.WriteString(html.EscapeString(segment[last:]))
					if endRune < len(runes) {
						b.WriteString("…")
					}
					return b.String()
				}
			}
		}
	}

	if len(runes) > width {
		return html.EscapeString(string(runes[:width])) + "…"
	}
	return html.EscapeString(text)
}

func deepSnippet(agent string, loc model.Locator, query string, fn ContextTextFn) string {
	if agent == "" || loc.IsEmpty() || fn == nil || query == "" {
		return ""
	}
	ctxText := fn(agent, loc)
	if ctxText == "" {
		return ""
	}
	snip := MakeSnippet(ctxText, query, 160)
	if strings.Contains(snip, "<mark>") {
		return "[source] " + snip
	}
	return ""
}
