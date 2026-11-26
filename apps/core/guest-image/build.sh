#!/bin/sh
# Build the helper image into an OCI archive and write its pin.
# Usage: sh guest-image/build.sh <out-dir> [arm64|amd64]
# Output: <out-dir>/image.tar (OCI layout) and <out-dir>/image.json
#         ({"ref": "...", "digest": "sha256:...", "size": N}).
set -eu
out=${1:?usage: build.sh <out-dir> [arch]}
arch=${2:-arm64}
here=$(cd "$(dirname "$0")" && pwd)
ref=${SOUS_GUEST_IMAGE_REF:-ghcr.io/xiaoxianthis/sous-helper}
context=$(mktemp -d)
trap 'rm -rf "$context"' EXIT
trap 'exit 1' HUP INT TERM
cp "$here/Dockerfile" "$context/"
(cd "$here/.." && go run ./guest-image) > "$context/install-codex.sh"
mkdir -p "$out"
docker buildx build --platform "linux/$arch" \
  --provenance=false --sbom=false \
  --output "type=oci,dest=$out/image.tar,oci-mediatypes=true,compression=gzip" \
  "$context"
# The index lists one platform manifest; that manifest digest is the pin.
digest=$(tar -xOf "$out/image.tar" index.json | python3 -c 'import json,sys; m=json.load(sys.stdin)["manifests"]; print(m[0]["digest"])')
size=$(wc -c < "$out/image.tar" | tr -d ' ')
printf '{"ref":"%s","digest":"%s","size":%s}\n' "$ref" "$digest" "$size" > "$out/image.json"
cat "$out/image.json"
# Pin the manifest in the runner: the archive is accepted only if it matches.
if [ "${SOUS_GUEST_IMAGE_PIN:-1}" = 1 ]; then
  cat > "$here/../internal/localrun/helper-pin_$arch.go" <<PIN
//go:build cgo && ((darwin && arm64) || (linux && $arch && sous_linux_worker))

package localrun

// Written by guest-image/build.sh: the helper image's manifest digest.
const helperDigest = "$digest"
PIN
  gofmt -w "$here/../internal/localrun/helper-pin_$arch.go"
fi
