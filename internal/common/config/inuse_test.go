// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"errors"
	"testing"

	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// A lookup runs its sources once, on first use, over every Job in the namespace
// and the live selected pods. A failing source fails it without partial names.
func TestInUseLookup(t *testing.T) {
	g := NewGomegaWithT(t)
	mounts := func(name string) corev1.PodSpec {
		ref, projected := corev1.LocalObjectReference{Name: name}, corev1.LocalObjectReference{Name: name + "-projected"}
		return corev1.PodSpec{Volumes: []corev1.Volume{
			{VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: ref}}},
			{VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: name}}},
			{VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
				{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: projected}},
				{Secret: &corev1.SecretProjection{LocalObjectReference: projected}},
			}}}},
		}}
	}
	finishedJob := func(name, namespace string) client.Object {
		return &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec:       batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: mounts(name)}},
			Status:     batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}},
		}
	}
	pod := func(name, app string, phase corev1.PodPhase) client.Object {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{"app": app}},
			Spec:       mounts(name), Status: corev1.PodStatus{Phase: phase},
		}
	}
	c := fake.NewClientBuilder().WithObjects(finishedJob("job", "default"), finishedJob("elsewhere", "other"),
		pod("pod", "api", corev1.PodRunning), pod("done", "api", corev1.PodSucceeded), pod("unselected", "web", corev1.PodRunning)).Build()
	calls := 0
	count := func(context.Context, *References) error { calls++; return nil }

	lookup := NewInUseLookup(JobReferences(c, "default"), PodReferences(c, "default", client.MatchingLabels{"app": "api"}), count)
	g.Expect(calls).To(BeZero())
	for _, observe := range []func(context.Context) (sets.Set[string], error){lookup.ConfigMaps, lookup.Secrets} {
		names, err := observe(t.Context())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(names.UnsortedList()).To(ConsistOf("job", "job-projected", "pod", "pod-projected"))
	}
	g.Expect(calls).To(Equal(1))

	boom := errors.New("pods is forbidden")
	failing := NewInUseLookup(JobReferences(c, "default"), count, func(context.Context, *References) error { return boom })
	for _, observe := range []func(context.Context) (sets.Set[string], error){failing.ConfigMaps, failing.Secrets} {
		names, err := observe(t.Context())
		g.Expect(err).To(MatchError(boom))
		g.Expect(names).To(BeNil())
	}
	g.Expect(calls).To(Equal(2))
}
