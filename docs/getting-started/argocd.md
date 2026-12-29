# Installing with Argo CD

Give the platform team one Application for the chart and each consumer team
an Application for its NodeWrights. The chart installs cluster-wide CRDs and
admission webhooks. Wait for both before creating the first NodeWright.

The steps below double as a smoke test on a fresh kind cluster. Use Docker,
[kind](https://kind.sigs.k8s.io/), kubectl, jq, a NodeWright checkout and a
Git repository that Argo CD can read. Allow access to GHCR. The examples use
the default Argo CD project on a disposable cluster. In production restrict
repository writers and project permissions carefully. NodeWrights can change
hosts, and an Application targeting the Argo CD namespace can grant admin access.

## Prepare the cluster

If you already have a cluster, skip the kind commands below.

```bash
kind create cluster --name nw --config - <<'YAML'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
  - role: worker
YAML
kubectl config current-context  # kind-nw
```

Run `kubectl get nodes` and choose one schedulable worker. Set `worker` to
its name before labeling it. The kind cluster above uses `nw-worker`.
Use the same shell for the worker checks below.

```bash
worker=nw-worker
kubectl label node "$worker" nodewright.nvidia.com/quickstart=true
```

Skip [Argo CD installation](https://argo-cd.readthedocs.io/en/latest/getting_started/)
if it is already installed.

```bash
kubectl create namespace argocd
kubectl apply -n argocd --server-side --force-conflicts \
  -f https://raw.githubusercontent.com/argoproj/argo-cd/stable/manifests/install.yaml
kubectl -n argocd rollout status statefulset/argocd-application-controller --timeout=5m
kubectl -n argocd rollout status deployment/argocd-repo-server --timeout=5m
```

Before starting the demo, open the UI so you can see the resource health
change. In a separate terminal run
`kubectl -n argocd port-forward svc/argocd-server 8080:443` and sign in at
`https://localhost:8080` using the
[initial login procedure](https://argo-cd.readthedocs.io/en/latest/getting_started/).

## Install the health check

From the NodeWright checkout, merge the [tested Lua file](https://github.com/NVIDIA/nodewright/blob/main/docs/getting-started/argocd/nodewright-health.lua)
into `argocd-cm`. If Git manages this ConfigMap, include the file's contents
as the value of the same data key in your source of truth.

```bash
kubectl -n argocd patch configmap argocd-cm --type merge -p "$(
  jq -n --rawfile lua docs/getting-started/argocd/nodewright-health.lua \
    '{data: {"resource.customizations.health.nodewright.nvidia.com_NodeWright": $lua}}'
)"
```

The [custom health check](https://argo-cd.readthedocs.io/en/latest/operator-manual/health/)
reads [NodeWright status](../architecture/operator-status.md#ready-condition).

| Live resource | Argo CD health |
| --- | --- |
| `status.status: erroring` | Degraded |
| `status.status: paused` or `disabled` | Suspended |
| `Ready=True` with that condition's `observedGeneration` equal to `metadata.generation` | Healthy |
| Everything else, including `complete` with a stale or absent Ready condition | Progressing |

A spec change can leave the previous generation's successful condition visible
until the controller reconciles. Checking the condition's own generation keeps
dependent resources in later waves from starting during that gap.

## Install the operator

In your GitOps repository save this as `apps/operator.yaml`. Use a published
chart tag and the [Helm OCI source syntax](https://argo-cd.readthedocs.io/en/latest/user-guide/helm/)
without the `oci://` prefix. The Application name is also the Helm release name.

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: nodewright
  namespace: argocd
  annotations:
    argocd.argoproj.io/sync-wave: "-1"
spec:
  project: default
  source:
    repoURL: ghcr.io/nvidia/nodewright/charts
    chart: nodewright
    targetRevision: v0.22.0
    helm:
      valuesObject:
        selectorMigration:
          enabled: false
  destination:
    server: https://kubernetes.default.svc
    namespace: nodewright
  ignoreDifferences:
    - group: admissionregistration.k8s.io
      kind: MutatingWebhookConfiguration
      name: nodewright-mutating-webhook
      jqPathExpressions:
        - '.webhooks[]?.clientConfig.caBundle'
    - group: admissionregistration.k8s.io
      kind: ValidatingWebhookConfiguration
      name: nodewright-validating-webhook
      jqPathExpressions:
        - '.webhooks[]?.clientConfig.caBundle'
  syncPolicy:
    automated:
      prune: false
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
      - ServerSideApply=true
      - RespectIgnoreDifferences=true
```

This fresh install disables the chart's selector migration job because Argo CD
runs Helm pre-upgrade hooks on sync. Review [migration](migration.md) separately
before adopting an older release. Server-side apply avoids storing large CRDs
in a last-applied annotation.

The chart omits the CA. The operator bootstraps `Secret/webhook-cert` and
patches each matching webhook's `clientConfig.caBundle`, including on rotation.
If self-heal clears it, `failurePolicy: Fail` can block creates and updates
with x509 errors until the operator repairs it ([ADR 002](../designs/002-webhook-bootstrap-lease.md)).
The [diff rules](https://argo-cd.readthedocs.io/en/latest/user-guide/diffing/)
cover every entry in both lists. A pointer such as
`/webhooks/0/clientConfig/caBundle` covers only the first.
[RespectIgnoreDifferences](https://argo-cd.readthedocs.io/en/latest/user-guide/sync-options/)
also preserves ignored fields during sync once the live objects exist.
Adjust both names if you change the chart's naming.

From the GitOps repository, run these commands in order. Stop if a check fails.

```bash
kubectl apply -f apps/operator.yaml
kubectl -n argocd wait application/nodewright --timeout=10m \
  --for=jsonpath='{.status.sync.status}'=Synced
kubectl -n argocd wait application/nodewright --timeout=10m \
  --for=jsonpath='{.status.health.status}'=Healthy
kubectl wait crd/nodewrights.nodewright.nvidia.com --for=condition=Established --timeout=2m
kubectl -n nodewright rollout status deployment/nodewright-controller-manager --timeout=5m
kubectl get mutatingwebhookconfiguration/nodewright-mutating-webhook \
  validatingwebhookconfiguration/nodewright-validating-webhook -o json |
  jq -e 'all(.items[]; (.webhooks | length) > 0 and all(.webhooks[]; (.clientConfig.caBundle | length) > 0))'
```

## Sync a consumer

Save this variation of the [quickstart](quickstart.md) as `teams/demo/demo.yaml`.
The delay gives you time to observe the rollout. NodeWright is cluster-scoped.
Use [priority](../architecture/ordering.md) to order NodeWrights on nodes,
with 1–99 for infrastructure, 100–199 for configuration and 200+ for user
settings. Lower numbers run first.

```yaml
apiVersion: nodewright.nvidia.com/v1alpha1
kind: NodeWright
metadata:
  name: demo
  annotations:
    argocd.argoproj.io/sync-wave: "0"
spec:
  priority: 200
  nodeSelectors:
    matchLabels:
      nodewright.nvidia.com/quickstart: "true"
  packages:
    hello-world:
      version: "1.1.2"
      image: ghcr.io/nvidia/nodewright-packages/shellscript
      configMap:
        apply.sh: |-
          #!/bin/bash
          sleep 90
          echo "Hello from NodeWright"
        apply_check.sh: |-
          #!/bin/bash
          exit 0
        config.sh: |-
          #!/bin/bash
          echo "Configuration complete"
        config_check.sh: |-
          #!/bin/bash
          exit 0
```

Save the following Application as `apps/demo.yaml` alongside `apps/operator.yaml`
in your local GitOps directory. Replace the example Git URL here and in the
optional parent. Make sure `teams/demo/demo.yaml` is available on `main`
before applying the Application. Keep only the NodeWright in that directory
for the smoke test.

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: nodewright-demo
  namespace: argocd
  annotations:
    argocd.argoproj.io/sync-wave: "1"
spec:
  project: default
  source:
    repoURL: https://git.example.com/cluster-config.git
    targetRevision: main
    path: teams/demo
  destination:
    server: https://kubernetes.default.svc
    namespace: nodewright
  syncPolicy:
    automated:
      prune: false
      selfHeal: true
```

For a smoke test without publishing a GitOps repository, use the
[quickstart manifest](https://github.com/NVIDIA/nodewright/blob/e5657de497d90a9e8ccd16c63bec0ce0681ff62b/examples/simple/scr.yaml) instead. In
`apps/demo.yaml` set `repoURL` to `https://github.com/NVIDIA/nodewright.git`,
`targetRevision` to `e5657de497d90a9e8ccd16c63bec0ce0681ff62b` and `path` to
`examples/simple`. It uses the same worker label and shorter sleeps, so
open the UI before syncing. Run the dry run from the NodeWright checkout
with `-f examples/simple/scr.yaml` in place of `-f teams/demo/demo.yaml`.

Confirm the selector matches the intended worker before syncing.
Stop if either check fails.

```bash
kubectl get nodes -l nodewright.nvidia.com/quickstart=true -o json |
  jq -e --arg worker "$worker" '[.items[].metadata.name] == [$worker]' &&
  kubectl apply --dry-run=server -f teams/demo/demo.yaml
```

If you ran the dry run from the NodeWright checkout, return to the root of
your local GitOps directory (the directory containing `apps/`). From there,
start the consumer and watch the sync.

```bash
kubectl apply -f apps/demo.yaml
kubectl -n argocd get applications nodewright-demo -w
```

In the Argo CD UI open **nodewright-demo** and inspect the **NodeWright/demo**
resource itself. Once the resource appears, watch its live condition in
another terminal.

```bash
kubectl get nodewright demo -w -o json | jq --unbuffered -c \
  '{generation: .metadata.generation, status: .status.status,
    ready: [.status.conditions[]? | select(.type == "Ready")]}'
```

Expect **Progressing** during the sleep, even if the Application is already
**Synced**. Record the resource health and condition then and again when it
turns **Healthy**. Stop the watches with Ctrl-C and verify the final result.

```bash
kubectl -n argocd get applications nodewright nodewright-demo
kubectl get nodewright demo -o json | jq -e --arg worker "$worker" '
  .metadata.generation as $gen |
  .status.nodeStatus[$worker] == "complete" and
  any(.status.conditions[]?;
    .type == "Ready" and .status == "True" and .observedGeneration == $gen)'
```

Both Applications should now show **Synced** and **Healthy**. If you use your
own GitOps repository, change the message in `config.sh` in Git and repeat
the watches to check a new generation without changing the image tag.
After a `configMap`-only edit, Healthy can briefly appear before the config
stage reruns, so verify that the new configuration took effect on the worker
before releasing a workload that depends on it.

## Gate dependent workloads

**A NodeWright can report Ready=True when its selector matches zero nodes.**
Argo CD can then start the next wave even though no package ran.

Before promoting a dependent workload, verify that the intended node set is
nonempty and that every node the workload can run on is selected and reports
`complete` in `status.nodeStatus` alongside a current Ready condition. The
checks above cover one worker. For a fleet, check against the workload's
intended nodes and constrain scheduling to the prepared pool.

Within the same Application, put the NodeWright in wave 0 and annotate the
workload with `argocd.argoproj.io/sync-wave: "1"`. If preparation is mandatory,
enforce the coverage check in your promotion pipeline before adding the
workload to Git. Argo CD does not run these shell checks automatically.

## Automate first installation with a parent Application

[Sync waves](https://argo-cd.readthedocs.io/en/latest/user-guide/sync-waves/)
order resources within one sync. The independent Applications above rely on
the explicit waits. To automate bootstrap, have a parent sync both child
Application manifests from `apps/`. First merge this additional key into
`argocd-cm` so the parent assesses child Application health. This affects
all parents in this Argo CD instance. Preserve any existing customization.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: argocd-cm
  namespace: argocd
data:
  resource.customizations.health.argoproj.io_Application: |
    local s = obj.status
    if s and s.sync and s.sync.status == "Synced" and s.health and s.health.status then
      return {status = s.health.status, message = s.health.message or ""}
    end
    return {status = "Progressing", message = "Waiting for child sync"}
```

On a fresh cluster, install both health checks, then commit and push
`apps/operator.yaml` and `apps/demo.yaml` to your GitOps repository. Wait
until both files are on `main` so the parent can read them from `apps/`.
Save the parent as `bootstrap.yaml` outside `apps/` and run
`kubectl apply -f bootstrap.yaml` instead of applying the children by hand.

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: nodewright-bootstrap
  namespace: argocd
spec:
  project: default
  source:
    repoURL: https://git.example.com/cluster-config.git
    targetRevision: main
    path: apps
  destination:
    server: https://kubernetes.default.svc
    namespace: argocd
  syncPolicy:
    automated:
      prune: false
```

The parent creates the operator child in wave -1 and waits for its sync and
health before creating the consumer in wave 1. Existing children still track
their own sources independently. For upgrades, promote the chart first, verify
readiness, then promote changes to consumers.

## Pruning and deletion

**Deleting the operator Application can delete every NodeWright in the
cluster, even with non-cascading deletion.** Starting with version 3.3, Argo CD runs
Helm pre-delete hooks for both cascading and non-cascading deletion. With
the chart default `cleanup.enabled: true`, the cleanup job deletes all
NodeWrights, legacy Skyhooks and DeploymentPolicies in both API groups.
This can uninstall packages from hosts. Disabling automated pruning does
not prevent these hooks from running.

To keep those custom resources, set `spec.source.helm.valuesObject.cleanup.enabled`
to `false` in `apps/operator.yaml`. Then follow both steps before deleting anything.

1. **Apply the updated Application.** From the GitOps repository root, run
   `kubectl apply -f apps/operator.yaml`. If the parent manages the Application,
   commit and push the change to `main` instead, then sync `nodewright-bootstrap`.
   Syncing `nodewright` alone reads the chart, not the edited Application file.
2. **Check the live Application.** Argo CD can omit pre-delete hooks from
   the resource tree and ordinary manifest output even when cleanup is enabled.

   ```bash
   kubectl -n argocd get application nodewright -o jsonpath='{.spec.source.helm.valuesObject.cleanup.enabled}'
   ```

**Proceed with non-cascading deletion only if the command prints `false`.**
If it prints `true` or nothing, stop. A missing key leaves cleanup enabled
by default. With `webhook.enable: true`, a separate pre-delete job still
removes the webhook Secret and both webhook configurations.

Keep automated pruning off and review manual prunes. Removing a CRD during
an upgrade or cascading deletion deletes every instance cluster-wide.
Retire consumers while the operator and webhooks are still available.

## Troubleshooting

- For a failed chart sync inspect `kubectl -n argocd describe application nodewright`.
  Check the OCI path, tag, project permissions and [image pull secrets](installation.md).
- For x509 errors repeat the bundle check and inspect
  `kubectl -n nodewright logs deployment/nodewright-controller-manager`.
  Verify the webhook Service has ready endpoints and both ignore rules match.
- If progress stalls, check `kubectl describe nodewright demo`,
  `kubectl get nodes -l nodewright.nvidia.com/quickstart=true` and
  `kubectl -n nodewright get pods`. Check taints and package image pulls.
  If health is absent, verify the ConfigMap key and refresh the Application.
