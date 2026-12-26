package webhook

import (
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
	"testing"

	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/a2a"
	"github.com/kylecrawshaw/agent-lab/triggers/bridge/internal/config"
)

func repoFile(t *testing.T, rel string) []byte {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "..", rel))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func newServer(t *testing.T) (*httptest.Server, *[]a2a.Request) {
	t.Helper()
	cfg, err := config.Parse(repoFile(t, "triggers/bridge/deploy/rules.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var sent []a2a.Request
	h := &Handler{
		Rules: cfg.Webhooks,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Dispatch: func(_ context.Context, r a2a.Request) (*a2a.Result, error) {
			sent = append(sent, r)
			return &a2a.Result{ContextID: "ctx", TaskID: "task", Text: "done"}, nil
		},
	}
	mux := http.NewServeMux()
	h.Routes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &sent
}

func TestAlertRuleRendersAlertmanagerPayload(t *testing.T) {
	srv, sent := newServer(t)
	resp, err := http.Post(srv.URL+"/webhooks/alert", "application/json", strings.NewReader(string(repoFile(t, "demo/alert.json"))))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if len(*sent) != 1 {
		t.Fatalf("sent = %d", len(*sent))
	}
	r := (*sent)[0]
	if r.Namespace != "kagent" || r.Agent != "incident-report" || r.Wait {
		t.Errorf("request = %+v", r)
	}
	for _, want := range []string{"1 alert(s), status firing", "KubePodCrashLooping (warning), firing", "namespace=demo", "pod=flaky-api", "is crash looping"} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("prompt missing %q:\n%s", want, r.Text)
		}
	}
	if strings.Contains(r.Text, "<no value>") {
		t.Errorf("prompt has unset fields:\n%s", r.Text)
	}
}

func TestAskRuleWaitsAndIdempotencyKey(t *testing.T) {
	srv, sent := newServer(t)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhooks/ask?wait=true", strings.NewReader("What is Agent Substrate?"))
	req.Header.Set("Idempotency-Key", "delivery-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var res a2a.Result
	_ = json.NewDecoder(resp.Body).Decode(&res)
	if resp.StatusCode != http.StatusOK || res.Text != "done" {
		t.Fatalf("status = %d, result = %+v", resp.StatusCode, res)
	}
	r := (*sent)[0]
	if !r.Wait || r.Text != "What is Agent Substrate?" || !strings.HasPrefix(r.MessageID, "hook-") {
		t.Errorf("request = %+v", r)
	}
}

func TestInvokeAndUnknownRule(t *testing.T) {
	srv, sent := newServer(t)
	resp, _ := http.Post(srv.URL+"/invoke/kagent/k8s-triage", "application/json", strings.NewReader(`{"prompt":"check demo"}`))
	if resp.StatusCode != http.StatusAccepted || (*sent)[0].Agent != "k8s-triage" || (*sent)[0].Text != "check demo" {
		t.Errorf("invoke: status %d, sent %+v", resp.StatusCode, *sent)
	}
	resp, _ = http.Post(srv.URL+"/webhooks/nope", "text/plain", strings.NewReader("x"))
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown rule status = %d", resp.StatusCode)
	}
}

// kagent 1.1.0 answers a blocking send that repeats an accepted messageId
// with KAGENT_REPLAY_WAIT_EXPIRED once it has waited 30 seconds for the run.
func TestRepeatedDeliveryStillRunningIs202(t *testing.T) {
	kagent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"hook-1","error":{"code":-32603,` +
			`"message":"message was accepted but the blocking replay wait expired; check the task for its result",` +
			`"data":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INTERNAL_ERROR","domain":"a2a-protocol.org",` +
			`"metadata":{"reason":"KAGENT_REPLAY_WAIT_EXPIRED","taskId":"accepted-task","timestamp":"2026-12-20T10:00:00Z"}}]}}`))
	}))
	defer kagent.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"hook-1","error":{"code":-32603,"message":"boom"}}`))
	}))
	defer broken.Close()

	call := func(gateway, query string) (int, map[string]string) {
		client := &a2a.Client{GatewayURL: gateway}
		h := &Handler{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Dispatch: func(ctx context.Context, r a2a.Request) (*a2a.Result, error) {
			return client.Send(ctx, r)
		}}
		mux := http.NewServeMux()
		h.Routes(mux)
		srv := httptest.NewServer(mux)
		defer srv.Close()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/invoke/kagent/k8s-triage"+query, strings.NewReader("check demo"))
		req.Header.Set("Idempotency-Key", "delivery-1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return resp.StatusCode, body
	}

	status, body := call(kagent.URL, "?wait=true")
	if status != http.StatusAccepted || body["status"] != "running" || body["taskId"] != "accepted-task" {
		t.Errorf("replay wait: %d %v", status, body)
	}
	if status, body = call(broken.URL, "?wait=true"); status != http.StatusBadGateway || !strings.Contains(body["error"], "boom") {
		t.Errorf("other error: %d %v", status, body)
	}
}
