package opamp

import (
	"bytes"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/open-telemetry/opamp-go/protobufs"
)

// ErrInstanceOwnedByAnotherUser is returned when a session tries to report for
// an agent instance that another user enrolled.
var ErrInstanceOwnedByAnotherUser = errors.New("agent instance is enrolled by another user")

// Transports an agent can use.
const (
	TransportWebSocket = "websocket"
	TransportHTTP      = "http"
)

// staleAfter is how long an HTTP agent can go without polling before it is
// shown as disconnected.
const staleAfter = 2 * time.Minute

// AgentRecord is the server's view of one agent instance.
type AgentRecord struct {
	InstanceUID string            `json:"instance_uid"`
	Owner       string            `json:"owner"`
	Connected   bool              `json:"connected"`
	FirstSeen   time.Time         `json:"first_seen"`
	LastSeen    time.Time         `json:"last_seen"`
	RemoteAddr  string            `json:"remote_addr,omitempty"`
	Transport   string            `json:"transport"`
	Identifying map[string]string `json:"identifying,omitempty"`
	Attributes  map[string]string `json:"attributes,omitempty"`

	Healthy      bool              `json:"healthy"`
	HealthStatus string            `json:"health_status,omitempty"`
	HealthError  string            `json:"health_error,omitempty"`
	Components   map[string]string `json:"components,omitempty"`

	// PolicyHash is the hash of the policy the agent last reported, and
	// PolicyStatus whether it applied.
	PolicyHash   string `json:"policy_hash,omitempty"`
	PolicyStatus string `json:"policy_status,omitempty"`
	PolicyError  string `json:"policy_error,omitempty"`

	// Attested is true when the agent requires signed server messages.
	Attested bool `json:"attested"`

	capabilities uint64
	policyHash   []byte
}

// Fleet is an in-memory registry of agent instances. A real deployment would
// back it with a store shared by every server replica.
type Fleet struct {
	mu     sync.RWMutex
	agents map[string]*AgentRecord
	now    func() time.Time
}

// NewFleet returns an empty registry.
func NewFleet() *Fleet {
	return &Fleet{
		agents: make(map[string]*AgentRecord),
		now:    time.Now,
	}
}

func instanceKey(uid []byte) string {
	if len(uid) == 16 {
		return uuid.UUID(uid).String()
	}
	return hex.EncodeToString(uid)
}

// Observe records a message from an agent, sent with owner's session. The
// first owner to report for an instance UID keeps it.
func (f *Fleet) Observe(owner, remoteAddr, transport string, msg *protobufs.AgentToServer) (*AgentRecord, error) {
	key := instanceKey(msg.GetInstanceUid())
	now := f.now().UTC()

	f.mu.Lock()
	defer f.mu.Unlock()

	record, ok := f.agents[key]
	if ok && !strings.EqualFold(record.Owner, owner) {
		return nil, ErrInstanceOwnedByAnotherUser
	}
	if !ok {
		record = &AgentRecord{
			InstanceUID: key,
			Owner:       owner,
			FirstSeen:   now,
		}
		f.agents[key] = record
	}

	record.Connected = true
	record.LastSeen = now
	record.RemoteAddr = remoteAddr
	record.Transport = transport

	if msg.GetCapabilities() != 0 {
		record.capabilities = msg.GetCapabilities()
		record.Attested = record.capabilities&uint64(protobufs.AgentCapabilities_AgentCapabilities_RequiresPayloadTrustVerification) != 0
	}

	if description := msg.GetAgentDescription(); description != nil {
		record.Identifying = keyValues(description.GetIdentifyingAttributes())
		record.Attributes = keyValues(description.GetNonIdentifyingAttributes())
	}

	if health := msg.GetHealth(); health != nil {
		record.Healthy = health.GetHealthy()
		record.HealthStatus = health.GetStatus()
		record.HealthError = health.GetLastError()
		record.Components = make(map[string]string, len(health.GetComponentHealthMap()))
		for name, component := range health.GetComponentHealthMap() {
			status := component.GetStatus()
			if !component.GetHealthy() && len(component.GetLastError()) > 0 {
				status = component.GetLastError()
			}
			record.Components[name] = status
		}
	}

	if status := msg.GetRemoteConfigStatus(); status != nil {
		record.policyHash = status.GetLastRemoteConfigHash()
		record.PolicyHash = hex.EncodeToString(record.policyHash)
		record.PolicyStatus = strings.TrimPrefix(status.GetStatus().String(), "RemoteConfigStatuses_")
		record.PolicyError = status.GetErrorMessage()
	}

	copied := *record
	return &copied, nil
}

// Disconnected marks an instance as offline.
func (f *Fleet) Disconnected(uid []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if record, ok := f.agents[instanceKey(uid)]; ok {
		record.Connected = false
	}
}

// NeedsPolicy reports whether the instance accepts remote config and hasn't
// reported the given policy hash.
func (f *Fleet) NeedsPolicy(uid []byte, hash []byte) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	record, ok := f.agents[instanceKey(uid)]
	if !ok {
		return false
	}
	accepts := record.capabilities&uint64(protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig) != 0
	return accepts && !bytes.Equal(record.policyHash, hash)
}

// List returns the agents owner may see, or every agent when all is true,
// ordered by owner then instance.
func (f *Fleet) List(owner string, all bool) []AgentRecord {
	f.mu.RLock()
	defer f.mu.RUnlock()

	now := f.now().UTC()
	result := make([]AgentRecord, 0, len(f.agents))
	for _, record := range f.agents {
		if all || strings.EqualFold(record.Owner, owner) {
			copied := *record
			if copied.Transport == TransportHTTP && now.Sub(copied.LastSeen) > staleAfter {
				copied.Connected = false
			}
			result = append(result, copied)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Owner != result[j].Owner {
			return result[i].Owner < result[j].Owner
		}
		return result[i].InstanceUID < result[j].InstanceUID
	})
	return result
}

func keyValues(values []*protobufs.KeyValue) map[string]string {
	if len(values) == 0 {
		return nil
	}
	result := make(map[string]string, len(values))
	for _, kv := range values {
		if kv.GetValue() == nil {
			continue
		}
		result[kv.GetKey()] = kv.GetValue().GetStringValue()
	}
	return result
}
