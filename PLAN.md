# What's next — sc-component-notifier

Written 2026-12-06, immediately after P2 (`c41f0c1`, PR #33) merged and
the fleet pin moved to it.

This is the *local* plan: which slice to pick up, in what order, and what
each one has to prove. The authoritative design is
[`forge/docs/design/2026-12-05/sc-alerting-and-notifications/`](https://github.com/simple-container-com/forge/tree/main/docs/design/2026-12-05/sc-alerting-and-notifications/)
— §9 owns the slice definitions and their DoDs. Read that for *what* P3
and P4 are. Read this for *where the project actually stands* against it,
because the design doc's verified-state notes were taken on 2026-12-05
and two of them are already stale (noted below, with the evidence).

## Where we are

| Slice | State | Evidence |
|---|---|---|
| P0 — make the pipe real | **code done, live E2E owed** | see below |
| P1 — routing table & defaults | **shipped and deployed** | `6a251ad`, PR #32 |
| P2 — SPA: channels, routes, defaults, test-send | **shipped and deployed** | `c41f0c1`, PR #33 |
| P3 — email channel via SES | **not started, unblocked** | `ChannelTypeEmail` declared and refused, `api/notifier.go:347` |
| P4 — observatory alerting engine | not started, wants P0's E2E first | — |
| P5 — Kubernetes + hardening | not started; the SSRF half is partly done | `events.ValidateWebhookURL` |

Design dependency order is P0 → P1 → (P2, P3 in parallel) → P4 → P5. P1
and P2 are done, so **P3 is available now** and P4 wants P0's live
verification first.

### The pin, and why it was the first thing to fix

P1 and P2 merged, released, and were **not running**. The fleet pin in
`forge/.sc/stacks/infra/server.yaml` sat at `v2026.12.05-ad8f7ff` while
`notify.simple-forge.com/healthz` answered that same tag — the operator
dashboard existed only as a release artefact. Moved to
`v2026.12.06-c41f0c1` in forge#2126 (`fc6e852`), which triggers
`provision.yaml` on push to `main` under `.sc/stacks/infra/**`, so the
merge *is* the deploy.

Deployed and smoked 2026-12-06: `/healthz` and `/health` both report
`v2026.12.06-c41f0c1`; `/` serves the real SPA shell (hashed bundle, not
the `dist/index.html` placeholder) and its 398KB asset loads; `/channels`
answers 200, so the client-side deep link survives a reload;
`/api/v1/channels` is still 401 unauthenticated. The provision preview
on the PR showed `NOTIFIER_ROUTES: ""` and `NOTIFIER_DEFAULTS: ""` being
added to the Lambda — the empty strings that mean "synthesise one route
per channel from the existing filters", which is the no-behaviour-change
path the three tests above assert.

The lesson worth keeping: **a merged slice in this repo is not a
deployed slice.** Nothing in either repo's CI notices the gap, and
`/healthz` reporting the version is the only cheap way to see it (that is
why the field exists — see the docstring on
`service/cmd/notifier/version_wire_test.go`). Add the pin bump to the
end of every slice, or it accumulates again.

Two mechanics that make a bump cheap but also make it easy to get wrong:

- **One `version:` line moves both artefacts.** The plugin's
  `defaultImage()` derives `simplecontainer/sc-component-notifier:<tag>`
  from the CalVer stamped into its own binary, so pinning the plugin has
  pinned the image. There is no second pin to forget — and no way to pin
  them apart.
- **Check the image exists anyway.** This release series has twice
  tagged a commit and published every plugin binary while the image push
  failed, and both read as normal releases on the Releases page.
  `curl -s https://hub.docker.com/v2/repositories/simplecontainer/sc-component-notifier/tags`
  is the check.

## 1. P0's live E2E — the only thing standing between us and a validated pipe

**The roadmap's headline gap is still open: no publisher has ever sent a
real event.** Every test in this repo is our handlers talking to our own
fakes. That is the single largest piece of unvalidated surface in the
project, and it now gates P4.

**Correction to the design doc, verified 2026-12-06 against
`sc-component-backup` `main`: P0's two code gaps are already closed.**
The doc's §13 note ("there is no separate `publishBackupOutcome`
function… §7's shared publish helper is therefore something to
extract/create during P0") was true on 2026-12-05 and is not true now:

- `service/internal/api/internal_run_complete.go:161` calls
  `notify.PublishBackupOutcome(nctx, cfg.Events, cfg.Log, run)` — the
  shared helper exists. It publishes after the status write and inline
  rather than in a goroutine, because Lambda freezes the container the
  moment the handler returns. Event ids derive from `(runID, kind)`, so a
  worker retrying a callback cannot double-notify.
- `service/internal/api/scheduler_tick.go:224` calls
  `scheduler.ReconcileStuckRuns` with `Events` wired — the watchdog
  publishes on **every tick**, not only on cold start.

So P0 is not a coding slice any more. What remains is exactly its DoD,
and it is **operator-gated**: the design doc's own delivery rule is *no
`sc deploy`/`provision` against fleet stacks without operator
go-ahead.*

**DoD, unchanged:** kill a worker / fail a dump in a real stack → one
Telegram message arrives; replay the callback → no second message.

The idempotency half is the half worth being careful about. It is
currently defended in two independent places — the already-terminal
branch returns before the publish, and the notifier dedupes the event id
for 24h — which means breaking either one alone proves nothing. That is
the layered-guard shape described in `hack/mutation-check.py`'s
docstring, and it needs a test per layer, not one test for both.

Script the E2E under `hack/` rather than doing it by hand. The project's
history is that deploy and wiring defects only ever appear live, so this
is a procedure we will run again.

## 2. P3 — email via SES

The only slice that is unblocked **in this repo** right now, and the one
to pick up if P0's E2E is waiting on an operator.

`ChannelTypeEmail = "email"` is already declared (`api/notifier.go:235`)
and actively refused (`:347`, *"which is not implemented yet — use %s or
%s"*). `service/internal/channel/` has `telegram/` and `webhook/` and no
third. The work:

- `channel/email` on SES v2 `SendEmail`, behind the existing
  `channel.Channel` seam — no new abstraction.
- **`Health()` calls `GetAccount` + `GetIdentityVerificationAttributes`.**
  This is the part not to skip. A send-only channel with no health probe
  is how you find out about an outage from the person who didn't get
  paged; an unverified identity has to show **red in the SPA**, not lose
  mail quietly. P2 already renders a per-channel health column, so there
  is somewhere for the answer to go.
- Size caps; subject `[SEV] title`.
- Remove the refusal, **keep** `from`/`to` validation.
- `ses:SendEmail` requested through **template vocabulary**. CLAUDE.md
  invariant: no code in the plugin writes IAM directly.
- `email` must be added to `ComponentAllowedOverrides` if any new config
  key comes with it. (`routes`/`defaults` are already there as of P1 —
  another spot where the design doc's §13 verified-state note has been
  overtaken.)

**Operator prerequisite:** a verified SES identity, and out of the SES
sandbox if volume matters. Worth asking for before writing the code, not
after.

**Deferrable, with the limitation written down:** SNS bounce/complaint
suppression. Acceptable to skip while recipients are a small fixed
internal list — not acceptable to skip silently.

**DoD:** a critical event reaches a real inbox; an unverified identity
shows red in the SPA rather than failing silent.

## 3. P4 — observatory alerting engine, and what it needs from us

Large, lands mostly in `sc-component-observatory`, and wants P0's live
verification first — it is a new *publisher*, and shipping a publisher
onto a pipe nothing has ever published through means debugging two
unknowns at once.

What it needs from *this* repo is small and worth getting right early:
the event contract. §8.1 of the design asks for the event kind and
severity conventions to be published in this README as the contract, so
publishers and routes cannot drift. Golden-JSON contract tests per kind
live here.

One mechanic to carry over rather than rediscover: Observatory's
`alerts-tick` schedule needs the `${resource:…}` sentinel at **position
0 of the whole payload**, the way `schedulerTickRequest` does it in
`plugin/cmd/sc-component-notifier/main.go`. The obvious shape — sentinel
next to the token it guards — is skipped in silence, which cost
Observatory two 401s and a ~30-line comment asserting the thing was
impossible. That comment was wrong; the working pattern is in this repo.

## 4. P5 — Kubernetes + hardening

Unchanged from the design: K8s telemetry provider (Workloads first),
publisher outbox, backup missed-run detector, per-channel rate limiting,
dead-man's switch, webhook SSRF hardening.

Of these, the **send-time SSRF re-check** is the one that is a live
exposure rather than a feature gap, and it is in *this* repo.

P2 shipped half of it already. `events.ValidateWebhookURL` refuses, at
write time, a non-`https` scheme and a literal loopback / link-local /
unspecified / private destination — the SPA accepting a webhook URL over
HTTP is the textbook SSRF shape, and the interesting target is the cloud
metadata endpoint. What is **not** closed is DNS rebinding: a hostname
that resolves to a blocked address passes the write-time check, because
at write time there is nothing but a name.

The remaining work is a resolved-IP re-check inside the send path. It is
deliberately cheap to do: `refuseInternalIP` was split out of
`ValidateWebhookURL` precisely so the send-time check can call the *same*
predicate, on the stated reasoning that two implementations of "is this
address internal" is how one of them ends up more permissive than the
other. Call it, don't reimplement it.

Worth pulling forward out of P5 if P3 stalls on an SES prerequisite —
it is small, it is security-relevant, and the groundwork is in place.

## Standing constraints

These are not negotiable per-slice and they have each already cost a run:

- **No `sc deploy` / `provision` against fleet stacks without operator
  go-ahead** (design doc §9, "Rules for delivery").
- **No Docker Hub publish from this repo's CI without the operator's
  explicit yes** (CLAUDE.md ratchet).
- **The SPA does not override managed (`server.yaml`) routes or
  channels** — read-only, shows source. Managed config cannot depend on
  mutable SPA state, or a channel deleted in the SPA breaks the next
  deploy.
- **Each slice its own PR.**
- **A test that passes on first write is not a regression test.** Every
  behavioural claim gets an entry in `hack/mutation-check.py`, and local
  runs stay scoped to the affected groups — CI's `mutation check` job
  owns the full pass. Read that file's docstring before adding entries;
  the layered-guard and occurrence-count traps are both in there.
- **`TRAPS.md` before touching the deploy path.** It is the list of
  things that have already shipped broken once.

## Open questions worth an operator answer

Carried from the design's §12, narrowed to the ones that block work here
rather than later:

1. **Who receives what, per source and environment?** The `Route` model
   supports `labels` matching, so per-tenant routing is expressible
   today. Whether the SPA exposes it in v1 or it stays `server.yaml`-only
   is undecided — and it decides whether P3's recipient list is one
   address or a routing problem.
2. **Time-boxed silences** (matcher + expiry). The design calls this a
   natural small addition after P2, and it prevents operators disabling
   rules during maintenance and forgetting to re-enable them. Cheap now,
   much less cheap after P4 ships rules people rely on.
3. **Prune `alert.test` deliveries after 7 days?** Recommended yes. P2
   shipped test-send, so the delivery log is already accumulating them.
