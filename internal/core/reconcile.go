package core

import (
	"slices"
	"time"

	"github.com/stone-age-io/access-control/internal/policy"
	"github.com/stone-age-io/access-control/internal/policykv"
	"github.com/stone-age-io/access-control/internal/statuskv"
)

// The reconcilers keep what this box has armed (readers, locks, aux lines, area
// shadows) in step with policy. Each one here compares the model with what the
// caller says is armed and returns the steps to take. The caller takes them,
// and records a step as armed only once its I/O succeeded, so a failed arm is
// simply tried again on the next reconcile.
//
// With no controller code, a box drives nothing: never match the unassigned
// points, whose controller is also "".

// Why a portal or aux point is re-armed.
const (
	RearmType     = "type changed"
	RearmReader   = "reader address changed"
	RearmHardware = "hardware binding changed"
	RearmWiring   = "wiring changed"
)

// ArmedPortal is what a portal is armed with: the parts of its policy that,
// when they change, re-arm it. Type drives the tap subject; Addr is the OSDP
// reader address (>= 0 for OSDP); the rest is how its physical lines are
// requested. Comparable with ==.
type ArmedPortal struct {
	Type                          string
	Addr                          int
	LockRelay, DpsInput, RexInput int
	Maglock, DpsInvert, RexInvert bool
}

// ArmedFor is what a portal with this policy and binding is armed with.
func ArmedFor(p policy.Portal, b Binding) ArmedPortal {
	return ArmedPortal{
		Type: p.Type, Addr: b.ReaderAddress,
		LockRelay: b.LockRelay, DpsInput: b.DpsInput, RexInput: b.RexInput,
		Maglock: b.Maglock, DpsInvert: b.DpsInvert, RexInvert: b.RexInvert,
	}
}

// PortalStep is one portal that should be armed here. Arm says to arm it,
// after disarming it first when Rearm says why; neither means it is armed as
// policy says.
type PortalStep struct {
	Portal  policy.Portal
	Binding Binding
	Arm     bool
	Rearm   string // RearmType, RearmReader or RearmHardware; "" for a new portal or none
}

// PortalSteps compares the portals bound to controller code with what is
// armed. It returns the armed portals to disarm (reassigned or removed) and a
// step for every portal that should be armed here. A portal with no type yet is
// not resolvable, so it is left until it gains one.
func (m *Model) PortalSteps(code string, armed map[string]ArmedPortal) (disarm []string, steps []PortalStep) {
	desired := make(map[string]bool)
	if code != "" {
		for _, p := range m.PortalsForController(code) {
			if p.Type == "" {
				continue
			}
			desired[p.Code] = true
			b, _ := m.Binding(p.Code)
			step := PortalStep{Portal: p, Binding: b}
			cur, isArmed := armed[p.Code]
			want := ArmedFor(p, b)
			switch {
			case !isArmed:
				step.Arm = true
			case cur.Type != want.Type:
				step.Arm, step.Rearm = true, RearmType
			case cur.Addr != want.Addr:
				step.Arm, step.Rearm = true, RearmReader
			case cur != want:
				step.Arm, step.Rearm = true, RearmHardware
			}
			steps = append(steps, step)
		}
	}
	for c := range armed {
		if !desired[c] {
			disarm = append(disarm, c)
		}
	}
	return disarm, steps
}

// ArmedInput is what an aux input is armed with: its line and contact sense.
type ArmedInput struct {
	Index  int
	Invert bool
}

// AuxSteps compares the aux points bound to controller code with what is
// armed: outputs by relay index, inputs by line and sense. It returns the
// armed codes to disarm and the points that should be armed here, each with
// whether to arm it (and Rearm when it must be disarmed first).
func (m *Model) AuxSteps(code string, armedOut map[string]int, armedIn map[string]ArmedInput) (disarmOut, disarmIn []string, outs []AuxOutputStep, ins []AuxInputStep) {
	wantOut := make(map[string]bool)
	wantIn := make(map[string]bool)
	if code != "" {
		for _, ao := range m.AuxOutputsForController(code) {
			wantOut[ao.Code] = true
			step := AuxOutputStep{Output: ao}
			cur, ok := armedOut[ao.Code]
			switch {
			case !ok:
				step.Arm = true
			case cur != ao.RelayIndex:
				step.Arm, step.Rearm = true, RearmWiring
			}
			outs = append(outs, step)
		}
		for _, ai := range m.AuxInputsForController(code) {
			wantIn[ai.Code] = true
			step := AuxInputStep{Input: ai}
			cur, ok := armedIn[ai.Code]
			switch {
			case !ok:
				step.Arm = true
			case cur != (ArmedInput{Index: ai.InputIndex, Invert: ai.Invert()}):
				step.Arm, step.Rearm = true, RearmWiring
			}
			ins = append(ins, step)
		}
	}
	for c := range armedOut {
		if !wantOut[c] {
			disarmOut = append(disarmOut, c)
		}
	}
	for c := range armedIn {
		if !wantIn[c] {
			disarmIn = append(disarmIn, c)
		}
	}
	return disarmOut, disarmIn, outs, ins
}

// AuxOutputStep is one aux output that should be armed here.
type AuxOutputStep struct {
	Output policykv.AuxOutput
	Arm    bool
	Rearm  string
}

// AuxInputStep is one aux input that should be armed here.
type AuxInputStep struct {
	Input policykv.AuxInput
	Arm   bool
	Rearm string
}

// AreaShadow is the part of an area's arm shadow that means something. Its
// write time is not in it: that is "when this last changed", so a reconcile
// that finds the same state must not rewrite it.
type AreaShadow struct {
	Location, Arm, Source string
	Peers                 []string // every controller with a member point in the area
}

// Equal reports whether two shadows say the same thing.
func (a AreaShadow) Equal(b AreaShadow) bool {
	return a.Location == b.Location && a.Arm == b.Arm && a.Source == b.Source &&
		slices.Equal(a.Peers, b.Peers)
}

// AreaStep is one area this box takes part in: its shadow as it should be, and
// whether to write it (it is new or changed).
type AreaStep struct {
	Code   string
	Shadow AreaShadow
	Write  bool
}

// AreaSteps compares the areas controller code takes part in (those with a
// member aux input or portal on it) with the shadows it last wrote. It returns
// the areas whose shadow to drop and a step for every area taken part in. Only
// a new or changed shadow is written, so the hold-eval tick causes no churn.
// An area's location falls back to fallbackLocation (the controller's). An
// unresolved arm state publishes the safe standing value: the shadow has no
// physical effect, so there is no flap to avoid. Arm-state boundaries raise no
// alarm here; they only change whether a later trip alarms.
func (m *Model) AreaSteps(code, fallbackLocation string, shadowed map[string]AreaShadow, at time.Time) (drop []string, steps []AreaStep) {
	desired := make(map[string]bool)
	if code != "" {
		for _, a := range m.AreasForController(code) {
			desired[a.Code] = true
			loc := a.Location
			if loc == "" {
				loc = fallbackLocation
			}
			armed, source, _ := m.ResolveArmState(a.Code, at)
			arm := statuskv.AreaDisarmed
			if armed {
				arm = statuskv.AreaArmed
			}
			cur := AreaShadow{Location: loc, Arm: arm, Source: source, Peers: m.AreaControllers(a.Code)}
			prev, ok := shadowed[a.Code]
			steps = append(steps, AreaStep{Code: a.Code, Shadow: cur, Write: !ok || !prev.Equal(cur)})
		}
	}
	for c := range shadowed {
		if !desired[c] {
			drop = append(drop, c)
		}
	}
	return drop, steps
}
