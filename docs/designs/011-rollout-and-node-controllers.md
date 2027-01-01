# ADR-011: A rollout controller and a node controller

## Status

**Proposed**, 2026-12-30. Answers #1260. Builds on ADR-008 ([#1159](https://github.com/NVIDIA/nodewright/pull/1159)), which has to be accepted first.

## Problem

The operator handles every node of every NodeWright in one pass. That was simple when it was small, but it costs more as clusters and features grow.

- **One bad node can hold up the others.** The pass does its work in turn, so a slow or failing step on one node delays the rest.
- **It gets heavier with every node**, including the nodes that have nothing to do. A change to any node can start a pass over all of them.
- **It is hard to change safely.** Choosing nodes, deciding what a node does next and doing it are mixed together, and some decisions are made in more than one place. A small feature has to be fitted into code that touches everything, and it is hard to tell what else it affects.

## Decision summary

The main reconcile, which handles every node of every NodeWright in one pass, is split in two. A rollout controller decides which nodes may work, one NodeWright at a time. A node controller does the work, one node at a time. They never call each other: the rollout controller writes an assignment into the node's state object, and the node controller acts on it, as a Deployment and its ReplicaSets do.

Users see no change, apart from one fix to when a node drains (decision 4). The CRD, the rollout rules and what runs on a node stay as they are.

## Context

One pass loads every NodeWright and every Node, pairs them, decides, acts and saves. The wrappers in `operator/internal/wrapper` were built for it: they keep a CR, a Node and its state together and gather changes into one write per object. Each new need has become another handler over all the nodes, and 41 functions in the controller now loop over them. Few have to: choosing a batch, `sequencing: all`, the config change gate, and the NodeWright's own status.

- **Memory.** Each pass copies every Node twice, beside the cached copy.
- **One worker** runs the pass.
- **Several writers share a node's state.** The pass, the Job controller and the Pod controller all write it, so each merges the others' changes (#448).
- **Work on a node writes to the shared NodeWright status**, which reaches 1 to 3 MB on a cluster of a few thousand nodes (#857, #858).
- **Nothing saved says that a node may work.** `status.nodePriority` is close, but a node can keep its entry there while another node takes its place in the batch.
- **A decision cannot be asked for without acting on it.** `uninstallCandidates` and `nodeNeedsInterruptDrain` exist to repeat decisions made elsewhere.

## Decision

1. **The rollout controller decides which nodes may work.** It works on one NodeWright at a time, from a short summary of each node: its compartment, its status, and whether it can be worked on now, meaning its taints are tolerated, it is not marked to be ignored, and no higher-priority NodeWright has to finish there first. It owns batches, budgets, `sequencing`, the config change gate, and the NodeWright's status and conditions. It never touches a Node, a Job or package state.

2. **An assignment is the permission to work.** It is an entry in the `spec` of the node's ADR-008 object that says "this NodeWright may work on this node". It names the NodeWright, the packages, versions and config it was given for, and the node's order in the rollout. Only the rollout controller writes or removes it. The number of nodes that can have an assignment from the same NodeWright at once, not counting those on hold (decision 5), is set as today: by the budget, or, with a DeploymentPolicy, separately for each compartment, by its `strategy` if it has one and by its budget if not. For example, with field names left to ADR-008 and the implementation:

   ```yaml
   kind: NodeWrightNodeState
   metadata:
     name: gpu-node-7
   spec:                        # the rollout controller writes this
     assignments:
       - nodeWright: gpu-stack
         id: 8f3a
         order: 3
         packages:
           - {name: tuning, version: 1.2.3, configHash: 5d41}
           - {name: gpu-driver, version: 2.0.0, configHash: 9b7e}
   status:                      # the node controller writes this
     nodeWrights:
       - name: gpu-stack
         assignment: 8f3a       # the one this status is about
         status: in_progress
         packages:
           - {name: tuning, version: 1.2.3, stage: config, state: complete}
           - {name: gpu-driver, version: 2.0.0, stage: apply, state: in_progress}
   ```

   A node with no assignment starts nothing. Its `status` stays, as the record of what is installed.

3. **The order is given once.** `SKYHOOK_NODE_ORDER` comes from the assignment and does not change while the node works.

4. **The node controller does the work.** It works on one node at a time, several nodes in parallel, and never looks at another node. So a node no longer drains for a package that only another node is uninstalling. Today it can, after its own uninstall was cancelled, because `uninstallCandidates` collects packages from every node. It reads the node's assignments, carries them out in priority order, and records progress in the object's `status`, including what a drain is waiting for, which the rollout controller reports in the NodeWright's conditions. It also records finished Jobs and failed attempts, which the Job and Pod controllers do today, so package state has one writer. As today, it does not record a config stage that ran on config that has changed since; the stage runs again.

5. **A node does not end its own assignment.** The node controller records in `status` that the work is complete, and the ID of the assignment it completed. The rollout controller counts the result, removes the assignment, and only then may assign another node. It ignores a result for any other ID, so work finished under an assignment that has been replaced never ends the new one.

   A node that can no longer be worked on (decision 1), such as one that is now ignored, has its assignment put on hold instead. It stops counting towards the limit and starts nothing new, but a Job already running is not stopped. When the node can be worked on again, it goes on with the same order, once there is room. As today, a node that is rebooting, or has work in flight when a higher-priority NodeWright arrives, is not put on hold.

6. **Assignments are counted from the API server, not the cache.** A cache can miss one written a moment ago, and too many nodes would work at once. The rollout controller reads the current assignments directly before it adds one, and only then.

7. **An assignment is only good for what it names.** When a package or version changes, or a config change is let through (decision 1), a node that is mid-work has its assignment replaced with a new one, with its own ID and the same order, and goes on, and the others wait for theirs, as today. Before it starts each stage, the node controller checks that the assignment is current and not on hold, that the node is not ignored, and that the NodeWright is not paused or disabled. A stage that starts just as a hold is written counts as already running, and finishes.

8. **Node work decides first, then acts.** What to do next on a node is a function of that node, its assignments and the NodeWrights they name. It returns a list of actions and changes nothing.

9. **Decisions use internal types, not the CRD's.** The functions that decide, for a node and for a rollout, take plain types with only what a decision needs. The CRD, the per-node object and the Node are converted to them where they are read, in hand-written code. So once the API is frozen the operator's code can still change, and a change in it cannot reach the API unless someone writes it there. A test fails if the package that decides links the API types or `k8s.io`. Code that these steps do not move keeps using the CRD types.

### Example

A rollout to two nodes with a budget of one. The controllers only write to the nodes' state objects, and neither calls the other:

| Who | Writes | Where |
| --- | ------ | ----- |
| Rollout controller | an assignment for `gpu-stack`, `order: 0` | `gpu-node-1`, `spec` |
| Node controller | `in_progress`, and `complete` when the work is done | `gpu-node-1`, `status` |
| Rollout controller | removes the assignment | `gpu-node-1`, `spec` |
| Rollout controller | an assignment for `gpu-stack`, `order: 1` | `gpu-node-2`, `spec` |

And one decision about a node (decision 8), with names only for illustration. The function is given this:

```yaml
node: {name: gpu-node-1, cordoned: true, drained: true}
assignment: {nodeWright: gpu-stack, packages: [tuning, gpu-driver]}
installed:
  - {name: tuning, stage: config, state: complete}
```

and returns this, which the caller then carries out:

```yaml
actions:
  - {type: runStage, package: gpu-driver, stage: apply}
```

### Steps

Each step ships on its own and changes no behavior, except for the drain fix in step 1. A pull request for a step does not edit an end-to-end check.

| Step | Change |
| ---- | ------ |
| 0 | End-to-end tests, passing on the current operator: the limit on nodes at once is never exceeded, with a budget and with a strategy, a node ignored while it works, a restart mid-rollout, nodes finishing out of order, a config change on a failing node. ADR-008 implemented. |
| 1 | The node picker writes assignments, and the current pass works only on assigned nodes. In its own pull request, a node goes by its own state alone when it decides whether to drain for an uninstall (decision 4). |
| 2 | Work on a node moves into one function that sees one node (decision 8) and takes internal types (decision 9), still called by the pass. Old and new decisions are compared before the old ones are deleted. |
| 3 | The node controller calls that function, and takes over recording finished Jobs and failed attempts. Job and Pod events then only wake it, and the Job and Pod controllers stop writing package state. |
| 4 | What is left of the pass becomes the rollout controller, reading summaries. |

## Non-goals

- Changing the CRD, the rollout rules, or the agent.
- Moving the stage order into the agent, which is ADR-005 phase 3. It would later replace most of what the node controller decides.
- Moving the whole operator off the CRD types at once. Decision 9 covers the code these steps rewrite; the rest can follow.
- Serving more than one CRD version, which needs a conversion webhook whatever types the operator uses inside.

## Alternatives

- **Keep the single pass and tidy it.** Clearer code, but memory, the shared status and the single worker stay.
- **One controller that calls the others.** The same pass under another name.
- **Keep the picks in the NodeWright's status.** One object that every node's work depends on and that grows with the cluster, which is the problem being solved.
- **One object per node and NodeWright**, holding one assignment. Fewer shared writes, but a node's work then has to be put in order across several objects. ADR-008 weighs the same choice.
- **Remember recent assignments in memory instead of reading them directly.** Cheaper, and what some Kubernetes controllers do, but it is lost on a restart, which is when a mistake is most likely.
- **Decide on the CRD types directly.** Less code, and most operators do it, but the types freeze with the API and the operator's code with them.
- **Page through the nodes in one pass.** The operator watches every Node, so the cache holds them all anyway. The cost is in the copies and in doing all the work in one pass.

## Consequences

- Memory beyond the cache depends on how many nodes are being worked on, not on how many there are.
- A stuck node, or a failed write, holds up only itself. It keeps its assignment, so it still counts towards the limit.
- A deleted Node takes its assignments with it, so it stops counting towards the limit without cleanup code.
- There is a short delay between a node being assigned and its work starting, and between its work finishing and the next node being assigned.
- Several node workers act at once, so anything they share, such as eviction limits, has to be safe for that.
- A new field that affects a decision has to be added to the CRD, the internal type and the conversion. A test has to catch one that is not converted.
- Two controllers are harder to follow in a log than one pass. Events and logs have to name the assignment.

## Open questions

1. Whether uninstalls started by deleting a NodeWright wait for an assignment like other work, and which controller releases the finalizer.
2. How many nodes to work on in parallel by default.
3. What reading the assignments directly costs on a cluster of a few thousand nodes.

## References

- ADR-008 ([#1159](https://github.com/NVIDIA/nodewright/pull/1159)): the per-node object; ADR-005 ([#1086](https://github.com/NVIDIA/nodewright/pull/1086)): the agent owns the lifecycle
- #382, #448, #839, #857, #858, #1007, #1048
- [ADR-003: Package execution as Jobs](003-package-execution-as-jobs.md); [Interrupt flow](../architecture/interrupt-flow.md); [Ordering](../architecture/ordering.md)
