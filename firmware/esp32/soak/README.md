# Soak test

Runs an ESP32 board for days, and checks every decision it makes. `main.go` says
what it does to the board, and `rules.yaml` what rule-router sends it.

It runs on a Linux host on the board's network, beside an accessd of its own, in
`/opt/f8-soak`, as the services `f8-accessd` and `f8-soak`. The board's NATS server
is that host, port 4222; everything else talks to the real server.

| To | Do |
|---|---|
| See the score | `sudo cat /opt/f8-soak/data/summary.txt` |
| See what happened | `sudo less /opt/f8-soak/data/soak.log` |
| Try two outages, a card and an update now | `sudo systemctl kill -s HUP f8-soak` |
| Start the score again | `sudo systemctl restart f8-soak` |
| Stop the trouble, and cut the board off | `sudo systemctl stop f8-soak` |
| Stop the taps | delete the key `soak` from the KV bucket `rules` |

A health line in the log is: uptime in seconds, free RAM, the lowest it has been,
free PSRAM, reconnects. Free RAM that keeps going down is a leak.

The daily update installs the object `f8` from the bucket `ACC_FIRMWARE`, which
should be the firmware that the board already runs.
