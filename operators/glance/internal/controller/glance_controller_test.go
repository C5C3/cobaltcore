// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Unit tests for the field-index extractors and registration helpers shared by
// the Glance and GlanceBackend controllers.
package controller

import (
	"context"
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
	"github.com/c5c3/cobaltcore/internal/common/watch"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/glance/internal/metrics"
)

// TestReconcile_InstallsFinalizersBeforeThePipeline pins the Glance wiring of
// the shared lifecycle: the Glance finalizer and, for a placed CR, the
// remote-children finalizer go on one per pass. Ordering, suspension, target
// holds and abandonment are covered in internal/common/lifecycle.
func TestReconcile_InstallsFinalizersBeforeThePipeline(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance() // no finalizer yet
	glance.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	r := newGlanceTestReconciler(glance)

	for _, want := range [][]string{{glanceFinalizer}, {glanceFinalizer, commonmulticluster.RemoteChildrenFinalizer}} {
		g.Expect(r.Reconcile(context.Background(), glanceRequest)).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
		g.Expect(getGlance(t, r.Client, "test-glance").Finalizers).To(Equal(want))
	}
}

func TestReconcile_FailingSecretsStepShortCircuitsPipeline(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	glance.Finalizers = []string{glanceFinalizer} // skip the finalizer-add requeue
	// The selected store is explicitly not Ready, so the Secrets step fails fast.
	r := newGlanceTestReconciler(glance, notReadyClusterSecretStore(openBaoClusterStoreName))

	res, err := r.Reconcile(context.Background(), glanceRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getGlance(t, r.Client, "test-glance")
	secrets := conditions.GetCondition(got.Status.Conditions, "SecretsReady")
	g.Expect(secrets).NotTo(BeNil())
	g.Expect(secrets.Status).To(Equal(metav1.ConditionFalse))
	// A later step must not have run: BackendsReady is never set when Secrets
	// short-circuits the pipeline.
	g.Expect(conditions.GetCondition(got.Status.Conditions, "BackendsReady")).To(BeNil())
	g.Expect(conditions.GetCondition(got.Status.Conditions, "DatabaseReady")).To(BeNil())
}

// unresolvableResolver is a ClusterResolver that never knows any cluster. It
// returns the upstream sentinel so the test asserts the message an operator
// actually reads on the CR, not a locally invented string.
type unresolvableResolver struct{}

func (unresolvableResolver) GetCluster(_ context.Context, _ mcruntime.ClusterName) (cluster.Cluster, error) {
	return nil, mcruntime.ErrClusterNotFound
}

// TestReconcileDelete_AbandonedTargetReleasesFinalizer covers the nil children
// client the lifecycle hands over once a target stayed unresolvable through the
// abandonment window: the MariaDB CRs on it are announced, not deleted, and the
// finalizer is released.
func TestReconcileDelete_AbandonedTargetReleasesFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	glance := testGlance()
	glance.Finalizers = []string{glanceFinalizer}
	r := newGlanceTestReconciler(glance)
	g.Expect(r.Delete(ctx, glance)).To(Succeed())

	g.Expect(r.reconcileDelete(ctx, nil, getGlance(t, r.Client, "test-glance"))).To(BeZero())
	g.Expect(apierrors.IsNotFound(r.Get(ctx, glanceRequest.NamespacedName, glance))).To(BeTrue())
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).
		To(ContainElement(ContainSubstring("RemoteChildrenAbandoned")))
}

// TestReconcile_TargetClusterUnavailableGatesBeforeFinalizer pins the failure
// surface of an unresolvable spec.targetClusterRef: the CR reports
// SecretsReady=False with the shared reason, the pass requeues instead of
// erroring, and the CR is left without a finalizer.
func TestReconcile_TargetClusterUnavailableGatesBeforeFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	glance.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newGlanceTestReconciler(glance)
	r.Resolver = unresolvableResolver{}

	res, err := r.Reconcile(context.Background(), glanceRequest)

	g.Expect(err).NotTo(HaveOccurred(),
		"an unregistered target cluster is a wait, not a reconcile failure")
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getGlance(t, r.Client, "test-glance")
	cond := conditions.GetCondition(got.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil(), "the first gate condition must carry the failure")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))

	g.Expect(got.Finalizers).To(BeEmpty(),
		"a CR whose target never resolves must not be pinned by a finalizer")
}

func TestReconcileDelete_LiveResourcesRetainFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	glance.Finalizers = []string{glanceFinalizer}
	glance.Spec.Database.Host = ""
	glance.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: "managed-db"}
	// A live MariaDB Database owned by this Glance (key is the bare CR name).
	mdb := &mariadbv1alpha1.Database{}
	mdb.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(glance, glancev1alpha1.GroupVersion.WithKind("Glance"))}
	mdb.Name = "test-glance"
	mdb.Namespace = "default"
	r := newGlanceTestReconciler(glance, mdb)

	// Move the Glance into the deleting state.
	g.Expect(r.Delete(context.Background(), glance)).To(Succeed())

	res, err := r.Reconcile(context.Background(), glanceRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	got := getGlance(t, r.Client, "test-glance")
	g.Expect(got.Finalizers).To(ContainElement(glanceFinalizer),
		"the finalizer is retained one pass while live MariaDB resources remain")
}

// TestReconcile_FinalizerReleaseConflictRequeues pins a release on a copy
// older than the stored CR: the pass requeues after RequeueNextPass without an
// error and keeps the finalizer, and the next pass releases it from a fresh
// read.
func TestReconcile_FinalizerReleaseConflictRequeues(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	glance := testGlance()
	glance.Finalizers = []string{glanceFinalizer}
	r := newGlanceTestReconciler(glance) // no MariaDB CRs
	g.Expect(r.Delete(ctx, glance)).To(Succeed())
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.ConflictFirstUpdate())
	req := glanceRequest

	res, err := r.Reconcile(ctx, req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
	var persisted glancev1alpha1.Glance
	g.Expect(r.Get(ctx, req.NamespacedName, &persisted)).To(Succeed())
	g.Expect(persisted.Finalizers).To(ContainElement(glanceFinalizer))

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
	g.Expect(metrics.Register()).To(Succeed())
	ctx := context.Background()
	glance := testGlance()
	glance.Name = "gone-drops-metrics"
	glance.Finalizers = []string{glanceFinalizer}
	t.Cleanup(func() { metrics.DeleteForGlance(glance.Name, glance.Namespace) })
	labels := map[string]string{"glance": glance.Name, "namespace": glance.Namespace, "result": "failed"}
	metrics.RecordDBSync(glance.Name, glance.Namespace, "failed", time.Second)
	g.Expect(findMetricByLabels(t, ctrlmetrics.Registry, "glance_operator_db_sync_total", labels)).NotTo(BeNil(), "the fixture series must exist to be dropped")

	r := newGlanceTestReconciler(glance) // no MariaDB CRs
	key := client.ObjectKeyFromObject(glance)
	r.healthProbeCache.Store(key, glance.UID, "http://glance-api", time.Minute)
	g.Expect(r.Delete(ctx, glance)).To(Succeed())
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.NotFoundOnUpdate())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(findMetricByLabels(t, ctrlmetrics.Registry, "glance_operator_db_sync_total", labels)).To(BeNil(),
		"the per-CR series must not outlive the CR they are labelled with")
	g.Expect(r.healthProbeCache.Has(key)).To(BeFalse(),
		"a CR recreated under the same name must not inherit the probe entry")
}

func TestSetReadyCondition_TrueOnlyWhenAllSubConditionsTrue(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()

	// Every sub-condition True → aggregate Ready True.
	for _, ct := range subConditionTypes {
		conditions.SetCondition(&glance.Status.Conditions, metav1.Condition{
			Type:               ct,
			ObservedGeneration: glance.Generation,
			Status:             metav1.ConditionTrue,
			Reason:             "OK",
		})
	}
	glanceSkeleton.SetReady(glance)
	ready := conditions.GetCondition(glance.Status.Conditions, "Ready")
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))

	glance.Generation++
	glanceSkeleton.SetReady(glance)
	g.Expect(conditions.GetCondition(glance.Status.Conditions, "Ready").Message).To(ContainSubstring("last observed generation"))
	glance.Generation--

	// Flip one sub-condition False → aggregate Ready flips False.
	conditions.SetCondition(&glance.Status.Conditions, metav1.Condition{
		Type:   "HPAReady",
		Status: metav1.ConditionFalse,
		Reason: "Degraded",
	})
	glanceSkeleton.SetReady(glance)
	ready = conditions.GetCondition(glance.Status.Conditions, "Ready")
	g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
}

// recordingFieldIndexer is a client.FieldIndexer that records the keys it was
// asked to register, so the registration helpers can be exercised without a
// running manager.
type recordingFieldIndexer struct {
	keys []string
}

func (r *recordingFieldIndexer) IndexField(_ context.Context, _ client.Object, field string, _ client.IndexerFunc) error {
	r.keys = append(r.keys, field)
	return nil
}

func TestGlanceSecretNameExtractor(t *testing.T) {
	g := NewGomegaWithT(t)

	// serviceUser + database Secret names, deduplicated.
	glance := testGlance()
	g.Expect(glanceSecretNameExtractor(glance)).To(ConsistOf("glance-service-user", "glance-db"))

	// The same Secret backing both references collapses to one entry.
	glance.Spec.Database.SecretRef.Name = "glance-service-user"
	g.Expect(glanceSecretNameExtractor(glance)).To(ConsistOf("glance-service-user"))

	// An empty database Secret name is skipped.
	glance.Spec.Database.SecretRef.Name = ""
	g.Expect(glanceSecretNameExtractor(glance)).To(ConsistOf("glance-service-user"))

	// The wrong object type yields nil rather than a panic.
	g.Expect(glanceSecretNameExtractor(&corev1.Secret{})).To(BeNil())
}

func TestGlanceBackendSecretNameExtractor(t *testing.T) {
	g := NewGomegaWithT(t)

	// Credentials Secret only.
	b := testGlanceBackend("store", "test-glance")
	g.Expect(glanceBackendSecretNameExtractor(b)).To(ConsistOf("store-s3-creds"))

	// A nil S3 block (bypassed admission) indexes nothing.
	b.Spec.S3 = nil
	g.Expect(glanceBackendSecretNameExtractor(b)).To(BeEmpty())

	// The wrong object type yields nil rather than a panic.
	g.Expect(glanceBackendSecretNameExtractor(&corev1.Secret{})).To(BeNil())
}

func TestGlanceBackendGlanceRefExtractor(t *testing.T) {
	g := NewGomegaWithT(t)

	b := testGlanceBackend("store", "test-glance")
	g.Expect(glanceBackendGlanceRefExtractor(b)).To(ConsistOf("test-glance"))

	// An empty glanceRef (bypassed admission) indexes nothing.
	b.Spec.GlanceRef.Name = ""
	g.Expect(glanceBackendGlanceRefExtractor(b)).To(BeNil())

	// The wrong object type yields nil rather than a panic.
	g.Expect(glanceBackendGlanceRefExtractor(&corev1.Secret{})).To(BeNil())
}

func TestRegisterGlanceIndexes_RegistersInputKeys(t *testing.T) {
	g := NewGomegaWithT(t)

	idx := &recordingFieldIndexer{}
	g.Expect(registerGlanceIndexes(context.Background(), idx)).To(Succeed())
	g.Expect(idx.keys).To(ConsistOf(GlanceSecretNameIndexKey, watch.PolicyConfigMapIndexKey))
}

func TestRegisterGlanceBackendIndexes_RegistersBothKeys(t *testing.T) {
	g := NewGomegaWithT(t)

	idx := &recordingFieldIndexer{}
	g.Expect(registerGlanceBackendIndexes(context.Background(), idx)).To(Succeed())
	g.Expect(idx.keys).To(ConsistOf(GlanceBackendGlanceRefIndexKey, GlanceBackendSecretNameIndexKey))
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

// terminatingRemoteGlance returns a Glance that names a target cluster and is
// being deleted, carrying the remote-children finalizer plus a foreign one so
// the CR survives the release and the test can read back which finalizers the
// pass dropped.
func terminatingRemoteGlance(t *testing.T) (*GlanceReconciler, *glancev1alpha1.Glance) {
	t.Helper()
	g := NewGomegaWithT(t)
	glance := testGlance()
	glance.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	glance.Finalizers = []string{commonmulticluster.RemoteChildrenFinalizer, "foreign.example.com/keep-alive"}
	deletedAt := metav1.NewTime(time.Now())
	glance.DeletionTimestamp = &deletedAt

	r := newGlanceTestReconciler(glance)
	var terminating glancev1alpha1.Glance
	g.Expect(r.Get(context.Background(), glanceRequest.NamespacedName, &terminating)).To(Succeed())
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
	r, terminating := terminatingRemoteGlance(t)

	deployment := ownedRemoteChild(t, terminating,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "test-glance", Namespace: "default"}})
	service := ownedRemoteChild(t, terminating,
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test-glance", Namespace: "default"}})
	cronJob := ownedRemoteChild(t, terminating,
		&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: "test-glance-db-purge", Namespace: "default"}})
	grant := ownedRemoteChild(t, terminating,
		&mariadbv1alpha1.Grant{ObjectMeta: metav1.ObjectMeta{Name: "test-glance", Namespace: "default"}})
	unlabelled := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cluster-ca", Namespace: "default"}}
	foreign := ownedRemoteChild(t,
		&glancev1alpha1.Glance{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "default"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other-backends", Namespace: "default"}})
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
		"another Glance's child must survive this one's teardown")

	updated := getGlance(t, r.Client, "test-glance")
	g.Expect(updated.Finalizers).To(ConsistOf("foreign.example.com/keep-alive"),
		"a completed sweep must release the remote-children finalizer and nothing else")
}

// TestReconcileDeleteRemoteChildren_NilChildrenAbandonsAndReleases covers the
// deregistered target cluster. Its children cannot be reached, so holding the
// finalizer would only strand the CR in Terminating; the objects left running
// are announced rather than silently dropped. Any attempt to sweep through the
// nil client would fault, which is what proves nothing was deleted.
func TestReconcileDeleteRemoteChildren_NilChildrenAbandonsAndReleases(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteGlance(t)

	_, err := r.reconcileDeleteRemoteChildren(context.Background(), nil, terminating)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).
		To(ContainElement(ContainSubstring("RemoteChildrenAbandoned")))
	g.Expect(getGlance(t, r.Client, "test-glance").Finalizers).NotTo(ContainElement(commonmulticluster.RemoteChildrenFinalizer),
		"an unreachable target cluster must not pin the CR forever")
}

// TestReconcileDeleteRemoteChildren_SweepFailureKeepsFinalizer is the guard
// against a CR that leaves etcd while its children keep running. A list the
// target cluster refuses says nothing about whether children exist, so the pass
// has to fail and sweep again on the next one.
func TestReconcileDeleteRemoteChildren_SweepFailureKeepsFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteGlance(t)

	child := ownedRemoteChild(t, terminating,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "test-glance", Namespace: "default"}})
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
	g.Expect(getGlance(t, r.Client, "test-glance").Finalizers).To(ContainElement(commonmulticluster.RemoteChildrenFinalizer),
		"a failed sweep must keep the finalizer so the next pass retries")
}

func TestGlanceDeletionPreservesForeignDatabase(t *testing.T) {
	for _, mode := range []string{"managed", "brownfield"} {
		t.Run(mode, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			glance := testGlance()
			if mode == "managed" {
				glance.Spec.Database.Host = ""
				glance.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: "db"}
			}
			glance.Finalizers = []string{glanceFinalizer}
			key := client.ObjectKeyFromObject(glance)
			foreign := &mariadbv1alpha1.Database{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, UID: "foreign"}}
			r := newGlanceTestReconciler(glance, foreign)
			g.Expect(r.Delete(ctx, glance)).To(Succeed())
			result, err := r.Reconcile(ctx, glanceRequest)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.IsZero()).To(BeTrue())
			g.Expect(r.Get(ctx, key, foreign)).To(Succeed())
			g.Expect(foreign.DeletionTimestamp.IsZero()).To(BeTrue())
			g.Expect(apierrors.IsNotFound(r.Get(ctx, key, glance))).To(BeTrue())
		})
	}
}
