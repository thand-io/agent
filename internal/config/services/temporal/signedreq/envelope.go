// Package signedreq signs Temporal requests on the client and verifies them
// in the worker, before any workflow code runs.
//
// Every workflow start, signal and update carries a "thand-sig" header. The
// signature covers the namespace, the workflow ID, the kind of request, its
// name (workflow type, signal or update name) and a hash of the arguments, so
// a signed request can't be pointed at a different workflow, renamed, or have
// its arguments swapped. The worker checks the signature against keys it
// trusts, checks freshness and replay, then asks a Policy whether that signer
// may make that request. Requests that fail are rejected (starts, updates) or
// dropped (signals) before the workflow sees them.
//
// This sits beside the payload signing codec: the codec proves a payload was
// written by a process holding the shared secret (every server and agent);
// this proves which server or agent sent which request to which workflow,
// with a key only that process holds, and lets the worker authorize it.
package signedreq

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// HeaderKey is the Temporal header that carries the signature envelope.
const HeaderKey = "thand-sig"

// SignalWithStartSuffix is appended to HeaderKey for the signal half of a
// signal-with-start, which shares one header with the start.
const SignalWithStartSuffix = "-signal"

const domain = "thand-signed-request/v1"

// Kind is the kind of request being signed.
type Kind string

const (
	KindStart  Kind = "start"
	KindSignal Kind = "signal"
	KindUpdate Kind = "update"
)

// Envelope is what travels in the header.
type Envelope struct {
	Version  int    `json:"v"`
	KeyID    string `json:"kid"`
	IssuedAt int64  `json:"iat"` // unix seconds
	Nonce    string `json:"nonce"`
	Sig      []byte `json:"sig"`
}

// Request is what gets signed.
type Request struct {
	Kind       Kind
	Namespace  string
	WorkflowID string
	Name       string // workflow type, signal name or update name
	ArgsHash   [32]byte

	// TaskQueue is the task queue of the worker checking the request. It is
	// not signed (the sender doesn't choose it for signals and updates);
	// the worker fills it in from the workflow's info for the policy.
	TaskQueue string
}

func (r Request) message(e *Envelope) []byte {
	return []byte(strings.Join([]string{
		domain,
		string(r.Kind),
		r.Namespace,
		r.WorkflowID,
		r.Name,
		hex.EncodeToString(r.ArgsHash[:]),
		e.KeyID,
		strconv.FormatInt(e.IssuedAt, 10),
		e.Nonce,
	}, "\n"))
}

func sign(key ed25519.PrivateKey, r Request, e *Envelope) {
	e.Version = 1
	e.Sig = ed25519.Sign(key, r.message(e))
}

func verify(pub ed25519.PublicKey, r Request, e *Envelope) bool {
	if e.Version != 1 || len(e.Sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, r.message(e), e.Sig)
}

// HashArgs returns the hash of the arguments in canonical JSON: object keys
// sorted, numbers kept exactly as written, nil and empty argument lists equal.
// The client hashes the values it sends; the worker hashes the values it
// decoded. If the worker's types drop or change a field, the hashes differ
// and the request is refused (fail closed).
//
//workflowcheck:ignore — encoding/json output is deterministic for a given input (map keys sorted).
func HashArgs(args []any) ([32]byte, error) {
	if args == nil {
		args = []any{}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return [32]byte{}, fmt.Errorf("signedreq: arguments are not JSON: %w", err)
	}
	return hashRaw(raw)
}

// hashRawList hashes a list of already-encoded JSON values.
//
//workflowcheck:ignore — encoding/json output is deterministic for a given input.
func hashRawList(items []json.RawMessage) ([32]byte, error) {
	if items == nil {
		items = []json.RawMessage{}
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return [32]byte{}, err
	}
	return hashRaw(raw)
}

//workflowcheck:ignore — encoding/json output is deterministic for a given input (map keys sorted).
func hashRaw(raw []byte) ([32]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return [32]byte{}, err
	}
	if dec.More() {
		return [32]byte{}, errors.New("signedreq: trailing data in arguments")
	}
	canon, err := json.Marshal(v) // map keys come out sorted
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(canon), nil
}
