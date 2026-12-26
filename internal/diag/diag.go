// Package diag serves the access-controller's opt-in, read-only local
// diagnostics page (HTML at /status, JSON at /status.json) for field install and
// troubleshooting. It renders the controller's live in-memory state — identity,
// NATS/policy-sync health, the portals it bound and their door/posture state, and
// recent decisions — by reading existing accessors on the PolicyStore and
// Runtime. It is strictly read-only: it never mutates state and exposes no control
// path (all control stays on the NATS command plane).
//
// The same report, without its recent decisions, answers the controller's NATS
// health endpoint (health.go), which is always on.
package diag

import (
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stone-age-io/access-control/config"
	"github.com/stone-age-io/access-control/internal/controller"
	"github.com/stone-age-io/access-control/internal/report"
)

// The report's parts are in internal/report, shared with the ESP32 board.
type (
	Report       = report.Report
	Identity     = report.Identity
	Build        = report.Build
	NATSStatus   = report.NATSStatus
	PolicyStatus = report.PolicyStatus
	PortalView   = report.PortalView
	FireStatus   = report.FireStatus
)

// ReportSource produces a fresh Report on demand. The HTTP handlers depend on
// this interface so they can be tested with a fake.
type ReportSource interface {
	Report() Report
}

// Source is the production ReportSource: it aggregates a Report from the
// controller's PolicyStore, Runtime, and NATS connection.
type Source struct {
	ident     Identity // static identity captured at startup (uptime filled per call)
	ctrlCode  string
	store     *controller.PolicyStore
	rt        *controller.Runtime
	nc        *nats.Conn
	build     Build
	startedAt time.Time
}

// NewSource captures the static identity/build and the live components to read.
// startedAt is the process start, for the uptime display.
func NewSource(cfg *config.Config, store *controller.PolicyStore, rt *controller.Runtime, nc *nats.Conn, startedAt time.Time) *Source {
	return &Source{
		ident: Identity{
			Controller:  cfg.Controller.Code,
			Location:    cfg.Controller.Location,
			SubjectsApp: cfg.Subjects.App,
			Driver:      cfg.Controller.Driver,
			Model:       cfg.Controller.Model,
			Reader:      cfg.Controller.Reader,
		},
		ctrlCode:  cfg.Controller.Code,
		store:     store,
		rt:        rt,
		nc:        nc,
		build:     readBuild(),
		startedAt: startedAt,
	}
}

// Report builds a fresh diagnostics report from live state.
func (s *Source) Report() Report {
	now := time.Now().UTC()

	ident := s.ident
	ident.StartedAt = s.startedAt
	ident.Uptime = now.Sub(s.startedAt).Round(time.Second).String()

	snap := s.rt.Snapshot(now)

	// Bound portals (authoritative set this box should drive) joined with live
	// state and the hardware binding. A bound portal absent from the live set is
	// "bound, not armed".
	var portals []PortalView
	for _, p := range s.store.PortalsForController(s.ctrlCode) {
		pv := PortalView{Code: p.Code, Type: p.Type, Location: p.Location}
		if live, ok := snap.Portals[p.Code]; ok {
			pv.Armed = true
			pv.Posture = live.Posture
			pv.Source = live.Source
			pv.Door = live.Door
			pv.Held = live.Held
			pv.Override = live.Override
			pv.AuthOpen = live.AuthOpen
		}
		if b, ok := s.store.Binding(p.Code); ok {
			pv.LockRelay = b.LockRelay
			pv.DpsInput = b.DpsInput
			pv.RexInput = b.RexInput
			pv.HeldOpenSeconds = b.HeldOpenSeconds
			pv.ReaderAddress = b.ReaderAddress
			pv.Maglock = b.Maglock
			pv.DpsInvert = b.DpsInvert
			pv.RexInvert = b.RexInvert
			pv.RexUnlock = b.RexUnlock
		}
		portals = append(portals, pv)
	}
	slices.SortFunc(portals, func(a, b PortalView) int { return strings.Compare(a.Code, b.Code) })

	var fire []FireStatus
	for loc, on := range snap.Fire {
		fire = append(fire, FireStatus{Location: loc, Active: on})
	}
	slices.SortFunc(fire, func(a, b FireStatus) int { return strings.Compare(a.Location, b.Location) })

	ns := NATSStatus{}
	if s.nc != nil {
		ns.Connected = s.nc.IsConnected()
		ns.URL = s.nc.ConnectedUrl()
		ns.Reconnects = s.nc.Stats().Reconnects
	}

	// Show newest first.
	decisions := snap.Decisions
	slices.Reverse(decisions)
	alarms := snap.Alarms
	slices.Reverse(alarms)

	state, syncedAt := s.store.SyncStatus()

	return Report{
		GeneratedAt: now,
		Identity:    ident,
		Build:       s.build,
		NATS:        ns,
		Policy:      PolicyStatus{Synced: s.store.Ready(), State: state, SyncedAt: syncedAt, Counts: s.store.Counts()},
		Portals:     portals,
		Fire:        fire,
		AuxOutputs:  snap.AuxOutputs,
		AuxInputs:   snap.AuxInputs,
		Decisions:   decisions,
		Alarms:      alarms,
	}
}

// readBuild reads the binary's Go version and embedded VCS provenance. Go stamps
// vcs.* settings automatically when building from a checkout, so this needs no
// ldflags or build-time wiring.
func readBuild() Build {
	b := Build{GoVersion: runtime.Version()}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return b
	}
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			b.Revision = setting.Value
		case "vcs.time":
			b.Time = setting.Value
		case "vcs.modified":
			b.Modified = setting.Value == "true"
		}
	}
	return b
}
