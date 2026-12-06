import axios from 'axios'

// One axios instance for the whole SPA, so the credential policy is
// stated once.
//
// `withCredentials` is strictly speaking redundant: the SPA is served by
// the same Lambda that serves /api, and a browser sends same-origin
// cookies regardless. It is set anyway because the day someone runs the
// dev server against a deployed backend, the omission presents as a flat
// 401 with nothing pointing at the cause.
export const http = axios.create({ withCredentials: true })

export interface SessionInfo {
  authenticated: boolean
  // password_set false means this deployment has NO operator password
  // configured, which is a different problem from a wrong one — see the
  // Go side's SessionConfig.Session.
  password_set: boolean
  // The build serving this page, CalVer `vYYYY.MM.DD-<short-sha>`.
  // Optional because an older deployed build does not send it — not
  // because it is conditional on auth.
  version?: string
}

export interface TenantRecord {
  stackName: string
  version: string
  resources?: Array<{ type: string; name: string }>
  createdAt: string
  lastSeenAt: string
  softDeleted?: boolean
  deregisteredAt?: string
}

export interface TenantsResponse {
  tenants: TenantRecord[]
  count: number
}

// The four severities, in ascending order. Ordered rather than a bare
// union because every severity control in the SPA renders them as a
// choice and the order is the comparison the gate applies — an
// alphabetical list would put `critical` first and read as the lowest.
export const SEVERITIES = ['info', 'warning', 'error', 'critical'] as const
export type Severity = (typeof SEVERITIES)[number]

// The effective floor the Go side applies to a channel that declares
// none (events.DefaultChannelMinSeverity). Duplicated here ONLY to
// label a form control; no read path infers it, because every response
// that carries a minSeverity already carries the resolved value.
export const DEFAULT_CHANNEL_MIN_SEVERITY: Severity = 'warning'

export const CHANNEL_TYPES = ['telegram', 'webhook'] as const
export type ChannelType = (typeof CHANNEL_TYPES)[number]

// ChannelStatus mirrors registry.Status — the ONE projection both the
// list and every write response go through on the Go side, so a saved
// channel and a reloaded page cannot disagree about its effective
// values.
//
// There is no `credential` field and there never will be: the secret is
// write-only, and `hasCredential` is what replaces it.
export interface ChannelStatus {
  name: string
  type: string
  managed: boolean
  enabled: boolean
  // The EFFECTIVE floor: the Go side substitutes the default for a
  // channel that declares none, so this is never the empty literal.
  //
  // It is therefore LOSSY — a channel storing `warning` and one storing
  // nothing both render as `warning`, and nothing on the wire tells them
  // apart. An edit form must prefill from this value rather than leave
  // the control blank; see Channels.tsx's formFor.
  minSeverity: string
  sources?: string[]
  kinds?: string[]
  // The literal destination: `chat <id>` for telegram, the URL for a
  // webhook. NOT redacted — it carries no secret (the bot token and the
  // HMAC secret are the credential, and those never appear on a read
  // path), and an edit form needs it to round-trip.
  destination?: string
  hasCredential: boolean
  // Whether the registry could BUILD this channel — not whether a send
  // would succeed. `reason` says why not.
  usable: boolean
  reason?: string
  capabilities: { Markdown: boolean; MaxBodyBytes: number; InboundAck: boolean }
}

export interface ChannelsResponse {
  channels: ChannelStatus[]
  count: number
}

// ChannelWrite is the create/update body.
//
// `credential` is deliberately `string | null | undefined` and the three
// states are NOT interchangeable — this is the shape the Go side's
// three-state pointer exists for:
//
//   undefined (key absent) — leave the stored credential alone.
//   ''                     — CLEAR it.
//   'value'                — replace it.
//
// A form that sent '' for "unchanged" would wipe the token on every
// save of an unrelated field, and the channel would keep listing fine
// while delivering nothing. `null` is not a state the API accepts; it
// is excluded from the type so a nullable form field cannot reach the
// wire by accident.
export interface ChannelWrite {
  name: string
  type: ChannelType
  minSeverity?: string
  sources?: string[]
  kinds?: string[]
  chatId?: string
  url?: string
  // Omitted means "default to enabled" on create, and "leave as stored"
  // on update. Sent explicitly by the form, which always knows.
  enabled?: boolean
  credential?: string
}

export interface ChannelProbeResult {
  name: string
  healthy: boolean
  reason?: string
  // Reported alongside, because a channel can be healthy and muted —
  // "I probed it and it works" must not read as "it will deliver".
  enabled: boolean
}

export interface ChannelTestResult {
  name: string
  sent: boolean
  error?: string
  // "fix your config" (bad chat id, revoked token) rather than "try
  // again" (a timeout) — the same classification the delivery queue
  // uses to decide whether to retry.
  permanent?: boolean
}

export interface RouteRecord {
  name: string
  enabled: boolean
  minSeverity?: string
  maxSeverity?: string
  sources?: string[]
  kinds?: string[]
  labels?: Record<string, string>
  channels: string[]
  stop?: boolean
  cooldown?: string
  // Declared in server.yaml: read-only here, and the API answers 409 on
  // any attempt to write one.
  managed: boolean
  createdAt?: string
  updatedAt?: string
}

// LegacyRoute is a rule synthesised from a channel's own filters —
// read-only, and shown so a notifier that is in fact routing fine does
// not render an empty table.
export interface LegacyRoute {
  name: string
  channel: string
  enabled: boolean
  minSeverity: string
  sources?: string[]
  kinds?: string[]
}

export interface RoutesResponse {
  routes: RouteRecord[]
  version: number
  legacy: LegacyRoute[]
}

export interface DefaultsResponse {
  channel: string
  // The EFFECTIVE floor, never the empty literal.
  minSeverity: string
  managed: boolean
  version: number
}

export interface RouteTarget {
  channel: string
  rule: string
}

// RouteDecision is why a channel did NOT get the event.
//
// The capitalised keys are not a typo: events.RouteDecision carries a
// json tag on `rule` only, so Go's encoder falls back to the Go field
// names for the other three. Mirrored verbatim rather than "fixed"
// here, because the same struct is already on the publisher-facing
// ingest response — renaming it would be a wire break for every
// deployed publisher, which is a backend decision and not this slice's.
export interface RouteDecision {
  Channel: string
  Delivered: boolean
  Reason: string
  rule?: string
}

export interface RoutingPreview {
  targets: RouteTarget[]
  declined: RouteDecision[]
  matched: boolean
  usedDefault: boolean
}

export type DeliveryStatus = 'delivered' | 'gave-up' | 'pending'

export interface DeliveryView {
  id: string
  eventId: string
  channel: string
  // Computed server-side. Deriving it in TypeScript from three nullable
  // timestamps is how the two ends come to disagree about whether an
  // alert got out.
  status: DeliveryStatus
  severity: string
  source?: string
  kind?: string
  subject?: string
  title?: string
  attempts: number
  maxAttempts: number
  lastError?: string
  lastTriedAt?: string
  deliveredAt?: string
  giveUpAt?: string
  requeuedAt?: string
  permanent?: boolean
  createdAt: string
  // The server's verdict on whether retry applies — so the SPA does not
  // re-implement the rule and offer a button the API refuses with 409.
  retryable: boolean
}

export interface DeliveriesResponse {
  deliveries: DeliveryView[]
  count: number
  // The EFFECTIVE limit. A SPA that asked for 10000 can tell it was
  // capped rather than concluding history is only this long.
  limit: number
}

export interface DeliveriesQuery {
  status?: DeliveryStatus
  channel?: string
  source?: string
  limit?: number
}

export const api = {
  session: async (): Promise<SessionInfo> => (await http.get<SessionInfo>('/api/v1/session')).data,

  // 204 on success; the session cookie rides back in Set-Cookie and the
  // page never sees the token. That is the point: it is signed with the
  // same key that seals every tenant's channel credentials, so it must
  // not be reachable from JavaScript.
  login: async (password: string): Promise<void> => {
    await http.post('/api/v1/login', { password })
  },

  logout: async (): Promise<void> => {
    await http.post('/api/v1/logout')
  },

  tenants: async (): Promise<TenantsResponse> =>
    (await http.get<TenantsResponse>('/api/v1/tenants')).data,

  channels: async (): Promise<ChannelsResponse> =>
    (await http.get<ChannelsResponse>('/api/v1/channels')).data,

  createChannel: async (body: ChannelWrite): Promise<ChannelStatus> =>
    (await http.post<ChannelStatus>('/api/v1/channels', body)).data,

  // The name is in the path AND the body on the Go side, which refuses a
  // mismatch rather than picking one — so it is sent from one variable
  // here. `name` in `body` is the same string by construction.
  updateChannel: async (name: string, body: ChannelWrite): Promise<ChannelStatus> =>
    (await http.put<ChannelStatus>(`/api/v1/channels/${encodeURIComponent(name)}`, body)).data,

  deleteChannel: async (name: string): Promise<void> => {
    await http.delete(`/api/v1/channels/${encodeURIComponent(name)}`)
  },

  // POST, not GET: each call makes an outbound request, so it must not
  // be something a browser prefetch or a retry-on-refresh can trigger.
  probeChannel: async (name: string): Promise<ChannelProbeResult> =>
    (await http.post<ChannelProbeResult>(`/api/v1/channels/${encodeURIComponent(name)}/probe`)).data,

  testChannel: async (name: string, body?: { title?: string; body?: string }): Promise<ChannelTestResult> =>
    (await http.post<ChannelTestResult>(`/api/v1/channels/${encodeURIComponent(name)}/test`, body ?? {}))
      .data,

  routes: async (): Promise<RoutesResponse> => (await http.get<RoutesResponse>('/api/v1/routes')).data,

  // `version` is the version that was READ, and it is required: the API
  // refuses a stale write with 409 rather than silently overwriting a
  // concurrent edit. The whole table goes in one write because order is
  // precedence.
  putRoutes: async (routes: RouteRecord[], version: number): Promise<RoutesResponse> =>
    (await http.put<RoutesResponse>('/api/v1/routes', { routes, version })).data,

  previewRouting: async (body: {
    severity: Severity
    source?: string
    kind?: string
    subject?: string
    labels?: Record<string, string>
  }): Promise<RoutingPreview> =>
    (await http.post<RoutingPreview>('/api/v1/routes/preview', body)).data,

  defaults: async (): Promise<DefaultsResponse> =>
    (await http.get<DefaultsResponse>('/api/v1/defaults')).data,

  putDefaults: async (
    body: { channel: string; minSeverity?: string },
    version: number,
  ): Promise<DefaultsResponse> =>
    (await http.put<DefaultsResponse>('/api/v1/defaults', { ...body, version })).data,

  deliveries: async (q: DeliveriesQuery = {}): Promise<DeliveriesResponse> => {
    // Empty values are omitted rather than sent as `status=`: the API
    // rejects an unknown status, and an empty one is "no filter" — but
    // only because it is absent, not because the server trims it.
    const params: Record<string, string> = {}
    if (q.status) params.status = q.status
    if (q.channel) params.channel = q.channel
    if (q.source) params.source = q.source
    if (q.limit) params.limit = String(q.limit)
    return (await http.get<DeliveriesResponse>('/api/v1/deliveries', { params })).data
  },

  // The id goes in the BODY, not the path. A delivery id is
  // "<eventID>|<channelName>" and the event id is publisher-supplied and
  // free-form, so one containing a slash would make a path-parameter
  // route 404 — in production only, where the ids come from other
  // components.
  retryDelivery: async (id: string): Promise<DeliveryView> =>
    (await http.post<DeliveryView>('/api/v1/deliveries/retry', { id })).data,
}

// describeError turns an axios failure into something an operator can
// act on. A bare "Request failed with status code 401" names the symptom
// and hides the cause.
export function describeError(e: unknown): string {
  if (axios.isAxiosError(e)) {
    const status = e.response?.status
    const body = e.response?.data as { error?: string } | undefined
    if (body?.error) return body.error
    if (status === 401) return 'Your session expired. Sign in again.'
    if (status === 403) return 'This session is not an operator session.'
    return e.message
  }
  return e instanceof Error ? e.message : String(e)
}
