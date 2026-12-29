package board

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/stone-age-io/access-control/internal/report"
)

// heartbeat is the body accessd judges by whether this controller is online.
type heartbeat struct {
	Code     string `json:"code"`
	Location string `json:"location"`
	TS       string `json:"ts"`
	Version  string `json:"version,omitempty"`
}

// Heartbeat publishes that the board is alive. The caller does so on connecting
// and every 15 seconds, with the firmware's version.
func (b *Board) Heartbeat(version string) {
	if b.cfg.Code != "" {
		b.publish(b.subj.Heartbeat(b.cfg.Location, b.cfg.Code), heartbeat{b.cfg.Code, b.cfg.Location, b.ts(), version})
	}
}

// HealthSubject is where health requests come.
func (b *Board) HealthSubject() string { return b.subj.Health(b.cfg.Location, b.cfg.Code) }

// UpdateSubject is where the order to install new firmware comes.
func (b *Board) UpdateSubject() string { return b.subj.Update(b.cfg.Location, b.cfg.Code) }

// remember keeps an alarm for the health report.
func (b *Board) remember(portal, kind string) {
	b.alarms = slices.Insert(b.alarms, 0, report.AlarmRecord{At: b.unix, Portal: portal, Kind: kind})
	b.alarms = b.alarms[:min(len(b.alarms), 20)]
}

// Health is the answer to a health request, as the Linux controller gives it.
// The caller knows the NATS connection, the firmware's version and the hardware.
func (b *Board) Health(conn report.NATSStatus, version string, hw report.Board) []byte {
	r := report.Report{
		GeneratedAt: b.unix,
		Identity: report.Identity{
			Controller: b.cfg.Code, Location: b.cfg.Location, SubjectsApp: b.subj.App(),
			Driver: "esp32", Model: "kincony-f8", Reader: "both",
			Uptime: b.since.Round(time.Second).String(),
		},
		Build:      report.Build{Revision: version},
		Board:      &hw,
		NATS:       conn,
		Policy:     report.PolicyStatus{Synced: b.synced, State: "loading", SyncedAt: b.kept, Counts: b.m.Counts()},
		Portals:    []report.PortalView{},
		Fire:       []report.FireStatus{},
		AuxOutputs: []report.AuxLive{},
		AuxInputs:  []report.AuxLive{},
		Alarms:     b.alarms,
	}
	if b.timeKnown() {
		r.Identity.StartedAt = b.unix.Add(-b.since)
	}
	switch {
	case b.synced && b.kept.IsZero():
		r.Policy.State = "synced"
	case b.synced:
		r.Policy.State = "cached"
	}
	for _, p := range b.m.PortalsForController(b.cfg.Code) {
		bind, _ := b.m.Binding(p.Code)
		v := report.PortalView{
			Code: p.Code, Type: p.Type, Location: p.Location,
			LockRelay: bind.LockRelay, DpsInput: bind.DpsInput, RexInput: bind.RexInput,
			HeldOpenSeconds: bind.HeldOpenSeconds, ReaderAddress: bind.ReaderAddress,
			Maglock: bind.Maglock, DpsInvert: bind.DpsInvert, RexInvert: bind.RexInvert, RexUnlock: bind.RexUnlock,
		}
		if _, v.Armed = b.portals[p.Code]; v.Armed {
			door, _ := b.p.Door(p.Code)
			v.Posture, v.Source, _ = b.p.Posture(b.m, p.Code, b.at())
			v.Door, v.Held = door.Status(true)
			v.Override = b.p.Override(p.Code)
			v.AuthOpen = door.Authorized(b.at())
		}
		r.Portals = append(r.Portals, v)
	}
	slices.SortFunc(r.Portals, func(a, b report.PortalView) int { return strings.Compare(a.Code, b.Code) })
	for loc, on := range b.aux.Fire() {
		r.Fire = append(r.Fire, report.FireStatus{Location: loc, Active: on})
	}
	slices.SortFunc(r.Fire, func(a, b report.FireStatus) int { return strings.Compare(a.Location, b.Location) })
	for _, p := range b.aux.Outputs() {
		r.AuxOutputs = append(r.AuxOutputs, report.AuxLive{Code: p.Code, Location: p.Location, Energized: p.On})
	}
	for _, p := range b.aux.Inputs() {
		r.AuxInputs = append(r.AuxInputs, report.AuxLive{Code: p.Code, Location: p.Location, Active: p.On})
	}
	data, err := json.Marshal(r)
	if err != nil { // these are plain structs, so never
		b.sh.Log("health: " + err.Error())
	}
	return data
}
