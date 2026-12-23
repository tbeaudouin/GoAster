package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"
)

const persistentReasoningModel = "gpt-6.3-astra"

const persistentRunInstructions = "Do not create or change schedules, start another agent run, or work around approval gates through shell, scripts, or indirect interfaces. If the task requires one of those actions, report it for a foreground turn. Approval to start this run is not approval for other gated actions."

var (
	persistentResponseID           = regexp.MustCompile(`^resp_[a-zA-Z0-9_-]{1,200}$`)
	errPersistentAPIKeyUnavailable = errors.New("OpenAI API key is unavailable")
)

type persistentResponse struct {
	ID         string            `json:"id"`
	Status     string            `json:"status"`
	Output     []json.RawMessage `json:"output"`
	Incomplete struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
}

func validatePersistentCredential(credential Credential) error {
	if !credential.apiKeyMode || credential.claudeMode {
		return errors.New("persistent reasoning is not verified for the selected authentication path")
	}
	if credential.AccessToken == "" {
		return errPersistentAPIKeyUnavailable
	}
	return nil
}

func persistentPayload(previous string, input []codexInputItem, tools []codexTool, instructions string) ([]byte, error) {
	if previous != "" && !persistentResponseID.MatchString(previous) {
		return nil, errors.New("invalid previous response ID")
	}
	if len(input) == 0 {
		return nil, errors.New("persistent reasoning input is empty")
	}
	for _, item := range input {
		if previous == "" && (item.Type != "message" || item.Role != "user" && item.Role != "developer") ||
			previous != "" && (item.Type != "function_call_output" || item.Role != "" || item.CallID == "") {
			return nil, errors.New("unsupported persistent reasoning input item")
		}
	}
	definitions := []any{struct {
		Type string `json:"type"`
	}{Type: "clock"}}
	for i, tool := range append([]codexTool{persistentProgressToolDefinition}, tools...) {
		// The worker must also apply this predicate at dispatch.
		if (i > 0 && tool.Name == persistentProgressTool) || !persistentToolAllowed(tool.Name) {
			continue
		}
		definitions = append(definitions, struct {
			Type        string         `json:"type"`
			Name        string         `json:"name"`
			Description string         `json:"description"`
			Parameters  map[string]any `json:"parameters"`
			Strict      bool           `json:"strict"`
		}{"function", tool.Name, tool.Description, tool.Parameters, false})
	}
	payload := struct {
		Model        string           `json:"model"`
		Background   bool             `json:"background"`
		Store        bool             `json:"store"`
		Previous     string           `json:"previous_response_id,omitempty"`
		Input        []codexInputItem `json:"input"`
		Instructions string           `json:"instructions"`
		Tools        []any            `json:"tools"`
		Reasoning    json.RawMessage  `json:"reasoning"`
	}{persistentReasoningModel, true, true, previous, input, instructions + "\n\n" + persistentRunInstructions + "\n\n" + persistentProgressInstructions, definitions,
		json.RawMessage(`{"experimental":{"persistent":{"deadline":"24h"}}}`)}
	return json.Marshal(payload)
}

func persistentToolAllowed(name string) bool {
	switch name {
	case "cron", "cron_disable_self", migrationToolName, persistentStartTool, persistentReadinessTool:
		return false
	default:
		return true
	}
}

// requestPersistentResponse makes one bounded request. In particular a POST is
// never retried: the provider may have accepted it even if no ID reached us.
// A direct RoundTrip also prevents following redirects with an API key.
func requestPersistentResponse(ctx context.Context, transport http.RoundTripper, credential Credential, pollID string, payload []byte) (persistentResponse, error) {
	if pollID != "" {
		if !persistentResponseID.MatchString(pollID) || len(payload) != 0 {
			return persistentResponse{}, errors.New("invalid persistent response poll")
		}
		return doPersistentResponseRequest(ctx, transport, credential, http.MethodGet, "/"+pollID, pollID, nil)
	}
	if len(payload) == 0 {
		return persistentResponse{}, errors.New("persistent response payload is empty")
	}
	return doPersistentResponseRequest(ctx, transport, credential, http.MethodPost, "", "", payload)
}

func cancelPersistentResponse(ctx context.Context, transport http.RoundTripper, credential Credential, id string) (persistentResponse, error) {
	if !persistentResponseID.MatchString(id) {
		return persistentResponse{}, errors.New("invalid persistent response to cancel")
	}
	return doPersistentResponseRequest(ctx, transport, credential, http.MethodPost, "/"+id+"/cancel", id, nil)
}

func doPersistentResponseRequest(ctx context.Context, transport http.RoundTripper, credential Credential, method, suffix, expectedID string, payload []byte) (persistentResponse, error) {
	if err := validatePersistentCredential(credential); err != nil {
		return persistentResponse{}, err
	}
	release, err := providerCalls.acquire(ctx)
	if err != nil {
		return persistentResponse{}, fmt.Errorf("acquire persistent response request slot: %w", err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, openAIAPIURL+suffix, bytes.NewReader(payload))
	if err != nil {
		return persistentResponse{}, fmt.Errorf("build persistent response request: %w", err)
	}
	// Do not make a submitted request replayable by the underlying transport.
	request.GetBody = nil
	request.Header.Set("Authorization", "Bearer "+credential.AccessToken)
	request.Header.Set("Accept", "application/json")
	if len(payload) != 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		return persistentResponse{}, wrapProviderFailure("persistent transport", 0, err)
	}
	if response == nil || response.Body == nil {
		return persistentResponse{}, wrapProviderFailure("persistent response", 0, errCodexResponseMissing)
	}
	defer response.Body.Close()
	body, err := readLimited(response.Body)
	requestID := response.Header.Get("x-request-id")
	if err != nil {
		return persistentResponse{}, wrapProviderFailure("persistent body", response.StatusCode, errors.Join(err, backendErrorWithRequestID("persistent reasoning", requestID)))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return persistentResponse{}, wrapProviderFailure("persistent response", response.StatusCode, newBackendError("persistent reasoning", response.StatusCode, body, requestID))
	}
	var result persistentResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return persistentResponse{}, wrapProviderFailure("persistent decode", response.StatusCode, errors.Join(err, backendErrorWithRequestID("persistent reasoning", requestID)))
	}
	if !persistentResponseID.MatchString(result.ID) || expectedID != "" && result.ID != expectedID {
		return persistentResponse{}, wrapProviderFailure("persistent identity", response.StatusCode, backendErrorWithRequestID("invalid persistent response identity", requestID))
	}
	switch result.Status {
	case "queued", "in_progress", "completed", "incomplete", "failed", "cancelled":
		return result, nil
	default:
		return persistentResponse{}, wrapProviderFailure("persistent status", response.StatusCode, backendErrorWithRequestID("unrecognized persistent response status", requestID))
	}
}
