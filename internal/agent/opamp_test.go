package agent

import (
	"testing"

	"github.com/serverlessworkflow/sdk-go/v3/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/config"
	"github.com/thand-io/agent/internal/models"
	sdkConstants "github.com/thand-io/agent/sdk/constants"
)

func newOpAMPTestConfig(login string, opampCfg models.OpAMPConfig) *config.Config {
	cfg := &config.Config{
		Login: models.LoginConfig{Endpoint: model.NewEndpoint(login)},
		OpAMP: opampCfg,
	}
	cfg.SetMode(sdkConstants.ModeAgent)
	return cfg
}

func TestOpAMPServerURL(t *testing.T) {
	url, err := OpAMPServerURL(newOpAMPTestConfig("https://thand.example.com/", models.OpAMPConfig{}))
	require.NoError(t, err)
	assert.Equal(t, "wss://thand.example.com/api/v1/opamp", url)

	url, err = OpAMPServerURL(newOpAMPTestConfig("http://localhost:8080", models.OpAMPConfig{}))
	require.NoError(t, err)
	assert.Equal(t, "ws://localhost:8080/api/v1/opamp", url)

	url, err = OpAMPServerURL(newOpAMPTestConfig("https://thand.example.com", models.OpAMPConfig{
		Endpoint: "wss://fleet.example.com/opamp",
	}))
	require.NoError(t, err)
	assert.Equal(t, "wss://fleet.example.com/opamp", url)
}

func TestStartOpAMPClientRefusesUnsafeSetups(t *testing.T) {
	// Off by default.
	client, err := StartOpAMPClient(newOpAMPTestConfig("https://thand.example.com", models.OpAMPConfig{}))
	require.NoError(t, err)
	assert.Nil(t, client)

	// No trust anchor: refuse rather than accept unsigned config.
	_, err = StartOpAMPClient(newOpAMPTestConfig("https://thand.example.com", models.OpAMPConfig{Enabled: true}))
	assert.ErrorContains(t, err, "trust anchor")

	// Plain text to a remote host: refuse before sending the session token.
	_, err = StartOpAMPClient(newOpAMPTestConfig("http://thand.example.com", models.OpAMPConfig{
		Enabled:                true,
		AllowInsecureLocalhost: true,
		TrustOnFirstUse:        true,
	}))
	assert.ErrorContains(t, err, "plain-text")
}

func TestApplyOpAMPPolicyOnlyTouchesLogLevel(t *testing.T) {
	require.NoError(t, applyOpAMPPolicy(&models.OpAMPAgentPolicy{}))
	assert.Error(t, applyOpAMPPolicy(&models.OpAMPAgentPolicy{LogLevel: "nope"}))
}
