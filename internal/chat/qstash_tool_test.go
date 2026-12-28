package chat

import (
	"context"
	"strings"
	"testing"

	"goaster/internal/qstash"
)

func TestQStashToolOwnerScope(t *testing.T) {
	tools := make(chan Tool, 1)
	calls := 0
	if err := RegisterQStashTool(channelToolRegistrar(tools), func() (int64, error) { return 42, nil }, func(_ context.Context, owner int64, region string) ([]qstash.Schedule, error) {
		calls++
		if owner != 42 || region != "eu" {
			t.Error("incorrect owner or region")
		}
		return []qstash.Schedule{{ID: "scd_1", Cron: "* * * * *"}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	tool := <-tools
	origin := WithConversationID(WithConversationType(context.Background(), "private"), 42)
	owner := WithPersistentRequester(origin, 42)
	for _, tc := range []struct {
		ctx  context.Context
		args string
	}{
		{context.Background(), `{"region":"eu"}`}, {origin, `{"region":"eu"}`},
		{WithConversationType(owner, "group"), `{"region":"eu"}`}, {WithConversationThreadID(owner, 1), `{"region":"eu"}`},
		{WithPersistentRequester(WithConversationID(owner, 43), 43), `{"region":"eu"}`},
		{owner, `{"region":"eu","name":"qstash_manage_schedule"}`}, {owner, `{"region":"unset"}`},
	} {
		result, err := tool.Handler(tc.ctx, tc.args)
		if err != nil || !strings.Contains(result, `"error"`) {
			t.Error("unsafe request accepted")
		}
	}
	result, err := tool.Handler(owner, `{"region":"eu"}`)
	if err != nil || !strings.Contains(result, "scd_1") || calls != 1 {
		t.Errorf("valid listing failed: %v", err)
	}
}
