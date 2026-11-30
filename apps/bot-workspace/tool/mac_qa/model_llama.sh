#!/usr/bin/env bash
# Source from run.sh. The caller owns the server PID and checks HTTP readiness
# before inference; sourcing this file does not start anything.
#
# Pinned provenance (validated against official APIs 2026-11-30):
#   Server: llama.cpp release b11132, published 2026-09-23.
#     https://api.github.com/repos/ggml-org/llama.cpp/releases/tags/b11132
#     asset llama-b11132-bin-macos-arm64.tar.gz, 11199982 bytes.
#     SHA-256 below was computed from that exact official release asset; GitHub
#     does not publish per-asset checksums, so the tag + size + hash pin it.
#     Flag semantics: https://github.com/ggml-org/llama.cpp/blob/b11132/tools/server/README.md
#     (--host, --port, --alias, --ctx-size, --parallel, --n-gpu-layers, --jinja,
#      --metrics, --reasoning off, --chat-template-kwargs all documented there).
#   Model: ggml-org/Qwen3-1.7B-GGUF @ daeb8e2d528a760970442092f6bf1e55c3b659eb,
#     file Qwen3-1.7B-Q4_K_M.gguf, 1282439264 bytes, LFS sha256 from
#     https://huggingface.co/api/models/ggml-org/Qwen3-1.7B-GGUF?blobs=true
#     (the Qwen org's own Qwen3-1.7B-GGUF publishes only Q8_0, so the Q4_K_M
#      conversion comes from the official llama.cpp (ggml-org) repository).
#   Served OpenAI-API model id / OMP alias: llama-qa/qwen3-1.7b -> qwen3-1.7b.

LLAMA_RELEASE_TAG='b11132'
LLAMA_BUNDLE_DIR='llama-b11132'
LLAMA_ARCHIVE_NAME='llama-b11132-bin-macos-arm64.tar.gz'
LLAMA_ARCHIVE_URL='https://github.com/ggml-org/llama.cpp/releases/download/b11132/llama-b11132-bin-macos-arm64.tar.gz'
LLAMA_ARCHIVE_SHA256='ef3d55c2d587abf31e0709906f0bef3211f57e30c5b9e59c0887b5e3d3d98b52'
LLAMA_ARCHIVE_BYTES='11199982'

LLAMA_GGUF_REPO='ggml-org/Qwen3-1.7B-GGUF'
LLAMA_GGUF_REVISION='daeb8e2d528a760970442092f6bf1e55c3b659eb'
LLAMA_GGUF_FILE='Qwen3-1.7B-Q4_K_M.gguf'
LLAMA_GGUF_URL='https://huggingface.co/ggml-org/Qwen3-1.7B-GGUF/resolve/daeb8e2d528a760970442092f6bf1e55c3b659eb/Qwen3-1.7B-Q4_K_M.gguf'
LLAMA_GGUF_SHA256='d2387ca2dbfee2ffabce7120d3770dadca0b293052bc2f0e138fdc940d9bc7b5'
LLAMA_GGUF_BYTES='1282439264'

LLAMA_MODEL_ALIAS='qwen3-1.7b'
LLAMA_HOST='127.0.0.1'
LLAMA_PORT='11434'
LLAMA_CTX='8192'
LLAMA_PARALLEL='1'

# Global written by start_llama for the caller to own/reap.
llama_pid=''

llama_metadata() {
  printf 'provider=llama-qa\n'
  printf 'model=%s\n' "$LLAMA_MODEL_ALIAS"
  printf 'backend=llama.cpp\n'
  printf 'release_tag=%s\n' "$LLAMA_RELEASE_TAG"
  printf 'archive_url=%s\n' "$LLAMA_ARCHIVE_URL"
  printf 'archive_sha256=%s\n' "$LLAMA_ARCHIVE_SHA256"
  printf 'gguf_repo=%s\n' "$LLAMA_GGUF_REPO"
  printf 'gguf_revision=%s\n' "$LLAMA_GGUF_REVISION"
  printf 'gguf_file=%s\n' "$LLAMA_GGUF_FILE"
  printf 'gguf_url=%s\n' "$LLAMA_GGUF_URL"
  printf 'gguf_sha256=%s\n' "$LLAMA_GGUF_SHA256"
  printf 'host=%s\n' "$LLAMA_HOST"
  printf 'port=%s\n' "$LLAMA_PORT"
  printf 'context=%s\n' "$LLAMA_CTX"
  printf 'parallel=%s\n' "$LLAMA_PARALLEL"
}

llama_diag() {
  local reason=$1 detail=${2-}
  {
    printf 'llama-server startup failed: %s\n' "$reason"
    if [[ -n $detail ]]; then
      printf 'detail: %s\n' "$detail"
    fi
    printf 'pinned: release=%s archive_sha256=%s\n' "$LLAMA_RELEASE_TAG" "$LLAMA_ARCHIVE_SHA256"
    printf 'pinned: repo=%s revision=%s file=%s sha256=%s\n' \
      "$LLAMA_GGUF_REPO" "$LLAMA_GGUF_REVISION" "$LLAMA_GGUF_FILE" "$LLAMA_GGUF_SHA256"
  } >&2
}

llama_size() {
  local file=$1
  stat -f%z "$file" 2>/dev/null || stat -c%s "$file" 2>/dev/null
}

llama_sha256() {
  local file=$1
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file" | awk '{print $1}'
  else
    sha256sum "$file" | awk '{print $1}'
  fi
}

# Fetch without credentials over HTTPS and require exact size and SHA-256.
# Return codes: 0 ok, 1 transport, 2 size mismatch, 3 no hash tool, 4 hash mismatch.
llama_fetch() {
  local url=$1 dest=$2 sha=$3 bytes=$4 label=$5
  if [[ -f $dest ]] && [[ $(llama_size "$dest" 2>/dev/null) == "$bytes" ]] &&
     [[ $(llama_sha256 "$dest" 2>/dev/null) == "$sha" ]]; then
    return 0
  fi
  local tmp="$dest.part.$$"
  rm -f "$tmp"
  if ! curl --disable --fail --location --silent --show-error --retry 3 \
       --proto '=https' --proto-redir '=https' --connect-timeout 20 \
       --max-time 300 --retry-max-time 300 --output "$tmp" "$url"; then
    printf '%s download failed\n' "$label" >&2
    rm -f "$tmp"
    return 1
  fi
  if [[ $(llama_size "$tmp" 2>/dev/null) != "$bytes" ]]; then
    printf '%s size mismatch\n' "$label" >&2
    rm -f "$tmp"
    return 2
  fi
  local actual
  actual=$(llama_sha256 "$tmp") || { rm -f "$tmp"; return 3; }
  if [[ $actual != "$sha" ]]; then
    printf '%s sha256 mismatch: got %s, expected %s\n' "$label" "$actual" "$sha" >&2
    rm -f "$tmp"
    return 4
  fi
  mv -f "$tmp" "$dest"
}

# Extract only the pinned bundle layout; reject absolute or '..' members.
llama_extract() {
  local archive=$1 bindir=$2
  mkdir -p "$bindir"
  if tar -tzf "$archive" | grep -Eq '(^/|(^|/)\.\.(/|$))'; then
    return 1
  fi
  tar -xzf "$archive" -C "$bindir" || return 2
  local server="$bindir/$LLAMA_BUNDLE_DIR/llama-server"
  [[ -x $server ]] || return 3
  printf '%s\n' "$server"
}

start_llama() {
  local work=${1-}
  llama_pid=''
  if [[ -z $work || ! -d $work ]]; then
    llama_diag 'invalid_work_directory'
    return 1
  fi
  local home="$work/home" runtime="$work/llama"
  mkdir -p "$home" "$runtime"
  local log="$home/llama.log"

  local archive="$runtime/$LLAMA_ARCHIVE_NAME" model="$runtime/$LLAMA_GGUF_FILE" server
  if ! llama_fetch "$LLAMA_ARCHIVE_URL" "$archive" \
       "$LLAMA_ARCHIVE_SHA256" "$LLAMA_ARCHIVE_BYTES" 'llama.cpp release archive'; then
    llama_diag 'archive_integrity'
    return 1
  fi
  if ! server=$(llama_extract "$archive" "$runtime"); then
    llama_diag 'archive_extraction'
    return 1
  fi
  if ! lipo "$server" -verify_arch arm64 >/dev/null 2>&1; then
    llama_diag 'server_not_arm64'
    return 1
  fi
  if ! llama_fetch "$LLAMA_GGUF_URL" "$model" \
       "$LLAMA_GGUF_SHA256" "$LLAMA_GGUF_BYTES" 'Qwen3 GGUF'; then
    llama_diag 'gguf_integrity'
    return 1
  fi

  : > "$log"
  HOME="$home" nohup "$server" \
    --host "$LLAMA_HOST" \
    --port "$LLAMA_PORT" \
    --model "$model" \
    --alias "$LLAMA_MODEL_ALIAS" \
    --ctx-size "$LLAMA_CTX" \
    --parallel "$LLAMA_PARALLEL" \
    --n-gpu-layers auto \
    --jinja \
    --metrics \
    --no-webui \
    --reasoning off \
    --chat-template-kwargs '{"enable_thinking": false}' \
    >> "$log" 2>&1 &
  llama_pid=$!
  return 0
}

