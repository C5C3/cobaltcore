---
title: Keystone Operator NetworkPolicy
quadrant: operator
---

# Keystone Operator NetworkPolicy

Reference documentation for the chart-level NetworkPolicy that restricts the
egress and ingress of the keystone-operator pod itself. This is
distinct from the per-CR NetworkPolicy emitted by
[`reconcileNetworkPolicy`](./keystone-reconciler.md#sub-reconciler-contracts), which protects Keystone API pods rendered *from* a `Keystone` CR.

- **Scope:** the operator Deployment pod selected by
  `operator-library.selectorLabels`.
- **Chart:** `operators/keystone/helm/keystone-operator`.
- **Template:** `templates/networkpolicy.yaml`.
- **Values schema:** the authoritative contract for all tunables is
  [`values.schema.json`](https://github.com/c5c3/cobaltcore/blob/main/operators/keystone/helm/keystone-operator/values.schema.json).

## Overview

When `networkPolicy.enabled=true`, the chart renders one `networking.k8s.io/v1`
`NetworkPolicy` that:

1. Default-denies **both** directions for the operator pod by listing
   `Ingress` and `Egress` in `policyTypes` without a catch-all rule.
2. Opens explicit egress to the kube-apiserver (required for all
   controller-runtime clients and leader election).
3. Opens explicit egress to cluster DNS (required to resolve Service DNS
   names used by ESO, MariaDB, and any hostname-based client config).
4. Opens explicit egress to the operator's own API pods for its API health
   check: TCP 5000 and 5050 to the pods labelled
   `app.kubernetes.io/name: keystone` and
   `app.kubernetes.io/managed-by: keystone-operator` in any namespace (see
   [Egress](#egress) for the other charts).
5. When `webhook.enabled=true`, opens explicit ingress on TCP 9443 from the
   API-server CIDRs so admission webhooks are reachable.
6. When `networkPolicy.allowMetricsFrom` is non-empty, opens explicit
   ingress on the metrics port from the listed peers (opt-in).

Two failure modes are explicitly refused by the template at render time
(fail-closed): an empty `kubeApiServer.cidrs` or an empty
`kubeApiServer.ports` list while `enabled=true`. Either condition triggers
`{{ fail }}` rather than rendering a NetworkPolicy that would block all
controller traffic or open every port.

## Default-off posture

`networkPolicy.enabled` defaults to `false`. Rationale:

- Many production clusters run CNIs that do not enforce NetworkPolicy
  (kindnet without extension, Flannel without `kube-router`, etc.). Opting
  in by default would silently provide no protection on those clusters
  while adding surface area on clusters that do enforce it.
- Both `kubeApiServer.cidrs` and `kubeApiServer.ports` are
  cluster-specific. There is no safe default that works across kind, GKE,
  EKS, AKS, and on-prem kubeadm installations.
- Operators upgrading from earlier chart versions keep working with no
  change in values.

Operators must **explicitly opt in** by setting `networkPolicy.enabled=true`
and populating `kubeApiServer.cidrs` / `kubeApiServer.ports`. The
[how-to guide](../../guides/keystone/enable-keystone-operator-networkpolicy.md) walks
through the enablement steps.

## Rules rendered

All rules below are emitted on a single `NetworkPolicy` object named after
`include "operator-library.fullname" .` in the release namespace, with
`spec.podSelector` matching the operator Deployment's selector labels.

### Egress

| Direction | Protocol / Port | Peer | Values key | Default | Gated by |
| --- | --- | --- | --- | --- | --- |
| Egress | UDP 53 + TCP 53 | `namespaceSelector` + `podSelector` | `networkPolicy.dns.namespaceSelector`, `networkPolicy.dns.podSelector` | `kubernetes.io/metadata.name: kube-system` + `k8s-app: kube-dns` | `networkPolicy.dns.enabled` (default `true`) |
| Egress | TCP `<ports[*]>` | `ipBlock[*]` | `networkPolicy.kubeApiServer.cidrs`, `networkPolicy.kubeApiServer.ports` | `[]` (must be set when `enabled=true`) | Always when `networkPolicy.enabled=true` |
| Egress | TCP 5000, 5050 | `namespaceSelector: {}` + `podSelector` (`app.kubernetes.io/name: keystone`, `app.kubernetes.io/managed-by: keystone-operator`) | none | none | Always when `networkPolicy.enabled=true` |

> **One rule, N×M tuples.** The kube-apiserver rule emits a **single**
> `egress` entry with all CIDRs under `to:` and all ports under `ports:`. By
> NetworkPolicy semantics this permits every (cidr, port) combination; one
> rule with three CIDRs and two ports covers six tuples. Do not expand the
> list into one rule per tuple.

Every service operator chart renders the same kind of rule for its own API
through the `operator-library.chart.networkPolicyEgress` hook, so the health
check reaches the API pods on the port the CNI sees after the Service DNAT:
horizon 8080, glance 9292, placement 8778, neutron 9696, nova 8774, cinder 8776
and barbican 9311, each to the pods labelled with its service name and
`<service>-operator`. The keystone rule names 5050 too, because federation
switches the Keystone Service's target port to the OIDC sidecar. The
nova-operator chart adds TCP 5000 and 5050 to the keystone pods and TCP 8778 to
the placement pods for its `NovaCompute` controller, and the barbican-operator
chart adds a ports-only TCP 8200 rule for OpenBao (`networkPolicy.openBao`). The
ovn-operator chart probes no API and adds no rule.

### Ingress

| Direction | Protocol / Port | Peer | Values key | Default | Gated by |
| --- | --- | --- | --- | --- | --- |
| Ingress | TCP 9443 | `ipBlock[*]` | `networkPolicy.webhookClients.cidrs` (falls back to `networkPolicy.kubeApiServer.cidrs` when empty) | fallback to `kubeApiServer.cidrs` | `webhook.enabled` (default `true`) |
| Ingress | TCP `<metrics.port>` | each entry from `allowMetricsFrom` rendered verbatim as a `NetworkPolicyPeer` | `networkPolicy.allowMetricsFrom` | `[]` | Non-empty `allowMetricsFrom` |

### Not covered: health probes (port 8081)

The operator exposes liveness and readiness probes on TCP 8081. These probes
are called by the **kubelet** from the node's host network namespace, which
is not subject to `NetworkPolicy` in the standard CNIs
([Calico](https://docs.tigera.io/calico/latest/network-policy/policy-rules/kubernetes),
[Cilium](https://docs.cilium.io/en/stable/network/kubernetes/policy/), Antrea).
The upstream
[Kubernetes NetworkPolicy "what you can't do" list](https://kubernetes.io/docs/concepts/services-networking/network-policies/#what-you-can-t-do-with-network-policies-at-least-not-yet).
Therefore the template renders **no ingress rule for 8081**, and adding one
is unnecessary. Probes continue to work with the default-deny
ingress posture.

## Values snippet: kind cluster

The following snippet enables the policy on a local
[kind](https://kind.sigs.k8s.io/) cluster. It names the API server's endpoint,
the control-plane node on the kind bridge, and not the `10.96.0.1` VIP of the
`kubernetes` Service: kind's kindnet CNI judges egress after the Service DNAT,
so a rule naming the VIP never matches. Read the address and the port with:

```bash
kubectl get endpointslices -n default \
  -l kubernetes.io/service-name=kubernetes -o json \
  | jq -r '
      .items[] as $slice
      | $slice.endpoints[]?.addresses[]? as $ip
      | $slice.ports[]?.port as $p
      | select($p != null)
      | "\($ip)\(if ($ip | contains(":")) then "/128" else "/32" end) port=\($p)"
    '
```

A single-node kind cluster prints one address, for example
`172.18.0.2/32 port=6443`:

```yaml
networkPolicy:
  enabled: true
  kubeApiServer:
    cidrs:
      - 172.18.0.2/32
    ports:
      - 6443
  # dns, allowMetricsFrom, webhookClients left at defaults
```

The chart-level E2E test
`tests/e2e/keystone-operator/network-policy-egress/chainsaw-test.yaml` reads the
same EndpointSlice and passes the result with `--set`, because the node address
changes whenever the kind cluster is re-created.

### Production example

For an HA or dual-stack control plane, query every EndpointSlice for the
in-cluster `kubernetes` Service. The command prints each endpoint address with
its port and adds the host CIDR prefix required by `ipBlock`:

```bash
kubectl get endpointslices -n default \
  -l kubernetes.io/service-name=kubernetes -o json \
  | jq -r '
      .items[] as $slice
      | $slice.endpoints[]?.addresses[]? as $ip
      | $slice.ports[]?.port as $p
      | select($p != null)
      | "\($ip)\(if ($ip | contains(":")) then "/128" else "/32" end) port=\($p)"
    '
```

Use `/32` for a single IPv4 address and `/128` for a single IPv6 address.
Include every address and port the operator must reach. The address matched by
an `ipBlock` depends on how the CNI evaluates policy relative to Service DNAT;
verify the path for your cluster before applying these values. The enablement
[guide](../../guides/keystone/enable-keystone-operator-networkpolicy.md)
covers a Cilium-specific node-address caveat. Metrics scraping peers are
added explicitly:

```yaml
networkPolicy:
  enabled: true
  kubeApiServer:
    cidrs:
      - 10.0.0.10/32
      - 10.0.0.11/32
      - 10.0.0.12/32
      - fd00::10/128
    ports: [6443]
  allowMetricsFrom:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: monitoring
      podSelector:
        matchLabels:
          app.kubernetes.io/name: prometheus
```

## Fail-closed guards

The template mirrors the defensive guard convention from the per-CR
NetworkPolicy sub-reconciler
(`operators/keystone/internal/controller/reconcile_networkpolicy.go`, lines
~61-63). If `networkPolicy.enabled=true` but either `kubeApiServer.cidrs`
or `kubeApiServer.ports` is empty, Helm render aborts with one of:

```
Error: execution error at (keystone-operator/templates/networkpolicy.yaml):
networkPolicy.kubeApiServer.cidrs must not be empty when networkPolicy.enabled=true:
refusing to render a NetworkPolicy that would block all kube-apiserver egress
```

```
Error: execution error at (keystone-operator/templates/networkpolicy.yaml):
networkPolicy.kubeApiServer.ports must not be empty when networkPolicy.enabled=true:
refusing to render a NetworkPolicy that would open all ports to kube-apiserver
```

The JSON schema (`values.schema.json`) also enforces `minItems: 1` on both
lists when `enabled=true`, but schema validation can be bypassed with
`helm --skip-schema-validation`. The template guard is the
defense-in-depth backstop that catches that case.

A rendered policy that still blocks the API server, for example one naming a
stale endpoint address, does not start a degraded operator. The setup probes
for the optional kinds (HTTPRoute, VerticalPodAutoscaler, Certificate) get no
answer. Setup then fails with
`unable to set up controllers: probing the RESTMapper for ...`, unless the
liveness probe kills the container first: the health endpoint listens only
after setup. Either way the pod restarts until the rule admits the endpoint.

## Testing

| File | Scope |
| --- | --- |
| `operators/keystone/helm/keystone-operator/tests/networkpolicy_test.yaml` | helm-unittest suite: default-off, the Keystone API health-check egress rule (TCP 5000 and 5050) the chart adds through the hook, its position with DNS egress off, the `cidrs` fail-closed guard; the shared rules are pinned by `operators/shared/helm/operator-library-testbed/tests/networkpolicy_test.yaml` |
| `operators/keystone/helm/keystone-operator/tests/schema_validation_test.yaml` | Schema tests for `networkPolicy` (invalid CIDR, out-of-range port, non-boolean `enabled`) |
| `tests/e2e/keystone-operator/network-policy-egress/chainsaw-test.yaml` | Chainsaw E2E: operator installed with `networkPolicy.enabled=true` on kind still reconciles a minimal Keystone CR to `Ready=True`, the operator's setup log reports the Gateway API as detected under the policy, and a probe pod the policy selects is dropped on the MariaDB port and reaches the Keystone API through its Service |

Run the helm-unittest suite locally with:

```bash
helm unittest operators/keystone/helm/keystone-operator \
  -f 'tests/networkpolicy_test.yaml'
```

## Related

- [How to enable the keystone-operator NetworkPolicy](../../guides/keystone/enable-keystone-operator-networkpolicy.md) —
  step-by-step enablement, verification, and troubleshooting.
- [Keystone Reconciler Architecture](./keystone-reconciler.md) —
  including the per-CR
  [`reconcileNetworkPolicy`](./keystone-reconciler.md#sub-reconciler-contracts)
  sub-reconciler, which protects Keystone API pods (not the
  operator itself).
- Upstream:
  [Kubernetes NetworkPolicy concepts](https://kubernetes.io/docs/concepts/services-networking/network-policies/).
