// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SQLConnectionCapAnnotation records, on a Deployment, the connection cap
// sizing its operator computed from the spec that rendered it. The value is
// the operator's sizing string: the cap in decimal, or one figure per SQL user
// joined by a slash when the operator sizes more than one.
const SQLConnectionCapAnnotation = "cobaltcore.c5c3.io/sql-connection-cap"

// RollingUpdateReserve is the pod count a cap formula adds to every rolling
// fleet on top of FleetMember.Pods: the surge pod a rollout (maxSurge=1,
// maxUnavailable=0) starts and the old pod it replaces, still Terminating.
// Recreate fleets add none.
const RollingUpdateReserve int32 = 2

// FleetMember is one Deployment whose pods connect under a sized SQL user cap.
type FleetMember struct {
	Name string // the Deployment's name
	Pods int32  // the pod count the cap formula counts for it, before RollingUpdateReserve
}

// FleetSettled reports whether every member Deployment runs the fleet that the
// cap sizing was computed for, so a lower cap may reach the SQL user. A member
// is unsettled while any of these holds:
//
//   - its SQLConnectionCapAnnotation differs from sizing, so the Deployment
//     step has not yet applied the spec the cap was sized from;
//   - TemplateConverged is false, so the controller has not observed the
//     latest generation or an old-template pod survives;
//   - Status.Replicas exceeds m.Pods, so the surplus pods of a scale-down
//     still run;
//   - Status.TerminatingReplicas is above zero, so a pod still holds its
//     connections on the way out.
//
// A member whose Deployment does not exist counts as settled (a first install,
// or a member that was removed), and no members at all is a settled fleet. On
// a cluster that does not report terminatingReplicas the field is nil and
// reads as zero, so there the hold ends once the replica count and the
// template have converged.
//
// c may be the cached client: a stale read can only report a fleet as
// unsettled for longer, which keeps the higher cap.
func FleetSettled(ctx context.Context, c client.Reader, namespace, sizing string, members []FleetMember) (bool, error) {
	for _, m := range members {
		deploy := &appsv1.Deployment{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: m.Name}, deploy); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return false, fmt.Errorf("reading Deployment %s/%s: %w", namespace, m.Name, err)
		}
		if deploy.Annotations[SQLConnectionCapAnnotation] != sizing ||
			!TemplateConverged(deploy) ||
			deploy.Status.Replicas > m.Pods ||
			ptr.Deref(deploy.Status.TerminatingReplicas, 0) > 0 {
			return false, nil
		}
	}
	return true, nil
}
