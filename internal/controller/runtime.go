package controller

import (
	"context"
	"sync"
	"time"

	"github.com/stone-age-io/access-control/internal/core"
	"github.com/stone-age-io/access-control/internal/drivers"
	"github.com/stone-age-io/access-control/internal/logger"
	"github.com/stone-age-io/access-control/internal/metrics"
	"github.com/stone-age-io/access-control/internal/policy"
	"github.com/stone-age-io/access-control/internal/statuskv"
	"github.com/stone-age-io/access-control/internal/subjects"
)

// Alarm types carried in an alarm event's payload "type" field. The rules that
// raise them live in core; these names keep this package's callers unchanged.
const (
	AlarmForced    = core.AlarmForced
	AlarmHeld      = core.AlarmHeld
	AlarmHeldClear = core.AlarmHeldClear
	AlarmIntrusion = core.AlarmIntrusion
	AlarmNoEntry   = core.AlarmNoEntry
)

// Door-monitoring timing. Vars (not consts) so tests can shorten them — same
// pattern as the KV watch backoff in policystore.go. The authorized-open grace
// after a grant or REX is core.AccessGrace.
var (
	// heldOpenUnit multiplies a portal's held_open_seconds into a duration.
	heldOpenUnit = time.Second
	// holdEvalInterval is how often the runtime re-reconciles each portal's strike
	// hold to its effective posture — the no-event fallback that flips scheduled
	// posture at window boundaries. It is the controller's third deliberate timer
	// exception (with the DOTL timer and the heartbeat); commands and arming
	// reconcile holds immediately, so this only has to be tight enough for time
	// boundaries, and schedules are minute-grained. A var so tests can shorten it.
	holdEvalInterval = 10 * time.Second
)

// doorMonitor is a portal's door-state machine (core.Door, which holds the
// rules) and the door-open-too-long (DOTL) timer it asks for. Guarded by
// Runtime.mu — the tap/input loop and the DOTL timer goroutine both touch it.
type doorMonitor struct {
	door  core.Door
	timer *time.Timer
}

// portalShadow is the last status the runtime published for a portal. The runtime
// only writes status when these semantic fields change, so the periodic hold-eval
// reconcile never churns the status bucket with timestamp-only updates.
type portalShadow struct {
	door    string
	posture string
	source  string // posture provenance — so a standing→override flip at the same value still writes
	held    bool
}

// auxOutputState is the runtime's view of a driven aux output relay.
type auxOutputState struct {
	lock         drivers.LockDriver
	location     string
	pulseSeconds int
	energized    bool // standing held state (on/off; a pulse is momentary, not tracked)
}

// auxInputState is the runtime's view of a driven aux input (location + last
// published value for dedup).
type auxInputState struct {
	location string
	active   bool
}

// Runtime is the edge controller's event loop. It is purely event-driven: it
// reacts to taps, door inputs, commands, and fire signals. For each tap it
// resolves the effective posture, decides locally, emits one tap event, and
// pulses the lock on allow. Door inputs drive forced/held-open detection.
//
// It grows no polling ticker; the one exception is the per-door DOTL timer
// (held-open detection), which is hardware-local timing, not policy.
type Runtime struct {
	location string
	store    *PolicyStore
	reader   drivers.ReaderDriver
	input    drivers.DoorInput
	locks    map[string]drivers.LockDriver
	emit     Emitter
	subs     subjects.Subjects
	log      *logger.Logger
	m        *metrics.Metrics

	mu        sync.RWMutex
	overrides map[string]string       // portal -> runtime posture override (command-driven)
	fire      map[string]bool         // location -> fire-alarm-input active (suppresses alarms)
	monitors  map[string]*doorMonitor // portal -> door-state machine
	shadow    map[string]portalShadow // portal -> last status published (change detection)

	auxOutputs map[string]*auxOutputState // aux output code -> driven relay
	auxInputs  map[string]*auxInputState  // aux input code -> observed line

	statusWriter *StatusWriter // upward live-state channel; nil = not publishing status

	// tickHook, if set, is invoked on each hold-eval tick. The AreaManager wires it
	// to its Notify so scheduled-arm window boundaries refresh area shadows on the
	// existing timer — no new ticker (D5).
	tickHook func(time.Time)

	// Recent-activity rings for the opt-in diagnostics page. Guarded by their own
	// mutexes (inside ring), never r.mu, so appends on the tap/alarm path never
	// contend with the decision read lock.
	decisions *ring[DecisionRecord]
	alarms    *ring[AlarmRecord]
}

// NewRuntime wires the tap loop. locks maps portal code to its lock driver; it
// may be nil/empty when locks are armed later via SetLock (the portal reconciler
// does this as portals appear in policy). The map is copied, so the caller keeps
// ownership of theirs. input is the door-monitoring source (DPS/REX); it may be
// nil on a controller without door monitoring wired.
func NewRuntime(location string, store *PolicyStore, reader drivers.ReaderDriver, input drivers.DoorInput, locks map[string]drivers.LockDriver, emit Emitter, subs subjects.Subjects, log *logger.Logger, m *metrics.Metrics) *Runtime {
	owned := make(map[string]drivers.LockDriver, len(locks))
	for code, lock := range locks {
		owned[code] = lock
	}
	return &Runtime{
		location:   location,
		store:      store,
		reader:     reader,
		input:      input,
		locks:      owned,
		emit:       emit,
		subs:       subs,
		log:        log.With("component", "runtime"),
		m:          m,
		overrides:  make(map[string]string),
		fire:       make(map[string]bool),
		monitors:   make(map[string]*doorMonitor),
		shadow:     make(map[string]portalShadow),
		auxOutputs: make(map[string]*auxOutputState),
		auxInputs:  make(map[string]*auxInputState),
		decisions:  newRing[DecisionRecord](recentRingSize),
		alarms:     newRing[AlarmRecord](recentRingSize),
	}
}

// SetStatusWriter attaches the upward status channel. Optional: when nil (e.g. in
// tests) the runtime simply publishes no live state. Set once at wiring time.
func (r *Runtime) SetStatusWriter(w *StatusWriter) { r.statusWriter = w }

// SetTickHook registers a callback fired on each hold-eval tick. Set once at
// wiring time (the AreaManager uses it to refresh arm shadows at schedule
// boundaries without adding a timer).
func (r *Runtime) SetTickHook(fn func(time.Time)) { r.tickHook = fn }

// SetLock arms (or replaces) the lock driver for a portal. Called by the portal
// reconciler when a portal appears in or changes type within policy.
func (r *Runtime) SetLock(portal string, lock drivers.LockDriver) {
	r.mu.Lock()
	r.locks[portal] = lock
	r.mu.Unlock()
}

// DeleteLock disarms the lock driver for a portal. Called by the reconciler when
// a portal is unassigned or removed from policy. It also tears down the portal's
// door monitor (and its DOTL timer), tying monitor lifecycle to arming.
func (r *Runtime) DeleteLock(portal string) {
	r.mu.Lock()
	delete(r.locks, portal)
	delete(r.shadow, portal)
	if m := r.monitors[portal]; m != nil {
		if m.timer != nil {
			m.timer.Stop()
		}
		delete(r.monitors, portal)
	}
	r.mu.Unlock()
	// The writer owns its keys' lifecycle: drop the shadow when the portal leaves.
	if r.statusWriter != nil {
		r.statusWriter.DeletePortal(portal)
	}
}

// lockFor returns the lock driver for a portal under the read lock. The tap loop
// and command handlers run concurrently with the reconciler mutating r.locks, so
// every read of the map goes through here.
func (r *Runtime) lockFor(portal string) (drivers.LockDriver, bool) {
	r.mu.RLock()
	lock, ok := r.locks[portal]
	r.mu.RUnlock()
	return lock, ok
}

// applyHold reconciles one portal's physical strike hold to its effective
// posture: the strike is held open only while effectively unlocked (B). Every
// other posture (secure/free_access/lockdown/disabled) is enforced lazily at the
// next tap, so it just releases the hold. An indeterminate posture (auto schedule
// not loaded yet) keeps the previous hold to avoid flapping during a re-sync.
// A no-op for portals this controller does not drive.
func (r *Runtime) applyHold(portal string, at time.Time) {
	lock, ok := r.lockFor(portal)
	if !ok {
		return
	}
	posture, _, resolved := r.effectivePosture(portal, at)
	if resolved {
		if err := lock.SetHeld(posture == policy.PostureUnlocked); err != nil {
			r.log.Error("failed to set lock hold", "portal", portal, "error", err)
		}
	}
	// Publish live status regardless of hold resolution: an unresolved posture
	// still reports the safe standing value, and door/held are independent of it.
	r.writeStatus(portal, at)
}

// writeStatus publishes a portal's current shadow to the upward status channel,
// but only when its door/posture/held actually change — so the periodic hold-eval
// reconcile never churns the bucket with timestamp-only updates. A no-op without
// a status writer (e.g. in tests).
func (r *Runtime) writeStatus(portal string, at time.Time) {
	if r.statusWriter == nil {
		return
	}
	posture, source, _ := r.effectivePosture(portal, at) // standing value if unresolved — a fine display value
	location, _ := r.portalAddr(portal)

	r.mu.Lock()
	door, held := statuskv.DoorUnknown, false
	if m := r.monitors[portal]; m != nil {
		door, held = m.door.Status(r.input != nil)
	}
	cur := portalShadow{door: door, posture: posture, source: source, held: held}
	if prev, ok := r.shadow[portal]; ok && prev == cur {
		r.mu.Unlock()
		return // unchanged — skip the write (no churn on the hold-eval tick)
	}
	r.shadow[portal] = cur
	r.mu.Unlock()

	r.statusWriter.SetPortal(portal, location, door, posture, source, held, at)
}

// reconcileHolds reconciles every driven portal's strike hold to effective
// posture. It snapshots the portal set under the read lock, then applies holds
// without holding it (SetHeld may touch hardware). Driven off the hold-eval
// ticker and exercised directly by tests.
func (r *Runtime) reconcileHolds(at time.Time) {
	r.mu.RLock()
	portals := make([]string, 0, len(r.locks))
	for code := range r.locks {
		portals = append(portals, code)
	}
	r.mu.RUnlock()
	for _, portal := range portals {
		r.applyHold(portal, at)
		r.sweepNoEntry(portal, at)
	}
}

// sweepNoEntry emits a no_entry alarm for a portal whose grant window has expired
// with no door-open observed — "access granted, nobody came through".
//
// It rides the hold-eval loop rather than arming a per-grant timer. The controller
// keeps exactly three timers by design (the DOTL AfterFunc, the heartbeat, and this
// tick), and a second per-door timer would add a fourth kind for no benefit: the
// grace window and the tick are both 10s, so a grant that goes unused is reported
// 10–20s later. That sampling imprecision is irrelevant for "nobody walked through",
// and it is the same trade scheduled-posture holds already accept.
//
// A portal whose door-open is unobservable can never clear a grant, so it would
// report no_entry on EVERY one. Two independent things have to be true for an
// open to be observable, and the gate below checks both:
//
//	b.DpsInput != 0   the portal's policy binding declares a door contact
//	r.input != nil    this controller has a driver that can actually read one
//
// Checking only the first was a bug with a narrow but important blast radius.
// The two conditions agree on real hardware, and diverge exactly under
// driver: mock — which has a lock but no inputs, and which is what every demo,
// every dev box and the whole `reader: nats` simulation path runs. There, the
// seeded portals all declare a DPS, nothing ever reports an open, and every
// single granted tap produced a no_entry alarm 10-20s later. They land in the
// Alarm Console unacknowledged, so a busy demo buried the forced/held/intrusion
// alarms it was staged to show under a few hundred an hour of noise.
//
// r.input != nil is the same test writeStatus uses to decide whether door state
// is knowable (core.Door.Status); this is that question asked about the same
// fact.
func (r *Runtime) sweepNoEntry(portal string, at time.Time) {
	b, ok := r.store.Binding(portal)
	observable := r.input != nil && ok && b.DpsInput != 0

	r.mu.Lock()
	m := r.monitors[portal]
	noEntry := m != nil && m.door.NoEntry(at, observable) // clears it: one alarm per grant
	r.mu.Unlock()

	if noEntry {
		r.EmitAlarm(portal, AlarmNoEntry, at)
	}
}

// ApplyHold reconciles a single portal's strike hold to its current effective
// posture immediately. The portal reconciler calls it right after arming so a
// portal's physical state is correct at once, not only on the next hold-eval tick.
func (r *Runtime) ApplyHold(portal string) {
	r.applyHold(portal, time.Now().UTC())
}

// Run consumes taps and door inputs until the context is cancelled or the reader
// channel closes. A nil DoorInput yields a nil channel, which is never selected.
func (r *Runtime) Run(ctx context.Context) error {
	taps := r.reader.Taps()
	var inputs <-chan drivers.InputEvent
	if r.input != nil {
		inputs = r.input.Inputs()
	}
	holdTicker := time.NewTicker(holdEvalInterval)
	defer holdTicker.Stop()
	r.log.Info("tap loop started", "location", r.location)
	for {
		select {
		case <-ctx.Done():
			return nil
		case tap, ok := <-taps:
			if !ok {
				r.log.Info("reader closed; tap loop stopping")
				return nil
			}
			r.handleTap(tap)
		case ev, ok := <-inputs:
			if !ok {
				inputs = nil // input source closed; stop selecting it
				continue
			}
			r.handleInput(ev)
		case <-holdTicker.C:
			// No-event fallback: flip scheduled-posture holds at window boundaries,
			// and nudge the area manager so scheduled-arm boundaries refresh shadows.
			now := time.Now().UTC()
			r.reconcileHolds(now)
			if r.tickHook != nil {
				r.tickHook(now)
			}
		}
	}
}

func (r *Runtime) handleTap(tap drivers.Tap) {
	posture, _, _ := r.effectivePosture(tap.Portal, tap.At) // unresolved falls back to standing (fail-safe)
	d := r.store.Decide(posture, tap.Credential, tap.Portal, tap.At)
	r.m.IncDecision(d.Allow, d.Reason)
	r.decisions.add(DecisionRecord{
		At: tap.At, Portal: tap.Portal, Cred: tap.Credential,
		User: d.User, Allow: d.Allow, Reason: d.Reason,
	})

	location, ptype := r.portalAddr(tap.Portal)
	if ptype != "" {
		if err := r.emit.Emit(r.subs.EventTap(location, ptype, tap.Portal), TapEvent{
			Cred:   tap.Credential,
			User:   d.User,
			Allow:  d.Allow,
			Reason: d.Reason,
			TS:     tap.At.UTC().Format(time.RFC3339),
			Source: tap.Source,
		}); err != nil {
			r.log.Error("failed to emit tap event", "portal", tap.Portal, "error", err)
		} else {
			r.m.IncEventPublished("tap")
		}
	} else {
		r.log.Warn("unknown portal type; tap event not emitted", "portal", tap.Portal)
	}

	r.log.Info("tap decided",
		"location", location, "portal", tap.Portal, "cred", tap.Credential,
		"allow", d.Allow, "reason", d.Reason, "user", d.User)

	if d.Allow {
		// Open the grant window so the imminent door-open reads as authorized,
		// not forced.
		r.noteGrant(tap.Portal, tap.At)
		if lock, ok := r.lockFor(tap.Portal); ok {
			if err := lock.Pulse(d.Pulse); err != nil {
				r.log.Error("lock pulse failed", "portal", tap.Portal, "error", err)
			}
		} else {
			r.log.Warn("granted but no lock driver for portal", "portal", tap.Portal)
		}
	}
}

// handleInput processes one door-monitoring transition (DPS/REX). Runs on the
// run loop goroutine.
func (r *Runtime) handleInput(ev drivers.InputEvent) {
	switch ev.Kind {
	case drivers.InputDPS:
		r.handleDPS(ev.Portal, ev.Closed, ev.At)
	case drivers.InputREX:
		if ev.Active {
			r.noteREX(ev.Portal, ev.At)
			r.maybeRexUnlock(ev.Portal)
		}
	case drivers.InputAux:
		r.setAuxInput(ev.Portal, ev.Active, ev.At)
	default:
		r.log.Warn("unknown door input kind; ignoring", "portal", ev.Portal, "kind", ev.Kind)
	}
}

// handleDPS folds a door-position transition into the portal's core.Door (see
// Door.DPS for the rules) and does what it asks: emit an alarm, stop or start the
// DOTL timer. The machine is stepped under the lock, but events are emitted after
// releasing it (EmitAlarm takes the read lock, and RWMutex is not reentrant).
func (r *Runtime) handleDPS(portal string, closed bool, at time.Time) {
	var heldOpen time.Duration // zero, for an unknown portal: no held-open watch
	if b, ok := r.store.Binding(portal); ok {
		heldOpen = time.Duration(b.HeldOpenSeconds) * heldOpenUnit
	}

	r.mu.Lock()
	m := r.monitorFor(portal)
	res := m.door.DPS(closed, at, heldOpen)
	r.runDOTL(portal, m, res)
	r.mu.Unlock()

	switch res.Alarm {
	case AlarmForced:
		r.EmitAlarm(portal, AlarmForced, at)
		r.maybeForcedIntrusion(portal, at)
	case AlarmHeldClear:
		r.EmitAlarm(portal, AlarmHeldClear, at)
	}
	// Publish the current door state (deduped): also surfaces the first edge of a
	// non-transition (e.g. a "closed" report that confirms the unknown state).
	r.writeStatus(portal, at)
}

// runDOTL stops and starts the portal's door-open-too-long timer as a door
// result asks. Must be called holding r.mu.
func (r *Runtime) runDOTL(portal string, m *doorMonitor, res core.DoorResult) {
	if res.StopTimer && m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	if res.Timer > 0 {
		m.timer = time.AfterFunc(res.Timer, func() { r.onDOTL(portal) })
	}
}

// onDOTL fires when a door has been open past its threshold. The door raises a
// held-open alarm once per open episode, only if it is still open. Runs on the
// timer goroutine.
func (r *Runtime) onDOTL(portal string) {
	r.mu.Lock()
	var res core.DoorResult
	if m := r.monitors[portal]; m != nil {
		res = m.door.HeldTimer()
	}
	r.mu.Unlock()
	if res.Alarm == "" {
		return
	}
	now := time.Now().UTC()
	r.EmitAlarm(portal, res.Alarm, now)
	r.writeStatus(portal, now)
}

// noteGrant opens the authorized-open window after a grant or commanded unlock,
// and marks the grant as awaiting its door-open (see sweepNoEntry).
func (r *Runtime) noteGrant(portal string, at time.Time) {
	r.mu.Lock()
	r.monitorFor(portal).door.Grant(at)
	r.mu.Unlock()
}

// noteREX opens the authorized-open window after a request-to-exit press, so an
// egress doesn't read as forced.
func (r *Runtime) noteREX(portal string, at time.Time) {
	r.mu.Lock()
	r.monitorFor(portal).door.REX(at)
	r.mu.Unlock()
}

// maybeRexUnlock pulses the strike on a REX press when the portal is configured
// for it (rex_unlock). By default REX only opens the authorized-open window (so
// egress doesn't read as forced) and egress is mechanical; with rex_unlock the
// controller also releases the electric strike for the portal's pulse duration.
func (r *Runtime) maybeRexUnlock(portal string) {
	b, ok := r.store.Binding(portal)
	if !ok || !b.RexUnlock {
		return
	}
	lock, ok := r.lockFor(portal)
	if !ok {
		return
	}
	pulse := 0
	if ap, ok := r.store.Portal(portal); ok {
		pulse = ap.PulseSeconds
	}
	if err := lock.Pulse(pulse); err != nil {
		r.log.Error("rex unlock pulse failed", "portal", portal, "error", err)
	}
}

// monitorFor returns the portal's door monitor, creating it on first use. Must be
// called holding r.mu.
func (r *Runtime) monitorFor(portal string) *doorMonitor {
	m := r.monitors[portal]
	if m == nil {
		m = &doorMonitor{}
		r.monitors[portal] = m
	}
	return m
}

// effectivePosture returns the effective posture for a portal at the given
// instant — a runtime command override, else the scheduled posture while its
// window is open, else the standing posture (resolved together under the store
// lock) — plus a source (statuskv.PostureSource*) naming which of the three
// produced it. The bool is false only when an auto_schedule is configured but not
// yet loaded: the posture is still the safe standing value, but the hold reconciler
// treats it as "keep previous" rather than flap. Unknown portals return
// ("", standing, true).
func (r *Runtime) effectivePosture(portal string, at time.Time) (posture, source string, resolved bool) {
	r.mu.RLock()
	override := r.overrides[portal] // "" when absent
	r.mu.RUnlock()
	return r.store.ResolvePosture(portal, override, at)
}

// portalAddr resolves a portal's location and type for subject construction. It
// falls back to the controller's configured location; an unknown portal yields
// an empty type, which callers treat as "can't build a subject" (skip + log).
func (r *Runtime) portalAddr(portal string) (location, ptype string) {
	location = r.location
	if ap, ok := r.store.Portal(portal); ok {
		if ap.Location != "" {
			location = ap.Location
		}
		ptype = ap.Type
	}
	return location, ptype
}

// drives reports whether this controller physically drives the given portal (it
// has a lock for it). Command subscriptions are location-wildcarded, so a
// controller hears commands for every portal at its location, including ones
// other controllers drive; acting on those would double-emit state events and
// stray overrides. Commands for portals we don't drive are silently ignored.
func (r *Runtime) drives(portal string) bool {
	_, ok := r.lockFor(portal)
	return ok
}

// acceptCommand is the gate every command that drives a portal's lock passes
// (cmd.posture, its clear, and cmd.grant). Beyond drives, it refuses while the
// store holds no policy: a box that armed its portals from the bindings snapshot
// has their hardware but no posture and no lockdown, so an unlocked override or a
// door-pop there would act on a door whose policy this box has never seen. A full
// cache load counts as policy. Commands are fire-and-forget, so the refusal is a
// log line.
func (r *Runtime) acceptCommand(portal, command string) bool {
	if !r.drives(portal) {
		r.log.Debug("ignoring command for portal not driven here", "command", command, "portal", portal)
		return false
	}
	if state, _ := r.store.SyncStatus(); state == "loading" {
		r.log.Warn("refusing command: policy not synced", "command", command, "portal", portal)
		return false
	}
	return true
}

// SetPosture installs a runtime posture override for a portal and emits a state
// event. Used by the command handler. The override is operational state and is
// never written back to PocketBase. Ignored for portals this controller does
// not drive (another controller at the location owns them).
func (r *Runtime) SetPosture(portal, posture, actor, reason string, at time.Time) {
	if !r.acceptCommand(portal, "posture") {
		return
	}
	r.mu.Lock()
	r.overrides[portal] = posture
	r.mu.Unlock()
	r.applyHold(portal, at) // reflect the override on the strike now (lockdown is instant)
	r.emitState(portal, posture, actor, reason, at)
}

// ClearPosture removes a runtime override, reverting to the standing posture,
// and emits a state event reflecting the now-effective posture. Ignored for
// portals this controller does not drive.
func (r *Runtime) ClearPosture(portal, actor, reason string, at time.Time) {
	if !r.acceptCommand(portal, "posture-clear") {
		return
	}
	r.mu.Lock()
	delete(r.overrides, portal)
	r.mu.Unlock()
	r.applyHold(portal, at) // strike follows the now-effective (scheduled/standing) posture
	effective, _, _ := r.effectivePosture(portal, at)
	r.emitState(portal, effective, actor, reason, at)
}

// Grant momentarily energizes the strike for a portal (a command-driven pulse,
// distinct from a standing posture change) and emits a tap-style audit event so
// the operator-initiated open is attributable in the timeline. A non-positive
// seconds falls back to the portal's configured pulse.
//
// source names the remote surface that issued the grant (a subjects.Source*
// value); empty means an operator command, which is what every publisher before
// the badge tier sent.
//
// The grant passes the portal's posture gate first (policy.DecideCommandGrant):
// under an effective lockdown or disabled posture it is refused, the strike is not
// touched, and the tap event records the denial. This is the only place that can
// enforce a cmd.posture override, which never leaves this process. accessd's
// badge path decides over KV and so sees standing and scheduled posture only. The
// gate is the same for every source; see DecideCommandGrant for why operator
// door-pops are not exempt.
func (r *Runtime) Grant(portal string, seconds int, actor, reason, source string) {
	if !r.acceptCommand(portal, "grant") {
		return
	}
	if source == "" {
		source = subjects.SourceCommand
	}
	now := time.Now().UTC()
	posture, postureSource, _ := r.effectivePosture(portal, now) // unresolved falls back to standing (fail-safe), as handleTap
	d := r.store.DecideCommandGrant(posture, portal)
	if !d.Allow {
		r.log.Warn("command grant refused",
			"portal", portal, "posture", posture, "postureSource", postureSource,
			"decision", d.Reason, "actor", actor, "source", source, "reason", reason)
		r.emitGrantEvent(portal, actor, source, d, now)
		return
	}

	if seconds <= 0 {
		seconds = d.Pulse
	}
	lock, _ := r.lockFor(portal) // acceptCommand guaranteed presence above
	if err := lock.Pulse(seconds); err != nil {
		r.log.Error("command grant pulse failed", "portal", portal, "error", err)
		return
	}
	// A commanded grant is an authorized open, like a credential grant.
	r.noteGrant(portal, now)
	r.log.Info("command grant", "portal", portal, "seconds", seconds, "actor", actor, "reason", reason)
	r.emitGrantEvent(portal, actor, source, d, now)
}

// emitGrantEvent records a commanded grant, allowed or refused, as a tap event.
// Operator-initiated grants belong in the access trail, and so do refused ones:
// a door-pop bounced by a lockdown is exactly what an investigator asks about.
// Source marks it as a commanded open rather than a card read. Without it the two
// are separable only by string-prefixing the actor, which is exactly the forensic
// question Source exists to answer. There is no cred, so the entry-disarm sink
// ignores it either way.
func (r *Runtime) emitGrantEvent(portal, actor, source string, d policy.Decision, at time.Time) {
	location, ptype := r.portalAddr(portal)
	if ptype == "" {
		return
	}
	if err := r.emit.Emit(r.subs.EventTap(location, ptype, portal), TapEvent{
		User:   actor,
		Allow:  d.Allow,
		Reason: d.Reason,
		TS:     at.Format(time.RFC3339),
		Source: source,
	}); err != nil {
		r.log.Error("failed to emit command-grant event", "portal", portal, "error", err)
	} else {
		r.m.IncEventPublished("tap")
	}
}

// SetAuxOutput arms (or replaces) a driven aux output relay and publishes its
// initial (de-energized) status. Called by the AuxManager on arm.
func (r *Runtime) SetAuxOutput(code, location string, pulseSeconds int, lock drivers.LockDriver) {
	r.mu.Lock()
	r.auxOutputs[code] = &auxOutputState{lock: lock, location: location, pulseSeconds: pulseSeconds}
	r.mu.Unlock()
	if r.statusWriter != nil {
		r.statusWriter.SetAuxOutput(code, location, false, time.Now().UTC())
	}
}

// DeleteAuxOutput disarms a driven aux output and drops its shadow key.
func (r *Runtime) DeleteAuxOutput(code string) {
	r.mu.Lock()
	delete(r.auxOutputs, code)
	r.mu.Unlock()
	if r.statusWriter != nil {
		r.statusWriter.DeleteAuxOutput(code)
	}
}

// ArmAuxInput records a driven aux input and publishes its initial (inactive)
// status. Called by the AuxManager on arm; transitions arrive via handleInput.
func (r *Runtime) ArmAuxInput(code, location string) {
	r.mu.Lock()
	r.auxInputs[code] = &auxInputState{location: location}
	r.mu.Unlock()
	if r.statusWriter != nil {
		r.statusWriter.SetAuxInput(code, location, false, time.Now().UTC())
	}
}

// DeleteAuxInput disarms a driven aux input and drops its shadow key.
func (r *Runtime) DeleteAuxInput(code string) {
	r.mu.Lock()
	delete(r.auxInputs, code)
	r.mu.Unlock()
	if r.statusWriter != nil {
		r.statusWriter.DeleteAuxInput(code)
	}
}

// DriveOutput drives a named aux output relay. "on"/"off" set the standing held
// state; "pulse" energizes momentarily (seconds<=0 falls back to the configured
// pulse). Ignored for aux outputs this controller does not drive (commands are
// location-wildcarded, like posture/grant).
func (r *Runtime) DriveOutput(code, action string, seconds int, actor, reason string) {
	r.mu.RLock()
	st, ok := r.auxOutputs[code]
	r.mu.RUnlock()
	if !ok {
		r.log.Debug("ignoring output command for aux output not driven here", "code", code)
		return
	}
	now := time.Now().UTC()
	switch action {
	case "on":
		if err := st.lock.SetHeld(true); err != nil {
			r.log.Error("aux output on failed", "code", code, "error", err)
			return
		}
		r.setAuxEnergized(code, st, true, now)
	case "off":
		if err := st.lock.SetHeld(false); err != nil {
			r.log.Error("aux output off failed", "code", code, "error", err)
			return
		}
		r.setAuxEnergized(code, st, false, now)
	case "pulse":
		sec := seconds
		if sec <= 0 {
			sec = st.pulseSeconds
		}
		if err := st.lock.Pulse(sec); err != nil {
			r.log.Error("aux output pulse failed", "code", code, "error", err)
			return
		}
		// Momentary: the standing energized state is unchanged.
	default:
		r.log.Warn("unknown aux output action; ignoring", "code", code, "action", action)
		return
	}
	r.log.Info("aux output driven", "code", code, "action", action, "actor", actor, "reason", reason)
}

// setAuxEnergized updates an aux output's standing state and publishes it.
func (r *Runtime) setAuxEnergized(code string, st *auxOutputState, energized bool, at time.Time) {
	r.mu.Lock()
	st.energized = energized
	loc := st.location
	r.mu.Unlock()
	if r.statusWriter != nil {
		r.statusWriter.SetAuxOutput(code, loc, energized, at)
	}
}

// setAuxInput records an aux input transition (deduped) and publishes it. On a
// rising edge it also evaluates whether the input should raise an intrusion alarm.
func (r *Runtime) setAuxInput(code string, active bool, at time.Time) {
	r.mu.Lock()
	st, ok := r.auxInputs[code]
	if !ok {
		r.mu.Unlock()
		r.log.Debug("aux input event for aux not driven here; ignoring", "code", code)
		return
	}
	if st.active == active {
		r.mu.Unlock()
		return // no change
	}
	st.active = active
	loc := st.location
	r.mu.Unlock()
	if r.statusWriter != nil {
		r.statusWriter.SetAuxInput(code, loc, active, at)
	}

	// A `fire` point is handled on BOTH edges — the clear matters as much as the
	// assert, since suppression must end when the evacuation does — so it is checked
	// here rather than inside maybeIntrusionAlarm, which only ever sees rising edges.
	// It is also not an intrusion point, so it returns rather than falling through.
	if _, ptype, ok := r.store.AuxInputMeta(code); ok && ptype == "fire" {
		r.publishFire(loc, active, at)
		return
	}

	if active {
		r.maybeIntrusionAlarm(code, at)
	}
}

// publishFire announces a location's fire-alarm-input state on
// {app}.{location}.evt.fire.
//
// It PUBLISHES rather than calling SetFire directly, and the publisher hears its own
// message back through the ordinary command subscription. That is deliberate: fire is
// location-scoped while the contact is wired to exactly one box, so every controller
// at the location has to learn about it, and the subject is how. Applying it locally
// as well would just be a second path to the same state — SetFire is idempotent, so
// the round trip costs nothing and keeps one code path.
//
// Fail-safe: a publish failure is logged, not retried. The next edge re-announces,
// and hardware — not this signal — is what actually frees egress.
func (r *Runtime) publishFire(location string, active bool, at time.Time) {
	if location == "" {
		location = r.location
	}
	if err := r.emit.Emit(r.subs.Fire(location), map[string]any{
		"active": active,
		"ts":     at.UTC().Format(time.RFC3339),
	}); err != nil {
		r.log.Error("failed to publish fire state", "location", location, "active", active, "error", err)
		return
	}
	r.m.IncEventPublished("fire")
	r.log.Info("fire input reported", "location", location, "active", active)
}

// maybeIntrusionAlarm raises an intrusion alarm for an aux input that just went
// active, based on its point type:
//
//   - monitor (or untyped): observe-only — no alarm (status already published).
//   - intrusion: alarm only while its area is armed.
//   - tamper_24h: alarm regardless of arm-state.
//
// Edge-triggered, like forced-door alarms: setAuxInput's no-change dedup means a
// continuously-asserted point alarms once, and a flapping point alarms once per
// active edge — exactly as a repeatedly-forced door does. There is no controller-
// side latch and no timer (D5: zero new timer types); the alarm is "latched" only
// in the sense that its events row stays unacknowledged until an operator acks it.
// A typed point with no area can't be addressed (the subject needs an area token),
// so it is skipped.
func (r *Runtime) maybeIntrusionAlarm(code string, at time.Time) {
	area, ptype, ok := r.store.AuxInputMeta(code)
	if !ok {
		return
	}
	switch ptype {
	case "tamper_24h":
		if area == "" {
			r.log.Debug("tamper_24h input has no area; cannot address alarm", "code", code)
			return
		}
		r.emitIntrusionAlarm(area, code, at)
	case "intrusion":
		if area == "" {
			r.log.Debug("intrusion input has no area; cannot address alarm", "code", code)
			return
		}
		if armed, _, _ := r.store.ResolveArmState(area, at); armed {
			r.emitIntrusionAlarm(area, code, at)
		}
	default:
		// monitor / untyped: observe-only.
	}
}

// maybeForcedIntrusion escalates a just-emitted forced-door event to an area
// intrusion alarm when the portal is a member of a currently-armed area. A portal
// has a reader, so — unlike a bare aux_input that trips on any open while armed —
// it trips intrusion only on an *unauthorized* open, which is exactly the forced
// condition handleDPS already detected (an authorized grant/REX open never reaches
// here). The door-level `forced` event is still emitted; this is the additional
// armed-zone roll-up onto the area. Edge-triggered, no latch, like forced itself;
// a portal with no area, or whose area is disarmed, escalates nothing.
func (r *Runtime) maybeForcedIntrusion(portal string, at time.Time) {
	b, ok := r.store.Binding(portal)
	if !ok || b.Area == "" {
		return
	}
	if armed, _, _ := r.store.ResolveArmState(b.Area, at); armed {
		r.emitIntrusionAlarm(b.Area, portal, at)
	}
}

// alarmSuppressed reports whether alarm emission for a location is currently
// gated off: its fire input is active AND the location opts into suppression
// (locations.fai_suppress). Both halves are required — the fire signal alone used
// to suppress unconditionally, which made the per-location flag inert.
func (r *Runtime) alarmSuppressed(location string) bool {
	r.mu.RLock()
	fire := r.fire[location]
	r.mu.RUnlock()
	return fire && r.store.FAISuppress(location)
}

// emitIntrusionAlarm emits an area intrusion alarm on
// {app}.{location}.area.{area}.evt.alarm, unless the area's location fire input is
// active (the same suppression gate as door alarms — egress/evacuation owns the
// site). point is the aux input code that tripped.
func (r *Runtime) emitIntrusionAlarm(area, point string, at time.Time) {
	location := r.location
	if a, ok := r.store.Area(area); ok && a.Location != "" {
		location = a.Location
	}

	if r.alarmSuppressed(location) {
		r.log.Info("intrusion alarm suppressed (fire active)", "location", location, "area", area, "point", point)
		return
	}

	if err := r.emit.Emit(r.subs.EventAlarm(location, subjects.AreaType, area), map[string]any{
		"type":  AlarmIntrusion,
		"point": point,
		"ts":    at.UTC().Format(time.RFC3339),
	}); err != nil {
		r.log.Error("failed to emit intrusion alarm", "area", area, "point", point, "error", err)
		return
	}
	r.m.IncEventPublished("alarm")
	r.alarms.add(AlarmRecord{At: at, Portal: area, Kind: AlarmIntrusion})
	r.log.Info("intrusion alarm", "location", location, "area", area, "point", point)
}

// SetFire records a location's fire-alarm-input state. While active, the
// controller suppresses alarm emission for that location (forced/held-open events
// would be false alarms during an evacuation). It never changes posture and never
// unlocks — hardware owns egress.
func (r *Runtime) SetFire(location string, active bool, at time.Time) {
	r.mu.Lock()
	if active {
		r.fire[location] = true
	} else {
		delete(r.fire, location)
	}
	r.mu.Unlock()
	r.log.Info("fire state changed", "location", location, "active", active, "ts", at.UTC().Format(time.RFC3339))
}

// EmitAlarm emits a portal alarm unless the location's fire input is active and
// the location opts into suppression.
//
// AlarmHeldClear is exempt: a clearing event can never be a false alarm, and
// dropping it strands an active held-open on the console with no later event to
// resolve it (point_status recovers on the close; the events row never does).
func (r *Runtime) EmitAlarm(portal, alarmType string, at time.Time) {
	location, ptype := r.portalAddr(portal)
	if ptype == "" {
		r.log.Warn("unknown portal type; alarm not emitted", "portal", portal)
		return
	}

	if alarmType != AlarmHeldClear && r.alarmSuppressed(location) {
		r.log.Info("alarm suppressed (fire active)", "location", location, "portal", portal, "type", alarmType)
		return
	}

	if err := r.emit.Emit(r.subs.EventAlarm(location, ptype, portal), map[string]any{
		"type": alarmType,
		"ts":   at.UTC().Format(time.RFC3339),
	}); err != nil {
		r.log.Error("failed to emit alarm event", "portal", portal, "error", err)
		return
	}
	r.m.IncEventPublished("alarm")
	r.alarms.add(AlarmRecord{At: at, Portal: portal, Kind: alarmType})
}

func (r *Runtime) emitState(portal, posture, actor, reason string, at time.Time) {
	location, ptype := r.portalAddr(portal)
	if ptype == "" {
		r.log.Warn("unknown portal type; state event not emitted", "portal", portal)
		return
	}
	if err := r.emit.Emit(r.subs.EventState(location, ptype, portal), StateEvent{
		Posture: posture, Actor: actor, Reason: reason,
		TS: at.UTC().Format(time.RFC3339),
	}); err != nil {
		r.log.Error("failed to emit state event", "portal", portal, "error", err)
	} else {
		r.m.IncEventPublished("state")
	}
}
