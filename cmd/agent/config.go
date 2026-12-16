package main

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/agent/updater"
	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
)

// AgentTLSConfig configures TLS trust anchors and optional SPKI pinning.
type AgentTLSConfig struct {
	CAFile           string
	AppendSystemCA   bool
	ServerSPKISHA256 []string
}

// AgentUpgradeConfig represents the local-only `upgrade:` section in config.yaml.
type AgentUpgradeConfig struct {
	Enabled                *bool
	VerifyReleaseSignature string
	ReleasePublicKey       string
	AllowDowngrade         bool
	StateDir               string
}

// EffectiveEnabled returns true unless upgrade.enabled was explicitly set to false.
func (c AgentUpgradeConfig) EffectiveEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// Validate validates upgrade policy syntax and any custom Ed25519 release public key.
func (c AgentUpgradeConfig) Validate() error {
	mode := strings.ToLower(strings.TrimSpace(c.VerifyReleaseSignature))
	switch mode {
	case "", protocol.SelfUpdateVerifyStrict, protocol.SelfUpdateVerifyServerOnly:
	default:
		return fmt.Errorf("invalid upgrade.verify_release_signature %q (expected %q or %q)", c.VerifyReleaseSignature, protocol.SelfUpdateVerifyStrict, protocol.SelfUpdateVerifyServerOnly)
	}
	if pub := strings.TrimSpace(c.ReleasePublicKey); pub != "" {
		if _, err := buildinfo.ParseReleasePublicKey(pub); err != nil {
			return fmt.Errorf("invalid upgrade.release_public_key: %w", err)
		}
	}
	return nil
}

// ToUpdaterPolicy converts local YAML config + CLI disable flag into updater.Policy.
func (c AgentUpgradeConfig) ToUpdaterPolicy(disabledByCLI bool) updater.Policy {
	return updater.Policy{
		Enabled:                c.EffectiveEnabled(),
		DisabledByCLI:          disabledByCLI,
		VerifyReleaseSignature: c.VerifyReleaseSignature,
		ReleasePublicKey:       c.ReleasePublicKey,
		AllowDowngrade:         c.AllowDowngrade,
		StateDir:               c.StateDir,
	}
}

// AgentConfig represents /etc/apis-agent/config.yaml matching the template
// rendered by internal/server/api/register.go.
type AgentConfig struct {
	Server struct {
		Addr string
		URL  string
	}
	Auth struct {
		NodeID          string
		NodeSecret      string
		ServerPublicKey []string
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
	TLS     AgentTLSConfig
	Upgrade AgentUpgradeConfig
	Agent   struct {
		InternalIP string
		// Version is retained solely for backward-compatible YAML parsing of legacy
		// config files. Runtime reporting always uses the compiled buildinfo version.
		Version string
	}
}

// envOverrideReport records security-sensitive environment variables that were
// applied (when --allow-env-override is enabled) or blocked/ignored by default.
type envOverrideReport struct {
	Applied []string
	Ignored []string
}

func (r *envOverrideReport) merge(other envOverrideReport) {
	r.Applied = append(r.Applied, other.Applied...)
	r.Ignored = append(r.Ignored, other.Ignored...)
}

// loadAgentConfig reads and parses a YAML config file using zero external
// dependencies so cmd/agent stays strictly CGO_ENABLED=0 and minimal.
// Security-sensitive environment overrides are disabled unless allowEnvOverride is true.
func loadAgentConfig(path string, allowEnvOverride bool) (*AgentConfig, envOverrideReport, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, envOverrideReport{}, fmt.Errorf("read config %q: %w", path, err)
	}
	cfg, err := parseAgentConfigYAML(string(raw))
	if err != nil {
		return nil, envOverrideReport{}, fmt.Errorf("parse config %q: %w", path, err)
	}
	report := applyAgentEnvOverrides(cfg, allowEnvOverride)
	return cfg, report, nil
}

func parseAgentConfigYAML(content string) (*AgentConfig, error) {
	cfg := &AgentConfig{}
	section := ""
	activeListKey := ""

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
		if indent == 0 {
			activeListKey = ""
			colonIdx := strings.IndexByte(trimmed, ':')
			if colonIdx <= 0 {
				return nil, fmt.Errorf("line %d: expected key: value", lineNum)
			}

			key := strings.TrimSpace(trimmed[:colonIdx])
			valRaw := strings.TrimSpace(trimmed[colonIdx+1:])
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

		if strings.HasPrefix(trimmed, "-") && (len(trimmed) == 1 || trimmed[1] == ' ' || trimmed[1] == '\t') {
			if section == "" || activeListKey == "" {
				return nil, fmt.Errorf("line %d: unexpected list item without parent list key", lineNum)
			}
			itemRaw := strings.TrimSpace(trimmed[1:])
			itemVal, err := parseYAMLScalar(itemRaw)
			if err != nil {
				return nil, fmt.Errorf("line %d (%s.%s): %w", lineNum, section, activeListKey, err)
			}
			if strings.TrimSpace(itemVal) == "" {
				return nil, fmt.Errorf("line %d (%s.%s): empty list item", lineNum, section, activeListKey)
			}
			switch section + "." + activeListKey {
			case "tls.server_spki_sha256":
				cfg.TLS.ServerSPKISHA256 = append(cfg.TLS.ServerSPKISHA256, itemVal)
			case "auth.server_public_key":
				cfg.Auth.ServerPublicKey = append(cfg.Auth.ServerPublicKey, itemVal)
			}
			continue
		}

		activeListKey = ""
		colonIdx := strings.IndexByte(trimmed, ':')
		if colonIdx <= 0 {
			return nil, fmt.Errorf("line %d: expected key: value", lineNum)
		}

		key := strings.TrimSpace(trimmed[:colonIdx])
		valRaw := strings.TrimSpace(trimmed[colonIdx+1:])

		if section == "" {
			return nil, fmt.Errorf("line %d: indented key %q without parent section", lineNum, key)
		}

		if (section == "tls" && key == "server_spki_sha256") || (section == "auth" && key == "server_public_key") {
			target := &cfg.TLS.ServerSPKISHA256
			if section == "auth" {
				target = &cfg.Auth.ServerPublicKey
			}
			if valRaw == "" || strings.HasPrefix(valRaw, "#") {
				activeListKey = key
				continue
			}
			if strings.HasPrefix(valRaw, "[") {
				items, err := parseYAMLFlowStringList(valRaw)
				if err != nil {
					return nil, fmt.Errorf("line %d (%s.%s): %w", lineNum, section, key, err)
				}
				*target = append(*target, items...)
				continue
			}
			val, err := parseYAMLScalar(valRaw)
			if err != nil {
				return nil, fmt.Errorf("line %d (%s.%s): %w", lineNum, section, key, err)
			}
			if strings.TrimSpace(val) != "" {
				*target = append(*target, val)
			}
			continue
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
			case "append_system_ca":
				b, berr := strconv.ParseBool(val)
				if berr != nil {
					return nil, fmt.Errorf("line %d (tls.append_system_ca): invalid bool %q", lineNum, val)
				}
				cfg.TLS.AppendSystemCA = b
			}
		case "agent":
			switch key {
			case "internal_ip":
				cfg.Agent.InternalIP = val
			case "version":
				cfg.Agent.Version = val
			}
		case "upgrade":
			switch key {
			case "enabled":
				b, berr := strconv.ParseBool(val)
				if berr != nil {
					return nil, fmt.Errorf("line %d (upgrade.enabled): invalid bool %q", lineNum, val)
				}
				cfg.Upgrade.Enabled = &b
			case "verify_release_signature":
				cfg.Upgrade.VerifyReleaseSignature = val
			case "release_public_key":
				cfg.Upgrade.ReleasePublicKey = val
			case "allow_downgrade":
				b, berr := strconv.ParseBool(val)
				if berr != nil {
					return nil, fmt.Errorf("line %d (upgrade.allow_downgrade): invalid bool %q", lineNum, val)
				}
				cfg.Upgrade.AllowDowngrade = b
			case "state_dir":
				cfg.Upgrade.StateDir = val
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func parseYAMLFlowStringList(raw string) ([]string, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "[") {
		return nil, fmt.Errorf("expected '[' to start list")
	}

	end := -1
	inSingle := false
	inDouble := false
	escaped := false
	for i := 1; i < len(s); i++ {
		ch := s[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ']':
			end = i
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return nil, fmt.Errorf("unterminated inline list")
	}
	trailing := strings.TrimSpace(s[end+1:])
	if trailing != "" && !strings.HasPrefix(trailing, "#") {
		return nil, fmt.Errorf("unexpected trailing characters %q after inline list", trailing)
	}

	inner := strings.TrimSpace(s[1:end])
	if inner == "" {
		return nil, nil
	}

	var parts []string
	start := 0
	inSingle = false
	inDouble = false
	escaped = false
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(inner) && inner[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ',':
			parts = append(parts, inner[start:i])
			start = i + 1
		}
	}
	parts = append(parts, inner[start:])

	items := make([]string, 0, len(parts))
	for _, part := range parts {
		val, err := parseYAMLScalar(part)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(val) == "" {
			return nil, fmt.Errorf("empty list element")
		}
		items = append(items, val)
	}
	return items, nil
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

const defaultAgentConfigPath = "/etc/apis-agent/config.yaml"

// resolveAgentConfigPath resolves the effective config.yaml path while gating
// APIS_AGENT_CONFIG behind allowEnvOverride. When allowEnvOverride is false,
// APIS_AGENT_CONFIG is ignored and recorded in report.Ignored if non-empty.
// When allowEnvOverride is true, APIS_AGENT_CONFIG takes effect only if -config
// was not explicitly specified on the command line.
func resolveAgentConfigPath(cliConfigPath string, configFlagExplicit bool, allowEnvOverride bool) (string, envOverrideReport) {
	var report envOverrideReport
	resolved := strings.TrimSpace(cliConfigPath)
	if resolved == "" {
		resolved = defaultAgentConfigPath
	}

	if v := strings.TrimSpace(os.Getenv("APIS_AGENT_CONFIG")); v != "" {
		if !allowEnvOverride {
			report.Ignored = append(report.Ignored, "config_path(APIS_AGENT_CONFIG)")
		} else if !configFlagExplicit {
			resolved = v
			report.Applied = append(report.Applied, "config_path(APIS_AGENT_CONFIG)")
		}
	}
	return resolved, report
}

func applyAgentEnvOverrides(cfg *AgentConfig, allowSensitive bool) envOverrideReport {
	var report envOverrideReport

	sensitiveOverrides := []struct {
		envKey string
		field  string
		target *string
	}{
		{envKey: "APIS_SERVER_URL", field: "server.url", target: &cfg.Server.URL},
		{envKey: "APIS_SERVER_ADDR", field: "server.addr", target: &cfg.Server.Addr},
		{envKey: "APIS_CA_FILE", field: "tls.ca_file", target: &cfg.TLS.CAFile},
		{envKey: "APIS_RELAY_VIA_ADDR", field: "relay_via.addr", target: &cfg.RelayVia.Addr},
	}

	for _, ov := range sensitiveOverrides {
		v := strings.TrimSpace(os.Getenv(ov.envKey))
		if v == "" {
			continue
		}
		label := fmt.Sprintf("%s(%s)", ov.field, ov.envKey)
		if allowSensitive {
			*ov.target = v
			report.Applied = append(report.Applied, label)
		} else {
			report.Ignored = append(report.Ignored, label)
		}
	}

	if v := strings.TrimSpace(os.Getenv("APIS_INTERNAL_IP")); v != "" {
		cfg.Agent.InternalIP = v
	}
	return report
}
