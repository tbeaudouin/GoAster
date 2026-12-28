package chat

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"goaster/internal/diagnostics"
	"goaster/internal/qstash"
)

const qstashListToolName = "qstash_list_schedules"

// RegisterQStashTool shares schedule listing with genuine scheduled turns,
// but access remains restricted to the currently paired private owner.
func RegisterQStashTool(registrar ToolRegistrar, ownerID func() (int64, error), list func(context.Context, int64, string) ([]qstash.Schedule, error)) error {
	if registrar == nil || ownerID == nil || list == nil {
		return errors.New("QStash tool requires an owner resolver and schedule lister")
	}
	return registrar.RegisterTool(Tool{
		Name:        qstashListToolName,
		Description: "List read-only Upstash QStash schedule metadata in a specific region (eu or us). Only available to the paired owner in their private chat, including genuine private scheduled turns. Does not expose schedule destinations, payloads, headers or credentials. Never changes schedules.",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{"region": map[string]any{"type": "string", "enum": []string{"eu", "us"}}}, "required": []string{"region"}, "additionalProperties": false},
		Handler: func(ctx context.Context, args string) (string, error) {
			chatID, _ := ConversationID(ctx)
			threadID, _ := ConversationThreadID(ctx)
			if chatID <= 0 || threadID != 0 || ConversationType(ctx) != "private" ||
				(!genuineScheduledCronContext(ctx) && persistentRequester(ctx).UserID != chatID) {
				return `{"error":"QStash is available only in the paired owner's private chat."}`, nil
			}
			// The map also rejects extra argument names. Neither the identity nor
			// the MCP tool, endpoint, or credential can be supplied by the model.
			var input map[string]string
			if len(args) > 128 || json.Unmarshal([]byte(args), &input) != nil || len(input) != 1 || (input["region"] != "eu" && input["region"] != "us") {
				return `{"error":"Choose QStash region eu or us."}`, nil
			}
			owner, err := ownerID()
			if err != nil {
				return reportQStashFailure(ctx, err)
			}
			if owner != chatID {
				return `{"error":"QStash is available only in the paired owner's private chat."}`, nil
			}
			ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
			defer cancel()
			schedules, err := list(ctx, owner, input["region"])
			if err == qstash.ErrSignIn {
				return qstashSignInRequired, nil
			}
			if err != nil {
				return reportQStashFailure(ctx, err)
			}
			count := len(schedules)
			if count > 100 {
				schedules = schedules[:100]
			}
			result, err := json.Marshal(struct {
				Region    string            `json:"region"`
				Count     int               `json:"count"`
				Schedules []qstash.Schedule `json:"schedules"`
			}{input["region"], count, schedules})
			if err != nil {
				return reportQStashFailure(ctx, err)
			}
			return string(result), nil
		},
	})
}

const qstashSignInRequired = `{"error":"Upstash sign-in is required. The server operator must run goaster-agent qstash-login from the private SSH session and select read-only access in the browser. Do not send credentials or authorization codes in chat."}`

func reportQStashFailure(ctx context.Context, err error) (string, error) {
	qstash.LogFailure("qstash.list_schedules", err, diagnostics.Field{Key: "request_reference", Value: requestReference(ctx)})
	if errors.Is(err, qstash.ErrSignIn) {
		return qstashSignInRequired, nil
	}
	return `{"error":"QStash schedules could not be listed."}`, nil
}
