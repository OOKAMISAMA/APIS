---
trigger: glob
globs: "web/src/**/*.ts, web/src/**/*.tsx, web/src/**/*.css"
description: "APIS Web frontend rules: Dark Mode First, semantic risk colors, multi-node color capsules, mobile approval ergonomics, and SSE reconnection."
---

# APIS Web 前端开发规范

适用于 `web/src/` 下的所有 TypeScript、React 与样式代码（技术栈：React 18 + TypeScript + Vite + Tailwind CSS + shadcn/ui）。

## 1. Dark Mode First 与极客视觉基调

- 默认启用深色极客主题（Slate-950 / Zinc-900 基底，`<html class="dark">`），所有业务组件与 shadcn/ui 变量必须优先保证深色模式下的对比度与可读性，同时保留浅色变量兼容性。
- 命令行、日志与终端回显区域必须使用高对比度等宽字体（`font-mono`：`JetBrains Mono` / `Fira Code` / monospace），保留原始缩进与换行格式，支持 ANSI 颜色安全渲染。

## 2. 四色安全语义体系（严禁混用）

全站状态指示、命令卡片边框、徽标与操作按钮必须严格遵循以下语义色彩映射：
- **绿色（Emerald）**：节点在线、L1 只读命令自动放行、命令执行成功（Exit 0）。
- **蓝色（Blue / Indigo）**：AI 推理中、命令执行中（Running 呼吸态）、常规操作与中性信息提示。
- **琥珀橙（Amber）**：L2 普通变更命令待审批、中继失联（`relay_lost`）警告、输出超限被截断提示、全自动放行标记（`⚡ 全自动放行`）。
- **警示红（Rose / Red）**：L3 绝对毁灭性红线拦截、临时全自动模式激活警戒横幅、命令执行失败（Exit Non-0）、紧急中止按钮。

## 3. 多节点色标胶囊与状态可视化

- 单会话绑定多台服务器时，必须为每台选中节点分配固定色相胶囊标识（如蓝、紫、青等）；对话流中的并发命令执行卡片与人工审批卡片**必须同步继承对应节点的色标**，便于一眼识别命令目标节点。
- 当会话中的节点变为 `offline` 或 `relay_lost` 时，其胶囊与节点上下文面板须即时切换为灰/橙降级状态并展示清晰提示。

## 4. 审批安全与移动端（< 768px）交互底线

- **L3 绝对红线防误触**：L3 审批卡片不得提供"全部批准"快捷操作，且批准按钮默认禁用，必须勾选风险确认复选框后才可解锁点击。
- **移动端应急审批铁律**：在 `< 768px` 视口下，所有命令审批按钮（批准、修改后执行、拒绝、紧急中止）**高度必须 `>= 44px`**（如 `min-h-[44px]`），保证足够触控热区；长命令行容器必须配置**独立横向滚动（`overflow-x-auto`）**，严禁挤压或撑破页面布局。

## 5. SSE 断线重连与状态管理规范

- 所有 SSE 订阅逻辑必须收口到统一的客户端封装与 Zustand store 中，严禁在零散页面组件中裸写未托管的 `EventSource` 导致内存泄漏。
- SSE 封装必须实现断线指数退避重连、连接状态同步，并在组件卸载或会话切换时正确执行 `close()` 清理，避免重复订阅和事件串台。
