# NodeWright Helm Chart

NodeWright was developed for modifying the underlying host OS in Kubernetes clusters. Think of it as a package manager like apt/yum for linux but for whole cluster management. The package manager (NodeWright Operator) manages the lifecycle (install/configure/uninstall/upgrade) of the packages (NodeWright Custom Resource, often CR for short). It is Kubernetes aware, making cluster modifications easy. This enables NodeWright to schedule updates around important workloads and do rolling updates. It can be used in any cluster environment: self-managed clusters, on-prem clusters, cloud clusters, etc. 

## Benefits

 - The requested changes (the Packages) are native Kubernetes resources they can be combined and applied with common tools like ArgoCD, Helm, Flux etc. This means that all the tooling to manage applications can package customizations right alongside them to get applied, removed and upgraded as the applications themselves are.
 - Autoscaling: with NodeWright, if you want to enable autoscaling on your cluster but need to modify all Nodes added to a cluster, you need something that is Kubernetes-aware. NodeWright has a feature to make sure your nodes are ready before they enter the cluster.
 - Upgrades are first class: with NodeWright you can deploy changes to your cluster and can wait for running workloads to finish before applying changes.

## Key Features

- **interruptionBudget:** percent of nodes or count
- **nodeSelectors:** selectors for which nodes to apply to (node labels)
- **podNonInterruptLabels:**  labels for pods to **never** interrupt
- **package interrupt:** service (containerd, cron, anything systemd), or reboot
- **config interrupt:** service, or reboot when a certain key's value changes in the configmap
- **configMap:** per package
- **env vars:** per package
- **additionalTolerations:**  are tolerations added to the packages
- [**runtimeRequired**](../docs/user-guide/runtime-required.md): gates general workloads behind a taint the node carries (either on join, or applied by the operator with `autoTaintNewNodes`), and does its work prior to removing that taint.

## Important Chart Settings

Settings | Description | Default |
---| --- | --- |
| controllerManager.tolerations | add tolerations to the controller manager pod | [] |
| controllerManager.selectors | add node selectors to the controller manager pod | {} |
| controllerManager.nodeAffinity.matchExpressions | advanced node affinity expressions for the controller manager pod. Cannot be used together with `controllerManager.selectors` — choose one. | [] |
| controllerManager.replicas | Number of operator pods to run. Use 2 or more in production. With more than 1, `controllerManager.manager.env.leaderElection` has to be "true". | 2 |
| controllerManager.podDisruptionBudget.minAvailable | `minAvailable` of the operator's PodDisruptionBudget. A number has to be lower than `controllerManager.replicas`, or the chart fails to render; a percentage such as "50%" is not checked. Set it to null to create no PodDisruptionBudget. | 1 |
| controllerManager.serviceAccount.annotations | Annotations to add to the operator's ServiceAccount. | {} |
| controllerManager.manager.containerSecurityContext | `securityContext` of the manager container. | allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities.drop: [ALL] |
| controllerManager.manager.env.copyDirRoot | Directory for which the operator will work from on the host. Some environments may require this to be set to a specific directory. | /var/lib/skyhook |
| controllerManager.manager.env.agentLogRoot | Directory the agent will write logs to on the host. Some environments may require this to be set to a specific directory. | /var/log/skyhook |
| webhook.enable | Enable the webhook setup in the operator controller. Default is "true" and is required for production. | "true" |
| webhook.secretName | Name of the Secret the operator stores the webhook certificate in. | webhook-cert |
| webhook.serviceName | Name of the webhook Service. Empty uses `<fullname>-webhook-service`. The operator puts the same name in the webhook certificate. | "" |
| webhook.removalImage | `kubectl` image for the chart's maintenance jobs: the two cleanup jobs that run on uninstall and the `selectorMigration` job that runs before an upgrade. Include the registry host, because some container runtimes reject image names without one. | docker.io/alpine/kubectl |
| webhook.removalTag | Tag of `webhook.removalImage`. | pinned in `values.yaml` |
| webhook.removalDigest | Digest of `webhook.removalImage`. When set, it decides which image is pulled, so change it together with `webhook.removalTag`, or set it to "" to use the tag alone. | pinned in `values.yaml` |
| webhookService.ports | Ports of the webhook Service. Keep port 443 and targetPort 9443: the webhook configurations call the Service on 443, and the operator listens on 9443. | name: webhook, port: 443, targetPort: 9443, protocol: TCP |
| webhookService.type | Type of the webhook Service. | ClusterIP |
| controllerManager.manager.env.leaderElection | Enable leader election for the operator controller. Default is "true" and is required for production. | "true" |
| controllerManager.manager.env.logLevel | Log level for the operator controller. If you want more or less logs, change this value to "debug" or "error". | "info" |
| controllerManager.manager.env.metricsPort | Address the metrics endpoint listens on, as `host:port` or `:port`. If you change the port, set `targetPort` in `metricsService.ports` to the same port. | ":8443" |
| controllerManager.manager.env.probePort | Address the health probe endpoint listens on, as `host:port` or `:port`. Leave it as is: the Deployment's liveness and readiness probes always use port 8081. | ":8081" |
| controllerManager.manager.env.reapplyOnReboot | Reapply the packages on reboot. This is useful for systems that are read-only. | "false" |
| controllerManager.manager.env.jobTtlSucceeded | How long a package-stage Job that succeeded is kept before Kubernetes deletes it (`ttlSecondsAfterFinished`), taking its logs with it. Minimum "1m" — the operator fails to start on anything smaller, so "0" is not a way to disable retention. One exception: a *successful* `uninstall` stage is cleaned up as soon as it finishes and never serves out this TTL, so its logs are unrecoverable (known limitation, tracked in [#443](https://github.com/NVIDIA/nodewright/issues/443)). Failed uninstalls are retained normally. | "1h" |
| controllerManager.manager.env.jobTtlFailed | The same, for a package-stage Job that failed. Longer than the success TTL by default so failure logs outlive routine successes. Minimum "1m". | "24h" |
| controllerManager.manager.env.jobStageTimeout | Default deadline for a package stage Job when the package sets no `stageTimeout` of its own. "0" disables the deadline. The value is fixed when a stage's Job is created, so changing it does not affect a stage already running — clear that Job (`kubectl nodewright package rerun`) to apply a new value to work already under way. Interrupt stages are the exception: there the deadline bounds the whole stage, because the attempt has to span a reboot. It is the only bound on a failing reboot interrupt, which holds its node cordoned, drained, and `in_progress` until it expires, indefinitely with "0" and no package `stageTimeout`; only the node's Status stays `in_progress`, and the package's State reads `erroring`. Every other interrupt is ended sooner by `jobBackoffLimit`; see [A failing interrupt](../docs/user-guide/custom-resource.md#a-failing-interrupt). | "1h" |
| controllerManager.manager.env.jobBackoffLimit | How many retries a package stage gets after its first attempt before its Job goes terminal, so a stage runs at most `jobBackoffLimit`+1 times. Only failures count: a pod lost to a disruption (eviction, preemption) spends nothing. "0" gives a single attempt with no retry. Interrupt stages other than a reboot get the same budget, counted in the interrupt container's restarts, which include restarts that were not failures, such as an unplanned node reboot: an interrupt that fails again with its restart count at `jobBackoffLimit` has its Job failed, and its node reads `erroring`, after about 30 seconds of kubelet restart backoff with the default "3". A reboot is not counted, because its own shutdown restarts it; `jobStageTimeout` bounds it instead; see [A failing interrupt](../docs/user-guide/custom-resource.md#a-failing-interrupt). Like `jobStageTimeout`, the value is fixed when a stage's Job is created. | "3" |
| controllerManager.manager.env.nodeMetadataConfigMaps | Keep a `<nodewright>-<node>-metadata` ConfigMap for each node a NodeWright selects, holding the node's labels and annotations and the NodeWright's packages, and mount it into package pods, where a script reads it at `${SKYHOOK_DIR}/node-metadata/`. Off by default: nothing in NodeWright reads these files, and on a large cluster they are most of its ConfigMaps, all held in the operator's cache. With `"false"` the operator writes and mounts none, and deletes the ones it wrote before. Set `"true"` only if one of your packages reads `${SKYHOOK_DIR}/node-metadata/`. Like `jobStageTimeout`, the mount is fixed when a stage's Job is created, so turning it on does not add it to a stage already running; clear that Job (`kubectl nodewright package rerun`) to apply it there. See [Side-loading](../docs/architecture/lifecycle.md#side-loading-what-a-script-can-actually-see). | "false" |
| controllerManager.manager.env.legacyCleanupDelay | MIGRATION-SHIM (`skyhook.nvidia.com` → `nodewright.nvidia.com`): how long after a Skyhook finishes migrating the operator keeps its legacy node state, pods, and ConfigMap labels as a rollback window before pruning them. "0" prunes immediately. Removed at the removal release. | "24h" |
| controllerManager.manager.env.publishLegacyMetrics | Keep exporting the deprecated `skyhook_*` metric series (with the `skyhook_name` label) alongside the current `nodewright_*` ones, so Grafana dashboards and Prometheus alerts written against the old names keep working across the rename. Set `"false"` to export only `nodewright_*`, which halves the operator's exported series count but breaks any consumer still querying the legacy names. The legacy series are removed unconditionally in operator v0.23.0. See [docs/observability/metrics.md](../docs/observability/metrics.md). | "true" |
| controllerManager.manager.env.pprofPort | Serve Go pprof from the manager at this address when set; leave empty to keep it off. Bind to loopback only (for example `127.0.0.1:6060`) and reach it with `kubectl port-forward`: the endpoint is unauthenticated, and changing the value restarts the manager. See [docs/operations/resources-at-scale.md](../docs/operations/resources-at-scale.md). | "" |
| controllerManager.manager.env.memoryLimitFraction | Share of the manager's container memory limit to use as the Go soft memory limit (`GOMEMLIMIT`), so the garbage collector works harder as the heap nears the limit instead of letting the pod be OOM-killed. Must be greater than 0 and at most 1; the manager fails at startup otherwise. Has no effect when the container has no memory limit, or when `GOMEMLIMIT` is set on the container directly. See [docs/operations/resources-at-scale.md](../docs/operations/resources-at-scale.md#soft-memory-limit). | "0.9" |
| controllerManager.manager.env.runtimeRequiredTaint | Nodes are expected to carry this taint, either by joining with it (e.g. the `--register-with-taints` kubelet flag) or via `autoTaintNewNodes: true` on the NodeWright, which makes the operator apply it. NodeWright **package** pods tolerate it automatically (the controller-manager pod does not; see `controllerManager.tolerations` and the note below), and the operator removes it from a node once every `runtimeRequired: true` NodeWright targeting that node has completed on it (completion on other nodes does not affect removal). During the rename deprecation window the operator additionally tolerates and removes the legacy `skyhook.nvidia.com=runtime-required:NoSchedule` taint, but never applies it. The value must be `key=value:effect` or `key:effect` with a key that has no DNS prefix and is at most 53 characters; `values.schema.json` fails the install or upgrade otherwise. | nodewright.nvidia.com=runtime-required:NoSchedule | 
| controllerManager.manager.image.repository | Where to get the image from | "ghcr.io/nvidia/nodewright/operator" |
| controllerManager.manager.image.tag | what version of the operator to run | defaults to appVersion |
| controllerManager.manager.image.digest | content-addressable pin for the operator image. If set, the digest determines the pulled image. If both tag and digest are provided, the digest takes precedence; the rendered image may include `tag@digest` but the digest controls selection. | "" |
| controllerManager.manager.agent.repository | Where to get the image from | "ghcr.io/nvidia/nodewright/agent" |
| controllerManager.manager.agent.tag | what version of the agent to run | defaults to the current latest, but is not latest example v6.1.5 |
| controllerManager.manager.agent.digest | content-addressable pin for the agent image. Same precedence rules as above: if both tag and digest are provided, the digest controls which image is pulled. | "" |
| imagePullSecret | the secret used to pull the operator controller image, agent image, and package images. | "" |
| useHostNetwork | run the operator pods with `hostNetwork: true`. Required in environments where the apiserver is only reachable on the host network. | false |
| kubernetesClusterDomain | Passed to the operator as the `KUBERNETES_CLUSTER_DOMAIN` environment variable. The operator does not read it at the moment, so changing it has no effect. | cluster.local |
| estimatedPackageCount | estimated number of packages to be installed on the cluster, this is used to calculate the resources for the operator controller. | 1 |
| estimatedNodeCount | estimated number of nodes in the cluster, this is used to calculate the resources for the operator controller | 1 |
| rbac.createSkyhookViewerRole | create the legacy `skyhook-viewer-role` `ClusterRole` with read-only access to `skyhook.nvidia.com` Skyhooks. This migration shim does not grant access to NodeWright resources. | false |
| rbac.createSkyhookEditorRole | create the legacy `skyhook-editor-role` `ClusterRole` with read/write access to `skyhook.nvidia.com` Skyhooks. This migration shim does not grant access to NodeWright resources. | false |
| rbac.createNodeWrightViewerRole | create the `nodewright-viewer-role` `ClusterRole` with read-only access to NodeWrights and DeploymentPolicies. | false |
| rbac.createNodeWrightEditorRole | create the `nodewright-editor-role` `ClusterRole` with read/write access to NodeWrights and DeploymentPolicies. | false |
| limitRange.default | namespace-wide default CPU/memory **limits** applied to every container that doesn't set its own. Set both `default` and `defaultRequest` (or omit `limitRange` entirely to disable). See [../docs/operations/resource-management.md](../docs/operations/resource-management.md). | cpu: 500m, memory: 512Mi |
| limitRange.defaultRequest | namespace-wide default CPU/memory **requests** applied to every container that doesn't set its own. | cpu: 250m, memory: 256Mi |
| cleanup.enabled | Automatically delete all NodeWright and DeploymentPolicy resources during helm uninstall. Recommended to prevent orphaned CRs. | true |
| cleanup.jobTimeoutSeconds | Hard deadline for the entire cleanup job during uninstall. The job will be killed if it exceeds this time. | 120 |
| selectorMigration.enabled | Run a job before each upgrade that deletes the operator's Deployment, so that Helm can recreate it, but only when Helm could not upgrade it in place: its selector differs from the chart's, or the running operator is too old to find its webhook configurations by label. On other upgrades the job changes nothing. Consider turning it off when a GitOps tool manages the Deployment directly. | true |
| selectorMigration.jobTimeoutSeconds | Hard deadline for the selector migration job. | 120 |
| metricsService.annotations | Annotations to add to the metrics Service. The endpoint requires HTTPS with a bearer token and serves a self-signed certificate, so add discovery annotations only if your scraper is set up for both. | {} |
| metricsService.ports | Ports of the metrics Service. `targetPort` has to match the port in `controllerManager.manager.env.metricsPort`. Keep the port name `metrics`: the ServiceMonitor finds the port by that name. | name: metrics, port: 8443, targetPort: 8443, protocol: TCP |
| metricsService.type | Type of the metrics Service. | ClusterIP |
| metrics.serviceMonitor.enabled | Render a `ServiceMonitor` so the Prometheus Operator scrapes the operator's metrics. Requires the `monitoring.coreos.com/v1` ServiceMonitor CRD: without it the install fails. Set it together with `metrics.addServiceAccountBinding: true`, `metrics.serviceAccountName` and `metrics.serviceAccountNamespace`, naming the Prometheus ServiceAccount, otherwise the scrape is refused. See [docs/observability/metrics.md](../docs/observability/metrics.md#prometheus-operator-servicemonitor). | false |
| metrics.serviceMonitor.labels | Extra labels for the `ServiceMonitor`, for a Prometheus that selects monitors by label. kube-prometheus-stack selects `release: <its release name>` by default. | {} |
| metrics.serviceMonitor.interval | How often to scrape, for example `30s`. Empty uses Prometheus's own default. | "" |
| metrics.serviceMonitor.metricRelabelings | Relabeling rules applied to the scraped metrics before they are stored, for example to drop some of them. See [docs/observability/metrics.md](../docs/observability/metrics.md#prometheus-operator-servicemonitor). | [] |
| packagePolicy.enabled | Render an admission policy that restricts which packages, registries and versions may run, and who may add, change or remove them, using the `packagePolicy.deny` and `packagePolicy.allow` values. Requires Kubernetes 1.30 or newer. The chart creates no Roles or bindings for it. See [docs/security/package-policy.md](../docs/security/package-policy.md). | false |
| packagePolicy.mode | `Deny` refuses violating writes; `Warn` admits them with a warning to the writer; `Audit` admits them and records the violation on the request's audit event, which appears only if the cluster's audit policy logs NodeWright writes, so use `Warn` where you cannot read the audit log. Roll out with `Warn` first. | Deny |
| runtimeRequired.taintAtRegistration.enabled | Render a MutatingAdmissionPolicy that applies `controllerManager.manager.env.runtimeRequiredTaint` to a new node as it registers, for every NodeWright with `runtimeRequired` and `autoTaintNewNodes` whose selector matches the labels the node registers with, instead of on the operator's next reconcile. Requires Kubernetes 1.36 or newer. See [Tainting at registration](../docs/user-guide/runtime-required.md#tainting-at-registration). | false |

### NOTES

- **estimatedPackageCount** and **estimatedNodeCount** are used to size the resource requirements. Default setting should be good for nodes > 1000 and packages 1-2 or nodes > 500 and packages >= 4. If your approaching this size deployment it would make sense to set these. You can also override them by explicitly with `controllerManager.manager.resources` the values file has an example.
- **runtimeRequired**: If your systems nodes have this taint make sure to add the toleration to the controllerManager.tolerations
- **CRD**: This project currently has one CRD and its not managed the ["recommended" way](https://helm.sh/docs/chart_best_practices/custom_resource_definitions/). Its part of the templates. Meaning it will be updated with the `helm upgrade`. We decided it was better do it this way for this project. Doing it either way has consequences and this route has worked well for upgrades so far our deployments.
- **Image pinning (tag vs digest)**: You can set either an image tag or a digest. If both are set, the digest is prioritized; the tag is ignored for selection and may appear as `tag@digest` only for readability. This applies to both operator and agent images.

## Upgrade Notes

### Breaking Change: imagePullSecret Default Changed

**Previous behavior:** The `imagePullSecret` value defaulted to `node-init-secret`. If this secret didn't exist, kubelet logs would show errors about the missing secret.

**New behavior:** The `imagePullSecret` value now defaults to empty (`""`). No imagePullSecrets will be added to pods unless explicitly configured.

**Migration:** If you rely on `node-init-secret` for pulling images from private registries, you must now explicitly set `imagePullSecret` in your values:

```yaml
imagePullSecret: "node-init-secret"
```

If you use public images (default operator `ghcr.io/nvidia/nodewright/operator` and agent `ghcr.io/nvidia/nodewright/agent`), no action is needed.

### Resource Management

NodeWright uses Kubernetes LimitRange to set default CPU/memory requests/limits for all containers in the namespace. You can override these per-package in your NodeWright CR. Strict validation is enforced. See [../docs/operations/resource-management.md](../docs/operations/resource-management.md) for details and examples.

## Versioning

This Helm chart follows independent versioning from the operator and agent components. The chart's `appVersion` field specifies the recommended stable operator version that provides a good default for installations. See [../docs/operations/versioning.md](../docs/operations/versioning.md) for more details on versioning.

### Chart Version vs App Version

- **Chart version** (`version` in Chart.yaml): Tracks changes to chart templates, values, and configuration (NOTE: agent version in set in the values.)
- **App version** (`appVersion` in Chart.yaml): Recommended stable operator version for this chart release

## Uninstalling

### Automatic Cleanup (Default Behavior)

By default, the Helm chart includes a pre-delete hook that automatically cleans up all NodeWright and DeploymentPolicy custom resources before uninstalling. This prevents orphaned resources that could cause issues during reinstallation.

```bash
# Uninstall with automatic cleanup (default)
helm uninstall nodewright --namespace nodewright
```

The pre-delete hook will:

- Delete all NodeWright resources cluster-wide
- Delete all DeploymentPolicy resources cluster-wide
- Wait for finalizers to be processed
- Proceed with uninstall even if cleanup times out (job deadline: 2 minutes, configurable via `cleanup.jobTimeoutSeconds`)

### Disabling Automatic Cleanup

If you need to preserve NodeWright resources during uninstall (e.g., for backup/migration scenarios), disable the cleanup feature:

```yaml
# values.yaml
cleanup:
  enabled: false
```

When disabled, you must manually delete resources before uninstalling to avoid issues:

```bash
# Manual cleanup when automatic cleanup is disabled
kubectl delete skyhooks --all
kubectl delete deploymentpolicies --all
helm uninstall nodewright --namespace nodewright
```

### Configuring Timeout Values

For large clusters or when resources have complex finalizers, you may need to adjust the job timeout:

```yaml
# values.yaml
cleanup:
  enabled: true
  jobTimeoutSeconds: 180  # 3 minutes total job deadline
```

**Note:** The job will be killed if it exceeds `jobTimeoutSeconds`. The default of 120 seconds (2 minutes) should be sufficient for most clusters.
