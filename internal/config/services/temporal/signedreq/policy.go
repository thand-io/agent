package signedreq

import "fmt"

// DefaultPolicy returns Thand's rules.
//
// Servers may make any request.
//
// An agent may:
//   - start, signal and update its own system workflow, whose ID is the
//     agent's client identifier (its key ID);
//   - start, signal and update workflows on its own task queue, which only
//     its own worker runs;
//   - send the approval event signal (approvalSignal) to any workflow. Local
//     presence approvals arrive this way. The policy can't tell which
//     workflows asked which agent, so the workflow checks that itself:
//     listeners call SignalSender and, by default, ignore events from an
//     agent unless the workflow runs on that agent's own queue or the
//     listener accepts it (the approvals task accepts a local presence
//     approval only from the agent it asked, for the approver it asked).
//
// Anything else from an agent is refused.
func DefaultPolicy(approvalSignal string) Policy {
	return func(p Principal, r Request) error {
		switch p.Kind {
		case PrincipalServer:
			return nil
		case PrincipalAgent:
			if p.ID == "" {
				return fmt.Errorf("agent key has no ID")
			}
			if r.WorkflowID == p.ID || r.TaskQueue == p.ID {
				return nil
			}
			if r.Kind == KindSignal && r.Name == approvalSignal {
				return nil
			}
			return fmt.Errorf("agent %s may not %s %q on workflow %s", p.ID, r.Kind, r.Name, r.WorkflowID)
		default:
			return fmt.Errorf("unknown principal kind %q", p.Kind)
		}
	}
}
