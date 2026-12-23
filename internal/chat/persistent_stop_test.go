package chat

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"goaster/internal/localenv"
)

func TestPersistentStopAndRecovery(t *testing.T) {
	dir := t.TempDir()
	origin := persistentOrigin{UserID: 9, ChatID: -20, ThreadID: 33}
	ctx := func(o persistentOrigin) context.Context {
		return WithPersistentRequester(WithConversationThreadID(WithConversationID(context.Background(), o.ChatID), o.ThreadID), o.UserID)
	}
	store := persistentStore{directory: dir}
	job := persistentJob{ID: strings.Repeat("a", 32), Origin: origin, ConversationType: "supergroup", CreatedAt: time.Now(), Work: persistentWork{Phase: "polling", ResponseID: "resp_pending", Deadline: time.Now().Add(time.Hour)}}
	if err := store.save(job, true); err != nil {
		t.Fatal(err)
	}
	calls := make(chan string, 8)
	release := make(chan struct{})
	transport := errorLoggingRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls <- req.Method + " " + req.URL.String()
		if req.Method == http.MethodGet {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		if req.Method != http.MethodPost || req.URL.String() != openAIAPIURL+"/resp_pending/cancel" || req.Header.Get("Authorization") != "Bearer offline-key" {
			return nil, errors.New("unexpected offline request")
		}
		select {
		case <-release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"resp_pending","status":"cancelled"}`))}, nil
	})
	register := func() (func(context.Context, string) string, func(), ToolHandler) {
		t.Helper()
		provider := NewCodexProvider(CredentialStore{})
		command, stop, err := registerPersistentRuns(context.Background(), provider, func() (int64, error) { return 9, nil }, dir, func() (map[string]string, error) {
			return map[string]string{localenv.OpenAIKeyName: "offline-key"}, nil
		}, transport)
		if err != nil {
			t.Fatal(err)
		}
		propose, _ := provider.tools.handler(persistentStartTool)
		return command, stop, propose
	}
	waitCall := func(want string) {
		t.Helper()
		select {
		case got := <-calls:
			if got != want {
				t.Fatalf("request = %s; want %s", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing provider request")
		}
	}
	cmd, stop, propose := register()
	defer stop()
	waitCall("GET " + openAIAPIURL + "/resp_pending")
	if reply, err := propose(ctx(origin), `{"task":"other task"}`); err != nil || !strings.Contains(reply, "already has a background run") {
		t.Fatal("same topic allowed another task")
	}
	other := origin
	other.ThreadID++
	if reply, err := propose(ctx(other), `{"task":"independent topic"}`); err != nil || !strings.Contains(reply, "/background confirm\n") {
		t.Fatal("other topic could not propose")
	}
	if reply := cmd(ctx(other), "/background stop"); !strings.Contains(reply, "No running") {
		t.Fatal("other topic reached the run")
	}
	if reply := cmd(ctx(origin), "/background stop"); !strings.Contains(reply, "stop requested") {
		t.Fatalf("stop reply: %s", reply)
	}
	waitCall("POST " + openAIAPIURL + "/resp_pending/cancel")
	if reply := cmd(ctx(origin), "/background status"); !strings.Contains(reply, "cancellation is pending") {
		t.Fatalf("status reply: %s", reply)
	}
	if reply := cmd(ctx(origin), "/background stop"); !strings.Contains(reply, "already requested") {
		t.Fatal("duplicate stop was not recognized")
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(cmd(ctx(origin), "/background status"), "ended: cancelled") {
		if time.Now().After(deadline) {
			t.Fatal("provider cancellation was not recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	cmd, stop, _ = register()
	defer stop()
	if reply := cmd(ctx(origin), "/background status"); !strings.Contains(reply, "ended: cancelled") {
		t.Fatal("restart lost the final status")
	}
	select {
	case <-calls:
		t.Fatal("restart replayed provider work")
	default:
	}
}

func TestPersistentStopDoesNotReplayUncertainCancellation(t *testing.T) {
	store := persistentStore{directory: t.TempDir()}
	for _, phase := range []string{"submitting", "running_tool", "cancelling"} {
		job := persistentJob{ID: strings.Repeat("b", 32), Origin: persistentOrigin{UserID: 1, ChatID: 1}, Work: persistentWork{Phase: phase, StopRequested: true, Deadline: time.Now().Add(time.Hour)}}
		if err := store.save(job, phase == "submitting"); err != nil {
			t.Fatal(err)
		}
		finishPersistentStop(context.Background(), store, job, func() (map[string]string, error) {
			t.Fatal("uncertain stop must not contact the provider")
			return nil, nil
		}, nil)
		got, err := store.load(job.ID)
		if err != nil || got.Work.Phase != "stop_uncertain" {
			t.Fatal("in-flight outcome not preserved as uncertain")
		}
	}
}
