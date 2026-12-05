// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package v1alpha1

import (
	"context"
	"fmt"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	"github.com/c5c3/cobaltcore/operators/neutron/internal/testutil"
)

// --- Helpers ---

// setupEnvTest wraps testutil.SetupNeutronEnvTest with the v1alpha1 scheme
// registration and both webhook setups (Neutron + NeutronMetadataAgent),
// avoiding the import cycle between testutil and this package. The webhook
// manifests envtest installs carry both kinds (failurePolicy=Fail), so both
// handlers must be served or admission of the unserved kind fails.
func setupEnvTest(t testing.TB) (client.Client, context.Context, context.CancelFunc) {
	t.Helper()
	return testutil.SetupNeutronEnvTest(t, AddToScheme, func(mgr ctrl.Manager) error {
		// mgr.GetAPIReader() mirrors production wiring in main.go: webhook
		// admission lookups (PriorityClass existence) read the API server
		// directly, never a stale informer cache.
		if err := (&NeutronWebhook{Client: mgr.GetAPIReader()}).SetupWebhookWithManager(mgr); err != nil {
			return err
		}
		return (&NeutronMetadataAgentWebhook{Client: mgr.GetAPIReader()}).SetupWebhookWithManager(mgr)
	})
}

// setupEnvTestNoWebhook wraps testutil.SetupNeutronEnvTestNoWebhook with the
// v1alpha1 scheme registration. Used by the CRD-only tests so no webhook can
// mask a missing CEL rule or supply a default the CRD schema must supply itself.
func setupEnvTestNoWebhook(t testing.TB) (client.Client, context.Context, context.CancelFunc) {
	t.Helper()
	return testutil.SetupNeutronEnvTestNoWebhook(t, AddToScheme)
}

// newNamespace creates a uniquely named namespace for a test.
func newNamespace(t testing.TB, ctx context.Context, c client.Client, prefix string) string {
	t.Helper()
	g := NewGomegaWithT(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix}}
	g.Expect(c.Create(ctx, ns)).To(Succeed(), "create namespace")
	return ns.Name
}

// integrationNeutron returns validNeutron() stamped with name/namespace for API
// server submission. validNeutron() is a webhook-unit helper whose validators do
// not enforce the CRD required-field markers, so it omits spec.database.database
// and spec.database.secretRef.name; those are filled here so the object clears
// the real CRD schema (both are required even in managed/clusterRef mode).
func integrationNeutron(name, namespace string) *Neutron {
	neutron := validNeutron()
	neutron.Name = name
	neutron.Namespace = namespace
	neutron.Spec.Database.Database = "neutron"
	neutron.Spec.Database.SecretRef = commonv1.SecretRefSpec{Name: "neutron-db"}
	return neutron
}

// integrationAgent returns validNeutronMetadataAgent() stamped with
// name/namespace and pointed at chassisRef, for API server submission.
func integrationAgent(name, namespace, chassisRef string) *NeutronMetadataAgent {
	agent := validNeutronMetadataAgent()
	agent.Name = name
	agent.Namespace = namespace
	agent.Spec.ChassisRef = OVNChassisRef{Name: chassisRef}
	return agent
}

// expectRejected asserts err is the API server's rejection of a schema rule and
// that its message names the rule. Both status reasons are accepted because a
// CEL transition rule surfaces as Invalid while a few schema paths report
// Forbidden, and which one a rule takes is not what these tests pin.
func expectRejected(t testing.TB, err error, wantSubstring string) {
	t.Helper()
	g := NewGomegaWithT(t)

	g.Expect(err).To(HaveOccurred(), "the schema must reject this object")
	g.Expect(apierrors.IsInvalid(err) || apierrors.IsForbidden(err)).To(BeTrue(),
		"expected Invalid or Forbidden status error, got: %v", err)
	g.Expect(err.Error()).To(ContainSubstring(wantSubstring))
}

// --- CRD-level CEL / schema enforcement (no validating webhook installed) ---

// TestIntegration_CRD_CELOnly_RejectsTargetClusterRefChange pins the
// targetClusterRef rename rule on both kinds: re-pointing a live Neutron or a
// live metadata agent at another target cluster is rejected by the CRD CEL rule
// alone, without the validating webhook.
func TestIntegration_CRD_CELOnly_RejectsTargetClusterRefChange(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)

	t.Run("Neutron", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ns := newNamespace(t, ctx, c, "neutron-targetcluster-rename-")

		neutron := integrationNeutron("neutron", ns)
		neutron.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "cluster-a"}
		g.Expect(c.Create(ctx, neutron)).To(Succeed(), "valid Neutron should be accepted")

		got := &Neutron{}
		g.Expect(c.Get(ctx, types.NamespacedName{Name: "neutron", Namespace: ns}, got)).To(Succeed())
		got.Spec.TargetClusterRef.Name = "cluster-b"

		expectRejected(t, c.Update(ctx, got), "targetClusterRef is immutable")
	})

	t.Run("NeutronMetadataAgent", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ns := newNamespace(t, ctx, c, "agent-targetcluster-rename-")

		agent := integrationAgent("agent", ns, "chassis")
		agent.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "cluster-a"}
		g.Expect(c.Create(ctx, agent)).To(Succeed(), "valid NeutronMetadataAgent should be accepted")

		got := &NeutronMetadataAgent{}
		g.Expect(c.Get(ctx, types.NamespacedName{Name: "agent", Namespace: ns}, got)).To(Succeed())
		got.Spec.TargetClusterRef.Name = "cluster-b"

		expectRejected(t, c.Update(ctx, got), "targetClusterRef is immutable")
	})
}

// TestIntegration_CRD_CELOnly_RejectsTargetClusterRefPresenceFlip pins the
// presence rule of both kinds in both directions: a CR created without the ref
// cannot gain one, and a CR created with it cannot drop it. Either edit would
// move the children away from the cluster that already holds them.
func TestIntegration_CRD_CELOnly_RejectsTargetClusterRefPresenceFlip(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)

	t.Run("Neutron", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ns := newNamespace(t, ctx, c, "neutron-targetcluster-flip-")

		local := integrationNeutron("neutron-local", ns)
		g.Expect(c.Create(ctx, local)).To(Succeed(), "Neutron without targetClusterRef should be accepted")

		got := &Neutron{}
		g.Expect(c.Get(ctx, types.NamespacedName{Name: "neutron-local", Namespace: ns}, got)).To(Succeed())
		got.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "cluster-a"}
		expectRejected(t, c.Update(ctx, got), "targetClusterRef is immutable")

		remote := integrationNeutron("neutron-remote", ns)
		remote.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "cluster-a"}
		g.Expect(c.Create(ctx, remote)).To(Succeed(), "Neutron with targetClusterRef should be accepted")

		got = &Neutron{}
		g.Expect(c.Get(ctx, types.NamespacedName{Name: "neutron-remote", Namespace: ns}, got)).To(Succeed())
		got.Spec.TargetClusterRef = nil
		expectRejected(t, c.Update(ctx, got), "targetClusterRef is immutable")
	})

	t.Run("NeutronMetadataAgent", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ns := newNamespace(t, ctx, c, "agent-targetcluster-flip-")

		local := integrationAgent("agent-local", ns, "chassis")
		g.Expect(c.Create(ctx, local)).To(Succeed(), "agent without targetClusterRef should be accepted")

		got := &NeutronMetadataAgent{}
		g.Expect(c.Get(ctx, types.NamespacedName{Name: "agent-local", Namespace: ns}, got)).To(Succeed())
		got.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "cluster-a"}
		expectRejected(t, c.Update(ctx, got), "targetClusterRef is immutable")

		remote := integrationAgent("agent-remote", ns, "chassis")
		remote.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "cluster-a"}
		g.Expect(c.Create(ctx, remote)).To(Succeed(), "agent with targetClusterRef should be accepted")

		got = &NeutronMetadataAgent{}
		g.Expect(c.Get(ctx, types.NamespacedName{Name: "agent-remote", Namespace: ns}, got)).To(Succeed())
		got.Spec.TargetClusterRef = nil
		expectRejected(t, c.Update(ctx, got), "targetClusterRef is immutable")
	})
}

// TestIntegration_CRD_CELOnly_RejectsChassisRefChange pins the chassisRef rule:
// an agent re-pointed at another chassis lands on another set of nodes, whose
// local OVS databases carry none of the ports it was answering for.
func TestIntegration_CRD_CELOnly_RejectsChassisRefChange(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)
	ns := newNamespace(t, ctx, c, "chassisref-immutable-")

	agent := integrationAgent("agent", ns, "chassis-a")
	g.Expect(c.Create(ctx, agent)).To(Succeed(), "valid NeutronMetadataAgent should be accepted")

	got := &NeutronMetadataAgent{}
	g.Expect(c.Get(ctx, types.NamespacedName{Name: "agent", Namespace: ns}, got)).To(Succeed())
	got.Spec.ChassisRef.Name = "chassis-b"

	expectRejected(t, c.Update(ctx, got), "chassisRef is immutable")
}

// TestIntegration_CRD_CELOnly_RejectsMessagingXOR pins the shared
// commonv1.MessagingSpec union rule on both kinds. Neutron embeds the block
// required, the agent as an optional pointer, and the rule rides along with the
// type in both cases: naming a managed cluster and a brownfield Secret at once,
// or neither of them, leaves the transport URL underdetermined.
func TestIntegration_CRD_CELOnly_RejectsMessagingXOR(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)
	const wantSub = "exactly one of clusterRef or secretRef must be set"

	t.Run("Neutron", func(t *testing.T) {
		ns := newNamespace(t, ctx, c, "neutron-messaging-xor-")

		both := integrationNeutron("neutron-both", ns)
		both.Spec.Messaging.SecretRef = &commonv1.SecretRefSpec{Name: "neutron-transport-url"}
		expectRejected(t, c.Create(ctx, both), wantSub)

		neither := integrationNeutron("neutron-neither", ns)
		neither.Spec.Messaging = commonv1.MessagingSpec{}
		expectRejected(t, c.Create(ctx, neither), wantSub)
	})

	t.Run("NeutronMetadataAgent", func(t *testing.T) {
		ns := newNamespace(t, ctx, c, "agent-messaging-xor-")

		both := integrationAgent("agent-both", ns, "chassis")
		both.Spec.Messaging = &commonv1.MessagingSpec{
			ClusterRef: &corev1.LocalObjectReference{Name: "rabbitmq"},
			SecretRef:  &commonv1.SecretRefSpec{Name: "neutron-transport-url"},
		}
		expectRejected(t, c.Create(ctx, both), wantSub)

		neither := integrationAgent("agent-neither", ns, "chassis")
		neither.Spec.Messaging = &commonv1.MessagingSpec{}
		expectRejected(t, c.Create(ctx, neither), wantSub)
	})
}

// TestIntegration_CRD_CELOnly_RejectsCABundleWithoutHTTPS pins the CEL rule on
// NovaMetadataSpec: the agent verifies the Nova metadata API's certificate only
// over TLS, so a CA bundle beside a plain-http protocol, or beside no protocol
// at all, would be mounted and never read.
func TestIntegration_CRD_CELOnly_RejectsCABundleWithoutHTTPS(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)
	ns := newNamespace(t, ctx, c, "agent-cabundle-https-")
	const wantSub = "caBundleSecretRef requires protocol https"

	plain := integrationAgent("agent-http", ns, "chassis")
	plain.Spec.NovaMetadata = &NovaMetadataSpec{
		Protocol:          "http",
		CABundleSecretRef: &commonv1.SecretRefSpec{Name: "nova-metadata-ca"},
	}
	expectRejected(t, c.Create(ctx, plain), wantSub)

	unset := integrationAgent("agent-unset", ns, "chassis")
	unset.Spec.NovaMetadata = &NovaMetadataSpec{
		CABundleSecretRef: &commonv1.SecretRefSpec{Name: "nova-metadata-ca"},
	}
	expectRejected(t, c.Create(ctx, unset), wantSub)

	tls := integrationAgent("agent-https", ns, "chassis")
	tls.Spec.NovaMetadata = &NovaMetadataSpec{
		Protocol:          "https",
		CABundleSecretRef: &commonv1.SecretRefSpec{Name: "nova-metadata-ca"},
	}
	g.Expect(c.Create(ctx, tls)).To(Succeed(), "an https agent with a CA bundle should be accepted")
}

// TestIntegration_CRD_NestedDefaultsMaterialized proves the API server fills the
// nested schema defaults of the Neutron kind without a mutating webhook. Each
// value below sits under an object the CR carries but leaves empty, so it only
// materializes when the leaf marker is in place: drop one and the operator would
// read a zero replica count off a CR that looks complete, or run the OVN sync in
// a mode it never resolves.
func TestIntegration_CRD_NestedDefaultsMaterialized(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTestNoWebhook(t)
	ns := newNamespace(t, ctx, c, "neutron-defaults-")

	neutron := integrationNeutron("neutron", ns)
	neutron.Spec.Deployment = DeploymentSpec{}
	neutron.Spec.Workers = WorkersSpec{}
	neutron.Spec.OVNDBSync = &OVNDBSyncSpec{}
	neutron.Spec.BGP = &NeutronBGPSpec{}
	g.Expect(c.Create(ctx, neutron)).To(Succeed(), "a Neutron with empty nested blocks should be accepted")

	got := &Neutron{}
	g.Expect(c.Get(ctx, types.NamespacedName{Name: "neutron", Namespace: ns}, got)).To(Succeed())

	g.Expect(got.Spec.Deployment.Replicas).To(BeEquivalentTo(3), "deployment.replicas")
	g.Expect(got.Spec.Workers.Deployment.Replicas).To(BeEquivalentTo(3), "workers.deployment.replicas")
	g.Expect(got.Spec.OVNDBSync.SyncMode).To(Equal(DefaultOVNDBSyncMode), "ovnDBSync.syncMode")
	g.Expect(got.Spec.BGP.MainRouterVRFID).To(HaveValue(Equal(DefaultMainRouterVRFID)), "bgp.mainRouterVRFID")
	g.Expect(got.Spec.BGP.ChassisRouterVRFID).To(HaveValue(Equal(DefaultChassisRouterVRFID)), "bgp.chassisRouterVRFID")
}

// --- Webhook round-trip (both webhooks installed) ---

// TestIntegration_WebhookDefaults proves the mutating webhooks fill, through the
// real admission chain, the values no CRD default can supply: the Neutron
// service-user identity, the OVN namespace that has to be read off the CR's own
// metadata, and the agent's Nova metadata port.
func TestIntegration_WebhookDefaults(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)

	c, ctx, _ := setupEnvTest(t)

	t.Run("Neutron", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ns := newNamespace(t, ctx, c, "neutron-webhook-defaults-")

		neutron := integrationNeutron("neutron", ns)
		// Minimal service-user block: only the password Secret name. The OVN
		// reference names no namespace, so the webhook has to read it off the CR.
		neutron.Spec.ServiceUser = ServiceUserSpec{SecretRef: commonv1.SecretRefSpec{Name: "neutron-service-password"}}
		neutron.Spec.OVN.CentralRef.Namespace = ""

		g.Expect(c.Create(ctx, neutron)).To(Succeed(), "minimal Neutron should be accepted after defaults")

		got := &Neutron{}
		g.Expect(c.Get(ctx, types.NamespacedName{Name: "neutron", Namespace: ns}, got)).To(Succeed())
		g.Expect(got.Spec.ServiceUser.Username).To(Equal("neutron"))
		g.Expect(got.Spec.ServiceUser.ProjectName).To(Equal("service"))
		g.Expect(got.Spec.ServiceUser.UserDomainName).To(Equal("Default"))
		g.Expect(got.Spec.ServiceUser.ProjectDomainName).To(Equal("Default"))
		g.Expect(got.Spec.ServiceUser.SecretRef.Key).To(Equal("password"))
		g.Expect(got.Spec.OVN.CentralRef.Namespace).To(Equal(ns))
	})

	// An explicit 0 is not an unset id: neither the schema default nor the
	// defaulting webhook replaces it, so the schema's Minimum rejects it after
	// the webhook ran instead of the object being stored with the default.
	t.Run("Neutron spec.bgp explicit 0", func(t *testing.T) {
		ns := newNamespace(t, ctx, c, "neutron-webhook-bgp-zero-")

		neutron := integrationNeutron("neutron", ns)
		neutron.Spec.OpenStackRelease = "2026.2"
		neutron.Spec.Image.Tag = "2026.2"
		neutron.Spec.MTU = &NeutronMTUSpec{PhysicalNetwork: ptr.To[int32](1460), NodeNetwork: ptr.To[int32](1500)}
		neutron.Spec.BGP = &NeutronBGPSpec{MainRouterVRFID: ptr.To[int64](0)}

		expectRejected(t, c.Create(ctx, neutron), "spec.bgp.mainRouterVRFID in body should be greater than or equal to 1")
	})

	t.Run("NeutronMetadataAgent", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ns := newNamespace(t, ctx, c, "agent-webhook-defaults-")

		agent := integrationAgent("agent", ns, "chassis")
		agent.Spec.NovaMetadata = &NovaMetadataSpec{
			Host:            "nova-metadata.openstack.svc.cluster.local",
			SharedSecretRef: &commonv1.SecretRefSpec{Name: "metadata-proxy-secret"},
		}

		g.Expect(c.Create(ctx, agent)).To(Succeed(), "agent without a port should be accepted after defaults")

		got := &NeutronMetadataAgent{}
		g.Expect(c.Get(ctx, types.NamespacedName{Name: "agent", Namespace: ns}, got)).To(Succeed())
		g.Expect(got.Spec.NovaMetadata.Port).To(Equal(DefaultNovaMetadataPort))
		g.Expect(got.Spec.NovaMetadata.SharedSecretRef.Key).To(Equal("shared_secret"))
		g.Expect(got.Spec.Logging).NotTo(BeNil())
		g.Expect(got.Spec.Logging.Level).To(Equal("INFO"))
	})
}

// TestIntegration_WebhookFinalizerRemovalAfterPriorityClassDeleted sends the
// finalizer removal through the real admission chain. The defaulting webhook
// runs on it before the validating one, so the deletion bypass holds only while
// the defaulter leaves a spec it already filled unchanged. The PriorityClass the
// CR names is deleted first: a validated removal would be rejected and hold the
// CR in Terminating.
func TestIntegration_WebhookFinalizerRemovalAfterPriorityClassDeleted(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	g := NewGomegaWithT(t)

	c, ctx, _ := setupEnvTest(t)
	ns := newNamespace(t, ctx, c, "neutron-finalizer-")

	pc := &schedulingv1.PriorityClass{ObjectMeta: metav1.ObjectMeta{Name: "neutron-finalizer-pc"}, Value: 1000}
	g.Expect(c.Create(ctx, pc)).To(Succeed())

	neutron := integrationNeutron("neutron", ns)
	neutron.Finalizers = []string{"neutron.openstack.c5c3.io/finalizer"}
	neutron.Spec.Deployment.PriorityClassName = ptr.To(pc.Name)
	g.Expect(c.Create(ctx, neutron)).To(Succeed(), "a Neutron naming an existing PriorityClass should be accepted")

	g.Expect(c.Delete(ctx, pc)).To(Succeed())
	g.Expect(c.Delete(ctx, neutron)).To(Succeed())

	key := client.ObjectKeyFromObject(neutron)
	got := &Neutron{}
	g.Expect(c.Get(ctx, key, got)).To(Succeed())
	g.Expect(got.DeletionTimestamp).NotTo(BeNil(), "the finalizer must hold the CR in Terminating")
	got.Finalizers = nil
	g.Expect(c.Update(ctx, got)).To(Succeed(),
		"the finalizer removal must clear the defaulting and the validating webhook")

	g.Eventually(func() bool {
		return apierrors.IsNotFound(c.Get(ctx, key, &Neutron{}))
	}).Should(BeTrue(), "the CR must be gone once its finalizer is removed")
}

// TestIntegration_CRD_CELOnly_VerticalAutoscaling pins the CEL rules of
// verticalAutoscaling on the Neutron CRD against an envtest API server
// with NO validating webhook installed, so the webhook twins cannot mask a
// missing rule.
func TestIntegration_CRD_CELOnly_VerticalAutoscaling(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	for _, tc := range []struct {
		name    string
		mutate  func(o *Neutron)
		wantSub string
	}{
		{
			name: "foreign-resource",
			mutate: func(o *Neutron) {
				o.Spec.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{
					UpdateMode: "Off",
					MinAllowed: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
				}
			},
			wantSub: "minAllowed may only name cpu and memory",
		},
		{
			name: "beside-autoscaling",
			mutate: func(o *Neutron) {
				cpu := int32(80)
				o.Spec.Autoscaling = &AutoscalingSpec{MaxReplicas: 5, TargetCPUUtilization: &cpu}
				o.Spec.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{UpdateMode: "Off"}
			},
			wantSub: "spec.deployment.verticalAutoscaling cannot be set while spec.autoscaling scales the same Deployment",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ns := newNamespace(t, ctx, c, "celonly-vpa-")
			o := integrationNeutron("vpa-"+tc.name, ns)
			tc.mutate(o)

			err := c.Create(ctx, o)
			g.Expect(err).To(HaveOccurred())
			g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), fmt.Sprintf("expected Invalid status error, got: %v", err))
			g.Expect(err.Error()).To(ContainSubstring(tc.wantSub))
		})
	}
}

// TestIntegration_CRD_CELOnly_PodDisruptionBudget pins the CEL rule of
// spec.podDisruptionBudget on the Neutron CRD against an envtest API server
// with NO validating webhook installed: the block sets exactly one of
// minAvailable or maxUnavailable.
func TestIntegration_CRD_CELOnly_PodDisruptionBudget(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	one := intstr.FromInt32(1)
	for _, tc := range []struct {
		name    string
		budget  *commonv1.PodDisruptionBudgetSpec
		wantSub string // empty: the object must be admitted
	}{
		{
			name:    "both-set",
			budget:  &commonv1.PodDisruptionBudgetSpec{MinAvailable: &one, MaxUnavailable: &one},
			wantSub: "exactly one of minAvailable or maxUnavailable must be set",
		},
		{
			name:    "neither",
			budget:  &commonv1.PodDisruptionBudgetSpec{},
			wantSub: "exactly one of minAvailable or maxUnavailable must be set",
		},
		{name: "max-unavailable", budget: &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: &one}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ns := newNamespace(t, ctx, c, "celonly-pdb-")
			o := integrationNeutron("pdb-"+tc.name, ns)
			o.Spec.PodDisruptionBudget = tc.budget

			err := c.Create(ctx, o)
			if tc.wantSub == "" {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			g.Expect(err).To(HaveOccurred())
			g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), fmt.Sprintf("expected Invalid status error, got: %v", err))
			g.Expect(err.Error()).To(ContainSubstring("spec.podDisruptionBudget"))
			g.Expect(err.Error()).To(ContainSubstring(tc.wantSub))
		})
	}
}

// TestIntegration_CRD_SchemaOnly_RejectsBGPAndMTUBounds pins the Minimum and
// Maximum markers of both spec.mtu fields and both spec.bgp VRF ids against an
// API server with no webhook: neither block has a webhook twin of its bounds,
// so the schema is their only gate. The boundary values are admitted.
func TestIntegration_CRD_SchemaOnly_RejectsBGPAndMTUBounds(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	for _, tc := range []struct {
		name    string
		bgp     NeutronBGPSpec
		wantSub string // empty: the object must be admitted
	}{
		{
			name: "main-0", bgp: NeutronBGPSpec{MainRouterVRFID: ptr.To[int64](0)},
			wantSub: "spec.bgp.mainRouterVRFID: Invalid value: 0: spec.bgp.mainRouterVRFID in body should be greater than or equal to 1",
		},
		{
			name: "chassis-4294967296", bgp: NeutronBGPSpec{ChassisRouterVRFID: ptr.To[int64](4294967296)},
			wantSub: "spec.bgp.chassisRouterVRFID in body should be less than or equal to 4294967295",
		},
		{name: "boundaries", bgp: NeutronBGPSpec{MainRouterVRFID: ptr.To[int64](4294967295), ChassisRouterVRFID: ptr.To[int64](1)}},
	} {
		t.Run("bgp-"+tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ns := newNamespace(t, ctx, c, "schemaonly-bgp-")
			o := integrationNeutron("bgp-"+tc.name, ns)
			o.Spec.BGP = &tc.bgp

			err := c.Create(ctx, o)
			if tc.wantSub == "" {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			expectRejected(t, err, tc.wantSub)
		})
	}

	for _, tc := range []struct {
		name    string
		mtu     NeutronMTUSpec
		wantSub string // empty: the object must be admitted
	}{
		{
			name: "physical-67", mtu: NeutronMTUSpec{PhysicalNetwork: ptr.To[int32](67)},
			wantSub: "spec.mtu.physicalNetwork: Invalid value: 67: spec.mtu.physicalNetwork in body should be greater than or equal to 68",
		},
		{
			name: "node-65536", mtu: NeutronMTUSpec{NodeNetwork: ptr.To[int32](65536)},
			wantSub: "spec.mtu.nodeNetwork in body should be less than or equal to 65535",
		},
		{
			name: "node-67", mtu: NeutronMTUSpec{NodeNetwork: ptr.To[int32](67)},
			wantSub: "spec.mtu.nodeNetwork in body should be greater than or equal to 68",
		},
		{name: "boundaries", mtu: NeutronMTUSpec{PhysicalNetwork: ptr.To[int32](68), NodeNetwork: ptr.To[int32](65535)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ns := newNamespace(t, ctx, c, "schemaonly-mtu-")
			o := integrationNeutron("mtu-"+tc.name, ns)
			o.Spec.MTU = &tc.mtu

			err := c.Create(ctx, o)
			if tc.wantSub == "" {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			expectRejected(t, err, tc.wantSub)
		})
	}
}

// TestIntegration_CRD_CELOnly_NeutronMetadataAgentVerticalAutoscaling pins the CEL rules of
// verticalAutoscaling on the NeutronMetadataAgent CRD against an envtest API server
// with NO validating webhook installed, so the webhook twins cannot mask a
// missing rule.
func TestIntegration_CRD_CELOnly_NeutronMetadataAgentVerticalAutoscaling(t *testing.T) {
	testutil.SkipIfEnvTestUnavailable(t)
	c, ctx, _ := setupEnvTestNoWebhook(t)

	for _, tc := range []struct {
		name    string
		mutate  func(o *NeutronMetadataAgent)
		wantSub string
	}{
		{
			name: "foreign-resource",
			mutate: func(o *NeutronMetadataAgent) {
				o.Spec.VerticalAutoscaling = &VerticalAutoscalingSpec{
					UpdateMode: "Off",
					MinAllowed: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
				}
			},
			wantSub: "minAllowed may only name cpu and memory",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			ns := newNamespace(t, ctx, c, "celonly-vpa-")
			o := newCELOnlyAgent("vpa-"+tc.name, ns)
			tc.mutate(o)

			err := c.Create(ctx, o)
			g.Expect(err).To(HaveOccurred())
			g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), fmt.Sprintf("expected Invalid status error, got: %v", err))
			g.Expect(err.Error()).To(ContainSubstring(tc.wantSub))
		})
	}
}

// newCELOnlyAgent is integrationAgent against a chassis name no test creates:
// the CEL rules answer before any reference is resolved.
func newCELOnlyAgent(name, namespace string) *NeutronMetadataAgent {
	return integrationAgent(name, namespace, "chassis")
}
