package models

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// grantRequestShape is everything in an authorize request that changes what a
// device would do. The server hashes it into the grant before routing the work; the
// device hashes the request it received and refuses it if the two differ.
type grantRequestShape struct {
	Provider string         `json:"provider"`
	Identity string         `json:"identity"`
	Tenant   string         `json:"tenant,omitempty"`
	RoleID   string         `json:"role_id,omitempty"`
	RoleName string         `json:"role_name,omitempty"`
	RoleBase string         `json:"role_base_name,omitempty"`
	RoleUUID string         `json:"role_uuid,omitempty"`
	Duration int64          `json:"duration_ns,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// GrantRequestDigest returns the request digest a grant for this request must
// carry. It survives a JSON round trip through Temporal history: maps are
// encoded with sorted keys and slices and numbers encode the same either way.
func GrantRequestDigest(provider string, req *AuthorizeRoleRequest) (string, error) {
	if req == nil {
		return "", fmt.Errorf("authorize request is required")
	}
	shape := grantRequestShape{
		Provider: strings.TrimSpace(provider),
		Identity: GrantIdentityKey(req),
		Metadata: req.Metadata,
	}
	if req.Tenant != nil {
		shape.Tenant = req.Tenant.ID
	}
	if req.Role != nil {
		shape.RoleID = req.Role.Identifier
		shape.RoleName = req.Role.GetName()
		shape.RoleBase = req.Role.Role.Name
		if req.Role.Composite {
			shape.RoleUUID = req.Role.GetUniqueIdentifier().String()
		}
	}
	if req.Duration != nil {
		shape.Duration = int64(*req.Duration)
	}
	return digestJSON(shape)
}

// GrantIdentityKey is the identity string a grant names for a request.
func GrantIdentityKey(req *AuthorizeRoleRequest) string {
	if req == nil || req.Identity == nil {
		return ""
	}
	if id := strings.TrimSpace(req.Identity.ID); id != "" {
		return id
	}
	if req.Identity.User != nil {
		if email := strings.TrimSpace(req.Identity.User.Email); email != "" {
			return email
		}
		return strings.TrimSpace(req.Identity.User.Username)
	}
	return ""
}

type grantResultShape struct {
	Action       string   `json:"action"`
	UserID       string   `json:"user_id,omitempty"`
	Roles        []string `json:"roles,omitempty"`
	GrantID      string   `json:"grant_id,omitempty"`
	DeviceID     string   `json:"device_id,omitempty"`
	Username     string   `json:"username,omitempty"`
	BrokerHandle string   `json:"broker_handle,omitempty"`
	SudoersPath  string   `json:"sudoers_path,omitempty"`
	Mode         string   `json:"mode,omitempty"`
	ExitCode     int      `json:"exit_code,omitempty"`
}

// GrantAuthorizeResultDigest is the result digest a device attests to for an
// authorize response. It covers the fields the server later relies on to
// revoke (username, broker handle, sudoers path).
func GrantAuthorizeResultDigest(resp *AuthorizeRoleResponse) (string, error) {
	if resp == nil {
		return "", fmt.Errorf("authorize response is required")
	}
	shape := grantResultShape{
		Action: "authorize",
		UserID: resp.UserId,
		Roles:  resp.Roles,
	}
	if len(resp.Metadata) > 0 {
		meta, err := DecodeLocalSudoAuthorizationMetadata(resp.Metadata)
		if err != nil {
			return "", err
		}
		shape.GrantID = meta.GrantID
		shape.DeviceID = meta.DeviceID
		shape.Username = meta.Username
		shape.BrokerHandle = meta.BrokerHandle
		shape.SudoersPath = meta.SudoersPath
		shape.Mode = meta.Mode
		shape.ExitCode = meta.ExitCode
	}
	return digestJSON(shape)
}

// GrantRevokeResultDigest is the result digest a device attests to for a
// revocation of grantID.
func GrantRevokeResultDigest(grantID string) (string, error) {
	return digestJSON(grantResultShape{Action: "revoke", GrantID: grantID})
}

func digestJSON(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encoding digest input: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}
