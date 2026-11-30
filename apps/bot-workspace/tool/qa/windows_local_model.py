#!/usr/bin/env python3
"""Isolated Windows x64 CPU loopback model provider for bot-workspace QA.

This is a QA-only helper. It downloads pinned official artifacts, unpacks them
into a caller-supplied fresh temporary HOME, writes an isolated OMP provider
config there, runs a private loopback llama-server process, and can perform a
bounded first-text-reply preflight. It never claims tool calling, never reads
user profiles or credentials, never starts or reuses a user service, and never
opens a desktop window.

Commands (all paths must be absolute):

    python windows_local_model.py plan [--model qwen3-1.7b|qwen3-0.6b]
    python windows_local_model.py provision --home <fresh-temp-dir> [--model qwen3-0.6b] [--port 11435]
    python windows_local_model.py preflight --home <fresh-temp-dir>
    python windows_local_model.py status --home <fresh-temp-dir>
    python windows_local_model.py teardown --home <fresh-temp-dir>

Exactly two pinned models are accepted (nothing else):
    qwen3-1.7b (default): ggml-org/Qwen3-1.7B-GGUF @ daeb8e2d528a760970442092f6bf1e55c3b659eb,
                          Qwen3-1.7B-Q4_K_M.gguf, served as llama-qa/qwen3-1.7b.
    qwen3-0.6b:           ggml-org/Qwen3-0.6B-GGUF @ afe8ad3577aa22500b3cd1c880f153b3b0e1cae8,
                          Qwen3-0.6B-Q8_0.gguf, served as llama-qa/qwen3-0.6b.
Non-provision actions read the provisioned model from state.json; an optional
--model on them must agree with that state.
Pinned runtime: ggml-org/llama.cpp release b11132, llama-b11132-bin-win-cpu-x64.zip
Server: ctx 8192, one slot, --jinja --metrics --reasoning off and server-level
        chat-template-kwargs so plain OMP requests also get text, not reasoning only.
The runtime digest comes from the GitHub release asset digest; the model digest
comes from the revision-pinned Hugging Face blobs API. Both are cross-checked at
provision time and again against downloaded bytes. Only synthetic prompts are sent.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request
import zipfile
from dataclasses import dataclass
from pathlib import Path
from types import MappingProxyType
from typing import Any, Mapping

SCHEMA = "bot-workspace/windows-local-model/v1"
PROVIDER_ID = "llama-qa"
DEFAULT_PORT = 11435
DEFAULT_NUM_CTX = 8192
NUM_PARALLEL = 1
MAX_TOKENS = 4096
DEFAULT_THREADS = 4
FIRST_TEXT_MARKER = "QA_WIN_LOCAL_OK"

RELEASE_TAG = "b11132"
RUNTIME_ASSET = "llama-b11132-bin-win-cpu-x64.zip"
RUNTIME_URL = (
    "https://github.com/ggml-org/llama.cpp/releases/download/"
    f"{RELEASE_TAG}/{RUNTIME_ASSET}"
)
RUNTIME_SHA256 = "b13e12c2ca5f9e9d64376121d4aebb13f1b94cf912db640127b994e8e0e8c433"
RUNTIME_SIZE = 18558871
RUNTIME_API = f"https://api.github.com/repos/ggml-org/llama.cpp/releases/tags/{RELEASE_TAG}"


@dataclass(frozen=True)
class ModelSpec:
    """One pinned GGUF build; instances are the only accepted --model values."""

    key: str
    model_id: str
    repo: str
    revision: str
    file: str
    sha256: str
    size: int
    display_name: str

    @property
    def qualified(self) -> str:
        return f"{PROVIDER_ID}/{self.model_id}"

    @property
    def url(self) -> str:
        return f"https://huggingface.co/{self.repo}/resolve/{self.revision}/{self.file}"

    @property
    def api(self) -> str:
        return f"https://huggingface.co/api/models/{self.repo}/revision/{self.revision}?blobs=true"


MODELS: Mapping[str, ModelSpec] = MappingProxyType({
    "qwen3-1.7b": ModelSpec(
        key="qwen3-1.7b",
        model_id="qwen3-1.7b",
        repo="ggml-org/Qwen3-1.7B-GGUF",
        revision="daeb8e2d528a760970442092f6bf1e55c3b659eb",
        file="Qwen3-1.7B-Q4_K_M.gguf",
        sha256="d2387ca2dbfee2ffabce7120d3770dadca0b293052bc2f0e138fdc940d9bc7b5",
        size=1282439264,
        display_name="QA native llama.cpp Qwen3 1.7B",
    ),
    "qwen3-0.6b": ModelSpec(
        key="qwen3-0.6b",
        model_id="qwen3-0.6b",
        repo="ggml-org/Qwen3-0.6B-GGUF",
        revision="afe8ad3577aa22500b3cd1c880f153b3b0e1cae8",
        file="Qwen3-0.6B-Q8_0.gguf",
        sha256="361cc68159042c36ebff7715dc5a2e4612153e88f3e9c9c234820849d6dc9e1d",
        size=804753632,
        display_name="QA native llama.cpp Qwen3 0.6B",
    ),
})
DEFAULT_MODEL_KEY = "qwen3-1.7b"
DEFAULT_MODEL = MODELS[DEFAULT_MODEL_KEY]

USER_AGENT = "bot-workspace-qa/1.0"
HTTP_TIMEOUT = 30
CREATE_NO_WINDOW = 0x08000000
CREATE_NEW_PROCESS_GROUP = 0x00000200
OWNED_HOME_NAMES = {
    ".omp", "bin", "models", "state.json", "receipt.json", "server.log",
    "runtime.zip", "runtime.zip.part", "model.gguf.part",
}

EXIT_OK = 0
EXIT_BLOCKED = 1
EXIT_FAIL = 2

# Mirrors the app's child-environment allowlist; redirected variables are
# overwritten below so no credential-bearing user location reaches the child.
_ENV_ALLOWLIST = {
    "appdata", "comspec", "home", "homedrive", "homepath", "lang", "lc_all",
    "lc_ctype", "localappdata", "path", "pathext", "programdata", "systemroot",
    "temp", "tmp", "tmpdir", "user", "userprofile", "windir", "xdg_cache_home",
    "xdg_config_home", "xdg_data_home", "xdg_state_home",
}


class QAError(Exception):
    def __init__(self, code: int, phase: str, status: str, reason: str, **extra: Any) -> None:
        super().__init__(reason)
        self.code = code
        self.payload = make_receipt(phase, status, reason, **extra)


def make_receipt(
    phase: str, status: str, reason: str, *, model: ModelSpec | None = None, **extra: Any
) -> dict[str, Any]:
    spec = model or DEFAULT_MODEL
    payload: dict[str, Any] = {
        "schema": SCHEMA,
        "phase": phase,
        "status": status,
        "reason": reason,
        "provider": PROVIDER_ID,
        "model_key": spec.key,
        "model_id": spec.model_id,
        "model_qualified": spec.qualified,
        "first_text_marker": FIRST_TEXT_MARKER,
        "tool_capability_claimed": False,
        "context_window": DEFAULT_NUM_CTX,
        "parallel_slots": NUM_PARALLEL,
        "runtime": {
            "tag": RELEASE_TAG,
            "asset": RUNTIME_ASSET,
            "url": RUNTIME_URL,
            "sha256": RUNTIME_SHA256,
            "size": RUNTIME_SIZE,
        },
        "model": {
            "repo": spec.repo,
            "revision": spec.revision,
            "file": spec.file,
            "url": spec.url,
            "sha256": spec.sha256,
            "size": spec.size,
        },
    }
    payload.update(extra)
    return payload


def emit(payload: dict[str, Any], status_out: str | None) -> None:
    line = json.dumps(payload, sort_keys=True, separators=(",", ":"))
    print(line, flush=True)
    if status_out:
        target = Path(status_out)
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(line + "\n", encoding="utf-8")


def blocked(phase: str, reason: str, **extra: Any) -> QAError:
    return QAError(EXIT_BLOCKED, phase, "blocked", reason, **extra)


def failed(phase: str, reason: str, **extra: Any) -> QAError:
    return QAError(EXIT_FAIL, phase, "fail", reason, **extra)


def http_json(url: str, timeout: float = HTTP_TIMEOUT) -> Any:
    request = urllib.request.Request(url, headers={"User-Agent": USER_AGENT})
    with urllib.request.urlopen(request, timeout=timeout) as response:
        return json.loads(response.read().decode("utf-8"))


def sha256_of(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def verify_remote_pins(model: ModelSpec) -> dict[str, str]:
    """Cross-check the pinned constants against the official release APIs."""
    observed: dict[str, str] = {}
    runtime = http_json(RUNTIME_API)
    asset = next((a for a in runtime.get("assets", []) if a.get("name") == RUNTIME_ASSET), None)
    if not asset:
        raise failed("pin", f"official release {RELEASE_TAG} has no asset {RUNTIME_ASSET}", model=model)
    runtime_digest = str(asset.get("digest", "")).removeprefix("sha256:")
    if runtime_digest != RUNTIME_SHA256:
        raise failed("pin", f"runtime digest differs from pinned value: {runtime_digest}", model=model)
    if asset.get("size") is not None and asset["size"] != RUNTIME_SIZE:
        raise failed("pin", f"runtime size differs from pinned value: {asset['size']}", model=model)

    listed = http_json(model.api)
    sibling = next(
        (s for s in listed.get("siblings", []) if s.get("rfilename") == model.file), None
    )
    if not sibling:
        raise failed("pin", f"official model repo {model.repo} has no {model.file}", model=model)
    lfs = sibling.get("lfs") or {}
    model_digest = str(lfs.get("sha256", ""))
    if model_digest != model.sha256:
        raise failed("pin", f"model digest differs from pinned value: {model_digest}", model=model)
    if lfs.get("size") is not None and lfs["size"] != model.size:
        raise failed("pin", f"model size differs from pinned value: {lfs['size']}", model=model)

    observed["runtime_digest"] = runtime_digest
    observed["model_digest"] = model_digest
    return observed


def download_verified(
    url: str,
    destination: Path,
    expected_sha256: str,
    expected_size: int,
    timeout: float,
    label: str,
    model: ModelSpec | None = None,
) -> int:
    """Stream to a sibling .part file, verify bytes, then atomically publish."""
    if destination.exists():
        if sha256_of(destination) == expected_sha256:
            return destination.stat().st_size
        destination.unlink()

    partial = destination.with_name(destination.name + ".part")
    if partial.exists():
        if sha256_of(partial) == expected_sha256:
            os.replace(partial, destination)
            return destination.stat().st_size
        partial.unlink()

    destination.parent.mkdir(parents=True, exist_ok=True)
    deadline = time.monotonic() + timeout
    digest = hashlib.sha256()
    total = 0
    request = urllib.request.Request(url, headers={"User-Agent": USER_AGENT})
    try:
        with urllib.request.urlopen(request, timeout=min(HTTP_TIMEOUT, timeout)) as response:
            with partial.open("wb") as stream:
                while True:
                    if time.monotonic() > deadline:
                        raise TimeoutError(f"{label} download exceeded {timeout:.0f}s")
                    chunk = response.read(1024 * 1024)
                    if not chunk:
                        break
                    stream.write(chunk)
                    digest.update(chunk)
                    total += len(chunk)
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        partial.unlink(missing_ok=True)
        raise failed("download", f"{label} download failed: {exc}", model=model) from exc

    if digest.hexdigest() != expected_sha256:
        partial.unlink(missing_ok=True)
        raise failed("download", f"{label} SHA-256 mismatch: {digest.hexdigest()}", model=model)
    if total != expected_size:
        partial.unlink(missing_ok=True)
        raise failed("download", f"{label} size mismatch: {total} != {expected_size}", model=model)
    os.replace(partial, destination)
    return total


def unpack_runtime(runtime_zip: Path, bin_dir: Path, model: ModelSpec | None = None) -> Path:
    bin_dir.mkdir(parents=True, exist_ok=True)
    with zipfile.ZipFile(runtime_zip) as archive:
        for name in archive.namelist():
            path = Path(name)
            if path.is_absolute() or ".." in path.parts:
                raise failed("unpack", f"unsafe path in official archive: {name}", model=model)
            archive.extract(name, bin_dir)
    servers = [p for p in bin_dir.rglob("llama-server.exe") if p.is_file()]
    if len(servers) != 1:
        raise failed("unpack", f"expected one llama-server.exe, found {len(servers)}", model=model)
    return servers[0]


def render_models_yaml(port: int, num_ctx: int, model: ModelSpec) -> str:
    return (
        "providers:\n"
        f"  {PROVIDER_ID}:\n"
        f"    baseUrl: http://127.0.0.1:{port}/v1\n"
        "    api: openai-completions\n"
        "    auth: none\n"
        "    models:\n"
        f"      - id: {model.model_id}\n"
        f"        name: {model.display_name}\n"
        "        reasoning: false\n"
        "        input: [text]\n"
        f"        contextWindow: {num_ctx}\n"
        f"        maxTokens: {MAX_TOKENS}\n"
        "        compat:\n"
        "          supportsReasoningEffort: false\n"
    )


def child_environment(home: Path, port: int) -> dict[str, str]:
    environment = {
        key: value
        for key, value in os.environ.items()
        if key.lower() in _ENV_ALLOWLIST
    }
    environment.update(
        {
            "HOME": str(home),
            "USERPROFILE": str(home),
            "HOMEDRIVE": home.drive or "C:",
            "HOMEPATH": str(home)[len(home.drive):] or "\\",
            "APPDATA": str(home / "appdata"),
            "LOCALAPPDATA": str(home / "localappdata"),
            "XDG_CACHE_HOME": str(home / "xdg" / "cache"),
            "XDG_CONFIG_HOME": str(home / "xdg" / "config"),
            "XDG_DATA_HOME": str(home / "xdg" / "data"),
            "XDG_STATE_HOME": str(home / "xdg" / "state"),
            "LLAMA_ARG_HOST": "127.0.0.1",
            "LLAMA_ARG_PORT": str(port),
        }
    )
    for folder in ("appdata", "localappdata", "xdg/cache", "xdg/config", "xdg/data", "xdg/state"):
        (home / folder).mkdir(parents=True, exist_ok=True)
    return environment


def reserve_port(preferred: int, model: ModelSpec | None = None) -> int:
    for candidate in (preferred, 0):
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
            probe.bind(("127.0.0.1", candidate))
            return int(probe.getsockname()[1])
    raise failed("port", "could not reserve a loopback port", model=model)


def state_path(home: Path) -> Path:
    return home / "state.json"


def load_state(home: Path) -> dict[str, Any]:
    path = state_path(home)
    if not path.exists():
        raise blocked("state", f"no provision state in {home}; run provision first", home=str(home))
    try:
        state = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise failed("state", f"unreadable provision state: {exc}", home=str(home)) from exc
    if state.get("schema") != SCHEMA:
        raise failed("state", "unexpected provision state schema", home=str(home))
    return state


def save_state(home: Path, state: dict[str, Any]) -> None:
    state_path(home).write_text(
        json.dumps(state, sort_keys=True, separators=(",", ":")) + "\n", encoding="utf-8"
    )


def spec_from_state(state: dict[str, Any]) -> ModelSpec:
    """Resolve the pinned model recorded at provision time."""
    key = state.get("model_key", DEFAULT_MODEL_KEY)
    if key not in MODELS:
        raise failed("state", f"unrecognised pinned model in state: {key}", home=str(state.get("home", "")))
    return MODELS[key]


def state_model(args: argparse.Namespace, state: dict[str, Any], phase: str) -> ModelSpec:
    """Use the state model; an explicit --model may only confirm it."""
    model = spec_from_state(state)
    requested = getattr(args, "model", None)
    if requested and requested != model.key:
        raise blocked(
            phase,
            f"--model {requested} does not match provisioned model {model.key}",
            home=str(args.home),
            model=model,
        )
    return model


def log_tail(home: Path, limit: int = 2000) -> str:
    path = home / "server.log"
    if not path.exists():
        return ""
    return path.read_text(encoding="utf-8", errors="replace")[-limit:]


def start_server(home: Path, state: dict[str, Any], timeout: float, model: ModelSpec) -> None:
    exe = Path(state["exe"])
    model_path = Path(state["model_path"])
    port = int(state["port"])
    if not exe.is_file() or not model_path.is_file():
        raise failed("server", "provisioned runtime or model file is missing", home=str(home), model=model)
    argv = [
        str(exe),
        "--model", str(model_path),
        "--host", "127.0.0.1",
        "--port", str(port),
        "--alias", model.model_id,
        "--ctx-size", str(state["num_ctx"]),
        "--parallel", str(NUM_PARALLEL),
        "--threads", str(state["threads"]),
        "--jinja",
        "--metrics",
        "--no-webui",
        "--reasoning", "off",
        "--chat-template-kwargs", '{"enable_thinking": false}',
    ]
    log = (home / "server.log").open("ab")
    try:
        process = subprocess.Popen(
            argv,
            cwd=str(home),
            env=child_environment(home, port),
            stdin=subprocess.DEVNULL,
            stdout=log,
            stderr=subprocess.STDOUT,
            creationflags=CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP,
        )
    finally:
        log.close()
    state.update({"pid": process.pid, "argv": argv, "started_at": time.time()})
    save_state(home, state)

    deadline = time.monotonic() + timeout
    base_url = f"http://127.0.0.1:{port}"
    while time.monotonic() < deadline:
        if process.poll() is not None:
            raise failed(
                "server",
                f"llama-server exited {process.returncode}: {log_tail(home)}",
                home=str(home),
                port=port,
                model=model,
            )
        try:
            listed = http_json(f"{base_url}/v1/models", timeout=5)
            ids = [item.get("id") for item in listed.get("data", [])]
            if model.model_id in ids:
                return
        except (urllib.error.URLError, ValueError, OSError):
            pass
        time.sleep(0.25)
    raise failed(
        "server",
        f"llama-server was not ready within {timeout:.0f}s: {log_tail(home)}",
        home=str(home),
        port=port,
        model=model,
    )


def process_matches(pid: int, exe: str, home: str) -> bool:
    """Verify PID identity before signalling, so a recycled PID is never killed."""
    if not sys.platform.startswith("win"):
        return False
    command = (
        "(Get-CimInstance Win32_Process -Filter "
        f"'ProcessId = {pid}').CommandLine"
    )
    try:
        result = subprocess.run(
            ["powershell", "-NoProfile", "-Command", command],
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            timeout=15,
            creationflags=CREATE_NO_WINDOW,
            check=False,
        )
    except (OSError, subprocess.TimeoutExpired):
        return False
    line = (result.stdout or "").strip()
    return bool(line) and exe in line and home in line


def stop_server(home: Path, state: dict[str, Any]) -> dict[str, Any]:
    pid = state.get("pid")
    result = {"pid": pid, "stopped": False, "reason": "no running process recorded"}
    if not pid:
        return result
    exe = str(state.get("exe", ""))
    if not process_matches(int(pid), exe, str(home)):
        result["reason"] = "PID command line did not match this QA home; not signalling"
        return result
    command = ["taskkill", "/PID", str(pid), "/T", "/F"]
    try:
        killed = subprocess.run(
            command,
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            timeout=20,
            creationflags=CREATE_NO_WINDOW,
            check=False,
        )
        result["stopped"] = killed.returncode == 0
        result["exit_code"] = killed.returncode
        result["reason"] = (killed.stdout or killed.stderr or "").strip()[:400]
    except (OSError, subprocess.TimeoutExpired) as exc:
        result["reason"] = f"taskkill failed: {exc}"
    return result


def fresh_home(home: Path, model: ModelSpec | None = None) -> None:
    if not home.is_absolute():
        raise blocked("home", "--home must be an absolute path", home=str(home), model=model)
    if home == Path.home():
        raise blocked("home", "refusing to use the user profile as QA home", home=str(home), model=model)
    if home.exists():
        unexpected = sorted(p.name for p in home.iterdir() if p.name not in OWNED_HOME_NAMES)
        if unexpected:
            raise blocked(
                "home",
                f"refusing a non-fresh QA home with entries: {', '.join(unexpected[:5])}",
                home=str(home),
                model=model,
            )
    home.mkdir(parents=True, exist_ok=True)


def cmd_plan(args: argparse.Namespace) -> int:
    model = MODELS[args.model or DEFAULT_MODEL_KEY]
    emit(
        make_receipt(
            "plan",
            "ok",
            "pinned contract; no network, process or file mutation",
            model=model,
            provider_config_relpath=".omp/agent/models.yml",
            default_port=DEFAULT_PORT,
            fixed_model_id=model.model_id,
            fixed_provider_id=PROVIDER_ID,
            model_qualified=model.qualified,
            context_window=DEFAULT_NUM_CTX,
            parallel_slots=NUM_PARALLEL,
            runtime={"tag": RELEASE_TAG, "asset": RUNTIME_ASSET, "url": RUNTIME_URL,
                     "sha256": RUNTIME_SHA256, "size": RUNTIME_SIZE},
            models_yaml=render_models_yaml(DEFAULT_PORT, DEFAULT_NUM_CTX, model),
        ),
        None,
    )
    return EXIT_OK


def cmd_provision(args: argparse.Namespace) -> int:
    model = MODELS[args.model or DEFAULT_MODEL_KEY]
    if not sys.platform.startswith("win"):
        raise blocked("provision", "Windows x64 host required", home=str(args.home), model=model)
    fresh_home(args.home, model)
    verified = verify_remote_pins(model) if not args.no_remote_pin_check else {}
    runtime_zip = args.home / "runtime.zip"
    downloaded_runtime = download_verified(
        RUNTIME_URL, runtime_zip, RUNTIME_SHA256, RUNTIME_SIZE,
        args.download_timeout, "llama.cpp runtime", model,
    )
    exe = unpack_runtime(runtime_zip, args.home / "bin", model)
    model_path = args.home / "models" / model.file
    downloaded_model = download_verified(
        model.url, model_path, model.sha256, model.size,
        args.download_timeout, "Qwen3 GGUF", model,
    )
    port = reserve_port(args.port, model)
    config = args.home / ".omp" / "agent" / "models.yml"
    config.parent.mkdir(parents=True, exist_ok=True)
    config.write_text(render_models_yaml(port, args.num_ctx, model), encoding="utf-8")
    state = {
        "schema": SCHEMA,
        "home": str(args.home),
        "model_key": model.key,
        "model_id": model.model_id,
        "model_qualified": model.qualified,
        "model": {
            "repo": model.repo,
            "revision": model.revision,
            "file": model.file,
            "url": model.url,
            "sha256": model.sha256,
            "size": model.size,
        },
        "port": port,
        "num_ctx": args.num_ctx,
        "threads": args.threads,
        "exe": str(exe),
        "model_path": str(model_path),
        "config": str(config),
    }
    save_state(args.home, state)
    try:
        start_server(args.home, state, args.server_timeout, model)
    except QAError:
        stop_server(args.home, load_state(args.home))
        raise
    emit(
        make_receipt(
            "provision",
            "ok",
            "pinned runtime and model verified; isolated provider written; private server ready",
            model=model,
            home=str(args.home),
            port=port,
            base_url=f"http://127.0.0.1:{port}/v1",
            omp_config=str(config),
            server_pid=state["pid"],
            server_argv=state["argv"],
            runtime_bytes=downloaded_runtime,
            model_bytes=downloaded_model,
            remote_pin_check=verified or {"status": "skipped"},
        ),
        args.status_out,
    )
    return EXIT_OK


def cmd_preflight(args: argparse.Namespace) -> int:
    state = load_state(args.home)
    model = state_model(args, state, "preflight")
    if not state.get("pid"):
        start_server(args.home, state, args.server_timeout, model)
    port = int(state["port"])
    payload = {
        "model": model.model_id,
        "messages": [{"role": "user", "content": f"Reply with exactly {FIRST_TEXT_MARKER}."}],
        "temperature": 0,
        "max_tokens": 64,
        "stream": False,
    }
    request = urllib.request.Request(
        f"http://127.0.0.1:{port}/v1/chat/completions",
        data=json.dumps(payload).encode("utf-8"),
        headers={"Content-Type": "application/json", "User-Agent": USER_AGENT},
        method="POST",
    )
    started = time.monotonic()
    try:
        with urllib.request.urlopen(request, timeout=args.reply_timeout) as response:
            http_status = response.status
            reply = json.loads(response.read().decode("utf-8"))
    except (urllib.error.URLError, TimeoutError, ValueError, OSError) as exc:
        raise failed(
            "preflight",
            f"first text request failed: {exc}; server log tail: {log_tail(args.home)}",
            home=str(args.home),
            port=port,
            model=model,
        ) from exc
    choices = reply.get("choices") if isinstance(reply, dict) else None
    content = None
    if isinstance(choices, list) and choices and isinstance(choices[0], dict):
        message = choices[0].get("message")
        if isinstance(message, dict):
            content = message.get("content")
    if not isinstance(content, str) or not content.strip():
        raise failed(
            "preflight",
            "no non-empty first text reply; tool capability is not claimed or tested",
            home=str(args.home),
            port=port,
            http_status=http_status,
            model=model,
        )
    emit(
        make_receipt(
            "preflight",
            "ok",
            "non-empty first text reply from the private loopback model; no tool capability claim",
            model=model,
            home=str(args.home),
            port=port,
            base_url=f"http://127.0.0.1:{port}/v1",
            http_status=http_status,
            reply_chars=len(content),
            marker_echoed=FIRST_TEXT_MARKER in content,
            elapsed_ms=int((time.monotonic() - started) * 1000),
            server_pid=state.get("pid"),
        ),
        args.status_out,
    )
    return EXIT_OK


def cmd_status(args: argparse.Namespace) -> int:
    state = load_state(args.home)
    model = state_model(args, state, "status")
    pid = state.get("pid")
    alive = False
    if pid:
        try:
            alive = process_matches(int(pid), str(state["exe"]), str(args.home))
        except (KeyError, TypeError, ValueError):
            alive = False
    emit(
        make_receipt(
            "status",
            "ok",
            "read-only provision state",
            model=model,
            home=str(args.home),
            port=state.get("port"),
            base_url=f"http://127.0.0.1:{state.get('port')}/v1",
            omp_config=state.get("config"),
            server_pid=pid,
            server_process_matches=alive,
        ),
        args.status_out,
    )
    return EXIT_OK


def cmd_teardown(args: argparse.Namespace) -> int:
    state = load_state(args.home)
    model = state_model(args, state, "teardown")
    stop = stop_server(args.home, state)
    clean = stop["stopped"] or "no running process recorded" in stop["reason"] or "not signalling" in stop["reason"]
    state["pid"] = None
    state["argv"] = []
    save_state(args.home, state)
    emit(
        make_receipt(
            "teardown",
            "ok" if clean else "blocked",
            "private QA server cleanup attempted; no user process signalled",
            model=model,
            home=str(args.home),
            port=state.get("port"),
            stop=stop,
            artifacts_kept=True,
        ),
        args.status_out,
    )
    return EXIT_OK if clean else EXIT_BLOCKED


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    subs = parser.add_subparsers(dest="command", required=True)

    def model_flag(sub: argparse.ArgumentParser) -> None:
        sub.add_argument(
            "--model", choices=tuple(MODELS), default=None,
            help="pinned model: qwen3-1.7b (default) or qwen3-0.6b",
        )

    def common(sub: argparse.ArgumentParser) -> None:
        sub.add_argument("--home", required=True, type=Path, help="absolute fresh temporary QA HOME")
        sub.add_argument("--status-out", help="absolute path for a JSON receipt")
        model_flag(sub)

    plan = subs.add_parser("plan", help="print the pinned contract without any mutation")
    model_flag(plan)
    plan.set_defaults(func=cmd_plan)

    provision = subs.add_parser("provision", help="verify, unpack, configure and start a private server")
    common(provision)
    provision.add_argument("--port", type=int, default=DEFAULT_PORT)
    provision.add_argument("--num-ctx", type=int, default=DEFAULT_NUM_CTX)
    provision.add_argument("--threads", type=int, default=DEFAULT_THREADS)
    provision.add_argument("--download-timeout", type=float, default=900.0)
    provision.add_argument("--server-timeout", type=float, default=180.0)
    provision.add_argument("--no-remote-pin-check", action="store_true")
    provision.set_defaults(func=cmd_provision)

    preflight = subs.add_parser("preflight", help="bounded first text reply only")
    common(preflight)
    preflight.add_argument("--server-timeout", type=float, default=180.0)
    preflight.add_argument("--reply-timeout", type=float, default=180.0)
    preflight.set_defaults(func=cmd_preflight)

    status = subs.add_parser("status", help="read-only provision state")
    common(status)
    status.set_defaults(func=cmd_status)

    teardown = subs.add_parser("teardown", help="stop only the recorded private server")
    common(teardown)
    teardown.set_defaults(func=cmd_teardown)
    return parser


def main() -> int:
    args = build_parser().parse_args()
    try:
        return args.func(args)
    except QAError as exc:
        emit(exc.payload, getattr(args, "status_out", None))
        return exc.code
    except Exception as exc:  # pragma: no cover - defensive contract boundary
        emit(
            make_receipt("main", "fail", f"unexpected helper error: {exc}"),
            getattr(args, "status_out", None),
        )
        return EXIT_FAIL


if __name__ == "__main__":
    sys.exit(main())
