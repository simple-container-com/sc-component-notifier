import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { NavLink, Navigate, Route, Routes } from 'react-router-dom'
import { api, describeError } from './api/client'
import { Login } from './pages/Login'
import { Tenants } from './pages/Tenants'
import { Channels } from './pages/Channels'
import { Routing } from './pages/Routing'
import { Defaults } from './pages/Defaults'
import { Deliveries } from './pages/Deliveries'

// The pages, in the order an operator works through them: what can be
// reached, what decides where things go, what actually happened.
const NAV = [
  { to: '/channels', label: 'Channels' },
  { to: '/routing', label: 'Routing' },
  { to: '/defaults', label: 'Fallback' },
  { to: '/deliveries', label: 'Deliveries' },
  { to: '/tenants', label: 'Tenants' },
] as const

export function App() {
  // The probe is unauthenticated on the Go side precisely so this can
  // run before any cookie exists.
  const session = useQuery({ queryKey: ['session'], queryFn: api.session, retry: false })
  const qc = useQueryClient()
  const logout = useMutation({
    mutationFn: api.logout,
    onSuccess: () => void qc.invalidateQueries(),
  })

  if (session.isLoading) return <p style={{ textAlign: 'center', marginTop: '4rem' }}>Starting…</p>
  if (session.error) {
    return (
      <p style={{ color: '#c00', textAlign: 'center', marginTop: '4rem' }}>
        {describeError(session.error)}
      </p>
    )
  }
  // Rendered WITHOUT a redirect, so the URL survives the sign-in: an
  // operator who followed a link to /deliveries and had to log in lands
  // on /deliveries, not on the first page with the link lost. Every
  // route below is operator-gated server-side regardless — the session
  // check here only decides what to render.
  if (!session.data?.authenticated) return <Login session={session.data!} />

  return (
    <main
      style={{
        fontFamily: 'system-ui, sans-serif',
        maxWidth: 1100,
        margin: '2rem auto',
        padding: '0 1rem',
      }}
    >
      <header
        style={{
          borderBottom: '1px solid #ddd',
          paddingBottom: '0.5rem',
          marginBottom: '1rem',
          display: 'flex',
          alignItems: 'baseline',
          gap: '0.75rem',
        }}
      >
        <div>
          <h1 style={{ margin: 0 }}>Notifier</h1>
          <p style={{ color: '#666', margin: '0.25rem 0 0' }}>
            Routes failure events from SC components — backup runs, service health — to Telegram and
            webhooks.
          </p>
        </div>
        {/*
          The build serving this page. Small and grey on purpose — it is
          not information an operator needs while working, but it tells
          them at a glance whether the page they are looking at came
          from the build they just merged. A scripted smoke reads the
          same value off /healthz instead.
        */}
        {session.data.version && (
          <code
            style={{ marginLeft: 'auto', color: '#999', fontSize: '0.8rem' }}
            title="Build serving this page"
          >
            {session.data.version}
          </code>
        )}
        <button
          onClick={() => logout.mutate()}
          disabled={logout.isPending}
          style={{
            marginLeft: session.data.version ? undefined : 'auto',
            padding: '0.35rem 0.75rem',
            cursor: 'pointer',
          }}
        >
          Sign out
        </button>
      </header>

      <nav
        style={{
          display: 'flex',
          gap: '0.25rem',
          borderBottom: '1px solid #ddd',
          marginBottom: '1.5rem',
        }}
      >
        {NAV.map((item) => (
          <NavLink
            key={item.to}
            to={item.to}
            style={({ isActive }) => ({
              padding: '0.5rem 0.9rem',
              textDecoration: 'none',
              color: isActive ? '#111' : '#666',
              borderBottom: isActive ? '2px solid #333' : '2px solid transparent',
              marginBottom: -1,
              fontWeight: isActive ? 600 : 400,
            })}
          >
            {item.label}
          </NavLink>
        ))}
      </nav>

      <Routes>
        <Route path="/channels" element={<Channels />} />
        <Route path="/routing" element={<Routing />} />
        <Route path="/defaults" element={<Defaults />} />
        <Route path="/deliveries" element={<Deliveries />} />
        <Route path="/tenants" element={<Tenants />} />
        {/*
          Channels is the landing page, not Tenants: a notifier with no
          reachable channel delivers nothing, so it is the first thing
          worth seeing. `replace` keeps the empty entry out of the back
          button.
        */}
        <Route path="/" element={<Navigate to="/channels" replace />} />
        {/*
          An unknown path renders the SPA, so it has to say something.
          The server already serves index.html for any extension-less
          path it does not have (see internal/ui/spa.go) — which is what
          makes a deep link work at all, and also means a typo'd URL
          arrives here rather than 404ing.
        */}
        <Route
          path="*"
          element={
            <div>
              <h2>No such page</h2>
              <p style={{ color: '#666' }}>
                That URL is not one of this dashboard's pages. Pick one above.
              </p>
            </div>
          }
        />
      </Routes>
    </main>
  )
}
