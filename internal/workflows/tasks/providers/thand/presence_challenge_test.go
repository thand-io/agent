package thand

import (
	"encoding/json"
	"testing"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/models"
	sdkConstants "github.com/thand-io/agent/sdk/constants"
	sdkWorkflowsModel "github.com/thand-io/agent/sdk/workflows/models"
)

func presenceEvent(source, user string) *cloudevents.Event {
	e := cloudevents.NewEvent()
	e.SetID("id")
	e.SetSource(source)
	e.SetType(ThandApprovalEventType)
	if user != "" {
		e.SetExtension(sdkConstants.VarsContextUser, user)
	}
	return &e
}

func newChallengeTask() *models.ElevateWorkflowTask {
	return &models.ElevateWorkflowTask{WorkflowTask: &sdkWorkflowsModel.WorkflowTask{Context: map[string]any{}}}
}

func TestPresenceApprovalCheck(t *testing.T) {
	alice := (&models.Identity{ID: "alice", User: &models.User{Email: "alice@example.com"}}).EncodeBase64()
	bob := (&models.Identity{ID: "bob", User: &models.User{Email: "bob@example.com"}}).EncodeBase64()

	wt := newChallengeTask()
	recordPresenceChallenge(wt, "agent-1", alice)
	recordPresenceChallenge(wt, "agent-1", alice) // recorded once
	recordPresenceChallenge(wt, "", bob)          // no agent: ignored
	recordPresenceChallenge(wt, "agent-2", "")    // no approver: ignored
	require.Equal(t, map[string][]string{"agent-1": {alice}}, readPresenceChallenges(wt))

	check := presenceApprovalCheck(wt)

	require.Error(t, check("agent-2", presenceEvent(approvalEventSource, alice)), "agent that wasn't asked")
	require.Error(t, check("agent-1", presenceEvent(approvalEventSource, bob)), "approver it wasn't asked about")
	require.Error(t, check("agent-1", presenceEvent("urn:thand:server", alice)), "not a local presence event")
	require.Error(t, check("agent-1", presenceEvent(approvalEventSource, "")), "no approver")
	other := presenceEvent(approvalEventSource, alice)
	other.SetType("com.thand.other")
	require.Error(t, check("agent-1", other), "not an approval")
	require.Error(t, check("agent-1", nil))

	// Failed checks leave the challenge in place.
	require.NoError(t, check("agent-1", presenceEvent(approvalEventSource, alice)))
	// Each challenge answers once.
	require.Error(t, check("agent-1", presenceEvent(approvalEventSource, alice)))
	require.Empty(t, readPresenceChallenges(wt))
}

// The workflow context goes through JSON between runs, which turns lists
// into []any.
func TestPresenceChallengesSurviveJSON(t *testing.T) {
	wt := newChallengeTask()
	recordPresenceChallenge(wt, "agent-1", "dXNlcg==")
	recordPresenceChallenge(wt, "agent-1", "b3RoZXI=")

	raw, err := json.Marshal(wt.Context)
	require.NoError(t, err)
	var ctx map[string]any
	require.NoError(t, json.Unmarshal(raw, &ctx))

	reloaded := newChallengeTask()
	reloaded.Context = ctx
	require.Equal(t, map[string][]string{"agent-1": {"dXNlcg==", "b3RoZXI="}}, readPresenceChallenges(reloaded))
	require.NoError(t, presenceApprovalCheck(reloaded)("agent-1", presenceEvent(approvalEventSource, "b3RoZXI=")))
	require.Equal(t, map[string][]string{"agent-1": {"dXNlcg=="}}, readPresenceChallenges(reloaded))
}

// The challenge recorded for a recipient matches the approver the local
// presence provider puts in its approval event.
func TestPresenceChallengeMatchesSignalTarget(t *testing.T) {
	wt := newChallengeTask()
	wt.WorkflowID = "wf-1"
	wt.SetTaskQueue("agent-7")
	recipient := &models.Identity{ID: "carol", User: &models.User{Email: "carol@example.com"}}

	target := newPresenceApprovalSignalTarget(wt, recipient)
	require.NotNil(t, target)
	recordPresenceChallenge(wt, presenceChallengeAgent(wt), target.UserBase64)

	require.NoError(t, presenceApprovalCheck(wt)("agent-7", presenceEvent(target.EventSource, target.UserBase64)))
}
