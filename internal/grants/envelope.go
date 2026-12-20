// Package grants implements signed authorization grants for device-targeted
// work routed over Temporal.
//
// Temporal task queues decide where work runs, but anyone holding namespace
// credentials can poll any queue or start workflows. The payload codec in
// internal/config/services/temporal uses a shared HMAC secret, so every
// process that can check those signatures can also create them. Grants close
// that gap for privileged device work:
//
//   - the server signs a Grant with an Ed25519 key derived from the server
//     secret, inside the authorize or revoke child workflow, right before it
//     routes the work to the agent's system task queue (after approvals);
//   - an agent verifies the Grant with the server public key it pinned when
//     it registered, before it touches the local broker, and refuses anything
//     not addressed to it, outside its time window, or replayed;
//   - the agent signs an Attestation of what it did with its own key, and the
//     server verifies it against the key the agent enrolled at an authorised
//     registration before it accepts the result.
//
// Keys are only ever exchanged over POST /register from an authenticated
// session whose user may enroll agents, never over Temporal.
//
// See docs/internal/adr-signed-grants.md.
package grants

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// Domain-separation contexts. A signature made for one kind of message can
// never verify as another kind.
const (
	grantSigningContext       = "thand-grant-v1"
	attestationSigningContext = "thand-attestation-v1"
)

// Envelope is a signed message. Payload holds the exact bytes that were
// signed; verifiers check the signature over those bytes before decoding them,
// so no canonical re-encoding is needed on either side.
type Envelope struct {
	Payload   []byte `json:"payload"`
	KeyID     string `json:"kid"`
	Signature []byte `json:"sig"`
}

var (
	// ErrMissing means a request that must carry a grant carries none.
	ErrMissing = errors.New("grant is missing")
	// ErrUnknownKey means the envelope names a key the verifier does not trust.
	ErrUnknownKey = errors.New("grant is signed by an untrusted key")
	// ErrBadSignature means the signature does not match the payload.
	ErrBadSignature = errors.New("grant signature is invalid")
)

// KeyID returns a short, stable identifier for an Ed25519 public key.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

func signedBytes(signingContext string, payload []byte) []byte {
	msg := make([]byte, 0, len(signingContext)+1+len(payload))
	msg = append(msg, signingContext...)
	msg = append(msg, 0)
	msg = append(msg, payload...)
	return msg
}

func seal(signingContext string, key ed25519.PrivateKey, value any) (*Envelope, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("signing key is not an Ed25519 private key")
	}
	payload, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encoding signed payload: %w", err)
	}
	pub, _ := key.Public().(ed25519.PublicKey)
	return &Envelope{
		Payload:   payload,
		KeyID:     KeyID(pub),
		Signature: ed25519.Sign(key, signedBytes(signingContext, payload)),
	}, nil
}

func open(signingContext string, env *Envelope, keys map[string]ed25519.PublicKey, out any) error {
	if env == nil {
		return ErrMissing
	}
	pub, ok := keys[env.KeyID]
	if !ok {
		return fmt.Errorf("%w (key id %q)", ErrUnknownKey, env.KeyID)
	}
	if !ed25519.Verify(pub, signedBytes(signingContext, env.Payload), env.Signature) {
		return ErrBadSignature
	}
	if err := json.Unmarshal(env.Payload, out); err != nil {
		return fmt.Errorf("decoding signed payload: %w", err)
	}
	return nil
}

// Clone returns a deep copy of the envelope.
func (e *Envelope) Clone() *Envelope {
	if e == nil {
		return nil
	}
	return &Envelope{
		Payload:   append([]byte(nil), e.Payload...),
		KeyID:     e.KeyID,
		Signature: append([]byte(nil), e.Signature...),
	}
}
