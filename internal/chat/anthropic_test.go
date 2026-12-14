package chat

import (
	"encoding/json"
	"goaster/internal/localenv"
	"strings"
	"testing"
)

func TestAnthropicPayloadSeparatesHistoryFromTrustedInstructions(t *testing.T) {
	message := func(role, text string) codexInputItem {
		return codexInputItem{Type: "message", Role: role, Content: []codexInputContent{{Type: "input_text", Text: text}}}
	}
	input := []codexInputItem{message("developer", summarizeConversationInstruction), message("developer", "Summary of earlier conversation:\nfixture historical content"), message("user", "fixture user content"), {Type: "message", Role: "user", Content: []codexInputContent{{Type: "input_image", ImageURL: "data:image/png;base64,AAAA"}}}, {Type: "function_call", Name: "lookup", CallID: "toolu_fixture", Arguments: `{"id":1}`}, {Type: "function_call_output", CallID: "toolu_fixture", Output: "fixture result"}}
	payload, err := anthropicPayload("claude-sonnet-5-5", "trusted fixture", input, nil)
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		System   string
		Messages json.RawMessage
	}
	if err := json.Unmarshal(payload, &request); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(request.System, summarizeConversationInstruction) || strings.Contains(request.System, "fixture historical content") || strings.Contains(request.System, "fixture user content") {
		t.Fatal("wrong instruction boundary")
	}
	for _, fragment := range []string{"fixture historical content", "fixture user content", `"media_type":"image/png"`, `"tool_use_id":"toolu_fixture"`} {
		if !strings.Contains(string(request.Messages), fragment) {
			t.Fatalf("missing %q", fragment)
		}
	}
	if _, err := anthropicPayload("model", "trusted", append(input, message("system", "forbidden")), nil); err == nil {
		t.Fatal("system-role conversation accepted")
	}
	if _, err := anthropicPayload("model", "trusted", input[:len(input)-1], nil); err == nil {
		t.Fatal("incomplete call accepted")
	}
}

func TestAnthropicStreamDoesNotReturnPartialOrTruncatedToolCalls(t *testing.T) {
	lines := []string{
		`{"type":"message_start"}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_fixture","name":"lookup","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"id\":"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"1}"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
		`{"type":"message_stop"}`,
	}
	parse := func(events []string) (codexParsedResponse, error) {
		return parseAnthropicStream([]byte("data: " + strings.Join(events, "\n\ndata: ") + "\n\n"))
	}
	good, err := parse(lines)
	if err != nil || len(good.ToolCalls) != 1 || good.ToolCalls[0].Arguments != `{"id":1}` {
		t.Fatalf("valid stream: %+v %v", good, err)
	}
	for i := 1; i < len(lines); i++ {
		if bad, err := parse(lines[:i]); err == nil || len(bad.ToolCalls) > 0 {
			t.Fatalf("stream prefix %d passed", i)
		}
	}
	lines[5] = `{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`
	if bad, err := parse(lines); err == nil || len(bad.ToolCalls) > 0 {
		t.Fatal("truncated response returned a tool call")
	}
}

func TestClaudeModelRegistryKeepsOpenAISelectionsSeparate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store, err := localenv.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewModelRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Select(42, "sol"); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(map[string]string{localenv.OpenAIModeName: localenv.ClaudeAPIKeyMode}); err != nil {
		t.Fatal(err)
	}
	state, err := registry.Current(42)
	if err != nil || state.Selection.Alias != "sonnet" {
		t.Fatalf("Claude default: %+v %v", state, err)
	}
	if _, err := registry.Select(42, "haiku"); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(map[string]string{localenv.OpenAIModeName: localenv.OpenAIAPIKeyMode}); err != nil {
		t.Fatal(err)
	}
	state, err = registry.Current(42)
	if err != nil || state.Selection.Alias != "sol" {
		t.Fatalf("OpenAI selection: %+v %v", state, err)
	}
	if err := store.Save(map[string]string{localenv.OpenAIModeName: localenv.ClaudeAPIKeyMode}); err != nil {
		t.Fatal(err)
	}
	state, err = registry.Current(42)
	if err != nil || state.Selection.Alias != "haiku" {
		t.Fatalf("Claude selection: %+v %v", state, err)
	}
}
