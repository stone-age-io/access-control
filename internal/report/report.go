// Package report is what a controller says about itself: the body of its health
// endpoint, and of the Linux controller's status page. It is only the shapes,
// so that the ESP32 board (internal/board) answers with the same ones.
package report

import "time"

// Report is the full diagnostics snapshot, serialized to /status.json and
// rendered by the /status HTML template.
type Report struct {
	GeneratedAt time.Time        `json:"generated_at"`
	Identity    Identity         `json:"identity"`
	Build       Build            `json:"build"`
	Board       *Board           `json:"board,omitempty"` // the ESP32 board only
	NATS        NATSStatus       `json:"nats"`
	Policy      PolicyStatus     `json:"policy"`
	Portals     []PortalView     `json:"portals"`
	Fire        []FireStatus     `json:"fire"`
	AuxOutputs  []AuxLive        `json:"aux_outputs"`
	AuxInputs   []AuxLive        `json:"aux_inputs"`
	Decisions   []DecisionRecord `json:"decisions,omitempty"` // most-recent first; never in Health
	Alarms      []AlarmRecord    `json:"alarms"`              // most-recent first
}

// Identity is the controller's configured identity and hardware selection.
type Identity struct {
	Code        string    `json:"code"`
	Location    string    `json:"location"`
	SubjectsApp string    `json:"subjects_app"`
	Driver      string    `json:"driver"`
	Model       string    `json:"model"`
	Reader      string    `json:"reader"`
	StartedAt   time.Time `json:"started_at"`
	Uptime      string    `json:"uptime"`
}

// Build is the binary's build provenance, read from the embedded VCS info.
type Build struct {
	GoVersion string `json:"go_version"`
	Revision  string `json:"revision"`
	Time      string `json:"time"`
	Modified  bool   `json:"modified"`
}

// Board is how the ESP32 board itself does: its free memory in bytes, and why it
// last started, as ESP-IDF numbers it (esp_reset_reason_t: 1 is power, 3 a
// restart it asked for itself, 4 to 7 a crash, 9 a supply that dipped).
type Board struct {
	FreeRAM     uint32 `json:"free_ram"`
	LowestRAM   uint32 `json:"lowest_ram"` // the least there was since it started
	FreePSRAM   uint32 `json:"free_psram"`
	ResetReason uint32 `json:"reset_reason"`
}

// NATSStatus is the controller's NATS connection health.
type NATSStatus struct {
	Connected  bool   `json:"connected"`
	URL        string `json:"url"`
	Reconnects uint64 `json:"reconnects"`
}

// PolicyStatus reports whether policy has synced, from where, and what loaded.
// State is "synced" (live KV), "cached" (running on the offline snapshot, NATS
// unreachable), or "loading" (default-deny boot window). SyncedAt is the cache's
// freshness time, meaningful only when State is "cached".
type PolicyStatus struct {
	Synced   bool           `json:"synced"`
	State    string         `json:"state"`
	SyncedAt time.Time      `json:"synced_at"`
	Counts   map[string]int `json:"counts"`
}

// PortalView joins a portal bound to this controller (the authoritative "what
// this box should drive" set) with its live runtime state and hardware binding.
// Armed is false when a bound portal has no live state yet — the "bound, not
// armed" case worth surfacing during install.
type PortalView struct {
	Code     string `json:"code"`
	Type     string `json:"type"`
	Location string `json:"location"`
	Armed    bool   `json:"armed"`

	Posture  string `json:"posture"`
	Source   string `json:"source"`
	Door     string `json:"door"`
	Held     bool   `json:"held"`
	Override string `json:"override"`
	AuthOpen bool   `json:"auth_open"`

	LockRelay       int `json:"lock_relay"`
	DpsInput        int `json:"dps_input"`
	RexInput        int `json:"rex_input"`
	HeldOpenSeconds int `json:"held_open_seconds"`
	ReaderAddress   int `json:"reader_address"`

	// Logical wiring sense the box armed each line with (vs. the board's electrical
	// polarity). Maglock = fail-safe energize-to-lock; DpsInvert/RexInvert = the
	// contact reads normally-open (DPS) / normally-closed (REX); RexUnlock = a REX
	// press also pulses the strike.
	Maglock   bool `json:"maglock"`
	DpsInvert bool `json:"dps_invert"`
	RexInvert bool `json:"rex_invert"`
	RexUnlock bool `json:"rex_unlock"`
}

// FireStatus reports a location's fire-input state (active = alarms suppressed).
type FireStatus struct {
	Location string `json:"location_code"`
	Active   bool   `json:"active"`
}

// DecisionRecord is one recent credential decision, retained for the diagnostics
// page so a field tech can tap a card and see exactly how it resolved. The
// credential value is kept verbatim — confirming the decoded card number is the
// point of the view.
type DecisionRecord struct {
	At       time.Time `json:"at"`
	Portal   string    `json:"portal_code"`
	Cred     string    `json:"cred"`
	UserCode string    `json:"user_code"`
	Allow    bool      `json:"allow"`
	Reason   string    `json:"reason"`
}

// AlarmRecord is one recent emitted alarm (forced/held/held_clear/no_entry, or an
// area intrusion), retained
// for the diagnostics page so door wiring can be verified during install.
type AlarmRecord struct {
	At    time.Time `json:"at"`
	Thing string    `json:"thing_code"` // the portal, or the area for an intrusion
	Kind  string    `json:"kind"`
}

// AuxLive is the runtime's live view of one aux point. Energized applies to
// outputs, Active to inputs.
type AuxLive struct {
	Code      string `json:"code"`
	Location  string `json:"location"`
	Energized bool   `json:"energized"`
	Active    bool   `json:"active"`
}
