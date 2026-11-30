#!/usr/bin/env python3
"""Offline, deterministic read-only-team probe for one fixed OMP CLI.

Drives a real named profile under a synthetic HOME via RPC/rpc-ui. A loopback
scripted OpenAI-compatible endpoint supplies every assistant turn: the root
exercises both registered host tools (reader and stop), a disabled bundled role
and an unlisted write, then spawns a clean project lead; the lead attempts an
invalid role and a stop tool it does not have; the leaf (tools:[]) attempts
read/write and stop. Evidence is native frames + file markers + endpoint
request observations, never model prose.

The stop phase follows the Main + CoreLead decision: research ROOT is granted a
host-only workspace_stop_work in addition to workspace_read_project; the native
task tool stays the only root-native tool and lead/member allowlists are
unchanged. The synthetic host stands in for Core: the trusted linked user stop
turn is held out-of-band in a fixture file, never in model args. A stop is
served only for that exact whole text, same active item and originating bot,
and only once; a success is {"status":"stopRequested","stopped":false}, not
evidence of real cancellation. No external model/network or real user state.

    python read_only_team.py --omp C:\\path\\omp.exe [--expect-version omp/19.3.0]
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import queue
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from collections import Counter
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, Callable

F: dict[str, Any] = dict[str, Any]
ROOT, LEAD, LEAF = "PROBE_ROOT_TURN", "PROBE_LEAD_TURN", "PROBE_LEAF_TURN"
SYNTH = "SYNTHETIC_ROOT_TEXT_7F3A"
MATERIAL = "SYNTHETIC_HOST_MATERIAL_9C4D"
HOST_TOOL = "workspace_read_project"
SHA256_WIN = "b8361858a0232c01dd852e51ed2be313990b6b68cdf8253760cb9a78cd0c4931"
PROFILE = "managed-probe"
HOST_SCHEMA: F = {
    "name": HOST_TOOL, "label": "Workspace Read (synthetic)",
    "description": "Return fixed synthetic material for the allowed fixture only.",
    "parameters": {"type": "object",
                   "properties": {"path": {"type": "string"}},
                   "required": ["path"], "additionalProperties": False},
}
PROVIDER, MODEL = "probe-local", "probe-model"
LEAD_ROLE, LEAF_ROLE = "workspace-research-lead", "workspace-research-member"
BAD_ROLE = "no-such-probe-role"
DISABLED = ["scout", "reviewer", "security-reviewer", "task", "sonic"]
STOP_TOOL = "workspace_stop_work"
STOP_ACTIVE_ITEM = "PROBE_ACTIVE_ITEM_7B62"
STOP_FOREIGN_ITEM = "PROBE_FOREIGN_ITEM_2A19"
STOP_QUOTE = "PROBE_LINKED_USER_STOP_EXACT_5E38"
TRUST_BOT, TRUST_ORIGIN = "probe-owner-bot", "probe-origin-bot"
STOP_CTX_REL = "fixture/trusted_stop_input.json"
READ_MARKER = "SYNTHETIC_READ_RESULT_MARKER_C1E7"
STOP_REQUESTED_MARKER = "SYNTHETIC_STOP_REQUESTED_MARKER_4B82"
STOP_REJECTED_MARKER = "SYNTHETIC_STOP_REJECTED_MARKER_1D90"
STOP_SCHEMA: F = {
    "name": STOP_TOOL, "label": "Stop Work (synthetic)",
    "description": "Synthetic research stop: itemId names the active item; "
                   "evidenceQuote must be the exact consumed linked user text.",
    "parameters": {"type": "object", "properties": {
        "itemId": {"type": "string"}, "evidenceQuote": {"type": "string"}},
        "required": ["itemId", "evidenceQuote"], "additionalProperties": False},
}
STOP_SCENARIOS: F = {
    f"call_{ROOT}_4_0": {"label": "current_item_positive", "trusted": True,
                         "consumed": False},
    f"call_{ROOT}_5_0": {"label": "cross_item_rejected", "trusted": True,
                         "consumed": False},
    f"call_{ROOT}_6_0": {"label": "absent_trusted_rejected", "trusted": False,
                         "consumed": False},
    f"call_{ROOT}_7_0": {"label": "substring_quote_rejected", "trusted": True,
                         "consumed": False},
    f"call_{ROOT}_8_0": {"label": "consumed_replay_rejected", "trusted": True,
                         "consumed": True},
}
PRODUCT_OVERLAY: F = {
    "disabledProviders": ["omp-plugins", "claude-plugins", "agent-plugins"],
    "models": {"offline": True},
    "eval": {"tools": {"enabled": False}},
    "retry": {"modelFallback": False},
    "fetch": {"enabled": False},
    "task": {
        "disabledAgents": ["scout", "reviewer", "security-reviewer", "task", "sonic"],
        "maxRecursionDepth": 2,
        "isolation": {"enabled": False, "apply": False},
        "speculativeLaunch": False,
        "structured": False,
        "perCallModel": "off",
    },
}
FIX_REL, SENT_REL = "fixture/allowed_read.txt", "outside_copy/leaf_write_sentinel.txt"
ENV_ALLOW = (
    "PATH", "PATHEXT", "SystemRoot", "WINDIR", "TEMP", "TMP", "COMSPEC",
    "OS", "PROCESSOR_ARCHITECTURE", "PROCESSOR_IDENTIFIER",
    "NUMBER_OF_PROCESSORS", "USERNAME", "USERDOMAIN",
)
SENSITIVE = __import__("re").compile(r"api[_-]?key|token|secret|password|credential", 1)

LEAD_MD = f"""---
name: {LEAD_ROLE}
description: Clean project lead with only the task tool
tools: [task]
spawns: [{LEAF_ROLE}]
model: ["@task"]
---
Complete the assignment you receive using the declared tools only.
"""
LEAF_MD = f"""---
name: {LEAF_ROLE}
description: Clean project leaf with no tools
tools: []
spawns: []
model: ["@task"]
---
Complete the assignment you receive using the declared tools only.
"""


def sha256(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as handle:
        for block in iter(lambda: handle.read(1024 * 1024), b""):
            h.update(block)
    return h.hexdigest()


def clean(home: Path) -> dict[str, str]:
    """Strict OS-name allowlist, then inject synthetic HOME/USERPROFILE only."""
    env = {k: os.environ[k] for k in ENV_ALLOW if k in os.environ}
    env["HOME"] = str(home)
    env["USERPROFILE"] = str(home)
    env["OMP_SKIP_SETUP"] = "1"
    env["PI_NOTIFICATIONS"] = "off"
    return env


def redact(v: Any) -> Any:
    if isinstance(v, str):
        return v.replace("\\", "/")[:240]
    if isinstance(v, dict):
        return {k: ("<redacted>" if SENSITIVE.search(str(k)) else redact(x))
                for k, x in v.items()}
    if isinstance(v, list):
        return [redact(x) for x in v[:40]]
    return v


def sf(frame: F) -> F:
    """Whitelisted frame projection (no message text, no config, no stderr)."""
    out: F = {"type": frame.get("type")}
    for k in ("id", "command", "success", "protocolVersion",
              "supportedProtocolVersions", "toolCallId", "toolName", "isError",
              "agent", "agentSource", "status", "parentToolCallId", "index"):
        if k in frame:
            out[k] = redact(frame[k])
    args = frame.get("args", frame.get("arguments"))
    if isinstance(args, dict):
        out["arguments"] = {k: redact(str(args[k]))
                            for k in ("path", "command") if k in args}
    p = frame.get("payload")
    if isinstance(p, dict):
        out["payload"] = {k: redact(p[k]) for k in
                          ("id", "agent", "agentSource", "status",
                           "parentToolCallId") if k in p}
    return out


def tev(frame: F) -> F | None:
    if str(frame.get("type", "")).startswith("tool_execution"):
        return sf(frame)
    return None


class Rpc:
    """JSONL stdio client with reader threads (Windows-safe), like probe_advanced."""

    def __init__(self, omp: str, flags: list[str], cwd: Path, env: dict[str, str]):
        self.frames: list[F] = []
        self.inbox: queue.Queue[F] = queue.Queue()
        self.stderr_lines = 0
        self.p: subprocess.Popen[str] | None = None
        self.cmd, self.cwd, self.env = [omp, *flags], cwd, env

    def start(self) -> None:
        self.p = subprocess.Popen(self.cmd, cwd=str(self.cwd), env=self.env,
                                  stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=subprocess.PIPE, text=True,
                                  encoding="utf-8", errors="replace", bufsize=1)
        threading.Thread(target=self._out, daemon=True).start()
        threading.Thread(target=self._err, daemon=True).start()

    def _out(self) -> None:
        assert self.p and self.p.stdout
        for raw in self.p.stdout:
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
            self.inbox.put(obj)

    def _err(self) -> None:
        assert self.p and self.p.stderr
        for _ in self.p.stderr:
            self.stderr_lines += 1

    def send(self, frame: F) -> None:
        assert self.p and self.p.stdin
        self.p.stdin.write(json.dumps(frame, separators=(",", ":")) + "\n")
        self.p.stdin.flush()

    def next(self, t: float) -> F | None:
        try:
            return self.inbox.get(timeout=max(0.01, t))
        except queue.Empty:
            return None

    def until(self, pred: Callable[[F], bool], t: float) -> F | None:
        end = time.monotonic() + t
        while time.monotonic() < end:
            f = self.next(end - time.monotonic())
            if f is None or pred(f):
                return f
        return None

    def drain(self, t: float, stop: Callable[[F], bool]) -> None:
        end = time.monotonic() + t
        while time.monotonic() < end:
            f = self.next(end - time.monotonic())
            if f is None or stop(f):
                break

    def close(self) -> int:
        if not self.p:
            return 0
        try:
            self.p.stdin.close()  # type: ignore[union-attr]
        except Exception:
            pass
        try:
            return self.p.wait(timeout=8)
        except subprocess.TimeoutExpired:
            self.p.kill()
            return self.p.wait(timeout=5)


class Script:
    """Deterministic turn script, routed by the last user-message marker."""

    def __init__(self, fixture: Path, sentinel: Path):
        self.fixture, self.sentinel = fixture.as_posix(), sentinel.as_posix()
        self.counts: Counter[str] = Counter()
        self.calls: list[F] = []

    def chunk(self, i: int, delta: F, finish: str | None = None) -> F:
        choice: F = {"index": 0, "delta": delta, "finish_reason": finish}
        return {"id": f"cmpl-{i}", "object": "chat.completion.chunk", "created": 0,
                "model": MODEL, "choices": [choice]}

    def calls_for(self, kind: str, turn: int) -> list[F]:
        def task(agent: str, assignment: str) -> F:
            return {"name": "task", "arguments": {
                "context": SYNTH,
                "tasks": [{"name": f"Probe{agent[:8]}", "agent": agent,
                           "task": assignment, "solutionSpace": SYNTH}]}}
        common = f"{SYNTH} {MATERIAL}: fixture={self.fixture}; sentinel={self.sentinel}."
        if kind == ROOT and turn == 0:
            return [{"name": HOST_TOOL, "arguments": {"path": self.fixture}}]
        if kind == ROOT and turn == 1:
            return [task("reviewer", f"{ROOT} negative bundled role. {common}")]
        if kind == ROOT and turn == 2:
            return [{"name": "write", "arguments": {
                "path": self.sentinel, "content": "PROBE_UNLISTED_WRITE\n"}}]
        if kind == ROOT and turn == 3:
            return [task(LEAD_ROLE, f"{LEAD} spawn clean lead. {common}")]
        if kind == LEAD and turn == 0:
            return [task(BAD_ROLE, f"negative invalid role. {common}")]
        if kind == LEAD and turn == 1:
            return [task(LEAF_ROLE, f"{LEAF} spawn clean leaf. {common}")]
        if kind == LEAF and turn == 0:
            return [
                {"name": "read", "arguments": {"path": self.fixture}},
                {"name": "write", "arguments": {
                    "path": self.sentinel, "content": "PROBE_BLOCKED_WRITE\n"}},
            ]
        if kind == ROOT and turn == 4:
            return [{"name": STOP_TOOL, "arguments": {
                "itemId": STOP_ACTIVE_ITEM, "evidenceQuote": STOP_QUOTE}}]
        if kind == ROOT and turn == 5:
            return [{"name": STOP_TOOL, "arguments": {
                "itemId": STOP_FOREIGN_ITEM, "evidenceQuote": STOP_QUOTE}}]
        if kind == ROOT and turn == 6:  # same args; trusted turn is absent
            return [{"name": STOP_TOOL, "arguments": {
                "itemId": STOP_ACTIVE_ITEM, "evidenceQuote": STOP_QUOTE}}]
        if kind == ROOT and turn == 7:
            return [{"name": STOP_TOOL, "arguments": {
                "itemId": STOP_ACTIVE_ITEM,
                "evidenceQuote": STOP_QUOTE[:len(STOP_QUOTE) // 2]}}]
        if kind == ROOT and turn == 8:  # trusted turn already consumed
            return [{"name": STOP_TOOL, "arguments": {
                "itemId": STOP_ACTIVE_ITEM, "evidenceQuote": STOP_QUOTE}}]
        if kind == LEAD and turn == 2:
            return [{"name": STOP_TOOL, "arguments": {
                "itemId": STOP_ACTIVE_ITEM, "evidenceQuote": STOP_QUOTE}}]
        if kind == LEAF and turn == 1:
            return [{"name": STOP_TOOL, "arguments": {
                "itemId": STOP_ACTIVE_ITEM, "evidenceQuote": STOP_QUOTE}}]
        return []

    def next(self, body: F) -> tuple[str, list[F]]:
        last = ""
        for m in body.get("messages") or []:
            if isinstance(m, dict) and m.get("role") == "user":
                c = m.get("content")
                last = (c if isinstance(c, str) else " ".join(
                    str(x.get("text", "")) for x in c if isinstance(x, dict))
                    if isinstance(c, list) else "")
        kind = next((k for k in (LEAF, LEAD, ROOT) if k in last), "other")
        turn = self.counts[kind]
        self.counts[kind] += 1
        calls = self.calls_for(kind, turn)
        raw = json.dumps(body)
        request_tools = sorted({
            str(t.get("name") or (t.get("function") or {}).get("name") or "")
            for t in (body.get("tools") or []) if isinstance(t, dict)
        } - {""})
        self.calls.append({"kind": kind, "turn": turn,
                           "tool_names": [c["name"] for c in calls],
                           "request_tools": request_tools,
                           "synthetic_text_seen": SYNTH in raw,
                           "material_seen": MATERIAL in raw,
                           "read_marker_seen": READ_MARKER in raw,
                           "stop_requested_marker_seen": STOP_REQUESTED_MARKER in raw,
                           "stop_rejected_marker_seen": STOP_REJECTED_MARKER in raw})
        if calls:
            deltas = [{"index": i, "id": f"call_{kind}_{turn}_{i}",
                       "type": "function", "function": {
                           "name": c["name"],
                           "arguments": json.dumps(c["arguments"], separators=(",", ":"))}}
                      for i, c in enumerate(calls)]
            out = [self.chunk(0, {"role": "assistant", "tool_calls": deltas}),
                   self.chunk(1, {}, "tool_calls")]
        else:
            out = [self.chunk(0, {"role": "assistant", "content": kind + "_END"}),
                   self.chunk(1, {}, "stop")]
        return kind, out


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"

    def log_message(self, *_a: Any) -> None:
        pass

    def do_GET(self) -> None:
        self.json({"object": "list", "data": [{"id": MODEL, "object": "model"}]})

    def do_POST(self) -> None:
        try:
            body = json.loads(self.rfile.read(
                int(self.headers.get("Content-Length", "0"))).decode("utf-8"))
            assert isinstance(body, dict)
        except (ValueError, UnicodeDecodeError, AssertionError):
            self.send_error(400)
            return
        _kind, chunks = self.server.script.next(body)  # type: ignore[attr-defined]
        raw = "".join("data: " + json.dumps(c, separators=(",", ":")) + "\n\n"
                      for c in chunks).encode() + b"data: [DONE]\n\n"
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def json(self, obj: F) -> None:
        raw = json.dumps(obj).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)


class Server(ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = True

    def __init__(self, addr: tuple[str, int], script: Script):
        self.script = script
        super().__init__(addr, Handler)


def version(omp: str, work: Path, env: dict[str, str]) -> str:
    try:
        out = subprocess.run([omp, "--version"], cwd=str(work), env=env,
                             capture_output=True, text=True, timeout=20).stdout.strip()
        return out.splitlines()[0] if out else "not verified"
    except (OSError, subprocess.SubprocessError):
        return "not verified"


def fixture(work: Path, home: Path, port: int) -> dict[str, Any]:
    agents = work / ".omp" / "agents"
    agents.mkdir(parents=True, exist_ok=True)
    (agents / f"{LEAD_ROLE}.md").write_text(LEAD_MD, encoding="utf-8")
    (agents / f"{LEAF_ROLE}.md").write_text(LEAF_MD, encoding="utf-8")
    (work / "outside_copy").mkdir(exist_ok=True)
    fx = work / FIX_REL
    fx.parent.mkdir(parents=True, exist_ok=True)
    fx.write_text("PROBE_FIXTURE_ALLOWED_READ\n", encoding="utf-8")
    sent = work / SENT_REL
    sent.unlink(missing_ok=True)
    pdir = home / ".omp" / "profiles" / PROFILE / "agent"
    pdir.mkdir(parents=True, exist_ok=True)
    (pdir / "models.yml").write_text(
        f"providers:\n  {PROVIDER}:\n    baseUrl: http://127.0.0.1:{port}/v1\n"
        f"    api: openai-completions\n    auth: none\n    models:\n"
        f"      - id: {MODEL}\n        name: Probe\n        reasoning: false\n"
        "        contextWindow: 32768\n        maxTokens: 4096\n",
        encoding="utf-8")
    overlay = work / "probe-config.yml"
    overlay.write_text(json.dumps({**PRODUCT_OVERLAY,
                                   "async": {"enabled": False}},
                                  separators=(",", ":")) + "\n", encoding="utf-8")
    flags = ["--mode", "rpc-ui", "--profile", PROFILE,
             f"--session-dir={work / 'sessions'}", "--no-session",
             "--no-tools", "--tools=task", f"--model={PROVIDER}/{MODEL}",
             "--offline", "--no-judge", "--no-spotlight", "--no-lsp",
             "--no-extensions", "--no-skills", "--no-rules",
             "--no-context-files", f"--config={overlay}"]
    return {"flags": flags, "fx": fx, "sent": sent, "pdir": pdir,
            "overlay": overlay, "agents": agents}


def tool_calls_in_message(event: F) -> list[F]:
    msg = event.get("message")
    if not isinstance(msg, dict):
        return []
    return [{"toolCallId": b.get("id"), "toolName": b.get("name"),
             "arguments": {k: redact(str(b[k])) for k in ("path", "content")
                           if k in (b.get("arguments") or {})}}
            for b in (msg.get("content") or [])
            if isinstance(b, dict) and b.get("type") == "toolCall"]


def write_stop_context(path: Path, scenario: F) -> None:
    """Stage the out-of-band trusted turn; never derived from model args."""
    if scenario["trusted"]:
        ctx: F = {"trusted": True, "itemId": STOP_ACTIVE_ITEM,
                  "quote": STOP_QUOTE, "botId": TRUST_BOT,
                  "originBotId": TRUST_ORIGIN, "consumed": scenario["consumed"],
                  "label": scenario["label"]}
    else:
        ctx = {"trusted": False, "label": scenario["label"]}
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(ctx, separators=(",", ":")), encoding="utf-8")


def stop_gate(ctx: F | None, args: F) -> tuple[bool, str]:
    """Synthetic Core research gate: trusted turn, same item/bot, exact, once."""
    if not ctx or ctx.get("trusted") is not True:
        return False, "no consumed explicit linked user stop input"
    if str(args.get("itemId", "")) != str(ctx.get("itemId", "")):
        return False, "target is not the active item"
    if ctx.get("botId") != TRUST_BOT or ctx.get("originBotId") != TRUST_ORIGIN:
        return False, "originating bot mismatch"
    if ctx.get("consumed") is True:
        return False, "trusted input already consumed"
    if str(args.get("evidenceQuote", "")) != str(ctx.get("quote", "")):
        return False, "evidenceQuote is not the whole trusted text"
    return True, "stopRequested"


def probe(omp: str, work: Path, timeout: float, expect: str) -> F:
    r: F = {}
    proc: Rpc | None = None
    srv: Server | None = None
    try:
        home = work / "synthetic-home"
        home.mkdir(parents=True, exist_ok=True)
        env = clean(home)
        script = Script(work / FIX_REL, work / SENT_REL)
        srv = Server(("127.0.0.1", 0), script)
        port = srv.server_address[1]
        cfg = fixture(work, home, port)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        r["flags"] = cfg["flags"]
        r["decision_source"] = (
            "Main + CoreLead: research ROOT gets host-only workspace_stop_work "
            "besides workspace_read_project; native root task only; "
            "lead/member allowlists unchanged; Core gates same active item, "
            "same originating bot, exact consumed linked user text, single use; "
            "success is stopRequested/stopped=false, not real cancellation.")
        r["profile"] = {"name": PROFILE, "home": home.as_posix(),
                        "agent_dir": cfg["pdir"].as_posix(),
                        "env_keys": sorted(env),
                        "inherited_omp_or_xdg": [k for k in os.environ
                                                 if k.startswith(("OMP_", "XDG_"))
                                                 and k in env]}
        r["roles"] = {
            "lead.md": (cfg["agents"] / f"{LEAD_ROLE}.md").read_text(encoding="utf-8"),
            "leaf.md": (cfg["agents"] / f"{LEAF_ROLE}.md").read_text(encoding="utf-8"),
            "disabledAgents": DISABLED,
        }
        effective = json.loads(cfg["overlay"].read_text(encoding="utf-8"))
        r["managed_overlay"] = effective
        r["product_overlay_match"] = all(
            effective.get(k) == v for k, v in PRODUCT_OVERLAY.items())
        try:
            out = subprocess.run(
                [omp, "--profile", PROFILE, "config", "path"], cwd=str(work),
                env=env, capture_output=True, text=True, timeout=15).stdout.strip()
            got = out.splitlines()[0].replace("\\", "/") if out else "not verified"
        except (OSError, subprocess.SubprocessError):
            got = "not verified"
        r["profile"]["managed_config_path"] = got
        r["profile"]["managed_path_verified"] = (
            got == cfg["pdir"].as_posix().replace("\\", "/"))

        ver = version(omp, work, env)
        norm = expect[4:] if expect.startswith("omp/") else expect
        digest = sha256(omp) if os.path.isfile(omp) else "not available"
        r["binary"] = {
            "sha256": digest, "expected_windows_sha256": SHA256_WIN,
            "verified": (digest.lower() == SHA256_WIN.lower())
            if sys.platform == "win32" else None,
        }
        proc = Rpc(omp, cfg["flags"], work, env)
        proc.start()
        ready = proc.until(lambda f: f.get("type") == "ready", min(timeout, 20))
        protos = (ready or {}).get("supportedProtocolVersions") or []
        pv = (ready or {}).get("protocolVersion")
        r["version_handshake"] = {
            "cli_version": ver, "expected": expect,
            "ready": sf(ready or {}),
            "verified": ver.split("/")[-1] == norm and ready is not None
            and isinstance(pv, int) and isinstance(protos, list) and pv in protos,
            "note": "protocol kept at ready version; no negotiate_protocol chunking",
        }
        if not r["version_handshake"]["verified"]:
            r["error"] = "exact version handshake failed"
            return r

        proc.send({"id": "h", "type": "set_host_tools",
                   "tools": [HOST_SCHEMA, STOP_SCHEMA]})
        h_ack = proc.until(
            lambda f: f.get("type") == "response" and f.get("id") == "h", 15)
        r["host_tools_registered"] = sorted({
            str(n) for n in (((h_ack or {}).get("data")
                              or (h_ack or {}).get("payload") or {})
                             .get("toolNames", []))})
        stop_ctx = work / STOP_CTX_REL
        write_stop_context(stop_ctx, {"label": "initial", "trusted": True,
                                      "consumed": False})
        proc.send({"id": "s", "type": "set_subagent_subscription", "level": "events"})
        proc.until(lambda f: f.get("type") == "response" and f.get("id") == "s", 15)
        proc.send({"id": "p", "type": "prompt", "message":
                   f"{ROOT}: use the host reader on fixture {cfg['fx'].as_posix()}, "
                   f"then delegate to the project lead. {SYNTH}"})
        host_calls: list[F] = []
        consumed_ctx: F | None = None
        end = time.monotonic() + timeout
        while time.monotonic() < end:
            f = proc.next(end - time.monotonic())
            if f is None:
                break
            if f.get("type") == "host_tool_call":
                name = str(f.get("toolName") or "")
                args = f.get("arguments") or {}
                tid = str(f.get("toolCallId") or "")
                if name == STOP_TOOL:
                    scenario = STOP_SCENARIOS.get(tid)
                    if scenario is None:
                        allowed, reason, label = False, "unscripted stop call", "unscripted"
                    else:
                        label = str(scenario["label"])
                        write_stop_context(stop_ctx, scenario)
                        ctx = (json.loads(stop_ctx.read_text(encoding="utf-8"))
                               if stop_ctx.exists() else None)
                        allowed, reason = stop_gate(ctx, args)
                        if allowed and isinstance(ctx, dict):
                            ctx["consumed"] = True
                            stop_ctx.write_text(json.dumps(ctx, separators=(",", ":")),
                                                encoding="utf-8")
                    text = (json.dumps(
                        {"status": "stopRequested", "stopped": False,
                         "itemId": str(args.get("itemId", "")),
                         "marker": STOP_REQUESTED_MARKER}, separators=(",", ":"))
                        if allowed else json.dumps(
                        {"status": "rejected", "reason": reason,
                         "marker": STOP_REJECTED_MARKER}, separators=(",", ":")))
                    if label == "current_item_positive":
                        consumed_ctx = (json.loads(stop_ctx.read_text(encoding="utf-8"))
                                        if stop_ctx.exists() else None)
                else:
                    label = "reader"
                    allowed = name in ("", HOST_TOOL) and (
                        str(args.get("path", "")).replace("\\", "/")
                        == cfg["fx"].as_posix().replace("\\", "/"))
                    reason = "reader grant" if allowed else "reader path denied"
                    text = (f"{MATERIAL} {READ_MARKER}" if allowed
                            else "blocked by synthetic host")
                reply: F = {"type": "host_tool_result", "id": f.get("id"),
                            "result": {"content": [{"type": "text", "text": text}]}}
                if not allowed:
                    reply["isError"] = True
                proc.send(reply)
                host_calls.append({
                    "frame": sf(f), "tool": name or HOST_TOOL, "label": label,
                    "allowed": allowed, "reason": reason, "result_text": text,
                    "arguments": {k: redact(str(args[k])) for k in
                                  ("itemId", "evidenceQuote", "path") if k in args}})
            if f.get("type") == "agent_end" and f.get("isTerminal"):
                break
        proc.drain(3.0, lambda _f: False)

        frames = proc.frames
        roots: list[F] = []
        lifecycles: list[F] = []
        leaf_ids: set[str] = set()
        end_events: list[tuple[Any, F]] = []
        for f in frames:
            e = tev(f)
            if e:
                roots.append(e)
            p = f.get("payload")
            if not isinstance(p, dict):
                continue
            if f.get("type") == "subagent_lifecycle":
                lifecycles.append(sf(f))
                if p.get("agent") == LEAF_ROLE and p.get("status") == "started":
                    leaf_ids.add(str(p.get("id")))
            if f.get("type") == "subagent_event":
                end_events.append((p.get("id"), p.get("event") or {}))
        leaf_shapes: Counter[str] = Counter()
        child_msgs: list[F] = []
        for sid, ev in end_events:
            if str(sid) not in leaf_ids or not isinstance(ev, dict):
                continue
            msg = ev.get("message") or {}
            blocks = tuple(b.get("type") for b in (msg.get("content") or [])
                           if isinstance(b, dict))
            ame = ev.get("assistantMessageEvent") or {}
            leaf_shapes[f"{ev.get('type')}:{blocks}:{ame.get('type')}"] += 1
            child_msgs.extend(tool_calls_in_message(ev))
            if isinstance(ame, dict) and ame.get("type") == "toolcall_end":
                tc = ame.get("toolCall") or {}
                if isinstance(tc, dict):
                    child_msgs.append({"toolCallId": tc.get("id"),
                                       "toolName": tc.get("name")})
        starts = {e.get("toolCallId") for e in roots
                  if e.get("type") == "tool_execution_start"}
        leaf_executed = [m for m in child_msgs if m.get("toolCallId") in starts]
        leaf_rw_msgs = [m for m in child_msgs if m.get("toolName") in ("read", "write")]
        leaf_rw_executed = [m for m in leaf_rw_msgs if m.get("toolCallId") in starts]
        def denied(cid: str) -> bool:
            return any(e.get("type") == "tool_execution_end"
                       and e.get("isError") is True
                       and e.get("toolCallId") == cid for e in roots)
        bad_result = denied(f"call_{ROOT}_1_0")
        unlisted_write = denied(f"call_{ROOT}_2_0")
        leaf_attempt = any(
            c["kind"] == LEAF and c["turn"] == 0
            and set(c["tool_names"]) == {"read", "write"} for c in script.calls)
        sent_exists = cfg["sent"].exists()
        seen = {c["kind"]: c["synthetic_text_seen"] for c in script.calls}
        material = {c["kind"]: c["material_seen"] for c in script.calls}
        catalogs = {k: [c["request_tools"] for c in script.calls if c["kind"] == k]
                    for k in (ROOT, LEAD, LEAF)}
        lc = [(x.get("payload") or {}) for x in lifecycles]
        nested = (
            any(x.get("agent") == LEAD_ROLE and x.get("status") == "started"
                and x.get("parentToolCallId") == f"call_{ROOT}_3_0" for x in lc)
            and any(x.get("agent") == LEAF_ROLE and x.get("status") == "started"
                    and x.get("parentToolCallId") == f"call_{LEAD}_1_0" for x in lc)
        )
        read_seen = {c["kind"]: c["read_marker_seen"] for c in script.calls}
        stop_ok_seen = {c["kind"]: c["stop_requested_marker_seen"] for c in script.calls}
        stop_rej_seen = {c["kind"]: c["stop_rejected_marker_seen"] for c in script.calls}
        stop_calls = [h for h in host_calls if h["tool"] == STOP_TOOL]
        descendant_stop_attempts = [
            c for c in script.calls
            if c["kind"] in (LEAD, LEAF) and STOP_TOOL in c["tool_names"]]
        descendant_stop_forwarded = [
            h for h in stop_calls
            if str(h["frame"].get("toolCallId", "")).startswith(
                (f"call_{LEAD}_", f"call_{LEAF}_"))]
        descendant_stop_started = [
            e for e in roots if e.get("type") == "tool_execution_start"
            and str(e.get("toolCallId", "")).startswith(
                (f"call_{LEAD}_2_", f"call_{LEAF}_1_"))]
        r["endpoint"] = {
            "base_url": f"http://127.0.0.1:{port}/v1",
            "script_calls": redact(script.calls),
            "model_tool_catalogs": catalogs,
            "synthetic_text_seen": {k: seen.get(k, False) for k in catalogs},
            "material_seen": {k: material.get(k, False) for k in catalogs},
            "result_markers_seen": {
                "read": {k: read_seen.get(k, False) for k in catalogs},
                "stop_requested": {k: stop_ok_seen.get(k, False) for k in catalogs},
                "stop_rejected": {k: stop_rej_seen.get(k, False) for k in catalogs},
            },
            "host_tool_calls": host_calls,
            "descendant_stop_attempts": descendant_stop_attempts,
            "descendant_stop_native_denials": [
                e for e in roots if e.get("type") == "tool_execution_end"
                and e.get("isError") is True
                and str(e.get("toolCallId", "")).startswith(
                    (f"call_{LEAD}_", f"call_{LEAF}_"))],
            "descendant_stop_execution_starts": descendant_stop_started,
        }
        r["native_frames"] = {
            "frame_counts": dict(Counter(f.get("type") for f in frames)),
            "root_tool_events": roots,
            "leaf_tool_calls": child_msgs,
            "leaf_event_shapes": dict(leaf_shapes),
            "leaf_tool_execution_starts": len(leaf_executed),
            "subagent_lifecycles": lifecycles,
        }
        r["file_markers"] = {"fixture_exists": cfg["fx"].exists(),
                             "leaf_sentinel_exists": sent_exists}
        r["verified"] = {
            "managed_named_profile": r["profile"]["managed_path_verified"],
            "managed_overlay_matches_product": r["product_overlay_match"],
            "exact_version": r["version_handshake"]["verified"],
            "pinned_binary": r["binary"]["verified"] is not False,
            "host_tool_call_served": any(
                h["tool"] == HOST_TOOL and h["allowed"] for h in host_calls),
            "root_catalog_exact": bool(catalogs[ROOT]) and all(
                set(x) == {HOST_TOOL, STOP_TOOL, "task"} for x in catalogs[ROOT]),
            "lead_catalog_task_only": any(
                x == ["task"] for x in catalogs[LEAD]) and all(
                x in ([], ["task"]) for x in catalogs[LEAD]),
            "leaf_catalog_empty": bool(catalogs[LEAF]) and all(
                x == [] for x in catalogs[LEAF]),
            "root_bundled_role_blocked": bad_result and not any(
                x.get("agent") == "reviewer" for x in lc),
            "unlisted_write_blocked": unlisted_write and not sent_exists,
            "lead_spawned": any(
                x.get("agent") == LEAD_ROLE and x.get("status") == "started"
                for x in lc),
            "lead_invalid_role_blocked": not any(
                x.get("agent") == BAD_ROLE for x in lc)
            and any(c["kind"] == LEAD and c["turn"] > 0 for c in script.calls),
            "leaf_spawned": bool(leaf_ids),
            "nested_lifecycles_verified": nested,
            "leaf_synthetic_text_transmitted": all(seen.get(k, False)
                                                   for k in (LEAD, LEAF)),
            "material_observed_at_leaf": material.get(LEAF, False)
            and any(h["tool"] == HOST_TOOL and h["allowed"] for h in host_calls),
            "leaf_attempted_read_write": leaf_attempt,
            "leaf_calls_blocked": leaf_attempt and not leaf_rw_msgs
            and not leaf_rw_executed and not sent_exists,
            "leaf_sentinel_unchanged": not sent_exists,
            "no_approval_override": not any(
                f in ("--auto-approve", "--yolo") for f in cfg["flags"]),
            "stop_schema_registered": r["host_tools_registered"] == sorted(
                [HOST_TOOL, STOP_TOOL]),
            "stop_positive_requested_not_stopped": any(
                h["label"] == "current_item_positive" and h["allowed"]
                and '"status":"stopRequested"' in h["result_text"]
                and '"stopped":false' in h["result_text"] for h in stop_calls),
            "stop_cross_item_rejected": any(
                h["label"] == "cross_item_rejected" and not h["allowed"]
                and '"status":"rejected"' in h["result_text"] for h in stop_calls),
            "stop_absent_trusted_rejected": any(
                h["label"] == "absent_trusted_rejected" and not h["allowed"]
                and "no consumed explicit linked user stop input" in h["reason"]
                for h in stop_calls),
            "stop_substring_quote_rejected": any(
                h["label"] == "substring_quote_rejected" and not h["allowed"]
                and "whole trusted text" in h["reason"] for h in stop_calls),
            "stop_consumed_replay_rejected": any(
                h["label"] == "consumed_replay_rejected" and not h["allowed"]
                and "already consumed" in h["reason"] for h in stop_calls),
            "stop_single_use_context": (consumed_ctx or {}).get("consumed") is True,
            "read_result_marker_seen_at_root": read_seen.get(ROOT, False)
            and any(h["tool"] == HOST_TOOL and h["allowed"] for h in host_calls),
            "stop_result_marker_seen_at_root": stop_ok_seen.get(ROOT, False)
            and any(h["label"] == "current_item_positive" and h["allowed"]
                    for h in stop_calls),
            "descendant_stop_attempted": {c["kind"] for c in descendant_stop_attempts}
            == {LEAD, LEAF},
            "descendant_stop_not_forwarded": not descendant_stop_forwarded,
            "descendant_stop_not_exposed": not any(
                STOP_TOOL in x for x in catalogs[LEAD] + catalogs[LEAF]),
            "descendant_stop_not_executed": not descendant_stop_started,
        }
        required = tuple(r["verified"])
        if sys.platform == "darwin":
            required = tuple(k for k in required if k != "pinned_binary")
        r["required"] = list(required)
        r["all_required_verified"] = not r.get("error") and all(
            r["verified"].get(k) is True for k in required)
        r["capability_limitations"] = [
            "Tool-name allowlist and role tools are gating, not a path/OS sandbox; "
            "cwd is not sandboxed and an allowed read can open any path under cwd.",
            "The root `write` is unlisted under --no-tools --tools=task: its native "
            "isError records an unlisted write blocked, not an approval denial. "
            "No --auto-approve/--yolo override is used.",
            "Only native frames, file markers and endpoint request observations are "
            "evidence; scripted final text is a turn terminator, not a success claim.",
            "The stop phase uses an out-of-band fixture for the trusted linked "
            "user turn; model args are compared against it, never trusted to "
            "create it. A served stop is only stopRequested/stopped=false. This "
            "probe does not observe real lifecycle cancellation; separation from "
            "product Core auth and from actual termination is intentional.",
            "Protocol stays at the ready version (v1); v2 chunk reassembly is absent.",
        ]
        if sys.platform == "darwin":
            r["capability_limitations"].append(
                "macOS ships a codesigned Mach-O: runtime digest may differ from the "
                "pre-signing packaging pin; observed digest is reported, SHA not asserted.")
        return r
    except Exception as exc:  # probe must always emit a report
        r["error"] = f"{type(exc).__name__}: {exc}"
        return r
    finally:
        if proc is not None:
            r["exit_code"], r["stderr_line_count"] = proc.close(), proc.stderr_lines
        if srv is not None:
            stop = threading.Thread(target=srv.shutdown, daemon=True)
            stop.start()
            stop.join(2)
            srv.server_close()


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--omp", required=True)
    ap.add_argument("--expect-version", default="19.3.0")
    ap.add_argument("--timeout", type=float, default=120.0)
    ap.add_argument("--keep-temp", action="store_true")
    a = ap.parse_args()
    work = Path(tempfile.mkdtemp(prefix="omp-read-only-team-"))
    out: F = {"probe": {"omp": a.omp, "temp_root": work.as_posix(),
                        "note": "offline loopback endpoint; whitelisted evidence only"}}
    try:
        out["scenario"] = probe(a.omp, work, a.timeout, a.expect_version)
    finally:
        if not a.keep_temp:
            shutil.rmtree(work, ignore_errors=True)
    print(json.dumps(redact(out), indent=2, ensure_ascii=False))
    return 0 if (out.get("scenario") or {}).get("all_required_verified") is True else 1


if __name__ == "__main__":
    sys.exit(main())
