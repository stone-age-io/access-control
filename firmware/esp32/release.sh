#!/usr/bin/env bash
# On Linux. On Windows use release.ps1: ESP-IDF does not run in Git Bash. Both take
# the same steps, so change them together.
#
# Builds the two firmware files of a release, signed with signing-key.pem:
#
#   firmware/esp32/release.sh v1.2.3
#
# Run it in an ESP-IDF shell, with that tag checked out. It uploads nothing: it
# ends with the command that does, so that the same files can be tried on a board
# first. What the module's build needs is in build-module.sh.
set -euo pipefail

fail() { echo "$*" >&2; exit 1; }

version=${1:-}
[ -n "$version" ] || fail "which version? For example: release.sh v1.2.3"
cd "$(dirname "$0")"
here=$PWD
build=build/release
factory=kincony-f8-$version-factory.bin
update=kincony-f8-$version-update.bin

command -v idf.py > /dev/null || fail "run this in an ESP-IDF shell"
[ -f signing-key.pem ] || fail "no signing-key.pem"
[ -z "$(git status --porcelain --untracked-files=no)" ] || fail "there are changes that are not committed"
git tag --points-at HEAD | grep -qxF -- "$version" || fail "$version is not checked out"

# The module, and that it decides what native Go decides.
./build-module.sh
cd ../..
go run ./spike/wamr/fixture -out spike/wamr/fixture.txt
cd spike/wamr/run
go run . -fixture ../fixture.txt -max-mb 8

# From nothing, with the committed settings only: not this PC's sdkconfig, and
# never the bench build.
cd "$here"
rm -rf "$build"
idf.py -B "$build" "-DSDKCONFIG=$build/sdkconfig" -DBENCH=0 build
espsecure verify-signature --version 2 --keyfile signing-key.pem "$build/access_controller.bin"

# The version that the board will report: 32 bytes at 48 in the image.
stamped=$(tail -c +49 "$build/access_controller.bin" | head -c 32 | tr -d '\0') || true
[ "$stamped" = "$version" ] || fail "the firmware says it is $stamped"

cd "$build"
esptool --chip esp32s3 merge-bin -o "$factory" @flash_args
cp access_controller.bin "$update"

echo
echo "Built and signed. Try them on a board, then:"
echo
echo "gh release upload $version firmware/esp32/$build/$factory firmware/esp32/$build/$update"
