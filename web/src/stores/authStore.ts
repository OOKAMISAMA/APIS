import { create } from "zustand";
import {
  api,
  APIError,
  setAuthToken,
  setUnauthorizedHandler,
} from "@/lib/api";
import { useSSEStore } from "@/stores/sseStore";

export type AuthStatus = "unknown" | "authenticated" | "unauthenticated";

export interface AuthState {
  status: AuthStatus;
  initialized: boolean;
  username: string | null;
  expiresAt: string | null;
  loading: boolean;
  backendReachable: boolean;
  error: string | null;

  checkAuth: () => Promise<void>;
  login: (password: string, username?: string) => Promise<void>;
  setup: (password: string, username?: string) => Promise<void>;
  logout: () => Promise<void>;
  handleUnauthorized: () => void;
  clearError: () => void;
}

let inFlightCheckAuth: Promise<void> | null = null;

export const useAuthStore = create<AuthState>((set) => ({
  status: "unknown",
  initialized: true,
  username: null,
  expiresAt: null,
  loading: false,
  backendReachable: true,
  error: null,

  checkAuth: async () => {
    if (inFlightCheckAuth) {
      return inFlightCheckAuth;
    }

    inFlightCheckAuth = (async () => {
      set({ loading: true, error: null });
      try {
        const res = await api.auth.status();
        if (res.authenticated) {
          set({
            status: "authenticated",
            initialized: res.initialized,
            username: res.username || "admin",
            loading: false,
            backendReachable: true,
            error: null,
          });
          const sse = useSSEStore.getState();
          sse.connect();
          void sse.hydrateSummary();
        } else {
          setAuthToken(null);
          useSSEStore.getState().disconnect();
          set({
            status: "unauthenticated",
            initialized: res.initialized,
            username: null,
            expiresAt: null,
            loading: false,
            backendReachable: true,
            error: null,
          });
        }
      } catch (err) {
        setAuthToken(null);
        useSSEStore.getState().disconnect();
        const isNetworkError = err instanceof APIError && err.status === 0;
        set({
          status: "unauthenticated",
          initialized: true,
          username: null,
          expiresAt: null,
          loading: false,
          backendReachable: !isNetworkError,
          error: isNetworkError
            ? null
            : err instanceof Error
              ? err.message
              : "会话状态检查失败",
        });
      } finally {
        inFlightCheckAuth = null;
      }
    })();

    return inFlightCheckAuth;
  },

  login: async (password, username) => {
    set({ loading: true, error: null });
    try {
      const payload = username?.trim()
        ? { password, username: username.trim() }
        : { password };
      const res = await api.auth.login(payload);
      setAuthToken(res.token);
      set({
        status: "authenticated",
        initialized: true,
        username: res.user?.username || username?.trim() || "admin",
        expiresAt: res.expires_at ?? null,
        loading: false,
        backendReachable: true,
        error: null,
      });
      const sse = useSSEStore.getState();
      sse.connect();
      void sse.hydrateSummary();
    } catch (err) {
      const message =
        err instanceof APIError
          ? err.message
          : "登录失败，请检查密码或服务连接";
      set({
        loading: false,
        backendReachable: !(err instanceof APIError && err.status === 0),
        error: message,
      });
      throw err;
    }
  },

  setup: async (password, username) => {
    set({ loading: true, error: null });
    try {
      const payload = username?.trim()
        ? { password, username: username.trim() }
        : { password };
      const res = await api.auth.setup(payload);
      setAuthToken(res.token);
      set({
        status: "authenticated",
        initialized: true,
        username: res.user?.username || username?.trim() || "admin",
        expiresAt: res.expires_at ?? null,
        loading: false,
        backendReachable: true,
        error: null,
      });
      const sse = useSSEStore.getState();
      sse.connect();
      void sse.hydrateSummary();
    } catch (err) {
      const message =
        err instanceof APIError
          ? err.message
          : "初始化管理员密码失败，请稍后重试";
      set({
        loading: false,
        backendReachable: !(err instanceof APIError && err.status === 0),
        error: message,
      });
      throw err;
    }
  },

  logout: async () => {
    useSSEStore.getState().disconnect();
    try {
      await api.auth.logout();
    } catch {
      // Proceed with local logout even if token already expired or server unreachable.
    } finally {
      setAuthToken(null);
      set({
        status: "unauthenticated",
        username: null,
        expiresAt: null,
        loading: false,
        error: null,
      });
    }
  },

  handleUnauthorized: () => {
    useSSEStore.getState().disconnect();
    setAuthToken(null);
    set({
      status: "unauthenticated",
      username: null,
      expiresAt: null,
      loading: false,
    });
  },

  clearError: () => set({ error: null }),
}));

// Register global 401 handler so any expired/revoked request drops cleanly back to login.
setUnauthorizedHandler(() => {
  const state = useAuthStore.getState();
  if (state.status === "authenticated") {
    state.handleUnauthorized();
  }
});
