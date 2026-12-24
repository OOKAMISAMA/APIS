import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ChangeEvent,
  type FormEvent,
} from "react";
import {
  AlertTriangle,
  BookOpen,
  CheckCircle2,
  Download,
  Edit3,
  Eye,
  FileUp,
  Info,
  Loader2,
  Plus,
  RefreshCw,
  RotateCcw,
  Search,
  Tag,
  Trash2,
  Upload,
  X,
  XCircle,
} from "lucide-react";
import { SafeMarkdown } from "@/components/SafeMarkdown";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import {
  createSkill,
  deleteSkill,
  exportSkillMarkdown,
  importSkillMarkdown,
  listSkills,
  resetBuiltinSkill,
  setSkillEnabled,
  updateSkill,
  type ListSkillsQuery,
  type SkillDTO,
} from "./settingsApi";
import {
  computeTier0BudgetState,
  countRunes,
  createEmptySkillDraft,
  DEFAULT_MAX_ENABLED_SKILLS,
  DEFAULT_MAX_INDEX_RUNES,
  formatSkillAPIError,
  getSkillSourceMeta,
  getUtf8ByteLength,
  isSkillSlugConflictError,
  MAX_SKILL_BODY_RUNES,
  MAX_SKILL_DESCRIPTION_RUNES,
  MAX_SKILL_IMPORT_BYTES,
  MAX_SKILL_NAME_RUNES,
  MAX_SKILL_TAGS,
  parseSkillMarkdownPreview,
  parseTagsInput,
  validateImportPayloadSize,
  validateSkillFormDraft,
  type OpsSkillFilterTab,
  type SkillFormDraft,
} from "./opsSkillsHelpers";

const FILTER_TABS: readonly { key: OpsSkillFilterTab; label: string }[] = [
  { key: "all", label: "全部" },
  { key: "enabled", label: "已启用" },
  { key: "builtin", label: "内置模板" },
  { key: "custom", label: "自定义" },
];

const SAMPLE_SKILL_MARKDOWN = `---
slug: nginx-502-triage
name: Nginx 502 上游故障排查
description: 当站点出现 502 Bad Gateway 时，按此只读流程排查上游端口、连接池与错误日志
tags:
  - nginx
  - http
  - triage
---

# 排查目标

定位 Nginx 502 Bad Gateway 对应的上游进程、端口监听与超时根因。

## 排查步骤

1. 检查 Nginx 错误日志尾部 50 行：\`tail -n 50 /var/log/nginx/error.log\`
2. 检查上游端口监听与连接态：\`ss -lntp\`
3. 核查上游服务进程状态：\`systemctl status <upstream-service> --no-pager\`
`;

function triggerMarkdownDownload(filename: string, content: string): void {
  if (typeof document === "undefined" || typeof URL === "undefined") return;
  const blob = new Blob([content], { type: "text/markdown;charset=utf-8" });
  const objectUrl = URL.createObjectURL(blob);
  const anchor = document.createElement("a");
  anchor.href = objectUrl;
  anchor.download = filename;
  anchor.style.display = "none";
  document.body.appendChild(anchor);
  anchor.click();
  document.body.removeChild(anchor);
  setTimeout(() => URL.revokeObjectURL(objectUrl), 1000);
}

export function OpsSkillsSection() {
  const [skills, setSkills] = useState<SkillDTO[]>([]);
  const [budgetRaw, setBudgetRaw] = useState({
    enabledCount: 0,
    maxEnabledCount: DEFAULT_MAX_ENABLED_SKILLS,
    indexRunes: 0,
    maxIndexRunes: DEFAULT_MAX_INDEX_RUNES,
  });

  const [filterTab, setFilterTab] = useState<OpsSkillFilterTab>("all");
  const [searchInput, setSearchInput] = useState("");
  const [debouncedQuery, setDebouncedQuery] = useState("");
  const [activeTag, setActiveTag] = useState("");

  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [feedback, setFeedback] = useState<{
    tone: "emerald" | "amber" | "rose" | "blue";
    message: string;
  } | null>(null);

  const [togglingIds, setTogglingIds] = useState<Record<string, boolean>>({});
  const [exportingIds, setExportingIds] = useState<Record<string, boolean>>({});

  // Create / Edit Modal state
  const [editorMode, setEditorMode] = useState<"create" | "edit" | null>(null);
  const [editingSkill, setEditingSkill] = useState<SkillDTO | null>(null);
  const [draft, setDraft] = useState<SkillFormDraft>(() =>
    createEmptySkillDraft()
  );
  const [markdownView, setMarkdownView] = useState<"edit" | "preview">("edit");
  const [editorError, setEditorError] = useState<string | null>(null);
  const [editorSubmitting, setEditorSubmitting] = useState(false);

  // Import SKILL.md Modal state
  const [importOpen, setImportOpen] = useState(false);
  const [importText, setImportText] = useState("");
  const [importFileName, setImportFileName] = useState<string | null>(null);
  const [importFileSize, setImportFileSize] = useState<number | undefined>(
    undefined
  );
  const [overwriteSlug, setOverwriteSlug] = useState(false);
  const [importView, setImportView] = useState<"raw" | "preview">("raw");
  const [importError, setImportError] = useState<string | null>(null);
  const [importConflictHint, setImportConflictHint] = useState(false);
  const [importing, setImporting] = useState(false);
  const fileInputRef = useRef<HTMLInputElement | null>(null);

  // Confirmation dialogs
  const [resetTarget, setResetTarget] = useState<SkillDTO | null>(null);
  const [resetting, setResetting] = useState(false);
  const [deleteTarget, setDeleteTarget] = useState<SkillDTO | null>(null);
  const [deleting, setDeleting] = useState(false);

  // Debounce keyword query
  useEffect(() => {
    const timer = setTimeout(() => {
      setDebouncedQuery(searchInput.trim());
    }, 220);
    return () => clearTimeout(timer);
  }, [searchInput]);

  const buildQuery = useCallback((): ListSkillsQuery => {
    const q: ListSkillsQuery = {};
    if (filterTab === "enabled") {
      q.enabled = true;
    } else if (filterTab === "builtin") {
      q.source = "builtin";
    } else if (filterTab === "custom") {
      q.source = "custom";
    }
    if (activeTag.trim()) {
      q.tag = activeTag.trim();
    }
    if (debouncedQuery) {
      q.q = debouncedQuery;
    }
    return q;
  }, [filterTab, activeTag, debouncedQuery]);

  const loadSkills = useCallback(
    async (signal?: AbortSignal) => {
      setLoading(true);
      setError(null);
      try {
        const res = await listSkills(buildQuery(), signal);
        if (signal?.aborted) return;
        setSkills(res.items ?? []);
        setBudgetRaw({
          enabledCount: res.enabled_count ?? 0,
          maxEnabledCount: res.max_enabled_count ?? DEFAULT_MAX_ENABLED_SKILLS,
          indexRunes: res.index_runes ?? 0,
          maxIndexRunes: res.max_index_runes ?? DEFAULT_MAX_INDEX_RUNES,
        });
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        setError(formatSkillAPIError(err, "加载运维技能库失败，请稍后重试"));
      } finally {
        if (!signal?.aborted) {
          setLoading(false);
        }
      }
    },
    [buildQuery]
  );

  useEffect(() => {
    const controller = new AbortController();
    void loadSkills(controller.signal);
    return () => controller.abort();
  }, [loadSkills]);

  // Escape key & scroll lock for modals
  const anyModalOpen = Boolean(
    editorMode || importOpen || resetTarget || deleteTarget
  );

  useEffect(() => {
    if (!anyModalOpen) return undefined;
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      if (deleteTarget && !deleting) {
        setDeleteTarget(null);
      } else if (resetTarget && !resetting) {
        setResetTarget(null);
      } else if (importOpen && !importing) {
        setImportOpen(false);
      } else if (editorMode && !editorSubmitting) {
        setEditorMode(null);
        setEditingSkill(null);
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => {
      document.body.style.overflow = prevOverflow;
      window.removeEventListener("keydown", onKeyDown);
    };
  }, [
    anyModalOpen,
    deleteTarget,
    deleting,
    resetTarget,
    resetting,
    importOpen,
    importing,
    editorMode,
    editorSubmitting,
  ]);

  const budget = useMemo(
    () => computeTier0BudgetState(budgetRaw),
    [budgetRaw]
  );

  const parsedDraftTags = useMemo(
    () => parseTagsInput(draft.tagsText),
    [draft.tagsText]
  );
  const nameRunes = useMemo(() => countRunes(draft.name.trim()), [draft.name]);
  const descRunes = useMemo(
    () => countRunes(draft.description.replace(/\r\n|\r|\n/g, " ").trim()),
    [draft.description]
  );
  const bodyRunes = useMemo(
    () => countRunes(draft.bodyMarkdown.replace(/\r\n/g, "\n")),
    [draft.bodyMarkdown]
  );

  const importBytes = useMemo(
    () => getUtf8ByteLength(importText),
    [importText]
  );
  const importPreview = useMemo(
    () => (importText.trim() ? parseSkillMarkdownPreview(importText) : null),
    [importText]
  );

  // =========================================================================
  // Actions
  // =========================================================================

  const handleToggleEnabled = async (skill: SkillDTO) => {
    const nextEnabled = !skill.enabled;
    if (nextEnabled && !budget.canEnableMore) {
      setFeedback({
        tone: "amber",
        message:
          "已达到 Tier 0 索引预算上限（50 条或 4,000 runes），请先关闭其他技能后再启用。",
      });
      return;
    }

    setTogglingIds((prev) => ({ ...prev, [skill.id]: true }));
    setFeedback(null);
    try {
      await setSkillEnabled(skill.id, nextEnabled);
      setFeedback({
        tone: "emerald",
        message: nextEnabled
          ? `已启用运维技能「${skill.name}」（${skill.slug}），将自动注入后续新会话的 Tier 0 目录`
          : `已停用运维技能「${skill.name}」（${skill.slug}）`,
      });
      await loadSkills();
    } catch (err) {
      setFeedback({
        tone: "rose",
        message: formatSkillAPIError(err, "切换技能启停状态失败"),
      });
    } finally {
      setTogglingIds((prev) => {
        const next = { ...prev };
        delete next[skill.id];
        return next;
      });
    }
  };

  const handleOpenCreate = () => {
    setEditorMode("create");
    setEditingSkill(null);
    setDraft(createEmptySkillDraft());
    setMarkdownView("edit");
    setEditorError(null);
  };

  const handleOpenEdit = (skill: SkillDTO) => {
    setEditorMode("edit");
    setEditingSkill(skill);
    setDraft({
      slug: skill.slug,
      name: skill.name,
      description: skill.description,
      tagsText: (skill.tags ?? []).join(", "),
      bodyMarkdown: skill.body_markdown,
      enabled: skill.enabled,
    });
    setMarkdownView("edit");
    setEditorError(null);
  };

  const handleSubmitEditor = async (event: FormEvent) => {
    event.preventDefault();
    if (!editorMode) return;
    setEditorError(null);

    const isBuiltin = editingSkill?.source === "builtin";
    const validated = validateSkillFormDraft(draft, {
      mode: editorMode,
      isBuiltin,
    });
    if (!validated.ok) {
      setEditorError(validated.error);
      return;
    }

    setEditorSubmitting(true);
    try {
      if (editorMode === "create") {
        const created = await createSkill(validated.createPayload);
        setEditorMode(null);
        setEditingSkill(null);
        setFeedback({
          tone: "emerald",
          message: `已创建运维技能「${created.name}」（${created.slug}）`,
        });
      } else if (editingSkill) {
        const updated = await updateSkill(
          editingSkill.id,
          validated.updatePayload
        );
        setEditorMode(null);
        setEditingSkill(null);
        setFeedback({
          tone: "emerald",
          message: `已更新运维技能「${updated.name}」（${updated.slug}）`,
        });
      }
      await loadSkills();
    } catch (err) {
      setEditorError(formatSkillAPIError(err, "保存运维技能失败"));
    } finally {
      setEditorSubmitting(false);
    }
  };

  const handleExport = async (skill: SkillDTO) => {
    setExportingIds((prev) => ({ ...prev, [skill.id]: true }));
    setFeedback(null);
    try {
      const result = await exportSkillMarkdown(skill.id, skill.slug);
      triggerMarkdownDownload(result.filename, result.content);
      setFeedback({
        tone: "blue",
        message: `已导出 ${result.filename}`,
      });
    } catch (err) {
      setFeedback({
        tone: "rose",
        message: formatSkillAPIError(err, "导出 SKILL.md 失败"),
      });
    } finally {
      setExportingIds((prev) => {
        const next = { ...prev };
        delete next[skill.id];
        return next;
      });
    }
  };

  const handleOpenImport = () => {
    setImportOpen(true);
    setImportText("");
    setImportFileName(null);
    setImportFileSize(undefined);
    setOverwriteSlug(false);
    setImportView("raw");
    setImportError(null);
    setImportConflictHint(false);
  };

  const handleSelectImportFile = async (event: ChangeEvent<HTMLInputElement>) => {
    const file = event.target.files?.[0];
    event.target.value = "";
    if (!file) return;

    setImportError(null);
    setImportConflictHint(false);

    if (file.size > MAX_SKILL_IMPORT_BYTES) {
      setImportFileName(file.name);
      setImportFileSize(file.size);
      setImportError(
        `文件「${file.name}」大小为 ${(file.size / 1024).toFixed(1)} KiB，超过 64 KiB 导入上限，请精简后重试。`
      );
      return;
    }

    try {
      const content = await file.text();
      setImportFileName(file.name);
      setImportFileSize(file.size);
      setImportText(content);
      const sizeCheck = validateImportPayloadSize(content, file.size);
      if (!sizeCheck.ok) {
        setImportError(sizeCheck.error);
      }
    } catch {
      setImportError(`读取文件「${file.name}」失败，请重试或直接粘贴原文`);
    }
  };

  const handleSubmitImport = async (event: FormEvent) => {
    event.preventDefault();
    setImportError(null);
    setImportConflictHint(false);

    const sizeCheck = validateImportPayloadSize(importText, importFileSize);
    if (!sizeCheck.ok) {
      setImportError(sizeCheck.error);
      return;
    }

    setImporting(true);
    try {
      const imported = await importSkillMarkdown({
        markdown: importText,
        overwrite_slug: overwriteSlug,
      });
      setImportOpen(false);
      setFeedback({
        tone: "emerald",
        message: `已导入运维技能「${imported.name}」（${imported.slug}），当前默认处于禁用状态，核验后可手动开启。`,
      });
      await loadSkills();
    } catch (err) {
      if (isSkillSlugConflictError(err)) {
        setImportConflictHint(true);
      }
      setImportError(formatSkillAPIError(err, "导入 SKILL.md 失败"));
    } finally {
      setImporting(false);
    }
  };

  const handleConfirmResetBuiltin = async () => {
    if (!resetTarget) return;
    setResetting(true);
    setFeedback(null);
    try {
      const restored = await resetBuiltinSkill(resetTarget.id);
      setResetTarget(null);
      setFeedback({
        tone: "emerald",
        message: `已将内置模板「${restored.name}」（${restored.slug}）恢复为默认内容（启停状态已保留）`,
      });
      await loadSkills();
    } catch (err) {
      setFeedback({
        tone: "rose",
        message: formatSkillAPIError(err, "恢复默认模板失败"),
      });
      setResetTarget(null);
    } finally {
      setResetting(false);
    }
  };

  const handleConfirmDelete = async () => {
    if (!deleteTarget) return;
    setDeleting(true);
    setFeedback(null);
    try {
      await deleteSkill(deleteTarget.id);
      const deletedName = deleteTarget.name;
      const deletedSlug = deleteTarget.slug;
      setDeleteTarget(null);
      setFeedback({
        tone: "amber",
        message: `已删除运维技能「${deletedName}」（${deletedSlug}）`,
      });
      await loadSkills();
    } catch (err) {
      setFeedback({
        tone: "rose",
        message: formatSkillAPIError(err, "删除运维技能失败"),
      });
      setDeleteTarget(null);
    } finally {
      setDeleting(false);
    }
  };

  const budgetBarColor =
    budget.tone === "rose"
      ? "bg-rose-500"
      : budget.tone === "amber"
        ? "bg-amber-500"
        : "bg-emerald-500";

  return (
    <div data-testid="ops-skills-section" className="space-y-5">
      {/* Header */}
      <div className="flex flex-col gap-3 border-b border-border pb-4 sm:flex-row sm:items-start sm:justify-between">
        <div className="min-w-0">
          <div className="flex items-center gap-2">
            <BookOpen
              className="h-5 w-5 shrink-0 text-primary"
              aria-hidden="true"
            />
            <h2 className="text-base font-semibold text-foreground sm:text-lg">
              运维技能库（Ops Skills）
            </h2>
          </div>
          <p className="mt-1 text-xs leading-relaxed text-muted-foreground">
            管理按需加载的场景化只读排障 SOP（与「全局运维偏好」始终生效的通用习惯分离）。所有技能仅为声明式建议文档，绝不修改 Shell AST 安全红线或节点权限。
          </p>
        </div>

        <div className="flex shrink-0 flex-wrap items-center gap-2">
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => void loadSkills()}
            disabled={loading}
            data-testid="ops-skills-refresh-btn"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <RefreshCw
              className={cn("h-3.5 w-3.5", loading && "animate-spin")}
            />
            <span>刷新</span>
          </Button>

          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={handleOpenImport}
            data-testid="ops-skills-import-btn"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <Upload className="h-3.5 w-3.5" />
            <span>导入 SKILL.md</span>
          </Button>

          <Button
            type="button"
            size="sm"
            onClick={handleOpenCreate}
            data-testid="ops-skills-create-btn"
            className="min-h-[44px] gap-1.5 md:min-h-[36px]"
          >
            <Plus className="h-4 w-4" />
            <span>新建技能</span>
          </Button>
        </div>
      </div>

      {/* Tier 0 Index Budget Banner */}
      <section
        data-testid="ops-skills-budget-bar"
        data-budget-tone={budget.tone}
        className={cn(
          "space-y-3 rounded-xl border p-4",
          budget.atLimit
            ? "border-rose-500/45 bg-rose-500/[0.06] dark:bg-rose-950/20"
            : budget.nearLimit
              ? "border-amber-500/45 bg-amber-500/[0.06] dark:bg-amber-950/20"
              : "border-border bg-muted/25"
        )}
      >
        <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
          <div className="flex items-center gap-2">
            {budget.atLimit ? (
              <AlertTriangle className="h-4 w-4 shrink-0 text-rose-600 dark:text-rose-400" />
            ) : budget.nearLimit ? (
              <AlertTriangle className="h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" />
            ) : (
              <Info className="h-4 w-4 shrink-0 text-blue-600 dark:text-blue-400" />
            )}
            <span className="text-xs font-semibold text-foreground">
              Tier 0 索引预算
            </span>
          </div>

          <div className="flex flex-wrap items-center gap-x-4 gap-y-1 font-mono text-xs">
            <span
              data-testid="budget-enabled-count"
              className={cn(
                budget.countAtLimit
                  ? "font-semibold text-rose-700 dark:text-rose-300"
                  : budget.countNearLimit
                    ? "font-semibold text-amber-700 dark:text-amber-300"
                    : "text-foreground"
              )}
            >
              已启用 {budget.enabledCount} / {budget.maxEnabledCount} 条
            </span>
            <span
              data-testid="budget-index-runes"
              className={cn(
                budget.runesAtLimit
                  ? "font-semibold text-rose-700 dark:text-rose-300"
                  : budget.runesNearLimit
                    ? "font-semibold text-amber-700 dark:text-amber-300"
                    : "text-foreground"
              )}
            >
              索引字符 {budget.indexRunes.toLocaleString()} /{" "}
              {budget.maxIndexRunes.toLocaleString()} runes
            </span>
          </div>
        </div>

        {/* Dual Progress Bars */}
        <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
          <div className="space-y-1">
            <div className="flex items-center justify-between text-[11px] text-muted-foreground">
              <span>启用条目配额</span>
              <span className="font-mono">
                {Math.round(budget.countRatio * 100)}%
              </span>
            </div>
            <div className="h-2 w-full overflow-hidden rounded-full bg-muted">
              <div
                className={cn(
                  "h-full rounded-full transition-all duration-300",
                  budget.countAtLimit
                    ? "bg-rose-500"
                    : budget.countNearLimit
                      ? "bg-amber-500"
                      : budgetBarColor
                )}
                style={{ width: `${Math.round(budget.countRatio * 100)}%` }}
              />
            </div>
          </div>

          <div className="space-y-1">
            <div className="flex items-center justify-between text-[11px] text-muted-foreground">
              <span>Tier 0 索引字符预算</span>
              <span className="font-mono">
                {Math.round(budget.runesRatio * 100)}%
              </span>
            </div>
            <div className="h-2 w-full overflow-hidden rounded-full bg-muted">
              <div
                className={cn(
                  "h-full rounded-full transition-all duration-300",
                  budget.runesAtLimit
                    ? "bg-rose-500"
                    : budget.runesNearLimit
                      ? "bg-amber-500"
                      : budgetBarColor
                )}
                style={{ width: `${Math.round(budget.runesRatio * 100)}%` }}
              />
            </div>
          </div>
        </div>

        <p className="text-[11px] leading-relaxed text-muted-foreground">
          预装模板默认关闭，启用后仅将极简索引注入新会话，正文由 AI 按需拉取，不浪费缓存。
          {budget.atLimit && (
            <span
              data-testid="budget-limit-warning"
              className="ml-1 font-semibold text-rose-700 dark:text-rose-300"
            >
              当前已达索引预算上限，新增启用开关已锁定，请先关闭或精简已有技能。
            </span>
          )}
          {budget.nearLimit && (
            <span
              data-testid="budget-near-warning"
              className="ml-1 font-semibold text-amber-700 dark:text-amber-300"
            >
              接近 Tier 0 索引预算上限，建议仅启用高频核心 SOP。
            </span>
          )}
        </p>
      </section>

      {/* Feedback Banner */}
      {feedback && (
        <div
          role="status"
          data-testid="ops-skills-feedback"
          className={cn(
            "flex items-start justify-between gap-3 rounded-lg border px-3.5 py-2.5 text-xs",
            SEMANTIC_STYLES[feedback.tone].bg,
            SEMANTIC_STYLES[feedback.tone].border,
            SEMANTIC_STYLES[feedback.tone].text
          )}
        >
          <div className="flex items-start gap-2">
            {feedback.tone === "emerald" ? (
              <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0" />
            ) : feedback.tone === "rose" ? (
              <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
            ) : feedback.tone === "amber" ? (
              <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
            ) : (
              <Info className="mt-0.5 h-4 w-4 shrink-0" />
            )}
            <span className="leading-relaxed">{feedback.message}</span>
          </div>
          <button
            type="button"
            onClick={() => setFeedback(null)}
            aria-label="关闭提示"
            className="shrink-0 opacity-75 hover:opacity-100"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>
      )}

      {/* Filter Tabs + Search Input */}
      <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
        <div
          role="tablist"
          aria-label="运维技能筛选"
          className="flex flex-wrap items-center gap-1.5"
        >
          {FILTER_TABS.map((tab) => {
            const active = filterTab === tab.key;
            return (
              <button
                key={tab.key}
                type="button"
                role="tab"
                aria-selected={active}
                onClick={() => setFilterTab(tab.key)}
                data-testid={`ops-skills-filter-${tab.key}`}
                className={cn(
                  "inline-flex min-h-[44px] items-center rounded-lg border px-3 text-xs font-medium transition-colors md:min-h-[34px]",
                  active
                    ? "border-primary/50 bg-primary/15 text-primary dark:text-blue-300"
                    : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
                )}
              >
                {tab.label}
              </button>
            );
          })}
          {activeTag && (
            <button
              type="button"
              onClick={() => setActiveTag("")}
              data-testid="ops-skills-clear-tag-btn"
              className="inline-flex min-h-[44px] items-center gap-1 rounded-full border border-blue-500/40 bg-blue-500/15 px-2.5 text-xs font-medium text-blue-700 hover:bg-blue-500/20 dark:text-blue-300 md:min-h-[30px]"
            >
              <Tag className="h-3 w-3" />
              <span className="font-mono">{activeTag}</span>
              <X className="h-3 w-3" />
            </button>
          )}
        </div>

        <div className="relative w-full sm:w-64">
          <Search className="pointer-events-none absolute left-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
          <input
            type="search"
            value={searchInput}
            onChange={(e) => setSearchInput(e.target.value)}
            placeholder="搜索 slug / 名称 / 简介..."
            aria-label="搜索运维技能"
            data-testid="ops-skills-search-input"
            className="h-11 w-full rounded-lg border border-input bg-background pl-8 pr-3 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
          />
        </div>
      </div>

      {/* Error State */}
      {error && (
        <div
          role="alert"
          className="flex flex-col items-start justify-between gap-3 rounded-xl border border-rose-500/40 bg-rose-500/10 p-4 text-xs text-rose-700 dark:text-rose-300 sm:flex-row sm:items-center"
        >
          <div className="flex items-center gap-2">
            <XCircle className="h-4 w-4 shrink-0" />
            <span>{error}</span>
          </div>
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => void loadSkills()}
            className="min-h-[44px] border-rose-500/40 md:min-h-[34px]"
          >
            重新加载
          </Button>
        </div>
      )}

      {/* Skill List */}
      {loading && skills.length === 0 ? (
        <div className="flex items-center justify-center gap-2 py-16 text-sm text-muted-foreground">
          <Loader2 className="h-5 w-5 animate-spin text-primary" />
          <span>正在加载运维技能库...</span>
        </div>
      ) : skills.length === 0 ? (
        <div
          data-testid="ops-skills-empty"
          className="flex flex-col items-center justify-center gap-3 rounded-xl border border-dashed border-border bg-muted/20 px-4 py-14 text-center"
        >
          <div className="flex h-12 w-12 items-center justify-center rounded-full border border-border bg-card text-muted-foreground">
            <BookOpen className="h-5 w-5" />
          </div>
          <div className="max-w-md space-y-1">
            <p className="text-sm font-medium text-foreground">
              {filterTab !== "all" || debouncedQuery || activeTag
                ? "没有匹配的运维技能"
                : "暂无运维技能"}
            </p>
            <p className="text-xs leading-relaxed text-muted-foreground">
              {filterTab !== "all" || debouncedQuery || activeTag
                ? "尝试切换筛选分类、清除标签或修改关键词重新查询。"
                : "点击「新建技能」编写排障 SOP，或点击「导入 SKILL.md」直接导入标准模板。"}
            </p>
          </div>
          {(filterTab !== "all" || debouncedQuery || activeTag) && (
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => {
                setFilterTab("all");
                setSearchInput("");
                setActiveTag("");
              }}
              className="mt-1 min-h-[44px] md:min-h-[34px]"
            >
              重置筛选条件
            </Button>
          )}
        </div>
      ) : (
        <div className="space-y-3" data-testid="ops-skills-list">
          {skills.map((skill) => {
            const sourceMeta = getSkillSourceMeta(skill.source);
            const isToggling = Boolean(togglingIds[skill.id]);
            const isExporting = Boolean(exportingIds[skill.id]);
            const disableEnableSwitch = !skill.enabled && !budget.canEnableMore;

            return (
              <article
                key={skill.id}
                data-testid={`ops-skill-card-${skill.slug}`}
                className={cn(
                  "min-w-0 rounded-xl border bg-background/60 p-4 transition-colors",
                  skill.enabled
                    ? "border-emerald-500/45 bg-emerald-500/[0.03] dark:bg-emerald-950/15"
                    : "border-border"
                )}
              >
                <div className="flex flex-col gap-3 lg:flex-row lg:items-start lg:justify-between">
                  {/* Left Info */}
                  <div className="min-w-0 flex-1 space-y-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <h3 className="text-sm font-semibold text-foreground">
                        {skill.name}
                      </h3>
                      <code
                        data-testid={`ops-skill-slug-${skill.slug}`}
                        className="rounded border border-border bg-muted/60 px-2 py-0.5 font-mono text-[11px] text-foreground"
                      >
                        {skill.slug}
                      </code>
                      <span
                        data-testid={`ops-skill-source-${skill.slug}`}
                        className={cn(
                          "inline-flex items-center rounded-full px-2 py-0.5 text-[11px] font-medium",
                          sourceMeta.badgeClass
                        )}
                      >
                        {sourceMeta.label}
                      </span>
                      <span
                        className={cn(
                          "inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-medium",
                          skill.enabled
                            ? SEMANTIC_STYLES.emerald.badge
                            : SEMANTIC_STYLES.slate.badge
                        )}
                      >
                        <span
                          className={cn(
                            "h-1.5 w-1.5 rounded-full",
                            skill.enabled
                              ? SEMANTIC_STYLES.emerald.dot
                              : SEMANTIC_STYLES.slate.dot
                          )}
                        />
                        {skill.enabled ? "已启用" : "未启用"}
                      </span>
                    </div>

                    <p className="break-words text-xs leading-relaxed text-muted-foreground">
                      {skill.description}
                    </p>

                    {skill.tags && skill.tags.length > 0 && (
                      <div className="flex flex-wrap items-center gap-1.5 pt-0.5">
                        {skill.tags.map((tag) => (
                          <button
                            key={tag}
                            type="button"
                            onClick={() =>
                              setActiveTag((prev) => (prev === tag ? "" : tag))
                            }
                            title={`按标签 "${tag}" 筛选`}
                            className={cn(
                              "inline-flex items-center rounded border px-1.5 py-0.5 font-mono text-[10px] transition-colors",
                              activeTag === tag
                                ? "border-primary/50 bg-primary/15 text-primary dark:text-blue-300"
                                : "border-border/80 bg-muted/40 text-muted-foreground hover:border-primary/40 hover:text-foreground"
                            )}
                          >
                            #{tag}
                          </button>
                        ))}
                      </div>
                    )}
                  </div>

                  {/* Right Controls: Switch + Action Buttons */}
                  <div className="flex shrink-0 flex-col gap-2.5 sm:flex-row sm:flex-wrap sm:items-center lg:justify-end">
                    {/* Enable/Disable Switch */}
                    <label
                      className={cn(
                        "inline-flex min-h-[44px] items-center gap-2 rounded-lg border border-border bg-card px-3 py-1.5 text-xs md:min-h-[34px]",
                        disableEnableSwitch
                          ? "cursor-not-allowed opacity-60"
                          : "cursor-pointer"
                      )}
                      title={
                        disableEnableSwitch
                          ? "已达到 Tier 0 索引预算上限（50 条或 4,000 runes），请先关闭其他技能"
                          : skill.enabled
                            ? "点击停用该运维技能"
                            : "点击启用该运维技能并注入新会话索引"
                      }
                    >
                      <button
                        type="button"
                        role="switch"
                        aria-checked={skill.enabled}
                        aria-label={`切换 ${skill.name} 启用状态`}
                        disabled={isToggling || disableEnableSwitch}
                        onClick={() => void handleToggleEnabled(skill)}
                        data-testid={`ops-skill-switch-${skill.slug}`}
                        className={cn(
                          "relative inline-flex h-5 w-9 shrink-0 items-center rounded-full border transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-50",
                          skill.enabled
                            ? "border-emerald-600 bg-emerald-600"
                            : "border-input bg-muted"
                        )}
                      >
                        <span
                          className={cn(
                            "pointer-events-none block h-4 w-4 rounded-full bg-white shadow-sm transition-transform",
                            skill.enabled ? "translate-x-4" : "translate-x-0.5"
                          )}
                        />
                      </button>
                      <span className="select-none font-medium text-foreground">
                        {isToggling
                          ? "处理中..."
                          : skill.enabled
                            ? "已启用"
                            : "已关闭"}
                      </span>
                    </label>

                    <div className="flex flex-wrap items-center gap-1.5">
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        onClick={() => handleOpenEdit(skill)}
                        data-testid={`ops-skill-edit-${skill.slug}`}
                        className="min-h-[44px] gap-1.5 md:min-h-[34px]"
                      >
                        <Edit3 className="h-3.5 w-3.5" />
                        <span>编辑</span>
                      </Button>

                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        disabled={isExporting}
                        onClick={() => void handleExport(skill)}
                        data-testid={`ops-skill-export-${skill.slug}`}
                        className="min-h-[44px] gap-1.5 md:min-h-[34px]"
                      >
                        {isExporting ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                        ) : (
                          <Download className="h-3.5 w-3.5" />
                        )}
                        <span>导出 .md</span>
                      </Button>

                      {skill.source === "builtin" ? (
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          onClick={() => setResetTarget(skill)}
                          data-testid={`ops-skill-reset-${skill.slug}`}
                          className="min-h-[44px] gap-1.5 border-amber-500/40 text-amber-700 hover:bg-amber-500/10 hover:text-amber-800 dark:text-amber-300 dark:hover:text-amber-200 md:min-h-[34px]"
                        >
                          <RotateCcw className="h-3.5 w-3.5" />
                          <span>恢复默认</span>
                        </Button>
                      ) : (
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          onClick={() => setDeleteTarget(skill)}
                          data-testid={`ops-skill-delete-${skill.slug}`}
                          className="min-h-[44px] gap-1.5 border-rose-500/40 text-rose-700 hover:bg-rose-500/10 hover:text-rose-800 dark:text-rose-300 dark:hover:text-rose-200 md:min-h-[34px]"
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                          <span>删除</span>
                        </Button>
                      )}
                    </div>
                  </div>
                </div>
              </article>
            );
          })}
        </div>
      )}

      {/* ================================================================== */}
      {/* Create / Edit Skill Modal                                          */}
      {/* ================================================================== */}
      {editorMode && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-4"
          role="dialog"
          aria-modal="true"
          aria-labelledby="ops-skill-editor-title"
          data-testid="ops-skill-editor-modal"
        >
          <div
            className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
            onClick={() => {
              if (!editorSubmitting) {
                setEditorMode(null);
                setEditingSkill(null);
              }
            }}
          />

          <div className="relative z-10 flex max-h-[92vh] w-full max-w-3xl flex-col overflow-hidden rounded-xl border border-border bg-card shadow-2xl">
            {/* Modal Header */}
            <div className="flex items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
              <div>
                <h3
                  id="ops-skill-editor-title"
                  className="text-base font-semibold text-foreground"
                >
                  {editorMode === "create"
                    ? "新建运维技能（Ops Skill）"
                    : `编辑运维技能：${editingSkill?.name ?? ""}`}
                </h3>
                <p className="mt-0.5 text-xs text-muted-foreground">
                  仅编写声明式只读排查指南（Markdown），禁止内嵌可执行脚本或试图绕过安全审批策略。
                </p>
              </div>
              <button
                type="button"
                disabled={editorSubmitting}
                onClick={() => {
                  setEditorMode(null);
                  setEditingSkill(null);
                }}
                aria-label="关闭技能编辑弹窗"
                className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground disabled:opacity-50 md:min-h-[36px] md:min-w-[36px]"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            {/* Modal Form */}
            <form
              onSubmit={(e) => void handleSubmitEditor(e)}
              className="flex min-h-0 flex-1 flex-col overflow-hidden"
            >
              <div className="flex-1 space-y-4 overflow-y-auto px-4 py-4 sm:px-5">
                {editorError && (
                  <div
                    role="alert"
                    data-testid="ops-skill-editor-error"
                    className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2.5 text-xs text-rose-700 dark:text-rose-300"
                  >
                    <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
                    <span>{editorError}</span>
                  </div>
                )}

                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  {/* Slug */}
                  <label className="flex flex-col gap-1.5">
                    <span className="text-xs font-medium text-foreground">
                      唯一标识（slug）{" "}
                      <span className="text-rose-600 dark:text-rose-400">*</span>
                    </span>
                    <input
                      type="text"
                      value={draft.slug}
                      disabled={editingSkill?.source === "builtin"}
                      onChange={(e) =>
                        setDraft((prev) => ({
                          ...prev,
                          slug: e.target.value,
                        }))
                      }
                      maxLength={64}
                      placeholder="例如：linux-tcp-timeout-triage"
                      data-testid="skill-form-slug"
                      className="h-11 rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring disabled:cursor-not-allowed disabled:opacity-60 md:h-9"
                    />
                    <span className="text-[11px] text-muted-foreground">
                      {editingSkill?.source === "builtin"
                        ? "预装内置模板的 slug 不可修改"
                        : "3–64 位小写字母、数字和连字符（kebab-case）"}
                    </span>
                  </label>

                  {/* Name */}
                  <label className="flex flex-col gap-1.5">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-xs font-medium text-foreground">
                        技能名称{" "}
                        <span className="text-rose-600 dark:text-rose-400">
                          *
                        </span>
                      </span>
                      <span
                        className={cn(
                          "font-mono text-[11px]",
                          nameRunes > MAX_SKILL_NAME_RUNES
                            ? "font-semibold text-rose-600 dark:text-rose-400"
                            : "text-muted-foreground"
                        )}
                      >
                        {nameRunes} / {MAX_SKILL_NAME_RUNES}
                      </span>
                    </div>
                    <input
                      type="text"
                      value={draft.name}
                      onChange={(e) =>
                        setDraft((prev) => ({ ...prev, name: e.target.value }))
                      }
                      placeholder="例如：Linux TCP 超时与重传诊断"
                      data-testid="skill-form-name"
                      className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                    />
                  </label>
                </div>

                {/* Description */}
                <label className="flex flex-col gap-1.5">
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-xs font-medium text-foreground">
                      极简场景简介（用于 Tier 0 索引）{" "}
                      <span className="text-rose-600 dark:text-rose-400">*</span>
                    </span>
                    <span
                      data-testid="skill-form-desc-counter"
                      className={cn(
                        "font-mono text-[11px]",
                        descRunes > MAX_SKILL_DESCRIPTION_RUNES
                          ? "font-semibold text-rose-600 dark:text-rose-400"
                          : "text-muted-foreground"
                      )}
                    >
                      {descRunes} / {MAX_SKILL_DESCRIPTION_RUNES} runes
                    </span>
                  </div>
                  <input
                    type="text"
                    value={draft.description}
                    onChange={(e) =>
                      setDraft((prev) => ({
                        ...prev,
                        description: e.target.value,
                      }))
                    }
                    placeholder="一句话说明何时应由 AI 调用此技能（单行文本，简洁精准）"
                    data-testid="skill-form-description"
                    className="h-11 rounded-lg border border-input bg-background px-3 text-xs text-foreground placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                  />
                </label>

                {/* Tags */}
                <div className="space-y-1.5">
                  <div className="flex items-center justify-between gap-2">
                    <label
                      htmlFor="skill-form-tags"
                      className="text-xs font-medium text-foreground"
                    >
                      标签（逗号分隔，可选）
                    </label>
                    <span
                      className={cn(
                        "font-mono text-[11px]",
                        parsedDraftTags.length > MAX_SKILL_TAGS
                          ? "font-semibold text-rose-600 dark:text-rose-400"
                          : "text-muted-foreground"
                      )}
                    >
                      {parsedDraftTags.length} / {MAX_SKILL_TAGS}
                    </span>
                  </div>
                  <input
                    id="skill-form-tags"
                    type="text"
                    value={draft.tagsText}
                    onChange={(e) =>
                      setDraft((prev) => ({
                        ...prev,
                        tagsText: e.target.value,
                      }))
                    }
                    placeholder="例如：linux, network, performance"
                    data-testid="skill-form-tags"
                    className="h-11 w-full rounded-lg border border-input bg-background px-3 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:h-9"
                  />
                  {parsedDraftTags.length > 0 && (
                    <div className="flex flex-wrap gap-1 pt-0.5">
                      {parsedDraftTags.map((tag) => (
                        <span
                          key={tag}
                          className="inline-flex items-center rounded border border-border bg-muted/50 px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground"
                        >
                          #{tag}
                        </span>
                      ))}
                    </div>
                  )}
                </div>

                {/* Enabled checkbox: create mode only; enable/disable for existing skills strictly uses PATCH switch */}
                {editorMode === "create" ? (
                  <label className="flex min-h-[44px] cursor-pointer items-center gap-2.5 rounded-lg border border-border bg-background/60 px-3 py-2 text-xs md:min-h-[38px]">
                    <input
                      type="checkbox"
                      checked={draft.enabled}
                      disabled={!draft.enabled && !budget.canEnableMore}
                      onChange={(e) =>
                        setDraft((prev) => ({
                          ...prev,
                          enabled: e.target.checked,
                        }))
                      }
                      data-testid="skill-form-enabled"
                      className="h-4 w-4 rounded border-input accent-primary"
                    />
                    <span className="text-foreground">
                      创建后立即启用此技能（将注入新建会话的 Tier 0 目录索引）
                    </span>
                  </label>
                ) : (
                  <p className="rounded-lg border border-border/70 bg-muted/25 px-3 py-2 text-xs text-muted-foreground">
                    启停状态由技能列表开关独立控制（PATCH），编辑并保存文案不会覆盖并发启停状态。
                  </p>
                )}

                {/* Markdown Editor / Preview */}
                <div className="overflow-hidden rounded-xl border border-border bg-background/60">
                  <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border bg-muted/25 px-3 py-2">
                    <div
                      role="tablist"
                      aria-label="SOP 正文编辑与预览切换"
                      className="inline-flex rounded-lg border border-border bg-background p-0.5"
                    >
                      <button
                        type="button"
                        role="tab"
                        aria-selected={markdownView === "edit"}
                        onClick={() => setMarkdownView("edit")}
                        data-testid="skill-md-tab-edit"
                        className={cn(
                          "inline-flex min-h-[44px] items-center gap-1.5 rounded-md px-3 text-xs font-medium transition-colors md:min-h-[30px]",
                          markdownView === "edit"
                            ? "bg-primary/15 text-primary dark:text-blue-300"
                            : "text-muted-foreground hover:text-foreground"
                        )}
                      >
                        <Edit3 className="h-3.5 w-3.5" />
                        <span>编辑 Markdown</span>
                      </button>
                      <button
                        type="button"
                        role="tab"
                        aria-selected={markdownView === "preview"}
                        onClick={() => setMarkdownView("preview")}
                        data-testid="skill-md-tab-preview"
                        className={cn(
                          "inline-flex min-h-[44px] items-center gap-1.5 rounded-md px-3 text-xs font-medium transition-colors md:min-h-[30px]",
                          markdownView === "preview"
                            ? "bg-primary/15 text-primary dark:text-blue-300"
                            : "text-muted-foreground hover:text-foreground"
                        )}
                      >
                        <Eye className="h-3.5 w-3.5" />
                        <span>安全预览</span>
                      </button>
                    </div>

                    <span
                      data-testid="skill-form-body-counter"
                      className={cn(
                        "font-mono text-xs",
                        bodyRunes > MAX_SKILL_BODY_RUNES
                          ? "font-semibold text-rose-600 dark:text-rose-400"
                          : bodyRunes > MAX_SKILL_BODY_RUNES * 0.85
                            ? "text-amber-700 dark:text-amber-300"
                            : "text-muted-foreground"
                      )}
                    >
                      {bodyRunes.toLocaleString()} /{" "}
                      {MAX_SKILL_BODY_RUNES.toLocaleString()} runes
                    </span>
                  </div>

                  {markdownView === "edit" ? (
                    <textarea
                      value={draft.bodyMarkdown}
                      onChange={(e) =>
                        setDraft((prev) => ({
                          ...prev,
                          bodyMarkdown: e.target.value,
                        }))
                      }
                      rows={12}
                      placeholder={
                        "# 排查目标\n说明此 SOP 适用的故障场景。\n\n## 只读取证步骤\n1. 查看指标或日志...\n2. 定位根因..."
                      }
                      aria-label="运维技能 SOP Markdown 正文"
                      data-testid="skill-form-body"
                      className="w-full resize-y bg-transparent p-3.5 font-mono text-xs leading-relaxed text-foreground placeholder:text-muted-foreground/70 focus:outline-none"
                    />
                  ) : (
                    <div
                      data-testid="skill-form-preview"
                      className="min-h-[260px] p-4"
                    >
                      <SafeMarkdown
                        content={draft.bodyMarkdown}
                        size="xs"
                        emptyFallback={
                          <div className="py-10 text-center text-xs text-muted-foreground">
                            暂无 SOP 正文内容，请切换到「编辑 Markdown」编写。
                          </div>
                        }
                      />
                    </div>
                  )}
                </div>
              </div>

              {/* Modal Footer */}
              <div className="flex flex-col-reverse gap-2 border-t border-border bg-card px-4 py-3 sm:flex-row sm:justify-end sm:px-5">
                <Button
                  type="button"
                  variant="outline"
                  disabled={editorSubmitting}
                  onClick={() => {
                    setEditorMode(null);
                    setEditingSkill(null);
                  }}
                  className="min-h-[44px] sm:min-h-[38px]"
                >
                  取消
                </Button>
                <Button
                  type="submit"
                  disabled={
                    editorSubmitting ||
                    nameRunes > MAX_SKILL_NAME_RUNES ||
                    descRunes > MAX_SKILL_DESCRIPTION_RUNES ||
                    bodyRunes > MAX_SKILL_BODY_RUNES
                  }
                  data-testid="skill-form-submit"
                  className="min-h-[44px] gap-1.5 sm:min-h-[38px]"
                >
                  {editorSubmitting && (
                    <Loader2 className="h-4 w-4 animate-spin" />
                  )}
                  <span>
                    {editorMode === "create" ? "创建技能" : "保存修改"}
                  </span>
                </Button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* ================================================================== */}
      {/* Import SKILL.md Modal                                              */}
      {/* ================================================================== */}
      {importOpen && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-4"
          role="dialog"
          aria-modal="true"
          aria-labelledby="ops-skill-import-title"
          data-testid="ops-skill-import-modal"
        >
          <div
            className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
            onClick={() => {
              if (!importing) setImportOpen(false);
            }}
          />

          <div className="relative z-10 flex max-h-[92vh] w-full max-w-2xl flex-col overflow-hidden rounded-xl border border-border bg-card shadow-2xl">
            <div className="flex items-start justify-between gap-3 border-b border-border px-4 py-3.5 sm:px-5">
              <div>
                <h3
                  id="ops-skill-import-title"
                  className="text-base font-semibold text-foreground"
                >
                  导入标准 SKILL.md
                </h3>
                <p className="mt-0.5 text-xs text-muted-foreground">
                  支持上传 <code className="font-mono">.md</code> 文件（最大 64 KiB）或直接粘贴含 YAML Frontmatter 的原文。
                </p>
              </div>
              <button
                type="button"
                disabled={importing}
                onClick={() => setImportOpen(false)}
                aria-label="关闭导入弹窗"
                className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground disabled:opacity-50 md:min-h-[36px] md:min-w-[36px]"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <form
              onSubmit={(e) => void handleSubmitImport(e)}
              className="flex min-h-0 flex-1 flex-col overflow-hidden"
            >
              <div className="flex-1 space-y-4 overflow-y-auto px-4 py-4 sm:px-5">
                {/* Default disabled notice */}
                <div className="flex items-start gap-2 rounded-lg border border-blue-500/35 bg-blue-500/10 px-3 py-2.5 text-xs text-blue-700 dark:text-blue-300">
                  <Info className="mt-0.5 h-4 w-4 shrink-0" />
                  <span>
                    安全提示：通过导入新增或覆盖的运维技能<strong>默认处于禁用状态</strong>，请检查正文确认无误后再手动启用。
                  </span>
                </div>

                {importError && (
                  <div
                    role="alert"
                    data-testid="ops-skill-import-error"
                    className={cn(
                      "flex items-start gap-2 rounded-lg border px-3 py-2.5 text-xs",
                      importConflictHint
                        ? "border-amber-500/45 bg-amber-500/10 text-amber-800 dark:text-amber-200"
                        : "border-rose-500/40 bg-rose-500/10 text-rose-700 dark:text-rose-300"
                    )}
                  >
                    {importConflictHint ? (
                      <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" />
                    ) : (
                      <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
                    )}
                    <span>{importError}</span>
                  </div>
                )}

                {/* File Upload Bar */}
                <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-dashed border-border bg-muted/20 p-3">
                  <div className="flex min-w-0 items-center gap-2 text-xs text-muted-foreground">
                    <FileUp className="h-4 w-4 shrink-0 text-primary" />
                    <span className="truncate">
                      {importFileName
                        ? `已选择文件：${importFileName}`
                        : "选择本地 .md 文件，或直接在下方粘贴 SKILL.md"}
                    </span>
                  </div>

                  <div className="flex items-center gap-2">
                    <input
                      ref={fileInputRef}
                      type="file"
                      accept=".md,.markdown,text/markdown,text/plain"
                      onChange={(e) => void handleSelectImportFile(e)}
                      className="hidden"
                      data-testid="skill-import-file-input"
                    />
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      onClick={() => fileInputRef.current?.click()}
                      className="min-h-[44px] gap-1.5 md:min-h-[32px]"
                    >
                      <Upload className="h-3.5 w-3.5" />
                      <span>选择 .md 文件</span>
                    </Button>
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      onClick={() => {
                        setImportText(SAMPLE_SKILL_MARKDOWN);
                        setImportFileName(null);
                        setImportFileSize(undefined);
                        setImportError(null);
                        setImportConflictHint(false);
                      }}
                      className="min-h-[44px] md:min-h-[32px]"
                    >
                      填入示例
                    </Button>
                  </div>
                </div>

                {/* Raw / Preview Tabs */}
                <div className="overflow-hidden rounded-xl border border-border bg-background/60">
                  <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border bg-muted/25 px-3 py-2">
                    <div
                      role="tablist"
                      aria-label="导入内容视图切换"
                      className="inline-flex rounded-lg border border-border bg-background p-0.5"
                    >
                      <button
                        type="button"
                        role="tab"
                        aria-selected={importView === "raw"}
                        onClick={() => setImportView("raw")}
                        data-testid="skill-import-tab-raw"
                        className={cn(
                          "inline-flex min-h-[44px] items-center gap-1.5 rounded-md px-3 text-xs font-medium transition-colors md:min-h-[30px]",
                          importView === "raw"
                            ? "bg-primary/15 text-primary dark:text-blue-300"
                            : "text-muted-foreground hover:text-foreground"
                        )}
                      >
                        <Edit3 className="h-3.5 w-3.5" />
                        <span>SKILL.md 原文</span>
                      </button>
                      <button
                        type="button"
                        role="tab"
                        aria-selected={importView === "preview"}
                        onClick={() => setImportView("preview")}
                        data-testid="skill-import-tab-preview"
                        className={cn(
                          "inline-flex min-h-[44px] items-center gap-1.5 rounded-md px-3 text-xs font-medium transition-colors md:min-h-[30px]",
                          importView === "preview"
                            ? "bg-primary/15 text-primary dark:text-blue-300"
                            : "text-muted-foreground hover:text-foreground"
                        )}
                      >
                        <Eye className="h-3.5 w-3.5" />
                        <span>解析预览</span>
                      </button>
                    </div>

                    <span
                      data-testid="skill-import-size-counter"
                      className={cn(
                        "font-mono text-xs",
                        importBytes > MAX_SKILL_IMPORT_BYTES
                          ? "font-semibold text-rose-600 dark:text-rose-400"
                          : "text-muted-foreground"
                      )}
                    >
                      {(importBytes / 1024).toFixed(1)} / 64.0 KiB
                    </span>
                  </div>

                  {importView === "raw" ? (
                    <textarea
                      value={importText}
                      onChange={(e) => {
                        setImportText(e.target.value);
                        setImportFileSize(undefined);
                        setImportError(null);
                        setImportConflictHint(false);
                      }}
                      rows={11}
                      placeholder={SAMPLE_SKILL_MARKDOWN}
                      aria-label="SKILL.md 原文输入框"
                      data-testid="skill-import-textarea"
                      className="w-full resize-y bg-transparent p-3.5 font-mono text-xs leading-relaxed text-foreground placeholder:text-muted-foreground/60 focus:outline-none"
                    />
                  ) : (
                    <div
                      data-testid="skill-import-preview"
                      className="min-h-[240px] space-y-3 p-4"
                    >
                      {!importPreview ? (
                        <p className="py-10 text-center text-xs text-muted-foreground">
                          请先选择文件或粘贴 SKILL.md 原文。
                        </p>
                      ) : importPreview.error ? (
                        <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 p-3 text-xs text-rose-700 dark:text-rose-300">
                          {importPreview.error}
                        </div>
                      ) : (
                        <>
                          <div className="space-y-1.5 rounded-lg border border-border bg-card p-3 text-xs">
                            <div className="flex flex-wrap items-center gap-2">
                              <span className="font-semibold text-foreground">
                                {importPreview.name || "(未填写名称)"}
                              </span>
                              <code className="rounded border border-border bg-muted/60 px-1.5 py-0.5 font-mono text-[11px] text-foreground">
                                {importPreview.slug || "(未填写 slug)"}
                              </code>
                            </div>
                            <p className="text-muted-foreground">
                              {importPreview.description || "(未填写简介)"}
                            </p>
                            {importPreview.tags.length > 0 && (
                              <div className="flex flex-wrap gap-1 pt-0.5">
                                {importPreview.tags.map((t) => (
                                  <span
                                    key={t}
                                    className="rounded border border-border bg-muted/40 px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground"
                                  >
                                    #{t}
                                  </span>
                                ))}
                              </div>
                            )}
                          </div>

                          {importPreview.warnings.length > 0 && (
                            <div className="space-y-1 rounded-lg border border-amber-500/40 bg-amber-500/10 p-3 text-xs text-amber-800 dark:text-amber-200">
                              <div className="font-semibold">前置校验提示：</div>
                              <ul className="list-disc space-y-0.5 pl-4">
                                {importPreview.warnings.map((w) => (
                                  <li key={w}>{w}</li>
                                ))}
                              </ul>
                            </div>
                          )}

                          <div className="rounded-lg border border-border bg-card p-3">
                            <SafeMarkdown
                              content={importPreview.bodyMarkdown}
                              size="xs"
                            />
                          </div>
                        </>
                      )}
                    </div>
                  )}
                </div>

                {/* Overwrite Slug Checkbox (Default OFF) */}
                <label
                  className={cn(
                    "flex min-h-[44px] cursor-pointer items-center gap-2.5 rounded-lg border px-3 py-2 text-xs md:min-h-[38px]",
                    importConflictHint
                      ? "border-amber-500/60 bg-amber-500/10 text-amber-900 dark:text-amber-200"
                      : "border-border bg-background/60 text-foreground"
                  )}
                >
                  <input
                    type="checkbox"
                    checked={overwriteSlug}
                    onChange={(e) => setOverwriteSlug(e.target.checked)}
                    data-testid="skill-import-overwrite-checkbox"
                    className="h-4 w-4 rounded border-input accent-primary"
                  />
                  <span>
                    覆盖同名 slug（<code className="font-mono">overwrite_slug</code>
                    ，默认关闭以防误覆盖已有技能）
                  </span>
                </label>
              </div>

              <div className="flex flex-col-reverse gap-2 border-t border-border bg-card px-4 py-3 sm:flex-row sm:justify-end sm:px-5">
                <Button
                  type="button"
                  variant="outline"
                  disabled={importing}
                  onClick={() => setImportOpen(false)}
                  className="min-h-[44px] sm:min-h-[38px]"
                >
                  取消
                </Button>
                <Button
                  type="submit"
                  disabled={
                    importing ||
                    !importText.trim() ||
                    importBytes > MAX_SKILL_IMPORT_BYTES
                  }
                  data-testid="skill-import-submit"
                  className="min-h-[44px] gap-1.5 sm:min-h-[38px]"
                >
                  {importing && <Loader2 className="h-4 w-4 animate-spin" />}
                  <span>导入技能（默认禁用）</span>
                </Button>
              </div>
            </form>
          </div>
        </div>
      )}

      {/* ================================================================== */}
      {/* Reset Builtin Confirmation Dialog                                  */}
      {/* ================================================================== */}
      {resetTarget && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center p-4"
          role="dialog"
          aria-modal="true"
          aria-labelledby="reset-skill-dialog-title"
          data-testid="ops-skill-reset-dialog"
        >
          <div
            className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
            onClick={() => {
              if (!resetting) setResetTarget(null);
            }}
          />
          <div className="relative z-10 w-full max-w-md rounded-xl border border-border bg-card p-5 shadow-2xl">
            <div className="flex items-start gap-3">
              <div className="mt-0.5 flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-amber-500/40 bg-amber-500/15 text-amber-700 dark:text-amber-300">
                <RotateCcw className="h-4 w-4" />
              </div>
              <div className="min-w-0 flex-1">
                <h3
                  id="reset-skill-dialog-title"
                  className="text-sm font-semibold text-foreground"
                >
                  恢复内置模板「{resetTarget.name}」为默认内容？
                </h3>
                <p className="mt-1.5 text-xs leading-relaxed text-muted-foreground">
                  将使用 APIS 当前版本预装的{" "}
                  <code className="font-mono text-foreground">
                    {resetTarget.slug}
                  </code>{" "}
                  模板覆写当前名称、简介、标签与 SOP 正文，自定义修改将被覆盖；当前启用/停用状态保持不变。
                </p>
              </div>
            </div>

            <div className="mt-5 flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
              <Button
                type="button"
                variant="outline"
                disabled={resetting}
                onClick={() => setResetTarget(null)}
                className="min-h-[44px] sm:min-h-[36px]"
              >
                取消
              </Button>
              <Button
                type="button"
                disabled={resetting}
                onClick={() => void handleConfirmResetBuiltin()}
                data-testid="ops-skill-reset-confirm-btn"
                className="min-h-[44px] gap-1.5 sm:min-h-[36px]"
              >
                {resetting && <Loader2 className="h-4 w-4 animate-spin" />}
                <span>确认恢复默认</span>
              </Button>
            </div>
          </div>
        </div>
      )}

      {/* ================================================================== */}
      {/* Delete Custom/Imported Skill Confirmation Dialog                   */}
      {/* ================================================================== */}
      {deleteTarget && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center p-4"
          role="dialog"
          aria-modal="true"
          aria-labelledby="delete-skill-dialog-title"
          data-testid="ops-skill-delete-dialog"
        >
          <div
            className="fixed inset-0 bg-slate-950/75 backdrop-blur-sm"
            onClick={() => {
              if (!deleting) setDeleteTarget(null);
            }}
          />
          <div className="relative z-10 w-full max-w-md rounded-xl border border-border bg-card p-5 shadow-2xl">
            <div className="flex items-start gap-3">
              <div className="mt-0.5 flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-rose-500/40 bg-rose-500/15 text-rose-600 dark:text-rose-400">
                <Trash2 className="h-4 w-4" />
              </div>
              <div className="min-w-0 flex-1">
                <h3
                  id="delete-skill-dialog-title"
                  className="text-sm font-semibold text-foreground"
                >
                  确认删除运维技能「{deleteTarget.name}」？
                </h3>
                <p className="mt-1.5 text-xs leading-relaxed text-muted-foreground">
                  删除后{" "}
                  <code className="font-mono text-foreground">
                    {deleteTarget.slug}
                  </code>{" "}
                  将从技能库中永久移除且不可撤销。建议删除前先点击「导出 .md」保留备份。
                </p>
              </div>
            </div>

            <div className="mt-5 flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
              <Button
                type="button"
                variant="outline"
                disabled={deleting}
                onClick={() => setDeleteTarget(null)}
                className="min-h-[44px] sm:min-h-[36px]"
              >
                取消
              </Button>
              <Button
                type="button"
                variant="destructive"
                disabled={deleting}
                onClick={() => void handleConfirmDelete()}
                data-testid="ops-skill-delete-confirm-btn"
                className="min-h-[44px] gap-1.5 sm:min-h-[36px]"
              >
                {deleting && <Loader2 className="h-4 w-4 animate-spin" />}
                <span>确认删除</span>
              </Button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
