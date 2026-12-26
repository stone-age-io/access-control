package controller

import (
	"encoding/json"
	"fmt"

	"github.com/nats-io/nats.go"

	"github.com/stone-age-io/access-control/internal/core"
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

// The event bodies, shared with the ESP32 board's controller.
type (
	TapEvent   = core.TapEvent
	StateEvent = core.StateEvent
)
