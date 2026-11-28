// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package deployment

import (
	"testing"

	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// workloadParams is the minimal valid params set: a non-nil deployment spec
// (the documented precondition) and the primary container's identity. Each
// test overrides only the field it exercises.
func workloadParams() WorkloadParams {
	return WorkloadParams{
		Namespace:      "ns",
		Name:           "test-svc",
		Labels:         map[string]string{"app.kubernetes.io/name": "svc", "app.kubernetes.io/instance": "test-svc"},
		SelectorLabels: map[string]string{"app.kubernetes.io/name": "svc"},
		Deployment:     &commonv1.DeploymentSpec{Replicas: 3},
		Container: ContainerParams{
			Name:  "svc-api",
			Image: "registry.example.com/svc:2026.1",
		},
	}
}

// Nil pod annotations must leave the template annotation-free: an operator
// that stamps no rollout-triggering hash must not gain an empty annotation map
// that would churn the pod template.
func TestBuildWorkload_PodAnnotations(t *testing.T) {
	g := gomega.NewWithT(t)

	deploy := BuildWorkload(workloadParams())
	g.Expect(deploy.Spec.Template.Annotations).To(gomega.BeNil())

	annotations := map[string]string{"svc.c5c3.io/db-connection-hash": "abc123"}
	p := workloadParams()
	p.PodAnnotations = annotations
	deploy = BuildWorkload(p)
	g.Expect(deploy.Spec.Template.Annotations).To(gomega.Equal(annotations))
}

// Deployment annotations land on the Deployment object and never on the pod
// template, so stamping one rolls no pod; nil renders a Deployment without
// annotations.
func TestBuildWorkload_Annotations(t *testing.T) {
	t.Run("nil renders no annotations", func(t *testing.T) {
		g := gomega.NewWithT(t)
		deploy := BuildWorkload(workloadParams())
		g.Expect(deploy.Annotations).To(gomega.BeNil())
	})

	t.Run("an entry lands on the Deployment, not the pod template", func(t *testing.T) {
		g := gomega.NewWithT(t)
		p := workloadParams()
		p.Annotations = map[string]string{SQLConnectionCapAnnotation: "12"}
		p.PodAnnotations = map[string]string{"svc.c5c3.io/db-connection-hash": "abc123"}
		deploy := BuildWorkload(p)
		g.Expect(deploy.Annotations).To(gomega.Equal(map[string]string{SQLConnectionCapAnnotation: "12"}))
		g.Expect(deploy.Spec.Template.Annotations).To(gomega.Equal(p.PodAnnotations))
	})
}

// Every container field passes through verbatim, nil included: a service
// without a startup probe renders no startup probe, and the optional slices
// stay nil rather than becoming empty slices that would serialize differently.
func TestBuildWorkload_NilContainerFieldsStayNil(t *testing.T) {
	g := gomega.NewWithT(t)

	deploy := BuildWorkload(workloadParams())
	container := deploy.Spec.Template.Spec.Containers[0]

	g.Expect(container.StartupProbe).To(gomega.BeNil())
	g.Expect(container.LivenessProbe).To(gomega.BeNil())
	g.Expect(container.ReadinessProbe).To(gomega.BeNil())
	g.Expect(container.Env).To(gomega.BeNil())
	g.Expect(container.VolumeMounts).To(gomega.BeNil())
	g.Expect(deploy.Spec.Template.Spec.Volumes).To(gomega.BeNil())

	// A supplied startup probe is rendered untouched.
	p := workloadParams()
	p.Container.StartupProbe = &corev1.Probe{FailureThreshold: 30, PeriodSeconds: 10}
	deploy = BuildWorkload(p)
	container = deploy.Spec.Template.Spec.Containers[0]

	g.Expect(container.StartupProbe).To(gomega.Equal(p.Container.StartupProbe))
}

// The pull policy passes through verbatim: the caller resolves it from the
// image reference, and an empty value renders no policy, leaving the API server
// default.
func TestBuildWorkload_ImagePullPolicyVerbatim(t *testing.T) {
	g := gomega.NewWithT(t)

	deploy := BuildWorkload(workloadParams())
	g.Expect(deploy.Spec.Template.Spec.Containers[0].ImagePullPolicy).To(gomega.BeEmpty())

	for _, policy := range []corev1.PullPolicy{corev1.PullAlways, corev1.PullIfNotPresent, corev1.PullNever} {
		p := workloadParams()
		p.Container.ImagePullPolicy = policy
		deploy = BuildWorkload(p)
		g.Expect(deploy.Spec.Template.Spec.Containers[0].ImagePullPolicy).To(gomega.Equal(policy))
	}
}

// While an HPA owns the replica count the Deployment must leave .spec.replicas
// unmanaged, otherwise operator and HPA fight over the field.
func TestBuildWorkload_ReplicasFollowAutoscaling(t *testing.T) {
	g := gomega.NewWithT(t)

	p := workloadParams()
	p.Autoscaling = &commonv1.AutoscalingSpec{MaxReplicas: 5}
	g.Expect(BuildWorkload(p).Spec.Replicas).To(gomega.BeNil())

	p.Autoscaling = nil
	g.Expect(BuildWorkload(p).Spec.Replicas).To(gomega.HaveValue(gomega.Equal(int32(3))))

	// A webhook-bypassed spec (zero replicas) normalizes to the shared default
	// instead of scaling the Deployment to zero pods.
	p.Deployment = &commonv1.DeploymentSpec{}
	g.Expect(BuildWorkload(p).Spec.Replicas).To(gomega.HaveValue(gomega.Equal(commonv1.DefaultReplicas)))
}

// The invariants the builder owns on its own — selector, default strategy, pod
// and container security contexts, resources, and the preStop hook — must be
// present without the caller asking for them. A block that names CPU and
// memory as requests and limits is rendered verbatim.
func TestBuildWorkload_OwnsInvariants(t *testing.T) {
	g := gomega.NewWithT(t)

	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("1Gi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("2Gi")},
	}
	p := workloadParams()
	p.DefaultMemory = resource.MustParse("512Mi")
	p.Deployment = &commonv1.DeploymentSpec{Replicas: 3, Resources: &resources}
	deploy := BuildWorkload(p)

	g.Expect(deploy.Name).To(gomega.Equal("test-svc"))
	g.Expect(deploy.Namespace).To(gomega.Equal("ns"))
	g.Expect(deploy.Labels).To(gomega.Equal(p.Labels))
	g.Expect(deploy.Spec.Template.Labels).To(gomega.Equal(p.Labels))
	g.Expect(deploy.Spec.Selector.MatchLabels).To(gomega.Equal(p.SelectorLabels))

	// spec.strategy is nil: the surge-before-remove default keeps available
	// capacity from dropping during a rolling image-tag patch.
	g.Expect(deploy.Spec.Strategy.Type).To(gomega.Equal(appsv1.RollingUpdateDeploymentStrategyType))
	g.Expect(deploy.Spec.Strategy.RollingUpdate.MaxUnavailable).To(gomega.HaveValue(gomega.Equal(intstr.FromInt32(0))))
	g.Expect(deploy.Spec.Strategy.RollingUpdate.MaxSurge).To(gomega.HaveValue(gomega.Equal(intstr.FromInt32(1))))

	podSpec := deploy.Spec.Template.Spec
	g.Expect(podSpec.SecurityContext.FSGroup).To(gomega.HaveValue(gomega.Equal(OpenStackUID)))
	g.Expect(podSpec.TerminationGracePeriodSeconds).To(gomega.HaveValue(gomega.Equal(commonv1.DefaultTerminationGracePeriodSeconds)))
	g.Expect(podSpec.TopologySpreadConstraints).To(gomega.Equal(TopologySpreadConstraints(p.Deployment, p.SelectorLabels)))
	g.Expect(podSpec.PriorityClassName).To(gomega.Equal(""))

	g.Expect(podSpec.Containers).To(gomega.HaveLen(1))
	container := podSpec.Containers[0]
	g.Expect(container.Name).To(gomega.Equal("svc-api"))
	g.Expect(container.Image).To(gomega.Equal("registry.example.com/svc:2026.1"))
	g.Expect(container.SecurityContext).To(gomega.Equal(RestrictedSecurityContext()))
	g.Expect(container.Resources).To(gomega.Equal(resources))
	g.Expect(container.Lifecycle.PreStop.Exec.Command).To(gomega.Equal(PreStopSleepCommand(p.Deployment)))
}

// The Deployment block's placement lands on the pod template. An unset
// placement renders no node selector and no tolerations, and an affinity that
// holds only the default hostname term; a set affinity keeps its own terms
// ahead of the default one.
func TestBuildWorkload_RendersNodePlacement(t *testing.T) {
	g := gomega.NewWithT(t)

	unsetParams := workloadParams()
	unset := BuildWorkload(unsetParams).Spec.Template.Spec
	g.Expect(unset.NodeSelector).To(gomega.BeNil())
	g.Expect(unset.Tolerations).To(gomega.BeNil())
	g.Expect(unset.Affinity).To(gomega.Equal(hostnameSpreadOnly(unsetParams.SelectorLabels)))

	placement := commonv1.NodePlacementSpec{
		NodeSelector: map[string]string{"kubernetes.io/os": "linux"},
		Tolerations:  []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
		Affinity: &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
				Weight:          100,
				PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: "kubernetes.io/hostname"},
			}},
		}},
	}
	p := workloadParams()
	p.Deployment = &commonv1.DeploymentSpec{Replicas: 3, NodePlacementSpec: placement}
	set := BuildWorkload(p).Spec.Template.Spec
	g.Expect(set.NodeSelector).To(gomega.Equal(placement.NodeSelector))
	g.Expect(set.Tolerations).To(gomega.Equal(placement.Tolerations))
	g.Expect(set.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution).To(gomega.Equal(
		[]corev1.WeightedPodAffinityTerm{
			placement.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0],
			DefaultHostnameSpreadTerm(p.SelectorLabels),
		}))
}

// hostnameSpreadOnly is the affinity a pod template carries when the block
// sets no affinity and leaves topologySpreadConstraints unset.
func hostnameSpreadOnly(selector map[string]string) *corev1.Affinity {
	return &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{DefaultHostnameSpreadTerm(selector)},
	}}
}

// The default spread has two parts, the zone constraint and the hostname
// anti-affinity term, and the block's topologySpreadConstraints switches both:
// nil renders both, an empty list or a custom list renders neither and keeps
// the block's affinity verbatim. BuildWorkload never writes to the block's
// affinity, so a second reconcile renders the same template.
func TestBuildWorkload_DefaultSpread(t *testing.T) {
	ownTerm := corev1.WeightedPodAffinityTerm{
		Weight: 50,
		PodAffinityTerm: corev1.PodAffinityTerm{
			TopologyKey:   corev1.LabelHostname,
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "svc"}},
		},
	}
	customTSCs := []corev1.TopologySpreadConstraint{{
		MaxSkew:           2,
		TopologyKey:       "example.com/rack",
		WhenUnsatisfiable: corev1.DoNotSchedule,
	}}
	blockAffinity := &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{ownTerm},
	}}

	for _, tc := range []struct {
		name         string
		tscs         []corev1.TopologySpreadConstraint
		affinity     *corev1.Affinity
		wantTSCs     func(selector map[string]string) []corev1.TopologySpreadConstraint
		wantAffinity func(selector map[string]string) *corev1.Affinity
	}{
		{
			name:         "nil list renders the zone constraint and only the term",
			wantTSCs:     DefaultTopologySpreadConstraints,
			wantAffinity: hostnameSpreadOnly,
		},
		{
			name:     "nil list keeps the block's own term ahead of the default",
			affinity: blockAffinity,
			wantTSCs: DefaultTopologySpreadConstraints,
			wantAffinity: func(selector map[string]string) *corev1.Affinity {
				return &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
					PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{
						ownTerm, DefaultHostnameSpreadTerm(selector),
					},
				}}
			},
		},
		{
			name:         "empty list renders neither part",
			tscs:         []corev1.TopologySpreadConstraint{},
			wantTSCs:     func(map[string]string) []corev1.TopologySpreadConstraint { return []corev1.TopologySpreadConstraint{} },
			wantAffinity: func(map[string]string) *corev1.Affinity { return nil },
		},
		{
			name:         "custom list renders verbatim without the term",
			tscs:         customTSCs,
			wantTSCs:     func(map[string]string) []corev1.TopologySpreadConstraint { return customTSCs },
			wantAffinity: func(map[string]string) *corev1.Affinity { return nil },
		},
		{
			name:         "custom list and block affinity render verbatim",
			tscs:         customTSCs,
			affinity:     blockAffinity,
			wantTSCs:     func(map[string]string) []corev1.TopologySpreadConstraint { return customTSCs },
			wantAffinity: func(map[string]string) *corev1.Affinity { return blockAffinity },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			p := workloadParams()
			p.Deployment = &commonv1.DeploymentSpec{
				Replicas:                  3,
				TopologySpreadConstraints: tc.tscs,
				NodePlacementSpec:         commonv1.NodePlacementSpec{Affinity: tc.affinity.DeepCopy()},
			}
			before := p.Deployment.Affinity.DeepCopy()

			spec := BuildWorkload(p).Spec.Template.Spec

			g.Expect(spec.TopologySpreadConstraints).To(gomega.Equal(tc.wantTSCs(p.SelectorLabels)))
			g.Expect(spec.Affinity).To(gomega.Equal(tc.wantAffinity(p.SelectorLabels)))
			g.Expect(p.Deployment.Affinity).To(gomega.Equal(before), "BuildWorkload must not write to the block's affinity")
			g.Expect(BuildWorkload(p).Spec.Template.Spec.Affinity).To(gomega.Equal(spec.Affinity),
				"a second render must not accumulate terms")
		})
	}
}

// A block that names no CPU and no memory renders the per-resource defaults:
// the caller's DefaultMemory as memory request and limit, a 70m CPU request,
// no CPU limit. A zero DefaultMemory falls back to one single-threaded process.
func TestBuildWorkload_ResourceDefaults(t *testing.T) {
	for _, tc := range []struct {
		name          string
		resources     *corev1.ResourceRequirements
		defaultMemory resource.Quantity
		want          corev1.ResourceRequirements
	}{
		{
			name:          "nil block",
			defaultMemory: resource.MustParse("512Mi"),
			want: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("70m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
			},
		},
		{
			name:      "zero default memory",
			resources: &corev1.ResourceRequirements{},
			want: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("70m"), corev1.ResourceMemory: resource.MustParse("368Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("368Mi")},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			p := workloadParams()
			p.Deployment = &commonv1.DeploymentSpec{Replicas: 3, Resources: tc.resources}
			p.DefaultMemory = tc.defaultMemory

			container := BuildWorkload(p).Spec.Template.Spec.Containers[0]

			g.Expect(container.Resources).To(gomega.Equal(tc.want))
			g.Expect(container.Resources.Limits).NotTo(gomega.HaveKey(corev1.ResourceCPU))
		})
	}
}

// The Service port and the target port are independent: Keystone keeps the
// Service on 5000 while routing to the federation sidecar port.
func TestBuildService_PortAndTargetPortSplit(t *testing.T) {
	g := gomega.NewWithT(t)

	labels := map[string]string{"app.kubernetes.io/name": "svc", "app.kubernetes.io/instance": "test-svc"}
	selector := map[string]string{"app.kubernetes.io/name": "svc"}
	svc := BuildService("ns", "test-svc", labels, selector, 5000, 8443)

	g.Expect(svc.Name).To(gomega.Equal("test-svc"))
	g.Expect(svc.Namespace).To(gomega.Equal("ns"))
	g.Expect(svc.Labels).To(gomega.Equal(labels))
	g.Expect(svc.Spec.Selector).To(gomega.Equal(selector))
	g.Expect(svc.Spec.Ports).To(gomega.HaveLen(1))
	g.Expect(svc.Spec.Ports[0]).To(gomega.Equal(corev1.ServicePort{
		Port:       5000,
		TargetPort: intstr.FromInt32(8443),
		Protocol:   corev1.ProtocolTCP,
	}))
	// The port stays unnamed: a named port would change the rendered Service.
	g.Expect(svc.Spec.Ports[0].Name).To(gomega.Equal(""))

	// The collapsed case (port == targetPort) renders the same shape.
	svc = BuildService("ns", "test-svc", nil, selector, 9292, 9292)
	g.Expect(svc.Labels).To(gomega.BeNil())
	g.Expect(svc.Spec.Ports[0].TargetPort).To(gomega.Equal(intstr.FromInt32(9292)))
}
