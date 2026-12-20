package local

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/thand-io/agent/internal/common"
	"github.com/thand-io/agent/internal/grants"
	"github.com/thand-io/agent/internal/models"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

// GrantDeniedErrorType is the Temporal application error type for device work
// refused because its grant did not verify. It is never retried: a retry
// would present the same grant and be refused again.
const GrantDeniedErrorType = "GrantDenied"

type brokerDeadlineKey struct{}

// withBrokerRequestDeadline passes the grant's authorize deadline down to the
// broker request, which refuses to act on a request past it.
func withBrokerRequestDeadline(ctx context.Context, deadline time.Time) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, brokerDeadlineKey{}, deadline)
}

func brokerRequestDeadline(ctx context.Context) time.Time {
	if ctx == nil {
		return time.Time{}
	}
	deadline, _ := ctx.Value(brokerDeadlineKey{}).(time.Time)
	return deadline
}

func (p *localProvider) grantRuntime() *grants.Runtime {
	if p.grants != nil {
		return p.grants
	}
	return grants.CurrentRuntime()
}

func (p *localProvider) selfDeviceID() string {
	if p.deviceID != nil {
		return strings.TrimSpace(p.deviceID())
	}
	return common.GetDeviceID().String()
}

// selfSystemID is the identifier this agent's system workflow and task queue
// run under, which is what the server's routing resolves and names in a
// grant. It is the device ID unless THAND_AGENT_ID overrides it.
func (p *localProvider) selfSystemID() string {
	if p.systemID != nil {
		return strings.TrimSpace(p.systemID())
	}
	if p.deviceID != nil {
		return strings.TrimSpace(p.deviceID())
	}
	return common.GetClientIdentifier().String()
}

// checkGrant is the first thing a device does with routed work: it decides
// whether this device should act on the request at all.
//
// It always refuses work addressed to another device. With trusted server
// keys configured it also requires a grant whose signature verifies, that
// names this device, this provider and exactly this request, that is inside
// its time window, and (for authorize) that no other workflow execution has
// already used. It returns the verified grant, or nil when the device has not
// opted in to grants and the request carries none.
func (p *localProvider) checkGrant(
	ctx context.Context,
	action grants.Action,
	req *models.AuthorizeRoleRequest,
	responseMetadata map[string]any,
) (*grants.Grant, error) {
	rt := p.grantRuntime()
	self := p.selfSystemID()

	var requested models.LocalSudoRequestMetadata
	if req != nil && len(req.Metadata) > 0 {
		var err error
		if requested, err = models.DecodeLocalSudoRequestMetadata(req.Metadata); err != nil {
			return nil, p.denyGrant(ctx, action, "", fmt.Errorf("%w: %v", grants.ErrMismatch, err))
		}
	}
	var granted models.LocalSudoAuthorizationMetadata
	if len(responseMetadata) > 0 {
		var err error
		if granted, err = models.DecodeLocalSudoAuthorizationMetadata(responseMetadata); err != nil {
			return nil, p.denyGrant(ctx, action, "", fmt.Errorf("%w: %v", grants.ErrMismatch, err))
		}
	}

	grantID := strings.TrimSpace(requested.GrantID)
	if grantID == "" {
		grantID = strings.TrimSpace(granted.GrantID)
	}

	// Work addressed to another device is refused whether or not grants are
	// configured: a queue name is not an identity.
	targetDevice := strings.TrimSpace(requested.DeviceID)
	if targetDevice == "" {
		targetDevice = strings.TrimSpace(granted.DeviceID)
	}
	if targetDevice != "" && targetDevice != self {
		return nil, p.denyGrant(ctx, action, grantID, fmt.Errorf("%w: request names %q, this device is %q", grants.ErrWrongDevice, targetDevice, self))
	}
	if action == grants.ActionAuthorize && targetDevice == "" {
		return nil, p.denyGrant(ctx, action, grantID, fmt.Errorf("%w: request names no device", grants.ErrWrongDevice))
	}

	var envelope *grants.Envelope
	if req != nil {
		envelope = req.Grant
	}
	if envelope == nil {
		if rt.Verifier != nil || rt.Required {
			return nil, p.denyGrant(ctx, action, grantID, grants.ErrMissing)
		}
		logrus.WithFields(logrus.Fields{
			"action":   action,
			"grant_id": grantID,
		}).Warn("Agent work carries no signed grant and this agent has not pinned the server grant key yet; allowing (it is pinned when the agent registers)")
		return nil, nil
	}
	if rt.Verifier == nil {
		if rt.Required {
			return nil, p.denyGrant(ctx, action, grantID, grants.ErrNoTrustedKeys)
		}
		logrus.WithFields(logrus.Fields{
			"action":   action,
			"grant_id": grantID,
		}).Warn("Agent work carries a signed grant but this agent has not pinned the server grant key yet; allowing without verification")
		return nil, nil
	}

	digest, err := models.GrantRequestDigest(p.GetIdentifier(), req)
	if err != nil {
		return nil, p.denyGrant(ctx, action, grantID, fmt.Errorf("%w: %v", grants.ErrMismatch, err))
	}
	now := rt.Clock()
	grant, err := rt.Verifier.Verify(envelope, grants.Expectation{
		Action:        action,
		GrantID:       grantID,
		DeviceID:      p.selfSystemID(),
		Provider:      p.GetIdentifier(),
		RequestDigest: digest,
		Now:           now,
	})
	if err != nil {
		return nil, p.denyGrant(ctx, action, grantID, err)
	}
	if granted.GrantID != "" && granted.GrantID != grant.ID {
		return nil, p.denyGrant(ctx, action, grantID, fmt.Errorf("%w: revoke names lease for grant %q", grants.ErrMismatch, granted.GrantID))
	}

	executionKey, err := bindGrantToExecution(ctx, action, grant)
	if err != nil {
		return nil, p.denyGrant(ctx, action, grantID, err)
	}
	if action == grants.ActionAuthorize && rt.Used != nil {
		if err := rt.Used.Claim(grant.ID, executionKey, grant.ExpiresAt, now); err != nil {
			return nil, p.denyGrant(ctx, action, grantID, err)
		}
	}

	logrus.WithFields(logrus.Fields{
		"audit":       true,
		"event":       "grant.accepted",
		"action":      action,
		"grant_id":    grant.ID,
		"workflow_id": grant.WorkflowID,
		"device_id":   grant.DeviceID,
		"identity":    grant.Identity,
		"key_id":      envelope.KeyID,
	}).Info("Accepted signed grant")
	return grant, nil
}

// bindGrantToExecution checks that the Temporal execution running this
// activity is the child workflow the server issued the grant in. The workflow ID comes from the Temporal service, not the payload, so
// a copied grant cannot be used from a workflow with another ID.
func bindGrantToExecution(ctx context.Context, action grants.Action, grant *grants.Grant) (string, error) {
	if ctx == nil || !activity.IsActivity(ctx) {
		// Direct (non-Temporal) execution: there is no routed execution to
		// bind to, and nothing was dispatched over a task queue.
		return "direct:" + grant.ID, nil
	}
	info := activity.GetInfo(ctx)
	workflowID := info.WorkflowExecution.ID

	// The server issues each grant inside the authorize or revoke child
	// workflow that sends the work, for that workflow's own ID.
	if workflowID != grant.WorkflowID {
		return "", fmt.Errorf("%w: running in workflow %q, grant is for %q", grants.ErrMismatch, workflowID, grant.WorkflowID)
	}
	return workflowID + "/" + info.WorkflowExecution.RunID, nil
}

func (p *localProvider) denyGrant(ctx context.Context, action grants.Action, grantID string, cause error) error {
	fields := logrus.Fields{
		"audit":    true,
		"event":    "grant.denied",
		"action":   action,
		"grant_id": grantID,
		"device":   p.selfDeviceID(),
		"reason":   cause.Error(),
	}
	if ctx != nil && activity.IsActivity(ctx) {
		info := activity.GetInfo(ctx)
		fields["workflow_id"] = info.WorkflowExecution.ID
		fields["run_id"] = info.WorkflowExecution.RunID
		fields["task_queue"] = info.TaskQueue
	}
	logrus.WithFields(fields).Warn("Refused device work: grant did not verify")

	return temporal.NewNonRetryableApplicationError(
		fmt.Sprintf("device refused %s: %v", action, cause),
		GrantDeniedErrorType,
		cause,
	)
}

// attest signs what this device did, when it has an attestation key.
func (p *localProvider) attest(
	action grants.Action,
	outcome grants.Outcome,
	grantID string,
	grant *grants.Grant,
	resultDigest string,
) (*grants.Envelope, error) {
	rt := p.grantRuntime()
	if rt.DeviceKey == nil || grantID == "" {
		return nil, nil
	}
	attestation := grants.Attestation{
		GrantID:      grantID,
		Action:       action,
		DeviceID:     p.selfSystemID(),
		Outcome:      outcome,
		ResultDigest: resultDigest,
		IssuedAt:     rt.Clock().UTC(),
	}
	if grant != nil {
		attestation.Nonce = grant.Nonce
	}
	envelope, err := rt.DeviceKey.SignAttestation(attestation)
	if err != nil {
		return nil, fmt.Errorf("signing device attestation: %w", err)
	}
	return envelope, nil
}
