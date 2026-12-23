/**
 * Pure SemVer 2.0.0 comparator & deterministic Agent version status classifier.
 *
 * Strictly aligned with:
 * - `internal/buildinfo/semver.go`
 * - `internal/server/api/system.go` (`classifyNodeVersionStatus`)
 * - `docs/designs/design-version-and-agent-upgrade.md` Section 3.3
 */

import type { SemanticTone } from "../../lib/semantics.ts";

export type NodeVersionStatus =
  | "up_to_date"
  | "upgradable"
  | "unsigned_blocked"
  | "ahead"
  | "legacy_manual"
  | "self_update_disabled"
  | "asset_missing"
  | "dev_or_unknown";

export interface ComparableNodeVersionInfo {
  agent_version?: string | null;
  os_name?: string | null;
  arch?: string | null;
  capabilities?: string[] | null;
  self_update?: {
    supported: boolean;
    reason?: string;
    runtime_mode?: string;
    verify_release_sig?: string;
    allow_downgrade?: boolean;
  } | null;
}

export interface ComparableReleaseAsset {
  os: string;
  arch: string;
  version: string;
  signed: boolean;
}

export interface ComparableReleaseCatalog {
  ready: boolean;
  target_version: string;
  signed: boolean;
  assets: ComparableReleaseAsset[];
}

export interface NodeVersionComparison {
  status: NodeVersionStatus;
  label: string;
  shortLabel: string;
  tone: SemanticTone;
  detail: string;
  targetVersion: string;
  hasAsset: boolean;
  assetSigned: boolean;
  isBehind: boolean;
}

export interface ParsedSemVer {
  major: number;
  minor: number;
  patch: number;
  prerelease: string[];
  build: string;
}

const CAP_SELF_UPDATE_V1 = "self_update_v1";
const VERIFY_SERVER_ONLY = "server_only";

const NUMERIC_CORE_RE = /^(?:0|[1-9]\d*)$/;
const PRERELEASE_IDENT_RE = /^[0-9A-Za-z-]+$/;
const DIGITS_ONLY_RE = /^\d+$/;

export function normalizeVersion(raw?: string | null): string {
  const s = (raw ?? "").trim();
  if (s.length >= 2 && (s[0] === "v" || s[0] === "V") && s[1] >= "0" && s[1] <= "9") {
    return s.slice(1);
  }
  return s;
}

export function parseSemVer(raw?: string | null): ParsedSemVer | null {
  let s = normalizeVersion(raw);
  if (!s || s.toLowerCase() === "dev") {
    return null;
  }

  let build = "";
  const plusIdx = s.indexOf("+");
  if (plusIdx >= 0) {
    build = s.slice(plusIdx + 1);
    s = s.slice(0, plusIdx);
    if (!build) return null;
    const buildParts = build.split(".");
    for (const part of buildParts) {
      if (!part || !PRERELEASE_IDENT_RE.test(part)) return null;
    }
  }

  let prerelease: string[] = [];
  const dashIdx = s.indexOf("-");
  if (dashIdx >= 0) {
    const preRaw = s.slice(dashIdx + 1);
    s = s.slice(0, dashIdx);
    if (!preRaw) return null;
    prerelease = preRaw.split(".");
    for (const part of prerelease) {
      if (!part || !PRERELEASE_IDENT_RE.test(part)) return null;
      if (DIGITS_ONLY_RE.test(part) && part.length > 1 && part.startsWith("0")) {
        return null;
      }
    }
  }

  const core = s.split(".");
  if (core.length !== 3) return null;
  for (const seg of core) {
    if (!NUMERIC_CORE_RE.test(seg)) return null;
  }

  const major = Number(core[0]);
  const minor = Number(core[1]);
  const patch = Number(core[2]);
  if (
    !Number.isSafeInteger(major) ||
    !Number.isSafeInteger(minor) ||
    !Number.isSafeInteger(patch)
  ) {
    return null;
  }

  return { major, minor, patch, prerelease, build };
}

function comparePrereleaseIdent(a: string, b: string): number {
  const aNum = DIGITS_ONLY_RE.test(a);
  const bNum = DIGITS_ONLY_RE.test(b);
  if (aNum && bNum) {
    if (a.length !== b.length) return a.length < b.length ? -1 : 1;
    if (a < b) return -1;
    if (a > b) return 1;
    return 0;
  }
  if (aNum && !bNum) return -1;
  if (!aNum && bNum) return 1;
  if (a < b) return -1;
  if (a > b) return 1;
  return 0;
}

export function compareSemVer(a: ParsedSemVer, b: ParsedSemVer): number {
  if (a.major !== b.major) return a.major < b.major ? -1 : 1;
  if (a.minor !== b.minor) return a.minor < b.minor ? -1 : 1;
  if (a.patch !== b.patch) return a.patch < b.patch ? -1 : 1;

  if (a.prerelease.length === 0 && b.prerelease.length === 0) return 0;
  if (a.prerelease.length === 0) return 1;
  if (b.prerelease.length === 0) return -1;

  const n = Math.min(a.prerelease.length, b.prerelease.length);
  for (let i = 0; i < n; i += 1) {
    const c = comparePrereleaseIdent(a.prerelease[i], b.prerelease[i]);
    if (c !== 0) return c;
  }
  if (a.prerelease.length !== b.prerelease.length) {
    return a.prerelease.length < b.prerelease.length ? -1 : 1;
  }
  return 0;
}

export function compareVersions(a?: string | null, b?: string | null): number | null {
  const va = parseSemVer(a);
  const vb = parseSemVer(b);
  if (!va || !vb) return null;
  return compareSemVer(va, vb);
}

export function formatVersionDisplay(raw?: string | null): string {
  const norm = normalizeVersion(raw);
  if (!norm) return "未上报";
  if (parseSemVer(norm)) return `v${norm}`;
  return norm;
}

export function formatBytes(bytes?: number | null): string {
  if (typeof bytes !== "number" || !Number.isFinite(bytes) || bytes < 0) {
    return "--";
  }
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`;
  return `${(bytes / (1024 * 1024)).toFixed(2)} MiB`;
}

export function formatSelfUpdateReason(reason?: string | null): string {
  switch ((reason ?? "").trim()) {
    case "disabled_by_config":
      return "节点已在本地显式关闭远程自更新";
    case "unsupported_os":
      return "当前仅支持 Linux 节点远程自更新";
    case "container_environment":
      return "容器化节点请通过更新容器镜像升级";
    case "no_service_manager":
      return "节点非 systemd 托管，避免退出后无法自动拉起";
    case "binary_dir_not_writable":
      return "二进制目录不可写（例如非 root --user 模式启用了 ProtectSystem=full），请使用手动原地升级";
    case "state_dir_not_writable":
      return "Agent 状态/配置目录不可写，无法持久化防变砖回滚状态";
    default:
      return reason?.trim() || "节点当前未开放远程自更新";
  }
}

export function classifyNodeVersion(
  node: ComparableNodeVersionInfo,
  releases?: ComparableReleaseCatalog | null,
  serverVersion?: string | null
): NodeVersionComparison {
  const effectiveArch = (node.arch ?? "").trim().toLowerCase();
  let effectiveOS = (node.os_name ?? "").trim().toLowerCase();
  if (!effectiveOS && (effectiveArch === "amd64" || effectiveArch === "arm64")) {
    effectiveOS = "linux";
  }

  let targetVersion = "";
  let hasAsset = false;
  let assetSigned = false;

  if (releases?.ready) {
    const matched = releases.assets.find(
      (a) =>
        a.os.toLowerCase() === effectiveOS &&
        a.arch.toLowerCase() === effectiveArch
    );
    if (matched) {
      targetVersion = normalizeVersion(matched.version);
      hasAsset = true;
      assetSigned = Boolean(matched.signed);
    } else if (releases.target_version) {
      targetVersion = normalizeVersion(releases.target_version);
    }
  }
  if (!targetVersion) {
    targetVersion = normalizeVersion(serverVersion);
  }

  const nodeVer = normalizeVersion(node.agent_version);
  const cmp = compareVersions(nodeVer, targetVersion);
  if (cmp === null) {
    return {
      status: "dev_or_unknown",
      label: !nodeVer ? "版本未知" : "开发版 / 未知",
      shortLabel: !nodeVer ? "未知" : "开发版",
      tone: "slate",
      detail: !nodeVer
        ? "节点尚未上报 Agent 编译版本（请待节点上线或更新 Agent）"
        : "当前节点或中央端运行在开发版，不自动进行正式版比对",
      targetVersion,
      hasAsset,
      assetSigned,
      isBehind: false,
    };
  }

  if (cmp === 0) {
    return {
      status: "up_to_date",
      label: "已是最新",
      shortLabel: "已最新",
      tone: "emerald",
      detail: `节点版本与目标基准 ${formatVersionDisplay(targetVersion)} 一致`,
      targetVersion,
      hasAsset,
      assetSigned,
      isBehind: false,
    };
  }

  if (cmp > 0) {
    return {
      status: "ahead",
      label: "高于目标版",
      shortLabel: "领先",
      tone: "slate",
      detail: `节点版本 (${formatVersionDisplay(nodeVer)}) 高于当前对照版本 (${formatVersionDisplay(targetVersion)})`,
      targetVersion,
      hasAsset,
      assetSigned,
      isBehind: false,
    };
  }

  // Node is behind targetVersion (cmp < 0).
  const caps = Array.isArray(node.capabilities) ? node.capabilities : [];
  if (!caps.includes(CAP_SELF_UPDATE_V1)) {
    return {
      status: "legacy_manual",
      label: "旧版需手动升级",
      shortLabel: "需手动",
      tone: "amber",
      detail: `当前版本落后于 ${formatVersionDisplay(targetVersion)}，且该节点未上报 self_update_v1 远程自更新能力`,
      targetVersion,
      hasAsset,
      assetSigned,
      isBehind: true,
    };
  }

  if (node.self_update && !node.self_update.supported) {
    return {
      status: "self_update_disabled",
      label: "自更新受限",
      shortLabel: "已禁用",
      tone: "slate",
      detail: formatSelfUpdateReason(node.self_update.reason),
      targetVersion,
      hasAsset,
      assetSigned,
      isBehind: true,
    };
  }

  if (!hasAsset) {
    return {
      status: "asset_missing",
      label: "缺少对应架构包",
      shortLabel: "缺资产",
      tone: "amber",
      detail: `中央端尚未托管 ${effectiveOS || "linux"}/${effectiveArch || "unknown"} 的有效升级包，请放入 /data/downloads 并重新扫描`,
      targetVersion,
      hasAsset,
      assetSigned,
      isBehind: true,
    };
  }

  const verifyPolicy = (node.self_update?.verify_release_sig ?? "strict")
    .trim()
    .toLowerCase();
  if (!assetSigned && verifyPolicy !== VERIFY_SERVER_ONLY) {
    return {
      status: "unsigned_blocked",
      label: "未签名包受限",
      shortLabel: "未签名受限",
      tone: "amber",
      detail:
        "当前托管包未带离线发布签名（SHA256SUMS.sig），仅 server_only 节点可用；请改用官方签名发布包或调整节点本地策略",
      targetVersion,
      hasAsset,
      assetSigned,
      isBehind: true,
    };
  }

  return {
    status: "upgradable",
    label: `可升级至 ${formatVersionDisplay(targetVersion)}`,
    shortLabel: "可升级",
    tone: "blue",
    detail: `可升级至中央端托管的 ${formatVersionDisplay(targetVersion)} (${effectiveOS}/${effectiveArch})`,
    targetVersion,
    hasAsset,
    assetSigned,
    isBehind: true,
  };
}
