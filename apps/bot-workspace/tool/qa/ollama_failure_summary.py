#!/usr/bin/env python3
"""Redacted failure summary for the job-local Ollama server log.

Usage (same two arguments as the runner's previous inline classifier):

    python3 tool/qa/ollama_failure_summary.py LOG_PATH BYTE_OFFSET
    python3 tool/qa/ollama_failure_summary.py --self-test

Only bytes at or after BYTE_OFFSET are read; the runner captures that offset
immediately before its model probe. Every emitted line is a fixed key plus an
integer. Raw log text, source markers, paths, hosts and PIDs are never printed.

Emitted keys:

    local_chat_requests=N      chat-completion responses in the new byte window
    http_<status>=N            preserved per-status counts from that window
    response_cohort=N          the same response set, stated as a denominator
    server_error_<cat>=N       allowlisted diagnostic-line categories (all of
                               them, including zeros, for a stable schema)

Diagnostic categories count *diagnostic lines* in the byte window, not failed
requests. They are deliberately never joined to an HTTP status or a request:
Ollama interleaves slog diagnostics and Gin access lines without a shared
request id in this log. Context truncation is reported as its own category and
is never presented as a proven HTTP cause.

Conservative matching, grounded in real Ollama syntax (all patterns are
case-insensitive / case-normalised):

  * Gin access line (ollama/ollama issues #15379, #18107):
      [GIN] 2026/04/07 - 09:57:06 | 500 | 16.1s | 127.0.0.1 | POST     "/v1/chat/completions"
  * slog diagnostic (issue #18107):
      level=ERROR source=routes.go:2702 msg="chat prompt error" error="no user query found in messages"
    `no user query found in messages` is counted as UNKNOWN on purpose: the
    issue links it to context truncation, but the line itself does not say so.
    Treating it as proven truncation would be inference, not evidence.
  * ollama/ollama v0.20.0 server/routes.go:
      "input exceeds maximum context length and cannot be truncated further"
      "input after truncation exceeds maximum context length"
  * ollama/ollama v0.20.0 llm/server.go:
      "model requires more system memory (%s) than is available (%s)"
      "model requires more system memory than is currently available"
      "llama runner process no longer running: %d %s"
      "model runner has unexpectedly stopped, ..."
      "timed out waiting for llama runner to start"
  * ollama/ollama v0.20.0 server/sched.go and Go stdlib:
      "pending request cancelled or timed out, skipping scheduling"
      context deadline exceeded / context canceled / i/o timeout
  * Go runtime crash lines emitted by the runner process:
      "fatal error: ..." / "panic: ..."

Only error/warn/fatal-severity diagnostics and Go fatal/panic lines are
categorised. Ordinary INFO lifecycle lines (for example "starting runner") are
not failures and are ignored. This keeps start/crash counts conservative.
"""

from __future__ import annotations

import collections
import os
import re
import sys
import tempfile

# Same status/endpoint shape as the previous inline classifier. The endpoint is
# fixed; a 3-digit status is the only value taken from a matched response line.
_CHAT_RESPONSE_RE = re.compile(rb'\|\s*(\d{3})\s*\|.*\bPOST\s+"/v1/chat/completions"')

# A diagnostic line must be an Ollama slog error/warning or a Go crash line.
_LEVEL_RE = re.compile(r"\blevel\s*=\s*(?:error|warn|fatal)\b", re.IGNORECASE)
_GO_CRASH_RE = re.compile(r"^\s*(?:fatal error:|panic:)", re.IGNORECASE)

# Truncation needs a context/input/message/prompt co-word on the same line;
# "truncat" alone is not an allowlisted server error.
_TRUNCATION = (
    r"(?:input|message|prompt|context)[^\n]{0,80}truncat",
    r"truncat[^\n]{0,80}(?:input|message|prompt|context)",
)

# Fixed output order follows the requested category list; classification
# priority is separate (the most specific cause wins, counted once per line).
_CATEGORIES = (
    "context_limit",
    "context_truncation",
    "memory",
    "deadline",
    "cancellation",
    "runner",
    "unknown",
)
_CATEGORY_PATTERNS: tuple[tuple[str, tuple[str, ...]], ...] = (
    # Priority: the most specific server-side cause wins; a line is counted once.
    ("runner", (
        r"llama runner process no longer running",
        r"model runner has unexpectedly stopped",
        r"llama runner terminated",
        r"timed out waiting for llama runner to start",
        r"waiting for llama runner to start responding",
        r"failed to start runner",
        r"\brunner\b[^\n]{0,80}\b(panic|crash|exited|failed|terminated)\b",
    )),
    ("context_truncation", _TRUNCATION),
    ("context_limit", (
        r"maximum context length",
        r"exceeds maximum context",
        r"context length exceeded",
        r"context window exceeded",
        r"context limit",
    )),
    ("memory", (
        r"out of memory",
        r"insufficient memory",
        r"more system memory[^\n]{0,80}available",
        r"not enough memory",
        r"cannot allocate memory",
        r"memory allocation failed",
        r"bad_alloc",
    )),
    ("cancellation", (
        r"context cancel(?:l)?ed",
        r"request cancel(?:l)?ed",
        r"\bcancel(?:l)?ed\b",
    )),
    ("deadline", (
        r"deadline exceeded",
        r"i/o timeout",
        r"timeout exceeded",
        r"\btimed out\b",
        r"\btimeouts?\b",
    )),
)

_CATEGORY_RES = tuple(
    (name, tuple(re.compile(pattern, re.IGNORECASE) for pattern in patterns))
    for name, patterns in _CATEGORY_PATTERNS
)


def classify(line: bytes) -> str | None:
    """Allowlisted category for one diagnostic line, or None if not diagnostic.

    Matching is done on a case-normalised copy of the line; the copy is never
    returned or printed, so no source text can escape into evidence.
    """
    text = line.decode("utf-8", "replace").lower()
    if not (_LEVEL_RE.search(text) or _GO_CRASH_RE.search(text)):
        return None
    for name, patterns in _CATEGORY_RES:
        if any(pattern.search(text) for pattern in patterns):
            return name
    return "unknown"


def summarize(path: str, offset: int) -> dict[str, int]:
    """Count fixed response statuses and diagnostic categories after `offset`."""
    statuses: collections.Counter[str] = collections.Counter()
    categories: collections.Counter[str] = collections.Counter()
    with open(path, "rb") as log:
        log.seek(offset)
        for line in log:
            response = _CHAT_RESPONSE_RE.search(line)
            if response:
                statuses[response[1].decode("ascii")] += 1
            category = classify(line)
            if category is not None:
                categories[category] += 1

    result: dict[str, int] = {
        "local_chat_requests": sum(statuses.values()),
        "response_cohort": sum(statuses.values()),
    }
    result.update({f"http_{status}": count for status, count in sorted(statuses.items())})
    for name in _CATEGORIES:
        result[f"server_error_{name}"] = categories[name]
    return result


def render(result: dict[str, int]) -> str:
    """Emit only fixed keys and integers, in a stable order."""
    lines = [f"local_chat_requests={result['local_chat_requests']}"]
    lines.extend(
        f"{key}={result[key]}"
        for key in sorted(result)
        if key.startswith("http_")
    )
    lines.append(f"response_cohort={result['response_cohort']}")
    lines.extend(
        f"server_error_{name}={result[f'server_error_{name}']}"
        for name in _CATEGORIES
    )
    return "\n".join(lines) + "\n"


def self_test() -> int:
    """Parser-only check with fabricated Ollama-format text; no real log/model."""
    stale = b'[GIN] 2026/04/07 - 09:57:00 | 200 | 1s | ::1 | POST "/v1/chat/completions"\n'
    sample = b"".join((
        b'[GIN] 2026/04/07 - 09:57:06 | 500 | 16.1s | 127.0.0.1 | POST     "/v1/chat/completions"\n',
        b'[GIN] 2026/04/07 - 09:57:07 | 200 | 1s | 127.0.0.1 | POST "/v1/chat/completions"\n',
        b'time=2026-08-28T14:15:50.119-03:00 level=ERROR source=routes.go:2702 msg="chat prompt error" error="no user query found in messages"\n',
        b'time=2026-08-28T14:15:51.119-03:00 level=ERROR source=routes.go:780 msg="prompt error" error="input after truncation exceeds maximum context length"\n',
        b'time=2026-08-28T14:15:52.119-03:00 level=ERROR source=server.go:1047 msg="failed to load" error="model requires more system memory (1.0 GiB) than is available (0.5 GiB)"\n',
        b'time=2026-08-28T14:15:53.119-03:00 level=ERROR source=runner.go:9 msg="eval" error="context deadline exceeded"\n',
        b'time=2026-08-28T14:15:54.119-03:00 level=ERROR source=sched.go:287 msg="pending request cancelled or timed out, skipping scheduling"\n',
        b'time=2026-08-28T14:15:55.119-03:00 level=ERROR source=server.go:304 msg="llama runner terminated" error="exit status 2"\n',
        b'fatal error: out of memory\n',
        b'time=2026-08-28T14:15:56.119-03:00 level=INFO source=server.go:432 msg="starting runner"\n',
    ))

    fd, name = tempfile.mkstemp(prefix="ollama-summary-selftest-")
    try:
        with os.fdopen(fd, "wb") as handle:
            handle.write(stale + sample)
        result = summarize(name, len(stale))
    finally:
        os.unlink(name)

    expected = {
        "local_chat_requests": 2,
        "response_cohort": 2,
        "http_200": 1,
        "http_500": 1,
        "server_error_context_limit": 0,
        "server_error_context_truncation": 1,
        "server_error_memory": 2,
        "server_error_deadline": 1,
        "server_error_cancellation": 1,
        "server_error_runner": 1,
        "server_error_unknown": 1,
    }
    print("selftest=pass" if result == expected else "selftest=fail")
    return 0 if result == expected else 1


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else list(argv)
    if args == ["--self-test"]:
        return self_test()
    if len(args) != 2:
        print("usage: ollama_failure_summary.py LOG_PATH BYTE_OFFSET | --self-test", file=sys.stderr)
        return 2
    try:
        offset = int(args[1])
    except ValueError:
        print("invalid byte offset", file=sys.stderr)
        return 2
    if offset < 0:
        print("invalid byte offset", file=sys.stderr)
        return 2
    try:
        result = summarize(args[0], offset)
    except OSError:
        print("log unreadable", file=sys.stderr)
        return 2
    sys.stdout.write(render(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
