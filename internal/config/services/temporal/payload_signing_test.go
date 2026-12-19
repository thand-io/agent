package temporal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/models"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
)

type signedTestPayload struct {
	Identity string `json:"identity"`
	Role     string `json:"role"`
	Approved bool   `json:"approved"`
}

func newSignedTestConverter(t *testing.T, secret string, allowUnsigned bool) converter.DataConverter {
	t.Helper()
	codec, err := NewPayloadSigningCodec(secret, allowUnsigned)
	require.NoError(t, err)
	return converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), codec)
}

func TestPayloadSigningCodecRoundTrip(t *testing.T) {
	dc := newSignedTestConverter(t, "server-secret", false)

	payload, err := dc.ToPayload(signedTestPayload{Identity: "user@example.com", Role: "reader", Approved: true})
	require.NoError(t, err)
	assert.Equal(t, PayloadSigningEncoding, string(payload.GetMetadata()["encoding"]))

	var decoded signedTestPayload
	require.NoError(t, dc.FromPayload(payload, &decoded))
	assert.Equal(t, signedTestPayload{Identity: "user@example.com", Role: "reader", Approved: true}, decoded)
}

func TestPayloadSigningCodecRejectsUnsignedPayload(t *testing.T) {
	// A payload produced by a client holding only the Temporal credentials
	// (the default converter, no signing key).
	unsigned, err := converter.GetDefaultDataConverter().ToPayload(signedTestPayload{Identity: "attacker", Role: "admin", Approved: true})
	require.NoError(t, err)

	dc := newSignedTestConverter(t, "server-secret", false)

	var decoded signedTestPayload
	err = dc.FromPayload(unsigned, &decoded)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsigned")
	assert.Empty(t, decoded.Identity)
}

func TestPayloadSigningCodecAllowsUnsignedPayloadWhenConfigured(t *testing.T) {
	unsigned, err := converter.GetDefaultDataConverter().ToPayload(signedTestPayload{Identity: "legacy"})
	require.NoError(t, err)

	dc := newSignedTestConverter(t, "server-secret", true)

	var decoded signedTestPayload
	require.NoError(t, dc.FromPayload(unsigned, &decoded))
	assert.Equal(t, "legacy", decoded.Identity)
}

func TestPayloadSigningCodecRejectsWrongKey(t *testing.T) {
	forger := newSignedTestConverter(t, "some-other-secret", false)
	forged, err := forger.ToPayload(signedTestPayload{Identity: "attacker", Role: "admin"})
	require.NoError(t, err)

	dc := newSignedTestConverter(t, "server-secret", false)

	var decoded signedTestPayload
	err = dc.FromPayload(forged, &decoded)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "signature")
}

func TestPayloadSigningCodecRejectsTamperedData(t *testing.T) {
	dc := newSignedTestConverter(t, "server-secret", false)

	payload, err := dc.ToPayload(signedTestPayload{Identity: "user@example.com", Role: "reader"})
	require.NoError(t, err)

	// Swap the inner payload for a different one, keeping the original signature.
	other, err := dc.ToPayload(signedTestPayload{Identity: "attacker", Role: "admin"})
	require.NoError(t, err)

	tampered := &commonpb.Payload{
		Metadata: payload.GetMetadata(),
		Data:     other.GetData(),
	}

	var decoded signedTestPayload
	err = dc.FromPayload(tampered, &decoded)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "signature")
}

func TestPayloadSigningCodecRejectsMissingSignature(t *testing.T) {
	dc := newSignedTestConverter(t, "server-secret", false)

	payload, err := dc.ToPayload(signedTestPayload{Identity: "user@example.com"})
	require.NoError(t, err)

	stripped := &commonpb.Payload{
		Metadata: map[string][]byte{"encoding": payload.GetMetadata()["encoding"]},
		Data:     payload.GetData(),
	}

	var decoded signedTestPayload
	require.Error(t, dc.FromPayload(stripped, &decoded))
}

func TestNewPayloadSigningCodecRequiresSecret(t *testing.T) {
	_, err := NewPayloadSigningCodec("", false)
	require.Error(t, err)
}

func TestTemporalClientDataConverterSignsPayloads(t *testing.T) {
	tc := NewTemporalClient(&models.TemporalConfig{}, nil, "test-queue")
	require.NoError(t, tc.SetPayloadSigningSecret("server-secret"))

	payload, err := tc.newDataConverter().ToPayload(signedTestPayload{Identity: "user@example.com"})
	require.NoError(t, err)
	assert.Equal(t, PayloadSigningEncoding, string(payload.GetMetadata()["encoding"]))

	unsigned, err := converter.GetDefaultDataConverter().ToPayload(signedTestPayload{Identity: "attacker"})
	require.NoError(t, err)

	var decoded signedTestPayload
	require.Error(t, tc.newDataConverter().FromPayload(unsigned, &decoded))
}

func TestTemporalClientAllowUnsignedPayloadsConfig(t *testing.T) {
	tc := NewTemporalClient(&models.TemporalConfig{AllowUnsignedPayloads: true}, nil, "test-queue")
	require.NoError(t, tc.SetPayloadSigningSecret("server-secret"))

	unsigned, err := converter.GetDefaultDataConverter().ToPayload(signedTestPayload{Identity: "legacy"})
	require.NoError(t, err)

	var decoded signedTestPayload
	require.NoError(t, tc.newDataConverter().FromPayload(unsigned, &decoded))
	assert.Equal(t, "legacy", decoded.Identity)
}

func TestTemporalClientSetPayloadSigningSecretRequiresSecret(t *testing.T) {
	tc := NewTemporalClient(&models.TemporalConfig{}, nil, "test-queue")
	require.Error(t, tc.SetPayloadSigningSecret(""))
}
