// Package core is the controller's rules, apart from everything that does I/O:
// no NATS, no drivers, no locks, no goroutines, no clock. The caller passes the
// time. It runs natively in access-controller and, compiled to WebAssembly, on
// an ESP32 (docs/plan-esp32.md).
//
// Model is the policy graph as this box knows it, built from KV records one
// at a time, and the questions the controller asks of it. It is not safe for
// concurrent use: the caller guards it (controller.PolicyStore holds a
// read-write lock around it).
package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/stone-age-io/access-control/internal/policy"
	"github.com/stone-age-io/access-control/internal/policykv"
	"github.com/stone-age-io/access-control/internal/statuskv"
)

// ErrUnknownKey is returned for a key whose prefix names no record kind.
var ErrUnknownKey = errors.New("unknown key prefix, ignoring")

// locationEntry pairs a location record with its parsed timezone (resolved once
// on apply so the hot decision path never calls time.LoadLocation).
type locationEntry struct {
	location policykv.Location
	loc      *time.Location
}

// Binding is the controller-side hardware view of a portal: which edge box drives
// it and the *logical* relay/input indices on that box. Kept separate from
// policy.Portal so the pure decision graph stays free of hardware concerns. The
// model template (M3) maps these indices to physical lines.
type Binding struct {
	Controller      string
	LockRelay       int
	DpsInput        int
	RexInput        int
	HeldOpenSeconds int
	ReaderAddress   int  // OSDP PD address of this portal's reader (reader=="osdp")
	Maglock         bool // lock relay inverted: energize-to-lock (fail-safe maglock)
	DpsInvert       bool // DPS contact sense inverted (normally-open door contact)
	RexInvert       bool // REX contact sense inverted (normally-closed REX contact)
	RexUnlock       bool // a REX press also pulses the lock, not just shunts the alarm
	// Area membership (intrusion-lite). Area is the area code this portal belongs to
	// (empty = none); while armed, a forced open escalates to an area intrusion
	// alarm. DisarmOnGrant marks an entry door (a valid grant disarms Area — handled
	// centrally by accessd, not the controller). Operational, never in policy.Decide.
	Area          string
	DisarmOnGrant bool
}

// Model holds the whole-org policy graph. The graph proper (locations,
// schedules, portals, groups, roles and the rest) is small and held parsed in
// plain maps; credentials and users grow with the site, so they live in the
// Records and Decide reads the two a tap needs. Eventual consistency is
// fail-safe: an unknown credential, a user referencing a not-yet-synced role, or
// no policy at all all deny.
type Model struct {
	locations      map[string]locationEntry
	graph          policy.Policy                  // Creds and Users stay nil: see Records
	records        Records                        // credentials and users, as KV values under their keys
	controllers    map[string]policykv.Controller // controller code -> controller (for model/location)
	bindings       map[string]Binding             // portal code -> hardware binding
	holidayRecords map[string]policykv.Holiday    // holiday id -> record (graph.Holidays is rebuilt from this)
	auxInputs      map[string]policykv.AuxInput   // aux input code -> record
	auxOutputs     map[string]policykv.AuxOutput  // aux output code -> record
	areas          map[string]policykv.Area       // area code -> record
}

// NewModel returns an empty model that keeps credentials and users in a map.
// An empty model denies everything.
func NewModel() *Model { return NewModelWith(MapRecords{}) }

// NewModelWith returns an empty model that keeps credentials and users in r.
func NewModelWith(r Records) *Model {
	return &Model{
		locations:      make(map[string]locationEntry),
		records:        r,
		controllers:    make(map[string]policykv.Controller),
		bindings:       make(map[string]Binding),
		holidayRecords: make(map[string]policykv.Holiday),
		auxInputs:      make(map[string]policykv.AuxInput),
		auxOutputs:     make(map[string]policykv.AuxOutput),
		areas:          make(map[string]policykv.Area),
		graph: policy.Policy{
			Schedules: make(map[string]policy.Schedule),
			Portals:   make(map[string]policy.Portal),
			Roles:     make(map[string]policy.Role),
			Groups:    make(map[string]policy.AccessGroup),
			Holidays:  make(map[string]policy.HolidaySet),
			Areas:     make(map[string]policy.Area),
			Outputs:   make(map[string]policy.Output),
		},
	}
}

// Apply parses one KV record and writes it into the matching map. It reports
// whether the record was applied; the caller mirrors only applied records into
// the offline cache. A non-nil error says what was wrong, for the caller to log:
//
//   - a malformed value keeps the previous value for that key (fail-safe);
//   - a credential with an unparseable validity date is dropped (fail closed);
//   - a bad timezone is applied, as UTC, with an error;
//   - an unknown key is ErrUnknownKey.
func (m *Model) Apply(key string, value []byte) (bool, error) {
	switch {
	case strings.HasPrefix(key, policykv.PrefixLocation):
		var w policykv.Location
		if err := unmarshal(value, &w); err != nil {
			return false, err
		}
		var problem error
		loc, err := time.LoadLocation(w.Timezone)
		if err != nil {
			problem = fmt.Errorf("bad timezone %q for location %s, using UTC: %w", w.Timezone, w.Code, err)
			loc = time.UTC
		}
		m.locations[w.Code] = locationEntry{location: w, loc: loc}
		m.rebuildHolidays() // the location->calendar mapping feeds the holiday sets
		return true, problem

	case strings.HasPrefix(key, policykv.PrefixSched):
		var w policykv.Schedule
		if err := unmarshal(value, &w); err != nil {
			return false, err
		}
		m.graph.Schedules[w.Code] = toSchedule(w)

	case strings.HasPrefix(key, policykv.PrefixPortal):
		var w policykv.Portal
		if err := unmarshal(value, &w); err != nil {
			return false, err
		}
		m.graph.Portals[w.Code] = policy.Portal{
			Code: w.Code, Type: w.Type, Location: w.Location,
			Posture: w.Posture, PulseSeconds: w.PulseSeconds,
			AutoPosture: w.AutoPosture, AutoSchedule: w.AutoSchedule,
		}
		m.bindings[w.Code] = Binding{
			Controller: w.Controller, LockRelay: w.LockRelay,
			DpsInput: w.DpsInput, RexInput: w.RexInput,
			HeldOpenSeconds: w.HeldOpenSeconds, ReaderAddress: w.ReaderAddress,
			Maglock: w.IsMaglock(), DpsInvert: w.DPSInvert(), RexInvert: w.REXInvert(),
			RexUnlock: w.RexUnlock,
			Area:      w.Area, DisarmOnGrant: w.DisarmOnGrant,
		}

	case strings.HasPrefix(key, policykv.PrefixController):
		var w policykv.Controller
		if err := unmarshal(value, &w); err != nil {
			return false, err
		}
		m.controllers[w.Code] = w

	case strings.HasPrefix(key, policykv.PrefixHoliday):
		var w policykv.Holiday
		if err := unmarshal(value, &w); err != nil {
			return false, err
		}
		m.holidayRecords[strings.TrimPrefix(key, policykv.PrefixHoliday)] = w
		m.rebuildHolidays()

	case strings.HasPrefix(key, policykv.PrefixGroup):
		var w policykv.AccessGroup
		if err := unmarshal(value, &w); err != nil {
			return false, err
		}
		canArm, canDisarm := policy.ArmRights(w.AreaRights)
		m.graph.Groups[w.Code] = policy.AccessGroup{
			Code: w.Code, Portals: toSet(w.Portals), Schedule: w.Schedule,
			// Area/output grants are authorized centrally today (accessd's badge
			// routes), so nothing on this box reads these yet. They are mapped anyway
			// so the edge graph is a faithful copy of the wire: the day a keypad arms
			// a partition at the reader, policy.DecideArea works here with no wire
			// change and no risk of an empty set reading as "no grant".
			Areas: toSet(w.Areas), Outputs: toSet(w.AuxOutputs),
			CanArm: canArm, CanDisarm: canDisarm,
		}

	case strings.HasPrefix(key, policykv.PrefixRole):
		var w policykv.Role
		if err := unmarshal(value, &w); err != nil {
			return false, err
		}
		m.graph.Roles[w.Code] = policy.Role{Code: w.Code, Groups: w.Groups}

	case strings.HasPrefix(key, policykv.PrefixUser):
		var w policykv.User
		if err := unmarshal(value, &w); err != nil {
			return false, err
		}
		if err := m.records.Put(key, value); err != nil {
			return false, fmt.Errorf("storing user: %w", err)
		}

	case strings.HasPrefix(key, policykv.PrefixCred):
		var w policykv.Credential
		if err := unmarshal(value, &w); err != nil {
			return false, err
		}
		if _, ok := toCredential(w); !ok {
			// The mirror always emits RFC 3339, so an unparseable bound means a
			// corrupt value. Fail closed: drop the credential entirely (a tap then
			// reads as deny_unknown_credential) rather than honor a half-parsed one.
			problem := fmt.Errorf("credential has unparseable validity date (valid_from %q, valid_until %q), dropping (fail closed)",
				w.ValidFrom, w.ValidUntil)
			if err := m.records.Delete(key); err != nil {
				problem = fmt.Errorf("%w; and dropping it failed: %v", problem, err)
			}
			return false, problem
		}
		if err := m.records.Put(key, value); err != nil {
			return false, fmt.Errorf("storing credential: %w", err)
		}

	case strings.HasPrefix(key, policykv.PrefixAuxInput):
		var w policykv.AuxInput
		if err := unmarshal(value, &w); err != nil {
			return false, err
		}
		m.auxInputs[w.Code] = w

	case strings.HasPrefix(key, policykv.PrefixAuxOutput):
		var w policykv.AuxOutput
		if err := unmarshal(value, &w); err != nil {
			return false, err
		}
		m.auxOutputs[w.Code] = w
		m.graph.Outputs[w.Code] = policy.Output{Code: w.Code, Location: w.Location}

	case strings.HasPrefix(key, policykv.PrefixArea):
		var w policykv.Area
		if err := unmarshal(value, &w); err != nil {
			return false, err
		}
		m.areas[w.Code] = w
		// The graph copy carries only existence + location (the timezone an area
		// grant's schedule evaluates in). Arm-state stays in m.areas, where the
		// AreaManager resolves it — the pure package must not see operational state.
		m.graph.Areas[w.Code] = policy.Area{Code: w.Code, Location: w.Location}

	default:
		return false, ErrUnknownKey
	}
	return true, nil
}

// Remove deletes one KV record from the matching map, or from the Records for a
// credential or user. known is false for an unknown key prefix. err is a failed
// delete from the Records (the board's log is full): the record is still
// there, so the caller must log it.
func (m *Model) Remove(key string) (known bool, err error) {
	switch {
	case strings.HasPrefix(key, policykv.PrefixLocation):
		delete(m.locations, strings.TrimPrefix(key, policykv.PrefixLocation))
		m.rebuildHolidays() // a removed location drops its calendars' holiday sets
	case strings.HasPrefix(key, policykv.PrefixSched):
		delete(m.graph.Schedules, strings.TrimPrefix(key, policykv.PrefixSched))
	case strings.HasPrefix(key, policykv.PrefixPortal):
		code := strings.TrimPrefix(key, policykv.PrefixPortal)
		delete(m.graph.Portals, code)
		delete(m.bindings, code)
	case strings.HasPrefix(key, policykv.PrefixController):
		delete(m.controllers, strings.TrimPrefix(key, policykv.PrefixController))
	case strings.HasPrefix(key, policykv.PrefixHoliday):
		delete(m.holidayRecords, strings.TrimPrefix(key, policykv.PrefixHoliday))
		m.rebuildHolidays()
	case strings.HasPrefix(key, policykv.PrefixGroup):
		delete(m.graph.Groups, strings.TrimPrefix(key, policykv.PrefixGroup))
	case strings.HasPrefix(key, policykv.PrefixRole):
		delete(m.graph.Roles, strings.TrimPrefix(key, policykv.PrefixRole))
	case strings.HasPrefix(key, policykv.PrefixUser), strings.HasPrefix(key, policykv.PrefixCred):
		return true, m.records.Delete(key)
	case strings.HasPrefix(key, policykv.PrefixAuxInput):
		delete(m.auxInputs, strings.TrimPrefix(key, policykv.PrefixAuxInput))
	case strings.HasPrefix(key, policykv.PrefixAuxOutput):
		code := strings.TrimPrefix(key, policykv.PrefixAuxOutput)
		delete(m.auxOutputs, code)
		delete(m.graph.Outputs, code)
	case strings.HasPrefix(key, policykv.PrefixArea):
		code := strings.TrimPrefix(key, policykv.PrefixArea)
		delete(m.areas, code)
		delete(m.graph.Areas, code)
	default:
		return false, nil
	}
	return true, nil
}

// Decide resolves the portal's location timezone and delegates to the pure
// policy.Decide, with the credential presented and its user read from the
// Records. Effective posture is supplied by the caller (standing value,
// possibly overridden by a runtime command). Decide writes nothing the Model
// shares, so concurrent callers under a read lock are safe.
func (m *Model) Decide(posture, cred, portal string, atUTC time.Time) policy.Decision {
	loc := time.UTC
	if ap, ok := m.graph.Portals[portal]; ok {
		if le, ok := m.locations[ap.Location]; ok && le.loc != nil {
			loc = le.loc
		}
	}
	g := m.graph // a shallow copy: the maps are shared and only read
	g.Creds, g.Users = m.tapGraph(cred)
	return policy.Decide(&g, loc, posture, cred, portal, atUTC)
}

// DecideCommandGrant delegates to the pure policy.DecideCommandGrant. Effective
// posture is supplied by the caller, as for Decide.
func (m *Model) DecideCommandGrant(posture, portal string) policy.Decision {
	return policy.DecideCommandGrant(&m.graph, posture, portal)
}

// ResolvePosture computes a portal's effective posture:
//
//  1. a runtime command override (passed in; "" means none) wins;
//  2. else, while the portal's auto_schedule window is open, its auto_posture;
//  3. else the standing posture.
//
// source reports which of the three produced the posture (a statuskv.PostureSource*
// constant), so the status shadow — and the UI — can mark a manual override or an
// active scheduled posture distinctly from the standing state.
//
// It also reports whether the result is determinate. resolved=false means the
// portal has an auto_schedule whose schedule record or timezone is not loaded yet
// (e.g. mid reconnect re-sync): the returned posture is the safe standing value
// (so the decision path stays fail-safe), but the physical-hold reconciler should
// keep the previous hold rather than flap. An unknown portal resolves to ("",
// standing, true) — Decide denies it regardless.
func (m *Model) ResolvePosture(portal, override string, atUTC time.Time) (posture, source string, resolved bool) {
	if override != "" {
		return override, statuskv.PostureSourceOverride, true
	}
	ap, ok := m.graph.Portals[portal]
	if !ok {
		return "", statuskv.PostureSourceStanding, true
	}
	if ap.AutoSchedule != "" {
		sched, schedOK := m.graph.Schedules[ap.AutoSchedule]
		le, locOK := m.locations[ap.Location]
		if !schedOK || !locOK || le.loc == nil {
			return ap.Posture, statuskv.PostureSourceStanding, false // configured but unresolved: keep previous hold
		}
		if policy.ScheduleOpen(sched, le.loc, atUTC, m.graph.Holidays[ap.Location]) {
			return ap.AutoPosture, statuskv.PostureSourceScheduled, true
		}
	}
	return ap.Posture, statuskv.PostureSourceStanding, true
}

// ResolveArmState computes an area's effective arm-state, the arming analogue of
// ResolvePosture:
//
//  1. a durable arm_override (on the area record; "" means none) wins;
//  2. else, while the area's auto_schedule window is open, its auto_arm;
//  3. else the standing arm (empty ⇒ disarmed).
//
// source reports which of the three produced it (a statuskv.PostureSource*
// constant). resolved is false only when an auto_schedule is configured but its
// schedule/timezone is not loaded yet — armed is then the safe standing value, but
// the caller should keep the previous shadow rather than flap during a re-sync.
//
// Fail-safe direction is the INVERSE of access: an unknown/dangling/unresolved
// area must never spuriously arm (a false arm storms alarms), so everything
// uncertain falls back to standing, default disarmed. An unknown area is disarmed.
func (m *Model) ResolveArmState(areaCode string, atUTC time.Time) (armed bool, source string, resolved bool) {
	a, ok := m.areas[areaCode]
	if !ok {
		return false, statuskv.PostureSourceStanding, true // unknown area: disarmed
	}
	if a.ArmOverride != "" {
		return a.ArmOverride == "armed", statuskv.PostureSourceOverride, true
	}
	standing := a.Arm == "armed"
	if a.AutoSchedule != "" {
		sched, schedOK := m.graph.Schedules[a.AutoSchedule]
		le, locOK := m.locations[a.Location]
		if !schedOK || !locOK || le.loc == nil {
			return standing, statuskv.PostureSourceStanding, false // configured but unresolved: keep previous
		}
		if policy.ScheduleOpen(sched, le.loc, atUTC, m.graph.Holidays[a.Location]) {
			return a.AutoArm == "armed", statuskv.PostureSourceScheduled, true
		}
	}
	return standing, statuskv.PostureSourceStanding, true
}

// FAISuppress reports whether a location suppresses alarm emission while its fire
// input is active (locations.fai_suppress). Suppression is the norm — forced/held
// alarms during an evacuation are false alarms — but it is opt-out per site: an
// install whose FACP asserts spuriously, or one that wants intrusion reporting to
// continue through an evacuation, turns it off.
//
// An unknown (not-yet-synced) location reads as true, matching the field's intended
// default and the unconditional behaviour this replaced: while fire is asserted,
// stay quiet unless a site has explicitly said otherwise.
func (m *Model) FAISuppress(location string) bool {
	le, ok := m.locations[location]
	if !ok {
		return true
	}
	return le.location.FAISuppress
}

// Area returns a copy of the area and whether it is known (for its location).
func (m *Model) Area(code string) (policykv.Area, bool) {
	a, ok := m.areas[code]
	return a, ok
}

// AreasForController returns the areas this controller participates in — those
// with at least one member point (aux_input OR portal) whose controller relation
// points at this box. The AreaManager uses it to decide which areas' shadows this
// box writes. Returns a fresh slice each call.
func (m *Model) AreasForController(controllerCode string) []policykv.Area {
	if controllerCode == "" {
		return nil
	}
	member := make(map[string]struct{})
	for _, ai := range m.auxInputs {
		if ai.Controller == controllerCode && ai.Area != "" {
			member[ai.Area] = struct{}{}
		}
	}
	for _, b := range m.bindings {
		if b.Controller == controllerCode && b.Area != "" {
			member[b.Area] = struct{}{}
		}
	}
	var out []policykv.Area
	for code := range member {
		if a, ok := m.areas[code]; ok {
			out = append(out, a)
		}
	}
	return out
}

// AreaControllers returns the sorted, distinct set of controller codes with a
// member point (aux_input OR portal) in the given area — the full participant set
// ("peers"). Each controller stamps this into its arm shadow so the console can
// tell "all participants armed" from "a participant never reported." Returns a
// fresh slice.
func (m *Model) AreaControllers(areaCode string) []string {
	set := make(map[string]struct{})
	for _, ai := range m.auxInputs {
		if ai.Area == areaCode && ai.Controller != "" {
			set[ai.Controller] = struct{}{}
		}
	}
	for _, b := range m.bindings {
		if b.Area == areaCode && b.Controller != "" {
			set[b.Controller] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	sort.Strings(out) // stable peers list so identical state doesn't churn the shadow
	return out
}

// AuxInputMeta returns an aux input's area code and point type, looked up at trip
// time so a config change needs no re-arm. ok is false for an unknown input.
func (m *Model) AuxInputMeta(code string) (area, pointType string, ok bool) {
	ai, ok := m.auxInputs[code]
	if !ok {
		return "", "", false
	}
	return ai.Area, ai.PointType, true
}

// Portal returns a copy of the portal and whether it is known. The tap loop uses
// it to resolve the standing posture, the type, and the location (for subjects).
func (m *Model) Portal(code string) (policy.Portal, bool) {
	ap, ok := m.graph.Portals[code]
	return ap, ok
}

// PortalsForController returns the portals bound to the given controller code.
// The portal reconciler uses it to decide which readers/locks this box arms;
// binding lives in policy (central), so reassigning a portal to another box takes
// effect without a controller restart. Returns a fresh slice each call.
func (m *Model) PortalsForController(controllerCode string) []policy.Portal {
	var out []policy.Portal
	for code, b := range m.bindings {
		if b.Controller != controllerCode {
			continue
		}
		if ap, ok := m.graph.Portals[code]; ok {
			out = append(out, ap)
		}
	}
	return out
}

// Binding returns a portal's hardware binding (relay/input indices) and whether
// it is known. The runtime/drivers use it to resolve which physical lines to
// drive (via the controller's model template).
func (m *Model) Binding(code string) (Binding, bool) {
	b, ok := m.bindings[code]
	return b, ok
}

// Controller returns a controller record (for its model/location) and whether it
// is known.
func (m *Model) Controller(code string) (policykv.Controller, bool) {
	c, ok := m.controllers[code]
	return c, ok
}

// AuxInputsForController returns the aux inputs bound to the given controller
// code. The AuxManager uses it to decide which input lines this box arms. Returns
// a fresh slice each call.
func (m *Model) AuxInputsForController(controllerCode string) []policykv.AuxInput {
	var out []policykv.AuxInput
	for _, ai := range m.auxInputs {
		if ai.Controller == controllerCode {
			out = append(out, ai)
		}
	}
	return out
}

// AuxOutputsForController returns the aux outputs bound to the given controller code.
func (m *Model) AuxOutputsForController(controllerCode string) []policykv.AuxOutput {
	var out []policykv.AuxOutput
	for _, ao := range m.auxOutputs {
		if ao.Controller == controllerCode {
			out = append(out, ao)
		}
	}
	return out
}

// AuxOutput returns an aux output record (for its pulse default) and whether it
// is known.
func (m *Model) AuxOutput(code string) (policykv.AuxOutput, bool) {
	ao, ok := m.auxOutputs[code]
	return ao, ok
}

// Counts returns the number of records loaded per kind, for the diagnostics
// page ("what actually synced to this box"). Credentials and users read -1
// when the Records cannot count them cheaply.
func (m *Model) Counts() map[string]int {
	return map[string]int{
		"portals":     len(m.graph.Portals),
		"credentials": count(m.records, policykv.PrefixCred),
		"users":       count(m.records, policykv.PrefixUser),
		"roles":       len(m.graph.Roles),
		"groups":      len(m.graph.Groups),
		"schedules":   len(m.graph.Schedules),
		"holidays":    len(m.holidayRecords),
		"bindings":    len(m.bindings),
		"controllers": len(m.controllers),
		"aux_inputs":  len(m.auxInputs),
		"aux_outputs": len(m.auxOutputs),
		"areas":       len(m.areas),
	}
}

// unmarshal decodes a KV value. A malformed value is an error that keeps the
// previous value.
func unmarshal(value []byte, dst any) error {
	if err := json.Unmarshal(value, dst); err != nil {
		return fmt.Errorf("malformed KV value, keeping previous: %w", err)
	}
	return nil
}

func toSchedule(w policykv.Schedule) policy.Schedule {
	windows := make([]policy.Window, len(w.Windows))
	for i, win := range w.Windows {
		windows[i] = policy.Window{Days: win.Days, Start: win.Start, End: win.End}
	}
	return policy.Schedule{Windows: windows, ObserveHolidays: w.ObserveHolidays}
}

// mergeHolidaySet unions src into dst (lazily allocating dst's maps), so a
// location can observe several calendars whose dates pool into one HolidaySet.
func mergeHolidaySet(dst *policy.HolidaySet, src policy.HolidaySet) {
	for d := range src.Dates {
		if dst.Dates == nil {
			dst.Dates = make(map[string]struct{})
		}
		dst.Dates[d] = struct{}{}
	}
	for r := range src.Recurring {
		if dst.Recurring == nil {
			dst.Recurring = make(map[string]struct{})
		}
		dst.Recurring[r] = struct{}{}
	}
}

// rebuildHolidays regenerates the per-location HolidaySets in the graph by joining
// holiday records (grouped by their calendar) against each location's observed
// calendars: a location's set is the union of every calendar it references. Both
// holidays and locations are few (dozens per org), so a full rebuild on each change
// is cheaper than incremental set surgery. It depends on BOTH m.holidayRecords and
// m.locations, so it must run on location changes as well as holiday changes. A full
// rebuild also makes KV key arrival order irrelevant: whether a location or its
// holidays sync first, the final state converges.
func (m *Model) rebuildHolidays() {
	// 1. Group holidays by their calendar code.
	byCalendar := make(map[string]policy.HolidaySet)
	for _, h := range m.holidayRecords {
		if h.Calendar == "" || len(h.Date) != 10 {
			continue // dangling/malformed: fail-safe skip (a missing holiday just doesn't close)
		}
		set := byCalendar[h.Calendar]
		if h.Recurring {
			if set.Recurring == nil {
				set.Recurring = make(map[string]struct{})
			}
			set.Recurring[h.Date[5:]] = struct{}{} // "YYYY-MM-DD" -> "MM-DD"
		} else {
			if set.Dates == nil {
				set.Dates = make(map[string]struct{})
			}
			set.Dates[h.Date] = struct{}{}
		}
		byCalendar[h.Calendar] = set
	}

	// 2. Expand to per-location: union the calendars each location observes.
	out := make(map[string]policy.HolidaySet)
	for code, le := range m.locations {
		var merged policy.HolidaySet
		for _, cal := range le.location.HolidayCalendars {
			mergeHolidaySet(&merged, byCalendar[cal])
		}
		if merged.Dates != nil || merged.Recurring != nil {
			out[code] = merged
		}
	}
	m.graph.Holidays = out
}

func toSet(codes []string) map[string]struct{} {
	set := make(map[string]struct{}, len(codes))
	for _, c := range codes {
		set[c] = struct{}{}
	}
	return set
}
