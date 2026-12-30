package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stone-age-io/access-control/internal/drivers"
	"github.com/stone-age-io/access-control/internal/logger"
	"github.com/stone-age-io/access-control/internal/policy"
	"github.com/stone-age-io/access-control/internal/subjects"
)

type fakeEmitter struct {
	mu     sync.Mutex
	events []emitted
}

type emitted struct {
	subject string
	payload any
}

func (e *fakeEmitter) Emit(subject string, payload any) error {
	e.mu.Lock()
	e.events = append(e.events, emitted{subject, payload})
	e.mu.Unlock()
	return nil
}

func (e *fakeEmitter) taps() []TapEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []TapEvent
	for _, ev := range e.events {
		if te, ok := ev.payload.(TapEvent); ok {
			out = append(out, te)
		}
	}
	return out
}

func (e *fakeEmitter) hasSubject(s string) bool {
	return e.countSubject(s) > 0
}

// bySubject returns the payloads emitted on a subject, in order.
func (e *fakeEmitter) bySubject(s string) []any {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []any
	for _, ev := range e.events {
		if ev.subject == s {
			out = append(out, ev.payload)
		}
	}
	return out
}

func (e *fakeEmitter) countSubject(s string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, ev := range e.events {
		if ev.subject == s {
			n++
		}
	}
	return n
}

// runtimeFor builds a runtime over the seeded fixture store with a mock reader
// and a single lock for lobby-main.
// runtimeFor builds a runtime with door monitoring WIRED — a non-nil DoorInput —
// because that is what the tests below mean when they call handleDPS to simulate
// a door opening. It used to pass nil, which is the interface's way of saying
// "this box has no door-input driver at all" (see drivers.DoorInput), so the
// suite was quietly asserting the behaviour of a configuration where an open can
// never be observed. That is exactly the configuration `driver: mock` runs, and
// it is where no_entry fired on every grant. runtimeWithoutDoorInput below is now
// the deliberate way to test it.
//
// Run() exits on the reader channel closing and the input channel is only
// selected while open, so an unclosed mock input does not hang drain().
func runtimeFor(t *testing.T) (*Runtime, *drivers.MockReader, *drivers.MockLock, *fakeEmitter) {
	t.Helper()
	store := seeded(t)
	reader := drivers.NewMockReader(8)
	lock := drivers.NewMockLock("lobby-main", nil)
	emit := &fakeEmitter{}
	rt := NewRuntime("hq", store, reader, drivers.NewMockDoorInput(8),
		map[string]drivers.LockDriver{"lobby-main": lock}, emit,
		subjects.Default(), logger.NewNopLogger(), nil)
	return rt, reader, lock, emit
}

// runtimeWithoutDoorInput builds a runtime with NO door-input driver — the
// `driver: mock` shape, and any real box where door monitoring is not wired.
func runtimeWithoutDoorInput(t *testing.T) (*Runtime, *drivers.MockReader, *fakeEmitter) {
	t.Helper()
	store := seeded(t)
	reader := drivers.NewMockReader(8)
	emit := &fakeEmitter{}
	rt := NewRuntime("hq", store, reader, nil,
		map[string]drivers.LockDriver{"lobby-main": drivers.NewMockLock("lobby-main", nil)}, emit,
		subjects.Default(), logger.NewNopLogger(), nil)
	return rt, reader, emit
}

// drain enqueues taps, closes the reader, and runs the loop to completion —
// fully deterministic, no sleeps.
func drain(rt *Runtime, reader *drivers.MockReader, taps ...drivers.Tap) {
	for _, tp := range taps {
		reader.Tap(tp)
	}
	reader.Close()
	_ = rt.Run(context.Background())
}

func TestRuntimeGrantPulses(t *testing.T) {
	rt, reader, lock, emit := runtimeFor(t)
	drain(rt, reader, drivers.Tap{Portal: "lobby-main", Credential: "CARD-001", At: ny(t, 2026, 1, 5, 9, 0)})

	if got := lock.Pulses(); len(got) != 1 || got[0] != 5 {
		t.Errorf("pulses = %v, want [5]", got)
	}
	taps := emit.taps()
	if len(taps) != 1 || !taps[0].Allow || taps[0].Reason != policy.ReasonAllowGrant || taps[0].UserCode != "alice" {
		t.Errorf("tap events = %+v, want one allow_grant for alice", taps)
	}
	if !emit.hasSubject("acc.hq.evt.door.lobby-main.tap") {
		t.Errorf("missing acc.hq.evt.door.lobby-main.tap subject")
	}
}

func TestRuntimeScheduleClosedNoPulse(t *testing.T) {
	rt, reader, lock, emit := runtimeFor(t)
	drain(rt, reader, drivers.Tap{Portal: "lobby-main", Credential: "CARD-001", At: ny(t, 2026, 1, 5, 18, 0)})

	if got := lock.Pulses(); len(got) != 0 {
		t.Errorf("pulses = %v, want none (after hours)", got)
	}
	taps := emit.taps()
	if len(taps) != 1 || taps[0].Allow || taps[0].Reason != policy.ReasonDenyScheduleClosed {
		t.Errorf("tap events = %+v, want one deny_schedule_closed", taps)
	}
}

func TestRuntimeUnknownCredNoPulse(t *testing.T) {
	rt, reader, lock, emit := runtimeFor(t)
	drain(rt, reader, drivers.Tap{Portal: "lobby-main", Credential: "NOPE", At: ny(t, 2026, 1, 5, 9, 0)})

	if got := lock.Pulses(); len(got) != 0 {
		t.Errorf("pulses = %v, want none", got)
	}
	if taps := emit.taps(); len(taps) != 1 || taps[0].Reason != policy.ReasonDenyUnknownCredential {
		t.Errorf("tap events = %+v, want one deny_unknown_credential", taps)
	}
}

func TestRuntimePostureOverrideUnlocked(t *testing.T) {
	rt, reader, lock, emit := runtimeFor(t)
	// Unlock the door: an unknown credential should now pass freely.
	rt.SetPosture("lobby-main", policy.PostureUnlocked, "guard", "open house", ny(t, 2026, 1, 5, 8, 0))
	drain(rt, reader, drivers.Tap{Portal: "lobby-main", Credential: "NOPE", At: ny(t, 2026, 1, 5, 9, 0)})

	if got := lock.Pulses(); len(got) != 1 || got[0] != 5 {
		t.Errorf("pulses = %v, want [5] (free passage)", got)
	}
	if taps := emit.taps(); len(taps) != 1 || !taps[0].Allow || taps[0].Reason != policy.ReasonAllowPostureUnlocked {
		t.Errorf("tap events = %+v, want one allow_posture_unlocked", taps)
	}
	if !emit.hasSubject("acc.hq.evt.door.lobby-main.state") {
		t.Errorf("expected a state event on posture override")
	}
}

// Locks are armed/disarmed at runtime by the portal reconciler. A grant before a
// lock is armed decides allow but can't pulse; once SetLock arms it, the same tap
// pulses; DeleteLock disarms it again.
func TestRuntimeDynamicLockArming(t *testing.T) {
	store := seeded(t)
	emit := &fakeEmitter{}
	rt := NewRuntime("hq", store, drivers.NewMockReader(8), nil, nil, emit,
		subjects.Default(), logger.NewNopLogger(), nil)

	if rt.drives("lobby-main") {
		t.Fatal("drives lobby-main before any lock armed")
	}

	lock := drivers.NewMockLock("lobby-main", nil)
	rt.SetLock("lobby-main", lock)
	if !rt.drives("lobby-main") {
		t.Fatal("does not drive lobby-main after SetLock")
	}

	rt.handleTap(drivers.Tap{Portal: "lobby-main", Credential: "CARD-001", At: ny(t, 2026, 1, 5, 9, 0)})
	if got := lock.Pulses(); len(got) != 1 || got[0] != 5 {
		t.Errorf("pulses after arming = %v, want [5]", got)
	}

	rt.DeleteLock("lobby-main")
	if rt.drives("lobby-main") {
		t.Error("still drives lobby-main after DeleteLock")
	}
}

// A commanded grant stamps the surface that issued it. An empty source on the wire
// means an operator door-pop (what every publisher before the badge tier sent); a
// cardholder's own remote unlock arrives as the same cmd.grant and must not be
// recorded as the same act.
func TestGrantStampsSource(t *testing.T) {
	for _, tc := range []struct{ sent, want string }{
		{"", subjects.SourceCommand},
		{subjects.SourceBadge, subjects.SourceBadge},
	} {
		rt, _, _, emit := runtimeFor(t)
		rt.Grant(lobby, 5, GrantBy{Actor: "guard", Source: tc.sent}, "buzz in")

		if len(emit.events) != 1 {
			t.Fatalf("sent=%q: emitted %d events, want 1", tc.sent, len(emit.events))
		}
		ev, ok := emit.events[0].payload.(TapEvent)
		if !ok {
			t.Fatalf("sent=%q: payload is %T, want TapEvent", tc.sent, emit.events[0].payload)
		}
		if ev.Source != tc.want {
			t.Errorf("sent=%q: source = %q, want %q", tc.sent, ev.Source, tc.want)
		}
		if !ev.Allow || ev.Reason != policy.ReasonAllowCommandGrant {
			t.Errorf("sent=%q: allow/reason = %v/%q", tc.sent, ev.Allow, ev.Reason)
		}
	}
}

// A commanded grant passes the posture gate. A runtime lockdown or disabled
// override lives only in this process, so this is the one place it can stop a
// cmd.grant. It refuses operator door-pops and badge remote unlocks alike: no
// pulse, no authorized-open window, and a deny tap event carrying the posture's
// reason and the issuing surface.
func TestGrantRefusedUnderOverride(t *testing.T) {
	for _, tc := range []struct {
		posture, wantReason string
	}{
		{policy.PostureLockdown, policy.ReasonDenyLockdown},
		{policy.PostureDisabled, policy.ReasonDenyPointDisabled},
	} {
		for _, src := range []struct{ sent, want string }{
			{"", subjects.SourceCommand},
			{subjects.SourceBadge, subjects.SourceBadge},
		} {
			rt, _, lock, emit := runtimeFor(t)
			rt.SetPosture(lobby, tc.posture, "guard", "incident", ny(t, 2026, 1, 5, 8, 0))
			rt.Grant(lobby, 5, GrantBy{UserCode: "holder", Source: src.sent}, "remote_unlock")

			if got := lock.Pulses(); len(got) != 0 {
				t.Errorf("%s/source=%q: pulses = %v, want none", tc.posture, src.sent, got)
			}
			taps := emit.taps()
			if len(taps) != 1 {
				t.Fatalf("%s/source=%q: tap events = %+v, want exactly one", tc.posture, src.sent, taps)
			}
			if ev := taps[0]; ev.Allow || ev.Reason != tc.wantReason || ev.Source != src.want || ev.UserCode != "holder" {
				t.Errorf("%s/source=%q: tap event = %+v, want deny %q, source %q, user_code holder",
					tc.posture, src.sent, ev, tc.wantReason, src.want)
			}
			if !emit.hasSubject("acc.hq.evt.door.lobby-main.tap") {
				t.Errorf("%s/source=%q: refusal not emitted on the portal's evt.tap subject", tc.posture, src.sent)
			}
			// A refused grant must not open the authorized-open window, or a door
			// pushed open moments later would read as authorized rather than forced.
			rt.handleDPS(lobby, false, time.Now().UTC())
			if got := countAlarm(emit, AlarmForced); got != 1 {
				t.Errorf("%s/source=%q: door opened after a refused grant: forced alarms = %d, want 1",
					tc.posture, src.sent, got)
			}
		}
	}
}

// Standing and scheduled lockdown refuse a commanded grant too, not only a
// runtime override. accessd's badge path already denies these from its KV
// snapshot; the controller now agrees for an operator door-pop as well.
func TestGrantRefusedUnderStandingAndScheduledLockdown(t *testing.T) {
	for name, portal := range map[string]string{
		"standing":  `{"code":"lobby-main","type":"door","location":"hq","posture":"lockdown","pulse_seconds":5,"controller_code":"ctrl-hq-1"}`,
		"scheduled": `{"code":"lobby-main","type":"door","location":"hq","posture":"secure","pulse_seconds":5,"controller_code":"ctrl-hq-1","auto_posture":"lockdown","auto_schedule_code":"always"}`,
	} {
		rt, _, lock, emit := runtimeFor(t)
		// Grant reads the wall clock, so the scheduled case needs a window that is
		// open whenever the test runs.
		rt.store.apply("sched.always", []byte(`{"code":"always","windows":[{"days":[1,2,3,4,5,6,7],"start":"00:00","end":"24:00"}]}`))
		rt.store.apply("portal.lobby-main", []byte(portal))
		rt.Grant(lobby, 5, GrantBy{Actor: "guard"}, "buzz in")

		if got := lock.Pulses(); len(got) != 0 {
			t.Errorf("%s: pulses = %v, want none", name, got)
		}
		if taps := emit.taps(); len(taps) != 1 || taps[0].Allow || taps[0].Reason != policy.ReasonDenyLockdown {
			t.Errorf("%s: tap events = %+v, want one deny_lockdown", name, taps)
		}
	}
}

// Postures that let a card through let a commanded grant through, and lifting a
// lockdown restores the door-pop. Clearing the override is the operator's
// sanctioned way past a lockdown, and it is the one that leaves an evt.state.
func TestGrantAllowedOutsideLockdown(t *testing.T) {
	for _, p := range []string{policy.PostureFreeAccess, policy.PostureUnlocked} {
		rt, _, lock, emit := runtimeFor(t)
		rt.SetPosture(lobby, p, "guard", "open house", ny(t, 2026, 1, 5, 8, 0))
		rt.Grant(lobby, 4, GrantBy{Actor: "guard"}, "buzz in")
		if got := lock.Pulses(); len(got) != 1 || got[0] != 4 {
			t.Errorf("%s: pulses = %v, want [4]", p, got)
		}
		if taps := emit.taps(); len(taps) != 1 || !taps[0].Allow || taps[0].Reason != policy.ReasonAllowCommandGrant {
			t.Errorf("%s: tap events = %+v, want one allow_command_grant", p, taps)
		}
	}

	rt, _, lock, emit := runtimeFor(t)
	at := ny(t, 2026, 1, 5, 8, 0)
	rt.SetPosture(lobby, policy.PostureLockdown, "guard", "incident", at)
	rt.Grant(lobby, 0, GrantBy{Actor: "guard"}, "buzz in")
	rt.ClearPosture(lobby, "guard", "all clear", at)
	rt.Grant(lobby, 0, GrantBy{Actor: "guard"}, "buzz in")

	if got := lock.Pulses(); len(got) != 1 || got[0] != 5 {
		t.Errorf("pulses = %v, want [5]: refused under lockdown, then the portal's pulse once cleared", got)
	}
	taps := emit.taps()
	if len(taps) != 2 || taps[0].Allow || taps[0].Reason != policy.ReasonDenyLockdown ||
		!taps[1].Allow || taps[1].Reason != policy.ReasonAllowCommandGrant {
		t.Errorf("tap events = %+v, want deny_lockdown then allow_command_grant", taps)
	}
}

// A controller hears location-wildcarded commands for portals other controllers
// drive; it must ignore them — no override stored, no state event emitted (which
// would duplicate the owning controller's audit row).
func TestRuntimeIgnoresCommandsForUndrivenPortal(t *testing.T) {
	rt, _, _, emit := runtimeFor(t) // drives only lobby-main
	at := ny(t, 2026, 1, 5, 8, 0)

	rt.SetPosture("side-gate", policy.PostureLockdown, "guard", "incident", at)
	rt.ClearPosture("side-gate", "guard", "all clear", at)
	rt.Grant("side-gate", 5, GrantBy{Actor: "guard"}, "buzz in")

	if len(emit.events) != 0 {
		t.Errorf("emitted %d events for an undriven portal, want 0: %+v", len(emit.events), emit.events)
	}
	rt.mu.RLock()
	has := rt.portals.Override("side-gate") != ""
	rt.mu.RUnlock()
	if has {
		t.Errorf("stored an override for an undriven portal")
	}
}

// unlocked (B) physically holds the strike the moment the command lands, and
// lockdown / clear release it immediately — no waiting for the hold-eval tick.
func TestRuntimeUnlockedPostureHoldsStrike(t *testing.T) {
	rt, _, lock, _ := runtimeFor(t)
	at := ny(t, 2026, 1, 5, 8, 0)

	rt.SetPosture("lobby-main", policy.PostureUnlocked, "guard", "open house", at)
	if !lock.Held() {
		t.Errorf("expected strike held immediately on unlocked posture")
	}
	rt.SetPosture("lobby-main", policy.PostureLockdown, "guard", "incident", at)
	if lock.Held() {
		t.Errorf("expected strike released immediately on lockdown")
	}
	rt.ClearPosture("lobby-main", "guard", "all clear", at)
	if lock.Held() {
		t.Errorf("expected strike released after clearing to secure")
	}
}

// free_access (A) opens on any tap but never holds the strike — the door stays
// closed between entries and each entry still pulses.
func TestRuntimeFreeAccessDoesNotHold(t *testing.T) {
	rt, _, lock, emit := runtimeFor(t)
	at := ny(t, 2026, 1, 5, 8, 0)

	rt.SetPosture("lobby-main", policy.PostureFreeAccess, "guard", "passing period", at)
	if lock.Held() {
		t.Errorf("free_access must not hold the strike")
	}
	rt.handleTap(drivers.Tap{Portal: "lobby-main", Credential: "NOPE", At: ny(t, 2026, 1, 5, 9, 0)})
	if got := lock.Pulses(); len(got) != 1 || got[0] != 5 {
		t.Errorf("free_access tap should pulse [5], got %v", got)
	}
	if taps := emit.taps(); len(taps) != 1 || !taps[0].Allow || taps[0].Reason != policy.ReasonAllowPostureFreeAccess {
		t.Errorf("tap events = %+v, want one allow_posture_free_access", taps)
	}
}

// The hold-eval reconcile flips a scheduled-posture (auto-unlock) door open while
// its window is open and re-locks it outside the window — with no tap.
func TestReconcileHoldsScheduledPosture(t *testing.T) {
	rt, _, lock, _ := runtimeFor(t)
	// Auto-unlock lobby-main during business hours.
	rt.store.apply("portal.lobby-main", []byte(`{"code":"lobby-main","type":"door","location":"hq","posture":"secure","pulse_seconds":5,"controller_code":"ctrl-hq-1","auto_posture":"unlocked","auto_schedule_code":"business-hours"}`))

	rt.reconcileHolds(ny(t, 2026, 1, 5, 9, 0)) // Mon in-hours
	if !lock.Held() {
		t.Errorf("expected strike held during the auto-unlock window")
	}
	rt.reconcileHolds(ny(t, 2026, 1, 5, 18, 0)) // Mon after-hours
	if lock.Held() {
		t.Errorf("expected strike released outside the auto-unlock window")
	}
}

// When an auto_schedule is configured but its schedule record isn't loaded yet
// (e.g. mid reconnect re-sync), the reconcile keeps the previous hold rather than
// flapping the door.
func TestReconcileHoldsKeepsPreviousWhenUnresolved(t *testing.T) {
	rt, _, lock, _ := runtimeFor(t)
	// Point at a schedule that does not exist in the store.
	rt.store.apply("portal.lobby-main", []byte(`{"code":"lobby-main","type":"door","location":"hq","posture":"secure","pulse_seconds":5,"controller_code":"ctrl-hq-1","auto_posture":"unlocked","auto_schedule_code":"ghost-schedule"}`))
	_ = lock.SetHeld(true) // a previously-held door

	rt.reconcileHolds(ny(t, 2026, 1, 5, 9, 0))
	if !lock.Held() {
		t.Errorf("expected the previous hold to be kept while auto_schedule is unresolved")
	}
}

func TestRuntimeLockdownOverride(t *testing.T) {
	rt, reader, lock, emit := runtimeFor(t)
	rt.SetPosture("lobby-main", policy.PostureLockdown, "guard", "incident", ny(t, 2026, 1, 5, 8, 0))
	drain(rt, reader, drivers.Tap{Portal: "lobby-main", Credential: "CARD-001", At: ny(t, 2026, 1, 5, 9, 0)})

	if got := lock.Pulses(); len(got) != 0 {
		t.Errorf("pulses = %v, want none (lockdown)", got)
	}
	if taps := emit.taps(); len(taps) != 1 || taps[0].Allow || taps[0].Reason != policy.ReasonDenyLockdown {
		t.Errorf("tap events = %+v, want one deny_lockdown", taps)
	}
}

// With rex_unlock set, a REX press pulses the strike (electric egress), using the
// portal's configured pulse. By default a REX press only opens the authorized
// window and never pulses (egress is mechanical).
func TestRuntimeRexUnlockPulses(t *testing.T) {
	rt, _, lock, _ := runtimeFor(t)
	rt.store.apply("portal.lobby-main", []byte(`{"code":"lobby-main","type":"door","location":"hq","posture":"secure","pulse_seconds":5,"controller_code":"ctrl-hq-1","rex_unlock":true}`))

	rt.handleInput(drivers.InputEvent{Kind: drivers.InputREX, Portal: "lobby-main", Active: true, At: ny(t, 2026, 1, 5, 9, 0)})

	if got := lock.Pulses(); len(got) != 1 || got[0] != 5 {
		t.Errorf("pulses = %v, want [5] (REX unlock)", got)
	}
}

func TestRuntimeRexDoesNotUnlockByDefault(t *testing.T) {
	rt, _, lock, _ := runtimeFor(t)
	// Seeded lobby-main has no rex_unlock.
	rt.handleInput(drivers.InputEvent{Kind: drivers.InputREX, Portal: "lobby-main", Active: true, At: ny(t, 2026, 1, 5, 9, 0)})

	if got := lock.Pulses(); len(got) != 0 {
		t.Errorf("pulses = %v, want none (REX must not unlock by default)", got)
	}
}
