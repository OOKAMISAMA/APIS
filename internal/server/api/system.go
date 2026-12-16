package api

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/OOKAMISAMA/APIS/internal/buildinfo"
	"github.com/OOKAMISAMA/APIS/internal/protocol"
	"github.com/OOKAMISAMA/APIS/internal/server/releases"
)

// ServerBuildInfoDTO describes the running central server build and runtime metadata.
type ServerBuildInfoDTO struct {
	buildinfo.Info
	StartedAt time.Time `json:"started_at"`
	UptimeSec int64     `json:"uptime_sec"`
}

// FleetVersionSummary aggregates node version comparison states across all managed nodes.
type FleetVersionSummary struct {
	Total        int `json:"total"`
	UpToDate     int `json:"up_to_date"`
	Upgradable   int `json:"upgradable"`
	Ahead        int `json:"ahead"`
	LegacyManual int `json:"legacy_manual"`
	Unsupported  int `json:"unsupported"`
	Unknown      int `json:"unknown"`
	Upgrading    int `json:"upgrading"`
}

// SystemVersionResponse is returned by GET /api/v1/system/version (admin authenticated).
type SystemVersionResponse struct {
	Server        ServerBuildInfoDTO  `json:"server"`
	AgentReleases releases.Snapshot   `json:"agent_releases"`
	FleetSummary  FleetVersionSummary `json:"fleet_summary"`
}

const (
	versionStatusUpToDate           = "up_to_date"
	versionStatusUpgradable         = "upgradable"
	versionStatusUnsignedBlocked    = "unsigned_blocked"
	versionStatusAhead              = "ahead"
	versionStatusLegacyManual       = "legacy_manual"
	versionStatusSelfUpdateDisabled = "self_update_disabled"
	versionStatusAssetMissing       = "asset_missing"
	versionStatusDevOrUnknown       = "dev_or_unknown"
)

func (s *Server) handleGetSystemVersion(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	uptimeSec := int64(now.Sub(s.startedAt).Seconds())
	if uptimeSec < 0 {
		uptimeSec = 0
	}

	serverInfo := buildinfo.Current()
	relSnap := s.enrichReleaseSnapshot(s.releases.Current())

	nodes, err := s.listMergedNodes(r.Context())
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to load node version summary")
		return
	}

	fleet := summarizeFleetVersions(nodes, relSnap, serverInfo.Version)

	writeAPIJSON(w, http.StatusOK, SystemVersionResponse{
		Server: ServerBuildInfoDTO{
			Info:      serverInfo,
			StartedAt: s.startedAt,
			UptimeSec: uptimeSec,
		},
		AgentReleases: relSnap,
		FleetSummary:  fleet,
	})
}

func (s *Server) handleRescanAgentReleases(w http.ResponseWriter, r *http.Request) {
	if !s.requireSameOriginMutation(w, r) {
		return
	}
	snap := s.enrichReleaseSnapshot(s.releases.Rescan())
	writeAPIJSON(w, http.StatusOK, snap)
}

// SyncAgentReleasesRequest is the optional JSON body accepted by POST /api/v1/system/agent-releases/sync.
type SyncAgentReleasesRequest struct {
	Tag string `json:"tag,omitempty"`
}

func (s *Server) handleSyncAgentReleases(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	if !s.requireSameOriginMutation(w, r) {
		return
	}
	if s.releaseSyncer == nil || !s.releaseSyncer.Enabled() {
		writeAPIJSON(w, http.StatusForbidden, map[string]string{
			"error": "已通过环境变量 APIS_DISABLE_ONLINE_RELEASE_SYNC 关闭在线同步",
			"code":  "online_release_sync_disabled",
		})
		return
	}

	var req SyncAgentReleasesRequest
	if err := decodeJSONBody(r.Body, &req); err != nil && !errors.Is(err, io.EOF) {
		writeAPIJSON(w, http.StatusBadRequest, map[string]string{
			"error": "请求体 JSON 格式无效",
			"code":  "invalid_request_body",
		})
		return
	}

	res, err := s.releaseSyncer.Sync(r.Context(), req.Tag)
	if err != nil {
		if se, ok := releases.AsSyncError(err); ok {
			status := se.HTTPStatus
			if status <= 0 {
				status = http.StatusBadGateway
			}
			writeAPIJSON(w, status, map[string]string{
				"error": se.Message,
				"code":  se.Code,
			})
			return
		}
		writeAPIJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "同步 GitHub Releases 失败",
			"code":  "release_sync_failed",
		})
		return
	}

	res.AgentReleases = s.enrichReleaseSnapshot(res.AgentReleases)
	writeAPIJSON(w, http.StatusOK, res)
}

func (s *Server) enrichReleaseSnapshot(snap releases.Snapshot) releases.Snapshot {
	if s.releaseSyncer != nil {
		snap.OnlineSyncEnabled = s.releaseSyncer.Enabled()
		if snap.GitHubRepo == "" {
			snap.GitHubRepo = s.releaseSyncer.GitHubRepo()
		}
	} else {
		snap.OnlineSyncEnabled = false
	}
	return snap
}

func summarizeFleetVersions(nodes []NodeResponse, rel releases.Snapshot, serverVersion string) FleetVersionSummary {
	summary := FleetVersionSummary{Total: len(nodes)}
	for _, n := range nodes {
		if n.ActiveUpgrade != nil {
			summary.Upgrading++
		}
		status := classifyNodeVersionStatus(n, rel, serverVersion)
		switch status {
		case versionStatusUpToDate:
			summary.UpToDate++
		case versionStatusUpgradable:
			summary.Upgradable++
		case versionStatusAhead:
			summary.Ahead++
		case versionStatusLegacyManual:
			summary.LegacyManual++
		case versionStatusUnsignedBlocked, versionStatusSelfUpdateDisabled, versionStatusAssetMissing:
			summary.Unsupported++
		default:
			summary.Unknown++
		}
	}
	return summary
}

func classifyNodeVersionStatus(node NodeResponse, rel releases.Snapshot, serverVersion string) string {
	effectiveOS := strings.ToLower(strings.TrimSpace(node.OSName))
	effectiveArch := strings.ToLower(strings.TrimSpace(node.Arch))
	if effectiveOS == "" && (effectiveArch == "amd64" || effectiveArch == "arm64") {
		effectiveOS = "linux"
	}

	var (
		targetVersion string
		hasAsset      bool
		assetSigned   bool
	)
	if rel.Ready {
		for _, a := range rel.Assets {
			if a.OS == effectiveOS && a.Arch == effectiveArch {
				targetVersion = a.Version
				hasAsset = true
				assetSigned = a.Signed
				break
			}
		}
		if targetVersion == "" {
			targetVersion = rel.TargetVersion
		}
	}
	if targetVersion == "" {
		targetVersion = serverVersion
	}

	if buildinfo.IsDevVersion(node.AgentVersion) || buildinfo.IsDevVersion(targetVersion) {
		return versionStatusDevOrUnknown
	}

	cmp, err := buildinfo.CompareVersions(node.AgentVersion, targetVersion)
	if err != nil {
		return versionStatusDevOrUnknown
	}
	if cmp == 0 {
		return versionStatusUpToDate
	}
	if cmp > 0 {
		return versionStatusAhead
	}

	// Node is behind targetVersion.
	if !containsString(node.Capabilities, protocol.CapSelfUpdateV1) {
		return versionStatusLegacyManual
	}
	if node.SelfUpdate != nil && !node.SelfUpdate.Supported {
		return versionStatusSelfUpdateDisabled
	}
	if !hasAsset {
		return versionStatusAssetMissing
	}

	verifyPolicy := protocol.SelfUpdateVerifyStrict
	if node.SelfUpdate != nil && strings.TrimSpace(node.SelfUpdate.VerifyReleaseSig) != "" {
		verifyPolicy = strings.ToLower(strings.TrimSpace(node.SelfUpdate.VerifyReleaseSig))
	}
	if !assetSigned && verifyPolicy != protocol.SelfUpdateVerifyServerOnly {
		return versionStatusUnsignedBlocked
	}
	return versionStatusUpgradable
}
