// Package opamp lets a Thand server manage its local agents over OpAMP, the
// OpenTelemetry Open Agent Management Protocol.
//
// It covers fleet lifecycle only: enrolment, health, version and a small typed
// agent policy pushed as remote config. Elevation requests, approvals and
// provider definitions stay on the Thand API and Temporal.
//
// Security model:
//   - The agent connects only to the endpoint in its local config. Nothing the
//     server or a session sends can change it.
//   - Every message from the server is signed (OpAMP Message Attestation). The
//     agent checks the signature against a trust anchor it holds locally, so a
//     compromised TLS CA or DNS entry is not enough to push config.
//   - The pushed policy is decoded strictly into OpAMPAgentPolicy. It is never
//     interpolated, so it cannot read the laptop's environment variables.
//   - The server binds each agent instance to the user whose session enrolled
//     it, and only that user (or a fleet admin) can see it.
package opamp

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/hashicorp/go-version"
	"github.com/sirupsen/logrus"
	"github.com/thand-io/agent/internal/models"
)

const (
	// PolicyConfigName is the file name of the policy inside the OpAMP
	// AgentConfigMap.
	PolicyConfigName = "thand-agent-policy.json"

	// PolicyContentType is the content type of the policy body.
	PolicyContentType = "application/json"

	// maxPolicySize bounds the policy body. A real policy is a few hundred
	// bytes.
	maxPolicySize = 16 * 1024
)

// ErrPolicyExpression is returned for a policy value that looks like an
// interpolation expression. The agent never interpolates the policy, so such
// a value is either a mistake or an attempt to read local state.
var ErrPolicyExpression = errors.New("policy values must be literals, not ${...} expressions")

// EncodePolicy returns the canonical JSON body of a policy and its hash. A
// nil policy encodes as an empty object.
func EncodePolicy(policy *models.OpAMPAgentPolicy) ([]byte, []byte, error) {
	if policy == nil {
		policy = &models.OpAMPAgentPolicy{}
	}
	if err := ValidatePolicy(policy); err != nil {
		return nil, nil, err
	}
	body, err := json.Marshal(policy)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to encode agent policy: %w", err)
	}
	hash := sha256.Sum256(body)
	return body, hash[:], nil
}

// DecodePolicy parses a policy body received from the server. Unknown fields,
// trailing data and oversized bodies are rejected.
func DecodePolicy(body []byte) (*models.OpAMPAgentPolicy, error) {
	if len(body) > maxPolicySize {
		return nil, fmt.Errorf("policy is %d bytes, the limit is %d", len(body), maxPolicySize)
	}

	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()

	var policy models.OpAMPAgentPolicy
	if err := decoder.Decode(&policy); err != nil {
		return nil, fmt.Errorf("invalid policy: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("invalid policy: trailing data after the JSON object")
	}

	if err := ValidatePolicy(&policy); err != nil {
		return nil, err
	}
	return &policy, nil
}

// ValidatePolicy checks every field of a policy.
func ValidatePolicy(policy *models.OpAMPAgentPolicy) error {
	for name, value := range map[string]string{
		"log_level":       policy.LogLevel,
		"minimum_version": policy.MinimumVersion,
	} {
		if strings.Contains(value, "${") {
			return fmt.Errorf("%s: %w", name, ErrPolicyExpression)
		}
	}

	if len(policy.LogLevel) > 0 {
		if _, err := logrus.ParseLevel(policy.LogLevel); err != nil {
			return fmt.Errorf("log_level: %w", err)
		}
	}

	if len(policy.MinimumVersion) > 0 {
		if _, err := version.NewVersion(policy.MinimumVersion); err != nil {
			return fmt.Errorf("minimum_version: %w", err)
		}
	}

	return nil
}

// MeetsMinimumVersion reports whether current satisfies the policy's minimum
// version. An empty minimum, or a current version that doesn't parse (a dev
// build), passes.
func MeetsMinimumVersion(policy *models.OpAMPAgentPolicy, current string) bool {
	if policy == nil || len(policy.MinimumVersion) == 0 {
		return true
	}
	minimum, err := version.NewVersion(policy.MinimumVersion)
	if err != nil {
		return true
	}
	have, err := version.NewVersion(current)
	if err != nil {
		return true
	}
	return !have.LessThan(minimum)
}
