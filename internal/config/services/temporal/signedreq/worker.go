package signedreq

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// Principal kinds.
const (
	PrincipalServer = "server"
	PrincipalAgent  = "agent"
)

// Principal is who a signing key belongs to.
type Principal struct {
	Kind string // PrincipalServer or PrincipalAgent
	ID   string // the key's ID; for agents, their client identifier
}

// Keys looks up a signing key by ID. It runs inside workflow code, so it must
// be append-only: a key ID always maps to the same key, and keys are not
// removed while history signed with them may still replay. Removing one makes
// that history fail to replay. Revoke an agent upstream and rotate to a new
// key ID instead.
type Keys interface {
	Lookup(keyID string) (ed25519.PublicKey, Principal, bool)
}

// KeySet is a fixed set of trusted keys.
type KeySet map[string]TrustedKey

// TrustedKey is one entry of a KeySet.
type TrustedKey struct {
	Public    ed25519.PublicKey
	Principal Principal
}

func (k KeySet) Lookup(id string) (ed25519.PublicKey, Principal, bool) {
	e, ok := k[id]
	return e.Public, e.Principal, ok
}

// Policy decides whether a verified principal may make a request.
// Return nil to allow.
type Policy func(p Principal, r Request) error

// Mode says what the worker does with a request that fails verification.
type Mode string

const (
	// ModeAudit logs failures and lets the request through.
	ModeAudit Mode = "audit"
	// ModeEnforce refuses starts and updates and drops signals.
	ModeEnforce Mode = "enforce"
)

// Verifier checks every workflow start, signal and update before workflow
// code sees it.
type Verifier struct {
	Mode   Mode
	Keys   Keys
	Policy Policy
	// MaxSkew is how far a request's signing time may be from workflow time.
	// It must cover the longest time a signal can wait for a worker (a
	// deploy or an outage), because workflow time is when the worker handles
	// it, not when it was sent. Default 24h. Within one run, nonces stop
	// replays whatever the window.
	MaxSkew time.Duration
	// Converter is the worker's data converter, used to read signal
	// arguments. Defaults to the SDK default converter.
	Converter converter.DataConverter
	// Logger receives one call per failed check.
	Logger func(msg string, fields map[string]any)
	// SenderSignals names the signals whose senders are recorded for
	// SignalSender. Every Receive on one of these channels must be paired
	// with one SignalSender call.
	SenderSignals []string
}

// WorkerInterceptor returns the interceptor for worker.Options.Interceptors.
func (v *Verifier) WorkerInterceptor() interceptor.WorkerInterceptor {
	return &workerInterceptor{v: v}
}

// ErrRejected is wrapped by every refusal.
var ErrRejected = errors.New("signed request rejected")

// RejectedErrorType is the application error type a refused start fails with.
const RejectedErrorType = "SignedRequestRejected"

func (v *Verifier) skew() time.Duration {
	if v.MaxSkew > 0 {
		return v.MaxSkew
	}
	return 24 * time.Hour
}

func (v *Verifier) enforcing() bool { return v.Mode == ModeEnforce }

// tracks reports whether senders of this signal are recorded for SignalSender.
// Only listed names are kept, so frequent signals such as heartbeats don't
// grow workflow memory.
func (v *Verifier) tracks(signalName string) bool {
	for _, n := range v.SenderSignals {
		if n == signalName {
			return true
		}
	}
	return false
}

func (v *Verifier) log(msg string, fields map[string]any) {
	if v.Logger != nil {
		v.Logger(msg, fields)
	}
}

type workerInterceptor struct {
	interceptor.WorkerInterceptorBase
	v *Verifier
}

func (w *workerInterceptor) InterceptWorkflow(ctx workflow.Context, next interceptor.WorkflowInboundInterceptor) interceptor.WorkflowInboundInterceptor {
	i := &workflowInbound{v: w.v, seen: map[string]bool{}, senders: map[string][]Principal{}}
	i.Next = next
	return i
}

type workflowInbound struct {
	interceptor.WorkflowInboundInterceptorBase
	v    *Verifier
	seen map[string]bool // nonces accepted in this run; rebuilt identically on replay
	// senders queues the verified sender of each signal delivered to the
	// workflow, per signal name, in arrival order. See NextSignalSender.
	senders map[string][]Principal
}

type sendersKey struct{}

// SenderStatus says what is known about who sent a signal.
type SenderStatus int

const (
	// SenderNotChecked: request signing is off on this worker, so nothing
	// was checked. Behaviour is the same as before signing existed.
	SenderNotChecked SenderStatus = iota
	// SenderUnverified: signing is on but the signal had no valid
	// signature (audit mode lets these through), or its sender wasn't
	// recorded. Treat it as coming from anyone.
	SenderUnverified
	// SenderVerified: Principal signed the signal.
	SenderVerified
)

// Sender is who sent one signal, as far as this worker can tell.
type Sender struct {
	Principal
	Status SenderStatus
	// Mode is the worker's mode, so callers can enforce or only log the same
	// way the interceptor does. Empty when Status is SenderNotChecked.
	Mode Mode
}

// Enforcing reports whether a caller should refuse what this sender asks for
// when its own checks fail, rather than only log it.
func (s Sender) Enforcing() bool { return s.Mode == ModeEnforce }

// SignalSender returns the sender of the oldest signal of this name that the
// workflow hasn't asked about yet. Signals of one name reach a channel in the
// order they arrive, so calling it once after each Receive pairs every signal
// with its sender. Only names listed in Verifier.SenderSignals are recorded;
// for any other name, or if the record is somehow empty, it fails closed and
// reports SenderUnverified.
func SignalSender(ctx workflow.Context, signalName string) Sender {
	i, _ := ctx.Value(sendersKey{}).(*workflowInbound)
	if i == nil {
		return Sender{Status: SenderNotChecked}
	}
	out := Sender{Status: SenderUnverified, Mode: i.v.Mode}
	q := i.senders[signalName]
	if len(q) == 0 {
		return out
	}
	p := q[0]
	i.senders[signalName] = q[1:]
	if p.Kind == "" {
		return out
	}
	out.Principal = p
	out.Status = SenderVerified
	return out
}

// NextSignalSender is SignalSender for callers that only need a verified
// principal. ok is false unless the sender was verified.
func NextSignalSender(ctx workflow.Context, signalName string) (Principal, bool) {
	s := SignalSender(ctx, signalName)
	return s.Principal, s.Status == SenderVerified
}

func readEnvelope(header map[string]*commonpb.Payload, key string) (*Envelope, error) {
	p, ok := header[key]
	if !ok || p == nil {
		return nil, fmt.Errorf("%w: no %s header", ErrRejected, key)
	}
	var e Envelope
	if err := converter.GetDefaultDataConverter().FromPayload(p, &e); err != nil {
		return nil, fmt.Errorf("%w: unreadable %s header", ErrRejected, key)
	}
	return &e, nil
}

// check verifies one request. Every step gives the same answer when history
// is replayed: signature checks are pure, freshness uses workflow time, the
// nonce set is rebuilt from the same events, and Keys is append-only.
// (workflow.SideEffect can't record the decision instead: signal handlers
// run outside a workflow coroutine.)
//
// markSeen is false only for update validators, which must not change
// workflow state; update IDs already stop one update being applied twice.
func (i *workflowInbound) check(ctx workflow.Context, r Request, e *Envelope, markSeen bool) (Principal, error) {
	now := workflow.Now(ctx)
	iat := time.Unix(e.IssuedAt, 0)
	if iat.Before(now.Add(-i.v.skew())) || iat.After(now.Add(i.v.skew())) {
		return Principal{}, fmt.Errorf("%w: issued at %s, workflow time %s", ErrRejected, iat.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	if e.Nonce == "" || i.seen[e.Nonce] {
		return Principal{}, fmt.Errorf("%w: replayed nonce", ErrRejected)
	}
	pub, who, ok := i.v.Keys.Lookup(e.KeyID)
	if !ok {
		return Principal{}, fmt.Errorf("%w: unknown key %q", ErrRejected, e.KeyID)
	}
	if !verify(pub, r, e) {
		return Principal{}, fmt.Errorf("%w: bad signature", ErrRejected)
	}
	if i.v.Policy != nil {
		if err := i.v.Policy(who, r); err != nil {
			return Principal{}, fmt.Errorf("%w: %v", ErrRejected, err)
		}
	}
	if markSeen {
		i.seen[e.Nonce] = true
	}
	return who, nil
}

func (i *workflowInbound) ExecuteWorkflow(ctx workflow.Context, in *interceptor.ExecuteWorkflowInput) (any, error) {
	ctx = workflow.WithValue(ctx, sendersKey{}, i)
	info := workflow.GetInfo(ctx)
	// Child workflows are started by workflow code on our own workers, which
	// was itself verified, and later runs (continue-as-new, retry, cron) come
	// from a run that was. A client can set neither.
	if info.ParentWorkflowExecution != nil || info.ContinuedExecutionRunID != "" {
		return i.Next.ExecuteWorkflow(ctx, in)
	}
	h, err := HashArgs(in.Args)
	if err == nil {
		var e *Envelope
		e, err = readEnvelope(interceptor.WorkflowHeader(ctx), HeaderKey)
		if err == nil {
			_, err = i.check(ctx, Request{Kind: KindStart, Namespace: info.Namespace, WorkflowID: info.WorkflowExecution.ID, Name: info.WorkflowType.Name, ArgsHash: h, TaskQueue: info.TaskQueueName}, e, true)
		}
	}
	if err != nil {
		i.v.log("workflow start failed signature check", map[string]any{"workflow_id": info.WorkflowExecution.ID, "workflow_type": info.WorkflowType.Name, "enforced": i.v.enforcing(), "error": err.Error()})
		if i.v.enforcing() {
			return nil, temporal.NewNonRetryableApplicationError(err.Error(), RejectedErrorType, nil)
		}
	}
	return i.Next.ExecuteWorkflow(ctx, in)
}

// HandleSignal drops signals that fail in enforce mode. Temporal has already
// written the signal to history by now, so it can't be refused; dropping it
// means the workflow never acts on it.
func (i *workflowInbound) HandleSignal(ctx workflow.Context, in *interceptor.HandleSignalInput) error {
	info := workflow.GetInfo(ctx)
	who, err := func() (Principal, error) {
		header := interceptor.WorkflowHeader(ctx)
		key := HeaderKey
		if _, ok := header[HeaderKey+SignalWithStartSuffix]; ok {
			key = HeaderKey + SignalWithStartSuffix // signal-with-start: the signal half has its own envelope
		}
		e, err := readEnvelope(header, key)
		if err != nil {
			return Principal{}, err
		}
		h, err := i.signalHash(in)
		if err != nil {
			return Principal{}, err
		}
		return i.check(ctx, Request{Kind: KindSignal, Namespace: info.Namespace, WorkflowID: info.WorkflowExecution.ID, Name: in.SignalName, ArgsHash: h, TaskQueue: info.TaskQueueName}, e, true)
	}()
	if err != nil {
		i.v.log("signal failed signature check", map[string]any{"workflow_id": info.WorkflowExecution.ID, "signal": in.SignalName, "enforced": i.v.enforcing(), "error": err.Error()})
		if i.v.enforcing() {
			return nil
		}
	}
	if i.v.tracks(in.SignalName) {
		i.senders[in.SignalName] = append(i.senders[in.SignalName], who)
	}
	return i.Next.HandleSignal(ctx, in)
}

//workflowcheck:ignore — the data converter decodes payloads deterministically.
func (i *workflowInbound) signalHash(in *interceptor.HandleSignalInput) ([32]byte, error) {
	dc := i.v.Converter
	if dc == nil {
		dc = converter.GetDefaultDataConverter()
	}
	var items []json.RawMessage
	for _, p := range in.Arg.GetPayloads() {
		var raw json.RawMessage
		if err := dc.FromPayload(p, &raw); err != nil {
			return [32]byte{}, fmt.Errorf("%w: signal argument is not JSON", ErrRejected)
		}
		items = append(items, raw)
	}
	if len(items) == 0 {
		items = []json.RawMessage{json.RawMessage("null")}
	}
	return hashRawList(items)
}

// ValidateUpdate refuses bad updates in enforce mode, before they are
// written to history.
func (i *workflowInbound) ValidateUpdate(ctx workflow.Context, in *interceptor.UpdateInput) error {
	info := workflow.GetInfo(ctx)
	e, err := readEnvelope(interceptor.WorkflowHeader(ctx), HeaderKey)
	if err == nil {
		var h [32]byte
		h, err = HashArgs(in.Args)
		if err == nil {
			_, err = i.check(ctx, Request{Kind: KindUpdate, Namespace: info.Namespace, WorkflowID: info.WorkflowExecution.ID, Name: in.Name, ArgsHash: h, TaskQueue: info.TaskQueueName}, e, false)
		}
	}
	if err != nil {
		i.v.log("update failed signature check", map[string]any{"workflow_id": info.WorkflowExecution.ID, "update": in.Name, "enforced": i.v.enforcing(), "error": err.Error()})
		if i.v.enforcing() {
			return err
		}
	}
	return i.Next.ValidateUpdate(ctx, in)
}
