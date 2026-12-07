// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/config"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/multicluster"
	"github.com/c5c3/cobaltcore/internal/common/networkpolicy"
	"github.com/c5c3/cobaltcore/internal/common/satellite"
	glancev1alpha1 "github.com/c5c3/cobaltcore/operators/glance/api/v1alpha1"
)

// Condition type and reason constants for NetworkPolicy readiness. The reason
// vocabulary is shared across operators via the networkpolicy package.
const (
	// The index identifies just the operator's S3 rule across reconciles.
	// User-supplied egress rules can have an identical shape.
	s3EgressRuleIndexAnnotation             = "glance.openstack.c5c3.io/s3-egress-rule-index"
	conditionTypeNetworkPolicyReady         = "NetworkPolicyReady"
	conditionReasonNetworkPolicyReady       = networkpolicy.ReasonNetworkPolicyReady
	conditionReasonNetworkPolicyNotRequired = networkpolicy.ReasonNetworkPolicyNotRequired
)

// reconcileNetworkPolicy ensures the NetworkPolicy for the Glance API deployment
// matches the desired state, via the shared network-policy flow. It keeps only
// the service-specific parts: the desired policy builder (with its DB/cache/S3
// egress) and the backend identity. It takes the backends projection so the S3
// egress set tracks every attached store's host.
func (r *GlanceReconciler) reconcileNetworkPolicy(ctx context.Context, children client.Client, glance *glancev1alpha1.Glance, projection backendsProjection) (ctrl.Result, error) {
	// buildGlanceNetworkPolicy is only applied on the enabled+non-empty path;
	// build it lazily so a nil or empty-ingress spec takes the delete or
	// fail-closed path without a wasted build.
	var desired *networkingv1.NetworkPolicy
	ingressCount := 0
	if glance.Spec.NetworkPolicy != nil {
		ingressCount = len(glance.Spec.NetworkPolicy.Ingress)
		if ingressCount > 0 {
			s3, err := r.servingS3Egress(ctx, children, glance, projection)
			if err != nil {
				return ctrl.Result{}, err
			}
			desired = buildGlanceNetworkPolicy(glance, r.OperatorNamespace, s3)
		}
	}
	return networkpolicy.Reconcile(ctx, children, r.Scheme, glance, networkpolicy.FlowParams{
		Configured:         glance.Spec.NetworkPolicy != nil,
		IngressSourceCount: ingressCount,
		Desired:            desired,
		Name:               subResourceName(glance),
		Namespace:          glance.Namespace,
		Conditions:         &glance.Status.Conditions,
		Generation:         glance.Generation,
		ConditionType:      conditionTypeNetworkPolicyReady,
	})
}

// servingS3Egress includes the desired S3 endpoints and those still mounted
// by the serving workload. Read from the target API server directly so that a
// stale cache cannot close a port during a rollout or after a controller restart.
func (r *GlanceReconciler) servingS3Egress(ctx context.Context, children client.Client, glance *glancev1alpha1.Glance, projection backendsProjection) (networkingv1.NetworkPolicyEgressRule, error) {
	reader, err := r.backendMountReader(ctx, children, glance)
	if err != nil {
		return networkingv1.NetworkPolicyEgressRule{}, err
	}
	revisions, err := mountedBackendSecrets(ctx, reader, glance)
	if err != nil {
		return networkingv1.NetworkPolicyEgressRule{}, err
	}
	var deploy appsv1.Deployment
	key := client.ObjectKey{Namespace: glance.Namespace, Name: subResourceName(glance)}
	err = reader.Get(ctx, key, &deploy)
	if err != nil && !apierrors.IsNotFound(err) {
		return networkingv1.NetworkPolicyEgressRule{}, fmt.Errorf("reading Glance Deployment for S3 egress: %w", err)
	}
	rolling := err == nil && !deployment.RolledOut(&deploy)
	if err == nil {
		revisions.Insert(satellite.SecretNameForVolume(&deploy.Spec.Template.Spec, backendsVolumeName))
	}
	// projection.hosts already covers the newly rendered revision. An invalid
	// projection has no secretName, so the mounted revision is read in full.
	revisions.Delete("", projection.secretName)
	mounted, err := r.hostsFromBackendSecrets(ctx, reader, glance, revisions)
	if err != nil {
		return networkingv1.NetworkPolicyEgressRule{}, err
	}
	rule, _ := networkpolicy.HostPortsEgressRule(append(mounted, projection.hosts...))
	if !rolling && len(revisions) == 0 {
		return rule, nil
	}

	// The old ReplicaSet can replace a pod between observations. Carry the
	// last applied S3 ports until convergence, even across a controller restart
	// or loss of the old Secret.
	var previous networkingv1.NetworkPolicy
	if err := reader.Get(ctx, key, &previous); err != nil {
		return rule, client.IgnoreNotFound(err)
	}
	// A policy from before the annotation, or with a malformed or stale one,
	// records no S3 rule to carry; that is a fallback, not a failure.
	index, err := strconv.Atoi(previous.Annotations[s3EgressRuleIndexAnnotation])
	if recorded := err == nil && index >= 0 && index < len(previous.Spec.Egress); !recorded {
		return rule, nil
	}
	owned, err := multicluster.Controls(r.Scheme, glance, &previous)
	if err != nil || !owned {
		return rule, err
	}
	old := previous.Spec.Egress[index]
	// Only carry individual, unrestricted TCP ports that the old policy
	// already allowed, even if its metadata or rules were edited by hand.
	if len(old.To) == 0 {
		for _, p := range old.Ports {
			if p.Protocol != nil && *p.Protocol == corev1.ProtocolTCP && p.Port != nil &&
				p.Port.Type == intstr.Int && p.Port.IntVal > 0 && p.Port.IntVal <= 65535 && p.EndPort == nil {
				rule.Ports = append(rule.Ports, p)
			}
		}
	}
	slices.SortFunc(rule.Ports, func(a, b networkingv1.NetworkPolicyPort) int { return cmp.Compare(a.Port.IntVal, b.Port.IntVal) })
	rule.Ports = slices.CompactFunc(rule.Ports, func(a, b networkingv1.NetworkPolicyPort) bool { return a.Port.IntVal == b.Port.IntVal })
	return rule, nil
}

// Older policies have no S3 rule index. Read the immutable revisions so that
// installing or recreating a policy during a rollout also covers live mounts.
func (r *GlanceReconciler) hostsFromBackendSecrets(ctx context.Context, reader client.Reader, glance *glancev1alpha1.Glance, revisions sets.Set[string]) ([]string, error) {
	var hosts []string
	for name := range revisions {
		if !strings.HasPrefix(name, glance.Name+"-backends-") {
			continue
		}
		var secret corev1.Secret
		if err := reader.Get(ctx, client.ObjectKey{Namespace: glance.Namespace, Name: name}, &secret); err != nil {
			// A deleted revision cannot be recovered from its Secret. Allow a
			// valid replacement to roll out even when an old mount is broken.
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("reading mounted backend revision %s for S3 egress: %w", name, err)
		}
		if secret.Labels[config.ConfigBaseLabelKey] != glance.Name+"-backends" {
			continue
		}
		owned, err := multicluster.Controls(r.Scheme, glance, &secret)
		if err != nil {
			return nil, err
		}
		if owned {
			// RenderINI emits one key = value per line in the immutable Secret.
			for line := range bytes.SplitSeq(secret.Data[backendsConfDataKey], []byte("\n")) {
				if host, ok := bytes.CutPrefix(line, []byte("s3_store_host = ")); ok {
					hosts = append(hosts, string(host))
				}
			}
		}
	}
	return hosts, nil
}

// Read live mounts on the cluster running the workload. An informer can lag
// behind a rollout, and Deployment replica counts may omit terminating pods.
func (r *GlanceReconciler) backendMountReader(ctx context.Context, children client.Client, glance *glancev1alpha1.Glance) (client.Reader, error) {
	local := r.apiReader
	if local == nil {
		local = children // Unit tests use a read-your-writes fake client.
	}
	return multicluster.ResolveChildrenAPIReader(ctx, r.Resolver, local, glance.Spec.TargetClusterRef)
}

func mountedBackendSecrets(ctx context.Context, reader client.Reader, glance *glancev1alpha1.Glance) (sets.Set[string], error) {
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(glance.Namespace), client.MatchingLabels(selectorLabels(glance))); err != nil {
		return nil, fmt.Errorf("reading Glance pods for backend mounts: %w", err)
	}
	names := sets.New[string]()
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
			if name := satellite.SecretNameForVolume(&pod.Spec, backendsVolumeName); name != "" {
				names.Insert(name)
			}
		}
	}
	return names, nil
}

// buildGlanceNetworkPolicy constructs the desired NetworkPolicy for the Glance
// API pods. It restricts ingress to the API port from the specified sources and
// auto-derives egress rules for DNS (UDP+TCP 53), the database, the cache, and
// the S3 object-store backends. AdditionalEgress rules are appended after the
// auto-derived rules.
//
// operatorNamespace is the Namespace the operator Pod runs in. When non-empty,
// an ingress peer selecting that Namespace is appended so the operator's own
// health check can reach the Glance API. When empty (namespace unknown) no such
// peer is added. The S3 rule includes the ports needed during rollout.
func buildGlanceNetworkPolicy(glance *glancev1alpha1.Glance, operatorNamespace string, s3 networkingv1.NetworkPolicyEgressRule) *networkingv1.NetworkPolicy {
	npSpec := glance.Spec.NetworkPolicy

	// When spec.gateway is set, an ingress peer selects the whole Gateway
	// namespace so the Gateway data plane can reach the API Service. An empty
	// parentRef.namespace defaults to the CR's own namespace.
	gatewayNamespace := ""
	if glance.Spec.Gateway != nil {
		gatewayNamespace = glance.Spec.Gateway.ParentRef.Namespace
		if gatewayNamespace == "" {
			gatewayNamespace = glance.Namespace
		}
	}
	peers := networkpolicy.IngressPeers(networkpolicy.IngressPeersParams{
		Sources:           npSpec.Ingress,
		GatewayNamespace:  gatewayNamespace,
		OperatorNamespace: operatorNamespace,
	})

	apiPort := intstr.FromInt32(glanceAPIPort)
	tcp := corev1.ProtocolTCP
	ingressRules := []networkingv1.NetworkPolicyIngressRule{
		{
			Ports: []networkingv1.NetworkPolicyPort{
				{Protocol: &tcp, Port: &apiPort},
			},
			From: peers,
		},
	}

	// Auto-derive egress rules, then append user-specified additional rules.
	egressRules := buildAutoEgressRules(glance)
	var annotations map[string]string
	if len(s3.Ports) > 0 {
		annotations = map[string]string{s3EgressRuleIndexAnnotation: strconv.Itoa(len(egressRules))}
		egressRules = append(egressRules, s3)
	}
	egressRules = append(egressRules, npSpec.AdditionalEgress...)

	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:        subResourceName(glance),
			Namespace:   glance.Namespace,
			Labels:      commonLabels(glance),
			Annotations: annotations,
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{
				MatchLabels: selectorLabels(glance),
			},
			PolicyTypes: []networkingv1.PolicyType{
				networkingv1.PolicyTypeIngress,
				networkingv1.PolicyTypeEgress,
			},
			Ingress: ingressRules,
			Egress:  egressRules,
		},
	}
}

// buildAutoEgressRules returns the DNS, database and optional cache rules.
func buildAutoEgressRules(glance *glancev1alpha1.Glance) []networkingv1.NetworkPolicyEgressRule {
	rules := []networkingv1.NetworkPolicyEgressRule{
		// DNS egress: always required (UDP+TCP 53).
		networkpolicy.DNSEgressRule(),
		// Database egress: Glance connects to MariaDB in both managed and
		// brownfield modes; the port matches the readiness posture.
		networkpolicy.DatabaseEgressRule(glance.Spec.Database),
	}

	// Cache egress: emitted in both managed and brownfield modes. Cache egress
	// does not gate readiness, so a wrong cache port degrades caching without
	// depooling pods.
	if rule, ok := networkpolicy.CacheEgressRule(glance.Spec.Cache); ok {
		rules = append(rules, rule)
	}

	return rules
}
