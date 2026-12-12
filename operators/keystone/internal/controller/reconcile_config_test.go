// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"

	mariadbv1alpha1 "github.com/mariadb-operator/mariadb-operator/v26/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/config"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	keystonev1alpha1 "github.com/c5c3/cobaltcore/operators/keystone/api/v1alpha1"
)

// configTestScheme returns a runtime.Scheme with core, MariaDB and Keystone
// types registered for reconcileConfig and connection-Secret tests; the
// connection flow reads the MariaDB a managed spec names.
func configTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(s)
	_ = mariadbv1alpha1.AddToScheme(s)
	_ = keystonev1alpha1.AddToScheme(s)
	return s
}

// configTestKeystone returns a minimal Keystone CR for reconcileConfig tests
// using brownfield database and cache.
func configTestKeystone() *keystonev1alpha1.Keystone {
	return &keystonev1alpha1.Keystone{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-keystone",
			Namespace:  "default",
			Generation: 1,
			UID:        "test-uid-123",
		},
		Spec: keystonev1alpha1.KeystoneSpec{
			Deployment: keystonev1alpha1.DeploymentSpec{Replicas: 3},
			Image:      commonv1.ImageSpec{Repository: "ghcr.io/c5c3/keystone", Tag: "2026.1"},
			Database: commonv1.DatabaseSpec{
				Host:      "db.example.com",
				Port:      3306,
				Database:  "keystone",
				SecretRef: commonv1.SecretRefSpec{Name: "keystone-db-credentials"},
			},
			Cache: commonv1.CacheSpec{
				Backend: "dogpile.cache.pymemcache",
				Servers: []string{"mc-0:11211", "mc-1:11211"},
			},
			Fernet: keystonev1alpha1.FernetSpec{
				RotationSchedule: "0 0 * * 0",
				MaxActiveKeys:    3,
			},
			CredentialKeys: keystonev1alpha1.CredentialKeysSpec{
				RotationSchedule: "0 0 * * 0",
				MaxActiveKeys:    3,
			},
			Bootstrap: keystonev1alpha1.BootstrapSpec{
				AdminUser:              "admin",
				AdminPasswordSecretRef: commonv1.SecretRefSpec{Name: "keystone-admin"},
				Region:                 "RegionOne",
			},
		},
	}
}

// dbCredentialsSecret returns a Secret with username and password keys.
func dbCredentialsSecret(namespace, name, username, password string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Data: map[string][]byte{
			"username": []byte(username),
			"password": []byte(password),
		},
	}
}

// newConfigTestReconciler creates a KeystoneReconciler for config tests.
func newConfigTestReconciler(s *runtime.Scheme, objs ...client.Object) *KeystoneReconciler {
	cb := fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(&keystonev1alpha1.Keystone{})
	return &KeystoneReconciler{
		Client:   cb.Build(),
		Scheme:   s,
		Recorder: record.NewFakeRecorder(10),
	}
}

// getCreatedConfigMap retrieves the ConfigMap created by reconcileConfig.
func getCreatedConfigMap(ctx context.Context, c client.Client, namespace, name string) (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, cm); err != nil {
		return nil, err
	}
	return cm, nil
}

func TestReconcileConfig_ManagedDatabase_NoCredentialsInConfigMap(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.Database = commonv1.DatabaseSpec{
		ClusterRef: &corev1.LocalObjectReference{Name: "mariadb-cluster"},
		Database:   "keystone",
		SecretRef:  commonv1.SecretRefSpec{Name: "keystone-db-credentials"},
	}
	ks.Spec.Cache = commonv1.CacheSpec{
		Backend:    "dogpile.cache.pymemcache",
		ClusterRef: &corev1.LocalObjectReference{Name: "memcached-cluster"},
	}

	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "secret123")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(configMapName).To(HavePrefix("test-keystone-config-"))

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("[DEFAULT]"))
	g.Expect(keystoneConf).To(ContainSubstring("[token]"))
	g.Expect(keystoneConf).To(ContainSubstring("[fernet_tokens]"))
	g.Expect(keystoneConf).To(ContainSubstring("[cache]"))
	g.Expect(keystoneConf).To(ContainSubstring("[database]"))
	g.Expect(keystoneConf).To(ContainSubstring("[identity]"))
	g.Expect(keystoneConf).To(ContainSubstring("[oslo_middleware]"))
	g.Expect(keystoneConf).To(ContainSubstring("[oslo_policy]"))
	g.Expect(keystoneConf).To(ContainSubstring("[memcache]"))
	g.Expect(keystoneConf).To(ContainSubstring("[credential]"))

	// Managed database: credentials and host MUST NOT leak into the ConfigMap.
	// The placeholder is what oslo.config parses before the OS_DATABASE__CONNECTION
	// env override replaces it at runtime (/).
	g.Expect(keystoneConf).NotTo(ContainSubstring("secret123"))
	g.Expect(keystoneConf).NotTo(ContainSubstring("mariadb-cluster.default.svc"))
	g.Expect(keystoneConf).To(ContainSubstring(dbConnectionPlaceholder))

	// Managed cache: uses Service DNS name.
	g.Expect(keystoneConf).To(ContainSubstring("memcached-cluster:11211"))

	// keystone.conf must contain [paste_deploy] with config_file.
	g.Expect(keystoneConf).To(ContainSubstring("[paste_deploy]"))
	g.Expect(keystoneConf).To(ContainSubstring("config_file = /etc/keystone/keystone.conf.d/api-paste.ini"))

	// api-paste.ini must contain complete PasteDeploy configuration.
	apiPaste := cm.Data["api-paste.ini"]
	g.Expect(apiPaste).To(ContainSubstring("[pipeline:public_api]"))
	g.Expect(apiPaste).To(ContainSubstring("[composite:main]"))
	g.Expect(apiPaste).To(ContainSubstring("[app:admin_service]"))
	g.Expect(apiPaste).To(ContainSubstring("use = egg:keystone#service_v3"))
	g.Expect(apiPaste).To(ContainSubstring("[filter:cors]"))
	g.Expect(apiPaste).To(ContainSubstring("[filter:sizelimit]"))
	g.Expect(apiPaste).To(ContainSubstring("[filter:request_id]"))
	g.Expect(apiPaste).To(ContainSubstring("[filter:url_normalize]"))
	g.Expect(apiPaste).To(ContainSubstring("[filter:http_proxy_to_wsgi]"))
}

func TestReconcileConfig_BrownfieldDatabase_PlaceholderInsteadOfPassword(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "ks_user", "ks_pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	// Brownfield credentials MUST NOT appear in the ConfigMap.
	g.Expect(keystoneConf).NotTo(ContainSubstring("ks_pass"))
	g.Expect(keystoneConf).To(ContainSubstring(dbConnectionPlaceholder))
	// Placeholder appears exactly once — guards against accidental duplicate
	// rendering or template injection.
	g.Expect(strings.Count(keystoneConf, dbConnectionPlaceholder)).To(Equal(1))
	// scenario 1 regression guard: [database] section keeps its other
	// keys so the runtime config still tunes connection retries/recycling.
	g.Expect(keystoneConf).To(ContainSubstring("[database]"))
	g.Expect(keystoneConf).To(ContainSubstring("max_retries = -1"))
	g.Expect(keystoneConf).To(ContainSubstring("connection_recycle_time = 600"))
}

func TestReconcileConfig_SpecialCharactersInCredentials_DoNotLeakToConfigMap(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	// Credentials with special characters that previously had to be percent-encoded
	// into the ConfigMap. With they live only in the derived Secret, so
	// neither the raw nor the percent-encoded form should appear in keystone.conf.
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "user@domain", "p@ss:w/rd")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	for _, leaked := range []string{
		"p@ss:w/rd",
		"user@domain",
		"p%40ss%3Aw%2Frd",
		"user%40domain",
	} {
		g.Expect(keystoneConf).NotTo(ContainSubstring(leaked),
			"credential fragment %q must not appear in keystone.conf (raw or percent-encoded)", leaked)
	}
	g.Expect(keystoneConf).To(ContainSubstring(dbConnectionPlaceholder))
}

func TestReconcileConfig_BrownfieldCache(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("memcache_servers = mc-0:11211,mc-1:11211"))
}

// TestReconcileConfig_CacheSocketTimeout pins [cache] socket_timeout at
// 0.25 s (cache.SocketTimeout). With oslo.cache's default of 1.0 s a token
// request at four uWSGI threads waited about 12 s under a Memcached partition.
func TestReconcileConfig_CacheSocketTimeout(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(cm.Data["keystone.conf"]).To(MatchRegexp(`(?m)^\[cache\]\n(?:[^\[\n].*\n)*socket_timeout = 0\.25$`))
}

func TestReconcileConfig_ManagedCacheCustomReplicas(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.Database = commonv1.DatabaseSpec{
		Host:      "db.example.com",
		Port:      3306,
		Database:  "keystone",
		SecretRef: commonv1.SecretRefSpec{Name: "keystone-db-credentials"},
	}
	ks.Spec.Cache = commonv1.CacheSpec{
		Backend:    "dogpile.cache.pymemcache",
		ClusterRef: &corev1.LocalObjectReference{Name: "mc"},
		Replicas:   5,
	}

	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	// Managed cache: uses Service DNS name (replicas field unused for endpoint generation).
	g.Expect(keystoneConf).To(ContainSubstring("mc:11211"))
}

func TestReconcileConfig_PluginConfig(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.Plugins = []commonv1.PluginSpec{
		{
			Name:          "keycloak-backend",
			ConfigSection: "keycloak",
			Config: map[string]string{
				"server_url": "https://keycloak.example.com",
				"realm":      "openstack",
			},
		},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("[keycloak]"))
	g.Expect(keystoneConf).To(ContainSubstring("server_url = https://keycloak.example.com"))
	g.Expect(keystoneConf).To(ContainSubstring("realm = openstack"))
}

func TestReconcileConfig_ExtraConfigOverridesDefaults(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.ExtraConfig = map[string]map[string]string{
		"token": {
			"provider":   "jws",
			"expiration": "3600",
		},
		"custom_section": {
			"key1": "value1",
		},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	// ExtraConfig overrides default token provider.
	g.Expect(keystoneConf).To(ContainSubstring("provider = jws"))
	g.Expect(keystoneConf).NotTo(ContainSubstring("provider = fernet"))
	// ExtraConfig adds new sections.
	g.Expect(keystoneConf).To(ContainSubstring("[custom_section]"))
	g.Expect(keystoneConf).To(ContainSubstring("key1 = value1"))
	// ExtraConfig adds new keys to existing sections.
	g.Expect(keystoneConf).To(ContainSubstring("expiration = 3600"))
}

// TestReconcileConfig_UserConnectionParametersRenderIntoTheFile pins the opt-out
// of the API container's socket-timeout override: the file carries no
// connection_parameters by default, and a user value is merged under [database]
// as a free option (the key is not operator-owned), which is what drops the env
// variable.
func TestReconcileConfig_UserConnectionParametersRenderIntoTheFile(t *testing.T) {
	render := func(g *WithT, ks *keystonev1alpha1.Keystone) string {
		secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
		r := newConfigTestReconciler(configTestScheme(), ks, secret)

		configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
		g.Expect(err).NotTo(HaveOccurred())
		cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
		g.Expect(err).NotTo(HaveOccurred())
		return cm.Data["keystone.conf"]
	}

	t.Run("the default renders no connection_parameters", func(t *testing.T) {
		g := NewGomegaWithT(t)

		g.Expect(render(g, configTestKeystone())).NotTo(ContainSubstring("connection_parameters"))
	})

	t.Run("a user value lands under [database]", func(t *testing.T) {
		g := NewGomegaWithT(t)
		ks := configTestKeystone()
		ks.Spec.ExtraConfig = map[string]map[string]string{
			"database": {"connection_parameters": "read_timeout=60&write_timeout=60"},
		}

		// Every line between the [database] header and the option is a key of
		// that section: no other section header starts in between.
		g.Expect(render(g, ks)).To(MatchRegexp(
			`(?m)^\[database\]$(?:\n[^\[\n].*|\n)*\nconnection_parameters = read_timeout=60&write_timeout=60$`))
		cond := meta.FindStatusCondition(ks.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal(config.ConditionReasonNoOwnedKeysOverridden))
	})
}

func TestReconcileConfig_PolicyOverridesInlineRules(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.PolicyOverrides = &commonv1.PolicySpec{
		Rules: map[string]string{
			"identity:create_user": "role:admin",
			"identity:list_users":  "role:admin or role:reader",
		},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	// policy.yaml should be present.
	policyYAML := cm.Data["policy.yaml"]
	g.Expect(policyYAML).NotTo(BeEmpty())
	g.Expect(policyYAML).To(ContainSubstring("identity:create_user"))
	g.Expect(policyYAML).To(ContainSubstring("role:admin"))

	// oslo_policy section should be in keystone.conf.
	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("[oslo_policy]"))
	g.Expect(keystoneConf).To(ContainSubstring("policy_file = /etc/keystone/keystone.conf.d/policy.yaml"))
}

func TestReconcileConfig_PolicyOverridesConfigMapRef(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.PolicyOverrides = &commonv1.PolicySpec{
		ConfigMapRef: &corev1.LocalObjectReference{Name: "external-policy"},
	}

	policyCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "external-policy",
			Namespace: "default",
		},
		Data: map[string]string{
			"policy.yaml": "identity:get_user: \"role:reader\"\nidentity:delete_user: \"role:admin\"\n",
		},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret, policyCM)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	policyYAML := cm.Data["policy.yaml"]
	g.Expect(policyYAML).To(ContainSubstring("identity:get_user"))
	g.Expect(policyYAML).To(ContainSubstring("identity:delete_user"))

	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("[oslo_policy]"))
	g.Expect(keystoneConf).To(ContainSubstring("policy_file = /etc/keystone/keystone.conf.d/policy.yaml"))
}

func TestReconcileConfig_Middleware(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.Middleware = []commonv1.MiddlewareSpec{
		{
			Name:          "audit",
			FilterFactory: "keystonemiddleware.audit:filter_factory",
			Position:      commonv1.PipelinePositionAfter,
			Config: map[string]string{
				"audit_map_file": "/etc/keystone/api_audit_map.conf",
			},
		},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	apiPaste := cm.Data["api-paste.ini"]
	g.Expect(apiPaste).To(ContainSubstring("[pipeline:public_api]"))
	g.Expect(apiPaste).To(ContainSubstring("audit"))
	g.Expect(apiPaste).To(ContainSubstring("[filter:audit]"))
	g.Expect(apiPaste).To(ContainSubstring("paste.filter_factory = keystonemiddleware.audit:filter_factory"))
}

func TestReconcileConfig_ConfigMapNameContainsContentHash(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(configMapName).To(HavePrefix("test-keystone-config-"))
	// Name should be base name + "-" + 8-char hex hash.
	parts := strings.SplitN(configMapName, "test-keystone-config-", 2)
	g.Expect(parts).To(HaveLen(2))
	g.Expect(parts[1]).To(HaveLen(8))
}

func TestReconcileConfig_ImmutableConfigMapWithOwnerReference(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	// ConfigMap should be immutable.
	g.Expect(cm.Immutable).NotTo(BeNil())
	g.Expect(*cm.Immutable).To(BeTrue())

	// ConfigMap should have an owner reference pointing to the Keystone CR.
	g.Expect(cm.OwnerReferences).To(HaveLen(1))
	g.Expect(cm.OwnerReferences[0].Name).To(Equal("test-keystone"))
	g.Expect(cm.OwnerReferences[0].UID).To(Equal(ks.UID))
}

func TestReconcileConfig_CredentialKeysSectionPresent(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	// [credential] section must be present with correct values.
	g.Expect(keystoneConf).To(ContainSubstring("[credential]"))
	g.Expect(keystoneConf).To(ContainSubstring("key_repository = /etc/keystone/credential-keys"))
	g.Expect(keystoneConf).To(ContainSubstring("max_active_keys = 3"))
}

func TestReconcileConfig_CredentialKeysCustomMaxActiveKeys(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.CredentialKeys.MaxActiveKeys = 7
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("[credential]"))
	g.Expect(keystoneConf).To(ContainSubstring("max_active_keys = 7"))
}

func TestReconcileConfig_OsloPolicyEnforceScopeDefaults(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)

	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("[oslo_policy]"))
	g.Expect(keystoneConf).To(ContainSubstring("enforce_scope = true"))
	g.Expect(keystoneConf).To(ContainSubstring("enforce_new_defaults = true"))
}

// TestReconcileConfig_OsloPolicyEnforceScopeByRelease pins the release gate on
// [oslo_policy] enforce_scope: oslo.policy 6.0 (2026.2) removed the option and
// always enforces scope, so keystone.conf carries it below 2026.2 and for a tag
// that names no release, and not from 2026.2 on. enforce_new_defaults renders
// on every release.
func TestReconcileConfig_OsloPolicyEnforceScopeByRelease(t *testing.T) {
	tests := []struct {
		tag              string
		wantEnforceScope bool
	}{
		{tag: "2026.1", wantEnforceScope: true},
		{tag: "2026.2", wantEnforceScope: false},
		{tag: "2026.2-p1", wantEnforceScope: false},
		{tag: "2027.1", wantEnforceScope: false},
		{tag: "latest", wantEnforceScope: true},
	}
	for _, tc := range tests {
		t.Run(tc.tag, func(t *testing.T) {
			g := NewGomegaWithT(t)
			s := configTestScheme()

			ks := configTestKeystone()
			ks.Spec.Image.Tag = tc.tag
			secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
			r := newConfigTestReconciler(s, ks, secret)

			configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
			g.Expect(err).NotTo(HaveOccurred())

			cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
			g.Expect(err).NotTo(HaveOccurred())

			keystoneConf := cm.Data["keystone.conf"]
			g.Expect(keystoneConf).To(ContainSubstring("[oslo_policy]\n"))
			g.Expect(keystoneConf).To(ContainSubstring("enforce_new_defaults = true"))
			if tc.wantEnforceScope {
				g.Expect(keystoneConf).To(ContainSubstring("enforce_scope = true"))
			} else {
				g.Expect(keystoneConf).NotTo(ContainSubstring("enforce_scope"))
			}
		})
	}
}

func TestDBPort(t *testing.T) {
	tests := []struct {
		name     string
		keystone *keystonev1alpha1.Keystone
		expected int32
	}{
		{
			name: "explicit port",
			keystone: &keystonev1alpha1.Keystone{
				Spec: keystonev1alpha1.KeystoneSpec{
					Database: commonv1.DatabaseSpec{
						Port: 3307,
					},
				},
			},
			expected: 3307,
		},
		{
			name: "zero port defaults to 3306",
			keystone: &keystonev1alpha1.Keystone{
				Spec: keystonev1alpha1.KeystoneSpec{
					Database: commonv1.DatabaseSpec{
						Port: 0,
					},
				},
			},
			expected: 3306,
		},
		{
			name: "negative port defaults to 3306",
			keystone: &keystonev1alpha1.Keystone{
				Spec: keystonev1alpha1.KeystoneSpec{
					Database: commonv1.DatabaseSpec{
						Port: -1,
					},
				},
			},
			expected: 3306,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			result := dbPort(tt.keystone)
			g.Expect(result).To(Equal(tt.expected))
		})
	}
}

// pruneTestConfigMap creates a ConfigMap for pruning tests with an explicit
// CreationTimestamp, config-base label, and controller owner reference pointing
// to the given Keystone CR.
func pruneTestConfigMap(name, namespace, baseName string, owner *keystonev1alpha1.Keystone, creationTime time.Time) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			CreationTimestamp: metav1.NewTime(creationTime),
			Labels: map[string]string{
				config.ConfigBaseLabelKey: baseName,
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         keystonev1alpha1.GroupVersion.String(),
					Kind:               "Keystone",
					Name:               owner.Name,
					UID:                owner.UID,
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(true),
				},
			},
		},
		Data: map[string]string{"keystone.conf": "test"},
	}
}

// TestPruneStaleConfigMaps_deletesOldConfigMaps verifies that
// pruneStaleConfigMaps deletes ConfigMaps beyond the retain count using the
// correct baseName pattern (keystone.Name + "-config").
func TestPruneStaleConfigMaps_deletesOldConfigMaps(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ctx := context.Background()

	ks := configTestKeystone()
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// 5 historical ConfigMaps matching the baseName prefix, plus 1 current.
	currentCM := pruneTestConfigMap("test-keystone-config-current1", "default", "test-keystone-config", ks, baseTime.Add(5*time.Hour))
	hist := []*corev1.ConfigMap{
		pruneTestConfigMap("test-keystone-config-aaaa0001", "default", "test-keystone-config", ks, baseTime),
		pruneTestConfigMap("test-keystone-config-bbbb0002", "default", "test-keystone-config", ks, baseTime.Add(1*time.Hour)),
		pruneTestConfigMap("test-keystone-config-cccc0003", "default", "test-keystone-config", ks, baseTime.Add(2*time.Hour)),
		pruneTestConfigMap("test-keystone-config-dddd0004", "default", "test-keystone-config", ks, baseTime.Add(3*time.Hour)),
		pruneTestConfigMap("test-keystone-config-eeee0005", "default", "test-keystone-config", ks, baseTime.Add(4*time.Hour)),
	}
	// ConfigMap with a different baseName label — must NOT be pruned, proving
	// the wrapper uses the correct baseName (keystone.Name + "-config").
	otherCM := pruneTestConfigMap("test-keystone-other-abcd1234", "default", "test-keystone-other", ks, baseTime)

	objs := []client.Object{ks, currentCM, otherCM}
	for _, h := range hist {
		objs = append(objs, h)
	}
	r := newConfigTestReconciler(s, objs...)

	err := r.pruneStaleConfigMaps(ctx, r.Client, ks, "test-keystone-config-current1", jobMountLookup(r.Client, ks.Namespace))
	g.Expect(err).NotTo(HaveOccurred())

	// The 2 oldest historical ConfigMaps (T0, T1) should be deleted.
	for _, name := range []string{"test-keystone-config-aaaa0001", "test-keystone-config-bbbb0002"} {
		cm := &corev1.ConfigMap{}
		err := r.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, cm)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected %s to be deleted", name)
	}

	// ConfigMap with a different prefix must still exist.
	cm := &corev1.ConfigMap{}
	g.Expect(r.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-keystone-other-abcd1234"}, cm)).To(Succeed())
}

// TestPruneStaleConfigMaps_retainsRecentConfigMaps verifies that
// pruneStaleConfigMaps retains the 3 most recent historical ConfigMaps and
// the current one (4 total).
func TestPruneStaleConfigMaps_retainsRecentConfigMaps(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ctx := context.Background()

	ks := configTestKeystone()
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	currentCM := pruneTestConfigMap("test-keystone-config-current1", "default", "test-keystone-config", ks, baseTime.Add(5*time.Hour))
	hist := []*corev1.ConfigMap{
		pruneTestConfigMap("test-keystone-config-aaaa0001", "default", "test-keystone-config", ks, baseTime),
		pruneTestConfigMap("test-keystone-config-bbbb0002", "default", "test-keystone-config", ks, baseTime.Add(1*time.Hour)),
		pruneTestConfigMap("test-keystone-config-cccc0003", "default", "test-keystone-config", ks, baseTime.Add(2*time.Hour)),
		pruneTestConfigMap("test-keystone-config-dddd0004", "default", "test-keystone-config", ks, baseTime.Add(3*time.Hour)),
		pruneTestConfigMap("test-keystone-config-eeee0005", "default", "test-keystone-config", ks, baseTime.Add(4*time.Hour)),
	}

	objs := []client.Object{ks, currentCM}
	for _, h := range hist {
		objs = append(objs, h)
	}
	r := newConfigTestReconciler(s, objs...)

	err := r.pruneStaleConfigMaps(ctx, r.Client, ks, "test-keystone-config-current1", jobMountLookup(r.Client, ks.Namespace))
	g.Expect(err).NotTo(HaveOccurred())

	// Exactly 4 ConfigMaps should remain: current + 3 newest historical.
	var remaining corev1.ConfigMapList
	g.Expect(r.Client.List(ctx, &remaining, client.InNamespace("default"))).To(Succeed())
	g.Expect(remaining.Items).To(HaveLen(4))

	// Verify the retained ConfigMaps are the correct ones.
	for _, name := range []string{
		"test-keystone-config-current1",
		"test-keystone-config-cccc0003",
		"test-keystone-config-dddd0004",
		"test-keystone-config-eeee0005",
	} {
		cm := &corev1.ConfigMap{}
		g.Expect(r.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, cm)).To(Succeed(),
			"expected %s to be retained", name)
	}
}

// TestPruneStaleConfigMaps_KeepsRevisionsJobsStillMount verifies that the prune
// keeps a revision past the retain count while an unfinished Job mounts it or a
// CronJob template references it (through a projected volume here), and still
// deletes one only a finished Job mounted. The Deployment rollout gate in front
// of the prune does not cover these workloads.
func TestPruneStaleConfigMaps_KeepsRevisionsJobsStillMount(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ctx := context.Background()

	ks := configTestKeystone()
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	base := "test-keystone-config"
	objs := []client.Object{ks, pruneTestConfigMap("test-keystone-config-current1", "default", base, ks, baseTime.Add(9*time.Hour))}
	for i, name := range []string{"done0001", "jobs0002", "cron0003", "keep0004", "keep0005", "keep0006"} {
		objs = append(objs, pruneTestConfigMap(base+"-"+name, "default", base, ks, baseTime.Add(time.Duration(i)*time.Hour)))
	}
	configVolume := func(name string) corev1.Volume {
		return corev1.Volume{Name: "config", VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}},
		}}
	}
	finished := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "test-keystone-db-sync-old", Namespace: "default"},
		Spec:       batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{configVolume(base + "-done0001")}}}},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
		}},
	}
	running := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "test-keystone-bootstrap", Namespace: "default"},
		Spec:       batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{configVolume(base + "-jobs0002")}}}},
	}
	cron := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "test-keystone-trust-flush", Namespace: "default"},
		Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
				Name: "config",
				VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{
					ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: base + "-cron0003"}},
				}}}},
			}}}},
		}}},
	}
	r := newConfigTestReconciler(s, append(objs, finished, running, cron)...)

	g.Expect(r.pruneStaleConfigMaps(ctx, r.Client, ks, "test-keystone-config-current1", jobMountLookup(r.Client, ks.Namespace))).To(Succeed())

	cm := &corev1.ConfigMap{}
	g.Expect(apierrors.IsNotFound(r.Get(ctx, client.ObjectKey{Namespace: "default", Name: base + "-done0001"}, cm))).
		To(BeTrue(), "a revision only a finished Job mounted must be pruned")
	for _, name := range []string{"jobs0002", "cron0003", "keep0004", "keep0005", "keep0006", "current1"} {
		g.Expect(r.Get(ctx, client.ObjectKey{Namespace: "default", Name: base + "-" + name}, cm)).To(Succeed(),
			"expected %s to be retained", name)
	}
}

// TestPruneStaleConfigMaps_noopWithNoCandidates verifies that
// pruneStaleConfigMaps returns nil when only the current ConfigMap exists
func TestPruneStaleConfigMaps_noopWithNoCandidates(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ctx := context.Background()

	ks := configTestKeystone()
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	currentCM := pruneTestConfigMap("test-keystone-config-current1", "default", "test-keystone-config", ks, baseTime)
	r := newConfigTestReconciler(s, ks, currentCM)

	err := r.pruneStaleConfigMaps(ctx, r.Client, ks, "test-keystone-config-current1", jobMountLookup(r.Client, ks.Namespace))
	g.Expect(err).NotTo(HaveOccurred())

	// The current ConfigMap must still exist.
	cm := &corev1.ConfigMap{}
	g.Expect(r.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: "test-keystone-config-current1"}, cm)).To(Succeed())
}

// TestReconcileConfig_LoggingDefaultsEmitUseStderr verifies that the default
// LoggingSpec materialized by the webhook (Format=text, Level=INFO, Debug=false)
// renders use_stderr=true and debug=false into the keystone.conf [DEFAULT]
// section without emitting any Warning event.
func TestReconcileConfig_LoggingDefaultsEmitUseStderr(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.Logging = &keystonev1alpha1.LoggingSpec{
		Format: "text",
		Level:  "INFO",
		Debug:  ptr.To(false),
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("use_stderr = true"))
	g.Expect(keystoneConf).To(ContainSubstring("debug = false"))
	expectNoEvent(g, r)
}

// TestReconcileConfig_LoggingDebugNilRendersFalse verifies that a nil
// spec.logging.debug pointer (a CR that bypassed the defaulting webhook) renders
// debug=false into keystone.conf rather than panicking on a nil dereference.
func TestReconcileConfig_LoggingDebugNilRendersFalse(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.Logging = &keystonev1alpha1.LoggingSpec{
		Format: "text",
		Level:  "INFO",
		// Debug left nil — simulates a webhook-bypass CR.
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(cm.Data["keystone.conf"]).To(ContainSubstring("debug = false"))
}

// TestReconcileConfig_LoggingDebugTruePropagates verifies that
// spec.logging.debug=true propagates into the [DEFAULT].debug key of
// keystone.conf.
func TestReconcileConfig_LoggingDebugTruePropagates(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.Logging = &keystonev1alpha1.LoggingSpec{
		Format: "text",
		Level:  "INFO",
		Debug:  ptr.To(true),
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("debug = true"))
}

// TestReconcileConfig_LoggingTextPathOmitsLoggingConf verifies that when
// spec.logging.format=="text" the ConfigMap contains no logging.conf data
// key and keystone.conf [DEFAULT] does not contain log_config_append
func TestReconcileConfig_LoggingTextPathOmitsLoggingConf(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.Logging = &keystonev1alpha1.LoggingSpec{
		Format: "text",
		Level:  "INFO",
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(cm.Data).NotTo(HaveKey("logging.conf"))
	g.Expect(cm.Data["keystone.conf"]).NotTo(ContainSubstring("log_config_append"))
}

// TestReconcileConfig_LoggingJSONPathRendersLoggingConfAndAppend verifies
// that when spec.logging.format=="json" the ConfigMap contains a logging.conf
// data key wired to oslo_log.formatters.JSONFormatter on stderr and that
// keystone.conf [DEFAULT] gains log_config_append pointing at the rendered
// file.
func TestReconcileConfig_LoggingJSONPathRendersLoggingConfAndAppend(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.Logging = &keystonev1alpha1.LoggingSpec{
		Format: "json",
		Level:  "DEBUG",
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(cm.Data).To(HaveKey("logging.conf"))
	loggingConf := cm.Data["logging.conf"]
	g.Expect(loggingConf).To(ContainSubstring("[loggers]"))
	g.Expect(loggingConf).To(ContainSubstring("[handlers]"))
	g.Expect(loggingConf).To(ContainSubstring("[formatters]"))
	g.Expect(loggingConf).To(ContainSubstring("[logger_root]"))
	g.Expect(loggingConf).To(ContainSubstring("oslo_log.formatters.JSONFormatter"))
	g.Expect(loggingConf).To(ContainSubstring("sys.stderr"))
	g.Expect(loggingConf).To(ContainSubstring("level = DEBUG"))

	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring(
		"log_config_append = /etc/keystone/keystone.conf.d/logging.conf",
	))
}

// TestReconcileConfig_LoggingJSONToTextDropsLoggingConf verifies that a
// toggle from format=json back to format=text produces a new ConfigMap
// (different content hash, different name) without the logging.conf data
// key and without log_config_append in keystone.conf.
func TestReconcileConfig_LoggingJSONToTextDropsLoggingConf(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")

	// Distinct generations mirror the apiserver assigning a new generation on
	// each spec edit; the config-render cache keys on generation so the format
	// toggle forces a real re-render rather than a cache hit.
	ksJSON := configTestKeystone()
	ksJSON.Generation = 1
	ksJSON.Spec.Logging = &keystonev1alpha1.LoggingSpec{Format: "json", Level: "INFO"}
	r := newConfigTestReconciler(s, ksJSON, secret)
	cmJSONName, err := r.reconcileConfig(context.Background(), r.Client, ksJSON, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cmJSON, err := getCreatedConfigMap(context.Background(), r.Client, "default", cmJSONName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cmJSON.Data).To(HaveKey("logging.conf"))

	ksText := configTestKeystone()
	ksText.Generation = 2
	ksText.Spec.Logging = &keystonev1alpha1.LoggingSpec{Format: "text", Level: "INFO"}
	cmTextName, err := r.reconcileConfig(context.Background(), r.Client, ksText, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cmTextName).NotTo(Equal(cmJSONName),
		"format toggle must produce a new ConfigMap name to roll the Deployment")

	cmText, err := getCreatedConfigMap(context.Background(), r.Client, "default", cmTextName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cmText.Data).NotTo(HaveKey("logging.conf"))
	g.Expect(cmText.Data["keystone.conf"]).NotTo(ContainSubstring("log_config_append"))
}

// TestReconcileConfig_LoggingPerLoggerLevelsDeterministicOrder verifies that
// PerLoggerLevels is rendered as default_log_levels with alphabetically
// sorted keys, and that two reconciles built from maps with different Go
// iteration orders produce the same ConfigMap content hash (and therefore
// the same ConfigMap name) — required for stable rollouts.
func TestReconcileConfig_LoggingPerLoggerLevelsDeterministicOrder(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")

	ks := configTestKeystone()
	ks.Spec.Logging = &keystonev1alpha1.LoggingSpec{
		Format: "text",
		Level:  "INFO",
		PerLoggerLevels: map[string]string{
			"sqlalchemy.engine":   "WARNING",
			"keystone.middleware": "DEBUG",
			"amqp":                "ERROR",
		},
	}
	r := newConfigTestReconciler(s, ks, secret)

	cmName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", cmName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["keystone.conf"]).To(ContainSubstring(
		"default_log_levels = amqp=ERROR,keystone.middleware=DEBUG,sqlalchemy.engine=WARNING",
	))

	ks2 := configTestKeystone()
	ks2.Spec.Logging = &keystonev1alpha1.LoggingSpec{
		Format: "text",
		Level:  "INFO",
		PerLoggerLevels: map[string]string{
			"amqp":                "ERROR",
			"sqlalchemy.engine":   "WARNING",
			"keystone.middleware": "DEBUG",
		},
	}
	cm2Name, err := r.reconcileConfig(context.Background(), r.Client, ks2, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm2Name).To(Equal(cmName),
		"identical PerLoggerLevels with different map iteration order must yield the same ConfigMap name")
}

// TestReconcileConfig_LoggingPerLoggerLevelsEmptyOmitsKey verifies that an
// empty PerLoggerLevels map omits the [DEFAULT].default_log_levels key
// entirely. Including the key with an empty value would
// override oslo.log's compiled-in defaults with nothing.
func TestReconcileConfig_LoggingPerLoggerLevelsEmptyOmitsKey(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")

	ks := configTestKeystone()
	ks.Spec.Logging = &keystonev1alpha1.LoggingSpec{
		Format:          "text",
		Level:           "INFO",
		PerLoggerLevels: map[string]string{},
	}
	r := newConfigTestReconciler(s, ks, secret)

	cmName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", cmName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["keystone.conf"]).NotTo(ContainSubstring("default_log_levels"))
}

// TestReconcileConfig_LoggingJSONPlusPerLoggerLevels verifies that the JSON
// path and PerLoggerLevels coexist on a single ConfigMap surface: the rendered
// ConfigMap must contain (a) keystone.conf with both log_config_append
// pointing at the on-pod logging.conf and the deterministic
// default_log_levels CSV from PerLoggerLevels, and (b) a logging.conf data
// key whose [loggers] section declares only the root logger. The "keys = root"
// invariant here is a structural contract — it pins
// `spec.logging.perLoggerLevels` (rendered as [DEFAULT].default_log_levels)
// as the single config surface that owns per-logger filtering. Allowing an
// explicit [logger_<name>] section in config.RenderLoggingConf would split
// that responsibility across two surfaces (logging.conf fileConfig sections vs
// keystone.conf [DEFAULT].default_log_levels) regardless of which one
// oslo.log applies last, so this test catches the structural drift here
// rather than only at e2e time (+).
func TestReconcileConfig_LoggingJSONPlusPerLoggerLevels(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.Logging = &keystonev1alpha1.LoggingSpec{
		Format: "json",
		Level:  "INFO",
		PerLoggerLevels: map[string]string{
			"sqlalchemy.engine":   "WARNING",
			"keystone.middleware": "DEBUG",
			"amqp":                "ERROR",
		},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	cmName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", cmName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring(
		"log_config_append = /etc/keystone/keystone.conf.d/logging.conf",
	))
	g.Expect(keystoneConf).To(ContainSubstring(
		"default_log_levels = amqp=ERROR,keystone.middleware=DEBUG,sqlalchemy.engine=WARNING",
	))

	loggingConf := cm.Data["logging.conf"]
	g.Expect(loggingConf).To(ContainSubstring("keys = root"),
		"logging.conf must declare only the root logger so the per-logger level "+
			"story is owned exclusively by spec.logging.perLoggerLevels (rendered as "+
			"[DEFAULT].default_log_levels). Declaring an explicit [logger_<name>] "+
			"section would split that responsibility across two config surfaces.")
	g.Expect(loggingConf).NotTo(ContainSubstring("[logger_keystone]"))
	g.Expect(loggingConf).NotTo(ContainSubstring("[logger_amqp]"))
	g.Expect(loggingConf).NotTo(ContainSubstring("[logger_sqlalchemy"))
}

// TestReconcileConfig_LoggingFormatToggleSymmetricHash verifies that
// toggling spec.logging.format text → json → text returns to the original
// ConfigMap name, confirming that no hidden state is preserved across
// transitions and that the content hash is symmetric for identical
// LoggingSpecs.
func TestReconcileConfig_LoggingFormatToggleSymmetricHash(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")

	// Each format toggle is a distinct spec edit, so it carries a distinct
	// generation — exactly as the apiserver would assign in production. The
	// config-render cache keys on generation, so distinct generations force a
	// real re-render on every toggle and this test exercises the content-hash
	// symmetry rather than the cache short-circuit.
	ks1 := configTestKeystone()
	ks1.Generation = 1
	ks1.Spec.Logging = &keystonev1alpha1.LoggingSpec{Format: "text", Level: "INFO"}
	r := newConfigTestReconciler(s, ks1, secret)
	firstTextName, err := r.reconcileConfig(context.Background(), r.Client, ks1, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	ks2 := configTestKeystone()
	ks2.Generation = 2
	ks2.Spec.Logging = &keystonev1alpha1.LoggingSpec{Format: "json", Level: "INFO"}
	jsonName, err := r.reconcileConfig(context.Background(), r.Client, ks2, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(jsonName).NotTo(Equal(firstTextName),
		"format=json must produce a different ConfigMap name than format=text")

	ks3 := configTestKeystone()
	ks3.Generation = 3
	ks3.Spec.Logging = &keystonev1alpha1.LoggingSpec{Format: "text", Level: "INFO"}
	secondTextName, err := r.reconcileConfig(context.Background(), r.Client, ks3, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(secondTextName).To(Equal(firstTextName),
		"text→json→text must return to the original ConfigMap name (symmetric content hash)")
}

// --- Config render cache (A3) ---

// TestReconcileConfig_CacheHit_SameGeneration_ReturnsSameName proves the render
// gate keys on generation, not content: a second reconcile at the same
// generation returns the previously rendered ConfigMap name even when
// spec.extraConfig is mutated in place without a generation bump. In production
// any spec edit bumps the generation, so this in-place mutation can only happen
// in a test.
func TestReconcileConfig_CacheHit_SameGeneration_ReturnsSameName(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")

	ks := configTestKeystone()
	ks.Spec.ExtraConfig = map[string]map[string]string{"custom": {"key": "before"}}
	r := newConfigTestReconciler(s, ks, secret)

	firstName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	// Mutate the content but NOT the generation.
	ks.Spec.ExtraConfig = map[string]map[string]string{"custom": {"key": "after"}}
	secondName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(secondName).To(Equal(firstName),
		"same generation must return the cached name; re-rendering would change the content hash")
}

// TestReconcileConfig_GenerationBump_ReRenders verifies that bumping the
// generation invalidates the cache and re-renders against the new spec.
func TestReconcileConfig_GenerationBump_ReRenders(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")

	ks := configTestKeystone()
	ks.Generation = 1
	ks.Spec.ExtraConfig = map[string]map[string]string{"custom": {"key": "before"}}
	r := newConfigTestReconciler(s, ks, secret)

	firstName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	ks.Spec.ExtraConfig = map[string]map[string]string{"custom": {"key": "after"}}
	ks.Generation = 2
	secondName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(secondName).NotTo(Equal(firstName),
		"a generation bump must re-render against the new spec")
}

// TestReconcileConfig_PolicyConfigMapChange_ReRenders verifies that a change to
// the external oslo.policy ConfigMap (a new ResourceVersion) invalidates the
// cache even at the same generation, because the policy content lives outside
// the CR spec.
func TestReconcileConfig_PolicyConfigMapChange_ReRenders(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")

	ks := configTestKeystone()
	ks.Spec.PolicyOverrides = &commonv1.PolicySpec{
		ConfigMapRef: &corev1.LocalObjectReference{Name: "external-policy"},
	}
	policyCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "external-policy", Namespace: "default"},
		Data:       map[string]string{"policy.yaml": "identity:get_user: \"role:reader\"\n"},
	}
	r := newConfigTestReconciler(s, ks, secret, policyCM)

	firstName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	// Update the external policy content (fake client bumps the ResourceVersion)
	// without touching the CR generation.
	policyCM.Data["policy.yaml"] = "identity:get_user: \"role:admin\"\n"
	g.Expect(r.Client.Update(context.Background(), policyCM)).To(Succeed())

	secondName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(secondName).NotTo(Equal(firstName),
		"a changed policy ConfigMap ResourceVersion must re-render even at the same generation")
}

// TestReconcileConfig_CachedConfigMapDeleted_ReRenders verifies that an
// out-of-band deletion of the rendered ConfigMap forces a full render on the
// next reconcile even though the generation is unchanged, so the ConfigMap is
// recreated rather than the cache handing back a deleted name.
func TestReconcileConfig_CachedConfigMapDeleted_ReRenders(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")

	ks := configTestKeystone()
	r := newConfigTestReconciler(s, ks, secret)

	firstName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	// Delete the rendered ConfigMap out of band.
	g.Expect(r.Client.Delete(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: firstName, Namespace: "default"},
	})).To(Succeed())
	_, err = getCreatedConfigMap(context.Background(), r.Client, "default", firstName)
	g.Expect(err).To(HaveOccurred(), "ConfigMap must be gone after delete")

	// Same generation: the cache would hit, but the existence check must fall
	// through to a full render that recreates the (same, content-addressed)
	// ConfigMap.
	secondName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(secondName).To(Equal(firstName))
	_, err = getCreatedConfigMap(context.Background(), r.Client, "default", secondName)
	g.Expect(err).NotTo(HaveOccurred(), "the deleted ConfigMap must be recreated")
}

// TestReconcileConfig_CacheHit_UpsertsExtraConfigHealthy verifies the
// cache-hit path still maintains the ExtraConfigHealthy condition, because the
// ownership guard runs before the render-cache short-circuit. Even when the
// render is served from cache the condition is re-upserted from the spec.
func TestReconcileConfig_CacheHit_UpsertsExtraConfigHealthy(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")

	ks := configTestKeystone()
	ks.Spec.ExtraConfig = map[string]map[string]string{"fernet_tokens": {"max_active_keys": "9"}}
	r := newConfigTestReconciler(s, ks, secret)

	_, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	cond := meta.FindStatusCondition(ks.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))

	// Remove the condition, then reconcile again at the same generation so the
	// render is served from cache; the ownership guard runs before the
	// short-circuit and must re-upsert ExtraConfigHealthy from the spec.
	meta.RemoveStatusCondition(&ks.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
	_, err = r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	cond = meta.FindStatusCondition(ks.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
	g.Expect(cond).NotTo(BeNil(), "cache hit must re-upsert ExtraConfigHealthy")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(config.ConditionReasonOwnedKeysOverridden))
}

// TestReconcileConfig_FederationRendersAuthAndTemplate verifies the
// federation-active render: the [auth] methods list gains openid (and keeps
// mapped), the [openid] remote_id_attribute points keystone at the proxy's
// asserted-issuer environ key, [federation] configures the shipped WebSSO
// callback template, and the ConfigMap carries the template itself.
func TestReconcileConfig_FederationRendersAuthAndTemplate(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ks := configTestKeystone()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	fed := &federationProjection{RemoteIDAttribute: "HTTP_OIDC_ISS"}
	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, fed)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("[auth]"))
	g.Expect(keystoneConf).To(ContainSubstring("methods = " + federationAuthMethods))
	g.Expect(federationAuthMethods).To(ContainSubstring("openid"))
	g.Expect(federationAuthMethods).To(ContainSubstring("mapped"))
	g.Expect(keystoneConf).To(ContainSubstring("[openid]"))
	g.Expect(keystoneConf).To(ContainSubstring("remote_id_attribute = HTTP_OIDC_ISS"))
	g.Expect(keystoneConf).To(ContainSubstring("[federation]"))
	g.Expect(keystoneConf).To(ContainSubstring("sso_callback_template = " + ssoCallbackTemplateFilePath))
	g.Expect(cm.Data).To(HaveKey("sso_callback_template.html"))
	g.Expect(cm.Data["sso_callback_template.html"]).To(ContainSubstring(`name="token"`))
}

// TestReconcileConfig_SAMLRendersPerProtocolRemoteID verifies the SAML-only
// render: the per-protocol [<protocolID>] remote_id_attribute section points
// keystone at the mellon-asserted IdP environ key, [auth]/[federation] render,
// and [openid] is omitted entirely (no OIDC backend is projected).
func TestReconcileConfig_SAMLRendersPerProtocolRemoteID(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ks := configTestKeystone()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	fed := &federationProjection{SAMLProtocolID: "mapped", SAMLRemoteIDAttribute: "HTTP_MELLON_IDP"}
	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, fed)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())

	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("[auth]"))
	g.Expect(keystoneConf).To(ContainSubstring("[mapped]"))
	g.Expect(keystoneConf).To(ContainSubstring("remote_id_attribute = HTTP_MELLON_IDP"))
	g.Expect(keystoneConf).To(ContainSubstring("[federation]"))
	g.Expect(keystoneConf).To(ContainSubstring("sso_callback_template = " + ssoCallbackTemplateFilePath))
	// No OIDC backend projected → no [openid] section.
	g.Expect(keystoneConf).NotTo(ContainSubstring("[openid]"))
	g.Expect(cm.Data).To(HaveKey("sso_callback_template.html"))
}

// TestReconcileConfig_CacheInvalidatesOnSAMLState pins that a SAML
// attach/detach (which flips the [<protocolID>] section without bumping the
// Keystone generation) invalidates the config-render cache.
func TestReconcileConfig_CacheInvalidatesOnSAMLState(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ks := configTestKeystone()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	without, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	fed := &federationProjection{SAMLProtocolID: "mapped", SAMLRemoteIDAttribute: "HTTP_MELLON_IDP"}
	with, err := r.reconcileConfig(context.Background(), r.Client, ks, false, fed)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(with).NotTo(Equal(without), "attaching a SAML backend must re-render the config")
}

// TestReconcileConfig_FederationInactiveOmitsSections pins the
// zero-federation contract: no [auth]/[openid]/[federation] section and no
// template data key, keeping non-federated CRs byte-identical to the
// pre-federation render.
func TestReconcileConfig_FederationInactiveOmitsSections(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ks := configTestKeystone()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["keystone.conf"]).NotTo(ContainSubstring("[auth]"))
	g.Expect(cm.Data["keystone.conf"]).NotTo(ContainSubstring("[openid]"))
	g.Expect(cm.Data["keystone.conf"]).NotTo(ContainSubstring("[federation]"))
	g.Expect(cm.Data).NotTo(HaveKey("sso_callback_template.html"))
}

// TestReconcileConfig_TrustedDashboardsRenderRepeatedLines verifies the oslo
// MultiStrOpt wire form: two origins render as two separate
// trusted_dashboard lines under one [federation] header, in spec order,
// alongside the operator-set sso_callback_template.
func TestReconcileConfig_TrustedDashboardsRenderRepeatedLines(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ks := configTestKeystone()
	ks.Spec.Federation = &keystonev1alpha1.FederationSpec{
		TrustedDashboards: []string{
			"https://horizon.example.com/auth/websso/",
			"https://horizon.example.com:8443/auth/websso/",
		},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	fed := &federationProjection{RemoteIDAttribute: "HTTP_OIDC_ISS"}
	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, fed)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())
	keystoneConf := cm.Data["keystone.conf"]

	g.Expect(keystoneConf).To(ContainSubstring(
		"sso_callback_template = " + ssoCallbackTemplateFilePath + "\n" +
			"trusted_dashboard = https://horizon.example.com/auth/websso/\n" +
			"trusted_dashboard = https://horizon.example.com:8443/auth/websso/\n",
	))
	// Exactly one [federation] header — the repeated key must not split the
	// section.
	g.Expect(strings.Count(keystoneConf, "[federation]")).To(Equal(1))
}

// TestReconcileConfig_TrustedDashboardsWithoutFederationBackend covers the
// standalone-Keystone path: an operator declares the trusted origin BEFORE
// any OIDC backend attaches, so [federation] renders with trusted_dashboard
// only — no sso_callback_template, no [auth]/[openid], and no callback
// template shipped in the ConfigMap.
func TestReconcileConfig_TrustedDashboardsWithoutFederationBackend(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ks := configTestKeystone()
	ks.Spec.Federation = &keystonev1alpha1.FederationSpec{
		TrustedDashboards: []string{"https://horizon.example.com/auth/websso/"},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())
	keystoneConf := cm.Data["keystone.conf"]

	g.Expect(keystoneConf).To(ContainSubstring("[federation]\ntrusted_dashboard = https://horizon.example.com/auth/websso/\n"))
	g.Expect(keystoneConf).NotTo(ContainSubstring("sso_callback_template"))
	g.Expect(keystoneConf).NotTo(ContainSubstring("[auth]"))
	g.Expect(keystoneConf).NotTo(ContainSubstring("[openid]"))
	g.Expect(cm.Data).NotTo(HaveKey("sso_callback_template.html"))
}

// TestReconcileConfig_NoTrustedDashboardsOmitsKey guards the byte-identical
// render for the overwhelmingly common CR that never sets the field: an empty
// list must not emit a bare "trusted_dashboard = " line, which would override
// oslo's compiled-in default with an empty value.
func TestReconcileConfig_NoTrustedDashboardsOmitsKey(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ks := configTestKeystone()
	ks.Spec.Federation = &keystonev1alpha1.FederationSpec{TrustedDashboards: nil}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["keystone.conf"]).NotTo(ContainSubstring("trusted_dashboard"))
	g.Expect(cm.Data["keystone.conf"]).NotTo(ContainSubstring("[federation]"))
}

// TestReconcileConfig_FederationExtraConfigTrustedDashboardCoexists verifies
// the free-form escape hatch still works for a CR that declares the option
// only in spec.extraConfig (the webhook rejects declaring it in both places):
// [federation] trusted_dashboard lands without clobbering the operator-set
// sso_callback_template — MergeDefaults merges per key.
func TestReconcileConfig_FederationExtraConfigTrustedDashboardCoexists(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ks := configTestKeystone()
	ks.Spec.ExtraConfig = map[string]map[string]string{
		"federation": {"trusted_dashboard": "https://horizon.example.com/auth/websso/"},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	fed := &federationProjection{RemoteIDAttribute: "HTTP_OIDC_ISS"}
	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, fed)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())
	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("trusted_dashboard = https://horizon.example.com/auth/websso/"))
	g.Expect(keystoneConf).To(ContainSubstring("sso_callback_template = " + ssoCallbackTemplateFilePath))
}

// TestReconcileConfig_CacheInvalidatesOnFederationState verifies the render
// cache treats the federation projection as a key input: attaching a backend
// (nil -> projection), changing the remote-id attribute, and detaching again
// each re-render, while an unchanged projection is served from cache.
func TestReconcileConfig_CacheInvalidatesOnFederationState(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()
	ks := configTestKeystone()
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	nameOff, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	fed := &federationProjection{RemoteIDAttribute: "HTTP_OIDC_ISS"}
	nameOn, err := r.reconcileConfig(context.Background(), r.Client, ks, false, fed)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(nameOn).NotTo(Equal(nameOff), "federation attach must re-render")

	nameOnAgain, err := r.reconcileConfig(context.Background(), r.Client, ks, false, fed)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(nameOnAgain).To(Equal(nameOn), "an unchanged projection is a cache hit")

	fed2 := &federationProjection{RemoteIDAttribute: "HTTP_OIDC_ISSUER"}
	nameChanged, err := r.reconcileConfig(context.Background(), r.Client, ks, false, fed2)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(nameChanged).NotTo(Equal(nameOn), "a remote-id-attribute change must re-render")

	nameDetached, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(nameDetached).To(Equal(nameOff), "detaching returns the non-federated content hash")
}

// --- extraConfig ownership guard ---

// TestReconcileConfig_OwnedKeyOverrideReportOnly verifies the report-only
// contract: overriding an operator-owned key in spec.extraConfig sets
// ExtraConfigHealthy=False, emits a Warning event, AND still honours the
// override in the rendered keystone.conf (the guard reports, it does not
// reject).
func TestReconcileConfig_OwnedKeyOverrideReportOnly(t *testing.T) {
	t.Run("fernet_tokens max_active_keys", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := configTestScheme()

		ks := configTestKeystone()
		ks.Spec.ExtraConfig = map[string]map[string]string{
			"fernet_tokens": {"max_active_keys": "9"},
		}
		secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
		r := newConfigTestReconciler(s, ks, secret)

		configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
		g.Expect(err).NotTo(HaveOccurred())

		cond := meta.FindStatusCondition(ks.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(config.ConditionReasonOwnedKeysOverridden))
		g.Expect(cond.Message).To(ContainSubstring("[fernet_tokens] max_active_keys"))

		// A Warning event carries the same overridden-key text.
		expectEvent(g, r, "[fernet_tokens] max_active_keys")

		// Report-only: the override is honoured in the rendered config.
		cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(cm.Data["keystone.conf"]).To(ContainSubstring("max_active_keys = 9"))
	})

	t.Run("DEFAULT use_stderr", func(t *testing.T) {
		g := NewGomegaWithT(t)
		s := configTestScheme()

		ks := configTestKeystone()
		ks.Spec.ExtraConfig = map[string]map[string]string{
			"DEFAULT": {"use_stderr": "false"},
		}
		secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
		r := newConfigTestReconciler(s, ks, secret)

		configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
		g.Expect(err).NotTo(HaveOccurred())

		cond := meta.FindStatusCondition(ks.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Message).To(ContainSubstring("container logs will no longer reach kubectl logs"))

		cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(cm.Data["keystone.conf"]).To(ContainSubstring("use_stderr = false"))
	})
}

// TestReconcileConfig_ExtraConfigHealthyTrueOnDefaults verifies that a CR whose
// spec.extraConfig overrides no operator-owned key sets ExtraConfigHealthy=True
// with reason NoOwnedKeysOverridden and emits no event.
func TestReconcileConfig_ExtraConfigHealthyTrueOnDefaults(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	// insecure_debug is a real keystone.conf key the operator does not own, so
	// overriding it must not trip the guard.
	ks.Spec.ExtraConfig = map[string]map[string]string{
		"DEFAULT": {"insecure_debug": "true"},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	_, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cond := meta.FindStatusCondition(ks.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(config.ConditionReasonNoOwnedKeysOverridden))
	expectNoEvent(g, r)
}

// TestReconcileConfig_OwnedKeyEventGatedAcrossReconciles verifies the
// gated-event invariant: a second reconcile with the same owned override keeps
// ExtraConfigHealthy=False but does not re-emit the Warning event, so the
// reconcile poll never floods the event stream.
func TestReconcileConfig_OwnedKeyEventGatedAcrossReconciles(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.ExtraConfig = map[string]map[string]string{
		"token": {"provider": "jws"},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	// First pass: transition into False emits exactly one event; drain it.
	_, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	expectEvent(g, r, "ExtraConfigOwnedKeyOverride")

	// Second pass at the same generation: condition stays False, no re-emit.
	_, err = r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	cond := meta.FindStatusCondition(ks.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	expectNoEvent(g, r)
}

// TestReconcileConfig_OperatorDefaultsWinOverPlugins verifies the flipped merge
// precedence: a plugin section colliding with an operator-owned key does NOT
// override it (operator defaults win), while a non-colliding plugin section
// still renders its values.
func TestReconcileConfig_OperatorDefaultsWinOverPlugins(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.Plugins = []commonv1.PluginSpec{
		{
			Name:          "rogue-token",
			ConfigSection: "token",
			Config:        map[string]string{"provider": "rogue"},
		},
		{
			Name:          "extra-section",
			ConfigSection: "myplugin",
			Config:        map[string]string{"foo": "bar"},
		},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	configMapName, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())

	cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", configMapName)
	g.Expect(err).NotTo(HaveOccurred())
	keystoneConf := cm.Data["keystone.conf"]
	g.Expect(keystoneConf).To(ContainSubstring("provider = fernet"),
		"operator default wins over a colliding plugin section")
	g.Expect(keystoneConf).NotTo(ContainSubstring("provider = rogue"))
	// Non-colliding plugin sections still render.
	g.Expect(keystoneConf).To(ContainSubstring("[myplugin]"))
	g.Expect(keystoneConf).To(ContainSubstring("foo = bar"))
}

// TestReconcileConfig_PluginRenderErrorPropagates verifies that a plugin spec
// RenderPluginConfig rejects (here two plugins sharing a ConfigSection)
// surfaces as a "rendering plugin config:" error rather than a silent skip.
func TestReconcileConfig_PluginRenderErrorPropagates(t *testing.T) {
	g := NewGomegaWithT(t)
	s := configTestScheme()

	ks := configTestKeystone()
	ks.Spec.Plugins = []commonv1.PluginSpec{
		{Name: "first", ConfigSection: "dup", Config: map[string]string{"a": "1"}},
		{Name: "second", ConfigSection: "dup", Config: map[string]string{"b": "2"}},
	}
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	r := newConfigTestReconciler(s, ks, secret)

	_, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("rendering plugin config:"))
}

// TestOperatorDefaults_RegistryDriftGuard is the completeness check tying
// operatorDefaults to keystonev1alpha1.OwnedConfigKeys: every key the operator
// renders must be registered (forward) and every registered key must be
// rendered (reverse), so the registry and the renderer cannot drift apart.
func TestOperatorDefaults_RegistryDriftGuard(t *testing.T) {
	ks := configTestKeystone()
	ks.Spec.Logging = &keystonev1alpha1.LoggingSpec{
		Format:          "json",
		Debug:           ptr.To(true),
		PerLoggerLevels: map[string]string{"keystone": "DEBUG"},
	}

	// Exercise every conditional branch: domain projection on, OIDC + SAML
	// federation active, json logging, per-logger levels, and the injected
	// oslo_policy.policy_file.
	defaults := operatorDefaults(ks, true, &federationProjection{
		RemoteIDAttribute:     "HTTP_OIDC_ISS",
		SAMLProtocolID:        "saml2",
		SAMLRemoteIDAttribute: "HTTP_MELLON_IDP",
	}, cache.ResolveServers(&ks.Spec.Cache, nil))
	defaults = config.InjectOsloPolicyConfig(defaults, "/etc/keystone/keystone.conf.d/policy.yaml")

	registered := make(map[[2]string]struct{}, len(keystonev1alpha1.OwnedConfigKeys))
	for _, o := range keystonev1alpha1.OwnedConfigKeys {
		registered[[2]string{o.Section, o.Key}] = struct{}{}
	}

	// Forward check: every rendered (section, key) is registered or explicitly
	// exempt. [cache] enabled is the documented sanctioned override, and the
	// dynamically named SAML per-protocol section (named "saml2" by the
	// protocolID this test passes) is a documented Non-Goal — dynamically named
	// sections are guarded by the derived reserved-sections webhook rejection,
	// not the static registry — so the whole section is exempt.
	forwardExceptions := map[[2]string]struct{}{
		{"cache", "enabled"}: {},
	}
	dynamicSections := map[string]struct{}{"saml2": {}}
	for section, kvs := range defaults {
		if _, ok := dynamicSections[section]; ok {
			continue
		}
		for key := range kvs {
			pair := [2]string{section, key}
			if _, ok := registered[pair]; ok {
				continue
			}
			if _, ok := forwardExceptions[pair]; ok {
				continue
			}
			t.Errorf("operatorDefaults renders unregistered key [%s] %s: add it to "+
				"keystonev1alpha1.OwnedConfigKeys or the drift-guard exception list", section, key)
		}
	}

	// Reverse check: every registered key is rendered by operatorDefaults or on
	// the multi-value extras list. [federation] trusted_dashboard renders
	// through the LiftSections multi-value path in reconcileConfig, not through
	// the defaults map.
	reverseExtras := map[[2]string]struct{}{
		{"federation", "trusted_dashboard"}: {},
	}
	for _, o := range keystonev1alpha1.OwnedConfigKeys {
		if _, ok := defaults[o.Section][o.Key]; ok {
			continue
		}
		if _, ok := reverseExtras[[2]string{o.Section, o.Key}]; ok {
			continue
		}
		t.Errorf("registry key [%s] %s is not rendered by operatorDefaults: remove it "+
			"from keystonev1alpha1.OwnedConfigKeys or extend the drift-guard extras list", o.Section, o.Key)
	}
}

// TestOwnedSectionsMatchPreviousSAMLReservedSections pins the exact set of
// operator-owned INI sections the registry declares, guarding against a
// section being added or dropped without review.
func TestOwnedSectionsMatchPreviousSAMLReservedSections(t *testing.T) {
	g := NewGomegaWithT(t)
	sections := config.OwnedSections(keystonev1alpha1.OwnedConfigKeys)
	want := []string{
		"DEFAULT", "database", "cache", "memcache", "identity", "token",
		"fernet_tokens", "credential", "auth", "federation", "openid",
		"paste_deploy", "oslo_middleware", "oslo_policy",
	}
	g.Expect(sections).To(HaveLen(len(want)))
	for _, name := range want {
		g.Expect(sections).To(HaveKey(name))
	}
}

// managedCacheKeystone returns configTestKeystone in managed cache mode,
// referencing the Memcached "mc" in its namespace.
func managedCacheKeystone() *keystonev1alpha1.Keystone {
	ks := configTestKeystone()
	ks.Spec.Cache = commonv1.CacheSpec{
		Backend:    "dogpile.cache.pymemcache",
		ClusterRef: &corev1.LocalObjectReference{Name: "mc"},
	}
	return ks
}

// newMemcachedConfigTestReconciler is newConfigTestReconciler with the
// Memcached Get interceptor of testutil.MemcachedGetInterceptor.
func newMemcachedConfigTestReconciler(gets *atomic.Int32, getErr error, objs ...client.Object) *KeystoneReconciler {
	s := configTestScheme()
	return &KeystoneReconciler{
		Client: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
			WithStatusSubresource(&keystonev1alpha1.Keystone{}).
			WithInterceptorFuncs(testutil.MemcachedGetInterceptor(gets, getErr)).Build(),
		Scheme:   s,
		Recorder: record.NewFakeRecorder(10),
	}
}

// TestReconcileConfig_CacheServers covers the server list keystone.conf
// renders into [cache] memcache_servers and [memcache] servers: the sorted
// status.serverList of the referenced Memcached, the Service name while there
// is none, a brownfield list without a Memcached read, and no ConfigMap on a
// failed read.
func TestReconcileConfig_CacheServers(t *testing.T) {
	secret := dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass")
	threeEntries := []string{
		"mc-0.mc.default.svc:11211", "mc-1.mc.default.svc:11211", "mc-2.mc.default.svc:11211",
	}

	tests := []struct {
		name     string
		keystone *keystonev1alpha1.Keystone
		objs     []client.Object
		getErr   error
		want     string
		wantGets int32
	}{
		{
			name:     "managed with a server list renders the sorted entries",
			keystone: managedCacheKeystone(),
			objs: []client.Object{testutil.MemcachedWithServerList("default", "mc",
				threeEntries[2], threeEntries[0], threeEntries[1])},
			want:     strings.Join(threeEntries, ","),
			wantGets: 1,
		},
		{
			name:     "managed without a Memcached renders the Service name",
			keystone: managedCacheKeystone(),
			want:     "mc:11211",
			wantGets: 1,
		},
		{
			name:     "brownfield renders servers without a Memcached read",
			keystone: configTestKeystone(),
			objs:     []client.Object{testutil.MemcachedWithServerList("default", "mc", threeEntries...)},
			want:     "mc-0:11211,mc-1:11211",
			wantGets: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			var gets atomic.Int32
			r := newMemcachedConfigTestReconciler(&gets, nil, append(tc.objs, tc.keystone, secret)...)

			name, err := r.reconcileConfig(context.Background(), r.Client, tc.keystone, false, nil)
			g.Expect(err).NotTo(HaveOccurred())

			cm, err := getCreatedConfigMap(context.Background(), r.Client, "default", name)
			g.Expect(err).NotTo(HaveOccurred())
			conf := cm.Data["keystone.conf"]
			g.Expect(conf).To(MatchRegexp(`(?m)^memcache_servers = %s$`, regexp.QuoteMeta(tc.want)))
			g.Expect(conf).To(MatchRegexp(`(?m)^servers = %s$`, regexp.QuoteMeta(tc.want)))
			g.Expect(gets.Load()).To(Equal(tc.wantGets))
		})
	}

	t.Run("a failed Memcached read writes no ConfigMap", func(t *testing.T) {
		g := NewGomegaWithT(t)
		var gets atomic.Int32
		ks := managedCacheKeystone()
		r := newMemcachedConfigTestReconciler(&gets, context.DeadlineExceeded, ks, secret)

		_, err := r.reconcileConfig(context.Background(), r.Client, ks, false, nil)
		g.Expect(err).To(MatchError(context.DeadlineExceeded))
		g.Expect(err.Error()).To(HavePrefix("resolving cache servers: getting Memcached default/mc: "))

		var cms corev1.ConfigMapList
		g.Expect(r.Client.List(context.Background(), &cms, client.InNamespace("default"))).To(Succeed())
		g.Expect(cms.Items).To(BeEmpty(), "a failed read must leave the running configuration alone")
	})
}

// TestReconcileConfig_CacheServerListChangeReRenders verifies that a changed
// status.serverList invalidates the render cache at the same generation, and
// that an unchanged list keeps returning the cached name.
func TestReconcileConfig_CacheServerListChangeReRenders(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	var gets atomic.Int32
	ks := managedCacheKeystone()
	mc := testutil.MemcachedWithServerList("default", "mc",
		"mc-0.mc.default.svc:11211", "mc-1.mc.default.svc:11211", "mc-2.mc.default.svc:11211")
	r := newMemcachedConfigTestReconciler(&gets, nil, ks, mc,
		dbCredentialsSecret("default", "keystone-db-credentials", "keystone", "pass"))

	firstName, err := r.reconcileConfig(ctx, r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	sameName, err := r.reconcileConfig(ctx, r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(sameName).To(Equal(firstName), "an unchanged list must return the cached name")

	// Scale the Memcached down to two entries; the Keystone generation stays.
	live := cache.NewMemcached()
	g.Expect(r.Client.Get(ctx, client.ObjectKeyFromObject(mc), live)).To(Succeed())
	g.Expect(unstructured.SetNestedStringSlice(live.Object,
		[]string{"mc-0.mc.default.svc:11211", "mc-1.mc.default.svc:11211"}, "status", "serverList")).To(Succeed())
	g.Expect(r.Client.Update(ctx, live)).To(Succeed())

	newName, err := r.reconcileConfig(ctx, r.Client, ks, false, nil)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(newName).NotTo(Equal(firstName), "a changed list must re-render at the same generation")
	cm, err := getCreatedConfigMap(ctx, r.Client, "default", newName)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(cm.Data["keystone.conf"]).To(ContainSubstring(
		"memcache_servers = mc-0.mc.default.svc:11211,mc-1.mc.default.svc:11211\n"))
}
