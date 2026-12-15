import assert from "node:assert/strict";
import { afterEach, describe, it } from "node:test";
import {
  applyTheme,
  DEFAULT_THEME,
  getStoredTheme,
  getSystemTheme,
  getThemeModeMeta,
  initTheme,
  resolveTheme,
  subscribeSystemTheme,
  SYSTEM_DARK_MEDIA_QUERY,
  THEME_MODE_OPTIONS,
  THEME_STORAGE_KEY,
} from "./theme.ts";

interface MockEnv {
  storage: Map<string, string>;
  classes: Set<string>;
  dataset: Record<string, string>;
  colorScheme: string;
  setSystemDark: (dark: boolean) => void;
  listenerCount: () => number;
  restore: () => void;
}

function installMockBrowserEnv(initialDark = false): MockEnv {
  const prevWindow = (globalThis as Record<string, unknown>).window;
  const prevDocument = (globalThis as Record<string, unknown>).document;

  let isDark = initialDark;
  const storage = new Map<string, string>();
  const classes = new Set<string>();
  const dataset: Record<string, string> = {};
  const style = { colorScheme: "" };
  const listeners = new Set<(event: MediaQueryListEvent) => void>();

  const mql = {
    media: SYSTEM_DARK_MEDIA_QUERY,
    get matches() {
      return isDark;
    },
    addEventListener(type: string, cb: (event: MediaQueryListEvent) => void) {
      if (type === "change") listeners.add(cb);
    },
    removeEventListener(
      type: string,
      cb: (event: MediaQueryListEvent) => void
    ) {
      if (type === "change") listeners.delete(cb);
    },
  };

  (globalThis as Record<string, unknown>).window = {
    localStorage: {
      getItem(key: string) {
        return storage.has(key) ? storage.get(key)! : null;
      },
      setItem(key: string, value: string) {
        storage.set(key, value);
      },
      removeItem(key: string) {
        storage.delete(key);
      },
    },
    matchMedia(query: string) {
      assert.equal(query, SYSTEM_DARK_MEDIA_QUERY);
      return mql;
    },
  };

  (globalThis as Record<string, unknown>).document = {
    documentElement: {
      classList: {
        add(token: string) {
          classes.add(token);
        },
        remove(token: string) {
          classes.delete(token);
        },
        contains(token: string) {
          return classes.has(token);
        },
      },
      dataset,
      style,
    },
  };

  return {
    storage,
    classes,
    dataset,
    get colorScheme() {
      return style.colorScheme;
    },
    setSystemDark(dark: boolean) {
      isDark = dark;
      const event = { matches: dark, media: SYSTEM_DARK_MEDIA_QUERY } as MediaQueryListEvent;
      for (const cb of Array.from(listeners)) {
        cb(event);
      }
    },
    listenerCount() {
      return listeners.size;
    },
    restore() {
      if (prevWindow === undefined) {
        delete (globalThis as Record<string, unknown>).window;
      } else {
        (globalThis as Record<string, unknown>).window = prevWindow;
      }
      if (prevDocument === undefined) {
        delete (globalThis as Record<string, unknown>).document;
      } else {
        (globalThis as Record<string, unknown>).document = prevDocument;
      }
    },
  };
}

let activeEnv: MockEnv | null = null;

afterEach(() => {
  activeEnv?.restore();
  activeEnv = null;
});

describe("theme mode metadata & dropdown options", () => {
  it("exposes all 3 direct-select theme options with accurate Chinese labels", () => {
    assert.deepEqual(THEME_MODE_OPTIONS, [
      { mode: "system", label: "跟随系统" },
      { mode: "light", label: "浅色模式" },
      { mode: "dark", label: "深色模式" },
    ]);
  });

  it("returns selector metadata without legacy click-to-cycle wording", () => {
    const sysDark = getThemeModeMeta("system", "dark");
    assert.equal(sysDark.label, "跟随系统");
    assert.equal(sysDark.ariaLabel, "外观主题：跟随系统");
    assert.equal(sysDark.tooltip, "外观主题：跟随系统（当前深色）");
    assert.ok(!sysDark.tooltip.includes("点击切换"));

    const sysLight = getThemeModeMeta("system", "light");
    assert.equal(sysLight.label, "跟随系统");
    assert.equal(sysLight.ariaLabel, "外观主题：跟随系统");
    assert.equal(sysLight.tooltip, "外观主题：跟随系统（当前浅色）");

    const light = getThemeModeMeta("light", "light");
    assert.equal(light.label, "浅色模式");
    assert.equal(light.ariaLabel, "外观主题：浅色模式");
    assert.equal(light.tooltip, "外观主题：浅色模式");
    assert.ok(!light.tooltip.includes("点击切换"));

    const dark = getThemeModeMeta("dark", "dark");
    assert.equal(dark.label, "深色模式");
    assert.equal(dark.ariaLabel, "外观主题：深色模式");
    assert.equal(dark.tooltip, "外观主题：深色模式");
    assert.ok(!dark.tooltip.includes("点击切换"));
  });
});

describe("theme persistence, DOM sync, and OS prefers-color-scheme tracking", () => {
  it("falls back to system default when storage is unset or invalid", () => {
    activeEnv = installMockBrowserEnv(false);
    assert.equal(getStoredTheme(), DEFAULT_THEME);

    activeEnv.storage.set(THEME_STORAGE_KEY, "invalid-value");
    assert.equal(getStoredTheme(), "system");

    activeEnv.storage.set(THEME_STORAGE_KEY, "dark");
    assert.equal(getStoredTheme(), "dark");
  });

  it("applies dark, light, and system modes to documentElement and persists to localStorage", () => {
    activeEnv = installMockBrowserEnv(true);

    // Explicit light mode overrides dark OS preference
    assert.equal(applyTheme("light", true), "light");
    assert.equal(activeEnv.classes.has("dark"), false);
    assert.equal(activeEnv.dataset.theme, "light");
    assert.equal(activeEnv.dataset.themeMode, "light");
    assert.equal(activeEnv.colorScheme, "light");
    assert.equal(activeEnv.storage.get(THEME_STORAGE_KEY), "light");

    // Explicit dark mode
    assert.equal(applyTheme("dark", true), "dark");
    assert.equal(activeEnv.classes.has("dark"), true);
    assert.equal(activeEnv.dataset.theme, "dark");
    assert.equal(activeEnv.dataset.themeMode, "dark");
    assert.equal(activeEnv.colorScheme, "dark");
    assert.equal(activeEnv.storage.get(THEME_STORAGE_KEY), "dark");

    // System mode resolves to OS dark preference
    assert.equal(applyTheme("system", true), "dark");
    assert.equal(activeEnv.classes.has("dark"), true);
    assert.equal(activeEnv.dataset.theme, "dark");
    assert.equal(activeEnv.dataset.themeMode, "system");
    assert.equal(activeEnv.storage.get(THEME_STORAGE_KEY), "system");
  });

  it("initTheme restores persisted mode without mutating localStorage", () => {
    activeEnv = installMockBrowserEnv(true);

    // Unset storage -> resolves system (dark) without writing to storage
    const initial = initTheme();
    assert.deepEqual(initial, { theme: "system", resolvedTheme: "dark" });
    assert.equal(activeEnv.storage.has(THEME_STORAGE_KEY), false);
    assert.equal(activeEnv.classes.has("dark"), true);

    // Stored light -> restores light cleanly
    activeEnv.storage.set(THEME_STORAGE_KEY, "light");
    const restored = initTheme();
    assert.deepEqual(restored, { theme: "light", resolvedTheme: "light" });
    assert.equal(activeEnv.classes.has("dark"), false);
  });

  it("subscribes to OS color-scheme changes and cleans up on unsubscribe", () => {
    activeEnv = installMockBrowserEnv(false);
    assert.equal(getSystemTheme(), "light");
    assert.equal(resolveTheme("system"), "light");

    const received: string[] = [];
    const unsubscribe = subscribeSystemTheme((next) => {
      received.push(next);
    });
    assert.equal(activeEnv.listenerCount(), 1);

    activeEnv.setSystemDark(true);
    activeEnv.setSystemDark(false);
    assert.deepEqual(received, ["dark", "light"]);

    unsubscribe();
    assert.equal(activeEnv.listenerCount(), 0);

    activeEnv.setSystemDark(true);
    assert.deepEqual(received, ["dark", "light"]);
  });
});
