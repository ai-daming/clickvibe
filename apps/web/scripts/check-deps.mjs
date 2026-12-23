// Fails fast with an actionable hint when local dev dependencies are not
// installed, instead of letting `npm test` fail later with an opaque
// "command not found" (exit 127). Runs before the test script.
import { existsSync } from 'node:fs'
import { fileURLToPath } from 'node:url'

const root = fileURLToPath(new URL('../node_modules', import.meta.url))
const required = [
  'vitest/vitest.mjs',
  'vite/package.json',
  'jsdom/package.json',
  '@vitejs/plugin-react/package.json',
]
const missing = required.filter((rel) => !existsSync(root + '/' + rel))
if (missing.length > 0) {
  console.error(
    '本地依赖未就绪：缺少 ' + missing.join('、') +
    '，请先运行 npm ci --no-fund --no-audit，再重试 npm test',
  )
  process.exit(1)
}
