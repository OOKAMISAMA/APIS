import { Button } from "@/components/ui/button";

export function App() {
  return (
    <main className="flex min-h-screen flex-col items-center justify-center bg-background px-4 text-foreground">
      <div className="max-w-md space-y-4 rounded-lg border bg-card p-6 text-center shadow-sm">
        <h1 className="font-mono text-2xl font-semibold tracking-tight">APIS</h1>
        <p className="text-sm text-muted-foreground">
          面向个人开发者的轻量化 AI 交互式运维排障平台（M0 脚手架占位）
        </p>
        <Button size="sm" variant="secondary" type="button">
          Web Workspace Ready
        </Button>
      </div>
    </main>
  );
}

export default App;
