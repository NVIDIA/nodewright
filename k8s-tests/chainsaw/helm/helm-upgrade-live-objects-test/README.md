# Upgrade With Live Objects Test

Installs the newest final chart release, creates NodeWrights under it, then upgrades to the working tree's chart and operator while a package is running. This is the upgrade most users do. `helm-upgrade-rollback-test` covers the chart's own objects across an upgrade and a rollback, from the pinned pre-rename release and with no NodeWrights in the cluster.

The baseline moves with every release, so each check is about the state after the upgrade, not about the upgrade having changed it.

## NodeWrights

Each selects its own node, so none waits on another or changes the other's node status.

| NodeWright | Node | State when the upgrade starts |
| --- | --- | --- |
| `upgrade-complete` | `kind-worker2` | complete |
| `upgrade-in-flight` | `kind-worker` | its `apply` Job is running |
| `upgrade-cyclic` | `kind-control-plane` | two packages that depend on each other |

`upgrade-in-flight` sleeps for most of an hour in every step, and `release-in-flight.sh` ends each sleep once the upgrade is done. The upgrade therefore always lands in the middle of the stage, however slow the runner is.

Releases since v0.22.0 refuse a cyclic NodeWright, so `create-cyclic.sh` has the validating webhook skip that one object while it is created, then restores the webhook. The result is what a cluster carries over from a release that accepted it.

## Steps

1. **01-install-the-latest-release** -- installs the newest non-prerelease `chart/v*` tag from the registry. Needs the repository's tags.
2. **02-create-objects-under-the-old-operator** -- creates the three NodeWrights, waits until one is complete and one is running, and records the UIDs of their Jobs.
3. **03-upgrade-to-the-branch-chart** -- runs a plain `helm upgrade`, waits until the old operator's pod is gone, and checks that the release renders no package-policy objects.
4. **04-state-is-right-after-the-upgrade** -- the complete node has `nodewright.nvidia.com/status=complete` and `bootstrapped=true`, and the cyclic NodeWright has the `DependencyGraphInvalid` condition.
5. **05-the-new-operator-restores-cleared-state** -- clears those labels and that condition and waits for them to come back. The latest release may have written them already, so step 4 alone could pass on the old operator's work.
6. **06-the-running-job-survives-and-completes** -- the `apply` Job is still running with the UID it had, then succeeds without a failed attempt. The `config` Job, the first one the new operator builds, has the locked-down `done` container.
7. **07-nothing-else-ran** -- the complete NodeWright has exactly the Jobs it had before the upgrade, and the cyclic one has none.

`cleanup.sh` runs when the test ends, pass or fail. Besides the release and the CRDs it removes the state the operator keeps on each node after a NodeWright is deleted; without that, a second run on the same cluster would find the packages already complete.

## Running just this one

After a `make push-local-image` from `operator/`:

```bash
LOCAL_OPERATOR_IMG=localhost:5005/skyhook-operator:testing \
  ./bin/chainsaw test --test-dir ../k8s-tests/chainsaw/helm/helm-upgrade-live-objects-test
```
