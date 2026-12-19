package thand

import (
	"fmt"
	"strings"

	"github.com/thand-io/agent/internal/grants"
	"github.com/thand-io/agent/internal/models"
	"go.temporal.io/sdk/temporal"
)

// DeviceAttestationInvalidErrorType marks a device result the server would
// not accept because the device's signed attestation did not verify.
const DeviceAttestationInvalidErrorType = "DeviceAttestationInvalid"

// verifyDeviceAttestation checks a device's signed statement of what it did
// against the device public key recorded in the execution plan.
//
// It runs in workflow code, so it uses only values from history: the public
// key was recorded at planning time and the attestation arrives in the child
// workflow result. Ed25519 verification is a pure function, so replay always
// reaches the same answer. Entries planned without a device key (devices not
// yet enrolled, with grants not required) are accepted as before.
func verifyDeviceAttestation(
	devicePublicKey string,
	action grants.Action,
	entryID string,
	deviceID string,
	attestation *grants.Envelope,
	resultDigest func() (string, error),
) error {
	if strings.TrimSpace(devicePublicKey) == "" {
		return nil
	}
	fail := func(err error) error {
		return temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("result from device %q for %s could not be verified: %v", deviceID, action, err),
			DeviceAttestationInvalidErrorType,
			err,
		)
	}

	key, err := grants.ParsePublicKey(devicePublicKey)
	if err != nil {
		return fail(err)
	}
	digest, err := resultDigest()
	if err != nil {
		return fail(err)
	}
	if _, err := grants.VerifyAttestation(attestation, key, grants.AttestationExpectation{
		Action:       action,
		GrantID:      entryID,
		DeviceID:     deviceID,
		ResultDigest: digest,
	}); err != nil {
		return fail(err)
	}
	return nil
}

func authorizeResultDigest(resp *models.AuthorizeRoleResponse) func() (string, error) {
	return func() (string, error) { return models.GrantAuthorizeResultDigest(resp) }
}

func revokeResultDigest(entryID string) func() (string, error) {
	return func() (string, error) { return models.GrantRevokeResultDigest(entryID) }
}
