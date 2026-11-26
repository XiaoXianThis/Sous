//go:build cgo && ((darwin && arm64) || (linux && arm64 && sous_linux_worker))

package localrun

// Written by guest-image/build.sh: the helper image's manifest digest.
const helperDigest = "sha256:e087699924ffcd897298842d7be672e4c3ce76a93488bdce6d06f80549c13256"
