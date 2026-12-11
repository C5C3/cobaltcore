// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"context"
	"strings"
	"testing"

	"github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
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

// validCinder returns a minimal Cinder CR that passes every validation rule.
// Tests mutate single fields to exercise individual rules. Every Deployment
// block spells out its replica count the way an admitted CR carries it: the
// schema default fills a present block and the defaulting webhook an absent one,
// so a zero never reaches validation in production.
func validCinder() *Cinder {
	return &Cinder{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cinder", Namespace: "openstack"},
		Spec: CinderSpec{
			OpenStackRelease: "2026.1",
			Image: commonv1.ImageSpec{
				Repository: "ghcr.io/c5c3/cinder",
				Tag:        "2026.1",
			},
			Database: commonv1.DatabaseSpec{
				ClusterRef: &corev1.LocalObjectReference{Name: "mariadb"},
			},
			Cache: commonv1.CacheSpec{
				ClusterRef: &corev1.LocalObjectReference{Name: "memcached"},
				Backend:    commonv1.DefaultCacheBackend,
			},
			Messaging: commonv1.MessagingSpec{
				ClusterRef: &corev1.LocalObjectReference{Name: "rabbitmq"},
			},
			API:              CinderAPISpec{Deployment: DeploymentSpec{Replicas: 3}},
			Scheduler:        CinderSchedulerSpec{Deployment: DeploymentSpec{Replicas: 1}},
			Volume:           CinderVolumeSpec{Deployment: DeploymentSpec{Replicas: 1}},
			Backup:           CinderBackupSpec{Deployment: DeploymentSpec{Replicas: 1}},
			KeystoneEndpoint: "http://keystone.openstack.svc.cluster.local:5000/v3",
			ServiceUser: &ServiceUserSpec{
				SecretRef: commonv1.SecretRefSpec{Name: "cinder-service-password", Key: "password"},
			},
		},
	}
}

// --- Defaulting webhook ---

// A CR that carries none of the four Deployment blocks is the case the webhook
// defaults reach: the schema default fills only a block the request already
// carries.
func TestCinderDefault_MaterializesAbsentDeploymentBlocks(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	obj := validCinder()
	obj.Spec.API = CinderAPISpec{}
	obj.Spec.Scheduler = CinderSchedulerSpec{}
	obj.Spec.Volume = CinderVolumeSpec{}
	obj.Spec.Backup = CinderBackupSpec{}

	g.Expect(w.Default(context.Background(), obj)).To(gomega.Succeed())

	// The API scales horizontally and keeps the shared default; the other three
	// resolve to one.
	g.Expect(obj.Spec.API.Deployment.Replicas).To(gomega.Equal(commonv1.DefaultReplicas))
	g.Expect(obj.Spec.Scheduler.Deployment.Replicas).To(gomega.Equal(int32(1)))
	g.Expect(obj.Spec.Volume.Deployment.Replicas).To(gomega.Equal(int32(1)))
	g.Expect(obj.Spec.Backup.Deployment.Replicas).To(gomega.Equal(int32(1)))

	// Both single-writer Deployments get Recreate; the API keeps the reconciler's
	// rolling default (a nil strategy).
	g.Expect(obj.Spec.Volume.Deployment.Strategy).To(gomega.HaveValue(gomega.Equal(
		appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType})))
	g.Expect(obj.Spec.Backup.Deployment.Strategy).To(gomega.HaveValue(gomega.Equal(
		appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType})))
	g.Expect(obj.Spec.API.Deployment.Strategy).To(gomega.BeNil())

	// No block gets resources: the reconciler resolves them when it renders
	// each Deployment, the backup's 2Gi included.
	g.Expect(obj.Spec.API.Deployment.Resources).To(gomega.BeNil())
	g.Expect(obj.Spec.Scheduler.Deployment.Resources).To(gomega.BeNil())
	g.Expect(obj.Spec.Volume.Deployment.Resources).To(gomega.BeNil())
	g.Expect(obj.Spec.Backup.Deployment.Resources).To(gomega.BeNil())

	// The API always runs under uWSGI, so the block is materialized. It holds
	// processes and keep-alive only: threads resolves to DefaultUWSGIThreads at
	// render time and is not stored.
	g.Expect(obj.Spec.API.UWSGI).NotTo(gomega.BeNil())
	g.Expect(obj.Spec.API.UWSGI.Processes).To(gomega.Equal(commonv1.DefaultUWSGIProcesses))
	g.Expect(obj.Spec.API.UWSGI.Threads).To(gomega.BeZero())
	g.Expect(obj.Spec.API.UWSGI.HTTPKeepAlive).To(gomega.HaveValue(gomega.BeTrue()))

	g.Expect(obj.Spec.Cache.Backend).To(gomega.Equal(commonv1.DefaultCacheBackend))
	g.Expect(obj.Spec.Logging).NotTo(gomega.BeNil())
	g.Expect(obj.Spec.Logging.Format).To(gomega.Equal("text"))
	g.Expect(obj.Spec.Logging.Level).To(gomega.Equal("INFO"))
}

// A resources block the user wrote is never touched, not even the half of it
// that is empty.
func TestCinderDefault_PreservesExplicitBackupResources(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	obj := validCinder()
	obj.Spec.Backup.Deployment.Resources = &corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("4Gi")},
	}

	g.Expect(w.Default(context.Background(), obj)).To(gomega.Succeed())

	g.Expect(obj.Spec.Backup.Deployment.Resources.Limits.Memory().String()).To(gomega.Equal("4Gi"))
	g.Expect(obj.Spec.Backup.Deployment.Resources.Requests).To(gomega.BeEmpty())
}

// The webhook writes no resources into any of the four blocks: a nil block
// stays nil, an empty one stays empty, and an explicit one is left as written.
func TestCinderDefault_LeavesResourcesAsWritten(t *testing.T) {
	explicit := &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("1Gi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("4Gi")},
	}
	for _, tc := range []struct {
		name      string
		resources *corev1.ResourceRequirements
	}{
		{name: "nil", resources: nil},
		{name: "empty", resources: &corev1.ResourceRequirements{}},
		{name: "explicit", resources: explicit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &CinderWebhook{}

			obj := validCinder()
			blocks := []*DeploymentSpec{
				&obj.Spec.API.Deployment, &obj.Spec.Scheduler.Deployment,
				&obj.Spec.Volume.Deployment, &obj.Spec.Backup.Deployment,
			}
			for _, b := range blocks {
				b.Resources = tc.resources.DeepCopy()
			}

			g.Expect(w.Default(context.Background(), obj)).To(gomega.Succeed())

			for _, b := range blocks {
				g.Expect(b.Resources).To(gomega.Equal(tc.resources))
			}
		})
	}
}

// A present volume/backup block arrives with replicas already at the schema
// default of three, and rewriting that to one would overwrite a value the
// submitter can see in their own manifest. The CEL rule rejects it instead, and
// an explicit strategy is left alone.
func TestCinderDefault_LeavesPresentSingletonBlocksAlone(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	obj := validCinder()
	obj.Spec.Volume.Deployment.Replicas = commonv1.DefaultReplicas
	obj.Spec.Backup.Deployment.Strategy = &appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
	}

	g.Expect(w.Default(context.Background(), obj)).To(gomega.Succeed())

	g.Expect(obj.Spec.Volume.Deployment.Replicas).To(gomega.Equal(commonv1.DefaultReplicas))
	g.Expect(obj.Spec.Backup.Deployment.Strategy.Type).To(gomega.Equal(appsv1.RollingUpdateDeploymentStrategyType))
}

// The service-user block stays optional: a Keystone-free deployment omits it
// together with spec.keystoneEndpoint, so the defaulter must not materialize it.
func TestCinderDefault_ServiceUserIdentity(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	absent := validCinder()
	absent.Spec.KeystoneEndpoint = ""
	absent.Spec.ServiceUser = nil
	g.Expect(w.Default(context.Background(), absent)).To(gomega.Succeed())
	g.Expect(absent.Spec.ServiceUser).To(gomega.BeNil())

	minimal := validCinder()
	minimal.Spec.ServiceUser = &ServiceUserSpec{
		SecretRef: commonv1.SecretRefSpec{Name: "cinder-service-password"},
	}
	g.Expect(w.Default(context.Background(), minimal)).To(gomega.Succeed())
	g.Expect(minimal.Spec.ServiceUser.Username).To(gomega.Equal("cinder"))
	g.Expect(minimal.Spec.ServiceUser.ProjectName).To(gomega.Equal("service"))
	g.Expect(minimal.Spec.ServiceUser.UserDomainName).To(gomega.Equal("Default"))
	g.Expect(minimal.Spec.ServiceUser.ProjectDomainName).To(gomega.Equal("Default"))
	g.Expect(minimal.Spec.ServiceUser.SecretRef.Key).To(gomega.Equal("password"))

	explicit := validCinder()
	explicit.Spec.ServiceUser = &ServiceUserSpec{
		Username:          "block-svc",
		ProjectName:       "volumes",
		UserDomainName:    "Corp",
		ProjectDomainName: "Corp",
		SecretRef:         commonv1.SecretRefSpec{Name: "custom-secret", Key: "custom-key"},
	}
	g.Expect(w.Default(context.Background(), explicit)).To(gomega.Succeed())
	g.Expect(explicit.Spec.ServiceUser.Username).To(gomega.Equal("block-svc"))
	g.Expect(explicit.Spec.ServiceUser.SecretRef.Key).To(gomega.Equal("custom-key"))
}

// The defaulter and the reconciler resolve the service user through the same
// EffectiveServiceUser, so a CR written past admission renders what an admitted
// one stores. Resolving never touches the spec it reads.
func TestCinderEffectiveServiceUser_MatchesTheDefaulter(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	g.Expect((&CinderSpec{}).EffectiveServiceUser()).To(gomega.BeNil())

	bypassed := validCinder()
	bypassed.Spec.ServiceUser = &ServiceUserSpec{
		ProjectName: "volumes",
		SecretRef:   commonv1.SecretRefSpec{Name: "cinder-service-password"},
	}
	effective := bypassed.Spec.EffectiveServiceUser()
	g.Expect(bypassed.Spec.ServiceUser.Username).To(gomega.BeEmpty(), "resolving leaves the spec alone")

	admitted := bypassed.DeepCopy()
	g.Expect(w.Default(context.Background(), admitted)).To(gomega.Succeed())
	g.Expect(admitted.Spec.ServiceUser).To(gomega.Equal(effective))
	g.Expect(effective.ProjectName).To(gomega.Equal("volumes"), "an explicit value is kept")
}

// Barbican is the only castellan key manager, so a present block that names none
// is filled rather than rejected — but a block that names one keeps it.
func TestCinderDefault_KeyManagerType(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	absent := validCinder()
	g.Expect(w.Default(context.Background(), absent)).To(gomega.Succeed())
	g.Expect(absent.Spec.KeyManager).To(gomega.BeNil())

	empty := validCinder()
	empty.Spec.KeyManager = &KeyManagerSpec{
		Barbican: &BarbicanKeyManagerSpec{Endpoint: "http://barbican.openstack.svc:9311"},
	}
	g.Expect(w.Default(context.Background(), empty)).To(gomega.Succeed())
	g.Expect(empty.Spec.KeyManager.Type).To(gomega.Equal(KeyManagerTypeBarbican))
}

// --- Validating webhook ---

func TestCinderValidateCreate_ValidSpecAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	_, err := w.ValidateCreate(context.Background(), validCinder())
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestCinderValidateCreate_ImageTagAndDigestAccepted pins the at-least-one
// image rule from the admitting side: a tag beside a digest is admitted.
func TestCinderValidateCreate_ImageTagAndDigestAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}
	o := validCinder()
	o.Spec.Image.Digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	_, err := w.ValidateCreate(context.Background(), o)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

func TestCinderValidateCreate_RejectionTable(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(o *Cinder)
		wantSub string
	}{
		{
			name:    "zero API replicas rejected",
			mutate:  func(o *Cinder) { o.Spec.API.Deployment.Replicas = 0 },
			wantSub: "replicas must be at least 1",
		},
		{
			name:    "image with neither tag nor digest rejected",
			mutate:  func(o *Cinder) { o.Spec.Image.Tag = "" },
			wantSub: "at least one of image.tag or image.digest must be set",
		},
		{
			name:    "database clusterRef and host both set rejected",
			mutate:  func(o *Cinder) { o.Spec.Database.Host = "mariadb.example.com" },
			wantSub: "exactly one of clusterRef or host",
		},
		{
			name: "dynamic credentials without clusterRef rejected",
			mutate: func(o *Cinder) {
				o.Spec.Database.ClusterRef = nil
				o.Spec.Database.Host = "mariadb.example.com"
				o.Spec.Database.CredentialsMode = commonv1.CredentialsModeDynamic
			},
			wantSub: "credentialsMode Dynamic requires clusterRef",
		},
		{
			name:    "cache clusterRef and servers both set rejected",
			mutate:  func(o *Cinder) { o.Spec.Cache.Servers = []string{"memcached-0:11211"} },
			wantSub: "exactly one of clusterRef or servers",
		},
		{
			// The cache reaches [coordination] backend_url through the verbatim INI
			// renderer, so a newline there injects arbitrary config lines.
			name: "cache server with a newline rejected",
			mutate: func(o *Cinder) {
				o.Spec.Cache.ClusterRef = nil
				o.Spec.Cache.Servers = []string{"memcached-0:11211\nauth_url = http://attacker.example/v3"}
			},
			wantSub: "must not contain a newline or carriage return",
		},
		{
			// The bus is required: the API hands every volume request to the
			// scheduler over it, so a Cinder without a broker accepts requests
			// nothing acts on.
			name:    "messaging with neither clusterRef nor secretRef rejected",
			mutate:  func(o *Cinder) { o.Spec.Messaging = commonv1.MessagingSpec{} },
			wantSub: "exactly one of clusterRef or secretRef",
		},
		{
			name: "messaging with both clusterRef and secretRef rejected",
			mutate: func(o *Cinder) {
				o.Spec.Messaging.SecretRef = &commonv1.SecretRefSpec{Name: "transport-url"}
			},
			wantSub: "exactly one of clusterRef or secretRef",
		},
		{
			// A second cinder-volume under the same host identity has the same
			// volume state open twice, which the NFS drivers refuse.
			name:    "volume replicas above one rejected",
			mutate:  func(o *Cinder) { o.Spec.Volume.Deployment.Replicas = 2 },
			wantSub: "volume/backup deployments run exactly one replica",
		},
		{
			// A rolling update overlaps the surge pod with the outgoing one, which
			// is the same collision by another route.
			name: "backup rolling-update strategy rejected",
			mutate: func(o *Cinder) {
				o.Spec.Backup.Deployment.Strategy = &appsv1.DeploymentStrategy{
					Type: appsv1.RollingUpdateDeploymentStrategyType,
				}
			},
			wantSub: "volume/backup deployments must use the Recreate strategy",
		},
		{
			// cinder passes both IDs to the volume API without resolving them
			// through Keystone, so an empty one creates the cached volumes under
			// nothing.
			name: "internalTenant with an empty userID rejected",
			mutate: func(o *Cinder) {
				o.Spec.InternalTenant = &InternalTenantSpec{ProjectID: "8f2b", UserID: ""}
			},
			wantSub: "userID must be set",
		},
		{
			name: "dbPurge zero retentionDays rejected",
			mutate: func(o *Cinder) {
				o.Spec.DBPurge = &DBPurgeSpec{RetentionDays: ptr.To(int32(0))}
			},
			wantSub: "retentionDays must be at least 1",
		},
		{
			// The schedule carries no CRD pattern, so the webhook's
			// cron.ParseStandard call is the only gate between a typo and a CronJob
			// the API server refuses to create.
			name: "dbPurge four-field schedule rejected",
			mutate: func(o *Cinder) {
				o.Spec.DBPurge = &DBPurgeSpec{Schedule: "* * * *"}
			},
			wantSub: "invalid cron expression",
		},
		{
			name:    "keystoneEndpoint without serviceUser rejected",
			mutate:  func(o *Cinder) { o.Spec.ServiceUser = nil },
			wantSub: "keystoneEndpoint and serviceUser must be set together",
		},
		{
			name:    "serviceUser without keystoneEndpoint rejected",
			mutate:  func(o *Cinder) { o.Spec.KeystoneEndpoint = "" },
			wantSub: "keystoneEndpoint and serviceUser must be set together",
		},
		{
			name: "keyManager without keystoneEndpoint rejected",
			mutate: func(o *Cinder) {
				o.Spec.KeystoneEndpoint = ""
				o.Spec.ServiceUser = nil
				o.Spec.KeyManager = &KeyManagerSpec{
					Type:     KeyManagerTypeBarbican,
					Barbican: &BarbicanKeyManagerSpec{Endpoint: "http://barbican.openstack.svc:9311"},
				}
			},
			wantSub: "keyManager requires keystoneEndpoint",
		},
		{
			name: "keyManager type without its block rejected",
			mutate: func(o *Cinder) {
				o.Spec.KeyManager = &KeyManagerSpec{Type: KeyManagerTypeBarbican}
			},
			wantSub: "exactly one key-manager block matching spec.keyManager.type",
		},
		{
			name: "keyManager block without its type rejected",
			mutate: func(o *Cinder) {
				o.Spec.KeyManager = &KeyManagerSpec{
					Type:     KeyManagerType("Vault"),
					Barbican: &BarbicanKeyManagerSpec{Endpoint: "http://barbican.openstack.svc:9311"},
				}
			},
			wantSub: "exactly one key-manager block matching spec.keyManager.type",
		},
		{
			name: "barbican endpoint without a scheme rejected",
			mutate: func(o *Cinder) {
				o.Spec.KeyManager = &KeyManagerSpec{
					Type:     KeyManagerTypeBarbican,
					Barbican: &BarbicanKeyManagerSpec{Endpoint: "barbican.openstack.svc:9311"},
				}
			},
			wantSub: "scheme must be http or https",
		},
		{
			name:    "glanceEndpoint without a host rejected",
			mutate:  func(o *Cinder) { o.Spec.GlanceEndpoint = "http://" },
			wantSub: "URL must include a host",
		},
		{
			// The drain window between the end of the preStop sleep and SIGKILL must
			// stay positive, and a uWSGI request kill must fit inside it.
			name: "uwsgi harakiri beyond the drain window rejected",
			mutate: func(o *Cinder) {
				o.Spec.API.UWSGI = &UWSGISpec{Harakiri: ptr.To(int32(60))}
			},
			wantSub: "harakiri (60) must be strictly less than",
		},
		{
			name: "scheduler preStop sleep beyond the grace period rejected",
			mutate: func(o *Cinder) {
				o.Spec.Scheduler.Deployment.PreStopSleepSeconds = ptr.To(int64(30))
			},
			wantSub: "preStopSleepSeconds (30) must be strictly less than",
		},
		{
			name: "volume resource request above its limit rejected",
			mutate: func(o *Cinder) {
				o.Spec.Volume.Deployment.Resources = &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")},
					Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
				}
			},
			wantSub: "memory request must not exceed limit",
		},
		{
			name: "autoscaling without a utilization target rejected",
			mutate: func(o *Cinder) {
				o.Spec.Autoscaling = &AutoscalingSpec{MaxReplicas: 5}
			},
			wantSub: "at least one of targetCPUUtilization or targetMemoryUtilization",
		},
		{
			name: "networkPolicy without an ingress source rejected",
			mutate: func(o *Cinder) {
				o.Spec.NetworkPolicy = &NetworkPolicySpec{}
			},
			wantSub: "at least one ingress source must be specified",
		},
		{
			name: "gateway without a hostname rejected",
			mutate: func(o *Cinder) {
				o.Spec.Gateway = &GatewaySpec{ParentRef: GatewayParentRefSpec{Name: "gateway"}}
			},
			wantSub: "hostname must be set when spec.gateway is configured",
		},
		{
			// A Keystone-free Cinder renders auth_strategy = noauth, which takes the
			// project from the request URL and validates no token, so publishing it
			// through a Gateway serves every volume operation unauthenticated.
			name: "gateway without keystoneEndpoint rejected",
			mutate: func(o *Cinder) {
				o.Spec.KeystoneEndpoint = ""
				o.Spec.ServiceUser = nil
				o.Spec.Gateway = &GatewaySpec{
					Hostname:  "cinder.example.com",
					ParentRef: GatewayParentRefSpec{Name: "gateway"},
				}
			},
			wantSub: "gateway requires keystoneEndpoint",
		},
		{
			name: "unsupported logging level rejected",
			mutate: func(o *Cinder) {
				o.Spec.Logging = &LoggingSpec{Level: "TRACE"}
			},
			wantSub: "Unsupported value",
		},
		{
			name: "empty per-logger name rejected",
			mutate: func(o *Cinder) {
				o.Spec.Logging = &LoggingSpec{PerLoggerLevels: map[string]string{"": "INFO"}}
			},
			wantSub: "logger name must not be empty",
		},
		{
			// A logger name renders into the [DEFAULT] default_log_levels CSV, which
			// the INI renderer writes verbatim, so a newline injects config lines the
			// same way an extraConfig key would.
			name: "per-logger name with a newline rejected",
			mutate: func(o *Cinder) {
				o.Spec.Logging = &LoggingSpec{PerLoggerLevels: map[string]string{
					"cinder\ntransport_url = rabbit://attacker": "DEBUG",
				}}
			},
			wantSub: "logger name must not contain a newline or carriage return",
		},
		{
			// The map values cannot be expressed as a CRD enum on
			// additionalProperties, so the webhook is the only gate on them.
			name: "per-logger level outside the enum rejected",
			mutate: func(o *Cinder) {
				o.Spec.Logging = &LoggingSpec{PerLoggerLevels: map[string]string{"cinder": "VERBOSE"}}
			},
			wantSub: "level must be one of DEBUG, INFO, WARNING, ERROR, CRITICAL",
		},
		{
			name: "empty extraConfig section rejected",
			mutate: func(o *Cinder) {
				o.Spec.ExtraConfig = map[string]map[string]string{"": {"debug": "true"}}
			},
			wantSub: "extraConfig section name must not be empty",
		},
		{
			name: "empty extraConfig key rejected",
			mutate: func(o *Cinder) {
				o.Spec.ExtraConfig = map[string]map[string]string{"DEFAULT": {"": "true"}}
			},
			wantSub: "extraConfig key must not be empty",
		},
		{
			name: "extraConfig section with a newline rejected",
			mutate: func(o *Cinder) {
				o.Spec.ExtraConfig = map[string]map[string]string{
					"DEFAULT]\n[profiler": {"enabled": "true"},
				}
			},
			wantSub: "extraConfig section name must not contain a newline or carriage return",
		},
		{
			// The rendered INI writes "%s = %s" verbatim, so a newline in a value
			// smuggles a whole key past the ownership and catalog gates — they key on
			// (section, key) names and never look inside a value. auth_strategy is
			// exactly the key that gate exists for: anything but keystone serves the
			// API through a pipeline without token validation.
			name: "extraConfig value with a newline rejected",
			mutate: func(o *Cinder) {
				o.Spec.ExtraConfig = map[string]map[string]string{
					"DEFAULT": {"debug": "true\nauth_strategy = noauth"},
				}
			},
			wantSub: "extraConfig key and value must not contain a newline or carriage return",
		},
		{
			name: "verticalAutoscaling beside autoscaling rejected",
			mutate: func(o *Cinder) {
				o.Spec.Autoscaling = &AutoscalingSpec{MaxReplicas: 5, TargetCPUUtilization: ptr.To(int32(80))}
				o.Spec.API.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{UpdateMode: "Off"}
			},
			wantSub: "spec.api.deployment.verticalAutoscaling: Forbidden: cannot be set while spec.autoscaling scales the same Deployment",
		},
		{
			name: "verticalAutoscaling foreign resource rejected",
			mutate: func(o *Cinder) {
				o.Spec.API.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{
					UpdateMode: "Off",
					MinAllowed: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
				}
			},
			wantSub: `spec.api.deployment.verticalAutoscaling.minAllowed[ephemeral-storage]: Unsupported value: "ephemeral-storage"`,
		},
		{
			name: "verticalAutoscaling minAllowed above maxAllowed rejected",
			mutate: func(o *Cinder) {
				o.Spec.API.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{
					UpdateMode: "Off",
					MinAllowed: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
					MaxAllowed: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
				}
			},
			wantSub: `spec.api.deployment.verticalAutoscaling.minAllowed[cpu]: Invalid value: "2": must not exceed maxAllowed`,
		},
		{
			name: "verticalAutoscaling updateMode outside the enum rejected",
			mutate: func(o *Cinder) {
				o.Spec.API.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{UpdateMode: "Sometimes"}
			},
			wantSub: `spec.api.deployment.verticalAutoscaling.updateMode: Unsupported value: "Sometimes"`,
		},
		{
			name: "verticalAutoscaling minReplicas zero rejected",
			mutate: func(o *Cinder) {
				o.Spec.API.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{UpdateMode: "Auto", MinReplicas: ptr.To(int32(0))}
			},
			wantSub: "spec.api.deployment.verticalAutoscaling.minReplicas: Invalid value: 0: must be at least 1",
		},
		{
			name: "scheduler verticalAutoscaling foreign resource rejected",
			mutate: func(o *Cinder) {
				o.Spec.Scheduler.Deployment.VerticalAutoscaling = &VerticalAutoscalingSpec{
					UpdateMode: "Off",
					MinAllowed: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
				}
			},
			wantSub: `spec.scheduler.deployment.verticalAutoscaling.minAllowed[ephemeral-storage]: Unsupported value: "ephemeral-storage"`,
		},
		{
			name:    "openStackRelease below the release floor rejected",
			mutate:  func(o *Cinder) { o.Spec.OpenStackRelease = "2025.2" },
			wantSub: `spec.openStackRelease: Invalid value: "2025.2": must be 2026.1 or later`,
		},
		{
			name: "podDisruptionBudget with both fields rejected",
			mutate: func(o *Cinder) {
				o.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(1)), MaxUnavailable: ptr.To(intstr.FromInt32(1))}
			},
			wantSub: `spec.podDisruptionBudget: Invalid value: {"minAvailable":1,"maxUnavailable":1}: exactly one of minAvailable or maxUnavailable must be set`,
		},
		{
			name: "empty podDisruptionBudget rejected",
			mutate: func(o *Cinder) {
				o.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{}
			},
			wantSub: `spec.podDisruptionBudget: Invalid value: {}: exactly one of minAvailable or maxUnavailable must be set`,
		},
		{
			name: "malformed podDisruptionBudget value rejected",
			mutate: func(o *Cinder) {
				o.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MaxUnavailable: ptr.To(intstr.FromString("half"))}
			},
			wantSub: `spec.podDisruptionBudget.maxUnavailable: Invalid value: "half": must be a non-negative integer or a percentage from 0% to 100%`,
		},
		{
			name: "podDisruptionBudget blocking drains at the replica count rejected",
			mutate: func(o *Cinder) {
				o.Spec.API.Deployment.Replicas = 3
				o.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(3))}
			},
			wantSub: `spec.podDisruptionBudget.minAvailable: Invalid value: "3": allows no voluntary eviction at a lower replica bound of 3`,
		},
		{
			name: "podDisruptionBudget blocking drains at the HPA minimum rejected",
			mutate: func(o *Cinder) {
				o.Spec.Autoscaling = &AutoscalingSpec{MinReplicas: ptr.To(int32(1)), MaxReplicas: 5, TargetCPUUtilization: ptr.To(int32(80))}
				o.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(1))}
			},
			wantSub: `spec.podDisruptionBudget.minAvailable: Invalid value: "1": allows no voluntary eviction at a lower replica bound of 1`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &CinderWebhook{}
			obj := validCinder()
			tc.mutate(obj)

			_, err := w.ValidateCreate(context.Background(), obj)
			g.Expect(err).To(gomega.HaveOccurred())
			g.Expect(err.Error()).To(gomega.ContainSubstring(tc.wantSub))
		})
	}
}

// A podDisruptionBudget that allows one voluntary eviction at the lower
// replica bound is admitted, and so is a Cinder without one.
func TestCinderValidate_PodDisruptionBudgetAccepted(t *testing.T) {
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
			obj := validCinder()
			obj.Spec.API.Deployment.Replicas = tc.replicas
			obj.Spec.PodDisruptionBudget = tc.budget

			_, err := (&CinderWebhook{}).ValidateCreate(context.Background(), obj)
			g.Expect(err).NotTo(gomega.HaveOccurred())
		})
	}
}

// Lowering the replica count below what a stored budget tolerates is rejected
// in the same update, so the budget never blocks a drain.
func TestCinderValidateUpdate_ReplicasBelowPodDisruptionBudget(t *testing.T) {
	g := gomega.NewWithT(t)
	oldObj := validCinder()
	oldObj.Spec.API.Deployment.Replicas = 3
	oldObj.Spec.PodDisruptionBudget = &commonv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(2))}
	newObj := oldObj.DeepCopy()
	newObj.Spec.API.Deployment.Replicas = 1

	_, err := (&CinderWebhook{}).ValidateUpdate(context.Background(), oldObj, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring(`spec.podDisruptionBudget.minAvailable: Invalid value: "2": allows no voluntary eviction at a lower replica bound of 1`))
}

// TestCinderValidate_ReleaseFloor pins the release floor on spec.openStackRelease:
// a create at 2026.1 is admitted, a change to a release below it is rejected,
// and an update that keeps a stored release below it is admitted with one
// warning, so the CR stays editable.
func TestCinderValidate_ReleaseFloor(t *testing.T) {
	w := &CinderWebhook{}

	t.Run("create at the floor accepted", func(t *testing.T) {
		g := gomega.NewWithT(t)
		obj := validCinder()
		obj.Spec.OpenStackRelease = "2026.1"
		_, err := w.ValidateCreate(context.Background(), obj)
		g.Expect(err).NotTo(gomega.HaveOccurred())
	})

	t.Run("update keeping a release below the floor warns", func(t *testing.T) {
		g := gomega.NewWithT(t)
		oldObj := validCinder()
		oldObj.Spec.OpenStackRelease = "2025.2"
		newObj := oldObj.DeepCopy()
		warnings, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(warnings).To(gomega.HaveExactElements(gomega.ContainSubstring("below 2026.1")))
	})

	t.Run("update to a release below the floor rejected", func(t *testing.T) {
		g := gomega.NewWithT(t)
		oldObj := validCinder()
		newObj := oldObj.DeepCopy()
		newObj.Spec.OpenStackRelease = "2025.2"
		_, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
		g.Expect(err).To(gomega.HaveOccurred())
		g.Expect(err.Error()).To(gomega.ContainSubstring("openStackRelease"))
		g.Expect(err.Error()).To(gomega.ContainSubstring("2026.1 or later"))
	})

	t.Run("update between supported releases accepted", func(t *testing.T) {
		g := gomega.NewWithT(t)
		oldObj := validCinder()
		newObj := oldObj.DeepCopy()
		newObj.Spec.OpenStackRelease = "2026.2"
		warnings, err := w.ValidateUpdate(context.Background(), oldObj, newObj)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(warnings).NotTo(gomega.ContainElement(gomega.ContainSubstring("below 2026.1")))
	})
}

func TestCinderValidateCreate_NameLengthBoundedByPurgeCronJob(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	atLimit := validCinder()
	atLimit.Name = strings.Repeat("c", MaxCinderNameLength)
	_, err := w.ValidateCreate(context.Background(), atLimit)
	g.Expect(err).NotTo(gomega.HaveOccurred(),
		"a name that still fits the 52-character CronJob budget must be accepted")

	tooLong := validCinder()
	tooLong.Name = strings.Repeat("c", MaxCinderNameLength+1)
	_, err = w.ValidateCreate(context.Background(), tooLong)
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("metadata.name")))
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("db-purge")))
}

// The bound is create-only. metadata.name is immutable, so on update it could
// only ever fire against a CR a pre-upgrade operator already admitted — and the
// validating webhook registers the update verb, so it also sees the
// finalizer-removal update reconcileDelete issues. Rejecting that would wedge the
// grandfathered CR in Terminating forever, with no field left to edit to repair
// it.
func TestCinderValidateUpdate_OverlongNameStaysUpdatable(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	grandfathered := validCinder()
	grandfathered.Name = strings.Repeat("c", MaxCinderNameLength+1)
	grandfathered.Finalizers = []string{"cinder.openstack.c5c3.io/finalizer"}

	deleting := grandfathered.DeepCopy()
	deleting.Finalizers = nil

	_, err := w.ValidateUpdate(context.Background(), grandfathered, deleting)
	g.Expect(err).NotTo(gomega.HaveOccurred(),
		"an over-long grandfathered CR must stay updatable, or its deletion never completes")
}

// --- extraConfig ---

// The Rejected owned keys are refused whatever the catalog says. The two privsep
// sections are the case that pins the ordering: no catalog enumerates them
// (oslo.privsep registers them at runtime), yet the ownership registry exempts
// their keys from the catalog scan, so the rejection names the ownership rule and
// never the missing section.
func TestCinderValidate_ExtraConfigRejectedOwnedKeys(t *testing.T) {
	tests := []struct {
		name        string
		extraConfig map[string]map[string]string
		wantSub     string
	}{
		{
			name:        "auth_strategy rejected",
			extraConfig: map[string]map[string]string{"DEFAULT": {"auth_strategy": "noauth"}},
			wantSub:     "auth_strategy is managed via operator-computed and must not be set in extraConfig",
		},
		{
			name:        "transport_url rejected",
			extraConfig: map[string]map[string]string{"DEFAULT": {"transport_url": "rabbit://user:pw@broker"}},
			wantSub:     "transport_url is managed via spec.messaging",
		},
		{
			name:        "privsep capabilities rejected",
			extraConfig: map[string]map[string]string{"cinder_sys_admin": {"capabilities": "CAP_SYS_ADMIN"}},
			wantSub:     "capabilities is managed via operator-computed",
		},
		{
			name:        "os-brick privsep helper_command rejected",
			extraConfig: map[string]map[string]string{"privsep_osbrick": {"helper_command": "/bin/sh"}},
			wantSub:     "helper_command is managed via operator-computed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &CinderWebhook{}

			obj := validCinder()
			obj.Spec.ExtraConfig = tc.extraConfig
			_, err := w.ValidateCreate(context.Background(), obj)
			g.Expect(err).To(gomega.HaveOccurred())
			g.Expect(err.Error()).To(gomega.ContainSubstring(tc.wantSub))
			g.Expect(err.Error()).NotTo(gomega.ContainSubstring("option catalog"),
				"an owned key is exempt from the catalog scan, so only the ownership rule may fire")
		})
	}
}

// The request bounds are Reported, not Rejected: raising one through extraConfig
// is how a deployment whose calls legitimately run longer keeps them working.
func TestCinderValidate_ExtraConfigRequestBoundsAdmitted(t *testing.T) {
	for _, tc := range []struct {
		section, key, value string
	}{
		{"DEFAULT", "glance_request_timeout", "300"},
		{"keystone_authtoken", "http_connect_timeout", "30"},
		{"service_user", "timeout", "120"},
		{"nova", "timeout", "120"},
		{"barbican", "timeout", "120"},
	} {
		t.Run(tc.section+" "+tc.key, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &CinderWebhook{}

			obj := validCinder()
			obj.Spec.ExtraConfig = map[string]map[string]string{tc.section: {tc.key: tc.value}}
			_, err := w.ValidateCreate(context.Background(), obj)
			g.Expect(err).NotTo(gomega.HaveOccurred())
		})
	}
}

// A backend's own section is rendered from its CinderBackend CR, so naming it in
// extraConfig reaches the catalog as a section it does not know.
func TestCinderValidate_ExtraConfigBackendSectionRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	obj := validCinder()
	obj.Spec.ExtraConfig = map[string]map[string]string{
		"nfs1": {"volume_backend_name": "nfs1"},
	}
	_, err := w.ValidateCreate(context.Background(), obj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("no such section in the cinder 2026.1 option catalog"))
}

func TestCinderValidate_ExtraConfigUnknownOptionRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	obj := validCinder()
	obj.Spec.ExtraConfig = map[string]map[string]string{
		"DEFAULT": {"not_an_option": "x"},
	}
	_, err := w.ValidateCreate(context.Background(), obj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("no such option in the cinder 2026.1 option catalog"))
}

// A deprecated-but-accepted option is admitted and reported: the catalog knows
// the replacement, so the warning names it rather than leaving the user with an
// option cinder ignores at runtime.
func TestCinderValidate_ExtraConfigDeprecatedOptionWarns(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	obj := validCinder()
	obj.Spec.ExtraConfig = map[string]map[string]string{
		"DEFAULT": {"logfile": "/var/log/cinder/cinder.log"},
	}

	warnings, err := w.ValidateCreate(context.Background(), obj)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(warnings).To(gomega.ConsistOf(gomega.ContainSubstring(
		"deprecated option in cinder 2026.1, replaced by [DEFAULT] log_file")))
}

// A release the build ships no catalog for must not block admission: the check
// fails open with exactly one warning, and the two misses are distinguishable.
func TestCinderValidate_ExtraConfigFailsOpenWithoutCatalog(t *testing.T) {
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
			w := &CinderWebhook{}

			obj := validCinder()
			obj.Spec.OpenStackRelease = tc.release
			// An option no catalog carries: with a catalog resolved this would be a
			// rejection, so the acceptance below is attributable to the fail-open path.
			obj.Spec.ExtraConfig = map[string]map[string]string{
				"DEFAULT": {"not_an_option": "x"},
			}

			warnings, err := w.ValidateCreate(context.Background(), obj)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(warnings).To(gomega.ConsistOf(gomega.ContainSubstring(tc.wantSub)))
		})
	}
}

// Neither shape of "no overrides" may produce a warning or an error: both are the
// ordinary case.
func TestCinderValidate_ExtraConfigAbsentAndEmptyAccepted(t *testing.T) {
	for _, tc := range []struct {
		name        string
		extraConfig map[string]map[string]string
	}{
		{name: "nil map accepted", extraConfig: nil},
		{name: "empty map accepted", extraConfig: map[string]map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &CinderWebhook{}

			obj := validCinder()
			obj.Spec.ExtraConfig = tc.extraConfig
			warnings, err := w.ValidateCreate(context.Background(), obj)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(warnings).To(gomega.BeEmpty())
		})
	}
}

// The catalog check is re-run on update only when one of its inputs changed, so a
// CR whose extraConfig went stale-invalid against a regenerated catalog stays
// editable through every other field.
func TestCinderValidateUpdate_ExtraConfigCatalogGate(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	stale := validCinder()
	stale.Spec.ExtraConfig = map[string]map[string]string{
		"DEFAULT": {"not_an_option": "x"},
	}

	scaled := stale.DeepCopy()
	scaled.Spec.API.Deployment.Replicas = 5
	_, err := w.ValidateUpdate(context.Background(), stale, scaled)
	g.Expect(err).NotTo(gomega.HaveOccurred(),
		"an edit that leaves extraConfig and the release alone must not re-run the catalog check")

	edited := stale.DeepCopy()
	edited.Spec.ExtraConfig = map[string]map[string]string{
		"DEFAULT": {"still_not_an_option": "x"},
	}
	_, err = w.ValidateUpdate(context.Background(), stale, edited)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("no such option in the cinder 2026.1 option catalog"))
}

// --- Warnings ---

// Shortening the retention window is the one edit on this CR that destroys data
// at the next firing with no undo, and a typo is indistinguishable from an
// intended change at admission time. The warning is what echoes it back.
func TestCinderValidateUpdate_WarnsOnReducedDBPurgeRetention(t *testing.T) {
	newObjWith := func(p *DBPurgeSpec) *Cinder {
		o := validCinder()
		o.Spec.DBPurge = p
		return o
	}
	tests := []struct {
		name     string
		old, new *DBPurgeSpec
		wantWarn bool
	}{
		{
			name:     "explicit reduction warns",
			old:      &DBPurgeSpec{RetentionDays: ptr.To(int32(30))},
			new:      &DBPurgeSpec{RetentionDays: ptr.To(int32(1))},
			wantWarn: true,
		},
		{
			// An unset field resolves to the operator default, so setting a value
			// below it is just as much a reduction as lowering an explicit one.
			name:     "reduction below the resolved default warns",
			old:      nil,
			new:      &DBPurgeSpec{RetentionDays: ptr.To(int32(7))},
			wantWarn: true,
		},
		{
			name:     "raising the retention is silent",
			old:      &DBPurgeSpec{RetentionDays: ptr.To(int32(7))},
			new:      &DBPurgeSpec{RetentionDays: ptr.To(int32(90))},
			wantWarn: false,
		},
		{
			// Dropping the block restores the default (30), which is a widening from
			// 7 — not a reduction to zero.
			name:     "dropping the block below the default is silent",
			old:      &DBPurgeSpec{RetentionDays: ptr.To(int32(7))},
			new:      nil,
			wantWarn: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			w := &CinderWebhook{}

			warnings, err := w.ValidateUpdate(context.Background(), newObjWith(tc.old), newObjWith(tc.new))
			g.Expect(err).NotTo(gomega.HaveOccurred())
			if tc.wantWarn {
				g.Expect(warnings).To(gomega.ContainElement(
					gomega.ContainSubstring("spec.dbPurge.retentionDays reduced"),
				))
				return
			}
			g.Expect(warnings).NotTo(gomega.ContainElement(
				gomega.ContainSubstring("spec.dbPurge.retentionDays reduced"),
			))
		})
	}
}

// --- spec.targetClusterRef (multicluster routing) ---
//
// The webhook twin of the two transition CEL rules on CinderSpec. Both layers
// carry the rule so it still holds for a CR that reaches the webhook through a
// schema bypass, where re-pointing the ref would abandon every child the
// reconciler placed on the old cluster.

// TestCinderValidateUpdate_TargetClusterRefAddedRejected covers the presence
// flip upwards: the children of a CR created without a target cluster live on
// the management cluster, so naming one afterwards is rejected.
func TestCinderValidateUpdate_TargetClusterRefAddedRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}
	old := validCinder()
	newObj := validCinder()
	newObj.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}

	_, err := w.ValidateUpdate(context.Background(), old, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("targetClusterRef is immutable"))
}

// TestCinderValidateUpdate_TargetClusterRefRemovedRejected covers the presence
// flip downwards: dropping the ref would strand the children on the cluster it
// named.
func TestCinderValidateUpdate_TargetClusterRefRemovedRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}
	old := validCinder()
	old.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}
	newObj := validCinder()

	_, err := w.ValidateUpdate(context.Background(), old, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("targetClusterRef is immutable"))
}

// TestCinderValidateUpdate_TargetClusterRefChangedRejected covers a rename,
// which would re-point the reconciler at a cluster that holds none of the
// children.
func TestCinderValidateUpdate_TargetClusterRefChangedRejected(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}
	old := validCinder()
	old.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}
	newObj := validCinder()
	newObj.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-2"}

	_, err := w.ValidateUpdate(context.Background(), old, newObj)
	g.Expect(err).To(gomega.HaveOccurred())
	g.Expect(err.Error()).To(gomega.ContainSubstring("targetClusterRef is immutable"))
}

// TestCinderValidateUpdate_TargetClusterRefUnchangedAccepted proves the check
// freezes only the ref: an unrelated edit on a CR that names a target cluster
// still passes.
func TestCinderValidateUpdate_TargetClusterRefUnchangedAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}
	old := validCinder()
	old.Spec.TargetClusterRef = &commonv1.TargetClusterRefSpec{Name: "edge-1"}
	newObj := old.DeepCopy()
	newObj.Spec.API.Deployment.Replicas = 5

	_, err := w.ValidateUpdate(context.Background(), old, newObj)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

func TestCinderValidateDelete_AlwaysAccepts(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}

	warnings, err := w.ValidateDelete(context.Background(), validCinder())
	g.Expect(warnings).To(gomega.BeNil())
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// --- Node placement and spec.jobs validation ---

func TestCinderValidate_NodePlacementRejected(t *testing.T) {
	for _, block := range []struct {
		name       string
		deployment func(o *Cinder) *commonv1.DeploymentSpec
		path       string
	}{
		{name: "spec.api.deployment", deployment: func(o *Cinder) *commonv1.DeploymentSpec { return &o.Spec.API.Deployment }, path: "spec.api.deployment"},
		{name: "spec.scheduler.deployment", deployment: func(o *Cinder) *commonv1.DeploymentSpec { return &o.Spec.Scheduler.Deployment }, path: "spec.scheduler.deployment"},
		{name: "spec.volume.deployment", deployment: func(o *Cinder) *commonv1.DeploymentSpec { return &o.Spec.Volume.Deployment }, path: "spec.volume.deployment"},
		{name: "spec.backup.deployment", deployment: func(o *Cinder) *commonv1.DeploymentSpec { return &o.Spec.Backup.Deployment }, path: "spec.backup.deployment"},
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
				o := validCinder()
				tc.mutate(block.deployment(o))

				_, err := (&CinderWebhook{}).ValidateCreate(context.Background(), o)
				g.Expect(err).To(gomega.HaveOccurred())
				g.Expect(err.Error()).To(gomega.ContainSubstring(tc.want))
			})
		}
	}
}

func TestCinderValidate_JobsRejected(t *testing.T) {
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
			w := &CinderWebhook{Client: fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()}
			o := validCinder()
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
func TestCinderValidateUpdate_FinalizerRemovalOnADeletingCRSkipsValidation(t *testing.T) {
	g := gomega.NewWithT(t)
	ctx := context.Background()
	w := &CinderWebhook{Client: fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()}

	stale := validCinder()
	stale.Spec.Jobs = &commonv1.JobSpec{JobBaseSpec: commonv1.JobBaseSpec{PriorityClassName: ptr.To("deleted-class")}}
	stale.Finalizers = []string{"cinder.openstack.c5c3.io/finalizer"}
	stale.DeletionTimestamp = ptr.To(metav1.Now())

	released := stale.DeepCopy()
	released.Finalizers = nil
	g.Expect(w.Default(ctx, released)).To(gomega.Succeed())

	_, err := w.ValidateUpdate(ctx, stale, released)
	g.Expect(err).NotTo(gomega.HaveOccurred(),
		"the finalizer removal must pass however the unchanged spec fares against today's rules")

	edited := released.DeepCopy()
	edited.Spec.API.Deployment.Replicas = 5
	_, err = w.ValidateUpdate(ctx, stale, edited)
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("spec.jobs.priorityClassName: Not found")),
		"a spec edit on a deleting CR is validated like any other")
}

func TestCinderValidate_EmptyJobsAccepted(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{Client: fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()}
	o := validCinder()
	o.Spec.Jobs = &commonv1.JobSpec{}

	_, err := w.ValidateCreate(context.Background(), o)
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestCinderValidate_AutoscalingTargetNeedsAPositiveRequest pins the HPA
// request check: the HorizontalPodAutoscaler divides the pods' usage by the
// sum of their containers' requests, so a zero CPU request under a CPU target
// is rejected at its field path, and the same CR without it is admitted.
func TestCinderValidate_AutoscalingTargetNeedsAPositiveRequest(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}
	withTarget := func() *Cinder {
		o := validCinder()
		o.Spec.Autoscaling = &AutoscalingSpec{
			MinReplicas:          ptr.To(int32(1)),
			MaxReplicas:          5,
			TargetCPUUtilization: ptr.To(int32(80)),
		}
		return o
	}

	o := withTarget()
	o.Spec.API.Deployment.Resources = &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")},
	}
	_, err := w.ValidateCreate(context.Background(), o)
	g.Expect(apierrors.IsInvalid(err)).To(gomega.BeTrue(), "%v", err)
	g.Expect(err.Error()).To(gomega.ContainSubstring("spec.api.deployment.resources.requests.cpu"))
	g.Expect(err.Error()).To(gomega.ContainSubstring("cpu request must be greater than zero"))

	_, err = w.ValidateCreate(context.Background(), withTarget())
	g.Expect(err).NotTo(gomega.HaveOccurred())
}

// TestCinderValidate_AutoscalingTargetsAndBehavior pins the target and behavior
// checks. A CPU target above 100 is admitted, since a container without a CPU
// limit may use more CPU than it requests; a zero target is rejected at the
// lower bound. A memory target above 100 is rejected while no container of the
// API pod names a memory limit above its request, because the render-time
// default makes request and limit equal. A scale-down window above 3600 s is
// rejected at its path.
func TestCinderValidate_AutoscalingTargetsAndBehavior(t *testing.T) {
	g := gomega.NewWithT(t)
	w := &CinderWebhook{}
	with := func(a *AutoscalingSpec) *Cinder {
		o := validCinder()
		o.Spec.API.Deployment.Resources = nil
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
	o.Spec.API.Deployment.Resources = api
	_, err = w.ValidateCreate(context.Background(), o)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	o = with(&AutoscalingSpec{TargetMemoryUtilization: ptr.To(int32(201))})
	o.Spec.API.Deployment.Resources = api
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

// TestPodSelectors pins each exported selector to the labels the pods of its
// Deployment carry, the maps the spread checks compare against.
func TestPodSelectors(t *testing.T) {
	g := gomega.NewWithT(t)
	base := func(component string) map[string]string {
		return map[string]string{
			"app.kubernetes.io/name":      "cinder",
			"app.kubernetes.io/instance":  "x",
			"app.kubernetes.io/component": component,
		}
	}
	g.Expect(APIPodSelector("x")).To(gomega.Equal(base("api")))
	g.Expect(SchedulerPodSelector("x")).To(gomega.Equal(base("scheduler")))
	// Each call returns a fresh map, so a caller cannot alias another's.
	a := SchedulerPodSelector("x")
	a["extra"] = "x"
	g.Expect(SchedulerPodSelector("x")).NotTo(gomega.HaveKey("extra"))
}
