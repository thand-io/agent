package models

import (
	"fmt"
	"strings"
	"time"

	"github.com/thand-io/agent/internal/grants"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// TemporalIssueDeviceGrantActivityName is the server activity that signs a
// grant for work routed to an agent's system task queue.
const TemporalIssueDeviceGrantActivityName = "issue-device-grant"

// DeviceAttestationInvalidErrorType marks a device result the server would
// not accept because the device's signed attestation did not verify.
const DeviceAttestationInvalidErrorType = "DeviceAttestationInvalid"

// deviceGrantsChangeID guards the grant step added to the authorize and
// revoke workflows, so executions started before it replay unchanged.
const deviceGrantsChangeID = "device-grants"

// IssueDeviceGrantRequest asks the server to sign a grant for one authorize
// or revoke that is about to run on an agent.
type IssueDeviceGrantRequest struct {
	Action grants.Action `json:"action"`
	// Provider is the provider identifier the device will check.
	Provider string `json:"provider"`
	// ProviderType is the provider's type, such as "local".
	ProviderType string `json:"provider_type,omitempty"`
	// Target is the system identifier the routing resolved: the agent's
	// system workflow ID and task queue. Empty when no live agent was found.
	Target string `json:"target"`
	// WorkflowID is the authorize or revoke child workflow the device work
	// runs in. The device checks it against the Temporal execution.
	WorkflowID string `json:"workflow_id"`
	// Request is the request the device will receive.
	Request *AuthorizeRoleRequest `json:"request,omitempty"`
	// LeaseGrantID is the grant ID of the lease a revoke removes.
	LeaseGrantID string `json:"lease_grant_id,omitempty"`
}

// IssueDeviceGrantResponse is the signed request to send to the agent.
type IssueDeviceGrantResponse struct {
	// Request is the request with its grant attached (and, for local sudo,
	// the grant ID recorded in its metadata). Send this, not the original.
	Request *AuthorizeRoleRequest `json:"request,omitempty"`
	// GrantID is the issued grant's ID; empty when no grant was issued.
	GrantID string `json:"grant_id,omitempty"`
	// DevicePublicKey is the attestation key the target enrolled when it
	// registered; empty when it has not registered one.
	DevicePublicKey string `json:"device_public_key,omitempty"`
}

// deviceGrant is what the authorize and revoke workflows keep between
// issuing a grant and checking the device's attestation.
type deviceGrant struct {
	target string
	issued *IssueDeviceGrantResponse
}

// issueDeviceGrant runs the grant activity on the server. ctx must still be
// on the server's task queue, not the agent's.
func issueDeviceGrant(
	ctx workflow.Context,
	action grants.Action,
	provider Provider,
	target string,
	req *AuthorizeRoleRequest,
	leaseGrantID string,
) (*deviceGrant, error) {
	if workflow.GetVersion(ctx, deviceGrantsChangeID, workflow.DefaultVersion, 1) == workflow.DefaultVersion {
		return nil, nil
	}

	actx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    30 * time.Second,
			MaximumAttempts:    5,
		},
	})

	var issued IssueDeviceGrantResponse
	if err := workflow.ExecuteActivity(actx, TemporalIssueDeviceGrantActivityName, IssueDeviceGrantRequest{
		Action:       action,
		Provider:     provider.GetIdentifier(),
		ProviderType: provider.GetProvider(),
		Target:       target,
		WorkflowID:   workflow.GetInfo(ctx).WorkflowExecution.ID,
		Request:      req,
		LeaseGrantID: leaseGrantID,
	}).Get(ctx, &issued); err != nil {
		return nil, fmt.Errorf("issuing %s grant: %w", action, err)
	}
	return &deviceGrant{target: target, issued: &issued}, nil
}

// request returns the request to send to the device: the signed one when a
// grant step ran, else the original.
func (g *deviceGrant) request(original *AuthorizeRoleRequest) *AuthorizeRoleRequest {
	if g == nil || g.issued == nil || g.issued.Request == nil {
		return original
	}
	return g.issued.Request
}

// verify checks the device's signed statement of what it did against the
// key the target enrolled at registration.
//
// It runs in workflow code and uses only values from history: the key came
// back from the grant activity and the attestation from the provider result.
// Ed25519 verification is a pure function, so replay reaches the same answer.
// With no enrolled key (grants not required) the result is accepted as before.
func (g *deviceGrant) verify(action grants.Action, attestation *grants.Envelope, resultDigest func() (string, error)) error {
	if g == nil || g.issued == nil || strings.TrimSpace(g.issued.DevicePublicKey) == "" {
		return nil
	}
	fail := func(err error) error {
		return temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("result from %q for %s could not be verified: %v", g.target, action, err),
			DeviceAttestationInvalidErrorType,
			err,
		)
	}

	key, err := grants.ParsePublicKey(g.issued.DevicePublicKey)
	if err != nil {
		return fail(err)
	}
	digest, err := resultDigest()
	if err != nil {
		return fail(err)
	}
	if _, err := grants.VerifyAttestation(attestation, key, grants.AttestationExpectation{
		Action:       action,
		GrantID:      g.issued.GrantID,
		DeviceID:     g.target,
		ResultDigest: digest,
	}); err != nil {
		return fail(err)
	}
	return nil
}
