"""Tests for Wave 3B Web UI archive views, JS syntax/behavior, proxy safety, and docs."""
from __future__ import annotations

import dataclasses
import re
import shutil
import subprocess
import tempfile
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

from sessiondex.api import create_app
from sessiondex.index import Index
from sessiondex.provider import build_providers
from sessiondex.scanner import scan

REPO_ROOT = Path(__file__).resolve().parent.parent
WEB_INDEX = REPO_ROOT / "src" / "sessiondex" / "web" / "index.html"


def _extract_scripts(html: str) -> list[str]:
    return re.findall(r"<script[^>]*>([\s\S]*?)</script>", html)


@pytest.fixture(scope="module")
def web_html() -> str:
    assert WEB_INDEX.is_file()
    return WEB_INDEX.read_text(encoding="utf-8")


@pytest.fixture()
def web_client(cfg, built):
    index = Index(cfg.index_path)
    scan(index, cfg=cfg, providers=build_providers(cfg))
    index.close()
    app = create_app(dataclasses.replace(cfg, web_enabled=True))
    return TestClient(app)


# -- HTML structure, proxy safety, zero CDN, themes ---------------------------


def test_web_ui_zero_cdn_and_proxy_safe_relative_api_paths(web_html: str):
    # No external CDN URLs or remote <script>/<link> resources
    for forbidden in (
        "fonts.googleapis.com",
        "cdn.jsdelivr.net",
        "unpkg.com",
        "cdnjs.cloudflare.com",
        "ajax.googleapis.com",
    ):
        assert forbidden not in web_html

    assert not re.search(r'<script[^>]+src=["\']https?://', web_html, re.IGNORECASE)
    assert not re.search(r'<link[^>]+href=["\']https?://', web_html, re.IGNORECASE)

    # All API calls must use proxy-safe relative ./api/... paths (no bare "/api/..." fetches)
    scripts = "\n".join(_extract_scripts(web_html))
    assert not re.search(r'["\'`]/api/', scripts), "Found non-proxy-safe absolute /api/ path"
    assert "./api/archives" in scripts
    assert "./api/sessions/" in scripts
    assert "/artifacts" in scripts

    # Both dark and light theme blocks preserved
    assert '[data-theme="dark"]' in web_html
    assert '[data-theme="light"]' in web_html


def test_web_ui_archive_controls_badges_handlers_and_drawer(web_html: str):
    # 1. Storage filter controls in both search bar & sidebar
    assert 'id="storageSeg"' in web_html
    assert 'id="sbStorageSeg"' in web_html
    for val in ("all", "live", "archived"):
        assert f'data-storage="{val}"' in web_html

    # Storage query param wired into all relevant REST endpoints
    for endpoint in (
        "./api/sessions",
        "./api/search",
        "./api/workspaces",
        "./api/models",
        "./api/agents",
        "./api/tools",
        "./api/insights",
    ):
        assert endpoint in web_html
    assert "storage: S.storage" in web_html
    assert 'sp.set("storage", S.storage)' in web_html

    # 2. Visual badges on rows, search results & session header
    assert "renderArchiveBadges" in web_html
    assert "ARCHIVED" in web_html
    assert "OFFLINE" in web_html
    assert "arch-tag" in web_html
    assert "offline-tag" in web_html
    for field in ("archived_at", "source_host", "archive_mount", "archive_online"):
        assert field in web_html

    # 3. Archive-safe CLI command button + secondary restore button
    assert "function cliCommandFor(" in web_html
    assert "function restoreCommandFor(" in web_html
    assert "sessiondex archive restore" in web_html
    assert 'id="btnCopyRestoreCli"' in web_html

    # 4. Graceful Offline (503) & Relocated (410) notices
    assert "archive_offline" in web_html
    assert "session_relocated" in web_html
    assert "err.status === 503" in web_html
    assert "err.status === 410" in web_html
    assert "Archive Mount Offline" in web_html
    assert "Session Relocated" in web_html
    assert "dest_label" in web_html
    assert "moved_at" in web_html
    assert "root_path" in web_html

    # 5. Archived session artifacts / media drawer
    assert 'id="btnOpenArtifacts"' in web_html
    assert "openArtifactsDrawer" in web_html
    assert "art-preview-img" in web_html
    assert "isImageMime" in web_html
    assert "isTextMime" in web_html
    assert "data-art-dl" in web_html

    # 6. Settings modal Archive Mounts section
    assert "renderArchiveMountsSection" in web_html
    assert "./api/archives" in web_html
    assert "archive_dir" in web_html
    assert "live_sessions" in web_html
    assert "archived_sessions" in web_html
    assert "include_antigravity_db" in web_html
    assert "include_opencode_events" in web_html
    assert "include_kimi_server_events" in web_html
    assert "ONLINE" in web_html
    assert "OFFLINE" in web_html


def test_web_ui_script_tags_balanced_and_valid_js_syntax(web_html: str):
    open_tags = re.findall(r"<script\b[^>]*>", web_html, re.IGNORECASE)
    close_tags = re.findall(r"</script>", web_html, re.IGNORECASE)
    assert len(open_tags) == len(close_tags) >= 2

    scripts = _extract_scripts(web_html)
    assert len(scripts) == len(open_tags)
    assert all(s.strip() for s in scripts)

    node = shutil.which("node")
    if node:
        for i, block in enumerate(scripts):
            with tempfile.NamedTemporaryFile(
                "w", suffix=".js", encoding="utf-8", delete=False
            ) as fh:
                fh.write(block)
                tmp_path = Path(fh.name)
            try:
                proc = subprocess.run(
                    [node, "--check", str(tmp_path)],
                    capture_output=True,
                    text=True,
                    check=False,
                )
                assert proc.returncode == 0, (
                    f"node --check failed on <script> block #{i}:\n{proc.stderr}"
                )
            finally:
                tmp_path.unlink(missing_ok=True)


def test_web_ui_js_archive_helpers_behavior(web_html: str):
    """Run extracted archive helper functions under Node.js to verify runtime behavior."""
    node = shutil.which("node")
    if not node:
        pytest.skip("node not installed")

    main_script = _extract_scripts(web_html)[-1]

    # Extract standalone pure helper definitions from index.html and exercise them
    harness = r"""
const fs = require("fs");
const src = fs.readFileSync(process.argv[1], "utf8");

function grabFn(name) {
  const idx = src.indexOf(`function ${name}(`);
  if (idx === -1) throw new Error(`Missing function ${name}`);
  let depth = 0, started = false, end = idx;
  for (let i = idx; i < src.length; i++) {
    const ch = src[i];
    if (ch === "{") { depth++; started = true; }
    else if (ch === "}") { depth--; if (started && depth === 0) { end = i + 1; break; } }
  }
  return src.slice(idx, end);
}

const code = [
  `function getToken() { return ""; }`,
  grabFn("esc"),
  grabFn("fmtFullTs"),
  grabFn("fmtTimestamp"),
  grabFn("renderArchiveBadges"),
  grabFn("encodeArtifactKey"),
  grabFn("artifactUrl"),
  grabFn("isImageMime"),
  grabFn("isTextMime"),
  grabFn("archiveErrorMessage"),
  grabFn("renderArchiveNotice"),
  grabFn("cliCommandFor"),
  grabFn("restoreCommandFor"),
  `
  const assert = require("assert");

  // 1. Archive-safe CLI command: archived claude session MUST NOT emit claude --resume
  assert.strictEqual(cliCommandFor("claude", "sid-123", "live"), "claude --resume sid-123");
  assert.strictEqual(cliCommandFor("claude", "sid-123", "archive"), "sessiondex export claude sid-123");
  assert.strictEqual(cliCommandFor("zcode", "sess_1", "archive"), "sessiondex export zcode sess_1");
  assert.strictEqual(restoreCommandFor("claude", "sid-123"), "sessiondex archive restore claude sid-123");

  // 2. Visual badges for live, archived online, and archived offline
  assert.strictEqual(renderArchiveBadges({ storage: "live" }), "");
  const bOnline = renderArchiveBadges({
    storage: "archive",
    archived_at: 1798689600000,
    source_host: "cloud-01",
    archive_mount: "cold-hdd",
    archive_online: true,
  });
  assert(bOnline.includes("ARCHIVED"));
  assert(!bOnline.includes("OFFLINE"));
  assert(bOnline.includes("cloud-01"));
  assert(bOnline.includes("cold-hdd"));

  const bOffline = renderArchiveBadges({
    storage: "archive",
    archive_mount: "cold-hdd",
    archive_online: false,
  });
  assert(bOffline.includes("ARCHIVED"));
  assert(bOffline.includes("OFFLINE"));

  // 3. Offline 503 notice card
  const offErr = Object.assign(new Error("offline"), {
    status: 503,
    payload: {
      error: "archive_offline",
      mount_id: "cold-hdd-01",
      label: "Cold Drive",
      root_path: "/Volumes/ColdDrive/archive",
      relpath: "claude/2026/12/x.sdx",
    },
  });
  const offHtml = renderArchiveNotice(offErr, "claude", "sid-123", true);
  assert(offHtml.includes("Archive Mount Offline"));
  assert(offHtml.includes("Cold Drive"));
  assert(offHtml.includes("cold-hdd-01"));
  assert(offHtml.includes("/Volumes/ColdDrive/archive"));
  assert(offHtml.includes("btnRetrySession"));

  // 4. Relocated 410 notice card
  const relErr = Object.assign(new Error("gone"), {
    status: 410,
    payload: {
      error: "session_relocated",
      relocated: {
        dest_label: "local-pc",
        moved_at: 1798689600000,
        mount_id: "pc-ssd-1",
        message: "Relocated to local-pc",
      },
    },
  });
  const relHtml = renderArchiveNotice(relErr, "zcode", "sess_9", false);
  assert(relHtml.includes("Session Relocated"));
  assert(relHtml.includes("local-pc"));
  assert(relHtml.includes("2026-12-31"));

  // 5. Artifact key encoding, proxy-safe relative URL & MIME detection
  assert.strictEqual(encodeArtifactKey("brain/id/my shot.png"), "brain/id/my%20shot.png");
  assert.strictEqual(
    artifactUrl("antigravity", "00918bca", "brain/id/my shot.png", false),
    "./api/sessions/antigravity/00918bca/artifacts/brain/id/my%20shot.png"
  );
  assert.strictEqual(isImageMime("image/png"), true);
  assert.strictEqual(isImageMime("application/octet-stream"), false);
  assert.strictEqual(isTextMime("text/markdown; charset=utf-8", "notes.md"), true);
  assert.strictEqual(isTextMime("application/json", "state.json"), true);
  `
].join("\n\n");

eval(code);
"""
    with tempfile.NamedTemporaryFile(
        "w", suffix=".js", encoding="utf-8", delete=False
    ) as jsf:
        jsf.write(main_script)
        script_path = Path(jsf.name)
    try:
        proc = subprocess.run(
            [node, "-e", harness, str(script_path)],
            capture_output=True,
            text=True,
            check=False,
        )
        assert proc.returncode == 0, f"JS helper test failed:\n{proc.stderr}\n{proc.stdout}"
    finally:
        script_path.unlink(missing_ok=True)


def test_web_ui_served_over_http_contains_archive_views(web_client: TestClient):
    resp = web_client.get("/")
    assert resp.status_code == 200
    assert "text/html" in resp.headers["content-type"]
    html = resp.text
    assert 'id="storageSeg"' in html
    assert 'id="sbStorageSeg"' in html
    assert "./api/archives" in html
    assert "archive_offline" in html
    assert "session_relocated" in html
    assert "btnOpenArtifacts" in html
    assert "btnArchiveSession" in html
    assert "openArchiveSessionModal" in html
    assert "/archive-plan" in html
    assert "arcPurgeChk" in html
    assert "btnDeleteSession" in html
    assert "openDeleteSessionModal" in html
    assert "danger-solid" in html
    assert "danger-alert" in html
    assert "delAckChk" in html
    assert "/delete-plan" in html
    assert "btnVerifyArchive" in html
    assert "btnRestoreSession" in html
    assert "openRestoreSessionModal" in html
    assert "btnStorage" in html
    assert "openMaintenanceModal" in html
    assert 'id="batchBar"' in html
    assert "btnBatchDelete" in html
    assert "/api/sessions/batch/delete" in html
    assert "/api/maintenance/compact-index" in html


def test_docs_reflect_schema_v6_archive_and_provider_fixes():
    arch = (REPO_ROOT / "docs" / "architecture.md").read_text(encoding="utf-8")
    assert "SCHEMA_VERSION = 6" in arch
    assert "ArchiveProvider" in arch
    assert "archive_mounts" in arch
    assert "sdx/1" in arch
    assert "VACUUM" in arch

    formats = (REPO_ROOT / "docs" / "data-formats.md").read_text(encoding="utf-8")
    for token in (
        "inputOther",
        "inputCacheRead",
        "toolCallResults",
        "completionTokens",
        "code-server",
        "session.v3.jsonl.zstd",
        "parentSession",
        "tool-result",
        "session/title",
        "subagents",
        "time_deleted",
        "sequence",
        "sdx/1",
    ):
        assert token in formats, f"Missing {token!r} in docs/data-formats.md"

    api_doc = (REPO_ROOT / "docs" / "api.md").read_text(encoding="utf-8")
    for token in (
        "storage=all|live|archived",
        "GET /api/archives",
        "GET /api/sessions/{agent}/{session_id}/artifacts",
        "503",
        "archive_offline",
        "410",
        "session_relocated",
    ):
        assert token in api_doc, f"Missing {token!r} in docs/api.md"

    for readme_name in ("README.md", "README.zh-CN.md"):
        txt = (REPO_ROOT / readme_name).read_text(encoding="utf-8")
        assert "docs/proposals/2026-12-31-lossless-archive-design.md" in txt
        for cmd in ("archive plan", "archive run", "pack-transfer", "receive", "purge-cloud", "archive mounts"):
            assert cmd in txt, f"Missing {cmd!r} in {readme_name}"
