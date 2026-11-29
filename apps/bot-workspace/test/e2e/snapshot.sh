#!/usr/bin/env bash
# bot-workspace manual GUI E2E: no-Git directory snapshot / compare / check helper (macOS).
# Never calls git. Manifest lines: "<posix-relpath>\t<F|D|R>\t<64-hex>" sorted by path (LC_ALL=C).
# Usage (same positional CLI as snapshot.ps1):
#   bash snapshot.sh snapshot <dir> <manifest> [--dirs] [--all]
#   bash snapshot.sh compare <a> <b> [<expect>]
#   bash snapshot.sh check <expect> <dir>
set -euo pipefail
export LC_ALL=C

HEADER='# bw-e2e-snapshot-v1'
ZERO=0000000000000000000000000000000000000000000000000000000000000000
TAB=$'\t'

die() { printf 'error: %s\n' "$*" >&2; exit 2; }

noise() {
  case "$1" in
    .DS_Store|.ds_store|Thumbs.db|thumbs.db|desktop.ini|DESKTOP.INI|Desktop.ini) return 0 ;;
  esac
  return 1
}

# Writes <relpath>\t<TYPE>\t<hash> records for dir; refuses symlinks (no follow).
snapshot_file() {
  local root="$1" out="$2" want_dirs="$3" want_all="$4" tmp p rel h oldpwd
  root="$(cd "$root" && pwd -P)" || die "not a directory: $root"
  tmp="$(mktemp)"
  oldpwd="$PWD"
  cd "$root" || die "cannot enter: $root"
  if [ "$want_dirs" -eq 1 ]; then printf '.%sD%s%s\n' "$TAB" "$TAB" "$ZERO" >> "$tmp"; fi
  while IFS= read -r -d '' p; do
    rel="${p#./}"
    [ -n "$rel" ] || continue
    if [ "$want_all" -eq 0 ] && noise "$rel"; then continue; fi
    if [ -L "$p" ]; then die "symlink not supported (refuse to follow): $rel"; fi
    if [ -d "$p" ]; then
      if [ "$want_dirs" -eq 1 ]; then printf '%s%sD%s%s\n' "$rel" "$TAB" "$TAB" "$ZERO" >> "$tmp"; fi
    elif [ -f "$p" ]; then
      h="$(shasum -a 256 "$p" | awk '{print $1}')"
      printf '%s%sF%s%s\n' "$rel" "$TAB" "$TAB" "$h" >> "$tmp"
    else
      die "unsupported entry: $rel"
    fi
  done < <(find . -mindepth 1 -print0)
  cd "$oldpwd" || die "cannot restore working directory"
  {
    printf '%s\n' "$HEADER"
    LC_ALL=C sort -t "$TAB" -k1,1 "$tmp"
  } > "$out"
  rm -f "$tmp"
}

cmd_snapshot() {
  local dir='' out='' want_dirs=0 want_all=0 pos=0 root out_dir
  while [ $# -gt 0 ]; do
    case "$1" in
      --dirs) want_dirs=1; shift ;;
      --all) want_all=1; shift ;;
      -*) die "snapshot: unknown option $1" ;;
      *) if [ "$pos" -eq 0 ]; then dir="$1"; elif [ "$pos" -eq 1 ]; then out="$1"; else die 'snapshot: too many args'; fi; pos=$((pos + 1)); shift ;;
    esac
  done
  [ -n "$dir" ] && [ -d "$dir" ] || die "snapshot: not a directory: $dir"
  [ -n "$out" ] || die 'snapshot: missing <manifest>'
  root="$(cd "$dir" && pwd -P)"
  out_dir="$(cd "$(dirname "$out")" && pwd -P)" || die "snapshot: output directory missing: $(dirname "$out")"
  case "$out_dir/" in "$root"/*) die 'snapshot: manifest must be outside target dir' ;; esac
  snapshot_file "$root" "$out" "$want_dirs" "$want_all"
  printf 'snapshot: %s (%s entries)\n' "$out" "$(grep -c -v '^#' "$out" || true)"
}

cmd_compare() {
  local a='' b='' out='' pos=0 diff_tmp exp_tmp diffs=0
  while [ $# -gt 0 ]; do
    case "$1" in
      -*) die "compare: unknown option $1" ;;
      *) if [ "$pos" -eq 0 ]; then a="$1"; elif [ "$pos" -eq 1 ]; then b="$1"; elif [ "$pos" -eq 2 ]; then out="$1"; else die 'compare: too many args'; fi; pos=$((pos + 1)); shift ;;
    esac
  done
  [ -f "$a" ] || die "compare: missing manifest: $a"
  [ -f "$b" ] || die "compare: missing manifest: $b"
  diff_tmp="$(mktemp)"; exp_tmp="$(mktemp)"
  awk -F'\t' -v df="$diff_tmp" -v ef="$exp_tmp" '
    function skip(l) { return (l == "" || substr(l,1,1) == "#") }
    FNR == NR { if (!skip($0) && NF >= 3) A[$1] = $2 SUBSEP $3; next }
    skip($0) || NF < 3 { next }
    {
      p = $1; v = $2 SUBSEP $3
      if (!(p in A)) {
        print p "\tADDED\t" $2 "\t" $3 > df
        print p "\t" $2 "\t" $3 > ef
        next
      }
      if (A[p] != v) {
        print p "\tCHANGED\t" $2 "\t" $3 > df
        print p "\t" $2 "\t" $3 > ef
        seen[p] = 1
        next
      }
      seen[p] = 1
    }
    END {
      for (p in A) if (!(p in seen)) {
        split(A[p], x, SUBSEP)
        print p "\tREMOVED\tR\t" x[2] > df
        print p "\tR\t" x[2] > ef
      }
    }
  ' "$a" "$b"
  if [ -s "$diff_tmp" ]; then
    diffs="$(wc -l < "$diff_tmp" | tr -d ' ')"
    LC_ALL=C sort -t "$TAB" -k1,1 "$diff_tmp" | while IFS="$TAB" read -r p kind t h; do
      printf '%s  %s\n' "$kind" "$p"
    done
  fi
  if [ -n "$out" ]; then
    { printf '%s\n' "$HEADER"; LC_ALL=C sort -t "$TAB" -k1,1 "$exp_tmp"; } > "$out"
  fi
  rm -f "$diff_tmp" "$exp_tmp"
  if [ "$diffs" -eq 0 ]; then printf 'PASS: manifests identical\n'; exit 0; fi
  printf 'FAIL: %s differing path(s)\n' "$diffs"
  exit 1
}

cmd_check() {
  local expect='' dir='' root cur fail_tmp fails=0 pos=0
  while [ $# -gt 0 ]; do
    case "$1" in
      -*) die "check: unknown option $1" ;;
      *) if [ "$pos" -eq 0 ]; then expect="$1"; elif [ "$pos" -eq 1 ]; then dir="$1"; else die 'check: too many args'; fi; pos=$((pos + 1)); shift ;;
    esac
  done
  [ -n "$expect" ] || die 'check: missing <expect>'
  [ -n "$dir" ] || die 'check: missing <dir>'
  [ -f "$expect" ] || die "check: missing expect manifest: $expect"
  [ -n "$dir" ] && [ -d "$dir" ] || die "check: not a directory: $dir"
  root="$(cd "$dir" && pwd -P)"
  cur="$(mktemp)"; fail_tmp="$(mktemp)"
  snapshot_file "$root" "$cur" 1 0
  awk -F'\t' -v f="$fail_tmp" '
    { sub(/\r$/, "") }
    FNR == NR {
      if (substr($0,1,1) == "#") next
      if (NF >= 3) cur[$1] = $2 SUBSEP $3
      next
    }
    substr($0,1,1) == "#" || NF < 3 { next }
    {
      p = $1; t = $2; h = $3
      if (t == "R") { if (p in cur) print p "\tpresent (expected removed)" > f; next }
      if (!(p in cur)) { print p "\tmissing" > f; next }
      split(cur[p], x, SUBSEP)
      if (x[1] != t || x[2] != h) print p "\tmismatch: " x[1] "/" substr(x[2],1,12) " -> " t "/" substr(h,1,12) > f
    }
  ' "$cur" "$expect"
  if [ -s "$fail_tmp" ]; then
    fails="$(wc -l < "$fail_tmp" | tr -d ' ')"
    LC_ALL=C sort -t "$TAB" -k1,1 "$fail_tmp" | while IFS="$TAB" read -r p why; do
      printf 'FAIL  %s: %s\n' "$p" "$why"
    done
  fi
  rm -f "$cur" "$fail_tmp"
  if [ "$fails" -eq 0 ]; then printf 'PASS: all expected entries verified\n'; exit 0; fi
  printf 'FAIL: %s expected entry(s) not satisfied\n' "$fails"
  exit 1
}

if [ $# -eq 0 ]; then die 'usage: snapshot.sh <snapshot|compare|check> ... (see README.md)'; fi
cmd="$1"; shift
case "$cmd" in
  snapshot) cmd_snapshot "$@" ;;
  compare) cmd_compare "$@" ;;
  check) cmd_check "$@" ;;
  *) die "unknown command: $cmd" ;;
esac
