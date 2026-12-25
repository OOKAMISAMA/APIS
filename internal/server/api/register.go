package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/hub"
	"github.com/OOKAMISAMA/APIS/internal/server/store"
)

const (
	// DefaultRegisterTokenTTL is the default validity window for one-time
	// online registration tokens (Tech Spec Section 5).
	DefaultRegisterTokenTTL = 15 * time.Minute

	// DefaultRelayMaxConnections is the default downstream connection cap
	// rendered in relay node config.yaml files (Tech Spec Section 4.2).
	DefaultRelayMaxConnections = 32

	// MaxRelayConnections is the hard upper bound for relay max_connections,
	// aligned with internal/agent/relay.MaxAllowedConnections.
	MaxRelayConnections = 1024

	maxRegisterBodyBytes = 1 << 20 // 1 MiB
)

// Sentinel errors returned by RegistrationService.
var (
	ErrRegisterTokenMissing = errors.New("api: register token is required")
	ErrRegisterTokenInvalid = errors.New("api: register token is invalid")
	ErrRegisterTokenExpired = errors.New("api: register token has expired")
	ErrRegisterTokenUsed    = errors.New("api: register token has already been used")
	ErrInvalidRequest       = errors.New("api: invalid request")
	ErrInvalidRelayListen   = errors.New("api: relay listen_addr must bind to a specific internal IP, not wildcard")
	ErrInsecureServerURL    = errors.New("api: insecure plaintext server_url scheme rejected")
	ErrNodeNotFound         = errors.New("api: node not found")
)

// NodeRevoker immediately terminates active agent sessions when credentials are revoked.
// *hub.Hub implements this interface.
type NodeRevoker interface {
	RevokeNode(ctx context.Context, nodeID string) error
}

// RevokeNodeCancelStats summarizes pre-revocation in-flight triage EXEC_CANCEL
// delivery before credential revocation severs the agent transport (H-02).
type RevokeNodeCancelStats struct {
	DeliveredCancels   int      `json:"delivered_cancels"`
	UndeliveredCancels int      `json:"undelivered_cancels"`
	OfflineSkipped     int      `json:"offline_skipped,omitempty"`
	CancelWarnings     []string `json:"cancel_warnings,omitempty"`
}

// BeforeRevokeNodeHook is an optional hook invoked before RevokeNode severs the
// agent transport connection (e.g. triage FenceNode + synchronous CancelByNode).
type BeforeRevokeNodeHook func(ctx context.Context, nodeID string) (unfence func(), stats RevokeNodeCancelStats, err error)

// RegisterConfig configures token TTL, default server endpoints for generated
// offline configs, pinned server Ed25519 public keys, and an injectable clock for tests.
type RegisterConfig struct {
	TokenTTL               time.Duration
	DefaultServerAddr      string
	DefaultServerURL       string
	AllowInsecureTransport bool
	// ServerPublicKeys holds 1..2 Ed25519 public keys (active + optional rotation key)
	// pinned during online registration and rendered into offline config.yaml templates.
	ServerPublicKeys []string
	BeforeRevokeNode BeforeRevokeNodeHook
	Now              func() time.Time
}

func (c RegisterConfig) withDefaults() RegisterConfig {
	if c.TokenTTL <= 0 {
		c.TokenTTL = DefaultRegisterTokenTTL
	}
	if c.Now == nil {
		c.Now = func() time.Time { return time.Now().UTC() }
	}
	return c
}

type registerTokenEntry struct {
	expiresAt time.Time
	used      bool
}

// RegistrationService handles one-time token issuance, online agent
// registration, offline pre-generated config rendering, and credential revocation.
type RegistrationService struct {
	store         store.Store
	revoker       NodeRevoker
	cfg           RegisterConfig
	serverPubKeys []string // canonical Base64 Ed25519 public keys (0..2)

	mu               sync.Mutex
	tokens           map[string]*registerTokenEntry
	beforeRevokeNode BeforeRevokeNodeHook
}

// NewRegistrationService creates a RegistrationService backed by st and revoker.
// revoker may be nil in standalone tests where no live Hub is attached.
func NewRegistrationService(st store.Store, revoker NodeRevoker, cfg RegisterConfig) (*RegistrationService, error) {
	if st == nil {
		return nil, fmt.Errorf("new registration service: nil store: %w", ErrInvalidRequest)
	}
	var canonicalPubKeys []string
	if len(cfg.ServerPublicKeys) > 0 {
		parsed, err := protocol.ParseServerPublicKeys(cfg.ServerPublicKeys)
		if err != nil {
			return nil, fmt.Errorf("new registration service: invalid server_public_key: %w", err)
		}
		canonicalPubKeys = make([]string, 0, len(parsed))
		for _, pub := range parsed {
			encoded, err := protocol.EncodeServerPublicKey(pub)
			if err != nil {
				return nil, fmt.Errorf("new registration service: encode server_public_key: %w", err)
			}
			canonicalPubKeys = append(canonicalPubKeys, encoded)
		}
	}
	return &RegistrationService{
		store:            st,
		revoker:          revoker,
		cfg:              cfg.withDefaults(),
		serverPubKeys:    canonicalPubKeys,
		tokens:           make(map[string]*registerTokenEntry),
		beforeRevokeNode: cfg.BeforeRevokeNode,
	}, nil
}

// SetBeforeRevokeNode installs an optional pre-revocation hook (such as triage
// FenceNode + synchronous CancelByNode) executed before credential revocation
// terminates the node's live transport (H-02).
func (s *RegistrationService) SetBeforeRevokeNode(hook BeforeRevokeNodeHook) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.beforeRevokeNode = hook
	s.mu.Unlock()
}

func (s *RegistrationService) getBeforeRevokeNode() BeforeRevokeNodeHook {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	hook := s.beforeRevokeNode
	s.mu.Unlock()
	return hook
}

// RegisterRoutes mounts the T1.1 node registration and revocation endpoints on mux.
func (s *RegistrationService) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/register-tokens", s.handleIssueRegisterToken)
	mux.HandleFunc("POST /api/v1/agent/register", s.handleOnlineRegister)
	mux.HandleFunc("POST /api/v1/nodes/offline", s.handleOfflineNode)
	mux.HandleFunc("POST /api/v1/nodes/{id}/revoke", s.handleRevokeNode)
}

// RegisterTokenResponse is returned when issuing a new one-time registration token.
type RegisterTokenResponse struct {
	RegisterToken string    `json:"register_token"`
	ExpiresAt     time.Time `json:"expires_at"`
	TTLSeconds    int       `json:"ttl_seconds"`
}

// OnlineRegisterRequest is submitted by an installation script to register a node.
type OnlineRegisterRequest struct {
	RegisterToken   string               `json:"register_token"`
	Name            string               `json:"name"`
	Hostname        string               `json:"hostname,omitempty"`
	OSInfo          string               `json:"os_info,omitempty"`
	Arch            string               `json:"arch,omitempty"`
	InternalIP      string               `json:"internal_ip,omitempty"`
	PublicIP        string               `json:"public_ip,omitempty"`
	ConnectMode     protocol.ConnectMode `json:"connect_mode,omitempty"`
	ViaRelayNodeID  string               `json:"via_relay_node_id,omitempty"`
	RelayListenAddr string               `json:"relay_listen_addr,omitempty"`
	Tags            []string             `json:"tags,omitempty"`
}

// OnlineRegisterResponse returns the newly minted node credentials once along
// with the central server's pinned Ed25519 public key(s) for command verification.
type OnlineRegisterResponse struct {
	NodeID           string   `json:"node_id"`
	Name             string   `json:"name"`
	NodeSecret       string   `json:"node_secret"`
	ServerPublicKey  string   `json:"server_public_key,omitempty"`
	ServerPublicKeys []string `json:"server_public_keys,omitempty"`
}

// OfflineNodeRequest describes a node pre-created via the Web UI for manual/offline setup.
type OfflineNodeRequest struct {
	Name            string               `json:"name"`
	ServerAddr      string               `json:"server_addr,omitempty"`
	ServerURL       string               `json:"server_url,omitempty"`
	ProxyURL        string               `json:"proxy_url,omitempty"`
	ConnectMode     protocol.ConnectMode `json:"connect_mode,omitempty"`
	RelayEnabled    bool                 `json:"relay_enabled,omitempty"`
	RelayListenAddr string               `json:"relay_listen_addr,omitempty"`
	RelayMaxConns   int                  `json:"relay_max_connections,omitempty"`
	ViaRelayNodeID  string               `json:"via_relay_node_id,omitempty"`
	ViaRelayAddr    string               `json:"via_relay_addr,omitempty"`
	Tags            []string             `json:"tags,omitempty"`
	NodeContext     string               `json:"node_context,omitempty"`
}

// OfflineNodeResponse returns the pre-generated credentials and complete config.yaml once.
type OfflineNodeResponse struct {
	NodeID     string `json:"node_id"`
	Name       string `json:"name"`
	NodeSecret string `json:"node_secret"`
	ConfigYAML string `json:"config_yaml"`
}

// IssueRegisterToken generates a 32-byte cryptographically random one-time token
// valid for cfg.TokenTTL (default 15 minutes).
func (s *RegistrationService) IssueRegisterToken(ctx context.Context) (*RegisterTokenResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	token, err := randomHex(32)
	if err != nil {
		return nil, fmt.Errorf("generate register token: %w", err)
	}

	now := s.cfg.Now()
	expiresAt := now.Add(s.cfg.TokenTTL)

	s.mu.Lock()
	s.pruneExpiredLocked(now)
	s.tokens[token] = &registerTokenEntry{
		expiresAt: expiresAt,
	}
	s.mu.Unlock()

	return &RegisterTokenResponse{
		RegisterToken: token,
		ExpiresAt:     expiresAt,
		TTLSeconds:    int(s.cfg.TokenTTL.Seconds()),
	}, nil
}

// consumeToken atomically validates and marks a registration token as used.
func (s *RegistrationService) consumeToken(token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return ErrRegisterTokenMissing
	}

	now := s.cfg.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	entry, ok := s.tokens[token]
	if !ok {
		return ErrRegisterTokenInvalid
	}
	if entry.used {
		return ErrRegisterTokenUsed
	}
	if now.After(entry.expiresAt) {
		delete(s.tokens, token)
		return ErrRegisterTokenExpired
	}
	entry.used = true
	return nil
}

func (s *RegistrationService) pruneExpiredLocked(now time.Time) {
	for tok, entry := range s.tokens {
		if now.After(entry.expiresAt) {
			delete(s.tokens, tok)
		}
	}
}

// RegisterAgent atomically consumes req.RegisterToken, creates a new node record
// storing only SHA-256(node_secret), and returns the plaintext node_secret once.
func (s *RegistrationService) RegisterAgent(ctx context.Context, req OnlineRegisterRequest) (*OnlineRegisterResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	connectMode := req.ConnectMode
	if connectMode == "" {
		if strings.TrimSpace(req.ViaRelayNodeID) != "" {
			connectMode = protocol.ConnectModeRelay
		} else {
			connectMode = protocol.ConnectModeDirect
		}
	}
	if !connectMode.Valid() {
		return nil, fmt.Errorf("register agent: invalid connect_mode %q: %w", connectMode, ErrInvalidRequest)
	}
	if req.RelayListenAddr != "" {
		if err := validateRelayListenAddr(req.RelayListenAddr); err != nil {
			return nil, err
		}
	}

	if err := s.consumeToken(req.RegisterToken); err != nil {
		return nil, err
	}

	nodeID, nodeSecret, err := generateNodeCredentials()
	if err != nil {
		return nil, fmt.Errorf("register agent generate credentials: %w", err)
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = strings.TrimSpace(req.Hostname)
	}
	if name == "" {
		name = nodeID
	}

	var viaRelay *string
	if v := strings.TrimSpace(req.ViaRelayNodeID); v != "" {
		viaRelay = &v
	}

	osInfo := strings.TrimSpace(req.OSInfo)
	if arch := strings.TrimSpace(req.Arch); arch != "" && osInfo != "" && !strings.Contains(osInfo, arch) {
		osInfo = osInfo + " (" + arch + ")"
	} else if osInfo == "" && arch != "" {
		osInfo = arch
	}

	tagsJSON := "[]"
	if len(req.Tags) > 0 {
		cleaned := make([]string, 0, len(req.Tags))
		seen := make(map[string]struct{}, len(req.Tags))
		for _, raw := range req.Tags {
			tag := strings.TrimSpace(raw)
			if tag == "" {
				continue
			}
			if _, ok := seen[tag]; ok {
				continue
			}
			seen[tag] = struct{}{}
			cleaned = append(cleaned, tag)
		}
		if len(cleaned) > 0 {
			encoded, err := json.Marshal(cleaned)
			if err != nil {
				return nil, fmt.Errorf("register agent marshal tags: %w", err)
			}
			tagsJSON = string(encoded)
		}
	}

	node := &store.Node{
		ID:              nodeID,
		Name:            name,
		SecretHash:      store.HashNodeSecret(nodeSecret),
		Status:          store.NodeStatusOffline,
		ConnectMode:     connectMode,
		ViaRelayNodeID:  viaRelay,
		RelayListenAddr: strings.TrimSpace(req.RelayListenAddr),
		InternalIP:      strings.TrimSpace(req.InternalIP),
		PublicIP:        strings.TrimSpace(req.PublicIP),
		OSInfo:          osInfo,
		Arch:            strings.ToLower(strings.TrimSpace(req.Arch)),
		TagsJSON:        tagsJSON,
		MetricsJSON:     "{}",
		CreatedAt:       s.cfg.Now(),
	}

	if err := s.store.Nodes().Create(ctx, node); err != nil {
		return nil, fmt.Errorf("register agent create node: %w", err)
	}

	resp := &OnlineRegisterResponse{
		NodeID:     nodeID,
		Name:       name,
		NodeSecret: nodeSecret,
	}
	if len(s.serverPubKeys) > 0 {
		resp.ServerPublicKey = s.serverPubKeys[0]
		resp.ServerPublicKeys = append([]string(nil), s.serverPubKeys...)
	}
	return resp, nil
}

// CreateOfflineNode pre-creates a node storing only SHA-256(node_secret) and
// renders a complete config.yaml containing the plaintext secret once.
func (s *RegistrationService) CreateOfflineNode(ctx context.Context, req OfflineNodeRequest) (*OfflineNodeResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, fmt.Errorf("create offline node: name is required: %w", ErrInvalidRequest)
	}

	serverURL := strings.TrimSpace(req.ServerURL)
	serverAddr := strings.TrimSpace(req.ServerAddr)
	if serverURL == "" && serverAddr == "" {
		if persistedOrigin, perr := loadPersistedAgentServerURL(ctx, s.store); perr == nil && persistedOrigin != "" {
			derivedURL, derivedAddr := deriveOfflineEndpointsFromAgentOrigin(persistedOrigin)
			if derivedURL != "" {
				serverURL = derivedURL
			}
			if derivedAddr != "" {
				serverAddr = derivedAddr
			}
		}
	}
	if serverURL == "" {
		serverURL = strings.TrimSpace(s.cfg.DefaultServerURL)
	}
	if serverAddr == "" {
		serverAddr = strings.TrimSpace(s.cfg.DefaultServerAddr)
	}
	if serverURL == "" && serverAddr != "" {
		serverURL = "wss://" + serverAddr + "/api/v1/agent/ws"
	}
	if serverURL != "" {
		if err := validateOfflineServerURL(serverURL, s.cfg.AllowInsecureTransport); err != nil {
			return nil, err
		}
	}
	if serverAddr == "" && serverURL != "" {
		serverAddr = deriveServerAddr(serverURL, s.cfg.AllowInsecureTransport)
	}
	if serverURL == "" || serverAddr == "" {
		return nil, fmt.Errorf("create offline node: server_url or server_addr is required: %w", ErrInvalidRequest)
	}

	proxyURL := strings.TrimSpace(req.ProxyURL)
	relayListenAddr := req.RelayListenAddr
	relayEnabled := req.RelayEnabled || relayListenAddr != ""
	if relayEnabled {
		if err := validateRelayListenAddr(relayListenAddr); err != nil {
			return nil, err
		}
		if err := hub.ValidateRelayNotSelfLoop(relayListenAddr, serverAddr); err != nil {
			return nil, fmt.Errorf("create offline node: %w: %w", err, ErrInvalidRelayListen)
		}
		if req.RelayMaxConns < 0 || req.RelayMaxConns > MaxRelayConnections {
			return nil, fmt.Errorf("create offline node: relay_max_connections %d out of range [1, %d]: %w", req.RelayMaxConns, MaxRelayConnections, ErrInvalidRequest)
		}
	}

	viaRelayID := strings.TrimSpace(req.ViaRelayNodeID)
	viaRelayAddr := strings.TrimSpace(req.ViaRelayAddr)
	if viaRelayID != "" && viaRelayAddr == "" {
		relayNode, err := s.store.Nodes().GetByID(ctx, viaRelayID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, fmt.Errorf("create offline node: relay node %q not found: %w", viaRelayID, ErrNodeNotFound)
			}
			return nil, fmt.Errorf("create offline node lookup relay %q: %w", viaRelayID, err)
		}
		viaRelayAddr = strings.TrimSpace(relayNode.RelayListenAddr)
	}

	connectMode := req.ConnectMode
	if connectMode == "" {
		switch {
		case viaRelayID != "":
			connectMode = protocol.ConnectModeRelay
		case proxyURL != "":
			connectMode = protocol.ConnectModeProxy
		default:
			connectMode = protocol.ConnectModeDirect
		}
	}
	if !connectMode.Valid() {
		return nil, fmt.Errorf("create offline node: invalid connect_mode %q: %w", connectMode, ErrInvalidRequest)
	}

	tagsJSON := "[]"
	if len(req.Tags) > 0 {
		encoded, err := json.Marshal(req.Tags)
		if err != nil {
			return nil, fmt.Errorf("create offline node marshal tags: %w", err)
		}
		tagsJSON = string(encoded)
	}

	nodeID, nodeSecret, err := generateNodeCredentials()
	if err != nil {
		return nil, fmt.Errorf("create offline node generate credentials: %w", err)
	}

	var viaRelayPtr *string
	if viaRelayID != "" {
		viaRelayPtr = &viaRelayID
	}

	node := &store.Node{
		ID:              nodeID,
		Name:            name,
		SecretHash:      store.HashNodeSecret(nodeSecret),
		Status:          store.NodeStatusOffline,
		ConnectMode:     connectMode,
		ViaRelayNodeID:  viaRelayPtr,
		RelayListenAddr: relayListenAddr,
		TagsJSON:        tagsJSON,
		NodeContext:     req.NodeContext,
		MetricsJSON:     "{}",
		CreatedAt:       s.cfg.Now(),
	}

	if err := s.store.Nodes().Create(ctx, node); err != nil {
		return nil, fmt.Errorf("create offline node persist: %w", err)
	}

	maxConns := req.RelayMaxConns
	if maxConns <= 0 {
		maxConns = DefaultRelayMaxConnections
	}

	configYAML := renderAgentConfigYAML(agentConfigTemplate{
		ServerAddr:       serverAddr,
		ServerURL:        serverURL,
		NodeID:           nodeID,
		NodeSecret:       nodeSecret,
		ServerPublicKeys: s.serverPubKeys,
		ProxyURL:         proxyURL,
		RelayEnabled:     relayEnabled,
		RelayListenAddr:  relayListenAddr,
		RelayMaxConns:    maxConns,
		ViaRelayNodeID:   viaRelayID,
		ViaRelayAddr:     viaRelayAddr,
	})

	return &OfflineNodeResponse{
		NodeID:     nodeID,
		Name:       name,
		NodeSecret: nodeSecret,
		ConfigYAML: configYAML,
	}, nil
}

// RevokeNode fences and cancels any in-flight triage commands (when hooked),
// replaces the node's secret_hash with hub.RevokedSecretHash in SQLite, and
// instructs the Hub to terminate active WSS/long-poll sessions.
func (s *RegistrationService) RevokeNode(ctx context.Context, nodeID string) error {
	_, err := s.revokeNodeWithStats(ctx, nodeID)
	return err
}

func (s *RegistrationService) revokeNodeWithStats(ctx context.Context, nodeID string) (RevokeNodeCancelStats, error) {
	if err := ctx.Err(); err != nil {
		return RevokeNodeCancelStats{}, err
	}
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return RevokeNodeCancelStats{}, fmt.Errorf("revoke node: node_id is required: %w", ErrInvalidRequest)
	}

	if _, err := s.store.Nodes().GetByID(ctx, nodeID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return RevokeNodeCancelStats{}, fmt.Errorf("revoke node %q: %w", nodeID, ErrNodeNotFound)
		}
		return RevokeNodeCancelStats{}, fmt.Errorf("revoke node %q lookup: %w", nodeID, err)
	}

	// H-02: FenceNode + synchronous CancelByNode BEFORE hub.RevokeNode severs
	// the active transport. Credential revocation MUST still proceed even if
	// remote cancel delivery fails so compromised credentials are always stopped.
	var (
		unfence   func()
		stats     RevokeNodeCancelStats
		cancelErr error
	)
	if hook := s.getBeforeRevokeNode(); hook != nil {
		unfence, stats, cancelErr = hook(ctx, nodeID)
		if stats.UndeliveredCancels > 0 || (cancelErr != nil && !errors.Is(cancelErr, hub.ErrNodeOffline)) {
			slog.Warn("revoke node: in-flight triage EXEC_CANCEL delivery incomplete before credential revocation",
				"node_id", nodeID,
				"delivered_cancels", stats.DeliveredCancels,
				"undelivered_cancels", stats.UndeliveredCancels,
				"err", cancelErr,
			)
		}
	}

	if err := s.store.Nodes().UpdateSecretHash(ctx, nodeID, hub.RevokedSecretHash); err != nil {
		if unfence != nil {
			unfence()
		}
		if errors.Is(err, store.ErrNotFound) {
			return stats, fmt.Errorf("revoke node %q: %w", nodeID, ErrNodeNotFound)
		}
		return stats, fmt.Errorf("revoke node %q update secret hash: %w", nodeID, err)
	}

	if s.revoker != nil {
		if err := s.revoker.RevokeNode(ctx, nodeID); err != nil && !errors.Is(err, hub.ErrNodeNotFound) {
			if unfence != nil {
				unfence()
			}
			return stats, fmt.Errorf("revoke node %q kick hub: %w", nodeID, err)
		}
	}
	return stats, nil
}

// --- HTTP Handlers ---

func (s *RegistrationService) handleIssueRegisterToken(w http.ResponseWriter, r *http.Request) {
	resp, err := s.IssueRegisterToken(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to issue register token")
		return
	}
	writeAPIJSON(w, http.StatusCreated, resp)
}

func (s *RegistrationService) handleOnlineRegister(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	var req OnlineRegisterRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	resp, err := s.RegisterAgent(r.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, ErrRegisterTokenMissing):
			writeAPIError(w, http.StatusBadRequest, "register_token is required")
		case errors.Is(err, ErrRegisterTokenInvalid):
			writeAPIError(w, http.StatusUnauthorized, "invalid register token")
		case errors.Is(err, ErrRegisterTokenExpired):
			writeAPIError(w, http.StatusUnauthorized, "register token expired")
		case errors.Is(err, ErrRegisterTokenUsed):
			writeAPIError(w, http.StatusUnauthorized, "register token already used")
		case errors.Is(err, ErrInvalidRequest), errors.Is(err, ErrInvalidRelayListen):
			writeAPIError(w, http.StatusBadRequest, "invalid registration parameters")
		default:
			writeAPIError(w, http.StatusInternalServerError, "registration failed")
		}
		return
	}

	writeAPIJSON(w, http.StatusCreated, resp)
}

func (s *RegistrationService) handleOfflineNode(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	var req OfflineNodeRequest
	if err := decodeJSONBody(r.Body, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	resp, err := s.CreateOfflineNode(r.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, ErrInsecureServerURL):
			writeAPIError(w, http.StatusBadRequest, "insecure server_url scheme rejected; use wss:// or https://")
		case errors.Is(err, ErrInvalidRequest), errors.Is(err, ErrInvalidRelayListen):
			writeAPIError(w, http.StatusBadRequest, "invalid offline node parameters")
		case errors.Is(err, ErrNodeNotFound):
			writeAPIError(w, http.StatusNotFound, "referenced relay node not found")
		default:
			writeAPIError(w, http.StatusInternalServerError, "failed to create offline node")
		}
		return
	}

	writeAPIJSON(w, http.StatusCreated, resp)
}

func (s *RegistrationService) handleRevokeNode(w http.ResponseWriter, r *http.Request) {
	nodeID := strings.TrimSpace(r.PathValue("id"))
	if nodeID == "" {
		writeAPIError(w, http.StatusBadRequest, "node id is required")
		return
	}

	stats, err := s.revokeNodeWithStats(r.Context(), nodeID)
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidRequest):
			writeAPIError(w, http.StatusBadRequest, "invalid node id")
		case errors.Is(err, ErrNodeNotFound):
			writeAPIError(w, http.StatusNotFound, "node not found")
		default:
			writeAPIError(w, http.StatusInternalServerError, "failed to revoke node credentials")
		}
		return
	}

	resp := map[string]any{
		"ok":                  true,
		"node_id":             nodeID,
		"status":              "revoked",
		"delivered_cancels":   stats.DeliveredCancels,
		"undelivered_cancels": stats.UndeliveredCancels,
	}
	if len(stats.CancelWarnings) > 0 {
		resp["cancel_warnings"] = stats.CancelWarnings
	}
	writeAPIJSON(w, http.StatusOK, resp)
}

// --- Helpers ---

func generateNodeCredentials() (nodeID, nodeSecret string, err error) {
	idHex, err := randomHex(8)
	if err != nil {
		return "", "", err
	}
	secHex, err := randomHex(32)
	if err != nil {
		return "", "", err
	}
	return "node_" + idHex, "sec_" + secHex, nil
}

func randomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", fmt.Errorf("read crypto/rand: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// validateRelayListenAddr enforces the Relay Security Rule (AGENTS.md Section 4):
// relay listen_addr must be a valid internal/non-public IP:port literal with a
// production port in [1, 65535] (never 0.0.0.0, ::, hostname, or public IP).
func validateRelayListenAddr(addr string) error {
	if err := hub.ValidateRelayListenAddr(addr); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRelayListen, err)
	}
	return nil
}

func validateOfflineServerURL(rawURL string, allowInsecure bool) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("create offline node: invalid server_url %q: %w", rawURL, ErrInvalidRequest)
	}
	switch strings.ToLower(u.Scheme) {
	case "wss", "https":
		return nil
	case "ws", "http":
		if !allowInsecure {
			return fmt.Errorf("create offline node: plaintext server_url scheme %q requires wss:// or https://: %w", u.Scheme, ErrInsecureServerURL)
		}
		return nil
	default:
		return fmt.Errorf("create offline node: unsupported server_url scheme %q: %w", u.Scheme, ErrInvalidRequest)
	}
}

func deriveServerAddr(rawURL string, allowInsecure bool) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	switch strings.ToLower(u.Scheme) {
	case "wss", "https":
		if _, _, err := net.SplitHostPort(u.Host); err == nil {
			return u.Host
		}
		return net.JoinHostPort(u.Host, "443")
	case "ws", "http":
		if !allowInsecure {
			return ""
		}
		if _, _, err := net.SplitHostPort(u.Host); err == nil {
			return u.Host
		}
		return net.JoinHostPort(u.Host, "80")
	default:
		return ""
	}
}

type agentConfigTemplate struct {
	ServerAddr       string
	ServerURL        string
	NodeID           string
	NodeSecret       string
	ServerPublicKeys []string
	ProxyURL         string
	RelayEnabled     bool
	RelayListenAddr  string
	RelayMaxConns    int
	ViaRelayNodeID   string
	ViaRelayAddr     string
}

func renderAgentConfigYAML(t agentConfigTemplate) string {
	var b strings.Builder
	b.WriteString("server:\n")
	b.WriteString("  addr: " + strconv.Quote(t.ServerAddr) + "\n")
	b.WriteString("  url: " + strconv.Quote(t.ServerURL) + "\n")
	b.WriteString("\nauth:\n")
	b.WriteString("  node_id: " + strconv.Quote(t.NodeID) + "\n")
	b.WriteString("  node_secret: " + strconv.Quote(t.NodeSecret) + "\n")
	if len(t.ServerPublicKeys) > 0 {
		b.WriteString("  server_public_key:\n")
		for _, pubKey := range t.ServerPublicKeys {
			b.WriteString("    - " + strconv.Quote(pubKey) + "\n")
		}
	}

	if t.ProxyURL != "" {
		b.WriteString("\nproxy_url: " + strconv.Quote(t.ProxyURL) + "\n")
	}

	if t.RelayEnabled {
		b.WriteString("\nrelay:\n")
		b.WriteString("  enabled: true\n")
		b.WriteString("  listen_addr: " + strconv.Quote(t.RelayListenAddr) + "\n")
		b.WriteString("  max_connections: " + strconv.Itoa(t.RelayMaxConns) + "\n")
	}

	if t.ViaRelayNodeID != "" || t.ViaRelayAddr != "" {
		b.WriteString("\nrelay_via:\n")
		if t.ViaRelayNodeID != "" {
			b.WriteString("  node_id: " + strconv.Quote(t.ViaRelayNodeID) + "\n")
		}
		if t.ViaRelayAddr != "" {
			b.WriteString("  addr: " + strconv.Quote(t.ViaRelayAddr) + "\n")
		}
	}
	return b.String()
}

func decodeJSONBody(body io.Reader, dst any) error {
	dec := json.NewDecoder(io.LimitReader(body, maxRegisterBodyBytes))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func writeAPIJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, msg string) {
	writeAPIJSON(w, status, map[string]string{"error": msg})
}
