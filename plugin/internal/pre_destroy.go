// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package notifier

import (
	"context"
	"fmt"

	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
)

// PreDestroy logs and, on a publisher (child) stack destroy, deregisters the
// publisher from every notifier it used (see DeregisterUsed). It never
// returns an error.
func PreDestroy(ctx context.Context, publisher *scPlugin.Publisher, req *scpluginv1.PreDestroyRequest) error {
	publisher.Info("pre-destroy", fmt.Sprintf("notifier component resource_type=%q stack=%q env=%q used=%d",
		req.GetResourceType(), req.GetHeader().GetStackName(), req.GetHeader().GetEnvironment(), len(req.GetUsedResources())))
	DeregisterUsed(ctx, publisher, req)
	return nil
}
