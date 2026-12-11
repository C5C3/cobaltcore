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
	"github.com/c5c3/cobaltcore/internal/common/keystoneauth"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	"github.com/c5c3/cobaltcore/internal/common/naming"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// deploymentConfigMapName stands in for what reconcileConfig hands the workload
// steps.
const deploymentConfigMapName = "neutron-config-abc"

// neutronKey addresses an object named after the CR itself.
func neutronKey(neutron *neutronv1alpha1.Neutron) client.ObjectKey {
	return client.ObjectKey{Namespace: neutron.Namespace, Name: neutron.Name}
}

// readyNeutronDeployment returns the API Deployment the step builds, with the
// status of a completed rollout: every replica updated, ready, available,
// counted, and the Available condition set.
func readyNeutronDeployment(neutron *neutronv1alpha1.Neutron) *appsv1.Deployment {
	deploy := buildNeutronDeployment(neutron, deploymentConfigMapName, "", "", "", "", "")
	markDeploymentRolledOut(deploy)
	return deploy
}

// markDeploymentRolledOut stamps the status of a Deployment whose rollout has
// fully converged onto the current pod template.
func markDeploymentRolledOut(deploy *appsv1.Deployment) {
	replicas := *deploy.Spec.Replicas
	deploy.Generation = 1
	deploy.Status.ObservedGeneration = 1
	deploy.Status.ReadyReplicas = replicas
	deploy.Status.UpdatedReplicas = replicas
	deploy.Status.AvailableReplicas = replicas
	deploy.Status.Replicas = replicas
	deploy.Status.Conditions = []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue},
	}
}

// failingApplyClient builds a reconciler whose apply of the named workload kind
// and object fails, so the wrapping of the error can be asserted.
func failingApplyReconciler(boom error, kind, name string, objs ...client.Object) *NeutronReconciler {
	c := neutronFakeClientBuilder(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Apply: func(ctx context.Context, cl client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				if co, ok := obj.(client.Object); ok &&
					co.GetObjectKind().GroupVersionKind().Kind == kind && co.GetName() == name {
					return boom
				}
				return cl.Apply(ctx, obj, opts...)
			},
		}).
		Build()
	return &NeutronReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(20)}
}

// TestReconcileDeployment_CreatesWorkloadAndWaitsForRollout covers the first
// pass: all three objects are projected, and the condition reports the rollout
// the CR is waiting on rather than an endpoint nothing serves yet.
func TestReconcileDeployment_CreatesWorkloadAndWaitsForRollout(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	r := newNeutronTestReconciler(neutron)

	res, err := r.reconcileDeployment(context.Background(), r.Client, neutron,
		deploymentConfigMapName, "", "", "", "", "")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))

	ctx := context.Background()
	g.Expect(r.Get(ctx, neutronKey(neutron), &appsv1.Deployment{})).To(Succeed())
	g.Expect(r.Get(ctx, neutronKey(neutron), &corev1.Service{})).To(Succeed())
	g.Expect(r.Get(ctx, neutronKey(neutron), &policyv1.PodDisruptionBudget{})).To(Succeed())

	cond := neutronCondition(neutron, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonWaitingForDeployment))
	g.Expect(neutron.Status.Endpoint).To(BeEmpty(),
		"the endpoint is only advertised once the Deployment is available")
}

// TestReconcileDeployment_ReadyStampsTheEndpoint pins the URL clients read off
// the CR: the cluster-local Service address on the API port.
func TestReconcileDeployment_ReadyStampsTheEndpoint(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	r := newNeutronTestReconciler(neutron, readyNeutronDeployment(neutron))

	res, err := r.reconcileDeployment(context.Background(), r.Client, neutron,
		deploymentConfigMapName, "", "", "", "", "")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	cond := neutronCondition(neutron, "DeploymentReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonDeploymentReady))
	g.Expect(neutron.Status.Endpoint).To(Equal("http://neutron.openstack.svc.cluster.local:9696"))
	g.Expect(neutron.Status.Endpoint).To(Equal(internalNeutronURL(neutron)))
}

// TestReconcileDeployment_ApplyFailureWrapsTheError covers the error path: the
// step names the object it could not apply, so a pipeline error points at the
// Deployment rather than at the step in general.
func TestReconcileDeployment_ApplyFailureWrapsTheError(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	boom := errors.New("admission webhook rejected the Deployment")
	r := failingApplyReconciler(boom, "Deployment", neutron.Name, neutron)

	_, err := r.reconcileDeployment(context.Background(), r.Client, neutron,
		deploymentConfigMapName, "", "", "", "", "")

	g.Expect(err).To(MatchError(boom))
	g.Expect(err).To(MatchError(ContainSubstring("ensuring Deployment:")))
}

// The API Deployment records the cap sizing its spec computes, on the object
// and not the pod template, so the database step can tell whether the running
// fleet is the one the cap was sized for without rolling a pod.
func TestBuildNeutronDeployment_StampsTheConnectionCapSizing(t *testing.T) {
	g := NewGomegaWithT(t)

	deploy := buildNeutronDeployment(validNeutron(), deploymentConfigMapName, "", "", "", "", "")

	g.Expect(deploy.Annotations).To(HaveKeyWithValue(deployment.SQLConnectionCapAnnotation, "132"))
	g.Expect(deploy.Spec.Template.Annotations).NotTo(HaveKey(deployment.SQLConnectionCapAnnotation))
}

// TestBuildNeutronDeployment_UWSGICommand pins the launch mode: the image ships
// no entry script, so the WSGI application is imported from the module path, and
// the trailing --ini names the uwsgi.ini rendered into the same ConfigMap the
// container mounts.
func TestBuildNeutronDeployment_UWSGICommand(t *testing.T) {
	g := NewGomegaWithT(t)

	command := buildNeutronDeployment(validNeutron(), deploymentConfigMapName, "", "", "", "", "").
		Spec.Template.Spec.Containers[0].Command

	g.Expect(command[:2]).To(Equal([]string{"uwsgi", "--http"}))
	g.Expect(command[2]).To(Equal(":9696"))
	g.Expect(command).To(ContainElements("--module", "neutron.wsgi.api"))
	g.Expect(command).NotTo(ContainElement("--wsgi-file"))
	g.Expect(command[len(command)-2:]).To(Equal([]string{"--ini", "/etc/neutron/uwsgi.ini"}),
		"the uWSGI ini is the last argument, after the flags the shared builder owns")
}

// TestBuildNeutronDeployment_UWSGIThreadDefault pins the thread count: an
// absent spec.apiServer renders DefaultUWSGIThreads, and a stored threads: 1,
// whoever wrote it, renders one thread.
func TestBuildNeutronDeployment_UWSGIThreadDefault(t *testing.T) {
	threadsOf := func(command []string) string {
		for i, arg := range command[:len(command)-1] {
			if arg == "--threads" {
				return command[i+1]
			}
		}
		return ""
	}
	for _, tc := range []struct {
		name      string
		apiServer *neutronv1alpha1.APIServerSpec
		want      string
	}{
		{name: "absent apiServer", want: "4"},
		{
			name:      "stored one thread",
			apiServer: &neutronv1alpha1.APIServerSpec{UWSGI: &neutronv1alpha1.UWSGISpec{Processes: 2, Threads: 1}},
			want:      "1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			neutron := validNeutron()
			neutron.Spec.APIServer = tc.apiServer

			command := buildNeutronDeployment(neutron, deploymentConfigMapName, "", "", "", "", "").
				Spec.Template.Spec.Containers[0].Command

			g.Expect(threadsOf(command)).To(Equal(tc.want))
		})
	}
}

// TestBuildNeutronDeployment_WSGIMarkerFilesByRelease pins the API pod on both
// sides of the 2026.2 boundary. Neutron 29.0.0 writes its WSGI start time to a
// file under tempfile.gettempdir(), and with no writable temp directory on the
// read-only root filesystem the OVN mechanism driver fails its post-fork
// initialization and the API answers no request. From 2026.2 on the pod carries
// an emptyDir at /tmp and uWSGI removes the markers of an earlier container
// before it forks; below 2026.2 the pod renders neither.
func TestBuildNeutronDeployment_WSGIMarkerFilesByRelease(t *testing.T) {
	tmpVolume := corev1.Volume{
		Name:         "tmp",
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	}
	tmpMount := corev1.VolumeMount{Name: "tmp", MountPath: "/tmp"}
	ini := []string{"--ini", "/etc/neutron/uwsgi.ini"}
	hook := []string{
		"--hook-asap",
		"exec:rm -f /tmp/neutron_start_time* /tmp/neutron_first_worker*",
	}

	for _, tc := range []struct {
		release     string
		markerFiles bool
	}{
		{release: "2026.1", markerFiles: false},
		{release: "2026.2", markerFiles: true},
		{release: "2027.1", markerFiles: true},
	} {
		t.Run(tc.release, func(t *testing.T) {
			g := NewGomegaWithT(t)
			neutron := validNeutron()
			neutron.Spec.OpenStackRelease = tc.release

			pod := buildNeutronDeployment(neutron, deploymentConfigMapName, "", "", "", "", "").
				Spec.Template.Spec
			command := pod.Containers[0].Command

			if tc.markerFiles {
				g.Expect(pod.Volumes).To(ContainElement(tmpVolume))
				g.Expect(pod.Containers[0].VolumeMounts).To(ContainElement(tmpMount))
				g.Expect(command[len(command)-4:]).To(Equal(append(ini, hook...)))
			} else {
				g.Expect(pod.Volumes).NotTo(ContainElement(tmpVolume))
				g.Expect(pod.Containers[0].VolumeMounts).NotTo(ContainElement(tmpMount))
				g.Expect(command).NotTo(ContainElement("--hook-asap"))
				g.Expect(command[len(command)-2:]).To(Equal(ini))
			}
		})
	}
}

// TestBuildNeutronDeployment_EnvAndProbes pins the six variables the API
// container runs with and the probe target. The two OS_NEUTRON_* variables are
// how a uWSGI-imported application finds its configuration: there is no argv to
// carry --config-file, so the file list travels in the environment and has to
// name the same two files the workers pass on their command line.
func TestBuildNeutronDeployment_EnvAndProbes(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()

	container := buildNeutronDeployment(neutron, deploymentConfigMapName, "", "", "", "", "").
		Spec.Template.Spec.Containers[0]

	var names []string
	for _, env := range container.Env {
		names = append(names, env.Name)
	}
	g.Expect(names).To(Equal([]string{
		"OS_NEUTRON_CONFIG_DIR",
		"OS_NEUTRON_CONFIG_FILES",
		database.ConnectionEnvVarName,
		messaging.TransportURLEnvVarName,
		keystoneauth.PasswordEnvVarName,
		"OS_DATABASE__CONNECTION_PARAMETERS",
	}))
	g.Expect(container.Env[0].Value).To(Equal("/etc/neutron"))
	g.Expect(container.Env[1].Value).To(Equal("neutron.conf;ml2_conf.ini"))
	g.Expect(container.Env[4].ValueFrom.SecretKeyRef.Name).To(Equal("neutron-service-user"))
	g.Expect(container.Env[4].ValueFrom.SecretKeyRef.Key).To(Equal("password"))

	g.Expect(container.Ports).To(HaveLen(1))
	g.Expect(container.Ports[0].ContainerPort).To(Equal(int32(9696)))
	for name, probe := range map[string]*corev1.Probe{
		"startup":   container.StartupProbe,
		"readiness": container.ReadinessProbe,
	} {
		g.Expect(probe).NotTo(BeNil(), name+" probe")
		g.Expect(probe.HTTPGet.Path).To(Equal("/"), name+" probe path")
		g.Expect(probe.HTTPGet.Port.IntValue()).To(Equal(9696), name+" probe port")
	}
	// The liveness probe only connects: under the random chaos run a GET behind
	// two uWSGI workers that waited on a dependency restarted a healthy nova-api
	// twice, and uWSGI's HTTP router accepts while every worker waits.
	liveness := container.LivenessProbe
	g.Expect(liveness).NotTo(BeNil(), "liveness probe")
	g.Expect(liveness.HTTPGet).To(BeNil(), "a liveness GET waits behind busy workers")
	g.Expect(liveness.TCPSocket).NotTo(BeNil(), "the liveness probe connects")
	g.Expect(liveness.TCPSocket.Port.IntValue()).To(Equal(9696), "liveness probe port")
	g.Expect(liveness.TimeoutSeconds).To(Equal(int32(10)), "liveness timeout")
}

// A request on a connection a MariaDB outage killed pins its worker for the TCP
// retransmit window unless pymysql bounds the socket, so the API container
// carries the bound by default. A user's own connection_parameters stays
// authoritative: oslo.config reads the environment before the file.
func TestAPIContainer_SocketTimeoutEnv(t *testing.T) {
	t.Run("the default bounds the API database sockets", func(t *testing.T) {
		g := NewGomegaWithT(t)

		env := buildNeutronDeployment(validNeutron(), deploymentConfigMapName, "", "", "", "", "").
			Spec.Template.Spec.Containers[0].Env

		g.Expect(env).NotTo(BeEmpty())
		g.Expect(env[len(env)-1]).To(Equal(corev1.EnvVar{
			Name:  "OS_DATABASE__CONNECTION_PARAMETERS",
			Value: "connect_timeout=5&read_timeout=10&write_timeout=10",
		}))
	})

	t.Run("a user-set connection_parameters disables the variable", func(t *testing.T) {
		g := NewGomegaWithT(t)
		neutron := validNeutron()
		neutron.Spec.ExtraConfig = map[string]map[string]string{
			"database": {"connection_parameters": "read_timeout=60&write_timeout=60"},
		}

		env := buildNeutronDeployment(neutron, deploymentConfigMapName, "", "", "", "", "").
			Spec.Template.Spec.Containers[0].Env

		g.Expect(env).NotTo(ContainElement(HaveField("Name", "OS_DATABASE__CONNECTION_PARAMETERS")))
	})

	// The RPC and maintenance workers and the OVN database sync CronJob run
	// neutronWorkloadEnv, and their statements stay unbounded.
	t.Run("the shared workload environment stays bare", func(t *testing.T) {
		g := NewGomegaWithT(t)

		g.Expect(neutronWorkloadEnv(validNeutron())).
			NotTo(ContainElement(HaveField("Name", HaveSuffix("__CONNECTION_PARAMETERS"))))
	})
}

// TestNeutronPodAnnotations covers the rollout trigger: every digest is stamped
// only when it carries content, because the upstream requeue and error paths
// return an empty one and an annotation flipping to empty would roll the pods
// for nothing.
func TestNeutronPodAnnotations(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(neutronPodAnnotations("", "", "", "", "")).To(BeNil(),
		"a pass that resolved no digest at all leaves the template annotation-free")

	g.Expect(neutronPodAnnotations("dsn", "", "", "", "")).To(Equal(map[string]string{
		"neutron.c5c3.io/db-connection-hash": "dsn",
	}), "a partially resolved pass stamps only what it resolved")

	g.Expect(neutronPodAnnotations("dsn", "auth", "amqp", "ovn", "")).To(Equal(map[string]string{
		"neutron.c5c3.io/db-connection-hash": "dsn",
		"neutron.c5c3.io/authtoken-hash":     "auth",
		"neutron.c5c3.io/transport-url-hash": "amqp",
		"neutron.c5c3.io/ovn-client-hash":    "ovn",
	}), "a Neutron without spec.nova carries no notifier digest")

	g.Expect(neutronPodAnnotations("dsn", "auth", "amqp", "ovn", "nova")).To(Equal(map[string]string{
		"neutron.c5c3.io/db-connection-hash": "dsn",
		"neutron.c5c3.io/authtoken-hash":     "auth",
		"neutron.c5c3.io/transport-url-hash": "amqp",
		"neutron.c5c3.io/ovn-client-hash":    "ovn",
		"neutron.c5c3.io/nova-notifier-hash": "nova",
	}), "the notifier password rolls the pods under an annotation of its own")
}

// TestNeutronWorkloadVolumes covers the mount layout every workload shares: the
// three unconditional volumes, and the two that exist only while their spec
// block does. A rendered config naming a file no volume carries fails the
// process on first use, so the two have to move together.
func TestNeutronWorkloadVolumes(t *testing.T) {
	volumeNames := func(volumes []corev1.Volume) []string {
		var out []string
		for _, vol := range volumes {
			out = append(out, vol.Name)
		}
		return out
	}

	t.Run("without TLS", func(t *testing.T) {
		g := NewGomegaWithT(t)
		volumes, mounts := neutronWorkloadVolumes(validNeutron(), deploymentConfigMapName)

		g.Expect(volumeNames(volumes)).To(Equal([]string{"config", "ovn-tls", "state"}))
		g.Expect(mounts).To(Equal([]corev1.VolumeMount{
			{Name: "config", MountPath: "/etc/neutron", ReadOnly: true},
			{Name: "ovn-tls", MountPath: "/etc/ovn/tls", ReadOnly: true},
			{Name: "state", MountPath: "/var/lib/neutron"},
		}))
		g.Expect(volumes[0].ConfigMap.Name).To(Equal(deploymentConfigMapName))
		g.Expect(volumes[1].Secret.SecretName).To(Equal("neutron-ovn-client"))
		g.Expect(volumes[2].EmptyDir).NotTo(BeNil(),
			"state_path must be writable under a read-only root filesystem")
	})

	t.Run("with the broker CA", func(t *testing.T) {
		g := NewGomegaWithT(t)
		neutron := validNeutron()
		neutron.Spec.Messaging.TLS = &commonv1.MessagingTLSSpec{
			CABundleSecretRef: commonv1.SecretRefSpec{Name: "rabbitmq-ca", Key: "bundle.pem"},
		}
		volumes, mounts := neutronWorkloadVolumes(neutron, deploymentConfigMapName)

		g.Expect(volumeNames(volumes)).To(ContainElement("rabbitmq-ca"))
		g.Expect(mounts).To(ContainElement(corev1.VolumeMount{
			Name: "rabbitmq-ca", MountPath: "/etc/rabbitmq-ca", ReadOnly: true,
		}))
		ca := volumes[len(volumes)-1]
		g.Expect(ca.Secret.SecretName).To(Equal("rabbitmq-ca"))
		g.Expect(ca.Secret.Items).To(Equal([]corev1.KeyToPath{{Key: "bundle.pem", Path: "ca.crt"}}),
			"whatever key the CR names is projected as the file ssl_ca_file points at")
	})

	t.Run("with database TLS", func(t *testing.T) {
		g := NewGomegaWithT(t)
		neutron := validNeutron()
		neutron.Spec.Database.TLS = &commonv1.DatabaseTLSSpec{
			Mode:                "verify-full",
			CABundleSecretRef:   commonv1.SecretRefSpec{Name: "neutron-db-ca"},
			ClientCertSecretRef: commonv1.SecretRefSpec{Name: "neutron-db-client"},
		}
		volumes, mounts := neutronWorkloadVolumes(neutron, deploymentConfigMapName)

		tlsVol, tlsMount := neutronDBTLSVolumeAndMount(neutron)
		g.Expect(volumes).To(ContainElement(tlsVol))
		g.Expect(mounts).To(ContainElement(tlsMount))
	})
}

// TestBuildNeutronService_And_PDB_SelectTheAPIComponent pins the selector
// deviation: one Neutron owns three Deployments, so a selector without the
// component key would route API traffic to a worker pod that serves no HTTP and
// would let the API budget count worker pods as healthy.
func TestBuildNeutronService_And_PDB_SelectTheAPIComponent(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	want := map[string]string{
		"app.kubernetes.io/name":      "neutron",
		"app.kubernetes.io/instance":  "neutron",
		"app.kubernetes.io/component": "api",
	}

	svc := buildNeutronService(neutron)
	g.Expect(svc.Spec.Selector).To(Equal(want))
	g.Expect(svc.Spec.Ports).To(HaveLen(1))
	g.Expect(svc.Spec.Ports[0].Port).To(Equal(int32(9696)))
	g.Expect(svc.Spec.Ports[0].TargetPort.IntValue()).To(Equal(9696))

	pdb := buildPodDisruptionBudget(neutron)
	g.Expect(pdb.Spec.Selector.MatchLabels).To(Equal(want))
	g.Expect(pdb.Spec.Selector.MatchExpressions).To(Equal(naming.ExcludeJobPods()),
		"Job pods carry no readiness probe, so counting them would raise disruptionsAllowed")

	deploy := buildNeutronDeployment(neutron, deploymentConfigMapName, "", "", "", "", "")
	g.Expect(deploy.Spec.Selector.MatchLabels).To(Equal(want),
		"the three Deployments of one CR must not select each other's pods")
}

// TestTopologySpreadSelectorMatchesTheAPIDeployment feeds the pod selector of
// the API Deployment back into the validating webhook as a
// spec.deployment.topologySpreadConstraints selector. The webhook demands exact
// equality with the selector it composes, so one it rejects would leave the
// field unusable: the only accepted value would be a selector no Deployment
// carries. The name and instance pair and a worker selector are rejected,
// because both also match pods the API Deployment does not control.
func TestTopologySpreadSelectorMatchesTheAPIDeployment(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()

	// The fixture leaves spec.deployment.replicas at 0, which ValidateCreate
	// rejects; admission runs the defaulter first.
	neutron := validNeutron()
	g.Expect((&neutronv1alpha1.NeutronWebhook{}).Default(ctx, neutron)).To(Succeed())
	api := buildNeutronDeployment(neutron, deploymentConfigMapName, "", "", "", "", "")

	admitted := neutron.DeepCopy()
	admitted.Spec.Deployment.TopologySpreadConstraints = spreadOver(api.Spec.Selector.MatchLabels)
	_, err := (&neutronv1alpha1.NeutronWebhook{}).ValidateCreate(ctx, admitted)
	g.Expect(err).NotTo(HaveOccurred(),
		"the webhook must accept the selector of the Deployment spec.deployment configures")

	for name, labels := range map[string]map[string]string{
		"the name and instance pair":     naming.SelectorLabels(neutronAppName, neutron.Name),
		"the periodic workers' selector": workerSelectorLabels(neutron, componentPeriodicWorkers),
	} {
		rejected := neutron.DeepCopy()
		rejected.Spec.Deployment.TopologySpreadConstraints = spreadOver(labels)

		_, err := (&neutronv1alpha1.NeutronWebhook{}).ValidateCreate(ctx, rejected)
		g.Expect(err).To(HaveOccurred(), "spec.deployment must not take "+name)
		g.Expect(err.Error()).To(ContainSubstring("spec.deployment.topologySpreadConstraints"))
	}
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

// TestReconcileDeployment_RollingUpdateHoldsUntilTheImageIsDrained covers the
// upgrade gate. The surge-tolerant readiness turns true while old-image pods
// still serve, and the contract phase drops what those pods still read, so the
// flip to Contracting has to wait for the rollout to converge.
func TestReconcileDeployment_RollingUpdateHoldsUntilTheImageIsDrained(t *testing.T) {
	ctx := context.Background()
	upgrading := func() *neutronv1alpha1.Neutron {
		neutron := validNeutron()
		neutron.Spec.OpenStackRelease = "2026.2"
		neutron.Spec.Image.Tag = "2026.2"
		neutron.Status.InstalledRelease = "2026.1"
		neutron.Status.TargetRelease = "2026.2"
		neutron.Status.UpgradePhase = commonv1.UpgradePhaseRollingUpdate
		return neutron
	}

	t.Run("a surge pod still running holds the phase", func(t *testing.T) {
		g := NewGomegaWithT(t)
		neutron := upgrading()
		// Ready by the surge-tolerant measure, not converged: one old-image pod is
		// still counted and not yet updated.
		surging := readyNeutronDeployment(neutron)
		surging.Status.Replicas++
		r := newNeutronTestReconciler(neutron, surging)

		res, err := r.reconcileDeployment(ctx, r.Client, neutron, deploymentConfigMapName, "", "", "", "", "")

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
		g.Expect(neutron.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseRollingUpdate))
		cond := neutronCondition(neutron, "DeploymentReady")
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(conditionReasonWaitingForDeployment))
		g.Expect(neutron.Status.Endpoint).To(BeEmpty())
	})

	t.Run("a drained rollout advances to contracting", func(t *testing.T) {
		g := NewGomegaWithT(t)
		neutron := upgrading()
		r := newNeutronTestReconciler(neutron, readyNeutronDeployment(neutron))

		res, err := r.reconcileDeployment(ctx, r.Client, neutron, deploymentConfigMapName, "", "", "", "", "")

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueNextPass))
		g.Expect(neutron.Status.UpgradePhase).To(Equal(commonv1.UpgradePhaseContracting))
		cond := neutronCondition(neutron, "DeploymentReady")
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(neutron.Status.Endpoint).To(BeEmpty(),
			"the endpoint is not stamped on the phase-flip pass")
		recorder, ok := r.Recorder.(*record.FakeRecorder)
		g.Expect(ok).To(BeTrue())
		g.Expect(collectEvents(recorder)).To(ContainElement(ContainSubstring("DeploymentRolloutComplete")))
	})
}

// TestReconcileDeployment_WaitsForTheRolloutToComplete pins the steady-state
// gate: a Deployment that is available by the surge-tolerant measure while a pod
// of the previous template still serves is not ready, because that pod still
// runs the old config revision and an old healthy replica must not vouch for the
// current spec.
func TestReconcileDeployment_WaitsForTheRolloutToComplete(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := validNeutron()
	surging := readyNeutronDeployment(neutron)
	surging.Status.Replicas++
	r := newNeutronTestReconciler(neutron, surging)

	res, err := r.reconcileDeployment(context.Background(), r.Client, neutron, deploymentConfigMapName, "", "", "", "", "")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
	cond := neutronCondition(neutron, "DeploymentReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonWaitingForDeployment))
	g.Expect(cond.Message).To(ContainSubstring("current pod template"))
	g.Expect(neutron.Status.Endpoint).To(BeEmpty())
}

// TestReconcileDeployment_StalledRolloutReportsTheDeadline pins the report of a
// rollout past its progress deadline: the old pods keep the Deployment
// Available, so only the Progressing condition of the current generation tells
// a stalled rollout from one that is still under way. TestRolloutStalled in
// internal/common/deployment covers a deadline reported for an earlier
// generation.
func TestReconcileDeployment_StalledRolloutReportsTheDeadline(t *testing.T) {
	stalled := func(neutron *neutronv1alpha1.Neutron) *appsv1.Deployment {
		deploy := readyNeutronDeployment(neutron)
		deploy.Status.UpdatedReplicas = 0
		deploy.Status.Conditions = append(deploy.Status.Conditions, appsv1.DeploymentCondition{
			Type:    appsv1.DeploymentProgressing,
			Status:  corev1.ConditionFalse,
			Reason:  deployment.ReasonProgressDeadlineExceeded,
			Message: `ReplicaSet "neutron-abc" has timed out progressing.`,
		})
		return deploy
	}

	t.Run("the current rollout", func(t *testing.T) {
		g := NewGomegaWithT(t)
		neutron := validNeutron()
		r := newNeutronTestReconciler(neutron, stalled(neutron))

		res, err := r.reconcileDeployment(context.Background(), r.Client, neutron, deploymentConfigMapName, "", "", "", "", "")

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
		cond := neutronCondition(neutron, "DeploymentReady")
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(deployment.ReasonProgressDeadlineExceeded))
		g.Expect(cond.Message).To(ContainSubstring("has timed out progressing"))
	})
}

// TestBuildNeutronDeployment_RendersResourceDefaults verifies that a CR whose
// spec.deployment.resources names nothing renders a 70m CPU request, no CPU
// limit, and a memory request and limit sized from spec.apiServer.uwsgi: 912Mi
// at the default counts of an absent spec.apiServer (two processes of four
// threads), 1808Mi at four processes, 1552Mi at four processes of two threads,
// and 720Mi at a stored threads: 1.
func TestBuildNeutronDeployment_RendersResourceDefaults(t *testing.T) {
	for _, tc := range []struct {
		name      string
		apiServer *neutronv1alpha1.APIServerSpec
		want      string
	}{
		{name: "default uWSGI counts", want: "912Mi"},
		{
			name:      "four processes",
			apiServer: &neutronv1alpha1.APIServerSpec{UWSGI: &neutronv1alpha1.UWSGISpec{Processes: 4}},
			want:      "1808Mi",
		},
		{
			name:      "stored one thread",
			apiServer: &neutronv1alpha1.APIServerSpec{UWSGI: &neutronv1alpha1.UWSGISpec{Processes: 2, Threads: 1}},
			want:      "720Mi",
		},
		{
			name:      "four processes of two threads",
			apiServer: &neutronv1alpha1.APIServerSpec{UWSGI: &neutronv1alpha1.UWSGISpec{Processes: 4, Threads: 2}},
			want:      "1552Mi",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			neutron := validNeutron()
			neutron.Spec.APIServer = tc.apiServer

			deploy := buildNeutronDeployment(neutron, deploymentConfigMapName, "", "", "", "", "")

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
	neutron := validNeutron()
	neutron.Spec.Deployment.Replicas = 3
	neutron.Spec.Autoscaling = &neutronv1alpha1.AutoscalingSpec{
		MinReplicas:          ptr.To(int32(1)),
		MaxReplicas:          5,
		TargetCPUUtilization: ptr.To(int32(80)),
	}

	pdb := buildPodDisruptionBudget(neutron)
	g.Expect(pdb.Spec.MaxUnavailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(pdb.Spec.MinAvailable).To(BeNil())

	neutron.Spec.Autoscaling = nil
	pdb = buildPodDisruptionBudget(neutron)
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
	neutron := validNeutron()
	neutron.Spec.Deployment.Replicas = 3
	unset := buildPodDisruptionBudget(neutron)
	g.Expect(unset.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(unset.Spec.MaxUnavailable).To(BeNil())

	neutron.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1))}
	set := buildPodDisruptionBudget(neutron)
	g.Expect(set.Spec.MaxUnavailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(set.Spec.MinAvailable).To(BeNil())
	g.Expect(set.Spec.Selector).To(Equal(unset.Spec.Selector))

	neutron.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(3))}
	blocking := buildPodDisruptionBudget(neutron)
	g.Expect(blocking.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(blocking.Spec.MaxUnavailable).To(BeNil())
	g.Expect(blocking.Spec.Selector).To(Equal(unset.Spec.Selector))
}

// TestNeutronWorkloads_ImagePullPolicy pins the pull policy of every container and init
// container of every workload the operator renders from spec.image:
// a tag without pullPolicy resolves to Always, a digest to IfNotPresent,
// and an explicit pullPolicy wins over both.
func TestNeutronWorkloads_ImagePullPolicy(t *testing.T) {
	podSpecs := func(o *neutronv1alpha1.Neutron) map[string]corev1.PodSpec {
		return map[string]corev1.PodSpec{
			"api":              buildNeutronDeployment(o, deploymentConfigMapName, "", "", "", "", "").Spec.Template.Spec,
			"periodic-workers": buildWorkerDeployment(o, componentPeriodicWorkers, nil, deploymentConfigMapName, "", "", "", "", "").Spec.Template.Spec,
			"ovn-db-sync":      buildOVNDBSyncCronJob(o, deploymentConfigMapName).Spec.JobTemplate.Spec.Template.Spec,
			"db-sync":          database.SyncJob(neutronJobSetParams(o, deploymentConfigMapName)).Spec.Template.Spec,
			"db-expand":        database.BuildJob(neutronJobSetParams(o, deploymentConfigMapName), o.Spec.Image.Repository+":2026.2", "db-expand", nil, 4).Spec.Template.Spec,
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
			o := validNeutron()
			tc.mutate(&o.Spec.Image)

			specs := podSpecs(o)
			g.Expect(specs).To(HaveLen(5))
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
