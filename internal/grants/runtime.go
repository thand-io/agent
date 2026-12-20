package grants

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// Config is the `services.temporal.grants` configuration block.
//
// There are no keys to configure. The server derives its grant signing key
// from the server secret. Each agent creates its own attestation key on first
// start. The two swap public keys when the agent registers with the server
// (POST /register) from an authenticated session whose user is authorised to
// enroll agents: the server records the agent's key against its system
// identifier and that user, and the agent pins the server's key.
//
// required: when true, the server refuses to route agent work to an agent
// that has not registered a key, and an agent refuses work that carries no
// grant even before it has pinned the server key. When false (the default,
// for rollout), work for unregistered agents runs without a grant, with a
// warning. A grant or attestation that is present and wrong is always
// refused, and a registered agent always requires a grant.
type Config struct {
	Required bool `mapstructure:"required" json:"required,omitempty" yaml:"required,omitempty"`
}

// Runtime is the grant configuration a process runs with.
type Runtime struct {
	// Signer signs grants. Set on servers only.
	Signer *Signer
	// AgentKeys holds each registered agent's attestation key. Set on
	// servers only.
	AgentKeys AgentKeyStore
	// Verifier checks grants. Set on agents once they have pinned the
	// server's key at registration.
	Verifier *Verifier
	// DeviceKey signs attestations. Set on agents.
	DeviceKey *Signer
	// Used records grant use for replay protection. Set on agents.
	Used UsedGrantStore
	// Required turns missing grants or attestations into denials.
	Required bool
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	// stateDir is where an agent keeps its key and the pinned server key.
	stateDir string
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

// DefaultStateDir is where agent-side grant state lives: the agent's own key,
// the pinned server key and the used-grant record.
func DefaultStateDir() string {
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "thand", "grants")
	}
	return filepath.Join(os.TempDir(), "thand", "grants")
}

// grantSigningKeyContext separates the grant key from every other key
// derived from the server secret, such as the Temporal payload HMAC key.
const grantSigningKeyContext = "thand.grant-signing-key.v1"

// ServerSigningKey derives the server's grant signing key from the server
// secret, so every server sharing the secret signs with the same key and
// there is nothing to generate or distribute. Changing the server secret
// changes the key, and agents that pinned the old key must have their pin
// cleared before they register again.
func ServerSigningKey(secret string) (ed25519.PrivateKey, error) {
	if strings.TrimSpace(secret) == "" {
		return nil, fmt.Errorf("signed grants need a server secret")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(grantSigningKeyContext))
	return ed25519.NewKeyFromSeed(mac.Sum(nil)), nil
}

// BuildServerRuntime is the runtime for a server: it signs grants with the
// key derived from secret and looks agent keys up in agentKeys.
func BuildServerRuntime(cfg Config, secret string, agentKeys AgentKeyStore) (*Runtime, error) {
	key, err := ServerSigningKey(secret)
	if err != nil {
		return nil, err
	}
	signer, err := NewSigner(key)
	if err != nil {
		return nil, err
	}
	return &Runtime{Signer: signer, AgentKeys: agentKeys, Required: cfg.Required}, nil
}

// BuildAgentRuntime is the runtime for an agent or client. It loads (or
// creates) the agent's attestation key in stateDir ("" means
// DefaultStateDir), and the server key pinned at an earlier registration, if
// there is one.
func BuildAgentRuntime(cfg Config, stateDir string) (*Runtime, error) {
	if strings.TrimSpace(stateDir) == "" {
		stateDir = DefaultStateDir()
	}
	rt := &Runtime{Required: cfg.Required, stateDir: stateDir}

	deviceKey, _, err := LoadOrCreateDeviceKey(agentKeyPath(stateDir))
	if err != nil {
		return nil, err
	}
	if rt.DeviceKey, err = NewSigner(deviceKey); err != nil {
		return nil, err
	}
	rt.Used = NewFileStore(filepath.Join(stateDir, "used-grants.json"))

	pinned, err := LoadPinnedServerKey(stateDir)
	if err != nil {
		return nil, err
	}
	if pinned != nil {
		if rt.Verifier, err = NewVerifier(pinned); err != nil {
			return nil, err
		}
	}
	return rt, nil
}

// AgentPublicKey returns the agent's attestation public key, PEM-encoded, to
// send at registration.
func (r *Runtime) AgentPublicKey() (string, error) {
	if r == nil || r.DeviceKey == nil {
		return "", fmt.Errorf("this process has no agent key")
	}
	return EncodePublicKey(r.DeviceKey.PublicKey())
}

// ServerPublicKey returns the server's grant public key, PEM-encoded, to send
// back at registration.
func (r *Runtime) ServerPublicKey() (string, error) {
	if r == nil || r.Signer == nil {
		return "", fmt.Errorf("this process does not sign grants")
	}
	return EncodePublicKey(r.Signer.PublicKey())
}

// StateDir is where an agent runtime keeps its keys.
func (r *Runtime) StateDir() string {
	if r == nil || r.stateDir == "" {
		return DefaultStateDir()
	}
	return r.stateDir
}

// WithServerKey pins serverKey (PEM or base64) in the agent's state and
// returns a copy of the runtime that verifies grants with it.
//
// The first key the server returns is pinned. A later registration that
// returns a different key is refused with ErrServerKeyChanged and the old pin
// is kept, so a login server that has been swapped or misconfigured cannot
// start issuing grants this agent accepts. Clearing the pin (deleting
// server-grant-key.pem in the state directory) is a deliberate operator
// action.
func (r *Runtime) WithServerKey(serverKey string) (*Runtime, error) {
	key, err := ParsePublicKey(serverKey)
	if err != nil {
		return nil, fmt.Errorf("server grant key: %w", err)
	}
	if err := PinServerKey(r.StateDir(), key); err != nil {
		return nil, err
	}
	verifier, err := NewVerifier(key)
	if err != nil {
		return nil, err
	}
	next := *r
	next.Verifier = verifier
	return &next, nil
}

// ErrServerKeyChanged is returned when the server offers a grant key other
// than the one this agent pinned.
var ErrServerKeyChanged = errors.New("the server's grant key differs from the one this agent pinned")

func agentKeyPath(stateDir string) string {
	return filepath.Join(stateDir, "device-key.pem")
}

func pinnedServerKeyPath(stateDir string) string {
	return filepath.Join(stateDir, "server-grant-key.pem")
}

// LoadPinnedServerKey returns the server key pinned in stateDir, or nil.
func LoadPinnedServerKey(stateDir string) (ed25519.PublicKey, error) {
	data, err := os.ReadFile(pinnedServerKeyPath(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading pinned server grant key: %w", err)
	}
	key, err := ParsePublicKey(string(data))
	if err != nil {
		return nil, fmt.Errorf("pinned server grant key: %w", err)
	}
	return key, nil
}

// PinServerKey records key as the server's grant key in stateDir, unless a
// different key is already pinned.
func PinServerKey(stateDir string, key ed25519.PublicKey) error {
	pinned, err := LoadPinnedServerKey(stateDir)
	if err != nil {
		return err
	}
	if pinned != nil {
		if pinned.Equal(key) {
			return nil
		}
		return ErrServerKeyChanged
	}
	encoded, err := EncodePublicKey(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("creating grant state directory: %w", err)
	}
	file, err := os.OpenFile(pinnedServerKeyPath(stateDir), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return PinServerKey(stateDir, key)
		}
		return fmt.Errorf("pinning server grant key: %w", err)
	}
	defer file.Close()
	if _, err := file.Write([]byte(encoded)); err != nil {
		return fmt.Errorf("pinning server grant key: %w", err)
	}
	return nil
}
