const SAFE_RELEASE_TAG_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/;

export interface SyncTagValidationResult {
  valid: boolean;
  normalized: string;
  error?: string;
}

export interface APIErrorLike {
  status?: number;
  code?: string;
  message?: string;
}

export function validateSyncReleaseTag(raw: string): SyncTagValidationResult {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { valid: true, normalized: "" };
  }
  if (trimmed.includes("..") || !SAFE_RELEASE_TAG_RE.test(trimmed)) {
    return {
      valid: false,
      normalized: "",
      error:
        "Tag 格式非法：仅允许字母、数字及 . _ -（如 v1.4.0），禁止包含 /、..、?、# 或空白字符",
    };
  }
  return { valid: true, normalized: trimmed };
}

export function resolveDefaultSyncTargetLabel(serverVersion?: string): string {
  const clean = (serverVersion ?? "").trim();
  if (!clean || clean.toLowerCase() === "dev") {
    return "最新正式版 (Latest)";
  }
  const normalized = clean.replace(/^[vV](?=\d)/, "");
  return `v${normalized}`;
}

const SYNC_ERROR_MESSAGES: Record<string, string> = {
  online_release_sync_disabled:
    "已通过环境变量 APIS_DISABLE_ONLINE_RELEASE_SYNC 关闭在线同步",
  release_sync_in_progress: "已有同步任务正在执行，请等待当前同步完成后重试",
  invalid_release_tag:
    "发布版本 Tag 格式非法，请输入合法标签（如 v1.4.0）",
  release_not_found:
    "在目标 GitHub 仓库中未找到对应 Release，请核对版本 Tag 是否已发布",
  github_rate_limited:
    "GitHub API 触发访问限流，请稍后重试或配置环境变量 APIS_GITHUB_TOKEN 提升限额",
  github_auth_failed:
    "GitHub 鉴权失败，请检查中央端环境变量 APIS_GITHUB_TOKEN 配置",
  release_signature_invalid:
    "SHA256SUMS.sig 离线 Ed25519 验签失败，已中止同步并完整保留本地原有资产",
  release_checksum_mismatch:
    "文件 SHA-256 或体积校验不一致，已中止同步并完整保留本地原有资产",
  manifest_version_mismatch:
    "agent-manifest.json 版本号与目标 Release 标签不匹配，已中止同步",
  release_asset_missing:
    "目标 GitHub Release 缺少完整的官方签名发布资产（需含双架构二进制、agent-manifest.json、SHA256SUMS 与 SHA256SUMS.sig）",
  release_asset_too_large: "上游发布资产体积超出安全上限，已中止同步",
  downloads_dir_unwritable:
    "中央端下载目录不可写，请检查 APIS_DOWNLOADS_DIR（默认 ./data/downloads）挂载与写入权限",
  release_ssrf_blocked: "出站请求被 SSRF 安全策略阻断",
  release_host_not_allowed:
    "目标下载地址不在 GitHub 官方域名白名单内，已拦截",
  release_sync_timeout:
    "连接 GitHub Releases 超时，请检查中央端网络或配置 HTTPS_PROXY 后重试",
  release_sync_network_error:
    "连接 GitHub Releases 失败，请检查中央端网络连通性或配置 HTTPS_PROXY 后重试",
};

export function formatReleaseSyncError(err: unknown): string {
  if (err && typeof err === "object") {
    const apiErr = err as APIErrorLike;
    if (apiErr.code && apiErr.code in SYNC_ERROR_MESSAGES) {
      return apiErr.message || SYNC_ERROR_MESSAGES[apiErr.code];
    }
    if (apiErr.status === 409) {
      return SYNC_ERROR_MESSAGES.release_sync_in_progress;
    }
    if (apiErr.status === 429) {
      return SYNC_ERROR_MESSAGES.github_rate_limited;
    }
    if (apiErr.status === 403) {
      return apiErr.message || SYNC_ERROR_MESSAGES.online_release_sync_disabled;
    }
    if (typeof apiErr.message === "string" && apiErr.message.trim()) {
      return apiErr.message;
    }
  }
  return "从 GitHub Releases 同步失败，请稍后重试";
}
