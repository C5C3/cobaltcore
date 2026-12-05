// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/job"
	commonmulticluster "github.com/c5c3/cobaltcore/internal/common/multicluster"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// conditionTypeBGPReady is the condition the BGP cleanup step reports under:
// whether the Northbound database holds the routers of the ovn-bgp plugin
// exactly while the plugin runs.
const conditionTypeBGPReady = "BGPReady"

// The condition reasons of the BGP cleanup step.
const (
	conditionReasonBGPNotRequired    = "BGPNotRequired"
	conditionReasonBGPPluginEnabled  = "BGPPluginEnabled"
	conditionReasonBGPCleanupPending = "BGPCleanupPending"
	conditionReasonBGPCleanupRunning = "BGPCleanupRunning"
	conditionReasonBGPCleanupFailed  = "BGPCleanupFailed"
)

// The events of the BGP cleanup step: the Normal one once the Job removed the
// rows, the Warning one on every pass that finds the Job failed.
const (
	eventReasonBGPTopologyRemoved = "BGPTopologyRemoved"
	eventReasonBGPCleanupFailed   = "BGPCleanupFailed"
)

// componentBGPCleanup is the component label value and the container name of
// the cleanup Job, and the suffix of its name.
const componentBGPCleanup = "bgp-cleanup"

// bgpCleanupActiveDeadlineSeconds bounds the cleanup Job. The script retries an
// unreachable Northbound database every 5 seconds, so the deadline is what
// turns an outage into a failed Job the condition reports. It leaves room for a
// few retries beside the 180 seconds the initial sync of the four tables may
// take.
const bgpCleanupActiveDeadlineSeconds int64 = 600

// bgpCleanupJobName names the cleanup Job of neutron. The 40-character bound on
// metadata.name keeps it inside the 63 characters of a Job name.
func bgpCleanupJobName(neutron *neutronv1alpha1.Neutron) string {
	return neutron.Name + "-" + componentBGPCleanup
}

// reconcileBGPCleanup removes the Northbound rows the ovn-bgp plugin created
// once the plugin is gone. The plugin creates them from neutron-periodic-workers
// and removes none of them when it leaves service_plugins, and
// neutron-ovn-db-sync-util in repair mode does not touch them either, so without
// this step the routes stay announced after the detach.
//
// status.bgpTopologyPresent, which reconcileConfig sets once a configuration
// loading the plugin is written, is the record that such rows may exist. With
// the plugin configured the step reports BGPPluginEnabled and deletes a cleanup
// Job still in flight, which would otherwise remove the rows the plugin is
// rebuilding. Without it and without the flag there is nothing to do. Without
// it and with the flag, the Job runs once every API and worker pod runs a
// configuration without the plugin: before that point a pod still loading it
// would recreate the rows the Job removes.
//
// The rerun key is the generation, so a later detach after a re-attach runs the
// Job again, and a failed Job stays failed until it is deleted or the spec
// changes. A failure returns a zero result and no error. The pipeline hands the
// requeue of the waiting states to the parallel group behind this step, so that
// group runs in every state.
func (r *NeutronReconciler) reconcileBGPCleanup(ctx context.Context, children client.Client,
	neutron *neutronv1alpha1.Neutron, configMapName string, ovn resolvedOVNEndpoints,
) (ctrl.Result, error) {
	set := func(status metav1.ConditionStatus, reason, message string) {
		conditions.SetCondition(&neutron.Status.Conditions, metav1.Condition{
			Type:               conditionTypeBGPReady,
			Status:             status,
			ObservedGeneration: neutron.Generation,
			Reason:             reason,
			Message:            message,
		})
	}
	jobName := bgpCleanupJobName(neutron)

	if bgpPluginConfigured(neutron) {
		if err := r.deleteRunningBGPCleanupJob(ctx, children, neutron); err != nil {
			return ctrl.Result{}, err
		}
		set(metav1.ConditionTrue, conditionReasonBGPPluginEnabled,
			"The ovn-bgp service plugin is loaded; it builds the routers that announce the provider routes")
		return ctrl.Result{}, nil
	}

	if !neutron.Status.BGPTopologyPresent {
		set(metav1.ConditionTrue, conditionReasonBGPNotRequired,
			"The ovn-bgp service plugin is not loaded and the Northbound database holds no row it created")
		return ctrl.Result{}, nil
	}

	waiting, err := pluginFreeRolloutPending(ctx, children, neutron, configMapName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if waiting != "" {
		set(metav1.ConditionFalse, conditionReasonBGPCleanupPending,
			fmt.Sprintf("Waiting for %s to run only pods of the configuration without the ovn-bgp plugin "+
				"before Job %s removes the bgp-* rows", waiting, jobName))
		return ctrl.Result{RequeueAfter: commonreconcile.RequeueDeploymentPolling}, nil
	}

	done, _, err := job.RunJobWithRerunKey(ctx, children, r.Scheme, neutron,
		buildBGPCleanupJob(neutron, ovn), strconv.FormatInt(neutron.Generation, 10))
	switch {
	case errors.Is(err, job.ErrJobFailed):
		message := fmt.Sprintf("Job %s did not remove the bgp-* rows from the Northbound database; its pod log "+
			"names the cause. The routes the plugin built stay announced. Delete the Job to run it again", jobName)
		set(metav1.ConditionFalse, conditionReasonBGPCleanupFailed, message)
		r.Recorder.Event(neutron, corev1.EventTypeWarning, eventReasonBGPCleanupFailed, message)
		return ctrl.Result{}, nil
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("running BGP cleanup Job: %w", err)
	case !done:
		set(metav1.ConditionFalse, conditionReasonBGPCleanupRunning,
			fmt.Sprintf("Job %s is removing the bgp-* rows from the Northbound database", jobName))
		return ctrl.Result{RequeueAfter: commonreconcile.RequeueDeploymentPolling}, nil
	}

	neutron.Status.BGPTopologyPresent = false
	r.Recorder.Eventf(neutron, corev1.EventTypeNormal, eventReasonBGPTopologyRemoved,
		"Job %s removed the bgp-* rows of the ovn-bgp plugin from the Northbound database; its pod log "+
			"counts them per table", jobName)
	set(metav1.ConditionTrue, conditionReasonBGPNotRequired,
		fmt.Sprintf("Job %s removed the rows of the ovn-bgp service plugin from the Northbound database", jobName))
	return ctrl.Result{}, nil
}

// deleteRunningBGPCleanupJob deletes a cleanup Job that is still running while
// the plugin is configured again, so it cannot remove the rows the plugin is
// rebuilding. A finished Job stays: it removes nothing more, and its rerun key
// decides whether the next detach runs a new one. A Job of that name this
// Neutron does not own is left alone.
func (r *NeutronReconciler) deleteRunningBGPCleanupJob(ctx context.Context, children client.Client,
	neutron *neutronv1alpha1.Neutron,
) error {
	var existing batchv1.Job
	key := client.ObjectKey{Namespace: neutron.Namespace, Name: bgpCleanupJobName(neutron)}
	switch err := children.Get(ctx, key, &existing); {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("reading BGP cleanup Job %s: %w", key.Name, err)
	}
	if job.TerminalCondition(&existing) != "" || existing.DeletionTimestamp != nil {
		return nil
	}
	owned, err := commonmulticluster.Controls(r.Scheme, neutron, &existing)
	if err != nil || !owned {
		return err
	}
	if err := client.IgnoreNotFound(children.Delete(ctx, &existing,
		client.PropagationPolicy(metav1.DeletePropagationBackground))); err != nil {
		return fmt.Errorf("deleting BGP cleanup Job %s: %w", key.Name, err)
	}
	return nil
}

// pluginFreeRolloutPending names the first Deployment that still runs, or may
// still run, a pod loading the ovn-bgp plugin, or returns "" once none does.
// Each of the API Deployment and the two worker Deployments has to have rolled
// out completely, have no terminating pod left, and mount the current config
// ConfigMap, which is the one without the plugin.
func pluginFreeRolloutPending(ctx context.Context, children client.Client,
	neutron *neutronv1alpha1.Neutron, configMapName string,
) (string, error) {
	names := []string{neutron.Name}
	for _, worker := range neutronWorkers {
		names = append(names, workerDeploymentName(neutron, worker.component))
	}
	for _, name := range names {
		var deploy appsv1.Deployment
		switch err := children.Get(ctx, client.ObjectKey{Namespace: neutron.Namespace, Name: name}, &deploy); {
		case apierrors.IsNotFound(err):
			return "Deployment " + name, nil
		case err != nil:
			return "", fmt.Errorf("reading Deployment %s: %w", name, err)
		}
		if !neutronDeploymentRolledOut(&deploy) ||
			ptr.Deref(deploy.Status.TerminatingReplicas, 0) != 0 ||
			mountedConfigMap(&deploy) != configMapName {
			return "Deployment " + name, nil
		}
	}
	return "", nil
}

// mountedConfigMap returns the ConfigMap the config volume of a Deployment's pod
// template projects, or "" when it has none.
func mountedConfigMap(deploy *appsv1.Deployment) string {
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.Name == configVolumeName && v.ConfigMap != nil {
			return v.ConfigMap.Name
		}
	}
	return ""
}

// buildBGPCleanupJob builds the Job that removes the rows of the ovn-bgp plugin
// from the Northbound database. It runs bgpCleanupScript on the Neutron image,
// which carries ovsdbapp, with the OVN client identity the API pods present and
// the Northbound address the endpoint step resolved. It mounts nothing else and
// sources no credential: the script reads neither the database nor the broker.
//
// One attempt within ActiveDeadlineSeconds: the script retries the connection
// itself, and a retry after a failed transaction would meet the same rows. The
// termination message falls back to the log, so a pod killed at the deadline
// still reports the last line it printed.
func buildBGPCleanupJob(neutron *neutronv1alpha1.Neutron, ovn resolvedOVNEndpoints) *batchv1.Job {
	ovnVol, ovnMount := ovnTLSVolumeAndMount(neutron)
	labels := componentLabels(neutron, componentBGPCleanup)
	cleanup := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      bgpCleanupJobName(neutron),
			Namespace: neutron.Namespace,
			Labels:    labels,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          ptr.To(int32(0)),
			ActiveDeadlineSeconds: ptr.To(bgpCleanupActiveDeadlineSeconds),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					// The client Secret is mounted 0400 and the container runs as the
					// openstack UID, so the pod needs the fsGroup the other Neutron
					// workloads carry.
					SecurityContext: &corev1.PodSecurityContext{FSGroup: ptr.To(deployment.OpenStackUID)},
					Containers: []corev1.Container{{
						Name:                     componentBGPCleanup,
						Image:                    neutron.Spec.Image.Reference(),
						ImagePullPolicy:          neutron.Spec.Image.EffectivePullPolicy(),
						Command:                  []string{"python3", "-c", bgpCleanupScript},
						SecurityContext:          deployment.RestrictedSecurityContext(),
						Env:                      []corev1.EnvVar{{Name: "OVN_NB_CONNECTION", Value: ovn.nbAddress}},
						VolumeMounts:             []corev1.VolumeMount{ovnMount},
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
					}},
					Volumes: []corev1.Volume{ovnVol},
				},
			},
		},
	}
	job.ResolvePodSettingsWithRequestFloor(neutron.Spec.Jobs, &neutron.Spec.Deployment).
		Apply(&cleanup.Spec.Template.Spec)
	return cleanup
}

// bgpCleanupScript removes every row the ovn-bgp plugin of neutron 29.0.0
// creates: the Logical_Router rows named bgp-lr-*, the Logical_Switch rows
// named bgp-ls-*, the Logical_Switch_Port rows named bgp-lsp-* that sit on
// another switch (those on a bgp-ls-* switch go with it), and the
// HA_Chassis_Group rows named bgp-hcg-*. The prefixes are fixed in
// neutron/services/bgp/helpers.py, and Neutron's own rows are named
// neutron-<uuid>, so no prefix matches one of them.
//
// It takes two transactions. A port of bgp-lr-main references each group, and
// the database checks that reference before it garbage-collects the ports of a
// deleted router, so a group deleted in the same transaction as its router is
// refused. The routers, switches and ports go first and the groups second, the
// order the plugin's own chassis cleanup uses. A run that stops between the two
// leaves only groups, which the next run removes.
//
// The connection monitors only the four tables it reads, so the initial sync
// grows with them and not with the whole logical network, and it may take the
// 180 seconds neutron's own [ovn] ovsdb_connection_timeout gives the same sync.
// An unreachable database is retried every 5 seconds, bounded by the Job's
// deadline. A refused or timed-out connection or transaction prints the address
// and the rows it was removing and exits 1; anything else exits 1 with its
// traceback.
const bgpCleanupScript = `import os
import sys
import time

from ovs import stream
from ovsdbapp.backend.ovs_idl import connection
from ovsdbapp.schema.ovn_northbound import impl_idl

ADDRESS = os.environ["OVN_NB_CONNECTION"]
RETRY_SECONDS = 5
TABLES = ("Logical_Router", "Logical_Switch", "Logical_Switch_Port", "HA_Chassis_Group")

stream.Stream.ssl_set_private_key_file("` + ovnClientKeyPath + `")
stream.Stream.ssl_set_certificate_file("` + ovnClientCertPath + `")
stream.Stream.ssl_set_ca_cert_file("` + ovnClientCAPath + `")


def connect():
    while True:
        try:
            idl = connection.OvsdbIdl.from_server(ADDRESS, "OVN_Northbound", helper_tables=TABLES)
        except Exception as exc:
            # ovsdbapp raises a bare Exception when no remote hands out the
            # schema; anything else is not an unreachable database.
            if "Could not retrieve schema" not in str(exc):
                raise
            print("cannot reach the Northbound database at %s; retrying in %d s" % (ADDRESS, RETRY_SECONDS),
                  flush=True)
            time.sleep(RETRY_SECONDS)
            continue
        return impl_idl.OvnNbApiIdlImpl(connection.Connection(idl=idl, timeout=180))


def named(api, table, prefix):
    return [row for row in api.tables[table].rows.values() if row.name.startswith(prefix)]


def commit(api, names, commands):
    if not commands:
        return True
    try:
        with api.transaction(check_error=True) as txn:
            for command in commands:
                txn.add(command)
    except RuntimeError as exc:
        # ovsdbapp's TimeoutException is a RuntimeError, and so is the error a
        # refused transaction raises.
        print("removing %s from the Northbound database at %s failed: %s"
              % (", ".join(sorted(names)), ADDRESS, exc), flush=True)
        return False
    return True


def main():
    try:
        api = connect()
    except RuntimeError as exc:
        print("connecting to the Northbound database at %s failed: %s" % (ADDRESS, exc), flush=True)
        return 1
    routers = named(api, "Logical_Router", "bgp-lr-")
    switches = named(api, "Logical_Switch", "bgp-ls-")
    ports = [
        (port, switch)
        for switch in api.tables["Logical_Switch"].rows.values()
        if not switch.name.startswith("bgp-ls-")
        for port in switch.ports
        if port.name.startswith("bgp-lsp-")
    ]
    groups = named(api, "HA_Chassis_Group", "bgp-hcg-")
    if not (routers or switches or ports or groups):
        print("no bgp-* row in the Northbound database; nothing was removed", flush=True)
        return 0
    # A port of bgp-lr-main references each group until the first commit
    # garbage-collects it, so the groups go in a second transaction.
    if not commit(
        api,
        [row.name for row in routers + switches] + [port.name for port, _ in ports],
        [api.lr_del(router.uuid, if_exists=True) for router in routers]
        + [api.ls_del(switch.uuid, if_exists=True) for switch in switches]
        + [api.lsp_del(port.uuid, switch=switch.uuid, if_exists=True) for port, switch in ports],
    ):
        return 1
    if not commit(
        api,
        [group.name for group in groups],
        [api.ha_chassis_group_del(group.uuid, if_exists=True) for group in groups],
    ):
        return 1
    print("removed %d Logical_Router, %d Logical_Switch, %d Logical_Switch_Port and %d HA_Chassis_Group rows "
          "named bgp-* from the Northbound database at %s" % (len(routers), len(switches), len(ports), len(groups), ADDRESS),
          flush=True)
    return 0


sys.exit(main())
`
