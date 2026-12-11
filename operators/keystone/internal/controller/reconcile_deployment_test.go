// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/naming"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

func deployTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = policyv1.AddToScheme(s)
	_ = keystonev1alpha1.AddToScheme(s)
	return s
}

func deployTestKeystone() *keystonev1alpha1.Keystone {
	return &keystonev1alpha1.Keystone{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-keystone",
			Namespace:  "default",
			UID:        "ks-uid",
			Generation: 1,
		},
		Spec: keystonev1alpha1.KeystoneSpec{
			Deployment: keystonev1alpha1.DeploymentSpec{
				Replicas: 3,
			},
			Image: commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone", Tag: "2026.1"},
			Database: commonv1.DatabaseSpec{
				Host:      "db.example.com",
				Port:      3306,
				Database:  "keystone",
				SecretRef: commonv1.SecretRefSpec{Name: "keystone-db-credentials"},
			},
			Cache: commonv1.CacheSpec{Backend: "dogpile.cache.pymemcache", Servers: []string{"mc:11211"}},
			Bootstrap: keystonev1alpha1.BootstrapSpec{
				AdminUser:              "admin",
				AdminPasswordSecretRef: commonv1.SecretRefSpec{Name: "keystone-admin"},
				Region:                 "RegionOne",
			},
		},
	}
}

func newDeployTestReconciler(s *runtime.Scheme, objs ...client.Object) *KeystoneReconciler {
	cb := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...)
	cb = cb.WithStatusSubresource(&keystonev1alpha1.Keystone{})
	return &KeystoneReconciler{
		Client:   cb.Build(),
		Scheme:   s,
		Recorder: record.NewFakeRecorder(10),
	}
}

// The API Deployment records the cap sizing its spec computes, on the object
// and not the pod template, so the database step can tell whether the running
// fleet is the one the cap was sized for without rolling a pod.
func TestBuildKeystoneDeployment_StampsTheConnectionCapSizing(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Autoscaling = &keystonev1alpha1.AutoscalingSpec{MaxReplicas: 6}

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Annotations).To(HaveKeyWithValue(deployment.SQLConnectionCapAnnotation, "82"))
	g.Expect(deploy.Spec.Template.Annotations).NotTo(HaveKey(deployment.SQLConnectionCapAnnotation))
}

// readyDeployment returns a Deployment that matches what buildKeystoneDeployment
// would produce, but with status indicating it is available and ready.
func readyDeployment(ks *keystonev1alpha1.Keystone, configMapName string) *appsv1.Deployment {
	deploy := buildKeystoneDeployment(ks, configMapName, "", "", nil)
	replicas := int32(ks.Spec.Deployment.Replicas)
	deploy.Spec.Replicas = &replicas
	deploy.Generation = 1
	deploy.Status.ObservedGeneration = 1
	deploy.Status.ReadyReplicas = replicas
	// A ready Deployment in these tests is also fully rolled out — every replica
	// updated, available and counted, no surge pod left — so the RollingUpdate →
	// Contracting flip (which gates on full convergence, not surge-tolerant
	// readiness) fires.
	deploy.Status.AvailableReplicas = replicas
	deploy.Status.UpdatedReplicas = replicas
	deploy.Status.Replicas = replicas
	deploy.Status.Conditions = []appsv1.DeploymentCondition{
		{
			Type:   appsv1.DeploymentAvailable,
			Status: corev1.ConditionTrue,
		},
	}
	return deploy
}

// notReadyDeployment returns a Deployment that exists but is not yet available.
func notReadyDeployment(ks *keystonev1alpha1.Keystone, configMapName string) *appsv1.Deployment {
	deploy := buildKeystoneDeployment(ks, configMapName, "", "", nil)
	deploy.Generation = 1
	deploy.Status.ObservedGeneration = 1
	deploy.Status.ReadyReplicas = 0
	return deploy
}

func TestReconcileDeployment_DeploymentAndServiceCreated(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	r := newDeployTestReconciler(s, ks)

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	// Deployment just created, not ready yet — should requeue.
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))

	// Verify Deployment was created.
	var deploy appsv1.Deployment
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &deploy)).To(Succeed())

	// Verify Service was created.
	var svc corev1.Service
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &svc)).To(Succeed())
}

func TestReconcileDeployment_NotReady_Requeues(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	deploy := notReadyDeployment(ks, "keystone-config-abc123")
	r := newDeployTestReconciler(s, ks, deploy)

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))

	cond := meta.FindStatusCondition(ks.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForDeployment"))
}

func TestReconcileDeployment_Ready_SetsEndpoint(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	deploy := readyDeployment(ks, "keystone-config-abc123")
	r := newDeployTestReconciler(s, ks, deploy)

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(BeZero())

	cond := meta.FindStatusCondition(ks.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("DeploymentReady"))

	g.Expect(ks.Status.Endpoint).To(Equal("http://test-keystone.default.svc.cluster.local:5000/v3"))
}

func TestReconcileDeployment_OwnerReferences(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	r := newDeployTestReconciler(s, ks)

	_, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	// Verify Deployment has owner reference.
	var deploy appsv1.Deployment
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &deploy)).To(Succeed())
	g.Expect(deploy.OwnerReferences).To(HaveLen(1))
	g.Expect(deploy.OwnerReferences[0].Name).To(Equal("test-keystone"))

	// Verify Service has owner reference.
	var svc corev1.Service
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &svc)).To(Succeed())
	g.Expect(svc.OwnerReferences).To(HaveLen(1))
	g.Expect(svc.OwnerReferences[0].Name).To(Equal("test-keystone"))
}

func TestReconcileDeployment_DeploymentSpec(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	// Seed a fully rolled-out Deployment so the Service assertions below see
	// the converged selector; it is narrowed to the API component only once
	// every live pod carries the label (see
	// TestReconcileDeployment_SelectorsNarrowOnlyAfterRollout).
	r := newDeployTestReconciler(s, ks, readyDeployment(ks, "keystone-config-abc123"))

	_, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	var deploy appsv1.Deployment
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &deploy)).To(Succeed())

	// Verify replicas.
	g.Expect(deploy.Spec.Replicas).NotTo(BeNil())
	g.Expect(*deploy.Spec.Replicas).To(Equal(int32(3)))

	// Verify container spec.
	g.Expect(deploy.Spec.Template.Spec.Containers).To(HaveLen(1))
	container := deploy.Spec.Template.Spec.Containers[0]
	g.Expect(container.Name).To(Equal("keystone"))
	g.Expect(container.Image).To(Equal("ghcr.io/c5c3/keystone:2026.1"))

	// Verify port.
	g.Expect(container.Ports).To(HaveLen(1))
	g.Expect(container.Ports[0].ContainerPort).To(Equal(int32(5000)))
	g.Expect(container.Ports[0].Name).To(Equal("keystone"))

	// Verify liveness probe uses TCPSocket a TCP-only check ensures
	// the uWSGI process is alive without exercising the database code path,
	// preventing unnecessary pod restarts during transient DB outages.
	g.Expect(container.LivenessProbe).NotTo(BeNil())
	g.Expect(container.LivenessProbe.TCPSocket).NotTo(BeNil(), "liveness probe must use TCPSocket")
	g.Expect(container.LivenessProbe.TCPSocket.Port.IntValue()).To(Equal(5000))
	g.Expect(container.LivenessProbe.HTTPGet).To(BeNil(), "liveness probe must not use HTTPGet")
	g.Expect(container.LivenessProbe.InitialDelaySeconds).To(Equal(int32(15)))
	g.Expect(container.LivenessProbe.PeriodSeconds).To(Equal(int32(20)))
	g.Expect(container.LivenessProbe.TimeoutSeconds).To(Equal(int32(10)))

	// Verify readiness probe (SC-CHAOS-006): a database-aware exec probe that
	// TCP-connects to the DB endpoint from inside the keystone pod, so a
	// keystone-side loss of database connectivity depools the pod
	// (DeploymentReady=False) instead of going unobserved. /v3 is served without
	// the database and therefore cannot detect a lost DB connection.
	g.Expect(container.ReadinessProbe).NotTo(BeNil())
	g.Expect(container.ReadinessProbe.HTTPGet).To(BeNil(), "readiness probe must not use HTTPGet (/v3 ignores the DB)")
	g.Expect(container.ReadinessProbe.Exec).NotTo(BeNil(), "readiness probe must use exec")
	g.Expect(container.ReadinessProbe.Exec.Command).To(HaveLen(3))
	g.Expect(container.ReadinessProbe.Exec.Command[0]).To(Equal("/bin/sh"))
	g.Expect(container.ReadinessProbe.Exec.Command[1]).To(Equal("-c"))
	g.Expect(container.ReadinessProbe.Exec.Command[2]).To(ContainSubstring("OS_DATABASE__CONNECTION"))
	g.Expect(container.ReadinessProbe.Exec.Command[2]).To(ContainSubstring("create_connection"))
	// Timings tolerate a slow-but-reachable DB (chaos latency ~10s + 2s jitter):
	// probe timeout > connect timeout, with 6 failures before depooling, and a
	// 10 s period that returns the Pod about 10 s after the DB answers.
	g.Expect(container.ReadinessProbe.InitialDelaySeconds).To(Equal(int32(10)))
	g.Expect(container.ReadinessProbe.PeriodSeconds).To(Equal(int32(10)))
	g.Expect(container.ReadinessProbe.TimeoutSeconds).To(Equal(int32(25)))
	g.Expect(container.ReadinessProbe.FailureThreshold).To(Equal(int32(6)))

	// Verify startup probe httpGet /v3 port 5000 with generous
	// failure threshold to survive slow cold starts (large DB, cold caches).
	g.Expect(container.StartupProbe).NotTo(BeNil())
	g.Expect(container.StartupProbe.HTTPGet).NotTo(BeNil())
	g.Expect(container.StartupProbe.HTTPGet.Path).To(Equal("/v3"))
	g.Expect(container.StartupProbe.HTTPGet.Port.IntValue()).To(Equal(5000))
	g.Expect(container.StartupProbe.FailureThreshold).To(Equal(int32(30)))
	g.Expect(container.StartupProbe.PeriodSeconds).To(Equal(int32(10)))

	// Verify preStop lifecycle hook 5-second sleep before
	// SIGTERM gives kube-proxy time to propagate endpoint removal.
	g.Expect(container.Lifecycle).NotTo(BeNil())
	g.Expect(container.Lifecycle.PreStop).NotTo(BeNil())
	g.Expect(container.Lifecycle.PreStop.Exec).NotTo(BeNil())
	g.Expect(container.Lifecycle.PreStop.Exec.Command).To(Equal([]string{"/bin/sh", "-c", "sleep 5"}))
	g.Expect(container.Lifecycle.PreStop.HTTPGet).To(BeNil(), "preStop must use exec, not httpGet")

	// Verify terminationGracePeriodSeconds 30s gives 5s for
	// preStop sleep + 25s for uWSGI to drain in-flight requests.
	g.Expect(deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).NotTo(BeNil())
	g.Expect(*deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(int64(30)))

	// Verify volume mounts.
	g.Expect(container.VolumeMounts).To(HaveLen(3))
	var configMount, fernetMount, credentialMount corev1.VolumeMount
	for _, vm := range container.VolumeMounts {
		switch vm.Name {
		case "config":
			configMount = vm
		case "fernet-keys":
			fernetMount = vm
		case "credential-keys":
			credentialMount = vm
		}
	}
	g.Expect(configMount.MountPath).To(Equal("/etc/keystone/keystone.conf.d/"))
	g.Expect(configMount.ReadOnly).To(BeTrue())
	g.Expect(fernetMount.MountPath).To(Equal("/etc/keystone/fernet-keys/"))
	g.Expect(fernetMount.ReadOnly).To(BeTrue())
	g.Expect(credentialMount.MountPath).To(Equal("/etc/keystone/credential-keys/"))
	g.Expect(credentialMount.ReadOnly).To(BeTrue())

	// Verify SecurityContext satisfies PSS Restricted profile.
	expectRestrictedSecurityContext(g, &container)

	// Verify volumes.
	g.Expect(deploy.Spec.Template.Spec.Volumes).To(HaveLen(3))
	var configVol, fernetVol, credentialVol corev1.Volume
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		switch v.Name {
		case "config":
			configVol = v
		case "fernet-keys":
			fernetVol = v
		case "credential-keys":
			credentialVol = v
		}
	}
	g.Expect(configVol.ConfigMap).NotTo(BeNil())
	g.Expect(configVol.ConfigMap.Name).To(Equal("keystone-config-abc123"))
	g.Expect(fernetVol.Secret).NotTo(BeNil())
	g.Expect(fernetVol.Secret.SecretName).To(Equal("test-keystone-fernet-keys"))
	g.Expect(credentialVol.Secret).NotTo(BeNil())
	g.Expect(credentialVol.Secret.SecretName).To(Equal("test-keystone-credential-keys"))
	g.Expect(credentialVol.Secret.Optional).To(BeNil(), "credential-keys volume should not be optional now that credential key management is implemented")

	// Verify labels on Deployment ObjectMeta, pod template, and selector.
	g.Expect(deploy.Labels).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(deploy.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	g.Expect(deploy.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "keystone-operator"))
	g.Expect(deploy.Labels).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI))
	g.Expect(deploy.Spec.Template.Labels).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(deploy.Spec.Template.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	g.Expect(deploy.Spec.Template.Labels).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI))
	g.Expect(deploy.Spec.Selector.MatchLabels).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(deploy.Spec.Selector.MatchLabels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	// The Deployment selector is immutable, so the component key must stay out
	// of it: adding one would force a delete/recreate of every live Deployment.
	g.Expect(deploy.Spec.Selector.MatchLabels).NotTo(HaveKey(naming.LabelKeyComponent))

	// Verify Service spec.
	var svc corev1.Service
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &svc)).To(Succeed())
	g.Expect(svc.Spec.Ports).To(HaveLen(1))
	g.Expect(svc.Spec.Ports[0].Port).To(Equal(int32(5000)))
	g.Expect(svc.Spec.Ports[0].TargetPort.IntValue()).To(Equal(5000))
	g.Expect(svc.Spec.Ports[0].Protocol).To(Equal(corev1.ProtocolTCP))
	g.Expect(svc.Labels).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(svc.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	g.Expect(svc.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "keystone-operator"))
	g.Expect(svc.Spec.Selector).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(svc.Spec.Selector).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	g.Expect(svc.Spec.Selector).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI))
}

// TestBuildKeystoneDeployment_NilReplicasWhenAutoscaling verifies that the
// Deployment builder leaves .spec.replicas nil when spec.autoscaling is set (so
// the HorizontalPodAutoscaler owns the count) and sets it to spec.replicas
// otherwise. This is the source side of the fix that stops the operator from
// fighting the HPA over the replica count (issue #462).
func TestBuildKeystoneDeployment_NilReplicasWhenAutoscaling(t *testing.T) {
	g := NewGomegaWithT(t)

	// Autoscaling enabled: replicas must be left unmanaged.
	ksAuto := deployTestKeystone()
	ksAuto.Spec.Autoscaling = &keystonev1alpha1.AutoscalingSpec{
		MaxReplicas:          6,
		TargetCPUUtilization: int32Ptr(80),
	}
	deployAuto := buildKeystoneDeployment(ksAuto, "keystone-config-abc123", "", "", nil)
	g.Expect(deployAuto.Spec.Replicas).To(BeNil(), "replicas must be nil when autoscaling is set so the HPA owns the count")

	// Autoscaling disabled: replicas must equal spec.replicas.
	ksStatic := deployTestKeystone()
	ksStatic.Spec.Deployment.Replicas = 3
	deployStatic := buildKeystoneDeployment(ksStatic, "keystone-config-abc123", "", "", nil)
	g.Expect(deployStatic.Spec.Replicas).NotTo(BeNil())
	g.Expect(*deployStatic.Spec.Replicas).To(Equal(int32(3)))
}

// TestBuildKeystoneDeployment_ZeroReplicasFallsBackToDefault verifies that when a
// Keystone reaches the reconciler with a zero-valued spec.deployment.replicas — a
// spec that bypassed the mutating webhook, or one that omitted the spec.deployment
// block so the nested +kubebuilder:default=3 never materialized — the Deployment
// is rendered at the default replica count instead of being scaled to zero pods.
// Without the deployment.EffectiveReplicas fallback, deploymentReplicas would return a
// pointer to 0 and patch every non-autoscaled Keystone Deployment to zero.
func TestBuildKeystoneDeployment_ZeroReplicasFallsBackToDefault(t *testing.T) {
	g := NewGomegaWithT(t)

	ks := deployTestKeystone()
	ks.Spec.Deployment.Replicas = 0 // webhook-bypassed / deployment-block-omitting spec

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Replicas).NotTo(BeNil())
	g.Expect(*deploy.Spec.Replicas).To(Equal(keystonev1alpha1.DefaultReplicas),
		"a zero-valued spec.deployment.replicas must normalize to the default, not scale the Deployment to zero")
}

// TestReconcileDeployment_AutoscalingPreservesLiveReplicas verifies the
// end-to-end behavior the issue describes: with autoscaling enabled and a live
// Deployment whose replica count was scaled by the HPA to a value different
// from spec.replicas, reconcileDeployment must not reset .spec.replicas — the
// HPA-owned count is preserved instead of triggering a scale-up/scale-down loop
// (issue #462).
func TestReconcileDeployment_AutoscalingPreservesLiveReplicas(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	ks.Spec.Deployment.Replicas = 3
	ks.Spec.Autoscaling = &keystonev1alpha1.AutoscalingSpec{
		MaxReplicas:          6,
		TargetCPUUtilization: int32Ptr(80),
	}

	// Seed a live Deployment that the HPA has already scaled to 5. The selector
	// is produced by buildKeystoneDeployment, so EnsureDeployment takes the
	// update path (not the selector-migration delete path).
	live := readyDeployment(ks, "keystone-config-abc123")
	live.Spec.Replicas = int32Ptr(5)
	live.Status.ReadyReplicas = 5
	r := newDeployTestReconciler(s, ks, live)

	_, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	var deploy appsv1.Deployment
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &deploy)).To(Succeed())
	g.Expect(deploy.Spec.Replicas).NotTo(BeNil())
	g.Expect(*deploy.Spec.Replicas).To(Equal(int32(5)), "HPA-scaled replica count must be preserved, not reset to spec.replicas")
}

// restrict mode on mounted Fernet/credential key Secret volumes.

// TestBuildKeystoneDeployment_PodSecurityContextSetsFSGroup verifies that the
// Pod template carries SecurityContext.FSGroup = deployment.OpenStackUID so that mounted
// Secret volumes are owned by the openstack group. With DefaultMode 0o400 this
// keeps the key files unreadable for others, which is what the patched Keystone
// "key_repository is world readable" check (keystone patch 0005) tests.
// All other PodSecurityContext fields must remain nil — Pod-level FSGroup is
// orthogonal to the container-level PSS-Restricted SecurityContext.
func TestBuildKeystoneDeployment_PodSecurityContextSetsFSGroup(t *testing.T) {
	g := NewGomegaWithT(t)

	deploy := buildKeystoneDeployment(deployTestKeystone(), "keystone-config-abc123", "", "", nil)

	psc := deploy.Spec.Template.Spec.SecurityContext
	g.Expect(psc).NotTo(BeNil(), "PodSecurityContext must be set so FSGroup applies")
	g.Expect(psc.FSGroup).NotTo(BeNil(), "FSGroup must be set on PodSecurityContext")
	g.Expect(*psc.FSGroup).To(Equal(deployment.OpenStackUID), "FSGroup must equal the openstack UID/GID (42424)")

	// do not set any other Pod-level SecurityContext field. Pod-level
	// RunAs* / Seccomp / SELinux / AppArmor would conflict with or override
	// the container-level SecurityContext.
	g.Expect(psc.RunAsUser).To(BeNil(), "RunAsUser must stay container-level")
	g.Expect(psc.RunAsGroup).To(BeNil(), "RunAsGroup must stay container-level")
	g.Expect(psc.RunAsNonRoot).To(BeNil(), "RunAsNonRoot must stay container-level")
	g.Expect(psc.SeccompProfile).To(BeNil(), "SeccompProfile must stay container-level")
	g.Expect(psc.FSGroupChangePolicy).To(BeNil(), "FSGroupChangePolicy must remain unset (default Always is intentional)")
	g.Expect(psc.SupplementalGroups).To(BeNil(), "SupplementalGroups must remain unset")
	g.Expect(psc.SELinuxOptions).To(BeNil(), "SELinuxOptions must remain unset")
	g.Expect(psc.WindowsOptions).To(BeNil(), "WindowsOptions must remain unset")
	g.Expect(psc.Sysctls).To(BeNil(), "Sysctls must remain unset")
	g.Expect(psc.AppArmorProfile).To(BeNil(), "AppArmorProfile must remain unset")
}

// TestBuildKeystoneDeployment_FernetAndCredentialVolumesSetDefaultMode0400 verifies
// that the fernet-keys and credential-keys Secret volumes mount with DefaultMode
// 0o400. Under the pod's FSGroup the kubelet projects each key as 0440
// root:42424, so the Keystone process under the openstack GID reads the keys
// through the group bit and no other user can read them.
// The config ConfigMap volume must NOT receive a
// DefaultMode — it is out of scope and changing it would be scope creep.
func TestBuildKeystoneDeployment_FernetAndCredentialVolumesSetDefaultMode0400(t *testing.T) {
	g := NewGomegaWithT(t)

	deploy := buildKeystoneDeployment(deployTestKeystone(), "keystone-config-abc123", "", "", nil)

	var fernetVol, credentialVol, configVol corev1.Volume
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		switch v.Name {
		case "fernet-keys":
			fernetVol = v
		case "credential-keys":
			credentialVol = v
		case "config":
			configVol = v
		}
	}

	g.Expect(fernetVol.Secret).NotTo(BeNil(), "fernet-keys Secret volume source must be set")
	g.Expect(fernetVol.Secret.DefaultMode).NotTo(BeNil(), "fernet-keys must set DefaultMode")
	g.Expect(*fernetVol.Secret.DefaultMode).To(Equal(int32(0o400)), "fernet-keys DefaultMode must be 0o400 (owner read-only)")

	g.Expect(credentialVol.Secret).NotTo(BeNil(), "credential-keys Secret volume source must be set")
	g.Expect(credentialVol.Secret.DefaultMode).NotTo(BeNil(), "credential-keys must set DefaultMode")
	g.Expect(*credentialVol.Secret.DefaultMode).To(Equal(int32(0o400)), "credential-keys DefaultMode must be 0o400 (owner read-only)")

	// Regression guard: do not tighten the config ConfigMap volume. is
	// scoped to the two Fernet-related Secret volumes only.
	g.Expect(configVol.ConfigMap).NotTo(BeNil(), "scope guard: config volume must remain a ConfigMap source")
	g.Expect(configVol.ConfigMap.DefaultMode).To(BeNil(), "scope guard: config ConfigMap DefaultMode must remain unset")
}

// TestBuildKeystoneDeployment_ContainerSecurityContextUnchangedByCC0099 is an
// active regression guard: building the Deployment must NOT touch the
// container-level SecurityContext. Pod-level FSGroup and container-level
// RunAsUser/RunAsGroup/etc. are independent fields.
func TestBuildKeystoneDeployment_ContainerSecurityContextUnchangedByCC0099(t *testing.T) {
	g := NewGomegaWithT(t)

	deploy := buildKeystoneDeployment(deployTestKeystone(), "keystone-config-abc123", "", "", nil)

	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil(), "keystone container must exist")
	expectRestrictedSecurityContext(g, container)
}

// TestBuildKeystoneDeployment_NoFSGroupChangePolicyOrUnsupportedFields locks in
// the choice to leave FSGroupChangePolicy unset so the kubelet's default
// "Always" recursive chown applies on every mount. Setting "OnRootMismatch"
// would skip the chown when the volume already has the right group, which is
// brittle for in-place key rotation.
func TestBuildKeystoneDeployment_NoFSGroupChangePolicyOrUnsupportedFields(t *testing.T) {
	g := NewGomegaWithT(t)

	deploy := buildKeystoneDeployment(deployTestKeystone(), "keystone-config-abc123", "", "", nil)

	psc := deploy.Spec.Template.Spec.SecurityContext
	g.Expect(psc).NotTo(BeNil(), "PodSecurityContext must be set")
	g.Expect(psc.FSGroupChangePolicy).To(BeNil(), "FSGroupChangePolicy must remain unset (kubelet default Always is intentional)")
}

func TestReconcileDeployment_NotReady_ConditionMessageAndGeneration(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	deploy := notReadyDeployment(ks, "keystone-config-abc123")
	r := newDeployTestReconciler(s, ks, deploy)

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))

	cond := meta.FindStatusCondition(ks.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForDeployment"))
	g.Expect(cond.Message).To(Equal("Keystone API deployment is not yet available"))
	g.Expect(cond.ObservedGeneration).To(Equal(ks.Generation))
}

func TestReconcileDeployment_Ready_ConditionMessageAndGeneration(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	deploy := readyDeployment(ks, "keystone-config-abc123")
	r := newDeployTestReconciler(s, ks, deploy)

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(BeZero())

	cond := meta.FindStatusCondition(ks.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("DeploymentReady"))
	g.Expect(cond.Message).To(Equal("Keystone API deployment is available"))
	g.Expect(cond.ObservedGeneration).To(Equal(ks.Generation))
}

func TestReconcileDeployment_ServiceCreatedAlongsideDeployment(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	// Only pre-create the Keystone CR, not the Deployment or Service.
	r := newDeployTestReconciler(s, ks)

	_, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	// Verify both Deployment and Service exist after a single reconcile call.
	var deploy appsv1.Deployment
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &deploy)).To(Succeed())

	var svc corev1.Service
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &svc)).To(Succeed())

	// Verify the Service targets the Deployment's pods. The component key is
	// absent while the freshly created Deployment has not rolled out — see
	// TestReconcileDeployment_SelectorsNarrowOnlyAfterRollout.
	g.Expect(svc.Spec.Selector).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(svc.Spec.Selector).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	g.Expect(svc.Spec.Selector).NotTo(HaveKey(naming.LabelKeyComponent))
	g.Expect(deploy.Spec.Template.Labels).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(deploy.Spec.Template.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	g.Expect(deploy.Spec.Template.Labels).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI))

	// Both should have owner references.
	g.Expect(deploy.OwnerReferences).To(HaveLen(1))
	g.Expect(svc.OwnerReferences).To(HaveLen(1))
}

// TestReconcileDeployment_SelectorsNarrowOnlyAfterRollout pins the two-phase
// narrowing of the API Service selector — and the fact that it only ever runs
// once. EnsureDeployment is a Server-Side Apply that returns as soon as the API
// server accepts the pod template, so narrowing to
// app.kubernetes.io/component=api in the same pass would drop every pod still
// running from the pre-upgrade template out of the EndpointSlices — the Service
// would have no backends at all until the first re-rolled pod passed its
// probes, and a rollout that wedges would never repool them.
//
// Once the live Service carries the narrow selector the migration is over and
// widening it again is pure regression: every template this operator builds
// carries the component label, so a later rollout would re-admit maintenance
// pods as endpoints for as long as it lasts. The PDB selector, by contrast,
// covers the API pods in every phase — labelled or not, see
// buildPodDisruptionBudget.
func TestReconcileDeployment_SelectorsNarrowOnlyAfterRollout(t *testing.T) {
	// surgingDeployment is the state the narrowing must survive: the first
	// new-template pod is Ready — so EnsureDeployment already reports ready —
	// while the old-template pods, the ones without the component label, are
	// still counted and still serving.
	surgingDeployment := func(ks *keystonev1alpha1.Keystone) *appsv1.Deployment {
		deploy := readyDeployment(ks, "keystone-config-abc123")
		deploy.Status.UpdatedReplicas = 1
		deploy.Status.Replicas = *deploy.Spec.Replicas + 1
		return deploy
	}

	cases := []struct {
		name     string
		deploy   func(*keystonev1alpha1.Keystone) *appsv1.Deployment
		narrowed bool
	}{
		{name: "rollout in flight", deploy: surgingDeployment, narrowed: false},
		{name: "fully rolled out", deploy: func(ks *keystonev1alpha1.Keystone) *appsv1.Deployment {
			return readyDeployment(ks, "keystone-config-abc123")
		}, narrowed: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			s := deployTestScheme()
			ks := deployTestKeystone()
			r := newDeployTestReconciler(s, ks, tc.deploy(ks))

			_, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
			g.Expect(err).NotTo(HaveOccurred())

			key := types.NamespacedName{Name: "test-keystone", Namespace: "default"}
			var svc corev1.Service
			g.Expect(r.Client.Get(context.Background(), key, &svc)).To(Succeed())
			var pdb policyv1.PodDisruptionBudget
			g.Expect(r.Client.Get(context.Background(), key, &pdb)).To(Succeed())

			if tc.narrowed {
				g.Expect(svc.Spec.Selector).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI))
			} else {
				g.Expect(svc.Spec.Selector).NotTo(HaveKey(naming.LabelKeyComponent),
					"pods from the pre-upgrade template must stay in the EndpointSlices until the rollout completes")
			}
			// Either way the API pods must satisfy the Service selector, or it
			// has no backends at all.
			apiPodLabels := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil).Spec.Template.Labels
			g.Expect(labels.SelectorFromSet(svc.Spec.Selector).Matches(labels.Set(apiPodLabels))).To(BeTrue())
			// The budget covers the API pods in BOTH phases, the pre-upgrade
			// ones included. Anything else leaves the pods that are actually
			// serving outside every budget for the whole migration — and
			// forever if the rollout wedges — because the eviction API only
			// consults budgets matching the pod being evicted.
			g.Expect(pdbSelects(g, &pdb, apiPodLabels)).To(BeTrue(),
				"the budget must cover the API pods")
			g.Expect(pdbSelects(g, &pdb, legacyAPIPodLabels(ks))).To(BeTrue(),
				"the budget must cover API pods from a template predating the component label")
		})
	}
}

// TestReconcileDeployment_NarrowedServiceSelectorNeverWidens pins the latch on
// the two-phase narrowing. deployment.TemplateConverged turns false on every
// later rollout — a rotated Dynamic DB credential restamps the pod template on
// each ESO refresh. Deriving the selector from it on every pass would therefore
// not migrate the Service once but oscillate it, re-admitting maintenance pods
// as endpoints for the whole window: exactly the race the narrowing closes,
// during the rolling update where it matters most.
func TestReconcileDeployment_NarrowedServiceSelectorNeverWidens(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := deployTestScheme()
	ks := deployTestKeystone()
	r := newDeployTestReconciler(s, ks, readyDeployment(ks, "keystone-config-abc123"))
	key := types.NamespacedName{Name: "test-keystone", Namespace: "default"}

	// Pass 1: the Deployment is fully converged, so the migration completes and
	// the Service selector narrows.
	_, err := r.reconcileDeployment(ctx, r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	var svc corev1.Service
	g.Expect(r.Client.Get(ctx, key, &svc)).To(Succeed())
	g.Expect(svc.Spec.Selector).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI))

	// Pass 2: the Deployment drops back below full convergence. The Deployment
	// is watched without a generation predicate, so this status transition
	// drives a reconcile of its own.
	var deploy appsv1.Deployment
	g.Expect(r.Client.Get(ctx, key, &deploy)).To(Succeed())
	deploy.Status.UpdatedReplicas = 0
	deploy.Status.ReadyReplicas = 0
	g.Expect(r.Client.Status().Update(ctx, &deploy)).To(Succeed())

	_, err = r.reconcileDeployment(ctx, r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Client.Get(ctx, key, &svc)).To(Succeed())
	g.Expect(svc.Spec.Selector).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI),
		"an already narrowed Service selector must never widen again — every pod template this operator builds carries the component label")
}

// TestReconcileDeployment_SelectorNarrowsWithoutFullReadiness pins that the
// narrowing gate is template convergence, not health. An install that never
// reaches full readiness — a third replica pending on resource pressure or on an
// unsatisfiable topology-spread constraint — still runs nothing but the labelled
// template, so it must narrow. Gating on readiness instead would leave such a
// deployment on the wide selector permanently, and the latch cannot help: it can
// only hold a narrowing that already happened. The hourly trust-flush pod would
// keep joining the EndpointSlices on every run, which is the bug the component
// label exists to fix.
func TestReconcileDeployment_SelectorNarrowsWithoutFullReadiness(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := deployTestScheme()
	ks := deployTestKeystone()

	deploy := readyDeployment(ks, "keystone-config-abc123")
	// Every pod runs the current template, but one replica never becomes Ready.
	deploy.Status.ReadyReplicas = *deploy.Spec.Replicas - 1
	deploy.Status.Conditions = nil
	r := newDeployTestReconciler(s, ks, deploy)

	_, err := r.reconcileDeployment(ctx, r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	var svc corev1.Service
	g.Expect(r.Client.Get(ctx, types.NamespacedName{Name: "test-keystone", Namespace: "default"}, &svc)).To(Succeed())
	g.Expect(svc.Spec.Selector).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI),
		"a Deployment that runs only the current template must narrow even while it is degraded")
}

// TestReconcileDeployment_NarrowingLatchReadsUncached pins that the latch reads
// the live Service through the uncached APIReader, not the informer cache. Right
// after the narrowing write the cache can still hold the wide Service; a
// reconcile triggered in that window by an unrelated event, with the Deployment
// momentarily unconverged, would read the stale copy and apply the wide selector
// again — reopening the maintenance-pod race until the Deployment converges.
//
// The two readers are separate fake clients: the writable one stands in for the
// stale cache (it has no Service at all) and apiReader for the API server (it
// carries the narrowed Service).
func TestReconcileDeployment_NarrowingLatchReadsUncached(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	s := deployTestScheme()
	ks := deployTestKeystone()

	// Unconverged, so the latch is what decides.
	deploy := readyDeployment(ks, "keystone-config-abc123")
	deploy.Status.UpdatedReplicas = 1
	deploy.Status.Replicas = *deploy.Spec.Replicas + 1
	r := newDeployTestReconciler(s, ks, deploy)
	r.apiReader = fake.NewClientBuilder().WithScheme(s).
		WithObjects(buildKeystoneService(ks, false, true)).Build()

	_, err := r.reconcileDeployment(ctx, r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	var svc corev1.Service
	g.Expect(r.Client.Get(ctx, types.NamespacedName{Name: "test-keystone", Namespace: "default"}, &svc)).To(Succeed())
	g.Expect(svc.Spec.Selector).To(HaveKeyWithValue(naming.LabelKeyComponent, naming.ComponentAPI),
		"the latch must read the API server, or a stale cache re-widens an already narrowed selector")
}

// TestMaintenancePodsNotSelectedByAPIService locks the invariant the API
// Service depends on: only the API pods satisfy its selector. The maintenance
// CronJob pod templates once carried the full selector, and because the Service
// targets a numeric port and job pods have no readiness probe, every scheduled
// run turned a pod with nothing listening into a ready endpoint.
func TestMaintenancePodsNotSelectedByAPIService(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.TrustFlush = &keystonev1alpha1.TrustFlushSpec{
		Schedule: keystonev1alpha1.DefaultTrustFlushSchedule,
	}
	ks.Spec.PasswordRotation = &keystonev1alpha1.PasswordRotationSpec{
		Enabled:  true,
		Schedule: "0 0 1 * *",
	}

	selector := labels.SelectorFromSet(buildKeystoneService(ks, false, true).Spec.Selector)

	// The API pods must keep matching, or the Service would have no backends.
	apiPodLabels := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil).Spec.Template.Labels
	g.Expect(selector.Matches(labels.Set(apiPodLabels))).To(BeTrue(),
		"the API pod template must satisfy the API Service selector")

	cases := []struct {
		component string
		cronJob   *batchv1.CronJob
	}{
		{"trust-flush", trustFlushCronJob(ks, "keystone-config-abc123", "")},
		{"fernet-rotation", fernetRotationCronJob(ks, "keystone-config-abc123", "fernet-scripts-cm", "")},
		{"credential-rotation", credentialRotationCronJob(ks, "keystone-config-abc123", "credential-scripts-cm", "")},
		{"admin-password-rotation", adminPasswordRotationCronJob(ks, "admin-password-scripts-cm")},
	}

	for _, tc := range cases {
		t.Run(tc.component, func(t *testing.T) {
			g := NewGomegaWithT(t)

			podLabels := tc.cronJob.Spec.JobTemplate.Spec.Template.Labels
			g.Expect(podLabels).To(HaveKeyWithValue(naming.LabelKeyComponent, tc.component))
			g.Expect(selector.Matches(labels.Set(podLabels))).To(BeFalse(),
				"%s pods must never become endpoints of the API Service", tc.component)
		})
	}
}

// TestBuildKeystoneDeployment_StablePodTemplate verifies that two calls to
// buildKeystoneDeployment with the same Keystone CR and configMapName return
// Deployments with deeply equal Spec.Template fields. This asserts that
// buildKeystoneDeployment is deterministic for identical inputs and that no
// new fields (e.g., hashes or timestamps) are added to the pod template that
// could cause spurious rollouts. It does not exercise scenarios
// with differing Secret contents as described in; those must be
// covered by higher-level reconciliation tests.
func TestBuildKeystoneDeployment_StablePodTemplate(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	deploy1 := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)
	deploy2 := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy1.Spec.Template).To(Equal(deploy2.Spec.Template),
		"pod template must be stable across invocations")
}

// TestBuildKeystoneDeployment_VolumesMaintained verifies that buildKeystoneDeployment
// returns a Deployment with config, fernet-keys, and credential-keys volumes and
// matching volume mounts at the expected paths, confirming that these mounts
// survive hash removal without relying on a fixed volume or container count
func TestBuildKeystoneDeployment_VolumesMaintained(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	// Verify expected volumes are present.
	g.Expect(deploy.Spec.Template.Spec.Volumes).NotTo(BeEmpty())
	volumeMap := make(map[string]bool, len(deploy.Spec.Template.Spec.Volumes))
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		volumeMap[v.Name] = true
	}
	g.Expect(volumeMap).To(HaveKey("config"))
	g.Expect(volumeMap).To(HaveKey("fernet-keys"))
	g.Expect(volumeMap).To(HaveKey("credential-keys"))

	// Verify expected volume mounts at correct paths (name-based lookup to avoid
	// brittleness if sidecars are added in the future).
	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil(), "keystone container must exist")
	mounts := container.VolumeMounts
	g.Expect(mounts).NotTo(BeEmpty(), "keystone container must have volume mounts")
	mountPaths := make(map[string]string, len(mounts))
	for _, m := range mounts {
		mountPaths[m.Name] = m.MountPath
	}
	g.Expect(mountPaths).To(HaveKeyWithValue("config", "/etc/keystone/keystone.conf.d/"))
	g.Expect(mountPaths).To(HaveKeyWithValue("fernet-keys", "/etc/keystone/fernet-keys/"))
	g.Expect(mountPaths).To(HaveKeyWithValue("credential-keys", "/etc/keystone/credential-keys/"))
}

// TestBuildDBConnectionEnvVar verifies that the helper emits an EnvVar named
// OS_DATABASE__CONNECTION sourcing its value from the derived
// <keystone.Name>-db-connection Secret's "connection" key.
func TestBuildDBConnectionEnvVar(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	env := buildDBConnectionEnvVar(ks)

	g.Expect(env.Name).To(Equal("OS_DATABASE__CONNECTION"))
	g.Expect(env.Value).To(BeEmpty(),
		"value must come from a SecretKeyRef, never an inline plaintext string")
	g.Expect(env.ValueFrom).NotTo(BeNil())
	g.Expect(env.ValueFrom.SecretKeyRef).NotTo(BeNil())
	g.Expect(env.ValueFrom.SecretKeyRef.Name).To(Equal("test-keystone-db-connection"))
	g.Expect(env.ValueFrom.SecretKeyRef.Key).To(Equal(database.ConnectionSecretKey))
}

// TestBuildKeystoneDeployment_DBConnectionEnv verifies that the keystone
// container has the OS_DATABASE__CONNECTION env var wired to the derived
// connection Secret so oslo.config overrides the [database] connection value
// Volumes and mounts must remain unchanged.
func TestBuildKeystoneDeployment_DBConnectionEnv(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil())
	g.Expect(container.Env).To(ContainElement(buildDBConnectionEnvVar(ks)),
		"keystone container must consume DB connection via OS_DATABASE__CONNECTION")

	// Volumes/mounts must remain unchanged.
	volumeNames := make([]string, 0, len(deploy.Spec.Template.Spec.Volumes))
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		volumeNames = append(volumeNames, v.Name)
	}
	g.Expect(volumeNames).To(ConsistOf("config", "fernet-keys", "credential-keys"))
}

// A request on a connection a MariaDB outage killed pins its worker for the TCP
// retransmit window unless pymysql bounds the socket, so the keystone container
// carries the bound by default. A user's own connection_parameters stays
// authoritative: oslo.config reads the environment before the file.
func TestAPIContainer_SocketTimeoutEnv(t *testing.T) {
	t.Run("the default bounds the API database sockets", func(t *testing.T) {
		g := NewGomegaWithT(t)

		deploy := buildKeystoneDeployment(deployTestKeystone(), "keystone-config-abc123", "", "", nil)
		container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")

		g.Expect(container).NotTo(BeNil())
		g.Expect(container.Env).NotTo(BeEmpty())
		g.Expect(container.Env[len(container.Env)-1]).To(Equal(corev1.EnvVar{
			Name:  "OS_DATABASE__CONNECTION_PARAMETERS",
			Value: "connect_timeout=5&read_timeout=10&write_timeout=10",
		}))
	})

	t.Run("a user-set connection_parameters disables the variable", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ks := deployTestKeystone()
		ks.Spec.ExtraConfig = map[string]map[string]string{
			"database": {"connection_parameters": "read_timeout=60&write_timeout=60"},
		}

		deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)
		container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")

		g.Expect(container).NotTo(BeNil())
		g.Expect(container.Env).NotTo(ContainElement(HaveField("Name", "OS_DATABASE__CONNECTION_PARAMETERS")))
	})
}

// TestReconcileDeployment_NoSecretReadRequired verifies that reconcileDeployment
// succeeds and creates a Deployment even when fernet-keys and credential-keys
// Secrets do not exist.
func TestReconcileDeployment_NoSecretReadRequired(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()

	// Track whether any Secret Get calls are made.
	secretGetCalled := false
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(ks).
		WithStatusSubresource(&keystonev1alpha1.Keystone{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					secretGetCalled = true
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	r := &KeystoneReconciler{
		Client:   c,
		Scheme:   s,
		Recorder: record.NewFakeRecorder(10),
	}

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
	g.Expect(secretGetCalled).To(BeFalse(),
		"reconcileDeployment must not read Secrets after hash removal")
}

func TestReconcileDeployment_PDBCreated(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	ks.Spec.Deployment.Replicas = 3 // explicit: PDB expectations depend on this value
	r := newDeployTestReconciler(s, ks)

	_, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	var pdb policyv1.PodDisruptionBudget
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &pdb)).To(Succeed())

	g.Expect(pdb.OwnerReferences).To(HaveLen(1))
	g.Expect(pdb.OwnerReferences[0].Name).To(Equal("test-keystone"))
}

func TestReconcileDeployment_PDBLabelsAndSelector(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	r := newDeployTestReconciler(s, ks)

	_, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	var pdb policyv1.PodDisruptionBudget
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &pdb)).To(Succeed())

	// PDB labels match commonLabels.
	g.Expect(pdb.Labels).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(pdb.Labels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
	g.Expect(pdb.Labels).To(HaveKeyWithValue("app.kubernetes.io/managed-by", "keystone-operator"))

	// PDB selector matches selectorLabels.
	g.Expect(pdb.Spec.Selector).NotTo(BeNil())
	g.Expect(pdb.Spec.Selector.MatchLabels).To(HaveKeyWithValue("app.kubernetes.io/name", "keystone"))
	g.Expect(pdb.Spec.Selector.MatchLabels).To(HaveKeyWithValue("app.kubernetes.io/instance", "test-keystone"))
}

func TestReconcileDeployment_PDBMinAvailableForMultipleReplicas(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	ks.Spec.Deployment.Replicas = 3 // explicit: PDB expectations depend on this value
	r := newDeployTestReconciler(s, ks)

	_, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	var pdb policyv1.PodDisruptionBudget
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &pdb)).To(Succeed())

	g.Expect(pdb.Spec.MinAvailable).NotTo(BeNil())
	g.Expect(*pdb.Spec.MinAvailable).To(Equal(intstr.FromInt32(1)))
	g.Expect(pdb.Spec.MaxUnavailable).To(BeNil())
}

func TestReconcileDeployment_PDBMaxUnavailableForSingleReplica(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	ks.Spec.Deployment.Replicas = 1
	r := newDeployTestReconciler(s, ks)

	_, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	var pdb policyv1.PodDisruptionBudget
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &pdb)).To(Succeed())

	g.Expect(pdb.Spec.MaxUnavailable).NotTo(BeNil())
	g.Expect(*pdb.Spec.MaxUnavailable).To(Equal(intstr.FromInt32(1)))
	g.Expect(pdb.Spec.MinAvailable).To(BeNil())
}

func TestReconcileDeployment_PDBUpdatedOnReplicaChange(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	ks.Spec.Deployment.Replicas = 3 // explicit: PDB expectations depend on this value
	r := newDeployTestReconciler(s, ks)

	ctx := context.Background()

	// First reconcile with replicas=3 → minAvailable=1.
	_, err := r.reconcileDeployment(ctx, r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	var pdb policyv1.PodDisruptionBudget
	g.Expect(r.Client.Get(ctx, types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &pdb)).To(Succeed())
	g.Expect(pdb.Spec.MinAvailable).NotTo(BeNil())

	// Change to replicas=1 and re-reconcile → maxUnavailable=1.
	ks.Spec.Deployment.Replicas = 1
	_, err = r.reconcileDeployment(ctx, r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(r.Client.Get(ctx, types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &pdb)).To(Succeed())
	g.Expect(pdb.Spec.MaxUnavailable).NotTo(BeNil())
	g.Expect(*pdb.Spec.MaxUnavailable).To(Equal(intstr.FromInt32(1)))
	g.Expect(pdb.Spec.MinAvailable).To(BeNil())
}

// TestReconcileDeployment_PDBSelectorMatchesDeploymentPods verifies the budget
// covers every API pod and no maintenance pod. It deliberately does not equal
// the Deployment's own selector: that one is immutable and therefore stays on
// name and instance, while the budget additionally excludes Job-created pods so
// they cannot inflate currentHealthy.
//
// The exclusion must not be keyed on app.kubernetes.io/component=api. That label
// arrives with this operator build, so on the operator upgrade a component-keyed
// budget matches none of the API pods actually serving — and the eviction API
// only consults budgets matching the pod being evicted, so those pods would have
// no budget at all until the migration rollout lands, and forever if it wedges.
// A node drain could then take every replica at once.
func TestReconcileDeployment_PDBSelectorMatchesDeploymentPods(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	ks.Spec.TrustFlush = &keystonev1alpha1.TrustFlushSpec{
		Schedule: keystonev1alpha1.DefaultTrustFlushSchedule,
	}
	r := newDeployTestReconciler(s, ks)

	_, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	var deploy appsv1.Deployment
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &deploy)).To(Succeed())

	var pdb policyv1.PodDisruptionBudget
	g.Expect(r.Client.Get(context.Background(), types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &pdb)).To(Succeed())

	g.Expect(pdbSelects(g, &pdb, deploy.Spec.Template.Labels)).To(BeTrue(),
		"the budget must cover the API pods")
	g.Expect(pdbSelects(g, &pdb, legacyAPIPodLabels(ks))).To(BeTrue(),
		"the budget must cover API pods from a template predating the component label")

	// A maintenance pod carries the CronJob pod-template labels plus the Job
	// controller's own job-name label, and no readiness probe — so a budget that
	// matched it would count it as healthy from its first moment and raise
	// disruptionsAllowed for the API pods.
	trustFlushPod := maps.Clone(trustFlushCronJob(ks, "keystone-config-abc123", "").Spec.JobTemplate.Spec.Template.Labels)
	trustFlushPod[naming.LabelKeyJobName] = "test-keystone-trust-flush-29000000"
	g.Expect(pdbSelects(g, &pdb, trustFlushPod)).To(BeFalse(),
		"a Job-created maintenance pod must never count towards the budget")
}

// pdbSelects reports whether the budget's selector — MatchLabels and
// MatchExpressions together — matches a pod carrying podLabels.
func pdbSelects(g *WithT, pdb *policyv1.PodDisruptionBudget, podLabels map[string]string) bool {
	selector, err := metav1.LabelSelectorAsSelector(pdb.Spec.Selector)
	g.Expect(err).NotTo(HaveOccurred())
	return selector.Matches(labels.Set(podLabels))
}

// legacyAPIPodLabels returns the pod-template labels an API pod created by an
// operator build predating app.kubernetes.io/component carries. Those pods are
// the ones still serving while the migration rollout runs.
func legacyAPIPodLabels(ks *keystonev1alpha1.Keystone) map[string]string {
	return commonLabels(ks)
}

func TestBuildPodDisruptionBudget_BoundaryReplicas2(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Deployment.Replicas = 2

	pdb := buildPodDisruptionBudget(ks)

	g.Expect(pdb.Spec.MinAvailable).NotTo(BeNil())
	g.Expect(*pdb.Spec.MinAvailable).To(Equal(intstr.FromInt32(1)))
	g.Expect(pdb.Spec.MaxUnavailable).To(BeNil())
}

func TestBuildPodDisruptionBudget_ZeroReplicas(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Deployment.Replicas = 0

	pdb := buildPodDisruptionBudget(ks)

	// A zero-valued replica count normalizes to the default (>1) via
	// deployment.EffectiveReplicas, so the PDB uses MinAvailable=1 — consistent with the
	// Deployment, which is also rendered at the default count rather than scaled
	// to zero.
	g.Expect(pdb.Spec.MinAvailable).NotTo(BeNil())
	g.Expect(*pdb.Spec.MinAvailable).To(Equal(intstr.FromInt32(1)))
	g.Expect(pdb.Spec.MaxUnavailable).To(BeNil())
}

// TestBuildKeystoneDeployment_RendersResourceDefaults verifies the render-time
// defaults: memory follows the uWSGI process and thread count, the CPU gets a
// 70m request and no limit, and a resource the block names is used as
// written with nothing added beside it.
func TestBuildKeystoneDeployment_RendersResourceDefaults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(ks *keystonev1alpha1.Keystone)
		want   corev1.ResourceRequirements
	}{
		{
			name:   "default uWSGI counts",
			mutate: func(*keystonev1alpha1.Keystone) {},
			want:   testutil.RenderedResourceDefaults("912Mi"),
		},
		{
			name: "four processes",
			mutate: func(ks *keystonev1alpha1.Keystone) {
				ks.Spec.UWSGI = &keystonev1alpha1.UWSGISpec{Processes: 4}
			},
			want: testutil.RenderedResourceDefaults("1808Mi"),
		},
		{
			name: "stored one thread",
			mutate: func(ks *keystonev1alpha1.Keystone) {
				ks.Spec.UWSGI = &keystonev1alpha1.UWSGISpec{Processes: 2, Threads: 1}
			},
			want: testutil.RenderedResourceDefaults("720Mi"),
		},
		{
			name: "memory limit only",
			mutate: func(ks *keystonev1alpha1.Keystone) {
				ks.Spec.Deployment.Resources = &corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
				}
			},
			want: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("70m")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ks := deployTestKeystone()
			tc.mutate(ks)

			deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

			g.Expect(deploy.Spec.Template.Spec.Containers).To(HaveLen(1))
			g.Expect(deploy.Spec.Template.Spec.Containers[0].Resources).To(Equal(tc.want))
		})
	}
}

func TestReconcileDeployment_CustomResources(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Deployment.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("1Gi"),
			corev1.ResourceCPU:    resource.MustParse("200m"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("2Gi"),
			corev1.ResourceCPU:    resource.MustParse("1"),
		},
	}

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Template.Spec.Containers).To(HaveLen(1))
	container := deploy.Spec.Template.Spec.Containers[0]
	g.Expect(container.Resources.Requests).To(HaveKeyWithValue(corev1.ResourceMemory, resource.MustParse("1Gi")))
	g.Expect(container.Resources.Requests).To(HaveKeyWithValue(corev1.ResourceCPU, resource.MustParse("200m")))
	g.Expect(container.Resources.Limits).To(HaveKeyWithValue(corev1.ResourceMemory, resource.MustParse("2Gi")))
	g.Expect(container.Resources.Limits).To(HaveKeyWithValue(corev1.ResourceCPU, resource.MustParse("1")))
}

// TestReconcileDeployment_NilResources verifies that a nil spec.Resources
// (the CR stores no block, since no webhook writes one) renders the defaults
// for the default uWSGI counts instead of a nil-pointer panic or an empty
// BestEffort block.
func TestReconcileDeployment_NilResources(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Deployment.Resources = nil

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Template.Spec.Containers).To(HaveLen(1))
	container := deploy.Spec.Template.Spec.Containers[0]
	g.Expect(container.Resources).To(Equal(testutil.RenderedResourceDefaults("912Mi")))
}

func TestReconcileDeployment_PDBEnsureError(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	ks.Spec.Deployment.Replicas = 3 // explicit: PDB expectations depend on this value

	// Use an interceptor to inject an error when applying a PodDisruptionBudget.
	c := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(ks).
		WithStatusSubresource(&keystonev1alpha1.Keystone{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
				if co, ok := obj.(client.Object); ok && co.GetObjectKind().GroupVersionKind().Kind == "PodDisruptionBudget" {
					return fmt.Errorf("simulated PDB apply error")
				}
				return c.Apply(ctx, obj, opts...)
			},
		}).
		Build()

	r := &KeystoneReconciler{
		Client:   c,
		Scheme:   s,
		Recorder: record.NewFakeRecorder(10),
	}

	_, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)

	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("ensuring PodDisruptionBudget"))
	g.Expect(err.Error()).To(ContainSubstring("simulated PDB apply error"))
}

// TestUWSGICommand_NilUWSGI verifies that uwsgiCommand(nil, false) returns the
// command with the defaults: --processes 2, --threads DefaultUWSGIThreads (4)
// and --http-keepalive.
func TestUWSGICommand_NilUWSGI(t *testing.T) {
	g := NewGomegaWithT(t)

	cmd := uwsgiCommand(nil, false)

	g.Expect(cmd).To(ContainElement("--processes"))
	g.Expect(cmd).To(ContainElement("2"))
	g.Expect(cmd).To(ContainElement("--threads"))
	g.Expect(cmd).To(ContainElement("--http-keepalive"))

	// Verify processes=2, threads=4 by checking positional pairs.
	processesIdx := indexOf(cmd, "--processes")
	g.Expect(processesIdx).NotTo(Equal(-1))
	g.Expect(cmd[processesIdx+1]).To(Equal("2"))

	threadsIdx := indexOf(cmd, "--threads")
	g.Expect(threadsIdx).NotTo(Equal(-1))
	g.Expect(cmd[threadsIdx+1]).To(Equal("4"))
}

// TestUWSGICommand_StoredThreadsKept verifies that a stored threads count wins
// over DefaultUWSGIThreads: a threads: 1 written by an earlier webhook or CRD
// default renders --threads 1, as a chosen one does.
func TestUWSGICommand_StoredThreadsKept(t *testing.T) {
	g := NewGomegaWithT(t)

	cmd := uwsgiCommand(&keystonev1alpha1.UWSGISpec{Processes: 2, Threads: 1}, false)

	threadsIdx := indexOf(cmd, "--threads")
	g.Expect(threadsIdx).NotTo(Equal(-1))
	g.Expect(cmd[threadsIdx+1]).To(Equal("1"))

	// A block that sets only processes still renders the default.
	cmd = uwsgiCommand(&keystonev1alpha1.UWSGISpec{Processes: 3}, false)
	threadsIdx = indexOf(cmd, "--threads")
	g.Expect(threadsIdx).NotTo(Equal(-1))
	g.Expect(cmd[threadsIdx+1]).To(Equal("4"))
}

// TestUWSGICommand_CustomValues verifies that uwsgiCommand with processes=4,
// threads=8 returns --processes 4 --threads 8 in the command.
func TestUWSGICommand_CustomValues(t *testing.T) {
	g := NewGomegaWithT(t)

	cmd := uwsgiCommand(&keystonev1alpha1.UWSGISpec{
		Processes:     4,
		Threads:       8,
		HTTPKeepAlive: ptr.To(true),
	}, false)

	processesIdx := indexOf(cmd, "--processes")
	g.Expect(processesIdx).NotTo(Equal(-1))
	g.Expect(cmd[processesIdx+1]).To(Equal("4"))

	threadsIdx := indexOf(cmd, "--threads")
	g.Expect(threadsIdx).NotTo(Equal(-1))
	g.Expect(cmd[threadsIdx+1]).To(Equal("8"))

	g.Expect(cmd).To(ContainElement("--http-keepalive"))
}

// TestUWSGICommand_KeepAliveDisabled verifies that uwsgiCommand with
// httpKeepAlive=false omits --http-keepalive from the command.
func TestUWSGICommand_KeepAliveDisabled(t *testing.T) {
	g := NewGomegaWithT(t)

	cmd := uwsgiCommand(&keystonev1alpha1.UWSGISpec{
		Processes:     2,
		Threads:       2,
		HTTPKeepAlive: ptr.To(false),
	}, false)

	g.Expect(cmd).NotTo(ContainElement("--http-keepalive"))
}

// TestUWSGICommand_KeepAliveEnabled verifies that uwsgiCommand with
// httpKeepAlive=true includes --http-keepalive in the command.
func TestUWSGICommand_KeepAliveEnabled(t *testing.T) {
	g := NewGomegaWithT(t)

	cmd := uwsgiCommand(&keystonev1alpha1.UWSGISpec{
		Processes:     2,
		Threads:       2,
		HTTPKeepAlive: ptr.To(true),
	}, false)

	g.Expect(cmd).To(ContainElement("--http-keepalive"))
}

// TestUWSGICommand_FixedFlagsAlwaysPresent verifies that regardless of uwsgi
// config, the command always includes --http :5000, --buffer-size 65535,
// --wsgi-file, --max-fd 65536, --master, --lazy-apps, --need-app, the
// graceful-shutdown flags --hook-master-start
// "unix_signal:15 gracefully_kill_them_all", --shutdown-sockets and
// --threaded-logger, and --pyargv.
func TestUWSGICommand_FixedFlagsAlwaysPresent(t *testing.T) {
	g := NewGomegaWithT(t)

	configs := []*keystonev1alpha1.UWSGISpec{
		nil,
		{Processes: 4, Threads: 8, HTTPKeepAlive: ptr.To(true)},
		{Processes: 1, Threads: 1, HTTPKeepAlive: ptr.To(false)},
	}

	for _, cfg := range configs {
		cmd := uwsgiCommand(cfg, false)

		g.Expect(cmd[0]).To(Equal("uwsgi"), "first element must be 'uwsgi'")
		g.Expect(cmd).To(ContainElement("--http"))
		g.Expect(cmd).To(ContainElement(":5000"))
		bufIdx := indexOf(cmd, "--buffer-size")
		g.Expect(bufIdx).NotTo(Equal(-1))
		g.Expect(cmd[bufIdx+1]).To(Equal("65535"))
		g.Expect(cmd).To(ContainElement("--wsgi-file"))
		g.Expect(cmd).To(ContainElement("/var/lib/openstack/bin/keystone-wsgi-public"))
		g.Expect(cmd).To(ContainElement("--max-fd"))
		g.Expect(cmd).To(ContainElement("65536"))
		g.Expect(cmd).To(ContainElement("--master"))
		g.Expect(cmd).To(ContainElement("--lazy-apps"))
		g.Expect(cmd).To(ContainElement("--need-app"))
		g.Expect(cmd).To(ContainElement("--hook-master-start"))
		g.Expect(cmd).To(ContainElement("unix_signal:15 gracefully_kill_them_all"))
		g.Expect(cmd).To(ContainElement("--shutdown-sockets"))
		g.Expect(cmd).To(ContainElement("--threaded-logger"))
		g.Expect(cmd).To(ContainElement("--pyargv=--config-dir=/etc/keystone/keystone.conf.d/"))
	}
}

// TestBuildKeystoneDeployment_DefaultTopologySpreadConstraints verifies that when
// spec.TopologySpreadConstraints is nil, the deployment builder renders the
// default spread: one zone constraint with ScheduleAnyway, and the preferred
// hostname anti-affinity term at weight 100.
func TestBuildKeystoneDeployment_DefaultTopologySpreadConstraints(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	tscs := deploy.Spec.Template.Spec.TopologySpreadConstraints
	g.Expect(tscs).To(HaveLen(1))
	g.Expect(tscs[0].MaxSkew).To(Equal(int32(1)))
	g.Expect(tscs[0].TopologyKey).To(Equal("topology.kubernetes.io/zone"))
	g.Expect(tscs[0].WhenUnsatisfiable).To(Equal(corev1.ScheduleAnyway))
	g.Expect(tscs[0].LabelSelector).NotTo(BeNil())
	g.Expect(tscs[0].LabelSelector.MatchLabels).To(Equal(selectorLabels(ks)))

	affinity := deploy.Spec.Template.Spec.Affinity
	g.Expect(affinity).NotTo(BeNil())
	g.Expect(affinity.PodAntiAffinity).NotTo(BeNil())
	terms := affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
	g.Expect(terms).To(Equal([]corev1.WeightedPodAffinityTerm{deployment.DefaultHostnameSpreadTerm(selectorLabels(ks))}))
	g.Expect(terms[0].Weight).To(Equal(int32(100)))
	g.Expect(terms[0].PodAffinityTerm.TopologyKey).To(Equal("kubernetes.io/hostname"))
}

// TestBuildKeystoneDeployment_EmptyTopologySpreadConstraintsDisablesDefaults verifies
// that setting spec.TopologySpreadConstraints to an empty non-nil slice disables
// both parts of the default spread: no constraints and no affinity on the pod spec.
func TestBuildKeystoneDeployment_EmptyTopologySpreadConstraintsDisablesDefaults(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Deployment.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{}

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Template.Spec.TopologySpreadConstraints).To(BeEmpty())
	g.Expect(deploy.Spec.Template.Spec.Affinity).To(BeNil())
}

// TestBuildKeystoneDeployment_DefaultTopologySpreadConstraints_LabelSelectorMatchesSelectorLabels
// explicitly verifies that the label selectors of the default TSC and of the
// default hostname term equal selectorLabels(ks), ensuring both target the
// correct pods.
func TestBuildKeystoneDeployment_DefaultTopologySpreadConstraints_LabelSelectorMatchesSelectorLabels(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)
	expected := selectorLabels(ks)

	for i, tsc := range deploy.Spec.Template.Spec.TopologySpreadConstraints {
		g.Expect(tsc.LabelSelector).NotTo(BeNil(), "TSC[%d] must have a LabelSelector", i)
		g.Expect(tsc.LabelSelector.MatchLabels).To(Equal(expected),
			"TSC[%d] LabelSelector.MatchLabels must equal selectorLabels()", i)
	}
	for i, term := range deploy.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution {
		g.Expect(term.PodAffinityTerm.LabelSelector).NotTo(BeNil(), "term[%d] must have a LabelSelector", i)
		g.Expect(term.PodAffinityTerm.LabelSelector.MatchLabels).To(Equal(expected),
			"term[%d] LabelSelector.MatchLabels must equal selectorLabels()", i)
	}
}

// TestBuildKeystoneDeployment_CustomTopologySpreadConstraints verifies that when
// spec.TopologySpreadConstraints is set, the deployment uses those constraints
// verbatim without merging with defaults.
func TestBuildKeystoneDeployment_CustomTopologySpreadConstraints(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Deployment.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{
		{
			MaxSkew:           2,
			TopologyKey:       "kubernetes.io/hostname",
			WhenUnsatisfiable: corev1.DoNotSchedule,
			LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{"app": "keystone"}},
		},
		{
			MaxSkew:           3,
			TopologyKey:       "topology.kubernetes.io/zone",
			WhenUnsatisfiable: corev1.ScheduleAnyway,
			LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{"app": "keystone"}},
		},
	}

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	tscs := deploy.Spec.Template.Spec.TopologySpreadConstraints
	g.Expect(tscs).To(HaveLen(2))
	g.Expect(tscs[0].MaxSkew).To(Equal(int32(2)))
	g.Expect(tscs[0].TopologyKey).To(Equal("kubernetes.io/hostname"))
	g.Expect(tscs[0].WhenUnsatisfiable).To(Equal(corev1.DoNotSchedule))
	g.Expect(tscs[1].MaxSkew).To(Equal(int32(3)))
	g.Expect(tscs[1].TopologyKey).To(Equal("topology.kubernetes.io/zone"))
	g.Expect(tscs[1].WhenUnsatisfiable).To(Equal(corev1.ScheduleAnyway))
}

// TestBuildKeystoneDeployment_PriorityClassNameSet verifies that when
// spec.PriorityClassName is set, the deployment PodSpec includes the
// configured priority class name.
func TestBuildKeystoneDeployment_PriorityClassNameSet(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	pcn := "system-cluster-critical"
	ks.Spec.Deployment.PriorityClassName = &pcn

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Template.Spec.PriorityClassName).To(Equal("system-cluster-critical"))
}

// TestBuildKeystoneDeployment_PriorityClassNameNil verifies that when
// spec.PriorityClassName is nil, the deployment PodSpec has an empty
// priority class name, deferring to the cluster default.
func TestBuildKeystoneDeployment_PriorityClassNameNil(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Template.Spec.PriorityClassName).To(BeEmpty())
}

// TestReconcileDeployment_RollingUpdate_ReadyDeployment_TransitionsToContracting verifies that
// when the Deployment becomes ready during an active upgrade in the RollingUpdate phase,
// reconcileDeployment transitions UpgradePhase to Contracting and requeues immediately.
func TestReconcileDeployment_RollingUpdate_ReadyDeployment_TransitionsToContracting(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	ks.Status.InstalledRelease = "2026.1"
	ks.Status.TargetRelease = "2026.2"
	ks.Status.UpgradePhase = keystonev1alpha1.UpgradePhaseRollingUpdate

	deploy := readyDeployment(ks, "keystone-config-abc123")
	r := newDeployTestReconciler(s, ks, deploy)

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	// Must requeue immediately (not RequeueAfter) so the next reconcile enters reconcileContract.
	g.Expect(result).To(Equal(ctrl.Result{RequeueAfter: commonreconcile.RequeueNextPass}), "expected immediate requeue for phase transition")

	// UpgradePhase must transition to Contracting.
	g.Expect(ks.Status.UpgradePhase).To(Equal(keystonev1alpha1.UpgradePhaseContracting))

	// DeploymentReady condition must be True (the deployment IS ready).
	cond := meta.FindStatusCondition(ks.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("DeploymentReady"))

	// Endpoint should NOT be set during upgrade phase transition (deferred to normal path).
	g.Expect(ks.Status.Endpoint).To(BeEmpty())

	expectEvent(g, r, "Normal DeploymentRolloutComplete")
}

// TestReconcileDeployment_RollingUpdate_NotReady_Requeues verifies that when the Deployment
// is not ready during an active upgrade in the RollingUpdate phase, the operator requeues
// with the standard polling interval and does NOT transition phases.
func TestReconcileDeployment_RollingUpdate_NotReady_Requeues(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	ks.Status.InstalledRelease = "2026.1"
	ks.Status.TargetRelease = "2026.2"
	ks.Status.UpgradePhase = keystonev1alpha1.UpgradePhaseRollingUpdate

	deploy := notReadyDeployment(ks, "keystone-config-abc123")
	r := newDeployTestReconciler(s, ks, deploy)

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	// Must requeue with the standard polling interval.
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))

	// UpgradePhase must remain RollingUpdate — no transition when not ready.
	g.Expect(ks.Status.UpgradePhase).To(Equal(keystonev1alpha1.UpgradePhaseRollingUpdate))

	// DeploymentReady condition must be False.
	cond := meta.FindStatusCondition(ks.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForDeployment"))
}

// TestReconcileDeployment_RollingUpdate_SurgeReady_HoldsContract verifies the
// rollout-convergence gate: during the RollingUpdate upgrade phase a merely
// surge-ready Deployment — Available with ReadyReplicas at the desired count but
// not every replica updated (an old-image pod still serving under the default
// MaxSurge=1/MaxUnavailable=0 strategy) — MUST NOT advance to Contracting, because
// the contract phase would drop columns that old pod still reads. The phase stays
// RollingUpdate and the reconcile requeues to wait for full convergence. Regression
// guard: with the surge-tolerant IsDeploymentReady gate this flipped prematurely.
func TestReconcileDeployment_RollingUpdate_SurgeReady_HoldsContract(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	ks.Status.InstalledRelease = "2026.1"
	ks.Status.TargetRelease = "2026.2"
	ks.Status.UpgradePhase = keystonev1alpha1.UpgradePhaseRollingUpdate

	// Surge-ready but not converged: Available=True and ReadyReplicas at the
	// desired count (so IsDeploymentReady is true) while UpdatedReplicas lags and a
	// surge pod is still counted — the exact window IsDeploymentReady tolerates.
	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)
	replicas := int32(ks.Spec.Deployment.Replicas)
	deploy.Spec.Replicas = &replicas
	deploy.Generation = 1
	deploy.Status.ObservedGeneration = 1
	deploy.Status.ReadyReplicas = replicas
	deploy.Status.UpdatedReplicas = replicas - 1
	deploy.Status.Replicas = replicas + 1
	deploy.Status.Conditions = []appsv1.DeploymentCondition{
		{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue},
	}
	r := newDeployTestReconciler(s, ks, deploy)

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	// Holds in RollingUpdate and requeues to wait for the old image to drain.
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))
	g.Expect(ks.Status.UpgradePhase).To(Equal(keystonev1alpha1.UpgradePhaseRollingUpdate),
		"a surge-ready-but-not-converged Deployment must not flip to Contracting")

	// DeploymentReady condition must be False.
	cond := meta.FindStatusCondition(ks.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForDeployment"))

	// No premature rollout-complete event while an old-image pod still serves.
	expectNoEvent(g, r)
}

// TestReconcileDeployment_SurgeReadyOutsideUpgrade_HoldsDeploymentReady pins
// rollout convergence outside an upgrade. A new template whose pod never becomes
// ready leaves the old pods serving, so the surge-tolerant readiness stays true.
// DeploymentReady must still stay False at the new generation, the pipeline
// behind it (config pruning included) must wait, and the status endpoint must
// not be stamped from the stalled update.
func TestReconcileDeployment_SurgeReadyOutsideUpgrade_HoldsDeploymentReady(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	deploy := readyDeployment(ks, "keystone-config-abc123")
	deploy.Status.UpdatedReplicas = 1
	deploy.Status.Replicas = *deploy.Spec.Replicas + 1
	r := newDeployTestReconciler(s, ks, deploy)

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))

	cond := meta.FindStatusCondition(ks.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("WaitingForDeployment"))
	g.Expect(cond.Message).To(Equal("Waiting for all Keystone API replicas to finish rolling out and become available"))
	g.Expect(cond.ObservedGeneration).To(Equal(ks.Generation))
	g.Expect(ks.Status.Endpoint).To(BeEmpty())
}

// TestReconcileDeployment_ProgressDeadlineExceeded_SurfacesStall pins that a
// rollout past its progress deadline reports the deployment controller's
// reason and message on DeploymentReady, although the Deployment keeps
// Available=True from the previous template's pods.
func TestReconcileDeployment_ProgressDeadlineExceeded_SurfacesStall(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	deploy := readyDeployment(ks, "keystone-config-abc123")
	deploy.Status.UpdatedReplicas = 1
	deploy.Status.Replicas = *deploy.Spec.Replicas + 1
	deploy.Status.Conditions = append(deploy.Status.Conditions, appsv1.DeploymentCondition{
		Type:    appsv1.DeploymentProgressing,
		Status:  corev1.ConditionFalse,
		Reason:  "ProgressDeadlineExceeded",
		Message: `ReplicaSet "test-keystone-abc" has timed out progressing.`,
	})
	r := newDeployTestReconciler(s, ks, deploy)

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(commonreconcile.RequeueDeploymentPolling))

	cond := meta.FindStatusCondition(ks.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal("ProgressDeadlineExceeded"))
	g.Expect(cond.Message).To(ContainSubstring("has timed out progressing"))
}

// TestReconcileDeployment_NoUpgrade_Ready_SetsEndpoint verifies that when there is no active
// upgrade (empty UpgradePhase), the normal ready path sets the endpoint and DeploymentReady=True
// without any phase transition (regression guard).
func TestReconcileDeployment_NoUpgrade_Ready_SetsEndpoint(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	// UpgradePhase is empty — no upgrade in progress.

	deploy := readyDeployment(ks, "keystone-config-abc123")
	r := newDeployTestReconciler(s, ks, deploy)

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	// Normal path: no requeue.
	g.Expect(result).To(Equal(ctrl.Result{}))

	// Endpoint must be set.
	g.Expect(ks.Status.Endpoint).To(Equal("http://test-keystone.default.svc.cluster.local:5000/v3"))

	// UpgradePhase must remain empty.
	g.Expect(ks.Status.UpgradePhase).To(Equal(keystonev1alpha1.UpgradePhase("")))

	// DeploymentReady condition must be True.
	cond := meta.FindStatusCondition(ks.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("DeploymentReady"))

	expectNoEvent(g, r)
}

// TestReconcileDeployment_OtherPhase_Ready_SetsEndpoint verifies that when an upgrade is
// in a phase OTHER than RollingUpdate (e.g. Expanding), the deployment-ready path follows
// the normal flow: sets endpoint, DeploymentReady=True, no phase transition. Only
// RollingUpdate triggers the Contracting transition.
func TestReconcileDeployment_OtherPhase_Ready_SetsEndpoint(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()
	ks.Status.InstalledRelease = "2026.1"
	ks.Status.TargetRelease = "2026.2"
	ks.Status.UpgradePhase = keystonev1alpha1.UpgradePhaseExpanding

	deploy := readyDeployment(ks, "keystone-config-abc123")
	r := newDeployTestReconciler(s, ks, deploy)

	result, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	// Normal path: no requeue.
	g.Expect(result).To(Equal(ctrl.Result{}))

	// Endpoint must be set (normal ready path).
	g.Expect(ks.Status.Endpoint).To(Equal("http://test-keystone.default.svc.cluster.local:5000/v3"))

	// UpgradePhase must remain Expanding — no transition.
	g.Expect(ks.Status.UpgradePhase).To(Equal(keystonev1alpha1.UpgradePhaseExpanding))

	// DeploymentReady condition must be True.
	cond := meta.FindStatusCondition(ks.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal("DeploymentReady"))
}

// TestReconcileDeployment_ConditionObservedGeneration verifies that
// ObservedGeneration is set on the DeploymentReady condition for both
// the False (WaitingForDeployment) and True (DeploymentReady) paths
// with distinct generation values.
func TestReconcileDeployment_ConditionObservedGeneration(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()

	// Test ObservedGeneration for the WaitingForDeployment path.
	ks := deployTestKeystone()
	ks.Generation = 7

	r := newDeployTestReconciler(s, ks)

	_, err := r.reconcileDeployment(context.Background(), r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	cond := meta.FindStatusCondition(ks.Status.Conditions, "DeploymentReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.ObservedGeneration).To(Equal(int64(7)))

	// Test ObservedGeneration for the DeploymentReady path.
	ks2 := deployTestKeystone()
	ks2.Generation = 12

	deploy := readyDeployment(ks2, "keystone-config-abc123")
	r2 := newDeployTestReconciler(s, ks2, deploy)

	_, err = r2.reconcileDeployment(context.Background(), r2.Client, ks2, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	cond2 := meta.FindStatusCondition(ks2.Status.Conditions, "DeploymentReady")
	g.Expect(cond2).NotTo(BeNil())
	g.Expect(cond2.ObservedGeneration).To(Equal(int64(12)))
}

// indexOf returns the index of the first occurrence of s in slice, or -1.
func indexOf(slice []string, s string) int {
	for i, v := range slice {
		if v == s {
			return i
		}
	}
	return -1
}

// TestBuildKeystoneDeployment_TerminationGracePeriodDefault verifies that when
// spec.TerminationGracePeriodSeconds is nil, the reconciler falls back to the
// shared DefaultTerminationGracePeriodSeconds constant — the same value the
// validating webhook resolves nil against for cross-field arithmetic. Pinning
// both sides to the shared constant guarantees the reconciler and webhook
// cannot silently drift on the drain-window invariant.
func TestBuildKeystoneDeployment_TerminationGracePeriodDefault(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Deployment.TerminationGracePeriodSeconds = nil

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).NotTo(BeNil())
	g.Expect(*deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).
		To(Equal(keystonev1alpha1.DefaultTerminationGracePeriodSeconds))
}

// TestBuildKeystoneDeployment_TerminationGracePeriodCustom verifies that a set
// spec.TerminationGracePeriodSeconds propagates verbatim to the PodSpec
func TestBuildKeystoneDeployment_TerminationGracePeriodCustom(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	custom := int64(90)
	ks.Spec.Deployment.TerminationGracePeriodSeconds = &custom

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).NotTo(BeNil())
	g.Expect(*deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(int64(90)))
}

// TestBuildKeystoneDeployment_PreStopSleepDefault verifies that when
// spec.PreStopSleepSeconds is nil the reconciler falls back to the shared
// DefaultPreStopSleepSeconds constant — the same value the validating webhook
// resolves nil against for cross-field arithmetic. Pinning both sides to the
// shared constant guarantees the reconciler and webhook cannot silently drift
// on the drain-window invariant.
func TestBuildKeystoneDeployment_PreStopSleepDefault(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Deployment.PreStopSleepSeconds = nil

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil())
	g.Expect(container.Lifecycle).NotTo(BeNil())
	g.Expect(container.Lifecycle.PreStop).NotTo(BeNil())
	g.Expect(container.Lifecycle.PreStop.Exec).NotTo(BeNil())
	g.Expect(container.Lifecycle.PreStop.Exec.Command).To(Equal(
		[]string{"/bin/sh", "-c", fmt.Sprintf("sleep %d", keystonev1alpha1.DefaultPreStopSleepSeconds)},
	))
}

// TestBuildKeystoneDeployment_PreStopSleepCustom verifies that a set
// spec.PreStopSleepSeconds propagates into the preStop exec command as
// "sleep <n>".
func TestBuildKeystoneDeployment_PreStopSleepCustom(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	custom := int64(12)
	ks.Spec.Deployment.PreStopSleepSeconds = &custom

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil())
	g.Expect(container.Lifecycle.PreStop.Exec.Command).To(Equal([]string{"/bin/sh", "-c", "sleep 12"}))
}

// TestBuildKeystoneDeployment_PreStopSleepZero verifies that setting
// spec.PreStopSleepSeconds=0 emits "sleep 0" rather than falling back to the
// default — zero is a permitted opt-out value.
func TestBuildKeystoneDeployment_PreStopSleepZero(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	zero := int64(0)
	ks.Spec.Deployment.PreStopSleepSeconds = &zero

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil())
	g.Expect(container.Lifecycle.PreStop.Exec.Command).To(Equal([]string{"/bin/sh", "-c", "sleep 0"}))
}

// TestReconcileAndWebhookDefaultsAgree pins the reconciler's nil-default output
// for terminationGracePeriodSeconds and preStopSleepSeconds to the shared
// keystonev1alpha1.Default* constants that the validating webhook uses for
// cross-field arithmetic. If a future refactor re-introduces a literal on
// either side, this test fails — protecting the drain-window invariant
// (preStopSleep < terminationGracePeriod) from silent drift.
func TestReconcileAndWebhookDefaultsAgree(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Deployment.TerminationGracePeriodSeconds = nil
	ks.Spec.Deployment.PreStopSleepSeconds = nil

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).NotTo(BeNil())
	g.Expect(*deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).
		To(Equal(keystonev1alpha1.DefaultTerminationGracePeriodSeconds),
			"reconciler nil-default for TerminationGracePeriodSeconds must equal the shared webhook constant")

	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil())
	g.Expect(container.Lifecycle).NotTo(BeNil())
	g.Expect(container.Lifecycle.PreStop).NotTo(BeNil())
	g.Expect(container.Lifecycle.PreStop.Exec).NotTo(BeNil())
	g.Expect(container.Lifecycle.PreStop.Exec.Command).To(Equal(
		[]string{"/bin/sh", "-c", fmt.Sprintf("sleep %d", keystonev1alpha1.DefaultPreStopSleepSeconds)},
	), "reconciler nil-default for PreStopSleepSeconds must equal the shared webhook constant")

	g.Expect(keystonev1alpha1.DefaultPreStopSleepSeconds).
		To(BeNumerically("<", keystonev1alpha1.DefaultTerminationGracePeriodSeconds),
			"shared defaults must satisfy the invariant preStopSleep < terminationGracePeriod")
}

// TestUwsgiCommand_HarakiriSet verifies that a non-nil UWSGISpec.Harakiri
// appends "--harakiri <n>" to the command.
func TestUwsgiCommand_HarakiriSet(t *testing.T) {
	g := NewGomegaWithT(t)
	harakiri := int32(25)

	cmd := uwsgiCommand(&keystonev1alpha1.UWSGISpec{
		Processes:     2,
		Threads:       1,
		HTTPKeepAlive: ptr.To(true),
		Harakiri:      &harakiri,
	}, false)

	idx := indexOf(cmd, "--harakiri")
	g.Expect(idx).NotTo(Equal(-1))
	g.Expect(cmd[idx+1]).To(Equal("25"))
}

// TestUwsgiCommand_HarakiriNilOmitted verifies that when UWSGISpec.Harakiri
// is nil, the --harakiri flag is not emitted — the field is an explicit opt-in
// with no hidden default.
func TestUwsgiCommand_HarakiriNilOmitted(t *testing.T) {
	g := NewGomegaWithT(t)

	cmd := uwsgiCommand(&keystonev1alpha1.UWSGISpec{
		Processes:     2,
		Threads:       1,
		HTTPKeepAlive: ptr.To(true),
	}, false)

	g.Expect(cmd).NotTo(ContainElement("--harakiri"))
}

// TestUwsgiCommand_KeepAliveTimeoutSet verifies that a non-nil
// UWSGISpec.HTTPKeepAliveTimeout combined with HTTPKeepAlive=true renders the
// single token "--http-keepalive=<n>" in place of the bare flag.
func TestUwsgiCommand_KeepAliveTimeoutSet(t *testing.T) {
	g := NewGomegaWithT(t)
	timeout := int32(4)

	cmd := uwsgiCommand(&keystonev1alpha1.UWSGISpec{
		Processes:            2,
		Threads:              1,
		HTTPKeepAlive:        ptr.To(true),
		HTTPKeepAliveTimeout: &timeout,
	}, false)

	g.Expect(cmd).To(ContainElement("--http-keepalive=4"))
	// Neither the bare flag nor any other token with the keep-alive prefix.
	g.Expect(cmd).NotTo(ContainElement(SatisfyAll(HavePrefix("--http-keepalive"), Not(Equal("--http-keepalive=4")))))
}

// TestUwsgiCommand_KeepAliveTimeoutNilOmitted verifies that when
// UWSGISpec.HTTPKeepAliveTimeout is nil, only the bare --http-keepalive is
// emitted.
func TestUwsgiCommand_KeepAliveTimeoutNilOmitted(t *testing.T) {
	g := NewGomegaWithT(t)

	cmd := uwsgiCommand(&keystonev1alpha1.UWSGISpec{
		Processes:     2,
		Threads:       1,
		HTTPKeepAlive: ptr.To(true),
	}, false)

	g.Expect(cmd).To(ContainElement("--http-keepalive"))
	g.Expect(cmd).NotTo(ContainElement(HavePrefix("--http-keepalive=")))
}

// TestUwsgiCommand_KeepAliveTimeoutIgnoredWhenKeepAliveDisabled verifies that
// HTTPKeepAliveTimeout is silently ignored when HTTPKeepAlive=false — the
// timeout is meaningless without the parent feature, and the webhook forbids
// this combination, so the command builder renders no keep-alive token at all.
func TestUwsgiCommand_KeepAliveTimeoutIgnoredWhenKeepAliveDisabled(t *testing.T) {
	g := NewGomegaWithT(t)
	timeout := int32(4)

	cmd := uwsgiCommand(&keystonev1alpha1.UWSGISpec{
		Processes:            2,
		Threads:              1,
		HTTPKeepAlive:        ptr.To(false),
		HTTPKeepAliveTimeout: &timeout,
	}, false)

	g.Expect(cmd).NotTo(ContainElement(HavePrefix("--http-keepalive")))
}

// TestUwsgiCommand_IncludesLogMasterAndLogFormat verifies that uwsgiCommand
// always emits --log-master and --log-format <literal> between the
// keep-alive token and the --wsgi-file line, regardless of
// HTTPKeepAlive/HTTPKeepAliveTimeout state. requires uWSGI master
// logging to be unconditionally on so request lines reach stderr in every
// configuration.
func TestUwsgiCommand_IncludesLogMasterAndLogFormat(t *testing.T) {
	const expectedFormat = "%(method) %(uri) => generated %(rsize) bytes in %(msecs) msecs (%(proto) %(status))"

	timeout := int32(4)
	cases := []struct {
		name string
		spec *keystonev1alpha1.UWSGISpec
	}{
		{
			name: "keepalive enabled without timeout",
			spec: &keystonev1alpha1.UWSGISpec{
				Processes:     2,
				Threads:       1,
				HTTPKeepAlive: ptr.To(true),
			},
		},
		{
			name: "keepalive enabled with timeout",
			spec: &keystonev1alpha1.UWSGISpec{
				Processes:            2,
				Threads:              1,
				HTTPKeepAlive:        ptr.To(true),
				HTTPKeepAliveTimeout: &timeout,
			},
		},
		{
			name: "keepalive disabled",
			spec: &keystonev1alpha1.UWSGISpec{
				Processes:     2,
				Threads:       1,
				HTTPKeepAlive: ptr.To(false),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			cmd := uwsgiCommand(tc.spec, false)

			logMasterIdx := indexOf(cmd, "--log-master")
			logFormatIdx := indexOf(cmd, "--log-format")
			wsgiFileIdx := indexOf(cmd, "--wsgi-file")

			g.Expect(logMasterIdx).NotTo(Equal(-1), "--log-master must be present")
			g.Expect(logFormatIdx).NotTo(Equal(-1), "--log-format must be present")
			g.Expect(wsgiFileIdx).NotTo(Equal(-1))

			// --log-format must be followed immediately by the exact literal value
			// as a single argument (not split).
			g.Expect(cmd[logFormatIdx+1]).To(Equal(expectedFormat),
				"--log-format value must be the exact literal format string")

			// Insertion point: after the keep-alive token (when present) and
			// before --wsgi-file.
			g.Expect(logMasterIdx).To(BeNumerically("<", wsgiFileIdx),
				"--log-master must precede --wsgi-file")
			g.Expect(logFormatIdx).To(BeNumerically("<", wsgiFileIdx),
				"--log-format must precede --wsgi-file")

			if tc.spec.HTTPKeepAlive == nil || *tc.spec.HTTPKeepAlive {
				keepAliveToken := "--http-keepalive"
				if tc.spec.HTTPKeepAliveTimeout != nil {
					keepAliveToken = fmt.Sprintf("--http-keepalive=%d", *tc.spec.HTTPKeepAliveTimeout)
				}
				keepAliveIdx := indexOf(cmd, keepAliveToken)
				g.Expect(keepAliveIdx).NotTo(Equal(-1), "keep-alive token %q must be present", keepAliveToken)
				g.Expect(logMasterIdx).To(BeNumerically(">", keepAliveIdx),
					"--log-master must follow the keep-alive token")
			}
		})
	}
}

// TestUwsgiCommand_FlagOrderDeterministic verifies that the command ordering
// is deterministic for the same input, so the pod template hash is stable
// across reconciles. The relative-order assertions intentionally mirror
// TestUwsgiCommand_IncludesLogMasterAndLogFormat: pinning the canonical
// indices (e.g. --log-master at 6, --log-format at 7) would make this test
// brittle to any future flag inserted before --log-master even when the
// layout is still semantically correct.
func TestUwsgiCommand_FlagOrderDeterministic(t *testing.T) {
	g := NewGomegaWithT(t)
	harakiri := int32(25)
	timeout := int32(4)
	spec := &keystonev1alpha1.UWSGISpec{
		Processes:            2,
		Threads:              1,
		HTTPKeepAlive:        ptr.To(true),
		Harakiri:             &harakiri,
		HTTPKeepAliveTimeout: &timeout,
	}

	first := uwsgiCommand(spec, false)
	second := uwsgiCommand(spec, false)

	g.Expect(first).To(Equal(second))

	// Assert the layout invariant by relative position rather than absolute
	// index: --log-master/--log-format must precede --wsgi-file, and
	// --log-format must immediately follow --log-master so that --log-format's
	// literal value is its argument.
	g.Expect(indexOf(first, "--log-master")).NotTo(Equal(-1),
		"--log-master must be present")
	g.Expect(indexOf(first, "--log-format")).NotTo(Equal(-1),
		"--log-format must be present")
	g.Expect(indexOf(first, "--log-master")).To(BeNumerically("<", indexOf(first, "--wsgi-file")),
		"--log-master must precede --wsgi-file")
	g.Expect(indexOf(first, "--log-format")).To(Equal(indexOf(first, "--log-master")+1),
		"--log-format must immediately follow --log-master so its literal value is the next argv element")
}

// TestBuildKeystoneDeployment_DefaultRollingUpdateStrategy verifies that when
// spec.Strategy is nil, the reconciler injects a RollingUpdate strategy with
// MaxUnavailable=0 and MaxSurge=1 so available capacity never dips below
// spec.replicas during an image-tag patch.
func TestBuildKeystoneDeployment_DefaultRollingUpdateStrategy(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Deployment.Strategy = nil

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
	g.Expect(deploy.Spec.Strategy.RollingUpdate).NotTo(BeNil())
	g.Expect(deploy.Spec.Strategy.RollingUpdate.MaxUnavailable).NotTo(BeNil())
	g.Expect(*deploy.Spec.Strategy.RollingUpdate.MaxUnavailable).To(Equal(intstr.FromInt32(0)))
	g.Expect(deploy.Spec.Strategy.RollingUpdate.MaxSurge).NotTo(BeNil())
	g.Expect(*deploy.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(intstr.FromInt32(1)))
}

// TestBuildKeystoneDeployment_StrategyStableAcrossReconciles verifies that two
// calls to buildKeystoneDeployment with identical input produce deeply equal
// Strategy blocks.
//
// Drift note: EnsureDeployment unconditionally assigns `existing.Spec =
// deploy.Spec`, so it does not gate the update on a drift check.
// The stability contract we need is that buildKeystoneDeployment returns the
// same Strategy for the same input — this guarantees the repeated Update
// calls produce a no-op spec diff at the API server, which in turn keeps the
// Deployment controller from triggering new rollouts on each reconcile. The
// one-time convergence scenario (pre-existing Deployment built by an older
// operator that never set Strategy, so the API server defaulted it to 25%/25%)
// is covered by TestEnsureDeployment_StrategyConvergesFromServerDefault below.
func TestBuildKeystoneDeployment_StrategyStableAcrossReconciles(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	first := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)
	second := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(first.Spec.Strategy).To(Equal(second.Spec.Strategy))
}

// TestEnsureDeployment_StrategyConvergesFromServerDefault verifies the
// one-time convergence case: an existing Deployment was created by an older
// operator version that did not set Strategy, so the API server defaulted it
// to RollingUpdate 25%/25%. After the upgrade, buildKeystoneDeployment emits
// the new 0/1 default, and a single reconcile must overwrite the server
// default without error. A second reconcile must then produce a stable spec
// (no further Strategy changes).
func TestEnsureDeployment_StrategyConvergesFromServerDefault(t *testing.T) {
	g := NewGomegaWithT(t)
	s := deployTestScheme()
	ks := deployTestKeystone()

	// Seed an existing Deployment that mimics the server-defaulted Strategy
	// (25%/25%) — as if created by an older operator that omitted the field.
	existing := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)
	serverDefaultUnavailable := intstr.FromString("25%")
	serverDefaultSurge := intstr.FromString("25%")
	existing.Spec.Strategy = appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{
			MaxUnavailable: &serverDefaultUnavailable,
			MaxSurge:       &serverDefaultSurge,
		},
	}
	r := newDeployTestReconciler(s, ks, existing)

	ctx := context.Background()

	// First reconcile: the default 0/1 strategy overwrites the server default.
	_, err := r.reconcileDeployment(ctx, r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	var afterFirst appsv1.Deployment
	g.Expect(r.Client.Get(ctx, types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &afterFirst)).To(Succeed())
	g.Expect(afterFirst.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
	g.Expect(*afterFirst.Spec.Strategy.RollingUpdate.MaxUnavailable).To(Equal(intstr.FromInt32(0)))
	g.Expect(*afterFirst.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(intstr.FromInt32(1)))

	// Second reconcile: the Strategy block must remain identical — no further
	// drift-triggered rollout (the stability contract from
	// TestBuildKeystoneDeployment_StrategyStableAcrossReconciles held end-to-end).
	_, err = r.reconcileDeployment(ctx, r.Client, ks, "keystone-config-abc123", "", "", nil)
	g.Expect(err).NotTo(HaveOccurred())

	var afterSecond appsv1.Deployment
	g.Expect(r.Client.Get(ctx, types.NamespacedName{
		Name: "test-keystone", Namespace: "default",
	}, &afterSecond)).To(Succeed())
	g.Expect(afterSecond.Spec.Strategy).To(Equal(afterFirst.Spec.Strategy))
}

// TestBuildKeystoneDeployment_StrategyOverrideRollingCustomPercents verifies
// that a user-provided RollingUpdate strategy with percentage-based surge and
// unavailable values passes through verbatim.
func TestBuildKeystoneDeployment_StrategyOverrideRollingCustomPercents(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	maxUnavailable := intstr.FromString("25%")
	maxSurge := intstr.FromString("50%")
	ks.Spec.Deployment.Strategy = &appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{
			MaxUnavailable: &maxUnavailable,
			MaxSurge:       &maxSurge,
		},
	}

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
	g.Expect(deploy.Spec.Strategy.RollingUpdate).NotTo(BeNil())
	g.Expect(*deploy.Spec.Strategy.RollingUpdate.MaxUnavailable).To(Equal(intstr.FromString("25%")))
	g.Expect(*deploy.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(intstr.FromString("50%")))
}

// TestBuildKeystoneDeployment_StrategyOverrideRecreate verifies that a
// user-provided Recreate strategy passes through verbatim without the default
// RollingUpdate block being layered on top.
func TestBuildKeystoneDeployment_StrategyOverrideRecreate(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Deployment.Strategy = &appsv1.DeploymentStrategy{
		Type: appsv1.RecreateDeploymentStrategyType,
	}

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Strategy.Type).To(Equal(appsv1.RecreateDeploymentStrategyType))
	g.Expect(deploy.Spec.Strategy.RollingUpdate).To(BeNil())
}

// TestBuildKeystoneDeployment_ContainerNameIsKeystone verifies that the sole
// container in the Keystone Deployment is named "keystone".
// Symmetric with Service/<cr-name> and ensures `kubectl logs <pod> -c keystone`
// resolves without falling back to the legacy name.
// keystone-api-legacy: pre-rename name documented for traceability.
func TestBuildKeystoneDeployment_ContainerNameIsKeystone(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Template.Spec.Containers).To(HaveLen(1),
		"Deployment must define exactly one container")
	g.Expect(deploy.Spec.Template.Spec.Containers[0].Name).To(Equal("keystone"),
		"container Name must be 'keystone'") // keystone-api-legacy: legacy name "keystone-api" referenced for traceability.
}

// TestBuildKeystoneDeployment_NamedPortIsKeystone verifies that the
// container's named port is "keystone" with ContainerPort 5000.
// The rename is local-cosmetic: Service targetPort and HTTPRoute backendRef.port
// continue to reference the int 5000, so no cross-resource changes are required.
// keystone-api-legacy: pre-rename name documented for traceability.
func TestBuildKeystoneDeployment_NamedPortIsKeystone(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Template.Spec.Containers).To(HaveLen(1))
	ports := deploy.Spec.Template.Spec.Containers[0].Ports
	g.Expect(ports).To(HaveLen(1),
		"container must define exactly one named port")
	g.Expect(ports[0].Name).To(Equal("keystone"),
		"named port must be 'keystone'") // keystone-api-legacy: legacy name "keystone-api" referenced for traceability.
	g.Expect(ports[0].ContainerPort).To(Equal(int32(5000)),
		"ContainerPort must remain 5000 — the rename is name-only")
}

// TestBuildKeystoneDeployment_NameMatchesCR pins the Deployment ObjectMeta.Name
// to the bare CR name (no `-api` suffix). Symmetric with the Service, PDB, and
// HPA name guards: together they assert the operator emits sub-resources at
// `<cr-name>` rather than the legacy `<cr-name>-api`. // keystone-api-legacy: pre-rename name referenced for traceability.
func TestBuildKeystoneDeployment_NameMatchesCR(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Name).To(Equal(ks.Name),
		"Deployment Name must equal the CR name")
	g.Expect(deploy.Name).NotTo(HaveSuffix("-api"),
		"Deployment Name must not carry the legacy `-api` suffix")
}

// TestBuildKeystoneService_NameMatchesCR pins the Service ObjectMeta.Name to
// the bare CR name. The cluster-internal Keystone URL is
// `http://<cr-name>.<ns>.svc...:5000/v3`, so any drift here would silently
// break in-cluster clients that follow the documented DNS form.
func TestBuildKeystoneService_NameMatchesCR(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	svc := buildKeystoneService(ks, false, true)

	g.Expect(svc.Name).To(Equal(ks.Name),
		"Service Name must equal the CR name")
	g.Expect(svc.Name).NotTo(HaveSuffix("-api"),
		"Service Name must not carry the legacy `-api` suffix")
}

// TestBuildPodDisruptionBudget_NameMatchesCR pins the PDB ObjectMeta.Name to
// the bare CR name. Chaos e2e tests look up the PDB by `<cr-name>`, so any
// drift here would break the chaos suite's PDB-availability assertion
func TestBuildPodDisruptionBudget_NameMatchesCR(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	pdb := buildPodDisruptionBudget(ks)

	g.Expect(pdb.Name).To(Equal(ks.Name),
		"PodDisruptionBudget Name must equal the CR name")
	g.Expect(pdb.Name).NotTo(HaveSuffix("-api"),
		"PodDisruptionBudget Name must not carry the legacy `-api` suffix")
}

// TestBuildKeystoneDeployment_DBTLSVolumeAndMount_WhenEnabled verifies that
// the API pod gets a Projected "db-tls" Volume sourcing ca.crt from
// caBundleSecretRef and tls.crt/tls.key from clientCertSecretRef, and a
// matching read-only VolumeMount at /etc/keystone/db-tls/, when
// spec.database.tls.enabled=true. The user-supplied
// Secret names must be honored verbatim. Name-based assertions only — additive
// volumes must not perturb the existing volume order.
func TestBuildKeystoneDeployment_DBTLSVolumeAndMount_WhenEnabled(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Database.TLS = &commonv1.DatabaseTLSSpec{
		Mode:                "verify-full",
		CABundleSecretRef:   commonv1.SecretRefSpec{Name: "db-server-ca"},
		ClientCertSecretRef: commonv1.SecretRefSpec{Name: "test-keystone-db-client"},
	}

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	var tlsVol corev1.Volume
	var tlsVolFound bool
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.Name == "db-tls" {
			tlsVol = v
			tlsVolFound = true
			break
		}
	}
	g.Expect(tlsVolFound).To(BeTrue(),
		"db-tls Volume must be present when TLS is enabled")
	g.Expect(tlsVol.Projected).NotTo(BeNil(),
		"db-tls Volume must be Projected so both Secret refs are honored")
	g.Expect(tlsVol.Projected.DefaultMode).NotTo(BeNil(),
		"db-tls Volume must set DefaultMode")
	g.Expect(*tlsVol.Projected.DefaultMode).To(Equal(int32(0o400)),
		"db-tls Volume DefaultMode must be 0o400 (owner read-only)")
	expectDBTLSProjection(g, tlsVol.Projected, "db-server-ca", "test-keystone-db-client")

	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil())
	var tlsMount corev1.VolumeMount
	var tlsMountFound bool
	for _, m := range container.VolumeMounts {
		if m.Name == "db-tls" {
			tlsMount = m
			tlsMountFound = true
			break
		}
	}
	g.Expect(tlsMountFound).To(BeTrue(),
		"db-tls VolumeMount must be present on keystone container when TLS enabled")
	g.Expect(tlsMount.MountPath).To(Equal("/etc/keystone/db-tls/"),
		"db-tls VolumeMount path must match ssl_* DSN parameter directory")
	g.Expect(tlsMount.ReadOnly).To(BeTrue(),
		"db-tls VolumeMount must be read-only")
}

// TestBuildKeystoneDeployment_DBTLSVolume_UsesUserSuppliedSecretNames verifies
// the BLOCKER fix from review #1: the db-tls Volume must reference the
// user-supplied caBundleSecretRef.Name and clientCertSecretRef.Name verbatim
// (not the hardcoded "<name>-db-client" baked into the previous implementation).
// This is the brownfield-PKI shape where the trust bundle and client keypair
// live in two distinct Secrets.
func TestBuildKeystoneDeployment_DBTLSVolume_UsesUserSuppliedSecretNames(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Database.TLS = &commonv1.DatabaseTLSSpec{
		Mode:                "verify-full",
		CABundleSecretRef:   commonv1.SecretRefSpec{Name: "enterprise-root-ca-bundle"},
		ClientCertSecretRef: commonv1.SecretRefSpec{Name: "site-specific-client-keypair"},
	}

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	tlsVol := findVolumeByName(deploy.Spec.Template.Spec.Volumes, "db-tls")
	g.Expect(tlsVol).NotTo(BeNil(),
		"db-tls Volume must be present when TLS is enabled")
	g.Expect(tlsVol.Projected).NotTo(BeNil(),
		"db-tls Volume must be Projected so both Secret refs are honored")
	expectDBTLSProjection(g, tlsVol.Projected,
		"enterprise-root-ca-bundle", "site-specific-client-keypair")
}

// TestBuildKeystoneDeployment_DBTLSVolumeAbsent_WhenNil verifies that no
// db-tls Volume or VolumeMount is added when spec.database.tls is nil
// (must preserve pre-feature behaviour).
func TestBuildKeystoneDeployment_DBTLSVolumeAbsent_WhenNil(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone() // TLS == nil
	g.Expect(ks.Spec.Database.TLS).To(BeNil(),
		"precondition: deployTestKeystone must leave Database.TLS nil")

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	for _, v := range deploy.Spec.Template.Spec.Volumes {
		g.Expect(v.Name).NotTo(Equal("db-tls"),
			"db-tls Volume must NOT be present when TLS is nil")
	}
	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil())
	for _, m := range container.VolumeMounts {
		g.Expect(m.Name).NotTo(Equal("db-tls"),
			"db-tls VolumeMount must NOT be present when TLS is nil")
	}
}

// TestBuildKeystoneDeployment_DBTLSVolumeAbsent_WhenDisabled verifies that
// the db-tls Volume/Mount are gated on an enabled TLS mode; a mode: "disabled"
// block (with cert refs retained) must not project the keypair into the pod.
func TestBuildKeystoneDeployment_DBTLSVolumeAbsent_WhenDisabled(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Database.TLS = &commonv1.DatabaseTLSSpec{
		Mode:                "disabled",
		CABundleSecretRef:   commonv1.SecretRefSpec{Name: "db-server-ca"},
		ClientCertSecretRef: commonv1.SecretRefSpec{Name: "test-keystone-db-client"},
	}

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", nil)

	for _, v := range deploy.Spec.Template.Spec.Volumes {
		g.Expect(v.Name).NotTo(Equal("db-tls"),
			"db-tls Volume must NOT be present when TLS mode is disabled")
	}
	container := findContainerByName(deploy.Spec.Template.Spec.Containers, "keystone")
	g.Expect(container).NotTo(BeNil())
	for _, m := range container.VolumeMounts {
		g.Expect(m.Name).NotTo(Equal("db-tls"),
			"db-tls VolumeMount must NOT be present when TLS mode is disabled")
	}
}

// dynamicManagedDeployKeystone returns a managed-mode Keystone with Dynamic
// credentials for the db-connection-hash annotation tests.
func dynamicManagedDeployKeystone() *keystonev1alpha1.Keystone {
	ks := deployTestKeystone()
	ks.Spec.Database = commonv1.DatabaseSpec{
		ClusterRef:      &corev1.LocalObjectReference{Name: "mariadb"},
		Database:        "keystone",
		SecretRef:       commonv1.SecretRefSpec{Name: "keystone-db-credentials"},
		CredentialsMode: commonv1.CredentialsModeDynamic,
	}
	return ks
}

// TestBuildKeystoneDeployment_DynamicHashAnnotation verifies the
// db-connection-hash pod-template annotation is stamped in Dynamic credentials
// mode so a rotated engine-issued credential rolls the Deployment.
func TestBuildKeystoneDeployment_DynamicHashAnnotation(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := dynamicManagedDeployKeystone()

	deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "deadbeef", "", nil)

	g.Expect(deploy.Spec.Template.Annotations).To(
		HaveKeyWithValue("keystone.c5c3.io/db-connection-hash", "deadbeef"),
	)
}

// TestBuildKeystoneDeployment_HashAnnotationInEveryCredentialsMode verifies the
// hash annotation is stamped for Static, Dynamic and brownfield specs when a
// hash is supplied, so a new database route rolls the Deployment in every
// credentials mode, and that an empty hash (no derived Secret materialised
// yet) leaves the key absent. Asserts only the specific key so unrelated
// annotations are not forbidden.
func TestBuildKeystoneDeployment_HashAnnotationInEveryCredentialsMode(t *testing.T) {
	staticKS := dynamicManagedDeployKeystone()
	staticKS.Spec.Database.CredentialsMode = commonv1.CredentialsModeStatic

	tests := []struct {
		name     string
		keystone *keystonev1alpha1.Keystone
	}{
		{name: "static", keystone: staticKS},
		{name: "dynamic", keystone: dynamicManagedDeployKeystone()},
		// deployTestKeystone is brownfield, with CredentialsMode empty.
		{name: "brownfield", keystone: deployTestKeystone()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			stamped := buildKeystoneDeployment(tc.keystone, "keystone-config-abc123", "deadbeef", "", nil)
			g.Expect(stamped.Spec.Template.Annotations).To(
				HaveKeyWithValue("keystone.c5c3.io/db-connection-hash", "deadbeef"),
			)

			empty := buildKeystoneDeployment(tc.keystone, "keystone-config-abc123", "", "", nil)
			g.Expect(empty.Spec.Template.Annotations).NotTo(
				HaveKey("keystone.c5c3.io/db-connection-hash"),
			)
		})
	}
}

// TestBuildKeystoneDeployment_HashAnnotationChangesWithCredential verifies the
// annotation value tracks the supplied hash, so a rotated credential changes the
// pod template and triggers a rollout.
func TestBuildKeystoneDeployment_HashAnnotationChangesWithCredential(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := dynamicManagedDeployKeystone()

	first := buildKeystoneDeployment(ks, "keystone-config-abc123", "hash-1", "", nil)
	second := buildKeystoneDeployment(ks, "keystone-config-abc123", "hash-2", "", nil)

	g.Expect(first.Spec.Template.Annotations["keystone.c5c3.io/db-connection-hash"]).
		NotTo(Equal(second.Spec.Template.Annotations["keystone.c5c3.io/db-connection-hash"]))
}

// testDeployFederationProjection returns a minimal federation projection for
// deployment-builder tests.
func testDeployFederationProjection() *federationProjection {
	return &federationProjection{
		SecretName: "test-keystone-federation-abcd1234",
		MetadataItems: []corev1.KeyToPath{
			{Key: "corp-oidc.provider", Path: "idp.example.com%2Frealms%2Fcobaltcore.provider"},
			{Key: "corp-oidc.client", Path: "idp.example.com%2Frealms%2Fcobaltcore.client"},
			{Key: "corp-oidc.conf", Path: "idp.example.com%2Frealms%2Fcobaltcore.conf"},
		},
		RemoteIDAttribute: "HTTP_OIDC_ISS",
		ProxyImage:        commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone-federation-proxy", Tag: "latest"},
		EgressPorts:       []int32{443},
	}
}

// TestBuildKeystoneDeployment_FederationSidecar verifies the federation-active
// pod shape: the mod_auth_openidc sidecar with both Secret-backed config
// volumes (mapped via KeyToPath onto the real metadata filenames), the
// emptyDir scratch space, exec-form keystone probes (kubelet probes cannot
// reach a localhost-bound uWSGI), and the rebound uWSGI command, which keeps
// the request buffer the builder sets.
func TestBuildKeystoneDeployment_FederationSidecar(t *testing.T) {
	g := NewGomegaWithT(t)
	fed := testDeployFederationProjection()
	deploy := buildKeystoneDeployment(deployTestKeystone(), "keystone-config-abc123", "", "", fed)

	containers := map[string]corev1.Container{}
	for _, c := range deploy.Spec.Template.Spec.Containers {
		containers[c.Name] = c
	}
	g.Expect(containers).To(HaveKey("keystone"))
	g.Expect(containers).To(HaveKey("federation-proxy"))

	proxy := containers["federation-proxy"]
	g.Expect(proxy.Image).To(Equal("ghcr.io/c5c3/keystone-federation-proxy:latest"))
	g.Expect(proxy.SecurityContext).NotTo(BeNil())
	g.Expect(proxy.Command).To(ContainElements("apache2", "-DFOREGROUND"))
	g.Expect(proxy.ReadinessProbe.HTTPGet.Port.IntValue()).To(Equal(int(federationProxyPort)))

	mounts := map[string]corev1.VolumeMount{}
	for _, m := range proxy.VolumeMounts {
		mounts[m.Name] = m
	}
	g.Expect(mounts).To(HaveKey(federationProxyConfigVolumeName))
	g.Expect(mounts[federationProxyConfigVolumeName].MountPath).To(Equal(federationProxyConfMountPath))
	g.Expect(mounts).To(HaveKey(federationMetadataVolumeName))
	g.Expect(mounts[federationMetadataVolumeName].MountPath).To(Equal(federationMetadataMountPath))
	g.Expect(mounts).To(HaveKey(federationProxyTmpVolumeName))
	g.Expect(mounts[federationProxyTmpVolumeName].MountPath).To(Equal("/tmp"))

	volumes := map[string]corev1.Volume{}
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		volumes[v.Name] = v
	}
	g.Expect(volumes[federationProxyConfigVolumeName].Secret.SecretName).To(Equal(fed.SecretName))
	g.Expect(volumes[federationProxyConfigVolumeName].Secret.Items).To(ConsistOf(
		corev1.KeyToPath{Key: "proxy.conf", Path: "proxy.conf"},
	))
	g.Expect(volumes[federationMetadataVolumeName].Secret.SecretName).To(Equal(fed.SecretName))
	g.Expect(volumes[federationMetadataVolumeName].Secret.Items).To(Equal(fed.MetadataItems))
	g.Expect(volumes[federationProxyTmpVolumeName].EmptyDir).NotTo(BeNil())

	// The keystone container's kubelet-side probes become exec probes.
	keystoneC := containers["keystone"]
	g.Expect(keystoneC.LivenessProbe.Exec).NotTo(BeNil())
	g.Expect(keystoneC.LivenessProbe.TCPSocket).To(BeNil())
	g.Expect(keystoneC.StartupProbe.Exec).NotTo(BeNil())
	g.Expect(keystoneC.StartupProbe.HTTPGet).To(BeNil())
	g.Expect(strings.Join(keystoneC.StartupProbe.Exec.Command, " ")).To(ContainSubstring("127.0.0.1:5000"))

	// uWSGI binds localhost and keeps the builder's request buffer, which the
	// claim headers need.
	cmd := keystoneC.Command
	httpIdx := indexOf(cmd, "--http")
	g.Expect(httpIdx).NotTo(Equal(-1))
	g.Expect(cmd[httpIdx+1]).To(Equal("127.0.0.1:5000"))
	bufIdx := indexOf(cmd, "--buffer-size")
	g.Expect(bufIdx).NotTo(Equal(-1))
	g.Expect(cmd[bufIdx+1]).To(Equal("65535"))
}

// TestProbeTimeouts pins the explicit probe timeouts: every probe that forks
// a process (the exec variants) or traverses the proxy chain carries a
// timeout above its inner timeout and below its period — the kubelet's
// 1-second default would otherwise kill the shell+python exec probes before
// their inner timeout ever applies. The keystone liveness probe carries 10s
// in both variants, while the sidecar's plain TCPSocket checks keep the
// kubelet default.
func TestProbeTimeouts(t *testing.T) {
	g := NewGomegaWithT(t)

	// Startup: the shared struct carries the timeout in both variants.
	g.Expect(keystoneStartupProbe(false).TimeoutSeconds).To(Equal(int32(8)))
	g.Expect(keystoneStartupProbe(true).TimeoutSeconds).To(Equal(int32(8)))

	// Liveness: both variants carry 10s, the liveness timeout of every API
	// front end (#1294); the exec variant's value still sits above its inner
	// 5s connect timeout and below the 20s period.
	g.Expect(keystoneLivenessProbe(true).TimeoutSeconds).To(Equal(int32(10)))
	g.Expect(keystoneLivenessProbe(false).TimeoutSeconds).To(Equal(int32(10)))

	// Sidecar: readiness goes through Apache and uWSGI and gets 5s; the TCP
	// startup/liveness probes fork no process and keep the default, with
	// their periods untouched.
	proxy := buildFederationProxyContainer(testDeployFederationProjection(), corev1.ResourceRequirements{})
	g.Expect(proxy.ReadinessProbe.TimeoutSeconds).To(Equal(int32(5)))
	g.Expect(proxy.StartupProbe.TimeoutSeconds).To(Equal(int32(0)))
	g.Expect(proxy.StartupProbe.PeriodSeconds).To(Equal(int32(2)))
	g.Expect(proxy.LivenessProbe.TimeoutSeconds).To(Equal(int32(0)))
	g.Expect(proxy.LivenessProbe.PeriodSeconds).To(Equal(int32(20)))
}

// The federation-proxy sidecar renders the sidecar defaults when
// spec.federation.proxyResources is unset, and a block that names only a
// memory limit keeps it, gains no memory request, and gets the 25m CPU
// request.
func TestBuildKeystoneDeployment_FederationProxyResources(t *testing.T) {
	proxyResources := func(ks *keystonev1alpha1.Keystone) corev1.ResourceRequirements {
		deploy := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", testDeployFederationProjection())
		for _, c := range deploy.Spec.Template.Spec.Containers {
			if c.Name == "federation-proxy" {
				return c.Resources
			}
		}
		t.Fatal("no federation-proxy container rendered")
		return corev1.ResourceRequirements{}
	}

	t.Run("defaults", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ks := deployTestKeystone()
		ks.Spec.Federation = nil

		g.Expect(proxyResources(ks)).To(Equal(corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("25m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
		}))
	})

	t.Run("limit only", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ks := deployTestKeystone()
		ks.Spec.Federation = &keystonev1alpha1.FederationSpec{ProxyResources: &corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
		}}

		g.Expect(proxyResources(ks)).To(Equal(corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("25m")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
		}))
	})
}

// TestBuildKeystoneDeployment_SAMLOnlyMountsMellonNotMetadata verifies a
// SAML-only projection mounts the federation-mellon volume and NOT the
// federation-metadata volume: mounting an item-less metadata Secret volume would
// project ALL keys, leaking the SP key material into OIDCMetadataDir.
func TestBuildKeystoneDeployment_SAMLOnlyMountsMellonNotMetadata(t *testing.T) {
	g := NewGomegaWithT(t)
	fed := &federationProjection{
		SecretName: "test-keystone-federation-abcd1234",
		MellonItems: []corev1.KeyToPath{
			{Key: samlSPKeyFileName, Path: samlSPKeyFileName},
			{Key: samlSPCertFileName, Path: samlSPCertFileName},
			{Key: samlSPMetadataFileName, Path: samlSPMetadataFileName},
			{Key: "corp-saml.idp-metadata.xml", Path: "corp-saml.idp-metadata.xml"},
		},
		SAMLProtocolID:        "mapped",
		SAMLRemoteIDAttribute: "HTTP_MELLON_IDP",
		ProxyImage:            commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone-federation-proxy", Tag: "latest"},
	}
	deploy := buildKeystoneDeployment(deployTestKeystone(), "keystone-config-abc123", "", "", fed)

	containers := map[string]corev1.Container{}
	for _, c := range deploy.Spec.Template.Spec.Containers {
		containers[c.Name] = c
	}
	g.Expect(containers).To(HaveKey("federation-proxy"))

	mounts := map[string]corev1.VolumeMount{}
	for _, m := range containers["federation-proxy"].VolumeMounts {
		mounts[m.Name] = m
	}
	g.Expect(mounts).To(HaveKey(federationMellonVolumeName))
	g.Expect(mounts[federationMellonVolumeName].MountPath).To(Equal(federationMellonMountPath))
	g.Expect(mounts).NotTo(HaveKey(federationMetadataVolumeName), "no OIDC metadata volume for a SAML-only projection")

	volumes := map[string]corev1.Volume{}
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		volumes[v.Name] = v
	}
	g.Expect(volumes).To(HaveKey(federationMellonVolumeName))
	g.Expect(volumes[federationMellonVolumeName].Secret.SecretName).To(Equal(fed.SecretName))
	g.Expect(volumes[federationMellonVolumeName].Secret.Items).To(Equal(fed.MellonItems))
	g.Expect(volumes).NotTo(HaveKey(federationMetadataVolumeName))
}

// TestBuildKeystoneDeployment_NoFederationKeepsSingleContainer pins the
// zero-federation contract: one container, pod-IP-reachable uWSGI with the
// builder's request buffer, kubelet TCP/HTTP probes, no federation volumes.
func TestBuildKeystoneDeployment_NoFederationKeepsSingleContainer(t *testing.T) {
	g := NewGomegaWithT(t)
	deploy := buildKeystoneDeployment(deployTestKeystone(), "keystone-config-abc123", "", "", nil)

	g.Expect(deploy.Spec.Template.Spec.Containers).To(HaveLen(1))
	keystoneC := deploy.Spec.Template.Spec.Containers[0]
	g.Expect(keystoneC.LivenessProbe.TCPSocket).NotTo(BeNil())
	g.Expect(keystoneC.StartupProbe.HTTPGet).NotTo(BeNil())

	cmd := keystoneC.Command
	httpIdx := indexOf(cmd, "--http")
	g.Expect(cmd[httpIdx+1]).To(Equal(":5000"))
	bufIdx := indexOf(cmd, "--buffer-size")
	g.Expect(bufIdx).NotTo(Equal(-1))
	g.Expect(cmd[bufIdx+1]).To(Equal("65535"))

	for _, v := range deploy.Spec.Template.Spec.Volumes {
		g.Expect(v.Name).NotTo(HavePrefix("federation-"))
	}
}

// TestBuildKeystoneService_FederationTargetPortSwitch verifies the Service
// port stays 5000 in both shapes while the targetPort switches to the proxy
// when federation is active.
func TestBuildKeystoneService_FederationTargetPortSwitch(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()

	plain := buildKeystoneService(ks, false, true)
	g.Expect(plain.Spec.Ports[0].Port).To(Equal(int32(5000)))
	g.Expect(plain.Spec.Ports[0].TargetPort.IntValue()).To(Equal(5000))

	federated := buildKeystoneService(ks, true, true)
	g.Expect(federated.Spec.Ports[0].Port).To(Equal(int32(5000)), "the Service port is the stable API contract")
	g.Expect(federated.Spec.Ports[0].TargetPort.IntValue()).To(Equal(int(federationProxyPort)))
}

// TestBuildPodDisruptionBudget_FollowsTheHPAMinimum pins the budget to the
// lower replica bound: an autoscaler that may scale three configured replicas
// down to one pod gets maxUnavailable=1, because minAvailable=1 would refuse
// every eviction of that last pod and stall a node drain. Without autoscaling
// the three replicas keep minAvailable=1.
func TestBuildPodDisruptionBudget_FollowsTheHPAMinimum(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := deployTestKeystone()
	ks.Spec.Deployment.Replicas = 3
	ks.Spec.Autoscaling = &keystonev1alpha1.AutoscalingSpec{
		MinReplicas:          ptr.To(int32(1)),
		MaxReplicas:          5,
		TargetCPUUtilization: ptr.To(int32(80)),
	}

	pdb := buildPodDisruptionBudget(ks)
	g.Expect(pdb.Spec.MaxUnavailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(pdb.Spec.MinAvailable).To(BeNil())

	ks.Spec.Autoscaling = nil
	pdb = buildPodDisruptionBudget(ks)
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
	ks := deployTestKeystone()
	ks.Spec.Deployment.Replicas = 3
	unset := buildPodDisruptionBudget(ks)
	g.Expect(unset.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(unset.Spec.MaxUnavailable).To(BeNil())

	ks.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1))}
	set := buildPodDisruptionBudget(ks)
	g.Expect(set.Spec.MaxUnavailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(set.Spec.MinAvailable).To(BeNil())
	g.Expect(set.Spec.Selector).To(Equal(unset.Spec.Selector))

	ks.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(3))}
	blocking := buildPodDisruptionBudget(ks)
	g.Expect(blocking.Spec.MinAvailable).To(HaveValue(Equal(intstr.FromInt32(1))))
	g.Expect(blocking.Spec.MaxUnavailable).To(BeNil())
	g.Expect(blocking.Spec.Selector).To(Equal(unset.Spec.Selector))
}

// TestReconcileDeployment_PDBFallbackLogged pins the only trace of the
// fallback: a budget that allows no eviction at the lower replica bound (only a
// resource admitted without the webhook carries it) logs one line and stores the
// default rule, and an honored budget logs nothing of it and is stored as
// written.
func TestReconcileDeployment_PDBFallbackLogged(t *testing.T) {
	const fallback = deployment.PDBBudgetFallbackMessage
	for _, tc := range []struct {
		name               string
		budget             *commonv1.PodDisruptionBudgetSpec
		wantLogged         bool
		wantMinAvailable   *intstr.IntOrString
		wantMaxUnavailable *intstr.IntOrString
	}{
		{
			name:             "blocking budget",
			budget:           &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(3))},
			wantLogged:       true,
			wantMinAvailable: ptr.To(intstr.FromInt32(1)),
		},
		{
			name:               "honored budget",
			budget:             &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1))},
			wantMaxUnavailable: ptr.To(intstr.FromInt32(1)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ks := deployTestKeystone()
			ks.Spec.Deployment.Replicas = 3
			ks.Spec.PodDisruptionBudget = tc.budget
			r := newDeployTestReconciler(deployTestScheme(), ks)

			var logs []string
			logger := funcr.New(func(prefix, args string) {
				logs = append(logs, prefix+" "+args)
			}, funcr.Options{})
			ctx := log.IntoContext(context.Background(), logger)

			_, err := r.reconcileDeployment(ctx, r.Client, ks, "keystone-config-abc123", "", "", nil)
			g.Expect(err).NotTo(HaveOccurred())

			if tc.wantLogged {
				g.Expect(strings.Join(logs, "\n")).To(ContainSubstring(fallback))
			} else {
				g.Expect(strings.Join(logs, "\n")).NotTo(ContainSubstring(fallback))
			}
			var pdb policyv1.PodDisruptionBudget
			g.Expect(r.Client.Get(ctx, types.NamespacedName{Name: "test-keystone", Namespace: "default"}, &pdb)).To(Succeed())
			g.Expect(pdb.Spec.MinAvailable).To(Equal(tc.wantMinAvailable))
			g.Expect(pdb.Spec.MaxUnavailable).To(Equal(tc.wantMaxUnavailable))
		})
	}
}

// TestKeystoneWorkloads_ImagePullPolicy pins the pull policy of every
// container and init container of every workload the operator renders from
// spec.image (and the federation sidecar from spec.federation.proxyImage): a
// tag without pullPolicy resolves to Always, a digest to IfNotPresent, and an
// explicit pullPolicy wins over both.
func TestKeystoneWorkloads_ImagePullPolicy(t *testing.T) {
	const cm, domains = "keystone-config-abc123", ""
	podSpecs := func(ks *keystonev1alpha1.Keystone, fed *federationProjection) map[string]corev1.PodSpec {
		ks.Spec.TrustFlush = &keystonev1alpha1.TrustFlushSpec{Schedule: "0 * * * *"}
		ks.Spec.PasswordRotation = &keystonev1alpha1.PasswordRotationSpec{Schedule: "0 0 1 * *"}
		cronPod := func(cj *batchv1.CronJob) corev1.PodSpec { return cj.Spec.JobTemplate.Spec.Template.Spec }
		return map[string]corev1.PodSpec{
			"api":                     buildKeystoneDeployment(ks, cm, "", domains, fed).Spec.Template.Spec,
			"db-sync":                 buildDBSyncJob(ks, cm, domains).Spec.Template.Spec,
			"schema-check":            buildSchemaCheckJob(ks, cm, domains).Spec.Template.Spec,
			"db-expand":               buildExpandJob(ks, cm, domains, "2026.1").Spec.Template.Spec,
			"db-migrate":              buildMigrateJob(ks, cm, domains, "2026.1").Spec.Template.Spec,
			"db-contract":             buildContractJob(ks, cm, domains, "2026.1").Spec.Template.Spec,
			"bootstrap":               buildBootstrapJob(ks, cm, domains, "keystone-fernet-keys", "hash").Spec.Template.Spec,
			"policy-validation":       buildPolicyValidationJob(ks, cm, domains).Spec.Template.Spec,
			"fernet-rotate":           cronPod(fernetRotationCronJob(ks, cm, "keystone-scripts", domains)),
			"credential-rotate":       cronPod(credentialRotationCronJob(ks, cm, "keystone-scripts", domains)),
			"trust-flush":             cronPod(trustFlushCronJob(ks, cm, domains)),
			"admin-password-rotation": cronPod(adminPasswordRotationCronJob(ks, "keystone-scripts")),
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
			g := NewGomegaWithT(t)
			ks := brownfieldKeystone()
			tc.mutate(&ks.Spec.Image)
			fed := pinFederationProjection()
			tc.mutate(&fed.ProxyImage)

			specs := podSpecs(ks, fed)
			g.Expect(specs).To(HaveLen(12))
			for name, spec := range specs {
				containers := append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...)
				g.Expect(containers).NotTo(BeEmpty(), name)
				for _, c := range containers {
					g.Expect(c.ImagePullPolicy).To(Equal(tc.want), "%s/%s", name, c.Name)
				}
			}
			g.Expect(specs["api"].Containers).To(HaveLen(2), "keystone and federation-proxy")
			g.Expect(specs["fernet-rotate"].InitContainers).To(BeEmpty())
			g.Expect(specs["credential-rotate"].InitContainers).To(BeEmpty())
		})
	}
}

// TestBuildKeystoneDeployment_FederationProxyPullPolicy pins that the two
// containers of one API pod resolve their policies from their own image
// references: spec.image names IfNotPresent, while the proxy image from
// spec.federation.proxyImage names a latest tag and no policy, so it resolves
// to Always.
func TestBuildKeystoneDeployment_FederationProxyPullPolicy(t *testing.T) {
	g := NewGomegaWithT(t)
	ks := brownfieldKeystone()
	ks.Spec.Image.PullPolicy = corev1.PullIfNotPresent
	ks.Spec.Federation = &keystonev1alpha1.FederationSpec{
		ProxyImage: &commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone-federation-proxy", Tag: "latest"},
	}
	fed := pinFederationProjection()
	fed.ProxyImage = *federationProxyImage(ks)

	containers := buildKeystoneDeployment(ks, "keystone-config-abc123", "", "", fed).Spec.Template.Spec.Containers
	keystoneContainer := findContainerByName(containers, "keystone")
	proxyContainer := findContainerByName(containers, "federation-proxy")
	g.Expect(keystoneContainer).NotTo(BeNil())
	g.Expect(proxyContainer).NotTo(BeNil())
	g.Expect(keystoneContainer.ImagePullPolicy).To(Equal(corev1.PullIfNotPresent))
	g.Expect(proxyContainer.Image).To(Equal("ghcr.io/c5c3/keystone-federation-proxy:latest"))
	g.Expect(proxyContainer.ImagePullPolicy).To(Equal(corev1.PullAlways))
}
