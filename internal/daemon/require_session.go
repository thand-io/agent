package daemon

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// publicServerRoutes lists the routes that a server-mode instance serves
// without a session. Each entry is "METHOD /route/pattern", matched against
// the route pattern gin resolved for the request (c.FullPath()), so a path
// parameter can never be used to reach a different route.
//
// Every other route registered after RequireSessionMiddleware requires a valid
// session. Keep this list short: a route belongs here only if a user must be
// able to reach it before logging in. TestServerRoutesDenyByDefault fails when
// a route is added without being protected or listed here.
//
// Routes registered before AuthMiddleware in setupRoutes (favicon, styles,
// swagger, .well-known, health, ready and metrics) are not covered by the
// middleware and are listed in the test's allowlist instead.
func (s *Server) publicServerRoutes() map[string]bool {
	api := s.Config.GetApiBasePath()

	return map[string]bool{
		// Landing page and login/logout pages
		"GET /":       true,
		"GET /auth":   true,
		"GET /logout": true,

		// Shows the caller's own sessions; the login flow redirects here
		"GET /user": true,

		// The caller's own sessions. Every page header calls GET to show the
		// login state, and logout must work with an expired session.
		"GET " + api + "/sessions":             true,
		"DELETE " + api + "/sessions":          true,
		"DELETE " + api + "/session/:provider": true,

		// Login flow with an identity provider
		"GET " + api + "/auth/request/:provider":   true,
		"GET " + api + "/auth/callback/:provider":  true,
		"POST " + api + "/auth/callback/:provider": true,
		"GET " + api + "/auth/logout/:provider":    true,
		"GET " + api + "/auth/logout":              true,

		// Static connectivity check sent by clients before registering
		"POST " + api + "/preflight": true,
	}
}

// RequireSessionMiddleware rejects requests that carry no valid session, in
// server mode, unless the route is listed in publicServerRoutes. It must run
// after AuthMiddleware, which only populates the session context and never
// rejects a request itself.
//
// A browser asking for a page is sent to the login page. Any other request
// gets a 401.
func (s *Server) RequireSessionMiddleware() gin.HandlerFunc {
	publicRoutes := s.publicServerRoutes()

	return func(c *gin.Context) {
		if !s.Config.IsServer() {
			c.Next()
			return
		}

		route := c.FullPath()

		// No route matched: let gin answer 404.
		if len(route) == 0 {
			c.Next()
			return
		}

		if publicRoutes[c.Request.Method+" "+route] {
			c.Next()
			return
		}

		if _, _, err := s.getSession(c); err != nil {
			if c.Request.Method == http.MethodGet && s.canAcceptHtml(c) {
				c.Redirect(http.StatusTemporaryRedirect, "/auth")
				c.Abort()
				return
			}

			s.getErrorPage(c, http.StatusUnauthorized, "Unauthorized: a valid session is required", err)
			c.Abort()
			return
		}

		c.Next()
	}
}
