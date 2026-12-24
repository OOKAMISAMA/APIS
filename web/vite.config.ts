import path from "node:path";
import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

const apiProxyTarget =
  process.env.VITE_API_PROXY_TARGET || "http://127.0.0.1:18080";
const proxyChangeOrigin =
  process.env.VITE_API_PROXY_CHANGE_ORIGIN === "true" ||
  apiProxyTarget.startsWith("https://");

export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: {
      "@": path.resolve(__dirname, "./src"),
    },
  },
  server: {
    proxy: {
      "/api": {
        target: apiProxyTarget,
        changeOrigin: proxyChangeOrigin,
        ws: true,
      },
    },
  },
});
