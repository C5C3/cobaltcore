// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Unit tests for the Cinder reconcile pipeline: the finalizer contract, the
// target-cluster gates, the teardown of the children a placed CR projected, and
// the Ready aggregation the sub-conditions feed.
package controller

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	mcruntime "sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	"github.com/c5c3/cobaltcore/internal/common/watch"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/cinder/internal/metrics"
)

// getCinder re-reads the Cinder CR from the given client.
func getCinder(t *testing.T, c client.Client, name string) *cinderv1alpha1.Cinder {
	t.Helper()
	var cinder cinderv1alpha1.Cinder
	if err := c.Get(context.Background(), objectKey(name), &cinder); err != nil {
		t.Fatalf("re-reading Cinder %s: %v", name, err)
	}
	return &cinder
}

// --- the finalizer contract -------------------------------------------------

// TestReconcile_FailingSecretsStepShortCircuitsPipeline pins the short-circuit:
// the first step to return a non-zero result ends the pass, so no later step
// gets to write a condition that would read as progress.
func TestReconcile_FailingSecretsStepShortCircuitsPipeline(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := validCinder()
	cinder.Finalizers = []string{cinderFinalizer} // skip the finalizer-add requeue
	// The selected store is explicitly not Ready, so the Secrets step fails fast.
	r := newCinderTestReconciler(cinder, notReadyClusterSecretStore(openBaoClusterStoreName))

	res, err := r.Reconcile(context.Background(), cinderRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getCinder(t, r.Client, testCinderName)
	secretsReady := conditions.GetCondition(got.Status.Conditions, "SecretsReady")
	g.Expect(secretsReady).NotTo(BeNil())
	g.Expect(secretsReady.Status).To(Equal(metav1.ConditionFalse))
	// No later step ran: neither the backend projection nor the database step
	// ever reported.
	g.Expect(conditions.GetCondition(got.Status.Conditions, conditionTypeBackendsReady)).To(BeNil())
	g.Expect(conditions.GetCondition(got.Status.Conditions, "DatabaseReady")).To(BeNil())
}

// --- target-cluster gates ---------------------------------------------------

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
	cinder := validCinder()
	cinder.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newCinderTestReconciler(cinder)
	r.Resolver = unresolvableResolver{}

	ctx := context.Background()
	res, err := r.Reconcile(ctx, cinderRequest)

	g.Expect(err).NotTo(HaveOccurred(),
		"an unregistered target cluster is a wait, not a reconcile failure")
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getCinder(t, r.Client, testCinderName)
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
	cinder := validCinder()
	cinder.Finalizers = nil
	cinder.Generation = 2
	cinder.Status.ObservedGeneration = 1
	cinder.Spec.Suspend = true
	cinder.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newCinderTestReconciler(cinder)
	r.Resolver = unresolvableResolver{}

	ctx := context.Background()
	res, err := r.Reconcile(ctx, cinderRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}), "a suspended CR is not requeued")

	got := getCinder(t, r.Client, testCinderName)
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

func TestReconcile_InstallsRemoteChildrenFinalizerForATargetCluster(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := validCinder()
	cinder.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	cinder.Finalizers = []string{cinderFinalizer} // skip the database finalizer-add requeue
	r := newCinderTestReconciler(cinder)

	res, err := r.Reconcile(context.Background(), cinderRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}),
		"the pass installing the finalizer must requeue before any sub-reconciler runs")
	g.Expect(getCinder(t, r.Client, testCinderName).Finalizers).
		To(ContainElement(commonmulticluster.RemoteChildrenFinalizer))
}

// --- reconcileDelete --------------------------------------------------------

func TestReconcileDelete_LiveResourcesRetainFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := validCinder()
	cinder.Finalizers = []string{cinderFinalizer}
	cinder.Spec.Database.Host = ""
	cinder.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: "mariadb"}
	// A live MariaDB Database owned by this Cinder (key is the bare CR name).
	mdb := &mariadbv1alpha1.Database{}
	mdb.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cinder, cinderv1alpha1.GroupVersion.WithKind("Cinder"))}
	mdb.Name = testCinderName
	mdb.Namespace = testNamespace
	r := newCinderTestReconciler(cinder, mdb)

	// Move the Cinder into the deleting state.
	g.Expect(r.Delete(context.Background(), cinder)).To(Succeed())

	res, err := r.Reconcile(context.Background(), cinderRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	g.Expect(getCinder(t, r.Client, testCinderName).Finalizers).To(ContainElement(cinderFinalizer),
		"the finalizer is retained one pass while live MariaDB resources remain")
}

// TestReconcileDelete_NoLiveResourcesReleasesFinalizerAndDropsMetrics covers the
// terminal pass: the CR leaves etcd and its per-CR series go with it, so a Cinder
// recreated under the same name does not inherit the counters of the one before
// it.
func TestReconcileDelete_NoLiveResourcesReleasesFinalizerAndDropsMetrics(t *testing.T) {
	g := NewGomegaWithT(t)
	g.Expect(metrics.Register()).To(Succeed())

	cinder := validCinder()
	cinder.Name = "delete-drops-metrics"
	cinder.Finalizers = []string{cinderFinalizer}
	t.Cleanup(func() { metrics.DeleteForCinder(cinder.Name, cinder.Namespace) })
	metrics.RecordDBPurge(cinder.Name, cinder.Namespace, "failed", time.Second)
	g.Expect(dbPurgeCount(t, cinder, "failed")).To(Equal(1.0), "the fixture series must exist to be dropped")

	r := newCinderTestReconciler(cinder) // no MariaDB CRs
	g.Expect(r.Delete(context.Background(), cinder)).To(Succeed())

	res, err := r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: objectKey(cinder.Name)})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	// With the finalizer released, the fake client garbage-collects the CR.
	var gone cinderv1alpha1.Cinder
	err = r.Get(context.Background(), objectKey(cinder.Name), &gone)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"the finalizer is released when no live MariaDB resource remains")
	g.Expect(dbPurgeCount(t, cinder, "failed")).To(BeZero(),
		"the per-CR series must not outlive the CR they are labelled with")
}

// TestReconcile_FinalizerReleaseConflictRequeues pins a release on a copy
// older than the stored Cinder: the pass requeues after RequeueNextPass
// without an error and keeps the finalizer, and the next pass releases it from
// a fresh read.
func TestReconcile_FinalizerReleaseConflictRequeues(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cinder := validCinder()
	cinder.Finalizers = []string{cinderFinalizer}
	r := newCinderTestReconciler(cinder) // no MariaDB CRs
	g.Expect(r.Delete(ctx, cinder)).To(Succeed())
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.ConflictFirstUpdate())
	req := ctrl.Request{NamespacedName: objectKey(cinder.Name)}

	res, err := r.Reconcile(ctx, req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
	var persisted cinderv1alpha1.Cinder
	g.Expect(r.Get(ctx, objectKey(cinder.Name), &persisted)).To(Succeed())
	g.Expect(persisted.Finalizers).To(ContainElement(cinderFinalizer))

	_, err = r.Reconcile(ctx, req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(r.Get(ctx, objectKey(cinder.Name), &persisted))).To(BeTrue())
}

// TestReconcile_FinalizerReleaseOnAGoneCRStillDropsMetrics pins the clean-up of
// a pass whose release finds the CR already gone: the per-CR series and the
// health probe entry are dropped all the same, because no later pass sees the
// CR to drop them.
func TestReconcile_FinalizerReleaseOnAGoneCRStillDropsMetrics(t *testing.T) {
	g := NewGomegaWithT(t)
	g.Expect(metrics.Register()).To(Succeed())
	ctx := context.Background()
	cinder := validCinder()
	cinder.Name = "gone-drops-metrics"
	cinder.Finalizers = []string{cinderFinalizer}
	t.Cleanup(func() { metrics.DeleteForCinder(cinder.Name, cinder.Namespace) })
	metrics.RecordDBPurge(cinder.Name, cinder.Namespace, "failed", time.Second)
	g.Expect(dbPurgeCount(t, cinder, "failed")).To(Equal(1.0), "the fixture series must exist to be dropped")

	r := newCinderTestReconciler(cinder) // no MariaDB CRs
	key := objectKey(cinder.Name)
	r.healthProbeCache.Store(key, cinder.UID, "http://cinder-api", time.Minute)
	g.Expect(r.Delete(ctx, cinder)).To(Succeed())
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.NotFoundOnUpdate())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(dbPurgeCount(t, cinder, "failed")).To(BeZero(),
		"the per-CR series must not outlive the CR they are labelled with")
	g.Expect(r.healthProbeCache.Has(key)).To(BeFalse(),
		"a CR recreated under the same name must not inherit the probe entry")
}

// TestReconcileDelete_WithoutTheFinalizerIsANoOp guards the entry condition: a CR
// this operator never claimed must not have its database CRs deleted out from
// under whoever does own them.
func TestReconcileDelete_WithoutTheFinalizerIsANoOp(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := validCinder() // no finalizer
	mdb := &mariadbv1alpha1.Database{}
	mdb.Name = testCinderName
	mdb.Namespace = testNamespace
	r := newCinderTestReconciler(cinder, mdb)

	ctx := context.Background()
	res, err := r.reconcileDelete(ctx, r.Client, cinder)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(r.Get(ctx, objectKey(testCinderName), &mariadbv1alpha1.Database{})).To(Succeed(),
		"an unclaimed CR must not trigger a database teardown")
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(BeEmpty())
}

// --- remote children --------------------------------------------------------

// ownedRemoteChild stamps the ownership labels the projection wrote on a child it
// put on the target cluster, so the sweep selects it exactly as it would there.
func ownedRemoteChild(t *testing.T, owner, child client.Object) client.Object {
	t.Helper()
	labels, err := commonmulticluster.OwnerLabels(testScheme(), owner)
	NewGomegaWithT(t).Expect(err).NotTo(HaveOccurred())
	child.SetLabels(labels)
	return child
}

// terminatingRemoteCinder returns a Cinder that names a target cluster and is
// being deleted, carrying the given finalizers, the remote-children finalizer and
// a foreign one so the CR survives the release and the test can read back which
// finalizers the pass dropped.
func terminatingRemoteCinder(t *testing.T, finalizers ...string) (*CinderReconciler, *cinderv1alpha1.Cinder) {
	t.Helper()
	g := NewGomegaWithT(t)
	cinder := validCinder()
	cinder.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	cinder.Finalizers = slices.Concat(finalizers,
		[]string{commonmulticluster.RemoteChildrenFinalizer, "foreign.example.com/keep-alive"})
	deletedAt := metav1.NewTime(time.Now())
	cinder.DeletionTimestamp = &deletedAt

	r := newCinderTestReconciler(cinder)
	var terminating cinderv1alpha1.Cinder
	g.Expect(r.Get(context.Background(), cinderRequest.NamespacedName, &terminating)).To(Succeed())
	return r, &terminating
}

// TestReconcileDeleteRemoteChildren_SweepsEveryLabelledChild is the whole point
// of the finalizer: no garbage collection cascade crosses the cluster boundary,
// so the objects this CR projected have to be deleted by name from here, across
// every API group they live in. What the sweep leaves standing matters as much: a
// target cluster carries other people's objects, and an object nobody claimed or
// another CR claimed is not ours to remove.
func TestReconcileDeleteRemoteChildren_SweepsEveryLabelledChild(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteCinder(t)

	deployment := ownedRemoteChild(t, terminating,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: testCinderName + "-volume-a", Namespace: testNamespace}})
	service := ownedRemoteChild(t, terminating,
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: testCinderName, Namespace: testNamespace}})
	cronJob := ownedRemoteChild(t, terminating,
		&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: testCinderName + "-db-purge", Namespace: testNamespace}})
	policy := ownedRemoteChild(t, terminating,
		&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: testCinderName, Namespace: testNamespace}})
	unlabelled := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cluster-ca", Namespace: testNamespace}}
	foreign := ownedRemoteChild(t,
		&cinderv1alpha1.Cinder{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: testNamespace}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other-backend-a", Namespace: testNamespace}})
	target := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(deployment, service, cronJob, policy, unlabelled, foreign).Build()

	ctx := context.Background()
	_, err := r.reconcileDeleteRemoteChildren(ctx, commonmulticluster.Remote(target), terminating)

	g.Expect(err).NotTo(HaveOccurred())

	for _, child := range []client.Object{deployment, service, cronJob, policy} {
		err := target.Get(ctx, client.ObjectKeyFromObject(child), child.DeepCopyObject().(client.Object))
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%T %s must be swept", child, child.GetName())
	}
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(unlabelled), &corev1.ConfigMap{})).To(Succeed(),
		"an object nobody claimed is nobody's child")
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(foreign), &corev1.Secret{})).To(Succeed(),
		"another Cinder's child must survive this one's teardown")

	g.Expect(getCinder(t, r.Client, testCinderName).Finalizers).To(ConsistOf("foreign.example.com/keep-alive"),
		"a completed sweep must release the remote-children finalizer and nothing else")
}

// TestReconcileDeleteRemoteChildren_NilChildrenAbandonsAndReleases covers the
// deregistered target cluster. Neither cleanup hook can reach its children, so
// holding a finalizer would only strand the CR in Terminating; what is left
// running is announced rather than silently dropped. Any attempt to delete
// through the nil client would fault, which is what proves nothing was.
func TestReconcileDeleteRemoteChildren_NilChildrenAbandonsAndReleases(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteCinder(t, cinderFinalizer)

	_, err := r.reconcileDelete(context.Background(), nil, terminating)
	g.Expect(err).NotTo(HaveOccurred())
	_, err = r.reconcileDeleteRemoteChildren(context.Background(), nil, terminating)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).
		To(ConsistOf(ContainSubstring("MariaDB"), ContainSubstring("labelled as owned")))
	g.Expect(getCinder(t, r.Client, testCinderName).Finalizers).To(ConsistOf("foreign.example.com/keep-alive"),
		"an unreachable target cluster must not pin the CR forever")
}

// TestReconcileDeleteRemoteChildren_SweepFailureKeepsFinalizer is the guard
// against a CR that leaves etcd while its children keep running. A list the
// target cluster refuses says nothing about whether children exist, so the pass
// has to fail and sweep again on the next one.
func TestReconcileDeleteRemoteChildren_SweepFailureKeepsFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteCinder(t)

	child := ownedRemoteChild(t, terminating,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: testCinderName, Namespace: testNamespace}})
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
	g.Expect(getCinder(t, r.Client, testCinderName).Finalizers).
		To(ContainElement(commonmulticluster.RemoteChildrenFinalizer),
			"a failed sweep must keep the finalizer so the next pass retries")
}

// --- indexes and the Ready aggregation --------------------------------------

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

// The two satellite kinds index under the same field path, and so do the
// Cinder's Secret names and the key Secret names of an RBD backend and an RBD
// backup target, so the registration has to be counted per kind rather than per
// key name: a helper that registered only one of a pair would leave the other's
// lookup failing.
func TestRegisterCinderIndexes_RegistersOnePerIndexedKind(t *testing.T) {
	g := NewGomegaWithT(t)

	idx := &recordingFieldIndexer{}
	g.Expect(registerCinderIndexes(context.Background(), idx)).To(Succeed())

	g.Expect(idx.keys).To(ConsistOf(CinderSecretNameIndexKey, CinderBackendSecretNameIndexKey,
		CinderBackupBackendSecretNameIndexKey, watch.PolicyConfigMapIndexKey, CinderBackendCinderRefIndexKey,
		CinderBackupBackendCinderRefIndexKey))
}

// The Ceph rule opens the union of the networks the projected RBD backends
// name, once each and in a stable order, so two backends on one Ceph cluster
// yield one peer per network and a reordered list does not re-render the policy.
func TestPipelineState_CephNetworks(t *testing.T) {
	g := NewGomegaWithT(t)

	first := testRBDBackendProjection("rbd-a")
	first.rbd.networks = []string{"10.244.0.0/16"}
	second := testRBDBackendProjection("rbd-b")
	second.rbd.networks = []string{"10.128.0.0/22", "10.244.0.0/16"}
	state := &pipelineState{backends: []backendProjection{first, testBackendProjection("nfs"), second}}
	g.Expect(state.cephNetworks()).To(Equal([]string{"10.128.0.0/22", "10.244.0.0/16"}))
	g.Expect(second.rbd.networks).To(Equal([]string{"10.128.0.0/22", "10.244.0.0/16"}),
		"the union is built on a copy, never on a backend's own list")

	nfsOnly := &pipelineState{backends: []backendProjection{testBackendProjection("nfs")}}
	g.Expect(nfsOnly.cephNetworks()).To(BeNil())
	g.Expect((&pipelineState{}).cephNetworks()).To(BeNil())

	// An RBD backup target adds its networks to the volume backends', once each
	// and sorted.
	volume := testRBDBackendProjection("rbd-a")
	volume.rbd.networks = []string{"10.244.0.0/16"}
	target := testRBDBackupProjection()
	target.rbd.networks = []string{"10.128.0.0/22", "10.96.0.0/12"}
	withTarget := &pipelineState{backends: []backendProjection{volume}, backup: target}
	g.Expect(withTarget.cephNetworks()).To(Equal([]string{"10.128.0.0/22", "10.244.0.0/16", "10.96.0.0/12"}))
	g.Expect(target.rbd.networks).To(Equal([]string{"10.128.0.0/22", "10.96.0.0/12"}),
		"the union is built on a copy, never on the target's own list")

	// A target alone still opens the rule.
	targetOnly := &pipelineState{backup: testRBDBackupProjection()}
	g.Expect(targetOnly.cephNetworks()).To(Equal(testRBDBackupProjection().rbd.networks))

	// An NFS target opens no Ceph network.
	nfsTarget := &pipelineState{backends: []backendProjection{testBackendProjection("nfs")}, backup: testBackupProjection()}
	g.Expect(nfsTarget.cephNetworks()).To(BeNil())
}

// TestSubConditionTypes_PinsTheAggregatedVocabulary keeps the Ready contract
// deliberate: every entry is a condition some sub-reconciler sets, and
// ExtraConfigHealthy stays out because a user-owned overlay must not depool an
// API that serves.
func TestSubConditionTypes_PinsTheAggregatedVocabulary(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(subConditionTypes).To(ConsistOf(
		"SecretsReady",
		"BackendsReady",
		"BackupBackendReady",
		"DatabaseReady",
		"SchedulerReady",
		"VolumeServicesReady",
		"BackupServiceReady",
		"DeploymentReady",
		"CinderAPIReady",
		"HPAReady",
		"VPAReady",
		"NetworkPolicyReady",
		"HTTPRouteReady",
		"DBPurgeReady",
	))
	g.Expect(subConditionTypes).NotTo(ContainElement("ExtraConfigHealthy"),
		"the extraConfig overlay is informational and must not gate Ready")
}

func TestSetReadyCondition_TrueOnlyWhenAllSubConditionsTrue(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := validCinder()

	// Every sub-condition True → aggregate Ready True.
	for _, ct := range subConditionTypes {
		conditions.SetCondition(&cinder.Status.Conditions, metav1.Condition{
			Type:               ct,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: cinder.Generation,
			Reason:             "OK",
		})
	}
	cinderSkeleton.SetReady(cinder)
	ready := conditions.GetCondition(cinder.Status.Conditions, "Ready")
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))

	// True sub-conditions of an earlier generation vouch for nothing.
	cinder.Generation++
	cinderSkeleton.SetReady(cinder)
	g.Expect(conditions.GetCondition(cinder.Status.Conditions, "Ready").Status).To(Equal(metav1.ConditionFalse))
	cinder.Generation--

	// Flip one sub-condition False → aggregate Ready flips False.
	conditions.SetCondition(&cinder.Status.Conditions, metav1.Condition{
		Type:   "VolumeServicesReady",
		Status: metav1.ConditionFalse,
		Reason: "Degraded",
	})
	cinderSkeleton.SetReady(cinder)
	ready = conditions.GetCondition(cinder.Status.Conditions, "Ready")
	g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
}

// --- the export egress the pipeline hands the network policy -----------------

func TestPipelineState_PolicyShareHosts(t *testing.T) {
	g := NewGomegaWithT(t)

	// No backup target: the volume backends' exports are passed through untouched.
	state := &pipelineState{shareHosts: testShareHosts}
	g.Expect(state.policyShareHosts()).To(Equal(testShareHosts))

	// A backup target adds its own export, and the backends' slice is not
	// rewritten under the step that produced it.
	state.backup = &backupProjection{
		name: "vault", backupType: cinderv1alpha1.CinderBackupBackendTypeNFS, server: "backup.nfs.example.com",
	}
	g.Expect(state.policyShareHosts()).To(Equal(append(append([]string{}, testShareHosts...),
		"tcp://backup.nfs.example.com:2049")))
	g.Expect(state.shareHosts).To(Equal(testShareHosts))

	// A backup-only Cinder still reports one export.
	backupOnly := &pipelineState{backup: state.backup}
	g.Expect(backupOnly.policyShareHosts()).To(ConsistOf("tcp://backup.nfs.example.com:2049"))
}

// An RBD backup target mounts no export, so it adds no 2049 host: its egress is
// the Ceph rule, which cephNetworks carries.
func TestPipelineState_PolicyShareHostsSkipsRBDBackup(t *testing.T) {
	g := NewGomegaWithT(t)

	rbd := &pipelineState{shareHosts: testShareHosts, backup: testRBDBackupProjection()}
	g.Expect(rbd.policyShareHosts()).To(Equal(testShareHosts))
	g.Expect((&pipelineState{backup: testRBDBackupProjection()}).policyShareHosts()).To(BeEmpty())

	nfs := &pipelineState{shareHosts: testShareHosts, backup: testBackupProjection()}
	g.Expect(nfs.policyShareHosts()).To(ContainElement(
		fmt.Sprintf("tcp://%s:%d", testBackupProjection().server, nfsEgressPort)))
}

// TestPipelineSteps_NetworkPolicyOpensTheBackupExport is the end of that thread:
// the backup target's export has to reach the policy before the migration Jobs
// and the workloads start, or a Cinder whose only share is the backup one would
// have its cinder-backup pod blocked from the NFS server it writes to.
func TestPipelineSteps_NetworkPolicyOpensTheBackupExport(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := validCinder()
	cinder.Spec.NetworkPolicy = cinderNetworkPolicySpec()
	r := newNetworkPolicyTestReconciler(cinder)

	// No volume backend at all, so 2049 can only come from the backup target.
	state := &pipelineState{backup: &backupProjection{
		name: "vault", backupType: cinderv1alpha1.CinderBackupBackendTypeNFS, server: "backup.nfs.example.com",
	}}
	res, err := networkPolicyStep(g, r, cinder, state).Fn(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	var np networkingv1.NetworkPolicy
	g.Expect(r.Get(context.Background(), objectKey(testCinderName), &np)).To(Succeed())
	g.Expect(egressPorts(&np)).To(ContainElement(nfsEgressPort),
		"the backup share must open the NFS egress rule on its own")
}

// TestPipelineSteps_NetworkPolicyRevokesAtOnce is the discriminating half: the
// live policy the running pods were rolled out under opens an export and another
// broker port, but with neither a share nor that port left the step installs the
// restrictive policy at once, ahead of every rollout, rather than keep them open.
func TestPipelineSteps_NetworkPolicyRevokesAtOnce(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := validCinder()
	cinder.Spec.NetworkPolicy = cinderNetworkPolicySpec()
	r := newNetworkPolicyTestReconciler(cinder, buildCinderNetworkPolicy(cinder, "", 5671, testShareHosts, nil))

	_, err := networkPolicyStep(g, r, cinder, &pipelineState{egressPort: testEgressPort}).Fn(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	var np networkingv1.NetworkPolicy
	g.Expect(r.Get(context.Background(), objectKey(testCinderName), &np)).To(Succeed())
	g.Expect(egressPorts(&np)).To(ContainElement(int(testEgressPort)))
	g.Expect(egressPorts(&np)).NotTo(ContainElement(BeElementOf(nfsEgressPort, 5671)))
}

// networkPolicyStep pins the NetworkPolicy step behind every input it derives
// egress from and ahead of every Job and workload, and returns it so the tests
// above drive the production wiring.
func networkPolicyStep(g Gomega, r *CinderReconciler, cinder *cinderv1alpha1.Cinder,
	state *pipelineState,
) commonreconcile.Step {
	steps := r.pipelineSteps(r.Client, cinder, state)
	names := make([]string, 0, len(steps))
	for _, step := range steps {
		names = append(names, step.Name)
	}
	g.Expect(names).WithOffset(1).To(Equal([]string{
		"Secrets", "DBConnectionSecret", "TransportURLSecret", "Backends", "BackupBackend", "NetworkPolicy",
		"Config", "Database", "Scheduler", "VolumeServices", "BackupService", "Deployment", "DBPurge", "",
	}))
	return steps[slices.Index(names, "NetworkPolicy")]
}
