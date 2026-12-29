import type { LucideIcon } from "lucide-react";
import {
  BarChart3,
  FileText,
  Server,
  Settings,
  TerminalSquare,
} from "lucide-react";

export type ModuleKey = "workbench" | "nodes" | "audit" | "usage" | "settings";

export interface NavModuleItem {
  key: ModuleKey;
  path: `/${ModuleKey}`;
  label: string;
  shortLabel: string;
  description: string;
  icon: LucideIcon;
}

/**
 * Primary navigation modules for APIS Console.
 */
export const NAV_MODULES: readonly NavModuleItem[] = [
  {
    key: "workbench",
    path: "/workbench",
    label: "排障工作台",
    shortLabel: "工作台",
    description: "多节点 AI 交互式排障对话流、并发命令执行与安全分级审批",
    icon: TerminalSquare,
  },
  {
    key: "nodes",
    path: "/nodes",
    label: "节点资产",
    shortLabel: "节点",
    description: "服务器在线状态看板、一键/离线/中继拓扑接入与 Node Context 维护",
    icon: Server,
  },
  {
    key: "audit",
    path: "/audit",
    label: "审计日志",
    shortLabel: "审计",
    description: "全量命令执行流水检索、输出快照回溯与审批来源追踪",
    icon: FileText,
  },
  {
    key: "usage",
    path: "/usage",
    label: "用量分析",
    shortLabel: "用量",
    description: "Token 消耗与缓存效能趋势、全量工具与命令调用分析及 Guard 决策漏斗",
    icon: BarChart3,
  },
  {
    key: "settings",
    path: "/settings",
    label: "系统设置",
    shortLabel: "设置",
    description: "LLM 模型配置、L1 白名单与 L3 红线安全策略、全局运维偏好与账号安全",
    icon: Settings,
  },
] as const;

export function getNavModuleByPath(pathname: string): NavModuleItem {
  const matched = NAV_MODULES.find((item) =>
    pathname === item.path || pathname.startsWith(`${item.path}/`)
  );
  return matched ?? NAV_MODULES[0];
}
