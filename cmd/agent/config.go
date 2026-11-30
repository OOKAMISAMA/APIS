package main

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// AgentConfig represents /etc/apis-agent/config.yaml matching the template
// rendered by internal/server/api/register.go.
type AgentConfig struct {
	Server struct {
		Addr string
		URL  string
	}
	Auth struct {
		NodeID     string
		NodeSecret string
	}
	ProxyURL string
	Relay    struct {
		Enabled        bool
		ListenAddr     string
		MaxConnections int
	}
	RelayVia struct {
		NodeID string
		Addr   string
	}
	TLS struct {
		CAFile string
	}
	Agent struct {
		InternalIP string
		Version    string
	}
}

// loadAgentConfig reads and parses a YAML config file using zero external
// dependencies so cmd/agent stays strictly CGO_ENABLED=0 and minimal.
func loadAgentConfig(path string) (*AgentConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	cfg, err := parseAgentConfigYAML(string(raw))
	if err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	applyAgentEnvOverrides(cfg)
	return cfg, nil
}

func parseAgentConfigYAML(content string) (*AgentConfig, error) {
	cfg := &AgentConfig{}
	section := ""

	scanner := bufio.NewScanner(strings.NewReader(content))
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		rawLine := strings.TrimRight(scanner.Text(), "\r")
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		indent := countLeadingSpaces(rawLine)
		colonIdx := strings.IndexByte(trimmed, ':')
		if colonIdx <= 0 {
			return nil, fmt.Errorf("line %d: expected key: value", lineNum)
		}

		key := strings.TrimSpace(trimmed[:colonIdx])
		valRaw := strings.TrimSpace(trimmed[colonIdx+1:])

		if indent == 0 {
			if valRaw == "" || strings.HasPrefix(valRaw, "#") {
				section = key
				continue
			}
			section = ""
			val, err := parseYAMLScalar(valRaw)
			if err != nil {
				return nil, fmt.Errorf("line %d (%s): %w", lineNum, key, err)
			}
			switch key {
			case "proxy_url":
				cfg.ProxyURL = val
			default:
				// Ignore unknown top-level keys for forward compatibility.
			}
			continue
		}

		if section == "" {
			return nil, fmt.Errorf("line %d: indented key %q without parent section", lineNum, key)
		}

		val, err := parseYAMLScalar(valRaw)
		if err != nil {
			return nil, fmt.Errorf("line %d (%s.%s): %w", lineNum, section, key, err)
		}

		switch section {
		case "server":
			switch key {
			case "addr":
				cfg.Server.Addr = val
			case "url":
				cfg.Server.URL = val
			}
		case "auth":
			switch key {
			case "node_id":
				cfg.Auth.NodeID = val
			case "node_secret":
				cfg.Auth.NodeSecret = val
			}
		case "relay":
			switch key {
			case "enabled":
				b, berr := strconv.ParseBool(val)
				if berr != nil {
					return nil, fmt.Errorf("line %d (relay.enabled): invalid bool %q", lineNum, val)
				}
				cfg.Relay.Enabled = b
			case "listen_addr":
				cfg.Relay.ListenAddr = val
			case "max_connections":
				n, nerr := strconv.Atoi(val)
				if nerr != nil {
					return nil, fmt.Errorf("line %d (relay.max_connections): invalid int %q", lineNum, val)
				}
				cfg.Relay.MaxConnections = n
			}
		case "relay_via":
			switch key {
			case "node_id":
				cfg.RelayVia.NodeID = val
			case "addr":
				cfg.RelayVia.Addr = val
			}
		case "tls":
			switch key {
			case "ca_file":
				cfg.TLS.CAFile = val
			}
		case "agent":
			switch key {
			case "internal_ip":
				cfg.Agent.InternalIP = val
			case "version":
				cfg.Agent.Version = val
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func countLeadingSpaces(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			n++
		} else if s[i] == '\t' {
			n += 2
		} else {
			break
		}
	}
	return n
}

func parseYAMLScalar(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.HasPrefix(s, "\"") {
		end := findClosingDoubleQuote(s)
		if end < 0 {
			return "", fmt.Errorf("unterminated double-quoted string")
		}
		return strconv.Unquote(s[:end+1])
	}
	if strings.HasPrefix(s, "'") {
		end := strings.LastIndexByte(s[1:], '\'')
		if end < 0 {
			return "", fmt.Errorf("unterminated single-quoted string")
		}
		return strings.ReplaceAll(s[1:1+end], "''", "'"), nil
	}
	if idx := strings.Index(s, " #"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s, nil
}

func findClosingDoubleQuote(s string) int {
	escaped := false
	for i := 1; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		if s[i] == '\\' {
			escaped = true
			continue
		}
		if s[i] == '"' {
			return i
		}
	}
	return -1
}

func applyAgentEnvOverrides(cfg *AgentConfig) {
	if v := strings.TrimSpace(os.Getenv("APIS_SERVER_URL")); v != "" {
		cfg.Server.URL = v
	}
	if v := strings.TrimSpace(os.Getenv("APIS_SERVER_ADDR")); v != "" {
		cfg.Server.Addr = v
	}
	if v := strings.TrimSpace(os.Getenv("APIS_CA_FILE")); v != "" {
		cfg.TLS.CAFile = v
	}
	if v := strings.TrimSpace(os.Getenv("APIS_RELAY_VIA_ADDR")); v != "" {
		cfg.RelayVia.Addr = v
	}
	if v := strings.TrimSpace(os.Getenv("APIS_INTERNAL_IP")); v != "" {
		cfg.Agent.InternalIP = v
	}
}
