// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"testing"

	"github.com/simple-container-com/api/pkg/api"
)

func TestDeriveConsumerVersion(t *testing.T) {
	in := api.ResourceInput{
		Descriptor:  &api.ResourceDescriptor{Name: "scc-notifier"},
		StackParams: &api.StackParams{Version: "gke-v1"},
	}
	if got := deriveConsumerVersion(in); got != "gke-v1" {
		t.Fatalf("version = %q, want the consumer's deploy version, not the component name", got)
	}
	in.StackParams = nil
	if got := deriveConsumerVersion(in); got != "" {
		t.Fatalf("no stack params: version = %q, want empty", got)
	}
}
