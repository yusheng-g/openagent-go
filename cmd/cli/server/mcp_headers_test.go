package server

import (
	"reflect"
	"testing"

	openacpsdk "github.com/yusheng-g/openagent-go/acp/sdk"
	"github.com/yusheng-g/openagent-go/cmd/cli/config"
)

// TestConvertMcpServers_IncludesHeaders verifies the settings→protocol
// translation carries headers so the ACP connect path (connectOneMCP) can
// forward them to ConnectHTTPWithHeaders.
func TestConvertMcpServers_IncludesHeaders(t *testing.T) {
	got := convertMcpServers(map[string]config.McpServerConfig{
		"vod-devkit": {
			Type: "http",
			URL:  "http://127.0.0.1:9528/mcp",
			Headers: map[string]string{
				"X-Vod-Agent-Id": "aishell",
				"X-Vod-Product":  "6",
			},
		},
	})
	if len(got) != 1 {
		t.Fatalf("converted %d servers, want 1", len(got))
	}
	srv := got[0]
	if srv.Name != "vod-devkit" || srv.Type != "http" || srv.URL != "http://127.0.0.1:9528/mcp" {
		t.Fatalf("unexpected server: %+v", srv)
	}
	want := []openacpsdk.HttpHeader{
		{Name: "X-Vod-Agent-Id", Value: "aishell"},
		{Name: "X-Vod-Product", Value: "6"},
	}
	// convertMcpServers iterates a map, so compare as sets.
	if !reflect.DeepEqual(httpHeaderSet(srv.Headers), httpHeaderSet(want)) {
		t.Errorf("headers = %v, want %v", srv.Headers, want)
	}
}

func httpHeaderSet(hs []openacpsdk.HttpHeader) map[string]string {
	m := make(map[string]string, len(hs))
	for _, h := range hs {
		m[h.Name] = h.Value
	}
	return m
}
