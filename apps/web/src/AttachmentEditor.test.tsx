import { afterEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import AttachmentEditor, { type AttachmentSet } from './components/AttachmentEditor'

afterEach(() => {
  vi.unstubAllGlobals()
})

// A small stateful wrapper so the editor behaves exactly as in production.
function Harness({ onError }: { onError: (m: string) => void }) {
  const [value, setValue] = useState<AttachmentSet>({ files: [], refs: [] })
  return <AttachmentEditor value={value} onChange={setValue} onError={onError} />
}

describe('AttachmentEditor', () => {
  it('accepts files up to the limits and rejects over-limit batches whole', async () => {
    const onError = vi.fn()
    const user = userEvent.setup()
    render(<Harness onError={onError} />)
    const input = screen.getByLabelText('选择要上传的文件') as HTMLInputElement
    const f = (n: number) => new File([new ArrayBuffer(10)], `f${n}.txt`, { type: 'text/plain' })
    await user.upload(input, [f(1), f(2)])
    expect(screen.getByText(/2 项 ·/)).toBeInTheDocument()
    expect(onError).not.toHaveBeenCalled()
    await user.upload(input, Array.from({ length: 9 }, (_, i) => f(i + 3)))
    expect(onError).toHaveBeenLastCalledWith(expect.stringContaining('附件上限 10 个'))
    expect(screen.getByText(/2 项 ·/)).toBeInTheDocument() // over-limit batch fully rejected
    // Removing a file frees a slot.
    await user.click(screen.getByRole('button', { name: '移除 f1.txt' }))
    await user.upload(input, [f(3)])
    expect(screen.getByText(/2 项 ·/)).toBeInTheDocument()
  })

  it('keeps the file picker and removes the standalone reference entry', () => {
    render(<Harness onError={() => {}} />)
    expect(screen.getByRole('button', { name: '添加文件' })).toBeVisible()
    expect(screen.queryByRole('button', { name: '添加引用' })).not.toBeInTheDocument()
  })

  it('counts already supplied references toward the shared 10-item cap', async () => {
    const onError = vi.fn()
    const refs = Array.from({ length: 10 }, () => ({ name: 'n', ref: 'r' }))
    render(<AttachmentEditor value={{ files: [], refs }} onChange={() => {}} onError={onError} />)
    await userEvent.setup().upload(screen.getByLabelText('选择要上传的文件'), new File(['x'], 'extra.txt'))
    expect(onError).toHaveBeenCalledWith(expect.stringContaining('附件上限 10 个'))
  })

  it('shows the visible limit hint', () => {
    render(<Harness onError={() => {}} />)
    expect(screen.getByText('最多 10 个文件，合计 50 MiB')).toBeInTheDocument()
  })
})
