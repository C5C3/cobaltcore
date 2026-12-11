#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
#
# SPDX-License-Identifier: Apache-2.0
"""Generator for the horizon invalid-CR Chainsaw fixtures.

Single source of truth for the minimal valid Horizon CR scaffold used by
every ``invalid-cr`` rejection test, mirroring
``tests/e2e/keystone/invalid-cr/_generate.py``. Each fixture mutates exactly
one aspect of the canonical scaffold so the surrounding CR passes schema
validation for every rule OTHER than the one under test, ensuring the
admission error is attributable to that single field.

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

# Canonical valid Horizon CR scaffold. Any future required field on
# HorizonSpec must be added below AND verified against every fixture.
# Placeholders: {name} CR name, {image} image block body, {cache} cache
# block body, {endpoint} keystoneEndpoint value, {secret_key_name}
# secretKeyRef name, {extra} trailing spec additions.
SCAFFOLD = """\
apiVersion: horizon.openstack.c5c3.io/v1alpha1
kind: Horizon
metadata:
  name: {name}
  namespace: openstack
spec:
  deployment:
{deployment}
  image:
{image}
  cache:
{cache}
  keystoneEndpoint: {endpoint}
  secretKeyRef:
    name: {secret_key_name}
    key: secret-key
{extra}"""

VALID_DEPLOYMENT = "    replicas: 1"

VALID_IMAGE = """\
    repository: ghcr.io/c5c3/horizon
    tag: "2026.1\""""

# Image whose tag names 2025.2, a release below the 2026.1 floor.
IMAGE_TAG_BELOW_FLOOR = """\
    repository: ghcr.io/c5c3/horizon
    tag: "2025.2\""""

VALID_CACHE = """\
    clusterRef:
      name: openstack-memcached"""

VALID_ENDPOINT = "http://keystone.openstack.svc.cluster.local:5000/v3"


@dataclass(frozen=True)
class Fixture:
    """One generated rejection fixture."""

    filename: str
    comment: str
    name: str
    deployment: str = VALID_DEPLOYMENT
    image: str = VALID_IMAGE
    cache: str = VALID_CACHE
    endpoint: str = VALID_ENDPOINT
    secret_key_name: str = "horizon-secret-key"
    extra: str = ""

    def render(self) -> str:
        body = SCAFFOLD.format(
            name=self.name,
            deployment=self.deployment,
            image=self.image,
            cache=self.cache,
            endpoint=self.endpoint,
            secret_key_name=self.secret_key_name,
            extra=self.extra,
        )
        comment_lines = "".join(f"# {line}\n" for line in self.comment.splitlines())
        return LICENSE_HEADER + comment_lines + body


FIXTURES: tuple[Fixture, ...] = (
    Fixture(
        filename="00-image-neither-tag-nor-digest.yaml",
        comment="spec.image with neither tag nor digest violates the ImageSpec CEL rule.",
        name="horizon-invalid-image-neither",
        image="    repository: ghcr.io/c5c3/horizon",
    ),
    Fixture(
        filename="01-bad-keystone-endpoint.yaml",
        comment="spec.keystoneEndpoint with a non-http(s) scheme violates the CRD pattern.",
        name="horizon-invalid-endpoint",
        endpoint="ldap://keystone.openstack.svc:389",
    ),
    Fixture(
        filename="02-cache-both-modes.yaml",
        comment="spec.cache with both clusterRef and servers violates the CacheSpec XOR CEL rule.",
        name="horizon-invalid-cache-both",
        cache=(
            "    clusterRef:\n"
            "      name: openstack-memcached\n"
            "    servers:\n"
            "    - memcached-0:11211"
        ),
    ),
    Fixture(
        filename="03-empty-secret-key-name.yaml",
        comment="spec.secretKeyRef.name empty violates the SecretRefSpec MinLength marker.",
        name="horizon-invalid-secret-name",
        secret_key_name='""',
    ),
    Fixture(
        filename="04-autoscaling-min-above-max.yaml",
        comment="spec.autoscaling.minReplicas above maxReplicas violates the AutoscalingSpec CEL rule.",
        name="horizon-invalid-autoscaling",
        extra=(
            "  autoscaling:\n"
            "    minReplicas: 5\n"
            "    maxReplicas: 2\n"
            "    targetCPUUtilization: 80\n"
        ),
    ),
    Fixture(
        filename="05-gateway-empty-hostname.yaml",
        comment="spec.gateway without a hostname violates the GatewaySpec MinLength marker.",
        name="horizon-invalid-gateway",
        extra=(
            "  gateway:\n"
            "    parentRef:\n"
            "      name: openstack-gw\n"
            '    hostname: ""\n'
        ),
    ),
    Fixture(
        filename="06-secret-key-in-extraconfig.yaml",
        comment=(
            "SECRET_KEY in spec.extraConfig is rejected by the validating webhook —\n"
            "the key material is env-var-injected and must never enter the ConfigMap."
        ),
        name="horizon-invalid-extraconfig",
        extra=(
            "  extraConfig:\n"
            '    SECRET_KEY: "leaked"\n'
        ),
    ),
    Fixture(
        filename="07-websso-initial-choice-unknown.yaml",
        comment=(
            "spec.websso.initialChoice naming no declared choice violates the\n"
            "WebSSOSpec CEL rule (and the webhook mirrors it)."
        ),
        name="horizon-invalid-websso-initial",
        extra=(
            "  websso:\n"
            "    enabled: true\n"
            "    choices:\n"
            "    - id: credentials\n"
            "      label: Keystone Credentials\n"
            "    initialChoice: not-a-choice\n"
        ),
    ),
    Fixture(
        filename="08-websso-idp-mapping-unknown-key.yaml",
        comment=(
            "spec.websso.idpMapping keyed on an undeclared choice violates the\n"
            "WebSSOSpec CEL rule: the login form would offer no way to reach it."
        ),
        name="horizon-invalid-websso-mapping",
        extra=(
            "  websso:\n"
            "    enabled: true\n"
            "    choices:\n"
            "    - id: credentials\n"
            "      label: Keystone Credentials\n"
            "    idpMapping:\n"
            "      keycloak_openid:\n"
            "        identityProvider: keycloak\n"
            "        protocol: openid\n"
        ),
    ),
    Fixture(
        filename="09-websso-enabled-without-choices.yaml",
        comment=(
            "spec.websso.enabled with no choices violates the WebSSOSpec CEL rule:\n"
            "the login form would render an empty authentication-method dropdown."
        ),
        name="horizon-invalid-websso-empty",
        extra=(
            "  websso:\n"
            "    enabled: true\n"
        ),
    ),
    Fixture(
        filename="10-multidomain-dropdown-without-choices.yaml",
        comment=(
            "spec.multiDomain.domainDropdown without domainChoices violates the\n"
            "MultiDomainSpec CEL rule: the login form would render an empty select."
        ),
        name="horizon-invalid-multidomain",
        extra=(
            "  multiDomain:\n"
            "    enabled: true\n"
            "    domainDropdown: true\n"
        ),
    ),
    Fixture(
        filename="11-targetclusterref-empty-name.yaml",
        comment=(
            "spec.targetClusterRef.name empty violates the TargetClusterRefSpec\n"
            "MinLength marker: an unnamed target names no registered cluster."
        ),
        name="horizon-invalid-targetclusterref",
        extra=(
            "  targetClusterRef:\n"
            '    name: ""\n'
        ),
    ),
    Fixture(
        filename="12-deployment-nodeselector-invalid-key.yaml",
        comment=(
            "spec.deployment.nodeSelector with the key \"bad key\" is not a qualified label\n"
            "name. The schema admits any string key on the map, so the validating\n"
            "webhook (validation.NodeSelectorLabels) is the only gate before the\n"
            "rendered pod template reaches the API server and is refused there."
        ),
        name="horizon-invalid-nodeselector",
        deployment=(
            "    replicas: 1\n"
            "    nodeSelector:\n"
            '      "bad key": x'
        ),
    ),
    Fixture(
        filename="13-deployment-toleration-empty-key-equal.yaml",
        comment=(
            "spec.deployment.tolerations[0] with no key and the operator Equal: an empty\n"
            "key only means \"match all keys\" with Exists. The schema has no rule for it\n"
            "on the embedded upstream Toleration, so the validating webhook\n"
            "(validation.Tolerations) is the only gate before the rendered pod template\n"
            "reaches the API server and is refused there."
        ),
        name="horizon-invalid-toleration",
        deployment=(
            "    replicas: 1\n"
            "    tolerations:\n"
            "    - operator: Equal\n"
            "      value: x"
        ),
    ),
    Fixture(
        filename="14-autoscaling-cpu-request-zero.yaml",
        comment=(
            "spec.deployment.resources.requests.cpu names a CPU request of zero while\n"
            "spec.autoscaling sets targetCPUUtilization. The HorizontalPodAutoscaler\n"
            "divides the pods' usage by the sum of their containers' requests, so a zero\n"
            "request fails the metric or inflates it. A resource.Quantity floor has no\n"
            "marker, so the validating webhook (validation.AutoscalingTargetRequests)\n"
            "answers."
        ),
        name="horizon-invalid-autoscaling-request",
        deployment=(
            "    replicas: 1\n"
            "    resources:\n"
            "      requests:\n"
            '        cpu: "0"'
        ),
        extra=(
            "  autoscaling:\n"
            "    minReplicas: 1\n"
            "    maxReplicas: 5\n"
            "    targetCPUUtilization: 80\n"
        ),
    ),
    Fixture(
        filename="15-autoscaling-behavior-window-above-max.yaml",
        comment=(
            "spec.autoscaling.behavior.scaleDown.stabilizationWindowSeconds above 3600\n"
            "is rejected by the validating webhook alone. The embedded autoscaling/v2\n"
            "type carries no kubebuilder bounds, so the schema admits it and the API\n"
            "server would refuse the HPA only when the operator applies it, as a\n"
            "reconcile error. The webhook mirrors the autoscaling/v2 bound instead."
        ),
        name="horizon-invalid-autoscaling-behavior",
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
        filename="16-autoscaling-memory-target-unreachable.yaml",
        comment=(
            "spec.autoscaling.targetMemoryUtilization of 150 with no resources block is\n"
            "rejected by the validating webhook alone. A container whose block names no\n"
            "memory renders the same figure as request and limit, so the API pod can\n"
            "never use more than 100% of its memory request and the HPA would never\n"
            "scale out. The schema admits any target of at least 1, so the reachability\n"
            "rule is the only one broken."
        ),
        name="horizon-invalid-autoscaling-memory-target",
        extra=(
            "  autoscaling:\n"
            "    minReplicas: 1\n"
            "    maxReplicas: 3\n"
            "    targetMemoryUtilization: 150\n"
        ),
    ),
    Fixture(
        filename="17-vertical-autoscaling-beside-autoscaling.yaml",
        comment=(
            "spec.deployment.verticalAutoscaling beside spec.autoscaling violates the CEL\n"
            "rule on the spec root; the webhook mirrors it. Every HPA scales on the\n"
            "utilization a VPA changes, so the two are rejected on one Deployment. The API\n"
            "server reports the rule at spec, with the block's path in the message."
        ),
        name="horizon-vpa-beside-autoscaling",
        deployment=(
            "    replicas: 1\n"
            "    verticalAutoscaling:\n"
            "      updateMode: \"Off\""
        ),
        extra=(
            "  autoscaling:\n"
            "    minReplicas: 1\n"
            "    maxReplicas: 3\n"
            "    targetCPUUtilization: 80\n"
        ),
    ),
    Fixture(
        filename="18-vertical-autoscaling-foreign-resource.yaml",
        comment=(
            "spec.deployment.verticalAutoscaling.minAllowed naming ephemeral-storage\n"
            "violates the CEL rule on VerticalAutoscalingSpec; the webhook mirrors it. The\n"
            "VPA the operator writes controls cpu and memory only."
        ),
        name="horizon-vpa-foreign-resource",
        deployment=(
            "    replicas: 1\n"
            "    verticalAutoscaling:\n"
            "      updateMode: \"Off\"\n"
            "      minAllowed:\n"
            "        ephemeral-storage: 1Gi"
        ),
    ),
    Fixture(
        filename="19-vertical-autoscaling-min-above-max.yaml",
        comment=(
            "spec.deployment.verticalAutoscaling.minAllowed.cpu above maxAllowed.cpu is\n"
            "rejected by the validating webhook alone: CEL cannot compare quantities across\n"
            "two maps."
        ),
        name="horizon-vpa-min-above-max",
        deployment=(
            "    replicas: 1\n"
            "    verticalAutoscaling:\n"
            "      updateMode: \"Off\"\n"
            "      minAllowed:\n"
            "        cpu: \"2\"\n"
            "      maxAllowed:\n"
            "        cpu: \"1\""
        ),
    ),
    Fixture(
        filename="20-vertical-autoscaling-update-mode.yaml",
        comment=(
            "spec.deployment.verticalAutoscaling.updateMode outside Off, Initial,\n"
            "Recreate, InPlaceOrRecreate and Auto violates the Enum marker; the webhook\n"
            "mirrors it."
        ),
        name="horizon-vpa-update-mode",
        deployment=(
            "    replicas: 1\n"
            "    verticalAutoscaling:\n"
            "      updateMode: Sometimes"
        ),
    ),
    Fixture(
        filename="21-vertical-autoscaling-min-replicas-zero.yaml",
        comment=(
            "spec.deployment.verticalAutoscaling.minReplicas of zero violates the Minimum=1\n"
            "marker; the webhook mirrors it."
        ),
        name="horizon-vpa-min-replicas-zero",
        deployment=(
            "    replicas: 1\n"
            "    verticalAutoscaling:\n"
            "      updateMode: Auto\n"
            "      minReplicas: 0"
        ),
    ),
    Fixture(
        filename="22-image-tag-below-floor.yaml",
        comment=(
            "spec.image.tag naming 2025.2, below the 2026.1 release floor, passes the CRD\n"
            "tag pattern and is rejected by the validating webhook\n"
            "(validation.OpenStackReleaseFloor)."
        ),
        name="horizon-invalid-image-tag-below-floor",
        image=IMAGE_TAG_BELOW_FLOOR,
    ),
    Fixture(
        filename="23-pdb-both-set.yaml",
        comment=(
            "spec.podDisruptionBudget sets both minAvailable and maxUnavailable. The CEL\n"
            "rule on the shared PodDisruptionBudgetSpec answers first with \"exactly one\n"
            "of minAvailable or maxUnavailable must be set\"; the webhook mirrors it\n"
            "(validation.PodDisruptionBudgetValues)."
        ),
        name="horizon-invalid-pdb-both-set",
        extra=(
            "  podDisruptionBudget:\n"
            "    minAvailable: 1\n"
            "    maxUnavailable: 1\n"
        ),
    ),
    Fixture(
        filename="24-pdb-malformed-value.yaml",
        comment=(
            "spec.podDisruptionBudget.maxUnavailable of \"half\" is neither an integer nor a\n"
            "percentage. The int-or-string schema admits any string, so the validating\n"
            "webhook answers (validation.PodDisruptionBudgetValues) with \"must be a\n"
            "non-negative integer or a percentage from 0% to 100%\"."
        ),
        name="horizon-invalid-pdb-malformed-value",
        extra=(
            "  podDisruptionBudget:\n"
            "    maxUnavailable: \"half\"\n"
        ),
    ),
    Fixture(
        filename="25-pdb-blocks-drain.yaml",
        comment=(
            "spec.podDisruptionBudget.minAvailable of 3 at three API replicas allows no\n"
            "voluntary eviction, so a node drain could not evict an API pod. CEL cannot\n"
            "compare the budget with the replica count, so the validating webhook\n"
            "answers (validation.PodDisruptionBudgetEvictable) with \"allows no voluntary\n"
            "eviction\"."
        ),
        name="horizon-invalid-pdb-blocks-drain",
        deployment="    replicas: 3",
        extra=(
            "  podDisruptionBudget:\n"
            "    minAvailable: 3\n"
        ),
    ),
    Fixture(
        filename="26-session-backend-unknown.yaml",
        comment=(
            "spec.session.backend of Database is outside the SessionBackend Enum marker,\n"
            "so the schema answers with \"Unsupported value\" before the webhook twin\n"
            "(ValidateSession)."
        ),
        name="horizon-invalid-session-backend-unknown",
        extra=(
            "  session:\n"
            "    backend: Database\n"
        ),
    ),
    Fixture(
        filename="27-session-extraconfig-session-engine.yaml",
        comment=(
            "spec.extraConfig.SESSION_ENGINE beside a spec.session block would win the\n"
            "render-time merge and silently drop the block, with either backend. CEL\n"
            "cannot see extraConfig, so the validating webhook answers (webhook-only)."
        ),
        name="horizon-invalid-session-extraconfig-session-engine",
        extra=(
            "  session:\n"
            "    backend: SignedCookies\n"
            "  extraConfig:\n"
            '    SESSION_ENGINE: "django.contrib.sessions.backends.cache"\n'
        ),
    ),
    Fixture(
        filename="28-session-cache-extraconfig-caches.yaml",
        comment=(
            "spec.extraConfig.CACHES while spec.session.backend is Cache would replace the\n"
            "operator's CACHES whole and drop the \"sessions\" alias that holds the\n"
            "sessions. The validating webhook answers (webhook-only)."
        ),
        name="horizon-invalid-session-cache-extraconfig-caches",
        extra=(
            "  session:\n"
            "    backend: Cache\n"
            "  extraConfig:\n"
            "    CACHES:\n"
            "      default:\n"
            "        BACKEND: django.core.cache.backends.locmem.LocMemCache\n"
        ),
    ),
    Fixture(
        filename="29-session-cache-extraconfig-session-cache-alias.yaml",
        comment=(
            "spec.extraConfig.SESSION_CACHE_ALIAS while spec.session.backend is Cache would\n"
            "win the render-time merge over the \"sessions\" alias the block renders. The\n"
            "validating webhook answers (webhook-only)."
        ),
        name="horizon-invalid-session-extraconfig-cache-alias",
        extra=(
            "  session:\n"
            "    backend: Cache\n"
            "  extraConfig:\n"
            '    SESSION_CACHE_ALIAS: "default"\n'
        ),
    ),
    Fixture(
        filename="30-session-cache-backend-not-shared.yaml",
        comment=(
            "spec.session.backend Cache on the per-process LocMemCache backend could not\n"
            "hold a session across uWSGI processes and replicas. The validating webhook\n"
            "answers (webhook-only) with \"requires the cache backend\"."
        ),
        name="horizon-invalid-session-cache-backend-not-shared",
        cache=(
            "    clusterRef:\n"
            "      name: openstack-memcached\n"
            "    backend: django.core.cache.backends.locmem.LocMemCache"
        ),
        extra=(
            "  session:\n"
            "    backend: Cache\n"
        ),
    ),
    Fixture(
        filename="31-uwsgi-processes-zero.yaml",
        comment=(
            "spec.uwsgi.processes: 0 is below the Minimum=1 marker on UWSGISpec. The schema\n"
            "answers; the validating webhook twin rejects only a negative count, since the\n"
            "typed object carries an unset count as zero."
        ),
        name="horizon-invalid-uwsgi-processes-zero",
        extra=(
            "  uwsgi:\n"
            "    processes: 0\n"
        ),
    ),
    Fixture(
        filename="32-uwsgi-threads-zero.yaml",
        comment=(
            "spec.uwsgi.threads: 0 is below the Minimum=1 marker on UWSGISpec. The schema\n"
            "answers; the validating webhook twin rejects only a negative count, since the\n"
            "typed object carries an unset count as zero."
        ),
        name="horizon-invalid-uwsgi-threads-zero",
        extra=(
            "  uwsgi:\n"
            "    threads: 0\n"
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
        print("run `python3 tests/e2e/horizon/invalid-cr/_generate.py` to regenerate")
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
