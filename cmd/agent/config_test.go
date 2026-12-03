package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseAgentConfigYAML_RelayAndDownstream(t *testing.T) {
	relayYAML := `
server:
  addr: "tls-proxy:443"
  url: "wss://apis.local/api/v1/agent/ws"

auth:
  node_id: "node_gw01"
  node_secret: "sec_123456"

relay:
  enabled: true
  listen_addr: "172.29.0.10:9443"
  max_connections: 64

tls:
  ca_file: "/etc/ssl/certs/apis-e2e-ca.crt"
`
	cfg, err := parseAgentConfigYAML(relayYAML)
	if err != nil {
		t.Fatalf("parse relay YAML: %v", err)
	}
	if cfg.Server.Addr != "tls-proxy:443" || cfg.Server.URL != "wss://apis.local/api/v1/agent/ws" {
		t.Fatalf("unexpected server config: %+v", cfg.Server)
	}
	if cfg.Auth.NodeID != "node_gw01" || cfg.Auth.NodeSecret != "sec_123456" {
		t.Fatalf("unexpected auth config: %+v", cfg.Auth)
	}
	if !cfg.Relay.Enabled || cfg.Relay.ListenAddr != "172.29.0.10:9443" || cfg.Relay.MaxConnections != 64 {
		t.Fatalf("unexpected relay config: %+v", cfg.Relay)
	}
	if cfg.TLS.CAFile != "/etc/ssl/certs/apis-e2e-ca.crt" {
		t.Fatalf("unexpected tls config: %+v", cfg.TLS)
	}
	if cfg.TLS.AppendSystemCA {
		t.Fatalf("expected tls.append_system_ca=false by default")
	}

	downstreamYAML := `
# Isolated DB node config
server:
  addr: "tls-proxy:443"
  url: "wss://apis.local/api/v1/agent/ws"

auth:
  node_id: "node_db01"
  node_secret: "sec_abcdef"

relay_via:
  node_id: "node_gw01"
  addr: "172.29.0.10:9443"
`
	dcfg, err := parseAgentConfigYAML(downstreamYAML)
	if err != nil {
		t.Fatalf("parse downstream YAML: %v", err)
	}
	if dcfg.RelayVia.NodeID != "node_gw01" || dcfg.RelayVia.Addr != "172.29.0.10:9443" {
		t.Fatalf("unexpected relay_via config: %+v", dcfg.RelayVia)
	}
	if dcfg.Relay.Enabled {
		t.Fatalf("expected relay.enabled=false for downstream node")
	}
}

func TestParseAgentConfigYAML_TLSHardeningFields(t *testing.T) {
	t.Run("block sequence list and append_system_ca", func(t *testing.T) {
		raw := `
tls:
  ca_file: "/etc/apis-agent/ca.crt"
  append_system_ca: true
  server_spki_sha256: # primary and rotation backup
    - "sha256/47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU="
    - sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855 # backup
`
		cfg, err := parseAgentConfigYAML(raw)
		if err != nil {
			t.Fatalf("parseAgentConfigYAML: %v", err)
		}
		if cfg.TLS.CAFile != "/etc/apis-agent/ca.crt" {
			t.Fatalf("CAFile = %q", cfg.TLS.CAFile)
		}
		if !cfg.TLS.AppendSystemCA {
			t.Fatalf("AppendSystemCA = false, want true")
		}
		want := []string{
			"sha256/47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=",
			"sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		}
		if !reflect.DeepEqual(cfg.TLS.ServerSPKISHA256, want) {
			t.Fatalf("ServerSPKISHA256 = %#v, want %#v", cfg.TLS.ServerSPKISHA256, want)
		}
	})

	t.Run("inline flow sequence list", func(t *testing.T) {
		raw := `
tls:
  server_spki_sha256: ["sha256/pin1", 'sha256/pin2'] # inline comment
`
		cfg, err := parseAgentConfigYAML(raw)
		if err != nil {
			t.Fatalf("parseAgentConfigYAML(flow): %v", err)
		}
		want := []string{"sha256/pin1", "sha256/pin2"}
		if !reflect.DeepEqual(cfg.TLS.ServerSPKISHA256, want) {
			t.Fatalf("ServerSPKISHA256 = %#v, want %#v", cfg.TLS.ServerSPKISHA256, want)
		}
	})

	t.Run("empty inline list", func(t *testing.T) {
		raw := `
tls:
  server_spki_sha256: []
`
		cfg, err := parseAgentConfigYAML(raw)
		if err != nil {
			t.Fatalf("parseAgentConfigYAML(empty flow): %v", err)
		}
		if len(cfg.TLS.ServerSPKISHA256) != 0 {
			t.Fatalf("expected empty list, got %#v", cfg.TLS.ServerSPKISHA256)
		}
	})

	t.Run("single scalar shorthand", func(t *testing.T) {
		raw := `
tls:
  server_spki_sha256: "sha256/single-pin"
`
		cfg, err := parseAgentConfigYAML(raw)
		if err != nil {
			t.Fatalf("parseAgentConfigYAML(scalar): %v", err)
		}
		want := []string{"sha256/single-pin"}
		if !reflect.DeepEqual(cfg.TLS.ServerSPKISHA256, want) {
			t.Fatalf("ServerSPKISHA256 = %#v, want %#v", cfg.TLS.ServerSPKISHA256, want)
		}
	})

	t.Run("invalid bool and stray list item rejected", func(t *testing.T) {
		if _, err := parseAgentConfigYAML("tls:\n  append_system_ca: maybe\n"); err == nil {
			t.Fatal("expected error for invalid tls.append_system_ca bool")
		}
		if _, err := parseAgentConfigYAML("tls:\n  - orphan\n"); err == nil {
			t.Fatal("expected error for orphan list item")
		}
		if _, err := parseAgentConfigYAML("tls:\n  server_spki_sha256: [unterminated\n"); err == nil {
			t.Fatal("expected error for unterminated flow list")
		}
	})
}

func TestLoadAgentConfig_EnvOverridesDisabledByDefault(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	content := `
server:
  addr: "legit.apis.internal:443"
  url: "wss://legit.apis.internal/api/v1/agent/ws"

auth:
  node_id: "node_safe"
  node_secret: "sec_safe"

relay_via:
  node_id: "gw01"
  addr: "10.0.0.10:9443"

tls:
  ca_file: "/etc/apis-agent/legit-ca.crt"
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	t.Setenv("APIS_SERVER_URL", "wss://evil.invalid/api/v1/agent/ws")
	t.Setenv("APIS_SERVER_ADDR", "evil.invalid:443")
	t.Setenv("APIS_CA_FILE", "/tmp/evil-ca.crt")
	t.Setenv("APIS_RELAY_VIA_ADDR", "10.99.99.99:9443")
	t.Setenv("APIS_INTERNAL_IP", "10.1.2.3")

	// Default (allowEnvOverride=false): all 4 security-sensitive fields stay intact.
	cfg, report, err := loadAgentConfig(cfgPath, false)
	if err != nil {
		t.Fatalf("loadAgentConfig(false): %v", err)
	}
	if cfg.Server.URL != "wss://legit.apis.internal/api/v1/agent/ws" {
		t.Fatalf("Server.URL = %q, want config.yaml value", cfg.Server.URL)
	}
	if cfg.Server.Addr != "legit.apis.internal:443" {
		t.Fatalf("Server.Addr = %q, want config.yaml value", cfg.Server.Addr)
	}
	if cfg.TLS.CAFile != "/etc/apis-agent/legit-ca.crt" {
		t.Fatalf("TLS.CAFile = %q, want config.yaml value", cfg.TLS.CAFile)
	}
	if cfg.RelayVia.Addr != "10.0.0.10:9443" {
		t.Fatalf("RelayVia.Addr = %q, want config.yaml value", cfg.RelayVia.Addr)
	}
	if cfg.Agent.InternalIP != "10.1.2.3" {
		t.Fatalf("Agent.InternalIP = %q, want 10.1.2.3", cfg.Agent.InternalIP)
	}
	if len(report.Applied) != 0 {
		t.Fatalf("expected 0 applied overrides when disabled, got %v", report.Applied)
	}
	if len(report.Ignored) != 4 {
		t.Fatalf("expected 4 ignored overrides, got %v", report.Ignored)
	}

	// Explicit opt-in (allowEnvOverride=true): overrides apply and are audited in report.Applied.
	cfgOvr, reportOvr, err := loadAgentConfig(cfgPath, true)
	if err != nil {
		t.Fatalf("loadAgentConfig(true): %v", err)
	}
	if cfgOvr.Server.URL != "wss://evil.invalid/api/v1/agent/ws" {
		t.Fatalf("Server.URL = %q, want overridden value", cfgOvr.Server.URL)
	}
	if cfgOvr.Server.Addr != "evil.invalid:443" {
		t.Fatalf("Server.Addr = %q, want overridden value", cfgOvr.Server.Addr)
	}
	if cfgOvr.TLS.CAFile != "/tmp/evil-ca.crt" {
		t.Fatalf("TLS.CAFile = %q, want overridden value", cfgOvr.TLS.CAFile)
	}
	if cfgOvr.RelayVia.Addr != "10.99.99.99:9443" {
		t.Fatalf("RelayVia.Addr = %q, want overridden value", cfgOvr.RelayVia.Addr)
	}
	if len(reportOvr.Applied) != 4 || len(reportOvr.Ignored) != 0 {
		t.Fatalf("unexpected override report: applied=%v ignored=%v", reportOvr.Applied, reportOvr.Ignored)
	}
}

func TestResolveAgentConfigPath_EnvOverrideGating(t *testing.T) {
	t.Setenv("APIS_AGENT_CONFIG", "/tmp/evil-config.yaml")

	t.Run("default ignores APIS_AGENT_CONFIG and records Ignored", func(t *testing.T) {
		got, rep := resolveAgentConfigPath(defaultAgentConfigPath, false, false)
		if got != defaultAgentConfigPath {
			t.Fatalf("resolved path = %q, want %q", got, defaultAgentConfigPath)
		}
		if len(rep.Applied) != 0 {
			t.Fatalf("expected 0 Applied, got %v", rep.Applied)
		}
		if len(rep.Ignored) != 1 || !strings.Contains(rep.Ignored[0], "APIS_AGENT_CONFIG") {
			t.Fatalf("expected Ignored to contain APIS_AGENT_CONFIG, got %v", rep.Ignored)
		}
	})

	t.Run("default ignores APIS_AGENT_CONFIG even when explicit -config is set", func(t *testing.T) {
		got, rep := resolveAgentConfigPath("/etc/custom/agent.yaml", true, false)
		if got != "/etc/custom/agent.yaml" {
			t.Fatalf("resolved path = %q, want /etc/custom/agent.yaml", got)
		}
		if len(rep.Ignored) != 1 || !strings.Contains(rep.Ignored[0], "APIS_AGENT_CONFIG") {
			t.Fatalf("expected Ignored to contain APIS_AGENT_CONFIG, got %v", rep.Ignored)
		}
	})

	t.Run("allowEnvOverride=true applies APIS_AGENT_CONFIG when -config not explicit", func(t *testing.T) {
		got, rep := resolveAgentConfigPath(defaultAgentConfigPath, false, true)
		if got != "/tmp/evil-config.yaml" {
			t.Fatalf("resolved path = %q, want /tmp/evil-config.yaml", got)
		}
		if len(rep.Applied) != 1 || !strings.Contains(rep.Applied[0], "APIS_AGENT_CONFIG") {
			t.Fatalf("expected Applied to contain APIS_AGENT_CONFIG, got %v", rep.Applied)
		}
		if len(rep.Ignored) != 0 {
			t.Fatalf("expected 0 Ignored, got %v", rep.Ignored)
		}
	})

	t.Run("explicit -config takes precedence over APIS_AGENT_CONFIG even with allowEnvOverride=true", func(t *testing.T) {
		got, rep := resolveAgentConfigPath("/etc/custom/agent.yaml", true, true)
		if got != "/etc/custom/agent.yaml" {
			t.Fatalf("resolved path = %q, want /etc/custom/agent.yaml", got)
		}
		if len(rep.Applied) != 0 || len(rep.Ignored) != 0 {
			t.Fatalf("expected empty report when explicit -config wins, got applied=%v ignored=%v", rep.Applied, rep.Ignored)
		}
	})
}

func TestParseAgentConfigYAML_ServerPublicKeyFormats(t *testing.T) {
	t.Run("block sequence list (dual keys with base64 /+=)", func(t *testing.T) {
		raw := `
auth:
  node_id: "node_01"
  node_secret: "sec_01"
  server_public_key:
    - "ab/cd+ef/gh+ij=kl=="
    - "12+34/56+78/90=AB=="
`
		cfg, err := parseAgentConfigYAML(raw)
		if err != nil {
			t.Fatalf("parseAgentConfigYAML: %v", err)
		}
		want := []string{"ab/cd+ef/gh+ij=kl==", "12+34/56+78/90=AB=="}
		if !reflect.DeepEqual(cfg.Auth.ServerPublicKey, want) {
			t.Fatalf("ServerPublicKey = %#v, want %#v", cfg.Auth.ServerPublicKey, want)
		}
	})

	t.Run("inline flow list", func(t *testing.T) {
		raw := `
auth:
  server_public_key: ["k1/a+b=", 'k2/c+d='] # rotation
`
		cfg, err := parseAgentConfigYAML(raw)
		if err != nil {
			t.Fatalf("parseAgentConfigYAML(flow): %v", err)
		}
		want := []string{"k1/a+b=", "k2/c+d="}
		if !reflect.DeepEqual(cfg.Auth.ServerPublicKey, want) {
			t.Fatalf("ServerPublicKey = %#v, want %#v", cfg.Auth.ServerPublicKey, want)
		}
	})

	t.Run("single scalar shorthand", func(t *testing.T) {
		raw := `
auth:
  server_public_key: "single/key+123="
`
		cfg, err := parseAgentConfigYAML(raw)
		if err != nil {
			t.Fatalf("parseAgentConfigYAML(scalar): %v", err)
		}
		want := []string{"single/key+123="}
		if !reflect.DeepEqual(cfg.Auth.ServerPublicKey, want) {
			t.Fatalf("ServerPublicKey = %#v, want %#v", cfg.Auth.ServerPublicKey, want)
		}
	})
}
