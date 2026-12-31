# APIS 文档索引

本目录按文档职责与生命周期分类组织，便于快速检索核心基线、专项设计、安全审计与版本发布记录。

> 仓库级工程规范见根目录 [AGENTS.md](../AGENTS.md)，生产部署与反代指南见 [DEPLOY.md](../DEPLOY.md)。

---

## 目录结构

| 目录 | 说明 |
| :--- | :--- |
| [`specs/`](./specs/) | 产品需求基线、交互规范、系统架构与通信协议、研发排期 |
| [`designs/`](./designs/) | 各版本重大特性的专项技术设计方案（Design Docs / RFC） |
| [`audits/`](./audits/) | 里程碑验收测试报告、零信任安全审计与红队复核归档 |
| [`releases/`](./releases/) | 各版本 Release Notes（由 `.github/workflows/release.yml` 自动读取） |
| [`assets/`](./assets/) | 文档引用的截图与静态图片资源 |

---

## 1. 产品基线与架构规范（`specs/`）

| 文档 | 说明 |
| :--- | :--- |
| [APIS-立项评审与需求收敛纪要.md](./specs/APIS-立项评审与需求收敛纪要.md) | MVP 立项评审结论与核心架构决策 |
| [APIS-prd-v1.1.md](./specs/APIS-prd-v1.1.md) | 产品需求规格说明（含内网代理与定向中继规范） |
| [APIS-UI-UX-v1.0.md](./specs/APIS-UI-UX-v1.0.md) | 核心界面、四色安全语义色系与移动端交互规范 |
| [APIS-tech-spec-v1.0.md](./specs/APIS-tech-spec-v1.0.md) | 系统架构、通信协议、风控引擎与输出截断设计基线 |
| [APIS-roadmap-antigravity-v1.0.md](./specs/APIS-roadmap-antigravity-v1.0.md) | 研发里程碑排期与任务拆解 |

---

## 2. 专项技术设计方案（`designs/`）

| 文档 | 说明 |
| :--- | :--- |
| [design-llm-providers.md](./designs/design-llm-providers.md) | 多模型与多协议 LLM Wire 驱动接入架构设计 |
| [design-session-cache-affinity.md](./designs/design-session-cache-affinity.md) | 会话 Prompt 前缀缓存、渠道亲和与 Rollup 压缩设计 |
| [design-multimodal-vision.md](./designs/design-multimodal-vision.md) | 会话多模态视觉排查（图片上传与 LLM Vision）设计 |
| [design-version-and-agent-upgrade.md](./designs/design-version-and-agent-upgrade.md) | 中央端版本显示与远程控制 Agent 自更新工程设计 |
| [design-session-history-search.md](./designs/design-session-history-search.md) | 历史会话全文查询与深度链接导航设计 |
| [design-headless-kernel-mcp.md](./designs/design-headless-kernel-mcp.md) | Phase 1（v1.8.0）无头执行内核、Agent Service Token 与 MCP 网关设计 |
| [design-phase2a-ops-skills.md](./designs/design-phase2a-ops-skills.md) | Phase 2A（v1.8.5）Ops Skills 渐进式披露体系与 MCP 知识共享设计（含红队审计修订注记） |
| [design-phase2b-subagent-triage.md](./designs/design-phase2b-subagent-triage.md) | Phase 2B（v1.9.0）受控 L1 只读 Subagent 与 DSH 委托排障设计（含红队两轮复审修订注记） |
| [design-phase3a-notify-cron.md](./designs/design-phase3a-notify-cron.md) | Phase 3A（v1.10.0）Webhook 事件通知总线、Cron 定时只读巡检与 MCP 巡检只读洞察设计（含红队三轮审计修订注记） |
| [design-phase3b-fork-diagnostics.md](./designs/design-phase3b-fork-diagnostics.md) | Phase 3B（v1.11.0）会话分叉（Session Fork）与工作台排障诊断抽屉设计（含两轮红队审计与终审签发注记） |
| [design-workbench-approval-dock.md](./designs/design-workbench-approval-dock.md) | v1.11.1 工作台审批托盘 Phase 1（输入框上方单向审批托盘与流内锚点联动）设计 |
| [design-workbench-approval-dock-phase2a.md](./designs/design-workbench-approval-dock-phase2a.md) | v1.11.1 工作台审批托盘 Phase 2A（受控 L2 批量审批、拒绝理由与编辑行级 Diff）设计 |
| [design-workbench-approval-dock-phase2b.md](./designs/design-workbench-approval-dock-phase2b.md) | v1.11.1 工作台审批托盘 Phase 2B（L1 只读白名单扩充、`expires_at` 契约与静态提示词减噪）设计 |
| [design-workbench-log-attachments.md](./designs/design-workbench-log-attachments.md) | v1.12.0 工作台日志附件、编码归一化/脱敏、双轨上下文水合与服务端只读检索工具 `inspect_log_attachment` 设计 |
| [design-token-usage-ledger.md](./designs/design-token-usage-ledger.md) | v1.13.0 统一 LLM Token 消耗统计与账本系统（SQLite Migration `020`、正交归一化、诊断拆解与审计用量看板）设计 |
| [design-usage-analytics.md](./designs/design-usage-analytics.md) | v1.14.0 独立「用量分析（Usage Analytics）」一级平台（Migration `021`/`022`、L3 AST 命令指纹、三大防双计埋点、11 项 `/api/v1/usage/*` 接口与双 Tab 看板）设计 |
| [design-smart-auto-mode.md](./designs/design-smart-auto-mode.md) | v1.15.0 智能自动模式（Smart Auto Mode）三层纵深防御漏斗、双档位策略、有界零信任 LLM 语义审查、Migration `023` 与全链路审批透明化设计 |
| [design-v1.16.0-workbench-ops-polish.md](./designs/design-v1.16.0-workbench-ops-polish.md) | v1.16.0 工作台体验打磨与运维配置治理（主会话步数可配 `#22-A`、管理后台地址解耦 `#22-B`、离线告警防抖宽限期 `#23`、显式 AI 重命名 `#19`、零节点默认会话 `#21`、PC 侧栏锁高 `#17` 与拖拽调宽 `#20`）设计 |

---

## 3. 安全审计与验收报告（`audits/`）

| 文档 | 说明 |
| :--- | :--- |
| [APIS-M4-验收测试报告.md](./audits/APIS-M4-验收测试报告.md) | M4 多容器端到端联调与安全红队验收测试报告 |
| [APIS-Agent客户端防非授权中心端控制安全审计报告.md](./audits/APIS-Agent客户端防非授权中心端控制安全审计报告.md) | 客户端防非授权中心端控制专项安全审计 |
| [APIS-安全加固零信任红队复核报告.md](./audits/APIS-安全加固零信任红队复核报告.md) | 零信任加固红队初审与二轮闭环复核终版报告 |
| [APIS-外部独立审计报告.md](./audits/APIS-外部独立审计报告.md) | `v1.6.0` → `v1.7.0` 六轮外部独立安全审计最终闭环归档版 |
| [phase1-v1.8.0/security-audit-phase1-v1.8.0-r4.md](./audits/phase1-v1.8.0/security-audit-phase1-v1.8.0-r4.md) | Phase 1（`v1.8.0`）独立零信任安全终审签发报告（R4；过程稿 [R1](./audits/phase1-v1.8.0/security-audit-phase1-v1.8.0.md) / [R2](./audits/phase1-v1.8.0/security-audit-phase1-v1.8.0-r2.md) / [R3](./audits/phase1-v1.8.0/security-audit-phase1-v1.8.0-r3.md) 同目录归档） |
| [phase2a-v1.8.5/security-audit-phase2-v1.8.5.md](./audits/phase2a-v1.8.5/security-audit-phase2-v1.8.5.md) | Phase 2A（`v1.8.5`）发版前红队审计报告（所有阻断与改进项 `H-01`、`M-01..M-03`、`L-01`、`L-03..L-06` 已于 `eb1f994` 全部闭环修复） |
| [phase2b-v1.9.0/security-audit-phase2b-v1.9.0_2.md](./audits/phase2b-v1.9.0/security-audit-phase2b-v1.9.0_2.md) | Phase 2B（`v1.9.0`）发版前两轮红队审计与复审归档（[R1](./audits/phase2b-v1.9.0/security-audit-phase2b-v1.9.0.md) / R2；全部阻断与改进项 `H-01`/`H-02`、`M-01..M-04`、`L-01..L-08` 已于 `14ecc23` 闭环修复并通过终审放行） |
| [phase3a-v1.10.0/security-audit-phase3a-v1.10.0_3.md](./audits/phase3a-v1.10.0/security-audit-phase3a-v1.10.0_3.md) | Phase 3A（`v1.10.0`）发版前三轮红队审计与终审签发归档（[R1](./audits/phase3a-v1.10.0/security-audit-phase3a-v1.10.0.md) / [R2](./audits/phase3a-v1.10.0/security-audit-phase3a-v1.10.0_2.md) / R3；19/19 发现项 `C-01`、`H-01..H-03`、`M-01..M-07`、`L-01..L-08` 与 `P3A-01..P3A-08` 已于 `c8bb0e6`、`3ef8a06` 全部闭环修复并通过终审放行） |
| [phase3b-v1.11.0/security-audit-phase3b-v1.11.0_2.md](./audits/phase3b-v1.11.0/security-audit-phase3b-v1.11.0_2.md) | Phase 3B（`v1.11.0`）发版前两轮红队审计与终审签发归档（[R1](./audits/phase3b-v1.11.0/security-audit-phase3b-v1.11.0.md) / R2；6/6 发现项 `H-01`/`H-02`、`M-01`/`M-02`、`L-01`/`L-02` 与 `P3B-01..P3B-08` 已于 `d41dca6` 全部闭环修复并通过终审放行） |
| [release-v1.13.0/security-audit-v1.11.1-to-v1.13.0-r5.md](./audits/release-v1.13.0/security-audit-v1.11.1-to-v1.13.0-r5.md) | `v1.11.1` → `v1.13.0` 发版前五轮独立零信任红队审计终审签发报告（[R1](./audits/release-v1.13.0/security-audit-v1.11.1-to-v1.13.0.md) / [R2](./audits/release-v1.13.0/security-audit-v1.11.1-to-v1.13.0-r2.md) / [R3](./audits/release-v1.13.0/security-audit-v1.11.1-to-v1.13.0-r3.md) / [R4](./audits/release-v1.13.0/security-audit-v1.11.1-to-v1.13.0-r4.md) / R5；全量发现项已于 `b1dd4a1`、`fecf08d`、`9b5f617`、`aa0a3ed` 闭环修复，R5 终审裁决 **GO** 放行） |
| [release-v1.14.0/security-audit-v1.14.0-r2.md](./audits/release-v1.14.0/security-audit-v1.14.0-r2.md) | `v1.14.0` 用量分析（Usage Analytics）发版前两轮独立零信任红队审计终审签发报告（[R1](./audits/release-v1.14.0/security-audit-v1.14.0.md) / R2；阻塞项 `H-01` 及 `M-01..M-03`、`L-01..L-02`、`I-01`、`I-03` 已于 `e790c59` 全量闭环修复，R2 终审裁决 **GO** 放行） |
| [release-v1.15.0/security-audit-v1.15.0-r6.md](./audits/release-v1.15.0/security-audit-v1.15.0-r6.md) | `v1.15.0` 智能自动模式（Smart Auto Mode）发版前六轮独立零信任红队审计终审签发报告（[R1](./audits/release-v1.15.0/security-audit-v1.15.0.md) / [R2](./audits/release-v1.15.0/security-audit-v1.15.0-r2.md) / [R3](./audits/release-v1.15.0/security-audit-v1.15.0-r3.md) / [R4](./audits/release-v1.15.0/security-audit-v1.15.0-r4.md) / [R5](./audits/release-v1.15.0/security-audit-v1.15.0-r5.md) / R6；全量发现项已于 `ca87788`、`d2aa9ac`、`367d32e`、`bd8f2bb`、`81d0337` 闭环修复，R6 终审裁决 **PASS** 放行） |
| [release-v1.16.0/security-audit-v1.16.0-r2.md](./audits/release-v1.16.0/security-audit-v1.16.0-r2.md) | `v1.16.0` 工作台体验打磨与运维配置治理发版前两轮独立零信任安全与架构审计终审签发报告（[R1](./audits/release-v1.16.0/security-audit-v1.16.0.md) / R2；发现项 `F-01`、`F-02`、`F-04`、`F-06` 已于 `b37f52c` 全量闭环修复，R2 终审裁决 **PASS** 放行） |

---

## 4. 版本发布记录（`releases/`）

- [v1.16.0](./releases/v1.16.0.md) · [v1.15.0](./releases/v1.15.0.md) · [v1.14.0](./releases/v1.14.0.md) · [v1.13.0](./releases/v1.13.0.md) · [v1.12.0](./releases/v1.12.0.md) · [v1.11.1](./releases/v1.11.1.md) · [v1.11.0](./releases/v1.11.0.md) · [v1.10.0](./releases/v1.10.0.md) · [v1.9.0](./releases/v1.9.0.md) · [v1.8.5](./releases/v1.8.5.md) · [v1.8.0](./releases/v1.8.0.md) · [v1.7.0](./releases/v1.7.0.md) · [v1.6.0](./releases/v1.6.0.md) · [v1.5.0](./releases/v1.5.0.md) · [v1.4.0](./releases/v1.4.0.md) · [v1.3.4](./releases/v1.3.4.md) · [v1.3.3](./releases/v1.3.3.md) · [v1.3.2](./releases/v1.3.2.md) · [v1.3.1](./releases/v1.3.1.md) · [v1.3.0](./releases/v1.3.0.md) · [v1.2.1](./releases/v1.2.1.md) · [v1.2.0](./releases/v1.2.0.md)
