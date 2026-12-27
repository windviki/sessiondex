"""Local REST API & optional embedded Web UI over the sessiondex index.

All endpoints are read-only against agent storage; POST /api/scan only
updates the sessiondex index. Bind to 127.0.0.1 by default. Set
SESSIONDEX_TOKEN (or ``[server] token`` in config.toml) to require
``Authorization: Bearer <token>``.

The embedded Web UI is served at ``/`` unless disabled via ``[web] enabled = false``
in ``config.toml``, ``SESSIONDEX_WEB=0``, or ``sessiondex serve --no-web``.
"""
from __future__ import annotations

import hmac
import os
import threading
import time
from contextlib import asynccontextmanager, contextmanager
from pathlib import Path
from typing import Iterator, Optional
from urllib.parse import urlsplit

from fastapi import FastAPI, HTTPException, Query, Request, Response
from fastapi.responses import HTMLResponse

from . import __version__, exporter, reader, search as search_mod, service
from .config import (
    Config,
    default_config_path,
    inspect_config,
    load_config,
    update_config_values,
)
from .index import Index
from .scanner import scan

_WEB_INDEX_PATH = Path(__file__).resolve().parent / "web" / "index.html"


def _normalize_host_port(host_port: str, scheme: str) -> str:
    hp = host_port.strip().lower()
    if not hp:
        return ""
    if hp.startswith("["):
        end = hp.find("]")
        if end != -1:
            host = hp[1:end]
            rest = hp[end + 1 :]
            port = rest[1:] if rest.startswith(":") else ""
        else:
            return hp.strip("[]")
    elif hp.count(":") == 1:
        host, port = hp.split(":", 1)
    else:
        return hp
    if (scheme == "http" and port == "80") or (scheme == "https" and port == "443") or not port:
        return host
    if ":" in host:
        return f"[{host}]:{port}"
    return f"{host}:{port}"


def _valid_origin(request: Request) -> bool:
    """Defend mutating POST endpoints against cross-origin browser requests."""
    if request.headers.get("sec-fetch-site", "").strip().lower() == "same-origin":
        return True
    origin = request.headers.get("origin", "").strip()
    if not origin:
        return True
    try:
        parsed = urlsplit(origin)
    except ValueError:
        return False
    if not parsed.netloc or parsed.scheme not in ("http", "https"):
        return False
    hostname = (parsed.hostname or "").lower()
    if hostname in ("127.0.0.1", "localhost", "::1"):
        return True
    origin_hp = _normalize_host_port(parsed.netloc, parsed.scheme)
    req_host = request.headers.get("host", "").strip()
    if req_host and origin_hp == _normalize_host_port(req_host, parsed.scheme):
        return True
    xfh = request.headers.get("x-forwarded-host", "").strip()
    if xfh:
        first = xfh.split(",", 1)[0].strip()
        if first and origin_hp == _normalize_host_port(first, parsed.scheme):
            return True
    return False


def _token_matches(request: Request, token: str) -> bool:
    header = request.headers.get("authorization", "")
    if hmac.compare_digest(header, f"Bearer {token}"):
        return True
    alt = request.headers.get("x-sessiondex-token", "")
    if alt and hmac.compare_digest(alt, token):
        return True
    qtok = request.query_params.get("token", "")
    if qtok and hmac.compare_digest(qtok, token):
        return True
    return False


def _load_web_html() -> str:
    return _WEB_INDEX_PATH.read_text(encoding="utf-8")


def _parse_date_or_422(value: Optional[str], *, end: bool = False) -> Optional[int]:
    if value is None:
        return None
    try:
        return search_mod.parse_date(value, end=end)
    except ValueError as exc:
        raise HTTPException(status_code=422, detail=str(exc)) from None


def _csv(value: Optional[str]) -> list[str] | None:
    if not value:
        return None
    out = [x.strip() for x in value.split(",") if x.strip()]
    return out or None


def create_app(cfg: Config | None = None, start_background_scan: bool = False) -> FastAPI:
    cfg = cfg or load_config()

    # MCP over streamable-HTTP: the sub-app's session manager must be run in
    # the parent lifespan (mounted Starlette apps get no lifespan of their own).
    mcp_instance = None
    mcp_http = None
    try:
        from .mcp_server import build_mcp_http

        mcp_instance, mcp_http = build_mcp_http(cfg)
    except Exception:  # noqa: BLE001 - REST keeps working without MCP
        mcp_instance = None
        mcp_http = None

    idx = Index(cfg.index_path)
    idx_lock = threading.Lock()
    stop_event = threading.Event()
    state: dict = {"last_scan": None, "scanning": False, "last_scan_error": None}
    live = {
        "cache_miss_threshold": cfg.cache_miss_threshold,
        "autostart": cfg.autostart,
    }

    def _cfg_file_target() -> Path:
        return cfg.config_path or default_config_path()

    def _can_sync_service() -> bool:
        if os.environ.get("SESSIONDEX_NO_SERVICE_SYNC"):
            return False
        if os.environ.get("PYTEST_CURRENT_TEST") and not os.environ.get("SESSIONDEX_FAKE_HOME"):
            return False
        return True

    def _config_payload() -> dict:
        target = _cfg_file_target()
        info = inspect_config(target, include_secrets=False)
        eff_cfg = load_config(target) if target.is_file() else cfg
        info["service_status"] = service.autostart_status(eff_cfg)
        info["runtime"] = {
            "host": cfg.host,
            "port": cfg.port,
            "web_enabled": cfg.web_enabled,
            "scan_interval": cfg.scan_interval,
            "auth_required": bool(cfg.token),
            "cache_miss_threshold": live["cache_miss_threshold"],
            "autostart": live["autostart"],
        }
        return info

    @asynccontextmanager
    async def lifespan(_app):
        try:
            if mcp_instance is not None and hasattr(mcp_instance, "session_manager"):
                async with mcp_instance.session_manager.run():
                    yield
            else:
                yield
        finally:
            stop_event.set()
            with idx_lock:
                idx.close()

    app = FastAPI(
        title="sessiondex",
        version=__version__,
        description="Local full-text search & export over AI coding-agent session histories.",
        lifespan=lifespan,
    )

    @contextmanager
    def _dedicated_idx() -> Iterator[Index]:
        # Separate connection in WAL mode so long scans / disk reads never
        # contend with or corrupt concurrent SQL queries on ``idx``.
        conn_idx = Index(cfg.index_path)
        try:
            yield conn_idx
        finally:
            conn_idx.close()

    def _run_scan_locked(
        full: bool, prune: bool = False, only: Optional[list[str]] = None
    ) -> dict:
        """Run a scan assuming ``state['scanning']`` is already True."""
        try:
            with _dedicated_idx() as scan_idx:
                stats = scan(scan_idx, cfg=cfg, full=full, prune=prune, only=only)
                last_ms = int(scan_idx.get_meta("last_scan", "0") or 0) or None
            with idx_lock:
                state["last_scan"] = last_ms
                state["last_scan_error"] = None
            return stats.to_dict()
        except Exception as exc:
            with idx_lock:
                state["last_scan_error"] = str(exc)
            raise
        finally:
            with idx_lock:
                state["scanning"] = False

    def _do_scan(
        full: bool, prune: bool = False, only: Optional[list[str]] = None
    ) -> dict:
        with idx_lock:
            if state["scanning"]:
                raise HTTPException(409, "a scan is already running")
            state["scanning"] = True
            state["last_scan_error"] = None
        return _run_scan_locked(full, prune=prune, only=only)

    if start_background_scan and cfg.scan_interval > 0:

        def _bg_loop() -> None:
            while not stop_event.is_set():
                try:
                    with idx_lock:
                        busy = state["scanning"]
                    if not busy:
                        _do_scan(full=False)
                except Exception:  # noqa: BLE001 - keep the loop alive
                    pass
                stop_event.wait(max(cfg.scan_interval, 1))

        threading.Thread(target=_bg_loop, daemon=True, name="sessiondex-scan").start()

    @app.middleware("http")
    async def auth(request: Request, call_next):
        path = request.url.path
        is_health = path.startswith("/api/health")
        is_web_shell = cfg.web_enabled and path in ("/", "/index.html")
        if cfg.token and not is_health and not is_web_shell:
            if not _token_matches(request, cfg.token):
                return Response(status_code=401, content="unauthorized")
        return await call_next(request)

    if cfg.web_enabled:
        @app.get("/", include_in_schema=False)
        @app.get("/index.html", include_in_schema=False)
        def web_index() -> HTMLResponse:
            return HTMLResponse(
                content=_load_web_html(),
                headers={"Cache-Control": "no-cache"},
            )

    @app.get("/api/health")
    def health() -> dict:
        with idx_lock:
            st = idx.stats()
        st["version"] = __version__
        st["scanning"] = state["scanning"]
        if state["last_scan_error"]:
            st["last_scan_error"] = state["last_scan_error"]
        st["web_enabled"] = cfg.web_enabled
        st["auth_required"] = bool(cfg.token)
        st["autostart_enabled"] = live["autostart"]
        return st

    @app.get("/api/config")
    def get_config() -> dict:
        try:
            return _config_payload()
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None

    @app.put("/api/config")
    def put_config(request: Request, body: dict) -> dict:
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        if not isinstance(body, dict):
            raise HTTPException(422, "body must be a JSON object")
        updates: dict = {}
        unset_keys: list[str] = []
        if "key" in body:
            k = body.get("key")
            if not isinstance(k, str) or not k.strip():
                raise HTTPException(422, "key must be a non-empty string")
            if body.get("unset"):
                unset_keys.append(k)
            elif "value" in body:
                updates[k] = body["value"]
            else:
                raise HTTPException(422, "provide 'value' or 'unset': true with 'key'")
        if "updates" in body and body["updates"] is not None:
            if not isinstance(body["updates"], dict):
                raise HTTPException(422, "'updates' must be a JSON object")
            updates.update(body["updates"])
        if "unset" in body and isinstance(body["unset"], list):
            for k in body["unset"]:
                if not isinstance(k, str) or not k.strip():
                    raise HTTPException(422, "'unset' items must be non-empty strings")
                unset_keys.append(k)
        if not updates and not unset_keys:
            raise HTTPException(422, "no config updates or unset keys provided")

        target = _cfg_file_target()
        try:
            res = update_config_values(updates=updates, unset=unset_keys, config_path=target)
        except (KeyError, ValueError) as exc:
            raise HTTPException(422, str(exc)) from None

        fresh_cfg = load_config(target)
        live["cache_miss_threshold"] = fresh_cfg.cache_miss_threshold
        live["autostart"] = fresh_cfg.autostart

        sync_res = None
        if res["autostart_touched"] and _can_sync_service():
            # Never pass stop=True from the live HTTP handler so we don't kill ourselves mid-response
            sync_res = service.sync_autostart(fresh_cfg, start=False, stop=False)

        payload = _config_payload()
        return {
            "config_path": res["config_path"],
            "updated": res["updated"],
            "unset": res["unset"],
            "restart_required": res["restart_required"],
            "autostart_touched": res["autostart_touched"],
            "service_sync": sync_res,
            "config": payload,
        }

    @app.post("/api/service/sync")
    def sync_service_endpoint(request: Request, body: Optional[dict] = None) -> dict:
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        target = _cfg_file_target()
        if isinstance(body, dict) and "autostart" in body:
            try:
                update_config_values(
                    updates={"service.autostart": body["autostart"]},
                    config_path=target,
                )
            except (KeyError, ValueError) as exc:
                raise HTTPException(422, str(exc)) from None
        fresh_cfg = load_config(target) if target.is_file() else cfg
        live["autostart"] = fresh_cfg.autostart
        sync_res = (
            service.sync_autostart(fresh_cfg, start=False, stop=False)
            if _can_sync_service()
            else {
                **service.autostart_status(fresh_cfg),
                "action": "skipped",
                "note": "service sync disabled in test environment",
            }
        )
        return {
            "service_sync": sync_res,
            "config": _config_payload(),
        }

    @app.post("/api/scan")
    def trigger_scan(
        request: Request,
        full: bool = False,
        prune: bool = False,
        agent: Optional[str] = None,
        wait: bool = True,
    ) -> dict:
        """Run a scan. ``agent`` limits it to a comma-separated agent list.
        ``wait=false`` starts it on a background thread and returns at once
        (poll ``/api/health`` for ``scanning``/``last_scan``) — the form MCP
        ``refresh_index`` uses so it never exceeds a client's tool timeout."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        only = [a.strip() for a in (agent or "").split(",") if a.strip()] or None
        if wait:
            return _do_scan(full, prune=prune, only=only)
        with idx_lock:
            last_ms = int(idx.get_meta("last_scan", "0") or 0) or None
            if state["scanning"]:
                return {"started": False, "already_running": True, "last_scan": last_ms}
            # Mark scanning=True synchronously before spawning so any immediate
            # /api/health poll or concurrent trigger sees the scan in flight.
            state["scanning"] = True
            state["last_scan_error"] = None

        def _bg() -> None:
            try:
                _run_scan_locked(full, prune=prune, only=only)
            except Exception:  # noqa: BLE001 - recorded in state['last_scan_error']
                pass

        try:
            threading.Thread(target=_bg, daemon=True, name="sessiondex-scan-api").start()
        except Exception:
            with idx_lock:
                state["scanning"] = False
            raise
        return {"started": True, "already_running": False, "last_scan": last_ms}

    @app.get("/api/agents")
    def agents() -> list[dict]:
        with idx_lock:
            return search_mod.list_agents(idx)

    @app.get("/api/tools")
    def tools(agent: Optional[str] = None) -> list[dict]:
        with idx_lock:
            return search_mod.list_tools(idx, agent)

    @app.get("/api/models")
    def models(
        agent: Optional[str] = None,
        cwd: Optional[str] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
    ) -> list[dict]:
        with idx_lock:
            return search_mod.list_models(
                idx,
                agents=_csv(agent),
                cwd=cwd,
                ts_from=_parse_date_or_422(date_from),
                ts_to=_parse_date_or_422(date_to, end=True),
            )

    @app.get("/api/workspaces")
    def workspaces(
        agent: Optional[str] = None,
        subagent: Optional[bool] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        limit: int = Query(200, ge=1, le=1000),
    ) -> list[dict]:
        ts_from = _parse_date_or_422(date_from)
        ts_to = _parse_date_or_422(date_to, end=True)
        with idx_lock:
            return search_mod.list_workspaces(
                idx,
                agents=_csv(agent),
                subagent=subagent,
                ts_from=ts_from,
                ts_to=ts_to,
                limit=limit,
            )

    @app.get("/api/insights")
    def insights(
        agent: Optional[str] = None,
        cwd: Optional[str] = None,
        days: int = Query(90, ge=7, le=365),
    ) -> dict:
        with idx_lock:
            return search_mod.get_insights(
                idx,
                agents=_csv(agent),
                cwd=cwd,
                days=days,
            )

    @app.get("/api/search")
    def search(
        q: Optional[str] = None,
        agent: Optional[str] = Query(None, description="comma-separated agent names"),
        role: Optional[str] = Query(None, pattern="^(user|assistant)$"),
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        tool: Optional[str] = Query(None, description="comma-separated tool names"),
        model: Optional[str] = Query(None, description="comma-separated model ids or globs"),
        fields: Optional[str] = Query(
            None, description="comma-separated FTS fields: text, reasoning, tools, outputs"
        ),
        cwd: Optional[str] = None,
        session: Optional[str] = None,
        subagent: Optional[bool] = None,
        order: str = Query("bm25", pattern="^(bm25|ts)$"),
        prefer: Optional[str] = Query(
            None,
            description="rank these roles first without filtering: user, assistant",
        ),
        limit: int = Query(50, ge=1, le=500),
        offset: int = Query(0, ge=0),
        compact: bool = False,
        relaxed: bool = False,
        exclude_injected: bool = False,
    ) -> dict:
        ts_from = _parse_date_or_422(date_from)
        ts_to = _parse_date_or_422(date_to, end=True)
        try:
            with idx_lock:
                return search_mod.search_messages(
                    idx, q,
                    agents=_csv(agent),
                    roles=[role] if role else None,
                    ts_from=ts_from,
                    ts_to=ts_to,
                    tools=_csv(tool),
                    models=_csv(model),
                    fields=_csv(fields),
                    cwd=cwd, session_id=session, subagent=subagent,
                    order=order,
                    prefer=_csv(prefer),
                    limit=limit, offset=offset,
                    compact=compact,
                    fallback=relaxed,
                    exclude_injected=exclude_injected,
                )
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None

    @app.get("/api/sessions")
    def sessions(
        q: Optional[str] = None,
        agent: Optional[str] = None,
        role: Optional[str] = Query(None, pattern="^(user|assistant)$"),
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        tool: Optional[str] = Query(None, description="comma-separated tool names"),
        cwd: Optional[str] = None,
        cwd_exact: bool = False,
        session: Optional[str] = None,
        model: Optional[str] = Query(None, description="comma-separated model ids or globs"),
        fields: Optional[str] = Query(
            None, description="comma-separated FTS fields: text, reasoning, tools, outputs"
        ),
        subagent: Optional[bool] = None,
        order: Optional[str] = Query(None, pattern="^(bm25|ts|tokens|misses|cost)$"),
        prefer: Optional[str] = Query(None, description="user or assistant"),
        limit: int = Query(50, ge=1, le=500),
        offset: int = Query(0, ge=0),
        compact: bool = False,
        relaxed: bool = False,
        exclude_injected: bool = False,
    ) -> dict:
        ts_from = _parse_date_or_422(date_from)
        ts_to = _parse_date_or_422(date_to, end=True)
        try:
            with idx_lock:
                return search_mod.search_sessions(
                    idx, q,
                    agents=_csv(agent),
                    roles=[role] if role else None,
                    ts_from=ts_from,
                    ts_to=ts_to,
                    tools=_csv(tool),
                    cwd=cwd, cwd_exact=cwd_exact, session_id=session, subagent=subagent,
                    models=_csv(model),
                    fields=_csv(fields),
                    order=order,
                    prefer=_csv(prefer),
                    limit=limit, offset=offset,
                    compact=compact,
                    fallback=relaxed,
                    exclude_injected=exclude_injected,
                )
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None

    @app.get("/api/sessions/{agent}/{session_id}")
    def session_detail(agent: str, session_id: str) -> dict:
        with idx_lock:
            try:
                row = idx.resolve_session(agent, session_id)
            except ValueError as exc:
                raise HTTPException(422, str(exc)) from None
            if row is None:
                raise HTTPException(404, "session not found")
            matches = search_mod.search_sessions(
                idx, None, agents=[row["agent"]], session_id=row["session_id"], limit=1
            )
            stats = idx.session_usage_breakdown(
                int(row["id"]), cache_miss_threshold=live["cache_miss_threshold"]
            )
        detail = dict(row)
        detail.pop("id", None)
        detail["matched"] = matches["items"][0] if matches["items"] else None
        detail["stats"] = stats
        return detail

    @app.get("/api/sessions/{agent}/{session_id}/stats")
    def session_stats(
        agent: str,
        session_id: str,
        threshold: Optional[int] = Query(None, ge=0, description="override large cache miss fresh-token threshold"),
    ) -> dict:
        with idx_lock:
            try:
                row = idx.resolve_session(agent, session_id)
            except ValueError as exc:
                raise HTTPException(422, str(exc)) from None
            if row is None:
                raise HTTPException(404, "session not found")
            stats = idx.session_usage_breakdown(
                int(row["id"]),
                cache_miss_threshold=live["cache_miss_threshold"] if threshold is None else threshold,
            )
        return {
            "agent": row["agent"],
            "session_id": row["session_id"],
            "title": row.get("title") or "",
            "cwd": row.get("cwd") or "",
            "subagent": bool(row.get("subagent")),
            "parent_session_id": row.get("parent_session_id") or "",
            "msg_count": int(row.get("msg_count") or 0),
            "models": [m for m in str(row.get("models") or "").split(",") if m],
            **stats,
        }

    @app.get("/api/sessions/{agent}/{session_id}/outline")
    def session_outline(
        agent: str,
        session_id: str,
        strip_reminders: bool = True,
        preview_chars: int = Query(160, ge=20, le=500),
        include_usage: bool = True,
    ) -> dict:
        try:
            with _dedicated_idx() as req_idx:
                result = exporter.build_outline(
                    req_idx,
                    agent,
                    session_id,
                    strip_reminders=strip_reminders,
                    preview_chars=preview_chars,
                    include_usage=include_usage,
                    cfg=cfg,
                )
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if result is None:
            raise HTTPException(404, "session not found")
        return result

    @app.get("/api/sessions/{agent}/{session_id}/messages")
    def session_msgs(
        agent: str,
        session_id: str,
        role: Optional[str] = Query(None, pattern="^(user|assistant)$"),
        subagent: Optional[bool] = None,
        tool: Optional[str] = Query(None, description="comma-separated tool names"),
        grep: Optional[str] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        around: Optional[int] = Query(None, description="message id to center on"),
        context: int = Query(3, ge=0, le=100),
        start: Optional[int] = None,
        end: Optional[int] = None,
        tail: Optional[int] = Query(None, ge=1, le=1000),
        limit: int = Query(50, ge=1, le=1000),
        offset: int = Query(0, ge=0),
        parts: Optional[str] = Query(
            None, description="preset (dialogue|compact|standard|full|tools_only) or csv parts"
        ),
        max_text_chars: Optional[int] = Query(None, ge=0),
        max_thinking_chars: Optional[int] = Query(None, ge=0),
        max_tool_output_chars: Optional[int] = Query(None, ge=0),
        strip_reminders: bool = False,
        raw: bool = False,
    ) -> dict:
        ts_from = _parse_date_or_422(date_from)
        ts_to = _parse_date_or_422(date_to, end=True)
        eff_ctx = context if (around is not None or grep) else 0
        try:
            with _dedicated_idx() as req_idx:
                result = reader.session_messages(
                    req_idx, agent, session_id,
                    role=role, subagent=subagent, tools=_csv(tool), grep=grep,
                    ts_from=ts_from, ts_to=ts_to,
                    around_message_id=around, context=eff_ctx,
                    start=start, end=end, tail=tail,
                    limit=None if tail is not None else limit,
                    offset=offset, include_raw=raw,
                    parts=parts,
                    max_text_chars=max_text_chars,
                    max_thinking_chars=max_thinking_chars,
                    max_tool_output_chars=max_tool_output_chars,
                    strip_reminders=strip_reminders,
                    cfg=cfg,
                )
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if result is None:
            raise HTTPException(404, "session not found")
        return result

    @app.get("/api/sessions/{agent}/{session_id}/export")
    def session_export(
        agent: str,
        session_id: str,
        format: str = Query("markdown", description="markdown|text|json|jsonl|html|outline"),
        parts: Optional[str] = Query(
            None, description="preset (dialogue|compact|standard|full|tools_only|all) or csv parts"
        ),
        role: Optional[str] = Query(None, pattern="^(user|assistant)$"),
        subagent: Optional[bool] = None,
        tool: Optional[str] = Query(None, description="comma-separated tool names"),
        grep: Optional[str] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        around: Optional[int] = Query(None, description="message id to center on"),
        context: Optional[int] = Query(None, ge=0, le=100),
        start: Optional[int] = None,
        end: Optional[int] = None,
        tail: Optional[int] = Query(None, ge=1, le=5000),
        limit: Optional[int] = Query(None, ge=1, le=5000),
        offset: int = Query(0, ge=0),
        max_text_chars: Optional[int] = Query(None, ge=0),
        max_thinking_chars: Optional[int] = Query(None, ge=0),
        max_tool_output_chars: Optional[int] = Query(None, ge=0),
        strip_reminders: bool = False,
        keep_empty: bool = False,
        include_usage: bool = True,
        download: bool = False,
    ) -> Response:
        ts_from = _parse_date_or_422(date_from)
        ts_to = _parse_date_or_422(date_to, end=True)
        eff_ctx = context if context is not None else (3 if around is not None else 0)
        try:
            with _dedicated_idx() as req_idx:
                res = exporter.export_session(
                    req_idx, agent, session_id,
                    fmt=format,
                    parts=parts,
                    role=role, subagent=subagent, tools=_csv(tool), grep=grep,
                    ts_from=ts_from, ts_to=ts_to,
                    around_message_id=around, context=eff_ctx,
                    start=start, end=end, tail=tail,
                    offset=offset, limit=limit,
                    max_text_chars=max_text_chars,
                    max_thinking_chars=max_thinking_chars,
                    max_tool_output_chars=max_tool_output_chars,
                    strip_reminders=strip_reminders,
                    skip_empty=False if keep_empty else None,
                    include_usage=include_usage,
                    cfg=cfg,
                )
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if res is None:
            raise HTTPException(404, "session not found")
        headers = {
            "X-Sessiondex-Agent": str(res["agent"]),
            "X-Sessiondex-Session": str(res["session_id"]),
            "X-Sessiondex-Total": str(res["total"]),
            "X-Sessiondex-Returned": str(res["returned"]),
        }
        if download:
            ext = exporter.FORMAT_EXT.get(res["format"], ".txt")
            safe_id = "".join(c if c.isalnum() or c in "-_" else "_" for c in res["session_id"])
            headers["Content-Disposition"] = (
                f'attachment; filename="{res["agent"]}-{safe_id}{ext}"'
            )
        return Response(content=res["content"], media_type=res["mime_type"], headers=headers)

    @app.post("/api/messages/read")
    def read_message(request: Request, body: dict) -> dict:
        """Read the full original record for a locator from /api/search results."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        agent = body.get("agent")
        locator = body.get("locator")
        if not agent or not isinstance(locator, dict):
            raise HTTPException(422, "body must include agent and locator")
        try:
            return reader.read_raw(agent, locator, cfg=cfg)
        except (KeyError, OSError) as exc:
            raise HTTPException(404, f"cannot read original record: {exc}") from None

    try:  # mount the MCP streamable-http endpoint when available
        if mcp_http is not None:
            app.mount("/mcp", mcp_http)
    except Exception:  # noqa: BLE001 - REST works without MCP transport
        pass

    return app


def app_factory() -> FastAPI:
    """Uvicorn factory target (``uvicorn sessiondex.api:app_factory``)."""
    return create_app(load_config(), start_background_scan=True)
