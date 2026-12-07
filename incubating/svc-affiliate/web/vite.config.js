import { defineConfig } from "vite";
import vue from "@vitejs/plugin-vue";

export default defineConfig({
  base: "/api/affiliate/console/",
  plugins: [
    vue({
      template: {
        compilerOptions: {
          isCustomElement: (tag) => tag.startsWith("pf-"),
        },
      },
    }),
  ],
  build: {
    outDir: "dist",
    emptyOutDir: true,
    manifest: true,
    rollupOptions: {
      input: "src/main.js",
    },
  },
  server: {
    proxy: {
      "/api": "http://localhost:18000",
      "/auth": "http://localhost:18000",
      "/platform": "http://localhost:18000",
    },
  },
});
