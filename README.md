# sc-component-notifier

The template every SC **component** clones from, AND the throwaway smoke
subject of slice 1a of the [sc-components-platform](https://github.com/simple-container-com/forge/blob/main/docs/roadmap/items/sc-components-platform.md)
milestone.

An **SC component** is a new class of SC plugin whose resource provisions a
cloud resource AND a full forge-fleet-style microservice (go backend +
React SPA via `go:embed`) into the operator's chosen template (lambda /
cloud-compose / k8s). When a deploying service declares `uses:
[my-component]` in its `client.yaml`, the plugin's `ComputeProcess` sidecar
pushes a tenant registration to the deployed component service via a
JWT-authed HTTP call — tenants persist in the component service's own DB,
not in Pulumi state.

## Publishing to it — the consumer contract

Declaring the dependency is the whole of the wiring. No hand-minted token,
no `sc secrets add`, no hostname in config:

```yaml
my-backup:
  type: sc-backup
  uses: [my-notifier]        # ← this line is the wiring
```

SC mints a per-consumer `op:"event"` JWT and injects two env vars into the
consumer:

| Var | Kind | Value |
|---|---|---|
| `SC_NOTIFY_URL` | plain | the notifier's base URL |
| `SC_NOTIFY_TOKEN` | **secret** | that consumer's own event token |

The event token expires: `eventTokenTTL` on the component config sets its
lifetime (default `4320h`, 180 days). Every consumer deploy mints a fresh one,
so a service redeployed at least that often never sees an expired token. A
long-lived publisher refreshes before expiry with
`POST /api/v1/events/token` (send the current event token; the response
carries a new one for the same tenant, lifetime `NOTIFIER_EVENT_TOKEN_TTL`).
An expired token gets 401 on ingest and on refresh, so a publisher that missed
the window needs a redeploy. To revoke every event token issued before a point
in time without rotating `signingKey`, set `NOTIFIER_EVENT_TOKENS_ISSUED_AFTER`
(RFC3339) on the service; scheduler and operator tokens are unaffected.

When a publisher stack is destroyed, the plugin's PreDestroy deregisters it
(`DELETE /api/v1/tenants/{stack}` with a short-lived `deregister` token for
that stack only; the row is soft-deleted). Set `deregisterOnDestroy: false`
on the component config to keep the row. A failure only warns and never
blocks the destroy. Needs an SC core that sends
`PreDestroyRequest.used_resources`; an older core sends none and nothing is
deregistered.

On GCP Cloud Run (the `cloudrun` template) the service answers `/health` as
well as `/healthz`: `*.run.app` reserves paths ending in `z` and answers them
with Google's own 404. The defaults set `invoker: public-iam-disabled` because
orgs with Domain Restricted Sharing reject an `allUsers` binding; the service
authenticates every non-health route itself.

The `SC_` prefix is reserved: SC core refuses an injected name outside it,
so a provider plugin can never shadow an application's own `NOTIFY_URL`,
`DATABASE_URL`, or anything else the consumer owns.

The same two values are also reachable as template placeholders, for a
consumer whose config needs them somewhere other than its env:

```yaml
    endpoint: "${resource:my-notifier.url}/api/v1/events"
    token:    "${resource:my-notifier.token}"
```

**`url` and `token` are not equally available, and the asymmetry is
structural.** `url` is one value for everyone, so PreProvision publishes it
and it resolves for *any* resource. `token` carries a `tenant` claim scoped
to one consumer, so only `ComputeProcess` can publish it — and therefore it
resolves **only for a resource that declared `uses: [my-notifier]`**.
Elsewhere SC's placeholder resolution fails *open* and hands on the literal
string `${resource:my-notifier.token}`, which deploys cleanly and surfaces
as a 401 at the first incident. SC core refuses a `uses:`-derived value
that still contains `${resource:` for exactly this reason; if you reference
`.token` anywhere else, you own that failure.

Each consumer's token is distinct because its `tenant` claim is, and the
ingest handler takes an event's `source` from that claim rather than from
the request body. Two publishers sharing a token would mean every alert
from one is attributed to the other, and a channel's `sources:` allowlist
would silently stop meaning what it says.

The design doc is at [`forge/docs/design/2026-11-10/sc-components-platform/`](https://github.com/simple-container-com/forge/tree/main/docs/design/2026-11-10/sc-components-platform/).
Read it before working on this repo. §P1 explains the Path A sidecar
wrapper (Schema-advertised component types + `.Raw`-reading, NOT Go
interface assertion — see `CLAUDE.md` and `TRAPS.md` for why). §P3 is the
push-register model this repo's plugin implements.

Five real components will clone this repo: **Backup → Monitoring →
Notifier → Credentials rotation → Incident Management**. `sc-component-notifier`
is the forcing function that proves the primitives work end-to-end, with
the smallest possible payload (a tenants list in Mongo, no real work).

## Three modules

```
sc-component-notifier/
├── api/         ← config tier. Published as its own Go module, referenced
│                  by the plugin binary (NOT by SC core — see CLAUDE.md on
│                  why Schema-advertised types + `.Raw` reader, not Go
│                  interface assertion).
├── plugin/      ← provisioning tier. The hashicorp/go-plugin subprocess
│                  binary SC core spawns via the `plugins:` block.
│                  Advertises `sc-notifier` under `component_resource_types`
│                  in its Schema. Provision is a no-op aside from
│                  republishing the service URL dispatched by Path A.
│                  ComputeProcess is where the push-register call lives.
└── service/     ← the microservice. go-aws-lambda-sdk + MongoDB + embedded
                   React SPA. Published to Dockerhub by the operator
                   (NOT by this repo's CI — see CLAUDE.md on the Dockerhub
                   publish gate).
```

## Storage (go-embedb adoption, step 1)

The service persists its own state (tenants, events, deliveries, channels,
cooldown, the single-flight drain lease) in an **object store**. Two
backends are built into the binary, picked at boot by `USE_GOEMBEDB`:

| `USE_GOEMBEDB` | Backend | Shape |
|---|---|---|
| unset or `0` (**default**) | `S3Store` (or `FSStore` for `STORAGE_TYPE=filesystem`) | one JSON object per key, under `STORAGE_BUCKET` + `STORAGE_PREFIX` |
| `1` | `MongoStore` on top of embedded **go-embedb** (ferretdb + sqlite + active-active S3 replication) | one Mongo document per key, routed to a collection by path prefix |

**This release ships the go-embedb code path with `USE_GOEMBEDB`
defaulted off**, so a `main` deploy is bit-identical to the pre-adoption
service. An operator flips the flag per stack only after
`POST /admin/migrate-s3-to-goembedb?dry_run=1` reports count parity.

Full design: [`forge/docs/design/2026-11-22/go-embedb-active-active-s3/`](https://github.com/simple-container-com/forge/tree/main/docs/design/2026-11-22/go-embedb-active-active-s3/).

### Why a `replace` to a private pseudo-version

`go-embedb` is a private fork of FerretDB. `service/go.mod` carries:

```
replace github.com/FerretDB/FerretDB =>
    github.com/simple-container-com/go-embedb v0.0.0-20261123133627-155d9eb7d9e0
```

A module-path replace is NOT optional — a filesystem replace
(`=> ../../go-embedb`) resolves only on an operator laptop that
happens to have the fork checked out next door, and it fails in `go mod
download` *before* any build tag or env var is read. That turns a flag
defaulted-off into main-red the day it merges.

Because the fork is private, CI needs a read credential. It lives in
this repo's own SC registry, and the same key is also held as the
`GO_EMBEDB_DEPLOY_KEY` repository secret for the workflows that run on a
pull request:

```sh
# one-time bootstrap (operator)
ssh-keygen -t ed25519 -N '' -f .sc/deploy-keys/go-embedb.pem
# install the PUBLIC half as a deploy key on simple-container-com/go-embedb
yes Y | sc secrets add .sc/deploy-keys/go-embedb.pem
sc secrets hide --force
echo '.sc/deploy-keys/go-embedb.pem' >> .gitignore
# and, for the workflows that run on a pull request, the same private
# half as a repository secret
gh secret set GO_EMBEDB_DEPLOY_KEY < .sc/deploy-keys/go-embedb.pem
```

`release.yml` then runs `sc secrets reveal --force`; `pr.yml` and
`ci.yml` write `GO_EMBEDB_DEPLOY_KEY` to the same path instead, so a
job triggered by a pull request holds a read credential for this one
module rather than the registry key that opens everything else. Either
way `GIT_SSH_COMMAND` points at `.sc/deploy-keys/go-embedb.pem` and `go
mod download` resolves. The Dockerfile mounts the same file as a buildx
secret so the module layer gets cached without the key ever landing in
an image layer.

**Operator gate:** if `.sc/secrets.yaml` + `.sc/deploy-keys/go-embedb.pem`
are not yet set up in this repo, or `GO_EMBEDB_DEPLOY_KEY` is not set,
CI's `service-test` fails in its `Write the go-embedb deploy key` step,
on the `${GO_EMBEDB_DEPLOY_KEY:?...}` guard, until they are.
That is the SAME blocker sc-component-observatory and
sc-component-backup hit before their adoptions landed; the fix is the bootstrap recipe above, not a
workaround in this PR.

### Migration + rollback

- **Dry-run first.** `POST /admin/migrate-s3-to-goembedb?dry_run=1`
  with header `X-Admin-Token: <ADMIN_MIGRATION_TOKEN>` lists every
  S3 key the migration would touch and the per-collection row count
  on the destination, without writing. Operator diffs the two.
- **Wet run.** Same endpoint without `dry_run=1`. Per-key errors are
  non-fatal and surface in the response body; the migration is
  idempotent (ReplaceOne-with-upsert), so a partial run can be
  retried.
- **Set the replication bucket BEFORE the flag flip on Lambda.**
  `GOEMBEDB_S3_BUCKET` is a separate env var; on Lambda it is
  **hard-required** when `USE_GOEMBEDB=1`. Boot refuses with
  `GOEMBEDB_S3_BUCKET is required on Lambda …` otherwise. The reason
  is not optimisation: Lambda's `/tmp` is per-container and dies with
  every container recycle, so without a shared bucket each warm
  container runs its own ephemeral store. That silently defeats
  `AcquireTickLease` single-flight (every container wins its own
  lease → **double delivery to real recipients**), replay dedupe,
  and cooldown tracking.
- **Flip the flag.** Set `USE_GOEMBEDB=1` on the service and redeploy.
  `notifier_store_backend{backend="goembedb"}` on `/metrics` goes to
  `1`, `backend="s3"` to `0`.
- **Rollback.** Unset `USE_GOEMBEDB` (or set `0`) and redeploy. S3Store
  still holds the pre-cutover data, the two stores never cross-write,
  and recent writes made while on go-embedb are lost on rollback — the
  migration is forward-only within a cutover window. (A reverse
  migration endpoint is a PR B follow-up, not shipped here.)

### Metrics

`GET /metrics` exposes Prometheus text-exposition, unauthenticated —
process-level counters + `notifier_store_backend{backend="s3"|"goembedb"}`.
Alerting pattern:

```
# A deploy that was supposed to flip to go-embedb but hasn't
notifier_store_backend{backend="s3"} == 1 AND <expected-cutover-time>
```

### Admin token

`ADMIN_MIGRATION_TOKEN` gates the migration endpoint. **Empty disables
the endpoint entirely** — that is the safe default: an operator who
did not opt in never opens an unauthenticated migration route, and the
service answers `404`, not `401`, so the route's existence is not
advertised either.

The operator never sets that env var directly. It is bound from one
line of component config through the SC secret-env wire:

```yaml
my-notifier:
  type: sc-notifier
  config:
    # … deployTo / image / signingKey / ingress …
    migrationToken: "${secret:sc-notifier-migration-token}"
```

`sc secrets add` the value once, provision, and the token reaches the
Lambda as a **SecretsManager ARN** (the fleet convention — a credential
this wide must not sit in a function's environment at rest); the service
resolves the ARN at startup via `secret_resolver.go`.

**Delete the line again when the cutover is done.** The route is
registered only while the value is non-empty, so removing it and
re-provisioning disables the migration endpoint.

Two guards keep the wire honest, both of which exist because the
failure mode is silent rather than loud:

- `TestSecretEnvVarsAreResolvedByTheService` (plugin side) asserts every
  env var in `ComponentSecretEnvMap` reaches `resolveAWSSecretARN` in the
  service's `main`. A bound secret the service reads with a bare
  `os.Getenv` gets the ARN string and compares against it forever —
  live-caught twice in this fleet, listed in `secret_resolver.go`.
- `TestSecretEnvKeysAreOperatorWritable` asserts every bound key is also
  on the `ComponentAllowedOverrides` allowlist, since core dual-uses that
  list as the allowed-top-level-keys check — a binding whose key is not
  allowlisted is refused at parse time and can never fire.

## Operator config

Everything derivable is derived from `deployTo:`. What is left is what only
the operator can decide — which template, which hostname, which credentials,
which channels:

```yaml
my-notifier:
  type: sc-notifier
  config:
    deployTo: lambda
    ingress:
      hostname: notify.example.com
    storage: notifier-data              # name of another SC resource
    signingKey:       "${secret:notifier-signing-key}"
    encryptionKey:    "${secret:notifier-encryption-key}"
    operatorPassword: "${secret:notifier-operator-password}"
    schedulerToken:   "${secret:notifier-scheduler-token}"
    channels:
      - name: ops-telegram
        type: telegram
        token:  "${secret:ops-telegram-bot-token}"
        chatId: "${secret:ops-telegram-chat-id}"
        minSeverity: warning
```

Derived from `deployTo: lambda`:

| Derived | Value |
|---|---|
| `image` | `simplecontainer/sc-component-notifier:<this plugin's version>` — the plugin and the image are released together off one CalVer tag, so pinning the plugin pins the image |
| `maxMemory` / `timeout` | `512` / `30` — measured, not SC's 128 default |
| `cloudExtras.lambdaRoutingType` | `function-url` (the APIGW path mounts the lambda under a stage named `api`, and a SPA serving its own routes 404s on every one) |
| `cloudExtras.awsRoles` | the five S3 verbs on the component's own bucket, and nothing else — a notifier reads no logs, no metrics and no infrastructure |
| `cloudExtras.lambdaSchedules` | the `nt-tick` rule, `rate(1 minute)`, presenting your `schedulerToken` |
| `storage.type` | `s3` |
| `env.STORAGE_*`, `NOTIFIER_SELF_URL`, `NOTIFIER_CHANNELS`, `NOTIFIER_COOLDOWN` | from your `storage:`, `ingress:` and `channels:` blocks |
| `env.USE_GOEMBEDB` / `GOEMBEDB_S3_BUCKET` | `1`, and the same bucket under its own prefix |

**Overriding any of them is one key in `config:`** — operator wins per key.
Two cautions. A list value is taken **wholesale**, not merged, so writing
your own `awsRoles` replaces the component's set rather than adding to it.
And `storage:` has two shapes that do not agree: a bare
`storage: notifier-data` grows a `--<env>` suffix, while
`storage: {bucket: notifier-data}` is taken verbatim.

The `nt-tick` schedule in particular used to be a ~30-line block every
operator pasted by hand, because an early failure was read as "SC cannot
resolve `${resource:...}` inside a schedule payload". It can; the `$sc:`
sentinel just has to be at **position 0 of the payload** rather than beside
the token. See `schedulerTickRequest` in
`plugin/cmd/sc-component-notifier/main.go`.

## Operator signing key

`signingKey` cannot be kept from consumers: every consumer deploy reads it to mint
its own tenant tokens. Without a second key, anyone who can deploy a consumer can
also sign `op: "operator"` and `op: "scheduler"` tokens and gets the operator API. Set `operatorSigningKey` to a different
32+-byte secret and the service accepts those tokens only when they are signed with it:

```yaml
    signingKey:         "${secret:notifier-signing-key}"           # tenant tokens only
    operatorSigningKey: "${secret:notifier-operator-signing-key}"  # `op: "operator"` and `op: "scheduler"` tokens
```

It is provision-only: core keeps it out of the consumer's view, and the service
receives it as `SERVICE_OPERATOR_JWT_SECRET`. Operator UI sessions are signed with it
too. If it is unset, one key verifies everything as before, and the service logs a
WARN at startup. If it is set but shorter than 32 bytes, or equal to `signingKey`,
the service refuses to start.

Migrating an existing deployment:

1. Generate a new secret, e.g. `openssl rand -base64 48`, and store it as
   `notifier-operator-signing-key`.
2. Re-mint the scheduler token with the new key and replace the value of the
   `schedulerToken` secret. A token signed with `signingKey` is refused once the key is set:

   ```python
   jwt.encode({"op": "scheduler", "sub": "scheduler",
               "iat": now, "nbf": now, "exp": now + 10*365*24*3600},
              operator_signing_key, algorithm="HS256")
   ```
3. Add `operatorSigningKey` to the component config and provision the parent stack.
   Existing operator sessions end, so log in again. Privileged tokens that anyone
   minted earlier with `signingKey` stop working at the same moment.

## Stored channel encryption

`encryptionKey` is an optional `${secret:...}` reference to a separate random
key of at least 32 bytes. Simple Container provisions it as
`SERVICE_ENCRYPTION_KEY` for the notifier service only. If omitted, the
notifier continues reading and writing the original format with `signingKey`.

1. Add `encryptionKey` and provision the parent stack with the existing
   `signingKey`. Startup re-encrypts stored channel credentials individually.
2. Check the active deployment's `credential re-encryption` startup summary
   for `legacy_remaining=0`, `pending=0`, and `unreadable_records=0`.
   Keep the existing `signingKey` until the migration completes. A startup
   ERROR with a nonzero `legacy_unreadable` means legacy credentials could
   not be decrypted. If the signing key was rotated early, restore the
   original key and provision again to finish the migration.
3. Rotate `signingKey` and provision again. Reissue or redeploy consumers with
   tokens derived from the new signing key, including per-project keys.
   If operator and scheduler tokens use `signingKey`, reissue those too.

To rotate `encryptionKey`, keep the prior secret under its own name and
provision the new key with the prior key in `previousEncryptionKeys`:

```yaml
    encryptionKey: "${secret:notifier-encryption-key-new}"
    previousEncryptionKeys:
      - "${secret:notifier-encryption-key-old}"
```

The list is provision-only and reaches the service as a secret JSON array.
Once the startup summary reports `pending=0` and `unreadable_records=0`,
and all replicas are running with the new key, remove the previous key from
the config and provision again.

Do not remove `encryptionKey` once credentials have been re-encrypted: without
it the service reads only the original format, so every re-encrypted
credential becomes unreadable. To move off a key, rotate it as above.

## Per-project signing keys

Tenant tokens (`register`, `deregister`, `event`) carry two claims, `tenant` (the consumer stack name) and `project`
(the consumer's SC project, from the plugin request header's `project_name`), and are
verified with a key derived for that project, not with `signingKey` itself:

```
projectKey = hex(HMAC-SHA256(signingKey, "sc-project-key/v1:" + project))
```

The key is per project, not per stack, because an SC secrets scope serves a whole project
(for example both `app` and `app-worker`) and resolves secrets by name only, so one scope
cannot hold a different value per stack. The service reads the `project` claim before
verification only to pick the key. A tenant token without a `tenant` or `project` claim gets
401. Operator and scheduler tokens have separate verification rules described above.

The parent operator keeps the master `signingKey` in the parent's scope and seals one
derived key per consumer project into that project's scope under its own name,
`<resource>-project-key--<project>` (for a resource `my-notifier` and project `app`:
`my-notifier-project-key--app`). At a consumer deploy and destroy the plugin asks SC core for
that name through the SCCore `ResolveSecret` callback and signs tenant tokens with it.
`signingKey` is provision-only: SC core strips it from a consumer's view, so a consumer
project needs its project key sealed, and a consumer deploy without one fails naming the
secret. Only an SC core that ignores provision-only fields still hands `signingKey` to a
consumer, and then the plugin falls back to it. Project keys need an SC core that sends
`project_name` to compute processors (2026.12.8 or later). Do not seal the
derived key under the master's name: one secret name with two values in two scopes of a stack
is ambiguous for any key that opens both. Derive the value with:

```sh
printf %s "$MASTER_SIGNING_KEY" | hack/derive-project-key <project>
```

It prints the 64-character hex value with no trailing newline, which is the secret value
as is. Go tooling can call `DeriveProjectKey` / `ProjectSigningKey` from the `api` module.

**Tenant-to-project binding.** A project key lets its holder sign for any stack name, so
the service also binds each tenant to one project. The first tenant op verified with a
project key that creates or updates the tenant's record (register, a publisher deregister, or the lazy registration on a first event) stores that project on
the record. From then on a token for that tenant from any other project, even one that
verifies, gets 403 `tenant bound to another project` and the service logs a WARN with
`tenant`, `bound_project` and `token_project`. A soft-deleted tenant keeps its binding,
so only the same project can revive it. The notifier has no hard delete for tenants; an operator `DELETE /api/v1/tenants/{stack}` retires the tenant and removes its binding, so the next project-key op binds it again. A publisher event whose binding cannot be read (tenant store error) is refused with 500 rather than accepted unchecked; legacy events keep the fail-open bookkeeping.

Transition: `acceptLegacyTenantKey` (provision-only, default `true` in this release, to
be removed) also accepts tenant tokens signed with the master `signingKey`, with or without
a `project` claim, and the service logs a WARN with `"tenant":"<name>"` (and `"project"`
when the token has one) for each. Legacy tokens never create a binding and are not held to
one: their `project` claim is not authenticated. A plugin running against an SC core that
sends no `project_name` mints no `project` claim, so its tokens pass only as legacy.

1. Seal every consumer project's key (step 2) before upgrading: from this release
   `signingKey` no longer reaches consumer deploys, so a consumer project without its key
   fails to deploy. Tokens minted earlier with the master still pass with a WARN.
2. For each consumer project: derive its key, seal it into the project's scope as
   `<resource>-project-key--<project>`, redeploy the project's stacks, then remove the
   master `signingKey` copy from that scope. Their WARNs stop, and each tenant binds
   to its project on its first tenant op.
3. When no WARNs remain, set `acceptLegacyTenantKey: false` and provision the parent
   stack. Master-signed tenant tokens now get 401.

`POST /api/v1/events/token` refreshes a project-key event token with the same tenant and
project, signed with that project's key. A legacy event token is refreshed as a legacy
token (master-signed), so a publisher on one needs a redeploy after its project's key is
sealed. An event token minted by hand for a publisher (for example a backup component's
`notifyToken`) must carry the publisher's `project` claim and be signed with that
project's key once `acceptLegacyTenantKey` is off.

## Running tests

```
make test       # fans out to all three modules
```

Both `api/` and `plugin/` tests must stay green on `main`. `service/`
tests cover the HTTP handlers + JWT middleware; they need Go 1.25+ and
no external services.

## Status

- Repo scaffolded 2026-11-11.
- Slice 1a (Schema+Raw dispatch + the `ComponentConfig` reader) landed in
  `simple-container-com/api`; the service is deployed at
  `notify.simple-forge.com` and its operator login + tenants gate are
  smoked end to end.
- `uses:` on a sibling **Component** (as opposed to a `client.yaml`
  service) landed in `simple-container-com/api` as #643 (merged
  2026-11-25) — see
  `forge/docs/design/2026-11-23/component-uses-wiring/`. Before that,
  only a deploying service could be a consumer.
- go-embedb is **shipped and live** on `notify.simple-forge.com`. It is
  no longer an operator action either: `USE_GOEMBEDB: "1"` and
  `GOEMBEDB_S3_BUCKET` are component defaults, the bucket derived from
  the operator's own `storage:` block so the two cannot disagree. The
  colocated S3 store it replaced served read-modify-write upserts only
  from whichever warm execution environment held the lease and answered
  `NotWritablePrimary(10107)` from every other one — in a service whose
  job is a queue, that means dropped notifications.
- **No publisher has sent a real event yet.** The tenants table reads
  `count: 0`; the end-to-end smoke (force a backup failure, assert the
  Telegram message, assert the `Delivery` row) is still owed. The
  publishing *code* is no longer the gap: as of 2026-12-06
  `sc-component-backup` publishes from both the Fargate callback
  (`api/internal_run_complete.go`) and every watchdog tick
  (`api/scheduler_tick.go`). What is owed is the live run. See
  [PLAN.md](PLAN.md).
- P1 (declarative routing table) and P2 (the operator dashboard —
  channel CRUD, test-send, per-channel health, delivery retry) are
  shipped and deployed; `notify.simple-forge.com` serves
  `v2026.12.06-c41f0c1`. Next slices and their order are in
  [PLAN.md](PLAN.md).
- Service image Dockerhub publish gated on operator sign-off (CLAUDE.md
  "package publishing, registries or release pipelines" ratchet).

## License

MIT. See [LICENSE](LICENSE).
