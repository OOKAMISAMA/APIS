/**
 * Pure helpers for the Settings "消息通知" (Event Notification Channels & Deliveries) tab.
 *
 * Kept free of Vite path aliases in runtime imports so Node's native test runner
 * (`node --test`) can execute unit tests directly.
 */

import {
  SEMANTIC_STYLES,
  type SemanticTone,
  type SemanticToneStyle,
} from "../../lib/semantics.ts";
import { isValidCIDR } from "./serviceTokenHelpers.ts";
import type {
  CreateNotificationChannelRequest,
  NotificationChannelDTO,
  NotificationChannelType,
  NotificationDeliveryStatus,
  UpdateNotificationChannelRequest,
} from "@/lib/api";

export const MAX_NOTIFICATION_NAME_RUNES = 80;
export const DEFAULT_DEBOUNCE_SEC = 300;
export const MIN_DEBOUNCE_SEC = 60;
export const MAX_DEBOUNCE_SEC = 3600;
export const MIN_SIGNING_SECRET_BYTES = 8;

export const NOTIFICATION_CIDR_PRESETS: readonly {
  cidr: string;
  label: string;
}[] = [
  { cidr: "10.0.0.0/8", label: "内网 10.x" },
  { cidr: "172.16.0.0/12", label: "Docker / 内网 172.16.x" },
  { cidr: "192.168.0.0/16", label: "局域网 192.168.x" },
  { cidr: "100.64.0.0/10", label: "Tailscale / CGNAT" },
] as const;

export interface NotificationChannelTypeMeta {
  type: NotificationChannelType;
  label: string;
  shortLabel: string;
  badgeTone: SemanticTone;
  targetLabel: string;
  targetPlaceholder: string;
  targetHelp: string;
  supportsSecret: boolean;
  secretLabel?: string;
  secretPlaceholder?: string;
  signatureHint: string;
  requiresChatId: boolean;
  supportsGroup: boolean;
}

export const NOTIFICATION_CHANNEL_TYPE_OPTIONS: readonly NotificationChannelTypeMeta[] =
  [
    {
      type: "generic_webhook",
      label: "Generic Webhook",
      shortLabel: "Webhook",
      badgeTone: "blue",
      targetLabel: "目标 Webhook URL",
      targetPlaceholder: "https://hooks.example.com/apis/events",
      targetHelp: "支持任意接收 JSON POST 的 HTTP/HTTPS Webhook 端点",
      supportsSecret: true,
      secretLabel: "HMAC-SHA256 签名密钥（可选）",
      secretPlaceholder: "留空则不附带 X-APIS-Signature 头",
      signatureHint:
        '配置密钥后，每次 POST 将附带 X-APIS-Event、X-APIS-Delivery、X-APIS-Timestamp 与 X-APIS-Signature: sha256=<hex(HMAC-SHA256(timestamp + "." + body))> 用于验签。',
      requiresChatId: false,
      supportsGroup: false,
    },
    {
      type: "bark",
      label: "Bark",
      shortLabel: "Bark",
      badgeTone: "emerald",
      targetLabel: "Bark 推送地址",
      targetPlaceholder: "https://api.day.app/<device_key>",
      targetHelp:
        "支持官方 api.day.app/<device_key> 或自托管 Bark 根地址（内网自托管需配置下方 CIDR 白名单）",
      supportsSecret: false,
      signatureHint:
        "推送载荷自动附带移动端直达深链（url）与紧急级别（level: timeSensitive/active），点击通知直达手机审批或排障轨迹页。",
      requiresChatId: false,
      supportsGroup: true,
    },
    {
      type: "feishu",
      label: "飞书",
      shortLabel: "飞书",
      badgeTone: "blue",
      targetLabel: "飞书自定义机器人 Webhook URL",
      targetPlaceholder:
        "https://open.feishu.cn/open-apis/bot/v2/hook/xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx",
      targetHelp: "在飞书群设置 → 群机器人 → 自定义机器人中获取 Webhook 地址",
      supportsSecret: true,
      secretLabel: "飞书加签密钥（可选）",
      secretPlaceholder: "若机器人开启「签名校验」，请粘贴密钥",
      signatureHint:
        '配置加签密钥后，APIS 将按飞书官方规范计算 timestamp + "\\n" + secret 的 Base64 HMAC-SHA256 签名并写入请求体。',
      requiresChatId: false,
      supportsGroup: false,
    },
    {
      type: "dingtalk",
      label: "钉钉",
      shortLabel: "钉钉",
      badgeTone: "amber",
      targetLabel: "钉钉自定义机器人 Webhook URL",
      targetPlaceholder:
        "https://oapi.dingtalk.com/robot/send?access_token=xxxxxxxx",
      targetHelp: "在钉钉群设置 → 智能群助手 → 自定义机器人中获取 Webhook 地址",
      supportsSecret: true,
      secretLabel: "钉钉加签密钥 SEC...（可选）",
      secretPlaceholder: "SECxxxxxxxxxxxxxxxx",
      signatureHint:
        "配置 SEC 密钥后，APIS 将按钉钉规范自动附加毫秒级 timestamp 与 sign 查询参数；投递日志自动脱敏绝不记录明文签名。",
      requiresChatId: false,
      supportsGroup: false,
    },
    {
      type: "telegram",
      label: "Telegram",
      shortLabel: "Telegram",
      badgeTone: "blue",
      targetLabel: "Bot Token（或完整 Bot API URL）",
      targetPlaceholder:
        "123456789:AAHxxxxxxxxxxxxxxxxxxxx 或 https://tg-relay.example.com/bot<token>/sendMessage",
      targetHelp:
        "可直接填写 @BotFather 颁发的 Bot Token，或自定义反代 sendMessage 完整地址",
      supportsSecret: false,
      signatureHint:
        "默认推送至 https://api.telegram.org/bot<token>/sendMessage（HTML 安全转义，附直达深链），系统全链路自动脱敏 Bot Token。",
      requiresChatId: true,
      supportsGroup: false,
    },
  ] as const;

export function getNotificationChannelTypeMeta(
  type?: NotificationChannelType | string | null
): NotificationChannelTypeMeta {
  const found = NOTIFICATION_CHANNEL_TYPE_OPTIONS.find(
    (opt) => opt.type === type
  );
  return found ?? NOTIFICATION_CHANNEL_TYPE_OPTIONS[0];
}

export interface NotificationEventMeta {
  value: string;
  label: string;
  shortLabel: string;
  description: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export const SUBSCRIBABLE_NOTIFICATION_EVENTS: readonly NotificationEventMeta[] =
  [
    {
      value: "external_approval.pending",
      label: "外部待审批",
      shortLabel: "外部待审批",
      description:
        "外部 MCP / REST Agent 命中 L2 变更挂起待审批时即时推送（不防抖）",
      tone: "amber",
      style: SEMANTIC_STYLES.amber,
    },
    {
      value: "cron_triage.alert",
      label: "定时巡检告警",
      shortLabel: "巡检告警",
      description:
        "定时只读巡检检出 warning / critical 异常或连续失败熔断暂停时推送",
      tone: "rose",
      style: SEMANTIC_STYLES.rose,
    },
    {
      value: "node.status_alert",
      label: "节点状态告警",
      shortLabel: "节点告警",
      description:
        "托管节点由在线变为离线或中继失联时推送（按防抖静默窗口抑制风暴）",
      tone: "blue",
      style: SEMANTIC_STYLES.blue,
    },
  ] as const;

export function getNotificationEventMeta(
  eventType?: string | null
): NotificationEventMeta {
  const cleaned = (eventType ?? "").trim();
  const found = SUBSCRIBABLE_NOTIFICATION_EVENTS.find(
    (ev) => ev.value === cleaned
  );
  if (found) return found;
  if (cleaned === "test.ping") {
    return {
      value: "test.ping",
      label: "测试验证",
      shortLabel: "测试验证",
      description: "管理员手动触发的渠道连通性测试消息",
      tone: "slate",
      style: SEMANTIC_STYLES.slate,
    };
  }
  return {
    value: cleaned || "unknown",
    label: cleaned || "未知事件",
    shortLabel: cleaned || "未知事件",
    description: "",
    tone: "slate",
    style: SEMANTIC_STYLES.slate,
  };
}

export interface NotificationDeliveryStatusMeta {
  status: NotificationDeliveryStatus | "unknown";
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export function getNotificationDeliveryStatusMeta(
  status?: NotificationDeliveryStatus | string | null
): NotificationDeliveryStatusMeta {
  switch ((status ?? "").toLowerCase().trim()) {
    case "success":
      return {
        status: "success",
        label: "成功",
        tone: "emerald",
        style: SEMANTIC_STYLES.emerald,
      };
    case "failed":
      return {
        status: "failed",
        label: "失败",
        tone: "rose",
        style: SEMANTIC_STYLES.rose,
      };
    case "suppressed":
      return {
        status: "suppressed",
        label: "防抖抑制",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
    default:
      return {
        status: "unknown",
        label: "暂无记录",
        tone: "slate",
        style: SEMANTIC_STYLES.slate,
      };
  }
}

export interface NotificationChannelFormDraft {
  name: string;
  channelType: NotificationChannelType;
  target: string;
  secret: string;
  clearSecret: boolean;
  chatId: string;
  group: string;
  events: string[];
  allowedPrivateCidrs: string;
  debounceSec: number;
}

export function createInitialNotificationChannelDraft(): NotificationChannelFormDraft {
  return {
    name: "",
    channelType: "generic_webhook",
    target: "",
    secret: "",
    clearSecret: false,
    chatId: "",
    group: "APIS",
    events: SUBSCRIBABLE_NOTIFICATION_EVENTS.map((ev) => ev.value),
    allowedPrivateCidrs: "",
    debounceSec: DEFAULT_DEBOUNCE_SEC,
  };
}

/**
 * Builds an edit draft from an existing channel DTO.
 * Security invariant: NEVER pre-fills `target_masked` into `target` or populates `secret`;
 * leaving them blank preserves the encrypted credentials on the server.
 */
export function createEditNotificationChannelDraft(
  channel: NotificationChannelDTO
): NotificationChannelFormDraft {
  return {
    name: channel.name ?? "",
    channelType: channel.channel_type,
    target: "",
    secret: "",
    clearSecret: false,
    chatId: channel.extra_config?.chat_id ?? "",
    group: channel.extra_config?.group ?? "",
    events: Array.isArray(channel.events) ? [...channel.events] : [],
    allowedPrivateCidrs: channel.allowed_private_cidrs ?? "",
    debounceSec:
      typeof channel.debounce_sec === "number"
        ? channel.debounce_sec
        : DEFAULT_DEBOUNCE_SEC,
  };
}

export function parseAllowedPrivateCIDRsString(
  raw: string
): { ok: true; normalized: string; cidrs: string[] } | { ok: false; error: string } {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { ok: true, normalized: "", cidrs: [] };
  }
  const tokens = trimmed
    .split(/[\n,;]+/)
    .map((entry) => entry.trim())
    .filter((entry) => entry.length > 0);

  const unique: string[] = [];
  const seen = new Set<string>();
  for (const token of tokens) {
    if (!isValidCIDR(token)) {
      return {
        ok: false,
        error: `无效的 CIDR 网段 "${token}"，请填写标准 CIDR（例如 10.0.0.0/8 或 192.168.1.0/24）`,
      };
    }
    const slashIdx = token.lastIndexOf("/");
    const prefixBits = Number(token.slice(slashIdx + 1));
    if (!Number.isInteger(prefixBits) || prefixBits < 8) {
      return {
        ok: false,
        error: `CIDR 网段 "${token}" 范围过宽，禁止配置 0.0.0.0/0、::/0 或前缀短于 /8 的网段`,
      };
    }
    if (!seen.has(token)) {
      seen.add(token);
      unique.push(token);
    }
  }
  return { ok: true, normalized: unique.join(","), cidrs: unique };
}

function validateHttpUrlWithoutUserinfo(raw: string): string | null {
  let parsed: URL;
  try {
    parsed = new URL(raw);
  } catch {
    return "目标地址格式无效，请填写完整的 http:// 或 https:// URL";
  }
  const scheme = parsed.protocol.toLowerCase();
  if (scheme !== "http:" && scheme !== "https:") {
    return "目标地址仅支持 http:// 或 https:// 协议";
  }
  if (!parsed.hostname) {
    return "目标地址缺少有效主机名";
  }
  if (parsed.username || parsed.password) {
    return "目标 URL 不允许包含内嵌账号密码（userinfo）";
  }
  return null;
}

export function validateNotificationChannelForm(
  draft: NotificationChannelFormDraft,
  mode: "create" | "edit",
  originalChannelType?: NotificationChannelType
):
  | {
      ok: true;
      payload:
        | CreateNotificationChannelRequest
        | UpdateNotificationChannelRequest;
    }
  | { ok: false; error: string } {
  const name = draft.name.trim();
  if (!name) {
    return { ok: false, error: "渠道名称不能为空" };
  }
  if (Array.from(name).length > MAX_NOTIFICATION_NAME_RUNES) {
    return {
      ok: false,
      error: `渠道名称不能超过 ${MAX_NOTIFICATION_NAME_RUNES} 个字符`,
    };
  }
  if (/[\x00\r\n]/.test(name)) {
    return { ok: false, error: "渠道名称不能包含换行或控制字符" };
  }

  const target = draft.target.trim();
  const typeChanged =
    mode === "edit" &&
    originalChannelType !== undefined &&
    originalChannelType !== draft.channelType;
  if ((mode === "create" || typeChanged) && !target) {
    return {
      ok: false,
      error: typeChanged
        ? "切换渠道类型时必须重新填写目标地址（禁止沿用旧协议凭据）"
        : draft.channelType === "telegram"
          ? "请填写 Telegram Bot Token（或完整 Bot API 地址）"
          : "请填写目标 Webhook URL",
    };
  }
  if (target) {
    if (draft.channelType === "telegram") {
      if (target.includes("://")) {
        const urlErr = validateHttpUrlWithoutUserinfo(target);
        if (urlErr) return { ok: false, error: urlErr };
      } else if (/\s/.test(target)) {
        return { ok: false, error: "Telegram Bot Token 不能包含空白字符" };
      }
    } else {
      const urlErr = validateHttpUrlWithoutUserinfo(target);
      if (urlErr) return { ok: false, error: urlErr };
    }
  }

  const chatId = draft.chatId.trim();
  const group = draft.group.trim();
  if (draft.channelType === "telegram" && !chatId) {
    return { ok: false, error: "Telegram 渠道必须填写目标 Chat ID" };
  }
  if (/[\x00\r\n]/.test(chatId) || /[\x00\r\n]/.test(group)) {
    return { ok: false, error: "扩展配置不能包含换行或控制字符" };
  }

  const allowedEventSet = new Set(
    SUBSCRIBABLE_NOTIFICATION_EVENTS.map((ev) => ev.value)
  );
  const events = Array.from(
    new Set(draft.events.filter((ev) => allowedEventSet.has(ev)))
  );
  if (events.length === 0) {
    return { ok: false, error: "请至少选择 1 项订阅事件" };
  }

  const cidrRes = parseAllowedPrivateCIDRsString(draft.allowedPrivateCidrs);
  if (!cidrRes.ok) {
    return cidrRes;
  }

  const debounceSec = Number(draft.debounceSec);
  if (
    !Number.isInteger(debounceSec) ||
    debounceSec < MIN_DEBOUNCE_SEC ||
    debounceSec > MAX_DEBOUNCE_SEC
  ) {
    return {
      ok: false,
      error: `节点告警防抖窗口须为 ${MIN_DEBOUNCE_SEC}–${MAX_DEBOUNCE_SEC} 秒之间的整数（不可关闭）`,
    };
  }

  const extraConfig: { chat_id?: string; group?: string } = {};
  if (draft.channelType === "telegram" && chatId) {
    extraConfig.chat_id = chatId;
  }
  if (draft.channelType === "bark" && group) {
    extraConfig.group = group;
  }

  const secret = draft.secret.trim();
  const meta = getNotificationChannelTypeMeta(draft.channelType);
  if (
    meta.supportsSecret &&
    secret &&
    new TextEncoder().encode(secret).length < MIN_SIGNING_SECRET_BYTES
  ) {
    return {
      ok: false,
      error: `签名密钥长度至少为 ${MIN_SIGNING_SECRET_BYTES} 字节`,
    };
  }

  if (mode === "create") {
    const payload: CreateNotificationChannelRequest = {
      name,
      channel_type: draft.channelType,
      target,
      ...(meta.supportsSecret && secret ? { secret } : {}),
      extra_config: extraConfig,
      events,
      allowed_private_cidrs: cidrRes.normalized,
      debounce_sec: debounceSec,
    };
    return { ok: true, payload };
  }

  // Edit mode: strictly omit `enabled` (handled solely by PATCH .../enabled),
  // omit blank `target` and blank `secret` to preserve encrypted server values.
  const payload: UpdateNotificationChannelRequest = {
    name,
    channel_type: draft.channelType,
    ...(target ? { target } : {}),
    ...(meta.supportsSecret && secret
      ? { secret }
      : meta.supportsSecret && draft.clearSecret
        ? { clear_secret: true }
        : {}),
    extra_config: extraConfig,
    events,
    allowed_private_cidrs: cidrRes.normalized,
    debounce_sec: debounceSec,
  };
  return { ok: true, payload };
}

export function formatNotificationAPIError(
  err: unknown,
  fallback = "操作失败，请稍后重试"
): string {
  if (err && typeof err === "object") {
    const e = err as { code?: string; message?: string };
    switch (e.code) {
      case "NOTIFICATION_SSRF_BLOCKED":
        return "目标地址被出站 SSRF 安全策略拦截。如需推送至局域网或 Tailscale 内网服务，请在「高级内网 CIDR 白名单」中显式放行对应网段（169.254.0.0/16 与云元数据地址永久禁止）。";
      case "NOTIFICATION_CHANNEL_NOT_FOUND":
        return "该通知渠道不存在或已被删除，请刷新列表。";
      case "NOTIFICATION_DISPATCHER_UNAVAILABLE":
        return "通知总线调度器暂不可用，请稍后重试。";
      case "NOTIFICATION_ENCRYPTOR_UNAVAILABLE":
        return "服务端凭据加密器未初始化，无法保存渠道凭据。";
      default:
        if (typeof e.message === "string" && e.message.trim()) {
          return e.message.trim();
        }
    }
  }
  if (err instanceof Error && err.message.trim()) {
    return err.message.trim();
  }
  return fallback;
}
