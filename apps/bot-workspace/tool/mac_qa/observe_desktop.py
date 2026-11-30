#!/usr/bin/env python3
"""Report only state transitions for the synthetic desktop run, never payloads."""
from contextlib import closing
import datetime
import json
from pathlib import Path
import sqlite3
import subprocess
import sys
import time
from urllib.request import ProxyHandler, build_opener


work = Path(sys.argv[1])
app = work / 'bot_workspace.app'
app_exe = str(app / 'Contents/MacOS/bot_workspace')
omp_exe = str(app / 'Contents/Helpers/omp')
database = work / 'data/workspace.sqlite3'
metrics = {'prompt_tokens_total', 'tokens_predicted_total', 'requests_processing', 'requests_deferred'}
loopback = build_opener(ProxyHandler({}))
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


def observe_model():
    try:
        with loopback.open('http://127.0.0.1:11434/metrics', timeout=1) as response:
            counters = {}
            for line in response.read(64 * 1024).decode().splitlines():
                name, _, value = line.partition(' ')
                if name.startswith('llamacpp:') and name[9:] in metrics:
                    counters[name[9:]] = int(float(value))
            return counters
    except (OSError, ValueError):
        return {}


previous = None
deadline = time.monotonic() + 1500
while time.monotonic() < deadline and not (work / 'desktop-observer-stop').exists():
    inputs, assistant, failures = observe_store()
    state = json.dumps({'omp_child': child_running(), 'inputs': inputs, 'assistant': assistant,
                        'model_failures': failures, 'llama_metrics': observe_model()}, sort_keys=True)
    if state != previous:
        print(datetime.datetime.now(datetime.timezone.utc).isoformat(timespec='seconds'), state, flush=True)
        previous = state
    time.sleep(2)
