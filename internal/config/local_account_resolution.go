package config

import (
	"context"
	"fmt"
	"strings"

	"github.com/thand-io/agent/internal/localaccounts"
	"github.com/thand-io/agent/internal/models"
	"go.temporal.io/sdk/temporal"
)

// LocalAccountUnresolvedErrorType marks a local sudo request the server will
// not send because it cannot settle which local account it targets.
const LocalAccountUnresolvedErrorType = "LocalAccountUnresolved"

// localSudoProviderType is the provider type of the local sudo provider.
const localSudoProviderType = "local"

// resolveLocalSudoRequest settles the local account a local sudo authorize
// targets, on the server, before the request is signed and sent.
//
// The account comes from the role's policy (local.accounts: "requester", an
// account name, or "*"), narrowed to the accounts the target agent
// advertises, and to the requester's pick when they made one. Only mode,
// command and that pick are taken from the requester's metadata; the server
// sets local_username and device_id itself. Anything unresolved is refused:
// there is no fallback to a default account.
func (t *thandActivities) resolveLocalSudoRequest(
	ctx context.Context,
	req models.IssueDeviceGrantRequest,
) (*models.AuthorizeRoleRequest, error) {
	refuse := func(format string, args ...any) error {
		return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), LocalAccountUnresolvedErrorType, nil)
	}
	if req.Request == nil || req.Request.Role == nil {
		return nil, refuse("local sudo request has no role")
	}
	target := strings.TrimSpace(req.Target)
	if target == "" {
		return nil, refuse("no live agent was found to resolve a local account on")
	}

	requested, err := models.DecodeLocalSudoRequestMetadata(req.Request.Metadata)
	if err != nil {
		return nil, refuse("%v", err)
	}
	switch requested.Mode {
	case models.LocalSudoModeTimed, models.LocalSudoModeCommand:
	default:
		return nil, refuse("unsupported local sudo mode %q", requested.Mode)
	}

	advertised, err := t.agentLocalAccounts(ctx, target)
	if err != nil {
		// Retryable: the agent may be restarting.
		return nil, fmt.Errorf("reading local accounts advertised by %q: %w", target, err)
	}

	username, err := models.ResolveLocalUsername(
		req.Request.Role.Role.AllowedLocalAccounts(),
		advertised,
		req.Request.Identity,
		requested.LocalUsername,
	)
	if err != nil {
		return nil, refuse("%v", err)
	}

	resolved := models.CloneAuthorizeRoleRequest(req.Request)
	resolved.Metadata = models.LocalSudoRequestMetadata{
		Mode:          requested.Mode,
		Command:       requested.Command,
		DeviceID:      target,
		LocalUsername: username,
	}.AsMap()
	return resolved, nil
}

// agentLocalAccounts queries the accounts the agent's system workflow
// advertises.
func (t *thandActivities) agentLocalAccounts(ctx context.Context, systemID string) ([]localaccounts.Account, error) {
	if t.localAccounts != nil {
		return t.localAccounts(ctx, systemID)
	}
	if t.config == nil || !t.config.GetServices().HasTemporal() || !t.config.GetServices().GetTemporal().HasClient() {
		return nil, fmt.Errorf("temporal is not configured")
	}
	value, err := t.config.GetServices().GetTemporal().GetClient().QueryWorkflow(
		ctx, systemID, "", models.TemporalSystemLocalAccountsQueryName,
	)
	if err != nil {
		return nil, err
	}
	var accounts []localaccounts.Account
	if err := value.Get(&accounts); err != nil {
		return nil, err
	}
	return accounts, nil
}
