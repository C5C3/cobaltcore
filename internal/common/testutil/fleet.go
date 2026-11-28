// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package testutil

import (
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/c5c3/cobaltcore/internal/common/deployment"
)

// SettledDeployment returns a Deployment that deployment.FleetSettled reads as
// settled for sizing and pods: it carries the sizing in
// deployment.SQLConnectionCapAnnotation, the controller observed its
// generation, all pods run the current template, and none is Terminating.
// Operator tests seed it as a fleet member and change one field to unsettle it.
func SettledDeployment(namespace, name, sizing string, pods int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Generation:  1,
			Annotations: map[string]string{deployment.SQLConnectionCapAnnotation: sizing},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1,
			Replicas:           pods,
			UpdatedReplicas:    pods,
		},
	}
}
