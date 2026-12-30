// Package policy holds the access-control policy graph and the pure decision
// function.
//
// It has no I/O and no concurrency control of its own: the caller (the edge
// controller) owns storage and locking and invokes Decide under a read lock.
// Keeping Decide a pure function over plain maps makes it run identically on the
// central app and the edge, and makes it trivially table-testable.
//
// The graph mirrors the operator's mental model 1:1 — user → roles → access
// groups → (portals + one schedule). A grant is the union over a user's
// access groups; a deny (revoked/suspended credential or user) overrides. There
// is deliberately no compiled/denormalized form: the data is small (low
// single-digit MB for a whole org) and the join is a cheap nested-map walk
// bounded by one user's role/group fan-out.
package policy

import "time"

// Posture is a portal's standing state. Effective posture is resolved by
// the controller (standing value from policy, optionally overridden by a command
// or a scheduled-posture window) and passed into Decide, so Decide stays pure.
//
// secure, free_access, and unlocked differ in two independent dimensions —
// whether the credential is consulted, and whether the strike is physically
// held open. Decide only owns the first; the controller owns the second
// (the reconciler holds the strike only for unlocked). See the table:
//
//	posture      credential consulted?   strike physically held?
//	secure       yes                     no (pulses on grant)
//	free_access  no (any tap opens)      no (pulses on tap)
//	unlocked     no (any tap opens)      yes (held open; no tap needed)
const (
	PostureSecure     = "secure"      // credential required (default)
	PostureFreeAccess = "free_access" // any tap opens (credential not consulted); strike still pulses, door stays closed
	PostureUnlocked   = "unlocked"    // physical hold — strike held open, no tap needed
	PostureLockdown   = "lockdown"    // deny all — beats a valid credential
	PostureDisabled   = "disabled"    // not enforcing / maintenance
)

// IsSettablePosture reports whether p is one of the five standing postures an
// operator may set on a portal. It excludes "clear", which is a revert directive
// handled by the command path, not a posture. The accessd command bridge and the
// edge controller both gate posture commands against this single predicate so
// their accepted sets cannot drift (free_access regressed exactly this way).
func IsSettablePosture(p string) bool {
	switch p {
	case PostureSecure, PostureFreeAccess, PostureUnlocked, PostureLockdown, PostureDisabled:
		return true
	default:
		return false
	}
}

// Status values shared by users and credentials. Anything other than
// StatusActive is treated as a deny.
const (
	StatusActive    = "active"
	StatusSuspended = "suspended"
	StatusRevoked   = "revoked"
)

// Decision reason codes. Stable strings — they flow verbatim into tap events
// and the events collection, so downstream consumers and dashboards can rely on
// them.
const (
	ReasonAllowGrant             = "allow_grant"
	ReasonAllowPostureUnlocked   = "allow_posture_unlocked"    // posture unlocked (B): credential not consulted
	ReasonAllowPostureFreeAccess = "allow_posture_free_access" // posture free_access (A): any tap opens, no validation
	ReasonAllowCommandGrant      = "allow_command_grant"       // operator-initiated grant (cmd.grant), no credential

	ReasonDenyUnknownCredential = "deny_unknown_credential"
	ReasonDenyRevoked           = "deny_revoked"
	ReasonDenyNotYetValid       = "deny_not_yet_valid" // credential presented before its valid_from
	ReasonDenyExpired           = "deny_expired"       // credential presented after its valid_until
	ReasonDenyNoAccess          = "deny_no_access"
	ReasonDenyScheduleClosed    = "deny_schedule_closed"
	ReasonDenyLockdown          = "deny_lockdown"
	ReasonDenyPointDisabled     = "deny_point_disabled"
	ReasonDenyUnknownPoint      = "deny_unknown_point"
)

// Reason codes for the non-portal targets an access group can grant — an area's
// arm-state and an aux output. Additive, and stable in the same way: they flow into
// audit rows and the operator's simulator verbatim. See DecideArea / DecideOutput.
const (
	ReasonAllowAreaGrant   = "allow_area_grant"   // may arm/disarm this area now
	ReasonAllowOutputGrant = "allow_output_grant" // may drive this aux output now

	ReasonDenyUnknownArea   = "deny_unknown_area"   // no such area in the graph
	ReasonDenyUnknownOutput = "deny_unknown_output" // no such aux output in the graph
	// deny_no_area_right: a group DOES grant this area, but not the action asked for
	// (arm vs disarm). Distinct from deny_no_access on purpose — it is the signature
	// of a group with areas chosen and area_rights left empty, which is a
	// misconfiguration an operator can fix, not an access decision.
	ReasonDenyNoAreaRight = "deny_no_area_right"
)

// Arm actions a badge holder (or a keypad) can ask for on an area. They are
// separate rights, not one: disarming turns intrusion detection off.
const (
	ArmActionArm    = "arm"
	ArmActionDisarm = "disarm"
)

// Policy is the in-memory access-control graph. All cross-references are by code
// (or credential value / user id), never by storage id, so the graph is
// self-contained and human-readable. Reads of nil maps are safe (zero value,
// not found), so a zero Policy{} default-denies everything.
type Policy struct {
	Schedules map[string]Schedule    // schedule code -> schedule
	Portals   map[string]Portal      // portal code -> portal
	Users     map[string]User        // user code -> user
	Roles     map[string]Role        // role code -> role
	Groups    map[string]AccessGroup // access-group code -> group
	Creds     map[string]Credential  // credential value -> credential (the tap lookup)
	Holidays  map[string]HolidaySet  // location code -> that site's holiday calendar

	// The non-portal targets a group can grant. Both hold only what an
	// authorization decision needs — existence and location (for the timezone the
	// schedule is evaluated in). Operational state deliberately stays out: an
	// area's arm-state is resolved by the controller (or accessd) like posture,
	// never here.
	Areas   map[string]Area   // area code -> area
	Outputs map[string]Output // aux-output code -> output
}

// Schedule is a reusable set of weekly time windows. The owning site supplies
// the timezone at evaluation time; a schedule carries no timezone of its own.
// ObserveHolidays (the operator-facing default is true) closes every window on a
// holiday of the evaluated portal's location.
type Schedule struct {
	Windows         []Window
	ObserveHolidays bool
}

// HolidaySet is one location's holiday calendar: explicit "YYYY-MM-DD" local
// dates plus "MM-DD" dates that recur every year. The zero value (nil maps)
// contains nothing, so a location with no holidays never closes a schedule.
type HolidaySet struct {
	Dates     map[string]struct{} // "2006-01-02"
	Recurring map[string]struct{} // "01-02"
}

// Contains reports whether the given local date falls on a holiday.
func (h HolidaySet) Contains(local time.Time) bool {
	if _, ok := h.Dates[local.Format("2006-01-02")]; ok {
		return true
	}
	_, ok := h.Recurring[local.Format("01-02")]
	return ok
}

// Window is one recurring time window. Days are ISO weekdays (1=Mon..7=Sun).
// Start/End are "HH:MM" local wall-clock; "24:00" is accepted as end-of-day.
// If End <= Start the window crosses midnight (e.g. 22:00–06:00).
type Window struct {
	Days  []int
	Start string
	End   string
}

// Portal is a controllable opening (door/gate/turnstile/elevator) or a logical
// access target. Type is the portal kind (also the {type} subject segment).
// Posture here is the standing default; the controller may override it with a
// runtime command or, while AutoSchedule's window is open, with AutoPosture
// (scheduled posture — both empty means no automation). Effective posture is
// resolved by the controller, never by the pure Decide.
type Portal struct {
	Code         string
	Type         string
	Location     string
	Posture      string
	PulseSeconds int
	AutoPosture  string // posture to adopt while AutoSchedule is open ("" = none)
	AutoSchedule string // schedule code gating AutoPosture ("" = none)
}

// User is an identity that holds credentials and roles.
type User struct {
	Code   string
	Status string
	Roles  []string // role codes
}

// Role is a named bundle of access groups assigned to users.
type Role struct {
	Code   string
	Groups []string // access-group codes
}

// AccessGroup ("access level") grants a set of targets under exactly one schedule.
// Each target set is a map for O(1) membership at decision time; an empty (or nil)
// set grants nothing of that kind, so a doors-only group is the zero case for the
// other two.
//
// CanArm/CanDisarm are the two arm rights over Areas, flattened from the wire's
// `area_rights` list at build time so the decision path does no slice scanning.
// Both false means the group grants no arm action at all, even when Areas is
// non-empty — see DecideArea and ReasonDenyNoAreaRight.
type AccessGroup struct {
	Code      string
	Portals   map[string]struct{}
	Schedule  string // schedule code
	Areas     map[string]struct{}
	Outputs   map[string]struct{}
	CanArm    bool
	CanDisarm bool
}

// Area is an arming grouping as the AUTHORIZATION path sees it: does it exist, and
// which site's clock and holidays does its schedule evaluate against. Its arm-state
// is absent on purpose — that is operational state, resolved outside this package.
type Area struct {
	Code     string
	Location string
}

// Output is a named auxiliary relay as the authorization path sees it. Like Area, it
// carries no operational state; the relay's wiring lives on the controller.
type Output struct {
	Code     string
	Location string
}

// Credential is an opaque string presented at a reader, mapping to one user.
// ValidFrom/ValidUntil are optional activation/expiry bounds (zero = unbounded);
// the controller parses them once on apply so Decide does no parsing on the hot
// path. A presentation outside the bounds denies.
type Credential struct {
	Value      string
	UserCode   string
	Status     string
	ValidFrom  time.Time
	ValidUntil time.Time
}

// Decision is the result of evaluating a credential presentation.
type Decision struct {
	Allow    bool
	Reason   string
	UserCode string // resolved user code when known, otherwise ""
	Pulse    int    // seconds to energize the strike when Allow
}
