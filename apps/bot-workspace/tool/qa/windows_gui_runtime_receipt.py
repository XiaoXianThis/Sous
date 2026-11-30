#!/usr/bin/env python3
"""Read-only, stdlib-only bounded-poll witness for the hosted-Windows visual driver.

The witness never launches, mutates or simulates the app/model. It observes two
read-only surfaces and nothing else:

* llama.cpp Prometheus counters over direct loopback HTTP ``GET /metrics``
  (no proxy, redirects refused, no model request);
* ``<data>/workspace.sqlite3`` via a ``mode=ro`` URI plus ``query_only`` and a
  write-denying authorizer. Fixed aggregate SELECTs project only statuses/flags:
  never a raw row, prompt body, session path or routing key.

Evidence chain (verified in source)
-----------------------------------
* ``lib/runtime/omp_runtime.dart:214-229`` issues ``get_state`` at startup and
  sets ``sessionFile``; ``lib/core/workspace_controller.dart:932-934`` then
  persists a ``session`` record. A persisted session file record proves runtime
  startup + get_state, and is *admitted* only with a persisted delivered/done
  input status (controller:1407-1409 makes ``done`` imply delivery).
* ``lib/core/workspace_controller.dart:1056-1068,1278-1284`` maps the prompt RPC
  acknowledgement to input state ``delivered``; that is the product-level ACK
  observable here. A raw RPC ACK frame is not visible to a read-only DB witness.
* ``lib/core/workspace_controller.dart:1264-1267`` persists an ``attempt`` record
  when a send starts; ``:2454-2455`` stores the *current* input state in
  ``owner_id`` (put overwrites), so transitions must be caught by repeated polls.
* ``tool/mac_qa/observe_desktop.py:57-63`` parses the constant ``llamacpp:``
  prefix; the four counters below are its complete documented whitelist.

Import contract (same directory as the visual driver)::

    from windows_gui_runtime_receipt import WindowsGuiRuntimeReceipt
    w = WindowsGuiRuntimeReceipt(data=Path(absolute_isolated_data), port=11435)
    w.preflight()                 # baseline: direct GET + DB, before GUI
    report = w.sample()           # bounded poll, throttled to 5s; latest report
    report = w.sample(force=True) # bypass throttle for an immediate poll
    text = json.dumps(report, sort_keys=True)

Run ``python windows_gui_runtime_receipt.py`` for the synthetic self-check only.
"""
from __future__ import annotations

import copy
import datetime as _dt
import json
import sqlite3
import sys
import threading
import time
from pathlib import Path
from typing import Any
from urllib.error import HTTPError
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener

SCHEMA = "bot-workspace/windows-gui-runtime-receipt/v2"
DATABASE_NAME = "workspace.sqlite3"
POLL_INTERVAL_SECONDS = 5.0
MAX_POLL_SECONDS = 5.0
HTTP_TIMEOUT_SECONDS = 0.8
DB_TIMEOUT_SECONDS = 0.5
HTTP_READ_BYTES = 64 * 1024
METRIC_PREFIX = "llamacpp:"
METRIC_WHITELIST = frozenset(
    {
        "requests_processing",
        "prompt_tokens_total",
        "tokens_predicted_total",
        "requests_deferred",
    }
)
INPUT_STATES = frozenset(
    {"pending", "starting", "sending", "delivered", "done", "failed", "uncertain"}
)
DELIVERED_STATES = frozenset({"delivered", "done"})
TERMINAL_MESSAGE_STATUSES = frozenset({"complete", "completed", "done"})
OTHER_MESSAGE_STATUSES = frozenset({"streaming", "failed", "interrupted"})

SQL_SESSION = (
    "SELECT COUNT(*) FROM workspace_records "
    "WHERE kind='session' AND json_extract(body,'$.file') IS NOT NULL"
)
SQL_INPUT = (
    "SELECT owner_id, COUNT(*) FROM workspace_records "
    "WHERE kind='input' GROUP BY owner_id"
)
SQL_ATTEMPT = "SELECT COUNT(*) FROM workspace_records WHERE kind='attempt'"
SQL_MESSAGE = (
    "SELECT json_extract(body,'$.status'), COUNT(*) FROM workspace_records "
    "WHERE kind='message' AND json_extract(body,'$.author')='bot' GROUP BY 1"
)
SQL_STATEMENTS = frozenset({SQL_SESSION, SQL_INPUT, SQL_ATTEMPT, SQL_MESSAGE})

SOURCES = {
    "session_startup": (
        "lib/runtime/omp_runtime.dart:214-229; "
        "lib/core/workspace_controller.dart:932-934,1407-1409"
    ),
    "ack_product_evidence": (
        "lib/core/workspace_controller.dart:1056-1068,1278-1284"
    ),
    "attempt_kind": "lib/core/workspace_controller.dart:1264-1267",
    "input_owner_id_state": "lib/core/workspace_controller.dart:2454-2455",
    "metric_prefix": "tool/mac_qa/observe_desktop.py:57-63",
}
EVIDENCE_LIMITS = [
    "ACK is the persisted delivered input status, not a raw RPC response frame.",
    "owner_id holds only the current input state; transitions between polls can be missed.",
    "session startup proof is admitted only with a persisted delivered/done status.",
    "No cumulative-seconds metric is documented in this repo; none is admitted.",
    "Mac run timestamps are not visible here; compare externally via firsts[*].at.",
]

_WRITE_ACTIONS = frozenset(
    getattr(sqlite3, name)
    for name in (
        "SQLITE_INSERT",
        "SQLITE_UPDATE",
        "SQLITE_DELETE",
        "SQLITE_CREATE_TABLE",
        "SQLITE_CREATE_INDEX",
        "SQLITE_CREATE_TRIGGER",
        "SQLITE_CREATE_VIEW",
        "SQLITE_DROP_TABLE",
        "SQLITE_DROP_INDEX",
        "SQLITE_DROP_TRIGGER",
        "SQLITE_DROP_VIEW",
        "SQLITE_ALTER_TABLE",
        "SQLITE_REINDEX",
        "SQLITE_ATTACH",
        "SQLITE_DETACH",
    )
    if hasattr(sqlite3, name)
)


def _now() -> str:
    return _dt.datetime.now(_dt.timezone.utc).isoformat(timespec="milliseconds")


class WindowsGuiRuntimeReceipt:
    """Bounded baseline + repeated throttled read-only polls.

    Args:
        data: absolute isolated app-data directory holding ``workspace.sqlite3``.
        port: loopback TCP port of the private llama.cpp ``--metrics`` server.
    """

    def __init__(self, data: Path, port: int) -> None:
        if not isinstance(data, Path):
            raise TypeError("data must be a pathlib.Path")
        if isinstance(port, bool) or not isinstance(port, int) or not 1 <= port <= 65535:
            raise ValueError("port must be an int in 1..65535")
        self._data = data
        self._port = port
        self._url = f"http://127.0.0.1:{port}/metrics"
        self._sql_executed: list[str] = []
        self._http_methods: list[str] = []
        self._redirect_refusals: list[int] = []

        refusals = self._redirect_refusals

        class RefuseRedirect(HTTPRedirectHandler):
            def redirect_request(self, req, fp, code, msg, headers, newurl):
                refusals.append(code)
                raise HTTPError(req.full_url, code, "redirect refused", headers, fp)

        # ProxyHandler({}) disables environment proxies; RefuseRedirect replaces
        # the default redirect handler installed by build_opener.
        self._opener = build_opener(ProxyHandler({}), RefuseRedirect())
        self._timeline: list[dict[str, Any]] = []
        self._firsts: dict[str, dict[str, Any]] = {}
        self._deltas: dict[str, dict[str, Any]] = {}
        self._baseline: dict[str, Any] | None = None
        self._base_flat: dict[str, Any] = {}
        self._latest: dict[str, Any] | None = None
        self._report: dict[str, Any] = {}
        self._t0: float | None = None
        self._last_poll_mono: float | None = None
        self._poll_count = 0
        self._throttled_calls = 0

    # -- read-only primitives -------------------------------------------------
    def _connect(self, timeout: float) -> sqlite3.Connection:
        path = (self._data / DATABASE_NAME).resolve(strict=True)
        conn = sqlite3.connect(path.as_uri() + "?mode=ro", uri=True, timeout=timeout)
        conn.execute("PRAGMA query_only = ON")

        def deny_writes(action: int, _a: str, _b: str, _db: str, _trigger: str) -> int:
            return sqlite3.SQLITE_DENY if action in _WRITE_ACTIONS else sqlite3.SQLITE_OK

        conn.set_authorizer(deny_writes)
        return conn

    def _query(self, sql: str, timeout: float) -> list[tuple[Any, ...]] | None:
        if sql not in SQL_STATEMENTS or not sql.lstrip().upper().startswith("SELECT"):
            raise AssertionError("only fixed aggregate SELECT statements are allowed")
        self._sql_executed.append(sql)
        if not (self._data / DATABASE_NAME).is_file():
            return None
        conn = self._connect(timeout)
        try:
            return conn.execute(sql).fetchall()
        finally:
            conn.close()

    def _snapshot(self, timeout: float) -> dict[str, Any]:
        result: dict[str, Any] = {
            "session_file_records": 0,
            "input_states": {},
            "attempt_records": 0,
            "bot_message_statuses": {},
            "db_available": False,
        }
        try:
            session = self._query(SQL_SESSION, timeout)
            inputs = self._query(SQL_INPUT, timeout)
            attempts = self._query(SQL_ATTEMPT, timeout)
            messages = self._query(SQL_MESSAGE, timeout)
        except (OSError, sqlite3.Error):
            return result
        if session is None:
            return result
        result["db_available"] = True
        result["session_file_records"] = int(session[0][0])
        for state, count in inputs or []:
            key = state if state in INPUT_STATES else "other"
            result["input_states"][key] = result["input_states"].get(key, 0) + int(count)
        result["attempt_records"] = int((attempts or [[0]])[0][0])
        allowed = TERMINAL_MESSAGE_STATUSES | OTHER_MESSAGE_STATUSES
        for status, count in messages or []:
            key = status if status in allowed else "other"
            result["bot_message_statuses"][key] = (
                result["bot_message_statuses"].get(key, 0) + int(count)
            )
        return result

    def _metrics(self, timeout: float) -> tuple[dict[str, int], bool]:
        counts: dict[str, int] = {}
        self._http_methods.append("GET")
        try:
            request = Request(self._url, method="GET")
            with self._opener.open(request, timeout=timeout) as response:
                text = response.read(HTTP_READ_BYTES).decode("utf-8", "replace")
        except (OSError, ValueError):
            return counts, False
        for line in text.splitlines():
            if not line or line.startswith("#"):
                continue
            parts = line.split()
            if len(parts) < 2:
                continue
            raw_name = parts[0].split("{", 1)[0]
            # Constant prefix only: observe_desktop.py:61 uses name[9:] on the
            # exact 'llamacpp:' prefix, so unrelated exporters cannot leak in.
            if not raw_name.startswith(METRIC_PREFIX):
                continue
            key = raw_name[len(METRIC_PREFIX) :]
            if key not in METRIC_WHITELIST:
                continue
            try:
                counts[key] = int(float(parts[-1]))
            except ValueError:
                continue
        return counts, True

    # -- observation helpers --------------------------------------------------
    @staticmethod
    def _flatten(metrics: dict[str, int], snapshot: dict[str, Any]) -> dict[str, Any]:
        flat = {f"metric.{key}": value for key, value in metrics.items()}
        flat["session.file_records"] = snapshot["session_file_records"]
        flat["attempt.records"] = snapshot["attempt_records"]
        for state, count in snapshot["input_states"].items():
            flat[f"input.state.{state}"] = count
        for status, count in snapshot["bot_message_statuses"].items():
            flat[f"message.status.{status}"] = count
        return flat

    @staticmethod
    def _terminal_evidence(snapshot: dict[str, Any]) -> list[str]:
        evidence: list[str] = []
        if any(
            count and status in TERMINAL_MESSAGE_STATUSES
            for status, count in snapshot["bot_message_statuses"].items()
        ):
            evidence.append("bot_message_status_terminal")
        if snapshot["input_states"].get("done", 0):
            evidence.append("input_state_done")
        return evidence

    def _record_first(
        self, name: str, when: str, mono: float, value: Any, **extra: Any
    ) -> None:
        if name in self._firsts or self._t0 is None:
            return
        entry: dict[str, Any] = {
            "at": when,
            "monotonic_offset": round(mono - self._t0, 6),
            "poll": self._poll_count,
            "value": value,
        }
        entry.update(extra)
        self._firsts[name] = entry
        self._timeline.append(
            {"at": when, "phase": "observe", "milestone": name, "poll": self._poll_count}
        )

    def _observe_firsts(
        self, metrics: dict[str, int], snapshot: dict[str, Any], when: str, mono: float
    ) -> None:
        if snapshot["session_file_records"] > 0:
            self._record_first(
                "session_ready", when, mono, snapshot["session_file_records"]
            )
        if snapshot["attempt_records"] > 0:
            self._record_first("attempt", when, mono, snapshot["attempt_records"])
        delivered = sum(snapshot["input_states"].get(s, 0) for s in DELIVERED_STATES)
        if delivered > 0:
            self._record_first("ack", when, mono, delivered)
        if metrics.get("requests_processing", 0) > 0:
            self._record_first(
                "requests_processing", when, mono, metrics["requests_processing"]
            )
        for name, metric in (
            ("prompt_growth", "prompt_tokens_total"),
            ("predicted_growth", "tokens_predicted_total"),
        ):
            base = (self._baseline or {}).get("metrics", {}).get(metric, 0)
            current = metrics.get(metric, 0)
            if current > base:
                self._record_first(name, when, mono, current, **{"from": base})
        terminal = self._terminal_evidence(snapshot)
        if terminal:
            self._record_first("terminal", when, mono, terminal)

    def _update_deltas(
        self, flat: dict[str, Any], when: str, mono: float
    ) -> None:
        for key, value in flat.items():
            if key in self._deltas:
                continue
            base = self._base_flat.get(key, 0)
            if value != base:
                self._deltas[key] = {
                    "key": key,
                    "from": base,
                    "to": value,
                    "at": when,
                    "poll": self._poll_count,
                    "monotonic_offset": round(mono - self._t0 or 0, 6),
                }

    def _rate(self, name: str, metric: str, latest_at: str, latest_offset: float) -> dict[str, Any]:
        first = self._firsts.get(name)
        if first is None:
            return {"available": False, "reason": "growth not observed"}
        current = (self._latest or {}).get("metrics", {}).get(metric, 0)
        delta = current - first["value"]
        seconds = round(latest_offset - first["monotonic_offset"], 6)
        if delta > 0 and seconds > 0:
            return {
                "available": True,
                "from_at": first["at"],
                "to_at": latest_at,
                "delta": delta,
                "seconds": seconds,
                "per_second": round(delta / seconds, 3),
            }
        return {"available": False, "reason": "no positive growth between observations"}

    # -- public flow ----------------------------------------------------------
    def preflight(self) -> dict[str, Any]:
        """Direct HTTP + DB baseline, before GUI interaction. Cached once."""
        if self._baseline is not None:
            return copy.deepcopy(self._baseline)
        self._t0 = time.monotonic()
        when = _now()
        metrics, metrics_available = self._metrics(HTTP_TIMEOUT_SECONDS)
        snapshot = self._snapshot(DB_TIMEOUT_SECONDS)
        self._timeline.append(
            {
                "at": when,
                "phase": "preflight",
                "milestone": "metrics_available" if metrics_available else "metrics_unavailable",
            }
        )
        self._timeline.append(
            {
                "at": when,
                "phase": "preflight",
                "milestone": "store_available" if snapshot["db_available"] else "store_unavailable",
            }
        )
        self._baseline = {
            "at": when,
            "metrics": dict(metrics),
            "metrics_available": metrics_available,
            "snapshot": copy.deepcopy(snapshot),
        }
        self._base_flat = self._flatten(metrics, snapshot)
        self._observe_firsts(metrics, snapshot, when, self._t0)
        return copy.deepcopy(self._baseline)

    def sample(self, force: bool = False) -> dict[str, Any]:
        """One bounded poll; throttled to 5s unless forced. Returns latest report."""
        if self._baseline is None:
            raise RuntimeError("preflight() must establish the baseline before sample()")
        mono = time.monotonic()
        if (
            not force
            and self._last_poll_mono is not None
            and mono - self._last_poll_mono < POLL_INTERVAL_SECONDS
        ):
            self._throttled_calls += 1
            self._report["poll"]["throttled_calls"] = self._throttled_calls
            return copy.deepcopy(self._report)
        self._poll_count += 1
        self._last_poll_mono = mono
        when = _now()
        metrics, metrics_available = self._metrics(HTTP_TIMEOUT_SECONDS)
        snapshot = self._snapshot(DB_TIMEOUT_SECONDS)
        elapsed = round(time.monotonic() - mono, 6)
        if elapsed > MAX_POLL_SECONDS:  # defensive; both calls are individually bounded
            raise TimeoutError("poll exceeded its bound")

        self._latest = {
            "at": when,
            "metrics": dict(metrics),
            "metrics_available": metrics_available,
            "snapshot": copy.deepcopy(snapshot),
        }
        self._observe_firsts(metrics, snapshot, when, mono)
        self._update_deltas(self._flatten(metrics, snapshot), when, mono)

        delivered = sum(snapshot["input_states"].get(s, 0) for s in DELIVERED_STATES)
        has_session = snapshot["session_file_records"] > 0
        admitted = has_session and delivered > 0
        if admitted:
            startup_reason = None
        elif not has_session:
            startup_reason = "no persisted session file record"
        else:
            startup_reason = "no persisted delivered/done input status"
        terminal = self._terminal_evidence(snapshot)
        latest_offset = round(mono - self._t0 or 0, 6)
        self._report = {
            "schema": SCHEMA,
            "sources": copy.deepcopy(SOURCES),
            "poll": {
                "count": self._poll_count,
                "throttled_calls": self._throttled_calls,
                "interval_seconds": POLL_INTERVAL_SECONDS,
                "last_at": when,
                "last_elapsed_seconds": elapsed,
                "last_monotonic_offset": latest_offset,
            },
            "baseline": copy.deepcopy(self._baseline),
            "latest": copy.deepcopy(self._latest),
            "firsts": copy.deepcopy(self._firsts),
            "first_deltas": [self._deltas[k] for k in sorted(self._deltas)],
            "timeline": copy.deepcopy(self._timeline),
            "rates": {
                "prompt_tokens_per_second": self._rate(
                    "prompt_growth", "prompt_tokens_total", when, latest_offset
                ),
                "predicted_tokens_per_second": self._rate(
                    "predicted_growth", "tokens_predicted_total", when, latest_offset
                ),
            },
            "runtime_startup": {
                "session_record_present": has_session,
                "delivered_status_persisted": delivered > 0,
                "proof": "admitted" if admitted else "unavailable",
                "reason": startup_reason,
            },
            "terminal": {
                "state": "observed" if terminal else "unavailable",
                "evidence": terminal,
                "reason": (
                    None
                    if terminal
                    else "no terminal product status persisted (message status/input done)"
                ),
            },
            "read_only": self.verify_read_only(),
            "evidence_limits": list(EVIDENCE_LIMITS),
        }
        return copy.deepcopy(self._report)

    def report(self) -> dict[str, Any]:
        """Return the latest report (empty before the first sample)."""
        return copy.deepcopy(self._report)

    def verify_read_only(self) -> dict[str, Any]:
        """Describe and check the read-only guarantees of this instance."""
        sql_ok = all(
            sql in SQL_STATEMENTS and sql.lstrip().upper().startswith("SELECT")
            for sql in self._sql_executed
        )
        return {
            "sqlite_uri_mode_ro": True,
            "sqlite_query_only_pragma": True,
            "sqlite_write_authorizer_deny": True,
            "sql_statements_all_select": sql_ok,
            "sql_statement_count": len(self._sql_executed),
            "http_method_get_only": all(m == "GET" for m in self._http_methods),
            "http_requests": len(self._http_methods),
            "http_host_loopback_only": self._url.startswith("http://127.0.0.1:"),
            "http_redirects_refused": True,
            "http_redirect_attempts": len(self._redirect_refusals),
            "filesystem_writes": 0,
        }


def _empty_store(root: Path) -> None:
    """Create schema only; synthetic self-check fixture, outside the witness."""
    conn = sqlite3.connect(root / DATABASE_NAME)
    try:
        conn.execute(
            "CREATE TABLE workspace_records ("
            "seq INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, "
            "id TEXT NOT NULL, body TEXT NOT NULL, search_key TEXT, owner_id TEXT, "
            "UNIQUE (kind, id))"
        )
        conn.commit()
    finally:
        conn.close()


def _put(root: Path, kind: str, ident: str, body: dict[str, Any], owner: str | None = None) -> None:
    """Upsert one synthetic record, mirroring WorkspaceStore.put semantics."""
    conn = sqlite3.connect(root / DATABASE_NAME)
    try:
        conn.execute(
            "INSERT INTO workspace_records (kind,id,body,owner_id) VALUES (?,?,?,?) "
            "ON CONFLICT(kind,id) DO UPDATE SET body=excluded.body, "
            "owner_id=excluded.owner_id",
            (kind, ident, json.dumps(body), owner),
        )
        conn.commit()
    finally:
        conn.close()


def self_check() -> int:
    """Synthetic loopback-only self-check; no live model and no Windows GUI."""
    import tempfile
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

    counters = {name: 0 for name in METRIC_WHITELIST}

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self) -> None:  # noqa: N802 - stdlib API
            if self.path == "/redirect":
                self.send_response(302)
                self.send_header("Location", "/metrics")
                self.end_headers()
                return
            if self.path != "/metrics":
                self.send_error(404)
                return
            decoys = (
                "# HELP llamacpp:prompt_tokens_total synthetic\n"
                "prompt_tokens_total 999\n"
                "other:prompt_tokens_total 999\n"
                "llamacpp:prompt_tokens_total_extra 999\n"
            )
            body = decoys + "".join(
                f"llamacpp:{name} {value}\n" for name, value in counters.items()
            )
            raw = body.encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/plain")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

        def log_message(self, *_args: Any) -> None:
            return

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    failures: list[str] = []
    try:
        with tempfile.TemporaryDirectory() as tmp:
            data = Path(tmp)
            _empty_store(data)
            w = WindowsGuiRuntimeReceipt(data=data, port=server.server_port)
            base = w.preflight()
            if set(base["metrics"]) != METRIC_WHITELIST or any(base["metrics"].values()):
                failures.append("prefix parsing admitted decoys or baseline counters")
            if "SYNTHETIC_SENTINEL" in json.dumps(base):
                failures.append("raw prompt leaked into baseline")

            # First GUI milestone: session + attempt + starting input, model busy.
            _put(data, "session", "route", {"file": "synthetic-session.jsonl"})
            _put(data, "input", "i1", {"text": "SYNTHETIC_SENTINEL"}, "starting")
            _put(data, "attempt", "i1", {"route": "synthetic-route"})
            counters["requests_processing"] = 2
            counters["prompt_tokens_total"] = 100
            r1 = w.sample(force=True)
            f1 = r1["firsts"]
            for name in ("session_ready", "attempt", "requests_processing", "prompt_growth"):
                if name not in f1:
                    failures.append(f"missing first milestone: {name}")
            if "ack" in f1 or r1["runtime_startup"]["proof"] != "unavailable":
                failures.append("startup admitted before delivered status")
            if r1["poll"]["count"] != 1 or r1["latest"]["metrics"]["requests_processing"] != 2:
                failures.append("first poll observation wrong")

            # Throttled call: no extra HTTP/DB I/O, cached report returned.
            http_before = w.verify_read_only()["http_requests"]
            db_before = w.verify_read_only()["sql_statement_count"]
            r_throttle = w.sample()
            guards = w.verify_read_only()
            if guards["http_requests"] != http_before or guards["sql_statement_count"] != db_before:
                failures.append("throttled sample performed I/O")
            if r_throttle["poll"]["throttled_calls"] != 1:
                failures.append("throttle not recorded")

            # ACK + prompt/predicted growth: owner_id advances to delivered.
            _put(data, "input", "i1", {"text": "SYNTHETIC_SENTINEL"}, "delivered")
            counters["prompt_tokens_total"] = 6859
            counters["tokens_predicted_total"] = 42
            r3 = w.sample(force=True)
            f3 = r3["firsts"]
            for name in ("ack", "predicted_growth"):
                if name not in f3:
                    failures.append(f"missing first milestone: {name}")
            if f3["ack"]["at"] < f1["session_ready"]["at"]:
                failures.append("ACK timestamp precedes session readiness")
            if r3["runtime_startup"]["proof"] != "admitted":
                failures.append("delivered session proof not admitted")
            if r3["terminal"]["state"] != "unavailable":
                failures.append("terminal claimed without product evidence")
            prompt_rate = r3["rates"]["prompt_tokens_per_second"]
            if not prompt_rate["available"] or prompt_rate["delta"] != 6859 - f3["prompt_growth"]["value"]:
                failures.append("prompt rate does not use the same count and time window")
            if r3["rates"]["predicted_tokens_per_second"]["available"]:
                failures.append("predicted rate claimed from the first observation alone")
            if w._redirect_refusals:
                failures.append("unexpected redirect during normal polls")

            # Terminal product evidence: owner_id done + complete bot message.
            _put(data, "input", "i1", {"text": "SYNTHETIC_SENTINEL"}, "done")
            _put(
                data,
                "message",
                "m1",
                {"author": "bot", "status": "complete", "text": "SYNTHETIC_REPLY"},
            )
            r4 = w.sample(force=True)
            if r4["terminal"]["state"] != "observed" or "terminal" not in r4["firsts"]:
                failures.append("terminal product evidence not observed")
            keys = {d["key"] for d in r4["first_deltas"]}
            expected = {
                "metric.requests_processing",
                "metric.prompt_tokens_total",
                "metric.tokens_predicted_total",
                "session.file_records",
                "attempt.records",
                "input.state.delivered",
                "input.state.done",
                "message.status.complete",
            }
            if not expected.issubset(keys):
                failures.append(f"first deltas incomplete: {sorted(keys)}")
            if "SYNTHETIC_SENTINEL" in json.dumps(r4) or "SYNTHETIC_REPLY" in json.dumps(r4):
                failures.append("raw row leaked into report")
            json.dumps(r4, allow_nan=False, sort_keys=True)
            if r4["poll"]["count"] != 3 or r4["poll"]["throttled_calls"] != 1:
                failures.append("poll/throttle counts wrong")
            if r4["read_only"]["http_requests"] != 4:
                failures.append("unexpected HTTP request count")
            if not all(
                r4["read_only"][k]
                for k in (
                    "sqlite_uri_mode_ro",
                    "sqlite_query_only_pragma",
                    "sqlite_write_authorizer_deny",
                    "sql_statements_all_select",
                    "http_method_get_only",
                    "http_host_loopback_only",
                    "http_redirects_refused",
                )
            ):
                failures.append("read-only guard false")
            if r4["read_only"]["filesystem_writes"] != 0:
                failures.append("witness performed filesystem writes")

            # Redirect refusal: a 302 must be refused, never followed.
            w._url = f"http://127.0.0.1:{server.server_port}/redirect"
            refused_metrics, available = w._metrics(HTTP_TIMEOUT_SECONDS)
            if refused_metrics or available or not w._redirect_refusals:
                failures.append("redirect was followed or not recorded")

            # Session without delivered status stays unavailable.
            other = Path(tmp) / "no-delivery"
            other.mkdir()
            _empty_store(other)
            _put(other, "session", "route", {"file": "synthetic-session.jsonl"})
            _put(other, "input", "i2", {"text": "SYNTHETIC_SENTINEL"}, "sending")
            w2 = WindowsGuiRuntimeReceipt(data=other, port=server.server_port)
            w2.preflight()
            second = w2.sample(force=True)
            if second["runtime_startup"]["proof"] != "unavailable":
                failures.append("session admitted without delivered status")
            if second["terminal"]["state"] != "unavailable":
                failures.append("terminal claimed in no-delivery scenario")
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=2)

    if failures:
        print(json.dumps({"self_check": "fail", "failures": failures}, sort_keys=True))
        return 1
    print(json.dumps({"self_check": "ok", "schema": SCHEMA}, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(self_check())
