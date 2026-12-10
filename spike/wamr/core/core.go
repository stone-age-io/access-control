// Package core is the spike's pure controller core: KV records in, decisions out.
// No NATS, no locks, no goroutines, no clock. The caller passes the time.
//
// The host persists every record Apply accepts. The policy graph is small
// (locations, schedules, portals, groups, roles), so the core also keeps it in
// memory, and the host replays those records (InMemory says which) into Apply
// at boot. Credentials and users grow with the site, so they stay in the store
// only: Apply validates them, and Decide reads the two records a tap needs
// through Get. On the board the store is a log in flash; on a PC or the Linux
// controller it can be a map.
//
// Apply is a trimmed copy of controller.PolicyStore.apply: only the keys Decide
// reads, and no holidays. The real work moves that function here, so the
// controller and the WASM build share one copy. For the spike, a copy is enough.
package core

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/stone-age-io/access-control/internal/policy"
	"github.com/stone-age-io/access-control/internal/policykv"
)

// Effect says what the host must do with a record after Apply.
type Effect int32

const (
	Refused Effect = -1 // malformed: keep whatever was there before
	Persist Effect = 1  // store the value, as given, under the key
	Remove  Effect = 2  // delete the key's stored record (fail closed)
)

// Get returns the stored record for a key, as Apply told the host to store it.
type Get func(key string) ([]byte, bool)

// Store holds the in-memory part of the policy graph.
type Store struct {
	get   Get
	graph policy.Policy
	locs  map[string]*time.Location // location code -> timezone

	// The one credential and one user a tap needs, refilled on every Decide.
	tapCreds map[string]policy.Credential
	tapUsers map[string]policy.User
}

// New returns an empty store that reads credentials and users through get.
// An empty store denies everything.
func New(get Get) *Store {
	s := &Store{
		get: get,
		graph: policy.Policy{
			Schedules: map[string]policy.Schedule{},
			Portals:   map[string]policy.Portal{},
			Roles:     map[string]policy.Role{},
			Groups:    map[string]policy.AccessGroup{},
		},
		locs:     map[string]*time.Location{},
		tapCreds: map[string]policy.Credential{},
		tapUsers: map[string]policy.User{},
	}
	s.graph.Creds, s.graph.Users = s.tapCreds, s.tapUsers
	return s
}

// Apply takes one KV record and says what the host must do with it.
func (s *Store) Apply(key string, value []byte) Effect {
	switch {
	case strings.HasPrefix(key, policykv.PrefixCred):
		var w policykv.Credential
		if json.Unmarshal(value, &w) != nil {
			return Refused
		}
		if _, ok := toCredential(w); !ok {
			return Remove // unparseable bounds: drop it, as the controller does
		}
		return Persist

	case strings.HasPrefix(key, policykv.PrefixUser):
		var w policykv.User
		if json.Unmarshal(value, &w) != nil {
			return Refused
		}
		return Persist

	case strings.HasPrefix(key, policykv.PrefixLocation):
		var w policykv.Location
		if json.Unmarshal(value, &w) != nil {
			return Refused
		}
		loc, err := time.LoadLocation(w.Timezone)
		if err != nil {
			loc = time.UTC // as the controller does
		}
		s.locs[w.Code] = loc

	case strings.HasPrefix(key, policykv.PrefixSched):
		var w policykv.Schedule
		if json.Unmarshal(value, &w) != nil {
			return Refused
		}
		windows := make([]policy.Window, len(w.Windows))
		for i, win := range w.Windows {
			windows[i] = policy.Window{Days: win.Days, Start: win.Start, End: win.End}
		}
		s.graph.Schedules[w.Code] = policy.Schedule{Windows: windows, ObserveHolidays: w.ObserveHolidays}

	case strings.HasPrefix(key, policykv.PrefixPortal):
		var w policykv.Portal
		if json.Unmarshal(value, &w) != nil {
			return Refused
		}
		s.graph.Portals[w.Code] = policy.Portal{
			Code: w.Code, Type: w.Type, Location: w.Location,
			Posture: w.Posture, PulseSeconds: w.PulseSeconds,
			AutoPosture: w.AutoPosture, AutoSchedule: w.AutoSchedule,
		}

	case strings.HasPrefix(key, policykv.PrefixGroup):
		var w policykv.AccessGroup
		if json.Unmarshal(value, &w) != nil {
			return Refused
		}
		canArm, canDisarm := policy.ArmRights(w.AreaRights)
		s.graph.Groups[w.Code] = policy.AccessGroup{
			Code: w.Code, Portals: toSet(w.Portals), Schedule: w.Schedule,
			Areas: toSet(w.Areas), Outputs: toSet(w.AuxOutputs),
			CanArm: canArm, CanDisarm: canDisarm,
		}

	case strings.HasPrefix(key, policykv.PrefixRole):
		var w policykv.Role
		if json.Unmarshal(value, &w) != nil {
			return Refused
		}
		s.graph.Roles[w.Code] = policy.Role{Code: w.Code, Groups: w.Groups}

	default:
		return Refused
	}
	return Persist
}

// InMemory reports whether Apply keeps the key's record in memory, so the host
// must replay it into Apply at boot. Credentials and users are read from the
// store when a tap needs them, so they need no replay.
func InMemory(key string) bool {
	return !strings.HasPrefix(key, policykv.PrefixCred) && !strings.HasPrefix(key, policykv.PrefixUser)
}

// Decide decides a tap at the portal's standing posture, in its location's
// timezone. It reads the credential and its user from the store. A record that
// is missing, unreadable, or filed under the wrong key reads as absent, which
// denies.
func (s *Store) Decide(cred, portal string, at time.Time) policy.Decision {
	clear(s.tapCreds)
	clear(s.tapUsers)
	if c, ok := s.credential(cred); ok {
		s.tapCreds[cred] = c
		if u, ok := s.user(c.User); ok {
			s.tapUsers[u.ID] = u
		}
	}

	loc := time.UTC
	posture := ""
	if p, ok := s.graph.Portals[portal]; ok {
		posture = p.Posture
		if l, ok := s.locs[p.Location]; ok {
			loc = l
		}
	}
	return policy.Decide(&s.graph, loc, posture, cred, portal, at.UTC())
}

func (s *Store) credential(value string) (policy.Credential, bool) {
	rec, ok := s.get(policykv.PrefixCred + value)
	if !ok {
		return policy.Credential{}, false
	}
	var w policykv.Credential
	if json.Unmarshal(rec, &w) != nil || w.Value != value {
		return policy.Credential{}, false
	}
	return toCredential(w)
}

func (s *Store) user(id string) (policy.User, bool) {
	rec, ok := s.get(policykv.PrefixUser + id)
	if !ok {
		return policy.User{}, false
	}
	var w policykv.User
	if json.Unmarshal(rec, &w) != nil || w.ID != id {
		return policy.User{}, false
	}
	return policy.User{ID: w.ID, Status: w.Status, Roles: w.Roles}, true
}

// toCredential converts a wire credential. It fails when a bound does not
// parse, so the caller can fail closed.
func toCredential(w policykv.Credential) (policy.Credential, bool) {
	from, ok1 := parseOptionalTime(w.ValidFrom)
	until, ok2 := parseOptionalTime(w.ValidUntil)
	if !ok1 || !ok2 {
		return policy.Credential{}, false
	}
	return policy.Credential{
		Value: w.Value, User: w.User, Status: w.Status,
		ValidFrom: from, ValidUntil: until,
	}, true
}

func parseOptionalTime(v string) (time.Time, bool) {
	if v == "" {
		return time.Time{}, true
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func toSet(codes []string) map[string]struct{} {
	set := make(map[string]struct{}, len(codes))
	for _, c := range codes {
		set[c] = struct{}{}
	}
	return set
}

// MapStore is a store in memory, for tests and the fixture tool. It does what
// a host does: it carries out each Apply's effect.
type MapStore map[string][]byte

// Apply applies a record to s and carries out the effect on m.
func (m MapStore) Apply(s *Store, key string, value []byte) Effect {
	e := s.Apply(key, value)
	switch e {
	case Persist:
		m[key] = append([]byte(nil), value...)
	case Remove:
		delete(m, key)
	}
	return e
}

// Get reads a record.
func (m MapStore) Get(key string) ([]byte, bool) {
	v, ok := m[key]
	return v, ok
}
