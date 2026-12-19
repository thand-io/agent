package opamp

import (
	"testing"
	"time"

	"github.com/open-telemetry/opamp-go/protobufs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testUID = []byte{0x01, 0x93, 0x3f, 0x4a, 0, 0, 0x70, 0, 0x80, 0, 0, 0, 0, 0, 0, 1}

func TestFleetBindsInstanceToFirstOwner(t *testing.T) {
	fleet := NewFleet()

	_, err := fleet.Observe("alice@example.com", "10.0.0.1:1", TransportWebSocket, &protobufs.AgentToServer{InstanceUid: testUID})
	require.NoError(t, err)

	// Same owner, different case: allowed.
	_, err = fleet.Observe("Alice@Example.com", "10.0.0.1:2", TransportWebSocket, &protobufs.AgentToServer{InstanceUid: testUID})
	require.NoError(t, err)

	// Another user can't report for, or take over, alice's agent.
	_, err = fleet.Observe("mallory@example.com", "10.0.0.9:1", TransportWebSocket, &protobufs.AgentToServer{InstanceUid: testUID})
	assert.ErrorIs(t, err, ErrInstanceOwnedByAnotherUser)

	assert.Len(t, fleet.List("alice@example.com", false), 1)
	assert.Empty(t, fleet.List("mallory@example.com", false))
	assert.Len(t, fleet.List("mallory@example.com", true), 1)
}

func TestFleetNeedsPolicy(t *testing.T) {
	fleet := NewFleet()
	hash := []byte("hash-1")

	_, err := fleet.Observe("alice@example.com", "", TransportWebSocket, &protobufs.AgentToServer{
		InstanceUid:  testUID,
		Capabilities: uint64(protobufs.AgentCapabilities_AgentCapabilities_AcceptsRemoteConfig),
	})
	require.NoError(t, err)
	assert.True(t, fleet.NeedsPolicy(testUID, hash))

	// Once the agent reports the hash, even as FAILED, the server stops
	// re-sending the same policy.
	_, err = fleet.Observe("alice@example.com", "", TransportWebSocket, &protobufs.AgentToServer{
		InstanceUid: testUID,
		RemoteConfigStatus: &protobufs.RemoteConfigStatus{
			LastRemoteConfigHash: hash,
			Status:               protobufs.RemoteConfigStatuses_RemoteConfigStatuses_FAILED,
			ErrorMessage:         "bad policy",
		},
	})
	require.NoError(t, err)
	assert.False(t, fleet.NeedsPolicy(testUID, hash))
	assert.True(t, fleet.NeedsPolicy(testUID, []byte("hash-2")))

	record := fleet.List("alice@example.com", false)[0]
	assert.Equal(t, "FAILED", record.PolicyStatus)
	assert.Equal(t, "bad policy", record.PolicyError)
}

func TestFleetMarksSilentHTTPAgentsStale(t *testing.T) {
	fleet := NewFleet()
	now := time.Now()
	fleet.now = func() time.Time { return now }

	_, err := fleet.Observe("alice@example.com", "", TransportHTTP, &protobufs.AgentToServer{InstanceUid: testUID})
	require.NoError(t, err)
	assert.True(t, fleet.List("alice@example.com", false)[0].Connected)

	now = now.Add(staleAfter + time.Second)
	assert.False(t, fleet.List("alice@example.com", false)[0].Connected)
}
