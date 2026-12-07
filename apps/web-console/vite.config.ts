import { fileURLToPath } from 'node:url'
import tailwindcss from '@tailwindcss/vite'
import react from '@vitejs/plugin-react'
import { defineConfig } from 'vite'

// The daemon control API address used by the dev-server proxy and `vite preview`.
// Override with CLICKVIBE_DAEMON_ORIGIN (e.g. http://127.0.0.1:9000).
const daemonOrigin = process.env.CLICKVIBE_DAEMON_ORIGIN ?? 'http://127.0.0.1:7857'

// Build output is consumed by the Go daemon's embed FS (apps/daemon/internal/webui).
const distDir = fileURLToPath(new URL('../daemon/internal/webui/dist', import.meta.url))

export default defineConfig({
  plugins: [react(), tailwindcss()],
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  build: {
    outDir: distDir,
    emptyOutDir: true,
    target: 'es2022',
  },
  server: {
    proxy: {
      // Relative /api/v1 requests from the SPA hit the local daemon during dev.
      '/api/v1': {
        target: daemonOrigin,
        // Cookie-auth writes compare the browser Origin with Host and protocol.
        changeOrigin: false,
        xfwd: true,
      },
    },
  },
})
