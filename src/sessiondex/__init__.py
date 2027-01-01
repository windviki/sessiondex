"""sessiondex: a local index, search, and lossless archive layer over AI coding-agent session histories.

By default it builds a compact SQLite FTS5 index of message text (truncated)
plus pointers back to original files/databases, reading full content on demand.
It also supports opt-in dual-layer lossless ``.sdx`` archiving for old sessions,
preserving unified search/read/export and verified Cloud-to-PC cold backup.
"""

__version__ = "0.10.0"

AGENTS = ("claude", "zcode", "kimi", "dsh", "qoder", "opencode", "antigravity", "copilot")
