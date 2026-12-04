export type ThemeMode = "system" | "light" | "dark";
export type ResolvedTheme = "light" | "dark";

export const THEME_STORAGE_KEY = "apis.theme";
export const DEFAULT_THEME: ThemeMode = "system";
export const SYSTEM_DARK_MEDIA_QUERY = "(prefers-color-scheme: dark)";

export const MONO_FONT_FAMILY =
  '"JetBrains Mono", "Fira Code", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace';

function isThemeMode(value: string | null): value is ThemeMode {
  return value === "system" || value === "light" || value === "dark";
}

/**
 * Resolves the operating system's current preferred color scheme.
 */
export function getSystemTheme(): ResolvedTheme {
  if (typeof window === "undefined") {
    return "light";
  }
  try {
    if (
      typeof window.matchMedia === "function" &&
      window.matchMedia(SYSTEM_DARK_MEDIA_QUERY).matches
    ) {
      return "dark";
    }
  } catch {
    // Ignore matchMedia errors in restricted browser environments.
  }
  return "light";
}

/**
 * Resolves a ThemeMode ("system" | "light" | "dark") to the concrete palette.
 */
export function resolveTheme(mode: ThemeMode): ResolvedTheme {
  return mode === "system" ? getSystemTheme() : mode;
}

/**
 * Reads persisted theme preference from localStorage.
 * Falls back safely to "system" when unset, invalid, or inaccessible.
 */
export function getStoredTheme(): ThemeMode {
  if (typeof window === "undefined") {
    return DEFAULT_THEME;
  }
  try {
    const raw = window.localStorage.getItem(THEME_STORAGE_KEY);
    if (isThemeMode(raw)) {
      return raw;
    }
  } catch {
    // Ignore storage access errors in restricted browser contexts.
  }
  return DEFAULT_THEME;
}

/**
 * Deterministic 3-state theme cycle: system -> light -> dark -> system.
 */
export function getNextTheme(current: ThemeMode): ThemeMode {
  if (current === "system") return "light";
  if (current === "light") return "dark";
  return "system";
}

export interface ThemeToggleMeta {
  label: string;
  shortLabel: string;
  tooltip: string;
  ariaLabel: string;
}

/**
 * Returns unambiguous Chinese labels/tooltips for the 3-state theme switcher.
 */
export function getThemeToggleMeta(
  theme: ThemeMode,
  resolvedTheme: ResolvedTheme
): ThemeToggleMeta {
  if (theme === "system") {
    const resolvedLabel = resolvedTheme === "dark" ? "深色" : "浅色";
    const tooltip = `当前：跟随系统（${resolvedLabel}），点击切换为浅色模式`;
    return {
      label: `跟随系统（${resolvedLabel}）`,
      shortLabel: "跟随系统",
      tooltip,
      ariaLabel: tooltip,
    };
  }
  if (theme === "light") {
    const tooltip = "当前：浅色模式，点击切换为深色模式";
    return {
      label: "浅色模式",
      shortLabel: "浅色",
      tooltip,
      ariaLabel: tooltip,
    };
  }
  const tooltip = "当前：深色模式，点击切换为跟随系统";
  return {
    label: "深色模式",
    shortLabel: "深色",
    tooltip,
    ariaLabel: tooltip,
  };
}

/**
 * Applies the selected theme to the root <html> element and optionally persists it.
 */
export function applyTheme(theme: ThemeMode, persist = true): ResolvedTheme {
  const resolved = resolveTheme(theme);

  if (typeof document !== "undefined") {
    const root = document.documentElement;
    if (resolved === "dark") {
      root.classList.add("dark");
    } else {
      root.classList.remove("dark");
    }
    root.dataset.theme = resolved;
    root.dataset.themeMode = theme;
    root.style.colorScheme = resolved;
  }

  if (persist && typeof window !== "undefined") {
    try {
      window.localStorage.setItem(THEME_STORAGE_KEY, theme);
    } catch {
      // Ignore storage quota/privacy mode errors.
    }
  }

  return resolved;
}

/**
 * Synchronously initializes the document theme before/during app mount.
 */
export function initTheme(): {
  theme: ThemeMode;
  resolvedTheme: ResolvedTheme;
} {
  const theme = getStoredTheme();
  const resolvedTheme = applyTheme(theme, false);
  return { theme, resolvedTheme };
}

/**
 * Subscribes to OS color-scheme changes and returns a cleanup callback.
 */
export function subscribeSystemTheme(
  onChange: (systemTheme: ResolvedTheme) => void
): () => void {
  if (typeof window === "undefined" || typeof window.matchMedia !== "function") {
    return () => {};
  }

  let mql: MediaQueryList;
  try {
    mql = window.matchMedia(SYSTEM_DARK_MEDIA_QUERY);
  } catch {
    return () => {};
  }

  const handler = (event: MediaQueryListEvent) => {
    onChange(event.matches ? "dark" : "light");
  };

  if (typeof mql.addEventListener === "function") {
    mql.addEventListener("change", handler);
    return () => {
      mql.removeEventListener("change", handler);
    };
  }

  if (typeof mql.addListener === "function") {
    mql.addListener(handler);
    return () => {
      mql.removeListener(handler);
    };
  }

  return () => {};
}
