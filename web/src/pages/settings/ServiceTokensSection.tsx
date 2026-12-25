import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  AlertTriangle,
  Ban,
  Cable,
  Check,
  Clock,
  Copy,
  KeyRound,
  Loader2,
  Plus,
  RefreshCw,
  Search,
  Server,
  ShieldAlert,
  ShieldCheck,
  X,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { api, APIError, type NodeDTO } from "@/lib/api";
import {
  getNodeColorCapsule,
  getRiskMeta,
  SEMANTIC_STYLES,
} from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { copyToClipboard, formatAuditTimestamp } from "@/pages/audit/auditUtils";
import { useSSEStore } from "@/stores/sseStore";
import {
  createServiceToken,
  listServiceTokens,
  revokeServiceToken,
  type CreateServiceTokenResponse,
  type L2ApprovalPolicy,
  type ServiceTokenCapability,
  type ServiceTokenDTO,
  type ServiceTokenMaxRiskLevel,
} from "./settingsApi";
import {
  appendCIDRPreset,
  applyL2PolicyChange,
  applyMaxRiskLevelChange,
  buildDSHMCPConfigJSON,
  CIDR_PRESETS,
  createInitialServiceTokenDraft,
  getServiceTokenTTLBounds,
  resolveMCPEndpointURL,
  SERVICE_TOKEN_CAPABILITY_OPTIONS,
  validateCreateServiceTokenForm,
  type ServiceTokenFormDraft,
} from "./serviceTokenHelpers";

function getTokenStatusMeta(status: ServiceTokenDTO["status"]) {
  switch (status) {
    case "active":
      return { label: "有效", style: SEMANTIC_STYLES.emerald };
    case "revoked":
      return { label: "已吊销", style: SEMANTIC_STYLES.rose };
    case "expired":
    default:
      return { label: "已过期", style: SEMANTIC_STYLES.slate };
  }
}

export function ServiceTokensSection() {
  const [tokens, setTokens] = useState<ServiceTokenDTO[]>([]);
  const [nodes, setNodes] = useState<NodeDTO[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [feedback, setFeedback] = useState<{
    tone: "emerald" | "amber" | "rose";
    message: string;
  } | null>(null);

  // Create modal state
  const [createOpen, setCreateOpen] = useState(false);
  const [draft, setDraft] = useState<ServiceTokenFormDraft>(() =>
    createInitialServiceTokenDraft()
  );
  const [nodeSearch, setNodeSearch] = useState("");
  const [formError, setFormError] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);

  // One-time secret reveal modal state (cleared immediately on explicit close)
  const [createdSecret, setCreatedSecret] =
    useState<CreateServiceTokenResponse | null>(null);
  const [copiedToken, setCopiedToken] = useState(false);
  const [copiedMCPConfig, setCopiedMCPConfig] = useState(false);

  // Revoke confirm dialog state
  const [revokeTarget, setRevokeTarget] = useState<ServiceTokenDTO | null>(
    null
  );
  const [revoking, setRevoking] = useState(false);

  const copyTokenTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const copyConfigTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    return () => {
      if (copyTokenTimerRef.current) clearTimeout(copyTokenTimerRef.current);
      if (copyConfigTimerRef.current) clearTimeout(copyConfigTimerRef.current);
    };
  }, []);

  const loadData = useCallback(async (signal?: AbortSignal) => {
    setLoading(true);
    setError(null);
    try {
      const [tokensRes, nodesRes] = await Promise.all([
        listServiceTokens(signal),
        api.nodes.list(undefined, signal),
      ]);
      if (signal?.aborted) return;
      setTokens(tokensRes.tokens ?? []);
      setNodes(nodesRes.nodes ?? []);
    } catch (err) {
      if (err instanceof DOMException && err.name === "AbortError") {
        return;
      }
      setError(
        err instanceof APIError
          ? err.message
          : "加载服务令牌列表失败，请检查网络连接"
      );
    } finally {
      if (!signal?.aborted) {
        setLoading(false);
      }
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    void loadData(controller.signal);
    return () => controller.abort();
  }, [loadData]);

  // Allow Escape to close create modal and revoke modal,
  // but NEVER allow Escape to dismiss the one-time raw_token secret modal.
  useEffect(() => {
    if (!createOpen && !revokeTarget) return undefined;
    if (createdSecret) return undefined;

    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      if (revokeTarget && !revoking) {
        setRevokeTarget(null);
      } else if (createOpen && !submitting) {
        setCreateOpen(false);
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [createOpen, submitting, revokeTarget, revoking, createdSecret]);

  // Lock body scroll while any modal is open
  useEffect(() => {
    if (!createOpen && !createdSecret && !revokeTarget) return undefined;
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      document.body.style.overflow = prevOverflow;
    };
  }, [createOpen, createdSecret, revokeTarget]);

  const nodesById = useMemo(() => {
    const map: Record<string, NodeDTO> = {};
    for (const n of nodes) {
      map[n.id] = n;
    }
    return map;
  }, [nodes]);

  const filteredNodes = useMemo(() => {
    const q = nodeSearch.trim().toLowerCase();
    if (!q) return nodes;
    return nodes.filter(
      (n) =>
        n.name.toLowerCase().includes(q) ||
        n.id.toLowerCase().includes(q) ||
        (n.internal_ip ?? "").toLowerCase().includes(q)
    );
  }, [nodes, nodeSearch]);

  const onlineNodeIds = useMemo(
    () => nodes.filter((n) => n.status === "online").map((n) => n.id),
    [nodes]
  );

  const ttlBounds = useMemo(
    () => getServiceTokenTTLBounds(draft.maxRiskLevel, draft.l2ApprovalPolicy),
    [draft.maxRiskLevel, draft.l2ApprovalPolicy]
  );

  const windowOrigin =
    typeof window !== "undefined" ? window.location.origin : "";

  const resolvedMCPEndpoint = useMemo(() => {
    if (!createdSecret) return "";
    return resolveMCPEndpointURL(createdSecret.mcp_endpoint, windowOrigin);
  }, [createdSecret, windowOrigin]);

  const dshMCPConfigJSON = useMemo(() => {
    if (!createdSecret) return "";
    return buildDSHMCPConfigJSON(
      createdSecret.mcp_endpoint,
      createdSecret.raw_token,
      windowOrigin
    );
  }, [createdSecret, windowOrigin]);

  const handleOpenCreateModal = () => {
    setDraft(createInitialServiceTokenDraft());
    setNodeSearch("");
    setFormError(null);
    setCreateOpen(true);
  };

  const toggleNodeScope = (nodeId: string) => {
    setDraft((prev) => {
      const exists = prev.nodeScopeIds.includes(nodeId);
      return {
        ...prev,
        nodeScopeIds: exists
          ? prev.nodeScopeIds.filter((id) => id !== nodeId)
          : [...prev.nodeScopeIds, nodeId],
      };
    });
  };

  const toggleCapability = (cap: ServiceTokenCapability) => {
    setDraft((prev) => {
      const exists = prev.capabilities.includes(cap);
      return {
        ...prev,
        capabilities: exists
          ? prev.capabilities.filter((item) => item !== cap)
          : [...prev.capabilities, cap],
      };
    });
  };

  const handleChangeRiskLevel = (nextRisk: ServiceTokenMaxRiskLevel) => {
    setDraft((prev) => applyMaxRiskLevelChange(prev, nextRisk));
    setFormError(null);
  };

  const handleChangeL2Policy = (nextPolicy: L2ApprovalPolicy) => {
    setDraft((prev) => applyL2PolicyChange(prev, nextPolicy));
    setFormError(null);
  };

  const handleSubmitCreate = async (event: React.FormEvent) => {
    event.preventDefault();
    setFormError(null);

    const validated = validateCreateServiceTokenForm(draft);
    if (!validated.ok) {
      setFormError(validated.error);
      return;
    }

    setSubmitting(true);
    try {
      const res = await createServiceToken(validated.payload);
      setTokens((prev) => [res.token, ...prev]);
      setCreateOpen(false);
      setCreatedSecret(res);
      setCopiedToken(false);
      setCopiedMCPConfig(false);
      setFeedback({
        tone: "emerald",
        message: `已签发服务令牌「${res.token.name}」（${res.token.token_prefix}...）`,
      });
    } catch (err) {
      setFormError(
        err instanceof APIError ? err.message : "创建服务令牌失败，请重试"
      );
    } finally {
      setSubmitting(false);
    }
  };

  const handleCloseSecretModal = () => {
    // Explicitly wipe raw_token from memory on close.
    setCreatedSecret(null);
    setCopiedToken(false);
    setCopiedMCPConfig(false);
  };

  const handleCopyRawToken = async () => {
    if (!createdSecret?.raw_token) return;
    const ok = await copyToClipboard(createdSecret.raw_token);
    if (ok) {
      setCopiedToken(true);
      if (copyTokenTimerRef.current) clearTimeout(copyTokenTimerRef.current);
      copyTokenTimerRef.current = setTimeout(() => setCopiedToken(false), 1800);
    }
  };

  const handleCopyMCPConfig = async () => {
    if (!dshMCPConfigJSON) return;
    const ok = await copyToClipboard(dshMCPConfigJSON);
    if (ok) {
      setCopiedMCPConfig(true);
      if (copyConfigTimerRef.current) clearTimeout(copyConfigTimerRef.current);
      copyConfigTimerRef.current = setTimeout(
        () => setCopiedMCPConfig(false),
        1800
      );
    }
  };

  const handleConfirmRevoke = async () => {
    if (!revokeTarget) return;
    setRevoking(true);
    setFeedback(null);
    try {
      const res = await revokeServiceToken(revokeTarget.id);
      const nowIso = new Date().toISOString();
      setTokens((prev) =>
        prev.map((tok) =>
          tok.id === revokeTarget.id
            ? { ...tok, status: "revoked", revoked_at: nowIso }
            : tok
        )
      );
      const canceledHint =
        res.canceled_pending_approvals > 0
          ? `，并已同步取消 ${res.canceled_pending_approvals} 条关联待审批单据`
          : "";
      setFeedback({
        tone: "amber",
        message: `已吊销服务令牌「${revokeTarget.name}」${canceledHint}`,
      });
      setRevokeTarget(null);
      void useSSEStore.getState().syncExternalPendingApprovals();
    } catch (err) {
      setFeedback({
        tone: "rose",
        message:
          err instanceof APIError ? err.message : "吊销服务令牌失败，请重试",
      });
      setRevokeTarget(null);
    } finally {
      setRevoking(false);
    }
  };

  return (
    <div data-testid="service-tokens-section" className="space-y-5">
      {/* Header */}
      <div className="flex flex-col gap-3 border-b border-border pb-4 sm:flex-row sm:items-start sm:justify-between">
        <div className="min-w-0">
          <div className="flex items-center gap-2">
            <Cable className="h-5 w-5 shrink-0 text-primary" aria-hidden="true" />
            <h2 className="text-base font-semibold text-foreground sm:text-lg">
              MCP / 服务令牌（Agent Service Tokens）
            </h2>
          </div>
          <p className="mt-1 text-xs leading-relaxed text-muted-foreground">
            为 DeepSeek Harness（DSH）等外部 Agent 签发零信任凭据，强制绑定显式节点 Scope、风险上限、来源 CIDR 与有效期；令牌仅可发起执行提议，绝不具备 Web 管理或审批权限（SoD）。
          </p>
        </div>

        <div className="flex shrink-0 flex-wrap items-center gap-2">
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => void loadData()}
            disabled={loading}
            data-testid="service-tokens-refresh"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <RefreshCw
              className={cn("h-3.5 w-3.5", loading && "animate-spin")}
            />
            <span>刷新</span>
          </Button>

          <Button
            type="button"
            size="sm"
            onClick={handleOpenCreateModal}
            data-testid="service-tokens-create-btn"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <Plus className="h-4 w-4" />
            <span>创建服务令牌</span>
          </Button>
        </div>
      </div>

      {/* Feedback Banner */}
      {feedback && (
        <div
          role="status"
          data-testid="service-tokens-feedback"
          className={cn(
            "flex items-start justify-between gap-3 rounded-lg border px-3.5 py-2.5 text-xs",
            SEMANTIC_STYLES[feedback.tone].bg,
            SEMANTIC_STYLES[feedback.tone].border,
            SEMANTIC_STYLES[feedback.tone].text
          )}
        >
          <span className="leading-relaxed">{feedback.message}</span>
          <button
            type="button"
            onClick={() => setFeedback(null)}
            aria-label="关闭提示"
            className="shrink-0 opacity-75 hover:opacity-100"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>
      )}

      {/* Error State */}
      {error && (
        <div
          role="alert"
          className="flex flex-col items-start justify-between gap-3 rounded-xl border border-rose-500/40 bg-rose-500/10 p-4 text-xs text-rose-700 dark:text-rose-300 sm:flex-row sm:items-center"
        >
          <div className="flex items-center gap-2">
            <XCircle className="h-4 w-4 shrink-0" />
            <span>{error}</span>
          </div>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => void loadData()}
            className="min-h-[44px] border-rose-500/40 md:min-h-[34px]"
          >
            重新加载
          </Button>
        </div>
      )}

      {/* Token List */}
      {loading && tokens.length === 0 ? (
        <div className="flex items-center justify-center gap-2 py-16 text-sm text-muted-foreground">
          <Loader2 className="h-5 w-5 animate-spin text-primary" />
          <span>正在加载服务令牌列表...</span>
        </div>
      ) : tokens.length === 0 ? (
        <div className="flex flex-col items-center justify-center gap-3 rounded-xl border border-dashed border-border bg-muted/20 px-4 py-14 text-center">
          <div className="flex h-12 w-12 items-center justify-center rounded-full border border-border bg-card text-muted-foreground">
            <KeyRound className="h-5 w-5" />
          </div>
          <div className="max-w-md space-y-1">
            <p className="text-sm font-medium text-foreground">
              尚未创建任何 MCP / 服务令牌
            </p>
            <p className="text-xs leading-relaxed text-muted-foreground">
              创建令牌后即可自动生成 DeepSeek Harness（DSH）可用的 Streamable HTTP MCP 配置片段，实现受控的外部 Agent 集群排查与变更。
            </p>
          </div>
          <Button
            type="button"
            size="sm"
            onClick={handleOpenCreateModal}
            className="mt-1 min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <Plus className="h-4 w-4" />
            <span>创建第一个服务令牌</span>
          </Button>
        </div>
      ) : (
        <div className="space-y-3" data-testid="service-tokens-list">
          {tokens.map((tok) => {
            const statusMeta = getTokenStatusMeta(tok.status);
            const riskMeta = getRiskMeta(tok.max_risk_level);
            const isDelegated =
              tok.max_risk_level === "L2" &&
              tok.l2_approval_policy === "client_delegated";
            const visibleScopes = tok.node_scope_ids.slice(0, 3);
            const extraScopes = Math.max(0, tok.node_scope_ids.length - 3);

            return (
              <article
                key={tok.id}
                data-testid={`service-token-card-${tok.id}`}
                className={cn(
                  "rounded-xl border bg-background/60 p-4 transition-colors",
                  tok.status === "revoked"
                    ? "border-border/70 opacity-75"
                    : isDelegated
                      ? "border-amber-500/40"
                      : "border-border"
                )}
              >
                <div className="flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
                  <div className="min-w-0 flex-1 space-y-2">
                    {/* Title + Prefix + Status */}
                    <div className="flex flex-wrap items-center gap-2">
                      <h3 className="truncate text-sm font-semibold text-foreground">
                        {tok.name}
                      </h3>
                      <span className="inline-flex items-center rounded border border-border bg-muted/60 px-2 py-0.5 font-mono text-[11px] text-foreground">
                        {tok.token_prefix}...
                      </span>
                      <span
                        className={cn(
                          "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                          statusMeta.style.badge
                        )}
                      >
                        <span
                          className={cn(
                            "h-1.5 w-1.5 rounded-full",
                            statusMeta.style.dot
                          )}
                        />
                        {statusMeta.label}
                      </span>
                    </div>

                    {/* Actor Label + Risk & Policy Badges */}
                    <div className="flex flex-wrap items-center gap-1.5 text-xs">
                      <span className="inline-flex items-center gap-1 rounded-md border border-border bg-card px-2 py-0.5 font-mono text-[11px] text-muted-foreground">
                        <span>来源:</span>
                        <strong className="font-semibold text-foreground">
                          {tok.actor_label}
                        </strong>
                      </span>

                      <span
                        className={cn(
                          "inline-flex items-center rounded-md px-2 py-0.5 font-mono text-[11px] font-semibold",
                          riskMeta.style.badge
                        )}
                      >
                        上限 {tok.max_risk_level}
                      </span>

                      {tok.max_risk_level === "L2" &&
                        (isDelegated ? (
                          <span
                            data-testid={`token-policy-delegated-${tok.id}`}
                            className={cn(
                              "inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-[11px] font-medium",
                              SEMANTIC_STYLES.amber.badge
                            )}
                          >
                            <AlertTriangle className="h-3 w-3 shrink-0" />
                            L2 · 客户端委托放行
                          </span>
                        ) : (
                          <span
                            className={cn(
                              "inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-[11px] font-medium",
                              SEMANTIC_STYLES.blue.badge
                            )}
                          >
                            <ShieldCheck className="h-3 w-3 shrink-0" />
                            L2 · 回 APIS 人工审批
                          </span>
                        ))}
                    </div>

                    {/* Node Scope Capsules */}
                    <div className="flex flex-wrap items-center gap-1.5 pt-0.5">
                      <span className="inline-flex items-center gap-1 text-[11px] text-muted-foreground">
                        <Server className="h-3 w-3 shrink-0" />
                        授权节点 ({tok.node_scope_ids.length}):
                      </span>
                      {tok.node_scope_ids.length === 0 ? (
                        <span className="text-[11px] text-rose-600 dark:text-rose-400">
                          无可用节点（目标节点可能已删除）
                        </span>
                      ) : (
                        <>
                          {visibleScopes.map((nid) => {
                            const nodeInfo = nodesById[nid];
                            const label = nodeInfo?.name || nid;
                            const capsule = getNodeColorCapsule(
                              undefined,
                              nid,
                              nodeInfo?.status
                            );
                            return (
                              <span
                                key={nid}
                                title={`${label} (${nid})`}
                                className={cn(
                                  "inline-flex max-w-[160px] items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                                  capsule.pill
                                )}
                              >
                                <span
                                  className={cn(
                                    "h-1.5 w-1.5 shrink-0 rounded-full",
                                    capsule.dot
                                  )}
                                />
                                <span className="truncate">{label}</span>
                              </span>
                            );
                          })}
                          {extraScopes > 0 && (
                            <span className="inline-flex items-center rounded-full border border-border bg-muted/60 px-2 py-0.5 font-mono text-[11px] text-muted-foreground">
                              +{extraScopes} 台
                            </span>
                          )}
                        </>
                      )}
                    </div>

                    {/* Capabilities & CIDRs */}
                    <div className="flex flex-wrap items-center gap-1.5">
                      {tok.capabilities.map((cap) => {
                        const capMeta = SERVICE_TOKEN_CAPABILITY_OPTIONS.find(
                          (item) => item.value === cap
                        );
                        return (
                          <span
                            key={cap}
                            data-testid={`token-card-cap-${tok.id}-${cap}`}
                            title={capMeta?.description}
                            className={cn(
                              "inline-flex items-center rounded border px-1.5 py-0.5 font-mono text-[10px]",
                              cap === "skills:read" || cap === "cron:read"
                                ? "border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
                                : cap === "triage:delegate"
                                  ? "border-blue-500/35 bg-blue-500/10 text-blue-700 dark:text-blue-300"
                                  : "border-border/80 bg-muted/40 text-muted-foreground"
                            )}
                          >
                            {cap}
                          </span>
                        );
                      })}
                      {tok.allowed_cidrs.length > 0 && (
                        <span className="inline-flex items-center rounded border border-blue-500/30 bg-blue-500/10 px-1.5 py-0.5 font-mono text-[10px] text-blue-700 dark:text-blue-300">
                          CIDR: {tok.allowed_cidrs.join(", ")}
                        </span>
                      )}
                    </div>

                    {/* Usage & Expiry Timestamps */}
                    <div className="flex flex-wrap items-center gap-x-4 gap-y-1 pt-1 text-[11px] text-muted-foreground">
                      <span className="inline-flex items-center gap-1">
                        <Clock className="h-3 w-3 shrink-0" />
                        到期：
                        <span className="font-mono text-foreground">
                          {formatAuditTimestamp(tok.expires_at)}
                        </span>
                      </span>
                      <span>
                        最近使用：
                        <span className="font-mono text-foreground">
                          {tok.last_used_at
                            ? formatAuditTimestamp(tok.last_used_at)
                            : "尚未使用"}
                        </span>
                        {tok.last_used_ip && (
                          <span className="ml-1 font-mono text-muted-foreground">
                            ({tok.last_used_ip})
                          </span>
                        )}
                      </span>
                      {tok.revoked_at && (
                        <span className="text-rose-600 dark:text-rose-400">
                          吊销于：
                          <span className="font-mono">
                            {formatAuditTimestamp(tok.revoked_at)}
                          </span>
                        </span>
                      )}
                    </div>
                  </div>

                  {/* Action Button */}
                  <div className="flex shrink-0 items-center sm:justify-end">
                    {tok.status !== "revoked" && (
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        onClick={() => setRevokeTarget(tok)}
                        data-testid={`service-token-revoke-${tok.id}`}
                        className="min-h-[44px] w-full gap-1.5 border-rose-500/40 text-rose-700 hover:bg-rose-500/10 hover:text-rose-800 dark:text-rose-300 dark:hover:text-rose-200 sm:w-auto md:min-h-[36px]"
                      >
                        <Ban className="h-3.5 w-3.5" />
                        <span>吊销令牌</span>
                      </Button>
                    )}
                  </div>
                </div>
              </article>
            );
          })}
        </div>
      )}

      {/* ================================================================== */}
      {/* Create Service Token Modal                                         */}
      {/* ================================================================== */}
      {createOpen && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-4"
          role="dialog"
          aria-modal="true"
          aria-labelledby="create-service-token-title"
          data-testid="create-service-token-modal"
        >
          <div
            className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
            onClick={() => {
              if (!submitting) setCreateOpen(false);
            }}
          />

          <div className="relative z-10 flex max-h-[90vh] w-full max-w-2xl flex-col overflow-hidden rounded-xl border border-border bg-card shadow-2xl">
            {/* Modal Header */}
            <div className="flex items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
              <div>
                <h3
                  id="create-service-token-title"
                  className="text-base font-semibold text-foreground"
                >
                  创建外部 Agent 服务令牌
                </h3>
                <p className="mt-0.5 text-xs text-muted-foreground">
                  最小权限原则：仅授予必要节点 Scope 与能力，L3 红线在任何策略下均不可绕过。
                </p>
              </div>
              <button
                type="button"
                disabled={submitting}
                onClick={() => setCreateOpen(false)}
                aria-label="关闭创建令牌弹窗"
                className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground disabled:opacity-50 md:min-h-[36px] md:min-w-[36px]"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            {/* Modal Form Body */}
            <form
              onSubmit={(e) => void handleSubmitCreate(e)}
              className="flex min-h-0 flex-1 flex-col overflow-hidden"
            >
              <div className="flex-1 space-y-4 overflow-y-auto px-4 py-4 sm:px-5">
                {formError && (
                  <div
                    role="alert"
                    data-testid="create-token-error"
                    className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2.5 text-xs text-rose-700 dark:text-rose-300"
                  >
                    <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
                    <span>{formError}</span>
                  </div>
                )}

                {/* Name + Actor Label */}
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      令牌名称 <span className="text-rose-600 dark:text-rose-400">*</span>
                    </span>
                    <input
                      type="text"
                      value={draft.name}
                      onChange={(e) =>
                        setDraft((prev) => ({ ...prev, name: e.target.value }))
                      }
                      maxLength={64}
                      placeholder="例如：WSL2 DeepSeek Harness 日常排障"
                      data-testid="token-form-name"
                      className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    />
                  </label>

                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      来源标签（actor_label）{" "}
                      <span className="text-rose-600 dark:text-rose-400">*</span>
                    </span>
                    <input
                      type="text"
                      value={draft.actorLabel}
                      onChange={(e) =>
                        setDraft((prev) => ({
                          ...prev,
                          actorLabel: e.target.value,
                        }))
                      }
                      maxLength={64}
                      placeholder="例如：dsh-wsl2-dev"
                      data-testid="token-form-actor-label"
                      className="h-11 rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    />
                    <span className="text-[11px] text-muted-foreground">
                      格式：<code className="font-mono">^[a-zA-Z0-9._:/-]&#123;1,64&#125;$</code>，不可被客户端请求头伪造
                    </span>
                  </label>
                </div>

                {/* Node Scope Selector */}
                <div className="space-y-2 rounded-lg border border-border bg-background/60 p-3">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <span className="text-xs font-medium text-foreground">
                      授权节点 Scope（必填至少 1 台）{" "}
                      <span className="font-mono text-primary">
                        已选 {draft.nodeScopeIds.length}/{nodes.length}
                      </span>
                    </span>
                    <div className="flex flex-wrap items-center gap-1.5">
                      <button
                        type="button"
                        onClick={() =>
                          setDraft((prev) => ({
                            ...prev,
                            nodeScopeIds: onlineNodeIds,
                          }))
                        }
                        className="rounded border border-border bg-card px-2 py-1 text-[11px] text-muted-foreground hover:bg-accent hover:text-foreground"
                      >
                        选全部在线 ({onlineNodeIds.length})
                      </button>
                      <button
                        type="button"
                        onClick={() =>
                          setDraft((prev) => ({
                            ...prev,
                            nodeScopeIds: nodes.map((n) => n.id),
                          }))
                        }
                        className="rounded border border-border bg-card px-2 py-1 text-[11px] text-muted-foreground hover:bg-accent hover:text-foreground"
                      >
                        全选
                      </button>
                      <button
                        type="button"
                        onClick={() =>
                          setDraft((prev) => ({ ...prev, nodeScopeIds: [] }))
                        }
                        className="rounded border border-border bg-card px-2 py-1 text-[11px] text-muted-foreground hover:bg-accent hover:text-foreground"
                      >
                        清空
                      </button>
                    </div>
                  </div>

                  {nodes.length > 4 && (
                    <div className="relative">
                      <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                      <input
                        type="search"
                        value={nodeSearch}
                        onChange={(e) => setNodeSearch(e.target.value)}
                        placeholder="按节点名称 / ID / 内网 IP 过滤..."
                        className="h-9 w-full rounded-md border border-input bg-background pl-8 pr-3 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring"
                      />
                    </div>
                  )}

                  {nodes.length === 0 ? (
                    <p className="py-3 text-center text-xs text-muted-foreground">
                      当前暂无已注册节点，请先在「节点资产」接入至少一台主机。
                    </p>
                  ) : (
                    <div
                      data-testid="token-form-node-list"
                      className="grid max-h-40 grid-cols-1 gap-1.5 overflow-y-auto pr-1 sm:grid-cols-2"
                    >
                      {filteredNodes.map((n) => {
                        const checked = draft.nodeScopeIds.includes(n.id);
                        const statusDot =
                          n.status === "online"
                            ? "bg-emerald-500"
                            : n.status === "relay_lost"
                              ? "bg-amber-500"
                              : "bg-rose-500";
                        return (
                          <label
                            key={n.id}
                            className={cn(
                              "flex min-h-[40px] cursor-pointer items-center gap-2 rounded-lg border px-2.5 py-1.5 text-xs transition-colors",
                              checked
                                ? "border-primary/50 bg-primary/10 text-foreground"
                                : "border-border bg-card text-muted-foreground hover:bg-accent/60 hover:text-foreground"
                            )}
                          >
                            <input
                              type="checkbox"
                              checked={checked}
                              onChange={() => toggleNodeScope(n.id)}
                              className="h-4 w-4 rounded border-input accent-primary"
                            />
                            <span
                              className={cn(
                                "h-2 w-2 shrink-0 rounded-full",
                                statusDot
                              )}
                            />
                            <span className="min-w-0 flex-1 truncate font-medium">
                              {n.name}
                            </span>
                            <span className="shrink-0 font-mono text-[10px] opacity-75">
                              {n.status === "online" ? "在线" : n.status}
                            </span>
                          </label>
                        );
                      })}
                    </div>
                  )}
                </div>

                {/* Capabilities */}
                <div className="space-y-2">
                  <span className="text-xs font-medium text-foreground">
                    授予能力（Capabilities）
                  </span>
                  <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                    {SERVICE_TOKEN_CAPABILITY_OPTIONS.map((cap) => {
                      const checked = draft.capabilities.includes(cap.value);
                      return (
                        <label
                          key={cap.value}
                          className={cn(
                            "flex cursor-pointer items-start gap-2.5 rounded-lg border p-2.5 text-xs transition-colors",
                            checked
                              ? "border-primary/50 bg-primary/10"
                              : "border-border bg-background/60 hover:bg-accent/50"
                          )}
                        >
                          <input
                            type="checkbox"
                            checked={checked}
                            onChange={() => toggleCapability(cap.value)}
                            data-testid={`token-cap-${cap.value}`}
                            className="mt-0.5 h-4 w-4 rounded border-input accent-primary"
                          />
                          <div className="min-w-0">
                            <div className="font-mono font-semibold text-foreground">
                              {cap.label}
                            </div>
                            <div className="mt-0.5 text-[11px] leading-snug text-muted-foreground">
                              {cap.description}
                            </div>
                          </div>
                        </label>
                      );
                    })}
                  </div>
                </div>

                {/* Risk Ceiling */}
                <div className="space-y-2">
                  <span className="text-xs font-medium text-foreground">
                    命令风险上限（max_risk_level）
                  </span>
                  <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                    <button
                      type="button"
                      onClick={() => handleChangeRiskLevel("L1")}
                      data-testid="token-risk-L1"
                      className={cn(
                        "flex min-h-[44px] flex-col items-start rounded-lg border p-3 text-left transition-colors",
                        draft.maxRiskLevel === "L1"
                          ? "border-emerald-500/60 bg-emerald-500/10"
                          : "border-border bg-background/60 hover:bg-accent/50"
                      )}
                    >
                      <span className="flex items-center gap-1.5 text-xs font-semibold text-emerald-700 dark:text-emerald-300">
                        <ShieldCheck className="h-4 w-4" />
                        L1 只读上限（默认推荐）
                      </span>
                      <span className="mt-1 text-[11px] text-muted-foreground">
                        仅允许通过 apis_exec_readonly 执行 L1 只读排查，MCP 列表默认隐藏 apis_exec_mutate。
                      </span>
                    </button>

                    <button
                      type="button"
                      onClick={() => handleChangeRiskLevel("L2")}
                      data-testid="token-risk-L2"
                      className={cn(
                        "flex min-h-[44px] flex-col items-start rounded-lg border p-3 text-left transition-colors",
                        draft.maxRiskLevel === "L2"
                          ? "border-amber-500/60 bg-amber-500/10"
                          : "border-border bg-background/60 hover:bg-accent/50"
                      )}
                    >
                      <span className="flex items-center gap-1.5 text-xs font-semibold text-amber-700 dark:text-amber-300">
                        <ShieldAlert className="h-4 w-4" />
                        L2 普通变更上限
                      </span>
                      <span className="mt-1 text-[11px] text-muted-foreground">
                        开放 apis_exec_mutate 变更提议；L3 毁灭性红线始终由服务端 AST 引擎硬拦截。
                      </span>
                    </button>
                  </div>
                </div>

                {/* L2 Approval Policy (only when L2 is selected) */}
                {draft.maxRiskLevel === "L2" && (
                  <div className="space-y-2.5 rounded-lg border border-border bg-background/60 p-3">
                    <span className="text-xs font-medium text-foreground">
                      L2 审批策略（l2_approval_policy）
                    </span>
                    <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                      <label
                        className={cn(
                          "flex min-h-[44px] cursor-pointer items-start gap-2.5 rounded-lg border p-2.5 text-xs transition-colors",
                          draft.l2ApprovalPolicy === "apis_oob"
                            ? "border-blue-500/60 bg-blue-500/10"
                            : "border-border bg-card hover:bg-accent/50"
                        )}
                      >
                        <input
                          type="radio"
                          name="l2_approval_policy"
                          checked={draft.l2ApprovalPolicy === "apis_oob"}
                          onChange={() => handleChangeL2Policy("apis_oob")}
                          data-testid="token-policy-apis_oob"
                          className="mt-0.5 h-4 w-4 accent-primary"
                        />
                        <div>
                          <div className="font-semibold text-foreground">
                            回 APIS 人工审批（默认）
                          </div>
                          <div className="mt-0.5 text-[11px] text-muted-foreground">
                            L2 命令挂起并返回审批深链，须在 APIS 审计页点击批准后下发。有效期上限 365 天。
                          </div>
                        </div>
                      </label>

                      <label
                        className={cn(
                          "flex min-h-[44px] cursor-pointer items-start gap-2.5 rounded-lg border p-2.5 text-xs transition-colors",
                          draft.l2ApprovalPolicy === "client_delegated"
                            ? "border-amber-500/60 bg-amber-500/10"
                            : "border-border bg-card hover:bg-accent/50"
                        )}
                      >
                        <input
                          type="radio"
                          name="l2_approval_policy"
                          checked={
                            draft.l2ApprovalPolicy === "client_delegated"
                          }
                          onChange={() =>
                            handleChangeL2Policy("client_delegated")
                          }
                          data-testid="token-policy-client_delegated"
                          className="mt-0.5 h-4 w-4 accent-amber-500"
                        />
                        <div>
                          <div className="font-semibold text-amber-700 dark:text-amber-300">
                            客户端委托放行
                          </div>
                          <div className="mt-0.5 text-[11px] text-muted-foreground">
                            信任 DSH 原生确认弹窗，L2 命令经 apis_exec_mutate 直接签发执行。有效期上限收紧为 30 天。
                          </div>
                        </div>
                      </label>
                    </div>

                    {/* Prominent Amber Risk Warning Card for client_delegated */}
                    {draft.l2ApprovalPolicy === "client_delegated" && (
                      <div
                        data-testid="delegated-risk-warning"
                        className="flex items-start gap-2.5 rounded-lg border border-amber-500/50 bg-amber-500/10 p-3 text-xs text-amber-800 dark:text-amber-200"
                      >
                        <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" />
                        <div className="space-y-1 leading-relaxed">
                          <div className="font-semibold text-amber-900 dark:text-amber-200">
                            高权限委托放行风险提示
                          </div>
                          <p>
                            启用「客户端委托放行」后，APIS 服务端将信任外部客户端的人工确认直接执行 L2 变更（L3 毁灭性红线与只读工具防偷渡仍强制生效）。系统已自动将有效期上限收紧至{" "}
                            <strong className="font-mono">30 天</strong>（默认{" "}
                            <strong className="font-mono">7 天</strong>），强烈建议下方配置{" "}
                            <code className="rounded bg-amber-500/20 px-1 font-mono">
                              allowed_cidrs
                            </code>{" "}
                            来源白名单，且在 DSH 中务必将{" "}
                            <code className="rounded bg-amber-500/20 px-1 font-mono">
                              apis_exec_mutate
                            </code>{" "}
                            保持 Ask Every Time。
                          </p>
                        </div>
                      </div>
                    )}
                  </div>
                )}

                {/* TTL & Allowed CIDRs */}
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      有效期（天）
                    </span>
                    <input
                      type="number"
                      min={ttlBounds.minDays}
                      max={ttlBounds.maxDays}
                      value={draft.expiresInDays}
                      onChange={(e) => {
                        const val = Number.parseInt(e.target.value, 10);
                        setDraft((prev) => ({
                          ...prev,
                          expiresInDays: Number.isFinite(val) ? val : 0,
                        }));
                      }}
                      data-testid="token-form-ttl"
                      className="h-11 rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    />
                    <span
                      data-testid="token-form-ttl-hint"
                      className="text-[11px] text-muted-foreground"
                    >
                      范围 {ttlBounds.minDays}–{ttlBounds.maxDays} 天（默认{" "}
                      {ttlBounds.defaultDays} 天）
                    </span>
                  </label>

                  <div className="flex flex-col gap-1.5 sm:col-span-2">
                    <label
                      htmlFor="token-allowed-cidrs"
                      className={cn(
                        "text-xs font-medium",
                        draft.maxRiskLevel === "L2" &&
                          draft.l2ApprovalPolicy === "client_delegated"
                          ? "text-amber-700 dark:text-amber-300"
                          : "text-foreground"
                      )}
                    >
                      允许来源 CIDR 白名单（allowed_cidrs，
                      {draft.maxRiskLevel === "L2" &&
                      draft.l2ApprovalPolicy === "client_delegated"
                        ? "强烈推荐填写"
                        : "留空则不限来源 IP"}
                      ）
                    </label>
                    <input
                      id="token-allowed-cidrs"
                      type="text"
                      value={draft.allowedCidrsText}
                      onChange={(e) =>
                        setDraft((prev) => ({
                          ...prev,
                          allowedCidrsText: e.target.value,
                        }))
                      }
                      placeholder="127.0.0.1/32, 100.64.0.0/10"
                      data-testid="token-form-cidrs"
                      className={cn(
                        "h-11 rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
                        draft.maxRiskLevel === "L2" &&
                          draft.l2ApprovalPolicy === "client_delegated"
                          ? "border-amber-500/60"
                          : "border-input"
                      )}
                    />
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="text-[11px] text-muted-foreground">
                        快捷填入：
                      </span>
                      {CIDR_PRESETS.map((preset) => (
                        <button
                          key={preset.cidr}
                          type="button"
                          onClick={() =>
                            setDraft((prev) => ({
                              ...prev,
                              allowedCidrsText: appendCIDRPreset(
                                prev.allowedCidrsText,
                                preset.cidr
                              ),
                            }))
                          }
                          className="rounded border border-border bg-muted/40 px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
                        >
                          + {preset.cidr} ({preset.label})
                        </button>
                      ))}
                    </div>
                  </div>
                </div>
              </div>

              {/* Modal Footer */}
              <div className="flex flex-col-reverse gap-2 border-t border-border bg-card px-4 py-3 sm:flex-row sm:justify-end sm:px-5">
                <Button
                  type="button"
                  variant="outline"
                  disabled={submitting}
                  onClick={() => setCreateOpen(false)}
                  className="min-h-[44px] md:min-h-[38px]"
                >
                  取消
                </Button>
                <Button
                  type="submit"
                  disabled={submitting || nodes.length === 0}
                  data-testid="token-form-submit"
                  className="min-h-[44px] gap-1.5 md:min-h-[38px]"
                >
                  {submitting && <Loader2 className="h-4 w-4 animate-spin" />}
                  <span>签发服务令牌</span>
                </Button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* ================================================================== */}
      {/* One-Time Secret & DSH MCP JSON Reveal Modal                        */}
      {/* Backdrop click & Escape are intentionally disabled (Revision #4)   */}
      {/* ================================================================== */}
      {createdSecret && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-4"
          role="dialog"
          aria-modal="true"
          aria-labelledby="created-token-secret-title"
          data-testid="created-token-secret-modal"
        >
          <div className="fixed inset-0 bg-slate-950/80 backdrop-blur-sm" />

          <div className="relative z-10 flex max-h-[90vh] w-full max-w-2xl flex-col overflow-hidden rounded-xl border border-amber-500/50 bg-card shadow-2xl">
            <div className="border-b border-border px-4 py-3.5 sm:px-5">
              <div className="flex items-center gap-2">
                <KeyRound className="h-5 w-5 shrink-0 text-emerald-600 dark:text-emerald-400" />
                <h3
                  id="created-token-secret-title"
                  className="text-base font-semibold text-foreground"
                >
                  服务令牌已签发（仅此一次展示明文）
                </h3>
              </div>
              <p className="mt-1 text-xs text-muted-foreground">
                令牌名称：<strong className="text-foreground">{createdSecret.token.name}</strong> · 来源标签：
                <code className="ml-1 font-mono text-foreground">
                  {createdSecret.token.actor_label}
                </code>
              </p>
              {createdSecret.token.capabilities.length > 0 && (
                <div
                  data-testid="created-token-capabilities"
                  className="mt-2 flex flex-wrap items-center gap-1.5"
                >
                  {createdSecret.token.capabilities.map((cap) => (
                    <span
                      key={cap}
                      className={cn(
                        "inline-flex items-center rounded border px-1.5 py-0.5 font-mono text-[10px]",
                        cap === "skills:read"
                          ? "border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
                          : "border-border/80 bg-muted/40 text-muted-foreground"
                      )}
                    >
                      {cap}
                    </span>
                  ))}
                </div>
              )}
            </div>

            <div className="flex-1 space-y-4 overflow-y-auto px-4 py-4 sm:px-5">
              {/* Irreversible Warning */}
              <div className="flex items-start gap-2.5 rounded-lg border border-rose-500/45 bg-rose-500/10 p-3 text-xs text-rose-700 dark:text-rose-300">
                <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
                <span>
                  APIS 仅在数据库保存令牌 SHA-256 摘要，
                  <strong>关闭本弹窗后无法再次查看明文令牌</strong>
                  。请立即复制并妥善保存。
                </span>
              </div>

              {/* Raw Token Copy Area */}
              <div className="space-y-1.5">
                <div className="flex items-center justify-between gap-2">
                  <span className="text-xs font-semibold text-foreground">
                    Agent Service Token 明文
                  </span>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => void handleCopyRawToken()}
                    data-testid="copy-raw-token-btn"
                    className="min-h-[44px] gap-1.5 md:min-h-[32px]"
                  >
                    {copiedToken ? (
                      <>
                        <Check className="h-3.5 w-3.5 text-emerald-600 dark:text-emerald-400" />
                        <span className="text-emerald-700 dark:text-emerald-300">
                          已复制明文
                        </span>
                      </>
                    ) : (
                      <>
                        <Copy className="h-3.5 w-3.5" />
                        <span>复制明文令牌</span>
                      </>
                    )}
                  </Button>
                </div>
                <div className="min-w-0 max-w-full overflow-x-auto rounded-lg border border-slate-800 bg-slate-950 px-3 py-2.5">
                  <code
                    data-testid="created-raw-token-value"
                    className="whitespace-pre font-mono text-xs text-emerald-300"
                  >
                    {createdSecret.raw_token}
                  </code>
                </div>
              </div>

              {/* DSH / MCP JSON Config Snippet */}
              <div className="space-y-1.5">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div>
                    <span className="text-xs font-semibold text-foreground">
                      DeepSeek Harness / MCP JSON 配置片段
                    </span>
                    <div className="font-mono text-[11px] text-muted-foreground">
                      Endpoint: {resolvedMCPEndpoint}
                    </div>
                  </div>
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => void handleCopyMCPConfig()}
                    data-testid="copy-mcp-json-btn"
                    className="min-h-[44px] gap-1.5 md:min-h-[32px]"
                  >
                    {copiedMCPConfig ? (
                      <>
                        <Check className="h-3.5 w-3.5 text-emerald-600 dark:text-emerald-400" />
                        <span className="text-emerald-700 dark:text-emerald-300">
                          已复制 JSON
                        </span>
                      </>
                    ) : (
                      <>
                        <Copy className="h-3.5 w-3.5" />
                        <span>一键复制 MCP JSON</span>
                      </>
                    )}
                  </Button>
                </div>

                <div className="min-w-0 max-w-full overflow-x-auto rounded-lg border border-slate-800 bg-slate-950 p-3">
                  <pre
                    data-testid="created-mcp-json-value"
                    className="m-0 whitespace-pre font-mono text-xs leading-relaxed text-slate-100"
                  >
                    {dshMCPConfigJSON}
                  </pre>
                </div>
              </div>

              {/* Prominent DSH Tool Permission Advice */}
              <div
                data-testid="dsh-tool-permission-advice"
                className="flex items-start gap-2.5 rounded-lg border border-amber-500/45 bg-amber-500/10 p-3 text-xs text-amber-800 dark:text-amber-200"
              >
                <ShieldAlert className="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" />
                <p className="leading-relaxed">
                  <strong>DSH 工具权限配置建议：</strong>
                  建议在 DSH 中将{" "}
                  <code className="rounded bg-amber-500/20 px-1 font-mono font-semibold">
                    apis_exec_readonly
                  </code>{" "}
                  设为 <strong>Always Allow</strong>，将{" "}
                  <code className="rounded bg-amber-500/20 px-1 font-mono font-semibold">
                    apis_exec_mutate
                  </code>{" "}
                  严格保持 <strong>Ask Every Time</strong>。
                </p>
              </div>
            </div>

            <div className="flex justify-end border-t border-border bg-card px-4 py-3 sm:px-5">
              <Button
                type="button"
                onClick={handleCloseSecretModal}
                data-testid="confirm-close-secret-modal-btn"
                className="min-h-[44px] w-full sm:w-auto md:min-h-[38px]"
              >
                我已妥善保存，关闭
              </Button>
            </div>
          </div>
        </div>
      )}

      {/* ================================================================== */}
      {/* Revoke Confirmation Dialog                                         */}
      {/* ================================================================== */}
      {revokeTarget && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center p-4"
          role="dialog"
          aria-modal="true"
          aria-labelledby="revoke-token-dialog-title"
          data-testid="revoke-service-token-dialog"
        >
          <div
            className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
            onClick={() => {
              if (!revoking) setRevokeTarget(null);
            }}
          />
          <div className="relative z-10 w-full max-w-md rounded-xl border border-border bg-card p-5 shadow-2xl">
            <div className="flex items-start gap-3">
              <div className="mt-0.5 flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-rose-500/40 bg-rose-500/15 text-rose-600 dark:text-rose-400">
                <AlertTriangle className="h-4 w-4" />
              </div>
              <div className="min-w-0 flex-1">
                <h3
                  id="revoke-token-dialog-title"
                  className="text-sm font-semibold text-foreground"
                >
                  确认吊销服务令牌「{revokeTarget.name}」？
                </h3>
                <p className="mt-1.5 text-xs leading-relaxed text-muted-foreground">
                  吊销后前缀为{" "}
                  <code className="font-mono text-foreground">
                    {revokeTarget.token_prefix}...
                  </code>{" "}
                  的令牌将立即永久失效，无法恢复；同时系统会
                  <strong className="text-rose-700 dark:text-rose-300">
                    自动取消该令牌名下所有待审批（pending_approval）外部单据
                  </strong>
                  ，历史审计记录将保留。
                </p>
              </div>
            </div>

            <div className="mt-5 flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
              <Button
                type="button"
                variant="outline"
                disabled={revoking}
                onClick={() => setRevokeTarget(null)}
                className="min-h-[44px] md:min-h-[36px]"
              >
                取消
              </Button>
              <Button
                type="button"
                variant="destructive"
                disabled={revoking}
                onClick={() => void handleConfirmRevoke()}
                data-testid="revoke-token-confirm-btn"
                className="min-h-[44px] gap-1.5 md:min-h-[36px]"
              >
                {revoking && <Loader2 className="h-4 w-4 animate-spin" />}
                <span>确认吊销</span>
              </Button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
