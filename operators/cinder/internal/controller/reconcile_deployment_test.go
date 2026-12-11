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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/naming"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
)

// workloadCinder is the fixture the workload steps run against: the shared
// Cinder with the four Deployment blocks the defaulting webhook materializes
// (one replica and Recreate on the two single-writer services, the raised backup
// memory limit). Running the real defaulter rather than restating its output
// keeps these tests describing a CR admission can actually produce.
func workloadCinder() *cinderv1alpha1.Cinder {
	return defaulted(validCinder())
}

// defaulted runs the real defaulting webhook over a fixture, so the workload
// tests describe a CR admission can actually produce instead of restating the
// webhook's output beside it.
func defaulted(cinder *cinderv1alpha1.Cinder) *cinderv1alpha1.Cinder {
	if err := (&cinderv1alpha1.CinderWebhook{}).Default(context.Background(), cinder); err != nil {
		panic("defaulting the workload fixture: " + err.Error())
	}
	return cinder
}

// workloadArtifacts stands in for what reconcileConfig hands the workload steps:
// a rendered config ConfigMap carrying the two always-present files plus the
// policy override, so the tests see a key the config volume selects and one
// (scheduler.conf) it must leave out.
func workloadArtifacts() configArtifacts {
	return configArtifacts{
		configMapName: "cinder-config-abc123",
		dataKeys:      []string{cinderConfDataKey, policyYAMLDataKey, schedulerConfDataKey},
	}
}

// workloadTestDigests are the three content digests the credential steps return.
func workloadTestDigests() workloadDigests {
	return workloadDigests{dsn: "dsn123", authToken: "auth456", transport: "bus789"}
}

// testEgressPort is the broker port the messaging step resolves, threaded into
// the readiness probe of the three bus processes.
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

// readyCinderDeployment returns the API Deployment the step builds, with the
// status of a completed rollout.
func readyCinderDeployment(cinder *cinderv1alpha1.Cinder) *appsv1.Deployment {
	return markDeploymentRolledOut(buildCinderDeployment(cinder, workloadArtifacts(), workloadDigests{}, 0))
}

// failingApplyReconciler builds a reconciler whose apply of the named kind and
// object fails, so the wrapping of the error can be asserted.
func failingApplyReconciler(boom error, kind, name string, objs ...client.Object) *CinderReconciler {
	c := cinderFakeClientBuilder(objs...).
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
	return &CinderReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(20)}
}

// rollingUpdateCinder returns the workload fixture mid-upgrade, parked in the
// RollingUpdate phase every workload step gates on.
func rollingUpdateCinder() *cinderv1alpha1.Cinder {
	return defaulted(upgradingCinder(commonv1.UpgradePhaseRollingUpdate))
}

// The API Deployment records the cap sizing its spec and the attached backends
// compute, on the object and not the pod template. The Recreate fleets
// (cinder-volume and backup) hold no rollout reserve and are not counted, so
// they record none.
func TestBuildCinderDeployment_StampsTheConnectionCapSizing(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := workloadCinder()

	api := buildCinderDeployment(cinder, workloadArtifacts(), workloadDigests{}, 2)
	g.Expect(api.Annotations).To(HaveKeyWithValue(deployment.SQLConnectionCapAnnotation, "112"))
	g.Expect(api.Spec.Template.Annotations).NotTo(HaveKey(deployment.SQLConnectionCapAnnotation))

	volume := buildVolumeDeployment(cinder, testBackendProjection("nfs"), workloadArtifacts(), workloadDigests{}, testEgressPort)
	g.Expect(volume.Annotations).NotTo(HaveKey(deployment.SQLConnectionCapAnnotation))
	backup := buildBackupDeployment(cinder, testBackupProjection(), []backendProjection{testBackendProjection("nfs")},
		workloadArtifacts(), workloadDigests{}, testEgressPort)
	g.Expect(backup.Annotations).NotTo(HaveKey(deployment.SQLConnectionCapAnnotation))
}

// TestTopologySpreadSelectorsMatchTheDeployments feeds the pod selector of every
// Deployment the operator builds back into the validating webhook as a
// topologySpreadConstraints selector. The webhook demands exact equality with
// the block's selector labels, so one it rejects would leave the field unusable:
// the only accepted value would be a selector no Deployment carries.
//
// The volume block is the exception, and the assertion inverts there. One
// Deployment is projected per attached backend, each pinned to a single replica
// and narrowed by its own "volume-<backend>" component, so a selector that
// matches all of them matches the API, scheduler and backup pods too. The block
// takes no constraint at all rather than one measuring a volume pod against pods
// it does not control.
func TestTopologySpreadSelectorsMatchTheDeployments(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := workloadCinder()
	art := workloadArtifacts()

	api := buildCinderDeployment(cinder, art, workloadDigests{}, 0)
	scheduler := buildSchedulerDeployment(cinder, art, workloadDigests{}, testEgressPort, 0)
	volume := buildVolumeDeployment(cinder, testBackendProjection("nfs"), art, workloadDigests{}, testEgressPort)
	backup := buildBackupDeployment(cinder, testBackupProjection(), nil, art, workloadDigests{}, testEgressPort)

	obj := cinder.DeepCopy()
	obj.Spec.API.Deployment.TopologySpreadConstraints = spreadOver(api.Spec.Selector.MatchLabels)
	obj.Spec.Scheduler.Deployment.TopologySpreadConstraints = spreadOver(scheduler.Spec.Selector.MatchLabels)
	obj.Spec.Backup.Deployment.TopologySpreadConstraints = spreadOver(backup.Spec.Selector.MatchLabels)

	_, err := (&cinderv1alpha1.CinderWebhook{}).ValidateCreate(context.Background(), obj)
	g.Expect(err).NotTo(HaveOccurred(),
		"the webhook must accept the selector of the Deployment each block configures")

	// Neither one projected Deployment's own selector nor the wider name+instance
	// pair every volume pod shares buys a constraint on the volume block.
	for name, labels := range map[string]map[string]string{
		"one projected Deployment's own selector": volume.Spec.Selector.MatchLabels,
		"the pair every volume pod shares":        selectorLabels(cinder),
	} {
		rejected := obj.DeepCopy()
		rejected.Spec.Volume.Deployment.TopologySpreadConstraints = spreadOver(labels)

		_, err := (&cinderv1alpha1.CinderWebhook{}).ValidateCreate(context.Background(), rejected)
		g.Expect(err).To(HaveOccurred(),
			"the volume block must take no topology-spread constraint, not even "+name)
		g.Expect(err.Error()).To(ContainSubstring("spec.volume.deployment.topologySpreadConstraints"))
	}

	// The empty list stays legal: it selects nothing and only switches the
	// injected per-Deployment defaults off.
	optedOut := obj.DeepCopy()
	optedOut.Spec.Volume.Deployment.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{}

	_, err = (&cinderv1alpha1.CinderWebhook{}).ValidateCreate(context.Background(), optedOut)
	g.Expect(err).NotTo(HaveOccurred(),
		"an empty list must stay accepted, or the injected defaults cannot be switched off")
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
	cinder := workloadCinder()
	r := newCinderTestReconciler(cinder)

	res, err := r.reconcileDeployment(ctx, r.Client, cinder, workloadArtifacts(), workloadTestDigests(), 0)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
	g.Expect(r.Get(ctx, objectKey(cinder.Name), &appsv1.Deployment{})).To(Succeed())
	g.Expect(r.Get(ctx, objectKey(cinder.Name), &corev1.Service{})).To(Succeed())
	g.Expect(r.Get(ctx, objectKey(cinder.Name), &policyv1.PodDisruptionBudget{})).To(Succeed())

	cond := cinderCondition(cinder, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonWaitingForDeployment))
	g.Expect(cinder.Status.Endpoint).To(BeEmpty(),
		"the endpoint is only advertised once the Deployment is available")
}

// TestReconcileDeployment_ReadyStampsTheEndpoint pins the URL clients read off
// the CR: the cluster-local Service address on the API port.
func TestReconcileDeployment_ReadyStampsTheEndpoint(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := workloadCinder()
	r := newCinderTestReconciler(cinder, readyCinderDeployment(cinder))

	res, err := r.reconcileDeployment(context.Background(), r.Client, cinder,
		workloadArtifacts(), workloadDigests{}, 0)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	cond := cinderCondition(cinder, "DeploymentReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonDeploymentReady))
	g.Expect(cinder.Status.Endpoint).To(Equal("http://cinder.openstack.svc.cluster.local:8776"))
	g.Expect(cinder.Status.Endpoint).To(Equal(internalCinderURL(cinder)))
}

// TestReconcileDeployment_ReadyWaitsForTheWholeRollout pins that the API's
// DeploymentReady does not take an old replica that still serves for a finished
// update: a rollout with a replica left on the previous template waits, and one
// that ran out of its progress deadline reports the deadline.
func TestReconcileDeployment_ReadyWaitsForTheWholeRollout(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		name := "an old replica still serving"
		if deadline {
			name = "a progress deadline exceeded"
		}
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cinder := workloadCinder()
			deploy := readyCinderDeployment(cinder)
			wantReason := conditionReasonWaitingForDeployment
			if deadline {
				wantReason = "ProgressDeadlineExceeded"
				deploy.Status.Conditions = append(deploy.Status.Conditions, appsv1.DeploymentCondition{
					Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse,
					Reason: wantReason, Message: "ReplicaSet has timed out progressing",
				})
			} else {
				deploy.Status.UpdatedReplicas--
			}
			r := newCinderTestReconciler(cinder, deploy)

			res, err := r.reconcileDeployment(context.Background(), r.Client, cinder,
				workloadArtifacts(), workloadDigests{}, 0)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
			cond := cinderCondition(cinder, "DeploymentReady")
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(wantReason))
			g.Expect(cinder.Status.Endpoint).To(BeEmpty(), "an unfinished rollout stamps no endpoint")
		})
	}
}

// TestReconcileDeployment_ApplyFailureWrapsTheError covers the error path: the
// step names the object it could not apply, so a pipeline error points at the
// Deployment rather than at the step in general.
func TestReconcileDeployment_ApplyFailureWrapsTheError(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := workloadCinder()
	boom := errors.New("admission webhook rejected the Deployment")
	r := failingApplyReconciler(boom, "Deployment", cinder.Name, cinder)

	_, err := r.reconcileDeployment(context.Background(), r.Client, cinder,
		workloadArtifacts(), workloadDigests{}, 0)

	g.Expect(err).To(MatchError(boom))
	g.Expect(err).To(MatchError(ContainSubstring("ensuring Deployment:")))
}

// TestReconcileDeployment_RollingUpdateHoldsUntilTheImageIsDrained covers the
// upgrade gate. The surge-tolerant readiness turns true while old-image pods
// still serve, and the contract phase runs migrations those pods have no code
// for, so the flip to Contracting has to wait for the rollout to converge.
func TestReconcileDeployment_RollingUpdateHoldsUntilTheImageIsDrained(t *testing.T) {
	ctx := context.Background()

	t.Run("a surge pod still running holds the phase", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := rollingUpdateCinder()
		// Ready by the surge-tolerant measure, not converged: one old-image pod is
		// still counted and not yet updated.
		surging := readyCinderDeployment(cinder)
		surging.Status.Replicas++
		r := newCinderTestReconciler(cinder, surging)

		res, err := r.reconcileDeployment(ctx, r.Client, cinder, workloadArtifacts(), workloadDigests{}, 0)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
		g.Expect(cinder.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseRollingUpdate))
		cond := cinderCondition(cinder, "DeploymentReady")
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(conditionReasonWaitingForDeployment))
		g.Expect(cinder.Status.Endpoint).To(BeEmpty())
	})

	t.Run("a drained rollout advances to contracting", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := rollingUpdateCinder()
		r := newCinderTestReconciler(cinder, readyCinderDeployment(cinder))

		res, err := r.reconcileDeployment(ctx, r.Client, cinder, workloadArtifacts(), workloadDigests{}, 0)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueNextPass))
		g.Expect(cinder.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseContracting))
		cond := cinderCondition(cinder, "DeploymentReady")
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(cinder.Status.Endpoint).To(BeEmpty(),
			"the endpoint is not stamped on the phase-flip pass")
		recorder, ok := r.Recorder.(*record.FakeRecorder)
		g.Expect(ok).To(BeTrue())
		g.Expect(collectEvents(recorder)).To(ContainElement(ContainSubstring("DeploymentRolloutComplete")))
	})
}

// TestCinderWorkloadVolumes covers the file layout every process shares: the
// config mount names the rendered keys one by one and leaves the scheduler
// overlay out, because oslo.config reads every file in a --config-dir and a pod
// that saw it would register under the scheduler's host identity.
func TestCinderWorkloadVolumes(t *testing.T) {
	g := NewGomegaWithT(t)
	volumes, mounts := cinderWorkloadVolumes(workloadCinder(), workloadArtifacts())

	names := make([]string, 0, len(volumes))
	for _, volume := range volumes {
		names = append(names, volume.Name)
	}
	g.Expect(names).To(Equal([]string{configVolumeName, stateVolumeName, tmpVolumeName}))

	g.Expect(volumes[0].ConfigMap.Name).To(Equal("cinder-config-abc123"))
	g.Expect(volumes[0].ConfigMap.Items).To(Equal([]corev1.KeyToPath{
		{Key: cinderConfDataKey, Path: cinderConfDataKey},
		{Key: policyYAMLDataKey, Path: policyYAMLDataKey},
	}), "scheduler.conf belongs to the scheduler alone")

	g.Expect(mounts[0].MountPath).To(Equal(cinderConfigDir))
	g.Expect(mounts[0].ReadOnly).To(BeTrue())
	g.Expect(mounts[1].MountPath).To(Equal(cinderStatePath))
	g.Expect(mounts[2].MountPath).To(Equal(tmpMountPath))
}

// TestCinderWorkloadVolumes_TLSProjections covers the two optional mounts: each
// exists only while its spec block does, and the CA bundle is renamed to the
// file name the rendered ssl_ca_file option points at.
func TestCinderWorkloadVolumes_TLSProjections(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*cinderv1alpha1.Cinder)
		volume  string
		mounted string
	}{
		{
			name: "database TLS",
			mutate: func(cinder *cinderv1alpha1.Cinder) {
				cinder.Spec.Database.TLS = &commonv1.DatabaseTLSSpec{
					Mode:                "verify-ca",
					CABundleSecretRef:   commonv1.SecretRefSpec{Name: "db-ca"},
					ClientCertSecretRef: commonv1.SecretRefSpec{Name: "db-client"},
				}
			},
			volume:  dbTLSVolumeName,
			mounted: dbTLSMountPath,
		},
		{
			name: "messaging TLS",
			mutate: func(cinder *cinderv1alpha1.Cinder) {
				cinder.Spec.Messaging.TLS = &commonv1.MessagingTLSSpec{
					CABundleSecretRef: commonv1.SecretRefSpec{Name: "rabbitmq-ca", Key: "bundle.pem"},
				}
			},
			volume:  rabbitmqCAVolumeName,
			mounted: rabbitmqCAMountPath,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cinder := workloadCinder()

			plain, _ := cinderWorkloadVolumes(cinder, workloadArtifacts())
			for _, volume := range plain {
				g.Expect(volume.Name).NotTo(Equal(tc.volume),
					"the projection must not exist while its spec block does not")
			}

			tc.mutate(cinder)
			volumes, mounts := cinderWorkloadVolumes(cinder, workloadArtifacts())
			g.Expect(volumes[len(volumes)-1].Name).To(Equal(tc.volume))
			g.Expect(mounts[len(mounts)-1]).To(Equal(corev1.VolumeMount{
				Name: tc.volume, MountPath: tc.mounted, ReadOnly: true,
			}))
		})
	}

	t.Run("the CA bundle is renamed to the configured file", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := workloadCinder()
		cinder.Spec.Messaging.TLS = &commonv1.MessagingTLSSpec{
			CABundleSecretRef: commonv1.SecretRefSpec{Name: "rabbitmq-ca", Key: "bundle.pem"},
		}

		volumes, _ := cinderWorkloadVolumes(cinder, workloadArtifacts())
		ca := volumes[len(volumes)-1]
		g.Expect(ca.Secret.SecretName).To(Equal("rabbitmq-ca"))
		g.Expect(ca.Secret.Items).To(Equal([]corev1.KeyToPath{{Key: "bundle.pem", Path: "ca.crt"}}))
		g.Expect(rabbitmqCAFilePath).To(Equal(rabbitmqCAMountPath + "/ca.crt"))
	})
}

// TestCinderPodAnnotations covers the rollout triggers: a digest the upstream
// step could not compute leaves its annotation off rather than stamping an empty
// value, which would roll every pod the moment the credential appears.
func TestCinderPodAnnotations(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(cinderPodAnnotations(workloadDigests{})).To(BeNil(),
		"a template with no digest at all carries no annotations")
	g.Expect(cinderPodAnnotations(workloadDigests{dsn: "dsn123"})).To(Equal(map[string]string{
		dbConnectionHashAnnotation: "dsn123",
	}))
	g.Expect(cinderPodAnnotations(workloadTestDigests())).To(Equal(map[string]string{
		dbConnectionHashAnnotation: "dsn123",
		authTokenHashAnnotation:    "auth456",
		transportURLHashAnnotation: "bus789",
	}))
}

// TestCinderRPCPodAnnotations covers the extra stamp the three bus processes
// carry: they cache the RPC versions their peers announced at startup, so the
// installed release has to roll them once the contract phase has run.
func TestCinderRPCPodAnnotations(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := workloadCinder()
	cinder.Spec.OpenStackRelease = "2026.2"
	cinder.Spec.Image.Tag = "2026.2"

	g.Expect(cinderRPCPodAnnotations(cinder, workloadDigests{})).To(Equal(map[string]string{
		installedReleaseAnnotation: "2026.2",
	}), "a fresh install stamps spec.openStackRelease rather than an empty value")

	cinder.Status.InstalledRelease = "2026.1"
	g.Expect(cinderRPCPodAnnotations(cinder, workloadDigests{dsn: "dsn123"})).To(Equal(map[string]string{
		dbConnectionHashAnnotation: "dsn123",
		installedReleaseAnnotation: "2026.1",
	}), "once the schema is installed, the marker is what the pods run against")

	g.Expect(cinderPodAnnotations(workloadDigests{})).To(BeNil(),
		"the API template stays free of the release stamp")
}

// TestAPIContainerCarriesAStartupProbe covers the cold start of the API. Its
// uWSGI workers took about 60 seconds to import cinder on a CI node, and the
// startup probe carries a budget that outlasts it.
func TestAPIContainerCarriesAStartupProbe(t *testing.T) {
	g := NewGomegaWithT(t)
	deploy := buildCinderDeployment(workloadCinder(), workloadArtifacts(), workloadDigests{}, 0)

	probe := deploy.Spec.Template.Spec.Containers[0].StartupProbe
	g.Expect(probe).NotTo(BeNil())
	g.Expect(probe.HTTPGet.Path).To(Equal("/healthcheck"))
	g.Expect(probe.HTTPGet.Port.IntValue()).To(Equal(int(cinderAPIPort)))
	g.Expect(probe.FailureThreshold*probe.PeriodSeconds).To(BeNumerically(">=", 300),
		"startup budget in seconds")
	g.Expect(probe.TimeoutSeconds).To(BeNumerically(">", 1),
		"a loading WSGI app holds a GET past the kubelet's 1s default")
}

// TestAPIContainerLivenessDoesNotWaitOnAWorker covers a busy running API. Under
// the random chaos run both uWSGI workers of nova-api waited on a dependency,
// and three GETs 20 seconds apart restarted a healthy API twice. The liveness
// probe only connects, which uWSGI's HTTP router accepts while every worker
// waits, and the readiness probe keeps the GET. The timeout stays below the
// period so probes never overlap.
func TestAPIContainerLivenessDoesNotWaitOnAWorker(t *testing.T) {
	g := NewGomegaWithT(t)
	deploy := buildCinderDeployment(workloadCinder(), workloadArtifacts(), workloadDigests{}, 0)

	container := deploy.Spec.Template.Spec.Containers[0]
	probe := container.LivenessProbe
	g.Expect(probe).NotTo(BeNil())
	g.Expect(probe.HTTPGet).To(BeNil(), "a GET waits behind busy workers")
	g.Expect(probe.TCPSocket).NotTo(BeNil())
	g.Expect(probe.TCPSocket.Port.IntValue()).To(Equal(int(cinderAPIPort)))
	g.Expect(probe.TimeoutSeconds).To(Equal(int32(10)))
	g.Expect(probe.TimeoutSeconds).To(BeNumerically("<", probe.PeriodSeconds),
		"liveness timeout below its period")
	g.Expect(container.ReadinessProbe.HTTPGet).NotTo(BeNil(),
		"readiness keeps the GET and sheds a saturated pod")
}

// A request on a connection a MariaDB outage killed pins its worker for the TCP
// retransmit window unless pymysql bounds the socket, so the API container
// carries the bound by default. A user's own connection_parameters stays
// authoritative: oslo.config reads the environment before the file.
func TestAPIContainer_SocketTimeoutEnv(t *testing.T) {
	t.Run("the default bounds the API database sockets", func(t *testing.T) {
		g := NewGomegaWithT(t)

		env := buildCinderDeployment(workloadCinder(), workloadArtifacts(), workloadDigests{}, 0).
			Spec.Template.Spec.Containers[0].Env

		g.Expect(env).NotTo(BeEmpty())
		g.Expect(env[len(env)-1]).To(Equal(corev1.EnvVar{
			Name:  "OS_DATABASE__CONNECTION_PARAMETERS",
			Value: "connect_timeout=5&read_timeout=10&write_timeout=10",
		}))
	})

	t.Run("a user-set connection_parameters disables the variable", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := workloadCinder()
		cinder.Spec.ExtraConfig = map[string]map[string]string{
			"database": {"connection_parameters": "read_timeout=60&write_timeout=60"},
		}

		env := buildCinderDeployment(cinder, workloadArtifacts(), workloadDigests{}, 0).
			Spec.Template.Spec.Containers[0].Env

		g.Expect(env).NotTo(ContainElement(HaveField("Name", "OS_DATABASE__CONNECTION_PARAMETERS")))
	})

	// The migration and service-remove Jobs, the purge CronJob and the
	// scheduler, volume and backup services build on cinderWorkloadEnv, and their
	// statements stay unbounded.
	t.Run("the shared workload environment stays bare", func(t *testing.T) {
		g := NewGomegaWithT(t)

		g.Expect(cinderWorkloadEnv(workloadCinder())).
			NotTo(ContainElement(HaveField("Name", HaveSuffix("__CONNECTION_PARAMETERS"))))
	})
}

// TestBuildCinderService_And_PDB covers the selectors: one Cinder owns four
// kinds of Deployment, so the API Service and its budget must reach the API pods
// and nothing else.
func TestBuildCinderService_And_PDB(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := workloadCinder()
	want := map[string]string{
		"app.kubernetes.io/name":      "cinder",
		"app.kubernetes.io/instance":  "cinder",
		"app.kubernetes.io/component": "api",
	}

	svc := buildCinderService(cinder)
	g.Expect(svc.Spec.Selector).To(Equal(want))
	g.Expect(svc.Spec.Ports).To(HaveLen(1))
	g.Expect(svc.Spec.Ports[0].Port).To(Equal(cinderAPIPort))
	g.Expect(svc.Spec.Ports[0].TargetPort.IntValue()).To(Equal(int(cinderAPIPort)))

	pdb := buildPodDisruptionBudget(cinder)
	g.Expect(pdb.Spec.Selector.MatchLabels).To(Equal(want))
	g.Expect(pdb.Spec.Selector.MatchExpressions).To(Equal(naming.ExcludeJobPods()),
		"Job pods carry no readiness probe, so counting them would raise disruptionsAllowed")

	deploy := buildCinderDeployment(cinder, workloadArtifacts(), workloadDigests{}, 0)
	g.Expect(deploy.Spec.Selector.MatchLabels).To(Equal(want),
		"the four Deployments of one CR must not adopt each other's pods")
}

// TestBuildCinderDeployment_RendersResourceDefaults verifies that an admitted CR
// whose spec.api.deployment.resources names nothing renders a 70m CPU request,
// no CPU limit, and a memory request and limit sized from spec.api.uwsgi: 912Mi
// at the default counts (two processes of four threads), 1808Mi at four
// processes, 1552Mi at four processes of two threads, and 720Mi at a stored
// threads: 1. The webhook stores no thread count, so the reconciler resolves
// it.
func TestBuildCinderDeployment_RendersResourceDefaults(t *testing.T) {
	for _, tc := range []struct {
		name  string
		uwsgi *cinderv1alpha1.UWSGISpec
		want  string
	}{
		{name: "default uWSGI counts", want: "912Mi"},
		{name: "four processes", uwsgi: &cinderv1alpha1.UWSGISpec{Processes: 4}, want: "1808Mi"},
		{name: "stored one thread", uwsgi: &cinderv1alpha1.UWSGISpec{Processes: 2, Threads: 1}, want: "720Mi"},
		{name: "four processes of two threads", uwsgi: &cinderv1alpha1.UWSGISpec{Processes: 4, Threads: 2}, want: "1552Mi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cinder := workloadCinder()
			if tc.uwsgi != nil {
				cinder.Spec.API.UWSGI = tc.uwsgi
			}

			deploy := buildCinderDeployment(cinder, workloadArtifacts(), workloadDigests{}, 0)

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
	cinder := workloadCinder()
	cinder.Spec.API.Deployment.Replicas = 3
	cinder.Spec.Autoscaling = &cinderv1alpha1.AutoscalingSpec{
		MinReplicas:          ptr.To(int32(1)),
		MaxReplicas:          5,
		TargetCPUUtilization: ptr.To(int32(80)),
	}

	pdb := buildPodDisruptionBudget(cinder)
	g.Expect(pdb.Spec.MaxUnavailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(pdb.Spec.MinAvailable).To(BeNil())

	cinder.Spec.Autoscaling = nil
	pdb = buildPodDisruptionBudget(cinder)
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
	cinder := workloadCinder()
	cinder.Spec.API.Deployment.Replicas = 3
	unset := buildPodDisruptionBudget(cinder)
	g.Expect(unset.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(unset.Spec.MaxUnavailable).To(BeNil())

	cinder.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1))}
	set := buildPodDisruptionBudget(cinder)
	g.Expect(set.Spec.MaxUnavailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(set.Spec.MinAvailable).To(BeNil())
	g.Expect(set.Spec.Selector).To(Equal(unset.Spec.Selector))

	cinder.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(3))}
	blocking := buildPodDisruptionBudget(cinder)
	g.Expect(blocking.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(blocking.Spec.MaxUnavailable).To(BeNil())
	g.Expect(blocking.Spec.Selector).To(Equal(unset.Spec.Selector))
}

// TestCinderWorkloads_ImagePullPolicy pins the pull policy of every container and init
// container of every workload the operator renders from spec.image:
// a tag without pullPolicy resolves to Always, a digest to IfNotPresent,
// and an explicit pullPolicy wins over both.
func TestCinderWorkloads_ImagePullPolicy(t *testing.T) {
	podSpecs := func(o *cinderv1alpha1.Cinder) map[string]corev1.PodSpec {
		return map[string]corev1.PodSpec{
			"api":            buildCinderDeployment(o, workloadArtifacts(), workloadDigests{}, 0).Spec.Template.Spec,
			"scheduler":      buildSchedulerDeployment(o, workloadArtifacts(), workloadDigests{}, testEgressPort, 0).Spec.Template.Spec,
			"volume":         buildVolumeDeployment(o, testBackendProjection("nfs"), workloadArtifacts(), workloadDigests{}, testEgressPort).Spec.Template.Spec,
			"service-remove": buildServiceRemoveJob(o, "nfs", workloadArtifacts()).Spec.Template.Spec,
			"backup":         buildBackupDeployment(o, testBackupProjection(), nil, workloadArtifacts(), workloadDigests{}, testEgressPort).Spec.Template.Spec,
			"db-purge":       dbPurgeCronJob(o, workloadArtifacts()).Spec.JobTemplate.Spec.Template.Spec,
			"db-sync":        database.SyncJob(cinderJobSetParams(o, testConfigMapName)).Spec.Template.Spec,
			"db-expand":      database.BuildJob(cinderJobSetParams(o, testConfigMapName), o.Spec.Image.Repository+":2026.2", "db-expand", nil, 4).Spec.Template.Spec,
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
			o := workloadCinder()
			tc.mutate(&o.Spec.Image)

			specs := podSpecs(o)
			g.Expect(specs).To(HaveLen(8))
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

// TestBuildCinderDeployment_UWSGIThreadDefault pins the thread count: the block
// the webhook creates holds no threads and renders DefaultUWSGIThreads, and a
// stored threads: 1, which an earlier webhook wrote into every Cinder, renders
// one thread.
func TestBuildCinderDeployment_UWSGIThreadDefault(t *testing.T) {
	threadsOf := func(command []string) string {
		for i, arg := range command[:len(command)-1] {
			if arg == "--threads" {
				return command[i+1]
			}
		}
		return ""
	}
	for _, tc := range []struct {
		name  string
		uwsgi *cinderv1alpha1.UWSGISpec
		want  string
	}{
		{name: "absent uwsgi block", want: "4"},
		{name: "webhook-created block", uwsgi: &cinderv1alpha1.UWSGISpec{Processes: 2, HTTPKeepAlive: ptr.To(true)}, want: "4"},
		{name: "stored one thread", uwsgi: &cinderv1alpha1.UWSGISpec{Processes: 2, Threads: 1}, want: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cinder := workloadCinder()
			cinder.Spec.API.UWSGI = tc.uwsgi

			deploy := buildCinderDeployment(cinder, workloadArtifacts(), workloadDigests{}, 0)

			g.Expect(threadsOf(deploy.Spec.Template.Spec.Containers[0].Command)).To(Equal(tc.want))
		})
	}
}
