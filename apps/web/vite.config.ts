import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// The built bundle is embedded into the Go server binary and served at the
// root path /.
export default defineConfig({
  plugins: [react()],
  base: '/',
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
