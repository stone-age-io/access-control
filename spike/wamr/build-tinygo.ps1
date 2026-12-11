# Builds spike/wamr/core.wasm with TinyGo.
#
# TinyGo 0.41 supports Go up to 1.26, and access-control's go.mod says 1.27.
# So this copies the packages the module needs into a temp folder whose
# go.mod says 1.26, and builds there. Delete this script, and use the one-line
# tinygo command in README.md, once TinyGo supports Go 1.27.
#
# Needs, besides TinyGo (winget install tinygo-org.tinygo):
#   Go 1.26 next to your main Go:
#     go install golang.org/dl/go1.26.12@latest; go1.26.12 download
#   wasm-opt, from a Binaryen release unpacked to ~\sdk\binaryen:
#     https://github.com/WebAssembly/binaryen/releases
param(
    [string]$GoRoot = "$HOME\sdk\go1.26.12",
    [string]$WasmOpt = "$HOME\sdk\binaryen\bin\wasm-opt.exe"
)

$ErrorActionPreference = "Stop"
$root = (Resolve-Path "$PSScriptRoot\..\..").Path
$tmp = Join-Path ([IO.Path]::GetTempPath()) "wamr-core-build"

Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
foreach ($dir in "internal\core", "internal\policy", "internal\policykv", "internal\statuskv", "spike\wamr\logstore", "spike\wamr\wasm") {
    New-Item -ItemType Directory -Force (Split-Path "$tmp\$dir") | Out-Null
    Copy-Item -Recurse "$root\$dir" "$tmp\$dir"
}
Set-Content "$tmp\go.mod" "module github.com/stone-age-io/access-control`n`ngo 1.26`n"

$saved = $env:Path, $env:GOTOOLCHAIN, $env:WASMOPT
$env:Path = "$GoRoot\bin;$env:Path"
$env:GOTOOLCHAIN = "local"
$env:WASMOPT = $WasmOpt
Push-Location $tmp
try {
    # -gc=precise: half the live heap of the default conservative collector, at
    # 2-3x the cost per put. Memory is what runs out on the board.
    tinygo build -o "$PSScriptRoot\core.wasm" -target=wasm-unknown -no-debug -gc=precise ./spike/wamr/wasm
    if ($LASTEXITCODE -ne 0) { throw "tinygo build failed" }
} finally {
    Pop-Location
    $env:Path, $env:GOTOOLCHAIN, $env:WASMOPT = $saved
}
"built $PSScriptRoot\core.wasm: $((Get-Item "$PSScriptRoot\core.wasm").Length / 1KB) KB"
