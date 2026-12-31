# Release Notes

Human-authored highlights, behavior changes, and upgrade steps for the CLI.
For the full commit-level log see CHANGELOG.md.

## Unreleased

The CLI now reports the operator's Status for each NodeWright on a node. This release also adds node-level columns to `node status`, fixes `reset` and changes how the CLI is packaged. Windows downloads now use `.tar.gz` in place of `.zip`.

### Added

- **`node status` shows the node-level signals.** New `NODE-STATUS` and `BOOTSTRAPPED` columns, plus `BOOTSTRAPPED-AT` in `-o wide` and the `nodeStatus`, `bootstrapped` and `bootstrappedAt` fields in `-o json` / `-o yaml`, read the `nodewright.nvidia.com/status`, `bootstrapped` and `bootstrappedAt` keys that operator v0.22.0 and later write. Against an older operator they read `unknown`. A node with these labels but no package state gets a row of its own, with no NodeWright. See [Node Status Columns](../../../docs/user-guide/cli.md#node-status-columns).

- **The CLI is published as a signed OCI artifact at `ghcr.io/nvidia/nodewright/cli:<version>`.** `oras pull --platform <os>/<arch>` downloads the same `nodewright_<version>_<os>_<arch>.tar.gz` as GitHub Releases. Rename `nodewright` to `kubectl-nodewright` after extraction (keep the `.exe` suffix on Windows). Scripts that expect `kubectl-nodewright.tar.gz` from earlier release candidates need to use the new name. Catalogs can identify the CLI via `com.nvidia.artifact.type` and locate the executable via `com.nvidia.binary.path`. The signed index carries SLSA provenance. Each platform has a signature, a CycloneDX SBOM and an OpenVEX document. The same artifact is staged to NGC.
- **An install script, `scripts/install-cli.sh`, for Linux and macOS.** `curl -sSfL https://raw.githubusercontent.com/NVIDIA/nodewright/main/scripts/install-cli.sh | sh` installs the newest stable release into `~/.local/bin`; pass `--version` for a specific release and `--dir` for another directory. It checks every digest it downloads and, when `cosign` (v2.4 or later) is installed, verifies the release signature before installing; without `cosign` it prints the command to run. See [Installation](../../../docs/user-guide/cli.md#installation).

### Changed

- **`node list` and `node status` now show the operator's Status for each NodeWright.**
  While Kubernetes retries a package, the node can read `in_progress` even when
  the package reads `erroring`. Scripts that read `STATUS` or the `status` field
  in JSON or YAML should also handle `waiting`, `blocked`, `paused` and `disabled`.
  If a deleted NodeWright leaves package state behind, its row now shows
  `unknown` even if all its packages finished successfully.
- **`node list` omits zero counts from the summary.** For example, when all three
  nodes are complete, the summary reads `Summary: 3 nodes (3 complete)`.
- **`node status -o wide` adds `STATUS` as the last column.** Existing columns
  keep their positions.

## cli/v0.5.0 - 2026-10-06

### Changed

- **`reset` and `node reset` keep a NodeWright's `cordon_<name>` annotation on nodes that NodeWright still selects.** Neither command ever uncordoned the node, and operators after v0.19.1 only release a cordon they hold that annotation for, so stripping it left the node cordoned after the re-run completed. The annotation is now removed only where no re-run will come, because the NodeWright is gone or its `nodeSelector` no longer matches the node; after that, uncordon the node yourself, but only once no other `cordon_*` or `runtimeRequiredCordon` annotation remains and nothing else placed the cordon. If the NodeWright cannot be read, the annotation is kept with a warning. A node whose only remaining NodeWright metadata is a kept cordon is no longer listed as a reset target. Against an operator after v0.19.1, older CLIs still strip the annotation: after a reset with one of them, `kubectl uncordon` the node once the re-run completes, subject to the same check. Against v0.19.1 and earlier the re-run adopts the cordon again, so no extra step is needed.

## cli/v0.4.0 - 2026-08-31

### Changed

- **`node status` now reports two cordon columns, `CORDONED` and
  `RUNTIME-REQUIRED-CORDON`.** They appear in the default table, in `-o wide`, and
  as the `cordoned` and `runtimeRequiredCordon` fields in `-o json` / `-o yaml`.
  `CORDONED` is the node's `spec.unschedulable`, whatever applied it.
  `RUNTIME-REQUIRED-CORDON` is the presence of the
  `nodewright.nvidia.com/runtimeRequiredCordon` annotation, which the operator sets
  when a `runtimeRequired` NodeWright also sets `spec.runtimeRequiredCordonAfter:
  true`. Read together they distinguish a cordon the operator will release itself
  from one that persists across later NodeWright interrupts and
  `kubectl nodewright reset` until an external actor clears it. See
  [docs/user-guide/cli.md](../../../docs/user-guide/cli.md#node-status-columns) for
  the columns and
  [docs/user-guide/runtime-required.md](../../../docs/user-guide/runtime-required.md#what-happens-when-the-taint-is-removed)
  for how to release the persistent cordon.

  **If you parse the table output positionally, check your parser.** Both columns
  are appended, so the existing columns keep their positions, but anything reading
  the last field now gets a boolean. JSON and YAML consumers are unaffected — the
  fields are additive.

  No operator version gate applies. An operator without
  `spec.runtimeRequiredCordonAfter` never sets the annotation, so
  `RUNTIME-REQUIRED-CORDON` reads `false` everywhere, which is accurate rather than
  degraded: no such cordon can exist.

## cli/v0.3.0 - 2026-08-17

### Breaking Changes

- The plugin is now invoked as `kubectl nodewright` (binary `kubectl-nodewright`)
  instead of `kubectl skyhook`. Reinstall the plugin under the new name; update any
  scripts or aliases that call `kubectl skyhook`.
- The CLI now targets the `nodewright.nvidia.com` API group and the `NodeWright`
  kind, and it reads and writes `nodewright.nvidia.com/*` node annotations. It no
  longer works against operators that only serve the legacy `skyhook.nvidia.com`
  group and `Skyhook` kind. Migration: upgrade the operator to a
  NodeWright-capable version before using this CLI; an older Skyhook-only
  operator is unsupported.

### Changed

- **The `--namespace` default moved from `skyhook` to `nodewright`, and the CLI now
  discovers the operator's namespace instead of assuming it.** The documented install
  namespace moved with the rename, but a namespace cannot be renamed in place, so
  installs that predate the rename legitimately stay in `skyhook` forever. A blind
  default change would have answered "not found" for every one of them.

  With no `--namespace`, the CLI now checks `nodewright`, then `skyhook` (printing a
  one-line note to stderr when the legacy namespace is what answered), then sweeps
  cluster-wide for an operator in some other namespace, and only then falls back to
  `nodewright` so the command's own lookup reports the specific miss. An explicit
  `--namespace` is always used verbatim, with no discovery and no note.

  Within the set of operators this CLI supports at all (NodeWright-capable ones, per
  the Breaking Changes above), the namespace change introduces **no** new
  incompatibility: the namespace is only used to locate the operator Deployment and
  package pods, and the `NodeWright` and `DeploymentPolicy` CRDs are cluster-scoped,
  so no command changes which CRs it sees. This says nothing about Skyhook-only
  operators, which remain unsupported for unrelated reasons. See
  [docs/user-guide/cli.md](../../../docs/user-guide/cli.md#namespace-resolution) for the full resolution
  order and the situation matrix.

  The cluster-wide sweep needs cluster-scoped Deployment list permission. Users
  without it lose only that last discovery step; the `nodewright`/`skyhook` probes
  and explicit `--namespace` are unaffected.

- Commands that read or write `NodeWright` resources now run a preflight check on
  the served API groups. When the cluster serves only the legacy
  `skyhook.nvidia.com` group and not `nodewright.nvidia.com`, they fail fast with
  a clear, actionable error naming both groups and telling you to upgrade to a
  NodeWright-capable operator, instead of a confusing `NotFound`. `version` does
  not run the preflight.

- `reset` and `node reset` now select nodes with any resettable Skyhook
  metadata, including status, cordon, and drain-start metadata. Nodes with a
  malformed `nodeState` annotation are reset with an empty package state instead
  of being skipped.
