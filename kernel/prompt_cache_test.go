package kernel

import (
	"context"
	"reflect"
	"strings"
	"testing"

	openagent "github.com/yusheng-g/openagent-go"
	"github.com/yusheng-g/openagent-go/agent"
	ctxpkg "github.com/yusheng-g/openagent-go/context"
)

// TestBuildSkillsSectionFrontmatterSorted: frontmatter keys must render in
// sorted order. Map iteration is randomized, so an unsorted render rewrites
// the skills section bytes on every prompt build — the first divergence
// point of the request prefix, which caps provider-side prompt caching at
// the static header (the 1.49% cache-hit incident).
func TestBuildSkillsSectionFrontmatterSorted(t *testing.T) {
	skills := []openagent.SkillInfo{{
		Name:        "demo",
		Description: "demo skill",
		Frontmatter: map[string]any{
			"description": "demo skill",
			"tags":        "x",
			"name":        "demo",
			"zeta":        "last",
			"alpha":       "first",
		},
	}}

	first := buildSkillsSection(skills)
	second := buildSkillsSection(skills)
	if first != second {
		t.Fatalf("buildSkillsSection is not deterministic across builds:\n%q\n---\n%q", first, second)
	}

	pos := func(key string) int { return strings.Index(first, key+":") }
	for _, pair := range [][2]string{{"alpha", "description"}, {"description", "name"}, {"name", "tags"}, {"tags", "zeta"}} {
		if pos(pair[0]) >= pos(pair[1]) {
			t.Errorf("key %q must render before %q:\n%s", pair[0], pair[1], first)
		}
	}
}

// TestBuildPromptStableAcrossBuilds: two consecutive prompt builds over the
// same inputs must produce identical messages. Any byte that flips between
// builds (frontmatter map order, a shuffled section) moves the request's
// first divergence point earlier and shrinks the cacheable prefix. The
// dynamic block itself is allowed to change between turns — it rides after
// the history, so only the tail moves.
func TestBuildPromptStableAcrossBuilds(t *testing.T) {
	rt := New(agent.New("test", agent.WithModel(&stopModel{})), Deps{})
	session := openagent.Session{
		ID:             "stable-s",
		ModelID:        "m",
		DynamicContext: "## Current Plan\n- [high] [in_progress] step one",
	}
	ac := &ctxpkg.AgentContext{
		Messages: []openagent.Message{
			openagent.UserMessage("first"),
			{Role: openagent.RoleAssistant, Content: "answer"},
			openagent.UserMessage("second"),
		},
		Skills: []openagent.SkillInfo{{
			Name:        "demo",
			Description: "demo skill",
			Frontmatter: map[string]any{
				"description": "demo skill",
				"tags":        "x",
				"name":        "demo",
			},
		}},
	}

	ctx := context.Background()
	a, err := rt.buildPrompt(ctx, session, ac)
	if err != nil {
		t.Fatalf("first buildPrompt: %v", err)
	}
	b, err := rt.buildPrompt(ctx, session, ac)
	if err != nil {
		t.Fatalf("second buildPrompt: %v", err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("buildPrompt output is not stable across builds with identical inputs")
	}
}
