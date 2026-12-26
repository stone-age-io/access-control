package board

import (
	"encoding/json"

	"github.com/stone-age-io/access-control/internal/core"
	"github.com/stone-age-io/access-control/internal/statuskv"
)

// Status is what is true now, for the console: one KV key a point. The board
// keeps every key as it should be, so that Resend can put the bucket right after
// time offline. Without a time no status is written, since it says when it was;
// Now writes it all once the time is known.

// Resend writes every status key again. Call it when NATS has connected.
func (b *Board) Resend() {
	for key, value := range b.status {
		if value == nil {
			b.deleteStatus(key)
		} else {
			b.sh.PutStatus(key, value)
		}
	}
}

func (b *Board) putPortal(code string) {
	if !b.timeKnown() {
		return
	}
	s, changed := b.p.Status(b.m, code, b.unix, true)
	if !changed {
		return
	}
	b.putStatus(statuskv.PrefixPortal+code, statuskv.PortalStatus{
		Code: code, Location: b.locationOf(code), Controller: b.cfg.Code,
		Door: s.Door, Posture: s.Posture, Source: s.Source, Held: s.Held, UpdatedAt: b.ts(),
	})
}

func (b *Board) putInput(code, location string, active bool) {
	b.putStatus(statuskv.PrefixAuxIn+code, statuskv.AuxInputStatus{
		Code: code, Location: location, Controller: b.cfg.Code, Active: active, UpdatedAt: b.ts(),
	})
}

func (b *Board) putOutput(code, location string, energized bool) {
	b.putStatus(statuskv.PrefixAuxOut+code, statuskv.AuxOutputStatus{
		Code: code, Location: location, Controller: b.cfg.Code, Energized: energized, UpdatedAt: b.ts(),
	})
}

// reconcileAreas writes this board's view of each area it has a point in.
// Whether an area is armed can depend on a schedule, so it needs the time.
func (b *Board) reconcileAreas() {
	if !b.timeKnown() {
		return
	}
	drop, steps := b.m.AreaSteps(b.cfg.Code, b.cfg.Location, b.areas, b.unix)
	for _, code := range drop {
		delete(b.areas, code)
		b.deleteStatus(b.areaKey(code))
	}
	for _, s := range steps {
		if s.Write {
			b.areas[s.Code] = s.Shadow
			b.putArea(s.Code, s.Shadow)
		}
	}
}

func (b *Board) areaKey(code string) string {
	return statuskv.PrefixArea + b.cfg.Code + "." + code
}

func (b *Board) putArea(code string, s core.AreaShadow) {
	b.putStatus(b.areaKey(code), statuskv.AreaStatus{
		Code: code, Location: s.Location, Controller: b.cfg.Code,
		Arm: s.Arm, Source: s.Source, Peers: s.Peers, UpdatedAt: b.ts(),
	})
}

func (b *Board) putStatus(key string, value any) {
	if !b.timeKnown() {
		return
	}
	data, err := json.Marshal(value)
	if err != nil { // these are plain structs, so never
		b.sh.Log("status not sent: " + err.Error())
		return
	}
	b.status[key] = data
	b.sh.PutStatus(key, data)
}

// deleteStatus deletes a key, and remembers it only until that is sent: the
// point may be another board's by the next Resend.
func (b *Board) deleteStatus(key string) {
	if b.sh.DeleteStatus(key) {
		delete(b.status, key)
	} else {
		b.status[key] = nil
	}
}
