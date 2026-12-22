import '@testing-library/jest-dom/vitest'
import './src/test/localstorage'

// jsdom lacks blob URL helpers; image attachment previews call them.
if (typeof URL.createObjectURL !== 'function') {
  URL.createObjectURL = () => 'blob:preview'
  URL.revokeObjectURL = () => {}
}
