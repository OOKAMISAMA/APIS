package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/OOKAMISAMA/APIS/internal/server/api"
)

func TestSettingsAgentServerURL_CRUDAndValidation(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.setupAndLogin("TestPass!2026")

	// 1. Initial overview exposes empty persisted agent_server_url and env default derived from RegisterConfig.
	resp, raw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/settings failed: %d %s", resp.StatusCode, string(raw))
	}
	var overview api.SettingsOverviewResponse
	if err := json.Unmarshal(raw, &overview); err != nil {
		t.Fatalf("decode settings overview: %v", err)
	}
	if overview.AgentServerURL != "" {
		t.Fatalf("expected initial agent_server_url empty, got %q", overview.AgentServerURL)
	}
	// newTestEnv configures RegisterConfig.DefaultServerURL = "wss://apis.local/api/v1/agent/ws".
	if overview.EnvDefaultAgentServerURL != "https://apis.local" {
		t.Fatalf("expected env_default_agent_server_url=%q, got %q", "https://apis.local", overview.EnvDefaultAgentServerURL)
	}

	// 2. Valid normalization cases.
	validCases := []struct {
		input string
		want  string
	}{
		{"  https://AGENT.Example.COM/  ", "https://agent.example.com"},
		{"https://agent.example.com:443///", "https://agent.example.com"},
		{"https://agent.example.com:8443/", "https://agent.example.com:8443"},
		{"http://10.0.0.2:8080/", "http://10.0.0.2:8080"},
		{"http://10.0.0.2:80", "http://10.0.0.2"},
		{"https://[2001:DB8::1]:8443/", "https://[2001:db8::1]:8443"},
		{"https://[2001:db8::1]:443", "https://[2001:db8::1]"},
	}
	for _, tc := range validCases {
		putResp, putRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
			"agent_server_url": tc.input,
		})
		if putResp.StatusCode != http.StatusOK {
			t.Fatalf("PUT agent_server_url=%q failed: %d %s", tc.input, putResp.StatusCode, string(putRaw))
		}
		var putOut map[string]any
		if err := json.Unmarshal(putRaw, &putOut); err != nil {
			t.Fatalf("decode PUT response: %v", err)
		}
		if putOut["agent_server_url"] != tc.want {
			t.Fatalf("PUT agent_server_url=%q returned %v, want %q", tc.input, putOut["agent_server_url"], tc.want)
		}

		getResp, getRaw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
		if getResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/v1/settings failed: %d", getResp.StatusCode)
		}
		var got api.SettingsOverviewResponse
		_ = json.Unmarshal(getRaw, &got)
		if got.AgentServerURL != tc.want {
			t.Fatalf("persisted agent_server_url = %q, want %q", got.AgentServerURL, tc.want)
		}
	}

	// 3. Clearing via empty / whitespace-only string works.
	clearResp, clearRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
		"agent_server_url": "   ",
	})
	if clearResp.StatusCode != http.StatusOK {
		t.Fatalf("clear agent_server_url failed: %d %s", clearResp.StatusCode, string(clearRaw))
	}
	_, getRaw := env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	_ = json.Unmarshal(getRaw, &overview)
	if overview.AgentServerURL != "" {
		t.Fatalf("expected cleared agent_server_url empty, got %q", overview.AgentServerURL)
	}

	// 4. Reject invalid URLs strictly (matching frontend validateAgentServerUrl).
	invalidURLs := []string{
		"agent.example.com",
		"ftp://agent.example.com",
		"wss://agent.example.com",
		"javascript:alert(1)",
		"https://",
		"https://agent.example.com/subpath",
		"https://agent.example.com?foo=bar",
		"https://agent.example.com#section",
		"https://user:pass@agent.example.com",
		"https://agent.example.com\n;id",
		"https://agent.example.com\r\nX-Inject: 1",
		"https://agent.example.com evil",
		"https://agent.example.com:",
		"https://agent.example.com:0",
		"https://agent.example.com:65536",
		"https://agent.example.com:abc",
		"https://foo'bar.example.com",
		"https://$(whoami).example.com",
		"https://-bad.example.com",
		"https://bad..example.com",
		"https://[not-ipv6]:8443",
	}
	for _, bad := range invalidURLs {
		badResp, badRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
			"agent_server_url": bad,
		})
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT invalid agent_server_url=%q status = %d, want 400 (body: %s)", bad, badResp.StatusCode, string(badRaw))
		}
	}

	// 5. Updating both whitelisted fields simultaneously succeeds and persists independently.
	bothResp, bothRaw := env.doJSON(http.MethodPut, "/api/v1/settings", token, map[string]any{
		"approval_cache_warming_enabled": true,
		"agent_server_url":               "https://agent-dual.example.com:9443",
	})
	if bothResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT dual settings failed: %d %s", bothResp.StatusCode, string(bothRaw))
	}
	_, getRaw = env.doJSON(http.MethodGet, "/api/v1/settings", token, nil)
	_ = json.Unmarshal(getRaw, &overview)
	if !overview.ApprovalCacheWarmingEnabled || overview.AgentServerURL != "https://agent-dual.example.com:9443" {
		t.Fatalf("unexpected dual settings state: %+v", overview)
	}
}
