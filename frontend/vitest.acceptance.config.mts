import { fileURLToPath } from "node:url";
import { defineConfig } from "vitest/config";

export default defineConfig({
  resolve: {
    alias: { "@": fileURLToPath(new URL("./src", import.meta.url)) },
  },
  test: {
    environment: "jsdom",
    include: ["acceptance/**/*.acceptance.tsx"],
    fileParallelism: false,
    testTimeout: 60000,
    hookTimeout: 30000,
    restoreMocks: true,
    clearMocks: true,
  },
});
