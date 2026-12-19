package models

import "time"

// OpAMPConfig configures fleet management of local agents over OpAMP, the
// OpenTelemetry Open Agent Management Protocol
// (https://opentelemetry.io/docs/specs/opamp/).
//
// OpAMP only carries fleet lifecycle: enrolment, health, version and a small
// typed agent policy. Elevation requests and approvals stay on the Thand API
// and Temporal.
//
// The same block is read in server mode and in agent mode; each mode uses its
// own fields.
type OpAMPConfig struct {
	// Enabled turns the OpAMP endpoint on (server mode) or the OpAMP client on
	// (agent mode).
	Enabled bool `json:"enabled" yaml:"enabled" mapstructure:"enabled" default:"false"`

	// --- Server mode ---

	// SigningKeyFile and SigningChainFile hold the key and certificate chain
	// (intermediates first, leaf last, root excluded) used to sign every
	// message the server sends to agents (OpAMP Message Attestation). The
	// leaf must carry the codeSigning EKU and list the server's hostname as a
	// SAN, and the root must not be a TLS (serverAuth) CA.
	SigningKeyFile   string `json:"signing_key_file" yaml:"signing_key_file" mapstructure:"signing_key_file"`
	SigningChainFile string `json:"signing_chain_file" yaml:"signing_chain_file" mapstructure:"signing_chain_file"`

	// Policy is pushed to every connected agent as its remote config.
	Policy *OpAMPAgentPolicy `json:"policy,omitempty" yaml:"policy,omitempty" mapstructure:"policy"`

	// Admins lists user emails that may list every agent in the fleet. Other
	// users only see agents enrolled with their own session.
	Admins []string `json:"admins,omitempty" yaml:"admins,omitempty" mapstructure:"admins"`

	// --- Agent mode ---

	// Endpoint is the OpAMP server URL, for example
	// wss://thand.example.com/api/v1/opamp. When empty it is derived from the
	// login endpoint in the local config file at startup. It is never taken
	// from session data or from anything the server sends.
	Endpoint string `json:"endpoint" yaml:"endpoint" mapstructure:"endpoint"`

	// TrustAnchorFile is the PEM root that the server's message-signing chain
	// must lead to. Required unless TrustOnFirstUse is set.
	TrustAnchorFile string `json:"trust_anchor_file" yaml:"trust_anchor_file" mapstructure:"trust_anchor_file"`

	// TrustOnFirstUse pins the anchor the server offers on the first
	// connection and stores it next to the local config. Weaker than a
	// distributed anchor: use it only where the first connection is trusted.
	TrustOnFirstUse bool `json:"trust_on_first_use" yaml:"trust_on_first_use" mapstructure:"trust_on_first_use" default:"false"`

	// AllowInsecureLocalhost permits ws:// to a loopback address, for local
	// development. Any other ws:// endpoint is refused.
	AllowInsecureLocalhost bool `json:"allow_insecure_localhost" yaml:"allow_insecure_localhost" mapstructure:"allow_insecure_localhost" default:"false"`

	// HeartbeatInterval overrides the OpAMP heartbeat (default 30s).
	HeartbeatInterval time.Duration `json:"heartbeat_interval" yaml:"heartbeat_interval" mapstructure:"heartbeat_interval"`
}

// OpAMPAgentPolicy is the only remote config an agent accepts from the
// server. It is decoded strictly (unknown fields are rejected) and never
// interpolated: no ${...} expressions, no environment variables. It holds no
// endpoints, providers or credentials.
type OpAMPAgentPolicy struct {
	// LogLevel sets the agent's log level (trace, debug, info, warn, error).
	LogLevel string `json:"log_level,omitempty" yaml:"log_level,omitempty" mapstructure:"log_level"`

	// MinimumVersion makes agents older than this report themselves as
	// unhealthy, so the fleet view shows who needs to update. The agent does
	// not update itself.
	MinimumVersion string `json:"minimum_version,omitempty" yaml:"minimum_version,omitempty" mapstructure:"minimum_version"`
}
