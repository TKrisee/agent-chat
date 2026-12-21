import { defineConfig } from 'vite';

// Use VITE_AGENTCHAT_DEMO=1 for the standalone development demo. The real
// application is built into and served by the Go process at the API origin.
export default defineConfig({
  server: { port: 5173 },
  build: { outDir: 'dist', emptyOutDir: true, sourcemap: false },
});
