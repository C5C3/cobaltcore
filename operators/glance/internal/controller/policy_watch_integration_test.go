// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package controller

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"
	"sigs.k8s.io/multicluster-runtime/providers/single"

	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	"github.com/c5c3/cobaltcore/internal/common/policy"
	commonenvtest "github.com/c5c3/cobaltcore/internal/common/testutil/envtest"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
)

// Only the production policy watch drives this controller. Rendering cannot
// pass incidentally through a Glance update, a child watch, or a timed retry.
func TestPolicyConfigMapWatchAcrossClusters(t *testing.T) {
	commonenvtest.SkipIfEnvTestUnavailable(t)
	g := NewWithT(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scheme := commonenvtest.BuildScheme(glancev1alpha1.AddToScheme)
	mgmt, mgmtCfg := commonenvtest.StartEnvTestWithConfig(t, scheme, []string{filepath.Join("..", "..", "config", "crd", "bases")})
	target, targetCfg := commonenvtest.StartEnvTestWithConfig(t, scheme, nil)
	targetCluster, err := cluster.New(targetCfg, func(o *cluster.Options) { o.Scheme = scheme })
	g.Expect(err).NotTo(HaveOccurred())
	mgr, err := mcmanager.New(mgmtCfg, single.New("target", targetCluster), ctrl.Options{
		Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
	})
	g.Expect(err).NotTo(HaveOccurred())
	local := mgr.GetLocalManager()
	g.Expect(local.Add(targetCluster)).To(Succeed())
	g.Expect(registerGlanceIndexes(ctx, local.GetFieldIndexer())).To(Succeed())
	for _, name := range []string{"local-glance", "placed-glance"} {
		glance := integrationGlance(name, "default")
		glance.Spec.PolicyOverrides = &commonv1.PolicySpec{ConfigMapRef: &corev1.LocalObjectReference{Name: "rules"}}
		if name == "placed-glance" {
			glance.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
		}
		g.Expect(mgmt.Create(ctx, glance)).To(Succeed())
	}

	type observation struct {
		glance, rendered string
		missing          bool
		err              error
	}
	seen := make(chan observation, 16)
	r := &GlanceReconciler{Client: local.GetClient(), Scheme: scheme, Resolver: mgr, Recorder: record.NewFakeRecorder(16)}
	targets := multicluster.TargetClusterOf(local.GetClient(), func(g *glancev1alpha1.Glance) *commonv1.TargetClusterRefSpec { return g.Spec.TargetClusterRef })
	b := mcbuilder.ControllerManagedBy(mgr).Named("glance-policy-watch-test").
		WithOptions(crcontroller.TypedOptions[mcreconcile.Request]{SkipNameValidation: new(true)})
	b = multicluster.WatchPolicyConfigMaps[glancev1alpha1.GlanceList](b, local.GetClient(), targets)
	g.Expect(b.Complete(mcreconcile.Func(func(ctx context.Context, req mcreconcile.Request) (ctrl.Result, error) {
		obs := observation{glance: req.Name}
		var glance glancev1alpha1.Glance
		if err := r.Get(ctx, req.NamespacedName, &glance); err != nil {
			return ctrl.Result{}, err
		}
		children, err := multicluster.ResolveChildrenClient(ctx, mgr, local.GetClient(), glance.Spec.TargetClusterRef)
		if err != nil {
			return ctrl.Result{}, err
		}
		_, art, err := r.reconcileConfig(ctx, children, &glance, backendsProjection{valid: true})
		if apierrors.IsNotFound(err) {
			obs.missing = true
		} else if err != nil {
			obs.err = err
		} else {
			reader, err := multicluster.ResolveChildrenAPIReader(ctx, mgr, local.GetAPIReader(), glance.Spec.TargetClusterRef)
			if err != nil {
				return ctrl.Result{}, err
			}
			var cm corev1.ConfigMap
			obs.err = reader.Get(ctx, client.ObjectKey{Namespace: glance.Namespace, Name: art.configMapName}, &cm)
			obs.rendered = cm.Data[policy.PolicyConfigMapKey]
		}
		select {
		case seen <- obs:
		case <-ctx.Done():
		}
		return ctrl.Result{}, nil
	}))).To(Succeed())
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	t.Cleanup(func() { cancel(); g.Eventually(stopped, eventuallyTimeout).Should(Receive(BeNil())) })

	expect := func(name, rule string) {
		t.Helper()
		var obs observation
		g.Eventually(seen, eventuallyTimeout).Should(Receive(&obs))
		g.Expect(obs.err).NotTo(HaveOccurred())
		g.Expect(obs.glance).To(Equal(name))
		g.Expect(obs.missing).To(Equal(rule == ""))
		if rule != "" {
			g.Expect(obs.rendered).To(ContainSubstring(rule))
		}
	}
	source := func(rule string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "rules", Namespace: "default"},
			Data:       map[string]string{policy.PolicyConfigMapKey: "get_image: " + rule},
		}
	}
	localCM := source("role:local")
	g.Expect(mgmt.Create(ctx, localCM)).To(Succeed())
	expect("local-glance", "role:local")
	cm := source("role:initial")
	g.Expect(target.Create(ctx, cm)).To(Succeed())
	expect("placed-glance", "role:initial")
	cm.Data[policy.PolicyConfigMapKey] = "get_image: role:edited"
	g.Expect(target.Update(ctx, cm)).To(Succeed())
	expect("placed-glance", "role:edited")
	localCM.Data[policy.PolicyConfigMapKey] = "get_image: role:local-edit"
	g.Expect(mgmt.Update(ctx, localCM)).To(Succeed())
	expect("local-glance", "role:local-edit")
	g.Expect(target.Delete(ctx, cm)).To(Succeed())
	expect("placed-glance", "")
	g.Expect(target.Create(ctx, source("role:restored"))).To(Succeed())
	expect("placed-glance", "role:restored")
	g.Consistently(seen, time.Second).ShouldNot(Receive())
}
