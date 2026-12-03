import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import pkg from "./package.json" with { type: "json" };

export default defineConfig({
  root: "contour",
  base: "/canvas/",
  publicDir: "../public",
  plugins: [react()],
  define: {
    "import.meta.env.VITE_OS_API_BASE": JSON.stringify("/"),
    __OS_BUILD__: JSON.stringify(process.env.MEMQL_OS_BUILD || pkg.version),
    __OS_LOCAL_COCKPIT__: "null",
  },
  build: { outDir: "../dist-contour", emptyOutDir: true, assetsDir: "assets" },
});
