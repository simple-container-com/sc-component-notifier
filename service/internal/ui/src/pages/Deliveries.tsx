import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  api,
  describeError,
  type DeliveryStatus,
  type DeliveryView,
} from '../api/client'
import {
  button,
  danger,
  headRow,
  input,
  mono,
  muted,
  Notice,
  Pill,
  shortTime,
  table,
  td,
  th,
} from '../ui'

// Mirrors api.DefaultDeliveryLimit / MaxDeliveryLimit.
//
// The max is duplicated only to label the control and to say "capped"
// honestly; the authority is the server, which clamps and then ECHOES
// the effective limit in the response — so this page reports what came
// back rather than what it asked for.
const DEFAULT_LIMIT = 100
const MAX_LIMIT = 500

const STATUSES: DeliveryStatus[] = ['pending', 'delivered', 'gave-up']

function statusPill(d: DeliveryView) {
  if (d.status === 'delivered') return <Pill tone="good">delivered</Pill>
  if (d.status === 'gave-up')
    return (
      <Pill tone="bad" title={d.permanent ? 'Gave up on a permanent error — retrying unchanged will fail again.' : undefined}>
        gave up{d.permanent ? ' (permanent)' : ''}
      </Pill>
    )
  return <Pill tone="warn">pending</Pill>
}

export function Deliveries() {
  const qc = useQueryClient()

  const [status, setStatus] = useState<DeliveryStatus | ''>('')
  const [channel, setChannel] = useState('')
  const [source, setSource] = useState('')
  const [limit, setLimit] = useState(DEFAULT_LIMIT)
  const [failure, setFailure] = useState<string | null>(null)
  const [note, setNote] = useState<string | null>(null)

  // The filters are part of the query key, so each combination caches on
  // its own and switching back to one does not re-read the bucket.
  // Filtering is server-side because the server applies the filters
  // BEFORE the limit — filtering a fetched page here would mean "the
  // given-up rows among the most recent 100", which on a healthy
  // notifier is usually none of them.
  const q = { status: status || undefined, channel: channel || undefined, source: source || undefined, limit }
  const deliveries = useQuery({
    queryKey: ['deliveries', q],
    queryFn: () => api.deliveries(q),
  })
  const channels = useQuery({ queryKey: ['channels'], queryFn: api.channels })

  const retry = useMutation({
    mutationFn: (id: string) => api.retryDelivery(id),
    onSuccess: (row) => {
      setFailure(null)
      setNote(
        `Re-queued ${row.id}. It is pending again and will go out on the next scheduled drain — not immediately: sending from the button would be a second sender without the tick lease, which is how one alert gets delivered twice.`,
      )
      void qc.invalidateQueries({ queryKey: ['deliveries'] })
    },
    onError: (e) => {
      setNote(null)
      // The server's own wording, verbatim. A 409 here says WHICH state
      // refused the retry ("already delivered" / "still pending"), and
      // that sentence is the whole answer.
      setFailure(describeError(e))
    },
  })

  const rows = deliveries.data?.deliveries ?? []
  const effectiveLimit = deliveries.data?.limit
  const capped = effectiveLimit !== undefined && effectiveLimit < limit
  // count === the effective limit means the page is full, so there may
  // be older matching rows this page does not show. Said plainly: an
  // operator reading a full page as "this is all of it" would conclude a
  // failure stopped happening when it only scrolled off.
  const maybeMore = effectiveLimit !== undefined && rows.length >= effectiveLimit

  return (
    <div>
      <h2>Deliveries</h2>
      <p style={{ ...muted, fontSize: '0.9em' }}>
        One row per (event, channel) pair. <code>pending</code> is waiting for the next drain,{' '}
        <code>gave up</code> has exhausted its attempts, and only a given-up row can be re-queued.
      </p>

      <form
        style={{ display: 'flex', flexWrap: 'wrap', gap: '0.5rem', alignItems: 'flex-end', marginBottom: '1rem' }}
        onSubmit={(e) => e.preventDefault()}
      >
        <label style={{ fontSize: '0.85em' }}>
          <span style={{ display: 'block', ...muted }}>Status</span>
          <select
            style={{ ...input, width: 'auto' }}
            value={status}
            aria-label="status filter"
            onChange={(e) => setStatus(e.target.value as DeliveryStatus | '')}
          >
            <option value="">any</option>
            {STATUSES.map((s) => (
              <option key={s} value={s}>
                {s}
              </option>
            ))}
          </select>
        </label>
        <label style={{ fontSize: '0.85em' }}>
          <span style={{ display: 'block', ...muted }}>Channel</span>
          <select
            style={{ ...input, width: 'auto' }}
            value={channel}
            aria-label="channel filter"
            onChange={(e) => setChannel(e.target.value)}
          >
            <option value="">any</option>
            {/*
              A deleted channel can still own historical rows, so the
              stored value is kept selectable even when it is no longer in
              the channel list — otherwise the filter would reset itself
              and the rows would look like they vanished.
            */}
            {channel !== '' && !(channels.data?.channels ?? []).some((c) => c.name === channel) && (
              <option value={channel}>{channel} (deleted)</option>
            )}
            {(channels.data?.channels ?? []).map((c) => (
              <option key={c.name} value={c.name}>
                {c.name}
              </option>
            ))}
          </select>
        </label>
        <label style={{ fontSize: '0.85em' }}>
          <span style={{ display: 'block', ...muted }}>Source</span>
          <input
            style={{ ...input, width: 'auto' }}
            value={source}
            aria-label="source filter"
            placeholder="publishing stack"
            onChange={(e) => setSource(e.target.value)}
          />
        </label>
        <label style={{ fontSize: '0.85em' }}>
          <span style={{ display: 'block', ...muted }}>Limit</span>
          <input
            style={{ ...input, width: '6rem' }}
            type="number"
            min={1}
            max={MAX_LIMIT}
            value={limit}
            aria-label="limit"
            onChange={(e) => {
              // Clamped locally too, but NOT trusted: the server clamps
              // and echoes, and `capped` below reports from its answer.
              // A 0 or a negative is a 400 by design, so it never leaves.
              const n = Number(e.target.value)
              setLimit(Number.isFinite(n) && n > 0 ? Math.min(n, MAX_LIMIT) : DEFAULT_LIMIT)
            }}
          />
        </label>
        <button
          style={button}
          type="button"
          disabled={deliveries.isFetching}
          onClick={() => void qc.invalidateQueries({ queryKey: ['deliveries'] })}
        >
          {deliveries.isFetching ? 'Refreshing…' : 'Refresh'}
        </button>
      </form>

      {failure && <Notice tone="error">{failure}</Notice>}
      {note && <Notice tone="ok">{note}</Notice>}
      {capped && (
        <Notice tone="info">
          {`Capped at ${effectiveLimit} rows by the server (asked for ${limit}). The store reads every row and sorts in memory, so an unbounded page is a full-bucket scan.`}
        </Notice>
      )}

      {deliveries.isLoading && <p>Loading…</p>}
      {deliveries.error && (
        <p style={danger}>Error fetching deliveries: {describeError(deliveries.error)}</p>
      )}

      {!deliveries.isLoading && !deliveries.error && rows.length === 0 && (
        <p style={muted}>
          No deliveries match. An empty log on a filter of <code>any</code> means nothing has been
          published to this notifier yet — not that delivery is broken.
        </p>
      )}

      {rows.length > 0 && (
        <>
          <table style={table}>
            <thead>
              <tr style={headRow}>
                <th style={th}>When</th>
                <th style={th}>Severity</th>
                <th style={th}>Event</th>
                <th style={th}>Channel</th>
                <th style={th}>State</th>
                <th style={th}>Attempts</th>
                <th style={th}>Last error</th>
                <th style={th} />
              </tr>
            </thead>
            <tbody>
              {rows.map((d) => (
                <tr key={d.id} style={{ borderBottom: '1px solid #eee' }}>
                  <td style={{ ...td, ...mono, fontSize: '0.8em', whiteSpace: 'nowrap' }}>
                    {shortTime(d.createdAt)}
                    {d.requeuedAt && (
                      <div style={{ ...muted, fontSize: '0.9em' }} title="Re-queued by an operator.">
                        requeued {shortTime(d.requeuedAt)}
                      </div>
                    )}
                  </td>
                  <td style={td}>{d.severity}</td>
                  <td style={{ ...td, fontSize: '0.9em' }}>
                    <div>{d.title || d.subject || <span style={muted}>(no title)</span>}</div>
                    <div style={{ ...muted, ...mono, fontSize: '0.8em' }}>
                      {[d.source, d.kind].filter(Boolean).join(' / ') || '—'}
                    </div>
                    {/* The publisher-supplied event id, shown because it
                        is what correlates this row with the publishing
                        stack's own logs. */}
                    <div style={{ ...muted, ...mono, fontSize: '0.75em' }}>{d.eventId}</div>
                  </td>
                  <td style={{ ...td, ...mono }}>{d.channel}</td>
                  <td style={td}>
                    {statusPill(d)}
                    {d.deliveredAt && (
                      <div style={{ ...muted, fontSize: '0.75em', ...mono }}>{shortTime(d.deliveredAt)}</div>
                    )}
                    {d.giveUpAt && (
                      <div style={{ ...muted, fontSize: '0.75em', ...mono }}>{shortTime(d.giveUpAt)}</div>
                    )}
                  </td>
                  <td style={{ ...td, ...mono, whiteSpace: 'nowrap' }}>
                    {d.attempts}/{d.maxAttempts}
                    {d.lastTriedAt && (
                      <div style={{ ...muted, fontSize: '0.75em' }}>last {shortTime(d.lastTriedAt)}</div>
                    )}
                  </td>
                  <td style={{ ...td, fontSize: '0.8em', maxWidth: '20rem', wordBreak: 'break-word' }}>
                    {d.lastError || <span style={muted}>—</span>}
                  </td>
                  <td style={{ ...td, whiteSpace: 'nowrap' }}>
                    {/*
                      Gated on the SERVER's `retryable`, not on a status
                      comparison re-derived here: the predicate lives in
                      Delivery.Requeue, and a second copy in TypeScript
                      would drift into offering a button the API answers
                      with 409.
                    */}
                    {d.retryable && (
                      <button
                        style={button}
                        disabled={retry.isPending}
                        onClick={() => {
                          setFailure(null)
                          setNote(null)
                          retry.mutate(d.id)
                        }}
                        title={
                          d.permanent
                            ? 'This failed permanently (bad config, not a timeout) — a retry without fixing the channel will fail the same way.'
                            : 'Re-queue for the next scheduled drain.'
                        }
                      >
                        Retry
                      </button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
          <p style={{ ...muted, fontSize: '0.85em' }}>
            {rows.length} {rows.length === 1 ? 'row' : 'rows'}
            {maybeMore && (
              <>
                {' '}
                — the page is full at the limit of {effectiveLimit}, so there may be older matching
                rows. Raise the limit{limit < MAX_LIMIT ? ` (up to ${MAX_LIMIT})` : ''} or narrow the
                filters.
              </>
            )}
          </p>
        </>
      )}
    </div>
  )
}
