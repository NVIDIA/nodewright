# Malformed Node State Test

## Purpose

Verifies that a corrupted `nodeState_<nodewright>` annotation surfaces as a
dedicated user-visible `NodeStateMalformed` condition on the NodeWright (not a
silent reconcile error), and that repairing the annotation clears the
condition on the next reconcile.

Two controller changes make this work:

1. `NewSkyhookNodeOnly` (in `internal/wrapper/node.go`) no longer aborts
   construction on a parse failure — it returns a wrapper whose cached state
   is empty so downstream `State()` callers re-encounter the error. Without
   this, `BuildState` would abort the entire reconcile before any condition
   could be set, deadlocking the operator on the malformed annotation.
2. `UpdateNodeStateMalformedCondition` (new, in
   `internal/controller/cluster_state_v2.go`) iterates the NodeWright's nodes,
   collects the names of any whose nodeState annotation cannot be parsed,
   and sets `NodeStateMalformed` with `Reason=ParseError`
   and a message listing them. The condition is **stage-agnostic** —
   malformed state affects install, upgrade, uninstall, and finalizer
   decisions, so it deserves its own signal rather than being folded into
   `UninstallFailed`. Up to five node names are listed in full so the affected nodes
   can be identified directly.

## Test Scenario

1. Install a minimal NodeWright (one package, no uninstall configured). Wait
   for `status: complete`.
2. Save the valid `nodeState_<nodewright>` annotation to
   `/tmp/malformed-node-state-backup.json`, then overwrite it on the test
   node with invalid JSON (`{not-valid-json`).
3. Assert the NodeWright has condition
   `NodeStateMalformed` with `status=True`,
   `reason=ParseError`, and a message containing
   `nodeState annotation cannot be parsed on 1 node(s)`.
4. Restore the saved annotation.
5. Assert the `NodeStateMalformed` condition is absent
   (`length(conditions[?type == '...NodeStateMalformed']) == 0`) and the
   NodeWright is `status: complete`.

No uninstall is required — that's the point of the dedicated condition.

## Key Features Tested

- `NewSkyhookNodeOnly` tolerates malformed state annotations — reconcile
  proceeds far enough to surface the problem instead of dead-looping
- `UpdateNodeStateMalformedCondition` lists up to five affected nodes in full
- Full node names: node names longer than 10 characters appear in full,
  without truncation
