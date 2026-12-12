#!/usr/bin/env python3
"""Mutation check: break one guard at a time, assert its test catches it.

    python3 hack/mutation-check.py            # all mutations
    python3 hack/mutation-check.py events     # one group
    python3 hack/mutation-check.py -l         # list without running

Why this exists
---------------
A test that passes the first time it is written has demonstrated nothing
— it has only shown that the code and the test agree today. Every guard
in this repo exists because something went wrong in production once, so
each one gets an entry below that breaks it deliberately and asserts the
corresponding test goes red with a message a human can act on.

Three failure modes this harness reports, which are easy to confuse:

  NOT CAUGHT    the test passes with the guard broken. The test is
                decorative. Fix the test.
  INVALID       the mutated code does not compile (typically an
                unused variable), so nothing was proven either way.
                Fix the mutation, not the test.
  HUNG          the test deadlocks instead of failing. Worse than no
                test: it burns the whole CI timeout and reports
                nothing. Fix the test's synchronisation.

It covers BOTH the service and plugin modules. The plugin
half earns its place: the `plugin/dependency outputs read off the
pointer, not .Ref` entry encodes a branch that was dead in TWO shipped
components — lookupDepString type-asserted an `*api.ResourceOutput`
struct pointer against `map[string]any`, which can never match, so the
most-trustworthy branch of the service-URL cascade was unreachable and
everything silently fell back to `ingress.hostname`. No test went red,
because no test built a dependency-output fixture the way the plugin bus
builds one.

Five real test/code defects were found this way on 2026-11-23, and none
was visible from a green run:

  * TestMissingCredentialsArePermanent reached the REAL api.telegram.org
    (apiBase was never redirected) and passed only because the live API
    answers 404, which happens to classify as permanent. With the guard
    removed it still passed. Now the base URL points at a closed port.
  * TestSendSurfacesTelegramDescription passed off describeError's
    raw-body fallback rather than its JSON parse, so gutting the parse
    changed nothing. Now it also asserts no raw JSON leaks into the
    message.
  * normalizeURL trimmed slashes BEFORE whitespace, so a value with a
    trailing space kept its trailing slash and every event POST would
    have gone to `//api/v1/events`. Caught by TestNormalizeURL's first
    run, and kept honest by the `URL trimmed in the wrong order` entry.
  * TestEventsIngest_TenantStoreFailureDoesNotFailTheEvent asserted that a
    tenant-store outage cannot fail an ingest, but its fake failed the
    LOOKUP — so ensureTenant returned at the lookup warn and the upsert
    branch was never reached. A panic planted in that branch passed. Now
    the fake fails either call on demand and the test asserts the exact
    Get/Upsert call counts, so a test that stops reaching the failing call
    goes red instead of green. Two entries, one per branch.
  * TestEventsIngest_SubsequentEventRefreshesLastSeen compared two real
    wall-clock stamps with `>=`, which holds whether the refresh happened
    or not. It now runs on an injected clock and asserts the exact value.

One thing to watch for when ADDING a mutation: where a guard is
deliberately layered, breaking one layer proves nothing because the other
still holds, and the harness will report NOT CAUGHT on a test that is
perfectly good. crypto's scope binding is the example — the scope goes
into both the derived key and the GCM additional data, and a mutation
removing either alone still fails the round trip. The fix is a test per
layer (TestDEKDependsOnTheScope, TestOpenPassesTheScopeAsAdditionalData),
not one mutation that breaks both. Where breaking both really is the only
observable fault, mutate the shared DEFINITION rather than the call sites
— see "delivered rows stay due (both Done() guards)", whose occurrence
count went stale as soon as a third caller of Done() was added.

The working tree is restored after every mutation, including on failure
and on Ctrl-C. Run it on a clean tree anyway: a crash mid-write would
leave one file mutated, and `git diff` is the check.
"""

import pathlib
import shutil
import signal
import subprocess
import sys
import tempfile

ROOT = pathlib.Path(__file__).resolve().parent.parent

# The repo is three Go modules and the guards worth mutating live in two
# of them. File paths below are REPO-relative and their first segment
# names the module, which is also the directory `go test` runs in — a
# plugin mutation tested from service/ would simply not find the package.
# A cross-module contract test is the one exception and says so by
# prefixing its package with the module it runs in ("plugin:./cmd/...").

EVENTS = "./internal/events/"
CHAN_PKG = "./internal/channel/"
TG_PKG = "./internal/channel/telegram/"
WH_PKG = "./internal/channel/webhook/"
CRYPTO_PKG = "./internal/crypto/"
REG_PKG = "./internal/registry/"
API_PKG = "./internal/api/"
TENANT_PKG = "./internal/tenant/"
ADMIN_PKG = "./internal/goembedbadmin/"
MONGOX_PKG = "./internal/mongox/"
PLUGIN_PKG = "./internal/"
UI_PKG = "./internal/ui/"
PLG_CMD_PKG = "./cmd/sc-component-notifier/"
# The SERVICE module's cmd package. Easy to confuse with PLG_CMD_PKG
# above — both are "the cmd package", and reaching for the wrong one
# does not fail loudly: the mutation still applies (the find string is
# in the service's main.go), the harness runs a test package in the
# OTHER module where that test name does not exist, `go test -run`
# reports "no tests to run" and exits 0, and the entry lands as NOT
# CAUGHT rather than as a mistake in the entry. Live-caught writing the
# version-wire guard below.
SVC_CMD_PKG = "./cmd/notifier/"

# A test package that lives in a DIFFERENT module from the file being
# mutated is written "<module>:<pkg>" — see the module resolution in
# main(). Only one guard needs it, and it needs it for a real reason:
# the secret-env binding is declared in the plugin module and consumed
# in the service module, so the contract test that spans them can only
# live on one side.
PLG_CMD_PKG_XMOD = "plugin:" + PLG_CMD_PKG

ROUTER = "service/internal/events/router.go"
DRAIN = "service/internal/events/drain.go"
BLOB = "service/internal/events/store_blob.go"
CHANNEL = "service/internal/channel/channel.go"
ERRORS = "service/internal/channel/errors.go"
HTTPC = "service/internal/channel/http.go"
DIAL = "service/internal/channel/dial.go"
TG = "service/internal/channel/telegram/telegram.go"
WH = "service/internal/channel/webhook/webhook.go"
SEAL = "service/internal/crypto/seal.go"
REG = "service/internal/registry/registry.go"
REENCRYPT = "service/internal/registry/reencrypt.go"
TENANT = "service/internal/tenant/store_blob.go"
INGEST = "service/internal/api/events_ingest.go"
TICK = "service/internal/api/scheduler_tick.go"
SESSION = "service/internal/api/session.go"
HEALTHZ = "service/internal/api/healthz.go"
JWTMW = "service/internal/api/jwt_middleware.go"
TENANTS_LIST = "service/internal/api/tenants_list.go"
ADMIN = "service/internal/goembedbadmin/migration.go"
SVC_MAIN = "service/cmd/notifier/main.go"
# The NotWritablePrimary classification that lets a non-lease-owner
# execution environment boot. Mutated below in both directions.
MONGOX = "service/internal/mongox/notprimary.go"

PLG_CONFIG = "plugin/internal/config.go"
PLG_CHANNELS = "plugin/internal/channels_cfg.go"
PLG_TENANTENV = "plugin/internal/tenant_env.go"
PLG_PROJKEY = "plugin/internal/project_key.go"
PLG_DEREG = "plugin/internal/deregister.go"
PLG_COMPUTE = "plugin/internal/compute.go"
PLG_MAIN = "plugin/cmd/sc-component-notifier/main.go"
ROUTING_DOC = "service/internal/events/routing_doc.go"
REG_ROUTING = "service/internal/registry/routing.go"
API_ROUTES = "service/internal/api/routes.go"
PLG_ROUTES = "plugin/internal/routes_cfg.go"

# P2. The SPA surface: the channel and delivery handlers the dashboard
# drives, the registry helpers they must go through, and the static
# handler that makes a client-side route survive a reload.
API_CHANNELS = "service/internal/api/channels.go"
API_DELIVERIES = "service/internal/api/deliveries.go"
REG_CHANNELS = "service/internal/registry/channels.go"
CHANNEL_DOC = "service/internal/events/channel_doc.go"
MODEL = "service/internal/events/model.go"
SPA = "service/internal/ui/spa.go"

# (group, name, file, test-package, find, replace, test-regex, occurrences)
MUTATIONS = [
    # ---------------------------------------------------------------- events
    ("events", "default minSeverity warning -> info", ROUTER, EVENTS,
     "min = channel.SeverityWarning", "min = channel.SeverityInfo",
     "TestSeverityGate", 1),

    ("events", "unknown severity fails OPEN", CHANNEL, EVENTS,
     "func SeverityRank(s string) int { return severityOrder[s] }",
     "func SeverityRank(s string) int {\n\tif r, ok := severityOrder[s]; ok {\n\t\treturn r\n\t}\n\treturn 99\n}",
     "TestSeverityGate", 1),

    ("events", "retry cap removed", DRAIN, EVENTS,
     "case row.Attempts >= MaxDeliveryAttempts:", "case false:",
     "TestGiveUpAfterMaxAttempts", 1),

    ("events", "permanent errors retried like transient", DRAIN, EVENTS,
     "case channel.IsPermanent(err):", "case false:",
     "TestPermanentErrorGivesUpImmediately", 1),

    ("events", "single-flight lease ignored", DRAIN, EVENTS,
     "if !ok {", "if ok && false {",
     "TestOverlappingDrainsDeliverOnce", 1),

    # Scoped by the preceding `return false, err` so it hits SeenEvent and
    # not CooldownActive, which has the same shape but fails open.
    ("events", "dedupe lookup disabled", BLOB, EVENTS,
     "\t\treturn false, err\n\t}\n\tif found && now.Before(rec.ExpiresAt) {",
     "\t\treturn false, err\n\t}\n\tif false && found && now.Before(rec.ExpiresAt) {",
     "TestDedupeDropsReplayedEventID", 1),

    ("events", "dedupe window never expires", BLOB, EVENTS,
     "ExpiresAt: now.Add(DedupeWindow),", "ExpiresAt: now.Add(1000 * DedupeWindow),",
     "TestDedupeDropsReplayedEventID", 1),

    ("events", "cooldown key ignores subject", ROUTER, EVENTS,
     "key := CooldownKey(ev.Source, ev.Subject, ev.Kind)",
     'key := CooldownKey(ev.Source, "", ev.Kind)',
     "TestCooldownSuppressesFlapButNotSiblings", 1),

    # The guard moved in the P1 routing slice: `matched` became
    # eval.Targets, since the evaluator now decides the target set and
    # RouteTable only acts on it. Same invariant either way — a fully
    # filtered event must not start the cooldown, or one dropped event
    # suppresses the next real one for 15m.
    ("events", "cooldown evaluated BEFORE the gates", ROUTER, EVENTS,
     "if len(eval.Targets) == 0 {\n\t\treturn decisions, nil\n\t}",
     "if false {\n\t\treturn decisions, nil\n\t}",
     "TestFullyFilteredEventDoesNotStartCooldown", 1),

    ("events", "expired lease never cleared", BLOB, EVENTS,
     'if err := b.st.Delete(ctx, key); err != nil && !errors.Is(err, storage.ErrNotFound) {\n\t\t\treturn false, fmt.Errorf("clear expired tick lease: %w", err)\n\t\t}',
     'if err := error(nil); err != nil {\n\t\t\treturn false, fmt.Errorf("clear expired tick lease: %w", err)\n\t\t}',
     "TestExpiredLeaseIsReclaimed", 1),

    ("events", "ListDue returns newest-first", BLOB, EVENTS,
     "sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })",
     "sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })",
     "TestListDueOrdersOldestFirst", 1),

    ("events", "vanished channel treated as transient", DRAIN, EVENTS,
     'row.LastError = fmt.Sprintf("channel %q no longer configured", row.Channel)\n\t\trow.GiveUpAt = &now\n\t\trow.Permanent = true',
     'row.LastError = fmt.Sprintf("channel %q no longer configured", row.Channel)\n\t\trow.GiveUpAt = &now\n\t\trow.Permanent = false',
     "TestMissingChannelIsPermanent", 1),

    # Both Done() sites at once, deliberately. PutDelivery's move to done/
    # and ListDue's own filter are belt-and-braces: breaking either alone
    # is still covered by the other, which is the point of having both.
    # Only breaking BOTH makes a delivered row due again.
    #
    # Mutated at the DEFINITION rather than by replacing `if d.Done() {`
    # with an occurrence count of 2. That count went stale the moment P2
    # added a third call site (RequeueDelivery's terminal-row guard), and
    # the harness reported STALE on an entry that was still perfectly
    # valid — the count was never the thing being asserted. Mutating
    # Done() breaks every guard built on it in one place and cannot be
    # invalidated by a new caller.
    ("events", "delivered rows stay due (both Done() guards)", MODEL, EVENTS,
     "func (d *Delivery) Done() bool { return d.DeliveredAt != nil || d.GiveUpAt != nil }",
     "func (d *Delivery) Done() bool { return false }",
     "TestRetrySucceedsAndStopsBeingDue", 1),

    # -------------------------------------------------------------- telegram
    ("telegram", "'<' left unescaped", TG, TG_PKG,
     's = strings.ReplaceAll(s, "<", "&lt;")', "_ = s",
     "TestRenderEscapesHTML", 1),

    ("telegram", "naive byte-cut truncation", TG, TG_PKG,
     "for cut > 0 && !utf8Start(out[cut]) {\n\t\t\tcut--\n\t\t}",
     "for cut > 0 && false {\n\t\t\tcut--\n\t\t}",
     "TestRenderTruncatesOnRuneBoundary", 1),

    ("telegram", "truncation marker dropped", TG, TG_PKG,
     'const marker = "\\n…(truncated)"', 'const marker = ""',
     "TestRenderTruncatesOnRuneBoundary", 1),

    ("telegram", "labels unsorted", TG, TG_PKG,
     "sort.Strings(keys)", "_ = sort.Strings",
     "TestRenderLabelsAreSorted", 1),

    ("telegram", "default Go User-Agent", TG, TG_PKG,
     'req.Header.Set("User-Agent", channel.UserAgent)', "_ = channel.UserAgent",
     "TestSendUsesBrowserUserAgent", 1),

    ("telegram", "response body capped at 4KB", TG, TG_PKG,
     "respBody, _ := io.ReadAll(resp.Body)",
     "respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))",
     "TestDescribeErrorHandlesWholeBody", 1),

    ("telegram", "Health probes by sending a message", TG, TG_PKG,
     'status, respBody, err := c.post(ctx, "getMe", []byte("{}"))',
     'status, respBody, err := c.post(ctx, "sendMessage", []byte(`{"chat_id":"x","text":"health"}`))',
     "TestHealthUsesGetMeNotSendMessage", 1),

    ("telegram", "all failures retryable", TG, TG_PKG,
     "if !channel.RetryableFromStatus(status) {\n\t\treturn channel.Permanent(err)\n\t}",
     "if false {\n\t\treturn channel.Permanent(err)\n\t}",
     "TestPermanentVsRetryableStatus", 1),

    ("telegram", "missing creds degrade gracefully", TG, TG_PKG,
     'if c.token == "" {\n\t\treturn channel.Permanentf("telegram channel %q has no bot token", c.name)\n\t}\n\tif c.chatID == "" {\n\t\treturn channel.Permanentf("telegram channel %q has no chat id", c.name)\n\t}\n\n\tpayload := map[string]any{',
     'if false {\n\t\treturn channel.Permanentf("telegram channel %q has no bot token", c.name)\n\t}\n\n\tpayload := map[string]any{',
     "TestMissingCredentialsArePermanent", 1),

    ("telegram", "description not parsed out of the body", TG, TG_PKG,
     'if err := json.Unmarshal(body, &env); err == nil && env.Description != "" {\n\t\treturn env.Description\n\t}',
     "if false {\n\t\treturn env.Description\n\t}",
     "TestSendSurfacesTelegramDescription", 1),

    # --------------------------------------------------------------- webhook
    ("webhook", "signature omits the timestamp", WH, WH_PKG,
     'mac.Write([]byte(ts))\n\tmac.Write([]byte("."))\n\tmac.Write(body)',
     "mac.Write(body)",
     "TestSignatureCoversTimestamp", 1),

    ("webhook", "signs with an empty secret", WH, WH_PKG,
     'if c.secret != "" {\n\t\tts := strconv.FormatInt(c.now().UTC().Unix(), 10)',
     "if true {\n\t\tts := strconv.FormatInt(c.now().UTC().Unix(), 10)",
     "TestNoSecretSendsNoSignature", 1),

    ("webhook", "timestamp from event time, not send time", WH, WH_PKG,
     "ts := strconv.FormatInt(c.now().UTC().Unix(), 10)",
     "ts := strconv.FormatInt(m.At.UTC().Unix(), 10)",
     "TestTimestampIsFresh", 1),

    ("webhook", "Health probes the endpoint", WH, WH_PKG,
     'func (c *Channel) Health(_ context.Context) error {\n\tif c.url == "" {\n\t\treturn channel.Permanentf("webhook channel %q has no url", c.name)\n\t}\n\treturn nil\n}',
     'func (c *Channel) Health(ctx context.Context) error {\n\tif c.url == "" {\n\t\treturn channel.Permanentf("webhook channel %q has no url", c.name)\n\t}\n\treturn c.Send(ctx, channel.Message{Title: "health probe"})\n}',
     "TestHealthDoesNotProbeTheEndpoint", 1),

    ("webhook", "event-id header dropped", WH, WH_PKG,
     'if m.ID != "" {\n\t\treq.Header.Set(EventIDHeader, m.ID)\n\t}',
     'if false {\n\t\treq.Header.Set(EventIDHeader, m.ID)\n\t}',
     "TestEventIDHeaderAllowsDedupeWithoutParsing", 1),

    ("webhook", "payload version field renamed", WH, WH_PKG,
     'Version  int               `json:"version"`', 'Version  int               `json:"v"`',
     "TestPayloadContract", 1),

    ("webhook", "429 classified as permanent", ERRORS, WH_PKG,
     "if status == 429 {\n\t\treturn true\n\t}", "if status == 429 {\n\t\treturn false\n\t}",
     "TestPermanentVsRetryableStatus", 1),

    ("webhook", "SendTimeout back to 3s", HTTPC, WH_PKG,
     "SendTimeout = 15 * time.Second", "SendTimeout = 3 * time.Second",
     "TestSendTimeoutIsGenerous", 1),

    # The SEND-TIME half of the webhook SSRF guard: the dialler that
    # closes DNS rebinding. Deliberately LAYERED with the write-time
    # check in events.ValidateWebhookURL, which is the trap this file's
    # docstring warns about — breaking one layer leaves the other
    # holding, so each layer gets its own mutation and its own test, and
    # neither mutation may be caught by the other layer's test.
    #
    # Layer 2 unwired entirely. The write-time check still refuses
    # literal internal IPs, so the `channels` entries below still pass
    # with this broken; only the send-path tests notice. That asymmetry
    # is the proof the two layers are independently tested.
    ("webhook", "send-time dialler guard unwired", DIAL, WH_PKG,
     "\t\tControl:   refuseInternalDial,\n", "",
     "^(TestSendToInternalAddressIsRefused|TestSendRefusesAHostnameThatResolvesInternally|TestDefaultClientRefusesLoopback)$", 1),

    # The default client silently becomes unguarded. Every other test in
    # webhook_test.go opts out of the guard via newLocal (httptest is on
    # loopback, which the guard refuses), so they ALL still pass with
    # this mutation — TestDefaultClientRefusesLoopback exists precisely
    # to be the one that does not.
    ("webhook", "webhook's default client is unguarded", WH, WH_PKG,
     "\t\tc = channel.NewHTTPClient()", "\t\tc = channel.NewUnguardedHTTPClient()",
     "^(TestDefaultClientRefusesLoopback)$", 1),

    # A refused destination classified transient. The queue would
    # re-resolve four more times, which turns the guard into a race an
    # attacker wins by retrying.
    #
    # `&& false` rather than replacing the condition with `false`: the
    # branch has to keep REFERENCING errors and the sentinel, or the
    # mutation fails to compile on an unused import and proves nothing
    # (first attempt landed INVALID for exactly that).
    ("webhook", "refused destination retried instead of permanent", WH, WH_PKG,
     "if errors.Is(err, channel.ErrInternalDestination) {",
     "if errors.Is(err, channel.ErrInternalDestination) && false {",
     "^(TestSendToInternalAddressIsRefused|TestSendRefusesAHostnameThatResolvesInternally)$", 1),

    # The Control hook failing OPEN on an address it cannot parse. A
    # security gate that shrugs at input it does not recognise is a
    # bypass; post-resolution every real address splits cleanly, so an
    # unparseable one is unexplained rather than benign.
    ("webhook", "dial guard fails open on an unparseable address", DIAL, CHAN_PKG,
     '\t\treturn fmt.Errorf("%w: cannot parse dial address %q: %w", ErrInternalDestination, address, err)',
     "\t\treturn nil",
     "^(TestRefuseInternalDialFailsClosedOnAnUnparseableAddress)$", 1),

    ("webhook", "dial guard fails open on a non-IP host", DIAL, CHAN_PKG,
     '\t\treturn fmt.Errorf("%w: dial address %q has no parseable IP", ErrInternalDestination, address)',
     "\t\treturn nil",
     "^(TestRefuseInternalDialFailsClosedOnAnUnparseableAddress)$", 1),

    # The guarded transport hand-rolled instead of cloned from the
    # stdlib default. Not a security regression — a LATENCY one, and the
    # kind nobody traces back to the security fix that caused it.
    #
    # Proxy is carried over so `base` stays referenced (a bare
    # &http.Transport{} fails to compile on the unused variable and
    # proves nothing — first attempt landed INVALID). It also makes the
    # mutation sharper: the Proxy assertion still passes, so the test has
    # to catch this on the pooling fields rather than on the one thing a
    # hand-rolled transport obviously loses.
    ("webhook", "guarded transport drops the stdlib defaults", DIAL, CHAN_PKG,
     "\tt := base.Clone()", "\tt := &http.Transport{Proxy: base.Proxy}",
     "^(TestGuardedTransportKeepsTheStdlibDefaults)$", 1),

    # ---------------------------------------------------------------- crypto
    ("crypto", "short KEK accepted", SEAL, CRYPTO_PKG,
     "if len(kek) < MinKEKBytes {", "if false {",
     "TestShortKEKIsRefused", 1),

    # The scope binding is two independent layers, so each gets its own
    # mutation and its own test. Breaking either one alone still fails the
    # round trip, which is why the round-trip test cannot prove either.
    ("crypto", "derived key ignores the scope", SEAL, CRYPTO_PKG,
     'mac.Write([]byte("secrets:" + scope))', 'mac.Write([]byte("secrets:"))',
     "TestDEKDependsOnTheScope", 1),

    ("crypto", "Open drops the scope as additional data", SEAL, CRYPTO_PKG,
     "out, err := gcm.Open(nil, nonce, ct, []byte(scope))",
     "out, err := gcm.Open(nil, nonce, ct, nil)",
     "TestOpenPassesTheScopeAsAdditionalData", 1),

    ("crypto", "Seal drops the scope as additional data", SEAL, CRYPTO_PKG,
     "gcm.Seal(nonce, nonce, []byte(plaintext), []byte(scope))",
     "gcm.Seal(nonce, nonce, []byte(plaintext), nil)",
     "TestSealPassesTheScopeAsAdditionalData", 1),

    # Reads zero bytes instead of the nonce, leaving it all-zeros — a
    # reused GCM nonce. Written as a short read rather than deleting the
    # call so crypto/rand and io stay used and the mutation compiles.
    ("crypto", "nonce never randomised", SEAL, CRYPTO_PKG,
     "if _, err := io.ReadFull(rand.Reader, nonce); err != nil {",
     "if _, err := io.ReadFull(rand.Reader, nonce[:0]); err != nil {",
     "TestNonceIsFresh", 1),

    ("crypto", "empty plaintext sealed to an envelope", SEAL, CRYPTO_PKG,
     'if plaintext == "" {\n\t\treturn nil, nil\n\t}', "if false {\n\t\treturn nil, nil\n\t}",
     "TestEmptyPlaintextSealsToNil", 1),

    ("crypto", "truncation check removed", SEAL, CRYPTO_PKG,
     "if len(sealed) < gcm.NonceSize() {", "if false {",
     "TestTruncatedCiphertextFails", 1),

    ("crypto", "decrypt error echoes the key", SEAL, CRYPTO_PKG,
     'if err != nil {\n\t\treturn "", errDecrypt\n\t}',
     'if err != nil {\n\t\treturn "", fmt.Errorf("credential could not be decrypted with key %q: %w", string(k), err)\n\t}',
     "TestOpenErrorDoesNotLeakTheReason", 1),

    # ------------------------------------------------------------------- kek
    ("kek", "legacy seal adds a key marker", SEAL, CRYPTO_PKG,
     "var header []byte", "header := []byte(keyMarker)",
     "^TestLegacyFormatGolden$", 1),

    ("kek", "legacy values use the new encryption key to open", SEAL, REG_PKG,
     "return s.legacy.open(scope, sealed)",
     "return s.current.open(scope, sealed)",
     "^TestReencryptLegacyCredential$", 1),

    ("kek", "previous encryption keys are ignored", SEAL, REG_PKG,
     "s.keys[id] = bytes.Clone(key)", "s.keys[id] = bytes.Clone(s.current)",
     "^TestReencryptPreviousCredential$", 1),

    ("kek", "wrong-key error leaks ciphertext", SEAL, CRYPTO_PKG,
     'if !ok {\n\t\treturn "", errDecrypt\n\t}',
     'if !ok {\n\t\treturn "", fmt.Errorf("unknown encryption key for %x", sealed)\n\t}',
     "^TestRotatingSealerRejectsWrongKeysWithoutLeaks$", 1),

    ("kek", "startup reseals current credentials again", REENCRYPT, REG_PKG,
     "if !r.sealer.NeedsRotation(rec.Credential) {", "if !rec.HasCredential() {",
     "^TestReencryptCredentialsIsIdempotent$", 1),

    ("kek", "unreadable credentials are not logged by name", REENCRYPT, REG_PKG,
     'r.log.Warnf("credential re-encryption skipped channel %q: could not decrypt credential", rec.Name)',
     'r.log.Warnf("credential re-encryption could not decrypt credential")',
     "^TestReencryptContinuesAfterUnreadableCredential$", 1),

    ("kek", "an unreadable credential aborts the scan", REENCRYPT, REG_PKG,
     "if !r.sealer.NeedsRotation(rec.Credential) {",
     "if legacyUnreadable > 0 || !r.sealer.NeedsRotation(rec.Credential) {",
     "^TestReencryptContinuesAfterUnreadableCredential$", 1),

    ("kek", "legacy decryption failures never get ERROR severity", REENCRYPT, REG_PKG,
     "case legacyUnreadable > 0 || unreadable > 0:", "case unreadable > 0:",
     "^TestReencryptContinuesAfterUnreadableCredential$", 1),

    ("kek", "reads never reseal credentials", REG, REG_PKG,
     "err == nil && r.sealer.NeedsRotation(rec.Credential)", "err == nil && false",
     "^TestChannelReadResealsCredential$", 1),

    ("kek", "stale reseals overwrite new credentials", BLOB, REG_PKG,
     "if !bytes.Equal(current, previous) {", "if false {",
     "^TestReplaceChannelCredentialKeepsConcurrentChange$", 1),

    ("kek", "previous keys never reach service secret env", PLG_MAIN, PLG_CMD_PKG,
     '"SERVICE_PREVIOUS_ENCRYPTION_KEYS": "$$sc:${resource:${name}.previous-encryption-keys-json}"',
     '"SERVICE_PREVIOUS_ENCRYPTION_KEYS": "[]"',
     "^TestEncryptionKeysReachOnlySecretEnv$", 1),

    ("kek", "encryption keys are visible to consumers", PLG_MAIN, PLG_CMD_PKG,
     '\n\t"encryptionKey", "previousEncryptionKeys",\n}', '\n}',
     "^TestSchema_ComponentProvisionOnlyFields$", 1),

    # -------------------------------------------------------------- registry
    ("registry", "managed credential written to the store", REG, REG_PKG,
     "\t\t\tManaged:     true,", "\t\t\tCredential:  []byte(m.Credential),\n\t\t\tManaged:     true,",
     "TestManagedCredentialIsNeverPersisted", 1),

    ("registry", "managed credential read from the store", REG, REG_PKG,
     "\tif rec.Managed {\n\t\tm, ok := r.managed[rec.Name]", "\tif false {\n\t\tm, ok := r.managed[rec.Name]",
     "TestManagedCredentialIsNeverPersisted", 1),

    ("registry", "undeclared managed channel left alive", REG, REG_PKG,
     "if _, stillDeclared := r.managed[c.Name]; stillDeclared {",
     "if _, stillDeclared := r.managed[c.Name]; stillDeclared || true {",
     "TestUndeclaredManagedChannelIsRemoved", 1),

    ("registry", "seed deletes SPA channels too", REG, REG_PKG,
     "\t\tif !c.Managed {\n\t\t\tcontinue\n\t\t}", "\t\tif false {\n\t\t\tcontinue\n\t\t}",
     "TestSeedLeavesSPAChannelsAlone", 1),

    ("registry", "name collision reconciled silently", REG, REG_PKG,
     'r.log.Errorf("channel %q is declared in server.yaml and also exists as a UI-created channel; "+\n'
     '\t\t\t\t"the declaration wins and the UI channel\'s stored credential is discarded", name)',
     "_ = name",
     "TestDeclarationTakesOverACollidingSPAName", 1),

    # Routing must come from the store so managed and SPA channels share
    # one gate implementation. Skipping managed rows here would mean every
    # declaratively-configured channel silently stops matching.
    ("registry", "Routes skips managed channels", REG, REG_PKG,
     "\tfor _, c := range recs {\n\t\troutes = append(routes, events.Route{",
     "\tfor _, c := range recs {\n\t\tif c.Managed {\n\t\t\tcontinue\n\t\t}\n\t\troutes = append(routes, events.Route{",
     "TestRoutesCoverBothOrigins", 1),

    ("registry", "disabled channel still sends", REG, REG_PKG,
     "\t\tif !rec.Enabled {\n\t\t\tcontinue\n\t\t}", "\t\tif false {\n\t\t\tcontinue\n\t\t}",
     "TestDisabledChannelIsNotLiveButIsStillListed", 1),

    ("registry", "unusable channel kept in the live set", REG, REG_PKG,
     '\t\t\tr.log.Errorf("channel %q (%s) is configured but unusable: %v", rec.Name, rec.Type, err)\n\t\t\tcontinue\n',
     '\t\t\tr.log.Errorf("channel %q (%s) is configured but unusable: %v", rec.Name, rec.Type, err)\n',
     "TestIncompleteChannelIsOmittedWithAReason", 1),

    ("registry", "telegram without a chat id is usable", REG, REG_PKG,
     '\t\tif rec.ChatID == "" {\n\t\t\treturn nil, fmt.Errorf("no chat id")\n\t\t}',
     "\t\tif false {\n\t\t\treturn nil, fmt.Errorf(\"no chat id\")\n\t\t}",
     "TestIncompleteChannelIsOmittedWithAReason", 1),

    ("registry", "webhook demands a secret", REG, REG_PKG,
     "\t\treturn webhook.New(webhook.Config{Name: rec.Name, URL: rec.URL, Secret: cred}), nil",
     '\t\tif cred == "" {\n\t\t\treturn nil, fmt.Errorf("no secret")\n\t\t}\n'
     "\t\treturn webhook.New(webhook.Config{Name: rec.Name, URL: rec.URL, Secret: cred}), nil",
     "TestWebhookWithoutSecretIsUsable", 1),

    ("registry", "missing sealer treated as no credential", REG, REG_PKG,
     '\tif r.sealer == nil {\n\t\treturn "", fmt.Errorf("a stored credential exists but this process has no encryption key to open it")\n\t}',
     '\tif false {\n\t\treturn "", fmt.Errorf("a stored credential exists but this process has no encryption key to open it")\n\t}',
     "TestSPACredentialIsUnsealed", 1),

    ("registry", "blank minSeverity shown as blank", REG, REG_PKG,
     '\t\tif st.MinSeverity == "" {', "\t\tif false {",
     "TestStatusShowsEffectiveMinSeverity", 1),

    ("registry", "managed hasCredential read from the record", REG, REG_PKG,
     '\t\t\tm, ok := r.managed[rec.Name]\n\t\t\tst.HasCredential = ok && m.Credential != ""',
     "\t\t\t_ = r.managed[rec.Name]",
     "TestStatusReportsManagedCredentialFromMemory", 1),

    # A cached channel set would keep sending with a credential the
    # operator has already revoked, until the Lambda container recycled.
    ("registry", "live channel set cached across ticks", REG, REG_PKG,
     "func (r *Registry) Channels(ctx context.Context) (map[string]channel.Channel, error) {",
     "var channelsCache map[string]channel.Channel\n\n"
     "func (r *Registry) Channels(ctx context.Context) (map[string]channel.Channel, error) {\n"
     "\tif channelsCache == nil {\n"
     "\t\tm, err := r.channelsUncached(ctx)\n"
     "\t\tif err != nil {\n"
     "\t\t\treturn nil, err\n"
     "\t\t}\n"
     "\t\tchannelsCache = m\n"
     "\t}\n"
     "\treturn channelsCache, nil\n"
     "}\n\n"
     "func (r *Registry) channelsUncached(ctx context.Context) (map[string]channel.Channel, error) {",
     "TestChannelsReReadsOnEveryCall", 1),

    # ---------------------------------------------------------------- ingest
    ("ingest", "token op not checked", INGEST, API_PKG,
     'if claims == nil || claims.Op != "event" {', "if claims == nil {",
     "TestEventsIngest_RejectsWrongOp", 1),

    ("ingest", "source taken from the body when present", INGEST, API_PKG,
     "\t\tev.Source = claims.Tenant",
     '\t\tif ev.Source == "" {\n\t\t\tev.Source = claims.Tenant\n\t\t}',
     "TestEventsIngest_SpoofedSourceCannotPassAnAllowlist", 1),

    ("ingest", "tenant-less token accepted", INGEST, API_PKG,
     '\t\tif ev.Source == "" {\n\t\t\thttp.Error(w, "forbidden: token carries no tenant claim", http.StatusForbidden)',
     '\t\tif false {\n\t\t\thttp.Error(w, "forbidden: token carries no tenant claim", http.StatusForbidden)',
     "TestEventsIngest_HandlerRejectsClaimsWithoutTenant", 1),

    ("ingest", "unknown severity accepted", INGEST, API_PKG,
     "if !channel.KnownSeverity(ev.Severity) {", "if false && !channel.KnownSeverity(ev.Severity) {",
     "TestEventsIngest_RejectsUnknownSeverity", 1),

    ("ingest", "missing id defaulted instead of rejected", INGEST, API_PKG,
     '\t\tcase ev.ID == "":', "\t\tcase false:",
     "TestEventsIngest_RequiresTheFieldsThatCannotBeDefaulted", 1),

    ("ingest", "dedupe failure fails OPEN", INGEST, API_PKG,
     "\t\tdup, err := store.SeenEvent(r.Context(), ev.ID, receipt)\n\t\tif err != nil {",
     "\t\tdup, err := store.SeenEvent(r.Context(), ev.ID, receipt)\n\t\tif err != nil && false {",
     "TestEventsIngest_DedupeFailureIsNotRouted", 1),

    ("ingest", "duplicate routed anyway", INGEST, API_PKG,
     "\t\tif dup {", "\t\tif dup && false {",
     "TestEventsIngest_DuplicateIsAcceptedButNotRouted", 1),

    # The read moved into resolveRouting in the P1 routing slice, and
    # split in two: the plain RouteSource path (below) and the richer
    # RoutingSource path (next entry), which is the one production takes.
    # Both need a guard — an unreadable table swallowed here is a 202
    # with nothing delivered, a notifier reporting success.
    ("ingest", "unreadable routes treated as an empty table", INGEST, API_PKG,
     "\trules, err := routes.Routes(ctx)\n\tif err != nil {",
     "\trules, err := routes.Routes(ctx)\n\tif err != nil && false {",
     "TestEventsIngest_UnreadableRoutesIsAnError", 1),

    ("ingest", "unreadable routing table treated as an empty table", INGEST, API_PKG,
     "\tif rs, ok := routes.(RoutingSource); ok {\n\t\treturn rs.Routing(ctx)\n\t}\n",
     "\tif rs, ok := routes.(RoutingSource); ok {\n\t\ttable, _ := rs.Routing(ctx)\n\t\treturn table, nil\n\t}\n",
     "TestEventsIngest_UnreadableRoutingTableIsAnError", 1),

    # And the richer source must WIN. Degrading to per-channel rules
    # would ignore a configured `defaults:` fallback — config the
    # operator wrote, silently not in force.
    ("ingest", "per-channel rules win over the routing table", INGEST, API_PKG,
     "\tif rs, ok := routes.(RoutingSource); ok {",
     "\tif rs, ok := routes.(RoutingSource); ok && false {",
     "TestEventsIngest_PrefersTheRoutingTableOverPerChannelRules", 1),

    ("ingest", "event time left zero", INGEST, API_PKG,
     "\t\tif ev.At.IsZero() {", "\t\tif false {",
     "TestEventsIngest_EventTimeDefaultsToReceipt", 1),

    ("ingest", "publisher event time overwritten", INGEST, API_PKG,
     "\t\tif ev.At.IsZero() {", "\t\tif true {",
     "TestEventsIngest_PublisherEventTimeIsPreserved", 1),

    # Lazy registration is what makes push-register safe to fail. Remove it
    # and a publisher whose deploy-time register call did not land stays
    # invisible in the operator's tenant list forever, while delivering
    # alerts perfectly — so nothing anywhere reports the fault.
    ("ingest", "tenant never created from its first event", INGEST, API_PKG,
     "\t\tensureTenant(r.Context(), tenants, ev.Source, row, claims.bindProject(), receipt)",
     "\t\t_ = ensureTenant",
     "TestEventsIngest_FirstEventRegistersTheTenant", 1),

    ("ingest", "LastSeenAt never stamped", INGEST, API_PKG,
     "\trecord.LastSeenAt = at", "\t_ = at",
     "TestEventsIngest_FirstEventRegistersTheTenant", 1),

    # Stamped on create but never refreshed afterwards — the subtler half,
    # and the one the SPA's list actually depends on: "last seen" silently
    # means "last deployed", so a publisher that has gone quiet is
    # indistinguishable from a healthy one with nothing to say.
    ("ingest", "LastSeenAt stamped on create only", INGEST, API_PKG,
     "\trecord.LastSeenAt = at", "\tif !found {\n\t\trecord.LastSeenAt = at\n\t}",
     "TestEventsIngest_SubsequentEventRefreshesLastSeen", 1),

    ("ingest", "publishing tenant left soft-deleted", INGEST, API_PKG,
     "\t\trecord.SoftDeleted = false", "\t\trecord.SoftDeleted = true",
     "TestEventsIngest_SoftDeletedTenantIsRevivedByPublishing", 1),

    # The two halves of "bookkeeping NEVER fails an ingest" get a mutation
    # each, because a fake that fails the LOOKUP never reaches the upsert:
    # one mutation cannot prove both paths, and the first version of the
    # test proved neither (it passed with a panic in the upsert branch).
    ("ingest", "lookup failure falls through to the upsert", INGEST, API_PKG,
     '\t\tslog.Warn("tenant lookup failed; event unaffected", "stackName", stackName, "err", err)\n\t\treturn',
     '\t\tslog.Warn("tenant lookup failed; event unaffected", "stackName", stackName, "err", err)',
     "TestEventsIngest_TenantStoreFailureDoesNotFailTheEvent", 1),

    # A panic rather than an error return: ensureTenant has no way to
    # affect the response by design, so the only way to express "the
    # failure escaped" is to make escaping fatal.
    ("ingest", "upsert failure reaches the response path", INGEST, API_PKG,
     '\t\tslog.Warn("tenant upsert failed; event unaffected", "stackName", stackName, "err", err)',
     '\t\tpanic("bookkeeping failure reached the response path")',
     "TestEventsIngest_TenantStoreFailureDoesNotFailTheEvent", 1),

    # ---------------------------------------------------------------- tenant
    # The sanitiser-vs-hash choice: replacing the offending characters
    # keeps keys readable but collapses two distinct stack names into one
    # row, which silently merges two publishers' registrations.
    ("tenant", "stack name sanitised instead of hashed", TENANT, TENANT_PKG,
     "\tsum := sha256.Sum256([]byte(s))\n\treturn hex.EncodeToString(sum[:])",
     '\t_ = sha256.Sum256([]byte(s))\n\t_ = hex.EncodeToString\n\t'
     'return strings.ReplaceAll(strings.ReplaceAll(s, "/", "-"), ".", "-")',
     "TestSimilarNamesDoNotCollide", 1),

    ("tenant", "stack name used in the key verbatim", TENANT, TENANT_PKG,
     '\treturn b.prefix + "tenants/" + safeName(stackName) + ".json"',
     '\t_ = safeName\n\treturn b.prefix + "tenants/" + stackName + ".json"',
     "TestHostileStackNameCannotEscapeThePrefix", 1),

    ("tenant", "List order left to the storage layer", TENANT, TENANT_PKG,
     "\tsort.Slice(out, func(i, j int) bool { return out[i].StackName < out[j].StackName })",
     "\t_ = sort.Slice",
     "TestListIsSortedByStackName", 1),

    ("tenant", "nameless tenant accepted", TENANT, TENANT_PKG,
     '\tif record.StackName == "" {\n\t\treturn errors.New("stackName is required")\n\t}',
     '\tif false {\n\t\treturn errors.New("stackName is required")\n\t}',
     "TestUpsertRequiresAStackName", 1),

    ("tenant", "missing tenant is an error", TENANT, TENANT_PKG,
     "\t\tif errors.Is(err, storage.ErrNotFound) {\n\t\t\treturn false, nil\n\t\t}",
     "\t\tif false {\n\t\t\treturn false, nil\n\t\t}",
     "TestGetMissingTenantIsNotAnError", 1),

    ("tenant", "SoftDelete discards the record", TENANT, TENANT_PKG,
     "\trec.SoftDeleted = true\n\treturn b.Upsert(ctx, rec)",
     "\t_ = rec\n\treturn b.Upsert(ctx, Record{StackName: stackName, SoftDeleted: true})",
     "TestSoftDeleteKeepsTheRow", 1),

    # ------------------------------------------------------------------ tick
    ("tick", "any token may drive the drain", TICK, API_PKG,
     'if claims == nil || claims.Op != "scheduler" {', "if claims == nil {",
     "TestDeliveryTick_RequiresSchedulerOp", 1),

    ("tick", "drain error swallowed as 200", TICK, API_PKG,
     "\t\tres, err := drainer.Drain(r.Context())\n\t\tif err != nil {",
     "\t\tres, err := drainer.Drain(r.Context())\n\t\tif err != nil && false {",
     "TestDeliveryTick_DrainErrorIs500", 1),

    # --------------------------------------------------------------- session
    # The operator login flow and the op-gating it makes possible. Both
    # halves were MISSING from the first deploy (2026-11-23): the SPA asked
    # the operator to paste a hand-minted JWT into
    # `localStorage.notifierToken`, while NOTIFIER_OPERATOR_PASSWORD was
    # resolved at boot and then read by nothing.
    #
    # The first entry is the one that matters. GET /api/v1/tenants shipped
    # with no op check and a comment saying "a signed token is enough for
    # the notifier" — but EVERY publisher stack's plugin holds a valid
    # `event` token for this service, and those are scoped to one tenant
    # precisely so a publisher cannot reach past itself. An ungated read
    # route handed that back.
    ("session", "any valid token may enumerate tenants", TENANTS_LIST, API_PKG,
     "\t\tif !requireOperator(w, r) {\n\t\t\treturn\n\t\t}\n", "",
     "TestTenantsList_OnlyAnOperatorTokenMayEnumerateTenants", 1),

    ("session", "requireOperator checks validity, not purpose", JWTMW, API_PKG,
     "if claims == nil || claims.Op != OpOperator {", "if claims == nil {",
     "TestTenantsList_OnlyAnOperatorTokenMayEnumerateTenants", 1),

    ("session", "session probe checks validity, not purpose", SESSION, API_PKG,
     "return err == nil && tok.Valid && claims.Op == OpOperator",
     "return err == nil && tok.Valid",
     "TestSession_AnEventTokenIsNotAnOperatorSession", 1),

    # An unset password is a misconfigured deploy; a wrong one is a typo.
    # Answering both the same way sends an operator hunting for a typo
    # that cannot exist, because `operatorPassword` is optional.
    ("session", "unset password answers like a wrong one", SESSION, API_PKG,
     'writeErr(w, http.StatusForbidden, "NOTIFIER_OPERATOR_PASSWORD not set on the server")',
     'writeErr(w, http.StatusUnauthorized, "wrong password")',
     "TestLogin_NoPasswordConfiguredIs403NotJust401", 1),

    # Compares body.Password against ITSELF rather than deleting the
    # comparison: dropping it entirely leaves `subtle` unused and the
    # mutation reports INVALID instead of proving anything. Live-caught
    # while writing this entry.
    ("session", "password never actually compared", SESSION, API_PKG,
     "[]byte(c.OperatorPassword)) != 1", "[]byte(body.Password)) != 1",
     "TestLogin_WrongPasswordIs401AndSetsNoCookie", 1),

    # HttpOnly is the whole reason the token left localStorage: this one
    # is signed with the key that also seals every tenant's channel
    # credentials, so a page script must not be able to read it.
    ("session", "session cookie readable from JavaScript", SESSION, API_PKG,
     "\t\tHttpOnly: true,\n\t\tSecure:   c.CookieSecure,\n\t\tSameSite: http.SameSiteLaxMode,\n\t\tExpires",
     "\t\tHttpOnly: false,\n\t\tSecure:   c.CookieSecure,\n\t\tSameSite: http.SameSiteLaxMode,\n\t\tExpires",
     "TestLogin_RightPasswordSetsAnHTTPOnlySessionCookie", 1),

    ("session", "logout leaves the cookie alive", SESSION, API_PKG,
     "\t\tMaxAge:   -1,", "\t\tMaxAge:   3600,",
     "TestLogout_ClearsTheCookieAndIsIdempotent", 1),

    # Without the cookie transport the SPA cannot authenticate at all — a
    # browser cannot set an Authorization header on a page load. This is
    # why the first deploy reached for localStorage.
    ("session", "cookie transport removed", JWTMW, API_PKG,
     '\tif c, err := r.Cookie(SessionCookieName); err == nil && c.Value != "" {\n\t\treturn c.Value\n\t}\n',
     "",
     "TestJWTMiddleware_AcceptsTheSessionCookieAndPrefersTheHeader", 1),

    # Precedence matters the other way too: a curl with an explicit Bearer
    # token must not be silently overridden by whatever session cookie the
    # browser happens to hold.
    ("session", "cookie takes precedence over the Bearer header", JWTMW, API_PKG,
     '\tif authz := r.Header.Get("Authorization"); strings.HasPrefix(authz, "Bearer ") {\n'
     '\t\treturn strings.TrimPrefix(authz, "Bearer ")\n\t}\n'
     '\tif c, err := r.Cookie(SessionCookieName); err == nil && c.Value != "" {\n\t\treturn c.Value\n\t}\n',
     '\tif c, err := r.Cookie(SessionCookieName); err == nil && c.Value != "" {\n\t\treturn c.Value\n\t}\n'
     '\tif authz := r.Header.Get("Authorization"); strings.HasPrefix(authz, "Bearer ") {\n'
     '\t\treturn strings.TrimPrefix(authz, "Bearer ")\n\t}\n',
     "TestJWTMiddleware_AcceptsTheSessionCookieAndPrefersTheHeader", 1),

    # ---------------------------------------------------------------- plugin
    # The dead branch, restored as a mutation. Before 2026-11-23
    # lookupDepString asserted the *api.ResourceOutput POINTER against
    # map[string]any — a struct pointer can never satisfy a map type, so
    # the first (most trustworthy) branch of readServiceURL's cascade was
    # unreachable and a live `_endpoint_url` was always ignored in favour
    # of `ingress.hostname`. Nothing went red, because no test built a
    # dependency-output fixture the way the bus builds one. This entry
    # exists so re-introducing the same assertion cannot go unnoticed.
    ("plugin", "dependency outputs read off the pointer, not .Ref", PLG_CONFIG, PLUGIN_PKG,
     "\tswitch ref := out.Ref.(type) {\n\tcase *api.PluginResourceOutput:",
     "\tswitch ref := any(out).(type) {\n\tcase *api.PluginResourceOutput:",
     "TestDependencyEndpointURLWinsOverIngressHostname", 1),

    # Trimming slashes BEFORE whitespace is a no-op on a value with a
    # trailing space, so `"https://host/ "` kept its slash and every
    # event POST would go to `//api/v1/events`. This was the shipped
    # order until TestNormalizeURL caught it on its first run.
    ("plugin", "URL trimmed in the wrong order", PLG_CONFIG, PLUGIN_PKG,
     's = strings.TrimRight(strings.TrimSpace(s), "/")',
     's = strings.TrimSpace(strings.TrimRight(s, "/"))',
     "TestNormalizeURL", 1),

    # The worst available outcome: a publisher that deploys green with
    # notifications pointing nowhere. Nobody finds out until the
    # incident, which is the whole reason this component exists.
    ("plugin", "unresolvable service URL defaults instead of failing", PLG_CONFIG, PLUGIN_PKG,
     '\treturn "", errors.New(\n'
     '\t\t"cannot resolve the notifier service URL: no `_endpoint_url`/`<name>-service-url` in the component\'s own dependency outputs '
     'and no `config.ingress.hostname` on the component",\n\t)',
     '\treturn "https://notifier.invalid", nil',
     "TestUnresolvableServiceURLFailsAndNamesBothOptions", 1),

    ("plugin", "blank signingKey accepted", PLG_CONFIG, PLUGIN_PKG,
     '\tif v, ok := configRaw(input)["signingKey"].(string); ok && v != "" {',
     '\tif v, ok := configRaw(input)["signingKey"].(string); ok || v == "" {',
     "TestSigningKeyIsRequired", 1),

    # A single hyphen collides with a resource name that itself ends in
    # `-staging`: the component would then read and write a bucket
    # belonging to something else.
    ("plugin", "bucket separator single hyphen", PLG_CONFIG, PLUGIN_PKG,
     '\treturn resourceName + "--" + env',
     '\treturn resourceName + "-" + env',
     "TestResourceBucketNameUsesTheDoubleHyphenSeparator", 1),

    # `cooldown: 900` arrives as a float64 after the bus's JSON
    # round-trip. Rendering it with %v gives "900" with no unit, and the
    # service's duration parse then exits 2 at boot — the notifier never
    # starts, which is the one outcome worse than a missed alert.
    ("plugin", "bare-number cooldown rendered without a unit", PLG_CONFIG, PLUGIN_PKG,
     '\t\treturn fmt.Sprintf("%ds", int64(v))',
     '\t\treturn fmt.Sprintf("%v", v)',
     "TestCooldownFromConfigRendersADurationStringFromEveryYAMLShape", 1),

    ("plugin", "unresolved placeholder passed through", PLG_CHANNELS, PLUGIN_PKG,
     "\t\tif err := rejectUnresolved(ch); err != nil {\n\t\t\treturn \"\", nil, err\n\t\t}",
     "\t\tif err := rejectUnresolved(ch); err != nil && false {\n\t\t\treturn \"\", nil, err\n\t\t}",
     "TestUnresolvedPlaceholderFailsTheProvision", 1),

    # A SecretsManager ARN contains no placeholder marker, but a marker
    # list that grew an over-broad entry would start rejecting it — and
    # the ARN form is the only one that keeps a bot token out of the
    # function's environment.
    ("plugin", "ARN credentials rejected as placeholders", PLG_CHANNELS, PLUGIN_PKG,
     'var unresolvedMarkers = []string{"${secret:", "${resource:", "$$sc:", "${auth:"}',
     'var unresolvedMarkers = []string{"${secret:", "${resource:", "$$sc:", "${auth:", "arn:"}',
     "TestSecretARNIsAcceptedAndClassified", 1),

    ("plugin", "duplicate channel names allowed", PLG_CHANNELS, PLUGIN_PKG,
     "\t\tif _, dup := seen[ch.Name]; dup {",
     "\t\tif _, dup := seen[ch.Name]; dup && false {",
     "TestInvalidChannelFailsRatherThanDeployingQuietly", 1),

    ("plugin", "invalid channel deployed quietly", PLG_CHANNELS, PLUGIN_PKG,
     "\t\tif err := ch.Validate(); err != nil {\n\t\t\treturn \"\", nil, err\n\t\t}",
     "\t\tif err := ch.Validate(); err != nil && false {\n\t\t\treturn \"\", nil, err\n\t\t}",
     "TestInvalidChannelFailsRatherThanDeployingQuietly", 1),

    # Resolving the default here would put the same rule in two places;
    # the day they disagree, an operator's channel changes behaviour on a
    # plugin upgrade they did not ask for.
    ("plugin", "minSeverity resolved in the plugin, not the service", PLG_CHANNELS, PLUGIN_PKG,
     "\t// the summary above resolves it only for the log line.\n\tout, err := json.Marshal(channels)",
     "\t// the summary above resolves it only for the log line.\n"
     "\tfor i := range channels {\n\t\tchannels[i].MinSeverity = channels[i].ResolvedMinSeverity()\n\t}\n"
     "\tout, err := json.Marshal(channels)",
     "TestBlankMinSeverityIsNotResolvedIntoThePayload", 1),

    # Prefix matching would admit `staging-ru` — a real and separate
    # environment here — and, worse, a workflow-id stack on any operator
    # whose environment name happens to be a prefix of it.
    ("plugin", "environment allowlist matches by prefix", PLG_TENANTENV, PLUGIN_PKG,
     "\t\tif strings.TrimSpace(a) == env {",
     "\t\tif strings.HasPrefix(env, strings.TrimSpace(a)) {",
     "TestAllowlistMatchesExactlyNotByPrefix", 1),

    ("plugin", "empty allowlist locks everything out", PLG_TENANTENV, PLUGIN_PKG,
     "\tif len(allowed) == 0 {\n\t\treturn true\n\t}",
     "\tif len(allowed) == 0 {\n\t\treturn false\n\t}",
     "TestEmptyAllowlistAllowsEveryEnvironment", 1),

    # A typo'd entry must not become a filter that excludes everything:
    # that turns one character into "no publisher anywhere registers",
    # with no error and no alert.
    ("plugin", "non-string allowlist entry becomes a blank entry", PLG_TENANTENV, PLUGIN_PKG,
     '\t\t\tif s, ok := item.(string); ok && strings.TrimSpace(s) != "" {\n'
     "\t\t\t\tout = append(out, strings.TrimSpace(s))\n\t\t\t}",
     "\t\t\ts, _ := item.(string)\n\t\t\tout = append(out, strings.TrimSpace(s))",
     "TestNonStringEntriesAreSkippedNotFatal", 1),

    # The publisher's event token is bounded (TRAPS.md 20). Dropping exp
    # turns a leaked publisher env into a permanent forging credential.
    ("plugin", "publisher event token minted without expiry", PLG_COMPUTE, PLUGIN_PKG,
     '\t\t"nbf":    now.Unix(),\n\t\t"exp":    now.Add(ttl).Unix(),',
     '\t\t"nbf":    now.Unix(),',
     "TestMintEventJWTIsBoundedAndScoped", 1),

    ("plugin", "event token minted with the register op", PLG_COMPUTE, PLUGIN_PKG,
     '\t\t"op":     "event",', '\t\t"op":     "register",',
     "TestMintEventJWTIsBoundedAndScoped", 1),

    # A 401/403 on registration means the signing key does not match the
    # deployed service's. Retrying it three times buries the one error
    # message that names the actual fault.
    ("plugin", "4xx retried like a transient failure", PLG_COMPUTE, PLUGIN_PKG,
     "\t\tif status >= 400 && status < 500 && status != 429 {",
     "\t\tif false {",
     "TestPushRegister_NonRetryable4xx", 1),

    # ------------------------------------------------------- plugin: wiring
    # The `SC_` prefix is the property that makes auto-injection safe
    # rather than merely convenient: core refuses an injected name outside
    # it, so no provider plugin can shadow an application's own NOTIFY_URL
    # or DATABASE_URL. Dropping the prefix here is the edit that looks like
    # tidying.
    ("plugin", "injected env name loses the SC_ prefix", PLG_COMPUTE, PLUGIN_PKG,
     '\tnotifyURLVar   = "SC_NOTIFY_URL"   // plain',
     '\tnotifyURLVar   = "NOTIFY_URL"   // plain',
     "TestProcessInjectsPrefixedWiring", 1),

    # The token is a bearer credential for as long as the deploy lives. As
    # a plain env var it sits in the function's configuration in the clear
    # instead of in SecretsManager, and the deploy log reads identically.
    ("plugin", "event token injected as a plain env var", PLG_COMPUTE, PLUGIN_PKG,
     "\tcollector.AddSecretEnvVariableIfNotExist(notifyTokenVar, eventToken, resType, resName, stackName)",
     "\tcollector.AddEnvVariableIfNotExist(notifyTokenVar, eventToken, resType, resName, stackName)",
     "TestProcessInjectsPrefixedWiring", 1),

    # Same mutation, different test: this one proves the secret FLAG
    # survives marshalling into ComputeProcessResponse. The engine-side
    # collector and the plugin-side one are different implementations, so
    # a test against the former says nothing about the live bus.
    ("plugin", "secret flag lost crossing the plugin bus", PLG_COMPUTE, PLUGIN_PKG,
     "\tcollector.AddSecretEnvVariableIfNotExist(notifyTokenVar, eventToken, resType, resName, stackName)",
     "\tcollector.AddEnvVariableIfNotExist(notifyTokenVar, eventToken, resType, resName, stackName)",
     "TestWiringSurvivesThePluginBus", 1),

    # Without the extension, `${resource:my-notifier.token}` resolves to
    # nothing — and ResolvePlaceholders fails OPEN, so the literal string
    # deploys cleanly and surfaces as a 401 at the first incident.
    ("plugin", "template extension never published", PLG_COMPUTE, PLUGIN_PKG,
     "\tcollector.AddResourceTplExtension(resName, map[string]string{\n"
     "\t\ttplKeyURL:   serviceURL,\n\t\ttplKeyToken: eventToken,\n\t})",
     "\t_ = collector",
     "TestProcessPublishesResolvablePlaceholders", 1),

    ("plugin", "placeholder published under the wrong key", PLG_COMPUTE, PLUGIN_PKG,
     "\t\ttplKeyURL:   serviceURL,", '\t\t"self-url":   serviceURL,',
     "TestProcessPublishesResolvablePlaceholders", 1),

    # The whole point of a per-consumer token: the ingest handler takes an
    # event's `source` from the `tenant` claim, so one claim shared across
    # publishers means every alert is attributed to whichever consumer the
    # claim names, and a channel's `sources:` allowlist stops meaning what
    # it says. Invisible to a single-publisher smoke.
    ("plugin", "every consumer's token carries the same tenant", PLG_COMPUTE, PLUGIN_PKG,
     "\teventToken, err := mintEventJWT(signingKey, stackName, p.cfg.Project, eventTTL)",
     "\teventToken, err := mintEventJWT(signingKey, resName, p.cfg.Project, eventTTL)",
     "TestTokensAreScopedPerConsumer", 1),

    # Restores the pre-2026-11-23 behaviour. It is a cold-start deadlock
    # once a sibling COMPONENT can be a consumer: on a first provision the
    # notifier's Lambda does not exist yet, so every publisher in the stack
    # fails — including on the provision that creates the notifier.
    ("plugin", "registration failure fails the deploy again", PLG_COMPUTE, PLUGIN_PKG,
     "\t\tif err := p.pushRegister(ctx.Context(), registrationURL, registerToken, record); err != nil {\n"
     "\t\t\tif p.cfg.Progress != nil {\n"
     "\t\t\t\tp.cfg.Progress.Error(\"compute-process\", fmt.Sprintf(\n"
     "\t\t\t\t\t\"tenant %q not pre-registered at %s after %d attempts: %v — wiring injected anyway; "
     "the tenant row is created on its first event\",\n"
     "\t\t\t\t\tstackName, serviceURL, maxAttempts, err,\n"
     "\t\t\t\t))\n\t\t\t}\n\t\t} else if p.cfg.Progress != nil {\n"
     "\t\t\tp.cfg.Progress.Info(\"compute-process\", fmt.Sprintf(\"registered tenant %q at %s\", stackName, serviceURL))\n\t\t}",
     "\t\tif err := p.pushRegister(ctx.Context(), registrationURL, registerToken, record); err != nil {\n"
     "\t\t\treturn nil, err\n\t\t}",
     "TestRegistrationFailureStillInjectsWiring", 1),

    # The other side of that line, and the one that must NOT soften:
    # unresolvable wiring hard-fails. No URL means the publisher can never
    # alert anyone, and a notifier that silently does not notify is the
    # worst outcome available.
    ("plugin", "unresolvable service URL warns instead of failing", PLG_COMPUTE, PLUGIN_PKG,
     "\t\tif perr != nil {\n"
     '\t\t\treturn nil, errors.Wrapf(errors.Errorf("%v; %v", err, perr), "component %q unable to resolve service URL", resName)\n\t\t}',
     "\t\t_ = perr",
     "TestUnresolvableWiringStillFailsTheDeploy", 1),

    # ------------------------------------------------------- secret-env wire
    # Schema() is the component's published API and it is two plain maps
    # with nothing keeping them consistent. Both ways they drift are
    # silent at deploy time.

    # Core dual-uses ComponentAllowedOverrides as the allowed-top-level-
    # keys check, so a bound key that is not on it is refused at PARSE
    # time with "unknown or disallowed top-level key" — the operator
    # cannot write the line, and the binding can never fire.
    ("plugin", "secret bound to a key the operator cannot write", PLG_MAIN, PLG_CMD_PKG,
     '\t\t\t\t"migrationToken",\n', "",
     "TestSecretEnvKeysAreOperatorWritable", 1),

    ("plugin", "two config keys bound to one env var", PLG_MAIN, PLG_CMD_PKG,
     '"migrationToken": "ADMIN_MIGRATION_TOKEN"', '"migrationToken": "SERVICE_JWT_SECRET"',
     "TestSecretEnvVarNamesAreSane", 1),

    # The cross-module one, and the only mutation here that names its
    # test's module explicitly. A bound secret arrives as a
    # SecretsManager ARN; a service that reads it with a bare os.Getenv
    # compares against the ARN string forever, logs nothing, and looks
    # exactly like a working deploy. Live-caught twice already —
    # signingKey on backup-smoke-1d 2026-11-14, then
    # NOTIFIER_OPERATOR_PASSWORD on the first backup.simple-forge.com
    # login 2026-11-18.
    ("plugin", "bound secret read as raw env by the service", SVC_MAIN, PLG_CMD_PKG_XMOD,
     '\t\tadminToken, rErr := resolveAWSSecretARN(ctx, "ADMIN_MIGRATION_TOKEN", rawAdminToken)',
     "\t\tadminToken, rErr := rawAdminToken, error(nil)",
     "TestSecretEnvVarsAreResolvedByTheService", 1),

    # ------------------------------------------------------- goembedbadmin
    # The migration endpoint reads every key out of S3 and upserts it
    # into the live store, and it is deliberately NOT behind the service
    # JWT. The three checks at the top of Migrate are its entire access
    # control.
    ("goembedbadmin", "migration token compare accepts anything", ADMIN, ADMIN_PKG,
     "[]byte(c.AdminToken)) != 1 {", "[]byte(c.AdminToken)) == -1 {",
     "TestMigrate_WrongOrMissingToken_Is401", 1),

    # The other direction: a compare that rejects a correct token would
    # make the cutover impossible, and "my token is wrong" is the first
    # thing an operator would believe.
    ("goembedbadmin", "migration token compare rejects everything", ADMIN, ADMIN_PKG,
     "[]byte(c.AdminToken)) != 1 {", "[]byte(c.AdminToken)) != -1 {",
     "TestMigrate_MatchingToken_PassesAuth", 1),

    # Removing the opt-in gate does not open the route to anyone with a
    # token — it opens it to a request with NO header at all, because an
    # empty configured token and an empty header compare equal. So the
    # gate is not politeness about 404-vs-401; it is the thing standing
    # between an unconfigured deploy and an unauthenticated migration.
    ("goembedbadmin", "opt-in gate removed", ADMIN, ADMIN_PKG,
     '\tif c.AdminToken == "" {\n'
     '\t\twriteErr(w, http.StatusNotFound, "migration endpoint disabled (ADMIN_MIGRATION_TOKEN unset)")\n'
     "\t\treturn\n\t}\n",
     "",
     "TestMigrate_NoTokenConfigured_Is404", 1),

    # The build stamp. Three guards, and the surface that matters is
    # /healthz: it is the only probe a post-deploy smoke can reach with
    # no credential at all, which is the whole reason the field exists.
    ("session", "healthz stops reporting the build", HEALTHZ, API_PKG,
     '\t\t\t"version": version,\n', "",
     "TestHealthz_CarriesTheBuildAndStillSaysOK", 1),

    # The status field is what the Lambda health check and
    # lambda_runtime_test.go match on, and renaming it would leave a
    # 200 with a plausible-looking body — a probe that passes while
    # saying nothing.
    ("session", "healthz stops saying ok", HEALTHZ, API_PKG,
     '"status":  "ok",', '"state":  "ok",',
     "TestHealthz_CarriesTheBuildAndStillSaysOK", 1),

    ("session", "session probe stops reporting the build", SESSION, API_PKG,
     '\t\t"version": c.Version,\n', "",
     "TestSession_ReportsTheBuildVersion", 1),

    # And the two wires. Both are in main.go and NEITHER is visible to a
    # handler test: every test in internal/api constructs its own
    # handler, so all of them pass with main.go never passing `version`
    # at all. That is the exact shape of the bug this repo has shipped
    # twice (`signingKey` as a bare ARN, then
    # NOTIFIER_OPERATOR_PASSWORD) — a value present, correct, and read
    # by nothing, logging identically to a working deploy. Hence a
    # binary test.
    ("session", "healthz wired without the version", SVC_MAIN, SVC_CMD_PKG,
     "mux.Get(\"/healthz\", api.Healthz(version))",
     "mux.Get(\"/healthz\", api.Healthz(\"\"))",
     "TestBinaryReportsItsBuildOnHealthzAndSession", 1),

    ("session", "session wired without the version", SVC_MAIN, SVC_CMD_PKG,
     "\t\tVersion: version,\n", "",
     "TestBinaryReportsItsBuildOnHealthzAndSession", 1),

    # The negative control inside that binary test, which exists so the
    # two assertions above cannot pass by every path answering the same
    # body. It needs an entry of its own because P2 had to REWRITE it:
    # it used to assert "an unknown path does not return 200", and the
    # SPA fallback made that false on purpose (an extension-less path
    # outside /api/ is now answered with the shell and a 200, which is
    # what makes a deep link survive a reload). The control now asserts
    # on the BODY instead, and this mutation is what proves the new form
    # still bites: wire the version document onto the catch-all and the
    # control must go red.
    #
    # ui.Handler(spaFS) is kept as a discarded call rather than deleted,
    # because dropping it leaves spaFS unused and the harness reports
    # INVALID instead of telling us anything.
    ("session", "the build stamp served on every path", SVC_MAIN, SVC_CMD_PKG,
     "mux.Handle(\"/*\", ui.Handler(spaFS))",
     "mux.Handle(\"/*\", api.Healthz(version))\n\t\t_ = ui.Handler(spaFS)",
     "TestBinaryReportsItsBuildOnHealthzAndSession", 1),

    # ------------------------------------------------------------- mongox
    # go-embedb grants ONE write lease per tenant and classifies every
    # DDL op — createIndexes included — as RMW, so a non-owner replica
    # is refused with NotWritablePrimary(10107). On Lambda the refusal
    # is a dead end rather than a "retry at the primary": each exec env
    # is its own VM with no inbound path, so every slot advertises
    # 127.0.0.1:0 and the `primary` hint can never be dialled.
    #
    # MongoStore.EnsureIndexes creates two TTL indexes and main.go
    # os.Exit(2)s on failure. That exact shape took sc-component-backup
    # down for over an hour on 2026-11-24: every non-owner env died
    # ~880ms into init, Lambda answered the resulting 502 by spawning
    # another env, and the loop reached five slots and epoch 43 without
    # self-healing. The notifier was green only because its traffic has
    # never driven concurrency above one — not a property worth
    # depending on.
    #
    # Mutated in BOTH directions because both are live failure modes
    # that look nothing alike in production: swallow-nothing is the
    # outage above, swallow-everything hides an IndexOptionsConflict (a
    # changed expireAfterSeconds) behind a WARN and boots with the TTL
    # sweep silently on the old spec.
    #
    # NOT covered here: EnsureIndexes dropping the mongox call entirely.
    # There is no honest unit test for it — the storage tests run
    # against a real embedded go-embedb, which is always its own lease
    # owner, so no fixture can make CreateOne return 10107. An entry
    # without a test that can catch it would land as NOT CAUGHT and
    # teach the next reader to ignore this harness.
    ("mongox", "NotWritablePrimary treated as fatal again (the outage)", MONGOX, MONGOX_PKG,
     "\tif IsNotWritablePrimary(err) {",
     "\tif false {",
     "TestTolerateNotWritablePrimary", 1),

    ("mongox", "every index error swallowed, not just 10107", MONGOX, MONGOX_PKG,
     "\tif IsNotWritablePrimary(err) {",
     "\tif err != nil {",
     "TestTolerateNotWritablePrimary", 1),

    # The wire code itself. 10107 is owned by go-embedb's
    # handlererrors.ErrNotWritablePrimary, not by this package, so the
    # test asserts it against a LITERAL — a fixture built from this
    # const would move with it and prove only self-consistency.
    ("mongox", "wire code drifts off 10107", MONGOX, MONGOX_PKG,
     "const codeNotWritablePrimary = 10107",
     "const codeNotWritablePrimary = 10108",
     "TestCodeMatchesWireSpec|TestIsNotWritablePrimary", 1),

    # ------------------------------------------- registry: the seed guard
    # The second instance of the same fault, and the one that actually
    # crash-looped this service: Seed's PutChannel is an upsert, which
    # go-embedb classifies RMW, so every Lambda environment that did not
    # hold the write lease died in init. Live-caught 2026-11-24 16:21Z,
    # five dead boots in the first minute after deploy.
    #
    # Both directions again. The `&& false` / `|| err != nil` shapes are
    # deliberate rather than deleting the call: dropping the mongox use
    # entirely leaves an unused import, so the package fails to BUILD and
    # the mutant would be reported as caught by a compile error rather
    # than by the assertion that matters.
    ("registry", "non-owner seed fatal again (the notifier's own outage)", REG, REG_PKG,
     "\t\t\tif mongox.IsNotWritablePrimary(err) {",
     "\t\t\tif mongox.IsNotWritablePrimary(err) && false {",
     "TestSeed_NonLeaseOwnerWarnsAndBoots", 1),

    ("registry", "every seed error swallowed, not just 10107", REG, REG_PKG,
     "\t\t\tif mongox.IsNotWritablePrimary(err) {",
     "\t\t\tif err != nil || mongox.IsNotWritablePrimary(err) {",
     "TestSeed_OtherPutErrorsStayFatal", 1),

    # ------------------------------------------------------- event tokens
    # The revocation cut-off is the only way to retire event tokens
    # without rotating the signingKey that also KEKs channel credentials.
    ("session", "event token revocation cut-off ignored", "service/internal/api/event_token.go", API_PKG,
     "\treturn c.IssuedAt == nil || c.IssuedAt.Time.Before(p.MinIssuedAt)",
     "\treturn false",
     "TestEventTokenRevocationCutoff", 1),

    # Refresh must only renew an event token: a register token renewed
    # into an event token widens what a 60-second credential can do.
    ("session", "refresh accepts any op", "service/internal/api/event_token.go", API_PKG,
     "\t\tif c == nil || c.Op != OpEvent {",
     "\t\tif c == nil {",
     "TestEventTokenRefreshRefusesOtherOps", 1),

    # When X-SC-Authorization is present it is the only app credential.
    ("session", "invalid X-SC-Authorization falls back to Authorization", JWTMW, API_PKG,
     '\t\t\treturn strings.TrimPrefix(v, "Bearer ")\n\t\t}\n\t\treturn ""\n\t}',
     '\t\t\treturn strings.TrimPrefix(v, "Bearer ")\n\t\t}\n\t}',
     "TestAppAuthHeader", 1),

    # A literal channel credential left in NOTIFIER_CHANNELS travels as
    # plain env next to its secret-env copy.
    ("plugin", "channel credential left in the plain channels env", PLG_CHANNELS, PLUGIN_PKG,
     '\t\t\tdelete(ch, "token")\n', "",
     "TestSplitChannelSecretsMovesLiteralCredentialsOut", 1),

    # eventTokenTTL must reach the service, or refreshed tokens silently
    # get the default lifetime.
    ("plugin", "eventTokenTTL not forwarded to the service", PLG_MAIN, PLG_CMD_PKG,
     '"event-token-ttl":               eventTTL.String(),',
     '"event-token-ttl":               fmt.Sprint(eventTTL > 0 && false),',
     "TestPreProvisionTpl_ForwardsAndValidatesEventTokenTTL", 1),

    # ------------------------------------------------------- deregistration
    # A publisher may retire only its own tenant row.
    ("session", "deregister accepts another stack's token", "service/internal/api/tenants_deregister.go", API_PKG,
     '&& claims.Tenant != "" && claims.Tenant == stack', "",
     "TestTenantsDeregister_ScopedToTheOwnStack", 1),

    ("session", "deregister accepts any op for the own stack", "service/internal/api/tenants_deregister.go", API_PKG,
     "\treturn (claims.Op == OpRegister || claims.Op == OpDeregister) && claims.Tenant",
     "\treturn claims.Tenant",
     "TestTenantsDeregister_ScopedToTheOwnStack", 1),

    # ------------------------------------------------------------- tenantkey
    # Per-project signing keys: a tenant op (register, deregister, event)
    # carries tenant and project claims and verifies against
    # HMAC-SHA256(master, "sc-project-key/v1:" + project), never the master
    # unless acceptLegacyTenantKey is on. The golden vector pins api/ and
    # service/ to the same derivation. A tenant is bound to the project of its
    # first project-key op (register, deregister or lazy registration on an
    # event); another project's valid token is a 403, legacy tokens never bind,
    # and an operator deregister unbinds.
    ("tenantkey", 'api derivation label changed', 'api/project_key.go', '.',
     'const ProjectKeyLabel = "sc-project-key/v1:"',
     'const ProjectKeyLabel = "sc-project-key/v2:"',
     '^(TestProjectSigningKey_GoldenVector)$', 1),

    ("tenantkey", 'service derivation ignores the project', 'service/internal/api/project_key.go', './internal/api/',
     'm.Write([]byte(projectKeyLabel + project))',
     'm.Write([]byte(projectKeyLabel))',
     '^(TestProjectSigningKey_GoldenVector|TestTenantToken_OtherProjectsKeyRejected)$', 1),

    ("tenantkey", 'service derivation label changed', 'service/internal/api/project_key.go', './cmd/notifier/',
     'const projectKeyLabel = "sc-project-key/v1:"',
     'const projectKeyLabel = "sc-project-key/v2:"',
     '^(TestProjectKey_Wire)$', 1),

    ("tenantkey", 'tenant op verified with the master key', 'service/internal/api/signing_keys.go', './internal/api/',
     'return projectSigningKey(k.Tenant, c.Project), nil',
     'return k.Tenant, nil',
     '^(TestTenantToken_ProjectKeyAccepted|TestTenantToken_MasterSignedOnlyWithLegacyFlag)$', 1),

    ("tenantkey", 'tenant op key derived from the tenant claim', 'service/internal/api/signing_keys.go', './internal/api/',
     'return projectSigningKey(k.Tenant, c.Project), nil',
     'return projectSigningKey(k.Tenant, c.Tenant), nil',
     '^(TestTenantToken_ProjectKeyAccepted)$', 1),

    ("tenantkey", 'legacy fallback ignores the flag', 'service/internal/api/signing_keys.go', './internal/api/',
     'if !k.AcceptLegacyTenant || !tenantOps[claims.Op] ||',
     'if !tenantOps[claims.Op] ||',
     '^(TestTenantToken_MasterSignedOnlyWithLegacyFlag)$', 1),

    ("tenantkey", 'legacy fallback refuses project-less tokens', 'service/internal/api/signing_keys.go', './internal/api/',
     'errors.Is(err, jwt.ErrTokenSignatureInvalid) || errors.Is(err, errNoProject)',
     'errors.Is(err, jwt.ErrTokenSignatureInvalid)',
     '^(TestTenantToken_MasterSignedOnlyWithLegacyFlag)$', 1),

    ("tenantkey", 'missing tenant claim not rejected', 'service/internal/api/signing_keys.go', './internal/api/',
     'if c.Tenant == "" {',
     'if false {',
     '^(TestTenantToken_MissingTenantRejected)$', 1),

    ("tenantkey", 'missing project claim not rejected', 'service/internal/api/signing_keys.go', './internal/api/',
     'if c.Project == "" {',
     'if false {',
     '^(TestTenantToken_MissingProjectRejected)$', 1),

    ("tenantkey", 'binding not enforced', 'service/internal/api/tenant_binding.go', './internal/api/',
     'if c.legacy || bound == "" || bound == c.Project {',
     'if true {',
     '^(TestBinding_OtherProjectRejected|TestBinding_SoftDeleteKeepsBinding)$', 1),

    ("tenantkey", 'legacy token held to the binding', 'service/internal/api/tenant_binding.go', './internal/api/',
     'if c.legacy || bound == "" || bound == c.Project {',
     'if bound == "" || bound == c.Project {',
     '^(TestBinding_LegacyDoesNotBind)$', 1),

    ("tenantkey", 'legacy token binds', 'service/internal/api/tenant_binding.go', './internal/api/',
     '\tif c.legacy {\n\t\treturn ""',
     '\tif false {\n\t\treturn ""',
     '^(TestBinding_LegacyDoesNotBind)$', 1),

    ("tenantkey", 'main ignores SERVICE_ACCEPT_LEGACY_TENANT_KEY', 'service/cmd/notifier/main.go', './cmd/notifier/',
     'api.ParseAcceptLegacyTenantKey(os.Getenv("SERVICE_ACCEPT_LEGACY_TENANT_KEY"))',
     'api.ParseAcceptLegacyTenantKey("")',
     '^(TestProjectKey_Wire)$', 1),

    ("tenantkey", 'event token refresh signs with the master', 'service/internal/api/event_token.go', './internal/api/',
     'key := projectSigningKey(p.SigningKey, c.Project)',
     'key := p.SigningKey',
     '^(TestEventTokenRefresh_SignsWithProjectKey)$', 1),

    ("tenantkey", 'event token refresh upgrades a legacy token', 'service/internal/api/event_token.go', './internal/api/',
     'if c.legacy {\n\t\t\tkey = p.SigningKey',
     'if false {\n\t\t\tkey = p.SigningKey',
     '^(TestEventTokenRefresh_LegacyStaysLegacy)$', 1),

    ("tenantkey", 'event token refresh drops the project', 'service/internal/api/event_token.go', './internal/api/',
     'MintEventToken(key, c.Tenant, c.Project, p.ttl(), p.now())',
     'MintEventToken(key, c.Tenant, "", p.ttl(), p.now())',
     '^(TestEventTokenRefresh_SignsWithProjectKey)$', 1),

    ("tenantkey", 'minted event token omits the project', 'service/internal/api/event_token.go', './internal/api/',
     'claims["project"] = project',
     '_ = project',
     '^(TestEventTokenRefresh_SignsWithProjectKey)$', 1),

    ("tenantkey", 'register skips the binding check', 'service/internal/api/tenants_register.go', './internal/api/',
     '\t\tif !tenantProjectAllowed(w, claims, existing.Project) {\n\t\t\treturn\n\t\t}\n',
     '',
     '^(TestBinding_OtherProjectRejected)$', 1),

    ("tenantkey", 'register does not bind', 'service/internal/api/tenants_register.go', './internal/api/',
     'record.Project = claims.bindProject()',
     'record.Project = ""',
     '^(TestBinding_FirstRegisterBinds)$', 1),

    ("tenantkey", 'register keeps the body project', 'service/internal/api/tenants_register.go', './internal/api/',
     'record.Project = existing.Project',
     '_ = existing.Project',
     '^(TestBinding_FirstRegisterBinds)$', 1),

    ("tenantkey", 'deregister skips the binding check', 'service/internal/api/tenants_deregister.go', './internal/api/',
     '\t\t\tif !tenantProjectAllowed(w, claims, rec.Project) {\n\t\t\t\treturn\n\t\t\t}\n',
     '',
     '^(TestBinding_OtherProjectRejected)$', 1),

    ("tenantkey", 'deregister does not bind', 'service/internal/api/tenants_deregister.go', './internal/api/',
     'rec.Project = claims.bindProject()',
     'rec.Project = ""',
     '^(TestBinding_FirstDeregisterBinds)$', 1),

    ("tenantkey", 'operator deregister keeps the binding', 'service/internal/api/tenants_deregister.go', './internal/api/',
     '\t\t\trec.Project = ""\n\t\t} else {',
     '\t\t} else {',
     '^(TestBinding_OperatorDeregisterUnbinds)$', 1),

    ("tenantkey", 'ingest skips the binding check', INGEST, API_PKG,
     '\t\tif !tenantProjectAllowed(w, claims, row.rec.Project) {\n\t\t\treturn\n\t\t}\n',
     '',
     '^(TestBinding_OtherProjectRejected)$', 1),

    ("tenantkey", 'ingest binding lookup fails open', INGEST, API_PKG,
     'if row.err != nil && !claims.legacy {',
     'if false {',
     '^(TestBinding_EventLookupFailureFailsClosed)$', 1),

    ("tenantkey", 'ingest lookup failure fails legacy events', INGEST, API_PKG,
     'if row.err != nil && !claims.legacy {',
     'if row.err != nil {',
     '^(TestBinding_EventLookupFailureFailsClosed|TestEventsIngest_TenantStoreFailureDoesNotFailTheEvent)$', 1),

    ("tenantkey", 'lazy registration does not bind', INGEST, API_PKG,
     '\t\trecord.Project = project\n',
     '\t\t_ = project\n',
     '^(TestBinding_FirstEventBinds)$', 1),

    ("tenantkey", 'lazy registration binds a legacy token', INGEST, API_PKG,
     'ensureTenant(r.Context(), tenants, ev.Source, row, claims.bindProject(), receipt)',
     'ensureTenant(r.Context(), tenants, ev.Source, row, claims.Project, receipt)',
     '^(TestBinding_LegacyDoesNotBind)$', 1),

    ("tenantkey", 'plugin tokens drop the project claim', PLG_COMPUTE, PLUGIN_PKG,
     'claims["project"] = project',
     '_ = project',
     '^(TestMintRegisterJWT|TestMintEventJWTIsBoundedAndScoped)$', 1),

    ("tenantkey", 'plugin mints an empty project claim', PLG_COMPUTE, PLUGIN_PKG,
     'if project != "" {\n\t\tclaims["project"]',
     'if true {\n\t\tclaims["project"]',
     '^(TestMintTokensOmitAnEmptyProject|TestPreDestroy_NoProjectNameOmitsProjectClaim)$', 1),

    ("tenantkey", 'event token ignores the project', PLG_COMPUTE, PLUGIN_PKG,
     'mintEventJWT(signingKey, stackName, p.cfg.Project, eventTTL)',
     'mintEventJWT(signingKey, stackName, "", eventTTL)',
     '^(TestProcessMintsTheProjectClaim)$', 1),

    ("tenantkey", 'register token ignores the project', PLG_COMPUTE, PLUGIN_PKG,
     'mintRegisterJWT(signingKey, stackName, p.cfg.Project, registerJWTTTL)',
     'mintRegisterJWT(signingKey, stackName, "", registerJWTTTL)',
     '^(TestProcessMintsTheProjectClaim)$', 1),

    ("tenantkey", 'compute ignores the header project', PLG_MAIN, PLG_CMD_PKG,
     'Project:       req.GetHeader().GetProjectName(),',
     'Project:       "",',
     '^(TestProcessorConfig_ProjectFromHeader)$', 1),

    ("tenantkey", 'deregister ignores the header project', 'plugin/internal/deregister.go', PLUGIN_PKG,
     'deregisterOne(ctx, stack, req.GetHeader().GetProjectName(), u, raw, NewSecretResolver(req.GetHeader()))',
     'deregisterOne(ctx, stack, "", u, raw, NewSecretResolver(req.GetHeader()))',
     '^(TestPreDestroy_DeregistersConsumerWithTokenForThatStackOnly)$', 1),
    # ------------------------------------------------------- project key
    ("projectkey", "project key resolved but not used", PLG_PROJKEY, PLUGIN_PKG,
     "\tif found {\n\t\treturn v, true, nil\n\t}\n",
     "\tif found && false {\n\t\treturn v, true, nil\n\t}\n",
     "TestTenantSigningKey_UsesProjectKeyWhenCoreHasIt", 1),

    ("projectkey", "deregister ignores the project key", PLG_DEREG, PLUGIN_PKG,
     "\tsigningKey, _, err := TenantSigningKey(ctx, resolve, u.GetResourceName(), project, signingKey)\n",
     "\t_, _, err := TenantSigningKey(ctx, resolve, u.GetResourceName(), project, signingKey)\n",
     "TestTenantSigningKey_UsesProjectKeyWhenCoreHasIt", 1),

    ("projectkey", "consumer tokens ignore the project key", PLG_COMPUTE, PLUGIN_PKG,
     "\tsigningKey, perProject, resolveErr := TenantSigningKey(ctx.Context(), p.cfg.ResolveSecret, resName, p.cfg.Project, signingKey)\n",
     "\t_, perProject, resolveErr := TenantSigningKey(ctx.Context(), p.cfg.ResolveSecret, resName, p.cfg.Project, signingKey)\n",
     "TestProcess_SignsConsumerTokensWithProjectKey", 1),

    # The retry and its classification, mutated one layer at a time. These
    # exist because the ABSENCE of the retry was invisible for the life of
    # the per-project key: no test ever gave the plugin a transient SCCore,
    # so a core that merely blipped read as a key the operator never sealed
    # — and the deploy then told them to declare a provision-only setting.
    ("projectkey", "a failed read falls back to signingKey", PLG_PROJKEY, PLUGIN_PKG,
     "\tif err != nil {\n\t\treturn \"\", false, errors.Wrapf(err, \"could not read the project key %q from SC core\", ref)\n\t}\n",
     "\tif err != nil {\n\t\treturn signingKey, false, nil\n\t}\n",
     "^(TestResolveSecret_ExhaustedRetriesAreAnError|TestResolveSecret_UndialableCoreIsAnError)$", 1),

    ("projectkey", "the resolve is not retried at all", PLG_PROJKEY, PLUGIN_PKG,
     "\tfor attempt := 1; attempt <= maxResolveAttempts; attempt++ {\n",
     "\tfor attempt := 1; attempt <= 1; attempt++ {\n",
     "^(TestResolveSecret_RetriesTransientThenSucceeds)$", 1),

    ("projectkey", "every gRPC code is retryable", PLG_PROJKEY, PLUGIN_PKG,
     "\t\tcase !retryableResolveCode(status.Code(err)):\n",
     "\t\tcase false:\n",
     "^(TestResolveSecret_PermissionDeniedIsNotRetried)$", 1),

    ("projectkey", "an unreadable key does not fail ComputeProcess", PLG_COMPUTE, PLUGIN_PKG,
     "\t\treturn nil, errors.Wrapf(resolveErr, \"component %q could not read its project key\", resName)\n",
     "\t\tresolveErr = nil\n",
     "^(TestProcess_UnreadableProjectKeyHardFails)$", 1),

    ("projectkey", "deregister discards the read error", PLG_DEREG, PLUGIN_PKG,
     "\t\treturn 0, err\n\t}\n\tif signingKey == \"\" {\n",
     "\t\terr = nil\n\t}\n\tif signingKey == \"\" {\n",
     "^(TestResolveSecret_DeregisterSurfacesAnUnreadableKey)$", 1),

    # ---------------------------------------------------------------- routes
    # P1's guards. The group's centre of gravity is the DoD: with no
    # routes and no defaults configured, behaviour must stay what it was
    # before routing existed. Several entries below mutate a default or a
    # gate in the direction that would make an unconfigured notifier
    # start delivering (or stop delivering) something.

    ("routes", "fallback floor error -> warning", ROUTER, EVENTS,
     "const DefaultFallbackMinSeverity = channel.SeverityError",
     "const DefaultFallbackMinSeverity = channel.SeverityWarning",
     "^(TestDefaultChannelHasItsOwnFloor)$", 1),

    ("routes", "severity ceiling ignored", ROUTER, EVENTS,
     "\tif r.MaxSeverity != \"\" && channel.SeverityRank(ev.Severity) > channel.SeverityRank(r.MaxSeverity) {",
     "\tif false {",
     "^(TestSeverityCeiling)$", 1),

    ("routes", "absent label passes the gate", ROUTER, EVENTS,
     "\t\tif !ok {\n\t\t\treturn false, fmt.Sprintf(\"label %q required by %s is absent from the event\", k, r.describe())\n\t\t}\n",
     "\t\tif !ok {\n\t\t\tcontinue\n\t\t}\n",
     "^(TestLabelMatching)$", 1),

    ("routes", "label reason iterated in map order", ROUTER, EVENTS,
     "\tfor _, k := range sortedKeys(r.Labels) {",
     "\tfor k := range r.Labels {",
     "^(TestLabelReasonIsDeterministic)$", 1),

    ("routes", "stop does not end evaluation", ROUTER, EVENTS,
     "\t\tif rt.Stop {\n\t\t\tbreak\n\t\t}\n", "\t\tif false {\n\t\t\tbreak\n\t\t}\n",
     "^(TestStopEndsEvaluation)$", 1),

    ("routes", "overlapping routes deliver twice", ROUTER, EVENTS,
     "\t\t\tif _, dup := claimed[c]; dup {\n\t\t\t\tcontinue\n\t\t\t}\n",
     "\t\t\tif false {\n\t\t\t\tcontinue\n\t\t\t}\n",
     "^(TestOverlappingRoutesDeliverOncePerChannel)$", 1),

    # The fallback firing when something DID match is the storm this
    # component exists to prevent: every routed event would also reach
    # the catch-all.
    ("routes", "fallback fires even when a route matched", ROUTER, EVENTS,
     "\tif !eval.Matched && table.Defaults.Configured() {",
     "\tif table.Defaults.Configured() {",
     "^(TestDefaultChannelOnlyWhenNothingMatched)$", 1),

    ("routes", "last cooldown override wins", ROUTER, EVENTS,
     "\t\tif rt.Cooldown != nil && eval.Cooldown == nil {",
     "\t\tif rt.Cooldown != nil {",
     "^(TestRouteCooldownOverrideFirstMatchWins)$", 1),

    # The optimistic-concurrency pair. A stale write accepted here is a
    # lost update: the SPA's save silently discards a table the operator
    # (or a concurrent boot) already replaced.
    ("routes", "stale route write accepted", BLOB, EVENTS,
     "\tif expectVersion >= 0 && current.Version != expectVersion {\n\t\treturn false, nil\n\t}\n\t// The new stamp is derived from what is STORED",
     "\tif false {\n\t\treturn false, nil\n\t}\n\t// The new stamp is derived from what is STORED",
     "^(TestPutRoutesRefusesStaleVersion)$", 1),

    ("routes", "version stamped from the caller's copy", BLOB, EVENTS,
     "\tdoc.Version = current.Version + 1\n\treturn true, b.putJSON(ctx, b.key(keyRoutes), doc)",
     "\tdoc.Version++\n\treturn true, b.putJSON(ctx, b.key(keyRoutes), doc)",
     "^(TestPutRoutesUnconditional|TestPutRoutesStampsVersion)$", 1),

    ("routes", "reserved -legacy suffix allowed", ROUTING_DOC, EVENTS,
     "strings.HasSuffix(r.Name, LegacyRouteSuffix)", "false",
     "^(TestRouteRecordValidate)$", 1),

    ("routes", "dangling channel reference allowed", ROUTING_DOC, EVENTS,
     "\t\t\tif _, ok := knownChannels[c]; !ok {",
     "\t\t\tif false {",
     "^(TestValidateRouteTableCrossRuleInvariants)$", 1),

    ("routes", "duplicate route names allowed", ROUTING_DOC, EVENTS,
     "\t\tif _, dup := seen[r.Name]; dup {",
     "\t\tif false {",
     "^(TestValidateRouteTableCrossRuleInvariants)$", 1),

    ("routes", "floor with no fallback channel accepted", ROUTING_DOC, EVENTS,
     "\t\tif d.MinSeverity != \"\" {", "\t\tif false {",
     "^(TestValidateDefaults)$", 1),

    # Registry: the managed-vs-SPA ownership rules. A declaration that
    # does not win is config an operator wrote that the service ignores.
    ("routes", "declarative routes do not come first", REG_ROUTING, REG_PKG,
     "\tfor _, rec := range spa {\n\t\tif _, taken := declared[rec.Name]; taken {\n\t\t\tcontinue\n\t\t}\n\t\tnext = append(next, rec)\n\t}\n",
     "\tnext = append(spa, next...)\n\tfor _, rec := range spa {\n\t\tif _, taken := declared[rec.Name]; taken {\n\t\t\tcontinue\n\t\t}\n\t}\n",
     "^(TestSeedRoutingPutsManagedRulesFirst)$", 1),

    ("routes", "unchanged table rewritten on every boot", REG_ROUTING, REG_PKG,
     "\tif routingUnchanged(doc.Routes, next) {", "\tif false {",
     "^(TestSeedRoutingSkipsTheWriteWhenUnchanged)$", 1),

    ("routes", "an SPA-set fallback is cleared when none is declared", REG_ROUTING, REG_PKG,
     "\t\tif !doc.Managed || (doc.Channel == \"\" && doc.MinSeverity == \"\") {",
     "\t\tif doc.Channel == \"\" && doc.MinSeverity == \"\" {",
     "^(TestSeedDefaultsLeavesAnSPASetFallbackAlone)$", 1),

    ("routes", "an unevaluable route is evaluated anyway", REG_ROUTING, REG_PKG,
     "\t\t\tr.log.Errorf(\"route %q is not evaluable and is skipped: %v\", rec.Name, err)\n\t\t\tcontinue\n",
     "\t\t\tr.log.Errorf(\"route %q is not evaluable and is skipped: %v\", rec.Name, err)\n",
     "^(TestRoutingDropsAnUnevaluableRuleLoudly)$", 1),

    ("routes", "legacy rules are not flagged legacy", REG_ROUTING, REG_PKG,
     "\t\trt.Legacy = true\n", "\t\trt.Legacy = false\n",
     "^(TestRoutingWithNothingConfiguredIsChannelsOnly)$", 1),

    # Trap 19: validity is not authorization. Every publisher stack in
    # the fleet holds a valid `event` token for this service, and the
    # routing table names every channel and source filter configured.
    # All FIVE guards at once, deliberately: the test asserts 401 on every
    # routing endpoint, so one entry covering the whole surface is a
    # stronger claim than five entries each proving one line.
    ("routes", "routing endpoints readable by any valid token", API_ROUTES, API_PKG,
     "\t\tif !requireOperator(w, r) {\n\t\t\treturn\n\t\t}\n",
     "\t\tif false {\n\t\t\treturn\n\t\t}\n",
     "^(TestRoutingEndpointsRequireAnOperatorToken)$", 5),

    ("routes", "managed route editable from the SPA", API_ROUTES, API_PKG,
     "\t\t\tif _, isManaged := managed[rec.Name]; isManaged {",
     "\t\t\tif false {",
     "^(TestRoutesPutRefusesToEditAManagedRoute)$", 1),

    ("routes", "managed fallback editable from the SPA", API_ROUTES, API_PKG,
     "\t\tif current.Managed {\n\t\t\twriteErr(w, http.StatusConflict, \"the default channel is declared in server.yaml",
     "\t\tif current.Managed && false {\n\t\t\twriteErr(w, http.StatusConflict, \"the default channel is declared in server.yaml",
     "^(TestDefaultsPutRefusesAManagedFallback)$", 1),

    # Plugin: the provision-time gate. A route that reaches the service
    # unvalidated is a green deploy whose alerts go nowhere.
    ("routes", "plugin accepts a dangling channel reference", PLG_MAIN, PLG_CMD_PKG,
     "notifier.RoutingEnvJSON(raw, notifier.DeclaredChannelNames(raw))",
     "notifier.RoutingEnvJSON(raw, nil)",
     "^(TestPreProvisionTpl_RefusesABadRoute)$", 1),

    # `|| true` and `&& false` rather than a bare `false` throughout this
    # group: a replacement that makes the guarded variable unused does not
    # build, and the harness then reports INVALID — a mutation that
    # proved nothing, not a passing guard.
    ("routes", "plugin renders an empty defaults block as {}", PLG_ROUTES, PLUGIN_PKG,
     "\tif declared {", "\tif declared || true {",
     "^(TestNoRoutesIsTheUnchangedBehaviour|TestDefaultsRenderAbsentDeclaredAndCleared)$", 1),

    # Named for what the mutation actually produces: json.Marshal of a nil
    # slice is `null`, not `[]`, which the service's loader would then
    # decode to an empty table — the same end state by luck, through a
    # value no operator wrote. The DoD is an EMPTY env value.
    ("routes", "plugin renders an undeclared route table as null", PLG_ROUTES, PLUGIN_PKG,
     "\tif len(routes) > 0 {", "\tif true {",
     "^(TestNoRoutesIsTheUnchangedBehaviour)$", 1),

    ("routes", "plugin accepts an unresolved placeholder in a route", PLG_ROUTES, PLUGIN_PKG,
     "\t\t\tif strings.Contains(f.value, marker) {",
     "\t\t\tif strings.Contains(f.value, marker) && false {",
     "^(TestRouteWithAnUnresolvedPlaceholderFailsTheDeploy)$", 1),

    ("routes", "plugin label summary iterated in map order", PLG_ROUTES, PLUGIN_PKG,
     "\tsort.Strings(labels)\n", "\t_ = sort.Strings\n",
     "^(TestRoutingEnvJSONIsStableAcrossCalls)$", 1),

    # The boot path. NOTIFIER_ROUTES/NOTIFIER_DEFAULTS are the only way a
    # declaration reaches the service, and an invalid one must stop the
    # boot rather than come up with a table the operator did not write.
    ("routes", "invalid NOTIFIER_ROUTES does not stop the boot", SVC_MAIN, SVC_CMD_PKG,
     "\t\tif r.Name == \"\" {\n\t\t\treturn nil, fmt.Errorf(\"route #%d has no name\", i)\n\t\t}\n",
     "\t\t_ = i\n",
     "^(TestLoadManagedRoutesRejects)$", 1),

    ("routes", "omitted enabled means false", SVC_MAIN, SVC_CMD_PKG,
     "\t\tenabled := r.Enabled == nil || *r.Enabled\n",
     "\t\tenabled := r.Enabled != nil && *r.Enabled\n",
     "^(TestLoadManagedRoutesEnabledDefaultsToTrue)$", 1),

    ("routes", "boot skips route validation", SVC_MAIN, SVC_CMD_PKG,
     "\tif err := events.ValidateRouteTable(records, table, nil); err != nil {\n\t\treturn nil, err\n\t}\n",
     "\t_, _ = records, table\n",
     "^(TestLoadManagedRoutesRejects)$", 1),

    ("routes", "an absent NOTIFIER_DEFAULTS is an empty declaration", SVC_MAIN, SVC_CMD_PKG,
     "\traw := strings.TrimSpace(os.Getenv(\"NOTIFIER_DEFAULTS\"))\n\tif raw == \"\" {\n\t\treturn nil, nil\n\t}\n",
     "\traw := strings.TrimSpace(os.Getenv(\"NOTIFIER_DEFAULTS\"))\n\tif raw == \"\" {\n\t\treturn &events.RoutingDefaults{}, nil\n\t}\n",
     "^(TestLoadRoutingDefaultsAbsentIsNil)$", 1),

    # ------------------------------------------------------------- channels
    # P2's channel surface. Everything here is reachable from the SPA with
    # an operator cookie, which is also what makes it reachable with a
    # PUBLISHER's token if a gate goes missing — see Trap 19 in the routes
    # group above. The credential entries are the other half: a channel
    # that saves cleanly and never delivers, or one whose bot token sits
    # unsealed in object storage, both list as perfectly healthy.

    # All SIX handlers in one entry, same reasoning as the routing matrix:
    # the test asserts 401-unauthenticated / 403-publisher / 2xx-operator on
    # every channel endpoint, so one entry over the whole surface is a
    # stronger claim than six each proving one line.
    ("channels", "channel endpoints readable by any valid token", API_CHANNELS, API_PKG,
     "\t\tif !requireOperator(w, r) {\n\t\t\treturn\n\t\t}\n",
     "\t\tif false {\n\t\t\treturn\n\t\t}\n",
     "^(TestChannelEndpointsRequireAnOperatorToken)$", 6),

    # The status code and the write are separate failures. requireOperator
    # returns a bool, so a handler that rendered the 403 and carried on
    # would satisfy the matrix above while storing the channel, sealing the
    # submitted token and sending the test message.
    ("channels", "a refused channel write reaches the store anyway", API_CHANNELS, API_PKG,
     "\t\tif !requireOperator(w, r) {\n\t\t\treturn\n\t\t}\n",
     "\t\tif !requireOperator(w, r) {\n\t\t\t_ = r\n\t\t}\n",
     "^(TestChannelWritesRefusedBeforeTheStore)$", 6),

    # Read from the DECLARATION, not the stored Managed flag: a replica
    # that never got the go-embedb write lease has the declared name
    # stored WITHOUT the flag, so the stored-record check alone lets the
    # SPA overwrite a server.yaml channel there. Create is a separate
    # entry from update/delete because it keys on the BODY name while the
    # other two key on the path.
    ("channels", "managed channel editable from the SPA (update, delete)", API_CHANNELS, API_PKG,
     "\t\tif _, managed := reg.ManagedNames()[name]; managed {",
     "\t\tif _, managed := reg.ManagedNames()[name]; managed && false {",
     "^(TestChannelWritesRefuseAManagedName)$", 2),

    ("channels", "managed channel re-creatable from the SPA", API_CHANNELS, API_PKG,
     "\t\tif _, managed := reg.ManagedNames()[req.Name]; managed {",
     "\t\tif _, managed := reg.ManagedNames()[req.Name]; managed && false {",
     "^(TestChannelWritesRefuseAManagedName)$", 1),

    # The registry half of the same guard. Mutated to iterate the STORED
    # records instead of the declaration, which is the shape the bug
    # actually takes — an un-seeded declared channel then reads as
    # SPA-owned and the handler gates above have nothing to refuse.
    ("channels", "ManagedNames reads the stored flag, not the declaration", REG_CHANNELS, REG_PKG,
     "\tfor name := range r.managed {", "\tfor name := range map[string]struct{}{} {",
     "^(TestManagedNamesReadsTheDeclarationNotTheStoredFlag)$", 1),

    # An empty plaintext seals to nil, so HasCredential() stays truthful.
    # The mutation is the ORDER, not the check: crypto's Sealer.Seal
    # short-circuits "" as well, so deleting the registry's copy proves
    # nothing (the layered-guard case in the docstring above) — but
    # moving it BELOW the missing-sealer refusal does. A keyless build
    # then cannot create a webhook with no HMAC secret, failing it with
    # an error naming a setting the operator does not need for a
    # credential they never supplied.
    ("channels", "the empty-credential check sits below the keyless refusal", REG_CHANNELS, REG_PKG,
     "\tif plaintext == \"\" {\n\t\treturn nil, nil\n\t}\n\tif r.sealer == nil {",
     "\tif r.sealer == nil {",
     "^(TestSealCredentialWithoutAKeyStillAcceptsNoCredential)$", 1),

    # The three-state credential pointer. The nil arm is the whole reason
    # the field is a pointer, and breaking it is the "every save wipes the
    # token" bug: an operator edits a severity floor and delivery stops.
    ("channels", "an omitted credential wipes the stored one", API_CHANNELS, API_PKG,
     "\t\tcase req.Credential == nil:\n\t\t\trec.Credential = existing.Credential\n",
     "\t\tcase req.Credential == nil:\n",
     "^(TestChannelUpdateCredentialThreeStates)$", 1),

    # The empty-string arm is how a token is REVOKED without deleting the
    # channel and the routes that name it. Mutated to the nil arm's
    # behaviour, which is the bug's real shape: the operator clears the
    # field, the save succeeds, the page shows no credential held because
    # the response is re-rendered from a record that still has one — and
    # the revoked token keeps delivering.
    #
    # NOT mutated to "fall through to the default arm and seal \"\"":
    # SealCredential("") answers nil, so that mutation stores nil too and
    # the test passes. It would report a good guard as decorative.
    ("channels", "an explicit empty credential does not revoke", API_CHANNELS, API_PKG,
     "\t\tcase *req.Credential == \"\":\n\t\t\trec.Credential = nil\n",
     "\t\tcase *req.Credential == \"\":\n\t\t\trec.Credential = existing.Credential\n",
     "^(TestChannelUpdateCredentialThreeStates)$", 1),

    # Sealing belongs to the registry, under registry.CredentialScope.
    # Storing the plaintext is the loud failure; sealing under the
    # handler's own scope is the quiet one — ciphertext the registry's
    # credential() cannot open, so the channel saves, lists as having a
    # credential, and never delivers. Two entries because create and
    # update seal in separate switch statements and a refactor fixes one.
    ("channels", "create stores the credential unsealed", API_CHANNELS, API_PKG,
     "\t\t\trec.Credential = sealed\n\t\t}\n\n\t\tif err := store.PutChannel(r.Context(), rec); err != nil {\n\t\t\tslog.Error(\"channel create failed\"",
     "\t\t\trec.Credential = []byte(*req.Credential)\n\t\t\t_ = sealed\n\t\t}\n\n\t\tif err := store.PutChannel(r.Context(), rec); err != nil {\n\t\t\tslog.Error(\"channel create failed\"",
     "^(TestChannelWriteRendersThroughStatus1)$", 1),

    ("channels", "update stores the credential unsealed", API_CHANNELS, API_PKG,
     "\t\t\trec.Credential = sealed\n\t\t}\n\n\t\tif err := store.PutChannel(r.Context(), rec); err != nil {\n\t\t\tslog.Error(\"channel update failed\"",
     "\t\t\trec.Credential = []byte(*req.Credential)\n\t\t\t_ = sealed\n\t\t}\n\n\t\tif err := store.PutChannel(r.Context(), rec); err != nil {\n\t\t\tslog.Error(\"channel update failed\"",
     "^(TestChannelUpdateCredentialThreeStates)$", 1),

    # A sealing failure means the build has no encryption key. Storing the
    # record anyway produces a channel that lists fine and delivers
    # nothing — and the 500 would have told the operator the write failed.
    ("channels", "a sealing failure stores the channel anyway", API_CHANNELS, API_PKG,
     "\t\t\t\twriteErr(w, http.StatusInternalServerError, err.Error())\n\t\t\t\treturn\n\t\t\t}\n\t\t\trec.Credential = sealed\n",
     "\t\t\t\twriteErr(w, http.StatusInternalServerError, err.Error())\n\t\t\t}\n\t\t\trec.Credential = sealed\n",
     "^(TestChannelWriteSealingFailureIsActionable)$", 2),

    # Every write response is rendered through Status1 — the same
    # projection the list uses — and NOT from the record the handler just
    # built. "Just return what we stored" is the natural refactor and it
    # is the leak: ChannelRecord.Credential carries a `json:"credential"`
    # tag (it has to, it is what gets persisted), so the sealed token
    # lands in the create/update response body. Two entries, because the
    # two handlers render separately.
    ("channels", "the create response renders the stored record", API_CHANNELS, API_PKG,
     "\t\twriteChannelStatus(w, r.Context(), reg, rec.Name, http.StatusCreated)",
     "\t\twriteJSON(w, http.StatusCreated, rec)",
     "^(TestChannelResponsesNeverEchoACredential)$", 1),

    ("channels", "the update response renders the stored record", API_CHANNELS, API_PKG,
     "\t\twriteChannelStatus(w, r.Context(), reg, rec.Name, http.StatusOK)",
     "\t\twriteJSON(w, http.StatusOK, rec)",
     "^(TestChannelResponsesNeverEchoACredential)$", 1),

    # Deleting a channel a route still names leaves a dangling reference,
    # which ValidateRouteTable refuses on the routing side — so the SPA's
    # routing page could not be saved at all until the operator worked out
    # which rule was broken. Managed routes count: those cannot be edited
    # from the SPA, so that state is unrecoverable without a redeploy.
    ("channels", "a referenced channel is deletable", API_CHANNELS, API_PKG,
     "\t\t} else if len(blockers) > 0 {", "\t\t} else if len(blockers) > 0 && false {",
     "^(TestChannelDeleteRefusedWhileReferenced)$", 1),

    # The SSRF gate on a SPA-submitted webhook URL. Link-local carries the
    # cloud metadata endpoint, so a notifier that can be pointed at it is
    # a credential-exfiltration primitive with an operator cookie as the
    # only cost. Private is the deliberate trade-off documented in
    # RefuseInternalIP: expressible in server.yaml, refused over HTTP.
    #
    # The predicate now lives in package `channel` (the import direction
    # makes it reachable from both the validator and the dialler), so
    # these mutate the SHARED DEFINITION — which is the right call per
    # this file's docstring, and it means each one breaks BOTH layers at
    # once. Hence the test regex spans both: the write-time test and the
    # send-time tests must each go red, and if only one does, one layer
    # has stopped using the shared predicate.
    ("channels", "the metadata endpoint is a valid webhook target", DIAL, EVENTS,
     "\tcase ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast():",
     "\tcase false:",
     "^(TestValidateWebhookURLRefusesInternalTargets)$", 1),

    ("channels", "an in-VPC address is accepted over HTTP", DIAL, EVENTS,
     "\tcase ip.IsPrivate():", "\tcase false:",
     "^(TestValidateWebhookURLRefusesInternalTargets)$", 1),

    # Same two mutations, asserted from the OTHER layer's test package.
    # A pair rather than one entry with a wide regex: the harness runs
    # one test package per entry, and these two packages are the two
    # layers. If the send-time half ever stops calling RefuseInternalIP
    # (reimplementing it locally, say), these go NOT CAUGHT while the
    # pair above stays green — which is exactly the drift the shared
    # predicate exists to prevent.
    ("webhook", "metadata endpoint dialable at send time", DIAL, CHAN_PKG,
     "\tcase ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast():",
     "\tcase false:",
     "^(TestRefuseInternalIPClassifies)$", 1),

    ("webhook", "loopback dialable at send time", DIAL, WH_PKG,
     "\tcase ip.IsLoopback():", "\tcase false:",
     "^(TestSendRefusesAHostnameThatResolvesInternally|TestSendToInternalAddressIsRefused|TestDefaultClientRefusesLoopback)$", 1),


    # ----------------------------------------------------------- deliveries
    # The delivery log and its retry button. The whole group is shaped by
    # one rule: a duplicate alert is worse than a late one, so the status,
    # the retryable verdict and the re-queue predicate all live on the
    # SERVER and the SPA renders what it is told.

    ("deliveries", "delivery log readable by any valid token", API_DELIVERIES, API_PKG,
     "\t\tif !requireOperator(w, r) {\n\t\t\treturn\n\t\t}\n",
     "\t\tif false {\n\t\t\treturn\n\t\t}\n",
     "^(TestDeliveryEndpointsRequireAnOperatorToken)$", 2),

    # Retryable is the server's verdict on the button, and only a given-up
    # row has one. Offering it on a pending row invites an operator to
    # reset the counter of a delivery mid-chain, which is how one
    # notification becomes an unbounded number of them.
    ("deliveries", "every row is retryable", API_DELIVERIES, API_PKG,
     "\tcase d.DeliveredAt != nil:\n\t\tv.Status = DeliveryStatusDelivered\n",
     "\tcase d.DeliveredAt != nil:\n\t\tv.Status = DeliveryStatusDelivered\n\t\tv.Retryable = true\n",
     "^(TestDeliveriesListComputesStatusAndRetryable)$", 1),

    # Filters BEFORE the limit. A truncating read makes "show me the
    # given-up rows" mean "the given-up rows among the most recent 100",
    # which on a healthy notifier is none of them — the page would say
    # nothing failed while rows sat failed in the store.
    ("deliveries", "the store truncates before the filters run", API_DELIVERIES, API_PKG,
     "\t\trows, err := store.ListDeliveries(r.Context(), 0)",
     "\t\trows, err := store.ListDeliveries(r.Context(), limit)",
     "^(TestDeliveriesListFiltersBeforeTheLimit)$", 1),

    # An unknown `status` is REFUSED, not ignored. A typo'd filter that
    # silently matched everything reads as "nothing was given up".
    ("deliveries", "an unknown status filter matches everything", API_DELIVERIES, API_PKG,
     "\t\tcase \"\", DeliveryStatusDelivered, DeliveryStatusGaveUp, DeliveryStatusPending:\n\t\tdefault:",
     "\t\tcase \"\", DeliveryStatusDelivered, DeliveryStatusGaveUp, DeliveryStatusPending:\n\t\tcase \"never\":",
     "^(TestDeliveriesListRejectsAnUnknownStatus)$", 1),

    # The effective limit is ECHOED, so a SPA that asked for 10000 can
    # tell it was capped rather than concluding there are only
    # MaxDeliveryLimit rows in history — the difference between "the log
    # is short" and "the log is truncated". Mutated to cap the ROWS but
    # echo the request, which is the shape that reads as correct.
    ("deliveries", "the echoed limit is what the client asked for", API_DELIVERIES, API_PKG,
     "\t\tif limit > MaxDeliveryLimit {\n\t\t\tlimit = MaxDeliveryLimit\n\t\t}\n",
     "",
     "^(TestDeliveriesListLimit)$", 1),

    # Requeue is the predicate, in the model, called by the handler: a
    # second implementation of "may this be retried" in the HTTP layer is
    # how the two disagree. The attempt reset is what makes the button do
    # anything — a row at the cap gets no further attempt.
    ("deliveries", "a re-queued row keeps its attempt count", MODEL, EVENTS,
     "\td.Attempts = 0\n", "",
     "^(TestRequeueResetsTheAttemptCounter|TestDeliveryRetryRequeuesAGivenUpRow)$", 1),

    # Re-queueing a row that is still pending resets the counter of a
    # delivery mid-chain: the 2026-09-19 incident's exact shape, re-entered
    # through the UI.
    ("deliveries", "a pending row can be re-queued", MODEL, EVENTS,
     "\tif !d.Done() {\n\t\treturn fmt.Errorf(\"delivery %s is still pending",
     "\tif false {\n\t\treturn fmt.Errorf(\"delivery %s is still pending",
     "^(TestRequeueRefusesAPendingRow)$", 1),

    # "Retry" on a delivered row means "send this message again", and a
    # second copy of an alert that already arrived is the failure mode the
    # whole package is shaped around. Refused separately from the pending
    # case so the message can say which.
    ("deliveries", "a delivered row can be re-sent", MODEL, EVENTS,
     "\tif d.DeliveredAt != nil {\n\t\t// Delivered rows are refused separately",
     "\tif false {\n\t\t// Delivered rows are refused separately",
     "^(TestRequeueRefusesADeliveredRow)$", 1),

    # RequeuedAt answers "did somebody already press retry", which is the
    # first question asked when an alert arrives twice. Nothing else
    # distinguishes a re-queued row from one never tried.
    ("deliveries", "a re-queued row is indistinguishable from an untried one", MODEL, EVENTS,
     "\td.RequeuedAt = &now\n", "\t_ = now\n",
     "^(TestRequeueResetsTheAttemptCounter)$", 1),

    # The store's own guard, behind the model's. Writing a Done() row into
    # pending/ produces a row the drain skips forever while the SPA shows
    # it as queued — a retry that reports success and never sends.
    ("deliveries", "a terminal row is storable as pending", BLOB, EVENTS,
     "\tif d.Done() {\n\t\t// The caller must reset the terminal fields",
     "\tif false {\n\t\t// The caller must reset the terminal fields",
     "^(TestRequeueDeliveryRefusesATerminalRow)$", 1),

    # A crash between the two writes of a requeue leaves the row listed in
    # BOTH prefixes, and the de-dup has to pick the pending copy — picking
    # the terminal one shows the operator a row they just re-queued as
    # still given up, and the button does nothing a second time.
    ("deliveries", "a crashed requeue de-dupes to the terminal copy", BLOB, EVENTS,
     "\tif (a.RequeuedAt != nil) != (b.RequeuedAt != nil) {\n\t\treturn a.RequeuedAt != nil\n\t}\n", "",
     "^(TestListDeliveriesDedupesACrashedTransition)$", 1),

    # ------------------------------------------------------------------ spa
    # The static handler behind the client-side router. Every entry here
    # is a bug that only shows up on the SECOND visit — a reload, a
    # bookmark, a link pasted into an incident channel — which is exactly
    # when an operator is under pressure.

    ("spa", "no fallback at all (a bare file server)", SPA, UI_PKG,
     "\t\tif !spaFallbackApplies(r, dist) {", "\t\tif true {",
     "^(TestSPADeepLinksServeTheShell)$", 1),

    # Rewriting to /index.html rather than / looks equivalent and is not:
    # http.FileServer canonicalises an explicit index.html away with a 301
    # to "./", the browser follows it, and the reload of /channels lands
    # on / with the path gone from the address bar. The deep link appears
    # to work and silently drops the operator on the first page.
    ("spa", "fallback rewrites to /index.html and the 301 loses the path", SPA, UI_PKG,
     "\t\tr2.URL.Path = \"/\"", "\t\tr2.URL.Path = \"/index.html\"",
     "^(TestSPADeepLinksServeTheShell)$", 1),

    # A missing asset must stay a 404. Answering a .js request with
    # index.html makes the browser parse HTML as JavaScript and report
    # "Unexpected token '<'", which sends whoever reads it looking for a
    # syntax error in the bundle instead of a missing file.
    ("spa", "a missing asset is answered with the shell", SPA, UI_PKG,
     "\tif path.Ext(p) != \"\" {\n\t\treturn false\n\t}\n", "",
     "^(TestSPAMissingAssetStaysA404)$", 1),

    ("spa", "api paths are swallowed by the shell", SPA, UI_PKG,
     "\tif strings.HasPrefix(p, \"/api/\") || p == \"/api\" {\n\t\treturn false\n\t}\n", "",
     "^(TestSPADoesNotSwallowAPIPaths)$", 1),

    ("spa", "a POST to an unknown path gets a 200 and a document", SPA, UI_PKG,
     "\tif r.Method != http.MethodGet && r.Method != http.MethodHead {\n\t\treturn false\n\t}\n", "",
     "^(TestSPAFallbackIsGETAndHEADOnly)$", 1),

    # The existence check is the one that needed a fixture change to prove
    # anything: with every file in testDist() carrying an extension, the
    # extension check above already answered for all of them and this
    # mutation survived. _headers (a real, extension-less file) is in the
    # fixture for exactly this reason — see TestSPARealFileWithoutAnExtension.
    ("spa", "a real extension-less file is shadowed by the shell", SPA, UI_PKG,
     "\tif _, err := fs.Stat(dist, name); err == nil {\n\t\treturn false\n\t}\n", "",
     "^(TestSPARealFileWithoutAnExtension)$", 1),

]

TEST_FILE_PREFIXES = (
    "drain_test.go:", "router_test.go:", "store_blob_test.go:",
    "telegram_test.go:", "webhook_test.go:", "seal_test.go:", "store_blob_test.go:",
    "registry_test.go:", "events_ingest_test.go:", "scheduler_tick_test.go:",
    "config_test.go:", "channels_cfg_test.go:", "tenant_env_test.go:", "compute_test.go:",
    "compute_wiring_test.go:", "schema_test.go:", "migration_auth_test.go:",
    "session_test.go:", "version_wire_test.go:", "event_token_test.go:",
    "channels_split_test.go:", "tenants_deregister_test.go:", "preprovision_test.go:",
    "project_key_test.go:", "tenant_binding_test.go:", "project_key_wire_test.go:",
    "event_token_project_key_test.go:", "deregister_test.go:", "provision_only_test.go:",
    "reencrypt_test.go:",
    # P1 routing. routes_test.go is the SERVICE's internal/api suite and
    # routes_cfg_test.go the plugin's renderer suite — different files,
    # one letter apart, both needed.
    "routing_doc_test.go:", "routing_test.go:", "routes_test.go:",
    "routes_cfg_test.go:", "routes_env_test.go:",
    # P2 SPA surface. channel_doc_test.go holds both the SSRF gate and the
    # Requeue predicate; spa_test.go is the only test file in internal/ui
    # and the only one that does NOT read the committed dist/.
    "channels_test.go:", "deliveries_test.go:", "channel_doc_test.go:",
    "spa_test.go:",
)
COMPILE_MARKERS = ("build failed", "undefined:", "declared and not used", "cannot use")


def first_message(out: str) -> tuple[str, bool]:
    """Return (message, is_compile_error) from a go test failure.

    A t.Fatalf message sits on the same line as the file:line prefix, but
    gomega puts nothing there and wraps its "Expected / to equal" report
    across the following indented lines. Both shapes have to read as one
    sentence here, or the api-package mutations report a bare line number
    and the operator has to re-run the test by hand to learn what broke.
    """
    lines = out.splitlines()
    for i, line in enumerate(lines):
        s = line.strip()
        if s.startswith(TEST_FILE_PREFIXES):
            msg = s.split(": ", 1)[-1] if ": " in s else ""
            if msg:
                return msg, False
            tail = [t.strip() for t in lines[i + 1:i + 7]
                    if t.strip() and not t.startswith(("FAIL", "ok", "---", "===", "exit status"))]
            return " ".join(tail) or s, False
        if any(m in s for m in COMPILE_MARKERS):
            return s, True
    return "", False


def main() -> int:
    args = [a for a in sys.argv[1:] if not a.startswith("-")]
    listing = "-l" in sys.argv or "--list" in sys.argv

    muts = [m for m in MUTATIONS if not args or m[0] in args]
    if not muts:
        groups = sorted({m[0] for m in MUTATIONS})
        print(f"no mutations match {args}; groups are: {', '.join(groups)}")
        return 2

    if listing:
        for group, name, _, _, _, _, test, _ in muts:
            print(f"{group:9} {name:48} {test}")
        return 0

    # SIGTERM does not raise, so the restore in `finally` below never runs
    # and the tree is left with exactly one file mutated — which then shows
    # up as an unrelated failure in whatever runs next. Turning it into
    # SystemExit makes the restore happen. Live-caught 2026-11-23: a
    # two-minute wrapper timeout on the full run left
    # plugin/internal/channels_cfg.go mutated, and only `git status` said so.
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(130))

    # Back up exactly the files this run will mutate, rather than each
    # module's whole internal/ tree. Guards worth mutating also live
    # OUTSIDE internal/ — Schema's allowlist and secret-env map in
    # plugin/cmd/, the secret resolve in service/cmd/ — and with a
    # tree copy keyed on internal/ the restore below raises
    # FileNotFoundError for those and leaves the file mutated. Backing
    # up by path covers both, and the harness only ever writes files
    # named in MUTATIONS, so it loses no insurance.
    backup = pathlib.Path(tempfile.mkdtemp(prefix="mutation-check-"))
    mutated_files = sorted({m[2] for m in muts})
    for rel in mutated_files:
        (backup / rel).parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(ROOT / rel, backup / rel)

    problems = []
    try:
        for group, name, rel, pkg, find, repl, test, want in muts:
            label = f"{group}/{name}"
            path = ROOT / rel
            # The module the file belongs to is normally also the
            # directory the test has to run in: each module has its own
            # go.mod, so `go test ./internal/` resolves differently per
            # module. The exception is a cross-module contract test (the
            # plugin asserting something about the service's source),
            # which names its module as "<module>:<pkg>".
            if ":" in pkg:
                mod_name, pkg = pkg.split(":", 1)
            else:
                mod_name = rel.split("/", 1)[0]
            module = ROOT / mod_name
            src = path.read_text()
            if src.count(find) != want:
                print(f"STALE       {label}")
                print(f"              pattern occurs {src.count(find)}x, expected {want} — "
                      f"the code moved; update the mutation")
                problems.append(label)
                continue

            path.write_text(src.replace(find, repl))
            try:
                proc = subprocess.run(
                    ["go", "test", pkg, "-count=1", "-run", test],
                    cwd=module, capture_output=True, text=True, timeout=180,
                )
            except subprocess.TimeoutExpired:
                print(f"HUNG        {label}")
                print("              the test deadlocks instead of failing — it would burn the CI timeout")
                problems.append(label)
                continue
            finally:
                shutil.copyfile(backup / rel, path)

            if proc.returncode == 0:
                print(f"NOT CAUGHT  {label}")
                print(f"              {test} PASSES with the guard broken — it proves nothing")
                problems.append(label)
                continue

            msg, compile_err = first_message(proc.stdout + proc.stderr)
            if compile_err:
                print(f"INVALID     {label}")
                print(f"              the mutation does not compile, so nothing was proven: {msg}")
                problems.append(label)
                continue

            print(f"caught      {label}")
            if msg:
                print(f"              → {msg[:160]}")
    finally:
        # Belt and braces: restore every file this run could have
        # touched, so a crash or a Ctrl-C mid-run cannot leave a mutated
        # file behind. By path, for the same reason the backup is — the
        # earlier version rmtree'd each module's internal/ and copied a
        # per-module tree back, which on a filtered run (`mutation-check.py
        # goembedbadmin`, one backed-up file under service/internal)
        # DELETED the rest of that tree and then raised
        # FileNotFoundError on a module with no backup at all. A cleanup
        # path that can destroy source is worse than no cleanup path.
        for rel in mutated_files:
            shutil.copyfile(backup / rel, ROOT / rel)
        shutil.rmtree(backup, ignore_errors=True)

    print()
    if problems:
        print(f"{len(problems)} of {len(muts)} not proven:")
        for p in problems:
            print(f"  - {p}")
        return 1
    print(f"all {len(muts)} mutations caught")
    return 0


if __name__ == "__main__":
    sys.exit(main())
