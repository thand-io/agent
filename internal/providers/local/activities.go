package local

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/thand-io/agent/internal/grants"
	"github.com/thand-io/agent/internal/localbroker"
	"github.com/thand-io/agent/internal/models"
	sdkWorkflowsRunner "github.com/thand-io/agent/sdk/workflows/runner"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

const (
	AuthorizeRoleActivityName = "AuthorizeRoleActivity"
	RevokeRoleActivityName    = "RevokeRoleActivity"
)

type localProviderActivities struct {
	provider *localProvider
}

func (p *localProvider) RegisterActivities() any {
	return &localProviderActivities{provider: p}
}

func (p *localProvider) authorizeRoleTemporal(
	wfCtx workflow.Context,
	req *models.AuthorizeRoleRequest,
) (*models.AuthorizeRoleResponse, error) {
	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Minute,
		RetryPolicy:         sdkWorkflowsRunner.DefaultRetryPolicy,
	}
	wfCtx = workflow.WithActivityOptions(wfCtx, ao)

	var resp models.AuthorizeRoleResponse
	if err := workflow.ExecuteActivity(
		wfCtx,
		models.CreateTemporalProviderWorkflowName(p.GetIdentifier(), AuthorizeRoleActivityName),
		req,
	).Get(wfCtx, &resp); err != nil {
		return nil, fmt.Errorf("%s activity failed: %w", AuthorizeRoleActivityName, err)
	}

	return &resp, nil
}

func (p *localProvider) revokeRoleTemporal(
	wfCtx workflow.Context,
	req *models.RevokeRoleRequest,
) (*models.RevokeRoleResponse, error) {
	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy:         sdkWorkflowsRunner.DefaultRetryPolicy,
	}
	wfCtx = workflow.WithActivityOptions(wfCtx, ao)

	var resp models.RevokeRoleResponse
	if err := workflow.ExecuteActivity(
		wfCtx,
		models.CreateTemporalProviderWorkflowName(p.GetIdentifier(), RevokeRoleActivityName),
		req,
	).Get(wfCtx, &resp); err != nil {
		return nil, fmt.Errorf("%s activity failed: %w", RevokeRoleActivityName, err)
	}

	return &resp, nil
}

func (a *localProviderActivities) AuthorizeRoleActivity(
	ctx context.Context,
	req *models.AuthorizeRoleRequest,
) (*models.AuthorizeRoleResponse, error) {
	// The device decides whether to act before it touches the broker.
	grant, err := a.provider.checkGrant(ctx, grants.ActionAuthorize, req, nil)
	if err != nil {
		return nil, err
	}
	if grant != nil {
		ctx = withBrokerRequestDeadline(ctx, grant.AuthorizeBy)
	}

	resp, err := a.provider.authorizeRoleDirect(ctx, req)
	if err != nil {
		return nil, wrapLocalProviderActivityError(err)
	}

	resultDigest, err := models.GrantAuthorizeResultDigest(resp)
	if err != nil {
		return nil, wrapLocalProviderActivityError(err)
	}
	if resp.Attestation, err = a.provider.attest(grants.ActionAuthorize, grants.OutcomeGranted, grantIDForRequest(req, nil), grant, resultDigest); err != nil {
		return nil, wrapLocalProviderActivityError(err)
	}

	return resp, nil
}

func (a *localProviderActivities) RevokeRoleActivity(
	ctx context.Context,
	req *models.RevokeRoleRequest,
) (*models.RevokeRoleResponse, error) {
	var authorizeReq *models.AuthorizeRoleRequest
	var responseMetadata map[string]any
	if req != nil {
		authorizeReq = req.AuthorizeRoleRequest
		if req.AuthorizeRoleResponse != nil {
			responseMetadata = req.AuthorizeRoleResponse.Metadata
		}
	}
	grant, err := a.provider.checkGrant(ctx, grants.ActionRevoke, authorizeReq, responseMetadata)
	if err != nil {
		return nil, err
	}

	resp, err := a.provider.revokeRoleDirect(ctx, req)
	if err != nil {
		return nil, wrapLocalProviderActivityError(err)
	}

	grantID := grantIDForRequest(authorizeReq, responseMetadata)
	resultDigest, err := models.GrantRevokeResultDigest(grantID)
	if err != nil {
		return nil, wrapLocalProviderActivityError(err)
	}
	if resp.Attestation, err = a.provider.attest(grants.ActionRevoke, grants.OutcomeRevoked, grantID, grant, resultDigest); err != nil {
		return nil, wrapLocalProviderActivityError(err)
	}

	return resp, nil
}

// grantIDForRequest is the plan entry / broker grant ID a request or its
// recorded authorization names.
func grantIDForRequest(req *models.AuthorizeRoleRequest, responseMetadata map[string]any) string {
	if req != nil && len(req.Metadata) > 0 {
		if meta, err := models.DecodeLocalSudoRequestMetadata(req.Metadata); err == nil && meta.GrantID != "" {
			return meta.GrantID
		}
	}
	if len(responseMetadata) > 0 {
		if meta, err := models.DecodeLocalSudoAuthorizationMetadata(responseMetadata); err == nil {
			return meta.GrantID
		}
	}
	return ""
}

func wrapLocalProviderActivityError(err error) error {
	if err == nil {
		return nil
	}

	var appErr *temporal.ApplicationError
	if errors.As(err, &appErr) {
		return err
	}

	if localbroker.IsRetryableError(err) {
		return err
	}

	return temporal.NewNonRetryableApplicationError(
		err.Error(),
		"LocalProviderActivityError",
		err,
	)
}
