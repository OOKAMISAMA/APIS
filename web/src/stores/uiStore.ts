import { create } from "zustand";
import {
  applyTheme,
  getNextTheme,
  getStoredTheme,
  resolveTheme,
  type ResolvedTheme,
  type ThemeMode,
} from "@/lib/theme";

const SIDEBAR_STORAGE_KEY = "apis.sidebarCollapsed";

function getStoredSidebarCollapsed(): boolean {
  if (typeof window === "undefined") return false;
  try {
    return window.localStorage.getItem(SIDEBAR_STORAGE_KEY) === "true";
  } catch {
    return false;
  }
}

function persistSidebarCollapsed(collapsed: boolean): void {
  if (typeof window === "undefined") return;
  try {
    window.localStorage.setItem(SIDEBAR_STORAGE_KEY, String(collapsed));
  } catch {
    // Ignore storage access errors.
  }
}

const initialTheme = getStoredTheme();

export interface UIState {
  theme: ThemeMode;
  resolvedTheme: ResolvedTheme;
  sidebarCollapsed: boolean;
  mobileDrawerOpen: boolean;

  setTheme: (theme: ThemeMode) => void;
  toggleTheme: () => void;
  syncSystemTheme: () => void;
  setSidebarCollapsed: (collapsed: boolean) => void;
  toggleSidebar: () => void;
  setMobileDrawerOpen: (open: boolean) => void;
  toggleMobileDrawer: () => void;
  closeMobileDrawer: () => void;
}

export const useUIStore = create<UIState>((set, get) => ({
  theme: initialTheme,
  resolvedTheme: resolveTheme(initialTheme),
  sidebarCollapsed: getStoredSidebarCollapsed(),
  mobileDrawerOpen: false,

  setTheme: (theme) => {
    const resolvedTheme = applyTheme(theme, true);
    set({ theme, resolvedTheme });
  },

  toggleTheme: () => {
    const next = getNextTheme(get().theme);
    const resolvedTheme = applyTheme(next, true);
    set({ theme: next, resolvedTheme });
  },

  syncSystemTheme: () => {
    if (get().theme !== "system") return;
    const resolvedTheme = applyTheme("system", false);
    set({ resolvedTheme });
  },

  setSidebarCollapsed: (collapsed) => {
    persistSidebarCollapsed(collapsed);
    set({ sidebarCollapsed: collapsed });
  },

  toggleSidebar: () => {
    const next = !get().sidebarCollapsed;
    persistSidebarCollapsed(next);
    set({ sidebarCollapsed: next });
  },

  setMobileDrawerOpen: (open) => {
    set({ mobileDrawerOpen: open });
  },

  toggleMobileDrawer: () => {
    set((state) => ({ mobileDrawerOpen: !state.mobileDrawerOpen }));
  },

  closeMobileDrawer: () => {
    set({ mobileDrawerOpen: false });
  },
}));
