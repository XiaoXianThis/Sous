#!/usr/bin/env python3
"""Report only state transitions for the synthetic desktop run, never payloads."""
from contextlib import closing
import datetime
import json
from pathlib import Path
import re
import sqlite3
import subprocess
import sys
import time


work = Path(sys.argv[1])
app = work / 'bot_workspace.app'
app_exe = str(app / 'Contents/MacOS/bot_workspace')
omp_exe = str(app / 'Contents/Helpers/omp')
database = work / 'data/workspace.sqlite3'
chat_request = re.compile(r'\|\s*(\d{3})\s*\|[^\n]*\|\s*POST\s+"(/(?:v1/chat/completions|api/chat))"\s*$')
state_names = {'pending', 'starting', 'sending', 'delivered', 'failed', 'uncertain', 'done'}


def observe_store():
    if not database.is_file():
        return {}, {}, 0
    try:
        with closing(sqlite3.connect(database.as_uri() + '?mode=ro', uri=True, timeout=0.2)) as conn:
            states = {state if state in state_names else 'other': count for state, count in conn.execute(
                "SELECT owner_id, count(*) FROM workspace_records WHERE kind='input' GROUP BY owner_id"
            )}
            messages = dict(conn.execute("""
                SELECT json_extract(body,'$.status'), count(*) FROM workspace_records
                WHERE kind='message' AND json_extract(body,'$.author')='bot'
                GROUP BY json_extract(body,'$.status')
            """))
            messages = {key: value for key, value in messages.items()
                        if key in {'streaming', 'done', 'complete', 'completed', 'failed', 'interrupted'}}
            failures = conn.execute("SELECT count(*) FROM workspace_records WHERE kind='modelFailure'").fetchone()[0]
            return states, messages, failures
    except sqlite3.Error:
        return {}, {}, 0


def child_running():
    try:
        text = subprocess.check_output(['/bin/ps', '-axo', 'pid=,ppid=,comm='], text=True, timeout=3)
    except (OSError, subprocess.SubprocessError):
        return False
    rows = [row.strip().split(None, 2) for row in text.splitlines() if row.strip()]
    parents = {row[0] for row in rows if len(row) == 3 and row[2] == app_exe}
    return any(len(row) == 3 and row[1] in parents and row[2] == omp_exe for row in rows)


with (work / 'home/ollama.log').open(encoding='utf-8', errors='replace') as log:
    # Provider preflight is already complete; count only subsequent requests.
    log.seek(0, 2)
    http = {}
    previous = None
    deadline = time.monotonic() + 1500
    while time.monotonic() < deadline and not (work / 'desktop-observer-stop').exists():
        for line in log:
            match = chat_request.search(line)
            if match:
                code, endpoint = match.groups()
                key = f'{endpoint}:{code}'
                http[key] = http.get(key, 0) + 1
        inputs, assistant, failures = observe_store()
        state = json.dumps({'omp_child': child_running(), 'inputs': inputs, 'assistant': assistant,
                            'model_failures': failures, 'ollama_http_completed': http}, sort_keys=True)
        if state != previous:
            print(datetime.datetime.now(datetime.timezone.utc).isoformat(timespec='seconds'), state, flush=True)
            previous = state
        time.sleep(2)
