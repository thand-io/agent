package grants

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

func newTestSigner(t *testing.T) *Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := NewSigner(key)
	require.NoError(t, err)
	return signer
}

func testGrant() Grant {
	return Grant{
		ID:            "entry-1",
		WorkflowID:    "wf-1",
		Provider:      "local-elevation",
		DeviceID:      "device-a",
		Identity:      "user@example.com",
		RequestDigest: "digest-1",
		IssuedAt:      testNow,
		NotBefore:     testNow.Add(-time.Minute),
		AuthorizeBy:   testNow.Add(5 * time.Minute),
		ExpiresAt:     testNow.Add(24 * time.Hour),
	}
}

func testExpectation(action Action, now time.Time) Expectation {
	return Expectation{
		Action:        action,
		GrantID:       "entry-1",
		DeviceID:      "device-a",
		Provider:      "local-elevation",
		RequestDigest: "digest-1",
		Now:           now,
		ClockSkew:     time.Second,
	}
}

func TestVerifyGrant(t *testing.T) {
	server := newTestSigner(t)
	verifier, err := NewVerifier(server.PublicKey())
	require.NoError(t, err)

	issue := func(t *testing.T, mutate func(*Grant)) *Envelope {
		g := testGrant()
		if mutate != nil {
			mutate(&g)
		}
		env, err := server.IssueGrant(g)
		require.NoError(t, err)
		return env
	}

	tests := []struct {
		name    string
		env     func(t *testing.T) *Envelope
		expect  Expectation
		wantErr error
	}{
		{
			name:   "valid authorize",
			env:    func(t *testing.T) *Envelope { return issue(t, nil) },
			expect: testExpectation(ActionAuthorize, testNow),
		},
		{
			name:   "valid revoke after the authorize window",
			env:    func(t *testing.T) *Envelope { return issue(t, nil) },
			expect: testExpectation(ActionRevoke, testNow.Add(time.Hour)),
		},
		{
			name:    "missing grant",
			env:     func(t *testing.T) *Envelope { return nil },
			expect:  testExpectation(ActionAuthorize, testNow),
			wantErr: ErrMissing,
		},
		{
			name: "tampered payload",
			env: func(t *testing.T) *Envelope {
				env := issue(t, nil)
				var g Grant
				require.NoError(t, json.Unmarshal(env.Payload, &g))
				g.DeviceID = "device-b"
				payload, err := json.Marshal(g)
				require.NoError(t, err)
				env.Payload = payload
				return env
			},
			expect:  testExpectation(ActionAuthorize, testNow),
			wantErr: ErrBadSignature,
		},
		{
			name: "tampered signature",
			env: func(t *testing.T) *Envelope {
				env := issue(t, nil)
				env.Signature[0] ^= 0xff
				return env
			},
			expect:  testExpectation(ActionAuthorize, testNow),
			wantErr: ErrBadSignature,
		},
		{
			name: "signed by an untrusted key",
			env: func(t *testing.T) *Envelope {
				env, err := newTestSigner(t).IssueGrant(testGrant())
				require.NoError(t, err)
				return env
			},
			expect:  testExpectation(ActionAuthorize, testNow),
			wantErr: ErrUnknownKey,
		},
		{
			name: "attestation signature cannot pass as a grant",
			env: func(t *testing.T) *Envelope {
				env, err := server.SignAttestation(Attestation{GrantID: "entry-1"})
				require.NoError(t, err)
				return env
			},
			expect:  testExpectation(ActionAuthorize, testNow),
			wantErr: ErrBadSignature,
		},
		{
			name: "wrong device",
			env:  func(t *testing.T) *Envelope { return issue(t, nil) },
			expect: func() Expectation {
				e := testExpectation(ActionAuthorize, testNow)
				e.DeviceID = "device-b"
				return e
			}(),
			wantErr: ErrWrongDevice,
		},
		{
			name: "different request",
			env:  func(t *testing.T) *Envelope { return issue(t, nil) },
			expect: func() Expectation {
				e := testExpectation(ActionAuthorize, testNow)
				e.RequestDigest = "digest-2"
				return e
			}(),
			wantErr: ErrMismatch,
		},
		{
			name: "different provider",
			env:  func(t *testing.T) *Envelope { return issue(t, nil) },
			expect: func() Expectation {
				e := testExpectation(ActionAuthorize, testNow)
				e.Provider = "aws"
				return e
			}(),
			wantErr: ErrMismatch,
		},
		{
			name: "different grant id",
			env:  func(t *testing.T) *Envelope { return issue(t, nil) },
			expect: func() Expectation {
				e := testExpectation(ActionAuthorize, testNow)
				e.GrantID = "entry-2"
				return e
			}(),
			wantErr: ErrMismatch,
		},
		{
			name:    "authorize after the authorize window",
			env:     func(t *testing.T) *Envelope { return issue(t, nil) },
			expect:  testExpectation(ActionAuthorize, testNow.Add(10*time.Minute)),
			wantErr: ErrExpired,
		},
		{
			name:    "revoke after expiry",
			env:     func(t *testing.T) *Envelope { return issue(t, nil) },
			expect:  testExpectation(ActionRevoke, testNow.Add(48*time.Hour)),
			wantErr: ErrExpired,
		},
		{
			name:    "not yet valid",
			env:     func(t *testing.T) *Envelope { return issue(t, nil) },
			expect:  testExpectation(ActionAuthorize, testNow.Add(-time.Hour)),
			wantErr: ErrNotYetValid,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			grant, err := verifier.Verify(tt.env(t), tt.expect)
			if tt.wantErr != nil {
				require.Error(t, err)
				assert.True(t, errors.Is(err, tt.wantErr), "got %v, want %v", err, tt.wantErr)
				assert.Nil(t, grant)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "entry-1", grant.ID)
			assert.NotEmpty(t, grant.Nonce)
		})
	}
}

func TestIssueGrantRejectsIncompleteGrants(t *testing.T) {
	server := newTestSigner(t)

	g := testGrant()
	g.DeviceID = ""
	_, err := server.IssueGrant(g)
	assert.ErrorContains(t, err, "device_id")

	g = testGrant()
	g.AuthorizeBy = g.NotBefore
	_, err = server.IssueGrant(g)
	assert.ErrorContains(t, err, "inconsistent")
}

func TestIssueGrantUsesFreshNonces(t *testing.T) {
	server := newTestSigner(t)
	verifier, err := NewVerifier(server.PublicKey())
	require.NoError(t, err)

	first, err := server.IssueGrant(testGrant())
	require.NoError(t, err)
	second, err := server.IssueGrant(testGrant())
	require.NoError(t, err)

	g1, err := verifier.Verify(first, testExpectation(ActionAuthorize, testNow))
	require.NoError(t, err)
	g2, err := verifier.Verify(second, testExpectation(ActionAuthorize, testNow))
	require.NoError(t, err)
	assert.NotEqual(t, g1.Nonce, g2.Nonce)
}

func TestVerifyAttestation(t *testing.T) {
	device := newTestSigner(t)
	expect := AttestationExpectation{
		Action:       ActionAuthorize,
		GrantID:      "entry-1",
		DeviceID:     "device-a",
		ResultDigest: "result-1",
	}
	att := Attestation{
		GrantID:      "entry-1",
		Action:       ActionAuthorize,
		DeviceID:     "device-a",
		Outcome:      OutcomeGranted,
		ResultDigest: "result-1",
		IssuedAt:     testNow,
	}

	env, err := device.SignAttestation(att)
	require.NoError(t, err)

	got, err := VerifyAttestation(env, device.PublicKey(), expect)
	require.NoError(t, err)
	assert.Equal(t, OutcomeGranted, got.Outcome)

	_, err = VerifyAttestation(env, newTestSigner(t).PublicKey(), expect)
	assert.ErrorIs(t, err, ErrUnknownKey, "an attestation from another device key must fail")

	other := expect
	other.ResultDigest = "result-2"
	_, err = VerifyAttestation(env, device.PublicKey(), other)
	assert.ErrorIs(t, err, ErrAttestationBad)

	other = expect
	other.Action = ActionRevoke
	_, err = VerifyAttestation(env, device.PublicKey(), other)
	assert.ErrorIs(t, err, ErrAttestationBad)

	_, err = VerifyAttestation(nil, device.PublicKey(), expect)
	assert.ErrorIs(t, err, ErrMissing)

	grantEnv, err := device.IssueGrant(testGrant())
	require.NoError(t, err)
	_, err = VerifyAttestation(grantEnv, device.PublicKey(), expect)
	assert.ErrorIs(t, err, ErrBadSignature, "a grant signature cannot pass as an attestation")
}

func TestUsedGrantStores(t *testing.T) {
	stores := map[string]func(t *testing.T) UsedGrantStore{
		"memory": func(t *testing.T) UsedGrantStore { return NewMemoryStore() },
		"file": func(t *testing.T) UsedGrantStore {
			return NewFileStore(filepath.Join(t.TempDir(), "state", "used.json"))
		},
	}

	for name, newStore := range stores {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			expires := testNow.Add(time.Hour)

			require.NoError(t, store.Claim("g1", "wf/run-1", expires, testNow))
			require.NoError(t, store.Claim("g1", "wf/run-1", expires, testNow), "a retry of the same execution is allowed")
			assert.ErrorIs(t, store.Claim("g1", "wf/run-2", expires, testNow), ErrReplayed)
			require.NoError(t, store.Claim("g2", "wf/run-2", expires, testNow))

			// Once the grant has expired its entry is dropped; verification
			// rejects the expired grant before the store is consulted.
			require.NoError(t, store.Claim("g1", "wf/run-3", expires, expires.Add(time.Second)))
		})
	}
}

func TestFileStoreSurvivesRestartAndFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "used.json")
	expires := testNow.Add(time.Hour)

	require.NoError(t, NewFileStore(path).Claim("g1", "run-1", expires, testNow))
	assert.ErrorIs(t, NewFileStore(path).Claim("g1", "run-2", expires, testNow), ErrReplayed)

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))
	assert.ErrorContains(t, NewFileStore(path).Claim("g3", "run-1", expires, testNow), "unreadable")
}

func TestKeyParsing(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	der, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)
	pemPriv := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))

	parsed, err := ParsePrivateKey(pemPriv)
	require.NoError(t, err)
	assert.True(t, parsed.Equal(priv))

	parsed, err = ParsePrivateKey(base64.StdEncoding.EncodeToString(priv.Seed()))
	require.NoError(t, err)
	assert.True(t, parsed.Equal(priv))

	pemPub, err := EncodePublicKey(pub)
	require.NoError(t, err)
	parsedPub, err := ParsePublicKey(pemPub)
	require.NoError(t, err)
	assert.True(t, parsedPub.Equal(pub))

	parsedPub, err = ParsePublicKey(base64.StdEncoding.EncodeToString(pub))
	require.NoError(t, err)
	assert.True(t, parsedPub.Equal(pub))

	_, err = ParsePrivateKey("not a key")
	assert.Error(t, err)
	_, err = ParsePublicKey("")
	assert.Error(t, err)
}

func TestBuildServerRuntimeDerivesAStableKeyFromTheSecret(t *testing.T) {
	store := NewMemoryAgentKeyStore()
	a, err := BuildServerRuntime(Config{}, "server-secret", store)
	require.NoError(t, err)
	b, err := BuildServerRuntime(Config{}, "server-secret", store)
	require.NoError(t, err)
	assert.Equal(t, a.Signer.KeyID(), b.Signer.KeyID(), "servers sharing a secret share the grant key")
	assert.Nil(t, a.Verifier)
	assert.Nil(t, a.DeviceKey, "servers hold no agent key")

	other, err := BuildServerRuntime(Config{}, "another-secret", store)
	require.NoError(t, err)
	assert.NotEqual(t, a.Signer.KeyID(), other.Signer.KeyID())

	_, err = BuildServerRuntime(Config{}, "", store)
	assert.Error(t, err)
}

func TestBuildAgentRuntimeCreatesItsKeyAndPinsTheServerKey(t *testing.T) {
	dir := t.TempDir()
	agent, err := BuildAgentRuntime(Config{}, dir)
	require.NoError(t, err)
	require.NotNil(t, agent.DeviceKey)
	require.NotNil(t, agent.Used)
	assert.Nil(t, agent.Verifier, "nothing is pinned before registration")
	assert.Nil(t, agent.Signer, "agents never hold the grant signing key")

	again, err := BuildAgentRuntime(Config{}, dir)
	require.NoError(t, err)
	assert.Equal(t, agent.DeviceKey.KeyID(), again.DeviceKey.KeyID(), "the agent key is reused across restarts")

	server, err := BuildServerRuntime(Config{}, "server-secret", nil)
	require.NoError(t, err)
	serverKey, err := server.ServerPublicKey()
	require.NoError(t, err)

	pinned, err := agent.WithServerKey(serverKey)
	require.NoError(t, err)
	require.NotNil(t, pinned.Verifier)
	assert.Nil(t, agent.Verifier, "pinning returns a new runtime")

	restarted, err := BuildAgentRuntime(Config{}, dir)
	require.NoError(t, err)
	require.NotNil(t, restarted.Verifier, "the pin survives a restart")

	_, err = pinned.WithServerKey(serverKey)
	require.NoError(t, err, "the same key again is fine")

	rogue, err := BuildServerRuntime(Config{}, "another-secret", nil)
	require.NoError(t, err)
	rogueKey, err := rogue.ServerPublicKey()
	require.NoError(t, err)
	_, err = pinned.WithServerKey(rogueKey)
	assert.ErrorIs(t, err, ErrServerKeyChanged)

	stillPinned, err := LoadPinnedServerKey(dir)
	require.NoError(t, err)
	assert.True(t, stillPinned.Equal(server.Signer.PublicKey()), "a changed key never replaces the pin")
}
