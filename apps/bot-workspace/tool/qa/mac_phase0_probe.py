#!/usr/bin/env python3
"""macOS stage-0 live-RPC probe: two independent synthetic private chats.

Evidence for the macOS 0B gap (identity/stream correlation) and for a clean
RPC shutdown. No simulated frames, no model server started by this script, no
credentials read, no existing session resumed, no user project touched.

The caller provisions the pinned OMP executable and a real local QA model, and
runs this script with an isolated temp HOME/TMPDIR inherited from the runner.
Both RPC children are alive at once but their prompts are serialized one at a
time: the provisioned Ollama server has a single parallel slot.

Usage (from apps/bot-workspace):

    python3 tool/qa/mac_phase0_probe.py \
      --omp /abs/path/to/omp \
      --model ollama-qa/bot-workspace-qwen3-4b

Optional: --deadline SECONDS (default 540, hard cap 600).

stdout is one redacted JSON object: no paths, transcripts, model text or error
messages. Exit codes: 0 pass, 1 observed failure, 2 unknown/timeout/setup.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import platform
import re
import secrets
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path
from typing import Any, Callable

SCHEMA = "qa-mac-phase0/1"
DEFAULT_DEADLINE = 540.0
MAX_DEADLINE = 600.0
READY_TIMEOUT = 30.0
STATE_TIMEOUT = 30.0
PROMPT_TIMEOUT = 240.0
EXIT_TIMEOUT = 10.0

# Mirrors tool/mac_qa/model_ollama.py: only OS paths/locale reach a child.
_SYSTEM_ENV_NAMES = {
    "appdata", "comspec", "home", "homedrive", "homepath", "lang", "lc_all",
    "lc_ctype", "localappdata", "path", "pathext", "programdata", "systemroot",
    "temp", "tmp", "tmpdir", "user", "userprofile", "windir",
    "xdg_cache_home", "xdg_config_home", "xdg_data_home", "xdg_state_home",
}
_REDIRECTED_ENV_NAMES = {
    "home", "userprofile", "homedrive", "homepath", "appdata", "localappdata",
}
_SAFE_ID = re.compile(r"^[A-Za-z0-9_.:-]{1,120}$")
_VERSION_RE = re.compile(r"^omp/(\d+\.\d+\.\d+)$")
_STATUSES = {"pass": 0, "fail": 1, "unverified": 2}


class ProbeError(Exception):
    """A fixed reason code; never carries paths, text or exception messages."""

    def __init__(self, status: str, reason: str) -> None:
        super().__init__(reason)
        self.status = status
        self.reason = reason


def now() -> str:
    return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())


def safe_id(value: Any, limit: int = 120) -> str | None:
    """Allow protocol identifiers only; reject anything path-like or free text."""
    if not isinstance(value, (str, int)):
        return None
    text = str(value)
    if len(text) > limit or not _SAFE_ID.fullmatch(text):
        return None
    return text


def message_text(frame: dict[str, Any]) -> str:
    """Read only text blocks of a message; never emit their content."""
    message = frame.get("message")
    if not isinstance(message, dict):
        return ""
    content = message.get("content")
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "".join(
            block["text"]
            for block in content
            if isinstance(block, dict) and isinstance(block.get("text"), str)
        )
    return ""


def is_text_delta(frame: dict[str, Any]) -> bool:
    event = frame.get("assistantMessageEvent")
    return (
        frame.get("type") == "message_update"
        and isinstance(event, dict)
        and event.get("type") == "text_delta"
        and isinstance(event.get("delta"), str)
    )


def child_environment(home: Path, scratch: Path) -> dict[str, str]:
    environment = {
        key: value
        for key, value in os.environ.items()
        if key.lower() in _SYSTEM_ENV_NAMES
    }
    for key in list(environment):
        lowered = key.lower()
        if (
            lowered in _REDIRECTED_ENV_NAMES
            or lowered.startswith("xdg_")
            or lowered in {"tmp", "temp", "tmpdir"}
        ):
            del environment[key]
    environment["HOME"] = str(home)
    environment["TMPDIR"] = str(scratch)
    environment["TMP"] = str(scratch)
    environment["TEMP"] = str(scratch)
    return environment


def runner_home() -> Path:
    """Require the HOME the runner provisioned, never the caller's real home."""
    raw = os.environ.get("HOME")
    if not raw:
        raise ProbeError("unverified", "home_missing")
    home = Path(raw)
    if not home.is_absolute() or not home.is_dir():
        raise ProbeError("unverified", "home_invalid")
    roots = [
        Path(value)
        for value in (os.environ.get("RUNNER_TEMP"), os.environ.get("TMPDIR"))
        if value
    ]
    roots.append(Path(tempfile.gettempdir()))
    resolved = home.resolve()
    if not any(
        resolved == root.resolve() or root.resolve() in resolved.parents
        for root in roots
    ):
        raise ProbeError("unverified", "home_not_isolated")
    return home


def lock_values() -> dict[str, str]:
    lock = Path(__file__).resolve().parents[1] / "omp.lock"
    try:
        text = lock.read_text(encoding="utf-8")
    except OSError:
        raise ProbeError("unverified", "pin_lock_unreadable") from None
    result: dict[str, str] = {}
    for line in text.splitlines():
        stripped = line.strip()
        if stripped and not stripped.startswith("#") and "=" in stripped:
            key, value = stripped.split("=", 1)
            result[key] = value.strip()
    return result


def verify_omp(omp: str, home: Path) -> str:
    path = Path(omp)
    if not path.is_absolute() or not path.is_file():
        raise ProbeError("unverified", "omp_invalid")
    lock = lock_values()
    expected_sha = lock.get("OMP_SHA256_DARWIN_ARM64", "")
    expected_version = lock.get("OMP_VERSION", "").removeprefix("v")
    if not re.fullmatch(r"[a-f0-9]{64}", expected_sha) or not re.fullmatch(
        r"\d+\.\d+\.\d+", expected_version
    ):
        raise ProbeError("unverified", "pin_lock_invalid")
    digest = hashlib.sha256()
    try:
        with path.open("rb") as handle:
            for chunk in iter(lambda: handle.read(1 << 20), b""):
                digest.update(chunk)
    except OSError:
        raise ProbeError("unverified", "omp_unreadable") from None
    if digest.hexdigest() != expected_sha:
        raise ProbeError("unverified", "omp_pin_mismatch")
    environment = {
        "HOME": str(home),
        "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
    }
    try:
        result = subprocess.run(
            [str(path), "--version"],
            capture_output=True,
            text=True,
            timeout=15,
            env=environment,
            check=False,
        )
    except (OSError, subprocess.SubprocessError):
        raise ProbeError("unverified", "omp_version_unreadable") from None
    first = (result.stdout or "").splitlines()[:1]
    match = _VERSION_RE.fullmatch(first[0].strip()) if first else None
    if match is None or match.group(1) != expected_version:
        raise ProbeError("unverified", "omp_version_mismatch")
    return match.group(1)


class Budget:
    def __init__(self, seconds: float) -> None:
        self.cap = seconds
        self.start = time.monotonic()

    def remaining(self) -> float:
        return self.cap - (time.monotonic() - self.start)


class Chat:
    """One independent OMP RPC child, one fresh cwd and one fresh session dir."""

    def __init__(
        self,
        name: str,
        omp: str,
        model: str,
        home: Path,
        scratch: Path,
        token: str,
        budget: Budget,
    ) -> None:
        label = name.lower()
        self.name = name
        self.token = token
        self.budget = budget
        self.request_id = f"p0-{label}-prompt"
        self.state_id = f"p0-{label}-state"
        self.cwd = scratch / label / "project"
        self.sessions = scratch / label / "sessions"
        self.cwd.mkdir(parents=True)
        self.sessions.mkdir(parents=True)
        args = [
            omp,
            "--mode", "rpc",
            "--session-dir", str(self.sessions),
            "--cwd", str(self.cwd),
            "--no-extensions",
            "--no-skills",
            "--no-rules",
            "--no-context-files",
            "--no-tools",
            "--model", model,
        ]
        # Never --continue/--resume/--restore. stderr is discarded: it may
        # carry host detail and is not evidence.
        self.proc = subprocess.Popen(
            args,
            cwd=str(self.cwd),
            env=child_environment(home, scratch),
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            bufsize=0,
        )
        self.frames: list[tuple[float, dict[str, Any]]] = []
        self.events: list[dict[str, Any]] = []
        self.evidence: dict[str, Any] = {}
        self.eof = threading.Event()
        self.started = time.monotonic()
        self.reader = threading.Thread(
            target=self._read, name=f"qa-rpc-{label}", daemon=True
        )
        self.reader.start()

    def _read(self) -> None:
        assert self.proc.stdout is not None
        try:
            for raw in self.proc.stdout:
                line = raw.decode("utf-8", "replace").strip()
                if not line:
                    continue
                try:
                    frame = json.loads(line)
                except ValueError:
                    continue
                if isinstance(frame, dict):
                    self.frames.append((time.monotonic(), frame))
        except (OSError, ValueError):
            pass
        finally:
            self.eof.set()

    def send(self, frame: dict[str, Any]) -> None:
        assert self.proc.stdin is not None
        try:
            payload = json.dumps(frame, separators=(",", ":")) + "\n"
            self.proc.stdin.write(payload.encode("utf-8"))
            self.proc.stdin.flush()
        except OSError:
            raise ProbeError("unverified", "rpc_closed") from None

    def wait(
        self,
        predicate: Callable[[dict[str, Any]], bool],
        timeout: float,
        reason: str,
    ) -> tuple[float, dict[str, Any]]:
        deadline = time.monotonic() + min(timeout, max(0.0, self.budget.remaining()))
        index = 0
        while True:
            while index < len(self.frames):
                received, frame = self.frames[index]
                index += 1
                if predicate(frame):
                    return received, frame
            if self.eof.is_set() or time.monotonic() >= deadline:
                raise ProbeError("unverified", reason)
            time.sleep(0.02)

    def mark(self, name: str, received: float, **fields: Any) -> None:
        entry: dict[str, Any] = {
            "event": name,
            "ms": round((received - self.started) * 1000),
        }
        for key, value in fields.items():
            if isinstance(value, bool) or isinstance(value, int):
                entry[key] = value
            else:
                entry[key] = safe_id(value)
        self.events.append(entry)

    def shutdown(self) -> dict[str, Any]:
        assert self.proc.stdin is not None
        try:
            self.proc.stdin.close()
        except OSError:
            pass
        code: int | None
        try:
            code = self.proc.wait(timeout=min(EXIT_TIMEOUT, max(0.0, self.budget.remaining())))
        except subprocess.TimeoutExpired:
            self.proc.kill()  # This child only; never enumerate other OMPs.
            try:
                self.proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                pass
            code = None
        self.reader.join(timeout=2)
        if self.proc.stdout is not None:
            self.proc.stdout.close()
        return {
            "code": code,
            "stdin_closed": self.proc.stdin.closed,
            "stdout_eof": self.eof.is_set(),
            "ms": round((time.monotonic() - self.started) * 1000),
        }

    def summary(self) -> dict[str, Any]:
        evidence = self.evidence
        return {
            "chat": self.name,
            "request_id": self.request_id,
            "ack_request_id": evidence.get("ack_request_id"),
            "terminal_request_id": evidence.get("terminal_request_id"),
            "message_id": evidence.get("message_id"),
            "stream": self.events,
            "exact_reply": bool(evidence.get("exact_reply")),
            "reply_chars": evidence.get("reply_chars"),
            "terminal_status": evidence.get("terminal_status"),
            "session_settled": bool(evidence.get("session_settled")),
            "model_provider_match": bool(evidence.get("model_provider_match")),
            "model_id_match": bool(evidence.get("model_id_match")),
            "assistant_message_count": evidence.get("assistant_message_count"),
            "status": evidence.get("status", "unverified"),
            "reason_code": evidence.get("reason_code", "not_observed"),
        }


def prompt_text(token: str) -> str:
    return (
        f"No tools. Reply with exactly {token} and nothing else. "
        "No quotes, no punctuation, no explanation, no extra lines."
    )


def probe_chat(chat: Chat, provider: str, model_id: str, full_model: str) -> None:
    received, _ = chat.wait(
        lambda frame: frame.get("type") == "ready", READY_TIMEOUT, "ready_unobserved"
    )
    chat.mark("ready", received)

    chat.send({"type": "get_state", "id": chat.state_id})
    received, state = chat.wait(
        lambda frame: frame.get("type") == "response"
        and safe_id(frame.get("id")) == chat.state_id,
        STATE_TIMEOUT,
        "state_ack_unobserved",
    )
    if state.get("success") is not True:
        raise ProbeError("fail", "state_ack_rejected")
    chat.mark("state_ack", received, request_id=state.get("id"))
    data = state.get("data")
    model = data.get("model") if isinstance(data, dict) else None
    if not isinstance(model, dict):
        raise ProbeError("unverified", "model_identity_unknown")
    provider_match = model.get("provider") == provider
    id_match = model.get("id") in (model_id, full_model)
    chat.evidence["model_provider_match"] = provider_match
    chat.evidence["model_id_match"] = id_match
    if not (provider_match and id_match):
        raise ProbeError("unverified", "model_identity_mismatch")

    chat.send(
        {"type": "prompt", "id": chat.request_id, "message": prompt_text(chat.token)}
    )
    received, ack = chat.wait(
        lambda frame: frame.get("type") == "response"
        and safe_id(frame.get("id")) == chat.request_id,
        PROMPT_TIMEOUT,
        "prompt_ack_unobserved",
    )
    if ack.get("success") is not True:
        raise ProbeError("fail", "prompt_ack_rejected")
    chat.evidence["ack_request_id"] = safe_id(ack.get("id"))
    chat.mark("prompt_ack", received, request_id=ack.get("id"))

    received, start = chat.wait(
        lambda frame: frame.get("type") == "message_start"
        and isinstance(frame.get("message"), dict)
        and frame["message"].get("role") == "assistant",
        PROMPT_TIMEOUT,
        "message_start_unobserved",
    )
    start_id = safe_id(start.get("messageId"))
    chat.mark("message_start", received, message_id=start.get("messageId"))

    received, delta = chat.wait(
        lambda frame: is_text_delta(frame) and bool(frame["assistantMessageEvent"].get("delta")),
        PROMPT_TIMEOUT,
        "text_delta_unobserved",
    )
    delta_id = safe_id(delta.get("messageId"))
    prefix_match = chat.token.startswith(delta["assistantMessageEvent"]["delta"].lstrip())
    chat.mark(
        "first_text_delta",
        received,
        message_id=delta.get("messageId"),
        prefix_matched=prefix_match,
    )

    received, end = chat.wait(
        lambda frame: frame.get("type") == "message_end"
        and isinstance(frame.get("message"), dict)
        and frame["message"].get("role") == "assistant",
        PROMPT_TIMEOUT,
        "message_end_unobserved",
    )
    end_id = safe_id(end.get("messageId"))
    exact = message_text(end).strip() == chat.token
    chat.mark(
        "message_end", received, message_id=end.get("messageId"), exact_reply=exact
    )
    chat.evidence["exact_reply"] = exact
    chat.evidence["reply_chars"] = len(chat.token) if exact else None
    if not exact:
        raise ProbeError("fail", "reply_not_exact")
    if not prefix_match:
        raise ProbeError("fail", "stream_prefix_mismatch")
    if not start_id or not (start_id == delta_id == end_id):
        raise ProbeError("unverified", "stream_id_mismatch")
    chat.evidence["message_id"] = start_id

    received, result = chat.wait(
        lambda frame: frame.get("type") == "prompt_result"
        and safe_id(frame.get("id")) == chat.request_id,
        PROMPT_TIMEOUT,
        "terminal_unobserved",
    )
    status = safe_id(result.get("status"), 40)
    settled = result.get("sessionSettled")
    chat.evidence["terminal_request_id"] = safe_id(result.get("id"))
    times = [event["ms"] for event in chat.events]
    times.append(round((received - chat.started) * 1000))
    if times != sorted(times):
        raise ProbeError("fail", "stream_event_order_invalid")
    chat.evidence["terminal_status"] = status
    chat.evidence["session_settled"] = settled is True
    chat.mark(
        "prompt_result",
        received,
        request_id=result.get("id"),
        session_settled=settled is True,
    )
    if status != "completed":
        raise ProbeError("fail", "terminal_not_completed")
    if settled is not True:
        raise ProbeError("unverified", "terminal_settled_unknown")


def cross_checks(chats: list[Chat]) -> None:
    first, second = chats
    for source, target in ((first, second), (second, first)):
        if any(
            frame.get("type") == "message_end" and source.token in message_text(frame)
            for _, frame in target.frames
        ):
            raise ProbeError("fail", "cross_chat_leak")
    for chat in chats:
        count = sum(
            1
            for _, frame in chat.frames
            if frame.get("type") == "message_end"
            and isinstance(frame.get("message"), dict)
            and frame["message"].get("role") == "assistant"
        )
        chat.evidence["assistant_message_count"] = count
        if count != 1:
            raise ProbeError("fail", "assistant_count_unexpected")
    ids = [chat.evidence.get("message_id") for chat in chats]
    # Native message IDs are scoped to one RPC process; equal IDs are valid.
    if not all(ids):
        raise ProbeError("unverified", "stream_id_missing")
    requests = [chat.request_id for chat in chats]
    if len(set(requests)) != len(requests):
        raise ProbeError("unverified", "request_ids_not_distinct")


def base_report(deadline: float) -> dict[str, Any]:
    return {
        "schema": SCHEMA,
        "platform": "darwin-arm64",
        "started_utc": now(),
        "bounds": {
            "deadline_s": round(deadline),
            "ready_s": int(READY_TIMEOUT),
            "prompt_s": int(PROMPT_TIMEOUT),
            "ollama_slots": 1,
            "prompts_in_flight": 1,
        },
        "isolation": {
            "home": "runner-inherited-temp",
            "cwd": "generated-temp-removed",
            "session_dir": "generated-temp-removed",
            "resumed_session": False,
        },
        "chats": [],
        "exit": {},
        "status": "unverified",
        "reason_code": "not_started",
    }


def run(args: argparse.Namespace) -> dict[str, Any]:
    deadline = min(args.deadline, MAX_DEADLINE)
    budget = Budget(deadline)
    report = base_report(deadline)
    chats: list[Chat] = []
    exits: dict[str, dict[str, Any]] = {}
    scratch: Path | None = None
    try:
        if sys.platform != "darwin" or platform.machine() != "arm64":
            raise ProbeError("unverified", "platform_unsupported")
        home = runner_home()
        provider, slash, model_id = args.model.partition("/")
        if not slash or not provider or not model_id:
            raise ProbeError("unverified", "model_arg_invalid")
        version = verify_omp(args.omp, home)
        report["omp_version"] = version
        report["model_provider"] = provider
        report["model_id"] = model_id
        scratch = Path(tempfile.mkdtemp(prefix="qa-mac-p0-"))
        tokens = {
            name: f"QA-P0-{name}-{secrets.token_hex(4).upper()}"
            for name in ("A", "B")
        }
        for name in ("A", "B"):
            chats.append(
                Chat(name, args.omp, args.model, home, scratch, tokens[name], budget)
            )
        # Both children are booted and alive; prompts stay serialized for the
        # single provisioned Ollama slot.
        failures = []
        for chat in chats:
            try:
                probe_chat(chat, provider, model_id, args.model)
                chat.evidence.update(status="pass", reason_code="none")
            except ProbeError as error:
                chat.evidence.update(status=error.status, reason_code=error.reason)
                failures.append(error)
        report["chats"] = [chat.summary() for chat in chats]
        if failures:
            raise next((error for error in failures if error.status == "fail"), failures[0])
        cross_checks(chats)
        report["chats"] = [chat.summary() for chat in chats]
        report["status"] = "pass"
        report["reason_code"] = "none"
    except ProbeError as error:
        report["status"] = error.status
        report["reason_code"] = error.reason
        report["chats"] = [chat.summary() for chat in chats]
    finally:
        for chat in chats:
            exits[chat.name] = chat.shutdown()
        report["exit"] = exits
        if report["status"] == "pass":
            for evidence in exits.values():
                if evidence["code"] is None or not evidence["stdout_eof"]:
                    report["status"] = "unverified"
                    report["reason_code"] = "exit_unobserved"
                    break
                if evidence["code"] != 0:
                    report["status"] = "fail"
                    report["reason_code"] = "exit_nonzero"
                    break
        if scratch is not None:
            shutil.rmtree(scratch, ignore_errors=True)
        report["finished_utc"] = now()
    return report


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--omp", required=True, help="absolute pinned OMP executable")
    parser.add_argument("--model", required=True, help="provider/model from the provisioned config")
    parser.add_argument(
        "--deadline",
        type=float,
        default=DEFAULT_DEADLINE,
        help=f"total seconds (default {DEFAULT_DEADLINE:.0f}, cap {MAX_DEADLINE:.0f})",
    )
    args = parser.parse_args(argv)
    try:
        report = run(args)
    except ProbeError as error:
        report = base_report(min(args.deadline, MAX_DEADLINE))
        report["status"] = error.status
        report["reason_code"] = error.reason
    except BaseException:
        report = base_report(min(args.deadline, MAX_DEADLINE))
        report["status"] = "unverified"
        report["reason_code"] = "internal_error"
    sys.stdout.write(
        json.dumps(report, indent=2, sort_keys=True, ensure_ascii=False) + "\n"
    )
    return _STATUSES[report["status"]]


if __name__ == "__main__":
    raise SystemExit(main())
