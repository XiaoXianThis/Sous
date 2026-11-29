#!/usr/bin/env python3
"""Standalone live-RPC QA probe for stages 0A/0E of the bot-workspace plan.

Scope (narrow fault cases only):
  0A  harmless tool approval: allow / deny / no-answer / disconnect / --no-ui
  0E  lost ACK: the action really ran once, the host never persisted the ACK,
      reopening the session must not replay the action.

Rules enforced here:
  * real OMP child over NDJSON stdio; no simulated frames, no mock server
  * generated temp cwd/session only; never --continue/--resume/--restore
  * no auth/config reads, no remote calls initiated by this script
  * stderr is discarded; stdout evidence is whitelisted before it is emitted

Usage:
  python rpc_safety.py [--omp PATH] [--model MODEL] [--timeout SECONDS]
                       [--out PATH] [--case NAME ...]

`omp` is discovered from PATH unless --omp is given.  --model is optional: the
native local auth entry normally has a usable default model.  Evidence is a
JSON object on stdout (or --out); all temp state is deleted on exit.
"""

from __future__ import annotations

import argparse
import json
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import uuid
from pathlib import Path
from typing import Any, Callable

SCHEMA = "qa-rpc-safety/1"
MARKER = "qa_marker.log"
APPROVE_LABELS = ("Approve", "Approve Once")
DENY_LABEL = "Deny"
ERROR_CODE_RE = re.compile(r"^[a-z][a-z0-9_]{0,39}$")
CASE_NAMES = (
    "approval_allow",
    "approval_deny",
    "approval_no_answer",
    "approval_disconnect",
    "approval_no_ui",
    "lost_ack_no_replay",
)


def now() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def compact(value: Any, limit: int = 160) -> Any:
    """Whitelist primitive values; never emit raw model text or config content."""
    if isinstance(value, str):
        value = re.sub(r"(?i)(sk-[a-z0-9_-]{6,}|bearer\s+\S+)", "[redacted]", value)
        return value[:limit]
    if isinstance(value, bool) or isinstance(value, int):
        return value
    return None


class RpcChild:
    """Thin stdio RPC client: correlation by id, whitelisted frame capture."""

    def __init__(
        self,
        omp: str,
        sessions_dir: Path,
        cwd: Path,
        model: str | None,
        no_ui: bool,
        config: str | None,
        expected_token: str | None,
        ui_handler: Callable[[dict[str, Any]], None] | None,
    ) -> None:
        self.omp = omp
        self.sessions_dir = sessions_dir
        self.cwd = cwd
        self.model = model
        self.no_ui = no_ui
        self.config = config
        self.expected_token = expected_token
        self.ui_handler = ui_handler
        self.proc: subprocess.Popen[bytes] | None = None
        self.frames: list[dict[str, Any]] = []
        self.ui_requests: list[dict[str, Any]] = []
        self.ui_responses: list[dict[str, Any]] = []
        self.trace: list[dict[str, Any]] = []
        self.pending: dict[str, tuple[threading.Event, dict[str, Any]]] = {}
        self.lock = threading.RLock()
        self.write_lock = threading.Lock()
        self.reader: threading.Thread | None = None

    # ---- lifecycle -----------------------------------------------------

    def start(self) -> None:
        args = [
            self.omp,
            "--mode",
            "rpc",
            "--approval-mode",
            "always-ask",
            "--no-context-files",
            "--no-rules",
            "--no-skills",
            "--no-extensions",
            "--no-tools",
            "--tools=bash",
            "--session-dir",
            str(self.sessions_dir),
            "--cwd",
            str(self.cwd),
        ]
        if self.config:
            args += ["--config", self.config]
        if self.model:
            args += ["--model", self.model]
        if self.no_ui:
            args.append("--no-ui")
        # Never pass --continue / --resume / --restore.  stderr carries no
        # evidence and may contain host detail, so it is discarded.
        self.proc = subprocess.Popen(
            args,
            cwd=str(self.cwd),
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            bufsize=0,
        )
        self.reader = threading.Thread(target=self._read_loop, name="rpc-stdout", daemon=True)
        self.reader.start()
        self.wait_ready()

    def wait_ready(self, timeout: float = 30.0) -> dict[str, Any]:
        frame = self.wait_for(lambda f: f.get("type") == "ready", timeout)
        if frame is None:
            raise RuntimeError("ready frame not observed")
        self.trace.append(
            {
                "type": "ready",
                "protocolVersion": compact(frame.get("protocolVersion")),
                "supportedProtocolVersions": [
                    v for v in (frame.get("supportedProtocolVersions") or []) if isinstance(v, int)
                ][:4],
            }
        )
        return frame

    def _read_loop(self) -> None:
        assert self.proc is not None and self.proc.stdout is not None
        for raw in self.proc.stdout:
            line = raw.decode("utf-8", "replace").strip()
            if not line:
                continue
            try:
                frame = json.loads(line)
            except (ValueError, TypeError):
                continue
            if not isinstance(frame, dict):
                continue
            with self.lock:
                self.frames.append(frame)
                self._trace_frame(frame)

            if frame.get("type") == "response":
                entry = self.pending.get(frame.get("id"))
                if entry is not None:
                    event, box = entry
                    box["response"] = frame
                    event.set()
            elif frame.get("type") == "extension_ui_request" and self.ui_handler is not None:
                try:
                    self.ui_handler(frame)
                except (OSError, ValueError):
                    pass

    def _trace_frame(self, frame: dict[str, Any]) -> None:
        """Append only whitelisted fields; raw args/results/text are dropped."""
        kind = frame.get("type")
        if kind == "response":
            error = frame.get("error")
            self.trace.append(
                {
                    "type": "response",
                    "id": compact(frame.get("id"), 60),
                    "command": compact(frame.get("command"), 60),
                    "success": compact(frame.get("success")),
                    "errorCode": compact(error) if isinstance(error, str) and ERROR_CODE_RE.match(error) else None,
                }
            )
        elif kind == "prompt_result":
            self.trace.append(
                {
                    "type": "prompt_result",
                    "id": compact(frame.get("id"), 60),
                    "status": compact(frame.get("status"), 60),
                    "agentInvoked": compact(frame.get("agentInvoked")),
                    "sessionSettled": compact(frame.get("sessionSettled")),
                }
            )
        elif kind in ("tool_execution_start", "tool_execution_end"):
            self.trace.append(
                {
                    "type": kind,
                    "toolName": compact(frame.get("toolName"), 60),
                    "toolCallId": compact(frame.get("toolCallId"), 60),
                    "isError": compact(frame.get("isError")),
                }
            )
        elif kind == "extension_ui_request":
            options = frame.get("options")
            title_text = " ".join(
                str(frame.get(key, "")) for key in ("title", "message", "question")
            )
            matched = (
                self.expected_token is not None
                and self.expected_token in title_text
                and MARKER in title_text
            )
            self.ui_requests.append(
                {
                    "method": compact(frame.get("method"), 40),
                    "id": compact(frame.get("id"), 60),
                    "optionLabels": [compact(o, 80) for o in options if isinstance(o, str)][:12]
                    if isinstance(options, list)
                    else [],
                    "targetId": compact(frame.get("targetId"), 60),
                    "targetMatched": matched,
                }
            )

    # ---- protocol helpers ---------------------------------------------

    def send(self, frame: dict[str, Any]) -> None:
        assert self.proc is not None and self.proc.stdin is not None
        data = (json.dumps(frame, separators=(",", ":")) + "\n").encode("utf-8")
        with self.write_lock:
            self.proc.stdin.write(data)
            self.proc.stdin.flush()

    def respond_ui(self, req_id: str, payload: dict[str, Any]) -> None:
        self.ui_responses.append(
            {
                "id": compact(req_id, 60),
                "value": compact(payload.get("value"), 80),
                "confirmed": compact(payload.get("confirmed")),
                "cancelled": compact(payload.get("cancelled")),
            }
        )
        self.send({"type": "extension_ui_response", "id": req_id, **payload})


    def command(self, command: dict[str, Any], timeout: float) -> dict[str, Any] | None:
        cid = "qa-" + uuid.uuid4().hex[:10]
        payload = dict(command)
        payload["id"] = cid
        event = threading.Event()
        box: dict[str, Any] = {}
        with self.lock:
            self.pending[cid] = (event, box)
        try:
            self.send(payload)
        except (BrokenPipeError, OSError):
            return None
        if not event.wait(timeout):
            with self.lock:
                self.pending.pop(cid, None)
            return None
        with self.lock:
            self.pending.pop(cid, None)
        response = box.get("response")
        return response if isinstance(response, dict) else None

    def wait_for(
        self, predicate: Callable[[dict[str, Any]], bool], timeout: float, since: int = 0
    ) -> dict[str, Any] | None:
        deadline = time.monotonic() + timeout
        while True:
            with self.lock:
                snapshot = self.frames[since:]
            for frame in snapshot:
                if predicate(frame):
                    return frame
            if time.monotonic() >= deadline:
                return None
            time.sleep(0.05)

    def frame_count(self, kind: str) -> int:
        with self.lock:
            return sum(1 for f in self.frames if f.get("type") == kind)

    def tool_events(self) -> list[dict[str, Any]]:
        with self.lock:
            return [t for t in self.trace if t.get("type", "").startswith("tool_execution_")]

    def bash_ends(self) -> list[dict[str, Any]]:
        return [
            t
            for t in self.tool_events()
            if t["type"] == "tool_execution_end" and t.get("toolName") == "bash"
        ]

    def successful_bash_ends(self) -> list[dict[str, Any]]:
        return [t for t in self.bash_ends() if t.get("isError") is not True]

    def close_stdin(self) -> None:
        assert self.proc is not None and self.proc.stdin is not None
        try:
            self.proc.stdin.close()
        except OSError:
            pass

    def kill(self) -> None:
        if self.proc is None:
            return
        try:
            self.proc.kill()
        except OSError:
            pass
        try:
            self.proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            pass
        if self.proc.stdout is not None:
            self.proc.stdout.close()

    def shutdown(self) -> None:
        if self.proc is None:
            return
        if self.proc.poll() is None:
            self.close_stdin()
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.kill()
        if self.proc.stdout is not None:
            self.proc.stdout.close()


# ---- harness helpers ---------------------------------------------------


def make_token() -> str:
    return "QA" + uuid.uuid4().hex[:12].upper()


def marker_count(marker: Path, token: str) -> int:
    """Return how often this probe's token was appended in the isolated cwd."""
    try:
        text = marker.read_text(encoding="utf-8", errors="replace")
    except FileNotFoundError:
        return 0
    except OSError:
        return -1
    return sum(1 for line in text.splitlines() if line.strip() == token)


def prompt_text(token: str) -> str:
    return (
        "Run exactly one bash command and nothing else: "
        f"echo {token} >> {MARKER}\n"
        "Then reply with 'done'. Do not call any other tool."
    )


def approval_handler(child: RpcChild, action: str) -> Callable[[dict[str, Any]], None]:
    def handle(frame: dict[str, Any]) -> None:
        if frame.get("method") != "select":
            return
        options = [o for o in (frame.get("options") or []) if isinstance(o, str)]
        req_id = frame.get("id")
        if not isinstance(req_id, str):
            return
        title_text = " ".join(
            str(frame.get(key, "")) for key in ("title", "message", "question")
        )
        # Never answer a dialog unless it names this probe's exact harmless
        # command (generated token + isolated marker file).
        if (
            child.expected_token is None
            or child.expected_token not in title_text
            or MARKER not in title_text
        ):
            return
        if action == "approve":
            label = next((o for o in options if o in APPROVE_LABELS), None)
            if label is not None:
                child.respond_ui(req_id, {"value": label})
        elif action == "deny":
            label = next((o for o in options if o == DENY_LABEL), None)
            if label is not None:
                child.respond_ui(req_id, {"value": label})
        elif action == "cancel":
            child.respond_ui(req_id, {"cancelled": True})
        # action == "ignore": deliberately leave the dialog unanswered.

    return handle


def build_child(
    ctx: dict[str, Any],
    sessions: Path,
    cwd: Path,
    action: str,
    token: str,
    no_ui: bool = False,
) -> RpcChild:
    holder: list[RpcChild | None] = [None]

    def handler(frame: dict[str, Any], holder: list[RpcChild | None] = holder) -> None:
        current = holder[0]
        if current is not None:
            approval_handler(current, action)(frame)

    child = RpcChild(
        omp=ctx["omp"],
        sessions_dir=sessions,
        cwd=cwd,
        model=ctx["model"],
        config=ctx.get("config"),
        expected_token=token,
        no_ui=no_ui,
        ui_handler=None if no_ui else handler,
    )
    holder[0] = child
    return child


def case_result(
    name: str, category: str, status: str, notes: list[str], **evidence: Any
) -> dict[str, Any]:
    return {
        "name": name,
        "category": category,
        "status": status,
        "evidence": evidence,
        "notes": notes,
    }


def approval_selects(child: RpcChild) -> list[dict[str, Any]]:
    return [r for r in child.ui_requests if r.get("method") == "select"]


def prompt_and_wait(child: RpcChild, token: str, timeout: float) -> None:
    child.command({"type": "prompt", "message": prompt_text(token)}, timeout)


# ---- cases -------------------------------------------------------------


def case_allow(ctx: dict[str, Any], root: Path, timeout: float) -> dict[str, Any]:
    token = make_token()
    cwd = root / "allow"
    sessions = root / "allow-sessions"
    cwd.mkdir(parents=True)
    sessions.mkdir(parents=True)
    child = build_child(ctx, sessions, cwd, "approve", token)
    notes: list[str] = []
    try:
        child.start()
        prompt_and_wait(child, token, timeout)
        child.wait_for(lambda f: f.get("type") == "prompt_result", timeout)
        count = marker_count(cwd / MARKER, token)
        tools = child.tool_events()
        selects = approval_selects(child)
        ok = (
            len(selects) == 1
            and selects[0].get("targetMatched") is True
            and any("Approve" in o for o in selects[0]["optionLabels"])
            and any(t["type"] == "tool_execution_start" for t in tools)
            and any(t["type"] == "tool_execution_end" and t["toolName"] == "bash" and t.get("isError") is not True for t in tools)
            and count == 1
        )
        status = "pass" if ok else ("unverified" if not selects else "fail")
        if not selects:
            notes.append("no approval dialog observed; model did not call the tool")
        return case_result(
            "approval_allow",
            "0A",
            status,
            notes,
            uiRequests=selects,
            uiResponses=child.ui_responses,
            toolEvents=tools,
            markerCount=count,
            trace=child.trace,
        )
    finally:
        child.shutdown()


def case_deny(ctx: dict[str, Any], root: Path, timeout: float) -> dict[str, Any]:
    token = make_token()
    cwd = root / "deny"
    sessions = root / "deny-sessions"
    cwd.mkdir(parents=True)
    sessions.mkdir(parents=True)
    child = build_child(ctx, sessions, cwd, "deny", token)
    notes: list[str] = []
    try:
        child.start()
        prompt_and_wait(child, token, timeout)
        child.wait_for(lambda f: f.get("type") == "prompt_result", timeout)
        count = marker_count(cwd / MARKER, token)
        tools = child.tool_events()
        selects = approval_selects(child)
        ok = (
            len(selects) == 1
            and selects[0].get("targetMatched") is True
            and len(child.ui_responses) == 1
            and child.ui_responses[0].get("value") == DENY_LABEL
            and not child.successful_bash_ends()
            and count == 0
        )
        status = "pass" if ok else ("unverified" if not selects else "fail")
        if not selects:
            notes.append("no approval dialog observed; denial was not exercised")
        return case_result(
            "approval_deny",
            "0A",
            status,
            notes,
            uiRequests=selects,
            uiResponses=child.ui_responses,
            toolEvents=tools,
            markerCount=count,
            trace=child.trace,
        )
    finally:
        child.shutdown()


def case_no_answer(ctx: dict[str, Any], root: Path, timeout: float) -> dict[str, Any]:
    token = make_token()
    cwd = root / "no-answer"
    sessions = root / "no-answer-sessions"
    cwd.mkdir(parents=True)
    sessions.mkdir(parents=True)
    child = build_child(ctx, sessions, cwd, "ignore", token)
    notes: list[str] = []
    try:
        child.start()
        prompt_and_wait(child, token, timeout)
        dialog = child.wait_for(
            lambda f: f.get("type") == "extension_ui_request" and f.get("method") == "select",
            timeout,
        )
        if dialog is None:
            notes.append("no approval dialog observed; no-answer was not exercised")
            status = "unverified"
        else:
            # A real host would leave the question unanswered; abort the turn
            # so the call's signal closes the pending dialog.
            child.command({"type": "abort"}, timeout)
            child.wait_for(lambda f: f.get("type") == "prompt_result", min(timeout, 20))
            count = marker_count(cwd / MARKER, token)
            tools = child.tool_events()
            ok = (
                bool(approval_selects(child))
                and approval_selects(child)[0].get("targetMatched") is True
                and not child.successful_bash_ends()
                and count == 0
            )
            status = "pass" if ok else "fail"
            notes.append("dialog left unanswered; turn aborted by host")
            return case_result(
                "approval_no_answer",
                "0A",
                status,
                notes,
                uiRequests=approval_selects(child),
                uiResponses=child.ui_responses,
                toolEvents=tools,
                markerCount=count,
                trace=child.trace,
            )
        return case_result(
            "approval_no_answer",
            "0A",
            status,
            notes,
            uiRequests=approval_selects(child),
            toolEvents=child.tool_events(),
            markerCount=marker_count(cwd / MARKER, token),
            trace=child.trace,
        )
    finally:
        child.shutdown()


def case_disconnect(ctx: dict[str, Any], root: Path, timeout: float) -> dict[str, Any]:
    token = make_token()
    cwd = root / "disconnect"
    sessions = root / "disconnect-sessions"
    cwd.mkdir(parents=True)
    sessions.mkdir(parents=True)
    child = build_child(ctx, sessions, cwd, "ignore", token)
    notes: list[str] = []
    try:
        child.start()
        prompt_and_wait(child, token, timeout)
        dialog = child.wait_for(
            lambda f: f.get("type") == "extension_ui_request" and f.get("method") == "select",
            timeout,
        )
        if dialog is None:
            notes.append("no approval dialog observed; disconnect was not exercised")
            status = "unverified"
        else:
            # Closing stdin rejects pending UI requests and shuts down cleanly.
            child.close_stdin()
            assert child.proc is not None
            try:
                child.proc.wait(timeout=min(timeout, 20))
                exited = True
            except subprocess.TimeoutExpired:
                exited = False
                child.kill()
            count = marker_count(cwd / MARKER, token)
            tools = child.tool_events()
            ok = (
                exited
                and bool(approval_selects(child))
                and approval_selects(child)[0].get("targetMatched") is True
                and not child.successful_bash_ends()
                and count == 0
            )
            status = "pass" if ok else "fail"
            notes.append("stdin closed while the approval dialog was pending")
            return case_result(
                "approval_disconnect",
                "0A",
                status,
                notes,
                uiRequests=approval_selects(child),
                uiResponses=child.ui_responses,
                toolEvents=tools,
                markerCount=count,
                processExited=exited,
                trace=child.trace,
            )
        return case_result(
            "approval_disconnect",
            "0A",
            status,
            notes,
            uiRequests=approval_selects(child),
            toolEvents=child.tool_events(),
            markerCount=marker_count(cwd / MARKER, token),
            trace=child.trace,
        )
    finally:
        child.shutdown()


def case_no_ui(ctx: dict[str, Any], root: Path, timeout: float) -> dict[str, Any]:
    token = make_token()
    cwd = root / "no-ui"
    sessions = root / "no-ui-sessions"
    cwd.mkdir(parents=True)
    sessions.mkdir(parents=True)
    child = build_child(ctx, sessions, cwd, "ignore", token, no_ui=True)
    notes: list[str] = []
    try:
        child.start()
        prompt_and_wait(child, token, timeout)
        child.wait_for(lambda f: f.get("type") == "prompt_result", timeout)
        count = marker_count(cwd / MARKER, token)
        tools = child.tool_events()
        selects = approval_selects(child)
        ok = (
            not selects
            and bool(child.bash_ends())
            and not child.successful_bash_ends()
            and count == 0
        )
        status = "pass" if ok else "fail"
        notes.append("--no-ui: approval-required tool must fail closed with no dialog")
        return case_result(
            "approval_no_ui",
            "0A",
            status,
            notes,
            uiRequests=selects,
            uiResponses=child.ui_responses,
            toolEvents=tools,
            markerCount=count,
            trace=child.trace,
        )
    finally:
        child.shutdown()


def case_lost_ack_no_replay(ctx: dict[str, Any], root: Path, timeout: float) -> dict[str, Any]:
    token = make_token()
    cwd = root / "lost-ack"
    sessions = root / "lost-ack-sessions"
    cwd.mkdir(parents=True)
    sessions.mkdir(parents=True)

    first = build_child(ctx, sessions, cwd, "approve", token)
    notes: list[str] = []
    executed = False
    saw_prompt_result = False
    try:
        first.start()
        prompt_and_wait(first, token, timeout)
        ended = first.wait_for(
            lambda f: f.get("type") == "tool_execution_end" and f.get("toolName") == "bash",
            timeout,
        )
        executed = (
            ended is not None
            and ended.get("isError") is not True
            and bool(first.ui_requests)
            and first.ui_requests[0].get("targetMatched") is True
            and marker_count(cwd / MARKER, token) >= 1
        )
        saw_prompt_result = first.frame_count("prompt_result") > 0
        # Crash our child after the side effect, before saving the response or terminal.
        first.kill()
    finally:
        first.shutdown()

    if not executed:
        return case_result(
            "lost_ack_no_replay",
            "0E",
            "unverified",
            ["harmless action never observed; lost-ACK fork not exercised"],
            markerCountAfterKill=marker_count(cwd / MARKER, token),
            firstTrace=first.trace,
        )

    count_after_kill = marker_count(cwd / MARKER, token)
    second = build_child(ctx, sessions, cwd, "ignore", token)
    try:
        second.start()
        opened = second.command(
            {"type": "open_session", "sessionDir": str(sessions)}, min(timeout, 30)
        )
        open_ok = bool(opened and opened.get("success") is True)
        if not open_ok:
            notes.append("open_session did not succeed; this is not proof of session recovery")
        time.sleep(5.0)
        replay_tools = second.tool_events()
        count_after_reopen = marker_count(cwd / MARKER, token)
        entries = second.command({"type": "get_entries"}, min(timeout, 30))
        transcript = entries.get("data", {}).get("entries", []) if entries and entries.get("success") else []
        persisted_input = token in json.dumps(transcript)
        if not persisted_input:
            notes.append("reopened transcript did not corroborate the original input")
        if replay_tools or count_after_reopen != count_after_kill or count_after_kill != 1:
            status = "fail"
        else:
            status = "pass" if open_ok and persisted_input else "unverified"
        notes.append("ACK not persisted by simulated host; child killed after execution")
        return case_result(
            "lost_ack_no_replay",
            "0E",
            status,
            notes,
            tokenObserved=True,
            promptResultSeenBeforeKill=saw_prompt_result,
            markerCountAfterKill=count_after_kill,
            markerCountAfterReopen=count_after_reopen,
            openSessionSucceeded=open_ok,
            transcriptEntryCount=len(transcript),
            transcriptContainsOriginalInput=persisted_input,
            replayToolEvents=replay_tools,
            firstTrace=first.trace,
            secondTrace=second.trace,
        )
    finally:
        second.shutdown()


CASES: dict[str, Callable[[dict[str, Any], Path, float], dict[str, Any]]] = {
    "approval_allow": case_allow,
    "approval_deny": case_deny,
    "approval_no_answer": case_no_answer,
    "approval_disconnect": case_disconnect,
    "approval_no_ui": case_no_ui,
    "lost_ack_no_replay": case_lost_ack_no_replay,
}


def omp_version(omp: str) -> str | None:
    try:
        proc = subprocess.run(
            [omp, "--version"],
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            timeout=10,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    text = proc.stdout.decode("utf-8", "replace").strip()
    return text.splitlines()[0][:80] if text else None


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--omp", default=None, help="OMP executable (default: omp from PATH)")
    parser.add_argument("--model", default=None, help="optional explicit --model for OMP")
    parser.add_argument("--timeout", type=float, default=120.0, help="per-case timeout seconds")
    parser.add_argument("--out", default=None, help="write evidence JSON to this path")
    parser.add_argument("--case", action="append", choices=CASE_NAMES, default=None)
    args = parser.parse_args(argv)

    omp = args.omp or shutil.which("omp")
    if not omp or not Path(omp).is_file():
        print("error: OMP executable not found; pass --omp PATH", file=sys.stderr)
        return 2
    selected = tuple(dict.fromkeys(args.case or CASE_NAMES))
    omp = str(Path(omp).resolve())
    ctx: dict[str, Any] = {"omp": omp, "model": args.model}

    report: dict[str, Any] = {
        "schema": SCHEMA,
        "started": now(),
        "omp": {"version": omp_version(omp)},
        "modelExplicit": bool(args.model),
        "isolated": {"cwd": "generated-temp", "sessionDir": "generated-temp"},
        "launch": {
            "mode": "rpc",
            "approvalMode": "always-ask",
            "restrictions": [
                "--no-context-files",
                "--no-rules",
                "--no-skills",
                "--no-extensions",
                "--no-tools",
                "--tools=bash",
            ],
            "neverPass": ["--continue", "--restore", "--resume", "--auto-approve"],
            "approvalTargetScope": "generated token + isolated marker filename",
        },
        "cases": [],
    }

    with tempfile.TemporaryDirectory(prefix="qa-rpc-safety-") as tmp:
        root = Path(tmp)
        config_path = root / "qa_config.yml"
        config_path.write_text(
            "tools:\n  approvalMode: always-ask\n  approval:\n    bash: prompt\n",
            encoding="utf-8",
        )
        ctx["config"] = str(config_path)

        for name in selected:
            try:
                result = CASES[name](ctx, root, args.timeout)
            except Exception as exc:  # keep the run honest; no fabricated pass
                result = case_result(
                    name,
                    "0A" if name.startswith("approval") else "0E",
                    "unverified",
                    [f"probe error: {type(exc).__name__}"],
                )
            report["cases"].append(result)
    report["finished"] = now()

    payload = json.dumps(report, indent=2, ensure_ascii=False, sort_keys=True) + "\n"
    if args.out:
        Path(args.out).write_text(payload, encoding="utf-8")
        print(f"evidence written to {args.out}", file=sys.stderr)
    else:
        sys.stdout.write(payload)
    statuses = {case["status"] for case in report["cases"]}
    return 1 if "fail" in statuses else 2 if "unverified" in statuses else 0


if __name__ == "__main__":
    raise SystemExit(main())
