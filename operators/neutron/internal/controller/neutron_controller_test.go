// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Unit tests for the Neutron reconcile entry point, the finalizer-gated
// deletion path, the remote-children sweep, and the field-index plumbing.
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
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	mctestutil "github.com/c5c3/cobaltcore/internal/common/testutil/multicluster"
	"github.com/c5c3/cobaltcore/internal/common/testutil/simulators"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	neutronmetrics "github.com/c5c3/cobaltcore/operators/neutron/internal/metrics"
)

// --- field indexes ---------------------------------------------------------

func TestNeutronSecretNameExtractor(t *testing.T) {
	withMessagingSecret := func(name string) client.Object {
		neutron := validNeutron()
		neutron.Spec.Messaging.ClusterRef = nil
		neutron.Spec.Messaging.SecretRef = &commonv1.SecretRefSpec{Name: name, Key: "transport_url"}
		return neutron
	}

	tests := []struct {
		name  string
		obj   client.Object
		want  []string
		empty bool
	}{
		{
			name: "the two mandatory references are indexed",
			obj:  validNeutron(),
			want: []string{"neutron-db", "neutron-service-user"},
		},
		{
			name: "a brownfield transport URL Secret is indexed too",
			obj:  withMessagingSecret("neutron-transport"),
			want: []string{"neutron-db", "neutron-service-user", "neutron-transport"},
		},
		{
			name: "the Nova notifier Secret is indexed while spec.nova is set",
			obj: func() client.Object {
				neutron := validNeutron()
				neutron.Spec.Nova = novaNotifierSpec()
				return neutron
			}(),
			want: []string{"neutron-db", "neutron-service-user", testNovaNotifierSecretName},
		},
		{
			name: "one Secret serving two references is indexed once",
			obj:  withMessagingSecret("neutron-db"),
			want: []string{"neutron-db", "neutron-service-user"},
		},
		{
			name: "an empty reference is skipped",
			obj: func() client.Object {
				neutron := validNeutron()
				neutron.Spec.ServiceUser.SecretRef.Name = ""
				return neutron
			}(),
			want: []string{"neutron-db"},
		},
		{
			name:  "a wrong-type object indexes under nothing",
			obj:   readyOVNCentral(testOVNCentralName, testNamespace, testNorthboundAddress, testSouthboundAddress, "ovn-client"),
			empty: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			got := neutronSecretNameExtractor(tc.obj)
			if tc.empty {
				g.Expect(got).To(BeEmpty())
				return
			}
			g.Expect(got).To(Equal(tc.want))
		})
	}
}

func TestNeutronOVNCentralRefExtractor(t *testing.T) {
	tests := []struct {
		name  string
		obj   client.Object
		want  []string
		empty bool
	}{
		{
			name: "an explicit namespace is indexed as given",
			obj:  validNeutron(),
			want: []string{testNamespace + "/" + testOVNCentralName},
		},
		{
			name: "an omitted namespace falls back to the CR's own",
			obj: func() client.Object {
				neutron := validNeutron()
				neutron.Namespace = "tenant"
				neutron.Spec.OVN.CentralRef.Namespace = ""
				return neutron
			}(),
			want: []string{"tenant/" + testOVNCentralName},
		},
		{
			name: "a reference without a name indexes under nothing",
			obj: func() client.Object {
				neutron := validNeutron()
				neutron.Spec.OVN.CentralRef.Name = ""
				return neutron
			}(),
			empty: true,
		},
		{
			name:  "a wrong-type object indexes under nothing",
			obj:   readyOVNCentral(testOVNCentralName, testNamespace, testNorthboundAddress, testSouthboundAddress, "ovn-client"),
			empty: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			got := neutronOVNCentralRefExtractor(tc.obj)
			if tc.empty {
				g.Expect(got).To(BeEmpty())
				return
			}
			g.Expect(got).To(Equal(tc.want))
		})
	}
}

// TestSecretNameIndexResolvesNeutron covers the index as the watch mapper will
// use it: a Secret name resolves to the referencing CR through the field
// selector rather than an unfiltered namespace List.
func TestSecretNameIndexResolvesNeutron(t *testing.T) {
	g := NewGomegaWithT(t)
	other := validNeutron()
	other.Name = "other-neutron"
	other.Spec.Database.SecretRef = commonv1.SecretRefSpec{Name: "other-db"}
	other.Spec.ServiceUser.SecretRef = commonv1.SecretRefSpec{Name: "other-service-user"}
	c := neutronFakeClientBuilder(validNeutron(), other).Build()

	var list neutronv1alpha1.NeutronList
	g.Expect(c.List(context.Background(), &list,
		client.InNamespace(testNamespace),
		client.MatchingFields{NeutronSecretNameIndexKey: "neutron-db"})).To(Succeed())

	g.Expect(list.Items).To(HaveLen(1))
	g.Expect(list.Items[0].Name).To(Equal(testNeutronName))
}

// TestOVNCentralRefIndexResolvesNeutronAcrossNamespaces pins the index the
// OVNCentral watch reads: the OVN control plane commonly lives in another
// namespace than the Neutron driving it, so the lookup is cluster-wide and keyed
// on the qualified reference rather than the bare name.
func TestOVNCentralRefIndexResolvesNeutronAcrossNamespaces(t *testing.T) {
	g := NewGomegaWithT(t)
	remote := validNeutron()
	remote.Namespace = "tenant"
	remote.Spec.OVN.CentralRef = neutronv1alpha1.OVNCentralRef{Name: testOVNCentralName, Namespace: "ovn-system"}
	// A same-named central in the Neutron's own namespace must not match: only
	// the qualified value does.
	local := validNeutron()
	local.Name = "local-neutron"
	c := neutronFakeClientBuilder(remote, local).Build()

	var list neutronv1alpha1.NeutronList
	g.Expect(c.List(context.Background(), &list,
		client.MatchingFields{NeutronOVNCentralRefIndexKey: "ovn-system/" + testOVNCentralName})).To(Succeed())

	g.Expect(list.Items).To(HaveLen(1))
	g.Expect(list.Items[0].Namespace).To(Equal("tenant"))
}

// --- the reconcile entry point ---------------------------------------------

func TestReconcile_AddsFinalizerOnFirstPass(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron() // no finalizer yet
	r := newNeutronTestReconciler(neutron)

	res, err := r.Reconcile(context.Background(), neutronRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}),
		"the finalizer add requeues so the next pass sees it persisted")
	g.Expect(getNeutron(t, r.Client).Finalizers).To(ContainElement(neutronFinalizer))
}

// TestReconcile_FailingSecretsStepShortCircuitsPipeline pins the pipeline's
// short-circuit: the first step to report a non-zero result ends the pass, so no
// later step can render or project against credentials that are not there.
func TestReconcile_FailingSecretsStepShortCircuitsPipeline(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	neutron.Finalizers = []string{neutronFinalizer} // skip the finalizer-add requeue
	// The selected store is explicitly not Ready, so the Secrets step fails fast.
	r := newNeutronTestReconciler(neutron, notReadyClusterSecretStore(openBaoClusterStoreName))

	ctx := context.Background()
	res, err := r.Reconcile(ctx, neutronRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getNeutron(t, r.Client)
	cond := neutronCondition(got, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	// A later step must not have run: the OVN endpoint step sets its condition on
	// every path it takes, so its absence is what proves the chain stopped.
	g.Expect(neutronCondition(got, conditionTypeOVNEndpointsReady)).To(BeNil())
	g.Expect(got.Status.ObservedGeneration).To(Equal(int64(1)))

	var deployments appsv1.DeploymentList
	g.Expect(r.List(ctx, &deployments)).To(Succeed())
	g.Expect(deployments.Items).To(BeEmpty(), "no workload is projected behind a failed credential gate")
}

// TestReconcile_TargetClusterUnavailableGatesBeforeFinalizer pins the failure
// surface of an unresolvable spec.targetClusterRef: the CR reports
// SecretsReady=False with the shared reason, the pass requeues instead of
// erroring, and the CR is left with neither a finalizer nor a single child
// object, because the resolution runs ahead of the finalizer-add.
func TestReconcile_TargetClusterUnavailableGatesBeforeFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	neutron.Finalizers = nil
	neutron.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newNeutronTestReconciler(neutron)
	r.Resolver = unresolvableResolver{}

	ctx := context.Background()
	res, err := r.Reconcile(ctx, neutronRequest)

	g.Expect(err).NotTo(HaveOccurred(),
		"an unregistered target cluster is a wait, not a reconcile failure")
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getNeutron(t, r.Client)
	cond := neutronCondition(got, "SecretsReady")
	g.Expect(cond).NotTo(BeNil(), "the first gate condition must carry the failure")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))

	g.Expect(got.Finalizers).To(BeEmpty(),
		"a CR whose target never resolves must not be pinned by a finalizer")

	// Nothing was projected: the pass returned before any sub-reconciler could
	// write, and the management cluster is the only one a failing resolver could
	// have handed back.
	var deployments appsv1.DeploymentList
	g.Expect(r.List(ctx, &deployments)).To(Succeed())
	g.Expect(deployments.Items).To(BeEmpty())
	var secrets corev1.SecretList
	g.Expect(r.List(ctx, &secrets)).To(Succeed())
	g.Expect(secrets.Items).To(BeEmpty())
	var configMaps corev1.ConfigMapList
	g.Expect(r.List(ctx, &configMaps)).To(Succeed())
	g.Expect(configMaps.Items).To(BeEmpty())
}

// TestReconcile_SuspendedCRTouchesNothing pins where the suspend gate sits:
// after the deletion branch and before the target-cluster resolution. A
// suspended CR naming an unregistered cluster therefore reports Suspended=True
// and nothing else: no TargetClusterUnavailable, no finalizer, no child object,
// no Ready, and its last status.observedGeneration. It is not requeued.
func TestReconcile_SuspendedCRTouchesNothing(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	neutron.Finalizers = nil
	neutron.Generation = 2
	neutron.Status.ObservedGeneration = 1
	neutron.Spec.Suspend = true
	neutron.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newNeutronTestReconciler(neutron)
	r.Resolver = unresolvableResolver{}

	ctx := context.Background()
	res, err := r.Reconcile(ctx, neutronRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}), "a suspended CR is not requeued")

	got := getNeutron(t, r.Client)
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

	var deployments appsv1.DeploymentList
	g.Expect(r.List(ctx, &deployments)).To(Succeed())
	g.Expect(deployments.Items).To(BeEmpty())
	var secrets corev1.SecretList
	g.Expect(r.List(ctx, &secrets)).To(Succeed())
	g.Expect(secrets.Items).To(BeEmpty())
	var configMaps corev1.ConfigMapList
	g.Expect(r.List(ctx, &configMaps)).To(Succeed())
	g.Expect(configMaps.Items).To(BeEmpty())
	var jobs batchv1.JobList
	g.Expect(r.List(ctx, &jobs)).To(Succeed())
	g.Expect(jobs.Items).To(BeEmpty())
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(ConsistOf(
		ContainSubstring(commonreconcile.ReasonReconciliationSuspended)))
}

// TestReconcile_TerminatingCR_UnresolvableTargetReleasesFinalizer is the guard
// against a CR that can never be deleted. Deregistering a target cluster is a
// documented operation, and a CR that already provisioned on it carries the
// finalizer by then. While the resolution ran ahead of the deletion branch, every
// pass short-circuited on "cluster not found" before reconcileDelete, the
// finalizer was never released, and the CR, with its namespace, stayed
// Terminating until someone stripped it by hand.
func TestReconcile_TerminatingCR_UnresolvableTargetReleasesFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	// The window this process has to sit out starts on its own first failure to
	// resolve, so it has to be compressed for the second pass to reach past it.
	abandonAfter := commonmulticluster.AbandonAfter
	t.Cleanup(func() { commonmulticluster.AbandonAfter = abandonAfter })
	commonmulticluster.AbandonAfter = time.Millisecond

	neutron := validNeutron()
	neutron.Finalizers = []string{neutronFinalizer}
	neutron.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "deregistered"}
	// Terminating for far longer than the window, which by itself must not be
	// enough: a CR blocked in cleanup for minutes is ordinary, and giving up on it
	// the moment the operator comes back would strand its children.
	deletedAt := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	neutron.DeletionTimestamp = &deletedAt
	r := newNeutronTestReconciler(neutron)
	r.Resolver = unresolvableResolver{}

	res, err := r.Reconcile(context.Background(), neutronRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling),
		"the first pass this process fails to resolve on starts the window, it does not end it")
	g.Expect(getNeutron(t, r.Client).Finalizers).To(ContainElement(neutronFinalizer))
	time.Sleep(10 * commonmulticluster.AbandonAfter)

	res, err = r.Reconcile(context.Background(), neutronRequest)

	g.Expect(err).NotTo(HaveOccurred(),
		"a target cluster that is gone must not fail the deletion pass")
	g.Expect(res.IsZero()).To(BeTrue(), "the deletion resolves once the window is out")

	// With the finalizer released, the fake client garbage-collects the CR.
	var gone neutronv1alpha1.Neutron
	err = r.Get(context.Background(), neutronRequest.NamespacedName, &gone)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"the finalizer must be released even without a reachable target cluster")

	// The abandoned children are announced rather than silently dropped.
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).
		To(ContainElement(ContainSubstring("RemoteChildrenAbandoned")))
}

// --- the database finalizer ------------------------------------------------

// managedNeutron returns the shared fixture in managed database mode, the mode
// in which it provisions the MariaDB Database, User and Grant it cleans up.
func managedNeutron() *neutronv1alpha1.Neutron {
	neutron := validNeutron()
	neutron.Spec.Database.Host = ""
	neutron.Spec.Database.Port = 0
	neutron.Spec.Database.ClusterRef = &corev1.LocalObjectReference{Name: "mariadb"}
	return neutron
}

// mariaDBDatabase returns a MariaDB Database named after the shared fixture.
// controller names the CR whose controller reference it carries, or none when
// nil. A finalizer keeps it Terminating after a Delete, the way the MariaDB
// operator holds it until the schema is dropped.
func mariaDBDatabase(t *testing.T, controller client.Object) *mariadbv1alpha1.Database {
	t.Helper()
	mdb := &mariadbv1alpha1.Database{ObjectMeta: metav1.ObjectMeta{
		Name:       testNeutronName,
		Namespace:  testNamespace,
		Finalizers: []string{"k8s.mariadb.com/database-finalizer"},
	}}
	if controller != nil {
		if err := controllerutil.SetControllerReference(controller, mdb, testScheme()); err != nil {
			t.Fatalf("setting the controller reference on Database %s: %v", mdb.Name, err)
		}
	}
	return mdb
}

// TestReconcileDelete_OwnedDatabaseHoldsTheFinalizerOnePass pins the managed
// cleanup: the pass that requests the deletion of the Database this Neutron
// controls keeps the finalizer, so the teardown starts before the owner-ref
// chain goes, and the next pass, which finds the Database terminating, releases
// it without waiting for the MariaDB operator to drop the schema.
func TestReconcileDelete_OwnedDatabaseHoldsTheFinalizerOnePass(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := managedNeutron()
	neutron.Finalizers = []string{neutronFinalizer}
	r := newNeutronTestReconciler(neutron, mariaDBDatabase(t, neutron))
	g.Expect(r.Delete(ctx, neutron)).To(Succeed())

	res, err := r.Reconcile(ctx, neutronRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(RequeueDatabaseWait))
	g.Expect(getNeutron(t, r.Client).Finalizers).To(ContainElement(neutronFinalizer),
		"the finalizer is retained one pass after the deletion was requested")
	var mdb mariadbv1alpha1.Database
	g.Expect(r.Get(ctx, neutronKey(neutron), &mdb)).To(Succeed())
	g.Expect(mdb.DeletionTimestamp.IsZero()).To(BeFalse(), "the owned Database is handed to its controller")

	res, err = r.Reconcile(ctx, neutronRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(apierrors.IsNotFound(r.Get(ctx, neutronRequest.NamespacedName, &neutronv1alpha1.Neutron{}))).
		To(BeTrue(), "a terminating Database does not hold the Neutron finalizer")
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(ContainElements(
		ContainSubstring("FinalizingDatabase"), ContainSubstring("DatabaseFinalized")))
}

// TestReconcileDelete_ForeignDatabaseIsLeftAlone pins the ownership check: a
// Database that only shares the CR's name, such as the one another service of
// the same name provisioned, is neither deleted nor waited on.
func TestReconcileDelete_ForeignDatabaseIsLeftAlone(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := managedNeutron()
	neutron.Finalizers = []string{neutronFinalizer}
	foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other-owner", Namespace: testNamespace, UID: "other-uid"}}
	r := newNeutronTestReconciler(neutron, mariaDBDatabase(t, foreign))
	g.Expect(r.Delete(ctx, neutron)).To(Succeed())

	res, err := r.Reconcile(ctx, neutronRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(apierrors.IsNotFound(r.Get(ctx, neutronRequest.NamespacedName, &neutronv1alpha1.Neutron{}))).To(BeTrue())
	var mdb mariadbv1alpha1.Database
	g.Expect(r.Get(ctx, neutronKey(neutron), &mdb)).To(Succeed())
	g.Expect(mdb.DeletionTimestamp.IsZero()).To(BeTrue(), "a Database another owner controls must survive")
}

// TestReconcileDelete_BrownfieldSkipsTheDatabaseStep pins that a CR pointed at
// an external database, which never provisioned a MariaDB CR, releases its
// finalizer without touching one that happens to carry its name.
func TestReconcileDelete_BrownfieldSkipsTheDatabaseStep(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := validNeutron() // spec.database.host: brownfield
	neutron.Finalizers = []string{neutronFinalizer}
	r := newNeutronTestReconciler(neutron, mariaDBDatabase(t, neutron))
	g.Expect(r.Delete(ctx, neutron)).To(Succeed())

	res, err := r.Reconcile(ctx, neutronRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(apierrors.IsNotFound(r.Get(ctx, neutronRequest.NamespacedName, &neutronv1alpha1.Neutron{}))).To(BeTrue())
	var mdb mariadbv1alpha1.Database
	g.Expect(r.Get(ctx, neutronKey(neutron), &mdb)).To(Succeed())
	g.Expect(mdb.DeletionTimestamp.IsZero()).To(BeTrue())
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(BeEmpty())
}

// TestReconcile_FinalizerReleaseConflictRequeues pins a release on a copy
// older than the stored CR: the pass requeues after RequeueNextPass without an
// error and keeps the finalizer, and the next pass releases it from a fresh
// read.
func TestReconcile_FinalizerReleaseConflictRequeues(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := validNeutron()
	neutron.Finalizers = []string{neutronFinalizer}
	r := newNeutronTestReconciler(neutron) // no MariaDB CRs
	g.Expect(r.Delete(ctx, neutron)).To(Succeed())
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.ConflictFirstUpdate())
	req := neutronRequest

	res, err := r.Reconcile(ctx, req)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
	var persisted neutronv1alpha1.Neutron
	g.Expect(r.Get(ctx, req.NamespacedName, &persisted)).To(Succeed())
	g.Expect(persisted.Finalizers).To(ContainElement(neutronFinalizer))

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
	g.Expect(neutronmetrics.Register()).To(Succeed())
	ctx := context.Background()
	neutron := validNeutron()
	neutron.Name = "gone-drops-metrics"
	neutron.Finalizers = []string{neutronFinalizer}
	t.Cleanup(func() { neutronmetrics.DeleteForNeutron(neutron.Name, neutron.Namespace) })
	labels := map[string]string{"neutron": neutron.Name, "namespace": neutron.Namespace, "result": "failed"}
	neutronmetrics.RecordDBSync(neutron.Name, neutron.Namespace, "failed", time.Second)
	g.Expect(findMetricByLabels(t, "neutron_operator_db_sync_total", labels)).NotTo(BeNil(), "the fixture series must exist to be dropped")

	r := newNeutronTestReconciler(neutron) // no MariaDB CRs
	key := client.ObjectKeyFromObject(neutron)
	r.healthProbeCache.Store(key, neutron.UID, "http://neutron-api", time.Minute)
	g.Expect(r.Delete(ctx, neutron)).To(Succeed())
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.NotFoundOnUpdate())

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(findMetricByLabels(t, "neutron_operator_db_sync_total", labels)).To(BeNil(),
		"the per-CR series must not outlive the CR they are labelled with")
	g.Expect(r.healthProbeCache.Has(key)).To(BeFalse(),
		"a CR recreated under the same name must not inherit the probe entry")
}

func TestReconcileDelete_WithoutFinalizerIsNoOp(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	neutron.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
	r := newNeutronTestReconciler()

	res, err := r.reconcileDelete(context.Background(), r.Client, neutron)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(BeEmpty(),
		"a CR without the finalizer emits no cleanup events")
}

// --- the aggregate ---------------------------------------------------------

// TestSetReadyCondition_TrueOnlyWhenAllSubConditionsTrue pins the aggregate: one
// missing or False member is enough to keep Ready False, which is what stops a
// half-projected Neutron from advertising itself as usable.
func TestSetReadyCondition_TrueOnlyWhenAllSubConditionsTrue(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()

	// All but the last sub-condition True: Ready stays False.
	for _, conditionType := range subConditionTypes[:len(subConditionTypes)-1] {
		conditions.SetCondition(&neutron.Status.Conditions, metav1.Condition{
			Type: conditionType, Status: metav1.ConditionTrue, Reason: "Ready", ObservedGeneration: neutron.Generation,
		})
	}
	neutronSkeleton.SetReady(neutron)
	g.Expect(conditions.GetCondition(neutron.Status.Conditions, "Ready").Status).To(Equal(metav1.ConditionFalse))

	// The last one flips Ready True.
	conditions.SetCondition(&neutron.Status.Conditions, metav1.Condition{
		Type: subConditionTypes[len(subConditionTypes)-1], Status: metav1.ConditionTrue, Reason: "Ready",
		ObservedGeneration: neutron.Generation,
	})
	neutronSkeleton.SetReady(neutron)
	g.Expect(conditions.GetCondition(neutron.Status.Conditions, "Ready").Status).To(Equal(metav1.ConditionTrue))

	// Observations from an earlier generation do not vouch for Ready.
	neutron.Generation++
	neutronSkeleton.SetReady(neutron)
	g.Expect(conditions.GetCondition(neutron.Status.Conditions, "Ready").Status).To(Equal(metav1.ConditionFalse))
}

// --- remote children -------------------------------------------------------

// ownedRemoteChild stamps the ownership labels the projection wrote on a child it
// put on the target cluster, so the sweep selects it exactly as it would there.
func ownedRemoteChild(t *testing.T, owner, child client.Object) client.Object {
	t.Helper()
	labels, err := commonmulticluster.OwnerLabels(testScheme(), owner)
	NewGomegaWithT(t).Expect(err).NotTo(HaveOccurred())
	child.SetLabels(labels)
	return child
}

// terminatingRemoteNeutron returns a Neutron that names a target cluster and is
// being deleted, carrying the remote-children finalizer plus a foreign one so the
// CR survives the release and the test can read back which finalizers the pass
// dropped.
func terminatingRemoteNeutron(t *testing.T) (*NeutronReconciler, *neutronv1alpha1.Neutron) {
	t.Helper()
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	neutron.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	neutron.Finalizers = []string{commonmulticluster.RemoteChildrenFinalizer, "foreign.example.com/keep-alive"}
	deletedAt := metav1.NewTime(time.Now())
	neutron.DeletionTimestamp = &deletedAt

	r := newNeutronTestReconciler(neutron)
	var terminating neutronv1alpha1.Neutron
	g.Expect(r.Get(context.Background(), neutronRequest.NamespacedName, &terminating)).To(Succeed())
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
	r, terminating := terminatingRemoteNeutron(t)

	deployment := ownedRemoteChild(t, terminating,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: testNeutronName, Namespace: testNamespace}})
	service := ownedRemoteChild(t, terminating,
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: testNeutronName, Namespace: testNamespace}})
	cronJob := ownedRemoteChild(t, terminating,
		&batchv1.CronJob{ObjectMeta: metav1.ObjectMeta{Name: testNeutronName + "-ovn-db-sync", Namespace: testNamespace}})
	grant := ownedRemoteChild(t, terminating,
		&mariadbv1alpha1.Grant{ObjectMeta: metav1.ObjectMeta{Name: testNeutronName, Namespace: testNamespace}})
	unlabelled := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cluster-ca", Namespace: testNamespace}}
	foreign := ownedRemoteChild(t,
		&neutronv1alpha1.Neutron{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: testNamespace}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other-ovn-client", Namespace: testNamespace}})
	target := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(deployment, service, cronJob, grant, unlabelled, foreign).Build()
	r.Resolver = mctestutil.ResolverFor(mctestutil.TargetCluster{Client: target})

	ctx := context.Background()
	g.Expect(r.Reconcile(ctx, neutronRequest)).To(BeZero())

	for _, child := range []client.Object{deployment, service, cronJob, grant} {
		err := target.Get(ctx, client.ObjectKeyFromObject(child), child.DeepCopyObject().(client.Object))
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%T %s must be swept", child, child.GetName())
	}
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(unlabelled), &corev1.ConfigMap{})).To(Succeed(),
		"an object nobody claimed is nobody's child")
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(foreign), &corev1.Secret{})).To(Succeed(),
		"another Neutron's child must survive this one's teardown")

	updated := getNeutron(t, r.Client)
	g.Expect(updated.Finalizers).To(ConsistOf("foreign.example.com/keep-alive"),
		"a completed sweep must release the remote-children finalizer and nothing else")
}

// --- the config history ----------------------------------------------------

// TestReconcile_RequeueingPassKeepsTheConfigHistory pins when the history is
// pruned: a pass that renders a new revision but waits further down, here on the
// db-sync Job that migrates against it, keeps every earlier revision, because
// the pods of the running Deployments still mount one of them. The policy does
// not wait with them: the moved broker port replaces the old one on that pass.
func TestReconcile_RequeueingPassKeepsTheConfigHistory(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := validNeutron()
	neutron.Finalizers = []string{neutronFinalizer}
	neutron.Spec.NetworkPolicy = neutronNetworkPolicySpec()
	broker := rabbitmqCluster(testRabbitmqClusterName, testNamespace)
	objs := append([]client.Object{
		neutron, broker, buildNeutronNetworkPolicy(neutron, "", resolvedOVN(), testBusPort),
		readyClusterSecretStore(openBaoClusterStoreName), neutronDBSecret(), neutronServiceUserSecret("pw"),
		rabbitmqDefaultUserSecret("5672"),
		readyOVNCentral(testOVNCentralName, testNamespace, testNorthboundAddress, testSouthboundAddress, "ovn-client"),
		ovnClientSecret("ovn-client", testNamespace),
	}, staleNeutronConfigMaps(neutron, 5)...)
	c := neutronFakeClientBuilder(objs...).WithStatusSubresource(broker).
		WithTypeConverters(managedfields.NewDeducedTypeConverter()).Build()
	g.Expect(simulators.SimulateRabbitmqClusterReady(ctx, c, client.ObjectKeyFromObject(broker),
		testRabbitmqUserSecret)).To(Succeed())
	r := &NeutronReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(50)}

	res, err := r.Reconcile(ctx, neutronRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(BeNumerically(">", 0), "the pass waits on the schema migration")
	g.Expect(neutronConfigHistory(t, r.Client, neutron)).To(HaveLen(6),
		"the five earlier revisions and the one the pass rendered")
	got := getNeutron(t, r.Client)
	g.Expect(neutronCondition(got, "DatabaseReady").Status).To(Equal(metav1.ConditionFalse))
	g.Expect(neutronCondition(got, "Ready").Status).To(Equal(metav1.ConditionFalse))
	var np networkingv1.NetworkPolicy
	g.Expect(r.Get(ctx, neutronKey(neutron), &np)).To(Succeed())
	g.Expect(egressPorts(&np)).To(ContainElement(5672))
	g.Expect(egressPorts(&np)).NotTo(ContainElement(int(testBusPort)))
}
