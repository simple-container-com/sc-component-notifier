import type React from 'react'

// Shared presentational primitives.
//
// Inline styles, matching the pages that existed before this slice —
// the SPA ships no CSS framework and is served from a Go embed, so a
// stylesheet would be one more asset to keep in the bundle for four
// pages of tables. Collected here rather than copied per page so the
// four new pages cannot drift into four table styles.

export const table: React.CSSProperties = { width: '100%', borderCollapse: 'collapse' }
export const headRow: React.CSSProperties = { borderBottom: '2px solid #333' }
export const th: React.CSSProperties = { textAlign: 'left', padding: '0.5rem' }
export const td: React.CSSProperties = { padding: '0.5rem', verticalAlign: 'top' }
export const mono: React.CSSProperties = { fontFamily: 'monospace' }
export const muted: React.CSSProperties = { color: '#666' }
export const danger: React.CSSProperties = { color: '#c00' }

export const card: React.CSSProperties = {
  border: '1px solid #ddd',
  borderRadius: 8,
  padding: '1rem',
  marginBottom: '1.5rem',
}

export const input: React.CSSProperties = {
  padding: '0.4rem',
  boxSizing: 'border-box',
  width: '100%',
}

export const button: React.CSSProperties = { padding: '0.35rem 0.75rem', cursor: 'pointer' }

// Pill is the small bordered label used for states (managed, enabled,
// delivered, …).
export function Pill({
  children,
  tone = 'neutral',
  title,
}: {
  children: React.ReactNode
  tone?: 'neutral' | 'good' | 'bad' | 'warn'
  title?: string
}) {
  const colours: Record<string, { border: string; color: string; background: string }> = {
    neutral: { border: '#ddd', color: '#555', background: '#fafafa' },
    good: { border: '#b7d9b7', color: '#2a6b2a', background: '#f3faf3' },
    bad: { border: '#e2b6b6', color: '#a12a2a', background: '#fdf5f5' },
    warn: { border: '#e5d4a1', color: '#7a5c13', background: '#fdfaf1' },
  }
  const c = colours[tone]
  return (
    <span
      title={title}
      style={{
        display: 'inline-block',
        border: `1px solid ${c.border}`,
        color: c.color,
        background: c.background,
        borderRadius: '0.25rem',
        padding: '0.1rem 0.4rem',
        fontSize: '0.8rem',
        whiteSpace: 'nowrap',
      }}
    >
      {children}
    </span>
  )
}

// ManagedPill marks a server.yaml-declared object. The tooltip says
// where to change it: a disabled control with no explanation reads as a
// permission problem the operator does not have.
export function ManagedPill({ what }: { what: string }) {
  return (
    <Pill tone="warn" title={`Declared in server.yaml. Edit it there and redeploy — the API refuses a write to a managed ${what}.`}>
      server.yaml
    </Pill>
  )
}

// Notice renders an operator-facing message. `tone` carries the meaning;
// the text is always the server's own wording where there is one,
// because the server's message names the cause and a re-phrased one
// does not.
export function Notice({ tone, children }: { tone: 'error' | 'ok' | 'info'; children: React.ReactNode }) {
  const style: React.CSSProperties =
    tone === 'error'
      ? { color: '#a12a2a', background: '#fdf5f5', border: '1px solid #e2b6b6' }
      : tone === 'ok'
        ? { color: '#2a6b2a', background: '#f3faf3', border: '1px solid #b7d9b7' }
        : { color: '#555', background: '#fafafa', border: '1px solid #ddd' }
  return (
    <p
      style={{
        ...style,
        borderRadius: 6,
        padding: '0.5rem 0.75rem',
        margin: '0.75rem 0',
        fontSize: '0.9rem',
        whiteSpace: 'pre-wrap',
      }}
    >
      {children}
    </p>
  )
}

// csvToList / listToCsv convert between a comma-separated text input and
// the string arrays the API takes.
//
// Empty entries are DROPPED rather than passed through: the Go side
// refuses a channel with an empty entry in `sources`, so a trailing
// comma in a text field would otherwise produce a 400 the operator
// cannot see the cause of.
export function csvToList(raw: string): string[] | undefined {
  const items = raw
    .split(',')
    .map((s) => s.trim())
    .filter((s) => s !== '')
  return items.length > 0 ? items : undefined
}

export function listToCsv(items: string[] | undefined): string {
  return (items ?? []).join(', ')
}

// shortTime renders a timestamp compactly without pretending to a
// locale. ISO, seconds precision, UTC — the same form the delivery log
// and the Go logs use, so an operator can grep one for the other.
export function shortTime(iso: string | undefined): string {
  if (!iso) return '—'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  return d.toISOString().replace('T', ' ').replace(/\.\d+Z$/, 'Z')
}
