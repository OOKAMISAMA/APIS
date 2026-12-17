import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import {
  AlertCircle,
  AlertTriangle,
  ArrowDown,
  ArrowUp,
  CornerDownLeft,
  Loader2,
  MessageSquare,
  RotateCcw,
  Search,
  Terminal,
  X,
} from "lucide-react";
import type {
  NodeDTO,
  SearchMatchType,
  SearchSortMode,
  SessionSearchGroupDTO,
  SessionSearchHitDTO,
  SessionSearchQuery,
  SessionSearchResponse,
} from "@/lib/api";
import { cn } from "@/lib/utils";
import {
  flattenSearchGroups,
  formatSearchSummaryCounts,
  resolveTimePresetRange,
} from "@/pages/workbench/searchHelpers";

interface SessionSearchModalProps {
  open: boolean;
  initialQuery?: string;
  allNodes: NodeDTO[];
  onClose: () => void;
  onSearch: (
    query: SessionSearchQuery,
    signal?: AbortSignal
  ) => Promise<SessionSearchResponse>;
  onSelectHit: (hit: SessionSearchHitDTO) => void;
}

type ModalTimePreset = "all" | "today" | "7d" | "30d";

const MODAL_PAGE_SIZE = 20;

const MATCH_TYPE_META: Record<
  SearchMatchType,
  { label: string; badgeClass: string; isMono: boolean }
> = {
  title: {
    label: "标题",
    badgeClass: "border-border bg-muted text-foreground",
    isMono: false,
  },
  user: {
    label: "提问",
    badgeClass:
      "border-primary/30 bg-primary/10 text-primary dark:bg-primary/20 dark:text-blue-200",
    isMono: false,
  },
  assistant: {
    label: "回复",
    badgeClass:
      "border-indigo-500/30 bg-indigo-500/10 text-indigo-700 dark:bg-indigo-500/20 dark:text-indigo-200",
    isMono: false,
  },
  command: {
    label: "命令",
    badgeClass:
      "border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:bg-emerald-500/20 dark:text-emerald-200",
    isMono: true,
  },
  output: {
    label: "输出",
    badgeClass:
      "border-slate-500/30 bg-slate-500/10 text-slate-700 dark:bg-slate-800 dark:text-slate-200",
    isMono: true,
  },
};

const COMMAND_FIELD_LABEL: Record<string, string> = {
  original: "原命令",
  final: "最终命令",
  both: "修改前后",
};

function formatRelativeTimestamp(iso: string): string {
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return "";
  const d = new Date(ts);
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

export const SessionSearchModal: React.FC<SessionSearchModalProps> = ({
  open,
  initialQuery,
  allNodes,
  onClose,
  onSearch,
  onSelectHit,
}) => {
  const [query, setQuery] = useState("");
  const [includeCommands, setIncludeCommands] = useState(false);
  const [includeOutput, setIncludeOutput] = useState(false);
  const [nodeId, setNodeId] = useState("");
  const [timePreset, setTimePreset] = useState<ModalTimePreset>("all");
  const [sort, setSort] = useState<SearchSortMode>("relevance");

  const [status, setStatus] = useState<
    "idle" | "debouncing" | "loading" | "success" | "empty" | "error"
  >("idle");
  const [results, setResults] = useState<SessionSearchGroupDTO[]>([]);
  const [totalSessions, setTotalSessions] = useState(0);
  const [totalHits, setTotalHits] = useState(0);
  const [hasMore, setHasMore] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [candidatesCapped, setCandidatesCapped] = useState(false);
  const [outputScanTruncated, setOutputScanTruncated] = useState(false);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);
  const [activeFlatIndex, setActiveFlatIndex] = useState(0);

  const inputRef = useRef<HTMLInputElement | null>(null);
  const previousFocusRef = useRef<HTMLElement | null>(null);
  const debounceTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const abortRef = useRef<AbortController | null>(null);
  const seqRef = useRef(0);
  const isComposingRef = useRef(false);
  const optionRefs = useRef<Map<number, HTMLButtonElement>>(new Map());
  const onSearchRef = useRef(onSearch);
  onSearchRef.current = onSearch;

  const flatHits = useMemo(() => flattenSearchGroups(results), [results]);

  const summaryCounts = useMemo(
    () =>
      formatSearchSummaryCounts({
        totalSessions,
        totalHits,
        candidatesCapped,
        outputScanTruncated,
      }),
    [candidatesCapped, outputScanTruncated, totalHits, totalSessions]
  );

  const cancelInFlight = useCallback(() => {
    if (debounceTimerRef.current) {
      clearTimeout(debounceTimerRef.current);
      debounceTimerRef.current = null;
    }
    if (abortRef.current) {
      abortRef.current.abort();
      abortRef.current = null;
    }
  }, []);

  const executeSearch = useCallback(
    async (
      params: {
        q: string;
        includeCommands: boolean;
        includeOutput: boolean;
        nodeId: string;
        timePreset: ModalTimePreset;
        sort: SearchSortMode;
      },
      options?: { offset?: number; append?: boolean }
    ) => {
      const trimmed = params.q.trim();
      const append = Boolean(options?.append);
      const offset = options?.offset ?? 0;

      if (!trimmed) {
        cancelInFlight();
        setStatus("idle");
        setResults([]);
        setTotalSessions(0);
        setTotalHits(0);
        setHasMore(false);
        setCandidatesCapped(false);
        setOutputScanTruncated(false);
        setErrorMessage(null);
        setActiveFlatIndex(0);
        return;
      }

      if (!append) {
        cancelInFlight();
        setStatus("loading");
      } else {
        setLoadingMore(true);
      }

      const controller = new AbortController();
      abortRef.current = controller;
      const seq = ++seqRef.current;

      const timeRange = resolveTimePresetRange(params.timePreset);
      const req: SessionSearchQuery = {
        q: trimmed,
        include_commands: params.includeCommands,
        include_output: params.includeOutput,
        node_id: params.nodeId || undefined,
        from: timeRange.from,
        to: timeRange.to,
        sort: params.sort,
        limit: MODAL_PAGE_SIZE,
        offset,
        hits_per_session: 3,
      };

      try {
        const res = await onSearchRef.current(req, controller.signal);
        if (seqRef.current !== seq) return;

        const nextItems = res.items ?? [];
        setResults((prev) => {
          if (!append) return nextItems;
          const seen = new Set(prev.map((g) => g.session_id));
          const merged = [...prev];
          for (const g of nextItems) {
            if (!seen.has(g.session_id)) {
              seen.add(g.session_id);
              merged.push(g);
            }
          }
          return merged;
        });
        setTotalSessions(res.total_sessions ?? nextItems.length);
        setTotalHits(res.total_hits ?? 0);
        setHasMore(Boolean(res.has_more));
        setCandidatesCapped(Boolean(res.candidates_capped));
        setOutputScanTruncated(Boolean(res.output_scan_truncated));
        setErrorMessage(null);
        if (!append) {
          setActiveFlatIndex(0);
          setStatus(nextItems.length > 0 ? "success" : "empty");
        }
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") {
          return;
        }
        if (seqRef.current !== seq) return;
        setErrorMessage(
          err instanceof Error ? err.message : "检索失败，请稍后重试"
        );
        if (!append) {
          setStatus("error");
        }
      } finally {
        if (abortRef.current === controller) {
          abortRef.current = null;
        }
        if (seqRef.current === seq) {
          setLoadingMore(false);
        }
      }
    },
    [cancelInFlight]
  );

  // Focus management & initialQuery hydration on open/close
  useEffect(() => {
    if (open) {
      previousFocusRef.current =
        document.activeElement instanceof HTMLElement
          ? document.activeElement
          : null;
      if (typeof initialQuery === "string" && initialQuery.trim()) {
        setQuery(initialQuery.trim());
      }
      const raf = requestAnimationFrame(() => {
        inputRef.current?.focus();
        inputRef.current?.select();
      });
      return () => cancelAnimationFrame(raf);
    }

    cancelInFlight();
    const prev = previousFocusRef.current;
    previousFocusRef.current = null;
    if (prev && typeof prev.focus === "function") {
      requestAnimationFrame(() => prev.focus());
    }
    return undefined;
  }, [cancelInFlight, initialQuery, open]);

  // Debounced search on query change (IME-aware)
  useEffect(() => {
    if (!open) return undefined;
    if (isComposingRef.current) return undefined;

    const trimmed = query.trim();
    if (!trimmed) {
      cancelInFlight();
      setStatus("idle");
      setResults([]);
      setTotalSessions(0);
      setTotalHits(0);
      setHasMore(false);
      setCandidatesCapped(false);
      setOutputScanTruncated(false);
      setErrorMessage(null);
      return undefined;
    }

    if (debounceTimerRef.current) {
      clearTimeout(debounceTimerRef.current);
    }
    setStatus("debouncing");
    debounceTimerRef.current = setTimeout(() => {
      debounceTimerRef.current = null;
      void executeSearch({
        q: query,
        includeCommands,
        includeOutput,
        nodeId,
        timePreset,
        sort,
      });
    }, 220);

    return () => {
      if (debounceTimerRef.current) {
        clearTimeout(debounceTimerRef.current);
        debounceTimerRef.current = null;
      }
    };
    // Only debounce query text edits; filter/sort toggles fire immediately below.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, query]);

  // Immediate search (0ms) when toggling scopes, node, time preset, or sort
  const prevImmediateKeyRef = useRef<string>("");
  useEffect(() => {
    if (!open) {
      prevImmediateKeyRef.current = "";
      return;
    }
    const key = `${includeCommands}|${includeOutput}|${nodeId}|${timePreset}|${sort}`;
    if (!prevImmediateKeyRef.current) {
      prevImmediateKeyRef.current = key;
      return;
    }
    if (prevImmediateKeyRef.current === key) return;
    prevImmediateKeyRef.current = key;

    if (!query.trim()) return;
    void executeSearch({
      q: query,
      includeCommands,
      includeOutput,
      nodeId,
      timePreset,
      sort,
    });
  }, [
    executeSearch,
    includeCommands,
    includeOutput,
    nodeId,
    open,
    query,
    sort,
    timePreset,
  ]);

  // Keep active keyboard-selected option scrolled into view
  useEffect(() => {
    if (!open) return;
    const el = optionRefs.current.get(activeFlatIndex);
    el?.scrollIntoView({ block: "nearest" });
  }, [activeFlatIndex, open]);

  const handleSelectFlat = useCallback(
    (item: (typeof flatHits)[number]) => {
      onClose();
      onSelectHit(item.hit);
    },
    [onClose, onSelectHit]
  );

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.nativeEvent.isComposing || isComposingRef.current) {
      return;
    }
    if (e.key === "Escape") {
      e.preventDefault();
      onClose();
      return;
    }
    if (e.key === "ArrowDown") {
      if (flatHits.length === 0) return;
      e.preventDefault();
      setActiveFlatIndex((prev) => (prev + 1) % flatHits.length);
      return;
    }
    if (e.key === "ArrowUp") {
      if (flatHits.length === 0) return;
      e.preventDefault();
      setActiveFlatIndex((prev) =>
        prev <= 0 ? flatHits.length - 1 : prev - 1
      );
      return;
    }
    if (e.key === "Home" && flatHits.length > 0) {
      e.preventDefault();
      setActiveFlatIndex(0);
      return;
    }
    if (e.key === "End" && flatHits.length > 0) {
      e.preventDefault();
      setActiveFlatIndex(flatHits.length - 1);
      return;
    }
    if (e.key === "Enter") {
      e.preventDefault();
      if (status === "debouncing" && query.trim()) {
        void executeSearch({
          q: query,
          includeCommands,
          includeOutput,
          nodeId,
          timePreset,
          sort,
        });
        return;
      }
      const target = flatHits[activeFlatIndex] ?? flatHits[0];
      if (target) {
        handleSelectFlat(target);
      }
    }
  };

  if (!open || typeof document === "undefined") {
    return null;
  }

  const activeOptionId =
    flatHits.length > 0 && flatHits[activeFlatIndex]
      ? `session-search-opt-${activeFlatIndex}`
      : undefined;

  return createPortal(
    <div
      className="fixed inset-0 z-[60] flex items-stretch justify-center sm:items-start sm:p-4 sm:pt-[8vh]"
      role="dialog"
      aria-modal="true"
      aria-label="搜索历史会话与内容"
      data-testid="session-search-modal"
      onKeyDown={handleKeyDown}
    >
      {/* Backdrop */}
      <div
        className="fixed inset-0 bg-slate-950/70 backdrop-blur-sm"
        onClick={onClose}
      />

      {/* Modal Panel */}
      <div className="relative z-10 flex h-[100dvh] w-full flex-col overflow-hidden bg-popover text-popover-foreground shadow-2xl sm:h-auto sm:max-h-[80dvh] sm:max-w-2xl sm:rounded-2xl sm:border sm:border-border">
        {/* Search Input Header */}
        <div className="flex items-center gap-2 border-b border-border px-3 py-2.5">
          <Search
            className="h-4 w-4 shrink-0 text-muted-foreground"
            aria-hidden="true"
          />
          <input
            ref={inputRef}
            type="text"
            role="combobox"
            aria-expanded={flatHits.length > 0}
            aria-controls="session-search-listbox"
            aria-activedescendant={activeOptionId}
            aria-autocomplete="list"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            onCompositionStart={() => {
              isComposingRef.current = true;
            }}
            onCompositionEnd={(e) => {
              isComposingRef.current = false;
              const val = e.currentTarget.value;
              setQuery(val);
              if (val.trim()) {
                void executeSearch({
                  q: val,
                  includeCommands,
                  includeOutput,
                  nodeId,
                  timePreset,
                  sort,
                });
              }
            }}
            placeholder="搜索历史会话标题、提问、AI 回复…（支持 1~2 字中文与多词）"
            data-testid="session-search-input"
            className="min-h-[44px] min-w-0 flex-1 bg-transparent text-sm text-foreground placeholder:text-muted-foreground focus:outline-none md:min-h-[34px]"
          />
          {status === "loading" && (
            <Loader2
              className="h-4 w-4 shrink-0 animate-spin text-primary"
              aria-label="搜索中"
            />
          )}
          {query && (
            <button
              type="button"
              onClick={() => {
                setQuery("");
                inputRef.current?.focus();
              }}
              aria-label="清空搜索词"
              data-testid="session-search-clear-btn"
              className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground md:min-h-[32px] md:min-w-[32px]"
            >
              <RotateCcw className="h-3.5 w-3.5" />
            </button>
          )}
          <button
            type="button"
            onClick={onClose}
            aria-label="关闭搜索弹窗"
            data-testid="session-search-close-btn"
            className="inline-flex min-h-[44px] min-w-[44px] shrink-0 items-center justify-center rounded-lg text-muted-foreground hover:bg-accent hover:text-foreground md:min-h-[32px] md:min-w-[32px]"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* Scope Toggles & Filters Row */}
        <div className="flex flex-col gap-2 border-b border-border/80 bg-muted/30 px-3 py-2 text-xs">
          <div className="flex flex-wrap items-center gap-1.5">
            <button
              type="button"
              onClick={() => setIncludeCommands((prev) => !prev)}
              aria-pressed={includeCommands}
              data-testid="search-toggle-commands"
              className={cn(
                "inline-flex min-h-[44px] shrink-0 items-center gap-1 rounded-full border px-2.5 text-xs font-medium transition-colors md:min-h-[28px] md:text-[11px]",
                includeCommands
                  ? "border-emerald-500/50 bg-emerald-500/15 text-emerald-700 dark:text-emerald-200"
                  : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
              )}
            >
              <Terminal className="h-3 w-3" />
              <span>包含命令</span>
            </button>

            <button
              type="button"
              onClick={() => setIncludeOutput((prev) => !prev)}
              aria-pressed={includeOutput}
              data-testid="search-toggle-output"
              className={cn(
                "inline-flex min-h-[44px] shrink-0 items-center gap-1 rounded-full border px-2.5 text-xs font-medium transition-colors md:min-h-[28px] md:text-[11px]",
                includeOutput
                  ? "border-blue-500/50 bg-blue-500/15 text-blue-700 dark:text-blue-200"
                  : "border-border bg-background text-muted-foreground hover:bg-accent hover:text-foreground"
              )}
            >
              <span>包含输出</span>
            </button>

            <span className="hidden h-4 w-px shrink-0 bg-border md:inline-block" />

            <select
              value={nodeId}
              onChange={(e) => setNodeId(e.target.value)}
              aria-label="限定检索节点"
              data-testid="search-node-select"
              className="h-[44px] shrink-0 rounded-md border border-input bg-background px-2 py-0 text-xs leading-normal text-foreground focus:border-primary focus:outline-none md:h-[28px] md:text-[11px]"
            >
              <option value="">全部节点</option>
              {allNodes.map((n) => (
                <option key={n.id} value={n.id}>
                  {n.name}
                </option>
              ))}
            </select>

            <select
              value={timePreset}
              onChange={(e) =>
                setTimePreset(e.target.value as ModalTimePreset)
              }
              aria-label="限定检索时间范围"
              data-testid="search-time-select"
              className="h-[44px] shrink-0 rounded-md border border-input bg-background px-2 py-0 text-xs leading-normal text-foreground focus:border-primary focus:outline-none md:h-[28px] md:text-[11px]"
            >
              <option value="all">全部时间</option>
              <option value="today">今天</option>
              <option value="7d">近 7 天</option>
              <option value="30d">近 30 天</option>
            </select>

            <div className="ml-auto flex shrink-0 items-center rounded-md border border-border bg-background p-0.5">
              <button
                type="button"
                onClick={() => setSort("relevance")}
                data-testid="search-sort-relevance"
                className={cn(
                  "min-h-[40px] rounded px-2.5 text-xs font-medium transition-colors md:min-h-[24px] md:px-2 md:text-[11px]",
                  sort === "relevance"
                    ? "bg-primary/15 text-primary dark:text-blue-200"
                    : "text-muted-foreground hover:text-foreground"
                )}
              >
                相关性
              </button>
              <button
                type="button"
                onClick={() => setSort("updated_at")}
                data-testid="search-sort-updated"
                className={cn(
                  "min-h-[40px] rounded px-2.5 text-xs font-medium transition-colors md:min-h-[24px] md:px-2 md:text-[11px]",
                  sort === "updated_at"
                    ? "bg-primary/15 text-primary dark:text-blue-200"
                    : "text-muted-foreground hover:text-foreground"
                )}
              >
                最新
              </button>
            </div>
          </div>

          {/* Result Summary + Truncation Warning Banner */}
          {(status === "success" || status === "empty") && (
            <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] text-muted-foreground">
              <span data-testid="search-result-summary">
                共命中{" "}
                <strong className="font-mono text-foreground">
                  {summaryCounts.sessionsLabel}
                </strong>{" "}
                个会话 ·{" "}
                <strong className="font-mono text-foreground">
                  {summaryCounts.hitsLabel}
                </strong>{" "}
                条记录
                {summaryCounts.isApproximate && "（近似上限）"}
              </span>
            </div>
          )}

          {(outputScanTruncated || candidatesCapped) && (
            <div
              role="status"
              data-testid="search-truncation-banner"
              className="flex items-start gap-1.5 rounded-md border border-amber-500/40 bg-amber-500/10 px-2.5 py-1.5 text-[11px] text-amber-800 dark:text-amber-200"
            >
              <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span>
                {outputScanTruncated
                  ? "终端输出仅扫描了近期部分记录（已达安全预算上限），建议缩小节点、时间范围或细化关键词以获得更完整结果。"
                  : "命中候选已达上限，建议补充更多关键词、节点或时间条件以缩小范围。"}
              </span>
            </div>
          )}
        </div>

        {/* Results Body */}
        <div
          id="session-search-listbox"
          role="listbox"
          aria-label="检索命中列表"
          className="min-h-0 flex-1 overflow-y-auto p-2.5"
        >
          {status === "idle" && (
            <div className="flex flex-col items-center justify-center py-12 text-center text-xs text-muted-foreground">
              <Search className="h-7 w-7 opacity-40" />
              <p className="mt-2.5 font-medium text-foreground">
                输入关键词跨会话检索排障记录
              </p>
              <p className="mt-1 max-w-sm text-[11px] text-muted-foreground">
                默认检索会话标题、用户提问与 AI 回复；可勾选上方「包含命令 /
                包含输出」扩展到历史执行命令与终端日志。
              </p>
            </div>
          )}

          {status === "error" && (
            <div
              role="alert"
              data-testid="session-search-error"
              className="flex flex-col items-center justify-center gap-2 rounded-xl border border-rose-500/40 bg-rose-500/10 px-4 py-8 text-center text-xs text-rose-700 dark:text-rose-200"
            >
              <AlertCircle className="h-5 w-5" />
              <span>{errorMessage || "检索请求失败，请稍后重试"}</span>
              <button
                type="button"
                onClick={() =>
                  void executeSearch({
                    q: query,
                    includeCommands,
                    includeOutput,
                    nodeId,
                    timePreset,
                    sort,
                  })
                }
                className="mt-1 inline-flex min-h-[44px] items-center gap-1 rounded-md border border-rose-500/40 bg-background px-3 text-xs font-medium text-foreground hover:bg-accent md:min-h-[32px]"
              >
                <RotateCcw className="h-3.5 w-3.5" />
                <span>重试</span>
              </button>
            </div>
          )}

          {status === "empty" && (
            <div
              data-testid="session-search-empty"
              className="flex flex-col items-center justify-center py-12 text-center text-xs text-muted-foreground"
            >
              <MessageSquare className="h-6 w-6 opacity-45" />
              <p className="mt-2 font-medium text-foreground">
                未找到包含「{query.trim()}」的记录
              </p>
              {(!includeCommands || !includeOutput) && (
                <p className="mt-1 text-[11px]">
                  可尝试勾选「包含命令」或「包含输出」，或放宽节点/时间筛选条件
                </p>
              )}
            </div>
          )}

          {results.length > 0 && (
            <div className="space-y-3">
              {results.map((group) => {
                const groupHits = flatHits.filter(
                  (f) => f.group.session_id === group.session_id
                );
                return (
                  <div
                    key={group.session_id}
                    data-testid={`search-group-${group.session_id}`}
                    className="overflow-hidden rounded-xl border border-border bg-card/70"
                  >
                    {/* Session Group Header */}
                    <div className="flex items-center justify-between gap-2 border-b border-border/70 bg-muted/40 px-3 py-1.5 text-xs">
                      <div className="flex min-w-0 items-center gap-2">
                        <span className="truncate font-semibold text-foreground">
                          {group.session_title}
                        </span>
                        {group.pending_approvals_count > 0 && (
                          <span className="shrink-0 rounded-full bg-amber-500 px-1.5 py-0.5 font-mono text-[10px] font-semibold leading-none text-slate-950">
                            {group.pending_approvals_count} 待审批
                          </span>
                        )}
                      </div>
                      <div className="flex shrink-0 items-center gap-2 text-[11px] text-muted-foreground">
                        <span className="font-mono">
                          {group.match_count} 处命中
                        </span>
                        <span className="hidden font-mono sm:inline">
                          {formatRelativeTimestamp(group.session_updated_at)}
                        </span>
                      </div>
                    </div>

                    {/* Group Hits */}
                    <div className="divide-y divide-border/50">
                      {groupHits.map((item) => {
                        const { hit, flatIndex } = item;
                        const isSelected = flatIndex === activeFlatIndex;
                        const meta = MATCH_TYPE_META[hit.match_type];
                        const cmdFieldLabel =
                          hit.match_type === "command" && hit.command_field
                            ? COMMAND_FIELD_LABEL[hit.command_field]
                            : undefined;

                        return (
                          <button
                            key={item.key}
                            id={`session-search-opt-${flatIndex}`}
                            ref={(el) => {
                              if (el) {
                                optionRefs.current.set(flatIndex, el);
                              } else {
                                optionRefs.current.delete(flatIndex);
                              }
                            }}
                            type="button"
                            role="option"
                            aria-selected={isSelected}
                            data-testid={`search-hit-${hit.match_type}-${hit.execution_id ?? hit.message_id ?? hit.session_id}`}
                            onMouseMove={() => {
                              if (activeFlatIndex !== flatIndex) {
                                setActiveFlatIndex(flatIndex);
                              }
                            }}
                            onClick={() => handleSelectFlat(item)}
                            className={cn(
                              "flex min-h-[44px] w-full flex-col gap-1 px-3 py-2 text-left transition-colors focus:outline-none",
                              isSelected
                                ? "bg-primary/12 text-foreground dark:bg-primary/20"
                                : "hover:bg-accent/50"
                            )}
                          >
                            <div className="flex flex-wrap items-center gap-1.5 text-[11px]">
                              <span
                                className={cn(
                                  "inline-flex shrink-0 items-center rounded border px-1.5 py-0.5 text-[10px] font-semibold leading-none",
                                  meta.badgeClass
                                )}
                              >
                                {meta.label}
                              </span>
                              {cmdFieldLabel && (
                                <span className="rounded border border-border bg-background px-1 py-0.5 text-[10px] leading-none text-muted-foreground">
                                  {cmdFieldLabel}
                                </span>
                              )}
                              {hit.node_name && (
                                <span className="rounded bg-muted px-1.5 py-0.5 font-mono text-[10px] leading-none text-muted-foreground">
                                  {hit.node_name}
                                </span>
                              )}
                              <span className="ml-auto font-mono text-[10px] text-muted-foreground">
                                {formatRelativeTimestamp(hit.created_at)}
                              </span>
                            </div>

                            <p
                              className={cn(
                                "line-clamp-2 break-words text-xs leading-relaxed text-muted-foreground",
                                meta.isMono && "font-mono text-[11px]"
                              )}
                            >
                              {hit.snippet_segments.map((seg, segIdx) =>
                                seg.match ? (
                                  <mark
                                    key={segIdx}
                                    className="rounded-sm bg-primary/20 px-0.5 font-medium text-foreground dark:bg-primary/35 dark:text-blue-100"
                                  >
                                    {seg.text}
                                  </mark>
                                ) : (
                                  <React.Fragment key={segIdx}>
                                    {seg.text}
                                  </React.Fragment>
                                )
                              )}
                            </p>
                          </button>
                        );
                      })}
                    </div>
                  </div>
                );
              })}

              {hasMore && (
                <button
                  type="button"
                  disabled={loadingMore}
                  onClick={() =>
                    void executeSearch(
                      {
                        q: query,
                        includeCommands,
                        includeOutput,
                        nodeId,
                        timePreset,
                        sort,
                      },
                      { offset: results.length, append: true }
                    )
                  }
                  data-testid="session-search-load-more"
                  className="inline-flex min-h-[44px] w-full items-center justify-center gap-1.5 rounded-lg border border-border bg-background text-xs font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-foreground disabled:opacity-50 md:min-h-[36px]"
                >
                  {loadingMore && (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  )}
                  <span>{loadingMore ? "加载更多…" : "加载更多命中会话"}</span>
                </button>
              )}
            </div>
          )}
        </div>

        {/* Desktop Keyboard Hints Footer */}
        <div className="hidden items-center justify-between border-t border-border bg-muted/30 px-3 py-1.5 text-[11px] text-muted-foreground sm:flex">
          <div className="flex items-center gap-3">
            <span className="inline-flex items-center gap-1">
              <ArrowUp className="h-3 w-3" />
              <ArrowDown className="h-3 w-3" />
              选择
            </span>
            <span className="inline-flex items-center gap-1">
              <CornerDownLeft className="h-3 w-3" />
              跳转并定位
            </span>
            <span>ESC 关闭</span>
          </div>
          <span>仅检索对话与命令白名单字段</span>
        </div>
      </div>
    </div>,
    document.body
  );
};
