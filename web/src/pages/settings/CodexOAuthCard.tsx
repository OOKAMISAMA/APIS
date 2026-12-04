import { useEffect, useState } from "react";
import {
  Check,
  CheckCircle2,
  Copy,
  ExternalLink,
  KeyRound,
  Loader2,
  LogOut,
  RefreshCw,
  ShieldCheck,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  APIError,
  type CodexOAuthExchangeResponse,
  type OAuthStatus,
} from "@/lib/api";
import { cn } from "@/lib/utils";
import {
  formatOAuthExpiry,
  getOAuthStatusMeta,
} from "./providerMeta";
import {
  exchangeCodexOAuth,
  revokeProviderOAuth,
  startCodexOAuth,
} from "./settingsApi";

export interface CodexOAuthState {
  connected: boolean;
  accountMasked: string;
  expiresAt: string | null;
  status: OAuthStatus;
  pendingOAuthId: string | null;
  /** True when the connected state belongs to a persisted provider row (not a draft pending_oauth_id). */
  isPersisted: boolean;
}

interface CodexOAuthCardProps {
  /** Only passed when updating an already-persisted Codex provider in-place. */
  persistedProviderId?: string;
  state: CodexOAuthState;
  onChange: (next: CodexOAuthState) => void;
  /** Optional callback to inform list view that persisted OAuth state changed on server. */
  onPersistedOAuthChanged?: () => void;
  disabled?: boolean;
}

export function CodexOAuthCard({
  persistedProviderId,
  state,
  onChange,
  onPersistedOAuthChanged,
  disabled = false,
}: CodexOAuthCardProps) {
  const [flowId, setFlowId] = useState<string | null>(null);
  const [authorizeUrl, setAuthorizeUrl] = useState<string | null>(null);
  const [flowExpiresAt, setFlowExpiresAt] = useState<string | null>(null);
  const [callbackInput, setCallbackInput] = useState("");
  const [reauthorizing, setReauthorizing] = useState(false);

  const [starting, setStarting] = useState(false);
  const [exchanging, setExchanging] = useState(false);
  const [revoking, setRevoking] = useState(false);
  const [copied, setCopied] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // Immediately clear sensitive ephemeral flow state on unmount.
  useEffect(() => {
    return () => {
      setFlowId(null);
      setAuthorizeUrl(null);
      setFlowExpiresAt(null);
      setCallbackInput("");
    };
  }, []);

  const clearFlowMemory = () => {
    setFlowId(null);
    setAuthorizeUrl(null);
    setFlowExpiresAt(null);
    setCallbackInput("");
    setCopied(false);
  };

  const handleStartFlow = async () => {
    setStarting(true);
    setError(null);
    setCopied(false);
    try {
      const res = await startCodexOAuth(persistedProviderId);
      setFlowId(res.flow_id);
      setAuthorizeUrl(res.authorize_url);
      setFlowExpiresAt(res.expires_at);
      setCallbackInput("");
    } catch (err) {
      setError(
        err instanceof APIError
          ? err.message
          : "初始化 ChatGPT OAuth 授权流程失败，请稍后重试"
      );
    } finally {
      setStarting(false);
    }
  };

  const handleCopyUrl = async () => {
    if (!authorizeUrl) return;
    try {
      await navigator.clipboard.writeText(authorizeUrl);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 2000);
    } catch {
      setError("复制链接失败，请点击「在新标签页打开授权页」或手动复制");
    }
  };

  const handleExchange = async () => {
    if (!flowId) {
      setError("请先点击「发起 ChatGPT OAuth 登录」获取授权链接");
      return;
    }
    const trimmed = callbackInput.trim();
    if (!trimmed) {
      setError("请粘贴浏览器地址栏中的完整回调 URL（或 code#state）");
      return;
    }

    setExchanging(true);
    setError(null);
    try {
      const res: CodexOAuthExchangeResponse = await exchangeCodexOAuth({
        flow_id: flowId,
        callback_input: trimmed,
      });
      // Immediately clear callback input & flow_id from React memory after exchange.
      clearFlowMemory();
      setReauthorizing(false);

      const isPersistedBind = Boolean(res.provider_id && !res.pending_oauth_id);
      onChange({
        connected: res.oauth_connected,
        accountMasked: res.oauth_account_masked,
        expiresAt: res.oauth_expires_at || null,
        status: res.oauth_status || "valid",
        pendingOAuthId: res.pending_oauth_id || null,
        isPersisted: isPersistedBind,
      });

      if (isPersistedBind) {
        onPersistedOAuthChanged?.();
      }
    } catch (err) {
      setError(
        err instanceof APIError
          ? err.message
          : "授权回调校验或换取令牌失败，请重新发起授权"
      );
    } finally {
      setExchanging(false);
    }
  };

  const handleDisconnect = async () => {
    setError(null);
    if (state.isPersisted && persistedProviderId) {
      setRevoking(true);
      try {
        await revokeProviderOAuth(persistedProviderId);
        clearFlowMemory();
        setReauthorizing(false);
        onChange({
          connected: false,
          accountMasked: "",
          expiresAt: null,
          status: "disconnected",
          pendingOAuthId: null,
          isPersisted: false,
        });
        onPersistedOAuthChanged?.();
      } catch (err) {
        setError(
          err instanceof APIError ? err.message : "断开 OAuth 授权失败"
        );
      } finally {
        setRevoking(false);
      }
      return;
    }

    // Draft pending_oauth_id mode: clear directly in memory.
    clearFlowMemory();
    setReauthorizing(false);
    onChange({
      connected: false,
      accountMasked: "",
      expiresAt: null,
      status: "disconnected",
      pendingOAuthId: null,
      isPersisted: false,
    });
  };

  const statusMeta = getOAuthStatusMeta(state.status);
  const showWizard = !state.connected || reauthorizing;

  return (
    <div
      data-testid="codex-oauth-card"
      className="space-y-3 rounded-xl border border-purple-500/30 bg-slate-900/50 p-3.5"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <KeyRound className="h-4 w-4 text-purple-400" />
          <span className="text-xs font-semibold text-foreground">
            ChatGPT OAuth 2.0 PKCE 授权
          </span>
        </div>
        <span
          data-testid="codex-oauth-status-badge"
          className={cn(
            "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[11px] font-medium",
            statusMeta.badgeClass
          )}
        >
          <span className={cn("h-1.5 w-1.5 rounded-full", statusMeta.dotClass)} />
          {statusMeta.label}
        </span>
      </div>

      {error && (
        <div
          role="alert"
          data-testid="codex-oauth-error"
          className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-700 dark:text-rose-300"
        >
          <XCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
          <span className="break-words">{error}</span>
        </div>
      )}

      {/* Connected Summary */}
      {state.connected && (
        <div
          data-testid="codex-oauth-connected-panel"
          className="space-y-2.5 rounded-lg border border-emerald-500/30 bg-emerald-500/5 p-3"
        >
          <div className="flex items-start gap-2 text-xs text-emerald-700 dark:text-emerald-300">
            <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0 text-emerald-600 dark:text-emerald-400" />
            <div className="min-w-0 space-y-1">
              <div className="font-medium text-foreground">
                已绑定 ChatGPT 账号{" "}
                <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-emerald-700 dark:text-emerald-300">
                  {state.accountMasked || "acct_***"}
                </code>
              </div>
              <div className="font-mono text-[11px] text-muted-foreground">
                令牌过期时间：{formatOAuthExpiry(state.expiresAt)}
              </div>
              {state.pendingOAuthId && (
                <div className="text-[11px] text-blue-700 dark:text-blue-300">
                  临时草稿授权已就绪（仅驻留服务端加密内存），可多次点击底部「测试连通性与 Tool Calling」验证后再保存配置。
                </div>
              )}
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-2 pt-1">
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={disabled || revoking}
              onClick={() => {
                setReauthorizing((v) => !v);
                setError(null);
              }}
              data-testid="codex-oauth-reauth-btn"
              className="min-h-[44px] gap-1.5 text-xs md:min-h-[34px]"
            >
              <RefreshCw className="h-3.5 w-3.5" />
              <span>{reauthorizing ? "收起重新授权" : "重新授权"}</span>
            </Button>

            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={disabled || revoking}
              onClick={() => void handleDisconnect()}
              data-testid="codex-oauth-disconnect-btn"
              className="min-h-[44px] gap-1.5 border-rose-500/40 text-xs text-rose-700 hover:bg-rose-500/10 hover:text-rose-800 dark:text-rose-300 dark:hover:text-rose-200 md:min-h-[34px]"
            >
              {revoking ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <LogOut className="h-3.5 w-3.5" />
              )}
              <span>断开授权</span>
            </Button>
          </div>
        </div>
      )}

      {/* Two-step PKCE Wizard */}
      {showWizard && (
        <div className="space-y-3">
          {/* Step 1 */}
          <div className="space-y-2 rounded-lg border border-border/80 bg-background/60 p-3">
            <div className="flex items-center justify-between gap-2">
              <div className="text-xs font-medium text-foreground">
                <span className="mr-1.5 inline-flex h-5 w-5 items-center justify-center rounded-full bg-blue-500/20 font-mono text-[11px] text-blue-700 dark:text-blue-300">
                  1
                </span>
                发起授权并在浏览器登录 ChatGPT
              </div>
              {flowExpiresAt && (
                <span className="font-mono text-[10px] text-muted-foreground">
                  会话有效至 {formatOAuthExpiry(flowExpiresAt)}
                </span>
              )}
            </div>

            <div className="flex flex-wrap items-center gap-2">
              <Button
                type="button"
                variant={authorizeUrl ? "outline" : "default"}
                disabled={disabled || starting}
                onClick={() => void handleStartFlow()}
                data-testid="codex-oauth-start-btn"
                className="min-h-[44px] gap-1.5 text-xs md:min-h-[36px]"
              >
                {starting ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                ) : (
                  <KeyRound className="h-3.5 w-3.5" />
                )}
                <span>
                  {authorizeUrl
                    ? "重新生成授权链接"
                    : "发起 ChatGPT OAuth 登录"}
                </span>
              </Button>

              {authorizeUrl && (
                <>
                  <a
                    href={authorizeUrl}
                    target="_blank"
                    rel="noopener noreferrer"
                    data-testid="codex-oauth-open-link"
                    className="inline-flex min-h-[44px] items-center justify-center gap-1.5 rounded-md bg-blue-600 px-3 text-xs font-medium text-white transition-colors hover:bg-blue-500 md:min-h-[36px]"
                  >
                    <ExternalLink className="h-3.5 w-3.5" />
                    <span>在新标签页打开授权页</span>
                  </a>

                  <Button
                    type="button"
                    variant="outline"
                    onClick={() => void handleCopyUrl()}
                    data-testid="codex-oauth-copy-btn"
                    className="min-h-[44px] gap-1.5 text-xs md:min-h-[36px]"
                  >
                    {copied ? (
                      <Check className="h-3.5 w-3.5 text-emerald-400" />
                    ) : (
                      <Copy className="h-3.5 w-3.5" />
                    )}
                    <span>{copied ? "已复制授权链接" : "一键复制授权链接"}</span>
                  </Button>
                </>
              )}
            </div>

            <p className="text-[11px] leading-relaxed text-muted-foreground">
              完成登录后浏览器跳转到{" "}
              <code className="rounded bg-muted px-1 py-0.5 font-mono text-foreground">
                localhost:1455
              </code>{" "}
              出现无法访问属正常现象，请直接复制地址栏完整 URL 并粘贴至下方。
            </p>
          </div>

          {/* Step 2 */}
          <div className="space-y-2 rounded-lg border border-border/80 bg-background/60 p-3">
            <label
              htmlFor="codex-callback-input"
              className="block text-xs font-medium text-foreground"
            >
              <span className="mr-1.5 inline-flex h-5 w-5 items-center justify-center rounded-full bg-blue-500/20 font-mono text-[11px] text-blue-700 dark:text-blue-300">
                2
              </span>
              粘贴回调 URL（或 <code className="font-mono">code#state</code>）
            </label>

            <div className="flex flex-col gap-2 sm:flex-row">
              <input
                id="codex-callback-input"
                type="text"
                value={callbackInput}
                disabled={disabled || exchanging || !flowId}
                onChange={(e) => {
                  setCallbackInput(e.target.value);
                  if (error) setError(null);
                }}
                autoComplete="off"
                spellCheck={false}
                placeholder={
                  flowId
                    ? "http://localhost:1455/auth/callback?code=...&state=..."
                    : "请先完成第 1 步获取授权链接"
                }
                data-testid="codex-oauth-callback-input"
                className="min-h-[44px] flex-1 rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring disabled:opacity-60 md:min-h-[36px]"
              />

              <Button
                type="button"
                disabled={
                  disabled || exchanging || !flowId || !callbackInput.trim()
                }
                onClick={() => void handleExchange()}
                data-testid="codex-oauth-exchange-btn"
                className="min-h-[44px] shrink-0 gap-1.5 text-xs md:min-h-[36px]"
              >
                {exchanging ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                ) : (
                  <ShieldCheck className="h-3.5 w-3.5" />
                )}
                <span>{exchanging ? "绑定中..." : "完成授权绑定"}</span>
              </Button>
            </div>

            <p className="flex items-center gap-1.5 text-[11px] text-muted-foreground">
              <ShieldCheck className="h-3.5 w-3.5 shrink-0 text-emerald-400" />
              <span>
                PKCE verifier 与 OAuth Token 仅在服务端内存及 AES-256-GCM 数据库中处理，绝不落盘至浏览器本地存储。
              </span>
            </p>
          </div>
        </div>
      )}
    </div>
  );
}
