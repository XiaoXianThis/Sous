#!/usr/bin/env bash
# Package the bot-workspace macOS desktop release as a .app inside a .dmg with an
# /Applications shortcut. The pinned OMP asset is downloaded from the upstream release
# and verified against the SHA-256 in omp.lock; there is no PATH or local-install fallback.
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
  DISTRIBUTION PACKAGE: supply --sign-identity (Developer ID Application) plus either
    a stored `xcrun notarytool` keychain profile (--notary-profile / WOK_NOTARY_PROFILE)
    or the credentials in WOK_APPLE_ID / WOK_APP_PASSWORD / WOK_TEAM_ID. Secrets are
    never accepted as arguments to this script. The nested OMP binary and the .app are
    Developer ID signed with the hardened runtime, the .dmg is notarized with --wait
    and stapled. Incomplete notarization inputs are a hard error, never a downgrade.

options:
  --out <path>              .dmg path, or a directory (created if absent) receiving a versioned .dmg name; default: $WOK_OUT, then build/package/BotWorkspace-<version>-<local|dist>.dmg
  --arch arm64|x64          target architecture (default: arm64)
  --app <path>              existing .app to package instead of running Flutter
  --flutter <path>          Flutter command (default: flutter); build uses --no-codesign
  --skip-build              package an existing build output without running Flutter
  --app-version <version>   dmg version (default: version in pubspec.yaml)
  --sign-identity <name>    Developer ID Application identity for codesign
  --notary-profile <name>   notarytool keychain profile name (or WOK_NOTARY_PROFILE)
  --help, -h                print this help and exit

  Notary credentials come only from a keychain profile or environment variables:
  WOK_NOTARY_PROFILE, WOK_APPLE_ID, WOK_APP_PASSWORD (app-specific), WOK_TEAM_ID.
  WOK_SIGN_IDENTITY supplies the Developer ID Application identity on hosted runners.
  There is deliberately no --apple-id / --app-password / --team-id CLI option.

result:
  a .dmg containing Bot Workspace.app (with the pinned OMP at
  Contents/Frameworks/OMP/omp) and a /Applications symlink. The installed app needs
  no Dart, Bun, Flutter, Git or terminal at runtime.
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
sign_identity="${WOK_SIGN_IDENTITY:-}"
notary_profile="${WOK_NOTARY_PROFILE:-}"
apple_id="${WOK_APPLE_ID:-}"
app_password="${WOK_APP_PASSWORD:-}"
team_id="${WOK_TEAM_ID:-}"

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
    --sign-identity) need_arg "$@"; sign_identity="$2"; shift 2 ;;
    --sign-identity=*) sign_identity="${1#*=}"; shift ;;
    --notary-profile) need_arg "$@"; notary_profile="$2"; shift 2 ;;
    --notary-profile=*) notary_profile="${1#*=}"; shift ;;
    --skip-build) skip_build=1; shift ;;
    --help|-h) usage; exit 0 ;;
    *) die "unknown option: $1 (try --help)" ;;
  esac
done

case "$arch" in
  arm64|x64) ;;
  *) die "--arch must be arm64 or x64, got: $arch" ;;
esac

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

distribution=0
if [ -n "$notary_profile" ] || [ -n "$apple_id" ] || [ -n "$app_password" ] || [ -n "$team_id" ]; then
  [ -n "$sign_identity" ] || die 'notarization inputs require --sign-identity (Developer ID Application)'
  if [ -n "$notary_profile" ]; then
    { [ -z "$apple_id" ] && [ -z "$app_password" ] && [ -z "$team_id" ]; } || \
      die 'use either a keychain profile or WOK_APPLE_ID/WOK_APP_PASSWORD/WOK_TEAM_ID, not both'
  else
    { [ -n "$apple_id" ] && [ -n "$app_password" ] && [ -n "$team_id" ]; } || \
      die 'notarization requires WOK_APPLE_ID, WOK_APP_PASSWORD and WOK_TEAM_ID together'
  fi
  distribution=1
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
mkdir -p "$(dirname "$out")"

stage_root="$project_root/build/staging/macos"
# Keep the verified OMP/LICENSE cache across runs; only rebuild the dmg staging tree.
mkdir -p "$stage_root"
rm -rf "$stage_root/dmg"
mkdir -p "$stage_root/dmg"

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
  log "Building Flutter macOS release with $flutter_cmd build macos --release --no-codesign --no-pub"
  (cd "$project_root" && "$flutter_cmd" build macos --release --no-codesign --no-pub) || die 'flutter build macos --release failed'
fi

if [ -z "$app_path" ]; then
  product_name=$(sed -n 's/^PRODUCT_NAME[[:space:]]*=[[:space:]]*\(.*\)/\1/p' "$project_root/macos/Runner/Configs/AppInfo.xcconfig" | head -n 1)
  product_name=$(printf '%s' "$product_name" | tr -d '[:space:]')
  [ -n "$product_name" ] || product_name='bot_workspace'
  app_path="$project_root/build/macos/Build/Products/Release/${product_name}.app"
fi
[ -d "$app_path" ] || die "built .app not found: $app_path"

staged_app="$stage_root/dmg/$(basename "$app_path")"
cp -R "$app_path" "$staged_app"
omp_dir="$staged_app/Contents/Frameworks/OMP"
mkdir -p "$omp_dir"
cp "$staged_omp" "$omp_dir/omp"
chmod 755 "$omp_dir/omp"
cp "$staged_license" "$omp_dir/LICENSE"
printf 'OMP %s (%s) - %s, entrypoint: %s\n' "$omp_version" "$arch" "$license_name" "$entrypoint" > "$omp_dir/OMP_VERSION.txt"
ln -s /Applications "$stage_root/dmg/Applications"
lipo_arch='arm64'
[ "$arch" != 'x64' ] || lipo_arch='x86_64'
command -v lipo >/dev/null 2>&1 || die 'lipo not found; Xcode command line tools are required'
app_exec=$(/usr/libexec/PlistBuddy -c 'Print :CFBundleExecutable' "$staged_app/Contents/Info.plist") || die 'cannot read CFBundleExecutable from the staged .app'
[ -n "$app_exec" ] || die 'empty CFBundleExecutable in the staged .app'
lipo -verify_arch "$lipo_arch" "$staged_app/Contents/MacOS/$app_exec" || die "app binary is not $lipo_arch (requested $arch)"
lipo -verify_arch "$lipo_arch" "$omp_dir/omp" || die "OMP binary is not $lipo_arch (requested $arch)"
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
    case "$item" in "$omp_dir"/*) continue ;; esac
    if [ "$identity" = '-' ]; then
      codesign --force --sign - "$item" || die "ad-hoc codesign failed for $item"
    else
      codesign --force --timestamp --options runtime --sign "$identity" "$item" || die "codesign failed for $item"
    fi
  done < <(find "$staged_app/Contents" -depth \( -type f \( -name '*.dylib' -o -name '*.node' \) -o -type d \( -name '*.framework' -o -name '*.appex' -o -name '*.plugin' -o -name '*.xpc' \) \) -print)
}

# Sign nested Flutter code inside-out (Apple's recommended order), not with a
# blind `codesign --deep`. Verification is mandatory in both channels.
if [ -n "$sign_identity" ]; then
  log "Signing nested code, OMP and app with Developer ID: $sign_identity"
  sign_nested_code "$sign_identity"
  codesign --force --timestamp --options runtime --sign "$sign_identity" \
    --entitlements "$entitlements_file" "$omp_dir/omp" || die 'codesign failed for OMP binary'
  codesign --force --timestamp --options runtime --sign "$sign_identity" "$staged_app" || die 'codesign failed for app bundle'
else
  log 'Ad-hoc signing nested code and app; the upstream OMP signature is preserved.'
  sign_nested_code '-'
  codesign --force --sign - "$staged_app" || die 'ad-hoc codesign failed for app bundle'
fi
codesign --verify --deep --strict "$staged_app" || die 'codesign verification failed for the staged app'
if [ -n "$sign_identity" ]; then
  "$omp_dir/omp" --smoke-test || die 'OMP hardened-runtime smoke test failed under the final signature'
fi

log "Staging .dmg with /Applications shortcut."
rm -f "$out"
hdiutil create -volname 'Bot Workspace' -srcfolder "$stage_root/dmg" -ov -format UDZO "$out" || die 'hdiutil create failed'
[ -s "$out" ] || die "expected output missing or empty: $out"

if [ "$distribution" -eq 1 ]; then
  log 'Submitting distribution artifact to notarytool (waiting for result).'
  if [ -n "$notary_profile" ]; then
    xcrun notarytool submit "$out" --keychain-profile "$notary_profile" --wait || die 'notarytool submit failed'
  else
    xcrun notarytool submit "$out" --apple-id "$apple_id" --password "$app_password" --team-id "$team_id" --wait || die 'notarytool submit failed'
  fi
  xcrun stapler staple "$out" || die 'stapler staple failed'
  xcrun stapler validate "$out" || die 'stapler validate failed'
fi

log "OK: $out"
if [ "$distribution" -eq 1 ]; then
  log 'Channel: DISTRIBUTION - Developer ID signed, notarized and stapled; suitable for sharing.'
else
  log 'Channel: LOCAL TEST ONLY - not Developer ID signed or notarized; Gatekeeper will block or quarantine it on other Macs. Supply --sign-identity plus a keychain profile or WOK_* notary credentials for a distribution package.'
fi
log "Installed runtime: <app>/Contents/Frameworks/OMP/omp (OMP $omp_version, $license_name, $entrypoint)."
