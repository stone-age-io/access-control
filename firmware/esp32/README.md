# access-controller for the KinCony F8

The ESP-IDF app around the controller (`internal/board`, over `internal/core`),
for an ESP32-S3. The plan,
and what is still to do, is Phase 4 of
[plan-esp32.md](../../docs/plan-esp32.md#phase-4--the-board-shell).

**It is not ready for a door.** The controller runs, with its policy in flash,
but there is no NATS connection yet, so a normal build gets no policy and arms
nothing.

| File | What |
|---|---|
| `module/main.go` | the controller's exports and imports, as WebAssembly |
| `main/control.c` | the control thread: inputs and time in, one thing at a time |
| `main/core.c` | runs the module (WAMR), and does what it asks |
| `main/store.c` | the policy's log, in LittleFS |
| `main/io.c` | relays and inputs (PCF8575), with the [fail-safe rules](../../docs/hardware.md#fail-safe-behaviour) |
| `main/clock.c` | the DS3231, and whether the time can be trusted |
| `main/net.c` | WiFi or the wired port (W5500), DHCP and SNTP |
| `setup.py` | gives a board its identity and network, over USB |
| `main/screen.c` | the SSD1306 screen |

Build the module first (its script says what it needs), then the app from an
ESP-IDF 6.0 shell:

```powershell
.\firmware\esp32\build-module.ps1
```

```powershell
idf.py -C firmware/esp32 -p COM5 build flash monitor
```

## Set a board up

```powershell
python firmware/esp32/setup.py COM5
```

It asks for the controller code, the location, and the WiFi network and its
password. Leave the network empty to use the cable: a board uses one or the
other, never both.

WiFi must be 2.4 GHz, the name is case-sensitive, and the board needs its
antenna. The screen shows the address, or why there is none: `WIFI NOT FOUND`, or
the number of a
[reason](https://docs.espressif.com/projects/esp-idf/en/stable/esp32s3/api-guides/wifi.html#wi-fi-reason-code)
(a wrong password is mostly 2, 15, 202 or 204).

Prefer the cable for a door. Anyone nearby can jam WiFi; the door keeps working
from the policy in flash, but a revoked card or a lockdown does not arrive until
the network is back. The password is not encrypted in flash yet (Phase 5).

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
