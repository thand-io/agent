package thand

import (
	"errors"
	"fmt"
	"slices"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/thand-io/agent/internal/models"
	sdkConstants "github.com/thand-io/agent/sdk/constants"
	runner "github.com/thand-io/agent/sdk/workflows/runner"
	"go.temporal.io/sdk/workflow"
)

// presenceChallengesContextKey holds, in the workflow context, which agents
// this workflow asked to confirm local presence and for which approvers:
// agent ID -> list of the approver identities (base64, exactly as sent in
// the signal target).
//
// Agents may signal approval events to any workflow (request signing can't
// know which workflows asked which agent), so the approvals listener uses
// this record to accept an agent's approval only when this workflow asked
// that agent, for that approver. The record lives in the workflow context
// because that is the state that survives loops and continue-as-new; only
// this workflow's code, a server, or the agent whose queue it runs on can
// change it.
const presenceChallengesContextKey = "presence_challenges"

// presenceChallengeAgent returns the task queue the local presence notify
// child workflow will run on, which is the agent that will answer it. It
// matches runNotifyTask: the branch's task queue, or the workflow's own.
func presenceChallengeAgent(workflowTask *models.ElevateWorkflowTask) string {
	if q := workflowTask.GetTaskQueue(); len(q) > 0 {
		return q
	}
	if ctx := workflowTask.GetTemporalContext(); ctx != nil {
		return workflow.GetInfo(ctx).TaskQueueName
	}
	return ""
}

func readPresenceChallenges(workflowTask *models.ElevateWorkflowTask) map[string][]string {
	out := map[string][]string{}
	raw, ok := workflowTask.GetContextAsMap()[presenceChallengesContextKey].(map[string]any)
	if !ok {
		return out
	}
	for agent, v := range raw {
		switch list := v.(type) {
		case []string:
			out[agent] = append(out[agent], list...)
		case []any:
			for _, item := range list {
				if s, ok := item.(string); ok {
					out[agent] = append(out[agent], s)
				}
			}
		}
	}
	return out
}

func writePresenceChallenges(workflowTask *models.ElevateWorkflowTask, challenges map[string][]string) {
	raw := make(map[string]any, len(challenges))
	for agent, users := range challenges {
		list := make([]any, 0, len(users))
		for _, u := range users {
			list = append(list, u)
		}
		raw[agent] = list
	}
	workflowTask.SetContextKeyValue(presenceChallengesContextKey, raw)
}

// recordPresenceChallenge notes that agentID was asked to confirm presence
// for the approver encoded as userBase64.
func recordPresenceChallenge(workflowTask *models.ElevateWorkflowTask, agentID, userBase64 string) {
	if len(agentID) == 0 || len(userBase64) == 0 {
		return
	}
	challenges := readPresenceChallenges(workflowTask)
	if slices.Contains(challenges[agentID], userBase64) {
		return
	}
	challenges[agentID] = append(challenges[agentID], userBase64)
	writePresenceChallenges(workflowTask, challenges)
}

// presenceApprovalCheck accepts an approval event from an agent only if it
// is a local presence approval, this workflow asked that agent to confirm
// presence, and the approver in the event is the one it asked about. Each
// challenge answers once: it is removed when accepted.
func presenceApprovalCheck(workflowTask *models.ElevateWorkflowTask) runner.AgentEventCheck {
	return func(agentID string, event *cloudevents.Event) error {
		if event == nil {
			return errors.New("no event")
		}
		if event.Source() != approvalEventSource || event.Type() != ThandApprovalEventType {
			return fmt.Errorf("agents may only send local presence approvals (got type %q, source %q)", event.Type(), event.Source())
		}
		user, _ := event.Extensions()[sdkConstants.VarsContextUser].(string)
		if len(user) == 0 {
			return errors.New("approval names no approver")
		}
		challenges := readPresenceChallenges(workflowTask)
		idx := slices.Index(challenges[agentID], user)
		if idx < 0 {
			return errors.New("this workflow didn't ask that agent to confirm presence for this approver")
		}
		challenges[agentID] = slices.Delete(challenges[agentID], idx, idx+1)
		if len(challenges[agentID]) == 0 {
			delete(challenges, agentID)
		}
		writePresenceChallenges(workflowTask, challenges)
		return nil
	}
}
