package core

import (
	"time"

	"github.com/stone-age-io/access-control/internal/policy"
)

// PolicyLoading is the policy state in which this box has no policy yet: it
// booted with neither a live sync nor an offline cache (see CommandRefusal).
const PolicyLoading = "loading"

// Command refusals (see CommandRefusal).
const (
	RefuseNotDriven = "not driven here"
	RefuseNoPolicy  = "policy not synced"
)

// Portals is the runtime state of the portals this box drives: each one's
// posture override (set by a command, never written back to policy) and its
// door, and the status last published for it. Like Model, it is not safe for
// concurrent use; the caller guards it.
//
// Methods that need policy take the Model. They decide; the caller does the
// I/O the decision asks for (pulse a lock, emit an event, run a timer).
type Portals struct {
	overrides map[string]string       // portal -> runtime posture override
	doors     map[string]*Door        // portal -> door-state machine, created on first use
	published map[string]PortalStatus // portal -> status last published (change detection)
}

// NewPortals returns empty portal state: no overrides, every door unknown.
func NewPortals() *Portals {
	return &Portals{
		overrides: make(map[string]string),
		doors:     make(map[string]*Door),
		published: make(map[string]PortalStatus),
	}
}

// door returns the portal's door, creating it on first use.
func (p *Portals) door(portal string) *Door {
	d := p.doors[portal]
	if d == nil {
		d = &Door{}
		p.doors[portal] = d
	}
	return d
}

// Door returns a copy of the portal's door and whether it has one yet.
func (p *Portals) Door(portal string) (Door, bool) {
	d := p.doors[portal]
	if d == nil {
		return Door{}, false
	}
	return *d, true
}

// Forget drops a portal's door and its published status, when this box stops
// driving it. The override stays: a portal re-armed after a binding change
// keeps it.
func (p *Portals) Forget(portal string) {
	delete(p.doors, portal)
	delete(p.published, portal)
}

// Hold says how to hold a portal's strike: held open only while its effective
// posture is unlocked. Every other posture is enforced at the next tap, so it
// releases the hold. ok is false when the posture is indeterminate (an auto
// schedule not loaded yet): keep the previous hold rather than flap during a
// re-sync.
func (p *Portals) Hold(m *Model, portal string, at time.Time) (held, ok bool) {
	posture, _, resolved := p.Posture(m, portal, at)
	return posture == policy.PostureUnlocked, resolved
}

// PortalStatus is what a portal's status shadow says: its door (statuskv.Door*),
// effective posture and where that came from, and whether a held-open alarm is
// active. The write time is not in it, so an unchanged status is not rewritten.
type PortalStatus struct {
	Door, Posture, Source string
	Held                  bool
}

// Status returns the portal's status now and whether it differs from the last
// status this returned for it (which it then records as published), so the
// hold-eval tick never churns the status bucket. An unresolved posture reports
// the safe standing value, a fine display value. observable says whether this
// box can read a door contact at all (see Door.Status).
func (p *Portals) Status(m *Model, portal string, at time.Time, observable bool) (s PortalStatus, changed bool) {
	s.Posture, s.Source, _ = p.Posture(m, portal, at)
	d, _ := p.Door(portal) // none yet: the zero door, unknown and not held
	s.Door, s.Held = d.Status(observable)
	if prev, ok := p.published[portal]; ok && prev == s {
		return s, false
	}
	p.published[portal] = s
	return s, true
}

// Override returns the portal's runtime posture override, "" for none.
func (p *Portals) Override(portal string) string { return p.overrides[portal] }

// SetOverride installs a runtime posture override.
func (p *Portals) SetOverride(portal, posture string) { p.overrides[portal] = posture }

// ClearOverride removes a runtime posture override, reverting the portal to its
// scheduled or standing posture.
func (p *Portals) ClearOverride(portal string) { delete(p.overrides, portal) }

// Posture returns the portal's effective posture at the given instant: its
// override, else the scheduled posture while its window is open, else the
// standing posture. See Model.ResolvePosture for source and resolved.
func (p *Portals) Posture(m *Model, portal string, at time.Time) (posture, source string, resolved bool) {
	return m.ResolvePosture(portal, p.overrides[portal], at)
}

// Tap decides a credential presented at a portal. An unresolved posture falls
// back to standing (fail-safe). On an allow it opens the door's grant window,
// so the imminent open reads as authorized, and the caller pulses the lock for
// the decision's Pulse seconds.
func (p *Portals) Tap(m *Model, portal, cred string, at time.Time) policy.Decision {
	posture, _, _ := p.Posture(m, portal, at)
	d := m.Decide(posture, cred, portal, at)
	if d.Allow {
		p.door(portal).Grant(at)
	}
	return d
}

// CommandRefusal is the gate every command that drives a portal's lock passes
// (a posture override, its clear, and a commanded grant). It returns why the
// command is refused, or "" to accept it.
//
// A box hears commands for every portal at its location, including ones other
// boxes drive; acting on those would double-emit state events and stray
// overrides, so drives must be true. And a box with no policy yet (one that
// armed its portals from the bindings snapshot) has their hardware but no
// posture and no lockdown, so an unlocked override or a door-pop there would act
// on a door whose policy it has never seen. A full cache load counts as policy.
func CommandRefusal(drives bool, policyState string) string {
	if !drives {
		return RefuseNotDriven
	}
	if policyState == PolicyLoading {
		return RefuseNoPolicy
	}
	return ""
}

// CommandGrant decides a commanded grant (a door-pop or a badge remote unlock)
// at the portal's effective posture, and how long to pulse on an allow:
// seconds, or the decision's pulse when seconds is not positive. It changes no
// state. After the pulse succeeds the caller calls Granted, so a pulse that
// failed opens no grant window.
//
// The posture gate (policy.DecideCommandGrant) refuses under an effective
// lockdown or disabled posture. This is the only place that can enforce a
// runtime override, which never leaves the box.
func (p *Portals) CommandGrant(m *Model, portal string, seconds int, at time.Time) (d policy.Decision, posture, source string, pulse int) {
	posture, source, _ = p.Posture(m, portal, at) // unresolved falls back to standing (fail-safe), as Tap
	d = m.DecideCommandGrant(posture, portal)
	if !d.Allow {
		return d, posture, source, 0
	}
	pulse = seconds
	if pulse <= 0 {
		pulse = d.Pulse
	}
	return d, posture, source, pulse
}

// Granted opens the door's grant window after a commanded grant's pulse.
func (p *Portals) Granted(portal string, at time.Time) { p.door(portal).Grant(at) }

// REX opens the door's authorized-open window after a request-to-exit press, so
// an egress doesn't read as forced. By default that is all: egress is
// mechanical. A portal bound with rex_unlock also has its strike released, so
// unlock is true and the caller pulses the lock for the portal's pulse seconds.
func (p *Portals) REX(m *Model, portal string, at time.Time) (unlock bool, pulse int) {
	p.door(portal).REX(at)
	if b, ok := m.Binding(portal); !ok || !b.RexUnlock {
		return false, 0
	}
	if ap, ok := m.Portal(portal); ok {
		pulse = ap.PulseSeconds
	}
	return true, pulse
}

// DPS folds a door-position report into the portal's door. See Door.DPS.
func (p *Portals) DPS(portal string, closed bool, at time.Time, heldOpen time.Duration) DoorResult {
	return p.door(portal).DPS(closed, at, heldOpen)
}

// HeldTimer is the portal's held-open timer firing. A portal with no door (it
// was forgotten while the timer ran) does nothing. See Door.HeldTimer.
func (p *Portals) HeldTimer(portal string) DoorResult {
	d := p.doors[portal]
	if d == nil {
		return DoorResult{}
	}
	return d.HeldTimer()
}

// NoEntry reports, once, a grant at the portal that nobody walked through. See
// Door.NoEntry.
func (p *Portals) NoEntry(portal string, at time.Time, observable bool) bool {
	d := p.doors[portal]
	return d != nil && d.NoEntry(at, observable)
}
