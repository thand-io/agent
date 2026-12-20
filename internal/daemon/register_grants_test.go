package daemon

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ginsessions "github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/config"
	"github.com/thand-io/agent/internal/grants"
	"github.com/thand-io/agent/internal/models"
	sdkConstants "github.com/thand-io/agent/sdk/constants"
)

const (
	enrollTestProvider   = "test-auth"
	enrollAgentProvider  = "local-elevation"
	enrollAuthorisedUser = "alice@example.com"
)

var enrollTestSystemID = uuid.MustParse("11111111-2222-3333-4444-555555555555")

// newEnrollTestServer is a server whose only role that runs on an agent is
// scoped to enrollAuthorisedUser.
func newEnrollTestServer(t *testing.T) (*Server, *grants.MemoryAgentKeyStore) {
	t.Helper()
	server := newTestCookieServer(t, sdkConstants.ModeServer, enrollTestProvider)

	agentProvider := models.NewBaseProvider(
		enrollAgentProvider,
		models.ProviderConfig{Name: enrollAgentProvider, Provider: "local", Config: &models.BasicConfig{}, Enabled: true},
		models.NewProviderCapabilities().WithProvisioningConfiguration(models.ProvisioningConfiguration{
			Enabled: true,
			Runtime: sdkConstants.ModeAgent,
		}),
	)
	server.Config.AddProvider(enrollAgentProvider, agentProvider)
	server.Config.Roles.Definitions = map[string]models.Role{
		"local-sudo": {
			Name:      "Local Sudo",
			Enabled:   true,
			Providers: []string{enrollAgentProvider},
			Scopes:    models.RoleScopes{Allow: models.ScopeIdentities{Users: []string{enrollAuthorisedUser}}},
		},
	}

	store := grants.NewMemoryAgentKeyStore()
	rt, err := grants.BuildServerRuntime(grants.Config{}, server.Config.GetSecret(), store)
	require.NoError(t, err)
	previous := grants.CurrentRuntime()
	grants.SetRuntime(rt)
	t.Cleanup(func() { grants.SetRuntime(previous) })
	return server, store
}

func registerAs(t *testing.T, server *Server, email string, agentKey string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(config.RegistrationRequest{
		Environment:    &models.EnvironmentConfig{},
		Identifier:     enrollTestSystemID,
		GrantPublicKey: agentKey,
	})
	require.NoError(t, err)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(ginsessions.SessionsMany(
		[]string{ThandCookieName, ThandLegacyCookieName},
		server.getSessionStore(server.Config.GetSecret()),
	))
	if email != "" {
		router.Use(func(c *gin.Context) {
			c.Set(SessionContextKey, map[string]*models.Session{
				enrollTestProvider: {
					User:   &models.User{ID: email, Email: email, Name: email},
					Expiry: time.Now().Add(time.Hour),
				},
			})
			c.Next()
		})
	}
	router.Use(server.RequireSessionMiddleware())
	router.POST("/register", server.postRegister)

	req := httptest.NewRequest(http.MethodPost, "/register", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func newEnrollKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	encoded, err := grants.EncodePublicKey(pub)
	require.NoError(t, err)
	return encoded
}

func decodeRegistration(t *testing.T, w *httptest.ResponseRecorder) config.RegistrationResponse {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp config.RegistrationResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return resp
}

func TestRegisterWithoutSessionDoesNotEnrollAKey(t *testing.T) {
	server, store := newEnrollTestServer(t)
	w := registerAs(t, server, "", newEnrollKey(t))
	assert.Equal(t, http.StatusUnauthorized, w.Code)

	record, err := store.Get(context.Background(), enrollTestSystemID.String())
	require.NoError(t, err)
	assert.Nil(t, record)
}

func TestRegisterRefusesKeyFromUnauthorisedUser(t *testing.T) {
	server, store := newEnrollTestServer(t)
	resp := decodeRegistration(t, registerAs(t, server, "bob@example.com", newEnrollKey(t)))

	assert.True(t, resp.Success, "registration itself still succeeds")
	assert.Empty(t, resp.GrantServerKey)
	assert.Contains(t, resp.GrantEnrollmentError, "not authorised")

	record, err := store.Get(context.Background(), enrollTestSystemID.String())
	require.NoError(t, err)
	assert.Nil(t, record)
}

func TestRegisterEnrollsKeyFromAuthorisedUser(t *testing.T) {
	server, store := newEnrollTestServer(t)
	key := newEnrollKey(t)
	resp := decodeRegistration(t, registerAs(t, server, enrollAuthorisedUser, key))

	assert.Empty(t, resp.GrantEnrollmentError)
	expected, err := grants.CurrentRuntime().ServerPublicKey()
	require.NoError(t, err)
	assert.Equal(t, expected, resp.GrantServerKey)

	record, err := store.Get(context.Background(), enrollTestSystemID.String())
	require.NoError(t, err)
	require.NotNil(t, record)
	assert.Equal(t, key, record.PublicKey)
	assert.Equal(t, enrollAuthorisedUser, record.EnrolledBy)
}

func TestRegisterRefusesKeyReplacementByAnotherUser(t *testing.T) {
	server, store := newEnrollTestServer(t)
	key := newEnrollKey(t)
	decodeRegistration(t, registerAs(t, server, enrollAuthorisedUser, key))

	// Carol is authorised to enroll agents too, but this agent is Alice's.
	server.Config.Roles.Definitions["local-sudo"] = models.Role{
		Name:      "Local Sudo",
		Enabled:   true,
		Providers: []string{enrollAgentProvider},
		Scopes:    models.RoleScopes{Allow: models.ScopeIdentities{Users: []string{enrollAuthorisedUser, "carol@example.com"}}},
	}
	resp := decodeRegistration(t, registerAs(t, server, "carol@example.com", newEnrollKey(t)))
	assert.Empty(t, resp.GrantServerKey)
	assert.Contains(t, resp.GrantEnrollmentError, "enrolled by another user")

	record, err := store.Get(context.Background(), enrollTestSystemID.String())
	require.NoError(t, err)
	assert.Equal(t, key, record.PublicKey)
	assert.Equal(t, enrollAuthorisedUser, record.EnrolledBy)
}
