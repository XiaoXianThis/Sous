#!/usr/bin/env bash
# Hosted QA only. Drive the installed app; never choose a real project or use personal OMP data.
set -Eeuo pipefail
umask 077

app_root=$(cd -- "$(dirname -- "$0")/../.." && pwd -P)
qa_dir="$app_root/tool/mac_qa"
snapshot="$app_root/test/e2e/snapshot.sh"

[[ $(uname -s) == Darwin && ${GITHUB_ACTIONS:-} == true && ${RUNNER_ENVIRONMENT:-} == github-hosted ]] || {
  echo 'This test requires an ephemeral GitHub-hosted macOS desktop.' >&2
  exit 1
}
[[ ${GITHUB_RUN_ID:-} =~ ^[0-9]+$ && ${GITHUB_RUN_ATTEMPT:-} =~ ^[0-9]+$ ]]
runner_temp=$(cd -- "${RUNNER_TEMP:?}" && pwd -P)
work="$runner_temp/bot-workspace-live-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
mount="$work/mount"
evidence="$work/evidence"
project="$work/project"
source "$qa_dir/model_llama.sh"
app="$work/bot_workspace.app"
exe="$app/Contents/MacOS/bot_workspace"
omp="$app/Contents/Helpers/omp"
phase=setup

milestone() {
  phase=$1
  printf '%s %s\n' "$(date -u '+%FT%TZ')" "$phase" | tee -a "$evidence/milestones.txt"
}

failed() {
  local code=$1
  printf '::error title=Live macOS desktop QA::Stage "%s" failed (exit %d).\n' "$phase" "$code" >&2
  printf 'FAIL: %s (exit %d)\n' "$phase" "$code" >> "$evidence/milestones.txt"
}

prepare() {
  mkdir -- "$work"
  mkdir -- "$mount" "$evidence" "$project" "$work/data" "$work/home" "$work/oracle"
  trap 'failed $?; hdiutil detach "$mount" -force >/dev/null 2>&1 || true' ERR

  milestone 'Create the fixed non-Git empty project baseline and expected delivery'
  local dir=$project
  while [[ $dir != / ]]; do
    [[ ! -e $dir/.git && ! -L $dir/.git ]]
    dir=$(dirname -- "$dir")
  done
  printf 'e2e-sample\n' > "$work/oracle/report.txt"
  bash "$snapshot" snapshot "$project" "$evidence/baseline.txt" --dirs --all
  [[ $(wc -l < "$evidence/baseline.txt") -eq 2 ]]
  bash "$snapshot" snapshot "$work/oracle" "$evidence/expected.txt" --dirs --all

  milestone 'Verify the DMG identity for this checkout and record both build and test SHAs'
  local package_dir="$runner_temp/bot-workspace-package"
  python3 "$qa_dir/package_identity.py" verify "$GITHUB_WORKSPACE" "$package_dir" | tee "$evidence/package-identity.json"

  milestone 'Copy the arm64 production app from the read-only installer image'
  hdiutil attach -readonly -noautoopen -nobrowse -mountpoint "$mount" "$package_dir/bot-workspace-live.dmg"
  ditto "$mount/bot_workspace.app" "$app"
  hdiutil detach "$mount"
  [[ -x $exe && -x $omp ]]
  lipo "$exe" -verify_arch arm64
  lipo "$omp" -verify_arch arm64
  codesign --verify --deep --strict "$app"
  trap - ERR
}

stop_desktop() {
  local code=$?
  trap - EXIT ERR
  if ((code != 0)); then failed "$code"; fi
  if [[ -n $llama_pid ]]; then
    kill "$llama_pid" 2>/dev/null || true
    local attempt
    for attempt in {1..20}; do
      kill -0 "$llama_pid" 2>/dev/null || break
      sleep 0.25
    done
    if kill -0 "$llama_pid" 2>/dev/null; then
      kill -KILL "$llama_pid" 2>/dev/null || true
    fi
    wait "$llama_pid" 2>/dev/null || true
  fi
  exit "$code"
}

desktop() {
  [[ -d $evidence && -x $exe && -x $omp ]]
  trap stop_desktop EXIT
  milestone 'Verify bundled OMP version'
  [[ $(HOME="$work/home" "$omp" --version) == 'omp/19.3.0' ]]
  sysctl hw.logicalcpu hw.physicalcpu hw.memsize > "$evidence/runner-resources.txt"
  milestone 'Provision the verified arm64 llama.cpp release and pinned Qwen3 weights'
  start_llama "$work"
  llama_metadata > "$evidence/model-provenance.txt"
  milestone 'Verify a real tool call and a complete bundled OMP reply on the loopback server'
  python3 "$qa_dir/model_llama_probe.py" --home "$work/home" --omp "$omp" --evidence "$evidence/model.json"

  milestone 'Run the installed app with Apple Xcode UI Testing'
  python3 "$qa_dir/observe_desktop.py" "$work" > "$evidence/desktop-runtime.txt" &
  local observer=$! test_rc=0
  bash "$qa_dir/xctest.sh" "$work" || test_rc=$?
  touch "$work/desktop-observer-stop"
  wait "$observer"
  ((test_rc == 0)) || return "$test_rc"

  milestone 'Compare the four observed pre-Apply manifests to the original baseline'
  local checkpoint
  for checkpoint in after-setup before-approval before-apply after-review; do
    bash "$snapshot" compare "$evidence/baseline.txt" "$evidence/$checkpoint.txt"
  done

  milestone 'Verify the exact final source paths and bytes'
  bash "$snapshot" snapshot "$project" "$evidence/after-apply.txt" --dirs --all
  bash "$snapshot" compare "$evidence/expected.txt" "$evidence/after-apply.txt"
  milestone 'PASS: Visible desktop and real model delivered the fixed report to the empty non-Git project'
}

cleanup() {
  [[ -d $work && ! -L $work ]] || return 0
  if mount | grep -F -- " on $mount (" >/dev/null; then
    hdiutil detach "$mount" -force
  fi
  rm -rf -- "$work"
}

case ${1:-} in
  prepare) prepare ;;
  desktop) desktop ;;
  cleanup) cleanup ;;
  *) echo 'Usage: bash tool/mac_qa/run.sh {prepare|desktop|cleanup}' >&2; exit 2 ;;
esac
