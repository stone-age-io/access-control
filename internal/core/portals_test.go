package core

import (
	"testing"
	"time"

	"github.com/stone-age-io/access-control/internal/policy"
)

// site is a small model: one portal, "front", open to c1 at all hours, with a
// 5 s pulse. rexUnlock binds it with rex_unlock.
func site(t *testing.T, rexUnlock bool) *Model {
	t.Helper()
	portal := `{"code":"front","type":"door","location":"hq","posture":"secure","pulse_seconds":5,"controller_code":"c","dps_input":1}`
	if rexUnlock {
		portal = `{"code":"front","type":"door","location":"hq","posture":"secure","pulse_seconds":5,"controller_code":"c","dps_input":1,"rex_unlock":true}`
	}
	m := NewModel()
	for _, r := range [][2]string{
		{"location.hq", `{"code":"hq","timezone":"UTC"}`},
		{"sched.always", `{"code":"always","windows":[{"days":[0,1,2,3,4,5,6],"start":"00:00","end":"24:00"}]}`},
		{"portal.front", portal},
		{"group.all", `{"code":"all","portal_codes":["front"],"schedule_code":"always"}`},
		{"role.staff", `{"code":"staff","group_codes":["all"]}`},
		{"user.u1", `{"code":"u1","status":"active","role_codes":["staff"]}`},
		{"cred.c1", `{"value":"c1","user_code":"u1","status":"active"}`},
	} {
		if ok, err := m.Apply(r[0], []byte(r[1])); !ok || err != nil {
			t.Fatalf("Apply(%s) = %v, %v", r[0], ok, err)
		}
	}
	return m
}

func authorized(p *Portals, portal string, at time.Time) bool {
	d, _ := p.Door(portal)
	return d.Authorized(at)
}

func TestTapOpensGrantWindowOnlyOnAllow(t *testing.T) {
	m, p := site(t, false), NewPortals()
	if d := p.Tap(m, "front", "nope", t0); d.Allow || authorized(p, "front", t0) {
		t.Errorf("deny: %+v, window open %v; want a deny and no window", d, authorized(p, "front", t0))
	}
	d := p.Tap(m, "front", "c1", t0)
	if !d.Allow || d.Pulse != 5 {
		t.Fatalf("allow: %+v, want an allow with a 5 s pulse", d)
	}
	if !authorized(p, "front", t0.Add(time.Second)) {
		t.Error("an allowed tap did not open the grant window")
	}
}

func TestOverrideWinsAndSurvivesForget(t *testing.T) {
	m, p := site(t, false), NewPortals()
	p.SetOverride("front", policy.PostureLockdown)
	if d := p.Tap(m, "front", "c1", t0); d.Allow || d.Reason != policy.ReasonDenyLockdown {
		t.Errorf("tap under a lockdown override: %+v, want deny_lockdown", d)
	}
	p.Forget("front")
	if got := p.Override("front"); got != policy.PostureLockdown {
		t.Errorf("override after Forget = %q, want it kept", got)
	}
	p.ClearOverride("front")
	if posture, _, _ := p.Posture(m, "front", t0); posture != policy.PostureSecure {
		t.Errorf("posture after clear = %q, want the standing secure", posture)
	}
}

func TestCommandGrant(t *testing.T) {
	m, p := site(t, false), NewPortals()

	d, _, _, pulse := p.CommandGrant(m, "front", 0, t0)
	if !d.Allow || pulse != 5 {
		t.Errorf("no seconds: %+v pulse %d, want an allow with the portal's 5 s", d, pulse)
	}
	if _, _, _, pulse := p.CommandGrant(m, "front", 9, t0); pulse != 9 {
		t.Errorf("9 seconds asked: pulse %d, want 9", pulse)
	}
	if authorized(p, "front", t0) {
		t.Error("CommandGrant opened a grant window before the pulse; only Granted should")
	}
	p.Granted("front", t0)
	if !authorized(p, "front", t0) {
		t.Error("Granted did not open the grant window")
	}

	p.SetOverride("front", policy.PostureLockdown)
	d, posture, source, pulse := p.CommandGrant(m, "front", 9, t0)
	if d.Allow || pulse != 0 || posture != policy.PostureLockdown || source == "" {
		t.Errorf("under lockdown: %+v pulse %d posture %q source %q, want a refusal, no pulse", d, pulse, posture, source)
	}
}

func TestCommandRefusal(t *testing.T) {
	for _, c := range []struct {
		drives bool
		state  string
		want   string
	}{
		{false, "synced", RefuseNotDriven},
		{false, PolicyLoading, RefuseNotDriven},
		{true, PolicyLoading, RefuseNoPolicy},
		{true, "cached", ""},
		{true, "synced", ""},
	} {
		if got := CommandRefusal(c.drives, c.state); got != c.want {
			t.Errorf("CommandRefusal(%v, %q) = %q, want %q", c.drives, c.state, got, c.want)
		}
	}
}

func TestREX(t *testing.T) {
	p := NewPortals()
	if unlock, _ := p.REX(site(t, false), "front", t0); unlock {
		t.Error("REX unlocked a portal without rex_unlock")
	}
	if !authorized(p, "front", t0) {
		t.Error("REX did not open the authorized-open window")
	}
	if unlock, pulse := p.REX(site(t, true), "front", t0); !unlock || pulse != 5 {
		t.Errorf("rex_unlock: unlock %v pulse %d, want true and the portal's 5 s", unlock, pulse)
	}
	if unlock, _ := p.REX(site(t, true), "ghost", t0); unlock {
		t.Error("REX unlocked an unknown portal")
	}
}

// A portal with no door yet (or one forgotten while its timer ran) does nothing.
func TestNoDoorDoesNothing(t *testing.T) {
	p := NewPortals()
	if got := p.HeldTimer("front"); got != (DoorResult{}) {
		t.Errorf("HeldTimer with no door = %+v", got)
	}
	if p.NoEntry("front", t0, true) {
		t.Error("NoEntry with no door")
	}
	if _, ok := p.Door("front"); ok {
		t.Error("HeldTimer or NoEntry created a door")
	}
}
