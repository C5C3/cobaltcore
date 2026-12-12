---
title: Future
---

# Future

This section collects **idea sketches** for the CobaltCore OpenStack project: explorations of
where the operators could go next, written down early enough to be discussed,
challenged, and reshaped before anyone commits to an implementation.

Pages in this section are explicitly **not**:

- **Decided architecture.** Accepted designs and their rationale live in the
  [architecture documentation](../architecture/). Graduate a sketch by triaging
  it through a GitHub issue and, if accepted, turning it into a design. Replace
  the sketch with a pointer to the design or remove it.
- **Reference documentation.** Use reference pages and the codebase for
  current behavior. A Future page may describe current behavior only as the
  baseline for a proposal.
- **A roadmap commitment.** Phases, API shapes, and field names are working
  material for discussion.

## Current sketches

- [Brownfield Keystone Adoption](./brownfield-keystone-adoption.md): adopt an
  existing OpenStack Keystone installation incrementally. **Phase 1 has
  graduated**: the service-less, External-mode ControlPlane is implemented, and
  running it is documented in
  [Adopt an External Keystone](../guides/keystone/adopt-external-keystone.md). The page
  keeps the later phases
  (infrastructure attach, service takeover, database and cache move) as sketches.
- [Service Accounts on Application Credentials](./service-account-application-credentials.md):
  switch the Glance, Placement, Barbican, Cinder, Nova, and Neutron service
  accounts from passwords to Keystone application credentials, repeating the
  admin-credential pattern: password demoted to a bootstrap credential,
  overlapping rotation without an
  outage window. Grounded in an upstream analysis; the open spike is whether
  K-ORC can create one as a non-admin user.
- [Hypervisor Cluster](./hypervisor-cluster.md): the dedicated bare-metal
  compute cluster from the original architecture document: Hypervisor
  Operator, node agents, and the LibVirt virtualization layer. The node layer
  runs inside the control-plane cluster on the
  metal-stack lab of the [Quick Start (metal-stack)](../quick-start-metal-stack.md).
- [Storage Cluster](./storage-cluster.md): the dedicated Ceph cluster from
  the original architecture document: Rook, the External Arbiter Operator,
  and Prysm.
- [Management Cluster](./management-cluster.md): splitting GitOps, OpenBao,
  and ESO out of the single implemented cluster, plus Greenhouse and the
  Aurora Dashboard.
