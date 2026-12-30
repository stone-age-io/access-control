// Package board is the controller for the ESP32 board: the rules of
// internal/core, and what to do with each of their results.
//
// It does what internal/controller does on Linux (Runtime, the managers and the
// command handler), but for one caller at a time: no goroutines, no locks, no
// timers, no I/O. The firmware calls it when something happens, and it calls the
// Shell for what must be done. It runs as WebAssembly (firmware/esp32/module),
// and natively in this package's tests.
//
// scenario.txt is a script of calls and effects. The tests here play it in
// native Go, spike/wamr/run plays it in the WebAssembly build, and
// firmware/esp32/bench.py plays it on a real board.
package board

import (
	"encoding/json"
	"strconv"
	"time"

	"github.com/stone-age-io/access-control/internal/core"
	"github.com/stone-age-io/access-control/internal/core/osdp"
	"github.com/stone-age-io/access-control/internal/core/osdp/wire"
	"github.com/stone-age-io/access-control/internal/policy"
	"github.com/stone-age-io/access-control/internal/report"
	"github.com/stone-age-io/access-control/internal/statuskv"
	"github.com/stone-age-io/access-control/internal/subjects"
)

// The KinCony F8 and B8 have eight relays and eight inputs, numbered from 1.
const (
	Relays = 8
	Inputs = 8
)

// ReasonNoTime denies every tap until the board knows the time. A schedule or
// a credential's dates cannot be judged without it.
const ReasonNoTime = "deny_no_time"

// ReasonNoPolicy denies every tap until the board holds a whole policy that is
// not too old.
const ReasonNoPolicy = "deny_no_policy"

// maxAge is how old a policy kept in flash may be at a start: the Linux
// controller's default. An older one opens nothing until NATS brings a new one,
// because a card may have been revoked since.
const maxAge = 72 * time.Hour

// reconcileEvery is how often what is armed is compared with policy when
// nothing changed: for schedule boundaries, unused grants, and a relay that
// failed to arm. It is the Linux controller's hold-eval interval.
const reconcileEvery = 10 * time.Second

// Shell is the hardware and the network, as the firmware provides them.
type Shell interface {
	// Arm takes a relay over and locks it; false if it cannot.
	Arm(relay int, maglock bool) bool
	Disarm(relay int)
	Pulse(relay, seconds int) // 0 seconds or less: the shell's default
	Hold(relay int, held bool)

	SendRS485(frame []byte) // only good during the call

	Publish(subject string, data []byte)
	PutStatus(key string, value []byte)
	DeleteStatus(key string) bool // false: not sent, so Resend must
	Log(msg string)
}

// Config is the board's identity.
type Config struct {
	Code     string // this controller's code; empty drives nothing
	Location string
	App      string // the subjects' app token; empty is the default
}

// input is one armed input line.
type input struct {
	line   int // from 1
	kind   int
	code   string // of the portal or aux input
	invert bool
}

const (
	kindDPS = iota
	kindREX
	kindAux
)

// Board is the controller's state. Call Now before any other method, whenever
// time has passed.
type Board struct {
	cfg   Config
	m     *core.Model
	sh    Shell
	subj  subjects.Subjects
	p     *core.Portals
	aux   *core.Aux
	unix  time.Time     // zero until the time is known
	since time.Duration // since the board started

	synced  bool      // there is a whole policy to decide by
	kept    time.Time // it is from flash, last known to be current then; zero: from NATS
	settled bool      // the relays that nothing claims have been let go
	dirty   bool      // policy changed since the last reconcile
	next    time.Duration

	portals map[string]core.ArmedPortal
	outputs map[string]int // aux output -> relay
	auxIns  map[string]core.ArmedInput
	areas   map[string]core.AreaShadow

	bus     *osdp.Panel              // the card readers on RS485
	readers map[int]string           // reader address -> portal
	owner   [Relays + 1]string       // what a relay is armed for, "" for nothing
	inputs  []input                  // the armed lines
	bits    uint8                    // inputs as last reported, bit 0 for number 1
	held    map[string]bool          // portal -> its strike is held open
	dotl    map[string]time.Duration // portal -> when its held-open alarm is due
	status  map[string][]byte        // every status key as it should be; nil: still to be deleted
	failing map[string]bool          // what failed to arm, so it is logged once
	alarms  []report.AlarmRecord     // the last few, newest first
}

// New returns a board that drives nothing yet. kept is when the whole policy that
// m holds from before a restart was last known to be current; zero if it holds
// none.
func New(cfg Config, m *core.Model, kept time.Time, sh Shell) *Board {
	return &Board{
		cfg: cfg, m: m, sh: sh, synced: !kept.IsZero(), kept: kept, dirty: true,
		subj:    subjects.New(cfg.App),
		p:       core.NewPortals(),
		aux:     core.NewAux(),
		bus:     osdp.NewPanel(),
		readers: make(map[int]string),
		portals: make(map[string]core.ArmedPortal),
		outputs: make(map[string]int),
		auxIns:  make(map[string]core.ArmedInput),
		areas:   make(map[string]core.AreaShadow),
		held:    make(map[string]bool),
		dotl:    make(map[string]time.Duration),
		status:  make(map[string][]byte),
		failing: make(map[string]bool),
	}
}

// Now sets the time: the zero time while it is not known, and how long the board
// has been up, which is always known.
func (b *Board) Now(unix time.Time, since time.Duration) {
	learned := b.unix.IsZero() && !unix.IsZero()
	b.unix, b.since = unix, since
	if !learned {
		return
	}
	if !b.kept.IsZero() && unix.Sub(b.kept) > maxAge {
		b.synced = false
		b.sh.Log("the policy in flash is too old to use: " + b.kept.Format(time.RFC3339))
	}
	// Status was not published without a time. Publish it all now.
	b.dirty = true
	for _, in := range b.aux.Inputs() {
		b.putInput(in.Code, in.Location, in.On)
	}
	for _, out := range b.aux.Outputs() {
		b.putOutput(out.Code, out.Location, out.On)
	}
}

func (b *Board) timeKnown() bool { return !b.unix.IsZero() }

// Ready is whether taps and commands can be decided: there is a whole policy,
// and the time to judge it by. Until then nothing is unlocked but an exit.
func (b *Board) Ready() bool { return b.synced && b.timeKnown() }

// at is the time for the door windows, which must work without a clock: an exit
// must not read as forced. Without one it counts from 1970, so nothing that asks
// about a schedule may use it then. A window open at the moment the time becomes
// known is cut short.
func (b *Board) at() time.Time {
	if b.timeKnown() {
		return b.unix
	}
	return time.Unix(0, 0).UTC().Add(b.since)
}

// ts is the time for an event, or "" if it is not known.
func (b *Board) ts() string {
	if !b.timeKnown() {
		return ""
	}
	return b.unix.UTC().Format(time.RFC3339)
}

// Changed says that a policy record changed. The next Tick acts on it.
func (b *Board) Changed() { b.dirty = true }

// Synced says that the policy is whole and current, from NATS.
func (b *Board) Synced() {
	b.dirty = b.dirty || !b.synced
	b.synced, b.kept = true, time.Time{}
}

// Tick is to be called about once a second, and when the caller is otherwise
// idle: it raises held-open alarms, and keeps what is armed in step with
// policy and the time.
func (b *Board) Tick() {
	for portal, due := range b.dotl {
		if b.since < due {
			continue
		}
		delete(b.dotl, portal)
		if res := b.p.HeldTimer(portal); res.Alarm != "" {
			b.alarm(portal, res.Alarm)
			b.putPortal(portal)
		}
	}
	if b.dirty || b.since >= b.next {
		b.dirty = false
		b.next = b.since + reconcileEvery
		b.reconcile()
	}
}

// reconcile arms and disarms to match policy, then brings every hold and
// status up to date.
func (b *Board) reconcile() {
	disarm, steps := b.m.PortalSteps(b.cfg.Code, b.portals)
	disarmOut, disarmIn, outs, ins := b.m.AuxSteps(b.cfg.Code, b.outputs, b.auxIns)

	// Disarm everything first: a relay may be moving from one point to another.
	for _, code := range disarm {
		b.disarmPortal(code)
	}
	for _, s := range steps {
		if s.Rearm != "" {
			b.disarmPortal(s.Portal.Code)
		}
	}
	for _, code := range disarmOut {
		b.disarmOutput(code)
	}
	for _, s := range outs {
		if s.Rearm != "" {
			b.disarmOutput(s.Output.Code)
		}
	}
	for _, code := range disarmIn {
		b.disarmInput(code)
	}
	for _, s := range ins {
		if s.Rearm != "" {
			b.disarmInput(s.Input.Code)
		}
	}

	for _, s := range steps {
		if s.Arm {
			b.armPortal(s)
		}
	}
	for _, s := range outs {
		if s.Arm {
			b.armOutput(s)
		}
	}
	for _, s := range ins {
		if s.Arm {
			b.armInput(s)
		}
	}
	b.settle()

	for code, armed := range b.portals {
		b.armReader(code)
		b.applyHold(code)
		if b.p.NoEntry(code, b.at(), armed.DpsInput != 0) {
			b.alarm(code, core.AlarmNoEntry)
		}
	}
	b.reconcileAreas()
}

// settle turns off, once, every relay that policy gives to nothing. The
// firmware leaves a relay as it was over a restart, so a maglock stays locked
// until it is armed again. A board that has never had a whole policy leaves
// them alone: it cannot tell what they are for.
func (b *Board) settle() {
	if b.settled || !b.synced {
		return
	}
	b.settled = true
	for n := 1; n <= Relays; n++ {
		if b.owner[n] == "" {
			b.sh.Disarm(n)
		}
	}
}

// --- arming ---

// claim arms a relay for name, or logs, once, why it cannot.
func (b *Board) claim(relay int, name string, maglock bool) bool {
	problem := ""
	switch {
	case relay < 1 || relay > Relays:
		problem = "there is no relay " + strconv.Itoa(relay)
	case b.owner[relay] != "":
		problem = "relay " + strconv.Itoa(relay) + " is already used by " + b.owner[relay]
	case !b.sh.Arm(relay, maglock):
		problem = "relay " + strconv.Itoa(relay) + " failed"
	default:
		b.owner[relay] = name
		delete(b.failing, name)
		return true
	}
	b.fail(name, problem)
	return false
}

func (b *Board) release(relay int) {
	b.owner[relay] = ""
	b.sh.Disarm(relay)
}

func (b *Board) fail(name, problem string) {
	if !b.failing[name] {
		b.failing[name] = true
		b.sh.Log("cannot arm " + name + ": " + problem)
	}
}

func (b *Board) armPortal(s core.PortalStep) {
	code, name := s.Portal.Code, "portal "+s.Portal.Code
	bind := s.Binding
	if bind.DpsInput < 0 || bind.DpsInput > Inputs || bind.RexInput < 0 || bind.RexInput > Inputs {
		b.fail(name, "it has an input this board does not")
		return
	}
	if !b.claim(bind.LockRelay, name, bind.Maglock) {
		return
	}
	if bind.DpsInput > 0 {
		b.inputs = append(b.inputs, input{bind.DpsInput, kindDPS, code, bind.DpsInvert})
	}
	if bind.RexInput > 0 {
		b.inputs = append(b.inputs, input{bind.RexInput, kindREX, code, bind.RexInvert})
	}
	b.portals[code] = core.ArmedFor(s.Portal, bind)
	b.armReader(code)
}

// armReader polls the reader of an armed portal, if it has one. A portal whose
// reader cannot be armed keeps its lock, for commands and taps over NATS.
func (b *Board) armReader(portal string) {
	addr, name := b.portals[portal].Addr, "the reader of "+portal
	owner, taken := b.readers[addr]
	switch {
	case addr < 0 || owner == portal: // it has none, or it is armed
	case addr > int(wire.MaxAddr):
		b.fail(name, "there is no address "+strconv.Itoa(addr))
	case taken:
		b.fail(name, "address "+strconv.Itoa(addr)+" is already used by "+owner)
	default:
		b.readers[addr] = portal
		b.bus.Arm(byte(addr))
		delete(b.failing, name)
	}
}

// disarmPortal lets a portal go. A posture override stays (see Portals.Forget).
func (b *Board) disarmPortal(code string) {
	b.release(b.portals[code].LockRelay)
	if addr := b.portals[code].Addr; b.readers[addr] == code {
		delete(b.readers, addr)
		b.bus.Disarm(byte(addr))
	}
	b.dropInputs(code, kindDPS)
	b.dropInputs(code, kindREX)
	b.p.Forget(code)
	delete(b.portals, code)
	delete(b.held, code)
	delete(b.dotl, code)
	b.deleteStatus(statuskv.PrefixPortal + code)
}

func (b *Board) armOutput(s core.AuxOutputStep) {
	o := s.Output
	if !b.claim(o.RelayIndex, "output "+o.Code, false) {
		return
	}
	b.aux.ArmOutput(o.Code, o.Location, o.PulseSeconds)
	b.outputs[o.Code] = o.RelayIndex
	b.putOutput(o.Code, o.Location, false)
}

func (b *Board) disarmOutput(code string) {
	b.release(b.outputs[code])
	b.aux.DisarmOutput(code)
	delete(b.outputs, code)
	b.deleteStatus(statuskv.PrefixAuxOut + code)
}

func (b *Board) armInput(s core.AuxInputStep) {
	in := s.Input
	if in.InputIndex < 1 || in.InputIndex > Inputs {
		b.fail("input "+in.Code, "there is no input "+strconv.Itoa(in.InputIndex))
		return
	}
	delete(b.failing, "input "+in.Code)
	b.aux.ArmInput(in.Code, in.Location)
	b.inputs = append(b.inputs, input{in.InputIndex, kindAux, in.Code, in.Invert()})
	b.auxIns[in.Code] = core.ArmedInput{Index: in.InputIndex, Invert: in.Invert()}
	b.putInput(in.Code, in.Location, false)
}

func (b *Board) disarmInput(code string) {
	b.dropInputs(code, kindAux)
	b.aux.DisarmInput(code)
	delete(b.auxIns, code)
	b.deleteStatus(statuskv.PrefixAuxIn + code)
}

func (b *Board) dropInputs(code string, kind int) {
	kept := b.inputs[:0]
	for _, in := range b.inputs {
		if in.code != code || in.kind != kind {
			kept = append(kept, in)
		}
	}
	b.inputs = kept
}

// applyHold holds a strike open while its portal's posture is unlocked, and
// publishes the portal's status. Until the board is ready, nothing is held open.
func (b *Board) applyHold(portal string) {
	held, ok := false, true
	if b.Ready() {
		held, ok = b.p.Hold(b.m, portal, b.unix)
	}
	if ok && held != b.held[portal] {
		b.held[portal] = held
		b.sh.Hold(b.portals[portal].LockRelay, held)
	}
	b.putPortal(portal)
}

// --- inputs ---

// SetInputs reports the eight inputs: a bit each, set when the contact is made.
// Call it at the start and on every change. As on Linux, an input's state when it
// is armed is where it starts, and raises nothing.
func (b *Board) SetInputs(bits uint8) {
	changed := b.bits ^ bits
	b.bits = bits
	for _, in := range b.inputs {
		if changed&(1<<(in.line-1)) == 0 {
			continue
		}
		active := (bits&(1<<(in.line-1)) != 0) != in.invert
		switch in.kind {
		case kindDPS: // active: the contact is closed, so the door is shut
			b.door(in.code, active)
		case kindREX:
			if active {
				b.exit(in.code)
			}
		case kindAux:
			b.auxInput(in.code, active)
		}
	}
}

func (b *Board) door(portal string, closed bool) {
	bind, _ := b.m.Binding(portal) // none: no held-open watch
	res := b.p.DPS(portal, closed, b.at(), time.Duration(bind.HeldOpenSeconds)*time.Second)
	if res.StopTimer {
		delete(b.dotl, portal)
	}
	if res.Timer > 0 {
		b.dotl[portal] = b.since + res.Timer
	}
	if res.Alarm != "" {
		b.alarm(portal, res.Alarm)
	}
	if res.Alarm == core.AlarmForced && b.timeKnown() {
		if area := b.m.ForcedIntrusion(portal, b.unix); area != "" {
			b.intrusion(area, portal)
		}
	}
	b.putPortal(portal)
}

// exit is a request-to-exit press. It needs no time: a way out must not wait
// for the network.
func (b *Board) exit(portal string) {
	if unlock, pulse := b.p.REX(b.m, portal, b.at()); unlock {
		b.sh.Pulse(b.portals[portal].LockRelay, pulse)
	}
}

func (b *Board) auxInput(code string, active bool) {
	res := b.aux.Input(b.m, code, active, b.at())
	if !res.Changed {
		return
	}
	b.putInput(code, res.Location, active)
	if res.Fire {
		// Published, not applied here: this board hears it back, like every other
		// controller at the location.
		b.publish(b.subj.Fire(b.orHome(res.Location)), fireEvent{active, b.ts()})
	}
	if res.Area == "" {
		return
	}
	// Whether an area is armed can depend on a schedule, so without a time only
	// a tamper point, which does not ask, may alarm.
	if _, ptype, _ := b.m.AuxInputMeta(code); b.timeKnown() || ptype == core.PointTamper24h {
		b.intrusion(res.Area, code)
	}
}

// --- card readers ---

// Bus runs the card readers. data is what came in on RS485 since the last call,
// if anything. Call it again when more comes in, or after the wait it returns.
// A wait of 0 means that a card was read.
func (b *Board) Bus(data []byte) time.Duration {
	now := time.Unix(0, 0).Add(b.since) // the wall clock can jump
	out := b.bus.Step(now, data)
	if out.Send != nil {
		b.sh.SendRS485(out.Send)
	}
	for _, n := range out.Notes {
		if n.Level != osdp.Debug {
			b.sh.Log("reader: " + n.Msg + noteArgs(n.Args))
		}
	}
	for _, c := range out.Cards {
		if portal, ok := b.readers[int(c.Addr)]; ok {
			b.Tap(portal, c.Credential, subjects.SourceOSDP)
		}
	}
	switch {
	case len(out.Cards) > 0:
		return 0
	case out.Wake.IsZero(): // no reader is armed
		return time.Second
	}
	return max(out.Wake.Sub(now), time.Millisecond)
}

// ReadersOnline returns how many card readers policy gives this board, and how
// many of them answer.
func (b *Board) ReadersOnline() (online, armed int) { return b.bus.Online() }

func noteArgs(args []any) string {
	s := ""
	for i, a := range args {
		if i%2 == 0 {
			s += " "
		} else {
			s += "="
		}
		switch v := a.(type) {
		case string:
			s += v
		case int:
			s += strconv.Itoa(v)
		case byte:
			s += strconv.Itoa(int(v))
		case error:
			s += v.Error()
		}
	}
	return s
}

// --- taps and commands ---

// Tap decides a credential presented at a portal, and unlocks it on an allow.
// source is a subjects.Source value. The credential is never logged or sent.
func (b *Board) Tap(portal, credential, source string) {
	if _, ok := b.portals[portal]; !ok {
		return
	}
	var d policy.Decision
	switch {
	case !b.timeKnown():
		d.Reason = ReasonNoTime
	case !b.synced:
		d.Reason = ReasonNoPolicy
	default:
		d = b.p.Tap(b.m, portal, credential, b.unix)
	}
	if d.Allow {
		b.sh.Pulse(b.portals[portal].LockRelay, d.Pulse)
	}
	b.tapEvent(portal, "", d.UserCode, source, d)
}

// Subscriptions are the subjects whose messages go to Message.
func (b *Board) Subscriptions() []string {
	loc := b.cfg.Location
	return []string{
		b.subj.TapWildcard(loc), b.subj.PostureWildcard(loc), b.subj.GrantWildcard(loc),
		b.subj.OutputWildcard(loc), b.subj.Fire(loc),
	}
}

// Message handles a message from NATS: a tap, a command or the fire signal.
// Anything not for a point this board drives is ignored.
func (b *Board) Message(subject string, data []byte) {
	if loc, ptype, portal, ok := b.subj.ParseTap(subject); ok {
		if armed, ok := b.portals[portal]; ok && armed.Type == ptype && b.locationOf(portal) == loc {
			b.Tap(portal, credentialIn(data), subjects.SourceNATS)
		}
		return
	}
	if loc, _, _, kind, ok := b.subj.ParseEvent(subject); ok {
		var sig fireEvent
		if kind == "fire" && loc == b.cfg.Location && b.parse(subject, data, &sig) {
			b.aux.SetFire(loc, sig.Active)
		}
		return
	}
	loc, _, code, action, ok := b.subj.ParseCommand(subject)
	if !ok || loc != b.cfg.Location {
		return
	}
	var cmd command
	switch action {
	case "posture":
		if b.accept(code, action) && b.parse(subject, data, &cmd) {
			b.setPosture(code, cmd)
		}
	case "grant":
		if b.accept(code, action) && b.parse(subject, data, &cmd) {
			b.grant(code, cmd)
		}
	case "output":
		if _, ok := b.outputs[code]; ok && b.parse(subject, data, &cmd) {
			b.output(code, cmd)
		}
	}
}

// command is the body of every command; each uses some of it.
type command struct {
	Posture  string `json:"posture"`
	Action   string `json:"action"`
	Seconds  int    `json:"seconds"`
	Actor    string `json:"actor"`     // an operator, by record id
	UserCode string `json:"user_code"` // a cardholder, from their badge page
	Reason   string `json:"reason"`
	Source   string `json:"source"`
}

// accept is the gate for a command that drives a portal (core.CommandRefusal).
// Not knowing the time counts as having no policy: a scheduled lockdown cannot
// be seen without it.
func (b *Board) accept(portal, action string) bool {
	_, drives := b.portals[portal]
	state := ""
	if !b.Ready() {
		state = core.PolicyLoading
	}
	refusal := core.CommandRefusal(drives, state)
	if refusal == core.RefuseNoPolicy {
		b.sh.Log("refused " + action + " for " + portal + ": no whole policy, or the time is not known")
	}
	return refusal == ""
}

func (b *Board) setPosture(portal string, cmd command) {
	posture := cmd.Posture
	switch {
	case posture == "clear":
		b.p.ClearOverride(portal)
		posture, _, _ = b.p.Posture(b.m, portal, b.unix)
	case policy.IsSettablePosture(posture):
		b.p.SetOverride(portal, posture)
	default:
		b.sh.Log("posture command for " + portal + " with an unknown posture")
		return
	}
	b.applyHold(portal)
	if loc, ptype, ok := b.address(portal); ok {
		b.publish(b.subj.EventState(loc, ptype, portal),
			core.StateEvent{Posture: posture, Actor: cmd.Actor, Reason: cmd.Reason, TS: b.ts()})
	}
}

func (b *Board) grant(portal string, cmd command) {
	source := cmd.Source
	if source == "" {
		source = subjects.SourceCommand
	}
	d, _, _, pulse := b.p.CommandGrant(b.m, portal, cmd.Seconds, b.unix)
	if d.Allow {
		b.sh.Pulse(b.portals[portal].LockRelay, pulse)
		b.p.Granted(portal, b.unix)
	}
	b.tapEvent(portal, cmd.Actor, cmd.UserCode, source, d)
}

func (b *Board) output(code string, cmd command) {
	op, _, known := b.aux.OutputCommand(code, cmd.Action, cmd.Seconds)
	switch {
	case !known:
		b.sh.Log("output command for " + code + " with an unknown action")
	case op.Hold:
		b.sh.Hold(b.outputs[code], op.On)
		loc, _ := b.aux.Energized(code, op.On)
		b.putOutput(code, loc, op.On)
	case op.Pulse:
		b.sh.Pulse(b.outputs[code], op.Seconds)
	}
}

// --- events ---

type fireEvent struct {
	Active bool   `json:"active"`
	TS     string `json:"ts"`
}

type alarmEvent struct {
	Point string `json:"point_code,omitempty"`
	TS    string `json:"ts"`
	Type  string `json:"type"`
}

func (b *Board) tapEvent(portal, actor, userCode, source string, d policy.Decision) {
	if loc, ptype, ok := b.address(portal); ok {
		b.publish(b.subj.EventTap(loc, ptype, portal),
			core.TapEvent{UserCode: userCode, Actor: actor, Allow: d.Allow, Reason: d.Reason, TS: b.ts(), Source: source})
	}
}

// alarm publishes a door alarm, unless a fire at its location suppresses it.
func (b *Board) alarm(portal, alarm string) {
	loc, ptype, ok := b.address(portal)
	if !ok || b.aux.Suppressed(b.m, loc, alarm) {
		return
	}
	b.remember(portal, alarm)
	b.publish(b.subj.EventAlarm(loc, ptype, portal), alarmEvent{Type: alarm, TS: b.ts()})
}

// intrusion publishes an area's intrusion alarm. point is what tripped it.
func (b *Board) intrusion(area, point string) {
	loc := b.m.AreaLocation(area, b.cfg.Location)
	if b.aux.Suppressed(b.m, loc, core.AlarmIntrusion) {
		return
	}
	b.remember(area, core.AlarmIntrusion)
	b.publish(b.subj.EventAlarm(loc, subjects.AreaType, area),
		alarmEvent{Type: core.AlarmIntrusion, Point: point, TS: b.ts()})
}

func (b *Board) publish(subject string, body any) {
	data, err := json.Marshal(body)
	if err != nil { // these are plain structs, so never
		b.sh.Log("event not sent: " + err.Error())
		return
	}
	b.sh.Publish(subject, data)
}

// address is a portal's location and type, for its subjects. ok is false when
// it has no type to address it by.
func (b *Board) address(portal string) (location, ptype string, ok bool) {
	p, _ := b.m.Portal(portal)
	return b.orHome(p.Location), p.Type, p.Type != ""
}

func (b *Board) locationOf(portal string) string {
	loc, _, _ := b.address(portal)
	return loc
}

func (b *Board) orHome(location string) string {
	if location == "" {
		return b.cfg.Location
	}
	return location
}

func (b *Board) parse(subject string, data []byte, into any) bool {
	if err := json.Unmarshal(data, into); err != nil {
		b.sh.Log("bad message on " + subject)
		return false
	}
	return true
}

// credentialIn is the credential in a tap message: {"cred":"..."}, or the
// whole message.
func credentialIn(data []byte) string {
	var body struct {
		Cred string `json:"cred"`
	}
	if err := json.Unmarshal(data, &body); err == nil && body.Cred != "" {
		return body.Cred
	}
	return string(data)
}
