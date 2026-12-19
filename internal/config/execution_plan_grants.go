package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/thand-io/agent/internal/grants"
	"github.com/thand-io/agent/internal/models"
)

const (
	// grantAuthorizeWindow is how long after planning a device may still act
	// on an authorize. It covers the bounded wait for a fresh device route
	// (deviceAuthorizeMaxWait in the thand task package) plus dispatch.
	grantAuthorizeWindow = 10 * time.Minute
	// grantRevokeGrace is how long after the access would end a device may
	// still act on a revoke, so revocation can converge after an outage.
	grantRevokeGrace = 7 * 24 * time.Hour
)

// attachExecutionPlanGrants signs a grant for every device-targeted entry in
// the plan and records each device's enrolled public key.
//
// It runs inside the execution-planning activity, on the server, after
// approvals and forms have produced the final request. That makes the
// execution plan the single point where the server commits to what a device
// may do; nothing that happens to the request afterwards (in history, in
// transit or on a hijacked task queue) can change it without breaking the
// signature.
func attachExecutionPlanGrants(
	rt *grants.Runtime,
	workflowID string,
	plan *models.ExecutionPlan,
	lookupDevice func(deviceID string) (*models.Device, error),
) error {
	if plan == nil || rt == nil {
		return nil
	}
	now := rt.Clock().UTC()

	for i := range plan.Entries {
		entry := &plan.Entries[i]
		deviceID := strings.TrimSpace(entry.DeviceID)
		if deviceID == "" {
			continue
		}
		if entry.AuthorizeRequest == nil {
			return fmt.Errorf("execution plan entry %q has no authorize request", entry.EntryID)
		}

		device, err := lookupDevice(deviceID)
		if err != nil {
			return fmt.Errorf("looking up device %q for grant: %w", deviceID, err)
		}
		if publicKey := strings.TrimSpace(device.PublicKey); publicKey != "" {
			if _, err := grants.ParsePublicKey(publicKey); err != nil {
				return fmt.Errorf("device %q has an invalid public_key: %w", deviceID, err)
			}
			entry.DevicePublicKey = publicKey
		} else if rt.Required {
			return fmt.Errorf("device %q has no enrolled public_key and grants are required", deviceID)
		}

		if rt.Signer == nil {
			if rt.Required {
				return fmt.Errorf("grants are required but no grant signing key is configured")
			}
			logrus.WithFields(logrus.Fields{
				"device_id": deviceID,
				"entry_id":  entry.EntryID,
			}).Warn("No grant signing key configured: device work is dispatched without a signed grant")
			continue
		}

		digest, err := models.GrantRequestDigest(entry.ProviderName, entry.AuthorizeRequest)
		if err != nil {
			return fmt.Errorf("computing grant request digest: %w", err)
		}
		var duration time.Duration
		if entry.AuthorizeRequest.Duration != nil {
			duration = *entry.AuthorizeRequest.Duration
		}

		envelope, err := rt.Signer.IssueGrant(grants.Grant{
			ID:            entry.EntryID,
			WorkflowID:    workflowID,
			Provider:      entry.ProviderName,
			DeviceID:      deviceID,
			Identity:      models.GrantIdentityKey(entry.AuthorizeRequest),
			RequestDigest: digest,
			IssuedAt:      now,
			NotBefore:     now,
			AuthorizeBy:   now.Add(grantAuthorizeWindow),
			ExpiresAt:     now.Add(grantAuthorizeWindow + duration + grantRevokeGrace),
		})
		if err != nil {
			return fmt.Errorf("signing grant for device %q: %w", deviceID, err)
		}
		entry.AuthorizeRequest.Grant = envelope

		logrus.WithFields(logrus.Fields{
			"audit":       true,
			"event":       "grant.issued",
			"workflow_id": workflowID,
			"entry_id":    entry.EntryID,
			"device_id":   deviceID,
			"provider":    entry.ProviderName,
			"key_id":      envelope.KeyID,
		}).Info("Issued signed grant for device work")
	}
	return nil
}
