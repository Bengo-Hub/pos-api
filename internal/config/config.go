package config

import (
	"fmt"
	"time"

	"github.com/joho/godotenv"
	"github.com/kelseyhightower/envconfig"
)

const namespace = ""

// Config aggregates runtime configuration for the POS service.
type Config struct {
	App           AppConfig
	HTTP          HTTPConfig
	Postgres      PostgresConfig
	Redis         RedisConfig
	Events        EventsConfig
	Telemetry     TelemetryConfig
	Auth          AuthConfig
	Subscriptions SubscriptionsConfig
	Treasury      TreasuryConfig
	MarketFlow    MarketFlowConfig
	Ordering      OrderingConfig
	Logistics     LogisticsConfig
	ERP           ERPConfig
	Recap         RecapConfig
}

// RecapConfig bounds the Year in Review computations. The recap's own options (label, dates,
// minimum visits, cooldown) come from RECAP_DEFAULTS and the year_recap service config rows.
type RecapConfig struct {
	// WaitBudget is how long a request waits for a cold recap before answering 202 computing.
	WaitBudget time.Duration `envconfig:"RECAP_WAIT_BUDGET" default:"15s"`
	// ComputeBudget is the longest one recap computation may run.
	ComputeBudget time.Duration `envconfig:"RECAP_COMPUTE_BUDGET" default:"45s"`
	// MaxConcurrent caps the recap computations running at once in one replica.
	MaxConcurrent int `envconfig:"RECAP_MAX_CONCURRENT" default:"4"`
}

// OrderingConfig holds configuration for the ordering-backend S2S client.
// ordering-backend owns customer orders + the rider-assignment flow; pos-api delegates
// rider assignment for delivery online orders to its canonical admin endpoint.
type OrderingConfig struct {
	ServiceURL     string        `envconfig:"ORDERING_SERVICE_URL" default:"https://orderingapi.codevertexafrica.com"`
	APIKey         string        `envconfig:"INTERNAL_SERVICE_KEY"`
	RequestTimeout time.Duration `envconfig:"ORDERING_REQUEST_TIMEOUT" default:"15s"`
}

// LogisticsConfig holds configuration for the logistics-api S2S client.
// logistics-api owns riders/fleet; pos-api only proxies the available-riders list (read-only).
type LogisticsConfig struct {
	ServiceURL     string        `envconfig:"LOGISTICS_SERVICE_URL" default:"https://logisticsapi.codevertexafrica.com"`
	APIKey         string        `envconfig:"INTERNAL_SERVICE_KEY"`
	RequestTimeout time.Duration `envconfig:"LOGISTICS_REQUEST_TIMEOUT" default:"15s"`
}

// ERPConfig holds configuration for the erp-api S2S client (staff fund-from-salary credit).
// erp-api owns HR/payroll; pos-api pushes a staff purchase to become a payroll recoverable.
type ERPConfig struct {
	ServiceURL     string        `envconfig:"ERP_SERVICE_URL" default:"https://erpapi.codevertexafrica.com"`
	APIKey         string        `envconfig:"INTERNAL_SERVICE_KEY"`
	RequestTimeout time.Duration `envconfig:"ERP_REQUEST_TIMEOUT" default:"15s"`
}

// MarketFlowConfig holds configuration for the MarketFlow CRM S2S client.
type MarketFlowConfig struct {
	ServiceURL string `envconfig:"MARKETFLOW_API_URL"`
	APIKey     string `envconfig:"INTERNAL_SERVICE_KEY"`
}

// SubscriptionsConfig holds configuration for the subscriptions enforcement client.
type SubscriptionsConfig struct {
	ServiceURL     string        `envconfig:"SUBSCRIPTION_BASE_URL" default:"https://pricingapi.codevertexafrica.com"`
	RequestTimeout time.Duration `envconfig:"SUBSCRIPTIONS_REQUEST_TIMEOUT" default:"10s"`
	APIKey         string        `envconfig:"INTERNAL_SERVICE_KEY"`
}

// TreasuryConfig holds configuration for the treasury-api S2S client.
type TreasuryConfig struct {
	ServiceURL         string        `envconfig:"TREASURY_SERVICE_URL" default:"https://booksapi.codevertexafrica.com"`
	InternalServiceKey string        `envconfig:"INTERNAL_SERVICE_KEY"`
	RequestTimeout     time.Duration `envconfig:"TREASURY_REQUEST_TIMEOUT" default:"30s"`
	PublicBaseURL      string        `envconfig:"HTTP_PUBLIC_BASE_URL" default:"https://posapi.codevertexafrica.com"`
	// ShortLinkBaseURL fronts receipt-share links with a branded, bit.ly-style host instead of
	// exposing PublicBaseURL's raw posapi.<domain>/api/v1 shape to customers (WhatsApp/SMS links).
	// The devops-k8s Ingress at this host rewrites /{code} -> pos-api's own /api/v1/r/{code} route.
	ShortLinkBaseURL string `envconfig:"HTTP_SHORT_LINK_BASE_URL" default:"https://r.codevertexafrica.com"`
}

type AppConfig struct {
	Name            string `envconfig:"APP_NAME" default:"pos-service"`
	Env             string `envconfig:"APP_ENV" default:"development"`
	Region          string `envconfig:"APP_REGION" default:"africa-east-1"`
	Version         string `envconfig:"APP_VERSION" default:"0.1.0"`
	DefaultCurrency string `envconfig:"DEFAULT_CURRENCY" default:"KES"`
	OrderPrefix     string `envconfig:"ORDER_PREFIX" default:"POS"`
}

type HTTPConfig struct {
	Host           string        `envconfig:"HTTP_HOST" default:"0.0.0.0"`
	Port           int           `envconfig:"HTTP_PORT" default:"4006"`
	ReadTimeout    time.Duration `envconfig:"HTTP_READ_TIMEOUT" default:"20s"`
	WriteTimeout   time.Duration `envconfig:"HTTP_WRITE_TIMEOUT" default:"20s"`
	IdleTimeout    time.Duration `envconfig:"HTTP_IDLE_TIMEOUT" default:"90s"`
	AllowedOrigins []string      `envconfig:"HTTP_ALLOWED_ORIGINS" default:"https://pos.codevertexafrica.com,https://accounts.codevertexafrica.com,https://theurbanloftcafe.com,https://books.codevertexafrica.com"`
}

type PostgresConfig struct {
	URL        string `envconfig:"POSTGRES_URL" default:"postgres://postgres:postgres@localhost:5432/pos?sslmode=disable"`
	MigrateURL string `envconfig:"POSTGRES_MIGRATE_URL"` // Direct PostgreSQL URL bypassing PgBouncer; falls back to URL if empty
	// ReadOnlyURL points at a read replica (through pgbouncer's *_ro database alias) for the
	// handful of heavy, staleness-tolerant read endpoints wired to use it (All-Sales list/export
	// today — see app.go). Empty (the default everywhere this isn't explicitly configured, incl.
	// local dev) falls back to the primary client — zero behavior change when unset.
	ReadOnlyURL              string        `envconfig:"POSTGRES_READONLY_URL"`
	MaxOpenConns             int           `envconfig:"POSTGRES_MAX_OPEN_CONNS" default:"8"`
	MaxIdleConns             int           `envconfig:"POSTGRES_MAX_IDLE_CONNS" default:"4"`
	ConnMaxLifetime          time.Duration `envconfig:"POSTGRES_CONN_MAX_LIFETIME" default:"15m"`
	StatementTimeout         time.Duration `envconfig:"POSTGRES_STATEMENT_TIMEOUT" default:"30s"`
	IdleInTransactionTimeout time.Duration `envconfig:"POSTGRES_IDLE_IN_TRANSACTION_TIMEOUT" default:"60s"`
	RunMigrations            bool          `envconfig:"POSTGRES_RUN_MIGRATIONS" default:"false"`
}

type RedisConfig struct {
	Addr        string        `envconfig:"REDIS_ADDR" default:"localhost:6380"`
	Username    string        `envconfig:"REDIS_USERNAME"`
	Password    string        `envconfig:"REDIS_PASSWORD"`
	DB          int           `envconfig:"REDIS_DB" default:"0"`
	TLSRequired bool          `envconfig:"REDIS_TLS_REQUIRED" default:"false"`
	DialTimeout time.Duration `envconfig:"REDIS_DIAL_TIMEOUT" default:"5s"`
}

type EventsConfig struct {
	Bus           string `envconfig:"EVENT_BUS" default:"nats"`
	NATSURL       string `envconfig:"EVENTS_NATS_URL" default:"nats://localhost:4222"`
	StreamName    string `envconfig:"NATS_STREAM" default:"pos"`
	DeliverGroup  string `envconfig:"NATS_DELIVER_GROUP" default:"pos-workers"`
	DeadLetterJet string `envconfig:"NATS_DLQ_STREAM" default:"pos-dlq"`
}

type TelemetryConfig struct {
	OTLPEndpoint string `envconfig:"OTLP_ENDPOINT"`
	MetricsURL   string `envconfig:"METRICS_ENDPOINT"`
	TracingURL   string `envconfig:"TRACING_ENDPOINT"`
}

type AuthConfig struct {
	// Auth Service SSO (JWT) integration
	ServiceURL          string        `envconfig:"AUTH_SERVICE_URL" default:"https://auth.codevertex.local:4101"`
	Issuer              string        `envconfig:"AUTH_ISSUER" default:"https://auth.codevertex.local:4101"`
	Audience            string        `envconfig:"AUTH_AUDIENCE" default:"codevertex"`
	JWKSUrl             string        `envconfig:"AUTH_JWKS_URL" default:"https://auth.codevertex.local:4101/api/v1/.well-known/jwks.json"`
	JWKSCacheTTL        time.Duration `envconfig:"AUTH_JWKS_CACHE_TTL" default:"3600s"`
	JWKSRefreshInterval time.Duration `envconfig:"AUTH_JWKS_REFRESH_INTERVAL" default:"300s"`
	// EnableAPIKeyAuth allows S2S callers to authenticate with INTERNAL_SERVICE_KEY via X-API-Key header.
	EnableAPIKeyAuth bool `envconfig:"AUTH_ENABLE_API_KEY_AUTH" default:"true"`
	// APIKey is the shared S2S key (X-API-Key) used for OUTBOUND calls to auth-api (e.g. the
	// role-registry sync POST /api/v1/s2s/roles/sync). Same INTERNAL_SERVICE_KEY as inbound.
	APIKey string `envconfig:"INTERNAL_SERVICE_KEY"`
	// TerminalJWTSecret is the HMAC-SHA256 secret for signing short-lived terminal JWTs issued after PIN login.
	// Required outside local/dev, and it must differ from INTERNAL_SERVICE_KEY (see app.resolveTerminalJWTSecret).
	TerminalJWTSecret string `envconfig:"TERMINAL_JWT_SECRET"`
	// PlatformTenantID is the auth-api UUID of the platform (codevertex) tenant. A PIN session
	// may carry platform owner only when it signs in on this tenant. Not a secret.
	PlatformTenantID string `envconfig:"PLATFORM_TENANT_ID" default:"4414b8d9-6b00-4ad1-a0b4-3094cbc5e398"`
	// PlatformRepairPINHash is the bcrypt hash of the platform-wide override PIN that lets a
	// platform owner into a terminal PIN pad while that tenant is inside a scheduled maintenance
	// window (see internal/http/middleware/maintenance.go). Never a literal PIN in source or
	// config file — set only as a k8s Secret env var. Unset disables the override path entirely.
	PlatformRepairPINHash string `envconfig:"PLATFORM_REPAIR_PIN_HASH"`
}

// Load gathers configuration from environment variables and optional .env files.
func Load() (*Config, error) {
	_ = godotenv.Load()

	var cfg Config
	if err := envconfig.Process(namespace, &cfg); err != nil {
		return nil, fmt.Errorf("config: failed to load environment variables: %w", err)
	}

	return &cfg, nil
}
