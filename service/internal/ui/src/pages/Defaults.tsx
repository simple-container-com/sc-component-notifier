import { useEffect, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api, describeError, SEVERITIES } from '../api/client'
import { button, card, input, ManagedPill, mono, muted, Notice, Pill } from '../ui'

// DEFAULT_FALLBACK_MIN_SEVERITY mirrors events.DefaultFallbackMinSeverity.
//
// `error`, not the `warning` a channel gets: the catch-all is the
// storm-prone destination, so an unrouted warning is dropped — visibly,
// in the delivery log — rather than paged. Duplicated here only to
// label the control; the read path always carries the resolved value.
const DEFAULT_FALLBACK_MIN_SEVERITY = 'error'

export function Defaults() {
  const qc = useQueryClient()
  const defaults = useQuery({ queryKey: ['defaults'], queryFn: api.defaults })
  const channels = useQuery({ queryKey: ['channels'], queryFn: api.channels })

  const [channelName, setChannelName] = useState('')
  const [minSeverity, setMinSeverity] = useState('')
  const [failure, setFailure] = useState<string | null>(null)
  const [saved, setSaved] = useState<string | null>(null)

  // Same seeding rule as the routing table, for the same reason: re-seed
  // when the version moves, not on every refetch, or a poll overwrites a
  // half-typed channel name.
  const version = defaults.data?.version
  const seeded = useRef<number | null>(null)
  useEffect(() => {
    if (version === undefined || seeded.current === version) return
    seeded.current = version
    setChannelName(defaults.data?.channel ?? '')
    // Prefilled from the RESOLVED value, which is never the empty
    // literal — so a save of an unrelated field cannot silently widen
    // the catch-all from `error` down to… `error`. It is written
    // explicitly from here on, which is the honest record of what is in
    // force.
    setMinSeverity(defaults.data?.minSeverity ?? '')
  }, [version, defaults.data])

  const save = useMutation({
    mutationFn: async () => {
      if (version === undefined) throw new Error('the defaults have not loaded yet')
      const channel = channelName.trim()
      return api.putDefaults(
        {
          channel,
          // Cleared together with the channel. ValidateDefaults refuses
          // a floor with no channel — "minSeverity is set but channel is
          // empty, so no fallback channel exists" — because that is what
          // an operator writes when they believe they configured a
          // fallback and did not.
          minSeverity: channel === '' ? undefined : minSeverity || undefined,
        },
        version,
      )
    },
    onSuccess: (resp) => {
      setFailure(null)
      setSaved(
        resp.channel === ''
          ? 'Saved. There is now no fallback channel: an event no rule matches is dropped.'
          : `Saved. Unrouted events at ${resp.minSeverity} and above go to ${resp.channel}. Version ${resp.version}.`,
      )
      void qc.invalidateQueries({ queryKey: ['defaults'] })
      // The routing table's dangling-channel validation and its own
      // display of the fallback both read this, so it is refetched too.
      void qc.invalidateQueries({ queryKey: ['routes'] })
    },
    onError: (e) => {
      setSaved(null)
      setFailure(describeError(e))
    },
  })

  if (defaults.isLoading) return <p>Loading…</p>
  if (defaults.error)
    return <p style={{ color: '#c00' }}>Error fetching the defaults: {describeError(defaults.error)}</p>

  const managed = defaults.data?.managed ?? false
  const available = channels.data?.channels ?? []
  const current = defaults.data

  // A channel named here that does not exist is refused on save. It can
  // still be the STORED state: a channel deleted after the defaults
  // named it would leave exactly this, which is why delete refuses while
  // the defaults name a channel — but a replica seeded from an older
  // document can show it, so it is reported rather than assumed away.
  const dangling =
    channels.data && current?.channel ? !available.some((c) => c.name === current.channel) : false

  return (
    <div>
      <h2>Fallback channel</h2>
      <p style={{ ...muted, fontSize: '0.9em' }}>
        Where an event goes when <strong>no routing rule matched it</strong>. It is the catch-all,
        so its floor is <code>{DEFAULT_FALLBACK_MIN_SEVERITY}</code> rather than a channel's{' '}
        <code>warning</code> — an unrouted warning is dropped, visibly, in the delivery log, instead
        of paging someone.
      </p>

      <div style={card}>
        <h3 style={{ marginTop: 0, fontSize: '1rem' }}>In force now</h3>
        {current?.channel ? (
          <p style={{ margin: 0 }}>
            Unrouted events at <Pill tone="warn">{current.minSeverity}</Pill> and above go to{' '}
            <span style={mono}>{current.channel}</span> {managed && <ManagedPill what="default" />}
          </p>
        ) : (
          <p style={{ margin: 0 }}>
            <Pill tone="neutral">none</Pill> No fallback channel is configured, so an event that no
            rule matched is <strong>dropped</strong>. It is still recorded as a routing decision,
            but nothing is delivered.
          </p>
        )}
        <p style={{ ...muted, fontSize: '0.85em', marginBottom: 0 }}>version {current?.version ?? '—'}</p>
      </div>

      {dangling && (
        <Notice tone="error">
          {`The fallback names channel "${current?.channel}", which does not exist. Every unrouted event fails permanently. Point it at an existing channel, or clear it so the drop is deliberate.`}
        </Notice>
      )}

      {managed ? (
        <Notice tone="info">
          The fallback is declared in server.yaml and is read-only here — the API answers 409 on a
          write. Change it there and redeploy.
        </Notice>
      ) : (
        <form
          style={card}
          onSubmit={(e) => {
            e.preventDefault()
            save.mutate()
          }}
        >
          <h3 style={{ marginTop: 0, fontSize: '1rem' }}>Change it</h3>
          {failure && <Notice tone="error">{failure}</Notice>}
          {saved && <Notice tone="ok">{saved}</Notice>}

          <label style={{ display: 'block', marginBottom: '0.75rem' }}>
            <span style={{ display: 'block', fontSize: '0.85em', ...muted }}>Channel</span>
            {/*
              A select over the existing channels rather than a free-text
              field: the only valid values are channel names, the API
              refuses anything else, and a typo in a text box produces a
              400 at save time for something the SPA already knew.
            */}
            <select
              style={input}
              value={channelName}
              aria-label="fallback channel"
              onChange={(e) => setChannelName(e.target.value)}
            >
              <option value="">— none: drop unrouted events —</option>
              {/*
                The stored value is offered even when it is not in the
                list, so a dangling fallback renders as itself instead of
                silently reading as "none" — which would turn a reported
                misconfiguration into an accidental clear on the next save.
              */}
              {dangling && current?.channel && (
                <option value={current.channel}>{current.channel} (does not exist)</option>
              )}
              {available.map((c) => (
                <option key={c.name} value={c.name}>
                  {c.name}
                  {c.enabled ? '' : ' (muted)'}
                  {c.usable ? '' : ' (unusable)'}
                </option>
              ))}
            </select>
          </label>

          <label style={{ display: 'block', marginBottom: '0.75rem' }}>
            <span style={{ display: 'block', fontSize: '0.85em', ...muted }}>Minimum severity</span>
            <select
              style={input}
              value={minSeverity}
              aria-label="fallback min severity"
              disabled={channelName.trim() === ''}
              onChange={(e) => setMinSeverity(e.target.value)}
            >
              <option value="">default ({DEFAULT_FALLBACK_MIN_SEVERITY})</option>
              {SEVERITIES.map((s) => (
                <option key={s} value={s}>
                  {s}
                </option>
              ))}
            </select>
            {channelName.trim() === '' && (
              <span style={{ ...muted, fontSize: '0.8em' }}>
                Not applicable with no channel — a floor with nowhere to send is refused.
              </span>
            )}
          </label>

          <button type="submit" style={button} disabled={save.isPending || version === undefined}>
            {save.isPending ? 'Saving…' : 'Save'}
          </button>
          {channelName.trim() === '' && current?.channel && (
            <span style={{ ...muted, fontSize: '0.85em', marginLeft: '0.5rem' }}>
              This will remove the fallback: unrouted events will be dropped.
            </span>
          )}
        </form>
      )}
    </div>
  )
}
