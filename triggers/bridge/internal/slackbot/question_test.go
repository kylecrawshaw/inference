package slackbot

import (
	"context"
	"strings"
	"testing"

	a2atypes "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// askPayload is an ask_user_request with a single choice, a multi choice and
// a free-text question, as kagent v1.1.0 sends it.
func askPayload() map[string]any {
	return map[string]any{
		"type": "ask_user_request",
		"id":   "ask-1",
		"questions": []any{
			map[string]any{"question": "Which database?", "choices": []any{"PostgreSQL", "MySQL"}},
			map[string]any{"question": "Which regions?", "choices": []any{"eu-west", "us-east", "ap-south"}, "multiple": true},
			map[string]any{"question": "Anything else?"},
		},
	}
}

func askedRun(t *testing.T, payload map[string]any) (*Handler, *fakeSlack, *fakeKagent, Action) {
	t.Helper()
	h, fs, fk := setup(t)
	fk.state = a2atypes.TaskStateInputRequired
	fk.approval = payload
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "it: set up a database", TS: "9.1"})
	if len(fs.replies) != 1 || len(fs.replies[0].blocks) == 0 {
		t.Fatalf("want one form, got %+v", fs.replies)
	}
	blocks := fs.replies[0].blocks
	actions, ok := blocks[len(blocks)-1].(*slack.ActionBlock)
	if !ok {
		t.Fatalf("last block = %#v", blocks[len(blocks)-1])
	}
	submit := actions.Elements.ElementSet[0].(*slack.ButtonBlockElement)
	if submit.ActionID != ActionAnswer {
		t.Fatalf("submit action = %q", submit.ActionID)
	}
	fk.state = "" // the answered run completes
	return h, fs, fk, Action{Channel: "D9", MessageTS: "9.2", ThreadTS: "9.1", User: "UREQ", ActionID: ActionAnswer, Value: submit.Value}
}

func TestQuestionFormHasOneInputPerQuestion(t *testing.T) {
	_, fs, _, _ := askedRun(t, askPayload())
	blocks := fs.replies[0].blocks
	if len(blocks) != 5 { // header, three inputs, submit
		t.Fatalf("blocks = %d", len(blocks))
	}
	if _, ok := blocks[1].(*slack.InputBlock).Element.(*slack.RadioButtonsBlockElement); !ok {
		t.Errorf("single choice should be radio buttons: %#v", blocks[1].(*slack.InputBlock).Element)
	}
	if _, ok := blocks[2].(*slack.InputBlock).Element.(*slack.CheckboxGroupsBlockElement); !ok {
		t.Errorf("multi choice should be checkboxes")
	}
	if _, ok := blocks[3].(*slack.InputBlock).Element.(*slack.PlainTextInputBlockElement); !ok {
		t.Errorf("free text should be a text input")
	}
	if !strings.Contains(fs.replies[0].text, "Which database?") || strings.Contains(fs.replies[0].text, "kagent UI") {
		t.Errorf("fallback text = %q", fs.replies[0].text)
	}
}

func TestSubmitSendsAnswersInOrderOnTheSameTask(t *testing.T) {
	h, fs, fk, act := askedRun(t, askPayload())
	act.Values = map[string][]string{"q0": {"1"}, "q1": {"0", "2"}, "q2": {"  nightly backups  "}}
	h.HandleAction(context.Background(), act)

	last := fk.calls[len(fk.calls)-1].Message
	if last.TaskID != "t" || last.ContextID != "ctx-1" {
		t.Fatalf("answer must continue the task: %q/%q", last.TaskID, last.ContextID)
	}
	payload, _ := last.Metadata[a2a.HITLExtensionURI].(map[string]any)
	if payload["type"] != "ask_user_response" || payload["id"] != "ask-1" {
		t.Fatalf("payload = %#v", payload)
	}
	answers, _ := payload["answers"].([]any)
	want := []string{"MySQL", "eu-west,ap-south", "nightly backups"}
	for i, w := range want {
		got := answers[i].(map[string]any)["answer"].([]any)
		var parts []string
		for _, g := range got {
			parts = append(parts, g.(string))
		}
		if strings.Join(parts, ",") != w {
			t.Errorf("answer %d = %v, want %s", i, parts, w)
		}
	}
	if len(fs.updates) != 1 || !strings.Contains(fs.updates[0].text, "Answered by <@UREQ>") || !strings.Contains(fs.updates[0].text, "*MySQL*") {
		t.Errorf("form not replaced by the answer: %+v", fs.updates)
	}
	if got := fs.replies[len(fs.replies)-1].text; !strings.Contains(got, "resumed") {
		t.Errorf("result not posted: %q", got)
	}
	// A second submit does nothing.
	calls := len(fk.calls)
	h.HandleAction(context.Background(), act)
	if len(fk.calls) != calls {
		t.Errorf("answered twice")
	}
}

func TestIncompleteFormIsNotSent(t *testing.T) {
	h, fs, fk, act := askedRun(t, askPayload())
	act.Values = map[string][]string{"q0": {"0"}}
	calls := len(fk.calls)
	h.HandleAction(context.Background(), act)
	if len(fk.calls) != calls || len(fs.updates) != 0 {
		t.Fatalf("an incomplete form must not reach kagent")
	}
	if len(fs.ephemerals) != 1 || !strings.Contains(fs.ephemerals[0].text, "every question") {
		t.Errorf("ephemerals = %+v", fs.ephemerals)
	}
	// Completing it afterwards still works: the failed submit claimed nothing.
	act.Values = map[string][]string{"q0": {"0"}, "q1": {"1"}, "q2": {"no"}}
	h.HandleAction(context.Background(), act)
	if len(fk.calls) != calls+1 {
		t.Errorf("complete form was not sent")
	}
}

func TestStrangerCannotAnswer(t *testing.T) {
	h, fs, fk, act := askedRun(t, askPayload())
	act.User = "USTRANGER"
	act.Values = map[string][]string{"q0": {"0"}, "q1": {"1"}, "q2": {"x"}}
	calls := len(fk.calls)
	h.HandleAction(context.Background(), act)
	if len(fk.calls) != calls || len(fs.ephemerals) != 1 {
		t.Errorf("a stranger's answer must not be sent")
	}
}

func TestTypedReplyAnswersASingleTextQuestion(t *testing.T) {
	h, fs, fk, _ := askedRun(t, map[string]any{
		"type": "ask_user_request", "id": "ask-2",
		"questions": []any{map[string]any{"question": "Which cost center?"}},
	})
	if !strings.Contains(fs.replies[0].blocks[0].(*slack.SectionBlock).Text.Text, "reply in this thread") {
		t.Errorf("a single text question should invite a typed reply")
	}
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "CC-42", TS: "9.3", ThreadTS: "9.1"})
	last := fk.calls[len(fk.calls)-1].Message
	payload, _ := last.Metadata[a2a.HITLExtensionURI].(map[string]any)
	if last.TaskID != "t" || payload["type"] != "ask_user_response" {
		t.Fatalf("typed reply was not sent as the answer: %#v", last)
	}
	// The next message is an ordinary follow-up again.
	h.Handle(context.Background(), Inbound{Channel: "D9", ChannelType: "im", User: "UREQ", Text: "thanks", TS: "9.4", ThreadTS: "9.1"})
	if fk.calls[len(fk.calls)-1].Message.TaskID != "" {
		t.Errorf("follow-up should start a new turn")
	}
}

// After a restart the bot has no thread map: it picks the Session up from the
// Turn tag on its last answer instead of starting a new one.
func TestThreadRecoveredFromItsHistory(t *testing.T) {
	h, fs, fk := setup(t)
	ctx := context.Background()
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "<@UBOT> hotel limit?", TS: "5.1", Mention: true})
	if fs.turns["CGEN/5.1"].ContextID != "ctx-1" {
		t.Fatalf("answer not tagged: %+v", fs.turns)
	}
	h.threads = nil // a restart
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "and in London?", TS: "5.2", ThreadTS: "5.1"})
	if len(fk.calls) != 2 || fk.calls[1].Message.ContextID != "ctx-1" {
		t.Fatalf("follow-up after restart should continue ctx-1, calls = %d", len(fk.calls))
	}
	// An unrelated thread is looked up once, then left alone.
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "lunch?", TS: "6.2", ThreadTS: "6.1"})
	h.Handle(ctx, Inbound{Channel: "CGEN", User: "U1", Text: "sure", TS: "6.3", ThreadTS: "6.1"})
	if len(fk.calls) != 2 || fs.lookups != 2 {
		t.Errorf("calls = %d lookups = %d", len(fk.calls), fs.lookups)
	}
}
