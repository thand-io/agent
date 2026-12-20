package grants

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Version is the grant format version this package issues and accepts.
const Version = 1

// DefaultClockSkew is how far a device clock may disagree with the server
// before a grant's time window is enforced against it.
const DefaultClockSkew = 2 * time.Minute

// Action is the operation a grant allows.
type Action string

const (
	ActionAuthorize Action = "authorize"
	ActionRevoke    Action = "revoke"
)

// Grant is the server's signed statement that one approved authorize or
// revoke may run on one agent, inside one Temporal workflow. The server issues
// a fresh grant in each authorize and revoke child workflow, right before it
// routes the work to the agent's system task queue, so the window is short.
// Grants issued before Action existed carry no action and allow authorize
// until AuthorizeBy and revoke until ExpiresAt.
type Grant struct {
	Version int `json:"v"`
	// ID is the grant ID. The local provider also uses it as the broker
	// grant_id, so the authorize grant and the broker lease share one
	// identity; the revoke grant for that lease reuses the same ID.
	ID string `json:"id"`
	// Action is what the grant allows: authorize or revoke. Each child
	// workflow gets its own grant, so a revoke grant cannot authorize.
	Action Action `json:"action,omitempty"`
	// Nonce makes every issued grant unique even when the same ID is reused.
	Nonce string `json:"nonce"`
	// WorkflowID is the authorize or revoke child workflow that the device
	// work must run in.
	WorkflowID string `json:"workflow_id"`
	Provider   string `json:"provider"`
	DeviceID   string `json:"device_id"`
	Identity   string `json:"identity"`
	// RequestDigest binds the grant to the exact request the server planned:
	// role, duration, local user, mode, command and policy lists.
	RequestDigest string   `json:"request_digest"`
	Approvers     []string `json:"approvers,omitempty"`

	IssuedAt    time.Time `json:"iat"`
	NotBefore   time.Time `json:"nbf"`
	AuthorizeBy time.Time `json:"authorize_by"`
	ExpiresAt   time.Time `json:"exp"`
}

// Window returns the time window during which the grant allows action.
func (g *Grant) Window(action Action) (time.Time, time.Time) {
	if action == ActionAuthorize {
		return g.NotBefore, g.AuthorizeBy
	}
	return g.NotBefore, g.ExpiresAt
}

// Signer issues grants and attestations with a private key.
type Signer struct {
	key ed25519.PrivateKey
}

// NewSigner wraps an Ed25519 private key.
func NewSigner(key ed25519.PrivateKey) (*Signer, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("signing key is not an Ed25519 private key")
	}
	return &Signer{key: key}, nil
}

// PublicKey returns the signer's public key.
func (s *Signer) PublicKey() ed25519.PublicKey {
	pub, _ := s.key.Public().(ed25519.PublicKey)
	return pub
}

// KeyID returns the signer's key ID.
func (s *Signer) KeyID() string {
	return KeyID(s.PublicKey())
}

// IssueGrant fills in version and nonce, checks the grant is complete, and
// signs it.
func (s *Signer) IssueGrant(g Grant) (*Envelope, error) {
	g.Version = Version
	if g.Nonce == "" {
		nonce := make([]byte, 16)
		if _, err := rand.Read(nonce); err != nil {
			return nil, fmt.Errorf("generating grant nonce: %w", err)
		}
		g.Nonce = hex.EncodeToString(nonce)
	}
	if err := g.validateShape(); err != nil {
		return nil, err
	}
	return seal(grantSigningContext, s.key, g)
}

// SignAttestation signs a device attestation.
func (s *Signer) SignAttestation(a Attestation) (*Envelope, error) {
	a.Version = Version
	return seal(attestationSigningContext, s.key, a)
}

func (g *Grant) validateShape() error {
	var missing []string
	for name, value := range map[string]string{
		"id":             g.ID,
		"workflow_id":    g.WorkflowID,
		"provider":       g.Provider,
		"device_id":      g.DeviceID,
		"identity":       g.Identity,
		"request_digest": g.RequestDigest,
		"nonce":          g.Nonce,
	} {
		if strings.TrimSpace(value) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("grant is incomplete: missing %s", strings.Join(sortedStrings(missing), ", "))
	}
	if g.NotBefore.IsZero() || g.AuthorizeBy.IsZero() || g.ExpiresAt.IsZero() {
		return fmt.Errorf("grant is incomplete: time window not set")
	}
	if !g.NotBefore.Before(g.AuthorizeBy) || g.ExpiresAt.Before(g.AuthorizeBy) {
		return fmt.Errorf("grant time window is inconsistent")
	}
	return nil
}

// Expectation is what the verifying device knows independently of the grant.
// Every non-empty field must match the grant exactly.
type Expectation struct {
	Action        Action
	GrantID       string
	DeviceID      string
	Provider      string
	RequestDigest string
	Now           time.Time
	ClockSkew     time.Duration
}

// Verification errors that a device reports as a denial.
var (
	ErrWrongDevice    = errors.New("grant is for a different device")
	ErrMismatch       = errors.New("grant does not match the request")
	ErrNotYetValid    = errors.New("grant is not yet valid")
	ErrExpired        = errors.New("grant has expired")
	ErrBadVersion     = errors.New("grant version is not supported")
	ErrReplayed       = errors.New("grant was already used by another execution")
	ErrNoTrustedKeys  = errors.New("this agent has not pinned the server grant key: register it with the server first")
	ErrAttestationBad = errors.New("device attestation does not match")
)

// Verifier checks grants against the server keys a device trusts.
type Verifier struct {
	keys map[string]ed25519.PublicKey
}

// NewVerifier trusts the given server public keys. Several keys allow
// rotation: trust the new key on devices first, then switch the server.
func NewVerifier(keys ...ed25519.PublicKey) (*Verifier, error) {
	v := &Verifier{keys: map[string]ed25519.PublicKey{}}
	for _, key := range keys {
		if len(key) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("trusted key is not an Ed25519 public key")
		}
		v.keys[KeyID(key)] = key
	}
	if len(v.keys) == 0 {
		return nil, ErrNoTrustedKeys
	}
	return v, nil
}

// Verify checks the signature, then every bound field, then the time window.
func (v *Verifier) Verify(env *Envelope, expect Expectation) (*Grant, error) {
	var g Grant
	if err := open(grantSigningContext, env, v.keys, &g); err != nil {
		return nil, err
	}
	if g.Version != Version {
		return nil, fmt.Errorf("%w: %d", ErrBadVersion, g.Version)
	}
	if err := g.validateShape(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMismatch, err)
	}
	if expect.DeviceID == "" || g.DeviceID != expect.DeviceID {
		return nil, fmt.Errorf("%w: grant names %q", ErrWrongDevice, g.DeviceID)
	}
	for _, check := range []struct{ name, want, got string }{
		{"grant id", expect.GrantID, g.ID},
		{"provider", expect.Provider, g.Provider},
		{"request digest", expect.RequestDigest, g.RequestDigest},
	} {
		if check.want == "" || check.want != check.got {
			return nil, fmt.Errorf("%w: %s", ErrMismatch, check.name)
		}
	}
	if expect.Action != ActionAuthorize && expect.Action != ActionRevoke {
		return nil, fmt.Errorf("%w: unknown action %q", ErrMismatch, expect.Action)
	}
	if g.Action != "" && g.Action != expect.Action {
		return nil, fmt.Errorf("%w: grant is for %s, not %s", ErrMismatch, g.Action, expect.Action)
	}

	now := expect.Now
	if now.IsZero() {
		now = time.Now()
	}
	skew := expect.ClockSkew
	if skew <= 0 {
		skew = DefaultClockSkew
	}
	notBefore, notAfter := g.Window(expect.Action)
	if now.Add(skew).Before(notBefore) {
		return nil, fmt.Errorf("%w: valid from %s", ErrNotYetValid, notBefore.UTC().Format(time.RFC3339))
	}
	if now.Add(-skew).After(notAfter) {
		return nil, fmt.Errorf("%w: %s allowed until %s", ErrExpired, expect.Action, notAfter.UTC().Format(time.RFC3339))
	}
	return &g, nil
}

func sortedStrings(values []string) []string {
	out := append([]string(nil), values...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
