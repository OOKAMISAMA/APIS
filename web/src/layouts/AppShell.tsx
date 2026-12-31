import { useEffect, useRef, useState } from "react";
import { NavLink, Outlet, useLocation, useNavigate } from "react-router-dom";
import {
  ChevronRight,
  LogOut,
  Menu,
  Package,
  PanelLeftClose,
  PanelLeftOpen,
  RefreshCw,
  ShieldCheck,
  X,
} from "lucide-react";
import { ThemeModeSelector } from "@/components/ThemeModeSelector";
import { Button } from "@/components/ui/button";
import { api, type ServerBuildInfoDTO } from "@/lib/api";
import { SSE_STATUS_META } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { formatVersionDisplay } from "@/pages/nodes/versionCompare";
import { useAuthStore, useSSEStore, useUIStore } from "@/stores";
import {
  getNavModuleByPath,
  NAV_MODULES,
  type ModuleKey,
  type NavModuleItem,
} from "@/layouts/navConfig";

interface BadgeSummary {
  pendingApprovalsCount: number;
  externalPendingApprovalsCount: number;
  offlineNodesCount: number;
  relayLostNodesCount: number;
  hasLLMProvider: boolean;
}

function NavBadge({
  moduleKey,
  badges,
  compact = false,
}: {
  moduleKey: ModuleKey;
  badges: BadgeSummary;
  compact?: boolean;
}) {
  if (moduleKey === "workbench") {
    if (badges.pendingApprovalsCount <= 0) return null;
    const countText =
      badges.pendingApprovalsCount > 99
        ? "99+"
        : String(badges.pendingApprovalsCount);
    const title = `存在 ${badges.pendingApprovalsCount} 条待审批命令`;

    return (
      <span
        title={title}
        aria-label={title}
        data-testid="badge-workbench-approvals"
        className={cn(
          "inline-flex items-center justify-center rounded-full bg-amber-500 font-mono font-semibold text-slate-950 shadow-sm",
          compact
            ? "absolute -right-1 -top-1 min-w-[18px] px-1 text-[10px] leading-4"
            : "ml-auto min-w-[22px] px-1.5 py-0.5 text-[11px] leading-none"
        )}
      >
        {countText}
      </span>
    );
  }

  if (moduleKey === "nodes") {
    const hasOffline = badges.offlineNodesCount > 0;
    const hasRelayLost = badges.relayLostNodesCount > 0;
    if (!hasOffline && !hasRelayLost) return null;

    const parts: string[] = [];
    if (hasOffline) parts.push(`${badges.offlineNodesCount} 台节点离线`);
    if (hasRelayLost)
      parts.push(`${badges.relayLostNodesCount} 台节点中继失联`);
    const title = parts.join("，");

    return (
      <span
        title={title}
        aria-label={title}
        data-testid="badge-nodes-status"
        className={cn(
          "inline-flex items-center gap-1",
          compact ? "absolute right-1 top-1" : "ml-auto"
        )}
      >
        {hasOffline && (
          <span
            data-testid="badge-nodes-offline"
            title={`存在 ${badges.offlineNodesCount} 台离线节点`}
            aria-label={`存在 ${badges.offlineNodesCount} 台离线节点`}
            className="h-2.5 w-2.5 rounded-full bg-rose-500 ring-2 ring-card"
          />
        )}
        {hasRelayLost && (
          <span
            data-testid="badge-nodes-relay-lost"
            title={`存在 ${badges.relayLostNodesCount} 台节点中继失联`}
            aria-label={`存在 ${badges.relayLostNodesCount} 台节点中继失联`}
            className="h-2.5 w-2.5 rounded-full bg-amber-500 ring-2 ring-card"
          />
        )}
      </span>
    );
  }

  if (moduleKey === "audit") {
    if (badges.externalPendingApprovalsCount <= 0) return null;
    const countText =
      badges.externalPendingApprovalsCount > 99
        ? "99+"
        : String(badges.externalPendingApprovalsCount);
    const title = `存在 ${badges.externalPendingApprovalsCount} 条外部待审批命令`;

    return (
      <span
        title={title}
        aria-label={title}
        data-testid="badge-audit-external-approvals"
        className={cn(
          "inline-flex items-center justify-center rounded-full bg-amber-500 font-mono font-semibold text-slate-950 shadow-sm",
          compact
            ? "absolute -right-1 -top-1 min-w-[18px] px-1 text-[10px] leading-4"
            : "ml-auto min-w-[22px] px-1.5 py-0.5 text-[11px] leading-none"
        )}
      >
        {countText}
      </span>
    );
  }

  if (moduleKey === "settings") {
    if (badges.hasLLMProvider) return null;
    const title = "尚未配置 LLM 模型，点击前往系统设置";

    return (
      <span
        title={title}
        aria-label={title}
        data-testid="badge-settings-llm"
        className={cn(
          "inline-flex items-center",
          compact ? "absolute right-1 top-1" : "ml-auto"
        )}
      >
        <span className="relative flex h-2.5 w-2.5">
          <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-blue-400 opacity-75" />
          <span className="relative inline-flex h-2.5 w-2.5 rounded-full bg-blue-500 ring-2 ring-card" />
        </span>
      </span>
    );
  }

  return null;
}

function SSEStatusPill({
  collapsed = false,
  onReconnect,
}: {
  collapsed?: boolean;
  onReconnect: () => void;
}) {
  const status = useSSEStore((s) => s.status);
  const retryCount = useSSEStore((s) => s.retryCount);
  const meta = SSE_STATUS_META[status];

  const statusText =
    status === "reconnecting" && retryCount > 0
      ? `重连中 (#${retryCount})`
      : meta.label;

  return (
    <div
      data-testid="sse-status-indicator"
      data-sse-status={status}
      title={statusText}
      aria-label={statusText}
      className={cn(
        "flex items-center rounded-md border px-2.5 py-2 text-xs transition-colors",
        meta.style.bg,
        meta.style.border,
        collapsed ? "justify-center px-0 py-2" : "justify-between gap-2"
      )}
    >
      <div className="flex min-w-0 items-center gap-2">
        <span className="relative flex h-2.5 w-2.5 shrink-0">
          {meta.pulse && (
            <span
              className={cn(
                "absolute inline-flex h-full w-full animate-ping rounded-full opacity-75",
                meta.style.dot
              )}
            />
          )}
          <span
            className={cn(
              "relative inline-flex h-2.5 w-2.5 rounded-full",
              meta.style.dot
            )}
          />
        </span>
        {!collapsed && (
          <span className={cn("truncate font-medium", meta.style.text)}>
            {statusText}
          </span>
        )}
      </div>
      {!collapsed && status === "disconnected" && (
        <button
          type="button"
          onClick={onReconnect}
          title="重新连接 SSE 通道"
          aria-label="重新连接 SSE 通道"
          className="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded hover:bg-background/60"
        >
          <RefreshCw className="h-3.5 w-3.5" />
        </button>
      )}
    </div>
  );
}

function SidebarNavItem({
  item,
  badges,
  collapsed,
  mobile = false,
  onSelect,
}: {
  item: NavModuleItem;
  badges: BadgeSummary;
  collapsed: boolean;
  mobile?: boolean;
  onSelect?: () => void;
}) {
  const Icon = item.icon;

  return (
    <NavLink
      to={item.path}
      onClick={onSelect}
      title={collapsed && !mobile ? item.label : undefined}
      data-testid={`nav-item-${item.key}`}
      className={({ isActive }) =>
        cn(
          "group relative flex items-center rounded-lg text-sm font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
          mobile ? "min-h-[44px] gap-3 px-3 py-2.5" : "h-10 gap-3 px-2.5",
          collapsed && !mobile && "justify-center px-0",
          isActive
            ? "bg-primary/15 text-primary dark:bg-primary/20 dark:text-blue-300"
            : "text-muted-foreground hover:bg-accent hover:text-foreground"
        )
      }
    >
      <Icon className="h-5 w-5 shrink-0" aria-hidden="true" />
      {(!collapsed || mobile) && (
        <span className="truncate">{item.label}</span>
      )}
      <NavBadge
        moduleKey={item.key}
        badges={badges}
        compact={collapsed && !mobile}
      />
    </NavLink>
  );
}

export function AppShell() {
  const location = useLocation();
  const navigate = useNavigate();

  const sidebarCollapsed = useUIStore((s) => s.sidebarCollapsed);
  const toggleSidebar = useUIStore((s) => s.toggleSidebar);
  const mobileDrawerOpen = useUIStore((s) => s.mobileDrawerOpen);
  const setMobileDrawerOpen = useUIStore((s) => s.setMobileDrawerOpen);
  const closeMobileDrawer = useUIStore((s) => s.closeMobileDrawer);

  const username = useAuthStore((s) => s.username);
  const logout = useAuthStore((s) => s.logout);

  const sseStatus = useSSEStore((s) => s.status);
  const sseConnect = useSSEStore((s) => s.connect);
  const pendingApprovalsCount = useSSEStore((s) => s.pendingApprovalsCount);
  const externalPendingApprovalsCount = useSSEStore(
    (s) => s.externalPendingApprovalsCount
  );
  const offlineNodesCount = useSSEStore((s) => s.offlineNodesCount);
  const relayLostNodesCount = useSSEStore((s) => s.relayLostNodesCount);
  const hasLLMProvider = useSSEStore((s) => s.hasLLMProvider);

  const badges: BadgeSummary = {
    pendingApprovalsCount,
    externalPendingApprovalsCount,
    offlineNodesCount,
    relayLostNodesCount,
    hasLLMProvider,
  };

  const currentModule = getNavModuleByPath(location.pathname);
  const isWorkbenchRoute = currentModule.key === "workbench";
  const mainContentRef = useRef<HTMLElement>(null);
  const sseMeta = SSE_STATUS_META[sseStatus];
  const [serverBuild, setServerBuild] = useState<ServerBuildInfoDTO | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    api.system
      .getVersion(controller.signal)
      .then((res) => {
        if (!controller.signal.aborted && res?.server) {
          setServerBuild(res.server);
        }
      })
      .catch(() => {
        // Non-blocking: sidebar capsule stays hidden if version metadata is temporarily unavailable.
      });
    return () => controller.abort();
  }, []);

  const versionDisplay = serverBuild
    ? formatVersionDisplay(serverBuild.version)
    : null;
  const versionTooltip = serverBuild
    ? `APIS ${versionDisplay} (${serverBuild.git_commit || "unknown"}) · 点击查看系统与版本`
    : "查看系统与版本";
  const hasAnyAlert =
    pendingApprovalsCount > 0 ||
    externalPendingApprovalsCount > 0 ||
    offlineNodesCount > 0 ||
    relayLostNodesCount > 0 ||
    !hasLLMProvider;

  // Automatically close mobile drawer and reset scroll position when switching modules.
  useEffect(() => {
    closeMobileDrawer();
    if (typeof window !== "undefined") {
      window.scrollTo(0, 0);
    }
    if (mainContentRef.current) {
      mainContentRef.current.scrollTop = 0;
    }
  }, [location.pathname, closeMobileDrawer]);

  // Close mobile drawer on Escape key press and lock background scroll while open.
  useEffect(() => {
    if (!mobileDrawerOpen) return;

    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") {
        closeMobileDrawer();
      }
    };
    window.addEventListener("keydown", onKeyDown);

    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";

    return () => {
      window.removeEventListener("keydown", onKeyDown);
      document.body.style.overflow = prevOverflow;
    };
  }, [mobileDrawerOpen, closeMobileDrawer]);

  const handleLogout = async () => {
    closeMobileDrawer();
    await logout();
    navigate("/login", { replace: true });
  };

  const handleReconnect = () => {
    sseConnect();
  };

  return (
    <div
      data-testid="app-shell-root"
      className="flex min-h-screen w-full max-w-full overflow-x-clip bg-background text-foreground md:h-screen md:overflow-hidden"
    >
      {/* Desktop / Tablet Sidebar (>= 768px) */}
      <aside
        aria-label="主导航栏"
        data-testid="desktop-sidebar"
        data-collapsed={sidebarCollapsed ? "true" : "false"}
        className={cn(
          "hidden shrink-0 flex-col border-r border-border bg-card/80 backdrop-blur-sm transition-[width] duration-200 md:flex md:h-full md:max-h-full md:overflow-hidden",
          sidebarCollapsed ? "w-[68px]" : "w-60"
        )}
      >
        {/* Brand Header */}
        <div
          className={cn(
            "flex h-14 shrink-0 items-center border-b border-border px-3",
            sidebarCollapsed ? "justify-center" : "justify-between"
          )}
        >
          <div className="flex min-w-0 items-center gap-2.5">
            <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg bg-primary/15 text-primary ring-1 ring-primary/30">
              <ShieldCheck className="h-4 w-4" aria-hidden="true" />
            </div>
            {!sidebarCollapsed && (
              <div className="min-w-0">
                <div className="font-mono text-sm font-bold tracking-wider text-foreground">
                  APIS
                </div>
                <div className="truncate text-[11px] text-muted-foreground">
                  AI Ops Console
                </div>
              </div>
            )}
          </div>
          {!sidebarCollapsed && (
            <Button
              type="button"
              variant="ghost"
              size="icon"
              onClick={toggleSidebar}
              data-testid="sidebar-toggle"
              title="收起侧边栏"
              aria-label="收起侧边栏"
              className="h-8 w-8 shrink-0 text-muted-foreground hover:text-foreground"
            >
              <PanelLeftClose className="h-4 w-4" />
            </Button>
          )}
        </div>

        {/* Expand Toggle when Collapsed */}
        {sidebarCollapsed && (
          <div className="flex shrink-0 justify-center border-b border-border/60 py-2">
            <Button
              type="button"
              variant="ghost"
              size="icon"
              onClick={toggleSidebar}
              data-testid="sidebar-toggle"
              title="展开侧边栏"
              aria-label="展开侧边栏"
              className="h-8 w-8 text-muted-foreground hover:text-foreground"
            >
              <PanelLeftOpen className="h-4 w-4" />
            </Button>
          </div>
        )}

        {/* Primary 4-Module Navigation */}
        <nav
          className="min-h-0 flex-1 space-y-1 overflow-y-auto p-2.5"
          aria-label="一级模块导航"
        >
          {NAV_MODULES.map((item) => (
            <SidebarNavItem
              key={item.key}
              item={item}
              badges={badges}
              collapsed={sidebarCollapsed}
            />
          ))}
        </nav>

        {/* Bottom Status & Controls */}
        <div className="shrink-0 space-y-2 border-t border-border p-2.5">
          <SSEStatusPill
            collapsed={sidebarCollapsed}
            onReconnect={handleReconnect}
          />

          {versionDisplay && (
            <button
              type="button"
              onClick={() => navigate("/settings?tab=system")}
              data-testid="sidebar-version-pill"
              title={versionTooltip}
              aria-label={versionTooltip}
              className={cn(
                "flex w-full items-center rounded-md border border-border/70 bg-muted/40 text-xs text-muted-foreground transition-colors hover:border-border hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
                sidebarCollapsed
                  ? "justify-center px-0 py-1.5"
                  : "justify-between gap-2 px-2.5 py-1.5"
              )}
            >
              <span className="flex min-w-0 items-center gap-1.5">
                <Package className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                {!sidebarCollapsed && (
                  <span className="truncate font-mono text-[11px] font-medium">
                    APIS {versionDisplay}
                  </span>
                )}
              </span>
              {!sidebarCollapsed && (
                <ChevronRight
                  className="h-3.5 w-3.5 shrink-0 opacity-60"
                  aria-hidden="true"
                />
              )}
            </button>
          )}

          <div
            className={cn(
              "flex items-center gap-1.5",
              sidebarCollapsed ? "flex-col" : "justify-between"
            )}
          >
            <ThemeModeSelector
              variant={sidebarCollapsed ? "compact" : "default"}
              surface="ghost"
              preferredSide="top"
              align="start"
              testId="theme-selector"
              className={
                sidebarCollapsed ? "h-9 w-9" : "h-9 min-w-0 flex-1 px-2.5"
              }
            />

            <Button
              type="button"
              variant="ghost"
              size="icon"
              onClick={() => void handleLogout()}
              data-testid="logout-button"
              title={`退出登录 (${username ?? "admin"})`}
              aria-label="退出登录"
              className="text-muted-foreground hover:text-rose-500"
            >
              <LogOut className="h-4 w-4" />
            </Button>
          </div>
        </div>
      </aside>

      {/* Main Column */}
      <div className="flex min-w-0 flex-1 flex-col overflow-x-clip md:h-full md:min-h-0 md:overflow-hidden">
        {/* Mobile Top Bar (< 768px) */}
        <header
          data-testid="mobile-topbar"
          className="sticky top-0 z-30 flex h-14 items-center justify-between gap-2 border-b border-border bg-card/95 px-2 backdrop-blur md:hidden"
        >
          <div className="flex min-w-0 items-center gap-2">
            <button
              type="button"
              onClick={() => setMobileDrawerOpen(true)}
              data-testid="mobile-menu-button"
              aria-label="打开导航菜单"
              aria-expanded={mobileDrawerOpen}
              aria-controls="apis-mobile-drawer"
              className="relative inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-foreground transition-colors hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
            >
              <Menu className="h-5 w-5" aria-hidden="true" />
              {hasAnyAlert && (
                <span
                  aria-hidden="true"
                  className={cn(
                    "absolute right-2 top-2 h-2 w-2 rounded-full ring-2 ring-card",
                    offlineNodesCount > 0
                      ? "bg-rose-500"
                      : pendingApprovalsCount > 0 ||
                          externalPendingApprovalsCount > 0 ||
                          relayLostNodesCount > 0
                        ? "bg-amber-500"
                        : "bg-blue-500"
                  )}
                />
              )}
            </button>

            <div className="flex min-w-0 items-center gap-2">
              <span className="font-mono text-xs font-bold tracking-wider text-primary">
                APIS
              </span>
              <span className="text-muted-foreground">/</span>
              <span className="truncate text-sm font-semibold text-foreground">
                {currentModule.label}
              </span>
            </div>
          </div>

          <div className="flex shrink-0 items-center gap-1">
            <span
              data-testid="mobile-sse-dot"
              title={sseMeta.label}
              aria-label={sseMeta.label}
              className="inline-flex min-h-[44px] min-w-[32px] items-center justify-center"
            >
              <span className="relative flex h-2.5 w-2.5">
                {sseMeta.pulse && (
                  <span
                    className={cn(
                      "absolute inline-flex h-full w-full animate-ping rounded-full opacity-75",
                      sseMeta.style.dot
                    )}
                  />
                )}
                <span
                  className={cn(
                    "relative inline-flex h-2.5 w-2.5 rounded-full",
                    sseMeta.style.dot
                  )}
                />
              </span>
            </span>

            <ThemeModeSelector
              variant="compact"
              surface="ghost"
              preferredSide="bottom"
              align="end"
              testId="mobile-theme-selector"
              className="min-h-[44px] min-w-[44px] rounded-lg"
            />
          </div>
        </header>

        {/* Mobile Slide-Out Drawer (< 768px) */}
        {mobileDrawerOpen && (
          <div
            className="fixed inset-0 z-50 flex md:hidden"
            role="dialog"
            aria-modal="true"
            aria-label="移动端导航抽屉"
            id="apis-mobile-drawer"
            data-testid="mobile-drawer"
          >
            {/* Backdrop */}
            <div
              data-testid="mobile-drawer-backdrop"
              onClick={closeMobileDrawer}
              className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm transition-opacity"
            />

            {/* Drawer Panel */}
            <div className="relative z-10 flex h-full w-[280px] max-w-[85vw] flex-col border-r border-border bg-card shadow-2xl">
              <div className="flex h-14 items-center justify-between border-b border-border px-3">
                <div className="flex items-center gap-2.5">
                  <div className="flex h-8 w-8 items-center justify-center rounded-lg bg-primary/15 text-primary ring-1 ring-primary/30">
                    <ShieldCheck className="h-4 w-4" aria-hidden="true" />
                  </div>
                  <div>
                    <div className="font-mono text-sm font-bold tracking-wider text-foreground">
                      APIS
                    </div>
                    <div className="text-[11px] text-muted-foreground">
                      {username ?? "admin"}
                    </div>
                  </div>
                </div>

                <button
                  type="button"
                  onClick={closeMobileDrawer}
                  data-testid="mobile-drawer-close"
                  aria-label="关闭导航菜单"
                  className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground"
                >
                  <X className="h-5 w-5" />
                </button>
              </div>

              <nav
                className="flex-1 space-y-1.5 overflow-y-auto p-3"
                aria-label="移动端模块导航"
              >
                {NAV_MODULES.map((item) => (
                  <SidebarNavItem
                    key={item.key}
                    item={item}
                    badges={badges}
                    collapsed={false}
                    mobile
                    onSelect={closeMobileDrawer}
                  />
                ))}
              </nav>

              <div className="space-y-2.5 border-t border-border p-3">
                <SSEStatusPill onReconnect={handleReconnect} />

                {versionDisplay && (
                  <button
                    type="button"
                    onClick={() => {
                      closeMobileDrawer();
                      navigate("/settings?tab=system");
                    }}
                    data-testid="mobile-drawer-version-pill"
                    className="flex min-h-[44px] w-full items-center justify-between gap-2 rounded-lg border border-border/80 bg-muted/40 px-3 text-xs text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
                  >
                    <span className="flex min-w-0 items-center gap-2">
                      <Package className="h-4 w-4 shrink-0" aria-hidden="true" />
                      <span className="truncate font-mono font-medium">
                        APIS {versionDisplay}
                      </span>
                    </span>
                    <ChevronRight
                      className="h-4 w-4 shrink-0 opacity-60"
                      aria-hidden="true"
                    />
                  </button>
                )}

                <div className="flex items-center gap-2">
                  <ThemeModeSelector
                    variant="default"
                    surface="outline"
                    preferredSide="top"
                    align="start"
                    zIndexClass="z-[60]"
                    testId="mobile-drawer-theme-selector"
                    className="min-h-[44px] min-w-0 flex-1 rounded-lg px-3"
                  />

                  <button
                    type="button"
                    onClick={() => void handleLogout()}
                    data-testid="mobile-drawer-logout"
                    className="inline-flex min-h-[44px] shrink-0 items-center justify-center gap-2 rounded-lg border border-rose-500/35 bg-rose-500/10 px-3.5 text-xs font-medium text-rose-600 transition-colors hover:bg-rose-500/20 dark:text-rose-300"
                  >
                    <LogOut className="h-4 w-4 shrink-0" />
                    <span>退出</span>
                  </button>
                </div>
              </div>
            </div>
          </div>
        )}

        {/* Active Module Content */}
        <main
          ref={mainContentRef}
          data-testid="app-main-content"
          data-layout-mode={isWorkbenchRoute ? "workbench" : "scroll"}
          className={cn(
            "min-h-0 min-w-0 flex-1 overflow-x-clip md:h-full",
            isWorkbenchRoute ? "md:overflow-hidden" : "md:overflow-y-auto"
          )}
        >
          <Outlet />
        </main>
      </div>
    </div>
  );
}
