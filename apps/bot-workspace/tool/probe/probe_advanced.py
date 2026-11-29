#!/usr/bin/env python3
"""Safe RPC probe for the installed OMP CLI.

All subprocesses run in a fresh temporary directory. The default ``protocol``
scenario sends only inspection commands. Other scenarios use the configured
model with harmless noop tools (`probe_noop`, `echo`, a text-only child agent).
No credentials, raw stderr or raw message text are printed: reports contain
only whitelisted frame metrics and exact safe identifiers.

Usage:
    python probe_advanced.py --scenario protocol
    python probe_advanced.py --scenario task-tree --timeout 120
    python probe_advanced.py --scenario all --timeout 120
"""

from __future__ import annotations

import argparse
import json
import os
import queue
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from collections import Counter
from pathlib import Path
from typing import Any, Callable

Frame = dict[str, Any]

_SENSITIVE = re.compile(
    r"(api[_-]?key|token|secret|password|credential|authorization|\bauth\b)", re.I
)
_HELP_FLAGS = (
    "--mode", "--no-ui", "--no-tools", "--tools", "--auto-approve",
    "--approval-mode", "--profile", "--config", "--session-dir", "--resume",
    "--restore", "--add-dir", "--no-extensions", "--no-skills", "--no-rules",
    "--no-context-files", "--offline", "--no-judge", "--no-spotlight",
    "--no-lsp", "--no-pty", "--allow-home", "--no-session", "--cwd",
)
_SCALARS = (
    "id", "command", "success", "messageId", "toolCallId", "toolName",
    "isError", "chunkId", "index", "count", "byteLength", "protocolVersion",
    "maxFrameBytes", "maxReassembledFrameBytes", "supportsBashExcludeFromContext",
    "messageCount", "isTerminal", "yielded", "awaitingAsyncWork", "method",
    "value", "confirmed", "status", "agent", "agentSource", "parentToolCallId",
    "detached", "fromByte", "nextByte", "reset", "agentInvoked", "sessionSettled",
)
_DATA_SCALARS = (
    "toolNames", "level", "events", "messageUpdates", "protocolVersion",
    "agentInvoked", "cancelled", "success",
)
_APPROVAL_OPTIONS = {"Approve", "Approve bash for this session", "Deny"}
_KNOWN_AGENTS = {
    "task", "workspace-probe-lead", "workspace-probe-member",
}
_KNOWN_AGENT_SOURCES = {"bundled", "project", "user"}
_KNOWN_STATUSES = {
    "pending", "running", "completed", "failed", "aborted",
    "started", "cancelled", "error", "interrupted",
}

def _known(value: Any, allowed: set[str]) -> Any:
    return value if isinstance(value, str) and value in allowed else "<other>"

NOOP_TOOL: Frame = {
    "name": "probe_noop",
    "label": "Probe No-op",
    "description": "Return a fixed harmless string; no filesystem or network access.",
    "parameters": {
        "type": "object",
        "properties": {"message": {"type": "string"}},
        "required": ["message"],
        "additionalProperties": False,
    },
}

LEAD_AGENT = """---
name: workspace-probe-lead
description: Depth-2 probe lead that spawns a member
tools: [task]
spawns: [workspace-probe-member]
model:
  - "@task"
thinkingLevel: auto
---
You are the probe lead. Call the task tool exactly once with agent \
workspace-probe-member and assignment "Reply with exactly PROBE_MEMBER_OK. \
Do not edit files." Then reply with the member result only.
"""

MEMBER_AGENT = """---
name: workspace-probe-member
description: Depth-2 probe member leaf
tools: []
model:
  - "@task"
thinkingLevel: auto
---
Reply with exactly PROBE_MEMBER_OK. Do not edit files.
"""


def redact(value: Any, _depth: int = 0) -> Any:
    """Drop secret-bearing keys and mask home paths in safe metrics."""
    home = os.path.expanduser("~").replace("\\", "/")
    if _depth > 8:
        return "<depth-limit>"
    if isinstance(value, dict):
        return {
            k: ("<redacted>" if _SENSITIVE.search(str(k)) else redact(v, _depth + 1))
            for k, v in value.items()
        }
    if isinstance(value, list):
        return [redact(v, _depth + 1) for v in value[:60]]
    if isinstance(value, str):
        text = value.replace("\\", "/")
        if home and home.lower() in text.lower():
            text = re.sub(re.escape(home), "<HOME>", text, flags=re.I)
        if len(text) > 300:
            text = text[:300] + "...<truncated>"
        return text
    return value


def safe_data(data: Any) -> Frame:
    if not isinstance(data, dict):
        return {}
    out: Frame = {}
    for key in _DATA_SCALARS:
        if key in data:
            out[key] = data[key]
    if isinstance(data.get("subagents"), list):
        out["subagents"] = [
            {k: s[k] for k in ("id", "agent", "agentSource", "status", "parentToolCallId")
             if isinstance(s, dict) and k in s}
            for s in data["subagents"]
        ]
    return out


def summarize_frame(frame: Frame, _depth: int = 0) -> Frame:
    """Whitelist: no message text, no raw stderr, no config blobs."""
    out: Frame = {"type": frame.get("type")}
    if _depth > 3:
        return out
    for key in _SCALARS:
        if key in frame:
            out[key] = frame[key]
    for key in ("supportedProtocolVersions", "toolNames"):
        if key in frame:
            out[key] = frame[key]
    if isinstance(frame.get("options"), list):
        options = frame["options"]
        out["options"] = [o for o in options if o in _APPROVAL_OPTIONS]
        out["option_count"] = len(options)
    if isinstance(frame.get("arguments"), dict):
        out["argument_keys"] = sorted(str(k) for k in frame["arguments"])
    if isinstance(frame.get("data"), dict):
        out["data"] = safe_data(frame["data"])
    payload = frame.get("payload")
    if isinstance(payload, dict):
        summary: Frame = {}
        for key in ("id", "index", "parentToolCallId", "detached"):
            if key in payload:
                summary[key] = payload[key]
        for key, allowed in (
            ("agent", _KNOWN_AGENTS),
            ("agentSource", _KNOWN_AGENT_SOURCES),
            ("status", _KNOWN_STATUSES),
        ):
            if key in payload:
                summary[key] = _known(payload[key], allowed)
        for key in ("task", "assignment"):
            if key in payload:
                summary[key + "_length"] = len(str(payload[key]))
        if isinstance(payload.get("progress"), dict):
            summary["progress_status"] = payload["progress"].get("status")
        event = payload.get("event")
        if isinstance(event, dict):
            summary["event"] = summarize_frame(event, _depth + 1)
        out["payload"] = summary
    if isinstance(frame.get("messages"), list):
        out["messageCount"] = len(frame["messages"])
    return out


class RpcProcess:
    """Thin JSONL stdio client with a reader thread (works on Windows)."""

    def __init__(self, omp: str, flags: list[str], cwd: Path) -> None:
        self.cmd = [omp, *flags]
        self.cwd = cwd
        self.frames: list[Frame] = []
        self._inbox: queue.Queue[Frame] = queue.Queue()
        self._stderr_lines = 0
        self._proc: subprocess.Popen[str] | None = None

    def start(self) -> None:
        self._proc = subprocess.Popen(
            self.cmd,
            cwd=str(self.cwd),
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            encoding="utf-8",
            errors="replace",
            bufsize=1,
        )
        threading.Thread(target=self._pump_stdout, daemon=True).start()
        threading.Thread(target=self._pump_stderr, daemon=True).start()

    def _pump_stdout(self) -> None:
        assert self._proc is not None and self._proc.stdout is not None
        for raw in self._proc.stdout:
            line = raw.rstrip("\r\n")
            if not line:
                continue
            try:
                obj = json.loads(line)
            except json.JSONDecodeError:
                obj = {"type": "_unparsed"}
            if not isinstance(obj, dict):
                obj = {"type": "_non_object"}
            self.frames.append(obj)
            self._inbox.put(obj)

    def _pump_stderr(self) -> None:
        assert self._proc is not None and self._proc.stderr is not None
        for _ in self._proc.stderr:
            self._stderr_lines += 1

    def send(self, frame: Frame) -> None:
        assert self._proc is not None and self._proc.stdin is not None
        self._proc.stdin.write(json.dumps(frame, separators=(",", ":")) + "\n")
        self._proc.stdin.flush()

    def next_frame(self, timeout: float) -> Frame | None:
        try:
            return self._inbox.get(timeout=max(0.01, timeout))
        except queue.Empty:
            return None

    def collect(self, predicate: Callable[[Frame], bool], timeout: float) -> Frame | None:
        deadline = time.monotonic() + timeout
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return None
            frame = self.next_frame(remaining)
            if frame is None:
                return None
            if predicate(frame):
                return frame

    def collect_all(self, timeout: float, stop: Callable[[Frame], bool]) -> None:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            frame = self.next_frame(deadline - time.monotonic())
            if frame is None:
                break
            if stop(frame):
                break

    def close(self) -> int:
        if self._proc is None:
            return 0
        try:
            self._proc.stdin.close()  # type: ignore[union-attr]
        except Exception:
            pass
        try:
            return self._proc.wait(timeout=8)
        except subprocess.TimeoutExpired:
            self._proc.terminate()
            try:
                return self._proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self._proc.kill()
                return self._proc.wait(timeout=5)


def is_response(frame: Frame, ident: str) -> bool:
    return frame.get("type") == "response" and frame.get("id") == ident


def base_flags(work: Path, mode: str, extra: list[str]) -> list[str]:
    return [
        "--mode", mode,
        f"--session-dir={work / 'sessions'}",
        "--no-session",
        *extra,
    ]


def start_ready(
    omp: str, flags: list[str], work: Path, timeout: float
) -> tuple[RpcProcess, Frame | None]:
    proc = RpcProcess(omp, flags, work)
    proc.start()
    ready = proc.collect(lambda f: f.get("type") == "ready", min(timeout, 20))
    return proc, ready


def cli_help_flags(omp: str) -> dict[str, str]:
    """Exact installed-CLI help lines for isolation/security relevant flags."""
    try:
        text = subprocess.run(
            [omp, "--help"], capture_output=True, text=True, timeout=20
        ).stdout
    except (OSError, subprocess.SubprocessError):
        return {}
    found: dict[str, str] = {}
    for line in text.splitlines():
        stripped = line.strip()
        token = stripped.split(maxsplit=1)[0] if stripped else ""
        for flag in _HELP_FLAGS:
            if flag not in found and (token == flag or token.startswith(flag + "=")):
                found[flag] = stripped
    return found


def cli_version(omp: str) -> str:
    try:
        out = subprocess.run(
            [omp, "--version"], capture_output=True, text=True, timeout=20
        ).stdout.strip()
        return out.splitlines()[0] if out else "not verified"
    except (OSError, subprocess.SubprocessError):
        return "not verified"


def finish(proc: RpcProcess, report: Frame) -> Frame:
    report["exit_code"] = proc.close()
    report["stderr_line_count"] = proc._stderr_lines
    return report


def scenario_protocol(omp: str, root: Path, timeout: float) -> Frame:
    """State/protocol commands only; no model call, no tool execution."""
    work = root / "protocol"
    work.mkdir(parents=True, exist_ok=True)
    flags = base_flags(work, "rpc", ["--no-tools"])
    report: Frame = {"flags": flags}
    proc: RpcProcess | None = None
    try:
        proc, ready = start_ready(omp, flags, work, timeout)
        report["ready"] = summarize_frame(ready or {})
        commands: list[Frame] = [
            {"id": "p_evt", "type": "set_event_filter",
             "events": None, "messageUpdates": "delta"},
            {"id": "p_tools", "type": "set_host_tools", "tools": [NOOP_TOOL]},
            {"id": "p_sub", "type": "set_subagent_subscription", "level": "events"},
            {"id": "p_list", "type": "get_subagents"},
            {"id": "p_state", "type": "get_state"},
        ]
        responses: dict[str, Frame] = {}
        for command in commands:
            proc.send(command)
            reply = proc.collect(
                lambda f, ident=command["id"]: is_response(f, ident),
                min(timeout, 20),
            )
            responses[command["type"]] = summarize_frame(reply or {})
        # Negotiate last: v2 may chunk later oversized frames, which this
        # minimal reader does not reassemble.
        proc.send({"id": "p_neg", "type": "negotiate_protocol", "protocolVersion": 2})
        responses["negotiate_protocol"] = summarize_frame(
            proc.collect(lambda f: is_response(f, "p_neg"), min(timeout, 20)) or {}
        )
        report["responses"] = responses
        report["verified"] = {
            "ready_frame": ready is not None,
            "protocol_v2_advertised": bool(
                ready and 2 in ready.get("supportedProtocolVersions", [])
            ),
            "set_host_tools_under_no_tools": bool(
                responses.get("set_host_tools", {}).get("success")
            ),
            "event_filter_delta_echo": responses.get("set_event_filter", {}).get(
                "data", {}
            ).get("messageUpdates"),
            "subagent_subscription_echo": responses.get(
                "set_subagent_subscription", {}
            ).get("data", {}).get("level"),
            "get_subagents_shape": "data" in responses.get("get_subagents", {}),
        }
    except Exception as exc:
        report["error"] = {"kind": "scenario_exception", "exception_type": type(exc).__name__}
    finally:
        if proc is not None:
            finish(proc, report)
    return report


def scenario_host_tool(omp: str, root: Path, timeout: float) -> Frame:
    """Verify a host tool call + structured result, with --no-tools active."""
    work = root / "host_tool"
    work.mkdir(parents=True, exist_ok=True)
    flags = base_flags(work, "rpc", ["--no-tools"])
    report: Frame = {"flags": flags}
    proc: RpcProcess | None = None
    try:
        proc, ready = start_ready(omp, flags, work, timeout)
        report["ready"] = summarize_frame(ready or {})
        proc.send({"id": "ht_setup", "type": "set_host_tools", "tools": [NOOP_TOOL]})
        proc.collect(lambda f: is_response(f, "ht_setup"), min(timeout, 20))
        proc.send({
            "id": "ht_prompt",
            "type": "prompt",
            "message": (
                "Call the tool named probe_noop exactly once with message 'ping'. "
                "Do not use any other tool. Then answer with the text it returned."
            ),
        })
        call: Frame | None = None
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            frame = proc.next_frame(deadline - time.monotonic())
            if frame is None:
                break
            if (frame.get("type") == "host_tool_call"
                    and frame.get("toolName") == "probe_noop"):
                call = frame
                proc.send({
                    "type": "host_tool_result",
                    "id": frame.get("id"),
                    "result": {
                        "content": [{"type": "text", "text": "PONG_FROM_HOST"}],
                        "details": {"probe": True, "structured": True},
                    },
                })
                break
        proc.collect_all(
            timeout,
            lambda f: f.get("type") == "agent_end" and f.get("isTerminal"),
        )
        frames = proc.frames
        tool_frames = [f for f in frames if str(f.get("type", "")).startswith("tool_execution")]
        ends = [f for f in tool_frames if f.get("type") == "tool_execution_end"]
        report["host_tool_call"] = summarize_frame(call or {})
        report["structured_result_sent"] = {
            "type": "host_tool_result",
            "id": (call or {}).get("id"),
            "result_keys": ["content", "details"],
            "text_token": "PONG_FROM_HOST",
        }
        report["metrics"] = {
            "frame_counts": dict(Counter(f.get("type") for f in frames)),
            "tool_names": sorted({f.get("toolName") for f in tool_frames if f.get("toolName")}),
            "tool_call_ids": sorted(
                {f.get("toolCallId") for f in tool_frames if f.get("toolCallId")}
            ),
            "tool_execution_is_error": [f.get("isError") for f in ends],
            "message_ids": sorted(
                {f.get("messageId") for f in frames if f.get("messageId")}
            ),
        }
        report["verified"] = {
            "host_tool_call_observed": call is not None,
            "tool_execution_frames_observed": bool(tool_frames),
            "agent_end_observed": any(f.get("type") == "agent_end" for f in frames),
        }
    except Exception as exc:
        report["error"] = {"kind": "scenario_exception", "exception_type": type(exc).__name__}
    finally:
        if proc is not None:
            finish(proc, report)
    return report


def _ui_round(
    proc: RpcProcess, prompt_id: str, message: str, confirm: bool,
    timeout: float, expect_ui: bool = True, wait_cap: float | None = None,
) -> Frame:
    start = len(proc.frames)
    proc.send({"id": prompt_id, "type": "prompt", "message": message})
    request: Frame | None = None
    response: Frame | None = None
    wait = timeout if expect_ui else 0.0
    if wait_cap is not None:
        wait = min(wait, wait_cap)
    deadline = time.monotonic() + wait
    while time.monotonic() < deadline:
        frame = proc.next_frame(deadline - time.monotonic())
        if frame is None:
            break
        if (frame.get("type") == "extension_ui_request"
                and frame.get("method") in ("confirm", "select")):
            request = frame
            choice = "Approve" if confirm else "Deny"
            if frame.get("method") == "select":
                # Exact safe selector only: never pick the first/last option.
                if choice in (frame.get("options") or []):
                    response = {
                        "type": "extension_ui_response",
                        "id": frame.get("id"),
                        "value": choice,
                    }
            elif frame.get("method") == "confirm":
                response = {
                    "type": "extension_ui_response",
                    "id": frame.get("id"),
                    "confirmed": confirm,
                }
            if response is not None:
                proc.send(response)
            break
    proc.collect_all(
        timeout,
        lambda f: f.get("type") == "agent_end" and f.get("isTerminal"),
    )
    new_frames = [
        f for f in proc.frames[start:]
        if f.get("type") in {
            "tool_execution_start", "tool_execution_end", "agent_end",
            "extension_ui_request",
        }
    ]
    ends = [f for f in new_frames if f.get("type") == "tool_execution_end"]
    ui_requests = [
        f for f in new_frames
        if f.get("type") == "extension_ui_request"
        and f.get("method") in ("confirm", "select")
    ]
    return {
        "confirm": confirm,
        "ui_request": (
            {k: request[k] for k in ("type", "id", "method") if k in request}
            | ({
                "options": [o for o in request.get("options", [])
                            if o in _APPROVAL_OPTIONS],
                "option_count": len(request.get("options") or []),
            } if isinstance(request.get("options"), list) else {})
        ) if request else None,
        "ui_response_sent": {
            k: response[k] for k in ("type", "id", "value", "confirmed") if k in (response or {})
        } if response else None,
        "metrics": {
            "frame_counts": dict(Counter(f.get("type") for f in new_frames)),
            "tool_names": sorted({
                f.get("toolName") for f in ends
                if f.get("toolName") == "bash"
            }),
            "tool_execution_is_error": [f.get("isError") for f in ends],
            "ui_request_methods": sorted({
                f.get("method") for f in ui_requests
                if f.get("method") in ("confirm", "select")
            }),
        },
        "verified": {
            "ui_request_observed": bool(request or ui_requests),
            "exact_selector_sent": response is not None,
            "tool_execution_end_observed": bool(ends),
            "tool_execution_error": next(
                (f.get("isError") for f in ends), None
            ),
        },
    }


def scenario_ui(
    omp: str, root: Path, timeout: float,
    extra: list[str] | None = None, label: str = "ui",
    expect_ui: bool = True, observe_only: bool = False,
    wait_cap: float | None = None,
) -> Frame:
    """Verify tool-approval UI frames, or observe the native default policy."""
    work = root / label
    work.mkdir(parents=True, exist_ok=True)
    flags = base_flags(
        work, "rpc-ui",
        extra if extra is not None else ["--tools=bash", "--approval-mode=always-ask"],
    )
    report: Frame = {"flags": flags}
    proc: RpcProcess | None = None
    try:
        proc, ready = start_ready(omp, flags, work, timeout)
        report["ready"] = summarize_frame(ready or {})
        message = (
            "Run exactly this shell command with the bash tool: "
            "echo OMP_PROBE_APPROVAL. Report its stdout. Do not run other commands."
        )
        report["reject"] = _ui_round(
            proc, "ui_reject", message, False, timeout,
            expect_ui=expect_ui, wait_cap=wait_cap,
        )
        report["approve"] = _ui_round(
            proc, "ui_approve", message, True, timeout,
            expect_ui=expect_ui, wait_cap=wait_cap,
        )
        reject = report["reject"]["verified"]
        approve = report["approve"]["verified"]
        prompted = bool(reject["ui_request_observed"] or approve["ui_request_observed"])
        executed = bool(
            reject["tool_execution_end_observed"]
            and approve["tool_execution_end_observed"]
        )
        if observe_only:
            report["effective_native_policy"] = (
                "prompted" if prompted else
                ("auto-approved" if executed and
                 reject["tool_execution_error"] is False and
                 approve["tool_execution_error"] is False else "not_verified")
            )
            report["verified"] = {
                "native_policy_observed": report["effective_native_policy"] != "not_verified",
                "tool_execution_observed": executed,
                "no_tool_error": (
                    reject["tool_execution_error"] is False
                    and approve["tool_execution_error"] is False
                ),
                "approval_request_observed": prompted,
            }
        else:
            report["verified"] = {
                "approval_request_observed": prompted,
                "rejection_prevents_execution": reject["tool_execution_error"] is True,
                "approval_enables_execution": approve["tool_execution_error"] is False,
                "exact_selectors_sent": (
                    reject["exact_selector_sent"] and approve["exact_selector_sent"]
                ) if expect_ui else None,
                "approval_bypassed": (
                    not prompted and executed
                    and approve["tool_execution_error"] is False
                ) if not expect_ui else None,
            }
    except Exception as exc:
        report["error"] = {"kind": "scenario_exception", "exception_type": type(exc).__name__}
    finally:
        if proc is not None:
            finish(proc, report)
    return report


def scenario_ui_default(omp: str, root: Path, timeout: float) -> Frame:
    """No --approval-mode override: report the effective native policy."""
    return scenario_ui(
        omp, root, timeout, extra=["--tools=bash"], label="ui_default",
        observe_only=True, wait_cap=min(timeout, 8.0),
    )


def scenario_ui_auto(omp: str, root: Path, timeout: float) -> Frame:
    """Bypass check: --auto-approve must skip the approval dialog."""
    return scenario_ui(
        omp, root, timeout,
        extra=["--tools=bash", "--auto-approve"],
        label="ui_auto", expect_ui=False,
    )


def scenario_subagent(omp: str, root: Path, timeout: float) -> Frame:
    """Single-level child via bundled `task` agent."""
    work = root / "subagent"
    work.mkdir(parents=True, exist_ok=True)
    flags = base_flags(work, "rpc", ["--tools=task"])
    report: Frame = {"flags": flags}
    proc: RpcProcess | None = None
    try:
        proc, ready = start_ready(omp, flags, work, timeout)
        report["ready"] = summarize_frame(ready or {})
        proc.send({"id": "sa_sub", "type": "set_subagent_subscription", "level": "events"})
        report["subscription_response"] = summarize_frame(
            proc.collect(lambda f: is_response(f, "sa_sub"), min(timeout, 20)) or {}
        )
        proc.send({
            "id": "sa_prompt", "type": "prompt",
            "message": (
                "Use the task tool with agent 'task' and give it exactly this task: "
                "'Reply with exactly SUBAGENT_PROBE_OK. Do not edit files.' "
                "Then report the child's result."
            ),
        })
        proc.collect_all(
            timeout, lambda f: f.get("type") == "agent_end" and f.get("isTerminal")
        )
        kinds = Counter(f.get("type") for f in proc.frames)
        report["metrics"] = {
            "frame_counts": dict(kinds),
            "agent_names": sorted({
                _known(f.get("payload", {}).get("agent"), _KNOWN_AGENTS)
                for f in proc.frames
                if f.get("type") == "subagent_lifecycle"
                and f.get("payload", {}).get("agent")
            }),
            "parent_tool_call_ids": sorted({
                f.get("payload", {}).get("parentToolCallId") for f in proc.frames
                if f.get("type") == "subagent_lifecycle"
                and f.get("payload", {}).get("parentToolCallId")
            }),
        }
        report["verified"] = {
            "subagent_lifecycle_observed": kinds.get("subagent_lifecycle", 0) > 0,
            "subagent_progress_observed": kinds.get("subagent_progress", 0) > 0,
            "subagent_event_observed": kinds.get("subagent_event", 0) > 0,
            "agent_end_observed": kinds.get("agent_end", 0) > 0,
        }
    except Exception as exc:
        report["error"] = {"kind": "scenario_exception", "exception_type": type(exc).__name__}
    finally:
        if proc is not None:
            finish(proc, report)
    return report


def scenario_task_tree(omp: str, root: Path, timeout: float) -> Frame:
    """True depth-2 tree with project agents and a temp config overlay."""
    work = root / "task_tree"
    agents = work / ".omp" / "agents"
    agents.mkdir(parents=True, exist_ok=True)
    (agents / "workspace-probe-lead.md").write_text(LEAD_AGENT, encoding="utf-8")
    (agents / "workspace-probe-member.md").write_text(MEMBER_AGENT, encoding="utf-8")
    overlay = work / "probe-config.yml"
    overlay.write_text("task:\n  maxRecursionDepth: 2\n", encoding="utf-8")
    flags = base_flags(
        work, "rpc", ["--tools=task", f"--config={overlay}"]
    )
    report: Frame = {"flags": flags, "agent_names": [
        "workspace-probe-lead", "workspace-probe-member",
    ], "config_overlay": "task.maxRecursionDepth: 2"}
    proc: RpcProcess | None = None
    try:
        proc, ready = start_ready(omp, flags, work, timeout)
        report["ready"] = summarize_frame(ready or {})
        proc.send({"id": "tt_sub", "type": "set_subagent_subscription", "level": "events"})
        proc.collect(lambda f: is_response(f, "tt_sub"), min(timeout, 20))
        proc.send({
            "id": "tt_prompt", "type": "prompt",
            "message": (
                "Use the task tool with agent workspace-probe-lead. "
                "Tell it to complete its assignment. Do not use any other tool."
            ),
        })
        proc.collect_all(
            timeout, lambda f: f.get("type") == "agent_end" and f.get("isTerminal")
        )
        frames = proc.frames
        roots = {
            f.get("toolCallId"): f.get("toolName")
            for f in frames
            if f.get("type") == "tool_execution_start" and f.get("toolName") == "task"
        }
        nested: dict[str, str] = {}
        for f in frames:
            if f.get("type") != "subagent_event":
                continue
            payload = f.get("payload") or {}
            event = payload.get("event") or {}
            if (event.get("type") == "tool_execution_start"
                    and event.get("toolName") == "task"
                    and event.get("toolCallId")):
                nested[event["toolCallId"]] = payload.get("id")
        lifecycles: list[Frame] = []
        for f in frames:
            if f.get("type") != "subagent_lifecycle":
                continue
            payload = f.get("payload") or {}
            parent = payload.get("parentToolCallId")
            if parent in roots:
                kind = "root"
            elif parent in nested:
                kind = "lead"
            else:
                kind = "unmatched"
            lifecycles.append({
                "id": payload.get("id"),
                "agent": _known(payload.get("agent"), _KNOWN_AGENTS),
                "agentSource": _known(
                    payload.get("agentSource"), _KNOWN_AGENT_SOURCES
                ),
                "status": _known(payload.get("status"), _KNOWN_STATUSES),
                "index": payload.get("index"),
                "detached": payload.get("detached"),
                "parentToolCallId": parent,
                "parent_kind": kind,
                "parent_agent_id": nested.get(parent),
            })
        order: list[tuple[str, str, str]] = [
            (lc["agent"], lc["status"], lc["id"]) for lc in lifecycles
        ]
        chains: list[Frame] = []
        for lead in (lc for lc in lifecycles
                     if lc["agent"] == "workspace-probe-lead"
                     and lc["status"] == "started" and lc["parent_kind"] == "root"):
            lead_id = lead["id"]
            member_started = next(
                (lc for lc in lifecycles if lc["agent"] == "workspace-probe-member"
                 and lc["status"] == "started" and str(lc["id"]).startswith(lead_id + ".")
                 and lc["parent_kind"] == "lead"), None
            )
            member_done = next(
                (lc for lc in lifecycles if lc["agent"] == "workspace-probe-member"
                 and lc["status"] in ("completed", "failed", "aborted")
                 and lc["id"] == (member_started or {}).get("id")), None
            )
            lead_done = next(
                (lc for lc in lifecycles if lc["agent"] == "workspace-probe-lead"
                 and lc["status"] in ("completed", "failed", "aborted")
                 and lc["id"] == lead_id), None
            )
            steps = [
                ("workspace-probe-lead", "started", lead_id),
                ("workspace-probe-member", "started", (member_started or {}).get("id")),
                ("workspace-probe-member", (member_done or {}).get("status"),
                 (member_done or {}).get("id")),
                ("workspace-probe-lead", (lead_done or {}).get("status"), lead_id),
            ]
            indices = [order.index(step) if step in order else -1 for step in steps]
            ordered = all(a < b for a, b in zip(indices, indices[1:]))
            chains.append({
                "root_tool_call_id": lead["parentToolCallId"],
                "lead_id": lead_id,
                "lead_tool_call_id": (member_started or {}).get("parentToolCallId"),
                "member_id": (member_started or {}).get("id"),
                "lifecycle_indices": indices,
                "ordered": ordered,
                "member_status": (member_done or {}).get("status"),
            })
        proc.send({"id": "tt_list", "type": "get_subagents"})
        listing = proc.collect(
            lambda f: is_response(f, "tt_list"), min(timeout, 20)
        ) or {}
        report["metrics"] = {
            "frame_counts": dict(Counter(f.get("type") for f in frames)),
            "root_task_tool_calls": sorted(roots),
            "lead_task_tool_calls": sorted(nested),
            "lifecycles": lifecycles,
            "chains": chains,
            "get_subagents_count": len(
                ((listing.get("data") or {}).get("subagents")) or []
            ),
        }
        report["verified"] = {
            "depth2_chain_observed": bool(chains),
            "all_member_parents_match_lead_tool_calls": all(
                lc["parent_kind"] == "lead"
                for lc in lifecycles
                if lc["agent"] == "workspace-probe-member"
            ),
            "all_leads_parented_to_root_tool_calls": all(
                lc["parent_kind"] == "root"
                for lc in lifecycles
                if lc["agent"] == "workspace-probe-lead"
            ),
            "declared_names_exact": {
                lc["agent"] for lc in lifecycles
            } == {"workspace-probe-lead", "workspace-probe-member"},
            "all_chains_ordered": bool(chains) and all(
                chain["ordered"]
                and chain["member_status"] in ("completed", "failed", "aborted")
                for chain in chains
            ),
            "edges_structural": bool(chains) and all(
                chain["root_tool_call_id"] in roots
                and chain["lead_tool_call_id"] in nested
                and str(chain["member_id"]).startswith(chain["lead_id"] + ".")
                for chain in chains
            ),
        }
    except Exception as exc:
        report["error"] = {"kind": "scenario_exception", "exception_type": type(exc).__name__}
    finally:
        if proc is not None:
            finish(proc, report)
    return report


def scenario_passed(name: str, report: Frame) -> bool:
    """Affirmative evidence required for a chosen scenario's success."""
    if "error" in report:
        return False
    verified = report.get("verified") or {}
    if name == "protocol":
        return bool(
            verified.get("ready_frame")
            and verified.get("set_host_tools_under_no_tools")
            and verified.get("event_filter_delta_echo") == "delta"
            and verified.get("subagent_subscription_echo") == "events"
            and verified.get("get_subagents_shape")
        )
    if name == "host-tool":
        errors = (report.get("metrics") or {}).get("tool_execution_is_error") or []
        return bool(
            verified.get("host_tool_call_observed")
            and verified.get("tool_execution_frames_observed")
            and verified.get("agent_end_observed")
            and errors and errors[-1] is False
        )
    if name == "ui":
        return all(verified.get(key) is True for key in (
            "approval_request_observed", "rejection_prevents_execution",
            "approval_enables_execution", "exact_selectors_sent",
        ))
    if name == "ui-default":
        return all(verified.get(key) is True for key in (
            "native_policy_observed", "tool_execution_observed", "no_tool_error",
        ))
    if name == "ui-auto":
        return verified.get("approval_bypassed") is True
    if name == "subagent":
        return all(verified.get(key) is True for key in (
            "subagent_lifecycle_observed", "subagent_progress_observed",
            "subagent_event_observed", "agent_end_observed",
        ))
    if name == "task-tree":
        return all(verified.get(key) is True for key in (
            "depth2_chain_observed", "all_member_parents_match_lead_tool_calls",
            "all_leads_parented_to_root_tool_calls", "declared_names_exact",
            "all_chains_ordered", "edges_structural",
        ))
    return False

def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--scenario",
        choices=(
            "protocol", "host-tool", "ui", "ui-default", "ui-auto",
            "subagent", "task-tree", "all",
        ),
        default="protocol",
    )
    parser.add_argument("--omp", default=shutil.which("omp") or "omp")
    parser.add_argument("--timeout", type=float, default=90.0)
    args = parser.parse_args()

    root = Path(tempfile.mkdtemp(prefix="omp-probe-advanced-"))
    report: Frame = {
        "probe": {
            "omp": args.omp,
            "version": cli_version(args.omp),
            "scenario": args.scenario,
            "note": "Whitelisted metrics only; no credentials, stderr or message text.",
        },
        "installed_help_flags": cli_help_flags(args.omp),
    }
    names: list[str] = []
    try:
        scenarios = {
            "protocol": scenario_protocol,
            "host-tool": scenario_host_tool,
            "ui": scenario_ui,
            "ui-default": scenario_ui_default,
            "ui-auto": scenario_ui_auto,
            "subagent": scenario_subagent,
            "task-tree": scenario_task_tree,
        }
        names = list(scenarios) if args.scenario == "all" else [args.scenario]
        for name in names:
            try:
                report[name] = scenarios[name](args.omp, root, args.timeout)
            except Exception as exc:  # one broken scenario must not hide the rest
                report[name] = {
                    "error": {
                        "kind": "scenario_exception",
                        "exception_type": type(exc).__name__,
                    }
                }
    finally:
        shutil.rmtree(root, ignore_errors=True)
    print(json.dumps(redact(report), indent=2, ensure_ascii=False))
    return 0 if all(scenario_passed(name, report[name]) for name in names) else 1


if __name__ == "__main__":
    sys.exit(main())
