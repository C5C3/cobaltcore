// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Unit tests for the NeutronMetadataAgent reconcile entry point, the
// remote-children teardown path, and the field-index plumbing.
package controller

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/secrets"
	mctestutil "github.com/c5c3/cobaltcore/internal/common/testutil/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// An unresolvable spec.targetClusterRef reports ChassisReady=False with the
// shared reason, requeues instead of erroring, and leaves the CR with neither a
// finalizer nor a single child object, because the resolution runs ahead of the
// finalizer add.
func TestReconcileAgent_TargetClusterUnavailableGatesBeforeFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validAgent()
	cr.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newAgentTestReconciler(cr,
		readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName), agentCentral())
	r.Resolver = unresolvableResolver{}

	ctx := context.Background()
	res, err := r.Reconcile(ctx, agentRequest)

	g.Expect(err).NotTo(HaveOccurred(),
		"an unregistered target cluster is a wait, not a reconcile failure")
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getAgent(t, r.Client)
	cond := agentCondition(got, conditionTypeChassisReady)
	g.Expect(cond).NotTo(BeNil(), "the first gate condition must carry the failure")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))

	g.Expect(got.Finalizers).To(BeEmpty(),
		"a CR whose target never resolves must not be pinned by a finalizer")

	var daemonSets appsv1.DaemonSetList
	g.Expect(r.List(ctx, &daemonSets)).To(Succeed())
	g.Expect(daemonSets.Items).To(BeEmpty())
	var configMaps corev1.ConfigMapList
	g.Expect(r.List(ctx, &configMaps)).To(Succeed())
	g.Expect(configMaps.Items).To(BeEmpty())
}

// The metadata shared-secret copy is reaped before the sweep releases the
// finalizer, so a reap the target refuses fails the pass and keeps the
// finalizer: once it is gone, nothing on this agent's side would reap the copy.
func TestReconcileAgent_TerminatingCR_ReapFailureKeepsFinalizer(t *testing.T) {
	g := NewGomegaWithT(t)
	r, _ := terminatingRemoteAgent(t)
	target := neutronFakeClientBuilder().
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, isSecrets := list.(*corev1.SecretList); isSecrets {
					return apierrors.NewForbidden(corev1.Resource("secrets"), "", nil)
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
	r.Resolver = mctestutil.ResolverFor(mctestutil.TargetCluster{Client: target})

	_, err := r.Reconcile(context.Background(), agentRequest)

	g.Expect(err).To(MatchError(ContainSubstring("listing metadata shared-secret mirrors in namespace")))
	g.Expect(getAgent(t, r.Client).Finalizers).To(ContainElement(commonmulticluster.RemoteChildrenFinalizer),
		"a failed reap must keep the finalizer so the next pass retries")
}

// A target abandoned past the window cannot be reached, so the reap is skipped
// and the sweep releases the finalizer as it would without a copy.
func TestReconcileAgent_TerminatingCR_AbandonedTargetSkipsTheReap(t *testing.T) {
	g := NewGomegaWithT(t)
	abandonAfter := commonmulticluster.AbandonAfter
	t.Cleanup(func() { commonmulticluster.AbandonAfter = abandonAfter })
	commonmulticluster.AbandonAfter = time.Millisecond

	cr := validAgent()
	// Named for this test alone: the abandon window is tracked per cluster name
	// in a process-global map.
	cr.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "deregistered-agent-reap"}
	cr.Finalizers = []string{commonmulticluster.RemoteChildrenFinalizer}
	deletedAt := metav1.NewTime(time.Now().Add(-10 * time.Minute))
	cr.DeletionTimestamp = &deletedAt
	agentLists := 0
	r := &NeutronMetadataAgentReconciler{
		Client: neutronFakeClientBuilder(cr).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, isAgents := list.(*neutronv1alpha1.NeutronMetadataAgentList); isAgents {
						agentLists++
					}
					return c.List(ctx, list, opts...)
				},
			}).Build(),
		Scheme:   testScheme(),
		Recorder: record.NewFakeRecorder(50),
		Resolver: unresolvableResolver{},
	}

	ctx := context.Background()
	_, err := r.Reconcile(ctx, agentRequest)
	g.Expect(err).NotTo(HaveOccurred())
	time.Sleep(10 * commonmulticluster.AbandonAfter)

	_, err = r.Reconcile(ctx, agentRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(agentLists).To(BeZero(), "no reap may run against an abandoned target")
	g.Expect(apierrors.IsNotFound(r.Get(ctx, agentRequest.NamespacedName, &neutronv1alpha1.NeutronMetadataAgent{}))).
		To(BeTrue(), "the sweep releases the finalizer")
}

// A local agent gets no copy and carries no remote-children finalizer, so its
// deletion pass reads neither Secrets nor agents for a reap.
func TestReconcileAgent_TerminatingLocalCRRunsNoReap(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validAgent()
	cr.Finalizers = []string{"foreign.example.com/keep-alive"}
	deletedAt := metav1.NewTime(time.Now())
	cr.DeletionTimestamp = &deletedAt
	lists := 0
	r := &NeutronMetadataAgentReconciler{
		Client: neutronFakeClientBuilder(cr).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					switch list.(type) {
					case *corev1.SecretList, *neutronv1alpha1.NeutronMetadataAgentList:
						lists++
					}
					return c.List(ctx, list, opts...)
				},
			}).Build(),
		Scheme:   testScheme(),
		Recorder: record.NewFakeRecorder(50),
	}

	res, err := r.Reconcile(context.Background(), agentRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(lists).To(BeZero(), "a local agent's teardown runs no reap")
	g.Expect(getAgent(t, r.Client).Finalizers).To(ConsistOf("foreign.example.com/keep-alive"))
}

// The whole pipeline of a local CR whose chassis and central have resolved: the
// config ConfigMap and the DaemonSet are projected, and the aggregate turns True
// because a DaemonSet that selects no node has nothing left to roll out.
func TestReconcileAgent_FullPassReachesReady(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cr := validAgent()
	cr.Generation = 4
	r := newAgentTestReconciler(cr,
		readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName), agentCentral())

	res, err := r.Reconcile(ctx, agentRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue(), "a converged agent is not polled")

	got := getAgent(t, r.Client)
	g.Expect(agentCondition(got, conditionTypeChassisReady).Status).To(Equal(metav1.ConditionTrue))
	g.Expect(agentCondition(got, "SecretsReady").Status).To(Equal(metav1.ConditionTrue))
	g.Expect(agentCondition(got, conditionTypeDaemonSetReady).Status).To(Equal(metav1.ConditionTrue))
	g.Expect(agentCondition(got, "Ready").Status).To(Equal(metav1.ConditionTrue))
	g.Expect(got.Status.ObservedGeneration).To(Equal(int64(4)),
		"a status write stamps the generation it was decided from")
	g.Expect(got.Status.InstalledImage).To(Equal(cr.Spec.Image.Reference()))

	var ds appsv1.DaemonSet
	g.Expect(r.Get(ctx, agentDaemonSetKey, &ds)).To(Succeed())
	g.Expect(ds.Spec.Template.Spec.NodeSelector).To(HaveKeyWithValue(testChassisNodeLabel, "true"))

	// The mounted ConfigMap is the one the config step rendered on this pass.
	var configMaps corev1.ConfigMapList
	g.Expect(r.List(ctx, &configMaps, client.InNamespace(testNamespace))).To(Succeed())
	g.Expect(configMaps.Items).To(HaveLen(1))
	var mounted string
	for _, volume := range ds.Spec.Template.Spec.Volumes {
		if volume.Name == configVolumeName {
			mounted = volume.ConfigMap.Name
		}
	}
	g.Expect(mounted).To(Equal(configMaps.Items[0].Name))

	// A repeated pass on unchanged input writes nothing. The DaemonSet goes
	// through Server-Side Apply, which the API server answers without a write.
	write := apierrors.NewForbidden(corev1.Resource("any"), "", nil)
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return write },
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error { return write },
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return write },
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return write
		},
	})
	g.Expect(r.Reconcile(ctx, agentRequest)).To(BeZero())
}

// A rotated shared secret rolls the agent pods. The kubelet resolves the env
// var it reaches the process through only when a container starts, so without
// a changed pod template every running agent would keep signing with the old
// value and Nova would reject each request it proxies.
func TestReconcileAgent_RotatedSharedSecretRollsThePods(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cr := withNovaMetadata(agentSharedSecretDefaultKey)
	r := newAgentTestReconciler(cr,
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: testAgentSharedSecretName, Namespace: testNamespace},
			Data:       map[string][]byte{agentSharedSecretDefaultKey: []byte("first")},
		},
		readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName), agentCentral())
	stamp := func() string {
		var ds appsv1.DaemonSet
		g.Expect(r.Get(ctx, agentDaemonSetKey, &ds)).To(Succeed())
		return ds.Spec.Template.Annotations[metadataSecretHashAnnotation]
	}

	_, err := r.Reconcile(ctx, agentRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(stamp()).To(Equal(secrets.AdminPasswordDigest("first")))

	rotated := &corev1.Secret{}
	g.Expect(r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: testAgentSharedSecretName}, rotated)).
		To(Succeed())
	rotated.Data[agentSharedSecretDefaultKey] = []byte("second")
	g.Expect(r.Update(ctx, rotated)).To(Succeed())

	_, err = r.Reconcile(ctx, agentRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(stamp()).To(Equal(secrets.AdminPasswordDigest("second")))
}

// The first gate stops the pass at the entry point rather than at the step list.
// An agent applied before its chassis has no node to run on and no Secret to
// mount, so nothing may be projected.
func TestReconcileAgent_ChassisNotFoundGatesThePipeline(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	r := newAgentTestReconciler(validAgent()) // no OVNChassis seeded

	res, err := r.Reconcile(ctx, agentRequest)

	g.Expect(err).NotTo(HaveOccurred(),
		"an OVNChassis that has not been applied yet is a wait, not a reconcile failure")
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getAgent(t, r.Client)
	cond := agentCondition(got, conditionTypeChassisReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonChassisNotFound))
	g.Expect(agentCondition(got, "Ready").Status).To(Equal(metav1.ConditionFalse))

	// The steps behind the gate never ran, so nothing was projected.
	var daemonSets appsv1.DaemonSetList
	g.Expect(r.List(ctx, &daemonSets)).To(Succeed())
	g.Expect(daemonSets.Items).To(BeEmpty())
	g.Expect(agentCondition(got, conditionTypeDaemonSetReady)).To(BeNil())
}

// The CA gate holds the pass ahead of the Config and DaemonSet steps: a pod whose
// volume projects a Secret that does not exist never leaves ContainerCreating,
// so nothing may be projected while the bundle is missing.
func TestReconcileAgent_CAWaitProjectsNothing(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cr, shared := withNovaMetadataCA("ca.crt") // no CA Secret seeded
	r := newAgentTestReconciler(cr, shared,
		readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName), agentCentral())

	res, err := r.Reconcile(ctx, agentRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	got := getAgent(t, r.Client)
	cond := agentCondition(got, "SecretsReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForNovaMetadataCA"))

	var configMaps corev1.ConfigMapList
	g.Expect(r.List(ctx, &configMaps, client.InNamespace(testNamespace))).To(Succeed())
	g.Expect(configMaps.Items).To(BeEmpty())
	var daemonSets appsv1.DaemonSetList
	g.Expect(r.List(ctx, &daemonSets)).To(Succeed())
	g.Expect(daemonSets.Items).To(BeEmpty())
}

// TestAgentPipelineSteps_OrderAndNames pins the pipeline: five named steps in
// dependency order and no parallel group, because each step consumes what the
// previous one resolved; the VPA step targets the DaemonSet the step before it
// renders.
func TestAgentPipelineSteps_OrderAndNames(t *testing.T) {
	g := NewGomegaWithT(t)
	r := &NeutronMetadataAgentReconciler{}

	var named []string
	for _, step := range r.pipelineSteps(nil, validAgent(), new(string)) {
		named = append(named, step.Name)
	}

	g.Expect(named).To(Equal([]string{"Chassis", "Secrets", "Config", "DaemonSet", "AgentVPA"}))
}

// registerAgentIndexes is the single registration site for the agent's indexes,
// the OVNChassis one included. A manager that starts without them serves watch
// legs that resolve to nothing.
func TestRegisterAgentIndexes(t *testing.T) {
	g := NewGomegaWithT(t)
	indexer := &recordingFieldIndexer{}

	g.Expect(registerAgentIndexes(context.Background(), indexer)).To(Succeed())

	g.Expect(indexer.keys).To(ConsistOf(
		NeutronMetadataAgentSecretNameIndexKey,
		NeutronMetadataAgentChassisRefIndexKey,
		OVNChassisCentralRefIndexKey,
	))
}

// recordingFieldIndexer captures the keys registerAgentIndexes registers.
type recordingFieldIndexer struct{ keys []string }

func (i *recordingFieldIndexer) IndexField(_ context.Context, _ client.Object, field string, _ client.IndexerFunc) error {
	i.keys = append(i.keys, field)
	return nil
}

// --- remote children -------------------------------------------------------

// terminatingRemoteAgent returns a NeutronMetadataAgent that names a target
// cluster and is being deleted, carrying the remote-children finalizer plus a
// foreign one so the CR survives the release and the test can read back which
// finalizers the pass dropped.
func terminatingRemoteAgent(t *testing.T) (*NeutronMetadataAgentReconciler, *neutronv1alpha1.NeutronMetadataAgent) {
	t.Helper()
	g := NewGomegaWithT(t)

	cr := validAgent()
	cr.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	cr.Finalizers = []string{commonmulticluster.RemoteChildrenFinalizer, "foreign.example.com/keep-alive"}
	deletedAt := metav1.NewTime(time.Now())
	cr.DeletionTimestamp = &deletedAt

	r := newAgentTestReconciler(cr)
	var terminating neutronv1alpha1.NeutronMetadataAgent
	g.Expect(r.Get(context.Background(), agentRequest.NamespacedName, &terminating)).To(Succeed())
	return r, &terminating
}

// No garbage collection cascade crosses the cluster boundary, so the objects
// this CR projected have to be deleted by name from here. What the sweep leaves
// standing matters as much: a target cluster carries other people's objects, and
// an object nobody claimed or another CR claimed is not ours to remove.
func TestReconcileAgentDeleteRemoteChildren_SweepsEveryLabelledChild(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteAgent(t)

	daemonSet := ownedRemoteChild(t, terminating, &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: agentDaemonSetKey.Name, Namespace: testNamespace},
	})
	configMap := ownedRemoteChild(t, terminating, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: testAgentName + "-config-abcdef12", Namespace: testNamespace},
	})
	secret := ownedRemoteChild(t, terminating, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testAgentName + "-transport-url", Namespace: testNamespace},
	})
	// The client identity is cert-manager's and the central's, mounted by name;
	// this controller never wrote it, so it is not labelled and must survive.
	clientSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ovn-client", Namespace: testNamespace}}
	foreign := ownedRemoteChild(t,
		&neutronv1alpha1.NeutronMetadataAgent{ObjectMeta: metav1.ObjectMeta{
			Name: "other", Namespace: testNamespace,
		}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{
			Name: "other-metadata-agent", Namespace: testNamespace,
		}})
	target := neutronFakeClientBuilder(daemonSet, configMap, secret, clientSecret, foreign).Build()

	ctx := context.Background()
	_, err := r.reconcileDeleteRemoteChildren(ctx, commonmulticluster.Remote(target), terminating)

	g.Expect(err).NotTo(HaveOccurred())

	for _, child := range []client.Object{daemonSet, configMap, secret} {
		err := target.Get(ctx, client.ObjectKeyFromObject(child), child.DeepCopyObject().(client.Object))
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%T %s must be swept", child, child.GetName())
	}
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(clientSecret), &corev1.Secret{})).To(Succeed(),
		"the client Secret the central publishes is nobody's child here")
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(foreign), &appsv1.DaemonSet{})).To(Succeed(),
		"another agent's child must survive this one's teardown")

	updated := getAgent(t, r.Client)
	g.Expect(updated.Finalizers).To(ConsistOf("foreign.example.com/keep-alive"),
		"a completed sweep must release the remote-children finalizer and nothing else")
}
