package models

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/grants"
	sdkConstants "github.com/thand-io/agent/sdk/constants"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

const agentSystemID = "11111111-2222-3333-4444-555555555555"

// agentProvider stands in for a provider whose provisioning runs on an agent.
// It records the request it received and answers with an attestation signed
// by attestKey.
type agentProvider struct {
	*BaseProvider
	attestKey *grants.Signer
	received  *AuthorizeRoleRequest
}

func (p *agentProvider) AuthorizeRole(ctx ProviderContext, req *AuthorizeRoleRequest) (*AuthorizeRoleResponse, error) {
	p.received = req
	resp := &AuthorizeRoleResponse{UserId: "tester", Metadata: map[string]any{"grant_id": "grant-1"}}
	digest, err := GrantAuthorizeResultDigest(resp)
	if err != nil {
		return nil, err
	}
	resp.Attestation, err = p.attestKey.SignAttestation(grants.Attestation{
		GrantID:      "grant-1",
		Action:       grants.ActionAuthorize,
		DeviceID:     agentSystemID,
		Outcome:      grants.OutcomeGranted,
		ResultDigest: digest,
	})
	return resp, err
}

func newSigner(t *testing.T) *grants.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := grants.NewSigner(key)
	require.NoError(t, err)
	return signer
}

// runAgentAuthorize runs the authorize workflow for a provider whose
// provisioning runtime is the agent, with the routing lookup and the
// server's grant activity stubbed.
func runAgentAuthorize(t *testing.T, provider *agentProvider, pinned *grants.Signer) (*AuthorizeRoleResponse, *IssueDeviceGrantRequest, error) {
	t.Helper()

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflowWithOptions(CreateProviderAuthorizeRoleWorkflow(provider), workflow.RegisterOptions{
		Name: CreateTemporalProviderWorkflowName(provider.GetIdentifier(), TemporalAuthorizeRoleWorkflowName),
	})

	env.RegisterActivityWithOptions(func(ctx context.Context, req *WorkflowRoleRequest) (*AuthorizeRoleRequest, error) {
		return &AuthorizeRoleRequest{Identity: &Identity{ID: req.Identity}, Role: &CompositeRole{Role: *req.Role}}, nil
	}, activity.RegisterOptions{Name: CreateTemporalProviderWorkflowName(provider.GetIdentifier(), TemporalBuildAuthorizeRoleRequestActivityName)})

	env.RegisterActivityWithOptions(func(ctx context.Context, identifier string) (string, error) {
		return agentSystemID, nil
	}, activity.RegisterOptions{Name: TemporalLookupSystemIdentifierActivityName})

	var issued IssueDeviceGrantRequest
	env.RegisterActivityWithOptions(func(ctx context.Context, req IssueDeviceGrantRequest) (*IssueDeviceGrantResponse, error) {
		issued = req
		signed := CloneAuthorizeRoleRequest(req.Request)
		signed.Metadata = map[string]any{"grant_id": "grant-1"}
		pem, err := grants.EncodePublicKey(pinned.PublicKey())
		if err != nil {
			return nil, err
		}
		return &IssueDeviceGrantResponse{Request: signed, GrantID: "grant-1", DevicePublicKey: pem}, nil
	}, activity.RegisterOptions{Name: TemporalIssueDeviceGrantActivityName})

	env.ExecuteWorkflow(
		CreateTemporalProviderWorkflowName(provider.GetIdentifier(), TemporalAuthorizeRoleWorkflowName),
		WorkflowRoleRequest{WorkflowID: "wf-1", Identity: "identity-1", Role: &Role{Name: "Local Sudo"}},
	)
	require.True(t, env.IsWorkflowCompleted())
	if err := env.GetWorkflowError(); err != nil {
		return nil, &issued, err
	}
	var resp AuthorizeRoleResponse
	require.NoError(t, env.GetWorkflowResult(&resp))
	return &resp, &issued, nil
}

func newAgentProvider(t *testing.T, attestKey *grants.Signer) *agentProvider {
	caps := NewProviderCapabilities().WithProvisioningConfiguration(ProvisioningConfiguration{
		Enabled: true,
		Runtime: sdkConstants.ModeAgent,
	})
	return &agentProvider{
		BaseProvider: NewBaseProvider("local-elevation", ProviderConfig{Name: "Local", Provider: "local"}, caps),
		attestKey:    attestKey,
	}
}

func TestAuthorizeWorkflowSendsTheSignedRequestAndChecksTheAttestation(t *testing.T) {
	device := newSigner(t)
	provider := newAgentProvider(t, device)

	resp, issued, err := runAgentAuthorize(t, provider, device)
	require.NoError(t, err)
	assert.Equal(t, "tester", resp.UserId)

	assert.Equal(t, grants.ActionAuthorize, issued.Action)
	assert.Equal(t, agentSystemID, issued.Target, "the grant must name the system the routing resolved")
	assert.NotEmpty(t, issued.WorkflowID, "the grant must name the authorize workflow")
	require.NotNil(t, provider.received)
	assert.Equal(t, "grant-1", provider.received.Metadata["grant_id"], "the agent must receive the signed request")
}

func TestAuthorizeWorkflowRefusesAnUnverifiedResult(t *testing.T) {
	provider := newAgentProvider(t, newSigner(t)) // not the pinned key
	_, _, err := runAgentAuthorize(t, provider, newSigner(t))

	require.Error(t, err)
	var appErr *temporal.ApplicationError
	require.True(t, errors.As(err, &appErr))
	assert.Equal(t, DeviceAttestationInvalidErrorType, appErr.Type())
}
