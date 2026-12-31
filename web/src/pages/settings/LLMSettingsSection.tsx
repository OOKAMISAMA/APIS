import { useCallback, useEffect, useState } from "react";
import {
  AlertTriangle,
  CheckCircle2,
  Clock,
  Cpu,
  Eye,
  KeyRound,
  Loader2,
  Pencil,
  PlugZap,
  Plus,
  RefreshCw,
  Save,
  ShieldCheck,
  ShieldOff,
  SlidersHorizontal,
  Star,
  Trash2,
  XCircle,
  Zap,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  type LLMConnectionTestResult,
  type LLMProviderDTO,
} from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { useSSEStore } from "@/stores/sseStore";
import { LLMProviderModal } from "./LLMProviderModal";
import {
  formatOAuthExpiry,
  getOAuthStatusMeta,
  getProviderBadgeMeta,
} from "./providerMeta";
import {
  DEFAULT_AI_MAX_STEPS,
  MAX_AI_MAX_STEPS,
  MIN_AI_MAX_STEPS,
  refreshProviderOAuth,
  updateAIMaxSteps,
} from "./settingsApi";

interface CardTestState {
  loading: boolean;
  result?: LLMConnectionTestResult;
  error?: string;
}

interface CardRefreshState {
  loading: boolean;
  message?: string;
  error?: string;
}

export function LLMSettingsSection() {
  const [providers, setProviders] = useState<LLMProviderDTO[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  const [modalOpen, setModalOpen] = useState(false);
  const [editingProvider, setEditingProvider] = useState<LLMProviderDTO | null>(
    null
  );

  const [busyDefaultId, setBusyDefaultId] = useState<string | null>(null);
  const [confirmDeleteId, setConfirmDeleteId] = useState<string | null>(null);
  const [busyDeleteId, setBusyDeleteId] = useState<string | null>(null);
  const [testStates, setTestStates] = useState<Record<string, CardTestState>>(
    {}
  );
  const [refreshStates, setRefreshStates] = useState<
    Record<string, CardRefreshState>
  >({});
  const [warmingEnabled, setWarmingEnabled] = useState(false);
  const [warmingLoading, setWarmingLoading] = useState(true);
  const [warmingSaving, setWarmingSaving] = useState(false);
  const [warmingMessage, setWarmingMessage] = useState<string | null>(null);
  const [warmingError, setWarmingError] = useState<string | null>(null);

  const [savedMaxSteps, setSavedMaxSteps] = useState<number>(
    DEFAULT_AI_MAX_STEPS
  );
  const [maxStepsInput, setMaxStepsInput] = useState<string>(
    String(DEFAULT_AI_MAX_STEPS)
  );
  const [maxStepsSaving, setMaxStepsSaving] = useState(false);
  const [maxStepsMessage, setMaxStepsMessage] = useState<string | null>(null);
  const [maxStepsError, setMaxStepsError] = useState<string | null>(null);

  const syncBadge = useCallback((list: LLMProviderDTO[]) => {
    useSSEStore.getState().setNavigationBadges({
      hasLLMProvider: list.length > 0,
    });
  }, []);

  const loadProviders = useCallback(
    async (signal?: AbortSignal) => {
      setLoading(true);
      setError(null);
      try {
        const res = await api.settings.listLLMProviders(signal);
        const list = res.providers ?? [];
        setProviders(list);
        syncBadge(list);
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        setError(
          err instanceof APIError ? err.message : "加载 LLM 模型配置列表失败"
        );
      } finally {
        if (!signal?.aborted) {
          setLoading(false);
        }
      }
    },
    [syncBadge]
  );

  useEffect(() => {
    const controller = new AbortController();
    void loadProviders(controller.signal);
    setWarmingLoading(true);
    api.settings
      .get(controller.signal)
      .then((res) => {
        if (!controller.signal.aborted) {
          setWarmingEnabled(Boolean(res.approval_cache_warming_enabled));
          const loadedSteps =
            typeof res.ai_max_steps === "number" && res.ai_max_steps > 0
              ? res.ai_max_steps
              : DEFAULT_AI_MAX_STEPS;
          setSavedMaxSteps(loadedSteps);
          setMaxStepsInput(String(loadedSteps));
        }
      })
      .catch(() => {
        // Keep default false on transient failure.
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setWarmingLoading(false);
        }
      });
    return () => controller.abort();
  }, [loadProviders]);

  const parsedMaxSteps = Number(maxStepsInput.trim());
  const maxStepsValidationError =
    maxStepsInput.trim() === "" ||
    !Number.isInteger(parsedMaxSteps) ||
    parsedMaxSteps < MIN_AI_MAX_STEPS ||
    parsedMaxSteps > MAX_AI_MAX_STEPS
      ? `最大执行步数须为 ${MIN_AI_MAX_STEPS} ~ ${MAX_AI_MAX_STEPS} 之间的整数`
      : null;
  const maxStepsDirty =
    !maxStepsValidationError && parsedMaxSteps !== savedMaxSteps;

  const handleSaveMaxSteps = async () => {
    if (maxStepsSaving) return;
    setMaxStepsError(null);
    setMaxStepsMessage(null);
    if (maxStepsValidationError) {
      setMaxStepsError(maxStepsValidationError);
      return;
    }
    setMaxStepsSaving(true);
    try {
      const res = await updateAIMaxSteps(parsedMaxSteps);
      const persisted = res.ai_max_steps ?? parsedMaxSteps;
      setSavedMaxSteps(persisted);
      setMaxStepsInput(String(persisted));
      setMaxStepsMessage(
        `主会话最大执行步数已更新为 ${persisted} 步，下一轮交互起立即生效。`
      );
    } catch (err) {
      setMaxStepsError(
        err instanceof APIError ? err.message : "保存主会话最大执行步数失败"
      );
    } finally {
      setMaxStepsSaving(false);
    }
  };

  const handleToggleWarming = async () => {
    if (warmingSaving) return;
    const next = !warmingEnabled;
    setWarmingSaving(true);
    setWarmingError(null);
    setWarmingMessage(null);
    try {
      const res = await api.settings.updateCacheWarming(next);
      setWarmingEnabled(Boolean(res.approval_cache_warming_enabled));
      setWarmingMessage(
        res.approval_cache_warming_enabled
          ? "已开启审批期缓存保活（仅在 L2/L3 人工审批等待期生效）"
          : "已关闭审批期缓存保活"
      );
    } catch (err) {
      setWarmingError(
        err instanceof APIError ? err.message : "保存审批期缓存保活设置失败"
      );
    } finally {
      setWarmingSaving(false);
    }
  };

  const handleOpenCreate = () => {
    setEditingProvider(null);
    setModalOpen(true);
  };

  const handleOpenEdit = (provider: LLMProviderDTO) => {
    setEditingProvider(provider);
    setModalOpen(true);
  };

  const handleSaved = () => {
    setModalOpen(false);
    setEditingProvider(null);
    void loadProviders();
  };

  const handleSetDefault = async (provider: LLMProviderDTO) => {
    setBusyDefaultId(provider.id);
    setError(null);
    try {
      await api.settings.setDefaultLLMProvider(provider.id);
      setProviders((prev) =>
        prev.map((p) => ({
          ...p,
          is_default: p.id === provider.id,
        }))
      );
    } catch (err) {
      setError(err instanceof APIError ? err.message : "设置默认模型失败");
    } finally {
      setBusyDefaultId(null);
    }
  };

  const handleTestById = async (provider: LLMProviderDTO) => {
    setTestStates((prev) => ({
      ...prev,
      [provider.id]: { loading: true },
    }));
    try {
      const res = await api.settings.testLLMProviderById(provider.id);
      setTestStates((prev) => ({
        ...prev,
        [provider.id]: { loading: false, result: res },
      }));
    } catch (err) {
      setTestStates((prev) => ({
        ...prev,
        [provider.id]: {
          loading: false,
          error: err instanceof APIError ? err.message : "连通性测试失败",
        },
      }));
    }
  };

  const handleRefreshOAuth = async (provider: LLMProviderDTO) => {
    setRefreshStates((prev) => ({
      ...prev,
      [provider.id]: { loading: true },
    }));
    try {
      const res = await refreshProviderOAuth(provider.id);
      setProviders((prev) =>
        prev.map((p) =>
          p.id === provider.id
            ? {
                ...p,
                oauth_connected: res.oauth_connected,
                oauth_account_masked: res.oauth_account_masked,
                oauth_expires_at: res.oauth_expires_at,
                oauth_status: res.oauth_status,
              }
            : p
        )
      );
      setRefreshStates((prev) => ({
        ...prev,
        [provider.id]: {
          loading: false,
          message: `OAuth 令牌刷新成功，有效期至 ${formatOAuthExpiry(res.oauth_expires_at)}`,
        },
      }));
    } catch (err) {
      setRefreshStates((prev) => ({
        ...prev,
        [provider.id]: {
          loading: false,
          error:
            err instanceof APIError ? err.message : "刷新 Codex OAuth 令牌失败",
        },
      }));
    }
  };

  const handleDelete = async (provider: LLMProviderDTO) => {
    setBusyDeleteId(provider.id);
    setError(null);
    try {
      await api.settings.deleteLLMProvider(provider.id);
      setConfirmDeleteId(null);
      const next = providers.filter((p) => p.id !== provider.id);
      setProviders(next);
      syncBadge(next);
    } catch (err) {
      setError(err instanceof APIError ? err.message : "删除模型配置失败");
    } finally {
      setBusyDeleteId(null);
    }
  };

  return (
    <div data-testid="settings-section-llm" className="space-y-5">
      {/* Section Header */}
      <div className="flex flex-col gap-3 border-b border-border pb-4 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h2 className="text-lg font-semibold text-foreground">LLM 模型配置</h2>
          <p className="mt-1 text-xs text-muted-foreground">
            管理多供应商（OpenAI / Claude / Gemini / DeepSeek / OpenCode Go / Ollama / Codex OAuth）接入点，凭证采用服务端 AES-256-GCM 加密落盘，绝不明文回显
          </p>
        </div>

        <Button
          type="button"
          onClick={handleOpenCreate}
          data-testid="llm-add-btn"
          className="min-h-[44px] w-full gap-1.5 sm:w-auto md:min-h-[36px]"
        >
          <Plus className="h-4 w-4" />
          <span>新增模型配置</span>
        </Button>
      </div>

      {error && (
        <div
          role="alert"
          className="flex items-center gap-2.5 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
        >
          <XCircle className="h-4 w-4 shrink-0" />
          <span>{error}</span>
        </div>
      )}

      {loading ? (
        <div className="flex items-center justify-center gap-2 py-14 text-sm text-muted-foreground">
          <Loader2 className="h-5 w-5 animate-spin text-primary" />
          <span>正在加载模型配置...</span>
        </div>
      ) : providers.length === 0 ? (
        <div className="rounded-xl border border-blue-500/35 bg-blue-500/10 p-6 text-center">
          <div className="mx-auto flex h-11 w-11 items-center justify-center rounded-full bg-blue-500/15 text-blue-400">
            <Cpu className="h-5 w-5" />
          </div>
          <h3 className="mt-3 text-sm font-semibold text-foreground">
            尚未配置任何 LLM 模型
          </h3>
          <p className="mx-auto mt-1 max-w-md text-xs text-muted-foreground">
            支持 OpenAI、Claude、Gemini、DeepSeek、OpenCode Go、Ollama Pro / 自托管 Ollama 及 ChatGPT Codex OAuth。配置任意支持 Tool Calling 的模型后即可启动 AI 运维排障。
          </p>
          <Button
            type="button"
            onClick={handleOpenCreate}
            className="mt-4 min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <Plus className="h-4 w-4" />
            <span>立即配置首个模型</span>
          </Button>
        </div>
      ) : (
        <div className="grid grid-cols-1 gap-4">
          {providers.map((provider) => {
            const testState = testStates[provider.id];
            const refreshState = refreshStates[provider.id];
            const isDeleting = busyDeleteId === provider.id;
            const isSettingDefault = busyDefaultId === provider.id;
            const awaitingConfirm = confirmDeleteId === provider.id;

            const providerMeta = getProviderBadgeMeta(provider.provider_type);
            const wireApi = provider.wire_api || "openai_chat";
            const isCodexOAuth =
              provider.auth_type === "oauth_codex" ||
              provider.provider_type === "codex";
            const oauthMeta = getOAuthStatusMeta(provider.oauth_status);
            const canRefreshOAuth =
              isCodexOAuth &&
              (provider.oauth_connected ||
                provider.oauth_status === "valid" ||
                provider.oauth_status === "expiring_soon" ||
                provider.oauth_status === "expired");
            const isNoKeyMode =
              !isCodexOAuth &&
              (provider.auth_type === "none" || !provider.api_key_set);

            return (
              <article
                key={provider.id}
                data-testid={`llm-card-${provider.id}`}
                className={cn(
                  "rounded-xl border bg-background/60 p-4 transition-colors",
                  provider.is_default
                    ? "border-emerald-500/45 ring-1 ring-emerald-500/20"
                    : "border-border"
                )}
              >
                <div className="flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
                  <div className="min-w-0 flex-1 space-y-2">
                    {/* Title + Provider Type Badge + Wire API Tag + Default Badge */}
                    <div className="flex flex-wrap items-center gap-2">
                      <h3 className="text-sm font-semibold text-foreground">
                        {provider.name}
                      </h3>

                      <span
                        data-testid={`llm-provider-type-${provider.id}`}
                        className={cn(
                          "inline-flex items-center rounded-md px-2 py-0.5 text-[11px] font-medium",
                          providerMeta.badgeClass
                        )}
                      >
                        {providerMeta.shortName}
                      </span>

                      <code
                        data-testid={`llm-wire-api-${provider.id}`}
                        className="rounded border border-border bg-muted/80 px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground"
                      >
                        {wireApi}
                      </code>

                      {provider.supports_vision && (
                        <span
                          data-testid={`llm-vision-badge-${provider.id}`}
                          className="inline-flex items-center gap-1 rounded-md border border-emerald-500/35 bg-emerald-500/10 px-1.5 py-0.5 text-[10px] font-medium text-emerald-700 dark:text-emerald-300"
                        >
                          <Eye className="h-3 w-3 shrink-0" />
                          Vision
                        </span>
                      )}

                      {provider.is_default && (
                        <span
                          data-testid={`llm-default-badge-${provider.id}`}
                          className={cn(
                            "inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-[11px] font-medium",
                            SEMANTIC_STYLES.emerald.badge
                          )}
                        >
                          <Star className="h-3 w-3 fill-current" />
                          默认模型
                        </span>
                      )}
                    </div>

                    {/* Metadata Row: Model ID + Auth Status + Temp + Max Steps */}
                    <div className="flex flex-wrap items-center gap-x-4 gap-y-1.5 text-xs text-muted-foreground">
                      <span className="inline-flex items-center gap-1.5">
                        <Cpu className="h-3.5 w-3.5 shrink-0 text-primary" />
                        <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-foreground">
                          {provider.model_id}
                        </code>
                      </span>

                      {isCodexOAuth ? (
                        <div
                          data-testid={`llm-oauth-status-${provider.id}`}
                          className="flex flex-wrap items-center gap-2"
                        >
                          <span
                            className={cn(
                              "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[11px] font-medium",
                              oauthMeta.badgeClass
                            )}
                          >
                            <span
                              className={cn(
                                "h-1.5 w-1.5 rounded-full",
                                oauthMeta.dotClass
                              )}
                            />
                            {oauthMeta.label}
                          </span>
                          {provider.oauth_connected && (
                            <>
                              <span className="inline-flex items-center gap-1 font-mono text-[11px] text-foreground">
                                <ShieldCheck className="h-3.5 w-3.5 text-emerald-400" />
                                {provider.oauth_account_masked || "acct_***"}
                              </span>
                              {provider.oauth_expires_at && (
                                <span className="inline-flex items-center gap-1 font-mono text-[11px] text-muted-foreground">
                                  <Clock className="h-3 w-3 shrink-0" />
                                  {formatOAuthExpiry(provider.oauth_expires_at)}
                                </span>
                              )}
                            </>
                          )}
                        </div>
                      ) : isNoKeyMode ? (
                        <span
                          data-testid={`llm-masked-key-${provider.id}`}
                          className={cn(
                            "inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-[11px] font-medium",
                            SEMANTIC_STYLES.slate.badge
                          )}
                        >
                          <ShieldOff className="h-3 w-3 shrink-0" />
                          无密钥
                        </span>
                      ) : (
                        <span className="inline-flex items-center gap-1.5 font-mono">
                          <KeyRound className="h-3.5 w-3.5 shrink-0 text-emerald-400" />
                          <span data-testid={`llm-masked-key-${provider.id}`}>
                            {provider.api_key_masked?.trim() || "********"}
                          </span>
                        </span>
                      )}

                      <span className="font-mono">
                        Temp: {Number(provider.temperature ?? 0.1).toFixed(1)}
                      </span>

                      <span
                        data-testid={`llm-effective-max-steps-${provider.id}`}
                        title={`主会话统一使用下方全局「最大执行步数」（当前 ${savedMaxSteps} 步）；此模型历史单步回退值为 ${provider.max_tool_steps || 15} 步`}
                        className="font-mono"
                      >
                        主会话步数: {savedMaxSteps}（全局）
                      </span>

                      {provider.extra_config?.thinking_level && (
                        <span className="font-mono text-[11px] text-blue-700 dark:text-blue-300">
                          Think: {provider.extra_config.thinking_level}
                        </span>
                      )}
                    </div>

                    {/* Base URL (horizontal scrollable to avoid overflow) */}
                    <div className="apis-terminal-scroll overflow-x-auto pt-0.5">
                      <code className="whitespace-nowrap font-mono text-[11px] text-muted-foreground">
                        {provider.base_url}
                      </code>
                    </div>
                  </div>
                </div>

                {/* Inline OAuth Refresh Feedback */}
                {refreshState &&
                  !refreshState.loading &&
                  (refreshState.message || refreshState.error) && (
                    <div
                      data-testid={`llm-card-oauth-refresh-result-${provider.id}`}
                      className={cn(
                        "mt-3 flex items-start gap-2 rounded-lg border px-3 py-2 text-xs",
                        refreshState.error
                          ? "border-rose-500/40 bg-rose-500/10 text-rose-700 dark:text-rose-300"
                          : "border-emerald-500/40 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
                      )}
                    >
                      {refreshState.error ? (
                        <XCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                      ) : (
                        <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                      )}
                      <span className="break-words">
                        {refreshState.error || refreshState.message}
                      </span>
                    </div>
                  )}

                {/* Inline Test Result Badge */}
                {testState &&
                  !testState.loading &&
                  (testState.result || testState.error) && (
                    <div
                      data-testid={`llm-card-test-result-${provider.id}`}
                      className={cn(
                        "mt-3 flex items-start gap-2 rounded-lg border px-3 py-2 text-xs",
                        testState.error || !testState.result?.ok
                          ? "border-rose-500/40 bg-rose-500/10 text-rose-700 dark:text-rose-300"
                          : testState.result.tool_calling_supported
                            ? "border-emerald-500/40 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
                            : "border-amber-500/40 bg-amber-500/10 text-amber-700 dark:text-amber-300"
                      )}
                    >
                      {testState.error || !testState.result?.ok ? (
                        <XCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                      ) : testState.result.tool_calling_supported ? (
                        <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                      ) : (
                        <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                      )}
                      <div className="min-w-0">
                        {testState.error ? (
                          <span className="break-words">{testState.error}</span>
                        ) : testState.result?.ok ? (
                          <span>
                            连通成功 · 延迟{" "}
                            <strong className="font-mono">
                              {testState.result.latency_ms} ms
                            </strong>{" "}
                            ·{" "}
                            {testState.result.tool_calling_supported
                              ? "支持 Tool Calling"
                              : "不支持 Tool Calling"}
                            {testState.result.message
                              ? `（${testState.result.message}）`
                              : ""}
                          </span>
                        ) : (
                          <span className="break-words">
                            连通失败（{testState.result?.latency_ms ?? 0} ms）：
                            {testState.result?.message || "上游接口未正常响应"}
                          </span>
                        )}
                      </div>
                    </div>
                  )}

                {/* Per-Card Actions */}
                <div className="mt-3.5 flex flex-wrap items-center gap-2 border-t border-border/60 pt-3">
                  {!provider.is_default && (
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      disabled={isSettingDefault}
                      onClick={() => void handleSetDefault(provider)}
                      data-testid={`llm-set-default-${provider.id}`}
                      className="min-h-[44px] gap-1.5 text-xs md:min-h-[32px]"
                    >
                      {isSettingDefault ? (
                        <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      ) : (
                        <Star className="h-3.5 w-3.5" />
                      )}
                      <span>设为默认</span>
                    </Button>
                  )}

                  {canRefreshOAuth && (
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      disabled={Boolean(refreshState?.loading)}
                      onClick={() => void handleRefreshOAuth(provider)}
                      data-testid={`llm-refresh-oauth-${provider.id}`}
                      className={cn(
                        "min-h-[44px] gap-1.5 text-xs md:min-h-[32px]",
                        provider.oauth_status === "expired"
                          ? "border-rose-500/45 text-rose-700 hover:bg-rose-500/10 dark:text-rose-300"
                          : provider.oauth_status === "expiring_soon"
                            ? "border-amber-500/45 text-amber-700 hover:bg-amber-500/10 dark:text-amber-300"
                            : ""
                      )}
                    >
                      {refreshState?.loading ? (
                        <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      ) : (
                        <RefreshCw className="h-3.5 w-3.5" />
                      )}
                      <span>刷新 OAuth</span>
                    </Button>
                  )}

                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    disabled={Boolean(testState?.loading)}
                    onClick={() => void handleTestById(provider)}
                    data-testid={`llm-test-${provider.id}`}
                    className="min-h-[44px] gap-1.5 text-xs md:min-h-[32px]"
                  >
                    {testState?.loading ? (
                      <Loader2 className="h-3.5 w-3.5 animate-spin" />
                    ) : (
                      <PlugZap className="h-3.5 w-3.5" />
                    )}
                    <span>测试连通性</span>
                  </Button>

                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => handleOpenEdit(provider)}
                    data-testid={`llm-edit-${provider.id}`}
                    className="min-h-[44px] gap-1.5 text-xs md:min-h-[32px]"
                  >
                    <Pencil className="h-3.5 w-3.5" />
                    <span>编辑</span>
                  </Button>

                  {awaitingConfirm ? (
                    <div className="ml-auto flex items-center gap-1.5">
                      <span className="text-xs text-rose-400">确认删除？</span>
                      <Button
                        type="button"
                        variant="destructive"
                        size="sm"
                        disabled={isDeleting}
                        onClick={() => void handleDelete(provider)}
                        data-testid={`llm-confirm-delete-${provider.id}`}
                        className="min-h-[44px] gap-1 text-xs md:min-h-[32px]"
                      >
                        {isDeleting && (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                        )}
                        <span>确认</span>
                      </Button>
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        disabled={isDeleting}
                        onClick={() => setConfirmDeleteId(null)}
                        className="min-h-[44px] text-xs md:min-h-[32px]"
                      >
                        取消
                      </Button>
                    </div>
                  ) : (
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      onClick={() => setConfirmDeleteId(provider.id)}
                      data-testid={`llm-delete-${provider.id}`}
                      className="ml-auto min-h-[44px] gap-1.5 text-xs text-muted-foreground hover:bg-rose-500/10 hover:text-rose-400 md:min-h-[32px]"
                    >
                      <Trash2 className="h-3.5 w-3.5" />
                      <span>删除</span>
                    </Button>
                  )}
                </div>
              </article>
            );
          })}
        </div>
      )}

      {/* Main Session Max Execution Steps Card (#22-A) */}
      <div
        data-testid="ai-max-steps-card"
        className="rounded-xl border border-border bg-card/60 p-4"
      >
        <div className="flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
          <div className="min-w-0 flex-1 space-y-1">
            <div className="flex flex-wrap items-center gap-2">
              <SlidersHorizontal className="h-4 w-4 text-primary" />
              <label
                htmlFor="settings-ai-max-steps"
                className="text-sm font-semibold text-foreground"
              >
                最大执行步数
              </label>
              <span className="rounded-md border border-blue-500/35 bg-blue-500/10 px-1.5 py-0.5 font-mono text-[10px] font-medium text-blue-700 dark:text-blue-300">
                默认 {DEFAULT_AI_MAX_STEPS} · 范围 {MIN_AI_MAX_STEPS} ~{" "}
                {MAX_AI_MAX_STEPS}
              </span>
            </div>
            <p className="text-xs leading-relaxed text-muted-foreground">
              控制主交互排障会话单轮自动推理与工具调用的最大步数。调高步数可减少复杂排障中途暂停，但会增加上下文长度与大模型{" "}
              <span className="font-medium text-amber-700 dark:text-amber-300">
                Token 消耗风险
              </span>
              ；只读子代理与定时巡检任务使用各自独立步数上限，不受此项影响。
            </p>
          </div>

          <div className="flex shrink-0 flex-wrap items-center gap-2">
            <input
              id="settings-ai-max-steps"
              type="number"
              inputMode="numeric"
              min={MIN_AI_MAX_STEPS}
              max={MAX_AI_MAX_STEPS}
              step={1}
              disabled={warmingLoading || maxStepsSaving}
              value={maxStepsInput}
              onChange={(e) => {
                setMaxStepsInput(e.target.value);
                setMaxStepsError(null);
                setMaxStepsMessage(null);
              }}
              data-testid="settings-ai-max-steps-input"
              className={cn(
                "h-11 w-28 rounded-lg border bg-background px-3 font-mono text-sm text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
                maxStepsValidationError ? "border-rose-500" : "border-input"
              )}
            />
            <Button
              type="button"
              size="sm"
              disabled={
                warmingLoading ||
                maxStepsSaving ||
                Boolean(maxStepsValidationError) ||
                !maxStepsDirty
              }
              onClick={() => void handleSaveMaxSteps()}
              data-testid="settings-ai-max-steps-save-btn"
              className="min-h-[44px] gap-1.5 md:min-h-[36px]"
            >
              {maxStepsSaving ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <Save className="h-3.5 w-3.5" />
              )}
              <span>保存</span>
            </Button>
          </div>
        </div>

        {maxStepsValidationError && (
          <p
            data-testid="settings-ai-max-steps-validation-error"
            className="mt-2 text-xs text-rose-600 dark:text-rose-400"
          >
            {maxStepsValidationError}
          </p>
        )}
        {maxStepsMessage && (
          <div
            role="status"
            data-testid="settings-ai-max-steps-success"
            className="mt-2.5 flex items-center gap-1.5 rounded-md border border-emerald-500/35 bg-emerald-500/10 px-2.5 py-1.5 text-xs text-emerald-700 dark:text-emerald-300"
          >
            <CheckCircle2 className="h-3.5 w-3.5 shrink-0" />
            <span>{maxStepsMessage}</span>
          </div>
        )}
        {maxStepsError && (
          <div
            role="alert"
            data-testid="settings-ai-max-steps-error"
            className="mt-2.5 flex items-center gap-1.5 rounded-md border border-rose-500/35 bg-rose-500/10 px-2.5 py-1.5 text-xs text-rose-700 dark:text-rose-300"
          >
            <XCircle className="h-3.5 w-3.5 shrink-0" />
            <span>{maxStepsError}</span>
          </div>
        )}
      </div>

      {/* Approval-Scoped Cache Warming Toggle Card (Experimental, Default OFF) */}
      <div
        data-testid="approval-cache-warming-card"
        className="rounded-xl border border-border bg-card/60 p-4"
      >
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <div className="min-w-0 flex-1 space-y-1">
            <div className="flex flex-wrap items-center gap-2">
              <Zap className="h-4 w-4 text-amber-500" />
              <h3 className="text-sm font-semibold text-foreground">
                审批期缓存保活（实验性）
              </h3>
              <span className="rounded-md border border-amber-500/35 bg-amber-500/10 px-1.5 py-0.5 text-[10px] font-medium text-amber-700 dark:text-amber-300">
                默认关闭
              </span>
            </div>
            <p className="text-xs leading-relaxed text-muted-foreground">
              仅在等待 L2/L3 人工审批且当前上下文 ≥ 16K tokens 时，按 4.5
              分钟间隔最多保活 3 次（覆盖约 15
              分钟审批窗口），复用完全一致前缀并仅输出 1 token
              刷新上游缓存；自动跳过已配置 1h TTL 的 Claude、本地 Ollama
              及预算型思考模型，绝不在会话空闲期后台消耗额度。
            </p>
          </div>

          <div className="flex shrink-0 items-center gap-2">
            <button
              type="button"
              role="switch"
              aria-checked={warmingEnabled}
              disabled={warmingLoading || warmingSaving}
              onClick={() => void handleToggleWarming()}
              data-testid="approval-cache-warming-toggle"
              className={cn(
                "inline-flex min-h-[44px] min-w-[96px] items-center justify-center gap-2 rounded-lg border px-3 py-2 text-xs font-medium transition-colors sm:min-h-[36px]",
                warmingEnabled
                  ? "border-emerald-500/45 bg-emerald-500/15 text-emerald-700 hover:bg-emerald-500/20 dark:text-emerald-300"
                  : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground",
                (warmingLoading || warmingSaving) && "cursor-not-allowed opacity-60"
              )}
            >
              {warmingSaving || warmingLoading ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <span
                  className={cn(
                    "h-2 w-2 rounded-full",
                    warmingEnabled ? "bg-emerald-500" : "bg-muted-foreground/50"
                  )}
                />
              )}
              <span>{warmingEnabled ? "已开启" : "已关闭"}</span>
            </button>
          </div>
        </div>

        {warmingMessage && (
          <div className="mt-2.5 flex items-center gap-1.5 rounded-md border border-emerald-500/35 bg-emerald-500/10 px-2.5 py-1.5 text-xs text-emerald-700 dark:text-emerald-300">
            <CheckCircle2 className="h-3.5 w-3.5 shrink-0" />
            <span>{warmingMessage}</span>
          </div>
        )}
        {warmingError && (
          <div
            role="alert"
            className="mt-2.5 flex items-center gap-1.5 rounded-md border border-rose-500/35 bg-rose-500/10 px-2.5 py-1.5 text-xs text-rose-700 dark:text-rose-300"
          >
            <XCircle className="h-3.5 w-3.5 shrink-0" />
            <span>{warmingError}</span>
          </div>
        )}
      </div>

      <LLMProviderModal
        open={modalOpen}
        editingProvider={editingProvider}
        onClose={() => {
          setModalOpen(false);
          setEditingProvider(null);
        }}
        onSaved={handleSaved}
        onOAuthChanged={() => void loadProviders()}
      />
    </div>
  );
}
