// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package networkpolicy

import (
	"context"
	"testing"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

func npScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("corev1: %v", err)
	}
	if err := networkingv1.AddToScheme(s); err != nil {
		t.Fatalf("networkingv1: %v", err)
	}
	return s
}

func npOwner() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: "ns", UID: "u"}}
}

func desiredPolicy() *networkingv1.NetworkPolicy {
	tcp := corev1.ProtocolTCP
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"},
		Spec: networkingv1.NetworkPolicySpec{
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From:  IngressPeers(IngressPeersParams{OperatorNamespace: "op"}),
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp}},
			}},
		},
	}
}

func TestCacheEgressPorts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		clusterRef bool
		servers    []string
		want       []int32
	}{
		{name: "no cache", want: nil},
		{name: "managed", clusterRef: true, want: []int32{11211}},
		{name: "brownfield bare host defaults", servers: []string{"mc"}, want: []int32{11211}},
		{name: "brownfield explicit", servers: []string{"mc:11212"}, want: []int32{11212}},
		{name: "brownfield deduped", servers: []string{"a:11211", "b:11212", "c:11211"}, want: []int32{11211, 11212}},
		{name: "brownfield ipv6", servers: []string{"[::1]:11213"}, want: []int32{11213}},
		{name: "brownfield malformed defaults", servers: []string{"mc:notaport"}, want: []int32{11211}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			cache := commonv1.CacheSpec{Servers: tc.servers}
			if tc.clusterRef {
				cache.ClusterRef = &corev1.LocalObjectReference{Name: "mc"}
			}
			g.Expect(CacheEgressPorts(cache)).To(gomega.Equal(tc.want))
		})
	}
}

func TestDNSEgressRule(t *testing.T) {
	g := gomega.NewWithT(t)
	rule := DNSEgressRule()
	g.Expect(rule.Ports).To(gomega.HaveLen(2))
	g.Expect(*rule.Ports[0].Protocol).To(gomega.Equal(corev1.ProtocolUDP))
	g.Expect(rule.Ports[0].Port.IntValue()).To(gomega.Equal(53))
	g.Expect(*rule.Ports[1].Protocol).To(gomega.Equal(corev1.ProtocolTCP))
	g.Expect(rule.Ports[1].Port.IntValue()).To(gomega.Equal(53))
}

func TestDatabaseEgressRule(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(DatabaseEgressRule(commonv1.DatabaseSpec{}).Ports[0].Port.IntValue()).To(gomega.Equal(3306))
	g.Expect(DatabaseEgressRule(commonv1.DatabaseSpec{Port: 13306}).Ports[0].Port.IntValue()).To(gomega.Equal(13306))
}

func TestKeystoneEgressRule(t *testing.T) {
	g := gomega.NewWithT(t)
	rule := KeystoneEgressRule("http://keystone.default.svc:5000/v3")
	g.Expect(rule.To).To(gomega.BeEmpty())
	g.Expect(rule.Ports).To(gomega.HaveLen(1))
	g.Expect(*rule.Ports[0].Protocol).To(gomega.Equal(corev1.ProtocolTCP))
	g.Expect(rule.Ports[0].Port.IntValue()).To(gomega.Equal(5000))
	g.Expect(KeystoneEgressRule("https://keystone.example.com/v3").Ports[0].Port.IntValue()).To(gomega.Equal(443))
}

func TestCacheEgressRule(t *testing.T) {
	g := gomega.NewWithT(t)
	_, ok := CacheEgressRule(commonv1.CacheSpec{})
	g.Expect(ok).To(gomega.BeFalse())
	rule, ok := CacheEgressRule(commonv1.CacheSpec{ClusterRef: &corev1.LocalObjectReference{Name: "mc"}})
	g.Expect(ok).To(gomega.BeTrue())
	g.Expect(rule.Ports[0].Port.IntValue()).To(gomega.Equal(11211))
}

func TestHostPortsEgressRule(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hostURLs []string
		wantOK   bool
		want     []int32
	}{
		{name: "empty input", wantOK: false},
		{name: "explicit port", hostURLs: []string{"https://host:3900"}, wantOK: true, want: []int32{3900}},
		{name: "https default", hostURLs: []string{"https://host"}, wantOK: true, want: []int32{443}},
		{name: "http default", hostURLs: []string{"http://host"}, wantOK: true, want: []int32{80}},
		{name: "deduped same port", hostURLs: []string{"https://a", "https://b"}, wantOK: true, want: []int32{443}},
		{name: "sorted ascending", hostURLs: []string{"https://a:9000", "http://b", "https://c:3900"}, wantOK: true, want: []int32{80, 3900, 9000}},
		{name: "all garbage", hostURLs: []string{"://nope", "not a url at all", "https://host:0"}, wantOK: false},
		{name: "out of range port skipped", hostURLs: []string{"https://host:99999"}, wantOK: false},
		{name: "mixed valid and invalid", hostURLs: []string{"https://host:3900", "://nope"}, wantOK: true, want: []int32{3900}},
		{
			name:     "mixed schemes deduped and sorted",
			hostURLs: []string{"https://a:8200", "http://b", "https://c:8200", "https://d"},
			wantOK:   true,
			want:     []int32{80, 443, 8200},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			rule, ok := HostPortsEgressRule(tc.hostURLs)
			g.Expect(ok).To(gomega.Equal(tc.wantOK))
			if !tc.wantOK {
				g.Expect(rule).To(gomega.Equal(networkingv1.NetworkPolicyEgressRule{}))
				return
			}
			g.Expect(rule.To).To(gomega.BeEmpty())
			got := make([]int32, 0, len(rule.Ports))
			for _, p := range rule.Ports {
				g.Expect(*p.Protocol).To(gomega.Equal(corev1.ProtocolTCP))
				got = append(got, p.Port.IntVal)
			}
			g.Expect(got).To(gomega.Equal(tc.want))
		})
	}
}

func TestEndpointPort(t *testing.T) {
	for _, tc := range []struct {
		name     string
		endpoint string
		want     int32
	}{
		{name: "explicit port", endpoint: "http://keystone.default.svc:5000/v3", want: 5000},
		{name: "http default", endpoint: "http://keystone.example.com/v3", want: 80},
		{name: "https default", endpoint: "https://keystone.example.com/v3", want: 443},
		{name: "unparseable falls back closed", endpoint: "http://[::bad", want: 443},
		{name: "no scheme falls back closed", endpoint: "://nonsense", want: 443},
		{name: "out-of-range port falls back to scheme default", endpoint: "http://keystone:99999/v3", want: 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(EndpointPort(tc.endpoint)).To(gomega.Equal(tc.want))
		})
	}
}

func TestIngressPeers_Order(t *testing.T) {
	g := gomega.NewWithT(t)
	src := commonv1.NetworkPolicyIngressSource{
		NamespaceSelector: metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}},
	}
	peers := IngressPeers(IngressPeersParams{
		Sources:           []commonv1.NetworkPolicyIngressSource{src},
		GatewayNamespace:  "gw-ns",
		OperatorNamespace: "op-ns",
	})
	g.Expect(peers).To(gomega.HaveLen(3))
	g.Expect(peers[0].NamespaceSelector.MatchLabels).To(gomega.HaveKeyWithValue("team", "a"))
	g.Expect(peers[1].NamespaceSelector.MatchLabels).To(gomega.HaveKeyWithValue("kubernetes.io/metadata.name", "gw-ns"))
	g.Expect(peers[2].NamespaceSelector.MatchLabels).To(gomega.HaveKeyWithValue("kubernetes.io/metadata.name", "op-ns"))
}

func TestIngressPeers_OmitsEmptyNamespaces(t *testing.T) {
	g := gomega.NewWithT(t)
	peers := IngressPeers(IngressPeersParams{})
	g.Expect(peers).To(gomega.BeEmpty())
}

func TestReconcile_DeletesWhenNotConfigured(t *testing.T) {
	g := gomega.NewWithT(t)
	s := npScheme(t)
	existing := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"}}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(existing).Build()
	var conds []metav1.Condition

	res, err := Reconcile(context.Background(), c, s, npOwner(), FlowParams{
		Configured: false, Name: "svc", Namespace: "ns",
		Conditions: &conds, Generation: 1, ConditionType: "NetworkPolicyReady",
	})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(res.IsZero()).To(gomega.BeTrue())
	err = c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "svc"}, &networkingv1.NetworkPolicy{})
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(conditions.GetCondition(conds, "NetworkPolicyReady").Reason).To(gomega.Equal(ReasonNetworkPolicyNotRequired))
}

func TestReconcile_FailsClosedOnEmptyIngress(t *testing.T) {
	g := gomega.NewWithT(t)
	s := npScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).Build()
	var conds []metav1.Condition

	_, err := Reconcile(context.Background(), c, s, npOwner(), FlowParams{
		Configured: true, IngressSourceCount: 0, Name: "svc", Namespace: "ns",
		Conditions: &conds, Generation: 1, ConditionType: "NetworkPolicyReady",
	})
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("must not be empty")))
	// No condition is written on the fail-closed path.
	g.Expect(conds).To(gomega.BeEmpty())
}

func TestReconcile_EnsuresWhenConfigured(t *testing.T) {
	g := gomega.NewWithT(t)
	s := npScheme(t)
	// The fake client's default typed converter cannot apply a NetworkPolicy
	// ("expected objects with types from the same schema"); the deduced
	// converter applies it uniformly. Real SSA is exercised by the envtest suite.
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(npOwner()).
		WithTypeConverters(managedfields.NewDeducedTypeConverter()).Build()
	var conds []metav1.Condition
	// An egress port without a protocol is applied as the TCP the API server
	// stores, and the CR's additionalEgress it comes from is left unwritten.
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	additional := []networkingv1.NetworkPolicyEgressRule{{Ports: []networkingv1.NetworkPolicyPort{{}, {Protocol: &udp}}}}
	desired := desiredPolicy()
	desired.Spec.Egress = additional

	res, err := Reconcile(context.Background(), c, s, npOwner(), FlowParams{
		Configured: true, IngressSourceCount: 1, Desired: desired,
		Name: "svc", Namespace: "ns",
		Conditions: &conds, Generation: 1, ConditionType: "NetworkPolicyReady",
	})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(res.IsZero()).To(gomega.BeTrue())
	fetched := &networkingv1.NetworkPolicy{}
	g.Expect(c.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "svc"}, fetched)).To(gomega.Succeed())
	g.Expect(fetched.OwnerReferences).To(gomega.HaveLen(1))
	g.Expect(fetched.Spec.Egress[0].Ports).To(gomega.Equal([]networkingv1.NetworkPolicyPort{{Protocol: &tcp}, {Protocol: &udp}}))
	g.Expect(additional[0].Ports[0].Protocol).To(gomega.BeNil())
	g.Expect(conditions.GetCondition(conds, "NetworkPolicyReady").Reason).To(gomega.Equal(ReasonNetworkPolicyReady))
}
