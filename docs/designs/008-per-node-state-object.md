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

Follow the [rename migration](../getting-started/migration.md#rollback-window-legacy_cleanup_delay): upgrade with every NodeWright settled and state edits paused, copy each node’s annotations once, then switch reads and writes to the object. Fresh installs start directly in the object store; on an existing installation, missing or unreadable expected state blocks rollout until recovered.

Record the completed handoff time once per NodeWright and keep its annotations frozen for `LEGACY_CLEANUP_DELAY`. Rolling back within that window restores the annotation snapshot and can re-run work done since conversion; pruning the snapshot is the point of no return.

Before rollback to an annotation-only operator, enforce an admission guard that survives the rollback and blocks package spec edits. Lift it only when the rollback target’s admission data has been reconciled with verified current uninstall state on every tracked node. A mirror rebuilt solely from the frozen snapshot cannot satisfy this check. If the guard cannot be maintained, the rollback is unsupported.

Before switching stores, upgrade all CLI users and automation to the minimum object-aware CLI. Remove unnecessary Node patch and update grants from their identities; where broader grants must remain, use admission policy to reject their writes to legacy state annotations.

Publish the minimum CLI and the upgrade order in the [CLI compatibility matrix](../user-guide/cli.md) and [CLI release notes](../../operator/cmd/cli/RELEASE_NOTES.md). Follow the [versioning policy](../operations/versioning.md) for the compatibility break, and have the supported CLI refuse incompatible state edits with the detected and required operator versions.

## Uninstall and retention

Mark the deleting NodeWright’s group in each state object as cleanup pending with its cordon claim; listing these groups finds unfinished work even after a node leaves the selector. Release only a claim still owned by that NodeWright UID, preserve history for packages left on the host, and remove the active group before releasing the finalizer. [Uninstall semantics](../user-guide/uninstall.md)

Ship the CRD as an upgradable chart template with `helm.sh/resource-policy: keep`; set `argocd.argoproj.io/sync-options: Delete=false,Prune=false` so Argo CD retains it on application deletion or pruning. Retained history survives reinstall for the same Node UID, and Kubernetes garbage-collects the state object when its Node is deleted. [Argo CD sync options](https://argo-cd.readthedocs.io/en/stable/user-guide/sync-options/)
