// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Unit tests for the Barbican reconcile entry point, the finalizer-gated
// deletion path, and the field-index plumbing.
package controller

import (
	"context"
	"slices"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	mcruntime "sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
	barbicanmetrics "github.com/c5c3/cobaltcore/operators/barbican/internal/metrics"
)

func TestBarbicanSecretNameExtractor(t *testing.T) {
	tests := []struct {
		name  string
		obj   client.Object
		want  []string
		empty bool
	}{
		{
			name: "both references are indexed",
			obj:  testBarbican(),
			want: []string{"barbican-service-user", "barbican-db"},
		},
		{
			name: "one Secret serving both references is indexed once",
			obj: func() client.Object {
				barbican := testBarbican()
				barbican.Spec.Database.SecretRef.Name = "barbican-service-user"
				return barbican
			}(),
			want: []string{"barbican-service-user"},
		},
		{
			name: "an empty reference is skipped",
			obj: func() client.Object {
				barbican := testBarbican()
				barbican.Spec.ServiceUser.SecretRef.Name = ""
				return barbican
			}(),
			want: []string{"barbican-db"},
		},
		{
			name:  "a wrong-type object indexes under nothing",
			obj:   testManagedStore(),
			empty: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			got := barbicanSecretNameExtractor(tc.obj)
			if tc.empty {
				g.Expect(got).To(BeEmpty())
				return
			}
			g.Expect(got).To(Equal(tc.want))
		})
	}
}

func TestBarbicanSecretStoreSecretNameExtractor(t *testing.T) {
	brownfieldWithCA := func() client.Object {
		store := testBrownfieldStore()
		store.Spec.OpenBao.Server.CABundleSecretRef = &barbicanv1alpha1.SecretNameRefSpec{Name: "brownfield-ca"}
		return store
	}
	brownfieldSharedSecret := func() client.Object {
		store := testBrownfieldStore()
		store.Spec.OpenBao.Server.CABundleSecretRef = &barbicanv1alpha1.SecretNameRefSpec{Name: "brownfield-approle"}
		return store
	}

	tests := []struct {
		name  string
		obj   client.Object
		want  []string
		empty bool
	}{
		{name: "credentials only", obj: testBrownfieldStore(), want: []string{"brownfield-approle"}},
		{name: "credentials and CA bundle", obj: brownfieldWithCA(), want: []string{"brownfield-approle", "brownfield-ca"}},
		{name: "one Secret serving both references is indexed once", obj: brownfieldSharedSecret(), want: []string{"brownfield-approle"}},
		{name: "a managed store references no Secret by name", obj: testManagedStore(), empty: true},
		{name: "a wrong-type object indexes under nothing", obj: testBarbican(), empty: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			got := barbicanSecretStoreSecretNameExtractor(tc.obj)
			if tc.empty {
				g.Expect(got).To(BeEmpty())
				return
			}
			g.Expect(got).To(Equal(tc.want))
		})
	}
}

func TestReconcile_FailingSecretsStepShortCircuitsPipeline(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Finalizers = []string{barbicanFinalizer} // skip the finalizer-add requeue
	// The selected store is explicitly not Ready, so the Secrets step fails fast.
	r := newBarbicanTestReconciler(barbican, notReadyClusterSecretStore(openBaoClusterStoreName))

	res, err := r.Reconcile(context.Background(), barbicanRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getBarbican(t, r.Client)
	cond := barbicanCondition(got, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	// A later step must not have run: the config step never rendered, so the
	// ExtraConfigHealthy condition it maintains is absent.
	g.Expect(barbicanCondition(got, "ExtraConfigHealthy")).To(BeNil())
	g.Expect(got.Status.ObservedGeneration).To(Equal(int64(1)))
}

// unresolvableResolver is a ClusterResolver that never knows any cluster. It
// returns the upstream sentinel so the test asserts the message an operator
// actually reads on the CR, not a locally invented string.
type unresolvableResolver struct{}

func (unresolvableResolver) GetCluster(_ context.Context, _ mcruntime.ClusterName) (cluster.Cluster, error) {
	return nil, mcruntime.ErrClusterNotFound
}

// TestReconcile_TargetClusterUnavailableGatesBeforeFinalizer pins this
// service's wiring of the shared target gate: an unresolvable
// spec.targetClusterRef reports SecretsReady=False with the shared reason,
// requeues instead of erroring, and installs no finalizer.
func TestReconcile_TargetClusterUnavailableGatesBeforeFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Finalizers = nil
	barbican.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newBarbicanTestReconciler(barbican)
	r.Resolver = unresolvableResolver{}

	ctx := context.Background()
	res, err := r.Reconcile(ctx, barbicanRequest)

	g.Expect(err).NotTo(HaveOccurred(),
		"an unregistered target cluster is a wait, not a reconcile failure")
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getBarbican(t, r.Client)
	cond := barbicanCondition(got, "SecretsReady")
	g.Expect(cond).NotTo(BeNil(), "the first gate condition must carry the failure")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))

	g.Expect(got.Finalizers).To(BeEmpty(),
		"a CR whose target never resolves must not be pinned by a finalizer")
}

// TestReconcile_SuspendedCRTouchesNothing pins where the suspend gate sits:
// after the deletion branch and before the target-cluster resolution. A
// suspended CR naming an unregistered cluster therefore reports Suspended=True
// and nothing else: no TargetClusterUnavailable, no finalizer, no Ready, and
// its last status.observedGeneration. It is not requeued.
func TestReconcile_SuspendedCRTouchesNothing(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Finalizers = nil
	barbican.Generation = 2
	barbican.Status.ObservedGeneration = 1
	barbican.Spec.Suspend = true
	barbican.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newBarbicanTestReconciler(barbican)
	r.Resolver = unresolvableResolver{}

	ctx := context.Background()
	res, err := r.Reconcile(ctx, barbicanRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}), "a suspended CR is not requeued")

	got := getBarbican(t, r.Client)
	suspended := conditions.GetCondition(got.Status.Conditions, commonreconcile.ConditionTypeSuspended)
	g.Expect(suspended).NotTo(BeNil())
	g.Expect(suspended.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(suspended.Reason).To(Equal(commonreconcile.ReasonReconciliationSuspended))
	g.Expect(suspended.ObservedGeneration).To(Equal(int64(2)))
	g.Expect(conditions.GetCondition(got.Status.Conditions, "Ready")).To(BeNil())
	g.Expect(got.Status.Conditions).NotTo(ContainElement(
		HaveField("Reason", commonmulticluster.TargetClusterUnavailable)),
		"a suspended CR never resolves its target cluster")
	g.Expect(got.Status.ObservedGeneration).To(Equal(int64(1)))
	g.Expect(got.Finalizers).To(BeEmpty())
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(ConsistOf(
		ContainSubstring(commonreconcile.ReasonReconciliationSuspended)))
}

func TestReconcileDelete_LiveResourcesRetainFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Finalizers = []string{barbicanFinalizer}
	barbican.Spec.Database.Host = ""
	barbican.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: "managed-db"}
	// A live MariaDB Database owned by this Barbican (key is the bare CR name).
	mdb := &mariadbv1alpha1.Database{}
	mdb.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(barbican, barbicanv1alpha1.GroupVersion.WithKind("Barbican"))}
	mdb.Name = testBarbicanName
	mdb.Namespace = testNamespace
	r := newBarbicanTestReconciler(barbican, mdb)

	// Move the Barbican into the deleting state.
	g.Expect(r.Delete(context.Background(), barbican)).To(Succeed())

	res, err := r.Reconcile(context.Background(), barbicanRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	g.Expect(getBarbican(t, r.Client).Finalizers).To(ContainElement(barbicanFinalizer),
		"the finalizer is retained one pass while live MariaDB resources remain")
	g.Expect(apierrors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(mdb), mdb))).To(BeTrue(),
		"the owned Database was handed to the MariaDB operator")

	// The next pass finds nothing left to request and releases the finalizer
	// without waiting for the MariaDB operator to finish the drop.
	res, err = r.Reconcile(context.Background(), barbicanRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	var gone barbicanv1alpha1.Barbican
	g.Expect(apierrors.IsNotFound(r.Get(context.Background(), barbicanRequest.NamespacedName, &gone))).To(BeTrue())
}

func TestReconcileDelete_NoLiveResourcesReleasesFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Finalizers = []string{barbicanFinalizer}
	r := newBarbicanTestReconciler(barbican) // no MariaDB CRs

	g.Expect(r.Delete(context.Background(), barbican)).To(Succeed())

	res, err := r.Reconcile(context.Background(), barbicanRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	// With the finalizer released, the fake client garbage-collects the CR.
	var gone barbicanv1alpha1.Barbican
	err = r.Get(context.Background(), barbicanRequest.NamespacedName, &gone)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"the finalizer is released when no live MariaDB resource remains")
}

// TestReconcile_FinalizerReleaseConflictRequeues pins a release on a copy
// older than the stored CR: the pass requeues after RequeueNextPass without an
// error and keeps the finalizer, and the next pass releases it from a fresh
// read.
func TestReconcile_FinalizerReleaseConflictRequeues(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	barbican := testBarbican()
	barbican.Finalizers = []string{barbicanFinalizer}
	r := newBarbicanTestReconciler(barbican) // no MariaDB CRs
	g.Expect(r.Delete(ctx, barbican)).To(Succeed())
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.ConflictFirstUpdate())
	req := barbicanRequest

	res, err := r.Reconcile(ctx, req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
	var persisted barbicanv1alpha1.Barbican
	g.Expect(r.Get(ctx, req.NamespacedName, &persisted)).To(Succeed())
	g.Expect(persisted.Finalizers).To(ContainElement(barbicanFinalizer))

	_, err = r.Reconcile(ctx, req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(r.Get(ctx, req.NamespacedName, &persisted))).To(BeTrue())
}

// TestReconcile_FinalizerReleaseOnAGoneCRStillDropsMetrics pins the clean-up of
// a pass whose release finds the CR already gone: the per-CR series and the
// health probe entry are dropped all the same, because no later pass sees the
// CR to drop them.
func TestReconcile_FinalizerReleaseOnAGoneCRStillDropsMetrics(t *testing.T) {
	g := NewGomegaWithT(t)
	g.Expect(barbicanmetrics.Register()).To(Succeed())
	ctx := context.Background()
	barbican := testBarbican()
	barbican.Name = "gone-drops-metrics"
	barbican.Finalizers = []string{barbicanFinalizer}
	t.Cleanup(func() { barbicanmetrics.DeleteForBarbican(barbican.Name, barbican.Namespace) })
	labels := map[string]string{"barbican": barbican.Name, "namespace": barbican.Namespace, "result": "failed"}
	barbicanmetrics.RecordDBSync(barbican.Name, barbican.Namespace, "failed", time.Second)
	g.Expect(counterValueForLabels(t, ctrlmetrics.Registry, "barbican_operator_db_sync_total", labels)).
		To(Equal(1.0), "the fixture series must exist to be dropped")

	r := newBarbicanTestReconciler(barbican) // no MariaDB CRs
	key := client.ObjectKeyFromObject(barbican)
	r.healthProbeCache.Store(key, barbican.UID, "http://barbican-api", time.Minute)
	g.Expect(r.Delete(ctx, barbican)).To(Succeed())
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.NotFoundOnUpdate())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(counterValueForLabels(t, ctrlmetrics.Registry, "barbican_operator_db_sync_total", labels)).
		To(Equal(-1.0), "the per-CR series must not outlive the CR they are labelled with")
	g.Expect(r.healthProbeCache.Has(key)).To(BeFalse(),
		"a CR recreated under the same name must not inherit the probe entry")
}

func TestReconcileDelete_WithoutFinalizerIsNoOp(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
	r := newBarbicanTestReconciler()

	res, err := r.reconcileDelete(context.Background(), r.Client, barbican)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(BeEmpty(),
		"a CR without the finalizer emits no cleanup events")
}

// TestSetReadyCondition_TrueOnlyWhenAllSubConditionsTrue pins the aggregate: one
// missing or False member is enough to keep Ready False, which is what stops a
// half-projected Barbican from advertising itself as usable.
func TestSetReadyCondition_TrueOnlyWhenAllSubConditionsTrue(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()

	// All but the last sub-condition True: Ready stays False.
	for _, conditionType := range subConditionTypes[:len(subConditionTypes)-1] {
		conditions.SetCondition(&barbican.Status.Conditions, metav1.Condition{
			Type: conditionType, Status: metav1.ConditionTrue, Reason: "Ready", ObservedGeneration: barbican.Generation,
		})
	}
	barbicanSkeleton.SetReady(barbican)
	g.Expect(conditions.GetCondition(barbican.Status.Conditions, "Ready").Status).To(Equal(metav1.ConditionFalse))

	// The last one flips Ready True.
	conditions.SetCondition(&barbican.Status.Conditions, metav1.Condition{
		Type: subConditionTypes[len(subConditionTypes)-1], Status: metav1.ConditionTrue, Reason: "Ready",
		ObservedGeneration: barbican.Generation,
	})
	barbicanSkeleton.SetReady(barbican)
	g.Expect(conditions.GetCondition(barbican.Status.Conditions, "Ready").Status).To(Equal(metav1.ConditionTrue))

	// True sub-conditions of an earlier generation vouch for nothing.
	barbican.Generation++
	barbicanSkeleton.SetReady(barbican)
	g.Expect(conditions.GetCondition(barbican.Status.Conditions, "Ready").Status).To(Equal(metav1.ConditionFalse))
}

// TestSecretNameIndexResolvesBarbican covers the index as the watch mapper will
// use it: a Secret name resolves to the referencing CR through the field
// selector rather than an unfiltered namespace List.
func TestSecretNameIndexResolvesBarbican(t *testing.T) {
	g := NewGomegaWithT(t)
	other := testBarbican()
	other.Name = "other-barbican"
	other.Spec.ServiceUser.SecretRef = commonv1.SecretRefSpec{Name: "other-service-user"}
	other.Spec.Database.SecretRef = commonv1.SecretRefSpec{Name: "other-db"}
	c := barbicanFakeClientBuilder(testBarbican(), other).Build()

	var list barbicanv1alpha1.BarbicanList
	g.Expect(c.List(context.Background(), &list,
		client.InNamespace(testNamespace),
		client.MatchingFields{BarbicanSecretNameIndexKey: "barbican-db"})).To(Succeed())

	g.Expect(list.Items).To(HaveLen(1))
	g.Expect(list.Items[0].Name).To(Equal(testBarbicanName))
}

// --- remote children -------------------------------------------------------

// ownedRemoteChild stamps the ownership labels the projection wrote on a child
// it put on the target cluster, so the sweep selects it exactly as it would
// there.
func ownedRemoteChild(t *testing.T, owner, child client.Object) client.Object {
	t.Helper()
	labels, err := commonmulticluster.OwnerLabels(testScheme(), owner)
	NewGomegaWithT(t).Expect(err).NotTo(HaveOccurred())
	child.SetLabels(labels)
	return child
}

// terminatingRemoteBarbican returns a Barbican that names a target cluster and
// is being deleted, carrying the given finalizers, the remote-children finalizer
// and a foreign one so the CR survives the release and the test can read back
// which finalizers the pass dropped.
func terminatingRemoteBarbican(t *testing.T, finalizers ...string) (*BarbicanReconciler, *barbicanv1alpha1.Barbican) {
	t.Helper()
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	barbican.Finalizers = slices.Concat(finalizers,
		[]string{commonmulticluster.RemoteChildrenFinalizer, "foreign.example.com/keep-alive"})
	deletedAt := metav1.NewTime(time.Now())
	barbican.DeletionTimestamp = &deletedAt

	r := newBarbicanTestReconciler(barbican)
	var terminating barbicanv1alpha1.Barbican
	g.Expect(r.Get(context.Background(), barbicanRequest.NamespacedName, &terminating)).To(Succeed())
	return r, &terminating
}

// TestReconcileDeleteRemoteChildren_SweepsEveryLabelledChild is the whole point
// of the finalizer: no garbage collection cascade crosses the cluster boundary,
// so the objects this CR projected have to be deleted by name from here, across
// every API group they live in. What the sweep leaves standing matters as much:
// a target cluster carries other people's objects, and an object nobody claimed
// or another CR claimed is not ours to remove.
func TestReconcileDeleteRemoteChildren_SweepsEveryLabelledChild(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteBarbican(t)

	deployment := ownedRemoteChild(t, terminating,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: testBarbicanName, Namespace: testNamespace}})
	service := ownedRemoteChild(t, terminating,
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: testBarbicanName, Namespace: testNamespace}})
	cronJob := ownedRemoteChild(t, terminating,
		&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: testBarbicanName + "-db-clean", Namespace: testNamespace}})
	grant := ownedRemoteChild(t, terminating,
		&mariadbv1alpha1.Grant{ObjectMeta: metav1.ObjectMeta{Name: testBarbicanName, Namespace: testNamespace}})
	unlabelled := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cluster-ca", Namespace: testNamespace}}
	foreign := ownedRemoteChild(t,
		&barbicanv1alpha1.Barbican{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: testNamespace}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other-config", Namespace: testNamespace}})
	target := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(deployment, service, cronJob, grant, unlabelled, foreign).Build()

	ctx := context.Background()
	_, err := r.reconcileDeleteRemoteChildren(ctx, commonmulticluster.Remote(target), terminating)

	g.Expect(err).NotTo(HaveOccurred())

	for _, child := range []client.Object{deployment, service, cronJob, grant} {
		err := target.Get(ctx, client.ObjectKeyFromObject(child), child.DeepCopyObject().(client.Object))
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%T %s must be swept", child, child.GetName())
	}
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(unlabelled), &corev1.ConfigMap{})).To(Succeed(),
		"an object nobody claimed is nobody's child")
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(foreign), &corev1.Secret{})).To(Succeed(),
		"another Barbican's child must survive this one's teardown")

	updated := getBarbican(t, r.Client)
	g.Expect(updated.Finalizers).To(ConsistOf("foreign.example.com/keep-alive"),
		"a completed sweep must release the remote-children finalizer and nothing else")
}

// TestReconcileDeleteRemoteChildren_NilChildrenAbandonsAndReleases covers the
// deregistered target cluster. Neither cleanup hook can reach its children, so
// holding a finalizer would only strand the CR in Terminating; what is left
// running is announced rather than silently dropped. Any attempt to delete
// through the nil client would fault, which is what proves nothing was.
func TestReconcileDeleteRemoteChildren_NilChildrenAbandonsAndReleases(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteBarbican(t, barbicanFinalizer)

	_, err := r.reconcileDelete(context.Background(), nil, terminating)
	g.Expect(err).NotTo(HaveOccurred())
	_, err = r.reconcileDeleteRemoteChildren(context.Background(), nil, terminating)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).
		To(ConsistOf(ContainSubstring("MariaDB"), ContainSubstring("labelled as owned")))
	g.Expect(getBarbican(t, r.Client).Finalizers).To(ConsistOf("foreign.example.com/keep-alive"),
		"an unreachable target cluster must not pin the CR forever")
}

// TestReconcileDeleteRemoteChildren_SweepFailureKeepsFinalizer is the guard
// against a CR that leaves etcd while its children keep running. A list the
// target cluster refuses says nothing about whether children exist, so the pass
// has to fail and sweep again on the next one.
func TestReconcileDeleteRemoteChildren_SweepFailureKeepsFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteBarbican(t)

	child := ownedRemoteChild(t, terminating,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: testBarbicanName, Namespace: testNamespace}})
	target := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(child).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if list.GetObjectKind().GroupVersionKind().Kind == "DeploymentList" {
					return apierrors.NewForbidden(appsv1.Resource("deployments"), "", nil)
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()

	ctx := context.Background()
	_, err := r.reconcileDeleteRemoteChildren(ctx, commonmulticluster.Remote(target), terminating)

	g.Expect(err).To(MatchError(ContainSubstring("listing remote Deployment children for teardown")))
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(child), &appsv1.Deployment{})).To(Succeed())
	g.Expect(getBarbican(t, r.Client).Finalizers).To(ContainElement(commonmulticluster.RemoteChildrenFinalizer),
		"a failed sweep must keep the finalizer so the next pass retries")
}

// TestReconcile_InstallsRemoteChildrenFinalizerForATargetCluster verifies that a
// CR naming a target cluster is pinned before anything is projected onto it, so
// a deletion issued between this pass and the next still funnels through the
// sweep.
func TestReconcile_InstallsRemoteChildrenFinalizerForATargetCluster(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	barbican.Finalizers = []string{barbicanFinalizer} // skip the database finalizer-add requeue
	r := newBarbicanTestReconciler(barbican)

	res, err := r.Reconcile(context.Background(), barbicanRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}),
		"the pass installing the finalizer must requeue before any sub-reconciler runs")
	g.Expect(getBarbican(t, r.Client).Finalizers).To(ContainElement(commonmulticluster.RemoteChildrenFinalizer))
}
