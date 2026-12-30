// Package policykv defines the on-the-wire JSON shapes and key scheme for the
// policy graph mirrored into NATS KV (bucket ACC_POLICY), one key per record.
//
// It is the shared contract between the publisher (accessd's mirror, which
// writes these) and the consumer (the controller's PolicyStore, which parses
// them). Cross-references are stored as stable codes, never PocketBase ids, so
// keys and values stay human-readable and self-contained. A field that names
// another record says which kind: controller_code, area_codes (ADR 0013 rule 6 in
// platform-docs).
package policykv

// Format numbers the shape of these records. A controller keeps policy on disk,
// and the ESP32 board keeps it in flash. Read with other field names, a kept
// record would lose fields without an error: a maglock would read as a strike. So
// both store this number beside what they keep, and start empty when it differs.
// Raise it with every change that an old record does not survive.
const Format = 2

// CredentialValuePattern is the character set a credential value may use, as a Go
// regexp. A credential is stored at KV key "cred.<value>", so the value must keep
// that key inside the charset NATS JetStream accepts (jetstream.keyValid:
// `^[-/_=.a-zA-Z0-9]+$`, and no leading or trailing '.'). The trailing-dot rule is
// folded in by requiring a non-dot final character; a leading dot cannot matter
// because the "cred." prefix always precedes it.
//
// Unlike a location/portal code this is NOT a subject-token restriction — a
// credential value never appears in a subject, only in a message body — so '.' is
// allowed inside the value.
//
// It is the single source of truth for two paired checks: mirror.validKey (which
// keeps a malformed value from reaching the KV Put) and the `credentials.value`
// field Pattern (which rejects it at the API boundary, where the operator can see
// the error). Without the second, the failure is invisible: the record saves, the
// UI shows an active credential, and it silently never reaches a controller.
const CredentialValuePattern = `^[-/_=.a-zA-Z0-9]*[-/_=a-zA-Z0-9]$`

// Key prefixes. One KV key per record: "<prefix><natural-key>", e.g.
// "cred.CARD-001", "user.9KD-4PX", "portal.lobby-main".
const (
	PrefixLocation   = "location."
	PrefixSched      = "sched."
	PrefixPortal     = "portal."
	PrefixGroup      = "group."
	PrefixRole       = "role."
	PrefixUser       = "user."
	PrefixCred       = "cred."
	PrefixController = "controller."
	PrefixHoliday    = "holiday."
	PrefixAuxInput   = "auxin."
	PrefixAuxOutput  = "auxout."
	PrefixArea       = "area."
)

// Location carries the timezone (the controller resolves it once per evaluation)
// and the fire-alarm-input alarm-suppression flag. HolidayCalendars are the codes
// of the holiday calendars this site observes; the controller unions their dates
// into the location's HolidaySet (see PolicyStore.rebuildHolidays).
type Location struct {
	Code             string   `json:"code"`
	Name             string   `json:"name"`
	Timezone         string   `json:"timezone"`
	FAISuppress      bool     `json:"fai_suppress"`
	HolidayCalendars []string `json:"holiday_calendar_codes,omitempty"`
}

// Window is one recurring time window. Days are ISO weekdays (1=Mon..7=Sun);
// Start/End are "HH:MM" local wall-clock; End<=Start crosses midnight.
type Window struct {
	Days  []int  `json:"days"`
	Start string `json:"start"`
	End   string `json:"end"`
}

// Schedule is a reusable set of weekly windows. ObserveHolidays closes every
// window on a holiday of the evaluated portal's location (operator default true).
type Schedule struct {
	Code            string   `json:"code"`
	Windows         []Window `json:"windows"`
	ObserveHolidays bool     `json:"observe_holidays"`
}

// Holiday is one date on a holiday calendar (a location observes a set of these;
// it is no longer location-scoped). Calendar is the code of the owning calendar;
// Date is a local "YYYY-MM-DD" (the wall-clock day the site is closed); Recurring
// matches that month/day every year (for fixed-date holidays like Dec 25). One KV
// key per record, keyed by the PocketBase id (holidays carry no natural code).
type Holiday struct {
	Calendar  string `json:"calendar_code"`
	Date      string `json:"date"`
	Recurring bool   `json:"recurring"`
}

// Portal references its location by code; Type is the portal kind (also the
// {type} subject segment, a single NATS token); Posture is the standing default.
//
// Controller is the code of the edge box that drives this portal (empty if
// unassigned); LockRelay/DpsInput/RexInput are *logical* hardware indices on
// that box (the box's model template maps them to physical lines); HeldOpenSeconds
// is the door-open-too-long threshold. ReaderAddress is the OSDP PD address of
// this portal's reader on the controller's RS485 bus (used only when the
// controller's reader is "osdp"). These hardware fields are consumed only by the
// controller's PortalManager/runtime, never by the pure policy.Decide.
type Portal struct {
	Code            string `json:"code"`
	Type            string `json:"type"`
	Location        string `json:"location"`
	Posture         string `json:"posture"`
	PulseSeconds    int    `json:"pulse_seconds"`
	AutoPosture     string `json:"auto_posture,omitempty"`       // scheduled posture while AutoSchedule is open
	AutoSchedule    string `json:"auto_schedule_code,omitempty"` // schedule code gating AutoPosture
	Controller      string `json:"controller_code,omitempty"`
	LockRelay       int    `json:"lock_relay,omitempty"`
	DpsInput        int    `json:"dps_input,omitempty"`
	RexInput        int    `json:"rex_input,omitempty"`
	HeldOpenSeconds int    `json:"held_open_seconds,omitempty"`
	ReaderAddress   int    `json:"reader_address,omitempty"` // OSDP PD address (reader=="osdp")
	// Per-install wiring sense (consumed only by the controller's hardware arming,
	// never by policy.Decide). Empty = the common default for that input/lock.
	DpsContact string `json:"dps_contact,omitempty"` // "" / "nc" (default) / "no" door-position contact
	RexContact string `json:"rex_contact,omitempty"` // "" / "no" (default) / "nc" request-to-exit contact
	LockType   string `json:"lock_type,omitempty"`   // "" / "strike" (default) / "maglock"
	RexUnlock  bool   `json:"rex_unlock,omitempty"`  // REX press also pulses the lock, not just shunts the alarm
	// Area membership (intrusion-lite). Area is the code of the area this portal
	// belongs to (empty = none); while that area is armed, a forced open escalates
	// to an area intrusion alarm. DisarmOnGrant marks an entry door: a valid grant
	// here durably disarms Area. Both are consumed only by the controller runtime
	// (Area) and accessd's disarm sink (DisarmOnGrant), never by policy.Decide.
	Area          string `json:"area_code,omitempty"`
	DisarmOnGrant bool   `json:"disarm_on_grant,omitempty"`
}

// DPSInvert / REXInvert / IsMaglock translate the operator's contact-type / lock-type
// labels into the boolean line-sense inversion the hardware backend applies. The
// per-input default lives here, in one place: a door-position contact is normally
// CLOSED (closed when the door is shut), a REX contact is normally OPEN (closed
// when pressed) — so only the non-default value inverts.
func (p Portal) DPSInvert() bool { return p.DpsContact == "no" }
func (p Portal) REXInvert() bool { return p.RexContact == "nc" }
func (p Portal) IsMaglock() bool { return p.LockType == "maglock" }

// Controller is an edge box. It references its location by code; Model selects
// the hardware template. last_seen/status are not mirrored (accessd writes them
// from heartbeats), so they are absent here.
type Controller struct {
	Code     string `json:"code"`
	Name     string `json:"name"`
	Location string `json:"location"`
	Model    string `json:"model"`
}

// AuxInput is a named auxiliary digital input bound to a controller — like a
// portal's DPS/REX but standalone (no door semantics). Location and Controller
// are codes; InputIndex is a logical input index on the box (the model template
// maps it to a physical line). Area is the code of the area this input belongs to
// (empty = none); PointType ("" / "monitor" / "intrusion" / "tamper_24h") decides
// whether an active edge raises an intrusion alarm (see the controller runtime).
// Consumed only by the controller's AuxManager/runtime, never by policy.Decide.
type AuxInput struct {
	Code       string `json:"code"`
	Location   string `json:"location"`
	Controller string `json:"controller_code,omitempty"`
	InputIndex int    `json:"input_index,omitempty"`
	Contact    string `json:"contact,omitempty"`    // "" / "no" (default) / "nc" contact sense
	Area       string `json:"area_code,omitempty"`  // area code this input belongs to
	PointType  string `json:"point_type,omitempty"` // "" / monitor (default) / intrusion / tamper_24h
}

// Area is an arm-state grouping (logical, single-location, possibly spanning
// several controllers). All cross-refs are codes. Arm is the standing floor;
// ArmOverride is the durable operator override (empty = none); AutoArm/AutoSchedule
// are the scheduled arm-state (both-or-neither). The controller resolves the
// effective arm-state from these exactly as it resolves scheduled posture, and
// arming is purely derived from KV so a reboot re-derives it. Consumed only by the
// controller's AreaManager/runtime, never by policy.Decide.
type Area struct {
	Code         string `json:"code"`
	Name         string `json:"name,omitempty"`
	Location     string `json:"location"`
	Arm          string `json:"arm,omitempty"`                // standing: "" (=disarmed) / disarmed / armed
	ArmOverride  string `json:"arm_override,omitempty"`       // durable override: "" (none) / armed / disarmed
	AutoArm      string `json:"auto_arm,omitempty"`           // scheduled arm-state while AutoSchedule open
	AutoSchedule string `json:"auto_schedule_code,omitempty"` // schedule code gating AutoArm
}

// Invert reports whether the aux input's contact sense is inverted from the
// default (normally-open: closed when asserted). A normally-closed contact inverts.
func (a AuxInput) Invert() bool { return a.Contact == "nc" }

// AuxOutput is a named auxiliary relay bound to a controller — driven by the
// cmd.output command (on/off/pulse). RelayIndex is a logical relay index on the
// box; PulseSeconds is the default momentary-pulse duration.
type AuxOutput struct {
	Code         string `json:"code"`
	Location     string `json:"location"`
	Controller   string `json:"controller_code,omitempty"`
	RelayIndex   int    `json:"relay_index,omitempty"`
	PulseSeconds int    `json:"pulse_seconds,omitempty"`
}

// AccessGroup grants a set of targets — portals, areas, and aux outputs, each by
// code — under one schedule (by code). The three target kinds are independent, so
// an area-only group simply carries no portals; an empty list grants nothing.
//
// AreaRights names which arm actions Areas is granted for ("arm" and/or "disarm").
// EMPTY GRANTS NEITHER: arming and disarming are separate rights because disarming
// turns intrusion detection off and arming turns it on, and "may lock up but not
// silence the building" is a real role. See policy.DecideArea.
//
// Areas/AuxOutputs/AreaRights are consumed centrally today (accessd authorizes a
// badge holder's arm/disarm and output commands with policy.DecideArea /
// DecideOutput). They are mirrored anyway rather than read from PocketBase, so
// there is one authorization substrate rather than two — and so an OSDP keypad
// arming a partition at the reader, which is an edge decision, needs no new wire.
type AccessGroup struct {
	Code       string   `json:"code"`
	Portals    []string `json:"portal_codes"`
	Schedule   string   `json:"schedule_code"`
	Areas      []string `json:"area_codes,omitempty"`
	AuxOutputs []string `json:"aux_output_codes,omitempty"`
	AreaRights []string `json:"area_rights,omitempty"` // "arm" and/or "disarm"
}

// Role bundles access groups (by code).
type Role struct {
	Code   string   `json:"code"`
	Groups []string `json:"group_codes"`
}

// User (cardholder) references roles by code. Keyed in KV by their own code.
type User struct {
	Code   string   `json:"code"`
	Status string   `json:"status"`
	Roles  []string `json:"role_codes"`
}

// Credential maps an opaque value to a cardholder (by code). ValidFrom/ValidUntil
// are optional RFC 3339 activation/expiry bounds (empty = unbounded); the
// controller parses them once on apply. A present-but-unparseable bound fails
// closed (the credential denies).
type Credential struct {
	Value      string `json:"value"`
	UserCode   string `json:"user_code"`
	Status     string `json:"status"`
	ValidFrom  string `json:"valid_from,omitempty"`
	ValidUntil string `json:"valid_until,omitempty"`
}
