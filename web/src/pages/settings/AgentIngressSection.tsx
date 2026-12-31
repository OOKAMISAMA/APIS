import { useEffect, useMemo, useState } from "react";
import {
  AlertCircle,
  CheckCircle2,
  ExternalLink,
  Globe,
  Loader2,
  RotateCcw,
  Save,
  Server,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { APIError } from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import {
  deriveEndpointsFromAgentOrigin,
  resolveDefaultAgentServerUrl,
  validateAgentServerUrl,
} from "@/pages/nodes/installCommand";
import {
  updateConsoleUrl,
  updateDefaultAgentServerUrl,
  validateConsoleUrl,
} from "./settingsApi";

interface AgentIngressSectionProps {
  initialAgentServerUrl: string;
  envDefaultAgentServerUrl: string;
  initialConsoleUrl?: string;
  onSaved: (nextUrl: string) => void;
  onConsoleUrlSaved?: (nextUrl: string) => void;
}

const SOURCE_LABELS = {
  saved: {
    label: "系统已保存默认",
    badge: SEMANTIC_STYLES.emerald.badge,
  },
  env: {
    label: "服务端环境变量默认",
    badge: SEMANTIC_STYLES.blue.badge,
  },
  browser: {
    label: "当前浏览器访问地址",
    badge: SEMANTIC_STYLES.slate.badge,
  },
} as const;

export function AgentIngressSection({
  initialAgentServerUrl,
  envDefaultAgentServerUrl,
  initialConsoleUrl = "",
  onSaved,
  onConsoleUrlSaved,
}: AgentIngressSectionProps) {
  const [inputValue, setInputValue] = useState(initialAgentServerUrl);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [savedNotice, setSavedNotice] = useState<string | null>(null);

  const [consoleInputValue, setConsoleInputValue] = useState(initialConsoleUrl);
  const [consoleSaving, setConsoleSaving] = useState(false);
  const [consoleError, setConsoleError] = useState<string | null>(null);
  const [consoleSavedNotice, setConsoleSavedNotice] = useState<string | null>(
    null
  );

  useEffect(() => {
    setInputValue(initialAgentServerUrl);
  }, [initialAgentServerUrl]);

  useEffect(() => {
    setConsoleInputValue(initialConsoleUrl);
  }, [initialConsoleUrl]);

  const browserOrigin =
    typeof window !== "undefined" ? window.location.origin : "";

  const effectiveDefault = useMemo(
    () =>
      resolveDefaultAgentServerUrl({
        savedDefault: initialAgentServerUrl,
        envDefault: envDefaultAgentServerUrl,
        browserOrigin,
      }),
    [initialAgentServerUrl, envDefaultAgentServerUrl, browserOrigin]
  );

  const validation = useMemo(
    () => validateAgentServerUrl(inputValue, { allowEmpty: true }),
    [inputValue]
  );

  const previewEndpoints = useMemo(() => {
    if (validation.ok && validation.value) {
      return deriveEndpointsFromAgentOrigin(validation.value.normalized);
    }
    return deriveEndpointsFromAgentOrigin(effectiveDefault.url);
  }, [validation, effectiveDefault.url]);

  const normalizedInput =
    validation.ok && validation.value ? validation.value.normalized : "";
  const isDirty = normalizedInput !== initialAgentServerUrl;
  const isHttpScheme =
    validation.ok && validation.value?.scheme === "http";

  const consoleValidation = useMemo(
    () => validateConsoleUrl(consoleInputValue),
    [consoleInputValue]
  );
  const normalizedConsoleInput = consoleValidation.ok
    ? consoleValidation.normalized
    : "";
  const isConsoleDirty =
    consoleValidation.ok && normalizedConsoleInput !== initialConsoleUrl;

  const handleSaveConsoleUrl = async () => {
    setConsoleError(null);
    setConsoleSavedNotice(null);
    if (!consoleValidation.ok) {
      setConsoleError(consoleValidation.error);
      return;
    }

    setConsoleSaving(true);
    try {
      const res = await updateConsoleUrl(normalizedConsoleInput);
      const persisted = res.console_url ?? normalizedConsoleInput;
      setConsoleInputValue(persisted);
      onConsoleUrlSaved?.(persisted);
      setConsoleSavedNotice(
        persisted
          ? `管理后台访问地址已更新为 ${persisted}，后续通知深链接将统一使用该地址。`
          : "已清空管理后台访问地址，通知消息将省略跳转链接。"
      );
    } catch (err) {
      setConsoleError(
        err instanceof APIError ? err.message : "保存管理后台访问地址失败"
      );
    } finally {
      setConsoleSaving(false);
    }
  };

  const handleClearConsoleUrl = async () => {
    setConsoleError(null);
    setConsoleSavedNotice(null);
    setConsoleSaving(true);
    try {
      const res = await updateConsoleUrl("");
      const persisted = res.console_url ?? "";
      setConsoleInputValue(persisted);
      onConsoleUrlSaved?.(persisted);
      setConsoleSavedNotice("已清空管理后台访问地址，通知消息将省略跳转链接。");
    } catch (err) {
      setConsoleError(
        err instanceof APIError ? err.message : "清空管理后台访问地址失败"
      );
    } finally {
      setConsoleSaving(false);
    }
  };

  const handleSave = async () => {
    setError(null);
    setSavedNotice(null);
    if (!validation.ok) {
      setError(validation.error);
      return;
    }

    setSaving(true);
    try {
      const res = await updateDefaultAgentServerUrl(normalizedInput);
      const persisted = res.agent_server_url ?? normalizedInput;
      setInputValue(persisted);
      onSaved(persisted);
      setSavedNotice(
        persisted
          ? `默认 Agent 接入地址已更新为 ${persisted}，添加节点时将自动填充。`
          : "已清除自定义默认 Agent 接入地址，将按优先级自动回退。"
      );
    } catch (err) {
      setError(
        err instanceof APIError ? err.message : "保存默认 Agent 接入地址失败"
      );
    } finally {
      setSaving(false);
    }
  };

  const handleClear = async () => {
    setError(null);
    setSavedNotice(null);
    setSaving(true);
    try {
      const res = await updateDefaultAgentServerUrl("");
      const persisted = res.agent_server_url ?? "";
      setInputValue(persisted);
      onSaved(persisted);
      setSavedNotice("已清除自定义默认 Agent 接入地址，恢复自动回退。");
    } catch (err) {
      setError(
        err instanceof APIError ? err.message : "清除默认 Agent 接入地址失败"
      );
    } finally {
      setSaving(false);
    }
  };

  const sourceMeta = SOURCE_LABELS[effectiveDefault.source];

  return (
    <div data-testid="settings-section-agent" className="space-y-6">
      {/* Header */}
      <div className="flex flex-col gap-3 border-b border-border pb-4 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h2 className="text-lg font-semibold text-foreground">
            节点接入配置（Agent Ingress）
          </h2>
          <p className="mt-1 text-xs text-muted-foreground">
            当 Web 管理面板域名（如前置 Cloudflare Zero Trust 或独立反代）与被管节点 Agent
            下载脚本及回连域名不一致时，可在此配置默认 Agent 接入地址。
          </p>
        </div>

        <Button
          type="button"
          size="sm"
          onClick={() => void handleSave()}
          disabled={saving || !validation.ok || !isDirty}
          data-testid="agent-server-url-save-btn"
          className="min-h-[44px] w-full gap-1.5 sm:w-auto md:min-h-[36px]"
        >
          {saving ? (
            <Loader2 className="h-3.5 w-3.5 animate-spin" />
          ) : (
            <Save className="h-3.5 w-3.5" />
          )}
          <span>保存配置</span>
        </Button>
      </div>

      {error && (
        <div
          role="alert"
          data-testid="agent-server-url-error"
          className="flex items-start gap-2.5 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
        >
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
          <span>{error}</span>
        </div>
      )}

      {savedNotice && (
        <div
          role="status"
          data-testid="agent-server-url-success"
          className="flex items-start gap-2.5 rounded-lg border border-emerald-500/40 bg-emerald-500/10 px-3.5 py-2.5 text-xs text-emerald-700 dark:text-emerald-300"
        >
          <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0" />
          <span>{savedNotice}</span>
        </div>
      )}

      {/* Effective Default Summary Card */}
      <section className="rounded-xl border border-border bg-background/60 p-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2 text-xs font-semibold text-foreground">
            <Globe className="h-4 w-4 text-primary" />
            <span>当前生效的默认 Agent 接入地址</span>
          </div>
          <span
            className={cn(
              "inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium",
              sourceMeta.badge
            )}
          >
            来源：{sourceMeta.label}
          </span>
        </div>
        <div className="mt-2 font-mono text-sm font-semibold text-foreground break-all">
          {effectiveDefault.url}
        </div>
        <p className="mt-1.5 text-[11px] text-muted-foreground">
          回退优先级：已保存默认地址 &gt; 环境变量{" "}
          <code className="rounded bg-muted px-1 py-0.5 font-mono">
            APIS_DEFAULT_SERVER_URL
          </code>
          （{envDefaultAgentServerUrl || "未设置"}）&gt; 当前浏览器地址（
          {browserOrigin || "--"}）。
        </p>
      </section>

      {/* Configuration Form */}
      <section className="space-y-4 rounded-xl border border-border bg-background/60 p-4 sm:p-5">
        <div className="space-y-1.5">
          <label
            htmlFor="settings-agent-server-url"
            className="block text-xs font-medium text-foreground"
          >
            默认 Agent 接入地址（Server URL / 域名）
          </label>
          <input
            id="settings-agent-server-url"
            type="text"
            value={inputValue}
            onChange={(e) => {
              setInputValue(e.target.value);
              setError(null);
              setSavedNotice(null);
            }}
            placeholder="例如：https://agent.example.com 或 http://10.0.0.2:8080（留空则自动回退）"
            data-testid="settings-agent-server-url-input"
            className={cn(
              "h-11 w-full rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
              !validation.ok ? "border-rose-500" : "border-input"
            )}
          />
          {!validation.ok ? (
            <p className="text-xs text-rose-600 dark:text-rose-400">
              {validation.error}
            </p>
          ) : (
            <p className="text-[11px] text-muted-foreground">
              仅支持 <code className="font-mono">https://</code> 或{" "}
              <code className="font-mono">http://</code> 协议与可选端口，将自动清理首尾空格及末尾{" "}
              <code className="font-mono">/</code>。
            </p>
          )}
        </div>

        {isHttpScheme && (
          <div className="flex items-start gap-2 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs text-amber-700 dark:text-amber-300">
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
            <span>
              明文 <code className="font-mono">http://</code> 仅建议用于隔离内网或开发环境；添加节点时安装脚本需显式勾选{" "}
              <code className="font-mono">--allow-http</code>。
            </span>
          </div>
        )}

        {previewEndpoints && (
          <div className="rounded-lg border border-border/80 bg-muted/30 p-3 text-[11px]">
            <div className="mb-1.5 flex items-center gap-1.5 font-medium text-foreground">
              <Server className="h-3.5 w-3.5 text-muted-foreground" />
              <span>联动推导预览</span>
            </div>
            <dl className="grid grid-cols-1 gap-1.5 font-mono text-muted-foreground sm:grid-cols-2">
              <div className="truncate">
                <dt className="inline text-foreground/80">脚本 URL：</dt>
                <dd className="inline">{previewEndpoints.httpOrigin}/install.sh</dd>
              </div>
              <div className="truncate">
                <dt className="inline text-foreground/80">server.addr：</dt>
                <dd className="inline">{previewEndpoints.serverAddr}</dd>
              </div>
              <div className="truncate sm:col-span-2">
                <dt className="inline text-foreground/80">server.url：</dt>
                <dd className="inline">{previewEndpoints.serverUrl}</dd>
              </div>
            </dl>
          </div>
        )}

        <div className="flex flex-wrap items-center gap-2 pt-1">
          <Button
            type="button"
            size="sm"
            onClick={() => void handleSave()}
            disabled={saving || !validation.ok || !isDirty}
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            {saving ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <Save className="h-3.5 w-3.5" />
            )}
            <span>保存默认地址</span>
          </Button>
          {initialAgentServerUrl && (
            <Button
              type="button"
              size="sm"
              variant="outline"
              disabled={saving}
              onClick={() => void handleClear()}
              data-testid="agent-server-url-clear-btn"
              className="min-h-[44px] gap-1.5 md:min-h-[36px]"
            >
              <RotateCcw className="h-3.5 w-3.5" />
              <span>清除并恢复自动回退</span>
            </Button>
          )}
        </div>
      </section>

      {/* Console URL Configuration Form (#22-B) */}
      <section
        data-testid="settings-console-url-section"
        className="space-y-4 rounded-xl border border-border bg-background/60 p-4 sm:p-5"
      >
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2 text-sm font-semibold text-foreground">
            <ExternalLink className="h-4 w-4 text-primary" />
            <span>管理后台访问地址（Console URL）</span>
          </div>
          <span
            className={cn(
              "inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium",
              initialConsoleUrl
                ? SEMANTIC_STYLES.emerald.badge
                : SEMANTIC_STYLES.slate.badge
            )}
          >
            {initialConsoleUrl ? "已配置通知跳转域名" : "未配置（通知省略链接）"}
          </span>
        </div>

        <p className="text-xs leading-relaxed text-muted-foreground">
          专用于生成消息通知（节点离线/恢复、外部待审批、定时巡检告警）中的 Web
          控制台深链接，与上方 Agent 接入地址（
          <code className="font-mono">agent_server_url</code>
          ）彻底解耦。留空时通知内容将降级为纯文本并省略跳转链接，绝不会自动回退到
          Agent 接入地址。
        </p>

        {consoleError && (
          <div
            role="alert"
            data-testid="console-url-error"
            className="flex items-start gap-2.5 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
          >
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
            <span>{consoleError}</span>
          </div>
        )}

        {consoleSavedNotice && (
          <div
            role="status"
            data-testid="console-url-success"
            className="flex items-start gap-2.5 rounded-lg border border-emerald-500/40 bg-emerald-500/10 px-3.5 py-2.5 text-xs text-emerald-700 dark:text-emerald-300"
          >
            <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0" />
            <span>{consoleSavedNotice}</span>
          </div>
        )}

        <div className="space-y-1.5">
          <label
            htmlFor="settings-console-url"
            className="block text-xs font-medium text-foreground"
          >
            管理后台访问地址（<code className="font-mono">console_url</code>）
          </label>
          <input
            id="settings-console-url"
            type="text"
            value={consoleInputValue}
            onChange={(e) => {
              setConsoleInputValue(e.target.value);
              setConsoleError(null);
              setConsoleSavedNotice(null);
            }}
            placeholder="例如：https://ops.example.com（留空则通知消息不附带跳转链接）"
            data-testid="settings-console-url-input"
            className={cn(
              "h-11 w-full rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
              !consoleValidation.ok ? "border-rose-500" : "border-input"
            )}
          />
          {!consoleValidation.ok ? (
            <p className="text-xs text-rose-600 dark:text-rose-400">
              {consoleValidation.error}
            </p>
          ) : (
            <p className="text-[11px] text-muted-foreground">
              仅允许 <code className="font-mono">https://</code> 或{" "}
              <code className="font-mono">http://</code> 协议与合法主机名，禁止包含空白或换行符，保存时自动去除末尾{" "}
              <code className="font-mono">/</code>。
            </p>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-2 pt-1">
          <Button
            type="button"
            size="sm"
            onClick={() => void handleSaveConsoleUrl()}
            disabled={consoleSaving || !consoleValidation.ok || !isConsoleDirty}
            data-testid="console-url-save-btn"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            {consoleSaving ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <Save className="h-3.5 w-3.5" />
            )}
            <span>保存管理后台地址</span>
          </Button>
          {initialConsoleUrl && (
            <Button
              type="button"
              size="sm"
              variant="outline"
              disabled={consoleSaving}
              onClick={() => void handleClearConsoleUrl()}
              data-testid="console-url-clear-btn"
              className="min-h-[44px] gap-1.5 md:min-h-[36px]"
            >
              <RotateCcw className="h-3.5 w-3.5" />
              <span>清空地址</span>
            </Button>
          )}
        </div>
      </section>
    </div>
  );
}
