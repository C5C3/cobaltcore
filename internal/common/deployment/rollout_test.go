// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"testing"

	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// rolledOutDeployment returns a Deployment of three replicas whose rollout of
// generation 2 has completed.
func rolledOutDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](3)},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 2, Replicas: 3, UpdatedReplicas: 3, ReadyReplicas: 3, AvailableReplicas: 3,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}},
		},
	}
}

// TestRolledOut pins the strict gate against the surge-tolerant
// IsDeploymentReady: pods that predate the template, are not yet available, or
// are left over from a scale-down keep the Deployment ready, but it has not
// rolled out.
func TestRolledOut(t *testing.T) {
	setCounts := func(d *appsv1.Deployment, n int32) {
		d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas = n, n, n, n
	}
	cases := []struct {
		name             string
		mutate           func(*appsv1.Deployment)
		ready, rolledOut bool
	}{
		{"converged", func(*appsv1.Deployment) {}, true, true},
		{"status predating the template", func(d *appsv1.Deployment) { d.Status.ObservedGeneration = 1 }, false, false},
		{"old ready pods while a surge pod fails", func(d *appsv1.Deployment) {
			d.Status.Replicas, d.Status.UpdatedReplicas = 4, 1
		}, true, false},
		{"ready replica not yet available", func(d *appsv1.Deployment) { d.Status.AvailableReplicas-- }, true, false},
		{"scale-down not finished", func(d *appsv1.Deployment) { d.Spec.Replicas = ptr.To[int32](2) }, true, false},
		{"HPA-owned count converged at one", func(d *appsv1.Deployment) { d.Spec.Replicas = nil; setCounts(d, 1) }, true, true},
		{"scaled to zero with no pod left", func(d *appsv1.Deployment) { d.Spec.Replicas = ptr.To[int32](0); setCounts(d, 0) }, true, true},
		{"scaled to zero with pods still counted", func(d *appsv1.Deployment) { d.Spec.Replicas = ptr.To[int32](0) }, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			deploy := rolledOutDeployment()
			tc.mutate(deploy)

			g.Expect(IsDeploymentReady(deploy)).To(Equal(tc.ready))
			g.Expect(RolledOut(deploy)).To(Equal(tc.rolledOut))
		})
	}
}

// TestRolloutStalled covers the stall report: only a ProgressDeadlineExceeded
// observation of the current generation counts.
func TestRolloutStalled(t *testing.T) {
	cases := []struct {
		name       string
		generation int64
		status     corev1.ConditionStatus
		reason     string
		stalled    bool
	}{
		{"the current rollout exceeded its deadline", 2, corev1.ConditionFalse, ReasonProgressDeadlineExceeded, true},
		{"a deadline reported for an earlier generation", 3, corev1.ConditionFalse, ReasonProgressDeadlineExceeded, false},
		{"a rollout still progressing", 2, corev1.ConditionTrue, "ReplicaSetUpdated", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			deploy := rolledOutDeployment()
			deploy.Generation = tc.generation
			deploy.Status.Conditions = append(deploy.Status.Conditions, appsv1.DeploymentCondition{
				Type: appsv1.DeploymentProgressing, Status: tc.status, Reason: tc.reason, Message: "timed out progressing",
			})

			if tc.stalled {
				g.Expect(RolloutStalled(deploy)).To(Equal(&deploy.Status.Conditions[1]))
			} else {
				g.Expect(RolloutStalled(deploy)).To(BeNil())
			}
		})
	}
}
