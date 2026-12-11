package core

import (
	"testing"
	"time"

	"github.com/stone-age-io/access-control/internal/statuskv"
)

const heldOpen = 30 * time.Second

var t0 = time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

func TestDoorForcedOpen(t *testing.T) {
	var d Door
	if got := d.DPS(false, t0, heldOpen); got != (DoorResult{Alarm: AlarmForced}) {
		t.Errorf("open with no grant = %+v, want forced and no timer", got)
	}
	if got := d.DPS(false, t0.Add(time.Second), heldOpen); got != (DoorResult{}) {
		t.Errorf("duplicate open = %+v, want nothing", got)
	}
}

func TestDoorGrantThenHeldThenClear(t *testing.T) {
	var d Door
	d.Grant(t0)
	if got := d.DPS(false, t0.Add(time.Second), heldOpen); got != (DoorResult{StopTimer: true, Timer: heldOpen}) {
		t.Fatalf("authorized open = %+v, want the held-open timer started", got)
	}
	if got := d.HeldTimer(); got.Alarm != AlarmHeld {
		t.Fatalf("timer fired = %+v, want held", got)
	}
	if got := d.HeldTimer(); got.Alarm != "" {
		t.Errorf("timer fired again = %+v, want nothing: one held alarm per open", got)
	}
	if door, held := d.Status(true); door != statuskv.DoorOpen || !held {
		t.Errorf("status = %s/%v, want open and held", door, held)
	}
	if got := d.DPS(true, t0.Add(time.Minute), heldOpen); got != (DoorResult{Alarm: AlarmHeldClear, StopTimer: true}) {
		t.Errorf("close = %+v, want held_clear and the timer stopped", got)
	}
	if door, held := d.Status(true); door != statuskv.DoorClosed || held {
		t.Errorf("status = %s/%v, want closed, not held", door, held)
	}
}

// A timer that fires after the door closed raises nothing.
func TestDoorLateTimerAfterClose(t *testing.T) {
	var d Door
	d.Grant(t0)
	d.DPS(false, t0, heldOpen)
	d.DPS(true, t0.Add(time.Second), heldOpen)
	if got := d.HeldTimer(); got.Alarm != "" {
		t.Errorf("late timer = %+v, want nothing", got)
	}
}

func TestDoorRexAndGrace(t *testing.T) {
	var d Door
	d.REX(t0)
	if !d.Authorized(t0.Add(AccessGrace - time.Second)) {
		t.Error("REX window should still be open just inside the grace")
	}
	if d.Authorized(t0.Add(AccessGrace)) {
		t.Error("REX window should be shut at the grace")
	}
	if got := d.DPS(false, t0.Add(AccessGrace), heldOpen); got.Alarm != AlarmForced {
		t.Errorf("open at the end of the grace = %+v, want forced", got)
	}
}

// No held-open threshold: an authorized open starts no timer.
func TestDoorNoHeldOpenWatch(t *testing.T) {
	var d Door
	d.Grant(t0)
	if got := d.DPS(false, t0, 0); got != (DoorResult{StopTimer: true}) {
		t.Errorf("authorized open = %+v, want only a stop", got)
	}
}

func TestDoorNoEntry(t *testing.T) {
	var d Door
	d.Grant(t0)
	if d.NoEntry(t0.Add(time.Second), true) {
		t.Error("no_entry inside the grace window")
	}
	if d.NoEntry(t0.Add(time.Minute), false) {
		t.Error("no_entry on a door whose open is unobservable")
	}
	if !d.NoEntry(t0.Add(time.Minute), true) {
		t.Error("no no_entry after an unused grant")
	}
	if d.NoEntry(t0.Add(2*time.Minute), true) {
		t.Error("no_entry twice for one grant")
	}

	var used Door
	used.Grant(t0)
	used.DPS(false, t0.Add(time.Second), heldOpen)
	if used.NoEntry(t0.Add(time.Minute), true) {
		t.Error("no_entry after the grant was used")
	}
}

func TestDoorStatusUnknown(t *testing.T) {
	var d Door
	if door, _ := d.Status(true); door != statuskv.DoorUnknown {
		t.Errorf("before any edge: %s, want unknown", door)
	}
	d.DPS(true, t0, heldOpen) // a "closed" report that is not a transition
	if door, _ := d.Status(true); door != statuskv.DoorClosed {
		t.Errorf("after a closed report: %s, want closed", door)
	}
	if door, _ := d.Status(false); door != statuskv.DoorUnknown {
		t.Errorf("without a door-input driver: %s, want unknown", door)
	}
}
