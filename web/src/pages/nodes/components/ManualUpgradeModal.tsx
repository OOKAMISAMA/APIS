import React, { useEffect, useMemo, useState } from "react";
import {
  AlertTriangle,
  Check,
  Copy,
  Terminal,
  X,
} from "lucide-react";
import { api, type SystemVersionResponse } from "@/lib/api";
import { Button } from "@/components/ui/button";
import {
  copyToClipboard,
  type ExtendedNodeDTO,
} from "@/pages/nodes/nodesApi";
import {
  buildManualUpgradeCommand,
  resolveDefaultAgentServerUrl,
  validateAgentServerUrl,
  type InstallArchOption,
} from "@/pages/nodes/installCommand";
import {
  classifyNodeVersion,
  formatSelfUpdateReason,
  formatVersionDisplay,
} from "@/pages/nodes/versionCompare";

interface ManualUpgradeModalProps {
  node: ExtendedNodeDTO | null;
  systemVersion: SystemVersionResponse | null;
  onClose: () => void;
}

export const ManualUpgradeModal: React.FC<ManualUpgradeModalProps> = ({
  node,
  systemVersion,
  onClose,
}) => {
  const [serverUrl, setServerUrl] = useState("");
  const [urlSource, setUrlSource] = useState<"saved" | "env" | "browser">("browser");
  const [arch, setArch] = useState<InstallArchOption>("auto");
  const [allowHttp, setAllowHttp] = useState(false);
  const [skipSigVerify, setSkipSigVerify] = useState(false);
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    if (!node) return undefined;
    const detectedArch = (node.arch ?? "").trim().toLowerCase();
    setArch(
      detectedArch === "amd64" || detectedArch === "arm64"
        ? detectedArch
        : "auto"
    );
    // SEC-15: Never auto-enable --skip-sig-verify when hosted releases are unsigned.
    // Default is strictly false; operator must explicitly opt into the high-risk bypass.
    setSkipSigVerify(false);
    setCopied(false);

    const browserOrigin =
      typeof window !== "undefined" ? window.location.origin : "";
    const initial = resolveDefaultAgentServerUrl({ browserOrigin });
    setServerUrl(initial.url);
    setUrlSource(initial.source);
    setAllowHttp(initial.url.startsWith("http://"));

    const controller = new AbortController();
    api.settings
      .get(controller.signal)
      .then((settings) => {
        if (controller.signal.aborted) return;
        const resolved = resolveDefaultAgentServerUrl({
          savedDefault: settings.agent_server_url,
          envDefault: settings.env_default_agent_server_url,
          browserOrigin,
        });
        setServerUrl(resolved.url);
        setUrlSource(resolved.source);
        setAllowHttp(resolved.url.startsWith("http://"));
      })
      .catch(() => {
        // Fallback to browser origin already applied above.
      });

    return () => controller.abort();
  }, [node, systemVersion]);

  useEffect(() => {
    if (!node) return undefined;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [node, onClose]);

  const urlCheck = useMemo(() => validateAgentServerUrl(serverUrl), [serverUrl]);
  const isHttp = urlCheck.ok && urlCheck.value?.scheme === "http";

  const commandResult = useMemo(() => {
    if (!node) return null;
    return buildManualUpgradeCommand({
      serverUrl,
      arch,
      allowHttp: allowHttp || isHttp,
      skipSigVerify,
    });
  }, [node, serverUrl, arch, allowHttp, isHttp, skipSigVerify]);

  if (!node) return null;

  const cmp = classifyNodeVersion(
    node,
    systemVersion?.agent_releases,
    systemVersion?.server.version
  );

  const reasonText =
    node.self_update && !node.self_update.supported
      ? formatSelfUpdateReason(node.self_update.reason)
      : cmp.detail;

  const handleCopy = async () => {
    if (!commandResult?.ok) return;
    const ok = await copyToClipboard(commandResult.command);
    if (ok) {
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1800);
    }
  };

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-4"
      role="dialog"
      aria-modal="true"
      aria-label={`手动原地升级指引: ${node.name}`}
      data-testid="manual-upgrade-modal"
    >
      <div
        className="fixed inset-0 bg-slate-950/70 backdrop-blur-[2px]"
        onClick={onClose}
      />

      <div className="relative z-10 flex max-h-[90vh] w-full max-w-2xl flex-col overflow-hidden rounded-2xl border border-border bg-card shadow-2xl">
        {/* Header */}
        <div className="flex items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
          <div className="min-w-0">
            <div className="flex items-center gap-2">
              <Terminal className="h-4 w-4 text-amber-500 shrink-0" />
              <h2 className="truncate text-sm font-bold text-foreground sm:text-base">
                手动原地升级指引（--upgrade-only）
              </h2>
            </div>
            <p className="mt-1 font-mono text-xs text-muted-foreground">
              目标节点：{node.name} ({formatVersionDisplay(node.agent_version)}
              {cmp.targetVersion ? ` → ${formatVersionDisplay(cmp.targetVersion)}` : ""})
            </p>
          </div>
          <button
            type="button"
            onClick={onClose}
            aria-label="关闭手动升级弹窗"
            className="inline-flex min-h-[44px] min-w-[44px] items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground sm:min-h-[32px] sm:min-w-[32px]"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* Body */}
        <div className="min-h-0 flex-1 space-y-4 overflow-y-auto p-4 sm:p-5">
          <div className="flex items-start gap-2.5 rounded-xl border border-amber-500/40 bg-amber-500/10 p-3 text-xs text-amber-700 dark:text-amber-300">
            <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
            <div className="space-y-1">
              <div className="font-semibold">为何需要使用手动原地升级</div>
              <p className="leading-relaxed">{reasonText}</p>
              <p className="text-[11px] opacity-90">
                <code>--upgrade-only</code> 模式不需要注册 Token，且严格保留现有{" "}
                <code>/etc/apis-agent/config.yaml</code>、节点凭证与非 root systemd 沙箱配置。
              </p>
            </div>
          </div>

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <label className="flex flex-col gap-1 sm:col-span-2">
              <span className="text-[11px] font-medium text-muted-foreground">
                Agent 接入地址（来源：
                {urlSource === "saved"
                  ? "系统设置"
                  : urlSource === "env"
                    ? "环境变量"
                    : "当前访问地址"}
                ）
              </span>
              <input
                type="text"
                value={serverUrl}
                onChange={(e) => setServerUrl(e.target.value)}
                data-testid="manual-upgrade-server-url"
                className="min-h-[44px] rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground focus:border-primary focus:outline-none sm:min-h-[36px]"
              />
            </label>

            <label className="flex flex-col gap-1">
              <span className="text-[11px] font-medium text-muted-foreground">
                目标架构
              </span>
              <select
                value={arch}
                onChange={(e) => setArch(e.target.value as InstallArchOption)}
                data-testid="manual-upgrade-arch"
                className="min-h-[44px] rounded-lg border border-input bg-background px-2.5 font-mono text-xs text-foreground focus:border-primary focus:outline-none sm:min-h-[36px]"
              >
                <option value="auto">自动检测</option>
                <option value="amd64">linux/amd64</option>
                <option value="arm64">linux/arm64</option>
              </select>
            </label>
          </div>

          {systemVersion?.agent_releases.ready && !systemVersion.agent_releases.signed && (
            <div
              data-testid="manual-upgrade-unsigned-warning"
              className="flex items-start gap-2.5 rounded-xl border border-rose-500/40 bg-rose-500/10 p-3 text-xs text-rose-700 dark:text-rose-300"
            >
              <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
              <div className="space-y-1">
                <div className="font-semibold">当前托管发布包缺少官方 Ed25519 签名（SHA256SUMS.sig）</div>
                <p className="leading-relaxed">
                  出于供应链安全保护，下方命令默认仍强制执行 Ed25519 验签，不会自动注入{" "}
                  <code>--skip-sig-verify</code>。建议先同步官方签名发布包或使用{" "}
                  <code>--signing-pubkey</code> 指定自有公钥；仅当确认信任当前私有构建时，才手动勾选下方高危选项。
                </p>
              </div>
            </div>
          )}

          <div className="flex flex-wrap items-center gap-4 text-xs text-muted-foreground">
            <label className="inline-flex cursor-pointer items-center gap-2">
              <input
                type="checkbox"
                checked={allowHttp || isHttp}
                onChange={(e) => setAllowHttp(e.target.checked)}
                className="h-4 w-4 rounded border-input accent-primary"
              />
              <span>允许 HTTP（--allow-http，仅限隔离内网）</span>
            </label>
            <label className="inline-flex cursor-pointer items-center gap-2 text-rose-600 dark:text-rose-300">
              <input
                type="checkbox"
                checked={skipSigVerify}
                onChange={(e) => setSkipSigVerify(e.target.checked)}
                data-testid="manual-upgrade-skip-sig-checkbox"
                className="h-4 w-4 rounded border-input accent-rose-600"
              />
              <span>高危确认：跳过离线 Ed25519 签名校验（--skip-sig-verify，仅限私有构建）</span>
            </label>
          </div>

          {/* Generated Command Block */}
          <div className="space-y-2">
            <div className="flex items-center justify-between gap-2">
              <span className="text-xs font-semibold text-foreground">
                在目标服务器 SSH 终端执行以下命令：
              </span>
              <Button
                type="button"
                size="sm"
                variant="outline"
                disabled={!commandResult?.ok}
                onClick={() => void handleCopy()}
                data-testid="manual-upgrade-copy-btn"
                className="min-h-[44px] gap-1.5 sm:min-h-[32px]"
              >
                {copied ? (
                  <>
                    <Check className="h-3.5 w-3.5 text-emerald-500" />
                    <span>已复制</span>
                  </>
                ) : (
                  <>
                    <Copy className="h-3.5 w-3.5" />
                    <span>一键复制</span>
                  </>
                )}
              </Button>
            </div>

            {commandResult?.ok ? (
              <div className="overflow-x-auto rounded-xl border border-slate-800 bg-slate-950 p-3.5 text-slate-100">
                <pre
                  data-testid="manual-upgrade-command-text"
                  className="whitespace-pre font-mono text-xs leading-relaxed"
                >
                  <code>{commandResult.command}</code>
                </pre>
              </div>
            ) : (
              <div className="rounded-xl border border-rose-500/40 bg-rose-500/10 p-3 text-xs text-rose-600 dark:text-rose-300">
                {commandResult?.error || "请先填写合法的 Agent 接入地址"}
              </div>
            )}
          </div>
        </div>

        {/* Footer */}
        <div className="flex justify-end border-t border-border px-4 py-3 sm:px-5">
          <Button
            type="button"
            variant="outline"
            onClick={onClose}
            className="min-h-[44px] sm:min-h-[36px]"
          >
            关闭
          </Button>
        </div>
      </div>
    </div>
  );
};
