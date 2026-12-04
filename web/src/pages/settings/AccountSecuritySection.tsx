import { useCallback, useEffect, useState } from "react";
import { useNavigate } from "react-router-dom";
import {
  CheckCircle2,
  Clock,
  Eye,
  EyeOff,
  KeyRound,
  Loader2,
  LogOut,
  ShieldCheck,
  UserCheck,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  api,
  APIError,
  setAuthToken,
  type AuthMeResponse,
} from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";
import { useAuthStore } from "@/stores/authStore";

function formatSessionExpiry(iso?: string | null): {
  formatted: string;
  remaining: string;
} {
  if (!iso) return { formatted: "会话有效（未返回过期时间）", remaining: "" };
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) {
    return { formatted: iso, remaining: "" };
  }
  const pad = (n: number) => String(n).padStart(2, "0");
  const formatted = `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(
    date.getDate()
  )} ${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(
    date.getSeconds()
  )}`;
  const diffMs = date.getTime() - Date.now();
  if (diffMs <= 0) {
    return { formatted, remaining: "已过期" };
  }
  const totalMins = Math.floor(diffMs / 60_000);
  const hours = Math.floor(totalMins / 60);
  const mins = totalMins % 60;
  const remaining =
    hours > 0 ? `剩余约 ${hours} 小时 ${mins} 分钟` : `剩余约 ${mins} 分钟`;
  return { formatted, remaining };
}

interface PasswordErrors {
  current?: string;
  next?: string;
  confirm?: string;
}

export function AccountSecuritySection() {
  const navigate = useNavigate();
  const storeUsername = useAuthStore((s) => s.username);
  const storeExpiresAt = useAuthStore((s) => s.expiresAt);

  const [sessionInfo, setSessionInfo] = useState<AuthMeResponse | null>(null);
  const [loadingMe, setLoadingMe] = useState(true);
  const [meError, setMeError] = useState<string | null>(null);
  const [loggingOut, setLoggingOut] = useState(false);

  // Change password form state
  const [currentPassword, setCurrentPassword] = useState("");
  const [newPassword, setNewPassword] = useState("");
  const [confirmPassword, setConfirmPassword] = useState("");
  const [showCurrent, setShowCurrent] = useState(false);
  const [showNew, setShowNew] = useState(false);
  const [showConfirm, setShowConfirm] = useState(false);

  const [fieldErrors, setFieldErrors] = useState<PasswordErrors>({});
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState<string | null>(null);
  const [submitSuccess, setSubmitSuccess] = useState<string | null>(null);

  const loadSessionMe = useCallback(async (signal?: AbortSignal) => {
    setLoadingMe(true);
    setMeError(null);
    try {
      const res = await api.auth.me(signal);
      setSessionInfo(res);
    } catch (err) {
      if (err instanceof DOMException && err.name === "AbortError") {
        return;
      }
      setMeError(
        err instanceof APIError ? err.message : "获取当前登录会话信息失败"
      );
    } finally {
      if (!signal?.aborted) {
        setLoadingMe(false);
      }
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    void loadSessionMe(controller.signal);
    return () => controller.abort();
  }, [loadSessionMe]);

  const handleLogout = async () => {
    setLoggingOut(true);
    try {
      await useAuthStore.getState().logout();
      navigate("/login", { replace: true });
    } finally {
      setLoggingOut(false);
    }
  };

  const validatePasswordForm = (): boolean => {
    const errs: PasswordErrors = {};
    if (!currentPassword) {
      errs.current = "请输入当前管理员密码";
    }
    if (!newPassword) {
      errs.next = "请输入新密码";
    } else if (Array.from(newPassword).length < 8) {
      errs.next = "新密码长度至少为 8 位字符";
    } else if (Array.from(newPassword).length > 256) {
      errs.next = "新密码长度不能超过 256 位字符";
    } else if (currentPassword && newPassword === currentPassword) {
      errs.next = "新密码不能与当前密码相同";
    }
    if (!confirmPassword) {
      errs.confirm = "请再次输入以确认新密码";
    } else if (confirmPassword !== newPassword) {
      errs.confirm = "两次输入的新密码不一致";
    }
    setFieldErrors(errs);
    return Object.keys(errs).length === 0;
  };

  const handleChangePassword = async (e: React.FormEvent) => {
    e.preventDefault();
    setSubmitError(null);
    setSubmitSuccess(null);

    if (!validatePasswordForm()) return;

    setSubmitting(true);
    try {
      const res = await api.auth.changePassword({
        current_password: currentPassword,
        new_password: newPassword,
      });
      if (res?.token) {
        setAuthToken(res.token);
      }
      setCurrentPassword("");
      setNewPassword("");
      setConfirmPassword("");
      setShowCurrent(false);
      setShowNew(false);
      setShowConfirm(false);
      setFieldErrors({});
      setSubmitSuccess(
        "管理员密码已成功修改，当前会话凭证已自动轮换，其余历史会话均已失效。"
      );
      void loadSessionMe();
    } catch (err) {
      setSubmitError(
        err instanceof APIError
          ? err.message
          : "修改管理员密码失败，请检查当前密码是否正确"
      );
    } finally {
      setSubmitting(false);
    }
  };

  const resolvedUsername = sessionInfo?.username || storeUsername || "admin";
  const resolvedExpiry = sessionInfo?.expires_at || storeExpiresAt || null;
  const expiryDisplay = formatSessionExpiry(resolvedExpiry);

  return (
    <div data-testid="settings-section-account" className="space-y-6">
      {/* Header */}
      <div className="border-b border-border pb-4">
        <h2 className="text-lg font-semibold text-foreground">账号与安全</h2>
        <p className="mt-1 text-xs text-muted-foreground">
          查看当前管理员认证会话状态、随时登出，或轮换管理员登录密码
        </p>
      </div>

      {/* Current Session Info Card */}
      <section
        aria-label="当前登录会话"
        data-testid="account-session-card"
        className="rounded-xl border border-border bg-background/60 p-4"
      >
        <div className="flex flex-col gap-4 sm:flex-row sm:items-center sm:justify-between">
          <div className="space-y-2">
            <div className="flex flex-wrap items-center gap-2">
              <UserCheck className="h-4 w-4 text-primary" />
              <h3 className="text-sm font-semibold text-foreground">
                当前登录会话
              </h3>
              <span
                className={cn(
                  "inline-flex items-center gap-1 rounded-md px-2 py-0.5 text-[11px] font-medium",
                  SEMANTIC_STYLES.emerald.badge
                )}
              >
                <ShieldCheck className="h-3 w-3" />
                {sessionInfo?.authenticated !== false ? "已认证" : "未认证"}
              </span>
            </div>

            {loadingMe ? (
              <div className="flex items-center gap-2 text-xs text-muted-foreground">
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
                <span>正在同步会话信息...</span>
              </div>
            ) : (
              <div className="space-y-1 text-xs text-muted-foreground">
                <div>
                  当前账号：
                  <strong className="font-mono text-foreground">
                    {resolvedUsername}
                  </strong>
                </div>
                <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                  <Clock className="h-3.5 w-3.5 shrink-0" />
                  <span>会话到期：</span>
                  <span className="font-mono text-foreground">
                    {expiryDisplay.formatted}
                  </span>
                  {expiryDisplay.remaining && (
                    <span className="rounded bg-muted px-1.5 py-0.5 text-[11px]">
                      {expiryDisplay.remaining}
                    </span>
                  )}
                </div>
              </div>
            )}

            {meError && (
              <p className="text-xs text-amber-400">
                提示：{meError}（已展示本地会话快照）
              </p>
            )}
          </div>

          <Button
            type="button"
            variant="destructive"
            onClick={() => void handleLogout()}
            disabled={loggingOut}
            data-testid="account-logout-btn"
            className="min-h-[44px] w-full gap-2 sm:w-auto md:min-h-[38px]"
          >
            {loggingOut ? (
              <Loader2 className="h-4 w-4 animate-spin" />
            ) : (
              <LogOut className="h-4 w-4" />
            )}
            <span>退出登录</span>
          </Button>
        </div>
      </section>

      {/* Change Admin Password Form */}
      <section
        aria-label="修改管理员密码"
        className="rounded-xl border border-border bg-background/60 p-4 sm:p-5"
      >
        <div className="mb-4 flex items-center gap-2">
          <KeyRound className="h-4 w-4 text-primary" />
          <div>
            <h3 className="text-sm font-semibold text-foreground">
              修改管理员登录密码
            </h3>
            <p className="text-xs text-muted-foreground">
              修改后将立即递增 Token 版本号，强制使其他设备上的旧登录态失效
            </p>
          </div>
        </div>

        <form
          onSubmit={(e) => void handleChangePassword(e)}
          className="max-w-lg space-y-4"
          noValidate
        >
          {submitError && (
            <div
              role="alert"
              data-testid="password-change-error"
              className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300"
            >
              <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
              <span>{submitError}</span>
            </div>
          )}

          {submitSuccess && (
            <div
              role="status"
              data-testid="password-change-success"
              className="flex items-start gap-2 rounded-lg border border-emerald-500/40 bg-emerald-500/10 px-3.5 py-2.5 text-xs text-emerald-700 dark:text-emerald-300"
            >
              <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0" />
              <span>{submitSuccess}</span>
            </div>
          )}

          {/* Current Password */}
          <div className="space-y-1.5">
            <label
              htmlFor="pwd-current"
              className="block text-xs font-medium text-foreground"
            >
              当前密码 <span className="text-rose-400">*</span>
            </label>
            <div className="relative">
              <input
                id="pwd-current"
                type={showCurrent ? "text" : "password"}
                value={currentPassword}
                onChange={(e) => {
                  setCurrentPassword(e.target.value);
                  if (fieldErrors.current)
                    setFieldErrors((p) => ({ ...p, current: undefined }));
                }}
                autoComplete="current-password"
                placeholder="请输入当前管理员密码"
                data-testid="pwd-input-current"
                className={cn(
                  "h-11 w-full rounded-lg border bg-background pl-3 pr-11 text-sm text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9 md:text-xs",
                  fieldErrors.current ? "border-rose-500" : "border-input"
                )}
              />
              <button
                type="button"
                onClick={() => setShowCurrent((v) => !v)}
                aria-label={showCurrent ? "隐藏当前密码" : "显示当前密码"}
                className="absolute right-0 top-1/2 inline-flex h-11 w-11 -translate-y-1/2 items-center justify-center rounded-md text-muted-foreground hover:bg-accent hover:text-foreground md:right-1 md:h-7 md:w-7"
              >
                {showCurrent ? (
                  <EyeOff className="h-4 w-4" />
                ) : (
                  <Eye className="h-4 w-4" />
                )}
              </button>
            </div>
            {fieldErrors.current && (
              <p className="text-xs text-rose-400">{fieldErrors.current}</p>
            )}
          </div>

          {/* New Password */}
          <div className="space-y-1.5">
            <label
              htmlFor="pwd-new"
              className="block text-xs font-medium text-foreground"
            >
              新密码（至少 8 位字符）<span className="text-rose-400">*</span>
            </label>
            <div className="relative">
              <input
                id="pwd-new"
                type={showNew ? "text" : "password"}
                value={newPassword}
                onChange={(e) => {
                  setNewPassword(e.target.value);
                  if (fieldErrors.next)
                    setFieldErrors((p) => ({ ...p, next: undefined }));
                }}
                autoComplete="new-password"
                placeholder="请输入不少于 8 位的新密码"
                data-testid="pwd-input-new"
                className={cn(
                  "h-11 w-full rounded-lg border bg-background pl-3 pr-11 text-sm text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9 md:text-xs",
                  fieldErrors.next ? "border-rose-500" : "border-input"
                )}
              />
              <button
                type="button"
                onClick={() => setShowNew((v) => !v)}
                aria-label={showNew ? "隐藏新密码" : "显示新密码"}
                className="absolute right-0 top-1/2 inline-flex h-11 w-11 -translate-y-1/2 items-center justify-center rounded-md text-muted-foreground hover:bg-accent hover:text-foreground md:right-1 md:h-7 md:w-7"
              >
                {showNew ? (
                  <EyeOff className="h-4 w-4" />
                ) : (
                  <Eye className="h-4 w-4" />
                )}
              </button>
            </div>
            {fieldErrors.next && (
              <p className="text-xs text-rose-400">{fieldErrors.next}</p>
            )}
          </div>

          {/* Confirm New Password */}
          <div className="space-y-1.5">
            <label
              htmlFor="pwd-confirm"
              className="block text-xs font-medium text-foreground"
            >
              确认新密码 <span className="text-rose-400">*</span>
            </label>
            <div className="relative">
              <input
                id="pwd-confirm"
                type={showConfirm ? "text" : "password"}
                value={confirmPassword}
                onChange={(e) => {
                  setConfirmPassword(e.target.value);
                  if (fieldErrors.confirm)
                    setFieldErrors((p) => ({ ...p, confirm: undefined }));
                }}
                autoComplete="new-password"
                placeholder="请再次输入新密码"
                data-testid="pwd-input-confirm"
                className={cn(
                  "h-11 w-full rounded-lg border bg-background pl-3 pr-11 text-sm text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9 md:text-xs",
                  fieldErrors.confirm ? "border-rose-500" : "border-input"
                )}
              />
              <button
                type="button"
                onClick={() => setShowConfirm((v) => !v)}
                aria-label={showConfirm ? "隐藏确认密码" : "显示确认密码"}
                className="absolute right-0 top-1/2 inline-flex h-11 w-11 -translate-y-1/2 items-center justify-center rounded-md text-muted-foreground hover:bg-accent hover:text-foreground md:right-1 md:h-7 md:w-7"
              >
                {showConfirm ? (
                  <EyeOff className="h-4 w-4" />
                ) : (
                  <Eye className="h-4 w-4" />
                )}
              </button>
            </div>
            {fieldErrors.confirm && (
              <p className="text-xs text-rose-400">{fieldErrors.confirm}</p>
            )}
          </div>

          <div className="pt-1">
            <Button
              type="submit"
              disabled={submitting}
              data-testid="pwd-submit-btn"
              className="min-h-[44px] w-full gap-2 sm:w-auto md:min-h-[38px]"
            >
              {submitting && <Loader2 className="h-4 w-4 animate-spin" />}
              <span>更新管理员密码</span>
            </Button>
          </div>
        </form>
      </section>
    </div>
  );
}
