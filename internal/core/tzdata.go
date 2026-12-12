package core

// The IANA tz database, built in, so a location's timezone resolves wherever
// the core runs. On Linux, time.LoadLocation still reads the system's
// zoneinfo first; this copy is the fallback for a box with none: the ESP32
// board's WASM build, and a Windows install without Go. Without it, those
// fall back to UTC and open a weekday 08:00 schedule at 08:00 UTC.
//
// It adds about 450 KB to every binary and updates with each Go (and TinyGo)
// release. See docs/plan-esp32.md, "Timezones".
import _ "time/tzdata"
