package opamp

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-telemetry/opamp-go/signing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/models"
)

type testPKI struct {
	signer *signing.LocalSigner
	anchor signing.PayloadTrustProvider
}

func newTestPKI(t *testing.T) testPKI {
	t.Helper()
	ca, caKey, err := signing.GenerateCA(signing.AlgorithmECDSAP256SHA256, signing.CertOptions{CommonName: "thand fleet signing root"})
	require.NoError(t, err)
	leaf, leafKey, err := signing.GenerateLeaf(signing.AlgorithmECDSAP256SHA256, ca, caKey, signing.CertOptions{
		CommonName:  "thand fleet signer",
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	})
	require.NoError(t, err)
	signer, err := signing.NewLocalSigner(leafKey, []*x509.Certificate{leaf})
	require.NoError(t, err)

	roots := x509.NewCertPool()
	roots.AddCert(ca)
	verifier, err := signing.NewLocalVerifier(roots)
	require.NoError(t, err)

	return testPKI{signer: signer, anchor: signing.FixedAnchor(verifier)}
}

// startTestServer serves the OpAMP endpoint. The stand-in auth layer accepts
// "Bearer <email>" and rejects requests without a token, as the Thand session
// middleware does.
func startTestServer(t *testing.T, signer signing.Signer, policy *models.OpAMPAgentPolicy) (*Server, string) {
	t.Helper()
	server, err := NewServer(ServerSettings{Signer: signer, Policy: policy})
	require.NoError(t, err)
	handler, connContext, err := server.Attach(ServerSettings{PingInterval: time.Second})
	require.NoError(t, err)

	httpServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		owner := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if len(owner) == 0 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler(w, r.WithContext(WithOwner(r.Context(), owner)))
	}))
	httpServer.Config.ConnContext = connContext
	httpServer.Start()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Stop(ctx)
		httpServer.Close()
	})

	return server, httpServer.URL
}

type policyRecorder struct {
	mu      sync.Mutex
	applied []*models.OpAMPAgentPolicy
}

func (p *policyRecorder) apply(policy *models.OpAMPAgentPolicy) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.applied = append(p.applied, policy)
	return nil
}

func (p *policyRecorder) last() *models.OpAMPAgentPolicy {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.applied) == 0 {
		return nil
	}
	return p.applied[len(p.applied)-1]
}

func startTestClient(t *testing.T, serverURL string, anchor signing.PayloadTrustProvider, owner string, recorder *policyRecorder) *Client {
	t.Helper()
	client, err := NewClient(ClientSettings{
		ServerURL:              serverURL,
		AllowInsecureLocalhost: true,
		TrustProvider:          anchor,
		TokenFunc:              func() (string, error) { return owner, nil },
		InstanceUID:            uuid.Must(uuid.NewV7()),
		Version:                "1.3.0",
		Identifying:            map[string]string{"service.name": "thand-agent"},
		Attributes:             map[string]string{"host.name": "laptop-1", "os.type": "darwin"},
		ApplyPolicy:            recorder.apply,
		Components: func() map[string]ComponentHealth {
			return map[string]ComponentHealth{"login_session": {Healthy: true, Status: "active"}}
		},
		HeartbeatInterval: 200 * time.Millisecond,
	})
	require.NoError(t, err)
	require.NoError(t, client.Start(context.Background()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = client.Stop(ctx)
	})
	return client
}

func wsURL(httpURL string) string {
	return "ws" + strings.TrimPrefix(httpURL, "http") + "/opamp"
}

func TestAgentEnrolsAndAppliesSignedPolicy(t *testing.T) {
	for _, transport := range []string{"websocket", "http"} {
		t.Run(transport, func(t *testing.T) {
			pki := newTestPKI(t)
			server, baseURL := startTestServer(t, pki.signer, &models.OpAMPAgentPolicy{LogLevel: "debug", MinimumVersion: "1.4.0"})

			url := baseURL + "/opamp"
			if transport == "websocket" {
				url = wsURL(baseURL)
			}

			recorder := &policyRecorder{}
			startTestClient(t, url, pki.anchor, "alice@example.com", recorder)

			require.Eventually(t, func() bool {
				agents := server.Fleet().List("alice@example.com", false)
				return len(agents) == 1 && agents[0].PolicyStatus == "APPLIED" && !agents[0].Healthy
			}, 10*time.Second, 50*time.Millisecond)

			assert.Equal(t, "debug", recorder.last().LogLevel)

			agent := server.Fleet().List("alice@example.com", false)[0]
			assert.Equal(t, "alice@example.com", agent.Owner)
			assert.True(t, agent.Connected)
			assert.True(t, agent.Attested)
			assert.Equal(t, "thand-agent", agent.Identifying["service.name"])
			assert.Equal(t, "laptop-1", agent.Attributes["host.name"])
			// 1.3.0 is below the fleet minimum of 1.4.0.
			assert.Equal(t, "update required", agent.HealthStatus)
			assert.Equal(t, "active", agent.Components["login_session"])

			assert.Empty(t, server.Fleet().List("bob@example.com", false), "other users can't see alice's agent")
		})
	}
}

func TestServerPushesPolicyChanges(t *testing.T) {
	pki := newTestPKI(t)
	server, baseURL := startTestServer(t, pki.signer, &models.OpAMPAgentPolicy{LogLevel: "info"})

	recorder := &policyRecorder{}
	startTestClient(t, wsURL(baseURL), pki.anchor, "alice@example.com", recorder)

	require.Eventually(t, func() bool {
		policy := recorder.last()
		return policy != nil && policy.LogLevel == "info"
	}, 10*time.Second, 50*time.Millisecond)

	require.NoError(t, server.SetPolicy(context.Background(), &models.OpAMPAgentPolicy{LogLevel: "warn"}))

	require.Eventually(t, func() bool {
		policy := recorder.last()
		return policy != nil && policy.LogLevel == "warn"
	}, 10*time.Second, 50*time.Millisecond)
}

func TestAgentRejectsServerSignedByAnotherAnchor(t *testing.T) {
	serverPKI := newTestPKI(t)
	agentPKI := newTestPKI(t) // the agent trusts a different root

	server, baseURL := startTestServer(t, serverPKI.signer, &models.OpAMPAgentPolicy{LogLevel: "trace"})

	recorder := &policyRecorder{}
	startTestClient(t, wsURL(baseURL), agentPKI.anchor, "alice@example.com", recorder)

	// The server sees the agent, but the agent drops every message the
	// impostor signs, so no policy is ever applied.
	require.Eventually(t, func() bool {
		return len(server.Fleet().List("alice@example.com", false)) == 1
	}, 10*time.Second, 50*time.Millisecond)

	time.Sleep(time.Second)
	assert.Nil(t, recorder.last())
	assert.NotEqual(t, "APPLIED", server.Fleet().List("alice@example.com", false)[0].PolicyStatus)
}

func TestServerRefusesConnectionsWithoutOwner(t *testing.T) {
	pki := newTestPKI(t)
	server, err := NewServer(ServerSettings{Signer: pki.signer})
	require.NoError(t, err)
	handler, _, err := server.Attach(ServerSettings{})
	require.NoError(t, err)

	// No WithOwner on the request context: the auth layer didn't vouch for it.
	recorder := httptest.NewRecorder()
	handler(recorder, httptest.NewRequest(http.MethodPost, "/opamp", strings.NewReader("")))
	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
}

func TestNewServerRequiresSigner(t *testing.T) {
	_, err := NewServer(ServerSettings{})
	assert.Error(t, err)
}

func TestNewClientRequiresTrustAnchor(t *testing.T) {
	_, err := NewClient(ClientSettings{
		ServerURL:   "wss://thand.example.com/api/v1/opamp",
		TokenFunc:   func() (string, error) { return "", nil },
		ApplyPolicy: func(*models.OpAMPAgentPolicy) error { return nil },
	})
	assert.Error(t, err)
}
