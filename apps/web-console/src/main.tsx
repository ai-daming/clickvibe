import { QueryClientProvider } from '@tanstack/react-query'
import { type ReactNode, StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { BrowserRouter } from 'react-router'

import { queryClient } from '@/api/query-client'
import { LoginGate } from '@/components/login-gate'
import { AppRoutes } from '@/routes/app-routes'
import { useSessionStore } from '@/session/store'
import { ThemeProvider } from '@/theme/theme-control'
import './styles.css'
import './components/ui/cn.css'

/**
 * Session gate: while the phase is not `ready` the router stays unmounted
 * and the login screen shows. The gate also verifies any stored token on
 * reload before the shell (and its stream) mounts.
 */
function SessionGate({ children }: { children: ReactNode }) {
  const phase = useSessionStore((s) => s.phase)
  if (phase === 'ready') return <>{children}</>
  if (phase === 'boot')
    return (
      <main role="status" className="grid min-h-dvh place-items-center">
        Verifying session…
      </main>
    )
  return <LoginGate />
}

const container = document.getElementById('root')
if (!container) throw new Error('missing #root element')
void useSessionStore.getState().bootstrap()

createRoot(container).render(
  <StrictMode>
    <ThemeProvider>
      <QueryClientProvider client={queryClient}>
        <BrowserRouter>
          <SessionGate>
            <AppRoutes />
          </SessionGate>
        </BrowserRouter>
      </QueryClientProvider>
    </ThemeProvider>
  </StrictMode>,
)
