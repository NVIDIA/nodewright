# NodeWright Documentation

This directory contains user and operator documentation for NodeWright. Here you'll find guides, examples, and reference material to help you deploy, configure, and secure NodeWright in your Kubernetes cluster.

## Getting Started

- [Overview](getting-started/overview.md): What NodeWright is and how it works.
- [Quickstart](getting-started/quickstart.md): Install NodeWright and run a hello-world package on one node.
- [Installation](getting-started/installation.md): Install NodeWright via Helm.
- [Argo CD installation](getting-started/argocd.md): Order operator and consumer Applications and gate sync waves on NodeWright readiness.
- [Migration from Skyhook](getting-started/migration.md): Transition guide from Skyhook to NodeWright.
- [Examples](../examples/README.md): Runnable manifests for dependencies, uninstall, ordering, secrets, runtime-required, deployment policies, and interrupts.

## Architecture

- [Operator Status Definitions](architecture/operator-status.md): Definitions of Status, State, Stage, and Condition concepts used throughout the operator.
- [Lifecycle of a NodeWright](architecture/lifecycle.md): How a NodeWright moves from apply to complete, including the check step paired with every work step in a package's stages.
- [Interrupt Flow and Ordering](architecture/interrupt-flow.md): How NodeWright handles packages with interrupts, including the interrupt sequence.
- [Strict Ordering](architecture/ordering.md): How and why the operator applies each NodeWright Custom Resource in a deterministic sequential order.

## User Guide

- [CLI Reference](user-guide/cli.md): `kubectl nodewright` commands and usage.
- [The NodeWright Custom Resource](user-guide/custom-resource.md): Field-by-field reference for the CR, plus targeting with node selectors, deployment policies, and the ignore label.
- [Deployment Policy and Compartments](user-guide/deployment-policy.md): Fine-grained rollout control with compartments, budgets, and strategies.
- [Providing Secrets to Packages](user-guide/providing-secrets.md): How to securely provide secrets to NodeWright-managed packages.
- [Runtime Required](user-guide/runtime-required.md): How to use the runtime required taint and feature.
- [Taints](user-guide/taints.md): Taint management in NodeWright.
- [Uninstall](user-guide/uninstall.md): Controlled uninstall of packages from nodes.

## Operations

- [Kubernetes Support](operations/kubernetes-support.md): Supported Kubernetes versions and compatibility.
- [Resource Management](operations/resource-management.md): How NodeWright manages CPU/memory resources using LimitRange.
- [Operator Resources at Scale](operations/resources-at-scale.md): CPU and memory considerations as cluster and package counts change.
- [Versioning](operations/versioning.md): Version scheme and compatibility.
- [Artifact Locations](operations/artifact-locations.md): Where the images, chart and CLI are published today, and everywhere they were published before.

## Observability

- [Metrics](observability/metrics.md): Prometheus metrics, Grafana dashboards, and monitoring setup.

## Security

- [Package Policy](security/package-policy.md): Opt-in chart setting that restricts which packages, registries and versions may run, and who may add, change or remove them.
- [Kyverno Policy Examples](security/kyverno/README.md): Example Kyverno policies for restricting images or packages.

## Contributing

- [Contributing Guidelines](https://github.com/NVIDIA/nodewright/blob/main/CONTRIBUTING.md): Find an issue, claim it and submit a pull request.
- [Local Development](contributing/development.md): Set up a local Kubernetes cluster for development and testing.
- [CI Test Pools](contributing/ci-test-pools.md): See how NodeWright splits its end-to-end tests into parallel CI jobs.
- [Agent Rules](contributing/agent-rules.md): Learn how the coding agent guide is organized and how to add or change a rule.
- [Release Process](contributing/release-process.md): Follow the steps to release a NodeWright component from a release branch.
- [Releases](contributing/releases.md): Find where each final release of NodeWright and Skyhook was published.
