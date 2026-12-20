package grants

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newAgentKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	encoded, err := EncodePublicKey(pub)
	require.NoError(t, err)
	return encoded
}

const testAgentID = "11111111-2222-3333-4444-555555555555"

func TestEnrollAgentKeyBindsTheKeyToTheEnrollingUser(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryAgentKeyStore()
	now := time.Now()
	first := newAgentKey(t)

	result, err := EnrollAgentKey(ctx, store, testAgentID, first, "alice@example.com", now)
	require.NoError(t, err)
	assert.Equal(t, EnrollCreated, result)

	result, err = EnrollAgentKey(ctx, store, testAgentID, first, "alice@example.com", now)
	require.NoError(t, err)
	assert.Equal(t, EnrollUnchanged, result)

	_, err = EnrollAgentKey(ctx, store, testAgentID, newAgentKey(t), "mallory@example.com", now)
	assert.ErrorIs(t, err, ErrAgentKeyOwnedByAnotherUser, "another user cannot replace the key")

	record, err := store.Get(ctx, testAgentID)
	require.NoError(t, err)
	assert.Equal(t, first, record.PublicKey)
	assert.Equal(t, "alice@example.com", record.EnrolledBy)

	second := newAgentKey(t)
	result, err = EnrollAgentKey(ctx, store, testAgentID, second, "ALICE@example.com", now)
	require.NoError(t, err)
	assert.Equal(t, EnrollReplaced, result, "the enrolling user may replace their own agent's key")

	rt := &Runtime{AgentKeys: store}
	key, err := rt.AgentPublicKeyFor(ctx, testAgentID)
	require.NoError(t, err)
	assert.Equal(t, second, key)
	key, err = rt.AgentPublicKeyFor(ctx, "99999999-2222-3333-4444-555555555555")
	require.NoError(t, err)
	assert.Empty(t, key)
}

func TestEnrollAgentKeyRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryAgentKeyStore()
	_, err := EnrollAgentKey(ctx, store, "../etc/passwd", newAgentKey(t), "alice@example.com", time.Now())
	assert.Error(t, err)
	_, err = EnrollAgentKey(ctx, store, testAgentID, "not a key", "alice@example.com", time.Now())
	assert.Error(t, err)
	_, err = EnrollAgentKey(ctx, store, testAgentID, newAgentKey(t), "", time.Now())
	assert.Error(t, err)
	_, err = EnrollAgentKey(ctx, nil, testAgentID, newAgentKey(t), "alice@example.com", time.Now())
	assert.ErrorIs(t, err, ErrNoAgentKeyStore)
}

type gcmSealer struct{ aead cipher.AEAD }

func newGCMSealer(t *testing.T) *gcmSealer {
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	aead, err := cipher.NewGCM(block)
	require.NoError(t, err)
	return &gcmSealer{aead: aead}
}

func (g *gcmSealer) Encrypt(_ context.Context, plain []byte) ([]byte, error) {
	nonce := make([]byte, g.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.aead.Seal(nonce, nonce, plain, nil), nil
}

func (g *gcmSealer) Decrypt(_ context.Context, sealed []byte) ([]byte, error) {
	n := g.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("short ciphertext")
	}
	return g.aead.Open(nil, sealed[:n], sealed[n:], nil)
}

func TestSealedAgentKeyStoreRoundTripAndTamper(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sealer := newGCMSealer(t)
	store := NewSealedAgentKeyStore(func() Sealer { return sealer }, NewDirSecretBackend(dir), nil)

	missing, err := store.Get(ctx, testAgentID)
	require.NoError(t, err)
	assert.Nil(t, missing)

	key := newAgentKey(t)
	_, err = EnrollAgentKey(ctx, store, testAgentID, key, "alice@example.com", time.Now())
	require.NoError(t, err)

	// A fresh store over the same directory (a restart) sees the record.
	reopened := NewSealedAgentKeyStore(func() Sealer { return sealer }, NewDirSecretBackend(dir), nil)
	record, err := reopened.Get(ctx, testAgentID)
	require.NoError(t, err)
	require.NotNil(t, record)
	assert.Equal(t, key, record.PublicKey)

	raw, err := os.ReadFile(filepath.Join(dir, agentKeySecretName(testAgentID)))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "alice@example.com", "records are sealed at rest")
	raw[len(raw)-1] ^= 0xff
	require.NoError(t, os.WriteFile(filepath.Join(dir, agentKeySecretName(testAgentID)), raw, 0o600))
	_, err = reopened.Get(ctx, testAgentID)
	assert.Error(t, err, "a record edited at rest is refused, not treated as missing")

	unavailable := NewSealedAgentKeyStore(func() Sealer { return nil }, NewDirSecretBackend(dir), nil)
	_, err = unavailable.Get(ctx, testAgentID)
	assert.Error(t, err)
}
