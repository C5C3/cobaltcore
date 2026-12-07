// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"

	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/config"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// metadataAgentConfigFile is the data key of the rendered agent config and the
// file the container passes to neutron-ovn-metadata-agent as --config-file.
const metadataAgentConfigFile = "neutron_ovn_metadata_agent.ini"

// ovnAgentConfigFile is the data key of the rendered agent config and the file
// the container passes to neutron-ovn-agent as --config-file while spec.bgp is
// set. The key changes with the binary, so a switch in either direction writes
// a new ConfigMap and rolls the DaemonSet once.
const ovnAgentConfigFile = "ovn_agent.ini"

// ovnAgentExtensions is the [agent] extensions list of neutron-ovn-agent: the
// metadata extension serves what neutron-ovn-metadata-agent served, and the
// ovn-bgp extension steers the announced addresses into OVN.
const ovnAgentExtensions = "metadata,ovn-bgp"

// agentConfigFile returns the data key the agent's config is rendered under,
// which is also the file name the container passes as --config-file.
func agentConfigFile(cr *neutronv1alpha1.NeutronMetadataAgent) string {
	if cr.Spec.BGP != nil {
		return ovnAgentConfigFile
	}
	return metadataAgentConfigFile
}

// agentRootHelper is the [agent] root_helper the operator renders: the command
// oslo.privsep puts in front of privsep-helper for every privsep context the
// agent starts. env keeps the PATH of the agent process, which leads with
// /var/lib/openstack/bin, where privsep-helper is installed. An empty value
// does not drop the prefix: oslo.privsep falls back to sudo.
const agentRootHelper = "env"

// ovsdbSocketPath is the local Open vSwitch database the agent reads its node's
// port bindings from. The socket is the one the OVNChassis pods create on the
// host, which is why the two workloads have to share a node.
const ovsdbSocketPath = "unix:/run/openvswitch/db.sock"

// reconcileAgentConfig renders neutron_ovn_metadata_agent.ini into one immutable
// ConfigMap, together with the oslo.log fileConfig for json logging, and returns
// the ConfigMap name for the DaemonSet step. Config failures flip
// SecretsReady=False (the Config→SecretsReady mapping this operator uses on both
// kinds) so the aggregate Ready cannot stay stale-True at the new generation.
// The history of earlier revisions is pruned by pruneAgentConfigHistory once
// the DaemonSet has rolled out, not here.
func (r *NeutronMetadataAgentReconciler) reconcileAgentConfig(ctx context.Context, children client.Client,
	cr *neutronv1alpha1.NeutronMetadataAgent, chassis resolvedChassis,
) (ctrl.Result, string, error) {
	// The extraConfig ownership guard is a pure function of the spec. The
	// ExtraConfigHealthy condition is informational and deliberately stays out of
	// agentSubConditionTypes and subReconcilerConditionTypes.
	config.RecordExtraConfigHealth(r.Recorder, cr, &cr.Status.Conditions, cr.Generation,
		config.FindOwnedOverrides(cr.Spec.ExtraConfig, neutronv1alpha1.MetadataAgentOwnedConfigKeys))

	merged := agentOperatorDefaults(cr, chassis)

	// logging is re-derived here (agentOperatorDefaults keeps its own copy) for
	// the logging.conf data-key decision below.
	logging := commonv1.EffectiveLogging(cr.Spec.Logging)

	// extraConfig overrides everything (the true escape hatch).
	if cr.Spec.ExtraConfig != nil {
		merged = config.MergeDefaults(cr.Spec.ExtraConfig, merged)
	}

	data := map[string]string{agentConfigFile(cr): config.RenderINI(merged)}
	if logging.Format == "json" {
		data[loggingConfDataKey] = config.RenderLoggingConf(logging.Level)
	}

	configMapName, err := config.CreateImmutableConfigMap(ctx, children, r.Scheme, cr,
		cr.Name+"-config", cr.Namespace, data)
	if err != nil {
		err = fmt.Errorf("creating config ConfigMap: %w", err)
		agentSkeleton.MarkFailed(cr, "SecretsReady", conditionReasonConfigError, err)
		return ctrl.Result{}, "", err
	}

	return ctrl.Result{}, configMapName, nil
}

// pruneAgentConfigHistory deletes the config revisions beyond the retained
// history once reconcileAgent has seen the DaemonSet run configMapName on every
// node.
func (r *NeutronMetadataAgentReconciler) pruneAgentConfigHistory(ctx context.Context, children client.Client,
	cr *neutronv1alpha1.NeutronMetadataAgent, configMapName string,
) error {
	if err := config.PruneImmutableConfigMaps(ctx, children, r.Scheme, cr, config.PruneOptions{
		BaseName:    cr.Name + "-config",
		Namespace:   cr.Namespace,
		CurrentName: configMapName,
		Retain:      defaultConfigMapRetainCount,
	}); err != nil {
		return fmt.Errorf("pruning config ConfigMaps: %w", err)
	}
	return nil
}

// agentOperatorDefaults builds the operator-owned sections of
// neutron_ovn_metadata_agent.ini from the CRD spec and the resolved chassis. It
// is a pure function of the two (no cluster access), so it can be called
// directly to assert the rendered defaults stay in lockstep with
// neutronv1alpha1.MetadataAgentOwnedConfigKeys.
//
// Two groups of keys are deliberately absent. metadata_proxy_shared_secret
// reaches the process as OS_DEFAULT__METADATA_PROXY_SHARED_SECRET, so the
// credential stays out of the ConfigMap every agent pod mounts. The
// per-context [privsep*] helper_command keys stay unset, because [agent]
// root_helper already prefixes the helper of every context.
//
// [agent] root_helper is rendered as env instead of its oslo default of sudo.
// sudo replaces PATH with its secure_path, which drops /var/lib/openstack/bin,
// so it finds no privsep-helper. The container already runs as uid 0, so sudo
// has no privilege to add.
func agentOperatorDefaults(cr *neutronv1alpha1.NeutronMetadataAgent, chassis resolvedChassis) map[string]map[string]string {
	logging := commonv1.EffectiveLogging(cr.Spec.Logging)
	defaults := map[string]map[string]string{
		"DEFAULT": {
			"state_path": neutronStatePath,
			// oslo.log gates several extra-verbose code paths on the debug flag
			// specifically, independent of the root logger level.
			"debug": fmt.Sprintf("%t", *logging.Debug),
			// Rendered unconditionally, so a release bump does not change the
			// config for it and roll the DaemonSet on every compute node.
			"metadata_workers": fmt.Sprintf("%d", ptr.Deref(cr.Spec.MetadataWorkers, neutronv1alpha1.DefaultMetadataWorkers)),
		},
		// The command the agent starts privsep-helper through.
		"agent": {
			"root_helper": agentRootHelper,
		},
		// The local database the agent watches its node's port bindings in.
		"ovs": {
			"ovsdb_connection": ovsdbSocketPath,
		},
		// The Southbound database and the client identity the agent presents to
		// it, the same keypair the chassis pods on this node mount.
		"ovn": {
			"ovn_sb_connection":  chassis.sbAddress,
			"ovn_sb_private_key": ovnClientKeyPath,
			"ovn_sb_certificate": ovnClientCertPath,
			"ovn_sb_ca_cert":     ovnClientCAPath,
		},
		// Versioned notifications have no consumer in this control plane, so they
		// are dropped at the source rather than accumulating in a queue.
		"oslo_messaging_notifications": {
			"driver": "noop",
		},
		"oslo_concurrency": {
			"lock_path": neutronStatePath + "/lock",
		},
	}

	if cr.Spec.NovaMetadata != nil {
		// An empty host leaves the oslo default in place; the webhook fills the
		// port with 8775 when the block is set, so a zero here is a CR that
		// bypassed admission.
		if cr.Spec.NovaMetadata.Host != "" {
			defaults["DEFAULT"]["nova_metadata_host"] = cr.Spec.NovaMetadata.Host
		}
		if cr.Spec.NovaMetadata.Port != 0 {
			defaults["DEFAULT"]["nova_metadata_port"] = fmt.Sprintf("%d", cr.Spec.NovaMetadata.Port)
		}
		// The protocol is rendered only when it departs from http, oslo's own
		// default. The webhook fills http into the block, and it reaches an agent
		// stored before the field existed at that agent's first write of any
		// kind: rendering the default would change the config's content right
		// then, and roll the DaemonSet on every compute node for a value that
		// changes nothing. An empty protocol is a CR that bypassed admission.
		if p := cr.Spec.NovaMetadata.Protocol; p != "" && p != neutronv1alpha1.DefaultNovaMetadataProtocol {
			defaults["DEFAULT"]["nova_metadata_protocol"] = p
		}
		// The bundle the DaemonSet mounts from caBundleSecretRef. Without the
		// ref the key stays unset and an https agent verifies against the
		// image's default CA bundle.
		if agentNovaMetadataCARef(cr) != nil {
			defaults["DEFAULT"]["auth_ca_cert"] = novaMetadataCAFilePath
		}
	}

	// With spec.bgp the process is neutron-ovn-agent. It loads the metadata
	// extension, which reads the keys above, and the ovn-bgp extension, which
	// reads the Northbound database for the routers of the ovn-bgp plugin. The
	// agent presents the same client keypair to both databases.
	if cr.Spec.BGP != nil {
		defaults["agent"]["extensions"] = ovnAgentExtensions
		defaults["ovn"]["ovn_nb_connection"] = chassis.nbAddress
		defaults["ovn"]["ovn_nb_private_key"] = ovnClientKeyPath
		defaults["ovn"]["ovn_nb_certificate"] = ovnClientCertPath
		defaults["ovn"]["ovn_nb_ca_cert"] = ovnClientCAPath
	}

	// The broker section is rendered only for an agent that names a bus. The
	// transport URL itself never lands here: it arrives through the
	// OS_DEFAULT__TRANSPORT_URL env override, so the broker password stays out of
	// the ConfigMap.
	if cr.Spec.Messaging != nil {
		defaults["oslo_messaging_rabbit"] = messaging.RabbitSection(cr.Spec.Messaging.TLS, rabbitmqCAFilePath)
	}

	// PerLoggerLevels render into oslo.log's default_log_levels CSV; empty omits
	// the key so oslo.log keeps its compiled-in defaults.
	if v := config.RenderSortedPairs(logging.PerLoggerLevels, "="); v != "" {
		defaults["DEFAULT"]["default_log_levels"] = v
	}
	// format=json ships a logging.conf and points oslo.log at it via
	// log_config_append.
	if logging.Format == "json" {
		defaults["DEFAULT"]["log_config_append"] = loggingConfFilePath
	}

	return defaults
}
