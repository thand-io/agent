package temporal

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/config/services/temporal/signedreq"
	"github.com/thand-io/agent/internal/models"
)

func writeSigningKey(t *testing.T) (string, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "signing.pem")
	require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600))
	return path, pub
}

func TestSetRequestSigning(t *testing.T) {
	keyFile, ownPub := writeSigningKey(t)
	otherPub, _, _ := ed25519.GenerateKey(rand.Reader)
	other := base64.StdEncoding.EncodeToString(otherPub)

	newClient := func(rs models.TemporalRequestSigningConfig) *TemporalClient {
		return NewTemporalClient(&models.TemporalConfig{Namespace: "default", RequestSigning: rs}, nil, "default")
	}

	t.Run("off by default", func(t *testing.T) {
		c := newClient(models.TemporalRequestSigningConfig{})
		require.NoError(t, c.SetRequestSigning("server-1", signedreq.PrincipalServer))
		assert.Nil(t, c.requestSigning)
		assert.Nil(t, c.requestSigning.clientInterceptors())
		assert.Nil(t, c.requestSigning.workerInterceptors())
	})

	t.Run("unknown mode", func(t *testing.T) {
		c := newClient(models.TemporalRequestSigningConfig{Mode: "strict"})
		assert.ErrorContains(t, c.SetRequestSigning("server-1", signedreq.PrincipalServer), "off, audit or enforce")
	})

	t.Run("enforce needs a private key", func(t *testing.T) {
		c := newClient(models.TemporalRequestSigningConfig{Mode: "enforce"})
		assert.ErrorContains(t, c.SetRequestSigning("server-1", signedreq.PrincipalServer), "private_key_file")
	})

	t.Run("audit without a key verifies but doesn't sign", func(t *testing.T) {
		c := newClient(models.TemporalRequestSigningConfig{Mode: "audit"})
		require.NoError(t, c.SetRequestSigning("server-1", signedreq.PrincipalServer))
		assert.Nil(t, c.requestSigning.clientInterceptors())
		assert.Len(t, c.requestSigning.workerInterceptors(), 1)
	})

	t.Run("enforce with key trusts itself and listed keys", func(t *testing.T) {
		c := newClient(models.TemporalRequestSigningConfig{
			Mode:           "enforce",
			PrivateKeyFile: keyFile,
			TrustedKeys:    []models.TemporalTrustedKey{{ID: "agent-1", Kind: "agent", PublicKey: other}},
		})
		require.NoError(t, c.SetRequestSigning("server-1", signedreq.PrincipalServer))
		require.NotNil(t, c.requestSigning.signer)
		assert.Equal(t, "server-1", c.requestSigning.signer.KeyID)
		assert.Equal(t, "default", c.requestSigning.signer.Namespace)
		assert.Equal(t, signedreq.ModeEnforce, c.requestSigning.verifier.Mode)

		pub, who, ok := c.requestSigning.verifier.Keys.Lookup("server-1")
		require.True(t, ok)
		assert.True(t, pub.Equal(ownPub))
		assert.Equal(t, signedreq.PrincipalServer, who.Kind)

		_, who, ok = c.requestSigning.verifier.Keys.Lookup("agent-1")
		require.True(t, ok)
		assert.Equal(t, signedreq.PrincipalAgent, who.Kind)
	})

	t.Run("configured key ID wins", func(t *testing.T) {
		c := newClient(models.TemporalRequestSigningConfig{Mode: "audit", PrivateKeyFile: keyFile, KeyID: "server-eu-1"})
		require.NoError(t, c.SetRequestSigning("machine-uuid", signedreq.PrincipalServer))
		assert.Equal(t, "server-eu-1", c.requestSigning.signer.KeyID)
	})

	t.Run("trusted entry for own ID must match own key", func(t *testing.T) {
		c := newClient(models.TemporalRequestSigningConfig{
			Mode:           "audit",
			PrivateKeyFile: keyFile,
			TrustedKeys:    []models.TemporalTrustedKey{{ID: "server-1", Kind: "server", PublicKey: other}},
		})
		assert.ErrorContains(t, c.SetRequestSigning("server-1", signedreq.PrincipalServer), "doesn't match")
	})

	for name, tk := range map[string]models.TemporalTrustedKey{
		"missing id": {Kind: "agent", PublicKey: other},
		"bad kind":   {ID: "x", Kind: "robot", PublicKey: other},
		"bad key":    {ID: "x", Kind: "agent", PublicKey: "not-a-key"},
	} {
		t.Run("trusted key: "+name, func(t *testing.T) {
			c := newClient(models.TemporalRequestSigningConfig{Mode: "audit", TrustedKeys: []models.TemporalTrustedKey{tk}})
			assert.Error(t, c.SetRequestSigning("server-1", signedreq.PrincipalServer))
		})
	}

	t.Run("duplicate trusted key", func(t *testing.T) {
		c := newClient(models.TemporalRequestSigningConfig{Mode: "audit", TrustedKeys: []models.TemporalTrustedKey{
			{ID: "a", Kind: "agent", PublicKey: other}, {ID: "a", Kind: "agent", PublicKey: other},
		}})
		assert.ErrorContains(t, c.SetRequestSigning("server-1", signedreq.PrincipalServer), "duplicate")
	})
}
