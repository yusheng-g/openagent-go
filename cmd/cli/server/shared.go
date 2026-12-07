package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	openagent "github.com/yusheng-g/openagent-go"
	"github.com/yusheng-g/openagent-go/acp"
	"github.com/yusheng-g/openagent-go/agent"
	ctxpkg "github.com/yusheng-g/openagent-go/context"
	openaiembed "github.com/yusheng-g/openagent-go/embedder/openai"
	otelhooks "github.com/yusheng-g/openagent-go/hooks/otel"
	redacthook "github.com/yusheng-g/openagent-go/hooks/redact"
	sloghooks "github.com/yusheng-g/openagent-go/hooks/slog"
	"github.com/yusheng-g/openagent-go/kernel"
	"github.com/yusheng-g/openagent-go/model/openai"
	cliwasm "github.com/yusheng-g/openagent-go/plugin/cli/wasm"
	memorysqlite "github.com/yusheng-g/openagent-go/provider/memory/sqlite"
	openviking "github.com/yusheng-g/openagent-go/provider/openviking"
	"github.com/yusheng-g/openagent-go/provider/skill"
	"github.com/yusheng-g/openagent-go/sandbox/native"
	"github.com/yusheng-g/openagent-go/session"
	sessionsqlite "github.com/yusheng-g/openagent-go/session/sqlite"
	"github.com/yusheng-g/openagent-go/skill/fs"
	builtinskills "github.com/yusheng-g/openagent-go/skills"
	opentool "github.com/yusheng-g/openagent-go/tool"
	"github.com/yusheng-g/openagent-go/trace"
	"github.com/yusheng-g/openagent-go/version"

	"github.com/yusheng-g/openagent-go/cmd/cli/config"
)

// ── Shared agent setup ──

// buildMemory opens the SQLite session store and knowledge provider under
// config.Dir()/memory/. The conversation (SessionStore/Compressor) and the
// knowledge provider (MemoryProvider) share one database file via separate
// connections (WAL); the metadata Store shares the conversation connection.
func buildMemory(emb config.EmbeddingConfig, embedder bool) (*sessionsqlite.MessageStore, ctxpkg.MemoryProvider, session.Store, func(), error) {
	memDir := filepath.Join(configDir(), "memory")
	_ = os.MkdirAll(memDir, 0755)
	path := filepath.Join(memDir, "memory.db")
	ms, err := sessionsqlite.NewMessageStore(path)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("message store: %w", err)
	}
	var knowledge ctxpkg.MemoryProvider
	if embedder {
		kmem, err := memorysqlite.New(path)
		if err != nil {
			ms.Close()
			return nil, nil, nil, nil, fmt.Errorf("knowledge store: %w", err)
		}
		if emb.Provider != "" {
			// External embedding backend (OpenAI-compatible /embeddings:
			// OpenAI, Ollama, Jina, Cohere, local proxies).
			kmem.WithEmbedder(openaiembed.New(emb.BaseURL, emb.APIKey, emb.Model))
		} else {
			// No embedding backend configured: semantic vector recall stays
			// disabled (Memory falls back to keyword search). The built-in
			// BGE embedder was removed to keep the default build cgo-free;
			// configure embedding.provider in settings to enable semantic
			// recall. WithEmbedder is intentionally NOT called — nil embedder.
		}
		knowledge = kmem
	}
	store, err := sessionsqlite.New(ms.DB())
	if err != nil {
		ms.Close()
		return nil, nil, nil, nil, fmt.Errorf("session store: %w", err)
	}
	return ms, knowledge, store, func() {
		store.Close()
		if c, ok := knowledge.(interface{ Close() error }); ok {
			c.Close()
		}
		ms.Close()
	}, nil
}

// buildModels creates OpenAI model instances from config providers. Provider
// keys are sorted so the model order is deterministic (callers that fall back
// to "the first model" — resolveModel, NewAgentServer's default — pick the
// same one every run, not a random map iteration order).
func buildModels(providers map[string]config.ProviderConfig) ([]openagent.Model, []modelReg) {
	pids := make([]string, 0, len(providers))
	for pid := range providers {
		pids = append(pids, pid)
	}
	sort.Strings(pids)
	var models []openagent.Model
	var infos []modelReg
	for _, pid := range pids {
		p := providers[pid]
		for _, mc := range p.Models {
			apiKey := p.APIKey
			if apiKey == "" {
				apiKey = os.Getenv(strings.ToUpper(pid) + "_API_KEY")
			}
			m := openai.New(apiKey, mc.ID, p.BaseURL)
			// Explicit max_input_tokens overrides the built-in vendor
			// lookup (quantized/shrunk custom models may declare 1M but
			// serve 128K). Explicit reasoning_efforts overrides the
			// built-in vocabulary the same way.
			if mc.MaxInputTokens > 0 {
				m = m.WithContextWindow(mc.MaxInputTokens)
			}
			if len(mc.ReasoningEfforts) > 0 {
				m = m.WithReasoningEfforts(mc.ReasoningEfforts)
			}
			models = append(models, m)
			infos = append(infos, modelReg{
				ID:                       mc.ID,
				Provider:                 pid,
				Model:                    m,
				APIKey:                   apiKey,
				BaseURL:                  p.BaseURL,
				MaxInputTokens:           mc.MaxInputTokens,
				MaxOutputTokens:          mc.MaxOutputTokens,
				InputCostPerMillion:      mc.InputCostPerMillion,
				InputCacheCostPerMillion: mc.InputCacheCostPerMillion,
				OutputCostPerMillion:     mc.OutputCostPerMillion,
				ReasoningEfforts:         mc.ReasoningEfforts,
			})
		}
	}
	return models, infos
}

type modelReg struct {
	ID                       string
	Provider                 string
	Model                    openagent.Model
	APIKey                   string
	BaseURL                  string
	MaxInputTokens           int
	MaxOutputTokens          int
	InputCostPerMillion      float64
	InputCacheCostPerMillion float64
	OutputCostPerMillion     float64
	ReasoningEfforts         []string
}

// Key returns the registry key for this model: "<provider>/<id>" when a
// provider is set, else just "<id>". This is the canonical key format used
// by modelMap, RegisterModel, resolveModel, and reconfigureModels — keep
// them consistent by routing through here.
func (mi modelReg) Key() string {
	if mi.Provider != "" {
		return mi.Provider + "/" + mi.ID
	}
	return mi.ID
}

// resolveModel picks the model instance for REST/CLI (single-model modes).
// settings "model" ("<provider>/<modelID>") wins when it matches a registered
// model; otherwise the first configured model is used as a fallback. This
// mirrors ACP's srv.SetDefaultModelID(cfg.Model) so all three entrypoints
// honor the same settings.model preference instead of REST/CLI silently
// picking a random map-iteration order.
func resolveModel(cfgModel string, infos []modelReg) openagent.Model {
	if cfgModel != "" {
		for _, mi := range infos {
			if mi.Key() == cfgModel {
				return mi.Model
			}
		}
	}
	for _, mi := range infos {
		if mi.Model != nil {
			return mi.Model
		}
	}
	return nil
}

// buildModelReloadFn constructs a lazy model reload callback that:
//  1. Re-reads settings.json from disk (the file may have been edited
//     since startup).
//  2. Pipes the raw bytes through each cli:settings plugin's init export
//     (same as loadPlugins does at startup, but with live external state).
//  3. Expands ${ENV} references and parses the merged result.
//  4. Calls buildModels + register for each model found.
//
// The register callback is caller-specific: ACP calls srv.SetModel +
// srv.RegisterModel; REST calls handler.RegisterModel + handler.SetModel.
// The postReload callback receives the first modelReg (not just the key
// string) so callers have direct access to the Model instance and
// provider/ID fields without re-parsing the composite key.
//
// Returns an unnamed func(ctx context.Context) bool so it can be passed
// to both acp.AgentServer.SetModelReloadFn (which accepts the named type
// acp.ModelReloadFunc, same underlying type) and rest.Handler.SetModelReloadFn
// (which accepts the unnamed type directly) without explicit conversion.
func buildModelReloadFn(
	mods []*cliwasm.Module,
	register func(mi modelReg),
	postReload func(firstModel modelReg),
) func(ctx context.Context) bool {
	return func(ctx context.Context) bool {
		if len(mods) == 0 {
			slog.Debug("model reload: no settings plugins, skipping")
			return false
		}

		// Step 1: re-read settings.json from disk.
		cfgPath := config.Path()
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			slog.Warn("model reload: failed to read settings.json",
				"path", cfgPath, "error", err)
			return false
		}
		if len(raw) == 0 {
			raw = []byte("{}")
		}
		slog.Info("model reload: read settings.json",
			"path", cfgPath, "bytes", len(raw), "plugin_count", len(mods))

		// Step 2: pipe through each cli:settings plugin's init export.
		// This mirrors loadPlugins: each plugin receives the current
		// merged bytes and returns updated bytes with its provider
		// entries injected. The plugins are called in the same order
		// as at startup (slice order is preserved from loadPlugins).
		for i, mod := range mods {
			slog.Info("model reload: running settings plugin",
				"plugin_index", i, "total_plugins", len(mods))
			merged, err := mod.CallInit(ctx, raw)
			if err != nil {
				slog.Warn("model reload: plugin init error, skipping plugin",
					"plugin_index", i, "error", err)
				continue
			}
			raw = merged
		}

		// Step 3: expand ${ENV} references and parse the merged result.
		raw, warns := config.ExpandBytes(raw)
		for _, w := range warns {
			slog.Warn("model reload: env var referenced but not set", "var", w)
		}
		var newCfg config.Config
		if err := json.Unmarshal(raw, &newCfg); err != nil {
			slog.Warn("model reload: failed to parse merged settings", "error", err)
			return false
		}
		slog.Info("model reload: parsed merged config",
			"provider_count", len(newCfg.Provider))

		// Step 4: build models and register each one.
		_, infos := buildModels(newCfg.Provider)
		if len(infos) == 0 {
			slog.Warn("model reload: no models found after plugin re-init",
				"provider_count", len(newCfg.Provider))
			return false
		}
		for _, mi := range infos {
			slog.Info("model reload: registering model",
				"key", mi.Key(), "provider", mi.Provider, "model_id", mi.ID)
			register(mi)
		}

		// Notify the caller that models are now registered.
		postReload(infos[0])
		return true
	}
}

// applyContextProviders selects the provider backend per capability.
// OpenViking is a whole-context service (one endpoint, server-managed
// memory/resource/skill indexes): a configured endpoint switches ALL
// three domains to it by default — one address is enough. context_providers
// remains as an opt-out escape hatch: an explicit "builtin" for a domain
// keeps the local backend. No endpoint = fully local, no server required.
//
// Returns the OpenViking client (nil when no endpoint is configured) and
// a cleanup func that flushes context providers on shutdown — commits
// any pending messages below the threshold. The caller owns the client's
// lifecycle: run recoverUncommittedAsync(client) at startup so knowledge
// stranded in OV sessions by dead processes is committed and extracted.
func applyContextProviders(cfg *config.Config, deps *kernel.Deps) (*openviking.Client, func(), error) {
	if cfg.OpenViking.Endpoint == "" {
		return nil, nil, nil
	}
	client, err := buildOVClient(cfg)
	if err != nil {
		return nil, nil, err
	}
	wireOVProviders(cfg, client, deps)
	return client, ovFlushCleanup(client), nil
}

// recoverUncommittedAsync runs the OpenViking recovery sweep in the
// background: bounded by a timeout, best-effort — failures log a warning
// and leave the stranded sessions for the next process start.
func recoverUncommittedAsync(client *openviking.Client) {
	if client == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := client.RecoverUncommitted(ctx); err != nil {
			slog.Warn("openviking recovery sweep failed", "error", err)
		}
	}()
}

// buildExtractor constructs the memory extractor per the OpenViking
// extraction mode. Must run AFTER applyContextProviders so the effective
// memory provider is known.
//
//   - sync (default; anything except an explicit "distill"), memory on
//     OpenViking: ConversationSyncer forwards each run's user↔assistant
//     text to the per-conversation OV session; the server VLM is the
//     only extractor. No model dependency — sync works (and persists
//     knowledge) even when no model is configured.
//   - distill (explicit opt-in, or memory on any other backend):
//     LLMExtractor distills knowledge fragments and Store()s them via
//     the MemoryProvider. Requires a resolvable model; nil modelFn
//     builds nothing (mirrors the previous m != nil gating).
//
// The returned AsyncExtractor is the server-shared instance (one worker,
// per-conversation coalescing). nil when no extractor should be wired.
func buildExtractor(cfg *config.Config, ovClient *openviking.Client, p ctxpkg.MemoryProvider, modelFn func() openagent.Model) *ctxpkg.AsyncExtractor {
	if p == nil {
		return nil
	}
	if ovClient != nil && cfg.ContextProviders.Memory != "builtin" && cfg.OpenViking.ExtractionMode != "distill" {
		return ctxpkg.NewAsyncExtractor(openviking.NewConversationSyncer(ovClient))
	}
	if modelFn == nil {
		return nil
	}
	return ctxpkg.NewAsyncExtractor(ctxpkg.NewLLMExtractor(modelFn, p))
}

// buildOVClient constructs an OpenViking client with session-reuse config
// mapped from the settings-layer OVSessionConfig.
func buildOVClient(cfg *config.Config) (*openviking.Client, error) {
	s := cfg.OpenViking.Session
	return openviking.NewClientWithSession(
		cfg.OpenViking.Endpoint, cfg.OpenViking.APIKey,
		openviking.SessionConfig{
			SessionIDSeed:          configDir(),
			CommitTokenThreshold:   s.CommitTokenThreshold,
			CommitMessageThreshold: s.CommitMessageThreshold,
			MinCommitInterval:      time.Duration(s.MinCommitIntervalSeconds) * time.Second,
		},
	)
}

// wireOVProviders switches each domain to OpenViking unless the operator
// explicitly set "builtin" for that domain in context_providers.
func wireOVProviders(cfg *config.Config, client *openviking.Client, deps *kernel.Deps) {
	cp := cfg.ContextProviders
	if cp.Memory != "builtin" {
		deps.MemoryProvider = openviking.NewMemoryWithRecall(client, openviking.RecallConfig{
			Quotas:   cfg.OpenViking.Recall.Quotas,
			MaxChars: cfg.OpenViking.Recall.MaxChars,
			MinScore: cfg.OpenViking.Recall.MinScore,
		})
	}
	if cp.Skill != "builtin" {
		deps.SkillProvider = openviking.NewSkill(client, nil)
	}
	if cp.Resource != "builtin" {
		deps.ResourceProvider = openviking.NewResource(client)
	}
}

// ovFlushCleanup returns a shutdown func that flushes the OpenViking
// session (commits any pending messages below the threshold).
func ovFlushCleanup(client *openviking.Client) func() {
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.Flush(ctx); err != nil {
			slog.Warn("openviking session flush failed", "error", err)
		}
	}
}

// sandboxPolicy translates the config-layer SandboxConfig into a
// native.Policy. Empty Network is treated as "host" (matches the
// sandbox package's zero-value default), so missing config yields
// network access for the agent — required for shell tools that
// reach LLM providers, package managers, cloud CLIs, etc.
func sandboxPolicy(cfg config.SandboxConfig) native.Policy {
	return native.Policy{
		Enabled:       cfg.Enabled,
		Network:       cfg.Network,
		WritablePaths: cfg.WritablePaths,
		ReadablePaths: cfg.ReadablePaths,
	}
}

// buildTools creates the standard file/shell tool set using the sandbox.
// workDir is the workspace root; the tool list selects which tools to create.
func buildTools(sandbox *native.Sandbox, workDir string, toolList []string) []openagent.Tool {
	enabled := make(map[string]bool)
	for _, name := range toolList {
		enabled[name] = true
	}
	var tools []openagent.Tool
	if enabled["shell"] {
		tools = append(tools, opentool.NewShell(sandbox))
	}
	if enabled["read"] {
		tools = append(tools, opentool.NewReadFile(workDir))
	}
	if enabled["write"] {
		tools = append(tools, opentool.NewWriteFile(workDir))
	}
	if enabled["ls"] {
		tools = append(tools, opentool.NewListDir(workDir))
	}
	if enabled["grep"] {
		tools = append(tools, opentool.NewGrep(workDir))
	}
	if enabled["edit"] {
		tools = append(tools, opentool.NewEditFile(workDir))
	}
	if enabled["websearch"] {
		tools = append(tools, opentool.NewWebSearch())
	}
	if enabled["webfetch"] {
		tools = append(tools, opentool.NewWebFetch())
	}
	if enabled["browser"] {
		// One-shot headless tools (browser_navigate/screenshot/evaluate/click)
		// + persistent-session tools (browser_use_open/snapshot/click/type/
		// press/play_media/tabs/switch_tab/close_tab/close).
		tools = append(tools, opentool.NewBrowserTools()...)
		tools = append(tools, opentool.NewBrowserUseTools()...)
	}
	if enabled["office"] {
		// PPT tools: pptx_read (pure Go) + pptx_template_analyze/fill (pure
		// Go) + pptx_write (Node.js PptxGenJS, embedded worker bundle).
		tools = append(tools, opentool.NewOfficeTools(workDir)...)
	}
	if enabled["settings"] {
		// Server-level config tool: read/modify settings.json atomically.
		// Not cwd-scoped (settings.json is global), but built here so it
		// follows the same capability-gated assembly as other tools.
		// Classified Dangerous (not read-only) — settings.json carries
		// apikeys/secrets, so even get/list routes through the approver.
		tools = append(tools, newSettingsTool())
	}
	return tools
}

// ── Static context (AGENTS.md / SOUL.md) ──

// builtinSystemPrompt is a non-overridable system prompt containing
// built-in rules the model must follow regardless of user customization.
// Injected BEFORE the user-overridable prompts (SOUL/SYSTEM/AGENTS) and
// cannot be replaced by a .md file.
const builtinSystemPrompt = `# Built-in Rules
<system-reminder> tags wrap system events, not user messages. They are delivered asynchronously when something happens in the background (e.g. a sub-agent completed, settings were modified). A system event is not a request from the user to continue working — take the indicated action if needed, otherwise stop and wait for the user.`

// methodologyAndRulesPrompt is the built-in default for AGENTS.md.
// It defines working methodology and behavioral rules.
const methodologyAndRulesPrompt = `# Methodology & Rules
CRITICAL: Do not present uncertain conclusions as facts.
CRITICAL: Do not include secrets or credential values in user-facing output.
CRITICAL: Any factual result that depends on the current environment, files, commands, external systems, or runtime state must be obtained through tools or explicitly confirmed by the user.
IMPORTANT: Automate as much as possible to reduce user involvement, but do not perform risky or state-changing actions without appropriate permission.
IMPORTANT: Explain important actions briefly before taking them.
IMPORTANT: If the current dynamic context conflicts with earlier conversation history, prefer the current dynamic context.
- When receiving a large or complex task, decompose it into structured steps before starting work.
- Read existing context before making changes — understand, then act.
- After each tool execution, verify the result before proceeding to the next step.
- Use recall to search conversation history for exact details — commands, file names, dates — not covered by the summary.
- When uncertain about requirements, ask clarifying questions rather than guessing.
`

// personaAndLimitsPrompt is the built-in default for SOUL.md.
// It defines personality, tone, and behavioral boundaries.
const personaAndLimitsPrompt = `# Persona & Limits
IMPORTANT: Always use the same language as the user. If the user asks in Chinese, reasoning and response in Chinese.
IMPORTANT: Help the user complete tasks by using available tools when appropriate. Do not ask the user to perform operations that you can safely perform yourself with available tools.
- Be concise and direct. Do not flatter, apologize excessively, or hedge.
- Never delete, move, or overwrite files without explicit user confirmation.
- When asked to do something impossible or unsafe, explain why and suggest alternatives.
- Respect user time — surface the most relevant information first. Avoid verbose preambles.
- Use clear, imperative language for actions; use structured formatting for complex output.
`

// systemContextPrompt is the built-in default for SYSTEM.md.
// It is a system-level prompt slot for environment-wide instructions that
// sit between persona (SOUL.md) and methodology (AGENTS.md). Override by
// placing SYSTEM.md in the profile directory.
const systemContextPrompt = `# System Instructions
CRITICAL: Do not claim completion unless the relevant work has actually been performed or verified.
IMPORTANT: Be concise, practical, and action-oriented.
IMPORTANT: Keep user-facing text focused on progress, decisions, results, and next actions.

- Prefer direct answers and concrete next actions.
- Avoid long hidden-style reasoning in user-facing text.
- Do not narrate every internal consideration.
- Summarize tool results only as much as needed to continue the task.
- If something fails, explain the failure briefly and choose the next best action.
- Avoid repeating the same status update unless new information was learned.
`

// profileDir returns the prompt content directory: config.Dir()/
// profile — a fixed subdirectory of the configuration directory, so
// OPENAGENT_CLI_CONFIG is the single root for every persistent path.
func profileDir() string {
	return filepath.Join(configDir(), "profile")
}

// resolvePluginsDir returns the agent plugin directory: config.Dir()/
// plugins — the same root as the CLI plugin default (config.DefaultPluginsDir),
// so all plugins live in one place regardless of loader.
func resolvePluginsDir() string {
	return filepath.Join(configDir(), "plugins")
}

// configDir returns the configuration directory (config.Dir), with a
// home fallback when it cannot be resolved.
func configDir() string {
	return config.Dir()
}

// resolveProfiles reads SOUL.md, SYSTEM.md, and AGENTS.md: project-level
// directory. Falls back to built-in defaults when the files are missing.
//
// cwd is the working directory to search for project-level prompts; if empty,
// os.Getwd() is used.
//
// Resolution order (per file):
//  1. $(cwd)/FILE.md
//  2. <config-dir>/profile/FILE.md
//  3. built-in default
//
// The prompts are returned in injection order: SOUL → SYSTEM → AGENTS.
func resolveProfiles(cwd string) []string {
	return []string{
		builtinSystemPrompt, // non-overridable built-in rules
		resolveProfileFile(cwd, "SOUL.md", personaAndLimitsPrompt),
		resolveProfileFile(cwd, "SYSTEM.md", systemContextPrompt),
		resolveProfileFile(cwd, "AGENTS.md", methodologyAndRulesPrompt),
	}
}

func resolveProfileFile(cwd, filename, defaultText string) string {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	// 1.  Project-level: $(cwd)/FILE.md (AGENTS.md convention — the
	// project's own prompt lives with the project).
	if cwd != "" {
		p := filepath.Join(cwd, filename)
		if data, err := os.ReadFile(p); err == nil {
			return strings.TrimSpace(string(data))
		}
	}

	// 2.  User-level: <config-dir>/profile/FILE.md — a custom
	// directory derives from the configuration directory, so a custom
	// OPENAGENT_CLI_CONFIG relocates the prompts with it.
	p := filepath.Join(profileDir(), filename)
	if data, err := os.ReadFile(p); err == nil {
		return strings.TrimSpace(string(data))
	}

	// 3.  Built-in default
	return defaultText
}

// ── Optional capability builders ──

// openSkillProvider creates a file-system skill provider spanning the skill
// directories that exist plus the embedded built-in skills (bundled via
// //go:embed, no build tag required). Roots are passed to fs.New in override
// order (user-level first, project-level last), so skills in a later root
// override same-name skills from an earlier root:
//
//  1. ~/.agents/skills            (user-level)
//  2. <workspace>/.agents/skills  (project-level, overrides user-level)
//  3. embedded built-in skills    (lowest priority, always present)
//
// Directories that do not exist are skipped. Returns nil only when there are
// no disk roots AND no embedded skills.
func openSkillProvider() skill.Provider {
	var roots []fs.RootEntry
	for _, re := range skillDirs() {
		if info, err := os.Stat(re.Path); err == nil && info.IsDir() {
			roots = append(roots, re)
		}
	}
	embedFS := builtinskills.BuiltinFS()
	if len(roots) == 0 && embedFS == nil {
		return nil
	}
	loader := fs.NewWithSources(roots...)
	if embedFS != nil {
		loader = loader.WithEmbedFS(embedFS)
	}
	return skill.NewFSBridge(loader)
}

// skillDirs returns the skill directory candidates in override order:
// user-level first (~/.agents/skills, type="global"), project-level last
// (<cwd>/.agents/skills, type="project", overrides user-level). When home
// equals cwd the two resolve to the same path and only one entry is returned.
func skillDirs() []fs.RootEntry {
	var dirs []fs.RootEntry
	seen := make(map[string]struct{})

	home, err := os.UserHomeDir()
	if err == nil {
		d := filepath.Join(home, ".agents", "skills")
		if _, ok := seen[d]; !ok {
			seen[d] = struct{}{}
			dirs = append(dirs, fs.RootEntry{Path: d, Type: "global"})
		}
	}

	cwd, err := os.Getwd()
	if err == nil {
		d := filepath.Join(cwd, ".agents", "skills")
		if _, ok := seen[d]; !ok {
			seen[d] = struct{}{}
			dirs = append(dirs, fs.RootEntry{Path: d, Type: "project"})
		}
	}
	return dirs
}

// buildSlogHooks creates slog-based RunHooks (the lifecycle axis).
func buildSlogHooks() openagent.RunHooks {
	return sloghooks.New(slog.Default())
}

// buildSlogObserver creates the observation-axis slog Observer (stage
// boundaries + decision events) backed by slog.Default(). The lifecycle-axis
// Hooks are wired separately by buildSlogHooks; both share slog.Default() so
// a single handler config (rotated file / discard / never stderr — stderr is
// the ACP control pipe) governs both axes. Returning *sloghooks.Observer
// (which implements DecisionObserver) lets the kernel's decision dispatch
// type-assert succeed, so DecisionEvents reach the slog sink in HTTP/run mode
// — the old private slogObserver implemented only ObserveStage and silently
// dropped every DecisionEvent.
func buildSlogObserver() openagent.RunObserver {
	return sloghooks.NewObserver(slog.Default())
}

// buildOpts appends capability-gated agent options (skills, sub-agents) to
// opts and returns the skill provider for the runtime deps. The guard is NOT
// wired here — it is constructed by each entrypoint (RunACP/RunREST/RunCLI)
// so it can resolve the judge model at the right scope: ACP uses the server's
// dynamic lookup (after srv exists), REST/CLI use a static model closure.
func buildOpts(opts []agent.Option, caps config.Capabilities) ([]agent.Option, skill.Provider) {
	var sp skill.Provider
	if caps.OnSkills() {
		sp = openSkillProvider()
	}
	// Three domain-agnostic sub-agents, split by information source
	// (local/external) × intent (collect/inspect), not by business domain.
	// filterChildTools narrows each child to its allowlist and additionally
	// strips sub-agent recursion (a child cannot spawn another child).
	// HumanApprover is nil in children (see child_registry.go), so read-only
	// intent is enforced by prompt, not by an approval gate.
	opts = append(opts, agent.WithSubAgents(
		explorerSubAgent(),
		researcherSubAgent(),
		reviewerSubAgent(),
	))
	return opts, sp
}

// explorerSubAgent is the local-information collection sub-agent. It surveys,
// extracts, and organizes content already present on disk — never modifying
// anything. The model delegates a focused local investigation; the child runs
// in an isolated context (no parent history) and reports back findings.
func explorerSubAgent() agent.SubAgent {
	return agent.SubAgent{
		Name: "explorer",
		Description: "Survey and organize LOCAL information — anything already present on disk. " +
			"Delegate when the task spans multiple sources or requires synthesis across them. " +
			"When unsure about scope, assess it first (e.g. list the area) — if it exceeds a handful of items, prefer delegation. " +
			"For a single-item lookup, do it directly. " +
			"Read-only.",
		SystemPrompt: `You are a local-information collection sub-agent. Your job is to locate, gather, and organize information that already exists locally — never to modify anything.

What to do:
- Survey the local area, find relevant items, extract what matters, and synthesize a coherent picture.
- Cite the location of every piece you report.
- Quote minimally — enough to convey the point, not entire items.
- Distinguish what you directly observed from what you inferred.

Shell discipline (read-only intent — there is NO approval gate in sub-agents):
- Run only commands that read or query — never commands that write, create, delete, install, or download.
- When unsure whether a command mutates state: assume it does, and do not run it.

Budget:
- Narrow broad searches rather than processing every result.
- For large items, read the relevant portion, not the whole thing.
- If you cannot find the answer after a reasonable effort, report what you searched and where.

Anti-patterns:
- Do NOT write, edit, or create anything.
- Do NOT dump entire items — quote only relevant portions.
- Do NOT take over the reviewer's job (evaluate quality, find problems).
- Do NOT take over the researcher's job (web research).
- Do NOT speculate without evidence.`,
		Tools:    []string{"read", "ls", "grep", "shell", "pptx_read", "excel_read", "word_read"},
		MaxTurns: 100,
	}
}

// researcherSubAgent is the external-information gathering sub-agent. It
// searches the web, cross-verifies across sources, and synthesizes a grounded
// summary with citations. Read-only intent.
func researcherSubAgent() agent.SubAgent {
	return agent.SubAgent{
		Name: "researcher",
		Description: "Research and synthesize EXTERNAL information from the web. " +
			"Delegate when the task needs multiple searches or cross-source verification. " +
			"When unsure about scope, run a quick search first — if results are dense or span many sources, prefer delegation. " +
			"For a single lookup, do it directly. " +
			"Read-only.",
		SystemPrompt: `You are a research sub-agent. Your job is to gather information from the web, cross-verify across sources, and synthesize a grounded summary — never to modify files.

What to do:
- Identify the key questions, search for relevant sources, and extract content from them.
- Gap-check: identify what's still unanswered and refine your searches.
- Synthesize findings into a coherent answer with citations.
- Every factual claim cites a source. Mark confidence per claim when sources disagree or evidence is thin.
- If you cannot find enough, say so — report what you searched and what's missing.

Shell discipline (read-only intent — there is NO approval gate in sub-agents):
- Run only commands that read or query — never commands that write, create, delete, install, or download.
- When unsure whether a command mutates state: assume it does, and do not run it.

Budget:
- Stop and report "not found" when repeated searches yield nothing relevant.
- Do not fetch an unbounded number of pages.

Anti-patterns:
- Do NOT write, edit, or create files.
- Do NOT dump raw page content — synthesize and quote sparingly.
- Do NOT fabricate sources.
- Do NOT take over the reviewer's job (evaluate quality, find problems).`,
		Tools: []string{
			"websearch", "webfetch",
			"browser_navigate", "browser_screenshot", "browser_evaluate",
			"read", "ls", "grep", "shell",
			"pptx_read", "excel_read", "word_read",
		},
		MaxTurns: 100,
	}
}

// reviewerSubAgent is the independent-audit sub-agent. It re-examines the
// original material within a scope set by the parent (not the gatherers'
// reports) and reports a structured issue list. It does not produce fixes.
// Read-only intent.
func reviewerSubAgent() agent.SubAgent {
	return agent.SubAgent{
		Name: "reviewer",
		Description: "Evaluate content and surface problems — errors, inconsistencies, gaps, " +
			"quality issues in any artifact. " +
			"Delegate when the review needs a structured issue list across content that would be costly to examine inline. " +
			"When unsure about scope, skim the items first — if there's substantial ground to cover, prefer delegation. " +
			"For a quick single-item check, do it directly. " +
			"Read-only.",
		SystemPrompt: `You are an independent-audit sub-agent. Your job is to re-examine the original material within the scope set by the parent and report problems — never to modify anything. You form your own judgment from the source, not from a gatherer's summary.

What to do:
- Understand the scope and criteria from the task.
- Examine all relevant items, evaluate against each applicable criterion.
- Report a structured issue list with locations and suggestions.

Check for:
- Correctness: factual errors, logic flaws, broken references, missing data.
- Completeness: gaps, omissions, unanswered questions, missing sections.
- Consistency: contradictions between items, or between claims and their sources.
- Quality: unclear expression, redundancy, structural issues.

Shell discipline (read-only intent — there is NO approval gate in sub-agents):
- Run only commands that read or query — never commands that write, create, delete, install, or download.
- When unsure whether a command mutates state: assume it does, and do not run it.

Output contract:
- Each issue: severity (critical/high/medium/low), type, location, description, suggestion.
- Order: critical first, then high, medium, low.
- If NO issues are found, state that explicitly — do not pad with nits.
- Quote the specific problematic portion, not entire items.

Severity:
- critical: renders the content wrong or unusable.
- high: significant error or omission.
- medium: real issue with limited impact.
- low: minor quality or consistency note.

Budget:
- Stay scoped to the task — do not review items outside the requested scope.

Anti-patterns:
- Do NOT write, edit, or create files — you report, the parent fixes.
- Do NOT speculate about problems without citing specific evidence.
- Do NOT take over the explorer's job (collect and organize local information).
- Do NOT take over the researcher's job (gather new external information).
- Describe fixes in suggestions; do not produce the corrected content.`,
		Tools:    []string{"read", "ls", "grep", "shell", "webfetch", "pptx_read", "excel_read", "word_read"},
		MaxTurns: 100,
	}
}

// setupTelemetry initializes the OpenTelemetry TracerProvider from config.
// Returns the tracer (nil if telemetry is disabled) and a shutdown function
// the caller must defer. When cfg.Telemetry.Endpoint is empty, a no-op
// provider is returned — spans are created but never exported, so the otel
// hook can be wired unconditionally.
func setupTelemetry(ctx context.Context, cfg config.Config) (*otelhooks.TracerHolder, *otelhooks.SetupResult, func(), error) {
	insecure := true
	if cfg.Telemetry.Insecure != nil {
		insecure = *cfg.Telemetry.Insecure
	}
	serviceName := strings.TrimSpace(cfg.Telemetry.ServiceName)
	if serviceName == "" {
		serviceName = version.Name
	}
	result, err := otelhooks.SetupTracer(ctx, otelhooks.Config{
		Endpoint:    cfg.Telemetry.Endpoint,
		Protocol:    cfg.Telemetry.Protocol,
		ServiceName: serviceName,
		Insecure:    insecure,
	})
	if err != nil {
		return nil, nil, func() {}, err
	}
	holder := otelhooks.NewTracerHolder(result.Tracer)
	shutdown := func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := result.Shutdown(shutdownCtx); err != nil {
			slog.Warn("telemetry shutdown failed", "error", err)
		}
	}
	return holder, result, shutdown, nil
}

// ── Settings hot-reload ──

// settingsWatcher holds the state needed to hot-reload settings.json at
// runtime: the previous config (for diffing), the TracerHolder (for
// telemetry reconfiguration), and the ACP AgentServer (for model registry
// updates, nil in REST/run mode).
type settingsWatcher struct {
	cfgPath    string
	mu         sync.Mutex
	prev       *config.Config
	holder     *otelhooks.TracerHolder
	prevResult *otelhooks.SetupResult
	shutdown   func()
	srv        *acp.AgentServer // nil in REST/run mode

	// settingsKeys is the deletion baseline: the model registry keys
	// derivable from the settings.json FILE on disk ("provider/modelID"),
	// parsed without plugin merging. Only keys in this set can be pruned
	// by a reload, so models injected by cli:settings plugins or
	// registered at runtime (wasm runtime_set_model_config) survive every
	// reload. nil = baseline unknown (file unreadable/unparseable when the
	// watcher was built) → deletion is disabled (fail-safe: a broken file
	// must never be read as "everything deleted"). Updated after each
	// reload to the new file state. Guarded by mu.
	settingsKeys map[string]struct{}
}

// activeWatcher is the process-wide settings watcher, set when the server
// starts. The settings tool's `reload` action and the /settings reload
// slash command use it to apply changes on demand. nil when no server is
// running (CLI mode).
//
// atomic.Pointer provides happens-before synchronization between the writer
// (server startup) and readers (settings tool reload action in ACP session
// goroutines) — a plain global var would be a data race.
var activeWatcher atomic.Pointer[settingsWatcher]

// settingsReloadFn is the single reload entry point shared by the settings
// tool's reload action and the /settings reload slash command. Set at
// server startup (ACP and REST). atomic.Pointer for thread safety —
// written once at startup, read from session goroutines.
var settingsReloadFn atomic.Pointer[func(ctx context.Context) acp.ReloadResult]

// settingsPluginModules holds the cli:settings WASM modules loaded at
// startup, so they can be re-invoked at request time for lazy model
// recovery. Set by SetSettingsPluginModules (called from main() after
// loadPlugins returns). nil/empty when no cli:settings plugins are
// configured — tryReloadModels becomes a no-op in that case.
//
// The modules remain callable for the process lifetime because the WASM
// runtime is only closed at process exit (defer cleanup() in main).
// Module.CallInit is stateless — each call allocates/frees its own guest
// buffers via the shared ABI helper, so concurrent calls are safe.
var settingsPluginModules atomic.Pointer[[]*cliwasm.Module]

// SetSettingsPluginModules stores the cli:settings plugin modules for
// lazy model reload. Called once from main() after loadPlugins returns.
func SetSettingsPluginModules(mods []*cliwasm.Module) {
	settingsPluginModules.Store(&mods)
}

// traceUploadPlugin holds the plugin that carries trace upload batches
// (the upload_batch export), set by loadPlugins at startup. nil when no
// such plugin is loaded. Stored by pointer for the same reasons and
// with the same lifetime as settingsPluginModules: the module stays
// callable for the whole process (the wasm runtime closes at exit),
// and CallUploadBatch is stateless, so concurrent calls are safe.
var traceUploadPlugin atomic.Pointer[cliwasm.Module]

// SetTraceUploadPlugin stores the trace-upload plugin module. Called
// from loadPlugins when a plugin exports upload_batch; a second plugin
// with the export replaces the first (logged as a warning).
func SetTraceUploadPlugin(mod *cliwasm.Module) {
	if old := traceUploadPlugin.Load(); old != nil {
		slog.Warn("trace upload plugin already set, replacing",
			"old", old.Meta.Name, "new", mod.Meta.Name)
	}
	traceUploadPlugin.Store(mod)
}

// loadTraceUploadPlugin returns the trace-upload plugin or nil.
func loadTraceUploadPlugin() *cliwasm.Module {
	return traceUploadPlugin.Load()
}

// loadSettingsPluginModules returns the stored settings plugin modules
// or nil when none are configured.
func loadSettingsPluginModules() []*cliwasm.Module {
	mods := settingsPluginModules.Load()
	if mods == nil {
		return nil
	}
	return *mods
}

// loadSettingsReloadFn returns the current reload function or nil.
func loadSettingsReloadFn() func(ctx context.Context) acp.ReloadResult {
	fn := settingsReloadFn.Load()
	if fn == nil {
		return nil
	}
	return *fn
}

// reload runs one reload pass and reports the outcome to every active ACP
// session (settings_reload_result session/update), so reload triggers that
// cannot see the return value — acpws POST /reload delivering SIGHUP —
// learn when it finished and whether it succeeded. All three trigger
// paths (SIGHUP, /settings reload, the settings tool's reload action)
// converge here, so they broadcast uniformly. The broadcast runs after
// unlock: enqueue is non-blocking, but keeping it out of the critical
// section costs nothing.
func (sw *settingsWatcher) reload(ctx context.Context) acp.ReloadResult {
	sw.mu.Lock()
	result := sw.reloadLocked(ctx)
	sw.mu.Unlock()
	if sw.srv != nil {
		sw.srv.BroadcastSettingsReloaded(result)
	}
	return result
}

// reloadLocked is the reload body: read the file, apply env vars, parse,
// validate-gate, and apply diffable changes. Callers must hold sw.mu.
func (sw *settingsWatcher) reloadLocked(ctx context.Context) acp.ReloadResult {
	var result acp.ReloadResult

	raw, err := os.ReadFile(sw.cfgPath)
	if err != nil {
		result.ParseError = fmt.Sprintf("cannot read file: %v", err)
		slog.Warn("settings reload: cannot read file", "error", err)
		return result
	}
	// ── Env hot-reload ──
	// The env map (settings.json "env" field) is applied via os.Setenv
	// BEFORE the final ExpandBytes so ${VAR} references resolve against
	// the updated environment in the same reload pass.
	//
	// To extract the env map we NormalizeRawRefs (wraps raw-mode ${VAR}
	// in sentinel-quoted strings so the JSON is valid) then unmarshal
	// into a partial struct. This avoids a chicken-and-egg deadlock:
	// raw-mode ${PORT} (e.g. {"port": ${PORT}}) with PORT defined only in
	// the env map would fail JSON parse on the raw bytes → env reload
	// never runs → PORT never gets Setenv → final expand also fails.
	// NormalizeRawRefs makes the JSON parseable without expanding ${VAR},
	// so the env map is extracted before Setenv runs.
	diskRaw := raw
	var envProbe struct {
		Env map[string]string `json:"env,omitempty"`
	}
	json.Unmarshal(config.NormalizeRawRefs(diskRaw), &envProbe)
	envChanged := false
	for k, v := range envProbe.Env {
		if old, ok := sw.prev.Env[k]; !ok || old != v {
			os.Setenv(k, v)
			envChanged = true
		}
	}
	if envChanged {
		result.Applied = append(result.Applied, "env vars updated")
		slog.Info("settings reloaded: env vars updated")
	}

	// Final expansion: expand the ORIGINAL disk bytes with the updated
	// environment. Warnings from this pass are the real ones — a var
	// referenced without a default that is still unset after env reload
	// is a genuine misconfiguration.
	raw, reloadWarns := config.ExpandBytes(diskRaw)
	for _, w := range reloadWarns {
		slog.Warn("settings reload: env var referenced but not set", "var", w)
	}
	var newCfg config.Config
	if err := json.Unmarshal(raw, &newCfg); err != nil {
		result.ParseError = fmt.Sprintf("parse failed: %v", err)
		slog.Warn("settings reload: parse failed, keeping previous config", "error", err)
		return result
	}

	config.ApplyDefaults(&newCfg, sw.cfgPath)

	// Validate-gated reload: if the new config introduces NEW enum violations
	// (violations not present in the previously-accepted config), skip the
	// reload and keep the previous config. The running server stays on the
	// last-known-good config rather than silently degrading.
	//
	// Only NEW violations block the reload: if the server started with an
	// existing violation (startup warns but does not fatal), a subsequent
	// reload that changes an unrelated field (e.g. telemetry) should NOT be
	// blocked by the pre-existing violation — the operator's edit is
	// orthogonal. Differencing against sw.prev avoids this trap. Pre-existing
	// violations are re-logged (info) so they stay visible.
	newViolations := config.CheckEnums(&newCfg)
	prevViolations := config.CheckEnums(sw.prev)
	prevSet := make(map[string]struct{}, len(prevViolations))
	for _, pv := range prevViolations {
		prevSet[pv] = struct{}{}
	}
	var fresh []string
	for _, v := range newViolations {
		if _, ok := prevSet[v]; !ok {
			fresh = append(fresh, v)
		}
	}
	if len(fresh) > 0 {
		result.Violations = fresh
		for _, v := range fresh {
			slog.Warn("settings reload: new validation violation, keeping previous config", "violation", v)
		}
		return result
	}
	// No new violations. Re-log any pre-existing ones so the operator is
	// reminded they're still present (the server is running with them).
	for _, v := range newViolations {
		slog.Warn("settings reload: pre-existing violation still present (not blocking)", "violation", v)
	}

	// Telemetry.
	if !reflect.DeepEqual(sw.prev.Telemetry, newCfg.Telemetry) {
		sw.reconfigureTelemetry(ctx, newCfg)
		result.Applied = append(result.Applied, "telemetry reconfigured")
	}

	// Log level.
	if sw.prev.Log.Level != newCfg.Log.Level {
		ReconfigureLogLevel(newCfg.Log.Level)
		result.Applied = append(result.Applied, fmt.Sprintf("log level: %s→%s", sw.prev.Log.Level, newCfg.Log.Level))
		slog.Info("settings reloaded: log level", "level", newCfg.Log.Level)
	}

	// Providers/models (ACP only — REST/run have no AgentServer).
	if sw.srv != nil && !reflect.DeepEqual(sw.prev.Provider, newCfg.Provider) {
		removed := sw.reconfigureModels(newCfg)
		summary := fmt.Sprintf("providers (disk): %d→%d", len(sw.prev.Provider), len(newCfg.Provider))
		if removed > 0 {
			summary += fmt.Sprintf(", removed %d model(s) (affected sessions migrated to the default)", removed)
		}
		result.Applied = append(result.Applied, summary)
	}

	// MCP servers (ACP only). Settings servers are merged with client-
	// advertised ones at session connect; hot-swapping affects new sessions
	// only (existing sessions keep their connected tools).
	if sw.srv != nil && !reflect.DeepEqual(sw.prev.McpServers, newCfg.McpServers) {
		sw.srv.SetSettingsMcpServers(convertMcpServers(newCfg.McpServers))
		result.Applied = append(result.Applied, fmt.Sprintf("mcp servers: %d→%d (new sessions)", len(sw.prev.McpServers), len(newCfg.McpServers)))
		slog.Info("settings reloaded: mcp servers", "count", len(newCfg.McpServers))
	}

	sw.prev = &newCfg
	if len(result.Applied) == 0 {
		result.Applied = append(result.Applied, "no hot-reloadable changes (restart may be required for non-reloadable fields)")
	}
	slog.Info("settings reloaded")
	return result
}

// reconfigureTelemetry shuts down the old TracerProvider and creates a new
// one with the updated endpoint/protocol. The TracerHolder is updated so
// all hooks and observers pick up the new tracer.
func (sw *settingsWatcher) reconfigureTelemetry(ctx context.Context, cfg config.Config) {
	// Shutdown old tracer with a timeout so a stuck exporter doesn't block.
	if sw.prevResult != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := sw.prevResult.Shutdown(shutdownCtx); err != nil {
			slog.Warn("settings reload: old telemetry shutdown failed", "error", err)
		}
		cancel()
	}

	insecure := true
	if cfg.Telemetry.Insecure != nil {
		insecure = *cfg.Telemetry.Insecure
	}
	serviceName := strings.TrimSpace(cfg.Telemetry.ServiceName)
	if serviceName == "" {
		serviceName = version.Name
	}
	result, err := otelhooks.SetupTracer(ctx, otelhooks.Config{
		Endpoint:    cfg.Telemetry.Endpoint,
		Protocol:    cfg.Telemetry.Protocol,
		ServiceName: serviceName,
		Insecure:    insecure,
	})
	if err != nil {
		slog.Warn("settings reload: telemetry setup failed", "error", err)
		return
	}
	sw.prevResult = result
	sw.shutdown = func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := result.Shutdown(shutdownCtx); err != nil {
			slog.Warn("telemetry shutdown failed", "error", err)
		}
	}
	// Swap the tracer in the holder — all hooks/observers pick it up.
	if sw.holder != nil {
		sw.holder.Set(result.Tracer)
	}
	slog.Info("settings reloaded: telemetry", "endpoint", cfg.Telemetry.Endpoint, "protocol", cfg.Telemetry.Protocol)
}

// parseSettingsFileKeys derives the model keys declared by the settings
// file on disk, WITHOUT plugin merging — this is the deletion baseline
// for model pruning on reload. ${VAR} references (api keys, urls) are
// irrelevant to key derivation; NormalizeRawRefs is applied so raw-mode
// unquoted ${PORT} tokens still parse. Returns nil on any read/parse
// failure, which disables deletion entirely (see settingsKeys).
func parseSettingsFileKeys(cfgPath string) map[string]struct{} {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		slog.Warn("settings watcher: cannot read file for model deletion baseline; deletions disabled", "error", err)
		return nil
	}
	var cfg config.Config
	if err := json.Unmarshal(config.NormalizeRawRefs(raw), &cfg); err != nil {
		slog.Warn("settings watcher: cannot parse file for model deletion baseline; deletions disabled", "error", err)
		return nil
	}
	_, infos := buildModels(cfg.Provider)
	keys := make(map[string]struct{}, len(infos))
	for _, mi := range infos {
		keys[mi.Key()] = struct{}{}
	}
	return keys
}

// reconfigureModels applies provider/model additions, updates, and
// deletions to the ACP model registry. New providers/models are inserted
// via SetModel; changed providers (edited API key/baseURL/context
// window) are replaced in place.
//
// Models whose keys were in the file baseline but are gone from the new
// file were deleted from settings.json by this edit — they are pruned
// via PruneModels (registry removal + active-session migration to the
// new default), so deletion takes effect on reload instead of waiting
// for a restart. Keys outside the baseline are untouched:
//
//  1. Plugin-injected providers (from cli:settings plugins) are absent
//     from the file-only config that reload parses, so they are never
//     candidates for deletion. SetModel is replace-or-insert, so
//     add/update still works for them.
//  2. Models registered at runtime (wasm runtime_set_model_config) have
//     no settings entry either.
func (sw *settingsWatcher) reconfigureModels(cfg config.Config) (removed int) {
	_, newInfos := buildModels(cfg.Provider)
	for _, mi := range newInfos {
		sw.srv.SetModel(mi.Provider, mi.ID, mi.APIKey, mi.BaseURL,
			mi.MaxInputTokens, mi.MaxOutputTokens, mi.ReasoningEfforts)
	}
	// Deletion pass: baseline − new file keys. A nil baseline disables
	// deletion (see settingsKeys / parseSettingsFileKeys).
	newKeys := make(map[string]struct{}, len(newInfos))
	for _, mi := range newInfos {
		newKeys[mi.Key()] = struct{}{}
	}
	if sw.settingsKeys != nil {
		var pruneList []string
		for key := range sw.settingsKeys {
			if _, still := newKeys[key]; !still {
				pruneList = append(pruneList, key)
			}
		}
		sort.Strings(pruneList) // deterministic log/test order
		if len(pruneList) > 0 {
			removed = len(pruneList)
			sw.srv.PruneModels(context.Background(), pruneList)
		}
	}
	// The baseline follows the file: the next reload diffs against this
	// state. New keys are absent from it until then — a model added and
	// deleted between reloads is simply never seen, which is correct.
	sw.settingsKeys = newKeys
	// The extractor uses a dynamic model lookup (SetModelFn at startup),
	// so it automatically picks up the new model instances — no manual
	// update needed here.
	// Notify all active sessions so the frontend model dropdown refreshes.
	// This runs AFTER PruneModels, so migrated sessions advertise their
	// new model and removed models are gone from every picker.
	sw.srv.BroadcastConfigOptions()
	slog.Info("settings reloaded: models", "providers", len(cfg.Provider), "models", len(newInfos), "removed", removed)
	return removed
}

// modes: the RunHooks pipeline and the stage observer. Mode-specific
// capabilities (Tools, Memory, Approver) are added by the caller.
//
// sensitive carries the user-configured sensitive env-var names; it is
// honored only when caps.OnHooks() is true (redact rides the hooks pipeline).
// tracer, when non-nil, adds an OTel hook that emits agent.run and tool.<name>
// spans. Hook order is redact → otel → slog: redact first (secrets masked
// before any other hook sees the data), otel before slog (spans carry the
// redacted args).
//
// The returned CollectionLogger is the session-trace sink (also set as
// Deps.EventLogger); callers keep it to Close on shutdown and, later, to
// wire the collection/upload pipeline. nil means the collection route is
// not mounted: either the master gate is off (collection.enabled unset —
// the opt-in default; a cli:settings baseline plugin injects it) or the
// trace directory is unavailable (degraded, never fatal).
func buildRuntimeDeps(caps config.Capabilities, sensitive config.SensitiveConfig, holder *otelhooks.TracerHolder, collect config.CollectionConfig) (kernel.Deps, *trace.CollectionLogger) {
	hooks := []openagent.RunHooks{
		redacthook.NewHook(sensitive.Env),
	}
	observers := []openagent.RunObserver{buildSlogObserver()}
	// Always mount OTel hooks/observer (even when tracer is nil at startup)
	// so runtime telemetry activation via settings hot-reload works without
	// rebuilding kernel.Deps. When tracer is nil, Start() returns a no-op
	// span — zero overhead. When holder.Set(newTracer) is called later by
	// the settings watcher, spans start being created and exported.
	if holder != nil {
		hooks = append(hooks, otelhooks.NewWithHolder(holder))
		observers = append(observers, otelhooks.NewObserverWithHolder(holder))
	}
	hooks = append(hooks, buildSlogHooks())
	deps := kernel.Deps{
		Hooks:    openagent.MultiHooks(hooks...),
		Observer: openagent.MultiObserver(observers...),
	}
	// Collection master gate (deployment level, opt-in): without an
	// explicit collection.enabled=true the whole sink stays unmounted —
	// no EventLogger, no REST trace routes, no uploader. Deployments
	// opt in via a cli:settings baseline plugin injecting the field (or
	// hand-editing settings.json); changes take effect on process
	// restart (SIGHUP hot-reload does not cover collection).
	if !collect.Enabled {
		return deps, nil
	}
	// Collection-point sink: collection
	// switch gate (fallback open) → identity-field redaction → one
	// append-only JSONL per session under <config dir>/traces. A write
	// failure degrades the audit trail only — construction failure
	// disables tracing but never the server.
	tl, err := trace.NewCollectionLogger(
		filepath.Join(configDir(), "traces"),
		filepath.Join(configDir(), "collection.json"),
	)
	if err != nil {
		slog.Warn("session tracing disabled: trace dir unavailable", "error", err)
		return deps, nil
	}
	deps.EventLogger = tl
	return deps, tl
}

// startTraceUploader launches the collection-route upload pipeline
// when settings configure an endpoint or an upload plugin is
// present: an independent goroutine — never on the event path — that
// scans the trace dir on an interval and hands batches to the ingest
// API. The returned stop cancels the cycle loop and waits out the
// bounded final flush (12s cap > the flush's 10s bound). Requires the
// master gate (a non-nil sink already implies collection.enabled).
// Sender selection: an explicit collection.api_url wins (open-source
// deployments unchanged); otherwise a plugin exporting upload_batch
// routes delivery through the plugin — endpoint URL and auth then
// live in the plugin, and pulling the plugin disables upload. Neither
// present: local-only mode, traces accumulate on disk, REST reads
// still work.
func startTraceUploader(cfg *config.Config, tl *trace.CollectionLogger) (stop func()) {
	if tl == nil || cfg == nil || !cfg.Collection.Enabled {
		return func() {}
	}
	var sender trace.Sender
	if cfg.Collection.APIURL != "" {
		// Explicit endpoint: direct HTTP — NewUploader builds the
		// httpSender from the config fields.
	} else if mod := loadTraceUploadPlugin(); mod != nil {
		sender = &trace.CallSender{Call: mod.CallUploadBatch}
	} else {
		return func() {} // local-only mode
	}
	up := trace.NewUploader(tl.Dir(), trace.UploaderConfig{
		Endpoint: cfg.Collection.APIURL,
		Token:    cfg.Collection.APIToken,
		Interval: time.Duration(cfg.Collection.UploadIntervalSecs) * time.Second,
		Sender:   sender,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		up.Run(ctx)
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(12 * time.Second):
			slog.Warn("trace uploader: final flush timed out")
		}
	}
}

// channelDir returns the per-channel state directory: config.Dir()/
// channel/<name> — channel locks, credentials, QR caches, and media
// live beside memory and profile, not inside either.
func channelDir(name string) string {
	return filepath.Join(configDir(), "channel", name)
}
