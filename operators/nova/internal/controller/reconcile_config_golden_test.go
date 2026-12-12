// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Byte-identity pins for the files reconcileConfig renders. The goldens below
// are the FULL documents as the renderer produces them today, so a changed key,
// a dropped default, or a section that starts rendering conditionally surfaces
// here as a diff instead of as a silent ConfigMap rotation that rolls every Nova
// workload in the fleet on an operator upgrade.
//
// novaMinimal bypasses the defaulting webhook, so its service-user fields are
// empty. The minimal golden still names the identity nova, service and Default:
// the renderer resolves it through NovaSpec.EffectiveServiceUser, the same
// defaults the webhook applies.
package controller

import (
	"strings"
	"testing"

	. "github.com/onsi/gomega"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	novav1alpha1 "github.com/c5c3/cobaltcore/operators/nova/api/v1alpha1"
)

// pinNovaConfGolden is the nova.conf rendered for the validNova fixture: both
// optional siblings on, a console proxy behind a gateway, a region, and json
// logging.
const pinNovaConfGolden = `[DEFAULT]
debug = false
log_config_append = /etc/nova/nova.conf.d/logging.ini
state_path = /var/lib/nova
use_stderr = true

[api]
local_metadata_per_cell = false

[api_database]
connection = mysql+pymysql://placeholder

[barbican]
auth_endpoint = http://keystone.openstack.svc.cluster.local:5000
barbican_endpoint_type = internal
barbican_region_name = RegionOne
send_service_user_token = true
timeout = 60

[cache]
backend = dogpile.cache.pymemcache
enabled = true
memcache_servers = memcached:11211
socket_timeout = 0.25

[cinder]
auth_type = password
auth_url = http://keystone.openstack.svc.cluster.local:5000
catalog_info = block-storage:cinder:internalURL
os_region_name = RegionOne
project_domain_name = Default
project_name = service
timeout = 60
user_domain_name = Default
username = nova

[database]
connection = mysql+pymysql://placeholder

[filter_scheduler]
build_failure_weight_multiplier = 0
shuffle_best_same_weighed_hosts = true

[glance]
region_name = RegionOne
timeout = 60
valid_interfaces = internal

[key_manager]
backend = barbican

[keystone]
timeout = 60

[keystone_authtoken]
auth_type = password
auth_url = http://keystone.openstack.svc.cluster.local:5000
http_connect_timeout = 10
memcached_servers = memcached:11211
project_domain_name = Default
project_name = service
region_name = RegionOne
user_domain_name = Default
username = nova
www_authenticate_uri = https://keystone.example.com

[neutron]
auth_type = password
auth_url = http://keystone.openstack.svc.cluster.local:5000
project_domain_name = Default
project_name = service
region_name = RegionOne
timeout = 60
user_domain_name = Default
username = nova
valid_interfaces = internal

[oslo_concurrency]
lock_path = /var/lib/nova/tmp

[oslo_messaging_notifications]
driver = noop

[oslo_messaging_rabbit]
rabbit_quorum_queue = true
rabbit_transient_quorum_queue = true
use_queue_manager = true

[placement]
auth_type = password
auth_url = http://keystone.openstack.svc.cluster.local:5000
project_domain_name = Default
project_name = service
region_name = RegionOne
timeout = 60
user_domain_name = Default
username = nova
valid_interfaces = internal

[scheduler]
discover_hosts_in_cells_interval = 300

[service_user]
auth_type = password
auth_url = http://keystone.openstack.svc.cluster.local:5000
project_domain_name = Default
project_name = service
region_name = RegionOne
send_service_user_token = true
timeout = 60
user_domain_name = Default
username = nova

[upgrade_levels]
compute = auto

[vnc]
enabled = true
novncproxy_base_url = https://console.example.com/vnc_lite.html
`

// pinNovaConfMinimalGolden is the nova.conf rendered for the novaMinimal
// fixture: no [cinder], no [key_manager] and no [barbican], no region anywhere,
// no log_config_append, and a console URL naming the cluster-local Service.
const pinNovaConfMinimalGolden = `[DEFAULT]
debug = false
state_path = /var/lib/nova
use_stderr = true

[api]
local_metadata_per_cell = false

[api_database]
connection = mysql+pymysql://placeholder

[cache]
backend = dogpile.cache.pymemcache
enabled = true
memcache_servers = memcached:11211
socket_timeout = 0.25

[database]
connection = mysql+pymysql://placeholder

[filter_scheduler]
build_failure_weight_multiplier = 0
shuffle_best_same_weighed_hosts = true

[glance]
timeout = 60
valid_interfaces = internal

[keystone]
timeout = 60

[keystone_authtoken]
auth_type = password
auth_url = http://keystone.openstack.svc.cluster.local:5000
http_connect_timeout = 10
memcached_servers = memcached:11211
project_domain_name = Default
project_name = service
user_domain_name = Default
username = nova
www_authenticate_uri = http://keystone.openstack.svc.cluster.local:5000

[neutron]
auth_type = password
auth_url = http://keystone.openstack.svc.cluster.local:5000
project_domain_name = Default
project_name = service
timeout = 60
user_domain_name = Default
username = nova
valid_interfaces = internal

[oslo_concurrency]
lock_path = /var/lib/nova/tmp

[oslo_messaging_notifications]
driver = noop

[oslo_messaging_rabbit]
rabbit_quorum_queue = true
rabbit_transient_quorum_queue = true
use_queue_manager = true

[placement]
auth_type = password
auth_url = http://keystone.openstack.svc.cluster.local:5000
project_domain_name = Default
project_name = service
timeout = 60
user_domain_name = Default
username = nova
valid_interfaces = internal

[scheduler]
discover_hosts_in_cells_interval = 300

[service_user]
auth_type = password
auth_url = http://keystone.openstack.svc.cluster.local:5000
project_domain_name = Default
project_name = service
send_service_user_token = true
timeout = 60
user_domain_name = Default
username = nova

[upgrade_levels]
compute = auto

[vnc]
enabled = true
novncproxy_base_url = http://nova-novncproxy.openstack.svc.cluster.local:6080/vnc_lite.html
`

// TestPinNovaConf_ReleasesRenderIdentically pins the rendered nova.conf of both
// fixtures at every supported release and asserts the renders are
// byte-identical. The identity is the point: a release bump must not rotate the
// ConfigMap, so upgrading a Nova never rolls its pods for a config change that
// is not there.
func TestPinNovaConf_ReleasesRenderIdentically(t *testing.T) {
	cases := map[string]struct {
		fixture func() *novav1alpha1.Nova
		golden  string
	}{
		"validNova":   {fixture: validNova, golden: pinNovaConfGolden},
		"novaMinimal": {fixture: novaMinimal, golden: pinNovaConfMinimalGolden},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rendered := map[string]string{}
			for _, openStackRelease := range []string{"2026.1", "2026.2"} {
				t.Run(openStackRelease, func(t *testing.T) {
					nova := tc.fixture()
					nova.Spec.OpenStackRelease = openStackRelease
					nova.Spec.Image.Tag = openStackRelease
					conf := renderNovaConf(t, nova)
					rendered[openStackRelease] = conf
					expectGolden(t, conf, tc.golden)
				})
			}
			for _, conf := range rendered {
				expectGolden(t, conf, rendered["2026.1"])
			}
		})
	}
}

// expectGolden compares a rendered document against its golden and reports the
// first line the two disagree on, so a changed key is readable without diffing
// two full documents by eye.
func expectGolden(t *testing.T, rendered, golden string) {
	t.Helper()

	if rendered == golden {
		return
	}
	got := strings.Split(rendered, "\n")
	want := strings.Split(golden, "\n")
	for i := range max(len(got), len(want)) {
		gotLine, wantLine := "", ""
		if i < len(got) {
			gotLine = got[i]
		}
		if i < len(want) {
			wantLine = want[i]
		}
		if gotLine != wantLine {
			t.Fatalf("the rendered document differs from the golden at line %d:\n  got:  %q\n  want: %q",
				i+1, gotLine, wantLine)
		}
	}
}

// TestPinNovaOverlays pins the four role overlays, which are assembled by string
// formatting rather than by the INI renderer and therefore have no sorting to
// fall back on. Both worker counts are covered: the webhook default and a
// hand-set one.
func TestPinNovaOverlays(t *testing.T) {
	g := NewGomegaWithT(t)

	g.Expect(metadataOverlay).To(Equal("[neutron]\nservice_metadata_proxy = true\n"))
	g.Expect(novncproxyOverlay).To(Equal(
		"[DEFAULT]\nweb = /usr/share/novnc\n\n[api_database]\nconnection =\n\n" +
			"[vnc]\nnovncproxy_host = 0.0.0.0\nnovncproxy_port = 6080\n"))

	g.Expect(schedulerOverlay(2)).To(Equal("[scheduler]\nworkers = 2\n"))
	g.Expect(schedulerOverlay(5)).To(Equal("[scheduler]\nworkers = 5\n"))
	g.Expect(conductorOverlay(2)).To(Equal("[conductor]\nworkers = 2\n"))
	g.Expect(conductorOverlay(5)).To(Equal("[conductor]\nworkers = 5\n"))
}

// TestConsoleProxyReachesNoAPIDatabase covers the two halves that have to agree.
// The shared document carries a placeholder [api_database] connection that every
// other role overrides from a Secret. The console proxy gets no such override, so
// its overlay has to blank the key: nova reads any non-empty value as a reachable
// API database and dials the host "placeholder" on every console token.
func TestConsoleProxyReachesNoAPIDatabase(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()

	g.Expect(operatorDefaults(nova, cache.ResolveServers(&nova.Spec.Cache, nil))[apiDatabaseSection]["connection"]).To(
		Equal(dbConnectionPlaceholder), "the shared document carries the placeholder")
	g.Expect(envNames(novaWorkloadEnv(validNova(), roleConsoleProxy))).NotTo(
		ContainElement("OS_API_DATABASE__CONNECTION"), "the proxy gets no override for it")
	g.Expect(novncproxyOverlay).To(ContainSubstring("[api_database]\nconnection =\n"),
		"so the overlay, which oslo.config reads after the shared document, blanks it")
}

// TestOperatorDefaults_IsAPureFunction pins that the defaults depend on the spec
// alone: the goldens above are asserted through the cluster-writing step, and
// this is the same map without one. The CR is compared against a copy taken
// before the call, because a renderer that wrote back into the spec it reads
// would make every second pass render something else.
func TestOperatorDefaults_IsAPureFunction(t *testing.T) {
	g := NewGomegaWithT(t)
	nova := validNova()
	before := nova.DeepCopy()

	cacheServers := cache.ResolveServers(&nova.Spec.Cache, nil)
	defaults := operatorDefaults(nova, cacheServers)

	g.Expect(defaults).To(HaveKey("DEFAULT"))
	g.Expect(operatorDefaults(nova, cacheServers)).To(Equal(defaults),
		"nothing in the renderer reaches the API server, so a second call over the same input repeats itself")
	g.Expect(nova).To(Equal(before), "operatorDefaults must not write back into the spec it reads")
}
