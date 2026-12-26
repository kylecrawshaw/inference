package a2a

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// fakeAgent serves SendMessage with the same a2a-go JSON-RPC handler kagent's
// gateway uses, so this test checks the wire format the bridge sends.
type fakeAgent struct {
	a2asrv.RequestHandler
	mu  sync.Mutex
	got *a2a.SendMessageRequest
}

func (f *fakeAgent) SendMessage(_ context.Context, req *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	f.mu.Lock()
	f.got = req
	f.mu.Unlock()
	return &a2a.Task{
		ID:        "task-1",
		ContextID: "ctx-1",
		Status:    a2a.TaskStatus{State: a2a.TaskStateCompleted},
		Artifacts: []*a2a.Artifact{{Parts: a2a.ContentParts{a2a.NewTextPart("all pods healthy")}}},
	}, nil
}

func TestSendRoundTrip(t *testing.T) {
	agent := &fakeAgent{}
	var path, user, version string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, user, version = r.URL.Path, r.Header.Get("X-User-Id"), r.Header.Get("A2A-Version")
		a2asrv.NewJSONRPCHandler(agent).ServeHTTP(w, r)
	}))
	defer srv.Close()

	c := &Client{GatewayURL: srv.URL, UserID: "admin@kagent.dev"}
	res, err := c.Send(context.Background(), Request{
		Namespace: "kagent", Agent: "k8s-triage", MessageID: "evt-123",
		Text: "why is demo/crashloop restarting?", Metadata: map[string]any{"rule": "crashloop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if path != "/agents/kagent/k8s-triage" {
		t.Errorf("path = %q", path)
	}
	if user != "admin@kagent.dev" {
		t.Errorf("X-User-Id = %q", user)
	}
	if version != "1.0" {
		t.Errorf("A2A-Version = %q, kagent 1.x refuses anything else", version)
	}
	got := agent.got
	if got == nil || got.Message == nil {
		t.Fatal("agent got no message")
	}
	if got.Message.ID != "evt-123" || got.Message.Role != a2a.MessageRoleUser {
		t.Errorf("message id/role = %q/%q", got.Message.ID, got.Message.Role)
	}
	if len(got.Message.Parts) != 1 || got.Message.Parts[0].Content != a2a.Text("why is demo/crashloop restarting?") {
		t.Errorf("parts = %#v", got.Message.Parts)
	}
	if got.Config == nil || !got.Config.ReturnImmediately {
		t.Errorf("expected returnImmediately for a non-waiting call")
	}
	if got.Message.Metadata["rule"] != "crashloop" {
		t.Errorf("metadata = %#v", got.Message.Metadata)
	}
	if res.TaskID != "task-1" || res.ContextID != "ctx-1" || res.Text != "all pods healthy" {
		t.Errorf("result = %#v", res)
	}
	if res.State != string(a2a.TaskStateCompleted) {
		t.Errorf("state = %q", res.State)
	}
}

// pausedAgent answers the first message with a tool approval pause, the shape
// kagent 1.1.0 emits (go/api/a2a/hitl.go), and records what it is sent next.
type pausedAgent struct {
	a2asrv.RequestHandler
	mu      sync.Mutex
	calls   []*a2a.SendMessageRequest
	payload map[string]any
}

func (p *pausedAgent) SendMessage(_ context.Context, req *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, req)
	if req.Message.TaskID != "" {
		return &a2a.Task{
			ID:        req.Message.TaskID,
			ContextID: req.Message.ContextID,
			Status:    a2a.TaskStatus{State: a2a.TaskStateCompleted},
			Artifacts: []*a2a.Artifact{{Parts: a2a.ContentParts{a2a.NewTextPart("done")}}},
		}, nil
	}
	status := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("Allow these calls? (deploy)"))
	status.Extensions = []string{HITLExtensionURI}
	status.Metadata = p.payload
	return &a2a.Task{
		ID:        "task-9",
		ContextID: "ctx-9",
		Status:    a2a.TaskStatus{State: a2a.TaskStateInputRequired, Message: status},
	}, nil
}

func TestApprovalRoundTrip(t *testing.T) {
	agent := &pausedAgent{payload: map[string]any{HITLExtensionURI: map[string]any{
		"type": "tool_approval_request",
		"hint": "Allow these calls?",
		"tools": []any{
			map[string]any{"id": "tool-1", "call_id": "call-1", "name": "deploy", "args": map[string]any{"env": "prod"}},
			map[string]any{"id": "tool-2", "name": "anything_from_any_mcp_server"},
		},
	}}}
	var exts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exts = append(exts, r.Header.Get("A2A-Extensions"))
		a2asrv.NewJSONRPCHandler(agent).ServeHTTP(w, r)
	}))
	defer srv.Close()
	c := &Client{GatewayURL: srv.URL}

	res, err := c.Send(context.Background(), Request{Namespace: "kagent", Agent: "a", Text: "ship it", Wait: true, HITL: true})
	if err != nil {
		t.Fatal(err)
	}
	if exts[0] != HITLExtensionURI {
		t.Errorf("A2A-Extensions = %q", exts[0])
	}
	ap := res.Approval
	if ap == nil || ap.Hint != "Allow these calls?" || len(ap.Tools) != 2 {
		t.Fatalf("approval = %#v", ap)
	}
	if ap.Tools[0].Name != "deploy" || ap.Tools[0].ID != "tool-1" || ap.Tools[0].Args["env"] != "prod" {
		t.Errorf("tool = %#v", ap.Tools[0])
	}

	out, err := c.Respond(context.Background(), Response{
		Namespace: "kagent", Agent: "a", TaskID: res.TaskID, ContextID: res.ContextID,
		Decisions: []Decision{{ID: "tool-1", Approved: true}, {ID: "tool-2", Approved: false, RejectionReason: "no"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Text != "done" {
		t.Errorf("result = %#v", out)
	}
	if exts[1] != HITLExtensionURI {
		t.Errorf("respond A2A-Extensions = %q", exts[1])
	}
	m := agent.calls[1].Message
	if m.TaskID != "task-9" || m.ContextID != "ctx-9" {
		t.Errorf("response must continue the task: %q/%q", m.TaskID, m.ContextID)
	}
	if len(m.Extensions) != 1 || m.Extensions[0] != HITLExtensionURI {
		t.Errorf("extensions = %v", m.Extensions)
	}
	payload, _ := m.Metadata[HITLExtensionURI].(map[string]any)
	if payload["type"] != "tool_approval_response" {
		t.Fatalf("payload = %#v", payload)
	}
	approvals, _ := payload["approvals"].([]any)
	second, _ := approvals[1].(map[string]any)
	if len(approvals) != 2 || second["id"] != "tool-2" || second["approved"] != false || second["rejection_reason"] != "no" {
		t.Errorf("approvals = %#v", approvals)
	}
}

func TestParseApprovalFallsBack(t *testing.T) {
	msg := func(payload any) *a2a.Message {
		m := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("x"))
		m.Metadata = map[string]any{HITLExtensionURI: payload}
		return m
	}
	for name, m := range map[string]*a2a.Message{
		"no message":    nil,
		"no metadata":   a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("x")),
		"ask user":      msg(map[string]any{"type": "ask_user_request", "id": "q"}),
		"no tools":      msg(map[string]any{"type": "tool_approval_request", "tools": []any{}}),
		"tool no id":    msg(map[string]any{"type": "tool_approval_request", "tools": []any{map[string]any{"name": "x"}}}),
		"wrong payload": msg("nope"),
	} {
		if got := parseApproval(m); got != nil {
			t.Errorf("%s: want nil, got %#v", name, got)
		}
	}
	nested := parseApproval(msg(map[string]any{
		"type":   "tool_approval_request",
		"tools":  []any{map[string]any{"id": "parent", "name": "call_subagent"}},
		"nested": map[string]any{"subagent_name": "k8s", "tools": []any{map[string]any{"id": "child", "name": "k8s_scale"}}},
	}))
	if nested == nil || nested.Subagent != "k8s" || len(nested.Tools) != 1 || nested.Tools[0].ID != "child" {
		t.Errorf("nested = %#v", nested)
	}
}

func TestRespondNeedsDecisions(t *testing.T) {
	if _, err := (&Client{}).Respond(context.Background(), Response{Agent: "a", TaskID: "t"}); err == nil {
		t.Error("want an error without decisions")
	}
}

func TestSendHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer srv.Close()
	_, err := (&Client{GatewayURL: srv.URL}).Send(context.Background(), Request{Namespace: "a", Agent: "b", Text: "x"})
	if err == nil {
		t.Fatal("expected an error")
	}
}

// The Claude and Codex harnesses stream one answer as many small text parts.
func TestSummariseJoinsStreamedParts(t *testing.T) {
	task := &a2a.Task{Artifacts: []*a2a.Artifact{
		{Parts: a2a.ContentParts{a2a.NewTextPart("Hel"), a2a.NewTextPart("lo,\n"), a2a.NewTextPart(" "), a2a.NewTextPart("world")}},
		{Parts: a2a.ContentParts{}},
		{Parts: a2a.ContentParts{a2a.NewTextPart("second artifact")}},
	}}
	if got, want := summarise(task).Text, "Hello,\n world\nsecond artifact"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

func invokeParts(callID, agent, state, taskID, ctxID string) a2a.ContentParts {
	args := map[string]any{"message": "do it"}
	if agent != "" {
		args["agent"] = map[string]any{"namespace": "kagent", "name": agent}
	} else {
		args["session_id"] = ctxID
	}
	return a2a.ContentParts{
		a2a.NewDataPart(map[string]any{"id": callID, "name": "invoke_agent", "args": args}),
		a2a.NewDataPart(map[string]any{"id": callID, "name": "invoke_agent", "response": map[string]any{
			"output": map[string]any{"state": state, "task_id": taskID, "context_id": ctxID, "session_id": ctxID}}}),
	}
}

func TestSummariseFindsPausedHandoffs(t *testing.T) {
	const paused, done = "TASK_STATE_INPUT_REQUIRED", "TASK_STATE_COMPLETED"
	task := &a2a.Task{Status: a2a.TaskStatus{State: a2a.TaskStateCompleted}, Artifacts: []*a2a.Artifact{
		{Parts: invokeParts("c1", "coder", paused, "t1", "s1")},
		{Parts: invokeParts("c2", "hello", done, "t2", "s2")},
		// Another tool with the same shape is not a handoff.
		{Parts: a2a.ContentParts{a2a.NewDataPart(map[string]any{"id": "c3", "name": "get_session", "response": map[string]any{
			"output": map[string]any{"state": paused, "task_id": "t3", "context_id": "s3"}}})}},
		{Parts: invokeParts("c4", "", paused, "t4", "s4")},
		{Parts: a2a.ContentParts{a2a.NewTextPart("coder is waiting")}},
	}}
	got := summarise(task).Paused
	want := []Handoff{
		{Namespace: "kagent", Agent: "coder", TaskID: "t1", ContextID: "s1"},
		{TaskID: "t4", ContextID: "s4"},
	}
	if len(got) != len(want) {
		t.Fatalf("paused = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("paused[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	// A Session that paused and then finished in the same run is not paused.
	task.Artifacts = []*a2a.Artifact{
		{Parts: invokeParts("c1", "coder", paused, "t1", "s1")},
		{Parts: invokeParts("c2", "", done, "t1b", "s1")},
	}
	if got := summarise(task).Paused; got != nil {
		t.Errorf("paused = %+v, want none", got)
	}
}
