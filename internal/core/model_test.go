package core

import (
	"errors"
	"testing"
	"time"
)

// The controller's tests cover the rules through PolicyStore. These cover what
// is new in the move: Apply reports a problem instead of logging it, and the
// caller logs it.
func TestApplyReportsProblems(t *testing.T) {
	m := NewModel()
	for _, c := range []struct {
		name, key, value string
		applied, problem bool
	}{
		{"good record", "role.staff", `{"code":"staff","groups":["g"]}`, true, false},
		{"malformed keeps previous", "role.staff", `{not json`, false, true},
		{"bad timezone applies as UTC", "location.hq", `{"code":"hq","timezone":"Mars/Olympus"}`, true, true},
		{"bad validity date drops the credential", "cred.c1", `{"value":"c1","user":"u1","status":"active","validFrom":"soon"}`, false, true},
		{"unknown key", "nope.x", `{}`, false, true},
	} {
		applied, err := m.Apply(c.key, []byte(c.value))
		if applied != c.applied || (err != nil) != c.problem {
			t.Errorf("%s: Apply = %v, %v; want applied %v, problem %v", c.name, applied, err, c.applied, c.problem)
		}
	}

	if _, err := m.Apply("nope.x", []byte(`{}`)); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("unknown key: %v, want ErrUnknownKey", err)
	}
	if got := m.Counts()["roles"]; got != 1 {
		t.Errorf("roles = %d, want the one good record kept", got)
	}
	if !m.Remove("role.staff") || m.Remove("nope.x") {
		t.Error("Remove should report true for a known prefix, false for an unknown one")
	}
}

// A credential that was valid, then arrives with an unparseable date, is gone:
// fail closed, not the old value.
func TestBadDateDropsOldCredential(t *testing.T) {
	m := NewModel()
	for _, r := range [][2]string{
		{"location.hq", `{"code":"hq","timezone":"UTC"}`},
		{"sched.always", `{"code":"always","windows":[{"days":[0,1,2,3,4,5,6],"start":"00:00","end":"24:00"}]}`},
		{"portal.front", `{"code":"front","type":"door","location":"hq","posture":"secure"}`},
		{"group.all", `{"code":"all","portals":["front"],"schedule":"always"}`},
		{"role.staff", `{"code":"staff","groups":["all"]}`},
		{"user.u1", `{"id":"u1","status":"active","roles":["staff"]}`},
		{"cred.c1", `{"value":"c1","user":"u1","status":"active"}`},
	} {
		if ok, err := m.Apply(r[0], []byte(r[1])); !ok || err != nil {
			t.Fatalf("Apply(%s) = %v, %v", r[0], ok, err)
		}
	}
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	if d := m.Decide("secure", "c1", "front", at); !d.Allow {
		t.Fatalf("before: %s, want a grant", d.Reason)
	}
	m.Apply("cred.c1", []byte(`{"value":"c1","user":"u1","status":"active","validUntil":"never"}`))
	if d := m.Decide("secure", "c1", "front", at); d.Allow {
		t.Errorf("after a bad date: %s, want a deny", d.Reason)
	}
}
