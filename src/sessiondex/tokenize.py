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


def fts_query(query: str, fields: list[str] | None = None) -> str:
    """Build an FTS5 MATCH expression: AND of per-run phrases, optionally
    scoped to a subset of FTS columns (``text``, ``reasoning``, ``tools``,
    ``outputs``)."""
    query = _normalize_text(query)
    cols = normalize_fields(fields)
    parts: list[str] = []
    pos = 0
    for m in _CJK_RUN.finditer(query):
        for word in _LATIN_RUN.findall(query[pos : m.start()]):
            parts.append(f'"{word.lower()}"')
        run = m.group()
        bigrams = [run] if len(run) == 1 else [run[i : i + 2] for i in range(len(run) - 1)]
        parts.append('"' + " ".join(bigrams) + '"')
        pos = m.end()
    for word in _LATIN_RUN.findall(query[pos:]):
        parts.append(f'"{word.lower()}"')
    expr = " ".join(parts)
    if not expr:
        return ""
    if cols and len(cols) < len(FTS_FIELDS):
        col_spec = cols[0] if len(cols) == 1 else "{" + " ".join(cols) + "}"
        return f"{col_spec} : ({expr})"
    return expr
