package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OOKAMISAMA/APIS/internal/server/ai/netguard"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/notify"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	maxNotificationBodyBytes     = 64 * 1024
	maxNotificationNameRunes     = 80
	defaultDeliveryListLimit     = 50
	maxDeliveryListLimit         = 200
	maxDeliveryListOffset        = 10000
	notifyHookLookupTimeout      = 500 * time.Millisecond

	errCodeNotificationNotFound       = "NOTIFICATION_CHANNEL_NOT_FOUND"
	errCodeNotificationInvalidInput   = "NOTIFICATION_INVALID_INPUT"
	errCodeNotificationSSRFBlocked    = "NOTIFICATION_SSRF_BLOCKED"
	errCodeNotificationUnavailable    = "NOTIFICATION_DISPATCHER_UNAVAILABLE"
	errCodeNotificationEncryptorError = "NOTIFICATION_ENCRYPTOR_UNAVAILABLE"
)

// NotificationChannelDTO is the credential-free Web Admin representation of a
// notification channel. Encrypted blobs and plaintext URLs/tokens/secrets are
// strictly omitted.
type NotificationChannelDTO struct {
	ID                  string                        `json:"id"`
	Name                string                        `json:"name"`
	ChannelType         store.NotificationChannelType `json:"channel_type"`
	TargetMasked        string                        `json:"target_masked"`
	HasSecret           bool                          `json:"has_secret"`
	ExtraConfig         notify.ChannelExtraConfig     `json:"extra_config"`
	Events              []string                      `json:"events"`
	AllowedPrivateCIDRs string                        `json:"allowed_private_cidrs"`
	DebounceSec         int                           `json:"debounce_sec"`
	Enabled             bool                          `json:"enabled"`
	LastDeliveryStatus  string                        `json:"last_delivery_status,omitempty"`
	LastDeliveryAt      *time.Time                    `json:"last_delivery_at,omitempty"`
	LastDeliveryError   string                        `json:"last_delivery_error,omitempty"`
	CreatedAt           time.Time                     `json:"created_at"`
	UpdatedAt           time.Time                     `json:"updated_at"`
}

// NotificationChannelListResponse is returned by GET /api/v1/notifications/channels.
type NotificationChannelListResponse struct {
	Items      []NotificationChannelDTO `json:"items"`
	EventTypes []string                 `json:"event_types"`
	ServerTime time.Time                `json:"server_time"`
}

// NotificationDeliveryDTO is the sanitized delivery audit row returned by
// GET /api/v1/notifications/deliveries.
type NotificationDeliveryDTO struct {
	ID           string                           `json:"id"`
	ChannelID    string                           `json:"channel_id"`
	ChannelName  string                           `json:"channel_name"`
	EventType    string                           `json:"event_type"`
	EntityID     string                           `json:"entity_id,omitempty"`
	Status       store.NotificationDeliveryStatus `json:"status"`
	Attempts     int                              `json:"attempts"`
	HTTPStatus   int                              `json:"http_status"`
	ErrorMessage string                           `json:"error_message,omitempty"`
	DurationMS   int64                            `json:"duration_ms"`
	CreatedAt    time.Time                        `json:"created_at"`
}

// NotificationDeliveryListResponse is returned by GET /api/v1/notifications/deliveries.
type NotificationDeliveryListResponse struct {
	Items      []NotificationDeliveryDTO `json:"items"`
	Total      int                       `json:"total"`
	Limit      int                       `json:"limit"`
	Offset     int                       `json:"offset"`
	ServerTime time.Time                 `json:"server_time"`
}

type createNotificationChannelRequest struct {
	Name                string                        `json:"name"`
	ChannelType         store.NotificationChannelType `json:"channel_type"`
	Target              string                        `json:"target"`
	Secret              string                        `json:"secret,omitempty"`
	ExtraConfig         *notify.ChannelExtraConfig    `json:"extra_config,omitempty"`
	Events              []string                      `json:"events,omitempty"`
	AllowedPrivateCIDRs string                        `json:"allowed_private_cidrs,omitempty"`
	DebounceSec         *int                          `json:"debounce_sec,omitempty"`
	Enabled             *bool                         `json:"enabled,omitempty"`
}

type updateNotificationChannelRequest struct {
	Name                string                        `json:"name"`
	ChannelType         store.NotificationChannelType `json:"channel_type"`
	Target              string                        `json:"target,omitempty"`
	Secret              string                        `json:"secret,omitempty"`
	ClearSecret         bool                          `json:"clear_secret,omitempty"`
	ExtraConfig         *notify.ChannelExtraConfig    `json:"extra_config,omitempty"`
	Events              *[]string                     `json:"events,omitempty"`
	AllowedPrivateCIDRs *string                       `json:"allowed_private_cidrs,omitempty"`
	DebounceSec         *int                          `json:"debounce_sec,omitempty"`
	Enabled             *bool                         `json:"enabled,omitempty"`
}

type setNotificationChannelEnabledRequest struct {
	Enabled *bool `json:"enabled"`
}

// NewConsoleBaseURLResolver returns an origin resolver dedicated to outbound
// notification deep links. It reads ONLY the persisted `console_url` setting
// and NEVER falls back to `agent_server_url`, environment variables, or HTTP
// request Host headers. When `console_url` is empty or unset, it returns "" so
// notification templates omit jump links cleanly.
func NewConsoleBaseURLResolver(st store.Store) func(ctx context.Context) string {
	return func(ctx context.Context) string {
		if ctx == nil {
			ctx = context.Background()
		}
		if st == nil {
			return ""
		}
		if saved, err := loadPersistedConsoleURL(ctx, st); err == nil && saved != "" {
			return saved
		}
		return ""
	}
}

// NewTrustedBaseURLResolver returns a reusable origin resolver that derives
// deep-link URLs exclusively from trusted server configuration (persisted
// agent_server_url setting -> env APIS_DEFAULT_SERVER_URL / APIS_DEFAULT_SERVER_ADDR)
// and NEVER trusts HTTP request Host headers.
func NewTrustedBaseURLResolver(st store.Store, regCfg RegisterConfig) func(ctx context.Context) string {
	return func(ctx context.Context) string {
		if ctx == nil {
			ctx = context.Background()
		}
		if st != nil {
			if saved, err := loadPersistedAgentServerURL(ctx, st); err == nil && saved != "" {
				return saved
			}
		}
		if envOrigin := deriveEnvDefaultAgentServerURL(
			regCfg.DefaultServerURL,
			regCfg.DefaultServerAddr,
		); envOrigin != "" {
			return envOrigin
		}
		return ""
	}
}

// NewExternalApprovalPendingNotifyHandler returns a non-blocking callback for
// execbus.Config.OnApprovalPending that emits external_approval.pending events
// to dispatcher with a redacted command preview and trusted approval_url.
func NewExternalApprovalPendingNotifyHandler(
	st store.Store,
	dispatcher *notify.Dispatcher,
) func(ctx context.Context, exec *store.ExternalExecution) {
	if dispatcher == nil {
		return nil
	}
	return func(ctx context.Context, exec *store.ExternalExecution) {
		if exec == nil || exec.Status != store.ExternalExecStatusPendingApproval {
			return
		}
		defer func() {
			if r := recover(); r != nil {
				slog.Error("panic recovered in external approval pending notify handler",
					"exec_id", exec.ID,
					"panic", r,
					"stack", string(debug.Stack()),
				)
			}
		}()

		base := context.Background()
		if ctx != nil {
			base = context.WithoutCancel(ctx)
		}
		lookupCtx, cancel := context.WithTimeout(base, notifyHookLookupTimeout)
		defer cancel()

		nodeName := exec.NodeID
		if st != nil && st.Nodes() != nil && strings.TrimSpace(exec.NodeID) != "" {
			if n, err := st.Nodes().GetByID(lookupCtx, exec.NodeID); err == nil && n != nil && strings.TrimSpace(n.Name) != "" {
				nodeName = strings.TrimSpace(n.Name)
			}
		}

		var expiresAt time.Time
		if exec.ApprovalExpiresAt != nil {
			expiresAt = exec.ApprovalExpiresAt.UTC()
		}

		dispatcher.EmitExternalApprovalPending(lookupCtx, notify.ExternalApprovalPayload{
			ExecID:         exec.ID,
			ActorLabel:     exec.ActorLabel,
			NodeID:         exec.NodeID,
			NodeName:       nodeName,
			CommandPreview: notify.RedactText(exec.Command),
			GuardRule:      exec.GuardRule,
			ExpiresAt:      expiresAt,
		})
	}
}

// NewNodeStatusNotifyHandler returns a lock-free, non-blocking callback suitable
// for hub.Config.OnNodeStatus. Metadata-only refreshes (OldStatus == NewStatus)
// are filtered immediately; online -> offline/relay_lost and offline/relay_lost
// -> online transitions are forwarded to dispatcher's offline grace debouncer.
func NewNodeStatusNotifyHandler(
	st store.Store,
	dispatcher *notify.Dispatcher,
) func(ev hub.NodeStatusEvent) {
	if dispatcher == nil {
		return nil
	}
	return func(ev hub.NodeStatusEvent) {
		if ev.OldStatus == ev.NewStatus {
			return
		}
		isOfflineTransition := ev.OldStatus == store.NodeStatusOnline &&
			(ev.NewStatus == store.NodeStatusOffline || ev.NewStatus == store.NodeStatusRelayLost)
		isRecoveryTransition := (ev.OldStatus == store.NodeStatusOffline || ev.OldStatus == store.NodeStatusRelayLost) &&
			ev.NewStatus == store.NodeStatusOnline
		if !isOfflineTransition && !isRecoveryTransition {
			return
		}
		defer func() {
			if r := recover(); r != nil {
				slog.Error("panic recovered in node status notify handler",
					"node_id", ev.NodeID,
					"panic", r,
					"stack", string(debug.Stack()),
				)
			}
		}()

		lookupCtx, cancel := context.WithTimeout(context.Background(), notifyHookLookupTimeout)
		defer cancel()

		nodeName := ev.NodeID
		if st != nil && st.Nodes() != nil && strings.TrimSpace(ev.NodeID) != "" {
			if n, err := st.Nodes().GetByID(lookupCtx, ev.NodeID); err == nil && n != nil && strings.TrimSpace(n.Name) != "" {
				nodeName = strings.TrimSpace(n.Name)
			}
		}

		dispatcher.EmitNodeStatusAlert(lookupCtx, notify.NodeStatusAlertPayload{
			NodeID:         ev.NodeID,
			NodeName:       nodeName,
			OldStatus:      string(ev.OldStatus),
			NewStatus:      string(ev.NewStatus),
			ViaRelayNodeID: ev.ViaRelayNodeID,
			Reason:         ev.Reason,
		})
	}
}

func toNotificationChannelDTO(ch *store.NotificationChannel) NotificationChannelDTO {
	if ch == nil {
		return NotificationChannelDTO{Events: []string{}}
	}
	extra, _ := notify.ParseChannelExtraConfig(ch.ExtraConfigJSON)
	events := ch.Events()
	if events == nil {
		events = []string{}
	}
	return NotificationChannelDTO{
		ID:                  ch.ID,
		Name:                ch.Name,
		ChannelType:         ch.ChannelType,
		TargetMasked:        ch.TargetMasked,
		HasSecret:           ch.HasSecret,
		ExtraConfig:         extra,
		Events:              events,
		AllowedPrivateCIDRs: ch.AllowedPrivateCIDRs,
		DebounceSec:         ch.DebounceSec,
		Enabled:             ch.Enabled,
		LastDeliveryStatus:  ch.LastDeliveryStatus,
		LastDeliveryAt:      ch.LastDeliveryAt,
		LastDeliveryError:   ch.LastDeliveryError,
		CreatedAt:           ch.CreatedAt,
		UpdatedAt:           ch.UpdatedAt,
	}
}

func toNotificationDeliveryDTO(d *store.NotificationDelivery) NotificationDeliveryDTO {
	if d == nil {
		return NotificationDeliveryDTO{}
	}
	durationMS := d.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}
	return NotificationDeliveryDTO{
		ID:           d.ID,
		ChannelID:    d.ChannelID,
		ChannelName:  d.ChannelName,
		EventType:    d.EventType,
		EntityID:     d.EntityID,
		Status:       d.Status,
		Attempts:     d.Attempts,
		HTTPStatus:   d.HTTPStatus,
		ErrorMessage: d.ErrorMessage,
		DurationMS:   durationMS,
		CreatedAt:    d.CreatedAt,
	}
}

func (s *Server) handleListNotificationChannels(w http.ResponseWriter, r *http.Request) {
	channels, err := s.store.Notifications().ListChannels(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list notification channels")
		return
	}
	items := make([]NotificationChannelDTO, 0, len(channels))
	for _, ch := range channels {
		if ch == nil {
			continue
		}
		items = append(items, toNotificationChannelDTO(ch))
	}
	writeAPIJSON(w, http.StatusOK, NotificationChannelListResponse{
		Items:      items,
		EventTypes: notify.AllEventTypes(),
		ServerTime: s.now(),
	})
}

func (s *Server) handleCreateNotificationChannel(w http.ResponseWriter, r *http.Request) {
	if s.encryptor == nil {
		writeAPIErrorCode(w, http.StatusServiceUnavailable, errCodeNotificationEncryptorError, "credential encryptor is not initialized")
		return
	}

	var req createNotificationChannelRequest
	if err := decodeStrictJSONBodyLimit(w, r, maxNotificationBodyBytes, &req); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "invalid request body")
		return
	}

	name, err := normalizeNotificationName(req.Name)
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, err.Error())
		return
	}
	channelType := store.NotificationChannelType(strings.TrimSpace(string(req.ChannelType)))
	if !channelType.IsValid() {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "unsupported channel_type")
		return
	}

	plainTarget := strings.TrimSpace(req.Target)
	if plainTarget == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "target is required")
		return
	}

	extraJSON, err := marshalNotificationExtraConfig(req.ExtraConfig)
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, err.Error())
		return
	}

	eventsJSON, err := normalizeNotificationEvents(req.Events)
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, err.Error())
		return
	}

	normalizedCIDRs, err := normalizeNotificationCIDRs(req.AllowedPrivateCIDRs)
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, err.Error())
		return
	}

	debounceSec := notify.DefaultDebounceSec
	if req.DebounceSec != nil {
		if err := validateNotificationDebounceSec(*req.DebounceSec); err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, err.Error())
			return
		}
		debounceSec = *req.DebounceSec
	}

	if err := validateNotificationTargetPolicy(channelType, plainTarget, extraJSON, normalizedCIDRs); err != nil {
		writeNotificationValidationError(w, err)
		return
	}

	targetEnc, err := s.encryptor.Encrypt(plainTarget)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to encrypt notification target")
		return
	}

	plainSecret := strings.TrimSpace(req.Secret)
	var secretEnc string
	hasSecret := false
	if plainSecret != "" {
		if len(plainSecret) < notify.MinSigningSecretBytes {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, fmt.Sprintf("secret must be at least %d bytes", notify.MinSigningSecretBytes))
			return
		}
		secretEnc, err = s.encryptor.Encrypt(plainSecret)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encrypt notification secret")
			return
		}
		hasSecret = true
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	id, err := generateResourceID(strings.TrimSuffix(store.NotificationChannelIDPrefix, "_"))
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to generate channel id")
		return
	}

	now := s.now()
	ch := &store.NotificationChannel{
		ID:                  id,
		Name:                name,
		ChannelType:         channelType,
		TargetEncrypted:     targetEnc,
		TargetMasked:        notify.MaskTarget(channelType, plainTarget),
		SecretEncrypted:     secretEnc,
		HasSecret:           hasSecret,
		ExtraConfigJSON:     extraJSON,
		EventsJSON:          eventsJSON,
		AllowedPrivateCIDRs: normalizedCIDRs,
		DebounceSec:         debounceSec,
		Enabled:             enabled,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	if err := s.store.Notifications().CreateChannel(r.Context(), ch); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to create notification channel")
		return
	}

	writeAPIJSON(w, http.StatusCreated, toNotificationChannelDTO(ch))
}

func (s *Server) handleUpdateNotificationChannel(w http.ResponseWriter, r *http.Request) {
	if s.encryptor == nil {
		writeAPIErrorCode(w, http.StatusServiceUnavailable, errCodeNotificationEncryptorError, "credential encryptor is not initialized")
		return
	}

	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "channel id is required")
		return
	}

	existing, err := s.store.Notifications().GetChannelByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeNotificationNotFound, "notification channel not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to load notification channel")
		return
	}

	var req updateNotificationChannelRequest
	if err := decodeStrictJSONBodyLimit(w, r, maxNotificationBodyBytes, &req); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "invalid request body")
		return
	}

	name, err := normalizeNotificationName(req.Name)
	if err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, err.Error())
		return
	}

	channelType := store.NotificationChannelType(strings.TrimSpace(string(req.ChannelType)))
	if !channelType.IsValid() {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "unsupported channel_type")
		return
	}

	extraJSON := existing.ExtraConfigJSON
	if req.ExtraConfig != nil {
		extraJSON, err = marshalNotificationExtraConfig(req.ExtraConfig)
		if err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, err.Error())
			return
		}
	}

	eventsJSON := existing.EventsJSON
	if req.Events != nil {
		eventsJSON, err = normalizeNotificationEvents(*req.Events)
		if err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, err.Error())
			return
		}
	}

	normalizedCIDRs := existing.AllowedPrivateCIDRs
	if req.AllowedPrivateCIDRs != nil {
		normalizedCIDRs, err = normalizeNotificationCIDRs(*req.AllowedPrivateCIDRs)
		if err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, err.Error())
			return
		}
	}

	debounceSec := existing.DebounceSec
	if req.DebounceSec != nil {
		if err := validateNotificationDebounceSec(*req.DebounceSec); err != nil {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, err.Error())
			return
		}
		debounceSec = *req.DebounceSec
	}

	// Optional pointer *bool prevents concurrent lost updates when enabled is omitted.
	enabled := existing.Enabled
	if req.Enabled != nil {
		enabled = *req.Enabled
	}

	typeChanged := channelType != existing.ChannelType
	targetEnc := existing.TargetEncrypted
	targetMasked := existing.TargetMasked
	newTarget := strings.TrimSpace(req.Target)
	if typeChanged && newTarget == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "changing channel_type requires a new non-empty target")
		return
	}
	if newTarget != "" {
		if err := validateNotificationTargetPolicy(channelType, newTarget, extraJSON, normalizedCIDRs); err != nil {
			writeNotificationValidationError(w, err)
			return
		}
		targetEnc, err = s.encryptor.Encrypt(newTarget)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encrypt notification target")
			return
		}
		targetMasked = notify.MaskTarget(channelType, newTarget)
	} else if normalizedCIDRs != existing.AllowedPrivateCIDRs ||
		extraJSON != existing.ExtraConfigJSON {
		// When keeping the persisted encrypted target while changing
		// allowed_private_cidrs or extra_config, decrypt the old target, re-validate
		// against the new policy, and recompute the masked preview.
		plainOldTarget, decErr := s.encryptor.Decrypt(existing.TargetEncrypted)
		if decErr != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to re-validate persisted notification target")
			return
		}
		if err := validateNotificationTargetPolicy(channelType, plainOldTarget, extraJSON, normalizedCIDRs); err != nil {
			writeNotificationValidationError(w, err)
			return
		}
		targetMasked = notify.MaskTarget(channelType, plainOldTarget)
	}

	secretEnc := existing.SecretEncrypted
	hasSecret := existing.HasSecret
	newSecret := strings.TrimSpace(req.Secret)
	if req.ClearSecret || (typeChanged && newSecret == "") {
		secretEnc = ""
		hasSecret = false
	} else if newSecret != "" {
		if len(newSecret) < notify.MinSigningSecretBytes {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, fmt.Sprintf("secret must be at least %d bytes", notify.MinSigningSecretBytes))
			return
		}
		secretEnc, err = s.encryptor.Encrypt(newSecret)
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encrypt notification secret")
			return
		}
		hasSecret = true
	}

	updated := &store.NotificationChannel{
		ID:                  existing.ID,
		Name:                name,
		ChannelType:         channelType,
		TargetEncrypted:     targetEnc,
		TargetMasked:        targetMasked,
		SecretEncrypted:     secretEnc,
		HasSecret:           hasSecret,
		ExtraConfigJSON:     extraJSON,
		EventsJSON:          eventsJSON,
		AllowedPrivateCIDRs: normalizedCIDRs,
		DebounceSec:         debounceSec,
		Enabled:             enabled,
		LastDeliveryStatus:  existing.LastDeliveryStatus,
		LastDeliveryAt:      existing.LastDeliveryAt,
		LastDeliveryError:   existing.LastDeliveryError,
		CreatedAt:           existing.CreatedAt,
		UpdatedAt:           s.now(),
	}

	if err := s.store.Notifications().UpdateChannel(r.Context(), updated); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeNotificationNotFound, "notification channel not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to update notification channel")
		return
	}

	writeAPIJSON(w, http.StatusOK, toNotificationChannelDTO(updated))
}

func (s *Server) handleSetNotificationChannelEnabled(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "channel id is required")
		return
	}

	var req setNotificationChannelEnabledRequest
	if err := decodeStrictJSONBodyLimit(w, r, maxNotificationBodyBytes, &req); err != nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "invalid request body")
		return
	}
	if req.Enabled == nil {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "enabled field is required")
		return
	}

	if err := s.store.Notifications().SetChannelEnabled(r.Context(), id, *req.Enabled, s.now()); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeNotificationNotFound, "notification channel not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to update channel enabled state")
		return
	}

	ch, err := s.store.Notifications().GetChannelByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeNotificationNotFound, "notification channel not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to reload notification channel")
		return
	}
	writeAPIJSON(w, http.StatusOK, toNotificationChannelDTO(ch))
}

func (s *Server) handleDeleteNotificationChannel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "channel id is required")
		return
	}

	if err := s.store.Notifications().DeleteChannel(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeNotificationNotFound, "notification channel not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to delete notification channel")
		return
	}

	writeAPIJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"id": id,
	})
}

func (s *Server) handleTestNotificationChannel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "channel id is required")
		return
	}
	if s.notifyDispatcher == nil {
		writeAPIErrorCode(w, http.StatusServiceUnavailable, errCodeNotificationUnavailable, "notification dispatcher is unavailable")
		return
	}

	res, err := s.notifyDispatcher.TestChannel(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIErrorCode(w, http.StatusNotFound, errCodeNotificationNotFound, "notification channel not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to test notification channel")
		return
	}
	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) handleListNotificationDeliveries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	var statusFilter store.NotificationDeliveryStatus
	if rawStatus := strings.TrimSpace(q.Get("status")); rawStatus != "" {
		cand := store.NotificationDeliveryStatus(strings.ToLower(rawStatus))
		if !cand.IsValid() {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "status must be success, failed, or suppressed")
			return
		}
		statusFilter = cand
	}

	limit := defaultDeliveryListLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "invalid limit parameter")
			return
		}
		if parsed > maxDeliveryListLimit {
			parsed = maxDeliveryListLimit
		}
		limit = parsed
	}

	offset := 0
	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		parsed, err := strconv.Atoi(rawOffset)
		if err != nil || parsed < 0 {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "invalid offset parameter")
			return
		}
		if parsed > maxDeliveryListOffset {
			writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "offset exceeds maximum pagination window")
			return
		}
		offset = parsed
	}

	deliveries, total, err := s.store.Notifications().ListDeliveries(r.Context(), store.NotificationDeliveryFilter{
		ChannelID: strings.TrimSpace(q.Get("channel_id")),
		EventType: strings.TrimSpace(q.Get("event_type")),
		Status:    statusFilter,
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to list notification deliveries")
		return
	}

	items := make([]NotificationDeliveryDTO, 0, len(deliveries))
	for _, d := range deliveries {
		if d == nil {
			continue
		}
		items = append(items, toNotificationDeliveryDTO(d))
	}

	writeAPIJSON(w, http.StatusOK, NotificationDeliveryListResponse{
		Items:      items,
		Total:      total,
		Limit:      limit,
		Offset:     offset,
		ServerTime: s.now(),
	})
}

func normalizeNotificationName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("name is required")
	}
	if utf8.RuneCountInString(name) > maxNotificationNameRunes {
		return "", fmt.Errorf("name exceeds %d characters", maxNotificationNameRunes)
	}
	if strings.ContainsAny(name, "\x00\r\n") {
		return "", fmt.Errorf("name contains disallowed control characters")
	}
	return name, nil
}

func marshalNotificationExtraConfig(cfg *notify.ChannelExtraConfig) (string, error) {
	if cfg == nil {
		return "{}", nil
	}
	cleaned := notify.ChannelExtraConfig{
		ChatID: strings.TrimSpace(cfg.ChatID),
		Group:  strings.TrimSpace(cfg.Group),
	}
	if strings.ContainsAny(cleaned.ChatID, "\x00\r\n") || strings.ContainsAny(cleaned.Group, "\x00\r\n") {
		return "", fmt.Errorf("extra_config contains disallowed control characters")
	}
	raw, err := json.Marshal(cleaned)
	if err != nil {
		return "", fmt.Errorf("invalid extra_config")
	}
	return string(raw), nil
}

func normalizeNotificationEvents(events []string) (string, error) {
	seen := make(map[string]struct{}, len(events))
	out := make([]string, 0, len(events))
	for _, raw := range events {
		ev := strings.TrimSpace(raw)
		if ev == "" {
			continue
		}
		if !notify.IsValidEventType(ev) {
			return "", fmt.Errorf("unsupported event type %q", ev)
		}
		if _, dup := seen[ev]; dup {
			continue
		}
		seen[ev] = struct{}{}
		out = append(out, ev)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("encode events failed")
	}
	return string(encoded), nil
}

func normalizeNotificationCIDRs(raw string) (string, error) {
	cidrs, err := notify.ParseAllowedPrivateCIDRs(raw)
	if err != nil {
		return "", fmt.Errorf("allowed_private_cidrs must contain valid CIDR prefixes (e.g. 10.0.0.0/8, 192.168.1.0/24)")
	}
	return strings.Join(cidrs, ","), nil
}

func validateNotificationDebounceSec(sec int) error {
	if sec < notify.MinDebounceSec || sec > notify.MaxDebounceSec {
		return fmt.Errorf("debounce_sec must be between %d and %d seconds", notify.MinDebounceSec, notify.MaxDebounceSec)
	}
	return nil
}

// validateNotificationTargetPolicy validates channel format plus static SSRF
// rules (Layer 1 hard-blocked IMDS/link-local/metadata hosts and Layer 2
// PolicyStrict private IP allowlist) without leaking target secrets.
func validateNotificationTargetPolicy(
	channelType store.NotificationChannelType,
	plainTarget string,
	extraJSON string,
	normalizedCIDRs string,
) error {
	if err := notify.ValidateChannelConfig(channelType, plainTarget, extraJSON, normalizedCIDRs); err != nil {
		return err
	}

	cidrs, err := notify.ParseAllowedPrivateCIDRs(normalizedCIDRs)
	if err != nil {
		return err
	}
	var allowlist *netguard.Allowlist
	if len(cidrs) > 0 {
		allowlist, err = netguard.ParseAllowedPrivateHosts(cidrs...)
		if err != nil {
			return err
		}
	}

	validator, err := netguard.NewValidator(netguard.PolicyStrict, store.ProviderTypeOpenAI, allowlist, false)
	if err != nil {
		return err
	}

	targetURL := strings.TrimSpace(plainTarget)
	if channelType == store.NotificationChannelTelegram && !strings.Contains(targetURL, "://") {
		targetURL = "https://api.telegram.org/bot" + targetURL + "/sendMessage"
	}
	parsed, err := url.Parse(targetURL)
	if err != nil {
		return notify.ErrInvalidTargetURL
	}
	return validator.ValidateTargetURL(parsed)
}

func writeNotificationValidationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, netguard.ErrBlockedIP),
		errors.Is(err, netguard.ErrBlockedHost),
		errors.Is(err, netguard.ErrPrivateNetworkNotAllowed),
		errors.Is(err, netguard.ErrBlockedScheme),
		errors.Is(err, netguard.ErrUserinfoNotAllowed),
		errors.Is(err, netguard.ErrHTTPSRequired):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationSSRFBlocked, "target url is blocked by outbound SSRF policy; configure allowed_private_cidrs for permitted internal targets (IMDS/link-local addresses are permanently blocked)")
	case errors.Is(err, notify.ErrInvalidCIDR):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "allowed_private_cidrs must contain valid CIDR prefixes")
	case errors.Is(err, notify.ErrUnsupportedChannelType):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "unsupported channel_type")
	case errors.Is(err, notify.ErrInvalidChannelConfig):
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "invalid channel configuration (e.g. telegram requires extra_config.chat_id)")
	default:
		writeAPIErrorCode(w, http.StatusBadRequest, errCodeNotificationInvalidInput, "invalid notification target url")
	}
}

func decodeStrictJSONBodyLimit(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Body == nil {
		return io.EOF
	}
	defer r.Body.Close()

	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return ErrInvalidRequest
	}
	return nil
}
