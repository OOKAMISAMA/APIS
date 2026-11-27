import { Activity, AlertTriangle, CheckCircle2, Radio, Sparkles } from "lucide-react";
import {
  getNodeColorCapsule,
  getNodeStatusMeta,
  RISK_LEVEL_META,
  SEMANTIC_STYLES,
  SSE_STATUS_META,
} from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { useAuthStore, useSSEStore } from "@/stores";
import { NAV_MODULES, type ModuleKey } from "@/layouts/navConfig";

interface ModulePlaceholderProps {
  module: ModuleKey;
}

export function ModulePlaceholder({ module }: ModulePlaceholderProps) {
  const config =
    NAV_MODULES.find((item) => item.key === module) ?? NAV_MODULES[0];
  const Icon = config.icon;

  const username = useAuthStore((s) => s.username);
  const sseStatus = useSSEStore((s) => s.status);
  const retryCount = useSSEStore((s) => s.retryCount);
  const lastConnectedAt = useSSEStore((s) => s.lastConnectedAt);
  const pendingApprovalsCount = useSSEStore((s) => s.pendingApprovalsCount);
  const offlineNodesCount = useSSEStore((s) => s.offlineNodesCount);
  const relayLostNodesCount = useSSEStore((s) => s.relayLostNodesCount);
  const hasLLMProvider = useSSEStore((s) => s.hasLLMProvider);
  const nodesById = useSSEStore((s) => s.nodesById);
  const recentEvents = useSSEStore((s) => s.recentEvents);

  const sseMeta = SSE_STATUS_META[sseStatus];
  const nodeList = Object.values(nodesById);

  return (
    <section
      data-testid={`module-view-${module}`}
      className="mx-auto flex w-full max-w-6xl flex-col gap-6 px-4 py-6 sm:px-6"
    >
      {/* Module Header */}
      <header className="flex flex-col gap-3 border-b border-border pb-5 sm:flex-row sm:items-center sm:justify-between">
        <div className="flex min-w-0 items-start gap-3">
          <div className="flex h-10 w-10 shrink-0 items-center justify-center rounded-lg border border-primary/30 bg-primary/15 text-primary">
            <Icon className="h-5 w-5" aria-hidden="true" />
          </div>
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <h1 className="text-xl font-semibold tracking-tight text-foreground">
                {config.label}
              </h1>
              <span className="rounded border border-border bg-muted px-2 py-0.5 font-mono text-xs text-muted-foreground">
                {config.path}
              </span>
            </div>
            <p className="mt-1 text-sm text-muted-foreground">
              {config.description}
            </p>
          </div>
        </div>

        <div className="flex shrink-0 flex-wrap items-center gap-2">
          <span
            className={cn(
              "inline-flex items-center gap-1.5 rounded-full px-2.5 py-1 text-xs font-medium",
              sseMeta.style.badge
            )}
          >
            <Radio className="h-3.5 w-3.5" aria-hidden="true" />
            <span>
              {sseMeta.label}
              {sseStatus === "reconnecting" && retryCount > 0
                ? ` (#${retryCount})`
                : ""}
            </span>
          </span>
          <span className="rounded-full border border-border bg-card px-2.5 py-1 font-mono text-xs text-muted-foreground">
            {username ?? "admin"}
          </span>
        </div>
      </header>

      {/* Global Real-time Telemetry Summary Cards */}
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <div
          className={cn(
            "rounded-lg border bg-card p-4",
            pendingApprovalsCount > 0
              ? SEMANTIC_STYLES.amber.border
              : "border-border"
          )}
        >
          <div className="flex items-center justify-between text-xs text-muted-foreground">
            <span>待审批命令</span>
            <AlertTriangle
              className={cn(
                "h-4 w-4",
                pendingApprovalsCount > 0
                  ? SEMANTIC_STYLES.amber.text
                  : "text-muted-foreground"
              )}
            />
          </div>
          <div className="mt-2 font-mono text-2xl font-bold text-foreground">
            {pendingApprovalsCount}
          </div>
          <p className="mt-1 text-xs text-muted-foreground">
            {pendingApprovalsCount > 0
              ? "存在 L2/L3 变更命令等待人工确认"
              : "当前无挂起审批"}
          </p>
        </div>

        <div
          className={cn(
            "rounded-lg border bg-card p-4",
            offlineNodesCount > 0
              ? SEMANTIC_STYLES.rose.border
              : "border-border"
          )}
        >
          <div className="flex items-center justify-between text-xs text-muted-foreground">
            <span>离线节点</span>
            <Activity
              className={cn(
                "h-4 w-4",
                offlineNodesCount > 0
                  ? SEMANTIC_STYLES.rose.text
                  : SEMANTIC_STYLES.emerald.text
              )}
            />
          </div>
          <div className="mt-2 font-mono text-2xl font-bold text-foreground">
            {offlineNodesCount}
          </div>
          <p className="mt-1 text-xs text-muted-foreground">
            {offlineNodesCount > 0
              ? "需关注离线节点心跳与网络状态"
              : "暂无离线告警"}
          </p>
        </div>

        <div
          className={cn(
            "rounded-lg border bg-card p-4",
            relayLostNodesCount > 0
              ? SEMANTIC_STYLES.amber.border
              : "border-border"
          )}
        >
          <div className="flex items-center justify-between text-xs text-muted-foreground">
            <span>中继失联节点</span>
            <Radio
              className={cn(
                "h-4 w-4",
                relayLostNodesCount > 0
                  ? SEMANTIC_STYLES.amber.text
                  : "text-muted-foreground"
              )}
            />
          </div>
          <div className="mt-2 font-mono text-2xl font-bold text-foreground">
            {relayLostNodesCount}
          </div>
          <p className="mt-1 text-xs text-muted-foreground">
            {relayLostNodesCount > 0
              ? "上游 Relay 节点断联，下游不可达"
              : "中继链路拓扑正常"}
          </p>
        </div>

        <div
          className={cn(
            "rounded-lg border bg-card p-4",
            !hasLLMProvider ? SEMANTIC_STYLES.blue.border : "border-border"
          )}
        >
          <div className="flex items-center justify-between text-xs text-muted-foreground">
            <span>LLM 推理引擎</span>
            {hasLLMProvider ? (
              <CheckCircle2 className={cn("h-4 w-4", SEMANTIC_STYLES.emerald.text)} />
            ) : (
              <Sparkles className={cn("h-4 w-4", SEMANTIC_STYLES.blue.text)} />
            )}
          </div>
          <div className="mt-2 text-lg font-semibold text-foreground">
            {hasLLMProvider ? "已配置就绪" : "待配置模型"}
          </div>
          <p className="mt-1 text-xs text-muted-foreground">
            {hasLLMProvider
              ? "OpenAI 兼容 Provider 可用"
              : "请前往 /settings 添加 LLM Provider"}
          </p>
        </div>
      </div>

      {/* Security Semantics & Realtime Node Snapshot */}
      <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
        <div className="rounded-lg border border-border bg-card p-4">
          <h2 className="text-sm font-semibold text-foreground">
            安全风控分级语义基准
          </h2>
          <p className="mt-1 text-xs text-muted-foreground">
            全站统一四色安全语义体系与多节点色标胶囊规范已就绪。
          </p>
          <div className="mt-3 flex flex-wrap gap-2">
            {(["L1", "L2", "L3"] as const).map((level) => {
              const meta = RISK_LEVEL_META[level];
              return (
                <span
                  key={level}
                  className={cn(
                    "inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 font-mono text-xs font-medium",
                    meta.style.badge
                  )}
                >
                  <span className={cn("h-2 w-2 rounded-full", meta.style.dot)} />
                  <span>{meta.label}</span>
                </span>
              );
            })}
          </div>

          <div className="mt-4 border-t border-border pt-3">
            <div className="text-xs font-medium text-muted-foreground">
              实时节点状态 ({nodeList.length})
            </div>
            {nodeList.length === 0 ? (
              <p className="mt-2 font-mono text-xs text-muted-foreground">
                暂无在线节点快照，接入 Agent 后将通过 SSE 实时同步。
              </p>
            ) : (
              <div className="mt-2 flex flex-wrap gap-2">
                {nodeList.slice(0, 12).map((node) => {
                  const statusMeta = getNodeStatusMeta(node.status);
                  const capsule = getNodeColorCapsule(
                    undefined,
                    node.nodeId,
                    node.status
                  );
                  return (
                    <span
                      key={node.nodeId}
                      className={cn(
                        "inline-flex items-center gap-1.5 rounded-full px-2.5 py-1 font-mono text-xs",
                        capsule.pill
                      )}
                    >
                      <span
                        className={cn(
                          "h-2 w-2 rounded-full",
                          statusMeta.style.dot
                        )}
                      />
                      <span>{node.name || node.nodeId}</span>
                      <span className="opacity-75">({statusMeta.label})</span>
                    </span>
                  );
                })}
              </div>
            )}
          </div>
        </div>

        {/* Recent SSE Event Stream Preview (Horizontally scrollable terminal block) */}
        <div className="flex min-w-0 flex-col rounded-lg border border-border bg-card p-4">
          <div className="flex items-center justify-between gap-2">
            <h2 className="text-sm font-semibold text-foreground">
              SSE 实时事件流观测窗
            </h2>
            <span className="font-mono text-[11px] text-muted-foreground">
              {lastConnectedAt ? `握手: ${lastConnectedAt}` : "等待握手"}
            </span>
          </div>

          <div className="apis-terminal-scroll mt-3 max-h-48 min-h-[120px] rounded-md border border-border bg-slate-950 p-3 text-xs text-slate-200">
            {recentEvents.length === 0 ? (
              <div className="whitespace-nowrap text-slate-400">
                $ subscribe GET /api/v1/events --with-credentials --backoff=exponential-jitter
              </div>
            ) : (
              <ul className="space-y-1.5">
                {recentEvents.slice(0, 10).map((evt) => (
                  <li key={evt.id} className="whitespace-nowrap">
                    <span className="text-slate-500">
                      [{new Date(evt.receivedAt).toLocaleTimeString()}]
                    </span>{" "}
                    <span className="text-blue-400">{evt.type}</span>{" "}
                    <span className="text-slate-200">{evt.summary}</span>
                  </li>
                ))}
              </ul>
            )}
          </div>
        </div>
      </div>
    </section>
  );
}
