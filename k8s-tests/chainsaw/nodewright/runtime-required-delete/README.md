# Runtime Required Delete Test

## Purpose

Validates that deleting a runtime-required NodeWright removes the runtime-required taint from a node it never completed on, when no other runtime-required NodeWright selects that node. Without this, nothing would ever remove the taint and the node would stay `NoSchedule`. It also covers the cases around that cleanup: no cordon follows it, another runtime-required NodeWright keeps the taint, deleting a NodeWright that is not runtime-required keeps the taint, and a Terminating NodeWright does not taint new nodes.

## Test Scenario

### delete-before-completion

1. Label kind-worker2 with the test label (`nodewright.nvidia.com/runtime-required-delete-test=true`)
2. Add the runtime-required taint and a blocking taint (`test-block-delete=true:NoSchedule`) to kind-worker2
3. Apply a runtime-required NodeWright selecting the label. It does not tolerate the blocking taint, so the node is `blocked` and never completes
4. Assert kind-worker2 is `blocked` and still has the runtime-required taint
5. Delete the NodeWright
6. Assert kind-worker2 no longer has the runtime-required taint and still has the blocking taint

### delete-with-cordon-after

Same setup, with `runtimeRequiredCordonAfter: true`. After the delete, assert the runtime-required taint is gone, the node is schedulable, and it has no `runtimeRequiredCordon` annotation.

### delete-one-of-two

1. Same setup, with two runtime-required NodeWrights selecting kind-worker2, both `blocked`
2. Delete the first and assert the runtime-required taint stays
3. Remove the blocking taint so the second can run, and assert it completes and the runtime-required taint is removed

### delete-not-runtime-required

Same setup, with a NodeWright that is not runtime-required. After the delete, assert both taints are still on the node.

### terminating-does-not-auto-taint

1. Complete a NodeWright with `autoTaintNewNodes: true` and an uninstall-enabled package on kind-worker
2. Pause it, then delete it, and assert it stays with `DeletionBlocked` and reason `PausedWithPendingUninstall`
3. Remove every `nodewright.nvidia.com/` annotation from kind-worker2 so it counts as new, then label it so the NodeWright selects it
4. Assert kind-worker2 reads `paused`, which shows the operator processed it, and has neither the runtime-required taint nor the auto-taint annotation
5. Unpause, so the uninstall runs and the NodeWright goes away

## Key Features Tested

- Taint removal on deletion of a runtime-required NodeWright that never completed on the node
- Only runtime-required taints are removed; other taints stay
- Deletion does not cordon, even with `runtimeRequiredCordonAfter`
- The taint stays while another runtime-required NodeWright still needs it
- Deleting a NodeWright that is not runtime-required keeps the runtime-required taint and the blocking taint
- `autoTaintNewNodes` does not apply while the NodeWright is Terminating

## Files

- `chainsaw-test.yaml` - Main test configuration, with the NodeWright and the node assertions inline

## Notes

- Uses dedicated label `nodewright.nvidia.com/runtime-required-delete-test=true` to avoid conflicts with other tests
- Every step removes the test taints and labels it added whether or not its assertions pass
