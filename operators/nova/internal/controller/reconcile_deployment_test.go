// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/naming"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// workloadArtifacts stands in for what reconcileConfig hands the workload steps:
// a rendered config ConfigMap carrying the shared document, the four role
// overlays and the logging file the json fixture produces, sorted the way the
// config step sorts them.
func workloadArtifacts() configArtifacts {
	return configArtifacts{
		configMapName: "nova-config-abc123",
		dataKeys: []string{
			conductorConfDataKey, loggingINIDataKey, metadataConfDataKey,
			novaConfDataKey, novncproxyConfDataKey, schedulerConfDataKey,
		},
	}
}

// textLoggingArtifacts are the artefacts of a render that produced no
// logging.ini, which is what spec.logging.format=text renders.
func textLoggingArtifacts() configArtifacts {
	art := workloadArtifacts()
	art.dataKeys = []string{
		conductorConfDataKey, metadataConfDataKey, novaConfDataKey,
		novncproxyConfDataKey, schedulerConfDataKey,
	}
	return art
}

// workloadTestDigests are the five content digests the credential steps return.
func workloadTestDigests() workloadDigests {
	return workloadDigests{
		apiDSN:         "apidsn1",
		cellDSN:        "celldsn2",
		authToken:      "auth3",
		transport:      "bus4",
		metadataSecret: "meta5",
	}
}

// testEgressPort is the broker port the messaging step resolves, threaded into
// the readiness probe of the two bus processes.
const testEgressPort int32 = 5672

// objectKey addresses a named object in the fixture namespace.
func objectKey(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: testNamespace, Name: name}
}

// markDeploymentRolledOut stamps the status of a Deployment whose rollout has
// fully converged onto the current pod template.
func markDeploymentRolledOut(deploy *appsv1.Deployment) *appsv1.Deployment {
	replicas := *deploy.Spec.Replicas
	deploy.Generation = 1
	deploy.Status.ObservedGeneration = 1
	deploy.Status.ReadyReplicas = replicas
	deploy.Status.AvailableReplicas = replicas
	deploy.Status.UpdatedReplicas = replicas
	deploy.Status.Replicas = replicas
	deploy.Status.Conditions = []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue},
	}
	return deploy
}

// readyAPIDeployment returns the API Deployment the step builds, with the status
// of a completed rollout.
func readyAPIDeployment(nova *novav1alpha1.Nova) *appsv1.Deployment {
	return markDeploymentRolledOut(buildAPIDeployment(nova, workloadArtifacts(), workloadDigests{}))
}

// readyRoleDeployments returns the four non-API Deployments with the status of a
// completed rollout, which is what the API step's upgrade gate reads back off
// the cluster.
func readyRoleDeployments(nova *novav1alpha1.Nova) []client.Object {
	art := workloadArtifacts()
	return []client.Object{
		markDeploymentRolledOut(buildMetadataDeployment(nova, art, workloadDigests{})),
		markDeploymentRolledOut(buildSchedulerDeployment(nova, art, workloadDigests{}, testEgressPort)),
		markDeploymentRolledOut(buildConductorDeployment(nova, art, workloadDigests{}, testEgressPort)),
		markDeploymentRolledOut(buildConsoleProxyDeployment(nova, art, workloadDigests{})),
	}
}

// onTheOldImage puts a Deployment back on the release the upgrade fixture moves
// away from, which is what a role whose own step has not applied the new
// template yet looks like.
func onTheOldImage(deploy *appsv1.Deployment) {
	deploy.Spec.Template.Spec.Containers[0].Image = "ghcr.io/c5c3/nova:2026.1"
}

// failingApplyReconciler builds a reconciler whose apply of the named kind and
// object fails, so the wrapping of the error can be asserted.
func failingApplyReconciler(boom error, kind, name string, objs ...client.Object) *NovaReconciler {
	c := novaFakeClientBuilder(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration,
				opts ...client.ApplyOption,
			) error {
				if co, ok := obj.(client.Object); ok &&
					co.GetObjectKind().GroupVersionKind().Kind == kind && co.GetName() == name {
					return boom
				}
				return cl.Apply(ctx, obj, opts...)
			},
		}).
		Build()
	return &NovaReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(20)}
}

// tlsNova returns the fixture with every transport verified: both schemas carry
// client TLS material and the bus carries the broker's CA bundle, which is the
// shape that projects all three optional volumes.
func tlsNova() *novav1alpha1.Nova {
	nova := novaWithMessagingTLS()
	for _, db := range []*commonv1.DatabaseSpec{&nova.Spec.APIDatabase, &nova.Spec.Database} {
		db.TLS = &commonv1.DatabaseTLSSpec{
			Mode:                "verify-full",
			CABundleSecretRef:   commonv1.SecretRefSpec{Name: "db-ca"},
			ClientCertSecretRef: commonv1.SecretRefSpec{Name: "db-client"},
		}
	}
	return nova
}

// rollingUpdateNova returns the fixture mid-upgrade, parked in the RollingUpdate
// phase every workload step gates on.
func rollingUpdateNova() *novav1alpha1.Nova {
	return upgradingNova(commonv1.UpgradePhaseRollingUpdate)
}

// Every Deployment novaMaxUserConnections counts records the sizing of both
// blocks' caps, on the object and not the pod template, so the database step can
// tell whether the running fleet is the one the caps were sized for without
// rolling a pod.
func TestBuildDeployments_StampTheConnectionCapSizing(t *testing.T) {
	nova := validNova()
	art := workloadArtifacts()
	for name, deploy := range map[string]*appsv1.Deployment{
		"api":          buildAPIDeployment(nova, art, workloadDigests{}),
		"metadata":     buildMetadataDeployment(nova, art, workloadDigests{}),
		"scheduler":    buildSchedulerDeployment(nova, art, workloadDigests{}, testEgressPort),
		"conductor":    buildConductorDeployment(nova, art, workloadDigests{}, testEgressPort),
		"consoleproxy": buildConsoleProxyDeployment(nova, art, workloadDigests{}),
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			g.Expect(deploy.Annotations).To(HaveKeyWithValue(deployment.SQLConnectionCapAnnotation, "156/162"))
			g.Expect(deploy.Spec.Template.Annotations).NotTo(HaveKey(deployment.SQLConnectionCapAnnotation))
		})
	}
}

// TestTopologySpreadSelectorsMatchTheDeployments feeds the pod selector of every
// Deployment the operator builds back into the validating webhook as a
// topologySpreadConstraints selector. The webhook demands exact equality with
// the block's selector labels, so one it rejects would leave the field unusable:
// the only accepted value would be a selector no Deployment carries.
func TestTopologySpreadSelectorsMatchTheDeployments(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()
	art := workloadArtifacts()

	obj := nova.DeepCopy()
	obj.Spec.API.Deployment.TopologySpreadConstraints = spreadOver(
		buildAPIDeployment(nova, art, workloadDigests{}).Spec.Selector.MatchLabels)
	obj.Spec.Metadata.Deployment.TopologySpreadConstraints = spreadOver(
		buildMetadataDeployment(nova, art, workloadDigests{}).Spec.Selector.MatchLabels)
	obj.Spec.Scheduler.Deployment.TopologySpreadConstraints = spreadOver(
		buildSchedulerDeployment(nova, art, workloadDigests{}, testEgressPort).Spec.Selector.MatchLabels)
	obj.Spec.Conductor.Deployment.TopologySpreadConstraints = spreadOver(
		buildConductorDeployment(nova, art, workloadDigests{}, testEgressPort).Spec.Selector.MatchLabels)
	obj.Spec.ConsoleProxy.Deployment.TopologySpreadConstraints = spreadOver(
		buildConsoleProxyDeployment(nova, art, workloadDigests{}).Spec.Selector.MatchLabels)

	_, err := (&novav1alpha1.NovaWebhook{}).ValidateCreate(context.Background(), obj)
	g.Expect(err).NotTo(HaveOccurred(),
		"the webhook must accept the selector of the Deployment each block configures")

	// The pair every Nova pod shares is not a selector any single Deployment
	// carries, so the webhook has to reject it: a constraint on it would measure
	// the scheduler pods against the API's.
	rejected := obj.DeepCopy()
	rejected.Spec.Scheduler.Deployment.TopologySpreadConstraints = spreadOver(
		naming.SelectorLabels(novaAppName, nova.Name))

	_, err = (&novav1alpha1.NovaWebhook{}).ValidateCreate(context.Background(), rejected)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("spec.scheduler.deployment.topologySpreadConstraints"))
}

// spreadOver returns one topology-spread constraint selecting the given labels.
func spreadOver(labels map[string]string) []corev1.TopologySpreadConstraint {
	return []corev1.TopologySpreadConstraint{{
		MaxSkew:           1,
		TopologyKey:       "kubernetes.io/hostname",
		WhenUnsatisfiable: corev1.ScheduleAnyway,
		LabelSelector:     &metav1.LabelSelector{MatchLabels: labels},
	}}
}

// TestReconcileDeployment_CreatesWorkloadAndWaitsForRollout covers the first
// pass: all three objects are projected, and the condition reports the rollout
// the CR is waiting on rather than an endpoint nothing serves yet.
func TestReconcileDeployment_CreatesWorkloadAndWaitsForRollout(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	nova := validNova()
	r := newNovaTestReconciler(nova)

	res, err := r.reconcileDeployment(ctx, r.Client, nova, workloadArtifacts(), workloadTestDigests())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
	g.Expect(r.Get(ctx, objectKey(nova.Name), &appsv1.Deployment{})).To(Succeed())
	g.Expect(r.Get(ctx, objectKey(nova.Name), &corev1.Service{})).To(Succeed())
	g.Expect(r.Get(ctx, objectKey(nova.Name), &policyv1.PodDisruptionBudget{})).To(Succeed())

	cond := novaCondition(nova, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonWaitingForDeployment))
	g.Expect(nova.Status.Endpoint).To(BeEmpty(),
		"the endpoint is only advertised once the Deployment is available")
}

// TestReconcileDeployment_ReadyStampsTheEndpoint pins the URL clients read off
// the CR: the gateway hostname while the API is exposed through one, and the
// cluster-local Service address otherwise.
func TestReconcileDeployment_ReadyStampsTheEndpoint(t *testing.T) {
	ctx := context.Background()

	t.Run("behind a gateway", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := validNova()
		r := newNovaTestReconciler(nova, readyAPIDeployment(nova))

		res, err := r.reconcileDeployment(ctx, r.Client, nova, workloadArtifacts(), workloadDigests{})

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.IsZero()).To(BeTrue())
		cond := novaCondition(nova, "DeploymentReady")
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(cond.Reason).To(Equal(conditionReasonDeploymentReady))
		g.Expect(nova.Status.Endpoint).To(Equal("https://nova.example.com/"))
	})

	t.Run("without one", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := validNova()
		nova.Spec.Gateway = nil
		r := newNovaTestReconciler(nova, readyAPIDeployment(nova))

		_, err := r.reconcileDeployment(ctx, r.Client, nova, workloadArtifacts(), workloadDigests{})

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(nova.Status.Endpoint).To(Equal("http://nova.openstack.svc.cluster.local:8774"))
		g.Expect(nova.Status.Endpoint).To(Equal(internalNovaURL(nova)))
	})
}

// TestRoles_NotReadyUntilRolledOut covers the old-template replicas that keep a
// Deployment Available while its new template never becomes ready: every role
// reports False until every replica runs the current template, with the
// Deployment's own ProgressDeadlineExceeded once the rollout stalled, without
// holding up the steps behind it. The API still stamps the endpoint the old
// replicas serve.
func TestRoles_NotReadyUntilRolledOut(t *testing.T) {
	ctx, art := context.Background(), workloadArtifacts()
	stalled := appsv1.DeploymentCondition{
		Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse,
		Reason: conditionReasonProgressDeadlineExceeded, Message: `ReplicaSet "nova-abc" has timed out progressing.`,
	}
	for _, role := range []struct {
		condition, waiting string
		ready              func(*novav1alpha1.Nova) *appsv1.Deployment
		reconcile          func(*NovaReconciler, *novav1alpha1.Nova) (ctrl.Result, error)
	}{
		{"DeploymentReady", conditionReasonWaitingForDeployment, readyAPIDeployment, func(r *NovaReconciler, n *novav1alpha1.Nova) (ctrl.Result, error) {
			return r.reconcileDeployment(ctx, r.Client, n, art, workloadDigests{})
		}},
		{"MetadataReady", conditionReasonWaitingForMetadata, readyMetadataDeployment, func(r *NovaReconciler, n *novav1alpha1.Nova) (ctrl.Result, error) {
			return r.reconcileMetadata(ctx, r.Client, n, art, workloadDigests{})
		}},
		{"SchedulerReady", conditionReasonWaitingForScheduler, readySchedulerDeployment, func(r *NovaReconciler, n *novav1alpha1.Nova) (ctrl.Result, error) {
			return r.reconcileScheduler(ctx, r.Client, n, art, workloadDigests{}, testEgressPort)
		}},
		{"ConductorReady", conditionReasonWaitingForConductor, readyConductorDeployment, func(r *NovaReconciler, n *novav1alpha1.Nova) (ctrl.Result, error) {
			return r.reconcileConductor(ctx, r.Client, n, art, workloadDigests{}, testEgressPort)
		}},
		{"ConsoleProxyReady", conditionReasonWaitingForConsoleProxy, readyConsoleProxyDeployment, func(r *NovaReconciler, n *novav1alpha1.Nova) (ctrl.Result, error) {
			return r.reconcileConsoleProxy(ctx, r.Client, n, art, workloadDigests{})
		}},
	} {
		t.Run(role.condition, func(t *testing.T) {
			for _, stall := range []bool{false, true} {
				g := NewGomegaWithT(t)
				nova := validNova()
				deploy := role.ready(nova)
				deploy.Status.UpdatedReplicas--
				reason := HaveField("Reason", role.waiting)
				if stall {
					deploy.Status.Conditions = append(deploy.Status.Conditions, stalled)
					reason = And(HaveField("Reason", conditionReasonProgressDeadlineExceeded),
						HaveField("Message", ContainSubstring(stalled.Message)))
				}
				r := newNovaTestReconciler(nova, deploy)

				g.Expect(role.reconcile(r, nova)).To(BeZero())
				g.Expect(novaCondition(nova, role.condition)).To(And(HaveField("Status", metav1.ConditionFalse),
					HaveField("ObservedGeneration", nova.Generation), reason), "stalled=%t", stall)
				if role.condition == "DeploymentReady" {
					g.Expect(nova.Status.Endpoint).To(Equal(novaStatusEndpoint(nova)))
				}
			}
		})
	}
}

// TestReconcileDeployment_RollingUpdateHoldsUntilEveryRoleDrained covers the
// upgrade gate. The contract phase runs data migrations the old image has no
// code for, and nova spreads that code over five processes, so the flip to
// Contracting waits for every role rather than for the API alone.
func TestReconcileDeployment_RollingUpdateHoldsUntilEveryRoleDrained(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name   string
		mutate func(*appsv1.Deployment)
	}{
		{
			name: "a conductor replica still on the old template",
			mutate: func(deploy *appsv1.Deployment) {
				deploy.Status.UpdatedReplicas--
			},
		},
		{name: "a conductor still running the old image", mutate: onTheOldImage},
	}
	for _, tc := range cases {
		t.Run(tc.name+" holds the phase", func(t *testing.T) {
			g := NewGomegaWithT(t)
			nova := rollingUpdateNova()
			roles := readyRoleDeployments(nova)
			conductor, ok := roles[2].(*appsv1.Deployment)
			g.Expect(ok).To(BeTrue())
			tc.mutate(conductor)
			r := newNovaTestReconciler(append(roles, nova, readyAPIDeployment(nova))...)

			res, err := r.reconcileDeployment(ctx, r.Client, nova, workloadArtifacts(), workloadDigests{})

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
			g.Expect(nova.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseRollingUpdate))
			cond := novaCondition(nova, "DeploymentReady")
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(conditionReasonWaitingForDeployment))
			g.Expect(cond.Message).To(ContainSubstring("every role"))
			g.Expect(nova.Status.Endpoint).To(BeEmpty())
		})
	}

	t.Run("a surge pod on the API holds the phase", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := rollingUpdateNova()
		surging := readyAPIDeployment(nova)
		surging.Status.Replicas++
		r := newNovaTestReconciler(append(readyRoleDeployments(nova), nova, surging)...)

		res, err := r.reconcileDeployment(ctx, r.Client, nova, workloadArtifacts(), workloadDigests{})

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
		g.Expect(nova.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseRollingUpdate))
	})

	t.Run("every role drained advances to contracting", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := rollingUpdateNova()
		r := newNovaTestReconciler(append(readyRoleDeployments(nova), nova, readyAPIDeployment(nova))...)

		res, err := r.reconcileDeployment(ctx, r.Client, nova, workloadArtifacts(), workloadDigests{})

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueNextPass))
		g.Expect(nova.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseContracting))
		g.Expect(novaCondition(nova, "DeploymentReady").Status).To(Equal(metav1.ConditionTrue))
		g.Expect(nova.Status.Endpoint).To(BeEmpty(),
			"the endpoint is not stamped on the phase-flip pass")
		recorder, ok := r.Recorder.(*record.FakeRecorder)
		g.Expect(ok).To(BeTrue())
		g.Expect(collectEvents(recorder)).To(ContainElement(ContainSubstring("DeploymentRolloutComplete")))
	})
}

// TestReconcileDeployment_RollingUpdateIgnoresTheDisabledProxy covers the gate's
// role list: a Nova without a console proxy has no novncproxy Deployment, and
// waiting for one that is never projected would park the upgrade in the
// RollingUpdate phase forever.
func TestReconcileDeployment_RollingUpdateIgnoresTheDisabledProxy(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := rollingUpdateNova()
	nova.Spec.ConsoleProxy = novav1alpha1.NovaConsoleProxySpec{Enabled: ptr.To(false)}
	// The first three roles only: the proxy is switched off, so its step deleted
	// the Deployment the gate would otherwise look for.
	roles := readyRoleDeployments(nova)[:3]
	r := newNovaTestReconciler(append(roles, nova, readyAPIDeployment(nova))...)

	res, err := r.reconcileDeployment(context.Background(), r.Client, nova,
		workloadArtifacts(), workloadDigests{})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueNextPass))
	g.Expect(nova.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseContracting))
}

// TestReconcileDeployment_ApplyFailureWrapsTheError covers the error path: the
// step names the object it could not apply, so a pipeline error points at the
// Deployment, the Service or the budget rather than at the step in general. The
// three share one name, so only the kind in the message tells them apart.
func TestReconcileDeployment_ApplyFailureWrapsTheError(t *testing.T) {
	cases := []struct {
		kind string
		wrap string
	}{
		{kind: "Deployment", wrap: "ensuring Deployment:"},
		{kind: "Service", wrap: "ensuring Service:"},
		{kind: "PodDisruptionBudget", wrap: "ensuring PodDisruptionBudget:"},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			g := NewGomegaWithT(t)
			nova := validNova()
			boom := errors.New("admission webhook rejected the " + tc.kind)
			r := failingApplyReconciler(boom, tc.kind, nova.Name, nova)

			_, err := r.reconcileDeployment(context.Background(), r.Client, nova,
				workloadArtifacts(), workloadDigests{})

			g.Expect(err).To(MatchError(boom))
			g.Expect(err).To(MatchError(ContainSubstring(tc.wrap)))
			g.Expect(novaCondition(nova, "DeploymentReady")).To(BeNil(),
				"a failed apply reports no rollout the step never started")
		})
	}
}

// TestReconcileDeployment_RolloutGateReadFailureHoldsThePhase covers the read the
// upgrade gate makes of the other roles. A failed Get is not an absent
// Deployment: it must surface as an error naming the role, and it must not flip
// the phase to Contracting, which would run the contract migrations against
// processes nobody saw restart.
func TestReconcileDeployment_RolloutGateReadFailureHoldsThePhase(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := rollingUpdateNova()
	boom := errors.New("etcd unavailable")
	conductorKey := objectKey(conductorName(nova))
	c := novaFakeClientBuilder(append(readyRoleDeployments(nova), nova, readyAPIDeployment(nova))...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object,
				opts ...client.GetOption,
			) error {
				if _, ok := obj.(*appsv1.Deployment); ok && key == conductorKey {
					return boom
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	r := &NovaReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(20)}

	_, err := r.reconcileDeployment(context.Background(), r.Client, nova,
		workloadArtifacts(), workloadDigests{})

	g.Expect(err).To(MatchError(boom))
	g.Expect(err).To(MatchError(ContainSubstring(
		"fetching Deployment openstack/nova-conductor for the rollout gate:")))
	g.Expect(nova.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseRollingUpdate))
}

// TestNovaWorkloadVolumes_PerRoleItems covers the file layout each role sees.
// One ConfigMap carries the documents of all five, and oslo.config reads every
// file in a --config-dir, so the projection is what keeps a scheduler from
// taking over the console proxy's listen address.
func TestNovaWorkloadVolumes_PerRoleItems(t *testing.T) {
	cases := []struct {
		role       workloadRole
		configKeys []string
		overlayKey string
		overlayDir string
	}{
		{role: roleAPI, configKeys: []string{loggingINIDataKey, novaConfDataKey}},
		{
			role:       roleMetadata,
			configKeys: []string{loggingINIDataKey, metadataConfDataKey, novaConfDataKey},
		},
		{
			role:       roleScheduler,
			configKeys: []string{loggingINIDataKey, novaConfDataKey},
			overlayKey: schedulerConfDataKey,
			overlayDir: "/etc/nova/scheduler.conf.d",
		},
		{
			role:       roleConductor,
			configKeys: []string{loggingINIDataKey, novaConfDataKey},
			overlayKey: conductorConfDataKey,
			overlayDir: "/etc/nova/conductor.conf.d",
		},
		{
			role:       roleConsoleProxy,
			configKeys: []string{loggingINIDataKey, novaConfDataKey},
			overlayKey: novncproxyConfDataKey,
			overlayDir: "/etc/nova/novncproxy.conf.d",
		},
	}

	for _, tc := range cases {
		t.Run(string(tc.role), func(t *testing.T) {
			g := NewGomegaWithT(t)
			volumes, mounts := novaWorkloadVolumes(validNova(), workloadArtifacts(), tc.role)

			config := volumes[0]
			g.Expect(config.Name).To(Equal(configVolumeName))
			g.Expect(config.ConfigMap.Name).To(Equal("nova-config-abc123"))
			g.Expect(keyPaths(config.ConfigMap.Items)).To(Equal(tc.configKeys))
			g.Expect(mounts[0]).To(Equal(corev1.VolumeMount{
				Name: configVolumeName, MountPath: novaConfigDir, ReadOnly: true,
			}))
			if tc.role != roleMetadata {
				g.Expect(keyPaths(config.ConfigMap.Items)).NotTo(ContainElement(metadataConfDataKey),
					"the shared secret's front end is the only reader of the metadata overlay")
			}

			names := make([]string, 0, len(volumes))
			for _, volume := range volumes {
				names = append(names, volume.Name)
			}
			if tc.overlayKey == "" {
				g.Expect(names).To(Equal([]string{configVolumeName, stateVolumeName, tmpVolumeName}))
				return
			}

			overlay := volumes[1]
			g.Expect(overlay.Name).To(Equal(string(tc.role) + "-overlay"))
			g.Expect(overlay.ConfigMap.Name).To(Equal("nova-config-abc123"))
			g.Expect(overlay.ConfigMap.Items).To(Equal([]corev1.KeyToPath{
				{Key: tc.overlayKey, Path: tc.overlayKey},
			}), "the overlay directory holds one role's options and nothing else")
			g.Expect(mounts[1]).To(Equal(corev1.VolumeMount{
				Name: overlay.Name, MountPath: tc.overlayDir, ReadOnly: true,
			}))
		})
	}

	t.Run("a render without logging.ini projects none", func(t *testing.T) {
		g := NewGomegaWithT(t)
		volumes, _ := novaWorkloadVolumes(validNova(), textLoggingArtifacts(), roleAPI)

		g.Expect(keyPaths(volumes[0].ConfigMap.Items)).To(Equal([]string{novaConfDataKey}))
	})

	t.Run("the scratch directories are shared by every role", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, mounts := novaWorkloadVolumes(validNova(), workloadArtifacts(), roleAPI)

		g.Expect(mounts[1]).To(Equal(corev1.VolumeMount{
			Name: stateVolumeName, MountPath: novaStatePath,
		}))
		g.Expect(mounts[2]).To(Equal(corev1.VolumeMount{
			Name: tmpVolumeName, MountPath: tmpMountPath,
		}))
	})
}

// keyPaths returns the keys of a ConfigMap projection, in projection order.
func keyPaths(items []corev1.KeyToPath) []string {
	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Key)
	}
	return keys
}

// TestNovaWorkloadVolumes_TLSProjections covers the three optional mounts: each
// exists only while its spec block does, and the broker's CA bundle is renamed
// to the file name the rendered ssl_ca_file option points at.
func TestNovaWorkloadVolumes_TLSProjections(t *testing.T) {
	g := NewGomegaWithT(t)
	plain, plainMounts := novaWorkloadVolumes(validNova(), workloadArtifacts(), roleAPI)
	for _, volume := range plain {
		g.Expect(volume.Name).NotTo(BeElementOf(apiDBTLSVolumeName, cellDBTLSVolumeName, rabbitmqCAVolumeName),
			"no projection exists while its spec block does not")
	}
	g.Expect(plainMounts).To(HaveLen(3))

	volumes, mounts := novaWorkloadVolumes(tlsNova(), workloadArtifacts(), roleAPI)
	names := make([]string, 0, len(volumes))
	for _, volume := range volumes {
		names = append(names, volume.Name)
	}
	g.Expect(names).To(Equal([]string{
		configVolumeName, stateVolumeName, tmpVolumeName,
		apiDBTLSVolumeName, cellDBTLSVolumeName, rabbitmqCAVolumeName,
	}), "a process reads both schemas, so both keypairs are projected")

	ca := volumes[len(volumes)-1]
	g.Expect(ca.Secret.SecretName).To(Equal(testMessagingCASecret))
	g.Expect(ca.Secret.Items).To(Equal([]corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}))
	g.Expect(mounts[len(mounts)-1]).To(Equal(corev1.VolumeMount{
		Name: rabbitmqCAVolumeName, MountPath: rabbitmqCAMountPath, ReadOnly: true,
	}))
	g.Expect(rabbitmqCAFilePath).To(Equal(rabbitmqCAMountPath + "/ca.crt"))

	// The fixture stores the bundle under ca.crt already, so only a different key
	// shows the projection renaming it: a bundle mounted under its own key would
	// leave ssl_ca_file pointing at a file that does not exist.
	t.Run("the CA bundle is renamed to the configured file", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := novaWithMessagingTLS()
		nova.Spec.Messaging.TLS.CABundleSecretRef.Key = "bundle.pem"

		volumes, _ := novaWorkloadVolumes(nova, workloadArtifacts(), roleAPI)
		ca := volumes[len(volumes)-1]
		g.Expect(ca.Name).To(Equal(rabbitmqCAVolumeName))
		g.Expect(ca.Secret.SecretName).To(Equal(testMessagingCASecret))
		g.Expect(ca.Secret.Items).To(Equal([]corev1.KeyToPath{{Key: "bundle.pem", Path: "ca.crt"}}))
	})
}

// TestNovaPodAnnotations covers the rollout triggers: a digest the upstream step
// could not compute leaves its annotation off rather than stamping an empty
// value, which would roll every pod the moment the credential appears.
func TestNovaPodAnnotations(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(novaPodAnnotations(workloadDigests{})).To(BeNil(),
		"a template with no digest at all carries no annotations")
	g.Expect(novaPodAnnotations(workloadDigests{cellDSN: "celldsn2"})).To(Equal(map[string]string{
		dbConnectionHashAnnotation: "celldsn2",
	}))
	g.Expect(novaPodAnnotations(workloadTestDigests())).To(Equal(map[string]string{
		apiDBConnectionHashAnnotation: "apidsn1",
		dbConnectionHashAnnotation:    "celldsn2",
		authTokenHashAnnotation:       "auth3",
		transportURLHashAnnotation:    "bus4",
	}), "the metadata secret is not read by the API")

	rotated := workloadTestDigests()
	rotated.apiDSN = "apidsn9"
	g.Expect(novaPodAnnotations(rotated)).NotTo(Equal(novaPodAnnotations(workloadTestDigests())),
		"a rotated credential must change the template")
	g.Expect(novaPodAnnotations(workloadTestDigests())).To(Equal(novaPodAnnotations(workloadTestDigests())),
		"an unchanged digest set must render the same template twice")
}

// TestNovaRPCPodAnnotations covers the extra stamps the non-API processes carry:
// the installed release for the four that cache their peers' RPC versions, and
// the metadata secret for the one front end that reads it.
func TestNovaRPCPodAnnotations(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()

	g.Expect(novaRPCPodAnnotations(nova, workloadDigests{})).To(Equal(map[string]string{
		installedReleaseAnnotation: "2026.1",
	}), "a fresh install stamps spec.openStackRelease rather than an empty value")

	nova.Status.InstalledRelease = "2024.2"
	g.Expect(novaRPCPodAnnotations(nova, workloadDigests{cellDSN: "celldsn2"})).To(Equal(map[string]string{
		dbConnectionHashAnnotation: "celldsn2",
		installedReleaseAnnotation: "2024.2",
	}), "once the schema is installed, the marker is what the pods run against")

	g.Expect(novaRPCPodAnnotations(nova, workloadTestDigests())).NotTo(
		HaveKey(metadataSecretHashAnnotation),
		"only the metadata API reads the shared secret")
	g.Expect(novaMetadataPodAnnotations(nova, workloadTestDigests())).To(
		HaveKeyWithValue(metadataSecretHashAnnotation, "meta5"))
	g.Expect(novaMetadataPodAnnotations(nova, workloadDigests{})).NotTo(
		HaveKey(metadataSecretHashAnnotation),
		"a secret digest the credential step could not compute stamps nothing")
}

// TestPodTemplateAnnotationsPerRole covers which template carries the release
// stamp: the four processes that cache their peers' RPC versions do, and the API
// does not, because it rolled during the RollingUpdate phase already.
func TestPodTemplateAnnotationsPerRole(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()
	art := workloadArtifacts()
	digests := workloadTestDigests()

	api := buildAPIDeployment(nova, art, digests)
	g.Expect(api.Spec.Template.Annotations).NotTo(HaveKey(installedReleaseAnnotation))

	for name, deploy := range map[string]*appsv1.Deployment{
		"metadata":   buildMetadataDeployment(nova, art, digests),
		"scheduler":  buildSchedulerDeployment(nova, art, digests, testEgressPort),
		"conductor":  buildConductorDeployment(nova, art, digests, testEgressPort),
		"novncproxy": buildConsoleProxyDeployment(nova, art, digests),
	} {
		g.Expect(deploy.Spec.Template.Annotations).To(
			HaveKeyWithValue(installedReleaseAnnotation, "2026.1"), name)
	}
}

// TestUWSGIFrontEndsCarryAStartupProbe covers the cold start of the two HTTP
// front ends. Importing nova took 77 seconds on a CI node, and the startup probe
// carries a budget that outlasts it.
func TestUWSGIFrontEndsCarryAStartupProbe(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()
	art := workloadArtifacts()
	digests := workloadTestDigests()

	for name, tc := range map[string]struct {
		deploy *appsv1.Deployment
		port   int
	}{
		"api":      {buildAPIDeployment(nova, art, digests), 8774},
		"metadata": {buildMetadataDeployment(nova, art, digests), 8775},
	} {
		container := tc.deploy.Spec.Template.Spec.Containers[0]
		probe := container.StartupProbe
		g.Expect(probe).NotTo(BeNil(), name+" startup probe")
		g.Expect(probe.HTTPGet.Path).To(Equal("/"), name+" startup probe path")
		g.Expect(probe.HTTPGet.Port.IntValue()).To(Equal(tc.port), name+" startup probe port")
		g.Expect(probe.FailureThreshold*probe.PeriodSeconds).To(
			BeNumerically(">=", 300), name+" startup budget in seconds")
		g.Expect(probe.TimeoutSeconds).To(BeNumerically(">", 1),
			name+": a loading WSGI app holds a GET past the kubelet's 1s default")
	}
}

// TestUWSGIFrontEndsLivenessDoesNotWaitOnAWorker covers a busy running API.
// Under the random chaos run both uWSGI workers of nova-api waited on Glance
// behind a database partition, and later on a restarting broker; three GETs
// behind them 20 seconds apart restarted the container twice. The liveness
// probe only connects, which uWSGI's HTTP router accepts while every worker
// waits, and the readiness probe keeps the GET. The timeout stays below the
// period so probes never overlap.
func TestUWSGIFrontEndsLivenessDoesNotWaitOnAWorker(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()
	art := workloadArtifacts()
	digests := workloadTestDigests()

	for name, tc := range map[string]struct {
		deploy *appsv1.Deployment
		port   int
	}{
		"api":      {buildAPIDeployment(nova, art, digests), 8774},
		"metadata": {buildMetadataDeployment(nova, art, digests), 8775},
	} {
		container := tc.deploy.Spec.Template.Spec.Containers[0]
		probe := container.LivenessProbe
		g.Expect(probe).NotTo(BeNil(), name+" liveness probe")
		g.Expect(probe.HTTPGet).To(BeNil(), name+": a GET waits behind busy workers")
		g.Expect(probe.TCPSocket).NotTo(BeNil(), name+" liveness probe connects")
		g.Expect(probe.TCPSocket.Port.IntValue()).To(Equal(tc.port), name+" liveness probe port")
		g.Expect(probe.TimeoutSeconds).To(Equal(int32(10)), name+" liveness timeout")
		g.Expect(probe.TimeoutSeconds).To(BeNumerically("<", probe.PeriodSeconds),
			name+" liveness timeout below its period")
		g.Expect(container.ReadinessProbe.HTTPGet).NotTo(BeNil(),
			name+": readiness keeps the GET and sheds a saturated pod")
	}
}

// A request on a connection a MariaDB outage killed pins its worker for the TCP
// retransmit window unless pymysql bounds the socket, so the API container
// bounds both of its database connections by default. A user's own
// connection_parameters stays authoritative per section: oslo.config reads the
// environment before the file.
func TestAPIContainer_SocketTimeoutEnv(t *testing.T) {
	const (
		cellParameters = "OS_DATABASE__CONNECTION_PARAMETERS"
		apiParameters  = "OS_API_DATABASE__CONNECTION_PARAMETERS"
	)

	t.Run("the default bounds both database connections", func(t *testing.T) {
		g := NewGomegaWithT(t)

		env := buildAPIDeployment(validNova(), workloadArtifacts(), workloadTestDigests()).
			Spec.Template.Spec.Containers[0].Env

		g.Expect(len(env)).To(BeNumerically(">=", 2))
		g.Expect(env[len(env)-2:]).To(Equal([]corev1.EnvVar{
			{Name: cellParameters, Value: "connect_timeout=5&read_timeout=10&write_timeout=10"},
			{Name: apiParameters, Value: "connect_timeout=5&read_timeout=10&write_timeout=10"},
		}))
	})

	for _, tc := range []struct {
		section string
		dropped string
		kept    string
	}{
		{section: "database", dropped: cellParameters, kept: apiParameters},
		{section: apiDatabaseSection, dropped: apiParameters, kept: cellParameters},
	} {
		t.Run("a user-set connection_parameters in ["+tc.section+"] disables that variable alone", func(t *testing.T) {
			g := NewGomegaWithT(t)
			nova := validNova()
			nova.Spec.ExtraConfig = map[string]map[string]string{
				tc.section: {"connection_parameters": "read_timeout=60&write_timeout=60"},
			}

			names := envNames(buildAPIDeployment(nova, workloadArtifacts(), workloadTestDigests()).
				Spec.Template.Spec.Containers[0].Env)

			g.Expect(names).NotTo(ContainElement(tc.dropped))
			g.Expect(names).To(ContainElement(tc.kept))
		})
	}

	// The four non-HTTP roles stay unbounded: the conductor and the manage Jobs
	// run long statements a per-read cap would cut.
	for _, role := range []workloadRole{roleConductor, roleScheduler, roleConsoleProxy, roleManage} {
		t.Run(string(role)+" stays bare", func(t *testing.T) {
			g := NewGomegaWithT(t)

			g.Expect(envNames(novaWorkloadEnv(validNova(), role))).
				NotTo(ContainElement(HaveSuffix("__CONNECTION_PARAMETERS")))
		})
	}
}

// TestBuildAPIService_And_PDB covers the selectors: one Nova owns five kinds of
// Deployment, so the API Service and its budget must reach the API pods and
// nothing else.
func TestBuildAPIService_And_PDB(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()
	want := map[string]string{
		"app.kubernetes.io/name":      "nova",
		"app.kubernetes.io/instance":  "nova",
		"app.kubernetes.io/component": "api",
	}
	g.Expect(want).To(Equal(naming.APISelectorLabels("nova", nova.Name)))

	svc := buildAPIService(nova)
	g.Expect(svc.Spec.Selector).To(Equal(want))
	g.Expect(svc.Spec.Ports).To(HaveLen(1))
	g.Expect(svc.Spec.Ports[0].Port).To(Equal(novaAPIPort))
	g.Expect(svc.Spec.Ports[0].TargetPort.IntValue()).To(Equal(int(novaAPIPort)))

	pdb := buildPodDisruptionBudget(nova)
	g.Expect(pdb.Spec.Selector.MatchLabels).To(Equal(want))
	g.Expect(pdb.Spec.Selector.MatchExpressions).To(Equal(naming.ExcludeJobPods()),
		"Job pods carry no readiness probe, so counting them would raise disruptionsAllowed")

	deploy := buildAPIDeployment(nova, workloadArtifacts(), workloadDigests{})
	g.Expect(deploy.Spec.Selector.MatchLabels).To(Equal(want),
		"the five Deployments of one CR must not adopt each other's pods")
}

// TestNovaDeploymentsRolledOut covers the gate over the four non-API roles: an
// absent Deployment, one still on the old image and one whose rollout has not
// converged each keep the contract phase waiting.
func TestNovaDeploymentsRolledOut(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name   string
		mutate func([]client.Object) []client.Object
		want   bool
	}{
		{
			name:   "every role converged",
			mutate: func(objs []client.Object) []client.Object { return objs },
			want:   true,
		},
		{
			name:   "the metadata Deployment not projected yet",
			mutate: func(objs []client.Object) []client.Object { return objs[1:] },
		},
		{
			name: "a scheduler still on the old image",
			mutate: func(objs []client.Object) []client.Object {
				onTheOldImage(objs[1].(*appsv1.Deployment))
				return objs
			},
		},
		{
			name: "a conductor rollout that has not converged",
			mutate: func(objs []client.Object) []client.Object {
				objs[2].(*appsv1.Deployment).Status.ReadyReplicas = 0
				return objs
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			nova := rollingUpdateNova()
			r := newNovaTestReconciler(append(tc.mutate(readyRoleDeployments(nova)), nova)...)

			drained, err := novaDeploymentsRolledOut(ctx, r.Client, nova)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(drained).To(Equal(tc.want))
		})
	}

	t.Run("a disabled proxy is not waited for", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nova := rollingUpdateNova()
		nova.Spec.ConsoleProxy = novav1alpha1.NovaConsoleProxySpec{Enabled: ptr.To(false)}
		r := newNovaTestReconciler(append(readyRoleDeployments(nova)[:3], nova)...)

		drained, err := novaDeploymentsRolledOut(ctx, r.Client, nova)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(drained).To(BeTrue())
	})
}

// TestNovaStatusEndpoint pins the two shapes of the advertised endpoint against
// the cluster-local URL the health check dials.
func TestNovaStatusEndpoint(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()

	g.Expect(novaStatusEndpoint(nova)).To(Equal("https://nova.example.com/"))

	nova.Spec.Gateway = nil
	g.Expect(novaStatusEndpoint(nova)).To(Equal("http://nova.openstack.svc.cluster.local:8774"))
}

// TestBuildAPIDeployment_RendersResourceDefaults verifies that an admitted CR
// whose spec.api.deployment.resources names nothing renders a 70m CPU request,
// no CPU limit, and a memory request and limit sized from spec.api.uwsgi: 912Mi
// at the default counts (two processes of DefaultAPIUWSGIThreads threads),
// 1808Mi at four processes, 720Mi at a stored threads: 1, and still 912Mi when
// only spec.metadata.uwsgi moves.
func TestBuildAPIDeployment_RendersResourceDefaults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(nova *novav1alpha1.Nova)
		want   string
	}{
		{name: "default uWSGI counts", mutate: func(*novav1alpha1.Nova) {}, want: "912Mi"},
		{
			name:   "four API processes",
			mutate: func(nova *novav1alpha1.Nova) { nova.Spec.API.UWSGI.Processes = 4 },
			want:   "1808Mi",
		},
		{
			name:   "stored one API thread",
			mutate: func(nova *novav1alpha1.Nova) { nova.Spec.API.UWSGI.Threads = 1 },
			want:   "720Mi",
		},
		{
			name:   "four metadata processes",
			mutate: func(nova *novav1alpha1.Nova) { nova.Spec.Metadata.UWSGI.Processes = 4 },
			want:   "912Mi",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			nova := validNova()
			tc.mutate(nova)

			deploy := buildAPIDeployment(nova, workloadArtifacts(), workloadDigests{})

			g.Expect(deploy.Spec.Template.Spec.Containers[0].Resources).To(Equal(testutil.RenderedResourceDefaults(tc.want)))
		})
	}
}

// TestBuildPodDisruptionBudget_FollowsTheHPAMinimum pins the budget to the
// lower replica bound: an autoscaler that may scale three configured replicas
// down to one pod gets maxUnavailable=1, because minAvailable=1 would refuse
// every eviction of that last pod and stall a node drain. Without autoscaling
// the three replicas keep minAvailable=1.
func TestBuildPodDisruptionBudget_FollowsTheHPAMinimum(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()
	nova.Spec.API.Deployment.Replicas = 3
	nova.Spec.Autoscaling = &novav1alpha1.AutoscalingSpec{
		MinReplicas:          ptr.To(int32(1)),
		MaxReplicas:          5,
		TargetCPUUtilization: ptr.To(int32(80)),
	}

	pdb := buildPodDisruptionBudget(nova)
	g.Expect(pdb.Spec.MaxUnavailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(pdb.Spec.MinAvailable).To(BeNil())

	nova.Spec.Autoscaling = nil
	pdb = buildPodDisruptionBudget(nova)
	g.Expect(pdb.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(pdb.Spec.MaxUnavailable).To(BeNil())
}

// TestBuildPodDisruptionBudget_HonorsSpecBudget pins spec.podDisruptionBudget:
// a set budget is rendered as written, an unset one keeps the default rule,
// and one that allows no eviction at the lower replica bound (only a resource
// admitted without the webhook carries it) falls back to the default rule. The
// selector is the same in all three cases.
func TestBuildPodDisruptionBudget_HonorsSpecBudget(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()
	nova.Spec.API.Deployment.Replicas = 3
	unset := buildPodDisruptionBudget(nova)
	g.Expect(unset.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(unset.Spec.MaxUnavailable).To(BeNil())

	nova.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1))}
	set := buildPodDisruptionBudget(nova)
	g.Expect(set.Spec.MaxUnavailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(set.Spec.MinAvailable).To(BeNil())
	g.Expect(set.Spec.Selector).To(Equal(unset.Spec.Selector))

	nova.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(3))}
	blocking := buildPodDisruptionBudget(nova)
	g.Expect(blocking.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(blocking.Spec.MaxUnavailable).To(BeNil())
	g.Expect(blocking.Spec.Selector).To(Equal(unset.Spec.Selector))
}

// TestNovaWorkloads_ImagePullPolicy pins the pull policy of every container and init
// container of every workload the operator renders from spec.image:
// the host discovery Job included, which runs the live API image; a tag without pullPolicy resolves to Always, a digest to IfNotPresent,
// and an explicit pullPolicy wins over both.
func TestNovaWorkloads_ImagePullPolicy(t *testing.T) {
	podSpecs := func(o *novav1alpha1.Nova) map[string]corev1.PodSpec {
		return map[string]corev1.PodSpec{
			"api":            buildAPIDeployment(o, workloadArtifacts(), workloadDigests{}).Spec.Template.Spec,
			"scheduler":      buildSchedulerDeployment(o, workloadArtifacts(), workloadDigests{}, testEgressPort).Spec.Template.Spec,
			"conductor":      buildConductorDeployment(o, workloadArtifacts(), workloadDigests{}, testEgressPort).Spec.Template.Spec,
			"metadata":       buildMetadataDeployment(o, workloadArtifacts(), workloadDigests{}).Spec.Template.Spec,
			"console-proxy":  buildConsoleProxyDeployment(o, workloadArtifacts(), workloadDigests{}).Spec.Template.Spec,
			"db-archive":     dbArchiveCronJob(o, workloadArtifacts()).Spec.JobTemplate.Spec.Template.Spec,
			"db-sync":        database.SyncJob(novaJobSetParams(o, testConfigMapName)).Spec.Template.Spec,
			"db-expand":      database.BuildJob(novaJobSetParams(o, testConfigMapName), o.Spec.Image.Repository+":2026.2", "db-expand", nil, 4).Spec.Template.Spec,
			"discover-hosts": hostDiscoveryJob(o, testNovaConfigMap, "ghcr.io/c5c3/nova:running").Spec.Template.Spec,
		}
	}

	for _, tc := range []struct {
		name   string
		mutate func(*commonv1.ImageSpec)
		want   corev1.PullPolicy
	}{
		{name: "tag without pullPolicy", mutate: func(*commonv1.ImageSpec) {}, want: corev1.PullAlways},
		{
			name:   "digest without pullPolicy",
			mutate: func(i *commonv1.ImageSpec) { i.Tag, i.Digest = "", "sha256:"+strings.Repeat("a", 64) },
			want:   corev1.PullIfNotPresent,
		},
		{name: "explicit pullPolicy Never", mutate: func(i *commonv1.ImageSpec) { i.PullPolicy = corev1.PullNever }, want: corev1.PullNever},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			o := defaulted(validNova())
			tc.mutate(&o.Spec.Image)

			specs := podSpecs(o)
			g.Expect(specs).To(HaveLen(9))
			for name, spec := range specs {
				containers := append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...)
				g.Expect(containers).NotTo(BeEmpty(), name)
				for _, c := range containers {
					g.Expect(c.ImagePullPolicy).To(Equal(tc.want), "%s/%s", name, c.Name)
				}
			}
		})
	}
}

// TestNovaUWSGICommand_ThreadDefaults pins the thread count of both front ends:
// a block without threads renders the front end's own default, and a stored
// threads: 1, which an earlier webhook wrote into every Nova, renders one
// thread.
func TestNovaUWSGICommand_ThreadDefaults(t *testing.T) {
	threadsOf := func(command []string) string {
		for i, arg := range command[:len(command)-1] {
			if arg == "--threads" {
				return command[i+1]
			}
		}
		return ""
	}
	webhookBlock := func() *novav1alpha1.UWSGISpec {
		return &novav1alpha1.UWSGISpec{Processes: 2, HTTPKeepAlive: ptr.To(true)}
	}
	stored := func() *novav1alpha1.UWSGISpec {
		return &novav1alpha1.UWSGISpec{Processes: 2, Threads: 1}
	}
	for _, tc := range []struct {
		name   string
		mutate func(*novav1alpha1.Nova)
		build  func(*novav1alpha1.Nova) *appsv1.Deployment
		want   string
	}{
		{
			name:   "API, webhook-created block",
			mutate: func(n *novav1alpha1.Nova) { n.Spec.API.UWSGI = webhookBlock() },
			build: func(n *novav1alpha1.Nova) *appsv1.Deployment {
				return buildAPIDeployment(n, workloadArtifacts(), workloadDigests{})
			},
			want: "4",
		},
		{
			name:   "API, absent block",
			mutate: func(n *novav1alpha1.Nova) { n.Spec.API.UWSGI = nil },
			build: func(n *novav1alpha1.Nova) *appsv1.Deployment {
				return buildAPIDeployment(n, workloadArtifacts(), workloadDigests{})
			},
			want: "4",
		},
		{
			name:   "API, stored one thread",
			mutate: func(n *novav1alpha1.Nova) { n.Spec.API.UWSGI = stored() },
			build: func(n *novav1alpha1.Nova) *appsv1.Deployment {
				return buildAPIDeployment(n, workloadArtifacts(), workloadDigests{})
			},
			want: "1",
		},
		{
			name:   "metadata, webhook-created block",
			mutate: func(n *novav1alpha1.Nova) { n.Spec.Metadata.UWSGI = webhookBlock() },
			build: func(n *novav1alpha1.Nova) *appsv1.Deployment {
				return buildMetadataDeployment(n, workloadArtifacts(), workloadDigests{})
			},
			want: "4",
		},
		{
			name:   "metadata, stored one thread",
			mutate: func(n *novav1alpha1.Nova) { n.Spec.Metadata.UWSGI = stored() },
			build: func(n *novav1alpha1.Nova) *appsv1.Deployment {
				return buildMetadataDeployment(n, workloadArtifacts(), workloadDigests{})
			},
			want: "1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			nova := validNova()
			tc.mutate(nova)

			g.Expect(threadsOf(tc.build(nova).Spec.Template.Spec.Containers[0].Command)).To(Equal(tc.want))
		})
	}
}
