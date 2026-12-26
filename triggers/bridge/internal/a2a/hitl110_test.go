package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// The payloads below are what kagent v1.1.0's AttachHITL puts in a paused
// task's status message: the structs of go/api/a2a/hitl.go, marshalled with
// their tags (call_id and args have no omitempty, choices and multiple
// neither). The 1.0.2 payloads are the same structs without URL elicitation,
// which is all that 1.1.0 added to that file.
const (
	approval102 = `{"type":"tool_approval_request","hint":"Allow these calls?","tools":[
		{"id":"one","call_id":"call-1","name":"deploy","args":{"env":"prod"}},
		{"id":"two","call_id":"","name":"create_issue","args":null}]}`
	approval110 = `{"type":"tool_approval_request","hint":"Allow these calls?","tools":[
		{"id":"one","call_id":"call-1","name":"deploy","args":{"env":"prod"}},
		{"id":"two","call_id":"","name":"create_issue","args":null,"url_elicitation":{
			"type":"url_elicitation_request","id":"two","server":"github","message":"Sign in to github",
			"url":"https://gateway.example/oauth/proxy/start?s=1","elicitation_id":"e1"}}]}`
	question102 = `{"type":"ask_user_request","id":"question-1","questions":[
		{"question":"Which namespace?","choices":null,"multiple":false},
		{"question":"Which clusters?","choices":["dev","prod"],"multiple":true}]}`
	question110 = question102
	// elicitation110 is the auth-required pause on one sign-in link, from
	// kagent's docs/architecture/human-in-the-loop.md.
	elicitation110 = `{"type":"url_elicitation_request","id":"tool-1","server":"github",
		"message":"Sign in to github","url":"https://gateway.example/oauth/start?s=1","elicitation_id":"e1"}`
)

// hitlMessage is a status message carrying payload, as AttachHITL builds it.
func hitlMessage(t *testing.T, text, payload string) *a2a.Message {
	t.Helper()
	var raw map[string]any
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		t.Fatal(err)
	}
	m := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart(text))
	m.Extensions = []string{HITLExtensionURI}
	m.Metadata = map[string]any{HITLExtensionURI: raw}
	return m
}

func TestKagent110PayloadsParseAsBefore(t *testing.T) {
	old := parseApproval(hitlMessage(t, "x", approval102))
	cur := parseApproval(hitlMessage(t, "x", approval110))
	if old == nil || cur == nil {
		t.Fatalf("approvals = %#v, %#v", old, cur)
	}
	if cur.Tools[1].ID != "two" || cur.Tools[1].URLElicitation == nil {
		t.Fatalf("the call that waits on a link keeps its id and link: %#v", cur.Tools[1])
	}
	link := *cur.Tools[1].URLElicitation
	if link != (Elicitation{ID: "two", Server: "github", Message: "Sign in to github", URL: "https://gateway.example/oauth/proxy/start?s=1"}) {
		t.Errorf("link = %#v", link)
	}
	cur.Tools[1].URLElicitation = nil
	if !reflect.DeepEqual(old, cur) {
		t.Errorf("1.1.0 approval differs from 1.0.2 beyond the link:\n%#v\n%#v", old, cur)
	}

	q1, q2 := parseQuestion(hitlMessage(t, "x", question102)), parseQuestion(hitlMessage(t, "x", question110))
	if q1 == nil || !reflect.DeepEqual(q1, q2) || len(q1.Items) != 2 || !q1.Items[1].Multiple {
		t.Errorf("questions = %#v, %#v", q1, q2)
	}
}

func TestUnsafeLinkOnAToolIsDropped(t *testing.T) {
	payload := strings.Replace(approval110, "https://gateway.example", "http://gateway.example", 1)
	ap := parseApproval(hitlMessage(t, "x", payload))
	if ap == nil || len(ap.Tools) != 2 || ap.Tools[1].ID != "two" {
		t.Fatalf("the call must still be listed for a decision: %#v", ap)
	}
	if ap.Tools[1].URLElicitation != nil {
		t.Errorf("an http link to another host must not be shown: %#v", ap.Tools[1].URLElicitation)
	}
}

func authRequired(m *a2a.Message) *a2a.Task {
	return &a2a.Task{ID: "t", ContextID: "c", Status: a2a.TaskStatus{State: a2a.TaskStateAuthRequired, Message: m}}
}

func TestAuthRequiredElicitation(t *testing.T) {
	res := summarise(authRequired(hitlMessage(t, "github asks: Sign in to github https://gateway.example/oauth/start?s=1", elicitation110)))
	want := &Elicitation{ID: "tool-1", Server: "github", Message: "Sign in to github", URL: "https://gateway.example/oauth/start?s=1"}
	if !reflect.DeepEqual(res.Elicitation, want) {
		t.Errorf("elicitation = %#v", res.Elicitation)
	}
	if res.Approval != nil || res.Question != nil {
		t.Errorf("an auth-required pause is neither an approval nor a question: %#v", res)
	}

	for name, u := range map[string]string{
		"http to another host": "http://example.com/oauth/start",
		"user info":            "https://github.com@evil.example/s",
		"javascript":           "javascript:alert(1)",
		"no url":               "",
	} {
		payload := strings.Replace(elicitation110, "https://gateway.example/oauth/start?s=1", u, 1)
		if got := summarise(authRequired(hitlMessage(t, "x", payload))).Elicitation; got != nil {
			t.Errorf("%s: want no link, got %#v", name, got)
		}
	}
	// The same payload on an input-required task is not read as a sign-in.
	in := authRequired(hitlMessage(t, "x", elicitation110))
	in.Status.State = a2a.TaskStateInputRequired
	if got := summarise(in).Elicitation; got != nil {
		t.Errorf("input-required: %#v", got)
	}
}

// The auth-required state and its payload survive the JSON-RPC round trip.
type signInAgent struct{ a2asrv.RequestHandler }

func (signInAgent) SendMessage(context.Context, *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	var raw map[string]any
	_ = json.Unmarshal([]byte(elicitation110), &raw)
	m := a2a.NewMessage(a2a.MessageRoleAgent, a2a.NewTextPart("github asks: Sign in to github"))
	m.Extensions = []string{HITLExtensionURI}
	m.Metadata = map[string]any{HITLExtensionURI: raw}
	return authRequired(m), nil
}

func TestAuthRequiredRoundTrip(t *testing.T) {
	srv := httptest.NewServer(a2asrv.NewJSONRPCHandler(signInAgent{}))
	defer srv.Close()
	res, err := (&Client{GatewayURL: srv.URL}).Send(context.Background(), Request{Namespace: "kagent", Agent: "a", Text: "list my issues", Wait: true, HITL: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != string(a2a.TaskStateAuthRequired) || res.Elicitation == nil || res.Elicitation.Server != "github" {
		t.Errorf("result = %#v", res)
	}
}

// The cases of kagent v1.1.0's TestValidateElicitationURL.
func TestValidElicitationURLMatchesKagent(t *testing.T) {
	for _, test := range []struct {
		url   string
		valid bool
	}{
		{"https://gateway.example/oauth/proxy/start?s=1", true},
		{"http://localhost:8080/callback", true},
		{"http://127.0.0.1/callback", true},
		{"http://[::1]/callback", true},
		{"http://gateway.example/s", false},
		{"javascript:alert(1)", false},
		{"data:text/html,hi", false},
		{"https://github.com@evil.example/s", false},
		{"https:///no-host", false},
		{"https://:443/continue", false},
		{"", false},
	} {
		if err := validElicitationURL(test.url); (err == nil) != test.valid {
			t.Errorf("validElicitationURL(%q) = %v, want valid %v", test.url, err, test.valid)
		}
	}
}

// replayWaitBody is kagent 1.1.0's answer to a blocking SendMessage that
// repeats an accepted messageId whose run has not settled after 30 seconds
// (a2agateway TestBlockingReplayWireError; docs/architecture/a2a-gateway.md).
const replayWaitBody = `{"jsonrpc":"2.0","id":"retry","error":{"code":-32603,
	"message":"message was accepted but the blocking replay wait expired; check the task for its result",
	"data":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INTERNAL_ERROR","domain":"a2a-protocol.org",
	"metadata":{"reason":"KAGENT_REPLAY_WAIT_EXPIRED","taskId":"accepted-task","timestamp":"2026-12-20T10:00:00Z"}}]}}`

func rawServer(body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
}

func TestReplayWaitExpired(t *testing.T) {
	srv := rawServer(replayWaitBody)
	defer srv.Close()
	_, err := (&Client{GatewayURL: srv.URL}).Send(context.Background(), Request{Namespace: "kagent", Agent: "k8s-triage", MessageID: "hook-1", Text: "x", Wait: true})
	if !IsReplayWaitExpired(err) {
		t.Fatalf("want a replay-wait error, got %v", err)
	}
	if got := ReplayTaskID(err); got != "accepted-task" {
		t.Errorf("task id = %q", got)
	}
	if IsNotAccepted(err) {
		t.Error("a replay wait is not a refusal: the message was accepted")
	}
	// Wrapped by a caller, it is still recognised.
	if wrapped := errors.Join(errors.New("dispatch"), err); !IsReplayWaitExpired(wrapped) || ReplayTaskID(wrapped) != "accepted-task" {
		t.Errorf("wrapped: %v", wrapped)
	}
	if IsReplayWaitExpired(errors.New("a2a x: rpc error -32603: boom")) || IsReplayWaitExpired(nil) || ReplayTaskID(errors.New("x")) != "" {
		t.Error("only kagent's reason counts")
	}
}

// failingAgent answers every send with err, through the same a2a-go handler
// kagent's gateway uses, so the error details are encoded as they are there.
type failingAgent struct {
	a2asrv.RequestHandler
	err error
}

func (f failingAgent) SendMessage(context.Context, *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	return nil, f.err
}

func TestKagentErrorReasons(t *testing.T) {
	send := func(err error) error {
		srv := httptest.NewServer(a2asrv.NewJSONRPCHandler(failingAgent{err: err}))
		defer srv.Close()
		_, got := (&Client{GatewayURL: srv.URL}).Send(context.Background(), Request{Namespace: "kagent", Agent: "a", Text: "x", Wait: true})
		return got
	}
	// kagent 1.1.0, go/core/internal/a2agateway/interactions.go.
	replay := send(a2a.NewError(a2a.ErrInternalError, "message was accepted but the blocking replay wait expired; check the task for its result").
		WithErrorInfoMeta(map[string]string{"reason": "KAGENT_REPLAY_WAIT_EXPIRED", "taskId": "task-7"}))
	if !IsReplayWaitExpired(replay) || ReplayTaskID(replay) != "task-7" {
		t.Errorf("replay wait: %v", replay)
	}
	var rpc *RPCError
	if !errors.As(replay, &rpc) || rpc.Code != -32603 {
		t.Errorf("want a typed -32603, got %#v", replay)
	}
	// kagent 1.1.0, go/core/internal/service/session/interactions.go: both a
	// busy Session and a runtime that recovers from a crash.
	for _, meta := range []map[string]string{
		{"reason": "KAGENT_SEND_NOT_ACCEPTED", "retryAfterMs": "100"},
		{"reason": "KAGENT_SEND_NOT_ACCEPTED", "state": "RECOVERING", "retryAfterMs": "1000"},
	} {
		busy := send(a2a.NewError(a2a.ErrUnsupportedOperation, "input was not accepted; retry after the session becomes available").WithErrorInfoMeta(meta))
		if !IsNotAccepted(busy) || IsReplayWaitExpired(busy) {
			t.Errorf("not accepted (%v): %v", meta, busy)
		}
	}
	if other := send(errors.New("boom")); IsReplayWaitExpired(other) || IsNotAccepted(other) || ReplayTaskID(other) != "" {
		t.Errorf("other: %v", other)
	}
}
