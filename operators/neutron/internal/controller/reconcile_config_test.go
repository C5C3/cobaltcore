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
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// neutronForConfig returns the Neutron the config tests render, carrying a
// region so the optional [keystone_authtoken] keys are exercised.
func neutronForConfig() *neutronv1alpha1.Neutron {
	neutron := validNeutron()
	neutron.Spec.Region = "RegionOne"
	return neutron
}

// resolvedForConfig is the OVN projection the config step consumes, as the
// endpoint step resolves it inside one cluster.
func resolvedForConfig() resolvedOVNEndpoints {
	return resolvedOVNEndpoints{
		nbAddress: testNorthboundAddress,
		sbAddress: testSouthboundAddress,
		central:   ovnCentralFixture(),
	}
}

// renderConfig runs the config step over a fresh reconciler and returns both,
// so a test reads the artefact the pass wrote.
func renderConfig(t *testing.T, neutron *neutronv1alpha1.Neutron, objs ...client.Object) (*NeutronReconciler, string) {
	t.Helper()

	r := newNeutronTestReconciler(append([]client.Object{neutron}, objs...)...)
	_, name, err := r.reconcileConfig(context.Background(), r.Client, neutron, resolvedForConfig())
	if err != nil {
		t.Fatalf("rendering the config ConfigMap: %v", err)
	}
	return r, name
}

// renderedConfigMap re-reads the ConfigMap the config step created.
func renderedConfigMap(t *testing.T, r *NeutronReconciler, name string) *corev1.ConfigMap {
	t.Helper()

	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: testNamespace, Name: name}
	if err := r.Get(context.Background(), key, &cm); err != nil {
		t.Fatalf("re-reading config ConfigMap %s: %v", name, err)
	}
	return &cm
}

// iniSections returns the section names of a rendered INI file, in file order.
func iniSections(rendered string) []string {
	var names []string
	for _, line := range strings.Split(rendered, "\n") {
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			names = append(names, strings.TrimSuffix(strings.TrimPrefix(line, "["), "]"))
		}
	}
	return names
}

// TestReconcileConfig_RendersTheConfigFiles pins the artefact the pods mount:
// the data keys, the immutability that forces a new name instead of an in-place
// edit the kubelet would propagate mid-request, and the keys each file carries.
func TestReconcileConfig_RendersTheConfigFiles(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	r, name := renderConfig(t, neutron)

	cm := renderedConfigMap(t, r, name)
	g.Expect(name).To(HavePrefix("neutron-config-"))
	g.Expect(cm.Immutable).NotTo(BeNil())
	g.Expect(*cm.Immutable).To(BeTrue())
	// logging.conf joins the set only for json logging, which the fixture does
	// not ask for (see TestReconcileConfig_JSONLoggingShipsLoggingConf).
	g.Expect(cm.Data).To(HaveLen(3))
	g.Expect(cm.Data).To(HaveKey(neutronConfDataKey))
	g.Expect(cm.Data).To(HaveKey(ml2ConfDataKey))
	g.Expect(cm.Data).To(HaveKey(uwsgiConfDataKey))

	// uWSGI expands its own magic variable while it reads the file, so the "%t"
	// reaches the ConfigMap verbatim.
	g.Expect(cm.Data[uwsgiConfDataKey]).To(Equal("[uwsgi]\nstart-time = %t\n"))

	conf := cm.Data[neutronConfDataKey]
	g.Expect(conf).To(ContainSubstring("core_plugin = ml2"))
	g.Expect(conf).To(ContainSubstring("service_plugins = ovn-router"))
	g.Expect(conf).To(ContainSubstring("auth_strategy = keystone"))
	g.Expect(conf).To(ContainSubstring("api_paste_config = " + apiPasteConfigPath))
	g.Expect(conf).To(ContainSubstring("state_path = " + neutronStatePath))
	// The API pods serve HTTP alone; the RPC side runs in the worker Deployment.
	g.Expect(conf).To(ContainSubstring("rpc_workers = 0"))
	g.Expect(conf).To(ContainSubstring("rpc_state_report_workers = 0"))
	g.Expect(conf).To(ContainSubstring("dhcp_agent_notification = false"))
	g.Expect(conf).To(ContainSubstring("dns_domain = cobaltcore.local."))
	g.Expect(conf).To(ContainSubstring("notify_nova_on_port_status_changes = false"))
	g.Expect(conf).To(ContainSubstring("notify_nova_on_port_data_changes = false"))
	g.Expect(conf).To(ContainSubstring("[oslo_messaging_notifications]"))
	g.Expect(conf).To(ContainSubstring("driver = noop"))
	g.Expect(conf).To(ContainSubstring("lock_path = " + neutronStatePath + "/lock"))
	// The database URL is a placeholder the OS_DATABASE__CONNECTION env override
	// replaces at runtime.
	g.Expect(conf).To(ContainSubstring("[database]"))
	g.Expect(conf).To(ContainSubstring("connection = " + dbConnectionPlaceholder))
	// [keystone_authtoken]: identity + region + memcached, and NO password. The
	// service password reaches the pod through OS_KEYSTONE_AUTHTOKEN__PASSWORD
	// only; a file value would leak it into a namespace-readable ConfigMap. The
	// auth_type = password line is the middleware's plugin name, not a
	// credential, so the assertion anchors on the key.
	g.Expect(conf).To(ContainSubstring("[keystone_authtoken]"))
	g.Expect(conf).To(ContainSubstring("auth_url = http://keystone.openstack.svc:5000"))
	g.Expect(conf).To(ContainSubstring("www_authenticate_uri = http://keystone.openstack.svc:5000"))
	g.Expect(conf).To(ContainSubstring("username = neutron"))
	g.Expect(conf).To(ContainSubstring("region_name = RegionOne"))
	g.Expect(conf).To(ContainSubstring("memcached_servers = mc:11211"))
	g.Expect(conf).NotTo(ContainSubstring("password ="))
	// The three quorum options, and no transport_url: the URL arrives through
	// the OS_DEFAULT__TRANSPORT_URL env override, so the broker password stays
	// out of the ConfigMap.
	g.Expect(conf).To(ContainSubstring("[oslo_messaging_rabbit]"))
	g.Expect(conf).To(ContainSubstring("rabbit_quorum_queue = true"))
	g.Expect(conf).To(ContainSubstring("rabbit_transient_quorum_queue = true"))
	g.Expect(conf).To(ContainSubstring("use_queue_manager = true"))
	g.Expect(conf).NotTo(ContainSubstring("transport_url"))
	// No TLS block on the fixture, so no client trust is configured.
	g.Expect(conf).NotTo(ContainSubstring("ssl = true"))

	ml2 := cm.Data[ml2ConfDataKey]
	g.Expect(ml2).To(ContainSubstring("mechanism_drivers = ovn"))
	g.Expect(ml2).To(ContainSubstring("type_drivers = geneve,flat"))
	g.Expect(ml2).To(ContainSubstring("tenant_network_types = geneve"))
	g.Expect(ml2).To(ContainSubstring("extension_drivers = port_security,dns_domain_ports,tag_ports_during_bulk_creation"))
	g.Expect(ml2).To(ContainSubstring("vni_ranges = 1:65536"))
	g.Expect(ml2).To(ContainSubstring("max_header_size = 38"))
	g.Expect(ml2).To(ContainSubstring("flat_networks = *"))
	g.Expect(ml2).To(ContainSubstring("enable_security_group = true"))
	// The two connections are the addresses the endpoint step resolved, and the
	// six file keys point at the mirrored client identity.
	g.Expect(ml2).To(ContainSubstring("ovn_nb_connection = " + testNorthboundAddress))
	g.Expect(ml2).To(ContainSubstring("ovn_sb_connection = " + testSouthboundAddress))
	for _, line := range []string{
		"ovn_nb_private_key = " + ovnTLSMountPath + "/tls.key",
		"ovn_nb_certificate = " + ovnTLSMountPath + "/tls.crt",
		"ovn_nb_ca_cert = " + ovnTLSMountPath + "/ca.crt",
		"ovn_sb_private_key = " + ovnTLSMountPath + "/tls.key",
		"ovn_sb_certificate = " + ovnTLSMountPath + "/tls.crt",
		"ovn_sb_ca_cert = " + ovnTLSMountPath + "/ca.crt",
	} {
		g.Expect(ml2).To(ContainSubstring(line))
	}
	g.Expect(ml2).To(ContainSubstring("ovn_l3_scheduler = leastloaded"))
	g.Expect(ml2).To(ContainSubstring("ovn_metadata_enabled = true"))
}

// TestReconcileConfig_ML2SectionsRouteToTheirFile pins the split: every section
// ml2_conf.ini carries is an ml2Sections member, and neutron.conf carries none
// of them. The twelve names are the routing table, not a rendered set: a member
// with no key renders nowhere, which is why the defaults produce five of them.
func TestReconcileConfig_ML2SectionsRouteToTheirFile(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	r, name := renderConfig(t, neutron)
	cm := renderedConfigMap(t, r, name)

	ml2 := iniSections(cm.Data[ml2ConfDataKey])
	g.Expect(ml2).To(ConsistOf("ml2", "ml2_type_flat", "ml2_type_geneve", "ovn", "securitygroup"))
	for _, section := range ml2 {
		g.Expect(ml2Sections).To(HaveKey(section))
	}
	for _, section := range iniSections(cm.Data[neutronConfDataKey]) {
		g.Expect(ml2Sections).NotTo(HaveKey(section),
			"a plugin section must not be rendered into neutron.conf")
	}
	// The remaining seven names carry no operator default and are routed all the
	// same, which is what the extraConfig case below proves.
	g.Expect(ml2Sections).To(HaveLen(12))
}

// TestReconcileConfig_ExtraConfigRoutesByItsSection covers the escape hatch on
// both sides of the split: a plugin option lands in ml2_conf.ini, a
// neutron-server option in neutron.conf, and neither leaks into the other file.
func TestReconcileConfig_ExtraConfigRoutesByItsSection(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	neutron.Spec.ExtraConfig = map[string]map[string]string{
		"ml2_type_vlan": {"network_vlan_ranges": "physnet1:100:200"},
		"quotas":        {"quota_network": "50"},
	}
	r, name := renderConfig(t, neutron)
	cm := renderedConfigMap(t, r, name)

	ml2 := cm.Data[ml2ConfDataKey]
	conf := cm.Data[neutronConfDataKey]
	g.Expect(ml2).To(ContainSubstring("[ml2_type_vlan]"))
	g.Expect(ml2).To(ContainSubstring("network_vlan_ranges = physnet1:100:200"))
	g.Expect(conf).NotTo(ContainSubstring("network_vlan_ranges"))
	g.Expect(conf).To(ContainSubstring("[quotas]"))
	g.Expect(conf).To(ContainSubstring("quota_network = 50"))
	g.Expect(ml2).NotTo(ContainSubstring("quota_network"))
}

// TestReconcileConfig_NilAndEmptyExtraConfigRenderIdentically pins the
// nil-versus-empty contract: an empty spec.extraConfig map takes the merge path
// while nil skips it, and both must produce the same bytes — otherwise adding
// and removing the last override would rotate the ConfigMap and roll the pods
// for a spec that renders the same files.
func TestReconcileConfig_NilAndEmptyExtraConfigRenderIdentically(t *testing.T) {
	g := NewGomegaWithT(t)

	nilCfg := neutronForConfig()
	nilCfg.Spec.ExtraConfig = nil
	rNil, nilName := renderConfig(t, nilCfg)

	emptyCfg := neutronForConfig()
	emptyCfg.Spec.ExtraConfig = map[string]map[string]string{}
	rEmpty, emptyName := renderConfig(t, emptyCfg)

	g.Expect(emptyName).To(Equal(nilName), "an empty extraConfig must not rotate the ConfigMap")
	g.Expect(renderedConfigMap(t, rEmpty, emptyName).Data).
		To(Equal(renderedConfigMap(t, rNil, nilName).Data))
}

// TestReconcileConfig_JSONLoggingShipsLoggingConf covers the fourth data key:
// format=json points oslo.log at a fileConfig the same ConfigMap carries, and
// the per-logger levels render into the oslo.log CSV.
func TestReconcileConfig_JSONLoggingShipsLoggingConf(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	neutron.Spec.Logging = &neutronv1alpha1.LoggingSpec{
		Format:          "json",
		Level:           "DEBUG",
		Debug:           ptr.To(true),
		PerLoggerLevels: map[string]string{"sqlalchemy.engine": "WARNING", "neutron": "DEBUG"},
	}
	r, name := renderConfig(t, neutron)
	cm := renderedConfigMap(t, r, name)

	g.Expect(cm.Data).To(HaveLen(4))
	g.Expect(cm.Data).To(HaveKey(loggingConfDataKey))
	g.Expect(cm.Data[loggingConfDataKey]).To(ContainSubstring("class = oslo_log.formatters.JSONFormatter"))
	g.Expect(cm.Data[loggingConfDataKey]).To(ContainSubstring("level = DEBUG"))

	conf := cm.Data[neutronConfDataKey]
	g.Expect(conf).To(ContainSubstring("log_config_append = " + loggingConfFilePath))
	g.Expect(conf).To(ContainSubstring("debug = true"))
	// Sorted keys: the value feeds the ConfigMap content hash, so map iteration
	// order must not reach it.
	g.Expect(conf).To(ContainSubstring("default_log_levels = neutron=DEBUG,sqlalchemy.engine=WARNING"))
}

// TestReconcileConfig_MessagingTLSRendersTheClientTrust covers the TLS block:
// its presence alone enables the client trust, pointing oslo.messaging at the CA
// bundle the deployment step mounts.
func TestReconcileConfig_MessagingTLSRendersTheClientTrust(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	neutron.Spec.Messaging.TLS = &commonv1.MessagingTLSSpec{
		CABundleSecretRef: commonv1.SecretRefSpec{Name: "rabbitmq-ca", Key: "ca.crt"},
	}
	r, name := renderConfig(t, neutron)

	conf := renderedConfigMap(t, r, name).Data[neutronConfDataKey]
	g.Expect(conf).To(ContainSubstring("ssl = true"))
	g.Expect(conf).To(ContainSubstring("ssl_ca_file = " + rabbitmqCAFilePath))
	g.Expect(rabbitmqCAFilePath).To(Equal("/etc/rabbitmq-ca/ca.crt"))
}

// TestReconcileConfig_OwnedKeyOverrideReported verifies the report-only
// contract: overriding an operator-owned key in spec.extraConfig sets
// ExtraConfigHealthy=False, emits a Warning event, AND still honours the
// override in the rendered file (the guard reports, it does not reject).
func TestReconcileConfig_OwnedKeyOverrideReported(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	neutron.Spec.ExtraConfig = map[string]map[string]string{
		"ml2": {"mechanism_drivers": "ovn,sriovnicswitch"},
	}
	r, name := renderConfig(t, neutron)

	cond := meta.FindStatusCondition(neutron.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(config.ConditionReasonOwnedKeysOverridden))
	g.Expect(cond.Message).To(ContainSubstring("[ml2] mechanism_drivers"))

	events := collectEvents(r.Recorder.(*record.FakeRecorder))
	g.Expect(events).To(ContainElement(And(
		ContainSubstring("Warning"),
		ContainSubstring(config.EventReasonExtraConfigOwnedKeyOverride),
		ContainSubstring("[ml2] mechanism_drivers"),
	)))

	// Report-only: the override is honoured in the rendered file.
	ml2 := renderedConfigMap(t, r, name).Data[ml2ConfDataKey]
	g.Expect(ml2).To(ContainSubstring("mechanism_drivers = ovn,sriovnicswitch"))
}

// TestReconcileConfig_ExtraConfigHealthyTrueOnUnownedKey verifies that a CR
// whose spec.extraConfig overrides no operator-owned key sets
// ExtraConfigHealthy=True and emits no event.
func TestReconcileConfig_ExtraConfigHealthyTrueOnUnownedKey(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	neutron.Spec.ExtraConfig = map[string]map[string]string{
		"quotas": {"quota_port": "100"},
	}
	r, name := renderConfig(t, neutron)

	cond := meta.FindStatusCondition(neutron.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(cond.Reason).To(Equal(config.ConditionReasonNoOwnedKeysOverridden))
	g.Expect(collectEvents(r.Recorder.(*record.FakeRecorder))).To(BeEmpty())
	g.Expect(renderedConfigMap(t, r, name).Data[neutronConfDataKey]).To(ContainSubstring("quota_port = 100"))
}

// TestReconcileConfig_UserConnectionParametersRenderIntoTheFile pins the opt-out
// of the API container's socket-timeout override: neither file carries
// connection_parameters by default, and a user value is merged under [database]
// of neutron.conf as a free option (the key is not operator-owned), which is
// what drops the env variable.
func TestReconcileConfig_UserConnectionParametersRenderIntoTheFile(t *testing.T) {
	t.Run("the default renders no connection_parameters", func(t *testing.T) {
		g := NewGomegaWithT(t)
		r, name := renderConfig(t, neutronForConfig())

		for key, rendered := range renderedConfigMap(t, r, name).Data {
			g.Expect(rendered).NotTo(ContainSubstring("connection_parameters"), key)
		}
	})

	t.Run("a user value lands under [database]", func(t *testing.T) {
		g := NewGomegaWithT(t)
		neutron := neutronForConfig()
		neutron.Spec.ExtraConfig = map[string]map[string]string{
			"database": {"connection_parameters": "read_timeout=60&write_timeout=60"},
		}
		r, name := renderConfig(t, neutron)

		// Every line between the [database] header and the option is a key of
		// that section: no other section header starts in between.
		g.Expect(renderedConfigMap(t, r, name).Data[neutronConfDataKey]).To(MatchRegexp(
			`(?m)^\[database\]$(?:\n[^\[\n].*|\n)*\nconnection_parameters = read_timeout=60&write_timeout=60$`))
		cond := meta.FindStatusCondition(neutron.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal(config.ConditionReasonNoOwnedKeysOverridden))
	})
}

// TestReconcileConfig_SpecChangeRotatesConfigMap verifies the content-hashed
// name reaches the running pods: a changed OVN address must produce a new
// ConfigMap name for the deployment step to roll.
func TestReconcileConfig_SpecChangeRotatesConfigMap(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	r, before := renderConfig(t, neutron)

	moved := resolvedForConfig()
	moved.nbAddress = "ssl:10.96.0.99:6641"
	_, after, err := r.reconcileConfig(context.Background(), r.Client, neutron, moved)
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(after).NotTo(Equal(before), "a moved endpoint must rotate the content-hashed ConfigMap")
	g.Expect(renderedConfigMap(t, r, after).Data[ml2ConfDataKey]).
		To(ContainSubstring("ovn_nb_connection = ssl:10.96.0.99:6641"))
}

// staleNeutronConfigMaps returns count config revisions the shared fixture
// rendered earlier, oldest first, each an hour older than the next.
func staleNeutronConfigMaps(neutron *neutronv1alpha1.Neutron, count int) []client.Object {
	stale := make([]client.Object, 0, count)
	for i := range count {
		stale = append(stale, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:              fmt.Sprintf("%s-config-stale%d", neutron.Name, i),
				Namespace:         testNamespace,
				CreationTimestamp: metav1.NewTime(time.Now().Add(time.Duration(i-count) * time.Hour)),
				Labels:            map[string]string{config.ConfigBaseLabelKey: neutron.Name + "-config"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: neutronv1alpha1.GroupVersion.String(),
					Kind:       "Neutron",
					Name:       neutron.Name,
					UID:        neutron.UID,
					Controller: ptr.To(true),
				}},
			},
		})
	}
	return stale
}

// neutronConfigHistory lists the names of the config revisions of the shared
// fixture.
func neutronConfigHistory(t *testing.T, c client.Client, neutron *neutronv1alpha1.Neutron) []string {
	t.Helper()
	var configMaps corev1.ConfigMapList
	if err := c.List(context.Background(), &configMaps, client.InNamespace(testNamespace),
		client.MatchingLabels{config.ConfigBaseLabelKey: neutron.Name + "-config"}); err != nil {
		t.Fatalf("listing config ConfigMaps: %v", err)
	}
	names := make([]string, 0, len(configMaps.Items))
	for i := range configMaps.Items {
		names = append(names, configMaps.Items[i].Name)
	}
	return names
}

// jobMounting returns a Job whose pod template mounts configMapName, the way a
// db-sync Job or a run of the ovn-db-sync CronJob mounts the revision it
// started on.
func jobMounting(name, configMapName string) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{{Name: configVolumeName, VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: configMapName},
				},
			}}},
		}}},
	}
}

// TestReconcileConfig_RenderingKeepsTheHistory pins that the config step only
// adds a revision: the pods of a rollout the new revision starts still mount the
// old ones, so the history is left to pruneConfigHistory.
func TestReconcileConfig_RenderingKeepsTheHistory(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()

	r, current := renderConfig(t, neutron, staleNeutronConfigMaps(neutron, 5)...)

	g.Expect(neutronConfigHistory(t, r.Client, neutron)).To(HaveLen(6))
	g.Expect(neutronConfigHistory(t, r.Client, neutron)).To(ContainElement(current))
}

// TestPruneConfigHistory_RetainsTheRollbackDepthAndJobMounts pins the rollback
// depth, three historical revisions beside the current one, and the pin of a
// revision a Job still mounts, however old it is.
func TestPruneConfigHistory_RetainsTheRollbackDepthAndJobMounts(t *testing.T) {
	g := NewGomegaWithT(t)
	ctx := context.Background()
	neutron := neutronForConfig()
	stale := staleNeutronConfigMaps(neutron, 5)
	oldest := stale[0].GetName()
	r, current := renderConfig(t, neutron, append(stale, jobMounting(neutron.Name+"-db-sync", oldest))...)

	g.Expect(r.pruneConfigHistory(ctx, r.Client, neutron, current)).To(Succeed())

	g.Expect(neutronConfigHistory(t, r.Client, neutron)).To(ConsistOf(current, oldest,
		stale[2].GetName(), stale[3].GetName(), stale[4].GetName()),
		"the current revision, the %d newest historical ones, and the one a Job mounts", defaultConfigMapRetainCount)
}

// TestPruneConfigHistory_UnreadableJobsKeepTheHistory pins the failure mode of
// the Job pin: a revision is deleted only once the Jobs were read, so a failed
// List deletes nothing and is reported.
func TestPruneConfigHistory_UnreadableJobsKeepTheHistory(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	boom := errors.New("jobs are forbidden")
	c := neutronFakeClientBuilder(append([]client.Object{neutron}, staleNeutronConfigMaps(neutron, 5)...)...).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, isJobs := list.(*batchv1.JobList); isJobs {
					return boom
				}
				return cl.List(ctx, list, opts...)
			},
		}).
		Build()
	r := &NeutronReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}
	_, current, err := r.reconcileConfig(context.Background(), r.Client, neutron, resolvedForConfig())
	g.Expect(err).NotTo(HaveOccurred())

	err = r.pruneConfigHistory(context.Background(), r.Client, neutron, current)

	g.Expect(err).To(MatchError(boom))
	g.Expect(neutronConfigHistory(t, r.Client, neutron)).To(HaveLen(6))
}

// TestReconcileConfig_ApplyFailureMarksSecretsReady covers the write path: a
// ConfigMap Create the API server refuses must surface as SecretsReady=False
// with reason ConfigError, so the aggregate Ready cannot stay stale-True at the
// new generation, and the client error must stay unwrappable.
func TestReconcileConfig_ApplyFailureMarksSecretsReady(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()

	boom := errors.New("admission webhook rejected the ConfigMap")
	c := neutronFakeClientBuilder(neutron).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, isConfigMap := obj.(*corev1.ConfigMap); isConfigMap {
					return boom
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &NeutronReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

	res, name, err := r.reconcileConfig(context.Background(), r.Client, neutron, resolvedForConfig())

	g.Expect(err).To(MatchError(boom))
	g.Expect(err).To(MatchError(ContainSubstring("creating config ConfigMap:")))
	g.Expect(res.IsZero()).To(BeTrue())
	g.Expect(name).To(BeEmpty())

	cond := neutronCondition(neutron, "SecretsReady")
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
	g.Expect(cond.Message).To(ContainSubstring(boom.Error()))
}

// TestOperatorDefaults_RegistryDriftGuard is the completeness check tying
// operatorDefaults to neutronv1alpha1.OwnedConfigKeys: every key the operator
// renders must be registered (forward) and every registered key must be
// rendered (reverse), so the registry and the renderer cannot drift apart.
func TestOperatorDefaults_RegistryDriftGuard(t *testing.T) {
	neutron := neutronForConfig()
	// neutronForConfig already sets Region (emits region_name) and validNeutron
	// sets Cache.Servers (emits memcached_servers). Add the broker TLS block so
	// [oslo_messaging_rabbit] ssl and ssl_ca_file render, json logging with
	// per-logger levels so log_config_append and default_log_levels render too,
	// spec.nova so every [nova] key the registry carries is rendered, both
	// spec.mtu fields so global_physnet_mtu and path_mtu render, and spec.bgp so
	// the [bgp] section renders.
	neutron.Spec.Nova = novaNotifierSpec()
	neutron.Spec.Messaging.TLS = &commonv1.MessagingTLSSpec{
		CABundleSecretRef: commonv1.SecretRefSpec{Name: "rabbitmq-ca", Key: "ca.crt"},
	}
	neutron.Spec.Logging = &neutronv1alpha1.LoggingSpec{
		Format:          "json",
		Debug:           ptr.To(true),
		PerLoggerLevels: map[string]string{"neutron": "DEBUG"},
	}
	neutron.Spec.MTU = &neutronv1alpha1.NeutronMTUSpec{PhysicalNetwork: ptr.To[int32](9000), NodeNetwork: ptr.To[int32](1500)}
	neutron.Spec.BGP = &neutronv1alpha1.NeutronBGPSpec{}

	defaults := operatorDefaults(neutron, resolvedForConfig(), cache.ResolveServers(&neutron.Spec.Cache, nil))

	registered := make(map[[2]string]struct{}, len(neutronv1alpha1.OwnedConfigKeys))
	for _, o := range neutronv1alpha1.OwnedConfigKeys {
		registered[[2]string{o.Section, o.Key}] = struct{}{}
	}

	// Forward check: every rendered (section, key) is registered — no exceptions.
	for section, kvs := range defaults {
		for key := range kvs {
			if _, ok := registered[[2]string{section, key}]; ok {
				continue
			}
			t.Errorf("operatorDefaults renders unregistered key [%s] %s: add it to "+
				"neutronv1alpha1.OwnedConfigKeys", section, key)
		}
	}

	// Reverse check: every registered key is rendered by operatorDefaults or on
	// the extras list. All three extras are credential material the renderer
	// never emits — [DEFAULT] transport_url, [keystone_authtoken] password and
	// [nova] password arrive through their env overrides — and all three are
	// registered because a user putting them in spec.extraConfig would copy the
	// credential into the rendered config.
	reverseExtras := map[[2]string]struct{}{
		{"DEFAULT", "transport_url"}:       {},
		{"keystone_authtoken", "password"}: {},
		{"nova", "password"}:               {},
	}
	for _, o := range neutronv1alpha1.OwnedConfigKeys {
		if _, ok := defaults[o.Section][o.Key]; ok {
			continue
		}
		if _, ok := reverseExtras[[2]string{o.Section, o.Key}]; ok {
			continue
		}
		t.Errorf("registry key [%s] %s is not rendered by operatorDefaults: remove it "+
			"from neutronv1alpha1.OwnedConfigKeys or extend the drift-guard extras list", o.Section, o.Key)
	}
}

// TestOperatorDefaults_UndefaultedIdentitiesRenderTheWebhookDefaults pins that a
// CR stored without the webhook's defaults renders the identities an admitted
// one carries, instead of empty user fields in [keystone_authtoken] and [nova],
// and reads its passwords from the default Secret key.
func TestOperatorDefaults_UndefaultedIdentitiesRenderTheWebhookDefaults(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	neutron.Spec.ServiceUser = neutronv1alpha1.ServiceUserSpec{
		SecretRef: commonv1.SecretRefSpec{Name: "neutron-service-user"},
	}
	neutron.Spec.Nova = &neutronv1alpha1.NovaSpec{ServiceUser: neutronv1alpha1.NovaNotifierUserSpec{
		SecretRef: commonv1.SecretRefSpec{Name: testNovaNotifierSecretName},
	}}

	defaults := operatorDefaults(neutron, resolvedForConfig(), "mc:11211")

	for section, username := range map[string]string{"keystone_authtoken": "neutron", "nova": "neutron-nova"} {
		g.Expect(defaults[section]).To(And(
			HaveKeyWithValue("username", username),
			HaveKeyWithValue("project_name", "service"),
			HaveKeyWithValue("user_domain_name", "Default"),
			HaveKeyWithValue("project_domain_name", "Default"),
		), "[%s]", section)
	}
	g.Expect(effectiveServiceUserKey(neutron)).To(Equal("password"))
	g.Expect(effectiveNovaNotifierKey(neutron)).To(Equal("password"))
}

// TestOperatorDefaults_NovaBlockNilRendersFlagsFalse covers the CR that names no
// Nova: both notification flags render false and [nova] stays empty. The flags
// are what a Neutron without a compute service needs — a port announcing itself
// to nothing leaves the instance waiting for a vif-plugged event that never
// arrives — and the empty section is still emitted so the file shape does not
// change when a Nova arrives.
func TestOperatorDefaults_NovaBlockNilRendersFlagsFalse(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	g.Expect(neutron.Spec.Nova).To(BeNil(), "the fixture must carry no spec.nova")

	defaults := operatorDefaults(neutron, resolvedForConfig(), cache.ResolveServers(&neutron.Spec.Cache, nil))

	g.Expect(defaults["DEFAULT"]).To(HaveKeyWithValue("notify_nova_on_port_status_changes", "false"))
	g.Expect(defaults["DEFAULT"]).To(HaveKeyWithValue("notify_nova_on_port_data_changes", "false"))
	g.Expect(defaults).To(HaveKey("nova"))
	g.Expect(defaults["nova"]).To(BeEmpty())
}

// TestOperatorDefaults_NovaBlockOmitsRegionWhenEmpty covers the block that names
// no region: keystoneauth.ClientSection omits region_name rather than writing an
// empty override, so the notifier falls back to the catalog's default region.
// The rest of the section is rendered either way, and the password never is.
func TestOperatorDefaults_NovaBlockOmitsRegionWhenEmpty(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	neutron.Spec.Nova = novaNotifierSpec()
	neutron.Spec.Nova.Region = ""

	defaults := operatorDefaults(neutron, resolvedForConfig(), cache.ResolveServers(&neutron.Spec.Cache, nil))

	g.Expect(defaults["nova"]).NotTo(HaveKey("region_name"))
	g.Expect(defaults["nova"]).NotTo(HaveKey("password"))
	g.Expect(defaults["nova"]).To(HaveKeyWithValue("auth_type", "password"))
	g.Expect(defaults["nova"]).To(HaveKeyWithValue("auth_url", neutron.Spec.KeystoneEndpoint))
	g.Expect(defaults["nova"]).To(HaveKeyWithValue("username", "neutron-nova"))
	g.Expect(defaults["nova"]).To(HaveKeyWithValue("endpoint_type", "internal"))
	g.Expect(defaults["nova"]).To(HaveKeyWithValue("timeout", "60"))
	g.Expect(defaults["DEFAULT"]).To(HaveKeyWithValue("notify_nova_on_port_status_changes", "true"))
	g.Expect(defaults["DEFAULT"]).To(HaveKeyWithValue("notify_nova_on_port_data_changes", "true"))
}

// TestReconcileConfig_CacheServers covers the server list neutron.conf renders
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
	managed := func() *neutronv1alpha1.Neutron {
		neutron := neutronForConfig()
		neutron.Spec.Cache = commonv1.CacheSpec{
			Backend: "dogpile.cache.pymemcache", ClusterRef: &corev1.LocalObjectReference{Name: "memcached"},
		}
		return neutron
	}

	tests := []struct {
		name     string
		neutron  *neutronv1alpha1.Neutron
		objs     []client.Object
		want     string
		wantGets int32
	}{
		{
			name:     "managed with a server list renders the sorted entries",
			neutron:  managed(),
			objs:     []client.Object{testutil.MemcachedWithServerList(testNamespace, "memcached", entries[2], entries[1], entries[0])},
			want:     strings.Join(entries, ","),
			wantGets: 1,
		},
		{
			name:     "managed without a Memcached renders the Service name",
			neutron:  managed(),
			want:     "memcached:11211",
			wantGets: 1,
		},
		{
			name:     "brownfield renders servers without a Memcached read",
			neutron:  neutronForConfig(),
			objs:     []client.Object{testutil.MemcachedWithServerList(testNamespace, "memcached", entries...)},
			want:     "mc:11211",
			wantGets: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			var gets atomic.Int32
			c := neutronFakeClientBuilder(append(tc.objs, tc.neutron)...).
				WithInterceptorFuncs(testutil.MemcachedGetInterceptor(&gets, nil)).Build()
			r := &NeutronReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(50)}

			_, name, err := r.reconcileConfig(context.Background(), r.Client, tc.neutron, resolvedForConfig())
			g.Expect(err).NotTo(HaveOccurred())

			conf := renderedConfigMap(t, r, name).Data[neutronConfDataKey]
			g.Expect(conf).To(MatchRegexp(`(?m)^memcached_servers = %s$`, regexp.QuoteMeta(tc.want)))
			g.Expect(gets.Load()).To(Equal(tc.wantGets))
		})
	}

	t.Run("a failed Memcached read writes no ConfigMap", func(t *testing.T) {
		g := NewGomegaWithT(t)
		var gets atomic.Int32
		neutron := managed()
		c := neutronFakeClientBuilder(neutron).
			WithInterceptorFuncs(testutil.MemcachedGetInterceptor(&gets, context.DeadlineExceeded)).Build()
		r := &NeutronReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(50)}

		_, name, err := r.reconcileConfig(context.Background(), r.Client, neutron, resolvedForConfig())
		g.Expect(err).To(MatchError(context.DeadlineExceeded))
		g.Expect(err).To(MatchError(ContainSubstring("resolving cache servers")))
		g.Expect(name).To(BeEmpty())

		var cms corev1.ConfigMapList
		g.Expect(r.List(context.Background(), &cms, client.InNamespace(testNamespace))).To(Succeed())
		g.Expect(cms.Items).To(BeEmpty())
		cond := neutronCondition(neutron, "SecretsReady")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(conditionReasonConfigError))
	})
}

// TestReconcileConfig_MTURendersOnlySetFields pins the spec.mtu routing:
// physicalNetwork renders [DEFAULT] global_physnet_mtu into neutron.conf,
// nodeNetwork renders [ml2] path_mtu into ml2_conf.ini, and a field left unset
// renders no key at all, so neutron keeps its own default for it.
func TestReconcileConfig_MTURendersOnlySetFields(t *testing.T) {
	tests := []struct {
		name          string
		mtu           *neutronv1alpha1.NeutronMTUSpec
		wantNeutron   string
		wantML2       string
		absentNeutron bool
		absentML2     bool
	}{
		{
			name:        "both fields",
			mtu:         &neutronv1alpha1.NeutronMTUSpec{PhysicalNetwork: ptr.To[int32](9000), NodeNetwork: ptr.To[int32](1500)},
			wantNeutron: "global_physnet_mtu = 9000\n",
			wantML2:     "path_mtu = 1500\n",
		},
		{
			name:        "physical network only",
			mtu:         &neutronv1alpha1.NeutronMTUSpec{PhysicalNetwork: ptr.To[int32](1460)},
			wantNeutron: "global_physnet_mtu = 1460\n",
			absentML2:   true,
		},
		{
			name:          "node network only",
			mtu:           &neutronv1alpha1.NeutronMTUSpec{NodeNetwork: ptr.To[int32](1500)},
			wantML2:       "path_mtu = 1500\n",
			absentNeutron: true,
		},
		{name: "empty block", mtu: &neutronv1alpha1.NeutronMTUSpec{}, absentNeutron: true, absentML2: true},
		{name: "no block", absentNeutron: true, absentML2: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			neutron := neutronForConfig()
			neutron.Spec.MTU = tt.mtu
			r, name := renderConfig(t, neutron)
			data := renderedConfigMap(t, r, name).Data

			if tt.wantNeutron != "" {
				g.Expect(data[neutronConfDataKey]).To(ContainSubstring(tt.wantNeutron))
			}
			if tt.wantML2 != "" {
				g.Expect(data[ml2ConfDataKey]).To(ContainSubstring(tt.wantML2))
			}
			// Neither key lands in the other file.
			g.Expect(data[ml2ConfDataKey]).NotTo(ContainSubstring("global_physnet_mtu"))
			g.Expect(data[neutronConfDataKey]).NotTo(ContainSubstring("path_mtu"))
			if tt.absentNeutron {
				g.Expect(data[neutronConfDataKey]).NotTo(ContainSubstring("global_physnet_mtu"))
			}
			if tt.absentML2 {
				g.Expect(data[ml2ConfDataKey]).NotTo(ContainSubstring("path_mtu"))
			}
		})
	}
}

// TestReconcileConfig_MTUExtraConfigReportedAndHonoured covers the two MTU
// keys as Reported owned keys: setting either through spec.extraConfig sets
// ExtraConfigHealthy=False with OwnedKeysOverridden, and the extraConfig value
// still wins in the rendered file, over a spec.mtu value too.
func TestReconcileConfig_MTUExtraConfigReportedAndHonoured(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	neutron.Spec.MTU = &neutronv1alpha1.NeutronMTUSpec{PhysicalNetwork: ptr.To[int32](9000)}
	neutron.Spec.ExtraConfig = map[string]map[string]string{
		"DEFAULT": {"global_physnet_mtu": "1460"},
		"ml2":     {"path_mtu": "1400"},
	}
	r, name := renderConfig(t, neutron)

	cond := meta.FindStatusCondition(neutron.Status.Conditions, config.ConditionTypeExtraConfigHealthy)
	g.Expect(cond).NotTo(BeNil())
	g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(cond.Reason).To(Equal(config.ConditionReasonOwnedKeysOverridden))
	g.Expect(cond.Message).To(ContainSubstring("[DEFAULT] global_physnet_mtu"))
	g.Expect(cond.Message).To(ContainSubstring("[ml2] path_mtu"))

	data := renderedConfigMap(t, r, name).Data
	g.Expect(data[neutronConfDataKey]).To(ContainSubstring("global_physnet_mtu = 1460\n"))
	g.Expect(data[ml2ConfDataKey]).To(ContainSubstring("path_mtu = 1400\n"))
}

// TestReconcileConfig_BGPRendersThePluginAndVRFIDs pins the spec.bgp render:
// the block appends ovn-bgp to service_plugins and renders a [bgp] section
// into neutron.conf with both VRF ids, the defaults 42 and 10 for an id the
// block leaves unset; without the block the list is the OVN router alone and
// no [bgp] section exists.
func TestReconcileConfig_BGPRendersThePluginAndVRFIDs(t *testing.T) {
	tests := []struct {
		name           string
		bgp            *neutronv1alpha1.NeutronBGPSpec
		wantPlugins    string
		wantBGPSection string
	}{
		{
			name:        "no block",
			wantPlugins: "service_plugins = ovn-router\n",
		},
		{
			name:           "empty block takes the defaults",
			bgp:            &neutronv1alpha1.NeutronBGPSpec{},
			wantPlugins:    "service_plugins = ovn-router,ovn-bgp\n",
			wantBGPSection: "[bgp]\nchassis_router_vrf_id = 10\nmain_router_vrf_id = 42\n",
		},
		{
			name: "explicit ids",
			bgp: &neutronv1alpha1.NeutronBGPSpec{
				MainRouterVRFID:    ptr.To[int64](4294967295),
				ChassisRouterVRFID: ptr.To[int64](1),
			},
			wantPlugins:    "service_plugins = ovn-router,ovn-bgp\n",
			wantBGPSection: "[bgp]\nchassis_router_vrf_id = 1\nmain_router_vrf_id = 4294967295\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			neutron := neutronForConfig()
			neutron.Spec.BGP = tt.bgp
			r, name := renderConfig(t, neutron)
			data := renderedConfigMap(t, r, name).Data

			g.Expect(data[neutronConfDataKey]).To(ContainSubstring(tt.wantPlugins))
			g.Expect(iniSections(data[ml2ConfDataKey])).NotTo(ContainElement("bgp"))
			if tt.wantBGPSection == "" {
				g.Expect(iniSections(data[neutronConfDataKey])).NotTo(ContainElement("bgp"))
				g.Expect(neutron.Status.BGPTopologyPresent).To(BeFalse())
				return
			}
			g.Expect(data[neutronConfDataKey]).To(ContainSubstring(tt.wantBGPSection))
			g.Expect(neutron.Status.BGPTopologyPresent).To(BeTrue())
		})
	}
}

// TestReconcileConfig_BGPTopologyPresentFollowsTheRenderedPlugin covers the
// flag: it follows the merged service_plugins list rather than spec.bgp, so an
// extraConfig override that adds the plugin sets it and one that drops it
// leaves it unset, and the config step never clears it once set.
func TestReconcileConfig_BGPTopologyPresentFollowsTheRenderedPlugin(t *testing.T) {
	tests := []struct {
		name        string
		bgp         *neutronv1alpha1.NeutronBGPSpec
		extraConfig map[string]map[string]string
		flagBefore  bool
		wantFlag    bool
	}{
		{name: "plugin added through extraConfig", extraConfig: map[string]map[string]string{
			"DEFAULT": {"service_plugins": "ovn-router, ovn-bgp"},
		}, wantFlag: true},
		{name: "plugin dropped through extraConfig", bgp: &neutronv1alpha1.NeutronBGPSpec{}, extraConfig: map[string]map[string]string{
			"DEFAULT": {"service_plugins": "ovn-router"},
		}, wantFlag: false},
		{name: "a set flag survives the removal of spec.bgp", flagBefore: true, wantFlag: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			neutron := neutronForConfig()
			neutron.Spec.BGP = tt.bgp
			neutron.Spec.ExtraConfig = tt.extraConfig
			neutron.Status.BGPTopologyPresent = tt.flagBefore
			renderConfig(t, neutron)

			g.Expect(neutron.Status.BGPTopologyPresent).To(Equal(tt.wantFlag))
		})
	}
}

// TestReconcileConfig_BGPFlagUnsetWhenTheConfigMapFails covers the order of
// the flag and the write: a ConfigMap the API server refuses loads into no pod,
// so the flag stays unset.
func TestReconcileConfig_BGPFlagUnsetWhenTheConfigMapFails(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	neutron.Spec.BGP = &neutronv1alpha1.NeutronBGPSpec{}

	c := neutronFakeClientBuilder(neutron).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, isConfigMap := obj.(*corev1.ConfigMap); isConfigMap {
					return errors.New("admission webhook rejected the ConfigMap")
				}
				return cl.Create(ctx, obj, opts...)
			},
		}).
		Build()
	r := &NeutronReconciler{Client: c, Scheme: testScheme(), Recorder: record.NewFakeRecorder(10)}

	_, _, err := r.reconcileConfig(context.Background(), r.Client, neutron, resolvedForConfig())

	g.Expect(err).To(HaveOccurred())
	g.Expect(neutron.Status.BGPTopologyPresent).To(BeFalse())
}

// TestReconcileConfig_BGPVRFIDsRejectedInExtraConfig pins the [bgp] keys as
// Rejected owned keys: the webhook blocks them at admission, so the registry
// carries them with spec.bgp as the owner.
func TestReconcileConfig_BGPVRFIDsRejectedInExtraConfig(t *testing.T) {
	g := NewGomegaWithT(t)
	for _, key := range []string{"main_router_vrf_id", "chassis_router_vrf_id"} {
		var found bool
		for _, o := range neutronv1alpha1.OwnedConfigKeys {
			if o.Section == "bgp" && o.Key == key {
				found = true
				g.Expect(o.Rejected).To(BeTrue(), "[bgp] %s", key)
				g.Expect(o.OwnedBy).To(Equal("spec.bgp"), "[bgp] %s", key)
			}
		}
		g.Expect(found).To(BeTrue(), "[bgp] %s is not registered", key)
	}
}
