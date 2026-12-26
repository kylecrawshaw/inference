package slackbot

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	a2atypes "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

type posted struct {
	channel, thread, text, as string
	blocks                    []slack.Block
}

type fakeSlack struct {
	mu         sync.Mutex
	replies    []posted
	updates    []posted
	ephemerals []posted // as holds the user who saw it
	reactions  []string
	titles     []string
	statuses   []string
	loading    [][]string
	turns      map[string]Turn // Turn tags by channel/thread, as Slack metadata
	lookups    int
	streams    []string
	deleted    []string
	groups     map[string][]string
	views      []slack.ModalViewRequest
	uploads    []posted // as holds the file name
}

func (f *fakeSlack) Reply(_ context.Context, channel, threadTS, text, as string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies = append(f.replies, posted{channel: channel, thread: threadTS, text: text, as: as})
	return nil
}

func (f *fakeSlack) ReplyTurn(_ context.Context, channel, threadTS, text, as string, turn Turn) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies = append(f.replies, posted{channel: channel, thread: threadTS, text: text, as: as})
	if f.turns == nil {
		f.turns = map[string]Turn{}
	}
	f.turns[channel+"/"+threadTS] = turn
	return nil
}

func (f *fakeSlack) ThreadTurn(_ context.Context, channel, threadTS string) (Turn, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	t, ok := f.turns[channel+"/"+threadTS]
	return t, ok, nil
}

func (f *fakeSlack) StartStream(_ context.Context, channel, threadTS, recipient string, chunks []slack.StreamChunk) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streams = append(f.streams, "start "+channel+"/"+threadTS+" for "+recipient+chunkText(chunks))
	return "s.1", nil
}

func (f *fakeSlack) AppendStream(_ context.Context, channel, ts string, chunks []slack.StreamChunk) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streams = append(f.streams, "append "+ts+chunkText(chunks))
	return nil
}

func (f *fakeSlack) StopStream(_ context.Context, channel, ts string, chunks []slack.StreamChunk) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streams = append(f.streams, "stop "+ts+chunkText(chunks))
	return nil
}

func (f *fakeSlack) DeleteMessage(_ context.Context, channel, ts string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, channel+"/"+ts)
	return nil
}

func (f *fakeSlack) PostTurn(_ context.Context, channel, text string, turn Turn) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies = append(f.replies, posted{channel: channel, text: text})
	if f.turns == nil {
		f.turns = map[string]Turn{}
	}
	f.turns[channel+"/77.7"] = turn
	return "77.7", nil
}

func (f *fakeSlack) UploadFile(_ context.Context, channel, threadTS, name string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploads = append(f.uploads, posted{channel: channel, thread: threadTS, text: string(data), as: name})
	return nil
}

func (f *fakeSlack) Download(_ context.Context, url string, limit int) ([]byte, error) {
	return []byte("contents of " + url), nil
}

func (f *fakeSlack) GroupMembers(_ context.Context, group string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.groups[group], nil
}

func (f *fakeSlack) OpenView(_ context.Context, triggerID string, view slack.ModalViewRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.views = append(f.views, view)
	return nil
}

// actionsOf returns the buttons of a message's actions block.
func actionsOf(t *testing.T, blocks []slack.Block) []slack.BlockElement {
	t.Helper()
	for _, b := range blocks {
		if a, ok := b.(*slack.ActionBlock); ok {
			return a.Elements.ElementSet
		}
	}
	t.Fatalf("no actions block in %#v", blocks)
	return nil
}

func chunkText(chunks []slack.StreamChunk) string {
	out := ""
	for _, c := range chunks {
		if t, ok := c.(slack.TaskUpdateChunk); ok {
			out += " [" + t.Title + ":" + string(t.Status) + "]"
		}
	}
	return out
}

func (f *fakeSlack) SetTitle(_ context.Context, channel, threadTS, title string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.titles = append(f.titles, channel+"/"+threadTS+" "+title)
	return nil
}

func (f *fakeSlack) SetStatus(_ context.Context, channel, threadTS, status string, loading []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = append(f.statuses, channel+"/"+threadTS+" "+status)
	f.loading = append(f.loading, loading)
	return nil
}

func (f *fakeSlack) React(_ context.Context, _, _, emoji string, add bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	sign := "-"
	if add {
		sign = "+"
	}
	f.reactions = append(f.reactions, sign+emoji)
	return nil
}

// fakeKagent is an A2A server built on the same a2a-go handler kagent uses.
// A message without a contextId starts a new "session"; one with a contextId
// must match a session it created.
type fakeKagent struct {
	a2asrv.RequestHandler
	mu       sync.Mutex
	calls    []*a2atypes.SendMessageRequest
	paths    []string
	users    []string
	sessions int
	state    a2atypes.TaskState
	// approval, when set, is the HITL payload of an input-required pause.
	approval map[string]any
	// child, when set, is a task on another Agent that the answering agent
	// started with invoke_agent and that waits for approval.
	child *a2atypes.Task
	// paused is the last task that came back input-required, served by
	// GetTask until a decision or answer continues it.
	paused *a2atypes.Task
	// stream, when set, serves requests instead (streaming and cancel).
	stream a2asrv.RequestHandler
	url    string
}

// GetTask serves the handed-off task.
func (f *fakeKagent) GetTask(_ context.Context, req *a2atypes.GetTaskRequest) (*a2atypes.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paused != nil && req.ID == f.paused.ID {
		return f.paused, nil
	}
	if f.child == nil || req.ID != f.child.ID {
		return nil, a2atypes.ErrTaskNotFound
	}
	return f.child, nil
}

func (f *fakeKagent) SendMessage(_ context.Context, req *a2atypes.SendMessageRequest) (a2atypes.SendMessageResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	if req.Message.TaskID != "" { // a decision on a paused task
		if f.paused != nil && f.paused.ID == req.Message.TaskID {
			f.paused = nil
		}
		if f.child != nil && f.child.ID == req.Message.TaskID {
			f.child = nil
		}
		return &a2atypes.Task{ID: req.Message.TaskID, ContextID: req.Message.ContextID, Status: a2atypes.TaskStatus{State: a2atypes.TaskStateCompleted},
			Artifacts: []*a2atypes.Artifact{{Parts: a2atypes.ContentParts{a2atypes.NewTextPart("resumed")}}}}, nil
	}
	if (f.state == a2atypes.TaskStateInputRequired || f.state == a2atypes.TaskStateAuthRequired) && f.approval != nil {
		status := a2atypes.NewMessage(a2atypes.MessageRoleAgent, a2atypes.NewTextPart("Allow these calls?"))
		status.Extensions = []string{a2a.HITLExtensionURI}
		status.Metadata = map[string]any{a2a.HITLExtensionURI: f.approval}
		f.paused = &a2atypes.Task{ID: "t", ContextID: "ctx-1", Status: a2atypes.TaskStatus{State: f.state, Message: status}}
		return f.paused, nil
	}
	ctxID := req.Message.ContextID
	if ctxID == "" {
		f.sessions++
		ctxID = "ctx-" + string(rune('0'+f.sessions))
	}
	state := f.state
	if state == "" {
		state = a2atypes.TaskStateCompleted
	}
	text := ""
	for _, p := range req.Message.Parts {
		if t, ok := p.Content.(a2atypes.Text); ok {
			text += string(t)
		}
	}
	arts := []*a2atypes.Artifact{{Parts: a2atypes.ContentParts{a2atypes.NewTextPart("**Answer** to: " + text)}}}
	switch {
	case strings.HasPrefix(text, "LONGREPORT"):
		arts[0].Parts = append(arts[0].Parts, a2atypes.NewTextPart("\n\n"+strings.Repeat("A paragraph of the answer.\n\n", 600)))
	case strings.HasPrefix(text, "FILESPLEASE"):
		img := a2atypes.NewRawPart([]byte("PNG"))
		img.Filename, img.MediaType = "header.png", "image/png"
		arts = append(arts, &a2atypes.Artifact{Parts: a2atypes.ContentParts{img, a2atypes.NewFileURLPart("https://example.com/report.pdf", "application/pdf")}})
	}
	if f.child != nil {
		arts = append([]*a2atypes.Artifact{{Parts: a2atypes.ContentParts{
			a2atypes.NewDataPart(map[string]any{"id": "call-1", "name": "invoke_agent",
				"args": map[string]any{"agent": map[string]any{"namespace": "kagent", "name": "coder"}, "message": text}}),
			a2atypes.NewDataPart(map[string]any{"id": "call-1", "name": "invoke_agent", "response": map[string]any{"output": map[string]any{
				"state": string(f.child.Status.State), "task_id": string(f.child.ID), "context_id": f.child.ContextID, "session_id": f.child.ContextID}}}),
		}}}, arts...)
	}
	return &a2atypes.Task{ID: "t", ContextID: ctxID, Status: a2atypes.TaskStatus{State: state}, Artifacts: arts}, nil
}

func setup(t *testing.T) (*Handler, *fakeSlack, *fakeKagent) {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "slack", "deploy", "slack.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("triggers/slack/deploy/slack.yaml: %v", err)
	}
	cfg.Channels = map[string]string{"CHR": "kagent/people-ops"}
	fk := &fakeKagent{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fk.mu.Lock()
		fk.paths = append(fk.paths, r.URL.Path)
		fk.users = append(fk.users, r.Header.Get("X-User-Id"))
		var handler a2asrv.RequestHandler = fk
		if fk.stream != nil {
			handler = fk.stream
		}
		fk.mu.Unlock()
		a2asrv.NewJSONRPCHandler(handler).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	fk.url = srv.URL
	fs := &fakeSlack{}
	h := &Handler{
		Config:    cfg,
		Slack:     fs,
		BotUserID: "UBOT",
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Respond: func(ctx context.Context, userID string, req a2a.Response) (*a2a.Result, error) {
			return (&a2a.Client{GatewayURL: srv.URL, UserID: userID}).Respond(ctx, req)
		},
		Send: func(ctx context.Context, userID string, req a2a.Request) (*a2a.Result, error) {
			return (&a2a.Client{GatewayURL: srv.URL, UserID: userID}).Send(ctx, req)
		},
		Task: func(ctx context.Context, userID, namespace, agent, taskID string) (*a2a.Result, error) {
			return (&a2a.Client{GatewayURL: srv.URL, UserID: userID}).Task(ctx, namespace, agent, taskID)
		},
		Answer: func(ctx context.Context, userID string, req a2a.Answer) (*a2a.Result, error) {
			return (&a2a.Client{GatewayURL: srv.URL, UserID: userID}).Answer(ctx, req)
		},
	}
	return h, fs, fk
}

func TestMentionRoutesToConciergeAndThreadContinues(t *testing.T) {
	h, fs, fk := setup(t)
	ctx := context.Background()

	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> how many PTO days carry over?", TS: "100.1", Mention: true})
	// Slack also sends the same channel @mention as a message event: ignored.
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> how many PTO days carry over?", TS: "100.1"})
	// A follow-up in the thread, without a mention, continues the Session.
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "and for new hires?", TS: "100.2", ThreadTS: "100.1"})
	// A message in another channel thread the bot never joined is ignored.
	h.Handle(ctx, Inbound{Channel: "COTHER", User: "U1", Text: "unrelated chatter", TS: "5.1", ThreadTS: "5.0"})

	if len(fk.calls) != 2 {
		t.Fatalf("kagent calls = %d, want 2", len(fk.calls))
	}
	if fk.paths[0] != "/agents/kagent/concierge" || fk.paths[1] != "/agents/kagent/concierge" {
		t.Errorf("paths = %v", fk.paths)
	}
	first, second := fk.calls[0].Message, fk.calls[1].Message
	if first.ContextID != "" || second.ContextID != "ctx-1" {
		t.Errorf("context ids = %q, %q; want a new session then ctx-1", first.ContextID, second.ContextID)
	}
	if got := first.Parts[0].Content; got != a2atypes.Text("how many PTO days carry over?") {
		t.Errorf("mention not stripped: %q", got)
	}
	if fk.calls[0].Config == nil || fk.calls[0].Config.ReturnImmediately {
		t.Errorf("slack calls should wait for the answer")
	}
	if fk.users[0] != "admin@kagent.dev" {
		t.Errorf("user = %q", fk.users[0])
	}
	if len(fs.replies) != 2 || fs.replies[0].thread != "100.1" || fs.replies[1].thread != "100.1" {
		t.Fatalf("replies = %+v", fs.replies)
	}
	if !strings.HasPrefix(fs.replies[0].text, "*Answer* to:") || !strings.HasSuffix(fs.replies[0].text, "_— concierge_") {
		t.Errorf("reply not converted to mrkdwn / signed: %q", fs.replies[0].text)
	}
	if fs.replies[0].as != "concierge" {
		t.Errorf("reply posted as %q, want the agent's name", fs.replies[0].as)
	}
	if len(fs.titles) != 0 {
		t.Errorf("channel threads have no title, got %v", fs.titles)
	}
	// Channel threads show the working status too, set then cleared per call.
	wantCh := []string{"CGEN/100.1 is working on it...", "CGEN/100.1 ", "CGEN/100.1 is working on it...", "CGEN/100.1 "}
	if strings.Join(fs.statuses, "|") != strings.Join(wantCh, "|") {
		t.Errorf("statuses = %q, want %q", fs.statuses, wantCh)
	}
	if len(fs.loading[0]) == 0 || !strings.Contains(fs.loading[0][0], "concierge") {
		t.Errorf("loading lines should name the agent: %q", fs.loading[0])
	}
	if strings.Join(fs.reactions[:3], ",") != "+eyes,-eyes,+white_check_mark" {
		t.Errorf("reactions = %v", fs.reactions)
	}
}

// Slack sends a channel @mention as an app_mention event and a message event,
// in no fixed order. The message event is ignored, and must not stop the
// app_mention that follows it from being answered.
func TestMentionAnsweredWhenMessageEventArrivesFirst(t *testing.T) {
	h, fs, fk := setup(t)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> hotel limit?", TS: "7.1"})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> hotel limit?", TS: "7.1", Mention: true})
	// A redelivery of the app_mention is still answered only once.
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> hotel limit?", TS: "7.1", Mention: true})
	if len(fk.calls) != 1 || len(fs.replies) != 1 {
		t.Fatalf("kagent calls = %d, replies = %d; want 1 and 1", len(fk.calls), len(fs.replies))
	}
}

func TestDMThreadIsTitledWithItsAgent(t *testing.T) {
	h, fs, _ := setup(t)
	ctx := context.Background()
	dm := func(text, ts string) {
		h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "U2", Text: text, TS: ts, ThreadTS: "1.0"})
	}
	dm("how many PTO days   carry over?", "1.1")
	dm("and for new hires?", "1.2") // same agent: the title stays
	dm("finance: "+strings.Repeat("long question ", 10), "1.3")
	dm("help", "1.4") // answered by the bot itself

	want := []string{
		"D1/1.0 concierge: how many PTO days carry over?",
		"D1/1.0 finance-ops: long question long question long question long question lon…",
	}
	if strings.Join(fs.titles, "|") != strings.Join(want, "|") {
		t.Errorf("titles = %q\n   want %q", fs.titles, want)
	}
	// Three agent calls, each set then cleared; "help" never reaches an agent.
	wantStatus := []string{"D1/1.0 is working on it...", "D1/1.0 "}
	if len(fs.statuses) != 6 || strings.Join(fs.statuses[:2], "|") != strings.Join(wantStatus, "|") {
		t.Errorf("statuses = %q, want 3 pairs of %q", fs.statuses, wantStatus)
	}
	as := []string{}
	for _, r := range fs.replies {
		as = append(as, r.as)
	}
	if strings.Join(as, ",") != "concierge,concierge,finance-ops," {
		t.Errorf("replies posted as %q", as)
	}
}

func TestAliasChannelAndDMRouting(t *testing.T) {
	h, _, fk := setup(t)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "U2", Text: "finance: hotel limit in NYC?", TS: "1.1"})
	h.Handle(ctx, Inbound{Channel: "CHR", User: "U2", Text: "<@UBOT> parental leave length?", TS: "2.1", Mention: true})
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "U2", Text: "ratio: 3:1 is fine", TS: "3.1"})
	want := []string{"/agents/kagent/finance-ops", "/agents/kagent/people-ops", "/agents/kagent/concierge"}
	if strings.Join(fk.paths, ",") != strings.Join(want, ",") {
		t.Errorf("paths = %v, want %v", fk.paths, want)
	}
	if got := fk.calls[0].Message.Parts[0].Content; got != a2atypes.Text("hotel limit in NYC?") {
		t.Errorf("alias prefix not stripped: %q", got)
	}
	if got := fk.calls[2].Message.Parts[0].Content; got != a2atypes.Text("ratio: 3:1 is fine") {
		t.Errorf("non-alias colon should be kept: %q", got)
	}
}

func TestApprovalHelpAndPerUser(t *testing.T) {
	h, fs, fk := setup(t)
	ctx := context.Background()
	fk.state = a2atypes.TaskStateInputRequired
	h.Config.UserIDMode = "perSlackUser"
	h.Handle(ctx, Inbound{Channel: "D9", ChannelType: "im", User: "U9", Text: "k8s: restart the flaky api", TS: "9.1"})
	if !strings.Contains(fs.replies[0].text, "waiting for your input. You can answer it in the kagent UI: http://localhost:8082") {
		t.Errorf("approval note missing: %q", fs.replies[0].text)
	}
	if fk.users[0] != "slack:U9" {
		t.Errorf("user = %q", fk.users[0])
	}
	h.Handle(ctx, Inbound{Channel: "D9", ChannelType: "im", User: "U9", Text: "help", TS: "9.2"})
	if len(fk.calls) != 1 || !strings.Contains(fs.replies[1].text, "`finance:` → kagent/finance-ops") {
		t.Errorf("help reply = %q (calls %d)", fs.replies[1].text, len(fk.calls))
	}
}

func TestConfigValidation(t *testing.T) {
	for name, bad := range map[string]string{
		"no default":   "aliases: {a: kagent/x}\n",
		"bad ref":      "defaultAgent: concierge\n",
		"bad alias":    "defaultAgent: kagent/x\naliases: {a: nope}\n",
		"bad mode":     "defaultAgent: kagent/x\nuserIDMode: everyone\n",
		"unknown key":  "defaultAgent: kagent/x\ndefualtAgent: y\n",
		"bad duration": "defaultAgent: kagent/x\nthreadTTL: forever\n",
	} {
		if _, err := ParseConfig([]byte(bad)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if got := toMrkdwn("## Title\nSee [the policy](https://acme.example/pto) and **this**"); got != "*Title*\nSee <https://acme.example/pto|the policy> and *this*" {
		t.Errorf("toMrkdwn = %q", got)
	}
}

func (f *fakeSlack) ReplyBlocks(_ context.Context, channel, threadTS, text, as string, blocks []slack.Block) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies = append(f.replies, posted{channel, threadTS, text, as, blocks})
	return "9.2", nil
}

func (f *fakeSlack) Ephemeral(_ context.Context, channel, user, threadTS, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ephemerals = append(f.ephemerals, posted{channel: channel, thread: threadTS, text: text, as: user})
	return nil
}

func (f *fakeSlack) UpdateMessage(_ context.Context, channel, ts, text string, blocks []slack.Block) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, posted{channel: channel, thread: ts, text: text, blocks: blocks})
	return nil
}

// approvalPayload is a tool_approval_request for tools no code here knows about.
func approvalPayload() map[string]any {
	return map[string]any{
		"type": "tool_approval_request",
		"hint": "Allow these calls?",
		"tools": []any{
			map[string]any{"id": "tool-1", "name": "refund_create", "args": map[string]any{"amount": 500, "note": "<!channel>"}},
			map[string]any{"id": "tool-2", "name": "mystery_server_tool"},
		},
	}
}

func pausedRun(t *testing.T) (*Handler, *fakeSlack, *fakeKagent, Action) {
	t.Helper()
	h, fs, fk := setup(t)
	fk.state = a2atypes.TaskStateInputRequired
	fk.approval = approvalPayload()
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "finance: refund order 7", TS: "9.1"})
	if len(fs.replies) != 1 || len(fs.replies[0].blocks) == 0 {
		t.Fatalf("want one message with blocks, got %+v", fs.replies)
	}
	approve := actionsOf(t, fs.replies[0].blocks)[0].(*slack.ButtonBlockElement)
	return h, fs, fk, Action{Channel: "D9", MessageTS: "9.2", ThreadTS: "9.1", User: "UREQ", ActionID: ActionApprove, Value: approve.Value}
}

func TestApprovalButtonsListEveryPendingCall(t *testing.T) {
	_, fs, _, _ := pausedRun(t)
	text := fs.replies[0].text
	for _, want := range []string{"*Approval needed*", "Allow these calls?", "`refund_create`", "`mystery_server_tool`", "&lt;!channel&gt;"} {
		if !strings.Contains(text, want) {
			t.Errorf("approval text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "<!channel>") {
		t.Errorf("tool arguments must not reach Slack as markup:\n%s", text)
	}
	if fs.replies[0].as != "finance-ops" {
		t.Errorf("posted as %q", fs.replies[0].as)
	}
}

func TestApproveResumesTheSameTask(t *testing.T) {
	h, fs, fk, act := pausedRun(t)
	h.HandleAction(context.Background(), act)

	last := fk.calls[len(fk.calls)-1].Message
	if last.TaskID != "t" || last.ContextID != "ctx-1" {
		t.Errorf("decision must continue the task: %q/%q", last.TaskID, last.ContextID)
	}
	payload, _ := last.Metadata[a2a.HITLExtensionURI].(map[string]any)
	approvals, _ := payload["approvals"].([]any)
	if payload["type"] != "tool_approval_response" || len(approvals) != 2 {
		t.Fatalf("payload = %#v", payload)
	}
	for i, id := range []string{"tool-1", "tool-2"} {
		a := approvals[i].(map[string]any)
		if a["id"] != id || a["approved"] != true {
			t.Errorf("approval %d = %#v", i, a)
		}
	}
	if len(fs.updates) != 1 || !strings.Contains(fs.updates[0].text, "Approved by <@UREQ>") || len(fs.updates[0].blocks) != 1 {
		t.Errorf("buttons should be replaced by the verdict: %+v", fs.updates)
	}
	if got := fs.replies[len(fs.replies)-1].text; !strings.HasPrefix(got, "resumed") {
		t.Errorf("result not posted: %q", got)
	}
	// A second click on the same message does nothing.
	n := len(fk.calls)
	h.HandleAction(context.Background(), act)
	if len(fk.calls) != n {
		t.Errorf("a repeated click sent another decision")
	}
}

func TestRejectCarriesAReason(t *testing.T) {
	h, _, fk, act := pausedRun(t)
	act.ActionID = ActionReject
	h.HandleAction(context.Background(), act)
	payload, _ := fk.calls[len(fk.calls)-1].Message.Metadata[a2a.HITLExtensionURI].(map[string]any)
	a := payload["approvals"].([]any)[0].(map[string]any)
	if a["approved"] != false || a["rejection_reason"] != "Rejected in Slack by UREQ" {
		t.Errorf("rejection = %#v", a)
	}
}

func TestOnlyAllowedUsersDecide(t *testing.T) {
	h, fs, fk, act := pausedRun(t)
	n := len(fk.calls)
	act.User = "UOTHER"
	h.HandleAction(context.Background(), act)
	if len(fk.calls) != n || len(fs.updates) != 0 {
		t.Fatalf("a stranger decided: calls %d updates %d", len(fk.calls)-n, len(fs.updates))
	}
	if len(fs.replies) != 1 || len(fs.ephemerals) != 1 {
		t.Fatalf("the refusal must be ephemeral, not a thread reply: replies %d ephemerals %d", len(fs.replies), len(fs.ephemerals))
	}
	if e := fs.ephemerals[0]; e.as != "UOTHER" || e.channel != "D9" || e.thread != "9.1" || !strings.Contains(e.text, "<@UREQ>") {
		t.Errorf("refusal = %+v", e)
	}
	// The refusal did not use up the click: an approver can still decide.
	h.Config.Approvers = []string{"UOTHER"}
	h.HandleAction(context.Background(), act)
	if len(fk.calls) != n+1 {
		t.Errorf("allow-listed approver could not decide")
	}
}

func TestRequesterCanBeExcluded(t *testing.T) {
	c := &Config{Approvers: []string{"UBOSS"}}
	no := false
	if !c.canApprove("UREQ", "UREQ") || !c.canApprove("UREQ", "UBOSS") || c.canApprove("UREQ", "UX") || c.canApprove("UREQ", "") {
		t.Error("default: requester and approvers only")
	}
	c.RequesterCanApprove = &no
	if c.canApprove("UREQ", "UREQ") || !c.canApprove("UREQ", "UBOSS") {
		t.Error("requesterCanApprove=false: approvers only")
	}
	if _, err := ParseConfig([]byte("defaultAgent: kagent/x\nrequesterCanApprove: false\n")); err == nil {
		t.Error("nobody could approve; want an error")
	}
}

func TestPerUserApprovalRunsAsRequester(t *testing.T) {
	h, _, fk, act := pausedRun(t)
	h.Config.UserIDMode = "perSlackUser"
	h.Config.Approvers = []string{"UBOSS"}
	act.User = "UBOSS"
	h.HandleAction(context.Background(), act)
	if got := fk.users[len(fk.users)-1]; got != "slack:UREQ" {
		t.Errorf("decision ran as %q, want the requester's kagent user", got)
	}
}

func TestUnreadablePauseLinksTheUI(t *testing.T) {
	h, fs, fk := setup(t)
	fk.state = a2atypes.TaskStateInputRequired
	fk.approval = map[string]any{"type": "ask_user_request", "id": "q1"}
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "U9", Text: "k8s: scale it", TS: "9.1"})
	if len(fs.replies[0].blocks) != 0 || !strings.Contains(fs.replies[0].text, "waiting for your input. You can answer it in the kagent UI: http://localhost:8082") {
		t.Errorf("want the UI link, got %+v", fs.replies[0])
	}
}

// pausedChild is a task on kagent/coder that waits for a tool approval.
func pausedChild() *a2atypes.Task {
	status := a2atypes.NewMessage(a2atypes.MessageRoleAgent, a2atypes.NewTextPart("Claude requires approval before calling create_branch."))
	status.Extensions = []string{a2a.HITLExtensionURI}
	status.Metadata = map[string]any{a2a.HITLExtensionURI: map[string]any{
		"type":  "tool_approval_request",
		"tools": []any{map[string]any{"id": "tool-9", "name": "create_branch", "args": map[string]any{"branch": "fix"}}},
	}}
	return &a2atypes.Task{ID: "child-t", ContextID: "child-ctx", Status: a2atypes.TaskStatus{State: a2atypes.TaskStateInputRequired, Message: status}}
}

// The concierge hands work to coder with invoke_agent; coder pauses, and the
// concierge's own run completes. The bot shows coder's approval.
func TestHandedOffRunGetsButtons(t *testing.T) {
	h, fs, fk := setup(t)
	fk.child = pausedChild()
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "add a branch in owner/repo", TS: "9.1"})

	if len(fs.replies) != 1 || len(fs.replies[0].blocks) != 3 { // calls, reason, buttons
		t.Fatalf("want only the approval message, got %+v", fs.replies)
	}
	if fs.replies[0].as != "coder" || !strings.Contains(fs.replies[0].text, "`create_branch`") {
		t.Errorf("approval = %q as %q", fs.replies[0].text, fs.replies[0].as)
	}
	approve := actionsOf(t, fs.replies[0].blocks)[0].(*slack.ButtonBlockElement)
	h.HandleAction(ctx, Action{Channel: "D9", MessageTS: "9.2", ThreadTS: "9.1", User: "UREQ", ActionID: ActionApprove, Value: approve.Value})

	last := fk.calls[len(fk.calls)-1].Message
	if last.TaskID != "child-t" || last.ContextID != "child-ctx" {
		t.Errorf("decision went to %q/%q", last.TaskID, last.ContextID)
	}
	if got := fk.paths[len(fk.paths)-1]; got != "/agents/kagent/coder" {
		t.Errorf("decision posted to %q", got)
	}
	if got := fs.replies[len(fs.replies)-1]; got.as != "coder" || !strings.HasPrefix(got.text, "resumed") {
		t.Errorf("coder's result not posted: %+v", got)
	}

	// The thread still belongs to the concierge and its Session.
	fk.child = nil
	h.Handle(ctx, Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "thanks", TS: "9.3", ThreadTS: "9.1"})
	if got := fk.paths[len(fk.paths)-1]; got != "/agents/kagent/concierge" {
		t.Errorf("follow-up went to %q", got)
	}
	if got := fk.calls[len(fk.calls)-1].Message.ContextID; got != "ctx-1" {
		t.Errorf("follow-up context = %q", got)
	}
}

// Without a way to read the other Agent's task, or when it has been decided
// already, the agent's own reply is posted.
func TestHandedOffRunFallsBackToTheReply(t *testing.T) {
	h, fs, fk := setup(t)
	fk.child = pausedChild()
	h.Task = nil
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "add a branch", TS: "9.1"})
	if len(fs.replies) != 1 || len(fs.replies[0].blocks) != 0 || !strings.Contains(fs.replies[0].text, "Answer") {
		t.Fatalf("want the plain reply, got %+v", fs.replies)
	}

	h, fs, fk = setup(t)
	fk.child = pausedChild()
	h.Task = func(context.Context, string, string, string, string) (*a2a.Result, error) {
		return &a2a.Result{TaskID: "child-t", State: "TASK_STATE_COMPLETED"}, nil
	}
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "add a branch", TS: "9.1"})
	if len(fs.replies) != 0 {
		t.Fatalf("a decided handoff needs no buttons and no stale notice, got %+v", fs.replies)
	}
}

func TestApprovalMessageNamesRequesterAgentToolAndCarriesIDs(t *testing.T) {
	_, fs, _, act := pausedRun(t)
	text := fs.replies[0].text
	for _, want := range []string{"<@UREQ>", "`finance-ops`", "`refund_create`", `"amount":500`} {
		if !strings.Contains(text, want) {
			t.Errorf("approval text lacks %q:\n%s", want, text)
		}
	}
	var p pending
	if err := json.Unmarshal([]byte(act.Value), &p); err != nil {
		t.Fatal(err)
	}
	if p.ContextID != "ctx-1" || p.TaskID != "t" || p.Requester != "UREQ" {
		t.Errorf("button payload = %+v", p)
	}
	// Both buttons carry the same payload.
	b := actionsOf(t, fs.replies[0].blocks)
	if b[0].(*slack.ButtonBlockElement).Value != b[1].(*slack.ButtonBlockElement).Value {
		t.Error("Approve and Reject carry different payloads")
	}
}

// A poll of the task (what the bot does for a handed-off run) is detected too:
// see TestHandedOffRunGetsButtons. This covers the input-required check itself.
func TestOnlyInputRequiredWithAReadableRequestGetsButtons(t *testing.T) {
	h, fs, _ := setup(t)
	h.present(context.Background(), "D9", "9.1", "kagent/finance-ops", "UREQ", &a2a.Result{TaskID: "t", ContextID: "c", State: "TASK_STATE_COMPLETED", Text: "done"}, false)
	h.present(context.Background(), "D9", "9.1", "kagent/finance-ops", "UREQ", &a2a.Result{TaskID: "t", ContextID: "c", State: "TASK_STATE_INPUT_REQUIRED", Text: "q?"}, false)
	for _, r := range fs.replies {
		if len(r.blocks) != 0 {
			t.Errorf("buttons for something that is not a readable approval: %+v", r)
		}
	}
}

func TestStrangerRefusedWithoutForwardingOrUpdating(t *testing.T) {
	h, fs, fk, act := pausedRun(t)
	n := len(fk.calls)
	for _, id := range []string{ActionApprove, ActionReject} {
		act.User, act.ActionID = "UOTHER", id
		h.HandleAction(context.Background(), act)
	}
	if len(fk.calls) != n || len(fs.updates) != 0 || len(fs.ephemerals) != 2 {
		t.Errorf("calls %d updates %d ephemerals %d", len(fk.calls)-n, len(fs.updates), len(fs.ephemerals))
	}
}

func TestDecisionIsAudited(t *testing.T) {
	h, _, _, act := pausedRun(t)
	var buf bytes.Buffer
	h.Log = slog.New(slog.NewJSONHandler(&buf, nil))
	h.now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	h.HandleAction(context.Background(), act)
	out := buf.String()
	for _, want := range []string{`"msg":"approval decision"`, `"user":"UREQ"`, `"session_id":"ctx-1"`, `"task_id":"t"`, `"decision":"approved"`, `"at":"2026-01-02T03:04:05Z"`} {
		if !strings.Contains(out, want) {
			t.Errorf("audit log lacks %s:\n%s", want, out)
		}
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (f *fakeSlack) counts() (replies, updates int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.replies), len(f.updates)
}

func TestUnansweredApprovalIsRemindedThenRejected(t *testing.T) {
	h, fs, fk := setup(t)
	h.Config.approvalRemind, h.Config.approvalExpire = 40*time.Millisecond, 200*time.Millisecond
	fk.state = a2atypes.TaskStateInputRequired
	fk.approval = approvalPayload()
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "finance: refund order 7", TS: "9.1"})

	waitFor(t, "the reminder", func() bool { r, _ := fs.counts(); return r >= 2 })
	fs.mu.Lock()
	rem := fs.replies[1]
	fs.mu.Unlock()
	if rem.thread != "9.1" || !strings.Contains(rem.text, "<@UREQ>") || !strings.Contains(rem.text, "Still waiting") {
		t.Errorf("reminder = %+v", rem)
	}
	waitFor(t, "the rejection", func() bool { fk.mu.Lock(); defer fk.mu.Unlock(); return len(fk.calls) >= 2 })
	waitFor(t, "the result", func() bool { r, _ := fs.counts(); return r >= 3 })
	fk.mu.Lock()
	defer fk.mu.Unlock()
	last := fk.calls[len(fk.calls)-1].Message
	payload, _ := last.Metadata[a2a.HITLExtensionURI].(map[string]any)
	a := payload["approvals"].([]any)[0].(map[string]any)
	if last.TaskID != "t" || a["approved"] != false {
		t.Errorf("timeout must reject the same task: %q %#v", last.TaskID, a)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(fs.updates) != 1 || len(fs.updates[0].blocks) != 1 || !strings.Contains(fs.updates[0].text, "nobody decided") {
		t.Errorf("buttons should be replaced: %+v", fs.updates)
	}
}

func TestDecisionCancelsTheTimers(t *testing.T) {
	h, fs, fk, act := pausedRun(t)
	h.Config.approvalRemind, h.Config.approvalExpire = 40*time.Millisecond, 80*time.Millisecond
	h.Handle(context.Background(), Inbound{Channel: "D8", ChannelType: "im", User: "UREQ", Text: "finance: again", TS: "8.1"})
	act.Channel = "D8" // the second message's buttons; ts is the fake's constant
	fk.mu.Lock()
	n := len(fk.calls)
	fk.mu.Unlock()
	h.HandleAction(context.Background(), act)
	r0, u0 := fs.counts()
	time.Sleep(250 * time.Millisecond)
	r1, u1 := fs.counts()
	fk.mu.Lock()
	defer fk.mu.Unlock()
	if r1 != r0 || u1 != u0 || len(fk.calls) != n+1 {
		t.Errorf("timers fired after the decision: replies %d->%d updates %d->%d calls %d", r0, r1, u0, u1, len(fk.calls)-n)
	}
}

func TestRunWithoutRequesterGoesToTheFallbackOwner(t *testing.T) {
	h, fs, fk := setup(t)
	h.Config.FallbackChannel, h.Config.FallbackOwner = "CFALL", "UOWNER"
	h.Config.Approvers = []string{"UBOSS"} // approvers do not apply to an unowned run
	h.PresentUnowned(context.Background(), "kagent/finance-ops", &a2a.Result{
		TaskID: "t", ContextID: "ctx-9", State: "TASK_STATE_INPUT_REQUIRED",
		Approval: &a2a.Approval{Tools: []a2a.PendingTool{{ID: "tool-1", Name: "refund_create"}}},
	})
	if len(fs.replies) != 1 || fs.replies[0].channel != "CFALL" || fs.replies[0].thread != "" || !strings.Contains(fs.replies[0].text, "<@UOWNER>") {
		t.Fatalf("approval = %+v", fs.replies)
	}
	approve := actionsOf(t, fs.replies[0].blocks)[0].(*slack.ButtonBlockElement)
	act := Action{Channel: "CFALL", MessageTS: "9.2", User: "UBOSS", ActionID: ActionApprove, Value: approve.Value}
	h.HandleAction(context.Background(), act)
	if len(fk.calls) != 0 || len(fs.ephemerals) != 1 {
		t.Fatalf("a non-owner decided: calls %d ephemerals %d", len(fk.calls), len(fs.ephemerals))
	}
	act.User = "UOWNER"
	h.HandleAction(context.Background(), act)
	if len(fk.calls) != 1 || fk.calls[0].Message.TaskID != "t" {
		t.Errorf("owner's decision not forwarded: %d", len(fk.calls))
	}
	if got := fs.replies[len(fs.replies)-1]; got.channel != "CFALL" || got.thread != "9.2" {
		t.Errorf("result posted to %+v", got)
	}
}

func TestUnownedRunWithoutFallbackPostsNothing(t *testing.T) {
	h, fs, _ := setup(t)
	h.PresentUnowned(context.Background(), "kagent/finance-ops", &a2a.Result{TaskID: "t", State: "TASK_STATE_INPUT_REQUIRED",
		Approval: &a2a.Approval{Tools: []a2a.PendingTool{{ID: "x", Name: "n"}}}})
	if len(fs.replies) != 0 {
		t.Errorf("posted %+v", fs.replies)
	}
	c := &Config{}
	if c.canApprove("", "UANY") || c.canApprove("", "") {
		t.Error("no fallback owner: nobody may decide an unowned run")
	}
}

func TestApprovalTimingConfig(t *testing.T) {
	c, err := ParseConfig([]byte("defaultAgent: kagent/x\napprovalReminderAfter: 10m\napprovalTimeout: 1h\n"))
	if err != nil || c.approvalRemind != 10*time.Minute || c.approvalExpire != time.Hour {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []string{"approvalTimeout: soon", "approvalReminderAfter: 2h\napprovalTimeout: 1h", "approvalTimeout: -1m"} {
		if _, err := ParseConfig([]byte("defaultAgent: kagent/x\n" + bad + "\n")); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

// After a click the run resumes, and the thread shows that it is working.
func TestDecisionShowsWorkingStatus(t *testing.T) {
	h, fs, _, act := pausedRun(t)
	before := len(fs.statuses)
	h.HandleAction(context.Background(), act)
	got := fs.statuses[before:]
	if len(got) != 2 || got[0] != "D9/9.1 is working on it..." || got[1] != "D9/9.1 " {
		t.Fatalf("statuses after the click = %q", got)
	}
	if lines := fs.loading[before]; len(lines) == 0 || lines[0] != "Running the approved call..." {
		t.Errorf("loading lines = %q", lines)
	}
}
