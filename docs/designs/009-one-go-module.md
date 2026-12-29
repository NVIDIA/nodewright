# ADR-009: One Go module for the operator and the agent

## Status

**Proposed**, 2026-12-28. Answers #1212, and settles the module question [ADR-005](005-agent-owned-package-lifecycle.md) leaves open.

## Decision summary

The operator, the CLI and the agent become one Go module, `github.com/NVIDIA/nodewright`, with a single `go.mod` and `vendor/` at the repository root. `operator/` and `agent/` stay where they are, so no import path changes, and code both need lives in a new `internal/` directory beside them, such as `internal/lifecycle`.

Only the module boundary goes away. The operator, CLI, agent and chart keep their own binaries, images, versions, tags, changelogs and release branches, and `tools/` stays a separate module.

## Context

`operator/` and `agent/` are separate vendored modules, so neither can import the other's code without a `replace` directive and a vendored copy. Work now planned needs to share code:

- ADR-005 puts the stage graph in one `lifecycle` package that the agent uses first and the operator adopts later. Until they can share it, both hold the same graph.
- Package artifacts (#819) need one definition of the artifact format in both. #820 proposed a third vendored module for it, and the revised design (#1152) waits for this decision.
- The interrupt wire format is already written twice, once in the operator's API types and once in `agent/internal/interrupts`.

The separation buys little today. Every dependency the two modules share is at the same version in both, and the agent's only dependency the operator lacks is `jsonschema`. What it does give is visibility: the agent is a small static binary that runs as root on every node, and a new dependency shows up in `agent/go.mod` and `agent/vendor/`. Nothing checks it, though.

## Decision

1. **One module at the repository root.** `go.mod`, `go.sum` and `vendor/` move to the root and replace the ones in `operator/` and `agent/`. The module path is `github.com/NVIDIA/nodewright`, so `github.com/NVIDIA/nodewright/operator/...` and `github.com/NVIDIA/nodewright/agent/...` remain the import paths.

2. **The component directories do not move.** Path filters, changelogs and backports all key off `operator/` and `agent/`, and keep working.

3. **Shared code lives in a new `internal/` directory at the repository root**, next to `operator/` and `agent/`, with one package per concern:

   ```text
   go.mod, go.sum, vendor/   one module: github.com/NVIDIA/nodewright
   internal/                 shared by the operator, CLI and agent
     lifecycle/              the stage graph (ADR-005)
     artifact/               the package artifact format (#819)
   operator/                 operator and CLI
     internal/               private to operator/
   agent/                    agent
     internal/               private to agent/
   tools/                    separate module, unchanged
   ```

   A package goes in the root `internal/` only when both `operator/` and `agent/` use it; anything else stays in its component. Go enforces the boundaries: both components can import the root `internal/`, neither can import the other's `internal/`, and other projects can import none of them.

4. **An allowlist keeps the agent lean.** A Go unit test in `agent/` asks Go for every module the agent binary links, indirect imports included, and fails when the result differs from a short allowlist. Adding a dependency to the agent, directly or through shared code, then means editing that list in the same pull request. Today it holds `github.com/santhosh-tekuri/jsonschema/v6` and `golang.org/x/text`. Once there is one module, the test also fails on any package under `operator/`.

5. **Components are still released separately.** Tags, versions, images, release notes and release branches do not change. A change to shared code runs both components' CI and appears in the changelog of each component that uses it.

6. **`tools/` stays its own module.** It uses only the standard library so that a release never downloads a module.

## Benefits

The closed package artifact branch (#875) shared code through a third module, so its costs are known. One module avoids them:

- **A change to shared code is made once.** There, the operator and the agent each vendored a copy of `artifact/`, 24 files and about 3,400 lines, and every code change to it after both adopted it also had to update both copies.
- **Tests run against the code being edited.** With vendored copies, an edit has no effect in a component until someone re-vendors, and CI needs a check for stale copies.
- **No tooling per shared module.** The branch added a CI workflow and changed the merge gate, both component workflows, CodeQL, Renovate, the Makefiles and the license checks to support one module.
- **Dependencies are updated once.** Separate modules do not make updates independent: a dependency of the shared module has to move in three `go.mod` files and both vendor trees together. Even now, #1177 changed the same 77 vendored files twice.
- **The agent is better protected.** A separate module makes a new agent dependency visible in review but does not stop it. The allowlist does, including one that arrives through shared code.

Separate releases still mean a newer operator can run an older agent, so compatibility across versions needs the same care as today.

## Migration

The allowlist test comes first, while there are still two modules, so the agent is protected before the boundary goes away.

The merge is one pull request with no behavior change. It lands before the package artifact work returns, so that work can use an ordinary package in place of the module #820 proposed. `lifecycle` does not wait for it: it can start in `agent/internal`, since it uses only the standard library, and move to the root `internal/` afterwards.

Release branches cut before the merge keep two modules. Source fixes still cherry-pick to them because paths match; dependency updates have to be made there separately.

## Non-goals

- Changing how any component behaves, is configured or is versioned.
- Combining the operator and agent images or binaries.
- Publishing a Go API for other projects.

## Alternatives

- **Keep two modules and add a third for shared code**, as #820 proposed, or one third module for all of it. Needs no rework of existing CI, and an operator-only dependency update does not run the agent's CI, but every change to shared code pays the costs listed under Benefits.
- **Move the agent under `operator/`**, as the CLI is. Shares code just as well, but changes every agent path, which breaks the agent's changelog history and backports, and makes every agent change match the operator's CI filters.
- **A Go workspace with a shared vendor directory.** Keeps two `go.mod` files to hold in step, and a build outside the workspace still needs `replace` directives.
- **Copy shared code and test that the copies match.** Works for a small wire format, not for the stage graph and the artifact format.

## Consequences

- The two components can no longer use different versions of a dependency, even when one needs to hold back.
- Every dependency update runs both components' CI, including the agent's kind tests, even when only the operator uses the dependency.
- Both images build from the repository root, which needs a `.dockerignore` to keep the build context small.
- CI's Go setup, CodeQL, the license notices and Renovate's component labels, which read each component's own `go.mod` or `vendor/`, have to be reworked in the same pull request.
- `github.com/NVIDIA/nodewright/operator` gets no new versions as a Go module, because `operator/v*` tags will no longer contain a `go.mod` in `operator/`. Existing versions still resolve.

## Open questions

1. How Renovate labels a dependency update that only one component uses.
2. Whether dependency updates should skip the agent's kind tests when the agent does not use the dependency.

## References

- [ADR-005](005-agent-owned-package-lifecycle.md): the `lifecycle` package; [ADR-006](006-package-contract-v1.md): the package contract.
- #819, #820, #875, #1152: package artifacts, the shared module proposed for them, the closed implementation and the revised design.
