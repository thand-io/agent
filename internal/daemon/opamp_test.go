package daemon

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ginsessions "github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/open-telemetry/opamp-go/signing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/models"
	"github.com/thand-io/agent/internal/opamp"
	sdkConstants "github.com/thand-io/agent/sdk/constants"
)

// enableTestOpAMP writes a throwaway signing key and chain, turns OpAMP on
// and runs setupOpAMP, as Start does. It returns the agent's trust anchor.
func enableTestOpAMP(t *testing.T, server *Server, policy *models.OpAMPAgentPolicy) signing.PayloadTrustProvider {
	t.Helper()

	ca, caKey, err := signing.GenerateCA(signing.AlgorithmECDSAP256SHA256, signing.CertOptions{CommonName: "test fleet root"})
	require.NoError(t, err)
	leaf, leafKey, err := signing.GenerateLeaf(signing.AlgorithmECDSAP256SHA256, ca, caKey, signing.CertOptions{
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	})
	require.NoError(t, err)

	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	require.NoError(t, err)

	dir := t.TempDir()
	keyFile := filepath.Join(dir, "signing.key")
	chainFile := filepath.Join(dir, "signing-chain.pem")
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))
	require.NoError(t, os.WriteFile(chainFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw}), 0o600))

	server.Config.OpAMP = models.OpAMPConfig{
		Enabled:          true,
		SigningKeyFile:   keyFile,
		SigningChainFile: chainFile,
		Policy:           policy,
		Admins:           []string{"Admin@Example.com"},
	}
	require.NoError(t, server.setupOpAMP())
	t.Cleanup(server.stopOpAMP)

	roots := x509.NewCertPool()
	roots.AddCert(ca)
	verifier, err := signing.NewLocalVerifier(roots)
	require.NoError(t, err)
	return signing.FixedAnchor(verifier)
}

func TestOpAMPRequiresSigningKey(t *testing.T) {
	server := newTestCookieServer(t, sdkConstants.ModeServer)
	server.Config.OpAMP = models.OpAMPConfig{Enabled: true}
	assert.ErrorContains(t, server.setupOpAMP(), "signing_key_file")
}

func TestOpAMPDisabledOutsideServerMode(t *testing.T) {
	server := newTestCookieServer(t, sdkConstants.ModeAgent)
	server.Config.OpAMP = models.OpAMPConfig{Enabled: true}
	require.NoError(t, server.setupOpAMP())
	assert.Nil(t, server.opamp)
}

// TestOpAMPThroughGinRouter runs a real OpAMP client against the server's
// gin router, with RequireSessionMiddleware in front, to check that the
// WebSocket upgrade works through gin and that the fleet is scoped by the
// session's user.
func TestOpAMPThroughGinRouter(t *testing.T) {
	server := newTestCookieServer(t, sdkConstants.ModeServer)
	anchor := enableTestOpAMP(t, server, &models.OpAMPAgentPolicy{LogLevel: "warn"})

	// Stand-in for AuthMiddleware: "Bearer <email>" becomes a session.
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(ginsessions.SessionsMany(
		[]string{ThandCookieName, ThandLegacyCookieName},
		server.getSessionStore(server.Config.GetSecret()),
	))
	router.Use(func(c *gin.Context) {
		if email := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "); len(email) > 0 {
			c.Set(SessionContextKey, map[string]*models.Session{
				"test": {User: &models.User{Email: email}, Expiry: time.Now().Add(time.Hour)},
			})
		}
		c.Next()
	})
	router.Use(server.RequireSessionMiddleware())
	api := server.Config.GetApiBasePath()
	router.GET(api+"/opamp", server.handleOpAMP)
	router.POST(api+"/opamp", server.handleOpAMP)
	router.GET(api+"/fleet/agents", server.getFleetAgents)

	httpServer := httptest.NewUnstartedServer(router)
	httpServer.Config.ConnContext = server.opampConnContext
	httpServer.Start()
	t.Cleanup(httpServer.Close)

	applied := make(chan *models.OpAMPAgentPolicy, 4)
	client, err := opamp.NewClient(opamp.ClientSettings{
		ServerURL:              "ws" + strings.TrimPrefix(httpServer.URL, "http") + api + "/opamp",
		AllowInsecureLocalhost: true,
		TrustProvider:          anchor,
		TokenFunc:              func() (string, error) { return "alice@example.com", nil },
		InstanceUID:            uuid.Must(uuid.NewV7()),
		Version:                "1.0.0",
		Identifying:            map[string]string{"service.name": "thand-agent"},
		ApplyPolicy: func(policy *models.OpAMPAgentPolicy) error {
			applied <- policy
			return nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, client.Start(context.Background()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = client.Stop(ctx)
	})

	select {
	case policy := <-applied:
		assert.Equal(t, "warn", policy.LogLevel)
	case <-time.After(10 * time.Second):
		t.Fatal("the agent never applied the policy")
	}

	listAgents := func(email string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodGet, httpServer.URL+api+"/fleet/agents", nil)
		if len(email) > 0 {
			req.Header.Set("Authorization", "Bearer "+email)
		}
		req.Header.Set("Accept", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body
	}

	code, _ := listAgents("")
	assert.Equal(t, http.StatusUnauthorized, code)

	require.Eventually(t, func() bool {
		_, body := listAgents("alice@example.com")
		agents, _ := body["agents"].([]any)
		return len(agents) == 1 && agents[0].(map[string]any)["policy_status"] == "APPLIED"
	}, 10*time.Second, 50*time.Millisecond)

	_, body := listAgents("bob@example.com")
	assert.Equal(t, "own", body["scope"])
	assert.Empty(t, body["agents"])

	_, body = listAgents("admin@example.com")
	assert.Equal(t, "fleet", body["scope"])
	assert.Len(t, body["agents"], 1)

	// Without a session the OpAMP endpoint itself refuses the upgrade.
	resp, err := http.Get(httpServer.URL + api + "/opamp")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}
