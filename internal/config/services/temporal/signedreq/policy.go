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
//     presence approvals arrive this way. Workflows that act on approvals
//     must check NextSignalSender before trusting one from an agent.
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
