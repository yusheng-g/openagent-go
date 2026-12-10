package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime"
	"sort"
	"strings"
	"time"

	openagent "github.com/yusheng-g/openagent-go"
	ctxpkg "github.com/yusheng-g/openagent-go/context"
	"github.com/yusheng-g/openagent-go/eventbus"
	"github.com/yusheng-g/openagent-go/provider/resource"
	"github.com/yusheng-g/openagent-go/tokenizer"
)

// buildPrompt assembles the full prompt: static context (system prompts,
// project context) + dynamic context (skills, semantic memory, summary)
// via the agent's PromptBuilder. The default builder places the dynamic
// block after the working messages (static first / dynamic last) so the
// growing conversation stays a cacheable prefix. The builder's error is
// surfaced (not silently dropped) — an empty prompt must not silently
// reach the model.
func (rt *Runtime) buildPrompt(ctx context.Context, session openagent.Session, ac *ctxpkg.AgentContext) ([]openagent.Message, error) {
	// ── Static context (assembled once per run, never changes) ──
	// Snapshot under the lock: SetSystemPrompts (wasm runtime_set export)
	// can run concurrently from a tool callback.
	rt.mu.RLock()
	static := strings.Join(rt.cfg.SystemPrompts, "\n\n")
	rt.mu.RUnlock()
	if session.ProjectContext != "" {
		static += "\n\n## Project Context\n\n" + session.ProjectContext
	}

	// ── Dynamic context (re-assembled every turn) ──
	var dynamicParts []string
	dynamicParts = append(dynamicParts, fmt.Sprintf(`
IMPORTANT: The context below is generated fresh for this turn. If it conflicts with static instructions or earlier conversation, the latest context here is authoritative. Earlier summaries, skill lists, semantic memory, or plan state may be outdated.

OS: %s
Arch: %s
Date today: %s
`, runtime.GOOS, runtime.GOARCH, time.Now().Format("2006-01-02")))

	// Skills catalog (full, from the AgentContext — the context layer owns
	// skill selection). Skill bodies are NOT injected here: the model loads
	// them via load_skill and the body enters the conversation as a tool
	// result (industry pattern).
	if len(ac.Skills) > 0 {
		dynamicParts = append(dynamicParts, buildSkillsSection(ac.Skills))
	} else {
		dynamicParts = append(dynamicParts, "\nIMPORTANT: No available skills.")
	}

	// ACP / plan-mode context (injected by Session.DynamicContext).
	if session.DynamicContext != "" {
		dynamicParts = append(dynamicParts, session.DynamicContext)
	}

	// Recalled durable knowledge (self-evolution layer).
	if len(ac.Memories) > 0 {
		dynamicParts = append(dynamicParts, buildKnowledgeSection(ac.Memories))
	}

	// External reference resources (docs/templates/API specs).
	if len(ac.Resources) > 0 {
		dynamicParts = append(dynamicParts, buildResourcesSection(ac.Resources))
	}

	// Compressed conversation summary — Layer 2 of the memory model.
	// MaxCompressedTokens is enforced HERE (the only place the summary
	// enters the prompt); the summarizer backend uses it as a target, but
	// the prompt must never carry an oversized summary.
	if rt.compressed != nil && rt.compressed.Summary != "" {
		section := buildCompressedSection(rt.compressed)
		// MaxCompressedTokens is immutable after New, but the summary
		// section uses rt.runModel which the run snapshots under the lock.
		if rt.cfg.MaxCompressedTokens > 0 {
			if n := tokenizer.Count(openagent.TokenizerModelID(rt.Model()), section); n > rt.cfg.MaxCompressedTokens {
				section = truncateTokens(section, rt.cfg.MaxCompressedTokens) + "\n\n[summary truncated: exceeds MaxCompressedTokens]"
			}
		}
		dynamicParts = append(dynamicParts, section)
	} else {
		dynamicParts = append(dynamicParts, "## Conversation Summary\n\n(no prior conversation history)")
	}

	input := openagent.PromptInput{
		StaticContext:   static,
		DynamicContext:  strings.Join(dynamicParts, "\n\n"),
		WorkingMessages: ac.Messages,
	}

	// system.prompt audit event: the full prompt context the model sees.
	// The static block (persona + project context) is emitted once per
	// run; the dynamic block (skills catalog, recalled memories, plan
	// state, summary) is re-assembled every turn, so it is emitted only
	// when its content hash changes — a re-play then reconstructs both
	// blocks at every turn without the trace growing by the whole
	// dynamic text each turn.
	rt.logSystemPrompt(ctx, session.ID, input)

	if rt.cfg.Prompt == nil {
		return openagent.BuildPrompt(ctx, input)
	}
	msgs, err := rt.cfg.Prompt(ctx, input)
	if err != nil {
		// Surface the builder error instead of silently sending an empty
		// prompt to the model (fixes the legacy silent-drop).
		return nil, fmt.Errorf("prompt build: %w", err)
	}
	return msgs, nil
}

// logSystemPrompt records the prompt context the model receives. Static
// block: every run (it is assembled once per run and never changes
// within it). Dynamic block: only when its SHA-256 hash differs from the
// previously logged one — the dynamic block is rebuilt each turn from
// the same sections, and unchanged text (the common case between
// adjacent turns) adds no value re-logged. Run-scoped state: the hash
// lives on the runtime and is compared within the same process; a fresh
// process re-emits once, which is correct (a trace reader joins by
// run_id anyway).
func (rt *Runtime) logSystemPrompt(ctx context.Context, sessionID string, input openagent.PromptInput) {
	static := input.StaticContext
	if static == "" {
		static = "(no static context)"
	}
	payload := map[string]any{"static": static}
	if input.DynamicContext != "" {
		sum := sha256.Sum256([]byte(input.DynamicContext))
		encoded := hex.EncodeToString(sum[:])
		if rt.lastDynamicHash != encoded {
			rt.lastDynamicHash = encoded
			payload["dynamic"] = input.DynamicContext
		}
	}
	rt.logEvent(ctx, sessionID, eventbus.EventSystemPrompt, payload, nil)
}

// logToolsSnapshot records the tool definitions the model sees, as
// tools.snapshot events. The tool set rarely changes between turns, so
// the snapshot is content-hash deduped: an unchanged set between
// adjacent turns is not re-logged, and a change (plan-mode transition,
// session tools added) always logs. Payload is the function-definition
// list verbatim (name, description, parameters). Per-process state like
// logSystemPrompt's dynamic hash; run_id joins disambiguate.
func (rt *Runtime) logToolsSnapshot(ctx context.Context, sessionID string) {
	defs := toolDefinitions(rt.SnapshotTools())
	if len(rt.builtinTools) > 0 {
		defs = append(defs, rt.builtinTools...)
	}
	if len(defs) == 0 {
		return
	}
	raw, err := json.Marshal(defs)
	if err != nil {
		return // definitions always marshal; skip rather than fail the run
	}
	sum := sha256.Sum256(raw)
	encoded := hex.EncodeToString(sum[:])
	if encoded == rt.lastToolsHash {
		return
	}
	rt.lastToolsHash = encoded
	rt.logEvent(ctx, sessionID, eventbus.EventToolsSnapshot, defs, nil)
}

// buildModelRequest assembles the model request: registered tools +
// built-in tools, session model/temperature/max-tokens, reasoning effort.
func (rt *Runtime) buildModelRequest(session openagent.Session, messages []openagent.Message) openagent.ChatCompletionRequest {
	tools := toolDefinitions(rt.SnapshotTools())
	if len(rt.builtinTools) > 0 {
		tools = append(tools, rt.builtinTools...)
	}
	rt.mu.RLock()
	reasoningEffort := rt.cfg.ReasoningEffort
	model := rt.cfg.Model
	rt.mu.RUnlock()
	// Last-resort vocabulary guard: an effort saved on another model (or
	// inherited by a sub-agent) may be rejected by this model's provider
	// (glm-5.3-flash intermittently 400s "medium"). Drop it to the
	// model's default instead of letting an invalid value reach the wire.
	if rm, ok := model.(openagent.ReasoningEffortModeler); ok {
		if vocab := rm.ReasoningEfforts(); !openagent.AllowsReasoningEffort(vocab, reasoningEffort) {
			fallback := openagent.DefaultReasoningEffort(vocab)
			slog.Warn("reasoning effort not supported by model, falling back",
				"effort", reasoningEffort, "fallback", fallback)
			reasoningEffort = fallback
		}
	}
	return openagent.ChatCompletionRequest{
		Model:           session.ModelID,
		Messages:        messages,
		Tools:           tools,
		Temperature:     session.Temperature,
		MaxTokens:       session.MaxTokens,
		ReasoningEffort: reasoningEffort,
	}
}

// ── Section builders ──

// buildResourcesSection lists reference resources relevant to the goal.
func buildResourcesSection(resources []resource.Resource) string {
	var b strings.Builder
	b.WriteString("## Reference Resources\n")
	b.WriteString("External reference material relevant to this task. Load content with the file tools when needed.\n")
	for _, r := range resources {
		b.WriteString("\n- " + r.URI)
		if r.MIMEType != "" {
			b.WriteString(" (" + r.MIMEType + ")")
		}
	}
	return b.String()
}

// buildKnowledgeSection renders recalled durable knowledge into a prompt
// section with provenance (kind per item).
func buildKnowledgeSection(memories []ctxpkg.MemoryEntry) string {
	var b strings.Builder
	b.WriteString("## Recalled Knowledge\n")
	b.WriteString("Durable knowledge about you and this project, recalled from prior sessions.\n")
	for _, m := range memories {
		b.WriteString("\n- [" + string(m.Kind) + "] " + m.Content)
	}
	return b.String()
}

// truncateTokens keeps the first n tokens of s (approximate: truncates at
// the first rune boundary past the token budget).
func truncateTokens(s string, n int) string {
	if n <= 0 {
		return ""
	}
	var b strings.Builder
	runes := []rune(s)
	for _, r := range runes {
		b.WriteRune(r)
		if tokenizer.Count("gpt-4", b.String()) >= n {
			break
		}
	}
	return b.String()
}

func buildSkillsSection(skills []openagent.SkillInfo) string {
	var b strings.Builder
	b.WriteString("## Available Skills\n")
	b.WriteString("To load a skill, call the `load_skill` tool with the skill name.\n")
	for _, s := range skills {
		b.WriteString("\n### " + s.Name + "\n")
		// Frontmatter keys are emitted in sorted order: map iteration is
		// randomized, so an unsorted render rewrites the section bytes on
		// every build and invalidates the prompt-cache prefix.
		keys := make([]string, 0, len(s.Frontmatter))
		for k := range s.Frontmatter {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%s: %v\n", k, s.Frontmatter[k])
		}
	}
	return b.String()
}

func buildCompressedSection(cc *openagent.CompressedContext) string {
	var b strings.Builder
	b.WriteString("## Conversation Summary\n")
	b.WriteString(cc.Summary)
	return b.String()
}

// estimatePromptOverhead returns the estimated token count of everything
// the prompt adds BEFORE the working messages. Subtracted from the working
// token budget so the total prompt fits within the model's context window.
func (rt *Runtime) estimatePromptOverhead(ctx context.Context, session openagent.Session, modelID string) int {
	var n int

	// SystemPrompts is mutable (wasm runtime_set exports) — snapshot under
	// the same lock buildPrompt uses.
	rt.mu.RLock()
	static := strings.Join(rt.cfg.SystemPrompts, "\n\n")
	rt.mu.RUnlock()
	if session.ProjectContext != "" {
		static += "\n\n## Project Context\n\n" + session.ProjectContext
	}
	if static != "" {
		n += tokenizer.Count(modelID, static) + 4
	}

	// Skills catalog is excluded: the budget runs at setup before the
	// catalog is discovered, and the prompt-time context-window hard check
	// covers its small addition (name+description per skill).
	if session.DynamicContext != "" {
		n += tokenizer.Count(modelID, session.DynamicContext) + 4
	}

	if rt.compressed != nil && rt.compressed.Summary != "" {
		n += tokenizer.Count(modelID, buildCompressedSection(rt.compressed)) + 4
	}

	return n
}
