// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"slices"
	"testing"

	notifierApi "github.com/simple-container-com/sc-component-notifier/api"
)

func TestSchema_ComponentProvisionOnlyFields(t *testing.T) {
	resp, err := (&notifierPlugin{}).Schema(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m := resp.GetComponentProvisionOnlyFields()
	if len(m) != 1 {
		t.Fatalf("component_provision_only_fields = %v, want one entry for %q", m, notifierApi.ResourceType)
	}
	got := slices.Sorted(slices.Values(m[notifierApi.ResourceType].GetValues()))
	want := []string{"acceptLegacyTenantKey", "channels", "migrationToken", "operatorPassword", "operatorSigningKey", "schedulerToken"}
	if !slices.Equal(got, want) {
		t.Errorf("provision-only fields = %v, want %v", got, want)
	}
	for _, k := range []string{"signingKey", "ingress", "eventTokenTTL", "tenantEnvironments", "deregisterOnDestroy"} {
		if slices.Contains(got, k) {
			t.Errorf("%s is read by ComputeProcess and must never be provision-only", k)
		}
	}
}
