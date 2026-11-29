#!/usr/bin/env bash
# Official XCUITest runner for the unpacked-but-already-packaged DMG app.
# Uses xcodebuild + xctestrun only: no Accessibility/TCC writes, no AX client,
# no copies of the real app and no injection into its process.
set -Eeuo pipefail
umask 077

die() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 2
}

[[ $# -eq 1 ]] || die 'Usage: bash tool/mac_qa/xctest.sh WORK_ROOT'
[[ $(uname -s) == Darwin ]] || die 'XCUITest requires macOS'
for tool in xcodebuild python3; do
  command -v "$tool" >/dev/null 2>&1 || die "$tool not found; install Xcode"
done

work=$(cd -- "$1" && pwd -P)
[[ $work != / ]] || die 'refusing to use / as work root'
qa_dir=$(cd -- "$(dirname -- "$0")" && pwd -P)
template="$qa_dir/xctest"
app="$work/bot_workspace.app"
evidence="$work/evidence"
swift_sources=("$qa_dir/LiveDesktopTests.swift" "$qa_dir/VisibleWindowText.swift")
snapshot=${BW_QA_SNAPSHOT:-$qa_dir/../test/e2e/snapshot.sh}

for dir in "$work/data" "$work/home" "$work/project" "$evidence"; do
  [[ -d $dir && ! -L $dir ]] || die "missing work directory: $dir"
done
[[ -d $app && ! -L $app && -x "$app/Contents/MacOS/bot_workspace" ]] || die "missing packaged app: $app"
for source in "${swift_sources[@]}"; do
  [[ -r $source ]] || die "missing XCTest source: $source"
done
[[ -r $template/LiveQA.xcodeproj/project.pbxproj && -r $template/LiveQA.xcodeproj/xcshareddata/xcschemes/LiveQA.xcscheme ]] || die 'missing static Xcode project template'
[[ -r $snapshot ]] || die "missing snapshot helper: $snapshot"
snapshot=$(cd -- "$(dirname -- "$snapshot")" && pwd -P)/$(basename -- "$snapshot")

# Everything generated lives outside evidence: only synthetic, reviewed files
# are uploaded from that directory. The result bundle stays in scratch.
scratch="$work/xctest-build"
rm -rf -- "$scratch"
mkdir -p -- "$scratch/LiveQA.xcodeproj/xcshareddata/xcschemes" "$scratch/LiveDesktopTests"
cp -- "$template/LiveQA.xcodeproj/project.pbxproj" "$scratch/LiveQA.xcodeproj/project.pbxproj"
cp -- "$template/LiveQA.xcodeproj/xcshareddata/xcschemes/LiveQA.xcscheme" "$scratch/LiveQA.xcodeproj/xcshareddata/xcschemes/LiveQA.xcscheme"
cp -- "${swift_sources[@]}" "$scratch/LiveDesktopTests/"
derived="$scratch/DerivedData"
result_bundle="$scratch/LiveQA.xcresult"

# WWDC22 documents TEST_RUNNER_ as the supported way to forward CI variables
# into the XCTest runner. Put the unprefixed names in the generated xctestrun
# too, so local xcodebuild runs get the exact same contract.
export BW_QA_WORK="$work"
export BW_QA_SNAPSHOT="$snapshot"
export TEST_RUNNER_BW_QA_WORK="$work"
export TEST_RUNNER_BW_QA_SNAPSHOT="$snapshot"

# Bounded execution: kill the whole xcodebuild process group, including the
# test runner, instead of leaving a stuck UI test on the hosted runner.
run_limited() {
  local seconds=$1
  shift
  python3 - "$seconds" "$@" <<'PY'
import os
import signal
import subprocess
import sys

limit = float(sys.argv[1])
child = subprocess.Popen(sys.argv[2:], start_new_session=True)
try:
    code = child.wait(timeout=limit)
except subprocess.TimeoutExpired:
    sys.stderr.write('xctest: timeout after %g seconds; terminating process group\n' % limit)
    os.killpg(child.pid, signal.SIGTERM)
    try:
        code = child.wait(timeout=15)
    except subprocess.TimeoutExpired:
        os.killpg(child.pid, signal.SIGKILL)
        code = child.wait()
sys.exit(code)
PY
}

build_timeout=${BW_QA_XCTEST_BUILD_TIMEOUT:-300}
test_timeout=${BW_QA_XCTEST_TEST_TIMEOUT:-1200}
[[ $build_timeout =~ ^[0-9]+$ && $test_timeout =~ ^[0-9]+$ ]] || die 'timeouts must be whole seconds'

run_limited "$build_timeout" xcodebuild \
  -project "$scratch/LiveQA.xcodeproj" \
  -scheme LiveQA \
  -configuration Debug \
  -destination 'platform=macOS' \
  -derivedDataPath "$derived" \
  build-for-testing

xctestrun=$(find "$derived" -type f -name '*.xctestrun' -print -quit)
[[ -n $xctestrun ]] || die 'build-for-testing produced no xctestrun'
# __TESTROOT__ expands relative to the xctestrun's own directory, so edit in
# place instead of moving the file away from DerivedData/Build/Products.
patched="$xctestrun"

python3 - "$patched" "$app" "$work" "$snapshot" <<'PY'
import os
import plistlib
import sys

path, app, work, snapshot = sys.argv[1:5]
with open(path, 'rb') as stream:
    data = plistlib.load(stream)
# Xcode 16.4 emits a top-level target dictionary for schemes without a test
# plan (format 1). Test-plan descriptors put targets inside configurations.
version = data.get('__xctestrun_metadata__', {}).get('FormatVersion', 1)
if version == 1:
    candidates = [data.get('LiveDesktopTests')]
elif version == 2:
    candidates = [target for config in data.get('TestConfigurations', [])
                  for target in config.get('TestTargets', [])
                  if target.get('BlueprintName') == 'LiveDesktopTests']
else:
    raise SystemExit(f'Unsupported xctestrun format {version!r}')
targets = [target for target in candidates if isinstance(target, dict)
           and target.get('TestHostPath') and target.get('TestBundlePath')]
if len(targets) != 1:
    raise SystemExit(f'xctestrun format {version}: expected one LiveDesktopTests target, '
                     f'found {len(targets)}; top-level keys: {sorted(data)}')
target = targets[0]
print(f'Bound xctestrun format {version} to the packaged macOS app')
# Bind the run to the exact DMG copy, never to another installed build.
target['UITargetAppPath'] = app
# Keep only explicit, app-window-scoped evidence from the test.
target['SystemAttachmentLifetime'] = 'keepNever'
environment = target.setdefault('EnvironmentVariables', {})
environment['BW_QA_WORK'] = work
environment['BW_QA_SNAPSHOT'] = snapshot
app_environment = target.setdefault('UITargetAppEnvironmentVariables', {})
app_environment['HOME'] = os.path.join(work, 'home')
app_environment['BOT_WORKSPACE_DATA_DIR'] = os.path.join(work, 'data')
with open(path, 'wb') as stream:
    plistlib.dump(data, stream)
PY

set +e
run_limited "$test_timeout" xcodebuild \
  -xctestrun "$patched" \
  -destination 'platform=macOS' \
  -derivedDataPath "$derived" \
  -resultBundlePath "$result_bundle" \
  test-without-building
test_rc=$?
set -e

result_json="$evidence/xctest-result.json"
# The test runner can return evidence through XCTest even when its process
# cannot write directly to our scratch directory. Never publish the whole
# xcresult, automatic screenshots, or other attachments.
if [[ -d $result_bundle ]] && { ((test_rc != 0)) || [[ ! -r $result_json || ! -r $evidence/xctest-handshake.json ]]; }; then
  attachments="$scratch/attachments"
  if xcrun xcresulttool export attachments --path "$result_bundle" --output-path "$attachments"; then
    python3 - "$attachments" "$evidence" <<'PY' || true
import json
from pathlib import Path
import sys

source, evidence = map(Path, sys.argv[1:])
allowed = {
    'bw-xctest-handshake': ('xctest-handshake.json', 64 * 1024),
    'bw-xctest-result': ('xctest-result.json', 64 * 1024),
    'desktop-failure': ('desktop-failure.png', 20 * 1024 * 1024),
}
manifest = source / 'manifest.json'
if not manifest.is_file():
    sys.exit(0)
for test in json.loads(manifest.read_text(encoding='utf-8')):
    for attachment in test['attachments']:
        name = attachment['suggestedHumanReadableName']
        for label, (filename, limit) in allowed.items():
            if name != label and not name.startswith((label + '_', label + '.')):
                continue
            dest = evidence / filename
            item = source / attachment['exportedFileName']
            if dest.exists() or item.parent != source or item.is_symlink() or not item.is_file():
                break
            if 0 < item.stat().st_size <= limit:
                data = item.read_bytes()
                if filename.endswith('.json'):
                    json.loads(data)
                elif not data.startswith(b'\x89PNG\r\n\x1a\n'):
                    break
                dest.write_bytes(data)
                print(f'Recovered {filename} from named XCTest attachment')
            break
PY
  fi
fi
if ((test_rc != 0)); then
  if [[ -r $result_json ]]; then
    python3 - "$result_json" <<'PY' >&2 || true
import json
import sys
with open(sys.argv[1], encoding='utf-8') as stream:
    report = json.load(stream)
print('xctest failure stage: %s' % report.get('stage', 'unknown'))
print('xctest failure detail: %s' % report.get('detail', ''))
print('xctest failure manual requirement: %s' % report.get('manualRequirement', 'none'))
if 'xctestChildCount' in report:
    print('xctest failure descendant count: %s' % report['xctestChildCount'])
    print('xctest failure observed labels: %s' % report.get('ocrLines', []))
PY
  fi
  exit "$test_rc"
fi

python3 - "$work" "$evidence/xctest-handshake.json" "$result_json" <<'PY'
import json
import os
import sys

work, handshake_path, result_path = sys.argv[1:4]


def read_json(path):
    if not os.path.isfile(path):
        raise SystemExit('xctest: missing required artifact %s' % path)
    with open(path, encoding='utf-8') as stream:
        try:
            return json.load(stream)
        except ValueError as error:
            raise SystemExit('xctest: invalid JSON in %s: %s' % (path, error))


handshake = read_json(handshake_path)
if handshake.get('status') != 'started':
    raise SystemExit('xctest: handshake status %r is not "started"' % handshake.get('status'))
if handshake.get('bundleIdentifier') != 'dev.botworkspace.botWorkspace':
    raise SystemExit('xctest: handshake bundleIdentifier %r is not the packaged app'
                     % handshake.get('bundleIdentifier'))
if os.path.realpath(str(handshake.get('work', ''))) != os.path.realpath(work):
    raise SystemExit('xctest: handshake work root %r is not %s' % (handshake.get('work'), work))

report = read_json(result_path)
status = str(report.get('status', '')).strip().lower()
if status not in ('passed', 'pass', 'success', 'ok'):
    raise SystemExit('xctest: result status %r at stage %s: %s' % (
        report.get('status'), report.get('stage', 'unknown'), report.get('detail', '')))
PY
