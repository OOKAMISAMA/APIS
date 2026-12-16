/**
 * Pure domain helpers for Agent remote upgrades:
 * - Stage labels, semantic colors, and cancelability rules
 * - Topology-aware Wave 1 (direct/proxy/leaf) vs Wave 2 (Relay) batch planning
 * - Upgrade error code diagnostics & manual `.bak` recovery guidance
 * - Duration formatting
 *
 * Kept free of Vite `@/` path aliases so `node --test` can import directly.
 */

import type { SemanticTone } from "../../lib/semantics.ts";
import {
  classifyNodeVersion,
  compareVersions,
  formatSelfUpdateReason,
  formatVersionDisplay,
  normalizeVersion,
  type ComparableNodeVersionInfo,
  type ComparableReleaseCatalog,
  type NodeVersionStatus,
} from "./versionCompare.ts";
import {
  isUpgradeStatusActive,
  isUpgradeStatusTerminal,
  type UpgradeStatusValue,
} from "../../stores/sseUpgradeReducer.ts";

export { isUpgradeStatusActive, isUpgradeStatusTerminal };

export const MANUAL_BAK_ROLLBACK_COMMAND =
  "sudo mv /usr/local/bin/apis-agent.bak /usr/local/bin/apis-agent && sudo systemctl restart apis-agent";

export interface UpgradeStageMeta {
  status: UpgradeStatusValue | string;
  label: string;
  compactLabel: string;
  tone: SemanticTone;
  pulsing: boolean;
  showProgressBar: boolean;
  cancelable: boolean;
  cancelDisabledReason?: string;
}

export function isUpgradeStatusCancelable(status?: string | null): boolean {
  return (
    status === "pending" ||
    status === "dispatched" ||
    status === "downloading" ||
    status === "verifying"
  );
}

export function getUpgradeStageMeta(
  status?: string | null,
  progressPct: number = 0
): UpgradeStageMeta {
  const pct = Math.max(0, Math.min(100, Math.round(progressPct || 0)));
  switch (status) {
    case "pending":
      return {
        status: "pending",
        label: "等待派发",
        compactLabel: "等待派发",
        tone: "blue",
        pulsing: true,
        showProgressBar: false,
        cancelable: true,
      };
    case "dispatched":
      return {
        status: "dispatched",
        label: "已下发",
        compactLabel: "已下发",
        tone: "blue",
        pulsing: true,
        showProgressBar: false,
        cancelable: true,
      };
    case "downloading":
      return {
        status: "downloading",
        label: `下载中 ${pct}%`,
        compactLabel: `下载中 ${pct}%`,
        tone: "blue",
        pulsing: true,
        showProgressBar: true,
        cancelable: true,
      };
    case "verifying":
      return {
        status: "verifying",
        label: "验签预检中",
        compactLabel: "验签预检中",
        tone: "blue",
        pulsing: true,
        showProgressBar: true,
        cancelable: true,
      };
    case "applying":
      return {
        status: "applying",
        label: "切换中",
        compactLabel: "切换中",
        tone: "blue",
        pulsing: true,
        showProgressBar: true,
        cancelable: false,
        cancelDisabledReason: "节点正在执行二进制原子替换，不可中断",
      };
    case "restarting":
      return {
        status: "restarting",
        label: "重启恢复中...",
        compactLabel: "重启恢复中...",
        tone: "blue",
        pulsing: true,
        showProgressBar: true,
        cancelable: false,
        cancelDisabledReason: "Agent 正在重启并等待重新握手验证，不可取消",
      };
    case "canceling":
      return {
        status: "canceling",
        label: "正在取消...",
        compactLabel: "正在取消...",
        tone: "amber",
        pulsing: true,
        showProgressBar: false,
        cancelable: false,
        cancelDisabledReason: "已下发取消指令，正在等待节点确认或收敛",
      };
    case "succeeded":
      return {
        status: "succeeded",
        label: "升级成功",
        compactLabel: "已成功",
        tone: "emerald",
        pulsing: false,
        showProgressBar: false,
        cancelable: false,
      };
    case "rolled_back":
      return {
        status: "rolled_back",
        label: "已自动回滚",
        compactLabel: "已回滚",
        tone: "amber",
        pulsing: false,
        showProgressBar: false,
        cancelable: false,
      };
    case "failed":
      return {
        status: "failed",
        label: "升级失败",
        compactLabel: "失败",
        tone: "rose",
        pulsing: false,
        showProgressBar: false,
        cancelable: false,
      };
    case "timeout":
      return {
        status: "timeout",
        label: "验证超时",
        compactLabel: "超时",
        tone: "rose",
        pulsing: false,
        showProgressBar: false,
        cancelable: false,
      };
    case "canceled":
      return {
        status: "canceled",
        label: "已取消",
        compactLabel: "已取消",
        tone: "slate",
        pulsing: false,
        showProgressBar: false,
        cancelable: false,
      };
    default:
      return {
        status: status || "unknown",
        label: status || "未知状态",
        compactLabel: status || "未知",
        tone: "slate",
        pulsing: false,
        showProgressBar: false,
        cancelable: false,
      };
  }
}

export interface BatchPlanNodeInput extends ComparableNodeVersionInfo {
  id: string;
  name: string;
  status: string;
  connect_mode?: string;
  via_relay_node_id?: string | null;
  relay_listen_addr?: string;
  downstream_count?: number;
  revoked?: boolean;
  active_upgrade?: { status: string } | null;
}

export interface BatchSkippedNode {
  node: BatchPlanNodeInput;
  code: string;
  reason: string;
  versionStatus?: NodeVersionStatus;
}

export interface BatchImpactedDownstream {
  relayId: string;
  relayName: string;
  childId: string;
  childName: string;
  childStatus: string;
}

export interface BatchWavePlan {
  eligible: BatchPlanNodeInput[];
  wave1: BatchPlanNodeInput[];
  wave2: BatchPlanNodeInput[];
  skipped: BatchSkippedNode[];
  impactedDownstream: BatchImpactedDownstream[];
  requiresRelayConfirm: boolean;
  needsDowngradeConfirm: boolean;
  needsDevOverwrite: boolean;
  targetVersion: string;
  hasUnsignedRelease: boolean;
}

function isNodeRelayForPlan(
  node: BatchPlanNodeInput,
  allNodes: BatchPlanNodeInput[]
): boolean {
  if (node.relay_listen_addr && node.relay_listen_addr.trim() !== "") {
    return true;
  }
  if ((node.downstream_count ?? 0) > 0) {
    return true;
  }
  return allNodes.some((n) => n.via_relay_node_id === node.id);
}

/**
 * Computes the deterministic Wave 1 (direct/proxy/leaf) and Wave 2 (Relay)
 * batch upgrade execution plan, separating eligible nodes from skipped nodes
 * with clear reasons and identifying all impacted downstream nodes.
 */
export function buildBatchWavePlan(
  selectedNodes: BatchPlanNodeInput[],
  allNodes: BatchPlanNodeInput[],
  releases?: ComparableReleaseCatalog | null,
  serverVersion?: string | null,
  options?: {
    allowDowngrade?: boolean;
    allowDevOverwrite?: boolean;
  }
): BatchWavePlan {
  const seen = new Set<string>();
  const deduped: BatchPlanNodeInput[] = [];
  for (const node of selectedNodes) {
    if (!node?.id || seen.has(node.id)) continue;
    seen.add(node.id);
    deduped.push(node);
  }

  const eligible: BatchPlanNodeInput[] = [];
  const wave1: BatchPlanNodeInput[] = [];
  const wave2: BatchPlanNodeInput[] = [];
  const skipped: BatchSkippedNode[] = [];

  let needsDowngradeConfirm = false;
  let needsDevOverwrite = false;

  const targetVersion = normalizeVersion(
    releases?.ready ? releases.target_version : serverVersion
  );
  const hasUnsignedRelease = Boolean(releases?.ready && !releases.signed);

  for (const node of deduped) {
    if (node.revoked) {
      skipped.push({
        node,
        code: "node_revoked",
        reason: "节点凭证已吊销，无法远程升级",
      });
      continue;
    }
    if (node.status !== "online") {
      skipped.push({
        node,
        code: "node_offline",
        reason:
          node.status === "relay_lost"
            ? "节点处于中继失联状态，须先恢复上游中继"
            : "节点离线，仅在线节点支持远程升级",
      });
      continue;
    }
    if (node.active_upgrade && isUpgradeStatusActive(node.active_upgrade.status)) {
      skipped.push({
        node,
        code: "upgrade_already_active",
        reason: "节点已有进行中的升级任务",
      });
      continue;
    }

    const cmp = classifyNodeVersion(node, releases, serverVersion);
    const caps = Array.isArray(node.capabilities) ? node.capabilities : [];
    const hasSelfUpdateCap = caps.includes("self_update_v1");

    if (!hasSelfUpdateCap) {
      skipped.push({
        node,
        code: "legacy_manual_only",
        reason: "旧版 Agent 未支持 self_update_v1，请使用手动原地升级",
        versionStatus: cmp.status,
      });
      continue;
    }
    if (node.self_update && !node.self_update.supported) {
      skipped.push({
        node,
        code: "self_update_unsupported",
        reason: formatSelfUpdateReason(node.self_update.reason),
        versionStatus: cmp.status,
      });
      continue;
    }
    if (!releases?.ready || !cmp.hasAsset) {
      skipped.push({
        node,
        code: "asset_missing",
        reason: `中央端缺少 ${node.os_name || "linux"}/${node.arch || "unknown"} 托管升级包`,
        versionStatus: cmp.status,
      });
      continue;
    }

    const verifyPolicy = (node.self_update?.verify_release_sig ?? "strict")
      .trim()
      .toLowerCase();
    if (!cmp.assetSigned && verifyPolicy !== "server_only") {
      skipped.push({
        node,
        code: "unsigned_release_for_strict_node",
        reason: "托管包未带离线签名（SHA256SUMS.sig），strict 节点已拦截",
        versionStatus: "unsigned_blocked",
      });
      continue;
    }

    if (cmp.status === "up_to_date") {
      skipped.push({
        node,
        code: "already_up_to_date",
        reason: `已是目标版本 ${formatVersionDisplay(cmp.targetVersion)}`,
        versionStatus: cmp.status,
      });
      continue;
    }

    // Check downgrade or dev overwrite requirements.
    const semverCmp = compareVersions(node.agent_version, cmp.targetVersion);
    if (semverCmp !== null && semverCmp > 0) {
      if (!node.self_update?.allow_downgrade) {
        skipped.push({
          node,
          code: "downgrade_forbidden",
          reason: "节点版本高于目标版且本地未开启 upgrade.allow_downgrade",
          versionStatus: "ahead",
        });
        continue;
      }
      needsDowngradeConfirm = true;
      if (options?.allowDowngrade === false) {
        skipped.push({
          node,
          code: "downgrade_forbidden",
          reason: "需勾选允许降级并二次确认后方可降级",
          versionStatus: "ahead",
        });
        continue;
      }
    } else if (semverCmp === null) {
      // Current node or target release is dev/unknown.
      const targetIsFormal = compareVersions(cmp.targetVersion, cmp.targetVersion) !== null;
      if (!targetIsFormal) {
        if (!node.self_update?.allow_downgrade) {
          skipped.push({
            node,
            code: "downgrade_forbidden",
            reason: "正式版覆盖为开发版需节点本地开启 upgrade.allow_downgrade",
            versionStatus: cmp.status,
          });
          continue;
        }
        needsDowngradeConfirm = true;
      }
      needsDevOverwrite = true;
      if (options?.allowDevOverwrite === false) {
        skipped.push({
          node,
          code: "dev_overwrite_required",
          reason: "开发版/未知版本节点需勾选允许覆盖开发版（allow_dev_overwrite）",
          versionStatus: cmp.status,
        });
        continue;
      }
    }

    eligible.push(node);
    if (isNodeRelayForPlan(node, allNodes)) {
      wave2.push(node);
    } else {
      wave1.push(node);
    }
  }

  const impactedDownstream: BatchImpactedDownstream[] = [];
  for (const relay of wave2) {
    const children = allNodes.filter((n) => n.via_relay_node_id === relay.id);
    for (const child of children) {
      impactedDownstream.push({
        relayId: relay.id,
        relayName: relay.name,
        childId: child.id,
        childName: child.name,
        childStatus: child.status,
      });
    }
  }

  return {
    eligible,
    wave1,
    wave2,
    skipped,
    impactedDownstream,
    requiresRelayConfirm: wave2.length > 0,
    needsDowngradeConfirm,
    needsDevOverwrite,
    targetVersion,
    hasUnsignedRelease,
  };
}

const UPGRADE_ERROR_LABELS: Record<string, string> = {
  node_offline: "目标节点当前离线，无法接收远程升级指令",
  node_revoked: "节点凭证已吊销",
  node_busy: "节点正在执行运维命令（当前策略为遇忙拒绝）",
  drain_timeout: "等待节点正在执行的命令排空超时（已自动恢复接单，未强杀任务）",
  relay_downstream_busy: "该中继节点存在正在执行命令或升级中的下游节点，已阻止中断链路",
  relay_impact_confirmation_required: "升级中继节点前必须勾选下游短暂断联风险确认",
  unsigned_release_for_strict_node: "托管包未带离线 Ed25519 签名（SHA256SUMS.sig），strict 节点拒绝升级",
  downgrade_forbidden: "禁止版本降级（需节点本地允许且中央端二次确认）",
  dev_overwrite_required: "覆盖开发版或未知版本节点需显式确认 allow_dev_overwrite",
  already_up_to_date: "节点当前已运行目标版本",
  legacy_manual_only: "旧版 Agent 不支持远程自更新，请执行手动原地升级命令",
  self_update_unsupported: "节点运行环境或本地策略禁止远程自更新",
  asset_missing: "中央端缺少匹配该节点系统与架构的升级包",
  asset_changed: "下载期间托管升级包在磁盘上发生变更，已安全中止",
  upgrade_already_active: "该节点已有进行中的升级任务",
  upgrade_not_cancelable: "升级已进入原子替换或重启阶段，不可取消",
  dispatch_timeout: "下发后 60 秒内未收到 Agent 响应",
  verify_timeout: "重启后超过 210 秒仍未重连验证，请检查宿主机或使用 .bak 手动回滚",
  cancel_timeout: "取消请求等待节点确认超时",
  auto_rollback: "新版启动健康检查未通过，Agent 已自动回滚至原版本",
  reconnected_old_version: "节点重启后仍以旧版本重连，已判定为自动回滚",
  server_restarted: "中央端重启导致尚未派发的升级任务中断",
  cross_origin_forbidden: "跨源请求被安全策略拦截，请刷新页面后重试",
};

export function formatUpgradeErrorDiagnosis(
  code?: string | null,
  message?: string | null
): { title: string; detail: string; showBakRollback: boolean } {
  const cleanCode = (code ?? "").trim();
  const cleanMsg = (message ?? "").trim();
  const title =
    (cleanCode && UPGRADE_ERROR_LABELS[cleanCode]) ||
    cleanMsg ||
    "升级未能完成";
  const detail = cleanMsg && cleanMsg !== title ? cleanMsg : "";
  const showBakRollback =
    cleanCode === "verify_timeout" || cleanCode === "cancel_timeout";
  return { title, detail, showBakRollback };
}

export function formatUpgradeDuration(
  startedAt?: string | null,
  finishedAt?: string | null,
  createdAt?: string | null
): string {
  const startIso = startedAt || createdAt;
  if (!startIso || !finishedAt) return "--";
  const startMs = Date.parse(startIso);
  const endMs = Date.parse(finishedAt);
  if (Number.isNaN(startMs) || Number.isNaN(endMs) || endMs < startMs) {
    return "--";
  }
  const diffMs = endMs - startMs;
  if (diffMs < 1000) return `${diffMs} ms`;
  if (diffMs < 60_000) return `${(diffMs / 1000).toFixed(1)} s`;
  const mins = Math.floor(diffMs / 60_000);
  const secs = Math.round((diffMs % 60_000) / 1000);
  return `${mins}m ${secs}s`;
}

export function formatStageHistoryLabel(stage?: string | null): string {
  switch ((stage ?? "").trim()) {
    case "pending":
      return "任务创建（排队等待）";
    case "dispatched":
      return "已签发 UPGRADE_REQ";
    case "downloading":
      return "流式下载升级包";
    case "verifying":
      return "验签与双预检";
    case "applying":
      return "排空与原子替换";
    case "restarting":
      return "优雅退出并等待拉起";
    case "canceling":
      return "请求取消升级";
    case "succeeded":
      return "重连握手验证成功";
    case "failed":
      return "升级失败";
    case "rolled_back":
      return "已自动回滚至原版本";
    case "timeout":
      return "等待超时";
    case "canceled":
      return "已取消";
    default:
      return stage || "未知阶段";
  }
}

export function formatStageHistoryDetail(detail?: string | null): string {
  const raw = (detail ?? "").trim();
  if (!raw) return "";
  if (raw === "cancel_requested") return "管理员已发起取消请求，等待 Agent 确认";
  if (raw === "cancel_requested (node_offline_pending_convergence)") {
    return "管理员已发起取消请求（节点暂离线，待重连后如实收敛）";
  }
  if (raw === "cancel_confirmed") return "Agent 已确认取消，未改动现有二进制";
  if (raw === "cancel_missed_already_applying") {
    return "取消指令到达前节点已进入原子替换阶段，按真实状态继续收敛";
  }
  if (raw === "cancel_missed_already_restarting") {
    return "取消指令到达前节点已进入重启阶段，按真实状态继续收敛";
  }
  if (raw === "cancel_missed_already_applied") {
    return "取消竞态中节点已完成新版本启动并成功重连，已按真实运行版本收敛为成功";
  }
  return raw;
}
