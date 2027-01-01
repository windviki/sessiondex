package tokenize

import (
	"reflect"
	"testing"
)

func TestSpecialCharsAndFTS5OperatorsSafeEscaping(t *testing.T) {
	// FTS5 special characters (", *, -, :, ^, (, ), +) and reserved keywords
	// (AND, OR, NOT, NEAR) must never produce invalid FTS5 syntax.
	cases := []struct {
		query string
		strict string
		loose  string
		anyQ   string
	}{
		{
			query:  `AND OR NOT NEAR`,
			strict: `"and" "or" "not" "near"`,
			loose:  `"and" AND "or" AND "not" AND "near"`,
			anyQ:   `"and" OR "or" OR "not" OR "near"`,
		},
		{
			query:  `foo"bar*baz-qux:corge`,
			strict: `"foo" "bar" "baz" "qux" "corge"`,
			loose:  `"foo" AND "bar" AND "baz" AND "qux" AND "corge"`,
			anyQ:   `"foo" OR "bar" OR "baz" OR "qux" OR "corge"`,
		},
		{
			query:  `*** --- ::: """ () ^ +`,
			strict: "",
			loose:  "",
			anyQ:   "",
		},
		{
			query:  `NOT "启动速度"*:foo-bar`,
			strict: `"not" "启动 动速 速度" "foo" "bar"`,
			loose:  `"not" AND ("启动" AND "动速" AND "速度") AND "foo" AND "bar"`,
			anyQ:   `"not" OR ("启动" AND "动速" AND "速度") OR "foo" OR "bar"`,
		},
	}

	for _, tc := range cases {
		gotStrict, err := FTSQuery(tc.query)
		if err != nil || gotStrict != tc.strict {
			t.Errorf("FTSQuery(%q) = (%q, %v), want %q", tc.query, gotStrict, err, tc.strict)
		}
		gotLoose, err := FTSQueryLoose(tc.query)
		if err != nil || gotLoose != tc.loose {
			t.Errorf("FTSQueryLoose(%q) = (%q, %v), want %q", tc.query, gotLoose, err, tc.loose)
		}
		gotAny, err := FTSQueryAny(tc.query)
		if err != nil || gotAny != tc.anyQ {
			t.Errorf("FTSQueryAny(%q) = (%q, %v), want %q", tc.query, gotAny, err, tc.anyQ)
		}
	}
}

func TestAllCJKRangesAndNormalizationParity(t *testing.T) {
	// Representative runes inside every CJK range defined in Python tokenize.py _CJK.
	inRange := []rune{
		0x2E80, 0x2EFF, // CJK Radicals Supplement
		0x3000, 0x303F, // CJK Symbols and Punctuation
		0x3040, 0x30FF, // Hiragana + Katakana
		0x3130, 0x318F, // Hangul Compatibility Jamo
		0x31A0, 0x31FF, // Bopomofo Extended + CJK Strokes + Katakana Phonetic Ext
		0x3400, 0x4DBF, // CJK Unified Ideographs Extension A
		0x4E00, 0x9FFF, // CJK Unified Ideographs
		0xAC00, 0xD7AF, // Hangul Syllables
		0xF900, 0xFAFF, // CJK Compatibility Ideographs
		0xFE30, 0xFE4F, // CJK Compatibility Forms
		0xFF00, 0xFFEF, // Halfwidth and Fullwidth Forms
		0x20000, 0x2A6DF, // CJK Extension B
		0x2A700, 0x2EBE0, // CJK Extensions C, D, E, F
	}
	for _, r := range inRange {
		if !IsCJK(r) {
			t.Errorf("IsCJK(U+%04X) = false, want true", r)
		}
	}

	outOfRange := []rune{
		'A', 'z', '0', '_', 0x2E7F, 0x2F00, 0x312F, 0x3190, 0x3200,
		0x4DC0, 0xA000, 0xD7B0, 0xFB00, 0x1F600, 0x2A6E0, 0x2EBE1,
	}
	for _, r := range outOfRange {
		if IsCJK(r) {
			t.Errorf("IsCJK(U+%04X) = true, want false", r)
		}
	}

	// Extension C..F bigram roundtrip
	extCF := "\U0002A700\U0002B740\U0002EBE0"
	got := Tokenize(extCF)
	want := []string{"\U0002A700\U0002B740", "\U0002B740\U0002EBE0"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Ext C..F Tokenize = %#v, want %#v", got, want)
	}

	// macOS NFD parity: Korean, Japanese, and accented Latin ("Café")
	// Note: Latin accented é is non-ASCII and non-CJK, so both NFD & NFC split identically.
	nfdAccent := "Cafe\u0301"
	nfcAccent := "Caf\u00e9"
	if !reflect.DeepEqual(Tokenize(nfdAccent), Tokenize(nfcAccent)) {
		t.Fatalf("NFD accent %#v != NFC accent %#v", Tokenize(nfdAccent), Tokenize(nfcAccent))
	}
	if NormalizeText(nfdAccent) != nfcAccent {
		t.Fatalf("NormalizeText(%q) = %q, want %q", nfdAccent, NormalizeText(nfdAccent), nfcAccent)
	}
	if NormalizeText("") != "" || NormalizeText("plain-ascii") != "plain-ascii" {
		t.Fatalf("NormalizeText fast paths failed")
	}
}

func TestAllNormalizeFieldsAliasesAndEdgeCases(t *testing.T) {
	aliasMap := map[string]string{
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
	for alias, canonical := range aliasMap {
		cols, err := NormalizeFields([]string{"  " + alias + " , "})
		if err != nil || !reflect.DeepEqual(cols, []string{canonical}) {
			t.Fatalf("NormalizeFields(%q) = (%#v, %v), want [%q]", alias, cols, err, canonical)
		}
	}

	if cols, err := NormalizeFields(nil); err != nil || cols != nil {
		t.Fatalf("NormalizeFields(nil) = (%#v, %v)", cols, err)
	}
	if cols, err := NormalizeFields([]string{" , , "}); err != nil || len(cols) != 0 {
		t.Fatalf("NormalizeFields(blank) = (%#v, %v)", cols, err)
	}
	if scoped, err := FTSScope("", []string{"bogus"}); err != nil || scoped != "" {
		t.Fatalf("FTSScope empty expr should short-circuit: (%q, %v)", scoped, err)
	}
	if _, err := FTSScope(`"hi"`, []string{"bogus"}); err == nil {
		t.Fatal("FTSScope with invalid field should error")
	}
	if lbl := FTSTermLabel(FTSTerm{}); lbl != "" {
		t.Fatalf("empty FTSTermLabel = %q, want empty", lbl)
	}
	if got := Tokenize(""); got != nil {
		t.Fatalf("Tokenize empty = %#v, want nil", got)
	}
	if got := IndexText("   "); got != "" {
		t.Fatalf("IndexText blank = %q, want empty", got)
	}
	if got := FTSTerms(""); got != nil {
		t.Fatalf("FTSTerms empty = %#v, want nil", got)
	}
}
