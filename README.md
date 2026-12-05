# CobaltCore OpenStack

Kubernetes-native operators and deployment stack for OpenStack Hosted Control Planes.

**CobaltCore website:** [cobaltcore.dev](https://cobaltcore.dev) ·
**Documentation:** [c5c3.github.io/cobaltcore](https://c5c3.github.io/cobaltcore/) ·
**Issues:** [github.com/c5c3/cobaltcore/issues](https://github.com/c5c3/cobaltcore/issues)

## Overview

CobaltCore OpenStack (C5C3 OpenStack) is a Kubernetes-native OpenStack distribution for operating Hosted
Control Planes. It is the OpenStack part of CobaltCore, the parent project that the project website at
[cobaltcore.dev](https://cobaltcore.dev) introduces as a whole. This repository holds the control-plane
stack: the declarative infrastructure manifests, one operator per OpenStack service, and the c5c3-operator,
which orchestrates the service operators as children of a single `ControlPlane` resource. The operators are
written in Go with the Operator SDK, controller-runtime, and Kubebuilder.

The Keystone operator is the reference implementation. Its CRD layout, sub-reconciler chain, webhooks,
finalizers, and instrumentation are the patterns every other service operator follows. How the pieces fit
together, including the implemented management/target-cluster topology, is described in
[the architecture documentation](docs/architecture/index.md).

## Services

| Operator | OpenStack service | Managed by the `ControlPlane` |
| --- | --- | --- |
| [Keystone](docs/reference/keystone/index.md) | Identity (reference implementation) | yes |
| [Horizon](docs/reference/horizon/index.md) | Dashboard | yes |
| [Glance](docs/reference/glance/index.md) | Image | yes |
| [Placement](docs/reference/placement/index.md) | Placement | yes |
| [Barbican](docs/reference/barbican/index.md) | Key manager | yes |
| [Neutron](docs/reference/neutron/index.md) | Networking (ML2/OVN) | yes |
| [OVN](docs/reference/ovn/index.md) | The SDN layer Neutron programs | referenced from the Neutron block |
| [Cinder](docs/reference/cinder/index.md) | Block storage | yes |
| [Nova](docs/reference/nova/index.md) | Compute control plane | not yet, tracked in [#1019](https://github.com/c5c3/cobaltcore/issues/1019) |

The [c5c3-operator](docs/reference/c5c3/controlplane-crd.md) reconciles the `ControlPlane` and projects each
enabled service block onto a child CR of the matching service operator.

The service images are built for every OpenStack release defined under [`releases/`](releases/), currently
2026.1 and 2026.2.

## Getting started

The first three quick starts and the fifth run on local kind clusters and need Docker Desktop or Podman;
the fourth needs a metal-stack cluster:

- [Quick Start](docs/quick-start.md): from `git clone` to an authenticated Keystone API call.
- [Quick Start (Extended)](docs/quick-start-extended.md): UI tours, the local-build path, the production
  HelmRelease, E2E, and Tempest.
- [Quick Start (ControlPlane)](docs/quick-start-controlplane.md): a full ControlPlane through the
  c5c3-operator.
- [Quick Start (metal-stack)](docs/quick-start-metal-stack.md): the ControlPlane on a metal-stack
  cluster, with servers on two KVM hypervisors.
- [Quick Start (Orders)](docs/quick-start-orders.md): the Keystone, MariaDB and RabbitMQ pieces of a
  foreign service, ordered from an assigned namespace on the ControlPlane devstack and on a second
  kind cluster.

The short path to the infrastructure stack:

```bash
git clone https://github.com/c5c3/cobaltcore.git
cd cobaltcore
make install-test-deps
export PATH="${HOME}/.local/bin:${PATH}"
make deploy-infra
```

`make deploy-infra` creates the `cobaltcore` kind cluster and installs the infrastructure stack, including
Flux, cert-manager, OpenBao, the MariaDB and Memcached operators, External Secrets, and the Envoy Gateway.
`make teardown-infra` deletes the cluster again.

## Repository layout

| Path | Contents |
| --- | --- |
| [`operators/`](operators/) | One Go module per operator, each with its API types, controllers, webhooks, and Helm chart, plus the shared `operator-library` chart |
| [`internal/common/`](internal/common/) | The shared library: common types, conditions, config rendering, Kubernetes helpers |
| [`images/`](images/) | The Nix expressions of the OpenStack service images, nova-compute, libvirt, Tempest, the federation proxy, ovn, the backup shifter and the two upstream Go agents |
| [`releases/`](releases/) | Per-release source refs, upper constraints, extra packages, and Tempest excludes |
| [`patches/`](patches/) | Patches applied to the upstream OpenStack sources at image build time |
| [`deploy/`](deploy/) | FluxCD HelmReleases and kind overlays for the infrastructure stack and the operators |
| [`tests/`](tests/) | Chainsaw E2E, chaos, multi-cluster, operator-upgrade, and Tempest suites, and the BGP fabric containerlab under `tests/lab/` |
| [`docs/`](docs/) | The VitePress sources of the [documentation site](https://c5c3.github.io/cobaltcore/) |
| [`hack/`](hack/) | Scripts behind the Makefile targets and the CI workflows |

The operators and `internal/common/` form one Go workspace ([`go.work`](go.work)). `make test` runs the unit
tests, `make test-integration` the envtest suites, and `make lint` the linters.

## Documentation

The documentation is published at [c5c3.github.io/cobaltcore](https://c5c3.github.io/cobaltcore/) from the
sources under [`docs/`](docs/):

- [Architecture](docs/architecture/index.md): the implemented topology and the
  [core components](docs/architecture/core-components.md).
- [Guides](docs/guides/observability.md): day-2 operations, key rotation, multi-tenant deployment, identity
  backends, storage backends, and target clusters.
- [Reference](docs/reference/keystone/index.md): CRDs, reconcilers, events, metrics, and the infrastructure,
  CI/CD, and testing internals.
- [Future](docs/future/index.md): idea sketches for where the operators could go next.

## Contributing

See the [contributor guidelines](CONTRIBUTING.md) for commit subjects, release candidates, and stable promotion.
The [contributing section](docs/contributing/adding-a-new-operator.md) covers onboarding a new operator or
OpenStack release, dependency management, the guide conventions, and the
[Nix development environment](docs/contributing/nix-dev-environment.md). Documentation prose
follows [STYLE_GUIDE.md](STYLE_GUIDE.md).

## Roadmap

Outstanding work is tracked in [GitHub Issues](https://github.com/c5c3/cobaltcore/issues). The issue tracker
is the single source of truth for planned features, production-hardening gaps, and release milestones.

## Security

Found a vulnerability? Please report it privately through GitHub Private Vulnerability Reporting rather than
opening a public issue. See [SECURITY.md](SECURITY.md) for the reporting process, scope, and response
expectations.

## License

CobaltCore OpenStack is licensed under the [Apache License 2.0](LICENSE). Source files carry SPDX license headers.
