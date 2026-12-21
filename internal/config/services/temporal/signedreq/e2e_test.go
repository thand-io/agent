package signedreq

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

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

// These tests need a Temporal server, for example:
//
//	temporal server start-dev
//	TEMPORAL_ADDRESS=localhost:7233 go test ./internal/config/services/temporal/signedreq/

func testSystemWorkflow(ctx workflow.Context) (int, error) {
	beats := 0
	if err := workflow.SetQueryHandler(ctx, "beats", func() (int, error) { return beats, nil }); err != nil {
		return 0, err
	}
	if err := workflow.SetUpdateHandler(ctx, "updateIdentities", func(ctx workflow.Context, ids []string) ([]string, error) {
		return ids, nil
	}); err != nil {
		return 0, err
	}
	hb := workflow.GetSignalChannel(ctx, "heartbeat")
	stop := workflow.GetSignalChannel(ctx, "stop")
	for done := false; !done; {
		sel := workflow.NewSelector(ctx)
		sel.AddReceive(hb, func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, nil); beats++ })
		sel.AddReceive(stop, func(c workflow.ReceiveChannel, _ bool) { c.Receive(ctx, nil); done = true })
		sel.Select(ctx)
	}
	return beats, nil
}

type testElevation struct {
	Role string `json:"role"`
}

// testElevationWorkflow waits for two "event" signals and reports who sent
// each one, the way an approvals listener would check them.
func testElevationWorkflow(ctx workflow.Context, req testElevation) ([]string, error) {
	var senders []string
	events := workflow.GetSignalChannel(ctx, "event")
	resumed := false
	workflow.Go(ctx, func(ctx workflow.Context) {
		workflow.GetSignalChannel(ctx, "resume").Receive(ctx, nil)
		resumed = true
	})
	for len(senders) < 2 {
		var e map[string]any
		events.Receive(ctx, &e)
		who, ok := NextSignalSender(ctx, "event")
		if !ok {
			senders = append(senders, "unverified")
			continue
		}
		senders = append(senders, who.Kind+":"+who.ID)
	}
	if resumed {
		senders = append(senders, "resumed")
	}
	return senders, nil
}

func testLocalWork(ctx workflow.Context) (string, error) { return "done", nil }

func testContinueAsNew(ctx workflow.Context, left int) (int, error) {
	if left > 0 {
		return 0, workflow.NewContinueAsNewError(ctx, "continue", left-1)
	}
	return int(workflow.GetInfo(ctx).Attempt), nil
}

type testKey struct {
	id   string
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
}

func newTestKey(t *testing.T, id string) testKey {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return testKey{id, priv, pub}
}

type tamperArgs struct {
	interceptor.ClientInterceptorBase
}

func (*tamperArgs) InterceptClient(next interceptor.ClientOutboundInterceptor) interceptor.ClientOutboundInterceptor {
	o := &tamperArgsOut{}
	o.Next = next
	return o
}

type tamperArgsOut struct {
	interceptor.ClientOutboundInterceptorBase
}

func (t *tamperArgsOut) ExecuteWorkflow(ctx context.Context, in *interceptor.ClientExecuteWorkflowInput) (client.WorkflowRun, error) {
	in.Args = []any{testElevation{Role: "org-admin"}}
	return t.Next.ExecuteWorkflow(ctx, in)
}

func TestSignedRequestsAgainstTemporal(t *testing.T) {
	addr := os.Getenv("TEMPORAL_ADDRESS")
	if addr == "" {
		t.Skip("set TEMPORAL_ADDRESS to run against a Temporal server")
	}
	const ns = "default"
	run := time.Now().UnixNano()
	serverQueue := fmt.Sprintf("signedreq-server-%d", run)
	agentID := fmt.Sprintf("agent-42-%d", run) // agent key ID = client identifier = its task queue

	srv, a42, a99 := newTestKey(t, "server-1"), newTestKey(t, agentID), newTestKey(t, "agent-99")
	rogue := newTestKey(t, agentID) // claims agent 42's key ID with a different key
	keys := KeySet{
		srv.id: {Public: srv.pub, Principal: Principal{Kind: PrincipalServer, ID: srv.id}},
		a42.id: {Public: a42.pub, Principal: Principal{Kind: PrincipalAgent, ID: a42.id}},
		a99.id: {Public: a99.pub, Principal: Principal{Kind: PrincipalAgent, ID: a99.id}},
	}

	var logMu sync.Mutex
	var logs []string
	newVerifier := func(mode Mode) *Verifier {
		return &Verifier{Mode: mode, Keys: keys, Policy: DefaultPolicy("event"), SenderSignals: []string{"event"}, Logger: func(msg string, f map[string]any) {
			logMu.Lock()
			defer logMu.Unlock()
			logs = append(logs, fmt.Sprintf("%s %v", msg, f))
		}}
	}

	dial := func(ics ...interceptor.ClientInterceptor) client.Client {
		c, err := client.Dial(client.Options{HostPort: addr, Namespace: ns, Interceptors: ics})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		return c
	}
	signer := func(k testKey) interceptor.ClientInterceptor {
		return (&Signer{KeyID: k.id, Key: k.priv, Namespace: ns}).ClientInterceptor()
	}
	startWorker := func(c client.Client, queue string, v *Verifier) {
		w := worker.New(c, queue, worker.Options{Interceptors: []interceptor.WorkerInterceptor{v.WorkerInterceptor()}})
		w.RegisterWorkflowWithOptions(testSystemWorkflow, workflow.RegisterOptions{Name: "system"})
		w.RegisterWorkflowWithOptions(testElevationWorkflow, workflow.RegisterOptions{Name: "elevation"})
		w.RegisterWorkflowWithOptions(testLocalWork, workflow.RegisterOptions{Name: "local-work"})
		w.RegisterWorkflowWithOptions(testContinueAsNew, workflow.RegisterOptions{Name: "continue"})
		if err := w.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.Stop)
	}

	server := dial(signer(srv))
	agent42 := dial(signer(a42))
	agent99 := dial(signer(a99))
	forger := dial(signer(rogue))
	unsigned := dial()
	sameNonce := dial((&Signer{KeyID: a42.id, Key: a42.priv, Namespace: ns, Nonce: func() string { return "fixed" }}).ClientInterceptor())
	tampered := dial(signer(a42), &tamperArgs{})

	startWorker(server, serverQueue, newVerifier(ModeEnforce))
	startWorker(agent42, agentID, newVerifier(ModeEnforce))

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// The agent starts its own system workflow on its own queue.
	sys, err := agent42.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: agentID, TaskQueue: agentID}, "system")
	must(err)

	beats := func() int {
		t.Helper()
		var n int
		for i := 0; i < 25; i++ {
			if q, err := server.QueryWorkflow(ctx, agentID, "", "beats"); err == nil && q.Get(&n) == nil {
				return n
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatal("query failed")
		return 0
	}

	must(agent42.SignalWorkflow(ctx, agentID, "", "heartbeat", "ok"))   // counted
	must(agent99.SignalWorkflow(ctx, agentID, "", "heartbeat", "ok"))   // another agent: dropped
	must(unsigned.SignalWorkflow(ctx, agentID, "", "heartbeat", "ok"))  // unsigned: dropped
	must(forger.SignalWorkflow(ctx, agentID, "", "heartbeat", "ok"))    // wrong key: dropped
	must(sameNonce.SignalWorkflow(ctx, agentID, "", "heartbeat", "a"))  // counted
	must(sameNonce.SignalWorkflow(ctx, agentID, "", "heartbeat", "b"))  // replayed nonce: dropped
	must(server.SignalWorkflow(ctx, agentID, "", "heartbeat", "probe")) // server: counted
	time.Sleep(time.Second)
	if n := beats(); n != 3 {
		t.Fatalf("heartbeats counted = %d, want 3", n)
	}

	update := func(c client.Client) error {
		h, err := c.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{WorkflowID: agentID, UpdateName: "updateIdentities", Args: []any{[]string{"a@example.com"}}, WaitForStage: client.WorkflowUpdateStageCompleted})
		if err != nil {
			return err
		}
		return h.Get(ctx, nil)
	}
	must(update(agent42))
	must(update(server))
	if err := update(agent99); err == nil || !strings.Contains(err.Error(), "may not update") {
		t.Fatalf("another agent's update should be refused, got %v", err)
	}
	if err := update(unsigned); err == nil {
		t.Fatal("an unsigned update should be refused")
	}

	// Elevation on the server queue: an agent may send an approval event,
	// and the workflow can tell who sent each one. Other signals are dropped.
	elevID := fmt.Sprintf("elevation-%d", run)
	elev, err := server.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: elevID, TaskQueue: serverQueue}, "elevation", testElevation{Role: "reader"})
	must(err)
	must(agent42.SignalWorkflow(ctx, elevID, "", "resume", nil)) // dropped
	must(unsigned.SignalWorkflow(ctx, elevID, "", "event", map[string]any{"approved": true}))
	must(agent42.SignalWorkflow(ctx, elevID, "", "event", map[string]any{"approved": true}))
	time.Sleep(300 * time.Millisecond)
	must(server.SignalWorkflow(ctx, elevID, "", "event", map[string]any{"approved": true}))
	var senders []string
	must(elev.Get(ctx, &senders))
	if want := []string{"agent:" + agentID, "server:server-1"}; strings.Join(senders, ",") != strings.Join(want, ",") {
		t.Fatalf("event senders = %v, want %v", senders, want)
	}

	// Starts: refused before any workflow code runs.
	startFails := func(name string, c client.Client, queue, wfType string, args ...any) {
		t.Helper()
		r, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: fmt.Sprintf("%s-%d", strings.ReplaceAll(name, " ", "-"), run), TaskQueue: queue}, wfType, args...)
		must(err)
		err = r.Get(ctx, nil)
		var appErr *temporal.ApplicationError
		if !errors.As(err, &appErr) || appErr.Type() != RejectedErrorType {
			t.Fatalf("%s: want %s, got %v", name, RejectedErrorType, err)
		}
	}
	startFails("unsigned start", unsigned, serverQueue, "elevation", testElevation{Role: "reader"})
	startFails("agent start on server queue", agent42, serverQueue, "elevation", testElevation{Role: "reader"})
	startFails("tampered args", tampered, agentID, "elevation", testElevation{Role: "reader"})

	// An agent may start work on its own queue.
	lw, err := agent42.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: fmt.Sprintf("local-%d", run), TaskQueue: agentID}, "local-work")
	must(err)
	must(lw.Get(ctx, nil))

	// Later runs from continue-as-new carry no fresh signature but are trusted.
	can, err := server.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: fmt.Sprintf("continue-%d", run), TaskQueue: serverQueue}, "continue", 2)
	must(err)
	must(can.Get(ctx, nil))

	must(server.SignalWorkflow(ctx, agentID, "", "stop", nil))
	var final int
	must(sys.Get(ctx, &final))
	if final != 3 {
		t.Fatalf("final heartbeats = %d, want 3", final)
	}

	// Replaying real history through the verifier reaches the same decisions.
	for _, ex := range []workflow.Execution{{ID: agentID, RunID: sys.GetRunID()}, {ID: elevID, RunID: elev.GetRunID()}} {
		rp, err := worker.NewWorkflowReplayerWithOptions(worker.WorkflowReplayerOptions{Interceptors: []interceptor.WorkerInterceptor{newVerifier(ModeEnforce).WorkerInterceptor()}})
		must(err)
		rp.RegisterWorkflowWithOptions(testSystemWorkflow, workflow.RegisterOptions{Name: "system"})
		rp.RegisterWorkflowWithOptions(testElevationWorkflow, workflow.RegisterOptions{Name: "elevation"})
		if err := rp.ReplayWorkflowExecution(ctx, server.WorkflowService(), nil, ns, ex); err != nil {
			t.Fatalf("replay %s: %v", ex.ID, err)
		}
	}

	// Audit mode: failures are logged, nothing is refused.
	auditQueue := fmt.Sprintf("signedreq-audit-%d", run)
	startWorker(server, auditQueue, newVerifier(ModeAudit))
	auditID := fmt.Sprintf("audit-%d", run)
	au, err := unsigned.ExecuteWorkflow(ctx, client.StartWorkflowOptions{ID: auditID, TaskQueue: auditQueue}, "system")
	must(err)
	must(unsigned.SignalWorkflow(ctx, auditID, "", "heartbeat", "ok"))
	must(unsigned.SignalWorkflow(ctx, auditID, "", "stop", nil))
	var auditBeats int
	must(au.Get(ctx, &auditBeats))
	if auditBeats != 1 {
		t.Fatalf("audit mode heartbeats = %d, want 1", auditBeats)
	}
	logMu.Lock()
	defer logMu.Unlock()
	audited := 0
	for _, l := range logs {
		if strings.Contains(l, auditID) && strings.Contains(l, "enforced:false") {
			audited++
		}
	}
	if audited != 3 {
		t.Fatalf("audit log lines for %s = %d, want 3 (start, heartbeat, stop):\n%s", auditID, audited, strings.Join(logs, "\n"))
	}
}
