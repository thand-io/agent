package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ginsessions "github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/models"
	sdkConstants "github.com/thand-io/agent/sdk/constants"
)

const endpointAuthTestProvider = "test-provider"

// performEndpointAuthRequest routes a single request through the handler. When
// authenticated is true a valid session is placed in the request context, the
// same way AuthMiddleware does for a request that carries one.
func performEndpointAuthRequest(
	t *testing.T,
	server *Server,
	method string,
	routePath string,
	requestPath string,
	body []byte,
	authenticated bool,
	handler gin.HandlerFunc,
) *httptest.ResponseRecorder {
	t.Helper()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(ginsessions.SessionsMany(
		[]string{ThandCookieName, ThandLegacyCookieName},
		server.getSessionStore(server.Config.GetSecret()),
	))

	if authenticated {
		router.Use(func(c *gin.Context) {
			c.Set(SessionContextKey, map[string]*models.Session{
				endpointAuthTestProvider: {
					User: &models.User{
						ID:    "user-123",
						Email: "user@example.com",
						Name:  "Test User",
					},
					Expiry: time.Now().Add(time.Hour),
				},
			})
			c.Next()
		})
	}

	router.Handle(method, routePath, handler)

	req := httptest.NewRequest(method, requestPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestProviderEndpointsRequireSession(t *testing.T) {
	server := newTestCookieServer(t, sdkConstants.ModeServer, endpointAuthTestProvider)

	endpoints := []struct {
		name    string
		route   string
		path    string
		handler gin.HandlerFunc
	}{
		{"provider", "/provider/:provider", "/provider/" + endpointAuthTestProvider, server.getProviderByName},
		{"permissions", "/provider/:provider/permissions", "/provider/" + endpointAuthTestProvider + "/permissions", server.getProviderPermissions},
		{"roles", "/provider/:provider/roles", "/provider/" + endpointAuthTestProvider + "/roles", server.getProviderRoles},
		{"identities", "/provider/:provider/identities", "/provider/" + endpointAuthTestProvider + "/identities", server.getProviderIdentities},
		{"resources", "/provider/:provider/resources", "/provider/" + endpointAuthTestProvider + "/resources", server.getProviderResources},
		{"tenants", "/provider/:provider/tenants", "/provider/" + endpointAuthTestProvider + "/tenants", server.getProviderTenants},
	}

	for _, endpoint := range endpoints {
		t.Run(endpoint.name+"/unauthenticated", func(t *testing.T) {
			w := performEndpointAuthRequest(t, server, http.MethodGet, endpoint.route, endpoint.path, nil, false, endpoint.handler)
			assert.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
		})

		t.Run(endpoint.name+"/authenticated", func(t *testing.T) {
			w := performEndpointAuthRequest(t, server, http.MethodGet, endpoint.route, endpoint.path, nil, true, endpoint.handler)
			// The test provider does not implement every capability, so some
			// handlers answer 501 once past the session check. Any answer
			// other than 401 shows the session was accepted.
			assert.NotEqual(t, http.StatusUnauthorized, w.Code, w.Body.String())
		})
	}

	t.Run("provider/authenticated returns provider", func(t *testing.T) {
		w := performEndpointAuthRequest(t, server, http.MethodGet, "/provider/:provider", "/provider/"+endpointAuthTestProvider, nil, true, server.getProviderByName)
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})
}

func TestRegisterRequiresSessionAndOmitsServices(t *testing.T) {
	server := newTestCookieServer(t, sdkConstants.ModeServer, endpointAuthTestProvider)
	server.Config.Services.Temporal = &models.TemporalConfig{
		Host:      "temporal.example.com",
		Namespace: "test",
		TemporalAuthAPIKey: models.TemporalAuthAPIKey{
			ApiKey: "test-temporal-api-key",
		},
	}

	body, err := json.Marshal(map[string]any{
		"environment": map[string]any{},
	})
	require.NoError(t, err)

	t.Run("unauthenticated", func(t *testing.T) {
		w := performEndpointAuthRequest(t, server, http.MethodPost, "/register", "/register", body, false, server.postRegister)
		assert.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
		assert.NotContains(t, w.Body.String(), "test-temporal-api-key")
	})

	t.Run("authenticated", func(t *testing.T) {
		w := performEndpointAuthRequest(t, server, http.MethodPost, "/register", "/register", body, true, server.postRegister)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		var response map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		assert.Equal(t, true, response["success"])
		assert.NotContains(t, response, "services")
		assert.NotContains(t, w.Body.String(), "test-temporal-api-key")
	})
}
