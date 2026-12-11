package core

import (
	"time"

	"github.com/stone-age-io/access-control/internal/statuskv"
)

// Alarm types carried in an alarm event's payload "type" field. Stable strings:
// they flow verbatim into events and the UI, like decision reason codes.
const (
	AlarmForced    = "forced"     // door opened without a grant or REX
	AlarmHeld      = "held"       // door held open past its DOTL threshold
	AlarmHeldClear = "held_clear" // a held-open door closed
	AlarmIntrusion = "intrusion"  // an armed area's intrusion point (or a tamper_24h point) tripped
	// AlarmNoEntry is a grant nobody walked through: the strike pulsed, the grace
	// window expired, and the door never opened. Diagnostic rather than urgent — it
	// separates a real entry from a badge test, a stuck strike, and someone who
	// badged then changed their mind — so notification treats it as opt-in.
	AlarmNoEntry = "no_entry"
)

// AccessGrace is how long after a grant or REX an open counts as authorized
// rather than forced (time to actually push the door after the strike fires).
const AccessGrace = 10 * time.Second

// Door is one portal's door-state machine: the contact state, the windows in
// which an open is authorized, and whether a held-open alarm is active. The zero
// value is a door in an unknown state with no grant.
//
// It owns no timer. When an authorized open should be watched for held-open,
// DPS says so in its result ("wake me after D"), the caller runs the timer, and
// calls HeldTimer when it fires. It owns no clock either: every event carries
// its time.
type Door struct {
	open       bool
	dpsSeen    bool // a DPS edge has been observed (else door state is unknown)
	held       bool // a held-open alarm is currently active (for the clear)
	grantUntil time.Time
	rexUntil   time.Time
	// grantPending marks a grant whose door-open has not been seen yet. Cleared by
	// an authorized open; reported as no_entry by NoEntry once grantUntil passes.
	grantPending bool
}

// DoorResult is what a door event asks the caller to do.
type DoorResult struct {
	Alarm     string        // an alarm to emit, or ""
	StopTimer bool          // cancel the portal's held-open timer
	Timer     time.Duration // > 0: start the held-open timer for this long (after any stop)
}

// Grant opens the authorized-open window after a grant or commanded unlock, and
// marks the grant as awaiting its door-open (see NoEntry).
func (d *Door) Grant(at time.Time) {
	d.grantUntil = at.Add(AccessGrace)
	d.grantPending = true
}

// REX opens the authorized-open window after a request-to-exit press, so an
// egress doesn't read as forced.
func (d *Door) REX(at time.Time) {
	d.rexUntil = at.Add(AccessGrace)
}

// DPS folds a door-position report into the machine. A closed→open with no
// active grant or REX is forced; an authorized open starts the held-open timer
// (heldOpen <= 0 means the portal does not watch for held-open); open→closed
// stops it and clears any held-open alarm. A report that is not a transition
// changes nothing but marks the door state as known.
func (d *Door) DPS(closed bool, at time.Time, heldOpen time.Duration) DoorResult {
	open := !closed
	d.dpsSeen = true // any edge resolves the door from "unknown"
	if open == d.open {
		return DoorResult{}
	}
	d.open = open
	if !open {
		res := DoorResult{StopTimer: true}
		if d.held {
			res.Alarm = AlarmHeldClear
		}
		d.held = false
		return res
	}
	if d.Authorized(at) {
		d.grantPending = false // the grant was used: somebody came through
		res := DoorResult{StopTimer: true}
		if heldOpen > 0 {
			res.Timer = heldOpen
		}
		return res
	}
	return DoorResult{Alarm: AlarmForced}
}

// Authorized reports whether a grant or REX window is open at the given time:
// an open now would not be forced.
func (d *Door) Authorized(at time.Time) bool {
	return at.Before(d.grantUntil) || at.Before(d.rexUntil)
}

// HeldTimer is the held-open timer firing. It raises a held-open alarm once per
// open episode, and only if the door is still open.
func (d *Door) HeldTimer() DoorResult {
	if !d.open || d.held {
		return DoorResult{}
	}
	d.held = true
	return DoorResult{Alarm: AlarmHeld}
}

// NoEntry reports whether a grant's window has passed with no door-open seen —
// "access granted, nobody came through" — and, if so, clears it, so a grant
// alarms once. observable says whether this box can see the door open at all
// (a door contact is bound and a door-input driver is present); a door whose
// open is unobservable could never clear a grant, so it never reports.
func (d *Door) NoEntry(at time.Time, observable bool) bool {
	if !observable || !d.grantPending || at.Before(d.grantUntil) {
		return false
	}
	d.grantPending = false
	return true
}

// Status reports the door's state and held-open flag for the status shadow.
// The door is unknown until a DPS edge has been seen, or when this box has no
// door-input driver (observable false).
func (d *Door) Status(observable bool) (door string, held bool) {
	door = statuskv.DoorUnknown
	if observable && d.dpsSeen {
		door = statuskv.DoorClosed
		if d.open {
			door = statuskv.DoorOpen
		}
	}
	return door, d.held
}
