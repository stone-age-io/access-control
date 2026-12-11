package controller

import (
	"context"
	"sync"

	"github.com/stone-age-io/access-control/internal/core"
	"github.com/stone-age-io/access-control/internal/drivers"
	"github.com/stone-age-io/access-control/internal/logger"
	"github.com/stone-age-io/access-control/internal/policykv"
)

// AuxHardware arms and releases the physical I/O for auxiliary points: an output
// relay (returned as a LockDriver the runtime drives) and an input line (whose
// edges a backend routes into the runtime's DoorInput with kind InputAux). The
// mock backend hands back a mock lock and no input edges; the GPIO backend
// resolves logical indices through the model profile. Both drivers.MockHardware
// and the GPIO backend satisfy it.
type AuxHardware interface {
	ArmOutput(code string, relayIndex int) (drivers.LockDriver, error)
	DisarmOutput(code string)
	ArmInput(code string, inputIndex int, invert bool) error
	DisarmInput(code string)
}

// AuxManager keeps the controller's armed auxiliary points in step with policy —
// the sibling of PortalManager for aux inputs/outputs. The desired set is every
// aux record whose controller relation points at this controller's code
// (PolicyStore.AuxInputsForController / AuxOutputsForController). It reconciles on
// every policy change (coalesced, off the watch goroutine): a new/retyped index
// arms or re-arms, a removed/reassigned point disarms. Like PortalManager it boots
// armed for nothing and converges as policy arrives.
type AuxManager struct {
	code     string
	location string
	store    *PolicyStore
	rt       *Runtime
	hw       AuxHardware
	log      *logger.Logger

	dirty  chan struct{}
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Goroutine-confined to the reconcile loop; no lock needed.
	armedInputs  map[string]core.ArmedInput // code -> armed input (index + contact sense)
	armedOutputs map[string]int             // code -> armed relay index
}

// NewAuxManager builds an aux reconciler for the controller with the given code.
func NewAuxManager(code, location string, store *PolicyStore, rt *Runtime, hw AuxHardware, log *logger.Logger) *AuxManager {
	return &AuxManager{
		code:         code,
		location:     location,
		store:        store,
		rt:           rt,
		hw:           hw,
		log:          log.With("component", "aux-manager"),
		dirty:        make(chan struct{}, 1),
		armedInputs:  make(map[string]core.ArmedInput),
		armedOutputs: make(map[string]int),
	}
}

// Notify signals that policy changed. Non-blocking and coalescing; wire it to
// PolicyStore.SetOnChange (alongside the portal manager).
func (am *AuxManager) Notify() {
	select {
	case am.dirty <- struct{}{}:
	default:
	}
}

// Start launches the reconcile loop (reconciles once immediately, then on Notify).
func (am *AuxManager) Start(ctx context.Context) {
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
func (am *AuxManager) Stop() {
	if am.cancel != nil {
		am.cancel()
	}
	am.wg.Wait()
}

// reconcile arms/disarms aux points to match the set bound to this controller
// (see core.Model.AuxSteps). Runs only on the reconcile goroutine, so the armed
// maps need no locking. The steps are worked out under the store's read lock
// and taken after it is released.
func (am *AuxManager) reconcile() {
	var disarmOut, disarmIn []string
	var outs []core.AuxOutputStep
	var ins []core.AuxInputStep
	am.store.View(func(m *core.Model) {
		disarmOut, disarmIn, outs, ins = m.AuxSteps(am.code, am.armedOutputs, am.armedInputs)
	})

	// Disarm anything armed that is no longer desired.
	for _, code := range disarmOut {
		am.log.Info("aux output no longer assigned here; disarming", "code", code)
		am.disarmOutput(code)
	}
	for _, code := range disarmIn {
		am.log.Info("aux input no longer assigned here; disarming", "code", code)
		am.disarmInput(code)
	}

	// Arm new; re-arm any whose wiring changed.
	for _, s := range outs {
		ao := s.Output
		am.warnLocation(ao.Code, ao.Location)
		if s.Rearm != "" {
			am.log.Info("aux output relay changed; re-arming", "code", ao.Code, "from", am.armedOutputs[ao.Code], "to", ao.RelayIndex)
			am.disarmOutput(ao.Code)
		}
		if s.Arm {
			am.armOutput(ao)
		}
	}
	for _, s := range ins {
		ai := s.Input
		am.warnLocation(ai.Code, ai.Location)
		if s.Rearm != "" {
			am.log.Info("aux input wiring changed; re-arming", "code", ai.Code, "fromIndex", am.armedInputs[ai.Code].Index, "toIndex", ai.InputIndex)
			am.disarmInput(ai.Code)
		}
		if s.Arm {
			am.armInput(ai)
		}
	}
}

func (am *AuxManager) warnLocation(code, loc string) {
	if loc != "" && loc != am.location {
		am.log.Warn("aux point location differs from controller location",
			"code", code, "auxLocation", loc, "controllerLocation", am.location)
	}
}

func (am *AuxManager) armOutput(ao policykv.AuxOutput) {
	lock, err := am.hw.ArmOutput(ao.Code, ao.RelayIndex)
	if err != nil {
		am.log.Error("failed to arm aux output; will retry on next policy change", "code", ao.Code, "error", err)
		return
	}
	am.rt.SetAuxOutput(ao.Code, ao.Location, ao.PulseSeconds, lock)
	am.armedOutputs[ao.Code] = ao.RelayIndex
}

func (am *AuxManager) disarmOutput(code string) {
	am.hw.DisarmOutput(code)
	am.rt.DeleteAuxOutput(code)
	delete(am.armedOutputs, code)
}

func (am *AuxManager) armInput(ai policykv.AuxInput) {
	if err := am.hw.ArmInput(ai.Code, ai.InputIndex, ai.Invert()); err != nil {
		am.log.Error("failed to arm aux input; will retry on next policy change", "code", ai.Code, "error", err)
		return
	}
	am.rt.ArmAuxInput(ai.Code, ai.Location)
	am.armedInputs[ai.Code] = core.ArmedInput{Index: ai.InputIndex, Invert: ai.Invert()}
}

func (am *AuxManager) disarmInput(code string) {
	am.hw.DisarmInput(code)
	am.rt.DeleteAuxInput(code)
	delete(am.armedInputs, code)
}
