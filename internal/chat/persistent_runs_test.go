package chat

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goaster/internal/localenv"
	"goaster/internal/scheduler"
)

func TestPersistentRunConfirmationScopeAndOneUse(t *testing.T) {
	directory := t.TempDir()
	provider := NewCodexProvider(CredentialStore{})
	model, mode, key := persistentReasoningModel, localenv.OpenAIAPIKeyMode, "offline-key"
	contacted := make(chan string, 4)
	endpoint := errorLoggingRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != openAIAPIURL || req.Header.Get("Authorization") != "Bearer offline-key" {
			t.Error("background request did not use the separately configured API key")
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
		}
		contacted <- string(body)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"resp_one","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"known result"}]}]}`))}, nil
	})
	command, stop, err := registerPersistentRuns(context.Background(), provider, func(int64) (ModelState, error) { return ModelState{Selection: ModelSelection{ID: model}}, nil }, func() (int64, error) { return 9, nil }, directory, func() (map[string]string, error) {
		return map[string]string{localenv.OpenAIModeName: mode, localenv.OpenAIKeyName: key}, nil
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
		if !ok || !persistentJobID.MatchString(id) || !strings.Contains(reply, "specific offline task") || !strings.Contains(reply, "billed separately") || strings.Contains(reply, key) {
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
	key = ""
	if reply := command(origin, "/background confirm "+id); !strings.Contains(reply, "private /env") || strings.Contains(reply, "run started") {
		t.Fatal("confirmation did not reject a removed key")
	}
	if _, err := os.Lstat(filepath.Join(directory, id+".json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("confirmation without the key created a durable job")
	}
	if reply, err := start(origin, `{"task":"specific offline task"}`); err != nil || !strings.Contains(reply, "private /env") || strings.Contains(reply, "/background confirm") {
		t.Fatal("proposal did not reject a missing key")
	}
	key = "offline-key"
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

func TestPersistentReadinessIsLocalRedactedAndShared(t *testing.T) {
	provider := NewCodexProvider(CredentialStore{})
	model, key := persistentReasoningModel, "offline-secret-value"
	var environmentErr error
	reads := 0
	endpoint := errorLoggingRoundTripper(func(req *http.Request) (*http.Response, error) {
		t.Error("readiness unexpectedly contacted the provider")
		return nil, errors.New("unexpected provider call")
	})
	_, stop, err := registerPersistentRuns(context.Background(), provider, func(int64) (ModelState, error) {
		return ModelState{Selection: ModelSelection{ID: model}}, nil
	}, func() (int64, error) { return 9, nil }, t.TempDir(), func() (map[string]string, error) {
		reads++
		return map[string]string{localenv.OpenAIModeName: "subscription", localenv.OpenAIKeyName: key}, environmentErr
	}, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	ready, ok := provider.tools.handler(persistentReadinessTool)
	if !ok {
		t.Fatal("readiness tool is not registered")
	}
	origin := WithPersistentRequester(WithConversationID(context.Background(), 9), 9)
	check := func(ctx context.Context, args, expected string) {
		t.Helper()
		reply, err := ready(ctx, args)
		if err != nil || !strings.Contains(reply, expected) || strings.Contains(reply, "offline-secret-value") || strings.Contains(reply, "/background confirm") {
			t.Fatal("unexpected or unsafe readiness result")
		}
	}
	check(context.Background(), `{}`, "paired Telegram requester")
	check(origin, `null`, "empty JSON object")
	model = "other"
	check(origin, `{}`, "requires Astra")
	if reads != 0 {
		t.Fatal("ineligible readiness read protected settings")
	}
	model = persistentReasoningModel
	check(origin, `{}`, "Ready to propose")
	for _, invalid := range []string{"", "offline-secret-value invalid", "offline-secret-value\x00", "offline-secret-valueé"} {
		key = invalid
		check(origin, `{}`, "private /env")
	}
	// Opaque load errors must never be treated as user-facing setup messages.
	environmentErr = errors.New("persistent reasoning offline-secret-value")
	check(origin, `{}`, "eligibility could not be verified")
	clock := time.Unix(1000, 0)
	var checked bool
	jobs, err := scheduler.New(scheduler.Options{
		Path: filepath.Join(t.TempDir(), "jobs.json"),
		Now:  func() time.Time { return clock },
		JobExecutor: func(ctx context.Context, job scheduler.Job) error {
			ctx = WithScheduledCronJobID(context.WithValue(ctx, scheduledTurnKey{}, true), job.ID)
			if !genuineScheduledCronContext(ctx) {
				t.Error("expected genuine scheduled turn")
			}
			_, defined := findToolDefinition(provider.tools.definitionsFor(ctx), persistentReadinessTool)
			handler, available := provider.tools.handlerFor(persistentReadinessTool, ctx)
			if !defined || !available {
				t.Error("readiness is missing from the shared registry")
				return nil
			}
			reply, err := handler(ctx, `{}`)
			if err != nil || !strings.Contains(reply, "paired Telegram requester") {
				t.Error("scheduled turn bypassed requester authorization")
			}
			checked = true
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.Add(scheduler.Job{Kind: scheduler.ScheduleEvery, EverySeconds: 60, Message: "offline readiness check"}); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Minute)
	if jobs.RunDue(context.Background()) != 1 || !checked {
		t.Fatal("scheduled readiness check did not run")
	}
}
