import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// The built bundle is embedded into the Go server binary and served under
// the transitional /app/ path, next to the legacy console at /.
export default defineConfig({
  plugins: [react()],
  base: '/app/',
  build: {
    outDir: 'embed/dist',
    emptyOutDir: true,
  },
  test: {
    environment: 'jsdom',
    globals: true,
    setupFiles: './vitest.setup.ts',
  },
})
