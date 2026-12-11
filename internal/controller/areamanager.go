package controller

import (
	"context"
	"sync"
	"time"

	"github.com/stone-age-io/access-control/internal/core"
	"github.com/stone-age-io/access-control/internal/logger"
)

// AreaShadowWriter is the slice of StatusWriter the AreaManager needs: write or
// drop this controller's arm shadow for an area. Abstracted so the reconcile
// logic is testable without a KV bucket (the StatusWriter satisfies it).
type AreaShadowWriter interface {
	SetArea(areaCode, location, arm, source string, peers []string, at time.Time)
	DeleteArea(areaCode string)
}

// AreaManager keeps this controller's per-area arm shadows in step with policy —
// the sibling of AuxManager for areas. The desired set is every area with at least
// one member aux_input on this box (PolicyStore.AreasForController). It reconciles
// on every policy change (coalesced, off the watch goroutine) AND on the runtime's
// hold-eval tick (so a scheduled-arm window boundary refreshes the shadow with no
// policy event and no new timer — D5). Each shadow carries the full participant set
// (peers), so the console can aggregate trustworthy area arm-state across boxes.
//
// Arm-state boundaries fire NO alarm by themselves; they only change whether a
// future intrusion trip alarms. So this manager never emits — it only publishes
// status.
type AreaManager struct {
	code     string
	location string
	store    *PolicyStore
	sw       AreaShadowWriter
	log      *logger.Logger

	dirty  chan struct{}
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Goroutine-confined to the reconcile loop; no lock needed.
	shadowed map[string]core.AreaShadow // what this box last wrote per area (for removal and dedup)
}

// NewAreaManager builds an area reconciler for the controller with the given code.
// sw may be nil (e.g. a controller publishing no status), in which case the
// manager is an inert no-op.
func NewAreaManager(code, location string, store *PolicyStore, sw AreaShadowWriter, log *logger.Logger) *AreaManager {
	return &AreaManager{
		code:     code,
		location: location,
		store:    store,
		sw:       sw,
		log:      log.With("component", "area-manager"),
		dirty:    make(chan struct{}, 1),
		shadowed: make(map[string]core.AreaShadow),
	}
}

// Notify signals that policy changed (or the tick fired). Non-blocking and
// coalescing; wire it to PolicyStore.SetOnChange and the runtime tick hook.
func (am *AreaManager) Notify() {
	select {
	case am.dirty <- struct{}{}:
	default:
	}
}

// Start launches the reconcile loop (reconciles once immediately, then on Notify).
// A nil shadow writer makes Start a no-op.
func (am *AreaManager) Start(ctx context.Context) {
	if am.sw == nil {
		return
	}
	rctx, cancel := context.WithCancel(ctx)
	am.cancel = cancel
	am.wg.Add(1)
	go func() {
		defer am.wg.Done()
		am.reconcile()
		for {
			select {
			case <-rctx.Done():
				return
			case <-am.dirty:
				am.reconcile()
			}
		}
	}()
}

// Stop ends the reconcile loop and waits for it to exit.
func (am *AreaManager) Stop() {
	if am.cancel != nil {
		am.cancel()
	}
	am.wg.Wait()
}

// reconcile writes the arm shadow for every area this box participates in, and
// drops the shadow for any it no longer does (see core.Model.AreaSteps). Runs
// only on the reconcile goroutine, so shadowed needs no locking. An area whose
// state, provenance and peers are unchanged is not rewritten, so the hold-eval
// tick causes no churn.
func (am *AreaManager) reconcile() {
	now := time.Now().UTC()
	var drop []string
	var steps []core.AreaStep
	am.store.View(func(m *core.Model) { drop, steps = m.AreaSteps(am.code, am.location, am.shadowed, now) })

	// Drop shadows for areas no longer participated in here (reassigned/removed).
	for _, code := range drop {
		am.log.Info("area no longer has a member input here; dropping shadow", "area", code)
		am.sw.DeleteArea(code)
		delete(am.shadowed, code)
	}

	for _, s := range steps {
		am.warnLocation(s.Code, s.Shadow.Location)
		if !s.Write {
			continue
		}
		am.sw.SetArea(s.Code, s.Shadow.Location, s.Shadow.Arm, s.Shadow.Source, s.Shadow.Peers, now)
		am.shadowed[s.Code] = s.Shadow
	}
}

// warnLocation flags an area whose location differs from this controller's: an
// area is single-location, so a member input on a foreign-location box is a
// misconfig (which location's fire input suppresses it is then ambiguous).
func (am *AreaManager) warnLocation(code, loc string) {
	if loc != "" && am.location != "" && loc != am.location {
		am.log.Warn("area location differs from controller location",
			"area", code, "areaLocation", loc, "controllerLocation", am.location)
	}
}
