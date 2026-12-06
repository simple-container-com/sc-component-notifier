import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  api,
  CHANNEL_TYPES,
  DEFAULT_CHANNEL_MIN_SEVERITY,
  describeError,
  SEVERITIES,
  type ChannelStatus,
  type ChannelType,
  type ChannelWrite,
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

// How the credential field behaves on an edit, as three explicit
// choices rather than an inferred one.
//
// This is the UI half of the Go side's three-state pointer, and the
// reason it is a visible control instead of "we send it if it changed":
// an edit form cannot display the stored secret, so "the box is empty"
// is ambiguous between "leave it" and "clear it". Inferring from
// emptiness picks one, and whichever it picks is wrong half the time —
// picking "clear" wipes the token on every unrelated save, picking
// "keep" makes revoking a token impossible from the UI.
type CredentialMode = 'keep' | 'clear' | 'replace'

interface FormState {
  name: string
  type: ChannelType
  minSeverity: string
  sources: string
  kinds: string
  chatId: string
  url: string
  enabled: boolean
  credentialMode: CredentialMode
  credential: string
}

function emptyForm(): FormState {
  return {
    name: '',
    type: 'telegram',
    minSeverity: '',
    sources: '',
    kinds: '',
    chatId: '',
    url: '',
    enabled: true,
    // A create has nothing stored to keep, so "replace" (i.e. "set") is
    // the only honest starting mode.
    credentialMode: 'replace',
    credential: '',
  }
}

function formFor(c: ChannelStatus): FormState {
  const type: ChannelType = (CHANNEL_TYPES as readonly string[]).includes(c.type)
    ? (c.type as ChannelType)
    : 'telegram'
  // `destination` is the literal value — "chat <id>" for telegram, the
  // URL for a webhook — so it round-trips. It MUST: an update replaces
  // the record wholesale, so an omitted chatId/url is not "keep the
  // stored one", it is empty, and ValidateChannelRecord then refuses the
  // save with "needs a chatId".
  const destination = c.destination ?? ''
  return {
    name: c.name,
    type,
    // Prefilled from the EFFECTIVE floor, not left blank.
    //
    // The wire value is lossy — a channel storing `critical` and one
    // storing nothing both arrive as a concrete severity — so blank
    // would mean "unset", and saving an unrelated filter change would
    // silently widen a critical-only channel to the default. Prefilling
    // writes the shown value back, which is what the operator is
    // looking at. The cost is that a never-set channel becomes
    // explicitly `warning` on its first edit; that is the same
    // behaviour it already had, now stated in the record.
    minSeverity: c.minSeverity,
    sources: listToCsv(c.sources),
    kinds: listToCsv(c.kinds),
    chatId: type === 'telegram' ? destination.replace(/^chat /, '') : '',
    url: type === 'webhook' ? destination : '',
    enabled: c.enabled,
    credentialMode: 'keep',
    credential: '',
  }
}

// toWrite builds the request body.
//
// The destination is sent ALWAYS (not "only when non-empty"), because an
// update replaces the stored record rather than patching it: omitting a
// blank chatId would not preserve the stored one, it would store an
// empty one, and the handler's validator refuses that — so the operator
// would see "needs a chatId" on a save they made to change a filter.
// Sending it blank gets the same 400 but from the field they can see.
//
// The credential key is the one thing OMITTED in 'keep' mode — not sent
// as '' — which is the difference between leaving the token alone and
// deleting it.
function toWrite(f: FormState): ChannelWrite {
  const body: ChannelWrite = {
    name: f.name.trim(),
    type: f.type,
    enabled: f.enabled,
    sources: csvToList(f.sources),
    kinds: csvToList(f.kinds),
  }
  if (f.minSeverity) body.minSeverity = f.minSeverity
  // Only the field its type uses: the validator refuses a telegram
  // channel that sets `url` and a webhook that sets `chatId`, rather
  // than ignoring the extra one.
  if (f.type === 'telegram') body.chatId = f.chatId.trim()
  if (f.type === 'webhook') body.url = f.url.trim()
  if (f.credentialMode === 'replace') body.credential = f.credential
  if (f.credentialMode === 'clear') body.credential = ''
  return body
}

export function Channels() {
  const qc = useQueryClient()
  const { data, isLoading, error } = useQuery({ queryKey: ['channels'], queryFn: api.channels })

  // `null` = closed, '' = creating, otherwise the name being edited.
  const [editing, setEditing] = useState<string | null>(null)
  const [form, setForm] = useState<FormState>(emptyForm)
  const [failure, setFailure] = useState<string | null>(null)
  const [result, setResult] = useState<string | null>(null)

  const invalidate = () => {
    // Channels AND routes: the routing page renders a legacy rule per
    // channel and the dangling-channel check is evaluated against this
    // list, so a channel write changes what /api/v1/routes answers.
    void qc.invalidateQueries({ queryKey: ['channels'] })
    void qc.invalidateQueries({ queryKey: ['routes'] })
    void qc.invalidateQueries({ queryKey: ['defaults'] })
  }

  const save = useMutation({
    mutationFn: async (f: FormState) =>
      editing ? api.updateChannel(editing, toWrite(f)) : api.createChannel(toWrite(f)),
    onSuccess: (st) => {
      invalidate()
      setEditing(null)
      setResult(`Saved ${st.name}.${st.usable ? '' : ` It is not usable yet: ${st.reason ?? 'no reason given'}`}`)
      setFailure(null)
    },
    onError: (e) => setFailure(describeError(e)),
  })

  const remove = useMutation({
    mutationFn: api.deleteChannel,
    onSuccess: (_void, name) => {
      invalidate()
      setResult(`Deleted ${name}.`)
      setFailure(null)
    },
    // The 409 body names the routes that still reference the channel, so
    // it is shown verbatim — a re-phrased "cannot delete" would drop the
    // one piece of information the operator needs.
    onError: (e) => setFailure(describeError(e)),
  })

  const probe = useMutation({
    mutationFn: api.probeChannel,
    onSuccess: (r) => {
      setFailure(null)
      setResult(
        r.healthy
          ? `${r.name}: healthy.${r.enabled ? '' : ' It is DISABLED, so it will not deliver.'}`
          : `${r.name}: not healthy — ${r.reason ?? 'no reason given'}`,
      )
    },
    onError: (e) => setFailure(describeError(e)),
  })

  const test = useMutation({
    // Wrapped rather than passed by reference: react-query v5 calls
    // mutationFn(variables, context), and testChannel's second
    // parameter is the optional message override — so passing it
    // directly would hand the library's context object to the API as a
    // title/body. The compiler refuses it, which is the right place to
    // find out.
    mutationFn: (name: string) => api.testChannel(name),
    onSuccess: (r) => {
      setFailure(null)
      setResult(
        r.sent
          ? `${r.name}: test message sent. It bypassed the routing table and the severity gate, and no delivery row was recorded.`
          : `${r.name}: send failed (${r.permanent ? 'permanent — fix the configuration' : 'transient — worth retrying'}) — ${r.error ?? 'no error given'}`,
      )
    },
    onError: (e) => setFailure(describeError(e)),
  })

  if (isLoading) return <p>Loading…</p>
  if (error) return <p style={{ color: '#c00' }}>Error fetching channels: {describeError(error)}</p>

  const channels = data?.channels ?? []

  return (
    <div>
      <h2>Channels ({data?.count ?? 0})</h2>
      <p style={{ ...muted, fontSize: '0.9em' }}>
        Every destination this notifier can reach. A channel declared in <code>server.yaml</code> is
        read-only here. Credentials are write-only: no read path returns one, so an edit leaves the
        stored value alone unless you say otherwise.
      </p>

      {failure && <Notice tone="error">{failure}</Notice>}
      {result && <Notice tone="ok">{result}</Notice>}

      {editing === null && (
        <button
          style={{ ...button, marginBottom: '1rem' }}
          onClick={() => {
            setForm(emptyForm())
            setEditing('')
            setResult(null)
            setFailure(null)
          }}
        >
          Add a channel
        </button>
      )}

      {editing !== null && (
        <ChannelForm
          form={form}
          setForm={setForm}
          isEdit={editing !== ''}
          pending={save.isPending}
          onCancel={() => {
            setEditing(null)
            setFailure(null)
          }}
          onSubmit={() => {
            setFailure(null)
            save.mutate(form)
          }}
        />
      )}

      {channels.length === 0 ? (
        <p style={muted}>
          No channels yet. Add one here, or declare it under <code>channels:</code> on the{' '}
          <code>sc-notifier</code> resource in <code>server.yaml</code>.
        </p>
      ) : (
        <table style={table}>
          <thead>
            <tr style={headRow}>
              <th style={th}>Name</th>
              <th style={th}>Type</th>
              <th style={th}>Destination</th>
              <th style={th}>Min severity</th>
              <th style={th}>Filters</th>
              <th style={th}>State</th>
              <th style={th} />
            </tr>
          </thead>
          <tbody>
            {channels.map((c) => (
              <tr key={c.name} style={{ borderBottom: '1px solid #eee' }}>
                <td style={{ ...td, ...mono }}>{c.name}</td>
                <td style={td}>{c.type}</td>
                <td style={{ ...td, ...mono, fontSize: '0.85em' }}>{c.destination || '—'}</td>
                <td style={td}>{c.minSeverity}</td>
                <td style={{ ...td, fontSize: '0.85em' }}>
                  {c.sources?.length ? (
                    <div>
                      sources: <code>{c.sources.join(', ')}</code>
                    </div>
                  ) : null}
                  {c.kinds?.length ? (
                    <div>
                      kinds: <code>{c.kinds.join(', ')}</code>
                    </div>
                  ) : null}
                  {!c.sources?.length && !c.kinds?.length ? <span style={muted}>any</span> : null}
                </td>
                <td style={{ ...td, display: 'flex', flexWrap: 'wrap', gap: '0.25rem' }}>
                  {c.managed && <ManagedPill what="channel" />}
                  <Pill tone={c.enabled ? 'good' : 'neutral'}>{c.enabled ? 'enabled' : 'muted'}</Pill>
                  {/*
                    usable=false is a BUILD failure (no credential, bad
                    config) and is shown with its reason. It is not the
                    result of a health check — nothing here makes a
                    network call on page load.
                  */}
                  {!c.usable && (
                    <Pill tone="bad" title={c.reason}>
                      unusable
                    </Pill>
                  )}
                  {!c.hasCredential && <Pill tone="neutral">no credential</Pill>}
                </td>
                <td style={{ ...td, whiteSpace: 'nowrap' }}>
                  <button
                    style={button}
                    disabled={probe.isPending}
                    onClick={() => probe.mutate(c.name)}
                    title="One outbound health check. Makes a network call."
                  >
                    Probe
                  </button>{' '}
                  <button
                    style={button}
                    disabled={test.isPending}
                    onClick={() => test.mutate(c.name)}
                    title="Sends one real message now, bypassing the routing table and the severity gate. No delivery row is recorded."
                  >
                    Test
                  </button>{' '}
                  <button
                    style={button}
                    disabled={c.managed}
                    title={c.managed ? 'Declared in server.yaml — edit it there and redeploy.' : undefined}
                    onClick={() => {
                      setForm(formFor(c))
                      setEditing(c.name)
                      setResult(null)
                      setFailure(null)
                    }}
                  >
                    Edit
                  </button>{' '}
                  <button
                    style={button}
                    disabled={c.managed || remove.isPending}
                    title={c.managed ? 'Declared in server.yaml — remove it there and redeploy.' : undefined}
                    onClick={() => {
                      // The API refuses a delete while a route or the
                      // defaults block names the channel, and says which
                      // — so there is no client-side guess here, just a
                      // confirmation that the action is destructive.
                      if (!window.confirm(`Delete channel ${c.name}? Its delivery history is kept.`)) return
                      setResult(null)
                      setFailure(null)
                      remove.mutate(c.name)
                    }}
                  >
                    Delete
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  )
}

function ChannelForm({
  form,
  setForm,
  isEdit,
  pending,
  onSubmit,
  onCancel,
}: {
  form: FormState
  setForm: (f: FormState) => void
  isEdit: boolean
  pending: boolean
  onSubmit: () => void
  onCancel: () => void
}) {
  const set = <K extends keyof FormState>(k: K, v: FormState[K]) => setForm({ ...form, [k]: v })
  const row: React.CSSProperties = { display: 'grid', gridTemplateColumns: '10rem 1fr', gap: '0.5rem', marginBottom: '0.5rem', alignItems: 'center' }

  return (
    <form
      style={card}
      onSubmit={(e) => {
        e.preventDefault()
        onSubmit()
      }}
    >
      <h3 style={{ marginTop: 0 }}>{isEdit ? `Edit ${form.name}` : 'Add a channel'}</h3>

      <div style={row}>
        <label htmlFor="ch-name">Name</label>
        <input
          id="ch-name"
          style={input}
          value={form.name}
          /*
            Immutable on edit: the API refuses a body name that differs
            from the path, because a rename would orphan every route that
            references the old one. Renaming means add + repoint + delete.
          */
          disabled={isEdit}
          onChange={(e) => set('name', e.target.value)}
          placeholder="ops-telegram"
        />
      </div>

      <div style={row}>
        <label htmlFor="ch-type">Type</label>
        <select id="ch-type" style={input} value={form.type} disabled={isEdit} onChange={(e) => set('type', e.target.value as ChannelType)}>
          {CHANNEL_TYPES.map((t) => (
            <option key={t} value={t}>
              {t}
            </option>
          ))}
        </select>
      </div>

      {form.type === 'telegram' ? (
        <div style={row}>
          <label htmlFor="ch-chat">Chat id</label>
          <input
            id="ch-chat"
            style={input}
            value={form.chatId}
            onChange={(e) => set('chatId', e.target.value)}
            placeholder="-1001234567890"
          />
        </div>
      ) : (
        <div style={row}>
          <label htmlFor="ch-url">URL</label>
          <input
            id="ch-url"
            style={input}
            value={form.url}
            onChange={(e) => set('url', e.target.value)}
            placeholder="https://receiver.example.com/hook"
          />
        </div>
      )}

      <div style={row}>
        <label htmlFor="ch-sev">Min severity</label>
        <select id="ch-sev" style={input} value={form.minSeverity} onChange={(e) => set('minSeverity', e.target.value)}>
          <option value="">default ({DEFAULT_CHANNEL_MIN_SEVERITY})</option>
          {SEVERITIES.map((s) => (
            <option key={s} value={s}>
              {s}
            </option>
          ))}
        </select>
      </div>

      <div style={row}>
        <label htmlFor="ch-sources">Sources</label>
        <input
          id="ch-sources"
          style={input}
          value={form.sources}
          onChange={(e) => set('sources', e.target.value)}
          placeholder="comma-separated; blank means any"
        />
      </div>

      <div style={row}>
        <label htmlFor="ch-kinds">Kinds</label>
        <input
          id="ch-kinds"
          style={input}
          value={form.kinds}
          onChange={(e) => set('kinds', e.target.value)}
          placeholder="comma-separated; blank means any"
        />
      </div>

      <div style={row}>
        <label htmlFor="ch-cred-mode">Credential</label>
        <div>
          <select
            id="ch-cred-mode"
            style={{ ...input, width: 'auto' }}
            value={form.credentialMode}
            onChange={(e) => set('credentialMode', e.target.value as CredentialMode)}
          >
            {/*
              'keep' is offered only on an edit — a create has nothing
              stored to keep, and offering it would produce a channel
              with no credential while reading as "unchanged".
            */}
            {isEdit && <option value="keep">leave the stored credential unchanged</option>}
            <option value="replace">{isEdit ? 'replace it' : 'set it'}</option>
            <option value="clear">clear it (no credential)</option>
          </select>
          {form.credentialMode === 'replace' && (
            <input
              type="password"
              autoComplete="new-password"
              style={{ ...input, marginTop: '0.4rem' }}
              value={form.credential}
              onChange={(e) => set('credential', e.target.value)}
              placeholder={form.type === 'telegram' ? 'bot token' : 'HMAC secret'}
            />
          )}
          {form.credentialMode === 'clear' && (
            <p style={{ ...muted, fontSize: '0.85em', margin: '0.25rem 0 0' }}>
              The stored credential will be deleted. A telegram channel cannot deliver without one;
              a webhook can, if its receiver is unauthenticated.
            </p>
          )}
        </div>
      </div>

      <div style={row}>
        <label htmlFor="ch-enabled">Enabled</label>
        <span>
          <input
            id="ch-enabled"
            type="checkbox"
            checked={form.enabled}
            onChange={(e) => set('enabled', e.target.checked)}
          />{' '}
          <span style={{ ...muted, fontSize: '0.85em' }}>
            A muted channel keeps its routes and its history and delivers nothing.
          </span>
        </span>
      </div>

      <div style={{ marginTop: '0.75rem' }}>
        <button type="submit" style={button} disabled={pending || !form.name.trim()}>
          {pending ? 'Saving…' : 'Save'}
        </button>{' '}
        <button type="button" style={button} onClick={onCancel} disabled={pending}>
          Cancel
        </button>
      </div>
    </form>
  )
}
