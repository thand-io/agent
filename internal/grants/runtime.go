package grants

import (
	"crypto/ed25519"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// Config is the `services.temporal.grants` configuration block.
//
// Server:
//
//	signing_key / signing_key_file: Ed25519 private key that signs grants.
//	Generate one with `openssl genpkey -algorithm ed25519 -out grant-signing.pem`.
//	Keep it on the server only; it must never reach a device.
//	device_keys: each agent's attestation public key, keyed by the system
//	identifier the agent's system workflow runs under (its client
//	identifier, which `thand config device-id` prints unless THAND_AGENT_ID
//	overrides it). Pinned here by an operator, not learned from Temporal.
//
// Device (agent or client):
//
//	trusted_keys: the server's public key(s), pinned at enrollment.
//	Get them with `openssl pkey -in grant-signing.pem -pubout`.
//	device_key_file: where the device keeps its own attestation key (created
//	on first start). `thand config device-key` prints its public key for the
//	server's device_keys.
//
// required: when true, a server refuses to route agent work it cannot sign
// and refuses device results it cannot verify, and a device refuses device
// work that carries no grant. When false (the default, for rollout) missing
// grants and attestations are logged and allowed, but a grant or attestation
// that is present and wrong is always refused.
type Config struct {
	SigningKey     string            `mapstructure:"signing_key" json:"-" yaml:"signing_key,omitempty"`
	SigningKeyFile string            `mapstructure:"signing_key_file" json:"-" yaml:"signing_key_file,omitempty"`
	TrustedKeys    []string          `mapstructure:"trusted_keys" json:"trusted_keys,omitempty" yaml:"trusted_keys,omitempty"`
	DeviceKeys     map[string]string `mapstructure:"device_keys" json:"device_keys,omitempty" yaml:"device_keys,omitempty"`
	DeviceKeyFile  string            `mapstructure:"device_key_file" json:"-" yaml:"device_key_file,omitempty"`
	UsedGrantsFile string            `mapstructure:"used_grants_file" json:"-" yaml:"used_grants_file,omitempty"`
	Required       bool              `mapstructure:"required" json:"required,omitempty" yaml:"required,omitempty"`
}

// Runtime is the grant configuration a process runs with.
type Runtime struct {
	// Signer signs grants. Set on servers only.
	Signer *Signer
	// DeviceKeys are the pinned agent attestation keys, by system
	// identifier. Set on servers only.
	DeviceKeys map[string]ed25519.PublicKey
	// Verifier checks grants. Set on devices that trust a server key.
	Verifier *Verifier
	// DeviceKey signs attestations. Set on devices.
	DeviceKey *Signer
	// Used records grant use for replay protection.
	Used UsedGrantStore
	// Required turns missing grants or attestations into denials.
	Required bool
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (r *Runtime) Clock() time.Time {
	if r != nil && r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

var current atomic.Pointer[Runtime]

// SetRuntime installs the process-wide grant runtime.
func SetRuntime(r *Runtime) {
	current.Store(r)
}

// CurrentRuntime returns the process-wide grant runtime. It never returns nil;
// with nothing configured, grants are neither issued nor required.
func CurrentRuntime() *Runtime {
	if r := current.Load(); r != nil {
		return r
	}
	return &Runtime{}
}

// DefaultStateDir is where device-side grant state lives when the config does
// not say.
func DefaultStateDir() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "thand", "grants")
	}
	return filepath.Join(os.TempDir(), "thand", "grants")
}

// BuildRuntime turns configuration into a Runtime. server selects whether the
// signing key is loaded (servers) or the device key and verifier are
// (agents and clients).
func BuildRuntime(cfg Config, server bool) (*Runtime, error) {
	rt := &Runtime{Required: cfg.Required}

	if server {
		keyText := strings.TrimSpace(cfg.SigningKey)
		if keyText == "" && strings.TrimSpace(cfg.SigningKeyFile) != "" {
			data, err := os.ReadFile(cfg.SigningKeyFile)
			if err != nil {
				return nil, fmt.Errorf("reading grant signing key: %w", err)
			}
			keyText = string(data)
		}
		if keyText != "" {
			key, err := ParsePrivateKey(keyText)
			if err != nil {
				return nil, fmt.Errorf("grant signing key: %w", err)
			}
			signer, err := NewSigner(key)
			if err != nil {
				return nil, err
			}
			rt.Signer = signer
		} else if cfg.Required {
			return nil, fmt.Errorf("grants.required is set but no grant signing key is configured")
		}
		for id, text := range cfg.DeviceKeys {
			id = strings.ToLower(strings.TrimSpace(id))
			key, err := ParsePublicKey(text)
			if err != nil {
				return nil, fmt.Errorf("grants.device_keys[%s]: %w", id, err)
			}
			if rt.DeviceKeys == nil {
				rt.DeviceKeys = make(map[string]ed25519.PublicKey, len(cfg.DeviceKeys))
			}
			rt.DeviceKeys[id] = key
		}
		return rt, nil
	}

	var trusted []ed25519.PublicKey
	for i, text := range cfg.TrustedKeys {
		key, err := ParsePublicKey(text)
		if err != nil {
			return nil, fmt.Errorf("grants.trusted_keys[%d]: %w", i, err)
		}
		trusted = append(trusted, key)
	}
	if len(trusted) > 0 {
		verifier, err := NewVerifier(trusted...)
		if err != nil {
			return nil, err
		}
		rt.Verifier = verifier
	} else if cfg.Required {
		return nil, fmt.Errorf("grants.required is set but no trusted grant keys are configured")
	}

	// Devices that have not opted in keep no grant state on disk.
	if rt.Verifier == nil && strings.TrimSpace(cfg.DeviceKeyFile) == "" {
		return rt, nil
	}

	deviceKey, _, err := LoadOrCreateDeviceKey(DeviceKeyPath(cfg))
	if err != nil {
		return nil, err
	}
	if rt.DeviceKey, err = NewSigner(deviceKey); err != nil {
		return nil, err
	}

	usedFile := strings.TrimSpace(cfg.UsedGrantsFile)
	if usedFile == "" {
		usedFile = filepath.Join(DefaultStateDir(), "used-grants.json")
	}
	rt.Used = NewFileStore(usedFile)
	return rt, nil
}

// DeviceKeyPath is where the device attestation key lives for cfg.
func DeviceKeyPath(cfg Config) string {
	if path := strings.TrimSpace(cfg.DeviceKeyFile); path != "" {
		return path
	}
	return filepath.Join(DefaultStateDir(), "device-key.pem")
}

// DevicePublicKey returns the pinned attestation key for a system identifier,
// PEM-encoded, or "" when none is pinned.
func (r *Runtime) DevicePublicKey(systemID string) (string, error) {
	if r == nil || len(r.DeviceKeys) == 0 {
		return "", nil
	}
	key, ok := r.DeviceKeys[strings.ToLower(strings.TrimSpace(systemID))]
	if !ok {
		return "", nil
	}
	return EncodePublicKey(key)
}
