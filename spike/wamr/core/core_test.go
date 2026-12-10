package core

import (
	"testing"
	"time"
)

var (
	wed = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	sat = time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
)

func load(t *testing.T, records [][2]string) (*Store, MapStore) {
	t.Helper()
	m := MapStore{}
	s := New(m.Get)
	for _, r := range records {
		if e := m.Apply(s, r[0], []byte(r[1])); e == Refused {
			t.Fatalf("Apply(%s) refused", r[0])
		}
	}
	return s, m
}

var site = [][2]string{
	{"location.hq", `{"code":"hq","timezone":"UTC"}`},
	{"sched.weekday", `{"code":"weekday","windows":[{"days":[1,2,3,4,5],"start":"08:00","end":"18:00"}]}`},
	{"portal.front", `{"code":"front","type":"door","location":"hq","posture":"secure","pulseSeconds":5}`},
	{"portal.vault", `{"code":"vault","type":"door","location":"hq","posture":"lockdown"}`},
	{"group.staff", `{"code":"staff","portals":["front","vault"],"schedule":"weekday"}`},
	{"role.staff", `{"code":"staff","groups":["staff"]}`},
	{"user.u1", `{"id":"u1","status":"active","roles":["staff"]}`},
	{"user.u2", `{"id":"u2","status":"suspended","roles":["staff"]}`},
	{"cred.c1", `{"value":"c1","user":"u1","status":"active"}`},
	{"cred.c2", `{"value":"c2","user":"u2","status":"active"}`},
	{"cred.c3", `{"value":"c3","user":"u1","status":"revoked"}`},
	{"cred.c4", `{"value":"c4","user":"u1","status":"active","validUntil":"2026-01-01T00:00:00Z"}`},
}

// The fixture's expected reasons come from this package, so this test pins a
// few by hand: if native Go is wrong, the conformance check would agree with it.
func TestDecide(t *testing.T) {
	s, m := load(t, site)
	if len(m) != len(site) {
		t.Errorf("stored %d records, want all %d", len(m), len(site))
	}
	for _, c := range []struct {
		cred, portal string
		at           time.Time
		want         string
	}{
		{"c1", "front", wed, "allow_grant"},
		{"c1", "front", sat, "deny_schedule_closed"},
		{"c1", "vault", wed, "deny_lockdown"},
		{"c1", "ghost", wed, "deny_unknown_point"},
		{"c2", "front", wed, "deny_revoked"},
		{"c3", "front", wed, "deny_revoked"},
		{"c4", "front", wed, "deny_expired"},
		{"nope", "front", wed, "deny_unknown_credential"},
	} {
		if got := s.Decide(c.cred, c.portal, c.at).Reason; got != c.want {
			t.Errorf("Decide(%s, %s, %s) = %s, want %s", c.cred, c.portal, c.at.Weekday(), got, c.want)
		}
	}
}

func TestApplyEffects(t *testing.T) {
	s, m := load(t, site)
	if e := m.Apply(s, "cred.c1", []byte(`{not json`)); e != Refused {
		t.Errorf("malformed JSON: %d, want Refused", e)
	}
	if got := s.Decide("c1", "front", wed).Reason; got != "allow_grant" {
		t.Errorf("a refused update changed c1: %s", got)
	}
	if e := m.Apply(s, "cred.c1", []byte(`{"value":"c1","user":"u1","status":"active","validFrom":"soon"}`)); e != Remove {
		t.Errorf("unparseable validFrom: %d, want Remove", e)
	}
	if got := s.Decide("c1", "front", wed).Reason; got != "deny_unknown_credential" {
		t.Errorf("a removed credential still decides: %s", got)
	}
	if e := m.Apply(s, "holiday.x", []byte(`{}`)); e != Refused {
		t.Errorf("a key the spike does not handle: %d, want Refused", e)
	}
}

// A record stored under the wrong key must not grant: the store is the host's,
// and the core does not trust it further than it must.
func TestRecordUnderWrongKeyDenies(t *testing.T) {
	s, m := load(t, site)
	m["cred.c9"] = m["cred.c1"] // c1's record, filed as c9
	if got := s.Decide("c9", "front", wed).Reason; got != "deny_unknown_credential" {
		t.Errorf("c9 = %s, want deny_unknown_credential", got)
	}
}
