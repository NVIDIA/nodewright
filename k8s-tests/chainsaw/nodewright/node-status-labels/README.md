# Node Status Labels Test

## Purpose

The `nodewright.nvidia.com/status` label combines the statuses of all enabled NodeWrights that select the node. This test checks how that label changes while the `nodewright.nvidia.com/bootstrapped` label and `nodewright.nvidia.com/bootstrappedAt` annotation preserve the node's first successful bootstrap.

## Test Scenario

1. Clear any previous bootstrap marker on `kind-worker2` and label the node for this test.
2. Wait for the first NodeWright to complete, then record the node's `bootstrappedAt` annotation.
3. Let a second NodeWright complete on the same node. Remove only the `bootstrapped` label and check that it returns with the original timestamp.
4. Pause the second NodeWright and check that the node reads `paused`. Disable it while it is still paused and check that the node returns to `complete`.
5. Pause the first NodeWright and add a third whose package fails. Once it runs out of retries, check that the node reads `erroring` even though the first NodeWright is still paused.
6. Delete the failing NodeWright, resume the first and wait for `complete`. Delete the first and check that the disabled NodeWright alone leaves the node without a `status` label.
7. Re-enable and resume the second NodeWright. Once the node reads `complete`, delete it and check that the node loses its `status` label but keeps its bootstrap marker and original timestamp.

## Key Features Tested

- A failing NodeWright takes precedence over a paused one, and disabled NodeWrights do not count
- The operator restores a missing `bootstrapped` label without changing `bootstrappedAt`
- The operator removes `status` when no enabled NodeWright selects the node

## Files

- `chainsaw-test.yaml` - Main test configuration, with the NodeWrights and the node assertions inline

## Notes

`kind-worker2` is dedicated to this test while it runs in the `core` pool. The final step deletes any remaining test NodeWrights, resets their package state and removes the test selector and bootstrap marker even if an assertion fails.
