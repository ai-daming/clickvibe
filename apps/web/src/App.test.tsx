import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import App from './App'

describe('App shell', () => {
  it('renders the logo and the two navigation views', () => {
    render(<App />)
    expect(screen.getByRole('img', { name: 'ClickVibe 标志' })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: '需求工作台' })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: '运维与观察' })).toBeInTheDocument()
  })

  it('defaults to the workspace view and switches to ops on click', async () => {
    const user = userEvent.setup()
    render(<App />)
    expect(screen.getByLabelText('需求工作台')).toBeInTheDocument()
    await user.click(screen.getByRole('tab', { name: '运维与观察' }))
    expect(screen.getByLabelText('运维与观察')).toBeInTheDocument()
    expect(screen.queryByLabelText('需求工作台')).not.toBeInTheDocument()
  })
})
