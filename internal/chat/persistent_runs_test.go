package chat

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"goaster/internal/localenv"
)

func TestPersistentRunConfirmationScopeAndOneUse(t *testing.T) {
	directory := t.TempDir()
	provider := NewCodexProvider(CredentialStore{})
	model, mode := persistentReasoningModel, localenv.OpenAIAPIKeyMode
	contacted := make(chan string, 4)
	endpoint := errorLoggingRoundTripper(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
		}
		contacted <- string(body)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"resp_one","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"known result"}]}]}`))}, nil
	})
	command, stop, err := registerPersistentRuns(context.Background(), provider, func(int64) (ModelState, error) { return ModelState{Selection: ModelSelection{ID: model}}, nil }, func() (int64, error) { return 9, nil }, directory, func() (map[string]string, error) {
		return map[string]string{localenv.OpenAIModeName: mode, localenv.OpenAIKeyName: "offline-key"}, nil
	}, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	scope := func(user, chat, thread int64) context.Context {
		return WithPersistentRequester(WithConversationThreadID(WithConversationID(WithConversationType(context.Background(), "supergroup"), chat), thread), user)
	}
	origin := scope(9, -20, 33)
	start, ok := provider.tools.handler(persistentStartTool)
	if !ok {
		t.Fatal("start tool missing")
	}
	proposal := func() string {
		t.Helper()
		reply, err := start(origin, `{"task":"specific offline task"}`)
		if err != nil {
			t.Fatal(err)
		}
		const prefix = "/background confirm "
		_, tail, ok := strings.Cut(reply, prefix)
		id, _, _ := strings.Cut(tail, "\n")
		if !ok || !persistentJobID.MatchString(id) || !strings.Contains(reply, "specific offline task") {
			t.Fatal("missing exact confirmation preview")
		}
		return id
	}
	id := proposal()
	confirm := "/background confirm " + id
	for _, wrong := range []context.Context{scope(8, -20, 33), scope(9, -21, 33), scope(9, -20, 32)} {
		if strings.Contains(command(wrong, confirm), "run started") {
			t.Fatal("wrong scope approved")
		}
	}
	if !strings.Contains(command(origin, "/background decline "+id), "declined") || strings.Contains(command(origin, confirm), "run started") {
		t.Fatal("declined proposal accepted")
	}
	id = proposal()
	model = "different-model"
	if strings.Contains(command(origin, "/background confirm "+id), "run started") {
		t.Fatal("changed model approved")
	}
	model = persistentReasoningModel
	id = proposal()
	mode = "subscription"
	if strings.Contains(command(origin, "/background confirm "+id), "run started") {
		t.Fatal("changed auth path approved")
	}
	mode = localenv.OpenAIAPIKeyMode
	select {
	case <-contacted:
		t.Fatal("provider contacted without confirmation")
	default:
	}
	id = proposal()
	confirm = "/background confirm " + id
	if reply := command(origin, confirm); !strings.Contains(reply, "run started") {
		t.Fatalf("valid confirmation rejected: %s", reply)
	}
	if strings.Contains(command(origin, confirm), "run started") {
		t.Fatal("confirmation replay accepted")
	}
	select {
	case payload := <-contacted:
		if !strings.Contains(payload, "specific offline task") {
			t.Fatal("wrong submitted task")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("confirmed run did not submit")
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		if strings.Contains(command(origin, "/background status "+id), "known result") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("completed result not available")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if strings.Contains(command(scope(9, -20, 34), "/background status "+id), "known result") {
		t.Fatal("result leaked to another topic")
	}
}
