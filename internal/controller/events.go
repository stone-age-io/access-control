package controller

import (
	"encoding/json"
	"fmt"

	"github.com/nats-io/nats.go"

	"github.com/stone-age-io/access-control/internal/subjects"
)

// Emitter publishes access events. The controller emits to the {app}.*.evt
// channel over core NATS; the ACC_EVENTS JetStream stream captures them for audit.
// An event carries a Nats-Msg-Id (subjects.EventMsg); a heartbeat does not.
type Emitter interface {
	Emit(subject string, payload any) error
}

type natsEmitter struct{ nc *nats.Conn }

// NewNATSEmitter returns an Emitter backed by a core NATS connection.
func NewNATSEmitter(nc *nats.Conn) Emitter { return &natsEmitter{nc: nc} }

func (e *natsEmitter) Emit(subject string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}
	return e.nc.PublishMsg(subjects.EventMsg(subject, b))
}

// TapEvent is emitted once per credential presentation, carrying the outcome.
// Source is the reader transport that produced the tap (drivers.SourceNATS /
// drivers.SourceOSDP) — omitted on shadows from an older controller.
//
// It names the cardholder by User and never carries the credential value: the
// event is stored, and a stored event holds no secret (ADR 0010 rule 7 in
// platform-docs). The value stays on this controller, in the diagnostics
// page's recent decisions and the "tap decided" log line.
type TapEvent struct {
	User   string `json:"user"`
	Allow  bool   `json:"allow"`
	Reason string `json:"reason"`
	TS     string `json:"ts"`
	Source string `json:"source,omitempty"`
}

// StateEvent is emitted when a portal's effective posture changes.
type StateEvent struct {
	Posture string `json:"posture"`
	Actor   string `json:"actor,omitempty"`
	Reason  string `json:"reason,omitempty"`
	TS      string `json:"ts"`
}
