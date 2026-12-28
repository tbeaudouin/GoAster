package chat

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"goaster/internal/diagnostics"
	"goaster/internal/mcpclient"
)

// RegisterMCPTool shares the same guarded entry point between ordinary and
// genuine scheduled turns. Profiles control destinations, tools, and result fields.
func RegisterMCPTool(registrar ToolRegistrar, ownerID func() (int64, error), call func(context.Context, int64, string, string, json.RawMessage) (string, error)) error {
	if registrar == nil || ownerID == nil || call == nil {
		return errors.New("MCP tool requires a registrar, owner resolver and caller")
	}
	return registrar.RegisterTool(Tool{
		Name:        "mcp_call",
		Description: "Call an explicitly configured remote MCP tool using a server alias, tool alias, and JSON arguments specified by the relevant skill. Only available in the paired owner's private chat, including genuine private scheduled turns. Results contain only configured fields. Never pass credentials or private content.",
		Parameters: map[string]any{"type": "object", "properties": map[string]any{
			"server": map[string]any{"type": "string"}, "tool": map[string]any{"type": "string"}, "arguments": map[string]any{"type": "object", "additionalProperties": true},
		}, "required": []string{"server", "tool", "arguments"}, "additionalProperties": false},
		Handler: func(ctx context.Context, args string) (string, error) {
			denied := `{"error":"MCP is available only in the paired owner's private chat."}`
			chatID, _ := ConversationID(ctx)
			threadID, _ := ConversationThreadID(ctx)
			if chatID <= 0 || threadID != 0 || ConversationType(ctx) != "private" || !genuineScheduledCronContext(ctx) && persistentRequester(ctx).UserID != chatID {
				return denied, nil
			}
			var input map[string]json.RawMessage
			if len(args) > mcpclient.ArgumentLimit+512 || json.Unmarshal([]byte(args), &input) != nil || len(input) != 3 {
				return `{"error":"Provide the configured server alias, tool alias, and JSON arguments."}`, nil
			}
			var server, tool string
			data := input["arguments"]
			if json.Unmarshal(input["server"], &server) != nil || json.Unmarshal(input["tool"], &tool) != nil || len(data) == 0 || len(server) > 63 || len(tool) > 63 {
				return `{"error":"Provide the configured server alias, tool alias, and JSON arguments."}`, nil
			}
			owner, err := ownerID()
			if err != nil {
				return reportMCPFailure(ctx, err)
			}
			if owner != chatID {
				return denied, nil
			}
			ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
			defer cancel()
			result, err := call(ctx, owner, server, tool, data)
			switch err {
			case nil:
				return result, nil
			case mcpclient.ErrNotConfigured:
				return `{"error":"MCP server or tool alias is not configured."}`, nil
			case mcpclient.ErrSignIn:
				return mcpSignInRequired, nil
			}
			if errors.Is(err, mcpclient.ErrInvalidArguments) {
				return `{"error":"MCP arguments do not match the configured input schema."}`, nil
			}
			return reportMCPFailure(ctx, err)
		},
	})
}

const mcpSignInRequired = `{"error":"MCP sign-in is required. Follow the selected skill's private terminal login instructions. Do not send credentials, codes, or sign-in links in chat."}`

func reportMCPFailure(ctx context.Context, err error) (string, error) {
	mcpclient.LogFailure("mcp.call", err, diagnostics.Field{Key: "request_reference", Value: requestReference(ctx)})
	if errors.Is(err, mcpclient.ErrSignIn) {
		return mcpSignInRequired, nil
	}
	return `{"error":"MCP tool call failed."}`, nil
}
