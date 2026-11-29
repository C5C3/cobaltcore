// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	mctestutil "github.com/c5c3/cobaltcore/internal/common/testutil/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
	"github.com/c5c3/cobaltcore/operators/nova/internal/computeapi/computeapitest"
)

var testPoolKey = types.NamespacedName{Namespace: testNamespace, Name: testPoolName}

// controlPlaneObjects are the objects a pool of validNova finds once the
// control plane is up: the Nova, its service-user Secret and its contract.
func controlPlaneObjects() []client.Object {
	return []client.Object{readyNovaForCompute(), novaServiceUserSecret("pw"), computeContractSecret("pw")}
}

// reconcilePool runs one Reconcile of the fixture pool.
func reconcilePool(t *testing.T, r *NovaComputeReconciler) ctrl.Result {
	t.Helper()
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: testPoolKey})
	NewGomegaWithT(t).Expect(err).NotTo(HaveOccurred())
	return result
}

func getPool(t *testing.T, r *NovaComputeReconciler) *novav1alpha1.NovaCompute {
	t.Helper()
	cr := &novav1alpha1.NovaCompute{}
	NewGomegaWithT(t).Expect(r.Get(context.Background(), testPoolKey, cr)).To(Succeed())
	return cr
}

func TestNovaComputePipelineSteps_OrderAndNames(t *testing.T) {
	g := NewGomegaWithT(t)
	r := &NovaComputeReconciler{}

	var names []string
	for _, step := range r.pipelineSteps(nil, validNovaCompute(), &novaComputePass{}) {
		names = append(names, step.Name)
	}

	g.Expect(names).To(Equal([]string{
		"NovaRef", "Nodes", "PoolConfig", "DaemonSet", "ComputeVPA", "Aggregates", "Services", "Traits",
	}))
}

// TestNovaComputePipelineSteps_TraitsReturnsTheServicesPoll pins that the
// Services step's poll does not end the pipeline before the Traits step, and
// that the shorter of the two requeues is returned.
func TestNovaComputePipelineSteps_TraitsReturnsTheServicesPoll(t *testing.T) {
	for _, tc := range []struct {
		name        string
		traits      []string
		objs        []client.Object
		wantRequeue time.Duration
		wantReason  string
	}{
		{
			name:        "a pool without traits returns the poll",
			wantRequeue: RequeueComputeServicePolling,
			wantReason:  conditionReasonNoTraitsDeclared,
		},
		{
			name:        "a pool waiting on the hypervisor operator returns its shorter poll",
			traits:      []string{"CUSTOM_A"},
			objs:        []client.Object{hypervisor(testNodeName, hvSpec("CUSTOM_A"), map[string]any{})},
			wantRequeue: RequeueComputeDrainPolling,
			wantReason:  conditionReasonWaitingForHypervisorOperator,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			api := computeapitest.New()
			api.AddService(testNodeName, "enabled", "up")
			cr := activePool(activeIn(testNodeName, testZone))
			cr.Status.Nodes[0].ServiceID = api.Services()[0].ID
			cr.Spec.Traits = tc.traits
			r := newNovaComputeTestReconciler(api, append(tc.objs, cr)...)
			pass := apiPass(api)
			pass.nova = readyNovaForCompute()

			steps := r.pipelineSteps(r.Client, cr, pass)
			services, traits := steps[len(steps)-2], steps[len(steps)-1]

			result, err := services.Fn(context.Background())
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.IsZero()).To(BeTrue(), "the poll is handed on")
			result, err = traits.Fn(context.Background())
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.RequeueAfter).To(Equal(tc.wantRequeue))
			g.Expect(novaComputeCondition(cr, conditionTypeTraitsReady).Reason).To(Equal(tc.wantReason))
		})
	}
}

func TestNovaComputeReconcile_AddsTheDrainFinalizerOnly(t *testing.T) {
	g := NewGomegaWithT(t)
	r := newNovaComputeTestReconciler(computeapitest.New(), validNovaCompute())

	result := reconcilePool(t, r)

	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueNextPass))
	cr := getPool(t, r)
	g.Expect(cr.Finalizers).To(Equal([]string{novaComputeDrainFinalizer}),
		"a local pool's children are collected from their owner references")

	reconcilePool(t, r)
	g.Expect(getPool(t, r).Finalizers).To(Equal([]string{novaComputeDrainFinalizer}))
}

func TestNovaComputeReconcile_PlacedPoolAddsBothFinalizers(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validNovaCompute()
	cr.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "compute-a"}
	r := newNovaComputeTestReconciler(computeapitest.New(), cr)
	r.Resolver = mctestutil.ResolverFor(mctestutil.TargetCluster{Client: novaFakeClientBuilder().Build()})

	g.Expect(reconcilePool(t, r).RequeueAfter).To(Equal(commonreconcile.RequeueNextPass))
	g.Expect(reconcilePool(t, r).RequeueAfter).To(Equal(commonreconcile.RequeueNextPass))

	g.Expect(getPool(t, r).Finalizers).To(ConsistOf(novaComputeDrainFinalizer, commonmulticluster.RemoteChildrenFinalizer))
}

func TestNovaComputeReconcile_UnresolvableTargetAddsNoFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validNovaCompute()
	cr.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newNovaComputeTestReconciler(computeapitest.New(), cr)
	r.Resolver = unresolvableResolver{}

	result := reconcilePool(t, r)

	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	got := getPool(t, r)
	g.Expect(got.Finalizers).To(BeEmpty())
	g.Expect(novaComputeCondition(got, conditionTypeNovaReady).Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
}

// TestNovaComputeReconcile_ReachesReady runs the whole pipeline against a Nova
// that has a service registered for the pool's node.
func TestNovaComputeReconcile_ReachesReady(t *testing.T) {
	g := NewGomegaWithT(t)
	api := computeapitest.New()
	api.AddService(testNodeName, "enabled", "up")
	cr := validNovaCompute()
	cr.Finalizers = []string{novaComputeDrainFinalizer}
	r := newNovaComputeTestReconciler(api, append(controlPlaneObjects(), cr, selectedNode(testNodeName))...)

	result := reconcilePool(t, r)

	g.Expect(result.RequeueAfter).To(Equal(RequeueComputeDrainPolling), "the node was Pending when the pass began")
	got := getPool(t, r)
	ready := novaComputeCondition(got, "Ready")
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "conditions: %+v", got.Status.Conditions)
	g.Expect(ready.Reason).To(Equal("AllReady"))
	traits := novaComputeCondition(got, conditionTypeTraitsReady)
	g.Expect(traits).NotTo(BeNil())
	g.Expect(traits.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(traits.Reason).To(Equal(conditionReasonNoTraitsDeclared))
	g.Expect(api.CallsTo(http.MethodPut, "/traits/")).To(BeEmpty())
	g.Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
	g.Expect(got.Status.Nodes).To(ConsistOf(HaveField("Phase", novav1alpha1.NovaComputeNodeActive)))
	g.Expect(got.Status.InstalledImage).To(Equal("ghcr.io/c5c3/nova-compute:2026.1"))
}

// TestNovaComputeReconcile_EmptySelectionStillRunsTheLaterSteps pins that
// NoMatchingNodes is not a wait: the DaemonSet is applied and Nova is polled.
func TestNovaComputeReconcile_EmptySelectionStillRunsTheLaterSteps(t *testing.T) {
	g := NewGomegaWithT(t)
	api := computeapitest.New()
	cr := validNovaCompute()
	cr.Finalizers = []string{novaComputeDrainFinalizer}
	r := newNovaComputeTestReconciler(api, append(controlPlaneObjects(), cr)...)

	reconcilePool(t, r)

	got := getPool(t, r)
	g.Expect(novaComputeCondition(got, conditionTypeNodesReady).Reason).To(Equal(conditionReasonNoMatchingNodes))
	g.Expect(novaComputeCondition(got, conditionTypeDaemonSetReady)).NotTo(BeNil())
	g.Expect(r.Get(context.Background(), novaComputeDaemonSetKey, &appsv1.DaemonSet{})).To(Succeed(),
		"the selector term keeps the DaemonSet applied while no node matches")
	g.Expect(novaComputeCondition(got, conditionTypeServicesReady)).NotTo(BeNil())
	g.Expect(api.CallsTo(http.MethodGet, "/v2.1/os-services")).To(HaveLen(1))
}

// TestNovaComputeReconcile_MissingBundleLeavesTheDaemonSet pins the whole pass
// while the bundle is missing: the pods that run keep running on the DaemonSet
// the last good pass applied.
func TestNovaComputeReconcile_MissingBundleLeavesTheDaemonSet(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	api := computeapitest.New()
	api.AddService(testNodeName, "enabled", "up")
	cr := endpointCANovaCompute()
	cr.Finalizers = []string{novaComputeDrainFinalizer}
	handed := endpointCASecret(map[string][]byte{"ca.crt": testCABundle(t)})
	r := newNovaComputeTestReconciler(api, append(controlPlaneObjects(), cr, handed, selectedNode(testNodeName))...)
	reconcilePool(t, r)
	before := &appsv1.DaemonSet{}
	g.Expect(r.Get(ctx, novaComputeDaemonSetKey, before)).To(Succeed())

	g.Expect(r.Delete(ctx, handed)).To(Succeed())
	result := reconcilePool(t, r)

	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	got := getPool(t, r)
	g.Expect(novaComputeCondition(got, conditionTypeConfigReady).Reason).To(Equal("WaitingForEndpointCABundle"))
	after := &appsv1.DaemonSet{}
	g.Expect(r.Get(ctx, novaComputeDaemonSetKey, after)).To(Succeed())
	g.Expect(after.ResourceVersion).To(Equal(before.ResourceVersion), "the DaemonSet is not written")
	g.Expect(after.Spec).To(Equal(before.Spec))
}

// TestNovaComputeReconcile_ProgressingDaemonSetStillDrains pins that a rollout
// one node never finishes, the NotReady hypervisor being taken out of the pool,
// does not hold up the drain: the Aggregates and Services steps still run.
func TestNovaComputeReconcile_ProgressingDaemonSetStillDrains(t *testing.T) {
	g := NewGomegaWithT(t)
	api := computeapitest.New()
	api.AddService(testNodeName, "enabled", "up")
	api.SetServers(testNodeName, 2)
	cr := validNovaCompute()
	cr.Finalizers = []string{novaComputeDrainFinalizer}
	cr.Status.Nodes = []novav1alpha1.NovaComputeNodeStatus{entry(testNodeName, novav1alpha1.NovaComputeNodeActive)}
	relabelled := poolNode(testNodeName, map[string]string{zoneLabel: testZone})
	c := novaFakeClientBuilder(append(controlPlaneObjects(), cr, relabelled)...).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := cl.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if ds, ok := obj.(*appsv1.DaemonSet); ok {
				// The node's pod never gets ready.
				ds.Generation = 1
				ds.Status = appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: 1, UpdatedNumberScheduled: 1}
			}
			return nil
		},
	}).Build()
	r := &NovaComputeReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(100), HTTPClient: api}

	reconcilePool(t, r)

	got := getPool(t, r)
	g.Expect(novaComputeCondition(got, conditionTypeDaemonSetReady).Reason).To(Equal(conditionReasonDaemonSetProgressing))
	g.Expect(novaComputeCondition(got, conditionTypeAggregatesReady)).NotTo(BeNil())
	g.Expect(api.Services()[0].Status).To(Equal("disabled"))
	g.Expect(got.Status.Nodes).To(ConsistOf(And(
		HaveField("Phase", novav1alpha1.NovaComputeNodeDraining),
		HaveField("Instances", ptr.To(int32(2))),
	)))
}

// deletingPool is the fixture pool, terminating, with the given finalizers.
func deletingPool(finalizers ...string) *novav1alpha1.NovaCompute {
	cr := validNovaCompute()
	cr.DeletionTimestamp = ptr.To(metav1.Now())
	cr.Finalizers = finalizers
	return cr
}

func TestNovaComputeTeardown_NovaGoneReleasesAtOnce(t *testing.T) {
	g := NewGomegaWithT(t)
	api := computeapitest.New()
	cr := deletingPool(novaComputeDrainFinalizer, commonmulticluster.RemoteChildrenFinalizer)
	cr.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "compute-a"}
	cr.Status.Nodes = []novav1alpha1.NovaComputeNodeStatus{entry(testNodeName, novav1alpha1.NovaComputeNodeActive)}
	r := newNovaComputeTestReconciler(api, cr)
	r.Resolver = mctestutil.ResolverFor(mctestutil.TargetCluster{Client: novaFakeClientBuilder().Build()})

	reconcilePool(t, r)

	err := r.Get(context.Background(), testPoolKey, &novav1alpha1.NovaCompute{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "both finalizers are released, got %v", err)
	g.Expect(api.Calls()).To(BeEmpty())
}

// TestNovaCompute_DrainFinalizerReleaseConflictRequeues pins the answer to a
// compute-drain release that loses to a newer copy of the CR: the pass
// requeues after RequeueNextPass without an error and keeps the finalizer, and
// the next pass releases the CR from a fresh read.
func TestNovaCompute_DrainFinalizerReleaseConflictRequeues(t *testing.T) {
	g := NewGomegaWithT(t)
	r := newNovaComputeTestReconciler(computeapitest.New(), deletingPool(novaComputeDrainFinalizer))
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.ConflictFirstUpdate())

	g.Expect(reconcilePool(t, r)).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
	g.Expect(getPool(t, r).Finalizers).To(ConsistOf(novaComputeDrainFinalizer))

	reconcilePool(t, r)

	err := r.Get(context.Background(), testPoolKey, &novav1alpha1.NovaCompute{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the second pass releases the finalizer, got %v", err)
}

// TestNovaCompute_RemoteChildrenReleaseConflictRequeues pins the answer to a
// remote-children release that loses to a newer copy of the CR: the pass
// requeues after RequeueNextPass without an error, holds both finalizers, and
// runs nothing that follows the sweep; the next pass releases the CR.
func TestNovaCompute_RemoteChildrenReleaseConflictRequeues(t *testing.T) {
	g := NewGomegaWithT(t)
	api := computeapitest.New()
	cr := deletingPool(novaComputeDrainFinalizer, commonmulticluster.RemoteChildrenFinalizer)
	cr.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "compute-a"}
	r := newNovaComputeTestReconciler(api, cr)
	r.Resolver = mctestutil.ResolverFor(mctestutil.TargetCluster{Client: novaFakeClientBuilder().Build()})
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), testutil.ConflictFirstUpdate())

	g.Expect(reconcilePool(t, r)).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}))
	g.Expect(getPool(t, r).Finalizers).To(ConsistOf(novaComputeDrainFinalizer, commonmulticluster.RemoteChildrenFinalizer))

	reconcilePool(t, r)

	err := r.Get(context.Background(), testPoolKey, &novav1alpha1.NovaCompute{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the second pass releases both finalizers, got %v", err)
}

func TestNovaComputeTeardown_InstancesHoldTheFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	api := computeapitest.New()
	api.AddService(testNodeName, "enabled", "up")
	api.SetServers(testNodeName, 2)
	cr := deletingPool(novaComputeDrainFinalizer)
	cr.Status.Nodes = []novav1alpha1.NovaComputeNodeStatus{entry(testNodeName, novav1alpha1.NovaComputeNodeActive)}
	r := newNovaComputeTestReconciler(api, append(controlPlaneObjects(), cr, selectedNode(testNodeName))...)

	result := reconcilePool(t, r)

	g.Expect(result.RequeueAfter).To(BeNumerically(">", 0))
	got := getPool(t, r)
	g.Expect(got.Finalizers).To(ContainElement(novaComputeDrainFinalizer))
	g.Expect(got.Status.Nodes).To(ConsistOf(And(
		HaveField("Phase", novav1alpha1.NovaComputeNodeDraining),
		HaveField("Instances", ptr.To(int32(2))),
	)))
	g.Expect(api.Services()[0].Status).To(Equal("disabled"))
}

// TestNovaComputeTeardown_LastPoolRemovesTenantFilterTests pins that the
// teardown of the last pool of a Nova runs the aggregate cleanup even with no
// node left to drain, and then releases the CR.
func TestNovaComputeTeardown_LastPoolRemovesTenantFilterTests(t *testing.T) {
	g := NewGomegaWithT(t)
	api := computeapitest.New()
	api.AddAggregate(tenantFilterTestsAggregate, "", nil, map[string]string{aggregateMarkerKey: testPoolMarker})
	cr := deletingPool(novaComputeDrainFinalizer)
	r := newNovaComputeTestReconciler(api, append(controlPlaneObjects(), cr)...)

	reconcilePool(t, r)

	_, ok := api.Aggregate(tenantFilterTestsAggregate)
	g.Expect(ok).To(BeFalse())
	g.Expect(apierrors.IsNotFound(r.Get(context.Background(), testPoolKey, &novav1alpha1.NovaCompute{}))).To(BeTrue())
}

// TestNovaComputeTeardown_ReleasingTheLastNodeCleansItsAggregates pins the
// pass that releases a deleting pool's last node: its Aggregates step ran while
// the host still sat in the aggregates, and deleting the service empties them.
// The finalizer stays for one more pass, which deletes them.
func TestNovaComputeTeardown_ReleasingTheLastNodeCleansItsAggregates(t *testing.T) {
	g := NewGomegaWithT(t)
	api := computeapitest.New()
	api.AddService(testNodeName, "disabled", "up")
	marker := map[string]string{aggregateMarkerKey: testPoolMarker}
	api.AddAggregate(testZone, testZone, []string{testNodeName}, marker)
	api.AddAggregate(tenantFilterTestsAggregate, "", []string{testNodeName}, marker)
	cr := deletingPool(novaComputeDrainFinalizer)
	cr.Status.Nodes = []novav1alpha1.NovaComputeNodeStatus{entry(testNodeName, novav1alpha1.NovaComputeNodeReleasing)}
	r := newNovaComputeTestReconciler(api, append(controlPlaneObjects(), cr)...)

	reconcilePool(t, r)
	g.Expect(api.Services()).To(BeEmpty())
	g.Expect(getPool(t, r).Finalizers).To(ContainElement(novaComputeDrainFinalizer),
		"the pass that released the last node keeps the finalizer")

	reconcilePool(t, r)
	g.Expect(api.Aggregates()).To(BeEmpty())
	g.Expect(apierrors.IsNotFound(r.Get(context.Background(), testPoolKey, &novav1alpha1.NovaCompute{}))).To(BeTrue())
}

// TestNovaComputeTeardown_Traits pins the traits a deleting pool that holds no
// node created: it deletes them before it releases its drain finalizer, keeps
// the finalizer while a delete fails, and leaves one a non-deleting sibling
// declares to that sibling.
func TestNovaComputeTeardown_Traits(t *testing.T) {
	ctx := context.Background()
	deletingWithTrait := func() *novav1alpha1.NovaCompute {
		cr := deletingPool(novaComputeDrainFinalizer)
		cr.Status.CreatedTraits = []string{"CUSTOM_A"}
		return cr
	}

	t.Run("the trait it created is deleted and the finalizer released", func(t *testing.T) {
		g := NewGomegaWithT(t)
		api := computeapitest.New()
		api.AddTrait("CUSTOM_A")
		r := newNovaComputeTestReconciler(api, append(controlPlaneObjects(), deletingWithTrait())...)

		reconcilePool(t, r)

		g.Expect(api.Traits()).To(BeEmpty())
		g.Expect(apierrors.IsNotFound(r.Get(ctx, testPoolKey, &novav1alpha1.NovaCompute{}))).To(BeTrue())
	})

	t.Run("a failed delete holds the finalizer", func(t *testing.T) {
		g := NewGomegaWithT(t)
		api := computeapitest.New()
		api.AddTrait("CUSTOM_A")
		api.FailNext(http.MethodDelete, "/traits/CUSTOM_A", http.StatusInternalServerError)
		r := newNovaComputeTestReconciler(api, append(controlPlaneObjects(), deletingWithTrait())...)

		result := reconcilePool(t, r)

		g.Expect(result.RequeueAfter).To(Equal(RequeueComputeDrainPolling))
		got := getPool(t, r)
		g.Expect(got.Finalizers).To(ContainElement(novaComputeDrainFinalizer))
		g.Expect(got.Status.CreatedTraits).To(Equal([]string{"CUSTOM_A"}))
		cond := novaComputeCondition(got, conditionTypeTraitsReady)
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(conditionReasonPlacementAPIError))
		g.Expect(api.Traits()).To(Equal([]string{"CUSTOM_A"}))
	})

	t.Run("a trait a non-deleting sibling declares is kept and the finalizer released", func(t *testing.T) {
		g := NewGomegaWithT(t)
		api := computeapitest.New()
		api.AddTrait("CUSTOM_A")
		sibling := rivalPool("pool-b", time.Hour, testPoolLabel, "b")
		sibling.Spec.Traits = []string{"CUSTOM_A"}
		r := newNovaComputeTestReconciler(api, append(controlPlaneObjects(), deletingWithTrait(), sibling)...)

		reconcilePool(t, r)

		g.Expect(api.Traits()).To(Equal([]string{"CUSTOM_A"}))
		g.Expect(api.CallsTo(http.MethodDelete, "/traits/")).To(BeEmpty())
		g.Expect(apierrors.IsNotFound(r.Get(ctx, testPoolKey, &novav1alpha1.NovaCompute{}))).To(BeTrue())
		g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(ContainElement(And(
			ContainSubstring("Normal TraitKept"), ContainSubstring("NovaCompute pool-b of Nova "+testNovaName))))
	})
}

func TestNovaComputeTeardown_UnreachableTargetHolds(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := deletingPool(novaComputeDrainFinalizer, commonmulticluster.RemoteChildrenFinalizer)
	cr.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "compute-a"}
	r := newNovaComputeTestReconciler(computeapitest.New(), cr)
	r.Resolver = unresolvableResolver{}

	result := reconcilePool(t, r)

	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	got := getPool(t, r)
	g.Expect(got.Finalizers).To(HaveLen(2))
	g.Expect(novaComputeCondition(got, conditionTypeNovaReady).Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
}

// mirrorSecret is the compute-contract Secret in the pool's namespace,
// labelled as the ControlPlane's mirror when mirrored is set.
func mirrorSecret(mirrored bool) *corev1.Secret {
	secret := computeContractSecret("pw")
	if mirrored {
		secret.Labels = map[string]string{novav1alpha1.ComputeConfigMirrorLabel: "true"}
	}
	return secret
}

// testHVOAuth is the name of the hypervisor operator's auth Secret the
// ControlPlane mirrors beside the compute contract.
const testHVOAuth = testNovaName + novav1alpha1.HypervisorOperatorAuthSecretSuffix

// hvoAuthSecret is the hypervisor operator's auth Secret in the pool's
// namespace, labelled as the ControlPlane's mirror when mirrored is set.
func hvoAuthSecret(mirrored bool) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testHVOAuth, Namespace: testNamespace},
		Data:       map[string][]byte{"password": []byte("pw")},
	}
	if mirrored {
		secret.Labels = map[string]string{novav1alpha1.ComputeConfigMirrorLabel: "true"}
	}
	return secret
}

func TestReapComputeClusterMirrors(t *testing.T) {
	ctx := context.Background()
	contractKey := types.NamespacedName{Namespace: testNamespace, Name: testContract}
	authKey := types.NamespacedName{Namespace: testNamespace, Name: testHVOAuth}

	t.Run("the last pool on the cluster deletes both labelled mirrors, one event each", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		r := newNovaComputeTestReconciler(nil, cr, mirrorSecret(true), hvoAuthSecret(true))

		g.Expect(r.reapComputeClusterMirrors(ctx, r.Client, cr)).To(Succeed())

		g.Expect(apierrors.IsNotFound(r.Get(ctx, contractKey, &corev1.Secret{}))).To(BeTrue())
		g.Expect(apierrors.IsNotFound(r.Get(ctx, authKey, &corev1.Secret{}))).To(BeTrue())
		g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(ConsistOf(
			And(ContainSubstring("Normal ComputeConfigMirrorReaped"), ContainSubstring(" "+testContract+":")),
			And(ContainSubstring("Normal ComputeConfigMirrorReaped"), ContainSubstring(" "+testHVOAuth+":")),
		))
	})

	t.Run("an absent auth mirror is no error", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		r := newNovaComputeTestReconciler(nil, cr, mirrorSecret(true))

		g.Expect(r.reapComputeClusterMirrors(ctx, r.Client, cr)).To(Succeed())

		g.Expect(apierrors.IsNotFound(r.Get(ctx, contractKey, &corev1.Secret{}))).To(BeTrue())
		g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(ConsistOf(
			And(ContainSubstring("Normal ComputeConfigMirrorReaped"), ContainSubstring(" "+testContract+":")),
		))
	})

	t.Run("an unlabelled auth Secret is kept while the labelled contract goes", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		r := newNovaComputeTestReconciler(nil, cr, mirrorSecret(true), hvoAuthSecret(false))

		g.Expect(r.reapComputeClusterMirrors(ctx, r.Client, cr)).To(Succeed())

		g.Expect(apierrors.IsNotFound(r.Get(ctx, contractKey, &corev1.Secret{}))).To(BeTrue())
		g.Expect(r.Get(ctx, authKey, &corev1.Secret{})).To(Succeed(), "a Secret put there by hand is not the ControlPlane's")
		g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(HaveLen(1))
	})

	t.Run("an unlabelled Secret is kept", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		r := newNovaComputeTestReconciler(nil, cr, mirrorSecret(false))

		g.Expect(r.reapComputeClusterMirrors(ctx, r.Client, cr)).To(Succeed())

		g.Expect(r.Get(ctx, contractKey, &corev1.Secret{})).To(Succeed())
	})

	t.Run("an absent contract mirror does not keep the auth mirror", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		r := newNovaComputeTestReconciler(nil, cr, hvoAuthSecret(true))

		g.Expect(r.reapComputeClusterMirrors(ctx, r.Client, cr)).To(Succeed())

		g.Expect(apierrors.IsNotFound(r.Get(ctx, authKey, &corev1.Secret{}))).To(BeTrue())
		g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(ConsistOf(
			And(ContainSubstring("Normal ComputeConfigMirrorReaped"), ContainSubstring(" "+testHVOAuth+":")),
		))
	})

	t.Run("an unlabelled contract Secret does not keep the auth mirror", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		r := newNovaComputeTestReconciler(nil, cr, mirrorSecret(false), hvoAuthSecret(true))

		g.Expect(r.reapComputeClusterMirrors(ctx, r.Client, cr)).To(Succeed())

		g.Expect(r.Get(ctx, contractKey, &corev1.Secret{})).To(Succeed())
		g.Expect(apierrors.IsNotFound(r.Get(ctx, authKey, &corev1.Secret{}))).To(BeTrue())
	})

	t.Run("a failing read of the auth mirror is returned wrapped", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		r := newNovaComputeTestReconciler(nil, cr)
		injected := errors.New("injected read failure")
		children := novaFakeClientBuilder(mirrorSecret(true), hvoAuthSecret(true)).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == testHVOAuth {
					return injected
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).Build()

		err := r.reapComputeClusterMirrors(ctx, children, cr)

		g.Expect(err).To(MatchError(injected))
		g.Expect(err.Error()).To(ContainSubstring("getting hypervisor-operator auth mirror " + testNamespace + "/" + testHVOAuth))
		g.Expect(apierrors.IsNotFound(children.Get(ctx, contractKey, &corev1.Secret{}))).To(BeTrue(),
			"the contract mirror ahead of it is still reaped")
	})

	t.Run("another pool on the same cluster keeps both", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		sibling := rivalPool("pool-b", 0, testPoolLabel, "b")
		r := newNovaComputeTestReconciler(nil, cr, sibling, mirrorSecret(true), hvoAuthSecret(true))

		g.Expect(r.reapComputeClusterMirrors(ctx, r.Client, cr)).To(Succeed())

		g.Expect(r.Get(ctx, contractKey, &corev1.Secret{})).To(Succeed())
		g.Expect(r.Get(ctx, authKey, &corev1.Secret{})).To(Succeed())
		g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(BeEmpty())
	})

	t.Run("a pool on another cluster or a deleting one does not keep it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		elsewhere := rivalPool("pool-b", 0, testPoolLabel, "b")
		elsewhere.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "compute-b"}
		leaving := rivalPool("pool-c", 0, testPoolLabel, "c")
		leaving.DeletionTimestamp = ptr.To(metav1.Now())
		leaving.Finalizers = []string{novaComputeDrainFinalizer}
		r := newNovaComputeTestReconciler(nil, cr, elsewhere, leaving, mirrorSecret(true))

		g.Expect(r.reapComputeClusterMirrors(ctx, r.Client, cr)).To(Succeed())

		g.Expect(apierrors.IsNotFound(r.Get(ctx, contractKey, &corev1.Secret{}))).To(BeTrue())
	})

	t.Run("a deleting pool that still holds a node keeps it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		draining := rivalPool("pool-b", 0, testPoolLabel, "b")
		draining.DeletionTimestamp = ptr.To(metav1.Now())
		draining.Finalizers = []string{novaComputeDrainFinalizer}
		draining.Status.Nodes = []novav1alpha1.NovaComputeNodeStatus{entry("node-b", novav1alpha1.NovaComputeNodeDraining)}
		r := newNovaComputeTestReconciler(nil, readyNovaForCompute(), cr, draining, mirrorSecret(true))

		g.Expect(r.reapComputeClusterMirrors(ctx, r.Client, cr)).To(Succeed())

		g.Expect(r.Get(ctx, contractKey, &corev1.Secret{})).To(Succeed(),
			"its draining pod mounts the Secret, and its teardown reads it")
	})

	// An unreachable Nova API holds every deleting pool of the Nova, so the
	// escape is typically applied to all of them. Two escaped pools that each
	// counted the other as one left would both leave the mirrors behind.
	t.Run("a deleting pool whose drain finalizer was removed does not keep it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(commonmulticluster.RemoteChildrenFinalizer)
		cr.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "compute-a"}
		escaped := rivalPool("pool-b", 0, testPoolLabel, "b")
		escaped.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "compute-a"}
		escaped.DeletionTimestamp = ptr.To(metav1.Now())
		escaped.Finalizers = []string{commonmulticluster.RemoteChildrenFinalizer}
		escaped.Status.Nodes = []novav1alpha1.NovaComputeNodeStatus{entry("node-b", novav1alpha1.NovaComputeNodeDraining)}
		r := newNovaComputeTestReconciler(nil, readyNovaForCompute(), cr, escaped, mirrorSecret(true), hvoAuthSecret(true))

		g.Expect(r.reapComputeClusterMirrors(ctx, r.Client, cr)).To(Succeed())

		g.Expect(apierrors.IsNotFound(r.Get(ctx, contractKey, &corev1.Secret{}))).To(BeTrue())
		g.Expect(apierrors.IsNotFound(r.Get(ctx, authKey, &corev1.Secret{}))).To(BeTrue())
	})

	t.Run("a deleting pool that still holds a node does not keep it once the Nova is gone", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		orphaned := rivalPool("pool-b", 0, testPoolLabel, "b")
		orphaned.DeletionTimestamp = ptr.To(metav1.Now())
		orphaned.Finalizers = []string{novaComputeDrainFinalizer}
		orphaned.Status.Nodes = []novav1alpha1.NovaComputeNodeStatus{entry("node-b", novav1alpha1.NovaComputeNodeDraining)}
		r := newNovaComputeTestReconciler(nil, cr, orphaned, mirrorSecret(true))

		g.Expect(r.reapComputeClusterMirrors(ctx, r.Client, cr)).To(Succeed())

		g.Expect(apierrors.IsNotFound(r.Get(ctx, contractKey, &corev1.Secret{}))).To(BeTrue(),
			"without the Nova its teardown drains nothing and goes to its own reap")
	})

	t.Run("a missing Secret is success", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		r := newNovaComputeTestReconciler(nil, cr)

		g.Expect(r.reapComputeClusterMirrors(ctx, r.Client, cr)).To(Succeed())
	})

	t.Run("the teardown runs it after the Nova is gone", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(novaComputeDrainFinalizer)
		r := newNovaComputeTestReconciler(computeapitest.New(), cr, mirrorSecret(true))

		reconcilePool(t, r)

		g.Expect(apierrors.IsNotFound(r.Get(ctx, contractKey, &corev1.Secret{}))).To(BeTrue())
		g.Expect(controllerutil.ContainsFinalizer(cr, novaComputeDrainFinalizer)).To(BeTrue(), "the in-memory fixture is untouched")
	})

	// The escape removes the drain finalizer by hand, which leaves
	// remote-children as the placed pool's last one. Releasing it deletes the
	// CR, so the reap must succeed while it still holds: nothing retries a reap
	// whose CR is gone.
	t.Run("the escape keeps remote-children until the reap succeeds", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := deletingPool(commonmulticluster.RemoteChildrenFinalizer)
		cr.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "compute-a"}
		r := newNovaComputeTestReconciler(computeapitest.New(), cr)
		injected := errors.New("injected delete failure")
		failDelete := true
		target := novaFakeClientBuilder(mirrorSecret(true), hvoAuthSecret(true)).WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if failDelete && obj.GetName() == testContract {
					return injected
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).Build()
		r.Resolver = mctestutil.ResolverFor(mctestutil.TargetCluster{Client: target})

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: testPoolKey})

		g.Expect(err).To(MatchError(injected))
		g.Expect(getPool(t, r).Finalizers).To(ConsistOf(commonmulticluster.RemoteChildrenFinalizer))

		failDelete = false
		reconcilePool(t, r)

		g.Expect(apierrors.IsNotFound(target.Get(ctx, contractKey, &corev1.Secret{}))).To(BeTrue())
		g.Expect(apierrors.IsNotFound(target.Get(ctx, authKey, &corev1.Secret{}))).To(BeTrue())
		g.Expect(apierrors.IsNotFound(r.Get(ctx, testPoolKey, &novav1alpha1.NovaCompute{}))).To(BeTrue())
	})
}

// TestNovaComputeTeardownSteps pins the reduced teardown pipeline: a deleting
// pool that holds no node writes no child, so a pass from a stale copy of the
// CR cannot recreate what the sweep removed.
func TestNovaComputeTeardownSteps(t *testing.T) {
	g := NewGomegaWithT(t)
	r := &NovaComputeReconciler{}
	names := func(cr *novav1alpha1.NovaCompute) []string {
		var out []string
		for _, step := range r.teardownSteps(nil, cr, &novaComputePass{}) {
			out = append(out, step.Name)
		}
		return out
	}

	holding := deletingPool(novaComputeDrainFinalizer)
	holding.Status.Nodes = []novav1alpha1.NovaComputeNodeStatus{entry(testNodeName, novav1alpha1.NovaComputeNodeDraining)}
	g.Expect(names(holding)).To(Equal([]string{
		"NovaRef", "Nodes", "PoolConfig", "DaemonSet", "ComputeVPA", "Aggregates", "Services", "Traits",
	}))
	g.Expect(names(deletingPool(novaComputeDrainFinalizer))).To(Equal([]string{"NovaRef", "Aggregates", "Traits"}))
}
