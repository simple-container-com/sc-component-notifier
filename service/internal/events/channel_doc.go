// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package events

import (
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/simple-container-com/sc-component-notifier/service/internal/channel"
)

// Channel types this component implements, duplicated from registry's
// constants so the validator has no dependency on the package that
// builds channels. The strings are also the wire contract, so drift
// breaks an HTTP test rather than just a constant.
const (
	ChannelTypeTelegram = "telegram"
	ChannelTypeWebhook  = "webhook"
)

// MaxChannelNameLen bounds an operator-supplied channel name.
//
// Names are object-storage keys (hashed, so length is not a key-length
// problem) and delivery-log identifiers, and they appear in every route
// that references them. 64 is far past any label a human writes and far
// short of anything that makes a log line unreadable.
const MaxChannelNameLen = 64

// ValidateChannelName checks an operator-supplied channel name.
//
// Restrictive on purpose. A name is referenced from routes by exact
// string, rendered into log lines and error messages, and used to build
// a storage key; a name containing a newline or a quote turns one of
// those into something an operator cannot read or a route cannot match.
func ValidateChannelName(name string) error {
	if name == "" {
		return fmt.Errorf("`name` is required (the operator label the SPA and delivery log use)")
	}
	if len(name) > MaxChannelNameLen {
		return fmt.Errorf("`name` is %d characters; the maximum is %d", len(name), MaxChannelNameLen)
	}
	if strings.HasSuffix(name, LegacyRouteSuffix) {
		// Otherwise the synthesised per-channel rule for THIS channel
		// would be named "<name>-legacy-legacy" while a stored rule
		// named "<name>-legacy" is already refused — two confusing
		// errors instead of one clear one.
		return fmt.Errorf("`name` may not end in %q: that suffix is reserved for the rules synthesised from each channel's own filters", LegacyRouteSuffix)
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			return fmt.Errorf("`name` may contain only letters, digits, '-', '_' and '.'; %q is not allowed", string(r))
		}
	}
	return nil
}

// ValidateChannelRecord checks a channel the SPA is about to store.
//
// Shape only — it does NOT check that the credential works. A channel
// that saves cleanly and cannot send still renders with its reason
// (registry.Status), and a probe endpoint exists to ask. What is
// refused here is a channel that could never work whatever credential
// it holds: an unknown type, an unknown severity, a destination the
// transport cannot use.
func ValidateChannelRecord(c *ChannelRecord) error {
	if err := ValidateChannelName(c.Name); err != nil {
		return err
	}
	if c.MinSeverity != "" && !channel.KnownSeverity(c.MinSeverity) {
		return fmt.Errorf("channel %q has unknown `minSeverity` %q — expected one of %s/%s/%s/%s",
			c.Name, c.MinSeverity, channel.SeverityInfo, channel.SeverityWarning, channel.SeverityError, channel.SeverityCritical)
	}
	for _, s := range c.Sources {
		if s == "" {
			return fmt.Errorf("channel %q has an empty entry in `sources`", c.Name)
		}
	}
	for _, k := range c.Kinds {
		if k == "" {
			return fmt.Errorf("channel %q has an empty entry in `kinds`", c.Name)
		}
	}

	switch c.Type {
	case ChannelTypeTelegram:
		if c.ChatID == "" {
			return fmt.Errorf("channel %q (telegram) needs a `chatId`", c.Name)
		}
		if c.URL != "" {
			return fmt.Errorf("channel %q (telegram) must not set `url`", c.Name)
		}
	case ChannelTypeWebhook:
		if c.URL == "" {
			return fmt.Errorf("channel %q (webhook) needs a `url`", c.Name)
		}
		if c.ChatID != "" {
			return fmt.Errorf("channel %q (webhook) must not set `chatId`", c.Name)
		}
		if err := ValidateWebhookURL(c.URL); err != nil {
			return fmt.Errorf("channel %q: %w", c.Name, err)
		}
	case "":
		return fmt.Errorf("channel %q needs a `type` (%s or %s)", c.Name, ChannelTypeTelegram, ChannelTypeWebhook)
	default:
		return fmt.Errorf("channel %q has unknown `type` %q — expected %s or %s", c.Name, c.Type, ChannelTypeTelegram, ChannelTypeWebhook)
	}
	return nil
}

// ValidateWebhookURL refuses a webhook destination the notifier must
// not be made to POST to.
//
// Before the SPA could create channels, every webhook URL came from
// server.yaml — operator-authored, reviewed, deploy-gated. A SPA-created
// one is a URL submitted over HTTP to a service that runs inside the
// operator's own network, which is the textbook SSRF shape: the
// interesting targets are the cloud metadata endpoint (169.254.169.254)
// and whatever else answers on the VPC's link-local and loopback space.
//
// This is the WRITE-TIME half of a two-layer guard. It checks literal
// hosts, which is all an operator-submitted URL offers at write time: a
// HOSTNAME that resolves to a blocked address passes here, because at
// write time there is nothing but a name. That half — DNS rebinding — is
// closed at SEND time by channel's guarded dialler, which inspects the
// address actually resolved. Both layers call
// channel.RefuseInternalIP, so there is one definition of "internal".
//
// Neither layer is redundant. This one gives the operator an error in
// the SPA, at the moment they save, naming the address and why; the
// send-time one catches what no write-time check can see. Breaking
// either alone leaves the other holding, which is why they have separate
// tests and separate mutations.
func ValidateWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("`url` is not a valid URL: %w", err)
	}
	if u.Scheme != "https" {
		// http is refused rather than upgraded. The credential is an
		// HMAC secret, not a bearer token, so plaintext would not leak
		// it — but the event body names the failing stack and service,
		// and that is the operator's infrastructure inventory.
		return fmt.Errorf("`url` must be https:// (got %q); an event body names the failing stack and service and must not cross the network in the clear", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("`url` has no host")
	}
	ip := net.ParseIP(host)
	if ip == nil {
		// A hostname. Allowed here — see the rebinding note above; the
		// send-time dialler is what covers it.
		return nil
	}
	if err := channel.RefuseInternalIP(ip); err != nil {
		return fmt.Errorf("`url` points at %w", err)
	}
	return nil
}
