"""Independent OMP stage 0C. Run only with an authorized local QA model.

The only long action is `sleep 5` in a disposable cwd; no user sessions are
opened. Output contains protocol IDs and fixed markers, not message bodies.
"""

import argparse
import json
import os
from pathlib import Path
import queue
import secrets
import shutil
import subprocess
import tempfile
import threading
import time


class Unverified(Exception):
    pass


def record(case, event, **fields):
    print(json.dumps(dict(case=case, event=event, **fields)), flush=True)


def contains_marker(frame, marker):
    content = frame.get("message", {}).get("content")
    if isinstance(content, str):
        return marker in content
    return any(marker in block.get("text", "") for block in (content or []) if isinstance(block, dict))


class Session:
    def __init__(self, exe, model, folder, case, *, bash=False):
        self.case = case
        cwd = folder / "project"
        cwd.mkdir(parents=True)
        sessions = folder / "sessions"
        sessions.mkdir()
        env = {k: v for k, v in os.environ.items() if not k.upper().startswith(("PI_", "OMP_"))}
        args = [str(exe), "--mode", "rpc", "--session-dir", str(sessions),
                "--no-extensions", "--no-skills", "--no-rules", "--no-context-files"]
        args.extend(("--tools", "bash") if bash else ("--no-tools",))
        if model:
            args.extend(("--model", model))
        self.process = subprocess.Popen(args, cwd=cwd, env=env, stdin=subprocess.PIPE,
                                        stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                        encoding="utf-8", errors="replace")
        self.frames = queue.Queue()
        self.seen = []
        self.first_deltas = set()
        self.start = time.monotonic()
        self.no_default_model = threading.Event()
        self.threads = [threading.Thread(target=self._stdout, daemon=True),
                        threading.Thread(target=self._stderr, daemon=True)]
        for thread in self.threads:
            thread.start()

    def _stdout(self):
        for line in self.process.stdout:
            try:
                value = json.loads(line)
            except ValueError:
                continue
            if isinstance(value, dict):
                self.frames.put((time.monotonic(), value))
        self.frames.put(None)

    def _stderr(self):
        for line in self.process.stderr:
            if "No default model selected" in line:
                self.no_default_model.set()

    def __enter__(self):
        return self

    def __exit__(self, *_):
        try:
            self.process.stdin.close()
        except BrokenPipeError:
            pass
        try:
            self.process.wait(timeout=1)
        except subprocess.TimeoutExpired:
            self.process.kill()  # Our child only; do not enumerate or kill other OMPs.
            self.process.wait(timeout=2)
        for thread in self.threads:
            thread.join(timeout=1)
        self.process.stdout.close()
        self.process.stderr.close()

    def send(self, command, ident, **fields):
        try:
            self.process.stdin.write(json.dumps(dict(type=command, id=ident, **fields)) + "\n")
            self.process.stdin.flush()
        except OSError:
            raise Unverified(f"local native RPC closed before {ident}") from None
        record(self.case, "send", command=command, id=ident)

    def await_frame(self, predicate, timeout, milestone, offset=0):
        for frame in self.seen[offset:]:
            if predicate(frame):
                return frame
        deadline = time.monotonic() + timeout
        while True:
            try:
                item = self.frames.get(timeout=max(0, deadline - time.monotonic()))
            except queue.Empty:
                raise Unverified(f"deadline before {milestone}") from None
            if item is None:
                self.threads[1].join(timeout=0.3)
                reason = "no default model" if self.no_default_model.is_set() else "RPC stdout closed"
                raise Unverified(reason)
            received_at, frame = item
            frame['_qa_received_at'] = received_at
            self.seen.append(frame)
            self._evidence(frame)
            if predicate(frame):
                return frame
            if time.monotonic() >= deadline:
                raise Unverified(f"deadline before {milestone}")

    def _evidence(self, frame):
        kind = frame.get("type")
        if kind == "message_update":
            ident = frame.get("messageId")
            if not is_text_delta(frame) or ident in self.first_deltas:
                return
            self.first_deltas.add(ident)
            kind = "first_text_delta"
        elif kind not in {"ready", "response", "prompt_result", "message_start", "message_end",
                           "tool_execution_start", "tool_execution_end", "agent_end", "extension_ui_request"}:
            return
        fields = {k: frame[k] for k in ("id", "command", "messageId", "toolCallId", "toolName",
                                        "success", "status", "isError", "sessionSettled") if k in frame}
        if "message" in frame and isinstance(frame["message"], dict):
            fields["role"] = frame["message"].get("role")
        fields["ms"] = round((frame["_qa_received_at"] - self.start) * 1000)
        record(self.case, kind, **fields)

    def ack(self, ident, timeout):
        frame = self.await_frame(lambda f: f.get("type") == "response" and f.get("id") == ident,
                                 timeout, f"{ident} acknowledgement")
        if frame.get("success") is not True:
            raise Unverified(f"RPC rejected {ident}")
        return frame

    def end(self, ident, timeout, expected):
        frame = self.await_frame(lambda f: f.get("type") == "prompt_result" and f.get("id") == ident,
                                 timeout, f"{ident} terminal")
        if frame.get("status") != expected:
            raise Unverified(f"{ident} terminal did not report {expected}")

    def boot(self, timeout):
        self.send("get_state", "state")
        frame = self.ack("state", timeout)
        model = frame.get("data", {}).get("model") or {}
        record(self.case, "model", provider=model.get("provider"), model=model.get("id"))


def is_text_delta(frame):
    return frame.get("type") == "message_update" and frame.get("assistantMessageEvent", {}).get("type") == "text_delta"


def sees_marker(session, marker, role, timeout, offset=0):
    frame = session.await_frame(lambda f: f.get("type") == "message_end"
                               and f.get("message", {}).get("role") == role and contains_marker(f, marker),
                               timeout, f"{role} marker", offset)
    record(session.case, "marker_observed", role=role, marker=marker, messageId=frame.get("messageId"))
    return frame


def run(exe, model, case, timeout, root):
    operation, phase = case.split("-")
    mark = secrets.token_hex(4).upper()
    updated, control = f"QA_A_{mark}", f"QA_B_{mark}"
    with (Session(exe, model, root / "a", case + ".A", bash=phase == "tool") as a,
          Session(exe, model, root / "b", case + ".B") as b):
        a.boot(timeout)
        b.boot(timeout)
        after_boot = len(a.seen)
        a.send("prompt", "original", message=(
            "No tools. Stream a numbered list of 100 different single-word animal names, one per line."
            if phase == "generation" else
            "Use the bash tool once, now, with exactly `sleep 5` as the command. No other tool calls. "
            "When it terminates, reply DONE, unless a later instruction changes your reply."
        ))
        a.ack("original", timeout)
        if phase == "generation":
            boundary = a.await_frame(is_text_delta, timeout, "actual text delta")
            if not boundary.get("messageId"):
                raise Unverified("text delta had no message identity")
        else:
            boundary = a.await_frame(lambda f: f.get("type") == "tool_execution_start",
                                     timeout, "tool start", after_boot)
            if boundary.get("toolName") != "bash" or not boundary.get("toolCallId"):
                raise Unverified("ordinary bash tool did not start")
            if (boundary.get("args") or {}).get("command") != "sleep 5":
                raise Unverified("ordinary tool did not receive the sole expected command")
            record(a.case, "tool_command_verified", toolCallId=boundary["toolCallId"])
        # Send on A immediately at the observed boundary, then prove B still completes independently.
        offset = len(a.seen)
        b.send("prompt", "control", message=f"No tools. Reply with exactly {control}.")
        sent_at = time.monotonic()
        a.send(operation, "intervention", message=f"No tools. Reply now with exactly {updated}.")
        a.ack("intervention", timeout)
        if phase == "tool":
            terminal = a.await_frame(lambda f: f.get("type") == "tool_execution_end"
                                     and f.get("toolCallId") == boundary["toolCallId"],
                                     timeout, "matching tool terminal", offset)
            if operation == "follow_up" and terminal.get("isError") is not False:
                raise Unverified("non-aborted ordinary tool did not report successful completion")
        else:
            terminal = a.await_frame(lambda f: f.get("type") == "message_end"
                                     and f.get("messageId") == boundary["messageId"],
                                     timeout, "first streamed message terminal", offset)
            delta = boundary["assistantMessageEvent"].get("delta")
            if not delta or not contains_marker(terminal, delta):
                raise Unverified("first non-empty streamed delta was not preserved in the terminal snapshot")
            record(a.case, "stream_snapshot_verified", messageId=boundary["messageId"])
        if terminal["_qa_received_at"] < sent_at:
            raise Unverified("original phase had already terminated before the intervention was sent")
        if operation == "abort_and_prompt":
            a.end("original", timeout, "aborted")
            a.end("intervention", timeout, "completed")
        else:
            a.end("original", timeout, "completed")
        sees_marker(a, updated, "user", timeout, offset)
        sees_marker(a, updated, "assistant", timeout, offset)
        b.ack("control", timeout)
        b.end("control", timeout, "completed")
        sees_marker(b, control, "assistant", timeout)
        if any(contains_marker(f, updated) for f in b.seen if f.get("type") == "message_end"):
            raise RuntimeError("A marker crossed into B")
        record(case, "observed")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--omp", default=shutil.which("omp"))
    parser.add_argument("--model", help="Optional local OMP model ID, not a credential")
    parser.add_argument("--case", choices=("steer-generation", "follow_up-generation", "abort_and_prompt-generation",
                                          "steer-tool", "follow_up-tool", "abort_and_prompt-tool"), required=True)
    parser.add_argument("--timeout", type=float, default=15, help="Seconds per observation point")
    args = parser.parse_args()
    if not args.omp or args.timeout <= 0:
        parser.error("provide --omp (or omp on PATH) and a positive --timeout")
    exe = Path(args.omp).resolve(strict=True)
    try:
        with tempfile.TemporaryDirectory(prefix="botws-qa-interrupt-") as folder:
            run(exe, args.model, args.case, args.timeout, Path(folder))
    except Unverified as err:
        record(args.case, "unverified", reason=str(err))
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
