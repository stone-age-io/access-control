// Command fixture writes the conformance test data: a site's policy as KV
// records, then taps to check, then a script of events (taps, door contacts,
// timers, commands, aux points, an OSDP reader's bytes), each with the result
// native Go gives.
//
// A WASM build passes when it gives the same result for every line. The
// expected results come from running the same core natively, so the file is a
// conformance test: native and WASM must agree. CI runs it (the
// wasm-conformance job).
//
// The file is plain text, one record per line, fields split by tabs:
//
//	put    <key>  <json value>
//	check  <credential>  <portal>  <unix seconds>  <expected reason>
//	event  <event fields...>  <expected result>
//
// An event's fields are a line for events.Play; the result is the last field.
// encoding/json never writes a raw tab, so a tab can always split a line.
package main

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/stone-age-io/access-control/internal/core"
	"github.com/stone-age-io/access-control/internal/core/osdp/wire"
	"github.com/stone-age-io/access-control/internal/policykv"
	"github.com/stone-age-io/access-control/spike/wamr/events"
)

func main() {
	n := flag.Int("n", 20000, "cardholders, one credential each")
	out := flag.String("out", "fixture.txt", "file to write")
	flag.Parse()

	f, err := os.Create(*out)
	if err != nil {
		log.Fatal(err)
	}
	w := bufio.NewWriter(f)
	model := core.NewModel()

	put := func(key string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			log.Fatal(err)
		}
		if ok, err := model.Apply(key, b); !ok {
			log.Fatalf("native core refused %s: %v", key, err)
		}
		fmt.Fprintf(w, "put\t%s\t%s\n", key, b)
	}

	put("location.hq", policykv.Location{Code: "hq", Name: "HQ", Timezone: "UTC", FAISuppress: true})
	// New York, so a build that gets timezones wrong gives different answers.
	put("location.east", policykv.Location{Code: "east", Name: "East", Timezone: "America/New_York"})
	put("sched.weekday", policykv.Schedule{Code: "weekday", ObserveHolidays: true,
		Windows: []policykv.Window{{Days: []int{1, 2, 3, 4, 5}, Start: "08:00", End: "18:00"}}})
	put("sched.always", policykv.Schedule{Code: "always",
		Windows: []policykv.Window{{Days: []int{1, 2, 3, 4, 5, 6, 7}, Start: "00:00", End: "24:00"}}})
	for _, p := range []policykv.Portal{
		{Code: "front", Type: "door", Location: "hq", Posture: "secure", PulseSeconds: 5},
		{Code: "lab", Type: "door", Location: "hq", Posture: "secure", PulseSeconds: 5},
		{Code: "vault", Type: "door", Location: "hq", Posture: "lockdown", PulseSeconds: 5},
		// Unlocked in weekday hours, REX pulses the strike, in an armed area.
		{Code: "annex", Type: "door", Location: "east", Posture: "secure", PulseSeconds: 5},
		{Code: "side", Type: "door", Location: "hq", Posture: "secure", PulseSeconds: 4,
			AutoPosture: "unlocked", AutoSchedule: "weekday", RexUnlock: true, Area: "office"},
	} {
		put("portal."+p.Code, p)
	}
	put("group.staff", policykv.AccessGroup{Code: "staff", Portals: []string{"front", "annex"}, Schedule: "weekday"})
	put("group.admin", policykv.AccessGroup{Code: "admin", Portals: []string{"front", "lab", "vault", "side"}, Schedule: "always"})
	put("role.staff", policykv.Role{Code: "staff", Groups: []string{"staff"}})
	put("role.admin", policykv.Role{Code: "admin", Groups: []string{"admin"}})
	put("area.office", policykv.Area{Code: "office", Location: "hq", Arm: "armed"})
	put("auxin.pir", policykv.AuxInput{Code: "pir", Location: "hq", InputIndex: 1, Area: "office", PointType: "intrusion"})
	put("auxin.smoke", policykv.AuxInput{Code: "smoke", Location: "hq", InputIndex: 2, PointType: "fire"})
	put("auxout.siren", policykv.AuxOutput{Code: "siren", Location: "hq", RelayIndex: 1, PulseSeconds: 3})

	for i := 0; i < *n; i++ {
		id := fmt.Sprintf("u%05d", i)
		role, status := "staff", "active"
		if i%10 == 0 {
			role = "admin"
		}
		if i%100 == 7 {
			status = "suspended"
		}
		put("user."+id, policykv.User{Code: id, Status: status, Roles: []string{role}})

		c := policykv.Credential{Value: fmt.Sprintf("c%05d", i), UserCode: id, Status: "active"}
		switch {
		case i%50 == 3:
			c.Status = "revoked"
		case i%97 == 5:
			c.ValidUntil = "2026-01-01T00:00:00Z"
		case i%89 == 4:
			c.ValidFrom = "2027-01-01T00:00:00Z"
		}
		put("cred."+c.Value, c)
	}

	weekday := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)   // Wednesday
	saturday := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC) // Saturday
	// 08:30 in New York in summer (EDT), 07:30 if a build forgets daylight time.
	summer := time.Date(2026, 7, 8, 12, 30, 0, 0, time.UTC) // Wednesday
	creds := []string{"nope"}
	for i := 0; i < *n; i++ {
		// Two in every hundred cardholders, plus the ones the switch above made special.
		if i%100 < 2 || i%100 == 7 || i%50 == 3 || i%97 == 5 || i%89 == 4 {
			creds = append(creds, fmt.Sprintf("c%05d", i))
		}
	}
	checks := 0
	for _, c := range creds {
		for _, portal := range []string{"front", "lab", "vault", "annex", "ghost"} {
			for _, at := range []time.Time{weekday, saturday, summer} {
				p, _ := model.Portal(portal)
				d := model.Decide(p.Posture, c, portal, at.UTC())
				fmt.Fprintf(w, "check\t%s\t%s\t%d\t%s\n", c, portal, at.Unix(), d.Reason)
				checks++
			}
		}
	}

	// The event script: one site's day, as the runtime would see it. c00000 is
	// an admin, c00001 staff, c00003 revoked. Its results come from Play, so a
	// line here only has to be a sensible thing to happen, not a right answer.
	W, S := weekday.Unix(), saturday.Unix()
	t := func(base, sec int64) string { return strconv.FormatInt(base+sec, 10) }
	script := [][]string{
		// A grant, the door opens and closes in time; then a forced open.
		{"tap", "front", "c00000", t(W, 0)},
		{"dps", "front", "open", t(W, 2), "30"},
		{"dps", "front", "closed", t(W, 10), "30"},
		{"dps", "front", "open", t(W, 60), "30"},
		{"dps", "front", "closed", t(W, 61), "30"},
		// Held open past its limit, then closed.
		{"tap", "front", "c00001", t(W, 100)},
		{"dps", "front", "open", t(W, 101), "5"},
		{"held", "front"},
		{"dps", "front", "closed", t(W, 120), "5"},
		// A grant nobody walks through; a revoked card; staff at the weekend.
		{"tap", "front", "c00001", t(W, 200)},
		{"noentry", "front", t(W, 205)},
		{"noentry", "front", t(W, 215)},
		{"tap", "front", "c00003", t(W, 300)},
		{"tap", "front", "c00001", t(S, 0)},
		{"tap", "ghost", "c00000", t(W, 0)},
		// REX: front only shunts the alarm, side pulses its strike.
		{"rex", "front", t(W, 400)},
		{"dps", "front", "open", t(W, 401), "30"},
		{"dps", "front", "closed", t(W, 405), "30"},
		{"rex", "side", t(W, 400)},
		// Posture: side's schedule unlocks it on a weekday, not at the weekend;
		// an override wins over both, and a cleared one hands back.
		{"posture", "side", t(W, 0)},
		{"posture", "side", t(S, 0)},
		{"hold", "side", t(W, 0)},
		{"status", "side", t(W, 0)},
		{"status", "side", t(W, 1)},
		{"override", "front", "unlocked"},
		{"posture", "front", t(W, 500)},
		{"hold", "front", t(W, 500)},
		{"status", "front", t(W, 500)},
		{"tap", "front", "nope", t(W, 501)},
		{"override", "front", "lockdown"},
		{"tap", "front", "c00000", t(W, 502)},
		{"clear", "front"},
		{"status", "front", t(W, 503)},
		// Commands: a timed unlock, one at a lockdown portal, one unknown.
		{"command", "lab", "8", t(W, 600)},
		{"dps", "lab", "open", t(W, 602), "30"},
		{"dps", "lab", "closed", t(W, 604), "30"},
		{"command", "vault", "5", t(W, 600)},
		{"command", "ghost", "5", t(W, 600)},
		// A forced open on side, in the armed office: an intrusion.
		{"dps", "side", "open", t(S, 100), "30"},
		{"intrusion", "side", t(S, 100)},
		{"intrusion", "front", t(S, 100)},
		{"dps", "side", "closed", t(S, 101), "30"},
		// Aux inputs: an input not driven here; the motion sensor in the armed
		// office; the smoke detector, and what fire does to alarms.
		{"input", "pir", "1", t(W, 700)},
		{"arm-in", "pir", "hq"},
		{"arm-in", "smoke", "hq"},
		{"input", "pir", "1", t(W, 701)},
		{"input", "pir", "1", t(W, 702)},
		{"input", "pir", "0", t(W, 703)},
		{"suppress", "hq", "forced"},
		{"input", "smoke", "1", t(W, 710)},
		{"fire", "hq", "1"},
		{"suppress", "hq", "forced"},
		{"suppress", "hq", "held_clear"},
		{"input", "smoke", "0", t(W, 720)},
		{"fire", "hq", "0"},
		{"suppress", "hq", "forced"},
		// Aux outputs.
		{"output", "siren", "pulse", "0"},
		{"arm-out", "siren", "hq", "3"},
		{"output", "siren", "pulse", "0"},
		{"output", "siren", "pulse", "10"},
		{"output", "siren", "on", "0"},
		{"output", "siren", "off", "0"},
		{"output", "siren", "blink", "0"},
		{"output", "horn", "on", "0"},
	}
	script = append(script, osdpScript(W*1000)...)
	site := events.New(model)
	for _, e := range script {
		line := strings.Join(e, "\t")
		got := site.Play(line)
		if got == "bad event" {
			log.Fatalf("event %q: bad event", line)
		}
		fmt.Fprintf(w, "event\t%s\t%s\n", line, got)
		checks++
	}

	if err := w.Flush(); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
	log.Printf("wrote %s: %d cardholders, %d checks and %d events", *out, *n, checks-len(script), len(script))
}

// osdpScript is a reader on the OSDP bus, as bytes: it comes online, polls,
// presents a card, misses a reply, meets an I/O error, is drowned in its own
// echo and a neighbour's traffic, and NAKs a sequence number, which restarts
// the link. ms is the time it starts, in unix milliseconds. The replies are
// what a reader at address 5 would send to the panel's commands.
func osdpScript(ms int64) [][]string {
	at := func(d int64) string { return strconv.FormatInt(ms+d, 10) }
	reply := func(seq byte, code wire.Code, data []byte) string {
		return hex.EncodeToString(wire.BuildReply(5, seq, code, data))
	}
	card := []byte{0x00, wire.CardFmtRawWiegand, 26, 0x00, 0xDE, 0xAD, 0xBE, 0x01}
	echo := hex.EncodeToString(wire.BuildCommand(5, 2, wire.CmdPoll, nil)) // our own poll, heard back
	neighbour := hex.EncodeToString(wire.BuildReply(7, 2, wire.ReplyACK, nil))
	return [][]string{
		{"osdp", at(0), "-"}, // nothing armed: nothing to do
		{"osdp-arm", "5"},    //
		{"osdp", at(0), "-"}, // CMD_ID, seq 0
		{"osdp", at(5), reply(0, wire.ReplyPDID, make([]byte, 12))},        // CMD_CAP, seq 1
		{"osdp", at(10), reply(1, wire.ReplyPDCAP, nil)},                   // ONLINE: CMD_POLL, seq 2
		{"osdp", at(12), echo + neighbour},                                 // not its reply: still waiting
		{"osdp", at(15), reply(2, wire.ReplyACK, nil)},                     // the next poll is not due yet
		{"osdp", at(60), "-"},                                              // CMD_POLL, seq 3
		{"osdp", at(65), reply(3, wire.ReplyRAW, card)},                    // a card
		{"osdp", at(110), "-"},                                             // CMD_POLL, seq 1
		{"osdp", at(400), "-"},                                             // no reply in time: failed, polled again
		{"osdp-fail", at(401)},                                             // the bus failed: failed again
		{"osdp", at(402), "-"},                                             // the retry waits for the poll spacing
		{"osdp", at(450), "-"},                                             // CMD_POLL, seq 1 again
		{"osdp", at(455), reply(1, wire.ReplyNAK, []byte{wire.NAKSeqNum})}, // back to INIT: CMD_ID, seq 0
	}
}
