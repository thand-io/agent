package grants

import (
	"crypto/ed25519"
	"fmt"
	"time"
)

// Outcome is what a device reports it did with a grant.
type Outcome string

const (
	OutcomeGranted  Outcome = "granted"
	OutcomeRevoked  Outcome = "revoked"
	OutcomeNotFound Outcome = "not_found"
)

// Attestation is a device's signed statement of what it did for one grant.
// The server verifies it with the public key recorded on the device
// definition, so a worker that is not the enrolled device cannot report a
// grant or a revocation that never happened.
type Attestation struct {
	Version  int     `json:"v"`
	GrantID  string  `json:"grant_id"`
	Nonce    string  `json:"nonce"`
	Action   Action  `json:"action"`
	DeviceID string  `json:"device_id"`
	Outcome  Outcome `json:"outcome"`
	// ResultDigest binds the attestation to the response the server records
	// (local username, broker handle, roles).
	ResultDigest string    `json:"result_digest"`
	IssuedAt     time.Time `json:"iat"`
}

// AttestationExpectation is what the server checks an attestation against.
type AttestationExpectation struct {
	Action       Action
	GrantID      string
	DeviceID     string
	ResultDigest string
}

// VerifyAttestation checks a device attestation against the device's
// enrolled public key and the result the server received.
func VerifyAttestation(env *Envelope, devicePublicKey ed25519.PublicKey, expect AttestationExpectation) (*Attestation, error) {
	if len(devicePublicKey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("device public key is not an Ed25519 public key")
	}
	var a Attestation
	keys := map[string]ed25519.PublicKey{KeyID(devicePublicKey): devicePublicKey}
	if err := open(attestationSigningContext, env, keys, &a); err != nil {
		return nil, err
	}
	if a.Version != Version {
		return nil, fmt.Errorf("%w: %d", ErrBadVersion, a.Version)
	}
	for _, check := range []struct{ name, want, got string }{
		{"action", string(expect.Action), string(a.Action)},
		{"grant id", expect.GrantID, a.GrantID},
		{"device id", expect.DeviceID, a.DeviceID},
		{"result digest", expect.ResultDigest, a.ResultDigest},
	} {
		if check.want == "" || check.want != check.got {
			return nil, fmt.Errorf("%w: %s", ErrAttestationBad, check.name)
		}
	}
	return &a, nil
}
