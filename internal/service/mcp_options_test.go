package service

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMCPOptions(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "service.json")
	if err := os.WriteFile(config, []byte(`{"files":["a.json"],"mcpAddress":"127.0.0.1:1","mcpAllowedOrigins":["https://config.example"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name        string
		args        []string
		env         map[string]string
		validation  bool
		wantAddress string
		wantOrigins []string
		wantErr     string
	}{
		{name: "off by default", args: []string{"--file", "a.json"}},
		{name: "flags", args: []string{"--file", "a.json", "--mcp-address", "127.0.0.1:8090", "--mcp-allowed-origin", "https://a.example", "--mcp-allowed-origin=http://b.example:8080"},
			wantAddress: "127.0.0.1:8090", wantOrigins: []string{"https://a.example", "http://b.example:8080"}},
		{name: "environment", args: []string{"--file", "a.json"}, env: map[string]string{"DIF_MCP_ADDRESS": "127.0.0.1:2", "DIF_MCP_ALLOWED_ORIGINS": `["https://env.example"]`},
			wantAddress: "127.0.0.1:2", wantOrigins: []string{"https://env.example"}},
		{name: "configuration", args: []string{"--config", config}, wantAddress: "127.0.0.1:1", wantOrigins: []string{"https://config.example"}},
		{name: "flags over environment over configuration", args: []string{"--config", config, "--mcp-address", "127.0.0.1:3"},
			env: map[string]string{"DIF_MCP_ADDRESS": "127.0.0.1:2", "DIF_MCP_ALLOWED_ORIGINS": `["https://env.example"]`}, wantAddress: "127.0.0.1:3", wantOrigins: []string{"https://env.example"}},
		{name: "in gateway mode", args: []string{"--gateway-address", "127.0.0.1:0", "--mcp-address", "127.0.0.1:4"}, wantAddress: "127.0.0.1:4"},
		{name: "validate ignores the configuration and the environment", args: []string{"--config", config}, validation: true,
			env: map[string]string{"DIF_MCP_ADDRESS": "127.0.0.1:2", "DIF_MCP_ALLOWED_ORIGINS": `["https://env.example"]`}},
		{name: "validate has no flag", args: []string{"--file", "a.json", "--mcp-address", "127.0.0.1:1"}, validation: true, wantErr: "unknown option --mcp-address"},
		{name: "origin without address", args: []string{"--file", "a.json", "--mcp-allowed-origin", "https://a.example"}, wantErr: "mcp-allowed-origin requires mcp-address"},
		{name: "blank address", args: []string{"--file", "a.json", "--mcp-address", " "}, wantErr: "mcp-address must not be blank"},
		{name: "origin with a path", args: []string{"--file", "a.json", "--mcp-address", "127.0.0.1:1", "--mcp-allowed-origin", "https://a.example/app"}, wantErr: `mcp-allowed-origin "https://a.example/app" must be scheme://host[:port]`},
		{name: "origin without a scheme", args: []string{"--file", "a.json", "--mcp-address", "127.0.0.1:1", "--mcp-allowed-origin", "a.example"}, wantErr: "must be scheme://host[:port]"},
		{name: "origins not a JSON array", args: []string{"--file", "a.json"}, env: map[string]string{"DIF_MCP_ALLOWED_ORIGINS": "https://a.example"}, wantErr: "DIF_MCP_ALLOWED_ORIGINS must be a JSON string array"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o, err := ParseOptions(tc.args, func(k string) string { return tc.env[k] }, tc.validation)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if o.MCPAddress != tc.wantAddress || !slices.Equal(o.MCPAllowedOrigins, tc.wantOrigins) {
				t.Errorf("address %q origins %q, want %q %q", o.MCPAddress, o.MCPAllowedOrigins, tc.wantAddress, tc.wantOrigins)
			}
		})
	}
	// The token is never an option.
	if err := os.WriteFile(config, []byte(`{"files":["a.json"],"mcpAddress":"127.0.0.1:1","mcpToken":"x"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseOptions([]string{"--config", config}, func(string) string { return "" }, false); err == nil || !strings.Contains(err.Error(), "mcpToken") {
		t.Errorf("a token in the configuration: %v", err)
	}
	if _, err := ParseOptions([]string{"--file", "a.json", "--mcp-token", "x"}, func(string) string { return "" }, false); err == nil {
		t.Error("a --mcp-token flag was accepted")
	}
}
