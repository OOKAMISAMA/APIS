package notify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

// Standard webhook headers emitted on generic_webhook deliveries.
const (
	HeaderEvent     = "X-APIS-Event"
	HeaderDelivery  = "X-APIS-Delivery"
	HeaderTimestamp = "X-APIS-Timestamp"
	HeaderSignature = "X-APIS-Signature"
)

// RenderedRequest contains the fully rendered outbound HTTP request and any
// secret strings that must be scrubbed from logs/errors.
type RenderedRequest struct {
	Method        string
	URL           string
	Headers       http.Header
	Body          []byte
	RedactSecrets []string
}

// ComputeWebhookSignature computes the generic_webhook HMAC-SHA256 signature header value:
// "sha256=" + hex(HMAC-SHA256(secret, timestamp + "." + body)).
func ComputeWebhookSignature(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyWebhookSignature verifies an X-APIS-Signature header in constant time.
func VerifyWebhookSignature(secret, timestamp string, body []byte, signatureHeader string) bool {
	if secret == "" || timestamp == "" || signatureHeader == "" {
		return false
	}
	expected := ComputeWebhookSignature(secret, timestamp, body)
	return hmac.Equal([]byte(expected), []byte(strings.TrimSpace(signatureHeader)))
}

// ComputeFeishuSignature computes the Feishu custom bot webhook signature:
// base64(HMAC-SHA256(key = timestamp + "\n" + secret, msg = "")).
func ComputeFeishuSignature(secret, timestamp string) string {
	stringToSign := timestamp + "\n" + secret
	mac := hmac.New(sha256.New, []byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// ComputeDingTalkSignature computes the DingTalk robot webhook signature:
// base64(HMAC-SHA256(key = secret, msg = timestampMs + "\n" + secret)).
func ComputeDingTalkSignature(secret string, timestampMS int64) string {
	stringToSign := fmt.Sprintf("%d\n%s", timestampMS, secret)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// RenderTemplate builds a channel-specific HTTP POST request using pure Go stdlib
// templates for one of the 5 built-in channels (generic_webhook, bark, feishu,
// dingtalk, telegram).
func RenderTemplate(
	ch *store.NotificationChannel,
	target string,
	secret string,
	ev Event,
	deliveryID string,
	now time.Time,
) (*RenderedRequest, error) {
	if ch == nil {
		return nil, fmt.Errorf("render template: nil channel: %w", ErrInvalidChannelConfig)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	ev = normalizeEvent(ev, now)
	target = strings.TrimSpace(target)
	secret = strings.TrimSpace(secret)

	secrets := make([]string, 0, 8)
	if secret != "" {
		secrets = append(secrets, secret)
	}
	secrets = append(secrets, collectURLSecrets(target)...)

	extra, err := ParseChannelExtraConfig(ch.ExtraConfigJSON)
	if err != nil {
		return nil, err
	}

	switch ch.ChannelType {
	case store.NotificationChannelGenericWebhook:
		return renderGenericWebhook(target, secret, ev, deliveryID, now, secrets)
	case store.NotificationChannelBark:
		return renderBark(target, extra, ev, secrets)
	case store.NotificationChannelFeishu:
		return renderFeishu(target, secret, ev, now, secrets)
	case store.NotificationChannelDingTalk:
		return renderDingTalk(target, secret, ev, now, secrets)
	case store.NotificationChannelTelegram:
		return renderTelegram(target, extra, ev, secrets)
	default:
		return nil, fmt.Errorf("render template %q: %w", ch.ChannelType, ErrUnsupportedChannelType)
	}
}

func normalizeEvent(ev Event, now time.Time) Event {
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = now
	}
	switch ev.EventType {
	case EventExternalApprovalPending:
		if ev.ExternalApproval != nil {
			cp := *ev.ExternalApproval
			cp.CommandPreview = truncateRunes(RedactText(cp.CommandPreview), MaxCommandPreviewRunes)
			cp.ApprovalURL = SanitizeDeepLink(cp.ApprovalURL)
			ev.ExternalApproval = &cp
			if ev.EntityID == "" {
				ev.EntityID = cp.ExecID
			}
			if ev.DeepLink == "" {
				ev.DeepLink = cp.ApprovalURL
			}
			if ev.Severity == "" {
				ev.Severity = "warning"
			}
			if ev.Title == "" {
				node := cp.NodeName
				if node == "" {
					node = cp.NodeID
				}
				ev.Title = fmt.Sprintf("[APIS 待审批] %s 请求变更节点 %s", fallbackStr(cp.ActorLabel, "External Agent"), node)
			}
			if ev.Summary == "" {
				ev.Summary = fmt.Sprintf("命令: %s\n规则: %s", cp.CommandPreview, fallbackStr(cp.GuardRule, "L2"))
			}
		}
	case EventCronTriageAlert:
		if ev.CronTriageAlert != nil {
			cp := *ev.CronTriageAlert
			cp.SummaryPreview = truncateRunes(cp.SummaryPreview, MaxSummaryPreviewRunes)
			cp.HandoffURL = SanitizeDeepLink(cp.HandoffURL)
			cp.TriageURL = SanitizeDeepLink(cp.TriageURL)
			ev.CronTriageAlert = &cp
			if ev.EntityID == "" {
				if cp.TriageID != "" {
					ev.EntityID = cp.TriageID
				} else {
					ev.EntityID = cp.CronJobID
				}
			}
			if ev.DeepLink == "" {
				if cp.HandoffURL != "" {
					ev.DeepLink = cp.HandoffURL
				} else {
					ev.DeepLink = cp.TriageURL
				}
			}
			if ev.Severity == "" {
				ev.Severity = fallbackStr(cp.Severity, "warning")
			}
			if ev.Title == "" {
				if cp.CircuitBreakerPaused {
					ev.Title = fmt.Sprintf("[APIS 巡检熔断] %s 已自动暂停", fallbackStr(cp.CronJobName, cp.CronJobID))
				} else {
					ev.Title = fmt.Sprintf("[APIS 巡检告警/%s] %s", strings.ToUpper(ev.Severity), fallbackStr(cp.CronJobName, cp.CronJobID))
				}
			}
			if ev.Summary == "" {
				var lines []string
				if len(cp.NodeNames) > 0 {
					lines = append(lines, "节点: "+strings.Join(cp.NodeNames, ", "))
				}
				if cp.Reason != "" {
					lines = append(lines, "原因: "+cp.Reason)
				}
				if cp.SummaryPreview != "" {
					lines = append(lines, cp.SummaryPreview)
				}
				ev.Summary = strings.Join(lines, "\n")
			}
		}
	case EventNodeStatusAlert:
		if ev.NodeStatusAlert != nil {
			cp := *ev.NodeStatusAlert
			cp.NodesURL = SanitizeDeepLink(cp.NodesURL)
			ev.NodeStatusAlert = &cp
			if ev.EntityID == "" {
				ev.EntityID = cp.NodeID
			}
			if ev.DeepLink == "" {
				ev.DeepLink = cp.NodesURL
			}
			if ev.Severity == "" {
				if cp.NewStatus == string(store.NodeStatusOnline) {
					ev.Severity = "info"
				} else {
					ev.Severity = "critical"
				}
			}
			if ev.Title == "" {
				node := fallbackStr(cp.NodeName, cp.NodeID)
				ev.Title = fmt.Sprintf("[APIS 节点状态] %s: %s -> %s", node, cp.OldStatus, cp.NewStatus)
			}
			if ev.Summary == "" {
				var lines []string
				lines = append(lines, fmt.Sprintf("节点 %s 状态由 %s 变为 %s", fallbackStr(cp.NodeName, cp.NodeID), cp.OldStatus, cp.NewStatus))
				if cp.ViaRelayNodeID != "" {
					lines = append(lines, "中继节点: "+cp.ViaRelayNodeID)
				}
				if cp.Reason != "" {
					lines = append(lines, "原因: "+cp.Reason)
				}
				ev.Summary = strings.Join(lines, "\n")
			}
		}
	case EventTestPing:
		if ev.Title == "" {
			ev.Title = "[APIS] 通知渠道连通性测试"
		}
		if ev.Summary == "" {
			ev.Summary = "这是一条来自 APIS 事件通知总线的测试消息。"
		}
		if ev.Severity == "" {
			ev.Severity = "info"
		}
	}
	ev.DeepLink = SanitizeDeepLink(ev.DeepLink)
	if ev.Title == "" {
		ev.Title = "[APIS] " + ev.EventType
	}
	if ev.Severity == "" {
		ev.Severity = "info"
	}
	return ev
}

func renderGenericWebhook(
	target, secret string,
	ev Event,
	deliveryID string,
	now time.Time,
	secrets []string,
) (*RenderedRequest, error) {
	if err := validateHTTPTargetURL(target); err != nil {
		return nil, err
	}

	var payload any
	switch ev.EventType {
	case EventExternalApprovalPending:
		payload = ev.ExternalApproval
	case EventCronTriageAlert:
		payload = ev.CronTriageAlert
	case EventNodeStatusAlert:
		payload = ev.NodeStatusAlert
	default:
		payload = map[string]any{"message": ev.Summary}
	}

	envelope := map[string]any{
		"delivery_id": deliveryID,
		"event_type":  ev.EventType,
		"entity_id":   ev.EntityID,
		"timestamp":   now.Format(time.RFC3339),
		"severity":    ev.Severity,
		"title":       ev.Title,
		"summary":     ev.Summary,
		"payload":     payload,
	}
	if ev.DeepLink != "" {
		envelope["url"] = ev.DeepLink
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return nil, fmt.Errorf("marshal generic webhook payload: %w", err)
	}

	tsSec := strconv.FormatInt(now.Unix(), 10)
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json; charset=utf-8")
	headers.Set(HeaderEvent, ev.EventType)
	headers.Set(HeaderDelivery, deliveryID)
	headers.Set(HeaderTimestamp, tsSec)
	if secret != "" {
		headers.Set(HeaderSignature, ComputeWebhookSignature(secret, tsSec, body))
	}

	return &RenderedRequest{
		Method:        http.MethodPost,
		URL:           target,
		Headers:       headers,
		Body:          body,
		RedactSecrets: secrets,
	}, nil
}

func renderBark(
	target string,
	extra ChannelExtraConfig,
	ev Event,
	secrets []string,
) (*RenderedRequest, error) {
	if err := validateHTTPTargetURL(target); err != nil {
		return nil, err
	}
	group := extra.Group
	if group == "" {
		group = "APIS"
	}
	level := "active"
	if ev.Severity == "critical" || ev.EventType == EventExternalApprovalPending {
		level = "timeSensitive"
	}

	payload := map[string]any{
		"title": ev.Title,
		"body":  fallbackStr(ev.Summary, ev.Title),
		"group": group,
		"level": level,
	}
	if ev.DeepLink != "" {
		payload["url"] = ev.DeepLink
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal bark payload: %w", err)
	}

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json; charset=utf-8")
	return &RenderedRequest{
		Method:        http.MethodPost,
		URL:           target,
		Headers:       headers,
		Body:          body,
		RedactSecrets: secrets,
	}, nil
}

func renderFeishu(
	target, secret string,
	ev Event,
	now time.Time,
	secrets []string,
) (*RenderedRequest, error) {
	if err := validateHTTPTargetURL(target); err != nil {
		return nil, err
	}

	headerColor := "blue"
	switch ev.Severity {
	case "critical":
		headerColor = "red"
	case "warning":
		headerColor = "orange"
	}

	mdContent := fallbackStr(ev.Summary, ev.Title)
	if ev.DeepLink != "" {
		mdContent += fmt.Sprintf("\n\n[在 APIS 中查看详情](%s)", ev.DeepLink)
	}
	if ev.CronTriageAlert != nil && ev.CronTriageAlert.TriageURL != "" && ev.CronTriageAlert.TriageURL != ev.DeepLink {
		mdContent += fmt.Sprintf(" | [排障轨迹](%s)", ev.CronTriageAlert.TriageURL)
	}

	payload := map[string]any{
		"msg_type": "interactive",
		"card": map[string]any{
			"header": map[string]any{
				"template": headerColor,
				"title": map[string]any{
					"tag":     "plain_text",
					"content": ev.Title,
				},
			},
			"elements": []any{
				map[string]any{
					"tag":     "markdown",
					"content": mdContent,
				},
			},
		},
	}

	if secret != "" {
		tsSec := strconv.FormatInt(now.Unix(), 10)
		sign := ComputeFeishuSignature(secret, tsSec)
		payload["timestamp"] = tsSec
		payload["sign"] = sign
		secrets = append(secrets, sign)
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal feishu payload: %w", err)
	}
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json; charset=utf-8")
	return &RenderedRequest{
		Method:        http.MethodPost,
		URL:           target,
		Headers:       headers,
		Body:          body,
		RedactSecrets: secrets,
	}, nil
}

func renderDingTalk(
	target, secret string,
	ev Event,
	now time.Time,
	secrets []string,
) (*RenderedRequest, error) {
	if err := validateHTTPTargetURL(target); err != nil {
		return nil, err
	}
	finalURL := target
	if secret != "" {
		u, err := url.Parse(target)
		if err != nil {
			return nil, fmt.Errorf("parse dingtalk target url: %w", ErrInvalidTargetURL)
		}
		tsMS := now.UnixMilli()
		sign := ComputeDingTalkSignature(secret, tsMS)
		q := u.Query()
		q.Set("timestamp", strconv.FormatInt(tsMS, 10))
		q.Set("sign", sign)
		u.RawQuery = q.Encode()
		finalURL = u.String()
		// Signing string and URL-encoded signature must never leak into logs or error messages.
		secrets = append(secrets, sign, url.QueryEscape(sign), finalURL)
	}

	var md strings.Builder
	md.WriteString("### ")
	md.WriteString(ev.Title)
	md.WriteString("\n\n")
	if ev.Summary != "" {
		md.WriteString(ev.Summary)
		md.WriteString("\n\n")
	}
	if ev.DeepLink != "" {
		md.WriteString(fmt.Sprintf("[在 APIS 中查看详情](%s)", ev.DeepLink))
	}

	payload := map[string]any{
		"msgtype": "markdown",
		"markdown": map[string]any{
			"title": ev.Title,
			"text":  md.String(),
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal dingtalk payload: %w", err)
	}
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json; charset=utf-8")
	return &RenderedRequest{
		Method:        http.MethodPost,
		URL:           finalURL,
		Headers:       headers,
		Body:          body,
		RedactSecrets: secrets,
	}, nil
}

func renderTelegram(
	target string,
	extra ChannelExtraConfig,
	ev Event,
	secrets []string,
) (*RenderedRequest, error) {
	if extra.ChatID == "" {
		return nil, fmt.Errorf("telegram channel missing chat_id: %w", ErrInvalidChannelConfig)
	}

	var endpoint string
	if strings.Contains(target, "://") {
		if err := validateHTTPTargetURL(target); err != nil {
			return nil, err
		}
		trimmed := strings.TrimRight(target, "/")
		if strings.HasSuffix(strings.ToLower(trimmed), "/sendmessage") {
			endpoint = trimmed
		} else {
			endpoint = trimmed + "/sendMessage"
		}
	} else {
		token := strings.TrimSpace(target)
		if token == "" || strings.ContainsAny(token, " \t\r\n") {
			return nil, fmt.Errorf("invalid telegram bot token: %w", ErrInvalidTargetURL)
		}
		secrets = append(secrets, token)
		endpoint = fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", token)
	}
	secrets = append(secrets, endpoint)

	var text strings.Builder
	text.WriteString("<b>")
	text.WriteString(html.EscapeString(ev.Title))
	text.WriteString("</b>")
	if ev.Summary != "" {
		text.WriteString("\n")
		text.WriteString(html.EscapeString(ev.Summary))
	}
	if ev.DeepLink != "" {
		escapedLink := html.EscapeString(ev.DeepLink)
		text.WriteString(fmt.Sprintf("\n\n<a href=\"%s\">在 APIS 中查看详情</a>", escapedLink))
	}

	payload := map[string]any{
		"chat_id":                  extra.ChatID,
		"text":                     text.String(),
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal telegram payload: %w", err)
	}
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json; charset=utf-8")
	return &RenderedRequest{
		Method:        http.MethodPost,
		URL:           endpoint,
		Headers:       headers,
		Body:          body,
		RedactSecrets: secrets,
	}, nil
}

func fallbackStr(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}
