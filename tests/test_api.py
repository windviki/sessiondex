"""REST API tests via TestClient."""
from __future__ import annotations

import pytest
from fastapi.testclient import TestClient

from sessiondex.api import create_app
from sessiondex.index import Index
from sessiondex.provider import build_providers
from sessiondex.scanner import scan


@pytest.fixture()
def client(cfg, built):
    index = Index(cfg.index_path)
    scan(index, cfg=cfg, providers=build_providers(cfg))
    index.close()
    app = create_app(cfg)
    return TestClient(app)


def test_health(client):
    r = client.get("/api/health")
    assert r.status_code == 200
    body = r.json()
    assert body["sessions"] >= 8
    assert len(body["agents"]) == 8


def test_search_endpoint_combinations(client):
    # agent + keyword + role
    r = client.get("/api/search", params={
        "q": "ch011", "agent": "zcode", "role": "assistant",
    })
    assert r.status_code == 200
    body = r.json()
    assert body["total"] == 1
    item = body["items"][0]
    assert item["agent"] == "zcode" and item["role"] == "assistant"
    assert item["session"]["cwd"] == "/home/user/zcode-work"

    # date filter excludes everything
    r = client.get("/api/search", params={
        "q": "ch011", "date_from": "2020-01-01", "date_to": "2020-01-02",
    })
    assert r.json()["total"] == 0

    # relative dates accepted
    r = client.get("/api/search", params={"date_from": "-30d", "limit": 3})
    assert r.status_code == 200

    # invalid date rejected
    r = client.get("/api/search", params={"date_from": "nope"})
    assert r.status_code == 422

    # tool filter
    r = client.get("/api/search", params={"tool": "EnterWorktree"})
    assert r.json()["items"][0]["agent"] == "qoder"


def test_sessions_endpoints(client, built):
    r = client.get("/api/sessions", params={"q": "ch011"})
    body = r.json()
    assert body["total"] >= 3

    sid = built["claude"]["session_id"]
    r = client.get(f"/api/sessions/claude/{sid}")
    assert r.status_code == 200
    assert r.json()["cwd"] == "/home/user/proj"

    r = client.get(f"/api/sessions/claude/{sid}/messages", params={"limit": 2})
    body = r.json()
    assert body["total"] == 7 and body["returned"] == 2

    r = client.get(f"/api/sessions/claude/{sid}/messages",
                   params={"role": "user"})
    assert all(m["role"] == "user" for m in r.json()["messages"])

    r = client.get("/api/sessions/claude/unknown")
    assert r.status_code == 404

    # around window
    r = client.get("/api/search", params={"q": "ch011", "agent": "claude"})
    msg_id = r.json()["items"][0]["id"]
    r = client.get(f"/api/sessions/claude/{sid}/messages",
                   params={"around": msg_id, "context": 1})
    body = r.json()
    assert 1 <= body["returned"] <= 3


def test_messages_read_endpoint(client):
    r = client.get("/api/search", params={"q": "构建失败"})
    loc = r.json()["items"][0]
    r = client.post("/api/messages/read", json={
        "agent": loc["agent"], "locator": loc["locator"],
    })
    assert r.status_code == 200
    assert "message" in r.json()


def test_agents_and_tools(client):
    assert len(client.get("/api/agents").json()) == 8
    tools = client.get("/api/tools", params={"agent": "kimi"}).json()
    assert {t["tool"] for t in tools} == {"Bash"}


def test_scan_endpoint_incremental(client):
    r = client.post("/api/scan")
    assert r.status_code == 200
    body = r.json()
    assert body["agents"]["claude"]["sources_scanned"] == 0  # nothing changed
    assert body["messages_indexed"] == 0


def test_scan_endpoint_async_returns_at_once(client):
    """``wait=false`` (what MCP refresh_index uses) starts the scan on a
    thread and returns immediately; health reports completion."""
    import time

    before = client.get("/api/health").json()["last_scan"]
    t0 = time.time()
    r = client.post("/api/scan", params={"wait": "false", "agent": "claude"})
    assert r.status_code == 200
    assert time.time() - t0 < 5
    assert r.json()["started"] is True and r.json()["already_running"] is False

    deadline = time.time() + 10
    while time.time() < deadline:
        h = client.get("/api/health").json()
        if not h["scanning"] and h["last_scan"] > before:
            break
        time.sleep(0.05)
    assert not h["scanning"] and h["last_scan"] > before

    # unknown agents are simply a no-op scope, not an error, and do not fake last_scan
    before_noop = client.get("/api/health").json()["last_scan"]
    r = client.post("/api/scan", params={"wait": "false", "agent": "nope"})
    assert r.status_code == 200 and r.json()["started"] is True
    assert r.json()["last_scan"] == before_noop
    deadline = time.time() + 5
    while time.time() < deadline:
        h = client.get("/api/health").json()
        if not h["scanning"]:
            break
        time.sleep(0.05)
    assert not h["scanning"] and h["last_scan"] == before_noop


def test_rest_search_export_v08_parity_params(client, built):
    """REST endpoints accept opt-in compact/relaxed/exclude_injected/include_usage
    without changing default Web UI responses."""
    sid = built["claude"]["session_id"]

    r = client.get("/api/search", params={"q": "ch011", "agent": "zcode", "compact": "true"})
    assert r.status_code == 200
    assert set(r.json()["items"][0]) == {"id", "agent", "session_id", "title", "role", "ts", "snippet"}

    r = client.get("/api/search", params={"q": "ch011 NOPE999", "agent": "zcode", "relaxed": "true"})
    assert r.status_code == 200
    body = r.json()
    assert body["relaxed"] == "any" and body["term_hits"]["ch011"] >= 1 and body["term_hits"]["nope999"] == 0

    r = client.get("/api/sessions", params={"q": "优惠券", "compact": "true"})
    assert r.status_code == 200 and "usage" not in r.json()["items"][0]

    r = client.get(f"/api/sessions/claude/{sid}/export", params={"format": "outline", "include_usage": "false"})
    assert r.status_code == 200 and "**Usage**" not in r.text

    r = client.get(f"/api/sessions/claude/{sid}/outline", params={"include_usage": "false"})
    assert r.status_code == 200 and r.json()["usage"] is None and r.json()["stats"] is None


def test_token_auth(built, cfg):
    import dataclasses

    index = Index(cfg.index_path)
    scan(index, cfg=cfg, providers=build_providers(cfg))
    index.close()
    protected = dataclasses.replace(cfg, token="s3cret")
    app = create_app(protected)
    c = TestClient(app)
    assert c.get("/api/agents").status_code == 401
    assert c.get("/api/health").status_code == 200
    ok = c.get("/api/agents", headers={"Authorization": "Bearer s3cret"})
    assert ok.status_code == 200


def test_export_endpoint_and_extended_filters(client, built):
    sid = built["claude"]["session_id"]

    # Markdown export with parts & prefix resolution
    r = client.get(f"/api/sessions/claude/{sid[:12]}/export", params={
        "format": "md", "parts": "full", "download": "true",
    })
    assert r.status_code == 200
    assert "text/markdown" in r.headers["content-type"]
    assert "attachment;" in r.headers["content-disposition"]
    assert "OUTFAR9d31" in r.text

    # Outline & JSONL export
    r = client.get(f"/api/sessions/auto/{sid[:12]}/export", params={"format": "outline"})
    assert r.status_code == 200 and "# Outline:" in r.text

    r = client.get(f"/api/sessions/claude/{sid}/export", params={"format": "jsonl", "parts": "dialogue"})
    assert r.status_code == 200
    assert len([ln for ln in r.text.splitlines() if ln.strip()]) == 5

    # Invalid format returns 422
    assert client.get(f"/api/sessions/claude/{sid}/export", params={"format": "nope"}).status_code == 422

    # Extended /api/search fields & /api/sessions tool filter & /api/models
    assert client.get("/api/search", params={"q": "OUTFAR9d31", "fields": "outputs"}).json()["total"] == 1
    assert client.get("/api/search", params={"q": "OUTFAR9d31", "fields": "text"}).json()["total"] == 0
    assert client.get("/api/sessions", params={"tool": "EnterWorktree"}).json()["total"] == 1
    assert any(m["model"] == "GLM-test-1" for m in client.get("/api/models").json())


def test_scan_interval_zero_does_not_start_bg_thread(built, cfg, monkeypatch):
    """Regression: scan_interval=0 (--no-scan) used to spawn the background scan thread."""
    import dataclasses
    import threading

    started = []
    real_start = threading.Thread.start

    def spy_start(self):
        if self.name == "sessiondex-scan":
            started.append(self.name)
        return real_start(self)

    monkeypatch.setattr(threading.Thread, "start", spy_start)
    disabled = dataclasses.replace(cfg, scan_interval=0)
    create_app(disabled, start_background_scan=True)
    assert started == []
