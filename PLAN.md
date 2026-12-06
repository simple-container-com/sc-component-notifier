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
| P0 — make the pipe real | **code done; E2E scripted, not yet run live** | `hack/e2e-telegram` |
| P1 — routing table & defaults | **shipped and deployed** | `6a251ad`, PR #32 |
| P2 — SPA: channels, routes, defaults, test-send | **shipped and deployed** | `c41f0c1`, PR #33 |
| P3 — email channel via SES | **dropped** — see below | — |
| P4 — observatory alerting engine | not started, wants P0's E2E first | — |
| P5 — Kubernetes + hardening | not started; **webhook SSRF is now closed** | `4f22fe6`, PR #35 |

Design dependency order is P0 → P1 → (P2, P3 in parallel) → P4 → P5. P1
and P2 are done, P3 is dropped, so **P4 is the next feature slice** and
it wants P0's live verification first.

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

**It accumulated again the same day.** As of PR #35 merging
(`4f22fe6`, released `v2026.12.06-4f22fe6` at 18:05Z) the pin still
reads `v2026.12.06-c41f0c1` and so does `/health`, which means **the
SSRF fix is merged, released, and not running.** Two releases now sit
ahead of the pin — `9d27399` (PLAN.md only, nothing to deploy) and
`4f22fe6` (a real behaviour change). Bumping to `4f22fe6` picks up both.
The bump is a forge-repo change and operator-gated.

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

### P3 (email via SES) is dropped — operator decision, 2026-12-06

Telegram covers the need today, and **SES is not the long-term
preference**, so building an SES channel now would be writing a delivery
path we expect to replace. The design doc still describes P3; treat this
file as the authority on whether it is being built.

What this costs, written down rather than discovered later:

- `ChannelTypeEmail = "email"` stays declared (`api/notifier.go:235`)
  and actively refused (`:347`). That is the honest state — a declared
  type that errors beats a type that accepts config and never delivers.
- Email-shaped requirements the design put under P3 are **not** lost,
  they are unowned: recipient routing (open question 1 below), and
  `Health()` surfacing an unverified identity. Whatever replaces SES
  inherits both, and the `channel.Channel` seam is what makes that a new
  subpackage rather than a new branch in the send path.
- Nothing else was blocked on P3, so there is no knock-on.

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

**That script now exists: [`hack/e2e-telegram`](hack/e2e-telegram).** It
is written and syntax-checked but **has never been run against a live
deployment**, so treat its first run as part of the test rather than as
a verification. Two modes:

- `hack/e2e-telegram` (default, `MODE=replay`) — posts the event the way
  a publisher does, with a deterministic id, then posts the *same id*
  again. Needs `NOTIFIER_URL`, `NOTIFIER_PASSWORD` and an `op:"event"`
  JWT in `NOTIFIER_EVENT_TOKEN`. Exercises the notifier's half of the
  pipe end to end without touching a fleet stack.
- `MODE=live hack/e2e-telegram` — prompts *you* to fail a real dump and
  then to replay the callback, and asserts on what arrived in between.
  It deliberately kills nothing itself: terminating a worker in a fleet
  stack is an operator action.

What it checks, and why each one is in there rather than assumed:

| Step | Asserts | Because |
|---|---|---|
| 1 | `/health` 200 + prints the running version | `/healthz` is unreachable on Cloud Run (trap 21); and "merged" ≠ "running", so the version is printed next to the test to catch validating the *previous* build |
| 2 | operator login 200, **and** `password_set:true` | a 200 on a deployment with no password configured proves nothing (trap 19) |
| 3 | at least one `telegram` channel exists | otherwise the DoD is unmeetable and every later step would pass vacuously |
| 4 | first POST → `status:"accepted"` | `"duplicate"` here means the id was already used and the whole run proves nothing |
| 5 | polls deliveries → **exactly one** settled telegram row, not `gave-up` | a row stuck `pending` is a drain-wiring fault, not a slow send; one row is the anti-duplicate assertion |
| 6 | replay → `status:"duplicate"`, 200, **and still one delivery row** | the API agreeing with itself is not proof; the row count is the independent check |

The two eyeball checks it cannot do for you are called out in its own
output: that one message *arrived and rendered legibly*, and that a
second one did not.

**Known limitation, stated rather than hidden:** `MODE=replay` exercises
only the notifier's dedupe layer. The *other* idempotency layer is in
`sc-component-backup` (the already-terminal branch returning before the
publish), so breaking either one alone still yields no duplicate and
this script would stay green. Closing that needs a test in that repo —
a cross-repo change, and so not something to fold into a notifier PR.

## 2. Webhook SSRF — pulled out of P5 and SHIPPED

Done, 2026-12-06, in the same session that dropped P3. Recorded here
because the design doc still schedules it under P5, and because the
*shape* of the fix is the reusable part.

It was the one item in P5 that was a live exposure rather than a feature
gap, and it was in *this* repo — so with P3 dropped and P0 waiting on an
operator, it was the slice that could be finished without a gate.

**The hole.** P2 shipped `events.ValidateWebhookURL`, which refuses at
write time a non-`https` scheme and a literal loopback / link-local /
unspecified / private destination. That left DNS rebinding: a HOSTNAME
resolving to a blocked address passes the write-time check, because at
write time there is nothing to inspect but a name. Point it at a name you
control, answer public while the operator saves the channel, answer
`169.254.169.254` when the notifier sends.

**The fix, and why it is at the dialler.** `net.Dialer.Control` runs
after name resolution and before the connection is established, on the
address the kernel is about to connect to. The obvious alternative —
resolve the host in `Send` and compare — is a race: a second lookup can
return a different answer than the one the transport then uses, so you
would be checking a different connection than the one you make. Control
has no such window.

Three things worth knowing before touching it:

- **One predicate, two layers.** `channel.RefuseInternalIP` is called by
  both `ValidateWebhookURL` (write time, for the operator-facing error)
  and the dialler (send time, for the address actually dialled). It lives
  in `channel` rather than `events` because of the import direction:
  `events` imports `channel`, never the reverse, so a predicate there
  could not be reached from the send path without a cycle. Two
  implementations of "is this address internal" is how one of them ends
  up more permissive — and the permissive one is the one an attacker
  picks.
- **A refused destination is PERMANENT**
  (`channel.ErrInternalDestination`, classified in webhook's `Send`).
  Retrying re-resolves, so a transient classification would turn the
  guard into a race an attacker wins by waiting. It also puts the reason
  in the delivery log instead of five identical transport failures.
- **`NewHTTPClient()` is guarded; `NewUnguardedHTTPClient()` is the
  opt-out,** and the only production caller of the latter is Telegram,
  whose base URL is a compiled-in constant with no SSRF surface. httptest
  listens on loopback, which the guard refuses — so webhook's tests go
  through one `newLocal` helper, and `TestDefaultClientRefusesLoopback`
  exists to be the test that notices if the default ever drifts
  unguarded. Everything else in that file would stay green.

Both layers are mutation-covered on the shared definition, per
`hack/mutation-check.py`'s layered-guard note: breaking
`RefuseInternalIP` must turn BOTH the `channels` and `webhook` groups
red, and if only one goes red, a layer has stopped using the shared
predicate.

Still open in P5, untouched: K8s telemetry provider (Workloads first),
publisher outbox, backup missed-run detector, per-channel rate limiting,
dead-man's switch.

## 3. P4 — observatory alerting engine, and what it needs from us

The next feature slice, now that P3 is dropped. Large, lands mostly in
`sc-component-observatory`, and wants P0's live verification first — it
is a new *publisher*, and shipping a publisher onto a pipe nothing has
ever published through means debugging two unknowns at once.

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
