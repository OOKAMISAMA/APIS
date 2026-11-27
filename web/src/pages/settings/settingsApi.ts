import {
  APIError,
  getAuthToken,
  type LLMConnectionTestResult,
} from "@/lib/api";
import type { RiskLevel } from "@/lib/semantics";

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
// LLM Raw Connection Test Helper (supports provider_id for blank-key edits)
// ============================================================================

export interface TestLLMConfigPayload {
  provider_id?: string;
  base_url: string;
  api_key?: string;
  model_id: string;
  temperature?: number;
}

export async function testLLMProviderConfig(
  payload: TestLLMConfigPayload
): Promise<LLMConnectionTestResult> {
  const headers: Record<string, string> = {
    Accept: "application/json",
    "Content-Type": "application/json",
  };
  const token = getAuthToken();
  if (token) {
    headers["Authorization"] = `Bearer ${token}`;
  }

  let response: Response;
  try {
    response = await fetch("/api/v1/settings/llm-providers/test", {
      method: "POST",
      headers,
      body: JSON.stringify(payload),
      credentials: "include",
    });
  } catch (err) {
    throw new APIError("无法连接到 APIS 服务端，请检查服务是否已启动", 0, {
      code: "network_error",
      details: err,
    });
  }

  const contentType = response.headers.get("content-type") || "";
  let parsedBody: unknown = undefined;
  if (response.status !== 204) {
    if (contentType.includes("application/json")) {
      try {
        parsedBody = await response.json();
      } catch {
        parsedBody = undefined;
      }
    } else {
      try {
        parsedBody = (await response.text()) || undefined;
      } catch {
        parsedBody = undefined;
      }
    }
  }

  if (!response.ok) {
    const obj =
      parsedBody && typeof parsedBody === "object"
        ? (parsedBody as Record<string, unknown>)
        : null;
    const message =
      (typeof obj?.message === "string" && obj.message) ||
      (typeof obj?.error === "string" && obj.error) ||
      (typeof parsedBody === "string" && parsedBody.trim()) ||
      `测试请求失败 (${response.status})`;
    throw new APIError(message, response.status, { details: parsedBody });
  }

  return parsedBody as LLMConnectionTestResult;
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

export function isValidHttpUrl(raw: string): boolean {
  try {
    const parsed = new URL(raw.trim());
    return parsed.protocol === "http:" || parsed.protocol === "https:";
  } catch {
    return false;
  }
}
