"""Local REST API & optional embedded Web UI over the sessiondex index.

Most endpoints are read-only against agent storage; explicit opt-in write
endpoints (session archive/delete/restore/batch, maintenance cache-clean/dedup/compact,
``PUT /api/config``, ``POST /api/scan``) are protected by same-origin/loopback
CSRF checks and optional ``SESSIONDEX_TOKEN`` Bearer authentication. Bind to
127.0.0.1 by default.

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
from typing import Any, Iterator, Optional
from urllib.parse import unquote, urlsplit

import orjson
from fastapi import Body, FastAPI, HTTPException, Query, Request, Response
from fastapi.responses import HTMLResponse, JSONResponse

from . import __version__, exporter, reader, search as search_mod, service
from .archive import (
    ArchiveCorruptError,
    ArchiveError,
    ArchiveOfflineError,
    ArchiveProvider,
    ArchiveVerificationError,
    dedup_archives,
    read_ledger,
    read_manifest,
    resolve_bundle_path,
    verify_bundle,
)
from .archive.collectors import (
    ArchiveOptions,
    clean_caches,
    delete_sessions,
    get_archiver,
    plan_archive,
    plan_delete,
    restore_session,
    run_archive,
    scan_caches,
)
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


_SAFE_INLINE_MIMES: frozenset[str] = frozenset(
    {
        "text/plain",
        "text/markdown",
        "application/json",
        "application/x-ndjson",
        "application/yaml",
        "application/toml",
        "application/pdf",
    }
)


def _offline_response(
    exc: ArchiveOfflineError, idx: Index | None = None
) -> JSONResponse:
    mount_id = exc.mount_id
    label = exc.label
    root_path = exc.root_path
    relpath = exc.relpath
    detail = str(exc)
    if idx is not None and mount_id and (not root_path or not label or label == mount_id):
        try:
            mrow = idx.get_archive_mount(mount_id)
        except Exception:  # noqa: BLE001
            mrow = None
        if mrow:
            if not root_path and mrow.get("root_path"):
                root_path = str(mrow["root_path"])
            if (not label or label == mount_id) and mrow.get("label"):
                label = str(mrow["label"])
            if root_path and root_path not in detail:
                desc = label or mount_id or "unknown"
                target = f" ({relpath})" if relpath else ""
                detail = (
                    f"Archive mount '{desc}' at {root_path} is offline or unavailable{target}. "
                    "Attach/mount the archive volume and retry."
                )
    return JSONResponse(
        status_code=503,
        content={
            "detail": detail,
            "error": "archive_offline",
            "mount_id": mount_id,
            "label": label or mount_id,
            "root_path": root_path,
            "relpath": relpath,
        },
    )


def _not_found_or_relocated(
    cfg: Config, agent: str | None, session_id: str
) -> JSONResponse:
    stub = reader.check_relocated_session(cfg, agent, session_id)
    if stub is not None:
        return JSONResponse(
            status_code=410,
            content={
                "detail": stub["message"],
                "error": "session_relocated",
                "relocated": stub,
            },
        )
    raise HTTPException(404, "session not found")


def _norm_mount_path(path: Path | str) -> str:
    try:
        return str(Path(path).expanduser().resolve(strict=False))
    except OSError:
        return str(path)


def _merge_archive_mounts(cfg: Config, idx: Index) -> list[dict[str, Any]]:
    """Merge live-probed configured mounts with indexed ``archive_mounts`` session counts."""
    db_mounts = idx.list_archive_mounts()
    db_by_id = {m["mount_id"]: m for m in db_mounts}
    db_by_path: dict[str, dict[str, Any]] = {}
    for m in db_mounts:
        if m.get("root_path"):
            db_by_path[_norm_mount_path(m["root_path"])] = m

    seen_db_ids: set[str] = set()
    merged: list[dict[str, Any]] = []

    for probed in cfg.resolved_archive_mounts():
        db_row = db_by_id.get(probed.mount_id)
        if db_row is None and not probed.online:
            cand = db_by_path.get(_norm_mount_path(probed.root_path))
            if cand is not None and cand["mount_id"] not in seen_db_ids:
                db_row = cand

        eff_id = str(db_row["mount_id"]) if (db_row is not None and not probed.online) else probed.mount_id
        eff_label = (
            probed.label
            if probed.online
            else (str(db_row["label"]) if (db_row and db_row.get("label")) else probed.label)
        )
        if db_row is not None:
            seen_db_ids.add(str(db_row["mount_id"]))

        merged.append(
            {
                "mount_id": eff_id,
                "label": eff_label,
                "root_path": str(probed.root_path),
                "removable": bool(probed.removable),
                "primary": bool(probed.primary),
                "online": bool(probed.online),
                "last_seen_ts": int(db_row["last_seen_ts"]) if db_row else 0,
                "sessions": int(db_row["sessions"]) if db_row else 0,
            }
        )

    for db_row in db_mounts:
        mid = str(db_row["mount_id"])
        if mid in seen_db_ids:
            continue
        merged.append(
            {
                "mount_id": mid,
                "label": str(db_row.get("label") or ""),
                "root_path": str(db_row.get("root_path") or ""),
                "removable": bool(db_row.get("removable")),
                "primary": False,
                "online": False,
                "last_seen_ts": int(db_row.get("last_seen_ts") or 0),
                "sessions": int(db_row.get("sessions") or 0),
            }
        )

    merged.sort(
        key=lambda m: (
            0 if m.get("primary") else 1,
            0 if m.get("online") else 1,
            1 if m.get("removable") else 0,
            str(m.get("mount_id") or ""),
        )
    )
    return merged


def _artifact_content_disposition(
    artifact_key: str, mime: str, *, force_download: bool = False
) -> str:
    fname = Path(artifact_key).name or "artifact"
    safe_name = "".join(
        c if (c.isascii() and c.isprintable() and c not in '"\\/;') else "_"
        for c in fname
    ).strip() or "artifact"
    mime_base = mime.split(";", 1)[0].strip().lower()
    allow_inline = (
        not force_download
        and (
            (mime_base.startswith("image/") and mime_base != "image/svg+xml")
            or mime_base in _SAFE_INLINE_MIMES
        )
    )
    disp = "inline" if allow_inline else "attachment"
    return f'{disp}; filename="{safe_name}"'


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
        "archive_include_antigravity_db": cfg.archive_include_antigravity_db,
        "archive_include_opencode_events": cfg.archive_include_opencode_events,
        "archive_include_kimi_server_events": cfg.archive_include_kimi_server_events,
        "archive_compression_level": cfg.archive_compression_level,
        "archive_frame_target_kb": cfg.archive_frame_target_kb,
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
        full: bool,
        prune: bool = False,
        only: Optional[list[str]] = None,
        archive_only: bool = False,
    ) -> dict:
        """Run a scan assuming ``state['scanning']`` is already True."""
        try:
            with _dedicated_idx() as scan_idx:
                stats = scan(
                    scan_idx,
                    cfg=cfg,
                    full=full,
                    prune=prune,
                    only=only,
                    archive_only=archive_only,
                )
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
        full: bool,
        prune: bool = False,
        only: Optional[list[str]] = None,
        archive_only: bool = False,
    ) -> dict:
        with idx_lock:
            if state["scanning"]:
                raise HTTPException(409, "a scan is already running")
            state["scanning"] = True
            state["last_scan_error"] = None
        return _run_scan_locked(
            full, prune=prune, only=only, archive_only=archive_only
        )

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
        live["archive_include_antigravity_db"] = fresh_cfg.archive_include_antigravity_db
        live["archive_include_opencode_events"] = fresh_cfg.archive_include_opencode_events
        live["archive_include_kimi_server_events"] = fresh_cfg.archive_include_kimi_server_events
        live["archive_compression_level"] = fresh_cfg.archive_compression_level
        live["archive_frame_target_kb"] = fresh_cfg.archive_frame_target_kb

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
        archive_only: bool = Query(False),
        wait: bool = True,
    ) -> dict:
        """Run a scan. ``agent`` limits it to a comma-separated agent list.
        ``archive_only=true`` scans only configured `.sdx` archive mounts.
        ``wait=false`` starts it on a background thread and returns at once
        (poll ``/api/health`` for ``scanning``/``last_scan``) — the form MCP
        ``refresh_index`` uses so it never exceeds a client's tool timeout."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        only = [a.strip() for a in (agent or "").split(",") if a.strip()] or None
        if wait:
            return _do_scan(
                full, prune=prune, only=only, archive_only=archive_only
            )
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
                _run_scan_locked(
                    full, prune=prune, only=only, archive_only=archive_only
                )
            except Exception:  # noqa: BLE001 - recorded in state['last_scan_error']
                pass

        try:
            threading.Thread(target=_bg, daemon=True, name="sessiondex-scan-api").start()
        except Exception:
            with idx_lock:
                state["scanning"] = False
            raise
        return {"started": True, "already_running": False, "last_scan": last_ms}

    @app.get("/api/archives")
    def archives() -> dict:
        with idx_lock:
            st = idx.stats()
            mounts = _merge_archive_mounts(cfg, idx)
        return {
            "archive_dir": str(cfg.effective_archive_dir()),
            "mounts": mounts,
            "archived_sessions": int(st.get("archived_sessions") or 0),
            "live_sessions": int(st.get("live_sessions") or 0),
            "config": {
                "include_antigravity_db": live["archive_include_antigravity_db"],
                "include_opencode_events": live["archive_include_opencode_events"],
                "include_kimi_server_events": live["archive_include_kimi_server_events"],
                "compression_level": live["archive_compression_level"],
                "frame_target_kb": live["archive_frame_target_kb"],
            },
        }

    @app.get("/api/agents")
    def agents(
        storage: Optional[str] = Query(None, description="all | live | archived | archive"),
    ) -> list[dict]:
        try:
            with idx_lock:
                return search_mod.list_agents(idx, storage=storage)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None

    @app.get("/api/tools")
    def tools(
        agent: Optional[str] = None,
        storage: Optional[str] = Query(None, description="all | live | archived | archive"),
    ) -> list[dict]:
        try:
            with idx_lock:
                return search_mod.list_tools(idx, agent, storage=storage)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None

    @app.get("/api/models")
    def models(
        agent: Optional[str] = None,
        cwd: Optional[str] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        storage: Optional[str] = Query(None, description="all | live | archived | archive"),
    ) -> list[dict]:
        ts_from = _parse_date_or_422(date_from)
        ts_to = _parse_date_or_422(date_to, end=True)
        try:
            with idx_lock:
                return search_mod.list_models(
                    idx,
                    agents=_csv(agent),
                    cwd=cwd,
                    ts_from=ts_from,
                    ts_to=ts_to,
                    storage=storage,
                )
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None

    @app.get("/api/workspaces")
    def workspaces(
        agent: Optional[str] = None,
        subagent: Optional[bool] = None,
        date_from: Optional[str] = None,
        date_to: Optional[str] = None,
        storage: Optional[str] = Query(None, description="all | live | archived | archive"),
        limit: int = Query(200, ge=1, le=1000),
    ) -> list[dict]:
        ts_from = _parse_date_or_422(date_from)
        ts_to = _parse_date_or_422(date_to, end=True)
        try:
            with idx_lock:
                return search_mod.list_workspaces(
                    idx,
                    agents=_csv(agent),
                    subagent=subagent,
                    ts_from=ts_from,
                    ts_to=ts_to,
                    storage=storage,
                    limit=limit,
                )
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None

    @app.get("/api/insights")
    def insights(
        agent: Optional[str] = None,
        cwd: Optional[str] = None,
        days: int = Query(90, ge=7, le=365),
        storage: Optional[str] = Query(None, description="all | live | archived | archive"),
    ) -> dict:
        try:
            with idx_lock:
                return search_mod.get_insights(
                    idx,
                    agents=_csv(agent),
                    cwd=cwd,
                    days=days,
                    storage=storage,
                )
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None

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
        storage: Optional[str] = Query(None, description="all | live | archived | archive"),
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
                    storage=storage,
                    cfg=cfg,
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
        storage: Optional[str] = Query(None, description="all | live | archived | archive"),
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
                    storage=storage,
                    cfg=cfg,
                )
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None

    def _index_disk_bytes() -> int:
        total = 0
        for p in (
            cfg.index_path,
            cfg.index_path.with_name(cfg.index_path.name + "-wal"),
            cfg.index_path.with_name(cfg.index_path.name + "-shm"),
        ):
            try:
                if p.is_file():
                    total += int(p.stat().st_size)
            except OSError:
                pass
        return total

    def _build_api_archive_options(
        *,
        include_antigravity_db: Optional[bool] = None,
        include_opencode_events: Optional[bool] = None,
        include_kimi_server_events: Optional[bool] = None,
        active_grace: int = 300,
        force_online_sqlite: bool = False,
    ) -> ArchiveOptions:
        return ArchiveOptions(
            include_antigravity_db=(
                bool(include_antigravity_db)
                if include_antigravity_db is not None
                else bool(live["archive_include_antigravity_db"])
            ),
            include_opencode_events=(
                bool(include_opencode_events)
                if include_opencode_events is not None
                else bool(live["archive_include_opencode_events"])
            ),
            include_kimi_server_events=(
                bool(include_kimi_server_events)
                if include_kimi_server_events is not None
                else bool(live["archive_include_kimi_server_events"])
            ),
            compression_level=int(live["archive_compression_level"]),
            frame_target_kb=int(live["archive_frame_target_kb"]),
            active_grace_seconds=max(0, int(active_grace)),
            force_online_sqlite=bool(force_online_sqlite),
        )

    def _sqlite_note_for(agents_list: list[str], *, action: str = "archive") -> str:
        if not any(a in ("zcode", "opencode") for a in agents_list):
            return ""
        if action == "delete":
            return (
                "SQLite-backed agent (zcode/opencode): permanently deleting rows requires the "
                "agent process to be stopped for full disk reclamation (VACUUM INTO). If the "
                "agent is running, opt in to online row delete (deferred compaction)."
            )
        return (
            "SQLite-backed agent: purging live rows requires the agent process to be stopped "
            "for full disk reclamation (VACUUM INTO). If the agent is running, you can archive "
            "without purging or opt in to online row delete (deferred compaction)."
        )

    def _archive_defaults_dict() -> dict[str, Any]:
        return {
            "include_antigravity_db": bool(live["archive_include_antigravity_db"]),
            "include_opencode_events": bool(live["archive_include_opencode_events"]),
            "include_kimi_server_events": bool(live["archive_include_kimi_server_events"]),
            "compression_level": int(live["archive_compression_level"]),
            "frame_target_kb": int(live["archive_frame_target_kb"]),
        }

    def _parse_batch_session_refs(body: Any) -> list[tuple[Optional[str], str]]:
        if not isinstance(body, dict):
            raise HTTPException(422, "body must be a JSON object")
        raw_list = body.get("sessions")
        if not isinstance(raw_list, list) or not raw_list:
            raise HTTPException(422, "sessions must be a non-empty list of {agent, session_id}")
        if len(raw_list) > 500:
            raise HTTPException(422, "batch limited to at most 500 sessions per request")
        refs: list[tuple[Optional[str], str]] = []
        for entry in raw_list:
            if isinstance(entry, dict):
                ag = entry.get("agent")
                sid = str(entry.get("session_id") or "").strip()
                if not sid:
                    raise HTTPException(422, "each session entry requires non-empty session_id")
                refs.append((str(ag).strip().lower() if ag else None, sid))
            elif isinstance(entry, str) and entry.strip():
                raw_s = entry.strip()
                if "/" in raw_s:
                    ag_s, sid_s = raw_s.split("/", 1)
                    refs.append((ag_s.strip().lower() or None, sid_s.strip()))
                else:
                    refs.append((None, raw_s))
            else:
                raise HTTPException(422, "invalid session reference in sessions list")
        return refs

    def _parse_opt_bool(payload: dict[str, Any], key: str) -> Optional[bool]:
        val = payload.get(key)
        if val is None:
            return None
        if isinstance(val, bool):
            return val
        raise HTTPException(422, f"{key} must be a boolean")

    def _parse_active_grace(payload: dict[str, Any], default: int = 300) -> int:
        raw = payload.get("active_grace", default)
        try:
            return max(0, int(raw))
        except (TypeError, ValueError):
            raise HTTPException(422, "active_grace must be a non-negative integer") from None

    @app.post("/api/sessions/batch/archive-plan")
    def batch_archive_plan(request: Request, body: dict) -> Any:
        """Read-only preview for archiving multiple selected session trees in one batch."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        refs = _parse_batch_session_refs(body)
        opts = _build_api_archive_options(
            include_antigravity_db=_parse_opt_bool(body, "include_antigravity_db"),
            include_opencode_events=_parse_opt_bool(body, "include_opencode_events"),
            include_kimi_server_events=_parse_opt_bool(body, "include_kimi_server_events"),
            active_grace=_parse_active_grace(body),
        )
        live_by_agent: dict[str, list[str]] = {}
        already_archived: list[dict[str, Any]] = []
        not_found: list[dict[str, Any]] = []
        seen_resolved: set[tuple[str, str]] = set()

        with _dedicated_idx() as req_idx:
            for ag_hint, sid_hint in refs:
                try:
                    row = req_idx.resolve_session(ag_hint, sid_hint)
                except ValueError as exc:
                    raise HTTPException(422, str(exc)) from None
                if row is None:
                    not_found.append({"agent": ag_hint or "", "session_id": sid_hint})
                    continue
                ag = str(row["agent"])
                sid = str(row["session_id"])
                if (ag, sid) in seen_resolved:
                    continue
                seen_resolved.add((ag, sid))
                if str(row.get("storage") or "live") == "archive":
                    already_archived.append(
                        {"agent": ag, "session_id": sid, "title": str(row.get("title") or "")}
                    )
                else:
                    live_by_agent.setdefault(ag, []).append(sid)

        eligible_items: list[dict[str, Any]] = []
        skipped_active: list[dict[str, Any]] = []
        total_est = 0
        skipped_bytes = 0
        seen_roots: set[tuple[str, str]] = set()

        for ag, sids in sorted(live_by_agent.items()):
            try:
                p = plan_archive(
                    cfg,
                    agents=[ag],
                    session_ids=sids,
                    include_caches=False,
                    options=opts,
                )
            except (ValueError, KeyError, ArchiveError) as exc:
                raise HTTPException(422, str(exc)) from None
            for it in p.items:
                rk = (it.agent, it.root_session_id)
                if rk in seen_roots:
                    continue
                seen_roots.add(rk)
                eligible_items.append({**it.to_dict(), "tree_count": len(it.session_ids)})
                total_est += int(it.estimated_bytes)
            for it in p.skipped_active:
                rk = (it.agent, it.root_session_id)
                if rk in seen_roots:
                    continue
                seen_roots.add(rk)
                skipped_active.append({**it.to_dict(), "tree_count": len(it.session_ids)})
                skipped_bytes += int(it.estimated_bytes)

        agents_present = sorted({str(i["agent"]) for i in eligible_items})
        return {
            "items": eligible_items,
            "skipped_active": skipped_active,
            "already_archived": already_archived,
            "not_found": not_found,
            "tree_count": len(eligible_items),
            "session_count": sum(int(i.get("tree_count") or 1) for i in eligible_items),
            "total_estimated_bytes": total_est,
            "skipped_bytes": skipped_bytes,
            "agents": agents_present,
            "has_sqlite_agent": any(a in ("zcode", "opencode") for a in agents_present),
            "sqlite_note": _sqlite_note_for(agents_present, action="archive"),
            "archive_dir": str(cfg.effective_archive_dir()),
            "defaults": _archive_defaults_dict(),
        }

    @app.post("/api/sessions/batch/archive")
    def batch_archive_sessions(request: Request, body: dict) -> Any:
        """Archive multiple selected live session trees in one batched commit (single SQLite VACUUM)."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        refs = _parse_batch_session_refs(body)
        purge_source = bool(body.get("purge_source", False))
        force_online_sqlite = bool(body.get("force_online_sqlite", False))
        opts = _build_api_archive_options(
            include_antigravity_db=_parse_opt_bool(body, "include_antigravity_db"),
            include_opencode_events=_parse_opt_bool(body, "include_opencode_events"),
            include_kimi_server_events=_parse_opt_bool(body, "include_kimi_server_events"),
            active_grace=_parse_active_grace(body),
            force_online_sqlite=force_online_sqlite,
        )

        live_by_agent: dict[str, list[str]] = {}
        already_archived: list[dict[str, Any]] = []
        not_found: list[dict[str, Any]] = []
        seen_resolved: set[tuple[str, str]] = set()
        with _dedicated_idx() as req_idx:
            for ag_hint, sid_hint in refs:
                try:
                    row = req_idx.resolve_session(ag_hint, sid_hint)
                except ValueError as exc:
                    raise HTTPException(422, str(exc)) from None
                if row is None:
                    not_found.append({"agent": ag_hint or "", "session_id": sid_hint})
                    continue
                ag = str(row["agent"])
                sid = str(row["session_id"])
                if (ag, sid) in seen_resolved:
                    continue
                seen_resolved.add((ag, sid))
                if str(row.get("storage") or "live") == "archive":
                    already_archived.append({"agent": ag, "session_id": sid})
                else:
                    live_by_agent.setdefault(ag, []).append(sid)

        if not live_by_agent:
            return {
                "ok": True,
                "batch_id": "",
                "archived_count": 0,
                "purged_count": 0,
                "archived": [],
                "skipped_active": [],
                "already_archived": already_archived,
                "not_found": not_found,
                "purge_skipped": [],
                "failed": [],
                "source_bytes": 0,
                "bundle_bytes": 0,
                "saved_bytes": 0,
                "saved_pct": 0.0,
            }

        with idx_lock:
            if state["scanning"]:
                raise HTTPException(409, "a scan or archive job is already running; retry shortly")
            state["scanning"] = True
            state["last_scan_error"] = None

        try:
            from .archive.collectors.base import ArchivePlan

            combined_items = []
            combined_skipped = []
            seen_roots: set[tuple[str, str]] = set()
            for ag, sids in sorted(live_by_agent.items()):
                p = plan_archive(
                    cfg,
                    agents=[ag],
                    session_ids=sids,
                    include_caches=False,
                    options=opts,
                )
                for it in p.items:
                    rk = (it.agent, it.root_session_id)
                    if rk not in seen_roots:
                        seen_roots.add(rk)
                        combined_items.append(it)
                for it in p.skipped_active:
                    rk = (it.agent, it.root_session_id)
                    if rk not in seen_roots:
                        seen_roots.add(rk)
                        combined_skipped.append(it)

            combined_plan = ArchivePlan(
                items=combined_items,
                skipped_active=combined_skipped,
                cache_advisories=[],
                total_estimated_bytes=sum(i.estimated_bytes for i in combined_items),
                skipped_bytes=sum(i.estimated_bytes for i in combined_skipped),
            )
            dest_root = cfg.effective_archive_dir()
            res = run_archive(
                cfg,
                combined_plan,
                archive_root=dest_root,
                purge_source=purge_source,
                options=opts,
            )

            touched_agents = sorted(
                {str(a.get("agent")) for a in (res.get("archived") or []) if a.get("agent")}
            )
            did_purge = bool(purge_source and int(res.get("purged_count") or 0) > 0)
            if touched_agents:
                with _dedicated_idx() as scan_idx:
                    scan(
                        scan_idx,
                        cfg=cfg,
                        only=touched_agents,
                        prune=did_purge,
                        archive_only=not did_purge,
                    )
                    last_ms = int(scan_idx.get_meta("last_scan", "0") or 0) or None
                with idx_lock:
                    state["last_scan"] = last_ms
                    state["last_scan_error"] = None
        except HTTPException:
            raise
        except ArchiveError as exc:
            raise HTTPException(500, str(exc)) from None
        finally:
            with idx_lock:
                state["scanning"] = False

        src_b = int(res.get("total_source_bytes") or 0)
        bun_b = int(res.get("total_bundle_bytes") or 0)
        saved_b = max(0, src_b - bun_b)
        saved_pct = round((saved_b / src_b) * 100.0, 1) if src_b > 0 else 0.0
        plan_skipped = [
            {
                "agent": it.agent,
                "root_session_id": it.root_session_id,
                "reason": it.active_reason,
            }
            for it in combined_skipped
        ]
        return {
            "ok": True,
            "batch_id": str(res.get("batch_id") or ""),
            "archive_root": str(res.get("archive_root") or ""),
            "archived_count": int(res.get("archived_count") or 0),
            "purged_count": int(res.get("purged_count") or 0),
            "archived": list(res.get("archived") or []),
            "skipped_active": plan_skipped + list(res.get("skipped_active") or []),
            "already_archived": already_archived,
            "not_found": not_found,
            "purge_source": purge_source,
            "purge_skipped": list(res.get("purge_skipped") or []),
            "failed": list(res.get("failed") or []),
            "source_bytes": src_b,
            "bundle_bytes": bun_b,
            "saved_bytes": saved_b,
            "saved_pct": saved_pct,
        }

    @app.post("/api/sessions/batch/delete-plan")
    def batch_delete_plan(request: Request, body: dict) -> Any:
        """Read-only blast-radius preview for permanently deleting multiple selected sessions."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        refs = _parse_batch_session_refs(body)
        scope = str(body.get("scope") or "all")
        opts = _build_api_archive_options(active_grace=_parse_active_grace(body))

        by_agent: dict[str, list[str]] = {}
        not_found: list[dict[str, Any]] = []
        seen_resolved: set[tuple[str, str]] = set()

        with _dedicated_idx() as req_idx:
            for ag_hint, sid_hint in refs:
                try:
                    row = req_idx.resolve_session(ag_hint, sid_hint)
                except ValueError as exc:
                    raise HTTPException(422, str(exc)) from None
                if row is None:
                    not_found.append({"agent": ag_hint or "", "session_id": sid_hint})
                    continue
                ag = str(row["agent"])
                sid = str(row["session_id"])
                if (ag, sid) in seen_resolved:
                    continue
                seen_resolved.add((ag, sid))
                by_agent.setdefault(ag, []).append(sid)

            items_out: list[dict[str, Any]] = []
            skipped_out: list[dict[str, Any]] = []
            offline_out: list[dict[str, Any]] = []
            seen_roots: set[tuple[str, str]] = set()
            tot_live = 0
            tot_arch = 0
            skipped_b = 0
            eff_scope = "all"

            for ag, sids in sorted(by_agent.items()):
                try:
                    dp = plan_delete(
                        cfg,
                        agents=[ag],
                        session_ids=sids,
                        scope=scope,
                        idx=req_idx,
                        options=opts,
                    )
                except (ValueError, KeyError, ArchiveError) as exc:
                    raise HTTPException(422, str(exc)) from None
                eff_scope = dp.scope
                for it in dp.items:
                    rk = (it.agent, it.root_session_id)
                    if rk in seen_roots:
                        continue
                    seen_roots.add(rk)
                    items_out.append(it.to_dict())
                    if eff_scope in ("all", "live") and it.has_live:
                        tot_live += int(it.live_bytes)
                    if eff_scope in ("all", "archive") and it.has_archive:
                        tot_arch += int(it.archive_bytes)
                for it in dp.skipped_active:
                    rk = (it.agent, it.root_session_id)
                    if rk in seen_roots:
                        continue
                    seen_roots.add(rk)
                    skipped_out.append(it.to_dict())
                    skipped_b += int(it.live_bytes if eff_scope == "live" else it.total_bytes)
                for it in dp.offline_blocked:
                    rk = (it.agent, it.root_session_id)
                    if rk in seen_roots:
                        continue
                    seen_roots.add(rk)
                    offline_out.append(it.to_dict())

        agents_present = sorted({str(i["agent"]) for i in items_out if i.get("has_live")})
        return {
            "scope": eff_scope,
            "items": items_out,
            "skipped_active": skipped_out,
            "offline_blocked": offline_out,
            "not_found": not_found,
            "tree_count": len(items_out),
            "session_count": sum(int(i.get("tree_count") or 1) for i in items_out),
            "total_live_bytes": tot_live,
            "total_archive_bytes": tot_arch,
            "total_bytes": tot_live + tot_arch,
            "skipped_bytes": skipped_b,
            "has_dual_resident": any(bool(i.get("has_live") and i.get("has_archive")) for i in items_out),
            "has_live": any(bool(i.get("has_live")) for i in items_out),
            "has_archive": any(bool(i.get("has_archive")) for i in items_out),
            "has_sqlite_agent": any(a in ("zcode", "opencode") for a in agents_present),
            "sqlite_note": _sqlite_note_for(agents_present, action="delete"),
        }

    @app.post("/api/sessions/batch/delete")
    def batch_delete_sessions(request: Request, body: dict) -> Any:
        """Permanently delete multiple selected session trees in a single batched operation."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        refs = _parse_batch_session_refs(body)
        scope = str(body.get("scope") or "all")
        force_online_sqlite = bool(body.get("force_online_sqlite", False))
        compact_index = bool(body.get("compact_index", False))
        opts = _build_api_archive_options(
            active_grace=_parse_active_grace(body),
            force_online_sqlite=force_online_sqlite,
        )

        by_agent: dict[str, list[str]] = {}
        not_found: list[dict[str, Any]] = []
        seen_resolved: set[tuple[str, str]] = set()
        with _dedicated_idx() as req_idx:
            for ag_hint, sid_hint in refs:
                try:
                    row = req_idx.resolve_session(ag_hint, sid_hint)
                except ValueError as exc:
                    raise HTTPException(422, str(exc)) from None
                if row is None:
                    not_found.append({"agent": ag_hint or "", "session_id": sid_hint})
                    continue
                ag = str(row["agent"])
                sid = str(row["session_id"])
                if (ag, sid) in seen_resolved:
                    continue
                seen_resolved.add((ag, sid))
                by_agent.setdefault(ag, []).append(sid)

        if not by_agent:
            return {
                "ok": True,
                "scope": scope,
                "deleted_count": 0,
                "live_deleted_count": 0,
                "archive_deleted_count": 0,
                "stale_pruned_count": 0,
                "deleted": [],
                "reclaimed_live_bytes": 0,
                "reclaimed_archive_bytes": 0,
                "reclaimed_bytes": 0,
                "skipped_active": [],
                "offline_blocked": [],
                "not_found": not_found,
                "errors": [],
                "compacted_index": False,
            }

        with idx_lock:
            if state["scanning"]:
                raise HTTPException(409, "a scan or archive job is already running; retry shortly")
            state["scanning"] = True
            state["last_scan_error"] = None

        try:
            from .archive.collectors.base import DeletePlan

            with _dedicated_idx() as work_idx:
                combined_items = []
                combined_skipped = []
                combined_offline = []
                seen_roots: set[tuple[str, str]] = set()
                eff_scope = "all"
                for ag, sids in sorted(by_agent.items()):
                    try:
                        dp = plan_delete(
                            cfg,
                            agents=[ag],
                            session_ids=sids,
                            scope=scope,
                            idx=work_idx,
                            options=opts,
                        )
                    except ValueError as exc:
                        raise HTTPException(422, str(exc)) from None
                    eff_scope = dp.scope
                    for it in dp.items:
                        rk = (it.agent, it.root_session_id)
                        if rk not in seen_roots:
                            seen_roots.add(rk)
                            combined_items.append(it)
                    for it in dp.skipped_active:
                        rk = (it.agent, it.root_session_id)
                        if rk not in seen_roots:
                            seen_roots.add(rk)
                            combined_skipped.append(it)
                    for it in dp.offline_blocked:
                        rk = (it.agent, it.root_session_id)
                        if rk not in seen_roots:
                            seen_roots.add(rk)
                            combined_offline.append(it)

                merged_plan = DeletePlan(
                    scope=eff_scope,
                    items=combined_items,
                    skipped_active=combined_skipped,
                    offline_blocked=combined_offline,
                    total_live_bytes=sum(i.live_bytes for i in combined_items if i.has_live),
                    total_archive_bytes=sum(i.archive_bytes for i in combined_items if i.has_archive),
                    total_bytes=sum(i.total_bytes for i in combined_items),
                    skipped_bytes=sum(i.total_bytes for i in combined_skipped),
                )
                res = delete_sessions(cfg, merged_plan, options=opts, idx=work_idx)
                compacted = False
                if compact_index and int(res.get("deleted_count") or 0) > 0:
                    scan(work_idx, cfg=cfg, full=True)
                    compacted = True
                last_ms = int(work_idx.get_meta("last_scan", "0") or 0) or None
            with idx_lock:
                state["last_scan"] = last_ms
                state["last_scan_error"] = None
        except HTTPException:
            raise
        except ArchiveError as exc:
            raise HTTPException(500, str(exc)) from None
        finally:
            with idx_lock:
                state["scanning"] = False

        return {
            "ok": True,
            **res,
            "not_found": not_found,
            "compacted_index": compacted,
        }

    @app.get("/api/sessions/{agent}/{session_id}")
    def session_detail(agent: str, session_id: str) -> Any:
        with idx_lock:
            try:
                row = idx.resolve_session(agent, session_id)
            except ValueError as exc:
                raise HTTPException(422, str(exc)) from None
            if row is None:
                return _not_found_or_relocated(cfg, agent, session_id)
            matches = search_mod.search_sessions(
                idx, None, agents=[row["agent"]], session_id=row["session_id"], limit=1, cfg=cfg
            )
            stats = idx.session_usage_breakdown(
                int(row["id"]), cache_miss_threshold=live["cache_miss_threshold"]
            )
            arch_meta = reader._archive_session_meta(idx, row)
        detail = dict(row)
        detail.pop("id", None)
        detail.update(arch_meta)
        detail["matched"] = matches["items"][0] if matches["items"] else None
        detail["stats"] = stats
        return detail

    @app.get("/api/sessions/{agent}/{session_id}/stats")
    def session_stats(
        agent: str,
        session_id: str,
        threshold: Optional[int] = Query(None, ge=0, description="override large cache miss fresh-token threshold"),
    ) -> Any:
        with idx_lock:
            try:
                row = idx.resolve_session(agent, session_id)
            except ValueError as exc:
                raise HTTPException(422, str(exc)) from None
            if row is None:
                return _not_found_or_relocated(cfg, agent, session_id)
            stats = idx.session_usage_breakdown(
                int(row["id"]),
                cache_miss_threshold=live["cache_miss_threshold"] if threshold is None else threshold,
            )
            arch_meta = reader._archive_session_meta(idx, row)
        return {
            "agent": row["agent"],
            "session_id": row["session_id"],
            "title": row.get("title") or "",
            "cwd": row.get("cwd") or "",
            "subagent": bool(row.get("subagent")),
            "parent_session_id": row.get("parent_session_id") or "",
            "msg_count": int(row.get("msg_count") or 0),
            "models": [m for m in str(row.get("models") or "").split(",") if m],
            **arch_meta,
            **stats,
        }

    @app.get("/api/sessions/{agent}/{session_id}/outline")
    def session_outline(
        agent: str,
        session_id: str,
        strip_reminders: bool = True,
        preview_chars: int = Query(160, ge=20, le=500),
        include_usage: bool = True,
    ) -> Any:
        try:
            with _dedicated_idx() as req_idx:
                try:
                    result = exporter.build_outline(
                        req_idx,
                        agent,
                        session_id,
                        strip_reminders=strip_reminders,
                        preview_chars=preview_chars,
                        include_usage=include_usage,
                        cfg=cfg,
                    )
                except ArchiveOfflineError as exc:
                    return _offline_response(exc, idx=req_idx)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if result is None:
            return _not_found_or_relocated(cfg, agent, session_id)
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
    ) -> Any:
        ts_from = _parse_date_or_422(date_from)
        ts_to = _parse_date_or_422(date_to, end=True)
        eff_ctx = context if (around is not None or grep) else 0
        try:
            with _dedicated_idx() as req_idx:
                try:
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
                except ArchiveOfflineError as exc:
                    return _offline_response(exc, idx=req_idx)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if result is None:
            return _not_found_or_relocated(cfg, agent, session_id)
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
                try:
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
                except ArchiveOfflineError as exc:
                    return _offline_response(exc, idx=req_idx)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if res is None:
            return _not_found_or_relocated(cfg, agent, session_id)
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

    @app.get("/api/sessions/{agent}/{session_id}/artifacts")
    def session_artifacts(agent: str, session_id: str) -> Any:
        try:
            with _dedicated_idx() as req_idx:
                row = req_idx.resolve_session(agent, session_id)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if row is None:
            return _not_found_or_relocated(cfg, agent, session_id)
        storage = str(row.get("storage") or "live")
        if storage != "archive":
            return {
                "agent": str(row["agent"]),
                "session_id": str(row["session_id"]),
                "storage": "live",
                "artifacts": [],
            }
        meta = reader._meta_from_row(row)
        provider = ArchiveProvider(cfg.resolved_archive_mounts())
        try:
            raw_items = provider.list_artifacts(meta)
        except ArchiveOfflineError as exc:
            with idx_lock:
                return _offline_response(exc, idx=idx)
        except FileNotFoundError as exc:
            raise HTTPException(404, str(exc)) from None
        except ArchiveError as exc:
            raise HTTPException(500, str(exc)) from None
        artifacts = [
            {
                **item,
                "mime": item.get("mime_type", "application/octet-stream"),
            }
            for item in raw_items
        ]
        return {
            "agent": str(row["agent"]),
            "session_id": str(row["session_id"]),
            "storage": "archive",
            "artifacts": artifacts,
        }

    @app.get("/api/sessions/{agent}/{session_id}/artifacts/{artifact_key:path}")
    def session_artifact_content(
        request: Request,
        agent: str,
        session_id: str,
        artifact_key: str,
        download: bool = False,
    ) -> Response:
        try:
            with _dedicated_idx() as req_idx:
                row = req_idx.resolve_session(agent, session_id)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if row is None:
            return _not_found_or_relocated(cfg, agent, session_id)
        if str(row.get("storage") or "live") != "archive":
            raise HTTPException(404, "session is not archived")
        # Prefer single-unquoted raw_path suffix so literal '%' sequences (e.g.
        # '%20' or '%25' in filenames) are not double-decoded by ASGI/Starlette.
        eff_key = artifact_key
        raw_path_bytes = request.scope.get("raw_path")
        if raw_path_bytes:
            raw_str = raw_path_bytes.decode("latin1")
            marker = "/api/sessions/"
            pos = raw_str.find(marker)
            if pos != -1:
                segs = raw_str[pos + len(marker) :].split("/", 3)
                if len(segs) == 4 and segs[2] == "artifacts" and segs[3]:
                    eff_key = unquote(segs[3])
        meta = reader._meta_from_row(row)
        provider = ArchiveProvider(cfg.resolved_archive_mounts())
        try:
            try:
                data, mime = provider.read_artifact(meta, eff_key)
            except KeyError:
                if eff_key != artifact_key:
                    data, mime = provider.read_artifact(meta, artifact_key)
                    eff_key = artifact_key
                else:
                    raise
        except ArchiveOfflineError as exc:
            with idx_lock:
                return _offline_response(exc, idx=idx)
        except (KeyError, FileNotFoundError) as exc:
            raise HTTPException(404, f"artifact not found: {exc}") from None
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        except ArchiveError as exc:
            raise HTTPException(500, str(exc)) from None
        headers = {
            "X-Content-Type-Options": "nosniff",
            "Content-Disposition": _artifact_content_disposition(
                eff_key, mime, force_download=download
            ),
        }
        return Response(content=data, media_type=mime, headers=headers)

    @app.get("/api/sessions/{agent}/{session_id}/archive-plan")
    def session_archive_plan(
        agent: str,
        session_id: str,
        include_antigravity_db: Optional[bool] = Query(None),
        include_opencode_events: Optional[bool] = Query(None),
        include_kimi_server_events: Optional[bool] = Query(None),
        active_grace: int = Query(300, ge=0),
    ) -> Any:
        """Read-only preview for archiving a single session (and its owned tree)."""
        try:
            with _dedicated_idx() as req_idx:
                row = req_idx.resolve_session(agent, session_id)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if row is None:
            return _not_found_or_relocated(cfg, agent, session_id)

        resolved_agent = str(row["agent"])
        resolved_sid = str(row["session_id"])
        defaults = _archive_defaults_dict()
        is_sqlite = resolved_agent in ("zcode", "opencode")
        sqlite_note = _sqlite_note_for([resolved_agent], action="archive")

        if str(row.get("storage") or "live") == "archive":
            return {
                "agent": resolved_agent,
                "session_id": resolved_sid,
                "already_archived": True,
                "eligible": False,
                "active_reason": "",
                "item": None,
                "archive_dir": str(cfg.effective_archive_dir()),
                "defaults": defaults,
                "is_sqlite_agent": is_sqlite,
                "sqlite_note": sqlite_note,
            }

        opts = _build_api_archive_options(
            include_antigravity_db=include_antigravity_db,
            include_opencode_events=include_opencode_events,
            include_kimi_server_events=include_kimi_server_events,
            active_grace=active_grace,
        )
        try:
            plan = plan_archive(
                cfg,
                agents=[resolved_agent],
                session_ids=[resolved_sid],
                include_caches=False,
                options=opts,
            )
        except (ValueError, KeyError, ArchiveError) as exc:
            raise HTTPException(422, str(exc)) from None

        if plan.skipped_active:
            it = plan.skipped_active[0]
            return {
                "agent": resolved_agent,
                "session_id": resolved_sid,
                "already_archived": False,
                "eligible": False,
                "active_reason": it.active_reason,
                "item": {
                    **it.to_dict(),
                    "tree_count": len(it.session_ids),
                    "is_child_lookup": resolved_sid != it.root_session_id,
                },
                "archive_dir": str(cfg.effective_archive_dir()),
                "defaults": defaults,
                "is_sqlite_agent": is_sqlite,
                "sqlite_note": sqlite_note,
            }
        if not plan.items:
            raise HTTPException(
                404,
                f"live source files for {resolved_agent}/{resolved_sid} were not found on disk",
            )
        it = plan.items[0]
        return {
            "agent": resolved_agent,
            "session_id": resolved_sid,
            "already_archived": False,
            "eligible": True,
            "active_reason": "",
            "item": {
                **it.to_dict(),
                "tree_count": len(it.session_ids),
                "is_child_lookup": resolved_sid != it.root_session_id,
            },
            "archive_dir": str(cfg.effective_archive_dir()),
            "defaults": defaults,
            "is_sqlite_agent": is_sqlite,
            "sqlite_note": sqlite_note,
        }

    @app.post("/api/sessions/{agent}/{session_id}/archive")
    def archive_single_session(
        request: Request,
        agent: str,
        session_id: str,
        body: Optional[dict] = None,
    ) -> Any:
        """Archive a single live session tree into `.sdx`, optionally purging verified live sources."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        if body is not None and not isinstance(body, dict):
            raise HTTPException(422, "body must be a JSON object")
        payload = body or {}

        purge_source = bool(payload.get("purge_source", False))
        force_online_sqlite = bool(payload.get("force_online_sqlite", False))
        raw_grace = payload.get("active_grace", 300)
        try:
            active_grace = max(0, int(raw_grace))
        except (TypeError, ValueError):
            raise HTTPException(422, "active_grace must be a non-negative integer") from None

        def _opt_bool(key: str) -> Optional[bool]:
            val = payload.get(key)
            if val is None:
                return None
            if isinstance(val, bool):
                return val
            raise HTTPException(422, f"{key} must be a boolean")

        opts = _build_api_archive_options(
            include_antigravity_db=_opt_bool("include_antigravity_db"),
            include_opencode_events=_opt_bool("include_opencode_events"),
            include_kimi_server_events=_opt_bool("include_kimi_server_events"),
            active_grace=active_grace,
            force_online_sqlite=force_online_sqlite,
        )

        try:
            with _dedicated_idx() as req_idx:
                row = req_idx.resolve_session(agent, session_id)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if row is None:
            return _not_found_or_relocated(cfg, agent, session_id)

        resolved_agent = str(row["agent"])
        resolved_sid = str(row["session_id"])
        if str(row.get("storage") or "live") == "archive":
            return JSONResponse(
                status_code=409,
                content={
                    "detail": f"session {resolved_agent}/{resolved_sid} is already archived",
                    "error": "already_archived",
                    "agent": resolved_agent,
                    "session_id": resolved_sid,
                },
            )

        with idx_lock:
            if state["scanning"]:
                raise HTTPException(409, "a scan or archive job is already running; retry shortly")
            state["scanning"] = True
            state["last_scan_error"] = None

        try:
            plan = plan_archive(
                cfg,
                agents=[resolved_agent],
                session_ids=[resolved_sid],
                include_caches=False,
                options=opts,
            )
            if plan.skipped_active:
                it = plan.skipped_active[0]
                return JSONResponse(
                    status_code=409,
                    content={
                        "detail": f"session is currently active or locked: {it.active_reason}",
                        "error": "session_active",
                        "active_reason": it.active_reason,
                        "item": {**it.to_dict(), "tree_count": len(it.session_ids)},
                    },
                )
            if not plan.items:
                raise HTTPException(
                    404,
                    f"live source files for {resolved_agent}/{resolved_sid} were not found on disk",
                )

            dest_root = cfg.effective_archive_dir()
            res = run_archive(
                cfg,
                plan,
                archive_root=dest_root,
                purge_source=purge_source,
                options=opts,
            )
            if int(res.get("archived_count") or 0) <= 0:
                if res.get("skipped_active"):
                    sk = res["skipped_active"][0]
                    reason = str(sk.get("reason") or "session became active")
                    return JSONResponse(
                        status_code=409,
                        content={
                            "detail": f"session is currently active or locked: {reason}",
                            "error": "session_active",
                            "active_reason": reason,
                        },
                    )
                err_msg = (
                    str((res.get("failed") or [{}])[0].get("error") or "archive failed")
                )
                raise HTTPException(500, f"archive failed: {err_msg}")

            did_purge = bool(purge_source and int(res.get("purged_count") or 0) > 0)
            with _dedicated_idx() as scan_idx:
                scan(
                    scan_idx,
                    cfg=cfg,
                    only=[resolved_agent],
                    prune=did_purge,
                    archive_only=not did_purge,
                )
                last_ms = int(scan_idx.get_meta("last_scan", "0") or 0) or None
            with idx_lock:
                state["last_scan"] = last_ms
                state["last_scan_error"] = None
        except HTTPException:
            raise
        except ArchiveError as exc:
            raise HTTPException(500, str(exc)) from None
        finally:
            with idx_lock:
                state["scanning"] = False

        arc = (res.get("archived") or [{}])[0]
        src_b = int(res.get("total_source_bytes") or 0)
        bun_b = int(res.get("total_bundle_bytes") or 0)
        saved_b = max(0, src_b - bun_b)
        saved_pct = round((saved_b / src_b) * 100.0, 1) if src_b > 0 else 0.0

        return {
            "ok": True,
            "agent": resolved_agent,
            "session_id": resolved_sid,
            "root_session_id": str(arc.get("root_session_id") or resolved_sid),
            "session_ids": list(arc.get("session_ids") or [resolved_sid]),
            "tree_count": len(arc.get("session_ids") or [resolved_sid]),
            "batch_id": str(res.get("batch_id") or ""),
            "archive_id": str(arc.get("archive_id") or ""),
            "mount_id": str(res.get("mount_id") or ""),
            "relpath": str(arc.get("relpath") or ""),
            "archive_root": str(res.get("archive_root") or ""),
            "source_bytes": src_b,
            "bundle_bytes": bun_b,
            "saved_bytes": saved_b,
            "saved_pct": saved_pct,
            "purge_source": purge_source,
            "purged_count": int(res.get("purged_count") or 0),
            "purge_skipped": list(res.get("purge_skipped") or []),
            "purge_details": res.get("purge_details") or {},
            "failed": list(res.get("failed") or []),
            "storage": "archive",
        }

    # -- Single-session Delete, Verify & Restore -----------------------------

    def _resolve_archived_bundle_for_row(row: dict[str, Any]) -> tuple[Path, str, str]:
        mount_id = str(row.get("archive_mount") or "")
        relpath = str(row.get("archive_relpath") or "")
        mounts_by_id = {m.mount_id: m for m in cfg.resolved_archive_mounts()}
        bundle_path = resolve_bundle_path(mount_id, relpath, mounts_by_id)
        return bundle_path, mount_id, relpath

    @app.get("/api/sessions/{agent}/{session_id}/delete-plan")
    def session_delete_plan(
        agent: str,
        session_id: str,
        scope: str = Query("all", description="all | live | archive"),
        active_grace: int = Query(300, ge=0),
    ) -> Any:
        """Read-only blast-radius preview before permanently deleting a session tree."""
        try:
            with _dedicated_idx() as req_idx:
                row = req_idx.resolve_session(agent, session_id)
                if row is None:
                    return _not_found_or_relocated(cfg, agent, session_id)
                resolved_agent = str(row["agent"])
                resolved_sid = str(row["session_id"])
                opts = _build_api_archive_options(active_grace=active_grace)
                dp = plan_delete(
                    cfg,
                    agents=[resolved_agent],
                    session_ids=[resolved_sid],
                    scope=scope,
                    idx=req_idx,
                    options=opts,
                )
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        except (KeyError, ArchiveError) as exc:
            raise HTTPException(422, str(exc)) from None

        is_sqlite = resolved_agent in ("zcode", "opencode")
        sqlite_note = _sqlite_note_for([resolved_agent], action="delete")

        if dp.skipped_active:
            it = dp.skipped_active[0]
            return {
                "agent": resolved_agent,
                "session_id": resolved_sid,
                "scope": dp.scope,
                "eligible": False,
                "active_reason": it.active_reason,
                "archive_offline": it.archive_offline,
                "offline_mount": (
                    {
                        "mount_id": it.offline_mount_id,
                        "label": it.offline_mount_label,
                        "root_path": it.offline_mount_path,
                    }
                    if it.archive_offline
                    else None
                ),
                "stale_index_only": it.stale_index_only,
                "has_live": it.has_live,
                "live_bytes": it.live_bytes,
                "has_archive": it.has_archive,
                "archive_bytes": it.archive_bytes,
                "total_bytes": it.total_bytes,
                "is_sqlite_agent": is_sqlite,
                "sqlite_note": sqlite_note,
                "item": it.to_dict(),
            }
        if dp.offline_blocked:
            it = dp.offline_blocked[0]
            return {
                "agent": resolved_agent,
                "session_id": resolved_sid,
                "scope": dp.scope,
                "eligible": False,
                "active_reason": "",
                "archive_offline": True,
                "offline_mount": {
                    "mount_id": it.offline_mount_id,
                    "label": it.offline_mount_label,
                    "root_path": it.offline_mount_path,
                },
                "stale_index_only": False,
                "has_live": it.has_live,
                "live_bytes": it.live_bytes,
                "has_archive": True,
                "archive_bytes": it.archive_bytes,
                "total_bytes": it.total_bytes,
                "is_sqlite_agent": is_sqlite,
                "sqlite_note": sqlite_note,
                "item": it.to_dict(),
            }
        if not dp.items:
            raise HTTPException(
                404,
                f"no matching {dp.scope} storage found for {resolved_agent}/{resolved_sid}",
            )
        it = dp.items[0]
        return {
            "agent": resolved_agent,
            "session_id": resolved_sid,
            "scope": dp.scope,
            "eligible": True,
            "active_reason": "",
            "archive_offline": False,
            "offline_mount": None,
            "stale_index_only": it.stale_index_only,
            "has_live": it.has_live,
            "live_bytes": it.live_bytes,
            "has_archive": it.has_archive,
            "archive_bytes": it.archive_bytes,
            "total_bytes": dp.total_bytes,
            "is_sqlite_agent": is_sqlite,
            "sqlite_note": sqlite_note,
            "item": it.to_dict(),
        }

    def _execute_single_delete(
        request: Request,
        agent: str,
        session_id: str,
        *,
        scope: str,
        force_online_sqlite: bool,
        active_grace: int,
        compact_index: bool,
    ) -> Any:
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")

        opts = _build_api_archive_options(
            active_grace=active_grace,
            force_online_sqlite=force_online_sqlite,
        )

        try:
            with _dedicated_idx() as req_idx:
                row = req_idx.resolve_session(agent, session_id)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if row is None:
            return _not_found_or_relocated(cfg, agent, session_id)

        resolved_agent = str(row["agent"])
        resolved_sid = str(row["session_id"])

        with idx_lock:
            if state["scanning"]:
                raise HTTPException(409, "a scan or archive job is already running; retry shortly")
            state["scanning"] = True
            state["last_scan_error"] = None

        try:
            with _dedicated_idx() as work_idx:
                try:
                    dp = plan_delete(
                        cfg,
                        agents=[resolved_agent],
                        session_ids=[resolved_sid],
                        scope=scope,
                        idx=work_idx,
                        options=opts,
                    )
                except ValueError as exc:
                    raise HTTPException(422, str(exc)) from None

                if dp.skipped_active:
                    it = dp.skipped_active[0]
                    return JSONResponse(
                        status_code=409,
                        content={
                            "detail": f"session is currently active or locked: {it.active_reason}",
                            "error": "session_active",
                            "active_reason": it.active_reason,
                            "item": it.to_dict(),
                        },
                    )
                if dp.offline_blocked:
                    it = dp.offline_blocked[0]
                    return _offline_response(
                        ArchiveOfflineError(
                            mount_id=it.offline_mount_id,
                            label=it.offline_mount_label,
                            root_path=it.offline_mount_path,
                            relpath=str(row.get("archive_relpath") or ""),
                        ),
                        idx=work_idx,
                    )
                if not dp.items:
                    raise HTTPException(
                        404,
                        f"no matching {dp.scope} storage found for {resolved_agent}/{resolved_sid}",
                    )

                res = delete_sessions(cfg, dp, options=opts, idx=work_idx)
                if int(res.get("deleted_count") or 0) <= 0:
                    if res.get("skipped_active"):
                        sk = res["skipped_active"][0]
                        reason = str(sk.get("reason") or "session is currently active or locked")
                        return JSONResponse(
                            status_code=409,
                            content={
                                "detail": f"session is currently active or locked: {reason}",
                                "error": "session_active",
                                "active_reason": reason,
                            },
                        )
                    err_msg = str((res.get("errors") or [{}])[0].get("error") or "delete failed")
                    raise HTTPException(500, f"delete failed: {err_msg}")

                compacted = False
                if compact_index:
                    scan(work_idx, cfg=cfg, full=True)
                    compacted = True
                last_ms = int(work_idx.get_meta("last_scan", "0") or 0) or None
            with idx_lock:
                state["last_scan"] = last_ms
                state["last_scan_error"] = None
        except HTTPException:
            raise
        except ArchiveOfflineError as exc:
            with idx_lock:
                return _offline_response(exc, idx=idx)
        except ArchiveError as exc:
            raise HTTPException(500, str(exc)) from None
        finally:
            with idx_lock:
                state["scanning"] = False

        rec = (res.get("deleted") or [{}])[0]
        return {
            "ok": True,
            "agent": resolved_agent,
            "session_id": resolved_sid,
            "root_session_id": str(rec.get("root_session_id") or resolved_sid),
            "session_ids": list(rec.get("session_ids") or [resolved_sid]),
            "tree_count": int(rec.get("tree_count") or 1),
            "scope": str(res.get("scope") or scope),
            "live_deleted": bool(rec.get("live_deleted")),
            "archive_deleted": bool(rec.get("archive_deleted")),
            "stale_index_pruned": bool(rec.get("stale_index_pruned")),
            "surviving_storage": str(rec.get("surviving_storage") or "none"),
            "reclaimed_live_bytes": int(res.get("reclaimed_live_bytes") or 0),
            "reclaimed_archive_bytes": int(res.get("reclaimed_archive_bytes") or 0),
            "reclaimed_bytes": int(res.get("reclaimed_bytes") or 0),
            "deleted_bundles": list(rec.get("deleted_bundles") or []),
            "live_details": res.get("live_details") or {},
            "compacted_index": compacted,
            "compact_index_recommended": bool(res.get("compact_index_recommended")),
        }

    @app.delete("/api/sessions/{agent}/{session_id}")
    def delete_single_session(
        request: Request,
        agent: str,
        session_id: str,
        scope: Optional[str] = Query(None, description="all | live | archive"),
        force_online_sqlite: Optional[bool] = Query(None),
        active_grace: Optional[int] = Query(None, ge=0),
        compact_index: Optional[bool] = Query(None),
        body: Optional[dict] = Body(None),
    ) -> Any:
        """Permanently delete a single session tree (live, archive, or both)."""
        if body is not None and not isinstance(body, dict):
            raise HTTPException(422, "body must be a JSON object")
        payload = body or {}
        eff_scope = str(scope if scope is not None else payload.get("scope", "all"))
        eff_force = (
            bool(force_online_sqlite)
            if force_online_sqlite is not None
            else bool(payload.get("force_online_sqlite", False))
        )
        eff_grace = (
            int(active_grace)
            if active_grace is not None
            else _parse_active_grace(payload)
        )
        eff_compact = (
            bool(compact_index)
            if compact_index is not None
            else bool(payload.get("compact_index", False))
        )
        return _execute_single_delete(
            request,
            agent,
            session_id,
            scope=eff_scope,
            force_online_sqlite=eff_force,
            active_grace=eff_grace,
            compact_index=eff_compact,
        )

    @app.post("/api/sessions/{agent}/{session_id}/delete")
    def delete_single_session_post(
        request: Request,
        agent: str,
        session_id: str,
        body: Optional[dict] = None,
    ) -> Any:
        """POST alias for permanently deleting a single session tree."""
        if body is not None and not isinstance(body, dict):
            raise HTTPException(422, "body must be a JSON object")
        payload = body or {}
        return _execute_single_delete(
            request,
            agent,
            session_id,
            scope=str(payload.get("scope", "all")),
            force_online_sqlite=bool(payload.get("force_online_sqlite", False)),
            active_grace=_parse_active_grace(payload),
            compact_index=bool(payload.get("compact_index", False)),
        )

    @app.post("/api/sessions/{agent}/{session_id}/verify")
    def verify_archived_session(
        request: Request,
        agent: str,
        session_id: str,
        body: Optional[dict] = None,
    ) -> Any:
        """Run SHA-256 (and optional deep Zstd) verification on an archived session's `.sdx` bundle."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        if body is not None and not isinstance(body, dict):
            raise HTTPException(422, "body must be a JSON object")
        deep = bool((body or {}).get("deep", True))

        try:
            with _dedicated_idx() as req_idx:
                row = req_idx.resolve_session(agent, session_id)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if row is None:
            return _not_found_or_relocated(cfg, agent, session_id)

        resolved_agent = str(row["agent"])
        resolved_sid = str(row["session_id"])
        if str(row.get("storage") or "live") != "archive":
            return JSONResponse(
                status_code=409,
                content={
                    "detail": f"session {resolved_agent}/{resolved_sid} is live (not archived)",
                    "error": "not_archived",
                },
            )
        try:
            bundle_path, mount_id, relpath = _resolve_archived_bundle_for_row(row)
            info = verify_bundle(bundle_path, deep=deep)
            manifest = read_manifest(bundle_path)
        except ArchiveOfflineError as exc:
            with idx_lock:
                return _offline_response(exc, idx=idx)
        except FileNotFoundError as exc:
            raise HTTPException(404, str(exc)) from None
        except (ArchiveCorruptError, ArchiveVerificationError) as exc:
            return JSONResponse(
                status_code=422,
                content={
                    "ok": False,
                    "error": "archive_corrupt",
                    "detail": str(exc),
                    "agent": resolved_agent,
                    "session_id": resolved_sid,
                },
            )
        except ArchiveError as exc:
            raise HTTPException(500, str(exc)) from None

        raw_sum = manifest.get("raw_summary") or {}
        return {
            "ok": True,
            "agent": resolved_agent,
            "session_id": resolved_sid,
            "root_session_id": str(info.get("root_session_id") or resolved_sid),
            "archive_id": str(info.get("archive_id") or ""),
            "mount_id": mount_id,
            "relpath": relpath,
            "deep": deep,
            "bundle_sha256": str(info.get("bundle_sha256") or ""),
            "bundle_bytes": int(info.get("bundle_bytes") or 0),
            "session_count": int(info.get("session_count") or 1),
            "member_count": int(info.get("member_count") or 0),
            "restorable": bool(raw_sum.get("restorable", True)),
        }

    @app.get("/api/sessions/{agent}/{session_id}/restore-plan")
    def session_restore_plan(agent: str, session_id: str) -> Any:
        """Read-only preview of restoring an archived `.sdx` bundle back to native agent storage."""
        try:
            with _dedicated_idx() as req_idx:
                row = req_idx.resolve_session(agent, session_id)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if row is None:
            return _not_found_or_relocated(cfg, agent, session_id)

        resolved_agent = str(row["agent"])
        resolved_sid = str(row["session_id"])
        if str(row.get("storage") or "live") != "archive":
            return JSONResponse(
                status_code=409,
                content={
                    "detail": f"session {resolved_agent}/{resolved_sid} is already live",
                    "error": "not_archived",
                },
            )
        try:
            bundle_path, mount_id, relpath = _resolve_archived_bundle_for_row(row)
            manifest = read_manifest(bundle_path)
            b_size = int(bundle_path.stat().st_size)
        except ArchiveOfflineError as exc:
            with idx_lock:
                return _offline_response(exc, idx=idx)
        except FileNotFoundError as exc:
            raise HTTPException(404, str(exc)) from None
        except ArchiveError as exc:
            raise HTTPException(500, str(exc)) from None

        raw_sum = manifest.get("raw_summary") or {}
        restorable = bool(raw_sum.get("restorable", True))
        include_native_db = bool(raw_sum.get("include_native_db", False))
        sessions = manifest.get("sessions") or []
        root_sid = str(manifest.get("root_session_id") or resolved_sid)
        tree_sids = [str(s["session_id"]) for s in sessions if isinstance(s, dict) and s.get("session_id")] or [root_sid]

        # Detect whether a live copy already exists on disk (warns user about --force)
        has_live = False
        try:
            archiver = get_archiver(resolved_agent)
            live_found = archiver.discover_trees_for(
                cfg, _build_api_archive_options(), set(tree_sids)
            )
            has_live = len(live_found) > 0
        except Exception:  # noqa: BLE001
            has_live = False

        warnings: list[str] = []
        if resolved_agent == "antigravity" and not include_native_db:
            warnings.append(
                "This Antigravity archive was created without native SQLite `.db` files "
                "(default). Brain artifacts/logs and summaries will restore, but native "
                "`agy -r` resume requires `include_antigravity_db = true`."
            )
        if not restorable:
            warnings.append("Bundle manifest marks this archive as partial/non-native-restorable.")
        if has_live:
            warnings.append(
                "A live copy of this session already exists in native storage; enable "
                "Force overwrite to replace existing files/rows."
            )
        if resolved_agent in ("zcode", "opencode"):
            warnings.append(
                "Stop the agent before restoring into SQLite storage to avoid database lock conflicts."
            )

        target_p = cfg.provider_path(resolved_agent)
        return {
            "agent": resolved_agent,
            "session_id": resolved_sid,
            "root_session_id": root_sid,
            "session_ids": tree_sids,
            "tree_count": len(tree_sids),
            "archive_id": str(manifest.get("archive_id") or ""),
            "mount_id": mount_id,
            "relpath": relpath,
            "bundle_bytes": b_size,
            "restorable": restorable,
            "include_native_db": include_native_db,
            "has_live": has_live,
            "default_target_root": str(target_p) if target_p else "",
            "warnings": warnings,
        }

    @app.post("/api/sessions/{agent}/{session_id}/restore")
    def restore_archived_session(
        request: Request,
        agent: str,
        session_id: str,
        body: Optional[dict] = None,
    ) -> Any:
        """Verify and restore an archived `.sdx` session tree back into native agent storage."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        if body is not None and not isinstance(body, dict):
            raise HTTPException(422, "body must be a JSON object")
        payload = body or {}
        force = bool(payload.get("force", False))
        raw_target = payload.get("target_root")
        target_root = Path(str(raw_target)).expanduser() if raw_target else None

        try:
            with _dedicated_idx() as req_idx:
                row = req_idx.resolve_session(agent, session_id)
        except ValueError as exc:
            raise HTTPException(422, str(exc)) from None
        if row is None:
            return _not_found_or_relocated(cfg, agent, session_id)

        resolved_agent = str(row["agent"])
        resolved_sid = str(row["session_id"])
        if str(row.get("storage") or "live") != "archive":
            return JSONResponse(
                status_code=409,
                content={
                    "detail": f"session {resolved_agent}/{resolved_sid} is already live (not archived)",
                    "error": "not_archived",
                },
            )

        with idx_lock:
            if state["scanning"]:
                raise HTTPException(409, "a scan or archive job is already running; retry shortly")
            state["scanning"] = True
            state["last_scan_error"] = None

        try:
            bundle_path, mount_id, relpath = _resolve_archived_bundle_for_row(row)
            res = restore_session(
                cfg,
                bundle_path,
                target_root=target_root,
                force=force,
            )
            if target_root is None:
                with _dedicated_idx() as scan_idx:
                    scan(scan_idx, cfg=cfg, only=[resolved_agent])
                    last_ms = int(scan_idx.get_meta("last_scan", "0") or 0) or None
                with idx_lock:
                    state["last_scan"] = last_ms
                    state["last_scan_error"] = None
        except HTTPException:
            raise
        except ArchiveOfflineError as exc:
            with idx_lock:
                return _offline_response(exc, idx=idx)
        except FileNotFoundError as exc:
            raise HTTPException(404, str(exc)) from None
        except ArchiveError as exc:
            msg = str(exc)
            if "already exists" in msg.lower():
                return JSONResponse(
                    status_code=409,
                    content={"detail": msg, "error": "target_exists"},
                )
            raise HTTPException(500, msg) from None
        finally:
            with idx_lock:
                state["scanning"] = False

        return {
            "ok": True,
            "agent": resolved_agent,
            "session_id": resolved_sid,
            "mount_id": mount_id,
            "relpath": relpath,
            "force": force,
            **res,
        }

    # -- Storage & Maintenance Endpoints -------------------------------------

    @app.get("/api/maintenance/caches")
    def maintenance_caches(agent: Optional[str] = None) -> dict:
        """Inspect reclaimable non-session agent caches & upgrade backups."""
        try:
            advisories = scan_caches(cfg, agents=_csv(agent))
        except (KeyError, ValueError) as exc:
            raise HTTPException(422, str(exc)) from None
        items: list[dict[str, Any]] = []
        total_bytes = 0
        safe_bytes = 0
        archiver_cache: dict[str, Any] = {}
        for adv in advisories:
            ag = adv.agent
            if ag not in archiver_cache:
                archiver_cache[ag] = get_archiver(ag)
            unsafe_reason = archiver_cache[ag].check_cache_safe(adv, cfg)
            safe_now = not bool(unsafe_reason)
            total_bytes += int(adv.bytes)
            if safe_now:
                safe_bytes += int(adv.bytes)
            items.append(
                {
                    **adv.to_dict(),
                    "safe_now": safe_now,
                    "unsafe_reason": unsafe_reason,
                }
            )
        return {
            "items": items,
            "count": len(items),
            "total_bytes": total_bytes,
            "safe_bytes": safe_bytes,
        }

    @app.post("/api/maintenance/caches/clean")
    def maintenance_clean_caches(request: Request, body: Optional[dict] = None) -> dict:
        """Explicitly clean selected non-session agent caches and upgrade backups."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        if body is not None and not isinstance(body, dict):
            raise HTTPException(422, "body must be a JSON object")
        payload = body or {}
        ids = payload.get("ids")
        agents_p = payload.get("agents")
        dry_run = bool(payload.get("dry_run", False))
        if ids is not None and not isinstance(ids, list):
            raise HTTPException(422, "ids must be a list of strings")
        if agents_p is not None and not isinstance(agents_p, list):
            raise HTTPException(422, "agents must be a list of strings")
        try:
            res = clean_caches(
                cfg,
                agents=[str(a) for a in agents_p] if agents_p else None,
                ids=[str(i) for i in ids] if ids else None,
                dry_run=dry_run,
            )
        except (KeyError, ValueError, ArchiveError, OSError) as exc:
            raise HTTPException(422, str(exc)) from None
        return {"ok": True, **res}

    @app.get("/api/maintenance/dedup")
    def maintenance_dedup_preview() -> dict:
        """Dry-run scan for exact duplicate & strict-prefix superseded `.sdx` bundles."""
        try:
            return dedup_archives(cfg.resolved_archive_mounts(), apply=False)
        except (ArchiveError, OSError) as exc:
            raise HTTPException(500, str(exc)) from None

    @app.post("/api/maintenance/dedup")
    def maintenance_dedup_apply(request: Request) -> dict:
        """Remove exact duplicate & strict-prefix superseded `.sdx` bundles and prune index."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        with idx_lock:
            if state["scanning"]:
                raise HTTPException(409, "a scan or archive job is already running; retry shortly")
            state["scanning"] = True
            state["last_scan_error"] = None
        try:
            res = dedup_archives(cfg.resolved_archive_mounts(), apply=True)
            if int(res.get("removed_count") or 0) > 0:
                with _dedicated_idx() as scan_idx:
                    scan_stats = scan(scan_idx, cfg=cfg, prune=True, archive_only=True)
                    last_ms = int(scan_idx.get_meta("last_scan", "0") or 0) or None
                res["scan"] = scan_stats.to_dict()
                with idx_lock:
                    state["last_scan"] = last_ms
                    state["last_scan_error"] = None
        except (ArchiveError, OSError) as exc:
            raise HTTPException(500, str(exc)) from None
        finally:
            with idx_lock:
                state["scanning"] = False
        return {"ok": True, **res}

    @app.get("/api/maintenance/ledger")
    def maintenance_ledger(
        limit: int = Query(100, ge=1, le=500),
        event: Optional[str] = None,
        agent: Optional[str] = None,
    ) -> dict:
        """Read lifecycle audit events from ``ledger.jsonl`` across configured archive roots."""
        want_events = set(_csv(event) or [])
        want_agents = {a.lower() for a in (_csv(agent) or [])}
        all_events: list[dict[str, Any]] = []
        by_event: dict[str, int] = {}
        for root in cfg.all_archive_roots():
            for ev in read_ledger(root):
                ev_type = str(ev.get("event") or "unknown")
                by_event[ev_type] = by_event.get(ev_type, 0) + 1
                if want_events and ev_type not in want_events:
                    continue
                ev_ag = str(ev.get("agent") or "").lower()
                if want_agents and ev_ag not in want_agents:
                    continue
                all_events.append({**ev, "mount_root": str(root)})
        all_events.sort(key=lambda e: int(e.get("ts") or 0), reverse=True)
        return {
            "total": len(all_events),
            "by_event": by_event,
            "items": all_events[:limit],
        }

    @app.post("/api/maintenance/compact-index")
    def maintenance_compact_index(request: Request) -> dict:
        """Rebuild and VACUUM `index.sqlite` to reclaim orphan FTS5 postings after deletions."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        with idx_lock:
            if state["scanning"]:
                raise HTTPException(409, "a scan or archive job is already running; retry shortly")
            state["scanning"] = True
            state["last_scan_error"] = None
        size_before = _index_disk_bytes()
        try:
            with _dedicated_idx() as scan_idx:
                stats = scan(scan_idx, cfg=cfg, full=True)
                last_ms = int(scan_idx.get_meta("last_scan", "0") or 0) or None
            with idx_lock:
                state["last_scan"] = last_ms
                state["last_scan_error"] = None
        except Exception as exc:
            with idx_lock:
                state["last_scan_error"] = str(exc)
            raise HTTPException(500, f"index compaction failed: {exc}") from None
        finally:
            with idx_lock:
                state["scanning"] = False
        size_after = _index_disk_bytes()
        return {
            "ok": True,
            "size_before": size_before,
            "size_after": size_after,
            "reclaimed_bytes": max(0, size_before - size_after),
            **stats.to_dict(),
        }

    @app.get("/api/messages/{msg_id}/raw")
    def read_message_raw(msg_id: int) -> Any:
        """Read the full original record for an indexed message id."""
        with idx_lock:
            mrow = idx.get_message(int(msg_id))
        if mrow is None:
            raise HTTPException(404, "message not found")
        try:
            locator = orjson.loads(mrow.get("locator") or "{}")
        except orjson.JSONDecodeError:
            raise HTTPException(500, "corrupt message locator") from None
        if not isinstance(locator, dict):
            raise HTTPException(500, "corrupt message locator")
        try:
            return reader.read_raw(str(mrow["agent"]), locator, cfg=cfg)
        except ArchiveOfflineError as exc:
            with idx_lock:
                return _offline_response(exc, idx=idx)
        except (KeyError, OSError) as exc:
            raise HTTPException(404, f"cannot read original record: {exc}") from None

    @app.post("/api/messages/read")
    def read_message(request: Request, body: dict) -> Any:
        """Read the full original record for a locator from /api/search results."""
        if not _valid_origin(request):
            raise HTTPException(403, "cross-origin request rejected")
        agent = body.get("agent")
        locator = body.get("locator")
        if not agent or not isinstance(locator, dict):
            raise HTTPException(422, "body must include agent and locator")
        try:
            return reader.read_raw(agent, locator, cfg=cfg)
        except ArchiveOfflineError as exc:
            with idx_lock:
                return _offline_response(exc, idx=idx)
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
