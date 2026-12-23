package chat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goaster/internal/localenv"
)

func TestPersistentProgressValidation(t *testing.T) {
	for _, input := range []string{
		`{`, `null`, `{"steps":[]}`, `{"steps":[null]}`,
		`{"steps":[{"state":"unknown","label":"Working"}]}`,
		`{"steps":[{"state":"done","label":"\n \u001b[0m"}]}`,
		`{"steps":[{"state":"done","label":"` + strings.Repeat("é", 81) + `"}]}`,
		`{"steps":[` + strings.Repeat(`{"state":"done","label":"a"},`, 6) + `{"state":"next","label":"b"}]}`,
		strings.Repeat(" ", 8192) + `{"steps":[{"state":"next","label":"b"}]}`,
	} {
		if got := parsePersistentProgress(input, nil); len(got) != 0 {
			t.Fatal("accepted invalid checklist")
		}
	}
	steps := parsePersistentProgress(`{"steps":[{"state":"blocked","label":"Waiting\n\u001b[31m for review\u202e"}]}`, nil)
	if len(steps) != 1 || steps[0].Label != "Waiting for review" {
		t.Fatalf("progress label was not normalized: %+v", steps)
	}
}

func TestPersistentProgressInvalidAndRepeatedUpdatesPreserveCheckpoint(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	steps := []persistentProgressStep{{Label: "Drafted report", State: "done"}}
	job := persistentWork{Phase: "tools", Deadline: now.Add(time.Hour), Progress: persistentProgress{UpdatedAt: now.Add(-time.Minute), Steps: steps}}
	for _, tc := range []struct {
		steps []persistentProgressStep
		want  string
	}{
		{nil, "not changed"}, {steps, "recorded"},
	} {
		job.Calls = []persistentCall{{ID: "call_progress", Name: persistentProgressTool, ProgressSteps: tc.steps}}
		checkpoints := 0
		saveFailure := errors.New("offline checkpoint failure")
		worker := persistentWorker{now: func() time.Time { return now }, limit: 1, checkpoint: func(next persistentWork) error {
			checkpoints++
			if next.Phase != "tools" || !next.Calls[0].Recorded || !strings.Contains(next.Calls[0].Result, tc.want) {
				t.Fatal("checklist and call acknowledgment must be committed together without an external tool marker")
			}
			return saveFailure
		}}
		next, err := worker.advance(context.Background(), job, "offline task")
		if !errors.Is(err, saveFailure) || checkpoints != 1 || next.Calls[0].Recorded || next.ToolCount != 0 {
			t.Fatal("failed checkpoint changed the previous state or lost the error")
		}
		worker.checkpoint = func(persistentWork) error { return nil }
		next, err = worker.advance(context.Background(), job, "offline task")
		if err != nil || !next.Progress.UpdatedAt.Equal(job.Progress.UpdatedAt) || next.Progress.Steps[0] != steps[0] || next.ToolCount != 1 {
			t.Fatal("invalid or identical update changed the actual checklist or failed to account for the call")
		}
	}
}

func TestPersistentProgressMalformedProviderArgumentsRemainRecoverable(t *testing.T) {
	for _, arguments := range []string{`"{malformed"`, `null`, `17`} {
		raw := json.RawMessage(`{"type":"function_call","name":"update_background_progress","call_id":"call_update","arguments":` + arguments + `}`)
		calls, _, _, err := persistentCompletedOutput([]json.RawMessage{raw})
		if err != nil || len(calls) != 1 || calls[0].ID != "call_update" || parsePersistentProgress(calls[0].Arguments, nil) != nil {
			t.Fatal("malformed progress should reach the worker for a safe acknowledgment")
		}
	}
}

func TestPersistentProgressThroughTelegramStatus(t *testing.T) {
	directory := t.TempDir()
	provider := NewCodexProvider(CredentialStore{})
	if _, ok := provider.tools.handler(persistentProgressTool); ok {
		t.Fatal("background-only progress tool available outside its worker")
	}
	const syntheticSecret = "offline-progress-redaction-sentinel"
	continued := make(chan int, 3)
	release := make(chan struct{})
	requests := 0
	transport := errorLoggingRoundTripper(func(req *http.Request) (*http.Response, error) {
		requests++
		continued <- requests
		select {
		case <-release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		var reply string
		switch requests {
		case 1:
			reply = `{"id":"resp_first","status":"completed","output":[{"type":"function_call","name":"update_background_progress","call_id":"call_first","arguments":{"steps":[{"state":"in_progress","label":"Gathering notes ` + syntheticSecret + `"},{"state":"next","label":"Draft a summary"}]}}]}`
		case 2, 3:
			var payload struct{ Input []codexInputItem }
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || len(payload.Input) != 1 || payload.Input[0].Output != "Background checklist recorded." {
				t.Error("continuation did not acknowledge the checkpoint")
			}
			if requests == 2 {
				reply = `{"id":"resp_second","status":"completed","output":[{"type":"function_call","name":"update_background_progress","call_id":"call_second","arguments":{"steps":[{"state":"done","label":"Gathered notes"},{"state":"blocked","label":"Waiting for one source"}]}}]}`
			} else {
				reply = `{"id":"resp_third","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"Final answer"}]}]}`
			}
		default:
			t.Error("unexpected request")
			return nil, errors.New("offline unexpected request")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	command, stop, err := registerPersistentRuns(context.Background(), provider, func() (int64, error) { return 9, nil }, directory, func() (map[string]string, error) {
		return map[string]string{localenv.OpenAIKeyName: "offline-api", "OTHER_KEY": syntheticSecret}, nil
	}, transport)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	scope := func(user, chat, thread int64) context.Context {
		return WithPersistentRequester(WithConversationThreadID(WithConversationID(context.Background(), chat), thread), user)
	}
	origin := scope(9, -20, 33)
	start, _ := provider.tools.handler(persistentStartTool)
	reply, err := start(origin, `{"task":"specific offline multi-step task"}`)
	if err != nil || !strings.Contains(reply, "/background confirm\n") {
		t.Fatal("proposal failed")
	}
	if reply := command(origin, "/background confirm"); !strings.Contains(reply, "run started") {
		t.Fatal("confirmation failed")
	}
	wait := func(n int) {
		t.Helper()
		select {
		case got := <-continued:
			if got != n {
				t.Fatal("unexpected request sequence")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for offline provider request")
		}
	}
	statusCommand := "/background status"
	wait(1)
	if got := command(origin, statusCommand); !strings.Contains(got, "No progress update yet.") {
		t.Fatalf("missing waiting state: %q", got)
	}
	release <- struct{}{}
	wait(2)
	got := command(origin, statusCommand)
	if !strings.Contains(got, "Last updated: ") || !strings.Contains(got, " UTC\nIn progress: Gathering notes [REDACTED]\nNext: Draft a summary") {
		t.Fatalf("missing first sanitized progress update: %q", got)
	}
	for _, other := range []context.Context{scope(8, -20, 33), scope(9, -19, 33), scope(9, -20, 34)} {
		if got := command(other, statusCommand); got != "Background run not found in this conversation." {
			t.Fatal("progress was exposed outside its origin")
		}
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatal("expected one durable job")
	}
	state, err := os.ReadFile(filepath.Join(directory, entries[0].Name()))
	if err != nil || strings.Contains(string(state), syntheticSecret) {
		t.Fatal("unredacted progress argument was saved")
	}
	status, ok := provider.tools.handler(persistentStatusTool)
	if !ok {
		t.Fatal("status tool missing")
	}
	sharedResult, err := status(origin, `{}`)
	if err != nil || sharedResult != got {
		t.Fatal("status tool and command returned different checkpoints")
	}
	release <- struct{}{}
	wait(3)
	if got := command(origin, statusCommand); !strings.Contains(got, "Done: Gathered notes\nBlocked: Waiting for one source") || strings.Contains(got, "Draft a summary") {
		t.Fatalf("status did not replace the first checklist: %q", got)
	}
	close(release)
	for deadline := time.Now().Add(5 * time.Second); ; {
		if command(origin, statusCommand) == "Background run completed.\nFinal answer" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("completed run did not return just the final answer")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
