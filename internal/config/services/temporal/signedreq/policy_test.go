package signedreq

import "testing"

func TestDefaultPolicy(t *testing.T) {
	policy := DefaultPolicy("event")
	server := Principal{Kind: PrincipalServer, ID: "server-1"}
	agent := Principal{Kind: PrincipalAgent, ID: "agent-42"}

	cases := []struct {
		name  string
		who   Principal
		req   Request
		allow bool
	}{
		{"server may do anything", server, Request{Kind: KindSignal, WorkflowID: "elevation-1", Name: "resume", TaskQueue: "default"}, true},
		{"agent starts its system workflow", agent, Request{Kind: KindStart, WorkflowID: "agent-42", Name: "agent-workflow", TaskQueue: "agent-42"}, true},
		{"agent updates its system workflow", agent, Request{Kind: KindUpdate, WorkflowID: "agent-42", Name: "updateIdentities", TaskQueue: "agent-42"}, true},
		{"agent starts work on its own queue", agent, Request{Kind: KindStart, WorkflowID: "sync-aws", Name: "aws-synchronize", TaskQueue: "agent-42"}, true},
		{"agent sends an approval event", agent, Request{Kind: KindSignal, WorkflowID: "elevation-1", Name: "event", TaskQueue: "default"}, true},
		{"agent updates another agent", agent, Request{Kind: KindUpdate, WorkflowID: "agent-99", Name: "shutdown", TaskQueue: "agent-99"}, false},
		{"agent starts work on the server queue", agent, Request{Kind: KindStart, WorkflowID: "elevation-2", Name: "ExecuteElevationWorkflow", TaskQueue: "default"}, false},
		{"agent sends another signal to a server workflow", agent, Request{Kind: KindSignal, WorkflowID: "elevation-1", Name: "resume", TaskQueue: "default"}, false},
		{"agent with no ID", Principal{Kind: PrincipalAgent}, Request{Kind: KindSignal, WorkflowID: "", TaskQueue: ""}, false},
		{"unknown kind", Principal{Kind: "robot", ID: "r"}, Request{Kind: KindSignal, WorkflowID: "r"}, false},
	}
	for _, c := range cases {
		err := policy(c.who, c.req)
		if (err == nil) != c.allow {
			t.Errorf("%s: allowed=%v, want %v (err %v)", c.name, err == nil, c.allow, err)
		}
	}
}
