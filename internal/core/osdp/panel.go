// Package osdp is the OSDP Control Panel (CP/ACU) protocol machine: it polls the
// peripheral devices (PDs: card readers) armed on one RS485 bus and turns card
// presentations into CardReads. It builds on the byte-level codec in ./wire and
// keeps the CP architecture of osdp-dev/libosdp: a per-PD state machine (INIT,
// CAPDET, ONLINE, OFFLINE) round-robined across the bus, with libosdp's
// sequence, retry and offline rules.
//
// It does no I/O and reads no clock. The caller (on Linux the goroutine in
// internal/drivers/osdp; on the ESP32 board the C shell) owns the serial port
// and the time: it calls Step with the time and the bytes that arrived, and
// Step says what to send, when to call it again, which cards were read, and
// what to log. One command is in flight on the bus at a time.
//
// Clear-text only: a secure-channel reply parses to wire.ErrSecureUnsupported
// and is skipped, so the exchange times out and counts as failed (fail closed).
package osdp

import (
	"errors"
	"time"

	"github.com/stone-age-io/access-control/internal/core/osdp/wire"
)

// Timing is the machine's timing. The defaults follow libosdp where it makes
// sense, with a shorter offline window than libosdp's 300 s, since a door
// reader should recover from a transient glitch quickly.
type Timing struct {
	Response   time.Duration // wait for a reply before counting a failure
	Poll       time.Duration // min spacing between polls to one online PD
	MaxRetries int           // consecutive failed exchanges before a PD goes offline
	Offline    time.Duration // how long a PD stays offline before re-INIT
}

// DefaultTiming is what NewPanel uses.
var DefaultTiming = Timing{
	Response:   200 * time.Millisecond,
	Poll:       50 * time.Millisecond,
	MaxRetries: 8,
	Offline:    10 * time.Second,
}

// CardRead is one card presentation decoded from a PD's REPLY_RAW. Credential
// is the opaque string fed to policy (wire.CardRead.Credential); Addr ties it
// back to a PD so the caller can resolve the portal.
type CardRead struct {
	Addr       byte
	Credential string
	Format     byte
	BitCount   int
	At         time.Time
}

// Level is how loud a Note is.
type Level int

const (
	Debug Level = iota
	Info
	Warn
)

// Note is a line for the caller's log: a message and its key/value pairs.
type Note struct {
	Level Level
	Msg   string
	Args  []any
}

// Output is what the caller must do after a Step.
type Output struct {
	Send  []byte     // a frame to put on the bus now, or nil; good until the next Step
	Wake  time.Time  // call Step again by then, even if no bytes arrive; zero: no PD is armed
	Cards []CardRead // cards presented
	Notes []Note     // lines to log
}

type state int

const (
	stateInit    state = iota // send CMD_ID, establish the link (seq starts at 0)
	stateCapDet               // send CMD_CAP
	stateOnline               // steady-state CMD_POLL
	stateOffline              // unresponsive; wait, then re-INIT
)

func (s state) String() string {
	switch s {
	case stateInit:
		return "INIT"
	case stateCapDet:
		return "CAPDET"
	case stateOnline:
		return "ONLINE"
	case stateOffline:
		return "OFFLINE"
	default:
		return "?"
	}
}

// pd is the per-address state machine.
type pd struct {
	addr         byte
	state        state
	seq          int // -1 before INIT; first build sends 0, then 1→2→3→1…
	retry        int
	offlineUntil time.Time
	lastPoll     time.Time
}

// Panel is the machine for one bus. It is not safe for concurrent use.
type Panel struct {
	Timing Timing

	pds   map[byte]*pd
	order []byte
	last  int // index in order of the PD served last, for the round-robin

	// The exchange in flight, if waiting is not nil.
	waiting  *pd
	cmd      wire.Code
	txSeq    int
	sentAt   time.Time
	deadline time.Time
	rx       []byte // bytes received for it, not yet parsed into a reply

	tx []byte // the frame last sent; reused, since a bus is polled all day
}

// NewPanel returns a machine with no PDs armed and the default timing.
func NewPanel() *Panel {
	return &Panel{Timing: DefaultTiming, pds: make(map[byte]*pd), last: -1}
}

// Arm starts polling a PD address. It reports whether the address is new.
func (p *Panel) Arm(addr byte) bool {
	if _, ok := p.pds[addr]; ok {
		return false
	}
	p.pds[addr] = &pd{addr: addr, state: stateInit, seq: -1}
	p.order = append(p.order, addr)
	return true
}

// Disarm stops polling a PD address. It reports whether it was armed. An
// exchange in flight with it still completes.
func (p *Panel) Disarm(addr byte) bool {
	if _, ok := p.pds[addr]; !ok {
		return false
	}
	delete(p.pds, addr)
	for i, a := range p.order {
		if a == addr {
			p.order = append(p.order[:i], p.order[i+1:]...)
			if i <= p.last {
				p.last--
			}
			break
		}
	}
	return true
}

// Waiting reports whether a command is in flight, so the caller should be
// reading the bus.
func (p *Panel) Waiting() bool { return p.waiting != nil }

// Online returns how many PDs are armed, and how many of them answer.
func (p *Panel) Online() (online, armed int) {
	for _, d := range p.pds {
		if d.state == stateOnline {
			online++
		}
	}
	return online, len(p.pds)
}

// Step advances the machine. data is what arrived on the bus since the last
// call (nil if nothing did); bytes that arrive with no command in flight are
// dropped. Step finishes the exchange in flight if its reply arrived or its
// time ran out, then starts the next one, if a PD is due.
func (p *Panel) Step(now time.Time, data []byte) Output {
	var out Output
	if p.waiting != nil {
		reply, ok := p.take(data)
		switch {
		case ok:
			p.finish(now, reply, nil, &out)
		case !now.Before(p.deadline):
			p.finish(now, wire.Reply{}, errTimeout, &out)
		default:
			out.Wake = p.deadline
			return out
		}
	}
	p.start(now, &out)
	return out
}

// Fail ends the exchange in flight as failed, because the caller could not
// send its frame or read the bus. It sends nothing: the next Step, which its
// Wake says is due now, starts the next exchange.
func (p *Panel) Fail(now time.Time, err error) Output {
	out := Output{Wake: now}
	if p.waiting != nil {
		p.finish(now, wire.Reply{}, err, &out)
	}
	return out
}

var errTimeout = errors.New("osdp: no reply before timeout")

// start sends a command to the next PD that is due, if any, in round-robin
// order; otherwise it says when the next one will be.
func (p *Panel) start(now time.Time, out *Output) {
	var next *pd
	for i := range p.order {
		idx := (p.last + 1 + i) % len(p.order)
		d := p.pds[p.order[idx]]
		if p.due(d, now, out) {
			next, p.last = d, idx
			break
		}
	}
	if next == nil {
		out.Wake = p.nextDue()
		return
	}

	p.waiting = next
	p.cmd = commandFor(next.state)
	p.txSeq = nextSeq(next.seq) // recomputed each attempt; seq only advances on success
	p.sentAt = now
	p.deadline = now.Add(p.Timing.Response)
	p.rx = p.rx[:0]
	p.tx = wire.AppendCommand(p.tx[:0], next.addr, byte(p.txSeq), p.cmd, nil)
	out.Send = p.tx
	out.Wake = p.deadline
}

// due reports whether a PD should be sent a command now. An offline PD whose
// cool-down is over goes back to INIT.
func (p *Panel) due(d *pd, now time.Time, out *Output) bool {
	switch d.state {
	case stateOffline:
		if now.Before(d.offlineUntil) {
			return false // still in the offline cool-down
		}
		p.toState(d, stateInit, out) // cool-down elapsed; re-establish the link
	case stateOnline:
		if now.Sub(d.lastPoll) < p.Timing.Poll {
			return false // not yet time to poll this PD again
		}
	}
	return true
}

// nextDue is the soonest a PD becomes due, or zero with none armed.
func (p *Panel) nextDue() time.Time {
	var soonest time.Time
	for _, a := range p.order {
		d := p.pds[a]
		var at time.Time
		switch d.state {
		case stateOffline:
			at = d.offlineUntil
		case stateOnline:
			at = d.lastPoll.Add(p.Timing.Poll)
		default:
			return time.Time{} // unreachable: INIT and CAPDET are always due
		}
		if soonest.IsZero() || at.Before(soonest) {
			soonest = at
		}
	}
	return soonest
}

// take adds data to what the exchange in flight has received and returns its
// reply, once one has arrived (it is good until the next exchange starts). Packets that are not this PD's replies (our own
// TX echo on a half-duplex bus, or a foreign device) are skipped, as are
// packets that fail to parse.
func (p *Panel) take(data []byte) (wire.Reply, bool) {
	p.rx = append(p.rx, data...)
	for len(p.rx) > 0 {
		reply, consumed, err := wire.ParseReply(p.rx)
		if err == nil && reply.IsReply && reply.Address == p.waiting.addr {
			return reply, true
		}
		if err != nil && !errors.Is(err, wire.ErrNeedMore) && consumed == 0 {
			consumed = len(p.rx) // safety: avoid a spin on a zero-consume error
		}
		p.rx = p.rx[:copy(p.rx, p.rx[consumed:])]
		if errors.Is(err, wire.ErrNeedMore) {
			break // wait for more bytes
		}
		// Anything else is past: a foreign packet, or a hard framing error (CRC,
		// length, secure).
	}
	return wire.Reply{}, false
}

// finish ends the exchange in flight with its reply or its error.
func (p *Panel) finish(now time.Time, reply wire.Reply, err error, out *Output) {
	d := p.waiting
	p.waiting = nil
	if d.state == stateOnline {
		d.lastPoll = p.sentAt
	}
	if err != nil {
		p.onFailure(d, now, err, out)
		return
	}
	// A clean exchange: commit the sequence, clear the retry counter, dispatch.
	d.seq = p.txSeq
	d.retry = 0
	p.handleReply(d, reply, now, out)
}

// handleReply advances the state machine and emits card reads. It is lenient
// about the reply code in INIT/CAPDET (any valid reply moves the link forward,
// since v1 does not use PD id/capabilities), but honours a sequence-number NAK
// (re-init the link) per libosdp.
func (p *Panel) handleReply(d *pd, r wire.Reply, now time.Time, out *Output) {
	if r.Code == wire.ReplyNAK {
		if len(r.Data) > 0 && r.Data[0] == wire.NAKSeqNum {
			note(out, Warn, "PD reported sequence-number NAK; re-initialising link", "addr", d.addr)
			p.toState(d, stateInit, out)
			return
		}
		note(out, Debug, "PD NAK", "addr", d.addr, "state", d.state.String())
		return
	}

	switch d.state {
	case stateInit:
		p.toState(d, stateCapDet, out)
	case stateCapDet:
		p.toState(d, stateOnline, out)
	case stateOnline:
		if r.Code == wire.ReplyRAW {
			cr, err := wire.DecodeCardRead(r.Data)
			if err != nil {
				note(out, Warn, "malformed REPLY_RAW; dropping", "addr", d.addr, "error", err)
				return
			}
			out.Cards = append(out.Cards, CardRead{
				Addr:       d.addr,
				Credential: cr.Credential(),
				Format:     cr.Format,
				BitCount:   cr.BitCount,
				At:         now.UTC(),
			})
		}
	}
}

func (p *Panel) onFailure(d *pd, now time.Time, err error, out *Output) {
	d.retry++
	note(out, Debug, "exchange failed", "addr", d.addr, "cmd", p.cmd.String(),
		"state", d.state.String(), "retry", d.retry, "error", err)
	if d.retry > p.Timing.MaxRetries {
		note(out, Warn, "PD unresponsive; going offline", "addr", d.addr, "afterRetries", d.retry-1)
		p.toState(d, stateOffline, out)
		d.offlineUntil = now.Add(p.Timing.Offline)
	}
	// Below the retry ceiling the PD stays in the same state and keeps its seq,
	// so the next attempt resends the same sequence number (libosdp's rollback
	// rule).
}

// toState applies a state transition and the resets it implies. Entering INIT
// or OFFLINE resets the sequence number to -1 so the link restarts at seq 0.
func (p *Panel) toState(d *pd, next state, out *Output) {
	if d.state == next {
		return
	}
	note(out, Info, "PD state change", "addr", d.addr, "from", d.state.String(), "to", next.String())
	d.state = next
	d.retry = 0
	if next == stateInit || next == stateOffline {
		d.seq = -1
	}
}

func note(out *Output, level Level, msg string, args ...any) {
	out.Notes = append(out.Notes, Note{Level: level, Msg: msg, Args: args})
}

func commandFor(s state) wire.Code {
	switch s {
	case stateInit:
		return wire.CmdID
	case stateCapDet:
		return wire.CmdCap
	default:
		return wire.CmdPoll
	}
}

// nextSeq advances the OSDP sequence number: -1 → 0 (the link-restart value,
// sent once after INIT), then 1 → 2 → 3 → 1… (0 is never reused mid-session).
func nextSeq(cur int) int {
	n := cur + 1
	if n > 3 {
		n = 1
	}
	return n
}
