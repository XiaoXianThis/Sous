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
model_tool="$qa_dir/model_ollama.py"
provider=ollama-qa
model=bot-workspace-qwen3-4b
app_pid=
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

assert_source_unchanged() {
  local name=$1
  bash "$snapshot" snapshot "$project" "$evidence/$name.txt" --dirs --all
  bash "$snapshot" compare "$evidence/baseline.txt" "$evidence/$name.txt"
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

  milestone 'Copy the arm64 production app from the read-only installer image'
  hdiutil attach -readonly -noautoopen -nobrowse -mountpoint "$mount" "$runner_temp/bot-workspace-live.dmg"
  ditto "$mount/bot_workspace.app" "$app"
  hdiutil detach "$mount"
  [[ -x $exe && -x $omp ]]
  lipo "$exe" -verify_arch arm64
  lipo "$omp" -verify_arch arm64
  codesign --verify --deep --strict "$app"
  trap - ERR
}

ui() {
  local command=$1
  shift
  local options=()
  case "$command" in
    click|wait) options=(--selector "$1"); shift ;;
    fill) options=(--field "$1" --value "$2"); shift 2 ;;
    send) options=(--text "$1"); shift ;;
    choose-directory) options=(--path "$1"); shift ;;
  esac
  bash "$qa_dir/desktop" "$command" --pid "$app_pid" --json "${options[@]}" "$@"
}

stop_desktop() {
  local code=$?
  trap - EXIT ERR
  if ((code != 0)); then failed "$code"; fi
  if [[ -n $app_pid ]]; then
    kill -TERM "$app_pid" 2>/dev/null || true
    wait "$app_pid" 2>/dev/null || true
  fi
  python3 "$model_tool" teardown --home "$work/home" || {
    if ((code == 0)); then
      phase='Stop the isolated Ollama process'
      code=1
      failed "$code"
    fi
  }
  exit "$code"
}

desktop() {
  [[ -d $evidence && -x $exe && -x $omp ]]
  trap stop_desktop EXIT
  export BW_QA_DESKTOP_BINARY="$work/desktop-driver"
  export HOME="$work/home" BOT_WORKSPACE_DATA_DIR="$work/data"
  unset XDG_CACHE_HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME

  milestone 'Verify bundled OMP version'
  [[ $("$omp" --version) == 'omp/19.3.0' ]]
  milestone 'Provision Ollama and verify model discovery and a real tool call'
  python3 "$model_tool" provision --home "$HOME" --omp "$omp" --num-ctx 12288 --status-out "$evidence/model.json"
  milestone 'Compile the native driver and confirm Accessibility permission on the ephemeral runner'
  bash "$qa_dir/desktop" preflight --grant-tcc --json | tee "$evidence/desktop.json"

  milestone 'Launch the installed app with a fresh application data directory'
  "$exe" >"$work/app.log" 2>&1 &
  app_pid=$!

  # The desktop journey below uses only native GUI actions and filesystem snapshots.
  desktop_journey
}

desktop_journey() {
  local owner='QA Director' title='QA Empty Project Handoff' scope
  scope='In the independent working copy only, use write to create report.txt with exact UTF-8 content e2e-sample followed by one LF. Read report.txt to verify the write. Call workspace_list_context to obtain verificationToolCallIds, then call workspace_stage_delivery with the real verification IDs and a short summary. Do not use the original project path or create any other file.'

  milestone 'S1: Configure the real model through the visible desktop'
  ui wait '模型配置'
  ui click '使用本机 OMP 配置'
  ui fill 1 "$provider"
  ui fill 2 "$model"
  ui click '我已了解并同意上述数据边界'
  ui click '保存配置'
  ui wait '主管'
  ui send 'Return only the result of joining the words BW, NATIVE, and READY with underscores. Do not call any tools.' --marker 'BW_NATIVE_READY' --timeout 150

  milestone 'S1: Confirm a model-proposed project role using the system directory picker'
  ui send "Call workspace_propose_bot exactly once with name '$owner', projectName 'QA Empty Project', and persona 'Synthetic project owner; work only within the approved scope and never delegate this QA exercise.' Do not just describe a proposal."
  ui wait "设岗确认：$owner" --timeout 150
  ui choose-directory "$project"
  ui click '确认设岗'
  ui wait '已确认'
  assert_source_unchanged after-setup

  milestone 'S2: Deliver a real read-only handoff and observe its return in the supervisor chat'
  ui send "Call workspace_list_context for '$owner' and then workspace_handoff with their actual recipientBotId and title '$title'. Transfer only these instructions: Call workspace_report_handoff with text BW_HANDOFF_OK. Do not request implementation or change any files."
  ui wait "主管 → $owner" --timeout 150 --scroll
  ui wait "$owner 回传：BW_HANDOFF_OK" --timeout 150

  milestone 'S4: Quote the handoff and request explicit implementation approval'
  ui click '引用事项'
  ui wait "引用：事项：$title"
  ui send "Use workspace_request_implementation for the quoted item. This message is not approval. Ask for confirmation using the following scope: $scope"
  ui wait '确认实施范围' --timeout 150
  assert_source_unchanged before-approval
  ui click '确认实施'

  milestone 'S5: Review the staged delivery and verify the original directory is unchanged'
  ui wait '等待确认应用' --timeout 240
  assert_source_unchanged before-apply
  ui click '查看变更'
  ui wait '检查交付变更'
  ui wait 'report.txt · 新增'
  ui wait $'── 交付内容 (11 字节) ──\ne2e-sample'
  ui click '关闭'
  assert_source_unchanged after-review

  milestone 'S6: Apply through the chat card and verify exact final paths and bytes'
  ui click '确认应用到项目'
  ui wait '已应用'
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
