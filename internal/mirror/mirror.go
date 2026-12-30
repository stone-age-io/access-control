// Package mirror publishes the PocketBase policy graph into NATS KV, one key
// per record. It binds PocketBase record-change hooks: each create/update
// writes the record's KV key; each delete removes it. Relations are resolved to
// stable codes when marshaling, per the policykv contract.
//
// This is deliberately dumb: one record in, one key out. No aggregation, no
// whole-policy rebuild, no debounce — a 5k-row CSV import is 5k independent
// puts, and a single revocation is one small key write.
//
// The one piece of cleverness is idempotence: a put whose payload matches what KV
// already holds is skipped, because it would wake every controller's watch to say
// nothing. See Publisher.unchanged.
package mirror

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stone-age-io/access-control/internal/logger"
	"github.com/stone-age-io/access-control/internal/metrics"
	"github.com/stone-age-io/access-control/internal/policykv"
	"golang.org/x/sync/errgroup"
)

const opTimeout = 5 * time.Second

// resyncTimeout bounds one background SyncAll, matching accessd's boot budget.
const resyncTimeout = 2 * time.Minute

// syncConcurrency bounds the parallel KV puts during SyncAll. Each put is one
// network round trip, so a serial sync costs one RTT per record (minutes over a
// high-latency link at scale); fanning out turns that into a handful of rounds.
// The bound keeps in-flight writes well under the server's comfort — 32 is
// conservative for a high-latency link.
const syncConcurrency = 32

// mirroredCollections are the policy collections whose changes are mirrored to
// KV. The events collection is written by the audit consumer, not mirrored.
var mirroredCollections = []string{
	"locations", "schedules", "controllers", "portals", "access_groups",
	"roles", "cardholders", "credentials", "holidays",
	"aux_input", "aux_output", "areas",
}

// Publisher writes policy records to the KV bucket.
type Publisher struct {
	app core.App
	kv  jetstream.KeyValue
	log *logger.Logger
	m   *metrics.Metrics

	// Resync coalescing: at most one background SyncAll runs at a time, and a
	// request that arrives during it schedules exactly one more.
	syncMu  sync.Mutex
	syncing bool
	again   bool
	syncWG  sync.WaitGroup // tests wait on a background resync
}

// Register wires the record hooks on the given PocketBase app and returns the
// Publisher (call SyncAll once after registering to reconcile existing data).
// The kv handle is the ACC_POLICY bucket. Errors writing to KV are logged (and
// counted) but do not fail the PocketBase operation — these are after-commit
// hooks, so the record is already persisted. A failed write is repaired by the
// next change to that record, or by Resync (wired to the NATS reconnect).
func Register(app core.App, kv jetstream.KeyValue, log *logger.Logger, m *metrics.Metrics) *Publisher {
	p := &Publisher{app: app, kv: kv, log: log.With("component", "mirror"), m: m}
	app.OnRecordAfterCreateSuccess(mirroredCollections...).BindFunc(p.onCreate)
	app.OnRecordAfterUpdateSuccess(mirroredCollections...).BindFunc(p.onUpdate)
	app.OnRecordAfterDeleteSuccess(mirroredCollections...).BindFunc(p.onDelete)
	return p
}

// SyncAll reconciles the whole KV bucket against PocketBase: it publishes every
// current policy record and prunes any KV key with no backing record. This
// covers records seeded by migrations (which predate the hooks) and any changes
// made while accessd was down — notably credential deletes, which must not
// linger in KV. Idempotent: a key already holding its payload is not re-put (so
// a sync that finds nothing to repair wakes no controller), and missing keys
// delete cleanly.
func (p *Publisher) SyncAll(ctx context.Context, app core.App) error {
	// Build every (key, value) pair serially from local SQLite first — that work is
	// fast and keeps DB access single-threaded. expected is the set of keys we intend
	// to hold, populated here (not after a successful put) so a transient put failure
	// below never makes a live key look stale and get pruned.
	type pair struct {
		key string
		val []byte
	}
	var pairs []pair
	expected := make(map[string]struct{})
	for _, col := range mirroredCollections {
		recs, err := app.FindAllRecords(col)
		if err != nil {
			return fmt.Errorf("mirror sync: list %s: %w", col, err)
		}
		for _, r := range recs {
			key, val, err := keyAndValue(app, r)
			if err != nil {
				p.log.Error("mirror sync: build failed", "collection", col, "id", r.Id, "error", err)
				continue
			}
			pairs = append(pairs, pair{key: key, val: val})
			expected[key] = struct{}{}
		}
	}

	// Fan out only the network-bound puts, bounded by syncConcurrency. One bad key
	// logs and is skipped (return nil), never aborting the whole sync.
	var published, unchanged atomic.Int64
	var g errgroup.Group
	g.SetLimit(syncConcurrency)
	for _, pr := range pairs {
		g.Go(func() error {
			if p.unchanged(ctx, pr.key, pr.val) {
				unchanged.Add(1)
				return nil
			}
			if _, err := p.kv.Put(ctx, pr.key, pr.val); err != nil {
				p.log.Error("mirror sync: put failed", "key", pr.key, "error", err)
				return nil
			}
			p.m.IncKVApply("put")
			published.Add(1)
			return nil
		})
	}
	_ = g.Wait()

	pruned := 0
	keys, err := p.kv.Keys(ctx)
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		p.log.Error("mirror sync: list KV keys failed", "error", err)
	} else {
		for _, key := range keys {
			if _, ok := expected[key]; ok {
				continue
			}
			p.del(key) // stale: no backing record
			pruned++
		}
	}

	p.log.Info("policy KV sync complete",
		"published", published.Load(), "unchanged", unchanged.Load(), "pruned", pruned)
	return nil
}

// Resync runs SyncAll again in the background. Wire it to the NATS reconnect
// handler: a record edited while NATS was down failed its KV write after the
// commit, and nothing else retries it — so a credential revoked during an outage
// would keep opening doors at the edge until the next accessd restart. Calls
// coalesce, so a flapping link runs at most one sync plus one queued.
func (p *Publisher) Resync() {
	p.syncMu.Lock()
	if p.syncing {
		p.again = true
		p.syncMu.Unlock()
		return
	}
	p.syncing = true
	p.syncWG.Add(1)
	p.syncMu.Unlock()

	go func() {
		defer p.syncWG.Done()
		for {
			ctx, cancel := context.WithTimeout(context.Background(), resyncTimeout)
			if err := p.SyncAll(ctx, p.app); err != nil {
				p.log.Error("mirror resync failed", "error", err)
			}
			cancel()
			p.syncMu.Lock()
			if !p.again {
				p.syncing = false
				p.syncMu.Unlock()
				return
			}
			p.again = false
			p.syncMu.Unlock()
		}
	}()
}

func (p *Publisher) onCreate(e *core.RecordEvent) error {
	p.publish(e.App, e.Record)
	return e.Next()
}

func (p *Publisher) onUpdate(e *core.RecordEvent) error {
	// If the natural key changed (a rename), drop the stale key first.
	if orig := e.Record.Original(); orig != nil {
		if oldKey, err := recordKey(orig); err == nil {
			if newKey, err := recordKey(e.Record); err == nil && oldKey != newKey {
				p.del(oldKey)
			}
		}
	}
	p.publish(e.App, e.Record)
	return e.Next()
}

func (p *Publisher) onDelete(e *core.RecordEvent) error {
	if key, err := recordKey(e.Record); err == nil {
		p.del(key)
	} else {
		p.log.Error("mirror delete: bad key", "collection", e.Record.Collection().Name, "id", e.Record.Id, "error", err)
	}
	return e.Next()
}

func (p *Publisher) publish(app core.App, r *core.Record) {
	key, val, err := keyAndValue(app, r)
	if err != nil {
		p.log.Error("mirror publish: build failed",
			"collection", r.Collection().Name, "id", r.Id, "error", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	if p.unchanged(ctx, key, val) {
		p.log.Debug("mirror publish: payload unchanged, skipping put", "key", key)
		return
	}
	if _, err := p.kv.Put(ctx, key, val); err != nil {
		p.log.Error("mirror publish: KV put failed", "key", key, "error", err)
		return
	}
	p.m.IncKVApply("put")
	p.log.Debug("mirrored record", "key", key)
}

// unchanged reports whether the KV already holds exactly this payload for this key, so
// publish can skip a put that would say nothing new.
//
// # Why this matters at the edge
//
// A KV put bumps the key's revision and delivers a watch update whether or not the
// bytes differ. Every controller's PolicyStore then parses the value, fires
// SetOnChange, and drives a PortalManager plus AreaManager reconcile. So a record edit
// that changes nothing the edge can see still costs a fleet-wide reconcile — and most
// edits to a policy record are exactly that, because the mirrored wire shape is a
// narrow projection of the row. `policykv.User` is three fields out of a cardholder's
// dozen; `floorplan_position`, `notify_on_alarm`, `name` and every auth field are all
// invisible to it.
//
// It became load-bearing when `cardholders` became an auth collection: PocketBase
// writes the record itself during some auth flows (a first OTP sign-in flips
// `verified`), which would otherwise make people signing in to look at their badge a
// source of policy churn on every controller in the estate.
//
// Comparing the MARSHALED payload rather than the record is what makes this safe: it
// is the exact byte string that would be written, so "unchanged" cannot mean anything
// other than "the edge would see no difference".
//
// Fail-safe in the direction of publishing: any error reading the current value —
// missing key, transport failure — returns false, so the put goes ahead. A redundant
// put is a wasted reconcile; a skipped necessary one is a stale policy at the door.
func (p *Publisher) unchanged(ctx context.Context, key string, val []byte) bool {
	entry, err := p.kv.Get(ctx, key)
	if err != nil {
		return false
	}
	return bytes.Equal(entry.Value(), val)
}

func (p *Publisher) del(key string) {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	if err := p.kv.Delete(ctx, key); err != nil && !errors.Is(err, jetstream.ErrKeyNotFound) {
		p.log.Error("mirror delete: KV delete failed", "key", key, "error", err)
		return
	}
	p.m.IncKVApply("delete")
	p.log.Debug("removed mirrored record", "key", key)
}

// recordKey derives the KV key from a record's natural key. Cheap: it touches
// only the natural-key field, so it is safe to call on Original() for renames.
func recordKey(r *core.Record) (string, error) {
	switch name := r.Collection().Name; name {
	case "locations":
		return naturalKey(policykv.PrefixLocation, r.GetString("code"))
	case "schedules":
		return naturalKey(policykv.PrefixSched, r.GetString("code"))
	case "portals":
		return naturalKey(policykv.PrefixPortal, r.GetString("code"))
	case "controllers":
		return naturalKey(policykv.PrefixController, r.GetString("code"))
	case "access_groups":
		return naturalKey(policykv.PrefixGroup, r.GetString("code"))
	case "roles":
		return naturalKey(policykv.PrefixRole, r.GetString("code"))
	case "cardholders":
		return naturalKey(policykv.PrefixUser, r.GetString("code"))
	case "credentials":
		return naturalKey(policykv.PrefixCred, r.GetString("value"))
	case "holidays":
		return naturalKey(policykv.PrefixHoliday, r.Id)
	case "aux_input":
		return naturalKey(policykv.PrefixAuxInput, r.GetString("code"))
	case "aux_output":
		return naturalKey(policykv.PrefixAuxOutput, r.GetString("code"))
	case "areas":
		return naturalKey(policykv.PrefixArea, r.GetString("code"))
	default:
		return "", fmt.Errorf("not a mirrored collection: %s", name)
	}
}

func naturalKey(prefix, key string) (string, error) {
	if key == "" {
		return "", fmt.Errorf("empty natural key for prefix %q", prefix)
	}
	return prefix + key, nil
}

// keyAndValue builds both the KV key and the marshaled policykv value, resolving
// relations to codes.
func keyAndValue(app core.App, r *core.Record) (string, []byte, error) {
	key, err := recordKey(r)
	if err != nil {
		return "", nil, err
	}

	var payload any
	switch r.Collection().Name {
	case "locations":
		if err := validToken("location code", r.GetString("code")); err != nil {
			return "", nil, err
		}
		payload = policykv.Location{
			Code:             r.GetString("code"),
			Name:             r.GetString("name"),
			Timezone:         r.GetString("timezone"),
			FAISuppress:      r.GetBool("fai_suppress"),
			HolidayCalendars: resolveCodes(app, "holiday_calendars", r.GetStringSlice("holiday_calendars")),
		}
	case "schedules":
		payload = policykv.Schedule{
			Code:    r.GetString("code"),
			Windows: parseWindows(r),
			// Stored inverted (default observe): see 1750000003_holidays.go.
			ObserveHolidays: !r.GetBool("ignore_holidays"),
		}
	case "portals":
		if err := validToken("portal code", r.GetString("code")); err != nil {
			return "", nil, err
		}
		if err := validToken("portal type", r.GetString("type")); err != nil {
			return "", nil, err
		}
		posture := r.GetString("posture")
		if posture == "" {
			posture = "secure" // standing default
		}
		// Scheduled posture is both-or-neither: an auto_posture with no
		// auto_schedule (or a schedule that doesn't resolve) is incomplete
		// automation, so drop both (fail-safe: the portal keeps its standing posture).
		autoPosture := r.GetString("auto_posture")
		autoSchedule := resolveCode(app, "schedules", r.GetString("auto_schedule"))
		if autoPosture == "" || autoSchedule == "" {
			autoPosture, autoSchedule = "", ""
		}
		payload = policykv.Portal{
			Code:            r.GetString("code"),
			Type:            r.GetString("type"),
			Location:        resolveCode(app, "locations", r.GetString("location")),
			Posture:         posture,
			PulseSeconds:    r.GetInt("pulse_seconds"),
			AutoPosture:     autoPosture,
			AutoSchedule:    autoSchedule,
			Controller:      resolveCode(app, "controllers", r.GetString("controller")),
			LockRelay:       r.GetInt("lock_relay"),
			DpsInput:        r.GetInt("dps_input"),
			RexInput:        r.GetInt("rex_input"),
			HeldOpenSeconds: r.GetInt("held_open_seconds"),
			ReaderAddress:   r.GetInt("reader_address"),
			DpsContact:      r.GetString("dps_contact"),
			RexContact:      r.GetString("rex_contact"),
			LockType:        r.GetString("lock_type"),
			RexUnlock:       r.GetBool("rex_unlock"),
			Area:            resolveCode(app, "areas", r.GetString("area")),
			DisarmOnGrant:   r.GetBool("disarm_on_grant"),
		}
	case "controllers":
		if err := validToken("controller code", r.GetString("code")); err != nil {
			return "", nil, err
		}
		payload = policykv.Controller{
			Code:     r.GetString("code"),
			Name:     r.GetString("name"),
			Location: resolveCode(app, "locations", r.GetString("location")),
			Model:    r.GetString("model"),
		}
	case "access_groups":
		payload = policykv.AccessGroup{
			Code:     r.GetString("code"),
			Portals:  resolveCodes(app, "portals", r.GetStringSlice("portals")),
			Schedule: resolveCode(app, "schedules", r.GetString("schedule")),
			// Areas and aux outputs are targets exactly as portals are (1750000037).
			// area_rights is carried verbatim: it is a fixed two-value vocabulary, not
			// a relation, so there is nothing to resolve — and an empty list means
			// "neither", which is the fail-closed reading the deciders apply.
			Areas:      resolveCodes(app, "areas", r.GetStringSlice("areas")),
			AuxOutputs: resolveCodes(app, "aux_output", r.GetStringSlice("aux_outputs")),
			AreaRights: r.GetStringSlice("area_rights"),
		}
	case "roles":
		payload = policykv.Role{
			Code:   r.GetString("code"),
			Groups: resolveCodes(app, "access_groups", r.GetStringSlice("access_groups")),
		}
	case "cardholders":
		payload = policykv.User{
			Code:   r.GetString("code"),
			Status: defaultStr(r.GetString("status"), "active"),
			Roles:  resolveCodes(app, "roles", r.GetStringSlice("roles")),
		}
	case "credentials":
		if err := validKey("credential value", r.GetString("value")); err != nil {
			return "", nil, err
		}
		payload = policykv.Credential{
			Value:      r.GetString("value"),
			UserCode:   resolveCode(app, "cardholders", r.GetString("user")),
			Status:     defaultStr(r.GetString("status"), "active"),
			ValidFrom:  dateRFC3339(r, "valid_from"),
			ValidUntil: dateRFC3339(r, "valid_until"),
		}
	case "holidays":
		payload = policykv.Holiday{
			Calendar:  resolveCode(app, "holiday_calendars", r.GetString("calendar")),
			Date:      dateOnly(r, "date"),
			Recurring: r.GetBool("recurring"),
		}
	case "aux_input":
		if err := validToken("aux input code", r.GetString("code")); err != nil {
			return "", nil, err
		}
		payload = policykv.AuxInput{
			Code:       r.GetString("code"),
			Location:   resolveCode(app, "locations", r.GetString("location")),
			Controller: resolveCode(app, "controllers", r.GetString("controller")),
			InputIndex: r.GetInt("input_index"),
			Contact:    r.GetString("contact"),
			Area:       resolveCode(app, "areas", r.GetString("area")),
			PointType:  r.GetString("point_type"),
		}
	case "aux_output":
		if err := validToken("aux output code", r.GetString("code")); err != nil {
			return "", nil, err
		}
		payload = policykv.AuxOutput{
			Code:         r.GetString("code"),
			Location:     resolveCode(app, "locations", r.GetString("location")),
			Controller:   resolveCode(app, "controllers", r.GetString("controller")),
			RelayIndex:   r.GetInt("relay_index"),
			PulseSeconds: r.GetInt("pulse_seconds"),
		}
	case "areas":
		if err := validToken("area code", r.GetString("code")); err != nil {
			return "", nil, err
		}
		// Scheduled arm-state is both-or-neither (clone the portal auto_posture
		// logic): an auto_arm with no resolvable auto_schedule is incomplete
		// automation, so drop both — the area keeps its standing arm (fail-safe).
		autoArm := r.GetString("auto_arm")
		autoSchedule := resolveCode(app, "schedules", r.GetString("auto_schedule"))
		if autoArm == "" || autoSchedule == "" {
			autoArm, autoSchedule = "", ""
		}
		payload = policykv.Area{
			Code:         r.GetString("code"),
			Name:         r.GetString("name"),
			Location:     resolveCode(app, "locations", r.GetString("location")),
			Arm:          r.GetString("arm"),
			ArmOverride:  r.GetString("arm_override"),
			AutoArm:      autoArm,
			AutoSchedule: autoSchedule,
		}
	default:
		return "", nil, fmt.Errorf("not a mirrored collection: %s", r.Collection().Name)
	}

	val, err := json.Marshal(payload)
	if err != nil {
		return "", nil, fmt.Errorf("marshal %s: %w", key, err)
	}
	return key, val, nil
}

// parseWindows reads the JSON `windows` field into the wire shape. Marshaling
// then unmarshaling normalizes whatever concrete type PocketBase returns.
func parseWindows(r *core.Record) []policykv.Window {
	raw, err := json.Marshal(r.Get("windows"))
	if err != nil {
		return nil
	}
	var windows []policykv.Window
	_ = json.Unmarshal(raw, &windows)
	return windows
}

// resolveCode returns the `code` of a related record by id, or "" if the id is
// empty or unresolvable (fail-safe: a dangling reference simply won't grant).
func resolveCode(app core.App, collection, id string) string {
	if id == "" {
		return ""
	}
	rec, err := app.FindRecordById(collection, id)
	if err != nil {
		return ""
	}
	return rec.GetString("code")
}

// resolveCodes resolves a slice of related ids to codes, skipping any that
// don't resolve.
func resolveCodes(app core.App, collection string, ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if code := resolveCode(app, collection, id); code != "" {
			out = append(out, code)
		}
	}
	return out
}

func defaultStr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// dateRFC3339 reads a PocketBase DateField as a normalized RFC 3339 UTC string,
// or "" when the field is unset. Keeping the wire format fixed (rather than
// PocketBase's "2006-01-02 15:04:05.000Z") lets the controller parse with a
// single layout.
func dateRFC3339(r *core.Record, field string) string {
	dt := r.GetDateTime(field)
	if dt.IsZero() {
		return ""
	}
	return dt.Time().UTC().Format(time.RFC3339)
}

// dateOnly reads a PocketBase DateField as a "YYYY-MM-DD" calendar day (the date
// part only), or "" when unset. A holiday is a calendar day, not an instant.
func dateOnly(r *core.Record, field string) string {
	dt := r.GetDateTime(field)
	if dt.IsZero() {
		return ""
	}
	return dt.Time().UTC().Format("2006-01-02")
}

// reservedTokens are subject keywords a location/portal code or portal type must
// not collide with, or positional subject parsing would misfire.
var reservedTokens = map[string]bool{
	"acc": true, "evt": true, "cmd": true, "tap": true, "fire": true, "heartbeat": true,
}

// validToken rejects a value that cannot serve as a NATS subject segment: empty,
// containing a separator/wildcard/whitespace, or a reserved keyword. Mirrors the
// single-token rule enforced on subjects.app in config.validate. A record that
// fails this is not mirrored (logged + skipped by the caller), which is fail-safe
// — the portal/location simply never syncs, so the controller default-denies it.
func validToken(what, v string) error {
	if v == "" {
		return fmt.Errorf("%s is empty", what)
	}
	if strings.ContainsAny(v, ". \t*>") {
		return fmt.Errorf("%s %q must be a single NATS token (no '.', '*', '>', or whitespace)", what, v)
	}
	if reservedTokens[v] {
		return fmt.Errorf("%s %q is a reserved subject keyword", what, v)
	}
	return nil
}

// credValueRe compiles the shared charset from the wire contract, so the mirror and
// the `credentials.value` field Pattern cannot drift apart.
var credValueRe = regexp.MustCompile(policykv.CredentialValuePattern)

// validKey rejects a credential value that cannot form a valid NATS KV key. A
// credential is mirrored to "cred.<value>", and nats.go rejects a Put whose key
// leaves its charset — so an unchecked value is a record that saves happily, looks
// active in the UI, and silently never reaches any controller. That is the one
// fail-safe hole in the mirror worth closing explicitly: every other malformed
// value is already logged and skipped, but this one used to surface only as a KV
// error with no operator-visible cause.
//
// This is a KEY restriction, not a subject-token one (validToken): a credential
// value never appears in a subject, so '.' is allowed inside it. See
// policykv.CredentialValuePattern.
func validKey(what, v string) error {
	if v == "" {
		return fmt.Errorf("%s is empty", what)
	}
	if !credValueRe.MatchString(v) {
		return fmt.Errorf("%s %q must use only letters, digits and -_=/. and must not end with '.' (NATS KV key charset)", what, v)
	}
	return nil
}
