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

That update installs the object `f8` from the bucket `ACC_FIRMWARE`, which
should be the firmware that the board already runs.

## Over TLS

With `SOAK_TLS_LISTEN` (`:4223`), `SOAK_TLS_CERT` and `SOAK_TLS_KEY` it also offers
TLS, on that port, as a NATS server does. Only the board's side is encrypted. The
certificate must be for the host's address, and the board needs its CA.

A board that is out of reach of a cable can be moved there with an update: build
the firmware with that `server` and `ca` set in `nats_open` (never commit that),
and install it as `f8-tls`. If TLS fails, it goes back by itself. SIGHUP installs
`f8`, so that ends the TLS run and puts the board back.
