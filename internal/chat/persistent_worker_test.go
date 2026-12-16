package chat

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestPersistentWorkerCheckpointsAndContinues(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	job := persistentWork{Phase: "ready", Deadline: now.Add(24 * time.Hour)}
	var disk persistentWork
	requests, effects := 0, 0
	worker := persistentWorker{
		now: func() time.Time { return now }, limit: 3,
		checkpoint: func(state persistentWork) error { disk = state; return nil },
		handler: func(name string, _ context.Context) (ToolHandler, bool) {
			return func(_ context.Context, args string) (string, error) {
				if disk.Phase != "running_tool" || disk.Calls[0].ID != "call_one" || args != "{}" {
					t.Fatal("tool invoked before its call was durably marked")
				}
				effects++
				return "saved result", nil
			}, true
		},
		request: func(_ context.Context, id string, payload []byte) (persistentResponse, error) {
			requests++
			switch requests {
			case 1:
				if id != "" || disk.Phase != "submitting" {
					t.Fatal("submission not marked")
				}
				return persistentResponse{ID: "resp_one", Status: "queued"}, nil
			case 2:
				if id != "resp_one" || len(payload) != 0 {
					t.Fatal("must poll stored ID")
				}
				return persistentResponse{ID: id, Status: "completed", Output: []json.RawMessage{
					json.RawMessage(`{"type":"reasoning_deadline","deadline":"2026-01-01T04:00:00Z"}`),
					json.RawMessage(`{"type":"clock_call"}`),
					json.RawMessage(`{"type":"clock_call_output"}`),
					json.RawMessage(`{"type":"function_call","name":"shell_execute","call_id":"call_one","arguments":"{}"}`),
					json.RawMessage(`{"type":"function_call","name":"cron","call_id":"call_two","arguments":"{}"}`),
				}}, nil
			case 3:
				if id != "" || disk.Phase != "submitting" || effects != 1 {
					t.Fatal("invalid continuation state")
				}
				var data struct {
					Previous string `json:"previous_response_id"`
					Input    []codexInputItem
				}
				if err := json.Unmarshal(payload, &data); err != nil {
					t.Fatal(err)
				}
				if data.Previous != "resp_one" || len(data.Input) != 2 || data.Input[0].Output != "saved result" || data.Input[1].CallID != "call_two" || data.Input[1].Output == "" {
					t.Fatal("continuation did not use checkpointed outputs")
				}
				return persistentResponse{ID: "resp_two", Status: "completed", Output: []json.RawMessage{json.RawMessage(`{"type":"message","content":[{"type":"output_text","text":"done"}]}`)}}, nil
			default:
				t.Fatal("unexpected request")
				return persistentResponse{}, nil
			}
		},
	}
	for _, phase := range []string{"polling", "tools", "tools", "tools", "completed"} {
		next, err := worker.advance(context.Background(), job, "test task")
		if err != nil || next.Phase != phase {
			t.Fatalf("want %s, got %s: %v", phase, next.Phase, err)
		}
		job = next
	}
	if job.Result != "done" || effects != 1 || requests != 3 || !job.Deadline.Equal(now.Add(4*time.Hour)) {
		t.Fatal("incorrect terminal state")
	}
}

func TestPersistentWorkerDoesNotReplayUncertainWork(t *testing.T) {
	for _, phase := range []string{"submitting", "running_tool"} {
		worker := persistentWorker{checkpoint: func(state persistentWork) error { return nil }}
		next, err := worker.advance(context.Background(), persistentWork{Phase: phase}, "test task")
		if err != nil || next.Phase != "uncertain" {
			t.Fatal("in-flight work was not marked uncertain")
		}
	}
	now := time.Now()
	marker := errors.New("offline submit outcome unknown")
	attempts := 0
	worker := persistentWorker{now: func() time.Time { return now }, checkpoint: func(persistentWork) error { return nil }, request: func(context.Context, string, []byte) (persistentResponse, error) {
		attempts++
		return persistentResponse{}, marker
	}}
	next, err := worker.advance(context.Background(), persistentWork{Phase: "ready", Deadline: now.Add(time.Hour)}, "test task")
	if !errors.Is(err, marker) || next.Phase != "submitting" || attempts != 1 {
		t.Fatal("uncertain submission was lost or replayed")
	}
	next, err = worker.advance(context.Background(), next, "test task")
	if err != nil || next.Phase != "uncertain" || attempts != 1 {
		t.Fatal("uncertain submission replayed after recovery")
	}
}
