import { useEffect, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  api,
  describeError,
  SEVERITIES,
  type RouteRecord,
  type RoutingPreview,
  type Severity,
} from '../api/client'
import {
  button,
  card,
  csvToList,
  headRow,
  input,
  listToCsv,
  ManagedPill,
  mono,
  muted,
  Notice,
  Pill,
  table,
  td,
  th,
} from '../ui'

// Draft is one row being edited. Every field is a string, including the
// list ones, because that is what a text input holds — converting on
// each keystroke would make a half-typed "foo," disappear.
interface Draft {
  name: string
  enabled: boolean
  minSeverity: string
  maxSeverity: string
  sources: string
  kinds: string
  channels: string
  stop: boolean
  cooldown: string
  managed: boolean

  // Carried through untouched. There is no control for labels in this
  // slice, and that is exactly why the value has to ride along: the
  // whole table is replaced on save, so a rule declaring a label
  // selector would lose it the first time an operator edited an
  // unrelated row — a silent widening of what that rule matches.
  labels?: Record<string, string>
}

function toDraft(r: RouteRecord): Draft {
  return {
    name: r.name,
    enabled: r.enabled,
    minSeverity: r.minSeverity ?? '',
    maxSeverity: r.maxSeverity ?? '',
    sources: listToCsv(r.sources),
    kinds: listToCsv(r.kinds),
    channels: listToCsv(r.channels),
    stop: r.stop ?? false,
    cooldown: r.cooldown ?? '',
    managed: r.managed,
    labels: r.labels,
  }
}

function fromDraft(d: Draft): RouteRecord {
  return {
    name: d.name.trim(),
    enabled: d.enabled,
    minSeverity: d.minSeverity || undefined,
    maxSeverity: d.maxSeverity || undefined,
    sources: csvToList(d.sources),
    kinds: csvToList(d.kinds),
    labels: d.labels,
    // Required by the API, so it is always sent — an empty array gets a
    // 400 naming the field rather than a route that matches and
    // delivers nowhere.
    channels: csvToList(d.channels) ?? [],
    stop: d.stop || undefined,
    cooldown: d.cooldown || undefined,
    // Both are server-owned and sent only to satisfy the type: RoutesPut
    // forces Managed false and re-derives createdAt from the stored row
    // of the same name, so neither value here can influence the write.
    managed: false,
  }
}

export function Routing() {
  const qc = useQueryClient()
  const routes = useQuery({ queryKey: ['routes'], queryFn: api.routes })
  const channels = useQuery({ queryKey: ['channels'], queryFn: api.channels })

  // The editable rows, and the version they were read at. Both move
  // together: a version without its table is how a stale write gets
  // sent, and the API's 409 is the only thing that would catch it.
  const [drafts, setDrafts] = useState<Draft[] | null>(null)
  const [failure, setFailure] = useState<string | null>(null)
  const [saved, setSaved] = useState<string | null>(null)

  // Seed the editor from the server on the first load, on any reload
  // that moved the version (which is what a save or somebody else's
  // write does), and whenever the drafts have been explicitly dropped.
  //
  // Guarded on the version rather than on `routes.data` itself: react-query
  // hands back a fresh array on every refetch, so an effect depending on
  // the data would re-seed on a refetch that changed nothing and wipe an
  // operator's half-finished edit — the failure mode being that a reorder
  // of six rules silently reverts mid-edit. `seeded` is a ref rather than
  // state because it must not itself trigger a render.
  const version = routes.data?.version
  const seeded = useRef<number | null>(null)
  useEffect(() => {
    if (version === undefined) return
    if (drafts !== null && seeded.current === version) return
    seeded.current = version
    setDrafts(
      // Managed rows are excluded from the editor. They come back in the
      // same `routes` array as everything else, and editing one is
      // refused with a 409 — so they are rendered separately, read-only.
      (routes.data?.routes ?? []).filter((r) => !r.managed).map(toDraft),
    )
  }, [version, drafts, routes.data])

  const save = useMutation({
    mutationFn: async (ds: Draft[]) => {
      if (version === undefined) throw new Error('the routing table has not loaded yet')
      // Managed rows are NOT sent: the API refuses any write naming one
      // with a 409, and it re-prepends them itself in their declared
      // order (order is precedence, so letting the SPA place them would
      // let a SPA rule shadow a declared one).
      return api.putRoutes(ds.map(fromDraft), version)
    },
    onSuccess: (resp) => {
      setFailure(null)
      setSaved(`Saved. The table is now at version ${resp.version}.`)
      void qc.invalidateQueries({ queryKey: ['routes'] })
    },
    onError: (e) => {
      setSaved(null)
      setFailure(describeError(e))
    },
  })

  if (routes.isLoading) return <p>Loading…</p>
  if (routes.error) return <p style={{ color: '#c00' }}>Error fetching routes: {describeError(routes.error)}</p>

  const managed = (routes.data?.routes ?? []).filter((r) => r.managed)
  const legacy = routes.data?.legacy ?? []
  const known = new Set((channels.data?.channels ?? []).map((c) => c.name))
  const rows = drafts ?? []

  // Dangling references, flagged before the save rather than after.
  // The API refuses them too (the same ValidateRouteTable the plugin
  // applies to server.yaml) — this is only so the operator sees which
  // name is wrong while they are still looking at the field.
  const dangling = new Set<string>()
  for (const d of rows) {
    for (const c of csvToList(d.channels) ?? []) {
      if (channels.data && !known.has(c)) dangling.add(c)
    }
  }

  return (
    <div>
      <h2>Routing</h2>
      <p style={{ ...muted, fontSize: '0.9em' }}>
        Rules are evaluated <strong>in order</strong> — order is precedence, and a rule with{' '}
        <code>stop</code> ends the evaluation. The whole table is saved in one write, so a reorder is
        one action rather than a sequence with no atomic point.
      </p>

      {failure && <Notice tone="error">{failure}</Notice>}
      {saved && <Notice tone="ok">{saved}</Notice>}
      {dangling.size > 0 && (
        <Notice tone="error">
          {`No such channel: ${[...dangling].join(', ')}. A route naming a channel that does not exist is refused — the save will fail until this is fixed.`}
        </Notice>
      )}

      {managed.length > 0 && (
        <div style={card}>
          <h3 style={{ marginTop: 0, fontSize: '1rem' }}>
            Declared in server.yaml <ManagedPill what="route" />
          </h3>
          <p style={{ ...muted, fontSize: '0.85em', marginTop: 0 }}>
            These are evaluated <strong>first</strong>, ahead of everything below, and cannot be
            edited or reordered here.
          </p>
          <RouteTable rows={managed.map(toDraft)} readOnly />
        </div>
      )}

      <h3 style={{ fontSize: '1rem' }}>Your rules ({rows.length})</h3>
      {rows.length === 0 && (
        <p style={muted}>
          No rules of your own. Events still route through the server.yaml rules above, each
          channel's own filters below, and the default channel.
        </p>
      )}
      <RouteTable
        rows={rows}
        onChange={(i, d) => {
          const next = [...rows]
          next[i] = d
          setDrafts(next)
        }}
        onRemove={(i) => setDrafts(rows.filter((_r, j) => j !== i))}
        onMove={(i, delta) => {
          const j = i + delta
          if (j < 0 || j >= rows.length) return
          const next = [...rows]
          const [moved] = next.splice(i, 1)
          next.splice(j, 0, moved)
          setDrafts(next)
        }}
      />

      <div style={{ marginTop: '0.75rem' }}>
        <button
          style={button}
          onClick={() =>
            setDrafts([
              ...rows,
              {
                name: '',
                enabled: true,
                minSeverity: '',
                maxSeverity: '',
                sources: '',
                kinds: '',
                channels: '',
                stop: false,
                cooldown: '',
                managed: false,
              },
            ])
          }
        >
          Add a rule
        </button>{' '}
        <button style={button} disabled={save.isPending || version === undefined} onClick={() => save.mutate(rows)}>
          {save.isPending ? 'Saving…' : 'Save the table'}
        </button>{' '}
        <button
          style={button}
          disabled={routes.isFetching}
          onClick={() => {
            setFailure(null)
            setSaved(null)
            // Dropping the drafts is what makes this work when the
            // version has NOT moved: the seeding effect skips a refetch
            // that changed nothing, so clearing the local copy is the
            // signal to re-seed from whatever the server now says.
            setDrafts(null)
            void qc.invalidateQueries({ queryKey: ['routes'] })
          }}
        >
          Discard my edits and reload
        </button>
        <span style={{ ...muted, fontSize: '0.85em', marginLeft: '0.75rem' }}>
          version {version ?? '—'}
        </span>
      </div>

      {legacy.length > 0 && (
        <div style={{ ...card, marginTop: '1.5rem' }}>
          <h3 style={{ marginTop: 0, fontSize: '1rem' }}>From each channel's own filters</h3>
          <p style={{ ...muted, fontSize: '0.85em', marginTop: 0 }}>
            Synthesised, read-only, and evaluated after the rules above. Change these on the channel
            itself. They are shown because a notifier routing fine through them would otherwise
            render as an empty table.
          </p>
          <table style={table}>
            <thead>
              <tr style={headRow}>
                <th style={th}>Rule</th>
                <th style={th}>Channel</th>
                <th style={th}>Min severity</th>
                <th style={th}>Sources</th>
                <th style={th}>Kinds</th>
                <th style={th}>State</th>
              </tr>
            </thead>
            <tbody>
              {legacy.map((l) => (
                <tr key={l.name} style={{ borderBottom: '1px solid #eee' }}>
                  <td style={{ ...td, ...mono, fontSize: '0.85em' }}>{l.name}</td>
                  <td style={{ ...td, ...mono }}>{l.channel}</td>
                  <td style={td}>{l.minSeverity}</td>
                  <td style={{ ...td, fontSize: '0.85em' }}>{l.sources?.join(', ') || 'any'}</td>
                  <td style={{ ...td, fontSize: '0.85em' }}>{l.kinds?.join(', ') || 'any'}</td>
                  <td style={td}>
                    <Pill tone={l.enabled ? 'good' : 'neutral'}>{l.enabled ? 'enabled' : 'muted'}</Pill>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      <Preview />
    </div>
  )
}

// labelPill surfaces a label selector this slice has no editor for.
//
// Shown rather than omitted because a rule whose match depends on labels
// would otherwise render identically to one that matches everything of
// its severity — and an operator debugging "why didn't this fire" would
// be reading a row that does not say what it does. The tooltip carries
// the actual selector; editing it means server.yaml or the API.
function labelPill(d: Draft) {
  const keys = Object.keys(d.labels ?? {})
  if (keys.length === 0) return null
  const rendered = keys.map((k) => `${k}=${d.labels?.[k]}`).join(', ')
  return (
    <Pill tone="neutral" title={`Also requires: ${rendered}. Not editable here; the selector is preserved unchanged on save.`}>
      {keys.length === 1 ? '1 label' : `${keys.length} labels`}
    </Pill>
  )
}

function RouteTable({

  rows,
  readOnly,
  onChange,
  onRemove,
  onMove,
}: {
  rows: Draft[]
  readOnly?: boolean
  onChange?: (i: number, d: Draft) => void
  onRemove?: (i: number) => void
  onMove?: (i: number, delta: number) => void
}) {
  if (rows.length === 0) return null
  const cell = { ...td, fontSize: '0.9em' }
  return (
    <table style={table}>
      <thead>
        <tr style={headRow}>
          <th style={th}>#</th>
          <th style={th}>Name</th>
          <th style={th}>Channels</th>
          <th style={th}>Severity</th>
          <th style={th}>Sources</th>
          <th style={th}>Kinds</th>
          <th style={th}>Cooldown</th>
          <th style={th}>Flags</th>
          {!readOnly && <th style={th} />}
        </tr>
      </thead>
      <tbody>
        {rows.map((d, i) => (
          <tr key={`${d.name}-${i}`} style={{ borderBottom: '1px solid #eee' }}>
            <td style={{ ...cell, ...mono, ...muted }}>{i + 1}</td>
            <td style={cell}>
              {readOnly ? (
                <span style={mono}>{d.name}</span>
              ) : (
                <input
                  style={input}
                  value={d.name}
                  aria-label={`rule ${i + 1} name`}
                  onChange={(e) => onChange?.(i, { ...d, name: e.target.value })}
                />
              )}
            </td>
            <td style={cell}>
              {readOnly ? (
                <span style={mono}>{d.channels}</span>
              ) : (
                <input
                  style={input}
                  value={d.channels}
                  aria-label={`rule ${i + 1} channels`}
                  placeholder="comma-separated"
                  onChange={(e) => onChange?.(i, { ...d, channels: e.target.value })}
                />
              )}
            </td>
            <td style={cell}>
              {readOnly ? (
                <span>
                  {d.minSeverity || 'any'}
                  {d.maxSeverity ? ` … ${d.maxSeverity}` : ''}
                </span>
              ) : (
                <span style={{ display: 'flex', gap: '0.25rem' }}>
                  <select
                    style={input}
                    value={d.minSeverity}
                    aria-label={`rule ${i + 1} min severity`}
                    onChange={(e) => onChange?.(i, { ...d, minSeverity: e.target.value })}
                  >
                    <option value="">min: any</option>
                    {SEVERITIES.map((s) => (
                      <option key={s} value={s}>
                        min: {s}
                      </option>
                    ))}
                  </select>
                  <select
                    style={input}
                    value={d.maxSeverity}
                    aria-label={`rule ${i + 1} max severity`}
                    onChange={(e) => onChange?.(i, { ...d, maxSeverity: e.target.value })}
                  >
                    <option value="">max: any</option>
                    {SEVERITIES.map((s) => (
                      <option key={s} value={s}>
                        max: {s}
                      </option>
                    ))}
                  </select>
                </span>
              )}
            </td>
            <td style={cell}>
              {readOnly ? (
                d.sources || 'any'
              ) : (
                <input
                  style={input}
                  value={d.sources}
                  aria-label={`rule ${i + 1} sources`}
                  placeholder="any"
                  onChange={(e) => onChange?.(i, { ...d, sources: e.target.value })}
                />
              )}
            </td>
            <td style={cell}>
              {readOnly ? (
                d.kinds || 'any'
              ) : (
                <input
                  style={input}
                  value={d.kinds}
                  aria-label={`rule ${i + 1} kinds`}
                  placeholder="any"
                  onChange={(e) => onChange?.(i, { ...d, kinds: e.target.value })}
                />
              )}
            </td>
            <td style={cell}>
              {readOnly ? (
                d.cooldown || <span style={muted}>default</span>
              ) : (
                <input
                  style={input}
                  value={d.cooldown}
                  aria-label={`rule ${i + 1} cooldown`}
                  /*
                    A Go duration string, and an unparseable one is
                    REFUSED by the API rather than ignored: falling back
                    to the notifier-wide cooldown would mean a rule
                    written to suppress nothing suppressing for fifteen
                    minutes.
                  */
                  placeholder="e.g. 5m"
                  onChange={(e) => onChange?.(i, { ...d, cooldown: e.target.value })}
                />
              )}
            </td>
            <td style={cell}>
              {readOnly ? (
                <span style={{ display: 'flex', gap: '0.25rem' }}>
                  <Pill tone={d.enabled ? 'good' : 'neutral'}>{d.enabled ? 'enabled' : 'muted'}</Pill>
                  {d.stop && <Pill tone="warn">stop</Pill>}
                  {labelPill(d)}
                </span>
              ) : (
                <span style={{ display: 'flex', flexDirection: 'column', gap: '0.2rem', fontSize: '0.85em' }}>
                  <label>
                    <input
                      type="checkbox"
                      checked={d.enabled}
                      onChange={(e) => onChange?.(i, { ...d, enabled: e.target.checked })}
                    />{' '}
                    enabled
                  </label>
                  <label title="Stop evaluating after this rule matches.">
                    <input
                      type="checkbox"
                      checked={d.stop}
                      onChange={(e) => onChange?.(i, { ...d, stop: e.target.checked })}
                    />{' '}
                    stop
                  </label>
                  {labelPill(d)}
                </span>
              )}
            </td>
            {!readOnly && (
              <td style={{ ...cell, whiteSpace: 'nowrap' }}>
                <button style={button} onClick={() => onMove?.(i, -1)} disabled={i === 0} aria-label={`move rule ${i + 1} up`}>
                  ↑
                </button>{' '}
                <button
                  style={button}
                  onClick={() => onMove?.(i, 1)}
                  disabled={i === rows.length - 1}
                  aria-label={`move rule ${i + 1} down`}
                >
                  ↓
                </button>{' '}
                <button style={button} onClick={() => onRemove?.(i)} aria-label={`remove rule ${i + 1}`}>
                  ✕
                </button>
              </td>
            )}
          </tr>
        ))}
      </tbody>
    </table>
  )
}

// Preview asks the server where a hypothetical event would go.
//
// Server-side rather than re-implemented here, and that is the whole
// point: a preview computed in TypeScript would answer from a second
// implementation of the gate, and the case where the two disagree is
// exactly the case an operator is using the preview to investigate.
function Preview() {
  const [severity, setSeverity] = useState<Severity>('error')
  const [source, setSource] = useState('')
  const [kind, setKind] = useState('')
  const [subject, setSubject] = useState('')
  const [result, setResult] = useState<RoutingPreview | null>(null)
  const [failure, setFailure] = useState<string | null>(null)

  const run = useMutation({
    mutationFn: () =>
      api.previewRouting({
        severity,
        source: source.trim() || undefined,
        kind: kind.trim() || undefined,
        subject: subject.trim() || undefined,
      }),
    onSuccess: (r) => {
      setResult(r)
      setFailure(null)
    },
    onError: (e) => {
      setResult(null)
      setFailure(describeError(e))
    },
  })

  return (
    <div style={{ ...card, marginTop: '1.5rem' }}>
      <h3 style={{ marginTop: 0, fontSize: '1rem' }}>Where would an event go?</h3>
      <p style={{ ...muted, fontSize: '0.85em', marginTop: 0 }}>
        Evaluated against the <strong>live saved</strong> table, with no side effects: no delivery
        row, no cooldown started, no dedupe record. Unsaved edits above are not included.
      </p>
      <form
        style={{ display: 'flex', flexWrap: 'wrap', gap: '0.5rem', alignItems: 'center' }}
        onSubmit={(e) => {
          e.preventDefault()
          run.mutate()
        }}
      >
        <select
          style={{ ...input, width: 'auto' }}
          value={severity}
          aria-label="preview severity"
          onChange={(e) => setSeverity(e.target.value as Severity)}
        >
          {SEVERITIES.map((s) => (
            <option key={s} value={s}>
              {s}
            </option>
          ))}
        </select>
        <input
          style={{ ...input, width: 'auto' }}
          value={source}
          aria-label="preview source"
          placeholder="source (publishing stack)"
          onChange={(e) => setSource(e.target.value)}
        />
        <input
          style={{ ...input, width: 'auto' }}
          value={kind}
          aria-label="preview kind"
          placeholder="kind (e.g. backup.failed)"
          onChange={(e) => setKind(e.target.value)}
        />
        <input
          style={{ ...input, width: 'auto' }}
          value={subject}
          aria-label="preview subject"
          placeholder="subject"
          onChange={(e) => setSubject(e.target.value)}
        />
        <button type="submit" style={button} disabled={run.isPending}>
          {run.isPending ? 'Evaluating…' : 'Evaluate'}
        </button>
      </form>

      {failure && <Notice tone="error">{failure}</Notice>}

      {result && (
        <div style={{ marginTop: '0.75rem', fontSize: '0.9em' }}>
          {result.targets.length === 0 ? (
            <Notice tone="error">
              Nothing would be delivered. {result.matched ? 'A rule matched, but every channel declined — see below.' : 'No rule matched and no default channel took it.'}
            </Notice>
          ) : (
            <Notice tone="ok">
              {`Delivered to: ${result.targets.map((t) => `${t.channel} (via ${t.rule || 'the default'})`).join(', ')}`}
              {result.usedDefault ? ' — via the default channel, because no rule matched.' : ''}
            </Notice>
          )}
          {result.declined.length > 0 && (
            <table style={table}>
              <thead>
                <tr style={headRow}>
                  <th style={th}>Channel</th>
                  <th style={th}>Rule</th>
                  <th style={th}>Why not</th>
                </tr>
              </thead>
              <tbody>
                {result.declined.map((d, i) => (
                  <tr key={`${d.Channel}-${i}`} style={{ borderBottom: '1px solid #eee' }}>
                    <td style={{ ...td, ...mono }}>{d.Channel}</td>
                    <td style={{ ...td, ...mono, fontSize: '0.85em' }}>{d.rule || '—'}</td>
                    {/* The server's own reason string, verbatim — it is
                        the same one a real ingest would produce, which is
                        what makes the preview worth having. */}
                    <td style={td}>{d.Reason}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      )}
    </div>
  )
}
