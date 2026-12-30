import { useCallback, useEffect, useMemo, useState } from "react";
import { useNavigate, useSearchParams } from "react-router-dom";
import {
  BarChart3,
  Cable,
  Clock,
  RefreshCw,
  Wrench,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  type CommandExecutionDTO,
  type LLMProviderDTO,
  type NodeDTO,
  type ToolUsageCategory,
  type UsageOrigin,
  type UsageWindowPreset,
} from "@/lib/api";
import { cn } from "@/lib/utils";
import { ExecutionSnapshotDrawer } from "@/pages/audit/ExecutionSnapshotDrawer";
import { SessionDiagnosticsDrawer } from "@/pages/workbench/components/SessionDiagnosticsDrawer";
import { TokensUsageTab, type TokensUsageTabData } from "./TokensUsageTab";
import { ToolsUsageTab, type ToolsUsageTabData } from "./ToolsUsageTab";
import {
  buildWorkbenchSessionUrl,
  DEFAULT_USAGE_WINDOW,
  parseUsageSearchParams,
  resolveUsageDateWindow,
  USAGE_ORIGIN_OPTIONS,
  USAGE_WINDOW_OPTIONS,
  type UsageTabKey,
} from "./usageHelpers";

export interface UsagePageProps {
  /** Optional preloaded fixtures for deterministic tests / SSR */
  initialTokensData?: TokensUsageTabData;
  initialToolsData?: ToolsUsageTabData;
}

export function UsagePage({
  initialTokensData,
  initialToolsData,
}: UsagePageProps = {}) {
  const navigate = useNavigate();
  const [searchParams, setSearchParams] = useSearchParams();

  const parsed = useMemo(
    () => parseUsageSearchParams(searchParams),
    [searchParams]
  );

  const dateWindow = useMemo(
    () => resolveUsageDateWindow(parsed.window),
    [parsed.window]
  );

  const [refreshTick, setRefreshTick] = useState(0);
  const [nodes, setNodes] = useState<NodeDTO[]>([]);
  const [knownProviders, setKnownProviders] = useState<LLMProviderDTO[]>([]);

  // In-place drill-down drawers for Top Consuming Sessions
  const [diagSession, setDiagSession] = useState<{
    id: string;
    title?: string;
  } | null>(null);
  const [snapshotItem, setSnapshotItem] = useState<CommandExecutionDTO | null>(
    null
  );

  const updateParams = useCallback(
    (patch: Record<string, string | null | undefined>) => {
      const next = new URLSearchParams(searchParams);
      for (const [key, value] of Object.entries(patch)) {
        if (value === null || value === undefined || value === "") {
          next.delete(key);
        } else {
          next.set(key, value);
        }
      }
      // Clean legacy `range` alias once user interacts with `window`
      if ("window" in patch) {
        next.delete("range");
      }
      setSearchParams(next, { replace: true });
    },
    [searchParams, setSearchParams]
  );

  const handleSelectTab = useCallback(
    (tab: UsageTabKey) => {
      updateParams({ tab });
    },
    [updateParams]
  );

  const handleSelectWindow = useCallback(
    (win: UsageWindowPreset) => {
      updateParams({
        window: win === DEFAULT_USAGE_WINDOW ? null : win,
      });
    },
    [updateParams]
  );

  const handleSelectOrigin = useCallback(
    (nextOrigin: UsageOrigin | "") => {
      updateParams({ origin: nextOrigin || null });
    },
    [updateParams]
  );

  // Load nodes & providers once for filter dropdowns & diagnostics drawer
  useEffect(() => {
    const controller = new AbortController();
    api.nodes
      .list(undefined, controller.signal)
      .then((res) => {
        if (!controller.signal.aborted) {
          setNodes(res.nodes ?? []);
        }
      })
      .catch(() => {
        // Non-blocking: tables & dropdowns degrade gracefully to raw IDs.
      });

    api.settings
      .listLLMProviders(controller.signal)
      .then((res) => {
        if (!controller.signal.aborted) {
          setKnownProviders(res.providers ?? []);
        }
      })
      .catch(() => {
        // Non-blocking: provider dropdown merges historical breakdown items.
      });

    return () => controller.abort();
  }, []);

  const nodesMap = useMemo(() => {
    const map: Record<string, NodeDTO> = {};
    for (const n of nodes) {
      map[n.id] = n;
    }
    return map;
  }, [nodes]);

  const fetchSessionDiagnostics = useCallback(
    (sessionId: string, signal: AbortSignal) =>
      api.sessions.diagnostics(sessionId, signal),
    []
  );

  return (
    <div
      data-testid="usage-page"
      className="mx-auto flex w-full max-w-[1440px] flex-col gap-5 px-4 py-5 sm:px-6 lg:px-8"
    >
      {/* Page Header */}
      <header className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h1 className="text-xl font-bold tracking-tight text-foreground sm:text-2xl">
            用量分析
          </h1>
          <p className="mt-1 text-sm text-muted-foreground">
            {parsed.tab === "tools"
              ? "观测全量工具与 Shell 命令调用趋势、Guard 自动放行与审批漏斗、高频命令指纹与热点节点"
              : "观测全平台 LLM Token 消耗、Prompt Prefix 缓存命中率收益、归因分布与高消耗会话"}
          </p>
        </div>

        <div className="flex items-center gap-2">
          <span
            data-testid="usage-utc-date-span"
            className="rounded-lg border border-border bg-muted/40 px-2.5 py-1.5 font-mono text-[11px] tabular-nums text-muted-foreground"
          >
            {dateWindow.from} ~ {dateWindow.to} (UTC)
          </span>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => setRefreshTick((t) => t + 1)}
            data-testid="usage-refresh"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <RefreshCw className="h-3.5 w-3.5" />
            <span>刷新</span>
          </Button>
        </div>
      </header>

      {/* Dual-Tab Switcher & Shared Global Filter Bar */}
      <div className="flex flex-col gap-3 lg:flex-row lg:items-center lg:justify-between">
        <div
          role="tablist"
          aria-label="用量分析视图切换"
          className="flex w-full max-w-full overflow-x-auto rounded-xl border border-border bg-muted/40 p-1 sm:inline-flex sm:w-auto sm:self-start"
        >
          <button
            type="button"
            role="tab"
            aria-selected={parsed.tab === "tokens"}
            data-testid="usage-tab-tokens"
            onClick={() => handleSelectTab("tokens")}
            className={cn(
              "inline-flex min-h-[44px] flex-1 shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg px-4 text-xs font-medium transition-colors sm:flex-initial md:min-h-[36px]",
              parsed.tab === "tokens"
                ? "bg-card text-foreground shadow-sm"
                : "text-muted-foreground hover:text-foreground"
            )}
          >
            <BarChart3 className="h-3.5 w-3.5 shrink-0" />
            <span>Token 与缓存</span>
          </button>

          <button
            type="button"
            role="tab"
            aria-selected={parsed.tab === "tools"}
            data-testid="usage-tab-tools"
            onClick={() => handleSelectTab("tools")}
            className={cn(
              "inline-flex min-h-[44px] flex-1 shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-lg px-4 text-xs font-medium transition-colors sm:flex-initial md:min-h-[36px]",
              parsed.tab === "tools"
                ? "bg-card text-foreground shadow-sm"
                : "text-muted-foreground hover:text-foreground"
            )}
          >
            <Wrench className="h-3.5 w-3.5 shrink-0" />
            <span>工具与命令</span>
          </button>
        </div>

        {/* Shared Global Filters: Time Window + Origin */}
        <section
          aria-label="全局筛选栏"
          data-testid="usage-global-filters"
          className="flex flex-col gap-2.5 rounded-xl border border-border bg-card px-3.5 py-2.5 shadow-sm sm:flex-row sm:flex-wrap sm:items-center"
        >
          {/* Time Window Presets */}
          <div className="flex flex-wrap items-center gap-1.5">
            <span className="mr-0.5 inline-flex items-center gap-1 text-xs font-medium text-muted-foreground">
              <Clock className="h-3.5 w-3.5" />
              窗口
            </span>
            {USAGE_WINDOW_OPTIONS.map((opt) => {
              const active = parsed.window === opt.value;
              return (
                <button
                  key={opt.value}
                  type="button"
                  onClick={() => handleSelectWindow(opt.value)}
                  data-testid={`usage-window-${opt.value}`}
                  aria-pressed={active}
                  className={cn(
                    "min-h-[44px] rounded-md border px-2.5 text-xs font-medium transition-colors md:min-h-[32px]",
                    active
                      ? "border-primary/50 bg-primary/15 text-primary dark:text-blue-300"
                      : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
                  )}
                >
                  {opt.label}
                </button>
              );
            })}
          </div>

          <div
            aria-hidden="true"
            className="hidden h-5 w-px bg-border sm:block"
          />

          {/* Origin Filter */}
          <label className="flex items-center gap-2">
            <span className="inline-flex shrink-0 items-center gap-1 text-xs font-medium text-muted-foreground">
              <Cable className="h-3.5 w-3.5" />
              来源
            </span>
            <select
              value={parsed.origin}
              onChange={(e) =>
                handleSelectOrigin(e.target.value as UsageOrigin | "")
              }
              aria-label="筛选入口来源"
              data-testid="usage-filter-origin"
              className="h-11 min-w-[120px] flex-1 rounded-lg border border-input bg-background px-2.5 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring sm:flex-initial md:h-8"
            >
              {USAGE_ORIGIN_OPTIONS.map((opt) => (
                <option key={opt.value || "all"} value={opt.value}>
                  {opt.label}
                </option>
              ))}
            </select>
          </label>
        </section>
      </div>

      {/* Active Tab View */}
      {parsed.tab === "tools" ? (
        <ToolsUsageTab
          from={dateWindow.from}
          to={dateWindow.to}
          windowPreset={parsed.window}
          origin={parsed.origin}
          nodeId={parsed.nodeId}
          toolCategory={parsed.toolCategory}
          onChangeNodeId={(nextNodeId) =>
            updateParams({ node_id: nextNodeId || null })
          }
          onChangeToolCategory={(nextCategory: ToolUsageCategory | "") =>
            updateParams({ tool_category: nextCategory || null })
          }
          nodes={nodes}
          refreshToken={refreshTick}
          initialData={initialToolsData}
        />
      ) : (
        <TokensUsageTab
          from={dateWindow.from}
          to={dateWindow.to}
          origin={parsed.origin}
          providerId={parsed.providerId}
          modelId={parsed.modelId}
          purpose={parsed.purpose}
          onChangeProviderId={(nextProviderId) =>
            updateParams({ provider_id: nextProviderId || null })
          }
          onChangeModelId={(nextModelId) =>
            updateParams({ model_id: nextModelId || null })
          }
          onChangePurpose={(nextPurpose) =>
            updateParams({ purpose: nextPurpose || null })
          }
          knownProviders={knownProviders}
          refreshToken={refreshTick}
          onOpenSessionDiagnostics={(sessionId, title) =>
            setDiagSession({ id: sessionId, title })
          }
          initialData={initialTokensData}
        />
      )}

      {/* In-place Session Diagnostics Drawer (z-40) */}
      <SessionDiagnosticsDrawer
        open={Boolean(diagSession)}
        sessionId={diagSession?.id ?? null}
        sessionTitle={diagSession?.title}
        nodesMap={nodesMap}
        isChildDrawerOpen={Boolean(snapshotItem)}
        fetchDiagnostics={fetchSessionDiagnostics}
        onClose={() => setDiagSession(null)}
        onOpenExecutionSnapshot={(exec) => setSnapshotItem(exec)}
        onSelectSession={(sessionId) => {
          setDiagSession(null);
          navigate(buildWorkbenchSessionUrl(sessionId));
        }}
      />

      {/* Execution Snapshot Drawer (z-50) when inspecting a slow command inside diagnostics */}
      <ExecutionSnapshotDrawer
        executionId={snapshotItem?.id ?? null}
        initialItem={snapshotItem}
        nodesMap={nodesMap}
        onClose={() => setSnapshotItem(null)}
        onNavigateToTriageRun={(runId) => {
          setSnapshotItem(null);
          setDiagSession(null);
          navigate(`/audit?tab=triage&run=${encodeURIComponent(runId)}`);
        }}
      />
    </div>
  );
}

export default UsagePage;
