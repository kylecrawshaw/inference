package slackbot

import (
	"context"
	"strings"
	"testing"

	a2atypes "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// What kagent 1.1.0 changes on the wire for the bot: URL-elicitation pauses,
// message-id replay, and hand-offs whose child pauses without a typed request.

// signInPayload is kagent 1.1.0's url_elicitation_request (go/api/a2a/hitl.go).
func signInPayload(url string) map[string]any {
	return map[string]any{
		"type": "url_elicitation_request", "id": "tool-1", "server": "github",
		"message": "Sign in to github", "url": url, "elicitation_id": "e1",
	}
}

const elicitURL = "https://gateway.example/oauth/start?s=1"

func TestSignInPauseShowsTheLinkOnce(t *testing.T) {
	h, fs, fk := setup(t)
	fk.state = a2atypes.TaskStateAuthRequired
	fk.approval = signInPayload(elicitURL)
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "U9", Text: "code: list my repos", TS: "9.1"})

	if len(fs.replies) != 1 || len(fs.replies[0].blocks) != 0 {
		t.Fatalf("want one plain reply, got %+v", fs.replies)
	}
	text := fs.replies[0].text
	if n := strings.Count(text, elicitURL); n != 1 {
		t.Errorf("link shown %d times, want once:\n%s", n, text)
	}
	for _, want := range []string{"`github` asks you to open a link to continue: <" + elicitURL + ">",
		"A reply in this thread declines the request", "gets your reply as the reason", "http://localhost:8082"} {
		if !strings.Contains(text, want) {
			t.Errorf("reply lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Allow these calls?") {
		t.Errorf("the pause's own text repeats the link; the typed fields replace it:\n%s", text)
	}
	if !strings.HasSuffix(text, "_— coder_") {
		t.Errorf("reply not signed: %q", text)
	}
}

// A sign-in pause whose link is not safe to show reads as today's text: the
// waiting note and the kagent UI, and no link.
func TestSignInPauseWithoutASafeLink(t *testing.T) {
	h, fs, fk := setup(t)
	fk.state = a2atypes.TaskStateAuthRequired
	fk.approval = signInPayload("http://evil.example/oauth")
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "U9", Text: "code: list my repos", TS: "9.1"})
	text := fs.replies[0].text
	if strings.Contains(text, "evil.example") || strings.Contains(text, "asks you to open a link") {
		t.Errorf("unsafe link shown:\n%s", text)
	}
	if !strings.Contains(text, "The agent is waiting for a sign-in. You can answer it in the kagent UI: http://localhost:8082") {
		t.Errorf("want today's waiting note:\n%s", text)
	}
}

func TestToolWaitingOnALinkShowsItOnItsRow(t *testing.T) {
	h, fs, fk := setup(t)
	fk.state = a2atypes.TaskStateInputRequired
	fk.approval = map[string]any{"type": "tool_approval_request", "hint": "Allow these calls?", "tools": []any{
		map[string]any{"id": "tool-1", "call_id": "call-1", "name": "refund_create", "args": map[string]any{"amount": 5}},
		map[string]any{"id": "tool-2", "call_id": "", "name": "create_issue", "args": nil, "url_elicitation": signInPayload(elicitURL)},
	}}
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "finance: refund and file it", TS: "9.1"})
	if len(fs.replies) != 1 || len(fs.replies[0].blocks) == 0 {
		t.Fatalf("want the approval card, got %+v", fs.replies)
	}
	lines := strings.Split(fs.replies[0].text, "\n")
	var plain, linked string
	for i, l := range lines {
		switch {
		case strings.Contains(l, "`refund_create`"):
			plain = l
			if i+1 < len(lines) && strings.Contains(lines[i+1], "gateway.example") {
				t.Errorf("the plain call got a link:\n%s", fs.replies[0].text)
			}
		case strings.Contains(l, "`create_issue`"):
			if i+1 < len(lines) {
				linked = lines[i+1]
			}
		}
	}
	if plain == "" || !strings.Contains(linked, "`github` asks you to sign in first: <"+elicitURL+"|open the link>") {
		t.Errorf("link not on its call's row:\n%s", fs.replies[0].text)
	}
	b := actionsOf(t, fs.replies[0].blocks)
	if got := b[0].(*slack.ButtonBlockElement).Text.Text; got != "I signed in, approve all" {
		t.Errorf("approve label = %q", got)
	}
	// Approving the card approves both calls; for the linked one that tells
	// kagent the person finished at the link.
	act := Action{Channel: "D9", MessageTS: "9.2", ThreadTS: "9.1", User: "UREQ", ActionID: ActionApprove, Value: b[0].(*slack.ButtonBlockElement).Value}
	h.HandleAction(context.Background(), act)
	got := lastApprovals(t, fk)
	if len(got) != 2 || got[1]["id"] != "tool-2" || got[1]["approved"] != true {
		t.Errorf("approvals = %#v", got)
	}
}

func TestSingleToolWaitingOnALink(t *testing.T) {
	h, _, _ := setup(t)
	res := &a2a.Result{TaskID: "t", ContextID: "c", State: "TASK_STATE_INPUT_REQUIRED", Approval: &a2a.Approval{Tools: []a2a.PendingTool{
		{ID: "tool-1", Name: "list_issues", URLElicitation: &a2a.Elicitation{ID: "tool-1", Server: "linear", URL: "http://localhost:8093/connect/linear/start?state=x|y"}},
	}}}
	text, blocks, _ := h.approvalBlocks("kagent/linear-agent", "UREQ", res, false)
	if got := actionsOf(t, blocks)[0].(*slack.ButtonBlockElement).Text.Text; got != "I signed in, continue" {
		t.Errorf("approve label = %q", got)
	}
	// A "|" in the URL would end the link and start its label.
	if !strings.Contains(text, "<http://localhost:8093/connect/linear/start?state=x%7Cy|open the link>") {
		t.Errorf("link not escaped:\n%s", text)
	}
	// A plain pause keeps its labels.
	res.Approval.Tools[0].URLElicitation = nil
	_, blocks, _ = h.approvalBlocks("kagent/linear-agent", "UREQ", res, false)
	if got := actionsOf(t, blocks)[0].(*slack.ButtonBlockElement).Text.Text; got != "Approve" {
		t.Errorf("approve label = %q", got)
	}
}

// In kagent 1.1.0 a synchronous invoke_agent does not activate the HITL
// extension for the child, so a child on the kagent runtime pauses with text
// only. The bot then posts the handing-off agent's reply, as it does for any
// pause it cannot show. (coder runs on the Claude harness, which always
// attaches the typed request: see TestHandedOffRunGetsButtons.)
func TestHandoffPausedWithoutATypedRequestFallsBack(t *testing.T) {
	h, fs, fk := setup(t)
	status := a2atypes.NewMessage(a2atypes.MessageRoleAgent, a2atypes.NewTextPart("Approval required before calling k8s_scale."))
	fk.child = &a2atypes.Task{ID: "child-t", ContextID: "child-ctx", Status: a2atypes.TaskStatus{State: a2atypes.TaskStateInputRequired, Message: status}}

	paused := []a2a.Handoff{{Namespace: "kagent", Agent: "coder", TaskID: "child-t", ContextID: "child-ctx"}}
	if h.presentHandoffs(context.Background(), "D9", "9.1", "UREQ", paused) {
		t.Fatal("presentHandoffs reported buttons for a pause without a typed request")
	}
	if len(fs.replies) != 0 {
		t.Fatalf("nothing is posted for it, got %+v", fs.replies)
	}

	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "scale it", TS: "9.1"})
	if len(fs.replies) != 1 || len(fs.replies[0].blocks) != 0 || !strings.Contains(fs.replies[0].text, "*Answer* to: scale it") {
		t.Fatalf("want the concierge's plain reply, got %+v", fs.replies)
	}
}

// kagent 1.1.0 returns the earlier task when an opening messageId repeats in
// a Session, so the first send and each Retry must carry different ids. This
// pins the /retry-N suffix that keeps them apart.
func TestRetriesSendNewMessageIDs(t *testing.T) {
	h, fs, sk := setupStream(t)
	sk.fail = 2
	var ids []string
	stream := h.Stream
	h.Stream = func(ctx context.Context, userID string, req a2a.Request, obs a2a.Observer) (*a2a.Result, error) {
		ids = append(ids, req.MessageID)
		return stream(ctx, userID, req, obs)
	}
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "D1", ChannelType: "im", User: "U1", Text: "flaky", TS: "4.1"})
	for i, ts := range []string{"9.2", "9.3"} {
		errMsg := fs.replies[len(fs.replies)-1]
		if len(errMsg.blocks) != 2 {
			t.Fatalf("press %d: want an error with Retry, got %+v", i+1, errMsg)
		}
		btn := errMsg.blocks[1].(*slack.ActionBlock).Elements.ElementSet[0].(*slack.ButtonBlockElement)
		h.HandleAction(ctx, Action{Channel: "D1", MessageTS: ts, ThreadTS: "4.1", User: "U1", ActionID: ActionRetry, Value: btn.Value})
	}
	if last := fs.replies[len(fs.replies)-1]; !strings.Contains(last.text, "*Answer* to: flaky") {
		t.Errorf("second retry answer = %q", last.text)
	}
	if len(ids) != 3 || ids[0] == ids[1] || ids[1] == ids[2] || ids[0] == ids[2] {
		t.Errorf("message ids = %q, want three different ones", ids)
	}
	for _, id := range ids {
		if !strings.HasPrefix(id, "slack-") {
			t.Errorf("message id %q", id)
		}
	}
}
