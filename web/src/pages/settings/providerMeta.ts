import type {
  OAuthStatus,
  OpenCodeGoPrefixRuleDTO,
  ProviderCatalogDTO,
  ProviderPresetDTO,
  ProviderType,
  ReasoningSummaryLevel,
  ThinkingLevel,
  WireAPI,
} from "@/lib/api";
import { SEMANTIC_STYLES, type SemanticTone } from "@/lib/semantics";
export {
  detectModelSupportsVision,
  resolveEffectiveVisionStatus,
  serializeVisionOverrideForProviderPayload,
  VISION_OVERRIDE_OPTIONS,
  visionModeToOverride,
  visionOverrideToMode,
  type VisionOverrideMode,
} from "./visionConfig";

export const OLLAMA_CLOUD_BASE_URL = "https://ollama.com";
export const OLLAMA_SELF_HOSTED_BASE_URL = "http://127.0.0.1:11434";

export interface ProviderBadgeMeta {
  type: ProviderType;
  shortName: string;
  tagline: string;
  badgeClass: string;
  compactBadgeClass: string;
}

export const PROVIDER_ORDER: ProviderType[] = [
  "openai",
  "claude",
  "gemini",
  "deepseek",
  "opencode_go",
  "ollama_pro",
  "codex",
];

export const PROVIDER_BADGE_META: Record<ProviderType, ProviderBadgeMeta> = {
  openai: {
    type: "openai",
    shortName: "OpenAI",
    tagline: "OpenAI / 兼容网关",
    badgeClass:
      "border border-emerald-500/35 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300",
    compactBadgeClass:
      "border border-emerald-500/30 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300",
  },
  claude: {
    type: "claude",
    shortName: "Claude",
    tagline: "Anthropic Messages",
    badgeClass:
      "border border-amber-500/40 bg-amber-500/15 text-amber-700 dark:text-amber-300",
    compactBadgeClass:
      "border border-amber-500/35 bg-amber-500/15 text-amber-700 dark:text-amber-300",
  },
  gemini: {
    type: "gemini",
    shortName: "Gemini",
    tagline: "Google 原生协议",
    badgeClass:
      "border border-blue-500/35 bg-blue-500/15 text-blue-700 dark:text-blue-300",
    compactBadgeClass:
      "border border-blue-500/35 bg-blue-500/15 text-blue-700 dark:text-blue-300",
  },
  deepseek: {
    type: "deepseek",
    shortName: "DeepSeek",
    tagline: "深度推理 / 思维链",
    badgeClass:
      "border border-indigo-500/35 bg-indigo-500/15 text-indigo-700 dark:text-indigo-300",
    compactBadgeClass:
      "border border-indigo-500/35 bg-indigo-500/15 text-indigo-700 dark:text-indigo-300",
  },
  opencode_go: {
    type: "opencode_go",
    shortName: "OpenCode Go",
    tagline: "多协议前缀路由",
    badgeClass:
      "border border-cyan-500/35 bg-cyan-500/15 text-cyan-700 dark:text-cyan-300",
    compactBadgeClass:
      "border border-cyan-500/35 bg-cyan-500/15 text-cyan-700 dark:text-cyan-300",
  },
  ollama_pro: {
    type: "ollama_pro",
    shortName: "Ollama Pro",
    tagline: "云端 / 自托管本地",
    badgeClass:
      "border border-slate-500/35 bg-slate-500/15 text-slate-700 dark:text-slate-300",
    compactBadgeClass:
      "border border-slate-500/35 bg-slate-500/15 text-slate-700 dark:text-slate-300",
  },
  codex: {
    type: "codex",
    shortName: "Codex",
    tagline: "ChatGPT OAuth PKCE",
    badgeClass:
      "border border-purple-500/35 bg-purple-500/15 text-purple-700 dark:text-purple-300",
    compactBadgeClass:
      "border border-purple-500/35 bg-purple-500/15 text-purple-700 dark:text-purple-300",
  },
};

export function getProviderBadgeMeta(
  providerType?: string | null
): ProviderBadgeMeta {
  if (
    providerType &&
    providerType in PROVIDER_BADGE_META
  ) {
    return PROVIDER_BADGE_META[providerType as ProviderType];
  }
  return PROVIDER_BADGE_META.openai;
}

export interface WireAPIMeta {
  value: WireAPI;
  label: string;
  description: string;
}

export const WIRE_API_META: Record<WireAPI, WireAPIMeta> = {
  openai_chat: {
    value: "openai_chat",
    label: "openai_chat (Chat Completions)",
    description: "POST /chat/completions (SSE)",
  },
  openai_responses: {
    value: "openai_responses",
    label: "openai_responses (Responses API)",
    description: "POST /responses 或 /codex/responses (SSE)",
  },
  anthropic_messages: {
    value: "anthropic_messages",
    label: "anthropic_messages (Anthropic)",
    description: "POST /v1/messages (SSE)",
  },
  gemini_generate: {
    value: "gemini_generate",
    label: "gemini_generate (Gemini SSE)",
    description: "POST /models/{m}:streamGenerateContent?alt=sse",
  },
  ollama_chat: {
    value: "ollama_chat",
    label: "ollama_chat (Ollama NDJSON)",
    description: "POST /api/chat (NDJSON)",
  },
};

export interface OAuthStatusMeta {
  status: OAuthStatus;
  label: string;
  shortLabel: string;
  tone: SemanticTone;
  badgeClass: string;
  dotClass: string;
  hint: string;
}

export const OAUTH_STATUS_META: Record<OAuthStatus, OAuthStatusMeta> = {
  valid: {
    status: "valid",
    label: "OAuth 已授权",
    shortLabel: "已授权",
    tone: "emerald",
    badgeClass: SEMANTIC_STYLES.emerald.badge,
    dotClass: SEMANTIC_STYLES.emerald.dot,
    hint: "凭证有效，服务端将自动维护令牌刷新",
  },
  expiring_soon: {
    status: "expiring_soon",
    label: "OAuth 即将过期",
    shortLabel: "即将过期",
    tone: "amber",
    badgeClass: SEMANTIC_STYLES.amber.badge,
    dotClass: SEMANTIC_STYLES.amber.dot,
    hint: "令牌剩余有效期不足 15 分钟，可手动刷新或等待推理时自动刷新",
  },
  expired: {
    status: "expired",
    label: "OAuth 已过期",
    shortLabel: "已过期",
    tone: "rose",
    badgeClass: SEMANTIC_STYLES.rose.badge,
    dotClass: SEMANTIC_STYLES.rose.dot,
    hint: "当前访问令牌已过期，请点击刷新 OAuth 或前往设置页重新授权",
  },
  disconnected: {
    status: "disconnected",
    label: "OAuth 未授权",
    shortLabel: "未授权",
    tone: "rose",
    badgeClass: SEMANTIC_STYLES.rose.badge,
    dotClass: SEMANTIC_STYLES.rose.dot,
    hint: "尚未完成 ChatGPT OAuth 授权，请前往设置页完成两步 PKCE 登录",
  },
};

export function getOAuthStatusMeta(status?: string | null): OAuthStatusMeta {
  if (status && status in OAUTH_STATUS_META) {
    return OAUTH_STATUS_META[status as OAuthStatus];
  }
  return OAUTH_STATUS_META.disconnected;
}

export const THINKING_LEVEL_OPTIONS: Array<{
  value: ThinkingLevel | "";
  label: string;
}> = [
  { value: "", label: "默认（由模型/协议决定）" },
  { value: "off", label: "off — 关闭深度思考" },
  { value: "minimal", label: "minimal — 极简思考" },
  { value: "low", label: "low — 轻度推理" },
  { value: "medium", label: "medium — 中等推理" },
  { value: "high", label: "high — 深度推理" },
  { value: "max", label: "max — 最大推理强度" },
];

export const REASONING_SUMMARY_OPTIONS: Array<{
  value: ReasoningSummaryLevel | "";
  label: string;
}> = [
  { value: "", label: "默认" },
  { value: "auto", label: "auto（自动）" },
  { value: "concise", label: "concise（精简）" },
  { value: "detailed", label: "detailed（详细）" },
];

export function resolveOpenCodeGoRule(
  modelId: string,
  rules: OpenCodeGoPrefixRuleDTO[]
): OpenCodeGoPrefixRuleDTO | null {
  const lower = modelId.trim().toLowerCase();
  let fallback: OpenCodeGoPrefixRuleDTO | null = null;
  for (const rule of rules) {
    if (!rule.prefixes || rule.prefixes.length === 0) {
      fallback = rule;
      continue;
    }
    for (const prefix of rule.prefixes) {
      if (prefix && lower.startsWith(prefix.toLowerCase())) {
        return rule;
      }
    }
  }
  return fallback;
}

export function isPlaintextHttpUrl(raw: string): boolean {
  try {
    const parsed = new URL(raw.trim());
    return parsed.protocol.toLowerCase() === "http:";
  } catch {
    return false;
  }
}

export function isOllamaCloudUrl(raw: string): boolean {
  try {
    const parsed = new URL(raw.trim());
    const host = parsed.hostname.toLowerCase();
    return host === "ollama.com" || host.endsWith(".ollama.com");
  } catch {
    return false;
  }
}

export function formatOAuthExpiry(iso?: string | null): string {
  if (!iso) return "未知";
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return iso;
  const formatted = date.toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  });
  const diffMin = Math.round((date.getTime() - Date.now()) / 60000);
  if (diffMin <= 0) {
    return `${formatted}（已过期）`;
  }
  if (diffMin < 60) {
    return `${formatted}（约 ${diffMin} 分钟后）`;
  }
  const diffHours = Math.floor(diffMin / 60);
  if (diffHours < 48) {
    return `${formatted}（约 ${diffHours} 小时后）`;
  }
  const diffDays = Math.floor(diffHours / 24);
  return `${formatted}（约 ${diffDays} 天后）`;
}

export const FALLBACK_PRESET_CATALOG: ProviderCatalogDTO = {
  opencode_go_rules: [
    {
      prefixes: ["claude-"],
      wire_api: "anthropic_messages",
      base_url: "https://opencode.ai/zen/go/anthropic",
      note: "Claude 系列自动匹配 Anthropic Messages 协议子端点",
    },
    {
      prefixes: ["gpt-5", "gpt-6", "o3", "o4"],
      wire_api: "openai_responses",
      base_url: "https://opencode.ai/zen/go/openai/v1",
      note: "GPT-5/6 与 o3/o4 系列自动匹配 OpenAI Responses 协议子端点",
    },
    {
      prefixes: ["gemini-"],
      wire_api: "gemini_generate",
      base_url: "https://opencode.ai/zen/go/google/v1beta",
      note: "Gemini 系列自动匹配 Google Gemini 原生协议子端点",
    },
    {
      prefixes: [],
      wire_api: "openai_chat",
      base_url: "https://opencode.ai/zen/go/v1",
      note: "DeepSeek / Qwen / GLM / Kimi 等其他模型默认走 OpenAI Chat 兼容子端点",
    },
  ],
  presets: [
    {
      provider_type: "openai",
      display_name: "OpenAI / OpenAI 兼容",
      description: "官方 OpenAI API 或任意 OpenAI 兼容中转 / OneAPI / vLLM 网关",
      default_base_url: "https://api.openai.com/v1",
      default_wire_api: "openai_chat",
      allowed_wire_apis: ["openai_chat", "openai_responses"],
      default_auth_type: "api_key",
      allowed_auth_types: ["api_key", "none"],
      default_model_id: "gpt-4o",
      recommended_models: [
        { id: "gpt-4o", label: "gpt-4o", supports_vision: true },
        { id: "gpt-5.4", label: "gpt-5.4", supports_vision: true },
        { id: "gpt-4.1", label: "gpt-4.1", supports_vision: true },
        { id: "o4-mini", label: "o4-mini", supports_vision: true },
      ],
      default_temperature: 0.1,
      default_max_tool_steps: 15,
      default_extra_config: {},
      config_hint:
        "官方 api.openai.com 自动启用 max_completion_tokens 与 store:false；第三方兼容网关保守使用 max_tokens，本地无鉴权网关可选无需密钥。",
    },
    {
      provider_type: "claude",
      display_name: "Anthropic Claude",
      description: "Anthropic 官方 Messages API（原生思考签名与 Prompt Caching）",
      default_base_url: "https://api.anthropic.com",
      default_wire_api: "anthropic_messages",
      allowed_wire_apis: ["anthropic_messages"],
      default_auth_type: "api_key",
      allowed_auth_types: ["api_key"],
      default_model_id: "claude-sonnet-4-6",
      recommended_models: [
        { id: "claude-sonnet-4-6", label: "claude-sonnet-4-6", supports_vision: true },
        { id: "claude-opus-4-6", label: "claude-opus-4-6", supports_vision: true },
        { id: "claude-3-7-sonnet-latest", label: "claude-3-7-sonnet-latest", supports_vision: true },
      ],
      default_temperature: 0.1,
      default_max_tool_steps: 15,
      default_extra_config: {
        max_tokens: 8192,
        prompt_caching: true,
      },
      config_hint:
        "使用 x-api-key 鉴权并默认开启 ephemeral Prompt Caching（严格 <= 3 断点）；开启思考时自动省略 temperature。",
    },
    {
      provider_type: "gemini",
      display_name: "Google Gemini",
      description: "Google Gemini 原生 streamGenerateContent SSE 协议",
      default_base_url: "https://generativelanguage.googleapis.com/v1beta",
      default_wire_api: "gemini_generate",
      allowed_wire_apis: ["gemini_generate"],
      default_auth_type: "api_key",
      allowed_auth_types: ["api_key"],
      default_model_id: "gemini-2.5-pro",
      recommended_models: [
        { id: "gemini-2.5-pro", label: "gemini-2.5-pro", supports_vision: true },
        { id: "gemini-3-flash-preview", label: "gemini-3-flash-preview", supports_vision: true },
        { id: "gemini-2.5-flash", label: "gemini-2.5-flash", supports_vision: true },
      ],
      default_temperature: 0.1,
      default_max_tool_steps: 15,
      default_extra_config: {},
      config_hint:
        "通过 x-goog-api-key 请求头鉴权（严禁 URL 传参）；自动按模型代数切换 thinkingLevel / thinkingBudget 并保真重放 thoughtSignature。",
    },
    {
      provider_type: "deepseek",
      display_name: "DeepSeek",
      description: "DeepSeek 官方推理与对话模型（支持多轮工具调用思维链边界管理）",
      default_base_url: "https://api.deepseek.com",
      default_wire_api: "openai_chat",
      allowed_wire_apis: ["openai_chat"],
      default_auth_type: "api_key",
      allowed_auth_types: ["api_key"],
      default_model_id: "deepseek-chat",
      recommended_models: [
        { id: "deepseek-chat", label: "deepseek-chat", supports_vision: false },
        { id: "deepseek-reasoner", label: "deepseek-reasoner", supports_vision: false },
      ],
      default_temperature: 0.1,
      default_max_tool_steps: 15,
      default_extra_config: {},
      config_hint:
        "当前排查轮次自动回传 reasoning_content，历史轮次自动剥离，兼容 prompt_cache_hit_tokens 统计。",
    },
    {
      provider_type: "opencode_go",
      display_name: "OpenCode Go",
      description: "OpenCode Go 多模型聚合网关（按模型前缀自动联动原生协议子端点）",
      default_base_url: "https://opencode.ai/zen/go/v1",
      default_wire_api: "openai_chat",
      allowed_wire_apis: [
        "openai_chat",
        "openai_responses",
        "anthropic_messages",
        "gemini_generate",
      ],
      default_auth_type: "api_key",
      allowed_auth_types: ["api_key"],
      default_model_id: "deepseek-v4.1-flash",
      recommended_models: [
        { id: "deepseek-v4.1-flash", label: "deepseek-v4.1-flash", supports_vision: false },
        { id: "qwen3.5-plus", label: "qwen3.5-plus", supports_vision: false },
        { id: "qwen3.6-plus", label: "qwen3.6-plus", supports_vision: false },
        { id: "claude-sonnet-4-6", label: "claude-sonnet-4-6", supports_vision: true },
        { id: "gpt-5.4", label: "gpt-5.4", supports_vision: true },
        { id: "gemini-2.5-pro", label: "gemini-2.5-pro", supports_vision: true },
      ],
      default_temperature: 0.1,
      default_max_tool_steps: 15,
      default_extra_config: {},
      config_hint:
        "根据模型前缀自动匹配协议与子端点（可在高级设置手动覆盖），并自动注入 x-opencode-session 头。",
    },
    {
      provider_type: "ollama_pro",
      display_name: "Ollama Pro / 自托管 Ollama",
      description: "Ollama Cloud/Pro 或本机/局域网自托管 Ollama 原生 /api/chat 协议",
      default_base_url: OLLAMA_CLOUD_BASE_URL,
      default_wire_api: "ollama_chat",
      allowed_wire_apis: ["ollama_chat", "openai_chat"],
      default_auth_type: "api_key",
      allowed_auth_types: ["api_key", "none"],
      default_model_id: "qwen3-coder",
      recommended_models: [
        { id: "qwen3-coder", label: "qwen3-coder", supports_vision: false },
        { id: "deepseek-r1", label: "deepseek-r1", supports_vision: false },
        { id: "llama3.3", label: "llama3.3", supports_vision: false },
      ],
      default_temperature: 0.1,
      default_max_tool_steps: 15,
      default_extra_config: {
        num_ctx: 32768,
      },
      config_hint:
        "本地/内网自托管可填写 http://127.0.0.1:11434 并将认证设为无需密钥；默认设置 num_ctx=32768 避免长上下文截断。",
    },
    {
      provider_type: "codex",
      display_name: "OpenAI Codex (ChatGPT OAuth)",
      description: "基于 ChatGPT Plus/Pro 账号的 OAuth 2.0 PKCE 授权与 Codex Responses 协议",
      default_base_url: "https://chatgpt.com/backend-api",
      default_wire_api: "openai_responses",
      allowed_wire_apis: ["openai_responses"],
      default_auth_type: "oauth_codex",
      allowed_auth_types: ["oauth_codex"],
      default_model_id: "gpt-5.4",
      recommended_models: [
        { id: "gpt-5.4", label: "gpt-5.4", supports_vision: true },
        { id: "gpt-5.3-codex", label: "gpt-5.3-codex", supports_vision: true },
        { id: "gpt-6-sol", label: "gpt-6-sol", supports_vision: true },
      ],
      default_temperature: 0.1,
      default_max_tool_steps: 15,
      default_extra_config: {
        reasoning_summary: "auto",
      },
      config_hint:
        "通过两步手动粘贴回调 URL 完成 PKCE 授权，凭证加密存于服务端并支持并发安全自动刷新。",
    },
  ],
};

export function findPreset(
  catalog: ProviderCatalogDTO,
  providerType: ProviderType
): ProviderPresetDTO {
  return (
    catalog.presets.find((p) => p.provider_type === providerType) ??
    FALLBACK_PRESET_CATALOG.presets.find(
      (p) => p.provider_type === providerType
    ) ??
    FALLBACK_PRESET_CATALOG.presets[0]
  );
}
