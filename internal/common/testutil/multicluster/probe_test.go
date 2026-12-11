// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package multicluster

import (
	"sync/atomic"
	"testing"

	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
)

func TestAssertSetupFailsOnUnprobeableKinds_RunsTheSetupOncePerKind(t *testing.T) {
	scheme := runtime.NewScheme()
	gomega.NewWithT(t).Expect(clientgoscheme.AddToScheme(scheme)).To(gomega.Succeed())
	probed := []schema.GroupVersionKind{
		corev1.SchemeGroupVersion.WithKind("Service"),
		appsv1.SchemeGroupVersion.WithKind("Deployment"),
	}

	var calls atomic.Int32
	t.Run("probe", func(t *testing.T) {
		// A setup that probes every listed kind, as a reconciler probes its
		// optional kinds, returns the error of the one the manager cannot map.
		AssertSetupFailsOnUnprobeableKinds(t, scheme, func(mgr mcmanager.Manager) error {
			calls.Add(1)
			for _, gvk := range probed {
				if _, err := mgr.GetLocalManager().GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
					return err
				}
			}
			return nil
		}, probed...)
	})

	gomega.NewWithT(t).Expect(calls.Load()).To(gomega.BeEquivalentTo(len(probed)))
}
