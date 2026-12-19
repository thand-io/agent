package daemon

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/thand-io/agent/internal/config"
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

	if !s.requireSession(c) {
		return
	}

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
	c.JSON(http.StatusOK, config.RegistrationResponse{
		Success: true,
	})

}
