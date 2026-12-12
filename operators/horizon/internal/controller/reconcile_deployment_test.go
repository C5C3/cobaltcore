// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/naming"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	horizonv1alpha1 "github.com/c5c3/cobaltcore/operators/horizon/api/v1alpha1"
)

// findContainer returns the container with the given name, avoiding brittle
// index-based access.
func findContainer(t *testing.T, containers []corev1.Container, name string) *corev1.Container {
	t.Helper()
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	t.Fatalf("container %q not found", name)
	return nil
}

// expectRestrictedSecurityContext asserts every field the Pod Security
// Standards Restricted profile requires on the container security context.
func expectRestrictedSecurityContext(g *WithT, sc *corev1.SecurityContext) {
	g.Expect(sc).NotTo(BeNil())
	g.Expect(sc.AllowPrivilegeEscalation).To(HaveValue(BeFalse()))
	g.Expect(sc.ReadOnlyRootFilesystem).To(HaveValue(BeTrue()))
	g.Expect(sc.RunAsNonRoot).To(HaveValue(BeTrue()))
	g.Expect(sc.Capabilities).NotTo(BeNil())
	g.Expect(sc.Capabilities.Drop).To(Equal([]corev1.Capability{"ALL"}))
	g.Expect(sc.SeccompProfile).NotTo(BeNil())
	g.Expect(sc.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
}

func TestBuildHorizonDeployment_Shape(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()

	deploy := buildHorizonDeployment(h, "test-horizon-config-abc12345", "digest123")

	g.Expect(deploy.Name).To(Equal("test-horizon"))
	g.Expect(deploy.Spec.Replicas).To(HaveValue(Equal(int32(3))))

	container := findContainer(t, deploy.Spec.Template.Spec.Containers, "horizon")
	g.Expect(container.Image).To(Equal("ghcr.io/c5c3/horizon:2026.1"))
	expectRestrictedSecurityContext(g, container.SecurityContext)

	// uWSGI loads the dashboard module directly and serves the pre-built
	// static assets; assert flag/value pairs, not the full ordered slice.
	cmd := container.Command
	g.Expect(cmd).To(ContainElement("uwsgi"))
	g.Expect(cmd).To(ContainElements("--module", "openstack_dashboard.wsgi"))
	g.Expect(cmd).To(ContainElements("--http", ":8080"))
	g.Expect(cmd).To(ContainElement("--static-map"))
	g.Expect(cmd).To(ContainElement("/static=/var/lib/openstack/horizon-static"))

	// SECRET_KEY env var sourced from the referenced Secret and key.
	var secretEnv *corev1.EnvVar
	for i := range container.Env {
		if container.Env[i].Name == "HORIZON_SECRET_KEY" {
			secretEnv = &container.Env[i]
		}
	}
	g.Expect(secretEnv).NotTo(BeNil())
	g.Expect(secretEnv.ValueFrom.SecretKeyRef.Name).To(Equal("horizon-secret-key"))
	g.Expect(secretEnv.ValueFrom.SecretKeyRef.Key).To(Equal("secret-key"))

	// The rendered settings ConfigMap mounts where the image symlink points.
	mounts := map[string]string{}
	for _, m := range container.VolumeMounts {
		mounts[m.Name] = m.MountPath
	}
	g.Expect(mounts).To(HaveKeyWithValue("config", "/etc/openstack-dashboard/"))

	volumes := map[string]string{}
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.ConfigMap != nil {
			volumes[v.Name] = v.ConfigMap.Name
		}
	}
	g.Expect(volumes).To(HaveKeyWithValue("config", "test-horizon-config-abc12345"))

	// Probes render the login page (no live Keystone required).
	g.Expect(container.ReadinessProbe.HTTPGet.Path).To(Equal("/auth/login/"))
	g.Expect(container.StartupProbe.HTTPGet.Path).To(Equal("/auth/login/"))
	g.Expect(container.LivenessProbe.TCPSocket).NotTo(BeNil())
	g.Expect(container.LivenessProbe.TimeoutSeconds).To(Equal(int32(10)))

	// The HTTP probes pin the Host header to a fixed value so the requests
	// satisfy Django's ALLOWED_HOSTS allow-list without the operator having to
	// allow-list the dynamic pod IP (see allowedHosts).
	wantHostHeader := []corev1.HTTPHeader{{Name: "Host", Value: "localhost"}}
	g.Expect(container.ReadinessProbe.HTTPGet.HTTPHeaders).To(Equal(wantHostHeader))
	g.Expect(container.StartupProbe.HTTPGet.HTTPHeaders).To(Equal(wantHostHeader))

	// Rotated SECRET_KEY rolls the pods via the hash annotation.
	g.Expect(deploy.Spec.Template.Annotations).To(HaveKeyWithValue(secretKeyHashAnnotation, "digest123"))

	// The dashboard pods carry the component the Service selects on.
	g.Expect(deploy.Labels).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI))
	g.Expect(deploy.Spec.Template.Labels).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI))
	// The Deployment selector is immutable, so the component key must stay out
	// of it: adding one would force a delete/recreate of every live Deployment.
	g.Expect(deploy.Spec.Selector.MatchLabels).NotTo(HaveKey(naming.LabelKeyComponent))
}

// SIGTERM starts the graceful shutdown the API operators' uWSGI runs: the
// shared flags follow --need-app as one block. --die-on-term would only remap
// SIGQUIT once the hook owns SIGTERM, so it is gone.
func TestUWSGICommand_GracefulShutdown(t *testing.T) {
	g := NewGomegaWithT(t)

	cmd := uwsgiCommand(horizonv1alpha1.DefaultUWSGIProcesses, horizonv1alpha1.DefaultUWSGIThreads)
	want := deployment.UWSGIGracefulShutdownArgs()

	g.Expect(cmd).NotTo(ContainElement("--die-on-term"))
	i := slices.Index(cmd, "--need-app")
	g.Expect(i).To(BeNumerically(">=", 0), "the command must carry --need-app")
	g.Expect(len(cmd)).To(BeNumerically(">=", i+1+len(want)))
	g.Expect(cmd[i+1 : i+1+len(want)]).To(Equal(want))
}

// Without --http-keepalive, uWSGI's HTTP router closes the connection right
// after the response and sends no Connection: close, so a pooling proxy that
// reuses it before the FIN arrives loses the request (Envoy answers 503 UC).
// The bare flag follows the --http bind, where deployment.BuildUWSGICommand
// renders it; a =<n> value would set an idle timer that no Horizon CR field
// controls (design decision D5).
func TestUWSGICommand_HTTPKeepAlive(t *testing.T) {
	g := NewGomegaWithT(t)

	cmd := uwsgiCommand(horizonv1alpha1.DefaultUWSGIProcesses, horizonv1alpha1.DefaultUWSGIThreads)

	i := slices.Index(cmd, "--http")
	g.Expect(i).To(BeNumerically(">=", 0), "the command must carry --http")
	g.Expect(len(cmd)).To(BeNumerically(">=", i+3))
	g.Expect(cmd[i+1 : i+3]).To(Equal([]string{":8080", "--http-keepalive"}))
	g.Expect(cmd).NotTo(ContainElement(HavePrefix("--http-keepalive=")))
}

// Under uWSGI's default of 4096 bytes for a request's line and headers, a
// logged-in request whose signed-cookie session carries a grown catalog is
// dropped: uWSGI logs "invalid request block size: <n> (max 4096)...skip",
// closes the connection without a response, and the gateway answers 503 to
// every request after the login. uWSGI reads the flag wherever it sits in the
// command, so the test checks its value; TestPinHorizonDeployment pins the
// order of the whole command.
func TestUWSGICommand_BufferSize(t *testing.T) {
	g := NewGomegaWithT(t)

	cmd := uwsgiCommand(horizonv1alpha1.DefaultUWSGIProcesses, horizonv1alpha1.DefaultUWSGIThreads)

	j := slices.Index(cmd, "--buffer-size")
	g.Expect(j).To(BeNumerically(">=", 0), "the command must carry --buffer-size")
	g.Expect(len(cmd)).To(BeNumerically(">", j+1))
	g.Expect(cmd[j+1]).To(Equal("65535"))
	count := 0
	for _, arg := range cmd {
		if arg == "--buffer-size" {
			count++
		}
	}
	g.Expect(count).To(Equal(1), "--buffer-size must occur once")
	g.Expect(cmd).NotTo(ContainElement(HavePrefix("--buffer-size=")))
}

// uWSGI's HTTP router sizes a table by the open-files limit, and on a node that
// hands out 1073741816 the kernel OOM-kills it at start. The dashboard carries
// the flag of the API operators in the place deployment.BuildUWSGICommand puts
// it: directly before --master.
func TestUWSGICommand_MaxFD(t *testing.T) {
	g := NewGomegaWithT(t)

	cmd := uwsgiCommand(horizonv1alpha1.DefaultUWSGIProcesses, horizonv1alpha1.DefaultUWSGIThreads)
	args := deployment.UWSGIMaxFDArgs()

	count := 0
	for _, arg := range cmd {
		if arg == "--max-fd" {
			count++
		}
	}
	g.Expect(count).To(Equal(1), "--max-fd must occur once")
	i := slices.Index(cmd, "--master")
	g.Expect(i).To(BeNumerically(">=", len(args)), "the command must carry --master after --max-fd")
	g.Expect(cmd[i-len(args) : i]).To(Equal(args))
}

func TestBuildHorizonDeployment_NoHashAnnotationWhenDigestEmpty(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()

	deploy := buildHorizonDeployment(h, "cm", "")

	g.Expect(deploy.Spec.Template.Annotations).NotTo(HaveKey(secretKeyHashAnnotation))
}

// The first render of the login page after a start loads Django's URL routing,
// the templates and the offline-compression manifest on two uWSGI processes of
// one thread each, and on a contended node or under a CPU limit it can take
// longer than the kubelet's 1s default probe timeout. Every attempt then times
// out, and after 30 failures the kubelet restarts a container that was about
// to come up. The startup probe carries the sibling operators' 30x10s budget
// with an 8s timeout. The timeout stays below the 10s period: the kubelet runs
// one attempt at a time, so a longer timeout would push the attempt after
// every timed-out one past the period and the budget past the 300 seconds the
// reference page states. The invariant is checked before the exact values, so
// a changed timeout or period reports this reason.
func TestBuildHorizonDeployment_StartupProbeOutlastsSlowColdStarts(t *testing.T) {
	g := NewGomegaWithT(t)

	deploy := buildHorizonDeployment(testHorizon(), "cm", "")
	container := findContainer(t, deploy.Spec.Template.Spec.Containers, "horizon")

	g.Expect(container.StartupProbe).NotTo(BeNil())
	g.Expect(container.StartupProbe.HTTPGet).NotTo(BeNil())
	g.Expect(container.StartupProbe.HTTPGet.Path).To(Equal(dashboardLoginPath))
	g.Expect(container.StartupProbe.HTTPGet.Port.IntValue()).To(Equal(int(horizonAPIPort)))
	g.Expect(container.StartupProbe.TimeoutSeconds).To(BeNumerically("<", container.StartupProbe.PeriodSeconds),
		"a timeout at or above the period spaces the attempts after timed-out ones by the timeout and stretches the budget past FailureThreshold x PeriodSeconds")
	g.Expect(container.StartupProbe.FailureThreshold).To(Equal(int32(30)))
	g.Expect(container.StartupProbe.PeriodSeconds).To(Equal(int32(10)))
	g.Expect(container.StartupProbe.TimeoutSeconds).To(Equal(int32(8)))
}

func TestBuildHorizonDeployment_AutoscalingLeavesReplicasUnmanaged(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	h.Spec.Autoscaling = autoscalingSpecWithCPU(2, 5)

	deploy := buildHorizonDeployment(h, "cm", "")

	g.Expect(deploy.Spec.Replicas).To(BeNil(),
		"replicas must stay unmanaged when the HPA owns the count")
}

func TestReconcileDeployment_NotReadySetsConditionAndRequeues(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	r := newTestReconciler(testScheme(), h)

	res, err := r.reconcileDeployment(context.Background(), r.Client, h, "cm-name", "")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
	cond := conditions.GetCondition(h.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForDeployment"))
	g.Expect(h.Status.Endpoint).To(BeEmpty())
}

func TestReconcileDeployment_ReadySetsEndpoint(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	r := newTestReconciler(testScheme(), h)
	ctx := context.Background()

	// First pass creates the Deployment; then simulate availability.
	_, err := r.reconcileDeployment(ctx, r.Client, h, "cm-name", "")
	g.Expect(err).NotTo(HaveOccurred())

	var deploy appsv1.Deployment
	key := types.NamespacedName{Namespace: "default", Name: "test-horizon"}
	g.Expect(r.Get(ctx, key, &deploy)).To(Succeed())
	deploy.Status.ReadyReplicas = 3
	deploy.Status.AvailableReplicas = 3
	deploy.Status.UpdatedReplicas = 3
	deploy.Status.Replicas = 3
	deploy.Status.Conditions = []appsv1.DeploymentCondition{{
		Type:   appsv1.DeploymentAvailable,
		Status: corev1.ConditionTrue,
	}}
	g.Expect(r.Status().Update(ctx, &deploy)).To(Succeed())

	res, err := r.reconcileDeployment(ctx, r.Client, h, "cm-name", "")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(h.Status.Endpoint).To(Equal("http://test-horizon.default.svc.cluster.local:8080/"))
	cond := conditions.GetCondition(h.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
}

// TestReconcileDeployment_StalledRolloutIsNotReady pins that the pods of a
// previous template cannot vouch for a rollout. Under the default surge
// strategy the old replicas keep the Deployment available while a new pod
// fails its probes, so availability alone would report DeploymentReady=True
// for a configuration that never started.
func TestReconcileDeployment_StalledRolloutIsNotReady(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()
	r := newTestReconciler(testScheme(), h)
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "default", Name: "test-horizon"}

	_, err := r.reconcileDeployment(ctx, r.Client, h, "cm-name", "")
	g.Expect(err).NotTo(HaveOccurred())
	var deploy appsv1.Deployment
	g.Expect(r.Get(ctx, key, &deploy)).To(Succeed())
	// Three old pods ready and available, one surge pod of the new template
	// that never becomes ready.
	deploy.Status.ReadyReplicas = 3
	deploy.Status.AvailableReplicas = 3
	deploy.Status.UpdatedReplicas = 1
	deploy.Status.Replicas = 4
	deploy.Status.Conditions = []appsv1.DeploymentCondition{{
		Type:   appsv1.DeploymentAvailable,
		Status: corev1.ConditionTrue,
	}}
	g.Expect(r.Status().Update(ctx, &deploy)).To(Succeed())

	res, err := r.reconcileDeployment(ctx, r.Client, h, "cm-name", "")

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
	cond := conditions.GetCondition(h.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForDeployment"))
	g.Expect(cond.Message).To(ContainSubstring("current pod template"))
}

// TestReconcileDeployment_SelectorsNarrowOnlyAfterRollout pins the two-phase
// narrowing of the dashboard Service selector. EnsureDeployment is a
// Server-Side Apply that returns as soon as the API server accepts the pod
// template, so narrowing to app.kubernetes.io/component=api in the same pass
// would drop every pod still running from the pre-upgrade template out of the
// EndpointSlices — the Service would have no backends at all until the first
// re-rolled pod passed its probes, and a rollout that wedges would never
// repool them. The PDB selector, by contrast, covers the dashboard pods in
// every phase — labelled or not, see buildPodDisruptionBudget.
func TestReconcileDeployment_SelectorsNarrowOnlyAfterRollout(t *testing.T) {
	cases := []struct {
		name string
		// updatedReplicas is what the deployment controller reports; a value
		// below the replica count means old-template pods are still counted
		// and still serving.
		updatedReplicas int32
		totalReplicas   int32
		narrowed        bool
	}{
		{name: "rollout in flight", updatedReplicas: 1, totalReplicas: 4, narrowed: false},
		{name: "fully rolled out", updatedReplicas: 3, totalReplicas: 3, narrowed: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := testHorizon()
			r := newTestReconciler(testScheme(), h)
			ctx := context.Background()

			// First pass creates the Deployment; then stamp the rollout state.
			_, err := r.reconcileDeployment(ctx, r.Client, h, "cm-name", "")
			g.Expect(err).NotTo(HaveOccurred())

			key := types.NamespacedName{Namespace: "default", Name: "test-horizon"}
			var deploy appsv1.Deployment
			g.Expect(r.Get(ctx, key, &deploy)).To(Succeed())
			deploy.Status.ReadyReplicas = 3
			deploy.Status.UpdatedReplicas = tc.updatedReplicas
			deploy.Status.Replicas = tc.totalReplicas
			deploy.Status.Conditions = []appsv1.DeploymentCondition{{
				Type:   appsv1.DeploymentAvailable,
				Status: corev1.ConditionTrue,
			}}
			g.Expect(r.Status().Update(ctx, &deploy)).To(Succeed())

			_, err = r.reconcileDeployment(ctx, r.Client, h, "cm-name", "")
			g.Expect(err).NotTo(HaveOccurred())

			var svc corev1.Service
			g.Expect(r.Get(ctx, key, &svc)).To(Succeed())
			var pdb policyv1.PodDisruptionBudget
			g.Expect(r.Get(ctx, key, &pdb)).To(Succeed())

			if tc.narrowed {
				g.Expect(svc.Spec.Selector).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI))
			} else {
				g.Expect(svc.Spec.Selector).NotTo(HaveKey(naming.LabelKeyComponent),
					"pods from the pre-upgrade template must stay in the EndpointSlices until the rollout completes")
			}
			// Either way the dashboard pods must satisfy the Service selector,
			// or it has no backends at all.
			podLabels := buildHorizonDeployment(h, "cm-name", "").Spec.Template.Labels
			g.Expect(labels.SelectorFromSet(svc.Spec.Selector).Matches(labels.Set(podLabels))).To(BeTrue())
			// The budget covers the dashboard pods in BOTH phases, the
			// pre-upgrade ones included. Anything else leaves the pods that are
			// actually serving outside every budget for the whole migration —
			// and forever if the rollout wedges — because the eviction API only
			// consults budgets matching the pod being evicted.
			pdbSelector, err := metav1.LabelSelectorAsSelector(pdb.Spec.Selector)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(pdbSelector.Matches(labels.Set(podLabels))).To(BeTrue(),
				"the budget must cover the dashboard pods")
			g.Expect(pdbSelector.Matches(labels.Set(commonLabels(h)))).To(BeTrue(),
				"the budget must cover dashboard pods from a template predating the component label")
		})
	}
}

// TestReconcileDeployment_NarrowedServiceSelectorNeverWidens pins the latch on
// the two-phase narrowing. deployment.TemplateConverged turns false on every
// later rollout, so deriving the selector from it on every pass would not
// migrate the Service once but oscillate it.
func TestReconcileDeployment_NarrowedServiceSelectorNeverWidens(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	h := testHorizon()
	r := newTestReconciler(testScheme(), h)
	key := types.NamespacedName{Namespace: "default", Name: "test-horizon"}

	// Pass 1 creates the Deployment; stamping full convergence and reconciling
	// again completes the migration and narrows the Service selector.
	_, err := r.reconcileDeployment(ctx, r.Client, h, "cm-name", "")
	g.Expect(err).NotTo(HaveOccurred())
	var deploy appsv1.Deployment
	g.Expect(r.Get(ctx, key, &deploy)).To(Succeed())
	deploy.Status.ReadyReplicas = 3
	deploy.Status.UpdatedReplicas = 3
	deploy.Status.Replicas = 3
	deploy.Status.Conditions = []appsv1.DeploymentCondition{{
		Type:   appsv1.DeploymentAvailable,
		Status: corev1.ConditionTrue,
	}}
	g.Expect(r.Status().Update(ctx, &deploy)).To(Succeed())

	_, err = r.reconcileDeployment(ctx, r.Client, h, "cm-name", "")
	g.Expect(err).NotTo(HaveOccurred())
	var svc corev1.Service
	g.Expect(r.Get(ctx, key, &svc)).To(Succeed())
	g.Expect(svc.Spec.Selector).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI))

	// A later rollout drops the Deployment back below full convergence. The
	// Deployment is watched without a generation predicate, so this status
	// transition drives a reconcile of its own.
	g.Expect(r.Get(ctx, key, &deploy)).To(Succeed())
	deploy.Status.UpdatedReplicas = 1
	deploy.Status.Replicas = 4
	g.Expect(r.Status().Update(ctx, &deploy)).To(Succeed())

	_, err = r.reconcileDeployment(ctx, r.Client, h, "cm-name", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Get(ctx, key, &svc)).To(Succeed())
	g.Expect(svc.Spec.Selector).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI),
		"an already narrowed Service selector must never widen again — every pod template this operator builds carries the component label")
}

func TestBuildHorizonService_Port8080(t *testing.T) {
	g := NewGomegaWithT(t)
	h := testHorizon()

	svc := buildHorizonService(h, true)

	g.Expect(svc.Name).To(Equal("test-horizon"))
	g.Expect(svc.Spec.Ports).To(HaveLen(1))
	g.Expect(svc.Spec.Ports[0].Port).To(Equal(int32(8080)))
	// The Service routes to a numeric targetPort, which admits any pod of this
	// instance regardless of the ports it declares, and a pod without a
	// readiness probe counts as Ready as soon as it starts. The component key
	// is what keeps a workload other than the dashboard from becoming an
	// endpoint with nothing listening on 8080.
	g.Expect(svc.Spec.Selector).To(Equal(map[string]string{
		"app.kubernetes.io/name":      "horizon",
		"app.kubernetes.io/instance":  "test-horizon",
		"app.kubernetes.io/component": "api",
	}))

	// The dashboard pods must keep satisfying the selector, or the Service
	// would have no backends at all.
	podLabels := buildHorizonDeployment(h, "cm", "").Spec.Template.Labels
	g.Expect(labels.SelectorFromSet(svc.Spec.Selector).Matches(labels.Set(podLabels))).To(BeTrue(),
		"the dashboard pod template must satisfy the Service selector")
}

// TestBuildHorizonDeployment_RendersResourceDefaults verifies that a CR whose
// spec.deployment.resources names nothing renders the defaults for the default
// two uWSGI processes of four threads each: a 70m CPU request, no CPU limit,
// and 912Mi as memory request and limit.
func TestBuildHorizonDeployment_RendersResourceDefaults(t *testing.T) {
	g := NewGomegaWithT(t)

	deploy := buildHorizonDeployment(testHorizon(), "cm", "")

	g.Expect(deploy.Spec.Template.Spec.Containers[0].Resources).To(Equal(testutil.RenderedResourceDefaults("912Mi")))
}

// TestBuildHorizonDeployment_UWSGICounts pins how spec.uwsgi reaches the
// command and the memory default: a nil block and an unset count resolve to
// DefaultUWSGIProcesses and DefaultUWSGIThreads, and a set count replaces the
// default in both places.
func TestBuildHorizonDeployment_UWSGICounts(t *testing.T) {
	cases := []struct {
		name               string
		uwsgi              *horizonv1alpha1.UWSGISpec
		processes, threads string
		memory             string
	}{
		{name: "nil block", uwsgi: nil, processes: "2", threads: "4", memory: "912Mi"},
		{name: "empty block", uwsgi: &horizonv1alpha1.UWSGISpec{}, processes: "2", threads: "4", memory: "912Mi"},
		{name: "processes only", uwsgi: &horizonv1alpha1.UWSGISpec{Processes: 3}, processes: "3", threads: "4", memory: "1360Mi"},
		{name: "one thread", uwsgi: &horizonv1alpha1.UWSGISpec{Threads: 1}, processes: "2", threads: "1", memory: "720Mi"},
		{name: "both", uwsgi: &horizonv1alpha1.UWSGISpec{Processes: 4, Threads: 2}, processes: "4", threads: "2", memory: "1552Mi"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			h := testHorizon()
			h.Spec.UWSGI = tc.uwsgi

			container := buildHorizonDeployment(h, "cm", "").Spec.Template.Spec.Containers[0]

			i := slices.Index(container.Command, "--processes")
			g.Expect(i).To(BeNumerically(">=", 0), "the command must carry --processes")
			g.Expect(container.Command[i : i+4]).To(Equal([]string{"--processes", tc.processes, "--threads", tc.threads}))
			g.Expect(container.Resources).To(Equal(testutil.RenderedResourceDefaults(tc.memory)))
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
	horizon := testHorizon()
	horizon.Spec.Deployment.Replicas = 3
	horizon.Spec.Autoscaling = &horizonv1alpha1.AutoscalingSpec{
		MinReplicas:          ptr.To(int32(1)),
		MaxReplicas:          5,
		TargetCPUUtilization: ptr.To(int32(80)),
	}

	pdb := buildPodDisruptionBudget(horizon)
	g.Expect(pdb.Spec.MaxUnavailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(pdb.Spec.MinAvailable).To(BeNil())

	horizon.Spec.Autoscaling = nil
	pdb = buildPodDisruptionBudget(horizon)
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
	horizon := testHorizon()
	horizon.Spec.Deployment.Replicas = 3
	unset := buildPodDisruptionBudget(horizon)
	g.Expect(unset.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(unset.Spec.MaxUnavailable).To(BeNil())

	horizon.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1))}
	set := buildPodDisruptionBudget(horizon)
	g.Expect(set.Spec.MaxUnavailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(set.Spec.MinAvailable).To(BeNil())
	g.Expect(set.Spec.Selector).To(Equal(unset.Spec.Selector))

	horizon.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(3))}
	blocking := buildPodDisruptionBudget(horizon)
	g.Expect(blocking.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(blocking.Spec.MaxUnavailable).To(BeNil())
	g.Expect(blocking.Spec.Selector).To(Equal(unset.Spec.Selector))
}

// TestHorizonWorkloads_ImagePullPolicy pins the pull policy of every container
// and init container of every workload the operator renders from spec.image:
// a tag without pullPolicy resolves to Always, a digest to IfNotPresent,
// and an explicit pullPolicy wins over both.
func TestHorizonWorkloads_ImagePullPolicy(t *testing.T) {
	podSpecs := func(o *horizonv1alpha1.Horizon) map[string]corev1.PodSpec {
		return map[string]corev1.PodSpec{
			"api": buildHorizonDeployment(o, "cm", "").Spec.Template.Spec,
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
			o := testHorizon()
			tc.mutate(&o.Spec.Image)

			specs := podSpecs(o)
			g.Expect(specs).To(HaveLen(1))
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
