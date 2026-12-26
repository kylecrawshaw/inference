package slackbot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/slack-go/slack"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
)

// Block Kit action IDs of the approval controls.
const (
	ActionApprove = "tool_approve" // approve every call
	ActionReject  = "tool_reject"  // reject every call
	// ActionDecideEach submits one Approve or Reject per call.
	ActionDecideEach = "tool_decide"
	// ActionShowArgs opens a modal with the calls' full arguments.
	ActionShowArgs = "tool_args"
)

// reasonBlockID is the optional "reason if you reject" input.
const reasonBlockID = "reason"

// decisionBlockID names the Approve/Reject choice of call i.
func decisionBlockID(i int) string { return "d" + strconv.Itoa(i) }

const (
	maxArgsLen = 600  // per tool, so a big payload cannot fill the message
	maxTextLen = 2800 // Slack caps a section's text at 3000
)

// Action is a button click, flattened from a Slack block_actions payload.
type Action struct {
	Channel   string
	MessageTS string // the message that holds the buttons
	ThreadTS  string
	User      string // who clicked
	ActionID  string
	Value     string
	// Values is the state of the message's input blocks when the button was
	// pressed, by block ID: typed text, or the values of the chosen options.
	Values map[string][]string
	// TriggerID lets the click open a modal.
	TriggerID string
}

// pending is what the buttons carry. Slack returns it verbatim on a click, so
// an approval needs no state in the bot and survives a restart.
type pending struct {
	Agent     string   `json:"a"`
	TaskID    string   `json:"t"`
	ContextID string   `json:"c"`
	Requester string   `json:"r"`
	ToolIDs   []string `json:"i"`
	// Handoff marks a run on an Agent that the thread's own agent started.
	// The thread stays with its own agent after the decision.
	Handoff bool `json:"h,omitempty"`
}

// approvalBlocks renders a pause for tool approval: the pending calls with
// their arguments, an optional reason for a rejection (the agent reads it),
// and Approve and Reject. Several calls also get an Approve or Reject choice
// each and a Submit button; arguments cut for length get a button that shows
// them whole. The caller falls back to the kagent UI link when res.Approval
// is nil.
func (h *Handler) approvalBlocks(agent, requester string, res *a2a.Result, handoff bool) (string, []slack.Block, pending) {
	ap := res.Approval
	_, name, _ := splitRef(agent)
	var b strings.Builder
	if who := h.Config.approverFor(requester); who != "" {
		fmt.Fprintf(&b, "<@%s> ", who)
	}
	fmt.Fprintf(&b, ":raised_hand: *Approval needed* for `%s`", escape(name))
	if ap.Subagent != "" {
		fmt.Fprintf(&b, " (from `%s`)", escape(ap.Subagent))
	}
	b.WriteString("\n")
	if hint := strings.TrimSpace(ap.Hint); hint != "" {
		b.WriteString(escape(hint) + "\n")
	}
	ids := make([]string, 0, len(ap.Tools))
	clipped, signIn := false, false
	for i, t := range ap.Tools {
		ids = append(ids, t.ID)
		if len(ap.Tools) > 1 {
			fmt.Fprintf(&b, "%d. `%s`", i+1, escape(t.Name))
		} else {
			fmt.Fprintf(&b, "• `%s`", escape(t.Name))
		}
		if len(t.Args) > 0 {
			args := compactJSON(t.Args)
			if len([]rune(args)) > maxArgsLen {
				clipped = true
			}
			b.WriteString(" ```" + escape(strings.ReplaceAll(clip(args, maxArgsLen), "```", strings.Repeat("'", 3))) + "```")
		}
		if e := t.URLElicitation; e != nil {
			// kagent 1.1.0: the call waits on a sign-in link, and approving it
			// tells kagent the person finished there.
			signIn = true
			fmt.Fprintf(&b, "\n    :key: `%s` asks you to sign in first: %s", escape(e.Server), slackLink(e.URL, "open the link"))
		}
		b.WriteString("\n")
	}
	if signIn {
		b.WriteString("_Open the link and finish there before you approve: approving tells the agent you did._\n")
	}
	full := strings.TrimSpace(b.String())
	if len([]rune(full)) > maxTextLen {
		clipped = true
	}
	text := clip(full, maxTextLen)
	p := pending{Agent: agent, TaskID: res.TaskID, ContextID: res.ContextID, Requester: requester, ToolIDs: ids, Handoff: handoff}
	val, _ := json.Marshal(p)
	blocks := []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, text, false, false), nil, nil)}
	if len(ap.Tools) > 1 {
		for i, t := range ap.Tools {
			opts := []*slack.OptionBlockObject{
				slack.NewOptionBlockObject("approve", slack.NewTextBlockObject(slack.PlainTextType, "Approve", false, false), nil),
				slack.NewOptionBlockObject("reject", slack.NewTextBlockObject(slack.PlainTextType, "Reject", false, false), nil),
			}
			label := slack.NewTextBlockObject(slack.PlainTextType, clip(fmt.Sprintf("%d. %s", i+1, t.Name), 150), false, false)
			blocks = append(blocks, slack.NewInputBlock(decisionBlockID(i), label, nil, slack.NewRadioButtonsBlockElement("c"+strconv.Itoa(i), opts...)).WithOptional(true))
		}
	}
	reason := slack.NewPlainTextInputBlockElement(slack.NewTextBlockObject(slack.PlainTextType, "Optional. The agent reads it.", false, false), "reason_text")
	blocks = append(blocks, slack.NewInputBlock(reasonBlockID,
		slack.NewTextBlockObject(slack.PlainTextType, "Reason, if you reject", false, false), nil, reason).WithOptional(true))

	approve := slack.NewButtonBlockElement(ActionApprove, string(val), slack.NewTextBlockObject(slack.PlainTextType, "Approve", false, false))
	approve.Style = slack.StylePrimary
	reject := slack.NewButtonBlockElement(ActionReject, string(val), slack.NewTextBlockObject(slack.PlainTextType, "Reject", false, false))
	reject.Style = slack.StyleDanger
	buttons := []slack.BlockElement{approve, reject}
	if signIn {
		approve.Text.Text = "I signed in, continue"
	}
	if len(ap.Tools) > 1 {
		approve.Text.Text, reject.Text.Text = "Approve all", "Reject all"
		if signIn {
			approve.Text.Text = "I signed in, approve all"
		}
		buttons = append(buttons, slack.NewButtonBlockElement(ActionDecideEach, string(val),
			slack.NewTextBlockObject(slack.PlainTextType, "Submit choices", false, false)))
	}
	if clipped {
		buttons = append(buttons, slack.NewButtonBlockElement(ActionShowArgs, string(val),
			slack.NewTextBlockObject(slack.PlainTextType, "Show full arguments", false, false)))
	}
	blocks = append(blocks, slack.NewActionBlock("tool_approval", buttons...))
	return text, blocks, p
}

// postApproval posts the buttons and starts the reminder and timeout timers.
func (h *Handler) postApproval(ctx context.Context, channel, thread, agent, requester string, res *a2a.Result, handoff bool) error {
	_, name, _ := splitRef(agent)
	text, blocks, p := h.approvalBlocks(agent, requester, res, handoff)
	ts, err := h.Slack.ReplyBlocks(ctx, channel, thread, text, name, blocks)
	if err != nil {
		return err
	}
	h.watch(ctx, channel, ts, thread, p)
	return nil
}

// PresentUnowned posts a run that has no Slack requester (one a webhook or an
// Event started, say) to the fallback channel. Only the fallback owner may
// decide it. Without a fallback channel it logs and does nothing, so a pause
// is never offered to a person who did not start it.
func (h *Handler) PresentUnowned(ctx context.Context, agent string, res *a2a.Result) {
	if h.now == nil {
		h.now = time.Now
	}
	if h.Config.FallbackChannel == "" || h.Config.FallbackOwner == "" {
		h.Log.Warn("approval needed for a run with no Slack requester, and no fallback is configured", "agent", agent, "task_id", res.TaskID, "session_id", res.ContextID)
		return
	}
	h.present(ctx, h.Config.FallbackChannel, "", agent, "", res, false)
}

// present posts a run's outcome: the approval buttons when it paused on a call
// that can be read, otherwise the plain reply (which links the kagent UI for a
// pause it cannot show). handoff says the run is on an Agent that the thread's
// own agent started.
func (h *Handler) present(ctx context.Context, channel, thread, agent, requester string, res *a2a.Result, handoff bool) {
	_, name, _ := splitRef(agent)
	// The agent handed work to other Agents that now wait for approval. Its
	// own reply only says so, so the buttons replace it when all can be shown.
	if len(res.Paused) > 0 && h.presentHandoffs(ctx, channel, thread, requester, res.Paused) {
		return
	}
	if res.State == "TASK_STATE_INPUT_REQUIRED" && res.Approval != nil && res.TaskID != "" {
		if err := h.postApproval(ctx, channel, thread, agent, requester, res, handoff); err != nil {
			h.Log.Error("post approval", "channel", channel, "error", err)
			// Without buttons nobody could answer: say where to approve instead.
			res.Approval = nil
			h.reply(ctx, channel, thread, h.format(agent, res), name)
		}
		return
	}
	if res.State == "TASK_STATE_INPUT_REQUIRED" && res.Question != nil && res.TaskID != "" && h.Answer != nil {
		if err := h.postQuestion(ctx, channel, thread, agent, requester, res, handoff); err != nil {
			h.Log.Error("post question", "channel", channel, "error", err)
			res.Question = nil
			h.reply(ctx, channel, thread, h.format(agent, res), name)
		}
		return
	}
	h.replyTurn(ctx, channel, thread, agent, res, handoff)
}

// replyTurn posts an agent's answer, tagged with its Session unless the run
// was handed off (the thread stays with its own agent then).
func (h *Handler) replyTurn(ctx context.Context, channel, thread, agent string, res *a2a.Result, handoff bool) {
	var turn *Turn
	if !handoff && res.ContextID != "" && thread != "" {
		turn = &Turn{Agent: agent, ContextID: res.ContextID}
	}
	h.postAnswer(ctx, channel, thread, agent, res, turn)
}

// presentHandoffs posts approval buttons for Sessions on other Agents that
// wait for a tool approval. Each pause is read from kagent, not taken from the
// reporting agent. It returns true when every one was posted with buttons.
func (h *Handler) presentHandoffs(ctx context.Context, channel, thread, requester string, paused []a2a.Handoff) bool {
	if h.Task == nil {
		return false
	}
	all := true
	for _, p := range paused {
		agent := h.handoffAgent(p)
		ns, name, err := splitRef(agent)
		if err != nil {
			h.Log.Warn("paused handoff without a known agent", "context", p.ContextID)
			all = false
			continue
		}
		res, err := h.Task(ctx, h.userID(requester), ns, name, p.TaskID)
		if err != nil {
			h.Log.Error("read handed-off task", "agent", agent, "task", p.TaskID, "error", err)
			all = false
			continue
		}
		if res.State != "TASK_STATE_INPUT_REQUIRED" {
			continue // decided elsewhere in the meantime
		}
		canAsk := res.Question != nil && h.Answer != nil
		if (res.Approval == nil && !canAsk) || res.TaskID == "" {
			all = false // a pause the bot cannot show: leave it to the reply
			continue
		}
		if res.ContextID == "" {
			res.ContextID = p.ContextID
		}
		if res.Approval == nil {
			h.Log.Info("question from a handed-off run", "agent", agent, "task", res.TaskID)
			if err := h.postQuestion(ctx, channel, thread, agent, requester, res, true); err != nil {
				h.Log.Error("post question", "channel", channel, "error", err)
				all = false
			}
			continue
		}
		h.Log.Info("approval for a handed-off run", "agent", agent, "task", res.TaskID)
		if err := h.postApproval(ctx, channel, thread, agent, requester, res, true); err != nil {
			h.Log.Error("post approval", "channel", channel, "error", err)
			all = false
		}
	}
	return all
}

// handoffAgent names a handed-off Session's Agent as "namespace/name". A call
// that continued a Session by id does not name it, so it is remembered from
// the call that started the Session.
func (h *Handler) handoffAgent(p a2a.Handoff) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p.Agent != "" {
		ns := p.Namespace
		if ns == "" {
			ns = "kagent"
		}
		if h.handoffs == nil {
			h.handoffs = map[string]string{}
		}
		if len(h.handoffs) > 2000 { // a lab bot: forget rather than grow
			h.handoffs = map[string]string{}
		}
		h.handoffs[p.ContextID] = ns + "/" + p.Agent
	}
	return h.handoffs[p.ContextID]
}

// HandleAction handles a button click: Approve or Reject on a tool approval,
// or Submit on a question form.
func (h *Handler) HandleAction(ctx context.Context, a Action) {
	if h.now == nil {
		h.now = time.Now
	}
	switch a.ActionID {
	case ActionAnswer:
		h.handleAnswer(ctx, a)
		return
	case ActionStop:
		h.Stop(ctx, a.Channel, a.Value, a.User)
		return
	case ActionRetry:
		h.retry(ctx, a)
		return
	}
	var p pending
	if json.Unmarshal([]byte(a.Value), &p) != nil || p.TaskID == "" || len(p.ToolIDs) == 0 {
		h.Log.Warn("approval click with an unreadable value", "channel", a.Channel)
		return
	}
	thread := a.ThreadTS
	if thread == "" {
		thread = a.MessageTS
	}
	if a.ActionID == ActionShowArgs {
		h.showArgs(ctx, a, p)
		return
	}
	if !h.allowed(ctx, p.Agent, p.Requester, a.User) {
		// Forward nothing and leave the buttons: the right person can still click.
		h.Log.Warn("approval click denied", "user", a.User, "requester", p.Requester, "agent", p.Agent,
			"session_id", p.ContextID, "task_id", p.TaskID, "action", a.ActionID, "at", h.now().UTC().Format(time.RFC3339))
		msg := fmt.Sprintf("You can't decide this one. It needs %s.", h.Config.whoMay(p.Agent, p.Requester))
		if err := h.Slack.Ephemeral(ctx, a.Channel, a.User, thread, msg); err != nil {
			h.Log.Error("post ephemeral refusal", "channel", a.Channel, "error", err)
		}
		return
	}
	verdicts := make([]bool, len(p.ToolIDs))
	switch a.ActionID {
	case ActionApprove:
		for i := range verdicts {
			verdicts[i] = true
		}
	case ActionDecideEach:
		for i := range verdicts {
			v := a.Values[decisionBlockID(i)]
			if len(v) == 0 {
				if err := h.Slack.Ephemeral(ctx, a.Channel, a.User, thread, "Choose Approve or Reject for every call, or use Approve all or Reject all."); err != nil {
					h.Log.Error("post ephemeral", "channel", a.Channel, "error", err)
				}
				return
			}
			verdicts[i] = v[0] == "approve"
		}
	}
	reason := ""
	if v := a.Values[reasonBlockID]; len(v) > 0 {
		reason = strings.TrimSpace(v[0])
	}
	// Two people can click at once, and Slack can redeliver: decide once.
	if !h.claim("approval/" + a.Channel + "/" + a.MessageTS) {
		return
	}
	h.stopWaiting(a.Channel + "/" + a.MessageTS)
	note := decisionNote(a.User, verdicts, reason)
	if reason == "" {
		reason = "Rejected in Slack by " + a.User
	}
	h.decide(ctx, a.Channel, a.MessageTS, thread, p, verdicts, a.User, note, reason)
}

// decisionNote replaces the approval message once it is decided. Calls are
// numbered in the order the message listed them.
func decisionNote(by string, verdicts []bool, reason string) string {
	approved, rejected := 0, 0
	for _, v := range verdicts {
		if v {
			approved++
		} else {
			rejected++
		}
	}
	var note string
	switch {
	case rejected == 0:
		note = fmt.Sprintf(":white_check_mark: Approved by <@%s>", by)
	case approved == 0:
		note = fmt.Sprintf(":no_entry_sign: Rejected by <@%s>", by)
	default:
		parts := make([]string, 0, len(verdicts))
		for i, v := range verdicts {
			parts = append(parts, fmt.Sprintf("%d %s", i+1, decisionWord(v)))
		}
		note = fmt.Sprintf(":ballot_box_with_check: Decided by <@%s>: %s", by, strings.Join(parts, ", "))
	}
	if reason != "" && rejected > 0 {
		note += "\nReason: " + escape(clip(reason, 500))
	}
	return note
}

// showArgs opens a modal with the full arguments of every pending call, read
// again from kagent, for whoever clicked (reading changes nothing).
func (h *Handler) showArgs(ctx context.Context, a Action, p pending) {
	thread := a.ThreadTS
	if thread == "" {
		thread = a.MessageTS
	}
	ns, name, err := splitRef(p.Agent)
	if err != nil || h.Task == nil || a.TriggerID == "" {
		return
	}
	res, err := h.Task(ctx, h.userID(p.Requester), ns, name, p.TaskID)
	if err != nil || res.Approval == nil {
		if err := h.Slack.Ephemeral(ctx, a.Channel, a.User, thread, "I couldn't read the calls from kagent. They may already be decided."); err != nil {
			h.Log.Error("post ephemeral", "channel", a.Channel, "error", err)
		}
		return
	}
	var blocks []slack.Block
	for i, t := range res.Approval.Tools {
		if len(blocks) >= 98 {
			break
		}
		blocks = append(blocks, slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, fmt.Sprintf("*%d. %s*", i+1, escape(t.Name)), false, false), nil, nil))
		pretty, _ := json.MarshalIndent(t.Args, "", "  ")
		for _, chunk := range splitRunes(strings.ReplaceAll(string(pretty), "```", strings.Repeat("'", 3)), 2900) {
			if len(blocks) >= 99 {
				break
			}
			blocks = append(blocks, slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, "```"+escape(chunk)+"```", false, false), nil, nil))
		}
	}
	view := slack.ModalViewRequest{
		Type:   slack.VTModal,
		Title:  slack.NewTextBlockObject(slack.PlainTextType, "Tool arguments", false, false),
		Close:  slack.NewTextBlockObject(slack.PlainTextType, "Close", false, false),
		Blocks: slack.Blocks{BlockSet: blocks},
	}
	if err := h.Slack.OpenView(ctx, a.TriggerID, view); err != nil {
		h.Log.Error("open arguments modal", "error", err)
	}
}

// splitRunes cuts s into pieces of at most n characters.
func splitRunes(s string, n int) []string {
	r := []rune(s)
	var out []string
	for len(r) > n {
		out = append(out, string(r[:n]))
		r = r[n:]
	}
	return append(out, string(r))
}

func decisionWord(approved bool) string {
	if approved {
		return "approved"
	}
	return "rejected"
}

// decide sends a decision for every pending call to the task's own Agent,
// replaces the buttons with note, and posts what the run does next. by is the
// Slack user (or "system:timeout") that decided.
func (h *Handler) decide(ctx context.Context, channel, messageTS, thread string, p pending, verdicts []bool, by, note, reason string) {
	// Drop the buttons first so the decision cannot be made twice.
	if err := h.Slack.UpdateMessage(ctx, channel, messageTS, note, []slack.Block{
		slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, note, false, false), nil, nil),
	}); err != nil {
		h.Log.Error("update approval message", "channel", channel, "error", err)
	}

	ns, name, err := splitRef(p.Agent)
	if err != nil {
		h.Log.Error("approval click with a bad agent", "agent", p.Agent)
		return
	}
	decisions := make([]a2a.Decision, 0, len(p.ToolIDs))
	approved := true
	for i, id := range p.ToolIDs {
		ok := i < len(verdicts) && verdicts[i]
		d := a2a.Decision{ID: id, Approved: ok}
		if !ok {
			d.RejectionReason = reason
			approved = false
		}
		decisions = append(decisions, d)
	}
	// The audit record: who decided what, on which Session and task, and when.
	h.Log.Info("approval decision", "user", by, "requester", p.Requester, "agent", p.Agent,
		"session_id", p.ContextID, "task_id", p.TaskID, "decision", decisionWord(approved), "verdicts", verdicts, "at", h.now().UTC().Format(time.RFC3339))
	// The run resumes now and can take a while: show that it is working.
	line := "Running the approved call..."
	if !approved {
		line = "Telling the agent it was rejected..."
	}
	done := h.working(ctx, channel, thread, name, line, "Working on it...")
	defer done()
	// The decision runs as the user who started the run: kagent ties a Session
	// to its user, and with perSlackUser that is the requester, not the clicker.
	resp := a2a.Response{
		Namespace: ns,
		Agent:     name,
		TaskID:    p.TaskID,
		ContextID: p.ContextID,
		MessageID: messageID(channel, messageTS+"/"+decisionWord(approved)),
		Decisions: decisions,
		Metadata:  map[string]any{"trigger": "slack", "slackChannel": channel, "slackUser": by},
	}
	var stream func(a2a.Observer) (*a2a.Result, error)
	if h.RespondStream != nil {
		stream = func(obs a2a.Observer) (*a2a.Result, error) {
			return h.RespondStream(ctx, h.userID(p.Requester), resp, obs)
		}
	}
	res, stopped, err := h.resume(ctx, channel, thread, p.Agent, p.Requester, stream, func() (*a2a.Result, error) {
		return h.Respond(ctx, h.userID(p.Requester), resp)
	})
	if err != nil {
		h.Log.Error("approval response failed", "agent", p.Agent, "error", err)
		msg := fmt.Sprintf(":warning: I couldn't send the decision to `%s`: %s", p.Agent, err)
		if h.Config.UIURL != "" {
			msg += "\nYou can still decide it in the kagent UI: " + h.Config.UIURL
		}
		h.reply(ctx, channel, thread, msg, "")
		return
	}
	// A handed-off run is not the thread's Session: follow-ups still go to
	// the agent the thread belongs to.
	if res.ContextID != "" && !p.Handoff {
		h.remember(channel+"/"+thread, p.Agent, res.ContextID)
	}
	if stopped != "" {
		h.reply(ctx, channel, thread, stoppedNote(stopped), "")
		return
	}
	h.present(ctx, channel, thread, p.Agent, p.Requester, res, p.Handoff)
}

// waiter holds the timers of one pending approval.
type waiter struct{ remind, expire *time.Timer }

// watch starts the reminder and timeout timers for the approval message ts.
func (h *Handler) watch(ctx context.Context, channel, ts, thread string, p pending) {
	h.watchAt(ctx, channel, ts, thread, p, h.now())
}

// watchAt arms the timers for an approval posted at posted, and records it
// in the wait store, so a restart can arm them again.
func (h *Handler) watchAt(ctx context.Context, channel, ts, thread string, p pending, posted time.Time) {
	remind, expire := h.Config.approvalRemind, h.Config.approvalExpire
	if ts == "" || (remind <= 0 && expire <= 0) {
		return
	}
	if thread == "" {
		thread = ts
	}
	ctx = context.WithoutCancel(ctx) // the timers outlive the event that posted the buttons
	key := channel + "/" + ts
	if h.Waits != nil {
		if err := h.Waits.put(key, waitRecord{Channel: channel, TS: ts, Thread: thread, Pending: p, Posted: posted}); err != nil {
			h.Log.Error("save pending approval", "error", err)
		}
	}
	elapsed := h.now().Sub(posted)
	left := func(d time.Duration) time.Duration {
		if l := d - elapsed; l > 0 {
			return l
		}
		return 10 * time.Millisecond
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waiting == nil {
		h.waiting = map[string]*waiter{}
	}
	w := &waiter{}
	h.waiting[key] = w
	if remind > 0 && elapsed < remind {
		w.remind = time.AfterFunc(left(remind), func() { h.remind(ctx, key, channel, thread, p) })
	}
	if expire > 0 {
		w.expire = time.AfterFunc(left(expire), func() { h.expire(ctx, key, channel, ts, thread, p) })
	}
}

// stopWaiting cancels the timers and reports whether the approval was still waiting.
func (h *Handler) stopWaiting(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	w, ok := h.waiting[key]
	if !ok {
		return false
	}
	delete(h.waiting, key)
	if h.Waits != nil {
		if err := h.Waits.delete(key); err != nil {
			h.Log.Error("forget pending approval", "error", err)
		}
	}
	if w.remind != nil {
		w.remind.Stop()
	}
	if w.expire != nil {
		w.expire.Stop()
	}
	return true
}

func (h *Handler) isWaiting(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.waiting[key]
	return ok
}

// stillPaused asks kagent whether the task still waits for approval, as it
// would not after a decision in the kagent UI. It assumes so when it cannot tell.
func (h *Handler) stillPaused(ctx context.Context, p pending) bool {
	ns, name, err := splitRef(p.Agent)
	if h.Task == nil || err != nil {
		return true
	}
	res, err := h.Task(ctx, h.userID(p.Requester), ns, name, p.TaskID)
	if err != nil {
		return true
	}
	return res.State == "TASK_STATE_INPUT_REQUIRED"
}

// remind nudges the person who may decide, in the approval's thread.
func (h *Handler) remind(ctx context.Context, key, channel, thread string, p pending) {
	if !h.isWaiting(key) || !h.stillPaused(ctx, p) {
		return
	}
	msg := fmt.Sprintf(":hourglass_flowing_sand: Still waiting for an approval on `%s`.", p.Agent)
	if who := h.Config.approverFor(p.Requester); who != "" {
		msg = "<@" + who + "> " + msg
	}
	if d := h.Config.approvalExpire; d > 0 {
		msg += fmt.Sprintf(" It is rejected if nobody decides within %s of being posted.", d)
	}
	h.Log.Info("approval reminder", "requester", p.Requester, "agent", p.Agent, "session_id", p.ContextID, "task_id", p.TaskID)
	h.reply(ctx, channel, thread, msg, "")
}

// expire rejects an approval nobody answered, so the run does not hang.
func (h *Handler) expire(ctx context.Context, key, channel, ts, thread string, p pending) {
	if !h.stopWaiting(key) || !h.claim("approval/"+key) {
		return // a click got there first
	}
	if !h.stillPaused(ctx, p) {
		note := ":information_source: Decided elsewhere (the kagent UI)."
		_ = h.Slack.UpdateMessage(ctx, channel, ts, note, []slack.Block{
			slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, note, false, false), nil, nil),
		})
		return
	}
	h.decide(ctx, channel, ts, thread, p, make([]bool, len(p.ToolIDs)), "system:timeout",
		fmt.Sprintf(":hourglass: Rejected: nobody decided within %s.", h.Config.approvalExpire),
		fmt.Sprintf("Nobody approved it in Slack within %s", h.Config.approvalExpire))
}

// approverFor is who is asked to decide a run: its requester, or for a run
// with none the configured fallback owner.
func (c *Config) approverFor(requester string) string {
	if requester != "" {
		return requester
	}
	return c.FallbackOwner
}

// canApprove reports whether clicker may decide a run that requester started.
// A run with no requester can only be decided by the fallback owner.
func (c *Config) canApprove(requester, clicker string) bool {
	if clicker == "" {
		return false
	}
	if requester == "" {
		return c.FallbackOwner != "" && clicker == c.FallbackOwner
	}
	if clicker == requester && (c.RequesterCanApprove == nil || *c.RequesterCanApprove) {
		return true
	}
	for _, u := range c.Approvers {
		if u == clicker {
			return true
		}
	}
	return false
}

func (c *Config) approverText(requester string) string {
	if requester == "" {
		if c.FallbackOwner == "" {
			return "the approval owner, and none is configured"
		}
		return "<@" + c.FallbackOwner + ">, the approval owner"
	}
	var who []string
	if c.RequesterCanApprove == nil || *c.RequesterCanApprove {
		who = append(who, fmt.Sprintf("<@%s>, who asked", requester))
	}
	approvers := append([]string(nil), c.Approvers...)
	sort.Strings(approvers)
	for _, u := range approvers {
		who = append(who, "<@"+u+">")
	}
	if len(who) == 0 {
		return "an approver, and none is configured"
	}
	return strings.Join(who, " or ")
}

// compactJSON renders v on one line and leaves <, > and & as they are, for
// escape to handle; json.Marshal would turn them into \\u003c and so on.
func compactJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimSpace(b.String())
}

// escape neutralises what Slack would treat as markup (mentions, links).
// slackLink writes u as a Slack link, labelled when label is set. The
// characters that end a link or start its label are percent-encoded, so the
// URL cannot change what the message shows.
func slackLink(u, label string) string {
	u = strings.NewReplacer("<", "%3C", ">", "%3E", "|", "%7C", " ", "%20").Replace(u)
	if label == "" {
		return "<" + u + ">"
	}
	return "<" + u + "|" + escape(label) + ">"
}

func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
