from sessiondex import tokenize


def test_tokenize_ascii_words():
    assert tokenize.tokenize("fix the ch011 bug") == ["fix", "the", "ch011", "bug"]


def test_tokenize_cjk_bigrams():
    # 4-char run -> 3 bigrams
    assert tokenize.tokenize("启动速度") == ["启动", "动速", "速度"]


def test_tokenize_cjk_single_char():
    assert tokenize.tokenize("好") == ["好"]


def test_tokenize_mixed():
    tokens = tokenize.tokenize("优化ch011模块")
    assert "优化" in tokens
    assert "ch011" in tokens
    assert "模块" in tokens


def test_index_text_roundtrip_query():
    text = "帮我优化 ch011 模块的启动速度"
    indexed = tokenize.index_text(text)
    query = tokenize.fts_query("ch011 启动")
    assert query == '"ch011" "启动"'
    assert "ch011" in indexed
    assert "启动" in indexed and "动速" in indexed and "速度" in indexed


def test_fts_query_cjk_long_run():
    q = tokenize.fts_query("启动速度优化")
    assert q == '"启动 动速 速度 度优 优化"'


def test_fts_query_empty():
    assert tokenize.fts_query("") == ""
    assert tokenize.fts_query("   ") == ""


def test_fts_terms_split_words_and_cjk_runs():
    terms = tokenize.fts_terms("优化ch011模块的启动速度")
    assert terms == [
        ("cjk", ["优化"]),
        ("latin", ["ch011"]),
        ("cjk", ["模块", "块的", "的启", "启动", "动速", "速度"]),
    ]
    assert [tokenize.fts_term_label(t) for t in terms] == ["优化", "ch011", "模块的启动速度"]


def test_relaxed_query_variants():
    q = "启动速度优化 ch011"
    # strict: AND of phrase bigrams (exact substring semantics)
    assert tokenize.fts_query(q) == '"启动 动速 速度 度优 优化" "ch011"'
    # loose: same bigrams, no adjacency (FTS5 needs explicit ANDs before groups)
    assert tokenize.fts_query_loose(q) == '("启动" AND "动速" AND "速度" AND "度优" AND "优化") AND "ch011"'
    # any: OR of loosely matched terms
    assert tokenize.fts_query_any(q) == '("启动" AND "动速" AND "速度" AND "度优" AND "优化") OR "ch011"'
    # field scoping wraps every variant the same way
    assert tokenize.fts_query_loose(q, ["text"]) == 'text : (("启动" AND "动速" AND "速度" AND "度优" AND "优化") AND "ch011")'
    # single-char runs stay single tokens; loose only differs by explicit ANDs
    assert tokenize.fts_query("好 fix") == '"好" "fix"'
    assert tokenize.fts_query_loose("好 fix") == '"好" AND "fix"'
    assert tokenize.fts_query_any("") == "" and tokenize.fts_query_loose("  ") == ""
