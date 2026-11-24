//go:build cgo && ((darwin && arm64) || (linux && arm64 && sous_linux_worker))

package localrun

// Written by guest-image/build.sh: the helper image's manifest digest.
const helperDigest = "sha256:11aafc6d696f8339f467331519e68d5a2a30cf57c6e5e57441ef1ca4430ad807"
