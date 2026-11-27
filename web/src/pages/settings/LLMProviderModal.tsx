import { useEffect, useState } from "react";
import {
  AlertTriangle,
  CheckCircle2,
  Eye,
  EyeOff,
  Loader2,
  PlugZap,
  ShieldCheck,
  X,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  type LLMConnectionTestResult,
  type LLMProviderDTO,
  type UpsertLLMProviderRequest,
} from "@/lib/api";
import { cn } from "@/lib/utils";
import { isValidHttpUrl, testLLMProviderConfig } from "./settingsApi";

interface LLMProviderModalProps {
  open: boolean;
  editingProvider: LLMProviderDTO | null;
  onClose: () => void;
  onSaved: (saved: LLMProviderDTO) => void;
}

interface FormErrors {
  name?: string;
  base_url?: string;
  model_id?: string;
  temperature?: string;
  max_tool_steps?: string;
}

export function LLMProviderModal({
  open,
  editingProvider,
  onClose,
  onSaved,
}: LLMProviderModalProps) {
  const isEditing = Boolean(editingProvider);

  const [name, setName] = useState("");
  const [baseUrl, setBaseUrl] = useState("");
  const [apiKey, setApiKey] = useState("");
  const [showApiKey, setShowApiKey] = useState(false);
  const [modelId, setModelId] = useState("");
  const [temperature, setTemperature] = useState(0.1);
  const [maxToolSteps, setMaxToolSteps] = useState("15");
  const [isDefault, setIsDefault] = useState(false);

  const [errors, setErrors] = useState<FormErrors>({});
  const [submitError, setSubmitError] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  const [testing, setTesting] = useState(false);
  const [testResult, setTestResult] = useState<LLMConnectionTestResult | null>(
    null
  );
  const [testError, setTestError] = useState<string | null>(null);

  useEffect(() => {
    if (!open) return;
    if (editingProvider) {
      setName(editingProvider.name);
      setBaseUrl(editingProvider.base_url);
      // NEVER prefill existing API key; start blank to keep encrypted key untouched unless replaced.
      setApiKey("");
      setShowApiKey(false);
      setModelId(editingProvider.model_id);
      setTemperature(
        typeof editingProvider.temperature === "number"
          ? editingProvider.temperature
          : 0.1
      );
      setMaxToolSteps(String(editingProvider.max_tool_steps || 15));
      setIsDefault(Boolean(editingProvider.is_default));
    } else {
      setName("");
      setBaseUrl("");
      setApiKey("");
      setShowApiKey(false);
      setModelId("");
      setTemperature(0.1);
      setMaxToolSteps("15");
      setIsDefault(false);
    }
    setErrors({});
    setSubmitError(null);
    setTestResult(null);
    setTestError(null);
  }, [open, editingProvider]);

  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !saving) {
        onClose();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      document.body.style.overflow = prevOverflow;
    };
  }, [open, saving, onClose]);

  if (!open) return null;

  const validateForSave = (): { ok: boolean; parsedSteps: number } => {
    const nextErrors: FormErrors = {};
    if (!name.trim()) {
      nextErrors.name = "请输入模型配置名称";
    }
    if (!baseUrl.trim()) {
      nextErrors.base_url = "请输入 OpenAI 兼容 API Base URL";
    } else if (!isValidHttpUrl(baseUrl)) {
      nextErrors.base_url = "Base URL 必须是有效的 http:// 或 https:// 地址";
    }
    if (!modelId.trim()) {
      nextErrors.model_id = "请输入 Model ID（如 gpt-4o、deepseek-chat）";
    }
    if (!Number.isFinite(temperature) || temperature < 0 || temperature > 2) {
      nextErrors.temperature = "Temperature 必须在 0.0 到 2.0 之间";
    }
    const parsedSteps = Number(maxToolSteps);
    if (
      !Number.isInteger(parsedSteps) ||
      parsedSteps < 1 ||
      parsedSteps > 100
    ) {
      nextErrors.max_tool_steps = "单轮最大工具调用步数必须为 1–100 的整数";
    }

    setErrors(nextErrors);
    return {
      ok: Object.keys(nextErrors).length === 0,
      parsedSteps,
    };
  };

  const handleTestConnection = async () => {
    const nextErrors: FormErrors = {};
    if (!baseUrl.trim()) {
      nextErrors.base_url = "请先填写 Base URL 再测试连通性";
    } else if (!isValidHttpUrl(baseUrl)) {
      nextErrors.base_url = "Base URL 必须是有效的 http:// 或 https:// 地址";
    }
    if (!modelId.trim()) {
      nextErrors.model_id = "请先填写 Model ID 再测试连通性";
    }
    if (Object.keys(nextErrors).length > 0) {
      setErrors((prev) => ({ ...prev, ...nextErrors }));
      return;
    }

    setTesting(true);
    setTestResult(null);
    setTestError(null);
    try {
      const res = await testLLMProviderConfig({
        provider_id: editingProvider?.id,
        base_url: baseUrl.trim(),
        api_key: apiKey.trim() || undefined,
        model_id: modelId.trim(),
        temperature,
      });
      setTestResult(res);
    } catch (err) {
      setTestError(
        err instanceof APIError ? err.message : "连通性测试请求失败"
      );
    } finally {
      setTesting(false);
    }
  };

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setSubmitError(null);
    const { ok, parsedSteps } = validateForSave();
    if (!ok) return;

    const payload: UpsertLLMProviderRequest = {
      name: name.trim(),
      base_url: baseUrl.trim(),
      model_id: modelId.trim(),
      temperature: Number(temperature.toFixed(1)),
      max_tool_steps: parsedSteps,
      is_default: isDefault,
    };

    if (apiKey.trim()) {
      payload.api_key = apiKey.trim();
    }

    setSaving(true);
    try {
      const saved = editingProvider
        ? await api.settings.updateLLMProvider(editingProvider.id, payload)
        : await api.settings.createLLMProvider(payload);
      onSaved(saved);
    } catch (err) {
      setSubmitError(
        err instanceof APIError ? err.message : "保存模型配置失败，请重试"
      );
    } finally {
      setSaving(false);
    }
  };

  const existingKeyDisplay = editingProvider
    ? editingProvider.api_key_masked
      ? editingProvider.api_key_masked
      : editingProvider.api_key_set
        ? "已加密存储 (********)"
        : "未设置"
    : null;

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-4"
      role="dialog"
      aria-modal="true"
      aria-label={isEditing ? "编辑 LLM 模型配置" : "新增 LLM 模型配置"}
      data-testid="llm-provider-modal"
    >
      <div
        onClick={() => {
          if (!saving) onClose();
        }}
        className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
      />

      <div className="relative z-10 flex max-h-[92vh] w-full max-w-xl flex-col overflow-hidden rounded-xl border border-border bg-card shadow-2xl">
        {/* Header */}
        <div className="flex items-center justify-between border-b border-border px-4 py-3.5 sm:px-5">
          <div>
            <h2 className="text-base font-semibold text-foreground">
              {isEditing ? "编辑 LLM 模型配置" : "新增 LLM 模型配置"}
            </h2>
            <p className="mt-0.5 text-xs text-muted-foreground">
              支持所有 OpenAI Chat Completions &amp; Tool Calling 兼容接口
            </p>
          </div>
          <button
            type="button"
            onClick={onClose}
            disabled={saving}
            aria-label="关闭弹窗"
            className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground md:min-h-[36px] md:min-w-[36px]"
          >
            <X className="h-5 w-5" />
          </button>
        </div>

        {/* Form Body */}
        <form
          onSubmit={(e) => void handleSubmit(e)}
          className="flex flex-1 flex-col overflow-hidden"
          noValidate
        >
          <div className="flex-1 space-y-4 overflow-y-auto px-4 py-4 sm:px-5">
            {submitError && (
              <div
                role="alert"
                className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-300"
              >
                <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
                <span>{submitError}</span>
              </div>
            )}

            {/* Name */}
            <div className="space-y-1.5">
              <label
                htmlFor="llm-name"
                className="block text-xs font-medium text-foreground"
              >
                配置名称 <span className="text-rose-400">*</span>
              </label>
              <input
                id="llm-name"
                type="text"
                value={name}
                onChange={(e) => {
                  setName(e.target.value);
                  if (errors.name) setErrors((p) => ({ ...p, name: undefined }));
                }}
                placeholder="例如：DeepSeek 生产排障 / OpenAI GPT-4o"
                data-testid="llm-input-name"
                className={cn(
                  "h-11 w-full rounded-lg border bg-background px-3 text-sm text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9 md:text-xs",
                  errors.name ? "border-rose-500" : "border-input"
                )}
              />
              {errors.name && (
                <p className="text-xs text-rose-400">{errors.name}</p>
              )}
            </div>

            {/* Base URL */}
            <div className="space-y-1.5">
              <label
                htmlFor="llm-base-url"
                className="block text-xs font-medium text-foreground"
              >
                Base URL <span className="text-rose-400">*</span>
              </label>
              <input
                id="llm-base-url"
                type="url"
                value={baseUrl}
                onChange={(e) => {
                  setBaseUrl(e.target.value);
                  if (errors.base_url)
                    setErrors((p) => ({ ...p, base_url: undefined }));
                }}
                placeholder="https://api.openai.com/v1"
                data-testid="llm-input-base-url"
                className={cn(
                  "h-11 w-full rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
                  errors.base_url ? "border-rose-500" : "border-input"
                )}
              />
              {errors.base_url && (
                <p className="text-xs text-rose-400">{errors.base_url}</p>
              )}
            </div>

            {/* Model ID */}
            <div className="space-y-1.5">
              <label
                htmlFor="llm-model-id"
                className="block text-xs font-medium text-foreground"
              >
                Model ID <span className="text-rose-400">*</span>
              </label>
              <input
                id="llm-model-id"
                type="text"
                value={modelId}
                onChange={(e) => {
                  setModelId(e.target.value);
                  if (errors.model_id)
                    setErrors((p) => ({ ...p, model_id: undefined }));
                }}
                placeholder="例如：gpt-4o / deepseek-chat / claude-sonnet-4-5"
                data-testid="llm-input-model-id"
                className={cn(
                  "h-11 w-full rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
                  errors.model_id ? "border-rose-500" : "border-input"
                )}
              />
              {errors.model_id && (
                <p className="text-xs text-rose-400">{errors.model_id}</p>
              )}
            </div>

            {/* API Key */}
            <div className="space-y-1.5">
              <div className="flex items-center justify-between gap-2">
                <label
                  htmlFor="llm-api-key"
                  className="block text-xs font-medium text-foreground"
                >
                  API Key（AES-GCM 加密存储）
                </label>
                {isEditing && existingKeyDisplay && (
                  <span className="font-mono text-[11px] text-muted-foreground">
                    当前：{existingKeyDisplay}
                  </span>
                )}
              </div>
              <div className="relative">
                <input
                  id="llm-api-key"
                  type={showApiKey ? "text" : "password"}
                  value={apiKey}
                  onChange={(e) => setApiKey(e.target.value)}
                  autoComplete="new-password"
                  placeholder={
                    isEditing
                      ? "留空则保持当前已加密存储的 API Key 不变"
                      : "输入 API Key（本地 Ollama 等无需密钥可留空）"
                  }
                  data-testid="llm-input-api-key"
                  className="h-11 w-full rounded-lg border border-input bg-background pl-3 pr-11 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                />
                <button
                  type="button"
                  onClick={() => setShowApiKey((v) => !v)}
                  aria-label={showApiKey ? "隐藏当前输入密钥" : "显示当前输入密钥"}
                  className="absolute right-0 top-1/2 inline-flex h-11 w-11 -translate-y-1/2 items-center justify-center rounded-md text-muted-foreground hover:bg-accent hover:text-foreground md:right-1 md:h-7 md:w-7"
                >
                  {showApiKey ? (
                    <EyeOff className="h-4 w-4" />
                  ) : (
                    <Eye className="h-4 w-4" />
                  )}
                </button>
              </div>
              {isEditing && (
                <p className="flex items-center gap-1.5 text-[11px] text-muted-foreground">
                  <ShieldCheck className="h-3.5 w-3.5 shrink-0 text-emerald-400" />
                  <span>
                    已保存密钥（
                    <code className="font-mono text-foreground">
                      {existingKeyDisplay}
                    </code>
                    ）不会明文回显；留空则保持当前已加密存储的 API Key 不变。
                  </span>
                </p>
              )}
            </div>

            {/* Temperature & Max Tool Steps */}
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
              <div className="space-y-2">
                <div className="flex items-center justify-between">
                  <label
                    htmlFor="llm-temperature"
                    className="text-xs font-medium text-foreground"
                  >
                    Temperature
                  </label>
                  <span className="rounded bg-muted px-2 py-0.5 font-mono text-xs font-semibold text-foreground">
                    {temperature.toFixed(1)}
                  </span>
                </div>
                <input
                  id="llm-temperature"
                  type="range"
                  min={0}
                  max={2}
                  step={0.1}
                  value={temperature}
                  onChange={(e) => setTemperature(Number(e.target.value))}
                  data-testid="llm-input-temperature"
                  className="h-2 w-full cursor-pointer accent-primary"
                />
                <div className="flex justify-between font-mono text-[10px] text-muted-foreground">
                  <span>0.0 确定性</span>
                  <span>0.1 推荐</span>
                  <span>2.0 发散</span>
                </div>
                {errors.temperature && (
                  <p className="text-xs text-rose-400">{errors.temperature}</p>
                )}
              </div>

              <div className="space-y-1.5">
                <label
                  htmlFor="llm-max-steps"
                  className="block text-xs font-medium text-foreground"
                >
                  单轮最大工具调用步数（1–100）
                </label>
                <input
                  id="llm-max-steps"
                  type="number"
                  min={1}
                  max={100}
                  step={1}
                  value={maxToolSteps}
                  onChange={(e) => {
                    setMaxToolSteps(e.target.value);
                    if (errors.max_tool_steps)
                      setErrors((p) => ({ ...p, max_tool_steps: undefined }));
                  }}
                  data-testid="llm-input-max-steps"
                  className={cn(
                    "h-11 w-full rounded-lg border bg-background px-3 font-mono text-xs text-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
                    errors.max_tool_steps ? "border-rose-500" : "border-input"
                  )}
                />
                {errors.max_tool_steps && (
                  <p className="text-xs text-rose-400">
                    {errors.max_tool_steps}
                  </p>
                )}
              </div>
            </div>

            {/* Default Toggle */}
            <label className="flex min-h-[44px] cursor-pointer items-center justify-between rounded-lg border border-border bg-background/60 px-3.5 py-2.5">
              <div>
                <div className="text-xs font-medium text-foreground">
                  设为默认模型
                </div>
                <div className="text-[11px] text-muted-foreground">
                  新建排障会话时默认使用此 LLM 配置
                </div>
              </div>
              <input
                type="checkbox"
                checked={isDefault}
                onChange={(e) => setIsDefault(e.target.checked)}
                data-testid="llm-input-default"
                className="h-4 w-4 rounded border-input accent-primary"
              />
            </label>

            {/* Test Result Feedback Banner */}
            {testResult && (
              <div
                data-testid="llm-test-feedback"
                className={cn(
                  "flex items-start gap-2.5 rounded-lg border px-3.5 py-2.5 text-xs",
                  testResult.ok
                    ? testResult.tool_calling_supported
                      ? "border-emerald-500/40 bg-emerald-500/10 text-emerald-300"
                      : "border-amber-500/40 bg-amber-500/10 text-amber-300"
                    : "border-rose-500/40 bg-rose-500/10 text-rose-300"
                )}
              >
                {testResult.ok ? (
                  testResult.tool_calling_supported ? (
                    <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0 text-emerald-400" />
                  ) : (
                    <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-400" />
                  )
                ) : (
                  <XCircle className="mt-0.5 h-4 w-4 shrink-0 text-rose-400" />
                )}
                <div className="min-w-0 space-y-0.5">
                  <div className="font-medium">
                    {testResult.ok
                      ? `连通成功 · 延迟 ${testResult.latency_ms} ms · ${
                          testResult.tool_calling_supported
                            ? "支持 Tool Calling"
                            : "不支持 Tool Calling"
                        }`
                      : `连通失败 · 延迟 ${testResult.latency_ms} ms`}
                  </div>
                  {testResult.message && (
                    <div className="break-words opacity-90">
                      {testResult.message}
                    </div>
                  )}
                </div>
              </div>
            )}

            {testError && (
              <div
                data-testid="llm-test-feedback"
                className="flex items-start gap-2.5 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-300"
              >
                <XCircle className="mt-0.5 h-4 w-4 shrink-0 text-rose-400" />
                <span>{testError}</span>
              </div>
            )}
          </div>

          {/* Footer Actions */}
          <div className="flex flex-col gap-2 border-t border-border bg-card/95 px-4 py-3 sm:flex-row sm:items-center sm:justify-between sm:px-5">
            <Button
              type="button"
              variant="outline"
              onClick={() => void handleTestConnection()}
              disabled={testing || saving}
              data-testid="llm-modal-test-btn"
              className="min-h-[44px] w-full gap-1.5 sm:w-auto md:min-h-[36px]"
            >
              {testing ? (
                <Loader2 className="h-4 w-4 animate-spin" />
              ) : (
                <PlugZap className="h-4 w-4" />
              )}
              <span>测试连通性与 Tool Calling</span>
            </Button>

            <div className="flex items-center gap-2">
              <Button
                type="button"
                variant="outline"
                onClick={onClose}
                disabled={saving}
                className="min-h-[44px] flex-1 sm:flex-initial md:min-h-[36px]"
              >
                取消
              </Button>
              <Button
                type="submit"
                disabled={saving}
                data-testid="llm-modal-save-btn"
                className="min-h-[44px] flex-1 gap-1.5 sm:flex-initial md:min-h-[36px]"
              >
                {saving && <Loader2 className="h-4 w-4 animate-spin" />}
                <span>{isEditing ? "保存更改" : "创建配置"}</span>
              </Button>
            </div>
          </div>
        </form>
      </div>
    </div>
  );
}
