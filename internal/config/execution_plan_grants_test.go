package config

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/grants"
	"github.com/thand-io/agent/internal/models"
)

func newGrantTestActivities(t *testing.T, rt *grants.Runtime, devicePublicKey string) *thandActivities {
	t.Helper()
	cfg := DefaultConfig()
	cfg.AddProvider("local-elevation", newExecutionPlanActivityTestProvider("local"))
	return &thandActivities{
		config: cfg,
		grants: rt,
		lookupDeviceDefinition: func(ctx context.Context, deviceID string) (*models.Device, error) {
			return &models.Device{
				ID:        deviceID,
				Enabled:   true,
				PublicKey: devicePublicKey,
				LocalElevation: &models.DeviceLocalElevationPolicy{
					Enabled:      true,
					AllowedModes: []string{string(models.LocalSudoModeTimed)},
					Accounts: []models.DeviceLocalElevationAccount{
						{Email: "user@example.com", LocalUsername: "workstation-user"},
					},
				},
			}, nil
		},
	}
}

func grantTestPlanRequest() models.ExecutionPlanRequest {
	return models.ExecutionPlanRequest{
		WorkflowID: "wf-local-sudo",
		ElevateRequest: &models.ElevateRequestInternal{
			ElevateRequest: models.ElevateRequest{
				Role:       newExecutionPlanActivityRole(models.LocalSudoRoleIdentifier, "Local Sudo"),
				Providers:  []string{"local-elevation"},
				Workflow:   models.LocalSudoTimedWorkflowName,
				Device:     "device-alpha",
				Reason:     "maintenance",
				Duration:   "30m",
				Identities: []string{"user@example.com"},
				Metadata:   models.LocalSudoRequestMetadata{Mode: models.LocalSudoModeTimed}.AsMap(),
			},
			User: &models.User{Email: "user@example.com"},
		},
	}
}

func TestLocalSudoPlanningDoesNotMapUnresolvedIdentitiesByEmail(t *testing.T) {
	t.Parallel()

	activities := newGrantTestActivities(t, &grants.Runtime{}, "")

	// The requester names someone else's email as the identity. No identity
	// provider resolves it, so it must not match that person's email mapping.
	req := grantTestPlanRequest()
	req.ElevateRequest.User = &models.User{Email: "mallory@example.com"}
	_, err := activities.BuildExecutionPlan(context.Background(), req)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not eligible for local sudo")

	// Asking for yourself still works with an email mapping.
	req = grantTestPlanRequest()
	plan, err := activities.BuildExecutionPlan(context.Background(), req)
	require.NoError(t, err)
	meta, err := models.DecodeLocalSudoRequestMetadata(plan.Entries[0].AuthorizeRequest.Metadata)
	require.NoError(t, err)
	assert.Equal(t, "workstation-user", meta.LocalUsername)
}

func newGrantTestKeys(t *testing.T) (*grants.Signer, string) {
	t.Helper()
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := grants.NewSigner(serverKey)
	require.NoError(t, err)

	devicePub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	devicePEM, err := grants.EncodePublicKey(devicePub)
	require.NoError(t, err)
	return signer, devicePEM
}

func TestBuildExecutionPlanSignsGrantsForDeviceEntries(t *testing.T) {
	t.Parallel()

	signer, devicePEM := newGrantTestKeys(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	rt := &grants.Runtime{Signer: signer, Now: func() time.Time { return now }}

	plan, err := newGrantTestActivities(t, rt, devicePEM).BuildExecutionPlan(context.Background(), grantTestPlanRequest())
	require.NoError(t, err)
	require.Len(t, plan.Entries, 1)

	entry := plan.Entries[0]
	require.NotNil(t, entry.AuthorizeRequest.Grant)
	assert.Equal(t, strings.TrimSpace(devicePEM), entry.DevicePublicKey)

	digest, err := models.GrantRequestDigest(entry.ProviderName, entry.AuthorizeRequest)
	require.NoError(t, err)

	verifier, err := grants.NewVerifier(signer.PublicKey())
	require.NoError(t, err)
	grant, err := verifier.Verify(entry.AuthorizeRequest.Grant, grants.Expectation{
		Action:        grants.ActionAuthorize,
		GrantID:       entry.EntryID,
		DeviceID:      "device-alpha",
		Provider:      "local-elevation",
		RequestDigest: digest,
		Now:           now.Add(time.Minute),
	})
	require.NoError(t, err)
	assert.Equal(t, "wf-local-sudo", grant.WorkflowID)
	assert.Equal(t, "user@example.com", grant.Identity)
	assert.Equal(t, now.Add(grantAuthorizeWindow), grant.AuthorizeBy)
	assert.Equal(t, now.Add(grantAuthorizeWindow+30*time.Minute+grantRevokeGrace), grant.ExpiresAt)

	meta, err := models.DecodeLocalSudoRequestMetadata(entry.AuthorizeRequest.Metadata)
	require.NoError(t, err)
	assert.Equal(t, entry.EntryID, meta.GrantID, "the grant, plan entry and broker grant_id share one ID")
}

func TestBuildExecutionPlanGrantRequirements(t *testing.T) {
	t.Parallel()

	signer, devicePEM := newGrantTestKeys(t)

	tests := []struct {
		name      string
		rt        *grants.Runtime
		deviceKey string
		wantErr   string
		wantGrant bool
	}{
		{
			name:      "no signing key and not required: plan without a grant",
			rt:        &grants.Runtime{},
			deviceKey: "",
		},
		{
			name:    "required without a signing key",
			rt:      &grants.Runtime{Required: true},
			wantErr: "no enrolled public_key",
		},
		{
			name:      "required without a signing key but device enrolled",
			rt:        &grants.Runtime{Required: true},
			deviceKey: devicePEM,
			wantErr:   "no grant signing key",
		},
		{
			name:    "required and device not enrolled",
			rt:      &grants.Runtime{Required: true, Signer: signer},
			wantErr: "no enrolled public_key",
		},
		{
			name:      "invalid enrolled device key",
			rt:        &grants.Runtime{Signer: signer},
			deviceKey: "not-a-key",
			wantErr:   "invalid public_key",
		},
		{
			name:      "required, signed and enrolled",
			rt:        &grants.Runtime{Required: true, Signer: signer},
			deviceKey: devicePEM,
			wantGrant: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := newGrantTestActivities(t, tt.rt, tt.deviceKey).BuildExecutionPlan(context.Background(), grantTestPlanRequest())
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, plan.Entries, 1)
			assert.Equal(t, tt.wantGrant, plan.Entries[0].AuthorizeRequest.Grant != nil)
		})
	}
}
