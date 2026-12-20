package models

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func grantDigestTestRequest() *AuthorizeRoleRequest {
	duration := 30 * time.Minute
	return &AuthorizeRoleRequest{
		Identity: &Identity{ID: "user@example.com", User: &User{Email: "user@example.com"}},
		Role:     &CompositeRole{Role: Role{Identifier: "local-sudo", Name: "Local sudo"}},
		Duration: &duration,
		Metadata: LocalSudoRequestMetadata{
			Mode:             LocalSudoModeTimed,
			GrantID:          "entry-1",
			DeviceID:         "device-a",
			LocalUsername:    "localuser",
			DeniedUsernames:  []string{"root"},
			AllowedUIDRanges: []string{"501-599"},
		}.AsMap(),
	}
}

func TestGrantRequestDigestSurvivesJSONRoundTrip(t *testing.T) {
	req := grantDigestTestRequest()
	before, err := GrantRequestDigest("local-elevation", req)
	require.NoError(t, err)

	// Temporal moves the request as JSON: []string becomes []any and so on.
	encoded, err := json.Marshal(req)
	require.NoError(t, err)
	var decoded AuthorizeRoleRequest
	require.NoError(t, json.Unmarshal(encoded, &decoded))

	after, err := GrantRequestDigest("local-elevation", &decoded)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestGrantRequestDigestChangesWithTheRequest(t *testing.T) {
	base, err := GrantRequestDigest("local-elevation", grantDigestTestRequest())
	require.NoError(t, err)

	mutations := map[string]func(*AuthorizeRoleRequest){
		"local username": func(r *AuthorizeRoleRequest) { r.Metadata["local_username"] = "root" },
		"device":         func(r *AuthorizeRoleRequest) { r.Metadata["device_id"] = "device-b" },
		"denied users":   func(r *AuthorizeRoleRequest) { r.Metadata["denied_usernames"] = []string{} },
		"duration": func(r *AuthorizeRoleRequest) {
			d := 24 * time.Hour
			r.Duration = &d
		},
		"identity": func(r *AuthorizeRoleRequest) { r.Identity.ID = "other@example.com" },
		"role":     func(r *AuthorizeRoleRequest) { r.Role.Name = "Admin" },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			req := grantDigestTestRequest()
			mutate(req)
			got, err := GrantRequestDigest("local-elevation", req)
			require.NoError(t, err)
			assert.NotEqual(t, base, got)
		})
	}

	other, err := GrantRequestDigest("aws", grantDigestTestRequest())
	require.NoError(t, err)
	assert.NotEqual(t, base, other)
}

func TestGrantAuthorizeResultDigestSurvivesJSONRoundTrip(t *testing.T) {
	resp := &AuthorizeRoleResponse{
		UserId: "user@example.com",
		Roles:  []string{"Local sudo"},
		Metadata: map[string]any{
			"grant_id":      "entry-1",
			"device_id":     "device-a",
			"username":      "localuser",
			"broker_handle": "handle-1",
		},
	}
	before, err := GrantAuthorizeResultDigest(resp)
	require.NoError(t, err)

	encoded, err := json.Marshal(resp)
	require.NoError(t, err)
	var decoded AuthorizeRoleResponse
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	after, err := GrantAuthorizeResultDigest(&decoded)
	require.NoError(t, err)
	assert.Equal(t, before, after)

	decoded.Metadata["broker_handle"] = "handle-2"
	changed, err := GrantAuthorizeResultDigest(&decoded)
	require.NoError(t, err)
	assert.NotEqual(t, before, changed)
}
