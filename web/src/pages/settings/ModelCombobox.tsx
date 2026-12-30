import { useMemo, useRef, useState } from "react";
import {
  AlertTriangle,
  Check,
  ChevronDown,
  Eye,
  Loader2,
  RefreshCw,
  XCircle,
} from "lucide-react";
import { Button } from "@/components/ui/button";
import { PortalPopover } from "@/components/ui/portal-popover";
import type { ModelSource, RecommendedModelDTO } from "@/lib/api";
import { SEMANTIC_STYLES } from "@/lib/semantics";
import { cn } from "@/lib/utils";

interface ModelComboboxProps {
  value: string;
  onChange: (value: string) => void;
  presetModels: RecommendedModelDTO[];
  fetchedModels: RecommendedModelDTO[] | null;
  source: ModelSource | null;
  warning: string | null;
  fetchError: string | null;
  fetching: boolean;
  onFetchModels: () => void;
  error?: string;
  placeholder?: string;
  disabled?: boolean;
  inputId?: string;
  labelText?: string;
  inputTestId?: string;
}

export function ModelCombobox({
  value,
  onChange,
  presetModels,
  fetchedModels,
  source,
  warning,
  fetchError,
  fetching,
  onFetchModels,
  error,
  placeholder = "输入或选择 Model ID（如 gpt-4o、claude-sonnet-4-6）",
  disabled = false,
  inputId = "llm-model-id",
  labelText = "Model ID",
  inputTestId = "llm-input-model-id",
}: ModelComboboxProps) {
  const [dropdownOpen, setDropdownOpen] = useState(false);
  const inputWrapperRef = useRef<HTMLDivElement | null>(null);

  const options = useMemo<RecommendedModelDTO[]>(() => {
    const base =
      fetchedModels && fetchedModels.length > 0 ? fetchedModels : presetModels;
    const seen = new Set<string>();
    const merged: RecommendedModelDTO[] = [];
    for (const item of base) {
      const id = item.id.trim();
      if (!id || seen.has(id)) continue;
      seen.add(id);
      merged.push({
        id,
        label: item.label || id,
        supports_vision: item.supports_vision,
      });
    }
    return merged;
  }, [fetchedModels, presetModels]);

  const filteredOptions = useMemo(() => {
    const q = value.trim().toLowerCase();
    if (!q) return options;
    const exact = options.some((o) => o.id.toLowerCase() === q);
    // If current value exactly matches an option, keep full list visible so switching is effortless.
    if (exact) return options;
    const matched = options.filter(
      (o) =>
        o.id.toLowerCase().includes(q) || o.label.toLowerCase().includes(q)
    );
    return matched.length > 0 ? matched : options;
  }, [options, value]);

  const sourceBadge = useMemo(() => {
    if (source === "remote") {
      return {
        label: `远端 (${options.length})`,
        className: SEMANTIC_STYLES.emerald.badge,
      };
    }
    if (source === "preset_fallback") {
      return {
        label: "预设（降级）",
        className: SEMANTIC_STYLES.amber.badge,
      };
    }
    if (source === "preset") {
      return {
        label: `预设 (${options.length})`,
        className: SEMANTIC_STYLES.blue.badge,
      };
    }
    if (presetModels.length > 0) {
      return {
        label: `推荐预设 (${presetModels.length})`,
        className: SEMANTIC_STYLES.slate.badge,
      };
    }
    return null;
  }, [source, options.length, presetModels.length]);

  return (
    <div className="space-y-1.5">
      <div className="flex flex-wrap items-center justify-between gap-1.5">
        <label
          htmlFor={inputId}
          className="block text-xs font-medium text-foreground"
        >
          {labelText} <span className="text-rose-400">*</span>
        </label>
        {sourceBadge && (
          <span
            data-testid="llm-models-source-badge"
            className={cn(
              "inline-flex items-center rounded px-1.5 py-0.5 text-[10px] font-medium",
              sourceBadge.className
            )}
          >
            {sourceBadge.label}
          </span>
        )}
      </div>

      <div className="flex flex-col gap-2 sm:flex-row sm:items-stretch">
        <div ref={inputWrapperRef} className="relative flex-1">
          <input
            id={inputId}
            type="text"
            value={value}
            disabled={disabled}
            role="combobox"
            aria-expanded={dropdownOpen && options.length > 0}
            aria-haspopup="listbox"
            aria-autocomplete="list"
            onFocus={() => setDropdownOpen(true)}
            onChange={(e) => {
              onChange(e.target.value);
              setDropdownOpen(true);
            }}
            placeholder={placeholder}
            autoComplete="off"
            data-testid={inputTestId}
            className={cn(
              "min-h-[44px] w-full rounded-lg border bg-background pl-3 pr-10 font-mono text-xs text-foreground placeholder:font-sans placeholder:text-muted-foreground focus:outline-none focus:ring-2 focus:ring-ring md:min-h-[36px]",
              error ? "border-rose-500" : "border-input"
            )}
          />
          <button
            type="button"
            disabled={disabled}
            onClick={() => setDropdownOpen((v) => !v)}
            aria-label={dropdownOpen ? "收起模型列表" : "展开模型列表"}
            data-testid="llm-model-dropdown-toggle"
            className="absolute right-0 top-1/2 inline-flex h-[44px] w-[40px] -translate-y-1/2 items-center justify-center rounded-r-lg text-muted-foreground hover:text-foreground md:h-[36px] md:w-8"
          >
            <ChevronDown
              className={cn(
                "h-4 w-4 transition-transform",
                dropdownOpen && "rotate-180"
              )}
            />
          </button>

          <PortalPopover
            open={dropdownOpen && options.length > 0}
            onOpenChange={setDropdownOpen}
            triggerRef={inputWrapperRef}
            align="start"
            preferredSide="bottom"
            sideOffset={4}
            matchTriggerWidth
            zIndexClass="z-[60]"
            role="listbox"
            ariaLabel="可选模型列表"
            testId="llm-model-options"
            restoreFocusOnEscape={false}
            className="max-h-56 overflow-y-auto rounded-lg border border-border bg-popover p-1 shadow-xl"
          >
            {filteredOptions.map((item) => {
              const selected = item.id === value.trim();
              return (
                <button
                  key={item.id}
                  type="button"
                  role="option"
                  aria-selected={selected}
                  onMouseDown={(e) => {
                    e.preventDefault();
                    onChange(item.id);
                    setDropdownOpen(false);
                  }}
                  className={cn(
                    "flex min-h-[44px] w-full items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-left font-mono text-xs transition-colors md:min-h-[34px]",
                    selected
                      ? "bg-primary/15 text-primary dark:text-blue-300"
                      : "text-foreground hover:bg-accent"
                  )}
                >
                  <span className="min-w-0 flex-1 truncate">{item.label}</span>
                  <div className="flex shrink-0 items-center gap-1.5">
                    {item.supports_vision && (
                      <span
                        data-testid={`model-combobox-vision-${item.id}`}
                        className="inline-flex items-center gap-0.5 rounded border border-emerald-500/35 bg-emerald-500/10 px-1.5 py-0.5 font-sans text-[10px] font-medium leading-none text-emerald-700 dark:text-emerald-300"
                      >
                        <Eye className="h-2.5 w-2.5 shrink-0" />
                        <span>Vision</span>
                      </span>
                    )}
                    {selected && <Check className="h-3.5 w-3.5 shrink-0" />}
                  </div>
                </button>
              );
            })}
            <div className="border-t border-border/60 px-2.5 py-1.5 text-[10px] text-muted-foreground">
              支持直接输入任意自定义 Model ID
            </div>
          </PortalPopover>
        </div>

        <Button
          type="button"
          variant="outline"
          disabled={disabled || fetching}
          onClick={() => {
            onFetchModels();
            setDropdownOpen(true);
          }}
          data-testid="llm-fetch-models-btn"
          className="min-h-[44px] shrink-0 gap-1.5 text-xs md:min-h-[36px]"
        >
          {fetching ? (
            <Loader2 className="h-3.5 w-3.5 animate-spin" />
          ) : (
            <RefreshCw className="h-3.5 w-3.5" />
          )}
          <span>{fetching ? "拉取中..." : "拉取模型"}</span>
        </Button>
      </div>

      {error && <p className="text-xs text-rose-400">{error}</p>}

      {warning && (
        <div
          data-testid="llm-models-warning"
          className="flex items-start gap-2 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-700 dark:text-amber-300"
        >
          <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-400" />
          <span className="break-words">{warning}</span>
        </div>
      )}

      {fetchError && (
        <div
          data-testid="llm-models-error"
          className="flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-[11px] text-rose-700 dark:text-rose-300"
        >
          <XCircle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-rose-400" />
          <span className="break-words">{fetchError}</span>
        </div>
      )}
    </div>
  );
}
