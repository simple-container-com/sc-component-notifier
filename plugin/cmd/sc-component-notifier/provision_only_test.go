// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"slices"
	"testing"

	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"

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
	want := []string{"acceptLegacyTenantKey", "channels", "encryptionKey", "migrationToken", "operatorPassword", "operatorSigningKey", "previousEncryptionKeys", "schedulerToken"}
	if !slices.Equal(got, want) {
		t.Errorf("provision-only fields = %v, want %v", got, want)
	}
	for _, k := range []string{"signingKey", "ingress", "eventTokenTTL", "tenantEnvironments", "deregisterOnDestroy"} {
		if slices.Contains(got, k) {
			t.Errorf("%s is read by ComputeProcess and must never be provision-only", k)
		}
	}
}

func TestProcessorConfig_ProjectFromHeader(t *testing.T) {
	p := &notifierPlugin{}
	req := &scpluginv1.ComputeProcessRequest{Header: &scpluginv1.RequestHeader{StackName: "app--staging", ProjectName: "app"}}
	if got := p.processorConfig(req).Project; got != "app" {
		t.Errorf("Project = %q, want the header's project_name", got)
	}
	if got := p.processorConfig(&scpluginv1.ComputeProcessRequest{}).Project; got != "" {
		t.Errorf("Project from an older core = %q, want empty", got)
	}
}
