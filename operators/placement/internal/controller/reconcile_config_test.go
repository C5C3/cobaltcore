// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/config"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	placementv1alpha1 "github.com/c5c3/cobaltcore/operators/placement/api/v1alpha1"
)

// placementForConfig returns a Placement carrying what the defaulting webhook
// materializes — the service-user identity and the logging baseline — plus a
// region, so the config render exercises the optional keystone_authtoken keys.
func placementForConfig() *placementv1alpha1.Placement {
	placement := testPlacement()
	placement.Spec.ServiceUser.Username = "placement"
	placement.Spec.ServiceUser.ProjectName = "service"
	placement.Spec.ServiceUser.UserDomainName = "Default"
	placement.Spec.ServiceUser.ProjectDomainName = "Default"
	placement.Spec.Region = "RegionOne"
	placement.Spec.Logging = &placementv1alpha1.LoggingSpec{Format: "text", Level: "INFO", Debug: ptr.To(false)}
	return placement
}

// renderedConfigMap re-reads the ConfigMap the config step created.
func renderedConfigMap(t *testing.T, r *PlacementReconciler, name string) *corev1.ConfigMap {
	t.Helper()
	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: "default", Name: name}
	if err := r.Get(context.Background(), key, &cm); err != nil {
		t.Fatalf("re-reading config ConfigMap %s: %v", name, err)
	}
	return &cm
}

// renderedConfig returns the placement.conf produced by reconcileConfig.
func renderedConfig(t *testing.T, r *PlacementReconciler, name string) string {
	t.Helper()
	return renderedConfigMap(t, r, name).Data["placement.conf"]
}

func TestReconcileConfig_RendersPlacementConf(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := placementForConfig()
	r := newPlacementTestReconciler(placement)

	res, name, err := r.reconcileConfig(context.Background(), r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(name).NotTo(BeEmpty())

	cm := renderedConfigMap(t, r, name)
	// Placement reads exactly one file from OS_PLACEMENT_CONFIG_DIR, so the
	// ConfigMap carries exactly one data key unless a policy or logging file is
	// requested.
	g.Expect(cm.Data).To(HaveLen(1))
	g.Expect(cm.Data).To(HaveKey("placement.conf"))
	// The content hash makes the name change with the content, and immutability
	// is what forces a new name (and therefore a pod roll) instead of an in-place
	// edit the kubelet would propagate mid-request.
	g.Expect(name).To(HavePrefix("test-placement-config-"))
	g.Expect(cm.Immutable).NotTo(BeNil())
	g.Expect(*cm.Immutable).To(BeTrue())

	conf := cm.Data["placement.conf"]
	g.Expect(conf).To(ContainSubstring("[DEFAULT]"))
	g.Expect(conf).To(ContainSubstring("use_stderr = true"))
	g.Expect(conf).To(ContainSubstring("debug = false"))
	// Placement reads auth_strategy from [api], not from [DEFAULT].
	g.Expect(conf).To(ContainSubstring("[api]"))
	g.Expect(conf).To(ContainSubstring("auth_strategy = keystone"))
	// The database options live in [placement_database], and the connection is a
	// placeholder the env override replaces at runtime.
	g.Expect(conf).To(ContainSubstring("[placement_database]"))
	g.Expect(conf).To(ContainSubstring("connection = " + dbConnectionPlaceholder))
	g.Expect(conf).To(ContainSubstring("connection_recycle_time = 600"))
	g.Expect(conf).To(ContainSubstring("max_retries = -1"))
	// [keystone_authtoken]: identity + region + memcached, www_authenticate_uri
	// falls back to auth_url when no public endpoint is set, and NO password.
	g.Expect(conf).To(ContainSubstring("[keystone_authtoken]"))
	g.Expect(conf).To(ContainSubstring("auth_url = http://keystone.default.svc:5000"))
	g.Expect(conf).To(ContainSubstring("www_authenticate_uri = http://keystone.default.svc:5000"))
	g.Expect(conf).To(ContainSubstring("username = placement"))
	g.Expect(conf).To(ContainSubstring("project_name = service"))
	g.Expect(conf).To(ContainSubstring("region_name = RegionOne"))
	g.Expect(conf).To(ContainSubstring("memcached_servers = mc:11211"))
	// The validation bound keeps a Keystone that stops answering from holding a
	// worker for the kernel's retransmission limit.
	g.Expect(conf).To(ContainSubstring("http_connect_timeout = 10"))
	// The service password reaches the pod through
	// OS_KEYSTONE_AUTHTOKEN__PASSWORD only: a file value would leak it into a
	// namespace-readable ConfigMap. The auth_type = password line is the
	// middleware's plugin name, not a credential, so the assertion anchors on the
	// key.
	g.Expect(conf).NotTo(ContainSubstring("password ="))
	// No policy overrides configured, so no oslo_policy section.
	g.Expect(conf).NotTo(ContainSubstring("[oslo_policy]"))
}

// TestConfigPaths_MatchTheImageContract pins the in-pod layout the deployment
// step and the db-sync Job build on. placement.wsgi:init_application loads
// exactly $OS_PLACEMENT_CONFIG_DIR/placement.conf, so the ConfigMap is mounted
// as a whole read-only volume at /etc/placement and the env var carries that
// path. The db-tls keypair must then land outside that directory: the runtime
// cannot create a mountpoint inside a read-only tmpfs, so a nested path would
// fail the pod at container start rather than at render time.
func TestConfigPaths_MatchTheImageContract(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(placementConfigDir).To(Equal("/etc/placement/"))
	g.Expect(policyFilePath).To(Equal("/etc/placement/policy.yaml"))
	g.Expect(loggingConfFilePath).To(Equal("/etc/placement/logging.conf"))

	g.Expect(dbTLSMountPath).To(Equal("/etc/placement-db-tls/"))
	g.Expect(dbTLSMountPath).NotTo(HavePrefix(placementConfigDir),
		"a volume nested inside the read-only config mount cannot be created")
}

// TestReconcileConfig_OptionalKeystoneKeysOmitted covers the CR that configures
// neither a cache nor a region: both keys must be absent so keystonemiddleware
// keeps its own defaults rather than reading an empty override.
func TestReconcileConfig_OptionalKeystoneKeysOmitted(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := placementForConfig()
	placement.Spec.Cache = commonv1.CacheSpec{}
	placement.Spec.Region = ""
	r := newPlacementTestReconciler(placement)

	_, name, err := r.reconcileConfig(context.Background(), r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())

	conf := renderedConfig(t, r, name)
	g.Expect(conf).To(ContainSubstring("[keystone_authtoken]"))
	g.Expect(conf).NotTo(ContainSubstring("memcached_servers"))
	g.Expect(conf).NotTo(ContainSubstring("region_name"))
}

func TestReconcileConfig_PolicyOverridesRenderOsloPolicy(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := placementForConfig()
	placement.Spec.PolicyOverrides = &commonv1.PolicySpec{
		Rules: map[string]string{"placement:resource_providers:list": "role:reader"},
	}
	r := newPlacementTestReconciler(placement)

	_, name, err := r.reconcileConfig(context.Background(), r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())

	cm := renderedConfigMap(t, r, name)
	g.Expect(cm.Data).To(HaveKey("policy.yaml"))
	g.Expect(cm.Data["policy.yaml"]).To(ContainSubstring("placement:resource_providers:list"))

	conf := cm.Data["placement.conf"]
	g.Expect(conf).To(ContainSubstring("[oslo_policy]"))
	g.Expect(conf).To(ContainSubstring("policy_file = " + policyFilePath))
}

// TestReconcileConfig_JSONLoggingShipsLoggingConf covers the second file the
// renderer can emit: format=json points oslo.log at a fileConfig the same
// ConfigMap carries, and the per-logger levels render into the oslo.log CSV.
func TestReconcileConfig_JSONLoggingShipsLoggingConf(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := placementForConfig()
	placement.Spec.Logging = &placementv1alpha1.LoggingSpec{
		Format:          "json",
		Level:           "DEBUG",
		Debug:           ptr.To(true),
		PerLoggerLevels: map[string]string{"sqlalchemy.engine": "WARNING", "placement": "DEBUG"},
	}
	r := newPlacementTestReconciler(placement)

	_, name, err := r.reconcileConfig(context.Background(), r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())

	cm := renderedConfigMap(t, r, name)
	g.Expect(cm.Data).To(HaveKey("logging.conf"))
	g.Expect(cm.Data["logging.conf"]).To(ContainSubstring("class = oslo_log.formatters.JSONFormatter"))
	g.Expect(cm.Data["logging.conf"]).To(ContainSubstring("level = DEBUG"))

	conf := cm.Data["placement.conf"]
	g.Expect(conf).To(ContainSubstring("log_config_append = " + loggingConfFilePath))
	g.Expect(conf).To(ContainSubstring("debug = true"))
	// Sorted keys: the value feeds the ConfigMap content hash, so map iteration
	// order must not reach it.
	g.Expect(conf).To(ContainSubstring("default_log_levels = placement=DEBUG,sqlalchemy.engine=WARNING"))
}

// TestReconcileConfig_NilAndEmptyExtraConfigRenderIdentically pins the
// nil-versus-empty contract: an empty spec.extraConfig map takes the merge path
// while nil skips it, and both must produce the same bytes — otherwise adding
// and removing the last override would rotate the ConfigMap and roll the pods
// for a spec that renders the same file.
func TestReconcileConfig_NilAndEmptyExtraConfigRenderIdentically(t *testing.T) {
	g := NewGomegaWithT(t)

	nilCfg := placementForConfig()
	nilCfg.Spec.ExtraConfig = nil
	rNil := newPlacementTestReconciler(nilCfg)
	_, nilName, err := rNil.reconcileConfig(context.Background(), rNil.Client, nilCfg)
	g.Expect(err).NotTo(HaveOccurred())

	emptyCfg := placementForConfig()
	emptyCfg.Spec.ExtraConfig = map[string]map[string]string{}
	rEmpty := newPlacementTestReconciler(emptyCfg)
	_, emptyName, err := rEmpty.reconcileConfig(context.Background(), rEmpty.Client, emptyCfg)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(emptyName).To(Equal(nilName), "an empty extraConfig must not rotate the ConfigMap")
	g.Expect(renderedConfig(t, rEmpty, emptyName)).To(Equal(renderedConfig(t, rNil, nilName)))
}

// TestReconcileConfig_OwnedKeyOverrideReported verifies the report-only
// contract: overriding an operator-owned key in spec.extraConfig sets
// ExtraConfigHealthy=False, emits a Warning event, AND still honours the
// override in the rendered placement.conf (the guard reports, it does not
// reject). The [placement_database] connection override is the illustrative
// case: it is honoured in the file and still inert at runtime, because the env
// override wins over the file value.
func TestReconcileConfig_OwnedKeyOverrideReported(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := placementForConfig()
	placement.Spec.ExtraConfig = map[string]map[string]string{
		"placement_database": {"connection": "mysql+pymysql://user:pw@elsewhere/placement"},
	}
	r := newPlacementTestReconciler(placement)

	_, name, err := r.reconcileConfig(context.Background(), r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())

	cond := meta.FindStatusCondition(placement.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(config.ConditionReasonOwnedKeysOverridden))
	g.Expect(cond.Message).To(ContainSubstring("[placement_database] connection"))

	// A Warning event carries the reason and the overridden-key text.
	events := collectEvents(r.Recorder.(*record.FakeRecorder))
	g.Expect(events).To(ContainElement(And(
		ContainSubstring("Warning"),
		ContainSubstring(config.EventReasonExtraConfigOwnedKeyOverride),
		ContainSubstring("[placement_database] connection"),
	)))

	// Report-only: the override is honoured in the rendered placement.conf.
	conf := renderedConfig(t, r, name)
	g.Expect(conf).To(ContainSubstring("connection = mysql+pymysql://user:pw@elsewhere/placement"))
	g.Expect(conf).NotTo(ContainSubstring("connection = " + dbConnectionPlaceholder))
}

// TestReconcileConfig_ExtraConfigHealthyTrueOnUnownedKey verifies that a CR
// whose spec.extraConfig overrides no operator-owned key sets
// ExtraConfigHealthy=True and emits no event.
func TestReconcileConfig_ExtraConfigHealthyTrueOnUnownedKey(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := placementForConfig()
	// max_pool_size is a real placement.conf key the operator does not own, so
	// overriding it must not trip the guard.
	placement.Spec.ExtraConfig = map[string]map[string]string{
		"placement_database": {"max_pool_size": "10"},
	}
	r := newPlacementTestReconciler(placement)

	_, name, err := r.reconcileConfig(context.Background(), r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())

	cond := meta.FindStatusCondition(placement.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(config.ConditionReasonNoOwnedKeysOverridden))
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(BeEmpty())
	g.Expect(renderedConfig(t, r, name)).To(ContainSubstring("max_pool_size = 10"))
}

// TestReconcileConfig_UserConnectionParametersRenderIntoTheFile pins the opt-out
// of the API container's socket-timeout override: the file carries no
// connection_parameters by default, and a user value is merged under
// [placement_database] as a free option (the key is not operator-owned), which
// is what drops the env variable.
func TestReconcileConfig_UserConnectionParametersRenderIntoTheFile(t *testing.T) {
	t.Run("the default renders no connection_parameters", func(t *testing.T) {
		g := NewGomegaWithT(t)
		placement := placementForConfig()
		r := newPlacementTestReconciler(placement)

		_, name, err := r.reconcileConfig(context.Background(), r.Client, placement)
		g.Expect(err).NotTo(HaveOccurred())

		g.Expect(renderedConfig(t, r, name)).NotTo(ContainSubstring("connection_parameters"))
	})

	t.Run("a user value lands under [placement_database]", func(t *testing.T) {
		g := NewGomegaWithT(t)
		placement := placementForConfig()
		placement.Spec.ExtraConfig = map[string]map[string]string{
			"placement_database": {"connection_parameters": "read_timeout=60&write_timeout=60"},
		}
		r := newPlacementTestReconciler(placement)

		_, name, err := r.reconcileConfig(context.Background(), r.Client, placement)
		g.Expect(err).NotTo(HaveOccurred())

		// Every line between the section header and the option is a key of that
		// section: no other section header starts in between.
		g.Expect(renderedConfig(t, r, name)).To(MatchRegexp(
			`(?m)^\[placement_database\]$(?:\n[^\[\n].*|\n)*\nconnection_parameters = read_timeout=60&write_timeout=60$`))
		cond := meta.FindStatusCondition(placement.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal(config.ConditionReasonNoOwnedKeysOverridden))
	})
}

// TestReconcileConfig_ApplyFailureMarksSecretsReady covers the write path: a
// ConfigMap Create the API server refuses must surface as SecretsReady=False
// with reason ConfigError, so the aggregate Ready cannot stay stale-True at the
// new generation, and the client error must stay unwrappable.
func TestReconcileConfig_ApplyFailureMarksSecretsReady(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := placementForConfig()

	boom := errors.New("admission webhook rejected the ConfigMap")
	c := placementFakeClientBuilder(placement).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, isConfigMap := obj.(*corev1.ConfigMap); isConfigMap {
					return boom
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &PlacementReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

	res, name, err := r.reconcileConfig(context.Background(), r.Client, placement)

	g.Expect(err).To(MatchError(boom))
	g.Expect(err).To(MatchError(ContainSubstring("creating config ConfigMap:")))
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(name).To(BeEmpty())

	cond := meta.FindStatusCondition(placement.Status.Conditions, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
	g.Expect(cond.Message).To(ContainSubstring(boom.Error()))
}

// TestReconcileConfig_SpecChangeRotatesConfigMap verifies the content-hashed
// name reaches the running pods: a changed spec value must produce a new
// ConfigMap name for the deployment step to roll.
func TestReconcileConfig_SpecChangeRotatesConfigMap(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := placementForConfig()
	r := newPlacementTestReconciler(placement)

	_, before, err := r.reconcileConfig(context.Background(), r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())

	placement.Spec.Region = "RegionTwo"
	_, after, err := r.reconcileConfig(context.Background(), r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(after).NotTo(Equal(before), "a spec change must rotate the content-hashed ConfigMap")
	g.Expect(renderedConfig(t, r, after)).To(ContainSubstring("region_name = RegionTwo"))
}

// TestOperatorDefaults_RegistryDriftGuard is the completeness check tying
// operatorDefaults to placementv1alpha1.OwnedConfigKeys: every key the operator
// renders must be registered (forward) and every registered key must be
// rendered (reverse), so the registry and the renderer cannot drift apart.
func TestOperatorDefaults_RegistryDriftGuard(t *testing.T) {
	placement := placementForConfig()
	// placementForConfig already sets Region (emits region_name) and
	// Cache.Servers (emits memcached_servers). Add json logging with per-logger
	// levels so log_config_append and default_log_levels render too.
	placement.Spec.Logging = &placementv1alpha1.LoggingSpec{
		Format:          "json",
		Debug:           ptr.To(true),
		PerLoggerLevels: map[string]string{"placement": "DEBUG"},
	}

	defaults := operatorDefaults(placement, cache.ResolveServers(&placement.Spec.Cache, nil))
	defaults = config.InjectOsloPolicyConfig(defaults, policyFilePath)

	registered := make(map[[2]string]struct{}, len(placementv1alpha1.OwnedConfigKeys))
	for _, o := range placementv1alpha1.OwnedConfigKeys {
		registered[[2]string{o.Section, o.Key}] = struct{}{}
	}

	// Forward check: every rendered (section, key) is registered — no exceptions.
	for section, kvs := range defaults {
		for key := range kvs {
			if _, ok := registered[[2]string{section, key}]; ok {
				continue
			}
			t.Errorf("operatorDefaults renders unregistered key [%s] %s: add it to "+
				"placementv1alpha1.OwnedConfigKeys", section, key)
		}
	}

	// Reverse check: every registered key is rendered by operatorDefaults or on
	// the extras list. keystone_authtoken/password is never rendered —
	// keystoneauth.Section omits it — but is registered because a user putting it
	// in spec.extraConfig leaks the credential. DEFAULT/auth_strategy is never
	// rendered either — the operator writes the [api] spelling — but is registered
	// because oslo.config still honors the deprecated alias, so an extraConfig
	// entry under it would disable token validation.
	reverseExtras := map[[2]string]struct{}{
		{"keystone_authtoken", "password"}: {},
		{"DEFAULT", "auth_strategy"}:       {},
	}
	for _, o := range placementv1alpha1.OwnedConfigKeys {
		if _, ok := defaults[o.Section][o.Key]; ok {
			continue
		}
		if _, ok := reverseExtras[[2]string{o.Section, o.Key}]; ok {
			continue
		}
		t.Errorf("registry key [%s] %s is not rendered by operatorDefaults: remove it "+
			"from placementv1alpha1.OwnedConfigKeys or extend the drift-guard extras list", o.Section, o.Key)
	}
}

// TestRenderSortedPairs pins the deterministic wire format of the oslo.log
// default_log_levels CSV: an unsorted render would rotate the ConfigMap and roll
// the Deployment on a reconcile that changed nothing.
func TestRenderSortedPairs(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(config.RenderSortedPairs(nil, "=")).To(BeEmpty())
	g.Expect(config.RenderSortedPairs(map[string]string{}, "=")).To(BeEmpty())

	levels := map[string]string{
		"sqlalchemy.engine": "WARNING",
		"placement":         "DEBUG",
		"oslo_policy":       "INFO",
	}
	want := "oslo_policy=INFO,placement=DEBUG,sqlalchemy.engine=WARNING"
	for range 32 {
		g.Expect(config.RenderSortedPairs(levels, "=")).To(Equal(want),
			"Go map order must not reach the rendered value")
	}
}

// TestRenderLoggingConf pins the fileConfig shape Python's
// logging.config.fileConfig accepts and the level indirection: the root logger
// carries spec.logging.level while the handler stays at NOTSET, so a level
// change is not silently shadowed by the handler.
func TestRenderLoggingConf(t *testing.T) {
	g := NewGomegaWithT(t)

	conf := config.RenderLoggingConf("WARNING")
	for _, section := range []string{
		"[loggers]", "[handlers]", "[formatters]",
		"[logger_root]", "[handler_stderr]", "[formatter_json]",
	} {
		g.Expect(conf).To(ContainSubstring(section))
	}
	g.Expect(conf).To(ContainSubstring("\nlevel = WARNING\nhandlers = stderr\n"))
	g.Expect(strings.Count(conf, "level = NOTSET")).To(Equal(1))
}

// TestReconcileConfig_CacheServers covers the server list placement.conf
// renders into [keystone_authtoken] memcached_servers: the sorted
// status.serverList of the referenced Memcached, the Service name while there
// is none, a brownfield list without a Memcached read, and no ConfigMap with
// SecretsReady=False on a failed read.
func TestReconcileConfig_CacheServers(t *testing.T) {
	entries := []string{
		"memcached-0.memcached.default.svc:11211",
		"memcached-1.memcached.default.svc:11211",
		"memcached-2.memcached.default.svc:11211",
	}
	managed := func() *placementv1alpha1.Placement {
		placement := placementForConfig()
		placement.Spec.Cache = commonv1.CacheSpec{
			Backend: "dogpile.cache.pymemcache", ClusterRef: &corev1.LocalObjectReference{Name: "memcached"},
		}
		return placement
	}

	tests := []struct {
		name      string
		placement *placementv1alpha1.Placement
		objs      []client.Object
		want      string
		wantGets  int32
	}{
		{
			name:      "managed with a server list renders the sorted entries",
			placement: managed(),
			objs:      []client.Object{testutil.MemcachedWithServerList("default", "memcached", entries[1], entries[2], entries[0])},
			want:      strings.Join(entries, ","),
			wantGets:  1,
		},
		{
			name:      "managed without a Memcached renders the Service name",
			placement: managed(),
			want:      "memcached:11211",
			wantGets:  1,
		},
		{
			name:      "brownfield renders servers without a Memcached read",
			placement: placementForConfig(),
			objs:      []client.Object{testutil.MemcachedWithServerList("default", "memcached", entries...)},
			want:      "mc:11211",
			wantGets:  0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			var gets atomic.Int32
			c := placementFakeClientBuilder(append(tc.objs, tc.placement)...).
				WithInterceptorFuncs(testutil.MemcachedGetInterceptor(&gets, nil)).Build()
			r := &PlacementReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

			_, name, err := r.reconcileConfig(context.Background(), r.Client, tc.placement)
			g.Expect(err).NotTo(HaveOccurred())

			g.Expect(renderedConfig(t, r, name)).To(MatchRegexp(`(?m)^memcached_servers = %s$`, regexp.QuoteMeta(tc.want)))
			g.Expect(gets.Load()).To(Equal(tc.wantGets))
		})
	}

	t.Run("a failed Memcached read writes no ConfigMap", func(t *testing.T) {
		g := NewGomegaWithT(t)
		var gets atomic.Int32
		placement := managed()
		c := placementFakeClientBuilder(placement).
			WithInterceptorFuncs(testutil.MemcachedGetInterceptor(&gets, context.DeadlineExceeded)).Build()
		r := &PlacementReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

		_, name, err := r.reconcileConfig(context.Background(), r.Client, placement)
		g.Expect(err).To(MatchError(context.DeadlineExceeded))
		g.Expect(err).To(MatchError(ContainSubstring("resolving cache servers")))
		g.Expect(name).To(BeEmpty())

		var cms corev1.ConfigMapList
		g.Expect(r.List(context.Background(), &cms, client.InNamespace("default"))).To(Succeed())
		g.Expect(cms.Items).To(BeEmpty())
		cond := meta.FindStatusCondition(placement.Status.Conditions, "SecretsReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
	})
}

// TestReconcileConfig_ServiceUserDefaultsWithoutWebhook pins that a CR which
// bypassed the defaulting webhook renders the same identity the webhook would
// have stored: reconciliation resolves spec.serviceUser through
// EffectiveServiceUser instead of rendering empty keystone_authtoken values.
func TestReconcileConfig_ServiceUserDefaultsWithoutWebhook(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := testPlacement() // identity fields left empty
	r := newPlacementTestReconciler(placement)

	_, name, err := r.reconcileConfig(context.Background(), r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())

	conf := renderedConfig(t, r, name)
	g.Expect(conf).To(ContainSubstring("username = placement"))
	g.Expect(conf).To(ContainSubstring("project_name = service"))
	g.Expect(conf).To(ContainSubstring("user_domain_name = Default"))
	g.Expect(conf).To(ContainSubstring("project_domain_name = Default"))
	g.Expect(effectiveServiceUserKey(placement)).To(Equal("password"))

	webhookDefaulted := placementForConfig()
	webhookDefaulted.Spec.Region = placement.Spec.Region
	webhookDefaulted.Spec.Logging = placement.Spec.Logging
	g.Expect(renderPlacementConfig(webhookDefaulted, "mc:11211", "")).
		To(Equal(renderPlacementConfig(placement, "mc:11211", "")),
			"admission and reconciliation resolve the same service user")
}

// TestReconcileConfig_PolicyConfigMapRevisions covers the referenced policy
// input: its rules render under the inline ones, an edit publishes a new
// revision, and a ConfigMap that goes away fails the step without touching the
// revision the Deployment still mounts.
func TestReconcileConfig_PolicyConfigMapRevisions(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	placement := placementForConfig()
	rules := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "rules", Namespace: placement.Namespace},
		Data:       map[string]string{"policy.yaml": "placement:usages: role:admin"},
	}
	placement.Spec.PolicyOverrides = &commonv1.PolicySpec{
		ConfigMapRef: &corev1.LocalObjectReference{Name: rules.Name},
		Rules:        map[string]string{"placement:resource_providers:list": "role:reader"},
	}
	r := newPlacementTestReconciler(placement, rules)

	_, first, err := r.reconcileConfig(ctx, r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())
	policyYAML := renderedConfigMap(t, r, first).Data["policy.yaml"]
	g.Expect(policyYAML).To(ContainSubstring("role:admin"), "the referenced rules render")
	g.Expect(policyYAML).To(ContainSubstring("role:reader"), "the inline rules render over them")

	rules.Data["policy.yaml"] = "placement:usages: role:member"
	g.Expect(r.Update(ctx, rules)).To(Succeed())
	_, edited, err := r.reconcileConfig(ctx, r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(edited).NotTo(Equal(first), "a policy edit publishes a new revision")

	g.Expect(r.Delete(ctx, rules)).To(Succeed())
	_, name, err := r.reconcileConfig(ctx, r.Client, placement)
	g.Expect(err).To(MatchError(ContainSubstring("building policy")))
	g.Expect(name).To(BeEmpty(), "the Deployment step never runs on a failed render")
	cond := meta.FindStatusCondition(placement.Status.Conditions, "SecretsReady")
	g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
	renderedConfigMap(t, r, edited) // the last revision that rendered survives
}

// seedConfigHistory creates n config revisions of placement, revision i created
// at second i+1 so the pruner's newest-first order is deterministic.
func seedConfigHistory(placement *placementv1alpha1.Placement, n int) []client.Object {
	base := placement.Name + "-config"
	objs := make([]client.Object, 0, n)
	for i := range n {
		objs = append(objs, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s-%d", base, i), Namespace: placement.Namespace,
			Labels:            map[string]string{config.ConfigBaseLabelKey: base},
			OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(placement, placementv1alpha1.GroupVersion.WithKind("Placement"))},
			CreationTimestamp: metav1.NewTime(time.Unix(int64(i+1), 0)),
		}})
	}
	return objs
}

// configHistory lists the config revisions left in the namespace.
func configHistory(t *testing.T, r *PlacementReconciler) []string {
	t.Helper()
	var list corev1.ConfigMapList
	if err := r.List(context.Background(), &list, client.MatchingLabels{config.ConfigBaseLabelKey: "test-placement-config"}); err != nil {
		t.Fatalf("listing config revisions: %v", err)
	}
	names := make([]string, 0, len(list.Items))
	for _, cm := range list.Items {
		names = append(names, cm.Name)
	}
	return names
}

// TestPruneConfigHistory_OnlyAfterConvergence pins where the history is pruned:
// never in the config step, never on a pass that has not converged, and on a
// converged pass down to the current revision plus the retained newest ones.
func TestPruneConfigHistory_OnlyAfterConvergence(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	placement := placementForConfig()
	placement.Finalizers = []string{placementFinalizer}
	history := seedConfigHistory(placement, 6)
	base := placement.Name + "-config"

	r := newPlacementTestReconciler(append(history, placement)...)
	_, current, err := r.reconcileConfig(ctx, r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(configHistory(t, r)).To(HaveLen(7), "the config step publishes without pruning")

	// The Secrets step waits on a store that is not Ready: no convergence.
	r = newPlacementTestReconciler(append(seedConfigHistory(placement, 6), placement,
		notReadyClusterSecretStore(openBaoClusterStoreName))...)
	res, err := r.reconcileService(ctx, r.Client, placement)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeFalse())
	g.Expect(configHistory(t, r)).To(HaveLen(6), "an unconverged pass keeps every revision")

	r = newPlacementTestReconciler(append(seedConfigHistory(placement, 6), placement)...)
	g.Expect(r.pruneConfigHistory(ctx, r.Client, placement, base+"-0")).To(Succeed())
	g.Expect(configHistory(t, r)).To(ConsistOf(base+"-0", base+"-3", base+"-4", base+"-5"),
		"a converged pass keeps the current revision, reverted to here, and the three newest")
	g.Expect(current).NotTo(BeEmpty())
}

// TestPruneConfigHistory_KeepsRevisionsJobsRead pins the Job pin: a revision a
// Job still reads survives the prune however far past the rollback depth it is.
func TestPruneConfigHistory_KeepsRevisionsJobsRead(t *testing.T) {
	g := NewGomegaWithT(t)
	placement := placementForConfig()
	base := placement.Name + "-config"
	dbSync := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: placement.Name + "-db-sync", Namespace: placement.Namespace},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
			Name: "config",
			VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: base + "-1"},
			}},
		}}}}},
	}
	r := newPlacementTestReconciler(append(seedConfigHistory(placement, 6), placement, dbSync)...)

	g.Expect(r.pruneConfigHistory(context.Background(), r.Client, placement, base+"-0")).To(Succeed())
	g.Expect(configHistory(t, r)).To(ConsistOf(base+"-0", base+"-1", base+"-3", base+"-4", base+"-5"),
		"the current revision, the three newest, and the one a Job reads")
}
