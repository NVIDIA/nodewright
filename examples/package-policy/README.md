# Demo: limiting what NodeWright may run, and who may change it

Creating or changing a NodeWright is root on every node it selects. The operator runs each
package's image privileged, with the host's root filesystem mounted, and the `shellscript`
package runs whatever script you put in its `configMap`. RBAC on the NodeWright CRD is all or
nothing, so anyone who can write a NodeWright can run anything on any node.

The chart's opt-in [package policy](../../docs/security/package-policy.md) takes that back. It
renders a ValidatingAdmissionPolicy, so the kube-apiserver itself refuses package changes the
policy does not allow. This demo shows two uses of it, in about five minutes:

| Act | What you show |
|---|---|
| 0 | The problem: a NodeWright that runs `shellscript` is admitted. |
| 1a | Only packages from **your own repo** may be added or changed. Upstream images and lookalike paths are refused, and what can be added is decided by what you push to the repo. |
| 1b | A deny entry as a backstop: `shellscript` is refused even if it is mirrored into your repo. |
| 2 | Only NVKE's controller may roll out the OS patch and Kubernetes upgrade packages. **Requests made as cluster-admin are refused too.** |

Every step is an admission decision. No node is opted in, so no package ever runs and none of
the images is pulled. That is also why `registry.example.com`, which stands in for your
organisation's registry, does not need to exist.

## Prerequisites

- `kind`, `kubectl`, `helm`, and `bash` (macOS's bash 3.2 works).
- Docker, or podman with `export KIND_EXPERIMENTAL_PROVIDER=podman`.
- The policy needs Kubernetes 1.30 or newer. kind's default node image already is.
- Chart `v0.22.0` or newer, the first with `packagePolicy`. `setup.sh` installs `v0.22.0`;
  set `CHART_VERSION` when running it to use another.
- Network access for `setup.sh`, which pulls the chart and the cluster's images. `demo.sh`
  needs no network: it upgrades from the chart `setup.sh` pulled.

## Run it

```bash
cd examples/package-policy
./setup.sh          # before the talk: a minute or two the first time
./demo.sh           # the demo: press Enter to run each step
./cleanup.sh        # deletes the kind cluster
```

`setup.sh` creates the kind cluster `nodewright-package-policy` and installs NodeWright with the
policy off. It also creates the ServiceAccount `nvke-controller` in namespace `nvke-controller`,
with ordinary RBAC to write NodeWrights. Run it again to reset the cluster after a rehearsal.

`demo.sh` prints each command, waits for Enter, runs it, and checks the outcome. It stops if a
step is admitted when it should be refused, or refused for any reason other than the policy. It
refuses to start unless the cluster is at its starting state. `AUTO=1 ./demo.sh` runs straight
through without waiting, which is a quick way to check the demo before presenting it.

In a terminal of about 100 columns by 40 rows or more, `demo.sh` splits the screen. The top half
keeps the package policy on the left and, on the right, the NodeWright the next step acts on:
the manifest about to be applied, or the NodeWright as the cluster holds it, reread after each
step so a refused change visibly leaves it as it was. Their titles say whether the policy is in
effect yet and how the last step went. The commands and their output scroll in the bottom half.
Size the window before you start: a resize redraws the screen and clears the output so far. In
a smaller terminal, or with `SPLIT=0 ./demo.sh`, everything is printed inline, as in the
walkthrough below.

**The scripts never touch your own kubeconfig or current context.** They keep the demo cluster's
kubeconfig, and the pulled chart, in `.demo/` (gitignored), and ignore any `KUBECONFIG` or
`HELM_KUBE*` settings in your shell, so nothing they run can reach another cluster. To run your
own commands against the demo cluster, for questions from the audience:

```bash
export KUBECONFIG=$PWD/.demo/kubeconfig
```

## The walkthrough

This is what `demo.sh` does, step by step. A refusal reads like this one, in full:

```text
Error from server (Forbidden): error when creating "manifests/1-upstream-tuning.yaml": nodewrights.nodewright.nvidia.com "tuning" is forbidden: ValidatingAdmissionPolicy 'nodewright-package-policy' with binding 'nodewright-package-policy' denied request: package(s) not permitted for kubernetes-admin: Add tuning=ghcr.io/nvidia/nodewright-packages/tuning:1.1.7
```

It names who was refused, the change (`Add`, `Update` or `Remove`), and the package, as
`key=image:version`. Below, each refusal is shortened to that last part.

### Act 0: the problem

[`manifests/0-shell-access.yaml`](manifests/0-shell-access.yaml) runs the real `shellscript`
package with a script that reads `/etc/shadow` on the host.

```bash
kubectl apply -f manifests/0-shell-access.yaml
```

```text
nodewright.nodewright.nvidia.com/shell-access created
```

Admitted. Anyone with RBAC to write NodeWrights could have done this.

### Act 1a: allow one repo, your own

[`policy-1-curated-repo.yaml`](policy-1-curated-repo.yaml):

```yaml
packagePolicy:
  enabled: true
  mode: Deny
  # The only repo packages may be added from. What can be added to your nodes
  # is now decided by what you push to it.
  allow:
    curated:
      anyone: true
      images: ['registry\.example\.com/platform/nodewright/.+']
  # A backstop in case shellscript is ever mirrored into the repo. It matches
  # names only, so push rights to the repo remain the real control.
  deny:
  - images: ['.*/shellscript']
```

The point to make: **the repo can be anything**. Once it is the only one allowed, you decide
what can be added to your nodes by deciding what to push to it, and you control that with your
registry's push permissions. The policy never has to list a package name.

```bash
helm upgrade nodewright .demo/nodewright-v0.22.0.tgz -n nodewright -f policy-1-curated-repo.yaml
```

`.demo/nodewright-v0.22.0.tgz` is the published chart, which `setup.sh` pulled so the demo needs
no network; in your own cluster you would upgrade from
`oci://ghcr.io/nvidia/nodewright/charts/nodewright`. The policy reaches the apiserver a few
seconds after `helm` returns; `demo.sh` waits for it.

`shell-access` was admitted before the policy existed, and it is still there. The policy checks
changes, not what already exists, so audit your existing NodeWrights when you turn it on. What
it does do is stop anyone changing the packages already in them:

```bash
kubectl patch nodewright shell-access --type merge -p '{"spec":{"packages":{"shell":{"configMap":{"apply.sh":"cat /etc/shadow"}}}}}'
```

```text
package(s) not permitted for kubernetes-admin: Update shell=ghcr.io/nvidia/nodewright-packages/shellscript:1.1.2
```

NVIDIA's own upstream image is refused too. You run what you have vetted and pushed, nothing
else:

```bash
grep image: manifests/1-upstream-tuning.yaml
kubectl apply -f manifests/1-upstream-tuning.yaml
```

```text
      image: ghcr.io/nvidia/nodewright-packages/tuning
package(s) not permitted for kubernetes-admin: Add tuning=ghcr.io/nvidia/nodewright-packages/tuning:1.1.7
```

A lookalike path is refused. Every pattern must match the whole image name, so
`registry\.example\.com/...` cannot match a different registry that happens to contain it:

```bash
grep image: manifests/1-lookalike-tuning.yaml
kubectl apply -f manifests/1-lookalike-tuning.yaml
```

```text
      image: evil.example/registry.example.com/platform/nodewright/tuning
package(s) not permitted for kubernetes-admin: Add tuning=evil.example/registry.example.com/platform/nodewright/tuning:1.1.7
```

The same package from your repo is admitted:

```bash
grep image: manifests/1-curated-tuning.yaml
kubectl apply -f manifests/1-curated-tuning.yaml
```

```text
      image: registry.example.com/platform/nodewright/tuning
nodewright.nodewright.nvidia.com/tuning created
```

### Act 1b: the backstop

A deny entry wins over every allow rule. If `shellscript` is ever mirrored into your repo, by
mistake or by a sync job, it is still refused. A deny entry matches names, though: the same image
pushed under another name would not match it. Push rights to the repo remain the real control.

```bash
grep image: manifests/1-curated-shellscript.yaml
kubectl apply -f manifests/1-curated-shellscript.yaml
```

```text
      image: registry.example.com/platform/nodewright/shellscript
package(s) not permitted for kubernetes-admin: Add shellscript=registry.example.com/platform/nodewright/shellscript:1.1.2
```

Retiring `shell-access` is still allowed. A deny never blocks a removal, and no allow rule covers
`shell-access`, so anyone who can write NodeWrights may remove it. Packages deployed before the
policy can therefore always be cleaned up.

```bash
kubectl delete nodewright shell-access
```

```text
nodewright.nodewright.nvidia.com "shell-access" deleted
```

### Act 2: only NVKE's controller may roll out OS patches and Kubernetes upgrades

NVKE's controller uses NodeWright to roll OS patches and Kubernetes upgrades out to nodes. Those
packages live on NVKE's own path in the registry, and only the controller's ServiceAccount may
add, change or remove them. Nobody else, cluster-admin included, gets to patch or upgrade nodes
in its own name. [`policy-2-nvke.yaml`](policy-2-nvke.yaml) is layered on the Act 1 policy:

```yaml
packagePolicy:
  allow:
    # Layered on policy-1-curated-repo.yaml: only NVKE's controller may add,
    # change or remove packages from its repo, the OS patches and Kubernetes
    # upgrades it rolls out to nodes.
    nvke:
      subjects:
      - {kind: ServiceAccount, namespace: nvke-controller, name: nvke-controller}
      images: ['registry\.example\.com/nvke/.+']
```

```bash
helm upgrade nodewright .demo/nodewright-v0.22.0.tgz -n nodewright -f policy-1-curated-repo.yaml -f policy-2-nvke.yaml
```

The controller creates its node maintenance NodeWright. `--as` impersonates the ServiceAccount,
so the policy sees exactly what it would see from the controller. Say it plainly: impersonation
is a right cluster-admin holds, which is why the policy does not protect against cluster
administrators (see [What the policy does not do](#what-the-policy-does-not-do)).

```bash
grep image: manifests/2-node-maintenance.yaml
kubectl --as=system:serviceaccount:nvke-controller:nvke-controller apply -f manifests/2-node-maintenance.yaml
```

```text
      image: registry.example.com/nvke/os-patches
      image: registry.example.com/nvke/kubernetes
nodewright.nodewright.nvidia.com/node-maintenance created
```

Now as cluster-admin, in your own name. Roll out a Kubernetes upgrade yourself:

```bash
kubectl patch nodewright node-maintenance --type merge -p '{"spec":{"packages":{"kubernetes":{"version":"1.34.1"}}}}'
```

```text
package(s) not permitted for kubernetes-admin: Update kubernetes=registry.example.com/nvke/kubernetes:1.34.1
```

Point it at every node in the cluster. A change to any `spec` field outside `packages`, such as
`nodeSelectors` or the interruption budget, counts as an Update of every package in the
NodeWright, because those fields decide where and how fast the packages roll out:

```bash
kubectl patch nodewright node-maintenance --type merge -p '{"spec":{"nodeSelectors":{"matchLabels":null}}}'
```

```text
package(s) not permitted for kubernetes-admin: Update kubernetes=registry.example.com/nvke/kubernetes:1.33.5, Update os-patches=registry.example.com/nvke/os-patches:2026.11.0
```

Delete it. Deleting a NodeWright is a Remove of every package in it:

```bash
kubectl delete nodewright node-maintenance
```

```text
package(s) not permitted for kubernetes-admin: Remove kubernetes=registry.example.com/nvke/kubernetes:1.33.5, Remove os-patches=registry.example.com/nvke/os-patches:2026.11.0
```

The controller rolls out the same upgrade:

```bash
kubectl --as=system:serviceaccount:nvke-controller:nvke-controller patch nodewright node-maintenance --type merge -p '{"spec":{"packages":{"kubernetes":{"version":"1.34.1"}}}}'
```

```text
nodewright.nodewright.nvidia.com/node-maintenance patched
```

## What the policy does not do

Say these out loud. A security audience will ask.

- **It does not protect against cluster administrators.** It constrains identities. Anyone who
  can impersonate NVKE's controller (as this demo does with `--as`), request a token for it, or
  change the Helm release or the ValidatingAdmissionPolicy and its binding can act as the
  controller or remove the policy. cluster-admin can do all of these.
- **It grants by package, not by NodeWright.** The policy checks only the packages a change
  touches. Nobody but the controller may change the OS patch or Kubernetes packages in
  `node-maintenance`, or retarget them, but anyone another allow rule admits may still add their
  own packages to `node-maintenance`, and remove the ones they added. Any other NodeWright with
  packages from NVKE's path is the controller's alone too, and the controller may create new
  NodeWrights from that path and point them at any node.
- **Annotations and status are not package changes.** Anyone who can update or patch
  `node-maintenance` can still pause or disable it with the `nodewright.nvidia.com/pause` and
  `…/disable` annotations. RBAC cannot tell an annotation change from any other update, so to
  stop that, limit update and patch on the object with `resourceNames`, or write your own
  admission policy for those annotations.
- **A grant is to a name.** Anyone who can create a ServiceAccount named `nvke-controller` in
  the `nvke-controller` namespace, or act as the existing one (impersonate it, run a Pod as it, or request a
  token for it), inherits the grant. Restrict ServiceAccount creation, Pod creation,
  impersonation and `serviceaccounts/token` in that namespace as tightly as NodeWright itself.
- **The operator's own ServiceAccount is exempt,** except when it updates a NodeWright's spec.
  Anyone who can act as it, by running a Pod as it or requesting a token for it in the
  operator's namespace, is not checked. Lock that namespace down as tightly as the policy
  itself.
- **Matching is on strings.** It does not verify image signatures, and a tag can be repointed in
  the registry. For a guarantee, pin digests with `shas` in every allow rule that covers the image
  (rules combine, so one rule without `shas` admits it unpinned), and use a signature
  policy, such as Sigstore policy-controller, for signatures.
- **DeploymentPolicies and node labels are outside it.** They decide how fast and onto which
  nodes a NodeWright rolls out. Control them with RBAC on `deploymentpolicies` and on nodes.

## Using it in your cluster

- **Roll out with `mode: Warn` first.** Violating writes are admitted with a warning naming what
  `Deny` would refuse. Switch to `Deny` when no unexpected warnings remain.
- **The first allow rule refuses everything no allow rule covers, for everyone.** That is Act 1:
  upstream `tuning` was refused because only the curated rule existed. Make sure every package
  you run is covered before you enforce.
- **Allow rules combine as a union.** A broad `anyone: true` rule whose patterns also match
  `registry.example.com/nvke/...` would hand the OS patch and Kubernetes packages back to every
  NodeWright writer. Keep a restricted path out of the shared rule's patterns.
- **Audit what already exists.** The policy checks changes only. Also delete migrated legacy
  Skyhooks, as [Rolling it out](../../docs/security/package-policy.md#rolling-it-out) describes.
- **Write from controllers with a patch.** A controller such as NVKE's that writes with a typed
  client's full `Update` can count untouched packages as changed. See
  [What counts as a change](../../docs/security/package-policy.md#what-counts-as-a-change).
- The policy ships only in the Helm chart; the kustomize manifests cannot enable it.

The full reference, including RBAC-granted rules, digest pinning and agent image overrides, is
[docs/security/package-policy.md](../../docs/security/package-policy.md).

## Clean up

```bash
./cleanup.sh
```

This deletes the kind cluster. Nothing ran on any node, so nothing is left behind.
