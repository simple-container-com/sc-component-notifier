// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"context"
	"fmt"

	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

// PreDestroy logs and returns. Fire-and-forget.
//
// SC core calls it for the component's own resource and for every child
// (publisher) stack destroy. Deregistering the publisher here is not
// possible with today's core: DELETE /api/v1/tenants/{stack} needs an
// operator token or a register/deregister token for that stack, and
// PreDestroy receives only the child's stack outputs, its client
// descriptor and the destroy params. ComputeProcess cannot add a stack
// output (ComputeProcessResponse has env vars, placeholders, urn and tpl
// extensions only, and core re-exports outputs for Provision alone),
// the signingKey lives in the parent stack, and SCCore.ResolveSecret is
// unimplemented. The service route is ready for the day core forwards
// such a token.
func PreDestroy(_ context.Context, publisher *scPlugin.Publisher, req *scpluginv1.PreDestroyRequest) error {
	publisher.Info("pre-destroy", fmt.Sprintf("notifier component resource_type=%q stack=%q env=%q",
		req.GetResourceType(), req.GetHeader().GetStackName(), req.GetHeader().GetEnvironment()))

	outputs := req.GetStackOutputs()
	publisher.Info("pre-destroy", fmt.Sprintf("stack outputs: %d key(s); tenant deregistration is operator-driven (DELETE /api/v1/tenants/%s)", len(outputs), req.GetHeader().GetStackName()))

	return nil
}
