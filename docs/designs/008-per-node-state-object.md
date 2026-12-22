# ADR-008: Store rollout state in a Node-owned object

## Status

**Proposed**, 2026-12-19. Addresses [#448](https://github.com/NVIDIA/nodewright/issues/448).

## Context

The operator records package transitions in a JSON annotation on the Node. A Job can complete after the main reconcile pass takes its snapshot. To preserve that completion, `saveNodeChanges` applies a `nodeStateDelta` to fresh state and `patchNodeState` retries conditional writes. The node-keyed Job queue serializes Job reconciles for a node. The Pod controller, main reconcile pass and CLI can still write concurrently. [Lost-update fix](https://github.com/NVIDIA/nodewright/pull/413) · [Job queue change](https://github.com/NVIDIA/nodewright/pull/789)

Even a transition that only records package progress changes the Node's resourceVersion and wakes Node watchers across the cluster. Kubelet updates can invalidate the operator's write. Splitting packages across annotation keys would retain both costs and consume the same 256 KiB annotation budget shared with other Node writers.

## Decision

Use one cluster-scoped `NodeWrightNodeState` per managed Node, named for the Node and owned by its UID, with records grouped by NodeWright. This changes the storage location in [ADR-003](003-package-execution-as-jobs.md). Package state stays per node, and a Job acknowledges completion only after the operator records it.

CLI and administrator requests such as reset and rerun go in `spec`; only the operator writes `status`. A reset acknowledged by the operator survives retries and late Job completions, and requesting it requires no Node patch permission.

Move package state, metadata version, drain start and blockers, per-NodeWright Status, and boot IDs into the object. Deprecate the fleet-wide `status.nodeState` mirror on the NodeWright once readers can derive it from these objects.

Publish one aggregate NodeWright condition per Node, with package detail in the state object. The runtime-required taint, cordon and its ownership record, and the status and bootstrapped labels stay on the Node; the ignore label is user input read only from the Node.

Keep full records for each package’s current and previous version and install/uninstall outcomes for at most eight older versions. If eviction would discard an unresolved or still-installed outcome, retain that fact in a per-package summary: admission requires proof of uninstall on every tracked node, and trimming or missing history never supplies that proof.

## Migration and rollback

The converting release requires Kubernetes 1.30 or newer. Its chart ships a fail-closed `ValidatingAdmissionPolicy` and a `Deny` binding, both retained with `helm.sh/resource-policy: keep`. From before the first copy through the rollback window, only the operator service account may add, change or remove legacy state annotations. Unrelated Node updates remain allowed. Conversion waits until the binding enforces the freeze.

Follow the [rename migration](../getting-started/migration.md#rollback-window-legacy_cleanup_delay): upgrade all CLI users and automation to the minimum object-aware CLI and settle every NodeWright. With the freeze in force, the operator defers new state requests until it has copied each node’s annotations once and switched reads and writes to the object. Fresh installs start directly in the object store; on an existing installation, missing or unreadable expected state blocks rollout until recovered.

Record the completed handoff time once per NodeWright and keep its annotations frozen for `LEGACY_CLEANUP_DELAY`. Rolling back within that window restores the annotation snapshot and can re-run work done since conversion; pruning the snapshot is the point of no return.

Before running `helm rollback`, the administrator activates the converting chart’s separate package-edit policy by applying its supplied `Deny` binding. Both resources survive rollback. With package edits blocked and rollouts settled, the administrator saves the current per-node package outcomes from the authoritative objects. Rollback requires an enforced guard and a complete record for every tracked Node UID.

The rolled-back operator can replay work and refresh its admission mirror while package edits remain blocked. The administrator removes the binding only after every NodeWright reports complete and the administrator verifies that the refreshed mirror accounts for each saved outcome, including proof of any subsequent uninstall. Missing or conflicting evidence keeps the guard in place.

Publish the minimum CLI and the upgrade order in the [CLI compatibility matrix](../user-guide/cli.md) and [CLI release notes](../../operator/cmd/cli/RELEASE_NOTES.md). Follow the [versioning policy](../operations/versioning.md) for the compatibility break, and have the supported CLI refuse incompatible state edits with the detected and required operator versions.

## Uninstall and retention

Mark the deleting NodeWright’s group in each state object as cleanup pending with its cordon claim; listing these groups finds unfinished work even after a node leaves the selector. Release only a claim still owned by that NodeWright UID, preserve history for packages left on the host, and remove the active group before releasing the finalizer. [Uninstall semantics](../user-guide/uninstall.md)

Ship the CRD as an upgradable chart template with `helm.sh/resource-policy: keep`; set `argocd.argoproj.io/sync-options: Delete=false,Prune=false` so Argo CD retains it on application deletion or pruning. Retained history survives reinstall for the same Node UID, and Kubernetes garbage-collects the state object when its Node is deleted. [Argo CD sync options](https://argo-cd.readthedocs.io/en/stable/user-guide/sync-options/)
