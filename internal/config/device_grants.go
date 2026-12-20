package config

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/thand-io/agent/internal/grants"
	"github.com/thand-io/agent/internal/models"
	"go.temporal.io/sdk/temporal"
)

// grantWindow is how long after issuing a grant the agent may act on it. The
// grant is issued right before the work is sent to the agent's task queue,
// so this only has to cover dispatch and activity retries.
const grantWindow = 10 * time.Minute

// DeviceGrantRefusedErrorType marks an authorize or revoke the server would
// not send to an agent because it could not issue a grant it requires.
const DeviceGrantRefusedErrorType = "DeviceGrantRefused"

func (t *thandActivities) grantRuntime() *grants.Runtime {
	if t.grants != nil {
		return t.grants
	}
	return grants.CurrentRuntime()
}

// IssueDeviceGrant signs a grant for one authorize or revoke that the
// authorize/revoke child workflow is about to run on an agent's system task
// queue.
//
// It runs on the server. The grant names the target system, the child
// workflow, the provider and a digest of the exact request, so whatever
// happens to the request in history, in transit or on a hijacked task queue,
// the agent refuses it unless it still matches. With grants.required, the
// server refuses to send work to an agent that has not registered a key, and
// refuses work whose routing found no live agent.
func (t *thandActivities) IssueDeviceGrant(
	ctx context.Context,
	req models.IssueDeviceGrantRequest,
) (*models.IssueDeviceGrantResponse, error) {
	rt := t.grantRuntime()
	refuse := func(format string, args ...any) error {
		msg := fmt.Sprintf(format, args...)
		return temporal.NewNonRetryableApplicationError(msg, DeviceGrantRefusedErrorType, nil)
	}
	// Local sudo: settle the target local account first, so it is part of
	// what gets signed.
	if req.Action == grants.ActionAuthorize && req.ProviderType == localSudoProviderType {
		resolved, err := t.resolveLocalSudoRequest(ctx, req)
		if err != nil {
			return nil, err
		}
		req.Request = resolved
	}

	resp := &models.IssueDeviceGrantResponse{Request: req.Request}

	target := strings.TrimSpace(req.Target)
	if target == "" {
		if rt.Required {
			return nil, refuse("no live agent was found for %s work on provider %q, and grants are required", req.Action, req.Provider)
		}
		return resp, nil
	}

	publicKey, err := rt.AgentPublicKeyFor(ctx, target)
	if err != nil {
		// Fail closed, and retry: an unreadable key must not look like "not
		// enrolled".
		return nil, fmt.Errorf("reading enrolled key for %q: %w", target, err)
	}
	if publicKey == "" && rt.Required {
		return nil, refuse("agent %q has not registered a key, and grants are required", target)
	}
	resp.DevicePublicKey = publicKey

	if rt.Signer == nil {
		if rt.Required {
			return nil, refuse("grants are required but no grant signing key is configured")
		}
		logrus.WithFields(logrus.Fields{
			"action": req.Action,
			"target": target,
		}).Warn("No grant signing key configured: agent work is sent without a signed grant")
		return resp, nil
	}
	if req.Request == nil {
		if rt.Required {
			return nil, refuse("%s work for %q has no request to sign", req.Action, target)
		}
		return resp, nil
	}

	grantID := strings.TrimSpace(req.LeaseGrantID)
	if grantID == "" {
		if req.Action == grants.ActionRevoke {
			grantID = existingGrantID(req.Request)
		}
		if grantID == "" {
			grantID = uuid.NewString()
		}
	}

	signed := models.CloneAuthorizeRoleRequest(req.Request)
	signed.Grant = nil
	// Record the grant ID in the request: the local provider keys the broker
	// lease by it, and a later revoke names the same ID.
	if signed.Metadata == nil {
		signed.Metadata = map[string]any{}
	} else {
		signed.Metadata = maps.Clone(signed.Metadata)
	}
	signed.Metadata["grant_id"] = grantID

	digest, err := models.GrantRequestDigest(req.Provider, signed)
	if err != nil {
		return nil, refuse("computing grant request digest: %v", err)
	}

	now := rt.Clock().UTC()
	envelope, err := rt.Signer.IssueGrant(grants.Grant{
		ID:            grantID,
		Action:        req.Action,
		WorkflowID:    req.WorkflowID,
		Provider:      req.Provider,
		DeviceID:      target,
		Identity:      models.GrantIdentityKey(signed),
		RequestDigest: digest,
		IssuedAt:      now,
		NotBefore:     now,
		AuthorizeBy:   now.Add(grantWindow),
		ExpiresAt:     now.Add(grantWindow),
	})
	if err != nil {
		return nil, refuse("signing grant for %q: %v", target, err)
	}
	signed.Grant = envelope

	logrus.WithFields(logrus.Fields{
		"audit":       true,
		"event":       "grant.issued",
		"action":      req.Action,
		"grant_id":    grantID,
		"workflow_id": req.WorkflowID,
		"target":      target,
		"provider":    req.Provider,
		"key_id":      envelope.KeyID,
	}).Info("Issued signed grant for agent work")

	resp.Request = signed
	resp.GrantID = grantID
	return resp, nil
}

func existingGrantID(req *models.AuthorizeRoleRequest) string {
	if req == nil || req.Metadata == nil {
		return ""
	}
	id, _ := req.Metadata["grant_id"].(string)
	return strings.TrimSpace(id)
}
