"""Tokenization for the FTS5 index.

Strategy (CJK-aware, substring-friendly):

* ASCII/alphanumeric runs are lowercased and indexed as word tokens.
* CJK runs (Han, kana, hangul, CJK punctuation ranges) are indexed as all
  consecutive character bigrams (a 1-char run stays a single token). A phrase
  query over the bigrams of the query run then behaves like a substring match.

The same tokenizer runs at index time and query time, so mixed queries such
as ``搜索 ch011`` work as AND of ``"搜索"`` and ``"ch011"``.
"""
from __future__ import annotations

import re
import unicodedata

# Han + extensions, kana, hangul, CJK compat, fullwidth forms, CJK punctuation
_CJK = (
    "\u2e80-\u2eff\u3000-\u303f\u3040-\u30ff\u3130-\u318f\u31a0-\u31ff"
    "\u3400-\u4dbf\u4e00-\u9fff\uac00-\ud7af\uf900-\ufaff\ufe30-\ufe4f"
    "\uff00-\uffef\U00020000-\U0002a6df\U0002a700-\U0002ebe0"
)
_CJK_RUN = re.compile(f"[{_CJK}]+")
_LATIN_RUN = re.compile(r"[A-Za-z0-9_]+")


def _normalize_text(text: str) -> str:
    """Normalize non-ASCII text to NFC so macOS NFD filenames/Hangul/kana match NFC queries."""
    if not text or text.isascii():
        return text
    return unicodedata.normalize("NFC", text)


def tokenize(text: str) -> list[str]:
    """Return index tokens for *text* (words + CJK bigrams)."""
    text = _normalize_text(text)
    tokens: list[str] = []
    pos = 0
    for m in _CJK_RUN.finditer(text):
        tokens.extend(w.lower() for w in _LATIN_RUN.findall(text[pos : m.start()]))
        run = m.group()
        if len(run) == 1:
            tokens.append(run)
        else:
            tokens.extend(run[i : i + 2] for i in range(len(run) - 1))
        pos = m.end()
    tokens.extend(w.lower() for w in _LATIN_RUN.findall(text[pos:]))
    return tokens


def index_text(text: str) -> str:
    """Space-joined token stream stored in the FTS5 external-content column."""
    return " ".join(tokenize(text))


FTS_FIELDS = ("text", "reasoning", "tools", "outputs")

_FIELD_ALIASES: dict[str, str] = {
    "text": "text",
    "content": "text",
    "body": "text",
    "reasoning": "reasoning",
    "thinking": "reasoning",
    "think": "reasoning",
    "tools": "tools",
    "tool": "tools",
    "outputs": "outputs",
    "output": "outputs",
    "tool_outputs": "outputs",
}


def normalize_fields(fields: list[str] | None) -> list[str]:
    """Validate and normalize FTS column names (accepts comma-separated entries
    and common aliases like ``thinking`` -> ``reasoning``)."""
    if not fields:
        return []
    out: list[str] = []
    for raw in fields:
        for part in str(raw).split(","):
            key = part.strip().lower()
            if not key:
                continue
            mapped = _FIELD_ALIASES.get(key)
            if mapped is None:
                raise ValueError(
                    f"invalid search field {part!r}; expected one of: {', '.join(FTS_FIELDS)}"
                )
            if mapped not in out:
                out.append(mapped)
    return out


def fts_terms(query: str) -> list[tuple[str, list[str]]]:
    """Split *query* into top-level search terms.

    Each term is ``(kind, tokens)``: ``("latin", [word])`` for an ASCII word
    run, ``("cjk", [bigrams...])`` for a CJK run (bigrams in phrase order; a
    1-char run stays a single token). Terms are what the strict query ANDs
    together, and what the relaxed variants loosen individually.
    """
    query = _normalize_text(query)
    terms: list[tuple[str, list[str]]] = []
    pos = 0
    for m in _CJK_RUN.finditer(query):
        for word in _LATIN_RUN.findall(query[pos : m.start()]):
            terms.append(("latin", [word.lower()]))
        run = m.group()
        bigrams = [run] if len(run) == 1 else [run[i : i + 2] for i in range(len(run) - 1)]
        terms.append(("cjk", bigrams))
        pos = m.end()
    for word in _LATIN_RUN.findall(query[pos:]):
        terms.append(("latin", [word.lower()]))
    return terms


def fts_term_expr(term: tuple[str, list[str]], *, adjacent: bool = True) -> str:
    """MATCH expression for one term. CJK bigrams form a phrase when
    *adjacent* (exact substring semantics) or are merely ANDed otherwise."""
    kind, tokens = term
    if kind == "cjk" and not adjacent and len(tokens) > 1:
        return "(" + " AND ".join(f'"{t}"' for t in tokens) + ")"
    return '"' + " ".join(tokens) + '"'


def fts_term_label(term: tuple[str, list[str]]) -> str:
    """Human-readable form of a term (the original word or CJK run)."""
    kind, tokens = term
    if kind == "latin" or len(tokens) == 1:
        return tokens[0]
    return tokens[0] + "".join(bg[-1] for bg in tokens[1:])


def fts_scope(expr: str, fields: list[str] | None) -> str:
    if not expr:
        return ""
    cols = normalize_fields(fields)
    if cols and len(cols) < len(FTS_FIELDS):
        col_spec = cols[0] if len(cols) == 1 else "{" + " ".join(cols) + "}"
        return f"{col_spec} : ({expr})"
    return expr


def fts_query(query: str, fields: list[str] | None = None) -> str:
    """Build an FTS5 MATCH expression: AND of per-run phrases, optionally
    scoped to a subset of FTS columns (``text``, ``reasoning``, ``tools``,
    ``outputs``)."""
    terms = fts_terms(query)
    if not terms:
        return ""
    return fts_scope(" ".join(fts_term_expr(t) for t in terms), fields)


def fts_query_loose(query: str, fields: list[str] | None = None) -> str:
    """Relaxed variant: terms are still ANDed, but CJK bigrams no longer have
    to be adjacent, so ``宇宙深处`` also matches ``宇宙的深处``. (FTS5 rejects
    an implicit AND in front of a parenthesized group, so the ANDs are
    explicit here.)"""
    terms = fts_terms(query)
    if not terms:
        return ""
    return fts_scope(" AND ".join(fts_term_expr(t, adjacent=False) for t in terms), fields)


def fts_query_any(query: str, fields: list[str] | None = None) -> str:
    """Loosest variant: OR across terms, each term matched loosely (CJK
    bigrams ANDed, not necessarily adjacent) so a message that satisfies any
    single term surfaces."""
    terms = fts_terms(query)
    if not terms:
        return ""
    return fts_scope(" OR ".join(fts_term_expr(t, adjacent=False) for t in terms), fields)
