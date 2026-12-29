# access-controller for the KinCony F8

**To set up, use or update a board, read [KinCony F8](../../docs/f8.md).** This page is
for building, releasing and testing its firmware.

It is the ESP-IDF app around the controller (`internal/board`, over `internal/core`),
for an ESP32-S3. The plan, and what is still to do, is Phase 4 of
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

## Put your own build on a board

Setting a board up and updating it is in [KinCony F8](../../docs/f8.md). From a
checkout, `board-setup` is `go run ./cmd/board-setup`. A board that you flashed with
`idf.py` has no settings yet: run it without a file.

Over NATS, your build is `build/access_controller.bin`, sent as in
[Without the console](../../docs/f8.md#without-the-console). It must be signed with the
key of the firmware that is on the board.

A few things you only meet here:

- A board from before the two app slots needs a cable once: flash it, then run
  `board-setup` again.
- The first time a board meets a policy bucket, it empties its store and restarts once.
- A card is enrolled by the [hex of its bytes](../../docs/protocol.md), as on Linux. The
  board never shows or logs that value.
- `idf.py monitor` shows the board's log.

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
