// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"testing"

	. "github.com/onsi/gomega"
)

func boolPtr(b bool) *bool { return &b }

// The defaults are the whole back-compat story: a route an operator
// wrote with nothing but a name and a channel must behave like the
// per-channel filters they already understand.
func TestRouteDefaults(t *testing.T) {
	RegisterTestingT(t)

	r := RouteConfig{Name: "ops", Channels: []string{"telegram"}}
	Expect(r.ResolvedEnabled()).To(BeTrue(), "an omitted `enabled` must mean enabled — a declared route that silently did nothing is the silence failure this component exists to prevent")
	Expect(r.ResolvedMinSeverity()).To(Equal(SeverityWarning), "a route with no minSeverity must get the same default a channel gets, or the two mechanisms disagree")

	Expect(RouteConfig{Enabled: boolPtr(false)}.ResolvedEnabled()).To(BeFalse())
	Expect(RouteConfig{Match: RouteMatch{MinSeverity: SeverityInfo}}.ResolvedMinSeverity()).To(Equal(SeverityInfo))
}

func TestRouteCooldownOverride(t *testing.T) {
	RegisterTestingT(t)

	d, set, err := RouteConfig{Name: "r", Channels: []string{"c"}}.ResolvedCooldown()
	Expect(err).NotTo(HaveOccurred())
	Expect(set).To(BeFalse(), "an undeclared cooldown must not look like an override of zero")
	Expect(d).To(BeZero())

	d, set, err = RouteConfig{Name: "r", Channels: []string{"c"}, Cooldown: "90s"}.ResolvedCooldown()
	Expect(err).NotTo(HaveOccurred())
	Expect(set).To(BeTrue())
	Expect(d.Seconds()).To(Equal(90.0))

	// "0" is a real value an operator writes to turn suppression off for
	// one route, and it must be distinguishable from "unset".
	d, set, err = RouteConfig{Name: "r", Channels: []string{"c"}, Cooldown: "0"}.ResolvedCooldown()
	Expect(err).NotTo(HaveOccurred())
	Expect(set).To(BeTrue(), "an explicit `cooldown: 0` must register as an override, or 'no quiet period for this route' is unexpressible")
	Expect(d).To(BeZero())

	_, _, err = RouteConfig{Name: "r", Channels: []string{"c"}, Cooldown: "15 minutes"}.ResolvedCooldown()
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring("invalid `cooldown`"))
}

func TestRouteValidate(t *testing.T) {
	RegisterTestingT(t)

	for _, tc := range []struct {
		name  string
		route RouteConfig
		want  string
	}{
		{
			name:  "name is required",
			route: RouteConfig{Channels: []string{"ops"}},
			want:  "needs a `name`",
		},
		{
			name:  "channels is required",
			route: RouteConfig{Name: "r"},
			want:  "needs at least one entry in `channels`",
		},
		{
			name:  "empty channel entry",
			route: RouteConfig{Name: "r", Channels: []string{""}},
			want:  "empty entry in `channels`",
		},
		{
			name:  "duplicate channel entry",
			route: RouteConfig{Name: "r", Channels: []string{"ops", "ops"}},
			want:  `lists channel "ops" twice`,
		},
		{
			name:  "unknown minSeverity",
			route: RouteConfig{Name: "r", Channels: []string{"ops"}, Match: RouteMatch{MinSeverity: "warn"}},
			want:  "unknown `match.minSeverity`",
		},
		{
			name:  "unknown maxSeverity",
			route: RouteConfig{Name: "r", Channels: []string{"ops"}, Match: RouteMatch{MaxSeverity: "fatal"}},
			want:  "unknown `match.maxSeverity`",
		},
		{
			name: "inverted severity range can never match",
			route: RouteConfig{Name: "r", Channels: []string{"ops"}, Match: RouteMatch{
				MinSeverity: SeverityError, MaxSeverity: SeverityWarning,
			}},
			want: "can never match any event",
		},
		{
			name:  "empty kind entry",
			route: RouteConfig{Name: "r", Channels: []string{"ops"}, Match: RouteMatch{Kinds: []string{"backup.failed", ""}}},
			want:  "empty entry in `match.kinds`",
		},
		{
			name:  "empty source entry",
			route: RouteConfig{Name: "r", Channels: []string{"ops"}, Match: RouteMatch{Sources: []string{""}}},
			want:  "empty entry in `match.sources`",
		},
		{
			name:  "empty label key",
			route: RouteConfig{Name: "r", Channels: []string{"ops"}, Match: RouteMatch{Labels: map[string]string{"": "x"}}},
			want:  "empty key in `match.labels`",
		},
	} {
		err := tc.route.Validate()
		Expect(err).To(HaveOccurred(), tc.name)
		Expect(err.Error()).To(ContainSubstring(tc.want), tc.name)
	}

	// A minimal route and a fully-populated one both pass.
	Expect(RouteConfig{Name: "r", Channels: []string{"ops"}}.Validate()).To(Succeed())
	Expect(RouteConfig{
		Name:     "db-critical",
		Enabled:  boolPtr(true),
		Channels: []string{"pager", "ops"},
		Stop:     true,
		Cooldown: "5m",
		Match: RouteMatch{
			MinSeverity: SeverityError,
			MaxSeverity: SeverityCritical,
			Sources:     []string{"prod-db"},
			Kinds:       []string{"backup.failed"},
			Labels:      map[string]string{"env": "prod"},
		},
	}.Validate()).To(Succeed())

	// An equal min/max is a single-severity route, not an inverted range.
	Expect(RouteConfig{Name: "r", Channels: []string{"ops"}, Match: RouteMatch{
		MinSeverity: SeverityError, MaxSeverity: SeverityError,
	}}.Validate()).To(Succeed())
}

func TestRoutingDefaultsValidate(t *testing.T) {
	RegisterTestingT(t)

	// The fallback is stricter than a channel's floor on purpose: the
	// catch-all is the storm-prone one.
	Expect(RoutingDefaults{Channel: "ops"}.ResolvedMinSeverity()).To(Equal(SeverityError))
	Expect(RoutingDefaults{}.Configured()).To(BeFalse())
	Expect(RoutingDefaults{Channel: "ops"}.Configured()).To(BeTrue())

	Expect(RoutingDefaults{}.Validate()).To(Succeed(), "an omitted defaults block must be valid — it is the status quo for every deployed stack")
	Expect(RoutingDefaults{Channel: "ops", MinSeverity: SeverityInfo}.Validate()).To(Succeed())

	err := RoutingDefaults{Channel: "ops", MinSeverity: "oops"}.Validate()
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring("`defaults.minSeverity` is \"oops\""))

	// The shape an operator writes when they THINK they configured a
	// fallback. A green deploy here would mean no fallback exists.
	err = RoutingDefaults{MinSeverity: SeverityWarning}.Validate()
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring("`defaults.channel` is empty"))
}

func TestValidateRoutesCatchesDanglingChannelReferences(t *testing.T) {
	RegisterTestingT(t)

	known := map[string]struct{}{"ops": {}}

	err := ValidateRoutes([]RouteConfig{{Name: "r", Channels: []string{"opz"}}}, RoutingDefaults{}, known)
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring(`route "r" routes to channel "opz", which is not declared in `+"`channels`"),
		"a route naming a channel that does not exist deploys green, matches events, and fails every delivery permanently — the operator sees configuration and no messages")

	err = ValidateRoutes(nil, RoutingDefaults{Channel: "opz"}, known)
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring("`defaults.channel` is \"opz\""))

	// A nil channel set means "do not check references" — the SPA path
	// validates shape against a channel set it has already read.
	Expect(ValidateRoutes([]RouteConfig{{Name: "r", Channels: []string{"anything"}}}, RoutingDefaults{}, nil)).To(Succeed())

	Expect(ValidateRoutes([]RouteConfig{{Name: "r", Channels: []string{"ops"}}}, RoutingDefaults{Channel: "ops"}, known)).To(Succeed())
}

func TestValidateRoutesRejectsDuplicateNames(t *testing.T) {
	RegisterTestingT(t)

	err := ValidateRoutes([]RouteConfig{
		{Name: "ops", Channels: []string{"a"}},
		{Name: "ops", Channels: []string{"b"}},
	}, RoutingDefaults{}, nil)
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring(`duplicate route name "ops"`))
}

// Routes reach NotifierConfig.Validate, so a bad routing table fails the
// config read rather than the first alert.
func TestNotifierConfigValidatesRoutes(t *testing.T) {
	RegisterTestingT(t)

	base := func() *NotifierConfig {
		return &NotifierConfig{
			DeployTo:   "lambda",
			Image:      "simplecontainer/sc-component-notifier:latest",
			SigningKey: "${secret:notifier-service-jwt-key}",
			Channels: []ChannelConfig{
				{Name: "ops", Type: ChannelTypeTelegram, Token: "${secret:tg}", ChatID: "-100"},
			},
		}
	}

	// Baseline: channels only, no routes. This is every deployed stack.
	Expect(base().Validate()).To(Succeed())

	cfg := base()
	cfg.Routes = []RouteConfig{{Name: "all", Channels: []string{"ops"}}}
	cfg.Defaults = &RoutingDefaults{Channel: "ops"}
	Expect(cfg.Validate()).To(Succeed())
	Expect(cfg.ResolvedDefaults().Channel).To(Equal("ops"))
	Expect(base().ResolvedDefaults().Configured()).To(BeFalse(), "an omitted defaults block must resolve to 'fallback disabled', not to a zero channel name that looks configured")

	cfg = base()
	cfg.Routes = []RouteConfig{{Name: "typo", Channels: []string{"opz"}}}
	err := cfg.Validate()
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring(`channel "opz", which is not declared`))

	cfg = base()
	cfg.Routes = []RouteConfig{{Channels: []string{"ops"}}}
	err = cfg.Validate()
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring("needs a `name`"))
}
