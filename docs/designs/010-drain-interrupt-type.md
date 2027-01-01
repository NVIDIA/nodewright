# ADR-010: `drain` replaces the `noop` interrupt type

## Status

**Proposed**, 2026-12-30. Proposed with ADR-005 to ADR-007 in #1086; #981 already noted that `noop` is easy to misread.

## Problem

Some packages need the workloads off a node while they change it, but need nothing restarted afterwards. The way to ask for that today is `interrupt: {type: noop}`.

- **The name misleads.** `noop` reads as "does nothing", yet it takes the node out of service. Nothing in the CR says so; a user has to read the docs.
- **It runs a Job that does nothing.** Every node pays for an interrupt Job that has nothing to perform.

The name is about to spread: under [ADR-007](007-needs-interrupt-before-cordon.md) a package can answer that it needs only this.

## Decision summary

A package that needs the node out of service, but nothing on the host restarted, declares `interrupt: {type: drain}`. It replaces `noop`, which does the same thing under a name that says the opposite. `noop` keeps working for a deprecation period, with a warning that says to use `drain`.

It ships in two steps: first the name and the warning, with no change in what runs; then neither name runs an interrupt Job, which has nothing to perform. When the node is cordoned and drained, and what the other interrupt types do, does not change.

## Context

Declaring any interrupt makes NodeWright cordon and drain the node before `apply` and run `post-interrupt` after the interrupt. `noop` was added to get only that, for a package that needs no restart, or does its own. The `kata-containers` package in NVIDIA/nodewright-packages uses it this way, since it restarts the container runtime during `config`.

The operator creates an interrupt Job for `noop` as for any other type, and the agent's `NoOp` interrupt returns success and writes a completion marker.

## Decision

1. **`drain` is an interrupt type.** It means: cordon and drain the node, run the package, and restart nothing on the host. It is valid wherever an interrupt is: `interrupt`, `configInterrupts`, a package's own settings ([ADR-006](006-package-contract-v1.md)) and an answer to `needs-interrupt` ([ADR-007](007-needs-interrupt-before-cordon.md)).

2. **It ranks where `noop` does, below every other type.** Any other interrupt on the node covers it when they are merged: `reboot`, `restartAllServices`, `service`, `drain`.

3. **It has no interrupt stage**, from phase 2. When `drain` is all a node needs, its packages go from `config` to `post-interrupt`, whose steps still run, and an uninstall ends after `uninstall`.

4. **`noop` keeps working in the CR, with a warning.** It behaves as `drain` does. Creating or updating a NodeWright that uses it, in `interrupt` or `configInterrupts`, succeeds with an admission warning that it is deprecated and to use `drain`, as the legacy `Skyhook` kind warns today, and the release notes list it under Deprecations. The next CRD version has only `drain`, and conversion rewrites `noop` to it, so no CR has to be edited by hand. Interfaces that have not shipped, the package's settings, the `agent run` settings file and the `needs-interrupt` answer, accept only `drain`.

### Example

The `kata-containers` package restarts containerd itself, so all it asks for is a node with no workloads on it:

```yaml
packages:
  kata-containers:
    version: 4.4.0
    image: ghcr.io/nvidia/nodewright-packages/kata-containers
    interrupt:
      type: drain        # was: noop
```

What runs on the node, once phase 2 ships:

```text
noop today:   cordon, drain, apply, config, interrupt (does nothing), post-interrupt
drain:        cordon, drain, apply, config, post-interrupt
```

### Phases

| Phase | Change | Ships as |
| ----- | ------ | -------- |
| 1 | `v1alpha1` accepts `drain`, which behaves as `noop` does today, and warns on `noop` | the next operator and chart minor release, without waiting for ADR-005 to ADR-007 |
| 2 | `drain` and `noop` run no interrupt Job | operator release |
| 3 | `noop` is gone from the CR, and conversion rewrites it | the next CRD version |

Phase 1 is its own pull request: the CRD and chart accept `drain`, the operator ranks it with `noop` when merging and sends the agent the same `no_op` for both, the webhook warns, and the docs and release notes use the new name. The agent does not change, so any released agent works with it. Phase 2 is separate because it changes which stages a package goes through, which the CLI also reads and writes.

## Non-goals

- An interrupt that does not drain the node.
- Renaming the `interrupt` field, or the other types.
- Which pods hold up a drain, and for how long: a `drain` waits for non-interruptible workloads as any interrupt does ([ADR-004](004-non-interruptible-workloads.md)).

## Alternatives

- **Keep `noop` and document it better.** The docs already describe it; the CR is where it misleads.
- **A `drain` field beside `interrupt`.** Separates the two ideas and would allow an interrupt without a drain, but it has to be repeated in `configInterrupts` and in the `needs-interrupt` answer, with rules for combining the two. One scale covers all three.
- **`cordonDrain`.** Suggests that only this type cordons, when every type does. `kubectl drain` cordons too.
- **Rename it and keep the Job.** Less to change, but every node pays for a Job that does nothing, and a drain shows up as an interrupt stage.

## Consequences

- The CR says what happens to the node, and an administrator can ask for a drain without knowing about `noop`.
- Existing CRs keep working unchanged, and their owners hear about the new name the next time they apply one. A CR nobody applies again gives no warning, so the release notes have to carry it too.
- From phase 2, one Job fewer per node per change for packages that only need a drain.
- A CR that uses `drain` is rejected by an older CRD, so rolling the operator back means changing it to `noop` first.
- The agent keeps its `no_op` interrupt for operators already released.

## References

- #981, #1148
- [Custom resource: `interrupt`](../user-guide/custom-resource.md#interrupt); [Interrupt flow](../architecture/interrupt-flow.md)
