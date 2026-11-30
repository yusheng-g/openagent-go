package openagent

import "context"

// PromptInput carries the data needed to build the final message list for a
// model call. The Runner gathers all sources before each turn and populates:
//
//	StaticContext  — never changes during a run (system prompts, project context)
//	DynamicContext — may change every turn (skills, ACP state, semantic memory, compressed)
//	WorkingMessages — conversation messages in chronological order
//
// BuildPrompt places DynamicContext AFTER the working messages (dynamic
// last): everything before the working set is stable across turns, which
// is what inference-side prompt caches key on.
type PromptInput struct {
	StaticContext   string
	DynamicContext  string
	WorkingMessages []Message
}

// PromptBuilder assembles the message list for a model call from PromptInput.
type PromptBuilder func(ctx context.Context, input PromptInput) ([]Message, error)

// BuildPrompt is the default PromptBuilder.
//
// Message order is static first / dynamic last — the layout inference-side
// prompt caches require: the static system prompt plus the append-only
// working messages form a stable, growing prefix a provider can reuse
// across turns, and the per-turn dynamic context rides in a trailing
// system message so its changes never invalidate the history above it.
func BuildPrompt(_ context.Context, input PromptInput) ([]Message, error) {
	var msgs []Message
	if input.StaticContext != "" {
		msgs = append(msgs, Message{Role: RoleSystem, Content: input.StaticContext})
	}
	msgs = append(msgs, input.WorkingMessages...)
	if input.DynamicContext != "" {
		msgs = append(msgs, Message{Role: RoleSystem, Content: input.DynamicContext})
	}
	return msgs, nil
}
