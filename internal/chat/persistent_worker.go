package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// A job is checkpointed before and after each operation with side effects.
// A worker that encounters an in-flight marker on recovery must not replay it.
type persistentWork struct {
	StopRequested bool               `json:"stop_requested,omitempty"`
	ResponseID    string             `json:"response_id,omitempty"`
	Phase         string             `json:"phase"`
	Deadline      time.Time          `json:"deadline"`
	Calls         []persistentCall   `json:"calls,omitempty"`
	SeenCalls     []string           `json:"seen_calls,omitempty"`
	ToolCount     int                `json:"tool_count,omitempty"`
	Result        string             `json:"result,omitempty"`
	Progress      persistentProgress `json:"progress,omitzero"`
}

type persistentCall struct {
	ID            string                   `json:"id"`
	Name          string                   `json:"name"`
	Arguments     string                   `json:"arguments,omitempty"`
	Result        string                   `json:"result,omitempty"`
	Recorded      bool                     `json:"recorded,omitempty"`
	ProgressSteps []persistentProgressStep `json:"progress_steps,omitempty"`
}

type persistentWorker struct {
	request        func(context.Context, string, []byte) (persistentResponse, error)
	checkpoint     func(persistentWork) error
	handler        func(string, context.Context) (ToolHandler, bool)
	tools          []codexTool
	instructions   string
	redactProgress func(string) string
	limit          int
	now            func() time.Time
}

// advance performs one durable transition. The caller schedules further polls;
// it must serialize advances for a job and stop on any error.
func (w persistentWorker) advance(ctx context.Context, job persistentWork, task string) (persistentWork, error) {
	save := func(next persistentWork) (persistentWork, error) {
		if err := w.checkpoint(next); err != nil {
			return job, fmt.Errorf("checkpoint persistent job: %w", err)
		}
		return next, nil
	}
	phase := job.Phase
	switch phase {
	case "submitting", "running_tool":
		job.Phase = "uncertain"
		return save(job)
	case "completed", "failed", "incomplete", "cancelled", "expired", "uncertain":
		return job, nil
	case "ready", "polling", "tools":
	default:
		return job, errors.New("unrecognized persistent job phase")
	}
	if err := ctx.Err(); err != nil {
		return job, err
	}
	if job.Deadline.IsZero() {
		return job, errors.New("persistent job has no deadline")
	}
	if !w.now().Before(job.Deadline) && phase != "polling" {
		job.Phase = "expired"
		return save(job)
	}
	requestID := ""
	var payload []byte
	var err error
	switch phase {
	case "ready":
		payload, err = persistentPayload("", []codexInputItem{{Type: "message", Role: "user", Content: []codexInputContent{{Type: "input_text", Text: task}}}}, w.tools, w.instructions)
	case "polling":
		requestID = job.ResponseID
		if !persistentResponseID.MatchString(requestID) {
			return job, errors.New("persistent job has no valid response to poll")
		}
	case "tools":
		inputs := make([]codexInputItem, 0, len(job.Calls))
		for i, call := range job.Calls {
			if call.Recorded {
				inputs = append(inputs, codexInputItem{Type: "function_call_output", CallID: call.ID, Output: call.Result})
				continue
			}
			if job.ToolCount >= w.limit {
				return job, errors.New("persistent run exhausted its tool call budget")
			}
			if call.Name == persistentProgressTool {
				// No external action: save the checklist and the call acknowledgment
				// together. Recovery sees either both or neither.
				next := job
				next.Calls = slices.Clone(job.Calls)
				next.ToolCount++
				result := "Provide 1 to 6 short steps using done, in_progress, blocked, or next. The checklist was not changed."
				if len(call.ProgressSteps) > 0 {
					if !slices.Equal(call.ProgressSteps, job.Progress.Steps) {
						next.Progress = persistentProgress{UpdatedAt: w.now().UTC(), Steps: call.ProgressSteps}
					}
					result = "Background checklist recorded."
				}
				next.Calls[i] = persistentCall{ID: call.ID, Name: call.Name, Result: result, Recorded: true}
				return save(next)
			}
			job.Calls = append([]persistentCall(nil), job.Calls...)
			job.ToolCount++
			handler, allowed := w.handler(call.Name, ctx)
			fallback := job
			if !persistentToolAllowed(call.Name) || !allowed {
				job.Calls[i].Result = "This tool is unavailable in a persistent background run."
			} else {
				marked := job
				marked.Phase = "running_tool"
				fallback = marked
				if _, err := save(marked); err != nil {
					return job, err
				}
				if err := ctx.Err(); err != nil {
					return marked, err
				}
				result, err := handler(ctx, call.Arguments)
				if err != nil {
					return marked, fmt.Errorf("persistent tool outcome uncertain: %w", err)
				}
				if len(result) > maxResponseBody/4 {
					return marked, errors.New("persistent tool result exceeds size limit; not replaying tool")
				}
				if result == "" {
					result = "(No output.)"
				}
				job.Calls[i].Result = result
			}
			job.Calls[i].Recorded = true
			job.Calls[i].Arguments = ""
			next, err := save(job)
			if err != nil {
				return fallback, err
			}
			return next, nil
		}
		payload, err = persistentPayload(job.ResponseID, inputs, w.tools, w.instructions)
	}
	if err != nil {
		return job, fmt.Errorf("prepare persistent request: %w", err)
	}
	if phase != "polling" {
		job.Phase = "submitting"
		if _, err := save(job); err != nil {
			return job, err
		}
	}
	if err := ctx.Err(); err != nil {
		return job, err
	}
	response, err := w.request(ctx, requestID, payload)
	if err != nil {
		return job, fmt.Errorf("request persistent response: %w", err)
	}
	// Record the provider ID before interpreting output or running tools.
	job.ResponseID = response.ID
	job.Phase = "polling"
	job.Calls = nil
	if _, err := save(job); err != nil {
		return job, err
	}
	switch response.Status {
	case "queued", "in_progress":
		return job, nil
	case "completed":
		calls, text, deadline, err := persistentCompletedOutput(response.Output)
		if err != nil {
			return job, err
		}
		if !deadline.IsZero() && deadline.Before(job.Deadline) {
			job.Deadline = deadline
		}
		if len(calls) > 0 {
			for _, call := range calls {
				for _, seen := range job.SeenCalls {
					if seen == call.ID {
						return job, errors.New("persistent function call ID was already seen")
					}
				}
			}
			if len(calls) > w.limit-job.ToolCount {
				return job, errors.New("persistent response exceeds remaining tool budget")
			}
			job.Phase = "tools"
			for i, call := range calls {
				if call.Name == persistentProgressTool {
					calls[i].ProgressSteps = parsePersistentProgress(call.Arguments, w.redactProgress)
					calls[i].Arguments = ""
				}
			}
			job.Calls = calls
			for _, call := range calls {
				job.SeenCalls = append(job.SeenCalls, call.ID)
			}
		} else {
			job.Phase = "completed"
			job.Result = boundText(text, 64<<10)
		}
	case "incomplete":
		job.Phase = "incomplete"
		if response.Incomplete.Reason == "reasoning_deadline_exceeded" {
			job.Phase = "expired"
		}
	case "failed", "cancelled":
		job.Phase = response.Status
	default:
		return job, errors.New("unrecognized persistent response status")
	}
	return save(job)
}

func persistentCompletedOutput(output []json.RawMessage) ([]persistentCall, string, time.Time, error) {
	calls := []persistentCall{}
	seen := make(map[string]bool)
	var text strings.Builder
	var deadline time.Time
	for _, raw := range output {
		var item struct {
			codexOutputItem
			Deadline string `json:"deadline"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, "", time.Time{}, fmt.Errorf("decode persistent output item: %w", err)
		}
		switch item.Type {
		case "message":
			text.WriteString(outputItemText(item.codexOutputItem))
		case "function_call":
			call := persistentCall{ID: strings.TrimSpace(item.CallID), Name: strings.TrimSpace(item.Name)}
			if call.Name == persistentProgressTool && call.ID != "" {
				// The worker will acknowledge invalid progress input without failing the task.
				call.Arguments, _ = codexArgumentsString(item.Arguments)
			} else {
				validated, err := codexFunctionCallFromItem(item.codexOutputItem)
				if err != nil {
					return nil, "", time.Time{}, err
				}
				call.Arguments = validated.Arguments
			}
			if seen[call.ID] {
				return nil, "", time.Time{}, errors.New("duplicate persistent function call ID")
			}
			seen[call.ID] = true
			calls = append(calls, call)
		case "reasoning_deadline":
			cutoff, err := time.Parse(time.RFC3339Nano, item.Deadline)
			if err != nil {
				return nil, "", time.Time{}, fmt.Errorf("parse persistent reasoning deadline: %w", err)
			}
			if deadline.IsZero() || cutoff.Before(deadline) {
				deadline = cutoff
			}
		case "clock_call", "clock_call_output", "current_time_reminder", "reasoning", "compaction":
			// Stored Responses preserve these items; hosted calls need no local output.
		default:
			return nil, "", time.Time{}, errors.New("unrecognized persistent response output item")
		}
	}
	if len(calls) == 0 && strings.TrimSpace(text.String()) == "" {
		return nil, "", time.Time{}, errors.New("completed persistent response had no text or function calls")
	}
	return calls, text.String(), deadline, nil
}
