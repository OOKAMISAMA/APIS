package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// Supported notification event types.
const (
	EventExternalApprovalPending = "external_approval.pending"
	EventCronTriageAlert         = "cron_triage.alert"
	EventNodeStatusAlert         = "node.status_alert"
	EventTestPing                = "test.ping"
)

// Operational limits and defaults for the notification bus.
const (
	DefaultQueueCapacity                 = 256
	DefaultHTTPTimeout                   = 10 * time.Second
	MaxResponseBodyBytes                 = int64(4 * 1024) // 4 KiB
	DefaultDebounceSec                   = 300
	MinDebounceSec                       = 60
	MaxDebounceSec                       = 3600
	DefaultNodeOfflineNotifyGraceSeconds = 120
	MinNodeOfflineNotifyGraceSeconds     = 0
	MaxNodeOfflineNotifyGraceSeconds     = 1800
	MinSigningSecretBytes                = 8
	DefaultDeliveryRetention             = 14 * 24 * time.Hour
	DefaultDeliveryMaxRows               = 2000
	DefaultDeliveryGCInterval            = 1 * time.Hour
	MaxCommandPreviewRunes               = 240
	MaxSummaryPreviewRunes               = 500
	MaxErrorMessageBytes                 = 512
)

// DefaultRetryDelays defines the exponential backoff delays for up to 3 retries
// (2s -> 8s -> 20s) after an initial retryable failure.
var DefaultRetryDelays = []time.Duration{
	2 * time.Second,
	8 * time.Second,
	20 * time.Second,
}

// Sentinel errors returned by notification configuration validation and delivery.
var (
	ErrRedirectBlocked        = errors.New("notify: outbound redirect blocked by ssrf policy")
	ErrInvalidChannelConfig   = errors.New("notify: invalid notification channel configuration")
	ErrInvalidTargetURL       = errors.New("notify: invalid notification target url")
	ErrInvalidCIDR            = errors.New("notify: invalid allowed private cidr")
	ErrMissingEncryptor       = errors.New("notify: encryptor is required")
	ErrUnsupportedChannelType = errors.New("notify: unsupported channel type")
)

// AllEventTypes returns the canonical list of subscribable event types.
func AllEventTypes() []string {
	return []string{
		EventExternalApprovalPending,
		EventCronTriageAlert,
		EventNodeStatusAlert,
	}
}

// IsValidEventType reports whether eventType is one of the 3 subscribable event types.
func IsValidEventType(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case EventExternalApprovalPending, EventCronTriageAlert, EventNodeStatusAlert:
		return true
	default:
		return false
	}
}

// ChannelExtraConfig holds optional channel-type-specific metadata stored in
// notification_channels.extra_config_json.
type ChannelExtraConfig struct {
	ChatID string `json:"chat_id,omitempty"`
	Group  string `json:"group,omitempty"`
}

// ParseChannelExtraConfig decodes extra_config_json tolerantly.
func ParseChannelExtraConfig(raw string) (ChannelExtraConfig, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return ChannelExtraConfig{}, nil
	}
	var cfg ChannelExtraConfig
	if err := json.Unmarshal([]byte(trimmed), &cfg); err != nil {
		return ChannelExtraConfig{}, fmt.Errorf("parse extra_config_json: %w: %w", ErrInvalidChannelConfig, err)
	}
	cfg.ChatID = strings.TrimSpace(cfg.ChatID)
	cfg.Group = strings.TrimSpace(cfg.Group)
	return cfg, nil
}

// Permitted private/loopback/CGNAT/ULA containers for allowed_private_cidrs (L-01).
// Public space and overly broad wildcards (0.0.0.0/0, ::/0, < /8) are strictly rejected.
var (
	allowedPrivateV4Containers = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
	}
	allowedPrivateV6Containers = []netip.Prefix{
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("::1/128"),
	}
)

func isAllowedPrivateCIDRPrefix(prefix netip.Prefix) bool {
	prefix = prefix.Masked()
	if !prefix.IsValid() || prefix.Bits() < 8 {
		return false
	}
	if prefix.Addr().Is4() {
		for _, container := range allowedPrivateV4Containers {
			if container.Contains(prefix.Addr()) && prefix.Bits() >= container.Bits() {
				return true
			}
		}
		return false
	}
	if prefix.Addr().Is6() {
		for _, container := range allowedPrivateV6Containers {
			if container.Contains(prefix.Addr()) && prefix.Bits() >= container.Bits() {
				return true
			}
		}
		return false
	}
	return false
}

// ParseAllowedPrivateCIDRs parses a comma-separated list of private CIDRs strictly
// via netip.ParsePrefix. Bare IPs, hostnames, schemes, public ranges, and broad
// wildcards (0.0.0.0/0, ::/0, prefix < /8) are rejected so only explicit private,
// loopback, CGNAT, or IPv6 ULA CIDR blocks are permitted.
func ParseAllowedPrivateCIDRs(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			return nil, fmt.Errorf("cidr %q: %w", entry, ErrInvalidCIDR)
		}
		if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		prefix = prefix.Masked()
		if !isAllowedPrivateCIDRPrefix(prefix) {
			return nil, fmt.Errorf("cidr %q must be a private/loopback/CGNAT/ULA prefix with mask >= /8: %w", entry, ErrInvalidCIDR)
		}
		out = append(out, prefix.String())
	}
	return out, nil
}

// ValidateChannelConfig validates channel type, target, extra config, and CIDR allowlist
// before encrypting and persisting a notification channel.
func ValidateChannelConfig(
	channelType store.NotificationChannelType,
	target string,
	extraJSON string,
	allowedCIDRs string,
) error {
	if !channelType.IsValid() {
		return fmt.Errorf("channel type %q: %w", channelType, ErrUnsupportedChannelType)
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return fmt.Errorf("empty target: %w", ErrInvalidTargetURL)
	}
	if _, err := ParseAllowedPrivateCIDRs(allowedCIDRs); err != nil {
		return err
	}
	extra, err := ParseChannelExtraConfig(extraJSON)
	if err != nil {
		return err
	}

	switch channelType {
	case store.NotificationChannelTelegram:
		if extra.ChatID == "" {
			return fmt.Errorf("telegram channel requires extra_config_json.chat_id: %w", ErrInvalidChannelConfig)
		}
		if strings.Contains(target, "://") {
			if err := validateHTTPTargetURL(target); err != nil {
				return err
			}
		} else if strings.ContainsAny(target, " \t\r\n") {
			return fmt.Errorf("telegram bot token contains whitespace: %w", ErrInvalidTargetURL)
		}
	default:
		if err := validateHTTPTargetURL(target); err != nil {
			return err
		}
	}
	return nil
}

func validateHTTPTargetURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("parse target url: %w", ErrInvalidTargetURL)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("target url scheme %q must be http or https: %w", u.Scheme, ErrInvalidTargetURL)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return fmt.Errorf("target url missing host: %w", ErrInvalidTargetURL)
	}
	if u.User != nil {
		return fmt.Errorf("target url userinfo is not allowed: %w", ErrInvalidTargetURL)
	}
	return nil
}

// ExternalApprovalPayload holds fields for external_approval.pending events.
type ExternalApprovalPayload struct {
	ExecID         string    `json:"exec_id"`
	ActorLabel     string    `json:"actor_label"`
	NodeID         string    `json:"node_id"`
	NodeName       string    `json:"node_name"`
	CommandPreview string    `json:"command_preview"`
	GuardRule      string    `json:"guard_rule,omitempty"`
	ExpiresAt      time.Time `json:"expires_at,omitempty"`
	ApprovalURL    string    `json:"approval_url,omitempty"`
}

// CronTriageAlertPayload holds fields for cron_triage.alert events.
type CronTriageAlertPayload struct {
	TriageID             string   `json:"triage_id"`
	CronJobID            string   `json:"cron_job_id"`
	CronJobName          string   `json:"cron_job_name"`
	Severity             string   `json:"severity"`
	NodeNames            []string `json:"node_names,omitempty"`
	SummaryPreview       string   `json:"summary_preview"`
	HandoffURL           string   `json:"handoff_url,omitempty"`
	TriageURL            string   `json:"triage_url,omitempty"`
	CircuitBreakerPaused bool     `json:"circuit_breaker_paused,omitempty"`
	Reason               string   `json:"reason,omitempty"`
}

// NodeStatusAlertPayload holds fields for node.status_alert events.
type NodeStatusAlertPayload struct {
	NodeID         string `json:"node_id"`
	NodeName       string `json:"node_name"`
	OldStatus      string `json:"old_status"`
	NewStatus      string `json:"new_status"`
	ViaRelayNodeID string `json:"via_relay_node_id,omitempty"`
	Reason         string `json:"reason,omitempty"`
	NodesURL       string `json:"nodes_url,omitempty"`
}

// Event is the internal envelope enqueued onto Dispatcher's bounded channel.
type Event struct {
	EventType        string
	EntityID         string
	OccurredAt       time.Time
	Title            string
	Summary          string
	Severity         string
	DeepLink         string
	ExternalApproval *ExternalApprovalPayload
	CronTriageAlert  *CronTriageAlertPayload
	NodeStatusAlert  *NodeStatusAlertPayload
}

// DeliveryResult summarizes the sanitized outcome of a channel delivery or synchronous test send.
type DeliveryResult struct {
	DeliveryID   string                           `json:"delivery_id"`
	ChannelID    string                           `json:"channel_id"`
	ChannelName  string                           `json:"channel_name"`
	Status       store.NotificationDeliveryStatus `json:"status"`
	Attempts     int                              `json:"attempts"`
	HTTPStatus   int                              `json:"http_status"`
	ErrorMessage string                           `json:"error_message,omitempty"`
	DurationMS   int64                            `json:"duration_ms"`
}

// ValidateNodeOfflineNotifyGraceSeconds validates the global node offline
// notification grace period in seconds (0..1800).
func ValidateNodeOfflineNotifyGraceSeconds(sec int) error {
	if sec < MinNodeOfflineNotifyGraceSeconds || sec > MaxNodeOfflineNotifyGraceSeconds {
		return fmt.Errorf("node_offline_notify_grace_seconds must be between %d and %d",
			MinNodeOfflineNotifyGraceSeconds, MaxNodeOfflineNotifyGraceSeconds)
	}
	return nil
}

// LoadNodeOfflineNotifyGraceSeconds reads `node_offline_notify_grace_seconds`
// from st, defaulting to DefaultNodeOfflineNotifyGraceSeconds (120) when unset
// or malformed. Note that 0 is a valid explicit configuration (immediate alert).
func LoadNodeOfflineNotifyGraceSeconds(ctx context.Context, st store.Store) int {
	if st == nil || st.Settings() == nil {
		return DefaultNodeOfflineNotifyGraceSeconds
	}
	setting, err := st.Settings().Get(ctx, store.SettingKeyNodeOfflineNotifyGraceSeconds)
	if err != nil {
		return DefaultNodeOfflineNotifyGraceSeconds
	}
	raw := strings.TrimSpace(setting.ValueJSON)
	if raw == "" || raw == "null" {
		return DefaultNodeOfflineNotifyGraceSeconds
	}
	var parsed int
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return DefaultNodeOfflineNotifyGraceSeconds
	}
	if err := ValidateNodeOfflineNotifyGraceSeconds(parsed); err != nil {
		return DefaultNodeOfflineNotifyGraceSeconds
	}
	return parsed
}

// SanitizeDeepLink validates that a notification deep link is an absolute
// http:// or https:// URL containing a valid host and no control characters or
// whitespace. Relative paths or disallowed schemes (e.g. javascript:, data:)
// return "" so templates degrade cleanly to plain text.
func SanitizeDeepLink(raw string) string {
	if raw == "" || !utf8.ValidString(raw) {
		return ""
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f || unicode.IsControl(r) {
			return ""
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return ""
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return ""
	}
	return raw
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}
