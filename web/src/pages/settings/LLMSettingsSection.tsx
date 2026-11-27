import { useCallback, useEffect, useState } from "react";
import {
  AlertTriangle,
  CheckCircle2,
  Cpu,
  KeyRound,
  Loader2,
  Pencil,
  PlugZap,
  Plus,
  Star,
  Trash2,
  XCircle,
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

interface CardTestState {
  loading: boolean;
  result?: LLMConnectionTestResult;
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
    return () => controller.abort();
  }, [loadProviders]);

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

  const formatMaskedKey = (p: LLMProviderDTO): string => {
    if (p.api_key_masked && p.api_key_masked.trim()) {
      return p.api_key_masked;
    }
    if (p.api_key_set) {
      return "已加密存储 (********)";
    }
    return "未设置";
  };

  return (
    <div data-testid="settings-section-llm" className="space-y-5">
      {/* Section Header */}
      <div className="flex flex-col gap-3 border-b border-border pb-4 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h2 className="text-lg font-semibold text-foreground">LLM 模型配置</h2>
          <p className="mt-1 text-xs text-muted-foreground">
            管理 OpenAI 兼容大语言模型接入点，密钥采用服务端 AES-GCM 加密落盘，绝不明文回显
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
          className="flex items-center gap-2.5 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-300"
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
            添加至少一个支持 Tool Calling 的 OpenAI 兼容模型（如 GPT-4o、DeepSeek、Claude 中转或本地 Ollama）后，即可在 AI 排障工作台启动自动化诊断。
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
            const isDeleting = busyDeleteId === provider.id;
            const isSettingDefault = busyDefaultId === provider.id;
            const awaitingConfirm = confirmDeleteId === provider.id;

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
                  <div className="min-w-0 space-y-1.5">
                    <div className="flex flex-wrap items-center gap-2">
                      <h3 className="text-sm font-semibold text-foreground">
                        {provider.name}
                      </h3>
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

                    <div className="flex flex-wrap items-center gap-x-4 gap-y-1.5 text-xs text-muted-foreground">
                      <span className="inline-flex items-center gap-1.5">
                        <Cpu className="h-3.5 w-3.5 shrink-0 text-primary" />
                        <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-foreground">
                          {provider.model_id}
                        </code>
                      </span>

                      <span className="inline-flex items-center gap-1.5 font-mono">
                        <KeyRound className="h-3.5 w-3.5 shrink-0" />
                        <span data-testid={`llm-masked-key-${provider.id}`}>
                          {formatMaskedKey(provider)}
                        </span>
                      </span>

                      <span className="font-mono">
                        Temp: {Number(provider.temperature ?? 0.1).toFixed(1)}
                      </span>

                      <span className="font-mono">
                        Max Steps: {provider.max_tool_steps || 15}
                      </span>
                    </div>

                    <div className="apis-terminal-scroll overflow-x-auto pt-0.5">
                      <code className="whitespace-nowrap font-mono text-[11px] text-muted-foreground">
                        {provider.base_url}
                      </code>
                    </div>
                  </div>
                </div>

                {/* Inline Test Result Badge */}
                {testState && !testState.loading && (testState.result || testState.error) && (
                  <div
                    data-testid={`llm-card-test-result-${provider.id}`}
                    className={cn(
                      "mt-3 flex items-start gap-2 rounded-lg border px-3 py-2 text-xs",
                      testState.error || !testState.result?.ok
                        ? "border-rose-500/40 bg-rose-500/10 text-rose-300"
                        : testState.result.tool_calling_supported
                          ? "border-emerald-500/40 bg-emerald-500/10 text-emerald-300"
                          : "border-amber-500/40 bg-amber-500/10 text-amber-300"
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
                        <span>{testState.error}</span>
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
                        <span>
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

      <LLMProviderModal
        open={modalOpen}
        editingProvider={editingProvider}
        onClose={() => {
          setModalOpen(false);
          setEditingProvider(null);
        }}
        onSaved={handleSaved}
      />
    </div>
  );
}
