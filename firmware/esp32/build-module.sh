#!/usr/bin/env bash
# Builds firmware/esp32/core.wasm with TinyGo, on Linux, or on Windows in Git Bash.
#
# TinyGo 0.41 supports Go up to 1.26, and access-control's go.mod says 1.27.
# So this copies the packages the module needs into a temp folder whose
# go.mod says 1.26, and builds there. Once TinyGo supports Go 1.27, only the
# tinygo command is needed.
#
# Needs, besides TinyGo (on Windows: winget install tinygo-org.tinygo):
#   Go 1.26 next to your main Go, or GO126_ROOT saying where it is:
#     go install golang.org/dl/go1.26.12@latest; go1.26.12 download
#   wasm-opt, from a Binaryen release unpacked to ~/sdk/binaryen, or WASM_OPT:
#     https://github.com/WebAssembly/binaryen/releases
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
out=$here/core.wasm

# Every package the module imports from this repo. A new import that is not
# here fails the build, which is the cue to add it.
packages="internal/board internal/core internal/logstore internal/policy internal/policykv
    internal/statuskv internal/report internal/subjects spike/wamr/events firmware/esp32/module"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
for dir in $packages; do
    mkdir -p "$tmp/$(dirname "$dir")"
    cp -r "$root/$dir" "$tmp/$dir"
done
printf 'module github.com/stone-age-io/access-control\n\ngo 1.26\n' > "$tmp/go.mod"

export PATH="${GO126_ROOT:-$HOME/sdk/go1.26.12}/bin:$PATH"
export GOTOOLCHAIN=local
export WASMOPT="${WASM_OPT:-$HOME/sdk/binaryen/bin/wasm-opt}"

# -gc=precise: half the live heap of the default conservative collector, at
# 2-3x the cost per put. Memory is what runs out on the board.
# 4 MB from the start: room for the second index a compaction builds.
# Growing later would need the old and new memory at once, and the board's
# PSRAM has no room for both.
cd "$tmp"
tinygo build -o "$out" -target=wasm-unknown -no-debug -gc=precise \
    "-ldflags=-extldflags=--initial-memory=4194304" ./firmware/esp32/module
echo "built $out: $(($(wc -c < "$out") / 1024)) KB"
