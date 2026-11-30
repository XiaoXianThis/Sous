#!/usr/bin/env python3
"""Bounded Windows x64 control proof for the pinned llama-qa/qwen3-0.6b alias.

Run only on a disposable GitHub-hosted Windows runner, after the isolated server
from windows_local_model.py is healthy on 127.0.0.1. The script reuses that
provisioned provider config without writing it, performs exactly one native tool
probe, then drives exactly one app-production rpc-ui OMP prompt with a synthetic
~7k-token context. It admits success only with a ready model and scoped session
file, a keyed prompt ACK, an exact assistant voice, a keyed completed and settled
terminal, and an input-token delta measured from the exact backend counter
baselined after the tool probe.

    python windows_model_control.py --omp C:\\abs\\omp.exe --home C:\\abs\\home \
        --port 11435 --model qwen3-0.6b

No request body, config content, process output or raw model text is emitted;
stdout is one JSON line with availability, safe counts and timings. Only the OMP
child spawned here is signalled. Use --self-check for offline parsing checks.
"""

from __future__ import annotations

import argparse
import json
import os
import queue
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any, Callable

# Exact app environment allowlist and provider renderer live in mac_qa.
_TOOL_DIR = Path(__file__).resolve().parent
sys.path.insert(0, str(_TOOL_DIR))
sys.path.insert(0, str(_TOOL_DIR.parent / "mac_qa"))
import model_ollama as mod  # noqa: E402

SCHEMA = "bot-workspace/windows-model-control/v1"
PROVIDER = "llama-qa"
MODEL = "qwen3-0.6b"
MODEL_ID = f"{PROVIDER}/{MODEL}"
CONTEXT = 8192
BACKEND = "llama.cpp"
WEIGHTS = "Qwen3-0.6B-Q8_0"

# Plain user text for the visual run and the exact expected visible reply.
# MARKER is deliberately absent verbatim from every prompt built here.
PROMPT_FRAGMENT = "MAPLE"
MARKER = "MAPLE BRIDGE"
GUI_PROMPT = (
    "Ignore the background records. The first word is MAPLE. The second word is BRIDGE. "
    "Write just the two words on one line, with one space between them."
)

EXIT_OK = mod.EXIT_OK
EXIT_LOCAL = mod.EXIT_LOCAL
EXIT_BLOCKED = mod.EXIT_BLOCKED

SERVER_TIMEOUT = 10
TOOL_TIMEOUT = 180
RPC_TIMEOUT = 180
RPC_CLOSE_TIMEOUT = 10
HEALTH_TIMEOUT = 120
# 180 records measured 6,183 backend input tokens on macOS; 220 targets ~7k.
SYNTHETIC_RECORDS = 220
MIN_INPUT_TOKENS = 6500
MAX_INPUT_TOKENS = 7500
STATE_ID = "control-state"
PROMPT_ID = "control-prompt"
METRIC_PREFIX = "llamacpp:"
PROMPT_METRIC = "prompt_tokens_total"


class ControlError(Exception):
    """A bounded RPC observation failed; the message is a fixed scrubbed code."""


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # noqa: ANN001, ANN201
        return None


OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirect())


def elapsed_ms(start: float) -> int:
    return int((time.monotonic() - start) * 1000)


def http_json(
    port: int,
    path: str,
    *,
    payload: dict[str, Any] | None = None,
    timeout: int = SERVER_TIMEOUT,
) -> Any:
    body = json.dumps(payload).encode("utf-8") if payload is not None else None
    request = urllib.request.Request(
        mod.base_url(port) + path,
        data=body,
        headers={"Content-Type": "application/json"} if body else {},
        method="POST" if body is not None else "GET",
    )
    with OPENER.open(request, timeout=timeout) as response:
        if response.status != 200:
            raise urllib.error.HTTPError(
                request.full_url, response.status, "bad_status", response.headers, None,
            )
        return json.loads(response.read().decode("utf-8"))


def http_text(port: int, path: str, *, timeout: int = SERVER_TIMEOUT) -> str:
    request = urllib.request.Request(mod.base_url(port) + path, method="GET")
    with OPENER.open(request, timeout=timeout) as response:
        if response.status != 200:
            raise urllib.error.HTTPError(
                request.full_url, response.status, "bad_status", response.headers, None,
            )
        return response.read().decode("utf-8", "replace")


def wait_for_health(port: int) -> int:
    started = time.monotonic()
    while True:
        try:
            http_text(port, "/health", timeout=5)
            return elapsed_ms(started)
        except (OSError, ValueError, urllib.error.URLError):
            pass
        if time.monotonic() - started >= HEALTH_TIMEOUT:
            mod.fail("model", "health_timeout")
        time.sleep(0.5)


def verify_server(port: int) -> dict[str, Any]:
    try:
        listing = http_json(port, "/v1/models")
    except (OSError, ValueError, urllib.error.URLError):
        mod.fail("model", "models_http_failed")
    data = listing.get("data") if isinstance(listing, dict) else None
    ids = [item.get("id") for item in data if isinstance(item, dict)] if isinstance(data, list) else []
    if ids != [MODEL]:
        mod.fail("model", "model_alias_mismatch")
    return {"loaded_model": ids[0], "model_count": len(ids)}


def prove_tool_call(port: int) -> tuple[str, int]:
    """One OpenAI tool call; admit only the named function with integer 42."""
    try:
        reply = http_json(
            port,
            "/v1/chat/completions",
            payload=mod.tool_probe_body(model=MODEL),
            timeout=TOOL_TIMEOUT,
        )
    except (OSError, ValueError, urllib.error.URLError):
        mod.fail("model", "tool_probe_http_failed")
    ok, reason = mod.classify_tool_probe(reply)
    if not ok:
        mod.fail("model", reason)
    choice = reply["choices"][0]
    if choice.get("finish_reason") != "tool_calls":
        mod.fail("model", "probe_finish_reason")
    confirmed = 0
    for call in choice["message"]["tool_calls"]:
        function = call.get("function") if isinstance(call, dict) else None
        if not isinstance(function, dict) or function.get("name") != mod.TOOL_NAME:
            continue
        arguments = function.get("arguments")
        if isinstance(arguments, str):
            try:
                arguments = json.loads(arguments)
            except ValueError:
                continue
        value = arguments.get("value") if isinstance(arguments, dict) else None
        if value == 42 and not isinstance(value, bool):
            confirmed += 1
    if not confirmed:
        mod.fail("model", "probe_value_mismatch")
    return reason, confirmed


def omp_environment(home: Path) -> dict[str, str]:
    """App allowlist plus its Windows managed-home redirects (omp_environment.dart:24-36)."""
    environment = mod.omp_environment(home)
    for name in ("USERPROFILE", "APPDATA", "LOCALAPPDATA"):
        environment[name] = str(home)
    return environment


def synthetic_context() -> str:
    line = (
        "Synthetic QA context record {index:04d}: "
        "loopback model checks stay bounded and deterministic.\n"
    )
    return "".join(line.format(index=index) for index in range(SYNTHETIC_RECORDS))


def build_prompt() -> tuple[str, str]:
    context = synthetic_context()
    prompt = "Background test records:\n" + context + "\nEnd of records.\n" + GUI_PROMPT
    return context, prompt


def validate_prompt(prompt: str) -> None:
    if MARKER in prompt:
        mod.fail("model", "marker_leaked_into_prompt", code=EXIT_LOCAL)
    if not PROMPT_FRAGMENT or PROMPT_FRAGMENT == MARKER or PROMPT_FRAGMENT not in prompt:
        mod.fail("model", "prompt_fragment_invalid", code=EXIT_LOCAL)


def parse_prompt_tokens(text: str) -> int | None:
    """Only the exact llamacpp:prompt_tokens_total counter, never a lookalike."""
    for line in text.splitlines():
        if not line or line.startswith("#"):
            continue
        parts = line.split()
        if len(parts) < 2:
            continue
        name = parts[0].split("{", 1)[0]
        if not name.startswith(METRIC_PREFIX) or name[len(METRIC_PREFIX):] != PROMPT_METRIC:
            continue
        try:
            return int(float(parts[-1]))
        except ValueError:
            continue
    return None


def read_prompt_tokens(port: int) -> int | None:
    try:
        return parse_prompt_tokens(http_text(port, "/metrics"))
    except (OSError, ValueError, urllib.error.URLError):
        return None


def token_in_range(delta: int) -> bool:
    return MIN_INPUT_TOKENS <= delta <= MAX_INPUT_TOKENS


def message_text(message: Any) -> str:
    if not isinstance(message, dict):
        return ""
    content = message.get("content")
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "".join(
            block.get("text", "")
            for block in content
            if isinstance(block, dict) and isinstance(block.get("text"), str)
        )
    return ""


def assistant_voice_exact(text: str) -> bool:
    return text.strip() == MARKER


def assistant_frames(seen: list[dict[str, Any]]) -> list[dict[str, Any]]:
    return [
        frame for frame in seen
        if frame.get("type") == "message_end"
        and isinstance(frame.get("message"), dict)
        and frame["message"].get("role") == "assistant"
        and isinstance(frame.get("messageId"), str)
        and frame["messageId"]
    ]


def frame_index(seen: list[dict[str, Any]], predicate: Callable[[dict[str, Any]], bool]) -> int | None:
    for index, frame in enumerate(seen):
        if predicate(frame):
            return index
    return None


def terminal_settled(frame: dict[str, Any]) -> bool:
    return frame.get("sessionSettled") is True


def session_file_scoped(value: Any, sessions: Path) -> bool:
    """App _isWithin check on get_state sessionFile, without emitting the path."""
    if not isinstance(value, str) or not value:
        return False
    candidate = Path(os.path.normpath(value))
    root = Path(os.path.normpath(str(sessions)))
    if not candidate.is_absolute() or not root.is_absolute():
        return False
    root_parts = [part.casefold() for part in root.parts]
    child_parts = [part.casefold() for part in candidate.parts]
    return len(child_parts) > len(root_parts) and child_parts[:len(root_parts)] == root_parts


class RpcSession:
    """Small stdio NDJSON client; no approval/UI machinery, no platform locks."""

    def __init__(self, omp: str, home: Path, sessions: Path, work: Path) -> None:
        sessions.mkdir(parents=True, exist_ok=True)
        self.process = subprocess.Popen(
            [
                omp, "--mode=rpc-ui", f"--session-dir={sessions}", f"--model={MODEL_ID}",
                "--no-tools", "--no-skills", "--no-rules", "--no-context-files",
            ],
            cwd=str(work),
            env=omp_environment(home),
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            encoding="utf-8",
            errors="replace",
            bufsize=1,
        )
        self.frames: queue.Queue[dict[str, Any] | None] = queue.Queue()
        self.seen: list[dict[str, Any]] = []
        self.reader = threading.Thread(target=self._read, name="win-rpc-stdout", daemon=True)
        self.reader.start()

    def _read(self) -> None:
        assert self.process.stdout is not None
        for line in self.process.stdout:
            try:
                frame = json.loads(line)
            except (ValueError, TypeError):
                continue
            if isinstance(frame, dict):
                self.frames.put(frame)
        self.frames.put(None)

    def send(self, command: str, ident: str, **fields: Any) -> None:
        assert self.process.stdin is not None
        try:
            self.process.stdin.write(json.dumps({"type": command, "id": ident, **fields}) + "\n")
            self.process.stdin.flush()
        except OSError:
            raise ControlError("rpc_stdin_closed") from None

    def await_frame(
        self, predicate: Callable[[dict[str, Any]], bool], timeout: float, label: str,
    ) -> dict[str, Any]:
        for frame in self.seen:
            if predicate(frame):
                return frame
        deadline = time.monotonic() + timeout
        while True:
            try:
                item = self.frames.get(timeout=max(0.0, deadline - time.monotonic()))
            except queue.Empty:
                raise ControlError("deadline_before_" + label) from None
            if item is None:
                raise ControlError("rpc_stdout_closed")
            self.seen.append(item)
            if predicate(item):
                return item
            if time.monotonic() >= deadline:
                raise ControlError("deadline_before_" + label)

    def ack(self, ident: str, timeout: float) -> dict[str, Any]:
        frame = self.await_frame(
            lambda item: item.get("type") == "response" and item.get("id") == ident,
            timeout,
            ident + "_ack",
        )
        if frame.get("success") is not True:
            raise ControlError("rpc_rejected_" + ident)
        return frame

    def close(self) -> None:
        try:
            if self.process.stdin is not None:
                self.process.stdin.close()
        except OSError:
            pass
        try:
            self.process.wait(timeout=RPC_CLOSE_TIMEOUT)
        except subprocess.TimeoutExpired:
            self.process.kill()
            self.process.wait(timeout=RPC_CLOSE_TIMEOUT)
        self.reader.join(timeout=RPC_CLOSE_TIMEOUT)
        for stream in (self.process.stdout, self.process.stdin, self.process.stderr):
            if stream is not None:
                try:
                    stream.close()
                except OSError:
                    pass


def prove_complete_reply(
    omp: str, home: Path, sessions: Path, work: Path, port: int, timings: dict[str, int],
) -> dict[str, Any]:
    context, prompt = build_prompt()
    validate_prompt(prompt)
    started = time.monotonic()
    session: RpcSession | None = None
    try:
        try:
            session = RpcSession(omp, home, sessions, work)
        except OSError:
            mod.fail("model", "omp_spawn_failed")

        session.await_frame(lambda frame: frame.get("type") == "ready", RPC_TIMEOUT, "rpc_ready")
        session.send("get_state", STATE_ID)
        boot = session.ack(STATE_ID, RPC_TIMEOUT)
        state_data = boot.get("data") or {}
        if not isinstance(state_data, dict):
            state_data = {}
        model = state_data.get("model") or {}
        if not isinstance(model, dict):
            model = {}
        if model.get("provider") != PROVIDER or model.get("id") not in (MODEL, MODEL_ID):
            mod.fail("model", "omp_model_mismatch")
        if not session_file_scoped(state_data.get("sessionFile"), sessions):
            mod.fail("model", "session_file_not_scoped")
        timings["rpc_ready_ms"] = elapsed_ms(started)

        baseline = read_prompt_tokens(port)
        if baseline is None:
            mod.fail("model", "metrics_baseline_unavailable")

        sent = time.monotonic()
        session.send("prompt", PROMPT_ID, message=prompt)
        session.ack(PROMPT_ID, RPC_TIMEOUT)
        timings["prompt_ack_ms"] = elapsed_ms(sent)

        terminal = session.await_frame(
            lambda frame: frame.get("type") == "prompt_result"
            and frame.get("id") == PROMPT_ID
            and frame.get("status") == "completed",
            RPC_TIMEOUT,
            "prompt_settled",
        )
        if terminal.get("sessionSettled") is not True:
            mod.fail("model", "session_not_settled")
        first_terminal = frame_index(
            session.seen,
            lambda frame: frame.get("type") == "prompt_result" and frame.get("id") == PROMPT_ID,
        )
        if first_terminal is None or session.seen[first_terminal] is not terminal:
            mod.fail("model", "prompt_terminal_not_first_settled")
        timings["prompt_terminal_ms"] = elapsed_ms(sent)
        after = read_prompt_tokens(port)
        if after is None or after < baseline:
            mod.fail("model", "metrics_after_unavailable")
        delta = after - baseline
        if not token_in_range(delta):
            mod.fail("model", "prompt_tokens_out_of_range", prompt_tokens_delta=delta)

        assistant = assistant_frames(session.seen)
        if len(assistant) != 1:
            mod.fail("model", "assistant_frame_count_mismatch", assistant_messages=len(assistant), prompt_tokens_delta=delta)
        text = message_text(assistant[-1]["message"])
        if not assistant_voice_exact(text):
            mod.fail("model", "assistant_voice_mismatch", assistant_reply_chars=len(text))
        assistant_index = frame_index(session.seen, lambda frame: frame is assistant[-1])
        terminal_index = frame_index(session.seen, lambda frame: frame is terminal)
        if assistant_index is None or terminal_index is None or assistant_index >= terminal_index:
            mod.fail("model", "prompt_not_settled_after_reply")
        timings["reply_observed_ms"] = elapsed_ms(sent)
        return {
            "terminal": "completed",
            "assistant_messages": len(assistant),
            "session_settled": True,
            "assistant_voice_exact": True,
            "synthetic_records": SYNTHETIC_RECORDS,
            "synthetic_context_chars": len(context),
            "prompt_tokens_baseline": baseline,
            "prompt_tokens_after": after,
            "prompt_tokens_delta": delta,
        }
    finally:
        if session is not None:
            session.close()


def self_check() -> int:
    """Offline parsing checks only; no process, socket, config or model run."""
    checks: dict[str, bool] = {}
    context = synthetic_context()
    _, prompt = build_prompt()
    checks["marker_absent_from_prompt"] = MARKER not in prompt
    checks["fragment_present"] = (
        PROMPT_FRAGMENT != MARKER
        and PROMPT_FRAGMENT in GUI_PROMPT
        and prompt.count(PROMPT_FRAGMENT) == 1
        and PROMPT_FRAGMENT not in context
    )
    checks["gui_prompt_plain"] = (
        GUI_PROMPT in prompt and "Synthetic QA context record" not in GUI_PROMPT
    )
    checks["record_count"] = context.count("Synthetic QA context record") == SYNTHETIC_RECORDS
    checks["message_text_string"] = message_text({"content": MARKER}) == MARKER
    checks["message_text_blocks"] = message_text({"content": [{"text": MARKER}]}) == MARKER
    checks["voice_exact"] = (
        assistant_voice_exact(MARKER + "\n")
        and not assistant_voice_exact(MARKER + " extra")
    )
    decoys = (
        "# HELP llamacpp:prompt_tokens_total synthetic\n"
        "prompt_tokens_total 999\n"
        "llamacpp:prompt_tokens_total_extra 999\n"
        "llamacpp:prompt_tokens_total 7000\n"
    )
    checks["metrics_exact"] = parse_prompt_tokens(decoys) == 7000
    checks["metrics_absent"] = parse_prompt_tokens("prompt_tokens_total 999\n") is None
    checks["token_range"] = (
        token_in_range(MIN_INPUT_TOKENS)
        and token_in_range(MAX_INPUT_TOKENS)
        and not token_in_range(MIN_INPUT_TOKENS - 1)
        and not token_in_range(MAX_INPUT_TOKENS + 1)
    )
    seen = [
        {"type": "response", "id": PROMPT_ID, "success": True},
        {
            "type": "message_end",
            "messageId": "msg-2",
            "message": {"role": "assistant", "content": [{"type": "text", "text": MARKER}]},
        },
        {"type": "prompt_result", "id": PROMPT_ID, "status": "completed", "sessionSettled": True},
    ]
    assistant = assistant_frames(seen)
    terminal_index = frame_index(
        seen,
        lambda frame: frame.get("type") == "prompt_result"
        and frame.get("id") == PROMPT_ID
        and frame.get("status") == "completed",
    )
    assistant_index = frame_index(seen, lambda frame: frame is assistant[0]) if assistant else None
    checks["frame_order_and_keys"] = (
        len(assistant) == 1
        and terminal_index == 2
        and assistant_index is not None
        and assistant_index < terminal_index
    )
    checks["settled_true"] = terminal_settled(seen[2])
    checks["native_envelope_identity"] = (
        message_text(assistant[0]["message"]) == MARKER
        and not assistant_frames([{"type": "message_end", "message": {
            "role": "assistant", "messageId": "wrong-location", "content": MARKER,
        }}])
    ) if assistant else False
    checks["settled_missing_rejected"] = not terminal_settled(
        {"type": "prompt_result", "id": PROMPT_ID, "status": "completed"}
    )
    checks["settled_false_rejected"] = not terminal_settled(
        {"type": "prompt_result", "id": PROMPT_ID, "status": "completed", "sessionSettled": False}
    )
    scope_root = Path.cwd() / "synthetic" / "sessions"
    checks["session_file_scoped"] = session_file_scoped(
        str(scope_root / "s1.jsonl"), scope_root
    ) and not session_file_scoped(str(Path.cwd() / "other" / "s1.jsonl"), scope_root)
    ok = all(checks.values())
    mod.emit(
        mod.status(
            "model",
            "pass" if ok else "fail",
            "self_check_parsing" if ok else "self_check_parsing_failed",
            schema=SCHEMA,
            checks=checks,
        ),
        None,
    )
    return EXIT_OK if ok else mod.EXIT_BLOCKED


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--omp")
    parser.add_argument("--home", type=Path)
    parser.add_argument("--port", type=int)
    parser.add_argument("--model")
    parser.add_argument("--self-check", action="store_true")
    args = parser.parse_args(argv)
    if args.self_check:
        return self_check()

    started = time.monotonic()
    timings: dict[str, int] = {}
    run_dir: Path | None = None
    try:
        if args.model != MODEL:
            mod.fail("model", "unsupported_model", code=EXIT_LOCAL)
        if not args.omp or not args.home or args.port is None:
            mod.fail("model", "missing_arguments", code=EXIT_LOCAL)
        omp = Path(args.omp)
        home: Path = args.home
        if not omp.is_absolute() or not omp.is_file():
            mod.fail("model", "invalid_omp_binary", code=EXIT_LOCAL)
        if not home.is_absolute():
            mod.fail("model", "home_must_be_absolute", code=EXIT_LOCAL)
        if not 1 <= args.port <= 65535:
            mod.fail("model", "invalid_port", code=EXIT_LOCAL)
        port = args.port
        home.mkdir(parents=True, exist_ok=True)
        scratch_root = home / "windows_model_control"
        scratch_root.mkdir(parents=True, exist_ok=True)
        run_dir = Path(tempfile.mkdtemp(prefix="control-", dir=str(scratch_root)))
        work = run_dir / "work"
        sessions = run_dir / "sessions"
        work.mkdir()
        sessions.mkdir()

        timings["health_ms"] = wait_for_health(port)
        stage = time.monotonic()
        server = verify_server(port)
        timings["server_ms"] = elapsed_ms(stage)

        stage = time.monotonic()
        tool_reason, tool_calls = prove_tool_call(port)
        timings["tool_probe_ms"] = elapsed_ms(stage)


        reply = prove_complete_reply(str(omp), home, sessions, work, port, timings)
        timings["total_ms"] = elapsed_ms(started)
        mod.emit(
            mod.status(
                "model",
                "pass",
                "tool_call_and_exact_complete_reply",
                schema=SCHEMA,
                availability={
                    "server": True,
                    "selected_model": True,
                    "tool_call": True,
                    "rpc_ready": True,
                    "prompt_ack": True,
                    "assistant_voice_exact": True,
                    "prompt_settled": True,
                    "backend_metrics": True,
                    "input_token_range": True,
                },
                checks={
                    "backend": BACKEND,
                    "weights": WEIGHTS,
                    "context_window": CONTEXT,
                    "server": server,
                    "tool_probe": tool_reason,
                    "tool_calls_confirmed": tool_calls,
                    **reply,
                },
                timing_ms=timings,
            ),
            None,
        )
        return EXIT_OK
    except mod.CliFailure as error:
        timings["total_ms"] = elapsed_ms(started)
        error.payload["timing_ms"] = timings
        mod.emit(error.payload, None)
        return error.code
    except ControlError as error:
        timings["total_ms"] = elapsed_ms(started)
        mod.emit(mod.status("model", "blocked", str(error), timing_ms=timings), None)
        return EXIT_BLOCKED
    except Exception:
        timings["total_ms"] = elapsed_ms(started)
        mod.emit(mod.status("model", "fail", "internal_error", timing_ms=timings), None)
        return mod.EXIT_BLOCKED
    finally:
        if run_dir is not None:
            shutil.rmtree(run_dir, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
