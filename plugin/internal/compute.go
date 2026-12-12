// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/pkg/errors"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/simple-container-com/api/pkg/api"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	scPlugin "github.com/simple-container-com/api/pkg/plugin"
)

// Retry policy constants — per sc-components-platform design doc v1.3 §P3
// push-model operational contract. DO NOT lower the attempt count or the
// timeout without updating the design doc and reasoning about how
// consumer deploys behave when the Backup service is cold / rolling /
// 5xx-ing.
const (
	maxAttempts    = 3
	attemptTimeout = 10 * time.Second
	registerJWTTTL = 60 * time.Second
	userAgent      = "sc-component-notifier/0.0.1 (+https://github.com/simple-container-com/sc-component-notifier)"

	// Injected into the consumer's env. The `SC_` prefix is not cosmetic:
	// it is the reserved namespace for anything SC injects into a
	// workload, and SC core REFUSES an injected name outside it. That is
	// what makes auto-injection safe — a provider plugin cannot shadow an
	// application's own `NOTIFY_URL`, `DATABASE_URL` or anything else the
	// consumer owns. Renamed from the unprefixed `NOTIFY_*` on
	// 2026-11-23, while the live tenant count was still zero and both
	// publisher PRs were still draft; it would not have been free later.
	notifyURLVar   = "SC_NOTIFY_URL"   // plain
	notifyTokenVar = "SC_NOTIFY_TOKEN" // secret

	// Template-extension keys, i.e. the `<key>` in
	// `${resource:my-notifier.<key>}`. The split is by whether the value
	// can be known without a consumer:
	//
	//   - `url` is one value for everyone, so PreProvision publishes it
	//     (see main.go) and it resolves for ANY resource.
	//   - `token` carries a `tenant` claim scoped to one consumer, so only
	//     ComputeProcess can publish it — and therefore it resolves ONLY
	//     for a resource that declared `uses: [my-notifier]`. Elsewhere
	//     `ResolvePlaceholders` fails OPEN and hands on the literal
	//     string, which is why SC core refuses a `uses:`-derived value
	//     that still contains `${resource:`.
	tplKeyURL   = "url"
	tplKeyToken = "token"

	tenantsRegisterURL = "/api/v1/tenants/register"
)

// Backoff schedule, in seconds. Jitter ±25% applied per attempt.
var backoffSeconds = []int{1, 2, 4}

// ProcessorConfig carries per-plugin wiring into the ComputeProcessor fn.
// Progress is required; HTTPClient defaults to a sensible one with
// attemptTimeout per attempt (not the whole chain).
type ProcessorConfig struct {
	Progress   *scPlugin.Publisher
	HTTPClient *http.Client // nil → use default

	// Project is RequestHeader.project_name, carried as the project claim
	// of every tenant token. Empty against an older SC core.
	Project string

	// ResolveSecret looks up the per-project tenant key. Nil against an
	// older SC core.
	ResolveSecret ResolveSecretFunc
}

// Processor is the ComputeProcessor for a `uses: [my-notifier]` consumer.
type Processor struct {
	cfg ProcessorConfig
}

func NewProcessor(cfg ProcessorConfig) *Processor {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: attemptTimeout}
	}
	return &Processor{cfg: cfg}
}

// Process is the push-register call.
//
//   - Reads the deployed service URL from the dependency outputs (the
//     `_deployed_service` key SC core's sidecar wrapper populates in
//     slice 1a; or a `<my-notifier>-service-url` export from Provision).
//   - Mints a short-TTL HS256 JWT with the consumer stack as `tenant`.
//   - Injects SC_NOTIFY_URL + SC_NOTIFY_TOKEN env into the consumer, and
//     publishes the same pair as `${resource:<name>.url}` /
//     `${resource:<name>.token}` template extensions.
//   - POSTs a tenant record to {service-url}/api/v1/tenants/register,
//     with the retry policy from design doc §P3. Best-effort — see the
//     comment at the call site.
//
// Called for a client.yaml service with `uses: [my-notifier]`. The same
// line on a sibling COMPONENT is designed for and will route here
// unchanged — the two paths are deliberately indistinguishable from this
// function, because there is one consumer contract, not two — but it does
// NOT work yet: `uses` is absent from `api.ComponentConfigTopLevelKeys`,
// so writing it on a component is still a parse-time error. The core
// change is simple-container-com/api#643, open as of 2026-11-24. Do not
// read the symmetry below as evidence the component path is live; the
// only consumer this has ever been reached by is a client stack.
//
// The signing key is read from the plugin's own Provision inputs
// (`signingKey`); for the notifier's purposes we expect the test harness to
// pass it via the DependencyOutputsJson or an env var in the plugin
// binary's process.
func (p *Processor) Process(ctx *sdk.Context, _ api.Stack, input api.ResourceInput, collector pApi.ComputeContextCollector, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
	resName := input.Descriptor.Name
	resType := input.Descriptor.Type
	stackName := input.StackParams.StackName

	serviceURL, err := p.readServiceURL(input, params)
	if err != nil {
		parentURL, perr := parentServiceURL(ctx, stackName, resName, params.ParentStack)
		if perr != nil {
			return nil, errors.Wrapf(errors.Errorf("%v; %v", err, perr), "component %q unable to resolve service URL", resName)
		}
		serviceURL = parentURL
	}
	signingKey, keyErr := p.readSigningKey(input)
	signingKey, perProject, resolveErr := TenantSigningKey(ctx.Context(), p.cfg.ResolveSecret, resName, p.cfg.Project, signingKey)
	if resolveErr != nil {
		// The project key could not be READ — which is not the same thing as
		// the operator never sealing it. Say so in our own words: wrapping
		// readSigningKey's text here would tell them to declare
		// `config.signingKey`, which is both wrong (signingKey is
		// provision-only now) and a dead end.
		if p.cfg.Progress != nil {
			// Progress, not just stderr: the host forwards a plugin's stderr
			// at its own hclog level, which can be Error/Warn, while Progress
			// lines always reach the deploy log.
			p.cfg.Progress.Warn("compute-process", fmt.Sprintf("could not read the project key %q from SC core: %v", ProjectKeyRef(resName, p.cfg.Project), resolveErr))
		}
		return nil, errors.Wrapf(resolveErr, "component %q could not read its project key", resName)
	}
	if keyErr != nil && !perProject {
		return nil, errors.Wrapf(keyErr, "component %q has neither its project key %q nor signingKey", resName, ProjectKeyRef(resName, p.cfg.Project))
	}
	if perProject && p.cfg.Progress != nil {
		p.cfg.Progress.Info("compute-process", fmt.Sprintf("signing tenant tokens with the project key %q", ProjectKeyRef(resName, p.cfg.Project)))
	}

	registerToken, err := mintRegisterJWT(signingKey, stackName, p.cfg.Project, registerJWTTTL)
	if err != nil {
		return nil, errors.Wrap(err, "mint the registration JWT")
	}
	eventTTL, err := EventTokenTTLFromConfig(configRaw(input))
	if err != nil {
		return nil, errors.Wrapf(err, "component %q", resName)
	}
	eventToken, err := mintEventJWT(signingKey, stackName, p.cfg.Project, eventTTL)
	if err != nil {
		return nil, errors.Wrap(err, "mint the publisher's event JWT")
	}

	record := TenantRecord{
		StackName: stackName,
		Version:   deriveConsumerVersion(input),
		Resources: readConsumerResources(input),
	}

	// Inject the publisher's runtime wiring FIRST, and unconditionally:
	// where to send (plain) and what to send it with (secret). Both values
	// are computed locally — no network — so there is nothing here that can
	// fail halfway.
	//
	// NOTE the two tokens are NOT the same credential. The registration
	// token above lives for 60 seconds and is spent by this plugin
	// within one of them. The token injected here is the one the
	// PUBLISHER'S OWN CODE presents on every POST /api/v1/events for as
	// long as that deploy is live, bounded by eventTokenTTL; see
	// mintEventJWT.
	collector.AddEnvVariableIfNotExist(notifyURLVar, serviceURL, resType, resName, stackName)
	collector.AddSecretEnvVariableIfNotExist(notifyTokenVar, eventToken, resType, resName, stackName)

	// The same two values as `${resource:<name>.url}` /
	// `${resource:<name>.token}`, for a consumer whose config needs them
	// somewhere other than its env (a nested field, a template arg). The
	// extension is keyed by THIS resource's name and is per-consumer: the
	// token differs for every consumer because its `tenant` claim does.
	// SC core's compute sidecar re-applies it to the shared collector, and
	// the consumer's own `ResolvePlaceholders` pass reads it back.
	collector.AddResourceTplExtension(resName, map[string]string{
		tplKeyURL:   serviceURL,
		tplKeyToken: eventToken,
	})

	// Registration is an OPTIMISATION, not a precondition — it WARNS.
	//
	// It used to fail the consumer's deploy after maxAttempts, which was
	// defensible while the only consumers were client.yaml services
	// deployed long after the notifier existed. It is a deadlock once a
	// sibling COMPONENT can be a consumer: on a first provision the
	// notifier's own Lambda does not exist yet, so every publisher in the
	// same stack would fail, including on the very provision that creates
	// the notifier.
	//
	// Nothing is lost by warning, because the event token already carries
	// the `tenant` claim and the ingest handler creates the tenant row on
	// first event (service/internal/api, ensureTenant). Registration only
	// makes the publisher appear in the SPA *before* it has anything to
	// say.
	//
	// The line this keeps: UNRESOLVABLE WIRING STILL HARD-FAILS — the two
	// `readServiceURL`/`readSigningKey` errors above return. A publisher
	// with no URL or no token can never alert anyone, and a notifier that
	// silently does not notify is the worst outcome available. A publisher
	// that is merely not yet listed can.
	registrationURL, closeTunnel, tunnelErr := registrationURLForCompute(ctx.Context(), configRaw(input), serviceURL)
	if tunnelErr != nil {
		if p.cfg.Progress != nil {
			p.cfg.Progress.Error("compute-process", fmt.Sprintf("tenant %q registration tunnel could not be opened: %v — wiring injected anyway; the tenant row is created on its first event", stackName, tunnelErr))
		}
	} else {
		defer closeTunnel()
		if err := p.pushRegister(ctx.Context(), registrationURL, registerToken, record); err != nil {
			if p.cfg.Progress != nil {
				p.cfg.Progress.Error("compute-process", fmt.Sprintf(
					"tenant %q not pre-registered at %s after %d attempts: %v — wiring injected anyway; the tenant row is created on its first event",
					stackName, serviceURL, maxAttempts, err,
				))
			}
		} else if p.cfg.Progress != nil {
			p.cfg.Progress.Info("compute-process", fmt.Sprintf("registered tenant %q at %s", stackName, serviceURL))
		}
	}

	return &api.ResourceOutput{Ref: sdk.String(fmt.Sprintf("notifier-compute:%s:%s", resType, resName)).ToStringOutput()}, nil
}

// pushRegister executes the retry loop. Returns nil on first successful
// attempt (2xx); wrapped error on all-retries-exhausted. Each attempt uses
// its own context.WithTimeout so the overall wall time is bounded.
func (p *Processor) pushRegister(ctx context.Context, serviceURL, token string, record TenantRecord) error {
	body, err := json.Marshal(record)
	if err != nil {
		return errors.Wrap(err, "marshal tenant record")
	}

	target := strings.TrimRight(serviceURL, "/") + tenantsRegisterURL
	var lastErr error
	var lastStatus int
	var lastBody string

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			delay := jitteredBackoff(backoffSeconds[attempt-2])
			if p.cfg.Progress != nil {
				p.cfg.Progress.Info("compute-process", fmt.Sprintf("register attempt %d/%d in %s", attempt, maxAttempts, delay))
			}
			select {
			case <-ctx.Done():
				return errors.Wrap(ctx.Err(), "retry loop cancelled")
			case <-time.After(delay):
			}
		}

		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		status, respBody, err := doPost(attemptCtx, p.cfg.HTTPClient, target, token, body)
		cancel()

		if err == nil && status >= 200 && status < 300 {
			if p.cfg.Progress != nil {
				p.cfg.Progress.Info("compute-process", fmt.Sprintf("register attempt %d/%d status=%d (ok)", attempt, maxAttempts, status))
			}
			return nil
		}
		lastStatus = status
		lastBody = truncate(respBody, 256)
		if err != nil {
			lastErr = err
		} else {
			lastErr = errors.Errorf("http %d: %s", status, lastBody)
		}
		if p.cfg.Progress != nil {
			p.cfg.Progress.Error("compute-process", fmt.Sprintf("register attempt %d/%d status=%d err=%v", attempt, maxAttempts, status, lastErr))
		}

		// Non-retryable: 4xx except 429. See design doc §P3.
		if status >= 400 && status < 500 && status != 429 {
			return errors.Wrapf(lastErr, "non-retryable http %d from %s", status, target)
		}
	}

	return errors.Wrapf(lastErr, "all %d attempts failed (last status=%d, last body=%q)", maxAttempts, lastStatus, lastBody)
}

func doPost(ctx context.Context, client *http.Client, url, token string, body []byte) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", userAgent)

	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(respBody), nil
}

// jitteredBackoff returns `base ± 25%` as a time.Duration.
func jitteredBackoff(baseSeconds int) time.Duration {
	// jitter in [-250ms, +250ms] per second of base, i.e. ±25%.
	base := time.Duration(baseSeconds) * time.Second
	jitterRange := base / 2 // ±25% = range of 50%
	// crypto/rand.Int PANICS on a non-positive bound, so a zero base must not
	// reach it. A zero base means "retry immediately", which has no jitter to
	// apply. Tests zero backoffSeconds out to keep the retry loop instant, and
	// before this guard that panicked inside the plugin's ComputeProcess — i.e.
	// mid-Pulumi-provision, had any real config ever used a zero delay.
	if jitterRange <= 0 {
		return base
	}
	jitter, err := rand.Int(rand.Reader, big.NewInt(int64(jitterRange)))
	if err != nil {
		return base
	}
	return base - (jitterRange / 2) + time.Duration(jitter.Int64())
}

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "…"
}

// deriveConsumerVersion picks a stable version string for idempotency.
// In production, this is the consumer's deployed image version;
// pre-slice-1a-wired, we use the resource name as the version marker.
func deriveConsumerVersion(input api.ResourceInput) string {
	if input.StackParams != nil {
		return input.StackParams.Version
	}
	return ""
}

// readConsumerResources enumerates the consumer's sibling resources
// relevant to a real component (DBs, S3, etc.). For the notifier, we just
// return an empty list — real components (Backup, Monitoring, …) will
// populate this from DependencyOutputsJson.
func readConsumerResources(_ api.ResourceInput) []TenantResource {
	return []TenantResource{}
}

// mintRegisterJWT creates the short-TTL HS256 token that authorises the
// push-register call below. Signing key is the operator's
// `config.signingKey` secret value, the same key the service was
// deployed with (as SERVICE_JWT_SECRET env).
//
// 60 seconds is generous: this plugin spends the token itself, in the
// next few hundred milliseconds, and the retry loop's whole budget is
// bounded well inside it.
func mintRegisterJWT(signingKey, tenant, project string, lifetime time.Duration) (string, error) {
	return mintTenantJWT(signingKey, "register", tenant, project, lifetime)
}

func mintTenantJWT(signingKey, op, tenant, project string, lifetime time.Duration) (string, error) {
	now := time.Now().UTC()
	claims := jwt.MapClaims{
		"op":     op,
		"tenant": tenant,
		"iat":    now.Unix(),
		"exp":    now.Add(lifetime).Unix(),
		"nbf":    now.Unix(),
	}
	withProject(claims, project)
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return tok.SignedString([]byte(signingKey))
}

// mintEventJWT creates the token the PUBLISHER keeps, and presents on
// every POST /api/v1/events.
//
// It is bounded by ttl (DefaultEventTokenTTL unless the operator sets
// eventTokenTTL). A token that never expired turned any leak of a
// publisher's environment into a permanent forging credential with no
// revocation short of rotating signingKey for every tenant. The failure
// the old unbounded design guarded against (alerting going quiet long
// after the last deploy) is covered three ways: every publisher deploy
// re-mints, a running publisher can renew through
// POST /api/v1/events/token before exp, and the TTL defaults to 180 days.
// Revocation without a key rotation is NOTIFIER_EVENT_TOKENS_ISSUED_AFTER
// on the service. The scope stays narrow: op "event", tenant = the
// publisher's own stack.
func mintEventJWT(signingKey, tenant, project string, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		return "", errors.New("event token ttl must be positive")
	}
	now := time.Now().UTC()
	claims := jwt.MapClaims{
		"op":     "event",
		"tenant": tenant,
		"iat":    now.Unix(),
		"nbf":    now.Unix(),
		"exp":    now.Add(ttl).Unix(),
	}
	withProject(claims, project)
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return tok.SignedString([]byte(signingKey))
}

// withProject adds the project claim the service picks the verification key
// from. Without one (an older core) the token only passes as legacy.
func withProject(claims jwt.MapClaims, project string) {
	if project != "" {
		claims["project"] = project
	}
}

// DefaultEventTokenTTL matches the service's refresh lifetime.
const DefaultEventTokenTTL = 180 * 24 * time.Hour

// EventTokenTTLFromConfig reads the optional eventTokenTTL Go duration.
// A present non-string value (a bare YAML number) is an error, not the
// default: a number has no unit, so no reading of it is safe.
func EventTokenTTLFromConfig(raw map[string]any) (time.Duration, error) {
	rawVal, present := raw["eventTokenTTL"]
	if !present || rawVal == nil {
		return DefaultEventTokenTTL, nil
	}
	v, ok := rawVal.(string)
	if !ok {
		return 0, errors.Errorf("eventTokenTTL must be a Go duration string such as \"2160h\", got %T %v", rawVal, rawVal)
	}
	if strings.TrimSpace(v) == "" {
		return DefaultEventTokenTTL, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d <= 0 {
		return 0, errors.Errorf("eventTokenTTL %q must be a positive Go duration, e.g. \"2160h\"", v)
	}
	return d, nil
}

// TenantRecord is the request body shape for POST /api/v1/tenants/register.
type TenantRecord struct {
	StackName string           `json:"stackName"`
	Version   string           `json:"version"`
	Resources []TenantResource `json:"resources"`
}

// TenantResource describes one sibling resource the consumer has
// (DB, S3, etc.). Notifier v1 has no resources; real components populate
// from DependencyOutputsJson via the §P3 canonical `connection.*` family.
type TenantResource struct {
	Type       string            `json:"type"`
	Name       string            `json:"name"`
	Connection map[string]string `json:"connection,omitempty"`
}

// The pre-slice-1a `ReadDeployedServiceURL(depOutputsJSON []byte)`
// helper that used to live here is gone. It parsed the raw
// DependencyOutputsJson looking for `_deployed_service`, which was the
// scaffold's placeholder for a URL the plugin had no other way to
// learn. readServiceURL in config.go supersedes it: SC core hands the
// decoded sibling outputs to the processor through
// ProvisionParams.ResourceOutputs, and the `ingress.hostname` fallback
// covers the consumer-side ComputeProcess path, where core populates no
// dependency outputs at all.
