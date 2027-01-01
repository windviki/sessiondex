package tokenize

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestTokenizeASCIIWords(t *testing.T) {
	got := Tokenize("fix the ch011 bug")
	want := []string{"fix", "the", "ch011", "bug"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Tokenize ASCII = %#v, want %#v", got, want)
	}
}

func TestTokenizeCJKBigram(t *testing.T) {
	// 4-char run -> 3 bigrams
	got := Tokenize("启动速度")
	want := []string{"启动", "动速", "速度"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Tokenize CJK = %#v, want %#v", got, want)
	}
}

func TestTokenizeCJKSingleChar(t *testing.T) {
	got := Tokenize("好")
	want := []string{"好"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Tokenize single CJK = %#v, want %#v", got, want)
	}
}

func TestTokenizeMixed(t *testing.T) {
	tokens := Tokenize("优化ch011模块")
	for _, want := range []string{"优化", "ch011", "模块"} {
		if !slices.Contains(tokens, want) {
			t.Fatalf("expected %q in %#v", want, tokens)
		}
	}
}

func TestIndexTextRoundtripQuery(t *testing.T) {
	text := "帮我优化 ch011 模块的启动速度"
	indexed := IndexText(text)
	query, err := FTSQuery("ch011 启动")
	if err != nil {
		t.Fatalf("FTSQuery error: %v", err)
	}
	if query != `"ch011" "启动"` {
		t.Fatalf("FTSQuery = %q, want %q", query, `"ch011" "启动"`)
	}
	for _, tok := range []string{"ch011", "启动", "动速", "速度"} {
		if !strings.Contains(indexed, tok) {
			t.Fatalf("expected %q in indexed %q", tok, indexed)
		}
	}
}

func TestFTSQueryCJKLongRun(t *testing.T) {
	q, err := FTSQuery("启动速度优化")
	if err != nil {
		t.Fatalf("FTSQuery error: %v", err)
	}
	want := `"启动 动速 速度 度优 优化"`
	if q != want {
		t.Fatalf("FTSQuery = %q, want %q", q, want)
	}
}

func TestFTSQueryEmpty(t *testing.T) {
	for _, in := range []string{"", "   "} {
		q, err := FTSQuery(in)
		if err != nil {
			t.Fatalf("FTSQuery(%q) error: %v", in, err)
		}
		if q != "" {
			t.Fatalf("FTSQuery(%q) = %q, want empty", in, q)
		}
	}
}

func TestFTSTermsSplitWordsAndCJKRruns(t *testing.T) {
	terms := FTSTerms("优化ch011模块的启动速度")
	want := []FTSTerm{
		{Kind: TermKindCJK, Tokens: []string{"优化"}},
		{Kind: TermKindLatin, Tokens: []string{"ch011"}},
		{Kind: TermKindCJK, Tokens: []string{"模块", "块的", "的启", "启动", "动速", "速度"}},
	}
	if !reflect.DeepEqual(terms, want) {
		t.Fatalf("FTSTerms = %#v, want %#v", terms, want)
	}
	labels := make([]string, len(terms))
	for i, term := range terms {
		labels[i] = FTSTermLabel(term)
	}
	wantLabels := []string{"优化", "ch011", "模块的启动速度"}
	if !reflect.DeepEqual(labels, wantLabels) {
		t.Fatalf("FTSTermLabel = %#v, want %#v", labels, wantLabels)
	}
}

func TestRelaxedQueryVariants(t *testing.T) {
	q := "启动速度优化 ch011"

	strict, err := FTSQuery(q)
	if err != nil {
		t.Fatalf("FTSQuery error: %v", err)
	}
	if strict != `"启动 动速 速度 度优 优化" "ch011"` {
		t.Fatalf("strict = %q", strict)
	}

	loose, err := FTSQueryLoose(q)
	if err != nil {
		t.Fatalf("FTSQueryLoose error: %v", err)
	}
	if loose != `("启动" AND "动速" AND "速度" AND "度优" AND "优化") AND "ch011"` {
		t.Fatalf("loose = %q", loose)
	}

	anyQ, err := FTSQueryAny(q)
	if err != nil {
		t.Fatalf("FTSQueryAny error: %v", err)
	}
	if anyQ != `("启动" AND "动速" AND "速度" AND "度优" AND "优化") OR "ch011"` {
		t.Fatalf("any = %q", anyQ)
	}

	scoped, err := FTSQueryLoose(q, "text")
	if err != nil {
		t.Fatalf("FTSQueryLoose scoped error: %v", err)
	}
	wantScoped := `text : (("启动" AND "动速" AND "速度" AND "度优" AND "优化") AND "ch011")`
	if scoped != wantScoped {
		t.Fatalf("scoped = %q, want %q", scoped, wantScoped)
	}

	strictSingle, err := FTSQuery("好 fix")
	if err != nil || strictSingle != `"好" "fix"` {
		t.Fatalf("FTSQuery single = %q, err = %v", strictSingle, err)
	}
	looseSingle, err := FTSQueryLoose("好 fix")
	if err != nil || looseSingle != `"好" AND "fix"` {
		t.Fatalf("FTSQueryLoose single = %q, err = %v", looseSingle, err)
	}

	anyEmpty, err := FTSQueryAny("")
	if err != nil || anyEmpty != "" {
		t.Fatalf("FTSQueryAny empty = %q, err = %v", anyEmpty, err)
	}
	looseEmpty, err := FTSQueryLoose("  ")
	if err != nil || looseEmpty != "" {
		t.Fatalf("FTSQueryLoose empty = %q, err = %v", looseEmpty, err)
	}
}

func TestNormalizeNFCAndExtendedCJK(t *testing.T) {
	// NFD Hangul ("한글" decomposed) must match NFC Hangul
	nfdHangul := "\u1112\u1161\u11ab\u1100\u1173\u11af"
	nfcHangul := "한글"
	if !reflect.DeepEqual(Tokenize(nfdHangul), Tokenize(nfcHangul)) {
		t.Fatalf("NFD Hangul %#v != NFC Hangul %#v", Tokenize(nfdHangul), Tokenize(nfcHangul))
	}

	// NFD Kana ("がっこう" with decomposed が = か + U+3099)
	nfdKana := "\u304b\u3099\u3063\u3053\u3046"
	nfcKana := "がっこう"
	if !reflect.DeepEqual(Tokenize(nfdKana), Tokenize(nfcKana)) {
		t.Fatalf("NFD Kana %#v != NFC Kana %#v", Tokenize(nfdKana), Tokenize(nfcKana))
	}

	// Supplementary plane CJK Extension B (4-byte UTF-8 runes)
	extB := "\U00020000\U00020001\U00020002"
	got := Tokenize(extB)
	want := []string{"\U00020000\U00020001", "\U00020001\U00020002"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Ext B Tokenize = %#v, want %#v", got, want)
	}
	terms := FTSTerms(extB)
	if len(terms) != 1 || FTSTermLabel(terms[0]) != extB {
		t.Fatalf("Ext B FTSTermLabel = %q, want %q", FTSTermLabel(terms[0]), extB)
	}
}

func TestNormalizeFieldsAndScope(t *testing.T) {
	cols, err := NormalizeFields([]string{"content, thinking", "tool", "body", "output"})
	if err != nil {
		t.Fatalf("NormalizeFields error: %v", err)
	}
	want := []string{"text", "reasoning", "tools", "outputs"}
	if !reflect.DeepEqual(cols, want) {
		t.Fatalf("NormalizeFields = %#v, want %#v", cols, want)
	}

	// All 4 fields -> no column prefix
	qAll, err := FTSQuery("hello", "text,reasoning,tools,outputs")
	if err != nil || qAll != `"hello"` {
		t.Fatalf("FTSQuery all fields = %q, err = %v", qAll, err)
	}

	// Multiple subset fields -> {col1 col2} : (...)
	qMulti, err := FTSQuery("hello", "body", "think")
	if err != nil || qMulti != `{text reasoning} : ("hello")` {
		t.Fatalf("FTSQuery multi fields = %q, err = %v", qMulti, err)
	}

	// Invalid field -> error
	if _, err := NormalizeFields([]string{"bogus"}); err == nil {
		t.Fatal("expected error for invalid field")
	}
	if _, err := FTSQuery("hello", "bogus"); err == nil {
		t.Fatal("expected error for invalid field in FTSQuery")
	}
	// Empty query short-circuits before field validation (matches Python)
	if q, err := FTSQuery("   ", "bogus"); err != nil || q != "" {
		t.Fatalf("empty query should short-circuit: q=%q err=%v", q, err)
	}
}

func TestPythonOracleParityCases(t *testing.T) {
	cases := []struct {
		in    string
		idx   string
		q     string
		loose string
		anyQ  string
	}{
		{
			in:    "Hello_World123! Foo-Bar/baz.py",
			idx:   "hello_world123 foo bar baz py",
			q:     `"hello_world123" "foo" "bar" "baz" "py"`,
			loose: `"hello_world123" AND "foo" AND "bar" AND "baz" AND "py"`,
			anyQ:  `"hello_world123" OR "foo" OR "bar" OR "baz" OR "py"`,
		},
		{
			in:    "日本語とEnglish_42と한국어",
			idx:   "日本 本語 語と english_42 と한 한국 국어",
			q:     `"日本 本語 語と" "english_42" "と한 한국 국어"`,
			loose: `("日本" AND "本語" AND "語と") AND "english_42" AND ("と한" AND "한국" AND "국어")`,
			anyQ:  `("日本" AND "本語" AND "語と") OR "english_42" OR ("と한" AND "한국" AND "국어")`,
		},
		{
			in:    "foo（全角）bar「引用」",
			idx:   "foo （全 全角 角） bar 「引 引用 用」",
			q:     `"foo" "（全 全角 角）" "bar" "「引 引用 用」"`,
			loose: `"foo" AND ("（全" AND "全角" AND "角）") AND "bar" AND ("「引" AND "引用" AND "用」")`,
			anyQ:  `"foo" OR ("（全" AND "全角" AND "角）") OR "bar" OR ("「引" AND "引用" AND "用」")`,
		},
	}
	for _, tc := range cases {
		if got := IndexText(tc.in); got != tc.idx {
			t.Errorf("IndexText(%q) = %q, want %q", tc.in, got, tc.idx)
		}
		if got, err := FTSQuery(tc.in); err != nil || got != tc.q {
			t.Errorf("FTSQuery(%q) = (%q, %v), want %q", tc.in, got, err, tc.q)
		}
		if got, err := FTSQueryLoose(tc.in); err != nil || got != tc.loose {
			t.Errorf("FTSQueryLoose(%q) = (%q, %v), want %q", tc.in, got, err, tc.loose)
		}
		if got, err := FTSQueryAny(tc.in); err != nil || got != tc.anyQ {
			t.Errorf("FTSQueryAny(%q) = (%q, %v), want %q", tc.in, got, err, tc.anyQ)
		}
	}
}
