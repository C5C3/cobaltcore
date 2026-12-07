// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/config"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	cinderv1alpha1 "github.com/c5c3/cobaltcore/operators/cinder/api/v1alpha1"
)

// cinderForConfig is the Keystone-backed fixture the config tests render from.
// It adds the region the shared fixture leaves empty, so the conditional
// [keystone_authtoken] region_name is covered.
func cinderForConfig() *cinderv1alpha1.Cinder {
	cinder := validCinder()
	cinder.Spec.Region = "RegionOne"
	return cinder
}

// renderConfig runs the config step over a fresh reconciler and returns both,
// so a test reads the artefact the pass wrote.
func renderConfig(t *testing.T, cinder *cinderv1alpha1.Cinder, objs ...client.Object) (*CinderReconciler, configArtifacts) {
	t.Helper()

	r := newCinderTestReconciler(append([]client.Object{cinder}, objs...)...)
	_, art, err := r.reconcileConfig(context.Background(), r.Client, cinder)
	if err != nil {
		t.Fatalf("rendering the config ConfigMap: %v", err)
	}
	return r, art
}

// renderedConfigMap re-reads the ConfigMap the config step created.
func renderedConfigMap(t *testing.T, r *CinderReconciler, name string) *corev1.ConfigMap {
	t.Helper()

	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: testNamespace, Name: name}
	if err := r.Get(context.Background(), key, &cm); err != nil {
		t.Fatalf("re-reading config ConfigMap %s: %v", name, err)
	}
	return &cm
}

// renderCinderConf renders the fixture and returns the cinder.conf document.
func renderCinderConf(t *testing.T, cinder *cinderv1alpha1.Cinder) string {
	t.Helper()

	r, art := renderConfig(t, cinder)
	return renderedConfigMap(t, r, art.configMapName).Data[cinderConfDataKey]
}

// TestReconcileConfig_KeystoneBackedRendersAuthSections covers the deployment
// that authenticates: the pipeline is keystone, both Keystone sections are
// there, and neither carries the password — it arrives through the env override
// so it never lands in the ConfigMap every pod mounts.
func TestReconcileConfig_KeystoneBackedRendersAuthSections(t *testing.T) {
	g := NewGomegaWithT(t)
	conf := renderCinderConf(t, cinderForConfig())

	g.Expect(conf).To(ContainSubstring("auth_strategy = keystone"))
	for _, line := range []string{
		"[keystone_authtoken]",
		"auth_type = password",
		"auth_url = http://keystone.openstack.svc:5000",
		"www_authenticate_uri = http://keystone.openstack.svc:5000",
		"username = cinder",
		"project_name = service",
		"user_domain_name = Default",
		"project_domain_name = Default",
		"region_name = RegionOne",
		"memcached_servers = mc:11211",
		"[service_user]",
		"send_service_user_token = true",
		"[nova]",
		"interface = internal",
	} {
		g.Expect(conf).To(ContainSubstring(line))
	}
	g.Expect(conf).NotTo(ContainSubstring("password = "),
		"all three passwords arrive through the oslo.config env overrides, never through the file")

	// [nova] is what lets cinder-volume call Nova as the service user for the
	// assisted snapshot an online snapshot of an attached volume needs. Without
	// auth_type there cinder rebuilds the request's user token from an RPC
	// context that carries no project domain, and Keystone answers 400.
	nova := iniSection(conf, "nova")
	g.Expect(nova).To(HaveKeyWithValue("auth_type", "password"))
	g.Expect(nova).To(HaveKeyWithValue("auth_url", "http://keystone.openstack.svc:5000"))
	g.Expect(nova).To(HaveKeyWithValue("username", "cinder"))
	g.Expect(nova).To(HaveKeyWithValue("project_name", "service"))
	g.Expect(nova).To(HaveKeyWithValue("user_domain_name", "Default"))
	g.Expect(nova).To(HaveKeyWithValue("project_domain_name", "Default"))
	g.Expect(nova).To(HaveKeyWithValue("region_name", "RegionOne"))
	g.Expect(nova).NotTo(HaveKey("send_service_user_token"),
		"the client section carries no middleware or service-token key")

	// The request bounds keep a Keystone or Nova that stops answering from
	// holding a worker for the kernel's retransmission limit.
	g.Expect(iniSection(conf, "keystone_authtoken")).To(HaveKeyWithValue("http_connect_timeout", "10"))
	g.Expect(iniSection(conf, "service_user")).To(HaveKeyWithValue("timeout", "60"))
	g.Expect(nova).To(HaveKeyWithValue("timeout", "60"))
	// cinder reads its Glance session's bound from [DEFAULT], never from
	// [glance] timeout.
	g.Expect(iniSection(conf, "DEFAULT")).To(HaveKeyWithValue("glance_request_timeout", "60"))
	g.Expect(conf).NotTo(ContainSubstring("[glance]"))
}

// iniSection returns the key/value pairs of one section of a rendered INI
// document, so a test can assert on a section as a whole rather than on
// substrings that another section could satisfy.
func iniSection(conf, name string) map[string]string {
	section := map[string]string{}
	in := false
	for _, line := range strings.Split(conf, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			in = line == "["+name+"]"
			continue
		}
		if !in || line == "" {
			continue
		}
		key, value, _ := strings.Cut(line, " = ")
		section[key] = value
	}
	return section
}

// TestReconcileConfig_NoauthOmitsKeystoneSections covers the Cinder the storage
// suites deploy on a cluster without an identity service: no endpoint, no
// service user, and therefore no section that would need credentials.
func TestReconcileConfig_NoauthOmitsKeystoneSections(t *testing.T) {
	g := NewGomegaWithT(t)
	conf := renderCinderConf(t, keystoneFreeCinder())

	g.Expect(conf).To(ContainSubstring("auth_strategy = noauth"))
	for _, section := range []string{"[keystone_authtoken]", "[service_user]", "[nova]", "[key_manager]", "[barbican]"} {
		g.Expect(conf).NotTo(ContainSubstring(section))
	}
	// The noauth path builds its Glance session from the same key, so the
	// bound renders without Keystone too.
	g.Expect(iniSection(conf, "DEFAULT")).To(HaveKeyWithValue("glance_request_timeout", "60"))
}

// TestReconcileConfig_KeyManagerRenderedOnlyWhenSet covers both halves of the
// castellan wiring: absent by default, and pinned to the internal Barbican
// endpoint plus the Keystone castellan authenticates against when configured.
func TestReconcileConfig_KeyManagerRenderedOnlyWhenSet(t *testing.T) {
	t.Run("absent by default", func(t *testing.T) {
		g := NewGomegaWithT(t)
		conf := renderCinderConf(t, cinderForConfig())
		g.Expect(conf).NotTo(ContainSubstring("[key_manager]"))
		g.Expect(conf).NotTo(ContainSubstring("[barbican]"))
	})

	t.Run("rendered with spec.keyManager", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := cinderForConfig()
		cinder.Spec.KeyManager = &cinderv1alpha1.KeyManagerSpec{
			Type:     cinderv1alpha1.KeyManagerTypeBarbican,
			Barbican: &cinderv1alpha1.BarbicanKeyManagerSpec{Endpoint: "http://barbican.openstack.svc:9311"},
		}
		conf := renderCinderConf(t, cinder)

		for _, line := range []string{
			"backend = barbican",
			"barbican_endpoint = http://barbican.openstack.svc:9311",
			"barbican_endpoint_type = internal",
			"auth_endpoint = http://keystone.openstack.svc:5000",
		} {
			g.Expect(conf).To(ContainSubstring(line))
		}
		g.Expect(iniSection(conf, "barbican")).To(HaveKeyWithValue("timeout", "60"))
	})

	// The union rule pairs type Barbican with the block; a CR that bypassed it
	// must not crash the reconcile, and must not claim a key manager it cannot
	// address either.
	t.Run("a bypassed union rule renders nothing", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := cinderForConfig()
		cinder.Spec.KeyManager = &cinderv1alpha1.KeyManagerSpec{Type: cinderv1alpha1.KeyManagerTypeBarbican}
		conf := renderCinderConf(t, cinder)

		g.Expect(conf).NotTo(ContainSubstring("[key_manager]"))
		g.Expect(conf).NotTo(ContainSubstring("[barbican]"))
	})
}

// TestReconcileConfig_PrivsepContextsAlwaysRendered pins the two privileged
// helper contexts, including the empty capability set: oslo renders an empty
// value as a bare "key = " line, which is what tells privsep to keep no
// capability at all rather than fall back to its compiled-in set.
func TestReconcileConfig_PrivsepContextsAlwaysRendered(t *testing.T) {
	for name, cinder := range map[string]*cinderv1alpha1.Cinder{
		"keystone": cinderForConfig(),
		"noauth":   keystoneFreeCinder(),
	} {
		t.Run(name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			conf := renderCinderConf(t, cinder)

			for _, section := range []string{"[cinder_sys_admin]", "[privsep_osbrick]"} {
				g.Expect(conf).To(ContainSubstring(section))
			}
			g.Expect(strings.Count(conf, "helper_command = privsep-helper --config-dir /etc/cinder/cinder.conf.d")).
				To(Equal(2), "both privsep contexts start the same helper")
			g.Expect(strings.Count(conf, "capabilities = \n")).To(Equal(2),
				"an empty capability set renders as a bare key line, not as an omitted key")
		})
	}
}

// TestReconcileConfig_StaticPathsAndNoEnabledBackends pins the image paths the
// config-free container needs spelled out, and the one key that must never
// appear: each cinder-volume gets a per-backend overlay naming its single
// backend, so enabled_backends has no place in the shared document.
func TestReconcileConfig_StaticPathsAndNoEnabledBackends(t *testing.T) {
	g := NewGomegaWithT(t)
	r, art := renderConfig(t, cinderForConfig())
	cm := renderedConfigMap(t, r, art.configMapName)

	conf := cm.Data[cinderConfDataKey]
	for _, line := range []string{
		"api_paste_config = /var/lib/openstack/etc/cinder/api-paste.ini",
		"resource_query_filters_file = /var/lib/openstack/etc/cinder/resource_filters.json",
		"state_path = /var/lib/cinder",
		"image_conversion_dir = /var/lib/cinder/conversion",
		"host = cinder",
		"use_stderr = true",
		"debug = false",
		"connection = mysql+pymysql://placeholder",
		"lock_path = /var/lib/cinder/tmp",
		"backend_url = file:///var/lib/cinder/coordination",
		"driver = noop",
	} {
		g.Expect(conf).To(ContainSubstring(line))
	}
	for _, data := range cm.Data {
		g.Expect(data).NotTo(ContainSubstring("enabled_backends"),
			"the backends are named by the per-backend volume overlay, never here")
	}
}

// TestReconcileConfig_OptionalDefaultKeys covers the [DEFAULT] keys that follow
// an optional spec field: absent when the field is, rendered when it is set.
func TestReconcileConfig_OptionalDefaultKeys(t *testing.T) {
	t.Run("absent when unset", func(t *testing.T) {
		g := NewGomegaWithT(t)
		conf := renderCinderConf(t, cinderForConfig())
		for _, key := range []string{
			"glance_api_servers",
			"cinder_internal_tenant_project_id",
			"cinder_internal_tenant_user_id",
			"default_log_levels",
			"log_config_append",
		} {
			g.Expect(conf).NotTo(ContainSubstring(key))
		}
	})

	t.Run("rendered when set", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := cinderForConfig()
		cinder.Spec.GlanceEndpoint = "http://glance.openstack.svc:9292"
		cinder.Spec.InternalTenant = &cinderv1alpha1.InternalTenantSpec{
			ProjectID: "proj-id", UserID: "user-id",
		}
		cinder.Spec.Logging = &cinderv1alpha1.LoggingSpec{
			Format:          "text",
			Level:           "INFO",
			Debug:           ptr.To(true),
			PerLoggerLevels: map[string]string{"cinder": "DEBUG", "amqp": "WARN"},
		}
		conf := renderCinderConf(t, cinder)

		for _, line := range []string{
			"glance_api_servers = http://glance.openstack.svc:9292",
			"cinder_internal_tenant_project_id = proj-id",
			"cinder_internal_tenant_user_id = user-id",
			"debug = true",
			"default_log_levels = amqp=WARN,cinder=DEBUG",
		} {
			g.Expect(conf).To(ContainSubstring(line))
		}
	})
}

// TestReconcileConfig_OptionalDataKeys covers the two files that ship only when
// the spec asks for them, on both the ConfigMap and the returned artefacts the
// workload steps project from.
func TestReconcileConfig_OptionalDataKeys(t *testing.T) {
	t.Run("neither by default", func(t *testing.T) {
		g := NewGomegaWithT(t)
		r, art := renderConfig(t, cinderForConfig())

		g.Expect(art.dataKeys).To(Equal([]string{cinderConfDataKey, schedulerConfDataKey}))
		cm := renderedConfigMap(t, r, art.configMapName)
		g.Expect(cm.Data).NotTo(HaveKey(loggingINIDataKey))
		g.Expect(cm.Data).NotTo(HaveKey(policyYAMLDataKey))
	})

	t.Run("json logging ships logging.ini", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := cinderForConfig()
		cinder.Spec.Logging = &cinderv1alpha1.LoggingSpec{Format: "json", Level: "DEBUG"}
		r, art := renderConfig(t, cinder)

		g.Expect(art.dataKeys).To(ContainElement(loggingINIDataKey))
		cm := renderedConfigMap(t, r, art.configMapName)
		g.Expect(cm.Data[loggingINIDataKey]).To(ContainSubstring("class = oslo_log.formatters.JSONFormatter"))
		g.Expect(cm.Data[loggingINIDataKey]).To(ContainSubstring("level = DEBUG"))
		g.Expect(cm.Data[cinderConfDataKey]).To(
			ContainSubstring("log_config_append = /etc/cinder/cinder.conf.d/logging.ini"))
	})

	t.Run("policy overrides ship policy.yaml", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := cinderForConfig()
		cinder.Spec.PolicyOverrides = &commonv1.PolicySpec{
			Rules: map[string]string{"volume:create": "role:member"},
		}
		r, art := renderConfig(t, cinder)

		g.Expect(art.dataKeys).To(ContainElement(policyYAMLDataKey))
		cm := renderedConfigMap(t, r, art.configMapName)
		g.Expect(cm.Data[policyYAMLDataKey]).To(ContainSubstring("volume:create"))
		g.Expect(cm.Data[cinderConfDataKey]).To(
			ContainSubstring("policy_file = /etc/cinder/cinder.conf.d/policy.yaml"))
	})

	// A policyOverrides block naming a ConfigMap that does not exist is the
	// failure path: nothing is rendered and the condition says why.
	t.Run("an unreadable policy ConfigMap fails the step", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := cinderForConfig()
		cinder.Spec.PolicyOverrides = &commonv1.PolicySpec{
			ConfigMapRef: &corev1.LocalObjectReference{Name: "missing-policy"},
		}
		r := newCinderTestReconciler(cinder)

		_, art, err := r.reconcileConfig(context.Background(), r.Client, cinder)
		g.Expect(err).To(MatchError(ContainSubstring("building policy:")))
		g.Expect(art.configMapName).To(BeEmpty())

		cond := cinderCondition(cinder, "SecretsReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
	})
}

// TestReconcileConfig_SchedulerConfNamesOneHost pins the scheduler overlay: one
// identity for the whole Deployment, however many replicas run.
func TestReconcileConfig_SchedulerConfNamesOneHost(t *testing.T) {
	g := NewGomegaWithT(t)
	r, art := renderConfig(t, cinderForConfig())

	g.Expect(renderedConfigMap(t, r, art.configMapName).Data[schedulerConfDataKey]).
		To(Equal("[DEFAULT]\nhost = cinder-scheduler\n"))
}

// TestReconcileConfig_ControlCharKeepsLastGood covers the value that would inject
// further INI lines into a rendered section: nothing is re-rendered, the running
// pods keep the ConfigMap they mount, and the condition says the config failed.
func TestReconcileConfig_ControlCharKeepsLastGood(t *testing.T) {
	liveDeployment := func(cinder *cinderv1alpha1.Cinder) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: cinder.Name, Namespace: cinder.Namespace},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Volumes: []corev1.Volume{{
							Name: configVolumeName,
							VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
								LocalObjectReference: corev1.LocalObjectReference{Name: "cinder-config-old"},
								Items: []corev1.KeyToPath{
									{Key: schedulerConfDataKey, Path: schedulerConfDataKey},
									{Key: cinderConfDataKey, Path: cinderConfDataKey},
								},
							}},
						}},
					},
				},
			},
		}
	}

	newCinder := func() *cinderv1alpha1.Cinder {
		cinder := cinderForConfig()
		cinder.Spec.ExtraConfig = map[string]map[string]string{
			"DEFAULT": {"rootwrap_config": "value\n[evil]\nkey = injected"},
		}
		return cinder
	}

	t.Run("the live Deployment's artefacts are kept", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := newCinder()
		r := newCinderTestReconciler(cinder, liveDeployment(cinder))

		res, art, err := r.reconcileConfig(context.Background(), r.Client, cinder)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.IsZero()).To(BeTrue())
		g.Expect(art.configMapName).To(Equal("cinder-config-old"))
		g.Expect(art.dataKeys).To(Equal([]string{cinderConfDataKey, schedulerConfDataKey}))

		// The returned name is the live one, which was never created here: no fresh
		// ConfigMap was rendered.
		var cm corev1.ConfigMap
		key := client.ObjectKey{Namespace: testNamespace, Name: art.configMapName}
		g.Expect(r.Get(context.Background(), key, &cm)).NotTo(Succeed())

		cond := cinderCondition(cinder, "SecretsReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
		g.Expect(cond.Message).To(ContainSubstring("[DEFAULT]"))
	})

	t.Run("first install has nothing to keep", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := newCinder()
		r := newCinderTestReconciler(cinder)

		_, art, err := r.reconcileConfig(context.Background(), r.Client, cinder)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(art.configMapName).To(BeEmpty())
		g.Expect(art.dataKeys).To(BeEmpty())
	})
}

// TestReconcileConfig_ExtraConfigOverlay covers the escape hatch: nil and empty
// blocks render the defaults byte-identically, and a value under a reported key
// wins over the operator's.
func TestReconcileConfig_ExtraConfigOverlay(t *testing.T) {
	t.Run("nil and empty render identically", func(t *testing.T) {
		g := NewGomegaWithT(t)
		nilCinder := cinderForConfig()
		nilCinder.Spec.ExtraConfig = nil
		emptyCinder := cinderForConfig()
		emptyCinder.Spec.ExtraConfig = map[string]map[string]string{}

		_, nilArt := renderConfig(t, nilCinder)
		_, emptyArt := renderConfig(t, emptyCinder)
		g.Expect(emptyArt.configMapName).To(Equal(nilArt.configMapName),
			"the ConfigMap name is the content hash, so an empty block must not rotate it")
	})

	t.Run("a user value wins over the operator default", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := cinderForConfig()
		cinder.Spec.ExtraConfig = map[string]map[string]string{
			"DEFAULT": {"state_path": "/srv/cinder"},
			"nova":    {"interface": "internal"},
		}
		conf := renderCinderConf(t, cinder)

		g.Expect(conf).To(ContainSubstring("state_path = /srv/cinder"))
		g.Expect(conf).NotTo(ContainSubstring("state_path = /var/lib/cinder\n"))
		g.Expect(conf).To(ContainSubstring("[nova]"))

		// The guard reports the take-over; it does not reject it.
		cond := cinderCondition(cinder, "ExtraConfigHealthy")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	})
}

// TestReconcileConfig_RequestBoundOverridesReported pins the escape hatch of
// every request bound: a deployment whose calls legitimately run longer raises
// the bound through spec.extraConfig, the value wins over the operator's, and
// the override is reported through the condition and one Warning event.
func TestReconcileConfig_RequestBoundOverridesReported(t *testing.T) {
	for _, tc := range []struct {
		section, key, value, bound string
	}{
		{"DEFAULT", "glance_request_timeout", "300", "60"},
		{"keystone_authtoken", "http_connect_timeout", "30", "10"},
		{"service_user", "timeout", "120", "60"},
		{"nova", "timeout", "120", "60"},
		{"barbican", "timeout", "120", "60"},
	} {
		owned := "[" + tc.section + "] " + tc.key
		t.Run(owned, func(t *testing.T) {
			g := NewGomegaWithT(t)
			cinder := keyManagerCinder()
			g.Expect(iniSection(renderCinderConf(t, cinder), tc.section)).To(HaveKeyWithValue(tc.key, tc.bound),
				"the default must render, or the override below proves nothing")

			cinder.Spec.ExtraConfig = map[string]map[string]string{tc.section: {tc.key: tc.value}}
			r, art := renderConfig(t, cinder)
			conf := renderedConfigMap(t, r, art.configMapName).Data[cinderConfDataKey]

			g.Expect(iniSection(conf, tc.section)).To(HaveKeyWithValue(tc.key, tc.value))
			cond := cinderCondition(cinder, "ExtraConfigHealthy")
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Message).To(ContainSubstring(owned))
			g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(ConsistOf(
				SatisfyAll(
					HavePrefix("Warning "+config.EventReasonExtraConfigOwnedKeyOverride+" "),
					ContainSubstring(owned),
				)))
		})
	}
}

// TestReconcileConfig_UserConnectionParametersRenderIntoTheFile pins the opt-out
// of the API container's socket-timeout override: the file carries no
// connection_parameters by default, and a user value is merged under [database]
// as a free option (the key is not operator-owned), which is what drops the env
// variable.
func TestReconcileConfig_UserConnectionParametersRenderIntoTheFile(t *testing.T) {
	t.Run("the default renders no connection_parameters", func(t *testing.T) {
		g := NewGomegaWithT(t)

		g.Expect(renderCinderConf(t, cinderForConfig())).NotTo(ContainSubstring("connection_parameters"))
	})

	t.Run("a user value lands under [database]", func(t *testing.T) {
		g := NewGomegaWithT(t)
		cinder := cinderForConfig()
		cinder.Spec.ExtraConfig = map[string]map[string]string{
			"database": {"connection_parameters": "read_timeout=60&write_timeout=60"},
		}
		conf := renderCinderConf(t, cinder)

		g.Expect(iniSection(conf, "database")).
			To(HaveKeyWithValue("connection_parameters", "read_timeout=60&write_timeout=60"))
		cond := cinderCondition(cinder, "ExtraConfigHealthy")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "the key is the user's, not operator-owned")
	})
}

// TestReconcileConfig_PolicyConfigMapInputs covers the policy ConfigMap as a
// resolved input: an edit renders a new revision, and a ConfigMap that cannot be
// read renders nothing, so the revision the pods mount stays in place and
// SecretsReady reports the failure.
func TestReconcileConfig_PolicyConfigMapInputs(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	cinder := cinderForConfig()
	rules := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cinder-policy", Namespace: testNamespace},
		Data:       map[string]string{"policy.yaml": "volume:create: role:admin"},
	}
	cinder.Spec.PolicyOverrides = &commonv1.PolicySpec{
		ConfigMapRef: &corev1.LocalObjectReference{Name: rules.Name},
	}
	r, first := renderConfig(t, cinder, rules)
	g.Expect(renderedConfigMap(t, r, first.configMapName).Data[policyYAMLDataKey]).To(ContainSubstring("role:admin"))

	rules.Data["policy.yaml"] = "volume:create: role:member"
	g.Expect(r.Update(ctx, rules)).To(Succeed())
	_, edited, err := r.reconcileConfig(ctx, r.Client, cinder)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(edited.configMapName).NotTo(Equal(first.configMapName), "a policy edit renders a new revision")

	g.Expect(r.Delete(ctx, rules)).To(Succeed())
	before := listNames(t, r, &corev1.ConfigMapList{}, configBaseName(cinder))
	_, art, err := r.reconcileConfig(ctx, r.Client, cinder)
	g.Expect(err).To(HaveOccurred())
	g.Expect(art).To(Equal(configArtifacts{}))
	g.Expect(listNames(t, r, &corev1.ConfigMapList{}, configBaseName(cinder))).To(ConsistOf(before),
		"a failed read writes no revision and deletes none")
	cond := cinderCondition(cinder, "SecretsReady")
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
}

// TestReconcileConfig_ServiceUserDefaultsReachTheRender pins that a CR written
// past the defaulting webhook renders the identity an admitted one does: the
// reconciler resolves the same defaults (CinderSpec.EffectiveServiceUser), and
// an explicit value still wins.
func TestReconcileConfig_ServiceUserDefaultsReachTheRender(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := cinderForConfig()
	cinder.Spec.ServiceUser = &cinderv1alpha1.ServiceUserSpec{
		ProjectName: "services",
		SecretRef:   commonv1.SecretRefSpec{Name: "cinder-service-user"},
	}

	conf := renderCinderConf(t, cinder)

	section := iniSection(conf, "keystone_authtoken")
	g.Expect(section).To(HaveKeyWithValue("username", "cinder"))
	g.Expect(section).To(HaveKeyWithValue("project_name", "services"))
	g.Expect(section).To(HaveKeyWithValue("user_domain_name", "Default"))
	g.Expect(section).To(HaveKeyWithValue("project_domain_name", "Default"))
	g.Expect(effectiveServiceUserKey(cinder)).To(Equal("password"))
	g.Expect(cinder.Spec.ServiceUser.Username).To(BeEmpty(), "resolving the defaults leaves the spec alone")
}

// revision returns one content-hashed revision of an artefact the Cinder owns
// under baseName, created at second i so the pruner orders it.
func revision(obj client.Object, cinder *cinderv1alpha1.Cinder, baseName string, i int) client.Object {
	obj.SetName(fmt.Sprintf("%s-%d", baseName, i))
	obj.SetNamespace(testNamespace)
	obj.SetLabels(map[string]string{config.ConfigBaseLabelKey: baseName})
	obj.SetOwnerReferences([]metav1.OwnerReference{
		*metav1.NewControllerRef(cinder, cinderv1alpha1.GroupVersion.WithKind("Cinder")),
	})
	obj.SetCreationTimestamp(metav1.NewTime(time.Unix(int64(i+1), 0)))
	return obj
}

// listNames returns the names of the objects list holds under baseName.
func listNames(t *testing.T, r *CinderReconciler, list client.ObjectList, baseName string) []string {
	t.Helper()
	if err := r.List(context.Background(), list, client.InNamespace(testNamespace),
		client.MatchingLabels{config.ConfigBaseLabelKey: baseName}); err != nil {
		t.Fatalf("listing %s revisions: %v", baseName, err)
	}
	items, err := meta.ExtractList(list)
	if err != nil {
		t.Fatalf("extracting %s revisions: %v", baseName, err)
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, item.(client.Object).GetName())
	}
	return names
}

// TestReconcileConfig_LeavesHistoryToTheConvergedPass pins that rendering a
// revision deletes none: the pods of the rollout it starts still mount the
// previous ones.
func TestReconcileConfig_LeavesHistoryToTheConvergedPass(t *testing.T) {
	g := NewGomegaWithT(t)
	cinder := cinderForConfig()
	base := configBaseName(cinder)

	stale := make([]client.Object, 0, 5)
	for i := range 5 {
		stale = append(stale, revision(&corev1.ConfigMap{}, cinder, base, i))
	}
	r, art := renderConfig(t, cinder, stale...)

	g.Expect(listNames(t, r, &corev1.ConfigMapList{}, base)).To(HaveLen(len(stale) + 1))
	g.Expect(listNames(t, r, &corev1.ConfigMapList{}, base)).To(ContainElement(art.configMapName))
}

// TestPruneArtifactHistory pins the rollback depth and the two things that keep
// a superseded revision beyond it: a rollout still in flight, which keeps every
// revision, and a Job that mounts one, which keeps that one.
func TestPruneArtifactHistory(t *testing.T) {
	ctx := context.Background()
	cinder := cinderForConfig()
	configBase := configBaseName(cinder)
	backendBase := backendSecretBaseName(cinder, "nfs")
	backupBase := backupSecretBaseName(cinder, "target")

	fixture := func(extra ...client.Object) (*CinderReconciler, *pipelineState) {
		objs := []client.Object{cinder}
		for i := range 6 {
			objs = append(objs,
				revision(&corev1.ConfigMap{}, cinder, configBase, i),
				revision(&corev1.Secret{}, cinder, backendBase, i),
				revision(&corev1.Secret{}, cinder, backupBase, i))
		}
		backend := testBackendProjection("nfs")
		backend.secretName = backendBase + "-5"
		backup := testBackupProjection()
		backup.name = "target"
		backup.secretName = backupBase + "-5"
		return newCinderTestReconciler(append(objs, extra...)...), &pipelineState{
			art:      configArtifacts{configMapName: configBase + "-5"},
			backends: []backendProjection{backend},
			backup:   backup,
		}
	}

	t.Run("a converged pass keeps the current revision and three more", func(t *testing.T) {
		g := NewGomegaWithT(t)
		// A purge run started from an older CronJob template still mounts revision 1.
		purge := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "purge", Namespace: testNamespace}}
		purge.Spec.Template.Spec.Volumes = []corev1.Volume{{
			Name: configVolumeName,
			VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: configBase + "-1"},
			}},
		}}
		r, state := fixture(purge, readyCinderDeployment(cinder))

		g.Expect(r.pruneArtifactHistory(ctx, r.Client, cinder, state)).To(Succeed())

		g.Expect(listNames(t, r, &corev1.ConfigMapList{}, configBase)).To(ConsistOf(
			configBase+"-1", configBase+"-2", configBase+"-3", configBase+"-4", configBase+"-5"),
			"revision 1 stays while the Job mounts it")
		g.Expect(listNames(t, r, &corev1.SecretList{}, backendBase)).To(ConsistOf(
			backendBase+"-2", backendBase+"-3", backendBase+"-4", backendBase+"-5"))
		g.Expect(listNames(t, r, &corev1.SecretList{}, backupBase)).To(ConsistOf(
			backupBase+"-2", backupBase+"-3", backupBase+"-4", backupBase+"-5"))

		g.Expect(r.Delete(ctx, purge)).To(Succeed())
		g.Expect(r.pruneArtifactHistory(ctx, r.Client, cinder, state)).To(Succeed())
		g.Expect(listNames(t, r, &corev1.ConfigMapList{}, configBase)).NotTo(ContainElement(configBase+"-1"),
			"the revision goes with the last Job that mounted it")
	})

	t.Run("a rollout in flight keeps every revision", func(t *testing.T) {
		g := NewGomegaWithT(t)
		rolling := readyCinderDeployment(cinder)
		rolling.Status.UpdatedReplicas--
		r, state := fixture(rolling)

		g.Expect(r.pruneArtifactHistory(ctx, r.Client, cinder, state)).To(Succeed())

		g.Expect(listNames(t, r, &corev1.ConfigMapList{}, configBase)).To(HaveLen(6))
		g.Expect(listNames(t, r, &corev1.SecretList{}, backendBase)).To(HaveLen(6))
		g.Expect(listNames(t, r, &corev1.SecretList{}, backupBase)).To(HaveLen(6))
	})

	t.Run("a pass without a rendered revision prunes nothing", func(t *testing.T) {
		g := NewGomegaWithT(t)
		r, state := fixture()
		state.art = configArtifacts{}

		g.Expect(r.pruneArtifactHistory(ctx, r.Client, cinder, state)).To(Succeed())

		g.Expect(listNames(t, r, &corev1.ConfigMapList{}, configBase)).To(HaveLen(6))
	})
}

// TestOperatorDefaults_RegistryDriftGuard asserts that every key the renderer
// writes is registered as operator-owned. The reverse direction is deliberately
// not asserted: the registry is static by contract, so it also carries the keys
// a conditional render only sometimes emits and the credential keys the renderer
// never writes at all.
func TestOperatorDefaults_RegistryDriftGuard(t *testing.T) {
	// The maximal CR: every conditional block is on, so the forward check covers
	// the conditionally rendered keys too.
	cinder := cinderForConfig()
	cinder.Spec.GlanceEndpoint = "http://glance.openstack.svc:9292"
	cinder.Spec.InternalTenant = &cinderv1alpha1.InternalTenantSpec{ProjectID: "proj", UserID: "user"}
	cinder.Spec.KeyManager = &cinderv1alpha1.KeyManagerSpec{
		Type:     cinderv1alpha1.KeyManagerTypeBarbican,
		Barbican: &cinderv1alpha1.BarbicanKeyManagerSpec{Endpoint: "http://barbican.openstack.svc:9311"},
	}
	cinder.Spec.Messaging.TLS = &commonv1.MessagingTLSSpec{
		CABundleSecretRef: commonv1.SecretRefSpec{Name: "rabbitmq-ca"},
	}
	cinder.Spec.Logging = &cinderv1alpha1.LoggingSpec{
		Format:          "json",
		Debug:           ptr.To(true),
		PerLoggerLevels: map[string]string{"cinder": "DEBUG"},
	}

	defaults := config.InjectOsloPolicyConfig(
		operatorDefaults(cinder, cache.ResolveServers(&cinder.Spec.Cache, nil)), policyFilePath)

	registered := make(map[[2]string]struct{}, len(cinderv1alpha1.OwnedConfigKeys))
	for _, owned := range cinderv1alpha1.OwnedConfigKeys {
		registered[[2]string{owned.Section, owned.Key}] = struct{}{}
	}
	for section, kvs := range defaults {
		for key := range kvs {
			if _, ok := registered[[2]string{section, key}]; ok {
				continue
			}
			t.Errorf("operatorDefaults renders unregistered key [%s] %s: add it to "+
				"cinderv1alpha1.OwnedConfigKeys", section, key)
		}
	}
}

// TestReconcileConfig_CacheServers covers the server list cinder.conf renders
// into [keystone_authtoken] memcached_servers: the sorted status.serverList of
// the referenced Memcached, the Service name while there is none, a brownfield
// list without a Memcached read, and no ConfigMap with SecretsReady=False on a
// failed read.
func TestReconcileConfig_CacheServers(t *testing.T) {
	entries := []string{
		"memcached-0.memcached.openstack.svc:11211",
		"memcached-1.memcached.openstack.svc:11211",
		"memcached-2.memcached.openstack.svc:11211",
	}
	managed := func() *cinderv1alpha1.Cinder {
		cinder := cinderForConfig()
		cinder.Spec.Cache = commonv1.CacheSpec{
			Backend: "dogpile.cache.pymemcache", ClusterRef: &corev1.LocalObjectReference{Name: "memcached"},
		}
		return cinder
	}

	tests := []struct {
		name     string
		cinder   *cinderv1alpha1.Cinder
		objs     []client.Object
		want     string
		wantGets int32
	}{
		{
			name:     "managed with a server list renders the sorted entries",
			cinder:   managed(),
			objs:     []client.Object{testutil.MemcachedWithServerList(testNamespace, "memcached", entries[1], entries[0], entries[2])},
			want:     strings.Join(entries, ","),
			wantGets: 1,
		},
		{
			name:     "managed without a Memcached renders the Service name",
			cinder:   managed(),
			want:     "memcached:11211",
			wantGets: 1,
		},
		{
			name:     "brownfield renders servers without a Memcached read",
			cinder:   cinderForConfig(),
			objs:     []client.Object{testutil.MemcachedWithServerList(testNamespace, "memcached", entries...)},
			want:     "mc:11211",
			wantGets: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			var gets atomic.Int32
			c := cinderFakeClientBuilder(append(tc.objs, tc.cinder)...).
				WithInterceptorFuncs(testutil.MemcachedGetInterceptor(&gets, nil)).Build()
			r := &CinderReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(50)}

			_, art, err := r.reconcileConfig(context.Background(), r.Client, tc.cinder)
			g.Expect(err).NotTo(HaveOccurred())

			conf := renderedConfigMap(t, r, art.configMapName).Data[cinderConfDataKey]
			g.Expect(iniSection(conf, "keystone_authtoken")).To(HaveKeyWithValue("memcached_servers", tc.want))
			g.Expect(gets.Load()).To(Equal(tc.wantGets))
		})
	}

	t.Run("a failed Memcached read writes no ConfigMap", func(t *testing.T) {
		g := NewGomegaWithT(t)
		var gets atomic.Int32
		cinder := managed()
		c := cinderFakeClientBuilder(cinder).
			WithInterceptorFuncs(testutil.MemcachedGetInterceptor(&gets, context.DeadlineExceeded)).Build()
		r := &CinderReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(50)}

		_, art, err := r.reconcileConfig(context.Background(), r.Client, cinder)
		g.Expect(err).To(MatchError(context.DeadlineExceeded))
		g.Expect(err).To(MatchError(ContainSubstring("resolving cache servers")))
		g.Expect(art).To(Equal(configArtifacts{}))

		var cms corev1.ConfigMapList
		g.Expect(r.List(context.Background(), &cms, client.InNamespace(testNamespace))).To(Succeed())
		g.Expect(cms.Items).To(BeEmpty())
		cond := cinderCondition(cinder, "SecretsReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
	})
}
