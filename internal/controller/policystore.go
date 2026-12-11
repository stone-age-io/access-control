// Package controller is the edge runtime: it watches the policy KV keyspace
// into in-memory maps (PolicyStore), decides credential presentations locally
// with the pure policy.Decide, drives reader/lock hardware, and emits events.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stone-age-io/access-control/internal/core"
	"github.com/stone-age-io/access-control/internal/logger"
	"github.com/stone-age-io/access-control/internal/metrics"
	"github.com/stone-age-io/access-control/internal/policy"
	"github.com/stone-age-io/access-control/internal/policykv"
)

// KV watch re-establishment backoff bounds. Vars (not consts) so tests can
// shorten them.
var (
	kvWatchRetryBaseDelay = 500 * time.Millisecond
	kvWatchRetryMaxDelay  = 30 * time.Second
)

func nextKVWatchBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > kvWatchRetryMaxDelay {
		return kvWatchRetryMaxDelay
	}
	return d
}

// Binding is a portal's hardware binding. It lives in core with the rest of the
// policy model; the alias keeps this package's callers unchanged.
type Binding = core.Binding

// PolicyStore holds the whole-org policy graph in plain maps behind an RWMutex
// and keeps it in sync with the ACC_POLICY KV bucket. Door-tap rates are low,
// so a read lock on the decision path is cheaper and simpler than lock-free
// snapshotting. Eventual consistency is fail-safe: an unknown credential, a
// user referencing a not-yet-synced role, or no policy at all all deny.
// KVBinder binds a KV bucket handle on demand. The controller passes one to the
// PolicyStore (and StatusWriter) so the bind is retried lazily inside the
// watch/drain loop rather than done fatally at boot — the key to surviving a
// reboot with NATS unreachable.
type KVBinder func(context.Context) (jetstream.KeyValue, error)

type PolicyStore struct {
	bindKV KVBinder           // binds the policy KV bucket on demand (retried in the watch loop)
	kv     jetstream.KeyValue // bound handle; nil until the first successful bind
	log    *logger.Logger
	m      *metrics.Metrics

	mu    sync.RWMutex
	model *core.Model // the policy graph and its rules; guarded by mu

	onChange func() // fired (off the lock) after each applied change and each sync

	cache         *PolicyCache // local snapshots written after a live sync (nil = none)
	fromCache     bool         // booted from the on-disk cache, no live sync yet (guarded by mu)
	cacheSyncedAt time.Time    // freshness time of the loaded cache, for diagnostics (guarded by mu)

	ready     chan struct{}
	readyOnce sync.Once
	wg        sync.WaitGroup

	watcherMu  sync.Mutex
	watcher    jetstream.KeyWatcher
	cancel     context.CancelFunc
	newWatcher func(context.Context) (jetstream.KeyWatcher, error)
	watchOnce  sync.Once
	watchErr   error
}

// NewPolicyStore creates a store that binds the policy KV bucket via bindKV. The
// bind is deferred to the watch loop (and retried there), so construction never
// touches NATS — a controller can build its store, seed it from the offline
// cache, and start deciding before NATS is reachable.
func NewPolicyStore(bindKV KVBinder, log *logger.Logger, m *metrics.Metrics) *PolicyStore {
	return &PolicyStore{
		bindKV: bindKV,
		log:    log.With("component", "policystore"),
		m:      m,
		model:  core.NewModel(),
		ready:  make(chan struct{}),
	}
}

// View runs fn with the model under the read lock, for a step of the runtime's
// core state that reads policy (a tap, a commanded grant). fn must not call
// back into the store: the lock is not reentrant. The runtime holds its own
// lock around View, never the other way round.
func (s *PolicyStore) View(fn func(m *core.Model)) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	fn(s.model)
}

// The questions the runtime and the reconcilers ask of policy. Each is the
// core.Model method of the same name, under the read lock; see there for the
// rules.

// Decide decides a tap. Effective posture is supplied by the caller (standing
// value, possibly overridden by a runtime command).
func (s *PolicyStore) Decide(posture, cred, portal string, atUTC time.Time) policy.Decision {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.Decide(posture, cred, portal, atUTC)
}

// ResolvePosture computes a portal's effective posture, its source, and whether
// it is determinate.
func (s *PolicyStore) ResolvePosture(portal, override string, atUTC time.Time) (posture, source string, resolved bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.ResolvePosture(portal, override, atUTC)
}

// ResolveArmState computes an area's effective arm-state, its source, and
// whether it is determinate.
func (s *PolicyStore) ResolveArmState(areaCode string, atUTC time.Time) (armed bool, source string, resolved bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.ResolveArmState(areaCode, atUTC)
}

// FAISuppress reports whether a location suppresses alarms while its fire input
// is active.
func (s *PolicyStore) FAISuppress(location string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.FAISuppress(location)
}

// Area returns a copy of the area and whether it is known.
func (s *PolicyStore) Area(code string) (policykv.Area, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.Area(code)
}

// AreasForController returns the areas this controller participates in.
func (s *PolicyStore) AreasForController(controllerCode string) []policykv.Area {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.AreasForController(controllerCode)
}

// AreaControllers returns the sorted controller codes with a member point in
// the area.
func (s *PolicyStore) AreaControllers(areaCode string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.AreaControllers(areaCode)
}

// AuxInputMeta returns an aux input's area code and point type.
func (s *PolicyStore) AuxInputMeta(code string) (area, pointType string, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.AuxInputMeta(code)
}

// Portal returns a copy of the portal and whether it is known.
func (s *PolicyStore) Portal(code string) (policy.Portal, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.Portal(code)
}

// PortalsForController returns the portals bound to the given controller code.
func (s *PolicyStore) PortalsForController(controllerCode string) []policy.Portal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.PortalsForController(controllerCode)
}

// Binding returns a portal's hardware binding and whether it is known.
func (s *PolicyStore) Binding(code string) (Binding, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.Binding(code)
}

// Controller returns a controller record and whether it is known.
func (s *PolicyStore) Controller(code string) (policykv.Controller, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.Controller(code)
}

// AuxInputsForController returns the aux inputs bound to the given controller code.
func (s *PolicyStore) AuxInputsForController(controllerCode string) []policykv.AuxInput {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.AuxInputsForController(controllerCode)
}

// AuxOutputsForController returns the aux outputs bound to the given controller code.
func (s *PolicyStore) AuxOutputsForController(controllerCode string) []policykv.AuxOutput {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.AuxOutputsForController(controllerCode)
}

// AuxOutput returns an aux output record and whether it is known.
func (s *PolicyStore) AuxOutput(code string) (policykv.AuxOutput, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.AuxOutput(code)
}

// SetOnChange registers a callback fired (off the store lock) after each applied
// KV change and after each sync-complete sentinel — including the re-sync that
// follows a reconnect, since WatchAll re-delivers every key. The portal
// reconciler uses it to keep its armed set in step with policy. Must be called
// before Watch (the callback is read from the watcher goroutine).
func (s *PolicyStore) SetOnChange(fn func()) { s.onChange = fn }

// SetCache attaches the local snapshot writer (nil = none, the default). Must be
// called before LoadCache and Watch.
func (s *PolicyStore) SetCache(c *PolicyCache) { s.cache = c }

// LoadCache seeds the policy graph from the on-disk snapshot written by a previous
// run, so a controller that boots with NATS unreachable (leaf node down, or no
// network) decides on its last-known config instead of default-denying. It is
// fail-secure: a missing, unreadable, or corrupt cache — or one older than maxAge
// — loads nothing and the box keeps today's default-deny-until-sync boot. Live KV
// always wins: the watcher overwrites these entries the moment a sync lands.
//
// Must be called after SetCache and before Watch: it replays entries through apply
// single-threaded, before the watcher goroutine runs. Returns whether it loaded,
// plus the cache's freshness time and age for logging.
func (s *PolicyStore) LoadCache(maxAge time.Duration) (loaded bool, syncedAt time.Time, age time.Duration) {
	if s.cache == nil || s.cache.path == "" {
		return false, time.Time{}, 0
	}
	snap, ok, err := s.cache.load()
	if err != nil {
		s.log.Error("policy cache unreadable; booting default-deny", "error", err)
		return false, time.Time{}, 0
	}
	if !ok {
		s.log.Info("no policy cache on disk; booting default-deny until sync")
		return false, time.Time{}, 0
	}
	age = time.Since(snap.SyncedAt)
	if age > maxAge {
		s.log.Warn("policy cache too stale; refusing it (fail-secure default-deny)",
			"age", age.Round(time.Second), "maxAge", maxAge, "syncedAt", snap.SyncedAt)
		return false, snap.SyncedAt, age
	}

	// apply takes s.mu per call, so replay without holding it (boot is single-threaded).
	n := 0
	for key, val := range snap.Entries {
		if s.apply(key, []byte(val)) {
			n++
		}
	}
	s.mu.Lock()
	s.fromCache = true
	s.cacheSyncedAt = snap.SyncedAt
	s.mu.Unlock()
	s.log.Info("loaded policy from offline cache; operating on last-known config until sync",
		"entries", n, "age", age.Round(time.Second), "syncedAt", snap.SyncedAt)
	return true, snap.SyncedAt, age
}

// LoadLocal seeds the store from disk at boot, before Watch: the full offline
// cache when one is enabled and loads, else the bindings snapshot, never both (the
// bindings records would overwrite the cached portals with posture ""). It reports
// which one loaded: "cache", "bindings", or "" for neither (default-deny, nothing
// armed until policy syncs).
func (s *PolicyStore) LoadLocal(maxAge time.Duration) string {
	if loaded, _, _ := s.LoadCache(maxAge); loaded {
		return "cache"
	}
	if s.cache != nil && s.cache.bindingsPath != "" && s.loadBindings(s.cache.bindingsPath) > 0 {
		return "bindings"
	}
	return ""
}

// loadBindings seeds the store from the bindings snapshot (see portalBinding) when
// there is no full cache to boot from, so the portal manager arms this box's
// portals before policy arrives: hardware at its idle level, which is a locked
// maglock and an unpowered strike. Each entry is reduced again on load, so a
// hand-edited file cannot slip a posture in, and only portal keys are read. It
// does NOT count as policy: fromCache stays false, every bound portal resolves to
// posture "" (each tap denies deny_point_disabled), and the runtime refuses
// lock commands until a live sync. A missing or corrupt file loads nothing, which
// is the old boot. Returns the number of portals loaded.
//
// Must be called before Watch, like LoadCache.
func (s *PolicyStore) loadBindings(path string) int {
	snap, ok, err := readSnapshot(path)
	if err != nil {
		s.log.Error("bindings snapshot unreadable; arming nothing until policy syncs", "path", path, "error", err)
		return 0
	}
	if !ok {
		s.log.Info("no bindings snapshot on disk; arming nothing until policy syncs", "path", path)
		return 0
	}
	n := 0
	for key, val := range snap.Entries {
		if !strings.HasPrefix(key, policykv.PrefixPortal) {
			continue
		}
		b, ok := reducePortal(val)
		if !ok {
			continue
		}
		raw, err := json.Marshal(b)
		if err != nil {
			continue
		}
		if s.apply(key, raw) {
			n++
		}
	}
	s.log.Info("loaded bindings snapshot; arming portals locked, denying everything until policy syncs",
		"portals", n, "syncedAt", snap.SyncedAt)
	return n
}

// SyncStatus reports the store's policy-source state for the diagnostics page:
//
//	"synced"  — a live KV sync completed this session (authoritative)
//	"cached"  — booted from the offline cache; no live sync yet (degraded/offline)
//	"loading" — no policy yet (the default-deny boot window)
//
// syncedAt is the loaded cache's freshness time, meaningful only in the "cached"
// state.
func (s *PolicyStore) SyncStatus() (state string, syncedAt time.Time) {
	if s.Ready() {
		return "synced", time.Time{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.fromCache {
		return "cached", s.cacheSyncedAt
	}
	return "loading", time.Time{}
}

// notifyChange invokes the onChange callback if one is registered. Callers must
// hold no store lock (the callback reads store state).
func (s *PolicyStore) notifyChange() {
	if s.onChange != nil {
		s.onChange()
	}
}

// Watch starts the KV watcher (once). It returns immediately and never fails on a
// missing connection: the watcher runs in a goroutine that binds the bucket and
// subscribes with retry, and self-heals across connection loss. A controller that
// boots with NATS unreachable simply keeps retrying here while deciding on its
// cached config. Call WaitReady to block until the first sync completes.
func (s *PolicyStore) Watch(parent context.Context) error {
	s.watchOnce.Do(func() {
		watchCtx, cancel := context.WithCancel(parent)
		s.newWatcher = func(c context.Context) (jetstream.KeyWatcher, error) {
			// Bind the bucket lazily on first use, caching the handle. Accessed only
			// from the watch goroutine (and this initial call, before it starts), so
			// no lock is needed.
			if s.kv == nil {
				kv, err := s.bindKV(c)
				if err != nil {
					return nil, err
				}
				s.kv = kv
				s.log.Info("policy KV bucket bound")
			}
			return s.kv.WatchAll(c)
		}

		s.watcherMu.Lock()
		s.cancel = cancel
		s.watcherMu.Unlock()

		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.runWatch(watchCtx)
		}()
		s.log.Info("policy KV watcher starting")
	})
	return s.watchErr
}

// WaitReady blocks until the initial KV sync completes (nil sentinel) or the
// context is cancelled. The controller blocks on this before arming the reader
// so it default-denies until policy has loaded.
func (s *PolicyStore) WaitReady(ctx context.Context) error {
	select {
	case <-s.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Ready reports, without blocking, whether the initial KV sync has completed —
// i.e. whether the controller is past its boot default-deny window. The
// diagnostics page uses it to show "synced" vs "default-deny (policy not yet
// loaded)".
func (s *PolicyStore) Ready() bool {
	select {
	case <-s.ready:
		return true
	default:
		return false
	}
}

// Counts returns the number of records loaded per kind, under one read lock. It
// feeds the diagnostics page ("what actually synced to this box") and is not on
// any hot path.
func (s *PolicyStore) Counts() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.model.Counts()
}

// Resync forces the watcher to re-establish. A NATS reconnect can leave the
// watcher's server-side consumer stale without closing its Updates() channel;
// stopping the current watcher closes that channel, and runWatch then re-creates
// it (WatchAll re-delivers every key, refreshing the maps). Wire this to the
// NATS reconnect handler. Safe no-op before Watch has started.
func (s *PolicyStore) Resync() {
	s.watcherMu.Lock()
	w := s.watcher
	s.watcherMu.Unlock()
	if w == nil {
		return
	}
	s.m.SetKVWatchState(false)
	if err := w.Stop(); err != nil {
		s.log.Warn("resync: failed to stop watcher", "error", err)
	}
}

// Stop stops the watcher and waits for the goroutine to exit.
func (s *PolicyStore) Stop() {
	s.watcherMu.Lock()
	watcher, cancel := s.watcher, s.cancel
	s.watcherMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if watcher != nil {
		if err := watcher.Stop(); err != nil {
			s.log.Error("failed to stop policy KV watcher", "error", err)
		}
	}
	s.wg.Wait()
}

// runWatch establishes the watcher (retrying until NATS is reachable), consumes
// its updates, and re-establishes across unexpected closures. WatchAll re-delivers
// the current value/delete marker for every key on each (re)subscribe, so every
// (re)establish performs a full re-sync. Returns only on context cancellation.
func (s *PolicyStore) runWatch(ctx context.Context) {
	for {
		watcher := s.establish(ctx)
		if watcher == nil {
			return // context cancelled while establishing
		}
		s.watcherMu.Lock()
		s.watcher = watcher
		s.watcherMu.Unlock()
		s.log.Info("policy KV watcher established")

		if s.consumeUpdates(ctx, watcher) {
			return // clean shutdown
		}
		if ctx.Err() != nil {
			return
		}
		s.m.SetKVWatchState(false)
		s.log.Error("policy KV watcher channel closed unexpectedly; re-establishing")
	}
}

// establish creates a watcher (binding the bucket on first use), retrying with
// capped exponential backoff until it succeeds or the context is cancelled. The
// first attempt is immediate; a boot with NATS unreachable just keeps retrying
// here. Returns nil only on context cancellation.
func (s *PolicyStore) establish(ctx context.Context) jetstream.KeyWatcher {
	backoff := kvWatchRetryBaseDelay
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}
			backoff = nextKVWatchBackoff(backoff)
		}
		if ctx.Err() != nil {
			return nil
		}
		watcher, err := s.newWatcher(ctx)
		if err == nil {
			return watcher
		}
		s.log.Warn("policy KV watcher not established (NATS may be unreachable); will retry",
			"retryIn", backoff, "error", err)
	}
}

// consumeUpdates reads from the watcher until its Updates() channel closes.
// Returns true to terminate permanently (context cancelled), false to signal
// the caller to re-establish.
func (s *PolicyStore) consumeUpdates(ctx context.Context, watcher jetstream.KeyWatcher) bool {
	for {
		select {
		case <-ctx.Done():
			return true
		case entry, ok := <-watcher.Updates():
			if !ok {
				// Closed channel yields (nil,false) forever — stop reading it.
				if ctx.Err() != nil {
					s.log.Debug("policy KV watcher stopped")
					return true
				}
				return false
			}
			if entry == nil {
				// Sync complete: all current keys (re)delivered. Fires on boot and
				// again after every reconnect re-sync, so the reconciler reconverges.
				s.readyOnce.Do(func() { close(s.ready) })
				s.m.SetKVWatchState(true)
				if s.cache != nil {
					s.cache.markSynced(time.Now()) // a complete, consistent view: safe to persist + stamp fresh
				}
				s.mu.Lock()
				s.fromCache = false // a live sync has now superseded any cache-boot state
				s.mu.Unlock()
				s.log.Info("policy KV sync complete")
				s.notifyChange()
				continue
			}

			switch entry.Operation() {
			case jetstream.KeyValuePut:
				// Mirror to the offline cache only what actually applied — never a value
				// we rejected as malformed.
				if s.apply(entry.Key(), entry.Value()) && s.cache != nil {
					s.cache.put(entry.Key(), entry.Value())
				}
				s.notifyChange()
			case jetstream.KeyValueDelete, jetstream.KeyValuePurge:
				s.remove(entry.Key())
				if s.cache != nil {
					s.cache.delete(entry.Key())
				}
				s.notifyChange()
			}
		}
	}
}

// apply parses one KV record into the model under the write lock. A parse error
// keeps the previous value for that key (fail-safe). Returns true when the record
// was applied — the caller uses this to mirror only genuinely-applied entries
// into the offline cache. It takes s.mu itself, so callers (the watch loop and
// the cache-replay boot path) must NOT hold it.
func (s *PolicyStore) apply(key string, value []byte) bool {
	s.mu.Lock()
	applied, err := s.model.Apply(key, value)
	s.mu.Unlock()
	switch {
	case errors.Is(err, core.ErrUnknownKey):
		s.log.Warn("policystore: "+err.Error(), "key", key)
	case err != nil:
		s.log.Error("policystore: "+err.Error(), "key", key)
	}
	if applied {
		s.m.IncKVApply("put")
	}
	return applied
}

// remove deletes one KV record from the model under the write lock.
func (s *PolicyStore) remove(key string) {
	s.mu.Lock()
	known, err := s.model.Remove(key)
	s.mu.Unlock()
	if !known {
		s.log.Warn("policystore: unknown key prefix on delete, ignoring", "key", key)
		return
	}
	if err != nil {
		// The map never fails; a log store that is full does, and the record stays.
		s.log.Error("policystore: delete failed, record kept", "key", key, "error", err)
		return
	}
	s.m.IncKVApply("delete")
}
