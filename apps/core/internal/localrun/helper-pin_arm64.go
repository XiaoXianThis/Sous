//go:build cgo && ((darwin && arm64) || (linux && arm64 && sous_linux_worker))

package localrun

// Written by guest-image/build.sh: the helper image's manifest digest.
const helperDigest = "sha256:3a45cd13016deba083208f93c981d101ac1e57ad409b3d407ff8c19244183b32"
