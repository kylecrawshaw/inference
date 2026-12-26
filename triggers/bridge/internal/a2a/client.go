// Package a2a sends messages to kagent Agents over the A2A JSON-RPC binding.
//
// kagent 1.x serves one JSON-RPC endpoint per Agent at
// POST {gateway}/agents/{namespace}/{name}. A message without a contextId
// starts a new Session, and kagent deduplicates on messageId, so callers that
// derive the id from their input (an Event UID, a webhook delivery id) get
// at-most-once Sessions even when they retry.
package a2a

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

// protocolVersion is sent as the A2A-Version header. A request without it is
// treated as A2A 0.3, which kagent 1.x refuses with JSON-RPC error -32009.
const protocolVersion = "1.0"

// HITLExtensionURI is kagent's human-in-the-loop A2A extension. A client that
// lists it in A2A-Extensions receives a typed request when a run pauses, and
// answers on the same task (kagent docs/architecture/human-in-the-loop.md).
const HITLExtensionURI = "https://kagent.dev/extensions/hitl/v1"

const (
	hitlToolApprovalRequest  = "tool_approval_request"
	hitlToolApprovalResponse = "tool_approval_response"
	hitlAskUserRequest       = "ask_user_request"
	hitlAskUserResponse      = "ask_user_response"
	// hitlURLElicitationRequest asks the person to open a link out of band,
	// such as an MCP server's sign-in page (kagent 1.1.0, MCP URL mode
	// elicitation). It is carried by an auth-required status.
	hitlURLElicitationRequest = "url_elicitation_request"
)

// replayWaitExpired is the reason kagent 1.1.0 gives when a blocking send
// repeats a messageId whose run is still going after 30 seconds.
const replayWaitExpired = "KAGENT_REPLAY_WAIT_EXPIRED"

// Client talks to the kagent A2A gateway.
type Client struct {
	GatewayURL string
	UserID     string
	HTTP       *http.Client
	// StreamHTTP is used for streaming calls, which last as long as the run;
	// give it no overall timeout. Nil uses http.DefaultClient.
	StreamHTTP *http.Client
}

// Request describes one agent invocation.
type Request struct {
	Namespace string
	Agent     string
	MessageID string
	// ContextID continues an existing Session (for example a Slack thread).
	// Empty starts a new Session.
	ContextID string
	Text      string
	// Metadata is attached to the A2A message; kagent stores it with the Session.
	Metadata map[string]any
	// Wait blocks until the task finishes instead of returning once accepted.
	Wait bool
	// HITL activates the kagent HITL extension, so a run that pauses for a
	// tool approval returns the pending calls in Result.Approval.
	HITL bool
	// Parts are sent after the text part, for example files.
	Parts a2a.ContentParts
}

// PendingTool is one tool call that waits for a human decision. Which tools
// pause is decided by the Agent's MCP bindings (requireApproval), so nothing
// here is specific to a tool or an MCP server.
type PendingTool struct {
	ID     string         `json:"id"`
	CallID string         `json:"call_id,omitempty"`
	Name   string         `json:"name"`
	Args   map[string]any `json:"args,omitempty"`
	// URLElicitation is set when the call waits on a sign-in link (kagent
	// 1.1.0): approving the call tells kagent the person finished there.
	URLElicitation *Elicitation `json:"url_elicitation,omitempty"`
}

// Elicitation asks the person to open a link outside the conversation, such
// as an MCP server's sign-in page. Server is the name the MCP server is
// configured under in kagent, never the name it reports about itself.
type Elicitation struct {
	ID      string `json:"id"`
	Server  string `json:"server"`
	Message string `json:"message,omitempty"`
	URL     string `json:"url"`
}

// Approval is a pause for tool approval, read from an input-required task.
type Approval struct {
	Hint  string
	Tools []PendingTool
	// Subagent names the child agent whose calls these are, for a nested pause.
	Subagent string
}

// Decision is the answer to one pending tool call.
type Decision struct {
	ID              string `json:"id"`
	Approved        bool   `json:"approved"`
	RejectionReason string `json:"rejection_reason,omitempty"`
}

// QuestionItem is one question of an ask_user pause. No Choices means the
// agent wants free text; Multiple lets the person pick several choices.
type QuestionItem struct {
	Question string   `json:"question"`
	Choices  []string `json:"choices,omitempty"`
	Multiple bool     `json:"multiple,omitempty"`
}

// Question is a pause on kagent's built-in ask_user tool, read from an
// input-required task. Answers go back in the same order as Items.
type Question struct {
	ID    string
	Hint  string
	Items []QuestionItem
	// Subagent names the child agent that asked, for a nested pause.
	Subagent string
}

// Answer answers a task that paused on ask_user. Answers holds one entry per
// question, in the order asked; each entry is the chosen choices, or the
// typed text as a single element. kagent pairs them by position.
type Answer struct {
	Namespace string
	Agent     string
	MessageID string
	TaskID    string
	ContextID string
	RequestID string
	Answers   [][]string
	Metadata  map[string]any
}

// Response answers a task that paused for tool approval. It continues the same
// task and Session; kagent rejects a response that does not decide every
// pending call exactly once.
type Response struct {
	Namespace string
	Agent     string
	MessageID string
	TaskID    string
	ContextID string
	Decisions []Decision
	Metadata  map[string]any
}

// Result is the part of the A2A response a trigger cares about.
type Result struct {
	TaskID    string `json:"taskId,omitempty"`
	ContextID string `json:"contextId,omitempty"`
	State     string `json:"state,omitempty"`
	// Text is the final agent text when the call waited for completion.
	Text string `json:"text,omitempty"`
	// Approval is set when the task paused for tool approval and the request
	// could be read. It is nil for any other pause (a question for the user,
	// say) and when the client did not activate HITL.
	Approval *Approval `json:"approval,omitempty"`
	// Question is set when the task paused on ask_user and the request could
	// be read. Approval and Question are never both set.
	Question *Question `json:"question,omitempty"`
	// Elicitation is set when the task paused auth-required on one sign-in
	// link the person must open (kagent 1.1.0 URL elicitation). A link that
	// is not safe to show is dropped, and the pause then reads as text only.
	Elicitation *Elicitation `json:"elicitation,omitempty"`
	// Files are the file parts of the run's artifacts: bytes to upload, or a
	// link to pass on.
	Files []File `json:"files,omitempty"`
	// Paused lists the Sessions this run started on other Agents (with the
	// kagent API's invoke_agent tool) that came back waiting for input. The
	// run itself usually completes, so its state does not show them.
	Paused []Handoff `json:"paused,omitempty"`
}

// File is one file an agent returned.
type File struct {
	Name      string `json:"name,omitempty"`
	MediaType string `json:"mediaType,omitempty"`
	Bytes     []byte `json:"-"`
	URL       string `json:"url,omitempty"`
}

// FilePart builds an A2A part for a file sent to an agent.
func FilePart(name, mediaType string, data []byte) *a2a.Part {
	p := a2a.NewRawPart(data)
	p.Filename, p.MediaType = name, mediaType
	return p
}

// Handoff is a Session on another Agent, started by an invoke_agent tool call.
type Handoff struct {
	// Namespace and Agent are empty when the call continued a Session by id
	// and so did not name its Agent.
	Namespace string `json:"namespace,omitempty"`
	Agent     string `json:"agent,omitempty"`
	TaskID    string `json:"taskId"`
	ContextID string `json:"contextId"`
}

// invokeAgentTool is the kagent API MCP tool that starts or continues a
// Session on another Agent.
const invokeAgentTool = "invoke_agent"

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) err(agent string) error {
	return &RPCError{Agent: agent, Code: e.Code, Message: e.Message, Data: e.Data}
}

// RPCError is a JSON-RPC error an Agent's endpoint returned. Data holds the
// A2A error details, among them a google.rpc.ErrorInfo whose metadata carries
// kagent's own reason (KAGENT_SEND_NOT_ACCEPTED, KAGENT_REPLAY_WAIT_EXPIRED).
type RPCError struct {
	Agent   string
	Code    int
	Message string
	Data    json.RawMessage
}

func (e *RPCError) Error() string {
	if len(e.Data) > 0 && string(e.Data) != "null" {
		return fmt.Sprintf("a2a %s: rpc error %d: %s (%s)", e.Agent, e.Code, e.Message, strings.TrimSpace(string(e.Data)))
	}
	return fmt.Sprintf("a2a %s: rpc error %d: %s", e.Agent, e.Code, e.Message)
}

// Meta returns key from the metadata of the error's ErrorInfo details, or ""
// when it has none. a2a-go sends the details as a list; a single object is
// read too.
func (e *RPCError) Meta(key string) string {
	type detail struct {
		Metadata map[string]string `json:"metadata"`
	}
	var list []detail
	if json.Unmarshal(e.Data, &list) != nil {
		var one detail
		if json.Unmarshal(e.Data, &one) != nil {
			return ""
		}
		list = []detail{one}
	}
	for _, d := range list {
		if v := d.Metadata[key]; v != "" {
			return v
		}
	}
	return ""
}

// IsReplayWaitExpired reports kagent 1.1.0's answer to a blocking send that
// repeats a messageId whose run has not settled after 30 seconds: the message
// was accepted earlier and the run goes on (KAGENT_REPLAY_WAIT_EXPIRED). It is
// not a failure; ReplayTaskID names the task to read later.
func IsReplayWaitExpired(err error) bool {
	if err == nil {
		return false
	}
	var rpc *RPCError
	if errors.As(err, &rpc) && rpc.Meta("reason") == replayWaitExpired {
		return true
	}
	return strings.Contains(err.Error(), replayWaitExpired)
}

// ReplayTaskID returns the task id kagent puts in a KAGENT_REPLAY_WAIT_EXPIRED
// error, or "" when the error carries none.
func ReplayTaskID(err error) string {
	var rpc *RPCError
	if !IsReplayWaitExpired(err) || !errors.As(err, &rpc) {
		return ""
	}
	return rpc.Meta("taskId")
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// Endpoint returns the JSON-RPC URL for an Agent.
func (c *Client) Endpoint(namespace, agent string) string {
	return c.GatewayURL + "/agents/" + url.PathEscape(namespace) + "/" + url.PathEscape(agent)
}

// Send delivers one message and summarises the response.
func (c *Client) Send(ctx context.Context, r Request) (*Result, error) {
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(r.Text))
	if r.MessageID != "" {
		msg.ID = r.MessageID
	}
	msg.Metadata = r.Metadata
	msg.ContextID = r.ContextID
	msg.Parts = append(msg.Parts, r.Parts...)
	return c.post(ctx, r.Namespace, r.Agent, msg, r.Wait, r.HITL)
}

// Respond answers a task that paused for tool approval and waits for the run
// to finish or pause again.
func (c *Client) Respond(ctx context.Context, r Response) (*Result, error) {
	msg, err := responseMessage(r)
	if err != nil {
		return nil, err
	}
	return c.post(ctx, r.Namespace, r.Agent, msg, true, true)
}

func responseMessage(r Response) (*a2a.Message, error) {
	if r.TaskID == "" || len(r.Decisions) == 0 {
		return nil, fmt.Errorf("a2a %s: a response needs a task id and at least one decision", r.Agent)
	}
	text := "Approved"
	for _, d := range r.Decisions {
		if !d.Approved {
			text = "Rejected"
		}
	}
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))
	if r.MessageID != "" {
		msg.ID = r.MessageID
	}
	msg.TaskID = a2a.TaskID(r.TaskID)
	msg.ContextID = r.ContextID
	msg.Extensions = []string{HITLExtensionURI}
	msg.Metadata = map[string]any{}
	for k, v := range r.Metadata {
		msg.Metadata[k] = v
	}
	msg.Metadata[HITLExtensionURI] = map[string]any{
		"type":      hitlToolApprovalResponse,
		"approvals": r.Decisions,
	}
	return msg, nil
}

// Answer sends the answers to an ask_user pause on the same task and Session
// and waits for the run to finish or pause again. The caller checks the
// answers against the question first: kagent refuses an incomplete response.
func (c *Client) Answer(ctx context.Context, r Answer) (*Result, error) {
	msg, err := answerMessage(r)
	if err != nil {
		return nil, err
	}
	return c.post(ctx, r.Namespace, r.Agent, msg, true, true)
}

// AnswerStream is Answer, followed live.
func (c *Client) AnswerStream(ctx context.Context, r Answer, observe Observer) (*Result, error) {
	msg, err := answerMessage(r)
	if err != nil {
		return nil, err
	}
	return c.streamMessage(ctx, r.Namespace, r.Agent, msg, true, observe)
}

func answerMessage(r Answer) (*a2a.Message, error) {
	if r.TaskID == "" || r.RequestID == "" || len(r.Answers) == 0 {
		return nil, fmt.Errorf("a2a %s: an answer needs a task id, a request id and at least one answer", r.Agent)
	}
	answers := make([]map[string]any, 0, len(r.Answers))
	texts := make([]string, 0, len(r.Answers))
	for _, a := range r.Answers {
		if len(a) == 0 {
			return nil, fmt.Errorf("a2a %s: every question needs an answer", r.Agent)
		}
		answers = append(answers, map[string]any{"answer": a})
		texts = append(texts, strings.Join(a, ", "))
	}
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(strings.Join(texts, "; ")))
	if r.MessageID != "" {
		msg.ID = r.MessageID
	}
	msg.TaskID = a2a.TaskID(r.TaskID)
	msg.ContextID = r.ContextID
	msg.Extensions = []string{HITLExtensionURI}
	msg.Metadata = map[string]any{}
	for k, v := range r.Metadata {
		msg.Metadata[k] = v
	}
	msg.Metadata[HITLExtensionURI] = map[string]any{
		"type":    hitlAskUserResponse,
		"id":      r.RequestID,
		"answers": answers,
	}
	return msg, nil
}

// Task reads a task's current state from its Agent. A task that waits for
// tool approval comes back with Result.Approval set, as it would from Send.
func (c *Client) Task(ctx context.Context, namespace, agent, taskID string) (*Result, error) {
	if taskID == "" {
		return nil, fmt.Errorf("a2a %s: a task id is required", agent)
	}
	raw, err := c.call(ctx, namespace, agent, "GetTask", taskID, &a2a.GetTaskRequest{ID: a2a.TaskID(taskID)}, true)
	if err != nil {
		return nil, err
	}
	var task a2a.Task
	if err := json.Unmarshal(raw, &task); err != nil {
		return nil, fmt.Errorf("a2a %s: decode task: %w", agent, err)
	}
	return summarise(&task), nil
}

func (c *Client) post(ctx context.Context, namespace, agent string, msg *a2a.Message, wait, hitl bool) (*Result, error) {
	raw, err := c.call(ctx, namespace, agent, "SendMessage", msg.ID, &a2a.SendMessageRequest{
		Message: msg,
		Config:  &a2a.SendMessageConfig{ReturnImmediately: !wait},
	}, hitl)
	if err != nil {
		return nil, err
	}
	var out a2a.StreamResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("a2a %s: decode response: %w", agent, err)
	}
	return summarise(out.Event), nil
}

// call makes one JSON-RPC request to an Agent and returns the raw result.
func (c *Client) call(ctx context.Context, namespace, agent, method, id string, params any, hitl bool) (json.RawMessage, error) {
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint(namespace, agent), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("A2A-Version", protocolVersion)
	if hitl {
		req.Header.Set("A2A-Extensions", HITLExtensionURI)
	}
	if c.UserID != "" {
		req.Header.Set("X-User-Id", c.UserID)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("a2a %s: HTTP %d: %s", agent, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out rpcResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("a2a %s: decode response: %w", agent, err)
	}
	if out.Error != nil {
		return nil, out.Error.err(agent)
	}
	if len(out.Result) == 0 || string(out.Result) == "null" {
		return nil, fmt.Errorf("a2a %s: empty result", agent)
	}
	return out.Result, nil
}

func summarise(ev a2a.Event) *Result {
	switch v := ev.(type) {
	case *a2a.Task:
		res := &Result{TaskID: string(v.ID), ContextID: v.ContextID, State: string(v.Status.State)}
		var parts []string
		for _, art := range v.Artifacts {
			if t := text(art.Parts); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) == 0 && v.Status.Message != nil {
			parts = []string{text(v.Status.Message.Parts)}
		}
		res.Text = strings.Join(parts, "\n")
		switch v.Status.State {
		case a2a.TaskStateInputRequired:
			res.Approval = parseApproval(v.Status.Message)
			if res.Approval == nil {
				res.Question = parseQuestion(v.Status.Message)
			}
		case a2a.TaskStateAuthRequired:
			res.Elicitation = parseElicitation(v.Status.Message)
		}
		res.Paused = pausedHandoffs(v.Artifacts)
		res.Files = files(v.Artifacts)
		return res
	case *a2a.Message:
		return &Result{ContextID: v.ContextID, TaskID: string(v.TaskID), Text: text(v.Parts)}
	default:
		return &Result{}
	}
}

// files collects the file parts of a run's artifacts.
func files(arts []*a2a.Artifact) []File {
	var out []File
	for _, art := range arts {
		for _, p := range art.Parts {
			switch c := p.Content.(type) {
			case a2a.Raw:
				out = append(out, File{Name: p.Filename, MediaType: p.MediaType, Bytes: []byte(c)})
			case a2a.URL:
				out = append(out, File{Name: p.Filename, MediaType: p.MediaType, URL: string(c)})
			}
		}
	}
	return out
}

// text joins the text parts of one artifact or message as they are. The
// Claude and Codex harnesses stream an answer as many small parts that carry
// their own spaces and newlines, so adding a separator would break words.
func text(parts a2a.ContentParts) string {
	var b strings.Builder
	for _, p := range parts {
		if t, ok := p.Content.(a2a.Text); ok {
			b.WriteString(string(t))
		}
	}
	return strings.TrimSpace(b.String())
}

// parseApproval reads a tool_approval_request from the status message of a
// paused task, or returns nil when the pause is anything else or malformed.
// It lists whatever tools the runtime paused, from any MCP server.
func parseApproval(m *a2a.Message) *Approval {
	if m == nil {
		return nil
	}
	raw, ok := m.Metadata[HITLExtensionURI].(map[string]any)
	if !ok || raw["type"] != hitlToolApprovalRequest {
		return nil
	}
	enc, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var req struct {
		Hint   string        `json:"hint"`
		Tools  []PendingTool `json:"tools"`
		Nested *struct {
			SubagentName string        `json:"subagent_name"`
			Tools        []PendingTool `json:"tools"`
		} `json:"nested"`
	}
	if json.Unmarshal(enc, &req) != nil {
		return nil
	}
	a := &Approval{Hint: req.Hint, Tools: req.Tools}
	// kagent checks a decision against the child's tools for a nested pause.
	if req.Nested != nil && len(req.Nested.Tools) > 0 {
		a.Tools, a.Subagent = req.Nested.Tools, req.Nested.SubagentName
	}
	if len(a.Tools) == 0 {
		return nil
	}
	for i, t := range a.Tools {
		if t.ID == "" {
			return nil // a decision names every call by id
		}
		// Keep the call, which still needs a decision, but never its link
		// when it is not safe to show.
		if e := t.URLElicitation; e != nil && validElicitationURL(e.URL) != nil {
			a.Tools[i].URLElicitation = nil
		}
	}
	return a
}

// parseElicitation reads a url_elicitation_request from the status message
// of an auth-required task, or returns nil when the pause is anything else,
// malformed, or its link is not safe to show.
func parseElicitation(m *a2a.Message) *Elicitation {
	if m == nil {
		return nil
	}
	raw, ok := m.Metadata[HITLExtensionURI].(map[string]any)
	if !ok || raw["type"] != hitlURLElicitationRequest {
		return nil
	}
	enc, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var e Elicitation
	if json.Unmarshal(enc, &e) != nil || e.ID == "" || validElicitationURL(e.URL) != nil {
		return nil
	}
	return &e
}

// validElicitationURL is kagent 1.1.0's ValidateElicitationURL
// (go/api/a2a/hitl.go): a link is shown only when it is https, or http on a
// loopback host, and has a host and no user info, which would let it read as
// another host.
func validElicitationURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("URL elicitation URL is invalid: %w", err)
	}
	if parsed.Hostname() == "" || parsed.User != nil {
		return fmt.Errorf("URL elicitation URL needs a host and no user info")
	}
	switch parsed.Scheme {
	case "https":
		return nil
	case "http":
		if host := parsed.Hostname(); host == "localhost" || net.ParseIP(host).IsLoopback() {
			return nil
		}
	}
	return fmt.Errorf("URL elicitation URL must use https, or http on a loopback host")
}

// parseQuestion reads an ask_user_request from the status message of a
// paused task, or returns nil when the pause is anything else or malformed.
func parseQuestion(m *a2a.Message) *Question {
	if m == nil {
		return nil
	}
	raw, ok := m.Metadata[HITLExtensionURI].(map[string]any)
	if !ok || raw["type"] != hitlAskUserRequest {
		return nil
	}
	enc, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var req struct {
		ID        string         `json:"id"`
		Hint      string         `json:"hint"`
		Questions []QuestionItem `json:"questions"`
		Nested    *struct {
			SubagentName string `json:"subagent_name"`
		} `json:"nested"`
	}
	if json.Unmarshal(enc, &req) != nil || req.ID == "" || len(req.Questions) == 0 {
		return nil
	}
	for _, q := range req.Questions {
		if strings.TrimSpace(q.Question) == "" {
			return nil
		}
	}
	q := &Question{ID: req.ID, Hint: req.Hint, Items: req.Questions}
	if req.Nested != nil {
		q.Subagent = req.Nested.SubagentName
	}
	return q
}

// pausedHandoffs finds invoke_agent calls whose Session came back waiting for
// input. kagent records a tool call and its result as data parts: the call
// carries the arguments (which Agent), the result the Session, task and state.
// Only this structured record is read, never the model's text. A Session that
// was invoked more than once is reported by its last result.
func pausedHandoffs(arts []*a2a.Artifact) []Handoff {
	type ref struct{ ns, name string }
	calls := map[string]ref{}
	last := map[string]int{} // context id -> index in out
	var out []Handoff
	for _, art := range arts {
		for _, p := range art.Parts {
			d, ok := p.Content.(a2a.Data)
			if !ok {
				continue
			}
			m, ok := d.Value.(map[string]any)
			if !ok || m["name"] != invokeAgentTool {
				continue
			}
			id, _ := m["id"].(string)
			if args, ok := m["args"].(map[string]any); ok {
				if ag, ok := args["agent"].(map[string]any); ok {
					ns, _ := ag["namespace"].(string)
					name, _ := ag["name"].(string)
					calls[id] = ref{ns, name}
				}
				continue
			}
			resp, _ := m["response"].(map[string]any)
			o, _ := resp["output"].(map[string]any)
			if o == nil {
				continue
			}
			state, _ := o["state"].(string)
			taskID, _ := o["task_id"].(string)
			ctxID, _ := o["context_id"].(string)
			if ctxID == "" {
				ctxID, _ = o["session_id"].(string)
			}
			if ctxID == "" {
				continue
			}
			if i, seen := last[ctxID]; seen { // a later turn replaces the earlier one
				out[i].TaskID = ""
			}
			if state != string(a2a.TaskStateInputRequired) || taskID == "" {
				delete(last, ctxID)
				continue
			}
			last[ctxID] = len(out)
			out = append(out, Handoff{Namespace: calls[id].ns, Agent: calls[id].name, TaskID: taskID, ContextID: ctxID})
		}
	}
	kept := out[:0]
	for _, h := range out {
		if h.TaskID != "" {
			kept = append(kept, h)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}
