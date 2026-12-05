# Deployment of the Azure provider extension

**Disclaimer:** This document is NOT a step by step installation guide for the Azure provider extension and only contains some configuration specifics regarding the installation of different components via the helm charts residing in the Azure provider extension [repository](https://github.com/gardener/gardener-extension-provider-azure).

## Remedy controller retirement

The retirement has two deployment stages, followed by removal of migration support:

| Release | Change |
| --- | --- |
| **v1.67.0 (step 1)** | Retire the Remedy controller and make legacy cleanup unconditional. Retain the `PublicIPAddress` and `VirtualMachine` CRDs so cleanup can finish before their removal. |
| **v1.68.0 (step 2, breaking)** | Remove the two CRDs from the extension chart. Any remaining CRs must have no finalizers that could block CRD deletion. |
| **v1.70.0** | Remove the compatibility feature gate, migration cleanup, and its RBAC permissions. |

### Step 1: retire the controller and clean up

The extension no longer deploys the Remedy controller. Its charts, image, health checks, and Go module dependency are removed.
`DisableRemedyController` is a deprecated compatibility setting: both `true` and `false` are accepted and ignored.
Remove it from extension configurations before v1.70.0. Cleanup is the only operational mode.

Before any Remedy CR or finalizer cleanup, the extension withdraws the legacy Deployment from the seed ManagedResource, deletes the Deployment, and waits for its pods to terminate.
It records and acknowledges that specific withdrawal across retries; unrelated chart-apply failures do not block cleanup after Resource Manager has finished removing the obsolete objects. A ManagedResource already being deleted must disappear before cleanup can proceed, so an in-flight reconciliation cannot recreate the retired controller.
It then removes legacy seed CRs, the shoot-access secret, shoot Service/Node finalizers, and legacy shoot RBAC.
This also runs on deletion and migration, without requiring a preceding successful reconciliation.
During normal deletion, shoot cleanup follows the seed's kube-apiserver Deployment state: an absent or terminating API server permits seed-only cleanup, while a scaled-down or unavailable API server causes a retry. Once the API server is available, cleanup runs even if the shoot's hibernation flags are still set.
Force deletion stops the controller and cleans up seed resources without requiring shoot credentials or connectivity; shoot-side cleanup cannot be guaranteed for an unreachable shoot.
Seed cleanup also runs for hibernated shoots. Their shoot-side cleanup resumes when they wake up.

**Step 1 is complete only when no Remedy Deployments or pods remain on any seed.** Scaling a Deployment to zero is insufficient.
Reconcile all existing shoots on v1.67.x and check each seed:

```sh
kubectl --context <seed> get deployments,pods -A -l app=remedy-controller-azure
kubectl --context <seed> get publicipaddresses.azure.remedy.gardener.cloud,virtualmachines.azure.remedy.gardener.cloud -A
```

Both commands should normally report no resources. Also verify that no Deployment named `remedy-controller-azure` remains, including any manually modified Deployment whose labels differ.

### Step 2: remove CRDs in v1.68.0 — operator action required

**This is a breaking upgrade. Complete step 1 before upgrading to v1.68.0; do not skip directly from a pre-retirement version.**
Resource Manager deletes removed chart resources before applying the new extension Deployment.
A remaining CR with a finalizer can therefore hold CRD deletion open and prevent the new extension image from rolling out.
Do not rely on the v1.68.0 controller to unblock its own installation.

If some shoots have not reconciled, operators must manually finish the retirement on their seeds before the upgrade:

1. Stop and remove the corresponding Remedy Deployments and pods. Prefer triggering reconciliation with v1.67.x. For manual retirement, first remove the Remedy Deployment from the owning seed ManagedResource's desired manifests, then delete the Deployment and wait for its pods to disappear. Deleting or scaling the live Deployment alone is insufficient because Resource Manager can recreate it.
2. Inspect all remaining Remedy CRs and their finalizers:

   ```sh
   kubectl --context <seed> get publicipaddresses.azure.remedy.gardener.cloud,virtualmachines.azure.remedy.gardener.cloud -A \
     -o custom-columns='KIND:.kind,NAMESPACE:.metadata.namespace,NAME:.metadata.name,FINALIZERS:.metadata.finalizers'
   ```

3. After the controller has stopped and any required finalization has been handled, manually clear finalizers from each remaining CR. For example:

   ```sh
   kubectl --context <seed> -n <shoot-namespace> patch publicipaddresses.azure.remedy.gardener.cloud <name> --type=merge -p '{"metadata":{"finalizers":[]}}'
   kubectl --context <seed> -n <shoot-namespace> patch virtualmachines.azure.remedy.gardener.cloud <name> --type=merge -p '{"metadata":{"finalizers":[]}}'
   ```

   This bypasses finalization, so inspect all finalizers before clearing them. Delete the cleaned-up CRs, or allow CRD deletion during the upgrade to remove them.
4. Repeat the seed-wide checks. There must be no Remedy Deployments/pods, and every remaining Remedy CR must have an empty finalizer list.

Removing a seed CRD does not remove finalizers from shoot Services or Nodes.
Their migration cleanup remains through v1.69.x and tolerates missing CRDs.
Reconcile all shoots, including waking hibernated shoots, and verify removal of their Remedy Service/Node finalizers before upgrading to **v1.70.0**.

## gardener-extension-admission-azure

### Authentication against the Garden cluster
There are several authentication possibilities depending on whether or not [the concept of *Virtual Garden*](https://github.com/gardener/garden-setup#concept-the-virtual-cluster) is used.

#### *Virtual Garden* is not used, i.e., the `runtime` Garden cluster is also the `target` Garden cluster.

**Automounted Service Account Token**
The easiest way to deploy the `gardener-extension-admission-azure` component will be to not provide `kubeconfig` at all. This way in-cluster configuration and an automounted service account token will be used. The drawback of this approach is that the automounted token will not be automatically rotated.

#### *Virtual Garden* is used, i.e., the `runtime` Garden cluster is different from the `target` Garden cluster.

**Service Account**
The easiest way to setup the authentication will be to create a service account and the respective roles will be bound to this service account in the `target` cluster. Then use the generated service account token and craft a `kubeconfig` which will be used by the workload in the `runtime` cluster. This approach does not provide a solution for the rotation of the service account token. However, this setup can be achieved by setting `.Values.global.virtualGarden.enabled: true` and following these steps:

1. Deploy the `application` part of the charts in the `target` cluster.
2. Get the service account token and craft the `kubeconfig`.
3. Set the crafted `kubeconfig` and deploy the `runtime` part of the charts in the `runtime` cluster.

**Client Certificate**
Another solution will be to bind the roles in the `target` cluster to a `User` subject instead of a service account and use a client certificate for authentication. This approach does not provide a solution for the client certificate rotation. However, this setup can be achieved by setting both `.Values.global.virtualGarden.enabled: true` and `.Values.global.virtualGarden.user.name`, then following these steps:

1. Generate a client certificate for the `target` cluster for the respective user.
2. Deploy the `application` part of the charts in the `target` cluster.
3. Craft a `kubeconfig` using the already generated client certificate.
4. Set the crafted `kubeconfig` and deploy the `runtime` part of the charts in the `runtime` cluster.
