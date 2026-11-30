package config

import (
	"testing"
)

// TestLoadMcpHeaders verifies mcp_servers.<name>.headers parses and that
// ${ENV_VAR} references in header values are resolved by the global
// ExpandBytes pass — secrets stay literal on disk.
func TestLoadMcpHeaders(t *testing.T) {
	t.Setenv("VOD_TOKEN", "secret-token")
	path := writeSettings(t, `{
	  "mcp_servers": {
	    "vod-devkit": {
	      "type": "http",
	      "url": "http://127.0.0.1:9528/mcp",
	      "headers": {
	        "X-Vod-Agent-Id": "aishell",
	        "Authorization": "Bearer ${VOD_TOKEN}",
	        "X-Default": "${UNSET_VAR:-fallback}"
	      }
	    }
	  }
	}`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	srv, ok := cfg.McpServers["vod-devkit"]
	if !ok {
		t.Fatal("mcp_servers.vod-devkit missing")
	}
	want := map[string]string{
		"X-Vod-Agent-Id": "aishell",
		"Authorization":  "Bearer secret-token",
		"X-Default":      "fallback",
	}
	for k, w := range want {
		if got := srv.Headers[k]; got != w {
			t.Errorf("headers[%q] = %q, want %q", k, got, w)
		}
	}
}
