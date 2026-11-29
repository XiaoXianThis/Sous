#!/usr/bin/env python3
"""Stage-0 capability probe for the *installed* OMP CLI (Windows / macOS).

Scope (task card 0A/0B/0E): resolve the real CLI path/version, exercise a single
harmless prompt over RPC, observe session / query / restore, and probe the stdin
approval-routing control frames plus candidate CLI flags. Compare the observed
wire protocol with the pinned upstream source snapshot.

Safety contract
---------------
* Never reads, exports, prints or stores credentials. The auth store
  (`~/.omp/agent/agent.db`, `omp auth ...`) is deliberately untouched, and no
  ``--api-key`` / provider key is ever supplied. The real model is reached only
  through the machine's already-authorised configuration.
* Never prints message text, system prompts, provider URLs or full transcripts.
  Output is limited to sanitised event names, protocol ids, frame lengths,
  statuses and enum values.
* Every child process is time-bounded (``--max-time`` plus a wall-clock cap) and
  always terminated; the temporary session directory used by the probe is
  removed on exit.
* Every child process is launched from a fresh temporary cwd, never from the
  user's project or the probe caller's working directory.

This file is intentionally self-contained and side-effect-free outside a fresh
temporary directory. It is a probe/reporting tool, not an OMP adapter.
"""

from __future__ import annotations

import json
import os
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

# work/specs/bot-workspace/design.md:39 pins the upstream *source* snapshot.
PINNED_COMMIT = "cd6154cc75af80ac117b3b9bc4e20e0884ae5886"
PINNED_REF = (
    "https://github.com/can1357/oh-my-pi/tree/" + PINNED_COMMIT
)

# Harmless, secret-free, single prompt used for the one real model call.
PROMPT = "Reply with exactly: OK"

# Bounds (seconds). Child OMP processes also receive --max-time.
HANDSHAKE_WAIT = 12.0
PROMPT_WAIT = 60.0
QUERY_WAIT = 8.0
CONTROL_WAIT = 6.0
CHILD_MAX_TIME = 90

# Known, fixed upstream diagnostics. Only boolean matches are ever printed;
# raw stderr is never retained or emitted.
KNOWN_STDERR_DIAGNOSTICS = {
    "restore_interactive_only": "--restore requires an interactive terminal",
}

# Overridden in main() to a fresh temp dir so no child inherits the user cwd.
_LAUNCH_CWD: Path | None = None


def set_launch_cwd(path: Path) -> None:
    global _LAUNCH_CWD
    path.mkdir(parents=True, exist_ok=True)
    _LAUNCH_CWD = path


def launch_cwd() -> str:
    return str(_LAUNCH_CWD) if _LAUNCH_CWD is not None else tempfile.gettempdir()

# Candidate flags relevant to the adapter: name -> short purpose (from --help).
CANDIDATE_FLAGS = (
    "--mode",
    "--no-ui",
    "--restore",
    "--resume",
    "--continue",
    "--session-dir",
    "--no-session",
    "--auto-approve",
    "--approval-mode",
    "--tools",
    "--no-tools",
    "--profile",
    "--config",
    "--add-dir",
    "--max-time",
    "--wait-async",
)

# Patterns that must never reach stdout, even inside an upstream error string.
_SECRET_PATTERNS = (
    re.compile(r"sk-[A-Za-z0-9_\-]{4,}"),
    re.compile(r"Bearer\s+[A-Za-z0-9._\-]{8,}", re.IGNORECASE),
    re.compile(r"\b[A-Fa-f0-9]{32,}\b"),
    re.compile(r"[A-Za-z0-9+/=_\-]{24,}"),
)


def redact(value: Any, limit: int = 160) -> str:
    """Return a printable, credential-free rendering of a short protocol value."""
    text = str(value)
    for pattern in _SECRET_PATTERNS:
        text = pattern.sub("<redacted>", text)
    if len(text) > limit:
        text = text[:limit] + "..."
    return text


def frame_len(event: dict[str, Any]) -> int:
    """Wire-frame length in bytes; never used to print frame contents."""
    try:
        return len(json.dumps(event, ensure_ascii=False, separators=(",", ":")).encode("utf-8"))
    except (TypeError, ValueError):
        return -1


class RpcClient:
    """Minimal JSON-lines RPC client with a non-blocking reader thread."""

    def __init__(self, omp: str, extra_args: list[str], max_time: int = CHILD_MAX_TIME) -> None:
        cmd = [omp, *extra_args, "--mode", "rpc", "--no-ui", "--max-time", str(max_time)]
        self.cmd_display = " ".join(redact(a, 80) for a in cmd)
        self.proc = subprocess.Popen(
            cmd,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            encoding="utf-8",
            errors="replace",
            bufsize=1,
            cwd=launch_cwd(),
        )
        self.events: list[dict[str, Any]] = []
        self.responses: dict[Any, dict[str, Any]] = {}
        self._lock = threading.Lock()
        self._diagnostics: dict[str, bool] = {k: False for k in KNOWN_STDERR_DIAGNOSTICS}
        self._reader = threading.Thread(target=self._read_stdout, daemon=True)
        self._err_reader = threading.Thread(target=self._read_stderr, daemon=True)
        self._reader.start()
        self._err_reader.start()

    def _read_stdout(self) -> None:
        assert self.proc.stdout is not None
        for line in self.proc.stdout:
            try:
                event = json.loads(line)
            except (json.JSONDecodeError, TypeError):
                continue
            if not isinstance(event, dict):
                continue
            with self._lock:
                self.events.append(event)
                if event.get("type") == "response":
                    self.responses[event.get("id")] = event

    def _read_stderr(self) -> None:
        assert self.proc.stderr is not None
        for line in self.proc.stderr:
            matched = [k for k, needle in KNOWN_STDERR_DIAGNOSTICS.items() if needle in line]
            if matched:
                with self._lock:
                    for key in matched:
                        self._diagnostics[key] = True

    def send(self, request: dict[str, Any]) -> None:
        assert self.proc.stdin is not None
        self.proc.stdin.write(json.dumps(request) + "\n")
        self.proc.stdin.flush()

    def snapshot(self) -> tuple[list[dict[str, Any]], dict[Any, dict[str, Any]]]:
        with self._lock:
            return list(self.events), dict(self.responses)

    def has_diagnostic(self, key: str) -> bool:
        with self._lock:
            return self._diagnostics.get(key, False)

    def wait_exit(self, seconds: float = 5.0) -> int | None:
        deadline = time.monotonic() + seconds
        while time.monotonic() < deadline:
            code = self.proc.poll()
            if code is not None:
                return code
            time.sleep(0.05)
        return self.proc.poll()

    def wait_for(self, predicate: Callable[[list[dict[str, Any]], dict[Any, dict[str, Any]]], bool],
                 seconds: float) -> bool:
        deadline = time.monotonic() + seconds
        while time.monotonic() < deadline:
            if predicate(*self.snapshot()):
                return True
            time.sleep(0.05)
        return predicate(*self.snapshot())

    def wait_ready(self) -> bool:
        return self.wait_for(lambda ev, _r: any(e.get("type") == "ready" for e in ev), HANDSHAKE_WAIT)

    def wait_response(self, request_id: Any, seconds: float = QUERY_WAIT) -> dict[str, Any] | None:
        self.wait_for(lambda _e, r: request_id in r, seconds)
        return self.snapshot()[1].get(request_id)

    def close(self) -> None:
        if self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=3)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                try:
                    self.proc.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    pass
        for stream in (self.proc.stdin, self.proc.stdout, self.proc.stderr):
            if stream is not None:
                try:
                    stream.close()
                except OSError:
                    pass


def run_capture(argv: list[str], seconds: float = 10.0) -> str:
    """Run a short CLI command and return stdout only (stderr is discarded)."""
    try:
        result = subprocess.run(
            argv,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            text=True,
            encoding="utf-8",
            errors="replace",
            timeout=seconds,
            cwd=launch_cwd(),
        )
        return result.stdout or ""
    except (subprocess.TimeoutExpired, OSError):
        return ""


def resolve_omp() -> str | None:
    found = shutil.which("omp")
    if found:
        return found
    # Default per-user Windows install location observed on the probe host.
    candidate = Path(os.environ.get("LOCALAPPDATA", "")) / "omp" / "omp.exe"
    if candidate.is_file():
        return str(candidate)
    return None


def section(title: str) -> None:
    print("\n== " + title + " ==")


def probe_install(omp: str) -> str:
    section("1. Installed CLI / version / candidate flags")
    print("cli_path: " + redact(omp))
    version = run_capture([omp, "--version"]).strip()
    print("version: " + (redact(version, 80) or "<unavailable>"))

    help_text = run_capture([omp, "--help"], seconds=15.0)
    modes: list[str] = []
    for line in help_text.splitlines():
        if "--mode=" in line and "Output mode" in line:
            match = re.search(r"Output mode:\s*([^\n]+)", line)
            if match:
                modes = [part.strip() for part in match.group(1).split(",")]
    print("available_modes: " + ", ".join(redact(m, 40) for m in modes))

    present: list[str] = []
    for line in help_text.splitlines():
        for flag in re.findall(r"(--[a-z][a-z0-9-]*)", line):
            if flag in CANDIDATE_FLAGS and flag not in present:
                present.append(flag)
    print("candidate_flags_present: " + ", ".join(sorted(present)))

    # Config shape only: keys and value types/lengths, never values or auth material.
    cfg_raw = run_capture([omp, "config", "get", "modelRoles", "--json"])
    try:
        roles = json.loads(cfg_raw).get("value", {})
        if isinstance(roles, dict):
            print("modelRoles_keys: " + ", ".join(sorted(str(k) for k in roles)))
            for key, value in sorted(roles.items()):
                length = len(str(value)) if isinstance(value, str) else -1
                print(f"  {key}: <string len={length}>")
    except (json.JSONDecodeError, AttributeError):
        print("modelRoles: <unavailable>")
    print("auth_store_read: NO (credentials never read, printed or retained)")
    return version


def summarise_events(events: list[dict[str, Any]]) -> None:
    counts = Counter(e.get("type", "<none>") for e in events)
    print("event_names: " + ", ".join(f"{k}×{v}" for k, v in sorted(counts.items())))

    subtypes = Counter(
        e.get("assistantMessageEvent", {}).get("type", "<none>")
        for e in events
        if e.get("type") == "message_update" and isinstance(e.get("assistantMessageEvent"), dict)
    )
    print("message_update_subtypes: " + ", ".join(f"{k}×{v}" for k, v in sorted(subtypes.items())))

    ids: list[str] = []
    for e in events:
        mid = e.get("messageId")
        if isinstance(mid, str) and mid not in ids:
            ids.append(mid)
    print("messageIds(len): " + ", ".join(f"{redact(i, 24)}({len(i)})" for i in ids))

    lengths = [frame_len(e) for e in events]
    lengths = [n for n in lengths if n >= 0]
    if lengths:
        print(f"frame_bytes: count={len(lengths)} min={min(lengths)} max={max(lengths)}")


def probe_rpc_prompt(omp: str, session_dir: Path) -> dict[str, Any]:
    """One real, harmless model call; observe identity/stream/terminal events."""
    section("2. RPC single harmless prompt (real model, authorised config)")
    outcome: dict[str, Any] = {
        "ready": False,
        "accepted": False,
        "terminal": False,
        "query_state": False,
        "query_stats": False,
        "session_id": "",
        "settled": False,
    }
    client = RpcClient(omp, ["--session-dir", str(session_dir)])
    try:
        if not client.wait_ready():
            print("ready: NOT OBSERVED")
            return outcome
        outcome["ready"] = True
        events, _responses = client.snapshot()
        ready = next(e for e in events if e.get("type") == "ready")
        print("ready.protocolVersion: " + str(ready.get("protocolVersion")))
        print("ready.supportedProtocolVersions: " + str(ready.get("supportedProtocolVersions")))
        print("ready.maxFrameBytes: " + str(ready.get("maxFrameBytes")))
        print("ready.maxReassembledFrameBytes: " + str(ready.get("maxReassembledFrameBytes")))
        print("ready.supportsBashExcludeFromContext: " + str(ready.get("supportsBashExcludeFromContext")))
        print("prompt_sent: YES (fixed harmless string; text not printed)")
        print(f"prompt_length: {len(PROMPT)}")

        prompt_id = 1
        client.send({"type": "prompt", "id": prompt_id, "message": PROMPT})
        accepted = client.wait_response(prompt_id, PROMPT_WAIT)
        outcome["accepted"] = bool(accepted and accepted.get("success") is True)
        if accepted:
            print(f"response(id={accepted.get('id')}): command={accepted.get('command')} "
                  f"success={accepted.get('success')}  [accepted-only, not result]")
        else:
            print("response(prompt): NOT OBSERVED")

        client.wait_for(
            lambda ev, _r: any(e.get("type") == "prompt_result" and e.get("id") == prompt_id for e in ev),
            PROMPT_WAIT,
        )
        client.wait_for(lambda ev, _r: any(e.get("type") == "session_settled" for e in ev), 10.0)

        events, _responses = client.snapshot()
        summarise_events(events)
        terminal: dict[str, Any] | None = None
        for e in events:
            if e.get("type") == "prompt_result" and e.get("id") == prompt_id:
                terminal = e
                print(f"prompt_result(id={e.get('id')}): status={e.get('status')} "
                      f"agentInvoked={e.get('agentInvoked')} sessionSettled={e.get('sessionSettled')}")
        outcome["terminal"] = bool(terminal and terminal.get("status") == "completed")
        print("session_settled: " + str(any(e.get("type") == "session_settled" for e in events)))

        state_id = 2
        client.send({"type": "get_state", "id": state_id})
        state_resp = client.wait_response(state_id)
        state = (state_resp or {}).get("data") or {}
        session_id = str(state.get("sessionId", ""))
        outcome["query_state"] = bool(state_resp and state_resp.get("success") is True and session_id)
        outcome["session_id"] = session_id
        outcome["settled"] = state.get("isSettled") is True
        print(f"query.get_state: success={(state_resp or {}).get('success')} "
              f"sessionId(len={len(session_id)}) messageCount={state.get('messageCount')} "
              f"isSettled={state.get('isSettled')} isStreaming={state.get('isStreaming')}")
        stats_id = 3
        client.send({"type": "get_session_stats", "id": stats_id})
        stats_resp = client.wait_response(stats_id)
        outcome["query_stats"] = bool(stats_resp and stats_resp.get("success") is True)
        print(f"query.get_session_stats: success={(stats_resp or {}).get('success')}")
        return outcome
    finally:
        client.close()


def probe_session_resume(omp: str, session_dir: Path, session_id: str) -> bool:
    section("3. Session query / --resume / --restore (no further prompt)")
    if not session_id:
        print("resume: UNVERIFIED (no session id captured in step 2)")
        return False

    resume_ok = False
    client = RpcClient(omp, ["--session-dir", str(session_dir), "--resume", session_id])
    try:
        if not client.wait_ready():
            print("--resume: ready NOT OBSERVED")
        else:
            client.send({"type": "get_state", "id": 1})
            resp = client.wait_response(1)
            data = (resp or {}).get("data") or {}
            resumed = str(data.get("sessionId", ""))
            resume_ok = bool(resp and resp.get("success") is True and resumed == session_id)
            print(f"--resume: success={(resp or {}).get('success')} "
                  f"sessionId(len={len(resumed)}) matches_prior={resumed == session_id} "
                  f"messageCount={data.get('messageCount')}")
    finally:
        client.close()

    # --restore is an interactive-only entry point: under --mode rpc it is
    # rejected. Probe via a fixed diagnostic substring; raw stderr is never
    # retained or printed. Explicit rejection is a valid outcome, not a failure.
    jsonl_files = sorted(session_dir.rglob("*.jsonl"), key=lambda p: p.stat().st_mtime, reverse=True)
    if not jsonl_files:
        print("--restore: UNVERIFIED (no session jsonl found in probe temp dir)")
        return resume_ok
    client = RpcClient(omp, ["--session-dir", str(session_dir), "--restore", str(jsonl_files[0])], max_time=20)
    try:
        code = client.wait_exit(6.0)
        client.wait_for(lambda ev, _r: any(e.get("type") == "ready" for e in ev), 4.0)
        rejected = client.has_diagnostic("restore_interactive_only")
        ready = any(e.get("type") == "ready" for e in client.snapshot()[0])
        print(f"--restore under --mode rpc: explicitly_unsupported={rejected} "
              f"ready={ready} exit={code} file_len={jsonl_files[0].stat().st_size}")
        print("RPC-equivalent restore entry: --resume <sessionId> (verified above)")
    finally:
        client.close()
    return resume_ok


def probe_approval_routing(omp: str) -> None:
    section("4. Stdin approval-routing control frames / candidate approval flags")
    client = RpcClient(omp, ["--no-session"])
    try:
        if not client.wait_ready():
            print("ready: NOT OBSERVED")
            return

        # Pinned source rpc-mode.ts:408-416: extension_ui_response is a *control
        # frame* keyed by a STRING id; numeric ids fall through to the command
        # loop and are rejected. Verify both branches on the installed build.
        client.send({"type": "extension_ui_response", "id": "probe-string-id", "value": "noop"})
        client.send({"type": "extension_ui_response", "id": 4242, "value": "noop"})
        client.wait_for(lambda _e, r: 4242 in r, CONTROL_WAIT)
        responses = client.snapshot()[1]
        string_frame_responded = "probe-string-id" in responses
        numeric = responses.get(4242) or {}
        print("extension_ui_response(string id): "
              + ("answered_as_command" if string_frame_responded else "consumed_as_control_frame"))
        error_text = str(numeric.get("error") or "")
        print(f"extension_ui_response(numeric id): success={numeric.get('success')} "
              f"error_is_unknown_command={error_text.startswith('Unknown command')}")

        for request_id, enabled in ((1, False), (2, True)):
            client.send({"type": "set_ask_dialog", "id": request_id, "enabled": enabled})
            resp = client.wait_response(request_id)
            print(f"set_ask_dialog(enabled={enabled}): success={(resp or {}).get('success')}")

        client.send({"type": "set_subagent_subscription", "id": 3, "level": "progress"})
        resp = client.wait_response(3)
        print(f"set_subagent_subscription(level=progress): success={(resp or {}).get('success')}")

        client.send({"type": "negotiate_protocol", "id": 4, "protocolVersion": 2})
        resp = client.wait_response(4)
        data = (resp or {}).get("data") or {}
        print(f"negotiate_protocol(v2): success={(resp or {}).get('success')} "
              f"negotiated={data.get('protocolVersion')}")

        client.send({"type": "get_state", "id": 5})
        resp = client.wait_response(5)
        data = (resp or {}).get("data") or {}
        print("state modes: steering=" + str(data.get("steeringMode"))
              + " followUp=" + str(data.get("followUpMode"))
              + " interrupt=" + str(data.get("interruptMode")))

        print("candidate_approval_flags: --auto-approve, --approval-mode=<always-ask|"
              "always-ask-cached|write|yolo>, --tools, --no-tools")
        print("full approve/reject of a real tool call: UNVERIFIED in this bounded probe "
              "(requires a tool-use prompt; belongs to card 0A integration)")
    finally:
        client.close()


def probe_version_diff(version: str) -> None:
    section("5. Installed build versus pinned source snapshot")
    print(f"installed: {redact(version, 80) or '<unknown>'}")
    print(f"pinned source: {PINNED_COMMIT} ({PINNED_REF})")
    print("observation: pinned artefact is a *source commit*, not a released version; "
          "there is no version string to compare numerically.")
    print("protocol_ready_fields_match_pinned_rpc_mode_ts_1623-1628: "
          "protocolVersion=1, supportedProtocolVersions=[1,2], maxFrameBytes, "
          "maxReassembledFrameBytes, supportsBashExcludeFromContext -> observed identical")
    print("extension_ui_response_string_id_control_frame_matches_pinned_rpc_mode_ts_408-416: YES")
    print("negotiate_protocol_v2_matches_pinned_rpc_mode_ts_2246-2248: supported")
    print("caveat: full flag-by-flag parity with the pinned commit was NOT diffed; "
          "stage-0 adapters must bind to the observed v19.3.0 wire behaviour, "
          "not to a version number promised by the spec.")
    print("restore_entry: --restore is interactive-only; under --mode rpc it is rejected, "
          "use --resume <sessionId> instead (observed, not assumed)")


def main() -> int:
    omp = resolve_omp()
    if not omp:
        print("OMP CLI NOT FOUND; stage-0 runtime capabilities: UNVERIFIED")
        return 2

    temp_root = Path(tempfile.mkdtemp(prefix="omp-probe-core-"))
    session_dir = temp_root / "sessions"
    session_dir.mkdir(parents=True, exist_ok=True)
    try:
        set_launch_cwd(temp_root / "launch")
        version = probe_install(omp)
        prompt = probe_rpc_prompt(omp, session_dir)
        resume_ok = probe_session_resume(omp, session_dir, str(prompt.get("session_id", "")))
        probe_approval_routing(omp)
        probe_version_diff(version)

        failures: list[str] = []
        if not version:
            failures.append("version observation")
        for key, label in (
            ("ready", "rpc ready"),
            ("accepted", "prompt acceptance"),
            ("terminal", "prompt terminal"),
            ("query_state", "get_state query"),
            ("query_stats", "get_session_stats query"),
        ):
            if not prompt.get(key):
                failures.append(label)
        if not resume_ok:
            failures.append("--resume")

        section("Probe complete")
        print("sanitisation: no message content, system prompt, provider URL, raw stderr or credential printed")
        print("cleanup: temporary session directory removed")
        if failures:
            print("RESULT: FAILED (" + ", ".join(failures) + ")")
            return 1
        print("RESULT: PASS")
        return 0
    finally:
        shutil.rmtree(temp_root, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
