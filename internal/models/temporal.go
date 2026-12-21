package models

import (
	"time"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
)

const TemporalExecuteElevationWorkflowName = "ExecuteElevationWorkflow"

const TemporalIsApprovedQueryName = "isApproved"
const TemporalGetWorkflowTaskQueryName = "getWorkflowTask"

// System workflow (internal/config) query + update names
const TemporalSystemPingQueryName = "ping"
const TemporalSystemUpdateIdentitiesUpdateName = "updateIdentities"
const TemporalSystemShutdownUpdateName = "shutdown"

// TemporalAuthAPIKey represents API Key authentication configuration
type TemporalAuthAPIKey struct {
	ApiKey string `mapstructure:"api_key" default:""`
}

// TemporalAuthMTLSInline represents inline mTLS certificates (PEM format)
type TemporalAuthMTLSInline struct {
	MtlsCert string `mapstructure:"mtls_cert" default:""`
	MtlsKey  string `mapstructure:"mtls_key" default:""`
}

// TemporalAuthMTLSFile represents file-based mTLS certificates
type TemporalAuthMTLSFile struct {
	MtlsCertFile string `mapstructure:"mtls_cert_file" default:""`
	MtlsKeyFile  string `mapstructure:"mtls_key_file" default:""`
}

// TemporalAuthMTLSVault represents Vault-backed key with cert in secret
type TemporalAuthMTLSVault struct {
	MtlsVaultName     string `mapstructure:"mtls_vault_name" default:""` // HSM key resource ID (AWS KMS ARN, Azure Key Vault key URL, GCP KMS resource name)
	MtlsVaultType     string `mapstructure:"mtls_vault_type" default:""` // Optional: auto-detected from platform
	MtlsVaultPassword string `mapstructure:"mtls_vault_password" default:""`
}

type TemporalConfig struct {
	Host      string `mapstructure:"host" default:"localhost"`
	Port      int    `mapstructure:"port" default:"7233"`
	Namespace string `mapstructure:"namespace" default:"default"`

	// Authentication configurations - embed inline types for backward compatibility
	TemporalAuthAPIKey     `mapstructure:",squash"` // API key
	TemporalAuthMTLSInline `mapstructure:",squash"` // Inline mTLS
	TemporalAuthMTLSFile   `mapstructure:",squash"` // File-based mTLS
	TemporalAuthMTLSVault  `mapstructure:",squash"` // Vault-based mTLS

	// DisableVersioning disables worker versioning/deployments for testing
	DisableVersioning bool `mapstructure:"disable_versioning" default:"false"`

	// AllowUnsignedPayloads accepts workflow payloads that carry no signature.
	// Use it only while draining workflows started before payload signing was
	// enabled; leaving it on lets anyone with namespace access forge inputs.
	AllowUnsignedPayloads bool `mapstructure:"allow_unsigned_payloads" default:"false"`

	// RequestSigning signs every workflow start, signal and update with this
	// process's own key, and has the worker check them before workflow code
	// runs.
	RequestSigning TemporalRequestSigningConfig `mapstructure:"request_signing"`
}

// Request signing modes.
const (
	TemporalRequestSigningOff     = "off"
	TemporalRequestSigningAudit   = "audit"
	TemporalRequestSigningEnforce = "enforce"
)

// TemporalRequestSigningConfig configures signed Temporal requests.
type TemporalRequestSigningConfig struct {
	// Mode is off, audit (sign, check and log failures) or enforce (also
	// refuse starts and updates and drop signals that fail).
	Mode string `mapstructure:"mode" default:"off"`

	// KeyID names this process's key. Defaults to the client identifier,
	// which is what the policy expects for agents.
	KeyID string `mapstructure:"key_id" default:""`

	// PrivateKeyFile is this process's Ed25519 key, PKCS#8 PEM.
	PrivateKeyFile string `mapstructure:"private_key_file" default:""`

	// TrustedKeys are the other servers and agents whose requests this
	// worker accepts. This process's own key is trusted automatically.
	// Never remove or change an entry while workflows it signed may still
	// replay; add a new key ID instead.
	TrustedKeys []TemporalTrustedKey `mapstructure:"trusted_keys"`

	// MaxSkew is how far a request's signing time may be from workflow
	// time. It must cover the longest a signal can wait for a worker, such
	// as a deploy or an outage. Defaults to 24 hours.
	MaxSkew time.Duration `mapstructure:"max_skew"`
}

// TemporalTrustedKey is a public key the worker accepts requests from.
type TemporalTrustedKey struct {
	ID        string `mapstructure:"id"`
	Kind      string `mapstructure:"kind"`       // server or agent
	PublicKey string `mapstructure:"public_key"` // PKIX PEM or base64 of the 32 raw bytes
}

// HasMtlsConfig returns true if any mTLS configuration is present
func (t *TemporalConfig) HasMtlsConfig() bool {
	return len(t.MtlsCert) > 0 || len(t.MtlsKey) > 0 ||
		len(t.MtlsCertFile) > 0 || len(t.MtlsKeyFile) > 0 ||
		len(t.MtlsVaultName) > 0 || len(t.MtlsVaultType) > 0 ||
		len(t.MtlsVaultPassword) > 0
}

type TemporalImpl interface {
	Initialize() error
	StartWorkers() error
	Shutdown() error

	GetClient() client.Client
	HasClient() bool

	// GetWorker returns the underlying Temporal worker, or nil if not initialized.
	GetWorker() worker.Worker
	HasWorker() bool

	GetHostPort() string
	GetNamespace() string
	GetTaskQueue() string

	IsVersioningDisabled() bool
}

type TemporalTerminationRequest struct {
	Reason      string     `json:"reason,omitempty"`
	EntryPoint  string     `json:"entrypoint,omitempty"`
	ScheduledAt *time.Time `json:"scheduled_at,omitempty"`
}
