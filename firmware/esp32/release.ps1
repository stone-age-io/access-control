# On Windows. On Linux use release.sh. Both take the same steps, so change them
# together.
#
# Builds the two firmware files of a release, signed with signing-key.pem:
#
#   .\firmware\esp32\release.ps1 v1.2.3
#
# Run it in an ESP-IDF shell, with that tag checked out. It uploads nothing: it
# ends with the command that does, so that the same files can be tried on a board
# first. What the module's build needs is in build-module.sh.
param([Parameter(Mandatory)][string]$Version)

$ErrorActionPreference = "Stop"
function Check([string]$what) { if ($LASTEXITCODE -ne 0) { throw "$what failed" } }

$root = (Resolve-Path (Join-Path $PSScriptRoot "../..")).Path
$build = (Join-Path $PSScriptRoot "build/release").Replace('\', '/')
$app = Join-Path $build "access_controller.bin"
$factory = Join-Path $build "kincony-f8-$Version-factory.bin"
$update = Join-Path $build "kincony-f8-$Version-update.bin"

if (-not (Get-Command idf.py -ErrorAction SilentlyContinue)) { throw "run this in an ESP-IDF shell" }
if (-not (Test-Path (Join-Path $PSScriptRoot "signing-key.pem"))) { throw "no signing-key.pem" }
if (git -C $root status --porcelain --untracked-files=no) { throw "there are changes that are not committed" }
if ((git -C $root tag --points-at HEAD) -notcontains $Version) { throw "$Version is not checked out" }

# The module, and that it decides what native Go decides.
& (Join-Path (git --exec-path) "../../../bin/bash.exe") "$root/firmware/esp32/build-module.sh"; Check "the module"
Push-Location $root
try {
    go run ./spike/wamr/fixture -out spike/wamr/fixture.txt; Check "the fixture"
    Set-Location spike/wamr/run
    go run . -fixture ../fixture.txt -max-mb 8; Check "the comparison with native Go"
} finally { Pop-Location }

# From nothing, with the committed settings only: not this PC's sdkconfig, and
# never the bench build.
Remove-Item -Recurse -Force $build -ErrorAction SilentlyContinue
Push-Location $PSScriptRoot
try {
    idf.py -B $build "-DSDKCONFIG=$build/sdkconfig" -DBENCH=0 build; Check "the build"
    espsecure verify-signature --version 2 --keyfile signing-key.pem $app; Check "the signature"
} finally { Pop-Location }

# The version that the board will report: 32 bytes at 48 in the image.
$stamped = [Text.Encoding]::ASCII.GetString([IO.File]::ReadAllBytes($app), 48, 32).TrimEnd([char]0)
if ($stamped -ne $Version) { throw "the firmware says it is $stamped" }

Push-Location $build
try { esptool --chip esp32s3 merge-bin -o $factory "@flash_args"; Check "merging" } finally { Pop-Location }
Copy-Item $app $update

"`nBuilt and signed. Try them on a board, then:`n"
"gh release upload $Version `"$factory`" `"$update`""
