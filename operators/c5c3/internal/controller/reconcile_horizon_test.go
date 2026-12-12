// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Tests for the Horizon sub-reconciler.
package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	c5c3v1alpha1 "github.com/c5c3/cobaltcore/operators/c5c3/api/v1alpha1"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// horizonTestScheme registers c5c3, client-go, horizon, and keystone types.
func horizonTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("adding client-go scheme: %v", err)
	}
	if err := c5c3v1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("adding c5c3 scheme: %v", err)
	}
	if err := horizonv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("adding horizon scheme: %v", err)
	}
	// reconcileHorizon lists the KeystoneIdentityBackend CRs attached to the
	// Keystone child to project the websso choices and domain dropdown.
	if err := keystonev1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("adding keystone scheme: %v", err)
	}
	return s
}

// horizonControlPlane builds a ControlPlane with services.horizon set and a
// KeystoneReady=True condition already set (gate passed).
func horizonControlPlane() *c5c3v1alpha1.ControlPlane {
	cp := &c5c3v1alpha1.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "cp",
			Namespace:  "default",
			Generation: 1,
			UID:        types.UID("cp-uid"),
		},
		Spec: c5c3v1alpha1.ControlPlaneSpec{
			OpenStackRelease: "2026.1",
			Region:           "RegionOne",
			Infrastructure: &c5c3v1alpha1.InfrastructureSpec{
				Database: commonv1.DatabaseSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "openstack-db"},
					Database:   "keystone",
					SecretRef:  commonv1.SecretRefSpec{Name: "keystone-db"},
				},
				Cache: commonv1.CacheSpec{
					ClusterRef: &corev1.LocalObjectReference{Name: "openstack-memcached"},
					Backend:    "dogpile.cache.pymemcache",
					Replicas:   3,
				},
			},
			Services: c5c3v1alpha1.ServicesSpec{
				Keystone: &c5c3v1alpha1.ServiceKeystoneSpec{},
				Horizon:  &c5c3v1alpha1.ServiceHorizonSpec{},
			},
			KORC: c5c3v1alpha1.KORCSpec{
				AdminCredential: c5c3v1alpha1.AdminCredentialSpec{
					PasswordSecretRef: commonv1.SecretRefSpec{Name: "keystone-admin"},
				},
			},
		},
	}
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type:               conditionTypeKeystoneReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: 1,
		Reason:             "KeystoneReady",
		Message:            "ready",
	})
	return cp
}

func newHorizonTestReconciler(t *testing.T, objs ...client.Object) *ControlPlaneReconciler {
	t.Helper()
	s := horizonTestScheme(t)
	cb := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...)
	cb = cb.WithStatusSubresource(&c5c3v1alpha1.ControlPlane{}, &horizonv1alpha1.Horizon{})
	return &ControlPlaneReconciler{Client: cb.Build(), Scheme: s}
}

// horizonBackend builds a KeystoneIdentityBackend attached to the Keystone
// child of the horizonControlPlane fixture ("cp-keystone").
func horizonBackend(name string, typ keystonev1alpha1.IdentityBackendType, domain string, ready bool) *keystonev1alpha1.KeystoneIdentityBackend {
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	return &keystonev1alpha1.KeystoneIdentityBackend{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: keystonev1alpha1.KeystoneIdentityBackendSpec{
			KeystoneRef: keystonev1alpha1.KeystoneRefSpec{Name: "cp-keystone"},
			Domain:      keystonev1alpha1.DomainSpec{Name: domain},
			Type:        typ,
		},
		Status: keystonev1alpha1.KeystoneIdentityBackendStatus{
			Conditions: []metav1.Condition{{Type: "Ready", Status: status, Reason: "Test"}},
		},
	}
}

func getProjectedHorizon(t *testing.T, c client.Client, cp *c5c3v1alpha1.ControlPlane) *horizonv1alpha1.Horizon {
	t.Helper()
	h := &horizonv1alpha1.Horizon{}
	key := types.NamespacedName{Name: horizonName(cp), Namespace: childNamespace(cp)}
	if err := c.Get(context.Background(), key, h); err != nil {
		t.Fatalf("getting projected Horizon %s: %v", key, err)
	}
	return h
}

func TestReconcileHorizon_ImageTagFromRelease(t *testing.T) {
	// Two rows prove the tag is DERIVED from openStackRelease (a different
	// release yields a different tag), rather than coincidentally matching a
	// single literal.
	for _, tt := range []struct {
		release string
		wantTag string
	}{
		{release: "2026.1", wantTag: "2026.1"},
		{release: "2026.2", wantTag: "2026.2"},
	} {
		t.Run(tt.release, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := horizonControlPlane()
			cp.Spec.OpenStackRelease = tt.release
			r := newHorizonTestReconciler(t, cp)

			_, err := r.reconcileHorizon(context.Background(), cp)
			g.Expect(err).NotTo(HaveOccurred())

			h := getProjectedHorizon(t, r.Client, cp)
			g.Expect(h.Spec.Image.Repository).To(Equal("ghcr.io/c5c3/horizon"))
			g.Expect(h.Spec.Image.Tag).To(Equal(tt.wantTag))
		})
	}
}

func TestReconcileHorizon_ImageOverrideWins(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Services.Horizon.Image = &commonv1.ImageSpec{
		Repository: "registry.example.com/mirror/horizon",
		Tag:        "custom",
	}
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.Image.Repository).To(Equal("registry.example.com/mirror/horizon"))
	g.Expect(h.Spec.Image.Tag).To(Equal("custom"))
}

// TestReconcileHorizon_ProjectsSecretStoreRef verifies the ControlPlane's
// spec.secretStoreRef is projected onto the Horizon child.
func TestReconcileHorizon_ProjectsSecretStoreRef(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{
		Kind: commonv1.SecretStoreKindNamespaced, Name: "openbao-tenant-store",
	}
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.SecretStoreRef).NotTo(BeNil(), "the ControlPlane store ref must be projected onto the Horizon child")
	g.Expect(h.Spec.SecretStoreRef.Kind).To(Equal(commonv1.SecretStoreKindNamespaced))
	g.Expect(h.Spec.SecretStoreRef.Name).To(Equal("openbao-tenant-store"))
}

// TestReconcileHorizon_DefaultsSecretStoreRefToTenantStore verifies a
// ControlPlane without an explicit store ref projects the operator-provisioned
// per-tenant namespaced store onto the Horizon child.
func TestReconcileHorizon_DefaultsSecretStoreRefToTenantStore(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.SecretStoreRef).NotTo(BeNil(),
		"a nil ControlPlane store ref must project the per-tenant store, not nil")
	g.Expect(h.Spec.SecretStoreRef.Kind).To(Equal(commonv1.SecretStoreKindNamespaced))
	g.Expect(h.Spec.SecretStoreRef.Name).To(Equal("openbao-tenant-store"))
}

func TestReconcileHorizon_NotManagedWhenUnset(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Services.Horizon = nil
	// A set spec.imagePullPolicy has nothing to project without the service.
	cp.Spec.ImagePullPolicy = corev1.PullIfNotPresent
	r := newHorizonTestReconciler(t, cp)

	res, err := r.reconcileHorizon(context.Background(), cp)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeHorizonReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("HorizonNotManaged"))
	// No child was created.
	var list horizonv1alpha1.HorizonList
	g.Expect(r.Client.List(context.Background(), &list)).To(Succeed())
	g.Expect(list.Items).To(BeEmpty())
}

// TestReconcileHorizon_NilInfrastructureDoesNotPanic exercises the defensive
// nil-Infrastructure guard. An External-mode ControlPlane omits
// spec.infrastructure, so the dashboard cache projection has nothing to
// DeepCopy. The fixture carries KeystoneReady=True, so without a local guard the
// projection's cp.Spec.Infrastructure.Cache deref would panic once the
// KeystoneReady gate is passed. The guard must instead requeue.
func TestReconcileHorizon_NilInfrastructureDoesNotPanic(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Infrastructure = nil
	r := newHorizonTestReconciler(t, cp)

	res, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))

	// No Horizon child is projected against the absent infrastructure.
	var list horizonv1alpha1.HorizonList
	g.Expect(r.Client.List(context.Background(), &list)).To(Succeed())
	g.Expect(list.Items).To(BeEmpty())
}

func TestReconcileHorizon_UnsetPreservesChildByDefault(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	r := newHorizonTestReconciler(t, cp)

	// Project the child first, then unset the block WITHOUT the opt-in
	// annotation: the child must be preserved.
	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	cp.Spec.Services.Horizon = nil

	_, err = r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h).NotTo(BeNil(), "child must be preserved without the opt-in annotation")
	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeHorizonReady)
	g.Expect(cond.Reason).To(Equal("HorizonNotManaged"))
	g.Expect(cond.Message).To(ContainSubstring(horizonDeletionAllowedAnnotation))
}

func TestReconcileHorizon_UnsetDeletesChildWithOptIn(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	cp.Spec.Services.Horizon = nil
	cp.Annotations = map[string]string{horizonDeletionAllowedAnnotation: "true"}

	_, err = r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	var list horizonv1alpha1.HorizonList
	g.Expect(r.Client.List(context.Background(), &list)).To(Succeed())
	g.Expect(list.Items).To(BeEmpty(), "opt-in annotation must delete the orphaned child")
}

func TestReconcileHorizon_GatedOnKeystoneReady(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	// Flip the gate to False.
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type:               conditionTypeKeystoneReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: 1,
		Reason:             "WaitingForKeystone",
		Message:            "not ready",
	})
	r := newHorizonTestReconciler(t, cp)

	res, err := r.reconcileHorizon(context.Background(), cp)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(keystoneInfraGateRequeueAfter))
	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeHorizonReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForKeystone"))

	// The gate blocked projection: no child exists.
	var list horizonv1alpha1.HorizonList
	g.Expect(r.Client.List(context.Background(), &list)).To(Succeed())
	g.Expect(list.Items).To(BeEmpty())
}

func TestReconcileHorizon_CacheDeepCopiedFromInfrastructure(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.Cache.ClusterRef).NotTo(BeNil())
	g.Expect(h.Spec.Cache.ClusterRef.Name).To(Equal("openstack-memcached"))
	// DeepCopy: the child's pointer must not alias the ControlPlane's spec.
	g.Expect(h.Spec.Cache.ClusterRef).NotTo(BeIdenticalTo(cp.Spec.Infrastructure.Cache.ClusterRef))
	// The shared CacheSpec.Backend is overloaded: infrastructure.cache.backend
	// holds the oslo.cache dogpile path Keystone consumes, but the dashboard
	// renders spec.cache.backend verbatim as the Django CACHES backend. The
	// projection must translate it to an importable Django class, never carry
	// the dogpile path through (which makes Django 500 on the login page the
	// probes hit).
	g.Expect(h.Spec.Cache.Backend).To(Equal(horizonv1alpha1.DefaultCacheBackend))
	g.Expect(h.Spec.Cache.Backend).NotTo(Equal(cp.Spec.Infrastructure.Cache.Backend))
}

func TestReconcileHorizon_KeystoneEndpointDerivation(t *testing.T) {
	// The dashboard's Django backend connects to spec.keystoneEndpoint
	// server-side, so the projection must always use the cluster-local
	// convention URL. External exposure (gateway hostname, explicit
	// publicEndpoint) must NOT leak into it: those URLs may only resolve
	// outside the cluster (a kind port-mapping, an external LB) and would
	// break every dashboard login.
	tests := []struct {
		name   string
		mutate func(cp *c5c3v1alpha1.ControlPlane)
		want   string
	}{
		{
			name:   "convention URL by default",
			mutate: func(*c5c3v1alpha1.ControlPlane) {},
			want:   "http://cp-keystone.default.svc:5000/v3",
		},
		{
			name: "gateway hostname does not leak in",
			mutate: func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Services.Keystone.Gateway = &commonv1.GatewaySpec{
					ParentRef: commonv1.GatewayParentRefSpec{Name: "openstack-gw"},
					Hostname:  "keystone.example.com",
				}
			},
			want: "http://cp-keystone.default.svc:5000/v3",
		},
		{
			name: "explicit publicEndpoint does not leak in",
			mutate: func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Services.Keystone.Gateway = &commonv1.GatewaySpec{
					ParentRef: commonv1.GatewayParentRefSpec{Name: "openstack-gw"},
					Hostname:  "keystone.example.com",
				}
				cp.Spec.Services.Keystone.PublicEndpoint = "https://keystone.example.com:8443/v3"
			},
			want: "http://cp-keystone.default.svc:5000/v3",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := horizonControlPlane()
			tc.mutate(cp)
			r := newHorizonTestReconciler(t, cp)

			_, err := r.reconcileHorizon(context.Background(), cp)
			g.Expect(err).NotTo(HaveOccurred())

			h := getProjectedHorizon(t, r.Client, cp)
			g.Expect(h.Spec.KeystoneEndpoint).To(Equal(tc.want))
		})
	}
}

func TestReconcileHorizon_SecretKeyRefDefaultAndOverride(t *testing.T) {
	g := NewGomegaWithT(t)

	// Default: the kind-infrastructure shim Secret.
	cp := horizonControlPlane()
	r := newHorizonTestReconciler(t, cp)
	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.SecretKeyRef.Name).To(Equal("horizon-secret-key"))
	g.Expect(h.Spec.SecretKeyRef.Key).To(Equal("secret-key"))

	// Override wins.
	cp2 := horizonControlPlane()
	cp2.Name = "cp2"
	cp2.Spec.Services.Horizon.SecretKeyRef = &commonv1.SecretRefSpec{Name: "tenant-key", Key: "custom"}
	r2 := newHorizonTestReconciler(t, cp2)
	_, err = r2.reconcileHorizon(context.Background(), cp2)
	g.Expect(err).NotTo(HaveOccurred())
	h2 := getProjectedHorizon(t, r2.Client, cp2)
	g.Expect(h2.Spec.SecretKeyRef.Name).To(Equal("tenant-key"))
	g.Expect(h2.Spec.SecretKeyRef.Key).To(Equal("custom"))
}

func TestReconcileHorizon_ReplicasPassthrough(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Sizing = sizingOf(c5c3v1alpha1.SizingSpec{Horizon: &c5c3v1alpha1.HorizonSizingSpec{
		API: &c5c3v1alpha1.HorizonAPISizingSpec{DeploymentSizingSpec: deploymentReplicas(5)},
	}})
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.Deployment.Replicas).To(Equal(int32(5)))
}

func TestReconcileHorizon_ReplicasRevertsToDefaultWhenCleared(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Sizing = sizingOf(c5c3v1alpha1.SizingSpec{Horizon: &c5c3v1alpha1.HorizonSizingSpec{
		API: &c5c3v1alpha1.HorizonAPISizingSpec{DeploymentSizingSpec: deploymentReplicas(8)},
	}})
	r := newHorizonTestReconciler(t, cp)
	ctx := context.Background()

	// First projection pins the child at the override.
	_, err := r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.Deployment.Replicas).To(Equal(int32(8)))

	// Clearing the override must revert the child to the operator default,
	// not leave the previously-projected value pinned on the fetched child.
	cp.Spec.Sizing = nil
	_, err = r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	h = getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.Deployment.Replicas).To(Equal(commonv1.DefaultReplicas))
}

// TestReconcileHorizon_ExtraConfigProjectedVerbatim proves the dashboard's flat
// Django extraConfig block is projected onto the child verbatim, and that the
// child never aliases cp.Spec: mutating the projected map (a new key, and a
// value's Raw bytes) leaves the ControlPlane spec untouched.
func TestReconcileHorizon_ExtraConfigProjectedVerbatim(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Services.Horizon.ExtraConfig = map[string]apiextensionsv1.JSON{
		"SESSION_TIMEOUT": {Raw: []byte("3600")},
	}
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.ExtraConfig).To(HaveKeyWithValue(
		"SESSION_TIMEOUT", apiextensionsv1.JSON{Raw: []byte("3600")},
	),
		"the Django setting must be projected verbatim")

	// No aliasing: mutating the projected child's map and a value's Raw bytes must
	// not reach back into the ControlPlane spec.
	entry := h.Spec.ExtraConfig["SESSION_TIMEOUT"]
	entry.Raw[0] = '9'
	h.Spec.ExtraConfig["INJECTED"] = apiextensionsv1.JSON{Raw: []byte("true")}
	g.Expect(cp.Spec.Services.Horizon.ExtraConfig).To(Equal(map[string]apiextensionsv1.JSON{
		"SESSION_TIMEOUT": {Raw: []byte("3600")},
	}), "the child must not alias cp.Spec.Services.Horizon.ExtraConfig")
}

// TestReconcileHorizon_ExtraConfigClearedProjectsNil proves the field is
// assigned unconditionally: clearing the extraConfig block reverts the child to
// an absent spec.extraConfig rather than leaving the previously-projected value
// pinned.
func TestReconcileHorizon_ExtraConfigClearedProjectsNil(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Services.Horizon.ExtraConfig = map[string]apiextensionsv1.JSON{
		"SESSION_TIMEOUT": {Raw: []byte("3600")},
	}
	r := newHorizonTestReconciler(t, cp)
	ctx := context.Background()

	_, err := r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.ExtraConfig).NotTo(BeEmpty())

	cp.Spec.Services.Horizon.ExtraConfig = nil
	_, err = r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.ExtraConfig).To(BeNil(),
		"clearing the extraConfig block must revert the child")
}

func TestReconcileHorizon_MirrorsChildReady(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	r := newHorizonTestReconciler(t, cp)
	ctx := context.Background()

	// First pass: child created but not ready → WaitingForHorizon + requeue.
	res, err := r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(infraRequeueAfter))
	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeHorizonReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForHorizon"))

	// A Ready the child reported for its previous generation is not mirrored,
	// and a child suspended by hand is named.
	h := getProjectedHorizon(t, r.Client, cp)
	h.Generation = 2
	g.Expect(r.Client.Update(ctx, h)).To(Succeed())
	stale := `Horizon "cp-horizon" has not reported Ready for generation 2 yet`
	for _, step := range []struct {
		condType string
		observed int64
		want     string
	}{
		{conditionTypeReady, 1, stale},
		{commonreconcile.ConditionTypeSuspended, 2, stale + "; the child is suspended by spec.suspend"},
	} {
		h = getProjectedHorizon(t, r.Client, cp)
		conditions.SetCondition(&h.Status.Conditions, metav1.Condition{
			Type: step.condType, Status: metav1.ConditionTrue, ObservedGeneration: step.observed, Reason: "Test",
		})
		g.Expect(r.Client.Status().Update(ctx, h)).To(Succeed())
		_, err = r.reconcileHorizon(ctx, cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(conditions.GetCondition(cp.Status.Conditions, conditionTypeHorizonReady).Message).To(Equal(step.want))
	}

	// Mark the child Ready and reconcile again → HorizonReady=True.
	h = getProjectedHorizon(t, r.Client, cp)
	conditions.SetCondition(&h.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: h.Generation,
		Reason:             "AllReady",
		Message:            "ready",
	})
	g.Expect(r.Client.Status().Update(ctx, h)).To(Succeed())

	res, err = r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	cond = conditions.GetCondition(cp.Status.Conditions, conditionTypeHorizonReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("HorizonReady"))
}

func TestReconcileHorizon_SetsControllerOwnerReference(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(metav1.IsControlledBy(h, cp)).To(BeTrue(),
		"the projected Horizon must carry the ControlPlane controller owner reference")
}

func TestSetServicesStatus_TwoServices(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type: conditionTypeHorizonReady, Status: metav1.ConditionTrue,
		ObservedGeneration: 1, Reason: "HorizonReady", Message: "ready",
	})

	setServicesStatus(cp, nil)

	g.Expect(cp.Status.Services).To(HaveLen(2))
	g.Expect(cp.Status.Services[0].Name).To(Equal("keystone"))
	g.Expect(cp.Status.Services[0].Ready).To(BeTrue())
	g.Expect(cp.Status.Services[1].Name).To(Equal("horizon"))
	g.Expect(cp.Status.Services[1].Ready).To(BeTrue())

	// Horizon degrading flips only its own entry.
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type: conditionTypeHorizonReady, Status: metav1.ConditionFalse,
		ObservedGeneration: 1, Reason: "WaitingForHorizon", Message: "not ready",
	})
	setServicesStatus(cp, nil)
	g.Expect(cp.Status.Services[0].Ready).To(BeTrue())
	g.Expect(cp.Status.Services[1].Ready).To(BeFalse())

	// After a spec edit, KeystoneReady still describes generation 1.
	cp.Generation = 2
	setServicesStatus(cp, nil)
	g.Expect(cp.Status.Services[0].Ready).To(BeFalse())
}

func TestSetServicesStatus_HorizonOnlyWhenConfigured(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Services.Horizon = nil

	setServicesStatus(cp, nil)

	g.Expect(cp.Status.Services).To(HaveLen(1))
	g.Expect(cp.Status.Services[0].Name).To(Equal("keystone"))
}

// publishSSOEndpoints gives cp the two browser-facing endpoints a WebSSO
// hand-off needs: an externally reachable dashboard (whose origin Keystone will
// trust) and an externally reachable Keystone (which the browser is redirected
// to). Without both, projectWebSSO projects nothing.
func publishSSOEndpoints(cp *c5c3v1alpha1.ControlPlane) {
	cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{
		PublicEndpoint: "https://keystone.127-0-0-1.nip.io/v3",
	}
	cp.Spec.Services.Horizon.PublicEndpoint = "https://horizon.127-0-0-1.nip.io"
}

// TestReconcileHorizon_WebSSOProjectedFromReadyFederationBackends is the core
// of the federation-entry projection: one choice per Ready OIDC backend, the
// credentials fallback leading, a matching idpMapping, and the BROWSER-facing
// Keystone URL (not the cluster-local endpoint).
func TestReconcileHorizon_WebSSOProjectedFromReadyFederationBackends(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	publishSSOEndpoints(cp)
	kc := horizonBackend("keycloak", keystonev1alpha1.IdentityBackendTypeOIDC, "federated", true)
	r := newHorizonTestReconciler(t, cp, kc)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.WebSSO).NotTo(BeNil())
	g.Expect(h.Spec.WebSSO.Enabled).To(BeTrue())
	g.Expect(h.Spec.WebSSO.Choices).To(Equal([]horizonv1alpha1.WebSSOChoice{
		{ID: horizonv1alpha1.DefaultWebSSOLocalChoiceID, Label: horizonv1alpha1.DefaultWebSSOLocalChoiceLabel},
		{ID: "keycloak_openid", Label: "keycloak"},
	}))
	g.Expect(h.Spec.WebSSO.IDPMapping).To(Equal(map[string]horizonv1alpha1.WebSSOIDPTarget{
		"keycloak_openid": {IdentityProvider: "keycloak", Protocol: "openid"},
	}))
	g.Expect(h.Spec.WebSSO.InitialChoice).To(Equal(horizonv1alpha1.DefaultWebSSOLocalChoiceID))
	// The browser follows this redirect, so it must be the external endpoint —
	// never the cluster-local Service URL projected into keystoneEndpoint.
	g.Expect(h.Spec.WebSSO.KeystoneURL).To(Equal("https://keystone.127-0-0-1.nip.io/v3"))
	g.Expect(h.Spec.KeystoneEndpoint).NotTo(Equal(h.Spec.WebSSO.KeystoneURL))
}

// TestReconcileHorizon_WebSSOOmitsNotReadyBackend is the issue's contract:
// websso entries appear only for Ready backends, so the login page never
// offers an SSO button that dead-ends.
func TestReconcileHorizon_WebSSOOmitsNotReadyBackend(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	publishSSOEndpoints(cp)
	ready := horizonBackend("keycloak", keystonev1alpha1.IdentityBackendTypeOIDC, "federated", true)
	pending := horizonBackend("pending-idp", keystonev1alpha1.IdentityBackendTypeOIDC, "federated", false)
	r := newHorizonTestReconciler(t, cp, ready, pending)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.WebSSO).NotTo(BeNil())
	ids := make([]string, 0, len(h.Spec.WebSSO.Choices))
	for _, c := range h.Spec.WebSSO.Choices {
		ids = append(ids, c.ID)
	}
	g.Expect(ids).To(ContainElement("keycloak_openid"))
	g.Expect(ids).NotTo(ContainElement("pending-idp_openid"))
	g.Expect(h.Spec.WebSSO.IDPMapping).NotTo(HaveKey("pending-idp_openid"))
}

// TestReconcileHorizon_NoBackendsLeavesWebSSONil covers the overwhelmingly
// common ControlPlane: no federation, no multi-domain, no rendered settings.
func TestReconcileHorizon_NoBackendsLeavesWebSSONil(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.WebSSO).To(BeNil())
	g.Expect(h.Spec.MultiDomain).To(BeNil())
}

// TestReconcileHorizon_RetainsWebSSOWhileBackendUnhealthy separates "backend
// detached" from "backend not healthy right now". A backend's aggregate Ready
// can drop on a failed observation while the Keystone-side federation objects
// it provisioned are untouched — the SSO button keeps working. Rebuilding the
// block from that view would re-render local_settings.py, roll the dashboard,
// and roll it back on recovery, twice over, for a login page that was never
// broken.
func TestReconcileHorizon_RetainsWebSSOWhileBackendUnhealthy(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	publishSSOEndpoints(cp)
	kc := horizonBackend("keycloak", keystonev1alpha1.IdentityBackendTypeOIDC, "federated", true)
	ldap := horizonBackend("openldap", keystonev1alpha1.IdentityBackendTypeLDAP, "planetexpress", true)
	r := newHorizonTestReconciler(t, cp, kc, ldap)
	ctx := context.Background()

	_, err := r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	projected := getProjectedHorizon(t, r.Client, cp)
	g.Expect(projected.Spec.WebSSO).NotTo(BeNil())
	g.Expect(projected.Spec.MultiDomain).NotTo(BeNil())

	// Both backends go unhealthy — a Keystone restart, an identity-API blip.
	for _, name := range []string{"keycloak", "openldap"} {
		b := &keystonev1alpha1.KeystoneIdentityBackend{}
		g.Expect(r.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, b)).To(Succeed())
		b.Status.Conditions[0].Status = metav1.ConditionFalse
		// The backend type carries no fake status subresource, so a plain Update
		// persists the demoted condition.
		g.Expect(r.Update(ctx, b)).To(Succeed())
	}

	_, err = r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	retained := getProjectedHorizon(t, r.Client, cp)
	g.Expect(retained.Spec.WebSSO).To(Equal(projected.Spec.WebSSO),
		"an unhealthy backend must not strip the login page's SSO choices")
	g.Expect(retained.Spec.MultiDomain).To(Equal(projected.Spec.MultiDomain),
		"an unhealthy backend must not strip the login page's domain field")
}

// TestReconcileHorizon_ClearsWebSSOOnBackendDetach is the other half of the
// distinction above: removing the last backend is an authoritative statement
// that the dashboard must stop offering the choice, so the block is cleared and
// the login page reverts to local credentials.
func TestReconcileHorizon_ClearsWebSSOOnBackendDetach(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	publishSSOEndpoints(cp)
	kc := horizonBackend("keycloak", keystonev1alpha1.IdentityBackendTypeOIDC, "federated", true)
	ldap := horizonBackend("openldap", keystonev1alpha1.IdentityBackendTypeLDAP, "planetexpress", true)
	r := newHorizonTestReconciler(t, cp, kc, ldap)
	ctx := context.Background()

	_, err := r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.WebSSO).NotTo(BeNil())

	g.Expect(r.Delete(ctx, kc)).To(Succeed())
	g.Expect(r.Delete(ctx, ldap)).To(Succeed())

	_, err = r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	cleared := getProjectedHorizon(t, r.Client, cp)
	g.Expect(cleared.Spec.WebSSO).To(BeNil())
	g.Expect(cleared.Spec.MultiDomain).To(BeNil())
}

// TestProjectWebSSO_RetainsTheBlockOnlyWithItsEndpoints covers a backend whose
// Ready predates its spec: an OIDC one keeps the websso block as it stands
// whatever its peers report, an LDAP one counts as attached and not Ready, and a
// stale not-Ready one is merely unhealthy. No retention swallows a real spec
// change: without either browser-facing endpoint the SSO button would dead-end
// after the user has authenticated, so removing one clears the block.
func TestProjectWebSSO_RetainsTheBlockOnlyWithItsEndpoints(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	oidc, ldap := keystonev1alpha1.IdentityBackendTypeOIDC, keystonev1alpha1.IdentityBackendTypeLDAP
	current := &horizonv1alpha1.WebSSOSpec{Enabled: true}

	for _, backends := range [][]keystonev1alpha1.KeystoneIdentityBackend{
		{backend("keycloak", oidc, "federated", true), staleBackend("okta", oidc, "partners", true)},
		{backend("dex", oidc, "lab", false)},
	} {
		publishSSOEndpoints(cp)
		g.Expect(projectWebSSO(context.Background(), cp, backends, current)).To(BeIdenticalTo(current))
		for _, unpublish := range []func(){
			func() { cp.Spec.Services.Horizon.PublicEndpoint = "" },
			func() { cp.Spec.Services.Keystone.PublicEndpoint = "" },
		} {
			publishSSOEndpoints(cp)
			unpublish()
			g.Expect(projectWebSSO(context.Background(), cp, backends, current)).To(BeNil())
		}
	}
	g.Expect(backendsAwaitingReady([]keystonev1alpha1.KeystoneIdentityBackend{
		staleBackend("openldap", ldap, "planetexpress", true),
	}, ldap)).To(BeTrue())
	g.Expect(backendsPendingReady([]keystonev1alpha1.KeystoneIdentityBackend{
		staleBackend("dex", oidc, "lab", false),
	}, oidc)).To(BeFalse())
}

// TestReconcileHorizon_MultiDomainProjectedFromDomainBackends covers the
// LDAP-domain login path: the form gains a domain field, and the default domain
// stays the one assumed for users who supply none.
func TestReconcileHorizon_MultiDomainProjectedFromDomainBackends(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	ldap := horizonBackend("openldap", keystonev1alpha1.IdentityBackendTypeLDAP, "planetexpress", true)
	r := newHorizonTestReconciler(t, cp, ldap)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.MultiDomain).NotTo(BeNil())
	g.Expect(h.Spec.MultiDomain.Enabled).To(BeTrue())
	g.Expect(h.Spec.MultiDomain.DefaultDomain).To(Equal(horizonv1alpha1.DefaultMultiDomainDefaultDomain))
	// An LDAP-only ControlPlane gets a domain field but no SSO button.
	g.Expect(h.Spec.WebSSO).To(BeNil())
}

// TestReconcileHorizon_MultiDomainKeepsTheDomainFieldFreeText is the regression
// guard for the lockout an operator never asked for: pinning domainChoices to
// the LDAP-backed domains makes Django reject every other domain, so a single
// LDAP attach would take away the login of every user in a SQL-backed domain
// the operator cannot enumerate.
func TestReconcileHorizon_MultiDomainKeepsTheDomainFieldFreeText(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	ldap := horizonBackend("openldap", keystonev1alpha1.IdentityBackendTypeLDAP, "planetexpress", true)
	pending := horizonBackend("ldap-pending", keystonev1alpha1.IdentityBackendTypeLDAP, "futurama", false)
	r := newHorizonTestReconciler(t, cp, ldap, pending)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.MultiDomain.DomainDropdown).To(BeFalse(),
		"a fixed dropdown would reject every domain the operator does not back with LDAP")
	g.Expect(h.Spec.MultiDomain.DomainChoices).To(BeEmpty())
}

// controlPlaneDropdownBlock is a fully populated ControlPlane multiDomain
// block: a dropdown over two domains, defaulting to the second. It returns a
// fresh value on every call so a test can compare against an untouched copy.
func controlPlaneDropdownBlock() *horizonv1alpha1.MultiDomainSpec {
	return &horizonv1alpha1.MultiDomainSpec{
		Enabled:        true,
		DefaultDomain:  "playground",
		DomainDropdown: true,
		DomainChoices: []horizonv1alpha1.DomainChoice{
			{Name: "Default", Label: "Default"},
			{Name: "playground", Label: "Playground"},
		},
	}
}

// TestProjectMultiDomain pins the order projectMultiDomain decides in: an
// enabled ControlPlane block wins as written, a disabled or absent one leaves
// the LDAP derivation in place, and while LDAP backends are attached but none
// is Ready only the LDAP-derived block is kept, never a removed ControlPlane
// block the child still carries.
func TestProjectMultiDomain(t *testing.T) {
	derived := &horizonv1alpha1.MultiDomainSpec{Enabled: true, DefaultDomain: horizonv1alpha1.DefaultMultiDomainDefaultDomain}
	none := []keystonev1alpha1.KeystoneIdentityBackend(nil)
	ready := []keystonev1alpha1.KeystoneIdentityBackend{
		*horizonBackend("openldap", keystonev1alpha1.IdentityBackendTypeLDAP, "planetexpress", true),
	}
	notReady := []keystonev1alpha1.KeystoneIdentityBackend{
		*horizonBackend("openldap", keystonev1alpha1.IdentityBackendTypeLDAP, "planetexpress", false),
	}

	tests := []struct {
		name                  string
		noHorizon             bool // services.horizon itself is nil
		block                 *horizonv1alpha1.MultiDomainSpec
		backends              []keystonev1alpha1.KeystoneIdentityBackend
		current               *horizonv1alpha1.MultiDomainSpec
		want                  *horizonv1alpha1.MultiDomainSpec
		wantDropdownUnaliased bool // the result must equal controlPlaneDropdownBlock and share no slice with cp
	}{
		{name: "no block, no backend", backends: none},
		{name: "no block, no backend, child carries a removed block", backends: none, current: controlPlaneDropdownBlock()},
		{name: "no block, Ready LDAP backend", backends: ready, want: derived},
		{name: "no block, unhealthy LDAP backend, child never carried a block", backends: notReady},
		{name: "no block, unhealthy LDAP backend, child carries the derived block", backends: notReady, current: derived, want: derived},
		{name: "no block, unhealthy LDAP backend, child carries a removed block", backends: notReady, current: controlPlaneDropdownBlock(), want: derived},
		{name: "no block, unhealthy LDAP backend, child carries a disabled block", backends: notReady, current: &horizonv1alpha1.MultiDomainSpec{}},
		{name: "services.horizon unset", noHorizon: true, backends: none},
		{name: "empty block, no backend", block: &horizonv1alpha1.MultiDomainSpec{}, backends: none},
		{name: "empty block, Ready LDAP backend", block: &horizonv1alpha1.MultiDomainSpec{}, backends: ready, want: derived},
		{name: "disabled block with a defaultDomain, no backend", block: &horizonv1alpha1.MultiDomainSpec{DefaultDomain: "playground"}, backends: none},
		{name: "disabled block with a defaultDomain, Ready LDAP backend", block: &horizonv1alpha1.MultiDomainSpec{DefaultDomain: "playground"}, backends: ready, want: derived},
		{name: "disabled block, Ready LDAP backend", block: &horizonv1alpha1.MultiDomainSpec{Enabled: false}, backends: ready, want: derived},
		{name: "enabled block resolves an empty defaultDomain", block: &horizonv1alpha1.MultiDomainSpec{Enabled: true}, backends: none, want: derived},
		{name: "enabled dropdown block, no backend", block: controlPlaneDropdownBlock(), backends: none, wantDropdownUnaliased: true},
		{
			name:     "enabled block wins over a Ready LDAP backend",
			block:    &horizonv1alpha1.MultiDomainSpec{Enabled: true, DefaultDomain: "playground"},
			backends: ready,
			current:  derived,
			want:     &horizonv1alpha1.MultiDomainSpec{Enabled: true, DefaultDomain: "playground"},
		},
		{name: "enabled dropdown block, unhealthy LDAP backend", block: controlPlaneDropdownBlock(), backends: notReady, current: derived, wantDropdownUnaliased: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := horizonControlPlane()
			if tc.noHorizon {
				cp.Spec.Services.Horizon = nil
			} else {
				cp.Spec.Services.Horizon.MultiDomain = tc.block
			}

			got := projectMultiDomain(context.Background(), cp, tc.backends, tc.current)

			if !tc.wantDropdownUnaliased {
				if tc.want == nil {
					g.Expect(got).To(BeNil())
				} else {
					g.Expect(got).To(Equal(tc.want))
				}
				return
			}
			g.Expect(got).To(Equal(controlPlaneDropdownBlock()))
			got.DomainChoices[0].Label = "mutated"
			g.Expect(cp.Spec.Services.Horizon.MultiDomain).To(Equal(controlPlaneDropdownBlock()),
				"the projected block must not share its choices with the ControlPlane")
		})
	}
}

// TestProjectMultiDomain_Logs pins the operator log line of the unhealthy-LDAP
// branch: it says it keeps the LDAP-derived block rather than the child's.
func TestProjectMultiDomain_Logs(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	backends := []keystonev1alpha1.KeystoneIdentityBackend{
		*horizonBackend("openldap", keystonev1alpha1.IdentityBackendTypeLDAP, "planetexpress", false),
	}
	var logs []string
	logger := funcr.New(func(prefix, args string) { logs = append(logs, prefix+" "+args) }, funcr.Options{})

	projectMultiDomain(log.IntoContext(context.Background(), logger), cp, backends, controlPlaneDropdownBlock())

	combined := strings.Join(logs, "\n")
	g.Expect(combined).To(ContainSubstring("keeping the LDAP-derived multiDomain block"))
	g.Expect(combined).To(ContainSubstring(`"keptDerivedBlock"=true`))
}

// TestUnlistedLDAPDomains pins which domains count as locked out by a
// dropdown: those of Ready LDAP backends the choices do not name, sorted and
// without duplicates. Unhealthy and OIDC backends do not count, and a block
// without a dropdown keeps the free-text field that accepts every domain.
func TestUnlistedLDAPDomains(t *testing.T) {
	ldap := func(name, domain string, ready bool) keystonev1alpha1.KeystoneIdentityBackend {
		return *horizonBackend(name, keystonev1alpha1.IdentityBackendTypeLDAP, domain, ready)
	}

	tests := []struct {
		name     string
		block    *horizonv1alpha1.MultiDomainSpec
		backends []keystonev1alpha1.KeystoneIdentityBackend
		want     []string
	}{
		{
			name:     "dropdown omits a Ready LDAP domain",
			block:    controlPlaneDropdownBlock(),
			backends: []keystonev1alpha1.KeystoneIdentityBackend{ldap("openldap", "planetexpress", true), ldap("listed", "playground", true)},
			want:     []string{"planetexpress"},
		},
		{
			name:  "dropdown omits several Ready LDAP domains",
			block: controlPlaneDropdownBlock(),
			backends: []keystonev1alpha1.KeystoneIdentityBackend{
				ldap("zeta", "zeta", true), ldap("alpha", "alpha", true), ldap("alpha-replica", "alpha", true),
			},
			want: []string{"alpha", "zeta"},
		},
		{
			name:     "dropdown omits the domain of an unhealthy LDAP backend",
			block:    controlPlaneDropdownBlock(),
			backends: []keystonev1alpha1.KeystoneIdentityBackend{ldap("openldap", "planetexpress", false)},
		},
		{
			name:  "dropdown omits the domain of a Ready OIDC backend",
			block: controlPlaneDropdownBlock(),
			backends: []keystonev1alpha1.KeystoneIdentityBackend{
				*horizonBackend("keycloak", keystonev1alpha1.IdentityBackendTypeOIDC, "federated", true),
			},
		},
		{
			name:     "free-text block with a Ready LDAP backend",
			block:    &horizonv1alpha1.MultiDomainSpec{Enabled: true},
			backends: []keystonev1alpha1.KeystoneIdentityBackend{ldap("openldap", "planetexpress", true)},
		},
		{
			name:     "no block with a Ready LDAP backend",
			backends: []keystonev1alpha1.KeystoneIdentityBackend{ldap("openldap", "planetexpress", true)},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			got := unlistedLDAPDomains(tc.block, tc.backends)
			if tc.want == nil {
				g.Expect(got).To(BeEmpty())
				return
			}
			g.Expect(got).To(Equal(tc.want))
		})
	}
}

// TestReconcileHorizon_ReportsDomainsTheDropdownOmits covers the lockout the
// operator can see but not prevent: a ControlPlane dropdown that omits the
// domain of a Ready LDAP backend. HorizonReady stays True but names the
// domain, a Warning event names it once, and listing the domain clears both.
func TestReconcileHorizon_ReportsDomainsTheDropdownOmits(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Services.Horizon.MultiDomain = controlPlaneDropdownBlock()
	ldap := horizonBackend("openldap", keystonev1alpha1.IdentityBackendTypeLDAP, "planetexpress", true)
	r := newHorizonTestReconciler(t, cp, ldap)
	recorder := record.NewFakeRecorder(10)
	r.Recorder = recorder
	ctx := context.Background()

	// The first pass creates the child; mark it Ready so the next pass mirrors it.
	_, err := r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	h := getProjectedHorizon(t, r.Client, cp)
	conditions.SetCondition(&h.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: h.Generation, Reason: "AllReady", Message: "ready",
	})
	g.Expect(r.Client.Status().Update(ctx, h)).To(Succeed())

	_, err = r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeHorizonReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("HorizonDomainNotListed"))
	g.Expect(cond.Message).To(ContainSubstring("omits the domain(s) planetexpress of Ready LDAP identity backends"))
	g.Expect(recorder.Events).To(Receive(And(
		HavePrefix("Warning HorizonDomainNotListed "),
		ContainSubstring("planetexpress"),
	)))

	_, err = r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(recorder.Events).NotTo(Receive(), "an unchanged omission must not emit the Warning again")

	cp.Spec.Services.Horizon.MultiDomain.DomainChoices = append(cp.Spec.Services.Horizon.MultiDomain.DomainChoices,
		horizonv1alpha1.DomainChoice{Name: "planetexpress", Label: "Planet Express"})
	_, err = r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	cond = conditions.GetCondition(cp.Status.Conditions, conditionTypeHorizonReady)
	g.Expect(cond.Reason).To(Equal("HorizonReady"))
	g.Expect(recorder.Events).NotTo(Receive())
}

// TestReconcileHorizon_MultiDomainProjectedFromControlPlane covers a
// ControlPlane with local users outside Default and no identity backend: its
// own enabled block reaches the child with defaultDomain resolved, and
// removing the block clears the child's.
func TestReconcileHorizon_MultiDomainProjectedFromControlPlane(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Services.Horizon.MultiDomain = &horizonv1alpha1.MultiDomainSpec{
		Enabled:        true,
		DomainDropdown: true,
		DomainChoices: []horizonv1alpha1.DomainChoice{
			{Name: "Default", Label: "Default"},
			{Name: "playground", Label: "Playground"},
		},
	}
	r := newHorizonTestReconciler(t, cp)
	ctx := context.Background()

	_, err := r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.MultiDomain).To(Equal(&horizonv1alpha1.MultiDomainSpec{
		Enabled:        true,
		DefaultDomain:  horizonv1alpha1.DefaultMultiDomainDefaultDomain,
		DomainDropdown: true,
		DomainChoices: []horizonv1alpha1.DomainChoice{
			{Name: "Default", Label: "Default"},
			{Name: "playground", Label: "Playground"},
		},
	}))

	cp.Spec.Services.Horizon.MultiDomain = nil
	_, err = r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.MultiDomain).To(BeNil(),
		"removing the block without an LDAP backend must clear the child's")
}

// TestReconcileHorizon_SessionProjectedFromControlPlane pins the
// revert-on-clear projection of services.horizon.session: a set block reaches
// the child without aliasing the ControlPlane's, removing it clears the
// child's, and a ControlPlane that never sets it projects none.
func TestReconcileHorizon_SessionProjectedFromControlPlane(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Services.Horizon.Session = &horizonv1alpha1.SessionSpec{Backend: horizonv1alpha1.SessionBackendCache}
	// The interceptor keeps the pointer the reconciler wrote onto the child,
	// before the fake client stores a decoded copy of the object.
	var projected *horizonv1alpha1.SessionSpec
	s := horizonTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cp).
		WithStatusSubresource(&c5c3v1alpha1.ControlPlane{}, &horizonv1alpha1.Horizon{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if h, ok := obj.(*horizonv1alpha1.Horizon); ok {
					projected = h.Spec.Session
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}
	ctx := context.Background()

	_, err := r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.Session).To(Equal(&horizonv1alpha1.SessionSpec{Backend: horizonv1alpha1.SessionBackendCache}))

	// No aliasing: the projection copies the block, so the child's pointer is
	// not the ControlPlane's.
	g.Expect(projected).NotTo(BeNil())
	g.Expect(projected).NotTo(BeIdenticalTo(cp.Spec.Services.Horizon.Session),
		"the child must not alias cp.Spec.Services.Horizon.Session")

	cp.Spec.Services.Horizon.Session = nil
	_, err = r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.Session).To(BeNil(),
		"removing the block must revert the child to signed-cookie sessions")

	t.Run("a ControlPlane without the block projects none", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := horizonControlPlane()
		r := newHorizonTestReconciler(t, cp)

		_, err := r.reconcileHorizon(context.Background(), cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.Session).To(BeNil())
	})
}

// TestReconcileHorizon_SessionRejectedByChild covers a projection the Horizon
// API server rejects, for example a session block beside a colliding
// extraConfig key on a ControlPlane admitted before the mirror existed: the
// Invalid error propagates and HorizonReady carries the distinct reason.
func TestReconcileHorizon_SessionRejectedByChild(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Services.Horizon.Session = &horizonv1alpha1.SessionSpec{Backend: horizonv1alpha1.SessionBackendCache}
	cp.Spec.Services.Horizon.ExtraConfig = map[string]apiextensionsv1.JSON{
		horizonv1alpha1.SettingCaches: {Raw: []byte(`{"default": {}}`)},
	}

	// The stub runs the Horizon webhook's session rules on the projected
	// child, so the rejection depends on what the projection wrote.
	s := horizonTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cp).
		WithStatusSubresource(&c5c3v1alpha1.ControlPlane{}, &horizonv1alpha1.Horizon{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if h, ok := obj.(*horizonv1alpha1.Horizon); ok {
					if errs := horizonv1alpha1.ValidateSession(field.NewPath("spec", "session"),
						field.NewPath("spec", "extraConfig"), h.Spec.Session, h.Spec.Cache.Backend,
						h.Spec.ExtraConfig); len(errs) > 0 {
						return apierrors.NewInvalid(
							schema.GroupKind{Group: horizonv1alpha1.GroupVersion.Group, Kind: "Horizon"}, h.Name, errs)
					}
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).To(HaveOccurred())
	g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "the Invalid rejection must propagate: %v", err)

	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeHorizonReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("HorizonProjectionRejected"))
	g.Expect(cond.Message).To(ContainSubstring("spec.extraConfig[CACHES]"))
}

// TestReconcileHorizon_IdentityBackendListErrorKeepsChild pins that the
// identity-backend List still runs before the multiDomain projection: when it
// fails, the reconcile stops with the error and HorizonReady=False, and the
// child keeps its block even though the ControlPlane's block changed.
func TestReconcileHorizon_IdentityBackendListErrorKeepsChild(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Services.Horizon.MultiDomain = &horizonv1alpha1.MultiDomainSpec{Enabled: true}

	boom := errors.New("boom")
	failList := false
	s := horizonTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(cp).
		WithStatusSubresource(&c5c3v1alpha1.ControlPlane{}, &horizonv1alpha1.Horizon{}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*keystonev1alpha1.KeystoneIdentityBackendList); ok && failList {
					return boom
				}
				return cl.List(ctx, list, opts...)
			},
		}).
		Build()
	r := &ControlPlaneReconciler{Client: c, Scheme: s}
	ctx := context.Background()

	_, err := r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	before := getProjectedHorizon(t, c, cp).Spec.MultiDomain
	g.Expect(before).NotTo(BeNil())

	failList = true
	cp.Spec.Services.Horizon.MultiDomain.DefaultDomain = "playground"
	_, err = r.reconcileHorizon(ctx, cp)

	g.Expect(err).To(MatchError(boom))
	g.Expect(err.Error()).To(ContainSubstring("listing identity backends for Keystone cp-keystone"))
	cond := conditions.GetCondition(cp.Status.Conditions, conditionTypeHorizonReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("IdentityBackendsUnavailable"))
	g.Expect(getProjectedHorizon(t, c, cp).Spec.MultiDomain).To(Equal(before),
		"a failed backend List must leave the child's block untouched")
}

// TestReconcileHorizon_WebSSOOmittedWithoutBrowserFacingEndpoints is the
// regression guard for the dead SSO button: a Ready backend alone is not enough
// to complete a hand-off. Without a trusted dashboard origin, Keystone bounces
// the browser only AFTER the user has entered their corporate credentials;
// without a browser-facing Keystone URL the redirect targets cluster-local DNS.
func TestReconcileHorizon_WebSSOOmittedWithoutBrowserFacingEndpoints(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(cp *c5c3v1alpha1.ControlPlane)
		wantSSO bool
	}{
		{
			"neither endpoint published",
			func(*c5c3v1alpha1.ControlPlane) {},
			false,
		},
		{
			"dashboard unreachable, so Keystone would trust no origin",
			func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Services.Keystone = &c5c3v1alpha1.ServiceKeystoneSpec{
					PublicEndpoint: "https://keystone.127-0-0-1.nip.io/v3",
				}
			},
			false,
		},
		{
			"Keystone unreachable, so the redirect would target cluster-local DNS",
			func(cp *c5c3v1alpha1.ControlPlane) {
				cp.Spec.Services.Horizon.PublicEndpoint = "https://horizon.127-0-0-1.nip.io"
			},
			false,
		},
		{"both published", publishSSOEndpoints, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := horizonControlPlane()
			tc.mutate(cp)
			kc := horizonBackend("keycloak", keystonev1alpha1.IdentityBackendTypeOIDC, "federated", true)
			r := newHorizonTestReconciler(t, cp, kc)

			_, err := r.reconcileHorizon(context.Background(), cp)
			g.Expect(err).NotTo(HaveOccurred())

			h := getProjectedHorizon(t, r.Client, cp)
			if tc.wantSSO {
				g.Expect(h.Spec.WebSSO).NotTo(BeNil())
				return
			}
			g.Expect(h.Spec.WebSSO).To(BeNil(),
				"an SSO button that can never complete is worse than no button")
		})
	}
}

// TestReconcileHorizon_WebSSOCapsFederatedChoices guards the projection against
// the wedge one backend too many would cause: websso.choices is bounded at 17
// items by the Horizon CRD, so an uncapped list would be rejected by the API
// server and block every later change to the dashboard.
func TestReconcileHorizon_WebSSOCapsFederatedChoices(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	publishSSOEndpoints(cp)

	objs := []client.Object{cp}
	for i := 0; i < maxProjectedFederationChoices+4; i++ {
		// Zero-padded so the sort order matches the creation order and the
		// dropped backends are the last four.
		objs = append(objs, horizonBackend(fmt.Sprintf("idp-%02d", i),
			keystonev1alpha1.IdentityBackendTypeOIDC, "federated", true))
	}
	r := newHorizonTestReconciler(t, objs...)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.WebSSO.Choices).To(HaveLen(maxProjectedFederationChoices+1),
		"the local-credentials fallback plus the capped federated choices")
	g.Expect(h.Spec.WebSSO.IDPMapping).To(HaveLen(maxProjectedFederationChoices))
	g.Expect(h.Spec.WebSSO.Choices[0].ID).To(Equal(horizonv1alpha1.DefaultWebSSOLocalChoiceID))
	g.Expect(h.Spec.WebSSO.IDPMapping).To(HaveKey("idp-00_openid"))
	g.Expect(h.Spec.WebSSO.IDPMapping).NotTo(HaveKey("idp-19_openid"))
}

// TestReconcileHorizon_DedicatedCacheProjected verifies the dashboard is pointed
// at ITS cache when it opts into a dedicated one, while the Django backend
// override still applies (the shared CacheSpec.Backend carries the oslo.cache
// dogpile path, which Django cannot import).
func TestReconcileHorizon_DedicatedCacheProjected(t *testing.T) {
	g := NewGomegaWithT(t)

	cp := horizonControlPlane()
	cp.Spec.Services.Horizon.DedicatedBackingServices = &c5c3v1alpha1.HorizonDedicatedBackingServicesSpec{
		Cache: &commonv1.CacheSpec{
			ClusterRef: &corev1.LocalObjectReference{Name: "cp-horizon-cache"},
			Backend:    commonv1.DefaultCacheBackend,
			Replicas:   2,
		},
	}
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.Cache.ClusterRef).NotTo(BeNil())
	g.Expect(h.Spec.Cache.ClusterRef.Name).To(Equal("cp-horizon-cache"),
		"the dashboard must point at its dedicated cache, not the shared one")
	g.Expect(h.Spec.Cache.Replicas).To(Equal(int32(2)))
	g.Expect(h.Spec.Cache.Backend).To(Equal(horizonv1alpha1.DefaultCacheBackend),
		"the Django backend override applies to a dedicated cache too")

	// The projection must not alias the ControlPlane spec.
	h.Spec.Cache.ClusterRef.Name = "mutated"
	g.Expect(cp.Spec.Services.Horizon.DedicatedBackingServices.Cache.ClusterRef.Name).
		To(Equal("cp-horizon-cache"), "the projection must DeepCopy the dedicated spec")
}

// TestReconcileHorizon_DedicatedBrownfieldCacheProjected covers the brownfield
// half: a dashboard pointed at an externally operated cache of its own gets that
// endpoint list projected verbatim and no managed clusterRef.
func TestReconcileHorizon_DedicatedBrownfieldCacheProjected(t *testing.T) {
	g := NewGomegaWithT(t)

	cp := horizonControlPlane()
	cp.Spec.Services.Horizon.DedicatedBackingServices = &c5c3v1alpha1.HorizonDedicatedBackingServicesSpec{
		Cache: &commonv1.CacheSpec{
			Servers: []string{"horizon-mc.example.com:11211"},
			Backend: commonv1.DefaultCacheBackend,
		},
	}
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.Cache.ClusterRef).To(BeNil())
	g.Expect(h.Spec.Cache.Servers).To(Equal([]string{"horizon-mc.example.com:11211"}))
}

// --- per-service namespaces (issue #646) ---

// TestReconcileHorizon_ProjectsIntoTheAssignedNamespace verifies the dashboard is
// placed in its assigned namespace, carries the ownership labels rather than an
// owner reference, and — the point of the whole exercise — is still pointed at the
// Keystone service in ANOTHER namespace via the namespace-qualified Service DNS.
func TestReconcileHorizon_ProjectsIntoTheAssignedNamespace(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Services.Keystone.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{
		Name:      "identity",
		Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
	}
	cp.Spec.Services.Horizon.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{
		Name:      "dashboard",
		Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
	}
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	var horizon horizonv1alpha1.Horizon
	g.Expect(r.Get(context.Background(), types.NamespacedName{
		Name: "cp-horizon", Namespace: "dashboard",
	}, &horizon)).To(Succeed())
	g.Expect(horizon.OwnerReferences).To(BeEmpty(),
		"a cross-namespace child cannot carry an owner reference")
	g.Expect(horizon.Labels).To(HaveKeyWithValue(controlPlaneNameLabel, "cp"))
	g.Expect(horizon.Labels).To(HaveKeyWithValue(controlPlaneNamespaceLabel, "default"))

	g.Expect(horizon.Spec.KeystoneEndpoint).To(Equal("http://cp-keystone.identity.svc:5000/v3"),
		"the dashboard must reach the identity service across the namespace boundary")

	g.Expect(r.Get(context.Background(), types.NamespacedName{
		Name: "cp-horizon", Namespace: "default",
	}, &horizonv1alpha1.Horizon{})).NotTo(Succeed())
}

// TestDeleteOrphanedHorizon_CrossNamespace verifies the orphan cleanup follows the
// dashboard into its namespace and honours the LABEL ownership test there.
func TestDeleteOrphanedHorizon_CrossNamespace(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	cp.Spec.Services.Horizon.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{
		Name:      "dashboard",
		Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
	}

	foreign := &horizonv1alpha1.Horizon{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-horizon", Namespace: "dashboard"},
	}
	r := newHorizonTestReconciler(t, cp, foreign)
	g.Expect(r.deleteOrphanedHorizon(context.Background(), cp)).To(Succeed())
	g.Expect(r.Get(context.Background(), types.NamespacedName{
		Name: "cp-horizon", Namespace: "dashboard",
	}, &horizonv1alpha1.Horizon{})).To(Succeed(), "a dashboard we do not own must never be deleted")

	ours := &horizonv1alpha1.Horizon{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-horizon", Namespace: "dashboard"},
	}
	stampControlPlaneChildLabels(ours, cp)
	r2 := newHorizonTestReconciler(t, cp, ours)
	g.Expect(r2.deleteOrphanedHorizon(context.Background(), cp)).To(Succeed())
	g.Expect(r2.Get(context.Background(), types.NamespacedName{
		Name: "cp-horizon", Namespace: "dashboard",
	}, &horizonv1alpha1.Horizon{})).NotTo(Succeed())
}

// --- per-service target clusters ---

// placedHorizonControlPlane places the dashboard in a namespace of its own on a
// target cluster. Keystone stays where the caller leaves it, so one fixture
// serves both the ref-threading and the endpoint-policy cases.
func placedHorizonControlPlane(targetCluster string) *c5c3v1alpha1.ControlPlane {
	cp := horizonControlPlane()
	cp.Spec.Services.Horizon.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{
		Name:      "dashboard",
		Lifecycle: c5c3v1alpha1.ServiceNamespaceLifecycleManaged,
	}
	cp.Spec.Services.Horizon.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: targetCluster}
	return cp
}

// TestReconcileHorizon_ProjectsTheTargetClusterRef verifies the placement reaches
// the child verbatim — the horizon-operator owns everything on the target, so the
// ref is the whole hand-over — and that an unplaced dashboard projects no ref.
func TestReconcileHorizon_ProjectsTheTargetClusterRef(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := placedHorizonControlPlane("remote-a")
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	var placed horizonv1alpha1.Horizon
	g.Expect(r.Get(context.Background(), types.NamespacedName{
		Name: "cp-horizon", Namespace: "dashboard",
	}, &placed)).To(Succeed())
	g.Expect(placed.Spec.TargetClusterRef).To(Equal(&commonv1.TargetClusterRefSpec{Name: "remote-a"}))

	unplaced := horizonControlPlane()
	r2 := newHorizonTestReconciler(t, unplaced)
	_, err = r2.reconcileHorizon(context.Background(), unplaced)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(getProjectedHorizon(t, r2.Client, unplaced).Spec.TargetClusterRef).To(BeNil(),
		"a dashboard that names no cluster must project no ref at all")
}

// TestHorizonKeystoneEndpoint_FollowsThePlacement pins the endpoint policy: the
// dashboard's Django backend talks to Keystone itself, so it gets the in-cluster
// Service DNS name exactly while the two services share a cluster, and the public
// URL as soon as they do not — that name resolves nowhere else.
func TestHorizonKeystoneEndpoint_FollowsThePlacement(t *testing.T) {
	const (
		inCluster = "http://cp-keystone.identity.svc:5000/v3"
		public    = "https://keystone.example.com/v3"
	)
	for _, tc := range []struct {
		name              string
		horizon, keystone *commonv1.TargetClusterRefSpec
		want              string
	}{
		{name: "both co-located", want: inCluster},
		{
			name:     "both on the same cluster",
			horizon:  &commonv1.TargetClusterRefSpec{Name: "remote-a"},
			keystone: &commonv1.TargetClusterRefSpec{Name: "remote-a"},
			want:     inCluster,
		},
		{
			name:    "dashboard placed, Keystone at home",
			horizon: &commonv1.TargetClusterRefSpec{Name: "remote-a"},
			want:    public,
		},
		{
			name:     "Keystone placed, dashboard at home",
			keystone: &commonv1.TargetClusterRefSpec{Name: "remote-a"},
			want:     public,
		},
		{
			name:     "different clusters",
			horizon:  &commonv1.TargetClusterRefSpec{Name: "remote-a"},
			keystone: &commonv1.TargetClusterRefSpec{Name: "remote-b"},
			want:     public,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := horizonControlPlane()
			cp.Spec.Services.Keystone.Namespace = &c5c3v1alpha1.ServiceNamespaceSpec{Name: "identity"}
			cp.Spec.Services.Keystone.PublicEndpoint = public
			cp.Spec.Services.Keystone.TargetClusterRef = tc.keystone
			cp.Spec.Services.Horizon.TargetClusterRef = tc.horizon

			g.Expect(horizonKeystoneEndpoint(cp)).To(Equal(tc.want))
		})
	}
}

// TestReconcileHorizon_NoSizingProjectsTodaysChild pins the no-roll guarantee
// for the dashboard: the replica count and the uWSGI thread default, which the
// horizon-operator renders for an unset field too. The Standard profile sets
// no counts, so the process count stays with the child.
func TestReconcileHorizon_NoSizingProjectsTodaysChild(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	r := newHorizonTestReconciler(t, cp)

	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	h := getProjectedHorizon(t, r.Client, cp)
	expectUnsized(g, h.Spec.Deployment, commonv1.DefaultReplicas)
	g.Expect(h.Spec.UWSGI).To(Equal(&horizonv1alpha1.UWSGISpec{Threads: horizonv1alpha1.DefaultUWSGIThreads}))
	g.Expect(h.Spec.Autoscaling).To(BeNil())
	g.Expect(h.Spec.PodDisruptionBudget).To(BeNil())
}

// TestReconcileHorizon_SizingProjectsUWSGICounts pins the spec.uwsgi block the
// dashboard sizing writes: Standard writes the thread default alone, Minimal
// its two processes of one thread, and a ControlPlane's threads win over the
// profile's.
func TestReconcileHorizon_SizingProjectsUWSGICounts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sizing *c5c3v1alpha1.ControlPlaneSizingSpec
		want   *horizonv1alpha1.UWSGISpec
	}{
		{
			name:   "Standard writes the thread default",
			sizing: nil,
			want:   &horizonv1alpha1.UWSGISpec{Threads: 4},
		},
		{
			name:   "Minimal writes two processes of one thread",
			sizing: minimalWith(c5c3v1alpha1.SizingSpec{}),
			want:   &horizonv1alpha1.UWSGISpec{Processes: 2, Threads: 1},
		},
		{
			name: "a sizing threads: 1 wins over the default",
			sizing: sizingOf(c5c3v1alpha1.SizingSpec{Horizon: &c5c3v1alpha1.HorizonSizingSpec{API: &c5c3v1alpha1.HorizonAPISizingSpec{
				ProcessSizingSpec: c5c3v1alpha1.ProcessSizingSpec{Threads: ptr.To[int32](1)},
			}}}),
			want: &horizonv1alpha1.UWSGISpec{Threads: 1},
		},
		{
			name: "a sizing processes: 3 keeps the thread default",
			sizing: sizingOf(c5c3v1alpha1.SizingSpec{Horizon: &c5c3v1alpha1.HorizonSizingSpec{API: &c5c3v1alpha1.HorizonAPISizingSpec{
				ProcessSizingSpec: c5c3v1alpha1.ProcessSizingSpec{Processes: ptr.To[int32](3)},
			}}}),
			want: &horizonv1alpha1.UWSGISpec{Processes: 3, Threads: 4},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cp := horizonControlPlane()
			cp.Spec.Sizing = tc.sizing
			r := newHorizonTestReconciler(t, cp)

			_, err := r.reconcileHorizon(context.Background(), cp)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.UWSGI).To(Equal(tc.want))
		})
	}
}

// TestReconcileHorizon_SizingProjectsAndClears projects Minimal plus overrides
// through the read-modify-write path, then clears spec.sizing and finds every
// value reverted on the fetched child.
func TestReconcileHorizon_SizingProjectsAndClears(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	api := &c5c3v1alpha1.HorizonAPISizingSpec{DeploymentSizingSpec: deploymentReplicas(2)}
	api.SpreadConstraints = hostSpread()
	api.Tolerations = []corev1.Toleration{{Key: "dashboard", Operator: corev1.TolerationOpExists}}
	api.Autoscaling = &commonv1.AutoscalingSpec{MaxReplicas: 4, TargetCPUUtilization: ptr.To[int32](70)}
	cp.Spec.Sizing = minimalWith(c5c3v1alpha1.SizingSpec{
		PodPlacementSpec: c5c3v1alpha1.PodPlacementSpec{NodeSelector: map[string]string{"pool": "control"}},
		Horizon:          &c5c3v1alpha1.HorizonSizingSpec{API: api},
	})
	r := newHorizonTestReconciler(t, cp)
	ctx := context.Background()

	_, err := r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	h := getProjectedHorizon(t, r.Client, cp)
	g.Expect(h.Spec.Deployment.Replicas).To(Equal(int32(2)))
	g.Expect(h.Spec.Deployment.Resources.Requests.Cpu().String()).To(Equal("15m"))
	g.Expect(h.Spec.Deployment.NodeSelector).To(Equal(map[string]string{"pool": "control"}))
	g.Expect(h.Spec.Deployment.Tolerations).To(HaveLen(1))
	g.Expect(h.Spec.Deployment.TopologySpreadConstraints[0].LabelSelector.MatchLabels).To(
		Equal(horizonv1alpha1.APIPodSelector(h.Name)))
	g.Expect(h.Spec.Autoscaling.MaxReplicas).To(Equal(int32(4)))
	g.Expect(h.Spec.UWSGI).To(Equal(&horizonv1alpha1.UWSGISpec{Processes: 2, Threads: 1}),
		"the Minimal counts reach the child")

	cp.Spec.Sizing = nil
	_, err = r.reconcileHorizon(ctx, cp)
	g.Expect(err).NotTo(HaveOccurred())
	h = getProjectedHorizon(t, r.Client, cp)
	expectUnsized(g, h.Spec.Deployment, commonv1.DefaultReplicas)
	g.Expect(h.Spec.Autoscaling).To(BeNil())
	g.Expect(h.Spec.UWSGI).To(Equal(&horizonv1alpha1.UWSGISpec{Threads: horizonv1alpha1.DefaultUWSGIThreads}),
		"clearing the sizing writes the thread default over the Minimal counts")
}

// TestReconcileHorizon_ProjectsImagePullPolicy pins the projection of
// spec.imagePullPolicy into the Horizon child's spec.image: it reaches an image
// that names no pullPolicy, a pullPolicy on the services.horizon.image override
// wins, an empty field leaves the child's field empty, and clearing the field
// clears the existing child's on the next reconcile.
func TestReconcileHorizon_ProjectsImagePullPolicy(t *testing.T) {
	t.Run("spec.imagePullPolicy reaches the child", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := horizonControlPlane()
		cp.Spec.ImagePullPolicy = corev1.PullIfNotPresent
		r := newHorizonTestReconciler(t, cp)

		_, err := r.reconcileHorizon(context.Background(), cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.Image.PullPolicy).To(Equal(corev1.PullIfNotPresent))
	})

	t.Run("the override's pullPolicy wins", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := horizonControlPlane()
		cp.Spec.ImagePullPolicy = corev1.PullIfNotPresent
		cp.Spec.Services.Horizon.Image = &commonv1.ImageSpec{
			Repository: "registry.example.com/mirror/horizon",
			Tag:        "custom",
			PullPolicy: corev1.PullNever,
		}
		r := newHorizonTestReconciler(t, cp)

		_, err := r.reconcileHorizon(context.Background(), cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.Image.PullPolicy).To(Equal(corev1.PullNever))
	})

	t.Run("an override without pullPolicy takes spec.imagePullPolicy", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := horizonControlPlane()
		cp.Spec.ImagePullPolicy = corev1.PullIfNotPresent
		cp.Spec.Services.Horizon.Image = &commonv1.ImageSpec{
			Repository: "registry.example.com/mirror/horizon",
			Tag:        "custom",
		}
		r := newHorizonTestReconciler(t, cp)

		_, err := r.reconcileHorizon(context.Background(), cp)
		g.Expect(err).NotTo(HaveOccurred())
		image := getProjectedHorizon(t, r.Client, cp).Spec.Image
		g.Expect(image.Repository).To(Equal("registry.example.com/mirror/horizon"))
		g.Expect(image.PullPolicy).To(Equal(corev1.PullIfNotPresent))
	})

	t.Run("an empty field leaves the child's empty", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := horizonControlPlane()
		r := newHorizonTestReconciler(t, cp)

		_, err := r.reconcileHorizon(context.Background(), cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.Image.PullPolicy).To(BeEmpty())
	})

	t.Run("clearing the field clears the child's", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cp := horizonControlPlane()
		cp.Spec.ImagePullPolicy = corev1.PullIfNotPresent
		r := newHorizonTestReconciler(t, cp)

		_, err := r.reconcileHorizon(context.Background(), cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.Image.PullPolicy).To(Equal(corev1.PullIfNotPresent))

		cp.Spec.ImagePullPolicy = ""
		_, err = r.reconcileHorizon(context.Background(), cp)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.Image.PullPolicy).To(BeEmpty())
	})
}

// TestReconcileImagePullPolicy_OverridePerService pins the precedence across
// two services of one ControlPlane: the pullPolicy on services.keystone.image
// wins for Keystone, while Horizon, which has no override, takes
// spec.imagePullPolicy.
func TestReconcileImagePullPolicy_OverridePerService(t *testing.T) {
	g := NewGomegaWithT(t)
	cp := horizonControlPlane()
	conditions.SetCondition(&cp.Status.Conditions, metav1.Condition{
		Type:               conditionTypeInfrastructureReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: 1,
		Reason:             "InfrastructureReady",
		Message:            "ready",
	})
	cp.Spec.ImagePullPolicy = corev1.PullIfNotPresent
	cp.Spec.Services.Keystone.Image = &commonv1.ImageSpec{
		Repository: "ghcr.io/c5c3/keystone", Tag: "2026.1", PullPolicy: corev1.PullNever,
	}
	r := newHorizonTestReconciler(t, cp)

	// Horizon first: the Keystone pass resets KeystoneReady while its fresh
	// child is not ready yet, and Horizon waits on that condition.
	_, err := r.reconcileHorizon(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())
	_, err = r.reconcileKeystone(context.Background(), cp)
	g.Expect(err).NotTo(HaveOccurred())

	k := &keystonev1alpha1.Keystone{}
	key := types.NamespacedName{Name: keystoneName(cp), Namespace: childNamespace(cp)}
	g.Expect(r.Get(context.Background(), key, k)).To(Succeed())
	g.Expect(k.Spec.Image.PullPolicy).To(Equal(corev1.PullNever))
	g.Expect(getProjectedHorizon(t, r.Client, cp).Spec.Image.PullPolicy).To(Equal(corev1.PullIfNotPresent))
}
