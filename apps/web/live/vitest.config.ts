import { mergeConfig } from 'vitest/config'
import base from '../vite.config'

// Run only with the isolated Server started by TestWorkbenchReplies.
export default mergeConfig(base, {
  test: { include: ['live/*.live.tsx'], testTimeout: 45000 },
})
