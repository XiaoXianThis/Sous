#!/usr/bin/env bash
# Independent hosted host/SQLite/OMP acceptance, not an installed-app GUI test.
set -Eeuo pipefail
umask 077

[[ $(uname -s) == Darwin && $(uname -m) == arm64 && ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]] || {
  echo 'The real-model host lane requires an ephemeral GitHub-hosted arm64 macOS runner.' >&2
  exit 1
}
[[ ${GITHUB_RUN_ID:-} =~ ^[0-9]+$ && ${GITHUB_RUN_ATTEMPT:-} =~ ^[0-9]+$ ]]
cd -- "$(dirname -- "$0")/../.."
runner_temp=$(cd -- "${RUNNER_TEMP:?}" && pwd -P)
work="$runner_temp/bot-workspace-live-mac-host-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
mkdir -- "$work"
home="$work/home"
evidence="$work/evidence"
mkdir -- "$home" "$evidence" "$work/fixtures"
helper=tool/mac_qa/model_ollama.py
omp="$work/omp"
phase=environment
provisioned=0

milestone() {
  phase=$1
  printf '%s %s\n' "$(date -u '+%FT%TZ')" "$phase" | tee -a "$evidence/milestones.txt"
}

cleanup() {
  local code=$?
  trap - EXIT
  if (( provisioned )); then
    if ! python3 "$helper" teardown --home "$home" >"$work/teardown.json" 2>&1; then
      if (( code == 0 )); then phase='Ollama teardown'; code=1; fi
    fi
  fi
  if (( code != 0 )); then
    printf '::error title=macOS real-model host QA::%s failed (exit %s).\n' "$phase" "$code" >&2
    printf 'FAIL: %s (exit %s)\n' "$phase" "$code" >> "$evidence/milestones.txt"
  fi
  rm -rf -- "$home" "$work/fixtures" "$omp" "$work/model-raw.json" "$work/provision.log" "$work/flutter.log" "$work/teardown.json"
  exit "$code"
}
trap cleanup EXIT

lock_get() {
  local key=$1 line
  while IFS= read -r line; do
    if [[ $line == "$key="* ]]; then printf '%s\n' "${line#*=}"; return; fi
  done < tool/omp.lock
  return 1
}

milestone 'Verify pin and native OMP executable'
release=$(lock_get OMP_RELEASE_URL)
asset=$(lock_get OMP_ASSET_DARWIN_ARM64)
checksum=$(lock_get OMP_SHA256_DARWIN_ARM64)
version=$(lock_get OMP_VERSION)
[[ $release == https://github.com/can1357/oh-my-pi/releases/download/"$version" && $asset == omp-darwin-arm64 && $checksum =~ ^[a-f0-9]{64}$ ]]
curl --proto '=https' --proto-redir '=https' --fail --silent --show-error --location --retry 2 --max-time 90 --output "$omp" "$release/$asset"
printf '%s  %s\n' "$checksum" "$omp" | shasum -a 256 -c >/dev/null
chmod 700 "$omp"
lipo "$omp" -verify_arch arm64
export PUB_CACHE="${PUB_CACHE:-$HOME/.pub-cache}"
export HOME="$home" TMPDIR="$work/fixtures"
unset XDG_CACHE_HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME
[[ $("$omp" --version) == "omp/${version#v}" ]]
printf 'os=macOS %s\narchitecture=arm64\nomp=%s\nomp_sha256=%s\n' "$(sw_vers -productVersion)" "$version" "$checksum" > "$evidence/environment.txt"

milestone 'Verify real Ollama tool call and isolated OMP model discovery'
provisioned=1
result=0
python3 "$helper" provision --home "$home" --omp "$omp" --num-ctx 8192 \
  --status-out "$work/model-raw.json" > "$work/provision.log" 2>&1 || result=$?
if [[ -f $work/model-raw.json ]]; then
  python3 - "$work/model-raw.json" > "$evidence/model.json" <<'PY'
import json
import re
import sys

with open(sys.argv[1], encoding='utf-8') as receipt:
    raw = json.load(receipt)
safe = {}
for name in ('phase', 'status', 'reason', 'model', 'provider', 'tool_probe', 'omp_models'):
    value = raw.get(name)
    if isinstance(value, str) and re.fullmatch(r'[a-zA-Z0-9_.-]{1,64}', value):
        safe[name] = value
if raw.get('num_ctx') == 8192:
    safe['num_ctx'] = raw['num_ctx']
json.dump(safe, sys.stdout, sort_keys=True)
print()
PY
fi
(( result == 0 )) || exit "$result"

milestone 'Verify local Ollama model context'
PYTHONDONTWRITEBYTECODE=1 python3 - "$helper" > "$evidence/context.txt" <<'PY'
import re
import sys
from pathlib import Path

sys.path.insert(0, str(Path(sys.argv[1]).parent))
from model_ollama import DEFAULT_PORT, derived_model_parameters

params = derived_model_parameters(DEFAULT_PORT)
if params is None or not re.search(r'^num_ctx[ \t]+8192[ \t]*$', params, re.MULTILINE):
    sys.exit('Ollama did not report the requested model context')
print('ollama_model_num_ctx=8192')
PY

milestone 'Run Flutter host, SQLite and real OMP delivery assertions'
export BOT_WORKSPACE_QA_OMP="$omp"
export BOT_WORKSPACE_QA_MODEL=ollama-qa/bot-workspace-qwen3-4b
export BOT_WORKSPACE_QA_DEADLINE_SECONDS=540
# Store only the new local chat request status counts, never the server log.
ollama_log="$home/ollama.log"
local_log_offset=$(wc -c < "$ollama_log")
result=0
flutter test --no-pub --reporter expanded tool/qa/live_delivery_test.dart > "$work/flutter.log" 2>&1 || result=$?
# Runner output can contain diagnostics or paths. Emit only fixed test stage/tool markers.
LC_ALL=C awk '/^QA_STATE / || /^QA (private chat:|setup:|directional handoff:|handoff:|review:|apply:|#[0-9]+ (read|write) (runtime start requested|RPC |host (stage |proposal )))/ { print }' \
  "$work/flutter.log" | tee "$evidence/host-milestones.txt"
python3 - "$ollama_log" "$local_log_offset" > "$evidence/local-model-requests.txt" <<'PY'
import collections
import re
import sys

statuses = collections.Counter()
with open(sys.argv[1], 'rb') as log:
    log.seek(int(sys.argv[2]))
    for line in log:
        match = re.search(rb'\|\s*(\d{3})\s*\|.*\bPOST\s+"/v1/chat/completions"', line)
        if match:
            statuses[match[1].decode('ascii')] += 1
print('local_chat_requests=' + str(sum(statuses.values())))
for status, count in sorted(statuses.items()):
    print(f'http_{status}={count}')
PY
printf 'flutter_test_exit=%s\n' "$result" > "$evidence/host-result.txt"
(( result == 0 )) || exit "$result"
milestone 'PASS: real model completed independent non-Git delivery and persisted it after host reopen'
