import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";

// The built app is served by the daftpunk server from web/dist. During development, `npm run dev`
// proxies the API to a running server; DAFTPUNK_URL picks which one (default port 8090). The
// proxy keeps the browser's Host and Origin, which the server's request checks accept for
// localhost.
export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: { outDir: "dist", emptyOutDir: true },
  server: {
    port: 5173,
    proxy: { "/api": { target: process.env.DAFTPUNK_URL ?? "http://127.0.0.1:8090", changeOrigin: false } },
  },
});
