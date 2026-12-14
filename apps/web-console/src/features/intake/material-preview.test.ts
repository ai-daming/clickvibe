import { describe, expect, it } from 'vitest'
import { previewFailureMessage } from './material-preview'

describe('material preview failure messages', () => {
  it('distinguishes access denial from unsupported or transient failures', () => {
    expect(previewFailureMessage(403)).toContain('无权')
    expect(previewFailureMessage(401)).toContain('无权')
    expect(previewFailureMessage(415)).toContain('不支持')
    expect(previewFailureMessage(500)).toContain('暂不支持')
  })

  it('labels media element load errors the same way as fetch failures', () => {
    expect(previewFailureMessage(null, true)).toContain('无法访问')
  })
})
