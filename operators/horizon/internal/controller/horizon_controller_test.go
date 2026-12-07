// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	mcruntime "sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/config"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	mctestutil "github.com/c5c3/cobaltcore/internal/common/testutil/multicluster"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
)

func TestReconcile_SecretsGateShortCircuitsAndPersistsStatus(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	// Store ready but the SECRET_KEY Secret is absent: the pipeline must stop
	// at Secrets, persist SecretsReady=False, and aggregate Ready=False.
	r := newTestReconciler(testScheme(), h, readyClusterSecretStore(openBaoClusterStoreName))

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "test-horizon"},
	})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	var got horizonv1alpha1.Horizon
	g.Expect(r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "test-horizon"}, &got)).To(Succeed())

	secretsCond := conditions.GetCondition(got.Status.Conditions, "SecretsReady")
	g.Expect(secretsCond).NotTo(BeNil())
	g.Expect(secretsCond.Status).To(Equal(metav1.ConditionFalse))

	readyCond := conditions.GetCondition(got.Status.Conditions, "Ready")
	g.Expect(readyCond).NotTo(BeNil())
	g.Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))

	// The chain short-circuited: no downstream condition was set.
	g.Expect(conditions.GetCondition(got.Status.Conditions, "DeploymentReady")).To(BeNil())
}

// unresolvableResolver is a ClusterResolver that never knows any cluster. It
// returns the upstream sentinel so the test asserts the message an operator
// actually reads on the CR, not a locally invented string.
type unresolvableResolver struct{}

func (unresolvableResolver) GetCluster(_ context.Context, _ mcruntime.ClusterName) (cluster.Cluster, error) {
	return nil, mcruntime.ErrClusterNotFound
}

// TestReconcile_TargetClusterUnavailableGatesReconcile pins the failure surface
// of an unresolvable spec.targetClusterRef: the CR reports SecretsReady=False
// with the shared reason, the pass requeues instead of erroring, and not a
// single child object is projected. The secret gate is deliberately satisfied
// by the seeds, so a pass that skipped the resolution would have rendered the
// config ConfigMap and the dashboard Deployment.
func TestReconcile_TargetClusterUnavailableGatesReconcile(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	h.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newTestReconciler(testScheme(), h,
		readyClusterSecretStore(openBaoClusterStoreName),
		secretKeySecret("horizon-secret-key", "default", "secret-key", "django-key"))
	r.Resolver = unresolvableResolver{}

	ctx := context.Background()
	res, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: "default", Name: "test-horizon"},
	})

	g.Expect(err).NotTo(HaveOccurred(),
		"an unregistered target cluster is a wait, not a reconcile failure")
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))

	var got horizonv1alpha1.Horizon
	g.Expect(r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "test-horizon"}, &got)).To(Succeed())

	cond := conditions.GetCondition(got.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil(), "the first gate condition must carry the failure")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(commonmulticluster.TargetClusterUnavailable))
	g.Expect(cond.Message).To(ContainSubstring("cluster not found"))

	// Nothing was projected: the pass returned before any sub-reconciler could
	// write, and the management cluster is the only one a failing resolver could
	// have handed back.
	var deployments appsv1.DeploymentList
	g.Expect(r.List(ctx, &deployments)).To(Succeed())
	g.Expect(deployments.Items).To(BeEmpty())
	var configMaps corev1.ConfigMapList
	g.Expect(r.List(ctx, &configMaps)).To(Succeed())
	g.Expect(configMaps.Items).To(BeEmpty())
	var secrets corev1.SecretList
	g.Expect(r.List(ctx, &secrets)).To(Succeed())
	g.Expect(secrets.Items).To(HaveLen(1), "only the seeded SECRET_KEY Secret may exist")
}

// TestReconcile_MemcachedReadErrorMarksConfigReadyFalse verifies that a
// failed read of the managed cache's Memcached takes the config-failure path:
// ConfigReady=False with reason ConfigError and no config ConfigMap.
func TestReconcile_MemcachedReadErrorMarksConfigReadyFalse(t *testing.T) {
	g := NewGomegaWithT(t)
	var gets atomic.Int32
	r := newMemcachedTestReconciler(&gets, context.DeadlineExceeded, testHorizon(),
		readyClusterSecretStore(openBaoClusterStoreName),
		secretKeySecret("horizon-secret-key", "default", "secret-key", "django-key"))

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: horizonKey})
	g.Expect(err).To(MatchError(ContainSubstring("resolving cache servers")))
	g.Expect(gets.Load()).To(BeNumerically(">=", 1))

	cond := conditions.GetCondition(getHorizon(t, r).Status.Conditions, conditionTypeConfigReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
	var configMaps corev1.ConfigMapList
	g.Expect(r.List(context.Background(), &configMaps)).To(Succeed())
	g.Expect(configMaps.Items).To(BeEmpty())
}

// TestReconcile_SessionCollisionMarksConfigReadyFalse verifies that a CR which
// bypassed the validating webhook with cache sessions beside an extraConfig
// CACHES takes the config-failure path: ConfigReady=False with reason
// ConfigError naming spec.session, and no config ConfigMap.
func TestReconcile_SessionCollisionMarksConfigReadyFalse(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	h.Spec.Session = &horizonv1alpha1.SessionSpec{Backend: horizonv1alpha1.SessionBackendCache}
	h.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
		horizonv1alpha1.SettingCaches: {Raw: []byte(`{"default": {"BACKEND": "django.core.cache.backends.locmem.LocMemCache"}}`)},
	}
	r := newTestReconciler(testScheme(), h,
		readyClusterSecretStore(openBaoClusterStoreName),
		secretKeySecret("horizon-secret-key", "default", "secret-key", "django-key"))

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: horizonKey})
	g.Expect(err).To(MatchError(ContainSubstring("rendering local_settings.py: spec.session")))

	cond := conditions.GetCondition(getHorizon(t, r).Status.Conditions, conditionTypeConfigReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
	g.Expect(cond.Message).To(ContainSubstring("spec.session"))
	var configMaps corev1.ConfigMapList
	g.Expect(r.List(context.Background(), &configMaps)).To(Succeed())
	g.Expect(configMaps.Items).To(BeEmpty())
}

// TestReconcile_SuspendedCRTouchesNothing pins where the suspend gate sits:
// after the deletion branch and before the target-cluster resolution. A
// suspended CR naming an unregistered cluster therefore reports Suspended=True
// and nothing else: no TargetClusterUnavailable, no finalizer, no child object,
// no Ready, and its last status.observedGeneration. It is not requeued.
func TestReconcile_SuspendedCRTouchesNothing(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	h.Generation = 2
	h.Status.ObservedGeneration = 1
	h.Spec.Suspend = true
	h.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "nowhere"}
	r := newTestReconciler(testScheme(), h)
	r.Resolver = unresolvableResolver{}

	ctx := context.Background()
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: horizonKey})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res).To(Equal(ctrl.Result{}), "a suspended CR is not requeued")

	got := getHorizon(t, r)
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

	rec := r.Recorder.(*record.FakeRecorder)
	g.Expect(rec.Events).To(Receive(ContainSubstring(commonreconcile.ReasonReconciliationSuspended)))
	g.Expect(rec.Events).NotTo(Receive(), "exactly one event is emitted")
}

// TestReconcile_PrunesConfigHistoryOnlyAfterTheRolloutConverges pins when the
// immutable ConfigMap history shrinks. Pods of a rollout that has not finished
// still mount the ConfigMaps of earlier templates, so the prune waits until
// every replica runs the current one. The NetworkPolicy does not wait: a pass
// in the middle of the rollout already installs the one the current spec asks
// for, without the port the previous spec needed.
func TestReconcile_PrunesConfigHistoryOnlyAfterTheRolloutConverges(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: horizonKey}
	h := testHorizon()
	h.Spec.NetworkPolicy = networkPolicySpec()
	r := newTestReconciler(testScheme(), h,
		readyClusterSecretStore(openBaoClusterStoreName),
		secretKeySecret("horizon-secret-key", "default", "secret-key", "django-key"))
	r.HTTPClient = testutil.NewSwitchableDoer(http.StatusOK)

	history := func() int {
		var cms corev1.ConfigMapList
		g.Expect(r.List(ctx, &cms, client.InNamespace("default"),
			client.MatchingLabels{config.ConfigBaseLabelKey: "test-horizon-config"})).To(Succeed())
		return len(cms.Items)
	}
	// Five earlier revisions, more than the prune retains. The stored CR sets
	// no extraConfig, so the passes below render a sixth.
	for i := range 5 {
		earlier := h.DeepCopy()
		earlier.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
			"SESSION_TIMEOUT": {Raw: []byte(fmt.Sprintf("%d", 1000+i))},
		}
		_, err := r.reconcileConfig(ctx, r.Client, earlier)
		g.Expect(err).NotTo(HaveOccurred())
	}
	g.Expect(history()).To(Equal(5))

	_, err := r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(history()).To(Equal(6), "the first pass renders the current revision and prunes nothing")

	setDeploymentStatus := func(ready, updated, replicas int32) {
		var deploy appsv1.Deployment
		g.Expect(r.Get(ctx, horizonKey, &deploy)).To(Succeed())
		deploy.Status.ReadyReplicas = ready
		deploy.Status.AvailableReplicas = ready
		deploy.Status.UpdatedReplicas = updated
		deploy.Status.Replicas = replicas
		deploy.Status.Conditions = []appsv1.DeploymentCondition{{
			Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue,
		}}
		g.Expect(r.Status().Update(ctx, &deploy)).To(Succeed())
	}

	// The old pods still serve, the surge pod of the new template is not ready
	// yet, and the Keystone endpoint moves to another port.
	setDeploymentStatus(3, 1, 4)
	var cr horizonv1alpha1.Horizon
	g.Expect(r.Get(ctx, horizonKey, &cr)).To(Succeed())
	cr.Spec.KeystoneEndpoint = "http://keystone.default.svc.cluster.local:5443/v3"
	g.Expect(r.Update(ctx, &cr)).To(Succeed())
	res, err := r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
	g.Expect(history()).To(Equal(7), "a rollout in flight keeps every revision its pods may mount")
	var np networkingv1.NetworkPolicy
	g.Expect(r.Get(ctx, horizonKey, &np)).To(Succeed())
	g.Expect(np.Spec.Egress[1].Ports[0].Port.IntValue()).To(Equal(5443))
	g.Expect(np.Spec.Egress).To(Equal(buildAutoEgressRules(&cr)), "the policy keeps no rule of the previous spec")

	setDeploymentStatus(3, 3, 3)
	_, err = r.Reconcile(ctx, req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(history()).To(Equal(defaultConfigMapRetainCount+1),
		"a converged rollout prunes down to the retained history and the current revision")
}

// TestReconcile_NotFoundEvictsTheHealthProbe pins the only cleanup a local
// Horizon gets: it carries no finalizer and leaves etcd on the Delete, so the
// pass that finds it gone drops its cached probe.
func TestReconcile_NotFoundEvictsTheHealthProbe(t *testing.T) {
	g := NewGomegaWithT(t)
	r := newTestReconciler(testScheme())
	r.healthProbeCache.Store(horizonKey, "hz-uid", "http://test-horizon.default.svc.cluster.local:8080/", time.Minute)

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: horizonKey})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(r.healthProbeCache.Has(horizonKey)).To(BeFalse())
}

// --- remote children -------------------------------------------------------

// horizonKey is the namespaced name of the CR every fixture in this file builds.
var horizonKey = types.NamespacedName{Namespace: "default", Name: "test-horizon"}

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

// terminatingRemoteHorizon returns a Horizon that names a target cluster and is
// being deleted, carrying the remote-children finalizer plus a foreign one so
// the CR survives the release and the test can read back which finalizers the
// pass dropped.
func terminatingRemoteHorizon(t *testing.T) (*HorizonReconciler, *horizonv1alpha1.Horizon) {
	t.Helper()
	g := NewGomegaWithT(t)
	h := testHorizon()
	h.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "target"}
	h.Finalizers = []string{commonmulticluster.RemoteChildrenFinalizer, "foreign.example.com/keep-alive"}
	deletedAt := metav1.NewTime(time.Now())
	h.DeletionTimestamp = &deletedAt

	r := newTestReconciler(testScheme(), h)
	var terminating horizonv1alpha1.Horizon
	g.Expect(r.Get(context.Background(), horizonKey, &terminating)).To(Succeed())
	return r, &terminating
}

// getHorizon reads the CR back from the reconciler's client.
func getHorizon(t *testing.T, r *HorizonReconciler) *horizonv1alpha1.Horizon {
	t.Helper()
	var got horizonv1alpha1.Horizon
	NewGomegaWithT(t).Expect(r.Get(context.Background(), horizonKey, &got)).To(Succeed())
	return &got
}

// TestReconcileDeleteRemoteChildren_SweepsEveryProjectedKind is the whole point
// of the finalizer: no garbage collection cascade crosses the cluster boundary,
// so the dashboard projection has to be deleted by name from here, across every
// API group it lives in. What the sweep leaves standing matters as much: a
// target cluster carries other people's objects, and an object nobody claimed or
// another CR claimed is not ours to remove.
func TestReconcileDeleteRemoteChildren_SweepsEveryProjectedKind(t *testing.T) {
	g := NewGomegaWithT(t)
	r, terminating := terminatingRemoteHorizon(t)

	projected := []client.Object{
		ownedRemoteChild(t, terminating,
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "test-horizon", Namespace: "default"}}),
		ownedRemoteChild(t, terminating,
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "test-horizon", Namespace: "default"}}),
		ownedRemoteChild(t, terminating,
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "test-horizon-config", Namespace: "default"}}),
		ownedRemoteChild(t, terminating,
			&policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: "test-horizon", Namespace: "default"}}),
		ownedRemoteChild(t, terminating,
			&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "test-horizon", Namespace: "default"}}),
		ownedRemoteChild(t, terminating,
			&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "test-horizon", Namespace: "default"}}),
		ownedRemoteChild(t, terminating,
			&gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "test-horizon", Namespace: "default"}}),
		ownedRemoteChild(t, terminating,
			&vpav1.VerticalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "test-horizon", Namespace: "default"}}),
	}
	g.Expect(projected).To(HaveLen(len(HorizonRemoteChildKinds)),
		"every kind the sweep covers needs a child here, or the list grew untested")

	unlabelled := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cluster-ca", Namespace: "default"}}
	foreign := ownedRemoteChild(t,
		&horizonv1alpha1.Horizon{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "default"}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "other-horizon", Namespace: "default"}})
	target := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(append([]client.Object{unlabelled, foreign}, projected...)...).Build()
	r.Resolver = mctestutil.ResolverFor(mctestutil.TargetCluster{Client: target})
	r.healthProbeCache.Store(horizonKey, "hz-uid", "http://test-horizon.default.svc.cluster.local:8080/", time.Minute)

	ctx := context.Background()
	g.Expect(r.Reconcile(ctx, ctrl.Request{NamespacedName: horizonKey})).To(BeZero())
	g.Expect(r.healthProbeCache.Has(horizonKey)).To(BeFalse(), "a completed sweep drops the cached probe")

	for _, child := range projected {
		err := target.Get(ctx, client.ObjectKeyFromObject(child), child.DeepCopyObject().(client.Object))
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%T %s must be swept", child, child.GetName())
	}
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(unlabelled), &corev1.ConfigMap{})).To(Succeed(),
		"an object nobody claimed is nobody's child")
	g.Expect(target.Get(ctx, client.ObjectKeyFromObject(foreign), &appsv1.Deployment{})).To(Succeed(),
		"another Horizon's child must survive this one's teardown")

	g.Expect(getHorizon(t, r).Finalizers).To(ConsistOf("foreign.example.com/keep-alive"),
		"a completed sweep must release the remote-children finalizer and nothing else")
}

func TestHorizonSecretNameExtractor(t *testing.T) {
	g := NewGomegaWithT(t)

	h := testHorizon()
	g.Expect(horizonSecretNameExtractor(h)).To(Equal([]string{"horizon-secret-key"}))

	// Empty reference yields no index entries rather than an empty string.
	h.Spec.SecretKeyRef.Name = ""
	g.Expect(horizonSecretNameExtractor(h)).To(BeNil())

	// Wrong type is tolerated (nil, not panic).
	g.Expect(horizonSecretNameExtractor(&corev1.Secret{})).To(BeNil())
}
