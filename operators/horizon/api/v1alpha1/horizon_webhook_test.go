// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/onsi/gomega"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// validHorizon returns a minimal Horizon CR that passes every validation
// rule. Tests mutate single fields to exercise individual rules.
func validHorizon() *Horizon {
	return &Horizon{
		ObjectMeta: metav1.ObjectMeta{Name: "test-horizon", Namespace: "default"},
		Spec: HorizonSpec{
			Deployment: DeploymentSpec{Replicas: 3},
			Image: commonv1.ImageSpec{
				Repository: "ghcr.io/c5c3/horizon",
				Tag:        "2026.1",
			},
			Cache: commonv1.CacheSpec{
				ClusterRef: &corev1.LocalObjectReference{Name: "memcached"},
				Backend:    DefaultCacheBackend,
			},
			KeystoneEndpoint: "http://keystone.openstack.svc.cluster.local:5000/v3",
			SecretKeyRef:     commonv1.SecretRefSpec{Name: "horizon-secret-key", Key: "secret-key"},
		},
	}
}

func TestDefault_ZeroValueObject(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := &Horizon{}

	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())

	g.Expect(h.Spec.Deployment.Replicas).To(gomega.Equal(commonv1.DefaultReplicas))
	g.Expect(h.Spec.Deployment.Resources).To(gomega.BeNil())
	g.Expect(h.Spec.Cache.Backend).To(gomega.Equal(DefaultCacheBackend))
	g.Expect(h.Spec.SecretKeyRef.Key).To(gomega.Equal(DefaultSecretKeyKey))
	g.Expect(h.Spec.Logging).NotTo(gomega.BeNil())
	g.Expect(h.Spec.Logging.Format).To(gomega.Equal("text"))
	g.Expect(h.Spec.Logging.Level).To(gomega.Equal("INFO"))
	g.Expect(h.Spec.Logging.Debug).To(gomega.HaveValue(gomega.BeFalse()))
	g.Expect(h.Spec.UWSGI).To(gomega.BeNil(),
		"the uWSGI counts resolve at render time, so the webhook stores no block")
}

// TestDefault_LeavesUWSGICountsUnset pins that the defaulting webhook writes
// neither uWSGI count into a present block, so a stored count is always one an
// owner set.
func TestDefault_LeavesUWSGICountsUnset(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.UWSGI = &UWSGISpec{}

	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())

	g.Expect(h.Spec.UWSGI).To(gomega.Equal(&UWSGISpec{}))
}

// TestValidate_UWSGICountsAccepted pins the counts the webhook admits: no
// block, an unset (zero) count, which the schema answers for when it is an
// explicit zero, and the boundary value 1.
func TestValidate_UWSGICountsAccepted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		uwsgi *UWSGISpec
	}{
		{name: "no block", uwsgi: nil},
		{name: "empty block", uwsgi: &UWSGISpec{}},
		{name: "one process and one thread", uwsgi: &UWSGISpec{Processes: 1, Threads: 1}},
		{name: "threads only", uwsgi: &UWSGISpec{Threads: 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			h := validHorizon()
			h.Spec.UWSGI = tc.uwsgi

			_, err := (&HorizonWebhook{}).ValidateCreate(context.Background(), h)
			g.Expect(err).NotTo(gomega.HaveOccurred())
		})
	}
}

func TestDefault_PreservesExplicitValues(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.Deployment.Replicas = 5
	h.Spec.Cache.Backend = "django.core.cache.backends.locmem.LocMemCache"
	h.Spec.SecretKeyRef.Key = "custom-key"

	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())

	g.Expect(h.Spec.Deployment.Replicas).To(gomega.Equal(int32(5)))
	g.Expect(h.Spec.Cache.Backend).To(gomega.Equal("django.core.cache.backends.locmem.LocMemCache"))
	g.Expect(h.Spec.SecretKeyRef.Key).To(gomega.Equal("custom-key"))
}

// TestDefault_ThenValidate_ZeroValueObject exercises the Default →
// ValidateCreate sequence on a bare &Horizon{} — simulating a caller outside
// the admission pipeline (envtest without the defaulter, CLI preflight) — and
// asserts the remaining rejections are the genuinely required fields, not
// confusing downstream parser errors.
func TestDefault_ThenValidate_ZeroValueObject(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := &Horizon{}

	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())
	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("image"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("keystoneEndpoint"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("secretKeyRef"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("cache"))
}

func TestValidateCreate_ValidSpecAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}

	_, err := w.ValidateCreate(context.Background(), validHorizon())
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestValidateCreate_ImageTagAndDigestAccepted pins the at-least-one image
// rule from the admitting side: a tag beside a digest is admitted, so the tag
// names the release while the digest pins the build.
func TestValidateCreate_ImageTagAndDigestAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.Image.Digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestValidateCreate_ValidExtraConfigKeyAccepted guards against the
// identifier check over-rejecting: a well-formed Django setting name must
// still pass admission.
func TestValidateCreate_ValidExtraConfigKeyAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
		"SESSION_TIMEOUT": {Raw: []byte(`3600`)},
	}

	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

func TestValidateCreate_RejectionTable(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(h *Horizon)
		wantSub string
	}{
		{
			name:    "zero replicas rejected",
			mutate:  func(h *Horizon) { h.Spec.Deployment.Replicas = 0 },
			wantSub: "replicas must be at least 1",
		},
		{
			name:    "image tag and digest both empty rejected",
			mutate:  func(h *Horizon) { h.Spec.Image.Tag = "" },
			wantSub: "at least one of image.tag or image.digest must be set",
		},
		{
			name: "cache clusterRef and servers both set rejected",
			mutate: func(h *Horizon) {
				h.Spec.Cache.Servers = []string{"memcached-0:11211"}
			},
			wantSub: "cache",
		},
		{
			name:    "empty keystoneEndpoint rejected",
			mutate:  func(h *Horizon) { h.Spec.KeystoneEndpoint = "" },
			wantSub: "keystoneEndpoint must be set",
		},
		{
			name:    "non-http keystoneEndpoint rejected",
			mutate:  func(h *Horizon) { h.Spec.KeystoneEndpoint = "ldap://keystone:5000/v3" },
			wantSub: "scheme must be http or https",
		},
		{
			name:    "keystoneEndpoint without host rejected",
			mutate:  func(h *Horizon) { h.Spec.KeystoneEndpoint = "http://" },
			wantSub: "must include a host",
		},
		{
			name:    "empty secretKeyRef name rejected",
			mutate:  func(h *Horizon) { h.Spec.SecretKeyRef.Name = "" },
			wantSub: "secretKeyRef.name must be set",
		},
		{
			name: "SECRET_KEY in extraConfig rejected",
			mutate: func(h *Horizon) {
				h.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
					"SECRET_KEY": {Raw: []byte(`"leak"`)},
				}
			},
			wantSub: "SECRET_KEY is managed via spec.secretKeyRef",
		},
		{
			name: "extraConfig key with newline rejected (code injection)",
			mutate: func(h *Horizon) {
				h.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
					"FOO\nimport os": {Raw: []byte(`"x"`)},
				}
			},
			wantSub: "valid Python identifier",
		},
		{
			name: "extraConfig key with space rejected",
			mutate: func(h *Horizon) {
				h.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
					"bad name": {Raw: []byte(`"x"`)},
				}
			},
			wantSub: "valid Python identifier",
		},
		{
			name: "SECRET_KEY with trailing space rejected (guard evasion)",
			mutate: func(h *Horizon) {
				h.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
					"SECRET_KEY ": {Raw: []byte(`"leak"`)},
				}
			},
			wantSub: "valid Python identifier",
		},
		{
			name: "gateway without hostname rejected",
			mutate: func(h *Horizon) {
				h.Spec.Gateway = &GatewaySpec{ParentRef: GatewayParentRefSpec{Name: "openstack-gw"}}
			},
			wantSub: "hostname must be set",
		},
		{
			name: "gateway without parentRef name rejected",
			mutate: func(h *Horizon) {
				h.Spec.Gateway = &GatewaySpec{Hostname: "horizon.example.com"}
			},
			wantSub: "parentRef.name must be set",
		},
		{
			name: "networkPolicy with empty ingress rejected",
			mutate: func(h *Horizon) {
				h.Spec.NetworkPolicy = &NetworkPolicySpec{}
			},
			wantSub: "at least one ingress source",
		},
		{
			name: "autoscaling minReplicas above maxReplicas rejected",
			mutate: func(h *Horizon) {
				h.Spec.Autoscaling = &AutoscalingSpec{
					MinReplicas:          ptr.To(int32(5)),
					MaxReplicas:          2,
					TargetCPUUtilization: ptr.To(int32(80)),
				}
			},
			wantSub: "minReplicas must not exceed maxReplicas",
		},
		{
			name: "autoscaling implicit minReplicas above maxReplicas rejected",
			mutate: func(h *Horizon) {
				h.Spec.Autoscaling = &AutoscalingSpec{
					MaxReplicas:          2,
					TargetCPUUtilization: ptr.To(int32(80)),
				}
			},
			wantSub: "maxReplicas must be >= spec.deployment.replicas",
		},
		{
			name: "autoscaling without any target rejected",
			mutate: func(h *Horizon) {
				h.Spec.Autoscaling = &AutoscalingSpec{MaxReplicas: 5}
			},
			wantSub: "at least one of targetCPUUtilization or targetMemoryUtilization",
		},
		{
			name: "invalid logging format rejected",
			mutate: func(h *Horizon) {
				h.Spec.Logging = &LoggingSpec{Format: "xml"}
			},
			wantSub: "logging.format",
		},
		{
			name: "invalid per-logger level rejected",
			mutate: func(h *Horizon) {
				h.Spec.Logging = &LoggingSpec{PerLoggerLevels: map[string]string{"django": "TRACE"}}
			},
			wantSub: "level must be one of",
		},
		{
			name: "preStopSleep at grace period rejected",
			mutate: func(h *Horizon) {
				h.Spec.Deployment.TerminationGracePeriodSeconds = ptr.To(int64(30))
				h.Spec.Deployment.PreStopSleepSeconds = ptr.To(int64(30))
			},
			wantSub: "strictly less than terminationGracePeriodSeconds",
		},
		{
			name: "requests above limits rejected",
			mutate: func(h *Horizon) {
				h.Spec.Deployment.Resources = &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
					Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
				}
			},
			wantSub: "request must not exceed limit",
		},
		{
			name: "verticalAutoscaling beside autoscaling rejected",
			mutate: func(h *Horizon) {
				h.Spec.Autoscaling = &AutoscalingSpec{MaxReplicas: 5, TargetCPUUtilization: ptr.To(int32(80))}
				h.Spec.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{UpdateMode: "Off"}
			},
			wantSub: "spec.deployment.verticalAutoscaling: Forbidden: cannot be set while spec.autoscaling scales the same Deployment",
		},
		{
			name: "verticalAutoscaling foreign resource rejected",
			mutate: func(h *Horizon) {
				h.Spec.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{
					UpdateMode: "Off",
					MinAllowed: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
				}
			},
			wantSub: `spec.deployment.verticalAutoscaling.minAllowed[ephemeral-storage]: Unsupported value: "ephemeral-storage"`,
		},
		{
			name: "verticalAutoscaling minAllowed above maxAllowed rejected",
			mutate: func(h *Horizon) {
				h.Spec.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{
					UpdateMode: "Off",
					MinAllowed: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
					MaxAllowed: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				}
			},
			wantSub: `spec.deployment.verticalAutoscaling.minAllowed[cpu]: Invalid value: "2": must not exceed maxAllowed`,
		},
		{
			name: "verticalAutoscaling updateMode outside the enum rejected",
			mutate: func(h *Horizon) {
				h.Spec.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{UpdateMode: "Sometimes"}
			},
			wantSub: `spec.deployment.verticalAutoscaling.updateMode: Unsupported value: "Sometimes"`,
		},
		{
			name: "verticalAutoscaling minReplicas zero rejected",
			mutate: func(h *Horizon) {
				h.Spec.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{UpdateMode: "Auto", MinReplicas: ptr.To(int32(0))}
			},
			wantSub: "spec.deployment.verticalAutoscaling.minReplicas: Invalid value: 0: must be at least 1",
		},
		{
			name:    "image tag below the release floor rejected",
			mutate:  func(h *Horizon) { h.Spec.Image.Tag = "2025.2" },
			wantSub: `spec.image.tag: Invalid value: "2025.2": must be 2026.1 or later`,
		},
		{
			name: "podDisruptionBudget with both fields rejected",
			mutate: func(h *Horizon) {
				h.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(1)), MaxUnavailable: ptr.To(intstr.FromInt32(1))}
			},
			wantSub: `spec.podDisruptionBudget: Invalid value: {"minAvailable":1,"maxUnavailable":1}: exactly one of minAvailable or maxUnavailable must be set`,
		},
		{
			name: "empty podDisruptionBudget rejected",
			mutate: func(h *Horizon) {
				h.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{}
			},
			wantSub: `spec.podDisruptionBudget: Invalid value: {}: exactly one of minAvailable or maxUnavailable must be set`,
		},
		{
			name: "malformed podDisruptionBudget value rejected",
			mutate: func(h *Horizon) {
				h.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromString("half"))}
			},
			wantSub: `spec.podDisruptionBudget.maxUnavailable: Invalid value: "half": must be a non-negative integer or a percentage from 0% to 100%`,
		},
		{
			name: "podDisruptionBudget blocking drains at the replica count rejected",
			mutate: func(h *Horizon) {
				h.Spec.Deployment.Replicas = 3
				h.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(3))}
			},
			wantSub: `spec.podDisruptionBudget.minAvailable: Invalid value: "3": allows no voluntary eviction at a lower replica bound of 3`,
		},
		{
			name: "podDisruptionBudget blocking drains at the HPA minimum rejected",
			mutate: func(h *Horizon) {
				h.Spec.Autoscaling = &AutoscalingSpec{MinReplicas: ptr.To(int32(1)), MaxReplicas: 5, TargetCPUUtilization: ptr.To(int32(80))}
				h.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(1))}
			},
			wantSub: `spec.podDisruptionBudget.minAvailable: Invalid value: "1": allows no voluntary eviction at a lower replica bound of 1`,
		},
		{
			name:    "session backend outside the enum rejected",
			mutate:  func(h *Horizon) { h.Spec.Session = &SessionSpec{Backend: "Database"} },
			wantSub: `spec.session.backend: Unsupported value: "Database"`,
		},
		{
			name: "session block with extraConfig SESSION_ENGINE rejected",
			mutate: func(h *Horizon) {
				h.Spec.Session = &SessionSpec{Backend: SessionBackendSignedCookies}
				h.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
					SettingSessionEngine: {Raw: []byte(`"django.contrib.sessions.backends.cache"`)},
				}
			},
			wantSub: "spec.extraConfig[SESSION_ENGINE]: Forbidden: SESSION_ENGINE is managed via spec.session",
		},
		{
			name: "cache sessions with extraConfig CACHES rejected",
			mutate: func(h *Horizon) {
				h.Spec.Session = &SessionSpec{Backend: SessionBackendCache}
				h.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
					SettingCaches: {Raw: []byte(`{"default": {"BACKEND": "django.core.cache.backends.locmem.LocMemCache"}}`)},
				}
			},
			wantSub: "spec.extraConfig[CACHES]: Forbidden: CACHES must not be set in extraConfig while spec.session.backend is Cache",
		},
		{
			name: "cache sessions with extraConfig SESSION_CACHE_ALIAS rejected",
			mutate: func(h *Horizon) {
				h.Spec.Session = &SessionSpec{Backend: SessionBackendCache}
				h.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
					SettingSessionCacheAlias: {Raw: []byte(`"default"`)},
				}
			},
			wantSub: "spec.extraConfig[SESSION_CACHE_ALIAS]: Forbidden: SESSION_CACHE_ALIAS is managed via spec.session",
		},
		{
			name: "cache sessions on a per-process cache backend rejected",
			mutate: func(h *Horizon) {
				h.Spec.Session = &SessionSpec{Backend: SessionBackendCache}
				h.Spec.Cache.Backend = "django.core.cache.backends.locmem.LocMemCache"
			},
			wantSub: `spec.session.backend: Invalid value: "Cache": requires the cache backend`,
		},
		{
			name:    "negative uwsgi processes rejected",
			mutate:  func(h *Horizon) { h.Spec.UWSGI = &UWSGISpec{Processes: -1} },
			wantSub: "spec.uwsgi.processes: Invalid value: -1: processes must be at least 1 when set",
		},
		{
			name:    "negative uwsgi threads rejected",
			mutate:  func(h *Horizon) { h.Spec.UWSGI = &UWSGISpec{Threads: -1} },
			wantSub: "spec.uwsgi.threads: Invalid value: -1: threads must be at least 1 when set",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &HorizonWebhook{}
			h := validHorizon()
			tc.mutate(h)

			_, err := w.ValidateCreate(context.Background(), h)
			g.Expect(err).To(gomega.HaveOccurred())
			g.Expect(err.Error()).To(gomega.ContainSubstring(tc.wantSub))
		})
	}
}

// A podDisruptionBudget that allows one voluntary eviction at the lower
// replica bound is admitted, and so is a Horizon without one.
func TestHorizonValidate_PodDisruptionBudgetAccepted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replicas int32
		budget   *commonv1.PodDisruptionBudgetSpec
	}{
		{name: "maxUnavailable 1 at one replica", replicas: 1, budget: &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1))}},
		{name: "maxUnavailable 1 at three replicas", replicas: 3, budget: &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromInt32(1))}},
		{name: "minAvailable 2 at three replicas", replicas: 3, budget: &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(2))}},
		{name: "no budget", replicas: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			obj := validHorizon()
			obj.Spec.Deployment.Replicas = tc.replicas
			obj.Spec.PodDisruptionBudget = tc.budget

			_, err := (&HorizonWebhook{}).ValidateCreate(context.Background(), obj)
			g.Expect(err).NotTo(gomega.HaveOccurred())
		})
	}
}

// Lowering the replica count below what a stored budget tolerates is rejected
// in the same update, so the budget never blocks a drain.
func TestHorizonValidateUpdate_ReplicasBelowPodDisruptionBudget(t *testing.T) {
	g := gomega.NewWithT(t)
	oldObj := validHorizon()
	oldObj.Spec.Deployment.Replicas = 3
	oldObj.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(2))}
	newObj := oldObj.DeepCopy()
	newObj.Spec.Deployment.Replicas = 1

	_, err := (&HorizonWebhook{}).ValidateUpdate(context.Background(), oldObj, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring(`spec.podDisruptionBudget.minAvailable: Invalid value: "2": allows no voluntary eviction at a lower replica bound of 1`))
}

// TestValidate_ImageTagReleaseFloor pins the release floor on spec.image.tag,
// the only release a Horizon carries: a tag at or above 2026.1, with or without
// a suffix, and a digest-only image are admitted on create; an update that
// keeps a tag below the floor is admitted with one warning; a change of the tag
// to a release below the floor is rejected.
func TestValidate_ImageTagReleaseFloor(t *testing.T) {
	w := &HorizonWebhook{}

	for _, tag := range []string{"2026.1", "2026.1-upgraded", "2026.2"} {
		t.Run("create with tag "+tag+" accepted", func(t *testing.T) {
			g := gomega.NewWithT(t)
			h := validHorizon()
			h.Spec.Image.Tag = tag
			warnings, err := w.ValidateCreate(context.Background(), h)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(warnings).To(gomega.BeEmpty())
		})
	}

	t.Run("create with a digest-only image accepted", func(t *testing.T) {
		g := gomega.NewWithT(t)
		h := validHorizon()
		h.Spec.Image.Tag = ""
		h.Spec.Image.Digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		_, err := w.ValidateCreate(context.Background(), h)
		g.Expect(err).NotTo(gomega.HaveOccurred())
	})

	t.Run("create with a tag below the floor beside a digest rejected", func(t *testing.T) {
		g := gomega.NewWithT(t)
		h := validHorizon()
		h.Spec.Image.Tag = "2025.2"
		h.Spec.Image.Digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		_, err := w.ValidateCreate(context.Background(), h)
		g.Expect(err).To(gomega.HaveOccurred())
		g.Expect(err.Error()).To(gomega.ContainSubstring("spec.image.tag"))
		g.Expect(err.Error()).To(gomega.ContainSubstring("2026.1 or later"))
	})

	t.Run("update keeping a tag below the floor warns", func(t *testing.T) {
		g := gomega.NewWithT(t)
		oldObj := validHorizon()
		oldObj.Spec.Image.Tag = "2025.2"
		newObj := oldObj.DeepCopy()
		warnings, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(warnings).To(gomega.HaveExactElements(gomega.ContainSubstring("below 2026.1")))
	})

	t.Run("update to a tag below the floor rejected", func(t *testing.T) {
		g := gomega.NewWithT(t)
		oldObj := validHorizon()
		newObj := oldObj.DeepCopy()
		newObj.Spec.Image.Tag = "2025.2"
		_, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
		g.Expect(err).To(gomega.HaveOccurred())
		g.Expect(err.Error()).To(gomega.ContainSubstring("spec.image.tag"))
		g.Expect(err.Error()).To(gomega.ContainSubstring("2026.1 or later"))
	})
}

// TestValidateCreate_RunsAllValidations breaks every independently breakable
// rule at once and asserts error accumulation (no short-circuiting): each
// field name must surface in the single aggregated admission error.
func TestValidateCreate_RunsAllValidations(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.Deployment.Replicas = 0
	h.Spec.Image.Tag = ""
	h.Spec.Cache.Servers = []string{"memcached-0:11211"}
	h.Spec.KeystoneEndpoint = "ftp://keystone"
	h.Spec.SecretKeyRef.Name = ""
	h.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
		"SECRET_KEY": {Raw: []byte(`"x"`)},
		"bad name":   {Raw: []byte(`"y"`)},
		// Collides with the typed spec.websso / spec.multiDomain blocks set
		// below, so both extraConfig-collision guards participate.
		SettingWebSSOChoices:             {Raw: []byte(`[]`)},
		SettingMultiDomainDomainDropdown: {Raw: []byte(`true`)},
	}
	h.Spec.Gateway = &GatewaySpec{}
	h.Spec.NetworkPolicy = &NetworkPolicySpec{}
	// Break secretStoreRef — unknown kind so validation.SecretStoreRef fires.
	h.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{
		Kind: commonv1.SecretStoreRefKind("Bogus"), Name: "some-store",
	}
	h.Spec.Autoscaling = &AutoscalingSpec{MaxReplicas: 0}
	h.Spec.Logging = &LoggingSpec{Format: "xml", PerLoggerLevels: map[string]string{"django": "TRACE"}}
	// Break websso on every hook: a duplicate choice id, an initialChoice and
	// an idpMapping key that name no declared choice, and a non-URL
	// keystoneURL. Every new websso validation hook must participate in the
	// aggregated error so a future short-circuit is caught here.
	h.Spec.WebSSO = &WebSSOSpec{
		Enabled: true,
		Choices: []WebSSOChoice{
			{ID: "keycloak_openid", Label: "Keycloak"},
			{ID: "keycloak_openid", Label: "Keycloak again"},
		},
		IDPMapping:    map[string]WebSSOIDPTarget{"unknown_choice": {IdentityProvider: "kc", Protocol: "openid"}},
		InitialChoice: "not-a-choice",
		KeystoneURL:   "ftp://keystone.example.com/v3",
	}
	// Break multiDomain: dropdown enabled without multi-domain support, and a
	// duplicate domain name.
	h.Spec.MultiDomain = &MultiDomainSpec{
		Enabled:        false,
		DomainDropdown: true,
		DomainChoices: []DomainChoice{
			{Name: "planetexpress", Label: "Planet Express"},
			{Name: "planetexpress", Label: "Planet Express again"},
		},
	}

	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).To(gomega.HaveOccurred())
	for _, sub := range []string{
		"replicas must be at least 1",
		"at least one of image.tag or image.digest",
		"cache",
		"scheme must be http or https",
		"secretKeyRef.name must be set",
		"SECRET_KEY is managed via spec.secretKeyRef",
		"valid Python identifier",
		"hostname must be set",
		"parentRef.name must be set",
		"at least one ingress source",
		"secretStoreRef",
		"maxReplicas must be at least 1",
		"logging.format",
		"level must be one of",
		// Every websso and multiDomain validation path must participate.
		"websso.choices[1].id",
		"websso.initialChoice",
		"websso.idpMapping[unknown_choice]",
		"websso.keystoneURL",
		"multiDomain.domainDropdown",
		"multiDomain.domainChoices[1].name",
		"WEBSSO_CHOICES is managed via spec.websso",
		"OPENSTACK_KEYSTONE_DOMAIN_DROPDOWN is managed via spec.multiDomain",
	} {
		g.Expect(err.Error()).To(gomega.ContainSubstring(sub),
			"aggregated error must contain %q", sub)
	}
}

// TestDefault_WebSSOPrependsCredentialsChoice pins the credentials fallback:
// enabling SSO must never lock out local accounts, so the defaulter prepends
// the credentials choice and preselects it.
func TestDefault_WebSSOPrependsCredentialsChoice(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.WebSSO = &WebSSOSpec{
		Enabled: true,
		Choices: []WebSSOChoice{{ID: "keycloak_openid", Label: "Keycloak"}},
	}

	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())
	g.Expect(h.Spec.WebSSO.Choices).To(gomega.Equal([]WebSSOChoice{
		{ID: DefaultWebSSOLocalChoiceID, Label: DefaultWebSSOLocalChoiceLabel},
		{ID: "keycloak_openid", Label: "Keycloak"},
	}))
	g.Expect(h.Spec.WebSSO.InitialChoice).To(gomega.Equal(DefaultWebSSOLocalChoiceID))
}

// TestDefault_WebSSOKeepsExplicitCredentialsChoiceAndInitialChoice guards
// idempotency: a second admission pass must not duplicate the fallback or
// overwrite an operator's explicit initialChoice.
func TestDefault_WebSSOKeepsExplicitCredentialsChoiceAndInitialChoice(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.WebSSO = &WebSSOSpec{
		Enabled: true,
		Choices: []WebSSOChoice{
			{ID: "keycloak_openid", Label: "Keycloak"},
			{ID: DefaultWebSSOLocalChoiceID, Label: "Local"},
		},
		InitialChoice: "keycloak_openid",
	}

	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())
	g.Expect(h.Spec.WebSSO.Choices).To(gomega.HaveLen(2))
	g.Expect(h.Spec.WebSSO.InitialChoice).To(gomega.Equal("keycloak_openid"))
}

// TestDefault_WebSSODisabledIsUntouched ensures a disabled (or absent) block
// stays inert, so the renderer keeps emitting nothing at all.
func TestDefault_WebSSODisabledIsUntouched(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}

	h := validHorizon()
	h.Spec.WebSSO = &WebSSOSpec{Enabled: false}
	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())
	g.Expect(h.Spec.WebSSO.Choices).To(gomega.BeEmpty())
	g.Expect(h.Spec.WebSSO.InitialChoice).To(gomega.BeEmpty())

	h = validHorizon()
	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())
	g.Expect(h.Spec.WebSSO).To(gomega.BeNil())
	g.Expect(h.Spec.MultiDomain).To(gomega.BeNil())
}

// TestDefault_MultiDomainDefaultsDefaultDomain covers the enabled path; a
// disabled block must keep an empty defaultDomain.
func TestDefault_MultiDomainDefaultsDefaultDomain(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}

	h := validHorizon()
	h.Spec.MultiDomain = &MultiDomainSpec{Enabled: true}
	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())
	g.Expect(h.Spec.MultiDomain.DefaultDomain).To(gomega.Equal(DefaultMultiDomainDefaultDomain))

	h = validHorizon()
	h.Spec.MultiDomain = &MultiDomainSpec{Enabled: false}
	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())
	g.Expect(h.Spec.MultiDomain.DefaultDomain).To(gomega.BeEmpty())
}

// TestValidate_WebSSOEnabledRequiresChoices covers the webhook-bypassed CR
// (envtest, direct etcd write) where the defaulter never ran.
func TestValidate_WebSSOEnabledRequiresChoices(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.WebSSO = &WebSSOSpec{Enabled: true}

	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("at least one choice must be declared"))
}

// TestDefault_ThenValidate_WebSSOEnabledRequiresChoices reproduces the real
// admission order: mutating admission runs first, then the CEL rules and the
// validating webhook see whatever it wrote. A defaulter that prepended the
// credentials fallback onto an empty list would hand both gates a one-element
// list and the requirement would never fire.
func TestDefault_ThenValidate_WebSSOEnabledRequiresChoices(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.WebSSO = &WebSSOSpec{Enabled: true}

	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())
	g.Expect(h.Spec.WebSSO.Choices).To(gomega.BeEmpty(),
		"an invalid CR must not be defaulted into a valid one")

	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("at least one choice must be declared"))
}

// TestDefault_WebSSORejectsChoicesOverflowingThePrepend pins the MaxItems
// arithmetic: mutating admission runs before schema validation, so a list the
// prepend would grow past the bound must be rejected here — naming the count
// the operator submitted — rather than by the API server naming count+1.
func TestDefault_WebSSORejectsChoicesOverflowingThePrepend(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}

	choices := make([]WebSSOChoice, 0, maxWebSSOChoices)
	for i := 0; i < maxWebSSOChoices; i++ {
		choices = append(choices, WebSSOChoice{
			ID:    fmt.Sprintf("idp-%d", i),
			Label: fmt.Sprintf("IdP %d", i),
		})
	}

	h := validHorizon()
	h.Spec.WebSSO = &WebSSOSpec{Enabled: true, Choices: choices}
	err := w.Default(context.Background(), h)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("spec.websso.choices"))
	g.Expect(err.Error()).To(gomega.ContainSubstring(fmt.Sprintf("must have at most %d entries", maxWebSSOChoices-1)))
	g.Expect(h.Spec.WebSSO.Choices).To(gomega.HaveLen(maxWebSSOChoices), "the rejected list must not be mutated")

	// The same count WITH the credentials fallback already declared needs no
	// prepend, so it stays within the bound and is accepted.
	h = validHorizon()
	h.Spec.WebSSO = &WebSSOSpec{
		Enabled: true,
		Choices: append([]WebSSOChoice{{ID: DefaultWebSSOLocalChoiceID, Label: DefaultWebSSOLocalChoiceLabel}},
			choices[1:]...),
	}
	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())
	g.Expect(h.Spec.WebSSO.Choices).To(gomega.HaveLen(maxWebSSOChoices))

	// One below the bound still leaves room for the prepend.
	h = validHorizon()
	h.Spec.WebSSO = &WebSSOSpec{Enabled: true, Choices: choices[1:]}
	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())
	g.Expect(h.Spec.WebSSO.Choices).To(gomega.HaveLen(maxWebSSOChoices))
	g.Expect(h.Spec.WebSSO.Choices[0].ID).To(gomega.Equal(DefaultWebSSOLocalChoiceID))
}

// TestValidate_MultiDomainDropdownRequiresChoices covers the dropdown that
// would render an empty select.
func TestValidate_MultiDomainDropdownRequiresChoices(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.MultiDomain = &MultiDomainSpec{Enabled: true, DomainDropdown: true}

	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("at least one domain choice must be declared"))
}

// TestValidateMultiDomain pins the exported validator the ControlPlane webhook
// delegates to: a nil block is valid, and each rule reports under the path the
// caller supplies rather than under the Horizon's own spec.multiDomain.
func TestValidateMultiDomain(t *testing.T) {
	fldPath := field.NewPath("spec", "services", "horizon", "multiDomain")
	tests := []struct {
		name      string
		md        *MultiDomainSpec
		wantType  field.ErrorType
		wantField string
	}{
		{name: "nil block", md: nil},
		{
			name: "enabled dropdown with distinct choices",
			md: &MultiDomainSpec{Enabled: true, DomainDropdown: true, DomainChoices: []DomainChoice{
				{Name: "Default", Label: "Default"},
				{Name: "playground", Label: "Playground"},
			}},
		},
		{
			name:      "dropdown without enabled",
			md:        &MultiDomainSpec{DomainDropdown: true, DomainChoices: []DomainChoice{{Name: "Default", Label: "Default"}}},
			wantType:  field.ErrorTypeForbidden,
			wantField: "spec.services.horizon.multiDomain.domainDropdown",
		},
		{
			name:      "dropdown without choices",
			md:        &MultiDomainSpec{Enabled: true, DomainDropdown: true},
			wantType:  field.ErrorTypeRequired,
			wantField: "spec.services.horizon.multiDomain.domainChoices",
		},
		{
			name: "duplicate choice name",
			md: &MultiDomainSpec{Enabled: true, DomainDropdown: true, DomainChoices: []DomainChoice{
				{Name: "Default", Label: "Default"},
				{Name: "Default", Label: "Default again"},
			}},
			wantType:  field.ErrorTypeDuplicate,
			wantField: "spec.services.horizon.multiDomain.domainChoices[1].name",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)

			errs := ValidateMultiDomain(fldPath, tc.md)

			if tc.wantField == "" {
				g.Expect(errs).To(gomega.BeEmpty())
				return
			}
			g.Expect(errs).To(gomega.HaveLen(1))
			g.Expect(errs[0].Type).To(gomega.Equal(tc.wantType))
			g.Expect(errs[0].Field).To(gomega.Equal(tc.wantField))
		})
	}
}

// TestValidateSession pins the exported validator the ControlPlane webhook and
// the renderer's backstop delegate to. The admitted rows cover every value the
// rules must leave alone: a nil block, both backends, an empty or a nil
// extraConfig, the overrides SignedCookies keeps admitting, and the
// SESSION_ENGINE override of a CR without the block.
func TestValidateSession(t *testing.T) {
	sessionPath := field.NewPath("spec", "session")
	extraConfigPath := field.NewPath("spec", "extraConfig")
	const locMem = "django.core.cache.backends.locmem.LocMemCache"
	extra := func(keys ...string) map[string]apiextensionsv1.JSON {
		m := make(map[string]apiextensionsv1.JSON, len(keys))
		for _, k := range keys {
			m[k] = apiextensionsv1.JSON{Raw: []byte(`"x"`)}
		}
		return m
	}
	signed := &SessionSpec{Backend: SessionBackendSignedCookies}
	cached := &SessionSpec{Backend: SessionBackendCache}

	tests := []struct {
		name         string
		session      *SessionSpec
		cacheBackend string
		extraConfig  map[string]apiextensionsv1.JSON
		wantType     field.ErrorType
		wantField    string
	}{
		{name: "nil block", session: nil, cacheBackend: DefaultCacheBackend},
		{name: "SignedCookies", session: signed, cacheBackend: DefaultCacheBackend},
		{name: "Cache with the default cache backend", session: cached, cacheBackend: DefaultCacheBackend},
		{name: "Cache with an empty cache backend", session: cached, cacheBackend: ""},
		{name: "Cache with a nil extraConfig", session: cached, cacheBackend: DefaultCacheBackend, extraConfig: nil},
		{name: "Cache with an empty extraConfig", session: cached, cacheBackend: DefaultCacheBackend, extraConfig: extra()},
		{name: "SignedCookies with extraConfig CACHES", session: signed, cacheBackend: DefaultCacheBackend, extraConfig: extra(SettingCaches)},
		{name: "SignedCookies with extraConfig SESSION_CACHE_ALIAS", session: signed, cacheBackend: DefaultCacheBackend, extraConfig: extra(SettingSessionCacheAlias)},
		{name: "SignedCookies with the LocMemCache backend", session: signed, cacheBackend: locMem},
		{name: "nil block with extraConfig SESSION_ENGINE", session: nil, cacheBackend: locMem, extraConfig: extra(SettingSessionEngine, SettingCaches)},
		{
			name:     "backend Database",
			session:  &SessionSpec{Backend: "Database"},
			wantType: field.ErrorTypeNotSupported, wantField: "spec.session.backend",
		},
		{
			name:     "empty backend",
			session:  &SessionSpec{},
			wantType: field.ErrorTypeNotSupported, wantField: "spec.session.backend",
		},
		{
			name: "SignedCookies with extraConfig SESSION_ENGINE", session: signed, extraConfig: extra(SettingSessionEngine),
			wantType: field.ErrorTypeForbidden, wantField: "spec.extraConfig[SESSION_ENGINE]",
		},
		{
			name: "Cache with extraConfig SESSION_ENGINE", session: cached, extraConfig: extra(SettingSessionEngine),
			wantType: field.ErrorTypeForbidden, wantField: "spec.extraConfig[SESSION_ENGINE]",
		},
		{
			name: "Cache with extraConfig SESSION_CACHE_ALIAS", session: cached, extraConfig: extra(SettingSessionCacheAlias),
			wantType: field.ErrorTypeForbidden, wantField: "spec.extraConfig[SESSION_CACHE_ALIAS]",
		},
		{
			name: "Cache with extraConfig CACHES", session: cached, extraConfig: extra(SettingCaches),
			wantType: field.ErrorTypeForbidden, wantField: "spec.extraConfig[CACHES]",
		},
		{
			name: "Cache with the LocMemCache backend", session: cached, cacheBackend: locMem,
			wantType: field.ErrorTypeInvalid, wantField: "spec.session.backend",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)

			errs := ValidateSession(sessionPath, extraConfigPath, tc.session, tc.cacheBackend, tc.extraConfig)

			if tc.wantField == "" {
				g.Expect(errs).To(gomega.BeEmpty())
				return
			}
			g.Expect(errs).To(gomega.HaveLen(1))
			g.Expect(errs[0].Type).To(gomega.Equal(tc.wantType))
			g.Expect(errs[0].Field).To(gomega.Equal(tc.wantField))
		})
	}

	t.Run("every Cache rule is reported in one call", func(t *testing.T) {
		g := gomega.NewWithT(t)

		errs := ValidateSession(sessionPath, extraConfigPath, cached, locMem,
			extra(SettingSessionEngine, SettingSessionCacheAlias, SettingCaches))

		g.Expect(errs).To(gomega.HaveLen(4))
		fields := make([]string, 0, len(errs))
		for _, e := range errs {
			fields = append(fields, e.Field)
		}
		g.Expect(fields).To(gomega.ConsistOf(
			"spec.extraConfig[SESSION_ENGINE]",
			"spec.extraConfig[SESSION_CACHE_ALIAS]",
			"spec.extraConfig[CACHES]",
			"spec.session.backend",
		))
	})

	t.Run("the caller's paths name the errors", func(t *testing.T) {
		g := gomega.NewWithT(t)
		hz := field.NewPath("spec", "services", "horizon")

		errs := ValidateSession(hz.Child("session"), hz.Child("extraConfig"), signed, DefaultCacheBackend,
			extra(SettingSessionEngine))

		g.Expect(errs).To(gomega.HaveLen(1))
		g.Expect(errs[0].Field).To(gomega.Equal("spec.services.horizon.extraConfig[SESSION_ENGINE]"))
		g.Expect(errs[0].Detail).To(gomega.ContainSubstring("is managed via spec.services.horizon.session"))
	})
}

// TestValidateUpdate_SessionCollision covers a stored CR that predates the
// session block: adding the block is rejected while its extraConfig still
// carries SESSION_ENGINE, and admitted once the override is removed.
func TestValidateUpdate_SessionCollision(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	oldObj := validHorizon()
	oldObj.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
		SettingSessionEngine: {Raw: []byte(`"django.contrib.sessions.backends.cache"`)},
	}

	newObj := oldObj.DeepCopy()
	newObj.Spec.Session = &SessionSpec{Backend: SessionBackendCache}
	_, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("spec.extraConfig[SESSION_ENGINE]: Forbidden: SESSION_ENGINE is managed via spec.session"))

	newObj.Spec.ExtraConfig = nil
	_, err = w.ValidateUpdate(context.Background(), oldObj, newObj)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestDefault_SessionUntouched pins that the defaulter writes no session block:
// a stored CR without one keeps none, so the renderer resolves it to signed
// cookies.
func TestDefault_SessionUntouched(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}

	h := validHorizon()
	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())
	g.Expect(h.Spec.Session).To(gomega.BeNil())

	h = validHorizon()
	h.Spec.Session = &SessionSpec{Backend: SessionBackendCache}
	g.Expect(w.Default(context.Background(), h)).To(gomega.Succeed())
	g.Expect(h.Spec.Session).To(gomega.Equal(&SessionSpec{Backend: SessionBackendCache}))
}

// TestValidate_WebSSOAcceptsFullyMappedBlock pins the happy path so the
// defense-in-depth checks cannot drift into rejecting a valid projection —
// this is exactly the shape the ControlPlane operator projects.
func TestValidate_WebSSOAcceptsFullyMappedBlock(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.WebSSO = &WebSSOSpec{
		Enabled: true,
		Choices: []WebSSOChoice{
			{ID: DefaultWebSSOLocalChoiceID, Label: DefaultWebSSOLocalChoiceLabel},
			{ID: "keycloak_openid", Label: "keycloak"},
		},
		IDPMapping:    map[string]WebSSOIDPTarget{"keycloak_openid": {IdentityProvider: "keycloak", Protocol: "openid"}},
		InitialChoice: DefaultWebSSOLocalChoiceID,
		KeystoneURL:   "https://keystone.127-0-0-1.nip.io/v3",
	}
	h.Spec.MultiDomain = &MultiDomainSpec{
		Enabled:        true,
		DefaultDomain:  DefaultMultiDomainDefaultDomain,
		DomainDropdown: true,
		DomainChoices: []DomainChoice{
			{Name: "Default", Label: "Default"},
			{Name: "planetexpress", Label: "planetexpress"},
		},
	}

	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestValidate_ExtraConfigWebSSOAloneIsAllowed pins the escape hatch: the
// collision guard must only fire when the typed block is ALSO set, so a CR
// that predates the typed field keeps validating.
func TestValidate_ExtraConfigWebSSOAloneIsAllowed(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.ExtraConfig = map[string]apiextensionsv1.JSON{
		SettingWebSSOEnabled:      {Raw: []byte(`true`)},
		SettingMultiDomainSupport: {Raw: []byte(`true`)},
	}

	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

func TestValidateUpdate_ValidatesNewObject(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	oldObj := validHorizon()
	newObj := validHorizon()
	newObj.Spec.KeystoneEndpoint = "not-a-url"

	_, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("keystoneEndpoint"))
}

func TestValidateDelete_AlwaysAccepts(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	_, err := w.ValidateDelete(context.Background(), validHorizon())
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

func TestValidateKeystoneEndpoint_HTTPSAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.KeystoneEndpoint = "https://keystone.127-0-0-1.nip.io/v3"

	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestErrorMessagesStartLowercase spot-checks that webhook messages follow
// the Go error-string convention used across the aggregated admission error.
func TestErrorMessagesStartLowercase(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.KeystoneEndpoint = ""

	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(strings.Contains(err.Error(), "keystoneEndpoint must be set")).To(gomega.BeTrue())

	h = validHorizon()
	h.Spec.UWSGI = &UWSGISpec{Processes: -1, Threads: -1}
	_, err = w.ValidateCreate(context.Background(), h)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring(": processes must be at least 1 when set"))
	g.Expect(err.Error()).To(gomega.ContainSubstring(": threads must be at least 1 when set"))
}

// TestValidate_SecretStoreRef covers the secretStoreRef defense-in-depth checks
// in isolation: a nil ref (default cluster store) and valid cluster/namespaced
// refs pass, while an empty name or an unknown kind is rejected.
func TestValidate_SecretStoreRef(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}

	// nil ref: valid.
	h := validHorizon()
	h.Spec.SecretStoreRef = nil
	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	// valid namespaced ref.
	h = validHorizon()
	h.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{
		Kind: commonv1.SecretStoreKindNamespaced, Name: "openbao-tenant-store",
	}
	_, err = w.ValidateCreate(context.Background(), h)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	// empty name: rejected.
	h = validHorizon()
	h.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{Kind: commonv1.SecretStoreKindNamespaced}
	_, err = w.ValidateCreate(context.Background(), h)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("secretStoreRef"))

	// unknown kind: rejected.
	h = validHorizon()
	h.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{
		Kind: commonv1.SecretStoreRefKind("Bogus"), Name: "some-store",
	}
	_, err = w.ValidateCreate(context.Background(), h)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("secretStoreRef"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("kind"))
}

// --- spec.targetClusterRef (multicluster routing) ---

// TestHorizonValidateUpdate_TargetClusterRefAddedRejected covers the presence
// flip upwards: the children of a CR created without a target cluster live on
// the management cluster, so naming one afterwards is rejected.
func TestHorizonValidateUpdate_TargetClusterRefAddedRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	oldObj := validHorizon()
	newObj := validHorizon()
	newObj.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}

	_, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("targetClusterRef is immutable"))
}

// TestHorizonValidateUpdate_TargetClusterRefRemovedRejected covers the presence
// flip downwards: dropping the ref would strand the children on the cluster it
// named.
func TestHorizonValidateUpdate_TargetClusterRefRemovedRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	oldObj := validHorizon()
	oldObj.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}
	newObj := validHorizon()

	_, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("targetClusterRef is immutable"))
}

// TestHorizonValidateUpdate_TargetClusterRefChangedRejected covers a rename,
// which would re-point the reconciler at a cluster that holds none of the
// children.
func TestHorizonValidateUpdate_TargetClusterRefChangedRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	oldObj := validHorizon()
	oldObj.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}
	newObj := validHorizon()
	newObj.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-2"}

	_, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("targetClusterRef is immutable"))
}

// TestHorizonValidateUpdate_TargetClusterRefUnchangedAccepted proves the check
// freezes only the ref: an unrelated edit on a CR that names a target cluster
// still passes.
func TestHorizonValidateUpdate_TargetClusterRefUnchangedAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	oldObj := validHorizon()
	oldObj.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}
	newObj := oldObj.DeepCopy()
	newObj.Spec.Deployment.Replicas = 2

	_, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestHorizonValidateCreate_EmptyTargetClusterRefNameRejected is the
// defense-in-depth twin of the MinLength marker: a present ref must name a
// cluster.
func TestHorizonValidateCreate_EmptyTargetClusterRefNameRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	h := validHorizon()
	h.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: ""}

	_, err := w.ValidateCreate(context.Background(), h)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("targetClusterRef.name"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("target cluster name must be set"))
}

// --- Node placement validation ---

func TestHorizonValidate_NodePlacementRejected(t *testing.T) {
	for _, block := range []struct {
		name       string
		deployment func(o *Horizon) *commonv1.DeploymentSpec
		path       string
	}{
		{name: "spec.deployment", deployment: func(o *Horizon) *commonv1.DeploymentSpec { return &o.Spec.Deployment }, path: "spec.deployment"},
	} {
		for _, tc := range []struct {
			name   string
			mutate func(d *commonv1.DeploymentSpec)
			want   string
		}{
			{
				name:   "node selector key",
				mutate: func(d *commonv1.DeploymentSpec) { d.NodeSelector = map[string]string{"bad key": "x"} },
				want:   block.path + ".nodeSelector: Invalid value",
			},
			{
				name: "toleration without key or Exists",
				mutate: func(d *commonv1.DeploymentSpec) {
					d.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpEqual}}
				},
				want: block.path + ".tolerations[0].operator: Invalid value",
			},
		} {
			t.Run(block.name+"/"+tc.name, func(t *testing.T) {
				g := gomega.NewWithT(t)
				o := validHorizon()
				tc.mutate(block.deployment(o))

				_, err := (&HorizonWebhook{}).ValidateCreate(context.Background(), o)
				g.Expect(err).To(gomega.HaveOccurred())
				g.Expect(err.Error()).To(gomega.ContainSubstring(tc.want))
			})
		}
	}
}

// TestHorizonValidate_AutoscalingTargetNeedsAPositiveRequest pins the HPA
// request check: the HorizontalPodAutoscaler divides the pods' usage by the
// sum of their containers' requests, so a zero CPU request under a CPU target
// is rejected at its field path, and the same CR without it is admitted.
func TestHorizonValidate_AutoscalingTargetNeedsAPositiveRequest(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	withTarget := func() *Horizon {
		o := validHorizon()
		o.Spec.Autoscaling = &AutoscalingSpec{
			MinReplicas:          ptr.To(int32(1)),
			MaxReplicas:          5,
			TargetCPUUtilization: ptr.To(int32(80)),
		}
		return o
	}

	o := withTarget()
	o.Spec.Deployment.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")},
	}
	_, err := w.ValidateCreate(context.Background(), o)
	g.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue(), "%v", err)
	g.Expect(err.Error()).To(gomega.ContainSubstring("spec.deployment.resources.requests.cpu"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("cpu request must be greater than zero"))

	_, err = w.ValidateCreate(context.Background(), withTarget())
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestHorizonValidate_AutoscalingTargetsAndBehavior pins the target and behavior
// checks. A CPU target above 100 is admitted, since a container without a CPU
// limit may use more CPU than it requests; a zero target is rejected at the
// lower bound. A memory target above 100 is rejected while no container of the
// API pod names a memory limit above its request, because the render-time
// default makes request and limit equal. A scale-down window above 3600 s is
// rejected at its path.
func TestHorizonValidate_AutoscalingTargetsAndBehavior(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &HorizonWebhook{}
	with := func(a *AutoscalingSpec) *Horizon {
		o := validHorizon()
		o.Spec.Deployment.Resources = nil
		a.MinReplicas = ptr.To(int32(1))
		a.MaxReplicas = 5
		o.Spec.Autoscaling = a
		return o
	}

	_, err := w.ValidateCreate(context.Background(), with(&AutoscalingSpec{TargetCPUUtilization: ptr.To(int32(150))}))
	g.Expect(err).NotTo(gomega.HaveOccurred())

	_, err = w.ValidateCreate(context.Background(), with(&AutoscalingSpec{TargetCPUUtilization: ptr.To(int32(0))}))
	g.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue(), "%v", err)
	g.Expect(err.Error()).To(gomega.ContainSubstring("targetCPUUtilization must be at least 1"))

	o := with(&AutoscalingSpec{TargetMemoryUtilization: ptr.To(int32(150))})
	_, err = w.ValidateCreate(context.Background(), o)
	g.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue(), "%v", err)
	g.Expect(err.Error()).To(gomega.ContainSubstring("spec.autoscaling.targetMemoryUtilization"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("can never be reached"))

	// The API container's own block decides the ceiling: a memory limit
	// twice the request makes 150 reachable, and 201 is one above 200.
	api := &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
	}
	o = with(&AutoscalingSpec{TargetMemoryUtilization: ptr.To(int32(150))})
	o.Spec.Deployment.Resources = api
	_, err = w.ValidateCreate(context.Background(), o)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	o = with(&AutoscalingSpec{TargetMemoryUtilization: ptr.To(int32(201))})
	o.Spec.Deployment.Resources = api
	_, err = w.ValidateCreate(context.Background(), o)
	g.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue(), "%v", err)
	g.Expect(err.Error()).To(gomega.ContainSubstring("or a target of at most 200"))

	_, err = w.ValidateCreate(context.Background(), with(&AutoscalingSpec{
		TargetCPUUtilization: ptr.To(int32(80)),
		Behavior: &autoscalingv2.HorizontalPodAutoscalerBehavior{
			ScaleDown: &autoscalingv2.HPAScalingRules{StabilizationWindowSeconds: ptr.To(int32(3601))},
		},
	}))
	g.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue(), "%v", err)
	g.Expect(err.Error()).To(gomega.ContainSubstring("spec.autoscaling.behavior.scaleDown.stabilizationWindowSeconds"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("stabilizationWindowSeconds must be between 0 and 3600"))
}

// TestAPIPodSelector pins the exported selector to the labels the API
// Deployment's pods carry, the map the spread check compares against.
func TestAPIPodSelector(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(APIPodSelector("x")).To(gomega.Equal(map[string]string{
		"app.kubernetes.io/name":     "horizon",
		"app.kubernetes.io/instance": "x",
	}))
	// Each call returns a fresh map, so a caller cannot alias another's.
	a := APIPodSelector("x")
	a["extra"] = "x"
	g.Expect(APIPodSelector("x")).NotTo(gomega.HaveKey("extra"))
}
