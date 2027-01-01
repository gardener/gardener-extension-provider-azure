# Deployment of the Azure provider extension

**Disclaimer:** This document is NOT a step by step installation guide for the Azure provider extension and only contains some configuration specifics regarding the installation of different components via the helm charts residing in the Azure provider extension [repository](https://github.com/gardener/gardener-extension-provider-azure).

## Retirement of the remedy-controller

The Azure provider extension no longer deploys the [remedy-controller](https://github.com/gardener/remedy-controller). The `DisableRemedyController` feature gate is deprecated and ignored; remove it from the extension configuration.

No operator action is required. The extension removes the leftovers of the remedy-controller automatically:

- During the ControlPlane reconciliation, it deletes the remedy-controller Deployment, the `PublicIPAddress` and `VirtualMachine` resources in the shoot namespace, and the remedy-controller shoot access secret. Once the shoot's API server is available, it also removes the remedy-controller finalizers from the shoot's Services and Nodes and the legacy RBAC. Hibernated shoots are cleaned up when they wake up. When done, it annotates the ControlPlane with `azure.provider.extensions.gardener.cloud/remedy-cleanup-done=true`.
- A background task removes the `PublicIPAddress` and `VirtualMachine` resources in all namespaces of the seed, including those of shoots that are no longer reconciled (e.g., failed shoots).

The `PublicIPAddress` and `VirtualMachine` CRDs are removed in a later release, once their resources have been cleaned up.

For shoots that are no longer reconciled but still have remedy-controller finalizers on their Services or Nodes, operators can optionally use [`hack/remedy-finalizer-cleanup.sh`](../../hack/remedy-finalizer-cleanup.sh). It lists the affected objects by default and removes only the remedy-controller finalizers with `--apply`.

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
