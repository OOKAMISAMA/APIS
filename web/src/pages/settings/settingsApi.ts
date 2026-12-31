import {
  api,
  type CodexOAuthExchangeRequest,
  type CodexOAuthExchangeResponse,
  type CodexOAuthRevokeResponse,
  type CodexOAuthStartResponse,
  type CreateNotificationChannelRequest,
  type CreateServiceTokenRequest,
  type CreateServiceTokenResponse,
  type CreateSkillRequest,
  type DeleteNotificationChannelResponse,
  type DeleteSkillResponse,
  type ExportSkillResult,
  type FetchModelsRequest,
  type FetchModelsResponse,
  type ImportSkillRequest,
  type ListNotificationDeliveriesQuery,
  type ListSkillsQuery,
  type LLMConnectionTestResult,
  type NotificationChannelDTO,
  type NotificationChannelListResponse,
  type NotificationDeliveryListResponse,
  type NotificationDeliveryResult,
  type ProviderCatalogDTO,
  type RevokeServiceTokenResponse,
  type ServiceTokenListResponse,
  type SkillDTO,
  type SkillListResponse,
  type TestLLMConfigPayload,
  type UpdateNotificationChannelRequest,
  type UpdateSkillRequest,
} from "@/lib/api";
import type { RiskLevel } from "@/lib/semantics";

export type {
  AuthType,
  CodexOAuthExchangeRequest,
  CodexOAuthExchangeResponse,
  CodexOAuthRevokeResponse,
  CodexOAuthStartResponse,
  CreateLLMProviderRequest,
  CreateNotificationChannelRequest,
  CreateServiceTokenRequest,
  CreateServiceTokenResponse,
  CreateSkillRequest,
  DeleteNotificationChannelResponse,
  DeleteSkillResponse,
  ExportSkillResult,
  FetchModelsRequest,
  FetchModelsResponse,
  ImportSkillRequest,
  L2ApprovalPolicy,
  ListNotificationDeliveriesQuery,
  ListSkillsQuery,
  LLMProviderDTO,
  ModelSource,
  NotificationChannelDTO,
  NotificationChannelExtraConfig,
  NotificationChannelListResponse,
  NotificationChannelType,
  NotificationDeliveryDTO,
  NotificationDeliveryListResponse,
  NotificationDeliveryResult,
  NotificationDeliveryStatus,
  NotificationEventType,
  OAuthStatus,
  OpenCodeGoPrefixRuleDTO,
  ProviderCatalogDTO,
  ProviderExtraConfig,
  ProviderPresetDTO,
  ProviderType,
  ReasoningSummaryLevel,
  RecommendedModelDTO,
  RevokeServiceTokenResponse,
  ServiceTokenCapability,
  ServiceTokenDTO,
  ServiceTokenListResponse,
  ServiceTokenMaxRiskLevel,
  ServiceTokenStatus,
  SkillDTO,
  SkillListResponse,
  SkillSource,
  TestLLMConfigPayload,
  ThinkingLevel,
  UpdateLLMProviderRequest,
  UpdateNotificationChannelRequest,
  UpdateSkillRequest,
  WireAPI,
} from "@/lib/api";

// ============================================================================
// Guard Rule Metadata (aligned with internal/server/guard/types.go)
// ============================================================================

export interface RuleMeta {
  id: string;
  level: RiskLevel;
  command?: string;
  description: string;
  configurable: boolean;
}

export function normalizeRuleMetas(
  raw: unknown[] | undefined | null,
  fallbackLevel: RiskLevel
): RuleMeta[] {
  if (!Array.isArray(raw)) return [];
  const list: RuleMeta[] = [];
  for (const entry of raw) {
    if (!entry || typeof entry !== "object") continue;
    const obj = entry as Record<string, unknown>;
    const id = typeof obj.id === "string" ? obj.id : "";
    const command = typeof obj.command === "string" ? obj.command : "";
    const description =
      typeof obj.description === "string" ? obj.description : "";
    const rawLevel = typeof obj.level === "string" ? obj.level : fallbackLevel;
    const level: RiskLevel =
      rawLevel === "L1" || rawLevel === "L2" || rawLevel === "L3"
        ? rawLevel
        : fallbackLevel;
    const configurable =
      typeof obj.configurable === "boolean"
        ? obj.configurable
        : level === "L1";
    if (!id && !command) continue;
    list.push({
      id: id || `${level}_${command}`,
      level,
      command: command || undefined,
      description,
      configurable,
    });
  }
  return list;
}

// ============================================================================
// LLM Provider Presets, Model Discovery, OAuth & Raw Connection Test Helpers
// ============================================================================

export function getLLMProviderPresets(
  signal?: AbortSignal
): Promise<ProviderCatalogDTO> {
  return api.settings.getLLMProviderPresets(signal);
}

export function fetchLLMProviderModels(
  payload: FetchModelsRequest,
  signal?: AbortSignal
): Promise<FetchModelsResponse> {
  return api.settings.fetchLLMProviderModels(payload, signal);
}

export function startCodexOAuth(
  providerId?: string
): Promise<CodexOAuthStartResponse> {
  return api.settings.startCodexOAuth(providerId);
}

export function exchangeCodexOAuth(
  payload: CodexOAuthExchangeRequest
): Promise<CodexOAuthExchangeResponse> {
  return api.settings.exchangeCodexOAuth(payload);
}

export function refreshProviderOAuth(
  id: string
): Promise<CodexOAuthExchangeResponse> {
  return api.settings.refreshProviderOAuth(id);
}

export function revokeProviderOAuth(
  id: string
): Promise<CodexOAuthRevokeResponse> {
  return api.settings.revokeProviderOAuth(id);
}

export function testLLMProviderConfig(
  payload: TestLLMConfigPayload
): Promise<LLMConnectionTestResult> {
  return api.settings.testLLMProvider(payload);
}

export function isSameOriginBaseURL(rawA: string, rawB: string): boolean {
  try {
    const uA = new URL(rawA.trim());
    const uB = new URL(rawB.trim());
    const schemeA = uA.protocol.toLowerCase();
    const schemeB = uB.protocol.toLowerCase();
    if ((schemeA !== "http:" && schemeA !== "https:") || schemeA !== schemeB) {
      return false;
    }
    const hostA = uA.hostname.toLowerCase().replace(/\.+$/, "");
    const hostB = uB.hostname.toLowerCase().replace(/\.+$/, "");
    if (!hostA || hostA !== hostB) {
      return false;
    }
    const portA = uA.port || (schemeA === "https:" ? "443" : "80");
    const portB = uB.port || (schemeB === "https:" ? "443" : "80");
    return portA === portB;
  } catch {
    return false;
  }
}

// ============================================================================
// Client-Side Security Policy Custom Command Validation
// ============================================================================

const FORBIDDEN_CUSTOM_COMMANDS = new Set<string>([
  // Destructive & block device tools
  "rm",
  "dd",
  "mkfs",
  "fdisk",
  "sfdisk",
  "cfdisk",
  "gdisk",
  "parted",
  "wipefs",
  "blkdiscard",
  "shutdown",
  "reboot",
  "poweroff",
  "halt",
  "init",
  "telinit",
  "kill",
  "killall",
  "pkill",
  "chmod",
  "chown",
  // Generic file writers & downloaders
  "tee",
  "cp",
  "mv",
  "truncate",
  "shred",
  "wget",
  // Shells, interpreters, wrappers, relays
  "sh",
  "bash",
  "dash",
  "zsh",
  "ksh",
  "ash",
  "fish",
  "eval",
  "exec",
  "source",
  "sudo",
  "su",
  "doas",
  "pkexec",
  "env",
  "xargs",
  "find",
  "sed",
  "awk",
  "gawk",
  "mawk",
  "perl",
  "python",
  "python3",
  "ruby",
  "node",
  "nodejs",
  "php",
  "lua",
  "nc",
  "ncat",
  "netcat",
  "socat",
  "chroot",
  "nsenter",
  "unshare",
  "command",
  "builtin",
  "nohup",
  "timeout",
  "nice",
  "ionice",
  "stdbuf",
  "setsid",
  "busybox",
]);

const VALID_COMMAND_NAME_RE = /^[A-Za-z0-9_.:-]+$/;
const SHELL_OPERATOR_RE = /[\s;|&><$`/\\'"(){}*?!]/;

export function validateCustomWhitelistCommand(
  raw: string,
  existingCustom: string[],
  builtinCommands: Set<string>
): { ok: true; normalized: string } | { ok: false; error: string } {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { ok: false, error: "请输入要添加的命令名称" };
  }
  if (SHELL_OPERATOR_RE.test(trimmed)) {
    return {
      ok: false,
      error:
        "命令名不能包含空格、路径斜杠或 Shell 运算符（; | & > < $ ` 等），仅填写单个基础命令名",
    };
  }
  if (trimmed === "." || trimmed === ".." || !VALID_COMMAND_NAME_RE.test(trimmed)) {
    return {
      ok: false,
      error: "命令名仅允许包含字母、数字、下划线、连字符、冒号或点号",
    };
  }
  const lower = trimmed.toLowerCase();
  if (FORBIDDEN_CUSTOM_COMMANDS.has(lower) || lower.startsWith("mkfs.")) {
    return {
      ok: false,
      error: `高危、可写文件或可代理执行命令 "${trimmed}" 禁止加入 L1 只读白名单`,
    };
  }
  if (builtinCommands.has(trimmed)) {
    return {
      ok: false,
      error: `"${trimmed}" 已在系统预置 L1 只读规则中，请直接在上方标签中开启/关闭`,
    };
  }
  if (existingCustom.includes(trimmed)) {
    return { ok: false, error: `命令 "${trimmed}" 已存在于自定义白名单中` };
  }
  return { ok: true, normalized: trimmed };
}

export const DEFAULT_AI_MAX_STEPS = 50;
export const MIN_AI_MAX_STEPS = 5;
export const MAX_AI_MAX_STEPS = 200;

export const DEFAULT_NODE_OFFLINE_GRACE_SECONDS = 120;
export const MIN_NODE_OFFLINE_GRACE_SECONDS = 0;
export const MAX_NODE_OFFLINE_GRACE_SECONDS = 1800;

export function updateDefaultAgentServerUrl(
  agentServerUrl: string
): Promise<{ ok?: boolean; agent_server_url: string; updated_at?: string }> {
  return api.settings.updateAgentServerUrl(agentServerUrl);
}

export function updateConsoleUrl(
  consoleUrl: string
): Promise<{ ok?: boolean; console_url: string; updated_at?: string }> {
  return api.settings.updateConsoleUrl(consoleUrl);
}

export function updateAIMaxSteps(
  aiMaxSteps: number
): Promise<{ ok?: boolean; ai_max_steps: number; updated_at?: string }> {
  return api.settings.updateAIMaxSteps(aiMaxSteps);
}

export function updateNodeOfflineNotifyGraceSeconds(
  graceSeconds: number
): Promise<{
  ok?: boolean;
  node_offline_notify_grace_seconds: number;
  updated_at?: string;
}> {
  return api.settings.updateNodeOfflineNotifyGraceSeconds(graceSeconds);
}

export function validateConsoleUrl(
  raw: string
): { ok: true; normalized: string } | { ok: false; error: string } {
  if (raw === "") {
    return { ok: true, normalized: "" };
  }
  for (let i = 0; i < raw.length; i++) {
    const code = raw.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) {
      return {
        ok: false,
        error: "管理后台访问地址不能包含换行符或控制字符",
      };
    }
  }
  if (/\s/.test(raw)) {
    return {
      ok: false,
      error: "管理后台访问地址不能包含空白字符",
    };
  }
  if (raw.includes("\\")) {
    return {
      ok: false,
      error: "管理后台访问地址不能包含反斜杠",
    };
  }
  let parsed: URL;
  try {
    parsed = new URL(raw);
  } catch {
    return {
      ok: false,
      error: "请输入合法的 http:// 或 https:// 管理后台访问地址",
    };
  }
  const scheme = parsed.protocol.toLowerCase();
  if (scheme !== "http:" && scheme !== "https:") {
    return {
      ok: false,
      error: "管理后台访问地址仅允许使用 https:// 或 http:// 协议",
    };
  }
  if (parsed.username || parsed.password) {
    return {
      ok: false,
      error: "管理后台访问地址不能包含用户名或密码",
    };
  }
  if (parsed.search || parsed.hash) {
    return {
      ok: false,
      error: "管理后台访问地址不能包含查询参数或锚点",
    };
  }
  if (!parsed.hostname) {
    return {
      ok: false,
      error: "管理后台访问地址必须包含合法主机名",
    };
  }
  const cleanPath = parsed.pathname.replace(/\/+$/, "");
  const normalized = `${parsed.origin}${cleanPath}`.replace(/\/+$/, "");
  return { ok: true, normalized };
}

export function isValidHttpUrl(raw: string): boolean {
  try {
    const parsed = new URL(raw.trim());
    return parsed.protocol === "http:" || parsed.protocol === "https:";
  } catch {
    return false;
  }
}

export function listServiceTokens(
  signal?: AbortSignal
): Promise<ServiceTokenListResponse> {
  return api.settings.listServiceTokens(signal);
}

export function createServiceToken(
  payload: CreateServiceTokenRequest
): Promise<CreateServiceTokenResponse> {
  return api.settings.createServiceToken(payload);
}

export function revokeServiceToken(
  id: string
): Promise<RevokeServiceTokenResponse> {
  return api.settings.revokeServiceToken(id);
}

// ============================================================================
// Ops Skills Management Helpers (aligned with internal/server/api/skills.go)
// ============================================================================

export function listSkills(
  query?: ListSkillsQuery,
  signal?: AbortSignal
): Promise<SkillListResponse> {
  return api.skills.list(query, signal);
}

export function getSkill(id: string, signal?: AbortSignal): Promise<SkillDTO> {
  return api.skills.get(id, signal);
}

export function createSkill(payload: CreateSkillRequest): Promise<SkillDTO> {
  return api.skills.create(payload);
}

export function updateSkill(
  id: string,
  payload: UpdateSkillRequest
): Promise<SkillDTO> {
  return api.skills.update(id, payload);
}

export function setSkillEnabled(
  id: string,
  enabled: boolean
): Promise<SkillDTO> {
  return api.skills.setEnabled(id, enabled);
}

export function importSkillMarkdown(
  payload: ImportSkillRequest
): Promise<SkillDTO> {
  return api.skills.importMarkdown(payload);
}

export function exportSkillMarkdown(
  id: string,
  fallbackSlug?: string,
  signal?: AbortSignal
): Promise<ExportSkillResult> {
  return api.skills.exportMarkdown(id, fallbackSlug, signal);
}

export function resetBuiltinSkill(id: string): Promise<SkillDTO> {
  return api.skills.resetBuiltin(id);
}

export function deleteSkill(id: string): Promise<DeleteSkillResponse> {
  return api.skills.delete(id);
}

// ============================================================================
// Notification Channels & Deliveries Helpers
// ============================================================================

export function listNotificationChannels(
  signal?: AbortSignal
): Promise<NotificationChannelListResponse> {
  return api.notifications.listChannels(signal);
}

export function createNotificationChannel(
  payload: CreateNotificationChannelRequest
): Promise<NotificationChannelDTO> {
  return api.notifications.createChannel(payload);
}

export function updateNotificationChannel(
  id: string,
  payload: UpdateNotificationChannelRequest
): Promise<NotificationChannelDTO> {
  return api.notifications.updateChannel(id, payload);
}

export function setNotificationChannelEnabled(
  id: string,
  enabled: boolean
): Promise<NotificationChannelDTO> {
  return api.notifications.setChannelEnabled(id, enabled);
}

export function deleteNotificationChannel(
  id: string
): Promise<DeleteNotificationChannelResponse> {
  return api.notifications.deleteChannel(id);
}

export function testNotificationChannel(
  id: string
): Promise<NotificationDeliveryResult> {
  return api.notifications.testChannel(id);
}

export function listNotificationDeliveries(
  query?: ListNotificationDeliveriesQuery,
  signal?: AbortSignal
): Promise<NotificationDeliveryListResponse> {
  return api.notifications.listDeliveries(query, signal);
}
