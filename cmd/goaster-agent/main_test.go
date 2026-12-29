package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"goaster/internal/artefacts"
	"goaster/internal/attachment"
	"goaster/internal/chat"
	"goaster/internal/command"
	"goaster/internal/controlsecret"
	"goaster/internal/controltransport"
	"goaster/internal/diagnostics"
	"goaster/internal/localenv"
)

type fakeProvider struct{ err error }

func readyAuth(context.Context) error { return nil }

const testControlSecret = "test-control-secret"

type streamResponseWriter struct {
	header http.Header
	write  func([]byte) (int, error)
	flush  func() error
}

func (writer streamResponseWriter) Header() http.Header { return writer.header }

func (writer streamResponseWriter) Write(data []byte) (int, error) {
	if writer.write == nil {
		return len(data), nil
	}
	return writer.write(data)
}

func (writer streamResponseWriter) WriteHeader(int) {}

func (writer streamResponseWriter) Flush() { _ = writer.FlushError() }

func (writer streamResponseWriter) FlushError() error {
	if writer.flush == nil {
		return nil
	}
	return writer.flush()
}

type streamLifecycleSession struct {
	notice string
	reply  func(context.Context, string) (string, error)
}

func (session streamLifecycleSession) Reply(ctx context.Context, message string) (string, error) {
	return session.reply(ctx, message)
}

func (session streamLifecycleSession) ReplyScheduled(ctx context.Context, message string) (string, error) {
	return session.reply(ctx, message)
}

func (session streamLifecycleSession) ReplyWithAttachments(ctx context.Context, message string, _ []attachment.Metadata) (string, error) {
	return session.reply(ctx, message)
}

func (session streamLifecycleSession) PendingModelRecoveryNotice() string { return session.notice }

func handler(provider chat.Provider, checkAuth func(context.Context) error) http.Handler {
	return handlerWithMemory(provider, nil, checkAuth)
}

func handlerWithMemory(provider chat.Provider, memory *chat.MemoryStore, checkAuth func(context.Context) error) http.Handler {
	return handlerWithMemoryAndRegistry(provider, memory, checkAuth, chat.ModelRegistry{})
}

func handlerWithMemoryAndRegistry(provider chat.Provider, memory *chat.MemoryStore, checkAuth func(context.Context) error, registry chat.ModelRegistry) http.Handler {
	return handlerWithMemoryAndRegistryWithSecret(provider, memory, checkAuth, registry, testControlSecret)
}

// A handler can read and write private state even when the provider is a fake.
func isolateAgentHome(t testing.TB) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

func testAgentStore(t *testing.T) (string, chat.CredentialStore) {
	t.Helper()
	home := t.TempDir()
	store, err := agentCredentialStore(func() (string, error) { return home, nil })
	if err != nil {
		t.Fatal(err)
	}
	return home, store
}

func (p fakeProvider) Reply(_ context.Context, _ string, message string) (string, error) {
	if p.err != nil {
		return "", p.err
	}
	return "reply to " + message, nil
}

type historyProvider struct {
	mu        sync.Mutex
	histories [][]chat.ChatMessage
}

type recordingHistoryProvider func([]chat.ChatMessage) string

type recordingModelProvider func(string) (string, error)

func (p recordingModelProvider) Reply(_ context.Context, model, _ string) (string, error) {
	return p(model)
}

func (p recordingHistoryProvider) Reply(_ context.Context, _, message string) (string, error) {
	return p([]chat.ChatMessage{{Role: "user", Content: message}}), nil
}

func (p recordingHistoryProvider) ReplyWithHistory(_ context.Context, _ string, history []chat.ChatMessage) (string, error) {
	return p(history), nil
}

func (p *historyProvider) Reply(_ context.Context, _, message string) (string, error) {
	return "reply to " + message, nil
}

func (p *historyProvider) ReplyWithHistory(_ context.Context, _ string, history []chat.ChatMessage) (string, error) {
	p.mu.Lock()
	p.histories = append(p.histories, append([]chat.ChatMessage(nil), history...))
	p.mu.Unlock()
	content, _, _ := strings.Cut(history[len(history)-1].Content, "\n\nRetained uploads index")
	return "reply to " + content, nil
}

func (p *historyProvider) snapshot() [][]chat.ChatMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	histories := make([][]chat.ChatMessage, len(p.histories))
	for i, history := range p.histories {
		histories[i] = append([]chat.ChatMessage(nil), history...)
	}
	return histories
}

type blockingHistoryProvider struct {
	mu        sync.Mutex
	active    int
	maxActive int
	callCount int
	entered   chan struct{}
	release   chan struct{}
}

func newBlockingHistoryProvider() *blockingHistoryProvider {
	return &blockingHistoryProvider{
		entered: make(chan struct{}, 4),
		release: make(chan struct{}, 4),
	}
}

func (p *blockingHistoryProvider) Reply(_ context.Context, _, message string) (string, error) {
	return "reply to " + message, nil
}

func (p *blockingHistoryProvider) ReplyWithHistory(_ context.Context, _ string, history []chat.ChatMessage) (string, error) {
	p.mu.Lock()
	p.callCount++
	p.active++
	if p.active > p.maxActive {
		p.maxActive = p.active
	}
	p.mu.Unlock()
	p.entered <- struct{}{}
	<-p.release
	p.mu.Lock()
	p.active--
	p.mu.Unlock()
	return "reply to " + history[len(history)-1].Content, nil
}

func (p *blockingHistoryProvider) maximumActive() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.maxActive
}

func postChat(t testing.TB, h http.Handler, chatID int64, message string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(struct {
		Message string `json:"message"`
		ChatID  int64  `json:"chat_id"`
	}{message, chatID})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/chat", strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(controlAuthorizationHeader, testControlSecret)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func postChatWithAttachments(t testing.TB, h http.Handler, chatID int64, message string, attachments []attachment.Incoming) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(struct {
		Message     string                `json:"message"`
		ChatID      int64                 `json:"chat_id"`
		Attachments []attachment.Incoming `json:"attachments,omitempty"`
	}{message, chatID, attachments})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/chat", strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(controlAuthorizationHeader, testControlSecret)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func postEnvironmentRequest(t testing.TB, h http.Handler, userID, chatID int64, message, filename string, data []byte) httptest.ResponseRecorder {
	t.Helper()
	attachments := []attachment.Incoming(nil)
	if data != nil {
		attachments = []attachment.Incoming{{Type: "document", Filename: filename, MIMEType: "text/plain", Size: int64(len(data)), Data: data}}
	}
	body, err := json.Marshal(struct {
		Message     string                `json:"message"`
		ChatID      int64                 `json:"chat_id"`
		UserID      int64                 `json:"user_id"`
		Attachments []attachment.Incoming `json:"attachments,omitempty"`
	}{message, chatID, userID, attachments})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/chat", bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(controlAuthorizationHeader, testControlSecret)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return *w
}

func TestAgentLoopbackHandler(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, host, contentType, body string
		provider                                    fakeProvider
		status                                      int
		want                                        string
	}{
		{name: "live", method: "GET", path: "/livez", host: "127.0.0.1:8765", status: 200, want: "ok"},
		{name: "health", method: "GET", path: "/healthz", host: "127.0.0.1:8765", status: 200, want: "ok"},
		{name: "chat", method: "POST", path: "/chat", host: "127.0.0.1:8765", contentType: "application/json", body: `{"message":"hello","chat_id":42}`, status: 200, want: `"type":"final","reply":"reply to hello`},
		{name: "reject host", method: "GET", path: "/healthz", host: "attacker.invalid", status: 403},
		{name: "reject content type", method: "POST", path: "/chat", host: "127.0.0.1:8765", contentType: "text/plain", body: `{"message":"hello"}`, status: 415},
		{name: "reject missing chat ID", method: "POST", path: "/chat", host: "127.0.0.1:8765", contentType: "application/json", body: `{"message":"hello"}`, status: 400},
		{name: "reject unknown fields", method: "POST", path: "/chat", host: "127.0.0.1:8765", contentType: "application/json", body: `{"message":"hello","extra":true}`, status: 400},
		{name: "credential error redacted", method: "POST", path: "/chat", host: "127.0.0.1:8765", contentType: "application/json", body: `{"message":"hello","chat_id":42}`, provider: fakeProvider{err: errors.New("fake-secret")}, status: 503},
		{name: "selected model error is direct", method: "POST", path: "/chat", host: "127.0.0.1:8765", contentType: "application/json", body: `{"message":"hello","chat_id":42}`, provider: fakeProvider{err: chat.ErrModelUnavailable}, status: 503, want: "model " + chat.DefaultModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateAgentHome(t)
			r := httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", tc.contentType)
			if tc.path == "/chat" {
				r.Header.Set(controlAuthorizationHeader, testControlSecret)
			}
			w := httptest.NewRecorder()
			handler(tc.provider, readyAuth).ServeHTTP(w, r)
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.want) {
				t.Errorf("status %d, body %q", w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "fake-secret") {
				t.Error("provider error exposed a fake secret")
			}
		})
	}
	checks := 0
	h := handler(fakeProvider{}, func(context.Context) error { checks++; return nil })
	for _, endpoint := range []string{"/livez", "/healthz"} {
		response := httptest.NewRecorder()
		h.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765"+endpoint, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status = %d", endpoint, response.Code)
		}
		if endpoint == "/livez" && checks != 0 {
			t.Fatal("liveness check called the credential check")
		}
	}
	if checks != 1 {
		t.Fatalf("readiness authentication checks = %d, want 1", checks)
	}
}

func TestAgentModelStreamFailureUsesSafeReference(t *testing.T) {
	isolateAgentHome(t)
	providerError := chat.ModelStreamError{
		Classification: "premature_eof",
		Cause:          errors.New("private provider body and prompt"),
	}
	result := postChat(t, handler(fakeProvider{err: providerError}, readyAuth), 42, "hello")
	reference := diagnostics.RequestReference(result.Header().Get(agentRequestReferenceHeader))
	if result.Code != http.StatusServiceUnavailable || reference == "" || result.Header().Get("X-GoAster-Error") != "model-stream" {
		t.Fatalf("model stream response = %d headers=%v body=%q", result.Code, result.Header(), result.Body.String())
	}
	if !strings.Contains(result.Body.String(), "The model stream ended before completion") || !strings.Contains(result.Body.String(), "Reference: "+reference) || strings.Contains(result.Body.String(), "private provider body") {
		t.Fatalf("unsafe model stream response = %q", result.Body.String())
	}
}

func TestAgentStreamModelFailureCarriesClassificationReferenceAndProgressOnly(t *testing.T) {
	isolateAgentHome(t)
	providerError := chat.ModelStreamError{Classification: "malformed_event", Cause: errors.New("private stream body")}
	session := streamLifecycleSession{
		notice: "safe recovery notice",
		reply:  func(context.Context, string) (string, error) { return "", providerError },
	}
	h := handlerWithMemoryAndRegistryWithSecretAndRuntime(readyAuth, chat.ModelRegistry{}, testControlSecret,
		fixedAgentSession(session), cronDeliveryQueue{})
	result := postChat(t, h, 42, "hello")
	reference := diagnostics.RequestReference(result.Header().Get(agentRequestReferenceHeader))
	body := result.Body.String()
	if result.Code != http.StatusOK || reference == "" || !strings.Contains(body, `"type":"error"`) || !strings.Contains(body, `"classification":"malformed_event"`) || !strings.Contains(body, `"reference":"`+reference+`"`) || !strings.Contains(body, `"tool_started":false`) || !strings.Contains(body, `"tool_completed":false`) {
		t.Fatalf("stream model failure = %d headers=%v body=%q", result.Code, result.Header(), body)
	}
	if strings.Contains(body, "private stream body") || strings.Contains(body, "arguments") || strings.Contains(body, "result") {
		t.Fatalf("stream model failure exposed private details = %q", body)
	}
}

func TestAgentBrokenNDJSONStreamCancelsBeforeFurtherWork(t *testing.T) {
	isolateAgentHome(t)
	for _, test := range []struct {
		name       string
		initial    bool
		flush      bool
		wantEvent  string
		wantPhase  string
		wantOutput string
	}{
		{name: "initial notice encode", initial: true, wantEvent: "model_recovery", wantPhase: "initial_notice"},
		{name: "initial notice flush", initial: true, flush: true, wantEvent: "model_recovery", wantPhase: "initial_notice", wantOutput: `"type":"model_recovery"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			writer := streamResponseWriter{header: make(http.Header)}
			if test.flush {
				writer.write = func(data []byte) (int, error) {
					return output.Write(data)
				}
				writer.flush = func() error { return syscall.EPIPE }
			} else {
				writer.write = func([]byte) (int, error) { return 0, syscall.EPIPE }
			}
			sideEffects := 0
			replies := 0
			session := streamLifecycleSession{
				notice: testNotice(test.initial),
				reply: func(ctx context.Context, _ string) (string, error) {
					replies++
					if err := ctx.Err(); err != nil {
						return "", err
					}
					sideEffects++
					return "reply", nil
				},
			}
			h := handlerWithMemoryAndRegistryWithSecretAndRuntime(readyAuth, chat.ModelRegistry{}, testControlSecret,
				fixedAgentSession(session), cronDeliveryQueue{})
			request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/chat", strings.NewReader(`{"chat_id":42,"message":"run"}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set(controlAuthorizationHeader, testControlSecret)
			var logs strings.Builder
			restore := diagnostics.SetOutput(&logs)
			h.ServeHTTP(writer, request)
			restore()

			if (test.initial && replies != 0) || sideEffects != 0 {
				t.Fatalf("work continued after broken stream: replies=%d side_effects=%d", replies, sideEffects)
			}
			if !test.initial && replies != 1 {
				t.Fatalf("tool turn calls = %d, want 1", replies)
			}
			operation := "agent.chat.stream_encode"
			if test.flush {
				operation = "agent.chat.stream_flush"
			}
			if strings.Count(logs.String(), "ERROR operation="+operation) != 1 ||
				!strings.Contains(logs.String(), `event="`+test.wantEvent+`"`) ||
				!strings.Contains(logs.String(), `phase="`+test.wantPhase+`"`) ||
				!strings.Contains(logs.String(), "broken pipe") {
				t.Fatalf("stream diagnostic = %q", logs.String())
			}
			if strings.Contains(logs.String(), "private") || strings.Contains(output.String(), `"type":"error"`) || strings.Contains(output.String(), `"type":"final"`) {
				t.Fatalf("unsafe or late stream data: logs=%q output=%q", logs.String(), output.String())
			}
			if test.wantOutput != "" && !strings.Contains(output.String(), test.wantOutput) {
				t.Fatalf("stream output = %q, missing %q", output.String(), test.wantOutput)
			}
		})
	}
}

func testNotice(initial bool) string {
	if initial {
		return "safe model recovery notice"
	}
	return ""
}

func TestServeRejectsInvalidConfiguredControlSecretBeforeStartup(t *testing.T) {
	t.Setenv(controlsecret.ValueEnv, "")
	t.Setenv(controlsecret.FileEnv, filepath.Join(t.TempDir(), "missing-control-secret"))
	if err := serve(chat.CredentialStore{}); err == nil || err.Error() != "control secret configuration is invalid" {
		t.Fatalf("serve() error = %v; want invalid control secret", err)
	}
}

func TestAgentChatRequiresDeploymentSecretBeforeUsingForgedChatID(t *testing.T) {
	isolateAgentHome(t)
	providerCalls := 0
	provider := inspectingProvider(func(context.Context, string) (string, error) {
		providerCalls++
		return "unexpected", nil
	})
	h := handlerWithMemoryAndRegistryWithSecret(provider, nil, readyAuth, chat.ModelRegistry{}, "control-secret")
	post := func(secret string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/chat", strings.NewReader(`{"chat_id":999,"message":"continue"}`))
		request.Header.Set("Content-Type", "application/json")
		if secret != "" {
			request.Header.Set(controlAuthorizationHeader, secret)
		}
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		return response
	}
	for _, secret := range []string{"", "wrong-secret"} {
		if response := post(secret); response.Code != http.StatusUnauthorized {
			t.Fatalf("forged chat_id with secret %q status = %d, body = %q", secret, response.Code, response.Body.String())
		}
	}
	if providerCalls != 0 {
		t.Fatalf("unauthenticated forged chat_id reached provider: calls=%d", providerCalls)
	}
	if response := post("control-secret"); response.Code != http.StatusOK {
		t.Fatalf("authenticated chat status = %d, body = %q", response.Code, response.Body.String())
	}
}

func TestAgentSessionsReuseHistoryAndIsolateChats(t *testing.T) {
	isolateAgentHome(t)
	provider := &historyProvider{}
	h := handler(provider, readyAuth)
	if response := postChat(t, h, 101, "first"); response.Code != http.StatusOK {
		t.Fatalf("first chat status = %d, body = %q", response.Code, response.Body.String())
	}
	if response := postChat(t, h, 202, "other"); response.Code != http.StatusOK {
		t.Fatalf("other chat status = %d, body = %q", response.Code, response.Body.String())
	}
	// Recreate the handler and its entire session cache, retaining only the test home.
	h = handler(provider, readyAuth)
	if response := postChat(t, h, 101, "second"); response.Code != http.StatusOK {
		t.Fatalf("second chat status = %d, body = %q", response.Code, response.Body.String())
	}

	histories := provider.snapshot()
	want := [][]chat.ChatMessage{
		{{Role: "user", Content: "first"}},
		{{Role: "user", Content: "other"}},
		{
			{Role: "user", Content: "first"},
			{Role: "assistant", Content: "reply to first"},
			{Role: "user", Content: "second"},
		},
	}
	if len(histories) != len(want) {
		t.Fatalf("provider calls = %d, want %d: %#v", len(histories), len(want), histories)
	}
	for i := range want {
		if len(histories[i]) != len(want[i]) {
			t.Fatalf("history %d = %#v, want %#v", i, histories[i], want[i])
		}
		for j := range want[i] {
			histories[i][j].Content, _, _ = strings.Cut(histories[i][j].Content, "\n\nRetained uploads index")
			if histories[i][j] != want[i][j] {
				t.Fatalf("history %d message %d = %#v, want %#v", i, j, histories[i][j], want[i][j])
			}
		}
	}
}

func TestAgentClearIsChatScopedAndWorksWithoutAuthentication(t *testing.T) {
	isolateAgentHome(t)
	var histories [][]chat.ChatMessage
	provider := recordingHistoryProvider(func(history []chat.ChatMessage) string {
		snapshot := append([]chat.ChatMessage(nil), history...)
		histories = append(histories, snapshot)
		return "reply to " + history[len(history)-1].Content
	})
	authAvailable := true
	checkAuth := func(context.Context) error {
		if !authAvailable {
			return errors.New("private credential detail")
		}
		return nil
	}
	h := handler(provider, checkAuth)
	for _, request := range []struct {
		chatID  int64
		message string
	}{
		{101, "first private message"},
		{-100200, "first group message"},
	} {
		if response := postChat(t, h, request.chatID, request.message); response.Code != http.StatusOK {
			t.Fatalf("initial chat %d status = %d, body = %q", request.chatID, response.Code, response.Body.String())
		}
	}

	authAvailable = false
	malformed := postChat(t, h, 101, "/clear extra")
	if malformed.Code != http.StatusOK || !strings.Contains(malformed.Body.String(), `"reply":"Usage: /clear [n]"`) {
		t.Fatalf("malformed clear response = %d %q", malformed.Code, malformed.Body.String())
	}
	unavailable := postChat(t, h, 101, "provider request")
	if unavailable.Code != http.StatusServiceUnavailable || strings.Contains(unavailable.Body.String(), "private credential detail") {
		t.Fatalf("normal request while unauthenticated = %d %q", unavailable.Code, unavailable.Body.String())
	}
	authAvailable = true
	if response := postChat(t, h, 101, "before clear followup"); response.Code != http.StatusOK {
		t.Fatalf("followup after malformed clear status = %d", response.Code)
	}
	if response := postChat(t, h, -100200, "group followup"); response.Code != http.StatusOK {
		t.Fatalf("group followup status = %d", response.Code)
	}

	authAvailable = false
	h = handler(provider, checkAuth)
	recent := postChat(t, h, 101, "/clear 1")
	if recent.Code != http.StatusOK || !strings.Contains(recent.Body.String(), "Removed 1 recent user turn") {
		t.Fatalf("counted clear response = %d %q", recent.Code, recent.Body.String())
	}
	h = handler(provider, checkAuth)
	cleared := postChat(t, h, 101, "/clear")
	if cleared.Code != http.StatusOK || !strings.Contains(cleared.Body.String(), `"reply":"Conversation history cleared. Retained uploads cleared."`) {
		t.Fatalf("clear response = %d %q", cleared.Code, cleared.Body.String())
	}
	authAvailable = true
	h = handler(provider, checkAuth)
	if response := postChat(t, h, 101, "after clear"); response.Code != http.StatusOK {
		t.Fatalf("post-clear chat status = %d", response.Code)
	}
	if response := postChat(t, h, -100200, "group after clear"); response.Code != http.StatusOK {
		t.Fatalf("other chat status = %d", response.Code)
	}

	want := [][]chat.ChatMessage{
		{{Role: "user", Content: "first private message"}},
		{{Role: "user", Content: "first group message"}},
		{
			{Role: "user", Content: "first private message"},
			{Role: "assistant", Content: "reply to first private message"},
			{Role: "user", Content: "before clear followup"},
		},
		{
			{Role: "user", Content: "first group message"},
			{Role: "assistant", Content: "reply to first group message"},
			{Role: "user", Content: "group followup"},
		},
		{{Role: "user", Content: "after clear"}},
		{
			{Role: "user", Content: "first group message"},
			{Role: "assistant", Content: "reply to first group message"},
			{Role: "user", Content: "group followup"},
			{Role: "assistant", Content: "reply to group followup"},
			{Role: "user", Content: "group after clear"},
		},
	}
	if len(histories) != len(want) {
		t.Fatalf("provider histories = %#v, want %#v", histories, want)
	}
	for index := range want {
		for j := range histories[index] {
			histories[index][j].Content, _, _ = strings.Cut(histories[index][j].Content, "\n\nRetained uploads index")
		}
		if !reflect.DeepEqual(histories[index], want[index]) {
			t.Fatalf("history %d = %#v, want %#v", index, histories[index], want[index])
		}
	}
}

type inspectingProvider func(context.Context, string) (string, error)

func (p inspectingProvider) Reply(ctx context.Context, _ string, message string) (string, error) {
	return p(ctx, message)
}

type promptContextProvider struct {
	mu      sync.Mutex
	memory  chat.MemoryContext
	history []chat.ChatMessage
}

func (p *promptContextProvider) Reply(ctx context.Context, model, message string) (string, error) {
	return p.ReplyWithHistory(ctx, model, []chat.ChatMessage{{Role: "user", Content: message}})
}

func (p *promptContextProvider) ReplyWithHistory(ctx context.Context, _ string, history []chat.ChatMessage) (string, error) {
	p.mu.Lock()
	p.memory = chat.MemoryContextFromContext(ctx)
	p.history = append([]chat.ChatMessage(nil), history...)
	p.mu.Unlock()
	return "PROMPT_OK", nil
}

func (p *promptContextProvider) snapshot() (chat.MemoryContext, []chat.ChatMessage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.memory, append([]chat.ChatMessage(nil), p.history...)
}

func TestAgentPromptUsesRuntimeSkillsAndMemorySetup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	working, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOASTER_STARTER_DIR", filepath.Join(filepath.Dir(filepath.Dir(working)), "skills"))

	provider := &promptContextProvider{}
	var output bytes.Buffer
	if err := runAgentPrompt(context.Background(), "Reply with exactly PROMPT_OK.", &output, provider); err != nil {
		t.Fatalf("runAgentPrompt: %v", err)
	}
	if output.String() != "PROMPT_OK\n" {
		t.Fatalf("prompt output = %q, want exact reply", output.String())
	}
	memory, history := provider.snapshot()
	starterMemory, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(working)), "skills", "MEMORY.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(starterMemory) == 0 || !strings.Contains(memory.LongTerm, string(starterMemory)) {
		t.Fatalf("runtime memory was not passed to the provider: %+v", memory)
	}
	if !reflect.DeepEqual(history, []chat.ChatMessage{{Role: "user", Content: "Reply with exactly PROMPT_OK."}}) {
		t.Fatalf("provider history = %#v, want only the current prompt", history)
	}
	if err := runAgentPrompt(context.Background(), "another prompt", io.Discard, provider); err != nil {
		t.Fatal(err)
	}
	memory, history = provider.snapshot()
	if !strings.Contains(memory.LongTerm, string(starterMemory)) || !reflect.DeepEqual(history, []chat.ChatMessage{{Role: "user", Content: "another prompt"}}) {
		t.Fatal("one-shot prompt lost Markdown memory or recovered a prior turn")
	}
	for _, dir := range []string{filepath.Join(home, ".goaster", "artefacts", "state", "sessions"), filepath.Join(home, ".goaster", "telegram-sessions")} {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("one-shot prompt unexpectedly opened conversation storage")
		}
	}
	metadata, err := artefacts.Discover()
	if err != nil || !strings.Contains(metadata, "name: goaster-build-test") {
		t.Fatalf("runtime skill metadata = %q, error = %v", metadata, err)
	}
	if info, err := os.Stat(filepath.Join(home, ".goaster", "artefacts", "skills", "goaster-build-test", "META.md")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("installed runtime skill metadata = %v", err)
	}
}

func attachmentPath(message string) string {
	_, path, ok := strings.Cut(message, "local_path: ")
	if !ok {
		return ""
	}
	path, _, _ = strings.Cut(path, "\n")
	return path
}

func TestAgentCreatesPrivateAttachmentForTurn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	tempRoot := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("TMP", tempRoot)
	} else {
		t.Setenv("TMPDIR", tempRoot)
	}
	data := []byte("attachment text")
	item := attachment.Incoming{Type: "document", Filename: "notes.txt", MIMEType: "text/plain", Size: int64(len(data)), Data: data}
	var pathName string
	provider := inspectingProvider(func(ctx context.Context, message string) (string, error) {
		pathName = attachmentPath(message)
		if filepath.Dir(filepath.Dir(pathName)) != tempRoot {
			t.Fatalf("attachment not in agent temporary directory: %q", pathName)
		}
		if got, err := os.ReadFile(pathName); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("agent attachment = %q, error = %v", got, err)
		}
		fileInfo, err := os.Stat(pathName)
		if err != nil || fileInfo.Mode().Perm() != 0600 {
			t.Fatalf("attachment file mode or stat error: %v, %v", fileInfo, err)
		}
		dirInfo, err := os.Stat(filepath.Dir(pathName))
		if err != nil || dirInfo.Mode().Perm() != 0700 {
			t.Fatalf("attachment directory mode or stat error: %v, %v", dirInfo, err)
		}
		cmd := "cat -- '" + strings.ReplaceAll(pathName, "'", "'\\''") + "'"
		if runtime.GOOS == "windows" {
			cmd = "Get-Content -Raw -LiteralPath '" + strings.ReplaceAll(pathName, "'", "''") + "'"
		}
		result, err := command.Execute(ctx, command.Request{Command: cmd})
		if err != nil || !strings.Contains(result.Stdout, string(data)) {
			t.Fatalf("shell could not read attachment: %+v, %v", result, err)
		}
		return "document read", nil
	})
	h := handler(provider, readyAuth)
	response := postChatWithAttachments(t, h, 404, "", []attachment.Incoming{item})
	if response.Code != http.StatusOK {
		t.Fatalf("media-only request status = %d, body = %q", response.Code, response.Body.String())
	}
	if pathName == "" {
		t.Fatal("provider did not receive a local attachment path")
	}
	if _, err := os.Stat(filepath.Dir(pathName)); !os.IsNotExist(err) {
		t.Fatalf("agent did not clean up its attachment directory: %v", err)
	}
	if response := postChat(t, h, 405, ""); response.Code != http.StatusBadRequest {
		t.Fatalf("empty request without attachment status = %d, want 400", response.Code)
	}
}

func TestAgentRecognizesImageDocumentAndMakesItReadable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	item := attachment.Incoming{Type: "document", Filename: "image.txt", MIMEType: "text/plain", Size: int64(data.Len()), Data: data.Bytes()}
	var pathName string
	provider := inspectingProvider(func(_ context.Context, message string) (string, error) {
		pathName = attachmentPath(message)
		if !strings.Contains(message, "type: image") || !strings.Contains(message, "mime_type: image/png") {
			t.Fatalf("image document classified incorrectly: %q", message)
		}
		metadata := attachment.Metadata{Type: "image", Filename: item.Filename, Path: pathName, MIMEType: "image/png", Size: item.Size}
		dataURL, err := attachment.ReadImageDataURL(metadata)
		if err != nil || !strings.HasPrefix(dataURL, "data:image/png;base64,") {
			t.Fatalf("agent image unavailable for input_image: %q %v", dataURL, err)
		}
		return "image read", nil
	})
	response := postChatWithAttachments(t, handler(provider, readyAuth), 1, "", []attachment.Incoming{item})
	if response.Code != http.StatusOK || pathName == "" {
		t.Fatalf("image request status = %d, body = %q", response.Code, response.Body.String())
	}
	if _, err := os.Stat(filepath.Dir(pathName)); !os.IsNotExist(err) {
		t.Fatalf("image directory remains after the turn: %v", err)
	}
}

func TestAgentRejectsUntrustedAttachmentMetadata(t *testing.T) {
	h := handler(fakeProvider{}, readyAuth)
	for name, body := range map[string]string{
		"path authority":                `{"chat_id":1,"attachments":[{"type":"document","filename":"x","size":1,"data":"eA==","path":"/etc/passwd"}]}`,
		"unsafe filename":               `{"chat_id":1,"attachments":[{"type":"document","filename":"../x","size":1,"data":"eA=="}]}`,
		"reserved environment filename": `{"chat_id":1,"message":"inspect","attachments":[{"type":"document","filename":"goaster.env","mime_type":"text/plain","size":1,"data":"eA=="}]}`,
		"wrong size":                    `{"chat_id":1,"attachments":[{"type":"document","filename":"x","size":2,"data":"eA=="}]}`,
		"missing data":                  `{"chat_id":1,"attachments":[{"type":"document","filename":"x","size":0}]}`,
		"bad base64":                    `{"chat_id":1,"attachments":[{"type":"document","filename":"x","size":1,"data":"%%%"}]}`,
		"invalid mime":                  `{"chat_id":1,"attachments":[{"type":"document","filename":"x","mime_type":"text/plain\nextra","size":1,"data":"eA=="}]}`,
		"multiple":                      `{"chat_id":1,"attachments":[{"type":"document","filename":"x","size":1,"data":"eA=="},{"type":"document","filename":"y","size":1,"data":"eQ=="}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/chat", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set(controlAuthorizationHeader, testControlSecret)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %q", w.Code, w.Body.String())
			}
		})
	}
	invalidImage := attachment.Incoming{Type: "image", Filename: "x.png", Size: 3, Data: []byte("bad")}
	if response := postChatWithAttachments(t, h, 1, "", []attachment.Incoming{invalidImage}); response.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("invalid image status = %d, body = %q", response.Code, response.Body.String())
	}
}

func TestAgentAttachmentAndEnvelopeSizeLimits(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	h := handler(inspectingProvider(func(context.Context, string) (string, error) { return "ok", nil }), readyAuth)
	data := bytes.Repeat([]byte("x"), int(attachment.MaxBytes)+1)
	item := attachment.Incoming{Type: "document", Filename: "large.bin", Size: attachment.MaxBytes, Data: data[:attachment.MaxBytes]}
	if response := postChatWithAttachments(t, h, 1, "read", []attachment.Incoming{item}); response.Code != http.StatusOK {
		t.Fatalf("20 MiB attachment status = %d, body = %q", response.Code, response.Body.String())
	}
	item.Data, item.Size = data, int64(len(data))
	if response := postChatWithAttachments(t, h, 1, "read", []attachment.Incoming{item}); response.Code != http.StatusBadRequest {
		t.Fatalf("oversized attachment status = %d", response.Code)
	}
	// The old 1 MiB body limit remains in force for text-only requests.
	body := `{"chat_id":1,"message":"` + strings.Repeat("x", int(maxChatEnvelopeBytes)) + `"}`
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/chat", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(controlAuthorizationHeader, testControlSecret)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("oversized text-only request status = %d", w.Code)
	}
}

func TestEnvironmentProposalIsChatBoundAndUpsertsWithoutLeakingValues(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	store := localenv.NewStoreAt(filepath.Join(home, ".goaster", "env"))
	if err := store.Save(map[string]string{"EXISTING": "old-secret", "UNRELATED": "keep-secret"}); err != nil {
		t.Fatal(err)
	}
	h := handler(fakeProvider{}, readyAuth)
	postEnvironment := func(userID, chatID int64, message string, data []byte) httptest.ResponseRecorder {
		attachments := []attachment.Incoming(nil)
		if data != nil {
			attachments = []attachment.Incoming{{Type: "document", Filename: "goaster.env", MIMEType: "text/plain", Size: int64(len(data)), Data: data}}
		}
		body, err := json.Marshal(struct {
			Message     string                `json:"message"`
			ChatID      int64                 `json:"chat_id"`
			UserID      int64                 `json:"user_id"`
			Attachments []attachment.Incoming `json:"attachments,omitempty"`
		}{message, chatID, userID, attachments})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/chat", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(controlAuthorizationHeader, testControlSecret)
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		return *response
	}

	invalid := postEnvironment(42, 101, environmentCommand, []byte("DUPLICATE=first\nDUPLICATE=second\n"))
	if invalid.Code != http.StatusOK || !strings.Contains(invalid.Body.String(), "unique KEY=VALUE") || strings.Contains(invalid.Body.String(), "first") || strings.Contains(invalid.Body.String(), "second") {
		t.Fatalf("invalid environment response = %d %q", invalid.Code, invalid.Body.String())
	}

	secretValues := []string{"updated-secret", "new-secret"}
	preview := postEnvironment(42, 101, environmentCommand, []byte("EXISTING="+secretValues[0]+"\nADDED="+secretValues[1]+"\n"))
	if preview.Code != http.StatusOK {
		t.Fatalf("preview status = %d, body = %q", preview.Code, preview.Body.String())
	}
	for _, want := range []string{"values hidden", "Added: ADDED", "Modified: EXISTING", "Reply exactly ACCEPT"} {
		if !strings.Contains(preview.Body.String(), want) {
			t.Errorf("preview missing %q: %q", want, preview.Body.String())
		}
	}
	for _, secret := range append(secretValues, "old-secret", "keep-secret") {
		if strings.Contains(preview.Body.String(), secret) {
			t.Errorf("preview exposed environment value %q", secret)
		}
	}

	wrongUser := postEnvironment(99, 101, environmentAcceptCommand, nil)
	if wrongUser.Code != http.StatusOK || !strings.Contains(wrongUser.Body.String(), "No environment proposal is pending") {
		t.Fatalf("unbound user acceptance response = %d %q", wrongUser.Code, wrongUser.Body.String())
	}
	wrongChat := postEnvironment(42, 202, environmentAcceptCommand, nil)
	if wrongChat.Code != http.StatusOK || !strings.Contains(wrongChat.Body.String(), "No environment proposal is pending") {
		t.Fatalf("unbound chat acceptance response = %d %q", wrongChat.Code, wrongChat.Body.String())
	}
	unchanged := localenv.NewStoreAt(filepath.Join(home, ".goaster", "env"))
	if err := unchanged.Load(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(unchanged.Values(), map[string]string{"EXISTING": "old-secret", "UNRELATED": "keep-secret"}) {
		t.Fatal("unbound acceptance changed saved settings")
	}

	applied := postEnvironment(42, 101, environmentAcceptCommand, nil)
	if applied.Code != http.StatusOK {
		t.Fatalf("acceptance status = %d, body = %q", applied.Code, applied.Body.String())
	}
	for _, want := range []string{"saved locally", "Added: ADDED", "Modified: EXISTING", "subsequent GoAster shell commands", "may require a restart", "no services were restarted"} {
		if !strings.Contains(applied.Body.String(), want) {
			t.Errorf("applied response missing %q: %q", want, applied.Body.String())
		}
	}
	for _, secret := range append(secretValues, "old-secret", "keep-secret") {
		if strings.Contains(applied.Body.String(), secret) {
			t.Errorf("applied response exposed environment value %q", secret)
		}
	}
	loaded := localenv.NewStoreAt(filepath.Join(home, ".goaster", "env"))
	if err := loaded.Load(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded.Values(), map[string]string{"EXISTING": "updated-secret", "ADDED": "new-secret", "UNRELATED": "keep-secret"}) {
		t.Fatal("upsert did not preserve unrelated settings")
	}
	runtimeValues, err := runtimeEnvironment()
	if err != nil || !reflect.DeepEqual(runtimeValues, loaded.Values()) {
		t.Fatal("runtime environment did not reload saved settings")
	}
	replayed := postEnvironment(42, 101, environmentAcceptCommand, nil)
	if replayed.Code != http.StatusOK || !strings.Contains(replayed.Body.String(), "No environment proposal is pending") {
		t.Fatalf("replayed acceptance response = %d %q", replayed.Code, replayed.Body.String())
	}
}

func TestEnvironmentProposalRejectsStaleSettingsAndRequiresFreshPreview(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, ".goaster", "env")
	initial := localenv.NewStoreAt(path)
	if err := initial.Save(map[string]string{"BASE": "old", "UNRELATED": "keep"}); err != nil {
		t.Fatal(err)
	}
	h := handler(fakeProvider{}, readyAuth)
	proposal := []byte("BASE=new\nADDED=secret\n")
	preview := postEnvironmentRequest(t, h, 42, 101, environmentCommand, environmentFilename, proposal)
	if !strings.Contains(preview.Body.String(), "Reply exactly ACCEPT") {
		t.Fatalf("preview = %q", preview.Body.String())
	}
	other := localenv.NewStoreAt(path)
	if err := other.Load(); err != nil {
		t.Fatal(err)
	}
	otherValues := other.Values()
	otherValues["OTHER"] = "changed"
	if err := other.Save(otherValues); err != nil {
		t.Fatal(err)
	}

	stale := postEnvironmentRequest(t, h, 42, 101, environmentAcceptCommand, environmentFilename, nil)
	if !strings.Contains(stale.Body.String(), "changed since this preview") || !strings.Contains(stale.Body.String(), "fresh proposal") {
		t.Fatalf("stale acceptance = %q", stale.Body.String())
	}
	loaded := localenv.NewStoreAt(path)
	if err := loaded.Load(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded.Values(), map[string]string{"BASE": "old", "UNRELATED": "keep", "OTHER": "changed"}) {
		t.Fatalf("stale acceptance changed settings: %v", loaded.Values())
	}
	replayed := postEnvironmentRequest(t, h, 42, 101, environmentAcceptCommand, environmentFilename, nil)
	if !strings.Contains(replayed.Body.String(), "No environment proposal is pending") {
		t.Fatalf("stale proposal remained actionable: %q", replayed.Body.String())
	}

	fresh := postEnvironmentRequest(t, h, 42, 101, environmentCommand, environmentFilename, proposal)
	if !strings.Contains(fresh.Body.String(), "Reply exactly ACCEPT") {
		t.Fatalf("fresh preview = %q", fresh.Body.String())
	}
	applied := postEnvironmentRequest(t, h, 42, 101, environmentAcceptCommand, environmentFilename, nil)
	if !strings.Contains(applied.Body.String(), "saved locally") {
		t.Fatalf("fresh acceptance = %q", applied.Body.String())
	}
	if err := loaded.Load(); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"BASE": "new", "ADDED": "secret", "UNRELATED": "keep", "OTHER": "changed"}
	if !reflect.DeepEqual(loaded.Values(), want) {
		t.Fatalf("fresh acceptance values = %v, want %v", loaded.Values(), want)
	}
}

func TestRejectedEnvironmentReplacementInvalidatesOlderProposal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, ".goaster", "env")
	initial := localenv.NewStoreAt(path)
	if err := initial.Save(map[string]string{"KEEP": "old"}); err != nil {
		t.Fatal(err)
	}
	h := handler(fakeProvider{}, readyAuth)
	preview := postEnvironmentRequest(t, h, 42, 101, environmentCommand, environmentFilename, []byte("REPLACED=new-secret\n"))
	if !strings.Contains(preview.Body.String(), "Reply exactly ACCEPT") {
		t.Fatalf("preview = %q", preview.Body.String())
	}
	rejected := postEnvironmentRequest(t, h, 42, 101, environmentCommand, environmentFilename, []byte("DUPLICATE=one\nDUPLICATE=two\n"))
	if !strings.Contains(rejected.Body.String(), "file was rejected") {
		t.Fatalf("rejected replacement = %q", rejected.Body.String())
	}
	accept := postEnvironmentRequest(t, h, 42, 101, environmentAcceptCommand, environmentFilename, nil)
	if !strings.Contains(accept.Body.String(), "No environment proposal is pending") {
		t.Fatalf("rejected replacement left proposal actionable: %q", accept.Body.String())
	}
	loaded := localenv.NewStoreAt(path)
	if err := loaded.Load(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded.Values(), map[string]string{"KEEP": "old"}) {
		t.Fatalf("rejected replacement changed settings: %v", loaded.Values())
	}
}

func TestMalformedEnvironmentCommandsNeverReachTheModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	providerCalls := 0
	h := handler(inspectingProvider(func(context.Context, string) (string, error) {
		providerCalls++
		return "unexpected model reply", nil
	}), readyAuth)

	for _, tc := range []struct {
		name, message string
		data          []byte
		want          string
		unwanted      string
	}{
		{name: "newline command", message: "/env\nwith extra", data: []byte("SECRET=newline-secret\n"), want: "goaster.env", unwanted: "newline-secret"},
		{name: "tab command", message: "/env\twith extra", data: []byte("SECRET=tab-secret\n"), want: "goaster.env", unwanted: "tab-secret"},
		{name: "malformed acceptance", message: "ACCEPT now", want: "Reply exactly ACCEPT", unwanted: "unexpected model reply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := postEnvironmentRequest(t, h, 42, 101, tc.message, environmentFilename, tc.data)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), tc.want) {
				t.Fatalf("malformed environment response = %d %q", response.Code, response.Body.String())
			}
			if strings.Contains(response.Body.String(), tc.unwanted) {
				t.Fatalf("malformed environment response exposed or reached unwanted content: %q", response.Body.String())
			}
		})
	}
	if providerCalls != 0 {
		t.Fatalf("malformed environment commands reached the model %d times", providerCalls)
	}
}

func TestMentionedEnvironmentCommandStaysInEnvironmentFlow(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	providerCalls := 0
	h := handler(inspectingProvider(func(context.Context, string) (string, error) {
		providerCalls++
		return "unexpected model reply", nil
	}), readyAuth)

	preview := postEnvironmentRequest(t, h, 42, 101, "/env@botname", environmentFilename, []byte("MENTIONED=fake-secret\n"))
	if preview.Code != http.StatusOK || !strings.Contains(preview.Body.String(), "Reply exactly ACCEPT") || strings.Contains(preview.Body.String(), "fake-secret") {
		t.Fatalf("mentioned environment preview = %d %q", preview.Code, preview.Body.String())
	}
	if providerCalls != 0 {
		t.Fatalf("mentioned environment command reached the model %d times", providerCalls)
	}

	applied := postEnvironmentRequest(t, h, 42, 101, environmentAcceptCommand, environmentFilename, nil)
	if applied.Code != http.StatusOK || !strings.Contains(applied.Body.String(), "saved locally") {
		t.Fatalf("mentioned environment acceptance = %d %q", applied.Code, applied.Body.String())
	}
}

func TestRuntimeEnvironmentReportsReloadFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	directory := filepath.Join(home, ".goaster")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, "unrelated-env")
	if err := os.WriteFile(target, []byte("SECRET=value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(directory, "env")); err != nil {
		t.Skipf("cannot create symbolic link: %v", err)
	}
	values, err := runtimeEnvironment()
	if err == nil || values != nil {
		t.Fatalf("runtime environment = %v, error = %v; want a reported reload failure", values, err)
	}
}

func TestAgentCleansAttachmentAfterProviderError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for name, providerErr := range map[string]error{"error": errors.New("fake-secret"), "timeout": context.DeadlineExceeded} {
		t.Run(name, func(t *testing.T) {
			var pathName string
			h := handler(inspectingProvider(func(_ context.Context, message string) (string, error) {
				pathName = attachmentPath(message)
				return "", providerErr
			}), readyAuth)
			item := attachment.Incoming{Type: "document", Filename: "x.txt", Size: 1, Data: []byte("x")}
			response := postChatWithAttachments(t, h, 1, "read", []attachment.Incoming{item})
			if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "fake-secret") {
				t.Fatalf("provider error response = %d %q", response.Code, response.Body.String())
			}
			if pathName == "" {
				t.Fatal("provider did not receive the attachment")
			}
			if _, err := os.Stat(filepath.Dir(pathName)); !os.IsNotExist(err) {
				t.Fatalf("attachment directory remains after provider error: %v", err)
			}
		})
	}
}

func TestAgentKeepsAttachmentUntilCanceledTurnReturns(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	entered := make(chan string, 1)
	canceled := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseProvider := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseProvider()
	provider := inspectingProvider(func(ctx context.Context, message string) (string, error) {
		pathName := attachmentPath(message)
		entered <- pathName
		<-ctx.Done()
		close(canceled)
		<-release
		if _, err := os.ReadFile(pathName); err != nil {
			return "", fmt.Errorf("attachment disappeared before turn finished: %w", err)
		}
		return "", ctx.Err()
	})
	item := attachment.Incoming{Type: "document", Filename: "x.txt", Size: 4, Data: []byte("data")}
	body, err := json.Marshal(struct {
		ChatID      int64                 `json:"chat_id"`
		Attachments []attachment.Incoming `json:"attachments"`
	}{1, []attachment.Incoming{item}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/chat", bytes.NewReader(body)).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(controlAuthorizationHeader, testControlSecret)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		handler(provider, readyAuth).ServeHTTP(w, r)
		done <- w
	}()
	var pathName string
	select {
	case pathName = <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not enter attachment turn")
	}
	cancel()
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("provider did not observe cancellation")
	}
	if _, err := os.ReadFile(pathName); err != nil {
		t.Fatalf("attachment disappeared before the turn returned: %v", err)
	}
	releaseProvider()
	select {
	case response := <-done:
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("canceled request status = %d", response.Code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled handler did not finish")
	}
	if _, err := os.Stat(filepath.Dir(pathName)); !os.IsNotExist(err) {
		t.Fatalf("attachment directory remains after canceled turn: %v", err)
	}
}

func TestAgentSessionsSerializeSameChatAndRunDifferentChatsConcurrently(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Run("same chat is serialized", func(t *testing.T) {
		provider := newBlockingHistoryProvider()
		var requests sync.WaitGroup
		t.Cleanup(func() {
			close(provider.release)
			requests.Wait()
		})
		started := make(chan struct{}, 2)
		base := handler(provider, readyAuth)
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started <- struct{}{}
			base.ServeHTTP(w, r)
		})

		firstDone := make(chan *httptest.ResponseRecorder, 1)
		requests.Go(func() { firstDone <- postChat(t, h, 303, "first") })
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("first request did not start")
		}
		select {
		case <-provider.entered:
		case <-time.After(time.Second):
			t.Fatal("first provider call did not start")
		}

		secondDone := make(chan *httptest.ResponseRecorder, 1)
		requests.Go(func() { secondDone <- postChat(t, h, 303, "second") })
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("second request did not start")
		}
		select {
		case <-provider.entered:
			t.Fatal("same-chat provider calls overlapped")
		case <-time.After(100 * time.Millisecond):
		}

		provider.release <- struct{}{}
		if response := <-firstDone; response.Code != http.StatusOK {
			t.Fatalf("first response status = %d", response.Code)
		}
		select {
		case <-provider.entered:
		case <-time.After(time.Second):
			t.Fatal("second provider call did not start after the first completed")
		}
		provider.release <- struct{}{}
		if response := <-secondDone; response.Code != http.StatusOK {
			t.Fatalf("second response status = %d", response.Code)
		}
		if got := provider.maximumActive(); got != 1 {
			t.Fatalf("maximum same-chat provider concurrency = %d, want 1", got)
		}
	})

	t.Run("different chats run concurrently", func(t *testing.T) {
		provider := newBlockingHistoryProvider()
		var requests sync.WaitGroup
		t.Cleanup(func() {
			close(provider.release)
			requests.Wait()
		})
		h := handler(provider, readyAuth)
		responses := make(chan *httptest.ResponseRecorder, 2)
		requests.Go(func() { responses <- postChat(t, h, 404, "one") })
		requests.Go(func() { responses <- postChat(t, h, 505, "two") })
		for i := 0; i < 2; i++ {
			select {
			case <-provider.entered:
			case <-time.After(time.Second):
				t.Fatal("different-chat provider call did not start")
			}
		}
		if got := provider.maximumActive(); got != 2 {
			t.Fatalf("maximum different-chat provider concurrency = %d, want 2", got)
		}
		provider.release <- struct{}{}
		provider.release <- struct{}{}
		for i := 0; i < 2; i++ {
			if response := <-responses; response.Code != http.StatusOK {
				t.Fatalf("different-chat response status = %d", response.Code)
			}
		}
	})
}

func TestAgentModelCommandResolvesAliasPersistsChatSelectionAndSkipsAuth(t *testing.T) {
	isolateAgentHome(t)
	registry := chat.NewModelRegistryAt(filepath.Join(t.TempDir(), "openai-models.json"))
	checkAuth := func(context.Context) error { return errors.New("authentication unavailable") }
	h := handlerWithMemoryAndRegistry(fakeProvider{}, nil, checkAuth, registry)

	current := postChat(t, h, 101, "/m")
	if current.Code != http.StatusOK || !strings.Contains(current.Body.String(), `"reply":"Current model: gpt-6.1-terra (terra)\nAvailable: astra-pr`) {
		t.Fatalf("current model response = %d %q", current.Code, current.Body.String())
	}
	selected := postChat(t, h, 101, "/m sol")
	if selected.Code != http.StatusOK || !strings.Contains(selected.Body.String(), `"reply":"Selected model: gpt-6.1-sol (sol)"`) {
		t.Fatalf("alias selection response = %d %q", selected.Code, selected.Body.String())
	}
	current = postChat(t, h, 101, "/m")
	if current.Code != http.StatusOK || !strings.Contains(current.Body.String(), `"reply":"Current model: gpt-6.1-sol (sol)\nAvailable: astra-pr`) {
		t.Fatalf("persisted model response = %d %q", current.Code, current.Body.String())
	}
	other := postChat(t, h, 202, "/m")
	if other.Code != http.StatusOK || !strings.Contains(other.Body.String(), `"reply":"Current model: gpt-6.1-terra (terra)\nAvailable: astra-pr`) {
		t.Fatalf("other chat response = %d %q", other.Code, other.Body.String())
	}

	data, err := os.ReadFile(registry.Path)
	if err != nil {
		t.Fatal(err)
	}
	var config chat.ModelConfig
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	if config.Chats["101"] != "gpt-6.1-sol" {
		t.Fatalf("persisted model = %q, want %q", config.Chats["101"], "gpt-6.1-sol")
	}
	for message, want := range map[string]string{
		"/m gpt-5.6-luna": "Selected model: gpt-5.6-luna (luna)",
		"/m missing":      "Model is not configured: missing",
		"/m sol terra":    "Usage: /m [MODEL_OR_ALIAS_OR_PRESET]",
	} {
		response := postChat(t, h, 101, message)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), want) {
			t.Errorf("response to %q = %d %q", message, response.Code, response.Body.String())
		}
	}
}

func TestAgentSelectsPersistentPresetWithPlainModelCommand(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	registry := chat.NewModelRegistryAt(filepath.Join(t.TempDir(), "openai-models.json"))
	h := handlerWithMemoryAndRegistry(fakeProvider{}, nil, readyAuth, registry)

	checkReply := func(message, want string) {
		t.Helper()
		response := postChat(t, h, 101, message)
		var payload struct{ Reply string }
		if err := json.Unmarshal(response.Body.Bytes(), &payload); response.Code != http.StatusOK || err != nil || !strings.Contains(payload.Reply, want) {
			t.Fatalf("response to %q = %d %q, want %q", message, response.Code, response.Body.String(), want)
		}
	}
	checkReply("/m", "Available: astra-pr (gpt-6.3-astra) — Persistent reasoning · OpenAI API billed: /m astra-pr")
	checkReply("/m astra-pr", chat.PersistentKeyGuidance)
	if state, err := registry.Current(101); err != nil || state.Selection.PersistentReasoning {
		t.Fatalf("selected a paid preset without a key: %+v, %v", state, err)
	}
	store, err := localenv.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(map[string]string{localenv.OpenAIKeyName: "offline-persistent-key"}); err != nil {
		t.Fatal(err)
	}
	checkReply("/m astra-pr", "Selected model: astra-pr (gpt-6.3-astra) — Persistent reasoning · OpenAI API billed")
	checkReply("/m", "Current model: astra-pr (gpt-6.3-astra) — Persistent reasoning · OpenAI API billed")
	checkReply("/m terra", "Selected model: gpt-6.1-terra (terra)")
}

func TestAgentReportsModelRecoveryEventOnceAndUsesEmergencyModel(t *testing.T) {
	isolateAgentHome(t)
	pathName := filepath.Join(t.TempDir(), "openai-models.json")
	if err := os.WriteFile(pathName, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	registry := chat.NewModelRegistryAt(pathName)
	provider := &historyProvider{}
	h := handlerWithMemoryAndRegistry(provider, nil, readyAuth, registry)
	command := postChat(t, h, 303, "/m")
	if command.Code != http.StatusOK || !strings.Contains(command.Body.String(), chat.EmergencyModel) {
		t.Fatalf("model command during recovery = %d %q", command.Code, command.Body.String())
	}
	clear := postChat(t, h, 303, "/clear")
	if clear.Code != http.StatusOK {
		t.Fatalf("clear during recovery = %d %q", clear.Code, clear.Body.String())
	}
	first := postChat(t, h, 303, "hello")
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"type":"model_recovery"`) || !strings.Contains(first.Body.String(), "parse model configuration") {
		t.Fatalf("recovery event = %d %q", first.Code, first.Body.String())
	}
	if len(provider.histories) != 1 || provider.histories[0][0].Role != "developer" || !strings.Contains(provider.histories[0][0].Content, "parse model configuration") {
		t.Fatalf("recovery message was not supplied to the model: %#v", provider.histories)
	}
	second := postChat(t, h, 303, "again")
	if second.Code != http.StatusOK || strings.Contains(second.Body.String(), `"type":"model_recovery"`) {
		t.Fatalf("recovery event repeated = %d %q", second.Code, second.Body.String())
	}
	for _, message := range provider.histories[1] {
		if strings.Contains(message.Content, "model configuration recovery notice") {
			t.Fatalf("recovery notice repeated in provider input: %#v", provider.histories[1])
		}
	}
}

func TestAgentReloadsUpdatedModelForExistingChat(t *testing.T) {
	isolateAgentHome(t)
	pathName := filepath.Join(t.TempDir(), "openai-models.json")
	registry := chat.NewModelRegistryAt(pathName)
	provider := recordingModelProvider(func(model string) (string, error) { return model, nil })
	h := handlerWithMemoryAndRegistry(provider, nil, readyAuth, registry)
	before := postChat(t, h, 101, "before")
	if before.Code != http.StatusOK || !strings.Contains(before.Body.String(), `"reply":"`+chat.DefaultModel+`"`) {
		t.Fatalf("before update = %d %q", before.Code, before.Body.String())
	}
	temporary := filepath.Join(filepath.Dir(pathName), "updated.json")
	updated := `{"provider":"openai","models":[{"id":"gpt-6.1-sol","alias":"sol"},{"id":"gpt-new","alias":"new"}],"chats":{"101":"gpt-new"}}`
	if err := os.WriteFile(temporary, []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(temporary, pathName); err != nil {
		t.Fatal(err)
	}
	after := postChat(t, h, 101, "after")
	if after.Code != http.StatusOK || !strings.Contains(after.Body.String(), `"reply":"gpt-new"`) {
		t.Fatalf("after update = %d %q", after.Code, after.Body.String())
	}
}

func TestAgentKeepsRecoveryNoticeAfterConfigRepair(t *testing.T) {
	isolateAgentHome(t)
	pathName := filepath.Join(t.TempDir(), "openai-models.json")
	if err := os.WriteFile(pathName, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	var histories [][]chat.ChatMessage
	provider := recordingHistoryProvider(func(history []chat.ChatMessage) string {
		histories = append(histories, history)
		return "ok"
	})
	h := handlerWithMemoryAndRegistry(provider, nil, readyAuth, chat.NewModelRegistryAt(pathName))
	if response := postChat(t, h, 101, "/m"); response.Code != http.StatusOK {
		t.Fatalf("model command = %d %q", response.Code, response.Body.String())
	}
	valid := `{"provider":"openai","models":[{"id":"gpt-6.1-sol","alias":"sol"}],"chats":{}}`
	if err := os.WriteFile(pathName, []byte(valid), 0600); err != nil {
		t.Fatal(err)
	}
	if response := postChat(t, h, 202, "hello"); response.Code != http.StatusOK {
		t.Fatalf("first normal request = %d %q", response.Code, response.Body.String())
	}
	if response := postChat(t, h, 101, "hello"); response.Code != http.StatusOK {
		t.Fatalf("second normal request = %d %q", response.Code, response.Body.String())
	}
	if len(histories) != 2 || len(histories[0]) == 0 || !strings.Contains(histories[0][0].Content, "parse model configuration") {
		t.Fatalf("repair lost recovery notice: %#v", histories)
	}
	for _, message := range histories[1] {
		if strings.Contains(message.Content, "model configuration recovery notice") {
			t.Fatalf("recovery notice repeated after repair: %#v", histories[1])
		}
	}
}

var _ http.Handler = handler(fakeProvider{}, readyAuth)

func TestRemoteLoginIsIndependentAndGatesReadiness(t *testing.T) {
	isolateAgentHome(t)
	home, remoteStore := testAgentStore(t)
	localStore, err := chat.NewCredentialStore(filepath.Join(home, ".goaster", "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	localCredential := chat.Credential{AccessToken: "local-access", RefreshToken: "local-refresh", ExpiresAt: time.Now().Add(time.Hour).UTC().Truncate(time.Second)}
	if err := localStore.Save(localCredential); err != nil {
		t.Fatal(err)
	}
	customStore := chat.CredentialStore{Path: filepath.Join(filepath.Dir(localStore.Path), "custom-auth.json")}
	if err := customStore.Save(chat.Credential{AccessToken: "custom-local-access"}); err != nil {
		t.Fatal(err)
	}
	sessionPath := filepath.Join(filepath.Dir(localStore.Path), "session.json")
	if err := os.WriteFile(sessionPath, []byte("local-session"), 0600); err != nil {
		t.Fatal(err)
	}
	if remoteStore.Path == localStore.Path || remoteStore.Path != filepath.Join(home, ".goaster", "agent-auth.json") {
		t.Fatalf("remote credential path is not separate: %q", remoteStore.Path)
	}
	provider := chat.NewCodexProvider(remoteStore)
	h := handler(fakeProvider{}, provider.CheckAuth)
	check := func(want int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/healthz", nil))
		if w.Code != want {
			t.Fatalf("health status = %d, want %d", w.Code, want)
		}
		if response := postChat(t, h, 42, "hello"); response.Code != want {
			t.Fatalf("chat status = %d, want %d", response.Code, want)
		}
	}
	check(http.StatusServiceUnavailable)

	pollStarted := make(chan struct{})
	allowLogin := make(chan struct{})
	release := sync.OnceFunc(func() { close(allowLogin) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read remote login request: %v", err)
		}
		for _, value := range []string{"local-access", "local-refresh", "custom-local-access", "local-session"} {
			if strings.Contains(string(body), value) || strings.Contains(r.Header.Get("Authorization"), value) || strings.Contains(r.URL.String(), value) {
				t.Error("local authentication or session was sent during remote login")
			}
		}
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			fmt.Fprint(w, `{"device_auth_id":"remote-device","user_code":"REMOTE-CODE","interval":1}`)
		case "/api/accounts/deviceauth/token":
			close(pollStarted)
			<-allowLogin
			fmt.Fprint(w, `{"authorization_code":"remote-code","code_verifier":"verifier"}`)
		case "/oauth/token":
			fmt.Fprint(w, `{"access_token":"remote-access","refresh_token":"remote-refresh","expires_in":3600}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer release()
	auth := chat.NewOpenAIAuthenticator(remoteStore)
	auth.AuthBaseURL, auth.HTTPClient = server.URL, server.Client()
	var output bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- run(context.Background(), []string{"login"}, &output, auth, func(chat.CredentialStore) error {
			return errors.New("login unexpectedly started the server")
		})
	}()
	select {
	case <-pollStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("remote device login did not start")
	}
	if !strings.Contains(output.String(), "https://auth.openai.com/codex/device") || !strings.Contains(output.String(), "REMOTE-CODE") {
		t.Fatalf("remote login did not present its device instructions: %q", output.String())
	}
	check(http.StatusServiceUnavailable)
	if _, err := os.Lstat(remoteStore.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("credentials existed before login completed: %v", err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatalf("remote login: %v", err)
	}
	check(http.StatusOK)
	remoteCredential, err := remoteStore.Load()
	if err != nil || remoteCredential.AccessToken != "remote-access" || remoteCredential.RefreshToken != "remote-refresh" {
		t.Fatalf("remote credential was not created by its login: %v", err)
	}
	gotLocal, err := localStore.Load()
	if err != nil || gotLocal != localCredential {
		t.Fatalf("local credential changed: %v", err)
	}
	gotCustom, err := customStore.Load()
	if err != nil || gotCustom.AccessToken != "custom-local-access" {
		t.Fatalf("custom local credential changed: %v", err)
	}
	if session, err := os.ReadFile(sessionPath); err != nil || string(session) != "local-session" {
		t.Fatalf("local session changed: %v", err)
	}
	for path, want := range map[string]os.FileMode{remoteStore.Path: 0600, filepath.Dir(remoteStore.Path): 0700} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("permissions for %s: %v, want %04o", path, err, want)
		}
	}
}

func TestLoginControlEndpointBypassesInvalidReadinessAndUsesControlAuth(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	called := false
	login := func(_ context.Context, output func(string, string) error) error {
		called = true
		return output("https://auth.openai.com/codex/device", "PRIVATE-CODE")
	}
	checkAuth := func(context.Context) error {
		t.Fatal("login endpoint checked the old credential")
		return chat.ErrLoginRequired
	}
	h := handlerWithMemoryAndRegistryWithSecretAndRuntimeAndLogin(checkAuth, chat.ModelRegistry{}, testControlSecret, login, nil, cronDeliveryQueue{})
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765"+controltransport.LoginPath, nil)
	request.Header.Set(controlAuthorizationHeader, testControlSecret)
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !called {
		t.Fatalf("login response = %d %v, called=%v", recorder.Code, recorder.Body.String(), called)
	}
	var events []agentLoginEvent
	decoder := json.NewDecoder(strings.NewReader(recorder.Body.String()))
	for {
		var event agentLoginEvent
		err := decoder.Decode(&event)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	if len(events) != 2 || events[0].Type != controltransport.LoginOutputEvent || !strings.Contains(events[0].Text, "PRIVATE-CODE") || events[1].Type != controltransport.LoginCompleteEvent {
		t.Fatalf("login events = %#v", events)
	}
	unauthorized := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765"+controltransport.LoginPath, nil)
	h.ServeHTTP(unauthorized, request)
	if unauthorized.Code != http.StatusUnauthorized || called != true {
		t.Fatalf("unauthorized login response = %d, called=%v", unauthorized.Code, called)
	}
}

func TestLoginControlEndpointSerializesAndCancels(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	entered := make(chan struct{})
	release := make(chan struct{})
	login := func(ctx context.Context, _ func(string, string) error) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	h := handlerWithMemoryAndRegistryWithSecretAndRuntimeAndLogin(readyAuth, chat.ModelRegistry{}, testControlSecret, login, nil, cronDeliveryQueue{})
	firstDone := make(chan struct{})
	firstRequest := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765"+controltransport.LoginPath, nil)
	firstRequest.Header.Set(controlAuthorizationHeader, testControlSecret)
	firstRecorder := httptest.NewRecorder()
	go func() {
		h.ServeHTTP(firstRecorder, firstRequest)
		close(firstDone)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("login did not start")
	}
	second := httptest.NewRecorder()
	secondRequest := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765"+controltransport.LoginPath, nil)
	secondRequest.Header.Set(controlAuthorizationHeader, testControlSecret)
	h.ServeHTTP(second, secondRequest)
	if second.Code != http.StatusConflict {
		t.Fatalf("concurrent login status = %d, want conflict", second.Code)
	}
	close(release)
	select {
	case <-firstDone:
		if firstRecorder.Code != http.StatusOK {
			t.Fatalf("first login status = %d", firstRecorder.Code)
		}
	case <-time.After(time.Second):
		t.Fatal("login did not finish")
	}

	canceled := make(chan struct{})
	login = func(ctx context.Context, _ func(string, string) error) error {
		<-ctx.Done()
		close(canceled)
		return ctx.Err()
	}
	h = handlerWithMemoryAndRegistryWithSecretAndRuntimeAndLogin(readyAuth, chat.ModelRegistry{}, testControlSecret, login, nil, cronDeliveryQueue{})
	ctx, cancel := context.WithCancel(context.Background())
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765"+controltransport.LoginPath, nil).WithContext(ctx)
	request.Header.Set(controlAuthorizationHeader, testControlSecret)
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(httptest.NewRecorder(), request)
		close(done)
	}()
	cancel()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("login did not receive cancellation")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("canceled login handler did not finish")
	}
}

func TestLoginControlEndpointRedactsFailureDetails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	var logs bytes.Buffer
	restore := diagnostics.SetOutput(&logs)
	defer restore()
	login := func(context.Context, func(string, string) error) error {
		return errors.New("login exchange failed token=LOGIN_TOKEN\nprivate device detail")
	}
	h := handlerWithMemoryAndRegistryWithSecretAndRuntimeAndLogin(readyAuth, chat.ModelRegistry{}, testControlSecret, login, nil, cronDeliveryQueue{})
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765"+controltransport.LoginPath, nil)
	request.Header.Set(controlAuthorizationHeader, testControlSecret)
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || strings.Contains(recorder.Body.String(), "LOGIN_TOKEN") || strings.Contains(recorder.Body.String(), "private device detail") {
		t.Fatalf("login failure response = %d %q", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(logs.String(), "ERROR operation=agent.login") || strings.Contains(logs.String(), "LOGIN_TOKEN") || strings.Contains(logs.String(), "private device detail") {
		t.Fatalf("login failure diagnostic = %q", logs.String())
	}
}

func TestAgentStartsUnauthenticatedAndRejectsOtherCommands(t *testing.T) {
	_, store := testAgentStore(t)
	auth := chat.NewOpenAIAuthenticator(store)
	starts := 0
	start := func(got chat.CredentialStore) error {
		starts++
		if got.Path != store.Path {
			t.Fatal("server received a different credential store")
		}
		return nil
	}
	if err := run(context.Background(), nil, io.Discard, auth, start); err != nil || starts != 1 {
		t.Fatalf("start: error=%v starts=%d", err, starts)
	}
	if _, err := os.Lstat(store.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup created a credential: %v", err)
	}
	if err := run(context.Background(), []string{"setup-runtime"}, io.Discard, auth, start); err == nil || starts != 1 {
		t.Fatal("agent accepted a runtime credential transfer command")
	}
	if err := run(context.Background(), []string{"prompt"}, io.Discard, auth, start); err == nil || !strings.Contains(err.Error(), `usage: goaster-agent prompt|test-prompt "MESSAGE"`) || starts != 1 {
		t.Fatalf("invalid prompt invocation: error=%v starts=%d", err, starts)
	}
	promptHome := t.TempDir()
	t.Setenv("HOME", promptHome)
	t.Setenv("USERPROFILE", promptHome)
	working, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOASTER_STARTER_DIR", filepath.Join(filepath.Dir(filepath.Dir(working)), "skills"))
	for _, mode := range []string{"prompt", "test-prompt"} {
		if err := run(context.Background(), []string{mode, "message"}, io.Discard, auth, start); err == nil || starts != 1 {
			t.Fatalf("%s without credentials: error=%v starts=%d", mode, err, starts)
		}
	}
	if err := run(context.Background(), []string{"prompt", "agent auth check"}, io.Discard, auth, start); err == nil || starts != 1 {
		t.Fatalf("prompt without agent credentials: error=%v starts=%d", err, starts)
	}
	if err := run(context.Background(), []string{"test-prompt", "agent auth check"}, io.Discard, auth, start); err == nil || starts != 1 {
		t.Fatalf("test prompt without agent credentials: error=%v starts=%d", err, starts)
	}
	if _, err := os.Lstat(store.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prompt created agent credentials: %v", err)
	}
	message := "direct agent prompt"
	received := ""
	provider := inspectingProvider(func(_ context.Context, got string) (string, error) {
		received = got
		return "direct agent reply", nil
	})
	if err := runAgentPrompt(context.Background(), message, io.Discard, provider); err != nil {
		t.Fatalf("direct prompt core: %v", err)
	}
	if received != message {
		t.Fatalf("direct prompt message = %q, want %q", received, message)
	}
}

func TestRemoteLoginFailureDoesNotCreateCredentialOrReportReady(t *testing.T) {
	_, store := testAgentStore(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			fmt.Fprint(w, `{"device_auth_id":"device","user_code":"CODE","interval":1}`)
		default:
			http.Error(w, "denied", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	auth := chat.NewOpenAIAuthenticator(store)
	auth.AuthBaseURL, auth.HTTPClient = server.URL, server.Client()
	if err := run(context.Background(), []string{"login"}, io.Discard, auth, nil); err == nil {
		t.Fatal("failed login was accepted")
	}
	if _, err := os.Lstat(store.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed login created a credential: %v", err)
	}
	provider := chat.NewCodexProvider(store)
	w := httptest.NewRecorder()
	handler(fakeProvider{}, provider.CheckAuth).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/healthz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed login health status = %d", w.Code)
	}
}

func TestCanceledRemoteLoginRemainsUnavailable(t *testing.T) {
	_, store := testAgentStore(t)
	pollStarted := make(chan struct{})
	endPoll := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			fmt.Fprint(w, `{"device_auth_id":"device","user_code":"CODE","interval":1}`)
		case "/api/accounts/deviceauth/token":
			close(pollStarted)
			select {
			case <-r.Context().Done():
			case <-endPoll:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer close(endPoll)
	auth := chat.NewOpenAIAuthenticator(store)
	auth.AuthBaseURL, auth.HTTPClient = server.URL, server.Client()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"login"}, io.Discard, auth, nil) }()
	select {
	case <-pollStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("remote device login did not start")
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("canceled login succeeded")
	}
	if _, err := os.Lstat(store.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled login created a credential: %v", err)
	}
	provider := chat.NewCodexProvider(store)
	w := httptest.NewRecorder()
	handler(fakeProvider{}, provider.CheckAuth).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/healthz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("canceled login health status = %d", w.Code)
	}
}

func TestAgentDoesNotAcceptExpiredOrInsecureCredentials(t *testing.T) {
	_, store := testAgentStore(t)
	provider := chat.NewCodexProvider(store)
	h := handler(fakeProvider{}, provider.CheckAuth)
	checkUnavailable := func() {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/healthz", nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("health status = %d, want unavailable", w.Code)
		}
	}
	if err := store.Save(chat.Credential{AccessToken: "expired", ExpiresAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	checkUnavailable()
	if err := store.Save(chat.Credential{AccessToken: "unexpired", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(store.Path, 0644); err != nil {
		t.Fatal(err)
	}
	checkUnavailable()
}

func TestAgentAuthErrorsAreRedactedAndGateChat(t *testing.T) {
	isolateAgentHome(t)
	check := func(context.Context) error { return errors.New("private credential detail") }
	h := handler(fakeProvider{}, check)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/healthz", nil))
	chatResponse := postChat(t, h, 42, "hello")
	for _, response := range []*httptest.ResponseRecorder{w, chatResponse} {
		if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "private credential detail") {
			t.Fatalf("authentication response = %d %q", response.Code, response.Body.String())
		}
	}
}

func TestAgentReportsSafeSkillRecoveryInDirectAndStreamResponses(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	skillDir := filepath.Join(home, ".goaster", "artefacts", "skills", "bad")
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "META.md"), []byte("private-fixture-content"), 0600); err != nil {
		t.Fatal(err)
	}
	provider := chat.NewCodexProvider(chat.CredentialStore{Path: filepath.Join(t.TempDir(), "unused")})
	_, skillErr := chat.NewSession(chat.Config{Model: "test"}, provider).Reply(context.Background(), "run")
	message := chat.SkillRecoveryMessage(skillErr)
	if message == "" {
		t.Fatalf("missing skill recovery error: %v", skillErr)
	}
	result := postChat(t, handler(fakeProvider{err: skillErr}, readyAuth), 42, "run")
	if result.Code != http.StatusServiceUnavailable || result.Header().Get("X-GoAster-Error") != "skill-recovery" || !strings.Contains(result.Body.String(), message) || strings.Contains(result.Body.String(), "private-fixture") {
		t.Fatalf("direct recovery = %d %q", result.Code, result.Body.String())
	}
	modelPath := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(modelPath, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	h := handlerWithMemoryAndRegistry(fakeProvider{err: skillErr}, nil, readyAuth, chat.NewModelRegistryAt(modelPath))
	result = postChat(t, h, 42, "run")
	if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), `"type":"skill_recovery"`) || !strings.Contains(result.Body.String(), message) || strings.Contains(result.Body.String(), "private-fixture") {
		t.Fatalf("stream recovery = %d %q", result.Code, result.Body.String())
	}

	for _, postToolErr := range []error{postToolAgentError{}, postToolAgentError{cause: context.Canceled}, postToolAgentError{cause: context.DeadlineExceeded}} {
		message = chat.PostToolAuthenticationMessage(postToolErr)
		if message == "" {
			t.Fatal("missing post-tool warning")
		}
		result = postChat(t, handler(fakeProvider{err: fmt.Errorf("fake-secret: %w", postToolErr)}, readyAuth), 43, "run")
		if result.Code != http.StatusServiceUnavailable || result.Header().Get("X-GoAster-Error") != "post-tool-authentication" || strings.TrimSpace(result.Body.String()) != message {
			t.Fatalf("direct post-tool warning = %d %q", result.Code, result.Body.String())
		}
		modelPath = filepath.Join(t.TempDir(), "models.json")
		if err := os.WriteFile(modelPath, []byte("broken"), 0600); err != nil {
			t.Fatal(err)
		}
		h = handlerWithMemoryAndRegistry(fakeProvider{err: postToolErr}, nil, readyAuth, chat.NewModelRegistryAt(modelPath))
		result = postChat(t, h, 43, "run")
		if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), `"type":"post_tool_authentication"`) || !strings.Contains(result.Body.String(), message) {
			t.Fatalf("stream post-tool warning = %d %q", result.Code, result.Body.String())
		}
	}
	result = postChat(t, handler(fakeProvider{err: errors.New(message + " fake-secret")}, readyAuth), 44, "run")
	if result.Header().Get("X-GoAster-Error") == "post-tool-authentication" || strings.Contains(result.Body.String(), "fake-secret") || strings.Contains(result.Body.String(), message) {
		t.Fatalf("forged error displayed: %d %q", result.Code, result.Body.String())
	}
}

type postToolAgentError struct{ cause error }

func (postToolAgentError) Error() string {
	return "OpenAI authentication failed after a tool started. Actions may already have completed and tool results may be unavailable. Check and reconcile external state, then resolve OpenAI authentication before retrying."
}

func (err postToolAgentError) Is(target error) bool { return target.Error() == err.Error() }
func (err postToolAgentError) Unwrap() error        { return err.cause }

// The production entry point exposes one-shot create through generic cron;
// it has no migration-specific lifecycle runtime.
func TestServeWiresOneShotCreateWithoutMigrationLifecycleRuntime(t *testing.T) {
	source, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	start := strings.Index(text, "func serve(")
	if start < 0 {
		t.Fatal("serve entry point missing")
	}
	text = text[start:]
	end := strings.Index(text, "\nfunc ")
	if end < 0 {
		t.Fatal("serve end missing")
	}
	text = text[:end]
	for _, forbidden := range []string{"newMigrationScheduler(", "startMigrationRuntime(", "StartMonitor(", "MigrationStatus(", "StopMonitor(", "ScheduledExecutor(", "MonitorScheduler"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("serve starts retired migration runtime: %s", forbidden)
		}
	}
	if !strings.Contains(text, "registerAgentScheduledTools(") || !strings.Contains(text, "migration.CreateOnce(") {
		t.Fatal("one-shot migration is not wired in serve")
	}
	migrationRegistration := strings.Index(text, "registerAgentScheduledTools(")
	schedulerStart := strings.Index(text, "cronJobs.Start(ctx)")
	if migrationRegistration < 0 || schedulerStart < 0 || migrationRegistration > schedulerStart {
		t.Fatal("migration tool must be registered before the generic cron scheduler starts")
	}
}

func TestRestartGuardRequiresAuthenticationAndRejectsBusy(t *testing.T) {
	h := handlerWithMemoryAndRegistryWithSecretAndRuntime(nil, chat.ModelRegistry{}, "guard-secret", nil, cronDeliveryQueue{})
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/internal/restart-guard", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", w.Code)
	}
	restartWorkMu.RLock()
	defer restartWorkMu.RUnlock()
	request = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/internal/restart-guard", nil)
	request.Header.Set(controlAuthorizationHeader, "guard-secret")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, request)
	if w.Code != http.StatusConflict {
		t.Fatalf("busy status = %d", w.Code)
	}
}

func TestRestartGuardReleaseExpiryAndBackground(t *testing.T) {
	old := restartGuardDuration
	restartGuardDuration = 30 * time.Millisecond
	defer func() { restartGuardDuration = old }()
	busy := false
	h := handlerWithMemoryAndRegistryWithSecretAndRuntime(nil, chat.ModelRegistry{}, "secret", nil, cronDeliveryQueue{}, func(context.Context) ([]command.BackgroundSession, error) {
		if busy {
			return []command.BackgroundSession{{State: "running"}}, nil
		}
		return nil, nil
	})
	request := func(method, id string) (int, string) {
		r := httptest.NewRequest(method, "http://127.0.0.1:8765/internal/restart-guard", nil)
		r.Header.Set(controlAuthorizationHeader, "secret")
		r.Header.Set("X-Restart-Guard", id)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Header().Get("X-Restart-Guard")
	}
	busy = true
	if code, _ := request(http.MethodPost, ""); code != http.StatusConflict {
		t.Fatal(code)
	}
	busy = false
	firstCode, first := request(http.MethodPost, "")
	if firstCode != http.StatusNoContent || first == "" {
		t.Fatal(firstCode)
	}
	if code, _ := request(http.MethodPost, ""); code != http.StatusConflict {
		t.Fatal(code)
	}
	chatRequest := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/chat", nil)
	chatRequest.Header.Set(controlAuthorizationHeader, "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, chatRequest)
	if w.Code != http.StatusConflict {
		t.Fatal(w.Code)
	}
	request(http.MethodDelete, first)
	second, _ := request(http.MethodPost, "")
	if second != http.StatusNoContent {
		t.Fatal(second)
	}
	request(http.MethodDelete, first)
	if code, _ := request(http.MethodPost, ""); code != http.StatusConflict {
		t.Fatal(code)
	}
	time.Sleep(60 * time.Millisecond)
	thirdCode, third := request(http.MethodPost, "")
	if thirdCode != http.StatusNoContent {
		t.Fatal(thirdCode)
	}
	request(http.MethodDelete, third)
}

func TestRestartGuardConcurrentAdmissions(t *testing.T) {
	h := handlerWithMemoryAndRegistryWithSecretAndRuntime(nil, chat.ModelRegistry{}, "secret", nil, cronDeliveryQueue{})
	const n = 20
	type admissionResult struct {
		code  int
		token string
	}
	results := make(chan admissionResult, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/internal/restart-guard", nil)
			r.Header.Set(controlAuthorizationHeader, "secret")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			results <- admissionResult{w.Code, w.Header().Get("X-Restart-Guard")}
		}()
	}
	wg.Wait()
	close(results)
	successes := 0
	var token string
	for w := range results {
		if w.code == http.StatusNoContent {
			successes++
			token = w.token
		} else if w.code != http.StatusConflict {
			t.Fatal(w.code)
		}
	}
	if successes != 1 {
		t.Fatalf("admitted %d restarts", successes)
	}
	releaseRestartGuard(token)
}

func TestRestartGuardCommittedAndUnfinishedSessions(t *testing.T) {
	old := restartGuardDuration
	restartGuardDuration = 20 * time.Millisecond
	defer func() { restartGuardDuration = old }()
	state := "stopping"
	h := handlerWithMemoryAndRegistryWithSecretAndRuntime(nil, chat.ModelRegistry{}, "secret", nil, cronDeliveryQueue{}, func(context.Context) ([]command.BackgroundSession, error) {
		return []command.BackgroundSession{{State: state}}, nil
	})
	request := func(method, id string) (int, string) {
		r := httptest.NewRequest(method, "http://127.0.0.1:8765/internal/restart-guard", nil)
		r.Header.Set(controlAuthorizationHeader, "secret")
		r.Header.Set("X-Restart-Guard", id)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Header().Get("X-Restart-Guard")
	}
	for _, s := range []string{"stopping", "unknown"} {
		state = s
		if code, _ := request(http.MethodPost, ""); code != http.StatusConflict {
			t.Fatal(s, code)
		}
	}
	state = "exited"
	code, id := request(http.MethodPost, "")
	if code != http.StatusNoContent {
		t.Fatal(code)
	}
	defer releaseRestartGuard(id)
	if code, _ = request(http.MethodPut, id); code != http.StatusNoContent {
		t.Fatal(code)
	}
	time.Sleep(50 * time.Millisecond)
	if code, _ = request(http.MethodPost, ""); code != http.StatusConflict {
		t.Fatal(code)
	}
	if restartWorkMu.TryRLock() {
		restartWorkMu.RUnlock()
		t.Fatal("committed guard expired")
	}
}

func TestRetainedUploadSurvivesNewHandler(t *testing.T) {
	home := isolateAgentHome(t)
	data := []byte("retained original")
	var retainedPath string
	provider := inspectingProvider(func(_ context.Context, message string) (string, error) {
		if strings.Contains(message, "confirmation") {
			_, tail, ok := strings.Cut(message, "sha256: ")
			if !ok {
				t.Fatal("missing retained index")
			}
			_, tail, ok = strings.Cut(tail, "local_path: ")
			if !ok {
				t.Fatal("missing retained path")
			}
			retainedPath, _, _ = strings.Cut(tail, "\n")
			got, err := os.ReadFile(retainedPath)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("retained content: %q, %v", got, err)
			}
		}
		return "ok", nil
	})
	item := attachment.Incoming{Type: "document", Filename: "notes.txt", Size: int64(len(data)), Data: data}
	if r := postChatWithAttachments(t, handler(provider, readyAuth), 421, "read", []attachment.Incoming{item}); r.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", r.Code, r.Body.String())
	}
	if err := os.RemoveAll(filepath.Join(home, ".goaster", "artefacts")); err != nil {
		t.Fatal(err)
	}
	h := handler(provider, readyAuth)
	if r := postChat(t, h, 421, "confirmation"); r.Code != http.StatusOK {
		t.Fatalf("confirmation: %d %s", r.Code, r.Body.String())
	}
	if !strings.Contains(retainedPath, filepath.Join(".goaster", "uploads")) || strings.Contains(retainedPath, "artefacts") {
		t.Fatalf("bad retained path: %s", retainedPath)
	}
	if r := postChat(t, h, 421, "/clear 1"); !strings.Contains(r.Body.String(), "Retained files remain") {
		t.Fatalf("counted clear: %s", r.Body.String())
	}
	if _, err := os.Stat(retainedPath); err != nil {
		t.Fatal(err)
	}
	if r := postChat(t, h, 421, "/clear"); !strings.Contains(r.Body.String(), "Retained uploads cleared") {
		t.Fatalf("clear: %s", r.Body.String())
	}
	if _, err := os.Stat(retainedPath); !os.IsNotExist(err) {
		t.Fatalf("retained file remains: %v", err)
	}
}

func TestRetainedRejectsMultipleAttachmentsBeforePersistence(t *testing.T) {
	home := isolateAgentHome(t)
	calls := 0
	provider := inspectingProvider(func(context.Context, string) (string, error) { calls++; return "ok", nil })
	item := attachment.Incoming{Type: "document", Filename: "x.txt", Size: 1, Data: []byte("x")}
	response := postChatWithAttachments(t, handler(provider, readyAuth), 421, "read", []attachment.Incoming{item, item})
	if response.Code != http.StatusBadRequest || calls != 0 {
		t.Fatalf("status=%d provider calls=%d", response.Code, calls)
	}
	if _, err := os.Stat(filepath.Join(home, ".goaster", "uploads")); !os.IsNotExist(err) {
		t.Fatalf("uploads persisted: %v", err)
	}
}

func TestRetainedHTTPIsolationAndFailure(t *testing.T) {
	isolateAgentHome(t)
	var seen string
	provider := inspectingProvider(func(_ context.Context, message string) (string, error) { seen = message; return "ok", nil })
	h := handler(provider, readyAuth)
	send := func(chatID, threadID int64, message string, files []attachment.Incoming) int {
		body, err := json.Marshal(struct {
			ChatID      int64                 `json:"chat_id"`
			ThreadID    int64                 `json:"thread_id"`
			UserID      int64                 `json:"user_id"`
			Message     string                `json:"message"`
			Attachments []attachment.Incoming `json:"attachments,omitempty"`
		}{chatID, threadID, 1, message, files})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(controlAuthorizationHeader, testControlSecret)
		response := httptest.NewRecorder()
		h.ServeHTTP(response, req)
		return response.Code
	}
	item := attachment.Incoming{Type: "document", Filename: "scope-marker.txt", Size: 1, Data: []byte("x")}
	if status := send(41, 7, "upload", []attachment.Incoming{item}); status != 200 {
		t.Fatal(status)
	}
	for _, scope := range [][2]int64{{41, 8}, {42, 7}} {
		if status := send(scope[0], scope[1], "other", nil); status != 200 || strings.Contains(seen, "scope-marker.txt") {
			t.Fatalf("scope leaked: %d", status)
		}
	}

	env := attachment.Incoming{Type: "document", Filename: "goaster.env", Size: 4, Data: []byte("A=B\n")}
	if status := send(43, 0, "/env", []attachment.Incoming{env}); status != 200 {
		t.Fatalf("env: %d", status)
	}
	if status := send(43, 0, "check", nil); status != 200 || strings.Contains(seen, "goaster.env") {
		t.Fatal("environment upload was retained")
	}
	root, err := attachment.DefaultRetainedRoot()
	if err != nil {
		t.Fatal(err)
	}
	err = attachment.WithRetainedScope(root, attachment.RetainedScope{ChatID: 41, ThreadID: 7}, func(lease attachment.RetainedLease) error {
		files, e := lease.List()
		if e != nil {
			return e
		}
		return os.Remove(files[0].Metadata.Path)
	})
	if err != nil {
		t.Fatal(err)
	}
	if status := send(41, 7, "missing", nil); status != 200 || strings.Contains(seen, "scope-marker.txt") || !strings.Contains(seen, "ask for it to be uploaded again") {
		t.Fatal("missing file did not produce fresh reupload guidance")
	}
	if status := send(41, 7, "reupload", []attachment.Incoming{item}); status != 200 {
		t.Fatal(status)
	}
	err = attachment.WithRetainedScope(root, attachment.RetainedScope{ChatID: 41, ThreadID: 7}, func(lease attachment.RetainedLease) error {
		files, e := lease.List()
		if e != nil {
			return e
		}
		return os.WriteFile(files[0].Metadata.Path, []byte("z"), 0600)
	})
	if err != nil {
		t.Fatal(err)
	}
	if status := send(41, 7, "read", nil); status != http.StatusServiceUnavailable {
		t.Fatalf("corrupt index: %d", status)
	}
}

func TestTopicHistoryIsolationAndScheduledReuse(t *testing.T) {
	isolateAgentHome(t)
	var histories [][]chat.ChatMessage
	provider := recordingHistoryProvider(func(history []chat.ChatMessage) string {
		histories = append(histories, append([]chat.ChatMessage(nil), history...))
		if strings.Contains(history[len(history)-1].Content, "read secret") {
			_, tail, ok := strings.Cut(history[len(history)-1].Content, "local_path: ")
			if !ok {
				t.Fatal("missing retained path")
			}
			path, _, _ := strings.Cut(tail, "\n")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			return string(data)
		}
		return "ok"
	})
	factory := newAgentSessionFactory(provider, agentPromptSetup{})
	h := handlerWithMemoryAndRegistryWithSecretAndRuntime(readyAuth, chat.ModelRegistry{}, testControlSecret, factory, cronDeliveryQueue{})
	send := func(topic int, message string) {
		payload := map[string]any{"chat_id": 991, "thread_id": topic, "message": message}
		if message == "read secret" {
			data := []byte("file-derived secret value")
			payload["attachments"] = []attachment.Incoming{{Type: "document", Filename: "secret.txt", Size: int64(len(data)), Data: data}}
		}
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/chat", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(controlAuthorizationHeader, testControlSecret)
		response := httptest.NewRecorder()
		h.ServeHTTP(response, req)
		if response.Code != 200 {
			t.Fatalf("status %d: %s", response.Code, response.Body.String())
		}
	}
	send(1, "read secret")
	send(2, "other")
	for _, m := range histories[1] {
		if strings.Contains(m.Content, "file-derived secret value") {
			t.Fatal("topic B received topic A history")
		}
	}
	send(2, "/clear")
	send(1, "continue")
	found := false
	for _, m := range histories[2] {
		if strings.Contains(m.Content, "file-derived secret value") {
			found = true
		}
	}
	if !found {
		t.Fatal("topic B clear erased topic A")
	}
	session, err := factory(991, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.ReplyScheduled(context.Background(), "scheduled"); err != nil {
		t.Fatal(err)
	}
	found = false
	for _, m := range histories[3] {
		if strings.Contains(m.Content, "file-derived secret value") {
			found = true
		}
	}
	if !found {
		t.Fatal("scheduled turn did not reuse topic history")
	}
}

func TestLoginSwitchesProtectedOpenAIMode(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv(localenv.OpenAIKeyName, "ambient-fixture")
	store := localenv.NewStoreAt(filepath.Join(home, ".goaster", "env"))
	if err := store.Save(map[string]string{localenv.OpenAIModeName: "subscription", "OTHER": "keep"}); err != nil {
		t.Fatal(err)
	}
	var signInErr error
	calls := 0
	login := func(context.Context, func(string, string) error) error {
		calls++
		return signInErr
	}
	h := handlerWithMemoryAndRegistryWithSecretAndRuntimeAndLogin(nil, chat.ModelRegistry{}, testControlSecret, login, nil, cronDeliveryQueue{})
	send := func(path string, authorized bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://"+controltransport.Address+path, nil)
		if authorized {
			r.Header.Set(controlAuthorizationHeader, testControlSecret)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	checkMode := func(want string) {
		t.Helper()
		if err := store.Load(); err != nil {
			t.Fatal(err)
		}
		if values := store.Values(); values[localenv.OpenAIModeName] != want || values["OTHER"] != "keep" {
			t.Fatal("unexpected authentication mode or unrelated setting change")
		}
	}
	if w := send(controltransport.LoginAPIKeyPath, true); w.Code != http.StatusUnprocessableEntity || calls != 0 {
		t.Fatalf("missing key: status=%d sign-ins=%d", w.Code, calls)
	}
	checkMode("subscription")
	if _, err := store.UpsertIfUnchanged(localenv.Digest(store.Values()), map[string]string{localenv.OpenAIKeyName: "saved-fixture"}); err != nil {
		t.Fatal(err)
	}
	if w := send(controltransport.LoginAPIKeyPath, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized switch status: %d", w.Code)
	}
	checkMode("subscription")
	if w := send(controltransport.LoginAPIKeyPath, true); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "key was not verified") || strings.Contains(w.Body.String(), "saved-fixture") || calls != 0 {
		t.Fatalf("API-key switch: status=%d sign-ins=%d", w.Code, calls)
	}
	checkMode(localenv.OpenAIAPIKeyMode)
	if w := send(controltransport.LoginClaudePath, true); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing Claude key: %d", w.Code)
	}
	checkMode(localenv.OpenAIAPIKeyMode)
	if _, err := store.UpsertIfUnchanged(localenv.Digest(store.Values()), map[string]string{localenv.AnthropicKeyName: "claude-fixture"}); err != nil {
		t.Fatal(err)
	}
	if w := send(controltransport.LoginClaudePath, true); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "key was not verified") || strings.Contains(w.Body.String(), "claude-fixture") || calls != 0 {
		t.Fatalf("Claude switch: %d sign-ins=%d", w.Code, calls)
	}
	checkMode(localenv.ClaudeAPIKeyMode)
	if w := send(controltransport.LoginAPIKeyPath, true); w.Code != http.StatusOK {
		t.Fatalf("switch back: %d", w.Code)
	}
	checkMode(localenv.OpenAIAPIKeyMode)

	signInErr = errors.New("fixture sign-in failure")
	if w := send(controltransport.LoginPath, true); !strings.Contains(w.Body.String(), `"type":"failed"`) {
		t.Fatal("failed subscription sign-in was not reported")
	}
	checkMode(localenv.OpenAIAPIKeyMode)
	signInErr = nil
	if w := send(controltransport.LoginPath, true); !strings.Contains(w.Body.String(), `"type":"complete"`) || calls != 2 {
		t.Fatal("successful subscription sign-in did not complete")
	}
	checkMode("subscription")
	if store.Values()[localenv.OpenAIKeyName] != "saved-fixture" {
		t.Fatal("switching modes changed the saved key")
	}
}

func TestTelegramReplyUsesScopedRetainedUpload(t *testing.T) {
	isolateAgentHome(t)
	var seen string
	h := handler(inspectingProvider(func(_ context.Context, message string) (string, error) { seen = message; return "ok", nil }), readyAuth)
	post := func(chatID, threadID, uploadID, replyID int64, items []attachment.Incoming) {
		t.Helper()
		b, err := json.Marshal(map[string]any{"message": "inspect", "chat_id": chatID, "thread_id": threadID, "telegram_message_id": uploadID, "telegram_reply_attachment_id": replyID, "attachments": items})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765/chat", bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(controlAuthorizationHeader, testControlSecret)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
	}
	item := attachment.Incoming{Type: "document", Filename: "x.txt", Size: 1, Data: []byte("x")}
	post(901, 3, 77, 0, []attachment.Incoming{item})
	post(901, 3, 0, 77, nil)
	if !strings.Contains(seen, "The replied-to attachment is retained upload ID ") {
		t.Fatal("missing matched reference")
	}
	post(901, 4, 0, 77, nil)
	if !strings.Contains(seen, "replied-to attachment is unavailable") {
		t.Fatal("cross-topic attachment matched")
	}
	post(902, 3, 0, 77, nil)
	if !strings.Contains(seen, "replied-to attachment is unavailable") {
		t.Fatal("cross-chat attachment matched")
	}
	post(901, 3, 78, 77, []attachment.Incoming{item})
	if !strings.Contains(seen, "The replied-to attachment is retained upload ID ") {
		t.Fatal("current upload prevented matching")
	}
	post(901, 3, 77, 0, []attachment.Incoming{item})
	post(901, 3, 0, 77, nil)
	if !strings.Contains(seen, "replied-to attachment is unavailable") {
		t.Fatal("ambiguous match accepted")
	}
}
