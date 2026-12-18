#!/usr/bin/env bash
# Disposable host test. No cluster, existing filesystem or device argument.
# Run from the repo root after building both binaries into bin/.
set -euo pipefail
if [[ $EUID != 0 ]]; then
  echo 'Run as root (mount and Btrfs quota operations)' >&2
  exit 1
fi
if [[ ${1:-} != --private ]]; then
  exec unshare --mount --propagation private bash "$0" --private
fi
for cmd in mkfs.btrfs btrfs jq curl bin/bard-plugin-{btrfs,conformance}; do
  command -v "$cmd" >/dev/null || { echo "missing $cmd" >&2; exit 1; }
done
work=$(mktemp -d /tmp/bard-btrfs.XXXXXXXX)
root=$work/fs
socket=$work/btrfs.sock
pid=
cleanup() {
  local rc=$?
  trap - EXIT
  if [[ -n $pid ]]; then
    if kill -0 "$pid" 2>/dev/null; then kill "$pid"; fi
    wait "$pid" || rc=1
  fi
  for path in target staging fs; do
    if mountpoint -q "$work/$path"; then umount "$work/$path" || rc=1; fi
    if [[ -d $work/$path ]]; then rmdir "$work/$path" || rc=1; fi
  done
  rm -f "$socket" "$work/disk.img" "$work/quota.err"
  rmdir "$work" || rc=1
  exit "$rc"
}
trap cleanup EXIT
mkdir "$root"
truncate -s 256M "$work/disk.img"
mkfs.btrfs -q -K "$work/disk.img"
mount -o loop "$work/disk.img" "$root"
btrfs quota enable "$root"
btrfs quota rescan -W "$root"
bin/bard-plugin-btrfs --socket="$socket" --instance=test --root="$root" &
pid=$!
for _ in {1..100}; do
  if [[ -S $socket ]]; then break; fi
  kill -0 "$pid"
  sleep 0.05
done
bin/bard-plugin-conformance -instance test -node -fstype btrfs -staging-dir "$work" "$socket"

call() {
  curl --fail-with-body -sS --max-time 20 --unix-socket "$socket" \
    -H 'Content-Type: application/json' -d "$2" "http://localhost/$1"
}
ref() { jq -ce '{instance:"test",name:(.name // error("missing name"))}'; }
stage() {
  call node/stage "{\"volume\":$1,\"stagingPath\":\"$work/staging\"}"
  call node/publish "{\"volume\":$1,\"stagingPath\":\"$work/staging\",\"targetPath\":\"$work/target\",\"readonly\":$2}"
}
unstage() {
  call node/unpublish "{\"volume\":$1,\"targetPath\":\"$work/target\"}"
  call node/unstage "{\"volume\":$1,\"stagingPath\":\"$work/staging\"}"
}

vol=$(call volume/create '{"instance":"test","name":"proof","capacityBytes":4194304}' | ref)
stage "$vol" false
echo before >"$work/target/proof"
snap=$(call snapshot/create "{\"name\":\"cut\",\"sourceVolume\":$vol}" | ref)
btrfs property get -t subvol "$root/$(jq -r .name <<<"$snap")/data" ro | grep -Fx ro=true
echo after >"$work/target/proof"
if LC_ALL=C dd if=/dev/zero of="$work/target/large" bs=1M count=6 conv=fsync 2>"$work/quota.err"; then
  echo 'write exceeded quota' >&2
  exit 1
fi
grep -F 'Disk quota exceeded' "$work/quota.err"
call volume/expand "{\"volume\":$vol,\"newSizeBytes\":16777216}"
dd if=/dev/zero of="$work/target/large" bs=1M count=6 conv=fsync status=none
unstage "$vol"
copy=$(call volume/create "{\"instance\":\"test\",\"name\":\"copy\",\"sourceSnapshot\":$snap}" | ref)
clone=$(call volume/create "{\"instance\":\"test\",\"name\":\"clone\",\"sourceVolume\":$vol}" | ref)
call snapshot/delete "{\"snapshot\":$snap}"
call volume/delete "{\"volume\":$vol}"
stage "$copy" true
grep -Fx before "$work/target/proof"
findmnt -n -o VFS-OPTIONS --mountpoint "$work/target" | grep -w ro
unstage "$copy"
stage "$clone" false
grep -Fx after "$work/target/proof"
unstage "$clone"
call volume/delete "{\"volume\":$copy}"
call volume/delete "{\"volume\":$clone}"
test -z "$(find "$root" -mindepth 1 -maxdepth 1 -print -quit)"
echo 'Btrfs quota, online expansion, point-in-time restore, read-only publish, clone and cleanup passed'
