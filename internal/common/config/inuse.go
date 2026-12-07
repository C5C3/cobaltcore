// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"context"
	"fmt"
	"sync"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// References collects the ConfigMap and Secret names a group of pod specs
// mounts, the observation behind PruneOptions.InUse.
type References struct {
	configMaps, secrets sets.Set[string]
}

// addPodSpec records every ConfigMap and Secret spec mounts, directly or
// through a projected volume.
func (r *References) addPodSpec(spec *corev1.PodSpec) {
	if r.configMaps == nil {
		r.configMaps, r.secrets = sets.New[string](), sets.New[string]()
	}
	for i := range spec.Volumes {
		switch v := &spec.Volumes[i]; {
		case v.ConfigMap != nil:
			r.configMaps.Insert(v.ConfigMap.Name)
		case v.Secret != nil:
			r.secrets.Insert(v.Secret.SecretName)
		case v.Projected != nil:
			for _, p := range v.Projected.Sources {
				if p.ConfigMap != nil {
					r.configMaps.Insert(p.ConfigMap.Name)
				} else if p.Secret != nil {
					r.secrets.Insert(p.Secret.Name)
				}
			}
		}
	}
}

// ReferenceSource records what one workload collection mounts into refs. It
// fails rather than leave a partial observation that would unpin a revision.
type ReferenceSource func(ctx context.Context, refs *References) error

// JobReferences returns a source over every Job in namespace, finished or not:
// migration Jobs carry no app labels to select on, and a Job kept for its
// status still holds its revision.
func JobReferences(reader client.Reader, namespace string) ReferenceSource {
	return func(ctx context.Context, refs *References) error {
		var jobs batchv1.JobList
		if err := reader.List(ctx, &jobs, client.InNamespace(namespace), client.UnsafeDisableDeepCopy); err != nil {
			return fmt.Errorf("listing Jobs in namespace %s: %w", namespace, err)
		}
		for i := range jobs.Items {
			refs.addPodSpec(&jobs.Items[i].Spec.Template.Spec)
		}
		return nil
	}
}

// PodReferences returns a source over the pods in namespace matching opts that
// have not terminated: a pod draining after a rollout still mounts its revision.
func PodReferences(reader client.Reader, namespace string, opts ...client.ListOption) ReferenceSource {
	opts = append([]client.ListOption{client.InNamespace(namespace), client.UnsafeDisableDeepCopy}, opts...)
	return func(ctx context.Context, refs *References) error {
		var pods corev1.PodList
		if err := reader.List(ctx, &pods, opts...); err != nil {
			return fmt.Errorf("listing Pods in namespace %s: %w", namespace, err)
		}
		for i := range pods.Items {
			if phase := pods.Items[i].Status.Phase; phase != corev1.PodSucceeded && phase != corev1.PodFailed {
				refs.addPodSpec(&pods.Items[i].Spec)
			}
		}
		return nil
	}
}

// InUseLookup runs its sources at most once, on the first prune of a pass
// that has history to delete, and serves that observation, or its error, to
// every prune of the pass through methods of the PruneOptions.InUse signature.
// Build one per pass and do not modify the returned sets.
type InUseLookup struct {
	sources []ReferenceSource
	once    sync.Once
	refs    References
	err     error
}

// NewInUseLookup returns a lookup over sources.
func NewInUseLookup(sources ...ReferenceSource) *InUseLookup {
	return &InUseLookup{sources: sources}
}

// ConfigMaps returns the ConfigMap names the sources' pods mount.
func (l *InUseLookup) ConfigMaps(ctx context.Context) (sets.Set[string], error) {
	err := l.observe(ctx)
	return l.refs.configMaps, err
}

// Secrets returns the Secret names the sources' pods mount.
func (l *InUseLookup) Secrets(ctx context.Context) (sets.Set[string], error) {
	err := l.observe(ctx)
	return l.refs.secrets, err
}

func (l *InUseLookup) observe(ctx context.Context) error {
	l.once.Do(func() {
		for _, source := range l.sources {
			if l.err = source(ctx, &l.refs); l.err != nil {
				l.refs = References{}
				return
			}
		}
	})
	return l.err
}
