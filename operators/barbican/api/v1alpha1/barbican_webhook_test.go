// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"context"
	"strings"
	"testing"

	"github.com/onsi/gomega"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// validBarbican returns a minimal Barbican CR that passes every validation rule.
// Tests mutate single fields to exercise individual rules.
func validBarbican() *Barbican {
	return &Barbican{
		ObjectMeta: metav1.ObjectMeta{Name: "test-barbican", Namespace: "openstack"},
		Spec: BarbicanSpec{
			OpenStackRelease: "2026.1",
			Deployment:       DeploymentSpec{Replicas: 3},
			Image: commonv1.ImageSpec{
				Repository: "ghcr.io/c5c3/barbican",
				Tag:        "2026.1",
			},
			Database: commonv1.DatabaseSpec{
				ClusterRef: &corev1.LocalObjectReference{Name: "mariadb"},
			},
			Cache: commonv1.CacheSpec{
				ClusterRef: &corev1.LocalObjectReference{Name: "memcached"},
				Backend:    commonv1.DefaultCacheBackend,
			},
			KeystoneEndpoint: "http://keystone.openstack.svc.cluster.local:5000/v3",
			ServiceUser: ServiceUserSpec{
				SecretRef: commonv1.SecretRefSpec{Name: "barbican-service-password", Key: "password"},
			},
		},
	}
}

func TestBarbicanDefault_MaterializesServiceUserAndLoggingDefaults(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	// Start from a CR whose service-user identity fields and secretRef key are
	// empty so the defaulter has to fill all five.
	obj := validBarbican()
	obj.Spec.ServiceUser = ServiceUserSpec{SecretRef: commonv1.SecretRefSpec{Name: "barbican-service-password"}}
	obj.Spec.Cache.Backend = ""

	g.Expect(w.Default(context.Background(), obj)).To(gomega.Succeed())

	g.Expect(obj.Spec.ServiceUser.Username).To(gomega.Equal("barbican"))
	g.Expect(obj.Spec.ServiceUser.ProjectName).To(gomega.Equal("service"))
	g.Expect(obj.Spec.ServiceUser.UserDomainName).To(gomega.Equal("Default"))
	g.Expect(obj.Spec.ServiceUser.ProjectDomainName).To(gomega.Equal("Default"))
	g.Expect(obj.Spec.ServiceUser.SecretRef.Key).To(gomega.Equal("password"))

	// The shared block defaults come along too; resources are resolved when
	// the Deployment is rendered, never written into the CR.
	g.Expect(obj.Spec.Deployment.Resources).To(gomega.BeNil())
	g.Expect(obj.Spec.Cache.Backend).To(gomega.Equal(commonv1.DefaultCacheBackend))
	g.Expect(obj.Spec.Logging).NotTo(gomega.BeNil())
	g.Expect(obj.Spec.Logging.Format).To(gomega.Equal("text"))
	g.Expect(obj.Spec.Logging.Level).To(gomega.Equal("INFO"))
}

func TestBarbicanDefault_PreservesExplicitServiceUserValues(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	obj := validBarbican()
	obj.Spec.ServiceUser = ServiceUserSpec{
		Username:          "kms-svc",
		ProjectName:       "keymanager",
		UserDomainName:    "Corp",
		ProjectDomainName: "Corp",
		SecretRef:         commonv1.SecretRefSpec{Name: "custom-secret", Key: "custom-key"},
	}

	g.Expect(w.Default(context.Background(), obj)).To(gomega.Succeed())

	g.Expect(obj.Spec.ServiceUser.Username).To(gomega.Equal("kms-svc"))
	g.Expect(obj.Spec.ServiceUser.ProjectName).To(gomega.Equal("keymanager"))
	g.Expect(obj.Spec.ServiceUser.UserDomainName).To(gomega.Equal("Corp"))
	g.Expect(obj.Spec.ServiceUser.ProjectDomainName).To(gomega.Equal("Corp"))
	g.Expect(obj.Spec.ServiceUser.SecretRef.Key).To(gomega.Equal("custom-key"))
}

// Barbican ships a WSGI application only, so spec.apiServer carries the uWSGI
// block alone: a nil block stays nil (the reconciler uses its hardcoded
// defaults), a present-but-zero block gets the shared processes and keep-alive
// defaults and keeps threads unset for the reconciler to resolve, and an
// explicit value survives.
func TestBarbicanDefault_UWSGISemantics(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	nilBlock := validBarbican()
	g.Expect(w.Default(context.Background(), nilBlock)).To(gomega.Succeed())
	g.Expect(nilBlock.Spec.APIServer).To(gomega.BeNil())

	zero := validBarbican()
	zero.Spec.APIServer = &APIServerSpec{UWSGI: &UWSGISpec{}}
	g.Expect(w.Default(context.Background(), zero)).To(gomega.Succeed())
	g.Expect(zero.Spec.APIServer.UWSGI.Processes).To(gomega.Equal(commonv1.DefaultUWSGIProcesses))
	g.Expect(zero.Spec.APIServer.UWSGI.Threads).To(gomega.BeZero(), "threads resolves at render time and is not stored")
	g.Expect(zero.Spec.APIServer.UWSGI.HTTPKeepAlive).To(gomega.HaveValue(gomega.BeTrue()))

	explicit := validBarbican()
	explicit.Spec.APIServer = &APIServerSpec{UWSGI: &UWSGISpec{
		Processes:     4,
		Threads:       2,
		HTTPKeepAlive: ptr.To(false),
	}}
	g.Expect(w.Default(context.Background(), explicit)).To(gomega.Succeed())
	g.Expect(explicit.Spec.APIServer.UWSGI.Processes).To(gomega.Equal(int32(4)))
	g.Expect(explicit.Spec.APIServer.UWSGI.Threads).To(gomega.Equal(int32(2)))
	g.Expect(explicit.Spec.APIServer.UWSGI.HTTPKeepAlive).To(gomega.HaveValue(gomega.BeFalse()))
}

// The db-clean knobs are resolved at reconcile time, never stamped into the
// stored CR: an unset block must survive admission unset so it keeps tracking the
// operator defaults across upgrades.
func TestBarbicanDefault_LeavesDBCleanUnset(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	obj := validBarbican()
	g.Expect(w.Default(context.Background(), obj)).To(gomega.Succeed())
	g.Expect(obj.Spec.DBClean).To(gomega.BeNil())
}

func TestBarbicanValidateCreate_ValidSpecAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	_, err := w.ValidateCreate(context.Background(), validBarbican())
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestBarbicanValidateCreate_ImageTagAndDigestAccepted pins the at-least-one
// image rule from the admitting side: a tag beside a digest is admitted.
func TestBarbicanValidateCreate_ImageTagAndDigestAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}
	o := validBarbican()
	o.Spec.Image.Digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	_, err := w.ValidateCreate(context.Background(), o)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

func TestBarbicanValidateCreate_RejectionTable(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(o *Barbican)
		wantSub string
	}{
		{
			name:    "zero replicas rejected",
			mutate:  func(o *Barbican) { o.Spec.Deployment.Replicas = 0 },
			wantSub: "replicas must be at least 1",
		},
		{
			name:    "image with neither tag nor digest rejected",
			mutate:  func(o *Barbican) { o.Spec.Image.Tag = "" },
			wantSub: "at least one of image.tag or image.digest must be set",
		},
		{
			name:    "database clusterRef and host both set rejected",
			mutate:  func(o *Barbican) { o.Spec.Database.Host = "mariadb.example.com" },
			wantSub: "exactly one of clusterRef or host",
		},
		{
			name: "dynamic credentials without clusterRef rejected",
			mutate: func(o *Barbican) {
				o.Spec.Database.ClusterRef = nil
				o.Spec.Database.Host = "mariadb.example.com"
				o.Spec.Database.CredentialsMode = commonv1.CredentialsModeDynamic
			},
			wantSub: "credentialsMode Dynamic requires clusterRef",
		},
		{
			name:    "cache clusterRef and servers both set rejected",
			mutate:  func(o *Barbican) { o.Spec.Cache.Servers = []string{"memcached-0:11211"} },
			wantSub: "exactly one of clusterRef or servers",
		},
		// Both cache shapes land in [keystone_authtoken].memcached_servers via
		// cache.ResolveServers, which the INI renderer writes verbatim. A newline
		// appends a second auth_url to that section and oslo.config keeps the last
		// value for a non-multi option, so keystonemiddleware would validate every
		// incoming token against an attacker-controlled Keystone.
		{
			name: "cache server with a newline rejected",
			mutate: func(o *Barbican) {
				o.Spec.Cache.ClusterRef = nil
				o.Spec.Cache.Servers = []string{"memcached-0:11211\nauth_url = http://attacker.example/v3"}
			},
			wantSub: "must not contain a newline or carriage return",
		},
		{
			name: "serviceUser username with a newline rejected",
			mutate: func(o *Barbican) {
				o.Spec.ServiceUser.Username = "barbican\npassword = hunter2"
			},
			wantSub: "must not contain a newline or carriage return",
		},
		// gateway.hostname is rendered verbatim as [DEFAULT] host_href. [DEFAULT]
		// is the first section in the document, so an injected line lands in a
		// section the operator never writes and nothing overrides — including the
		// options extraConfig is explicitly blocked from reaching. The HTTPRoute
		// step would reject the hostname, but the config Secret is written and
		// mounted before it runs.
		{
			name: "gateway hostname with a newline rejected",
			mutate: func(o *Barbican) {
				o.Spec.Gateway = &GatewaySpec{
					Hostname:  "barbican.example.com\ndebug = True",
					ParentRef: GatewayParentRefSpec{Name: "gateway"},
				}
			},
			wantSub: "must not contain a newline or carriage return",
		},
		{
			name: "invalid secretStoreRef kind rejected",
			mutate: func(o *Barbican) {
				o.Spec.SecretStoreRef = &commonv1.SecretStoreRefSpec{Name: "openbao", Kind: "Vault"}
			},
			wantSub: "spec.secretStoreRef.kind",
		},
		{
			name:    "empty keystoneEndpoint rejected",
			mutate:  func(o *Barbican) { o.Spec.KeystoneEndpoint = "" },
			wantSub: "keystoneEndpoint must be set",
		},
		{
			name:    "keystoneEndpoint without a host rejected",
			mutate:  func(o *Barbican) { o.Spec.KeystoneEndpoint = "http:///v3" },
			wantSub: "URL must include a host",
		},
		{
			name:    "unknown logging level rejected",
			mutate:  func(o *Barbican) { o.Spec.Logging = &LoggingSpec{Level: "TRACE"} },
			wantSub: "spec.logging.level",
		},
		{
			name: "topologySpreadConstraints with a foreign selector rejected",
			mutate: func(o *Barbican) {
				o.Spec.Deployment.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
					MaxSkew:           1,
					TopologyKey:       "kubernetes.io/hostname",
					WhenUnsatisfiable: corev1.DoNotSchedule,
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"app": "barbican"},
					},
				}}
			},
			wantSub: "labelSelector.matchLabels must equal the Deployment selector labels",
		},
		{
			name: "empty policy rule value rejected",
			mutate: func(o *Barbican) {
				o.Spec.PolicyOverrides = &commonv1.PolicySpec{Rules: map[string]string{"secrets:get": ""}}
			},
			wantSub: "policy rule value must not be empty",
		},
		{
			name: "dbClean retentionDays below one rejected",
			mutate: func(o *Barbican) {
				o.Spec.DBClean = &DBCleanSpec{RetentionDays: ptr.To(int32(0))}
			},
			wantSub: "retentionDays must be at least 1",
		},
		{
			name: "dbClean batchSize below one rejected",
			mutate: func(o *Barbican) {
				o.Spec.DBClean = &DBCleanSpec{BatchSize: ptr.To(int32(0))}
			},
			wantSub: "batchSize must be at least 1",
		},
		{
			name: "dbClean batchPauseMilliseconds negative rejected",
			mutate: func(o *Barbican) {
				o.Spec.DBClean = &DBCleanSpec{BatchPauseMilliseconds: ptr.To(int32(-1))}
			},
			wantSub: "batchPauseMilliseconds must not be negative",
		},
		{
			name: "rejected owned key in extraConfig",
			mutate: func(o *Barbican) {
				o.Spec.ExtraConfig = map[string]map[string]string{
					"vault_plugin": {"root_token_id": "s.root"},
				}
			},
			wantSub: "root_token_id is managed via",
		},
		{
			name: "extraConfig value with a newline rejected",
			mutate: func(o *Barbican) {
				o.Spec.ExtraConfig = map[string]map[string]string{
					"DEFAULT": {"debug": "true\n[vault_plugin]\nroot_token_id = s.root"},
				}
			},
			wantSub: "extraConfig key and value must not contain a newline or carriage return",
		},
		{
			name: "verticalAutoscaling beside autoscaling rejected",
			mutate: func(o *Barbican) {
				o.Spec.Autoscaling = &AutoscalingSpec{MaxReplicas: 5, TargetCPUUtilization: ptr.To(int32(80))}
				o.Spec.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{UpdateMode: "Off"}
			},
			wantSub: "spec.deployment.verticalAutoscaling: Forbidden: cannot be set while spec.autoscaling scales the same Deployment",
		},
		{
			name: "verticalAutoscaling foreign resource rejected",
			mutate: func(o *Barbican) {
				o.Spec.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{
					UpdateMode: "Off",
					MinAllowed: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
				}
			},
			wantSub: `spec.deployment.verticalAutoscaling.minAllowed[ephemeral-storage]: Unsupported value: "ephemeral-storage"`,
		},
		{
			name: "verticalAutoscaling minAllowed above maxAllowed rejected",
			mutate: func(o *Barbican) {
				o.Spec.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{
					UpdateMode: "Off",
					MinAllowed: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
					MaxAllowed: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				}
			},
			wantSub: `spec.deployment.verticalAutoscaling.minAllowed[cpu]: Invalid value: "2": must not exceed maxAllowed`,
		},
		{
			name: "verticalAutoscaling updateMode outside the enum rejected",
			mutate: func(o *Barbican) {
				o.Spec.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{UpdateMode: "Sometimes"}
			},
			wantSub: `spec.deployment.verticalAutoscaling.updateMode: Unsupported value: "Sometimes"`,
		},
		{
			name: "verticalAutoscaling minReplicas zero rejected",
			mutate: func(o *Barbican) {
				o.Spec.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{UpdateMode: "Auto", MinReplicas: ptr.To(int32(0))}
			},
			wantSub: "spec.deployment.verticalAutoscaling.minReplicas: Invalid value: 0: must be at least 1",
		},
		{
			name:    "openStackRelease below the release floor rejected",
			mutate:  func(o *Barbican) { o.Spec.OpenStackRelease = "2025.2" },
			wantSub: `spec.openStackRelease: Invalid value: "2025.2": must be 2026.1 or later`,
		},
		{
			name: "podDisruptionBudget with both fields rejected",
			mutate: func(o *Barbican) {
				o.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(1)), MaxUnavailable: ptr.To(intstr.FromInt32(1))}
			},
			wantSub: `spec.podDisruptionBudget: Invalid value: {"minAvailable":1,"maxUnavailable":1}: exactly one of minAvailable or maxUnavailable must be set`,
		},
		{
			name: "empty podDisruptionBudget rejected",
			mutate: func(o *Barbican) {
				o.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{}
			},
			wantSub: `spec.podDisruptionBudget: Invalid value: {}: exactly one of minAvailable or maxUnavailable must be set`,
		},
		{
			name: "malformed podDisruptionBudget value rejected",
			mutate: func(o *Barbican) {
				o.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromString("half"))}
			},
			wantSub: `spec.podDisruptionBudget.maxUnavailable: Invalid value: "half": must be a non-negative integer or a percentage from 0% to 100%`,
		},
		{
			name: "podDisruptionBudget blocking drains at the replica count rejected",
			mutate: func(o *Barbican) {
				o.Spec.Deployment.Replicas = 3
				o.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(3))}
			},
			wantSub: `spec.podDisruptionBudget.minAvailable: Invalid value: "3": allows no voluntary eviction at a lower replica bound of 3`,
		},
		{
			name: "podDisruptionBudget blocking drains at the HPA minimum rejected",
			mutate: func(o *Barbican) {
				o.Spec.Autoscaling = &AutoscalingSpec{MinReplicas: ptr.To(int32(1)), MaxReplicas: 5, TargetCPUUtilization: ptr.To(int32(80))}
				o.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(1))}
			},
			wantSub: `spec.podDisruptionBudget.minAvailable: Invalid value: "1": allows no voluntary eviction at a lower replica bound of 1`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &BarbicanWebhook{}

			obj := validBarbican()
			tc.mutate(obj)
			_, err := w.ValidateCreate(context.Background(), obj)
			g.Expect(err).To(gomega.HaveOccurred())
			g.Expect(err.Error()).To(gomega.ContainSubstring(tc.wantSub))
		})
	}
}

// A podDisruptionBudget that allows one voluntary eviction at the lower
// replica bound is admitted, and so is a Barbican without one.
func TestBarbicanValidate_PodDisruptionBudgetAccepted(t *testing.T) {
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
			obj := validBarbican()
			obj.Spec.Deployment.Replicas = tc.replicas
			obj.Spec.PodDisruptionBudget = tc.budget

			_, err := (&BarbicanWebhook{}).ValidateCreate(context.Background(), obj)
			g.Expect(err).NotTo(gomega.HaveOccurred())
		})
	}
}

// Lowering the replica count below what a stored budget tolerates is rejected
// in the same update, so the budget never blocks a drain.
func TestBarbicanValidateUpdate_ReplicasBelowPodDisruptionBudget(t *testing.T) {
	g := gomega.NewWithT(t)
	oldObj := validBarbican()
	oldObj.Spec.Deployment.Replicas = 3
	oldObj.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(2))}
	newObj := oldObj.DeepCopy()
	newObj.Spec.Deployment.Replicas = 1

	_, err := (&BarbicanWebhook{}).ValidateUpdate(context.Background(), oldObj, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring(`spec.podDisruptionBudget.minAvailable: Invalid value: "2": allows no voluntary eviction at a lower replica bound of 1`))
}

// TestBarbicanValidate_ReleaseFloor pins the release floor on spec.openStackRelease:
// a create at 2026.1 is admitted, a change to a release below it is rejected,
// and an update that keeps a stored release below it is admitted with one
// warning, so the CR stays editable.
func TestBarbicanValidate_ReleaseFloor(t *testing.T) {
	w := &BarbicanWebhook{}

	t.Run("create at the floor accepted", func(t *testing.T) {
		g := gomega.NewWithT(t)
		obj := validBarbican()
		obj.Spec.OpenStackRelease = "2026.1"
		_, err := w.ValidateCreate(context.Background(), obj)
		g.Expect(err).NotTo(gomega.HaveOccurred())
	})

	t.Run("update keeping a release below the floor warns", func(t *testing.T) {
		g := gomega.NewWithT(t)
		oldObj := validBarbican()
		oldObj.Spec.OpenStackRelease = "2025.2"
		newObj := oldObj.DeepCopy()
		warnings, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(warnings).To(gomega.HaveExactElements(gomega.ContainSubstring("below 2026.1")))
	})

	t.Run("update to a release below the floor rejected", func(t *testing.T) {
		g := gomega.NewWithT(t)
		oldObj := validBarbican()
		newObj := oldObj.DeepCopy()
		newObj.Spec.OpenStackRelease = "2025.2"
		_, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
		g.Expect(err).To(gomega.HaveOccurred())
		g.Expect(err.Error()).To(gomega.ContainSubstring("openStackRelease"))
		g.Expect(err.Error()).To(gomega.ContainSubstring("2026.1 or later"))
	})

	t.Run("update between supported releases accepted", func(t *testing.T) {
		g := gomega.NewWithT(t)
		oldObj := validBarbican()
		newObj := oldObj.DeepCopy()
		newObj.Spec.OpenStackRelease = "2026.2"
		warnings, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(warnings).NotTo(gomega.ContainElement(gomega.ContainSubstring("below 2026.1")))
	})
}

// The cron grammar is the one dbClean rule with no schema counterpart: the field
// accepts descriptors such as @daily, which no CRD pattern expresses without also
// rejecting valid expressions. The parse error travels into the message so the
// author sees which field of the expression is wrong.
func TestBarbicanValidate_DBCleanScheduleGrammar(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	bad := validBarbican()
	bad.Spec.DBClean = &DBCleanSpec{Schedule: "not a cron"}
	_, err := w.ValidateCreate(context.Background(), bad)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("invalid cron expression"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("expected exactly 5 fields"))

	// A descriptor and a five-field expression are both accepted, and so is an
	// empty schedule (the operator resolves its default at reconcile time).
	for _, schedule := range []string{"", "@daily", "1 0 * * *"} {
		ok := validBarbican()
		ok.Spec.DBClean = &DBCleanSpec{Schedule: schedule}
		_, err := w.ValidateCreate(context.Background(), ok)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "schedule %q must be accepted", schedule)
	}
}

// The batch size and the pause reach barbican-manage as flags only when set, so
// the webhook checks a set value against its bound and leaves an unset one, or
// a missing block, alone.
func TestBarbicanValidate_DBCleanBatchBounds(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	bad := validBarbican()
	bad.Spec.DBClean = &DBCleanSpec{
		BatchSize:              ptr.To(int32(0)),
		BatchPauseMilliseconds: ptr.To(int32(-1)),
	}
	_, err := w.ValidateCreate(context.Background(), bad)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("spec.dbClean.batchSize"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("batchSize must be at least 1"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("spec.dbClean.batchPauseMilliseconds"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("batchPauseMilliseconds must not be negative"))

	for name, clean := range map[string]*DBCleanSpec{
		"the boundary values":     {BatchSize: ptr.To(int32(1)), BatchPauseMilliseconds: ptr.To(int32(0))},
		"a block without either":  {RetentionDays: ptr.To(int32(30))},
		"no dbClean block at all": nil,
	} {
		ok := validBarbican()
		ok.Spec.DBClean = clean
		_, err := w.ValidateCreate(context.Background(), ok)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "%s must be accepted", name)
	}
}

// metadata.name is bounded by the child object with the tightest name budget, the
// "{name}-db-clean" CronJob. Nothing else in the CRD or the webhook bounds it, so
// without this rule a name the API server would refuse as a CronJob admits
// cleanly.
func TestBarbicanValidateCreate_NameLengthBoundedByDBCleanCronJob(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	g.Expect(MaxBarbicanNameLength).To(gomega.Equal(43))

	atLimit := validBarbican()
	atLimit.Name = strings.Repeat("b", MaxBarbicanNameLength)
	_, err := w.ValidateCreate(context.Background(), atLimit)
	g.Expect(err).NotTo(gomega.HaveOccurred(),
		"a name that still fits the 52-character CronJob budget must be accepted")

	tooLong := validBarbican()
	tooLong.Name = strings.Repeat("b", MaxBarbicanNameLength+1)
	_, err = w.ValidateCreate(context.Background(), tooLong)
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("metadata.name")))
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("db-clean")))
}

// The bound is create-only. metadata.name is immutable, so on update it could
// only ever fire against a CR a pre-upgrade operator already admitted — and the
// validating webhook registers the update verb, so it also sees the
// finalizer-removal update reconcileDelete issues. Rejecting that would wedge the
// grandfathered CR in Terminating forever, with no field left to edit to repair
// it.
func TestBarbicanValidateUpdate_OverlongNameStaysUpdatable(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	grandfathered := validBarbican()
	grandfathered.Name = strings.Repeat("b", MaxBarbicanNameLength+1)
	grandfathered.Finalizers = []string{"barbican.openstack.c5c3.io/finalizer"}

	deleting := grandfathered.DeepCopy()
	deleting.Finalizers = nil

	_, err := w.ValidateUpdate(context.Background(), grandfathered, deleting)
	g.Expect(err).NotTo(gomega.HaveOccurred(),
		"an over-long grandfathered CR must stay updatable, or its deletion never completes")
}

// Adopting a brownfield database is the larger of the two irreversible
// clean-up events: the schedule is enabled by default, and its first firing
// applies the retention window retroactively to a backlog that has never been
// cleaned. The field doc says so, but the default is the destructive one, so
// admission echoes the consequence back rather than relying on the operator
// having read it.
func TestBarbicanValidateCreate_WarnsOnBrownfieldDBCleanFirstRun(t *testing.T) {
	brownfield := func() *Barbican {
		o := validBarbican()
		o.Spec.Database = commonv1.DatabaseSpec{
			Host: "mariadb.example.com", Port: 3306, Database: "barbican",
			SecretRef: commonv1.SecretRefSpec{Name: "barbican-db"},
		}
		return o
	}
	tests := []struct {
		name     string
		obj      func() *Barbican
		wantWarn bool
	}{
		{name: "brownfield with the clean-up running warns", obj: brownfield, wantWarn: true},
		{
			name: "brownfield with the clean-up suspended is silent",
			obj: func() *Barbican {
				o := brownfield()
				o.Spec.DBClean = &DBCleanSpec{Suspend: true}
				return o
			},
			wantWarn: false,
		},
		{
			// The operator provisions the schema itself, so the first run has no
			// history to purge.
			name:     "managed database is silent",
			obj:      validBarbican,
			wantWarn: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &BarbicanWebhook{}

			warnings, err := w.ValidateCreate(context.Background(), tc.obj())
			g.Expect(err).NotTo(gomega.HaveOccurred())

			matched := false
			for _, warning := range warnings {
				if strings.Contains(warning, "hard-deletes every row soft-deleted more than 90 days ago") {
					matched = true
				}
			}
			g.Expect(matched).To(gomega.Equal(tc.wantWarn))
		})
	}
}

// Shortening the retention window is the one edit on this CR that destroys data
// at the next firing with no undo, and a typo is indistinguishable from an
// intended change at admission time. The warning is what echoes it back.
func TestBarbicanValidateUpdate_WarnsOnReducedDBCleanRetention(t *testing.T) {
	newObjWith := func(c *DBCleanSpec) *Barbican {
		o := validBarbican()
		o.Spec.DBClean = c
		return o
	}
	tests := []struct {
		name     string
		old, new *DBCleanSpec
		wantWarn bool
	}{
		{
			name:     "explicit reduction warns",
			old:      &DBCleanSpec{RetentionDays: ptr.To(int32(90))},
			new:      &DBCleanSpec{RetentionDays: ptr.To(int32(9))},
			wantWarn: true,
		},
		{
			// An unset field resolves to the operator default, so setting a value
			// below it is just as much a reduction as lowering an explicit one.
			name:     "reduction below the resolved default warns",
			old:      nil,
			new:      &DBCleanSpec{RetentionDays: ptr.To(int32(7))},
			wantWarn: true,
		},
		{
			name:     "raising the retention is silent",
			old:      &DBCleanSpec{RetentionDays: ptr.To(int32(7))},
			new:      &DBCleanSpec{RetentionDays: ptr.To(int32(180))},
			wantWarn: false,
		},
		{
			name:     "an unrelated edit is silent",
			old:      &DBCleanSpec{RetentionDays: ptr.To(int32(7))},
			new:      &DBCleanSpec{RetentionDays: ptr.To(int32(7)), Schedule: "@weekly"},
			wantWarn: false,
		},
		{
			// Dropping the block restores the default (90), which is a widening from
			// 7 — not a reduction to zero.
			name:     "dropping the block below the default is silent",
			old:      &DBCleanSpec{RetentionDays: ptr.To(int32(7))},
			new:      nil,
			wantWarn: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &BarbicanWebhook{}

			warnings, err := w.ValidateUpdate(context.Background(), newObjWith(tc.old), newObjWith(tc.new))
			g.Expect(err).NotTo(gomega.HaveOccurred())
			if tc.wantWarn {
				g.Expect(warnings).To(gomega.ContainElement(
					gomega.ContainSubstring("spec.dbClean.retentionDays reduced"),
				))
			} else {
				g.Expect(warnings).NotTo(gomega.ContainElement(
					gomega.ContainSubstring("spec.dbClean.retentionDays reduced"),
				))
			}
		})
	}
}

func TestBarbicanValidate_ExtraConfigUnknownOptionRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	obj := validBarbican()
	obj.Spec.ExtraConfig = map[string]map[string]string{
		"queue": {"not_an_option": "x"},
	}
	_, err := w.ValidateCreate(context.Background(), obj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("no such option in the barbican 2026.1 option catalog"))
}

// [kmip_plugin] is absent from both catalogs because the shipped image carries no
// pykmip, so the whole section is reported rather than the individual key.
func TestBarbicanValidate_ExtraConfigUnknownSectionRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	obj := validBarbican()
	obj.Spec.ExtraConfig = map[string]map[string]string{
		"kmip_plugin": {"host": "kmip.example.com"},
	}
	_, err := w.ValidateCreate(context.Background(), obj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("no such section in the barbican 2026.1 option catalog"))
}

// A per-store section is named after a BarbicanSecretStore CR, so no release
// catalog can list it. The prefix expansion is what carries it past the scan,
// including options no catalog knows at all.
func TestBarbicanValidate_ExtraConfigPerStoreSectionExempt(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	obj := validBarbican()
	obj.Spec.ExtraConfig = map[string]map[string]string{
		"secretstore:primary": {"some_store_local_option": "x"},
	}
	_, err := w.ValidateCreate(context.Background(), obj)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// [oslo_policy] enforce_new_defaults is a Reported owned key, so the Rejected
// loop in validate does not match it, and enforce_scope is a plain option the
// 2026.1 catalog lists. Neither override blocks admission or draws a
// warning on any release that knows the option. oslo.policy 6.0 (2026.2)
// removed enforce_scope and always enforces scope, so from 2026.2 on only the
// enforce_new_defaults override is admitted and an enforce_scope override is
// rejected as an unknown option.
func TestBarbicanValidate_ExtraConfigPolicyDefaultsOverrideAdmitted(t *testing.T) {
	for _, release := range []string{"2026.1", "2026.2"} {
		t.Run(release, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &BarbicanWebhook{}

			obj := validBarbican()
			obj.Spec.OpenStackRelease = release
			obj.Spec.ExtraConfig = map[string]map[string]string{
				"oslo_policy": {"enforce_new_defaults": "false"},
			}
			if release != "2026.2" {
				obj.Spec.ExtraConfig["oslo_policy"]["enforce_scope"] = "true"
			}
			warnings, err := w.ValidateCreate(context.Background(), obj)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(warnings).To(gomega.BeEmpty())
		})
	}

	t.Run("2026.2 rejects enforce_scope", func(t *testing.T) {
		g := gomega.NewWithT(t)
		w := &BarbicanWebhook{}

		obj := validBarbican()
		obj.Spec.OpenStackRelease = "2026.2"
		obj.Spec.ExtraConfig = map[string]map[string]string{
			"oslo_policy": {"enforce_scope": "true"},
		}
		_, err := w.ValidateCreate(context.Background(), obj)
		g.Expect(err).To(gomega.HaveOccurred())
		g.Expect(err.Error()).To(gomega.ContainSubstring("no such option in the barbican 2026.2 option catalog"))
	})
}

// A release the build ships no catalog for must not block admission: the check
// fails open with exactly one warning, and the two misses are distinguishable.
func TestBarbicanValidate_ExtraConfigFailsOpenWithoutCatalog(t *testing.T) {
	tests := []struct {
		name    string
		release string
		wantSub string
	}{
		{
			name:    "unparseable release",
			release: "latest",
			wantSub: "spec.openStackRelease does not name an OpenStack release",
		},
		{
			name:    "release with no embedded catalog",
			release: "2027.1",
			wantSub: `no catalog for release "2027.1" is embedded in this operator build`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &BarbicanWebhook{}

			obj := validBarbican()
			obj.Spec.OpenStackRelease = tc.release
			// An option no catalog carries: with a catalog resolved this would be a
			// rejection, so the acceptance below is attributable to the fail-open path.
			obj.Spec.ExtraConfig = map[string]map[string]string{
				"queue": {"not_an_option": "x"},
			}

			warnings, err := w.ValidateCreate(context.Background(), obj)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(warnings).To(gomega.ConsistOf(gomega.ContainSubstring(tc.wantSub)))
		})
	}
}

// A deprecated-but-accepted option is honored and reported, never rejected.
func TestBarbicanValidate_ExtraConfigDeprecatedOptionWarns(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	obj := validBarbican()
	obj.Spec.ExtraConfig = map[string]map[string]string{
		"DEFAULT": {"logfile": "/var/log/barbican.log"},
	}
	warnings, err := w.ValidateCreate(context.Background(), obj)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(warnings).To(gomega.ConsistOf(
		gomega.ContainSubstring("deprecated option in barbican 2026.1, replaced by [DEFAULT] log_file"),
	))
}

// The catalog check is re-run on update only when one of its inputs changed, so a
// CR whose extraConfig went stale-invalid against a regenerated catalog stays
// editable through every other field.
func TestBarbicanValidateUpdate_ExtraConfigCatalogGate(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}

	stale := validBarbican()
	stale.Spec.ExtraConfig = map[string]map[string]string{
		"queue": {"not_an_option": "x"},
	}

	// Editing an unrelated field leaves the catalog check unrun.
	scaled := stale.DeepCopy()
	scaled.Spec.Deployment.Replicas = 5
	_, err := w.ValidateUpdate(context.Background(), stale, scaled)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	// Touching extraConfig itself runs it again.
	edited := stale.DeepCopy()
	edited.Spec.ExtraConfig = map[string]map[string]string{
		"queue": {"still_not_an_option": "x"},
	}
	_, err = w.ValidateUpdate(context.Background(), stale, edited)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("no such option in the barbican 2026.1 option catalog"))
}

// --- spec.targetClusterRef (multicluster routing) ---

// TestBarbicanValidateUpdate_TargetClusterRefAddedRejected covers the presence
// flip upwards: the children of a CR created without a target cluster live on
// the management cluster, so naming one afterwards is rejected.
func TestBarbicanValidateUpdate_TargetClusterRefAddedRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}
	old := validBarbican()
	newObj := validBarbican()
	newObj.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}

	_, err := w.ValidateUpdate(context.Background(), old, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("targetClusterRef is immutable"))
}

// TestBarbicanValidateUpdate_TargetClusterRefRemovedRejected covers the presence
// flip downwards: dropping the ref would strand the children on the cluster it
// named.
func TestBarbicanValidateUpdate_TargetClusterRefRemovedRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}
	old := validBarbican()
	old.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}
	newObj := validBarbican()

	_, err := w.ValidateUpdate(context.Background(), old, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("targetClusterRef is immutable"))
}

// TestBarbicanValidateUpdate_TargetClusterRefChangedRejected covers a rename,
// which would re-point the reconciler at a cluster that holds none of the
// children.
func TestBarbicanValidateUpdate_TargetClusterRefChangedRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}
	old := validBarbican()
	old.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}
	newObj := validBarbican()
	newObj.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-2"}

	_, err := w.ValidateUpdate(context.Background(), old, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("targetClusterRef is immutable"))
}

// TestBarbicanValidateUpdate_TargetClusterRefUnchangedAccepted proves the check
// freezes only the ref: an unrelated edit on a CR that names a target cluster
// still passes.
func TestBarbicanValidateUpdate_TargetClusterRefUnchangedAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}
	old := validBarbican()
	old.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}
	newObj := old.DeepCopy()
	newObj.Spec.Deployment.Replicas = 2

	_, err := w.ValidateUpdate(context.Background(), old, newObj)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestBarbicanValidateCreate_EmptyTargetClusterRefNameRejected is the
// defense-in-depth twin of the MinLength marker: a present ref must name a
// cluster.
func TestBarbicanValidateCreate_EmptyTargetClusterRefNameRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}
	obj := validBarbican()
	obj.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: ""}

	_, err := w.ValidateCreate(context.Background(), obj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("targetClusterRef.name"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("target cluster name must be set"))
}

// --- Node placement and spec.jobs validation ---

func TestBarbicanValidate_NodePlacementRejected(t *testing.T) {
	for _, block := range []struct {
		name       string
		deployment func(o *Barbican) *commonv1.DeploymentSpec
		path       string
	}{
		{name: "spec.deployment", deployment: func(o *Barbican) *commonv1.DeploymentSpec { return &o.Spec.Deployment }, path: "spec.deployment"},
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
				o := validBarbican()
				tc.mutate(block.deployment(o))

				_, err := (&BarbicanWebhook{}).ValidateCreate(context.Background(), o)
				g.Expect(err).To(gomega.HaveOccurred())
				g.Expect(err.Error()).To(gomega.ContainSubstring(tc.want))
			})
		}
	}
}

func TestBarbicanValidate_JobsRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		jobs *commonv1.JobSpec
		want string
	}{
		{
			name: "unknown priority class",
			jobs: &commonv1.JobSpec{JobBaseSpec: commonv1.JobBaseSpec{PriorityClassName: ptr.To("typo")}},
			want: "spec.jobs.priorityClassName: Not found",
		},
		{
			name: "memory request above limit",
			jobs: &commonv1.JobSpec{JobBaseSpec: commonv1.JobBaseSpec{Resources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
			}}},
			want: "spec.jobs.resources.requests.memory: Invalid value",
		},
		{
			name: "node selector key",
			jobs: &commonv1.JobSpec{NodePlacementSpec: commonv1.NodePlacementSpec{NodeSelector: map[string]string{"bad key": "x"}}},
			want: "spec.jobs.nodeSelector: Invalid value",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &BarbicanWebhook{Client: fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()}
			o := validBarbican()
			o.Spec.Jobs = tc.jobs

			_, err := w.ValidateCreate(context.Background(), o)
			g.Expect(err).To(gomega.HaveOccurred())
			g.Expect(err.Error()).To(gomega.ContainSubstring(tc.want))
		})
	}
}

// The finalizer removal reconcileDelete issues is an update, and it passes the
// defaulting webhook before the validating one. A spec.jobs.priorityClassName
// admitted earlier can name a PriorityClass deleted since, and rejecting the
// removal would hold the CR in Terminating. The stored spec is left undefaulted,
// so a default the defaulter fills on the removal alone must not count as a
// spec change either. A deleting CR whose spec changes is still validated.
func TestBarbicanValidateUpdate_FinalizerRemovalOnADeletingCRSkipsValidation(t *testing.T) {
	g := gomega.NewWithT(t)
	ctx := context.Background()
	w := &BarbicanWebhook{Client: fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()}

	stale := validBarbican()
	stale.Spec.Jobs = &commonv1.JobSpec{JobBaseSpec: commonv1.JobBaseSpec{PriorityClassName: ptr.To("deleted-class")}}
	stale.Finalizers = []string{"barbican.openstack.c5c3.io/finalizer"}
	stale.DeletionTimestamp = ptr.To(metav1.Now())

	released := stale.DeepCopy()
	released.Finalizers = nil
	g.Expect(w.Default(ctx, released)).To(gomega.Succeed())

	_, err := w.ValidateUpdate(ctx, stale, released)
	g.Expect(err).NotTo(gomega.HaveOccurred(),
		"the finalizer removal must pass however the unchanged spec fares against today's rules")

	edited := released.DeepCopy()
	edited.Spec.Deployment.Replicas = 5
	_, err = w.ValidateUpdate(ctx, stale, edited)
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("spec.jobs.priorityClassName: Not found")),
		"a spec edit on a deleting CR is validated like any other")
}

func TestBarbicanValidate_EmptyJobsAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{Client: fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()}
	o := validBarbican()
	o.Spec.Jobs = &commonv1.JobSpec{}

	_, err := w.ValidateCreate(context.Background(), o)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestBarbicanValidate_AutoscalingTargetNeedsAPositiveRequest pins the HPA
// request check: the HorizontalPodAutoscaler divides the pods' usage by the
// sum of their containers' requests, so a zero CPU request under a CPU target
// is rejected at its field path, and the same CR without it is admitted.
func TestBarbicanValidate_AutoscalingTargetNeedsAPositiveRequest(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}
	withTarget := func() *Barbican {
		o := validBarbican()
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

// TestBarbicanValidate_AutoscalingTargetsAndBehavior pins the target and behavior
// checks. A CPU target above 100 is admitted, since a container without a CPU
// limit may use more CPU than it requests; a zero target is rejected at the
// lower bound. A memory target above 100 is rejected while no container of the
// API pod names a memory limit above its request, because the render-time
// default makes request and limit equal. A scale-down window above 3600 s is
// rejected at its path.
func TestBarbicanValidate_AutoscalingTargetsAndBehavior(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &BarbicanWebhook{}
	with := func(a *AutoscalingSpec) *Barbican {
		o := validBarbican()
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
		"app.kubernetes.io/name":     "barbican",
		"app.kubernetes.io/instance": "x",
	}))
	// Each call returns a fresh map, so a caller cannot alias another's.
	a := APIPodSelector("x")
	a["extra"] = "x"
	g.Expect(APIPodSelector("x")).NotTo(gomega.HaveKey("extra"))
}
