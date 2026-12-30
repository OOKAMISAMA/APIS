import { useEffect, useMemo, useState } from "react";
import {
  AlertTriangle,
  Check,
  CheckCircle2,
  Loader2,
  Lock,
  Plus,
  RotateCcw,
  Save,
  Search,
  ShieldAlert,
  ShieldCheck,
  X,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { api, APIError, type AutoReviewConfig } from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { AutoReviewSection } from "./AutoReviewSection";
import {
  validateCustomWhitelistCommand,
  type RuleMeta,
} from "./settingsApi";

interface SecurityPolicySectionProps {
  builtinL1Rules: RuleMeta[];
  builtinL3Rules: RuleMeta[];
  initialCustomWhitelist: string[];
  initialDisabledBuiltins: string[];
  initialAutoReview?: AutoReviewConfig | null;
  onSaved: (next: {
    l1_custom_whitelist: string[];
    disabled_builtins: string[];
  }) => void;
  onAutoReviewSaved?: (next: AutoReviewConfig) => void;
}

function sameStringSet(a: string[], b: string[]): boolean {
  if (a.length !== b.length) return false;
  const setA = new Set(a);
  if (setA.size !== b.length) return false;
  for (const item of b) {
    if (!setA.has(item)) return false;
  }
  return true;
}

export function SecurityPolicySection({
  builtinL1Rules,
  builtinL3Rules,
  initialCustomWhitelist,
  initialDisabledBuiltins,
  initialAutoReview,
  onSaved,
  onAutoReviewSaved,
}: SecurityPolicySectionProps) {
  const [customCommands, setCustomCommands] = useState<string[]>(
    initialCustomWhitelist
  );
  const [disabledBuiltins, setDisabledBuiltins] = useState<string[]>(
    initialDisabledBuiltins
  );
  const [ruleSearch, setRuleSearch] = useState("");
  const [newCommand, setNewCommand] = useState("");
  const [inputError, setInputError] = useState<string | null>(null);

  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [saveSuccess, setSaveSuccess] = useState<string | null>(null);

  useEffect(() => {
    setCustomCommands(initialCustomWhitelist);
    setDisabledBuiltins(initialDisabledBuiltins);
  }, [initialCustomWhitelist, initialDisabledBuiltins]);

  const disabledSet = useMemo(
    () => new Set(disabledBuiltins),
    [disabledBuiltins]
  );

  const builtinCommandSet = useMemo(() => {
    const s = new Set<string>();
    for (const rule of builtinL1Rules) {
      if (rule.command) s.add(rule.command);
    }
    return s;
  }, [builtinL1Rules]);

  const filteredL1Rules = useMemo(() => {
    const q = ruleSearch.trim().toLowerCase();
    if (!q) return builtinL1Rules;
    return builtinL1Rules.filter(
      (r) =>
        (r.command ?? "").toLowerCase().includes(q) ||
        r.id.toLowerCase().includes(q) ||
        r.description.toLowerCase().includes(q)
    );
  }, [builtinL1Rules, ruleSearch]);

  const enabledL1Count = useMemo(() => {
    return builtinL1Rules.filter((r) => {
      const key = r.command || r.id;
      return !disabledSet.has(key);
    }).length;
  }, [builtinL1Rules, disabledSet]);

  const isDirty =
    !sameStringSet(customCommands, initialCustomWhitelist) ||
    !sameStringSet(disabledBuiltins, initialDisabledBuiltins);

  const handleToggleBuiltin = (rule: RuleMeta) => {
    if (!rule.configurable) return;
    const key = rule.command || rule.id;
    setSaveError(null);
    setSaveSuccess(null);
    setDisabledBuiltins((prev) =>
      prev.includes(key) ? prev.filter((item) => item !== key) : [...prev, key]
    );
  };

  const handleAddCustomCommand = (e: React.FormEvent) => {
    e.preventDefault();
    setInputError(null);
    setSaveError(null);
    setSaveSuccess(null);

    const validation = validateCustomWhitelistCommand(
      newCommand,
      customCommands,
      builtinCommandSet
    );
    if (!validation.ok) {
      setInputError(validation.error);
      return;
    }

    setCustomCommands((prev) => [...prev, validation.normalized]);
    setNewCommand("");
  };

  const handleRemoveCustomCommand = (cmd: string) => {
    setSaveError(null);
    setSaveSuccess(null);
    setCustomCommands((prev) => prev.filter((item) => item !== cmd));
  };

  const handleReset = () => {
    setCustomCommands(initialCustomWhitelist);
    setDisabledBuiltins(initialDisabledBuiltins);
    setInputError(null);
    setSaveError(null);
    setSaveSuccess(null);
  };

  const handleSave = async () => {
    setSaving(true);
    setSaveError(null);
    setSaveSuccess(null);
    try {
      await api.settings.updateSecurity({
        custom_commands: customCommands,
        disabled_builtins: disabledBuiltins,
      });
      onSaved({
        l1_custom_whitelist: [...customCommands],
        disabled_builtins: [...disabledBuiltins],
      });
      setSaveSuccess("安全风控策略已生效并持久化至数据库");
    } catch (err) {
      setSaveError(
        err instanceof APIError
          ? err.message
          : "保存安全风控策略失败，请检查输入"
      );
    } finally {
      setSaving(false);
    }
  };

  return (
    <div data-testid="settings-section-security" className="space-y-6">
      {/* Header */}
      <div className="flex flex-col gap-3 border-b border-border pb-4 sm:flex-row sm:items-center sm:justify-between">
        <div>
          <h2 className="text-lg font-semibold text-foreground">
            安全风控策略（Shell AST 引擎）
          </h2>
          <p className="mt-1 text-xs text-muted-foreground">
            所有命令均经由确定性 Shell AST 语法树分级判定：L1 自动放行、L2 人工审批、L3 绝对红线拦截
          </p>
        </div>

        <div className="flex items-center gap-2">
          {isDirty && (
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={handleReset}
              disabled={saving}
              className="min-h-[44px] gap-1.5 md:min-h-[36px]"
            >
              <RotateCcw className="h-3.5 w-3.5" />
              <span>撤销更改</span>
            </Button>
          )}
          <Button
            type="button"
            size="sm"
            onClick={() => void handleSave()}
            disabled={saving || !isDirty}
            data-testid="security-save-btn"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            {saving ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <Save className="h-3.5 w-3.5" />
            )}
            <span>保存策略</span>
          </Button>
        </div>
      </div>

      {/* Save Alerts */}
      {saveError && (
        <div
          role="alert"
          data-testid="security-save-error"
          className="flex items-start gap-2.5 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
        >
          <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
          <span>{saveError}</span>
        </div>
      )}

      {saveSuccess && (
        <div
          role="status"
          data-testid="security-save-success"
          className="flex items-center gap-2.5 rounded-lg border border-emerald-500/40 bg-emerald-500/10 px-3.5 py-2.5 text-xs text-emerald-700 dark:text-emerald-300"
        >
          <CheckCircle2 className="h-4 w-4 shrink-0" />
          <span>{saveSuccess}</span>
        </div>
      )}

      {/* Part 0: Smart Auto Review Configuration Card */}
      <AutoReviewSection
        initialConfig={initialAutoReview}
        onSaved={(next) => onAutoReviewSaved?.(next)}
      />

      {/* Part 1: L1 Built-in Read-Only Whitelist */}
      <section className="space-y-4 rounded-xl border border-emerald-500/30 bg-background/60 p-4">
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <div className="space-y-1">
            <div className="flex flex-wrap items-center gap-2">
              <ShieldCheck className="h-4 w-4 text-emerald-400" />
              <h3 className="text-sm font-semibold text-foreground">
                L1 只读白名单（系统预置）
              </h3>
              <span
                className={cn(
                  "rounded-md px-2 py-0.5 font-mono text-[11px] font-medium",
                  SEMANTIC_STYLES.emerald.badge
                )}
              >
                已启用 {enabledL1Count} / {builtinL1Rules.length}
              </span>
            </div>
            <p className="text-xs text-muted-foreground">
              点击标签可单独开启或关闭系统内置只读命令；关闭后该命令将自动降级为 L2 人工审批
            </p>
          </div>

          <div className="relative w-full sm:w-56">
            <Search
              className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground"
              aria-hidden="true"
            />
            <input
              type="search"
              value={ruleSearch}
              onChange={(e) => setRuleSearch(e.target.value)}
              placeholder="过滤预置命令..."
              aria-label="过滤 L1 预置命令"
              className="h-11 w-full rounded-lg border border-input bg-background pl-8 pr-3 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-8"
            />
          </div>
        </div>

        {/* Builtin L1 Chips */}
        {filteredL1Rules.length === 0 ? (
          <div className="rounded-lg border border-dashed border-border py-6 text-center text-xs text-muted-foreground">
            未找到匹配 "{ruleSearch}" 的预置只读规则
          </div>
        ) : (
          <div
            data-testid="security-builtin-l1-list"
            className="flex flex-wrap gap-2"
          >
            {filteredL1Rules.map((rule) => {
              const key = rule.command || rule.id;
              const enabled = !disabledSet.has(key);

              return (
                <button
                  key={rule.id}
                  type="button"
                  role="switch"
                  aria-checked={enabled}
                  onClick={() => handleToggleBuiltin(rule)}
                  title={`${rule.id}：${rule.description}`}
                  data-testid={`l1-rule-chip-${key}`}
                  className={cn(
                    "group inline-flex min-h-[44px] items-center gap-2 rounded-lg border px-3 py-1.5 text-left transition-all focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring md:min-h-[34px]",
                    enabled
                      ? "border-emerald-500/40 bg-emerald-500/12 text-emerald-700 hover:bg-emerald-500/20 dark:text-emerald-300"
                      : "border-border bg-muted/40 text-muted-foreground hover:bg-muted/70"
                  )}
                >
                  <span
                    className={cn(
                      "flex h-4 w-4 shrink-0 items-center justify-center rounded border transition-colors",
                      enabled
                        ? "border-emerald-500 bg-emerald-500 text-slate-950"
                        : "border-muted-foreground/40 bg-background"
                    )}
                  >
                    {enabled && <Check className="h-3 w-3 stroke-[3]" />}
                  </span>
                  <span
                    className={cn(
                      "font-mono text-xs font-semibold",
                      !enabled && "line-through opacity-75"
                    )}
                  >
                    {rule.command || rule.id}
                  </span>
                </button>
              );
            })}
          </div>
        )}

        {/* Custom Whitelist Subsection */}
        <div className="space-y-3 border-t border-border/70 pt-4">
          <div>
            <h4 className="text-xs font-semibold text-foreground">
              自定义 L1 只读白名单命令
            </h4>
            <p className="mt-0.5 text-[11px] text-muted-foreground">
              按需扩展内部只读诊断工具名称（不含参数与路径，如{" "}
              <code className="font-mono text-foreground">iostat</code>、
              <code className="font-mono text-foreground">sar</code>）
            </p>
          </div>

          {/* Amber Security Warning */}
          <div
            data-testid="security-custom-warning"
            className="flex items-start gap-2.5 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3.5 py-2.5 text-xs text-amber-700 dark:text-amber-300"
          >
            <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-500" />
            <span>
              <strong>安全提醒：</strong>
              请勿将可写文件的命令加入白名单。系统将拒绝包含 Shell 运算符及已知高危/可写/脚本解释器类命令（如{" "}
              <code className="font-mono">rm</code>、
              <code className="font-mono">dd</code>、
              <code className="font-mono">chmod</code>、
              <code className="font-mono">tee</code>、
              <code className="font-mono">bash</code> 等）。
            </span>
          </div>

          {/* Add Form */}
          <form
            onSubmit={handleAddCustomCommand}
            className="flex flex-col gap-2 sm:flex-row"
            noValidate
          >
            <input
              type="text"
              value={newCommand}
              onChange={(e) => {
                setNewCommand(e.target.value);
                if (inputError) setInputError(null);
              }}
              placeholder="输入单个只读命令名，例如：iostat、iotop、free"
              aria-label="自定义白名单命令输入"
              data-testid="security-custom-input"
              className={cn(
                "h-11 flex-1 rounded-lg border bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9",
                inputError ? "border-rose-500" : "border-input"
              )}
            />
            <Button
              type="submit"
              variant="outline"
              data-testid="security-custom-add-btn"
              className="min-h-[44px] shrink-0 gap-1.5 md:min-h-[36px]"
            >
              <Plus className="h-4 w-4" />
              <span>加入白名单</span>
            </Button>
          </form>

          {inputError && (
            <p
              role="alert"
              data-testid="security-custom-error"
              className="flex items-center gap-1.5 text-xs text-rose-400"
            >
              <XCircle className="h-3.5 w-3.5 shrink-0" />
              <span>{inputError}</span>
            </p>
          )}

          {/* Custom Chips */}
          {customCommands.length === 0 ? (
            <p className="text-xs text-muted-foreground">
              当前未添加自定义 L1 白名单命令。
            </p>
          ) : (
            <div
              data-testid="security-custom-list"
              className="flex flex-wrap gap-2"
            >
              {customCommands.map((cmd) => (
                <span
                  key={cmd}
                  data-testid={`custom-l1-chip-${cmd}`}
                  className="inline-flex min-h-[44px] items-center gap-1.5 rounded-lg border border-blue-500/35 bg-blue-500/15 pl-3 pr-1 font-mono text-xs font-medium text-blue-700 dark:text-blue-300 md:min-h-[36px] md:pr-1.5"
                >
                  <span>{cmd}</span>
                  <button
                    type="button"
                    onClick={() => handleRemoveCustomCommand(cmd)}
                    aria-label={`移除自定义命令 ${cmd}`}
                    className="inline-flex h-11 w-11 items-center justify-center rounded-md hover:bg-blue-500/25 md:h-7 md:w-7"
                  >
                    <X className="h-3.5 w-3.5" />
                  </button>
                </span>
              ))}
            </div>
          )}
        </div>
      </section>

      {/* Part 2: L3 Absolute Red-Line Blacklist (Strictly Read-Only) */}
      <section
        aria-label="L3 绝对红线黑名单（只读）"
        data-testid="security-l3-readonly"
        className="space-y-4 rounded-xl border border-rose-500/45 bg-rose-500/5 p-4"
      >
        <div className="flex flex-wrap items-start justify-between gap-2">
          <div className="space-y-1">
            <div className="flex flex-wrap items-center gap-2">
              <ShieldAlert className="h-4 w-4 text-rose-400" />
              <h3 className="text-sm font-semibold text-rose-600 dark:text-rose-300">
                L3 绝对毁灭性红线黑名单（只读）
              </h3>
              <span
                className={cn(
                  "inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-[11px] font-semibold",
                  SEMANTIC_STYLES.rose.badge
                )}
              >
                <Lock className="h-3 w-3" />
                系统锁定 · 不可关闭
              </span>
            </div>
            <p className="text-xs text-rose-700/90 dark:text-rose-200/80">
              以下红线规则由内核级 AST 引擎强制执行，在任何模式下（包括单会话临时全自动模式）均不可禁用、编辑或自动放行，必须经由人工显式勾选高危风险确认。
            </p>
          </div>
        </div>

        <div className="grid grid-cols-1 gap-2.5 md:grid-cols-2">
          {builtinL3Rules.map((rule) => (
            <div
              key={rule.id}
              data-testid={`l3-rule-card-${rule.id}`}
              className="flex flex-col justify-between gap-2 rounded-lg border border-rose-500/30 bg-card/90 p-3.5"
            >
              <div className="flex items-start justify-between gap-2">
                <div className="min-w-0 space-y-1">
                  <div className="font-mono text-xs font-semibold text-rose-500 dark:text-rose-300">
                    {rule.id}
                  </div>
                  {rule.command && (
                    <div className="apis-terminal-scroll overflow-x-auto">
                      <code className="inline-block whitespace-nowrap rounded bg-rose-500/15 px-1.5 py-0.5 font-mono text-[11px] text-rose-600 dark:text-rose-200">
                        {rule.command}
                      </code>
                    </div>
                  )}
                </div>
                <span
                  title="系统锁定规则，不可编辑或关闭"
                  className="inline-flex shrink-0 items-center gap-1 rounded border border-rose-500/30 bg-rose-500/10 px-1.5 py-0.5 text-[10px] font-medium text-rose-400"
                >
                  <Lock className="h-2.5 w-2.5" />
                  只读
                </span>
              </div>

              <p className="text-xs leading-relaxed text-muted-foreground">
                {rule.description}
              </p>
            </div>
          ))}
        </div>
      </section>
    </div>
  );
}
