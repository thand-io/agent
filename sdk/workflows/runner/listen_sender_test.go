package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/serverlessworkflow/sdk-go/v3/model"
	"github.com/stretchr/testify/require"
	"github.com/thand-io/agent/internal/config/services/temporal/signedreq"
	sdkWorkflowsModel "github.com/thand-io/agent/sdk/workflows/models"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const testApprovalType = "com.thand.approval"

func testEvent(id, source string) cloudevents.Event {
	e := cloudevents.NewEvent()
	e.SetID(id)
	e.SetSource(source)
	e.SetType(testApprovalType)
	return e
}

// acceptFrom accepts events from one agent with the local presence source.
func acceptFrom(agentID string) AgentEventCheck {
	return func(id string, e *cloudevents.Event) error {
		if id != agentID {
			return errors.New("not asked")
		}
		if e.Source() != "urn:thand:agent" {
			return errors.New("wrong source")
		}
		return nil
	}
}

func TestAdmitEvent(t *testing.T) {
	const ownQueue = "default-test-taskqueue"
	server := signedreq.Principal{Kind: signedreq.PrincipalServer, ID: "server-1"}
	agent := func(id string) signedreq.Principal {
		return signedreq.Principal{Kind: signedreq.PrincipalAgent, ID: id}
	}
	verified := func(p signedreq.Principal) signedreq.Sender {
		return signedreq.Sender{Principal: p, Status: signedreq.SenderVerified, Mode: signedreq.ModeEnforce}
	}
	good := testEvent("1", "urn:thand:agent")
	other := testEvent("2", "urn:thand:other")

	tests := []struct {
		name   string
		sender signedreq.Sender
		event  cloudevents.Event
		check  AgentEventCheck
		ok     bool
	}{
		{"signing off", signedreq.Sender{Status: signedreq.SenderNotChecked}, good, nil, true},
		{"unverified", signedreq.Sender{Status: signedreq.SenderUnverified, Mode: signedreq.ModeEnforce}, good, nil, false},
		{"server", verified(server), good, nil, true},
		{"agent that runs this workflow", verified(agent(ownQueue)), good, nil, true},
		{"other agent, no check", verified(agent("agent-9")), good, nil, false},
		{"other agent, check accepts", verified(agent("agent-9")), good, acceptFrom("agent-9"), true},
		{"other agent, check refuses agent", verified(agent("agent-8")), good, acceptFrom("agent-9"), false},
		{"other agent, check refuses event", verified(agent("agent-9")), other, acceptFrom("agent-9"), false},
		{"agent with no ID", verified(agent("")), good, acceptFrom(""), false},
		{"unknown kind", verified(signedreq.Principal{Kind: "robot", ID: "x"}), good, nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.ExecuteWorkflow(func(ctx workflow.Context) (string, error) {
				require.Equal(t, ownQueue, workflow.GetInfo(ctx).TaskQueueName)
				ev := tt.event
				if err := admitEvent(ctx, tt.sender, &ev, tt.check); err != nil {
					return err.Error(), nil
				}
				return "", nil
			})
			require.NoError(t, env.GetWorkflowError())
			var reason string
			require.NoError(t, env.GetWorkflowResult(&reason))
			if tt.ok {
				require.Empty(t, reason)
			} else {
				require.NotEmpty(t, reason)
			}
		})
	}
}

func TestSignalSenderWithoutInterceptor(t *testing.T) {
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.ExecuteWorkflow(func(ctx workflow.Context) (signedreq.SenderStatus, error) {
		return signedreq.SignalSender(ctx, sdkWorkflowsModel.TemporalEventSignalName).Status, nil
	})
	var status signedreq.SenderStatus
	require.NoError(t, env.GetWorkflowResult(&status))
	require.Equal(t, signedreq.SenderNotChecked, status)
}

// testListenWorkflow waits for one approval event with the real listener
// and returns its ID. allowAgent names the agent the listener accepts events
// from; empty uses plain ListenTaskHandler.
func testListenWorkflow(ctx workflow.Context, allowAgent string) (string, error) {
	wt := &sdkWorkflowsModel.WorkflowTask{}
	wt.WithTemporalContext(ctx)
	listen := &model.ListenTask{Listen: model.ListenTaskConfiguration{To: &model.EventConsumptionStrategy{
		Any: []*model.EventFilter{{With: &model.EventProperties{Type: testApprovalType}}},
	}}}
	var check AgentEventCheck
	if allowAgent != "" {
		check = acceptFrom(allowAgent)
	}
	out, err := ListenTaskHandlerWithAgentCheck(wt, "approve.listen", listen, nil, check)
	if err != nil {
		return "", err
	}
	ev, ok := out.(*cloudevents.Event)
	if !ok {
		return "", fmt.Errorf("listener returned %T", out)
	}
	return ev.ID(), nil
}

// TestListenerChecksEventSenders runs the real listener against a Temporal
// server with request signing on, and checks which senders' events it acts on.
func TestListenerChecksEventSenders(t *testing.T) {
	addr := os.Getenv("TEMPORAL_ADDRESS")
	if addr == "" {
		t.Skip("set TEMPORAL_ADDRESS to run against a Temporal server")
	}
	const ns = "default"
	run := time.Now().UnixNano()
	serverQueue := fmt.Sprintf("listen-server-%d", run)
	auditQueue := fmt.Sprintf("listen-audit-%d", run)
	agentID := fmt.Sprintf("listen-agent-42-%d", run)
	otherID := fmt.Sprintf("listen-agent-99-%d", run)

	type key struct {
		id   string
		priv ed25519.PrivateKey
		pub  ed25519.PublicKey
	}
	newKey := func(id string) key {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		return key{id, priv, pub}
	}
	srv, a42, a99 := newKey("server-1"), newKey(agentID), newKey(otherID)
	keys := signedreq.KeySet{
		srv.id: {Public: srv.pub, Principal: signedreq.Principal{Kind: signedreq.PrincipalServer, ID: srv.id}},
		a42.id: {Public: a42.pub, Principal: signedreq.Principal{Kind: signedreq.PrincipalAgent, ID: a42.id}},
		a99.id: {Public: a99.pub, Principal: signedreq.Principal{Kind: signedreq.PrincipalAgent, ID: a99.id}},
	}
	var logMu sync.Mutex
	var logs []string
	verifier := func(mode signedreq.Mode) *signedreq.Verifier {
		return &signedreq.Verifier{
			Mode: mode, Keys: keys,
			Policy:        signedreq.DefaultPolicy(sdkWorkflowsModel.TemporalEventSignalName),
			SenderSignals: []string{sdkWorkflowsModel.TemporalEventSignalName},
			Logger: func(msg string, f map[string]any) {
				logMu.Lock()
				defer logMu.Unlock()
				logs = append(logs, fmt.Sprintf("%s %v", msg, f))
			},
		}
	}
	dial := func(k *key) client.Client {
		var ics []interceptor.ClientInterceptor
		if k != nil {
			ics = append(ics, (&signedreq.Signer{KeyID: k.id, Key: k.priv, Namespace: ns}).ClientInterceptor())
		}
		c, err := client.Dial(client.Options{HostPort: addr, Namespace: ns, Interceptors: ics})
		require.NoError(t, err)
		t.Cleanup(c.Close)
		return c
	}
	startWorker := func(c client.Client, queue string, v *signedreq.Verifier) {
		w := worker.New(c, queue, worker.Options{Interceptors: []interceptor.WorkerInterceptor{v.WorkerInterceptor()}})
		w.RegisterWorkflowWithOptions(testListenWorkflow, workflow.RegisterOptions{Name: "listen"})
		require.NoError(t, w.Start())
		t.Cleanup(w.Stop)
	}

	server, agent42, agent99, unsigned := dial(&srv), dial(&a42), dial(&a99), dial(nil)
	startWorker(server, serverQueue, verifier(signedreq.ModeEnforce))
	startWorker(server, auditQueue, verifier(signedreq.ModeAudit))
	startWorker(agent42, agentID, verifier(signedreq.ModeEnforce))

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// handled waits until the workflow has finished a workflow task after
	// its latest signal, so signals reach the listener one at a time.
	handled := func(id string) {
		t.Helper()
		for i := 0; i < 100; i++ {
			iter := server.GetWorkflowHistory(ctx, id, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
			lastSignal, lastDone := -1, -1
			for n := 0; iter.HasNext(); n++ {
				ev, err := iter.Next()
				require.NoError(t, err)
				switch ev.GetEventType() {
				case enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED:
					lastSignal = n
				case enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED:
					lastDone = n
				}
			}
			if lastDone > lastSignal && lastDone >= 0 {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("workflow %s didn't handle its last signal", id)
	}
	start := func(queue, allow string) client.WorkflowRun {
		t.Helper()
		run, err := server.ExecuteWorkflow(ctx, client.StartWorkflowOptions{TaskQueue: queue}, "listen", allow)
		require.NoError(t, err)
		handled(run.GetID())
		return run
	}
	signal := func(c client.Client, run client.WorkflowRun, id, source string) {
		t.Helper()
		require.NoError(t, c.SignalWorkflow(ctx, run.GetID(), "", sdkWorkflowsModel.TemporalEventSignalName, testEvent(id, source)))
		handled(run.GetID())
	}
	result := func(run client.WorkflowRun) string {
		t.Helper()
		var id string
		require.NoError(t, run.Get(ctx, &id))
		return id
	}

	// The approvals listener accepts only the agent it asked, for a local
	// presence event. Everything before that is dropped.
	asked := start(serverQueue, agentID)
	signal(agent99, asked, "other-agent", "urn:thand:agent")
	signal(agent42, asked, "wrong-source", "urn:thand:other")
	signal(unsigned, asked, "unsigned", "urn:thand:agent")
	signal(agent42, asked, "asked-agent", "urn:thand:agent")
	require.Equal(t, "asked-agent", result(asked))

	// A plain listener ignores agents but takes a server's event.
	plain := start(serverQueue, "")
	signal(agent42, plain, "agent", "urn:thand:agent")
	signal(server, plain, "server", "urn:thand:server")
	require.Equal(t, "server", result(plain))

	// On the agent's own queue the agent already runs the workflow, so its
	// events are accepted.
	own := start(agentID, "")
	signal(agent42, own, "own-queue", "urn:thand:agent")
	require.Equal(t, "own-queue", result(own))

	// Audit mode logs and lets the event through.
	audit := start(auditQueue, "")
	signal(agent99, audit, "audit", "urn:thand:agent")
	require.Equal(t, "audit", result(audit))
	logMu.Lock()
	defer logMu.Unlock()
	require.Contains(t, strings.Join(logs, "\n"), "signal failed signature check", "the unsigned signal is logged by the interceptor")
}
