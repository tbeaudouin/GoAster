package chat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPersistentPayload(t *testing.T) {
	tools := []codexTool{shellExecuteCodexTool, {Name: "cron"}, {Name: "cron_disable_self"}, {Name: persistentStartTool}, {Name: persistentReadinessTool}}
	for _, previous := range []string{"", "resp_previous"} {
		input := []codexInputItem{{Type: "message", Role: "user", Content: []codexInputContent{{Type: "input_text", Text: "test task"}}}}
		if previous != "" {
			input = []codexInputItem{{Type: "function_call_output", CallID: "call_one", Output: "test result"}}
		}
		body, err := persistentPayload(previous, input, tools, "Test trusted instructions.")
		if err != nil {
			t.Fatal(err)
		}
		var req struct {
			Model             string
			Background, Store bool
			Previous          string `json:"previous_response_id"`
			Instructions      string
			Tools             []map[string]any
			Reasoning         map[string]json.RawMessage
			Input             []codexInputItem
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatal(err)
		}
		if req.Model != persistentReasoningModel || !req.Background || !req.Store || req.Previous != previous || !strings.Contains(req.Instructions, persistentRunInstructions) || len(req.Input) != 1 || req.Input[0].Type != input[0].Type {
			t.Fatal("incorrect request properties")
		}
		if len(req.Reasoning) != 1 || string(req.Reasoning["experimental"]) != `{"persistent":{"deadline":"24h"}}` {
			t.Fatal("incorrect reasoning settings")
		}
		if len(req.Tools) != 2 || len(req.Tools[0]) != 1 || req.Tools[0]["type"] != "clock" || req.Tools[1]["name"] != "shell_execute" || req.Tools[1]["strict"] != false {
			t.Fatal("incorrect tool visibility or schema")
		}
	}
	if _, err := persistentPayload("", []codexInputItem{{Type: "message", Role: "system"}}, nil, ""); err == nil {
		t.Fatal("accepted system role")
	}
	if _, err := persistentPayload("resp_previous", []codexInputItem{{Type: "message", Role: "user"}}, nil, ""); err == nil {
		t.Fatal("accepted new user turn as a tool continuation")
	}
}

func TestPersistentCredentialAndRequests(t *testing.T) {
	key := Credential{AccessToken: "offline-test", apiKeyMode: true}
	calls := 0
	var method, endpoint, reply string
	var transportErr error
	status := http.StatusOK
	transport := errorLoggingRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != method || req.URL.String() != endpoint || req.Header.Get("Authorization") != "Bearer offline-test" || req.GetBody != nil {
			t.Error("unexpected request routing or authorization")
		}
		if transportErr != nil {
			return nil, transportErr
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	for _, cred := range []Credential{{AccessToken: "offline-subscription"}, {apiKeyMode: true, claudeMode: true, AccessToken: "offline-claude"}, {apiKeyMode: true}} {
		if _, err := requestPersistentResponse(context.Background(), transport, cred, persistentReasoningModel, "", []byte(`{}`)); err == nil {
			t.Fatal("unsupported authentication accepted")
		}
	}
	if _, err := requestPersistentResponse(context.Background(), transport, key, "other-model", "", []byte(`{}`)); err == nil {
		t.Fatal("unsupported model accepted")
	}
	if _, err := requestPersistentResponse(context.Background(), transport, key, persistentReasoningModel, "resp_1/other", nil); err == nil {
		t.Fatal("unsafe poll ID accepted")
	}
	if calls != 0 {
		t.Fatal("ineligible request reached the provider")
	}
	method, endpoint = http.MethodPost, openAIAPIURL
	reply = `{"id":"resp_one","status":"queued"}`
	got, err := requestPersistentResponse(context.Background(), transport, key, persistentReasoningModel, "", []byte(`{}`))
	if err != nil || got.Status != "queued" {
		t.Fatalf("submit failed: %v", err)
	}
	method, endpoint = http.MethodGet, openAIAPIURL+"/resp_one"
	for _, state := range []string{"in_progress", "completed", "failed", "cancelled", "incomplete"} {
		reply = `{"id":"resp_one","status":"` + state + `","incomplete_details":{"reason":"reasoning_deadline_exceeded"}}`
		got, err = requestPersistentResponse(context.Background(), transport, key, persistentReasoningModel, "resp_one", nil)
		if err != nil || got.Status != state || state == "incomplete" && got.Incomplete.Reason != "reasoning_deadline_exceeded" {
			t.Fatalf("unexpected poll result for %s: %v", state, err)
		}
	}
	reply = `{"id":"resp_different","status":"completed"}`
	if _, err = requestPersistentResponse(context.Background(), transport, key, persistentReasoningModel, "resp_one", nil); err == nil {
		t.Fatal("accepted mismatched poll result")
	}
	method, endpoint = http.MethodPost, openAIAPIURL
	transportErr = errors.New("offline transport error")
	before := calls
	if _, err = requestPersistentResponse(context.Background(), transport, key, persistentReasoningModel, "", []byte(`{}`)); !errors.Is(err, transportErr) || calls != before+1 {
		t.Fatal("transport failure lost or replayed")
	}
	transportErr = nil
	status = http.StatusTemporaryRedirect
	before = calls
	if _, err = requestPersistentResponse(context.Background(), transport, key, persistentReasoningModel, "", []byte(`{}`)); err == nil || calls != before+1 {
		t.Fatal("redirect accepted or followed")
	}
}
