package config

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
	"github.com/thand-io/agent/internal/localaccounts"
	"github.com/thand-io/agent/internal/models"
	"go.temporal.io/sdk/temporal"
)

const testSystemID = "11111111-2222-3333-4444-555555555555"

type deviceGrantFixture struct {
	activities *thandActivities
	server     *grants.Signer
	device     *grants.Signer
	now        time.Time
}

func newDeviceGrantFixture(t *testing.T, required bool, pinDevice bool) *deviceGrantFixture {
	t.Helper()
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	server, err := grants.NewSigner(serverKey)
	require.NoError(t, err)
	_, deviceKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	device, err := grants.NewSigner(deviceKey)
	require.NoError(t, err)

	f := &deviceGrantFixture{server: server, device: device, now: time.Now().UTC()}
	rt := &grants.Runtime{
		Signer:   server,
		Required: required,
		Now:      func() time.Time { return f.now },
	}
	store := grants.NewMemoryAgentKeyStore()
	if pinDevice {
		require.NoError(t, store.EnrollKey(testSystemID, device.PublicKey(), "user@example.com"))
	}
	rt.AgentKeys = store
	f.activities = &thandActivities{grants: rt}
	return f
}

func localSudoRequest() *models.AuthorizeRoleRequest {
	duration := 30 * time.Minute
	return &models.AuthorizeRoleRequest{
		Identity: &models.Identity{ID: "identity-1", User: &models.User{Email: "user@example.com"}},
		Role:     &models.CompositeRole{Role: models.Role{Name: "Local Sudo", Identifier: models.LocalSudoRoleIdentifier}},
		Duration: &duration,
		Metadata: map[string]any{
			"mode":           string(models.LocalSudoModeTimed),
			"device_id":      testSystemID,
			"local_username": "tester",
		},
	}
}

func requireRefused(t *testing.T, err error) {
	t.Helper()
	var appErr *temporal.ApplicationError
	require.True(t, errors.As(err, &appErr), "error %v is not an application error", err)
	assert.Equal(t, DeviceGrantRefusedErrorType, appErr.Type())
	assert.True(t, appErr.NonRetryable())
}

func TestIssueDeviceGrantSignsTheRequestForTheTarget(t *testing.T) {
	f := newDeviceGrantFixture(t, false, true)
	original := localSudoRequest()

	resp, err := f.activities.IssueDeviceGrant(context.Background(), models.IssueDeviceGrantRequest{
		Action:     grants.ActionAuthorize,
		Provider:   "local-elevation",
		Target:     testSystemID,
		WorkflowID: "wf-1_authorizeRole_abc",
		Request:    original,
	})
	require.NoError(t, err)
	require.NotNil(t, resp.Request.Grant)
	require.NotEmpty(t, resp.GrantID)
	assert.Nil(t, original.Grant, "the original request must not be changed")
	assert.Equal(t, resp.GrantID, resp.Request.Metadata["grant_id"])

	pem, err := grants.EncodePublicKey(f.device.PublicKey())
	require.NoError(t, err)
	assert.Equal(t, pem, resp.DevicePublicKey)

	verifier, err := grants.NewVerifier(f.server.PublicKey())
	require.NoError(t, err)
	digest, err := models.GrantRequestDigest("local-elevation", resp.Request)
	require.NoError(t, err)
	grant, err := verifier.Verify(resp.Request.Grant, grants.Expectation{
		Action:        grants.ActionAuthorize,
		GrantID:       resp.GrantID,
		DeviceID:      testSystemID,
		Provider:      "local-elevation",
		RequestDigest: digest,
		Now:           f.now,
	})
	require.NoError(t, err)
	assert.Equal(t, "wf-1_authorizeRole_abc", grant.WorkflowID)
	assert.Equal(t, grants.ActionAuthorize, grant.Action)

	_, err = verifier.Verify(resp.Request.Grant, grants.Expectation{
		Action:        grants.ActionRevoke,
		GrantID:       resp.GrantID,
		DeviceID:      testSystemID,
		Provider:      "local-elevation",
		RequestDigest: digest,
		Now:           f.now,
	})
	assert.ErrorIs(t, err, grants.ErrMismatch, "an authorize grant must not allow revoke")
}

func TestIssueDeviceGrantRevokeReusesTheLeaseGrantID(t *testing.T) {
	f := newDeviceGrantFixture(t, false, true)

	resp, err := f.activities.IssueDeviceGrant(context.Background(), models.IssueDeviceGrantRequest{
		Action:       grants.ActionRevoke,
		Provider:     "local-elevation",
		Target:       testSystemID,
		WorkflowID:   "wf-1_revokeRole_def",
		Request:      localSudoRequest(),
		LeaseGrantID: "lease-grant-1",
	})
	require.NoError(t, err)
	assert.Equal(t, "lease-grant-1", resp.GrantID)
	assert.Equal(t, "lease-grant-1", resp.Request.Metadata["grant_id"])
}

func TestIssueDeviceGrantRequiredModes(t *testing.T) {
	tests := []struct {
		name     string
		required bool
		pin      bool
		target   string
		signer   bool
		refused  bool
		signed   bool
	}{
		{name: "no live agent, not required", target: "", signer: true, signed: false},
		{name: "no live agent, required", required: true, target: "", signer: true, refused: true},
		{name: "unregistered agent, not required", target: testSystemID, signer: true, signed: true},
		{name: "unregistered agent, required", required: true, target: testSystemID, signer: true, refused: true},
		{name: "no signing key, not required", pin: true, target: testSystemID, signed: false},
		{name: "no signing key, required", required: true, pin: true, target: testSystemID, refused: true},
		{name: "registered and signed, required", required: true, pin: true, target: testSystemID, signer: true, signed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDeviceGrantFixture(t, tt.required, tt.pin)
			if !tt.signer {
				f.activities.grants.Signer = nil
			}
			resp, err := f.activities.IssueDeviceGrant(context.Background(), models.IssueDeviceGrantRequest{
				Action:     grants.ActionAuthorize,
				Provider:   "local-elevation",
				Target:     tt.target,
				WorkflowID: "wf-1_authorizeRole_abc",
				Request:    localSudoRequest(),
			})
			if tt.refused {
				requireRefused(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.signed, resp.Request.Grant != nil)
		})
	}
}

func localSudoRequestFor(email string, policy []string, metadata map[string]any) *models.AuthorizeRoleRequest {
	duration := 30 * time.Minute
	role := models.Role{Name: "Local Sudo", Identifier: models.LocalSudoRoleIdentifier}
	if policy != nil {
		role.Local = &models.RoleLocalAccess{Accounts: policy}
	}
	return &models.AuthorizeRoleRequest{
		Identity: &models.Identity{ID: email, User: &models.User{Email: email}},
		Role:     &models.CompositeRole{Role: role},
		Duration: &duration,
		Metadata: metadata,
	}
}

func (f *deviceGrantFixture) advertise(accounts ...string) {
	f.activities.localAccounts = func(_ context.Context, systemID string) ([]localaccounts.Account, error) {
		if systemID != testSystemID {
			return nil, errors.New("unexpected system")
		}
		out := make([]localaccounts.Account, 0, len(accounts))
		for i, name := range accounts {
			out = append(out, localaccounts.Account{Username: name, UID: 501 + i})
		}
		return out, nil
	}
}

func issueLocalSudo(t *testing.T, f *deviceGrantFixture, req *models.AuthorizeRoleRequest) (*models.IssueDeviceGrantResponse, error) {
	t.Helper()
	return f.activities.IssueDeviceGrant(context.Background(), models.IssueDeviceGrantRequest{
		Action:       grants.ActionAuthorize,
		Provider:     "local-elevation",
		ProviderType: "local",
		Target:       testSystemID,
		WorkflowID:   "wf-1_authorizeRole_abc",
		Request:      req,
	})
}

func TestIssueDeviceGrantResolvesTheLocalAccountBeforeSigning(t *testing.T) {
	f := newDeviceGrantFixture(t, false, true)
	f.advertise("hugh", "alice")

	resp, err := issueLocalSudo(t, f, localSudoRequestFor("hugh@example.com", nil, map[string]any{
		// Only mode, command and the pick are taken from the requester.
		"allowed_uid_ranges": []any{"0-0"},
		"denied_usernames":   []any{},
		"device_id":          "someone-else",
		"grant_id":           "chosen-by-requester",
	}))
	require.NoError(t, err)

	meta, err := models.DecodeLocalSudoRequestMetadata(resp.Request.Metadata)
	require.NoError(t, err)
	assert.Equal(t, "hugh", meta.LocalUsername, "requester policy picks the requester's own account")
	assert.Equal(t, testSystemID, meta.DeviceID)
	assert.Empty(t, meta.AllowedUIDRanges)
	assert.NotEqual(t, "chosen-by-requester", meta.GrantID)

	// The account is inside the signed request digest.
	verifier, err := grants.NewVerifier(f.server.PublicKey())
	require.NoError(t, err)
	digest, err := models.GrantRequestDigest("local-elevation", resp.Request)
	require.NoError(t, err)
	_, err = verifier.Verify(resp.Request.Grant, grants.Expectation{
		Action: grants.ActionAuthorize, GrantID: resp.GrantID, DeviceID: testSystemID,
		Provider: "local-elevation", RequestDigest: digest, Now: f.now,
	})
	require.NoError(t, err)

	swapped := models.CloneAuthorizeRoleRequest(resp.Request)
	swapped.Metadata = map[string]any{}
	for k, v := range resp.Request.Metadata {
		swapped.Metadata[k] = v
	}
	swapped.Metadata["local_username"] = "alice"
	swappedDigest, err := models.GrantRequestDigest("local-elevation", swapped)
	require.NoError(t, err)
	_, err = verifier.Verify(resp.Request.Grant, grants.Expectation{
		Action: grants.ActionAuthorize, GrantID: resp.GrantID, DeviceID: testSystemID,
		Provider: "local-elevation", RequestDigest: swappedDigest, Now: f.now,
	})
	assert.ErrorIs(t, err, grants.ErrMismatch, "a swapped account no longer matches the grant")
}

func TestIssueDeviceGrantLocalAccountPolicies(t *testing.T) {
	tests := []struct {
		name      string
		policy    []string
		metadata  map[string]any
		want      string
		wantError string
	}{
		{name: "fixed account", policy: []string{"build"}, want: "build"},
		{name: "requester picks from any", policy: []string{"*"}, metadata: map[string]any{"local_username": "alice"}, want: "alice"},
		{name: "any without a pick fails closed", policy: []string{"*"}, wantError: "pick a local account"},
		{name: "pick outside the policy fails closed", policy: []string{"requester"}, metadata: map[string]any{"local_username": "alice"}, wantError: "not allowed"},
		{name: "fixed account the agent lacks fails closed", policy: []string{"ops"}, wantError: "no local account"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDeviceGrantFixture(t, false, true)
			f.advertise("hugh", "alice", "build")
			resp, err := issueLocalSudo(t, f, localSudoRequestFor("hugh@example.com", tt.policy, tt.metadata))
			if tt.wantError != "" {
				require.Error(t, err)
				var appErr *temporal.ApplicationError
				require.True(t, errors.As(err, &appErr))
				assert.Equal(t, LocalAccountUnresolvedErrorType, appErr.Type())
				assert.True(t, appErr.NonRetryable())
				assert.Contains(t, err.Error(), tt.wantError)
				return
			}
			require.NoError(t, err)
			meta, err := models.DecodeLocalSudoRequestMetadata(resp.Request.Metadata)
			require.NoError(t, err)
			assert.Equal(t, tt.want, meta.LocalUsername)
		})
	}
}

func TestIssueDeviceGrantLocalSudoNeedsALiveAgent(t *testing.T) {
	f := newDeviceGrantFixture(t, false, true)
	f.advertise("hugh")
	_, err := f.activities.IssueDeviceGrant(context.Background(), models.IssueDeviceGrantRequest{
		Action:       grants.ActionAuthorize,
		Provider:     "local-elevation",
		ProviderType: "local",
		WorkflowID:   "wf-1_authorizeRole_abc",
		Request:      localSudoRequestFor("hugh@example.com", nil, nil),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no live agent")
}
