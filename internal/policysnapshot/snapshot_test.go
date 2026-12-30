package policysnapshot

import (
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/stone-age-io/access-control/internal/policy"
	"github.com/stone-age-io/access-control/internal/policykv"
)

// at is a fixed evaluation instant; windows are built relative to its weekday so
// the test is deterministic without depending on host tzdata (location tz is UTC).
var at = time.Date(2026, 6, 25, 14, 0, 0, 0, time.UTC)

func isoWD(t time.Time) int {
	wd := int(t.Weekday())
	if wd == 0 {
		return 7
	}
	return wd
}

func mk(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// baseEntries is a minimal grant setup: cred C1 → user u1 → role r1 → group g1
// (contains door1) under an open schedule, portal door1 at location hq (UTC),
// posture secure. Scenarios clone and mutate this.
func baseEntries(t *testing.T) map[string][]byte {
	open := policykv.Window{Days: []int{isoWD(at)}, Start: "00:00", End: "24:00"}
	return map[string][]byte{
		policykv.PrefixLocation + "hq":  mk(t, policykv.Location{Code: "hq", Timezone: "UTC"}),
		policykv.PrefixSched + "s1":     mk(t, policykv.Schedule{Code: "s1", Windows: []policykv.Window{open}, ObserveHolidays: true}),
		policykv.PrefixPortal + "door1": mk(t, policykv.Portal{Code: "door1", Type: "door", Location: "hq", Posture: "secure", PulseSeconds: 5}),
		policykv.PrefixGroup + "g1":     mk(t, policykv.AccessGroup{Code: "g1", Portals: []string{"door1"}, Schedule: "s1"}),
		policykv.PrefixRole + "r1":      mk(t, policykv.Role{Code: "r1", Groups: []string{"g1"}}),
		policykv.PrefixUser + "u1":      mk(t, policykv.User{Code: "u1", Status: "active", Roles: []string{"r1"}}),
		policykv.PrefixCred + "C1":      mk(t, policykv.Credential{Value: "C1", UserCode: "u1", Status: "active"}),
	}
}

func TestSimulate(t *testing.T) {
	closed := policykv.Window{Days: []int{isoWD(at)}, Start: "20:00", End: "23:00"} // 14:00 not inside

	tests := []struct {
		name       string
		mutate     func(map[string][]byte)
		cred       string
		portal     string
		override   string
		wantAllow  bool
		wantReason string
		wantSource string
	}{
		{
			name: "grant", cred: "C1", portal: "door1",
			wantAllow: true, wantReason: policy.ReasonAllowGrant, wantSource: SourceStanding,
		},
		{
			name: "unknown portal", cred: "C1", portal: "nope",
			wantReason: policy.ReasonDenyUnknownPoint, wantSource: SourceStanding,
		},
		{
			name: "unknown credential", cred: "ZZZ", portal: "door1",
			wantReason: policy.ReasonDenyUnknownCredential, wantSource: SourceStanding,
		},
		{
			name: "no access — group lacks portal",
			mutate: func(e map[string][]byte) {
				e[policykv.PrefixGroup+"g1"] = mk(t, policykv.AccessGroup{Code: "g1", Portals: []string{"otherdoor"}, Schedule: "s1"})
			},
			cred: "C1", portal: "door1",
			wantReason: policy.ReasonDenyNoAccess,
		},
		{
			name: "schedule closed",
			mutate: func(e map[string][]byte) {
				e[policykv.PrefixSched+"s1"] = mk(t, policykv.Schedule{Code: "s1", Windows: []policykv.Window{closed}})
			},
			cred: "C1", portal: "door1",
			wantReason: policy.ReasonDenyScheduleClosed,
		},
		{
			name: "revoked credential",
			mutate: func(e map[string][]byte) {
				e[policykv.PrefixCred+"C1"] = mk(t, policykv.Credential{Value: "C1", UserCode: "u1", Status: "revoked"})
			},
			cred: "C1", portal: "door1",
			wantReason: policy.ReasonDenyRevoked,
		},
		{
			name: "expired credential",
			mutate: func(e map[string][]byte) {
				e[policykv.PrefixCred+"C1"] = mk(t, policykv.Credential{
					Value: "C1", UserCode: "u1", Status: "active",
					ValidUntil: at.Add(-time.Hour).Format(time.RFC3339),
				})
			},
			cred: "C1", portal: "door1",
			wantReason: policy.ReasonDenyExpired,
		},
		{
			name: "lockdown posture (standing) beats a valid credential",
			mutate: func(e map[string][]byte) {
				e[policykv.PrefixPortal+"door1"] = mk(t, policykv.Portal{Code: "door1", Type: "door", Location: "hq", Posture: "lockdown", PulseSeconds: 5})
			},
			cred: "C1", portal: "door1",
			wantReason: policy.ReasonDenyLockdown,
		},
		{
			name: "override forces lockdown on a would-grant portal",
			cred: "C1", portal: "door1", override: "lockdown",
			wantReason: policy.ReasonDenyLockdown, wantSource: SourceOverride,
		},
		{
			name: "scheduled posture: auto_posture unlocked while window open",
			mutate: func(e map[string][]byte) {
				openNow := policykv.Window{Days: []int{isoWD(at)}, Start: "00:00", End: "24:00"}
				e[policykv.PrefixSched+"auto"] = mk(t, policykv.Schedule{Code: "auto", Windows: []policykv.Window{openNow}})
				e[policykv.PrefixPortal+"door1"] = mk(t, policykv.Portal{
					Code: "door1", Type: "door", Location: "hq", Posture: "secure", PulseSeconds: 5,
					AutoPosture: "unlocked", AutoSchedule: "auto",
				})
			},
			cred: "C1", portal: "door1",
			wantAllow: true, wantReason: policy.ReasonAllowPostureUnlocked, wantSource: SourceScheduled,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := baseEntries(t)
			if tc.mutate != nil {
				tc.mutate(e)
			}
			got := Build(e).Simulate(tc.cred, tc.portal, at, tc.override)
			if got.Allow != tc.wantAllow {
				t.Errorf("Allow = %v, want %v (reason %q)", got.Allow, tc.wantAllow, got.Reason)
			}
			if got.Reason != tc.wantReason {
				t.Errorf("Reason = %q, want %q", got.Reason, tc.wantReason)
			}
			if tc.wantSource != "" && got.PostureSource != tc.wantSource {
				t.Errorf("PostureSource = %q, want %q", got.PostureSource, tc.wantSource)
			}
		})
	}
}

// Holidays must close an observing schedule, mirroring the controller — proves the
// per-location calendar join in rebuildHolidays works end to end.
func TestSimulate_HolidayClosesSchedule(t *testing.T) {
	e := baseEntries(t)
	e[policykv.PrefixLocation+"hq"] = mk(t, policykv.Location{Code: "hq", Timezone: "UTC", HolidayCalendars: []string{"cal1"}})
	e[policykv.PrefixHoliday+"h1"] = mk(t, policykv.Holiday{Calendar: "cal1", Date: at.Format("2006-01-02")})

	got := Build(e).Simulate("C1", "door1", at, "")
	if got.Allow || got.Reason != policy.ReasonDenyScheduleClosed {
		t.Fatalf("holiday should close the schedule: got allow=%v reason=%q", got.Allow, got.Reason)
	}
}

// armEntries builds the minimal snapshot BaseArmState needs: a location, an area,
// and any schedules it references.
func armEntries(t *testing.T, loc policykv.Location, area policykv.Area, scheds ...policykv.Schedule) map[string][]byte {
	t.Helper()
	e := map[string][]byte{
		policykv.PrefixLocation + loc.Code: mk(t, loc),
		policykv.PrefixArea + area.Code:    mk(t, area),
	}
	for _, s := range scheds {
		e[policykv.PrefixSched+s.Code] = mk(t, s)
	}
	return e
}

// BaseArmState resolves the scheduled/standing arm-state (override excluded), the
// same tiers as the controller's ResolveArmState. It backs accessd's one-shot disarm
// release, so getting these cases right is the safety-relevant part.
func TestBaseArmState(t *testing.T) {
	hq := policykv.Location{Code: "hq", Timezone: "UTC"}
	openNow := policykv.Window{Days: []int{isoWD(at)}, Start: "00:00", End: "24:00"}
	closedNow := policykv.Window{Days: []int{isoWD(at)}, Start: "20:00", End: "23:00"}    // 14:00 outside
	midnightOpen := policykv.Window{Days: []int{isoWD(at)}, Start: "12:00", End: "02:00"} // crosses midnight, open at 14:00

	tests := []struct {
		name         string
		entries      map[string][]byte
		area         string
		wantArmed    bool
		wantResolved bool
	}{
		{
			name:    "no schedule, standing armed",
			entries: armEntries(t, hq, policykv.Area{Code: "a1", Location: "hq", Arm: "armed"}),
			area:    "a1", wantArmed: true, wantResolved: true,
		},
		{
			name:    "no schedule, standing disarmed",
			entries: armEntries(t, hq, policykv.Area{Code: "a1", Location: "hq", Arm: "disarmed"}),
			area:    "a1", wantArmed: false, wantResolved: true,
		},
		{
			name:    "no schedule, empty arm defaults disarmed",
			entries: armEntries(t, hq, policykv.Area{Code: "a1", Location: "hq"}),
			area:    "a1", wantArmed: false, wantResolved: true,
		},
		{
			name: "window open → auto_arm armed",
			entries: armEntries(t, hq,
				policykv.Area{Code: "a1", Location: "hq", Arm: "disarmed", AutoArm: "armed", AutoSchedule: "s1"},
				policykv.Schedule{Code: "s1", Windows: []policykv.Window{openNow}, ObserveHolidays: true}),
			area: "a1", wantArmed: true, wantResolved: true,
		},
		{
			name: "midnight-crossing window open → auto_arm armed",
			entries: armEntries(t, hq,
				policykv.Area{Code: "a1", Location: "hq", Arm: "disarmed", AutoArm: "armed", AutoSchedule: "s1"},
				policykv.Schedule{Code: "s1", Windows: []policykv.Window{midnightOpen}}),
			area: "a1", wantArmed: true, wantResolved: true,
		},
		{
			name: "window closed → standing (disarmed)",
			entries: armEntries(t, hq,
				policykv.Area{Code: "a1", Location: "hq", Arm: "disarmed", AutoArm: "armed", AutoSchedule: "s1"},
				policykv.Schedule{Code: "s1", Windows: []policykv.Window{closedNow}}),
			area: "a1", wantArmed: false, wantResolved: true,
		},
		{
			name: "window closed → standing (armed)",
			entries: armEntries(t, hq,
				policykv.Area{Code: "a1", Location: "hq", Arm: "armed", AutoArm: "disarmed", AutoSchedule: "s1"},
				policykv.Schedule{Code: "s1", Windows: []policykv.Window{closedNow}}),
			area: "a1", wantArmed: true, wantResolved: true,
		},
		{
			name: "holiday closes schedule → standing (disarmed)",
			entries: func() map[string][]byte {
				e := armEntries(t,
					policykv.Location{Code: "hq", Timezone: "UTC", HolidayCalendars: []string{"cal1"}},
					policykv.Area{Code: "a1", Location: "hq", Arm: "disarmed", AutoArm: "armed", AutoSchedule: "s1"},
					policykv.Schedule{Code: "s1", Windows: []policykv.Window{openNow}, ObserveHolidays: true})
				e[policykv.PrefixHoliday+"h1"] = mk(t, policykv.Holiday{Calendar: "cal1", Date: at.Format("2006-01-02")})
				return e
			}(),
			area: "a1", wantArmed: false, wantResolved: true,
		},
		{
			name: "auto_schedule set but schedule missing → unresolved",
			entries: armEntries(t, hq,
				policykv.Area{Code: "a1", Location: "hq", Arm: "armed", AutoArm: "armed", AutoSchedule: "ghost"}),
			area: "a1", wantArmed: true, wantResolved: false, // returns standing, resolved=false
		},
		{
			name:    "unknown area → unresolved",
			entries: armEntries(t, hq, policykv.Area{Code: "a1", Location: "hq", Arm: "armed"}),
			area:    "other", wantArmed: false, wantResolved: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			armed, resolved := Build(tc.entries).baseArmState(tc.area, at)
			if resolved != tc.wantResolved {
				t.Errorf("resolved = %v, want %v", resolved, tc.wantResolved)
			}
			if armed != tc.wantArmed {
				t.Errorf("armed = %v, want %v", armed, tc.wantArmed)
			}
		})
	}
}

// ShouldReleaseDisarm is the one-shot disarm gate: release only a SCHEDULED area whose
// base arm-state is now disarmed; a standing-only area (or an unresolved/unknown one) is
// never released here.
func TestShouldReleaseDisarm(t *testing.T) {
	hq := policykv.Location{Code: "hq", Timezone: "UTC"}
	openNow := policykv.Window{Days: []int{isoWD(at)}, Start: "00:00", End: "24:00"}
	closedNow := policykv.Window{Days: []int{isoWD(at)}, Start: "20:00", End: "23:00"}

	tests := []struct {
		name    string
		entries map[string][]byte
		area    string
		want    bool
	}{
		{
			name: "scheduled, window closed, standing disarmed → release",
			entries: armEntries(t, hq,
				policykv.Area{Code: "a1", Location: "hq", Arm: "disarmed", AutoArm: "armed", AutoSchedule: "s1"},
				policykv.Schedule{Code: "s1", Windows: []policykv.Window{closedNow}}),
			area: "a1", want: true,
		},
		{
			name: "scheduled, window open (base armed) → keep",
			entries: armEntries(t, hq,
				policykv.Area{Code: "a1", Location: "hq", Arm: "disarmed", AutoArm: "armed", AutoSchedule: "s1"},
				policykv.Schedule{Code: "s1", Windows: []policykv.Window{openNow}}),
			area: "a1", want: false,
		},
		{
			name:    "no schedule → never release (sticky)",
			entries: armEntries(t, hq, policykv.Area{Code: "a1", Location: "hq", Arm: "disarmed"}),
			area:    "a1", want: false,
		},
		{
			name: "schedule set but missing (unresolved) → keep",
			entries: armEntries(t, hq,
				policykv.Area{Code: "a1", Location: "hq", Arm: "disarmed", AutoArm: "armed", AutoSchedule: "ghost"}),
			area: "a1", want: false,
		},
		{
			name:    "unknown area → keep",
			entries: armEntries(t, hq, policykv.Area{Code: "a1", Location: "hq", Arm: "disarmed"}),
			area:    "other", want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Build(tc.entries).ShouldReleaseDisarm(tc.area, at); got != tc.want {
				t.Errorf("ShouldReleaseDisarm = %v, want %v", got, tc.want)
			}
		})
	}
}

// A malformed value must be skipped (fail closed), not crash the build.
func TestBuild_MalformedValueSkipped(t *testing.T) {
	e := baseEntries(t)
	e[policykv.PrefixCred+"C1"] = []byte("{not json")
	got := Build(e).Simulate("C1", "door1", at, "")
	if got.CredKnown || got.Reason != policy.ReasonDenyUnknownCredential {
		t.Fatalf("malformed cred should be absent: got credKnown=%v reason=%q", got.CredKnown, got.Reason)
	}
}

// TestPortalsFor covers the badge view's door list. It answers "which doors are on
// this person's badge at all" — deliberately NOT "which would open right now", so it
// must ignore schedules, postures, and credential state while still failing safe on
// dangling references.
func TestPortalsFor(t *testing.T) {
	// A second portal + group + role, so multi-role and dedup are exercised.
	entries := baseEntries(t)
	entries[policykv.PrefixPortal+"door2"] = mk(t, policykv.Portal{
		Code: "door2", Type: "door", Location: "hq", Posture: "secure",
	})
	entries[policykv.PrefixGroup+"g2"] = mk(t, policykv.AccessGroup{
		Code: "g2", Portals: []string{"door1", "door2"}, Schedule: "s1",
	})
	entries[policykv.PrefixRole+"r2"] = mk(t, policykv.Role{Code: "r2", Groups: []string{"g2"}})
	// u1 holds both roles, whose groups overlap on door1.
	entries[policykv.PrefixUser+"u1"] = mk(t, policykv.User{
		Code: "u1", Status: "active", Roles: []string{"r1", "r2"},
	})
	// A group referencing a portal that does not exist, plus a dangling role and
	// group reference — each must contribute nothing rather than panic or appear.
	entries[policykv.PrefixGroup+"g3"] = mk(t, policykv.AccessGroup{
		Code: "g3", Portals: []string{"ghost-door"}, Schedule: "s1",
	})
	entries[policykv.PrefixRole+"r3"] = mk(t, policykv.Role{
		Code: "r3", Groups: []string{"g3", "missing-group"},
	})
	entries[policykv.PrefixUser+"u2"] = mk(t, policykv.User{
		Code: "u2", Status: "active", Roles: []string{"r3", "missing-role"},
	})

	snap := Build(entries)

	got := snap.PortalsFor("u1")
	sort.Strings(got)
	if len(got) != 2 || got[0] != "door1" || got[1] != "door2" {
		t.Errorf("PortalsFor(u1) = %v, want [door1 door2] (deduped across overlapping groups)", got)
	}

	// Dangling refs and unknown portal codes yield nothing, not a phantom door.
	if got := snap.PortalsFor("u2"); len(got) != 0 {
		t.Errorf("PortalsFor(u2) = %v, want empty (all references dangle)", got)
	}

	// An unknown user is not an error and grants nothing.
	if got := snap.PortalsFor("nobody"); got != nil && len(got) != 0 {
		t.Errorf("PortalsFor(unknown) = %v, want empty", got)
	}
}

// TestPortalLocationAndType back the command subject the badge unlock publishes to;
// an unknown portal must report not-known rather than an empty-but-ok value, or the
// caller would publish to a malformed subject.
func TestPortalLocationAndType(t *testing.T) {
	snap := Build(baseEntries(t))

	if loc, ok := snap.PortalLocation("door1"); !ok || loc != "hq" {
		t.Errorf("PortalLocation(door1) = (%q, %v), want (hq, true)", loc, ok)
	}
	if ptype, ok := snap.PortalType("door1"); !ok || ptype != "door" {
		t.Errorf("PortalType(door1) = (%q, %v), want (door, true)", ptype, ok)
	}
	if _, ok := snap.PortalLocation("ghost"); ok {
		t.Error("PortalLocation(ghost) reported ok for an unknown portal")
	}
	if _, ok := snap.PortalType("ghost"); ok {
		t.Error("PortalType(ghost) reported ok for an unknown portal")
	}
}

// targetEntries extends baseEntries with an area and an aux output, both granted by
// group g1 with the rights given — the setup the badge tier's area/output lists and
// arm decisions run against.
func targetEntries(t *testing.T, rights ...string) map[string][]byte {
	e := baseEntries(t)
	e[policykv.PrefixArea+"warehouse"] = mk(t, policykv.Area{
		Code: "warehouse", Name: "Warehouse", Location: "hq", Arm: "armed",
	})
	e[policykv.PrefixAuxOutput+"gate-relay"] = mk(t, policykv.AuxOutput{
		Code: "gate-relay", Location: "hq", RelayIndex: 3,
	})
	e[policykv.PrefixGroup+"g1"] = mk(t, policykv.AccessGroup{
		Code: "g1", Portals: []string{"door1"}, Schedule: "s1",
		Areas: []string{"warehouse"}, AuxOutputs: []string{"gate-relay"},
		AreaRights: rights,
	})
	return e
}

// AreasFor backs the badge's area list. An area granted with no rights must not
// appear at all: a holder shown an area they have no authority over learns about a
// space they cannot act on, and the fix is on the group, not the badge.
func TestAreasFor(t *testing.T) {
	both := Build(targetEntries(t, "arm", "disarm"))
	got := both.AreasFor("u1")
	if len(got) != 1 {
		t.Fatalf("AreasFor(u1) = %v, want one area", got)
	}
	if r := got["warehouse"]; !r.CanArm || !r.CanDisarm {
		t.Errorf("rights = %+v, want both", r)
	}

	armOnly := Build(targetEntries(t, "arm"))
	if r := armOnly.AreasFor("u1")["warehouse"]; !r.CanArm || r.CanDisarm {
		t.Errorf("arm-only rights = %+v, want {CanArm:true CanDisarm:false}", r)
	}

	if got := Build(targetEntries(t)).AreasFor("u1"); len(got) != 0 {
		t.Errorf("AreasFor with empty area_rights = %v, want nothing (fail closed)", got)
	}

	// An unknown user, and an area code with no area record, both yield nothing.
	if got := both.AreasFor("nobody"); len(got) != 0 {
		t.Errorf("AreasFor(unknown user) = %v, want empty", got)
	}
	ghost := targetEntries(t, "arm", "disarm")
	ghost[policykv.PrefixGroup+"g1"] = mk(t, policykv.AccessGroup{
		Code: "g1", Schedule: "s1", Areas: []string{"ghost-area"}, AreaRights: []string{"arm"},
	})
	if got := Build(ghost).AreasFor("u1"); len(got) != 0 {
		t.Errorf("AreasFor with a dangling area code = %v, want empty", got)
	}
}

// Rights union across groups: two groups each granting one right on one area give the
// holder both, the same way two groups granting one portal union their schedules.
func TestAreasForUnionsRights(t *testing.T) {
	e := targetEntries(t, "arm")
	e[policykv.PrefixGroup+"g2"] = mk(t, policykv.AccessGroup{
		Code: "g2", Schedule: "s1", Areas: []string{"warehouse"}, AreaRights: []string{"disarm"},
	})
	e[policykv.PrefixRole+"r1"] = mk(t, policykv.Role{Code: "r1", Groups: []string{"g1", "g2"}})

	if r := Build(e).AreasFor("u1")["warehouse"]; !r.CanArm || !r.CanDisarm {
		t.Errorf("rights = %+v, want both unioned across g1 (arm) and g2 (disarm)", r)
	}
}

func TestOutputsFor(t *testing.T) {
	snap := Build(targetEntries(t, "arm"))
	got := snap.OutputsFor("u1")
	if len(got) != 1 || got[0] != "gate-relay" {
		t.Errorf("OutputsFor(u1) = %v, want [gate-relay]", got)
	}
	// Outputs are not gated by area_rights — those govern arm actions only.
	if got := Build(targetEntries(t)).OutputsFor("u1"); len(got) != 1 {
		t.Errorf("OutputsFor with no area_rights = %v, want [gate-relay] (rights gate areas, not outputs)", got)
	}
	if got := snap.OutputsFor("nobody"); len(got) != 0 {
		t.Errorf("OutputsFor(unknown) = %v, want empty", got)
	}
}

// SimulateArea/SimulateOutput must run the real deciders over the snapshot's graph,
// resolving the timezone from the AREA's location rather than a portal's.
func TestSimulateAreaAndOutput(t *testing.T) {
	snap := Build(targetEntries(t, "arm"))

	if d := snap.SimulateArea("C1", "warehouse", policy.ArmActionArm, at); !d.Allow || d.Reason != policy.ReasonAllowAreaGrant {
		t.Errorf("SimulateArea(arm) = {%v %q}, want allow_area_grant", d.Allow, d.Reason)
	}
	if d := snap.SimulateArea("C1", "warehouse", policy.ArmActionDisarm, at); d.Allow || d.Reason != policy.ReasonDenyNoAreaRight {
		t.Errorf("SimulateArea(disarm) = {%v %q}, want deny_no_area_right", d.Allow, d.Reason)
	}
	if d := snap.SimulateArea("C1", "ghost", policy.ArmActionArm, at); d.Allow || d.Reason != policy.ReasonDenyUnknownArea {
		t.Errorf("SimulateArea(unknown area) = {%v %q}, want deny_unknown_area", d.Allow, d.Reason)
	}
	if d := snap.SimulateOutput("C1", "gate-relay", at); !d.Allow || d.Reason != policy.ReasonAllowOutputGrant {
		t.Errorf("SimulateOutput = {%v %q}, want allow_output_grant", d.Allow, d.Reason)
	}
	if d := snap.SimulateOutput("C1", "ghost", at); d.Allow || d.Reason != policy.ReasonDenyUnknownOutput {
		t.Errorf("SimulateOutput(unknown) = {%v %q}, want deny_unknown_output", d.Allow, d.Reason)
	}

	// The command subjects the badge routes publish to.
	if loc, ok := snap.AreaLocation("warehouse"); !ok || loc != "hq" {
		t.Errorf("AreaLocation(warehouse) = (%q, %v), want (hq, true)", loc, ok)
	}
	if loc, ok := snap.OutputLocation("gate-relay"); !ok || loc != "hq" {
		t.Errorf("OutputLocation(gate-relay) = (%q, %v), want (hq, true)", loc, ok)
	}
	if _, ok := snap.AreaLocation("ghost"); ok {
		t.Error("AreaLocation(ghost) reported ok for an unknown area")
	}
	if _, ok := snap.OutputLocation("ghost"); ok {
		t.Error("OutputLocation(ghost) reported ok for an unknown output")
	}
}

// The two copies of an area serve different jobs and must not be confused: the graph
// copy an authorization decision sees carries NO arm-state, while the arm-state copy
// ShouldReleaseDisarm reads keeps it. A decision that could see arm-state would be
// able to make authorization depend on it, which is exactly what DecideArea must not do.
func TestAreaGraphCopyCarriesNoArmState(t *testing.T) {
	snap := Build(targetEntries(t, "arm", "disarm"))
	if snap.graph.Areas["warehouse"].Location != "hq" {
		t.Fatalf("graph area = %+v, want location hq", snap.graph.Areas["warehouse"])
	}
	if snap.areas["warehouse"].Arm != "armed" {
		t.Errorf("arm-state copy lost the arm field: %+v", snap.areas["warehouse"])
	}
	// A disarmed area must authorize a disarm identically to an armed one: the grant
	// is over the action, not over the current state.
	e := targetEntries(t, "disarm")
	e[policykv.PrefixArea+"warehouse"] = mk(t, policykv.Area{Code: "warehouse", Location: "hq", Arm: "disarmed"})
	if d := Build(e).SimulateArea("C1", "warehouse", policy.ArmActionDisarm, at); !d.Allow {
		t.Errorf("disarming an already-disarmed area = %q, want allow (state is not authorization)", d.Reason)
	}
}
