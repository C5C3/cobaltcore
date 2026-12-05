// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"path"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/c5c3/cobaltcore/internal/common/conditions"
	"github.com/c5c3/cobaltcore/internal/common/deployment"
	"github.com/c5c3/cobaltcore/internal/common/messaging"
	"github.com/c5c3/cobaltcore/internal/common/naming"
	commonreconcile "github.com/c5c3/cobaltcore/internal/common/reconcile"
	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
	neutronv1alpha1 "github.com/c5c3/cobaltcore/operators/neutron/api/v1alpha1"
)

// conditionTypeDaemonSetReady is the condition the DaemonSet step reports under.
// It is the last gate of the agent pipeline: everything the pods mount has been
// resolved by the time it runs.
const conditionTypeDaemonSetReady = "DaemonSetReady"

// The condition reasons of the DaemonSet step.
const (
	conditionReasonDaemonSetReady       = "DaemonSetReady"
	conditionReasonDaemonSetProgressing = "DaemonSetProgressing"
	conditionReasonDaemonSetError       = "DaemonSetError"
)

// The host directories the agent pod shares with the OVNChassis pods on the same
// node: the Open vSwitch runtime directory holding the local database socket,
// and the network-namespace directory the agent creates its proxy namespaces in.
const (
	ovsRunDir   = "/run/openvswitch"
	netnsRunDir = "/run/netns"
)

// The pod volume names the agent adds to the ones the API pods already carry
// (configVolumeName, ovnTLSVolumeName, stateVolumeName).
const (
	runOVSVolumeName   = "run-ovs"
	runNetnsVolumeName = "run-netns"
	tmpVolumeName      = "tmp"
)

// The CA bundle spec.novaMetadata.caBundleSecretRef names, projected into the
// agent container and rendered as [DEFAULT] auth_ca_cert. The mount sits outside
// /etc/neutron, where the read-only config volume is mounted.
const (
	novaMetadataCAVolumeName = "nova-metadata-ca"
	novaMetadataCAMountPath  = "/etc/nova-metadata-ca"
	novaMetadataCAFilePath   = novaMetadataCAMountPath + "/ca.crt"
)

// metadataProxySocketPath is the UNIX socket the agent listens on once it is
// serving. It is the [DEFAULT] metadata_proxy_socket default, $state_path
// relative, and the readiness probe tests for it rather than for the process:
// an agent that has not opened it answers no instance.
const metadataProxySocketPath = neutronStatePath + "/metadata_proxy"

// metadataProxySharedSecretEnvVarName is the oslo.config env override for
// [DEFAULT].metadata_proxy_shared_secret. The OS_<GROUP>__<OPTION> form wins
// over the rendered file at runtime, so the secret the agent signs forwarded
// requests with reaches the process from the referenced Secret instead of from
// the ConfigMap.
// #nosec G101 -- an oslo.config env override key, not a credential.
const metadataProxySharedSecretEnvVarName = "OS_DEFAULT__METADATA_PROXY_SHARED_SECRET"

// sbConnectionEnvVarName carries the resolved Southbound address into the
// wait-for-chassis gate, which reads no config file. The value is the one the
// agent's [ovn] ovn_sb_connection gets.
const sbConnectionEnvVarName = "OVN_SB_CONNECTION"

// metadataSecretHashAnnotation carries the digest of that shared secret on the
// pod template. The env var is resolved only when a container starts, so a
// rotated value rolls the pods through this stamp, named after the one the Nova
// metadata pods carry for the other side of the signature.
// #nosec G101 -- annotation key naming a digest, not a credential.
const metadataSecretHashAnnotation = "neutron.c5c3.io/metadata-secret-hash"

// waitForChassisScript blocks until the chassis this node registers now is in
// the Southbound database. The agent reads external_ids:system-id from the local
// Open vSwitch database once, at start, takes it as its chassis name, and then
// retries writing its registration into the Chassis_Private row of that name
// forever, with its proxy socket open and the pod Ready. The OVNChassis's
// host-prepare keeps an existing conf.db, so a node whose database outlived an
// earlier OVNChassis holds that chassis's id until apply-node writes the new
// one, and an agent started in between never registers. Both workloads select
// the same nodes, but nothing orders the two DaemonSets, so the gate is per node
// rather than per cluster.
//
// Every 2 seconds the gate reads the local system-id again and decides:
//
//   - no UUID-shaped system-id in the local database: wait;
//   - a system-id without a Chassis_Private row of that name: wait, because the
//     id is stale or ovn-controller has not registered it yet;
//   - a system-id and its row: exit 0.
//
// Every failed query (no socket yet, a refused connection, a failed TLS
// handshake, a --timeout=5 expiry, an error reply) reads as "not yet". The sed
// pattern accepts only the UUID shape the ovn-operator's systemIDPattern
// renders, which is also what makes the value safe to splice into the second
// query and the grep pattern. --no-leader-only matches the agent's own
// Southbound connection, which does not insist on the leader either, so a
// leader election does not hold the gate. say prints a message only when it
// changes, so a pod held in Init:0/1 logs why without a line every 2 seconds.
// An empty OVN_SB_CONNECTION is a rendering fault no wait repairs, so the gate
// exits 1 on it.
//
// The queries go through ovsdb-client, which reads the local database and,
// with the client keypair, the Southbound one; ovs-vsctl speaks only the Open
// vSwitch schema. The image carries ovs-vsctl and ovs-ofctl too, which the
// ovn-bgp extension of neutron-ovn-agent runs.
const waitForChassisScript = `if [ -z "${OVN_SB_CONNECTION:-}" ]; then
  echo "OVN_SB_CONNECTION is not set" >&2
  exit 1
fi
ovs_query='["Open_vSwitch",{"op":"select","table":"Open_vSwitch","where":[],"columns":["external_ids"]}]'
last=
say() { if [ "$1" != "$last" ]; then echo "$1"; last=$1; fi; }
while :; do
  id=$(ovsdb-client --timeout=5 transact ` + ovsdbSocketPath + ` "$ovs_query" 2>/dev/null |
    sed -n 's/.*\["system-id", *"\([0-9a-f]\{8\}-[0-9a-f]\{4\}-[0-9a-f]\{4\}-[0-9a-f]\{4\}-[0-9a-f]\{12\}\)"\].*/\1/p')
  if [ -z "$id" ]; then
    say "waiting for the chassis to write its system-id into the local Open vSwitch database"
  elif ovsdb-client --timeout=5 --no-leader-only -p ` + ovnClientKeyPath + ` -c ` + ovnClientCertPath +
	` -C ` + ovnClientCAPath + ` \
    transact "$OVN_SB_CONNECTION" \
    '["OVN_Southbound",{"op":"select","table":"Chassis_Private","where":[["name","==","'"$id"'"]],"columns":["name"]}]' \
    2>/dev/null | grep -q "\"name\": *\"$id\""; then
    echo "chassis $id is registered in the Southbound database"
    exit 0
  else
    say "waiting for chassis $id to register in the Southbound database"
  fi
  sleep 2
done
`

// reconcileDaemonSet projects the metadata-agent DaemonSet onto the chassis's
// nodes and mirrors its node counters into status.
func (r *NeutronMetadataAgentReconciler) reconcileDaemonSet(ctx context.Context, children client.Client,
	cr *neutronv1alpha1.NeutronMetadataAgent, chassis resolvedChassis,
	configMapName, transportDigest, sharedSecretDigest string,
) (ctrl.Result, error) {
	live, ready, err := deployment.EnsureDaemonSet(ctx, children, r.Scheme, cr,
		buildAgentDaemonSet(cr, chassis, configMapName, transportDigest, sharedSecretDigest))
	if err != nil {
		err = fmt.Errorf("ensuring metadata-agent DaemonSet: %w", err)
		agentSkeleton.MarkFailed(cr, conditionTypeDaemonSetReady, conditionReasonDaemonSetError, err)
		return ctrl.Result{}, err
	}

	cr.Status.DesiredNumberScheduled = live.Status.DesiredNumberScheduled
	cr.Status.NumberReady = live.Status.NumberReady

	if !ready {
		conditions.SetCondition(&cr.Status.Conditions, metav1.Condition{
			Type:               conditionTypeDaemonSetReady,
			Status:             metav1.ConditionFalse,
			ObservedGeneration: cr.Generation,
			Reason:             conditionReasonDaemonSetProgressing,
			Message: fmt.Sprintf("Waiting for the metadata-agent DaemonSet: %d of %d nodes run a ready pod",
				live.Status.NumberReady, live.Status.DesiredNumberScheduled),
		})
		return ctrl.Result{RequeueAfter: commonreconcile.RequeueDeploymentPolling}, nil
	}

	// The installed image records what runs rather than what was applied, which
	// is why it is stamped on this arm only. A rollout that has reached no node
	// yet leaves the previous value in place, and that is what tells the two
	// apart.
	cr.Status.InstalledImage = cr.Spec.Image.Reference()

	conditions.SetCondition(&cr.Status.Conditions, metav1.Condition{
		Type:               conditionTypeDaemonSetReady,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: cr.Generation,
		Reason:             conditionReasonDaemonSetReady,
		Message: fmt.Sprintf("The metadata-agent DaemonSet runs a ready pod on %d nodes",
			live.Status.DesiredNumberScheduled),
	})
	return ctrl.Result{}, nil
}

// buildAgentDaemonSet builds the metadata-agent DaemonSet: the init container
// that waits for this node's chassis registration and the agent that answers the
// 169.254.169.254 requests of the instances on that node.
//
// There is no liveness probe. An agent that lost its Southbound connection keeps
// serving the proxies it already created, and restarting it would drop them for
// the fault the readiness probe already reports.
func buildAgentDaemonSet(cr *neutronv1alpha1.NeutronMetadataAgent, chassis resolvedChassis,
	configMapName, transportDigest, sharedSecretDigest string,
) *appsv1.DaemonSet {
	image := cr.Spec.Image.Reference()
	pullPolicy := cr.Spec.Image.EffectivePullPolicy()
	resources := effectiveAgentResources(cr)

	podAnnotations := map[string]string{}
	if transportDigest != "" {
		podAnnotations[transportURLHashAnnotation] = transportDigest
	}
	if sharedSecretDigest != "" {
		podAnnotations[metadataSecretHashAnnotation] = sharedSecretDigest
	}
	if len(podAnnotations) == 0 {
		podAnnotations = nil
	}

	initContainers := []corev1.Container{{
		Name:            "wait-for-chassis",
		Image:           image,
		ImagePullPolicy: pullPolicy,
		Command:         []string{"/bin/sh", "-c", waitForChassisScript},
		Env:             []corev1.EnvVar{{Name: sbConnectionEnvVarName, Value: chassis.sbAddress}},
		SecurityContext: deployment.RestrictedSecurityContext(),
		Resources:       resources,
		VolumeMounts: []corev1.VolumeMount{
			{Name: runOVSVolumeName, MountPath: ovsRunDir},
			{Name: ovnTLSVolumeName, MountPath: ovnTLSMountPath, ReadOnly: true},
		},
	}}

	containers := []corev1.Container{{
		Name:            metadataAgentComponent,
		Image:           image,
		ImagePullPolicy: pullPolicy,
		// The agent creates network namespaces, moves interfaces into them and
		// starts a haproxy per network through privsep. That needs the full
		// capability set and uid 0, which the Restricted profile denies and a
		// named capability does not cover.
		SecurityContext: agentSecurityContext(),
		Resources:       resources,
		Command:         agentCommand(cr),
		Env:             agentEnv(cr),
		// Readiness is the proxy socket rather than the process: an agent that has
		// not opened it yet answers no instance, and must not count as a node the
		// rollout may move on from.
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{Command: []string{"test", "-S", metadataProxySocketPath}},
			},
			InitialDelaySeconds: 5,
			PeriodSeconds:       5,
			TimeoutSeconds:      5,
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: runOVSVolumeName, MountPath: ovsRunDir},
			// Bidirectional: the namespaces the agent creates here have to be
			// visible to the node, which is what lets the datapath reach the
			// proxies running inside them.
			{
				Name:             runNetnsVolumeName,
				MountPath:        netnsRunDir,
				MountPropagation: ptr.To(corev1.MountPropagationBidirectional),
			},
			{Name: configVolumeName, MountPath: neutronConfigMountPath, ReadOnly: true},
			{Name: ovnTLSVolumeName, MountPath: ovnTLSMountPath, ReadOnly: true},
			{Name: stateVolumeName, MountPath: neutronStatePath},
			{Name: tmpVolumeName, MountPath: "/tmp"},
		},
	}}

	volumes := []corev1.Volume{
		// The two host directories the pod shares with the chassis pods. The
		// sockets in them are how the two workloads reach each other, which is why
		// neither may be an emptyDir. DirectoryOrCreate covers the first boot of a
		// node that has never run Open vSwitch.
		{Name: runOVSVolumeName, VolumeSource: corev1.VolumeSource{
			HostPath: &corev1.HostPathVolumeSource{
				Path: ovsRunDir,
				Type: ptr.To(corev1.HostPathDirectoryOrCreate),
			},
		}},
		{Name: runNetnsVolumeName, VolumeSource: corev1.VolumeSource{
			HostPath: &corev1.HostPathVolumeSource{
				Path: netnsRunDir,
				Type: ptr.To(corev1.HostPathDirectoryOrCreate),
			},
		}},
		{Name: configVolumeName, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: configMapName},
			},
		}},
		// The client keypair the OVNCentral publishes, mounted under the name the
		// central chose: the two CRs carry unrelated names, and an agent that
		// guessed would wait on a volume that never mounts.
		{Name: ovnTLSVolumeName, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: chassis.clientSecretName},
		}},
		// state_path and /tmp are the two directories the process writes to, and
		// the container root filesystem is read-only. Their contents are per-pod
		// scratch: the logical model lives in the OVN databases.
		{Name: stateVolumeName, VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		}},
		{Name: tmpVolumeName, VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		}},
	}

	// The Nova metadata CA bundle reaches the agent container alone: the init
	// container sends no request to the Nova metadata API. Neutron reads the file
	// on every proxied request and the volume carries no subPath, so a rotated
	// bundle reaches the running pods without a rollout.
	if ref := agentNovaMetadataCARef(cr); ref != nil {
		containers[0].VolumeMounts = append(containers[0].VolumeMounts, corev1.VolumeMount{
			Name: novaMetadataCAVolumeName, MountPath: novaMetadataCAMountPath, ReadOnly: true,
		})
		volumes = append(volumes, corev1.Volume{Name: novaMetadataCAVolumeName, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  ref.Name,
				DefaultMode: ptr.To(int32(0o444)),
				Items:       []corev1.KeyToPath{{Key: agentNovaMetadataCAKey(cr), Path: path.Base(novaMetadataCAFilePath)}},
			},
		}})
	}

	return deployment.BuildDaemonSet(deployment.DaemonSetParams{
		Namespace:      cr.Namespace,
		Name:           agentDaemonSetName(cr),
		Labels:         naming.ComponentLabels(metadataAgentAppName, cr.Name, metadataAgentComponent),
		SelectorLabels: agentSelectorLabels(cr),
		PodAnnotations: podAnnotations,
		NodeSelector:   chassis.nodeSelector,
		Tolerations:    chassis.tolerations,
		// The pod runs in the node's network namespace: it answers the
		// 169.254.169.254 requests arriving on the node's own interfaces.
		HostNetwork: true,
		// The pod-level context carries the seccomp profile and nothing else. The
		// two containers run under different postures and pin their own users, and
		// an fsGroup would be applied to the host directories the pod mounts,
		// where the ownership is the node's business rather than the pod's.
		PodSecurityContext: &corev1.PodSecurityContext{
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		InitContainers: initContainers,
		Containers:     containers,
		Volumes:        volumes,
	})
}

// agentSecurityContext is the posture of the agent container: the privileged
// profile, pinned to uid 0.
//
// RunAsUser and RunAsNonRoot are spelled out because PrivilegedSecurityContext
// leaves both unset, which would leave the container on the image's own
// openstack user. privsep-helper is started through env and needs uid 0 for the
// capabilities it keeps, and the namespaces the agent creates are the node's,
// so neither works unprivileged.
func agentSecurityContext() *corev1.SecurityContext {
	sc := deployment.PrivilegedSecurityContext()
	sc.RunAsUser = ptr.To(int64(0))
	sc.RunAsNonRoot = ptr.To(false)
	return sc
}

// agentCommand is the container command: neutron-ovn-metadata-agent, or with
// spec.bgp neutron-ovn-agent with the metadata and ovn-bgp extensions. One
// process serves the node either way, because neutron-ovn-agent removes the
// metadata agent's registration from Chassis_Private at start. The metadata
// extension opens the same proxy socket, so the readiness probe stays.
func agentCommand(cr *neutronv1alpha1.NeutronMetadataAgent) []string {
	binary := "neutron-ovn-metadata-agent"
	if cr.Spec.BGP != nil {
		binary = "neutron-ovn-agent"
	}
	return []string{binary, "--config-file", path.Join(neutronConfigMountPath, agentConfigFile(cr))}
}

// agentEnv is the environment of the agent container: the two credentials that
// reach the process as oslo.config overrides rather than through the rendered
// file, each one rendered only for the spec block that names its Secret.
func agentEnv(cr *neutronv1alpha1.NeutronMetadataAgent) []corev1.EnvVar {
	var env []corev1.EnvVar
	if cr.Spec.Messaging != nil {
		env = append(env, messaging.TransportURLEnvVar(cr.Name))
	}
	if ref := agentSharedSecretRef(cr); ref != nil {
		env = append(env, corev1.EnvVar{
			Name: metadataProxySharedSecretEnvVarName,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: ref.Name},
					Key:                  agentSharedSecretKey(cr),
				},
			},
		})
	}
	return env
}

// agentSelectorLabels is the pod selector of the metadata-agent DaemonSet: the
// shared selector labels narrowed by the component, so it selects its own pods
// rather than the chassis pods sharing the node.
func agentSelectorLabels(cr *neutronv1alpha1.NeutronMetadataAgent) map[string]string {
	labels := naming.SelectorLabels(metadataAgentAppName, cr.Name)
	labels[naming.LabelKeyComponent] = metadataAgentComponent
	return labels
}

// agentDaemonSetName names the metadata-agent DaemonSet.
func agentDaemonSetName(cr *neutronv1alpha1.NeutronMetadataAgent) string {
	return cr.Name + "-" + metadataAgentComponent
}

// metadataAgentMemory is the memory of both agent containers, in place of the
// one-process formula figure. The agent runs its privsep daemons and one
// haproxy per network of its node in its own container, so its working set
// follows the networks bound on the node and not a process count. The figure
// covers 32 networks with 25% headroom
// (docs/reference/testing/sizing-calibration.md, Metadata agent memory).
var metadataAgentMemory = resource.MustParse("2Gi")

// metadataAgentCPU is the CPU request of both agent containers, in place of
// the service default. The agent idles at 1 to 2 millicores and works in
// bursts, when a server boots on its node: it provisions the server's network
// and serves the metadata requests of the boot. The figure covers a minute in
// which 31 servers boot on 31 new networks of one node, with 15% headroom
// (docs/reference/testing/sizing-calibration.md, Metadata agent CPU).
var metadataAgentCPU = resource.MustParse("230m")

// effectiveAgentResources resolves the requests and limits of both agent
// containers through the shared per-resource rule: a CPU spec.resources names
// neither as request nor as limit gets metadataAgentCPU as request and no
// limit, a memory it names neither way gets metadataAgentMemory as request and
// limit, and anything else it sets is kept. A CR that names nothing therefore
// lands in the Burstable QoS class rather than in BestEffort.
func effectiveAgentResources(cr *neutronv1alpha1.NeutronMetadataAgent) corev1.ResourceRequirements {
	return commonv1.WithGivenResourceDefaults(&cr.Spec.Resources, metadataAgentCPU, metadataAgentMemory)
}
