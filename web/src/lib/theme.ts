export type ThemeMode = "dark" | "light";

export const THEME_STORAGE_KEY = "apis.theme";
export const DEFAULT_THEME: ThemeMode = "dark";

export const MONO_FONT_FAMILY =
  '"JetBrains Mono", "Fira Code", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace';

function isThemeMode(value: string | null): value is ThemeMode {
  return value === "dark" || value === "light";
}

/**
 * Reads persisted theme preference from localStorage.
 * Enforces Dark Mode First when unset or inaccessible.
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
 * Applies the selected theme to the root <html> element and persists it.
 */
export function applyTheme(theme: ThemeMode, persist = true): void {
  if (typeof document !== "undefined") {
    const root = document.documentElement;
    if (theme === "dark") {
      root.classList.add("dark");
    } else {
      root.classList.remove("dark");
    }
    root.dataset.theme = theme;
    root.style.colorScheme = theme;
  }

  if (persist && typeof window !== "undefined") {
    try {
      window.localStorage.setItem(THEME_STORAGE_KEY, theme);
    } catch {
      // Ignore storage quota/privacy mode errors.
    }
  }
}

/**
 * Synchronously initializes the document theme before/during app mount.
 */
export function initTheme(): ThemeMode {
  const theme = getStoredTheme();
  applyTheme(theme, false);
  return theme;
}
