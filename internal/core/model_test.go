package core

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stone-age-io/access-control/internal/policy"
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
		{"good record", "role.staff", `{"code":"staff","group_codes":["g"]}`, true, false},
		{"malformed keeps previous", "role.staff", `{not json`, false, true},
		{"bad timezone applies as UTC", "location.hq", `{"code":"hq","timezone":"Mars/Olympus"}`, true, true},
		{"bad validity date drops the credential", "cred.c1", `{"value":"c1","user_code":"u1","status":"active","valid_from":"soon"}`, false, true},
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
	if known, err := m.Remove("role.staff"); !known || err != nil {
		t.Errorf("Remove(role.staff) = %v, %v; want known", known, err)
	}
	if known, _ := m.Remove("nope.x"); known {
		t.Error("Remove(nope.x) reported a known prefix")
	}
}

// Credentials and users live in the Records, as their KV values under their
// keys, and are read back per tap.
func TestCredentialsAndUsersInRecords(t *testing.T) {
	r := MapRecords{}
	m := NewModelWith(r)
	for _, rec := range [][2]string{
		{"location.hq", `{"code":"hq","timezone":"UTC"}`},
		{"sched.always", `{"code":"always","windows":[{"days":[0,1,2,3,4,5,6],"start":"00:00","end":"24:00"}]}`},
		{"portal.front", `{"code":"front","type":"door","location":"hq","posture":"secure"}`},
		{"group.all", `{"code":"all","portal_codes":["front"],"schedule_code":"always"}`},
		{"role.staff", `{"code":"staff","group_codes":["all"]}`},
		{"user.u1", `{"code":"u1","status":"active","role_codes":["staff"]}`},
		{"cred.c1", `{"value":"c1","user_code":"u1","status":"active"}`},
		// Filed under a key that does not match: reads as absent.
		{"cred.c2", `{"value":"c9","user_code":"u1","status":"active"}`},
	} {
		if ok, err := m.Apply(rec[0], []byte(rec[1])); !ok || err != nil {
			t.Fatalf("Apply(%s) = %v, %v", rec[0], ok, err)
		}
	}
	if _, ok := r["cred.c1"]; !ok || len(r) != 3 {
		t.Errorf("records = %v, want the two credentials and the user, and nothing else", r)
	}
	if c := m.Counts(); c["credentials"] != 2 || c["users"] != 1 {
		t.Errorf("counts = %v, want 2 credentials, 1 user", c)
	}
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	if d := m.Decide("secure", "c1", "front", at); !d.Allow || d.UserCode != "u1" {
		t.Errorf("c1: %+v, want an allow for u1", d)
	}
	for _, cred := range []string{"c2", "c9"} {
		if d := m.Decide("secure", cred, "front", at); d.Allow {
			t.Errorf("%s (filed under the wrong key): %+v, want a deny", cred, d)
		}
	}
	if known, err := m.Remove("user.u1"); !known || err != nil {
		t.Fatalf("Remove(user.u1) = %v, %v", known, err)
	}
	if d := m.Decide("secure", "c1", "front", at); d.Allow || d.Reason != policy.ReasonDenyRevoked {
		t.Errorf("after the user is removed: %+v, want deny_revoked", d)
	}
}

// failingRecords is a full log: it reads, every write fails, and it keeps no
// count per kind.
type failingRecords map[string][]byte

func (r failingRecords) Get(key string) ([]byte, bool) { v, ok := r[key]; return v, ok }
func (failingRecords) Put(string, []byte) error        { return errors.New("log full") }
func (failingRecords) Delete(string) error             { return errors.New("log full") }

// A write that fails is reported, never swallowed: a credential not stored is
// not applied, and one not deleted is still there.
func TestRecordsWriteFailures(t *testing.T) {
	r := failingRecords{"cred.c1": []byte(`{"value":"c1","user_code":"u1","status":"active"}`)}
	m := NewModelWith(r)
	if ok, err := m.Apply("cred.c2", []byte(`{"value":"c2","user_code":"u1","status":"active"}`)); ok || err == nil {
		t.Errorf("Apply on a full log = %v, %v; want not applied, with an error", ok, err)
	}
	if known, err := m.Remove("cred.c1"); !known || err == nil {
		t.Errorf("Remove on a full log = %v, %v; want an error", known, err)
	}
	if _, err := m.Apply("cred.c1", []byte(`{"value":"c1","valid_from":"soon"}`)); err == nil || !strings.Contains(err.Error(), "dropping it failed") {
		t.Errorf("a bad date on a full log: %v, want the failed drop reported", err)
	}
	if c := m.Counts(); c["credentials"] != -1 {
		t.Errorf("credentials = %d, want -1 (these Records cannot count)", c["credentials"])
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
		{"group.all", `{"code":"all","portal_codes":["front"],"schedule_code":"always"}`},
		{"role.staff", `{"code":"staff","group_codes":["all"]}`},
		{"user.u1", `{"code":"u1","status":"active","role_codes":["staff"]}`},
		{"cred.c1", `{"value":"c1","user_code":"u1","status":"active"}`},
	} {
		if ok, err := m.Apply(r[0], []byte(r[1])); !ok || err != nil {
			t.Fatalf("Apply(%s) = %v, %v", r[0], ok, err)
		}
	}
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	if d := m.Decide("secure", "c1", "front", at); !d.Allow {
		t.Fatalf("before: %s, want a grant", d.Reason)
	}
	m.Apply("cred.c1", []byte(`{"value":"c1","user_code":"u1","status":"active","valid_until":"never"}`))
	if d := m.Decide("secure", "c1", "front", at); d.Allow {
		t.Errorf("after a bad date: %s, want a deny", d.Reason)
	}
}
