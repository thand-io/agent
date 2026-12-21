package signedreq

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/interceptor"
)

// Signer signs every start, signal and update a Temporal client sends.
// A Thand server signs with its server key; an agent with its own key.
// UpdateWithStartWorkflow isn't signed: Thand doesn't use it, so in enforce
// mode such a request is refused.
type Signer struct {
	KeyID     string
	Key       ed25519.PrivateKey
	Namespace string
	Now       func() time.Time // for tests; defaults to time.Now
	Nonce     func() string    // for tests; defaults to 16 random bytes
}

// ClientInterceptor returns the interceptor to put in client.Options.Interceptors.
func (s *Signer) ClientInterceptor() interceptor.ClientInterceptor {
	return &clientInterceptor{signer: s}
}

func (s *Signer) envelope(r Request) (*Envelope, error) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	var nonce string
	if s.Nonce != nil {
		nonce = s.Nonce()
	} else {
		var n [16]byte
		if _, err := rand.Read(n[:]); err != nil {
			return nil, err
		}
		nonce = base64.RawURLEncoding.EncodeToString(n[:])
	}
	e := &Envelope{KeyID: s.KeyID, IssuedAt: now().Unix(), Nonce: nonce}
	sign(s.Key, r, e)
	return e, nil
}

func (s *Signer) attach(ctx context.Context, key string, r Request) error {
	e, err := s.envelope(r)
	if err != nil {
		return err
	}
	p, err := converter.GetDefaultDataConverter().ToPayload(e)
	if err != nil {
		return err
	}
	interceptor.Header(ctx)[key] = p
	return nil
}

type clientInterceptor struct {
	interceptor.ClientInterceptorBase
	signer *Signer
}

func (c *clientInterceptor) InterceptClient(next interceptor.ClientOutboundInterceptor) interceptor.ClientOutboundInterceptor {
	o := &clientOutbound{signer: c.signer}
	o.Next = next
	return o
}

type clientOutbound struct {
	interceptor.ClientOutboundInterceptorBase
	signer *Signer
}

// ensureID gives the workflow an ID before signing, because the signature
// covers it and the SDK would otherwise pick one after this point.
func ensureID(o *client.StartWorkflowOptions) {
	if o.ID == "" {
		o.ID = uuid.NewString()
	}
}

func (c *clientOutbound) ExecuteWorkflow(ctx context.Context, in *interceptor.ClientExecuteWorkflowInput) (client.WorkflowRun, error) {
	ensureID(in.Options)
	h, err := HashArgs(in.Args)
	if err != nil {
		return nil, err
	}
	if err := c.signer.attach(ctx, HeaderKey, Request{Kind: KindStart, Namespace: c.signer.Namespace, WorkflowID: in.Options.ID, Name: in.WorkflowType, ArgsHash: h}); err != nil {
		return nil, err
	}
	return c.Next.ExecuteWorkflow(ctx, in)
}

func (c *clientOutbound) SignalWorkflow(ctx context.Context, in *interceptor.ClientSignalWorkflowInput) error {
	h, err := HashArgs([]any{in.Arg})
	if err != nil {
		return err
	}
	if err := c.signer.attach(ctx, HeaderKey, Request{Kind: KindSignal, Namespace: c.signer.Namespace, WorkflowID: in.WorkflowID, Name: in.SignalName, ArgsHash: h}); err != nil {
		return err
	}
	return c.Next.SignalWorkflow(ctx, in)
}

// SignalWithStartWorkflow carries one header for both halves, so it holds
// two envelopes: the start one under HeaderKey and the signal one under
// HeaderKey+SignalWithStartSuffix.
func (c *clientOutbound) SignalWithStartWorkflow(ctx context.Context, in *interceptor.ClientSignalWithStartWorkflowInput) (client.WorkflowRun, error) {
	ensureID(in.Options)
	hs, err := HashArgs(in.Args)
	if err != nil {
		return nil, err
	}
	if err := c.signer.attach(ctx, HeaderKey, Request{Kind: KindStart, Namespace: c.signer.Namespace, WorkflowID: in.Options.ID, Name: in.WorkflowType, ArgsHash: hs}); err != nil {
		return nil, err
	}
	hg, err := HashArgs([]any{in.SignalArg})
	if err != nil {
		return nil, err
	}
	if err := c.signer.attach(ctx, HeaderKey+SignalWithStartSuffix, Request{Kind: KindSignal, Namespace: c.signer.Namespace, WorkflowID: in.Options.ID, Name: in.SignalName, ArgsHash: hg}); err != nil {
		return nil, err
	}
	return c.Next.SignalWithStartWorkflow(ctx, in)
}

func (c *clientOutbound) UpdateWorkflow(ctx context.Context, in *interceptor.ClientUpdateWorkflowInput) (client.WorkflowUpdateHandle, error) {
	h, err := HashArgs(in.Args)
	if err != nil {
		return nil, err
	}
	if err := c.signer.attach(ctx, HeaderKey, Request{Kind: KindUpdate, Namespace: c.signer.Namespace, WorkflowID: in.WorkflowID, Name: in.UpdateName, ArgsHash: h}); err != nil {
		return nil, err
	}
	return c.Next.UpdateWorkflow(ctx, in)
}
