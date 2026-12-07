// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Unit tests for the Placement reconcile entry point, the finalizer-gated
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
	"k8s.io/apimachinery/pkg/types"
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
	"github.com/c5c3/cobaltcore/internal/common/watch"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
	placementmetrics "github.com/c5c3/cobaltcore/operators/placement/internal/metrics"
)

func TestReconcile_FailingSecretsStepShortCircuitsPipeline(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := testPlacement()
	placement.Finalizers = []string{placementFinalizer} // skip the finalizer-add requeue
	// The selected store is explicitly not Ready, so the Secrets step fails fast.
	r := newPlacementTestReconciler(placement, notReadyClusterSecretStore(openBaoClusterStoreName))

	res, err := r.Reconcile(context.Background(), placementRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getPlacement(t, r.Client, "test-placement")
	cond := conditions.GetCondition(got.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	// A later step must not have run: the config step never rendered, so the
	// ExtraConfigHealthy condition it maintains is absent.
	g.Expect(conditions.GetCondition(got.Status.Conditions, "ExtraConfigHealthy")).To(BeNil())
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
	placement := testPlacement()
	placement.Finalizers = nil
	placement.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newPlacementTestReconciler(placement)
	r.Resolver = unresolvableResolver{}

	ctx := context.Background()
	res, err := r.Reconcile(ctx, placementRequest)

	g.Expect(err).NotTo(HaveOccurred(),
		"an unregistered target cluster is a wait, not a reconcile failure")
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getPlacement(t, r.Client, "test-placement")
	cond := conditions.GetCondition(got.Status.Conditions, "SecretsReady")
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
	placement := testPlacement()
	placement.Finalizers = nil
	placement.Generation = 2
	placement.Status.ObservedGeneration = 1
	placement.Spec.Suspend = true
	placement.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newPlacementTestReconciler(placement)
	r.Resolver = unresolvableResolver{}

	ctx := context.Background()
	res, err := r.Reconcile(ctx, placementRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}), "a suspended CR is not requeued")

	got := getPlacement(t, r.Client, "test-placement")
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
	placement := testPlacement()
	placement.Finalizers = []string{placementFinalizer}
	placement.Spec.Database.Host = ""
	placement.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: "managed-db"}
	// A live MariaDB Database owned by this Placement (key is the bare CR name).
	mdb := &mariadbv1alpha1.Database{}
	mdb.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(placement, placementv1alpha1.GroupVersion.WithKind("Placement"))}
	mdb.Name = "test-placement"
	mdb.Namespace = "default"
	r := newPlacementTestReconciler(placement, mdb)

	// Move the Placement into the deleting state.
	g.Expect(r.Delete(context.Background(), placement)).To(Succeed())

	res, err := r.Reconcile(context.Background(), placementRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	got := getPlacement(t, r.Client, "test-placement")
	g.Expect(got.Finalizers).To(ContainElement(placementFinalizer),
		"the finalizer is retained one pass while live MariaDB resources remain")
	g.Expect(apierrors.IsNotFound(r.Get(context.Background(), client.ObjectKeyFromObject(mdb), mdb))).To(BeTrue(),
		"the owned Database was handed to the MariaDB operator")

	// The next pass finds nothing left to request and releases the finalizer
	// without waiting for the MariaDB operator to finish the drop.
	res, err = r.Reconcile(context.Background(), placementRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(apierrors.IsNotFound(r.Get(context.Background(), placementRequest.NamespacedName, got))).To(BeTrue())
}

func TestReconcileDelete_NoLiveResourcesReleasesFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := testPlacement()
	placement.Finalizers = []string{placementFinalizer}
	r := newPlacementTestReconciler(placement) // no MariaDB CRs

	g.Expect(r.Delete(context.Background(), placement)).To(Succeed())

	res, err := r.Reconcile(context.Background(), placementRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	// With the finalizer released, the fake client garbage-collects the CR.
	var gone placementv1alpha1.Placement
	err = r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "test-placement"}, &gone)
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
	placement := testPlacement()
	placement.Finalizers = []string{placementFinalizer}
	r := newPlacementTestReconciler(placement) // no MariaDB CRs
	g.Expect(r.Delete(ctx, placement)).To(Succeed())
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.ConflictFirstUpdate())
	req := placementRequest

	res, err := r.Reconcile(ctx, req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
	var persisted placementv1alpha1.Placement
	g.Expect(r.Get(ctx, req.NamespacedName, &persisted)).To(Succeed())
	g.Expect(persisted.Finalizers).To(ContainElement(placementFinalizer))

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
	g.Expect(placementmetrics.Register()).To(Succeed())
	ctx := context.Background()
	placement := testPlacement()
	placement.Name = "gone-drops-metrics"
	placement.Finalizers = []string{placementFinalizer}
	t.Cleanup(func() { placementmetrics.DeleteForPlacement(placement.Name, placement.Namespace) })
	labels := map[string]string{"placement": placement.Name, "namespace": placement.Namespace, "result": "failed"}
	placementmetrics.RecordDBSync(placement.Name, placement.Namespace, "failed", time.Second)
	g.Expect(findMetricByLabels(t, ctrlmetrics.Registry, "placement_operator_db_sync_total", labels)).NotTo(BeNil(), "the fixture series must exist to be dropped")

	r := newPlacementTestReconciler(placement) // no MariaDB CRs
	key := client.ObjectKeyFromObject(placement)
	r.healthProbeCache.Store(key, placement.UID, "http://placement-api", time.Minute)
	g.Expect(r.Delete(ctx, placement)).To(Succeed())
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.NotFoundOnUpdate())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(findMetricByLabels(t, ctrlmetrics.Registry, "placement_operator_db_sync_total", labels)).To(BeNil(),
		"the per-CR series must not outlive the CR they are labelled with")
	g.Expect(r.healthProbeCache.Has(key)).To(BeFalse(),
		"a CR recreated under the same name must not inherit the probe entry")
}

func TestReconcileDelete_WithoutFinalizerIsNoOp(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := testPlacement()
	placement.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
	r := newPlacementTestReconciler()

	res, err := r.reconcileDelete(context.Background(), r.Client, placement)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(BeEmpty(),
		"a CR without the finalizer emits no cleanup events")
}

func TestSetReadyCondition_TrueOnlyWhenAllSubConditionsTrue(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := testPlacement()

	// Every sub-condition True → aggregate Ready True.
	for _, ct := range subConditionTypes {
		conditions.SetCondition(&placement.Status.Conditions, metav1.Condition{
			Type:               ct,
			ObservedGeneration: placement.Generation,
			Status:             metav1.ConditionTrue,
			Reason:             "OK",
		})
	}
	placementSkeleton.SetReady(placement)
	ready := conditions.GetCondition(placement.Status.Conditions, "Ready")
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))

	// True sub-conditions of an earlier generation vouch for nothing.
	placement.Generation++
	placementSkeleton.SetReady(placement)
	g.Expect(conditions.GetCondition(placement.Status.Conditions, "Ready").Status).To(Equal(metav1.ConditionFalse))
	placement.Generation--

	// Flip one sub-condition False → aggregate Ready flips False.
	conditions.SetCondition(&placement.Status.Conditions, metav1.Condition{
		Type:   "HPAReady",
		Status: metav1.ConditionFalse,
		Reason: "Degraded",
	})
	placementSkeleton.SetReady(placement)
	ready = conditions.GetCondition(placement.Status.Conditions, "Ready")
	g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
}

// recordingFieldIndexer is a client.FieldIndexer that records the keys it was
// asked to register, so the registration helper can be exercised without a
// running manager.
type recordingFieldIndexer struct {
	keys []string
}

func (r *recordingFieldIndexer) IndexField(_ context.Context, _ client.Object, field string, _ client.IndexerFunc) error {
	r.keys = append(r.keys, field)
	return nil
}

func TestPlacementSecretNameExtractor(t *testing.T) {
	g := NewGomegaWithT(t)

	// serviceUser + database Secret names, deduplicated.
	placement := testPlacement()
	g.Expect(placementSecretNameExtractor(placement)).To(ConsistOf("placement-service-user", "placement-db"))

	// The same Secret backing both references collapses to one entry.
	placement.Spec.Database.SecretRef.Name = "placement-service-user"
	g.Expect(placementSecretNameExtractor(placement)).To(ConsistOf("placement-service-user"))

	// An empty database Secret name is skipped.
	placement.Spec.Database.SecretRef.Name = ""
	g.Expect(placementSecretNameExtractor(placement)).To(ConsistOf("placement-service-user"))

	// The wrong object type yields nil rather than a panic.
	g.Expect(placementSecretNameExtractor(&corev1.Secret{})).To(BeNil())
}

func TestRegisterPlacementIndexes_RegistersSecretAndPolicyKeys(t *testing.T) {
	g := NewGomegaWithT(t)

	idx := &recordingFieldIndexer{}
	g.Expect(registerPlacementIndexes(context.Background(), idx)).To(Succeed())
	g.Expect(idx.keys).To(ConsistOf(PlacementSecretNameIndexKey, watch.PolicyConfigMapIndexKey))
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

// terminatingRemotePlacement returns a Placement that names a target cluster and
// is being deleted, carrying the given finalizers, the remote-children finalizer
// and a foreign one so the CR survives the release and the test can read back
// which finalizers the pass dropped.
func terminatingRemotePlacement(t *testing.T, finalizers ...string) (*PlacementReconciler, *placementv1alpha1.Placement) {
	t.Helper()
	g := NewGomegaWithT(t)
	placement := testPlacement()
	placement.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	placement.Finalizers = slices.Concat(finalizers,
		[]string{commonmulticluster.RemoteChildrenFinalizer, "foreign.example.com/keep-alive"})
	deletedAt := metav1.NewTime(time.Now())
	placement.DeletionTimestamp = &deletedAt

	r := newPlacementTestReconciler(placement)
	var terminating placementv1alpha1.Placement
	g.Expect(r.Get(context.Background(), placementRequest.NamespacedName, &terminating)).To(Succeed())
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
	r, terminating := terminatingRemotePlacement(t)

	deployment := ownedRemoteChild(t, terminating,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "test-placement", Namespace: "default"}})
	service := ownedRemoteChild(t, terminating,
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test-placement", Namespace: "default"}})
	job := ownedRemoteChild(t, terminating,
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "test-placement-db-sync", Namespace: "default"}})
	grant := ownedRemoteChild(t, terminating,
		&mariadbv1alpha1.Grant{ObjectMeta: metav1.ObjectMeta{Name: "test-placement", Namespace: "default"}})
	unlabelled := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cluster-ca", Namespace: "default"}}
	foreign := ownedRemoteChild(t,
		&placementv1alpha1.Placement{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "default"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other-db-connection", Namespace: "default"}})
	target := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(deployment, service, job, grant, unlabelled, foreign).Build()

	ctx := context.Background()
	_, err := r.reconcileDeleteRemoteChildren(ctx, commonmulticluster.Remote(target), terminating)

	g.Expect(err).NotTo(HaveOccurred())

	for _, child := range []client.Object{deployment, service, job, grant} {
		err := target.Get(ctx, client.ObjectKeyFromObject(child), child.DeepCopyObject().(client.Object))
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%T %s must be swept", child, child.GetName())
	}
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(unlabelled), &corev1.ConfigMap{})).To(Succeed(),
		"an object nobody claimed is nobody's child")
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(foreign), &corev1.Secret{})).To(Succeed(),
		"another Placement's child must survive this one's teardown")

	updated := getPlacement(t, r.Client, "test-placement")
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
	r, terminating := terminatingRemotePlacement(t, placementFinalizer)

	_, err := r.reconcileDelete(context.Background(), nil, terminating)
	g.Expect(err).NotTo(HaveOccurred())
	_, err = r.reconcileDeleteRemoteChildren(context.Background(), nil, terminating)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).
		To(ConsistOf(ContainSubstring("MariaDB"), ContainSubstring("labelled as owned")))
	g.Expect(getPlacement(t, r.Client, "test-placement").Finalizers).To(ConsistOf("foreign.example.com/keep-alive"),
		"an unreachable target cluster must not pin the CR forever")
}

// TestReconcileDeleteRemoteChildren_SweepFailureKeepsFinalizer is the guard
// against a CR that leaves etcd while its children keep running. A list the
// target cluster refuses says nothing about whether children exist, so the pass
// has to fail and sweep again on the next one.
func TestReconcileDeleteRemoteChildren_SweepFailureKeepsFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemotePlacement(t)

	child := ownedRemoteChild(t, terminating,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "test-placement", Namespace: "default"}})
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
	g.Expect(getPlacement(t, r.Client, "test-placement").Finalizers).To(ContainElement(commonmulticluster.RemoteChildrenFinalizer),
		"a failed sweep must keep the finalizer so the next pass retries")
}

// TestReconcile_InstallsRemoteChildrenFinalizerForATargetCluster verifies that a
// CR naming a target cluster is pinned before anything is projected onto it, so
// a deletion issued between this pass and the next still funnels through the
// sweep.
func TestReconcile_InstallsRemoteChildrenFinalizerForATargetCluster(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := testPlacement()
	placement.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	placement.Finalizers = []string{placementFinalizer} // skip the database finalizer-add requeue
	r := newPlacementTestReconciler(placement)

	res, err := r.Reconcile(context.Background(), placementRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}),
		"the pass installing the finalizer must requeue before any sub-reconciler runs")
	g.Expect(getPlacement(t, r.Client, "test-placement").Finalizers).To(ContainElement(commonmulticluster.RemoteChildrenFinalizer))
}
