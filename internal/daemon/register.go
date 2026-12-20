package daemon

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
	"github.com/thand-io/agent/internal/config"
	"github.com/thand-io/agent/internal/grants"
)

// postRegister handles agent registration
//
//	@Summary		Register agent
//	@Description	Register a new agent with the server
//	@Tags			registration
//	@Accept			json
//	@Produce		json
//	@Param			registration	body		config.RegistrationRequest	true	"Registration request"
//	@Success		200				{object}	config.RegistrationResponse	"Registration successful"
//	@Failure		400				{object}	map[string]any		"Bad request"
//	@Failure		401				{object}	map[string]any		"Unauthorized"
//	@Router			/register [post]
//	@Security		BearerAuth
func (s *Server) postRegister(c *gin.Context) {

	var registrationRequest config.RegistrationRequest
	if err := c.ShouldBindJSON(&registrationRequest); err != nil {
		s.getErrorPage(c, http.StatusBadRequest, "Invalid request payload", err)
		return
	}

	if registrationRequest.Environment == nil {
		s.getErrorPage(c, http.StatusBadRequest, "Environment configuration is required")
		return
	}

	// Services are deliberately not returned. They hold service credentials
	// (Temporal, encryption, vault, LLM) that clients cannot use: Temporal
	// services can only be set up in server mode.
	response := config.RegistrationResponse{
		Success: true,
	}

	// A refused key does not fail registration: the agent still registers,
	// it just gets no server key to pin and so no signed grants, and the
	// response says why.
	if len(strings.TrimSpace(registrationRequest.GrantPublicKey)) > 0 {
		serverKey, status, err := s.enrollAgentGrantKey(c, &registrationRequest)
		if err != nil {
			response.GrantEnrollmentError = fmt.Sprintf("%s (%d): %v", http.StatusText(status), status, err)
		} else {
			response.GrantServerKey = serverKey
		}
	}

	c.JSON(http.StatusOK, response)

}

// enrollAgentGrantKey records the agent's grant attestation key.
//
// This is the only place a server accepts an agent key. It runs behind the
// session middleware, so the request already carries an authenticated
// session; here the session user must also be authorised to enroll agents
// (Config.CanEnrollAgent). The key is bound to the agent's system identifier
// and to that user. Every enrollment and refusal is audited.
func (s *Server) enrollAgentGrantKey(c *gin.Context, req *config.RegistrationRequest) (string, int, error) {
	log := logrus.WithFields(logrus.Fields{
		"audit":     true,
		"system_id": req.Identifier.String(),
	})
	refuse := func(status int, reason string, err error) (string, int, error) {
		log.WithField("event", "grant.agent_key_refused").WithField("reason", reason).Warn("Refused agent grant key enrollment")
		if err == nil {
			err = errors.New(reason)
		}
		return "", status, err
	}

	_, session, err := s.getSession(c)
	if err != nil || session == nil || session.User == nil {
		return refuse(http.StatusUnauthorized, "no authenticated session", err)
	}
	user := strings.TrimSpace(session.User.GetMappableIdentifier())
	log = log.WithField("user", user)
	if user == "" {
		return refuse(http.StatusUnauthorized, "the session has no user identifier", nil)
	}
	if !s.Config.CanEnrollAgent(session.AsIdentity()) {
		return refuse(http.StatusForbidden, "user is not authorised to enroll agents: no role that runs on an agent applies to them", nil)
	}

	rt := grants.CurrentRuntime()
	serverKey, err := rt.ServerPublicKey()
	if err != nil || rt.AgentKeys == nil {
		return refuse(http.StatusServiceUnavailable, "signed grants are not configured on this server", err)
	}

	result, err := grants.EnrollAgentKey(c.Request.Context(), rt.AgentKeys, req.Identifier.String(), req.GrantPublicKey, user, time.Now())
	switch {
	case errors.Is(err, grants.ErrAgentKeyOwnedByAnotherUser):
		return refuse(http.StatusForbidden, "this agent's key was enrolled by another user; an administrator must remove it first", err)
	case errors.Is(err, grants.ErrAgentKeyStore), errors.Is(err, grants.ErrNoAgentKeyStore):
		return refuse(http.StatusServiceUnavailable, "agent keys cannot be stored right now", err)
	case err != nil:
		return refuse(http.StatusBadRequest, "invalid agent key", err)
	}

	log.WithFields(logrus.Fields{
		"event":  "grant.agent_key_enrolled",
		"result": result,
	}).Info("Enrolled agent grant key")
	return serverKey, http.StatusOK, nil
}
