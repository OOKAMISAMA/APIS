package notify

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/redact"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	redactedToken      = "[REDACTED]"
	redactedInvalidURL = "[REDACTED_INVALID_URL]"
)

var (
	reTelegramBotPath  = regexp.MustCompile(`/bot[0-9]+:[A-Za-z0-9_-]+`)
	reTelegramRawToken = regexp.MustCompile(`\b[0-9]{6,}:[A-Za-z0-9_-]{16,}\b`)
	reFeishuHookPath   = regexp.MustCompile(`/open-apis/bot/v2/hook/[^/\s"'?]+`)
	reQuerySecret      = regexp.MustCompile(`(?i)\b(access_token|token|secret|signature|sign|sig|api_key|apikey|key|password|auth)=[^&\s"'<>]+`)
	reEmbeddedURL      = regexp.MustCompile(`https?://[^\s"'<>]+`)
)

// MaskTarget produces a display-safe, credential-free preview of a channel target
// suitable for storing in notification_channels.target_masked and returning in list APIs.
func MaskTarget(channelType store.NotificationChannelType, target string) string {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return ""
	}

	if channelType == store.NotificationChannelTelegram {
		if !strings.Contains(trimmed, "://") {
			return "telegram://bot***"
		}
		u, err := url.Parse(trimmed)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return "telegram://bot***"
		}
		return fmt.Sprintf("%s://%s/bot***", strings.ToLower(u.Scheme), u.Host)
	}

	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "***"
	}

	scheme := strings.ToLower(u.Scheme)
	host := u.Host

	switch channelType {
	case store.NotificationChannelBark:
		return fmt.Sprintf("%s://%s/***", scheme, host)
	case store.NotificationChannelFeishu:
		if strings.HasPrefix(u.Path, "/open-apis/bot/v2/hook/") {
			return fmt.Sprintf("%s://%s/open-apis/bot/v2/hook/***", scheme, host)
		}
		return fmt.Sprintf("%s://%s/***", scheme, host)
	case store.NotificationChannelDingTalk:
		if strings.HasPrefix(u.Path, "/robot/send") {
			return fmt.Sprintf("%s://%s/robot/send?access_token=***", scheme, host)
		}
		return fmt.Sprintf("%s://%s/***", scheme, host)
	default:
		if u.Path != "" && u.Path != "/" || u.RawQuery != "" {
			return fmt.Sprintf("%s://%s/***", scheme, host)
		}
		return fmt.Sprintf("%s://%s", scheme, host)
	}
}

// MaskURL strips userinfo, query parameters, fragments, and sensitive path tokens
// from any arbitrary URL string for safe inclusion in logs and error messages.
func MaskURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return redactedInvalidURL
	}

	scheme := strings.ToLower(u.Scheme)
	host := u.Host
	path := u.Path

	switch {
	case reTelegramBotPath.MatchString(path):
		return fmt.Sprintf("%s://%s/bot%s", scheme, host, redactedToken)
	case reFeishuHookPath.MatchString(path):
		return fmt.Sprintf("%s://%s/open-apis/bot/v2/hook/%s", scheme, host, redactedToken)
	case strings.HasPrefix(path, "/robot/send"):
		return fmt.Sprintf("%s://%s/robot/send", scheme, host)
	case path != "" && path != "/":
		return fmt.Sprintf("%s://%s/%s", scheme, host, redactedToken)
	default:
		return fmt.Sprintf("%s://%s", scheme, host)
	}
}

// RedactError converts an error (including *url.Error returned by http.Client.Do)
// into a redacted, UTF-8-truncated string guaranteed not to leak URL tokens,
// Bark keys, Telegram bot tokens, DingTalk signatures, or signing secrets.
func RedactError(err error, secrets ...string) string {
	if err == nil {
		return ""
	}

	var raw string
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr != nil {
		inner := ""
		if urlErr.Err != nil {
			inner = RedactError(urlErr.Err, secrets...)
		}
		safeURL := MaskURL(urlErr.URL)
		if urlErr.Op != "" && safeURL != "" {
			raw = fmt.Sprintf("%s %q: %s", urlErr.Op, safeURL, inner)
		} else if inner != "" {
			raw = inner
		} else {
			raw = fmt.Sprintf("%s %q", urlErr.Op, safeURL)
		}
	} else {
		raw = err.Error()
	}

	return netguard.TruncateUTF8(RedactText(raw, secrets...), MaxErrorMessageBytes)
}

// RedactText scrubs explicit secrets, embedded URLs, query credentials, Telegram bot
// tokens, Feishu hook tokens, Bearer/JWT/API keys, and APIS v1: ciphertexts from text.
func RedactText(input string, secrets ...string) string {
	if input == "" {
		return ""
	}

	out := input

	// 1. Replace explicit secret literals (plus URL-escaped forms), longest first.
	candidates := expandSecretCandidates(secrets)
	for _, s := range candidates {
		out = strings.ReplaceAll(out, s, redactedToken)
	}

	// 2. Scrub any embedded URLs (strips userinfo/query/fragment & masks path tokens).
	out = reEmbeddedURL.ReplaceAllStringFunc(out, func(match string) string {
		// Preserve common trailing punctuation outside the URL.
		trimmed := strings.TrimRight(match, ".,;:)]}")
		suffix := match[len(trimmed):]
		return MaskURL(trimmed) + suffix
	})

	// 3. Apply regex scrubbers for non-URL secret formats.
	out = reTelegramBotPath.ReplaceAllString(out, "/bot"+redactedToken)
	out = reFeishuHookPath.ReplaceAllString(out, "/open-apis/bot/v2/hook/"+redactedToken)
	out = reTelegramRawToken.ReplaceAllString(out, redactedToken)
	out = reQuerySecret.ReplaceAllString(out, "${1}="+redactedToken)

	// 4. Delegate Bearer/Basic/JWT/API-key/PEM/URI/KV/v1:-ciphertext scrubbing to shared redact kernel.
	out = redact.RedactSecrets(out)

	return out
}

func expandSecretCandidates(secrets []string) []string {
	if len(secrets) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(secrets)*3)
	out := make([]string, 0, len(secrets)*3)
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}

	for _, raw := range secrets {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		add(raw)
		add(url.QueryEscape(raw))
		add(url.PathEscape(raw))
	}

	sort.Slice(out, func(i, j int) bool {
		return len(out[i]) > len(out[j])
	})
	return out
}

// collectURLSecrets extracts sensitive components (full URL, path segments, query values)
// from a target URL so RedactError/RedactText always scrub them even if echoed by upstream.
func collectURLSecrets(rawURL string) []string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil
	}
	out := []string{trimmed}
	u, err := url.Parse(trimmed)
	if err != nil {
		return out
	}
	if u.RawQuery != "" {
		out = append(out, u.RawQuery)
		for k, vals := range u.Query() {
			sensitiveKey := isSensitiveQueryKey(k)
			for _, v := range vals {
				trimmedVal := strings.TrimSpace(v)
				if trimmedVal == "" {
					continue
				}
				if sensitiveKey || len(trimmedVal) >= 4 {
					out = append(out, trimmedVal)
				}
			}
		}
	}
	for _, seg := range strings.Split(u.Path, "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if strings.HasPrefix(seg, "bot") && strings.Contains(seg, ":") {
			out = append(out, seg, strings.TrimPrefix(seg, "bot"))
			continue
		}
		// Skip static well-known path segments; add potential token/key segments.
		switch strings.ToLower(seg) {
		case "open-apis", "bot", "v2", "hook", "robot", "send", "sendmessage", "push", "webhook", "webhooks", "api", "v1":
			continue
		default:
			if len(seg) >= 3 {
				out = append(out, seg)
			}
		}
	}
	return out
}

func isSensitiveQueryKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "token", "access_token", "secret", "sign", "signature", "sig", "key", "api_key", "apikey", "password", "auth":
		return true
	default:
		return false
	}
}
