// Command accessd is the central stone-access app: the system of record
// (embedded PocketBase), the KV mirror publisher (policy graph → NATS KV, one
// key per record), and the JetStream audit consumer (events → PocketBase).
//
// It is driven by PocketBase's CLI (e.g. `accessd serve`). Our SA_-prefixed
// config (NATS, policy bucket, audit stream, logging) is loaded from the file
// at $SA_CONFIG (default config/accessd.yaml) plus environment overrides.
//
// On `serve` it boots PocketBase with the schema migrations and fixture, serves
// the embedded management UI at "/", and brings up the NATS connection (ensuring
// the policy KV bucket and audit stream), the KV mirror publisher, and the
// JetStream audit consumer in the serve lifecycle.
package main

import (
	"context"
	"fmt"
	"io/fs"
	"net/mail"
	"os"
	"slices"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/migratecmd"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/mailer"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/micro"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stone-age-io/access-control/config"
	"github.com/stone-age-io/access-control/internal/armrelease"
	"github.com/stone-age-io/access-control/internal/audit"
	"github.com/stone-age-io/access-control/internal/badgeapi"
	"github.com/stone-age-io/access-control/internal/badgesweep"
	"github.com/stone-age-io/access-control/internal/changelog"
	"github.com/stone-age-io/access-control/internal/commandapi"
	"github.com/stone-age-io/access-control/internal/demoseed"
	"github.com/stone-age-io/access-control/internal/disarm"
	"github.com/stone-age-io/access-control/internal/liveness"
	"github.com/stone-age-io/access-control/internal/logger"
	"github.com/stone-age-io/access-control/internal/metrics"
	"github.com/stone-age-io/access-control/internal/mirror"
	"github.com/stone-age-io/access-control/internal/modelsapi"
	"github.com/stone-age-io/access-control/internal/natsx"
	"github.com/stone-age-io/access-control/internal/notify"
	"github.com/stone-age-io/access-control/internal/people"
	"github.com/stone-age-io/access-control/internal/repage"
	"github.com/stone-age-io/access-control/internal/simulateapi"
	"github.com/stone-age-io/access-control/internal/status"
	"github.com/stone-age-io/access-control/internal/subjects"
	"github.com/stone-age-io/access-control/internal/webhook"
	"github.com/stone-age-io/access-control/internal/webui"
	"github.com/stone-age-io/kit/health"
	"github.com/stone-age-io/kit/pbx"
	"github.com/stone-age-io/kit/version"

	// Side-effect import: registers the schema + fixture migrations.
	_ "github.com/stone-age-io/access-control/pbmigrations"
)

// firstCredsWait bounds how long a first start waits for the platform to write
// the creds file. A restart finds the file it has and connects at once, even
// while the platform is down.
const firstCredsWait = 30 * time.Second

func main() {
	// PocketBase owns the CLI, but its --version would only run after the config
	// loads, and loading fails on a box that is not configured yet, which is when
	// someone asks which build it has. Its own version string also reads
	// "(untracked)" when PocketBase is a library, so the dependency's is shown.
	versionLine := "accessd version " + version.Build() + " (PocketBase " + version.Dependency("ganigeorgiev.com/pocketbase/pocketbase") + ")"
	if len(os.Args) == 2 && (os.Args[1] == "--version" || os.Args[1] == "-v") {
		fmt.Println(versionLine)
		return
	}

	boot := logger.NewBootstrapLogger()

	cfg, err := config.Load(configPath())
	if err != nil {
		boot.Fatal("failed to load config", "error", err)
	}

	log, err := logger.NewLogger(&cfg.Logging)
	if err != nil {
		boot.Fatal("failed to create logger", "error", err)
	}
	defer func() { _ = log.Sync() }()
	log = log.With("app", "accessd")

	m, err := metrics.NewMetrics(prometheus.NewRegistry())
	if err != nil {
		log.Fatal("failed to create metrics", "error", err)
	}

	if cfg.Platform.Enabled() {
		if err := cfg.CredsOutside(cfg.Accessd.DataDir); err != nil {
			log.Fatal("invalid configuration", "error", err)
		}
	}

	pb := pocketbase.NewWithConfig(pocketbase.Config{
		DefaultDataDir: cfg.Accessd.DataDir,
	})
	// Lists --version in `accessd --help`; the early return above answers it.
	pb.RootCmd.Version = versionLine
	pb.RootCmd.SetVersionTemplate("{{.Version}}\n")

	// migratecmd exposes `accessd migrate ...` and, with Automigrate, snapshots
	// dashboard collection edits into Go files beside our hand-authored ones.
	migratecmd.MustRegister(pb, pb.RootCmd, migratecmd.Config{
		Dir:          "pbmigrations",
		Automigrate:  true,
		TemplateLang: migratecmd.TemplateLangGo,
	})

	// Control-plane audit log: record who changes which policy record, via API.
	// Binds *Request hooks (API-only), so accessd's own app.Save() writes
	// (heartbeats, projections, mirror) never appear. Registered here (not in
	// OnServe) since it's pure PocketBase — independent of NATS — and the hooks
	// only fire once serving anyway.
	changelog.Register(pb, cfg.Accessd.AuditRetentionDays, log)

	// Badge-tier collection guards on the auth `cardholders` collection: a random
	// password on create, a login requires an email, and a first OTP sign-in does
	// not wipe an operator-set password (see guards.go). Registered here rather than
	// in OnServe because they guard the COLLECTION API, which is served whether or
	// not the badge routes (and the NATS resources they need) ever came up.
	badgeapi.RegisterGuards(pb)

	// A person's code: generated, permanent, and never the value of their card.
	people.Register(pb)

	// Events-projection retention: a daily prune of the rebuildable events read
	// model (JetStream stays the system of record). Pure PocketBase cron, like the
	// changelog prune, so it registers here rather than in OnServe. No-op unless
	// eventRetentionDays > 0 — opt-in, so an upgrade never deletes event history.
	audit.RegisterPrune(pb, cfg.Accessd.EventRetentionDays, log)

	// `demo-seed`: Northwind Traders across three sites, on the same site codes
	// the platform's own demo uses. A one-shot subcommand, so it registers here
	// like every other pure-PocketBase concern — it writes records and lets the
	// mirror's hooks (or SyncAll on the next boot) carry them to KV, exactly as an
	// operator's edits do.
	demoseed.RegisterCommand(pb)

	// `operator upsert`: the first console operator on a new install.
	registerOperatorCommand(pb)

	// Resources brought up only when actually serving (not for migrate/superuser).
	var (
		nc          *natsx.Conn
		collector   *metrics.Collector
		auditC      *audit.Consumer
		notifier    *notify.Notifier
		repager     *repage.Sweeper
		webhookSink *webhook.Sink
		disarmer    *disarm.Disarmer
		healthMon   *liveness.Monitor
		statusProj  *status.Projector
		pub         *mirror.Publisher
		releaser    *armrelease.Releaser
		badgeSweep  *badgesweep.Sweeper
		discovery   micro.Service
	)

	// The readiness prober's loop and the credential keeper live for as long
	// as the server does.
	serveCtx, stopServe := context.WithCancel(context.Background())

	pb.OnServe().BindFunc(func(e *core.ServeEvent) error {
		// The embedded management UI (SPA) at "/" with history-mode fallback, and
		// the operator branding overlay under /branding/*, both from the kit's pbx.
		// PocketBase's own /api and /_ routes take precedence over the catch-all,
		// and pbx.ServeSPA never answers under them with the console.
		uiFS, err := fs.Sub(webui.FS, "public")
		if err != nil {
			return err
		}
		pbx.Branding(e, cfg.Branding.Dir, log.Logger)
		pbx.ServeSPA(e, uiFS)

		// The process contract (Health & Metrics in platform-docs): GET /api/ready
		// from a cached prober, and GET /metrics on this same port. The NATS check
		// reads the connection through a closure because it is built below.
		var reg health.Registry
		registerReadiness(&reg, e.App, func() *nats.Conn {
			if nc == nil {
				return nil
			}
			return nc.NC
		})
		prober := health.NewProber(&reg, version.Build(), 0, 0)
		pbx.ServeReady(e, prober)

		updateInterval, _ := time.ParseDuration(cfg.Metrics.UpdateInterval)
		collector = metrics.NewCollector(m, updateInterval)
		collector.Start()

		if cfg.Metrics.Enabled {
			pbx.ServeMetrics(e, m.GetRegistry(), cfg.Metrics.Token)
		}

		// The platform keeps nats.credsFile current (ADR 0009). The keeper adds
		// the credentials and platform checks and the creds_keeper_* metrics.
		// accessd fails fast without NATS, so a first start that gets no creds
		// file within firstCredsWait fails too, naming the reason.
		if cfg.Platform.Enabled() {
			keeper, err := natsx.StartKeeper(serveCtx, cfg, log.Logger, m.GetRegistry())
			if err != nil {
				return err
			}
			keeper.RegisterChecks(&reg)
			waitCtx, cancel := context.WithTimeout(serveCtx, firstCredsWait)
			err = keeper.WaitForCreds(waitCtx)
			cancel()
			if err != nil {
				return fmt.Errorf("no creds file from the platform (check platform.url and platform.identity, and the logged sync error): %w", err)
			}
		}

		// On reconnect, re-establish the status watcher (WatchAll re-delivers every
		// key = full re-sync) and re-run the policy mirror's sync, since a record
		// edited while NATS was down failed its KV write and nothing else retries
		// it. Both are assigned below, before any reconnect can fire.
		nc, err = natsx.Connect(&cfg.NATS, natsx.ServiceAccessd, log, m, func() {
			if statusProj != nil {
				statusProj.Resync()
			}
			if pub != nil {
				pub.Resync()
			}
		}, false) // accessd fails fast: the hub has nothing to do without its own NATS
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		kv, err := nc.EnsureKVBucket(ctx, cfg.Policy.Bucket)
		if err != nil {
			return err
		}
		// The upward device-shadow bucket: accessd owns its creation; controllers
		// bind it read-write to publish their live state.
		statusKV, err := nc.EnsureKVBucket(ctx, cfg.Status.Bucket)
		if err != nil {
			return err
		}
		// The stream captures the whole event subtree; both its subject set and
		// the audit consumer's filter come from the one subjects app token.
		subj := subjects.New(cfg.Subjects.App)
		if _, err := nc.EnsureStream(ctx, cfg.Events.Stream, subj.EventsWildcards()); err != nil {
			return err
		}

		// KV mirror publisher: PocketBase record changes → ACC_POLICY keys.
		// Register the hooks first, then reconcile existing records (migrations
		// seed data before the hooks bind) and prune stale keys.
		pub = mirror.Register(e.App, kv, log, m)
		if err := pub.SyncAll(ctx, e.App); err != nil {
			return err
		}

		// Audit consumer: ACC_EVENTS JetStream → events collection (UI timeline).
		auditC = audit.New(e.App, nc.JS, cfg.Events.Stream, subj, log, m)
		if err := auditC.Start(ctx); err != nil {
			return err
		}

		// Notification sink: a SECOND, independent durable on ACC_EVENTS that emails
		// on alarm/fire (DeliverNew — alerting is not a backfillable projection).
		// Like the disarm sink it is ALWAYS started and config-free: inert unless
		// both the alarm's source opts in (portals/areas.notify_on_alarm,
		// locations.notify_fire) AND an operator opts in (users.notify). The SendFunc
		// owns every PocketBase concern; SMTP transport is PocketBase's own mail
		// settings.
		notifySend := newNotifySend(e.App, log)
		notifier = notify.New(nc.JS, cfg.Events.Stream, subj, notifySend, log, m)
		if err := notifier.Start(ctx); err != nil {
			return err
		}

		// Unacknowledged-alarm reminder: re-notifies about an urgent alarm nobody has
		// acknowledged. It reuses the SAME SendFunc, so the two-sided opt-in applies
		// identically — a reminder can never reach someone the original page could not.
		// A projection reader rather than a fifth durable: "still unacknowledged N
		// minutes later" is a question about accumulated state, not a message arriving.
		repager = repage.New(e.App, notifySend, log)
		repager.Start()

		// Webhook sink: a fourth durable on ACC_EVENTS that POSTs each pageable event
		// as JSON to a configured endpoint, so an install can feed its own
		// PagerDuty/Slack/ntfy/ITSM. Inert unless accessd.webhookURL is set. It is
		// the answer to "let us customise the notifications" — ship the structured
		// event and let the receiver render, rather than growing a template engine.
		// The console URL is read per-delivery so it tracks a settings change.
		webhookSink = webhook.New(nc.JS, cfg.Events.Stream, subj,
			func() (string, string, bool) {
				return cfg.Accessd.WebhookURL, e.App.Settings().Meta.AppURL, cfg.Accessd.WebhookURL != ""
			},
			nil, log, m)
		if err := webhookSink.Start(ctx); err != nil {
			return err
		}

		// Entry-disarm sink: a durable on ACC_EVENTS (DeliverNew) that durably
		// disarms an area on a valid grant at an entry (disarm_on_grant) portal —
		// the central, reboot-safe half of badge-disarms-the-area. Always on; it is
		// inert unless a portal opts in via disarm_on_grant, so it needs no config.
		disarmer = disarm.New(nc.JS, cfg.Events.Stream, subj, newDisarmFunc(e.App, log), log, m)
		if err := disarmer.Start(ctx); err != nil {
			return err
		}

		// Controller health: core-NATS heartbeat subscriber → controllers
		// last_seen/status (a direct record update, not an events row). Owns its
		// own lifetime; stopped in OnTerminate.
		healthMon = liveness.New(e.App, nc.NC, subj, cfg.Accessd.ControllerOfflineAfter, log, m)
		if err := healthMon.Start(); err != nil {
			return err
		}

		// Command bridge: operator HTTP routes gated by the `command` capability →
		// control-plane NATS commands (cmd.grant / cmd.posture / cmd.output), plus the
		// durable area arm/disarm and alarm-ack record writes, and the ESP32 board's
		// firmware.
		commandapi.Register(e, nc, subj, log)

		// Hardware-model catalogue: read-only GET /api/models the UI reads to render
		// the controller I/O map and bound the relay/input index pickers.
		modelsapi.Register(e)

		// Access simulator: read-only POST /api/simulate runs the real policy.Decide
		// over a live snapshot of the policy KV — a what-if/commissioning tool. Any
		// authenticated operator; it reveals only what policy already grants.
		simulateapi.Register(e, kv, log)

		// Badge tier: GET /api/badge/me, remote unlock/arm/pulse, and the operator
		// visitor and preview routes, for the `cardholders` auth collection
		// (cardholders + visitors), NOT operators. Unlock is authorized by the same policy.Decide the
		// edge runs — over the same KV snapshot the simulator uses — so a remote
		// unlock can never exceed what that person's badge opens in person, and it
		// emits an ordinary cmd.grant (no new subject, no edge change).
		badgeapi.Register(e, nc.NC, kv, subj, log)

		// One-shot disarm release: a periodic sweep that clears a disarm override on a
		// scheduled area once its base arm-state is disarmed, so scheduled-arm +
		// entry-disarm loops without an operator clearing the override daily. Reads the
		// policy KV (hence here, not with the pre-serve prunes); owns its lifetime,
		// stopped in OnTerminate.
		releaser = armrelease.New(e.App, kv, log)
		releaser.Start()

		// Visitor credential hygiene: marks an expired visitor credential revoked so
		// the credentials list reflects reality. NOT an enforcement path — expiry is
		// already enforced by policy.Decide at the edge from the credential's own
		// bounds. Needs no NATS; owns its lifetime, stopped in OnTerminate.
		badgeSweep = badgesweep.New(e.App, log)
		badgeSweep.Start()

		// Status projector: ACC_STATUS device shadow → point_status projection (UI
		// live state). Watches on a background context so it outlives this setup
		// (the 2-minute ctx above is cancelled on return); stopped in OnTerminate.
		// It also emits an area's arm/disarm as an event: all four arm paths
		// (operator route, entry-disarm, one-shot release, scheduled auto-arm)
		// converge on the arm shadow it already watches, so one comparison there
		// covers every one of them — scheduled arming included, which otherwise
		// leaves no trace anywhere. Hence the NATS handle.
		statusProj = status.New(e.App, statusKV, nc.NC, subj, log, m)
		if err := statusProj.Start(context.Background()); err != nil {
			return err
		}

		// Service discovery: identity only (no endpoints), never fatal, and skipped
		// without accessd.code. Registered once everything else is up; stopped
		// first in OnTerminate.
		meta := map[string]string{}
		if host, err := os.Hostname(); err == nil {
			meta["host"] = host
		}
		discovery = nc.RegisterService(natsx.ServiceAccessd, "stone-access system of record", cfg.Accessd.Code, meta)

		// Started last, so the first probe sees the NATS connection above. It
		// probes once synchronously, so /api/ready answers as soon as the server
		// listens.
		prober.Start(serveCtx)

		log.Info("accessd serving",
			"policyBucket", cfg.Policy.Bucket,
			"statusBucket", cfg.Status.Bucket,
			"eventsStream", cfg.Events.Stream,
			"subjectsApp", cfg.Subjects.App,
			"dataDir", cfg.Accessd.DataDir)
		return e.Next()
	})

	pb.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
		log.Info("accessd terminating")
		stopServe()
		if discovery != nil {
			_ = discovery.Stop() // before nc.Close below
		}
		if badgeSweep != nil {
			badgeSweep.Stop()
		}
		if releaser != nil {
			releaser.Stop()
		}
		if statusProj != nil {
			statusProj.Stop()
		}
		if healthMon != nil {
			healthMon.Stop()
		}
		if webhookSink != nil {
			webhookSink.Stop()
		}
		if repager != nil {
			repager.Stop()
		}
		if notifier != nil {
			notifier.Stop()
		}
		if disarmer != nil {
			disarmer.Stop()
		}
		if auditC != nil {
			auditC.Stop()
		}
		if collector != nil {
			collector.Stop()
		}
		if nc != nil {
			_ = nc.Close()
		}
		return e.Next()
	})

	if err := pb.Start(); err != nil {
		log.Fatal("pocketbase exited with error", "error", err)
	}
}

// newNotifySend builds the notification sink's PocketBase-backed SendFunc. It is
// the inverse of the config it replaces: the "who" (recipient operators) and the
// "which" (per-source opt-in) both live in data. For each alarm/fire it (1) checks
// the source record's opt-in flag and (2) resolves the opted-in operators, then
// mails them via PocketBase's configured transport. It reports sent=false (a benign
// skip, NOT an error) when the source hasn't opted in or no operator wants mail, so
// the sink stays inert until both line up. A real DB-read or SMTP failure returns an
// error → Nak → redelivery (bounded by the sink's MaxDeliver).
func newNotifySend(app core.App, log *logger.Logger) notify.SendFunc {
	return func(ev notify.Event) (bool, error) {
		// Non-pageable events (a held_clear, a controller coming back online) are
		// already dropped by the sink via Event.NotifyType; this is the token the
		// recipient filter matches on.
		notifyType := ev.NotifyType()
		if notifyType == "" {
			return false, nil
		}
		if !sourceWantsNotify(app, ev) {
			return false, nil // the source has not opted into email
		}
		recipients, err := notifyRecipients(app, ev.Location, notifyType)
		if err != nil {
			return false, err // a genuine read failure: redeliver
		}
		if len(recipients) == 0 {
			return false, nil // no operator opted in
		}

		msg := notify.Format(ev, app.Settings().Meta.AppURL)
		to := make([]mail.Address, 0, len(recipients))
		for _, r := range recipients {
			to = append(to, mail.Address{Address: r})
		}
		if err := app.NewMailClient().Send(&mailer.Message{
			From:    mail.Address{Address: app.Settings().Meta.SenderAddress, Name: app.Settings().Meta.SenderName},
			To:      to,
			Subject: msg.Subject,
			Text:    msg.Body,
		}); err != nil {
			return false, err // SMTP failure: Nak → redeliver
		}
		log.Info("alarm notification sent", "kind", ev.Kind, "type", ev.AlarmType,
			"location", ev.Location, "thing", ev.Thing, "recipients", len(recipients))
		return true, nil
	}
}

// sourceWantsNotify reports whether the record that emitted this alarm has opted
// into email. The flag rides the source: fire is location-scoped
// (locations.notify_fire); an intrusion alarm is area-scoped (the subject's type
// token is the literal "area" → areas.notify_on_alarm); every other alarm is a
// portal forced/held (portals.notify_on_alarm). Subject tokens are stable codes, so
// each source is found by code. Fail-safe: a missing/dangling source reads as no
// opt-in (no email), never an error.
func sourceWantsNotify(app core.App, ev notify.Event) bool {
	switch {
	case ev.Kind == "fire":
		loc, err := app.FindFirstRecordByFilter("locations", "code = {:code}", dbx.Params{"code": ev.Location})
		return err == nil && loc.GetBool("notify_fire")
	case ev.Type == "ctrl":
		ctrl, err := app.FindFirstRecordByFilter("controllers", "code = {:code}", dbx.Params{"code": ev.Thing})
		return err == nil && ctrl.GetBool("notify_offline")
	case ev.Type == "area":
		area, err := app.FindFirstRecordByFilter("areas", "code = {:code}", dbx.Params{"code": ev.Thing})
		return err == nil && area.GetBool("notify_on_alarm")
	default:
		portal, err := app.FindFirstRecordByFilter("portals", "code = {:code}", dbx.Params{"code": ev.Thing})
		return err == nil && portal.GetBool("notify_on_alarm")
	}
}

// notifyRecipients returns the email addresses of operators who opted into alarm
// email (users.notify) and whose location scope covers this alarm. The operator
// set is tiny, so it filters in Go rather than risk a backend-specific query. A
// read failure is surfaced (→ redeliver).
//
// Scoping (users.notify_locations): an empty scope means all locations — so an
// operator who never narrows keeps the pre-scoping receive-everything behavior; a
// non-empty scope must contain this alarm's location. The relation stores location
// record ids while the wire carries the stable code, so the alarm's locationCode
// is resolved to its id once. A missing/dangling location resolves to "" (no scoped
// operator can match it), so it falls through to the unscoped recipients only.
//
// Severity (users.notify_types): an empty selection means the DEFAULT set, not
// literally everything — see defaultNotifyTypes.
func notifyRecipients(app core.App, locationCode, notifyType string) ([]string, error) {
	recs, err := app.FindAllRecords("users")
	if err != nil {
		return nil, err
	}
	var locID string
	if loc, err := app.FindFirstRecordByFilter("locations", "code = {:code}", dbx.Params{"code": locationCode}); err == nil {
		locID = loc.Id
	}
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		if !r.GetBool("notify") {
			continue
		}
		if scope := r.GetStringSlice("notify_locations"); len(scope) > 0 && !slices.Contains(scope, locID) {
			continue // operator is scoped to other locations
		}
		if !wantsNotifyType(r.GetStringSlice("notify_types"), notifyType) {
			continue // operator does not want this severity
		}
		if email := r.GetString("email"); email != "" {
			out = append(out, email)
		}
	}
	return out, nil
}

// defaultNotifyTypes is what an operator with no explicit users.notify_types
// selection receives. It is every pageable type EXCEPT no_entry, which reports a
// grant nobody walked through — a real diagnostic (a stuck strike, a badge test, a
// tailgate) but not something to wake for, and high enough volume at a busy door to
// drive people to switch notifications off. An operator who wants it selects it.
//
// Deliberately a default rather than "all": a future urgent type then reaches
// everyone who never narrowed, which is the right failure direction for alarms.
var defaultNotifyTypes = []string{
	notify.TypeForced,
	notify.TypeHeld,
	notify.TypeIntrusion,
	notify.TypeFire,
	notify.TypeControllerOffline,
}

// wantsNotifyType reports whether an operator's selection covers this event type.
func wantsNotifyType(selected []string, notifyType string) bool {
	if len(selected) == 0 {
		return slices.Contains(defaultNotifyTypes, notifyType)
	}
	return slices.Contains(selected, notifyType)
}

// newDisarmFunc builds the disarm sink's PocketBase-backed action: a valid grant
// at an entry portal durably disarms that portal's area (arm_override=disarmed),
// which the mirror propagates to KV so every peer controller converges. Idempotent
// and fail-safe — an unknown portal/area, a non-entry door, or an area that is
// already disarmed (or can never be armed) is a silent no-op, never an error.
//
// It does not look the credential up. The sink calls it only for an allow_grant
// tap, which policy.Decide at the edge returns after checking the credential, its
// holder and a group window for this portal. A second, partial check here against
// PocketBase would be an implementation to drift from that one.
func newDisarmFunc(app core.App, log *logger.Logger) disarm.DisarmFunc {
	return func(portalCode, userCode string) (bool, error) {
		portal, err := app.FindFirstRecordByFilter("portals", "code = {:code}", dbx.Params{"code": portalCode})
		if err != nil {
			return false, nil // unknown portal: nothing to disarm
		}
		if !portal.GetBool("disarm_on_grant") {
			return false, nil // not an entry door
		}
		areaID := portal.GetString("area")
		if areaID == "" {
			return false, nil // entry door with no area
		}
		area, err := app.FindRecordById("areas", areaID)
		if err != nil {
			return false, nil // dangling area relation
		}
		if !shouldDisarm(area) {
			return false, nil
		}
		area.Set("arm_override", "disarmed")
		if err := app.Save(area); err != nil {
			return false, err // a real write failure: redeliver
		}
		writeDisarmAudit(app, area, portalCode, userCode, log)
		log.Info("area disarmed on entry grant", "area", area.GetString("code"), "portal", portalCode, "userCode", userCode)
		return true, nil
	}
}

// shouldDisarm reports whether disarming the area would be meaningful. Skip an area
// already explicitly overridden-disarmed, and an area that can never be armed (no
// armed override, no standing armed, no auto_arm schedule) — that avoids writing a
// redundant override (and an audit row) every time a permanently-disarmed entry
// door is used. accessd cannot evaluate a schedule window, so a scheduled area is
// treated as possibly-armed and is disarmed.
func shouldDisarm(area *core.Record) bool {
	if area.GetString("arm_override") == "disarmed" {
		return false
	}
	return area.GetString("arm_override") == "armed" ||
		area.GetString("arm") == "armed" ||
		area.GetString("auto_arm") == "armed"
}

// writeDisarmAudit records an entry-disarm to audit_logs. There is no request
// context (the disarm originates from a controller's grant event, not an operator
// API call), so it is attributed to the cardholder + portal rather than an
// operator. The grant event carries no credential value (ADR 0010 rule 7 in
// platform-docs), so neither does the row. Fail-safe: the disarm has already
// committed, so a write failure is logged, never propagated.
func writeDisarmAudit(app core.App, area *core.Record, portalCode, userCode string, log *logger.Logger) {
	col, err := app.FindCollectionByNameOrId("audit_logs")
	if err != nil {
		log.Error("disarm audit sink unavailable", "error", err)
		return
	}
	rec := core.NewRecord(col)
	rec.Set("event_type", "update")
	rec.Set("collection_name", "areas")
	rec.Set("record_id", area.Id)
	rec.Set("actor_email", "entry-disarm") // a system actor, not an operator
	rec.Set("request_url", "/disarm/grant")
	rec.Set("timestamp", types.NowDateTime())
	rec.Set("after", map[string]any{"arm_override": "disarmed", "user_code": userCode, "portal_code": portalCode})
	if err := app.Save(rec); err != nil {
		log.Error("failed to write disarm audit row", "area", area.GetString("code"), "error", err)
	}
}

// configPath returns the SA_CONFIG path, defaulting to config/accessd.yaml.
// A missing file is tolerated by config.Load (defaults + env still apply).
func configPath() string {
	if p := os.Getenv("SA_CONFIG"); p != "" {
		return p
	}
	return "config/accessd.yaml"
}
