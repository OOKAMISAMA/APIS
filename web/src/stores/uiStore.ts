import { create } from "zustand";
import {
  applyTheme,
  getStoredTheme,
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

export interface UIState {
  theme: ThemeMode;
  sidebarCollapsed: boolean;
  mobileDrawerOpen: boolean;

  setTheme: (theme: ThemeMode) => void;
  toggleTheme: () => void;
  setSidebarCollapsed: (collapsed: boolean) => void;
  toggleSidebar: () => void;
  setMobileDrawerOpen: (open: boolean) => void;
  toggleMobileDrawer: () => void;
  closeMobileDrawer: () => void;
}

export const useUIStore = create<UIState>((set, get) => ({
  theme: getStoredTheme(),
  sidebarCollapsed: getStoredSidebarCollapsed(),
  mobileDrawerOpen: false,

  setTheme: (theme) => {
    applyTheme(theme, true);
    set({ theme });
  },

  toggleTheme: () => {
    const next: ThemeMode = get().theme === "dark" ? "light" : "dark";
    applyTheme(next, true);
    set({ theme: next });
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
