// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"context"
	"errors"
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// settledFleetDeployment is a member Deployment that runs the fleet sizing
// "12" was computed for: the annotation matches, the controller observed the
// latest generation, every one of its pods runs the current template, and no
// pod is Terminating.
func settledFleetDeployment(name string, pods int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "ns",
			Generation:  2,
			Annotations: map[string]string{SQLConnectionCapAnnotation: "12"},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 2,
			Replicas:           pods,
			UpdatedReplicas:    pods,
		},
	}
}

func TestFleetSettled(t *testing.T) {
	tests := []struct {
		name    string
		objects []client.Object
		members []FleetMember
		want    bool
	}{
		{
			name: "no members is a settled fleet",
			want: true,
		},
		{
			name:    "a member without a Deployment counts as settled",
			members: []FleetMember{{Name: "api", Pods: 3}},
			want:    true,
		},
		{
			name:    "a converged Deployment with the sizing and no Terminating pod is settled",
			objects: []client.Object{settledFleetDeployment("api", 3)},
			members: []FleetMember{{Name: "api", Pods: 3}},
			want:    true,
		},
		{
			name: "a terminatingReplicas of 0 is settled",
			objects: []client.Object{func() client.Object {
				d := settledFleetDeployment("api", 3)
				d.Status.TerminatingReplicas = ptr.To[int32](0)
				return d
			}()},
			members: []FleetMember{{Name: "api", Pods: 3}},
			want:    true,
		},
		{
			name: "a missing annotation is unsettled",
			objects: []client.Object{func() client.Object {
				d := settledFleetDeployment("api", 3)
				d.Annotations = nil
				return d
			}()},
			members: []FleetMember{{Name: "api", Pods: 3}},
		},
		{
			name: "an annotation of another sizing is unsettled",
			objects: []client.Object{func() client.Object {
				d := settledFleetDeployment("api", 3)
				d.Annotations[SQLConnectionCapAnnotation] = "22"
				return d
			}()},
			members: []FleetMember{{Name: "api", Pods: 3}},
		},
		{
			name: "an observedGeneration below the generation is unsettled",
			objects: []client.Object{func() client.Object {
				d := settledFleetDeployment("api", 3)
				d.Status.ObservedGeneration = 1
				return d
			}()},
			members: []FleetMember{{Name: "api", Pods: 3}},
		},
		{
			name: "updatedReplicas below replicas is unsettled",
			objects: []client.Object{func() client.Object {
				d := settledFleetDeployment("api", 3)
				d.Status.UpdatedReplicas = 2
				return d
			}()},
			members: []FleetMember{{Name: "api", Pods: 3}},
		},
		{
			name: "a status with no pod is unsettled",
			objects: []client.Object{func() client.Object {
				d := settledFleetDeployment("api", 3)
				d.Status.Replicas = 0
				d.Status.UpdatedReplicas = 0
				return d
			}()},
			members: []FleetMember{{Name: "api", Pods: 3}},
		},
		{
			name:    "more pods than the formula counts is unsettled",
			objects: []client.Object{settledFleetDeployment("api", 3)},
			members: []FleetMember{{Name: "api", Pods: 2}},
		},
		{
			name: "a Terminating pod is unsettled",
			objects: []client.Object{func() client.Object {
				d := settledFleetDeployment("api", 3)
				d.Status.TerminatingReplicas = ptr.To[int32](1)
				return d
			}()},
			members: []FleetMember{{Name: "api", Pods: 3}},
		},
		{
			name: "an unsettled second member makes the fleet unsettled",
			objects: []client.Object{
				settledFleetDeployment("api", 3),
				func() client.Object {
					d := settledFleetDeployment("worker", 2)
					d.Status.TerminatingReplicas = ptr.To[int32](1)
					return d
				}(),
			},
			members: []FleetMember{{Name: "api", Pods: 3}, {Name: "worker", Pods: 2}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			c := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(tt.objects...).Build()

			settled, err := FleetSettled(context.Background(), c, "ns", "12", tt.members)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(settled).To(Equal(tt.want))
		})
	}
}

// A read failure other than NotFound must not pass for a settled fleet: the
// caller would lower the cap from a fleet it never saw.
func TestFleetSettled_GetErrorIsWrapped(t *testing.T) {
	g := NewWithT(t)
	boom := errors.New("apiserver unavailable")
	c := fake.NewClientBuilder().WithScheme(newScheme()).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return boom
			},
		}).Build()

	settled, err := FleetSettled(context.Background(), c, "ns", "12", []FleetMember{{Name: "api", Pods: 3}})
	g.Expect(settled).To(BeFalse())
	g.Expect(err).To(MatchError(boom))
	g.Expect(strings.HasPrefix(err.Error(), "reading Deployment ns/api:")).To(BeTrue(), err.Error())
}
