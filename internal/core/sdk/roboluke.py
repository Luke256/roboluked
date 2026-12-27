"""Shared lightweight Python SDK injected by roboluked for jobs and custom tools.

Uses only the Python standard library so PEP 723 scripts keep `dependencies = []`.
"""

from __future__ import annotations

import json
import os
import sqlite3
import sys
import urllib.error
import urllib.parse
import urllib.request
from typing import Any

_INPUT_CACHE: dict[str, Any] | None = None


class ToolCallError(RuntimeError):
    """Raised when calling a custom tool via the roboluked job tool bridge fails."""

    def __init__(
        self,
        tool_id: str,
        error: str,
        *,
        exit_code: int | None = None,
        timed_out: bool = False,
        status_code: int | None = None,
    ) -> None:
        self.tool_id = tool_id
        self.error = error
        self.exit_code = exit_code
        self.timed_out = timed_out
        self.status_code = status_code
        super().__init__(f"tool {tool_id!r} failed: {error}")


class EventEmitError(RuntimeError):
    """Raised when emitting an event/signal via the roboluked bridge fails."""

    def __init__(
        self,
        event_name: str,
        error: str,
        *,
        status_code: int | None = None,
    ) -> None:
        self.event_name = event_name
        self.error = error
        self.status_code = status_code
        super().__init__(f"event {event_name!r} failed: {error}")


def load_input() -> dict[str, Any]:
    """Read and cache the JSON payload passed by roboluked on stdin."""
    global _INPUT_CACHE
    if _INPUT_CACHE is not None:
        return _INPUT_CACHE

    raw = sys.stdin.read().strip()
    if not raw:
        _INPUT_CACHE = {"args": {}, "context": {}}
        return _INPUT_CACHE

    parsed = json.loads(raw)
    if not isinstance(parsed, dict):
        raise ValueError("stdin payload must be a JSON object")
    if not isinstance(parsed.get("args"), dict):
        parsed["args"] = {}
    if not isinstance(parsed.get("context"), dict):
        parsed["context"] = {}
    _INPUT_CACHE = parsed
    return _INPUT_CACHE


def args() -> dict[str, Any]:
    """Return the `args` object from the stdin payload."""
    val = load_input().get("args")
    return val if isinstance(val, dict) else {}


def context() -> dict[str, Any]:
    """Return the `context` object from the stdin payload."""
    val = load_input().get("context")
    return val if isinstance(val, dict) else {}


def is_dry_run() -> bool:
    """Return True when executing in dry_run mode."""
    return bool(context().get("dry_run", False))


def stores() -> dict[str, dict[str, Any]]:
    """Return mounted named SQLite stores (`context.stores`)."""
    val = context().get("stores")
    return val if isinstance(val, dict) else {}


def open_store(name: str, *, timeout: float = 5.0) -> sqlite3.Connection:
    """Open a declared named SQLite store mounted in `context.stores`."""
    mounted = stores()
    info = mounted.get(name)
    if not isinstance(info, dict) or not info.get("path"):
        available = ", ".join(sorted(mounted.keys())) or "(none)"
        raise KeyError(
            f"store {name!r} is not mounted (available: {available}); "
            "declare it in meta.stores"
        )
    return sqlite3.connect(str(info["path"]), timeout=timeout)


def attachments() -> list[dict[str, Any]]:
    """Return staged attachment metadata (`context.attachments`)."""
    val = context().get("attachments")
    return val if isinstance(val, list) else []


def allowed_tools() -> list[str]:
    """Return custom tool IDs allowed for this job (`context.allowed_tools`)."""
    val = context().get("allowed_tools")
    return [str(x) for x in val] if isinstance(val, list) else []


def allowed_events() -> list[str]:
    """Return event/signal names allowed for this script (`context.allowed_events`)."""
    val = context().get("allowed_events")
    return [str(x) for x in val] if isinstance(val, list) else []


def call_tool(
    tool_id: str,
    tool_args: dict[str, Any] | None = None,
    *,
    timeout: float | None = None,
) -> dict[str, Any]:
    """Invoke an approved custom tool declared in the job's `meta.allowed_tools`."""
    if not isinstance(tool_id, str) or not tool_id.strip():
        raise ValueError("tool_id must be a non-empty string")
    tid = tool_id.strip()

    if tool_args is None:
        payload_args: dict[str, Any] = {}
    elif isinstance(tool_args, dict):
        payload_args = tool_args
    else:
        raise TypeError("tool_args must be a dict or None")

    base_url = os.environ.get("ROBOLUKE_TOOL_BRIDGE_URL", "").strip().rstrip("/")
    token = os.environ.get("ROBOLUKE_TOOL_BRIDGE_TOKEN", "").strip()
    if not base_url or not token:
        raise ToolCallError(
            tid,
            "tool bridge is not available (declare the tool in job meta.allowed_tools; "
            "custom tools cannot call other tools)",
        )

    url = f"{base_url}/v1/tools/{urllib.parse.quote(tid, safe='')}"
    body = json.dumps({"args": payload_args}, ensure_ascii=False).encode("utf-8")
    req = urllib.request.Request(
        url,
        data=body,
        method="POST",
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
            "Accept": "application/json",
        },
    )

    try:
        urlopen_kwargs: dict[str, Any] = {}
        if timeout is not None:
            urlopen_kwargs["timeout"] = timeout
        with urllib.request.urlopen(req, **urlopen_kwargs) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            status_code = getattr(resp, "status", 200)
    except urllib.error.HTTPError as exc:
        status_code = exc.code
        raw = ""
        try:
            raw = exc.read().decode("utf-8", errors="replace")
        except Exception:
            pass
        try:
            err_body = json.loads(raw) if raw else {}
        except json.JSONDecodeError:
            err_body = {}
        msg = err_body.get("error") or raw or f"HTTP {status_code}"
        raise ToolCallError(
            tid,
            str(msg),
            exit_code=err_body.get("exit_code"),
            timed_out=bool(err_body.get("timed_out", False)),
            status_code=status_code,
        ) from None
    except urllib.error.URLError as exc:
        raise ToolCallError(tid, f"bridge request failed: {exc.reason}") from None
    except TimeoutError:
        raise ToolCallError(tid, "bridge request timed out", timed_out=True) from None
    except OSError as exc:
        raise ToolCallError(tid, f"bridge connection error: {exc}") from None

    try:
        parsed = json.loads(raw) if raw else {}
    except json.JSONDecodeError as exc:
        raise ToolCallError(
            tid,
            f"invalid JSON response from tool bridge: {exc}",
            status_code=status_code,
        ) from None

    if not isinstance(parsed, dict):
        raise ToolCallError(
            tid,
            "unexpected non-object response from tool bridge",
            status_code=status_code,
        )

    if not parsed.get("ok"):
        raise ToolCallError(
            tid,
            str(parsed.get("error") or "custom tool execution failed"),
            exit_code=parsed.get("exit_code"),
            timed_out=bool(parsed.get("timed_out", False)),
            status_code=status_code,
        )

    output = parsed.get("output")
    return output if isinstance(output, dict) else {}


def emit_event(
    event_name: str,
    payload: dict[str, Any] | None = None,
    *,
    timeout: float | None = None,
) -> dict[str, Any]:
    """Emit an authorized event/signal (including adapter.* endpoints) via the local bridge.

    The event name must be declared in the job's or custom tool's `meta.allowed_events`.
    In dry_run mode, roboluked validates authorization and payload without executing side effects.
    """
    if not isinstance(event_name, str) or not event_name.strip():
        raise ValueError("event_name must be a non-empty string")
    ev = event_name.strip()

    if payload is None:
        event_payload: dict[str, Any] = {}
    elif isinstance(payload, dict):
        event_payload = payload
    else:
        raise TypeError("payload must be a dict or None")

    base_url = os.environ.get("ROBOLUKE_TOOL_BRIDGE_URL", "").strip().rstrip("/")
    token = os.environ.get("ROBOLUKE_TOOL_BRIDGE_TOKEN", "").strip()
    if not base_url or not token:
        raise EventEmitError(
            ev,
            "bridge is not available (declare the event in meta.allowed_events)",
        )

    url = f"{base_url}/v1/events"
    body = json.dumps({"name": ev, "payload": event_payload}, ensure_ascii=False).encode("utf-8")
    req = urllib.request.Request(
        url,
        data=body,
        method="POST",
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
            "Accept": "application/json",
        },
    )

    try:
        urlopen_kwargs: dict[str, Any] = {}
        if timeout is not None:
            urlopen_kwargs["timeout"] = timeout
        with urllib.request.urlopen(req, **urlopen_kwargs) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            status_code = getattr(resp, "status", 200)
    except urllib.error.HTTPError as exc:
        status_code = exc.code
        raw = ""
        try:
            raw = exc.read().decode("utf-8", errors="replace")
        except Exception:
            pass
        try:
            err_body = json.loads(raw) if raw else {}
        except json.JSONDecodeError:
            err_body = {}
        msg = err_body.get("error") or raw or f"HTTP {status_code}"
        raise EventEmitError(ev, str(msg), status_code=status_code) from None
    except urllib.error.URLError as exc:
        raise EventEmitError(ev, f"bridge request failed: {exc.reason}") from None
    except TimeoutError:
        raise EventEmitError(ev, "bridge request timed out") from None
    except OSError as exc:
        raise EventEmitError(ev, f"bridge connection error: {exc}") from None

    try:
        parsed = json.loads(raw) if raw else {}
    except json.JSONDecodeError as exc:
        raise EventEmitError(
            ev,
            f"invalid JSON response from bridge: {exc}",
            status_code=status_code,
        ) from None

    if not isinstance(parsed, dict):
        raise EventEmitError(
            ev,
            "unexpected non-object response from bridge",
            status_code=status_code,
        )

    if not parsed.get("ok"):
        raise EventEmitError(
            ev,
            str(parsed.get("error") or "event emission failed"),
            status_code=status_code,
        )

    return parsed


def log(*values: Any, sep: str = " ") -> None:
    """Write diagnostic output to stderr so stdout remains clean JSON."""
    print(*values, sep=sep, file=sys.stderr)


def emit(payload: dict[str, Any]) -> None:
    """Emit a single JSON object to stdout as the script's output."""
    if not isinstance(payload, dict):
        raise TypeError("emit payload must be a dict")
    print(json.dumps(payload, ensure_ascii=False))
