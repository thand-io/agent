package daemon

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/open-telemetry/opamp-go/signing"
	"github.com/sirupsen/logrus"
	"github.com/thand-io/agent/internal/opamp"
)

// setupOpAMP builds the OpAMP fleet endpoint in server mode when it is
// enabled. It must run before setupRoutes.
func (s *Server) setupOpAMP() error {
	cfg := s.Config.OpAMP
	if !s.Config.IsServer() || !cfg.Enabled {
		return nil
	}

	if len(cfg.SigningKeyFile) == 0 || len(cfg.SigningChainFile) == 0 {
		return fmt.Errorf("opamp is enabled but opamp.signing_key_file and opamp.signing_chain_file are not set: agents only accept signed messages")
	}

	signer, err := signing.LocalSignerFromFiles(cfg.SigningKeyFile, cfg.SigningChainFile)
	if err != nil {
		return fmt.Errorf("failed to load the opamp signing key: %w", err)
	}

	settings := opamp.ServerSettings{Signer: signer, Policy: cfg.Policy}
	fleetServer, err := opamp.NewServer(settings)
	if err != nil {
		return err
	}

	handler, connContext, err := fleetServer.Attach(settings)
	if err != nil {
		return err
	}

	s.opamp = fleetServer
	s.opampHandler = handler
	s.opampConnContext = connContext

	logrus.WithField("path", s.Config.GetApiBasePath()+"/opamp").Infoln("OpAMP fleet endpoint enabled")
	return nil
}

func (s *Server) stopOpAMP() {
	if s.opamp == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.opamp.Stop(ctx); err != nil {
		logrus.WithError(err).Warnln("Failed to stop the OpAMP endpoint")
	}
}

// handleOpAMP serves the OpAMP endpoint (WebSocket upgrade or HTTP poll).
// RequireSessionMiddleware has already refused requests without a session;
// this ties the connection to the session's user.
//
//	@Summary		OpAMP agent management
//	@Description	OpAMP endpoint for local agents (WebSocket or HTTP transport)
//	@Tags			fleet
//	@Router			/opamp [get]
//	@Security		BearerAuth
func (s *Server) handleOpAMP(c *gin.Context) {
	owner, ok := s.sessionEmail(c)
	if !ok {
		s.getErrorPage(c, http.StatusUnauthorized, "A session with an email address is required")
		return
	}

	s.opampHandler(c.Writer, c.Request.WithContext(opamp.WithOwner(c.Request.Context(), owner)))
}

// getFleetAgents lists agents enrolled over OpAMP. Users see their own
// agents; users listed in opamp.admins see the whole fleet.
//
//	@Summary		List fleet agents
//	@Description	List local agents connected over OpAMP
//	@Tags			fleet
//	@Produce		json
//	@Success		200	{object}	map[string]any	"Agents"
//	@Router			/fleet/agents [get]
//	@Security		BearerAuth
func (s *Server) getFleetAgents(c *gin.Context) {
	owner, ok := s.sessionEmail(c)
	if !ok {
		s.getErrorPage(c, http.StatusUnauthorized, "A session with an email address is required")
		return
	}

	all := slices.ContainsFunc(s.Config.OpAMP.Admins, func(admin string) bool {
		return strings.EqualFold(strings.TrimSpace(admin), owner)
	})

	c.JSON(http.StatusOK, gin.H{
		"scope":  map[bool]string{true: "fleet", false: "own"}[all],
		"agents": s.opamp.Fleet().List(owner, all),
	})
}

func (s *Server) sessionEmail(c *gin.Context) (string, bool) {
	_, session, err := s.getSession(c)
	if err != nil || session == nil || session.User == nil {
		return "", false
	}
	email := strings.ToLower(strings.TrimSpace(session.User.Email))
	return email, len(email) > 0
}
