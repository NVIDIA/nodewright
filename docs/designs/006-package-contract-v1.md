# ADR-006: The package contract for v1

## Status

**Proposed**, 2026-11-24. Answers #438. Renaming the paths is left to #437.

## Problem

The author of a package knows how it has to be run, but has no way to say so in the package. Everyone who uses it has to find out, and repeat it in their own NodeWright.

- **Mistakes are easy and costly.** A kernel package needs a reboot. A CR that leaves the reboot out rolls out a kernel that no node is running.
- **The same settings are copied into every CR**: which interrupt, which config keys need a service restart, how long a driver build takes.
- **A package cannot say what it needs first.** If it relies on another package, only its documentation can tell the user.
- **The names have to be settled before v1.** Packages read paths and variables that still say `skyhook`. v1 freezes them, and renaming them breaks every existing package at once. This ADR settles the variables (#438); the paths are #437.

Off Kubernetes this ADR fixes the first two right away. On Kubernetes the CR has to keep repeating the settings the operator acts on before a run, such as the interrupt, until the operator can read them from the package (#819).

## Decision summary

A package declares everything about itself in one manifest, `config.json` schema v2: what it is, what it requires and the steps it runs, which callers never change, and default settings for how it runs, which a caller can override. The settings are the ones the package author knows: its interrupt and config interrupts, `configMap` and `env`, its stage timeout and graceful shutdown, and, for callers off Kubernetes, whether it supports uninstall. On Kubernetes the NodeWright CR's per-package fields are the override; off Kubernetes `agent run` takes them in a file ([ADR-005](005-agent-owned-package-lifecycle.md)). Cluster concerns (image, resources, placement, budgets) stay on the CR and never appear in a package.

Steps of a v2 package see `NODEWRIGHT_*` variables; a v1 package's steps keep the `SKYHOOK_*` ones. The paths keep their names for now (#437). v1 packages keep working with no change.

## Context

A package is described in two places. `config.json` in the package image holds its identity (`package_name`, `package_version`), `root_dir` (files the agent copies onto the host), its steps per mode, and `expected_config_files`, the configmap keys without which the agent fails. The NodeWright CR holds, per package, settings the package author knows (`interrupt`, `configInterrupts`, `configMap`, `env`, `dependsOn`, `stageTimeout`, `gracefulShutdown`, `uninstall`) next to cluster concerns (`image`, `containerSHA`, `agentImageOverride`, `resources`). `config.json` has a per-step `requires_interrupt` that the agent parses but never acts on.

The two halves also disagree on style: `config.json` is snake_case, the CR camelCase.

Every package image reads `/skyhook-package/config.json`. Steps see five `SKYHOOK_*` variables: `SKYHOOK_DIR`, set by the agent, and `SKYHOOK_RESOURCE_ID`, `SKYHOOK_NODE_ORDER`, `SKYHOOK_ROOT_DIR` and `SKYHOOK_LOG_DIR`, set by the operator on the Job before it can read the package's `config.json`. The operator keeps flags, history and logs on every node under `/var/lib/skyhook` and `/var/log/skyhook` (`COPY_DIR_ROOT`, `AGENT_LOG_ROOT`), log collectors on user clusters watch those paths, and the agent falls back to `/etc/skyhook` when no state root is given.

## Decision

1. **One manifest per package.** `config.json` schema v2 holds identity, `root_dir`, steps and what the package requires (decision 10), which no caller overrides, including [ADR-007](007-needs-interrupt-before-cordon.md)'s `needs-interrupt` mode and opt-in, and a `settings` section with the package's defaults for the settings listed above, with the CR's field names. Schema v2 uses camelCase throughout.

2. **Only settings can be overridden.** A caller supplies a partial `settings`: on Kubernetes the CR's per-package fields, off Kubernetes the `agent run` settings file. Cluster concerns are never part of a package.

3. **Overrides merge by field.** `interrupt`, `stageTimeout` and `gracefulShutdown` are replaced whole; `configInterrupts`, `configMap` and `env` merge by key (by `name` for `env`), the override's value winning. An override can remove an interrupt the package declares. A `configInterrupts` key must match a key of the merged `configMap`, which today's webhook cannot check, since it sees only the CR and would reject an override of a key the package supplies. So the operator checks it once it reads the package: a key that matches nothing sets a condition on the CR naming the package and key, as `DependencyGraphInvalid` does, and no work for that package starts. Whether admission checks it too depends on measuring how reliably the operator can read a package's settings from the registries users run, credentials included, within about 20 seconds of a 30-second webhook timeout. If it can, the webhook runs the same check when it reads the settings in time and admits the CR when it cannot; if not, the operator's check stands alone.

4. **Shapes follow the CR where the agent can honor them.** `configMap` is the CR's map of key to contents, and a `requiredConfig` list of keys the caller must supply replaces `expected_config_files`. `env` in a package or the settings file takes only `name` and `value`; `valueFrom` stays a CR-only override that Kubernetes resolves. `requires_interrupt` is dropped.

5. **A caller reads the defaults it acts on before a run.** The interrupt, config interrupts and timeouts shape what a caller does before or around a run, so it reads them without running the package: `agent run` reports them (ADR-005 decision 1), and the operator reads them from a package artifact it inspects (#819, #820). The agent applies `configMap` and `env` defaults itself. A legacy image cannot be inspected, so on Kubernetes the CR stays the only source of those fields for it, as today. Until the operator can read them, the agent refuses them: a v2 package that declares an interrupt, config interrupts or timeouts fails its stage, before any step or the `root_dir` copy and naming the CR fields to set instead, unless the operator tells the stage Job that it read this package's settings. So a declared interrupt is never silently dropped, and the agent and operator halves can ship separately. `agent run` accepts them, since it reports them to its caller.

6. **`dependsOn` and uninstall support stay on the CR on Kubernetes.** Admission validates both from the CR alone, so the operator does not read them from the package. `dependsOn` is the administrator's ordering and has no counterpart in the package. A package's declaration of uninstall support serves `agent run`, which refuses an uninstall the package does not support.

7. **Steps of a v2 package see NodeWright variable names.** The operator keeps passing `SKYHOOK_*` variables to the agent, since it sets them before it knows the schema version. For a v2 package the agent gives its steps the five step-visible variables as `NODEWRIGHT_*`, resolves `env:` step arguments against those names, and removes the `SKYHOOK_*` names; a v1 package's steps see what they see today.

8. **The paths keep their names for now.** This ADR uses the names the code has today, so the docs and the code agree. Renaming them is #437, and the change that renames them updates the docs with it. It has two things to solve. The operator mounts configmaps and node metadata inside `/skyhook-package` before it can know a legacy image's schema version, and package build files and step scripts hard-code that path. Moving `/var/lib/skyhook`, `/var/log/skyhook` or the `/etc/skyhook` fallback strands completed work on every node and breaks users' log collection, unless it comes with a migration.

9. **v1 stays supported.** The agent reads both schema versions. A v1 package has no defaults, so the CR or the `agent run` caller supplies every setting, as today.

10. **A package can say what it requires, and nothing resolves it.** `requires` lists other packages by their own name, each with a `description` of what it is and the `image` it is published as, in the CR's form, with no tag or digest. Both are mandatory, and both are for a person: the author has to say where the package comes from, but nobody has to use that image. Before `apply` or `upgrade` runs a step, the agent checks its history for each name. One that is not installed is reported with its `description` and `image`, so whoever reads it knows what to add, and can use their own mirror of it. Only the name is used: nothing is fetched and no version is chosen. The `description` and `image` are shown as plain text, with a length limit, and never acted on. A package can also give a `description` of itself. The caller, never the package, chooses what a missing requirement does: strict stops before any step runs, and warn reports it and carries on, as `dpkg` does with and without `--force-depends`. `agent run` is strict unless told otherwise. On Kubernetes the default is warn, because history is kept per NodeWright and a package installed by another NodeWright would look missing; an optional field on the CR's package makes it strict. The caller can also name requirements to assume installed, such as one built into the OS image. Those are not checked or reported in either mode, and the rest still are.

### Example

An illustration, not the schema: names can change, and most fields are left out. The package says what its author knows, in `config.json`:

```json
{
  "schemaVersion": "v2",
  "packageName": "gpu-driver",
  "packageVersion": "2.0.0",
  "description": "GPU kernel driver",
  "requires": [
    {
      "name": "tuning",
      "description": "Kernel settings the driver expects",
      "image": "ghcr.io/nvidia/nodewright-packages/tuning"
    }
  ],
  "settings": {
    "interrupt": {"type": "reboot"},
    "stageTimeout": "30m",
    "configMap": {"driver.conf": "log_level=info"},
    "configInterrupts": {"driver.conf": {"type": "service", "services": ["containerd"]}}
  },
  "modes": {"apply": [{"name": "build", "path": "build.sh"}]}
}
```

The caller gives only what is different on its machines. This is an `agent run` settings file; on Kubernetes, `stageTimeout` and `configMap` go under the package in the NodeWright:

```yaml
schemaVersion: v1
stageTimeout: 1h              # these machines are slow to build
configMap:
  driver.conf: log_level=debug
assumeInstalled: [tuning]     # built into our OS image
```

The package then runs with both:

```yaml
interrupt: {type: reboot}     # from the package
stageTimeout: 1h              # from the caller
configMap:
  driver.conf: log_level=debug                              # from the caller
configInterrupts:
  driver.conf: {type: service, services: [containerd]}      # from the package
```

## Non-goals

- Cluster concerns in a package: image, resources, placement, budgets.
- Overriding identity, `root_dir`, steps, return codes or idempotence.
- Package artifacts and their inspection, which #819 and #820 define.
- Renaming the paths, which is #437, or the variables the operator passes to the agent.

## Alternatives

- **Keep `config.json` and the CR apart and add a run spec for `agent run`.** A third shape, and the package author still cannot declare defaults.
- **Merge, and let a caller override anything.** Overriding steps breaks what the author guarantees, and completion flags stop matching the work they record.
- **Give every package both `SKYHOOK_*` and `NODEWRIGHT_*`.** Needs a deprecation window and a way to tell which name a script read; the schema version settles it per package.
- **Move a v2 package's payload to `/nodewright-package`.** The operator mounts into the payload directory before it can read a legacy image's schema version, and existing build files would all change.
- **Install what a package requires, from the image it gives or by looking up its name.** Breaks when images are mirrored, needs something to choose a version, and lets one package bring in another that runs as root and that no administrator listed.
- **Fail when the CR's interrupt differs from the package's.** Needs the operator to pass the CR's interrupt to every stage, blocks a CR that removes the interrupt on purpose, and catches the mistake only after it is made.
- **A feature flag, a long-lived branch or a held release.** A flag can be turned on before the operator half exists, a branch drifts from `main`, and holding the agent release also holds `agent run`.
- **Rename the host directories now with a dual read.** Completed work survives, but log collectors and the operator's configuration break without a migration plan.

## Consequences

- An `agent run` caller restates nothing the package author knows.
- On Kubernetes, CRs keep restating the settings the operator acts on before a run until it inspects packages, which covers artifacts only (#819). Until then a v2 package that declares them fails on Kubernetes, so its author cannot ship those defaults there before the operator honors them; `configMap` and `env` defaults work as soon as the agent ships v2.
- A v2 package needs an agent that reads v2; an older agent fails its stage, so a package that must run on older agents stays v1.
- The agent maintains two schema versions and two sets of step variable names until a later decision retires v1.

## Open questions

1. How a CR override removes an interrupt the package declares, since an absent field and a removed one look the same.
2. When schema v1 is retired.
3. How the agent can see packages installed by another NodeWright, which would let strict be the default on Kubernetes too.

## References

- #437, #438: the names; #819, #820: package artifacts and their metadata; #310: the rename.
- [ADR-001](001-uninstall-enhancement.md): `uninstall.enabled`; [ADR-005](005-agent-owned-package-lifecycle.md): `agent run`, which takes the override off Kubernetes.
- [`agent/internal/config/schemas/v1/`](../../agent/internal/config/schemas/v1/): schema v1.
