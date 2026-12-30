package core

// TapEvent is emitted once per credential presentation, carrying the outcome.
// Source is the reader transport that produced the tap (drivers.SourceNATS /
// drivers.SourceOSDP) — omitted on shadows from an older controller.
//
// It names the cardholder by UserCode, for a card and for a remote unlock from
// their badge page, when they are known. Actor is the operator who opened the
// door from the console, by record id. It never has both.
//
// It never carries the credential value: the event is stored, and a stored event holds no secret (ADR 0010 rule 7 in
// platform-docs). The value stays on this controller, in the diagnostics
// page's recent decisions and the "tap decided" log line.
type TapEvent struct {
	UserCode string `json:"user_code,omitempty"`
	Actor    string `json:"actor,omitempty"`
	Allow    bool   `json:"allow"`
	Reason   string `json:"reason"`
	TS       string `json:"ts"`
	Source   string `json:"source,omitempty"`
}

// StateEvent is emitted when a portal's effective posture changes.
type StateEvent struct {
	Posture string `json:"posture"`
	Actor   string `json:"actor,omitempty"`
	Reason  string `json:"reason,omitempty"`
	TS      string `json:"ts"`
}
