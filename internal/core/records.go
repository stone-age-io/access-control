package core

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/stone-age-io/access-control/internal/policy"
	"github.com/stone-age-io/access-control/internal/policykv"
)

// Records is where a Model keeps credentials and users: the records that grow
// with the site, so they are not held parsed in memory. The Linux controller
// uses MapRecords; the board uses its append-only log in flash. A record is
// stored as the KV value, under its KV key.
//
// Put and Delete may fail on the board (the log is full); Apply and Remove
// report that, so the caller can log it. A failed Delete leaves a credential in
// place, so it matters as much as a failed Put.
type Records interface {
	Get(key string) ([]byte, bool)
	Put(key string, value []byte) error
	Delete(key string) error
}

// InMemory reports whether a Model keeps the key's record in memory, parsed,
// rather than in its Records. A host whose Records survive a restart (the
// board's log) persists the in-memory kinds too, and replays them into Apply at
// boot; credentials and users need no replay.
func InMemory(key string) bool {
	return !strings.HasPrefix(key, policykv.PrefixCred) && !strings.HasPrefix(key, policykv.PrefixUser)
}

// MapRecords is Records in a map: the Linux controller's, and the tests'.
type MapRecords map[string][]byte

// Get returns the record stored under key.
func (r MapRecords) Get(key string) ([]byte, bool) {
	v, ok := r[key]
	return v, ok
}

// Put stores a copy of value under key.
func (r MapRecords) Put(key string, value []byte) error {
	r[key] = append([]byte(nil), value...)
	return nil
}

// Delete removes the record under key.
func (r MapRecords) Delete(key string) error {
	delete(r, key)
	return nil
}

// Count returns how many records have the prefix, for the diagnostics page.
func (r MapRecords) Count(prefix string) int {
	n := 0
	for k := range r {
		if strings.HasPrefix(k, prefix) {
			n++
		}
	}
	return n
}

// count returns how many records r holds under the prefix, or -1 when r cannot
// say cheaply (the board's log keeps no count per kind).
func count(r Records, prefix string) int {
	if c, ok := r.(interface{ Count(string) int }); ok {
		return c.Count(prefix)
	}
	return -1
}

// tapGraph returns the credential and user maps policy.Decide reads for one
// tap: the credential presented and its user, read from the Records. A record
// that is missing, unreadable, or filed under a key that does not match it
// reads as absent, which denies. The maps are fresh for each tap, so
// concurrent readers of the Model share nothing they write.
func (m *Model) tapGraph(cred string) (map[string]policy.Credential, map[string]policy.User) {
	creds := map[string]policy.Credential{}
	users := map[string]policy.User{}
	c, ok := m.credential(cred)
	if !ok {
		return creds, users
	}
	creds[cred] = c
	if u, ok := m.user(c.UserCode); ok {
		users[u.Code] = u
	}
	return creds, users
}

func (m *Model) credential(value string) (policy.Credential, bool) {
	rec, ok := m.records.Get(policykv.PrefixCred + value)
	if !ok {
		return policy.Credential{}, false
	}
	var w policykv.Credential
	if json.Unmarshal(rec, &w) != nil || w.Value != value {
		return policy.Credential{}, false
	}
	return toCredential(w)
}

func (m *Model) user(code string) (policy.User, bool) {
	rec, ok := m.records.Get(policykv.PrefixUser + code)
	if !ok {
		return policy.User{}, false
	}
	var w policykv.User
	if json.Unmarshal(rec, &w) != nil || w.Code != code {
		return policy.User{}, false
	}
	return policy.User{Code: w.Code, Status: w.Status, Roles: w.Roles}, true
}

// toCredential converts a wire credential. It fails when a validity bound does
// not parse, so the caller can fail closed.
func toCredential(w policykv.Credential) (policy.Credential, bool) {
	from, ok1 := parseOptionalTime(w.ValidFrom)
	until, ok2 := parseOptionalTime(w.ValidUntil)
	if !ok1 || !ok2 {
		return policy.Credential{}, false
	}
	return policy.Credential{
		Value: w.Value, UserCode: w.UserCode, Status: w.Status,
		ValidFrom: from, ValidUntil: until,
	}, true
}

// parseOptionalTime parses an optional RFC 3339 timestamp. An empty string is a
// valid "unbounded" value (zero time, ok). A non-empty value that fails to parse
// returns ok=false so the caller can fail closed.
func parseOptionalTime(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, true
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}
