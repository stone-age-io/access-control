// Package osdp is the Linux OSDP Control Panel (CP/ACU) driver: it owns one
// RS485 bus and runs the protocol machine in internal/core/osdp over it. The
// machine (the per-PD state machine, sequence, retry and offline rules, and
// card decoding) is pure and is the same one the ESP32 board runs; this
// package is only its shell: a goroutine that feeds it the time and the bytes
// the serial port read, sends the frames it asks for, logs its notes, and
// streams its card reads.
//
// v1 is clear-text only (see internal/core/osdp). Secure Channel is a planned
// fast-follow (see docs/protocol.md / the plan's Appendix B).
package osdp

import (
	"context"
	"sync"
	"time"

	core "github.com/stone-age-io/access-control/internal/core/osdp"
	"github.com/stone-age-io/access-control/internal/logger"
)

// idleNap is how long the loop sleeps when no command is in flight and no PD
// is due. A package var only so tests can shrink it; the protocol's own timing
// is core.DefaultTiming.
var idleNap = 5 * time.Millisecond

// Transceiver is the byte pipe to one RS485 bus. Send writes a full command
// frame (blocking until it is on the wire, so half-duplex direction can turn
// around); Receive reads whatever bytes are available, blocking up to the
// transport's own short read timeout and returning (0, nil) on timeout.
type Transceiver interface {
	Send(frame []byte) error
	Receive(buf []byte) (int, error)
	Close() error
}

// CardRead is one card presentation; see core.CardRead.
type CardRead = core.CardRead

// Bus owns one RS485 bus and the PDs armed on it.
type Bus struct {
	t     Transceiver
	log   *logger.Logger
	cards chan CardRead

	mu    sync.Mutex
	panel *core.Panel // guarded by mu: Arm and Disarm come from the reconciler

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewBus wires a CP engine to a transceiver. Nothing is polled until Arm adds a
// PD and Start launches the bus loop.
func NewBus(t Transceiver, log *logger.Logger) *Bus {
	return &Bus{
		t:     t,
		log:   log.With("component", "osdp-bus"),
		cards: make(chan CardRead, 64),
		panel: core.NewPanel(),
	}
}

// Cards is the stream of decoded card presentations. Closed after Stop.
func (b *Bus) Cards() <-chan CardRead { return b.cards }

// Arm starts polling a PD address. Idempotent.
func (b *Bus) Arm(addr byte) {
	b.mu.Lock()
	armed := b.panel.Arm(addr)
	b.mu.Unlock()
	if armed {
		b.log.Info("PD armed", "addr", addr)
	}
}

// Disarm stops polling a PD address. Unknown addresses are a no-op.
func (b *Bus) Disarm(addr byte) {
	b.mu.Lock()
	disarmed := b.panel.Disarm(addr)
	b.mu.Unlock()
	if disarmed {
		b.log.Info("PD disarmed", "addr", addr)
	}
}

// Start launches the bus loop until the context is cancelled or Stop is called.
func (b *Bus) Start(ctx context.Context) {
	rctx, cancel := context.WithCancel(ctx)
	b.cancel = cancel
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.run(rctx)
	}()
}

// Stop ends the bus loop, waits for it to exit, closes the card stream, and
// releases the transceiver.
func (b *Bus) Stop() {
	if b.cancel != nil {
		b.cancel()
	}
	b.wg.Wait()
	close(b.cards)
	_ = b.t.Close()
}

// run is the shell: step the machine, send what it asks, read while a command
// is in flight, and nap when nothing is.
func (b *Bus) run(ctx context.Context) {
	b.log.Info("bus loop started")
	buf := make([]byte, 256)
	var rx []byte
	for ctx.Err() == nil {
		b.mu.Lock()
		out := b.panel.Step(time.Now(), rx)
		b.mu.Unlock()
		rx = nil
		b.handle(out)

		if out.Send != nil {
			if err := b.t.Send(out.Send); err != nil {
				b.fail(err)
				continue
			}
		}

		b.mu.Lock()
		waiting := b.panel.Waiting()
		b.mu.Unlock()
		if waiting {
			n, err := b.t.Receive(buf)
			if err != nil {
				b.fail(err)
				continue
			}
			rx = buf[:n] // Step copies what it keeps
			continue
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(idleNap):
		}
	}
}

// fail tells the machine the exchange in flight failed on I/O.
func (b *Bus) fail(err error) {
	b.mu.Lock()
	out := b.panel.Fail(time.Now(), err)
	b.mu.Unlock()
	b.handle(out)
}

// handle logs the machine's notes and streams its card reads; the loop sends
// any frame it asks for.
func (b *Bus) handle(out core.Output) {
	for _, n := range out.Notes {
		switch n.Level {
		case core.Warn:
			b.log.Warn(n.Msg, n.Args...)
		case core.Info:
			b.log.Info(n.Msg, n.Args...)
		default:
			b.log.Debug(n.Msg, n.Args...)
		}
	}
	for _, c := range out.Cards {
		select {
		case b.cards <- c:
			b.log.Info("card read", "addr", c.Addr, "bits", c.BitCount, "cred", c.Credential)
		default:
			b.log.Warn("card queue full; dropping card read", "addr", c.Addr)
		}
	}
}
