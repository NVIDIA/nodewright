# Taint at Registration Test

Installs the chart with `runtimeRequired.taintAtRegistration.enabled: true` and a non-default `runtimeRequiredTaint` (`registration-gate.example.com=pending:NoSchedule`), then registers fake nodes the way a kubelet does: `kubectl create --as=system:node:<name> --as-group=system:nodes`, so the Node authorizer and `NodeRestriction` see each request. Each check reads the Node the create returned, so it shows what admission did, not what the operator's reconcile auto-taint did afterwards. The rendering of the chart value is covered by `helm-template-test`.

Needs Kubernetes 1.36 or newer, where `MutatingAdmissionPolicy` is GA; the chart refuses to install the policy on older clusters.

## Steps

1. **install-with-the-policy** -- installs the chart with `values.yaml`, then asserts the operator runs with the custom taint and the policy and binding exist, with that taint in the policy and the binding taking every NodeWright as a param.
2. **registers-nodes-through-the-policy** -- applies the NodeWrights in `nodewrights.yaml` and `nodewright-deleting.yaml`, waits until the operator has added its finalizer to each (the policy acts only for those), then stops the operator and deletes the one the test's own finalizer holds, so that one is still deleting with the operator's finalizer on, as it would be while its uninstall packages run. It waits until a node matching a NodeWright created after those changes comes back tainted, then registers one node per case, and starts the operator again:
   - tainted, with the marker: a node two NodeWrights select (one taint), a node matched by an `In` second value, and one matched by `Exists` and by `NotIn` on a label it registers with;
   - tainted, with the marker: a node registered with the chart's default taint key, which the operator does not recognise once `runtimeRequiredTaint` names another key;
   - one taint and no marker: a node registered with the configured taint already. Adding a second would make the apiserver reject the registration;
   - untouched: a node with the legacy `skyhook.nvidia.com` taint, a node no NodeWright selects, a node with a `nodewright.nvidia.com/` annotation, a node only a NodeWright without `autoTaintNewNodes` selects, a node a `NotIn` expression excludes, a node a `NotIn` expression would match only because its label is missing, a node only a selector with `DoesNotExist` matches, and a node only the deleting NodeWright selects, which only the policy's deletion guard leaves untouched.
3. **leaves-a-late-label-to-the-reconcile-auto-taint** -- registers a node no NodeWright selects, then gives it a matching label as its kubelet would. The policy does not act on that update; the step asserts that the operator's reconcile auto-taint then marks the node. It checks the marker rather than the taint, which the operator removes again once these package-less NodeWrights complete there.
