/**
 * APIS Four-Color Security Semantic System & Multi-Node Color Capsules
 *
 * Strictly aligned with docs/specs/APIS-UI-UX-v1.0.md & .agents/rules/web-frontend.md:
 * - emerald: node online, L1 read-only auto-allow, Exit 0 success
 * - blue:    AI reasoning, command running (breathing), general info
 * - amber:   L2 mutation pending approval, relay_lost warning, truncated output, auto-mode tag
 * - rose:    L3 destructive red-line block, active auto-mode banner, Exit Non-0 failure, emergency abort
 */

export type SemanticTone = "emerald" | "blue" | "amber" | "rose" | "slate";

export type RiskLevel = "L1" | "L2" | "L3";

export type NodeAvailability = "online" | "offline" | "relay_lost" | "running";

export type SSEConnectionStatus =
  | "disconnected"
  | "connecting"
  | "connected"
  | "reconnecting";

export interface SemanticToneStyle {
  tone: SemanticTone;
  text: string;
  bg: string;
  border: string;
  dot: string;
  badge: string;
  ring: string;
}

export const SEMANTIC_STYLES: Record<SemanticTone, SemanticToneStyle> = {
  emerald: {
    tone: "emerald",
    text: "text-emerald-600 dark:text-emerald-400",
    bg: "bg-emerald-500/10 dark:bg-emerald-500/15",
    border: "border-emerald-500/40 dark:border-emerald-500/40",
    dot: "bg-emerald-500",
    badge:
      "border border-emerald-500/35 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300",
    ring: "ring-emerald-500/30",
  },
  blue: {
    tone: "blue",
    text: "text-blue-600 dark:text-blue-400",
    bg: "bg-blue-500/10 dark:bg-blue-500/15",
    border: "border-blue-500/40 dark:border-blue-500/40",
    dot: "bg-blue-500",
    badge:
      "border border-blue-500/35 bg-blue-500/15 text-blue-700 dark:text-blue-300",
    ring: "ring-blue-500/30",
  },
  amber: {
    tone: "amber",
    text: "text-amber-600 dark:text-amber-400",
    bg: "bg-amber-500/10 dark:bg-amber-500/15",
    border: "border-amber-500/45 dark:border-amber-500/45",
    dot: "bg-amber-500",
    badge:
      "border border-amber-500/40 bg-amber-500/15 text-amber-700 dark:text-amber-300",
    ring: "ring-amber-500/30",
  },
  rose: {
    tone: "rose",
    text: "text-rose-600 dark:text-rose-400",
    bg: "bg-rose-500/10 dark:bg-rose-500/15",
    border: "border-rose-500/50 dark:border-rose-500/50",
    dot: "bg-rose-500",
    badge:
      "border border-rose-500/40 bg-rose-500/15 text-rose-700 dark:text-rose-300",
    ring: "ring-rose-500/30",
  },
  slate: {
    tone: "slate",
    text: "text-slate-600 dark:text-slate-400",
    bg: "bg-slate-500/10 dark:bg-slate-500/15",
    border: "border-slate-500/35 dark:border-slate-500/35",
    dot: "bg-slate-400 dark:bg-slate-500",
    badge:
      "border border-slate-500/30 bg-slate-500/15 text-slate-700 dark:text-slate-300",
    ring: "ring-slate-500/30",
  },
};

export interface RiskMeta {
  level: RiskLevel;
  label: string;
  shortLabel: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export const RISK_LEVEL_META: Record<RiskLevel, RiskMeta> = {
  L1: {
    level: "L1",
    label: "L1 只读自动放行",
    shortLabel: "L1 只读",
    tone: "emerald",
    style: SEMANTIC_STYLES.emerald,
  },
  L2: {
    level: "L2",
    label: "L2 普通变更待审批",
    shortLabel: "L2 变更",
    tone: "amber",
    style: SEMANTIC_STYLES.amber,
  },
  L3: {
    level: "L3",
    label: "L3 绝对毁灭性红线",
    shortLabel: "L3 红线",
    tone: "rose",
    style: SEMANTIC_STYLES.rose,
  },
};

export function getRiskMeta(level: string): RiskMeta {
  if (level === "L1" || level === "L2" || level === "L3") {
    return RISK_LEVEL_META[level];
  }
  return RISK_LEVEL_META.L2;
}

export interface NodeStatusMeta {
  status: NodeAvailability;
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
}

export const NODE_STATUS_META: Record<NodeAvailability, NodeStatusMeta> = {
  online: {
    status: "online",
    label: "在线",
    tone: "emerald",
    style: SEMANTIC_STYLES.emerald,
  },
  running: {
    status: "running",
    label: "执行中",
    tone: "blue",
    style: SEMANTIC_STYLES.blue,
  },
  relay_lost: {
    status: "relay_lost",
    label: "中继失联",
    tone: "amber",
    style: SEMANTIC_STYLES.amber,
  },
  offline: {
    status: "offline",
    label: "离线",
    tone: "rose",
    style: SEMANTIC_STYLES.rose,
  },
};

export function getNodeStatusMeta(status: string): NodeStatusMeta {
  if (
    status === "online" ||
    status === "offline" ||
    status === "relay_lost" ||
    status === "running"
  ) {
    return NODE_STATUS_META[status];
  }
  return NODE_STATUS_META.offline;
}

export interface SSEStatusMeta {
  status: SSEConnectionStatus;
  label: string;
  tone: SemanticTone;
  style: SemanticToneStyle;
  pulse: boolean;
}

export const SSE_STATUS_META: Record<SSEConnectionStatus, SSEStatusMeta> = {
  connected: {
    status: "connected",
    label: "实时通道已连接",
    tone: "emerald",
    style: SEMANTIC_STYLES.emerald,
    pulse: false,
  },
  connecting: {
    status: "connecting",
    label: "实时通道连接中",
    tone: "blue",
    style: SEMANTIC_STYLES.blue,
    pulse: true,
  },
  reconnecting: {
    status: "reconnecting",
    label: "实时通道重连中",
    tone: "amber",
    style: SEMANTIC_STYLES.amber,
    pulse: true,
  },
  disconnected: {
    status: "disconnected",
    label: "实时通道未连接",
    tone: "rose",
    style: SEMANTIC_STYLES.rose,
    pulse: false,
  },
};

export const NODE_COLOR_TOKENS = [
  "blue",
  "purple",
  "cyan",
  "emerald",
  "amber",
  "rose",
  "indigo",
  "teal",
  "orange",
  "pink",
] as const;

export type NodeColorToken = (typeof NODE_COLOR_TOKENS)[number];

export interface NodeColorCapsuleStyle {
  token: NodeColorToken;
  dot: string;
  pill: string;
  border: string;
  accentText: string;
}

export const NODE_COLOR_CAPSULES: Record<
  NodeColorToken,
  NodeColorCapsuleStyle
> = {
  blue: {
    token: "blue",
    dot: "bg-blue-500",
    pill: "border border-blue-500/35 bg-blue-500/15 text-blue-700 dark:text-blue-300",
    border: "border-l-blue-500",
    accentText: "text-blue-600 dark:text-blue-400",
  },
  purple: {
    token: "purple",
    dot: "bg-purple-500",
    pill: "border border-purple-500/35 bg-purple-500/15 text-purple-700 dark:text-purple-300",
    border: "border-l-purple-500",
    accentText: "text-purple-600 dark:text-purple-400",
  },
  cyan: {
    token: "cyan",
    dot: "bg-cyan-500",
    pill: "border border-cyan-500/35 bg-cyan-500/15 text-cyan-700 dark:text-cyan-300",
    border: "border-l-cyan-500",
    accentText: "text-cyan-600 dark:text-cyan-400",
  },
  emerald: {
    token: "emerald",
    dot: "bg-emerald-500",
    pill: "border border-emerald-500/35 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300",
    border: "border-l-emerald-500",
    accentText: "text-emerald-600 dark:text-emerald-400",
  },
  amber: {
    token: "amber",
    dot: "bg-amber-500",
    pill: "border border-amber-500/35 bg-amber-500/15 text-amber-700 dark:text-amber-300",
    border: "border-l-amber-500",
    accentText: "text-amber-600 dark:text-amber-400",
  },
  rose: {
    token: "rose",
    dot: "bg-rose-500",
    pill: "border border-rose-500/35 bg-rose-500/15 text-rose-700 dark:text-rose-300",
    border: "border-l-rose-500",
    accentText: "text-rose-600 dark:text-rose-400",
  },
  indigo: {
    token: "indigo",
    dot: "bg-indigo-500",
    pill: "border border-indigo-500/35 bg-indigo-500/15 text-indigo-700 dark:text-indigo-300",
    border: "border-l-indigo-500",
    accentText: "text-indigo-600 dark:text-indigo-400",
  },
  teal: {
    token: "teal",
    dot: "bg-teal-500",
    pill: "border border-teal-500/35 bg-teal-500/15 text-teal-700 dark:text-teal-300",
    border: "border-l-teal-500",
    accentText: "text-teal-600 dark:text-teal-400",
  },
  orange: {
    token: "orange",
    dot: "bg-orange-500",
    pill: "border border-orange-500/35 bg-orange-500/15 text-orange-700 dark:text-orange-300",
    border: "border-l-orange-500",
    accentText: "text-orange-600 dark:text-orange-400",
  },
  pink: {
    token: "pink",
    dot: "bg-pink-500",
    pill: "border border-pink-500/35 bg-pink-500/15 text-pink-700 dark:text-pink-300",
    border: "border-l-pink-500",
    accentText: "text-pink-600 dark:text-pink-400",
  },
};

export function isNodeColorToken(value: string): value is NodeColorToken {
  return (NODE_COLOR_TOKENS as readonly string[]).includes(value);
}

/**
 * Resolves a node color capsule style.
 * Supports degraded styling when node is offline or relay_lost.
 */
export function getNodeColorCapsule(
  token?: string | null,
  fallbackKey?: string,
  status?: NodeAvailability
): NodeColorCapsuleStyle {
  if (status === "relay_lost") {
    return {
      token: "amber",
      dot: "bg-amber-500",
      pill: "border border-amber-500/45 bg-amber-500/15 text-amber-700 dark:text-amber-300",
      border: "border-l-amber-500",
      accentText: "text-amber-600 dark:text-amber-400",
    };
  }
  if (status === "offline") {
    return {
      token: "blue",
      dot: "bg-slate-400 dark:bg-slate-500",
      pill: "border border-slate-500/35 bg-slate-500/15 text-slate-600 dark:text-slate-400",
      border: "border-l-slate-500",
      accentText: "text-slate-500 dark:text-slate-400",
    };
  }
  if (token && isNodeColorToken(token)) {
    return NODE_COLOR_CAPSULES[token];
  }
  const key = fallbackKey ?? "";
  let hash = 0;
  for (let i = 0; i < key.length; i += 1) {
    hash = (hash * 31 + key.charCodeAt(i)) >>> 0;
  }
  const resolvedToken = NODE_COLOR_TOKENS[hash % NODE_COLOR_TOKENS.length];
  return NODE_COLOR_CAPSULES[resolvedToken];
}
