#!/usr/bin/env bash
# Runs the real SharedFS plugin against a private, disposable root. Node mount
# checks run only when the caller passes -node; the script never invokes sudo.
set -euo pipefail

PLUGIN=${PLUGIN:-bin/bard-plugin-sharedfs}
TOOL=${TOOL:-bin/bard-plugin-conformance}
node_args=()
case ${1:-} in
  "") ;;
  -node) node_args=(-node) ;;
  *) echo "usage: $0 [-node]" >&2; exit 2 ;;
esac
[[ -x $PLUGIN ]] || { echo "plugin not executable: $PLUGIN" >&2; exit 1; }
[[ -x $TOOL ]] || { echo "conformance tool not executable: $TOOL" >&2; exit 1; }

umask 077
work=$(mktemp -d "${TMPDIR:-/tmp}/bard-sharedfs.XXXXXXXX")
[[ -n $work ]] || { echo "mktemp returned an empty path" >&2; exit 1; }
root=$work/root
staging=$work/staging
socket=$work/sharedfs.sock
pid=

cleanup() {
  local rc=$?
  trap - EXIT INT TERM
  set +e
  if [[ -n $pid ]] && kill -0 "$pid" 2>/dev/null; then
    kill "$pid" || rc=1
    wait "$pid" || rc=1
  fi

  if [[ -d $root ]]; then
    for path in "$root/.bard-data" "$root/.bard-meta"; do
      if [[ -d $path ]] && [[ ! -L $path ]]; then
        rmdir "$path" || rc=1
      fi
    done
    local unexpected=
    unexpected=$(find "$root" -mindepth 1 -maxdepth 1 ! -name .bard-instance -print)
    if [[ -n $unexpected ]]; then
      echo "SharedFS conformance left unexpected root entries:" >&2
      printf '%s\n' "$unexpected" >&2
      rc=1
    fi
    if [[ ! -f $root/.bard-instance ]] || [[ -L $root/.bard-instance ]] ||
       [[ $(wc -c <"$root/.bard-instance" 2>/dev/null) != 12 ]] ||
       [[ $(cat "$root/.bard-instance" 2>/dev/null) != conformance ]]; then
      echo "SharedFS conformance marker was removed, replaced, or changed" >&2
      rc=1
    else
      rm -f "$root/.bard-instance" || rc=1
    fi
  fi

  rm -f "$socket" || rc=1
  for path in "$staging/target" "$staging/staging" "$staging" "$root" "$work"; do
    if [[ -d $path ]]; then
      rmdir "$path" || rc=1
    fi
  done
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

mkdir "$root" "$staging"
printf 'conformance\n' >"$root/.bard-instance"

"$PLUGIN" --socket="$socket" --instance=conformance --root="$root" &
pid=$!
for _ in {1..100}; do
  [[ -S $socket ]] && break
  kill -0 "$pid" 2>/dev/null || { echo "SharedFS plugin exited before serving" >&2; exit 1; }
  sleep 0.05
done
[[ -S $socket ]] || { echo "timed out waiting for SharedFS socket" >&2; exit 1; }

"$TOOL" -instance conformance -fstype sharedfs \
  -staging-dir "$staging" "${node_args[@]}" "$socket"
