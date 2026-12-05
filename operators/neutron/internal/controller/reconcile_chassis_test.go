// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
	ovnv1alpha1 "github.com/c5c3/cobaltcore/operators/ovn/api/v1alpha1"
)

// agentCentral is the OVNCentral the chassis fixture attaches to, publishing the
// two values the agent cannot start without.
func agentCentral() *ovnv1alpha1.OVNCentral {
	return readyOVNCentral(testOVNCentralName, testNamespace,
		testNorthboundAddress, testSouthboundAddress, "ovn-client")
}

// An agent applied before its OVNChassis polls rather than failing the pass: the
// two objects commonly arrive in one manifest, in whichever order the apply
// walked it.
func TestReconcileChassis_ChassisNotFoundPolls(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validAgent()
	r := newAgentTestReconciler(cr) // no OVNChassis seeded

	chassis, res, err := r.reconcileChassis(context.Background(), cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(chassis).To(Equal(resolvedChassis{}))

	cond := agentCondition(cr, conditionTypeChassisReady)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonChassisNotFound))
	g.Expect(cond.Message).To(ContainSubstring(testOVNChassisName))
}

// A chassis on another cluster is a spec error rather than a wait: the agent
// shares the chassis's nodes and mounts a Secret from its cluster, and both refs
// are immutable, so polling would never repair it.
func TestReconcileChassis_ChassisOnAnotherClusterDoesNotRequeue(t *testing.T) {
	tests := []struct {
		name         string
		agentRef     *commonv1.TargetClusterRefSpec
		chassisRef   *commonv1.TargetClusterRefSpec
		wantMessages []string
	}{
		{
			name:         "the agent is local while the chassis is placed",
			chassisRef:   &commonv1.TargetClusterRefSpec{Name: "edge-1"},
			wantMessages: []string{"target cluster edge-1", "the management cluster"},
		},
		{
			name:         "both are placed, on different clusters",
			agentRef:     &commonv1.TargetClusterRefSpec{Name: "edge-2"},
			chassisRef:   &commonv1.TargetClusterRefSpec{Name: "edge-1"},
			wantMessages: []string{"target cluster edge-1", "target cluster edge-2"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr := validAgent()
			cr.Spec.TargetClusterRef = tc.agentRef
			chassisCR := readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName)
			chassisCR.Spec.TargetClusterRef = tc.chassisRef
			r := newAgentTestReconciler(cr, chassisCR, agentCentral())

			chassis, res, err := r.reconcileChassis(context.Background(), cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue(), "a mismatched pair is not something to poll")
			g.Expect(chassis).To(Equal(resolvedChassis{}))

			cond := agentCondition(cr, conditionTypeChassisReady)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(conditionReasonChassisOnAnotherCluster))
			for _, want := range tc.wantMessages {
				g.Expect(cond.Message).To(ContainSubstring(want))
			}
		})
	}
}

// Two CRs naming the same cluster, and two naming none, both pass the gate: the
// rule is that they agree, not that they are placed.
func TestReconcileChassis_MatchingTargetClustersResolve(t *testing.T) {
	tests := []struct {
		name string
		ref  *commonv1.TargetClusterRefSpec
	}{
		{name: "both keep their children on the management cluster"},
		{name: "both project onto the same target cluster", ref: &commonv1.TargetClusterRefSpec{Name: "edge-1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr := validAgent()
			cr.Spec.TargetClusterRef = tc.ref
			chassisCR := readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName)
			chassisCR.Spec.TargetClusterRef = tc.ref
			central := agentCentral()
			central.Spec.TargetClusterRef = tc.ref
			r := newAgentTestReconciler(cr, chassisCR, central)

			chassis, res, err := r.reconcileChassis(context.Background(), cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(chassis.sbAddress).To(Equal(testSouthboundAddress))
			g.Expect(agentCondition(cr, conditionTypeChassisReady).Reason).To(Equal(conditionReasonChassisResolved))
		})
	}
}

// The central the chassis attaches to is read in the agent's own namespace. It
// may not exist yet, which polls the same way a missing chassis does.
func TestReconcileChassis_CentralNotFoundPolls(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validAgent()
	r := newAgentTestReconciler(cr, readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName))

	chassis, res, err := r.reconcileChassis(context.Background(), cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	g.Expect(chassis).To(Equal(resolvedChassis{}))

	cond := agentCondition(cr, conditionTypeChassisReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonCentralNotFound))
	g.Expect(cond.Message).To(ContainSubstring(testOVNCentralName))
}

// Without the selected Southbound address the agent has nothing to read the
// logical model from, so the pipeline polls, inside one cluster and across a
// cluster boundary alike.
func TestReconcileChassis_CentralNotReadyPolls(t *testing.T) {
	tests := []struct {
		name        string
		central     func() *ovnv1alpha1.OVNCentral
		wantMessage string
	}{
		{
			name: "the Southbound address is not published yet",
			central: func() *ovnv1alpha1.OVNCentral {
				return readyOVNCentral(testOVNCentralName, testNamespace, testNorthboundAddress, "", "ovn-client")
			},
			wantMessage: "Waiting for OVNCentral " + testOVNCentralName + " to publish its Southbound address",
		},
		{
			name: "the Southbound node address is not published yet",
			central: func() *ovnv1alpha1.OVNCentral {
				central := crossClusterAgentCentral()
				central.Status.Southbound.DbAddress = ""
				return central
			},
			wantMessage: "Waiting for OVNCentral " + testOVNCentralName +
				" to publish its Southbound address outside its cluster",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr := validAgent()
			r := newAgentTestReconciler(cr,
				readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName), tc.central())

			chassis, res, err := r.reconcileChassis(context.Background(), cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(chassis).To(Equal(resolvedChassis{}))

			cond := agentCondition(cr, conditionTypeChassisReady)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(conditionReasonCentralNotReady))
			g.Expect(cond.Message).To(Equal(tc.wantMessage))
		})
	}

	// The central's own client Secret name is not what the agent mounts, so a
	// central that has not named it yet holds nothing once the chassis has
	// published the Secret its pods mount.
	t.Run("the central's client Secret is not named yet", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := validAgent()
		central := readyOVNCentral(testOVNCentralName, testNamespace, testNorthboundAddress, testSouthboundAddress, "")
		r := newAgentTestReconciler(cr,
			readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName), central)

		chassis, res, err := r.reconcileChassis(context.Background(), cr)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.IsZero()).To(BeTrue())
		g.Expect(chassis.clientSecretName).To(Equal("ovn-client"))
		g.Expect(agentCondition(cr, conditionTypeChassisReady).Reason).To(Equal(conditionReasonChassisResolved))
	})
}

// testSouthboundNodeAddress is the Southbound address a central publishes on
// node ports, apart from the cluster-IP one so a test can tell which one the
// agent was handed.
const testSouthboundNodeAddress = "ssl:172.18.0.5:30651"

// crossClusterAgentCentral is agentCentral projecting onto home-1 with the
// Southbound database published on node ports, as an agent beside a chassis on
// another cluster needs it.
func crossClusterAgentCentral() *ovnv1alpha1.OVNCentral {
	central := agentCentral()
	central.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "home-1"}
	central.Spec.Southbound.ExternallyReachable = true
	central.Status.Southbound.DbAddress = testSouthboundNodeAddress
	return central
}

// A chassis and its agent on another cluster than their central read the
// Southbound database at the address the central publishes on node ports, and
// mount the copy of the client Secret the chassis publishes, which lives on
// their own cluster.
func TestReconcileChassis_CrossClusterCentralUsesTheNodeAddress(t *testing.T) {
	g := NewGomegaWithT(t)
	edge := &commonv1.TargetClusterRefSpec{Name: "edge-1"}
	cr := validAgent()
	cr.Spec.TargetClusterRef = edge
	chassisCR := readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName)
	chassisCR.Spec.TargetClusterRef = edge
	chassisCR.Status.ClientSecretName = testOVNChassisName + "-ovn-client"
	central := crossClusterAgentCentral()
	central.Spec.TargetClusterRef = nil
	r := newAgentTestReconciler(cr, chassisCR, central)

	chassis, res, err := r.reconcileChassis(context.Background(), cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(chassis.sbAddress).To(Equal(testSouthboundNodeAddress))
	g.Expect(chassis.clientSecretName).To(Equal(testOVNChassisName+"-ovn-client"),
		"the agent mounts the copy on its own cluster, not the central's Secret")

	cond := agentCondition(cr, conditionTypeChassisReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonChassisResolved))
	g.Expect(cond.Message).To(ContainSubstring(testSouthboundNodeAddress))
}

// A central on another cluster that does not publish its Southbound database
// has no address the agent can reach. The fix is an edit to the central, so the
// step names the field and does not poll.
func TestReconcileChassis_CrossClusterCentralNotPublished(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validAgent()
	central := crossClusterAgentCentral()
	central.Spec.Southbound.ExternallyReachable = false
	r := newAgentTestReconciler(cr, readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName), central)

	chassis, res, err := r.reconcileChassis(context.Background(), cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue(), "an edit to the central is what repairs it, not a retry")
	g.Expect(chassis).To(Equal(resolvedChassis{}))

	cond := agentCondition(cr, conditionTypeChassisReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonCentralNotExternallyReachable))
	g.Expect(cond.Message).To(And(
		ContainSubstring("target cluster home-1"),
		ContainSubstring("the management cluster"),
		ContainSubstring("spec.southbound.externallyReachable"),
	))
}

// The agent mounts the Secret the chassis publishes, so a chassis that has not
// published one yet (it has not run its client-Secret step, or an operator older
// than that step reconciles it) holds the agent when nothing can stand in for
// it: across a cluster boundary, where only the chassis's copy is mountable, and
// on a shared cluster whose central has not named its own Secret either.
func TestReconcileChassis_ChassisWithoutAPublishedSecretWaits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		central func() *ovnv1alpha1.OVNCentral
	}{
		{"a central on the chassis's cluster without a client Secret", func() *ovnv1alpha1.OVNCentral {
			central := agentCentral()
			central.Status.ClientSecretName = ""
			return central
		}},
		{"a central on another cluster", crossClusterAgentCentral},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr := validAgent()
			chassisCR := readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName)
			chassisCR.Status.ClientSecretName = ""
			r := newAgentTestReconciler(cr, chassisCR, tc.central())

			chassis, res, err := r.reconcileChassis(context.Background(), cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(chassis).To(Equal(resolvedChassis{}))

			cond := agentCondition(cr, conditionTypeChassisReady)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(conditionReasonChassisNotReady))
			g.Expect(cond.Message).To(Equal("Waiting for OVNChassis " + testOVNChassisName +
				" to publish the client Secret its pods mount"))
		})
	}
}

// On a shared cluster the chassis pods mount the central's own Secret, so the
// central's status.clientSecretName stands in for a chassis that has not
// published the field yet: one an ovn-operator older than the field last
// reconciled, or one held at its central's upgrade gate. Waiting on the chassis
// there would take every agent out of Ready across an operator upgrade.
func TestReconcileChassis_SameClusterFallsBackToTheCentralsSecret(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validAgent()
	chassisCR := readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName)
	chassisCR.Status.ClientSecretName = ""
	central := agentCentral()
	central.Status.ClientSecretName = "central-ovn-client"
	r := newAgentTestReconciler(cr, chassisCR, central)

	chassis, res, err := r.reconcileChassis(context.Background(), cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(chassis.clientSecretName).To(Equal("central-ovn-client"))

	cond := agentCondition(cr, conditionTypeChassisReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonChassisResolved))
}

// A read the API server refuses is not a wait: it fails the pass so the
// workqueue retries with backoff, and the condition has to flip on that pass
// because the aggregate Ready is re-derived at the new observedGeneration.
func TestReconcileChassis_ReadErrorsAreWrapped(t *testing.T) {
	tests := []struct {
		name       string
		refuseKind string
		wantReason string
		wantMsg    string
	}{
		{
			name:       "the OVNChassis read fails",
			refuseKind: "OVNChassis",
			wantReason: conditionReasonChassisReadError,
			wantMsg:    "reading OVNChassis " + testNamespace + "/" + testOVNChassisName,
		},
		{
			name:       "the OVNCentral read fails",
			refuseKind: "OVNCentral",
			wantReason: conditionReasonCentralReadError,
			wantMsg:    "reading OVNCentral " + testNamespace + "/" + testOVNCentralName,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr := validAgent()
			c := neutronFakeClientBuilder(cr,
				readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName), agentCentral()).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey,
						obj client.Object, opts ...client.GetOption,
					) error {
						switch obj.(type) {
						case *ovnv1alpha1.OVNChassis:
							if tc.refuseKind == "OVNChassis" {
								return apierrors.NewServiceUnavailable("cache not started")
							}
						case *ovnv1alpha1.OVNCentral:
							if tc.refuseKind == "OVNCentral" {
								return apierrors.NewServiceUnavailable("cache not started")
							}
						}
						return cl.Get(ctx, key, obj, opts...)
					},
				}).Build()
			r := &NeutronMetadataAgentReconciler{
				Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10),
			}

			chassis, res, err := r.reconcileChassis(context.Background(), cr)

			g.Expect(err).To(MatchError(ContainSubstring(tc.wantMsg)))
			g.Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue(), "the API error must stay unwrappable")
			g.Expect(res.IsZero()).To(BeTrue())
			g.Expect(chassis).To(Equal(resolvedChassis{}))

			cond := agentCondition(cr, conditionTypeChassisReady)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(tc.wantReason))
		})
	}
}

// The node selection is the chassis's, copied verbatim: the agent answers the
// instances on the nodes that chassis programs, and there is no shared label
// constant it could rebuild the selection from.
func TestReconcileChassis_ResolvedCopiesTheNodeSelection(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validAgent()
	chassisCR := readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName)
	r := newAgentTestReconciler(cr, chassisCR, agentCentral())

	chassis, res, err := r.reconcileChassis(context.Background(), cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(chassis.nodeSelector).To(Equal(map[string]string{testChassisNodeLabel: "true"}))
	g.Expect(chassis.tolerations).To(Equal([]corev1.Toleration{{
		Key:      "openstack.c5c3.io/network",
		Operator: corev1.TolerationOpExists,
		Effect:   corev1.TaintEffectNoSchedule,
	}}))
	g.Expect(chassis.sbAddress).To(Equal(testSouthboundAddress))
	g.Expect(chassis.clientSecretName).To(Equal("ovn-client"))

	cond := agentCondition(cr, conditionTypeChassisReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(conditionReasonChassisResolved))

	// The copies are deep: a caller editing what it got back must not reach into
	// the OVNChassis the informer cache holds.
	chassis.nodeSelector["injected"] = "true"
	chassis.tolerations[0].Key = "somewhere-else"
	var stored ovnv1alpha1.OVNChassis
	g.Expect(r.Get(context.Background(), client.ObjectKey{
		Namespace: testNamespace, Name: testOVNChassisName,
	}, &stored)).To(Succeed())
	g.Expect(stored.Spec.NodeSelector).To(Equal(map[string]string{testChassisNodeLabel: "true"}))
	g.Expect(stored.Spec.Tolerations[0].Key).To(Equal("openstack.c5c3.io/network"))
}

// A chassis that tolerates nothing renders no toleration list rather than an
// empty one, which is what a pod spec that tolerates nothing carries.
func TestCopyTolerations_EmptyIsNil(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(copyTolerations(nil)).To(BeNil())
	g.Expect(copyTolerations([]corev1.Toleration{})).To(BeNil())
}

// testNorthboundNodeAddress is the Northbound address a central publishes on
// node ports, apart from the cluster-IP one.
const testNorthboundNodeAddress = "ssl:172.18.0.5:30641"

// bgpAgentChassis is the chassis fixture attached to the fabric with the
// provider network's mapping named, the shape an agent with spec.bgp needs.
func bgpAgentChassis() *ovnv1alpha1.OVNChassis {
	chassis := readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName)
	chassis.Spec.Fabric = &ovnv1alpha1.OVNFabricSpec{ProviderPhysicalNetwork: "physnet1"}
	return chassis
}

// An agent with spec.bgp next to a chassis whose fabric names no provider
// network polls with ChassisNotAttachedToFabric: the extension would find no
// bridge keys on the node and steer nothing.
func TestReconcileChassis_BGPNeedsTheFabricProviderNetwork(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fabric *ovnv1alpha1.OVNFabricSpec
	}{
		{name: "no fabric"},
		{name: "a fabric without providerPhysicalNetwork", fabric: &ovnv1alpha1.OVNFabricSpec{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr := validAgent()
			cr.Spec.BGP = &neutronv1alpha1.NeutronMetadataAgentBGPSpec{}
			chassisCR := readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName)
			chassisCR.Spec.Fabric = tc.fabric
			r := newAgentTestReconciler(cr, chassisCR, agentCentral())

			chassis, res, err := r.reconcileChassis(context.Background(), cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(chassis).To(Equal(resolvedChassis{}))

			cond := agentCondition(cr, conditionTypeChassisReady)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(conditionReasonChassisNotAttachedToFabric))
			g.Expect(cond.Message).To(And(
				ContainSubstring("spec.fabric.providerPhysicalNetwork"),
				ContainSubstring("OVNChassis "+testOVNChassisName),
			))
		})
	}
}

// newNotAttachedBGPAgentReconciler returns a reconciler over an admitted agent
// with spec.bgp, on 2026.2, and a chassis that is on the fabric but names no
// provider network.
func newNotAttachedBGPAgentReconciler() *NeutronMetadataAgentReconciler {
	cr := validAgent()
	cr.Spec.OpenStackRelease = "2026.2"
	cr.Spec.Image.Tag = "2026.2"
	cr.Spec.BGP = &neutronv1alpha1.NeutronMetadataAgentBGPSpec{}
	chassis := bgpAgentChassis()
	chassis.Spec.Fabric.ProviderPhysicalNetwork = ""
	return newAgentTestReconciler(cr, chassis, agentCentral())
}

// A full pass of such an agent stops at the chassis gate and polls. No DaemonSet
// is written, so no pod starts an extension that would find no bridge keys on
// the node.
func TestNeutronMetadataAgentReconcile_NotAttachedWritesNoDaemonSet(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	r := newNotAttachedBGPAgentReconciler()

	res, err := r.Reconcile(ctx, agentRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
	cond := agentCondition(getAgent(t, r.Client), conditionTypeChassisReady)
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonChassisNotAttachedToFabric))
	var daemonSets appsv1.DaemonSetList
	g.Expect(r.List(ctx, &daemonSets)).To(Succeed())
	g.Expect(daemonSets.Items).To(BeEmpty())
}

// Once the chassis names the provider network, the next pass of the same
// reconciler resolves the chassis and writes the DaemonSet running
// neutron-ovn-agent. The operator needs no restart for it.
func TestReconcileChassis_RecoversOnceAttached(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	r := newNotAttachedBGPAgentReconciler()
	_, err := r.Reconcile(ctx, agentRequest)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(agentCondition(getAgent(t, r.Client), conditionTypeChassisReady).Reason).
		To(Equal(conditionReasonChassisNotAttachedToFabric))

	var chassis ovnv1alpha1.OVNChassis
	g.Expect(r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: testOVNChassisName}, &chassis)).
		To(Succeed())
	chassis.Spec.Fabric.ProviderPhysicalNetwork = "physnet1"
	g.Expect(r.Update(ctx, &chassis)).To(Succeed())

	_, err = r.Reconcile(ctx, agentRequest)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(agentCondition(getAgent(t, r.Client), conditionTypeChassisReady).Status).
		To(Equal(metav1.ConditionTrue))
	var ds appsv1.DaemonSet
	g.Expect(r.Get(ctx, agentDaemonSetKey, &ds)).To(Succeed())
	var command []string
	for _, container := range ds.Spec.Template.Spec.Containers {
		if container.Name == metadataAgentComponent {
			command = container.Command
		}
	}
	g.Expect(command).To(Equal([]string{"neutron-ovn-agent", "--config-file", "/etc/neutron/ovn_agent.ini"}))
}

// An agent with spec.bgp resolves the Northbound address the way it resolves
// the Southbound one: the Service address on a shared cluster, the published
// node address across a cluster boundary.
func TestReconcileChassis_BGPResolvesTheNorthboundAddress(t *testing.T) {
	t.Run("same cluster", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := validAgent()
		cr.Spec.BGP = &neutronv1alpha1.NeutronMetadataAgentBGPSpec{}
		r := newAgentTestReconciler(cr, bgpAgentChassis(), agentCentral())

		chassis, res, err := r.reconcileChassis(context.Background(), cr)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.IsZero()).To(BeTrue())
		g.Expect(chassis.nbAddress).To(Equal(testNorthboundAddress))
		g.Expect(chassis.sbAddress).To(Equal(testSouthboundAddress))
		cond := agentCondition(cr, conditionTypeChassisReady)
		g.Expect(cond.Reason).To(Equal(conditionReasonChassisResolved))
		g.Expect(cond.Message).To(ContainSubstring("its Northbound database at " + testNorthboundAddress))
	})

	t.Run("across a cluster boundary", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cr := validAgent()
		cr.Spec.BGP = &neutronv1alpha1.NeutronMetadataAgentBGPSpec{}
		central := crossClusterAgentCentral()
		central.Spec.Northbound.ExternallyReachable = true
		central.Status.Northbound.DbAddress = testNorthboundNodeAddress
		r := newAgentTestReconciler(cr, bgpAgentChassis(), central)

		chassis, res, err := r.reconcileChassis(context.Background(), cr)

		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.IsZero()).To(BeTrue())
		g.Expect(chassis.nbAddress).To(Equal(testNorthboundNodeAddress))
		g.Expect(chassis.sbAddress).To(Equal(testSouthboundNodeAddress))
	})
}

// The two Northbound waits poll: a central on another cluster that does not
// publish its Northbound database names the field, and one that has not
// published the address yet is waited for.
func TestReconcileChassis_BGPNorthboundWaitsPoll(t *testing.T) {
	for _, tc := range []struct {
		name       string
		central    func() *ovnv1alpha1.OVNCentral
		wantReason string
		wantSubs   []string
	}{
		{
			name: "the Northbound database is not published outside its cluster",
			central: func() *ovnv1alpha1.OVNCentral {
				central := crossClusterAgentCentral()
				central.Status.Northbound.DbAddress = testNorthboundNodeAddress
				return central
			},
			wantReason: conditionReasonCentralNotExternallyReachable,
			wantSubs: []string{
				"spec.northbound.externallyReachable", "target cluster home-1", "the management cluster",
			},
		},
		{
			name: "the Northbound address is not published yet",
			central: func() *ovnv1alpha1.OVNCentral {
				central := agentCentral()
				central.Status.Northbound.InternalDbAddress = ""
				return central
			},
			wantReason: conditionReasonCentralNotReady,
			wantSubs:   []string{"Waiting for OVNCentral " + testOVNCentralName + " to publish its Northbound address"},
		},
		{
			name: "the published Northbound node address is not there yet",
			central: func() *ovnv1alpha1.OVNCentral {
				central := crossClusterAgentCentral()
				central.Spec.Northbound.ExternallyReachable = true
				return central
			},
			wantReason: conditionReasonCentralNotReady,
			wantSubs:   []string{"to publish its Northbound address outside its cluster"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cr := validAgent()
			cr.Spec.BGP = &neutronv1alpha1.NeutronMetadataAgentBGPSpec{}
			r := newAgentTestReconciler(cr, bgpAgentChassis(), tc.central())

			chassis, res, err := r.reconcileChassis(context.Background(), cr)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(res.RequeueAfter).To(Equal(commonreconcile.RequeueSecretPolling))
			g.Expect(chassis).To(Equal(resolvedChassis{}))
			cond := agentCondition(cr, conditionTypeChassisReady)
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(tc.wantReason))
			for _, sub := range tc.wantSubs {
				g.Expect(cond.Message).To(ContainSubstring(sub))
			}
		})
	}
}

// Without spec.bgp the step resolves no Northbound address and needs no fabric,
// even when the central publishes one.
func TestReconcileChassis_WithoutBGPResolvesNoNorthboundAddress(t *testing.T) {
	g := NewGomegaWithT(t)
	cr := validAgent()
	r := newAgentTestReconciler(cr, readyOVNChassis(testOVNChassisName, testNamespace, testOVNCentralName), agentCentral())

	chassis, res, err := r.reconcileChassis(context.Background(), cr)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(chassis.nbAddress).To(BeEmpty())
	g.Expect(agentCondition(cr, conditionTypeChassisReady).Message).NotTo(ContainSubstring("Northbound"))
}
