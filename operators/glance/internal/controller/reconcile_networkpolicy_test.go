// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/networkpolicy"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
)

func glanceNetworkPolicySpec() *glancev1alpha1.NetworkPolicySpec {
	return &glancev1alpha1.NetworkPolicySpec{
		Ingress: []glancev1alpha1.NetworkPolicyIngressSource{{
			NamespaceSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": "monitoring"},
			},
		}},
	}
}

func TestReconcileNetworkPolicy_DisabledDeletesAndNotRequired(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	stale := &networkingv1.NetworkPolicy{}
	stale.Name = "test-glance"
	stale.Namespace = "default"
	r := newGlanceTestReconciler(glance, stale)

	res, err := r.reconcileNetworkPolicy(context.Background(), r.Client, glance, backendsProjection{})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	cond := conditions.GetCondition(glance.Status.Conditions, conditionTypeNetworkPolicyReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonNetworkPolicyNotRequired))

	var gone networkingv1.NetworkPolicy
	err = r.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "test-glance"}, &gone)
	g.Expect(err).To(HaveOccurred(), "stale NetworkPolicy must be deleted when disabled")
}

func TestReconcileNetworkPolicy_EmptyIngressFailsClosed(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	glance.Spec.NetworkPolicy = &glancev1alpha1.NetworkPolicySpec{}
	r := newGlanceTestReconciler(glance)

	_, err := r.reconcileNetworkPolicy(context.Background(), r.Client, glance, backendsProjection{})

	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("refusing to create NetworkPolicy that would allow all ingress"))
}

func TestBuildGlanceNetworkPolicy_IngressAndEgressRules(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	glance.Spec.NetworkPolicy = glanceNetworkPolicySpec()

	// Two attached backends' hosts drive the S3 egress; testGlance's cache and
	// database provide the cache/DB egress.
	s3, _ := networkpolicy.HostPortsEgressRule([]string{"https://s3.example.com"})
	np := buildGlanceNetworkPolicy(glance, "glance-system", s3)

	g.Expect(np.Spec.PodSelector.MatchLabels).To(Equal(selectorLabels(glance)))
	// Ingress restricted to the API port from the user source + operator peer.
	g.Expect(np.Spec.Ingress).To(HaveLen(1))
	g.Expect(np.Spec.Ingress[0].Ports).To(HaveLen(1))
	g.Expect(np.Spec.Ingress[0].Ports[0].Port.IntValue()).To(Equal(9292))
	g.Expect(np.Spec.Ingress[0].From).To(HaveLen(2))
	g.Expect(np.Spec.Ingress[0].From[1].NamespaceSelector.MatchLabels).
		To(HaveKeyWithValue("kubernetes.io/metadata.name", "glance-system"))

	// Egress: DNS (53), database (3306), cache (11211), S3 (443).
	g.Expect(np.Spec.Egress).To(HaveLen(4))
	g.Expect(np.Spec.Egress[0].Ports[0].Port.IntValue()).To(Equal(53))
	g.Expect(np.Spec.Egress[1].Ports[0].Port.IntValue()).To(Equal(3306))
	g.Expect(np.Spec.Egress[2].Ports[0].Port.IntValue()).To(Equal(11211))
	g.Expect(np.Spec.Egress[3].Ports[0].Port.IntValue()).To(Equal(443))
}

// The pod selector matches on name and instance only, so both the API pods and
// the purge pods keep inheriting the auto-derived egress rules even though
// their component labels differ. Without the DB and DNS egress, glance-manage
// cannot reach the database and every scheduled purge fails.
func TestBuildGlanceNetworkPolicy_PodSelectorCoversPurgePods(t *testing.T) {
	glance := testGlance()
	glance.Spec.NetworkPolicy = glanceNetworkPolicySpec()

	selector := labels.SelectorFromSet(buildGlanceNetworkPolicy(glance, "", networkingv1.NetworkPolicyEgressRule{}).Spec.PodSelector.MatchLabels)

	cases := []struct {
		name      string
		podLabels map[string]string
	}{
		{"api", buildGlanceDeployment(glance, testArtifacts(), "", "").Spec.Template.Labels},
		{"db-purge", dbPurgeCronJob(glance, dbPurgeConfigMapName).Spec.JobTemplate.Spec.Template.Labels},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)

			g.Expect(selector.Matches(labels.Set(tc.podLabels))).To(BeTrue(),
				"%s pods must stay selected by the NetworkPolicy", tc.name)
		})
	}
}

func TestBuildGlanceNetworkPolicy_OmitsCacheAndS3WhenAbsent(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	glance.Spec.NetworkPolicy = glanceNetworkPolicySpec()
	// No cache configured (bypassed XOR) and no attached backend hosts.
	glance.Spec.Cache = commonv1.CacheSpec{}

	np := buildGlanceNetworkPolicy(glance, "", networkingv1.NetworkPolicyEgressRule{})

	// Only DNS and database egress remain.
	g.Expect(np.Spec.Egress).To(HaveLen(2))
	g.Expect(np.Spec.Egress[0].Ports[0].Port.IntValue()).To(Equal(53))
	g.Expect(np.Spec.Egress[1].Ports[0].Port.IntValue()).To(Equal(3306))
}

func TestBuildGlanceNetworkPolicy_AdditionalEgressAppended(t *testing.T) {
	g := NewGomegaWithT(t)
	glance := testGlance()
	np9999 := intstr.FromInt32(9999)
	tcp := corev1.ProtocolTCP
	glance.Spec.NetworkPolicy = glanceNetworkPolicySpec()
	glance.Spec.NetworkPolicy.AdditionalEgress = []networkingv1.NetworkPolicyEgressRule{{
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &np9999}},
	}}

	s3, _ := networkpolicy.HostPortsEgressRule([]string{"https://s3.example.com"})
	np := buildGlanceNetworkPolicy(glance, "", s3)

	// Auto rules (DNS, DB, cache, S3) then the user-supplied additional rule last.
	last := np.Spec.Egress[len(np.Spec.Egress)-1]
	g.Expect(last.Ports[0].Port.IntValue()).To(Equal(9999))
}

// A stale secondary keeps the mounted port. Once its status becomes current,
// both revisions must work during the rollout, including after a restart.
func TestNetworkPolicyS3PortsAcrossBackendRollout(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := t.Context()
	glance := testGlance()
	glance.Spec.NetworkPolicy = glanceNetworkPolicySpec()
	secondary := credentialReadyBackend("secondary", glance.Name, false)
	secondary.Spec.S3.Host = "https://store.example.test:9000"
	r := newGlanceTestReconciler()
	r.Client = glanceFakeClientBuilder(glance, secondary, credentialReadyBackend("store", glance.Name, true),
		testS3CredentialsSecret("store"), testS3CredentialsSecret("secondary")).
		WithTypeConverters(managedfields.NewDeducedTypeConverter()).Build()
	project := func() backendsProjection {
		_, proj, err := r.reconcileBackends(ctx, r.Client, glance)
		g.Expect(err).NotTo(HaveOccurred())
		return proj
	}
	configure := func(proj backendsProjection) configArtifacts {
		_, art, err := r.reconcileConfig(ctx, r.Client, glance, proj)
		g.Expect(err).NotTo(HaveOccurred())
		return art
	}
	policyPorts := func(proj backendsProjection) []int {
		_, err := r.reconcileNetworkPolicy(ctx, r.Client, glance, proj)
		g.Expect(err).NotTo(HaveOccurred())
		var policy networkingv1.NetworkPolicy
		g.Expect(r.Get(ctx, client.ObjectKeyFromObject(glance), &policy)).To(Succeed())
		var ports []int
		for _, rule := range policy.Spec.Egress {
			for _, port := range rule.Ports {
				ports = append(ports, port.Port.IntValue())
			}
		}
		return ports
	}
	first := project()
	original := configure(first)
	deploy := readyGlanceDeployment(glance, original)
	g.Expect(r.Create(ctx, deploy)).To(Succeed())
	extra := intstr.FromInt32(9999)
	glance.Spec.NetworkPolicy.AdditionalEgress = []networkingv1.NetworkPolicyEgressRule{{Ports: []networkingv1.NetworkPolicyPort{{Port: &extra}}}}
	g.Expect(policyPorts(first)).To(ContainElements(9000, 9999))
	// Upgrade from a policy created before the operator recorded its S3 rule.
	var legacy networkingv1.NetworkPolicy
	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(glance), &legacy)).To(Succeed())
	delete(legacy.Annotations, s3EgressRuleIndexAnnotation)
	g.Expect(r.Update(ctx, &legacy)).To(Succeed())

	g.Expect(r.Get(ctx, client.ObjectKeyFromObject(secondary), secondary)).To(Succeed())
	secondary.Spec.S3.Host = "https://store.example.test:9443"
	secondary.Generation++
	g.Expect(r.Update(ctx, secondary)).To(Succeed())
	pending := project()
	g.Expect(pending.valid).To(BeFalse())
	g.Expect(configure(pending)).To(Equal(original))
	g.Expect(policyPorts(pending)).To(ContainElements(9000, 9443))

	secondary.Status.Conditions[0].ObservedGeneration = secondary.Generation
	g.Expect(r.Status().Update(ctx, secondary)).To(Succeed())
	next := project()
	g.Expect(next.valid).To(BeTrue())
	glance.Spec.NetworkPolicy.AdditionalEgress = nil
	staged := policyPorts(next)
	g.Expect(staged).To(ContainElements(9000, 9443))
	g.Expect(staged).NotTo(ContainElement(9999), "only the S3 rule is carried forward")

	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "old-api", Namespace: glance.Namespace, Labels: deploy.Spec.Template.Labels},
		Spec:       deploy.Spec.Template.Spec,
	}
	deploy.Spec.Template = buildGlanceDeployment(glance, configure(next), "", "").Spec.Template
	deploy.Generation++
	g.Expect(r.Update(ctx, deploy)).To(Succeed())
	// A fresh reconciler has only Kubernetes objects to recover the old port.
	r = &GlanceReconciler{Client: r.Client, Scheme: r.Scheme, Recorder: r.Recorder}
	g.Expect(policyPorts(next)).To(ContainElements(9000, 9443), "the rollout may briefly have no old pod visible")
	g.Expect(r.Create(ctx, oldPod)).To(Succeed())
	lost := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: original.backendsSecretName, Namespace: glance.Namespace}}
	g.Expect(r.Delete(ctx, lost)).To(Succeed())

	// Some clusters omit terminating replicas from Deployment status. A pod
	// may still be draining even after the Deployment reports convergence.
	deploy.Status.ObservedGeneration = deploy.Generation
	g.Expect(r.Status().Update(ctx, deploy)).To(Succeed())
	g.Expect(policyPorts(next)).To(ContainElements(9000, 9443))
	g.Expect(r.Delete(ctx, oldPod)).To(Succeed())
	ports := policyPorts(next)
	g.Expect(ports).To(ContainElement(9443))
	g.Expect(ports).NotTo(ContainElement(9000))
}
