// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

// Byte-identity pins for the two files reconcileConfig renders. The goldens
// below are the FULL files as the renderer produces them today, so a changed
// key, a dropped default, or a section routed to the other file surfaces here as
// a diff instead of as a silent ConfigMap rotation that rolls every Neutron
// Deployment in the fleet on an operator upgrade.
package controller

import (
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/utils/ptr"

	"github.com/c5c3/cobaltcore/internal/common/cache"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// pinNeutronConfGolden is the neutron.conf rendered for the neutronForConfig
// fixture, which sets no spec.nova: the two notify_nova_on_port_* flags are
// false and [nova] carries no key. The section is still emitted because neutron
// reads it for the notification credentials, and an operator filling it in
// through spec.extraConfig should find the section already there.
const pinNeutronConfGolden = `[DEFAULT]
api_paste_config = /var/lib/openstack/etc/neutron/api-paste.ini
auth_strategy = keystone
core_plugin = ml2
debug = false
dhcp_agent_notification = false
dns_domain = cobaltcore.local.
notify_nova_on_port_data_changes = false
notify_nova_on_port_status_changes = false
rpc_state_report_workers = 0
rpc_workers = 0
service_plugins = ovn-router
state_path = /var/lib/neutron
use_stderr = true

[database]
connection = mysql+pymysql://placeholder

[keystone_authtoken]
auth_type = password
auth_url = http://keystone.openstack.svc:5000
http_connect_timeout = 10
memcached_servers = mc:11211
project_domain_name = Default
project_name = service
region_name = RegionOne
user_domain_name = Default
username = neutron
www_authenticate_uri = http://keystone.openstack.svc:5000

[nova]

[oslo_concurrency]
lock_path = /var/lib/neutron/lock

[oslo_messaging_notifications]
driver = noop

[oslo_messaging_rabbit]
rabbit_quorum_queue = true
rabbit_transient_quorum_queue = true
use_queue_manager = true
`

// pinML2ConfGolden is the ml2_conf.ini rendered for the same fixture. Five of
// the twelve ml2Sections appear: the operator defaults fill those, and the
// remaining seven are routing entries that render only once spec.extraConfig
// puts a key under them.
const pinML2ConfGolden = `[ml2]
extension_drivers = port_security,dns_domain_ports,tag_ports_during_bulk_creation
mechanism_drivers = ovn
tenant_network_types = geneve
type_drivers = geneve,flat

[ml2_type_flat]
flat_networks = *

[ml2_type_geneve]
max_header_size = 38
vni_ranges = 1:65536

[ovn]
ovn_l3_scheduler = leastloaded
ovn_metadata_enabled = true
ovn_nb_ca_cert = /etc/ovn/tls/ca.crt
ovn_nb_certificate = /etc/ovn/tls/tls.crt
ovn_nb_connection = ssl:10.96.0.11:6641
ovn_nb_private_key = /etc/ovn/tls/tls.key
ovn_sb_ca_cert = /etc/ovn/tls/ca.crt
ovn_sb_certificate = /etc/ovn/tls/tls.crt
ovn_sb_connection = ssl:10.96.0.21:6642
ovn_sb_private_key = /etc/ovn/tls/tls.key

[securitygroup]
enable_security_group = true
`

// TestPinNeutronConf_ReleasesRenderIdentically pins both rendered files for
// 2026.1 and 2026.2 against the goldens and asserts the renders are
// byte-identical. The identity is the point: a release bump must not rotate the
// ConfigMap, so upgrading a Neutron never rolls its pods for a config change
// that is not there. [DEFAULT] api_paste_config stays in the 2026.2 render
// although the 2026.2 option catalog no longer lists it: neutron 29.0.0 dropped
// the oslo.service.wsgi namespace from its generator config, but
// neutron.common.config.load_paste_app still reads the option through
// oslo_service.wsgi.Loader.
func TestPinNeutronConf_ReleasesRenderIdentically(t *testing.T) {
	renderFor := func(t *testing.T, release string) map[string]string {
		t.Helper()
		neutron := neutronForConfig()
		neutron.Spec.OpenStackRelease = release
		r, name := renderConfig(t, neutron)
		return renderedConfigMap(t, r, name).Data
	}

	rendered := map[string]map[string]string{}
	for _, release := range []string{"2026.1", "2026.2"} {
		t.Run(release, func(t *testing.T) {
			g := NewGomegaWithT(t)
			data := renderFor(t, release)
			rendered[release] = data
			g.Expect(data[neutronConfDataKey]).To(Equal(pinNeutronConfGolden))
			g.Expect(data[ml2ConfDataKey]).To(Equal(pinML2ConfGolden))
		})
	}

	t.Run("every release renders identically", func(t *testing.T) {
		g := NewGomegaWithT(t)
		for release, data := range rendered {
			g.Expect(data).To(Equal(rendered["2026.1"]), release)
		}
	})
}

// TestPinNeutronConf_EmptyMTURendersIdentically pins that a spec.mtu block
// without a field renders the same two files as a CR without the block, so
// adding the empty block rotates no ConfigMap.
func TestPinNeutronConf_EmptyMTURendersIdentically(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	neutron.Spec.MTU = &neutronv1alpha1.NeutronMTUSpec{}
	r, name := renderConfig(t, neutron)
	data := renderedConfigMap(t, r, name).Data

	g.Expect(data[neutronConfDataKey]).To(Equal(pinNeutronConfGolden))
	g.Expect(data[ml2ConfDataKey]).To(Equal(pinML2ConfGolden))
}

// pinNeutronConfNovaGolden is the neutron.conf rendered for the same fixture
// with spec.nova set: the two notify_nova_on_port_* flags are true and [nova]
// carries the notifier's Keystone credentials. password is absent from the
// section by construction — it reaches the processes through OS_NOVA__PASSWORD
// — so this golden is also the assertion that the credential never lands in the
// ConfigMap. Only the [DEFAULT] flags and [nova] differ from
// pinNeutronConfGolden; ml2_conf.ini is untouched by the block.
const pinNeutronConfNovaGolden = `[DEFAULT]
api_paste_config = /var/lib/openstack/etc/neutron/api-paste.ini
auth_strategy = keystone
core_plugin = ml2
debug = false
dhcp_agent_notification = false
dns_domain = cobaltcore.local.
notify_nova_on_port_data_changes = true
notify_nova_on_port_status_changes = true
rpc_state_report_workers = 0
rpc_workers = 0
service_plugins = ovn-router
state_path = /var/lib/neutron
use_stderr = true

[database]
connection = mysql+pymysql://placeholder

[keystone_authtoken]
auth_type = password
auth_url = http://keystone.openstack.svc:5000
http_connect_timeout = 10
memcached_servers = mc:11211
project_domain_name = Default
project_name = service
region_name = RegionOne
user_domain_name = Default
username = neutron
www_authenticate_uri = http://keystone.openstack.svc:5000

[nova]
auth_type = password
auth_url = http://keystone.openstack.svc:5000
endpoint_type = internal
project_domain_name = Default
project_name = service
region_name = RegionOne
timeout = 60
user_domain_name = Default
username = neutron-nova

[oslo_concurrency]
lock_path = /var/lib/neutron/lock

[oslo_messaging_notifications]
driver = noop

[oslo_messaging_rabbit]
rabbit_quorum_queue = true
rabbit_transient_quorum_queue = true
use_queue_manager = true
`

// TestPinNeutronConf_WithNovaNotifierRendersIdentically is the pin above for a
// Neutron that notifies a Nova. It asserts the same release independence: the
// [nova] credentials come from the spec alone, so no release renders an option
// name another does not.
func TestPinNeutronConf_WithNovaNotifierRendersIdentically(t *testing.T) {
	renderFor := func(t *testing.T, release string) map[string]string {
		t.Helper()
		neutron := neutronForConfig()
		neutron.Spec.OpenStackRelease = release
		neutron.Spec.Nova = novaNotifierSpec()
		r, name := renderConfig(t, neutron)
		return renderedConfigMap(t, r, name).Data
	}

	rendered := map[string]map[string]string{}
	for _, release := range []string{"2026.1", "2026.2"} {
		t.Run(release, func(t *testing.T) {
			g := NewGomegaWithT(t)
			data := renderFor(t, release)
			rendered[release] = data
			g.Expect(data[neutronConfDataKey]).To(Equal(pinNeutronConfNovaGolden))
			g.Expect(data[ml2ConfDataKey]).To(Equal(pinML2ConfGolden))
		})
	}

	t.Run("every release renders identically", func(t *testing.T) {
		g := NewGomegaWithT(t)
		for release, data := range rendered {
			g.Expect(data).To(Equal(rendered["2026.1"]), release)
		}
	})
}

// pinNeutronConfBGPGolden is the neutron.conf rendered for the same fixture on
// 2026.2 with spec.bgp left to its defaults and spec.mtu naming the lab's
// numbers: ovn-bgp joins service_plugins, [bgp] carries the two VRF ids, and
// [DEFAULT] carries global_physnet_mtu. Nothing else differs from
// pinNeutronConfGolden.
const pinNeutronConfBGPGolden = `[DEFAULT]
api_paste_config = /var/lib/openstack/etc/neutron/api-paste.ini
auth_strategy = keystone
core_plugin = ml2
debug = false
dhcp_agent_notification = false
dns_domain = cobaltcore.local.
global_physnet_mtu = 1460
notify_nova_on_port_data_changes = false
notify_nova_on_port_status_changes = false
rpc_state_report_workers = 0
rpc_workers = 0
service_plugins = ovn-router,ovn-bgp
state_path = /var/lib/neutron
use_stderr = true

[bgp]
chassis_router_vrf_id = 10
main_router_vrf_id = 42

[database]
connection = mysql+pymysql://placeholder

[keystone_authtoken]
auth_type = password
auth_url = http://keystone.openstack.svc:5000
http_connect_timeout = 10
memcached_servers = mc:11211
project_domain_name = Default
project_name = service
region_name = RegionOne
user_domain_name = Default
username = neutron
www_authenticate_uri = http://keystone.openstack.svc:5000

[nova]

[oslo_concurrency]
lock_path = /var/lib/neutron/lock

[oslo_messaging_notifications]
driver = noop

[oslo_messaging_rabbit]
rabbit_quorum_queue = true
rabbit_transient_quorum_queue = true
use_queue_manager = true
`

// pinML2ConfBGPGolden is the ml2_conf.ini of the same CR: path_mtu is the
// only line pinML2ConfGolden lacks.
const pinML2ConfBGPGolden = `[ml2]
extension_drivers = port_security,dns_domain_ports,tag_ports_during_bulk_creation
mechanism_drivers = ovn
path_mtu = 1500
tenant_network_types = geneve
type_drivers = geneve,flat

[ml2_type_flat]
flat_networks = *

[ml2_type_geneve]
max_header_size = 38
vni_ranges = 1:65536

[ovn]
ovn_l3_scheduler = leastloaded
ovn_metadata_enabled = true
ovn_nb_ca_cert = /etc/ovn/tls/ca.crt
ovn_nb_certificate = /etc/ovn/tls/tls.crt
ovn_nb_connection = ssl:10.96.0.11:6641
ovn_nb_private_key = /etc/ovn/tls/tls.key
ovn_sb_ca_cert = /etc/ovn/tls/ca.crt
ovn_sb_certificate = /etc/ovn/tls/tls.crt
ovn_sb_connection = ssl:10.96.0.21:6642
ovn_sb_private_key = /etc/ovn/tls/tls.key

[securitygroup]
enable_security_group = true
`

// TestPinNeutronConf_WithBGPAndMTU pins both files for a CR that sets spec.bgp
// and spec.mtu, the shape the BGP fabric needs. The [bgp] section stays in
// neutron.conf: ml2_conf.ini carries the twelve ml2Sections only.
func TestPinNeutronConf_WithBGPAndMTU(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()
	neutron.Spec.OpenStackRelease = "2026.2"
	neutron.Spec.BGP = &neutronv1alpha1.NeutronBGPSpec{}
	neutron.Spec.MTU = &neutronv1alpha1.NeutronMTUSpec{PhysicalNetwork: ptr.To[int32](1460), NodeNetwork: ptr.To[int32](1500)}
	r, name := renderConfig(t, neutron)
	data := renderedConfigMap(t, r, name).Data

	g.Expect(data[neutronConfDataKey]).To(Equal(pinNeutronConfBGPGolden))
	g.Expect(data[ml2ConfDataKey]).To(Equal(pinML2ConfBGPGolden))
}

// TestOperatorDefaults_IsAPureFunction pins that the defaults depend on the spec
// and the resolved endpoints alone: the golden above is asserted through the
// cluster-writing step, and this is the same map without one.
func TestOperatorDefaults_IsAPureFunction(t *testing.T) {
	g := NewGomegaWithT(t)
	neutron := neutronForConfig()

	defaults := operatorDefaults(neutron, resolvedForConfig(), cache.ResolveServers(&neutron.Spec.Cache, nil))
	neutronConf, ml2Conf := splitML2Sections(defaults)

	g.Expect(neutronConf).To(HaveKey("DEFAULT"))
	g.Expect(ml2Conf).To(HaveLen(5))
	g.Expect(defaults["ovn"]["ovn_nb_connection"]).To(Equal(testNorthboundAddress))
	// Nothing in the renderer reaches the API server, so a second call over the
	// same inputs produces the same map.
	g.Expect(operatorDefaults(neutron, resolvedForConfig(), cache.ResolveServers(&neutron.Spec.Cache, nil))).To(Equal(defaults))
}
