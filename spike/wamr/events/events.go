// Package events plays a fixture's event lines against internal/core: taps,
// door contacts, timers, commands, aux points and an OSDP reader's bytes, the
// calls the controller's runtime and its OSDP bus make. The fixture (native Go)
// and the WASM build both call Play, so a result that differs is the core
// compiled two ways giving two answers.
//
// It does what the runtime does with each result, and no more: a command that
// is granted opens the door's window (Granted), as the runtime does once the
// strike pulses. It has no clock: every timed event carries its time.
//
// An event is one line, its fields split by tabs, the time in unix seconds:
//
//	tap      <portal> <credential> <unix>
//	rex      <portal> <unix>
//	dps      <portal> open|closed <unix> <held-open seconds>
//	held     <portal>                          the held-open timer fired
//	intrusion <portal> <unix>                  the area a forced open escalates to
//	noentry  <portal> <unix>                   the no-entry sweep
//	override <portal> <posture>
//	clear    <portal>
//	posture  <portal> <unix>
//	hold     <portal> <unix>
//	status   <portal> <unix>
//	command  <portal> <seconds> <unix>
//	arm-in   <input> <location>
//	input    <input> 0|1 <unix>
//	arm-out  <output> <location> <pulse seconds>
//	output   <output> on|off|pulse <seconds>
//	fire     <location> 0|1
//	suppress <location> <alarm>
//	osdp-arm <address>                         arm a reader on the OSDP bus
//	osdp     <unix ms> <hex bytes received, or ->
//	osdp-fail <unix ms>                        the bus could not be written or read
package events

import (
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/stone-age-io/access-control/internal/core"
	"github.com/stone-age-io/access-control/internal/core/osdp"
)

// Site is the core's state for one run of events.
type Site struct {
	m *core.Model
	p *core.Portals
	a *core.Aux
	o *osdp.Panel
}

// New returns a site over m with every door, override, point and reader fresh.
func New(m *core.Model) *Site {
	return &Site{m: m, p: core.NewPortals(), a: core.NewAux(), o: osdp.NewPanel()}
}

// Play runs one event and returns its result as text. A line it cannot read
// returns "bad event", which a fixture never holds.
func (s *Site) Play(event string) string {
	f := strings.Split(event, "\t")
	arg := func(i int) string {
		if i < len(f) {
			return f[i]
		}
		return ""
	}
	at := func(i int) time.Time {
		n, _ := strconv.ParseInt(arg(i), 10, 64)
		return time.Unix(n, 0).UTC()
	}
	num := func(i int) int {
		n, _ := strconv.Atoi(arg(i))
		return n
	}
	portal := arg(1)

	switch f[0] {
	case "tap":
		d := s.p.Tap(s.m, portal, arg(2), at(3))
		return join(d.Reason, d.UserCode, itoa(d.Pulse))
	case "rex":
		unlock, pulse := s.p.REX(s.m, portal, at(2))
		return join(btoa(unlock), itoa(pulse))
	case "dps":
		return door(s.p.DPS(portal, arg(2) == "closed", at(3), time.Duration(num(4))*time.Second))
	case "held":
		return door(s.p.HeldTimer(portal))
	case "intrusion":
		return s.m.ForcedIntrusion(portal, at(2))
	case "noentry":
		return btoa(s.p.NoEntry(portal, at(2), true))
	case "override":
		s.p.SetOverride(portal, arg(2))
		return "ok"
	case "clear":
		s.p.ClearOverride(portal)
		return "ok"
	case "posture":
		posture, source, resolved := s.p.Posture(s.m, portal, at(2))
		return join(posture, source, btoa(resolved))
	case "hold":
		held, ok := s.p.Hold(s.m, portal, at(2))
		return join(btoa(held), btoa(ok))
	case "status":
		st, changed := s.p.Status(s.m, portal, at(2), true)
		return join(st.Door, st.Posture, st.Source, btoa(st.Held), btoa(changed))
	case "command":
		d, posture, source, pulse := s.p.CommandGrant(s.m, portal, num(2), at(3))
		if d.Allow {
			s.p.Granted(portal, at(3))
		}
		return join(d.Reason, posture, source, itoa(pulse))
	case "arm-in":
		s.a.ArmInput(arg(1), arg(2))
		return "ok"
	case "input":
		r := s.a.Input(s.m, arg(1), arg(2) == "1", at(3))
		return join(btoa(r.Driven), btoa(r.Changed), r.Location, btoa(r.Fire), r.Area)
	case "arm-out":
		s.a.ArmOutput(arg(1), arg(2), num(3))
		return "ok"
	case "output":
		op, driven, known := s.a.OutputCommand(arg(1), arg(2), num(3))
		return join(btoa(op.Hold), btoa(op.On), btoa(op.Pulse), itoa(op.Seconds), btoa(driven), btoa(known))
	case "fire":
		s.a.SetFire(arg(1), arg(2) == "1")
		return "ok"
	case "suppress":
		return btoa(s.a.Suppressed(s.m, arg(1), arg(2)))
	case "osdp-arm":
		return btoa(s.o.Arm(byte(num(1))))
	case "osdp":
		ms, _ := strconv.ParseInt(arg(1), 10, 64)
		var data []byte
		if arg(2) != "-" {
			var err error
			if data, err = hex.DecodeString(arg(2)); err != nil {
				return "bad event"
			}
		}
		return bus(s.o.Step(time.UnixMilli(ms).UTC(), data))
	case "osdp-fail":
		ms, _ := strconv.ParseInt(arg(1), 10, 64)
		return bus(s.o.Fail(time.UnixMilli(ms).UTC(), errBus))
	}
	return "bad event"
}

// errBus stands for whatever I/O error the shell met.
var errBus = errors.New("bus I/O failed")

// bus writes an OSDP step's output: the frame sent (hex), when to wake (unix
// ms, or 0), the cards read (address:credential), and the notes' messages.
func bus(out osdp.Output) string {
	wake := int64(0)
	if !out.Wake.IsZero() {
		wake = out.Wake.UnixMilli()
	}
	cards := make([]string, len(out.Cards))
	for i, c := range out.Cards {
		cards[i] = itoa(int(c.Addr)) + ":" + c.Credential + ":" + itoa(c.BitCount)
	}
	notes := make([]string, len(out.Notes))
	for i, n := range out.Notes {
		notes[i] = n.Msg
	}
	return join(hex.EncodeToString(out.Send), strconv.FormatInt(wake, 10),
		strings.Join(cards, ","), strings.Join(notes, ";"))
}

func door(r core.DoorResult) string {
	return join(r.Alarm, btoa(r.StopTimer), itoa(int(r.Timer/time.Second)))
}

// join writes fields with "|" between them, so an empty field still shows.
func join(fields ...string) string { return strings.Join(fields, "|") }

func btoa(b bool) string { return strconv.FormatBool(b) }

func itoa(n int) string { return strconv.Itoa(n) }
