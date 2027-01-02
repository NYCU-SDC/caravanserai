package config

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"

	configutil "github.com/NYCU-SDC/summer/pkg/config"
	"github.com/joho/godotenv"
	"gopkg.in/yaml.v3"
)

// Config holds the runtime configuration for cara-server (control plane).
type Config struct {
	Debug            bool   `yaml:"debug"              envconfig:"DEBUG"`
	Host             string `yaml:"host"               envconfig:"HOST"`
	Port             string `yaml:"port"               envconfig:"PORT"`
	OtelCollectorUrl string `yaml:"otel_collector_url" envconfig:"OTEL_COLLECTOR_URL"`
	DatabaseURL      string `yaml:"database_url"       envconfig:"DATABASE_URL"`

	// Overlay networking is opt-in in 1.0 (CARA-74): cara-server joins the
	// Headscale mesh on startup only when both HeadscaleURL and PreauthKeyFile
	// are set, so that server→agent calls can reach agents on their overlay
	// IPs.  When both are empty the server runs on the underlay as before.
	HeadscaleURL string `yaml:"headscale_url" envconfig:"HEADSCALE_URL"`
	// PreauthKeyFile is the path to a file containing the Headscale pre-auth
	// key used to join the overlay.  The key itself is never logged.
	PreauthKeyFile string `yaml:"preauth_key_file" envconfig:"HEADSCALE_PREAUTH_KEY_FILE"`
	// OverlayHostname optionally overrides the hostname the server registers
	// with Headscale.  Defaults to "cara-server" when empty.
	OverlayHostname string `yaml:"overlay_hostname" envconfig:"OVERLAY_HOSTNAME"`
	// OverlayStateDir optionally overrides where tsnet persists node keys.
	// Defaults to a server-specific directory so it never collides with a
	// co-located cara-agent's tsnet state.
	OverlayStateDir string `yaml:"overlay_state_dir" envconfig:"OVERLAY_STATE_DIR"`

	// Headscale management API access (CARA-49). When both HeadscaleAPIURL and
	// HeadscaleAPIKey are set, cara-server exposes the /api/v1/overlay endpoints
	// (issue pre-auth keys, list/revoke nodes). When unset those endpoints
	// report that overlay administration is not configured. The API key is
	// secret and is never logged.
	HeadscaleAPIURL string `yaml:"headscale_api_url" envconfig:"HEADSCALE_API_URL"`
	HeadscaleAPIKey string `yaml:"headscale_api_key" envconfig:"HEADSCALE_API_KEY"`
	// HeadscaleUser is the Headscale user new pre-auth keys are created under.
	// Defaults to "cara-node".
	HeadscaleUser string `yaml:"headscale_user" envconfig:"HEADSCALE_USER"`

	// The object store given to a Node that joins with "cara-agent join", so its
	// Managed volume backups need no settings there. Empty NodeS3Endpoint gives
	// none. Nodes get these credentials, so they must reach only the backup
	// bucket, never the one holding the leader lease.
	NodeS3Endpoint  string `yaml:"node_s3_endpoint"   envconfig:"NODE_S3_ENDPOINT"`
	NodeS3Bucket    string `yaml:"node_s3_bucket"     envconfig:"NODE_S3_BUCKET"`
	NodeS3Region    string `yaml:"node_s3_region"     envconfig:"NODE_S3_REGION"`
	NodeS3AccessKey string `yaml:"node_s3_access_key" envconfig:"NODE_S3_ACCESS_KEY"`
	NodeS3SecretKey string `yaml:"node_s3_secret_key" envconfig:"NODE_S3_SECRET_KEY"`
	NodeS3CAFile    string `yaml:"node_s3_ca_file"    envconfig:"NODE_S3_CA_FILE"`

	// DNSRecordsFile is the Headscale extra records file cara-server writes
	// (CARA-128). Setting it publishes each Project's ingress hostname to the
	// devices on the overlay; empty publishes nothing. Headscale must read the
	// same file through dns.extra_records_path.
	DNSRecordsFile string `yaml:"dns_records_file" envconfig:"DNS_RECORDS_FILE"`
	// DNSBaseDomain limits which hostnames are published: only names below it.
	// Required with DNSRecordsFile, because a published name overrides public
	// DNS on every overlay device.
	DNSBaseDomain string `yaml:"dns_base_domain" envconfig:"DNS_BASE_DOMAIN"`

	// TerminatingTimeout is how long a Terminating Project's Node may stay
	// NotReady before the Project is marked TerminationBlocked. Zero means the
	// controller's default (10m). It only decides when the stuck deletion is
	// reported; the record is kept either way.
	TerminatingTimeout time.Duration `yaml:"terminating_timeout" envconfig:"TERMINATING_TIMEOUT"`

	// RunningGracePeriod is how long a Running Project may stay on a NotReady
	// Node before its release is attempted. Zero means the controller's default
	// (3m).
	RunningGracePeriod time.Duration `yaml:"running_grace_period" envconfig:"RUNNING_GRACE_PERIOD"`

	// GraceExpiredRelease moves a Project with no Managed volume, or with a
	// committed backup to restore from, off a Node that stayed NotReady past the
	// grace period, with no proof it stopped. A partitioned Node keeps its copy
	// running until it reconnects (ADR-0024).
	// The assignment fence refuses the returning Agent's stale writes.
	GraceExpiredRelease bool `yaml:"grace_expired_release" envconfig:"GRACE_EXPIRED_RELEASE"`

	// BreakGlassTokenFile names a file holding the break-glass admin token
	// (ADR-0031). It authenticates as user:break-glass, and is how the first
	// tokens are issued and how an operator gets in when nothing else works.
	// Empty configures none. The token is read from a file, not a flag or an
	// environment variable, to keep it out of process listings.
	BreakGlassTokenFile string `yaml:"break_glass_token_file" envconfig:"BREAK_GLASS_TOKEN_FILE"`

	// PostgresDifferentialImage is the image reference a PostgresDifferential
	// volume's service must use. Empty means the published one,
	// ghcr.io/nycu-sdc/cara-postgres:16. Set it where that image cannot be
	// pulled, for example a development environment using a copy pushed to
	// another registry; Agents pull whatever the manifest names, so manifests
	// in that environment name the same reference.
	PostgresDifferentialImage string `yaml:"postgres_differential_image" envconfig:"POSTGRES_DIFFERENTIAL_IMAGE"`

	// DefaultBackupInterval is the backup interval a Project with a Managed
	// volume and no spec.backup gets when it is created or updated (ADR-0029).
	// Zero means 24h. A Project's own spec.backup wins, and
	// spec.backup.disabled turns backup off for that Project.
	DefaultBackupInterval time.Duration `yaml:"default_backup_interval" envconfig:"DEFAULT_BACKUP_INTERVAL"`

	// Leader lease (CARA-71, ADR-0037). Setting LeaseS3Endpoint configures the
	// object store holding lease.json; leaving it empty keeps the single-server
	// behaviour. It is kept apart from the Agents' backup bucket and
	// credentials: whoever can write lease.json decides which server Agents
	// and caractl talk to, so only the servers that may become leader should
	// hold these credentials. The secret key is read from the config file or
	// the environment, never a flag, to keep it out of process listings.
	LeaseS3Endpoint  string `yaml:"lease_s3_endpoint"   envconfig:"LEASE_S3_ENDPOINT"`
	LeaseS3Bucket    string `yaml:"lease_s3_bucket"     envconfig:"LEASE_S3_BUCKET"`
	LeaseS3Region    string `yaml:"lease_s3_region"     envconfig:"LEASE_S3_REGION"`
	LeaseS3AccessKey string `yaml:"lease_s3_access_key" envconfig:"LEASE_S3_ACCESS_KEY"`
	LeaseS3SecretKey string `yaml:"lease_s3_secret_key" envconfig:"LEASE_S3_SECRET_KEY"`
	LeaseS3CAFile    string `yaml:"lease_s3_ca_file"    envconfig:"LEASE_S3_CA_FILE"`
	// LeaseS3Key is the object key of lease.json. Empty means
	// cara/v1/control-plane/lease.json.
	LeaseS3Key string `yaml:"lease_s3_key" envconfig:"LEASE_S3_KEY"`
	// ServerID is this server's identity in the lease. Empty means the
	// hostname.
	ServerID string `yaml:"server_id" envconfig:"SERVER_ID"`
	// AdvertiseURL is where Agents and caractl reach this server once it holds
	// the lease: its underlay address (ADR-0010). Required with a lease.
	AdvertiseURL string `yaml:"advertise_url" envconfig:"SERVER_ADVERTISE_URL"`

	// configFileError is why a config file named explicitly could not be used.
	configFileError error
}

// Load reads cara-server config from file → env → flags (later sources win).
func Load() (Config, *LogBuffer) {
	logger := NewConfigLogger()

	cfg := &Config{
		Debug: false,
		Host:  "0.0.0.0",
		Port:  "8080",
	}

	var err error

	path, explicit := resolveConfigPath(os.Args[1:])
	cfg, err = FromFile(path, cfg, logger)
	if err != nil {
		logger.Warn("Failed to load config from file", err, map[string]string{"path": path})
	}
	fileErr := explicitFileError(explicit, err)

	cfg, err = FromEnv(cfg, logger)
	if err != nil {
		logger.Warn("Failed to load config from env", err, map[string]string{"path": ".env"})
	}

	cfg, err = FromFlags(cfg)
	if err != nil {
		logger.Warn("Failed to load config from flags", err, nil)
	}

	cfg.configFileError = fileErr
	return *cfg, logger
}

func FromFile(filePath string, cfg *Config, logger *LogBuffer) (*Config, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return cfg, err
	}
	defer func() {
		if cerr := file.Close(); cerr != nil {
			logger.Warn("Failed to close config file", cerr, map[string]string{"path": filePath})
		}
	}()

	fileConfig := Config{}
	if err := yaml.NewDecoder(file).Decode(&fileConfig); err != nil {
		return cfg, err
	}

	return configutil.Merge[Config](cfg, &fileConfig)
}

func FromEnv(cfg *Config, logger *LogBuffer) (*Config, error) {
	if err := godotenv.Overload(); err != nil {
		if os.IsNotExist(err) {
			logger.Warn("No .env file found", err, map[string]string{"path": ".env"})
		} else {
			return nil, err
		}
	}

	envConfig := &Config{
		Debug:               os.Getenv("DEBUG") == "true",
		Host:                os.Getenv("HOST"),
		Port:                os.Getenv("PORT"),
		OtelCollectorUrl:    os.Getenv("OTEL_COLLECTOR_URL"),
		DatabaseURL:         os.Getenv("DATABASE_URL"),
		HeadscaleURL:        os.Getenv("HEADSCALE_URL"),
		PreauthKeyFile:      os.Getenv("HEADSCALE_PREAUTH_KEY_FILE"),
		OverlayHostname:     os.Getenv("OVERLAY_HOSTNAME"),
		OverlayStateDir:     os.Getenv("OVERLAY_STATE_DIR"),
		HeadscaleAPIURL:     os.Getenv("HEADSCALE_API_URL"),
		HeadscaleAPIKey:     os.Getenv("HEADSCALE_API_KEY"),
		HeadscaleUser:       os.Getenv("HEADSCALE_USER"),
		DNSRecordsFile:      os.Getenv("DNS_RECORDS_FILE"),
		DNSBaseDomain:       os.Getenv("DNS_BASE_DOMAIN"),
		BreakGlassTokenFile: os.Getenv("BREAK_GLASS_TOKEN_FILE"),
		GraceExpiredRelease: os.Getenv("GRACE_EXPIRED_RELEASE") == "true",

		PostgresDifferentialImage: os.Getenv("POSTGRES_DIFFERENTIAL_IMAGE"),

		NodeS3Endpoint:  os.Getenv("NODE_S3_ENDPOINT"),
		NodeS3Bucket:    os.Getenv("NODE_S3_BUCKET"),
		NodeS3Region:    os.Getenv("NODE_S3_REGION"),
		NodeS3AccessKey: os.Getenv("NODE_S3_ACCESS_KEY"),
		NodeS3SecretKey: os.Getenv("NODE_S3_SECRET_KEY"),
		NodeS3CAFile:    os.Getenv("NODE_S3_CA_FILE"),

		LeaseS3Endpoint:  os.Getenv("LEASE_S3_ENDPOINT"),
		LeaseS3Bucket:    os.Getenv("LEASE_S3_BUCKET"),
		LeaseS3Region:    os.Getenv("LEASE_S3_REGION"),
		LeaseS3AccessKey: os.Getenv("LEASE_S3_ACCESS_KEY"),
		LeaseS3SecretKey: os.Getenv("LEASE_S3_SECRET_KEY"),
		LeaseS3CAFile:    os.Getenv("LEASE_S3_CA_FILE"),
		LeaseS3Key:       os.Getenv("LEASE_S3_KEY"),
		ServerID:         os.Getenv("SERVER_ID"),
		AdvertiseURL:     os.Getenv("SERVER_ADVERTISE_URL"),
	}

	if raw := os.Getenv("RUNNING_GRACE_PERIOD"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil {
			envConfig.RunningGracePeriod = d
		} else {
			logger.Warn("Invalid RUNNING_GRACE_PERIOD, ignoring", err, map[string]string{"value": raw})
		}
	}

	if raw := os.Getenv("DEFAULT_BACKUP_INTERVAL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			envConfig.DefaultBackupInterval = d
		} else {
			logger.Warn("Invalid DEFAULT_BACKUP_INTERVAL, ignoring", err, map[string]string{"value": raw})
		}
	}

	if raw := os.Getenv("TERMINATING_TIMEOUT"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil {
			envConfig.TerminatingTimeout = d
		} else {
			logger.Warn("Invalid TERMINATING_TIMEOUT, ignoring", err, map[string]string{"value": raw})
		}
	}

	return configutil.Merge[Config](cfg, envConfig)
}

func FromFlags(cfg *Config) (*Config, error) {
	flagConfig := &Config{}
	flag.BoolVar(&flagConfig.Debug, "debug", false, "enable debug mode")
	flag.StringVar(&flagConfig.Host, "host", "", "listen host")
	flag.StringVar(&flagConfig.Port, "port", "", "listen port")
	flag.StringVar(&flagConfig.OtelCollectorUrl, "otel_collector_url", "", "OpenTelemetry collector URL")
	flag.StringVar(&flagConfig.DatabaseURL, "database_url", "", "PostgreSQL connection URL")
	flag.StringVar(&flagConfig.HeadscaleURL, "headscale-url", "", "Headscale control-plane URL to join on startup (enables overlay networking)")
	flag.StringVar(&flagConfig.PreauthKeyFile, "preauth-key-file", "", "path to a file containing the Headscale pre-auth key")
	flag.StringVar(&flagConfig.OverlayHostname, "overlay-hostname", "", "hostname to register with Headscale (default: cara-server)")
	flag.StringVar(&flagConfig.OverlayStateDir, "overlay-state-dir", "", "directory where tsnet persists overlay node keys (default: per-user cara-server dir)")
	flag.StringVar(&flagConfig.HeadscaleAPIURL, "headscale-api-url", "", "Headscale management API URL (enables overlay admin endpoints)")
	flag.StringVar(&flagConfig.HeadscaleAPIKey, "headscale-api-key", "", "Headscale management API key")
	flag.StringVar(&flagConfig.HeadscaleUser, "headscale-user", "", "Headscale user new pre-auth keys are created under (default: cara-node)")
	flag.StringVar(&flagConfig.DNSRecordsFile, "dns-records-file", "", "Headscale extra records file to publish Project hostnames in (needs dns-base-domain)")
	flag.StringVar(&flagConfig.DNSBaseDomain, "dns-base-domain", "", "publish only hostnames below this domain")
	flag.DurationVar(&flagConfig.TerminatingTimeout, "terminating-timeout", 0, "how long a Terminating project's node may be NotReady before the deletion is reported blocked (default: 10m)")
	flag.DurationVar(&flagConfig.RunningGracePeriod, "running-grace-period", 0, "how long a Running Project may stay on a NotReady node before its release is attempted (default: 3m)")
	flag.BoolVar(&flagConfig.GraceExpiredRelease, "grace-expired-release", false, "move Projects off a node that stayed NotReady past the grace period; one with a Managed volume needs a committed backup")
	flag.DurationVar(&flagConfig.DefaultBackupInterval, "default-backup-interval", 0, "backup interval of a Project with a Managed volume and no spec.backup (default: 24h)")
	flag.StringVar(&flagConfig.BreakGlassTokenFile, "break-glass-token-file", "", "file holding the break-glass admin token")
	flag.StringVar(&flagConfig.LeaseS3Endpoint, "lease-s3-endpoint", "", "object store holding the leader lease, http:// or https:// (enables the leader lease)")
	flag.StringVar(&flagConfig.LeaseS3Bucket, "lease-s3-bucket", "", "bucket holding the leader lease")
	flag.StringVar(&flagConfig.LeaseS3Key, "lease-s3-key", "", "object key of the leader lease (default: cara/v1/control-plane/lease.json)")
	flag.StringVar(&flagConfig.ServerID, "server-id", "", "this server's identity in the leader lease (default: hostname)")
	flag.StringVar(&flagConfig.AdvertiseURL, "advertise-url", "", "underlay URL Agents and caractl reach this server at when it holds the lease")
	flag.String(configFlag, "", configFlagUsage)
	flag.Parse()
	return configutil.Merge[Config](cfg, flagConfig)
}

// LeaseEnabled reports whether a leader lease is configured.
func (c *Config) LeaseEnabled() bool { return c.LeaseS3Endpoint != "" }

// LeaseS3 is the lease's object store in the shape the Agents' backup store
// uses, so both are validated and dialled the same way.
func (c *Config) LeaseS3() S3Config {
	return S3Config{
		Endpoint:  c.LeaseS3Endpoint,
		Bucket:    c.LeaseS3Bucket,
		Region:    c.LeaseS3Region,
		AccessKey: c.LeaseS3AccessKey,
		SecretKey: c.LeaseS3SecretKey,
		CAFile:    c.LeaseS3CAFile,
	}
}

// ResolvedServerID is ServerID, or the hostname when it is empty.
func (c *Config) ResolvedServerID() (string, error) {
	if c.ServerID != "" {
		return c.ServerID, nil
	}
	host, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("server_id is empty and the hostname cannot be read: %w", err)
	}
	if host == "" {
		return "", errors.New("server_id is empty and the hostname is empty")
	}
	return host, nil
}

// validateDNS checks the DNS settings: both or neither, so a server never
// publishes names without a limit, or silently publishes none.
func (c *Config) validateDNS() error {
	if c.DNSRecordsFile == "" && c.DNSBaseDomain == "" {
		return nil
	}
	if c.DNSRecordsFile == "" || c.DNSBaseDomain == "" {
		return errors.New("dns_records_file and dns_base_domain must be set together")
	}
	if !v1.ValidDomain(c.DNSBaseDomain) {
		return fmt.Errorf("dns_base_domain %q must be a lowercase DNS domain", c.DNSBaseDomain)
	}
	return nil
}

// validateLease checks the leader lease settings: all or nothing, so a
// half-configured lease fails at startup instead of silently running a
// second, unprotected server.
func (c *Config) validateLease() error {
	if !c.LeaseEnabled() {
		if c.LeaseS3Bucket != "" || c.LeaseS3AccessKey != "" || c.LeaseS3SecretKey != "" ||
			c.LeaseS3Key != "" || c.LeaseS3CAFile != "" || c.LeaseS3Region != "" {
			return errors.New("lease_s3_endpoint is required when any other lease_s3_* setting is set")
		}
		return nil
	}
	s3 := c.LeaseS3()
	if err := s3.Validate(); err != nil {
		return fmt.Errorf("leader lease: %w", err)
	}
	if c.AdvertiseURL == "" {
		return errors.New("advertise_url is required with a leader lease: it is the address Agents and caractl will use to reach this server")
	}
	u, err := url.Parse(c.AdvertiseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("advertise_url %q must be an absolute http:// or https:// URL", c.AdvertiseURL)
	}
	return nil
}
