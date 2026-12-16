import React, { useEffect, useMemo, useState } from "react";
import {
  AlertTriangle,
  ArrowUpCircle,
  Check,
  ChevronDown,
  ChevronUp,
  Copy,
  Loader2,
  Radio,
  Server,
  ShieldAlert,
  ShieldCheck,
  SlidersHorizontal,
  X,
} from "lucide-react";
import {
  api,
  APIError,
  type AgentUpgradeDTO,
  type BatchNodeValidationErrorDTO,
  type BatchUpgradeDetailResponse,
  type BlockingNodeInfoDTO,
  type SystemVersionResponse,
} from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import {
  copyToClipboard,
  type ExtendedNodeDTO,
} from "@/pages/nodes/nodesApi";
import { formatVersionDisplay } from "@/pages/nodes/versionCompare";
import {
  buildBatchWavePlan,
  formatUpgradeErrorDiagnosis,
} from "@/pages/nodes/upgradeHelpers";

interface UpgradeNodesModalProps {
  open: boolean;
  selectedNodes: ExtendedNodeDTO[];
  allNodes: ExtendedNodeDTO[];
  systemVersion: SystemVersionResponse | null;
  onClose: () => void;
  onStarted: (result: {
    mode: "single" | "batch";
    upgrade?: AgentUpgradeDTO;
    batchResult?: BatchUpgradeDetailResponse;
  }) => void;
}

export const UpgradeNodesModal: React.FC<UpgradeNodesModalProps> = ({
  open,
  selectedNodes,
  allNodes,
  systemVersion,
  onClose,
  onStarted,
}) => {
  const [maxConcurrency, setMaxConcurrency] = useState(3);
  const [busyPolicy, setBusyPolicy] = useState<"reject" | "drain">("reject");
  const [failurePolicy, setFailurePolicy] = useState<"continue" | "pause_on_error">("continue");
  const [confirmRelayImpact, setConfirmRelayImpact] = useState(false);
  const [allowDowngrade, setAllowDowngrade] = useState(false);
  const [confirmDowngrade, setConfirmDowngrade] = useState(false);
  const [allowDevOverwrite, setAllowDevOverwrite] = useState(false);
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const [copiedSha, setCopiedSha] = useState(false);

  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState<{
    message: string;
    code?: string;
    blockingNodes?: BlockingNodeInfoDTO[];
    nodeErrors?: BatchNodeValidationErrorDTO[];
  } | null>(null);

  useEffect(() => {
    if (!open) return;
    setMaxConcurrency(3);
    setBusyPolicy("reject");
    setFailurePolicy("continue");
    setConfirmRelayImpact(false);
    setAllowDowngrade(false);
    setConfirmDowngrade(false);
    setAllowDevOverwrite(false);
    setAdvancedOpen(false);
    setSubmitError(null);
    setCopiedSha(false);
  }, [open, selectedNodes]);

  useEffect(() => {
    if (!open) return undefined;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !submitting) onClose();
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [open, submitting, onClose]);

  const plan = useMemo(
    () =>
      buildBatchWavePlan(
        selectedNodes,
        allNodes,
        systemVersion?.agent_releases,
        systemVersion?.server.version
      ),
    [selectedNodes, allNodes, systemVersion]
  );

  if (!open) return null;

  const releases = systemVersion?.agent_releases ?? null;
  const isBatchMode = plan.eligible.length > 1;
  const primaryAsset = releases?.assets?.[0] ?? null;

  const relayGateSatisfied = !plan.requiresRelayConfirm || confirmRelayImpact;
  const downgradeGateSatisfied =
    !plan.needsDowngradeConfirm || (allowDowngrade && confirmDowngrade);
  const devOverwriteGateSatisfied = !plan.needsDevOverwrite || allowDevOverwrite;

  const canSubmit =
    !submitting &&
    plan.eligible.length > 0 &&
    relayGateSatisfied &&
    downgradeGateSatisfied &&
    devOverwriteGateSatisfied;

  const handleCopySha = async (sha: string) => {
    const ok = await copyToClipboard(sha);
    if (ok) {
      setCopiedSha(true);
      window.setTimeout(() => setCopiedSha(false), 1800);
    }
  };

  const handleSubmit = async () => {
    if (!canSubmit) return;
    setSubmitting(true);
    setSubmitError(null);

    try {
      if (plan.eligible.length === 1) {
        const target = plan.eligible[0];
        const upg = await api.upgrades.startNode(target.id, {
          target_version: plan.targetVersion || undefined,
          busy_policy: busyPolicy,
          allow_downgrade: plan.needsDowngradeConfirm ? allowDowngrade : undefined,
          confirm_downgrade: plan.needsDowngradeConfirm ? confirmDowngrade : undefined,
          allow_dev_overwrite: plan.needsDevOverwrite ? allowDevOverwrite : undefined,
          confirm_relay_impact: plan.requiresRelayConfirm ? confirmRelayImpact : undefined,
        });
        onStarted({ mode: "single", upgrade: upg });
        onClose();
      } else {
        const batchResult = await api.upgrades.startBatch({
          node_ids: plan.eligible.map((n) => n.id),
          target_version: plan.targetVersion || undefined,
          max_concurrency: maxConcurrency,
          failure_policy: failurePolicy,
          busy_policy: busyPolicy,
          allow_downgrade: plan.needsDowngradeConfirm ? allowDowngrade : undefined,
          confirm_downgrade: plan.needsDowngradeConfirm ? confirmDowngrade : undefined,
          allow_dev_overwrite: plan.needsDevOverwrite ? allowDevOverwrite : undefined,
          confirm_relay_impact: plan.requiresRelayConfirm ? confirmRelayImpact : undefined,
        });
        onStarted({ mode: "batch", batchResult });
        onClose();
      }
    } catch (err) {
      if (err instanceof APIError) {
        const details =
          err.details && typeof err.details === "object"
            ? (err.details as Record<string, unknown>)
            : null;
        const blockingNodes = Array.isArray(details?.blocking_nodes)
          ? (details.blocking_nodes as BlockingNodeInfoDTO[])
          : undefined;
        const nodeErrors = Array.isArray(details?.node_errors)
          ? (details.node_errors as BatchNodeValidationErrorDTO[])
          : undefined;
        const diag = formatUpgradeErrorDiagnosis(err.code, err.message);
        setSubmitError({
          code: err.code,
          message: diag.detail ? `${diag.title}（${diag.detail}）` : diag.title,
          blockingNodes,
          nodeErrors,
        });
      } else {
        setSubmitError({
          message: "发起远程升级失败，请检查网络连接后重试",
        });
      }
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-4"
      role="dialog"
      aria-modal="true"
      aria-label="确认远程升级 Agent"
      data-testid="upgrade-nodes-modal"
    >
      <div
        className="fixed inset-0 bg-slate-950/70 backdrop-blur-[2px]"
        onClick={() => {
          if (!submitting) onClose();
        }}
      />

      <div className="relative z-10 flex max-h-[92vh] w-full max-w-2xl flex-col overflow-hidden rounded-2xl border border-border bg-card shadow-2xl">
        {/* Header */}
        <div className="flex items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
          <div className="min-w-0">
            <div className="flex items-center gap-2">
              <ArrowUpCircle className="h-5 w-5 shrink-0 text-blue-500" />
              <h2 className="truncate text-sm font-bold text-foreground sm:text-base">
                {isBatchMode
                  ? `批量远程升级 Agent（${plan.eligible.length} 台）`
                  : plan.eligible.length === 1
                    ? `远程升级节点：${plan.eligible[0].name}`
                    : "远程升级 Agent 预检"}
              </h2>
            </div>
            <p className="mt-0.5 text-xs text-muted-foreground">
              采用零信任离线验签与双预检流水线；升级期间自动保护活跃命令与 Relay 拓扑链路
            </p>
          </div>
          <button
            type="button"
            disabled={submitting}
            onClick={onClose}
            aria-label="关闭升级确认弹窗"
            className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground disabled:opacity-50 sm:min-h-[32px] sm:min-w-[32px]"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* Body */}
        <div className="min-h-0 flex-1 space-y-4 overflow-y-auto p-4 sm:p-5">
          {/* Target Release Summary + Signature Status */}
          <div className="rounded-xl border border-border bg-background/60 p-3.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-2">
                <span className="text-xs font-semibold text-foreground">
                  目标发布版本
                </span>
                <span className="rounded-md border border-blue-500/35 bg-blue-500/10 px-2 py-0.5 font-mono text-xs font-semibold text-blue-600 dark:text-blue-300">
                  {formatVersionDisplay(plan.targetVersion)}
                </span>
              </div>

              {releases?.ready ? (
                releases.signed ? (
                  <span
                    className={cn(
                      "inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-[11px] font-medium",
                      SEMANTIC_STYLES.emerald.badge
                    )}
                  >
                    <ShieldCheck className="h-3.5 w-3.5" />
                    <span>离线 Ed25519 签名已验证</span>
                  </span>
                ) : (
                  <span
                    data-testid="upgrade-modal-unsigned-badge"
                    className={cn(
                      "inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-[11px] font-medium",
                      SEMANTIC_STYLES.amber.badge
                    )}
                  >
                    <ShieldAlert className="h-3.5 w-3.5" />
                    <span>未签名 · 仅 server_only 节点可用</span>
                  </span>
                )
              ) : (
                <span
                  className={cn(
                    "inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-[11px] font-medium",
                    SEMANTIC_STYLES.rose.badge
                  )}
                >
                  <ShieldAlert className="h-3.5 w-3.5" />
                  <span>未托管有效升级包</span>
                </span>
              )}
            </div>

            {releases?.assets && releases.assets.length > 0 && (
              <div className="mt-2.5 space-y-1.5 border-t border-border/70 pt-2.5">
                {releases.assets.map((asset) => (
                  <div
                    key={`${asset.os}-${asset.arch}`}
                    className="flex flex-wrap items-center justify-between gap-2 text-[11px]"
                  >
                    <span className="font-mono text-muted-foreground">
                      {asset.os}/{asset.arch} · {asset.filename}
                    </span>
                    <button
                      type="button"
                      onClick={() => void handleCopySha(asset.sha256)}
                      title={`复制完整 SHA-256: ${asset.sha256}`}
                      className="inline-flex items-center gap-1 rounded border border-border bg-muted/50 px-1.5 py-0.5 font-mono text-[10px] text-foreground hover:bg-accent"
                    >
                      <span>SHA256: {asset.sha256.slice(0, 16)}...</span>
                      {copiedSha && primaryAsset?.sha256 === asset.sha256 ? (
                        <Check className="h-3 w-3 text-emerald-500" />
                      ) : (
                        <Copy className="h-3 w-3 text-muted-foreground" />
                      )}
                    </button>
                  </div>
                ))}
              </div>
            )}

            {plan.hasUnsignedRelease && (
              <div className="mt-2.5 flex items-start gap-2 rounded-lg border border-amber-500/40 bg-amber-500/10 px-2.5 py-2 text-[11px] text-amber-700 dark:text-amber-300">
                <ShieldAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                <span>
                  当前托管包未附带离线发布签名（<code>SHA256SUMS.sig</code>），仅本地配置{" "}
                  <code>verify_release_signature: server_only</code> 的节点允许升级，
                  <code>strict</code> 节点已自动跳过。
                </span>
              </div>
            )}
          </div>

          {/* Wave 1 & Wave 2 Topology Execution Preview */}
          <div className="space-y-2.5">
            <div className="flex items-center justify-between">
              <span className="text-xs font-semibold text-foreground">
                拓扑波次编排预览（可执行 {plan.eligible.length} 台
                {plan.skipped.length > 0 ? ` · 跳过 ${plan.skipped.length} 台` : ""}）
              </span>
            </div>

            {/* Wave 1 */}
            {plan.wave1.length > 0 && (
              <div
                data-testid="upgrade-wave1-preview"
                className="rounded-xl border border-border bg-background/50 p-3"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-1.5 text-xs font-semibold text-foreground">
                    <Server className="h-3.5 w-3.5 text-blue-500" />
                    <span>
                      Wave 1 · 直连 / 代理 / 下游叶子节点（{plan.wave1.length} 台）
                    </span>
                  </div>
                  {plan.wave1.length > 1 && (
                    <div className="flex items-center gap-1.5 text-[11px] text-muted-foreground">
                      <span>并发度：</span>
                      <div className="inline-flex rounded-md border border-border bg-card p-0.5">
                        {[1, 2, 3, 4, 5].map((n) => (
                          <button
                            key={n}
                            type="button"
                            onClick={() => setMaxConcurrency(n)}
                            data-testid={`wave1-concurrency-${n}`}
                            className={cn(
                              "min-h-[32px] min-w-[28px] rounded px-2 font-mono text-xs font-medium transition-colors sm:min-h-[24px]",
                              maxConcurrency === n
                                ? "bg-primary text-primary-foreground"
                                : "text-muted-foreground hover:text-foreground"
                            )}
                          >
                            {n}
                          </button>
                        ))}
                      </div>
                    </div>
                  )}
                </div>

                <div className="mt-2 flex flex-wrap gap-1.5">
                  {plan.wave1.map((n) => (
                    <span
                      key={n.id}
                      className="inline-flex items-center gap-1.5 rounded-md border border-border bg-card px-2 py-1 font-mono text-[11px] text-foreground"
                    >
                      <span>{n.name}</span>
                      <span className="text-muted-foreground">
                        {formatVersionDisplay(n.agent_version)}
                      </span>
                      {n.arch && (
                        <span className="rounded bg-muted px-1 text-[10px] text-muted-foreground">
                          {n.arch}
                        </span>
                      )}
                    </span>
                  ))}
                </div>
              </div>
            )}

            {/* Wave 2 (Relays) */}
            {plan.wave2.length > 0 && (
              <div
                data-testid="upgrade-wave2-preview"
                className="rounded-xl border border-amber-500/40 bg-amber-500/5 p-3"
              >
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-1.5 text-xs font-semibold text-amber-700 dark:text-amber-300">
                    <Radio className="h-3.5 w-3.5" />
                    <span>
                      Wave 2 · Relay 中继节点（{plan.wave2.length} 台 · 强制串行并发度 = 1）
                    </span>
                  </div>
                </div>
                <p className="mt-1 text-[11px] text-muted-foreground">
                  将等待全部 Wave 1 下游节点升级收敛且下游无活跃命令后，逐台串行升级 Relay。
                </p>

                <div className="mt-2 flex flex-wrap gap-1.5">
                  {plan.wave2.map((n) => (
                    <span
                      key={n.id}
                      className="inline-flex items-center gap-1.5 rounded-md border border-amber-500/35 bg-card px-2 py-1 font-mono text-[11px] text-foreground"
                    >
                      <Radio className="h-3 w-3 text-amber-500" />
                      <span>{n.name}</span>
                      <span className="text-muted-foreground">
                        {formatVersionDisplay(n.agent_version)}
                      </span>
                    </span>
                  ))}
                </div>
              </div>
            )}

            {/* Relay Impact Mandatory Risk Confirmation */}
            {plan.requiresRelayConfirm && (
              <div
                data-testid="upgrade-relay-impact-warning"
                className="space-y-2.5 rounded-xl border border-amber-500/50 bg-amber-500/10 p-3.5 text-xs text-amber-800 dark:text-amber-200"
              >
                <div className="flex items-start gap-2">
                  <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" />
                  <div className="space-y-1">
                    <div className="font-semibold">
                      Relay 中继升级链路影响警示（受影响下游 {plan.impactedDownstream.length} 台）
                    </div>
                    <p className="text-[11px] leading-relaxed">
                      升级 Relay 节点重启期间，其挂载的下游节点将短暂进入{" "}
                      <code>relay_lost</code> 状态约 5~15 秒，待中继拉起后自动重连恢复。
                    </p>
                    {plan.impactedDownstream.length > 0 && (
                      <div className="flex flex-wrap gap-1 pt-1">
                        {plan.impactedDownstream.map((item) => (
                          <span
                            key={`${item.relayId}-${item.childId}`}
                            className="rounded border border-amber-500/40 bg-background/80 px-1.5 py-0.5 font-mono text-[10px] text-foreground"
                          >
                            {item.childName} (经 {item.relayName})
                          </span>
                        ))}
                      </div>
                    )}
                  </div>
                </div>

                <label className="flex cursor-pointer items-center gap-2 rounded-lg border border-amber-500/40 bg-background/80 px-3 py-2 text-xs font-medium text-foreground">
                  <input
                    type="checkbox"
                    checked={confirmRelayImpact}
                    onChange={(e) => setConfirmRelayImpact(e.target.checked)}
                    data-testid="confirm-relay-impact-checkbox"
                    className="h-4 w-4 shrink-0 rounded border-amber-500 accent-amber-500"
                  />
                  <span>
                    我已知晓升级中继节点会导致上述下游链路短暂中断 5~15 秒，确认继续
                  </span>
                </label>
              </div>
            )}

            {/* Skipped Nodes List */}
            {plan.skipped.length > 0 && (
              <div className="rounded-xl border border-border bg-muted/30 p-3">
                <div className="text-xs font-semibold text-muted-foreground">
                  已自动跳过（{plan.skipped.length} 台不符合远程升级条件）
                </div>
                <ul className="mt-2 space-y-1.5 text-[11px]">
                  {plan.skipped.map((item) => (
                    <li
                      key={item.node.id}
                      className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-border/70 bg-card px-2.5 py-1.5"
                    >
                      <span className="font-mono font-medium text-foreground">
                        {item.node.name}
                      </span>
                      <span className="text-muted-foreground">{item.reason}</span>
                    </li>
                  ))}
                </ul>
              </div>
            )}

            {plan.eligible.length === 0 && (
              <div className="rounded-xl border border-rose-500/40 bg-rose-500/10 p-3.5 text-xs text-rose-700 dark:text-rose-300">
                所选节点中没有可直接执行远程升级的目标，请检查上述跳过原因或改用手动原地升级指引。
              </div>
            )}
          </div>

          {/* Conditional Downgrade / Dev Overwrite Explicit Consent */}
          {(plan.needsDowngradeConfirm || plan.needsDevOverwrite) && (
            <div className="space-y-2.5 rounded-xl border border-rose-500/40 bg-rose-500/10 p-3.5 text-xs text-rose-700 dark:text-rose-300">
              <div className="font-semibold">高危版本变更确认</div>
              {plan.needsDowngradeConfirm && (
                <div className="space-y-2">
                  <label className="flex cursor-pointer items-center gap-2 text-foreground">
                    <input
                      type="checkbox"
                      checked={allowDowngrade}
                      onChange={(e) => {
                        setAllowDowngrade(e.target.checked);
                        if (!e.target.checked) setConfirmDowngrade(false);
                      }}
                      className="h-4 w-4 rounded accent-rose-500"
                    />
                    <span>允许版本降级（节点本地已开启 upgrade.allow_downgrade）</span>
                  </label>
                  {allowDowngrade && (
                    <label className="flex cursor-pointer items-center gap-2 text-foreground">
                      <input
                        type="checkbox"
                        checked={confirmDowngrade}
                        onChange={(e) => setConfirmDowngrade(e.target.checked)}
                        className="h-4 w-4 rounded accent-rose-500"
                      />
                      <span>二次确认：我确认要将目标节点降级至旧版本</span>
                    </label>
                  )}
                </div>
              )}
              {plan.needsDevOverwrite && (
                <label className="flex cursor-pointer items-center gap-2 text-foreground">
                  <input
                    type="checkbox"
                    checked={allowDevOverwrite}
                    onChange={(e) => setAllowDevOverwrite(e.target.checked)}
                    className="h-4 w-4 rounded accent-amber-500"
                  />
                  <span>
                    允许覆盖开发版 / 未知版本节点（<code>allow_dev_overwrite</code>）
                  </span>
                </label>
              )}
            </div>
          )}

          {/* Collapsible Advanced Options */}
          <div className="rounded-xl border border-border bg-background/50">
            <button
              type="button"
              onClick={() => setAdvancedOpen((prev) => !prev)}
              data-testid="upgrade-advanced-toggle"
              className="flex min-h-[44px] w-full items-center justify-between px-3.5 py-2 text-xs font-medium text-foreground hover:bg-accent/40 sm:min-h-[38px]"
            >
              <span className="inline-flex items-center gap-1.5">
                <SlidersHorizontal className="h-3.5 w-3.5 text-muted-foreground" />
                <span>高级策略（运行中任务处理 / 失败隔离）</span>
              </span>
              {advancedOpen ? (
                <ChevronUp className="h-4 w-4 text-muted-foreground" />
              ) : (
                <ChevronDown className="h-4 w-4 text-muted-foreground" />
              )}
            </button>

            {advancedOpen && (
              <div className="space-y-3 border-t border-border p-3.5 text-xs">
                <div className="space-y-1.5">
                  <div className="font-medium text-foreground">
                    节点忙碌时策略（busy_policy）
                  </div>
                  <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                    <label
                      className={cn(
                        "flex cursor-pointer items-start gap-2 rounded-lg border p-2.5",
                        busyPolicy === "reject"
                          ? "border-primary/60 bg-primary/10"
                          : "border-border bg-card"
                      )}
                    >
                      <input
                        type="radio"
                        name="busy_policy"
                        checked={busyPolicy === "reject"}
                        onChange={() => setBusyPolicy("reject")}
                        className="mt-0.5 accent-primary"
                      />
                      <div>
                        <div className="font-medium text-foreground">
                          遇忙拒绝（推荐）
                        </div>
                        <div className="text-[11px] text-muted-foreground">
                          节点有命令执行时立即安全中止，不影响线上运维
                        </div>
                      </div>
                    </label>
                    <label
                      className={cn(
                        "flex cursor-pointer items-start gap-2 rounded-lg border p-2.5",
                        busyPolicy === "drain"
                          ? "border-primary/60 bg-primary/10"
                          : "border-border bg-card"
                      )}
                    >
                      <input
                        type="radio"
                        name="busy_policy"
                        checked={busyPolicy === "drain"}
                        onChange={() => setBusyPolicy("drain")}
                        className="mt-0.5 accent-primary"
                      />
                      <div>
                        <div className="font-medium text-foreground">
                          等待排空（最多 120s）
                        </div>
                        <div className="text-[11px] text-muted-foreground">
                          暂停接新命令并等待当前命令自然结束后替换，绝不强杀
                        </div>
                      </div>
                    </label>
                  </div>
                </div>

                {isBatchMode && (
                  <div className="space-y-1.5">
                    <div className="font-medium text-foreground">
                      批量失败隔离策略（failure_policy）
                    </div>
                    <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                      <label
                        className={cn(
                          "flex cursor-pointer items-start gap-2 rounded-lg border p-2.5",
                          failurePolicy === "continue"
                            ? "border-primary/60 bg-primary/10"
                            : "border-border bg-card"
                        )}
                      >
                        <input
                          type="radio"
                          name="failure_policy"
                          checked={failurePolicy === "continue"}
                          onChange={() => setFailurePolicy("continue")}
                          className="mt-0.5 accent-primary"
                        />
                        <div>
                          <div className="font-medium text-foreground">
                            单台失败继续（默认）
                          </div>
                          <div className="text-[11px] text-muted-foreground">
                            单节点异常不阻塞其余节点，最终汇总为部分失败
                          </div>
                        </div>
                      </label>
                      <label
                        className={cn(
                          "flex cursor-pointer items-start gap-2 rounded-lg border p-2.5",
                          failurePolicy === "pause_on_error"
                            ? "border-primary/60 bg-primary/10"
                            : "border-border bg-card"
                        )}
                      >
                        <input
                          type="radio"
                          name="failure_policy"
                          checked={failurePolicy === "pause_on_error"}
                          onChange={() => setFailurePolicy("pause_on_error")}
                          className="mt-0.5 accent-primary"
                        />
                        <div>
                          <div className="font-medium text-foreground">
                            遇错暂停后续
                          </div>
                          <div className="text-[11px] text-muted-foreground">
                            任一节点失败/回滚/超时时暂停剩余排队节点，支持人工恢复或取消
                          </div>
                        </div>
                      </label>
                    </div>
                  </div>
                )}
              </div>
            )}
          </div>

          {/* API Error Feedback */}
          {submitError && (
            <div
              role="alert"
              data-testid="upgrade-modal-error"
              className="space-y-2 rounded-xl border border-rose-500/40 bg-rose-500/10 p-3.5 text-xs text-rose-700 dark:text-rose-300"
            >
              <div className="font-semibold">
                无法发起升级{submitError.code ? ` (${submitError.code})` : ""}
              </div>
              <p className="leading-relaxed">{submitError.message}</p>
              {submitError.blockingNodes && submitError.blockingNodes.length > 0 && (
                <ul className="list-disc space-y-1 pl-4 font-mono text-[11px]">
                  {submitError.blockingNodes.map((b) => (
                    <li key={b.node_id}>
                      {b.name || b.node_id}: {b.reason}
                    </li>
                  ))}
                </ul>
              )}
              {submitError.nodeErrors && submitError.nodeErrors.length > 0 && (
                <ul className="list-disc space-y-1 pl-4 font-mono text-[11px]">
                  {submitError.nodeErrors.map((ne) => (
                    <li key={ne.node_id}>
                      {ne.name || ne.node_id} [{ne.code}]: {ne.message}
                    </li>
                  ))}
                </ul>
              )}
            </div>
          )}
        </div>

        {/* Footer */}
        <div className="flex flex-col-reverse gap-2 border-t border-border px-4 py-3 sm:flex-row sm:items-center sm:justify-end sm:px-5">
          <Button
            type="button"
            variant="outline"
            disabled={submitting}
            onClick={onClose}
            className="min-h-[44px] sm:min-h-[36px]"
          >
            取消
          </Button>
          <Button
            type="button"
            disabled={!canSubmit}
            onClick={() => void handleSubmit()}
            data-testid="confirm-start-upgrade-btn"
            className="min-h-[44px] sm:min-h-[36px]"
          >
            {submitting ? (
              <Loader2 className="h-4 w-4 animate-spin" />
            ) : (
              <ArrowUpCircle className="h-4 w-4" />
            )}
            <span>
              {submitting
                ? "正在派发升级..."
                : isBatchMode
                  ? `确认批量升级 ${plan.eligible.length} 台节点`
                  : `确认升级至 ${formatVersionDisplay(plan.targetVersion)}`}
            </span>
          </Button>
        </div>
      </div>
    </div>
  );
};
