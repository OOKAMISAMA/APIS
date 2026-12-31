import { useCallback, useEffect, useMemo, useState } from "react";
import { useSearchParams } from "react-router-dom";
import {
  Bell,
  BookOpen,
  Cable,
  Cpu,
  FileText,
  Globe,
  KeyRound,
  Loader2,
  Package,
  RefreshCw,
  ShieldCheck,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { api, APIError, type SettingsResponse } from "@/lib/api";
import { cn } from "@/lib/utils";
import { useSSEStore } from "@/stores/sseStore";
import { AccountSecuritySection } from "./AccountSecuritySection";
import { AgentIngressSection } from "./AgentIngressSection";
import { GlobalContextSection } from "./GlobalContextSection";
import { LLMSettingsSection } from "./LLMSettingsSection";
import { NotificationChannelsSection } from "./NotificationChannelsSection";
import { OpsSkillsSection } from "./OpsSkillsSection";
import { SecurityPolicySection } from "./SecurityPolicySection";
import { ServiceTokensSection } from "./ServiceTokensSection";
import { SystemVersionSection } from "./SystemVersionSection";
import { normalizeRuleMetas } from "./settingsApi";

type SettingsTabKey =
  | "llm"
  | "security"
  | "context"
  | "skills"
  | "notifications"
  | "agent"
  | "tokens"
  | "account"
  | "system";

interface SettingsNavItem {
  key: SettingsTabKey;
  label: string;
  description: string;
  icon: typeof Cpu;
}

const SETTINGS_TABS: SettingsNavItem[] = [
  {
    key: "llm",
    label: "LLM 模型配置",
    description: "OpenAI 兼容模型与连通性探测",
    icon: Cpu,
  },
  {
    key: "security",
    label: "安全风控策略",
    description: "L1 只读白名单与 L3 红线黑名单",
    icon: ShieldCheck,
  },
  {
    key: "context",
    label: "全局运维偏好",
    description: "Global Context Markdown 注入",
    icon: FileText,
  },
  {
    key: "skills",
    label: "运维技能库",
    description: "按需加载的只读排障 SOP",
    icon: BookOpen,
  },
  {
    key: "notifications",
    label: "消息通知",
    description: "Webhook、Bark、飞书、钉钉与 Telegram 告警",
    icon: Bell,
  },
  {
    key: "agent",
    label: "节点接入与访问地址",
    description: "Agent 接入域名与管理后台访问地址",
    icon: Globe,
  },
  {
    key: "tokens",
    label: "MCP / 服务令牌",
    description: "外部 Agent 零信任令牌与 MCP 接入",
    icon: Cable,
  },
  {
    key: "account",
    label: "账号与安全",
    description: "管理员密码轮换与会话管理",
    icon: KeyRound,
  },
  {
    key: "system",
    label: "系统与版本",
    description: "中央端构建版本与托管 Agent 升级包",
    icon: Package,
  },
];

function parseTabParam(raw: string | null): SettingsTabKey {
  if (
    raw === "llm" ||
    raw === "security" ||
    raw === "context" ||
    raw === "skills" ||
    raw === "notifications" ||
    raw === "agent" ||
    raw === "tokens" ||
    raw === "account" ||
    raw === "system"
  ) {
    return raw;
  }
  return "llm";
}

export function SettingsPage() {
  const [searchParams, setSearchParams] = useSearchParams();
  const activeTab = parseTabParam(searchParams.get("tab"));

  const [overview, setOverview] = useState<SettingsResponse | null>(null);
  const [loadingOverview, setLoadingOverview] = useState(true);
  const [overviewError, setOverviewError] = useState<string | null>(null);

  const loadOverview = useCallback(async (signal?: AbortSignal) => {
    setLoadingOverview(true);
    setOverviewError(null);
    try {
      const res = await api.settings.get(signal);
      setOverview(res);
      useSSEStore.getState().setNavigationBadges({
        hasLLMProvider: Boolean(res.has_llm_provider),
      });
    } catch (err) {
      if (err instanceof DOMException && err.name === "AbortError") {
        return;
      }
      setOverviewError(
        err instanceof APIError ? err.message : "加载系统设置失败"
      );
    } finally {
      if (!signal?.aborted) {
        setLoadingOverview(false);
      }
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    void loadOverview(controller.signal);
    return () => controller.abort();
  }, [loadOverview]);

  const builtinL1Rules = useMemo(
    () => normalizeRuleMetas(overview?.builtin_l1_rules, "L1"),
    [overview?.builtin_l1_rules]
  );

  const builtinL3Rules = useMemo(
    () => normalizeRuleMetas(overview?.builtin_l3_rules, "L3"),
    [overview?.builtin_l3_rules]
  );

  const handleSelectTab = (tab: SettingsTabKey) => {
    setSearchParams({ tab }, { replace: true });
    if (typeof window !== "undefined" && window.scrollY > 0) {
      window.scrollTo(0, 0);
    }
    if (typeof document !== "undefined") {
      const mainScrollContainer = document.querySelector<HTMLElement>(
        '[data-testid="app-main-content"]'
      );
      if (mainScrollContainer && mainScrollContainer.scrollTop > 0) {
        mainScrollContainer.scrollTop = 0;
      }
    }
  };

  return (
    <div
      data-testid="settings-page"
      className="mx-auto flex w-full max-w-[1440px] flex-col gap-5 px-4 py-5 sm:px-6 lg:px-8"
    >
      {/* Page Header */}
      <header>
        <h1 className="text-xl font-bold tracking-tight text-foreground sm:text-2xl">
          系统设置
        </h1>
        <p className="mt-1 text-sm text-muted-foreground">
          配置大语言模型接入点、Shell AST 安全风控白名单、全局运维偏好与管理员登录凭证
        </p>
      </header>

      {/* Mobile Horizontal Scrollable Tabs (< 768px) */}
      <nav
        aria-label="系统设置移动端导航"
        className="-mx-4 flex gap-2 overflow-x-auto border-b border-border px-4 pb-3 md:hidden"
      >
        {SETTINGS_TABS.map((item) => {
          const Icon = item.icon;
          const active = activeTab === item.key;
          return (
            <button
              key={item.key}
              type="button"
              onClick={() => handleSelectTab(item.key)}
              data-testid={`settings-mobile-tab-${item.key}`}
              className={cn(
                "inline-flex min-h-[44px] shrink-0 items-center gap-2 whitespace-nowrap rounded-lg border px-3.5 text-xs font-medium transition-colors",
                active
                  ? "border-primary/50 bg-primary/15 text-primary dark:text-blue-300"
                  : "border-border bg-card text-muted-foreground hover:bg-accent hover:text-foreground"
              )}
            >
              <Icon className="h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{item.label}</span>
            </button>
          );
        })}
      </nav>

      {/* Desktop Left Secondary Nav + Right Form Area */}
      <div className="flex flex-col gap-5 md:flex-row md:items-start">
        {/* Desktop Left Secondary Navigation (>= 768px) */}
        <aside
          aria-label="系统设置二级导航"
          className="hidden w-64 shrink-0 space-y-1.5 rounded-xl border border-border bg-card p-2.5 shadow-sm md:sticky md:top-5 md:block md:max-h-[calc(100vh-2.5rem)] md:overflow-y-auto"
        >
          {SETTINGS_TABS.map((item) => {
            const Icon = item.icon;
            const active = activeTab === item.key;
            return (
              <button
                key={item.key}
                type="button"
                onClick={() => handleSelectTab(item.key)}
                data-testid={`settings-tab-${item.key}`}
                className={cn(
                  "flex w-full items-start gap-3 rounded-lg px-3 py-2.5 text-left transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
                  active
                    ? "bg-primary/15 text-primary dark:bg-primary/20 dark:text-blue-300"
                    : "text-muted-foreground hover:bg-accent hover:text-foreground"
                )}
              >
                <Icon className="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
                <div className="min-w-0">
                  <div className="text-sm font-medium leading-tight">
                    {item.label}
                  </div>
                  <div className="mt-0.5 truncate text-[11px] opacity-80">
                    {item.description}
                  </div>
                </div>
              </button>
            );
          })}
        </aside>

        {/* Right Form Panel */}
        <section className="min-w-0 flex-1 rounded-xl border border-border bg-card p-4 shadow-sm sm:p-6">
          {activeTab === "llm" && <LLMSettingsSection />}

          {activeTab === "security" &&
            (loadingOverview && !overview ? (
              <div className="flex items-center justify-center gap-2 py-16 text-sm text-muted-foreground">
                <Loader2 className="h-5 w-5 animate-spin text-primary" />
                <span>正在加载安全风控策略...</span>
              </div>
            ) : overviewError && !overview ? (
              <div className="flex flex-col items-center gap-3 py-12 text-center">
                <XCircle className="h-6 w-6 text-rose-600 dark:text-rose-400" />
                <p className="text-sm text-rose-700 dark:text-rose-300">{overviewError}</p>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => void loadOverview()}
                  className="min-h-[44px] gap-1.5 md:min-h-[36px]"
                >
                  <RefreshCw className="h-3.5 w-3.5" />
                  <span>重新加载</span>
                </Button>
              </div>
            ) : (
              <SecurityPolicySection
                builtinL1Rules={builtinL1Rules}
                builtinL3Rules={builtinL3Rules}
                initialCustomWhitelist={overview?.l1_custom_whitelist ?? []}
                initialDisabledBuiltins={overview?.disabled_builtins ?? []}
                initialAutoReview={overview?.auto_review ?? null}
                onSaved={(patch) =>
                  setOverview((prev) =>
                    prev
                      ? {
                          ...prev,
                          l1_custom_whitelist: patch.l1_custom_whitelist,
                          disabled_builtins: patch.disabled_builtins,
                        }
                      : prev
                  )
                }
                onAutoReviewSaved={(nextAutoReview) =>
                  setOverview((prev) =>
                    prev ? { ...prev, auto_review: nextAutoReview } : prev
                  )
                }
              />
            ))}

          {activeTab === "context" &&
            (loadingOverview && !overview ? (
              <div className="flex items-center justify-center gap-2 py-16 text-sm text-muted-foreground">
                <Loader2 className="h-5 w-5 animate-spin text-primary" />
                <span>正在加载全局运维偏好...</span>
              </div>
            ) : overviewError && !overview ? (
              <div className="flex flex-col items-center gap-3 py-12 text-center">
                <XCircle className="h-6 w-6 text-rose-600 dark:text-rose-400" />
                <p className="text-sm text-rose-700 dark:text-rose-300">{overviewError}</p>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => void loadOverview()}
                  className="min-h-[44px] gap-1.5 md:min-h-[36px]"
                >
                  <RefreshCw className="h-3.5 w-3.5" />
                  <span>重新加载</span>
                </Button>
              </div>
            ) : (
              <GlobalContextSection
                initialContext={overview?.global_context ?? ""}
                onSaved={(nextContext) =>
                  setOverview((prev) =>
                    prev ? { ...prev, global_context: nextContext } : prev
                  )
                }
              />
            ))}

          {activeTab === "skills" && <OpsSkillsSection />}

          {activeTab === "notifications" && <NotificationChannelsSection />}

          {activeTab === "agent" &&
            (loadingOverview && !overview ? (
              <div className="flex items-center justify-center gap-2 py-16 text-sm text-muted-foreground">
                <Loader2 className="h-5 w-5 animate-spin text-primary" />
                <span>正在加载节点接入配置...</span>
              </div>
            ) : overviewError && !overview ? (
              <div className="flex flex-col items-center gap-3 py-12 text-center">
                <XCircle className="h-6 w-6 text-rose-600 dark:text-rose-400" />
                <p className="text-sm text-rose-700 dark:text-rose-300">{overviewError}</p>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => void loadOverview()}
                  className="min-h-[44px] gap-1.5 md:min-h-[36px]"
                >
                  <RefreshCw className="h-3.5 w-3.5" />
                  <span>重新加载</span>
                </Button>
              </div>
            ) : (
              <AgentIngressSection
                initialAgentServerUrl={overview?.agent_server_url ?? ""}
                envDefaultAgentServerUrl={
                  overview?.env_default_agent_server_url ?? ""
                }
                initialConsoleUrl={overview?.console_url ?? ""}
                onSaved={(nextUrl) =>
                  setOverview((prev) =>
                    prev ? { ...prev, agent_server_url: nextUrl } : prev
                  )
                }
                onConsoleUrlSaved={(nextUrl) =>
                  setOverview((prev) =>
                    prev ? { ...prev, console_url: nextUrl } : prev
                  )
                }
              />
            ))}

          {activeTab === "tokens" && <ServiceTokensSection />}

          {activeTab === "account" && <AccountSecuritySection />}

          {activeTab === "system" && <SystemVersionSection />}
        </section>
      </div>
    </div>
  );
}

export default SettingsPage;
