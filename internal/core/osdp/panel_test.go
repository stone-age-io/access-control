package osdp

import (
	"bytes"
	"testing"
	"time"

	"github.com/stone-age-io/access-control/internal/core/osdp/wire"
)

var t0 = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

// reader answers a command frame as a PD would: CMD_ID and CMD_CAP with their
// replies, a poll with ACK, or with REPLY_RAW once a card is staged. A muted
// reader answers nothing.
type reader struct {
	addr  byte
	card  []byte
	muted bool
	seqs  []byte
	codes []wire.Code
}

func (r *reader) answer(t *testing.T, frame []byte) []byte {
	t.Helper()
	c, _, err := wire.ParseReply(frame)
	if err != nil || c.IsReply {
		t.Fatalf("the panel sent a frame that is not a command: % x (%v)", frame, err)
	}
	if c.Address != r.addr {
		return nil
	}
	r.seqs = append(r.seqs, c.Seq)
	r.codes = append(r.codes, c.Code)
	if r.muted {
		return nil
	}
	switch c.Code {
	case wire.CmdID:
		return wire.BuildReply(r.addr, c.Seq, wire.ReplyPDID, make([]byte, 12))
	case wire.CmdCap:
		return wire.BuildReply(r.addr, c.Seq, wire.ReplyPDCAP, nil)
	case wire.CmdPoll:
		if r.card != nil {
			card := r.card
			r.card = nil
			return wire.BuildReply(r.addr, c.Seq, wire.ReplyRAW, card)
		}
	}
	return wire.BuildReply(r.addr, c.Seq, wire.ReplyACK, nil)
}

// bus runs the panel against readers, as a caller would: each frame the panel
// sends is answered at once, and with nothing to send, time jumps to its Wake.
type bus struct {
	t       *testing.T
	p       *Panel
	readers []*reader
	now     time.Time
	cards   []CardRead
	notes   []Note
	pending []byte
}

func newBus(t *testing.T, readers ...*reader) *bus {
	b := &bus{t: t, p: NewPanel(), readers: readers, now: t0}
	for _, r := range readers {
		b.p.Arm(r.addr)
	}
	return b
}

// step runs one Step, and answers any frame it sends.
func (b *bus) step() Output {
	out := b.p.Step(b.now, b.pending)
	b.pending = nil
	b.cards = append(b.cards, out.Cards...)
	b.notes = append(b.notes, out.Notes...)
	if out.Send != nil {
		for _, r := range b.readers {
			b.pending = append(b.pending, r.answer(b.t, out.Send)...)
		}
		if b.pending == nil {
			b.now = out.Wake // nobody answered: wait out the reply timeout
		}
	} else if !out.Wake.IsZero() {
		b.now = out.Wake
	}
	return out
}

func (b *bus) run(steps int) {
	for range steps {
		b.step()
	}
}

func (b *bus) noted(msg string) bool {
	for _, n := range b.notes {
		if n.Msg == msg {
			return true
		}
	}
	return false
}

func TestSequenceProgression(t *testing.T) {
	r := &reader{addr: 9}
	newBus(t, r).run(12)
	want := []byte{0, 1, 2, 3, 1} // INIT(0) → CAPDET(1) → polls 2, 3, then wraps to 1
	if len(r.seqs) < 5 || !bytes.Equal(r.seqs[:5], want) {
		t.Errorf("sequence = %v, want it to start %v", r.seqs, want)
	}
	if r.codes[0] != wire.CmdID || r.codes[1] != wire.CmdCap || r.codes[2] != wire.CmdPoll {
		t.Errorf("commands = %v, want ID, CAP, then polls", r.codes)
	}
}

// online brings a panel's one PD to ONLINE and returns the first poll, sent at.
func online(t *testing.T, p *Panel, addr byte, at time.Time) []byte {
	t.Helper()
	out := p.Step(at, nil) // CMD_ID
	out = p.Step(at, wire.BuildReply(addr, 0, wire.ReplyPDID, make([]byte, 12)))
	out = p.Step(at, wire.BuildReply(addr, 1, wire.ReplyPDCAP, nil))
	c, _, _ := wire.ParseReply(out.Send)
	if c.Code != wire.CmdPoll {
		t.Fatalf("not polling after ID and CAP: %+v", out)
	}
	return out.Send
}

func TestPollSpacing(t *testing.T) {
	p := NewPanel()
	p.Arm(1)
	online(t, p, 1, t0)
	// The ACK arrives 10 ms later; the next poll is due 50 ms after the last was sent.
	out := p.Step(t0.Add(10*time.Millisecond), wire.BuildReply(1, 2, wire.ReplyACK, nil))
	if out.Send != nil || !out.Wake.Equal(t0.Add(DefaultTiming.Poll)) {
		t.Errorf("after the ACK: send %v, wake %v; want nothing until %v", out.Send, out.Wake, t0.Add(DefaultTiming.Poll))
	}
	if out := p.Step(t0.Add(DefaultTiming.Poll), nil); out.Send == nil {
		t.Error("no poll once it was due")
	}
}

func TestCardRead(t *testing.T) {
	r := &reader{addr: 5}
	b := newBus(t, r)
	b.run(6)
	// Reader 0, Wiegand, 26 bits, 4 packed bytes.
	r.card = []byte{0x00, wire.CardFmtRawWiegand, 26, 0x00, 0xDE, 0xAD, 0xBE, 0x01}
	b.run(6)
	if len(b.cards) != 1 {
		t.Fatalf("cards = %+v, want one", b.cards)
	}
	c := b.cards[0]
	if c.Addr != 5 || c.Credential != "deadbe01" || c.BitCount != 26 || c.At.IsZero() {
		t.Errorf("card = %+v, want addr 5, deadbe01, 26 bits, a time", c)
	}
}

func TestOfflineAndRecovery(t *testing.T) {
	r := &reader{addr: 3}
	b := newBus(t, r)
	b.run(6)
	r.muted = true
	ids := len(r.codes)
	var failedAt time.Time
	for i := 0; i < 100 && !b.noted("PD unresponsive; going offline"); i++ {
		failedAt = b.now
		b.step()
	}
	// Offline, nothing is sent until the cool-down is over: the harness jumped
	// straight to then.
	if want := failedAt.Add(DefaultTiming.Offline); !b.now.Equal(want) {
		t.Errorf("offline until %v, want %v", b.now, want)
	}
	// MaxRetries failures are retried; the one after takes the PD offline.
	failures := 0
	for _, n := range b.notes {
		if n.Msg == "exchange failed" {
			failures++
		}
	}
	if !b.noted("PD unresponsive; going offline") || failures != DefaultTiming.MaxRetries+1 {
		t.Fatalf("went offline after %d failures, want %d; notes: %+v", failures, DefaultTiming.MaxRetries+1, b.notes)
	}
	// Once the cool-down is over it re-INITs, even while still muted.
	b.step()
	if got := r.codes[len(r.codes)-1]; got != wire.CmdID || len(r.codes) == ids {
		t.Errorf("after the cool-down the panel sent %v, want CMD_ID", got)
	}
	r.muted = false
	b.run(8)
	if r.codes[len(r.codes)-1] != wire.CmdPoll {
		t.Errorf("revived reader: last command %v, want polls again", r.codes[len(r.codes)-1])
	}
}

func TestRetryResendsTheSameSequence(t *testing.T) {
	r := &reader{addr: 2}
	b := newBus(t, r)
	b.run(4) // ID 0, CAP 1, poll 2, poll 3
	r.muted = true
	b.run(3)
	n := len(r.seqs)
	if r.seqs[n-1] != r.seqs[n-2] || r.seqs[n-2] != r.seqs[n-3] {
		t.Errorf("retries sent seqs %v, want the same one again", r.seqs[n-3:])
	}
}

func TestSequenceNAKReinitialises(t *testing.T) {
	p := NewPanel()
	p.Arm(4)
	poll, _, _ := wire.ParseReply(online(t, p, 4, t0))
	nak := wire.BuildReply(4, poll.Seq, wire.ReplyNAK, []byte{wire.NAKSeqNum})
	out := p.Step(t0.Add(time.Millisecond), nak)
	next, _, _ := wire.ParseReply(out.Send)
	if next.Code != wire.CmdID || next.Seq != 0 {
		t.Errorf("after a sequence NAK the panel sent %v seq %d, want CMD_ID seq 0", next.Code, next.Seq)
	}
}

func TestSkipsEchoAndForeignTraffic(t *testing.T) {
	p := NewPanel()
	p.Arm(4)
	out := p.Step(t0, nil)
	c, _, _ := wire.ParseReply(out.Send)
	// Our own command echoed back, another PD's reply, line noise, then ours
	// split across two reads.
	ours := wire.BuildReply(4, c.Seq, wire.ReplyPDID, make([]byte, 12))
	junk := append(append(append([]byte{}, out.Send...), wire.BuildReply(7, c.Seq, wire.ReplyACK, nil)...), 0x00, 0x13)
	if out := p.Step(t0.Add(time.Millisecond), append(junk, ours[:4]...)); out.Send != nil || !p.Waiting() {
		t.Fatalf("echo and foreign traffic ended the exchange: %+v", out)
	}
	out = p.Step(t0.Add(2*time.Millisecond), ours[4:])
	if next, _, _ := wire.ParseReply(out.Send); next.Code != wire.CmdCap {
		t.Errorf("after its reply the panel sent %+v, want CMD_CAP", next)
	}
}

func TestFailCountsAsAFailedExchange(t *testing.T) {
	p := NewPanel()
	p.Timing.MaxRetries = 0
	p.Arm(4)
	p.Step(t0, nil)
	out := p.Fail(t0, bytes.ErrTooLarge)
	if out.Send != nil || p.Waiting() || len(out.Notes) == 0 || out.Notes[len(out.Notes)-1].Msg != "PD state change" {
		t.Errorf("a failed send: %+v, want the PD offline and nothing sent", out)
	}
}

func TestRoundRobinAndDisarm(t *testing.T) {
	a, c := &reader{addr: 1}, &reader{addr: 2}
	b := newBus(t, a, c)
	b.run(10)
	if len(a.codes) == 0 || len(c.codes) == 0 || len(a.codes)-len(c.codes) > 1 || len(c.codes)-len(a.codes) > 1 {
		t.Errorf("served %d and %d commands, want both, taking turns", len(a.codes), len(c.codes))
	}
	b.p.Disarm(1)
	before := len(a.codes)
	b.run(6)
	if len(a.codes) != before {
		t.Errorf("a disarmed PD was sent %d more commands", len(a.codes)-before)
	}
	if !b.p.Disarm(2) || b.p.Disarm(2) {
		t.Error("Disarm should report true once, then false")
	}
	if out := b.p.Step(b.now.Add(time.Hour), nil); out.Send != nil || !out.Wake.IsZero() {
		t.Errorf("with no PD armed: %+v, want nothing to do and no wake", out)
	}
}

func TestBytesWithNothingInFlightAreDropped(t *testing.T) {
	p := NewPanel()
	out := p.Step(t0, wire.BuildReply(4, 0, wire.ReplyACK, nil))
	if out.Send != nil || p.Waiting() {
		t.Errorf("stray bytes with nothing armed: %+v", out)
	}
}

// A reader with nothing to say is polled about twenty times a second, all day.
// That must leave no garbage: on the ESP32 board a collection stops every door
// for a second.
func TestIdlePollLeavesNoGarbage(t *testing.T) {
	t0 := time.Unix(0, 0)
	p := NewPanel()
	p.Arm(1)
	online(t, p, 1, t0)
	ack := [4][]byte{}
	for seq := range ack {
		ack[seq] = wire.BuildReply(1, byte(seq), wire.ReplyACK, nil)
	}
	at := t0.Add(time.Second)
	if n := testing.AllocsPerRun(100, func() {
		out := p.Step(at, nil)
		if len(out.Send) > 0 {
			p.Step(at, ack[p.txSeq])
		}
		at = at.Add(100 * time.Millisecond)
	}); n != 0 {
		t.Errorf("a poll allocates %v times", n)
	}
	if on, armed := p.Online(); on != 1 || armed != 1 {
		t.Errorf("%d of %d online", on, armed)
	}
}
