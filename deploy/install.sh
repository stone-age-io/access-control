#!/usr/bin/env bash
# Installs access-controller as a service on Linux, or updates it. Run it from the
# unpacked release:
#
#   sudo ./install.sh
#
# An update restarts the controller, so its doors do not answer for a few seconds.
# If the new version does not keep running, this puts the old one back.
set -euo pipefail

name=access-controller
bin=/usr/local/bin/$name
etc=/etc/$name

fail() { echo "$*" >&2; exit 1; }

# Started, and still the same process five seconds later.
runs() {
    systemctl restart $name || return 1
    local pid
    pid=$(systemctl show -P MainPID $name)
    sleep 5
    [ "$pid" != 0 ] && [ "$(systemctl show -P MainPID $name)" = "$pid" ]
}

[ "$(id -u)" = 0 ] || fail "run this with sudo"
cd "$(dirname "$0")"
version=$(./$name -version) || fail "this download does not run here: is it for another processor?"

# Its own user, which may use the relays, inputs and card readers. These groups are
# the ones of Raspberry Pi OS.
id $name > /dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin $name
for group in gpio i2c dialout; do
    if getent group $group > /dev/null; then usermod -aG $group $name; fi
done

replaced=
if [ -f $bin ] && ! cmp -s $name $bin; then
    cp -p $bin $bin.old
    replaced=yes
fi
install -m 755 $name $bin.new
mv $bin.new $bin
install -m 644 $name.service /etc/systemd/system/$name.service
systemctl daemon-reload

# The config can hold a login, so only root and the controller can read it.
install -d -m 750 -g $name $etc
if [ ! -f $etc/controller.yaml ]; then
    install -m 640 -g $name config/controller.yaml $etc/controller.yaml
    echo "Installed $version."
    echo "Now edit $etc/controller.yaml, and then start it:"
    echo "  sudo systemctl enable --now $name"
    exit
fi

systemctl enable --quiet $name
if runs; then
    echo "$version is running."
    [ ! -f $bin.old ] || echo "The version before it is $bin.old."
    exit
fi
journalctl -u $name -n 5 --no-pager -o cat >&2
[ -n "$replaced" ] || fail "$version does not keep running: see above."
mv $bin.old $bin
runs || fail "Neither $version nor the version before it keeps running: see above."
fail "$version did not keep running (see above), so the old version is back."
