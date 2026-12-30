#!/usr/bin/env bash
# fetchprice.sh DIR: Octane with the JIT on this machine, the tree as it is
# against the tree without the commit that has placed code wait for every
# thread (docs/instruction-sync.md), five rounds in turns, in DIR, at every
# CPU and beside two goroutines that spin. It prints each side's medians and
# their ratio. For one run on a macOS runner; it goes again after.
set -euo pipefail
dir=$1
mkdir -p "$dir"
commit=$(git log -1 --format=%H --grep '^jit: code waits for every core to drop what it fetched before it$')
[ -n "$commit" ] || { echo "the commit is not in this checkout's history"; exit 1; }
git worktree add -q --detach "$dir/base" HEAD
git -C "$dir/base" -c user.name=ci -c user.email=ci@localhost revert --no-edit "$commit" >/dev/null
go build -tags quickjs_jit -o "$dir/tip.bin" ./internal/cmd/v8bench
(cd "$dir/base" && go build -tags quickjs_jit -o "$dir/base.bin" ./internal/cmd/v8bench)
git worktree remove --force "$dir/base"
[ -e "$dir/octane/base.js" ] || "$dir/tip.bin" -bench octane -dir "$dir/octane" -fetch -mode fixed -n 1 >/dev/null
for spin in 0 2; do
  : >"$dir/base.txt"
  : >"$dir/tip.txt"
  for round in 1 2 3 4 5; do
    order="base tip"
    [ $((round % 2)) = 1 ] || order="tip base"
    for side in $order; do
      "$dir/$side.bin" -jit -bench octane -dir "$dir/octane" -mode fixed -n 1 -spin $spin |
        awk '$1 == "TOTAL" { print $2 }' >>"$dir/$side.txt"
    done
  done
  base=$(sort -n "$dir/base.txt" | sed -n 3p)
  tip=$(sort -n "$dir/tip.txt" | sed -n 3p)
  echo "spinning goroutines $spin: base $(paste -sd' ' "$dir/base.txt"); tip $(paste -sd' ' "$dir/tip.txt")"
  awk -v b="$base" -v t="$tip" -v s="$spin" 'BEGIN { printf "spinning goroutines %d: medians %.1f and %.1f ms, tip/base %.3f\n", s, b, t, t / b }'
done
