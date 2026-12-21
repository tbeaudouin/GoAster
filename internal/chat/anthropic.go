package chat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"goaster/internal/diagnostics"
)

const anthropicMessagesURL = "https://api.anthropic.com/v1/messages"
const anthropicVersion = "2023-06-01"

// Translate the shared turn input without moving transcript data into system.
func anthropicPayload(model, instructions string, input []codexInputItem, tools []codexTool) ([]byte, error) {
	type message struct {
		Role    string           `json:"role"`
		Content []map[string]any `json:"content"`
	}
	messages := make([]message, 0, len(input))
	appendBlock := func(role string, block map[string]any) {
		if len(messages) == 0 || messages[len(messages)-1].Role != role {
			messages = append(messages, message{Role: role})
		}
		i := len(messages) - 1
		messages[i].Content = append(messages[i].Content, block)
	}
	calls := make(map[string]bool)
	for _, item := range input {
		switch item.Type {
		case "message":
			role := item.Role
			switch role {
			case "developer":
				// Stored developer text can include model-generated summaries. Only
				// fixed app instructions are eligible for the privileged field.
				if len(item.Content) == 1 && item.Content[0].Type == "input_text" && (item.trustedInstruction || item.Content[0].Text == contextTrimNotice || item.Content[0].Text == summarizeConversationInstruction) {
					instructions += "\n\n" + item.Content[0].Text
					continue
				}
				role = "user"
			case "user", "assistant":
			default:
				return nil, errors.New("unsupported Claude conversation role")
			}
			for _, content := range item.Content {
				switch content.Type {
				case "input_text", "output_text":
					if strings.TrimSpace(content.Text) != "" {
						appendBlock(role, map[string]any{"type": "text", "text": content.Text})
					}
				case "input_image":
					mime, data, ok := strings.Cut(strings.TrimPrefix(content.ImageURL, "data:"), ";base64,")
					if !ok || data == "" || role != "user" || (mime != "image/jpeg" && mime != "image/png" && mime != "image/gif" && mime != "image/webp") {
						return nil, errors.New("unsupported Claude image format")
					}
					appendBlock(role, map[string]any{"type": "image", "source": map[string]string{"type": "base64", "media_type": mime, "data": data}})
				default:
					return nil, errors.New("unsupported Claude content block")
				}
			}
		case "function_call":
			if _, seen := calls[item.CallID]; seen || item.CallID == "" || !anthropicObject(item.Arguments) {
				return nil, errors.New("invalid Claude tool call")
			}
			calls[item.CallID] = false
			appendBlock("assistant", map[string]any{"type": "tool_use", "id": item.CallID, "name": item.Name, "input": json.RawMessage(item.Arguments)})
		case "function_call_output":
			if done, exists := calls[item.CallID]; !exists || done {
				return nil, errors.New("unpaired Claude tool result")
			}
			calls[item.CallID] = true
			appendBlock("user", map[string]any{"type": "tool_result", "tool_use_id": item.CallID, "content": item.Output})
		default:
			return nil, errors.New("unsupported Claude turn item")
		}
	}
	for _, done := range calls {
		if !done {
			return nil, errors.New("missing Claude tool result")
		}
	}
	payload := map[string]any{"model": model, "system": instructions, "messages": messages, "max_tokens": 8192, "stream": true}
	if len(tools) > 0 {
		definitions := make([]map[string]any, 0, len(tools))
		for _, tool := range tools {
			definitions = append(definitions, map[string]any{"name": tool.Name, "description": tool.Description, "input_schema": tool.Parameters})
		}
		payload["tools"] = definitions
	}
	return json.Marshal(payload)
}

func anthropicObject(s string) bool {
	return strings.HasPrefix(strings.TrimSpace(s), "{") && json.Valid([]byte(s))
}

type anthropicBlock struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Text  string          `json:"text"`
	Input json.RawMessage `json:"input"`
}

type anthropicEvent struct {
	Type  string         `json:"type"`
	Index int            `json:"index"`
	Block anthropicBlock `json:"content_block"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
}

func parseAnthropicStream(body []byte) (codexParsedResponse, error) {
	invalid := errors.New("malformed Claude stream")
	result := codexParsedResponse{}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 4096), maxResponseBody)
	var text, args strings.Builder
	var block anthropicBlock
	active, started := false, false
	index := 0
	stop := ""
	ids := make(map[string]bool)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var event anthropicEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data:")), &event); err != nil {
			return codexParsedResponse{}, invalid
		}
		switch event.Type {
		case "ping":
		case "error":
			return codexParsedResponse{}, ModelStreamError{Classification: modelStreamProviderError}
		case "message_start":
			if started {
				return codexParsedResponse{}, invalid
			}
			started = true
		case "content_block_start":
			if !started || active || stop != "" || event.Index != index {
				return codexParsedResponse{}, invalid
			}
			active, block = true, event.Block
			switch block.Type {
			case "text":
				text.WriteString(block.Text)
			case "thinking", "redacted_thinking":
				// These are opaque and are not requested or copied into history.
			case "tool_use":
				if block.ID == "" || block.Name == "" || ids[block.ID] || !anthropicObject(string(block.Input)) {
					return codexParsedResponse{}, invalid
				}
				ids[block.ID] = true
			default:
				return codexParsedResponse{}, ModelStreamError{Classification: modelStreamUnrecognizedEvent}
			}
		case "content_block_delta":
			if !active || event.Index != index {
				return codexParsedResponse{}, invalid
			}
			switch {
			case block.Type == "text" && event.Delta.Type == "text_delta":
				text.WriteString(event.Delta.Text)
			case block.Type == "thinking" && (event.Delta.Type == "thinking_delta" || event.Delta.Type == "signature_delta"):
			case block.Type == "tool_use" && event.Delta.Type == "input_json_delta":
				args.WriteString(event.Delta.PartialJSON)
			default:
				return codexParsedResponse{}, invalid
			}
		case "content_block_stop":
			if !active || event.Index != index {
				return codexParsedResponse{}, invalid
			}
			if block.Type == "tool_use" {
				argument := args.String()
				if argument == "" {
					argument = string(block.Input)
				}
				if !anthropicObject(argument) {
					return codexParsedResponse{}, invalid
				}
				result.ToolCalls = append(result.ToolCalls, codexFunctionCall{CallID: block.ID, Name: block.Name, Arguments: argument})
				args.Reset()
			}
			index++
			active = false
		case "message_delta":
			if !started || active || stop != "" {
				return codexParsedResponse{}, invalid
			}
			stop = event.Delta.StopReason
		case "message_stop":
			if !started || active || stop == "" {
				return codexParsedResponse{}, invalid
			}
			if len(result.ToolCalls) != 0 && stop == "tool_use" || len(result.ToolCalls) == 0 && stop == "end_turn" && strings.TrimSpace(text.String()) != "" {
				result.Text = text.String()
				return result, nil
			}
			return codexParsedResponse{}, ModelStreamError{Classification: modelStreamResponseIncomplete}
		}
	}
	return codexParsedResponse{}, errors.Join(io.ErrUnexpectedEOF, scanner.Err())
}

// Execute one model request. The shared turn loop owns all tool side effects.
func requestAnthropic(ctx context.Context, client http.Client, endpoint, key string, payload []byte) (codexParsedResponse, int, error, string) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return codexParsedResponse{}, 0, wrapProviderFailure("pre-stream", 0, err), ""
	}
	request.Header.Set("x-api-key", key)
	request.Header.Set("anthropic-version", anthropicVersion)
	request.Header.Set("content-type", "application/json")
	request.Header.Set("accept", "text/event-stream")
	release, err := providerCalls.acquire(ctx)
	if err != nil {
		return codexParsedResponse{}, 0, wrapProviderFailure("pre-stream", 0, err), ""
	}
	defer release()
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	requestContext := ctx
	if client.Timeout > 0 {
		var cancel context.CancelFunc
		requestContext, cancel = context.WithTimeout(ctx, client.Timeout)
		defer cancel()
	}
	response, err := transport.RoundTrip(request.WithContext(requestContext))
	if err != nil {
		return codexParsedResponse{}, 0, wrapProviderFailure("pre-stream", 0, err), ""
	}
	if response == nil || response.Body == nil {
		return codexParsedResponse{}, 0, wrapProviderFailure("pre-stream", 0, errCodexResponseBodyMissing), ""
	}
	defer response.Body.Close()
	status := response.StatusCode
	id := diagnostics.RequestID(response.Header.Get("request-id"))
	backend := backendError{prefix: "Claude Messages request failed", status: status, requestID: id}
	body, readErr := readLimited(response.Body)
	if status != http.StatusOK {
		var envelope struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &envelope) == nil {
			switch envelope.Error.Type {
			case "authentication_error", "permission_error", "not_found_error", "invalid_request_error", "rate_limit_error", "overloaded_error", "billing_error", "api_error", "request_too_large":
				backend.kind = envelope.Error.Type
			case "":
			default:
				backend.kindState = "unrecognized"
			}
		}
		return codexParsedResponse{}, status, wrapProviderFailure("pre-stream", status, errors.Join(backend, readErr)), response.Header.Get("Retry-After")
	}
	if readErr != nil {
		return codexParsedResponse{}, status, wrapProviderFailure("stream", status, ModelStreamError{Classification: modelStreamInterruptedRead, Reference: requestReference(ctx), Cause: errors.Join(readErr, backend)}), response.Header.Get("Retry-After")
	}
	parsed, err := parseAnthropicStream(body)
	if err != nil {
		stream, ok := err.(ModelStreamError)
		if !ok {
			stream.Classification = modelStreamMalformedEvent
			if errors.Is(err, io.ErrUnexpectedEOF) {
				stream.Classification = modelStreamPrematureEOF
			}
		}
		stream.Reference, stream.Cause = requestReference(ctx), errors.Join(err, backend)
		return codexParsedResponse{}, status, wrapProviderFailure("stream", status, stream), response.Header.Get("Retry-After")
	}
	return parsed, status, nil, ""
}
