//go:build !tinygo

package subjects

import (
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nuid"
)

// This file is apart from the rest because the ESP32 board builds this package
// with TinyGo, which cannot build nats.go.

// EventMsg builds the message for one publish. A subject on the evt channel gets
// a Nats-Msg-Id, made once per event, so the stream stores the event once even if
// a publish is retried within its duplicate window. Anything else, such as a
// heartbeat or a command, goes without one: no stream captures it.
func EventMsg(subject string, data []byte) *nats.Msg {
	msg := &nats.Msg{Subject: subject, Data: data}
	if IsEvent(subject) {
		msg.Header = nats.Header{}
		msg.Header.Set(jetstream.MsgIDHeader, nuid.Next())
	}
	return msg
}
