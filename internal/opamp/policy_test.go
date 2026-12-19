package opamp

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/models"
)

func TestDecodePolicy(t *testing.T) {
	policy, err := DecodePolicy([]byte(`{"log_level":"debug","minimum_version":"1.4.0"}`))
	require.NoError(t, err)
	assert.Equal(t, "debug", policy.LogLevel)
	assert.Equal(t, "1.4.0", policy.MinimumVersion)
}

func TestDecodePolicyRejects(t *testing.T) {
	cases := map[string]string{
		// Anything outside the typed policy, such as providers or endpoints,
		// is refused rather than ignored.
		"unknown field":  `{"log_level":"info","providers":{"x":{"provider":"saml"}}}`,
		"endpoint":       `{"endpoint":"https://evil.example"}`,
		"expression":     `{"log_level":"${ .AWS_SECRET_ACCESS_KEY }"}`,
		"bad level":      `{"log_level":"loud"}`,
		"bad version":    `{"minimum_version":"not-a-version"}`,
		"trailing data":  `{"log_level":"info"} {"log_level":"debug"}`,
		"not an object":  `["info"]`,
		"wrong type":     `{"log_level":3}`,
		"oversized body": `{"log_level":"` + string(make([]byte, maxPolicySize)) + `"}`,
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := DecodePolicy([]byte(body))
			assert.Error(t, err)
		})
	}

	_, err := DecodePolicy([]byte(`{"minimum_version":"${ env.HOME }"}`))
	assert.True(t, errors.Is(err, ErrPolicyExpression))
}

func TestEncodePolicyIsStable(t *testing.T) {
	policy := &models.OpAMPAgentPolicy{LogLevel: "warn"}
	body1, hash1, err := EncodePolicy(policy)
	require.NoError(t, err)
	body2, hash2, err := EncodePolicy(&models.OpAMPAgentPolicy{LogLevel: "warn"})
	require.NoError(t, err)
	assert.Equal(t, body1, body2)
	assert.Equal(t, hash1, hash2)

	_, other, err := EncodePolicy(&models.OpAMPAgentPolicy{LogLevel: "info"})
	require.NoError(t, err)
	assert.NotEqual(t, hash1, other)

	empty, _, err := EncodePolicy(nil)
	require.NoError(t, err)
	assert.Equal(t, "{}", string(empty))
}

func TestMeetsMinimumVersion(t *testing.T) {
	policy := &models.OpAMPAgentPolicy{MinimumVersion: "1.4.0"}
	assert.True(t, MeetsMinimumVersion(policy, "1.4.0"))
	assert.True(t, MeetsMinimumVersion(policy, "v1.5.2"))
	assert.False(t, MeetsMinimumVersion(policy, "1.3.9"))
	assert.True(t, MeetsMinimumVersion(policy, "unknown"), "dev builds are not flagged")
	assert.True(t, MeetsMinimumVersion(nil, "0.0.1"))
}

func TestValidateServerURL(t *testing.T) {
	valid := []string{
		"wss://thand.example.com/api/v1/opamp",
		"https://thand.example.com/api/v1/opamp",
	}
	for _, raw := range valid {
		_, err := ValidateServerURL(raw, false)
		assert.NoError(t, err, raw)
	}

	_, err := ValidateServerURL("ws://127.0.0.1:5225/api/v1/opamp", true)
	assert.NoError(t, err)
	_, err = ValidateServerURL("ws://localhost:5225/api/v1/opamp", true)
	assert.NoError(t, err)

	invalid := map[string]bool{
		"ws://127.0.0.1/api/v1/opamp":             false, // insecure not allowed
		"ws://thand.example.com/api/v1/opamp":     true,  // insecure, not loopback
		"http://10.0.0.5/api/v1/opamp":            true,
		"wss://user:pass@thand.example.com/opamp": true,
		"ftp://thand.example.com/opamp":           true,
		"wss:///opamp":                            true,
	}
	for raw, allowInsecure := range invalid {
		_, err := ValidateServerURL(raw, allowInsecure)
		assert.Error(t, err, raw)
	}
}
