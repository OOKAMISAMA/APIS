import { useEffect, useId, useRef, useState } from "react";
import { Check, ChevronDown, Monitor, Moon, Sun } from "lucide-react";
import {
  PortalMenu,
  type PortalMenuAlign,
  type PortalMenuSide,
} from "@/components/ui/portal-menu";
import {
  getThemeModeMeta,
  THEME_MODE_OPTIONS,
  type ThemeMode,
} from "@/lib/theme";
import { cn } from "@/lib/utils";
import { useUIStore } from "@/stores";

export interface ThemeModeSelectorProps {
  /**
   * "default": shows current mode icon + current mode label + dropdown chevron.
   * "compact": shows icon-only trigger button with accurate aria-label and hover tooltip.
   */
  variant?: "default" | "compact";
  /** Trigger visual chrome preset. */
  surface?: "ghost" | "outline";
  /** Preferred dropdown placement relative to the trigger. */
  preferredSide?: PortalMenuSide;
  /** Horizontal alignment of the dropdown relative to the trigger. */
  align?: PortalMenuAlign;
  /** Offset in pixels between the trigger and the floating menu. */
  sideOffset?: number;
  /** Z-index utility class for the portaled dropdown menu. */
  zIndexClass?: string;
  /** Optional custom classes for the trigger button. */
  className?: string;
  /** Optional data-testid for the trigger button; menu uses `${testId}-menu`. */
  testId?: string;
}

const ACTIVE_RADIO_SELECTOR =
  '[role="menuitemradio"][aria-checked="true"]:not([disabled]):not([aria-disabled="true"])';

function ThemeModeIcon({
  mode,
  className = "h-4 w-4 shrink-0",
}: {
  mode: ThemeMode;
  className?: string;
}) {
  if (mode === "system") {
    return <Monitor className={className} aria-hidden="true" />;
  }
  if (mode === "light") {
    return <Sun className={className} aria-hidden="true" />;
  }
  return <Moon className={className} aria-hidden="true" />;
}

export function ThemeModeSelector({
  variant = "default",
  surface = "ghost",
  preferredSide = "bottom",
  align = "end",
  sideOffset = 6,
  zIndexClass = "z-[60]",
  className,
  testId = "theme-selector",
}: ThemeModeSelectorProps) {
  const theme = useUIStore((s) => s.theme);
  const resolvedTheme = useUIStore((s) => s.resolvedTheme);
  const setTheme = useUIStore((s) => s.setTheme);

  const [open, setOpen] = useState(false);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const menuId = useId();

  const meta = getThemeModeMeta(theme, resolvedTheme);
  const isCompact = variant === "compact";

  // Close the dropdown cleanly if the trigger switches between expanded and compact layouts.
  useEffect(() => {
    setOpen(false);
  }, [variant]);

  const handleSelect = (mode: ThemeMode) => {
    setTheme(mode);
    setOpen(false);
    triggerRef.current?.focus({ preventScroll: true });
  };

  const handleTriggerKeyDown = (
    event: React.KeyboardEvent<HTMLButtonElement>
  ) => {
    if (event.key === "ArrowDown" || event.key === "ArrowUp") {
      event.preventDefault();
      setOpen(true);
    }
  };

  return (
    <>
      <button
        ref={triggerRef}
        type="button"
        onClick={() => setOpen((prev) => !prev)}
        onKeyDown={handleTriggerKeyDown}
        data-testid={testId}
        data-theme-mode={theme}
        data-state={open ? "open" : "closed"}
        title={meta.tooltip}
        aria-label={meta.ariaLabel}
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={open ? menuId : undefined}
        className={cn(
          "inline-flex items-center rounded-md text-xs font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
          surface === "outline"
            ? "border border-border bg-background text-foreground hover:bg-accent hover:text-accent-foreground"
            : "text-muted-foreground hover:bg-accent hover:text-foreground",
          open &&
            (surface === "outline"
              ? "bg-accent text-accent-foreground"
              : "bg-accent/80 text-foreground"),
          isCompact ? "justify-center" : "justify-between gap-2",
          className
        )}
      >
        <span
          className={cn(
            "inline-flex min-w-0 items-center",
            isCompact ? "justify-center" : "gap-2"
          )}
        >
          <ThemeModeIcon mode={theme} />
          {!isCompact && <span className="truncate">{meta.label}</span>}
        </span>
        {!isCompact && (
          <ChevronDown
            className={cn(
              "h-3.5 w-3.5 shrink-0 opacity-70 transition-transform duration-150",
              open && "rotate-180"
            )}
            aria-hidden="true"
          />
        )}
      </button>

      <PortalMenu
        id={menuId}
        open={open}
        onOpenChange={setOpen}
        triggerRef={triggerRef}
        align={align}
        preferredSide={preferredSide}
        sideOffset={sideOffset}
        zIndexClass={zIndexClass}
        ariaLabel="选择外观主题"
        autoFocusSelector={ACTIVE_RADIO_SELECTOR}
        testId={`${testId}-menu`}
        className="w-40 p-1"
      >
        {THEME_MODE_OPTIONS.map((option) => {
          const isActive = theme === option.mode;
          return (
            <button
              key={option.mode}
              type="button"
              role="menuitemradio"
              aria-checked={isActive}
              tabIndex={-1}
              data-testid={`${testId}-option-${option.mode}`}
              data-active={isActive ? "true" : "false"}
              onClick={() => handleSelect(option.mode)}
              className={cn(
                "flex min-h-[36px] w-full items-center justify-between gap-2 rounded-md px-2.5 py-1.5 text-xs font-medium transition-colors focus:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring/60",
                isActive
                  ? "bg-primary/15 text-primary hover:bg-primary/20 focus:bg-primary/20 dark:bg-primary/20 dark:text-blue-300 dark:hover:bg-primary/25 dark:focus:bg-primary/25"
                  : "text-popover-foreground hover:bg-accent hover:text-accent-foreground focus:bg-accent focus:text-accent-foreground"
              )}
            >
              <span className="inline-flex min-w-0 items-center gap-2">
                <ThemeModeIcon mode={option.mode} />
                <span className="truncate">{option.label}</span>
              </span>
              {isActive && (
                <Check
                  className="h-3.5 w-3.5 shrink-0 text-primary dark:text-blue-300"
                  aria-hidden="true"
                />
              )}
            </button>
          );
        })}
      </PortalMenu>
    </>
  );
}
