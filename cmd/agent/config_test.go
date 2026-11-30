package main

import "testing"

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
