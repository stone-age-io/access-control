package core

import (
	"testing"
)

// areaSite is site() plus an area "zone" at hq, armed or not, with three aux
// inputs in it (an intrusion point, a tamper point, a monitor point), a fire
// point with no area, and the portal "front" a member of the zone.
func areaSite(t *testing.T, armed bool) *Model {
	t.Helper()
	m := site(t, false)
	arm := "disarmed"
	if armed {
		arm = "armed"
	}
	for _, r := range [][2]string{
		{"area.zone", `{"code":"zone","location":"hq","arm":"` + arm + `"}`},
		{"auxin.pir", `{"code":"pir","location":"hq","controller_code":"c","area_code":"zone","point_type":"intrusion"}`},
		{"auxin.lid", `{"code":"lid","location":"hq","controller_code":"c","area_code":"zone","point_type":"tamper_24h"}`},
		{"auxin.mon", `{"code":"mon","location":"hq","controller_code":"c","area_code":"zone","point_type":"monitor"}`},
		{"auxin.facp", `{"code":"facp","location":"hq","controller_code":"c","point_type":"fire"}`},
		{"portal.front", `{"code":"front","type":"door","location":"hq","posture":"secure","pulse_seconds":5,"controller_code":"c","area_code":"zone"}`},
	} {
		if ok, err := m.Apply(r[0], []byte(r[1])); !ok || err != nil {
			t.Fatalf("Apply(%s) = %v, %v", r[0], ok, err)
		}
	}
	return m
}

func armedInputs(codes ...string) *Aux {
	a := NewAux()
	for _, c := range codes {
		a.ArmInput(c, "hq")
	}
	return a
}

func TestInputIntrusionOnlyWhileArmed(t *testing.T) {
	for _, armed := range []bool{false, true} {
		a := armedInputs("pir")
		res := a.Input(areaSite(t, armed), "pir", true, t0)
		if !res.Driven || !res.Changed || res.Location != "hq" {
			t.Fatalf("armed=%v: %+v, want a driven change at hq", armed, res)
		}
		want := ""
		if armed {
			want = "zone"
		}
		if res.Area != want {
			t.Errorf("armed=%v: intrusion area %q, want %q", armed, res.Area, want)
		}
	}
}

func TestInputEdges(t *testing.T) {
	m := areaSite(t, true)
	a := armedInputs("pir", "lid", "mon")

	if res := a.Input(m, "pir", true, t0); res.Area != "zone" {
		t.Errorf("rising edge: %+v, want an intrusion", res)
	}
	if res := a.Input(m, "pir", true, t0); res.Changed || res.Area != "" {
		t.Errorf("held active: %+v, want no change and no alarm", res)
	}
	if res := a.Input(m, "pir", false, t0); !res.Changed || res.Area != "" {
		t.Errorf("falling edge: %+v, want a change and no alarm", res)
	}
	if res := a.Input(m, "lid", true, t0); res.Area != "zone" {
		t.Errorf("tamper: %+v, want an intrusion", res)
	}
	if res := a.Input(m, "lid", true, t0); res.Area != "" {
		t.Errorf("tamper held: %+v, want no second alarm", res)
	}
	if res := a.Input(m, "mon", true, t0); !res.Changed || res.Area != "" || res.Fire {
		t.Errorf("monitor: %+v, want status only", res)
	}
	if res := a.Input(m, "ghost", true, t0); res.Driven {
		t.Errorf("undriven input: %+v, want ignored", res)
	}
}

// Tamper alarms whether or not the area is armed.
func TestInputTamperDisarmed(t *testing.T) {
	if res := armedInputs("lid").Input(areaSite(t, false), "lid", true, t0); res.Area != "zone" {
		t.Errorf("tamper while disarmed: %+v, want an intrusion", res)
	}
}

// A fire point announces both edges and never raises an intrusion.
func TestInputFire(t *testing.T) {
	m := areaSite(t, true)
	a := armedInputs("facp")
	for _, active := range []bool{true, false} {
		if res := a.Input(m, "facp", active, t0); !res.Fire || res.Area != "" {
			t.Errorf("fire active=%v: %+v, want a fire announcement only", active, res)
		}
	}
}

func TestSuppressed(t *testing.T) {
	m := areaSite(t, true) // hq has no faiSuppress set: false on the wire
	a := NewAux()
	if a.Suppressed(m, "hq", AlarmForced) {
		t.Error("suppressed with no fire")
	}
	a.SetFire("hq", true)
	if a.Suppressed(m, "hq", AlarmForced) {
		t.Error("suppressed at a location that has not opted in")
	}
	m.Apply("location.hq", []byte(`{"code":"hq","timezone":"UTC","fai_suppress":true}`))
	if !a.Suppressed(m, "hq", AlarmForced) || !a.Suppressed(m, "hq", AlarmIntrusion) {
		t.Error("not suppressed during fire at an opted-in location")
	}
	if a.Suppressed(m, "hq", AlarmHeldClear) {
		t.Error("a held_clear was suppressed")
	}
	a.SetFire("unsynced", true)
	if !a.Suppressed(m, "unsynced", AlarmForced) {
		t.Error("a not-yet-synced location with fire active was not suppressed (it defaults to opted in)")
	}
	a.SetFire("unsynced", false)
	a.SetFire("hq", false)
	if a.Suppressed(m, "hq", AlarmForced) || len(a.Fire()) != 0 {
		t.Error("still suppressed after the fire cleared")
	}
}

func TestOutputCommand(t *testing.T) {
	a := NewAux()
	a.ArmOutput("gate", "hq", 4)
	for _, c := range []struct {
		action  string
		seconds int
		want    OutputOp
		known   bool
	}{
		{OutputOn, 0, OutputOp{Hold: true, On: true}, true},
		{OutputOff, 0, OutputOp{Hold: true}, true},
		{OutputPulse, 0, OutputOp{Pulse: true, Seconds: 4}, true},
		{OutputPulse, 7, OutputOp{Pulse: true, Seconds: 7}, true},
		{"wiggle", 0, OutputOp{}, false},
	} {
		op, driven, known := a.OutputCommand("gate", c.action, c.seconds)
		if op != c.want || !driven || known != c.known {
			t.Errorf("%s %d: %+v driven %v known %v, want %+v known %v", c.action, c.seconds, op, driven, known, c.want, c.known)
		}
	}
	if _, driven, _ := a.OutputCommand("ghost", OutputOn, 0); driven {
		t.Error("an undriven output was driven")
	}
	if p := a.Outputs(); len(p) != 1 || p[0].On {
		t.Errorf("before Energized: %+v, want de-energized (OutputCommand changes no state)", p)
	}
	if loc, ok := a.Energized("gate", true); !ok || loc != "hq" || !a.Outputs()[0].On {
		t.Errorf("Energized: %q %v %+v", loc, ok, a.Outputs())
	}
}

func TestForcedIntrusionAndAreaLocation(t *testing.T) {
	if got := areaSite(t, true).ForcedIntrusion("front", t0); got != "zone" {
		t.Errorf("forced in an armed area: %q, want zone", got)
	}
	if got := areaSite(t, false).ForcedIntrusion("front", t0); got != "" {
		t.Errorf("forced in a disarmed area: %q, want none", got)
	}
	if got := site(t, false).ForcedIntrusion("front", t0); got != "" {
		t.Errorf("forced with no area: %q, want none", got)
	}
	m := areaSite(t, true)
	if got := m.AreaLocation("zone", "elsewhere"); got != "hq" {
		t.Errorf("AreaLocation(zone) = %q, want hq", got)
	}
	if got := m.AreaLocation("ghost", "elsewhere"); got != "elsewhere" {
		t.Errorf("AreaLocation(ghost) = %q, want the fallback", got)
	}
}
