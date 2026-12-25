# Builds spike/wamr/core.wasm with TinyGo. Runs on Windows, and on Linux under
# pwsh, which is how CI's conformance job runs it.
#
# TinyGo 0.41 supports Go up to 1.26, and access-control's go.mod says 1.27.
# So this copies the packages the module needs into a temp folder whose
# go.mod says 1.26, and builds there. Delete this script, and use the one-line
# tinygo command in README.md, once TinyGo supports Go 1.27.
#
# Needs, besides TinyGo (winget install tinygo-org.tinygo):
#   Go 1.26 next to your main Go:
#     go install golang.org/dl/go1.26.12@latest; go1.26.12 download
#   wasm-opt, from a Binaryen release unpacked to ~/sdk/binaryen:
#     https://github.com/WebAssembly/binaryen/releases
param(
    [string]$GoRoot = (Join-Path $HOME "sdk/go1.26.12"),
    [string]$WasmOpt = (Join-Path $HOME "sdk/binaryen/bin/wasm-opt$(if ($IsWindows) { '.exe' })")
)

$ErrorActionPreference = "Stop"
$root = (Resolve-Path (Join-Path $PSScriptRoot "../..")).Path
$tmp = Join-Path ([IO.Path]::GetTempPath()) "wamr-core-build"
$out = Join-Path $PSScriptRoot "core.wasm"

# Every package the module imports from this repo. A new import that is not
# here fails the build, which is the cue to add it.
$packages = "internal/core", "internal/core/osdp", "internal/core/osdp/wire", "internal/policy", "internal/policykv", "internal/statuskv",
    "spike/wamr/events", "spike/wamr/logstore", "spike/wamr/wasm"

Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
foreach ($dir in $packages) {
    New-Item -ItemType Directory -Force (Split-Path (Join-Path $tmp $dir)) | Out-Null
    Copy-Item -Recurse (Join-Path $root $dir) (Join-Path $tmp $dir)
}
Set-Content (Join-Path $tmp "go.mod") "module github.com/stone-age-io/access-control`n`ngo 1.26`n"

$saved = $env:PATH, $env:GOTOOLCHAIN, $env:WASMOPT
$env:PATH = (Join-Path $GoRoot "bin") + [IO.Path]::PathSeparator + $env:PATH
$env:GOTOOLCHAIN = "local"
$env:WASMOPT = $WasmOpt
Push-Location $tmp
try {
    # -gc=precise: half the live heap of the default conservative collector, at
    # 2-3x the cost per put. Memory is what runs out on the board.
    # 4 MB from the start: room for the second index a compaction builds.
    # Growing later would need the old and new memory at once, and the board's
    # PSRAM has no room for both.
    tinygo build -o $out -target=wasm-unknown -no-debug -gc=precise "-ldflags=-extldflags=--initial-memory=4194304" ./spike/wamr/wasm
    if ($LASTEXITCODE -ne 0) { throw "tinygo build failed" }
} finally {
    Pop-Location
    $env:PATH, $env:GOTOOLCHAIN, $env:WASMOPT = $saved
}
"built ${out}: $([int]((Get-Item $out).Length / 1KB)) KB"
