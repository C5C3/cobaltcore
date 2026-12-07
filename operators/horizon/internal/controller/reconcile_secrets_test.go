// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
)

func TestReconcileSecrets_StoreNotReady(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	r := newTestReconciler(testScheme(), h, notReadyClusterSecretStore(openBaoClusterStoreName))

	res, digest, err := r.reconcileSecrets(context.Background(), r.Client, h)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())
	cond := conditions.GetCondition(h.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("SecretStoreNotReady"))
}

func TestReconcileSecrets_SecretMissing(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	// Store ready, but neither the Secret nor its ExternalSecret exists.
	r := newTestReconciler(testScheme(), h, readyClusterSecretStore(openBaoClusterStoreName))

	res, digest, err := r.reconcileSecrets(context.Background(), r.Client, h)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())
	cond := conditions.GetCondition(h.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForSecretKey"))
	g.Expect(cond.Message).To(ContainSubstring("not found yet"))
}

func TestReconcileSecrets_SecretMissingExpectedKey(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	// The Secret exists but under the wrong data key; without the
	// ExternalSecret the gate attributes this as ExternalSecretMissing (the
	// Secret is unusable and no ExternalSecret explains why).
	r := newTestReconciler(
		testScheme(), h,
		readyClusterSecretStore(openBaoClusterStoreName),
		secretKeySecret("horizon-secret-key", "default", "wrong-key", "value"),
	)

	res, digest, err := r.reconcileSecrets(context.Background(), r.Client, h)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())
	cond := conditions.GetCondition(h.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForSecretKey"))
}

func TestReconcileSecrets_ReadyReturnsDigest(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	r := newTestReconciler(
		testScheme(), h,
		readyClusterSecretStore(openBaoClusterStoreName),
		secretKeySecret("horizon-secret-key", "default", "secret-key", "super-secret"),
	)

	res, digest, err := r.reconcileSecrets(context.Background(), r.Client, h)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(digest).NotTo(BeEmpty())
	// The digest is a hash, never the raw key material.
	g.Expect(digest).NotTo(ContainSubstring("super-secret"))
	cond := conditions.GetCondition(h.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("SecretsAvailable"))
}

func TestReconcileSecrets_DigestChangesWithKeyMaterial(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	r1 := newTestReconciler(
		testScheme(), h,
		readyClusterSecretStore(openBaoClusterStoreName),
		secretKeySecret("horizon-secret-key", "default", "secret-key", "value-one"),
	)
	_, digest1, err := r1.reconcileSecrets(context.Background(), r1.Client, h)
	g.Expect(err).NotTo(HaveOccurred())

	r2 := newTestReconciler(
		testScheme(), h,
		readyClusterSecretStore(openBaoClusterStoreName),
		secretKeySecret("horizon-secret-key", "default", "secret-key", "value-two"),
	)
	_, digest2, err := r2.reconcileSecrets(context.Background(), r2.Client, h)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(digest1).NotTo(Equal(digest2), "a rotated SECRET_KEY must produce a different digest so the Deployment rolls")
}

// TestReconcileSecrets_DigestIgnoresTheRestOfTheSecret pins the other half: the
// Secret watch wakes the CR on every write to the Secret, and only a new key
// value may roll the dashboard. ESO rewrites labels and annotations on every
// sync, and a second data key is nothing the pods read.
func TestReconcileSecrets_DigestIgnoresTheRestOfTheSecret(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	r1 := newTestReconciler(
		testScheme(), h,
		readyClusterSecretStore(openBaoClusterStoreName),
		secretKeySecret("horizon-secret-key", "default", "secret-key", "value-one"),
	)
	_, digest1, err := r1.reconcileSecrets(context.Background(), r1.Client, h)
	g.Expect(err).NotTo(HaveOccurred())

	resynced := secretKeySecret("horizon-secret-key", "default", "secret-key", "value-one")
	resynced.Labels = map[string]string{"reconcile.external-secrets.io/managed": "true"}
	resynced.Annotations = map[string]string{"reconcile.external-secrets.io/data-hash": "resynced"}
	resynced.Data["unrelated"] = []byte("not mounted")
	r2 := newTestReconciler(testScheme(), h, readyClusterSecretStore(openBaoClusterStoreName), resynced)
	_, digest2, err := r2.reconcileSecrets(context.Background(), r2.Client, h)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(digest2).To(Equal(digest1), "only the SECRET_KEY value may change the rollout digest")
}

// TestReconcileSecrets_NamespacedStoreReady_GatesThroughTenantStore verifies a
// Horizon that selects a namespaced SecretStore gates SecretsReady on that
// store (resolved in the Horizon's own namespace), not the cluster store.
func TestReconcileSecrets_NamespacedStoreReady_GatesThroughTenantStore(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	h.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{
		Kind: commonv1.SecretStoreKindNamespaced, Name: "openbao-tenant-store",
	}
	// Only the namespaced store is Ready; no cluster store exists.
	r := newTestReconciler(
		testScheme(), h,
		readySecretStore("openbao-tenant-store", "default"),
		secretKeySecret("horizon-secret-key", "default", "secret-key", "super-secret"),
	)

	res, digest, err := r.reconcileSecrets(context.Background(), r.Client, h)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(digest).NotTo(BeEmpty())
	cond := conditions.GetCondition(h.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("SecretsAvailable"))
}

// TestReconcileSecrets_NamespacedStoreMissing_SetsCondition verifies a Horizon
// pinned to an absent namespaced SecretStore flips SecretsReady False with a
// message naming the namespaced kind and store name, even though no cluster
// store exists to fall back on.
func TestReconcileSecrets_NamespacedStoreMissing_SetsCondition(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	h.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{
		Kind: commonv1.SecretStoreKindNamespaced, Name: "openbao-tenant-store",
	}
	r := newTestReconciler(testScheme(), h)

	res, digest, err := r.reconcileSecrets(context.Background(), r.Client, h)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())
	cond := conditions.GetCondition(h.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("SecretStoreNotReady"))
	g.Expect(cond.Message).To(ContainSubstring("SecretStore"))
	g.Expect(cond.Message).To(ContainSubstring("openbao-tenant-store"))
}

func TestEffectiveSecretKeyKey_DefaultsWhenEmpty(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	h.Spec.SecretKeyRef.Key = ""

	g.Expect(h.Spec.EffectiveSecretKeyKey()).To(Equal("secret-key"))

	h.Spec.SecretKeyRef.Key = "custom"
	g.Expect(h.Spec.EffectiveSecretKeyKey()).To(Equal("custom"))
}

// TestReconcileSecrets_NamespaceScopedRefusesClusterStore pins the refusal a
// namespace-scoped operator gives a Horizon that omits spec.secretStoreRef: its
// effective store is the cluster-scoped default, which a Role cannot grant, so
// the gate sets SecretsReady=False/ClusterSecretStoreUnsupported and requeues
// without reading the ClusterSecretStore at all.
func TestReconcileSecrets_NamespaceScopedRefusesClusterStore(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	h.Spec.SecretStoreRef = nil
	h.Generation = 3
	c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(h).WithStatusSubresource(&horizonv1alpha1.Horizon{}).
		WithInterceptorFuncs(testutil.ForbidClusterSecretStoreGet(t)).
		Build()
	r := &HorizonReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10), NamespaceScoped: true}

	res, digest, err := r.reconcileSecrets(context.Background(), r.Client, h)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(digest).To(BeEmpty())
	cond := conditions.GetCondition(h.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("ClusterSecretStoreUnsupported"))
	g.Expect(cond.ObservedGeneration).To(Equal(h.Generation))
}
