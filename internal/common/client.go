package common

import (
	"crypto/sha256"
	"os"
	"strings"

	"github.com/denisbrodbeck/machineid"
	"github.com/google/uuid"
)

func getMachineDerivedDeviceID() uuid.UUID {
	// TODO(hugh): Check if the thand.io config exists and use that for an identifier.

	id, err := machineid.ID()
	if err != nil {
		// Fallback to a random ephemeral UUID if machine ID cannot be obtained.
		return uuid.New()
	}

	// Hash the machine ID and convert to UUID format.
	hash := sha256.Sum256([]byte(id))
	return uuid.UUID(hash[:16])
}

const clientIdentifierEnvVar = "THAND_AGENT_ID"

// GetClientIdentifier returns the identifier this system uses for its
// per-system Temporal workflow and task queue. THAND_AGENT_ID overrides it,
// so several agents can run on one machine: a UUID is used as-is and any
// other non-empty value is hashed to a UUID. Without the override it is the
// machine-derived device ID.
func GetClientIdentifier() uuid.UUID {
	if value := strings.TrimSpace(os.Getenv(clientIdentifierEnvVar)); value != "" {
		if parsed, err := uuid.Parse(value); err == nil {
			return parsed
		}

		hash := sha256.Sum256([]byte(value))
		return uuid.UUID(hash[:16])
	}

	return GetDeviceID()
}
