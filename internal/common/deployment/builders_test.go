// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"context"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/log"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// A zero-valued replica count (webhook-bypassed spec) must normalize to the
// shared default so the Deployment is never scaled to zero pods.
func TestEffectiveReplicas_NormalizesZero(t *testing.T) {
	g := gomega.NewWithT(t)

	g.Expect(EffectiveReplicas(&commonv1.DeploymentSpec{})).To(gomega.Equal(commonv1.DefaultReplicas))
	g.Expect(EffectiveReplicas(&commonv1.DeploymentSpec{Replicas: 5})).To(gomega.Equal(int32(5)))
}

// When autoscaling is set the Deployment replicas field is left unmanaged
// (nil) so the HPA owns the count and the operator does not fight it.
func TestDeploymentReplicas_NilUnderAutoscaling(t *testing.T) {
	g := gomega.NewWithT(t)

	spec := &commonv1.DeploymentSpec{Replicas: 3}
	g.Expect(DeploymentReplicas(spec, &commonv1.AutoscalingSpec{MaxReplicas: 5})).To(gomega.BeNil())
	g.Expect(DeploymentReplicas(spec, nil)).To(gomega.HaveValue(gomega.Equal(int32(3))))
}

func TestBuildPDB_MultiReplicaUsesMinAvailable(t *testing.T) {
	g := gomega.NewWithT(t)

	labels := map[string]string{"app.kubernetes.io/name": "keystone"}
	selector := map[string]string{"app.kubernetes.io/instance": "ks"}
	pdb := BuildPDB("ns", "ks", labels, selector, &commonv1.DeploymentSpec{Replicas: 3}, nil, nil)

	g.Expect(pdb.Name).To(gomega.Equal("ks"))
	g.Expect(pdb.Namespace).To(gomega.Equal("ns"))
	g.Expect(pdb.Labels).To(gomega.Equal(labels))
	g.Expect(pdb.Spec.Selector.MatchLabels).To(gomega.Equal(selector))
	g.Expect(pdb.Spec.MinAvailable).To(gomega.HaveValue(gomega.Equal(intstr.FromInt32(1))))
	g.Expect(pdb.Spec.MaxUnavailable).To(gomega.BeNil())
}

// A single-replica deployment must use maxUnavailable=1: minAvailable=1 would
// block every voluntary eviction and deadlock node drains.
func TestBuildPDB_SingleReplicaUsesMaxUnavailable(t *testing.T) {
	g := gomega.NewWithT(t)

	pdb := BuildPDB("ns", "ks", nil, nil, &commonv1.DeploymentSpec{Replicas: 1}, nil, nil)

	g.Expect(pdb.Spec.MinAvailable).To(gomega.BeNil())
	g.Expect(pdb.Spec.MaxUnavailable).To(gomega.HaveValue(gomega.Equal(intstr.FromInt32(1))))
}

// A zero-valued replica count normalizes to the default (3) before the PDB
// strategy branch, so a webhook-bypassed spec still gets minAvailable=1.
func TestBuildPDB_ZeroReplicasNormalized(t *testing.T) {
	g := gomega.NewWithT(t)

	pdb := BuildPDB("ns", "ks", nil, nil, &commonv1.DeploymentSpec{}, nil, nil)

	g.Expect(pdb.Spec.MinAvailable).To(gomega.HaveValue(gomega.Equal(intstr.FromInt32(1))))
}

// The lower replica bound is the HPA minimum while autoscaling is set, and
// the effective replica count otherwise or when minReplicas is unset.
func TestEffectiveMinReplicas(t *testing.T) {
	tests := []struct {
		name        string
		spec        commonv1.DeploymentSpec
		autoscaling *commonv1.AutoscalingSpec
		want        int32
	}{
		{name: "replicas without autoscaling", spec: commonv1.DeploymentSpec{Replicas: 3}, want: 3},
		{name: "zero replicas without autoscaling", spec: commonv1.DeploymentSpec{Replicas: 0}, want: 3},
		{
			name:        "explicit HPA minimum",
			spec:        commonv1.DeploymentSpec{Replicas: 3},
			autoscaling: &commonv1.AutoscalingSpec{MinReplicas: ptr.To(int32(1)), MaxReplicas: 5},
			want:        1,
		},
		{
			name:        "unset HPA minimum falls back to replicas",
			spec:        commonv1.DeploymentSpec{Replicas: 3},
			autoscaling: &commonv1.AutoscalingSpec{MaxReplicas: 5},
			want:        3,
		},
		{
			name:        "HPA minimum beside zero replicas",
			spec:        commonv1.DeploymentSpec{Replicas: 0},
			autoscaling: &commonv1.AutoscalingSpec{MinReplicas: ptr.To(int32(2)), MaxReplicas: 5},
			want:        2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(EffectiveMinReplicas(&tc.spec, tc.autoscaling)).To(gomega.Equal(tc.want))
		})
	}
}

// The upper replica bound is the HPA maximum while autoscaling is set, and
// the effective replica count otherwise.
func TestEffectiveMaxReplicas(t *testing.T) {
	tests := []struct {
		name        string
		spec        commonv1.DeploymentSpec
		autoscaling *commonv1.AutoscalingSpec
		want        int32
	}{
		{name: "replicas without autoscaling", spec: commonv1.DeploymentSpec{Replicas: 2}, want: 2},
		{name: "zero replicas without autoscaling", spec: commonv1.DeploymentSpec{Replicas: 0}, want: 3},
		{
			name:        "HPA maximum",
			spec:        commonv1.DeploymentSpec{Replicas: 3},
			autoscaling: &commonv1.AutoscalingSpec{MinReplicas: ptr.To(int32(1)), MaxReplicas: 5},
			want:        5,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(EffectiveMaxReplicas(&tc.spec, tc.autoscaling)).To(gomega.Equal(tc.want))
		})
	}
}

// An autoscaler that may scale three configured replicas down to one pod
// must get maxUnavailable=1: minAvailable=1 would block every eviction of
// that last pod and stall the drain.
func TestBuildPDB_FollowsTheHPAMinimum(t *testing.T) {
	g := gomega.NewWithT(t)

	pdb := BuildPDB("ns", "ks", nil, nil, &commonv1.DeploymentSpec{Replicas: 3},
		&commonv1.AutoscalingSpec{MinReplicas: ptr.To(int32(1)), MaxReplicas: 5}, nil)

	g.Expect(pdb.Spec.MaxUnavailable).To(gomega.HaveValue(gomega.Equal(intstr.FromInt32(1))))
	g.Expect(pdb.Spec.MinAvailable).To(gomega.BeNil())
}

// An HPA minimum above one keeps minAvailable=1 even when the configured
// replica count is one.
func TestBuildPDB_HPAMinimumAboveOneKeepsMinAvailable(t *testing.T) {
	g := gomega.NewWithT(t)

	pdb := BuildPDB("ns", "ks", nil, nil, &commonv1.DeploymentSpec{Replicas: 1},
		&commonv1.AutoscalingSpec{MinReplicas: ptr.To(int32(3)), MaxReplicas: 5}, nil)

	g.Expect(pdb.Spec.MinAvailable).To(gomega.HaveValue(gomega.Equal(intstr.FromInt32(1))))
	g.Expect(pdb.Spec.MaxUnavailable).To(gomega.BeNil())
}

// A minReplicas of 0 can only arrive past the marker and the webhook; it is
// taken as it is and allows one disruption instead of blocking every drain.
func TestBuildPDB_NonPositiveHPAMinimumAllowsOneDisruption(t *testing.T) {
	g := gomega.NewWithT(t)

	pdb := BuildPDB("ns", "ks", nil, nil, &commonv1.DeploymentSpec{Replicas: 3},
		&commonv1.AutoscalingSpec{MinReplicas: ptr.To(int32(0)), MaxReplicas: 5}, nil)

	g.Expect(pdb.Spec.MaxUnavailable).To(gomega.HaveValue(gomega.Equal(intstr.FromInt32(1))))
	g.Expect(pdb.Spec.MinAvailable).To(gomega.BeNil())
}

// A budget that allows an eviction at the lower replica bound is rendered as
// written: the field it sets, and no other.
func TestBuildPDB_HonorsTheBudget(t *testing.T) {
	selector := map[string]string{"app.kubernetes.io/instance": "ks"}
	for _, tc := range []struct {
		name               string
		budget             *commonv1.PodDisruptionBudgetSpec
		wantMinAvailable   *intstr.IntOrString
		wantMaxUnavailable *intstr.IntOrString
	}{
		{
			name:               "maxUnavailable",
			budget:             &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1))},
			wantMaxUnavailable: ptr.To(intstr.FromInt32(1)),
		},
		{
			name:             "minAvailable percentage",
			budget:           &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromString("50%"))},
			wantMinAvailable: ptr.To(intstr.FromString("50%")),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			spec := &commonv1.DeploymentSpec{Replicas: 3}

			g.Expect(PDBBudgetHonored(spec, nil, tc.budget)).To(gomega.BeTrue())
			pdb := BuildPDB("ns", "ks", nil, selector, spec, nil, tc.budget)

			g.Expect(pdb.Spec.MinAvailable).To(gomega.Equal(tc.wantMinAvailable))
			g.Expect(pdb.Spec.MaxUnavailable).To(gomega.Equal(tc.wantMaxUnavailable))
			g.Expect(pdb.Spec.Selector.MatchLabels).To(gomega.Equal(selector))
		})
	}
}

// A budget that cannot be honored (one that would block every drain at the
// lower replica bound, or a malformed one, both of which only a resource
// admitted without the webhook carries) renders the default rule.
func TestBuildPDB_UnhonoredBudgetRendersTheDefault(t *testing.T) {
	intVal := func(v int32) *intstr.IntOrString { return ptr.To(intstr.FromInt32(v)) }
	hpaMinOne := &commonv1.AutoscalingSpec{MinReplicas: ptr.To(int32(1)), MaxReplicas: 5}
	for _, tc := range []struct {
		name               string
		autoscaling        *commonv1.AutoscalingSpec
		budget             *commonv1.PodDisruptionBudgetSpec
		wantMinAvailable   *intstr.IntOrString
		wantMaxUnavailable *intstr.IntOrString
	}{
		{name: "nil budget", wantMinAvailable: intVal(1)},
		{
			name:             "minAvailable equal to the replica count",
			budget:           &commonv1.PodDisruptionBudgetSpec{MinAvailable: intVal(3)},
			wantMinAvailable: intVal(1),
		},
		{
			name:             "maxUnavailable 0",
			budget:           &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: intVal(0)},
			wantMinAvailable: intVal(1),
		},
		{
			name:               "minAvailable 1 under an HPA minimum of one",
			autoscaling:        hpaMinOne,
			budget:             &commonv1.PodDisruptionBudgetSpec{MinAvailable: intVal(1)},
			wantMaxUnavailable: intVal(1),
		},
		{name: "empty block", budget: &commonv1.PodDisruptionBudgetSpec{}, wantMinAvailable: intVal(1)},
		{
			name:             "both fields",
			budget:           &commonv1.PodDisruptionBudgetSpec{MinAvailable: intVal(1), MaxUnavailable: intVal(1)},
			wantMinAvailable: intVal(1),
		},
		{
			name:             "malformed value",
			budget:           &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromString("half"))},
			wantMinAvailable: intVal(1),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			spec := &commonv1.DeploymentSpec{Replicas: 3}

			g.Expect(PDBBudgetHonored(spec, tc.autoscaling, tc.budget)).To(gomega.BeFalse())
			pdb := BuildPDB("ns", "ks", nil, nil, spec, tc.autoscaling, tc.budget)

			g.Expect(pdb.Spec.MinAvailable).To(gomega.Equal(tc.wantMinAvailable))
			g.Expect(pdb.Spec.MaxUnavailable).To(gomega.Equal(tc.wantMaxUnavailable))
		})
	}
}

// The PDB holds a copy of the budget value, so a change to the rendered
// object cannot reach the CR the budget came from.
func TestBuildPDB_CopiesTheBudget(t *testing.T) {
	g := gomega.NewWithT(t)

	budget := &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1))}
	pdb := BuildPDB("ns", "ks", nil, nil, &commonv1.DeploymentSpec{Replicas: 3}, nil, budget)
	*pdb.Spec.MaxUnavailable = intstr.FromString("50%")

	g.Expect(budget.MaxUnavailable).To(gomega.HaveValue(gomega.Equal(intstr.FromInt32(1))))
}

// The fallback line is logged exactly when a set budget is not honored: never
// for an unset or an honored budget.
func TestLogPDBBudgetFallback(t *testing.T) {
	for _, tc := range []struct {
		name        string
		autoscaling *commonv1.AutoscalingSpec
		budget      *commonv1.PodDisruptionBudgetSpec
		wantLogged  bool
	}{
		{name: "nil budget"},
		{name: "honored budget", budget: &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1))}},
		{
			name:       "budget blocking at the replica count",
			budget:     &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(3))},
			wantLogged: true,
		},
		{
			name:        "budget blocking at the HPA minimum",
			autoscaling: &commonv1.AutoscalingSpec{MinReplicas: ptr.To(int32(1)), MaxReplicas: 5},
			budget:      &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(1))},
			wantLogged:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			var logs []string
			logger := funcr.New(func(prefix, args string) { logs = append(logs, prefix+" "+args) }, funcr.Options{})

			LogPDBBudgetFallback(log.IntoContext(context.Background(), logger), &commonv1.DeploymentSpec{Replicas: 3}, tc.autoscaling, tc.budget)

			if tc.wantLogged {
				g.Expect(logs).To(gomega.ConsistOf(gomega.ContainSubstring(PDBBudgetFallbackMessage)))
			} else {
				g.Expect(logs).To(gomega.BeEmpty())
			}
		})
	}
}

func TestBuildHPA_MinReplicasDefaultsToEffectiveReplicas(t *testing.T) {
	g := gomega.NewWithT(t)

	// Zero replicas (webhook-bypassed): minReplicas must default to the
	// normalized count, never to an invalid 0 the API server would reject.
	hpa := BuildHPA("ns", "ks", nil, &commonv1.DeploymentSpec{}, &commonv1.AutoscalingSpec{
		MaxReplicas:          10,
		TargetCPUUtilization: ptr.To(int32(80)),
	})

	g.Expect(hpa.Spec.MinReplicas).To(gomega.HaveValue(gomega.Equal(commonv1.DefaultReplicas)))
	g.Expect(hpa.Spec.MaxReplicas).To(gomega.Equal(int32(10)))
	g.Expect(hpa.Spec.ScaleTargetRef.Name).To(gomega.Equal("ks"))
	g.Expect(hpa.Spec.Metrics).To(gomega.HaveLen(1))
	g.Expect(hpa.Spec.Metrics[0].Resource.Name).To(gomega.Equal(corev1.ResourceCPU))
}

func TestBuildHPA_ExplicitMinAndBothMetrics(t *testing.T) {
	g := gomega.NewWithT(t)

	hpa := BuildHPA("ns", "ks", nil, &commonv1.DeploymentSpec{Replicas: 3}, &commonv1.AutoscalingSpec{
		MinReplicas:             ptr.To(int32(2)),
		MaxReplicas:             6,
		TargetCPUUtilization:    ptr.To(int32(70)),
		TargetMemoryUtilization: ptr.To(int32(85)),
	})

	g.Expect(hpa.Spec.MinReplicas).To(gomega.HaveValue(gomega.Equal(int32(2))))
	g.Expect(hpa.Spec.Metrics).To(gomega.HaveLen(2))
}

// Without a behavior block the HPA carries none, so Kubernetes' defaults
// decide the scaling speed.
func TestBuildHPA_NoBehaviorRendersNil(t *testing.T) {
	g := gomega.NewWithT(t)

	hpa := BuildHPA("ns", "ks", nil, &commonv1.DeploymentSpec{Replicas: 1}, &commonv1.AutoscalingSpec{
		MaxReplicas:          3,
		TargetCPUUtilization: ptr.To(int32(150)),
	})

	g.Expect(hpa.Spec.Behavior).To(gomega.BeNil())
	g.Expect(hpa.Spec.Metrics[0].Resource.Target.AverageUtilization).To(gomega.HaveValue(gomega.Equal(int32(150))))
}

// A set behavior block reaches the HPA unchanged, as a copy: changing the
// rendered HPA must not write through to the CR's spec.
func TestBuildHPA_CopiesBehavior(t *testing.T) {
	g := gomega.NewWithT(t)

	in := &commonv1.AutoscalingSpec{
		MaxReplicas:          3,
		TargetCPUUtilization: ptr.To(int32(150)),
		Behavior: &autoscalingv2.HorizontalPodAutoscalerBehavior{
			ScaleDown: &autoscalingv2.HPAScalingRules{
				StabilizationWindowSeconds: ptr.To(int32(15)),
				Policies: []autoscalingv2.HPAScalingPolicy{
					{Type: autoscalingv2.PercentScalingPolicy, Value: 100, PeriodSeconds: 15},
				},
			},
		},
	}
	want := in.Behavior.DeepCopy()

	hpa := BuildHPA("ns", "ks", nil, &commonv1.DeploymentSpec{Replicas: 1}, in)

	g.Expect(hpa.Spec.Behavior).To(gomega.Equal(want))
	*hpa.Spec.Behavior.ScaleDown.StabilizationWindowSeconds = 300
	g.Expect(in.Behavior.ScaleDown.StabilizationWindowSeconds).To(gomega.HaveValue(gomega.Equal(int32(15))))
}

// The default constraint spreads across zones only, soft and selecting the
// given label set; the node spread is DefaultHostnameSpreadTerm.
// TopologySpreadConstraints injects it for a nil list and keeps an empty list
// empty.
func TestDefaultTopologySpreadConstraints(t *testing.T) {
	g := gomega.NewWithT(t)
	sel := map[string]string{"app.kubernetes.io/instance": "ks"}

	tscs := DefaultTopologySpreadConstraints(sel)
	g.Expect(tscs).To(gomega.HaveLen(1))
	g.Expect(tscs[0].TopologyKey).To(gomega.Equal("topology.kubernetes.io/zone"))
	g.Expect(tscs[0].MaxSkew).To(gomega.Equal(int32(1)))
	g.Expect(tscs[0].WhenUnsatisfiable).To(gomega.Equal(corev1.ScheduleAnyway))
	g.Expect(tscs[0].LabelSelector.MatchLabels).To(gomega.Equal(sel))

	g.Expect(TopologySpreadConstraints(&commonv1.DeploymentSpec{}, sel)).To(gomega.Equal(tscs))
	empty := TopologySpreadConstraints(&commonv1.DeploymentSpec{TopologySpreadConstraints: []corev1.TopologySpreadConstraint{}}, sel)
	g.Expect(empty).NotTo(gomega.BeNil())
	g.Expect(empty).To(gomega.BeEmpty())
}

// The nil-spec fallbacks keep webhook-bypassed CRs safe: the shared
// graceful-termination defaults and the surge-before-remove strategy.
func TestPodKnobDefaults(t *testing.T) {
	g := gomega.NewWithT(t)
	spec := &commonv1.DeploymentSpec{}

	g.Expect(PriorityClassName(spec)).To(gomega.Equal(""))
	g.Expect(TerminationGracePeriodSeconds(spec)).To(gomega.Equal(commonv1.DefaultTerminationGracePeriodSeconds))
	g.Expect(PreStopSleepCommand(spec)).To(gomega.Equal([]string{"/bin/sh", "-c", "sleep 5"}))

	strategy := Strategy(spec)
	g.Expect(strategy.Type).To(gomega.Equal(appsv1.RollingUpdateDeploymentStrategyType))
	g.Expect(strategy.RollingUpdate.MaxUnavailable).To(gomega.HaveValue(gomega.Equal(intstr.FromInt32(0))))
	g.Expect(strategy.RollingUpdate.MaxSurge).To(gomega.HaveValue(gomega.Equal(intstr.FromInt32(1))))

	tscs := TopologySpreadConstraints(spec, map[string]string{"a": "b"})
	g.Expect(tscs).To(gomega.HaveLen(1))
	g.Expect(tscs[0].TopologyKey).To(gomega.Equal("topology.kubernetes.io/zone"))
}

// An explicit empty TSC slice disables the defaults; a custom strategy is
// deep-copied so callers cannot mutate the CR through the returned value.
func TestPodKnobOverrides(t *testing.T) {
	g := gomega.NewWithT(t)

	spec := &commonv1.DeploymentSpec{
		TopologySpreadConstraints: []corev1.TopologySpreadConstraint{},
		Strategy:                  &appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
		PreStopSleepSeconds:       ptr.To(int64(0)),
	}

	g.Expect(TopologySpreadConstraints(spec, nil)).To(gomega.BeEmpty())
	g.Expect(PreStopSleepCommand(spec)).To(gomega.Equal([]string{"/bin/sh", "-c", "sleep 0"}))

	strategy := Strategy(spec)
	g.Expect(strategy.Type).To(gomega.Equal(appsv1.RecreateDeploymentStrategyType))
	strategy.Type = appsv1.RollingUpdateDeploymentStrategyType
	g.Expect(spec.Strategy.Type).To(gomega.Equal(appsv1.RecreateDeploymentStrategyType),
		"mutating the returned strategy must not write through to the spec")
}

// TestRestrictedSecurityContext verifies the helper returns a SecurityContext
// with every PSS Restricted profile field set — including Capabilities
// dropping ALL, without which clusters enforcing the profile reject the pod.
func TestRestrictedSecurityContext(t *testing.T) {
	g := gomega.NewWithT(t)

	sc := RestrictedSecurityContext()

	g.Expect(sc.AllowPrivilegeEscalation).To(gomega.HaveValue(gomega.BeFalse()))
	g.Expect(sc.RunAsNonRoot).To(gomega.HaveValue(gomega.BeTrue()))
	g.Expect(sc.RunAsUser).To(gomega.HaveValue(gomega.Equal(OpenStackUID)))
	g.Expect(sc.RunAsGroup).To(gomega.HaveValue(gomega.Equal(OpenStackUID)))
	g.Expect(sc.ReadOnlyRootFilesystem).To(gomega.HaveValue(gomega.BeTrue()))
	g.Expect(sc.Capabilities).NotTo(gomega.BeNil())
	g.Expect(sc.Capabilities.Drop).To(gomega.ContainElement(corev1.Capability("ALL")))
	g.Expect(sc.SeccompProfile).NotTo(gomega.BeNil())
	g.Expect(sc.SeccompProfile.Type).To(gomega.Equal(corev1.SeccompProfileTypeRuntimeDefault))
}

// A nil placement leaves the pod spec as it was, so a caller that has no
// placement block renders nothing.
func TestApplyNodePlacement_NilSpecLeavesPodSpecUntouched(t *testing.T) {
	g := gomega.NewWithT(t)

	ps := &corev1.PodSpec{NodeSelector: map[string]string{"kept": "yes"}}
	ApplyNodePlacement(ps, nil)
	g.Expect(ps).To(gomega.Equal(&corev1.PodSpec{NodeSelector: map[string]string{"kept": "yes"}}))

	ApplyNodePlacement(nil, &commonv1.NodePlacementSpec{NodeSelector: map[string]string{"a": "b"}})
}

// The rendered fields are copies: a write to the pod spec must never reach the
// CR the placement was read from.
func TestApplyNodePlacement_RendersCopies(t *testing.T) {
	g := gomega.NewWithT(t)

	spec := &commonv1.NodePlacementSpec{
		NodeSelector: map[string]string{"a": "b"},
		Tolerations:  []corev1.Toleration{{Key: "k", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
		Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{},
		}},
	}
	want := spec.DeepCopy()

	ps := &corev1.PodSpec{}
	ApplyNodePlacement(ps, spec)
	g.Expect(ps.NodeSelector).To(gomega.Equal(want.NodeSelector))
	g.Expect(ps.Tolerations).To(gomega.Equal(want.Tolerations))
	g.Expect(ps.Affinity).To(gomega.Equal(want.Affinity))

	ps.NodeSelector["a"] = "changed"
	ps.Tolerations[0].Key = "changed"
	ps.Affinity.NodeAffinity = nil
	g.Expect(spec).To(gomega.Equal(want))
}

// The default node spread is one preferred anti-affinity term on the hostname
// key at the maximum weight, selecting the given label set through a copy of
// it.
func TestDefaultHostnameSpreadTerm(t *testing.T) {
	g := gomega.NewWithT(t)
	sel := map[string]string{"app.kubernetes.io/instance": "ks"}

	term := DefaultHostnameSpreadTerm(sel)
	g.Expect(term.Weight).To(gomega.Equal(DefaultHostnameSpreadWeight))
	g.Expect(term.Weight).To(gomega.Equal(int32(100)))
	g.Expect(term.PodAffinityTerm.TopologyKey).To(gomega.Equal("kubernetes.io/hostname"))
	g.Expect(term.PodAffinityTerm.LabelSelector.MatchLabels).To(gomega.Equal(sel))
	g.Expect(term.PodAffinityTerm.LabelSelector.MatchExpressions).To(gomega.BeNil())

	term.PodAffinityTerm.LabelSelector.MatchLabels["injected"] = "yes"
	g.Expect(sel).To(gomega.Equal(map[string]string{"app.kubernetes.io/instance": "ks"}),
		"writing to the term's matchLabels must not reach the caller's map")
}

// The default term goes after every term the pod spec already carries, which
// stay unchanged. A nil or empty selector adds nothing, because an empty
// matchLabels would select every pod in the namespace, and a nil pod spec is
// left alone.
func TestApplyDefaultHostnameSpread(t *testing.T) {
	sel := map[string]string{"app.kubernetes.io/instance": "ks"}
	nodeAffinity := &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{
			Key: "node-role.kubernetes.io/control-plane", Operator: corev1.NodeSelectorOpDoesNotExist,
		}}}},
	}}
	fullAffinity := func() *corev1.Affinity {
		return &corev1.Affinity{
			NodeAffinity: nodeAffinity.DeepCopy(),
			PodAffinity: &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
				TopologyKey:   corev1.LabelTopologyZone,
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "db"}},
			}}},
			PodAntiAffinity: &corev1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
					TopologyKey:   corev1.LabelHostname,
					LabelSelector: &metav1.LabelSelector{MatchLabels: sel},
				}},
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{
					{Weight: 10, PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: corev1.LabelTopologyZone}},
					{Weight: 20, PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: "example.com/rack"}},
				},
			},
		}
	}

	t.Run("nil affinity gains only the default term", func(t *testing.T) {
		g := gomega.NewWithT(t)
		ps := &corev1.PodSpec{}

		ApplyDefaultHostnameSpread(ps, sel)

		g.Expect(ps).To(gomega.Equal(&corev1.PodSpec{Affinity: &corev1.Affinity{
			PodAntiAffinity: &corev1.PodAntiAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{DefaultHostnameSpreadTerm(sel)},
			},
		}}))
	})

	t.Run("node affinity alone gains a pod anti-affinity", func(t *testing.T) {
		g := gomega.NewWithT(t)
		ps := &corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: nodeAffinity.DeepCopy()}}

		ApplyDefaultHostnameSpread(ps, sel)

		g.Expect(ps.Affinity.NodeAffinity).To(gomega.Equal(nodeAffinity))
		g.Expect(ps.Affinity.PodAffinity).To(gomega.BeNil())
		g.Expect(ps.Affinity.PodAntiAffinity).To(gomega.Equal(&corev1.PodAntiAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{DefaultHostnameSpreadTerm(sel)},
		}))
	})

	t.Run("existing terms stay and the default goes last", func(t *testing.T) {
		g := gomega.NewWithT(t)
		ps := &corev1.PodSpec{Affinity: fullAffinity()}
		before := ps.DeepCopy()

		ApplyDefaultHostnameSpread(ps, sel)

		preferred := ps.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
		g.Expect(preferred).To(gomega.HaveLen(3))
		g.Expect(preferred[:2]).To(gomega.Equal(before.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution))
		g.Expect(preferred[2]).To(gomega.Equal(DefaultHostnameSpreadTerm(sel)))

		ps.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution = preferred[:2]
		g.Expect(ps).To(gomega.Equal(before), "every other term must stay unchanged")
	})

	t.Run("empty selector leaves the pod spec unchanged", func(t *testing.T) {
		g := gomega.NewWithT(t)
		ps := &corev1.PodSpec{}

		ApplyDefaultHostnameSpread(ps, map[string]string{})

		g.Expect(ps.Affinity).To(gomega.BeNil())
		g.Expect(ps).To(gomega.Equal(&corev1.PodSpec{}))
	})

	t.Run("nil selector leaves the pod spec unchanged", func(t *testing.T) {
		g := gomega.NewWithT(t)
		ps := &corev1.PodSpec{Affinity: fullAffinity()}
		before := ps.DeepCopy()

		ApplyDefaultHostnameSpread(ps, nil)

		g.Expect(ps).To(gomega.Equal(before))
	})

	t.Run("nil pod spec does not panic", func(t *testing.T) {
		g := gomega.NewWithT(t)

		g.Expect(func() { ApplyDefaultHostnameSpread(nil, sel) }).NotTo(gomega.Panic())
	})
}
