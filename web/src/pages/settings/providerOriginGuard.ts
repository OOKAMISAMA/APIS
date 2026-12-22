import type { AuthType } from "@/lib/api";

export interface CrossOriginCredentialGuardInput {
  isEditing: boolean;
  savedBaseUrl?: string;
  draftBaseUrl: string;
  savedApiKeySet?: boolean;
  savedOAuthConnected?: boolean;
  effectiveAuthType: AuthType;
  draftApiKey: string;
  clearApiKey: boolean;
  pendingOAuthId?: string | null;
}

export interface CrossOriginCredentialGuardResult {
  isCrossOriginEdit: boolean;
  requiresNewApiKey: boolean;
  requiresNewOAuth: boolean;
  saveBlocked: boolean;
  blockReason: string | null;
}

function isValidHttpURL(raw: string): boolean {
  const trimmed = raw.trim();
  if (!trimmed) return false;
  try {
    const parsed = new URL(trimmed);
    return parsed.protocol === "http:" || parsed.protocol === "https:";
  } catch {
    return false;
  }
}

function normalizeOrigin(raw: string): string | null {
  try {
    const parsed = new URL(raw.trim());
    if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
      return null;
    }
    const hostname = parsed.hostname.replace(/\.+$/, "").toLowerCase();
    const port =
      parsed.port || (parsed.protocol === "https:" ? "443" : "80");
    return `${parsed.protocol}//${hostname}:${port}`;
  } catch {
    return null;
  }
}

export function isSameOriginURL(a: string, b: string): boolean {
  const normA = normalizeOrigin(a);
  const normB = normalizeOrigin(b);
  return normA !== null && normB !== null && normA === normB;
}

/**
 * Computes whether an edit to an existing LLM provider's base_url crosses origin
 * boundaries (scheme / host / effective port) without supplying replacement
 * credentials. Mirrors the backend anti-exfiltration gate in PUT /settings/llm-providers/{id}.
 */
export function evaluateCrossOriginCredentialGuard(
  input: CrossOriginCredentialGuardInput
): CrossOriginCredentialGuardResult {
  const isCrossOriginEdit = Boolean(
    input.isEditing &&
      input.savedBaseUrl &&
      input.draftBaseUrl.trim() &&
      isValidHttpURL(input.draftBaseUrl) &&
      !isSameOriginURL(input.draftBaseUrl, input.savedBaseUrl)
  );

  const requiresNewApiKey = Boolean(
    isCrossOriginEdit &&
      input.savedApiKeySet &&
      input.effectiveAuthType === "api_key" &&
      !input.clearApiKey &&
      !input.draftApiKey.trim()
  );

  const requiresNewOAuth = Boolean(
    isCrossOriginEdit &&
      input.savedOAuthConnected &&
      input.effectiveAuthType === "oauth_codex" &&
      !(input.pendingOAuthId && input.pendingOAuthId.trim())
  );

  const saveBlocked = requiresNewApiKey || requiresNewOAuth;
  let blockReason: string | null = null;
  if (requiresNewApiKey) {
    blockReason =
      "已变更接口地址，保存更改、测试连接或拉取模型前请重新输入新 API Key（或清除密钥切换为无鉴权模式），防止旧密钥跨源泄露。";
  } else if (requiresNewOAuth) {
    blockReason =
      "已变更接口地址，保存更改或测试连接前需重新完成 OAuth 授权绑定，防止旧令牌跨源泄露。";
  }

  return {
    isCrossOriginEdit,
    requiresNewApiKey,
    requiresNewOAuth,
    saveBlocked,
    blockReason,
  };
}
