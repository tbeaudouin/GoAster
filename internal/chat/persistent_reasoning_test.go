package chat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goaster/internal/localenv"
)

func savePersistentTestEnvironment(t *testing.T, values map[string]string) {
	t.Helper()
	store, err := localenv.NewStore()
	if err == nil {
		err = store.Load()
	}
	if err == nil {
		err = store.Save(values)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestPersistentPresetBillingAndRouting(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "ambient-key-must-not-be-used")
	registry := NewModelRegistryAt(filepath.Join(t.TempDir(), "openai-models.json"))
	if _, err := registry.Select(42, "sol"); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Select(42, "astra-pr"); !errors.Is(err, ErrPersistentAPIKey) {
		t.Fatalf("missing key: %v", err)
	}
	if active, err := registry.Current(42); err != nil || active.Selection.Alias != "sol" {
		t.Fatalf("preexisting selection changed: %+v %v", active, err)
	}
	savePersistentTestEnvironment(t, map[string]string{localenv.OpenAIKeyName: "offline-persistent-key"})
	if selection, err := registry.Select(42, "astra-pr"); err != nil || !selection.PersistentReasoning || selection.PresetID != "astra-pr" {
		t.Fatalf("persistent preset selection: %+v, %v", selection, err)
	}
	if active, err := registry.Current(43); err != nil || active.Selection.ID != DefaultModel || active.Selection.PersistentReasoning {
		t.Fatalf("another chat changed: %+v %v", active, err)
	}
	calls := 0
	transport := errorLoggingRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			if req.URL.String() != "https://example.invalid/responses" || req.Header.Get("Authorization") != "Bearer access-token-should-never-be-logged" {
				t.Error("scheduled turn inherited API billing")
			}
			return persistentTestResponse(200, `{"output_text":"scheduled"}`), nil
		}
		if req.URL.String() != openAIAPIURL || req.Header.Get("Authorization") != "Bearer offline-persistent-key" {
			t.Error("foreground turn did not use the protected OpenAI route")
		}
		return persistentTestResponse(200, `{"id":"resp_foreground","status":"completed","output_text":"interactive"}`), nil
	})
	provider := runtimeTestProvider(t, &http.Client{Transport: transport}, "https://example.invalid/responses")
	session := NewSession(Config{Registry: registry, ChatID: 42}, provider)
	if text, err := session.ReplyScheduled(context.Background(), "scheduled test"); err != nil || text != "scheduled" {
		t.Fatalf("scheduled turn: %q, %v", text, err)
	}
	if text, err := session.Reply(context.Background(), "foreground test"); err != nil || text != "interactive" {
		t.Fatalf("interactive turn: %q, %v", text, err)
	}
	savePersistentTestEnvironment(t, nil)
	if _, err := session.Reply(context.Background(), "missing key test"); !errors.Is(err, ErrPersistentAPIKey) || calls != 2 {
		t.Fatalf("missing key did not fail before request: %v", err)
	}
}

func persistentTestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestPersistentReasoningContinuesThroughNormalToolLoop(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const key = "offline-pinned-key"
	ctx := withPersistentTurnCredential(context.Background(), Credential{apiKeyMode: true, AccessToken: key})
	requestCount, executed := 0, 0
	replies := []string{
		`{"id":"resp_one","status":"completed","output":[{"type":"reasoning"},{"type":"clock_call"},{"type":"function_call","name":"test_probe","call_id":"call_a","arguments":"{}"}]}`,
		`{"id":"resp_two","status":"completed","output":[{"type":"function_call","name":"test_probe","call_id":"call_b","arguments":"{}"}]}`,
		`{"id":"resp_three","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"final sentinel"}]}]}`,
	}
	provider := NewCodexProvider(CredentialStore{})
	provider.httpClient = &http.Client{Transport: errorLoggingRoundTripper(func(req *http.Request) (*http.Response, error) {
		n := requestCount
		requestCount++
		if n >= len(replies) {
			t.Fatal("unexpected request replay")
		}
		if req.Method != http.MethodPost || req.URL.String() != openAIAPIURL || req.Header.Get("Authorization") != "Bearer "+key || req.GetBody != nil {
			t.Error("unsafe persistent route or replay enabled")
		}
		var body struct {
			Background, Stream, Store bool
			Model, Instructions       string
			Previous                  string `json:"previous_response_id"`
			Reasoning                 json.RawMessage
			Tools                     []map[string]any
			Input                     []codexInputItem
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Background || body.Stream || !body.Store || body.Model != persistentReasoningModel || body.Instructions == "" || string(body.Reasoning) != `{"experimental":{"persistent":{"deadline":"24h"}}}` {
			t.Error("wrong synchronous payload")
		}
		if len(body.Tools[0]) != 1 || body.Tools[0]["type"] != "clock" {
			t.Error("incorrect hosted clock schema")
		}
		if n > 0 {
			ids := []string{"resp_one", "resp_two"}
			callIDs := []string{"call_a", "call_b"}
			if body.Previous != ids[n-1] || len(body.Input) != 1 || body.Input[0].Type != "function_call_output" || body.Input[0].CallID != callIDs[n-1] || body.Input[0].Output != "offline-result" {
				t.Error("lost continuation or replayed conversation input")
			}
		} else if body.Previous != "" {
			t.Error("first request used an unrelated continuation")
		}
		return persistentTestResponse(200, replies[n]), nil
	})}
	if err := provider.RegisterTool(Tool{Name: "test_probe", Description: "A local test tool", Parameters: map[string]any{"type": "object"}, Handler: func(context.Context, string) (string, error) { executed++; return "offline-result", nil }}); err != nil {
		t.Fatal(err)
	}
	reply, err := provider.Reply(ctx, persistentReasoningModel, "offline request")
	if err != nil || reply != "final sentinel" || executed != 2 || requestCount != 3 {
		t.Fatalf("reply=%q, tools=%d, requests=%d, err=%v", reply, executed, requestCount, err)
	}
}

func TestPersistentFailuresDoNotReplayOrExposeCredentials(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
		cancel bool
	}{
		{"history", 400, `{"error":{"code":"invalid_value","param":"input[12].content[0].type","message":"No tool output found for offline-secret-content"}}`, false},
		{"private fields", 400, `{"error":{"code":"offline-secret-content","param":"input[1].offline-secret-content","message":"offline-secret-content"}}`, false},
		{"key rejected", 401, `{"error":{"code":"invalid_api_key","message":"offline-secret-content"}}`, false},
		{"redirect", 302, `{}`, false},
		{"rate limited", 429, `{"error":{"code":"rate_limit_exceeded"}}`, false},
		{"not synchronous", 200, `{"id":"resp_one","status":"queued"}`, false},
		{"cancel", 200, ``, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			base, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx := withPersistentTurnCredential(base, Credential{apiKeyMode: true, AccessToken: "offline-secret-content"})
			provider := NewCodexProvider(CredentialStore{})
			count := 0
			provider.httpClient = &http.Client{Transport: errorLoggingRoundTripper(func(req *http.Request) (*http.Response, error) {
				count++
				if test.cancel {
					cancel()
					return nil, req.Context().Err()
				}
				resp := persistentTestResponse(test.status, test.body)
				resp.Header.Set("Location", "https://example.invalid/redirect")
				return resp, nil
			})}
			var err error
			logged := captureChatDiagnostics(t, func() { _, err = ReplyWithoutTools(ctx, provider, persistentReasoningModel, "private-prompt-content") })
			if err == nil || count != 1 || strings.Contains(logged, "offline-secret-content") || strings.Contains(logged, "private-prompt-content") || strings.Contains(err.Error(), "offline-secret-content") {
				t.Fatal("failure replayed or leaked private content")
			}
			if test.status == 400 {
				expected := []string{`request_bytes="`, `input_items="`, `message_count="`}
				if test.name == "history" {
					expected = append(expected, `rejection_code="invalid_value"`, `rejected_param="input[12].content[0].type"`, `rejection_reason="tool_pairing"`)
				} else {
					expected = append(expected, `rejection_code="unrecognized"`, `rejected_param="unrecognized"`, `rejection_reason="unrecognized"`)
				}
				for _, field := range expected {
					if !strings.Contains(logged, field) {
						t.Errorf("missing %s", field)
					}
				}
			}
			if test.status == 401 && !errors.Is(err, ErrPersistentAPIKey) {
				t.Fatal("missing typed key guidance")
			}
			if test.cancel && !errors.Is(err, context.Canceled) {
				t.Fatal("cancellation was lost")
			}
		})
	}
}

func TestPersistentSessionContinuity(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	savePersistentTestEnvironment(t, map[string]string{localenv.OpenAIKeyName: "offline-key"})
	registry := NewModelRegistryAt(filepath.Join(t.TempDir(), "models.json"))
	selectModel := func(name string) {
		if _, err := registry.Select(42, name); err != nil {
			t.Fatal(err)
		}
	}
	selectModel("astra-pr")
	n := 0
	transport := errorLoggingRoundTripper(func(req *http.Request) (*http.Response, error) {
		n++
		var body struct {
			Previous string `json:"previous_response_id"`
			Input    []codexInputItem
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if n == 4 {
			if req.URL.Host != "example.invalid" {
				t.Fatal("wrong route")
			}
			return persistentTestResponse(200, `{"output_text":"standard answer"}`), nil
		}
		for _, item := range body.Input {
			if item.Role == "assistant" {
				t.Fatal("assistant replay")
			}
		}
		if n == 2 {
			if body.Previous != "resp_a" || len(body.Input) != 1 {
				t.Fatal("missing parent or duplicated history")
			}
			return persistentTestResponse(404, `{"error":{"code":"previous_response_not_found","message":"private-value"}}`), nil
		}
		if body.Previous != "" {
			t.Fatal("stale parent")
		}
		data, _ := json.Marshal(body.Input)
		if n == 3 && !strings.Contains(string(data), "first answer") {
			t.Fatal("lost history")
		}
		if n == 5 && !strings.Contains(string(data), "standard answer") {
			t.Fatal("lost switch")
		}
		if n == 6 && strings.Contains(string(data), "first answer") {
			t.Fatal("clear leaked history")
		}
		if n == 1 {
			return persistentTestResponse(200, `{"id":"resp_a","status":"completed","output_text":"first answer"}`), nil
		}
		return persistentTestResponse(200, `{"id":"resp_b","status":"completed","output_text":"next"}`), nil
	})
	s := NewSession(Config{Registry: registry, ChatID: 42}, runtimeTestProvider(t, &http.Client{Transport: transport}, "https://example.invalid/responses"))
	send := func(text string) {
		if _, err := s.Reply(context.Background(), text); err != nil {
			t.Fatal(err)
		}
	}
	send("one")
	logged := captureChatDiagnostics(t, func() { send("two") })
	if strings.Contains(logged, "private-value") || !strings.Contains(logged, "ERROR") {
		t.Fatal("unsafe or missing recovery diagnostic")
	}
	selectModel("sol")
	send("three")
	selectModel("astra-pr")
	send("four")
	send("/clear")
	send("five")
	if n != 6 {
		t.Fatal(n)
	}
	now := time.Now()
	if (persistentChain{"resp_a", now.Add(-24 * time.Hour)}).valid(now) {
		t.Fatal("expired chain")
	}
}

func TestPersistentMissingParentAfterToolStops(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := withPersistentTurnCredential(context.Background(), Credential{apiKeyMode: true, AccessToken: "offline"})
	ctx = context.WithValue(ctx, persistentLinkKey{}, persistentLink{parent: "resp_old"})
	p := NewCodexProvider(CredentialStore{})
	requests, executions := 0, 0
	p.httpClient = &http.Client{Transport: errorLoggingRoundTripper(func(req *http.Request) (*http.Response, error) {
		requests++
		if requests == 1 {
			return persistentTestResponse(200, `{"id":"resp_tool","status":"completed","output":[{"type":"function_call","name":"test_probe","call_id":"call_a","arguments":"{}"}]}`), nil
		}
		if requests != 2 {
			t.Fatal("replayed after execution")
		}
		return persistentTestResponse(404, `{"error":{"code":"previous_response_not_found"}}`), nil
	})}
	if err := p.RegisterTool(Tool{Name: "test_probe", Description: "test", Parameters: map[string]any{"type": "object"}, Handler: func(context.Context, string) (string, error) { executions++; return "done", nil }}); err != nil {
		t.Fatal(err)
	}
	_, err := p.Reply(ctx, persistentReasoningModel, "offline")
	if !errors.Is(err, errMissingParent) || executions != 1 || requests != 2 {
		t.Fatal("unexpected replay or error")
	}
}
