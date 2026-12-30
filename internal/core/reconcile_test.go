package core

import (
	"slices"
	"testing"

	"github.com/stone-age-io/access-control/internal/policy"
	"github.com/stone-age-io/access-control/internal/statuskv"
)

func apply(t *testing.T, m *Model, key, value string) {
	t.Helper()
	if ok, err := m.Apply(key, []byte(value)); !ok || err != nil {
		t.Fatalf("Apply(%s) = %v, %v", key, ok, err)
	}
}

// armAll records every step as armed, as a manager does once its I/O succeeds.
func armAll(armed map[string]ArmedPortal, steps []PortalStep) {
	for _, s := range steps {
		if s.Arm {
			armed[s.Portal.Code] = ArmedFor(s.Portal, s.Binding)
		}
	}
}

func TestPortalSteps(t *testing.T) {
	m := site(t, false) // "front", bound to controller "c"
	armed := map[string]ArmedPortal{}

	disarm, steps := m.PortalSteps("c", armed)
	if len(disarm) != 0 || len(steps) != 1 || !steps[0].Arm || steps[0].Rearm != "" {
		t.Fatalf("first reconcile: disarm %v steps %+v, want one new arm", disarm, steps)
	}
	armAll(armed, steps)

	if _, steps := m.PortalSteps("c", armed); len(steps) != 1 || steps[0].Arm {
		t.Errorf("unchanged: %+v, want the portal listed and nothing to arm", steps)
	}

	for _, c := range []struct {
		name, portal, want string
	}{
		{"type", `{"code":"front","type":"gate","location":"hq","posture":"secure","controller_code":"c","dps_input":1}`, RearmType},
		{"reader", `{"code":"front","type":"gate","location":"hq","posture":"secure","controller_code":"c","dps_input":1,"reader_address":3}`, RearmReader},
		{"wiring", `{"code":"front","type":"gate","location":"hq","posture":"secure","controller_code":"c","dps_input":2,"reader_address":3}`, RearmHardware},
	} {
		apply(t, m, "portal.front", c.portal)
		_, steps := m.PortalSteps("c", armed)
		if len(steps) != 1 || !steps[0].Arm || steps[0].Rearm != c.want {
			t.Errorf("%s changed: %+v, want a re-arm for %q", c.name, steps, c.want)
		}
		armAll(armed, steps)
	}

	// Posture is not part of what a portal is armed with.
	apply(t, m, "portal.front", `{"code":"front","type":"gate","location":"hq","posture":"lockdown","controller_code":"c","dps_input":2,"reader_address":3}`)
	if _, steps := m.PortalSteps("c", armed); steps[0].Arm {
		t.Errorf("a posture change re-armed: %+v", steps)
	}

	// Reassigned elsewhere: disarm. A portal with no type yet is not armed.
	apply(t, m, "portal.front", `{"code":"front","type":"gate","location":"hq","controller_code":"other"}`)
	apply(t, m, "portal.side", `{"code":"side","location":"hq","controller_code":"c"}`)
	disarm, steps = m.PortalSteps("c", armed)
	if !slices.Equal(disarm, []string{"front"}) || len(steps) != 0 {
		t.Errorf("reassigned: disarm %v steps %+v, want front disarmed and nothing armed", disarm, steps)
	}

	// No controller code: drive nothing, even the unassigned.
	if disarm, steps := site(t, false).PortalSteps("", armed); len(steps) != 0 || len(disarm) != 1 {
		t.Errorf("no code: disarm %v steps %+v, want everything disarmed", disarm, steps)
	}
}

func TestAuxSteps(t *testing.T) {
	m := NewModel()
	apply(t, m, "auxout.gate", `{"code":"gate","location":"hq","controller_code":"c","relay_index":3}`)
	apply(t, m, "auxin.pir", `{"code":"pir","location":"hq","controller_code":"c","input_index":5}`)
	out, in := map[string]int{}, map[string]ArmedInput{}

	dOut, dIn, outs, ins := m.AuxSteps("c", out, in)
	if len(dOut)+len(dIn) != 0 || len(outs) != 1 || !outs[0].Arm || len(ins) != 1 || !ins[0].Arm {
		t.Fatalf("first: %v %v %+v %+v, want both new", dOut, dIn, outs, ins)
	}
	out["gate"], in["pir"] = 3, ArmedInput{Index: 5}

	if _, _, outs, ins := m.AuxSteps("c", out, in); outs[0].Arm || ins[0].Arm {
		t.Errorf("unchanged: %+v %+v, want nothing to arm", outs, ins)
	}

	apply(t, m, "auxout.gate", `{"code":"gate","location":"hq","controller_code":"c","relay_index":4}`)
	apply(t, m, "auxin.pir", `{"code":"pir","location":"hq","controller_code":"c","input_index":5,"contact":"nc"}`)
	if _, _, outs, ins := m.AuxSteps("c", out, in); outs[0].Rearm != RearmWiring || ins[0].Rearm != RearmWiring {
		t.Errorf("rewired: %+v %+v, want both re-armed", outs, ins)
	}

	m.Remove("auxout.gate")
	m.Remove("auxin.pir")
	if dOut, dIn, outs, ins := m.AuxSteps("c", out, in); !slices.Equal(dOut, []string{"gate"}) || !slices.Equal(dIn, []string{"pir"}) || len(outs)+len(ins) != 0 {
		t.Errorf("removed: %v %v %+v %+v, want both disarmed", dOut, dIn, outs, ins)
	}
}

func TestAreaSteps(t *testing.T) {
	m := areaSite(t, false)
	shadowed := map[string]AreaShadow{}

	drop, steps := m.AreaSteps("c", "home", shadowed, t0)
	if len(drop) != 0 || len(steps) != 1 || !steps[0].Write {
		t.Fatalf("first: drop %v steps %+v, want one write", drop, steps)
	}
	s := steps[0].Shadow
	if s.Location != "hq" || s.Arm != statuskv.AreaDisarmed || !slices.Equal(s.Peers, []string{"c"}) {
		t.Errorf("shadow = %+v, want hq, disarmed, peers [c]", s)
	}
	shadowed["zone"] = s

	if _, steps := m.AreaSteps("c", "home", shadowed, t0); steps[0].Write {
		t.Error("an unchanged shadow was rewritten")
	}

	apply(t, m, "area.zone", `{"code":"zone","arm":"armed"}`) // armed, and no location now
	_, steps = m.AreaSteps("c", "home", shadowed, t0)
	if !steps[0].Write || steps[0].Shadow.Arm != statuskv.AreaArmed || steps[0].Shadow.Location != "home" {
		t.Errorf("armed: %+v, want a write, armed, at the fallback location", steps[0])
	}

	m.Remove("area.zone")
	if drop, steps := m.AreaSteps("c", "home", shadowed, t0); !slices.Equal(drop, []string{"zone"}) || len(steps) != 0 {
		t.Errorf("area removed: drop %v steps %+v, want zone dropped", drop, steps)
	}
}

func TestHoldAndStatus(t *testing.T) {
	m, p := site(t, false), NewPortals()

	if held, ok := p.Hold(m, "front", t0); held || !ok {
		t.Errorf("secure: held %v ok %v, want released", held, ok)
	}
	p.SetOverride("front", policy.PostureUnlocked)
	if held, ok := p.Hold(m, "front", t0); !held || !ok {
		t.Errorf("unlocked: held %v ok %v, want held", held, ok)
	}

	s, changed := p.Status(m, "front", t0, true)
	if !changed || s != (PortalStatus{Door: statuskv.DoorUnknown, Posture: policy.PostureUnlocked, Source: statuskv.PostureSourceOverride}) {
		t.Errorf("first status: %+v changed %v", s, changed)
	}
	if _, changed := p.Status(m, "front", t0, true); changed {
		t.Error("an unchanged status reported a change")
	}
	p.DPS("front", true, t0, 0)
	if s, changed := p.Status(m, "front", t0, true); !changed || s.Door != statuskv.DoorClosed {
		t.Errorf("after a DPS report: %+v changed %v, want closed", s, changed)
	}
	p.Forget("front")
	if _, changed := p.Status(m, "front", t0, true); !changed {
		t.Error("after Forget, the next status should publish again")
	}

	// An auto schedule that is not loaded: posture indeterminate, keep the hold.
	apply(t, m, "portal.front", `{"code":"front","type":"door","location":"hq","posture":"secure","controller_code":"c","auto_posture":"unlocked","auto_schedule_code":"ghost"}`)
	p.ClearOverride("front")
	if _, ok := p.Hold(m, "front", t0); ok {
		t.Error("an unresolved auto schedule should keep the previous hold")
	}
}
