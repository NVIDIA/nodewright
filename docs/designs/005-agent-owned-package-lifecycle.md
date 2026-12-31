# ADR-005: The agent owns the package lifecycle on a machine

## Status

**Proposed**, 2026-11-24. Answers #1084.

## Problem

A package can only be applied correctly by the operator, on a machine that is already a Kubernetes node. The agent knows how to run one step, but only the operator knows which step comes next.

- **Machines without the operator are left out.** Anyone building an OS image, preparing a host before it joins a cluster, or running a host with no cluster has to write the lifecycle again or go without the package.
- **Packages and the agent are not tested the way they run.** The test suites run in containers and on kind, so an interrupt never reboots a real machine, and the agent's reboot handling is covered only by unit tests (#1022, #1038).
- **Ordering the steps on a node is where operator bugs cluster** (#868, #869, #870, #887, #1069). This ADR does not fix that by itself: it puts the rules in one place that the operator can adopt later.

## Decision summary

The NodeWright agent takes over the sequencing of a package's lifecycle on one machine, so that any caller can apply a package correctly without reimplementing the operator's logic: the operator, a provisioning tool, an image build, a test harness, or a host with no Kubernetes. Decisions that need knowledge of the cluster (cordon, drain, the interruption budget, deployment policy, ordering, merging interrupts across packages) stay with the caller that orchestrates it.

The first step is an opt-in subcommand, `agent run`, that takes one package from a starting stage to the end of its lifecycle. Phase 1 changes only the agent: the operator keeps its behavior, the per-stage CLI changes only to accept plain JSON interrupts (decision 7) and ADR-006's schema v2, and a later ADR decides how the operator adopts `agent run`.

This ADR relies on [ADR-006](006-package-contract-v1.md) for a package's default settings and the NodeWright variable names, which ship in the same agent release, and on a later ADR, the module ADR, for how the operator and the agent share Go code so both import the `lifecycle` package. Where the VM tests live and how CI runs them is left to an issue filed with this ADR's implementation issues: decision 9 says what they must prove.

## Context

The rules for a single step live in the agent: config validation, returncodes, idempotence flags, `-check` results, and performing an interrupt, including detecting a completed reboot. The order those steps run in lives only in the operator (`NodeState.NextStage`), which runs one Job per stage.

The VM harness designed in NVIDIA/nodewright-packages#152 and #153 needs something to sequence stages and deliberately does not write a second sequencer.

Moving per-node sequencing and interrupt bookkeeping to the node may simplify the operator; the ADR for operator adoption decides.

## Decision

1. **`agent run` runs a whole lifecycle from a starting stage.** It takes a package directory, an optional settings file and a starting stage (`apply`, `upgrade`, `config` or `uninstall`), and runs that stage and every stage that follows it, in the operator's current order and check pairing. The starting stage says what kind of change this is, not where to resume, which the agent works out itself (decision 4). A `config` run takes the changed configmap keys. Without running a stage, it can also report the stages it would run and the effective settings, including the interrupt, so a caller knows before a run whether to drain, and answer the `needs-interrupt` question from [ADR-007](007-needs-interrupt-before-cordon.md). It is dispatched before the per-stage parser, so `agent MODE ...` keeps its behavior apart from decision 7.

2. **The caller's settings override the package's defaults.** The settings file holds the settings [ADR-006](006-package-contract-v1.md) makes overridable, with the NodeWright CR's field names, plus its own `schemaVersion`, and is merged over the package's defaults as ADR-006 decides; a caller with nothing to override passes none. An agent rejects a file version it does not know.

3. **Each interrupt has an explicit owner.** The agent performs it, and continues when the caller re-invokes the same command after a reboot, or the caller does, performing or merging it before re-invoking the command. The agent sees for itself that a reboot happened, from the host's boot ID. It cannot see a service restart, so there the caller confirms with the run's ID, which the agent gave it with the request; an ID for another run, or given before the run asked, is refused. The operator would always own its interrupts. Cordon and drain stay with the caller, which drains before the first stage of a run that includes an interrupt, as the operator does today.

4. **A run is identified by its spec, and resumes without doubling work.** A run is a package version, a starting stage and a digest of the effective settings and changed keys: re-running it resumes at the first incomplete stage, and a different starting stage or digest replaces it, finished or not, carrying over an interrupt the package still owes (#887). Each run gets its own resource ID, as each NodeWright generation does, so an earlier run's interrupt markers never complete a new run's interrupt. The report and the `needs-interrupt` answer never form or replace a run and write no run state. Every agent invocation, `agent run` or a per-stage `agent MODE ...` from an operator Job, takes a lock on the package's state directory and, as `apt` does, fails at once naming the holder if another invocation has it; an `agent run` and an operator stage never share a state directory (decision 5). Each step runs in its own cgroup, so an invocation also fails at once, naming the processes, while the cgroup of a step from an earlier invocation still holds any, even after the agent that started it was killed. A step of a v2 package must not leave processes running: when it exits, the agent kills what remains in its cgroup and fails the step, naming what it killed, so a long-lived service is started through the host's init system. A v1 package keeps today's behavior: what its steps leave running is killed when its stage ends, without failing it, as the end of the operator's pod kills it today. A v2 package and `agent run` require cgroup v2 and fail on a host without it, as the kubelet does by default from Kubernetes 1.35; a v1 package that the operator runs on such a host runs as today, without per-step cgroups, and its pod ends what its steps leave running. The kernel releases the lock when its holder exits and a reboot empties every cgroup, so a crash or reboot leaves nothing behind; an agent from before this ADR takes no lock and makes no cgroups. So the agent allows one run per package at a time, never starts a stage while a step from an earlier invocation is still running, and relies on steps staying safe to re-run, the package contract since [ADR-003](003-package-execution-as-jobs.md).

5. **On-host state has the same shape as an operator-applied package, under its own roots.** The agent derives the copy, root and log directories from an owner name, under `/var/lib/nodewright/<owner>` and `/var/log/nodewright/<owner>`, laid out as the operator's are under `/var/lib/skyhook/<nodewright>` and `/var/log/skyhook/<nodewright>`, and the resource ID from the owner name and the run. The roots differ, so an `agent run` never shares state with a NodeWright, whatever owner name its caller picks; the operator's paths keep their names ([ADR-006](006-package-contract-v1.md)). An owner name cannot contain `_`, which separates the resource ID's fields.

6. **The stage graph lives in one `lifecycle` package.** It holds the stage vocabulary, the order stages run in, config-interrupt matching, owed interrupts (#887) and interrupt merging, imports only the standard library, and replaces the agent's `stage` package. It is internal and unversioned: the CRD, the node state, the package manifest and `agent run`'s files keep their own versioned types and convert to and from `lifecycle`'s in hand-written code. So a change inside `lifecycle` cannot reach a public format unless someone writes it into that format's types and conversion, and the conversion is where an internal change is hidden from users. The agent uses it from phase 1; the operator switches to it in phase 2, proven by equivalence tests against its current functions. Phase 2 depends on the module ADR; if that is not accepted, how the operator shares `lifecycle` needs a decision of its own.

7. **Interrupts are plain JSON.** Everything `agent run` reads or writes shows an interrupt as plain JSON. The per-stage CLI also accepts plain JSON in `INTERRUPT_DATA`, alongside base64, so the operator can stop encoding without a flag day.

8. **The interface is a public, versioned contract.** The flags, settings file, run state, result file and exit codes are versioned with the agent and documented in `agent/README.md` by the implementing pull request. An agent from before this ADR rejects `agent run` with its flags as a usage error, and for a call of two to four arguments logs a warning and exits 0 without doing anything, so callers check `agent --version` first and treat a missing result file as failure.

9. **The release waits for a real reboot.** The agent release that ships `agent run` waits until, on a real VM against its release candidate, an agent-owned reboot, a caller-owned reboot and a hard reset during `apply` each resume correctly without re-running completed stages.

10. **A new run never hides unfinished work.** The agent's history file says which version is installed, and a starting stage that does not fit it is refused: `apply` over another version, `upgrade` when nothing or the same version is installed, and `config` while the version is not installed or an `apply` or `upgrade` has not finished. A run that replaces one whose `post-interrupt` did not finish runs `post-interrupt` too. `uninstall` is allowed on an install that never finished, since a broken one could not be removed otherwise. A new run repeats every step, including those marked to run once, which only a resumed run skips.

11. **Run state is separate from history.** History records finished changes, and the run state records the current one. Both files are versioned, and read by converting each version to the agent's internal types, so an agent can resume a run an older one started. That includes the digest that identifies a run, which is computed from a fixed format. Run IDs keep counting after an uninstall, so a marker left by an old run is never taken for a new one's.

### Example

An illustration, not the interface: names and output can change. A package that needs a reboot, on a host with no Kubernetes:

```console
$ agent run apply --package ./gpu-driver --plan     # runs nothing
stages: [apply, config, interrupt, post-interrupt]
interrupt: {type: reboot}                           # so move workloads away first

$ agent run apply --package ./gpu-driver
apply: complete
config: complete
interrupt: rebooting

$ agent run apply --package ./gpu-driver            # same command, after the reboot
interrupt: complete
post-interrupt: complete
```

### Phases

| Phase | Change | Ships as |
| ----- | ------ | -------- |
| 1 | `lifecycle`; `agent run` with both interrupt owners, run state and results; plain JSON in `INTERRUPT_DATA` | agent minor release, with ADR-006's schema v2 |
| 2 | the operator's stage graph, completion, interrupt and merge logic call `lifecycle`, no behavior change | operator release |
| 3 | the operator runs packages through `agent run`, behind an option | operator release, with its own ADR |

The per-stage CLI stays for operators already released. It is deprecated once the operator runs packages through `agent run` by default, and removed when no supported operator uses it.

The phase 3 ADR must settle status granularity, how many Jobs a rollout creates, what the operator stops doing, per-stage timeouts, how the operator tells a reboot from a failed run when one pod runs every stage (#709; #1069 covers only the interrupt container), and migrating nodes mid-lifecycle.

## Non-goals

- Changing the operator in phase 1.
- Cluster decisions: cordon, drain, budgets, deployment policy, ordering, pause and disable.
- Several packages in one run, or installing or ordering the packages one needs. `agent run` only checks that what a package requires is installed, and by default stops if it is not ([ADR-006](006-package-contract-v1.md) decision 10).
- Fetching packages; phase 1 takes a directory, and an OCI reference follows #819.
- Restarting itself after a reboot; the caller re-invokes.
- Stopping `agent run` and a NodeWright from managing the same package on one host. Neither sees the other's state, so the caller has to use one or the other.
- Re-applying a completed run after an unrelated reboot. That is `REAPPLY_ON_REBOOT` in the operator, which keeps it, since phase 2 shares only `lifecycle`.

## Alternatives

- **A sequencer in each caller.** Every caller's copy of the stage graph drifts from the operator's.
- **The agent making cluster decisions.** Ties the package runner to one orchestrator.
- **Changing the per-stage CLI, or making multi-stage the default.** Breaks the operator contract; an opt-in subcommand does not.
- **Deriving the starting stage from on-host state now.** The likely end state, but config-change detection needs configmap digests on the host and agreement with the operator's node state.
- **A new word for what the caller wants**, such as an `install` intent. Names the same four cases as the starting stages, one of them differently.
- **A systemd unit that resumes after a reboot.** A host service the operator does not need.
- **Keeping the graph in the agent and copying it into the operator.** Repeats the duplication the interrupt wire format already has.
- **A separate shared Go module for `lifecycle`, like the `artifact` module #820 proposed.** A third vendored module to share one package; the module ADR weighs it against one module for both.

## Consequences

- Any caller can apply a package with its real lifecycle rules, and the VM harness can run whole lifecycles without a sequencer of its own.
- The agent's reboot path gets end-to-end coverage before the release that depends on it.
- The agent gains a public interface to keep compatible under `docs/operations/versioning.md`.
- Until phase 2, `lifecycle` and the operator hold the same graph twice.
- A v2 package and `agent run` need cgroup v2, and a v2 package starts a long-lived process through the host's init system, since a step that leaves one running fails. A v1 package run by the operator behaves as today.

## Open questions

1. Whether the agent should compute changed configmap keys itself from a digest in the run state, the first step towards deriving the starting stage.
2. Whether runs should stream per-stage events for callers that want progress.
3. A read-only `verify` command that re-runs the current version's `-check` stages for drift detection, building on the `needs-interrupt` question of [ADR-007](007-needs-interrupt-before-cordon.md).
4. Whether steps should learn that the agent is stopping, for example through a deadline or a forwarded signal.

## References

- #194, #819, #820, #868, #869, #870, #887, #1022, #1038, #1069, #437, #438, #981
- [ADR-003: Package execution as Jobs](003-package-execution-as-jobs.md); [ADR-006: The package contract for v1](006-package-contract-v1.md); [Interrupt flow](../architecture/interrupt-flow.md), [Lifecycle](../architecture/lifecycle.md)
- NVIDIA/nodewright-packages#152 and #153: the VM harness and first consumer of `agent run`
