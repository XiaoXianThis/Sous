#!/usr/bin/env python3
"""Provision/preflight/teardown for the runner-local Ollama used by bot-workspace QA.

Only a real Ollama server on 127.0.0.1 is contacted. The script writes a
default-profile OMP ``models.yml`` into a caller-supplied fresh QA HOME; it
never edits application state (``model.json``), never handles credentials and
never substitutes a synthetic model response.

    python3 model_ollama.py provision --home /abs/fresh/home --num-ctx 12288 \
        --omp /abs/path/to/omp --status-out /abs/status.json
    python3 model_ollama.py preflight --home /abs/fresh/home
    python3 model_ollama.py teardown  --home /abs/fresh/home
"""

from __future__ import annotations

import argparse
import json
import os
import shutil
import signal
import subprocess
import sys
import tarfile
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any

PROVIDER_ID = "ollama-qa"
BASE_MODEL = "qwen3:4b-instruct-2507-q4_K_M"
DERIVED_MODEL = "bot-workspace-qwen3-4b"
DEFAULT_PORT = 11434
OLLAMA_DOWNLOAD_URL = "https://ollama.com/download/ollama-darwin.tgz"
TOOL_NAME = "report_value"

EXIT_OK = 0
EXIT_LOCAL = 1
EXIT_BLOCKED = 2

HTTP_TIMEOUT = 30
SERVER_WAIT_SECONDS = 120
PULL_TIMEOUT_SECONDS = 900
OMP_TIMEOUT_SECONDS = 90
TEARDOWN_WAIT_SECONDS = 10
DOWNLOAD_TIMEOUT = 60

# Mirrors omp_environment.dart: only OS paths and locale reach a child OMP.
_SYSTEM_ENV_NAMES = {
    "appdata", "comspec", "home", "homedrive", "homepath", "lang", "lc_all",
    "lc_ctype", "localappdata", "path", "pathext", "programdata", "systemroot",
    "temp", "tmp", "tmpdir", "user", "userprofile", "windir", "xdg_cache_home",
    "xdg_config_home", "xdg_data_home", "xdg_state_home",
}
_REDIRECTED_ENV_NAMES = {
    "home", "userprofile", "homedrive", "homepath", "appdata", "localappdata",
}


class CliFailure(Exception):
    def __init__(self, code: int, payload: dict[str, Any]) -> None:
        super().__init__(payload.get("reason", "failed"))
        self.code = code
        self.payload = payload


def status(phase: str, status_value: str, reason: str, **extra: Any) -> dict[str, Any]:
    result: dict[str, Any] = {
        "phase": phase,
        "status": status_value,
        "reason": reason,
    }
    result.update(extra)
    return result


def emit(payload: dict[str, Any], status_out: str | None) -> None:
    line = json.dumps(payload, sort_keys=True, separators=(",", ":"))
    print(line, flush=True)
    if status_out:
        target = Path(status_out)
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(line + "\n", encoding="utf-8")


def fail(phase: str, reason: str, *, code: int = EXIT_BLOCKED, **extra: Any) -> None:
    raise CliFailure(code, status(phase, "blocked" if code == EXIT_BLOCKED else "fail", reason, **extra))


# ---------------------------------------------------------------------------
# Pure renderers (also exercised by model_ollama_test.py)
# ---------------------------------------------------------------------------

def render_modelfile(num_ctx: int) -> str:
    return (
        f"FROM {BASE_MODEL}\n"
        f"PARAMETER num_ctx {num_ctx}\n"
        "PARAMETER temperature 0\n"
        "PARAMETER seed 0\n"
    )


def render_models_yaml(
    port: int, num_ctx: int, *, provider: str = PROVIDER_ID, model: str = DERIVED_MODEL,
    display_name: str = "QA Ollama qwen3 4B",
) -> str:
    return (
        "providers:\n"
        f"  {provider}:\n"
        f"    baseUrl: http://127.0.0.1:{port}/v1\n"
        "    api: openai-completions\n"
        "    auth: none\n"
        "    models:\n"
        f"      - id: {model}\n"
        f"        name: {display_name}\n"
        "        reasoning: false\n"
        "        input: [text]\n"
        f"        contextWindow: {num_ctx}\n"
        "        maxTokens: 4096\n"
        "        compat:\n"
        "          supportsReasoningEffort: false\n"
    )


def tool_probe_body(*, model: str = DERIVED_MODEL) -> dict[str, Any]:
    return {
        "model": model,
        "messages": [
            {
                "role": "system",
                "content": "You must call the provided tool. Do not answer in prose.",
            },
            {
                "role": "user",
                "content": "Call report_value with value 42 now.",
            },
        ],
        "tools": [
            {
                "type": "function",
                "function": {
                    "name": TOOL_NAME,
                    "description": "Report a single numeric value",
                    "parameters": {
                        "type": "object",
                        "properties": {"value": {"type": "integer"}},
                        "required": ["value"],
                    },
                },
            },
        ],
        "temperature": 0,
        "max_tokens": 128,
        "stream": False,
    }


def classify_tool_probe(reply: Any) -> tuple[bool, str]:
    """True only for a genuine tool call with the requested function name."""
    if not isinstance(reply, dict):
        return False, "probe_bad_response"
    choices = reply.get("choices")
    if not isinstance(choices, list) or not choices:
        return False, "probe_no_choices"
    first = choices[0]
    if not isinstance(first, dict):
        return False, "probe_bad_choice"
    message = first.get("message")
    if not isinstance(message, dict):
        return False, "probe_bad_message"
    calls = message.get("tool_calls")
    if not isinstance(calls, list):
        return False, "probe_no_tool_calls"
    for call in calls:
        if not isinstance(call, dict):
            continue
        function = call.get("function")
        if isinstance(function, dict) and function.get("name") == TOOL_NAME:
            return True, "tool_call_confirmed"
    return False, "probe_wrong_tool"


def omp_environment(home: Path) -> dict[str, str]:
    """Copy of the app's allowlist child environment with HOME redirected."""
    environment = {
        key: value
        for key, value in os.environ.items()
        if key.lower() in _SYSTEM_ENV_NAMES
    }
    for key in list(environment):
        lowered = key.lower()
        if lowered in _REDIRECTED_ENV_NAMES or lowered.startswith("xdg_"):
            del environment[key]
    environment["HOME"] = str(home)
    return environment


def ollama_environment(home: Path, port: int) -> dict[str, str]:
    environment = dict(os.environ)
    environment["HOME"] = str(home)
    environment["OLLAMA_HOST"] = f"127.0.0.1:{port}"
    environment["OLLAMA_MODELS"] = str(home / ".ollama" / "models")
    return environment


def server_environment(home: Path, port: int) -> dict[str, str]:
    """Bound the 12288-token KV cache: one parallel slot, one loaded model."""
    environment = ollama_environment(home, port)
    environment["OLLAMA_NUM_PARALLEL"] = "1"
    environment["OLLAMA_MAX_LOADED_MODELS"] = "1"
    return environment


# ---------------------------------------------------------------------------
# HTTP helpers (real local server only)
# ---------------------------------------------------------------------------

def base_url(port: int) -> str:
    return f"http://127.0.0.1:{port}"


def http_json(
    url: str,
    payload: dict[str, Any] | None = None,
    timeout: int = HTTP_TIMEOUT,
) -> Any:
    body = json.dumps(payload).encode("utf-8") if payload is not None else None
    request = urllib.request.Request(
        url,
        data=body,
        headers={"Content-Type": "application/json"} if body else {},
        method="POST" if body is not None else "GET",
    )
    with urllib.request.urlopen(request, timeout=timeout) as response:
        return json.loads(response.read().decode("utf-8"))


def server_healthy(port: int) -> bool:
    try:
        reply = http_json(base_url(port) + "/api/tags", timeout=5)
    except (OSError, ValueError, urllib.error.URLError):
        return False
    return isinstance(reply, dict) and isinstance(reply.get("models"), list)


def derived_model_parameters(port: int) -> str | None:
    try:
        reply = http_json(
            base_url(port) + "/api/show",
            {"model": DERIVED_MODEL},
        )
    except (OSError, ValueError, urllib.error.URLError):
        return None
    if not isinstance(reply, dict):
        return None
    parameters = reply.get("parameters")
    return parameters if isinstance(parameters, str) else None


def run_tool_probe(port: int) -> tuple[bool, str]:
    try:
        reply = http_json(
            base_url(port) + "/v1/chat/completions",
            tool_probe_body(),
            timeout=180,
        )
    except (OSError, ValueError, urllib.error.URLError):
        return False, "probe_http_failed"
    return classify_tool_probe(reply)


# ---------------------------------------------------------------------------
# Process identity and lifecycle
# ---------------------------------------------------------------------------

def pid_file(home: Path) -> Path:
    return home / "ollama.pid"


def read_pid_record(home: Path) -> dict[str, Any] | None:
    try:
        record = json.loads(pid_file(home).read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None
    if not isinstance(record, dict):
        return None
    if not isinstance(record.get("pid"), int) or not isinstance(record.get("binary"), str):
        return None
    if not isinstance(record.get("start"), str) or not isinstance(record.get("port"), int):
        return None
    return record


def ps_fields(pid: int) -> tuple[str, str] | None:
    if pid <= 1 or pid == os.getpid():
        return None
    try:
        start = subprocess.run(
            ["ps", "-p", str(pid), "-o", "lstart="],
            capture_output=True, text=True, timeout=10, check=False,
        )
        if start.returncode != 0:
            start = subprocess.run(
                ["ps", "-p", str(pid), "-o", "start="],
                capture_output=True, text=True, timeout=10, check=False,
            )
        command = subprocess.run(
            ["ps", "-p", str(pid), "-o", "command="],
            capture_output=True, text=True, timeout=10, check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return None
    if start.returncode != 0 or command.returncode != 0:
        return None
    return start.stdout.strip(), command.stdout.strip()


def is_our_server(record: dict[str, Any]) -> bool:
    fields = ps_fields(record["pid"])
    if fields is None:
        return False
    start, command = fields
    if start != record["start"]:
        return False
    binary = record["binary"]
    return binary in command and "serve" in command.split()


def write_pid_record(home: Path, pid: int, binary: str, port: int) -> None:
    fields = ps_fields(pid)
    if fields is None:
        fail("provision", "server_process_lost", code=EXIT_LOCAL)
    target = pid_file(home)
    temporary = target.with_suffix(".tmp")
    temporary.write_text(
        json.dumps(
            {"pid": pid, "binary": binary, "start": fields[0], "port": port},
            sort_keys=True,
        ) + "\n",
        encoding="utf-8",
    )
    temporary.replace(target)


def _safe_member_target(bindir: Path, name: str) -> Path | None:
    """Resolve a tar member under bindir, rejecting absolute paths and '..'."""
    parts = Path(name).parts
    if Path(name).is_absolute() or not parts or ".." in parts:
        return None
    target = bindir.joinpath(*parts)
    try:
        target.resolve().relative_to(bindir.resolve())
    except (OSError, ValueError):
        return None
    return target


def extract_ollama_bundle(archive: Path, bindir: Path) -> str:
    """Vetted extraction preserving the archive layout, dylibs and symlinks."""
    try:
        with tarfile.open(archive, "r:gz") as bundle:
            for member in bundle.getmembers():
                target = _safe_member_target(bindir, member.name)
                if target is None:
                    continue
                if member.isdir():
                    target.mkdir(parents=True, exist_ok=True)
                elif member.issym():
                    link = _safe_member_target(target.parent, member.linkname)
                    if link is None:
                        continue
                    target.parent.mkdir(parents=True, exist_ok=True)
                    target.unlink(missing_ok=True)
                    os.symlink(os.path.relpath(link, target.parent), target)
                elif member.isfile():
                    target.parent.mkdir(parents=True, exist_ok=True)
                    stream = bundle.extractfile(member)
                    if stream is None:
                        fail("provision", "ollama_archive_unreadable")
                    with stream, open(target, "wb") as output:
                        shutil.copyfileobj(stream, output)
                    target.chmod(0o755 if member.mode & 0o111 else 0o644)
    except (OSError, tarfile.TarError):
        fail("provision", "ollama_archive_invalid")
    binary = bindir / "ollama"
    if not binary.is_file() or not os.access(binary, os.X_OK):
        fail("provision", "ollama_archive_invalid")
    return str(binary)


def find_or_install_ollama(home: Path, supplied: str | None) -> str:
    if supplied:
        binary = Path(supplied)
        if not binary.is_absolute() or not binary.is_file() or not os.access(binary, os.X_OK):
            fail("provision", "invalid_ollama_binary", code=EXIT_LOCAL)
        return str(binary)
    located = shutil.which("ollama")
    if located:
        return str(Path(located).resolve())

    bindir = home / "bin"
    bindir.mkdir(parents=True, exist_ok=True)
    binary = bindir / "ollama"
    if binary.is_file() and os.access(binary, os.X_OK):
        return str(binary)
    archive = bindir / "ollama-darwin.tgz"
    try:
        request = urllib.request.Request(OLLAMA_DOWNLOAD_URL)
        with urllib.request.urlopen(request, timeout=DOWNLOAD_TIMEOUT) as response, \
                open(archive, "wb") as output:
            shutil.copyfileobj(response, output, length=1 << 20)
    except (OSError, urllib.error.URLError):
        archive.unlink(missing_ok=True)
        fail("provision", "ollama_download_failed")
    binary = extract_ollama_bundle(archive, bindir)
    archive.unlink(missing_ok=True)
    return binary


def start_server(home: Path, binary: str, port: int) -> dict[str, Any]:
    if server_healthy(port):
        record = read_pid_record(home)
        if record is None or not is_our_server(record) or record.get("port") != port:
            fail("provision", "port_already_served")
        return record
    log = home / "ollama.log"
    with open(log, "ab", buffering=0) as output:
        process = subprocess.Popen(
            [binary, "serve"],
            stdout=output,
            stderr=subprocess.STDOUT,
            stdin=subprocess.DEVNULL,
            env=server_environment(home, port),
            cwd=str(home),
            start_new_session=True,
        )
    write_pid_record(home, process.pid, binary, port)
    deadline = time.monotonic() + SERVER_WAIT_SECONDS
    while time.monotonic() < deadline:
        if server_healthy(port):
            return read_pid_record(home) or {}
        if ps_fields(process.pid) is None:
            break
        time.sleep(0.5)
    fail("provision", "server_not_healthy", log=str(log))


def run_ollama(
    binary: str,
    args: list[str],
    home: Path,
    port: int,
    log: Path,
    timeout: int,
    phase: str,
) -> None:
    with open(log, "ab", buffering=0) as output:
        output.write(("+ " + " ".join([binary, *args]) + "\n").encode("utf-8"))
        try:
            result = subprocess.run(
                [binary, *args],
                stdout=output,
                stderr=subprocess.STDOUT,
                stdin=subprocess.DEVNULL,
                env=ollama_environment(home, port),
                cwd=str(home),
                timeout=timeout,
                check=False,
            )
        except (OSError, subprocess.SubprocessError):
            fail(phase, "ollama_command_failed", log=str(log))
    if result.returncode != 0:
        fail(phase, "ollama_command_exit", exit_code=result.returncode, log=str(log))


def verify_omp(
    omp: str | None, home: Path, *, provider: str = PROVIDER_ID, model: str = DERIVED_MODEL,
) -> str:
    executable = omp or shutil.which("omp")
    if not executable:
        return "skipped_no_omp"
    path = Path(executable)
    if not path.is_absolute() or not path.is_file():
        fail("config", "invalid_omp_binary", code=EXIT_LOCAL)
    try:
        result = subprocess.run(
            [str(path), "models", "--json"],
            capture_output=True,
            text=True,
            timeout=OMP_TIMEOUT_SECONDS,
            env=omp_environment(home),
            cwd=str(home),
            check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return "failed_to_run"
    if result.returncode != 0:
        return "failed_to_run"
    try:
        listing = json.loads(result.stdout)
    except ValueError:
        return "bad_json"
    if not any(
        isinstance(item, dict)
        and item.get("provider") == provider
        and item.get("id") == model
        for item in _walk_dicts(listing)
    ):
        return "model_not_listed"
    return "pass"


def require_omp_verification(result: str, explicit: bool, phase: str) -> str:
    if explicit and result != "pass":
        fail(phase, "omp_" + result)
    return result


def _walk_dicts(value: Any) -> Any:
    if isinstance(value, dict):
        yield value
        for nested in value.values():
            yield from _walk_dicts(nested)
    elif isinstance(value, list):
        for nested in value:
            yield from _walk_dicts(nested)


def check_runtime(home: Path, port: int, omp: str | None) -> dict[str, Any]:
    if not server_healthy(port):
        fail("preflight", "server_unhealthy")
    parameters = derived_model_parameters(port)
    if parameters is None or "num_ctx" not in parameters:
        fail("preflight", "model_not_loaded")
    ok, reason = run_tool_probe(port)
    if not ok:
        fail("preflight", reason)
    verification = require_omp_verification(
        verify_omp(omp, home), omp is not None, "preflight",
    )
    return {
        "model": DERIVED_MODEL,
        "provider": PROVIDER_ID,
        "tool_probe": reason,
        "omp_models": verification,
    }


# ---------------------------------------------------------------------------
# Commands
# ---------------------------------------------------------------------------

def command_provision(args: argparse.Namespace, status_out: str | None) -> dict[str, Any]:
    home: Path = args.home
    if not home.is_absolute():
        fail("provision", "home_must_be_absolute", code=EXIT_LOCAL)
    if args.num_ctx not in (8192, 12288):
        fail("provision", "unsupported_num_ctx", code=EXIT_LOCAL)
    home.mkdir(parents=True, exist_ok=True)
    (home / ".omp" / "agent").mkdir(parents=True, exist_ok=True)
    (home / ".ollama" / "models").mkdir(parents=True, exist_ok=True)

    binary = find_or_install_ollama(home, args.ollama_bin)
    record = start_server(home, binary, args.port)
    run_ollama(
        binary, ["pull", BASE_MODEL], home, args.port,
        home / "pull.log", PULL_TIMEOUT_SECONDS, "pull",
    )
    modelfile = home / "Modelfile"
    modelfile.write_text(render_modelfile(args.num_ctx), encoding="utf-8")
    run_ollama(
        binary,
        ["create", DERIVED_MODEL, "-f", str(modelfile)],
        home, args.port, home / "create.log", PULL_TIMEOUT_SECONDS, "config",
    )
    details = check_runtime(home, args.port, None)
    config = home / ".omp" / "agent" / "models.yml"
    temporary = config.with_suffix(".yml.tmp")
    temporary.write_text(render_models_yaml(args.port, args.num_ctx), encoding="utf-8")
    temporary.replace(config)
    # Verify OMP only after models.yml exists, so --json sees the new provider.
    details["omp_models"] = require_omp_verification(
        verify_omp(args.omp, home), args.omp is not None, "config",
    )
    return status(
        "config", "pass", "configured",
        num_ctx=args.num_ctx,
        ollama_pid=record.get("pid"),
        **details,
    )


def command_preflight(args: argparse.Namespace, status_out: str | None) -> dict[str, Any]:
    home: Path = args.home
    if not home.is_absolute() or not home.is_dir():
        fail("preflight", "invalid_home", code=EXIT_LOCAL)
    details = check_runtime(home, args.port, args.omp)
    config = home / ".omp" / "agent" / "models.yml"
    if not config.is_file() or render_models_yaml(args.port, args.num_ctx) != config.read_text(encoding="utf-8"):
        fail("preflight", "models_config_mismatch", code=EXIT_LOCAL)
    return status("preflight", "pass", "runtime_ready", num_ctx=args.num_ctx, **details)


def process_alive(pid: int) -> bool:
    """A zombie has exited and must not be counted as a live server."""
    try:
        result = subprocess.run(
            ["ps", "-p", str(pid), "-o", "stat="],
            capture_output=True, text=True, timeout=10, check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return False
    if result.returncode != 0:
        return False
    state = result.stdout.strip()
    return bool(state) and "Z" not in state


def command_teardown(args: argparse.Namespace, status_out: str | None) -> dict[str, Any]:
    home: Path = args.home
    record = read_pid_record(home)
    if record is None:
        return status("teardown", "blocked", "no_pid_record")
    if record.get("port") != args.port or not is_our_server(record):
        return status("teardown", "blocked", "stale_pid")
    pid = record["pid"]
    try:
        os.kill(pid, signal.SIGTERM)
    except ProcessLookupError:
        pid_file(home).unlink(missing_ok=True)
        return status("teardown", "blocked", "stale_pid")
    except OSError:
        fail("teardown", "kill_failed", code=EXIT_BLOCKED)
    deadline = time.monotonic() + TEARDOWN_WAIT_SECONDS
    while time.monotonic() < deadline and process_alive(pid):
        time.sleep(0.2)
    if process_alive(pid):
        try:
            os.kill(pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        except OSError:
            fail("teardown", "kill_failed", code=EXIT_BLOCKED)
        deadline = time.monotonic() + TEARDOWN_WAIT_SECONDS
        while time.monotonic() < deadline and process_alive(pid):
            time.sleep(0.2)
        if process_alive(pid):
            fail("teardown", "process_still_alive", code=EXIT_BLOCKED)
    pid_file(home).unlink(missing_ok=True)
    return status("teardown", "pass", "stopped", ollama_pid=pid)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)

    def add_common(sub: argparse.ArgumentParser) -> None:
        sub.add_argument("--home", type=Path, required=True, help="absolute fresh QA HOME")
        sub.add_argument("--status-out", default=None, help="path for the JSON status artifact")
        sub.add_argument("--port", type=int, default=DEFAULT_PORT)
        sub.add_argument("--omp", default=None, help="absolute bundled OMP path for --json verification")

    provision = commands.add_parser("provision")
    add_common(provision)
    provision.add_argument("--ollama-bin", default=None)
    provision.add_argument("--num-ctx", type=int, default=8192, choices=(8192, 12288))

    preflight = commands.add_parser("preflight")
    add_common(preflight)
    preflight.add_argument("--num-ctx", type=int, default=8192, choices=(8192, 12288))

    teardown = commands.add_parser("teardown")
    add_common(teardown)

    return parser


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    handlers = {
        "provision": command_provision,
        "preflight": command_preflight,
        "teardown": command_teardown,
    }
    try:
        payload = handlers[args.command](args, args.status_out)
    except CliFailure as failure:
        emit(failure.payload, args.status_out)
        return failure.code
    except (OSError, ValueError) as error:
        emit(status(args.command, "fail", "local_error", detail=type(error).__name__), args.status_out)
        return EXIT_LOCAL
    emit(payload, args.status_out)
    return EXIT_OK


if __name__ == "__main__":
    sys.exit(main())
