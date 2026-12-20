package local

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/grants"
	"github.com/thand-io/agent/internal/localbroker"
	"github.com/thand-io/agent/internal/models"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// grantTestWorkflowID is the authorize child workflow the server issued the
// grant in; the device work must run in it.
const grantTestWorkflowID = "wf-elevate-1_authorizeRole_abc123"

type grantTestFixture struct {
	provider *localProvider
	broker   *fakeBrokerClient
	server   *grants.Signer
	device   *grants.Signer
	used     *grants.MemoryStore
	now      time.Time
}

func newGrantTestFixture(t *testing.T) *grantTestFixture {
	t.Helper()

	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	server, err := grants.NewSigner(serverKey)
	require.NoError(t, err)
	_, deviceKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	device, err := grants.NewSigner(deviceKey)
	require.NoError(t, err)
	verifier, err := grants.NewVerifier(server.PublicKey())
	require.NoError(t, err)

	f := &grantTestFixture{
		provider: newTestLocalProvider(t, "darwin", t.TempDir()),
		broker: &fakeBrokerClient{
			grantResponse: &localbroker.TimedSudoersGrantResponse{
				BrokerHandle:   "broker-handle-granted",
				TargetUsername: "tester",
				ExpiresAt:      time.Now().UTC().Add(30 * time.Minute),
			},
			revokeResponse: &localbroker.RevokeTimedGrantResponse{
				Status: localbroker.RevokeTimedGrantStatusRevoked,
			},
		},
		server: server,
		device: device,
		used:   grants.NewMemoryStore(),
		// The workflow test environment's clock starts at the real time.
		now: time.Now().UTC(),
	}
	f.provider.brokerClient = f.broker
	f.provider.grants = &grants.Runtime{
		Verifier:  verifier,
		DeviceKey: device,
		Used:      f.used,
		Now:       func() time.Time { return f.now },
	}
	return f
}

func (f *grantTestFixture) request(t *testing.T) *models.AuthorizeRoleRequest {
	t.Helper()
	req := newAuthorizeRoleRequest(models.LocalSudoRequestMetadata{
		Mode:          models.LocalSudoModeTimed,
		GrantID:       "entry-1",
		DeviceID:      "device-alpha",
		LocalUsername: "tester",
	})
	duration := 30 * time.Minute
	req.Duration = &duration
	return req
}

func (f *grantTestFixture) sign(t *testing.T, req *models.AuthorizeRoleRequest, mutate func(*grants.Grant)) {
	t.Helper()
	digest, err := models.GrantRequestDigest(f.provider.GetIdentifier(), req)
	require.NoError(t, err)
	g := grants.Grant{
		ID:            "entry-1",
		Action:        grants.ActionAuthorize,
		WorkflowID:    grantTestWorkflowID,
		Provider:      f.provider.GetIdentifier(),
		DeviceID:      "device-alpha",
		Identity:      models.GrantIdentityKey(req),
		RequestDigest: digest,
		IssuedAt:      f.now,
		NotBefore:     f.now,
		AuthorizeBy:   f.now.Add(10 * time.Minute),
		ExpiresAt:     f.now.Add(10 * time.Minute),
	}
	if mutate != nil {
		mutate(&g)
	}
	req.Grant, err = f.server.IssueGrant(g)
	require.NoError(t, err)
}

// runAuthorize runs the provider's Temporal authorize path in a workflow with
// the given workflow ID, so the grant's execution binding is exercised.
func (f *grantTestFixture) runAuthorize(t *testing.T, workflowID string, req *models.AuthorizeRoleRequest) (*models.AuthorizeRoleResponse, error) {
	t.Helper()
	env := newLocalProviderWorkflowEnvironment(f.provider)
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{ID: workflowID})
	env.ExecuteWorkflow(func(ctx workflow.Context, req *models.AuthorizeRoleRequest) (*models.AuthorizeRoleResponse, error) {
		return f.provider.AuthorizeRole(ctx, req)
	}, req)
	require.True(t, env.IsWorkflowCompleted())
	if err := env.GetWorkflowError(); err != nil {
		return nil, err
	}
	var resp models.AuthorizeRoleResponse
	require.NoError(t, env.GetWorkflowResult(&resp))
	return &resp, nil
}

func requireGrantDenied(t *testing.T, err error, cause error) {
	t.Helper()
	require.Error(t, err)
	// Through a workflow the denial arrives wrapped in workflow and activity
	// errors; find the activity's own application error.
	var denied *temporal.ApplicationError
	for e := err; e != nil; e = errors.Unwrap(e) {
		var appErr *temporal.ApplicationError
		if errors.As(e, &appErr) && appErr.Type() == GrantDeniedErrorType {
			denied = appErr
			break
		}
	}
	require.NotNil(t, denied, "error %v is not a grant denial", err)
	assert.True(t, denied.NonRetryable(), "grant denials must not be retried")
	if cause != nil {
		assert.ErrorContains(t, err, cause.Error())
	}
}

func authorizeWorkflowID() string {
	return grantTestWorkflowID
}

func TestAuthorizeWithValidGrant(t *testing.T) {
	f := newGrantTestFixture(t)
	req := f.request(t)
	f.sign(t, req, nil)

	resp, err := f.runAuthorize(t, authorizeWorkflowID(), req)
	require.NoError(t, err)

	require.Len(t, f.broker.grantRequests, 1)
	assert.Equal(t, f.now.Add(10*time.Minute), f.broker.grantRequests[0].RequestExpiresAt,
		"the broker gets the grant's authorize deadline")

	require.NotNil(t, resp.Attestation, "the device attests to what it did")
	digest, err := models.GrantAuthorizeResultDigest(resp)
	require.NoError(t, err)
	att, err := grants.VerifyAttestation(resp.Attestation, f.device.PublicKey(), grants.AttestationExpectation{
		Action:       grants.ActionAuthorize,
		GrantID:      "entry-1",
		DeviceID:     "device-alpha",
		ResultDigest: digest,
	})
	require.NoError(t, err)
	assert.Equal(t, grants.OutcomeGranted, att.Outcome)
}

func TestAuthorizeRefusesBadGrants(t *testing.T) {
	tests := []struct {
		name       string
		workflowID string
		prepare    func(t *testing.T, f *grantTestFixture, req *models.AuthorizeRoleRequest)
		cause      error
	}{
		{
			name:    "no grant once the server key is pinned",
			prepare: func(t *testing.T, f *grantTestFixture, req *models.AuthorizeRoleRequest) {},
			cause:   grants.ErrMissing,
		},
		{
			name: "request changed after signing",
			prepare: func(t *testing.T, f *grantTestFixture, req *models.AuthorizeRoleRequest) {
				f.sign(t, req, nil)
				req.Metadata["local_username"] = "root"
			},
			cause: grants.ErrMismatch,
		},
		{
			name: "target account swapped after signing",
			prepare: func(t *testing.T, f *grantTestFixture, req *models.AuthorizeRoleRequest) {
				f.sign(t, req, nil)
				req.Metadata["local_username"] = "operator"
			},
			cause: grants.ErrMismatch,
		},
		{
			name: "grant for another device",
			prepare: func(t *testing.T, f *grantTestFixture, req *models.AuthorizeRoleRequest) {
				f.sign(t, req, func(g *grants.Grant) { g.DeviceID = "device-beta" })
			},
			cause: grants.ErrWrongDevice,
		},
		{
			name: "request routed to the wrong device",
			prepare: func(t *testing.T, f *grantTestFixture, req *models.AuthorizeRoleRequest) {
				req.Metadata["device_id"] = "device-beta"
				f.sign(t, req, func(g *grants.Grant) { g.DeviceID = "device-beta" })
			},
			cause: grants.ErrWrongDevice,
		},
		{
			name: "authorize window has passed",
			prepare: func(t *testing.T, f *grantTestFixture, req *models.AuthorizeRoleRequest) {
				f.sign(t, req, nil)
				f.now = f.now.Add(time.Hour)
			},
			cause: grants.ErrExpired,
		},
		{
			name: "signed by an untrusted key",
			prepare: func(t *testing.T, f *grantTestFixture, req *models.AuthorizeRoleRequest) {
				f.server = f.device
				f.sign(t, req, nil)
			},
			cause: grants.ErrUnknownKey,
		},
		{
			name: "revoke grant used to authorize",
			prepare: func(t *testing.T, f *grantTestFixture, req *models.AuthorizeRoleRequest) {
				f.sign(t, req, func(g *grants.Grant) { g.Action = grants.ActionRevoke })
			},
			cause: grants.ErrMismatch,
		},
		{
			name:       "grant copied into another workflow",
			workflowID: "attacker-started-workflow",
			prepare: func(t *testing.T, f *grantTestFixture, req *models.AuthorizeRoleRequest) {
				f.sign(t, req, nil)
			},
			cause: grants.ErrMismatch,
		},
		{
			name: "grant already used by another execution",
			prepare: func(t *testing.T, f *grantTestFixture, req *models.AuthorizeRoleRequest) {
				f.sign(t, req, nil)
				require.NoError(t, f.used.Claim("entry-1", "earlier-workflow/earlier-run", f.now.Add(time.Hour), f.now))
			},
			cause: grants.ErrReplayed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newGrantTestFixture(t)
			req := f.request(t)
			tt.prepare(t, f, req)

			workflowID := tt.workflowID
			if workflowID == "" {
				workflowID = authorizeWorkflowID()
			}
			_, err := f.runAuthorize(t, workflowID, req)
			requireGrantDenied(t, err, tt.cause)
			assert.Empty(t, f.broker.grantRequests, "the broker must not be called")
		})
	}
}

func TestAuthorizeActivityRefusesOtherDevicesWithoutGrants(t *testing.T) {
	provider := newTestLocalProvider(t, "darwin", t.TempDir())
	broker := &fakeBrokerClient{}
	provider.brokerClient = broker
	activities := &localProviderActivities{provider: provider}

	req := newAuthorizeRoleRequest(models.LocalSudoRequestMetadata{
		Mode:          models.LocalSudoModeTimed,
		GrantID:       "entry-1",
		DeviceID:      "device-beta",
		LocalUsername: "tester",
	})
	duration := 5 * time.Minute
	req.Duration = &duration

	_, err := activities.AuthorizeRoleActivity(context.Background(), req)
	requireGrantDenied(t, err, grants.ErrWrongDevice)
	assert.Empty(t, broker.grantRequests)
}

// A revoke runs in its own child workflow, with its own grant issued when
// the revoke starts, so it works however long after the authorize it runs.
func TestRevokeWithValidGrant(t *testing.T) {
	const revokeWorkflowID = "wf-elevate-1_revokeRole_def456"
	f := newGrantTestFixture(t)
	req := f.request(t)
	f.sign(t, req, func(g *grants.Grant) {
		g.Action = grants.ActionRevoke
		g.WorkflowID = revokeWorkflowID
	})

	revokeReq := &models.RevokeRoleRequest{
		AuthorizeRoleRequest: req,
		AuthorizeRoleResponse: &models.AuthorizeRoleResponse{
			Metadata: map[string]any{
				"platform":      "darwin",
				"mode":          string(models.LocalSudoModeTimed),
				"grant_id":      "entry-1",
				"device_id":     "device-alpha",
				"broker_handle": "broker-handle-granted",
			},
		},
	}

	env := newLocalProviderWorkflowEnvironment(f.provider)
	env.SetStartWorkflowOptions(client.StartWorkflowOptions{
		ID: revokeWorkflowID,
	})
	env.ExecuteWorkflow(func(ctx workflow.Context, req *models.RevokeRoleRequest) (*models.RevokeRoleResponse, error) {
		return f.provider.RevokeRole(ctx, req)
	}, revokeReq)
	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())

	var resp models.RevokeRoleResponse
	require.NoError(t, env.GetWorkflowResult(&resp))
	assert.Equal(t, []string{"broker-handle-granted"}, f.broker.revokeHandles)

	digest, err := models.GrantRevokeResultDigest("entry-1")
	require.NoError(t, err)
	_, err = grants.VerifyAttestation(resp.Attestation, f.device.PublicKey(), grants.AttestationExpectation{
		Action:       grants.ActionRevoke,
		GrantID:      "entry-1",
		DeviceID:     "device-alpha",
		ResultDigest: digest,
	})
	require.NoError(t, err)
}

func TestRevokeRefusesLeaseFromAnotherGrant(t *testing.T) {
	f := newGrantTestFixture(t)
	req := f.request(t)
	f.sign(t, req, nil)

	_, err := (&localProviderActivities{provider: f.provider}).RevokeRoleActivity(context.Background(), &models.RevokeRoleRequest{
		AuthorizeRoleRequest: req,
		AuthorizeRoleResponse: &models.AuthorizeRoleResponse{
			Metadata: map[string]any{
				"platform":      "darwin",
				"grant_id":      "entry-other",
				"broker_handle": "someone-elses-lease",
			},
		},
	})
	requireGrantDenied(t, err, grants.ErrMismatch)
	assert.Empty(t, f.broker.revokeHandles)
}
