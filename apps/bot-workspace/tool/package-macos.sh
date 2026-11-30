#!/usr/bin/env bash
# Package the bot-workspace macOS desktop release as a .app inside a .dmg with an
# /Applications shortcut. The pinned OMP asset is downloaded from the upstream release
# and verified against the SHA-256 in omp.lock; there is no PATH or local-install fallback.
#
# Distribution is strictly opt-in (--distribution plus identity and notary profile).
# The image is assembled in a private sibling directory and published only after all
# verification gates pass; a failure leaves any previous output untouched.
set -euo pipefail

usage() {
  cat <<'EOF'
packaging entrypoint: apps/bot-workspace/tool/package-macos.sh

minimal invocation:
  WOK_OUT=<path> bash tool/package-macos.sh --out "$WOK_OUT"
  (when WOK_OUT is set, --out may be omitted)

local vs distribution artifact (printed again in the completion summary):
  LOCAL TEST PACKAGE (default): no signing/notarization inputs. The .app is at most
    ad-hoc signed and is NOT notarized. It is for local testing on the build machine;
    macOS Gatekeeper will block or quarantine it on other Macs. Do not ship it.
  DISTRIBUTION PACKAGE: requires the explicit --distribution flag together with
    --sign-identity (a Developer ID Application identity present and trusted in
    `security find-identity -v -p codesigning`) and --notary-profile (a provisioned
    `xcrun notarytool` keychain profile name). Partial credentials are rejected;
    notarization is never implied. The OMP helper and .app are signed with the
    hardened runtime, the .dmg is Developer ID signed, and the image must pass
    notarization (Accepted), stapling, codesign and Gatekeeper checks before it is
    published. Credentials stay in Keychain; never pass passwords or tokens here.

options:
  --out <path>              .dmg path, or a directory (created if absent) receiving a versioned .dmg name; default: $WOK_OUT, then build/package/BotWorkspace-<version>-<local|dist>.dmg
  --arch arm64|x64          target architecture (default: arm64)
  --app <path>              existing .app to package instead of running Flutter
  --flutter <path>          Flutter command (default: flutter)
  --skip-build              package an existing build output without running Flutter
  --app-version <version>   dmg version (default: version in pubspec.yaml)
  --distribution            explicitly build a signed/notarized release; requires
                            both --sign-identity and --notary-profile
  --sign-identity <name|sha> Developer ID Application identity name or SHA-1, used
                            only with --distribution
  --notary-profile <name>   notarytool keychain profile name, used only with --distribution
  --help, -h                print this help and exit

  WOK_SIGN_IDENTITY and WOK_NOTARY_PROFILE may supply the identity/profile values,
  but --distribution must still be passed explicitly. Supplied values are never printed.

result:
  a .dmg containing Bot Workspace.app (with the pinned OMP at
  Contents/Helpers/omp) and a /Applications symlink. The installed app needs
  no Dart, Bun, Flutter, Git or terminal at runtime. The image is created in a
  private sibling directory and published only after verification, so a failed
  run leaves any previous output untouched.
EOF
}

die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
log() { printf '%s\n' "$*"; }
need_arg() { [ "$#" -ge 2 ] || die "option $1 requires a value"; }

project_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
lock_file="$project_root/tool/omp.lock"

out="${WOK_OUT:-}"
arch='arm64'
app_path=''
flutter_cmd='flutter'
skip_build=0
app_version=''
distribution=0
sign_identity="${WOK_SIGN_IDENTITY:-}"
notary_profile="${WOK_NOTARY_PROFILE:-}"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --out) need_arg "$@"; out="$2"; shift 2 ;;
    --out=*) out="${1#*=}"; shift ;;
    --arch) need_arg "$@"; arch="$2"; shift 2 ;;
    --arch=*) arch="${1#*=}"; shift ;;
    --app) need_arg "$@"; app_path="$2"; shift 2 ;;
    --app=*) app_path="${1#*=}"; shift ;;
    --flutter) need_arg "$@"; flutter_cmd="$2"; shift 2 ;;
    --flutter=*) flutter_cmd="${1#*=}"; shift ;;
    --app-version) need_arg "$@"; app_version="$2"; shift 2 ;;
    --app-version=*) app_version="${1#*=}"; shift ;;
    --distribution) distribution=1; shift ;;
    --sign-identity) need_arg "$@"; sign_identity="$2"; shift 2 ;;
    --sign-identity=*) sign_identity="${1#*=}"; shift ;;
    --notary-profile) need_arg "$@"; notary_profile="$2"; shift 2 ;;
    --notary-profile=*) notary_profile="${1#*=}"; shift ;;
    --skip-build) skip_build=1; shift ;;
    --help|-h) usage; exit 0 ;;
    *) die "unknown option: $1 (try --help)" ;;
  esac
done

# Fail closed: distribution is never implied by credentials, and credentials are
# never accepted without the explicit opt-in. No supplied value is echoed here.
if [ "$distribution" -eq 1 ]; then
  [ -n "$sign_identity" ] || die '--distribution requires --sign-identity (Developer ID Application)'
  [ -n "$notary_profile" ] || die '--distribution requires --notary-profile (notarytool keychain profile)'
else
  [ -z "$sign_identity" ] || die '--sign-identity requires explicit --distribution'
  [ -z "$notary_profile" ] || die '--notary-profile requires explicit --distribution'
fi

case "$(uname -s)" in
  Darwin) ;;
  *) die 'macOS host required (codesign, hdiutil and spctl are native tools)' ;;
esac

case "$arch" in
  arm64|x64) ;;
  *) die "--arch must be arm64 or x64, got: $arch" ;;
esac

if [ "$distribution" -eq 1 ]; then
  # Local-only preflight. Trust/coverage of the signing identity comes from the
  # Keychain; the notary profile is proven by the Accepted notarization result
  # below, so nothing here contacts the network beyond the pinned OMP download.
  for tool in security codesign lipo ditto hdiutil shasum spctl plutil xcrun; do
    command -v "$tool" >/dev/null 2>&1 || die "required macOS tool not found: $tool"
  done
  requested_hash=''
  if [[ "$sign_identity" =~ ^[0-9A-Fa-f]{40}$ ]]; then
    requested_hash=$(printf '%s' "$sign_identity" | tr '[:upper:]' '[:lower:]')
  fi
  identity_list=$(security find-identity -v -p codesigning 2>/dev/null) || die 'security find-identity -v -p codesigning failed'
  resolved_identity=''
  match_count=0
  while IFS= read -r line; do
    if [[ "$line" =~ ^[[:space:]]*[0-9]+\)[[:space:]]+([0-9A-Fa-f]{40})[[:space:]]+\"([^\"]+)\" ]]; then
      candidate_hash="${BASH_REMATCH[1]}"
      candidate_name="${BASH_REMATCH[2]}"
      case "$candidate_name" in
        'Developer ID Application: '*) ;;
        *) continue ;;
      esac
      if [ -n "$requested_hash" ]; then
        candidate_hash=$(printf '%s' "$candidate_hash" | tr '[:upper:]' '[:lower:]')
        [ "$candidate_hash" = "$requested_hash" ] || continue
      else
        [ "$candidate_name" = "$sign_identity" ] || continue
      fi
      resolved_identity="$candidate_hash"
      match_count=$((match_count + 1))
    fi
  done <<< "$identity_list"
  [ "$match_count" -eq 1 ] || die 'Developer ID Application identity is not present/trusted in the codesigning keychain, or is ambiguous'
  # Codesign by the validated SHA-1 so the signed artifacts cannot drift from
  # the identity checked above.
  sign_identity="$resolved_identity"
  log 'Preflight: Developer ID Application identity present and trusted in Keychain.'
fi

[ -f "$lock_file" ] || die "OMP lock file not found: $lock_file"
lock_get() {
  local key="$1" line
  while IFS= read -r line; do
    case "$line" in
      "$key="*) printf '%s' "${line#*=}"; return 0 ;;
    esac
  done < "$lock_file"
  die "missing lock key: $key"
}
for key in OMP_VERSION OMP_RELEASE_URL OMP_LICENSE OMP_ENTRYPOINT OMP_LICENSE_ASSET OMP_SHA256_LICENSE OMP_ASSET_DARWIN_ARM64 OMP_SHA256_DARWIN_ARM64 OMP_ASSET_DARWIN_X64 OMP_SHA256_DARWIN_X64; do
  value=$(lock_get "$key")
  [ -n "$value" ] || die "empty lock value: $key"
  case "$key" in
    OMP_SHA256_*)
      [ "${#value}" -eq 64 ] || die "bad sha256 length in $key"
      case "$value" in *[!0-9a-fA-F]*) die "non-hex sha256 in $key" ;; esac
      ;;
  esac
done

release_url=$(lock_get OMP_RELEASE_URL)
omp_version=$(lock_get OMP_VERSION)
license_asset=$(lock_get OMP_LICENSE_ASSET)
license_hash=$(lock_get OMP_SHA256_LICENSE)
license_name=$(lock_get OMP_LICENSE)
entrypoint=$(lock_get OMP_ENTRYPOINT)
if [ "$arch" = 'arm64' ]; then
  omp_asset=$(lock_get OMP_ASSET_DARWIN_ARM64)
  omp_hash=$(lock_get OMP_SHA256_DARWIN_ARM64)
else
  omp_asset=$(lock_get OMP_ASSET_DARWIN_X64)
  omp_hash=$(lock_get OMP_SHA256_DARWIN_X64)
fi

if [ -z "$app_version" ]; then
  pubspec="$project_root/pubspec.yaml"
  if [ -f "$pubspec" ]; then
    app_version=$(sed -n 's/^[[:space:]]*version:[[:space:]]*\([^[:space:]#]*\).*/\1/p' "$pubspec" | head -n 1 | cut -d+ -f1)
  fi
  [ -n "$app_version" ] || app_version='0.1.0'
fi

if [ "$distribution" -eq 1 ]; then channel='dist'; else channel='local'; fi

if [ -n "$out" ]; then
  case "$out" in
    *.dmg) ;;
    *) out="$out/BotWorkspace-${app_version}-${channel}.dmg" ;;
  esac
fi
if [ -z "$out" ]; then
  out="$project_root/build/package/BotWorkspace-${app_version}-${channel}.dmg"
fi
case "$out" in
  /*) ;;
  *) out="$PWD/$out" ;;
esac
out_dir=$(dirname "$out")
[ ! -d "$out" ] || die 'the requested .dmg output is a directory'
mkdir -p "$out_dir"

# Private sibling staging: same filesystem, so the final rename is atomic and a
# failed run never replaces a previously published image.
private_dir=$(mktemp -d "$out_dir/.botworkspace-package.XXXXXX") || die 'cannot create private output directory beside the requested path'
tmp_dmg="$private_dir/BotWorkspace-${app_version}-${channel}.dmg"
cleanup() {
  if [ -n "${private_dir:-}" ] && [ -d "$private_dir" ]; then
    rm -rf "$private_dir" || true
  fi
}
trap cleanup EXIT

stage_root="$project_root/build/staging/macos"
# Keep the verified OMP/LICENSE cache across runs; only rebuild the dmg staging tree.
mkdir -p "$stage_root"
dmg_root="$private_dir/payload"
mkdir -p "$dmg_root"

download_verified() {
  local url="$1" expected="$2" destination="$3" partial="$3.part" actual i
  expected=$(printf '%s' "$expected" | tr '[:upper:]' '[:lower:]')
  if [ -f "$destination" ]; then
    actual=$(shasum -a 256 "$destination")
    actual=${actual%% *}
    if [ "$actual" = "$expected" ]; then
      log "Reusing verified cache $(basename "$destination") sha256=$actual"
      return 0
    fi
    rm -f "$destination"
  fi
  rm -f "$partial"
  for i in 1 2 3; do
    if curl -fL --retry 2 --connect-timeout 20 -o "$partial" "$url"; then break; fi
    [ "$i" -eq 3 ] && die "download failed after 3 attempts: $url"
    sleep 2
  done
  actual=$(shasum -a 256 "$partial")
  actual=${actual%% *}
  if [ "$actual" != "$expected" ]; then
    rm -f "$partial"
    die "SHA-256 mismatch for $url (expected $expected, got $actual). Refusing to package an unverified runtime."
  fi
  mv -f "$partial" "$destination"
  log "Verified $(basename "$destination") sha256=$actual"
}

staged_omp="$stage_root/omp"
staged_license="$stage_root/LICENSE"
log "Fetching pinned OMP $omp_version ($arch) for macOS."
download_verified "$release_url/$omp_asset" "$omp_hash" "$staged_omp"
download_verified "$release_url/$license_asset" "$license_hash" "$staged_license"

if [ "$skip_build" -eq 0 ]; then
  command -v "$flutter_cmd" >/dev/null 2>&1 || die "Flutter command not found: $flutter_cmd (use --flutter with its absolute path)"
  # The build uses --no-pub; resolve the checked-in lockfile explicitly so a
  # fresh checkout works without a prior `wok install`/`flutter pub get`.
  log "Resolving locked dependencies: $flutter_cmd pub get --enforce-lockfile"
  (cd "$project_root" && "$flutter_cmd" pub get --enforce-lockfile) || die 'flutter pub get --enforce-lockfile failed; refresh pubspec.lock deliberately before packaging'
  log "Building Flutter macOS release with $flutter_cmd build macos --release --no-pub"
  (cd "$project_root" && "$flutter_cmd" build macos --release --no-pub) || die 'flutter build macos --release failed'
fi

if [ -z "$app_path" ]; then
  product_name=$(sed -n 's/^PRODUCT_NAME[[:space:]]*=[[:space:]]*\(.*\)/\1/p' "$project_root/macos/Runner/Configs/AppInfo.xcconfig" | head -n 1)
  product_name=$(printf '%s' "$product_name" | tr -d '[:space:]')
  [ -n "$product_name" ] || product_name='bot_workspace'
  app_path="$project_root/build/macos/Build/Products/Release/${product_name}.app"
fi
[ -d "$app_path" ] || die "built .app not found: $app_path"

staged_app="$dmg_root/$(basename "$app_path")"
ditto "$app_path" "$staged_app"
omp_dir="$staged_app/Contents/Helpers"
resources="$staged_app/Contents/Resources"
mkdir -p "$omp_dir" "$resources"
cp "$staged_omp" "$omp_dir/omp"
chmod 755 "$omp_dir/omp"
cp "$staged_license" "$resources/omp-LICENSE.txt"
printf 'OMP %s (%s) - %s, entrypoint: %s\n' "$omp_version" "$arch" "$license_name" "$entrypoint" > "$resources/omp-version.txt"
ln -s /Applications "$dmg_root/Applications"
lipo_arch='arm64'
[ "$arch" != 'x64' ] || lipo_arch='x86_64'
command -v lipo >/dev/null 2>&1 || die 'lipo not found; Xcode command line tools are required'
app_exec=$(/usr/libexec/PlistBuddy -c 'Print :CFBundleExecutable' "$staged_app/Contents/Info.plist") || die 'cannot read CFBundleExecutable from the staged .app'
[ -n "$app_exec" ] || die 'empty CFBundleExecutable in the staged .app'
lipo "$staged_app/Contents/MacOS/$app_exec" -verify_arch "$lipo_arch" || die "app binary is not $lipo_arch (requested $arch)"
lipo "$omp_dir/omp" -verify_arch "$lipo_arch" || die "OMP binary is not $lipo_arch (requested $arch)"
log "Verified $lipo_arch slices in the app and OMP binaries."

entitlements_file="$project_root/tool/omp-macos-entitlements.plist"
[ -f "$entitlements_file" ] || die "missing pinned OMP entitlements: $entitlements_file"

sign_nested_code() {
  local identity="$1" item
  # One -depth pass: inner files are signed before their parent bundles, so a
  # later dylib never invalidates an already-signed parent. Only known code is
  # selected; pure resource .bundle trees stay under the parent bundle's seal.
  while IFS= read -r item; do
    [ -n "$item" ] || continue
    if [ "$identity" = '-' ]; then
      codesign --force --sign - "$item" || die "ad-hoc codesign failed for $item"
    else
      codesign --force --timestamp --options runtime --sign "$identity" "$item" || die "codesign failed for $item"
    fi
  done < <(find "$staged_app/Contents" -depth \( -type f \( -name '*.dylib' -o -name '*.node' \) -o -type d \( -name '*.framework' -o -name '*.appex' -o -name '*.plugin' -o -name '*.xpc' \) \) -print)
}

# Sign nested Flutter code inside-out (Apple's recommended order), not with a
# blind `codesign --deep`. Verification is mandatory in both channels.
if [ "$distribution" -eq 1 ]; then
  log 'Signing nested code, OMP and app with the validated Developer ID identity.'
  sign_nested_code "$sign_identity"
  codesign --force --timestamp --options runtime --sign "$sign_identity" \
    --entitlements "$entitlements_file" "$omp_dir/omp" || die 'codesign failed for OMP binary'
  codesign --force --timestamp --options runtime --sign "$sign_identity" "$staged_app" || die 'codesign failed for app bundle'
  codesign --verify --strict "$omp_dir/omp" || die 'codesign verification failed for OMP binary'
else
  log 'Ad-hoc signing nested code and app; the upstream OMP signature is preserved.'
  sign_nested_code '-'
  codesign --force --sign - "$staged_app" || die 'ad-hoc codesign failed for app bundle'
fi
codesign --verify --deep --strict "$staged_app" || die 'codesign verification failed for the staged app'
if [ "$distribution" -eq 1 ]; then
  "$omp_dir/omp" --smoke-test || die 'OMP hardened-runtime smoke test failed under the final signature'
fi

log "Staging .dmg with /Applications shortcut."
hdiutil create -volname 'Bot Workspace' -srcfolder "$dmg_root" -ov -format UDZO "$tmp_dmg" || die 'hdiutil create failed'
[ -s "$tmp_dmg" ] || die 'expected output missing or empty'

if [ "$distribution" -eq 1 ]; then
  codesign --force --timestamp --sign "$sign_identity" "$tmp_dmg" || die 'codesign failed for disk image'
  codesign --verify --strict "$tmp_dmg" || die 'codesign verification failed for disk image'

  notary_report="$private_dir/notarization.plist"
  notary_exit=0
  xcrun notarytool submit "$tmp_dmg" --keychain-profile "$notary_profile" --wait -f plist > "$notary_report" 2>/dev/null || notary_exit=$?
  notary_status=''
  if [ -s "$notary_report" ]; then
    notary_status=$(plutil -extract status raw -o - "$notary_report" 2>/dev/null || true)
  fi
  # notarytool can exit 0 on Invalid; the native plist status is authoritative.
  if [ "$notary_exit" -ne 0 ] || [ "$notary_status" != 'Accepted' ]; then
    die "notarization did not return Accepted (status: ${notary_status:-unavailable}); refusing to staple or publish"
  fi
  log "Notarization status: $notary_status"

  xcrun stapler staple "$tmp_dmg" || die 'stapler staple failed'
  xcrun stapler validate "$tmp_dmg" || die 'stapler validate failed'
  codesign --verify --strict "$tmp_dmg" || die 'codesign verification failed after stapling'

  spctl --assess --type open --context context:primary-signature "$tmp_dmg" >/dev/null 2>&1 || die 'Gatekeeper assessment failed for the disk image'
  spctl --assess --type execute "$staged_app" >/dev/null 2>&1 || die 'Gatekeeper assessment failed for the app bundle'
  log 'Gatekeeper assessments accepted for the disk image and the app bundle.'
fi

# Nothing touched the requested path until every gate above passed.
[ ! -d "$out" ] || die 'the requested .dmg output is a directory'
chmod 0644 "$tmp_dmg" || die 'cannot set output permissions'
mv -f "$tmp_dmg" "$out" || die 'cannot publish the verified output'

log "OK: $out"
if [ "$distribution" -eq 1 ]; then
  log 'Channel: DISTRIBUTION - Developer ID signed, notarized (Accepted) and stapled; suitable for sharing.'
else
  log 'Channel: LOCAL TEST ONLY - not notarized. Supply --distribution with --sign-identity and --notary-profile for distribution.'
fi
log "Installed runtime: <app>/Contents/Helpers/omp (OMP $omp_version, $license_name, $entrypoint)."
