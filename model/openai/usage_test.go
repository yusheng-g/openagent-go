package openai

import (
	"encoding/json"
	"testing"

	openaisdk "github.com/openai/openai-go/v3"
)

// TestToResponseCacheReadTokens: the cache-hit count must be read from both
// usage dialects a backend may report — OpenAI-style
// prompt_tokens_details.cached_tokens and DeepSeek-style top-level
// prompt_cache_hit_tokens. Backends on the DeepSeek dialect report hits
// exclusively through the latter; reading only the SDK field would count
// every hit as zero.
func TestToResponseCacheReadTokens(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want int
	}{
		{
			name: "openai style",
			raw: `{"id":"1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105,"prompt_tokens_details":{"cached_tokens":24}}}`,
			want: 24,
		},
		{
			name: "deepseek style",
			raw: `{"id":"1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105,"prompt_cache_hit_tokens":88,"prompt_cache_miss_tokens":12}}`,
			want: 88,
		},
		{
			name: "no cache fields",
			raw: `{"id":"1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
				`"usage":{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105}}`,
			want: 0,
		},
	}
	for _, tt := range tests {
		var c openaisdk.ChatCompletion
		if err := json.Unmarshal([]byte(tt.raw), &c); err != nil {
			t.Fatalf("%s: unmarshal: %v", tt.name, err)
		}
		resp := toResponse(&c)
		if got := resp.Usage.CacheReadTokens; got != tt.want {
			t.Errorf("%s: CacheReadTokens = %d, want %d", tt.name, got, tt.want)
		}
	}
}

// TestToStreamChunkCacheReadTokens: the DeepSeek-style fallback applies on
// the streaming path too — usage arrives on the final chunk there.
func TestToStreamChunkCacheReadTokens(t *testing.T) {
	raw := `{"id":"1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105,"prompt_cache_hit_tokens":42}}`
	var chunk openaisdk.ChatCompletionChunk
	if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	sc := toStreamChunk(chunk)
	if sc.Usage == nil {
		t.Fatal("usage missing on stream chunk")
	}
	if got := sc.Usage.CacheReadTokens; got != 42 {
		t.Errorf("CacheReadTokens = %d, want 42", got)
	}
}
