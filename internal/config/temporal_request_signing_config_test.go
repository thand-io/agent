package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTemporalRequestSigningConfigLoads(t *testing.T) {
	cfg := viperFromYAML(t, `
services:
  temporal:
    host: temporal.example.com
    request_signing:
      mode: enforce
      key_id: server-eu-1
      private_key_file: /etc/thand/temporal-signing.pem
      max_skew: 5m
      trusted_keys:
        - id: server-us-1
          kind: server
          public_key: MCowBQYDK2VwAyEAGb9ECWmEzf6FQbrBZ9w7lshQhqowtrbLDFw4rXAxZuE=
        - id: 6f1c2d8e-0000-4000-8000-000000000042
          kind: agent
          public_key: Gb9ECWmEzf6FQbrBZ9w7lshQhqowtrbLDFw4rXAxZuE=
`)
	tc := cfg.Services.GetTemporalConfig()
	require.NotNil(t, tc)
	rs := tc.RequestSigning
	assert.Equal(t, "enforce", rs.Mode)
	assert.Equal(t, "server-eu-1", rs.KeyID)
	assert.Equal(t, "/etc/thand/temporal-signing.pem", rs.PrivateKeyFile)
	assert.Equal(t, 5*time.Minute, rs.MaxSkew)
	require.Len(t, rs.TrustedKeys, 2)
	assert.Equal(t, "server-us-1", rs.TrustedKeys[0].ID)
	assert.Equal(t, "server", rs.TrustedKeys[0].Kind)
	assert.Equal(t, "agent", rs.TrustedKeys[1].Kind)
	assert.Equal(t, "Gb9ECWmEzf6FQbrBZ9w7lshQhqowtrbLDFw4rXAxZuE=", rs.TrustedKeys[1].PublicKey)
}
