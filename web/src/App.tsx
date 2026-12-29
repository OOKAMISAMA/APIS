import { useEffect } from "react";
import {
  BrowserRouter,
  Navigate,
  Route,
  Routes,
} from "react-router-dom";
import { Loader2, ShieldCheck } from "lucide-react";
import { AppShell } from "@/layouts/AppShell";
import { initTheme, subscribeSystemTheme } from "@/lib/theme";
import { AuditPage } from "@/pages/audit/AuditPage";
import { LoginPage } from "@/pages/login/LoginPage";
import { NodesPage } from "@/pages/nodes/NodesPage";
import { SettingsPage } from "@/pages/settings/SettingsPage";
import { UsagePage } from "@/pages/usage/UsagePage";
import { WorkbenchPage } from "@/pages/workbench/WorkbenchPage";
import { useAuthStore, useSSEStore, useUIStore } from "@/stores";

// Synchronously apply persisted theme preference (or follow OS color scheme by default) before first paint.
initTheme();

function BootScreen() {
  return (
    <div className="flex min-h-screen flex-col items-center justify-center gap-3 bg-background px-4 text-foreground">
      <div className="flex h-11 w-11 items-center justify-center rounded-xl border border-primary/35 bg-primary/15 text-primary">
        <ShieldCheck className="h-5 w-5" aria-hidden="true" />
      </div>
      <div className="flex items-center gap-2 font-mono text-sm text-muted-foreground">
        <Loader2 className="h-4 w-4 animate-spin text-primary" />
        <span>正在初始化 APIS 会话...</span>
      </div>
    </div>
  );
}

function ProtectedLayout() {
  const status = useAuthStore((s) => s.status);

  if (status === "unknown") {
    return <BootScreen />;
  }

  if (status !== "authenticated") {
    return <Navigate to="/login" replace />;
  }

  return <AppShell />;
}

function LoginRoute() {
  const status = useAuthStore((s) => s.status);

  if (status === "unknown") {
    return <BootScreen />;
  }

  if (status === "authenticated") {
    return <Navigate to="/workbench" replace />;
  }

  return <LoginPage />;
}

export function App() {
  const status = useAuthStore((s) => s.status);
  const checkAuth = useAuthStore((s) => s.checkAuth);
  const theme = useUIStore((s) => s.theme);
  const syncSystemTheme = useUIStore((s) => s.syncSystemTheme);

  useEffect(() => {
    void checkAuth();
  }, [checkAuth]);

  useEffect(() => {
    if (theme !== "system") {
      return undefined;
    }
    syncSystemTheme();
    return subscribeSystemTheme(() => {
      syncSystemTheme();
    });
  }, [theme, syncSystemTheme]);

  useEffect(() => {
    if (status !== "authenticated") {
      return undefined;
    }
    const sse = useSSEStore.getState();
    sse.connect();
    void sse.hydrateSummary();

    return () => {
      useSSEStore.getState().disconnect();
    };
  }, [status]);

  return (
    <BrowserRouter>
      <Routes>
        <Route path="/login" element={<LoginRoute />} />

        <Route element={<ProtectedLayout />}>
          <Route index element={<Navigate to="/workbench" replace />} />
          <Route path="/workbench" element={<WorkbenchPage />} />
          <Route path="/nodes" element={<NodesPage />} />
          <Route path="/audit" element={<AuditPage />} />
          <Route path="/usage" element={<UsagePage />} />
          <Route path="/settings" element={<SettingsPage />} />
        </Route>

        <Route path="*" element={<Navigate to="/workbench" replace />} />
      </Routes>
    </BrowserRouter>
  );
}

export default App;
