import { useEffect, useState, type FormEvent } from "react";
import { useNavigate } from "react-router-dom";
import {
  AlertCircle,
  Clock,
  Eye,
  EyeOff,
  KeyRound,
  Loader2,
  Lock,
  Monitor,
  Moon,
  ShieldCheck,
  Sun,
  Terminal,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { APIError } from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { getThemeToggleMeta } from "@/lib/theme";
import { cn } from "@/lib/utils";
import { useAuthStore, useUIStore } from "@/stores";

const MIN_SETUP_PASSWORD_LEN = 8;

export function LoginPage() {
  const navigate = useNavigate();

  const initialized = useAuthStore((s) => s.initialized);
  const loading = useAuthStore((s) => s.loading);
  const backendReachable = useAuthStore((s) => s.backendReachable);
  const login = useAuthStore((s) => s.login);
  const setup = useAuthStore((s) => s.setup);
  const checkAuth = useAuthStore((s) => s.checkAuth);

  const theme = useUIStore((s) => s.theme);
  const resolvedTheme = useUIStore((s) => s.resolvedTheme);
  const toggleTheme = useUIStore((s) => s.toggleTheme);
  const themeMeta = getThemeToggleMeta(theme, resolvedTheme);

  const [password, setPassword] = useState("");
  const [confirmPassword, setConfirmPassword] = useState("");
  const [showPassword, setShowPassword] = useState(false);
  const [showConfirmPassword, setShowConfirmPassword] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const [retryCountdown, setRetryCountdown] = useState<number>(0);

  const isSetupMode = !initialized;

  // Live 1-second countdown for 429 Too Many Requests rate limiting.
  useEffect(() => {
    if (retryCountdown <= 0) return;
    const timer = window.setInterval(() => {
      setRetryCountdown((prev) => (prev <= 1 ? 0 : prev - 1));
    }, 1000);
    return () => window.clearInterval(timer);
  }, [retryCountdown]);

  // Clear local validation error when switching between setup & login mode.
  useEffect(() => {
    setFormError(null);
  }, [isSetupMode]);

  const handleSubmit = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (loading || retryCountdown > 0) return;

    setFormError(null);

    if (!password) {
      setFormError("请输入管理员密码");
      return;
    }

    if (isSetupMode) {
      if (password.length < MIN_SETUP_PASSWORD_LEN) {
        setFormError(`初始管理员密码长度至少为 ${MIN_SETUP_PASSWORD_LEN} 位`);
        return;
      }
      if (password !== confirmPassword) {
        setFormError("两次输入的密码不一致，请重新确认");
        return;
      }
    }

    try {
      if (isSetupMode) {
        await setup(password);
      } else {
        await login(password);
      }
      navigate("/workbench", { replace: true });
    } catch (err) {
      if (err instanceof APIError) {
        if (err.status === 429) {
          const waitSeconds = err.retryAfterSeconds ?? 60;
          setRetryCountdown(waitSeconds);
          setFormError(
            `登录尝试过于频繁，已触发安全限流，请在 ${waitSeconds} 秒后重试`
          );
          return;
        }
        if (err.status === 401) {
          setFormError("管理员密码错误，请核对后重试");
          return;
        }
        if (err.status === 409) {
          setFormError(
            isSetupMode
              ? "管理员密码已完成初始化，正在切换至登录模式..."
              : "管理员密码尚未初始化，正在切换至首次设置模式..."
          );
          void checkAuth();
          return;
        }
        setFormError(err.message);
        return;
      }
      setFormError("认证请求失败，请检查服务端运行状态");
    }
  };

  return (
    <div className="relative flex min-h-screen w-full max-w-full flex-col items-center justify-center overflow-x-hidden bg-background px-4 py-8 text-foreground">
      {/* Subtle Geek Grid Backdrop */}
      <div
        aria-hidden="true"
        className="pointer-events-none fixed inset-0 bg-[radial-gradient(ellipse_at_top,_rgba(59,130,246,0.12),_transparent_55%)] dark:bg-[radial-gradient(ellipse_at_top,_rgba(59,130,246,0.16),_transparent_55%)]"
      />

      {/* Top-Right Theme Switcher */}
      <div className="fixed right-4 top-4 z-10">
        <button
          type="button"
          onClick={toggleTheme}
          data-testid="login-theme-toggle"
          data-theme-mode={theme}
          title={themeMeta.tooltip}
          aria-label={themeMeta.ariaLabel}
          className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center gap-1.5 rounded-lg border border-border bg-card/85 px-3 text-xs font-medium text-muted-foreground shadow-sm backdrop-blur transition-colors hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
        >
          {theme === "system" ? (
            <Monitor className="h-4 w-4 shrink-0" aria-hidden="true" />
          ) : theme === "light" ? (
            <Sun className="h-4 w-4 shrink-0" aria-hidden="true" />
          ) : (
            <Moon className="h-4 w-4 shrink-0" aria-hidden="true" />
          )}
          <span>{themeMeta.shortLabel}</span>
        </button>
      </div>

      {/* Centered Login / Setup Card */}
      <main className="relative z-10 w-full max-w-md">
        <div className="rounded-xl border border-border bg-card/95 p-6 shadow-xl backdrop-blur sm:p-8">
          {/* Brand Identity */}
          <div className="flex flex-col items-center text-center">
            <div className="flex h-12 w-12 items-center justify-center rounded-xl border border-primary/35 bg-primary/15 text-primary shadow-inner">
              <Terminal className="h-6 w-6" aria-hidden="true" />
            </div>
            <h1 className="mt-4 font-mono text-2xl font-bold tracking-widest text-foreground">
              APIS
            </h1>
            <p className="mt-1.5 text-sm text-muted-foreground">
              面向个人开发者的轻量化 AI 交互式运维排障平台
            </p>
            <div className="mt-3 inline-flex items-center gap-1.5 rounded-full border border-border bg-muted/60 px-3 py-1 font-mono text-xs text-muted-foreground">
              <ShieldCheck className="h-3.5 w-3.5 text-emerald-500" />
              <span>
                {isSetupMode ? "首次初始化管理员密码" : "管理员安全认证"}
              </span>
            </div>
          </div>

          {/* Offline Notice */}
          {!backendReachable && (
            <div
              role="status"
              data-testid="login-backend-warning"
              className={cn(
                "mt-5 flex items-start gap-2.5 rounded-lg border p-3 text-xs",
                SEMANTIC_STYLES.amber.bg,
                SEMANTIC_STYLES.amber.border,
                SEMANTIC_STYLES.amber.text
              )}
            >
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
              <div>
                暂未检测到后端 API 响应，提交前请确认 APIS 中心端已启动。
              </div>
            </div>
          )}

          {/* 429 Rate Limit Banner */}
          {retryCountdown > 0 && (
            <div
              role="alert"
              data-testid="login-rate-limit-banner"
              className={cn(
                "mt-5 flex items-start gap-2.5 rounded-lg border p-3 text-xs",
                SEMANTIC_STYLES.amber.bg,
                SEMANTIC_STYLES.amber.border,
                SEMANTIC_STYLES.amber.text
              )}
            >
              <Clock className="mt-0.5 h-4 w-4 shrink-0" />
              <div>
                触发登录频次保护，请等待{" "}
                <span className="font-mono font-bold">{retryCountdown}s</span>{" "}
                后再试。
              </div>
            </div>
          )}

          {/* Error Banner */}
          {formError && retryCountdown === 0 && (
            <div
              role="alert"
              data-testid="login-error-banner"
              className={cn(
                "mt-5 flex items-start gap-2.5 rounded-lg border p-3 text-xs",
                SEMANTIC_STYLES.rose.bg,
                SEMANTIC_STYLES.rose.border,
                SEMANTIC_STYLES.rose.text
              )}
            >
              <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
              <span>{formError}</span>
            </div>
          )}

          {/* Form */}
          <form onSubmit={(e) => void handleSubmit(e)} className="mt-6 space-y-4">
            <div className="space-y-1.5">
              <label
                htmlFor="apis-admin-password"
                className="flex items-center justify-between text-xs font-medium text-foreground"
              >
                <span>{isSetupMode ? "设置管理员密码" : "管理员密码"}</span>
                <span className="font-mono text-[11px] text-muted-foreground">
                  account: admin
                </span>
              </label>

              <div className="relative flex items-center">
                <Lock
                  className="pointer-events-none absolute left-3 h-4 w-4 text-muted-foreground"
                  aria-hidden="true"
                />
                <input
                  id="apis-admin-password"
                  name="password"
                  type={showPassword ? "text" : "password"}
                  autoComplete={
                    isSetupMode ? "new-password" : "current-password"
                  }
                  autoFocus
                  value={password}
                  onChange={(e) => {
                    setPassword(e.target.value);
                    if (formError) setFormError(null);
                  }}
                  placeholder={
                    isSetupMode
                      ? "请输入至少 8 位高强度密码"
                      : "请输入管理员密码"
                  }
                  disabled={loading}
                  data-testid="login-password-input"
                  className="min-h-[44px] w-full rounded-lg border border-input bg-background pl-10 pr-12 font-mono text-sm text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:border-ring focus:outline-none focus:ring-2 focus:ring-ring/40 disabled:cursor-not-allowed disabled:opacity-60"
                />
                <button
                  type="button"
                  onClick={() => setShowPassword((prev) => !prev)}
                  data-testid="toggle-password-visibility"
                  aria-label={showPassword ? "隐藏密码" : "显示密码"}
                  className="absolute right-0 inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-r-lg text-muted-foreground transition-colors hover:text-foreground"
                >
                  {showPassword ? (
                    <EyeOff className="h-4 w-4" />
                  ) : (
                    <Eye className="h-4 w-4" />
                  )}
                </button>
              </div>
            </div>

            {isSetupMode && (
              <div className="space-y-1.5">
                <label
                  htmlFor="apis-confirm-password"
                  className="block text-xs font-medium text-foreground"
                >
                  确认管理员密码
                </label>
                <div className="relative flex items-center">
                  <KeyRound
                    className="pointer-events-none absolute left-3 h-4 w-4 text-muted-foreground"
                    aria-hidden="true"
                  />
                  <input
                    id="apis-confirm-password"
                    name="confirmPassword"
                    type={showConfirmPassword ? "text" : "password"}
                    autoComplete="new-password"
                    value={confirmPassword}
                    onChange={(e) => {
                      setConfirmPassword(e.target.value);
                      if (formError) setFormError(null);
                    }}
                    placeholder="请再次输入管理员密码"
                    disabled={loading}
                    data-testid="setup-confirm-password-input"
                    className="min-h-[44px] w-full rounded-lg border border-input bg-background pl-10 pr-12 font-mono text-sm text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:border-ring focus:outline-none focus:ring-2 focus:ring-ring/40 disabled:cursor-not-allowed disabled:opacity-60"
                  />
                  <button
                    type="button"
                    onClick={() => setShowConfirmPassword((prev) => !prev)}
                    aria-label={
                      showConfirmPassword ? "隐藏确认密码" : "显示确认密码"
                    }
                    className="absolute right-0 inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-r-lg text-muted-foreground transition-colors hover:text-foreground"
                  >
                    {showConfirmPassword ? (
                      <EyeOff className="h-4 w-4" />
                    ) : (
                      <Eye className="h-4 w-4" />
                    )}
                  </button>
                </div>
              </div>
            )}

            <Button
              type="submit"
              disabled={loading || retryCountdown > 0}
              data-testid="login-submit-button"
              className="min-h-[44px] w-full text-sm font-semibold"
            >
              {loading ? (
                <>
                  <Loader2 className="h-4 w-4 animate-spin" />
                  <span>{isSetupMode ? "正在初始化..." : "正在验证..."}</span>
                </>
              ) : retryCountdown > 0 ? (
                <span>请等待 {retryCountdown}s 后重试</span>
              ) : isSetupMode ? (
                <span>初始化密码并进入工作台</span>
              ) : (
                <span>登录 APIS 控制台</span>
              )}
            </Button>
          </form>

          {/* Footer Security Hint */}
          <div className="mt-6 flex items-center justify-between border-t border-border pt-4 text-[11px] text-muted-foreground">
            <span className="font-mono">AST Guard · L1/L2/L3</span>
            <span>Cookie + JWT 安全会话</span>
          </div>
        </div>
      </main>
    </div>
  );
}
