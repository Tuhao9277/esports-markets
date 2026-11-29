import { fileURLToPath } from "node:url";
import { defineConfig } from "vitest/config";
import react from "@vitejs/plugin-react";

// The gateway (:8080) is the only backend origin; it proxies /api/v1/data to
// the settlement service.
const gateway = process.env.ESM_GATEWAY ?? "http://localhost:8080";
const contracts = fileURLToPath(new URL("../contracts", import.meta.url));
const config = fileURLToPath(new URL("../config", import.meta.url));

export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: { "@contracts": contracts, "@config": config },
  },
  server: {
    port: 5173,
    // The mock layer imports contracts/fixtures/*.json and config/market.json, which live outside web/.
    fs: { allow: [".", contracts, config] },
    proxy: {
      "/api": gateway,
      "/admin": gateway,
      "/ws": { target: gateway.replace("http", "ws"), ws: true },
    },
  },
  test: {
    environment: "jsdom",
    include: ["src/**/*.test.{ts,tsx}"],
    restoreMocks: true,
  },
});
