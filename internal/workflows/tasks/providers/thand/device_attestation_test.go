package thand

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/grants"
	"github.com/thand-io/agent/internal/models"
	"go.temporal.io/sdk/temporal"
)

func TestVerifyDeviceAttestation(t *testing.T) {
	_, deviceKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	device, err := grants.NewSigner(deviceKey)
	require.NoError(t, err)
	devicePEM, err := grants.EncodePublicKey(device.PublicKey())
	require.NoError(t, err)

	resp := &models.AuthorizeRoleResponse{
		Roles: []string{"local_sudo"},
		Metadata: map[string]any{
			"grant_id":      "entry-1",
			"device_id":     "device-alpha",
			"username":      "tester",
			"broker_handle": "handle-1",
		},
	}
	digest, err := models.GrantAuthorizeResultDigest(resp)
	require.NoError(t, err)
	resp.Attestation, err = device.SignAttestation(grants.Attestation{
		GrantID:      "entry-1",
		Action:       grants.ActionAuthorize,
		DeviceID:     "device-alpha",
		Outcome:      grants.OutcomeGranted,
		ResultDigest: digest,
		IssuedAt:     time.Now(),
	})
	require.NoError(t, err)

	verify := func(publicKey, deviceID string, r *models.AuthorizeRoleResponse) error {
		return verifyDeviceAttestation(publicKey, grants.ActionAuthorize, "entry-1", deviceID, r.Attestation, authorizeResultDigest(r))
	}

	require.NoError(t, verify(devicePEM, "device-alpha", resp))
	require.NoError(t, verify("", "device-alpha", &models.AuthorizeRoleResponse{}),
		"entries planned without an enrolled key are accepted as before")

	_, otherKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	otherPEM, err := grants.EncodePublicKey(otherKey.Public().(ed25519.PublicKey))
	require.NoError(t, err)

	forged := *resp
	forged.Metadata = map[string]any{
		"grant_id":      "entry-1",
		"device_id":     "device-alpha",
		"username":      "tester",
		"broker_handle": "handle-forged",
	}

	for name, err := range map[string]error{
		"missing attestation":      verify(devicePEM, "device-alpha", &models.AuthorizeRoleResponse{Metadata: resp.Metadata}),
		"signed by another device": verify(otherPEM, "device-alpha", resp),
		"result changed":           verify(devicePEM, "device-alpha", &forged),
		"different device id":      verify(devicePEM, "device-beta", resp),
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, err)
			var appErr *temporal.ApplicationError
			require.True(t, errors.As(err, &appErr))
			assert.Equal(t, DeviceAttestationInvalidErrorType, appErr.Type())
			assert.True(t, appErr.NonRetryable())
		})
	}
}
