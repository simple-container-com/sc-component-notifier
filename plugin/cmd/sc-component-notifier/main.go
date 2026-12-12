// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// Command sc-component-notifier is the SC plugin half of the
// sc-notifier Component — the fleet's alerting egress.
//
// It implements five RPCs that matter:
//
//	Schema          — declares the resource type, the operator-config
//	                  allowlist, plugin-side defaults, and which config
//	                  fields become per-function secrets.
//	PreProvision    — lands derived values (self-URL, storage bucket,
//	                  the rendered channel set) as tpl extensions BEFORE
//	                  the compute template is dispatched, so the deployed
//	                  service receives them as env without the operator
//	                  writing any.
//	ComputeProcess  — fires per publisher that lists this component in
//	                  `uses:`; injects the publisher's SC_NOTIFY_URL +
//	                  SC_NOTIFY_TOKEN, publishes `${resource:<name>.url}`
//	                  and `.token`, and push-registers the deploy.
//	PreDestroy      — best-effort cleanup when the component itself is
//	                  torn down.
//	LogStream       — drains this plugin's progress lines into the deploy
//	                  log. Without it a refused channel is invisible.
//
// Provision is a near-no-op: SC core's Path A sidecar dispatches the
// operator-chosen compute template (aws-lambda, etc.) BEFORE this
// plugin's Provision runs, so the service already exists by then.
//
// # Two things called "the notifier"
//
// THIS is the public, MIT-licensed SC Component: an operator declares it
// in `server.yaml`, other components `uses:` it, and it fans operational
// events out to Telegram and webhooks. `forge-notifier` is a separate,
// closed-source, Forge-fleet-internal transactional service. They share
// no code and no signing key, and a token minted for one is rejected by
// the other.
//
// # The trap this plugin must never fall into
//
// Never type-assert a core-defined Go interface against a plugin-owned
// config value. The production `sc` binary does NOT link this plugin's
// /api module; plugin-owned values arrive at core as opaque
// *api.PluginFieldConfig with .Raw carrying the operator's YAML.
// Dispatch is Schema-advertised ComponentResourceTypes + a `.Raw`
// reader (plugin/internal/config.go), not Go-interface assertion.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/hashicorp/go-hclog"
	hplugin "github.com/hashicorp/go-plugin"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
	"github.com/simple-container-com/api/pkg/plugin/runtime"

	notifierApi "github.com/simple-container-com/sc-component-notifier/api"
	notifier "github.com/simple-container-com/sc-component-notifier/plugin/internal"
)

// version is stamped by the release workflow via -ldflags.
var version = "dev"

type notifierPlugin struct {
	scpluginv1.UnimplementedSCCloudPluginServer
	progress *scPlugin.Publisher
	broker   *hplugin.GRPCBroker
}

// SetBroker implements scPlugin.BrokerAware.
func (p *notifierPlugin) SetBroker(b *hplugin.GRPCBroker) { p.broker = b }

// componentDefaultsJSON is merged UNDER the operator's config at
// dispatch time — operator wins per key.
//
// Every entry here is a line an operator would otherwise write by hand,
// and two of them are measurements rather than guesses:
//
//   - maxMemory 512 / timeout 30. NOT SC's 128 default and not the 2048
//     sc-component-backup over-corrected to after OOMing: observatory
//     measured 97–104 MB steady state for the same Go-binary-plus-
//     embedded-SPA shape, and this service's working set is smaller
//     still (no dump buffering, no log queries — the largest thing it
//     holds is one outbound message body).
//   - lambdaRoutingType function-url. The APIGW path mounts the lambda
//     under a stage named "api", so every request arrives path-prefixed
//     and a SPA serving its own routes answers 404 for all of them —
//     the stage-prefix doubling that cost sc-component-backup a deploy
//     cycle.
var componentDefaultsJSON = func() []byte {
	defaults := map[string]any{
		"deployTo":  "lambda",
		"maxMemory": 512,
		"timeout":   30,
		"storage":   map[string]any{"type": "s3"},
		// The permissions this component needs, declared BY THE
		// COMPONENT and granted BY THE TEMPLATE, in the template's own
		// vocabulary. The component must not know whether the chosen
		// cloud expresses that as an IAM policy, a folder role or a
		// ClusterRole — that is what keeps it portable.
		//
		// This set is deliberately TINY compared with observatory's.
		// A notifier reads no logs, no metrics and no infrastructure:
		// it accepts events over HTTP, keeps a queue in its own bucket,
		// and makes outbound HTTPS calls. Outbound HTTPS needs no IAM at
		// all, and `secretsmanager:GetSecretValue` is already on the
		// execution role the aws-lambda template builds
		// (sc-plugin-aws plugin/internal/aws_lambda.go:272-295), which
		// is what lets a channel credential be an operator-supplied
		// SecretsManager ARN pointing at a secret this component never
		// created.
		"cloudExtras": map[string]any{
			"lambdaRoutingType": "function-url",
			// The delivery drain's timer, without which nothing is ever
			// sent. Lambda freezes background goroutines the instant
			// the handler returns, so the drain cannot be a ticker
			// inside the process. It is POST
			// /api/v1/scheduler/delivery/tick, which runs the drain
			// INLINE when called, and something external has to call
			// it. On aws-lambda that is an EventBridge rule built from
			// this key.
			//
			// This block used to carry a ~30-line comment explaining
			// that it CANNOT live here, so every operator pasted it
			// into server.yaml instead. That comment was a
			// misdiagnosis; see [schedulerTickRequest] for what
			// actually went wrong on 2026-11-19 and why the sentinel's
			// POSITION is the whole difference.
			//
			// One minute is the interval the queue's own retry backoff
			// assumes; a slower tick stretches every backoff step with
			// it.
			"lambdaSchedules": []any{
				map[string]any{
					"name":       "nt-tick",
					"expression": "rate(1 minute)",
					"request":    schedulerTickRequest("scheduled-delivery", "/api/v1/scheduler/delivery/tick"),
				},
			},
			"awsRoles": []string{
				// The component's own bucket: the event log, the
				// delivery queue, the dedup keys, the tick lease.
				"s3:PutObject", "s3:GetObject", "s3:ListBucket",
				"s3:DeleteObject", "s3:AbortMultipartUpload",
			},
		},
		"env": map[string]any{
			// Where the service lives, derived from ingress.hostname at
			// PreProvision. Used in its own logs and as the base for the
			// deep links it puts in outbound messages — a Telegram alert
			// whose "open the dashboard" link is missing is half an
			// alert.
			"NOTIFIER_SELF_URL": "$$sc:${resource:${name}.self-url}",
			// Transition switch for master-signed tenant tokens.
			"SERVICE_ACCEPT_LEGACY_TENANT_KEY": "$$sc:${resource:${name}.accept-legacy-tenant-key}",
			// Storage wiring. STORAGE_* rather than NOTIFIER_S3_*: the
			// generic storage-block → env translation in sc-plugin-aws
			// already emits these names, and sc-component-backup lost a
			// deploy cycle to exactly that mismatch (its service
			// demanded BACKUP_S3_BUCKET while the platform emitted
			// STORAGE_BUCKET, and the dispatch silently fell back to a
			// broken path).
			"STORAGE_BUCKET": "$$sc:${resource:${name}.storage-bucket}",
			"STORAGE_REGION": "$$sc:${resource:${name}.storage-region}",
			"STORAGE_PREFIX": "$$sc:${resource:${name}.storage-prefix}",
			// The operator's declarative channel set, rendered and
			// validated at PreProvision. See channelsJSON for why a
			// bad channel fails the deploy instead of arriving here.
			"NOTIFIER_CHANNELS": "$$sc:${resource:${name}.channels-json}",
			// The operator's declarative routing table and fallback,
			// rendered and validated at PreProvision against the channel
			// names declared beside them. Empty means no routes, which is
			// byte-identical to the behaviour before routing existed.
			//
			// Plain env, not secrets: a route names channels and match
			// criteria, and the channels own the credentials. There is
			// deliberately nothing secret in either value.
			"NOTIFIER_ROUTES":   "$$sc:${resource:${name}.routes-json}",
			"NOTIFIER_DEFAULTS": "$$sc:${resource:${name}.defaults-json}",
			// Per-(source, subject, kind) quiet period. Passed through
			// verbatim; the service parses it once at boot and exits 2
			// naming the offending value.
			"NOTIFIER_COOLDOWN": "$$sc:${resource:${name}.cooldown}",
			// Lifetime of refreshed event tokens, the operator's
			// eventTokenTTL, so a refresh does not reset it to the default.
			"NOTIFIER_EVENT_TOKEN_TTL": "$$sc:${resource:${name}.event-token-ttl}",
			// go-embedb is the metadata engine, not an opt-in
			// experiment. The colocated S3 store it replaced served
			// read-modify-write upserts only from whichever warm
			// execution environment held the lease and answered
			// NotWritablePrimary(10107) from every other one — not a
			// tuning problem but a correctness one, and in a service
			// whose entire job is a queue it means dropped
			// notifications. An operator who leaves this unset should
			// get the engine the fleet actually runs.
			"USE_GOEMBEDB": "1",
			// The bucket go-embedb keeps its log + snapshots in: the
			// SAME bucket as the queue, under its own prefix
			// (GOEMBEDB_S3_PREFIX, defaulted in the service). One
			// bucket means one lifecycle policy and one set of grants,
			// and the `awsRoles` above already cover it.
			//
			// Derived from the same tpl extension STORAGE_BUCKET uses,
			// so the two cannot name different buckets — a live hazard
			// while this was a hand-written server.yaml line, because a
			// bare `storage: sc-notifier-data` grows a `--<env>` suffix
			// that an operator repeating the base name does not.
			"GOEMBEDB_S3_BUCKET": "$$sc:${resource:${name}.storage-bucket}",
		},
		// Channel credentials, split out of NOTIFIER_CHANNELS at
		// PreProvision so they bind as a secret env rather than plain env.
		"secrets": map[string]any{
			"NOTIFIER_CHANNEL_SECRETS":         "$$sc:${resource:${name}.channel-secrets-json}",
			"SERVICE_PREVIOUS_ENCRYPTION_KEYS": "$$sc:${resource:${name}.previous-encryption-keys-json}",
		},
		// Read only by the cloudrun template (CONTRACT.md section 2);
		// aws-lambda ignores it. AWS-only env is blanked, the bucket is
		// the same storage-bucket tpl extension, reached natively.
		"cloudrun": map[string]any{
			"maxInstances": 1,
			"concurrency":  80,
			"cpuIdle":      true,
			// Org Domain Restricted Sharing rejects allUsers; the service has its own auth.
			"invoker": "public-iam-disabled",
			"storage": map[string]any{"type": "gcs"},
			"env": map[string]any{
				"GOEMBEDB_S3_BUCKET":  "",
				"STORAGE_REGION":      "",
				"GOEMBEDB_GCS_BUCKET": "$$sc:${resource:${name}.storage-bucket}",
			},
			"bucketRoles": []any{
				map[string]any{"bucket": "$$sc:${resource:${name}.storage-bucket}", "role": "roles/storage.objectAdmin"},
			},
			"roles": []any{},
			"schedules": []any{
				map[string]any{
					"name":     "nt-tick",
					"cron":     "* * * * *",
					"timeZone": "Etc/UTC",
					"path":     "/api/v1/scheduler/delivery/tick",
					"method":   "POST",
					"body":     "{}",
					"appToken": "$$sc:${resource:${name}.scheduler-token}",
				},
			},
		},
	}
	// On a Kubernetes template every Lambda/Cloud Run default above is wrong:
	// there is no AWS bucket, no IAM role, no EventBridge rule. The service
	// keeps its queue in go-embedb (SQLite) on a persistent volume, drains it
	// from an in-process ticker, and serves plain HTTP. Applied by SC core on top
	// of the base defaults when `deployTo` resolves to one of these template
	// types; an explicit null removes a base key. The operator's own config still
	// wins over all of it.
	kubeDefaults := kubernetesTemplateDefaults()
	// k3s ships exactly one storage class, local-path. SC's own fallback
	// (standard-rwo) is GKE's and would leave the claim Pending forever here.
	k3sDefaults := kubernetesTemplateDefaults()
	k3sDefaults["volumes"] = []any{
		map[string]any{"name": "data", "mountPath": "/data", "storage": "1Gi", "accessModes": []any{"ReadWriteOnce"}, "storageClassName": "local-path"},
	}
	defaults[templateDefaultsKey] = map[string]any{
		"k3s-cloudrun":        k3sDefaults,
		"kubernetes-cloudrun": kubeDefaults,
	}
	// The service image this plugin version ships with; see
	// [defaultImage]. Omitted for an unstamped build.
	if img := defaultImage(); img != "" {
		defaults["image"] = img
	}
	b, err := json.Marshal(defaults)
	if err != nil {
		// A bad defaults payload would otherwise cascade into every
		// Schema() RPC; fail at load instead.
		panic("sc-component-notifier: componentDefaultsJSON: " + err.Error())
	}
	return b
}()

// imageRepo is the Docker Hub repository this plugin's service image is
// published to. Kept beside [defaultImage] because the two are a pair:
// release.yml pushes `<imageRepo>:<tag>` and stamps `<tag>` into
// [version] in the same job, off the same CalVer value.
const imageRepo = "simplecontainer/sc-component-notifier"

// defaultImage is the service image that matches THIS plugin binary.
//
// The plugin and its service image are released together —
// `.github/workflows/release.yml` computes one CalVer tag, stamps it
// into `main.version` with `-ldflags -X`, and pushes
// `simplecontainer/sc-component-notifier:<that same tag>`. So the
// binary already knows the image it belongs with, and an operator who
// pins the plugin version has, by construction, pinned the image too.
//
// Defaulting it here is therefore not a convenience — it ENFORCES the
// lockstep. Two pins for one release is two chances to bump one and not
// the other, and a plugin running against a mismatched service image
// fails in whichever way the contract happened to change that week,
// with nothing in the config to point at.
//
// Returns "" for an unstamped build (`version` is "dev" for a local
// `go build`), so a developer gets SC's own "image required" error
// instead of a pull of a tag that was never pushed.
func defaultImage() string {
	if version == "" || version == "dev" {
		return ""
	}

	return imageRepo + ":" + version
}

// schedulerTickRequest renders the EventBridge target input that drives
// the delivery drain.
//
// THE SENTINEL POSITION IS THE WHOLE TRICK, and it is why this default
// was previously believed impossible. `substituteString`
// (api `pkg/clouds/pulumi/api/defaults_interpolation.go:174`) returns
// the string UNCHANGED unless it BEGINS with `$$sc:`. So the obvious
// shape — the sentinel next to the token it guards, as in
// `"Bearer $$sc:${resource:${name}.scheduler-token}"` — is skipped in
// silence. That is exactly what shipped to sc-component-observatory on
// 2026-11-19: the rule was created, fired on time, and the tick
// answered 401 twice with the literal
// `Bearer $$sc:${resource:${name}.scheduler-token}` in its input.
//
// The conclusion drawn then was that SC resolves `${secret:NAME}`
// inside a schedule payload but not the tpl-extension form, and that a
// generic component therefore cannot ship a schedule at all. A ~30-line
// comment to that effect stood where this function now does, and every
// operator has been pasting the block into server.yaml since. It was a
// misdiagnosis.
//
// With the sentinel at position 0 of the WHOLE payload: `${name}`
// substitutes, the sentinel is stripped, and core's post-PreProvision
// `ResolvePlaceholders` pass (`plugin_sidecars.go:1580`) walks into
// `cloudExtras.lambdaSchedules[].request` — a string inside a map
// inside a slice — and substitutes `${resource:…}` mid-string. No core
// change required.
//
// Constraint worth keeping in view: a schedule `name` longer than 14
// characters is rejected at APPLY, after preview has passed.
func schedulerTickRequest(requestID, path string) string {
	req := map[string]any{
		"requestId":  requestID,
		"httpMethod": http.MethodPost,
		"path":       path,
		"requestContext": map[string]any{
			"http": map[string]any{
				"path":     path,
				"method":   http.MethodPost,
				"protocol": "HTTP/1.1",
			},
		},
		"body": "{}",
		"headers": map[string]any{
			"Authorization": "Bearer ${resource:${name}.scheduler-token}",
		},
	}
	b, err := json.Marshal(req)
	if err != nil {
		// Unreachable: every value above is a marshallable literal.
		// Panic rather than ship a schedule whose input is empty — a
		// rule that fires every minute and 400s reads as "the notifier
		// is broken".
		panic("sc-component-notifier: schedulerTickRequest: " + err.Error())
	}

	return pApi.DefaultsSentinel + string(b)
}

var provisionOnlyFields = []string{
	"operatorPassword", "schedulerToken", "migrationToken", "channels", "operatorSigningKey", "acceptLegacyTenantKey", "signingKey",
	"encryptionKey", "previousEncryptionKeys",
}

func (p *notifierPlugin) Schema(_ context.Context, _ *scpluginv1.SchemaRequest) (*scpluginv1.SchemaResponse, error) {
	return &scpluginv1.SchemaResponse{
		PluginVersion:          "sc-component-notifier-" + version,
		ResourceTypes:          []string{notifierApi.ResourceType},
		ComponentResourceTypes: []string{notifierApi.ResourceType},
		ComputeProcessorTypes:  []string{notifierApi.ResourceType},
		PulumiPlugins:          []*scpluginv1.PulumiPluginRequirement{},
		VmDrivers:              []*scpluginv1.VmDriverSpec{},

		ComponentDefaults: map[string][]byte{
			notifierApi.ResourceType: componentDefaultsJSON,
		},

		// PreProvision must run BEFORE the compute template is
		// dispatched so its tpl extensions are available for the
		// `${resource:<name>.*}` placeholders in ComponentDefaults
		// above. Without this flag SC core never dials PreProvision and
		// the deployed service receives literal unresolved tokens in
		// its env — which looks like a working deploy right up until
		// the service cannot find its bucket, or routes every event to
		// a channel set that is the string "$$sc:...".
		SupportsPreProvision: true,

		// Operator-config allowlist. SC core dual-uses this as the
		// allowed-top-level-keys list for the component config
		// (pkg/api/component_validation.go:132), so EVERY key an
		// operator may legitimately write must appear here — or be one
		// of core's five well-known keys (deployTo, image, signingKey,
		// env, ingress) — or parse-time validation rejects the WHOLE
		// stack with "unknown or disallowed top-level key".
		//
		// Learned the hard way on sc-component-backup: `maxMemory` was
		// missing, so a config the plugin otherwise honoured was
		// refused at provision — and once allowlisted it still did not
		// take effect until sc-plugin-aws's overlay learned to write it
		// through. Both halves are needed; both are in place upstream
		// now, so every compute-shape key is listed here from commit
		// one.
		ComponentAllowedOverrides: map[string]*scpluginv1.StringList{
			notifierApi.ResourceType: {Values: []string{
				// Template-side overlays.
				"ingressRoutes", "imagePullSecretRef", "cloudExtras",
				// Compute shape — operator wins over the defaults above.
				"maxMemory", "timeout",
				// Component-specific top-level keys.
				"storage", "operatorPassword",
				// The declarative channel set (decision D3's first
				// half). Validated at PreProvision and rendered into
				// NOTIFIER_CHANNELS; channels an operator adds in the
				// SPA live in storage and are unaffected.
				"channels",
				// The declarative routing table (decision D3's second
				// half). Validated at PreProvision and rendered into
				// NOTIFIER_ROUTES; routes an operator adds in the SPA
				// live in storage and are unaffected. Absent means no
				// routes, which is byte-identical to the behaviour
				// before routing existed: each channel's own filters
				// decide.
				"routes",
				// The channel that catches events no route matched,
				// plus its own floor. Rendered into NOTIFIER_DEFAULTS.
				// Absent and empty differ on the service side: absent
				// leaves a SPA-set fallback alone, an empty block
				// clears it.
				"defaults",
				// Quiet period per (source, subject, kind), so a
				// flapping service cannot storm a channel.
				"cooldown",
				// Which publisher environments may register. Empty or
				// absent allows all. This matters more here than on a
				// dashboard: an isolated stack from a workflow run
				// inherits `uses:` through a YAML merge key, cannot opt
				// out from the YAML side, and would page the operator
				// about a stack destroyed hours ago.
				"tenantEnvironments",
				// The `op: "scheduler"` token the EventBridge rule
				// presents on the delivery tick. Scoped to that one
				// route, so the credential sitting in the rule's input
				// can only drain the queue.
				"schedulerToken",
				// The `X-Admin-Token` bearer for the one-off S3 →
				// go-embedb migration endpoint. Absent means the
				// service never registers the route, which is why this
				// is the one credential an operator is expected to
				// DELETE from config once the cutover is done.
				"migrationToken",
				// Grandfather for the aws-lambda template's
				// per-Component resource naming (sc-plugin-aws#28):
				// keeps a Component deployed BEFORE that scoping on its
				// un-scoped names, because switching over is a pure
				// rename and Pulumi matches by name — so the plan would
				// create new resources and DELETE the live ones.
				//
				// This component has never deployed un-scoped, so it
				// will never need the flag. It is listed so the key
				// means the same thing on every Component rather than
				// being refused here and accepted next door. Read by
				// the template plugin, not by this one.
				"legacyResourceNames",
				// Kubernetes workload shape (k3s-cloudrun / kubernetes-cloudrun).
				"port", "replicas", "command", "args", "resources", "volumes",
				"readinessProbe", "livenessProbe", "startupProbe", "imagePullPolicy",
				// Cloud Run shape and schedules (CONTRACT.md section 2).
				"cloudrun",
				// Lifetime of the event token minted for each publisher
				// at deploy time (Go duration, default 4320h).
				"eventTokenTTL",
				// Signs operator/scheduler tokens; see ComponentSecretEnvMap.
				"operatorSigningKey",
				"encryptionKey", "previousEncryptionKeys",
				// Also accept master-signed tenant tokens. Provision-only.
				"acceptLegacyTenantKey",
				// Optional short-lived kubectl tunnel for tenant registration
				// when the service URL is ClusterIP-only.
				"registrationKubeconfig",
				// Deregister a publisher when its stack is destroyed
				// (default true). Read at PreDestroy, so not provision-only.
				"deregisterOnDestroy",
			}},
		},

		// Generic secret-env wire: tells the template plugin which env
		// var to bind each `${secret:...}` config field to on the
		// dispatched service. The template plugin binds these to
		// per-function SecretsManager secrets rather than plain env, so
		// plaintext never lands in a Lambda's environment — and the
		// service resolves the ARN at startup
		// (service/cmd/notifier/secret_resolver.go).
		//
		// Every entry here is a contract with BOTH sides, and the
		// service half is the half that gets forgotten: the binding
		// delivers an ARN, and a service that reads the var with a bare
		// os.Getenv compares against the ARN string forever. That has
		// been live-caught twice in this fleet (see the call-site list
		// in service/cmd/notifier/secret_resolver.go), so
		// TestSecretEnvVarsAreResolvedByTheService asserts each name
		// below reaches resolveAWSSecretARN.
		ComponentSecretEnvMap: map[string]*scpluginv1.StringMap{
			notifierApi.ResourceType: {Entries: map[string]string{
				"signingKey":       "SERVICE_JWT_SECRET",
				"operatorPassword": "NOTIFIER_OPERATOR_PASSWORD",
				// Opt-in, and the only entry whose absence is the
				// intended steady state — no value, no route.
				"migrationToken": "ADMIN_MIGRATION_TOKEN",
				// Verifies operator/scheduler tokens instead of signingKey,
				// which every publisher holds. Provision-only.
				"operatorSigningKey": "SERVICE_OPERATOR_JWT_SECRET",
				"encryptionKey":      "SERVICE_ENCRYPTION_KEY",
			}},
		},

		// Read only by PreProvision and the dispatched service, never by
		// ComputeProcess: core strips them from a consumer's view, so a
		// consumer's secret scope need not hold them. `channels` carries
		// the channel credentials.
		ComponentProvisionOnlyFields: map[string]*scpluginv1.StringList{
			notifierApi.ResourceType: {Values: provisionOnlyFields},
		},
	}, nil
}

// PreProvision lands derived values as tpl extensions.
//
// Everything computed here is deterministic from the operator's config —
// no cloud calls — so it cannot fail for environmental reasons. The one
// thing that CAN fail is the channel set, and it fails the provision on
// purpose: see channelsJSON.
func (p *notifierPlugin) PreProvision(stdctx context.Context, req *scpluginv1.PreProvisionRequest) (resp *scpluginv1.PreProvisionResponse, err error) {
	rctx, err := runtime.NewContext(stdctx, req.GetHeader(), runtime.WithLocalEngineFallback(p.progress))
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)

	resName := req.GetResourceName()
	env := req.GetHeader().GetEnvironment()
	p.progress.Info("pre-provision", fmt.Sprintf("notifier component %q (env %q)", resName, env))

	var raw map[string]any
	if b := req.GetComponentRaw(); len(b) > 0 {
		if jerr := json.Unmarshal(b, &raw); jerr != nil {
			return nil, fmt.Errorf("decode ComponentRaw: %w", jerr)
		}
	}
	if raw == nil {
		raw = map[string]any{}
	}

	tpl, summaries, routeSummaries, err := preProvisionTpl(raw, resName, env)
	if err != nil {
		return nil, err
	}

	return runtime.RunPreProvision(
		stdctx, rctx,
		api.Stack{Name: req.GetHeader().GetStackName()},
		api.ResourceInput{Descriptor: &api.ResourceDescriptor{
			Type: req.GetResourceType(),
			Name: resName,
		}},
		pApi.ProvisionParams{},
		func(_ *sdk.Context, _ api.Stack, _ api.ResourceInput, collector pApi.ComputeContextCollector, _ pApi.ProvisionParams) error {
			collector.AddResourceTplExtension(resName, tpl)
			p.progress.Info("pre-provision", fmt.Sprintf(
				"notifier %q derived: self-url=%q bucket=%q region=%q prefix=%q cooldown=%q event-token-ttl=%q",
				resName, tpl["self-url"], tpl["storage-bucket"], tpl["storage-region"],
				tpl["storage-prefix"], tpl["cooldown"], tpl["event-token-ttl"],
			))
			logChannelSummaries(p.progress, resName, summaries)
			logRouteSummaries(p.progress, resName, routeSummaries, tpl["defaults-json"])
			return nil
		},
	)
}

// preProvisionTpl derives every PreProvision tpl extension from the
// operator's config. Pure, so the whole derivation is testable without
// a Pulumi context.
func preProvisionTpl(raw map[string]any, resName, env string) (map[string]string, []notifier.ChannelSummary, []notifier.RouteSummary, error) {
	channelsJSON, summaries, cErr := notifier.ChannelsEnvJSON(raw)
	if cErr != nil {
		// FAIL, loudly, here. A channel that cannot send is the one
		// defect this component cannot absorb: the service would come
		// up, answer 202 to every event, and deliver nothing — which
		// is indistinguishable from a quiet week. Provision time is the
		// last moment an operator is still looking at the output.
		return nil, nil, nil, fmt.Errorf("notifier component %q has an invalid `channels` block: %w", resName, cErr)
	}

	// Validated AFTER the channels, and against their names: a route to a
	// channel that does not exist is the defect with the longest silence
	// (green deploy, matching route, every delivery failing permanently),
	// and it is only detectable with both blocks in hand.
	routesJSON, defaultsJSON, routeSummaries, rErr := notifier.RoutingEnvJSON(raw, notifier.DeclaredChannelNames(raw))
	if rErr != nil {
		return nil, nil, nil, fmt.Errorf("notifier component %q has an invalid `routes`/`defaults` block: %w", resName, rErr)
	}

	redactedChannels, channelSecrets, sErr := notifier.SplitChannelSecrets(channelsJSON)
	if sErr != nil {
		return nil, nil, nil, fmt.Errorf("notifier component %q: %w", resName, sErr)
	}

	// Validated here, not first at a publisher's ComputeProcess, and
	// forwarded so refreshed tokens get the same lifetime as minted ones.
	eventTTL, tErr := notifier.EventTokenTTLFromConfig(raw)
	if tErr != nil {
		return nil, nil, nil, fmt.Errorf("notifier component %q: %w", resName, tErr)
	}

	previousKeysJSON, err := previousEncryptionKeysJSON(raw)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("notifier component %q: %w", resName, err)
	}

	selfURL := notifier.SelfURLFromConfig(raw)

	tpl := map[string]string{
		"self-url": selfURL,
		// `url` is the alias operators actually reach for — it pairs with
		// `${resource:<name>.token}`, which ComputeProcess publishes under
		// that short name. `self-url` is kept because live config
		// references it (forge's server.yaml among others) and because
		// PreProvision extensions are a published contract.
		//
		// Note the asymmetry between the two keys, and that it is
		// structural rather than an oversight: `url` is the same value for
		// every consumer, so it can be published here, once, and resolves
		// for ANY resource. A token cannot — its `tenant` claim names one
		// consumer — so `token` is published by ComputeProcess instead and
		// resolves only for a resource that declared `uses:`.
		"url":            selfURL,
		"storage-bucket": notifier.BucketForStorageRef(raw, resName, env),
		"storage-region": notifier.StorageRegionFromConfig(raw),
		"storage-prefix": notifier.StoragePrefixFromConfig(raw),
		// The credential the deploy template's timer presents on the
		// delivery tick. Landed as a tpl extension rather than named as
		// a secret inside ComponentDefaults, because those defaults
		// ship to every operator and must not assume one stack's secret
		// names.
		"scheduler-token":               notifier.SchedulerTokenFromConfig(raw),
		"accept-legacy-tenant-key":      acceptLegacyTenantKey(raw),
		"channels-json":                 redactedChannels,
		"channel-secrets-json":          channelSecrets,
		"routes-json":                   routesJSON,
		"defaults-json":                 defaultsJSON,
		"cooldown":                      notifier.CooldownFromConfig(raw),
		"event-token-ttl":               eventTTL.String(),
		"previous-encryption-keys-json": previousKeysJSON,
	}
	return tpl, summaries, routeSummaries, nil
}

func previousEncryptionKeysJSON(raw map[string]any) (string, error) {
	current, _ := raw["encryptionKey"].(string)
	if raw["encryptionKey"] != nil && current == "" {
		return "", fmt.Errorf("encryptionKey must be a non-empty secret reference")
	}
	if raw["previousEncryptionKeys"] == nil {
		return "[]", nil
	}
	encoded, err := json.Marshal(raw["previousEncryptionKeys"])
	var previous []string
	if err != nil || json.Unmarshal(encoded, &previous) != nil {
		return "", fmt.Errorf("previousEncryptionKeys must be a list of secret references")
	}
	if len(previous) > 0 && current == "" {
		return "", fmt.Errorf("previousEncryptionKeys requires encryptionKey")
	}
	for i, key := range previous {
		if key == "" || strings.HasPrefix(key, "${secret:") {
			return "", fmt.Errorf("previousEncryptionKeys entry %d did not resolve to a secret", i+1)
		}
	}
	return string(encoded), nil
}

// logChannelSummaries puts the configured channels in the deploy log
// WITHOUT their credentials, naming where each credential travels.
//
// "No channels" is a legal deploy (the SPA can add them later, decision
// D3) and is identical on the outside to a channel block that silently
// failed to parse, so the log has to say which happened. A literal
// credential no longer rides in NOTIFIER_CHANNELS: SplitChannelSecrets
// moves it into the NOTIFIER_CHANNEL_SECRETS secret env.
func logChannelSummaries(progress *scPlugin.Publisher, resName string, summaries []notifier.ChannelSummary) {
	if len(summaries) == 0 {
		progress.Info("pre-provision", fmt.Sprintf(
			"notifier %q declares no `channels:` — events will be accepted and routed nowhere until a channel is added in the SPA",
			resName,
		))
		return
	}
	for _, s := range summaries {
		progress.Info("pre-provision", fmt.Sprintf(
			"notifier %q channel %q: type=%s minSeverity=%s credential=%s",
			resName, s.Name, s.Type, s.MinSeverity, credentialDesc(s.CredentialForm),
		))
	}
}

func credentialDesc(form string) string {
	switch form {
	case "arn":
		return "secretsmanager-arn (resolved at startup)"
	case "literal":
		return "literal (secret env NOTIFIER_CHANNEL_SECRETS)"
	default:
		return "none"
	}
}

// logRouteSummaries puts the configured routing table in the deploy log.
//
// "No routes" is a legal deploy and is the behaviour every notifier in
// the fleet has today — each channel's own filters decide — so the log
// says so explicitly rather than leaving the operator to infer it from
// absence. There is nothing to redact: a route names channels, and the
// channels own the credentials.
//
// A DISABLED route is logged too, and labelled. It is config an operator
// wrote, it is visible in the SPA, and the one question it provokes
// ("why did my rule not fire") is answered by one line here.
func logRouteSummaries(progress *scPlugin.Publisher, resName string, summaries []notifier.RouteSummary, defaultsJSON string) {
	if len(summaries) == 0 {
		progress.Info("pre-provision", fmt.Sprintf(
			"notifier %q declares no `routes:` — each channel's own filters decide, which is the behaviour before routing existed",
			resName,
		))
	}
	for _, s := range summaries {
		state := "enabled"
		if !s.Enabled {
			state = "DISABLED"
		}
		progress.Info("pre-provision", fmt.Sprintf(
			"notifier %q route %q (%s): severity=%s%s sources=%s kinds=%s labels=%s → %s%s%s",
			resName, s.Name, state,
			s.MinSeverity, maxSeverityDesc(s.MaxSeverity),
			anyOr(s.Sources), anyOr(s.Kinds), anyOr(s.Labels),
			strings.Join(s.Channels, ","), stopDesc(s.Stop), cooldownDesc(s.Cooldown),
		))
	}
	switch {
	case defaultsJSON == "":
		// Absent and empty are different instructions to the service, so
		// they get different log lines: this one changes nothing, the next
		// one clears a fallback the operator may have set in the SPA.
		progress.Info("pre-provision", fmt.Sprintf(
			"notifier %q declares no `defaults:` — a fallback set in the SPA is left as it is", resName,
		))
	case defaultsJSON == "{}":
		progress.Info("pre-provision", fmt.Sprintf(
			"notifier %q declares an empty `defaults:` — any fallback channel set in the SPA is CLEARED, and unrouted events are dropped", resName,
		))
	default:
		progress.Info("pre-provision", fmt.Sprintf(
			"notifier %q fallback for unrouted events: %s", resName, defaultsJSON,
		))
	}
}

func maxSeverityDesc(max string) string {
	if max == "" {
		return "+"
	}
	return ".." + max
}

func anyOr(values []string) string {
	if len(values) == 0 {
		return "any"
	}
	return strings.Join(values, ",")
}

func stopDesc(stop bool) string {
	if stop {
		return " (stop)"
	}
	return ""
}

func cooldownDesc(cooldown string) string {
	if cooldown == "" {
		return ""
	}
	return " (cooldown " + cooldown + ")"
}

// Provision is a near-no-op by design: Path A dispatches the
// operator-chosen compute template before this runs, so the service is
// already deployed. Kept so the RPC is answered rather than erroring,
// and so the deploy log records that the component was seen.
func (p *notifierPlugin) Provision(stdctx context.Context, req *scpluginv1.ProvisionRequest) (resp *scpluginv1.ProvisionResponse, err error) {
	rctx, err := runtime.NewContext(stdctx, req.GetHeader(), runtime.WithLocalEngineFallback(p.progress))
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)
	if u, ok := notifier.DeployedServiceURL(req.GetDependencyOutputsJson()); ok {
		rctx.Pulumi.Export(notifier.ServiceURLExport(req.GetResourceName()), sdk.String(u))
		p.progress.Info("provision", fmt.Sprintf("notifier component %q: service URL %s", req.GetResourceName(), u))
	} else {
		p.progress.Warn("provision", fmt.Sprintf("notifier component %q: no dispatched service URL; consumers need ingress.hostname", req.GetResourceName()))
	}
	outputs, herr := runtime.HarvestExports(stdctx, rctx.Pulumi)
	if herr != nil {
		return nil, fmt.Errorf("harvest provision exports: %w", herr)
	}
	return &scpluginv1.ProvisionResponse{Outputs: outputs}, nil
}

// ComputeProcess fires once per publisher that lists this component in
// `uses:`. It injects that publisher's runtime wiring — SC_NOTIFY_URL
// (where to send) and SC_NOTIFY_TOKEN (what to send it with) — publishes
// the same pair as `${resource:<name>.url}` / `.token` template
// extensions, and push-registers the deploy as a tenant.
//
// Only the wiring is load-bearing. Registration is best-effort: see the
// comment at its call site in internal/compute.go for why it must not
// fail a deploy.
func (p *notifierPlugin) ComputeProcess(stdctx context.Context, req *scpluginv1.ComputeProcessRequest) (resp *scpluginv1.ComputeProcessResponse, err error) {
	rctx, err := runtime.NewContext(stdctx, req.GetHeader(), runtime.WithLocalEngineFallback(p.progress))
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)

	p.progress.Info("compute-process", fmt.Sprintf("resource=%q type=%q publisher=%q",
		req.GetResourceName(), req.GetResourceType(), req.GetHeader().GetStackName()))

	parent, err := runtime.ParentInfoFromRequest(req)
	if err != nil {
		return nil, fmt.Errorf("parent decode: %w", err)
	}
	deps, err := runtime.DependencyOutputsFromComputeProcessRequest(req)
	if err != nil {
		return nil, fmt.Errorf("deps decode: %w", err)
	}
	componentRaw, err := runtime.ComponentRawFromComputeProcessRequest(req)
	if err != nil {
		return nil, fmt.Errorf("component_raw decode: %w", err)
	}
	if componentRaw == nil {
		componentRaw = map[string]any{}
	}
	input := runtime.ResourceInputForComputeProcess(req, parent, componentRaw)

	// Environment gate — BEFORE any work, and before any credential is
	// minted. See notifier.EnvMayRegister for why an alerting component
	// needs this more than a dashboard does: a throwaway stack that
	// registers here holds a valid event token and pages the operator
	// at 3am about a backup that failed inside a stack destroyed hours
	// ago, and an alerting path that cries wolf makes the next real
	// alert the one that gets ignored.
	//
	// Skipping is NOT silent: the log names the refused environment and
	// the allowlist, so an operator who adds a real environment and
	// forgets to list it learns it from the deploy that should have
	// registered, not from the alert that never arrives.
	publisherEnv := publisherEnvironment(req, parent)
	if allowed := notifier.TenantEnvironmentsFromConfig(componentRaw); !notifier.EnvMayRegister(allowed, publisherEnv) {
		p.progress.Info("compute-process", fmt.Sprintf(
			"skipping notifier registration for %q: environment %q is not in tenantEnvironments %v",
			req.GetHeader().GetStackName(), publisherEnv, allowed,
		))
		return &scpluginv1.ComputeProcessResponse{}, nil
	}

	processor := notifier.NewProcessor(p.processorConfig(req))

	// WithIncomingEnvVars seeds the collector from the shared compute
	// context, so this processor sees env emitted by PRECEDING `uses:`
	// entries — which is where VERSION and GITHUB_SHA come from. Hence
	// the documented requirement that `my-notifier` be listed LAST in a
	// publisher's `uses:`.
	resp, _, err = runtime.RunComputeProcess(
		stdctx, rctx,
		api.Stack{Name: req.GetHeader().GetStackName()}, input,
		pApi.ProvisionParams{Log: logger.New(), ParentStack: parent, ResourceOutputs: deps},
		processor.Process,
		runtime.WithIncomingEnvVars(req),
	)
	if err != nil {
		p.progress.Error("compute-process", err.Error())
		return nil, err
	}
	p.progress.Info("compute-process", fmt.Sprintf("emitted %d env var(s)", len(resp.GetEnvVars())))
	return resp, nil
}

// processorConfig carries the header's project into every tenant token the
// processor mints.
func (p *notifierPlugin) processorConfig(req *scpluginv1.ComputeProcessRequest) notifier.ProcessorConfig {
	return notifier.ProcessorConfig{
		Progress:      p.progress,
		Project:       req.GetHeader().GetProjectName(),
		ResolveSecret: notifier.NewSecretResolver(req.GetHeader()),
	}
}

// PreDestroy fires for the component's own resource and, because SC core
// calls every loaded plugin's PreDestroy on a child destroy too, for each
// publisher stack being destroyed. On a publisher destroy it deregisters
// the publisher unless the notifier sets deregisterOnDestroy: false (see
// notifier.DeregisterUsed). A destroyed publisher's event token stays
// valid until its exp (eventTokenTTL) or the
// NOTIFIER_EVENT_TOKENS_ISSUED_AFTER cut-off.
func (p *notifierPlugin) PreDestroy(ctx context.Context, req *scpluginv1.PreDestroyRequest) (*scpluginv1.PreDestroyResponse, error) {
	if err := notifier.PreDestroy(ctx, p.progress, req); err != nil {
		p.progress.Error("pre-destroy", err.Error())
	}
	return &scpluginv1.PreDestroyResponse{}, nil
}

// LogStream drains the progress Publisher onto the gRPC stream. SC core
// opens one of these per plugin after Schema() returns; without it the
// Info/Warn lines this plugin emits never reach the deploy log — which
// would make a refused channel and a skipped registration both
// invisible.
func (p *notifierPlugin) LogStream(_ *scpluginv1.LogStreamRequest, stream scpluginv1.SCCloudPlugin_LogStreamServer) error {
	ctx := stream.Context()
	for {
		batch, ok := p.progress.Drain()
		if !ok {
			return nil
		}
		for _, ev := range batch {
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// publisherEnvironment resolves the environment the PUBLISHER is being
// deployed to.
//
// The header is authoritative. ParentInfo.StackEnv is the fallback for a
// dispatch shape that leaves the header's env empty, and the stack
// name's `--<env>` suffix is the last resort — it is what the service
// itself derives for display, so a value found there is at least
// consistent with what an operator sees.
func publisherEnvironment(req *scpluginv1.ComputeProcessRequest, parent *pApi.ParentInfo) string {
	if e := strings.TrimSpace(req.GetHeader().GetEnvironment()); e != "" {
		return e
	}
	if parent != nil {
		if e := strings.TrimSpace(parent.StackEnv); e != "" {
			return e
		}
	}
	if stack := req.GetHeader().GetStackName(); stack != "" {
		if i := strings.LastIndex(stack, "--"); i >= 0 && i+2 < len(stack) {
			return stack[i+2:]
		}
	}
	return ""
}

// Keeps the api package referenced even if a future edit drops its only
// other use, mirroring the other two components.
var _ = api.Credentials{}

func main() {
	impl := &notifierPlugin{progress: scPlugin.NewPublisher(0)}
	scPlugin.Serve(scPlugin.ServerConfig{
		Impl: impl,
		Logger: hclog.New(&hclog.LoggerOptions{
			Name:   "sc-component-notifier",
			Level:  hclog.Warn,
			Output: os.Stderr,
		}),
	})
}

// acceptLegacyTenantKey is "true" unless the operator set acceptLegacyTenantKey: false.
func acceptLegacyTenantKey(raw map[string]any) string {
	switch v := raw["acceptLegacyTenantKey"].(type) {
	case bool:
		return strconv.FormatBool(v)
	case string:
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return strconv.FormatBool(b)
		}
	}
	return "true"
}

// kubernetesTemplateDefaults is the overlay for a k3s-cloudrun /
// kubernetes-cloudrun template, expressed against the base defaults (null =
// delete the base key).
//
//   - RWO volume at /data holds go-embedb's SQLite. One replica, and a rollout
//     that stops the old pod before starting the new one (maxSurge 0): a
//     ReadWriteOnce claim cannot be mounted by two pods, so the default
//     surge-first strategy would hang the rollout on the volume.
//   - STORAGE_TYPE=filesystem: with USE_GOEMBEDB=1 go-embedb is the store and
//     the S3 wiring is skipped, so the AWS bucket/region/replication env goes.
//   - LOCAL_DEBUG=true: outside Lambda the SDK serves plain HTTP only with it;
//     without it the process hangs with no listener.
//   - NOTIFIER_TICK_INTERVAL: nothing external calls the delivery tick here.
func kubernetesTemplateDefaults() map[string]any {
	return map[string]any{
		"maxMemory": nil,
		"timeout":   nil,
		"storage":   nil,
		"cloudrun":  nil,
		"cloudExtras": map[string]any{
			"lambdaRoutingType": nil,
			"lambdaSchedules":   nil,
			"awsRoles":          nil,
			"rollingUpdate":     map[string]any{"maxSurge": 0, "maxUnavailable": 1},
		},
		"port":            8080,
		"replicas":        1,
		"imagePullPolicy": "IfNotPresent",
		"volumes": []any{
			map[string]any{"name": "data", "mountPath": "/data", "storage": "1Gi", "accessModes": []any{"ReadWriteOnce"}},
		},
		"env": map[string]any{
			"STORAGE_BUCKET":         nil,
			"STORAGE_REGION":         nil,
			"GOEMBEDB_S3_BUCKET":     nil,
			"STORAGE_TYPE":           "filesystem",
			"STORAGE_PATH":           "/data/objects",
			"GOEMBEDB_SQLITE_DIR":    "/data/goembedb",
			"LOCAL_DEBUG":            "true",
			"NOTIFIER_TICK_INTERVAL": "30s",
		},
	}
}

// templateDefaultsKey is SC core's pApi.ComponentTemplateDefaultsKey, spelled
// out so this plugin still builds against an api release that predates it.
const templateDefaultsKey = "templateDefaults"
