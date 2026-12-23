# ADR-008: Store rollout state in a Node-owned object

## Status

**Proposed**, 2026-12-19. Addresses [#448](https://github.com/NVIDIA/nodewright/issues/448).

## Decision summary

Use one cluster-scoped `NodeWrightNodeState` per managed Node, named for the Node and owned by its UID, with records grouped by NodeWright name. A recreated NodeWright can recover installed-package history by name. Active cordon claims belong to a particular NodeWright UID. This changes the storage location in [ADR-003](003-package-execution-as-jobs.md). Package state stays per node, and a Job acknowledges completion only after the operator records it.

The operator owns rollout status. Clients submit requests to the object. Node metadata still carries the signals used for scheduling and for recognizing a previously managed Node.

## Context

The operator records package transitions in a JSON annotation on the Node. A Job can complete after the main reconcile pass takes its snapshot. To preserve that completion, `saveNodeChanges` applies a `nodeStateDelta` to fresh state and `patchNodeState` retries conditional writes. The node-keyed Job queue serializes Job reconciles for a node. The Pod controller, main reconcile pass and CLI can still write concurrently. [Lost-update fix](https://github.com/NVIDIA/nodewright/pull/413) · [Job queue change](https://github.com/NVIDIA/nodewright/pull/789)

Even a transition that only records package progress changes the Node's resourceVersion and wakes Node watchers across the cluster. Kubelet updates can invalidate the operator's write. Splitting packages across annotation keys would retain both costs and consume the same 256 KiB annotation budget shared with other Node writers.

## Decision

CLI and administrator requests such as reset and rerun go in `spec`; only the operator writes `status`. A reset acknowledged by the operator survives retries and late Job completions, and requesting it requires no Node patch permission.

Move package state, metadata version, drain start and blockers, per-NodeWright Status, and boot IDs into the object. Before retiring the fleet-wide `status.nodeState` mirror, switch uninstall admission to an operator-maintained summary in NodeWright status for each package and version subject to removal or downgrade. The webhook reads the admitted NodeWright alone. Only an explicit, current count of zero remaining nodes from a complete inventory permits the edit. Invalidate that evidence before starting work that could change the count. Missing, stale or incomplete evidence blocks the edit.

Publish one aggregate NodeWright condition per Node, with package detail in the state object. The runtime-required taint, cordon and its ownership record, and the status and bootstrapped labels stay on the Node; the ignore label is user input read only from the Node.

Keep `autoTaint_<key>` and `runtimeRequiredCordon` on the Node. On first management, persist a single `nodewright.nvidia.com/touched` annotation for the Node’s lifetime. Backfill it for previously managed Nodes before pruning. Both auto-taint readers honor it so a previously touched Node never becomes new again. A marked Node missing its expected state blocks until recovery. A Node with neither the marker nor prior state starts fresh.

Trust a state object only when its Node owner UID matches the live Node UID. Ignore a stale object’s rollout data, including for runtime-required taint removal. Delete it with a precondition on the object’s own UID and wait for deletion before creating the replacement for the live Node.

Keep full records for each package’s current and previous version and install/uninstall outcomes for at most eight older versions. If eviction would discard an unresolved or still-installed outcome, retain that fact in a per-package summary: admission requires proof of uninstall on every tracked node, and trimming or missing history never supplies that proof.

## Migration and rollback

The converting release raises the project’s Kubernetes floor to 1.30 and sets the chart’s `kubeVersion` accordingly so Helm rejects older clusters before conversion. Its chart ships a fail-closed `ValidatingAdmissionPolicy` and a `Deny` binding, both retained with `helm.sh/resource-policy: keep`. From before the first copy through the rollback window, only the operator service account may add, change or remove legacy state annotations. Match both `nodes` and `nodes/status`. Use no `paramKind`. A bounded, error-free `matchConditions` filter compares protected keys in old and new annotations, treating absent maps as empty. Unrelated kubelet status and volume-attachment updates skip validation. Conversion waits until the binding enforces the freeze.

Follow the [rename migration](../getting-started/migration.md#rollback-window-legacy_cleanup_delay): upgrade all CLI users and automation to the minimum object-aware CLI and settle every NodeWright. With the freeze in force, the operator defers new state requests until it has copied each node’s annotations once and switched reads and writes to the object. Fresh installs start directly in the object store; on an existing installation, missing or unreadable expected state blocks rollout until recovered.

Record the completed handoff time once per NodeWright and keep its annotations frozen for `LEGACY_CLEANUP_DELAY`. Copy retained annotations across all Nodes, including groups for deleted NodeWrights. For a group without a live NodeWright, store its handoff time in the state object so pruning can finish without a live owner of that name. Rolling back within that window restores the annotation snapshot and can re-run work done since conversion; pruning the snapshot is the point of no return.

After rollback, **wait for every NodeWright to report complete before removing any package from its spec**. A package added since conversion is absent from the frozen snapshot. Until replay records it, the old webhook could admit removal while the package is still installed.

A later chart release explicitly deletes the retained freeze binding and policy once all rollback windows have closed and pruning is complete. Until then, rollback instructions direct the administrator to delete both once the annotation-based operator resumes control. Uninstall instructions delete both after operator shutdown and before CLI recovery so resets work again.

Publish the minimum CLI and the upgrade order in the [CLI compatibility matrix](../user-guide/cli.md) and [CLI release notes](../../operator/cmd/cli/RELEASE_NOTES.md). Follow the [versioning policy](../operations/versioning.md) for the compatibility break, and have the supported CLI refuse incompatible state edits with the detected and required operator versions.

## Uninstall and retention

Mark the deleting NodeWright’s group in each state object as cleanup pending with its cordon claim; listing these groups finds unfinished work even after a node leaves the selector. Release only a claim still owned by that NodeWright UID, preserve history for packages left on the host, and remove the active group before releasing the finalizer. [Uninstall semantics](../user-guide/uninstall.md)

Ship the CRD as an upgradable chart template with `helm.sh/resource-policy: keep`; set `argocd.argoproj.io/sync-options: Delete=false,Prune=false` so Argo CD retains it on application deletion or pruning. Retained history survives reinstall for the same Node UID, and Kubernetes garbage-collects the state object when its Node is deleted. [Argo CD sync options](https://argo-cd.readthedocs.io/en/stable/user-guide/sync-options/)

## Alternatives

Per-package annotation keys narrow individual patches but still update the Node, notify its watchers and share its annotation limit.

One object per (Node, NodeWright) isolates write conflicts and storage budgets. It requires a bounded naming scheme such as hashed names and multiple reads for priority and sequencing across NodeWrights. Interrupt coalescing operates within one NodeWright, so both object layouts preserve it.

## Consequences

One object per Node keeps its existing name and lets priority and sequencing read all groups together. All NodeWrights on that Node share a resourceVersion and an object size budget, including package history retained after a NodeWright is deleted. Capping version detail limits growth per package. Reconciliation must still handle concurrent writes to different groups.
