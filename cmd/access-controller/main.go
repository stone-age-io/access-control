// Command access-controller is the edge stone-access app: it watches the policy
// KV keyspace into in-memory maps, decides credential presentations locally
// with the pure policy.Decide function, drives the reader/lock hardware, and
// emits access events to JetStream.
//
// The defaults are the dev ones: the mock driver (the lock just logs its pulse)
// and the NATS reader (taps are published to {app}.{location}.{type}.{thing}.tap).
// controller.driver and controller.reader select GPIO/I2C and OSDP.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stone-age-io/access-control/config"
	"github.com/stone-age-io/access-control/internal/controller"
	"github.com/stone-age-io/access-control/internal/diag"
	"github.com/stone-age-io/access-control/internal/drivers"
	"github.com/stone-age-io/access-control/internal/drivers/gpio"
	"github.com/stone-age-io/access-control/internal/drivers/hardware"
	"github.com/stone-age-io/access-control/internal/drivers/i2c"
	"github.com/stone-age-io/access-control/internal/drivers/osdp"
	"github.com/stone-age-io/access-control/internal/logger"
	"github.com/stone-age-io/access-control/internal/metrics"
	"github.com/stone-age-io/access-control/internal/natsx"
	"github.com/stone-age-io/access-control/internal/subjects"
	"github.com/stone-age-io/kit/version"
)

func main() {
	configPath := flag.String("config", "config/controller.yaml", "path to config file")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	// Before the config: on a box that is not configured yet, which is when
	// someone asks which build it has, loading the config fails.
	if *showVersion {
		fmt.Println("access-controller version " + version.Build())
		return
	}

	startedAt := time.Now().UTC()

	boot := logger.NewBootstrapLogger()

	cfg, err := config.Load(*configPath)
	if err != nil {
		boot.Fatal("failed to load config", "error", err)
	}

	log, err := logger.NewLogger(&cfg.Logging)
	if err != nil {
		boot.Fatal("failed to create logger", "error", err)
	}
	defer func() { _ = log.Sync() }()
	log = log.With("app", "access-controller", "controller", cfg.Controller.Code, "location", cfg.Controller.Location)

	m, err := metrics.NewMetrics(prometheus.NewRegistry())
	if err != nil {
		log.Fatal("failed to create metrics", "error", err)
	}

	updateInterval, _ := time.ParseDuration(cfg.Metrics.UpdateInterval)
	collector := metrics.NewCollector(m, updateInterval)
	collector.Start()
	defer collector.Stop()

	var metricsSrv *http.Server
	if cfg.Metrics.Enabled {
		metricsSrv = m.NewServer(cfg.Metrics.Address, cfg.Metrics.Path)
		go func() {
			log.Info("metrics server listening", "address", cfg.Metrics.Address, "path", cfg.Metrics.Path)
			if err := metricsSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Error("metrics server error", "error", err)
			}
		}()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// One subjects app token shared by the reader, runtime emitter, and command
	// handler — and matching accessd's, so policy/events flow between them.
	subj := subjects.New(cfg.Subjects.App)

	// The platform keeps nats.credsFile current (ADR 0009), with the
	// creds_keeper_* metrics on the metrics listener. A reboot finds the file it
	// already has and goes on at once, so a controller still boots on its cached
	// config with the platform unreachable. Only a first start, with no file yet,
	// waits here: nats.go reads the file before it dials, and before the first
	// file this box has no policy, cache or bindings to arm from.
	if cfg.Platform.Enabled() {
		keeper, err := natsx.StartKeeper(ctx, cfg, log.Logger, m.GetRegistry())
		if err != nil {
			log.Fatal("failed to start the credential keeper", "error", err)
		}
		if _, err := os.Stat(cfg.NATS.CredsFile); err != nil {
			log.Info("waiting for the first creds file from the platform", "path", cfg.NATS.CredsFile)
		}
		waitCtx, stopWait := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		err = keeper.WaitForCreds(waitCtx)
		stopWait()
		if err != nil {
			log.Info("stopped before the first creds file arrived", "error", err)
			return
		}
	}

	// resync/statusResync are wired after the policy store and status writer exist;
	// a reconnect before then is a harmless no-op. On reconnect we re-establish the
	// policy watcher and re-publish the whole device shadow.
	var resync func()
	var statusResync func()
	// retryOnFailedConnect: an edge controller must survive a boot with NATS
	// unreachable (leaf node down, or no network) rather than crashing — it comes up
	// on cached/default-deny policy and converges when NATS returns.
	nc, err := natsx.Connect(&cfg.NATS, natsx.ServiceController, log, m, func() {
		if resync != nil {
			resync()
		}
		if statusResync != nil {
			statusResync()
		}
	}, true)
	if err != nil {
		log.Fatal("failed to connect to NATS", "error", err)
	}
	defer func() { _ = nc.Close() }()

	// KV buckets are bound lazily (retried inside the watch/drain loops), not
	// fatally here, so a boot with NATS down still starts. The policy bind is
	// read-only (the controller only watches); the status bind is read-write for the
	// upward device shadow. accessd owns/creates both buckets.
	store := controller.NewPolicyStore(nc.KVBinder(cfg.Policy.Bucket), log, m)
	resync = store.Resync

	// Local snapshots, both written only after a live sync and both loaded before
	// the watcher and reconcilers, so whatever they hold is in the maps when portals
	// first arm and a live sync overwrites it the moment one lands.
	//
	// The offline config cache (opt-in) is the whole policy graph, so a reboot with
	// NATS unreachable (leaf node down, or no network) still decides on last-known
	// config. Fail-secure: a missing/stale/corrupt one loads nothing.
	//
	// The bindings snapshot (always on) is this box's portal hardware bindings and
	// nothing else. Without a usable cache, the box arms its portals from it, which
	// drives every relay to idle: a maglock locked, a strike unpowered. With no
	// posture loaded, every tap denies, and the runtime refuses lock commands until
	// policy syncs. Without it a maglock door stayed unlocked until policy arrived.
	cachePath := ""
	if cfg.Policy.Cache.Enabled {
		cachePath = cfg.Policy.Cache.Path
	}
	cache := controller.NewPolicyCache(cachePath, log)
	cache.SetBindings(cfg.Policy.Bindings.Path, cfg.Controller.Code)
	cache.SetConnected(nc.NC.IsConnected)
	cache.Start(ctx)
	defer cache.Stop()
	store.SetCache(cache)
	bootFrom := store.LoadLocal(cfg.Policy.Cache.MaxAge)
	if bootFrom == "cache" {
		log.Warn("controller operating on CACHED config until policy syncs (NATS may be unreachable)",
			"maxAge", cfg.Policy.Cache.MaxAge)
	}

	if cfg.Controller.Code == "" {
		log.Warn("no controller code configured; no portals will be armed", "hint", "set controller.code to a controllers record")
	}

	// Resolve the hardware profile once if anything needs it: the lock/input driver
	// (gpio) and/or the OSDP reader (whose RS485 serial port lives in the profile;
	// used by reader "osdp" and "both").
	var profile hardware.Profile
	if cfg.Controller.Driver == "gpio" || cfg.Controller.Reader == "osdp" || cfg.Controller.Reader == "both" {
		p, ok := hardware.ProfileFor(cfg.Controller.Model)
		if !ok {
			log.Fatal("unknown controller model", "model", cfg.Controller.Model, "known", hardware.Models())
		}
		if p.Transport() == hardware.BackendESP32 {
			log.Fatal("this controller model runs its own firmware (firmware/esp32), not access-controller", "model", cfg.Controller.Model)
		}
		profile = p
	}

	// The reader starts armed for nothing and the runtime with no locks; the portal
	// manager arms each as it appears in policy and disarms it when it leaves.
	// Portal existence/bindings live in the system of record and can change after
	// boot, so arming is watch-driven rather than resolved once at startup.
	//   nats — simulated taps published to {app}.{loc}.tap.{type}.{thing} (dev).
	//   osdp — a real OSDP reader polled on the model's RS485 bus; all armed portals
	//          share the one bus, addressed by each portal's reader_address.
	//   both — NATS taps for every portal plus OSDP for portals that have a reader
	//          (reader_address >= 0). The composite fans both streams into one.
	var reader controller.Reader
	switch cfg.Controller.Reader {
	case "osdp":
		reader = newOSDPReader(ctx, cfg, profile, log, m)
	case "both":
		natsReader := controller.NewNATSReader(nc.NC, cfg.Controller.Location, subj, log, m)
		reader = controller.NewMultiReader(natsReader, newOSDPReader(ctx, cfg, profile, log, m), log)
		log.Info("reader: both (nats for every portal + osdp for portals with a reader)")
	default: // "nats" (validated by config)
		reader = controller.NewNATSReader(nc.NC, cfg.Controller.Location, subj, log, m)
		log.Info("reader: nats (simulated taps)")
	}
	defer reader.Stop()

	// Portal hardware backend. mock (default) drives no physical I/O — taps are
	// simulated over NATS and there are no door inputs. gpio drives real relays and
	// DPS/REX lines via the controller model's hardware profile, and is also the
	// runtime's door-input source. The backend resolves each portal's logical
	// relay/input indices itself, as portals are armed/disarmed by the reconciler.
	var (
		portalHW  controller.PortalHardware
		auxHW     controller.AuxHardware
		doorInput drivers.DoorInput // nil for mock (no door monitoring)
	)
	switch cfg.Controller.Driver {
	case "gpio":
		// profile was resolved above. The model profile decides the transport:
		// native GPIO lines (CM4 Server-Mini) vs an MCP23017 I2C expander (CM5
		// Pi5R8). Both backends satisfy the same portal/aux/door-input surface.
		switch profile.Transport() {
		case hardware.BackendI2C:
			i2cHW, err := i2c.New(profile, log)
			if err != nil {
				log.Fatal("failed to initialize i2c driver", "error", err)
			}
			defer func() { _ = i2cHW.Close() }()
			portalHW = i2cHW
			auxHW = i2cHW
			doorInput = i2cHW
			log.Info("portal hardware driver: i2c", "model", cfg.Controller.Model)
		default: // hardware.BackendGPIO
			gpioHW, err := gpio.New(profile, log)
			if err != nil {
				log.Fatal("failed to initialize gpio driver", "error", err)
			}
			defer func() { _ = gpioHW.Close() }()
			portalHW = gpioHW
			auxHW = gpioHW
			doorInput = gpioHW
			log.Info("portal hardware driver: gpio", "model", cfg.Controller.Model)
		}
	default: // "mock" (validated by config)
		mockHW := drivers.NewMockHardware(log)
		portalHW = mockHW
		auxHW = mockHW
		log.Info("portal hardware driver: mock (no physical I/O)")
	}

	emit := controller.NewNATSEmitter(nc.NC)
	rt := controller.NewRuntime(cfg.Controller.Location, store, reader, doorInput, nil, emit, subj, log, m)

	// Upward status channel: the runtime publishes each driven portal's live shadow
	// (door/posture/held) into ACC_STATUS for accessd to project.
	statusWriter := controller.NewStatusWriterLazy(nc.KVBinder(cfg.Status.Bucket), cfg.Controller.Code, log)
	statusWriter.Start(ctx)
	defer statusWriter.Stop()
	rt.SetStatusWriter(statusWriter)
	statusResync = statusWriter.Resync

	mgr := controller.NewPortalManager(cfg.Controller.Code, cfg.Controller.Location, store, reader, rt, portalHW, log)
	auxMgr := controller.NewAuxManager(cfg.Controller.Code, cfg.Controller.Location, store, rt, auxHW, log)
	// AreaManager publishes per-area arm shadows; it needs the status writer (nil =
	// inert). The runtime tick nudges it so scheduled-arm boundaries refresh.
	areaMgr := controller.NewAreaManager(cfg.Controller.Code, cfg.Controller.Location, store, statusWriter, log)
	rt.SetTickHook(func(time.Time) { areaMgr.Notify() })
	// Fan policy changes out to all reconcilers (portals, aux points, areas).
	store.SetOnChange(func() {
		mgr.Notify()
		auxMgr.Notify()
		areaMgr.Notify()
	}) // must be set before Watch

	if err := store.Watch(ctx); err != nil {
		log.Fatal("failed to start policy watcher", "error", err)
	}
	defer store.Stop()

	mgr.Start(ctx)
	defer mgr.Stop()
	auxMgr.Start(ctx)
	defer auxMgr.Stop()
	areaMgr.Start(ctx)
	defer areaMgr.Stop()

	go func() { _ = rt.Run(ctx) }()

	// Command handler: posture/grant commands + location fire-alarm-input signal.
	cmds := controller.NewCommandHandler(cfg.Controller.Location, rt, subj, log)
	if err := cmds.Start(nc.NC); err != nil {
		log.Fatal("failed to start command handler", "error", err)
	}
	defer cmds.Stop()

	// Liveness heartbeat: accessd marks this box online/offline from it. Rides
	// core NATS on the ctrl-scoped subject (outside the audit stream). A no-op
	// when no controller code is configured.
	hb := controller.NewHeartbeat(emit, subj, cfg.Controller.Code, cfg.Controller.Location, cfg.Controller.HeartbeatInterval, log, m)
	hb.Start(ctx)
	defer hb.Stop()

	// This box's live state, read by the health endpoint and the status page.
	src := diag.NewSource(cfg, store, rt, nc.NC, startedAt)

	// Service discovery, with one read-only endpoint: health, the status page's
	// report without its decisions. Never fatal, and fine while NATS is still
	// unreachable. Stopped before the deferred nc.Close.
	if svc := nc.RegisterService(natsx.ServiceController, "stone-access edge controller", cfg.Controller.Code, map[string]string{
		"location": cfg.Controller.Location,
	}); svc != nil {
		defer func() { _ = svc.Stop() }()
		if cfg.Controller.Code == "" || cfg.Controller.Location == "" {
			log.Warn("no controller code or location; not answering health requests")
		} else if err := diag.RegisterHealth(svc, subj.Health(cfg.Controller.Location, cfg.Controller.Code), src, log); err != nil {
			log.Warn("health endpoint registration failed; continuing without it", "error", err)
		}
	}

	// Optional read-only diagnostics page for field install/troubleshooting.
	// Off by default; serves /status + /status.json on its own (localhost-by
	// -default) address. Strictly read-only — control stays on the command plane.
	var diagSrv *http.Server
	if cfg.Diagnostics.Enabled {
		diagSrv = diag.NewServer(cfg.Diagnostics.Address, src, log)
		go func() {
			log.Info("diagnostics server listening", "address", cfg.Diagnostics.Address)
			if err := diagSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Error("diagnostics server error", "error", err)
			}
		}()
	}

	startedMsg := "controller started; default-deny until policy syncs"
	switch bootFrom {
	case "cache":
		startedMsg = "controller started on cached config until policy syncs"
	case "bindings":
		startedMsg = "controller started; portals armed from the bindings snapshot, denying every tap and refusing lock commands until policy syncs"
	}
	log.Info(startedMsg,
		"policyBucket", cfg.Policy.Bucket,
		"subjectsApp", cfg.Subjects.App,
		"location", cfg.Controller.Location,
		"controllerCode", cfg.Controller.Code)

	// Note when the initial sync lands, without blocking startup or crashing if
	// the hub is slow/unreachable: the watcher and reconciler keep retrying, and
	// the controller safely denies until policy arrives, then converges.
	go func() {
		if err := store.WaitReady(ctx); err != nil {
			return // context cancelled during shutdown
		}
		log.Info("policy synced; controller live")
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig

	log.Info("shutdown signal received")
	if metricsSrv != nil {
		shutdownCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		_ = metricsSrv.Shutdown(shutdownCtx)
		c()
	}
	if diagSrv != nil {
		shutdownCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		_ = diagSrv.Shutdown(shutdownCtx)
		c()
	}
}

// newOSDPReader opens the model's RS485 serial port and starts a polled OSDP
// reader on it. Shared by the "osdp" and "both" reader modes. Fatal on a missing
// serial port or open failure — an OSDP-configured box can't run without its bus.
func newOSDPReader(ctx context.Context, cfg *config.Config, profile hardware.Profile, log *logger.Logger, m *metrics.Metrics) *controller.OSDPReader {
	sp, ok := profile.Serial()
	if !ok {
		log.Fatal("controller model defines no RS485 serial port for the osdp reader",
			"model", cfg.Controller.Model)
	}
	transceiver, err := osdp.OpenSerial(sp.Device, sp.Baud)
	if err != nil {
		log.Fatal("failed to open OSDP serial port", "device", sp.Device, "error", err)
	}
	r := controller.NewOSDPReader(osdp.NewBus(transceiver, log), log, m)
	r.Start(ctx)
	log.Info("reader: osdp", "device", sp.Device, "baud", sp.Baud)
	return r
}
