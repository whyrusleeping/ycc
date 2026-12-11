import { fileURLToPath } from "node:url";
import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";
import { trackedNames } from "./scripts/trackedNames";

const here = fileURLToPath(new URL(".", import.meta.url));
const daemon = process.env.YCC_DAEMON ?? "http://127.0.0.1:8787";

// The production bundle is committed under internal/web/dist and embedded into
// the daemon binary; see scripts/build.mjs for the freshness manifest.
export default defineConfig({
  root: here,
  base: "/",
  plugins: [react()],
  // The analytics catalog: every literal action and view name in src.
  define: { __YCC_TRACKED__: JSON.stringify(trackedNames(fileURLToPath(new URL("./src", import.meta.url)))) },
  build: {
    outDir: fileURLToPath(new URL("../../internal/web/dist", import.meta.url)),
    emptyOutDir: true,
    assetsDir: "assets",
    sourcemap: false,
    // Keep the bundle self-contained: no inline data-URL assets that would need
    // a looser Content-Security-Policy.
    assetsInlineLimit: 0,
    // One app chunk (React, router, query, protobuf runtime, generated client).
    chunkSizeWarningLimit: 1024,
  },
  server: {
    // Keep Connect calls and signed video requests on the app's origin in dev.
    proxy: {
      "/ycc.v1.SessionService": daemon,
      "^/file-video(?:\\?|$)": {
        target: daemon,
        changeOrigin: true,
        configure(proxy) {
          // Vite logs req.url on a proxy error; omit the credential from that log.
          proxy.on("error", (_error, req) => { req.url = "/file-video"; });
        },
      },
    },
  },
  test: {
    include: ["test/**/*.test.{ts,tsx}"],
    environment: "node",
  },
});
