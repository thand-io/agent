package config

import (
	"strings"

	"github.com/thand-io/agent/internal/models"
	sdkConstants "github.com/thand-io/agent/sdk/constants"
)

// CanEnrollAgent reports whether identity may register an agent's grant key.
//
// It reuses the role configuration rather than adding a separate list: a
// user may enroll an agent when at least one enabled role applies to them
// (by the role's scopes) and that role assigns access through a provider
// whose provisioning runs on agents. Put simply, only people who could
// request access that an agent carries out may enroll an agent. Everyone
// else is refused, including when no role or provider qualifies.
func (c *Config) CanEnrollAgent(identity *models.Identity) bool {
	if c == nil || identity == nil {
		return false
	}
	for _, role := range c.Roles.Definitions {
		if !role.Enabled {
			continue
		}
		if !c.roleUsesAgentProvisioning(&role) {
			continue
		}
		if c.isRoleApplicableToIdentity(&role, identity) {
			return true
		}
	}
	return false
}

func (c *Config) roleUsesAgentProvisioning(role *models.Role) bool {
	for _, name := range role.Providers {
		provider, err := c.GetProviderByName(strings.TrimSpace(name))
		if err != nil || provider == nil {
			continue
		}
		capabilities := provider.GetCapabilities()
		if capabilities == nil || capabilities.Provisioning == nil {
			continue
		}
		if capabilities.Provisioning.Runtime == sdkConstants.ModeAgent {
			return true
		}
	}
	return false
}
