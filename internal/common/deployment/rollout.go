// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// ReasonProgressDeadlineExceeded is the reason of the Progressing=False
// condition the deployment controller sets once the rollout of a Deployment's
// current template exceeds spec.progressDeadlineSeconds.
const ReasonProgressDeadlineExceeded = "ProgressDeadlineExceeded"

// RolledOut reports whether a Deployment has fully converged onto its current
// pod template at its desired replica count: the deployment controller has
// observed the latest generation, and every replica it counts is updated,
// ready and available, with no surge pod or old-template pod left. The desired
// count is .spec.replicas, or one when it is unset, the value EnsureDeployment
// writes on create for an HPA-owned count. A Deployment scaled to zero has
// rolled out once it counts no pod.
//
// It is the strictest of the readiness views in this package.
// IsDeploymentReady is surge-tolerant: the pods of the previous template keep
// it true while the pods of a new one never become ready. TemplateConverged
// ignores readiness and the replica count, which is what narrowing a Service
// selector needs. RolledOut is the gate wherever an old pod must not vouch for
// the current template: a readiness condition stamped at the current
// generation, the RollingUpdate → Contracting flip that drops what old-image
// pods still read, and the retirement of a config revision a pod may still
// mount.
//
// The status counts no terminating pod, though such a pod mounts its revision
// until it is gone. Only two callers guard it: Nova's config prune pins what
// its pods mount and Neutron's BGP cleanup reads TerminatingReplicas.
func RolledOut(deploy *appsv1.Deployment) bool {
	if deploy.Status.ObservedGeneration < deploy.Generation {
		return false
	}
	desired := ptr.Deref(deploy.Spec.Replicas, 1)
	return deploy.Status.UpdatedReplicas == desired &&
		deploy.Status.ReadyReplicas == desired &&
		deploy.Status.AvailableReplicas == desired &&
		deploy.Status.Replicas == desired
}

// RolloutStalled returns the Progressing condition of a Deployment whose
// controller gave up on the current pod template
// (ReasonProgressDeadlineExceeded), or nil while that rollout still progresses
// or has completed. Only an observation of the current generation counts: a
// newer spec starts a new progress deadline.
//
// The Deployment keeps Available=True meanwhile on the pods of the previous
// template, so a caller reports the condition's reason and message on its own
// readiness condition rather than wait on RolledOut without saying why.
func RolloutStalled(deploy *appsv1.Deployment) *appsv1.DeploymentCondition {
	if deploy.Status.ObservedGeneration != deploy.Generation {
		return nil
	}
	for i := range deploy.Status.Conditions {
		c := &deploy.Status.Conditions[i]
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse &&
			c.Reason == ReasonProgressDeadlineExceeded {
			return c
		}
	}
	return nil
}
