# Node Metadata ConfigMaps Test

Installs the chart with `controllerManager.manager.env.nodeMetadataConfigMaps: "true"` and checks the per-node `<nodewright>-<node>-metadata` ConfigMap end to end. The nodewright e2e suites run the operator with the default, node metadata off, and assert that no such ConfigMap is written, so this is where the opt-in path runs on a real cluster. What the operator writes, keeps and deletes in each mode is covered by the unit specs in `operator/internal/controller`; the chart value's rendering by `helm-template-test`.

## Steps

1. **install-with-node-metadata-on** -- installs the chart with `values.yaml` and asserts the operator is running with `NODE_METADATA_CONFIGMAPS=true`.
2. **writes-the-node-metadata-configmap** -- applies a NodeWright with one package on the test node and, once it is complete, asserts its node's ConfigMap: owned by the NodeWright, with `labels.json` (the test node label and the NodeWright's status label), `annotations.json` (its status and node state, with the package at `1.2.3`) and `packages.json` (the agent version and the package).
3. **rewrites-it-after-a-node-label-and-spec-change** -- labels the test node and bumps the package to `3.2.3`, then asserts the same ConfigMap was rewritten: the new label in `labels.json`, the new version in the node state in `annotations.json`, and in `packages.json`. The operator rewrites the ConfigMap when it next writes the node's state or starts a stage there, so the version bump is what carries the label change in.
