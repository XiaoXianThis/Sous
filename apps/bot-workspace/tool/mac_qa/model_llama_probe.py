#!/usr/bin/env python3
"""Prove the loopback llama.cpp tool call and a complete bundled OMP reply.

The native server is started by run.sh before this script runs. This probe
writes the OMP models.yml for the fixed llama-qa/qwen3-0.6b alias, confirms a
genuine OpenAI-compatible tool call against 127.0.0.1:11434, then drives the
bundled OMP over its native RPC protocol with about 4k tokens of synthetic
provider input and requires the assistant's own complete reply carrying a
freshly generated composed marker. Only scrubbed diagnostics, token deltas
and timings are emitted; no process output or prompt body is copied.

    python3 model_llama_probe.py --home /abs/fresh/home --omp /abs/omp \
        --evidence /abs/evidence/model.json
"""

from __future__ import annotations

import argparse
import json
import queue
import re
import secrets
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any, Callable

sys.path.insert(0, str(Path(__file__).resolve().parent))
import model_ollama as mod  # noqa: E402

PROVIDER = "llama-qa"
MODEL = "qwen3-0.6b"
MODEL_ID = f"{PROVIDER}/{MODEL}"
PORT = 11434
CONTEXT = 8192
BACKEND = "llama.cpp"
WEIGHTS = "Qwen3-0.6B-Q8_0"
DISPLAY_NAME = "QA native llama.cpp Qwen3 0.6B"

EXIT_OK = mod.EXIT_OK
EXIT_LOCAL = mod.EXIT_LOCAL

SERVER_TIMEOUT = 10
TOOL_TIMEOUT = 180
RPC_TIMEOUT = 180
RPC_CLOSE_TIMEOUT = 10
HEALTH_TIMEOUT = 120
# Measured 6,183 provider input tokens with 180 lines, including OMP's base prompt.
SYNTHETIC_RECORDS = 75


class ProbeError(Exception):
    """A bounded native RPC observation failed; the message is a scrubbed code."""


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """Loopback endpoints must answer directly; never follow a redirect."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):  # noqa: ANN001, ANN201
        return None


OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirect())


def http_json(
    path: str,
    *,
    payload: dict[str, Any] | None = None,
    timeout: int = SERVER_TIMEOUT,
) -> Any:
    body = json.dumps(payload).encode("utf-8") if payload is not None else None
    request = urllib.request.Request(
        mod.base_url(PORT) + path,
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


def http_text(path: str, *, timeout: int = SERVER_TIMEOUT) -> str:
    request = urllib.request.Request(mod.base_url(PORT) + path, method="GET")
    with OPENER.open(request, timeout=timeout) as response:
        if response.status != 200:
            raise urllib.error.HTTPError(
                request.full_url, response.status, "bad_status", response.headers, None,
            )
        return response.read().decode("utf-8", "replace")


def wait_for_health() -> int:
    started = time.monotonic()
    while True:
        try:
            http_text("/health", timeout=5)
            return elapsed_ms(started)
        except (OSError, ValueError, urllib.error.URLError):
            pass
        if time.monotonic() - started >= HEALTH_TIMEOUT:
            mod.fail("model", "health_timeout")
        time.sleep(0.5)


def elapsed_ms(start: float) -> int:
    return int((time.monotonic() - start) * 1000)


def sanitize(value: Any, limit: int = 80) -> str:
    """Keep only a short safe identifier, never a host path or raw output."""
    if not isinstance(value, str):
        return ""
    name = value.replace("\\", "/").rsplit("/", 1)[-1]
    return "".join(ch for ch in name if ch.isalnum() or ch in "._-")[:limit]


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


def has_exact_token(text: str, token: str) -> bool:
    return re.search(
        r"(?<![A-Za-z0-9_])" + re.escape(token) + r"(?![A-Za-z0-9_])", text
    ) is not None


class RpcSession:
    """Bounded JSON-line client for the bundled OMP --mode rpc protocol."""

    def __init__(self, omp: str, home: Path) -> None:
        sessions = home / "llama-rpc-sessions"
        sessions.mkdir(parents=True, exist_ok=True)
        self.process = subprocess.Popen(
            [
                omp, "--mode", "rpc", "--session-dir", str(sessions),
                "--no-extensions", "--no-skills", "--no-rules", "--no-context-files",
                "--no-tools", "--model", MODEL_ID,
            ],
            cwd=str(home),
            env=mod.omp_environment(home),
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            encoding="utf-8",
            errors="replace",
            bufsize=1,
        )
        self.frames: queue.Queue[dict[str, Any] | None] = queue.Queue()
        self.seen: list[dict[str, Any]] = []
        self.reader = threading.Thread(target=self._read, name="llama-rpc-stdout", daemon=True)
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
            raise ProbeError("rpc_stdin_closed") from None

    def await_frame(
        self,
        predicate: Callable[[dict[str, Any]], bool],
        timeout: float,
        label: str,
    ) -> dict[str, Any]:
        for frame in self.seen:
            if predicate(frame):
                return frame
        deadline = time.monotonic() + timeout
        while True:
            try:
                item = self.frames.get(timeout=max(0.0, deadline - time.monotonic()))
            except queue.Empty:
                raise ProbeError("deadline_before_" + label) from None
            if item is None:
                raise ProbeError("rpc_stdout_closed")
            self.seen.append(item)
            if predicate(item):
                return item
            if time.monotonic() >= deadline:
                raise ProbeError("deadline_before_" + label)

    def ack(self, ident: str, timeout: float) -> dict[str, Any]:
        frame = self.await_frame(
            lambda item: item.get("type") == "response" and item.get("id") == ident,
            timeout,
            ident + "_ack",
        )
        if frame.get("success") is not True:
            raise ProbeError("rpc_rejected_" + ident)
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


def verify_server() -> dict[str, Any]:
    try:
        listing = http_json("/v1/models")
    except (OSError, ValueError, urllib.error.URLError):
        mod.fail("model", "models_http_failed")
    data = listing.get("data") if isinstance(listing, dict) else None
    ids = [
        item.get("id") for item in data if isinstance(item, dict)
    ] if isinstance(data, list) else []
    if ids != [MODEL]:
        mod.fail("model", "model_alias_mismatch")
    return {"loaded_model": ids[0], "model_count": len(ids)}


def prove_tool_call() -> str:
    try:
        reply = http_json(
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
    value_ok = False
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
            value_ok = True
    if not value_ok:
        mod.fail("model", "probe_value_mismatch")
    return reason


def write_models_config(home: Path) -> None:
    config = home / ".omp" / "agent" / "models.yml"
    config.parent.mkdir(parents=True, exist_ok=True)
    temporary = config.with_suffix(".yml.tmp")
    temporary.write_text(
        mod.render_models_yaml(
            PORT, CONTEXT, provider=PROVIDER, model=MODEL, display_name=DISPLAY_NAME,
        ),
        encoding="utf-8",
    )
    temporary.replace(config)


def synthetic_context() -> str:
    """About 4k tokens of synthetic provider input; no project or prompt data."""
    line = (
        "Synthetic QA context record {index:04d}: "
        "loopback model checks stay bounded and deterministic.\n"
    )
    return "".join(line.format(index=index) for index in range(SYNTHETIC_RECORDS))


def read_prompt_tokens() -> float | None:
    """llama.cpp Prometheus prompt counter, or None when /metrics is absent."""
    try:
        text = http_text("/metrics")
    except (OSError, ValueError, urllib.error.URLError):
        return None
    for line in text.splitlines():
        if line.startswith("#") or "prompt_tokens_total" not in line:
            continue
        try:
            return float(line.split()[-1])
        except (ValueError, IndexError):
            continue
    return None


def prove_complete_reply(omp: str, home: Path) -> tuple[dict[str, Any], dict[str, int]]:
    token = secrets.token_hex(3).upper()
    expected = "_".join(("BW", "NATIVE", token))
    context = synthetic_context()
    instruction = (
        f"Return only the result of joining the words BW, NATIVE, and {token} "
        "with underscores. Do not call any tools."
    )
    prompt = context + "\n" + instruction
    if expected in prompt:
        mod.fail("model", "marker_leaked_into_prompt", code=EXIT_LOCAL)

    started = time.monotonic()
    timings: dict[str, int] = {}
    session: RpcSession | None = None
    try:
        try:
            session = RpcSession(omp, home)
        except OSError:
            mod.fail("model", "omp_spawn_failed")

        session.send("get_state", "state")
        boot = session.ack("state", RPC_TIMEOUT)
        model = (boot.get("data") or {}).get("model") or {}
        if not isinstance(model, dict):
            model = {}
        if model.get("provider") != PROVIDER or model.get("id") not in (MODEL, MODEL_ID):
            mod.fail("model", "omp_model_mismatch")
        timings["rpc_ready_ms"] = elapsed_ms(started)

        tokens_before = read_prompt_tokens()
        sent = time.monotonic()
        session.send("prompt", "reply", message=prompt)
        session.ack("reply", RPC_TIMEOUT)
        timings["prompt_ack_ms"] = elapsed_ms(sent)

        terminal = session.await_frame(
            lambda frame: frame.get("type") == "prompt_result" and frame.get("id") == "reply",
            RPC_TIMEOUT,
            "reply_terminal",
        )
        if terminal.get("status") != "completed":
            mod.fail("model", "reply_not_completed")
        timings["reply_terminal_ms"] = elapsed_ms(sent)
        tokens_after = read_prompt_tokens()
        if tokens_before is None or tokens_after is None or tokens_after < tokens_before:
            prompt_tokens_delta = None
        else:
            prompt_tokens_delta = int(round(tokens_after - tokens_before))

        assistant = [
            frame for frame in session.seen
            if frame.get("type") == "message_end"
            and isinstance(frame.get("message"), dict)
            and frame["message"].get("role") == "assistant"
        ]
        if not assistant or not assistant[-1].get("messageId"):
            mod.fail("model", "complete_reply_missing")
        if not has_exact_token(message_text(assistant[-1]["message"]), expected):
            mod.fail("model", "complete_reply_marker_missing")
        timings["reply_observed_ms"] = elapsed_ms(sent)
        return (
            {
                "terminal": "completed",
                "assistant_messages": len(assistant),
                "marker_verified": True,
                "message_identity": True,
                "synthetic_context_chars": len(context),
                "prompt_tokens_delta": prompt_tokens_delta,
            },
            timings,
        )
    finally:
        if session is not None:
            session.close()


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--home", type=Path, required=True)
    parser.add_argument("--omp", required=True)
    parser.add_argument("--evidence", required=True)
    args = parser.parse_args(argv)

    started = time.monotonic()
    timings: dict[str, int] = {}
    evidence = Path(args.evidence)
    try:
        home: Path = args.home
        if not home.is_absolute():
            mod.fail("model", "home_must_be_absolute", code=EXIT_LOCAL)
        home.mkdir(parents=True, exist_ok=True)
        omp = Path(args.omp)
        if not omp.is_absolute() or not omp.is_file():
            mod.fail("model", "invalid_omp_binary", code=EXIT_LOCAL)
        if not evidence.is_absolute():
            mod.fail("model", "evidence_must_be_absolute", code=EXIT_LOCAL)
        timings["health_ms"] = wait_for_health()

        stage = time.monotonic()
        server = verify_server()
        timings["server_ms"] = elapsed_ms(stage)

        stage = time.monotonic()
        tool_reason = prove_tool_call()
        timings["tool_probe_ms"] = elapsed_ms(stage)

        stage = time.monotonic()
        write_models_config(home)
        verification = mod.require_omp_verification(
            mod.verify_omp(str(omp), home, provider=PROVIDER, model=MODEL), True, "model",
        )
        timings["omp_models_ms"] = elapsed_ms(stage)

        reply_details, reply_timings = prove_complete_reply(str(omp), home)
        timings.update(reply_timings)
        timings["total_ms"] = elapsed_ms(started)

        payload = mod.status(
            "model", "pass", "real_tool_call_and_complete_reply",
            provider=PROVIDER,
            model=MODEL,
            model_id=MODEL_ID,
            backend=BACKEND,
            weights=WEIGHTS,
            endpoint=mod.base_url(PORT) + "/v1",
            context_window=CONTEXT,
            server=server,
            checks={"tool_probe": tool_reason, "omp_models": verification, **reply_details},
            timing_ms=timings,
        )
        mod.emit(payload, str(evidence))
        return EXIT_OK
    except mod.CliFailure as error:
        timings["total_ms"] = elapsed_ms(started)
        error.payload["timing_ms"] = timings
        mod.emit(error.payload, str(evidence))
        return error.code
    except ProbeError as error:
        timings["total_ms"] = elapsed_ms(started)
        mod.emit(
            mod.status("model", "blocked", str(error), timing_ms=timings), str(evidence),
        )
        return mod.EXIT_BLOCKED


if __name__ == "__main__":
    sys.exit(main())
