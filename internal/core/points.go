package core

import (
	"slices"
	"strings"
	"time"
)

// Aux point types (aux_input.point_type) the rules act on. Any other value,
// "monitor" or empty, is observe-only.
const (
	PointFire      = "fire"       // a fire-alarm-panel contact: announces the location's fire state
	PointIntrusion = "intrusion"  // alarms while its area is armed
	PointTamper24h = "tamper_24h" // alarms whatever the arm state
)

// Aux output actions (cmd.output).
const (
	OutputOn    = "on"
	OutputOff   = "off"
	OutputPulse = "pulse"
)

// Aux is the runtime state of this box's aux points, and of fire per location:
// what each driven input last read, what each driven output is set to, and which
// locations have their fire input active. Like Model, it is not safe for
// concurrent use; the caller guards it.
type Aux struct {
	inputs  map[string]*auxInput  // aux input code -> driven line
	outputs map[string]*auxOutput // aux output code -> driven relay
	fire    map[string]bool       // location -> fire input active
}

type auxInput struct {
	location string
	active   bool
}

type auxOutput struct {
	location     string
	pulseSeconds int
	energized    bool // standing held state (on/off; a pulse is momentary, not tracked)
}

// Point is one aux point's live state, for status and diagnostics. On is an
// input's active or an output's energized.
type Point struct {
	Code, Location string
	On             bool
}

// NewAux returns empty aux state: nothing driven, no fire.
func NewAux() *Aux {
	return &Aux{
		inputs:  make(map[string]*auxInput),
		outputs: make(map[string]*auxOutput),
		fire:    make(map[string]bool),
	}
}

// ArmInput starts driving an aux input, inactive.
func (a *Aux) ArmInput(code, location string) {
	a.inputs[code] = &auxInput{location: location}
}

// DisarmInput stops driving an aux input.
func (a *Aux) DisarmInput(code string) { delete(a.inputs, code) }

// ArmOutput starts driving an aux output relay, de-energized.
func (a *Aux) ArmOutput(code, location string, pulseSeconds int) {
	a.outputs[code] = &auxOutput{location: location, pulseSeconds: pulseSeconds}
}

// DisarmOutput stops driving an aux output relay.
func (a *Aux) DisarmOutput(code string) { delete(a.outputs, code) }

// InputResult is what an aux input change asks the caller to do.
type InputResult struct {
	Driven   bool   // the input is driven here (else ignore it)
	Changed  bool   // its state changed: publish its status
	Location string // the input's location, for status and fire
	Fire     bool   // a fire point changed: announce the location's fire state (the input's new state)
	Area     string // raise an intrusion alarm on this area, or ""
}

// Input folds an aux input reading into its state. A reading that is no change
// does nothing, so a point held active alarms once and a flapping one alarms
// once per active edge, like a repeatedly forced door. There is no latch and no
// timer; an alarm stays "latched" only as an unacknowledged events row.
//
// What a change asks for depends on the point type, looked up now so a config
// change needs no re-arm:
//
//   - fire: announce the location's fire state, on both edges (suppression must
//     end when the evacuation does). Not an intrusion point.
//   - tamper_24h: on a rising edge, an intrusion alarm on its area, armed or not.
//   - intrusion: on a rising edge, an intrusion alarm on its area while armed.
//   - monitor or untyped: status only.
//
// A typed point with no area can't be addressed (the subject needs an area), so
// it raises nothing.
func (a *Aux) Input(m *Model, code string, active bool, at time.Time) InputResult {
	in, ok := a.inputs[code]
	if !ok {
		return InputResult{}
	}
	res := InputResult{Driven: true, Location: in.location}
	if in.active == active {
		return res
	}
	in.active = active
	res.Changed = true

	area, ptype, ok := m.AuxInputMeta(code)
	switch {
	case !ok:
	case ptype == PointFire:
		res.Fire = true
	case !active || area == "":
	case ptype == PointTamper24h:
		res.Area = area
	case ptype == PointIntrusion:
		if armed, _, _ := m.ResolveArmState(area, at); armed {
			res.Area = area
		}
	}
	return res
}

// OutputOp is the hardware step an aux output command asks for.
type OutputOp struct {
	Hold    bool // set the relay's standing state to On
	On      bool
	Pulse   bool // energize it momentarily for Seconds
	Seconds int
}

// OutputCommand turns an aux output command into a hardware step. "on" and
// "off" set the standing state; "pulse" energizes momentarily, for seconds or,
// when that is not positive, the output's configured pulse. It changes no state:
// after a hold succeeds the caller calls Energized. driven is false for an output
// not driven here (commands are heard location-wide); known is false for an
// unknown action.
func (a *Aux) OutputCommand(code, action string, seconds int) (op OutputOp, driven, known bool) {
	out, ok := a.outputs[code]
	if !ok {
		return OutputOp{}, false, false
	}
	switch action {
	case OutputOn:
		return OutputOp{Hold: true, On: true}, true, true
	case OutputOff:
		return OutputOp{Hold: true}, true, true
	case OutputPulse:
		if seconds <= 0 {
			seconds = out.pulseSeconds
		}
		return OutputOp{Pulse: true, Seconds: seconds}, true, true
	}
	return OutputOp{}, true, false
}

// Energized records an aux output's standing state after the relay was set, and
// returns its location for status. ok is false if the output is not driven.
func (a *Aux) Energized(code string, on bool) (location string, ok bool) {
	out, ok := a.outputs[code]
	if !ok {
		return "", false
	}
	out.energized = on
	return out.location, true
}

// SetFire records a location's fire-alarm-input state. It never changes posture
// and never unlocks: hardware owns egress. It only gates alarms (Suppressed).
func (a *Aux) SetFire(location string, active bool) {
	if active {
		a.fire[location] = true
	} else {
		delete(a.fire, location)
	}
}

// Suppressed reports whether an alarm at a location is gated off: the location's
// fire input is active AND it opts into suppression (Model.FAISuppress). Both
// halves are required. A held_clear is never suppressed: a clearing event can
// never be a false alarm, and dropping it strands an active held-open on the
// console with no later event to resolve it.
func (a *Aux) Suppressed(m *Model, location, alarm string) bool {
	return alarm != AlarmHeldClear && a.fire[location] && m.FAISuppress(location)
}

// Fire returns the locations whose fire input is active, for diagnostics.
func (a *Aux) Fire() map[string]bool {
	out := make(map[string]bool, len(a.fire))
	for loc, on := range a.fire {
		out[loc] = on
	}
	return out
}

// Inputs returns the driven aux inputs' live state, for diagnostics.
func (a *Aux) Inputs() []Point {
	out := make([]Point, 0, len(a.inputs))
	for code, in := range a.inputs {
		out = append(out, Point{Code: code, Location: in.location, On: in.active})
	}
	sortPoints(out)
	return out
}

// Outputs returns the driven aux outputs' live state, for diagnostics.
func (a *Aux) Outputs() []Point {
	out := make([]Point, 0, len(a.outputs))
	for code, o := range a.outputs {
		out = append(out, Point{Code: code, Location: o.location, On: o.energized})
	}
	sortPoints(out)
	return out
}

// ForcedIntrusion returns the area a forced open at the portal escalates to an
// intrusion alarm on, or "". A portal has a reader, so, unlike a bare aux input
// that trips on any open while armed, it trips intrusion only on an
// unauthorized open: a forced door. The door's own forced alarm is still
// emitted; this is the armed-area roll-up on top of it. A portal with no area,
// or whose area is disarmed, escalates nothing.
func (m *Model) ForcedIntrusion(portal string, at time.Time) string {
	b, ok := m.Binding(portal)
	if !ok || b.Area == "" {
		return ""
	}
	if armed, _, _ := m.ResolveArmState(b.Area, at); armed {
		return b.Area
	}
	return ""
}

// AreaLocation returns the area's location, or fallback (the controller's own)
// when the area is unknown or has none. An intrusion alarm is addressed there.
func (m *Model) AreaLocation(area, fallback string) string {
	if a, ok := m.Area(area); ok && a.Location != "" {
		return a.Location
	}
	return fallback
}

func sortPoints(p []Point) {
	slices.SortFunc(p, func(a, b Point) int { return strings.Compare(a.Code, b.Code) })
}
