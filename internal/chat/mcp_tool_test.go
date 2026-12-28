package chat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPToolOwnerScope(t *testing.T) {
	tools := make(chan Tool, 1)
	calls := 0
	if err := RegisterMCPTool(channelToolRegistrar(tools), func() (int64, error) { return 42, nil }, func(_ context.Context, owner int64, server, tool string, args json.RawMessage) (string, error) {
		calls++
		if owner != 42 || server != "example" || tool != "read" || string(args) != `{"key":"one"}` {
			t.Error("incorrect dispatch")
		}
		return `{"result":1}`, nil
	}); err != nil {
		t.Fatal(err)
	}
	tool := <-tools
	origin := WithConversationID(WithConversationType(context.Background(), "private"), 42)
	owner := WithPersistentRequester(origin, 42)
	args := `{"server":"example","tool":"read","arguments":{"key":"one"}}`
	for _, ctx := range []context.Context{context.Background(), origin, WithConversationType(owner, "group"), WithConversationThreadID(owner, 1), WithPersistentRequester(WithConversationID(owner, 43), 43)} {
		result, err := tool.Handler(ctx, args)
		if err != nil || !strings.Contains(result, `"error"`) {
			t.Error("unauthorized request accepted")
		}
	}
	for _, bad := range []string{`{"server":"example","tool":"read","url":"https://invalid.example"}`, `{"server":"example","tool":"read","arguments":{},"token":"dummy"}`} {
		result, err := tool.Handler(owner, bad)
		if err != nil || !strings.Contains(result, `"error"`) {
			t.Error("invalid arguments accepted")
		}
	}
	if got, err := tool.Handler(owner, args); err != nil || got != `{"result":1}` || calls != 1 {
		t.Errorf("valid call failed: %v", err)
	}
}
