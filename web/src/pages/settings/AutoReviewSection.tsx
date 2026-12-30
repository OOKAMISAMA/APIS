import { useCallback, useEffect, useMemo, useState } from "react";
import {
  CheckCircle2,
  Cpu,
  Loader2,
  RotateCcw,
  Save,
  Sparkles,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  type AutoReviewConfig,
  type LLMProviderDTO,
  type ModelSource,
  type ProviderPresetDTO,
  type RecommendedModelDTO,
} from "@/lib/api";
import { cn } from "@/lib/utils";
import {
  AUTO_REVIEW_BOUNDS,
  buildAutoReviewSubmitPayload,
  isAutoReviewDraftDirty,
  isFollowSessionModelDraft,
  normalizeAutoReviewConfig,
  type AutoReviewFieldErrors,
  type AutoReviewFormDraft,
} from "./autoReviewHelpers";
import { ModelCombobox } from "./ModelCombobox";
import { fetchLLMProviderModels, getLLMProviderPresets } from "./settingsApi";

interface AutoReviewSectionProps {
  initialConfig?: AutoReviewConfig | null;
  onSaved: (next: AutoReviewConfig) => void;
}

export function AutoReviewSection({
  initialConfig,
  onSaved,
}: AutoReviewSectionProps) {
  const baseline = useMemo(
    () => normalizeAutoReviewConfig(initialConfig),
    [initialConfig]
  );

  const [draft, setDraft] = useState<AutoReviewFormDraft>(() => ({
    ...baseline,
  }));
  const [providers, setProviders] = useState<LLMProviderDTO[]>([]);
  const [presetsByType, setPresetsByType] = useState<
    Record<string, ProviderPresetDTO>
  >({});
  const [loadingProviders, setLoadingProviders] = useState(true);

  const [fetchedModels, setFetchedModels] = useState<
    RecommendedModelDTO[] | null
  >(null);
  const [modelsSource, setModelsSource] = useState<ModelSource | null>(null);
  const [modelsWarning, setModelsWarning] = useState<string | null>(null);
  const [modelsFetchError, setModelsFetchError] = useState<string | null>(null);
  const [fetchingModels, setFetchingModels] = useState(false);

  const [fieldErrors, setFieldErrors] = useState<AutoReviewFieldErrors>({});
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [saveSuccess, setSaveSuccess] = useState<string | null>(null);

  useEffect(() => {
    setDraft({ ...baseline });
    setFieldErrors({});
  }, [baseline]);

  useEffect(() => {
    const controller = new AbortController();
    setLoadingProviders(true);
    Promise.allSettled([
      api.settings.listLLMProviders(controller.signal),
      getLLMProviderPresets(controller.signal),
    ])
      .then(([providersRes, presetsRes]) => {
        if (controller.signal.aborted) return;
        if (providersRes.status === "fulfilled" && providersRes.value) {
          setProviders(providersRes.value.providers ?? []);
        }
        if (presetsRes.status === "fulfilled" && presetsRes.value) {
          const map: Record<string, ProviderPresetDTO> = {};
          for (const preset of presetsRes.value.presets ?? []) {
            map[preset.provider_type] = preset;
          }
          setPresetsByType(map);
        }
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoadingProviders(false);
        }
      });
    return () => controller.abort();
  }, []);

  const selectedProvider = useMemo(
    () => providers.find((p) => p.id === draft.provider_id.trim()) ?? null,
    [providers, draft.provider_id]
  );

  const presetModels = useMemo<RecommendedModelDTO[]>(() => {
    const list: RecommendedModelDTO[] = [];
    if (selectedProvider?.model_id) {
      list.push({
        id: selectedProvider.model_id,
        label: `${selectedProvider.model_id}（供应商默认）`,
        supports_vision: selectedProvider.supports_vision,
      });
    }
    const preset = selectedProvider
      ? presetsByType[selectedProvider.provider_type]
      : undefined;
    if (preset?.recommended_models) {
      for (const m of preset.recommended_models) {
        if (!list.some((item) => item.id === m.id)) {
          list.push(m);
        }
      }
    }
    return list;
  }, [presetsByType, selectedProvider]);

  const handleFetchModelsForProvider = useCallback(async () => {
    const pid = draft.provider_id.trim();
    if (!pid || fetchingModels) return;
    setFetchingModels(true);
    setModelsFetchError(null);
    setModelsWarning(null);
    try {
      const res = await fetchLLMProviderModels({
        provider_id: pid,
        provider_type: selectedProvider?.provider_type,
        wire_api: selectedProvider?.wire_api,
        auth_type: selectedProvider?.auth_type,
        base_url: selectedProvider?.base_url,
        model_id: draft.model_id.trim() || selectedProvider?.model_id,
      });
      setFetchedModels(res.models ?? []);
      setModelsSource(res.source ?? null);
      setModelsWarning(res.warning ?? null);
    } catch (err) {
      setModelsFetchError(
        err instanceof APIError ? err.message : "拉取模型列表失败，可直接手动输入 Model ID"
      );
    } finally {
      setFetchingModels(false);
    }
  }, [draft.model_id, draft.provider_id, fetchingModels, selectedProvider]);

  const followSessionModel = isFollowSessionModelDraft(draft);
  const dirty = isAutoReviewDraftDirty(draft, baseline);

  const handleSelectProvider = (nextProviderId: string) => {
    setSaveError(null);
    setSaveSuccess(null);
    setFieldErrors((prev) => ({ ...prev, model: undefined }));
    setFetchedModels(null);
    setModelsSource(null);
    setModelsWarning(null);
    setModelsFetchError(null);

    const trimmed = nextProviderId.trim();
    if (!trimmed) {
      // Paired empty submission when returning to "follow current session model"
      setDraft((prev) => ({
        ...prev,
        provider_id: "",
        model_id: "",
      }));
      return;
    }

    const found = providers.find((p) => p.id === trimmed);
    setDraft((prev) => ({
      ...prev,
      provider_id: trimmed,
      model_id: found?.model_id || (prev.provider_id === trimmed ? prev.model_id : ""),
    }));
  };

  const handleReset = () => {
    setDraft({ ...baseline });
    setFieldErrors({});
    setSaveError(null);
    setSaveSuccess(null);
    setFetchedModels(null);
    setModelsSource(null);
    setModelsWarning(null);
    setModelsFetchError(null);
  };

  const handleSave = async () => {
    setSaveError(null);
    setSaveSuccess(null);
    const validated = buildAutoReviewSubmitPayload(draft);
    if (!validated.ok) {
      setFieldErrors(validated.errors);
      setSaveError(validated.firstError);
      return;
    }

    setFieldErrors({});
    setSaving(true);
    try {
      const res = await api.settings.updateAutoReview(validated.payload);
      const saved = normalizeAutoReviewConfig(
        res?.auto_review ?? validated.payload
      );
      setDraft({ ...saved });
      onSaved(saved);
      setSaveSuccess("智能自动审查配置已保存并立即生效");
    } catch (err) {
      setSaveError(
        err instanceof APIError
          ? err.message
          : "保存智能自动审查配置失败，请检查参数后重试"
      );
    } finally {
      setSaving(false);
    }
  };

  const confidenceNumeric = Number(draft.min_confidence);
  const timeoutNumeric = Number(draft.timeout_sec);

  return (
    <section
      aria-label="智能自动审查配置"
      data-testid="settings-auto-review-card"
      className="space-y-4 rounded-xl border border-indigo-500/35 bg-indigo-500/[0.04] p-4 dark:bg-indigo-950/15"
    >
      {/* Card Header */}
      <div className="flex flex-col gap-3 sm:flex-row sm:items-start sm:justify-between">
        <div className="space-y-1">
          <div className="flex flex-wrap items-center gap-2">
            <Sparkles className="h-4 w-4 text-indigo-600 dark:text-indigo-400" />
            <h3 className="text-sm font-semibold text-foreground">
              智能自动审查（Smart Auto Review）
            </h3>
            <span className="rounded-md border border-indigo-500/35 bg-indigo-500/15 px-2 py-0.5 text-[11px] font-medium text-indigo-800 dark:text-indigo-200">
              Layer 2 有界语义审查
            </span>
          </div>
          <p className="text-xs leading-relaxed text-muted-foreground">
            会话开启智能自动模式后，针对未命中静态白名单但通过 Layer 0
            硬拦截的灰区命令，调用无状态零信任 LLM 裁判判定是否免人工审批放行；超时、异常或低置信度一律降级为人工审批。
          </p>
        </div>

        <div className="flex shrink-0 items-center gap-2">
          {dirty && (
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={saving}
              onClick={handleReset}
              data-testid="auto-review-reset-btn"
              className="min-h-[44px] gap-1.5 md:min-h-[34px]"
            >
              <RotateCcw className="h-3.5 w-3.5" />
              <span>撤销</span>
            </Button>
          )}
          <Button
            type="button"
            size="sm"
            disabled={saving || !dirty}
            onClick={() => void handleSave()}
            data-testid="auto-review-save-btn"
            className="min-h-[44px] gap-1.5 md:min-h-[34px]"
          >
            {saving ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <Save className="h-3.5 w-3.5" />
            )}
            <span>保存审查配置</span>
          </Button>
        </div>
      </div>

      {/* Feedback Alerts */}
      {saveError && (
        <div
          role="alert"
          data-testid="auto-review-save-error"
          className="flex items-start gap-2 rounded-lg border border-rose-500/45 bg-rose-500/10 px-3 py-2 text-xs text-rose-700 dark:text-rose-300"
        >
          <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
          <span>{saveError}</span>
        </div>
      )}

      {saveSuccess && (
        <div
          role="status"
          data-testid="auto-review-save-success"
          className="flex items-center gap-2 rounded-lg border border-emerald-500/45 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-700 dark:text-emerald-300"
        >
          <CheckCircle2 className="h-4 w-4 shrink-0" />
          <span>{saveSuccess}</span>
        </div>
      )}

      {/* Row 1: Enable LLM Semantic Review Switch */}
      <div className="flex flex-col gap-3 rounded-lg border border-border bg-card/80 p-3.5 sm:flex-row sm:items-center sm:justify-between">
        <div className="space-y-0.5">
          <div className="text-xs font-semibold text-foreground">
            启用 LLM 语义审查
          </div>
          <p className="text-[11px] text-muted-foreground">
            关闭后智能自动模式仅使用确定性 AST 静态白名单（Layer 1），灰区命令直接进入人工审批。
          </p>
        </div>
        <button
          type="button"
          role="switch"
          aria-checked={draft.enabled}
          onClick={() => {
            setSaveError(null);
            setSaveSuccess(null);
            setDraft((prev) => ({ ...prev, enabled: !prev.enabled }));
          }}
          data-testid="auto-review-enabled-switch"
          className={cn(
            "inline-flex min-h-[44px] min-w-[96px] shrink-0 items-center justify-center gap-2 rounded-lg border px-3 text-xs font-medium transition-colors md:min-h-[34px]",
            draft.enabled
              ? "border-emerald-500/50 bg-emerald-500/15 text-emerald-800 hover:bg-emerald-500/20 dark:text-emerald-300"
              : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
          )}
        >
          <span
            className={cn(
              "h-2 w-2 rounded-full",
              draft.enabled ? "bg-emerald-500" : "bg-muted-foreground/50"
            )}
          />
          <span>{draft.enabled ? "已开启" : "已关闭"}</span>
        </button>
      </div>

      {/* Row 2: Review Model Selector (Follow Session Main Model vs Independent Provider + Model ID) */}
      <div className="space-y-3 rounded-lg border border-border bg-card/80 p-3.5">
        <div className="space-y-1">
          <label
            htmlFor="auto-review-provider-select"
            className="flex items-center gap-1.5 text-xs font-semibold text-foreground"
          >
            <Cpu className="h-3.5 w-3.5 text-indigo-600 dark:text-indigo-400" />
            <span>审查模型选择</span>
          </label>
          <p className="text-[11px] text-muted-foreground">
            默认跟随当前会话主模型（自动关闭思考预算以压低延迟）；如需更低延迟或独立低价模型，可指定已配置的供应商与 Model ID。
          </p>
        </div>

        <select
          id="auto-review-provider-select"
          value={draft.provider_id}
          onChange={(e) => handleSelectProvider(e.target.value)}
          disabled={loadingProviders && providers.length === 0}
          data-testid="auto-review-provider-select"
          className="h-11 w-full rounded-lg border border-input bg-background px-3 text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
        >
          <option value="">跟随当前会话主模型（默认）</option>
          {providers.map((p) => (
            <option key={p.id} value={p.id}>
              {p.name} — {p.model_id} ({p.provider_type})
            </option>
          ))}
          {draft.provider_id.trim() !== "" && !selectedProvider && (
            <option value={draft.provider_id}>
              已配置供应商 ({draft.provider_id})
            </option>
          )}
        </select>

        {!followSessionModel && (
          <div
            data-testid="auto-review-custom-model-panel"
            className="rounded-lg border border-border/80 bg-background/70 p-3"
          >
            <ModelCombobox
              value={draft.model_id}
              onChange={(nextModelId) => {
                setSaveError(null);
                setSaveSuccess(null);
                setFieldErrors((prev) => ({ ...prev, model: undefined }));
                setDraft((prev) => ({ ...prev, model_id: nextModelId }));
              }}
              presetModels={presetModels}
              fetchedModels={fetchedModels}
              source={modelsSource}
              warning={modelsWarning}
              fetchError={modelsFetchError}
              fetching={fetchingModels}
              onFetchModels={() => void handleFetchModelsForProvider()}
              error={fieldErrors.model}
              inputId="auto-review-model-id"
              labelText="独立审查 Model ID（可从列表选择或手动输入）"
              inputTestId="auto-review-model-id-input"
              placeholder="输入或选择审查模型 ID（如 gpt-4o-mini、deepseek-chat、qwen2.5:14b）"
            />
          </div>
        )}
      </div>

      {/* Row 3: Numeric Bounds (Timeout, Min Confidence, Max Concurrency) */}
      <div className="grid grid-cols-1 gap-3 md:grid-cols-3">
        {/* Timeout Sec: 3..30 */}
        <div className="space-y-2 rounded-lg border border-border bg-card/80 p-3.5">
          <div className="flex items-center justify-between gap-2">
            <label
              htmlFor="auto-review-timeout"
              className="text-xs font-semibold text-foreground"
            >
              单次审查超时（秒）
            </label>
            <span className="font-mono text-[11px] text-muted-foreground">
              {AUTO_REVIEW_BOUNDS.timeoutSec.min}～
              {AUTO_REVIEW_BOUNDS.timeoutSec.max}s
            </span>
          </div>
          <div className="flex items-center gap-2.5">
            <input
              type="range"
              min={AUTO_REVIEW_BOUNDS.timeoutSec.min}
              max={AUTO_REVIEW_BOUNDS.timeoutSec.max}
              step={1}
              value={
                Number.isFinite(timeoutNumeric)
                  ? Math.min(
                      AUTO_REVIEW_BOUNDS.timeoutSec.max,
                      Math.max(AUTO_REVIEW_BOUNDS.timeoutSec.min, timeoutNumeric)
                    )
                  : AUTO_REVIEW_BOUNDS.timeoutSec.default
              }
              onChange={(e) => {
                setSaveError(null);
                setSaveSuccess(null);
                setFieldErrors((prev) => ({ ...prev, timeout_sec: undefined }));
                setDraft((prev) => ({
                  ...prev,
                  timeout_sec: Number(e.target.value),
                }));
              }}
              aria-label="单次审查超时滑块"
              className="flex-1 accent-indigo-600"
            />
            <input
              id="auto-review-timeout"
              type="number"
              min={AUTO_REVIEW_BOUNDS.timeoutSec.min}
              max={AUTO_REVIEW_BOUNDS.timeoutSec.max}
              step={1}
              value={draft.timeout_sec}
              onChange={(e) => {
                setSaveError(null);
                setSaveSuccess(null);
                setFieldErrors((prev) => ({ ...prev, timeout_sec: undefined }));
                setDraft((prev) => ({ ...prev, timeout_sec: e.target.value }));
              }}
              data-testid="auto-review-timeout-input"
              className={cn(
                "h-11 w-20 rounded-lg border bg-background px-2.5 text-right font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
                fieldErrors.timeout_sec ? "border-rose-500" : "border-input"
              )}
            />
          </div>
          {fieldErrors.timeout_sec && (
            <p className="text-[11px] text-rose-600 dark:text-rose-400">
              {fieldErrors.timeout_sec}
            </p>
          )}
        </div>

        {/* Min Confidence: 0.70..0.99 */}
        <div className="space-y-2 rounded-lg border border-border bg-card/80 p-3.5">
          <div className="flex items-center justify-between gap-2">
            <label
              htmlFor="auto-review-confidence"
              className="text-xs font-semibold text-foreground"
            >
              放行最低置信度
            </label>
            <span className="font-mono text-[11px] text-muted-foreground">
              {AUTO_REVIEW_BOUNDS.minConfidence.min.toFixed(2)}～
              {AUTO_REVIEW_BOUNDS.minConfidence.max.toFixed(2)}
            </span>
          </div>
          <div className="flex items-center gap-2.5">
            <input
              type="range"
              min={AUTO_REVIEW_BOUNDS.minConfidence.min}
              max={AUTO_REVIEW_BOUNDS.minConfidence.max}
              step={AUTO_REVIEW_BOUNDS.minConfidence.step}
              value={
                Number.isFinite(confidenceNumeric)
                  ? Math.min(
                      AUTO_REVIEW_BOUNDS.minConfidence.max,
                      Math.max(
                        AUTO_REVIEW_BOUNDS.minConfidence.min,
                        confidenceNumeric
                      )
                    )
                  : AUTO_REVIEW_BOUNDS.minConfidence.default
              }
              onChange={(e) => {
                setSaveError(null);
                setSaveSuccess(null);
                setFieldErrors((prev) => ({
                  ...prev,
                  min_confidence: undefined,
                }));
                setDraft((prev) => ({
                  ...prev,
                  min_confidence: Number(e.target.value),
                }));
              }}
              aria-label="放行最低置信度滑块"
              className="flex-1 accent-indigo-600"
            />
            <input
              id="auto-review-confidence"
              type="number"
              min={AUTO_REVIEW_BOUNDS.minConfidence.min}
              max={AUTO_REVIEW_BOUNDS.minConfidence.max}
              step={AUTO_REVIEW_BOUNDS.minConfidence.step}
              value={draft.min_confidence}
              onChange={(e) => {
                setSaveError(null);
                setSaveSuccess(null);
                setFieldErrors((prev) => ({
                  ...prev,
                  min_confidence: undefined,
                }));
                setDraft((prev) => ({
                  ...prev,
                  min_confidence: e.target.value,
                }));
              }}
              data-testid="auto-review-confidence-input"
              className={cn(
                "h-11 w-20 rounded-lg border bg-background px-2.5 text-right font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
                fieldErrors.min_confidence ? "border-rose-500" : "border-input"
              )}
            />
          </div>
          {fieldErrors.min_confidence && (
            <p className="text-[11px] text-rose-600 dark:text-rose-400">
              {fieldErrors.min_confidence}
            </p>
          )}
        </div>

        {/* Max Concurrency: 1..5 */}
        <div className="space-y-2 rounded-lg border border-border bg-card/80 p-3.5">
          <div className="flex items-center justify-between gap-2">
            <label
              htmlFor="auto-review-concurrency"
              className="text-xs font-semibold text-foreground"
            >
              单会话最大并发审查数
            </label>
            <span className="font-mono text-[11px] text-muted-foreground">
              {AUTO_REVIEW_BOUNDS.maxConcurrency.min}～
              {AUTO_REVIEW_BOUNDS.maxConcurrency.max}
            </span>
          </div>
          <input
            id="auto-review-concurrency"
            type="number"
            min={AUTO_REVIEW_BOUNDS.maxConcurrency.min}
            max={AUTO_REVIEW_BOUNDS.maxConcurrency.max}
            step={1}
            value={draft.max_concurrency}
            onChange={(e) => {
              setSaveError(null);
              setSaveSuccess(null);
              setFieldErrors((prev) => ({
                ...prev,
                max_concurrency: undefined,
              }));
              setDraft((prev) => ({
                ...prev,
                max_concurrency: e.target.value,
              }));
            }}
            data-testid="auto-review-concurrency-input"
            className={cn(
              "h-11 w-full rounded-lg border bg-background px-3 text-right font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
              fieldErrors.max_concurrency ? "border-rose-500" : "border-input"
            )}
          />
          {fieldErrors.max_concurrency && (
            <p className="text-[11px] text-rose-600 dark:text-rose-400">
              {fieldErrors.max_concurrency}
            </p>
          )}
        </div>
      </div>
    </section>
  );
}
