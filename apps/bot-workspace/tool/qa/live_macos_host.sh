#!/usr/bin/env bash
# Independent host/SQLite/OMP acceptance, not an installed-app GUI test.
set -Eeuo pipefail
umask 077

[[ $(uname -s) == Darwin && $(uname -m) == arm64 ]] || {
  echo 'The real-model host probe requires macOS on Apple Silicon.' >&2
  exit 1
}
cd -- "$(dirname -- "$0")/../.."
phase0=false
if [[ ${1:-} == --phase0 ]]; then
  phase0=true
  shift
fi
if [[ $# == 1 && $1 == --local ]]; then
  scratch=$(cd -- "${TMPDIR:-/tmp}" && pwd -P)
  work=$(mktemp -d "$scratch/bot-workspace-live-mac-host.XXXXXXXX")
  port=11435
elif [[ $# == 0 && ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]]; then
  [[ ${GITHUB_RUN_ID:-} =~ ^[0-9]+$ && ${GITHUB_RUN_ATTEMPT:-} =~ ^[0-9]+$ ]]
  runner_temp=$(cd -- "${RUNNER_TEMP:?}" && pwd -P)
  work="$runner_temp/bot-workspace-live-mac-host-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
  mkdir -- "$work"
  port=11434
else
  echo 'Use --local on Apple Silicon; hosted arm64 runners also support --phase0.' >&2
  exit 1
fi
home="$work/home"
evidence="$work/evidence"
mkdir -- "$home" "$evidence" "$work/fixtures"
helper=tool/mac_qa/model_ollama.py
model=ollama-qa/bot-workspace-qwen3-4b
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
    if [[ -n ${llama_pid:-} ]]; then
      kill "$llama_pid" 2>/dev/null || true
      local attempt
      for attempt in {1..20}; do
        kill -0 "$llama_pid" 2>/dev/null || break
        sleep 0.25
      done
      if kill -0 "$llama_pid" 2>/dev/null; then kill -KILL "$llama_pid" 2>/dev/null || true; fi
      wait "$llama_pid" 2>/dev/null || true
    elif ! $phase0; then
      if ! python3 "$helper" teardown --home "$home" --port "$port" >"$work/teardown.json" 2>&1; then
        if (( code == 0 )); then phase='Ollama teardown'; code=1; fi
      fi
    fi
  fi
  if (( code != 0 )); then
    printf '::error title=macOS real-model host QA::%s failed (exit %s).\n' "$phase" "$code" >&2
    printf 'FAIL: %s (exit %s)\n' "$phase" "$code" >> "$evidence/milestones.txt"
  fi
  rm -rf -- "$home" "$work/llama" "$work/fixtures" "$omp" "$work/model-raw.json" "$work/provision.log" "$work/flutter.log" "$work/teardown.json"
  printf 'Redacted evidence: %s\n' "$evidence"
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
while IFS= read -r name; do
  if [[ $name == OLLAMA_* ]]; then unset "$name"; fi
done < <(compgen -e)
unset XDG_CACHE_HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME
[[ $("$omp" --version) == "omp/${version#v}" ]]
printf 'os=macOS %s\narchitecture=arm64\nomp=%s\nomp_sha256=%s\n' "$(sw_vers -productVersion)" "$version" "$checksum" > "$evidence/environment.txt"

if $phase0; then
  milestone 'Provision fixed arm64 llama.cpp and isolated OMP model definition'
  source tool/mac_qa/model_llama.sh
  LLAMA_PORT="$port"
  model="llama-qa/$LLAMA_MODEL_ALIAS"
  python3 - "$port" <<'PY'
import socket
import sys

with socket.socket() as port:
    port.bind(('127.0.0.1', int(sys.argv[1])))
PY
  provisioned=1
  start_llama "$work" > "$work/provision.log" 2>&1
  llama_metadata > "$evidence/model-provenance.txt"
  PYTHONDONTWRITEBYTECODE=1 python3 - "$home" "$port" > "$evidence/model-health.json" 2>> "$work/provision.log" <<'PY'
import json
import sys
from pathlib import Path

sys.path.insert(0, 'tool/mac_qa')
import model_llama_probe as probe

probe.PORT = int(sys.argv[2])
probe.wait_for_health()
server = probe.verify_server()
probe.write_models_config(Path(sys.argv[1]))
print(json.dumps(server, sort_keys=True))
PY
  kill -0 "$llama_pid"

  milestone 'Run independent real OMP stream, exit and approval probes'
  stream_exit=0 approval_exit=0
  TMPDIR="$work" python3 tool/qa/mac_phase0_probe.py --omp "$omp" --model "$model" \
    > "$evidence/phase0-stream.json" 2>/dev/null || stream_exit=$?
  python3 tool/qa/rpc_safety.py --omp "$omp" --model "$model" --timeout 150 \
    --case approval_allow --case approval_deny --case approval_no_answer \
    --out "$evidence/phase0-approval.json" >/dev/null 2>&1 || approval_exit=$?
  printf 'stream_exit=%s\napproval_exit=%s\n' "$stream_exit" "$approval_exit" > "$evidence/phase0-result.txt"
  (( stream_exit == 0 && approval_exit == 0 )) || exit 1
  milestone 'PASS: independent real OMP stream and approval samples'
  exit 0
fi

milestone 'Verify real Ollama tool call and isolated OMP model discovery'
provisioned=1
result=0
python3 "$helper" provision --home "$home" --port "$port" --omp "$omp" --num-ctx 8192 \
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
PYTHONDONTWRITEBYTECODE=1 python3 - "$helper" "$port" > "$evidence/context.txt" <<'PY'
import re
import sys
from pathlib import Path

sys.path.insert(0, str(Path(sys.argv[1]).parent))
from model_ollama import derived_model_parameters

params = derived_model_parameters(int(sys.argv[2]))
if params is None or not re.search(r'^num_ctx[ \t]+8192[ \t]*$', params, re.MULTILINE):
    sys.exit('Ollama did not report the requested model context')
print('ollama_model_num_ctx=8192')
PY

printf 'host_memory_bytes=%s\n' "$(sysctl -n hw.memsize)" > "$evidence/resources.txt"
PYTHONDONTWRITEBYTECODE=1 python3 - "$helper" "$port" >> "$evidence/resources.txt" <<'PY'
import sys
from pathlib import Path

sys.path.insert(0, str(Path(sys.argv[1]).parent))
from model_ollama import DERIVED_MODEL, base_url, http_json

try:
    response = http_json(base_url(int(sys.argv[2])) + '/api/ps', timeout=5)
    model = next(entry for entry in response['models']
                 if isinstance(entry, dict) and entry.get('name') in
                 (DERIVED_MODEL, DERIVED_MODEL + ':latest'))
    vram = model.get('size_vram')
except (OSError, ValueError, TypeError, KeyError, StopIteration):
    vram = None
if type(vram) is int and vram >= 0:
    print(f'preflight_model_vram_bytes={vram}')
else:
    print('preflight_model_vram_bytes=unknown')
PY

# Classify only new job-local server diagnostics; the raw log stays private.
ollama_log="$home/ollama.log"
local_log_offset=$(wc -c < "$ollama_log")

milestone 'Run real model proposal, confirmation and directional handoff'
export BOT_WORKSPACE_QA_OMP="$omp"
export BOT_WORKSPACE_QA_MODEL="$model"
export BOT_WORKSPACE_QA_SCENARIO=handoff
export BOT_WORKSPACE_QA_DEADLINE_SECONDS=1200
export BOT_WORKSPACE_QA_STAGE_SECONDS=480
result=0
flutter test --no-pub --reporter expanded tool/qa/live_delivery_test.dart > "$work/flutter.log" 2>&1 || result=$?
# Runner output can contain diagnostics or paths. Emit only fixed test stage/tool markers.
LC_ALL=C awk '/^QA_STATE / || /^QA (private chat:|setup:|directional handoff:|handoff:|review:|apply:|#[0-9]+ (read|write) (runtime start requested|RPC |host (stage |proposal )))/ { print }' \
  "$work/flutter.log" | tee "$evidence/host-milestones.txt"
python3 tool/qa/ollama_failure_summary.py "$ollama_log" "$local_log_offset" > "$evidence/local-model-requests.txt"
printf 'flutter_test_exit=%s\n' "$result" > "$evidence/host-result.txt"
(( result == 0 )) || exit "$result"
milestone 'PASS: real model proposed a contact and completed directional handoff to its original private chat'
