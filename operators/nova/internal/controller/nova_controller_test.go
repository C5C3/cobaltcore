// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Unit tests for the Nova reconcile pipeline: the finalizer contract, the
// target-cluster gates, the teardown of both schemas and of the children a
// placed CR projected, and the Ready aggregation the sub-conditions feed.
package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	mcruntime "sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/database"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/nova/internal/metrics"
)

// getNova re-reads the Nova CR from the given client.
func getNova(t *testing.T, c client.Client, name string) *novav1alpha1.Nova {
	t.Helper()
	var nova novav1alpha1.Nova
	if err := c.Get(context.Background(), objectKey(name), &nova); err != nil {
		t.Fatalf("re-reading Nova %s: %v", name, err)
	}
	return &nova
}

// --- the finalizer contract -------------------------------------------------

// TestReconcile_InstallsFinalizersBeforeThePipeline pins the Nova wiring of the
// shared lifecycle: the Nova finalizer and, for a placed CR, the remote-children
// finalizer go on one per pass. Ordering, suspension, target holds, abandonment
// and the skipped status write of a repeated pass are covered in
// internal/common/lifecycle.
func TestReconcile_InstallsFinalizersBeforeThePipeline(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova() // no finalizer yet
	nova.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	r := newNovaTestReconciler(nova)

	for _, want := range [][]string{{novaFinalizer}, {novaFinalizer, commonmulticluster.RemoteChildrenFinalizer}} {
		g.Expect(r.Reconcile(context.Background(), novaRequest)).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
		g.Expect(getNova(t, r.Client, testNovaName).Finalizers).To(Equal(want))
	}
}

// TestReconcile_FailingSecretsStepShortCircuitsPipeline pins the short-circuit:
// the first step to return a non-zero result ends the pass, so no later step
// gets to write a condition that would read as progress. The status that pass
// persists still names the generation it describes: a client waiting for its
// spec change to be observed reads status.observedGeneration, and one left at
// an older generation would keep it waiting on a CR the operator has long since
// reported on.
func TestReconcile_FailingSecretsStepShortCircuitsPipeline(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()
	nova.Generation = 3
	nova.Finalizers = []string{novaFinalizer} // skip the finalizer-add requeue
	// The selected store is explicitly not Ready, so the Secrets step fails fast.
	r := newNovaTestReconciler(nova, notReadyClusterSecretStore(openBaoClusterStoreName))

	res, err := r.Reconcile(context.Background(), novaRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getNova(t, r.Client, testNovaName)
	secretsReady := novaCondition(got, "SecretsReady")
	g.Expect(secretsReady).NotTo(BeNil())
	g.Expect(secretsReady.Status).To(Equal(metav1.ConditionFalse))
	// No later step ran: neither the compute contract nor the database step ever
	// reported.
	g.Expect(novaCondition(got, conditionTypeComputeConfigReady)).To(BeNil())
	g.Expect(novaCondition(got, "DatabaseReady")).To(BeNil())
	g.Expect(got.Status.ObservedGeneration).To(Equal(int64(3)),
		"the persisted status must be stamped with the generation this pass reconciled")
}

// TestReconcile_EndpointCAWaitRunsLaterSteps pins that a remote contract
// waiting for its endpoint CA bundle holds nothing else up: the contract is an
// output only a compute on another cluster reads, so the Database step behind
// it still runs in the same pass.
func TestReconcile_EndpointCAWaitRunsLaterSteps(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := endpointCANova()
	nova.Finalizers = []string{novaFinalizer} // skip the finalizer-add requeue
	nova.Spec.Messaging.ClusterRef = nil
	nova.Spec.Messaging.SecretRef = &commonv1.SecretRefSpec{Name: "external-bus"}
	r := newNovaTestReconciler(nova, readyClusterSecretStore(openBaoClusterStoreName),
		novaAPIDBSecret(), novaCellDBSecret(), novaServiceUserSecret("svc-pw"), novaSharedSecret("shared"),
		novaMessagingCASecret(), brownfieldBusSecret("external-bus", testComputeTransportURL),
		remoteTransportSecret(testRemoteTransportURL))

	_, err := r.Reconcile(context.Background(), novaRequest)

	g.Expect(err).NotTo(HaveOccurred())
	got := getNova(t, r.Client, testNovaName)
	computeConfig := novaCondition(got, conditionTypeComputeConfigReady)
	g.Expect(computeConfig).NotTo(BeNil())
	g.Expect(computeConfig.Reason).To(Equal("WaitingForRemoteEndpointCA"))
	g.Expect(novaCondition(got, "DatabaseReady")).NotTo(BeNil(), "the step behind ComputeConfig ran")
}

// --- target-cluster gates ---------------------------------------------------

// unresolvableResolver is a ClusterResolver that never knows any cluster. It
// returns the upstream sentinel so the test asserts the message an operator
// actually reads on the CR, not a locally invented string.
type unresolvableResolver struct{}

func (unresolvableResolver) GetCluster(_ context.Context, _ mcruntime.ClusterName) (cluster.Cluster, error) {
	return nil, mcruntime.ErrClusterNotFound
}

// TestReconcile_TargetClusterUnavailableGatesBeforeFinalizer pins the failure
// surface of an unresolvable spec.targetClusterRef: the CR reports
// SecretsReady=False with the shared reason, the pass requeues instead of
// erroring, and the CR is left without a finalizer.
func TestReconcile_TargetClusterUnavailableGatesBeforeFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()
	nova.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newNovaTestReconciler(nova)
	r.Resolver = unresolvableResolver{}

	ctx := context.Background()
	res, err := r.Reconcile(ctx, novaRequest)

	g.Expect(err).NotTo(HaveOccurred(),
		"an unregistered target cluster is a wait, not a reconcile failure")
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getNova(t, r.Client, testNovaName)
	cond := novaCondition(got, "SecretsReady")
	g.Expect(cond).NotTo(BeNil(), "the first gate condition must carry the failure")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))

	g.Expect(got.Finalizers).To(BeEmpty(),
		"a CR whose target never resolves must not be pinned by a finalizer")
}

// --- reconcileDelete --------------------------------------------------------

// cell0ResourceName is the object name the cell0 Database and Grant carry: an
// additional schema of the cell block is named after its block instance and its
// SQL schema, so it never collides with the cell schema's own CRs.
func cell0ResourceName(nova *novav1alpha1.Nova) string {
	return database.AdditionalResourceName(nova.Name, cell0Schema(nova))
}

// novaDatabaseCRs returns the eight MariaDB CRs one Nova owns, each as a
// constructor so a test can seed exactly one of them: the Database, User and
// Grant of the nova_api block, the same three of the cell block, and the
// Database and Grant of cell0, which shares the cell block's User. Each carries
// the controller reference provisioning sets, which the teardown requires.
func novaDatabaseCRs(nova *novav1alpha1.Nova) map[string]func() client.Object {
	apiName := apiInstanceName(nova)
	cellName := nova.Name
	cell0Name := cell0ResourceName(nova)
	owner := *metav1.NewControllerRef(nova, novav1alpha1.GroupVersion.WithKind("Nova"))

	named := func(obj client.Object, name string) func() client.Object {
		return func() client.Object {
			obj.SetName(name)
			obj.SetNamespace(nova.Namespace)
			obj.SetOwnerReferences([]metav1.OwnerReference{owner})
			return obj
		}
	}
	return map[string]func() client.Object{
		"api Database":   named(&mariadbv1alpha1.Database{}, apiName),
		"api User":       named(&mariadbv1alpha1.User{}, apiName),
		"api Grant":      named(&mariadbv1alpha1.Grant{}, apiName),
		"cell Database":  named(&mariadbv1alpha1.Database{}, cellName),
		"cell User":      named(&mariadbv1alpha1.User{}, cellName),
		"cell Grant":     named(&mariadbv1alpha1.Grant{}, cellName),
		"cell0 Database": named(&mariadbv1alpha1.Database{}, cell0Name),
		"cell0 Grant":    named(&mariadbv1alpha1.Grant{}, cell0Name),
	}
}

// TestReconcileDelete_LiveResourcesRetainFinalizer walks every MariaDB CR a Nova
// owns one at a time. Each of them alone has to hold the CR for another pass,
// which is what proves both schema keys are probed: cell0 in particular is an
// additional schema of the cell block rather than a key of its own, so a
// teardown that only probed the two block names would drop its Database and
// Grant on the floor.
func TestReconcileDelete_LiveResourcesRetainFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	g.Expect(cell0ResourceName(validNova())).To(Equal("nova-nova-cell0"),
		"the cell0 CRs are named after the cell instance and the cell0 schema")

	for label, ctor := range novaDatabaseCRs(validNova()) {
		t.Run(label, func(t *testing.T) {
			g := NewGomegaWithT(t)
			nova := validNova()
			nova.Finalizers = []string{novaFinalizer}
			r := newNovaTestReconciler(nova, ctor())

			// Move the Nova into the deleting state.
			g.Expect(r.Delete(context.Background(), nova)).To(Succeed())

			res, err := r.Reconcile(context.Background(), novaRequest)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
			g.Expect(getNova(t, r.Client, testNovaName).Finalizers).To(ContainElement(novaFinalizer),
				"the finalizer is retained one pass while a live MariaDB resource remains")
			g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).
				To(ContainElement(ContainSubstring("FinalizingDatabase")))
		})
	}
}

// TestReconcileDelete_DeletesTheManagedSchemas is the other side of the
// teardown: every CR of a managed block, cell0 included, is issued a Delete in
// the one pass that observes them live. A brownfield block (spec.*.host, no
// clusterRef) never had MariaDB CRs created for it and its mode is immutable, so
// the CRs carrying its names belong to someone else: they survive, and with no
// managed block left nothing holds the finalizer.
func TestReconcileDelete_DeletesTheManagedSchemas(t *testing.T) {
	brownfield := func(db *commonv1.DatabaseSpec) { db.ClusterRef, db.Host = nil, "mariadb.example.com" }
	for name, tc := range map[string]struct {
		mutate  func(*novav1alpha1.Nova)
		managed []string // label prefixes of the novaDatabaseCRs the teardown deletes
	}{
		"both blocks managed":       {mutate: func(*novav1alpha1.Nova) {}, managed: []string{"api", "cell"}},
		"the cell block brownfield": {mutate: func(n *novav1alpha1.Nova) { brownfield(&n.Spec.Database) }, managed: []string{"api"}},
		"both blocks brownfield": {mutate: func(n *novav1alpha1.Nova) {
			brownfield(&n.Spec.APIDatabase)
			brownfield(&n.Spec.Database)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			nova := validNova()
			tc.mutate(nova)
			nova.Finalizers = []string{novaFinalizer}
			objs := []client.Object{nova}
			for _, ctor := range novaDatabaseCRs(nova) {
				objs = append(objs, ctor())
			}
			r := newNovaTestReconciler(objs...)
			g.Expect(r.Delete(ctx, nova)).To(Succeed())

			res, err := r.Reconcile(ctx, novaRequest)

			g.Expect(err).NotTo(HaveOccurred())
			for label, ctor := range novaDatabaseCRs(nova) {
				obj := ctor()
				deleted := slices.ContainsFunc(tc.managed, func(block string) bool { return strings.HasPrefix(label, block) })
				g.Expect(apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(obj), obj))).To(Equal(deleted), label)
			}
			if len(tc.managed) == 0 {
				g.Expect(res.IsZero()).To(BeTrue())
				g.Expect(apierrors.IsNotFound(r.Get(ctx, novaRequest.NamespacedName, nova))).To(BeTrue())
			} else {
				g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
			}
		})
	}
}

// TestReconcile_ForgetsAGoneNova pins that every way a Nova leaves etcd drops
// its per-CR metric series and its health-probe entry, so a Nova recreated under
// the same name inherits neither: the finalizer release, a release that finds the
// CR already gone, a release behind an abandoned target, whose MariaDB CRs are
// announced rather than deleted, and a finalizer removed by hand, which only the
// pass finding the CR gone sees.
func TestReconcile_ForgetsAGoneNova(t *testing.T) {
	NewGomegaWithT(t).Expect(metrics.Register()).To(Succeed())
	type pass func(context.Context, *NovaReconciler, *novav1alpha1.Nova) (ctrl.Result, error)
	reconcile := func(ctx context.Context, r *NovaReconciler, nova *novav1alpha1.Nova) (ctrl.Result, error) {
		return r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(nova)})
	}
	for name, tc := range map[string]struct {
		run   pass
		event string
	}{
		"the finalizer is released": {run: reconcile, event: "DatabaseFinalized"},
		"the release finds the CR gone": {run: func(ctx context.Context, r *NovaReconciler, nova *novav1alpha1.Nova) (ctrl.Result, error) {
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.NotFoundOnUpdate())
			return reconcile(ctx, r, nova)
		}},
		"the target is abandoned": {run: func(ctx context.Context, r *NovaReconciler, nova *novav1alpha1.Nova) (ctrl.Result, error) {
			return r.reconcileDelete(ctx, nil, nova)
		}, event: "RemoteChildrenAbandoned"},
		"the finalizer was removed by hand": {run: func(ctx context.Context, r *NovaReconciler, nova *novav1alpha1.Nova) (ctrl.Result, error) {
			nova.Finalizers = nil
			if err := r.Update(ctx, nova); err != nil {
				return ctrl.Result{}, err
			}
			return reconcile(ctx, r, nova)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ctx := context.Background()
			nova := validNova()
			nova.Name = "forgotten"
			nova.Finalizers = []string{novaFinalizer}
			t.Cleanup(func() { metrics.DeleteForNova(nova.Name, nova.Namespace) })
			metrics.RecordDBArchive(nova.Name, nova.Namespace, "failed", time.Second)
			g.Expect(dbArchiveCount(t, nova, "failed")).To(Equal(1.0), "the fixture series must exist to be dropped")
			r := newNovaTestReconciler(nova) // no MariaDB CRs
			key := client.ObjectKeyFromObject(nova)
			r.healthProbeCache.Store(key, nova.UID, "http://nova-api", time.Minute)
			g.Expect(r.Delete(ctx, nova)).To(Succeed())
			g.Expect(r.Get(ctx, key, nova)).To(Succeed())

			g.Expect(tc.run(ctx, r, nova)).To(BeZero())
			g.Expect(dbArchiveCount(t, nova, "failed")).To(BeZero())
			g.Expect(r.healthProbeCache.Has(key)).To(BeFalse())
			if tc.event != "" {
				g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(ContainElement(ContainSubstring(tc.event)))
			}
		})
	}
}

// TestReconcile_FinalizerReleaseConflictRequeues pins a release on a copy
// older than the stored CR: the pass requeues after RequeueNextPass without an
// error and keeps the finalizer, and the next pass releases it from a fresh
// read.
func TestReconcile_FinalizerReleaseConflictRequeues(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	nova := validNova()
	nova.Finalizers = []string{novaFinalizer}
	r := newNovaTestReconciler(nova) // no MariaDB CRs
	g.Expect(r.Delete(ctx, nova)).To(Succeed())
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.ConflictFirstUpdate())
	req := ctrl.Request{NamespacedName: objectKey(nova.Name)}

	res, err := r.Reconcile(ctx, req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
	var persisted novav1alpha1.Nova
	g.Expect(r.Get(ctx, req.NamespacedName, &persisted)).To(Succeed())
	g.Expect(persisted.Finalizers).To(ContainElement(novaFinalizer))

	_, err = r.Reconcile(ctx, req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(r.Get(ctx, req.NamespacedName, &persisted))).To(BeTrue())
}

// TestReconcileDelete_WithoutTheFinalizerIsANoOp guards the entry condition: a CR
// this operator never claimed must not have its database CRs deleted out from
// under whoever does own them.
func TestReconcileDelete_WithoutTheFinalizerIsANoOp(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova() // no finalizer
	mdb := &mariadbv1alpha1.Database{}
	mdb.Name = testNovaName
	mdb.Namespace = testNamespace
	r := newNovaTestReconciler(nova, mdb)

	ctx := context.Background()
	res, err := r.reconcileDelete(ctx, r.Client, nova)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(r.Get(ctx, objectKey(testNovaName), &mariadbv1alpha1.Database{})).To(Succeed(),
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

// terminatingRemoteNova returns a Nova that names a target cluster and is being
// deleted, carrying the remote-children finalizer plus a foreign one so the CR
// survives the release and the test can read back which finalizers the pass
// dropped.
func terminatingRemoteNova(t *testing.T) (*NovaReconciler, *novav1alpha1.Nova) {
	t.Helper()
	g := NewGomegaWithT(t)
	nova := validNova()
	nova.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	nova.Finalizers = []string{commonmulticluster.RemoteChildrenFinalizer, "foreign.example.com/keep-alive"}
	deletedAt := metav1.NewTime(time.Now())
	nova.DeletionTimestamp = &deletedAt

	r := newNovaTestReconciler(nova)
	var terminating novav1alpha1.Nova
	g.Expect(r.Get(context.Background(), novaRequest.NamespacedName, &terminating)).To(Succeed())
	return r, &terminating
}

// TestReconcileDeleteRemoteChildren_SweepsEveryLabelledChild is the whole point
// of the finalizer: no garbage collection cascade crosses the cluster boundary,
// so the objects this CR projected have to be deleted by name from here, across
// every API group they live in. One child per kind in NovaRemoteChildKinds is
// seeded, the HPA, the VPA and the three routes included, because a kind dropped from
// that list leaves its objects running on the target with nothing to report
// it; a kind added to the list without a child here fails the kind check. What
// the sweep leaves standing matters as much: a target cluster carries other
// people's objects, and an object nobody claimed or another CR claimed is not
// ours to remove.
func TestReconcileDeleteRemoteChildren_SweepsEveryLabelledChild(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteNova(t)

	owned := func(child client.Object, name string) client.Object {
		child.SetName(name)
		child.SetNamespace(testNamespace)
		return ownedRemoteChild(t, terminating, child)
	}
	projected := []client.Object{
		owned(&appsv1.Deployment{}, testNovaName+"-conductor"),
		owned(&corev1.Service{}, testNovaName),
		owned(&corev1.ConfigMap{}, testNovaName+"-config-abc123"),
		owned(&corev1.Secret{}, testNovaName+"-transport-url"),
		owned(&batchv1.Job{}, testNovaName+"-db-sync"),
		owned(&batchv1.CronJob{}, testNovaName+"-db-archive"),
		owned(&policyv1.PodDisruptionBudget{}, testNovaName),
		owned(&autoscalingv2.HorizontalPodAutoscaler{}, testNovaName),
		owned(&vpav1.VerticalPodAutoscaler{}, testNovaName+"-conductor"),
		owned(&networkingv1.NetworkPolicy{}, testNovaName),
		// The API, the metadata API and the console proxy each carry a route.
		owned(&gatewayv1.HTTPRoute{}, testNovaName),
		owned(&gatewayv1.HTTPRoute{}, testNovaName+"-metadata"),
		owned(&gatewayv1.HTTPRoute{}, testNovaName+"-console"),
		owned(&mariadbv1alpha1.Database{}, testNovaName),
		owned(&mariadbv1alpha1.User{}, testNovaName),
		owned(&mariadbv1alpha1.Grant{}, testNovaName),
	}
	var seededKinds []schema.GroupVersionKind
	for _, child := range projected {
		gvk, err := apiutil.GVKForObject(child, testScheme())
		g.Expect(err).NotTo(HaveOccurred())
		if !slices.Contains(seededKinds, gvk) {
			seededKinds = append(seededKinds, gvk)
		}
	}
	g.Expect(seededKinds).To(ConsistOf(NovaRemoteChildKinds),
		"every kind the sweep covers needs a child here, or the list grew untested")

	unlabelled := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cluster-ca", Namespace: testNamespace}}
	foreign := ownedRemoteChild(t,
		&novav1alpha1.Nova{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: testNamespace}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other-compute-config", Namespace: testNamespace}})
	target := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(append([]client.Object{unlabelled, foreign}, projected...)...).Build()

	ctx := context.Background()
	_, err := r.reconcileDeleteRemoteChildren(ctx, commonmulticluster.Remote(target), terminating)

	g.Expect(err).NotTo(HaveOccurred())

	for _, child := range projected {
		err := target.Get(ctx, client.ObjectKeyFromObject(child), child.DeepCopyObject().(client.Object))
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%T %s must be swept", child, child.GetName())
	}
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(unlabelled), &corev1.ConfigMap{})).To(Succeed(),
		"an object nobody claimed is nobody's child")
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(foreign), &corev1.Secret{})).To(Succeed(),
		"another Nova's child must survive this one's teardown")

	g.Expect(getNova(t, r.Client, testNovaName).Finalizers).To(ConsistOf("foreign.example.com/keep-alive"),
		"a completed sweep must release the remote-children finalizer and nothing else")
}

// TestReconcileDeleteRemoteChildren_NilChildrenAbandonsAndReleases covers the
// deregistered target cluster. Its children cannot be reached, so holding the
// finalizer would only strand the CR in Terminating; the objects left running are
// announced rather than silently dropped. Any attempt to sweep through the nil
// client would fault, which is what proves nothing was deleted.
func TestReconcileDeleteRemoteChildren_NilChildrenAbandonsAndReleases(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteNova(t)

	_, err := r.reconcileDeleteRemoteChildren(context.Background(), nil, terminating)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).
		To(ContainElement(ContainSubstring("RemoteChildrenAbandoned")))
	g.Expect(getNova(t, r.Client, testNovaName).Finalizers).
		NotTo(ContainElement(commonmulticluster.RemoteChildrenFinalizer),
			"an unreachable target cluster must not pin the CR forever")
}

// TestReconcileDeleteRemoteChildren_SweepFailureKeepsFinalizer is the guard
// against a CR that leaves etcd while its children keep running. A list the
// target cluster refuses says nothing about whether children exist, so the pass
// has to fail and sweep again on the next one: released here, the finalizer
// would let the CR go while its conductor and scheduler keep running on the
// target with nothing left to delete them.
func TestReconcileDeleteRemoteChildren_SweepFailureKeepsFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteNova(t)

	child := ownedRemoteChild(t, terminating,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: testNovaName + "-conductor", Namespace: testNamespace}})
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
	g.Expect(getNova(t, r.Client, testNovaName).Finalizers).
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

// Nova indexes one field: the Secret-name union its Secret watch resolves
// through. A helper that registered nothing would leave that mapper listing
// every Nova in the namespace on every Secret event.
func TestRegisterNovaIndexes_RegistersOne(t *testing.T) {
	g := NewGomegaWithT(t)

	idx := &recordingFieldIndexer{}
	g.Expect(registerNovaIndexes(context.Background(), idx)).To(Succeed())

	g.Expect(idx.keys).To(ConsistOf(NovaSecretNameIndexKey))
}

// TestSubConditionTypes_PinsTheAggregatedVocabulary keeps the Ready contract
// deliberate: every entry is a condition some sub-reconciler sets, and
// ExtraConfigHealthy stays out because a user-owned overlay must not depool an
// API that serves.
func TestSubConditionTypes_PinsTheAggregatedVocabulary(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(subConditionTypes).To(ConsistOf(
		"SecretsReady",
		"ComputeConfigReady",
		"DatabaseReady",
		"ConductorReady",
		"SchedulerReady",
		"MetadataReady",
		"ConsoleProxyReady",
		"DeploymentReady",
		"DBArchiveReady",
		"NovaAPIReady",
		"HPAReady",
		"VPAReady",
		"NetworkPolicyReady",
		"HTTPRouteReady",
		"MetadataHTTPRouteReady",
		"ConsoleHTTPRouteReady",
	))
	g.Expect(subConditionTypes).NotTo(ContainElement("ExtraConfigHealthy"),
		"the extraConfig overlay is informational and must not gate Ready")
}

func TestSetReadyCondition_TrueOnlyWhenAllSubConditionsTrue(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()

	// Every sub-condition True -> aggregate Ready True.
	for _, ct := range subConditionTypes {
		conditions.SetCondition(&nova.Status.Conditions, metav1.Condition{
			Type:               ct,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: nova.Generation,
			Reason:             "OK",
		})
	}
	setReadyCondition(nova)
	ready := conditions.GetCondition(nova.Status.Conditions, "Ready")
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))

	// A spec edit the sub-reconcilers have not observed yet -> Ready False: a
	// True left over from the previous generation is no evidence for this one.
	nova.Generation++
	setReadyCondition(nova)
	ready = conditions.GetCondition(nova.Status.Conditions, "Ready")
	g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(ready.Message).To(ContainSubstring("last observed generation"))
	nova.Generation--

	// Flip one sub-condition False -> aggregate Ready flips False.
	conditions.SetCondition(&nova.Status.Conditions, metav1.Condition{
		Type:   "ConsoleProxyReady",
		Status: metav1.ConditionFalse,
		Reason: "Degraded",
	})
	setReadyCondition(nova)
	ready = conditions.GetCondition(nova.Status.Conditions, "Ready")
	g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
}

// --- the broker port the pipeline hands the network policy ------------------

// networkPolicyMember returns the NetworkPolicy member of the parallel group.
func networkPolicyMember(t *testing.T, subs []commonreconcile.ParallelStep[*novav1alpha1.Nova],
) commonreconcile.ParallelStep[*novav1alpha1.Nova] {
	t.Helper()
	for _, sub := range subs {
		if sub.Name == "NetworkPolicy" {
			return sub
		}
	}
	t.Fatal("the parallel group carries no NetworkPolicy member")
	return commonreconcile.ParallelStep[*novav1alpha1.Nova]{}
}

// TestParallelSteps_NetworkPolicyOpensTheBrokerPort is the end of the thread the
// messaging step starts. No selector reaches the broker, so the port it
// resolved is the only thing the bus rule is built from: a member that lost it
// on the way would render a policy without that rule, and the scheduler, the
// conductor and the API would lose the bus every compute node listens on. The
// port differs from the fixture's 5672 so a default standing in for the
// resolved one does not pass.
func TestParallelSteps_NetworkPolicyOpensTheBrokerPort(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := hardenedNova()
	r := newNetworkPolicyTestReconciler(nova)

	member := networkPolicyMember(t, r.parallelSteps(r.Client, &pipelineState{egressPort: 5671}))

	res, err := member.Fn(context.Background(), nova)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	var np networkingv1.NetworkPolicy
	g.Expect(r.Get(context.Background(), objectKey(testNovaName), &np)).To(Succeed())
	g.Expect(egressPorts(&np)).To(ContainElement(5671),
		"the broker port the messaging step resolved must open the bus rule")
}
