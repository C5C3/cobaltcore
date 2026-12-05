#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
"""Generator for the neutron invalid-CR Chainsaw fixtures.

Single source of truth for the minimal valid Neutron CR scaffold used by every
``invalid-cr`` rejection test, mirroring
``tests/e2e/placement/invalid-cr/_generate.py``. Each fixture mutates exactly
one aspect of the canonical scaffold so the surrounding CR passes validation for
every rule OTHER than the one under test, which makes the admission error
attributable to that single field.

The scaffold carries the eight required properties of NeutronSpec: cache,
database, image, keystoneEndpoint, messaging, openStackRelease, ovn and
serviceUser. The OVNCentral spec.ovn.centralRef names does not exist in the
ephemeral namespace: admission tolerates the dangling reference (GitOps
ordering), so the reference never competes with the rule a fixture pins. The
same holds for the RabbitmqCluster, the MariaDB, the Memcached and the two
Secrets.

Most of these rejections are answered by the CRD schema, not by the validating
webhook: the API server validates the object against the structural schema and
its CEL rules before it calls any validating webhook, so wherever both layers
carry the same rule the schema message is the one the user sees. Four rules have
no schema counterpart and are answered by the webhook: the cron grammar of
spec.ovnDBSync.schedule, the two spec.extraConfig checks (the map is
preserve-unknown-fields, which CEL cannot constrain), and the metadata.name
bound, which comes from the name of a child object. Each fixture comment names
the layer that answers it, and the matching Chainsaw step asserts that layer's
message.

The fixtures deliberately carry NO metadata.namespace: Chainsaw runs each Test
in its own ephemeral namespace, so the create-rejection fixtures never depend on
the shared ``openstack`` namespace existing.

Usage:

    # Regenerate all fixtures from this single source of truth.
    python3 _generate.py

    # CI-friendly drift check: exit non-zero if any on-disk fixture diverges
    # from the regenerated content (or an orphan fixture file exists).
    python3 _generate.py --check
"""

from __future__ import annotations

import re
import sys
from dataclasses import dataclass
from pathlib import Path

# Matches every two-digit-prefixed fixture in this directory. Used by the
# orphan-detection sweep in main() so a fixture removed from FIXTURES but
# left on disk is reported as drift (both directions are guarded).
_FIXTURE_FILENAME_PATTERN = re.compile(r"^[0-9]{2}-.+\.yaml$")

LICENSE_HEADER = """\
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0

"""

# Canonical valid Neutron CR scaffold. Any future required field on NeutronSpec
# must be added below AND verified against every fixture. keystoneEndpoint and
# serviceUser are written out rather than parameterized because no fixture in
# this corpus varies them.
# Placeholders: {name} CR name, {release} the openStackRelease value, {image},
# {database}, {cache}, {messaging} and {ovn} the whole block each names, {extra}
# trailing spec additions.
SCAFFOLD = """\
apiVersion: neutron.openstack.c5c3.io/v1alpha1
kind: Neutron
metadata:
  name: {name}
spec:
  openStackRelease: "{release}"
{image}
{database}
{cache}
{messaging}
{ovn}
  keystoneEndpoint: http://keystone.openstack.svc.cluster.local:5000/v3
  serviceUser:
    secretRef:
      name: neutron-service-password
{extra}"""

VALID_RELEASE = "2026.1"

VALID_IMAGE = f"""\
  image:
    repository: ghcr.io/c5c3/neutron
    tag: "{VALID_RELEASE}\""""

# spec.bgp is admitted from 2026.2 on, so the BGP fixtures that pin another
# rule move the release and the image tag together.
BGP_RELEASE = "2026.2"

BGP_IMAGE = f"""\
  image:
    repository: ghcr.io/c5c3/neutron
    tag: "{BGP_RELEASE}\""""

# A spec.bgp block with both spec.mtu fields, so only the release rule fails.
BGP_MTU = (
    "  bgp: {}\n"
    "  mtu:\n"
    "    physicalNetwork: 1460\n"
    "    nodeNetwork: 1500\n"
)

VALID_DATABASE = """\
  database:
    clusterRef:
      name: openstack-db
    database: neutron
    secretRef:
      name: neutron-db"""

VALID_CACHE = """\
  cache:
    clusterRef:
      name: openstack-memcached"""

VALID_MESSAGING = """\
  messaging:
    clusterRef:
      name: openstack-rabbitmq"""

VALID_OVN = """\
  ovn:
    centralRef:
      name: ovn-central"""


@dataclass(frozen=True)
class Fixture:
    """One generated rejection fixture."""

    filename: str
    comment: str
    name: str
    release: str = VALID_RELEASE
    image: str = VALID_IMAGE
    database: str = VALID_DATABASE
    cache: str = VALID_CACHE
    messaging: str = VALID_MESSAGING
    ovn: str = VALID_OVN
    extra: str = ""

    def render(self) -> str:
        body = SCAFFOLD.format(
            name=self.name,
            release=self.release,
            image=self.image,
            database=self.database,
            cache=self.cache,
            messaging=self.messaging,
            ovn=self.ovn,
            extra=self.extra,
        )
        comment_lines = "".join(f"# {line}\n" for line in self.comment.splitlines())
        return LICENSE_HEADER + comment_lines + body


FIXTURES: tuple[Fixture, ...] = (
    Fixture(
        filename="00-openstackrelease-pattern.yaml",
        comment=(
            "spec.openStackRelease with a non-cadence minor violates the CRD pattern\n"
            "(^\\d{4}\\.[12]$), a schema-level rejection the API server answers before\n"
            "the validating webhook runs. 2025.9 is deliberately well-formed apart\n"
            "from the minor: it pins the [12] class rather than the digit count."
        ),
        name="neutron-invalid-release-pattern",
        release="2025.9",
    ),
    Fixture(
        filename="01-image-neither-tag-nor-digest.yaml",
        comment=(
            "spec.image with neither tag nor digest violates the ImageSpec CEL rule\n"
            "(has(self.tag) || has(self.digest)); validateImage mirrors it in the\n"
            "webhook with the same message, but the schema answers first."
        ),
        name="neutron-invalid-image-neither",
        image=(
            "  image:\n"
            "    repository: ghcr.io/c5c3/neutron"
        ),
    ),
    Fixture(
        filename="02-database-clusterref-and-host.yaml",
        comment=(
            "spec.database with both clusterRef and host violates the shared\n"
            "DatabaseSpec XOR CEL rule; the webhook mirrors it via DatabaseXOR."
        ),
        name="neutron-invalid-database-both",
        database=(
            "  database:\n"
            "    clusterRef:\n"
            "      name: openstack-db\n"
            "    database: neutron\n"
            "    secretRef:\n"
            "      name: neutron-db\n"
            "    host: mariadb.example.com"
        ),
    ),
    Fixture(
        filename="03-cache-clusterref-and-servers.yaml",
        comment=(
            "spec.cache with both clusterRef and servers violates the shared CacheSpec\n"
            "XOR CEL rule: the two modes resolve [keystone_authtoken]\n"
            "memcached_servers differently, and naming both leaves no rule for which\n"
            "one wins. The webhook mirrors it via CacheXOR."
        ),
        name="neutron-invalid-cache-both",
        cache=(
            "  cache:\n"
            "    clusterRef:\n"
            "      name: openstack-memcached\n"
            "    servers:\n"
            "    - memcached.example.com:11211"
        ),
    ),
    Fixture(
        filename="04-messaging-clusterref-and-secretref.yaml",
        comment=(
            "spec.messaging with both clusterRef and secretRef violates the shared\n"
            "MessagingSpec XOR CEL rule: managed mode derives the transport URL from\n"
            "the RabbitmqCluster, brownfield mode reads it from the Secret, and naming\n"
            "both leaves no rule for which URL the pods get. The webhook mirrors it via\n"
            "MessagingXOR."
        ),
        name="neutron-invalid-messaging-both",
        messaging=(
            "  messaging:\n"
            "    clusterRef:\n"
            "      name: openstack-rabbitmq\n"
            "    secretRef:\n"
            "      name: neutron-transport-url"
        ),
    ),
    Fixture(
        filename="05-messaging-neither-mode.yaml",
        comment=(
            "spec.messaging present but naming neither mode violates the same\n"
            "MessagingSpec XOR CEL rule from the other side. The block is required on\n"
            "NeutronSpec, so an empty object is the way to reach the rule: an omitted\n"
            "spec.messaging is answered by the required-properties list instead, which\n"
            "pins nothing about the XOR."
        ),
        name="neutron-invalid-messaging-neither",
        messaging="  messaging: {}",
    ),
    Fixture(
        filename="06-messaging-tls-without-cabundle-name.yaml",
        comment=(
            "spec.messaging.tls with an unnamed CA bundle Secret has nothing to verify\n"
            "the broker against. The schema answers: caBundleSecretRef is a required\n"
            "property of the TLS block and its name carries the MinLength=1 marker of\n"
            "the shared SecretRefSpec, so the empty name is rejected before the\n"
            "webhook's field.Required twin runs."
        ),
        name="neutron-invalid-messaging-tls",
        messaging=(
            "  messaging:\n"
            "    clusterRef:\n"
            "      name: openstack-rabbitmq\n"
            "    tls:\n"
            "      caBundleSecretRef:\n"
            '        name: ""'
        ),
    ),
    Fixture(
        filename="07-ovn-centralref-name-empty.yaml",
        comment=(
            "spec.ovn.centralRef.name empty violates the MinLength=1 marker on\n"
            "OVNCentralRef, which the API server answers before the webhook's\n"
            "field.Required twin runs. The ML2/OVN mechanism driver writes the logical\n"
            "network model into the Northbound database of the named OVNCentral, so a\n"
            "Neutron without one has nothing to program."
        ),
        name="neutron-invalid-ovn-centralref",
        ovn=(
            "  ovn:\n"
            "    centralRef:\n"
            '      name: ""'
        ),
    ),
    Fixture(
        filename="08-ovndbsync-schedule-invalid.yaml",
        comment=(
            "spec.ovnDBSync.schedule outside the cron grammar is rejected by the\n"
            "validating webhook alone. The field carries no CRD pattern on purpose: the\n"
            "accepted grammar includes descriptors such as @daily, which no regex\n"
            "expresses without also rejecting valid expressions, so\n"
            "validation.CronSchedule is the sole gate. The value carries two fields\n"
            "where five are expected, so it is rejected at admission rather than by\n"
            "the CronJob create the reconciler would otherwise attempt."
        ),
        name="neutron-invalid-ovndbsync-schedule",
        extra=(
            "  ovnDBSync:\n"
            '    schedule: "x y"\n'
        ),
    ),
    Fixture(
        filename="09-ovndbsync-syncmode-invalid.yaml",
        comment=(
            "spec.ovnDBSync.syncMode outside the CRD enum (log, repair) is answered by\n"
            "the schema. The two values are the two modes\n"
            "neutron-ovn-db-sync-util has, so a third names no behaviour the CronJob\n"
            "could run."
        ),
        name="neutron-invalid-ovndbsync-syncmode",
        extra=(
            "  ovnDBSync:\n"
            "    syncMode: wipe\n"
        ),
    ),
    Fixture(
        filename="10-extraconfig-rejected-owned-key.yaml",
        comment=(
            "spec.extraConfig setting [ovn] ovn_nb_connection is rejected by the\n"
            "validating webhook: extraConfig is a preserve-unknown-fields map, so CEL\n"
            "cannot constrain its keys and admission is the only gate. The key is\n"
            "Rejected rather than merely owned because the connection string is\n"
            "resolved from spec.ovn.centralRef, and another address points the\n"
            "mechanism driver at a logical model this Neutron does not own."
        ),
        name="neutron-invalid-extraconfig-owned",
        extra=(
            "  extraConfig:\n"
            "    ovn:\n"
            '      ovn_nb_connection: "tcp:1.2.3.4:6641"\n'
        ),
    ),
    Fixture(
        filename="11-extraconfig-unknown-option.yaml",
        comment=(
            "spec.extraConfig setting an unknown option in a known section is rejected\n"
            "by the validating webhook against the embedded neutron 2026.1 option\n"
            "catalog. [DEFAULT] is a section the catalog carries, so the rejection is\n"
            "the unknown-option one rather than the unknown-section one."
        ),
        name="neutron-invalid-extraconfig-option",
        extra=(
            "  extraConfig:\n"
            "    DEFAULT:\n"
            '      no_such_option: "1"\n'
        ),
    ),
    Fixture(
        filename="12-name-too-long.yaml",
        comment=(
            "A metadata.name of 41 characters is rejected by the validating webhook\n"
            "alone. The bound is 40: the sync CronJob is named {name}-ovn-db-sync, 12\n"
            "characters on top of the CR name, against the 52-character cap Kubernetes\n"
            "puts on a CronJob name. The name is a valid DNS-1123 subdomain apart from\n"
            "its length, so the bound is the only rule it breaks. The rule runs in\n"
            "ValidateCreate only, so the finalizer-removal update never trips over it."
        ),
        name="neutron-invalid-name-past-the-40-char-cap",
    ),
    Fixture(
        filename="13-targetclusterref-empty-name.yaml",
        comment=(
            "spec.targetClusterRef.name empty violates the MinLength=1 marker on the\n"
            "shared TargetClusterRefSpec. An unnamed target names no registered\n"
            "cluster, so the operator would have nowhere to place the CR's children.\n"
            "The webhook repeats it via validation.TargetClusterRef, but the schema\n"
            "answers first."
        ),
        name="neutron-invalid-targetclusterref",
        extra=(
            "  targetClusterRef:\n"
            '    name: ""\n'
        ),
    ),
    Fixture(
        filename="14-nova-serviceuser-secretref-name-empty.yaml",
        comment=(
            "spec.nova.serviceUser.secretRef.name empty violates the MinLength=1 marker\n"
            "on the shared SecretRefSpec (internal/common/types/types.go), which the API\n"
            "server answers before the webhook's field.Required twin runs. The Secret\n"
            "carries the password Neutron notifies Nova with, so an unnamed one leaves\n"
            "the notifier unable to call os-server-external-events at all."
        ),
        name="neutron-invalid-nova-secretref",
        extra=(
            "  nova:\n"
            "    serviceUser:\n"
            "      secretRef:\n"
            '        name: ""\n'
        ),
    ),
    Fixture(
        filename="15-deployment-nodeselector-invalid-key.yaml",
        comment=(
            "spec.deployment.nodeSelector with the key \"bad key\" is not a qualified label\n"
            "name. The schema admits any string key on the map, so the validating\n"
            "webhook (validation.NodeSelectorLabels) is the only gate before the\n"
            "rendered pod template reaches the API server and is refused there."
        ),
        name="neutron-invalid-nodeselector",
        extra=(
            "  deployment:\n"
            "    nodeSelector:\n"
            '      "bad key": x\n'
        ),
    ),
    Fixture(
        filename="16-jobs-resources-request-above-limit.yaml",
        comment=(
            "A spec.jobs.resources memory request above its limit is rejected by the\n"
            "validating webhook alone (validation.RequestsWithinLimits):\n"
            "ResourceRequirements is an embedded upstream type carrying no cross-field\n"
            "marker, so admission is the only gate before the rendered Job and CronJob\n"
            "pod templates reach the API server and are refused there."
        ),
        name="neutron-invalid-jobs-resources",
        extra=(
            "  jobs:\n"
            "    resources:\n"
            "      requests:\n"
            "        memory: 1Gi\n"
            "      limits:\n"
            "        memory: 512Mi\n"
        ),
    ),
    Fixture(
        filename="17-deployment-toleration-empty-key-equal.yaml",
        comment=(
            "spec.deployment.tolerations[0] with no key and the operator Equal: an empty\n"
            "key only means \"match all keys\" with Exists. The schema has no rule for it\n"
            "on the embedded upstream Toleration, so the validating webhook\n"
            "(validation.Tolerations) is the only gate before the rendered pod template\n"
            "reaches the API server and is refused there."
        ),
        name="neutron-invalid-toleration",
        extra=(
            "  deployment:\n"
            "    tolerations:\n"
            "    - operator: Equal\n"
            "      value: x\n"
        ),
    ),
    Fixture(
        filename="18-autoscaling-cpu-request-zero.yaml",
        comment=(
            "spec.deployment.resources.requests.cpu names a CPU request of zero while\n"
            "spec.autoscaling sets targetCPUUtilization. The HorizontalPodAutoscaler\n"
            "divides the pods' usage by the sum of their containers' requests, so a zero\n"
            "request fails the metric or inflates it. A resource.Quantity floor has no\n"
            "marker, so the validating webhook (validation.AutoscalingTargetRequests)\n"
            "answers."
        ),
        name="neutron-invalid-autoscaling-request",
        extra=(
            "  deployment:\n"
            "    resources:\n"
            "      requests:\n"
            '        cpu: "0"\n'
            "  autoscaling:\n"
            "    minReplicas: 1\n"
            "    maxReplicas: 5\n"
            "    targetCPUUtilization: 80\n"
        ),
    ),
    Fixture(
        filename="19-workers-topologyspread-forbidden.yaml",
        comment=(
            "spec.workers.deployment.topologySpreadConstraints carries one hostname\n"
            "constraint. The operator projects the periodic-workers and\n"
            "ovn-maintenance-worker Deployments from this block, each with its own pod\n"
            "selector, so no constraint set here names the selector of both. The\n"
            "validating webhook forbids a non-empty list; the schema has no rule for it."
        ),
        name="neutron-invalid-worker-spread",
        extra=(
            "  workers:\n"
            "    deployment:\n"
            "      topologySpreadConstraints:\n"
            "      - maxSkew: 1\n"
            "        topologyKey: kubernetes.io/hostname\n"
            "        whenUnsatisfiable: ScheduleAnyway\n"
            "        labelSelector:\n"
            "          matchLabels:\n"
            "            app.kubernetes.io/name: neutron\n"
            "            app.kubernetes.io/component: periodic-workers\n"
        ),
    ),
    Fixture(
        filename="20-autoscaling-behavior-window-above-max.yaml",
        comment=(
            "spec.autoscaling.behavior.scaleDown.stabilizationWindowSeconds above 3600\n"
            "is rejected by the validating webhook alone. The embedded autoscaling/v2\n"
            "type carries no kubebuilder bounds, so the schema admits it and the API\n"
            "server would refuse the HPA only when the operator applies it, as a\n"
            "reconcile error. The webhook mirrors the autoscaling/v2 bound instead."
        ),
        name="neutron-invalid-autoscaling-behavior",
        extra=(
            "  autoscaling:\n"
            "    minReplicas: 1\n"
            "    maxReplicas: 3\n"
            "    targetCPUUtilization: 80\n"
            "    behavior:\n"
            "      scaleDown:\n"
            "        stabilizationWindowSeconds: 3601\n"
        ),
    ),
    Fixture(
        filename="21-autoscaling-memory-target-unreachable.yaml",
        comment=(
            "spec.autoscaling.targetMemoryUtilization of 150 with no resources block is\n"
            "rejected by the validating webhook alone. A container whose block names no\n"
            "memory renders the same figure as request and limit, so the API pod can\n"
            "never use more than 100% of its memory request and the HPA would never\n"
            "scale out. The schema admits any target of at least 1, so the reachability\n"
            "rule is the only one broken."
        ),
        name="neutron-invalid-autoscaling-memory",
        extra=(
            "  autoscaling:\n"
            "    minReplicas: 1\n"
            "    maxReplicas: 3\n"
            "    targetMemoryUtilization: 150\n"
        ),
    ),
    Fixture(
        filename="22-vertical-autoscaling-beside-autoscaling.yaml",
        comment=(
            "spec.deployment.verticalAutoscaling beside spec.autoscaling violates the CEL\n"
            "rule on the spec root; the webhook mirrors it. Every HPA scales on the\n"
            "utilization a VPA changes, so the two are rejected on one Deployment. The API\n"
            "server reports the rule at spec, with the block's path in the message."
        ),
        name="neutron-vpa-beside-autoscaling",
        extra=(
            "  deployment:\n"
            "    verticalAutoscaling:\n"
            "      updateMode: \"Off\"\n"
            "  autoscaling:\n"
            "    minReplicas: 1\n"
            "    maxReplicas: 3\n"
            "    targetCPUUtilization: 80\n"
        ),
    ),
    Fixture(
        filename="23-vertical-autoscaling-foreign-resource.yaml",
        comment=(
            "spec.deployment.verticalAutoscaling.minAllowed naming ephemeral-storage\n"
            "violates the CEL rule on VerticalAutoscalingSpec; the webhook mirrors it. The\n"
            "VPA the operator writes controls cpu and memory only."
        ),
        name="neutron-vpa-foreign-resource",
        extra=(
            "  deployment:\n"
            "    verticalAutoscaling:\n"
            "      updateMode: \"Off\"\n"
            "      minAllowed:\n"
            "        ephemeral-storage: 1Gi\n"
        ),
    ),
    Fixture(
        filename="24-vertical-autoscaling-min-above-max.yaml",
        comment=(
            "spec.deployment.verticalAutoscaling.minAllowed.cpu above maxAllowed.cpu is\n"
            "rejected by the validating webhook alone: CEL cannot compare quantities across\n"
            "two maps."
        ),
        name="neutron-vpa-min-above-max",
        extra=(
            "  deployment:\n"
            "    verticalAutoscaling:\n"
            "      updateMode: \"Off\"\n"
            "      minAllowed:\n"
            "        cpu: \"2\"\n"
            "      maxAllowed:\n"
            "        cpu: \"1\"\n"
        ),
    ),
    Fixture(
        filename="25-vertical-autoscaling-update-mode.yaml",
        comment=(
            "spec.deployment.verticalAutoscaling.updateMode outside Off, Initial,\n"
            "Recreate, InPlaceOrRecreate and Auto violates the Enum marker; the webhook\n"
            "mirrors it."
        ),
        name="neutron-vpa-update-mode",
        extra=(
            "  deployment:\n"
            "    verticalAutoscaling:\n"
            "      updateMode: Sometimes\n"
        ),
    ),
    Fixture(
        filename="26-vertical-autoscaling-min-replicas-zero.yaml",
        comment=(
            "spec.deployment.verticalAutoscaling.minReplicas of zero violates the Minimum=1\n"
            "marker; the webhook mirrors it."
        ),
        name="neutron-vpa-min-replicas-zero",
        extra=(
            "  deployment:\n"
            "    verticalAutoscaling:\n"
            "      updateMode: Auto\n"
            "      minReplicas: 0\n"
        ),
    ),
    Fixture(
        filename="27-openstackrelease-below-floor.yaml",
        comment=(
            "spec.openStackRelease below the 2026.1 release floor passes the CRD pattern\n"
            "and is rejected by the validating webhook (validation.OpenStackReleaseFloor)."
        ),
        name="neutron-invalid-release-floor",
        release="2025.2",
    ),
    Fixture(
        filename="28-pdb-both-set.yaml",
        comment=(
            "spec.podDisruptionBudget sets both minAvailable and maxUnavailable. The CEL\n"
            "rule on the shared PodDisruptionBudgetSpec answers first with \"exactly one\n"
            "of minAvailable or maxUnavailable must be set\"; the webhook mirrors it\n"
            "(validation.PodDisruptionBudgetValues)."
        ),
        name="neutron-invalid-pdb-both-set",
        extra=(
            "  podDisruptionBudget:\n"
            "    minAvailable: 1\n"
            "    maxUnavailable: 1\n"
        ),
    ),
    Fixture(
        filename="29-pdb-malformed-value.yaml",
        comment=(
            "spec.podDisruptionBudget.maxUnavailable of \"half\" is neither an integer nor a\n"
            "percentage. The int-or-string schema admits any string, so the validating\n"
            "webhook answers (validation.PodDisruptionBudgetValues) with \"must be a\n"
            "non-negative integer or a percentage from 0% to 100%\"."
        ),
        name="neutron-invalid-pdb-malformed-value",
        extra=(
            "  podDisruptionBudget:\n"
            "    maxUnavailable: \"half\"\n"
        ),
    ),
    Fixture(
        filename="30-pdb-blocks-drain.yaml",
        comment=(
            "spec.podDisruptionBudget.minAvailable of 3 at three API replicas allows no\n"
            "voluntary eviction, so a node drain could not evict an API pod. CEL cannot\n"
            "compare the budget with the replica count, so the validating webhook\n"
            "answers (validation.PodDisruptionBudgetEvictable) with \"allows no voluntary\n"
            "eviction\"."
        ),
        name="neutron-invalid-pdb-blocks-drain",
        extra=(
            "  deployment:\n"
            "    replicas: 3\n"
            "  podDisruptionBudget:\n"
            "    minAvailable: 3\n"
        ),
    ),
    Fixture(
        filename="31-mtu-below-minimum.yaml",
        comment=(
            "spec.mtu.physicalNetwork of 67 is below the Minimum=68 marker, the\n"
            "smallest MTU IPv4 requires every link to carry. The schema answers."
        ),
        name="neutron-invalid-mtu-below-minimum",
        extra=(
            "  mtu:\n"
            "    physicalNetwork: 67\n"
        ),
    ),
    Fixture(
        filename="32-bgp-below-2026-2.yaml",
        comment=(
            "spec.bgp on 2026.1, with both spec.mtu fields set, is rejected by the\n"
            "validating webhook (webhook-only, ValidateBGPRelease): neutron 28 ships\n"
            "no ovn-bgp service plugin."
        ),
        name="neutron-invalid-bgp-below-2026-2",
        extra=BGP_MTU,
    ),
    Fixture(
        filename="33-bgp-without-mtu.yaml",
        comment=(
            "spec.bgp on 2026.2 without spec.mtu is rejected by the validating webhook\n"
            "(webhook-only): the fabric contract fixes both MTUs, so both fields are\n"
            "required while the block is set."
        ),
        name="neutron-invalid-bgp-without-mtu",
        release=BGP_RELEASE,
        image=BGP_IMAGE,
        extra=(
            "  bgp: {}\n"
        ),
    ),
    Fixture(
        filename="34-bgp-vrf-ids-equal.yaml",
        comment=(
            "spec.bgp on 2026.2 with both VRF ids at 10 is rejected by the validating\n"
            "webhook (webhook-only): one VRF cannot both announce the provider routes\n"
            "and learn the leaf defaults."
        ),
        name="neutron-invalid-bgp-vrf-ids-equal",
        release=BGP_RELEASE,
        image=BGP_IMAGE,
        extra=(
            "  bgp:\n"
            "    mainRouterVRFID: 10\n"
            "    chassisRouterVRFID: 10\n"
            "  mtu:\n"
            "    physicalNetwork: 1460\n"
            "    nodeNetwork: 1500\n"
        ),
    ),
)


def main() -> int:
    check = "--check" in sys.argv[1:]
    here = Path(__file__).resolve().parent
    drift = False

    for fixture in FIXTURES:
        target = here / fixture.filename
        content = fixture.render()
        if check:
            on_disk = target.read_text(encoding="utf-8") if target.exists() else None
            if on_disk != content:
                print(f"DRIFT: {fixture.filename}")
                drift = True
        else:
            target.write_text(content, encoding="utf-8")
            print(f"wrote {fixture.filename}")

    # Orphan sweep (both directions): a fixture file on disk that is not
    # declared in FIXTURES is drift too.
    declared = {fixture.filename for fixture in FIXTURES}
    for path in sorted(here.iterdir()):
        if not _FIXTURE_FILENAME_PATTERN.match(path.name):
            continue
        if path.name in declared:
            continue
        if check:
            print(f"DRIFT: orphan fixture {path.name} not declared in FIXTURES")
            drift = True
        else:
            path.unlink()
            print(f"removed orphan {path.name}")

    if check and drift:
        print("run `python3 tests/e2e/neutron/invalid-cr/_generate.py` to regenerate")
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
