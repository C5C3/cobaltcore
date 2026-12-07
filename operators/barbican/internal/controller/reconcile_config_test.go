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
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	"github.com/c5c3/cobaltcore/internal/common/config"
	"github.com/c5c3/cobaltcore/internal/common/database"
	"github.com/c5c3/cobaltcore/internal/common/testutil"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	barbicanv1alpha1 "github.com/c5c3/cobaltcore/operators/barbican/api/v1alpha1"
)

// validProjection returns the secret-store projection a single ready managed
// store produces, so the config tests can render without driving the store step.
func validProjection() secretStoreProjection {
	return secretStoreProjection{
		valid: true,
		sections: map[string]map[string]string{
			"secretstore": {
				"enable_multiple_secret_stores": "true",
				"stores_lookup_suffix":          "primary",
			},
			"secretstore:primary": {
				"secret_store_plugin": "vault_plugin",
				"global_default":      "True",
			},
			"vault_plugin": {
				"vault_url":       instanceURL(testInstanceName, testNamespace),
				"use_ssl":         "true",
				"approle_role_id": "role-id-value",
				"kv_mountpoint":   "barbican",
			},
		},
		credentialsSecretName: "primary" + approleSecretNameSuffix,
		defaultStore:          "primary",
	}
}

// renderConfig runs the config step over the shared Barbican fixture and returns
// the rendered Secret.
func renderConfig(t *testing.T, barbican *barbicanv1alpha1.Barbican, projection secretStoreProjection, objs ...client.Object) (*BarbicanReconciler, *corev1.Secret) {
	t.Helper()
	g := NewGomegaWithT(t)
	r := newBarbicanTestReconciler(append([]client.Object{barbican}, objs...)...)

	res, name, err := r.reconcileConfig(context.Background(), r.Client, barbican, projection)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(name).NotTo(BeEmpty())

	var secret corev1.Secret
	g.Expect(r.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: name}, &secret)).To(Succeed())
	return r, &secret
}

// sectionOf returns the lines of one INI section of the rendered document.
func sectionOf(t *testing.T, rendered, section string) []string {
	t.Helper()
	var (
		lines []string
		in    bool
	)
	for _, line := range strings.Split(rendered, "\n") {
		switch {
		case line == "["+section+"]":
			in = true
		case strings.HasPrefix(line, "["):
			in = false
		case in && line != "":
			lines = append(lines, line)
		}
	}
	if lines == nil {
		t.Fatalf("section [%s] not found in:\n%s", section, rendered)
	}
	return lines
}

func TestReconcileConfig_RendersOneSecretWithBothFiles(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	_, secret := renderConfig(t, barbican, validProjection())

	// One immutable, content-hashed Secret carries both startup files: barbican
	// reads exactly one configuration file, and it holds the vault plugin's
	// approle_role_id, so the whole document is credential-bearing.
	g.Expect(secret.Name).To(HavePrefix(barbican.Name + "-config-"))
	g.Expect(secret.Immutable).NotTo(BeNil())
	g.Expect(*secret.Immutable).To(BeTrue())
	g.Expect(secret.Labels).To(HaveKeyWithValue(config.ConfigBaseLabelKey, barbican.Name+"-config"))
	g.Expect(secret.Data).To(HaveLen(2))
	g.Expect(secret.Data).To(HaveKey(barbicanConfDataKey))
	g.Expect(secret.Data).To(HaveKey(barbicanPasteDataKey))
}

func TestReconcileConfig_OperatorOwnedOptions(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	_, secret := renderConfig(t, barbican, validProjection())
	rendered := string(secret.Data[barbicanConfDataKey])

	// The schema has exactly one writer: the db-sync Job, never the API pods.
	g.Expect(sectionOf(t, rendered, "DEFAULT")).To(ContainElement("db_auto_create = false"))
	// The links in API responses address the published endpoint.
	g.Expect(sectionOf(t, rendered, "DEFAULT")).To(ContainElement(
		fmt.Sprintf("host_href = http://%s.%s.svc.cluster.local:%d", barbican.Name, testNamespace, barbicanAPIPort),
	))
	// No worker Deployment exists, so asynchronous order processing stays off.
	g.Expect(sectionOf(t, rendered, "queue")).To(Equal([]string{"enable = false"}))
	// The DSN arrives through OS_DATABASE__CONNECTION; the file carries only the
	// parseable placeholder and the oslo.db tuning.
	g.Expect(sectionOf(t, rendered, "database")).To(ConsistOf(
		"connection = "+dbConnectionPlaceholder,
		"connection_recycle_time = 600",
		"max_retries = -1",
	))
	// The middleware password is env-injected, never rendered.
	g.Expect(sectionOf(t, rendered, "keystone_authtoken")).NotTo(ContainElement(HavePrefix("password =")))
	g.Expect(sectionOf(t, rendered, "keystone_authtoken")).To(ContainElement("auth_url = " + barbican.Spec.KeystoneEndpoint))
	g.Expect(sectionOf(t, rendered, "keystone_authtoken")).To(ContainElement("memcached_servers = mc:11211"))
	// The validation bound keeps a Keystone that stops answering from holding a
	// worker for the kernel's retransmission limit.
	g.Expect(sectionOf(t, rendered, "keystone_authtoken")).To(ContainElement("http_connect_timeout = 10"))
	// Secure-RBAC defaults are on, enforce_scope is not rendered, and
	// policy_file is absent without spec.policyOverrides.
	g.Expect(sectionOf(t, rendered, "oslo_policy")).To(ConsistOf("enforce_new_defaults = true"))
}

// TestReconcileConfig_GatewayHostHrefHasNoTrailingSlash pins the endpoint shape
// barbican concatenates its self-referencing links onto.
func TestReconcileConfig_GatewayHostHrefHasNoTrailingSlash(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Spec.Gateway = &commonv1.GatewaySpec{Hostname: "barbican.example.com"}
	_, secret := renderConfig(t, barbican, validProjection())

	g.Expect(sectionOf(t, string(secret.Data[barbicanConfDataKey]), "DEFAULT")).
		To(ContainElement("host_href = https://barbican.example.com"))
}

func TestReconcileConfig_SecretStoreSectionsFollowTheProjection(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	_, secret := renderConfig(t, barbican, validProjection())
	rendered := string(secret.Data[barbicanConfDataKey])

	g.Expect(sectionOf(t, rendered, "secretstore")).To(ConsistOf(
		"enable_multiple_secret_stores = true", "stores_lookup_suffix = primary",
	))
	g.Expect(sectionOf(t, rendered, "secretstore:primary")).To(ConsistOf(
		"global_default = True", "secret_store_plugin = vault_plugin",
	))
	g.Expect(sectionOf(t, rendered, "vault_plugin")).To(ContainElement("approle_role_id = role-id-value"))
	g.Expect(rendered).NotTo(ContainSubstring("approle_secret_id"))
}

func TestReconcileConfig_PolicyOverridesAreInjected(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Spec.PolicyOverrides = &commonv1.PolicySpec{
		Rules: map[string]string{"secrets:get": "role:admin"},
	}
	_, secret := renderConfig(t, barbican, validProjection())

	g.Expect(sectionOf(t, string(secret.Data[barbicanConfDataKey]), "oslo_policy")).
		To(ConsistOf("enforce_new_defaults = true", "policy_file = "+policyFilePath))
	g.Expect(secret.Data).To(HaveKey(policyFileDataKey))
	g.Expect(string(secret.Data[policyFileDataKey])).To(ContainSubstring("secrets:get"))
}

// TestReconcileConfig_ExtraConfigOverlay covers both halves of the escape hatch:
// a free option is merged, and an override of an operator-owned key is honored
// but surfaced through ExtraConfigHealthy so the deviation is visible in status.
func TestReconcileConfig_ExtraConfigOverlay(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Spec.ExtraConfig = map[string]map[string]string{
		"DEFAULT":   {"db_auto_create": "true"},
		"crypto":    {"enabled_crypto_plugins": "simple_crypto"},
		"kombu_ssl": {"version": "TLSv1_2"},
	}
	r, secret := renderConfig(t, barbican, validProjection())
	rendered := string(secret.Data[barbicanConfDataKey])

	g.Expect(sectionOf(t, rendered, "DEFAULT")).To(ContainElement("db_auto_create = true"), "the user override wins")
	g.Expect(sectionOf(t, rendered, "crypto")).To(ConsistOf("enabled_crypto_plugins = simple_crypto"))
	g.Expect(sectionOf(t, rendered, "kombu_ssl")).To(ConsistOf("version = TLSv1_2"))

	cond := barbicanCondition(barbican, config.ConditionTypeExtraConfigHealthy)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(config.ConditionReasonOwnedKeysOverridden))
	g.Expect(cond.Message).To(ContainSubstring("[DEFAULT] db_auto_create"))
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(
		ContainElement(ContainSubstring(config.EventReasonExtraConfigOwnedKeyOverride)),
	)
}

// TestReconcileConfig_UserConnectionParametersRenderIntoTheFile pins the opt-out
// of the API container's socket-timeout override: the file carries no
// connection_parameters by default, and a user value is merged as a free option
// (the key is not operator-owned), which is what drops the env variable.
func TestReconcileConfig_UserConnectionParametersRenderIntoTheFile(t *testing.T) {
	t.Run("the default renders no connection_parameters", func(t *testing.T) {
		g := NewGomegaWithT(t)
		_, secret := renderConfig(t, testBarbican(), validProjection())

		g.Expect(string(secret.Data[barbicanConfDataKey])).NotTo(ContainSubstring("connection_parameters"))
	})

	t.Run("a user value lands under [database]", func(t *testing.T) {
		g := NewGomegaWithT(t)
		barbican := testBarbican()
		barbican.Spec.ExtraConfig = map[string]map[string]string{
			"database": {"connection_parameters": "read_timeout=60&write_timeout=60"},
		}
		_, secret := renderConfig(t, barbican, validProjection())

		g.Expect(sectionOf(t, string(secret.Data[barbicanConfDataKey]), "database")).
			To(ContainElement("connection_parameters = read_timeout=60&write_timeout=60"))
		cond := barbicanCondition(barbican, config.ConditionTypeExtraConfigHealthy)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal(config.ConditionReasonNoOwnedKeysOverridden))
	})
}

// TestReconcileConfig_PolicyDefaultsOverrideIsReported pins the Reported
// treatment of [oslo_policy] enforce_new_defaults: an extraConfig override of it
// wins in the rendered file and is surfaced through ExtraConfigHealthy and a
// Warning event, while other oslo_policy options, enforce_scope among them, merge
// beside the operator key without a report.
func TestReconcileConfig_PolicyDefaultsOverrideIsReported(t *testing.T) {
	g := NewGomegaWithT(t)

	// TestOperatorDefaults_RegistryDriftGuard pins that the key is registered;
	// this test pins how an override of it is treated.
	var owned *config.OwnedKey
	for i := range barbicanv1alpha1.OwnedConfigKeys {
		if k := &barbicanv1alpha1.OwnedConfigKeys[i]; k.Section == "oslo_policy" && k.Key == "enforce_new_defaults" {
			owned = k
			break
		}
	}
	g.Expect(owned).NotTo(BeNil())
	g.Expect(owned.Rejected).To(BeFalse(), "an override is reported, not rejected at admission")
	g.Expect(owned.Impact).NotTo(BeEmpty())
	impact := owned.Impact

	tests := []struct {
		name         string
		extraConfig  map[string]map[string]string
		wantSection  []string
		wantReported bool
	}{
		{
			name:         "override turns the new defaults off",
			extraConfig:  map[string]map[string]string{"oslo_policy": {"enforce_new_defaults": "false"}},
			wantSection:  []string{"enforce_new_defaults = false"},
			wantReported: true,
		},
		{
			name:        "enforce_scope is a free option",
			extraConfig: map[string]map[string]string{"oslo_policy": {"enforce_scope": "true"}},
			wantSection: []string{"enforce_new_defaults = true", "enforce_scope = true"},
		},
		{
			name:        "no extraConfig",
			wantSection: []string{"enforce_new_defaults = true"},
		},
		{
			name:        "empty oslo_policy section",
			extraConfig: map[string]map[string]string{"oslo_policy": {}},
			wantSection: []string{"enforce_new_defaults = true"},
		},
		{
			name:        "unowned oslo_policy option",
			extraConfig: map[string]map[string]string{"oslo_policy": {"policy_default_rule": "default"}},
			wantSection: []string{"enforce_new_defaults = true", "policy_default_rule = default"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			barbican := testBarbican()
			barbican.Spec.ExtraConfig = tc.extraConfig
			r, secret := renderConfig(t, barbican, validProjection())

			g.Expect(sectionOf(t, string(secret.Data[barbicanConfDataKey]), "oslo_policy")).To(ConsistOf(tc.wantSection))

			cond := barbicanCondition(barbican, config.ConditionTypeExtraConfigHealthy)
			g.Expect(cond).NotTo(BeNil())
			events := collectEvents(r.Recorder.(*record.FakeRecorder))
			if tc.wantReported {
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(config.ConditionReasonOwnedKeysOverridden))
				g.Expect(cond.Message).To(ContainSubstring("[oslo_policy] enforce_new_defaults (" + impact + ")"))
				g.Expect(events).To(ContainElement(
					HavePrefix(corev1.EventTypeWarning + " " + config.EventReasonExtraConfigOwnedKeyOverride),
				))
				return
			}
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(cond.Reason).To(Equal(config.ConditionReasonNoOwnedKeysOverridden))
			g.Expect(events).NotTo(ContainElement(ContainSubstring(config.EventReasonExtraConfigOwnedKeyOverride)))
		})
	}
}

// TestOperatorDefaults_RegistryDriftGuard is the completeness check tying
// operatorDefaults to barbicanv1alpha1.OwnedConfigKeys: every key the operator
// renders must be registered (forward) and every registered key must be
// rendered (reverse), so the registry and the renderer cannot drift apart.
func TestOperatorDefaults_RegistryDriftGuard(t *testing.T) {
	g := NewGomegaWithT(t)

	// Exercise every conditional branch: a store scoped to a server namespace
	// with a CA bundle for the optional [vault_plugin] pair, a region beside the
	// fixture's cache servers for the optional [keystone_authtoken] pair, and the
	// injected oslo_policy.policy_file.
	store := readyStore(brownfieldStoreNamed("external", "https://bao.example.com:8200", true))
	store.Spec.OpenBao.Namespace = "tenant-a"
	store.Spec.OpenBao.Server.CABundleSecretRef = &barbicanv1alpha1.SecretNameRefSpec{Name: "bao-ca"}
	creds := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "brownfield-approle", Namespace: testNamespace},
		Data: map[string][]byte{
			barbicanv1alpha1.OpenBaoRoleIDKey:   []byte("brownfield-role"),
			barbicanv1alpha1.OpenBaoSecretIDKey: []byte("brownfield-secret"),
		},
	}
	_, _, projection, err := projectStores(t, store, creds)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(projection.valid).To(BeTrue())

	barbican := testBarbican()
	barbican.Spec.Region = "RegionOne"
	defaults := config.InjectOsloPolicyConfig(
		operatorDefaults(barbican, projection, cache.ResolveServers(&barbican.Spec.Cache, nil)), policyFilePath)

	registered := make(map[[2]string]struct{}, len(barbicanv1alpha1.OwnedConfigKeys))
	for _, o := range barbicanv1alpha1.OwnedConfigKeys {
		registered[[2]string{o.Section, o.Key}] = struct{}{}
	}

	// Forward check: every rendered (section, key) is registered. The per-store
	// [secretstore:<name>] sections take their names from the attached stores,
	// so the static registry cannot spell them.
	for section, kvs := range defaults {
		if strings.HasPrefix(section, storeSectionPrefix) {
			continue
		}
		for key := range kvs {
			if _, ok := registered[[2]string{section, key}]; ok {
				continue
			}
			t.Errorf("operatorDefaults renders unregistered key [%s] %s: add it to "+
				"barbicanv1alpha1.OwnedConfigKeys", section, key)
		}
	}

	// Reverse check: every registered key is rendered by operatorDefaults or on
	// the extras list. The extras are credential keys the renderer never emits:
	// [keystone_authtoken] password and [vault_plugin] approle_secret_id arrive
	// through their env overrides, and [vault_plugin] root_token_id is registered
	// only so the webhook rejects it.
	reverseExtras := map[[2]string]struct{}{
		{"keystone_authtoken", "password"}:    {},
		{"vault_plugin", "approle_secret_id"}: {},
		{"vault_plugin", "root_token_id"}:     {},
	}
	for _, o := range barbicanv1alpha1.OwnedConfigKeys {
		if _, ok := defaults[o.Section][o.Key]; ok {
			continue
		}
		if _, ok := reverseExtras[[2]string{o.Section, o.Key}]; ok {
			continue
		}
		t.Errorf("registry key [%s] %s is not rendered by operatorDefaults: remove it "+
			"from barbicanv1alpha1.OwnedConfigKeys or extend the drift-guard extras list", o.Section, o.Key)
	}
}

func TestReconcileConfig_PluginSectionsAreMerged(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Spec.Plugins = []commonv1.PluginSpec{{
		Name:          "simple-crypto",
		ConfigSection: "simple_crypto_plugin",
		Config:        map[string]string{"plugin_name": "Software Only Crypto"},
	}}
	_, secret := renderConfig(t, barbican, validProjection())

	g.Expect(sectionOf(t, string(secret.Data[barbicanConfDataKey]), "simple_crypto_plugin")).
		To(ConsistOf("plugin_name = Software Only Crypto"))
}

// TestReconcileConfig_DuplicatePluginSectionFails covers the rendering failure
// path: the step must flip SecretsReady=False rather than leaving the aggregate
// Ready stale-True at the new generation.
func TestReconcileConfig_DuplicatePluginSectionFails(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Spec.Plugins = []commonv1.PluginSpec{
		{Name: "first", ConfigSection: "crypto", Config: map[string]string{"a": "1"}},
		{Name: "second", ConfigSection: "crypto", Config: map[string]string{"b": "2"}},
	}
	r := newBarbicanTestReconciler(barbican)

	_, name, err := r.reconcileConfig(context.Background(), r.Client, barbican, validProjection())

	g.Expect(err).To(MatchError(ContainSubstring("rendering plugin config")))
	g.Expect(name).To(BeEmpty())
	cond := barbicanCondition(barbican, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
}

// TestReconcileConfig_InvalidProjectionKeepsLastGood is the retention contract:
// with no renderable secret-store projection the step returns the Secret the
// running Deployment mounts and writes nothing, so a store that went unready
// cannot roll the pods onto a config without a secret store.
func TestReconcileConfig_InvalidProjectionKeepsLastGood(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	lastGood := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: barbican.Name + "-config-deadbeef", Namespace: testNamespace,
			Labels: map[string]string{config.ConfigBaseLabelKey: barbican.Name + "-config"},
		},
		Data: map[string][]byte{barbicanConfDataKey: []byte("[DEFAULT]\n")},
	}
	r := newBarbicanTestReconciler(barbican, lastGood,
		testProjectedDeployment(lastGood.Name))

	res, name, err := r.reconcileConfig(context.Background(), r.Client, barbican, secretStoreProjection{})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(name).To(Equal(lastGood.Name))

	var secrets corev1.SecretList
	g.Expect(r.List(context.Background(), &secrets, client.InNamespace(testNamespace),
		client.MatchingLabels{config.ConfigBaseLabelKey: barbican.Name + "-config"})).To(Succeed())
	g.Expect(secrets.Items).To(HaveLen(1), "nothing is re-rendered against an invalid projection")

	// The ownership guard still runs on the retention path.
	g.Expect(barbicanCondition(barbican, config.ConditionTypeExtraConfigHealthy)).NotTo(BeNil())
}

// TestReconcileConfig_InvalidProjectionOnFirstInstall covers the same path
// before any Deployment exists: there is no last-good to keep, and the empty
// name is what makes the database and deployment steps wait.
func TestReconcileConfig_InvalidProjectionOnFirstInstall(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	r := newBarbicanTestReconciler(barbican)

	res, name, err := r.reconcileConfig(context.Background(), r.Client, barbican, secretStoreProjection{})

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(name).To(BeEmpty())
}

// TestReconcileConfig_PrunesToRetainCount pins where the history is pruned and
// the rollback depth: the config step publishes without pruning, and a
// converged pass leaves three historical Secrets beside the current one.
func TestReconcileConfig_PrunesToRetainCount(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()

	stale := staleConfigSecrets(barbican, 5)
	r, current := renderConfig(t, barbican, validProjection(), stale...)
	g.Expect(configSecretNames(t, r, barbican)).To(HaveLen(len(stale)+1), "the config step publishes without pruning")

	g.Expect(r.pruneConfigHistory(context.Background(), r.Client, barbican, current.Name)).To(Succeed())
	names := configSecretNames(t, r, barbican)
	g.Expect(names).To(HaveLen(defaultConfigRetainCount+1),
		"the current Secret plus %d historical ones", defaultConfigRetainCount)
	g.Expect(names).To(ContainElement(current.Name))
}

// TestPruneConfigHistory_KeepsRevisionsJobsRead pins the Job pin: a db-clean run
// the CronJob started from an earlier template keeps the revision it reads,
// however far past the rollback depth it is.
func TestPruneConfigHistory_KeepsRevisionsJobsRead(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()

	stale := staleConfigSecrets(barbican, 5)
	oldest := stale[0].GetName()
	run := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: barbican.Name + "-db-clean-29000000", Namespace: testNamespace},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
			Name:         "config",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: oldest}},
		}}}}},
	}
	r, current := renderConfig(t, barbican, validProjection(), append(stale, run)...)

	g.Expect(r.pruneConfigHistory(context.Background(), r.Client, barbican, current.Name)).To(Succeed())
	g.Expect(configSecretNames(t, r, barbican)).To(ConsistOf(current.Name, oldest,
		stale[2].GetName(), stale[3].GetName(), stale[4].GetName()),
		"the current Secret, the %d newest historical ones, and the one a Job reads", defaultConfigRetainCount)
}

// staleConfigSecrets returns n historical config Secrets the Barbican owns, the
// first one the oldest.
func staleConfigSecrets(barbican *barbicanv1alpha1.Barbican, n int) []client.Object {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	stale := make([]client.Object, 0, n)
	for i := range n {
		stale = append(stale, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:              fmt.Sprintf("%s-config-stale%d", barbican.Name, i),
				Namespace:         testNamespace,
				CreationTimestamp: metav1.NewTime(created.Add(time.Duration(i) * time.Hour)),
				Labels:            map[string]string{config.ConfigBaseLabelKey: barbican.Name + "-config"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: barbicanv1alpha1.GroupVersion.String(),
					Kind:       "Barbican",
					Name:       barbican.Name,
					UID:        barbican.UID,
					Controller: func() *bool { b := true; return &b }(),
				}},
			},
		})
	}
	return stale
}

// configSecretNames lists the config Secret revisions left in the namespace.
func configSecretNames(t *testing.T, r *BarbicanReconciler, barbican *barbicanv1alpha1.Barbican) []string {
	t.Helper()
	var secrets corev1.SecretList
	if err := r.List(context.Background(), &secrets, client.InNamespace(testNamespace),
		client.MatchingLabels{config.ConfigBaseLabelKey: barbican.Name + "-config"}); err != nil {
		t.Fatalf("listing config Secrets: %v", err)
	}
	names := make([]string, 0, len(secrets.Items))
	for i := range secrets.Items {
		names = append(names, secrets.Items[i].Name)
	}
	return names
}

// TestReconcileService_UnconvergedPassKeepsConfigHistory pins that a pass the
// pipeline did not finish prunes nothing: with a valid store projection and a
// migrated schema the pass holds on the API Deployment rollout, so a revision
// a pod of the old template still mounts may be among the historical ones.
func TestReconcileService_UnconvergedPassKeepsConfigHistory(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	barbican := testBarbican()
	stale := staleConfigSecrets(barbican, 5)
	r := newBarbicanTestReconciler(append(stale, barbican,
		readyClusterSecretStore(openBaoClusterStoreName), barbicanDBSecret(), barbicanServiceUserSecret("pw"),
		readyStore(managedStoreNamed(testStoreName, true)), managedApproleSecret(testStoreName, testRoleID, testSecretID))...)

	// The schema is already migrated against the revision the pass renders.
	_, projection, err := r.reconcileSecretStores(ctx, r.Client, barbican)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(projection.valid).To(BeTrue())
	_, current, err := r.reconcileConfig(ctx, r.Client, barbican, projection)
	g.Expect(err).NotTo(HaveOccurred())
	jobs := barbicanJobSetParams(barbican, current)
	g.Expect(r.Create(ctx, terminatedJob(database.SyncJob(jobs), batchv1.JobComplete, "sync-uid"))).To(Succeed())
	g.Expect(r.Create(ctx, terminatedJob(dbIndexJob(jobs), batchv1.JobComplete, "index-uid"))).To(Succeed())

	res, err := r.reconcileService(ctx, r.Client, barbican)

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(res.RequeueAfter).NotTo(BeZero())
	g.Expect(barbicanCondition(barbican, "DeploymentReady").Reason).To(Equal(conditionReasonWaitingForDeployment))
	g.Expect(configSecretNames(t, r, barbican)).To(HaveLen(len(stale)+1),
		"a pass waiting on the rollout keeps every revision past the %d retained", defaultConfigRetainCount)
}

// TestReconcileConfig_ServiceUserDefaultsWithoutWebhook pins that a CR which
// bypassed the defaulting webhook renders the same identity the webhook would
// have stored, and reads the password from the defaulted key.
func TestReconcileConfig_ServiceUserDefaultsWithoutWebhook(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican() // identity fields left empty
	_, secret := renderConfig(t, barbican, validProjection())

	authtoken := sectionOf(t, string(secret.Data[barbicanConfDataKey]), "keystone_authtoken")
	g.Expect(authtoken).To(ContainElements(
		"username = barbican", "project_name = service",
		"user_domain_name = Default", "project_domain_name = Default"))
	g.Expect(effectiveServiceUserKey(barbican)).To(Equal("password"))

	defaulted := testBarbican()
	defaulted.Spec.ServiceUser = defaulted.Spec.EffectiveServiceUser()
	want, err := renderBarbicanConfig(defaulted, validProjection(), "mc:11211", "")
	g.Expect(err).NotTo(HaveOccurred())
	got, err := renderBarbicanConfig(barbican, validProjection(), "mc:11211", "")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(Equal(want), "admission and reconciliation resolve the same service user")
}

// TestReconcileConfig_PolicyConfigMapRevisions covers the referenced policy
// input: its rules render under the inline ones, an edit publishes a new
// revision, and a ConfigMap that goes away fails the step without touching the
// revision the Deployment still mounts.
func TestReconcileConfig_PolicyConfigMapRevisions(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	barbican := testBarbican()
	rules := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "rules", Namespace: testNamespace},
		Data:       map[string]string{"policy.yaml": "secrets:get: role:admin"},
	}
	barbican.Spec.PolicyOverrides = &commonv1.PolicySpec{
		ConfigMapRef: &corev1.LocalObjectReference{Name: rules.Name},
		Rules:        map[string]string{"secrets:post": "role:member"},
	}
	r := newBarbicanTestReconciler(barbican, rules)
	read := func(name string) *corev1.Secret {
		var secret corev1.Secret
		g.Expect(r.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: name}, &secret)).To(Succeed())
		return &secret
	}

	_, first, err := r.reconcileConfig(ctx, r.Client, barbican, validProjection())
	g.Expect(err).NotTo(HaveOccurred())
	policyYAML := string(read(first).Data[policyFileDataKey])
	g.Expect(policyYAML).To(ContainSubstring("role:admin"), "the referenced rules render")
	g.Expect(policyYAML).To(ContainSubstring("role:member"), "the inline rules render over them")

	rules.Data["policy.yaml"] = "secrets:get: role:reader"
	g.Expect(r.Update(ctx, rules)).To(Succeed())
	_, edited, err := r.reconcileConfig(ctx, r.Client, barbican, validProjection())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(edited).NotTo(Equal(first), "a policy edit publishes a new revision")

	g.Expect(r.Delete(ctx, rules)).To(Succeed())
	_, name, err := r.reconcileConfig(ctx, r.Client, barbican, validProjection())
	g.Expect(err).To(MatchError(ContainSubstring("building policy")))
	g.Expect(name).To(BeEmpty(), "the Deployment step never runs on a failed render")
	g.Expect(barbicanCondition(barbican, "SecretsReady").Reason).To(Equal(conditionReasonConfigError))
	read(edited) // the last revision that rendered survives
}

// TestRenderPasteINI_Layout grounds the rendered file in the one the 2026.1 and
// 2026.2 images ship: the oslo request_id filter in every pipeline, and neither
// the repoze.profile pipeline nor its filter section. /healthcheck is routed to
// the oslo healthcheck app. 2025.2 is below the release floor; a stored CR at it
// is admitted unchanged and must render the same 2026.1 layout the floor
// warning promises.
func TestRenderPasteINI_Layout(t *testing.T) {
	for _, release := range []string{"2025.2", "2026.1", "2026.2"} {
		t.Run(release, func(t *testing.T) {
			g := NewGomegaWithT(t)
			barbican := testBarbican()
			barbican.Spec.OpenStackRelease = release

			rendered, err := renderPasteINI(barbican)
			g.Expect(err).NotTo(HaveOccurred())

			// The healthcheck app sits above the pipeline, so the probes stay
			// outside authtoken.
			g.Expect(sectionOf(t, rendered, "composite:main")).To(ContainElement("/healthcheck = healthcheck"))
			g.Expect(sectionOf(t, rendered, "app:healthcheck")).To(
				ContainElement("paste.app_factory = oslo_middleware:Healthcheck.app_factory"),
			)
			g.Expect(sectionOf(t, rendered, "composite:main")).To(ContainElement("/v1 = " + keystonePipelineName))

			g.Expect(rendered).NotTo(ContainSubstring("repoze.profile"))
			g.Expect(rendered).NotTo(ContainSubstring("[pipeline:barbican-profile]"))
			g.Expect(rendered).NotTo(ContainSubstring("[filter:profile]"))
			g.Expect(sectionOf(t, rendered, "filter:request_id")).To(
				ContainElement("paste.filter_factory = oslo_middleware.request_id:RequestId.factory"),
			)
			pipelines := pipelineDirectives(rendered)
			g.Expect(pipelines).To(HaveKey("pipeline:barbican-api-keystone-audit"))
			for section, directive := range pipelines {
				g.Expect(directive).To(ContainSubstring("request_id"), "pipeline %s", section)
			}
		})
	}
}

// TestRenderPasteINI_MiddlewareExtendsTheKeystonePipeline pins which of the
// shipped pipelines spec.middleware reaches: the one composite:main routes /v1
// to, since that is the pipeline that serves the API.
func TestRenderPasteINI_MiddlewareExtendsTheKeystonePipeline(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Spec.Middleware = []commonv1.MiddlewareSpec{{
		Name:          "audit",
		FilterFactory: "keystonemiddleware.audit:filter_factory",
		Position:      commonv1.PipelinePositionAfter,
	}}

	rendered, err := renderPasteINI(barbican)
	g.Expect(err).NotTo(HaveOccurred())

	directive := pipelineDirectives(rendered)["pipeline:"+keystonePipelineName]
	g.Expect(directive).To(Equal("cors request_id http_proxy_to_wsgi authtoken context microversion audit apiapp"))
}

// TestRenderPasteINI_DuplicateMiddlewareIsRejected covers the renderer's own
// guard reaching the config step: a duplicate filter name would silently
// overwrite a section, so it fails the render instead.
func TestRenderPasteINI_DuplicateMiddlewareIsRejected(t *testing.T) {
	g := NewGomegaWithT(t)
	barbican := testBarbican()
	barbican.Spec.Middleware = []commonv1.MiddlewareSpec{
		{Name: "extra", FilterFactory: "a:factory", Position: commonv1.PipelinePositionAfter},
		{Name: "extra", FilterFactory: "b:factory", Position: commonv1.PipelinePositionAfter},
	}
	r := newBarbicanTestReconciler(barbican)

	_, name, err := r.reconcileConfig(context.Background(), r.Client, barbican, validProjection())

	g.Expect(err).To(MatchError(ContainSubstring("rendering barbican-api-paste.ini")))
	g.Expect(name).To(BeEmpty())
	g.Expect(barbicanCondition(barbican, "SecretsReady").Reason).To(Equal(conditionReasonConfigError))
}

// pipelineDirectives maps each [pipeline:*] section name to its pipeline value.
func pipelineDirectives(rendered string) map[string]string {
	directives := map[string]string{}
	current := ""
	for _, line := range strings.Split(rendered, "\n") {
		if strings.HasPrefix(line, "[pipeline:") && strings.HasSuffix(line, "]") {
			current = strings.Trim(line, "[]")
			continue
		}
		if strings.HasPrefix(line, "[") {
			current = ""
			continue
		}
		if current != "" && strings.HasPrefix(line, "pipeline = ") {
			directives[current] = strings.TrimPrefix(line, "pipeline = ")
		}
	}
	return directives
}

// TestReconcileConfig_CacheServers covers the server list barbican.conf
// renders into [keystone_authtoken] memcached_servers: the sorted
// status.serverList of the referenced Memcached, the Service name while there
// is none, a brownfield list without a Memcached read, and no Secret with
// SecretsReady=False on a failed read.
func TestReconcileConfig_CacheServers(t *testing.T) {
	entries := []string{
		"memcached-0.memcached.openstack.svc:11211",
		"memcached-1.memcached.openstack.svc:11211",
		"memcached-2.memcached.openstack.svc:11211",
	}
	managed := func() *barbicanv1alpha1.Barbican {
		barbican := testBarbican()
		barbican.Spec.Cache = commonv1.CacheSpec{
			Backend: "dogpile.cache.pymemcache", ClusterRef: &corev1.LocalObjectReference{Name: "memcached"},
		}
		return barbican
	}

	tests := []struct {
		name     string
		barbican *barbicanv1alpha1.Barbican
		objs     []client.Object
		want     string
		wantGets int32
	}{
		{
			name:     "managed with a server list renders the sorted entries",
			barbican: managed(),
			objs:     []client.Object{testutil.MemcachedWithServerList(testNamespace, "memcached", entries[2], entries[1], entries[0])},
			want:     strings.Join(entries, ","),
			wantGets: 1,
		},
		{
			name:     "managed without a Memcached renders the Service name",
			barbican: managed(),
			want:     "memcached:11211",
			wantGets: 1,
		},
		{
			name:     "brownfield renders servers without a Memcached read",
			barbican: testBarbican(),
			objs:     []client.Object{testutil.MemcachedWithServerList(testNamespace, "memcached", entries...)},
			want:     "mc:11211",
			wantGets: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			var gets atomic.Int32
			c := barbicanFakeClientBuilder(append(tc.objs, tc.barbican)...).
				WithInterceptorFuncs(testutil.MemcachedGetInterceptor(&gets, nil)).Build()
			r := &BarbicanReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(50)}

			_, name, err := r.reconcileConfig(context.Background(), r.Client, tc.barbican, validProjection())
			g.Expect(err).NotTo(HaveOccurred())

			var secret corev1.Secret
			g.Expect(r.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: name}, &secret)).To(Succeed())
			g.Expect(sectionOf(t, string(secret.Data[barbicanConfDataKey]), "keystone_authtoken")).
				To(ContainElement("memcached_servers = " + tc.want))
			g.Expect(gets.Load()).To(Equal(tc.wantGets))
		})
	}

	t.Run("a failed Memcached read writes no Secret", func(t *testing.T) {
		g := NewGomegaWithT(t)
		var gets atomic.Int32
		barbican := managed()
		c := barbicanFakeClientBuilder(barbican).
			WithInterceptorFuncs(testutil.MemcachedGetInterceptor(&gets, context.DeadlineExceeded)).Build()
		r := &BarbicanReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(50)}

		_, name, err := r.reconcileConfig(context.Background(), r.Client, barbican, validProjection())
		g.Expect(err).To(MatchError(context.DeadlineExceeded))
		g.Expect(err).To(MatchError(ContainSubstring("resolving cache servers")))
		g.Expect(name).To(BeEmpty())

		var secrets corev1.SecretList
		g.Expect(r.List(context.Background(), &secrets, client.InNamespace(testNamespace))).To(Succeed())
		g.Expect(secrets.Items).To(BeEmpty())
		cond := barbicanCondition(barbican, "SecretsReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
	})
}
