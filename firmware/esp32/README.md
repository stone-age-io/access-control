# access-controller for the KinCony F8

The ESP-IDF app around the controller (`internal/board`, over `internal/core`),
for an ESP32-S3. The plan,
and what is still to do, is Phase 4 of
[plan-esp32.md](../../docs/plan-esp32.md#phase-4--the-board-shell).

The controller runs, gets its policy over NATS, keeps it in flash, and polls OSDP card
readers. **Before you use it on a door**, finish the
[bench checklist](../../docs/hardware.md#8-bench-checklist): its inputs and a real
reader have not been tried yet. What it keeps in flash is not encrypted, so it needs
a locked enclosure. How it compares with the Linux boards is in
[Choosing a Controller](../../docs/choosing-a-controller.md).

| File | What |
|---|---|
| `module/main.go` | the controller's exports and imports, as WebAssembly |
| `main/control.c` | the control thread: inputs and time in, one thing at a time |
| `main/core.c` | runs the module (WAMR), and does what it asks |
| `main/store.c` | the policy's log, in LittleFS |
| `main/io.c` | relays and inputs (PCF8575), with the [fail-safe rules](../../docs/hardware.md#fail-safe-behaviour) |
| `main/nats.cpp` | the NATS connection: policy, commands, events, status, health |
| `main/rs485.c` | the serial port for the card readers |
| `main/clock.c` | the DS3231, and whether the time can be trusted |
| `main/net.c` | WiFi or the wired port (W5500), DHCP and SNTP |
| `release.ps1`, `release.sh` | builds the firmware files of a release, on Windows or Linux |
| `main/screen.c` | the SSD1306 screen |

Make a signing key, once for all your boards. **Keep it safe and secret:** whoever
has it can put firmware on every board, and without it a board can only be
updated with a cable. Keep a copy off this PC, in a password manager for
example. Git ignores it.

```powershell
espsecure generate-signing-key --version 2 --scheme rsa3072 firmware/esp32/signing-key.pem
```

Build the module first (its script says what it needs), then the app from an
ESP-IDF 6.0 shell. The script is for bash: on Windows, use the one that comes with
Git, as here:

```powershell
& "C:\Program Files\Git\bin\bash.exe" firmware/esp32/build-module.sh
```

```powershell
idf.py -C firmware/esp32 -p COM5 build flash monitor
```

## Release it

After the release workflow has finished for a tag, with that tag checked out, in an
ESP-IDF shell. On Linux:

```bash
firmware/esp32/release.sh v1.2.3
```

On Windows:

```powershell
.\firmware\esp32\release.ps1 v1.2.3
```

It signs with `signing-key.pem`, so on another PC first put your key in
`firmware/esp32`.

It takes about 8 minutes. It makes a `factory` file for the first time, over USB, and
an `update` file, both signed with your key. **Try both on a board**, then run the
command it prints, which adds them to the GitHub release.

## Set a board up

This needs no ESP-IDF and no Python, only two files of a
[release](https://github.com/stone-age-io/access-control/releases): the
`board-setup` program and the board's `factory` file. With the board on USB:

```powershell
.\board-setup.exe kincony-f8-v1.2.3-factory.bin
```

Without the file it only changes the settings, on a board that has our firmware.
From a checkout it is `go run ./cmd/board-setup`. On Linux, your user must be
allowed to use the serial port (mostly the `dialout` group).

It asks for everything each time, writes it, and waits until the board is
connected. It asks for the controller code, the location, the WiFi network and its
password, the NATS server, and its login there (the role is
[`access-controller`](../../contract/nats_roles/access-controller.yaml)). Leave the
network empty to use the cable: a board uses one or the other, never both.

The login comes from the Stone-Age platform: give its `https://` address, and the
email and password of the board's Thing, whose code must be the controller code.
The board then gets its own login, and a new one when the old one is revoked.
Without a platform, give a `.creds` file. If you give a CA file, the platform
and the NATS server must both be signed by it.

Write the server as `tls://host:port`. Its certificate must be for that host, in
date, and signed by a public CA or by the one whose `.pem` file you give. With
`nats://` nothing is encrypted, card values included: only for a test. Give the
server's `tls` block a `timeout: 10`, since the default of 2 s is close to what
the board needs.

WiFi must be 2.4 GHz, the name is case-sensitive, and the board needs its
antenna. The screen shows the address, or why there is none: `WIFI NOT FOUND`, or
the number of a
[reason](https://docs.espressif.com/projects/esp-idf/en/stable/esp32s3/api-guides/wifi.html#wi-fi-reason-code)
(a wrong password is mostly 2, 15, 202 or 204).

Prefer the cable for a door. Anyone nearby can jam WiFi; the door keeps working
from the policy in flash, but a revoked card or a lockdown does not arrive until
the network is back. The passwords and the NATS login are not encrypted in
flash: if a board is stolen, revoke it on the platform and change the WiFi
password.

The screen's fifth line is the NATS connection. `NATS REFUSES US` means the
credentials are wrong or revoked. `NATS TLS FAILED` means the server's certificate
is not good (see above), or that it has no TLS. The board checks its dates too,
so it cannot connect before it knows the time. `NO PLATFORM LOGIN` means the
platform gave no login: it could not be reached, the email or password is wrong,
or the Thing has another code. The board asks again every 30 s, and
`idf.py monitor` shows the reason. The second line is the policy:

| | |
|---|---|
| `POLICY OK` | current |
| `POLICY OK, OFFLINE` | from flash, at most 72 hours old |
| `NO POLICY YET` | none, or too old: every tap is denied |
| `WAITING FOR TIME` | every tap is denied until the network brings it |

After 10 minutes the screen is lit for only 10 seconds of each minute, since an
OLED wears out where it is lit. The Download button gives another 10 minutes. The
screen does not show the relays: they have their own LEDs.

Card readers are OSDP, on the RS485 port, at 9600 baud and without Secure
Channel. Give each its own address, and set it on its portal in the console. The
last line of the screen says how many of them answer. A card is enrolled by the
[hex of its bytes](../../docs/protocol.md), as on Linux; the board never shows or
logs that value.

The first time a board meets a policy bucket, it empties its store and restarts
once.

## Update a board

In the console, on the page of any F8 controller, under **Firmware**: **Upload file**
takes the `update` file of a release, and **Update** installs it on that board. The
file is kept for all boards, until the next one replaces it. Do one board, look at
its doors, and then do the next. The page shows the new version once the board is
back. If it shows the old one again, the board went back to it (see below).

This needs the `topology` capability, and the current
[`accessd` role](../../contract/nats_roles/accessd.yaml) in NATS.

Without the console, put the file in the bucket and tell the board its name:

```powershell
nats object put ACC_FIRMWARE firmware/esp32/build/access_controller.bin --name f8-1.2.3
```

```powershell
nats req acc.hq.cmd.ctrl.F8-1.update f8-1.2.3 --timeout 2m
```

If there is no bucket yet, `nats object add ACC_FIRMWARE` makes it. On an account that
requires a maximum size, such as Synadia Cloud, add `--max-bucket-size`.

The answer says that it is installed, or why not. The board takes about 20 s, in
which taps are slower (about 1 s), and then restarts, in which doors do not
answer for a few seconds. Only firmware signed with the
key of the running one is accepted; the board calls any other `not a valid app
image`. If the new firmware crashes before it reaches the NATS server, or does not reach it
within 10 minutes, the board goes back to the old one. After that it stays. An
older version is installed as readily as a newer one, so give only trusted
operators publish on `cmd.ctrl.*.update`.

A board from before the two app slots needs a cable once: flash it, then run
`board-setup` again.

## Test it on a board

**With nothing wired to the relays.** The bench build does what a script tells
it over USB, so anyone with a cable could open a door: never leave it on a board
that has one.

```powershell
idf.py -C firmware/esp32 -p COM5 -DBENCH=1 build flash
```

```powershell
python firmware/esp32/bench.py COM5
```

It plays [`scenario.txt`](../../internal/board/scenario.txt) and compares every
effect, then opens and locks real relays with the real clock, through restarts
and a failed module. It takes about a minute, and empties the board's store.

Then build with `-DBENCH=0`: the build remembers the last one.
