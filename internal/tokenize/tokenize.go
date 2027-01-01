// Package tokenize implements CJK-aware, substring-friendly tokenization and
// FTS5 query builders with exact parity to Python sessiondex.tokenize.
//
// Strategy:
//   - ASCII/alphanumeric/underscore runs ([A-Za-z0-9_]+) are lowercased and
//     indexed as word tokens.
//   - CJK runs (Han + extensions, kana, hangul, CJK compat, fullwidth forms,
//     CJK punctuation ranges) are indexed as all consecutive character bigrams
//     (a 1-rune run stays a single token). A phrase query over the bigrams of
//     the query run then behaves like a substring match.
//   - Non-ASCII text is Unicode NFC-normalized so macOS NFD filenames, Hangul,
//     and kana match NFC queries.
package tokenize

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// FTSFields is the canonical list of searchable FTS5 columns.
var FTSFields = []string{"text", "reasoning", "tools", "outputs"}

// TermKind constants for FTSTerm.Kind.
const (
	TermKindLatin = "latin"
	TermKindCJK   = "cjk"
)

var fieldAliases = map[string]string{
	"text":         "text",
	"content":      "text",
	"body":         "text",
	"reasoning":    "reasoning",
	"thinking":     "reasoning",
	"think":        "reasoning",
	"tools":        "tools",
	"tool":         "tools",
	"outputs":      "outputs",
	"output":       "outputs",
	"tool_outputs": "outputs",
}

// FTSTerm represents one top-level search term: either ("latin", [word]) for
// an ASCII word run or ("cjk", [bigrams...]) for a CJK run.
type FTSTerm struct {
	Kind   string
	Tokens []string
}

// IsCJK reports whether r falls within the CJK Unicode ranges used by
// sessiondex tokenization (matching src/sessiondex/tokenize.py _CJK exactly).
func IsCJK(r rune) bool {
	if r < 0x2E80 {
		return false
	}
	return (r >= 0x2E80 && r <= 0x2EFF) ||
		(r >= 0x3000 && r <= 0x303F) ||
		(r >= 0x3040 && r <= 0x30FF) ||
		(r >= 0x3130 && r <= 0x318F) ||
		(r >= 0x31A0 && r <= 0x31FF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0xAC00 && r <= 0xD7AF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFE30 && r <= 0xFE4F) ||
		(r >= 0xFF00 && r <= 0xFFEF) ||
		(r >= 0x20000 && r <= 0x2A6DF) ||
		(r >= 0x2A700 && r <= 0x2EBE0)
}

func isLatinWordRune(r rune) bool {
	return (r >= 'A' && r <= 'Z') ||
		(r >= 'a' && r <= 'z') ||
		(r >= '0' && r <= '9') ||
		r == '_'
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// NormalizeText normalizes non-ASCII text to Unicode NFC so macOS NFD
// filenames, Hangul, and kana match NFC queries.
func NormalizeText(text string) string {
	if text == "" || isASCII(text) {
		return text
	}
	return norm.NFC.String(text)
}

// Tokenize returns index tokens for text (lowercased ASCII words + CJK bigrams).
func Tokenize(text string) []string {
	text = NormalizeText(text)
	if text == "" {
		return nil
	}

	var tokens []string
	var latinBuf []byte
	var cjkRun []rune

	flushLatin := func() {
		if len(latinBuf) > 0 {
			tokens = append(tokens, string(latinBuf))
			latinBuf = latinBuf[:0]
		}
	}
	flushCJK := func() {
		n := len(cjkRun)
		if n == 0 {
			return
		}
		if n == 1 {
			tokens = append(tokens, string(cjkRun))
		} else {
			for i := 0; i < n-1; i++ {
				tokens = append(tokens, string(cjkRun[i:i+2]))
			}
		}
		cjkRun = cjkRun[:0]
	}

	for _, r := range text {
		if IsCJK(r) {
			flushLatin()
			cjkRun = append(cjkRun, r)
		} else if isLatinWordRune(r) {
			flushCJK()
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			latinBuf = append(latinBuf, byte(r))
		} else {
			flushLatin()
			flushCJK()
		}
	}
	flushLatin()
	flushCJK()
	return tokens
}

// IndexText returns the space-joined token stream stored in the FTS5
// contentless index column.
func IndexText(text string) string {
	tokens := Tokenize(text)
	if len(tokens) == 0 {
		return ""
	}
	return strings.Join(tokens, " ")
}

// NormalizeFields validates and normalizes FTS column names (accepting
// comma-separated entries and aliases such as "thinking" -> "reasoning").
func NormalizeFields(fields []string) ([]string, error) {
	if len(fields) == 0 {
		return nil, nil
	}
	var out []string
	seen := make(map[string]struct{}, len(FTSFields))
	for _, raw := range fields {
		for _, part := range strings.Split(raw, ",") {
			key := strings.ToLower(strings.TrimSpace(part))
			if key == "" {
				continue
			}
			mapped, ok := fieldAliases[key]
			if !ok {
				return nil, fmt.Errorf(
					"invalid search field %q; expected one of: %s",
					part,
					strings.Join(FTSFields, ", "),
				)
			}
			if _, exists := seen[mapped]; !exists {
				seen[mapped] = struct{}{}
				out = append(out, mapped)
			}
		}
	}
	return out, nil
}

// FTSTerms splits query into top-level search terms. Each term is either
// {Kind: "latin", Tokens: [word]} or {Kind: "cjk", Tokens: [bigrams...]}.
func FTSTerms(query string) []FTSTerm {
	query = NormalizeText(query)
	if query == "" {
		return nil
	}

	var terms []FTSTerm
	var latinBuf []byte
	var cjkRun []rune

	flushLatin := func() {
		if len(latinBuf) > 0 {
			terms = append(terms, FTSTerm{
				Kind:   TermKindLatin,
				Tokens: []string{string(latinBuf)},
			})
			latinBuf = latinBuf[:0]
		}
	}
	flushCJK := func() {
		n := len(cjkRun)
		if n == 0 {
			return
		}
		var bigrams []string
		if n == 1 {
			bigrams = []string{string(cjkRun)}
		} else {
			bigrams = make([]string, n-1)
			for i := 0; i < n-1; i++ {
				bigrams[i] = string(cjkRun[i : i+2])
			}
		}
		terms = append(terms, FTSTerm{
			Kind:   TermKindCJK,
			Tokens: bigrams,
		})
		cjkRun = cjkRun[:0]
	}

	for _, r := range query {
		if IsCJK(r) {
			flushLatin()
			cjkRun = append(cjkRun, r)
		} else if isLatinWordRune(r) {
			flushCJK()
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			latinBuf = append(latinBuf, byte(r))
		} else {
			flushLatin()
			flushCJK()
		}
	}
	flushLatin()
	flushCJK()
	return terms
}

// FTSTermExpr returns the FTS5 MATCH expression for one term. CJK bigrams form
// a phrase when adjacent is true (exact substring semantics), or are ANDed
// individually when adjacent is false.
func FTSTermExpr(term FTSTerm, adjacent bool) string {
	if term.Kind == TermKindCJK && !adjacent && len(term.Tokens) > 1 {
		parts := make([]string, len(term.Tokens))
		for i, tok := range term.Tokens {
			parts[i] = `"` + tok + `"`
		}
		return "(" + strings.Join(parts, " AND ") + ")"
	}
	return `"` + strings.Join(term.Tokens, " ") + `"`
}

// FTSTermLabel returns the human-readable original word or CJK run for a term.
func FTSTermLabel(term FTSTerm) string {
	if len(term.Tokens) == 0 {
		return ""
	}
	if term.Kind == TermKindLatin || len(term.Tokens) == 1 {
		return term.Tokens[0]
	}
	var b strings.Builder
	b.WriteString(term.Tokens[0])
	for _, bg := range term.Tokens[1:] {
		r, _ := utf8.DecodeLastRuneInString(bg)
		if r != utf8.RuneError || len(bg) > 0 {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// FTSScope wraps an FTS5 MATCH expression with a column filter when fields
// selects a proper subset of FTSFields.
func FTSScope(expr string, fields []string) (string, error) {
	if expr == "" {
		return "", nil
	}
	cols, err := NormalizeFields(fields)
	if err != nil {
		return "", err
	}
	if len(cols) > 0 && len(cols) < len(FTSFields) {
		var colSpec string
		if len(cols) == 1 {
			colSpec = cols[0]
		} else {
			colSpec = "{" + strings.Join(cols, " ") + "}"
		}
		return colSpec + " : (" + expr + ")", nil
	}
	return expr, nil
}

// FTSQuery builds the strict FTS5 MATCH expression: implicit AND of per-run
// phrases, optionally scoped to a subset of FTS columns.
func FTSQuery(query string, fields ...string) (string, error) {
	terms := FTSTerms(query)
	if len(terms) == 0 {
		return "", nil
	}
	parts := make([]string, len(terms))
	for i, t := range terms {
		parts[i] = FTSTermExpr(t, true)
	}
	return FTSScope(strings.Join(parts, " "), fields)
}

// FTSQueryLoose builds the relaxed FTS5 MATCH expression: terms are ANDed
// explicitly, and CJK bigrams do not have to be adjacent.
func FTSQueryLoose(query string, fields ...string) (string, error) {
	terms := FTSTerms(query)
	if len(terms) == 0 {
		return "", nil
	}
	parts := make([]string, len(terms))
	for i, t := range terms {
		parts[i] = FTSTermExpr(t, false)
	}
	return FTSScope(strings.Join(parts, " AND "), fields)
}

// FTSQueryAny builds the loosest FTS5 MATCH expression: OR across terms, each
// matched loosely (CJK bigrams ANDed, not necessarily adjacent).
func FTSQueryAny(query string, fields ...string) (string, error) {
	terms := FTSTerms(query)
	if len(terms) == 0 {
		return "", nil
	}
	parts := make([]string, len(terms))
	for i, t := range terms {
		parts[i] = FTSTermExpr(t, false)
	}
	return FTSScope(strings.Join(parts, " OR "), fields)
}
