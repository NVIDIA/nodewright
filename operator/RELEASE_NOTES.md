# Release Notes

Human-authored highlights, behavior changes, and upgrade steps for the operator.
For the full commit-level log see CHANGELOG.md.

## Unreleased

### Upgrade Notes

- **Deleting a NodeWright now removes its Node conditions, but conditions left by earlier deletions stay** ([#983](https://github.com/NVIDIA/nodewright/issues/983)). Phase 3 cleanup now removes `nodewright.nvidia.com/<name>/NotReady` and `nodewright.nvidia.com/<name>/Erroring` from every node the deleted NodeWright selects. Before this release it dropped them in memory but saved the Node with a patch the apiserver ignores for `.status`, so both stayed on every such node with their last values after any delete, and node-health tooling kept reporting a NodeWright that no longer existed. The upgrade does not remove conditions left by NodeWrights deleted under v0.22.0 or earlier, because nothing tracks those nodes for them any more. **After upgrading**, find and remove them as described in [Removing leftover Node conditions by hand](../docs/architecture/operator-status.md#removing-leftover-node-conditions-by-hand).

### Behavior Changes

- **The per-node metadata ConfigMaps are now off by default, and upgrading deletes them.** The operator used to keep a `<nodewright>-<node>-metadata` ConfigMap for each node a NodeWright selects and mount it into every package pod at `/skyhook-package/node-metadata`, so a script could read the node's labels and annotations and the NodeWright's packages at `${SKYHOOK_DIR}/node-metadata/`. Nothing in NodeWright reads those files, and on a large cluster they are most of its ConfigMaps, all held in the operator's cache. The operator now writes and mounts none, and before each stage that runs a package's scripts it removes the `node-metadata/` an earlier stage copied into the package's directory on the node, so no script reads a stale copy. After the upgrade it deletes the ConfigMaps it wrote, including the pre-rename ones a Skyhook migration adopted, which go a reconcile or two after the upgrade whatever `LEGACY_CLEANUP_DELAY` is. A rollback to the pre-rename operator still works, since it writes each one again before it starts a pod that mounts it. The operator keeps any that an unfinished Job still references until that Job finishes, and a paused NodeWright's until it is resumed. **You will notice this if** a package of yours reads `${SKYHOOK_DIR}/node-metadata/`: the directory is no longer there. Set `NODE_METADATA_CONFIGMAPS=true` (chart: `controllerManager.manager.env.nodeMetadataConfigMaps: "true"`) before upgrading to keep them. See [Side-loading](../docs/architecture/lifecycle.md#side-loading-what-a-script-can-actually-see).

- **A node whose package failed reads `erroring` again once a pause, disable, block or ordering wait ends, and counts as failed for its batch meanwhile** ([#1063](https://github.com/NVIDIA/nodewright/issues/1063)). It used to come back `waiting`, which dropped it from its batch's failure count, so a `resume` or `enable` let a rollout stopped by its failure threshold carry on without running the failed stage again. A package that fails for good while its node is hidden now counts as failed too, including a stage whose Job the operator deletes itself after a spec edit while paused or an `AGENT_IMAGE` change on upgrade, and it can stop the compartment. See [Recovering from a failure that happened while a node was hidden](../docs/user-guide/deployment-policy.md#recovering-from-a-failure-that-happened-while-a-node-was-hidden) for how to recover. On upgrade, a failed node that is hidden at that moment was already dropped from its batch's count by the old operator, so the first reconcile scores that failure once more; like any failed batch, it can stop the compartment, and the same recovery applies.

- **A migrated NodeWright or DeploymentPolicy you delete stays deleted, and the operator now annotates legacy objects** ([#1071](https://github.com/NVIDIA/nodewright/issues/1071)). The migration mirror used to re-create one at once, and again on every operator restart, from its legacy `skyhook.nvidia.com` object, with the spec that object had when it was migrated, so packages you had removed came back. Migration is now one-time per object: once the new object exists, the mirror adds `nodewright.nvidia.com/migrated-to: <name>` to the legacy object and never acts on it again, and on upgrade it stamps the objects it migrated before. This annotation is the only thing the operator writes to a legacy object, apart from removing the pre-rename finalizer from one you delete. **You will notice this if** you roll the operator back and upgrade again: it is then up to you to make each NodeWright match what you want. To carry a spec edit made to a legacy object while rolled back, remove its annotation before you upgrade again (`kubectl annotate skyhooks.skyhook.nvidia.com <name> nodewright.nvidia.com/migrated-to-`). That reaches only a NodeWright the mirror created; edit a NodeWright you manage yourself directly. A pause or disable set on the legacy object is not carried over, and an older operator that runs the mirror ignores the annotation and re-creates a NodeWright you deleted; see [Can I roll the operator back?](../docs/getting-started/migration.md#faq). **You will also notice it if** you apply a legacy manifest copied from a cluster: delete its `nodewright.nvidia.com/migrated-to` annotation first, or under the same name the mirror skips the object. If you mirrored the chart's ClusterRole into your own RBAC, add `patch` on `deploymentpolicies.skyhook.nvidia.com`. See [Migration is one-time](../docs/getting-started/migration.md#migration-is-one-time).

## operator/v0.22.0 - 2026-11-25

### Upgrade Notes

- **Dependency cycles are now rejected on create and package edits.** Check
  existing NodeWrights and legacy Skyhooks (`kubectl get skyhooks.skyhook.nvidia.com`)
  for cycles before upgrading. Existing cyclic NodeWrights report the canonical-only
  `DependencyGraphInvalid` condition when reconciliation reaches condition refresh
  and do not schedule packages. Updates with semantically unchanged `spec.packages`
  tolerate only the cycle error, allowing metadata/finalizer updates and
  otherwise-valid nonpackage edits; all other validation and policy checks remain.
  Creates and package edits that leave a cycle are rejected. Repair `dependsOn`
  into a valid DAG with webhooks enabled.

  A cyclic legacy Skyhook may never produce a NodeWright: mirror creation fails
  admission with `creating mirrored NodeWright` in operator logs, so no new
  resource or condition exists. Its legacy spec is frozen. Follow the
  [recovery procedure](../docs/user-guide/custom-resource.md#recovering-an-existing-dependency-cycle)
  to convert its manifest's API version/kind and create a corrected same-name
  NodeWright, preserving selectors, package identity, and other settings while
  removing server-owned metadata, finalizers, status, and mirror ownership stamps.
  The mirror backs off from the unstamped target rather than overwriting it.
  Do not edit the legacy spec or disable webhooks. Do not use Helm
  uninstall/reinstall: the pre-delete hook deletes all NodeWrights. A cycle still
  blocks pending uninstalls; deletion without graph repair can finish only when
  no uninstall-enabled packages remain tracked in node state.

- **Deleting a runtime-required NodeWright now removes its taint, but taints left by earlier deletions stay.** When a NodeWright with `runtimeRequired: true` is deleted, the operator now removes the runtime-required taint from every node it selected that no other runtime-required NodeWright still selects. That is `nodewright.nvidia.com=runtime-required:NoSchedule` by default, plus the legacy `skyhook.nvidia.com` key. Before this release the taint stayed, and kept workloads off the node for good. The upgrade does not remove taints left by NodeWrights deleted under v0.21.0 or earlier, because nothing selects those nodes any more. **After upgrading**, list the nodes that still carry the taint with `kubectl get nodes -o json | jq -r '.items[] | select(any(.spec.taints[]?; .value == "runtime-required")) | .metadata.name'`. Remove it from any node that no runtime-required NodeWright selects with `kubectl taint node <node> nodewright.nvidia.com=runtime-required:NoSchedule-`, and the same with `skyhook.nvidia.com` for the legacy key. See [runtime-required.md](../docs/user-guide/runtime-required.md#when-is-the-runtime-required-taint-removed-from-a-node).

### Behavior Changes

- **A package version bump now rolls out within the interruption budget or DeploymentPolicy, so nodes read `waiting` right after a bump.** A bump used to move every selected node to `in_progress` at once, ignoring `interruptionBudget` and the policy's batches, so every node could be cordoned and interrupted together. Nodes that are not already in progress now read `waiting`, both on `status_<name>` and in the `Ready` message (`0/N nodes complete, N waiting (…)`), and are admitted batch by batch. With a DeploymentPolicy whose `resetBatchStateOnCompletion` is true (the default), the batch state resets once per bump. **You will notice this if** a dashboard or alert takes `in_progress` to mean that a bump has started, or takes `waiting` to mean a stuck rollout. A bump whose package fails can now stall under a DeploymentPolicy; see Known Issues.

- **The full node lists behind a truncated condition message are logged only at debug level, and only when the condition changes.** A condition message that would name more than 10 nodes ends with `(list truncated; see controller logs)`. The full list used to be logged at info on every reconcile. It is now logged at debug level, on the reconcile where the condition changes. This applies to `Ready`, `DrainBlocked`, `TaintNotTolerable`, `NodesIgnored`, `ImagePullFailed` and `NonInterruptPodsRunning`. With the chart's default `logLevel: info`, these lists are not logged at all. **You will notice this if** you read those lists from the controller logs. Set `controllerManager.manager.env.logLevel: debug`, or read the per-node view in `.status.nodeStatus`. See [operator-status.md](../docs/architecture/operator-status.md).

### Deprecations

- **The Skyhook → NodeWright migration window now ends in operator v0.23.0, not v0.22.0.** The legacy `skyhook.nvidia.com` API group, the legacy `skyhook.nvidia.com=runtime-required` taint key and the `skyhook_*` metric series all remain supported throughout the v0.22.x line and are removed together in v0.23.0. That gives you five minor lines (v0.18.x through v0.22.x) to migrate. Nothing about the migration steps has changed. See [docs/getting-started/migration.md](../docs/getting-started/migration.md#removal-operator-v0230).

### New Features

- **Node-level status and bootstrap labels.** A node now carries `nodewright.nvidia.com/status` when at least one NodeWright that is not disabled selects it: its Status across those NodeWrights. A node that only disabled NodeWrights select carries no status label. A node gets `nodewright.nvidia.com/bootstrapped=true` with a `nodewright.nvidia.com/bootstrappedAt` timestamp the first time that Status is `complete`. The operator never removes or rewrites the bootstrapped keys, so you can gate node adoption on them instead of on a final no-op NodeWright or on every `status_<name>` label. See [Node-level signals](../docs/architecture/operator-status.md#node-level-signals).

### Known Issues

- **A failing rollout under a DeploymentPolicy can stall instead of stopping** ([#890](https://github.com/NVIDIA/nodewright/issues/890)). When the nodes that failed take every slot in their batch, as with `initialBatch: 1` or a one-node budget, they keep those slots and no new batch starts. The failed batch is counted once, so a `failureThreshold` above 1 is never reached. The remaining nodes stay `waiting`, and the NodeWright reads `unknown`. This predates this release, but because a version bump now goes through the policy, a bump whose package fails can reach it too; before, every node failed together. See [deployment-policy.md](../docs/user-guide/deployment-policy.md#known-issues).

- **Resuming a paused, disabled or blocked node turns `erroring` into `waiting`** ([#1063](https://github.com/NVIDIA/nodewright/issues/1063)). A node whose package failed for good reads `waiting` after `resume`, `enable`, or the removal of a blocking taint or ignore label, while its `nodeState_<name>` entry still reads `erroring`. A DeploymentPolicy then no longer counts that failure. Before this release, a node whose interrupt Job was stuck at FailureTarget was re-marked `erroring` on every Job event, which hid this for that case. That re-marking was itself a bug, and it is fixed here. Check `kubectl nodewright package status` before treating such a node as healthy.

## operator/v0.21.0 - 2026-11-06

### Behavior Changes

- **The `nodewright.nvidia.com/last-logs` Job annotation is no longer written, and the operator no longer needs `pods/log` access.** The annotation held a log tail for an interrupt Job ended at its Job-level deadline or at its restart limit (the common case is an interrupt in `CrashLoopBackOff`); package Jobs never produced it, and a failing package attempt keeps its pod and logs. An interrupt Job that ends either way now leaves its `erroring` state and events but no log tail. **You will notice this if** a script or alert reads that annotation, or if you mirrored the chart's Role into your own RBAC: drop `pods/log` from it.

- **Drain now drains pods in `kube-system`.** Every `kube-system` pod used to be skipped, so CoreDNS, metrics-server, cluster-autoscaler and similar Deployments were still running when the interrupt fired and were killed by the reboot instead of being evicted under their PodDisruptionBudgets. Two CoreDNS replicas on nodes in the same batch meant losing cluster DNS until the nodes came back. They now follow every `spec.drainConfig` option like any other workload, matching `kubectl drain`; mirror/static pods, pods tolerating the unschedulable taint, and (with the default `ignoreDaemonSets: true`) DaemonSet pods are still skipped. A `kube-system` pod held by one of the cases below holds the drain until `spec.drainConfig.timeout`, or indefinitely if no timeout is set, and the NodeWright's `DrainBlocked` condition names it. **Before upgrading, check the `kube-system` pods on nodes you interrupt:**
  - **PodDisruptionBudgets.** With eviction enabled (the default), a PDB that allows no disruptions holds the drain, while a workload with no PDB has no limit, so a batch can evict all its replicas at once. Give critical workloads such as CoreDNS a PDB if they have none, and check that `kubectl get pdb -n kube-system` shows `ALLOWED DISRUPTIONS` of at least 1, adding replicas or loosening `minAvailable`/`maxUnavailable` until it does; adding replicas alone does not help a PDB with `maxUnavailable: 0`. Loosening the PDB of a single-replica workload lets drain evict its only pod, leaving it unavailable until the replacement is ready on another node; before this release it was down for the whole reboot. With `disableEviction: true`, pods are deleted directly and PDBs are not consulted.
  - **`emptyDir` volumes.** With the default `deleteEmptyDirData: true`, the pod is evicted and its `emptyDir` data is deleted; before this release a disk-backed `emptyDir` stayed on the node through the interrupt. Move data that must survive to persistent storage. With `deleteEmptyDirData: false`, the pod holds the drain instead.
  - **Pods with no controller.** With the default `force: true`, the pod is evicted and nothing recreates it; before this release it stayed on the node through the interrupt. Run it under a controller. With `force: false`, the pod holds the drain instead.

  See [interrupt-flow.md](../docs/architecture/interrupt-flow.md#drain-configuration).

### Deprecations

- **The Skyhook → NodeWright migration window now ends in operator v0.22.0, not v0.21.0.** The legacy `skyhook.nvidia.com` API group, the legacy `skyhook.nvidia.com=runtime-required` taint key and the `skyhook_*` metric series all remain supported throughout the v0.21.x line and are removed together in v0.22.0. That gives you four minor lines (v0.18.x, v0.19.x, v0.20.x and v0.21.x) to migrate. Nothing about the migration steps has changed. See [docs/getting-started/migration.md](../docs/getting-started/migration.md#removal-operator-v0220).

## operator/v0.20.0 - 2026-10-06

### Breaking Changes

- **The operator refuses to start if the runtime-required taint key has a DNS prefix
  or is longer than 53 characters.** The key names the
  `nodewright.nvidia.com/autoTaint_<key>` marker, and such a key makes that an
  invalid annotation name. The config only appeared to work until a NodeWright
  enabled `autoTaintNewNodes`; then every auto-taint write was rejected and
  reconciliation stopped for all NodeWrights. **Before upgrading**, check
  `controllerManager.manager.env.runtimeRequiredTaint`: if its key contains a `/`
  (e.g. `example.com/runtime-required`) or exceeds 53 characters, switch to an
  unprefixed key such as the default `nodewright.nvidia.com`, and update the taint
  your provisioner stamps on new nodes to match.

### Behavior Changes

- **The operator no longer uncordons a node that something else cordoned.** If a node is already unschedulable when a NodeWright reaches its interrupt and no NodeWright holds a cordon on it, the NodeWright drains and interrupts under that cordon and leaves the node cordoned when it completes; previously it adopted the cordon and released it, which could hand a node back to workloads while a health checker such as NVSentinel still had it quarantined. **You will notice this if you cordon nodes yourself before a NodeWright runs on them:** `kubectl uncordon` them when you are done, as the operator will not. A cordon placed after the NodeWright's own is still released by the NodeWright. A reset with `kubectl nodewright` v0.4.0 or earlier strips the annotation the operator needs to release its own cordon, so uncordon nodes by hand after such a reset; newer CLIs keep it. **After upgrading, check for nodes this leaves cordoned.** A node that is already unschedulable with no `cordon_*` annotation, for example after a reset with an older CLI or a `REAPPLY_ON_REBOOT` reset whose reapply had no interrupt package, used to be released by the next interrupt run and now stays cordoned. List them with `kubectl get nodes -o json | jq -r '.items[] | select(.spec.unschedulable == true) | select([(.metadata.annotations // {}) | keys[] | select(startswith("nodewright.nvidia.com/cordon_") or . == "nodewright.nvidia.com/runtimeRequiredCordon")] | length == 0) | .metadata.name'` and uncordon any that nothing else is holding. See [interrupt-flow.md](../docs/architecture/interrupt-flow.md#cordons-nodewright-did-not-create).

- **The CycloneDX SBOM moved from the multi-platform index digest to each platform manifest digest, and an OpenVEX document is now published alongside it.** An SBOM describes exactly one root filesystem, so one attached to a multi-platform index described neither child truthfully, and a consumer who resolved `linux/amd64` and enumerated referrers on that manifest found nothing.

  **You will notice this if you verify release artifacts.** `cosign verify-attestation --type cyclonedx <index-digest>` was the documented command and now finds nothing on this release. Resolve the platform manifest and verify against that instead:

  ```bash
  INDEX=$(crane digest "$REPO:$TAG")
  PLATFORM_DIGEST=$(crane digest --platform linux/amd64 "$REPO@$INDEX")
  cosign verify-attestation --type cyclonedx ... "$REPO@$PLATFORM_DIGEST"
  cosign verify-attestation --type openvex   ... "$REPO@$PLATFORM_DIGEST"
  ```

  The signature and the SLSA provenance have not moved: both still verify against the index digest, which is what a tag resolves to and what you pull. Tags published before this release keep the old layout, with the SBOM on the index and no OpenVEX document. `SECURITY.md` carries the full recipe.

- **A node is marked `erroring` only when a stage fails, not on a failed attempt that its Job
  retries.** A single failed attempt used to mark the node `erroring`, which ended its batch as a
  failure and could stop the rollout even when the retry then succeeded; a reboot interrupt,
  which its own shutdown kills, always hit this. A failing attempt now shows on the package's
  state while the node reads `in_progress`, and the node reads `erroring` once the stage's Job
  runs out of retries or times out. Nodes already stuck need a one-time recovery: see "Known
  Issues" in `docs/user-guide/deployment-policy.md`.

- **A PodDisruptionBudget eviction rejection is now a wait state, not a reconcile
  error, and the refused eviction is retried once per node every 30 seconds.** An
  eviction refused with a 429 carrying a `DisruptionBudget` cause is recorded as a
  drain blocker, and the pass carries on with the remaining nodes. Any other eviction
  failure, including a 429 without that cause, is still an error. In v0.19.0 the
  refusal was a reconcile error, so retries followed controller-runtime's exponential
  backoff, growing toward roughly 1000 seconds apart. Now the reconcile keeps its
  2-second cadence, and only the refused node's eviction waits 30 seconds between
  attempts. A budget that regains headroom is therefore picked up within 30 seconds
  rather than after the backoff, and `spec.drainConfig.timeout` fires on time. A
  `spec.drainConfig` change made mid-drain (`disableEviction`, `force`,
  `deleteEmptyDirData`) takes effect at the node's next attempt, up to 30 seconds
  later. A throttled pass attempts the eviction instead of skipping when none of the
  blockers recorded for its NodeWright on the node is still blocking, either because
  none were recorded or because the refused pods have left the node or begun
  terminating. The retry timer is held in
  memory, so an operator restart retries at once.

- **`spec.drainConfig.timeout` now fires for drains blocked by a PodDisruptionBudget.**
  The PDB rejection used to return an error before node state was saved, so the
  drain start time was never persisted and the timeout could never elapse: a
  PDB-blocked node retried forever. The timeout now applies as it already did to
  other blockers. When it elapses the operator records a `DrainTimeout` Warning
  event, marks the node and NodeWright `erroring`, and leaves the node cordoned
  without evicting further.

  **Review this before upgrading.** If you set `spec.drainConfig.timeout` and drain
  workloads whose PDB routinely allows no disruptions, nodes that used to retry
  forever will start erroring with `DrainTimeout`. Check the PDBs on drained
  workloads and the configured timeout first. Recovery is described in
  [docs/architecture/interrupt-flow.md](../docs/architecture/interrupt-flow.md#recovering-from-a-drain-timeout).

- **A new `DrainBlocked` condition on the NodeWright names what is holding a drain.**
  It is set while any selected node has a drain that cannot make progress. Its reason
  is `PodDisruptionBudget`, `UnmanagedPod`, `EmptyDirData`, or `MultipleCauses` when
  more than one kind of blocker is present, and its message lists the blocked nodes
  and blocking pods, quoting the apiserver's PDB message verbatim. Each blocked node
  also carries a `nodewright.nvidia.com/drainBlocked_<name>` annotation recording its
  blocking pods for that NodeWright. Both cover the drain before an uninstall as well
  as before an apply, and both clear once the blocker is gone. Unmanaged and
  `emptyDir` pods were already wait states; they are now visible without reading
  operator logs. See
  [docs/architecture/interrupt-flow.md](../docs/architecture/interrupt-flow.md#drainblocked-condition).

- **A failing interrupt other than a reboot now marks its node `erroring` after `jobBackoffLimit` restarts instead of at its stage deadline.** Interrupt Jobs restart the interrupt in place with no retry limit, because a reboot interrupt's own shutdown kills its container and the restart after the node returns completes the stage. The operator now counts the container restarts of every other interrupt type (`service`, `restartAllServices`, `noop`): when one fails again with its restart count at `jobBackoffLimit`, the same budget a package stage gets, the operator fails the interrupt Job, the node reads `erroring`, and its DeploymentPolicy batch is evaluated and counted toward `failureThreshold`. The count is the kubelet's restart count, so restarts that were not failures, such as an unplanned node reboot, spend the budget too. With the default `jobBackoffLimit` of 3 that is four failed runs and about 30 seconds of kubelet restart backoff, where it used to take the full `jobStageTimeout` (1h by default) and never happened at all for an interrupt Job with no deadline. The ended Job carries the `nodewright.nvidia.com/restart-limit-exceeded` annotation, and a `Warning` event with reason `Interrupt` and action `RestartLimitExceeded` is emitted on the Node and the NodeWright. The budget is fixed when the interrupt's Job is created, so interrupt Jobs already running when you upgrade keep the old behavior. **Reboot interrupts are unchanged**: a reboot's shutdown can kill the agent before it takes effect, so its restarts are never counted, and a failing reboot still holds its node cordoned, drained and `in_progress` until its stage deadline (`stageTimeout`, or `jobStageTimeout`), indefinitely if it has none; its package's State reads `erroring` meanwhile, but the node's Status does not. Give every package that declares a reboot interrupt a finite `stageTimeout` that covers a reboot. See "A failing interrupt" in `docs/user-guide/custom-resource.md`.

### Deprecations

- **The Skyhook → NodeWright migration window now ends in operator v0.21.0, not v0.20.0.** The legacy `skyhook.nvidia.com` API group, the legacy `skyhook.nvidia.com=runtime-required` taint key and the `skyhook_*` metric series all remain supported throughout the v0.20.x line and are removed together in v0.21.0. That gives you three minor lines (v0.18.x, v0.19.x and v0.20.x) to migrate. Nothing about the migration steps has changed. See [docs/getting-started/migration.md](../docs/getting-started/migration.md#removal-operator-v0210).

### Bug Fixes

- **`spec.serial: true` now applies one package per node per reconcile pass, as
  documented, instead of one package per pass across the whole NodeWright.**
  Previously the pass stopped after the first selected node and returned without
  saving, so only that node advanced until it finished, serial rollouts
  effectively ran one node at a time, and the node changes the pass had made in
  memory, such as a package's `in_progress` state, a cordon or a drain start,
  were discarded. Nodes in the same batch now progress together, and every pass
  saves its node changes. To control how many nodes a batch admits, use
  `interruptionBudget.count` or a `deploymentPolicy` strategy, not `serial`.

- **A `Blocked` status condition (reason `NonInterruptPodsRunning`) and a Warning event are
  now surfaced when `spec.podNonInterruptLabels` blocks node drain.** Previously,
  the operator held the node in `Ready=False` / `Progressing` with no condition or
  event indicating why or which pods were causing the hold. When nodes with packages
  requiring interrupt are held at this barrier:
  - A `Blocked` condition (status `True`, reason `NonInterruptPodsRunning`) is set on the
    NodeWright once per reconcile pass. Its message identifies the blocked nodes using standard
    node list formatting: up to 10 nodes (`wrapper.ReadyConditionNodeListLimit`) are listed by
    name (e.g. `1 node blocked by non-interrupt pods (node-a). Waiting.` or `2 nodes blocked by non-interrupt pods (node-a, node-b). Waiting.`).
    If more than 10 nodes are blocked, the full list is logged at info level once per pass and the
    condition message is summarized with `(list truncated; see controller logs)`.
  - A Warning event with reason `Drain` (`EventsReasonSkyhookDrain`) is emitted on the NodeWright
    object on transition from unblocked to blocked, reporting the held nodes.
  - A supplementary Warning event is also emitted on each affected Node object detailing the
    namespace-qualified blocking pods and package being held.
  - If another `Blocked` reason is already active (such as `DependencyUninstalled`), the
    `NonInterruptPodsRunning` condition and NodeWright Warning event are deferred and will only appear
    once that other condition clears. Once all matching non-interrupt pods finish or
    terminate, the `NonInterruptPodsRunning` condition is removed and drain proceeds,
    preserving any unrelated `Blocked` condition that may also be active.
- **Adding and removing the finalizer from a natively authored NodeWright no
  longer rewrites its spec.** Both paths now use optimistic, metadata-only merge
  patches, preserving concurrent finalizer changes and user-authored resource
  quantity strings such as `4000m` and `8192Mi`. The former full-object update
  also wrote the package map key back into an omitted `spec.packages.*.name`
  field and unintentionally bumped `metadata.generation`; raw and unstructured
  clients will now continue to see that field omitted. Automation should
  compare `observedGeneration` to the object's current `metadata.generation`
  instead of relying on historical fixed values, which may now be lower. This
  does not change legacy `skyhook.nvidia.com` mirror synchronization, which
  still writes its converted target spec.

## operator/v0.19.0 - 2026-08-31

### Bug Fixes

- **Drain now completes when the evicted pods have terminated, not when their
  evictions were accepted.** A pod carrying a `deletionTimestamp` was classified as
  ignorable, so one pass evicted and the next — two seconds later — saw everything
  terminating and reported the node drained. A workload with a 30s
  `terminationGracePeriodSeconds` was roughly 2s into shutdown when the interrupt
  fired. Terminating pods now block drain, matching `kubectl drain`. The exclusions
  (DaemonSet, `kube-system`, mirror/static, unschedulable-tolerating, and the
  operator's own package pods) still apply while a pod terminates, so drain only ever
  waits on pods it selected for eviction or deletion.

  **Expect interrupts to start later than they used to** — by roughly the longest
  `terminationGracePeriodSeconds` among the pods on the node. `spec.drainConfig.timeout`
  now measures time-to-drain rather than time-to-accept-evictions, and it still has no
  default: a pod that can never finish terminating (stuck finalizer, unresponsive
  kubelet) holds the node in `in_progress` until it is cleared. Set a `timeout` if you
  need that wait bounded.

### New Features

- **New `spec.runtimeRequiredCordonAfter`** applies a persistent cordon at the
  same time the runtime-required taint is removed, for any NodeWright that sets
  both `runtimeRequired: true` and `runtimeRequiredCordonAfter: true`. The node
  is marked with a `runtimeRequiredCordon` annotation so the cordon survives
  later NodeWright interrupts. Releasing it requires removing the annotation
  and setting `unschedulable` to false in the same patch. If the node is
  uncordoned externally without removing the annotation, the operator removes
  it automatically. `kubectl nodewright node status` reports the cordon via new
  `CORDONED` and `RUNTIME-REQUIRED-CORDON` columns. See
  [docs/user-guide/runtime-required.md](../docs/user-guide/runtime-required.md#what-happens-when-the-taint-is-removed).

## operator/v0.18.0 - 2026-08-17

### Other Changes

- **The operator finds its webhook configurations by label, not by name.** It now
  selects `Validating`/`MutatingWebhookConfiguration` objects carrying
  `nodewright.nvidia.com/webhook-config` whose `clientConfig` dials its own webhook
  Service, and injects the caBundle into every webhook of every match. Scoping on the
  Service rather than just the label matters because the configurations are
  cluster-scoped: the caBundle only signs that one Service's certificate, so writing it
  into a configuration belonging to another install would break that install's admission. Previously the two names
  were compiled-in constants, which made renaming them in the chart a hard error on
  the running operator: it stayed un-Ready, kept the webhook bootstrap lease, and
  wedged the rolling update (see
  [docs/designs/002-webhook-bootstrap-lease.md](../docs/designs/002-webhook-bootstrap-lease.md)).
  The chart applies the label; a chart that does not is unsupported. The
  now-vestigial `webhookValidatingWebhookConfiguration` /
  `webhookMutatingWebhookConfiguration` builders were removed with the constants,
  since the chart has owned creation of these objects for several releases and the
  operator only ever patched their caBundle.

- **`WEBHOOK_SERVICE_NAME` and `WEBHOOK_SECRET_NAME` are now set by the chart.**
  Both env vars already existed but nothing passed them, so the operator always fell
  back to its built-in defaults and silently ignored `webhook.serviceName` /
  `webhook.secretName` in `values.yaml`.

- **The webhook serving certificate is reminted when the webhook Service is renamed.**
  `Secret/webhook-cert` is operator-owned, so it survives a chart upgrade. The
  operator reminted only on expiry or a cert-on-disk mismatch, so a renamed Service
  left a year-valid certificate carrying the old SAN and admission failed closed with
  `x509: certificate is valid for <old>..., not <new>`. It now also remints when the
  Service recorded on the Secret differs from the configured `WEBHOOK_SERVICE_NAME`.

- **The documented install namespace for new deployments is now `nodewright`, not
  `skyhook`.** The kustomize overlay moved from `skyhook-operator-system` to
  `nodewright-operator-system`, and the operator's `NAMESPACE` env default (used only
  when nothing sets it, such as a bare binary or `make run`) moved from `skyhook` to
  `nodewright`.

  **Existing installs need no action, and there is no deadline.** Namespaces cannot be
  renamed in place and Helm cannot move a release between namespaces, so an install in
  `skyhook` stays supported indefinitely. The chart sources the namespace from
  `.Release.Namespace` throughout and installs into any namespace, so `helm upgrade`
  against a `skyhook`-namespace release is unaffected. The chart always sets `NAMESPACE`
  explicitly, so the default change is invisible to chart users.

  `kubectl nodewright` discovers the operator's namespace rather than assuming one, so
  it keeps working against a `skyhook`-namespace install. See
  [docs/getting-started/migration.md](../docs/getting-started/migration.md#install-namespace-skyhook---nodewright).

### Deprecations

- **The `skyhook_*` metrics are deprecated in favour of `nodewright_*`, and the
  `skyhook_name` series label in favour of `nodewright_name`.** Both sets are now
  published side by side.

  **No action is required at upgrade time, and nothing breaks.** Metric names and
  label keys are the identifiers users bake into Grafana dashboards, Prometheus
  alerting rules, and recording rules, so the rename is a dual-publish rather than
  an in-place swap: every `skyhook_*` series continues to be exported with the same
  value and the same remaining labels as its `nodewright_*` twin.

  Migrating a query is a two-token swap, for example
  `skyhook_node_status_count{skyhook_name="x"}` becomes
  `nodewright_node_status_count{nodewright_name="x"}`. The `skyhook_*` help text in
  `/metrics` names its replacement and the removal release, so the exposition itself
  documents the mapping.

  **The legacy set is removed in operator v0.20.0**, the same release that removes
  the legacy `skyhook.nvidia.com` API group, so there is one deadline rather than
  two. Update dashboards and alerts before then. See
  [docs/observability/metrics.md](../docs/observability/metrics.md) and the
  [migration guide](../docs/getting-started/migration.md#metrics).

  Note this roughly doubles the operator's exported series count for the duration of
  the window; see [docs/operations/resources-at-scale.md](../docs/operations/resources-at-scale.md).
  If you have already migrated your dashboards, or never consumed the legacy names,
  set `PUBLISH_LEGACY_METRICS=false` (chart:
  `controllerManager.manager.env.publishLegacyMetrics`) to drop the deprecated half
  immediately. It defaults to `true`, so upgrading without setting it keeps the
  compatibility window.

### Breaking Changes

- **The default runtime-required taint key moves from `skyhook.nvidia.com` to
  `nodewright.nvidia.com`.** `RUNTIME_REQUIRED_TAINT` now defaults to
  `nodewright.nvidia.com=runtime-required:NoSchedule`.

  **This is a coordinated change, not a silent default bump.** The taint key is a
  contract with infrastructure the operator cannot see: cluster autoscaler and
  Karpenter node pools, machine/node templates, `--register-with-taints` kubelet
  arguments, and tolerations on your own workloads all name it. A node that comes
  up carrying a key the operator does not recognise is never untainted, and sits
  unschedulable — a cluster-down failure mode for anyone using
  `autoTaintNewNodes`, not a cosmetic break.

  For the deprecation window the operator therefore recognises **both** keys. It
  **applies** only the configured taint, but **tolerates** and **removes** the
  legacy `skyhook.nvidia.com=runtime-required:NoSchedule` taint as well, and
  treats a node already carrying either key as gated so `autoTaintNewNodes` does
  not stamp a second taint. Existing taints on existing nodes are not rewritten.
  A cluster whose provisioner still applies the legacy key keeps working with no
  change on your side.

  **What you must do:** update the taint key in your autoscaler / node-pool /
  machine-template configuration, and in any workload tolerations that name it,
  before operator v0.20.0, after which the legacy key is neither tolerated nor
  removed. To stay on the old key in the meantime, set it explicitly via
  `controllerManager.manager.env.runtimeRequiredTaint`. See
  [docs/user-guide/runtime-required.md](../docs/user-guide/runtime-required.md#taint-key-rename-skyhooknvidiacom---nodewrightnvidiacom).

- **The primary CRD is renamed from `Skyhook` (`skyhook.nvidia.com/v1alpha1`) to
  `NodeWright` (`nodewright.nvidia.com/v1alpha1`), and `DeploymentPolicy` moves to
  the same `nodewright.nvidia.com` group.** This is the operator side of the
  Skyhook to NodeWright rename.
  - **Migration is automatic for the common case.** The transition release serves
    both API groups. A mirror controller imports every existing `skyhook.nvidia.com`
    `Skyhook`/`DeploymentPolicy` into its `nodewright.nvidia.com` equivalent and
    reconciles the NodeWright as the source of truth. Per-node package state is
    **copied** to the new prefix (`skyhook.nvidia.com/*` node annotations, labels,
    and conditions gain `nodewright.nvidia.com/*` equivalents) while the legacy
    keys are **kept** for a rollback window, so **packages are not re-run** and
    in-progress rollouts keep their position. The legacy copies are pruned only
    after `LEGACY_CLEANUP_DELAY` (default 24h) has elapsed.
  - **Legacy `Skyhook`/`DeploymentPolicy` objects become read-only once migrated:**
    the admission webhook rejects spec and `pause`/`disable` edits (deletions and
    identical re-applies are still allowed) and emits a deprecation warning.
    Operate the mirrored `NodeWright` instead; to move your manifests forward,
    change `apiVersion` to `nodewright.nvidia.com/v1alpha1` (and, for `Skyhook`,
    `kind` to `NodeWright`) and re-apply.
  - **Upgrade during a quiet window:** perform the upgrade only when every Skyhook
    is `complete` with no nodes in progress. In-flight stages resume idempotently
    (no double reboot), but upgrading idle avoids even the benign package-pod
    restart.
  - The legacy `skyhook.nvidia.com` group remains available for a two-minor-release
    migration window spanning v0.18.x and v0.19.x, and is removed in operator v0.20.0.
  - **See [docs/getting-started/migration.md](../docs/getting-started/migration.md)** for the
    full migration guide, the pre-upgrade check, and a verification checklist.

### Bug Fixes

- **The migration now touches only the keys the operator owns, not the whole
  `skyhook.nvidia.com/` prefix.** The metadata prefix is the product's domain name,
  so users legitimately carry their own node labels and annotations under it. The
  migration previously copied *every* prefixed key to `nodewright.nvidia.com/*` and
  then deleted every prefixed key at prune time, which silently duplicated user data
  into the operator's namespace and destroyed the originals 24h after an upgrade. It
  now migrates only the operator's own keys (`nodeState_`, `status_`, `version_`,
  `cordon_`, `drainStart_`, `autoTaint_` annotations; the `status_` and
  operator-defined `ignore` labels; the `<name>/NotReady` and `<name>/Erroring`
  conditions) and leaves everything else under the prefix untouched.

- **Deleting a migrated legacy `Skyhook` no longer cascade-deletes the
  `NodeWright`'s ConfigMaps.** The migration relabelled the pre-rename ConfigMaps but
  left their `ownerReferences` pointing at the legacy `Skyhook`, so the documented
  "delete the old CRs" step garbage-collected the package and per-node metadata
  ConfigMaps out from under the live `NodeWright`. The operator recreated the package
  ConfigMap, but a package pod scheduled in that window would reference a missing
  one. The converge now re-parents these ConfigMaps onto the `NodeWright`.

- **Upgrading from a pre-rename operator no longer wedges on the package
  ConfigMap.** The migration relabelled only the per-node metadata ConfigMaps
  (`skyhook.nvidia.com/skyhook-node-meta`) and missed the package ConfigMaps,
  which carry `skyhook.nvidia.com/name`. Because the post-rename reconciler lists
  package ConfigMaps by the new `nodewright.nvidia.com/name` label, it could not
  see the existing one, tried to create it, and failed permanently with
  `configmaps "<name>-<package>-<version>" already exists` - leaving the
  `NodeWright` stuck short of `complete` behind an exponential backoff. Both
  legacy label keys now converge (and both are dropped at prune time).

- **Package `image` must be a bare registry/repository reference; inline tags
  and digests are now rejected.** `image` carries neither a tag nor a digest:
  `version` supplies the tag (and is the operator's ordering key for
  upgrade/downgrade detection) and `containerSHA` pins the exact bytes the
  kubelet pulls.
  - An inline digest (`image: repo@sha256:...`) was previously accepted but
    never deployable: with `containerSHA` unset the operator appended the
    version tag to an image that already had a digest, producing an unpullable
    reference like `repo@sha256:...:1.2.2`. It is now rejected with a message
    pointing at `containerSHA`.
  - **Behavior change:** an inline *tag* (`image: repo:1.2.2`) was previously
    absorbed silently as a leftover migration off the pre-semver scheme. That
    migration is complete and has been removed, so an inline tag is now rejected
    the same way a digest is, even when it matches `version`. If your manifests
    still embed a tag in `image`, drop it (the package `version` becomes the
    tag). Existing stored CRs are unaffected: their tags were already stripped
    on write by the old migration, so only re-applying a manifest that still
    carries an inline tag will be rejected.
  - `image` is also validated by the CRD schema (apiserver-enforced) to be
    non-empty with no whitespace, and `containerSHA`, when set, must be a
    well-formed digest (`sha256:` followed by 64 lowercase hex characters).

### New Features

- **Package stages now execute as `batch/v1` Jobs**, one per (NodeWright,
  package, stage, node), instead of operator-managed raw pods. The lifecycle
  state machine is unchanged — stages, Status/State derivation, interrupt /
  cordon / drain sequencing and DeploymentPolicy all behave as before — but the
  executor is now a Job, so `kubectl logs job/<name>` works during and after a
  run and finished work is retained instead of deleted on completion.
- **Failure logs survive the failure.** Each genuinely failing stage keeps up to
  two full-log archive pods (its first failure and its most recent), including an
  attempt killed by its own `stageTimeout` — the deadline fails the pod in place
  rather than deleting it, so its logs are read like any other failed attempt's.
  An interrupt Job, which keeps a whole-stage deadline, is the case where the pod
  *is* deleted; there the operator falls back to a best-effort ~16KiB log tail in
  the Job's `nodewright.nvidia.com/last-logs` annotation. Three limits are worth
  knowing: an attempt with no container logs (an unpullable image, say) archives
  nothing to read; an attempt the kubelet refused to admit is not a genuine
  failure and is not archived at all; and the `last-logs` annotation is written
  only while a Job passes through `FailureTarget`, so it can be absent when that
  condition is never emitted.
- **New per-package `stageTimeout`** bounds the wall-clock runtime of one attempt
  at each of a package's stages. A hung stage (stuck script, unpullable image,
  dead registry) is killed and retried instead of sitting `in_progress`
  indefinitely. Unset uses the operator default; `"0"` removes the time bound.
- **`pause` is now a true stop.** The pause annotation cascades to `spec.suspend`
  on the NodeWright's unfinished Jobs, so the stage that is *currently executing*
  is stopped rather than being allowed to finish. Resuming re-runs that stage
  from the start of its current phase; the agent skips already-completed steps.
  `disable` is unchanged and still does not stop in-flight work.
- Add `spec.drainConfig` so interrupt drains can tune eviction, direct deletion,
  emptyDir handling, unmanaged-pod handling, DaemonSet skipping, timeout, and
  grace-period behavior.

### Changed

- **A failing stage now gives up after a bounded number of retries.** Package
  stage Jobs run with `backoffLimit` = `JOB_BACKOFF_LIMIT` (default 3), so a
  stage runs at most four times before it is surfaced as `erroring` and left
  alone until a `package rerun`/`reset`, a config or spec change, or the failed
  Job's TTL expires. **This shortens self-healing from up to an hour to roughly
  70 seconds** for a package that previously rode out transient environment
  problems (a registry blip, a mount not up yet) by crash-looping until it
  succeeded. If you depend on that behavior, raise `JOB_BACKOFF_LIMIT` (chart
  value `controllerManager.manager.env.jobBackoffLimit`).
  - Not every failed attempt counts against the package: pods lost to eviction,
    preemption or node shutdown are ignored, and attempts the kubelet refused to
    admit spend the budget but never mark a package `erroring` on their own.
- **Finished Jobs are retained and then cleaned up on a timer**, controlled by
  `JOB_TTL_SUCCEEDED` (default 1h) and `JOB_TTL_FAILED` (default 24h) — failure
  logs outlive success logs. Both have a hard minimum of one minute; the
  operator refuses to start below it, so `"0"` is not a way to disable retention.
  - **A successful `uninstall` stage is the one exception and keeps no logs.**
    A successful no-interrupt uninstall's completion *is* the removal of the
    package's node-state entry, so its Job is eligible for rerun cleanup the
    moment it finishes and never serves out `JOB_TTL_SUCCEEDED`. Starting an
    uninstall also clears that package's retained apply/config Jobs. Failed
    uninstalls are retained normally. A successful uninstall's output is
    therefore unrecoverable — a known limitation, tracked in #443 and deferred
    to a later release.
- Editing `stageTimeout`, `JOB_STAGE_TIMEOUT` or `JOB_BACKOFF_LIMIT` applies to
  the *next* stage Job, not one already running (a Job's pod template is
  immutable). To apply a new value to work already under way, clear that Job
  with `kubectl nodewright package rerun <package>`. Editing the **package
  itself** does clear a stage that has already given up, so fixing a broken
  image or config takes effect without waiting for the failure TTL.
- **Metrics now use controller-runtime's built-in authentication and
  authorization filter.** The operator serves TLS metrics directly on `:8443`
  with controller-runtime's in-memory self-signed certificate. The manager
  performs TokenReview and SubjectAccessReview calls in process; the metrics
  reader role and `/metrics` authorization contract are unchanged. Scrapers
  must disable certificate verification because the per-pod certificate has no
  stable, published CA.

- Align the default interrupt drain pod filter with Kubernetes drain semantics:
  already-terminating pods and mirror/static pods are skipped, unschedulable
  tolerations use Kubernetes `ToleratesTaint` matching, and DaemonSet pods are
  identified from the controller owner reference instead of the previous owner
  reference count heuristic.

### Upgrade notes

- **Upgrade with no package work in flight.** Jobs and the pre-rename raw-pod
  executor are never allowed to run side by side, so there is no dual path and
  nothing is converted: because this release also carries the rename, every
  operator that precedes it is a pre-rename one, and `legacyMigrationHold`
  withholds all `NodeWright` reconciliation while any legacy `Skyhook` is still
  rolling out. The new operator therefore cannot start a Job on a node the
  pre-rename operator may still be mutating. Pre-upgrade package pods run to
  completion as pods and are removed by the prune once `LEGACY_CLEANUP_DELAY`
  elapses. This is the same quiet-window prerequisite the rename carries above —
  see [docs/getting-started/migration.md](../docs/getting-started/migration.md).
  - **If you upgrade anyway with a rollout in flight**, the failure mode is a
    **stuck, cordoned node** rather than corruption or double execution: the hold
    protects the node, the legacy `Skyhook` stays frozen at its stage, and
    nothing progresses until you either roll back and let the rollout finish or
    delete the legacy `Skyhook`.
  - **Do not unpause or enable a migrated `NodeWright` until its pre-upgrade
    package pods are gone.** The hold treats a paused or disabled `Skyhook` as
    not-in-flight, deliberately, so migrating never forces you to unpause one —
    but neither pre-Jobs pause nor disable stopped a *running* pod, so one of
    those objects can cross the upgrade with a live raw pod. Unpausing or
    enabling it before that pod exits puts a Job alongside it on the same host
    `copyDir`; the agent's flag files make re-execution idempotent but are not a
    lock, so that sequence is documented as unsupported rather than guarded.
    Leaving the object paused or disabled is safe indefinitely.

## operator/v0.17.0 - 2026-06-12

### Bug Fixes

- **Reapply-on-reboot dropped on busy nodes.** With `REAPPLY_ON_REBOOT=true`, a
  reboot of a node under heavy controller churn (frequent pod/label/annotation
  updates) could be detected and then silently lost: the per-node state reset
  was persisted with a full `Update` that lost an optimistic-concurrency race,
  yet the node's boot id was advanced anyway, marking the reboot handled. The
  node kept its stale `complete` state and the package was never reapplied
  (`unknown -> complete`, no pod). The reset now persists via a strategic-merge
  `Patch` (not resourceVersion-gated, like the rest of the reconcile), and the
  boot id is advanced only after that write succeeds, so a failed reset leaves
  the reboot pending to be retried. Also fixes `Reset()` deleting the cordon
  annotation with a key missing the Skyhook name.

## operator/v0.16.1 - 2026-05-22

### Bug Fixes

- **Webhook serving-cert bootstrap deadlock on major upgrade.** During an
  upgrade from older versions, an old-version leader holding the main
  reconcile lease could deadlock the new webhook's serving-cert bootstrap
  and prevent the new controller from coming up. The bootstrap now runs
  under its own dedicated `ctrl.Manager` with a separate leader-election
  lease (`nodewright-webhook-bootstrap.nvidia.com`), so it no longer
  contends with the main reconcile lease and the upgrade proceeds even
  while the old leader still holds the primary lease (#243).

## operator/v0.16.0 - 2026-05-19 — Explicit Uninstall

Introduces an opt-in declarative uninstall workflow and reworks how downgrades
and CR deletion behave. Affects the Operator, Webhook, and CRD.

### New Features

- Add a standard `Ready` condition to Skyhook status for native Kubernetes wait and GitOps health tooling.

### New behavior

- **`uninstall.enabled` / `uninstall.apply` on each package.** Setting
  `apply: true` (requires `enabled: true`) triggers an uninstall pod on every
  target node, running `uninstall.sh` / `uninstall-check.sh` from the package's
  ConfigMap (or the agentless equivalent) with the full package configuration
  (env, resources, volumes).
- **Interrupt after uninstall.** Packages with an `interrupt:` block (reboot,
  service restart, etc.) now run that interrupt *after* the uninstall pod
  completes, via a new `StageUninstallInterrupt` stage on `PackageStatus`. The
  new stage is distinct from the install-cycle `StageInterrupt` so the two can
  never be confused.
- **Finalizer-driven cleanup on CR delete.** Deleting a `Skyhook` CR now blocks
  on uninstall completion for every `enabled: true` package before the
  finalizer clears. Uncordon, labels, annotations, and per-node ConfigMaps are
  cleaned up automatically.
- **`UninstallInProgress` and `UninstallFailed` status conditions** report the
  state of in-flight uninstall work.
- **`Blocked` status condition** is emitted when a package depends on another
  package that is currently uninstalling (DAG dependency safety).
- **Spec-change pod recreation.** Editing an explicit-uninstall package's
  ConfigMap or env while the uninstall pod is failing causes the operator to
  recreate the pod with the new config — fixes can be rolled forward without
  manual pod deletion, even on a CR that is being deleted.

### Removed / changed behavior

- **Removing a package from `spec.packages` no longer triggers an uninstall.**
  For `enabled: false` (or unset) packages, the package's entry is **left in
  the node state annotation** (`skyhook.nvidia.com/nodeState_<name>`) — no
  uninstall pod runs and nothing on the node is cleaned up, so the persistent
  state entry signals to operators that the package's files are still on the
  node. For `enabled: true` packages, the webhook now **rejects** removal
  until the package has been explicitly uninstalled on all nodes.
- **Downgrades are gated.** The webhook rejects a version downgrade unless the
  OLD spec already had `uninstall.apply: true` AND the package is absent from
  every tracked node's state. The old "downgrade auto-triggers an uninstall
  pod" path is removed. For `enabled: false` packages, downgrades are accepted
  but the old version's node-state entry is preserved (D2 semantics: absent =
  cleanly uninstalled; non-absent = not cleanly uninstalled, just superseded).
  Upgrades are unchanged.
- **`apply: true` with `enabled: false`** is rejected by the webhook.

### Deprecations

- Deprecated prefixed Skyhook status condition types such as `skyhook.nvidia.com/Ready`, `skyhook.nvidia.com/Transition`, and `skyhook.nvidia.com/TaintNotTolerable`; bare condition types such as `Ready` and `TaintNotTolerable` are now emitted alongside the legacy names for one release.

### Migration

See [`docs/user-guide/uninstall.md`](../docs/user-guide/uninstall.md) for the API reference, workflow
examples, cancellation semantics, webhook rules, and migration guidance from
the previous remove-from-spec behavior.
