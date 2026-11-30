package openagent

import (
	"context"
	"testing"
)

// TestBuildPromptStaticFirstDynamicLast pins the message order that
// inference-side prompt caches require: static system prompt, then the
// append-only working messages, then the per-turn dynamic context LAST —
// so changes to the dynamic block never invalidate the history above it.
func TestBuildPromptStaticFirstDynamicLast(t *testing.T) {
	msgs, err := BuildPrompt(context.Background(), PromptInput{
		StaticContext:   "static",
		DynamicContext:  "dynamic",
		WorkingMessages: []Message{UserMessage("hello"), {Role: RoleAssistant, Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("BuildPrompt: %v", err)
	}
	want := []struct {
		role    Role
		content string
	}{
		{RoleSystem, "static"},
		{RoleUser, "hello"},
		{RoleAssistant, "hi"},
		{RoleSystem, "dynamic"},
	}
	if len(msgs) != len(want) {
		t.Fatalf("message count = %d, want %d: %+v", len(msgs), len(want), msgs)
	}
	for i, w := range want {
		if msgs[i].Role != w.role || msgs[i].Content != w.content {
			t.Errorf("msgs[%d] = (%s, %q), want (%s, %q)", i, msgs[i].Role, msgs[i].Content, w.role, w.content)
		}
	}
}
