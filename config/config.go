// file: config/config.go

// Package config holds the unified configuration for both stone-access
// binaries (accessd and access-controller). It is loaded via Viper with
// environment-variable overrides (prefix SA_) and sensible defaults, mirroring
// the conventions used in rule-router but trimmed to what this app needs.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
	"github.com/stone-age-io/access-control/internal/subjects"
)

// Defaults.
const (
	DefaultNATSURL       = "nats://localhost:4222"
	DefaultReconnectWait = 250 * time.Millisecond

	DefaultLogLevel    = "info"
	DefaultLogEncoding = "json"
	DefaultLogOutput   = "stdout"

	DefaultMetricsAddress        = ":2113"
	DefaultMetricsPath           = "/metrics"
	DefaultMetricsUpdateInterval = "15s"

	// DefaultDiagnosticsAddress is where the controller's opt-in read-only
	// diagnostics page listens. Localhost by default: the page reveals topology
	// (portal codes, locations, reader addresses), so it should not bind a public
	// interface unless an operator deliberately overrides it.
	DefaultDiagnosticsAddress = "127.0.0.1:2115"

	// DefaultPolicyBucket is the KV bucket that mirrors the policy graph,
	// one key per record (cred.{value}, user.{id}, role.{code}, ...).
	DefaultPolicyBucket = "ACC_POLICY"

	// DefaultEventsStream names the JetStream audit log. Its subject set is
	// derived from the subjects root (see internal/subjects), not configured
	// here, so the stream can never drift from what the controllers publish.
	DefaultEventsStream = "ACC_EVENTS"

	// DefaultStatusBucket is the KV bucket carrying the upward "device shadow":
	// live edge state (door open/closed, effective posture, aux I/O), one key per
	// point. Controllers write it; accessd watches it into the point_status
	// projection. The mirror image of ACC_POLICY (which flows the other way).
	DefaultStatusBucket = "ACC_STATUS"

	// DefaultDataDir is where accessd's embedded PocketBase stores its data.
	DefaultDataDir = "./pb_data"

	// DefaultPolicyCachePath is where the controller writes its offline config
	// snapshot when policy.cache is enabled (relative to the controller's working
	// directory unless overridden).
	DefaultPolicyCachePath = "./data/policy-cache.json"

	// DefaultPolicyCacheMaxAge bounds how stale a cached config may be and still be
	// trusted on an offline reboot. Zero/unset resolves to this rather than
	// "unlimited", so an accidental omission can't silently disable the staleness
	// check; an install that wants a wider window sets policy.cache.maxAge explicitly.
	DefaultPolicyCacheMaxAge = 72 * time.Hour

	// DefaultPolicyBindingsPath is where the controller writes its bindings
	// snapshot (always on), beside the offline cache's default.
	DefaultPolicyBindingsPath = "./data/bindings.json"
)

// Config is the unified configuration. Each binary reads the sections it needs:
// both read NATS/Platform/Logging/Metrics/Policy/Status/Subjects; accessd also
// reads Accessd/Events/Branding; access-controller also reads
// Controller/Diagnostics.
type Config struct {
	NATS        NATSConfig        `json:"nats" yaml:"nats" mapstructure:"nats"`
	Platform    PlatformConfig    `json:"platform" yaml:"platform" mapstructure:"platform"`
	Logging     LogConfig         `json:"logging" yaml:"logging" mapstructure:"logging"`
	Metrics     MetricsConfig     `json:"metrics" yaml:"metrics" mapstructure:"metrics"`
	Diagnostics DiagnosticsConfig `json:"diagnostics" yaml:"diagnostics" mapstructure:"diagnostics"`
	Policy      PolicyConfig      `json:"policy" yaml:"policy" mapstructure:"policy"`
	Events      EventsConfig      `json:"events" yaml:"events" mapstructure:"events"`
	Status      StatusConfig      `json:"status" yaml:"status" mapstructure:"status"`
	Subjects    SubjectsConfig    `json:"subjects" yaml:"subjects" mapstructure:"subjects"`
	Accessd     AccessdConfig     `json:"accessd" yaml:"accessd" mapstructure:"accessd"`
	Controller  ControllerConfig  `json:"controller" yaml:"controller" mapstructure:"controller"`
	Branding    BrandingConfig    `json:"branding" yaml:"branding" mapstructure:"branding"`
}

// NATSConfig contains NATS connection settings. Exactly one auth method (or
// none) may be set.
type NATSConfig struct {
	URLs         []string `json:"urls" yaml:"urls" mapstructure:"urls"`
	Username     string   `json:"username" yaml:"username" mapstructure:"username"`
	Password     string   `json:"password" yaml:"password" mapstructure:"password"`
	Token        string   `json:"token" yaml:"token" mapstructure:"token"`
	NKeySeedFile string   `json:"nkeySeedFile" yaml:"nkeySeedFile" mapstructure:"nkeySeedFile"`
	CredsFile    string   `json:"credsFile" yaml:"credsFile" mapstructure:"credsFile"`

	TLS struct {
		Enable   bool   `json:"enable" yaml:"enable" mapstructure:"enable"`
		CertFile string `json:"certFile" yaml:"certFile" mapstructure:"certFile"`
		KeyFile  string `json:"keyFile" yaml:"keyFile" mapstructure:"keyFile"`
		CAFile   string `json:"caFile" yaml:"caFile" mapstructure:"caFile"`
		Insecure bool   `json:"insecure" yaml:"insecure" mapstructure:"insecure"`
	} `json:"tls" yaml:"tls" mapstructure:"tls"`

	MaxReconnects int           `json:"maxReconnects" yaml:"maxReconnects" mapstructure:"maxReconnects"`
	ReconnectWait time.Duration `json:"reconnectWait" yaml:"reconnectWait" mapstructure:"reconnectWait"`
}

// PlatformConfig keeps nats.credsFile current from the platform (ADR 0009 in
// platform-docs). The binary signs in as its own Thing with the kit's
// credskeeper, writes the creds file, and rewrites it after a Regenerate or a
// Revoke; the connection picks the new file up on its next reconnect. accessd
// and each controller are separate Things, so each has its own identity. Empty
// URL starts nothing, and nats.credsFile is a file you provide.
type PlatformConfig struct {
	// URL is the platform's base URL. https:// unless AllowInsecure.
	URL string `json:"url" yaml:"url" mapstructure:"url"`
	// Identity is this binary's Thing login email.
	Identity string `json:"identity" yaml:"identity" mapstructure:"identity"`
	// Password is the Thing's password, needed only until the first sync has
	// saved a session. Set it as SA_PLATFORM_PASSWORD, then remove it.
	Password string `json:"password" yaml:"password" mapstructure:"password"`
	// SessionFile defaults to platform-session.json beside nats.credsFile.
	SessionFile string `json:"sessionFile" yaml:"sessionFile" mapstructure:"sessionFile"`
	// SyncInterval defaults to 5m.
	SyncInterval time.Duration `json:"syncInterval" yaml:"syncInterval" mapstructure:"syncInterval"`
	// AllowInsecure lets URL be http://. Development only: the first sync
	// sends the password and receives a private key.
	AllowInsecure bool `json:"allowInsecure" yaml:"allowInsecure" mapstructure:"allowInsecure"`
}

// Enabled reports whether the platform keeps the creds file.
func (p PlatformConfig) Enabled() bool { return p.URL != "" }

// CredsOutside refuses a creds file or session file under dir. accessd calls
// it with its PocketBase data directory, which PocketBase backups archive whole:
// a backup must not carry the Thing's session or credential, and a restored one
// must not give a second host accessd's identity.
func (c *Config) CredsOutside(dir string) error {
	for key, path := range map[string]string{
		"nats.credsFile":       c.NATS.CredsFile,
		"platform.sessionFile": c.Platform.SessionFile,
	} {
		if path != "" && within(dir, path) {
			return fmt.Errorf("%s (%s) is inside %s, which PocketBase backups archive; keep the platform's credentials in a directory beside it, such as ./pb_creds/", key, path, dir)
		}
	}
	return nil
}

// within reports whether path is dir or under it.
func within(dir, path string) bool {
	d, err1 := filepath.Abs(dir)
	p, err2 := filepath.Abs(path)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(d, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// LogConfig contains logging configuration.
type LogConfig struct {
	Level      string `json:"level" yaml:"level" mapstructure:"level"`
	Encoding   string `json:"encoding" yaml:"encoding" mapstructure:"encoding"`
	OutputPath string `json:"outputPath" yaml:"outputPath" mapstructure:"outputPath"`
}

// MetricsConfig contains the Prometheus metrics server configuration.
type MetricsConfig struct {
	Enabled        bool   `json:"enabled" yaml:"enabled" mapstructure:"enabled"`
	Address        string `json:"address" yaml:"address" mapstructure:"address"`
	Path           string `json:"path" yaml:"path" mapstructure:"path"`
	UpdateInterval string `json:"updateInterval" yaml:"updateInterval" mapstructure:"updateInterval"`
	// Token, when set, is required on accessd's GET /metrics as a Bearer token or
	// a Basic password. Only accessd reads it: it serves /metrics on its own HTTP
	// port. The controller keeps its separate listener at Address and Path.
	Token string `json:"token" yaml:"token" mapstructure:"token"`
}

// DiagnosticsConfig configures the controller's opt-in read-only diagnostics
// page (a local HTTP status view for field install/troubleshooting). accessd
// ignores this section. Disabled by default; when enabled it serves /status
// (HTML) and /status.json on Address. The page is read-only — all control stays
// on the NATS command plane — but it exposes topology, so keep Address local.
type DiagnosticsConfig struct {
	Enabled bool   `json:"enabled" yaml:"enabled" mapstructure:"enabled"`
	Address string `json:"address" yaml:"address" mapstructure:"address"`
}

// PolicyConfig names the KV bucket that mirrors the policy graph, and configures
// the controller's two local snapshots: the always-on bindings snapshot and the
// optional last-known-config cache.
type PolicyConfig struct {
	Bucket   string         `json:"bucket" yaml:"bucket" mapstructure:"bucket"`
	Cache    CacheConfig    `json:"cache" yaml:"cache" mapstructure:"cache"`
	Bindings BindingsConfig `json:"bindings" yaml:"bindings" mapstructure:"bindings"`
}

// BindingsConfig configures the controller-side bindings snapshot: this box's
// portal hardware bindings (type, relay, inputs, lock type, reader address) and
// nothing else, written after every live sync. On a boot without a usable offline
// cache the controller arms its portals from it before policy arrives, so a
// maglock is locked rather than unpowered; it carries no posture and no
// credential, so every tap and lock command is still refused until policy syncs.
// Always on and controller-only; it has no maxAge because it grants nothing.
type BindingsConfig struct {
	Path string `json:"path" yaml:"path" mapstructure:"path"`
}

// CacheConfig configures the controller-side offline config cache: a local,
// on-disk snapshot of the last policy graph delivered over KV, so a controller
// that reboots while NATS is unreachable (leaf node down, or no network) still
// decides credentials from its last-known config instead of booting default-deny.
// Opt-in and controller-only; accessd ignores it.
//
// Safety is bounded by MaxAge: on boot, a snapshot older than MaxAge is refused
// and the box falls back to default-deny, so a credential revoked during a long
// outage can't keep working indefinitely off a stale cache. A missing, expired,
// or corrupt snapshot is always fail-secure (unchanged default-deny boot). Live
// KV always wins: once a sync lands, fresh policy overwrites the cache.
type CacheConfig struct {
	Enabled bool          `json:"enabled" yaml:"enabled" mapstructure:"enabled"`
	Path    string        `json:"path" yaml:"path" mapstructure:"path"`
	MaxAge  time.Duration `json:"maxAge" yaml:"maxAge" mapstructure:"maxAge"`
}

// EventsConfig names the JetStream audit stream. Its subjects are derived from
// the subjects app token (the {app}.*.evt.> subtree), not configured here.
type EventsConfig struct {
	Stream string `json:"stream" yaml:"stream" mapstructure:"stream"`
}

// StatusConfig names the KV bucket for the upward device-shadow channel. accessd
// creates it and watches it into the point_status projection; controllers bind it
// read-write and write their live state. accessd and every controller MUST use
// the same bucket name.
type StatusConfig struct {
	Bucket string `json:"bucket" yaml:"bucket" mapstructure:"bucket"`
}

// SubjectsConfig sets the app-discriminator segment every NATS subject carries
// (see internal/subjects). accessd and every controller MUST use the same app
// token, since they publish and subscribe to each other's traffic. Defaults to
// "acc".
type SubjectsConfig struct {
	App string `json:"app" yaml:"app" mapstructure:"app"`
}

// AccessdConfig is the central app's configuration. The PocketBase HTTP
// address is controlled by PocketBase's own `serve --http` flag, not here.
type AccessdConfig struct {
	// DataDir is the embedded PocketBase data directory.
	DataDir string `json:"dataDir" yaml:"dataDir" mapstructure:"dataDir"`
	// Code is the code of accessd's Thing on the platform (ADR 0008 rule 4). It
	// goes into the NATS service discovery metadata, which is how the console joins
	// the running process to its Thing. Empty skips discovery registration.
	Code string `json:"code" yaml:"code" mapstructure:"code"`
	// ControllerOfflineAfter is how long accessd tolerates silence from a
	// controller before marking it offline. Should exceed a controller's
	// HeartbeatInterval by a few intervals. Defaults to 45s.
	ControllerOfflineAfter time.Duration `json:"controllerOfflineAfter" yaml:"controllerOfflineAfter" mapstructure:"controllerOfflineAfter"`
	// AuditRetentionDays is how long control-plane audit rows (audit_logs, written
	// by internal/changelog) are kept before a daily prune deletes them. Unset
	// defaults to 365; an explicit 0 or a negative value disables pruning (keep
	// forever).
	AuditRetentionDays int `json:"auditRetentionDays" yaml:"auditRetentionDays" mapstructure:"auditRetentionDays"`
	// EventRetentionDays is how long door-activity rows (events, the rebuildable
	// projection of the ACC_EVENTS JetStream stream) are kept before a daily prune
	// deletes them. Unlike AuditRetentionDays, it defaults to 0 = keep forever
	// (opt-in), so an upgrade never silently deletes event history; set a positive
	// value to trim the projection. JetStream stays the system of record, so a
	// prune only shrinks the read model.
	EventRetentionDays int `json:"eventRetentionDays" yaml:"eventRetentionDays" mapstructure:"eventRetentionDays"`
	// WebhookURL, when set, enables the outbound webhook sink (internal/webhook): a
	// fourth durable on ACC_EVENTS that POSTs every pageable event as JSON here, so
	// an install can feed its own PagerDuty/Slack/ntfy/ITSM instead of relying on
	// email. Empty (the default) leaves the sink inert.
	//
	// Deliberately CONFIG rather than an operator-editable record. accessd POSTs
	// wherever this points, from inside the deployment's network, so it is a modest
	// SSRF surface; keeping it deploy-time means there is no API to abuse at all,
	// and it matches how the other outbound transport (PocketBase's SMTP settings)
	// is administered. The sink additionally never follows redirects.
	WebhookURL string `json:"webhookURL" yaml:"webhookURL" mapstructure:"webhookURL"`
}

// BrandingConfig points accessd at an optional operator branding overlay: a host
// directory whose files (theme.css, logo.svg, branding.json) accessd serves under
// /branding/*, letting an operator override the embedded app name, logo, and
// DaisyUI theme without rebuilding the binary. Empty (the default) = embedded
// defaults only; the route still serves silent empty fallbacks so a stock install
// never 404s. accessd-only — the controller ignores this section.
type BrandingConfig struct {
	Dir string `json:"dir" yaml:"dir" mapstructure:"dir"`
}

// ControllerConfig is the edge controller's configuration — just its identity.
// A controller holds the whole-org policy but only drives the portals assigned to
// it (the `controller` relation on portal records), so which doors it drives and
// their hardware bindings come from policy, not local config.
type ControllerConfig struct {
	// Code is this controller's stable code, matching a `controllers` record. The
	// controller arms the portals whose `controller` relation points at this code.
	Code string `json:"code" yaml:"code" mapstructure:"code"`
	// Location is the location code this controller belongs to (selects the
	// timezone and scopes the location-wide command/fire subscriptions).
	Location string `json:"location" yaml:"location" mapstructure:"location"`
	// HeartbeatInterval is how often this controller publishes a liveness
	// heartbeat to accessd. The publish ticker is a deliberate exception to the
	// controller's no-ticker rule, scoped to health reporting. Defaults to 15s.
	HeartbeatInterval time.Duration `json:"heartbeatInterval" yaml:"heartbeatInterval" mapstructure:"heartbeatInterval"`
	// Driver selects the portal hardware backend: "mock" (default — simulated, no
	// hardware) or "gpio" (real relays/inputs via the Linux GPIO character device).
	Driver string `json:"driver" yaml:"driver" mapstructure:"driver"`
	// Model is the controller hardware model, selecting the GPIO hardware profile
	// (logical relay/input index → physical line) and the RS485 serial port for the
	// OSDP reader. Required when Driver is "gpio" or Reader is "osdp" or "both"; must match a
	// model the hardware registry knows and the controllers record.
	Model string `json:"model" yaml:"model" mapstructure:"model"`
	// Reader selects the credential reader: "nats" (default — simulated taps over
	// NATS, for dev), "osdp" (a real OSDP reader on the model's RS485 bus), or
	// "both" (NATS taps for every portal plus OSDP for the portals that have a
	// physical reader — i.e. reader_address >= 0). The reader is independent of
	// Driver: an "osdp"/"both" reader can pair with any lock/door driver (the lock
	// relay and DPS/REX stay on GPIO/I2C). "osdp" and "both" require Model.
	Reader string `json:"reader" yaml:"reader" mapstructure:"reader"`
}

// The alarm notification sink (internal/notify) is intentionally config-free, like
// the entry-disarm sink: accessd always starts it, and it is inert unless both an
// alarm source (portals/areas.notify_on_alarm, locations.notify_fire) and an
// operator (users.notify) opt in — all UI-managed data, not config. The SMTP
// transport (host/port/credentials/sender) lives in PocketBase's own settings (the
// /_ admin "Mail settings").

// Load reads configuration from the given file path, layering in env vars
// (prefix SA_) and applying defaults. A missing config file is not an error —
// the app can run on defaults plus env vars.
func Load(path string) (*Config, error) {
	v := viper.New()

	// Only wire a config file if one actually exists. A missing file (including
	// the default path no one created) is fine — defaults + SA_ env vars apply.
	// Viper's ConfigFileNotFoundError only covers path search, not an explicit
	// SetConfigFile target, so we stat it ourselves.
	hasFile := false
	if path != "" {
		if _, statErr := os.Stat(path); statErr == nil {
			v.SetConfigFile(path)
			ext := filepath.Ext(path)
			v.SetConfigType(strings.TrimPrefix(ext, "."))
			hasFile = true
		}
	}

	v.SetEnvPrefix("SA") // e.g. SA_NATS_URLS, SA_CONTROLLER_LOCATION
	v.AutomaticEnv()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	// AutomaticEnv only resolves keys Viper already knows about; defaults are
	// applied by mutating the struct, so bind the env-overridable keys
	// explicitly so they work even when absent from the file.
	for _, key := range []string{
		"nats.urls", "nats.username", "nats.password", "nats.token",
		"nats.credsFile", "nats.nkeySeedFile",
		"nats.maxReconnects", "nats.reconnectWait",
		"nats.tls.enable", "nats.tls.certFile", "nats.tls.keyFile",
		"nats.tls.caFile", "nats.tls.insecure",
		"platform.url", "platform.identity", "platform.password",
		"platform.sessionFile", "platform.syncInterval", "platform.allowInsecure",
		"logging.level", "logging.encoding", "logging.outputPath",
		"metrics.enabled", "metrics.address", "metrics.path", "metrics.updateInterval", "metrics.token",
		"diagnostics.enabled", "diagnostics.address",
		"policy.bucket", "events.stream", "status.bucket", "subjects.app",
		"accessd.dataDir", "accessd.code", "accessd.controllerOfflineAfter",
		"accessd.auditRetentionDays", "accessd.eventRetentionDays", "accessd.webhookURL",
		"policy.cache.enabled", "policy.cache.path", "policy.cache.maxAge", "policy.bindings.path",
		"branding.dir",
		"controller.code", "controller.location", "controller.heartbeatInterval",
		"controller.driver", "controller.model", "controller.reader",
	} {
		_ = v.BindEnv(key)
	}

	if hasFile {
		if err := v.ReadInConfig(); err != nil {
			return nil, fmt.Errorf("failed to read config file: %w", err)
		}
	}

	var cfg Config
	setDefaults(&cfg)

	decodeHook := mapstructure.ComposeDecodeHookFunc(
		mapstructure.StringToTimeDurationHookFunc(),
		mapstructure.StringToSliceHookFunc(","),
	)
	if err := v.Unmarshal(&cfg, viper.DecodeHook(decodeHook)); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	if err := validate(&cfg); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	return &cfg, nil
}

func setDefaults(cfg *Config) {
	if len(cfg.NATS.URLs) == 0 {
		cfg.NATS.URLs = []string{DefaultNATSURL}
	}
	if cfg.NATS.MaxReconnects == 0 {
		cfg.NATS.MaxReconnects = -1 // retry forever
	}
	if cfg.NATS.ReconnectWait == 0 {
		cfg.NATS.ReconnectWait = DefaultReconnectWait
	}

	if cfg.Logging.Level == "" {
		cfg.Logging.Level = DefaultLogLevel
	}
	if cfg.Logging.Encoding == "" {
		cfg.Logging.Encoding = DefaultLogEncoding
	}
	if cfg.Logging.OutputPath == "" {
		cfg.Logging.OutputPath = DefaultLogOutput
	}

	if cfg.Metrics.Address == "" {
		cfg.Metrics.Address = DefaultMetricsAddress
	}
	if cfg.Metrics.Path == "" {
		cfg.Metrics.Path = DefaultMetricsPath
	}
	if cfg.Metrics.UpdateInterval == "" {
		cfg.Metrics.UpdateInterval = DefaultMetricsUpdateInterval
	}

	if cfg.Diagnostics.Address == "" {
		cfg.Diagnostics.Address = DefaultDiagnosticsAddress
	}

	if cfg.Policy.Bucket == "" {
		cfg.Policy.Bucket = DefaultPolicyBucket
	}
	// Offline config cache: fill path/maxAge unconditionally so an install can opt
	// in with just `enabled: true`. Gating this on Enabled never worked — defaults
	// run before the file is decoded, when Enabled is always false.
	if cfg.Policy.Cache.Path == "" {
		cfg.Policy.Cache.Path = DefaultPolicyCachePath
	}
	if cfg.Policy.Cache.MaxAge <= 0 {
		cfg.Policy.Cache.MaxAge = DefaultPolicyCacheMaxAge
	}
	if cfg.Policy.Bindings.Path == "" {
		cfg.Policy.Bindings.Path = DefaultPolicyBindingsPath
	}
	if cfg.Events.Stream == "" {
		cfg.Events.Stream = DefaultEventsStream
	}
	if cfg.Status.Bucket == "" {
		cfg.Status.Bucket = DefaultStatusBucket
	}
	if cfg.Subjects.App == "" {
		cfg.Subjects.App = subjects.DefaultApp
	}
	if cfg.Accessd.DataDir == "" {
		cfg.Accessd.DataDir = DefaultDataDir
	}
	// Liveness cadence/threshold. The offline window is three heartbeat intervals
	// so a single dropped heartbeat never flaps a controller offline.
	if cfg.Controller.HeartbeatInterval == 0 {
		cfg.Controller.HeartbeatInterval = 15 * time.Second
	}
	if cfg.Accessd.ControllerOfflineAfter == 0 {
		cfg.Accessd.ControllerOfflineAfter = 45 * time.Second
	}
	if cfg.Accessd.AuditRetentionDays == 0 {
		cfg.Accessd.AuditRetentionDays = 365
	}
	if cfg.Controller.Driver == "" {
		cfg.Controller.Driver = "mock"
	}
	if cfg.Controller.Reader == "" {
		cfg.Controller.Reader = "nats"
	}
}

func validate(cfg *Config) error {
	if len(cfg.NATS.URLs) == 0 {
		return fmt.Errorf("at least one NATS URL must be specified")
	}

	authCount := 0
	for _, set := range []bool{
		cfg.NATS.Username != "",
		cfg.NATS.Token != "",
		cfg.NATS.NKeySeedFile != "",
		cfg.NATS.CredsFile != "",
	} {
		if set {
			authCount++
		}
	}
	if authCount > 1 {
		return fmt.Errorf("only one NATS authentication method should be specified")
	}
	if cfg.Platform.Enabled() {
		// The platform writes the creds file, so it need not exist yet; it
		// must be the only auth method, since that file is what connects.
		if cfg.NATS.CredsFile == "" {
			return fmt.Errorf("platform.url is set but nats.credsFile is empty: the platform needs a path to write the creds file to")
		}
		if cfg.Platform.SyncInterval < 0 {
			return fmt.Errorf("platform.syncInterval must be positive, got %s", cfg.Platform.SyncInterval)
		}
	} else if cfg.NATS.CredsFile != "" {
		if _, err := os.Stat(cfg.NATS.CredsFile); os.IsNotExist(err) {
			return fmt.Errorf("NATS creds file does not exist: %s", cfg.NATS.CredsFile)
		}
	}
	if cfg.NATS.TLS.Enable {
		if (cfg.NATS.TLS.CertFile == "") != (cfg.NATS.TLS.KeyFile == "") {
			return fmt.Errorf("NATS TLS cert and key files must be provided together")
		}
	}

	validLevels := map[string]bool{"debug": true, "info": true, "warn": true, "error": true}
	if !validLevels[cfg.Logging.Level] {
		return fmt.Errorf("invalid log level: %s", cfg.Logging.Level)
	}

	if cfg.Metrics.UpdateInterval != "" {
		if _, err := time.ParseDuration(cfg.Metrics.UpdateInterval); err != nil {
			return fmt.Errorf("invalid metrics update interval %q: %w", cfg.Metrics.UpdateInterval, err)
		}
	}

	if cfg.Policy.Bucket == "" {
		return fmt.Errorf("policy.bucket cannot be empty")
	}
	if cfg.Status.Bucket == "" {
		return fmt.Errorf("status.bucket cannot be empty")
	}

	// The app token must be a single NATS token: subject parsing compares it
	// against a fixed segment, so a "." (or a wildcard / whitespace) would
	// silently break command and event routing.
	if cfg.Subjects.App == "" || strings.ContainsAny(cfg.Subjects.App, ". \t*>") {
		return fmt.Errorf("subjects.app must be a single NATS token (no '.', '*', '>', or whitespace): %q", cfg.Subjects.App)
	}

	// Controller hardware driver. The default ("mock") is set in setDefaults; only
	// "gpio" needs a model, which must name a profile the hardware registry knows.
	switch cfg.Controller.Driver {
	case "", "mock":
	case "gpio":
		if cfg.Controller.Model == "" {
			return fmt.Errorf("controller.model is required when controller.driver is \"gpio\"")
		}
	default:
		return fmt.Errorf("invalid controller.driver %q (want \"mock\" or \"gpio\")", cfg.Controller.Driver)
	}

	// Credential reader. The default ("nats") is set in setDefaults; "osdp" and
	// "both" need a model (the RS485 serial port lives in the model profile,
	// resolved in main).
	switch cfg.Controller.Reader {
	case "", "nats":
	case "osdp", "both":
		if cfg.Controller.Model == "" {
			return fmt.Errorf("controller.model is required when controller.reader is %q", cfg.Controller.Reader)
		}
	default:
		return fmt.Errorf("invalid controller.reader %q (want \"nats\", \"osdp\", or \"both\")", cfg.Controller.Reader)
	}
	return nil
}
