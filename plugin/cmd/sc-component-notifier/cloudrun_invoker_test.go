// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import "testing"

func TestComponentDefaults_CloudRunInvoker(t *testing.T) {
	cr := resolveDefaults(t)["cloudrun"].(map[string]any)
	if cr["invoker"] != "public-iam-disabled" {
		t.Fatalf("invoker = %#v: allUsers is rejected under Domain Restricted Sharing", cr["invoker"])
	}
}
