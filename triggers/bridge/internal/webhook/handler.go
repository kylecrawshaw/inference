// Package webhook exposes HTTP endpoints that start agent runs.
//
//	POST /webhooks/{rule}          render the rule's prompt from the request body
//	POST /invoke/{namespace}/{agent}  send the request body as the prompt, as is
//
// Both return the Session's contextId and task id as JSON. Add ?wait=true to
// hold the request open until the agent finishes and get its answer back.
// An Idempotency-Key header (or X-Request-Id) becomes the A2A message id, so a
// retried delivery does not start a second Session. A retried ?wait=true
// delivery whose first run is still going gets 202 {"status":"running"} with
// its taskId once kagent has waited 30 seconds for it.
package webhook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/config"
)

// Dispatcher sends one agent request.
type Dispatcher func(ctx context.Context, req a2a.Request) (*a2a.Result, error)

// PromptData is what a webhook rule's prompt template sees.
type PromptData struct {
	Rule string
	// Body is the request body decoded as JSON, or nil if it was not JSON.
	Body any
	// Raw is the request body as text.
	Raw string
	// Query holds the first value of each query parameter.
	Query map[string]string
}

// Handler serves the webhook routes.
type Handler struct {
	Rules    []config.WebhookRule
	Dispatch Dispatcher
	Log      *slog.Logger
}

// Routes registers the handlers on mux.
func (h *Handler) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /webhooks/{rule}", h.webhook)
	mux.HandleFunc("POST /invoke/{namespace}/{agent}", h.invoke)
	mux.HandleFunc("GET /webhooks", h.list)
}

func (h *Handler) list(w http.ResponseWriter, _ *http.Request) {
	type item struct {
		Name  string `json:"name"`
		Agent string `json:"agent"`
	}
	out := make([]item, 0, len(h.Rules))
	for _, r := range h.Rules {
		out = append(out, item{Name: r.Name, Agent: string(r.Agent)})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) webhook(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("rule")
	var rule *config.WebhookRule
	for i := range h.Rules {
		if h.Rules[i].Name == name {
			rule = &h.Rules[i]
			break
		}
	}
	if rule == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no webhook rule named " + name})
		return
	}
	raw, ok := readBody(w, r)
	if !ok {
		return
	}
	data := PromptData{Rule: name, Raw: string(raw), Query: map[string]string{}}
	for k, v := range r.URL.Query() {
		if len(v) > 0 {
			data.Query[k] = v[0]
		}
	}
	var body any
	if json.Unmarshal(raw, &body) == nil {
		data.Body = body
	}
	prompt, err := rule.Render(data)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "render prompt: " + err.Error()})
		return
	}
	if prompt == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "rendered prompt is empty"})
		return
	}
	ns, agent, _ := rule.Agent.Split()
	h.send(w, r, ns, agent, prompt, map[string]any{"trigger": "webhook", "rule": name})
}

func (h *Handler) invoke(w http.ResponseWriter, r *http.Request) {
	raw, ok := readBody(w, r)
	if !ok {
		return
	}
	prompt := strings.TrimSpace(string(raw))
	// Accept {"prompt": "..."} as well as a plain-text body.
	var asJSON struct {
		Prompt string `json:"prompt"`
	}
	if json.Unmarshal(raw, &asJSON) == nil && asJSON.Prompt != "" {
		prompt = asJSON.Prompt
	}
	if prompt == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty prompt"})
		return
	}
	h.send(w, r, r.PathValue("namespace"), r.PathValue("agent"), prompt, map[string]any{"trigger": "invoke"})
}

func (h *Handler) send(w http.ResponseWriter, r *http.Request, ns, agent, prompt string, meta map[string]any) {
	req := a2a.Request{
		Namespace: ns,
		Agent:     agent,
		Text:      prompt,
		Metadata:  meta,
		Wait:      r.URL.Query().Get("wait") == "true",
	}
	if key := firstNonEmpty(r.Header.Get("Idempotency-Key"), r.Header.Get("X-Request-Id")); key != "" {
		sum := sha256.Sum256([]byte(ns + "/" + agent + "/" + key))
		req.MessageID = "hook-" + hex.EncodeToString(sum[:])[:32]
	}
	h.Log.Info("webhook dispatch", "agent", ns+"/"+agent, "trigger", meta["trigger"], "rule", meta["rule"], "wait", req.Wait)
	res, err := h.Dispatch(r.Context(), req)
	if req.Wait && a2a.IsReplayWaitExpired(err) {
		// A repeated Idempotency-Key: kagent 1.1.0 waited 30 seconds for the
		// first delivery's run, which goes on. Nothing failed and nothing ran
		// twice, so this is the answer a delivery without wait gets.
		h.Log.Info("webhook replay still running", "agent", ns+"/"+agent, "task_id", a2a.ReplayTaskID(err))
		writeJSON(w, http.StatusAccepted, replayRunning{Status: "running", TaskID: a2a.ReplayTaskID(err)})
		return
	}
	if err != nil {
		h.Log.Error("webhook dispatch failed", "agent", ns+"/"+agent, "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	status := http.StatusAccepted
	if req.Wait {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

// replayRunning answers a repeated delivery whose first run has not finished.
type replayRunning struct {
	Status string `json:"status"`
	TaskID string `json:"taskId,omitempty"`
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read body: " + err.Error()})
		return nil, false
	}
	return raw, true
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
