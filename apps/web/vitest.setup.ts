import '@testing-library/jest-dom/vitest'
import { afterEach } from 'vitest'
import './src/test/localstorage'

// Tests share one jsdom document per file; #946 lets the app reflect the
// workbench selection in the URL, so a stale query from a previous test
// must not leak into the next one (every test starts from a clean root
// address, exactly like a freshly opened tab).
afterEach(() => {
  window.history.replaceState(null, '', '/')
})

// jsdom lacks blob URL helpers; image attachment previews call them.
if (typeof URL.createObjectURL !== 'function') {
  URL.createObjectURL = () => 'blob:preview'
  URL.revokeObjectURL = () => {}
}
