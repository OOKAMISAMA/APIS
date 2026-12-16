import { useCallback, useEffect, useState, type FormEvent } from "react";
import {
  AlertTriangle,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  CloudDownload,
  Copy,
  HardDrive,
  Info,
  Loader2,
  Package,
  RefreshCw,
  Server,
  ShieldAlert,
  ShieldCheck,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  type AgentReleasesSnapshotDTO,
  type ReleaseAssetDTO,
  type SystemVersionResponse,
} from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import {
  copyToClipboard,
  formatDateTime,
  formatUptime,
} from "@/pages/nodes/nodesApi";
import {
  formatBytes,
  formatVersionDisplay,
} from "@/pages/nodes/versionCompare";
import {
  formatReleaseSyncError,
  resolveDefaultSyncTargetLabel,
  validateSyncReleaseTag,
} from "./releaseSyncHelpers";

const EXPECTED_TARGETS: Array<{ os: string; arch: string; filename: string }> = [
  { os: "linux", arch: "amd64", filename: "apis-agent-linux-amd64" },
  { os: "linux", arch: "arm64", filename: "apis-agent-linux-arm64" },
];

function getChannelMeta(channel: string): { label: string; badge: string } {
  switch (channel) {
    case "stable":
      return { label: "Stable", badge: SEMANTIC_STYLES.emerald.badge };
    case "prerelease":
      return { label: "Prerelease", badge: SEMANTIC_STYLES.amber.badge };
    default:
      return { label: "Dev", badge: SEMANTIC_STYLES.slate.badge };
  }
}

function getSourceLabel(source: string): string {
  switch (source) {
    case "local":
      return "本地持久化目录 (APIS_DOWNLOADS_DIR)";
    case "builtin":
      return "容器内置目录 (/app/downloads)";
    default:
      return "未检测到托管资产";
  }
}

function truncateHash(hash: string): string {
  if (!hash || hash.length <= 20) return hash || "--";
  return `${hash.slice(0, 12)}...${hash.slice(-8)}`;
}

export function SystemVersionSection() {
  const [data, setData] = useState<SystemVersionResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [rescanning, setRescanning] = useState(false);
  const [syncing, setSyncing] = useState(false);
  const [showCustomTagInput, setShowCustomTagInput] = useState(false);
  const [customTag, setCustomTag] = useState("");
  const [tagValidationError, setTagValidationError] = useState<string | null>(
    null
  );
  const [rescanNotice, setRescanNotice] = useState<{
    tone: "emerald" | "amber" | "rose" | "blue";
    text: string;
  } | null>(null);
  const [copiedKey, setCopiedKey] = useState<string | null>(null);

  const loadVersion = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    setError(null);
    try {
      const res = await api.system.getVersion(signal);
      if (signal?.aborted) return;
      setData(res);
    } catch (err) {
      if (err instanceof DOMException && err.name === "AbortError") {
        return;
      }
      setError(
        err instanceof APIError ? err.message : "加载中央端版本与发布资产信息失败"
      );
    } finally {
      if (!signal?.aborted) {
        setLoading(false);
      }
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    void loadVersion(controller.signal);
    return () => controller.abort();
  }, [loadVersion]);

  const handleCopy = async (key: string, value: string) => {
    if (!value) return;
    const ok = await copyToClipboard(value);
    if (ok) {
      setCopiedKey(key);
      window.setTimeout(() => {
        setCopiedKey((prev) => (prev === key ? null : prev));
      }, 1800);
    }
  };

  const handleRescan = async () => {
    setRescanning(true);
    setRescanNotice(null);
    try {
      const nextSnap: AgentReleasesSnapshotDTO =
        await api.system.rescanAgentReleases();
      setData((prev) =>
        prev ? { ...prev, agent_releases: nextSnap } : prev
      );
      // Refresh full snapshot so fleet_summary recalculates against newly scanned assets.
      const full = await api.system.getVersion();
      setData(full);

      if (nextSnap.ready && nextSnap.signed) {
        setRescanNotice({
          tone: "emerald",
          text: `扫描完成：已就绪官方签名包 ${formatVersionDisplay(nextSnap.target_version)}（${nextSnap.assets.length} 个架构）`,
        });
      } else if (nextSnap.ready && !nextSnap.signed) {
        setRescanNotice({
          tone: "amber",
          text: `扫描完成：检测到未签名自编译包 ${formatVersionDisplay(nextSnap.target_version)}（仅 server_only 节点可用）`,
        });
      } else {
        setRescanNotice({
          tone: "amber",
          text: "扫描完成：当前目录暂无可用于远程升级的有效 Agent 二进制资产",
        });
      }
    } catch (err) {
      setRescanNotice({
        tone: "rose",
        text:
          err instanceof APIError ? err.message : "重新扫描下载目录失败，请重试",
      });
    } finally {
      setRescanning(false);
    }
  };

  const handleSyncFromGitHub = async (tagInput?: string) => {
    const rawTag = tagInput ?? (showCustomTagInput ? customTag : "");
    const checked = validateSyncReleaseTag(rawTag);
    if (!checked.valid) {
      setTagValidationError(checked.error ?? "Tag 格式非法");
      return;
    }
    setTagValidationError(null);
    setSyncing(true);
    setRescanNotice({
      tone: "blue",
      text: checked.normalized
        ? `正在从 GitHub Releases 同步 ${checked.normalized} 并执行离线 Ed25519 验签与双架构校验，请稍候...`
        : "正在从 GitHub Releases 同步对应版本并执行离线 Ed25519 验签与双架构校验，请稍候...",
    });

    try {
      const syncRes = await api.system.syncAgentReleases(
        checked.normalized ? { tag: checked.normalized } : undefined
      );
      setData((prev) =>
        prev ? { ...prev, agent_releases: syncRes.agent_releases } : prev
      );
      const full = await api.system.getVersion();
      setData(full);
      setCustomTag("");
      setShowCustomTagInput(false);

      setRescanNotice({
        tone: "emerald",
        text: `GitHub 同步成功：已完成 ${syncRes.synced_tag} 离线 Ed25519 验签并更新 ${syncRes.agent_releases.assets.length} 个架构二进制`,
      });
    } catch (err) {
      setRescanNotice({
        tone: "rose",
        text: formatReleaseSyncError(err),
      });
    } finally {
      setSyncing(false);
    }
  };

  const handleCustomTagSubmit = (e: FormEvent) => {
    e.preventDefault();
    void handleSyncFromGitHub(customTag);
  };

  if (loading && !data) {
    return (
      <div className="flex items-center justify-center gap-2 py-16 text-sm text-muted-foreground">
        <Loader2 className="h-5 w-5 animate-spin text-primary" />
        <span>正在加载中央端版本与发布资产索引...</span>
      </div>
    );
  }

  if (error && !data) {
    return (
      <div className="flex flex-col items-center gap-3 py-12 text-center">
        <XCircle className="h-6 w-6 text-rose-600 dark:text-rose-400" />
        <p className="text-sm text-rose-700 dark:text-rose-300">{error}</p>
        <Button
          type="button"
          variant="outline"
          size="sm"
          onClick={() => void loadVersion()}
          className="min-h-[44px] gap-1.5 sm:min-h-[36px]"
        >
          <RefreshCw className="h-3.5 w-3.5" />
          <span>重新加载</span>
        </Button>
      </div>
    );
  }

  if (!data) return null;

  const { server, agent_releases: releases, fleet_summary: fleet } = data;
  const channelMeta = getChannelMeta(server.channel);
  const commitDisplay =
    server.dirty && server.git_commit !== "unknown"
      ? `${server.git_commit}-dirty`
      : server.git_commit || "unknown";

  const assetByKey = new Map<string, ReleaseAssetDTO>();
  for (const asset of releases.assets ?? []) {
    assetByKey.set(`${asset.os}/${asset.arch}`, asset);
  }

  const hasInvalidSigWarning = (releases.warnings ?? []).some(
    (w) =>
      w.code === "invalid_release_signature" ||
      w.code === "invalid_release_pubkey" ||
      w.code === "manifest_checksum_mismatch"
  );

  const defaultSyncTarget = resolveDefaultSyncTargetLabel(server.version);
  const githubRepoDisplay = releases.github_repo || "OOKAMISAMA/APIS";
  const isBusy = rescanning || syncing;

  return (
    <div data-testid="system-version-section" className="space-y-6">
      {/* Header */}
      <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h2 className="text-base font-semibold text-foreground">
            系统与版本
          </h2>
          <p className="mt-0.5 text-xs text-muted-foreground">
            查看 APIS 中央端构建元信息、本地/内置 Agent 发布资产校验状态及离线 Ed25519 验签基线
          </p>
        </div>
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={loading}
          onClick={() => void loadVersion()}
          data-testid="system-version-refresh-btn"
          className="min-h-[44px] gap-1.5 self-start sm:min-h-[36px] sm:self-auto"
        >
          <RefreshCw className={cn("h-3.5 w-3.5", loading && "animate-spin")} />
          <span>刷新状态</span>
        </Button>
      </div>

      {/* Card 1: Central Server Build Info */}
      <div className="rounded-xl border border-border bg-background/60 p-4 sm:p-5">
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border/70 pb-3">
          <div className="flex items-center gap-2">
            <Server className="h-4 w-4 text-primary" aria-hidden="true" />
            <h3 className="text-sm font-semibold text-foreground">
              中央端构建信息 (apis-server)
            </h3>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <span
              data-testid="server-version-badge"
              className="rounded-md border border-border bg-card px-2.5 py-0.5 font-mono text-xs font-bold text-foreground"
            >
              {formatVersionDisplay(server.version)}
            </span>
            <span
              className={cn(
                "inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium",
                channelMeta.badge
              )}
            >
              {channelMeta.label}
            </span>
          </div>
        </div>

        <dl className="mt-4 grid grid-cols-1 gap-x-6 gap-y-3 text-xs sm:grid-cols-2 lg:grid-cols-3">
          <div>
            <dt className="text-[11px] text-muted-foreground">Git Commit</dt>
            <dd className="mt-1 flex items-center gap-1.5 font-mono text-foreground">
              <span>{commitDisplay}</span>
              {server.git_commit && server.git_commit !== "unknown" && (
                <button
                  type="button"
                  onClick={() => void handleCopy("commit", server.git_commit)}
                  title="复制 Git Commit"
                  aria-label="复制 Git Commit"
                  className="inline-flex h-6 w-6 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground"
                >
                  {copiedKey === "commit" ? (
                    <Check className="h-3.5 w-3.5 text-emerald-600 dark:text-emerald-400" />
                  ) : (
                    <Copy className="h-3.5 w-3.5" />
                  )}
                </button>
              )}
            </dd>
          </div>

          <div>
            <dt className="text-[11px] text-muted-foreground">构建时间</dt>
            <dd className="mt-1 font-mono text-foreground">
              {server.build_time ? formatDateTime(server.build_time) : "--"}
            </dd>
          </div>

          <div>
            <dt className="text-[11px] text-muted-foreground">Go 运行时</dt>
            <dd className="mt-1 font-mono text-foreground">
              {server.go_version || "--"}
            </dd>
          </div>

          <div>
            <dt className="text-[11px] text-muted-foreground">运行平台 / 架构</dt>
            <dd className="mt-1 font-mono text-foreground">
              {server.os}/{server.arch}
            </dd>
          </div>

          <div>
            <dt className="text-[11px] text-muted-foreground">运行时长 (Uptime)</dt>
            <dd className="mt-1 font-mono text-foreground">
              {formatUptime(server.uptime_sec)}
            </dd>
          </div>

          <div>
            <dt className="text-[11px] text-muted-foreground">启动时间</dt>
            <dd className="mt-1 font-mono text-foreground">
              {formatDateTime(server.started_at)}
            </dd>
          </div>
        </dl>

        {/* Fleet Version Summary Bar */}
        <div className="mt-4 flex flex-wrap items-center gap-2 border-t border-border/70 pt-3 text-[11px]">
          <span className="font-medium text-muted-foreground">全网节点对照：</span>
          <span className="rounded-md border border-border bg-card px-2 py-0.5 font-mono text-foreground">
            总计 {fleet.total}
          </span>
          <span className={cn("rounded-md px-2 py-0.5 font-mono", SEMANTIC_STYLES.emerald.badge)}>
            已最新 {fleet.up_to_date}
          </span>
          <span className={cn("rounded-md px-2 py-0.5 font-mono", SEMANTIC_STYLES.blue.badge)}>
            可升级 {fleet.upgradable}
          </span>
          {fleet.legacy_manual > 0 && (
            <span className={cn("rounded-md px-2 py-0.5 font-mono", SEMANTIC_STYLES.amber.badge)}>
              旧版需手动 {fleet.legacy_manual}
            </span>
          )}
          {fleet.unsupported > 0 && (
            <span className={cn("rounded-md px-2 py-0.5 font-mono", SEMANTIC_STYLES.slate.badge)}>
              受限/缺包 {fleet.unsupported}
            </span>
          )}
          {fleet.ahead > 0 && (
            <span className={cn("rounded-md px-2 py-0.5 font-mono", SEMANTIC_STYLES.slate.badge)}>
              领先 {fleet.ahead}
            </span>
          )}
          {fleet.unknown > 0 && (
            <span className={cn("rounded-md px-2 py-0.5 font-mono", SEMANTIC_STYLES.slate.badge)}>
              开发/未知 {fleet.unknown}
            </span>
          )}
        </div>
      </div>

      {/* Card 2: Hosted Agent Release Assets Matrix */}
      <div className="rounded-xl border border-border bg-background/60 p-4 sm:p-5">
        <div className="flex flex-col gap-3 border-b border-border/70 pb-3 sm:flex-row sm:items-center sm:justify-between">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <Package className="h-4 w-4 shrink-0 text-primary" aria-hidden="true" />
              <h3 className="text-sm font-semibold text-foreground">
                托管 Agent 发布资产矩阵
              </h3>
              {releases.ready ? (
                releases.signed ? (
                  <span
                    data-testid="release-signature-badge-signed"
                    className={cn(
                      "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                      SEMANTIC_STYLES.emerald.badge
                    )}
                  >
                    <ShieldCheck className="h-3 w-3" />
                    <span>Ed25519 离线已验签</span>
                  </span>
                ) : (
                  <span
                    data-testid="release-signature-badge-unsigned"
                    className={cn(
                      "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                      SEMANTIC_STYLES.amber.badge
                    )}
                  >
                    <ShieldAlert className="h-3 w-3" />
                    <span>未签名 · 仅 server_only 可用</span>
                  </span>
                )
              ) : (
                <span
                  data-testid="release-signature-badge-empty"
                  className={cn(
                    "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                    hasInvalidSigWarning
                      ? SEMANTIC_STYLES.rose.badge
                      : SEMANTIC_STYLES.slate.badge
                  )}
                >
                  <span>{hasInvalidSigWarning ? "验签失败 · 已阻断" : "未就绪"}</span>
                </span>
              )}
            </div>
            <p className="mt-1 text-xs text-muted-foreground">
              资产来源：{getSourceLabel(releases.source)} · 最近扫描：{formatDateTime(releases.scanned_at)}
            </p>
            {!releases.online_sync_enabled && (
              <p
                data-testid="online-sync-disabled-hint"
                className="mt-1 inline-flex items-center gap-1.5 text-[11px] text-muted-foreground"
              >
                <Info className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                <span>已通过环境变量关闭在线同步</span>
              </p>
            )}
          </div>

          <div className="flex flex-wrap items-center gap-2">
            {releases.online_sync_enabled && (
              <>
                <Button
                  type="button"
                  variant="default"
                  size="sm"
                  disabled={isBusy}
                  onClick={() => void handleSyncFromGitHub()}
                  data-testid="sync-github-releases-btn"
                  className="min-h-[44px] shrink-0 gap-1.5 sm:min-h-[36px]"
                >
                  {syncing ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <CloudDownload className="h-3.5 w-3.5" />
                  )}
                  <span>{syncing ? "同步与验签中..." : "从 GitHub 同步"}</span>
                </Button>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={isBusy}
                  onClick={() => {
                    setShowCustomTagInput((prev) => !prev);
                    setTagValidationError(null);
                  }}
                  data-testid="toggle-custom-sync-tag-btn"
                  aria-expanded={showCustomTagInput}
                  className="min-h-[44px] shrink-0 gap-1 sm:min-h-[36px]"
                >
                  <span>指定 Tag</span>
                  {showCustomTagInput ? (
                    <ChevronUp className="h-3.5 w-3.5" />
                  ) : (
                    <ChevronDown className="h-3.5 w-3.5" />
                  )}
                </Button>
              </>
            )}

            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={isBusy}
              onClick={() => void handleRescan()}
              data-testid="rescan-agent-releases-btn"
              className="min-h-[44px] shrink-0 gap-1.5 sm:min-h-[36px]"
            >
              <RefreshCw
                className={cn("h-3.5 w-3.5", rescanning && "animate-spin")}
              />
              <span>{rescanning ? "正在扫描..." : "重新扫描目录"}</span>
            </Button>
          </div>
        </div>

        {/* Optional Inline Custom Tag Sync Panel */}
        {releases.online_sync_enabled && showCustomTagInput && (
          <form
            onSubmit={handleCustomTagSubmit}
            data-testid="custom-sync-tag-panel"
            className="mt-3 rounded-lg border border-border bg-card/80 p-3 text-xs"
          >
            <div className="flex flex-col gap-2 sm:flex-row sm:items-center">
              <div className="min-w-0 flex-1">
                <label
                  htmlFor="github-release-sync-tag"
                  className="block text-[11px] font-medium text-foreground"
                >
                  指定 GitHub Release Tag（来源仓库：
                  <code className="ml-1 font-mono text-muted-foreground">
                    {githubRepoDisplay}
                  </code>
                  ）
                </label>
                <input
                  id="github-release-sync-tag"
                  data-testid="sync-github-tag-input"
                  type="text"
                  value={customTag}
                  disabled={syncing}
                  onChange={(e) => {
                    setCustomTag(e.target.value);
                    if (tagValidationError) setTagValidationError(null);
                  }}
                  placeholder={`留空默认同步 ${defaultSyncTarget}，或输入如 v1.4.0`}
                  className="mt-1.5 min-h-[44px] w-full rounded-md border border-input bg-background px-3 py-1.5 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring sm:min-h-[36px]"
                />
              </div>
              <div className="flex items-center gap-2 sm:self-end">
                <Button
                  type="submit"
                  size="sm"
                  disabled={isBusy}
                  data-testid="submit-custom-sync-tag-btn"
                  className="min-h-[44px] flex-1 gap-1.5 sm:min-h-[36px] sm:flex-initial"
                >
                  {syncing ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <CloudDownload className="h-3.5 w-3.5" />
                  )}
                  <span>开始同步</span>
                </Button>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  disabled={syncing}
                  onClick={() => {
                    setShowCustomTagInput(false);
                    setTagValidationError(null);
                  }}
                  className="min-h-[44px] sm:min-h-[36px]"
                >
                  收起
                </Button>
              </div>
            </div>
            {tagValidationError ? (
              <p className="mt-1.5 text-[11px] text-rose-600 dark:text-rose-400">
                {tagValidationError}
              </p>
            ) : (
              <p className="mt-1.5 text-[11px] text-muted-foreground">
                仅在手动点击时出站拉取，下载后强制校验维护者离线 Ed25519 签名（SHA256SUMS.sig）与双架构 SHA-256；校验失败时绝不覆盖本地现有资产。
              </p>
            )}
          </form>
        )}

        {/* Rescan / Sync Feedback Banner */}
        {rescanNotice && (
          <div
            role="status"
            data-testid="release-action-notice"
            className={cn(
              "mt-3 flex items-center gap-2 rounded-lg border px-3 py-2 text-xs",
              SEMANTIC_STYLES[rescanNotice.tone].bg,
              SEMANTIC_STYLES[rescanNotice.tone].border,
              SEMANTIC_STYLES[rescanNotice.tone].text
            )}
          >
            {syncing ? (
              <Loader2 className="h-4 w-4 shrink-0 animate-spin" />
            ) : (
              <Info className="h-4 w-4 shrink-0" />
            )}
            <span>{rescanNotice.text}</span>
          </div>
        )}

        {/* Prominent Amber Banner for Unsigned Self-Built Bundles (DP-1) */}
        {releases.ready && !releases.signed && (
          <div
            data-testid="unsigned-release-warning-banner"
            role="alert"
            className={cn(
              "mt-3 flex items-start gap-2.5 rounded-lg border p-3 text-xs",
              SEMANTIC_STYLES.amber.bg,
              SEMANTIC_STYLES.amber.border,
              SEMANTIC_STYLES.amber.text
            )}
          >
            <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
            <div className="space-y-1">
              <div className="font-semibold">
                当前托管包未带离线发布签名（SHA256SUMS.sig），仅 <code className="rounded bg-amber-500/20 px-1 font-mono">server_only</code> 节点可用
              </div>
              <p className="opacity-90">
                默认运行在 <code className="font-mono">verify_release_signature=strict</code> 模式的节点会强制拒绝未通过维护者离线 Ed25519 公钥签名的包（防中央端失陷投毒）。生产环境建议使用 GitHub Releases 官方带签名发布包（含 <code className="font-mono">agent-manifest.json</code> + <code className="font-mono">SHA256SUMS</code> + <code className="font-mono">SHA256SUMS.sig</code>）。
              </p>
            </div>
          </div>
        )}

        {/* Structured Scanner Warnings */}
        {(releases.warnings ?? []).length > 0 && (
          <div className="mt-3 space-y-2">
            {releases.warnings.map((w, idx) => {
              const isSevere =
                w.code === "invalid_release_signature" ||
                w.code === "invalid_release_pubkey" ||
                w.code === "checksum_mismatch" ||
                w.code === "manifest_checksum_mismatch" ||
                w.code === "symlink_rejected";
              const style = isSevere
                ? SEMANTIC_STYLES.rose
                : SEMANTIC_STYLES.amber;
              return (
                <div
                  key={`${w.code}-${idx}`}
                  className={cn(
                    "flex items-start gap-2 rounded-lg border px-3 py-2 text-xs",
                    style.bg,
                    style.border,
                    style.text
                  )}
                >
                  {isSevere ? (
                    <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
                  ) : (
                    <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
                  )}
                  <div className="min-w-0 flex-1">
                    <span className="mr-1.5 rounded bg-background/60 px-1.5 py-0.5 font-mono text-[10px]">
                      {w.code}
                    </span>
                    <span>{w.message}</span>
                  </div>
                </div>
              );
            })}
          </div>
        )}

        {/* Public Key Fingerprint Metadata */}
        {releases.release_pubkey_fingerprint && (
          <div className="mt-3 flex flex-wrap items-center gap-2 rounded-lg border border-border/70 bg-card/70 px-3 py-2 text-[11px] text-muted-foreground">
            <span className="font-medium text-foreground">离线发布公钥指纹：</span>
            <code className="overflow-x-auto font-mono text-foreground">
              {truncateHash(releases.release_pubkey_fingerprint)}
            </code>
            <button
              type="button"
              onClick={() =>
                void handleCopy("pubkey", releases.release_pubkey_fingerprint)
              }
              title="复制完整公钥 SHA-256 指纹"
              className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[11px] text-primary hover:bg-primary/10"
            >
              {copiedKey === "pubkey" ? (
                <>
                  <Check className="h-3 w-3 text-emerald-600 dark:text-emerald-400" />
                  <span>已复制</span>
                </>
              ) : (
                <>
                  <Copy className="h-3 w-3" />
                  <span>复制</span>
                </>
              )}
            </button>
          </div>
        )}

        {/* Architecture Matrix Cards */}
        <div className="mt-4 grid grid-cols-1 gap-3 lg:grid-cols-2">
          {EXPECTED_TARGETS.map((target) => {
            const key = `${target.os}/${target.arch}`;
            const asset = assetByKey.get(key);
            return (
              <div
                key={key}
                data-testid={`release-asset-card-${target.arch}`}
                className="rounded-lg border border-border bg-card/80 p-3.5"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-2">
                    <HardDrive className="h-4 w-4 text-muted-foreground" />
                    <span className="font-mono text-xs font-semibold text-foreground">
                      {key}
                    </span>
                  </div>
                  {asset ? (
                    <span
                      className={cn(
                        "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                        asset.signed
                          ? SEMANTIC_STYLES.emerald.badge
                          : SEMANTIC_STYLES.amber.badge
                      )}
                    >
                      {asset.signed ? (
                        <>
                          <CheckCircle2 className="h-3 w-3" />
                          <span>已就绪 · 已签名</span>
                        </>
                      ) : (
                        <>
                          <AlertTriangle className="h-3 w-3" />
                          <span>未签名 · 仅 server_only</span>
                        </>
                      )}
                    </span>
                  ) : (
                    <span
                      className={cn(
                        "inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium",
                        SEMANTIC_STYLES.slate.badge
                      )}
                    >
                      缺失
                    </span>
                  )}
                </div>

                {asset ? (
                  <dl className="mt-3 space-y-1.5 text-xs">
                    <div className="flex items-center justify-between gap-2">
                      <dt className="text-muted-foreground">版本号</dt>
                      <dd className="font-mono font-semibold text-foreground">
                        {formatVersionDisplay(asset.version)}
                      </dd>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <dt className="text-muted-foreground">文件名</dt>
                      <dd className="truncate font-mono text-foreground">
                        {asset.filename}
                      </dd>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <dt className="text-muted-foreground">文件体积</dt>
                      <dd className="font-mono text-foreground">
                        {formatBytes(asset.size_bytes)}
                      </dd>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <dt className="text-muted-foreground">SHA-256</dt>
                      <dd className="flex items-center gap-1 font-mono text-foreground">
                        <span title={asset.sha256}>
                          {truncateHash(asset.sha256)}
                        </span>
                        <button
                          type="button"
                          onClick={() =>
                            void handleCopy(`sha-${key}`, asset.sha256)
                          }
                          title="复制完整 SHA-256"
                          aria-label={`复制 ${key} SHA-256`}
                          className="inline-flex h-6 w-6 items-center justify-center rounded text-muted-foreground hover:bg-accent hover:text-foreground"
                        >
                          {copiedKey === `sha-${key}` ? (
                            <Check className="h-3.5 w-3.5 text-emerald-600 dark:text-emerald-400" />
                          ) : (
                            <Copy className="h-3.5 w-3.5" />
                          )}
                        </button>
                      </dd>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <dt className="text-muted-foreground">来源目录</dt>
                      <dd className="truncate font-mono text-[11px] text-muted-foreground">
                        {asset.source_dir}
                      </dd>
                    </div>
                  </dl>
                ) : (
                  <p className="mt-3 text-xs text-muted-foreground">
                    未找到通过校验的 <code className="font-mono">{target.filename}</code>，无法向 {key} 节点分发升级包。
                  </p>
                )}
              </div>
            );
          })}
        </div>

        {/* Missing Architecture Placement Guidance */}
        {(releases.missing_arches ?? []).length > 0 && (
          <div className="mt-4 rounded-lg border border-dashed border-border bg-muted/30 p-3.5 text-xs">
            <div className="font-medium text-foreground">
              缺失架构部署指引（缺失：{releases.missing_arches.join("、")}）
            </div>
            <p className="mt-1 text-muted-foreground">
              将对应版本的双架构静态 Agent 二进制与校验文件放入中央端持久化目录（默认 <code className="font-mono">./data/downloads</code>，容器内映射为 <code className="font-mono">/data/downloads</code>），然后点击右上角「重新扫描目录」即可热生效，无需重启服务端：
            </p>
            <div className="mt-2 overflow-x-auto rounded-md border border-border bg-slate-950 p-2.5 font-mono text-[11px] leading-relaxed text-slate-100">
              <pre className="whitespace-pre">
{`# 放入完整官方发布包（支持 strict 与 server_only 节点）
/data/downloads/
├── apis-agent-linux-amd64
├── apis-agent-linux-arm64
├── agent-manifest.json
├── SHA256SUMS
└── SHA256SUMS.sig`}
              </pre>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}
