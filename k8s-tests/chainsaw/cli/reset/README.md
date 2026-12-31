# CLI Reset Test

## Purpose

Validates the nodewright reset command for resetting all nodes in a NodeWright.

## Test Scenario

1. Create a nodewright and wait for it to complete
2. Disable the nodewright to prevent re-processing after reset
3. Seed `status.configUpdates` with a change to `game.properties` for `cli-reset-pkg`
4. Run `nodewright reset <name> --dry-run --confirm` and verify the recorded change is unchanged even when the reset is confirmed
5. Run `nodewright reset <name> --confirm` and verify the node annotations and recorded config changes are cleared

## Key Features Tested

- `nodewright reset` - Resets all nodes for a NodeWright
- Node state cleanup
- Annotation removal
- Recorded config changes (`status.configUpdates`) cleared

## Files

- `chainsaw-test.yaml` - Main test configuration
- `nodewright.yaml` - Test nodewright
- `assert-nodewright-complete.yaml` - Initial completion assertion
- `assert-nodewright-disabled.yaml` - Disabled state assertion
- `assert-nodes-reset.yaml` - Reset state assertion
