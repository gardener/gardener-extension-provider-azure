// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"time"

	extensionsconfigv1alpha1 "github.com/gardener/gardener/extensions/pkg/apis/config/v1alpha1"
	extensionscontroller "github.com/gardener/gardener/extensions/pkg/controller"
	"github.com/gardener/gardener/extensions/pkg/controller/controlplane"
	"github.com/gardener/gardener/extensions/pkg/controller/controlplane/genericactuator"
	"github.com/gardener/gardener/extensions/pkg/util"
	v1beta1helper "github.com/gardener/gardener/pkg/api/core/v1beta1/helper"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	"github.com/gardener/gardener/pkg/controllerutils"
	reconcilerutils "github.com/gardener/gardener/pkg/controllerutils/reconciler"
	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// TODO(kon-angelo): Remove this actuator wrapper and all remedy-controller migration code in v1.70.0.
const (
	publicIpFinalizerString       = "azure.remedy.gardener.cloud/publicipaddress"
	virtualMachineFinalizerString = "azure.remedy.gardener.cloud/virtualmachine"
	serviceFinalizerName          = "azure.remedy.gardener.cloud/service"
	nodeFinalizerName             = "azure.remedy.gardener.cloud/node"
	remedyAPIVersion              = "azure.remedy.gardener.cloud/v1alpha1"
	publicIPAddressKind           = "PublicIPAddress"
	virtualMachineKind            = "VirtualMachine"
	remedyShootAccessSecretName   = "shoot-access-remedy-controller-azure"
	remedyShootRBACName           = "extensions.gardener.cloud:provider-azure:remedy-controller-azure"
)

// NewActuator creates a new Actuator that acts upon and updates the status of ControlPlane resources.
func NewActuator(
	mgr manager.Manager,
	a controlplane.Actuator,
) controlplane.Actuator {
	return &actuator{
		Actuator:  a,
		client:    mgr.GetClient(),
		apiReader: mgr.GetAPIReader(),
	}
}

// actuator is an Actuator that acts upon and updates the status of ControlPlane resources.
type actuator struct {
	controlplane.Actuator
	client    client.Client
	apiReader client.Reader
}

func (a *actuator) Reconcile(
	ctx context.Context,
	log logr.Logger,
	cp *extensionsv1alpha1.ControlPlane,
	cluster *extensionscontroller.Cluster,
) (bool, error) {
	// Track withdrawal before the generic actuator replaces the old immutable seed chart.
	if _, _, err := a.withdrawRemedyDeployment(ctx, cp.Namespace, true); err != nil {
		return false, err
	}
	// Call Reconcile on the composed Actuator
	ok, err := a.Actuator.Reconcile(ctx, log, cp, cluster)
	if err != nil {
		return ok, err
	}

	_, err = a.cleanupRemedyController(ctx, log, cp.Namespace, cluster, false)
	return ok, err
}

// Delete reconciles the given controlplane and cluster, deleting the additional
// control plane components as needed.
// It also cleans up legacy remedy-controller resources and finalizers.
func (a *actuator) Delete(
	ctx context.Context,
	log logr.Logger,
	cp *extensionsv1alpha1.ControlPlane,
	cluster *extensionscontroller.Cluster,
) error {
	if cluster != nil && v1beta1helper.ShootNeedsForceDeletion(cluster.Shoot) {
		return a.ForceDelete(ctx, log, cp, cluster)
	}
	// Cleanup must precede the composed deletion, which waits for shoot Services to disappear.
	if _, err := a.cleanupRemedyController(ctx, log, cp.Namespace, cluster, true); err != nil {
		return err
	}
	return a.Actuator.Delete(ctx, log, cp, cluster)
}

// ForceDelete forcefully deletes the controlplane.
func (a *actuator) ForceDelete(
	ctx context.Context,
	log logr.Logger,
	cp *extensionsv1alpha1.ControlPlane,
	cluster *extensionscontroller.Cluster,
) error {
	// Force deletion must remain possible without shoot credentials or a reachable shoot API.
	if err := a.ensureRemedyControllerStopped(ctx, cp.Namespace); err != nil {
		return err
	}
	if err := a.forceDeleteSeedRemedyControllerResources(ctx, log, cp.Namespace); err != nil {
		return err
	}
	return a.Actuator.ForceDelete(ctx, log, cp, cluster)
}

// Migrate reconciles the given controlplane and cluster, migrating the additional
// control plane components as needed.
// It also cleans up legacy remedy-controller resources and finalizers.
func (a *actuator) Migrate(
	ctx context.Context,
	log logr.Logger,
	cp *extensionsv1alpha1.ControlPlane,
	cluster *extensionscontroller.Cluster,
) error {
	// Clean up while source seed resources and shoot credentials are still available.
	shootClient, err := a.cleanupRemedyController(ctx, log, cp.Namespace, cluster, false)
	if err != nil {
		return err
	}
	// Withdraw RBAC from the authoritative shoot manifest before migration preserves its objects.
	// Finish the cleanup while source credentials are still available, so failures remain retryable.
	// Hibernated shoots defer shoot-side cleanup until they wake up, including after restore.
	if shootClient != nil {
		mr, _, err := a.withdrawRemedyObjects(ctx, cp.Namespace, genericactuator.ControlPlaneShootChartResourceName, func(obj client.Object) bool {
			gvk := obj.GetObjectKind().GroupVersionKind()
			return gvk.Group == rbacv1.GroupName && (gvk.Kind == "ClusterRole" || gvk.Kind == "ClusterRoleBinding") && obj.GetName() == remedyShootRBACName
		}, false)
		if err != nil {
			return err
		}
		if !remedyManagedResourceWithdrawn(mr) {
			return &reconcilerutils.RequeueAfterError{RequeueAfter: 5 * time.Second}
		}
		if err := deleteRemedyShootRBAC(ctx, shootClient); err != nil {
			return err
		}
	}
	return a.Actuator.Migrate(ctx, log, cp, cluster)
}

// Restore restores the controlplane and cleans up legacy remedy-controller resources and finalizers.
func (a *actuator) Restore(
	ctx context.Context,
	log logr.Logger,
	cp *extensionsv1alpha1.ControlPlane,
	cluster *extensionscontroller.Cluster,
) (bool, error) {
	if _, _, err := a.withdrawRemedyDeployment(ctx, cp.Namespace, true); err != nil {
		return false, err
	}
	requeue, err := a.Actuator.Restore(ctx, log, cp, cluster)
	if err != nil {
		return requeue, err
	}
	_, err = a.cleanupRemedyController(ctx, log, cp.Namespace, cluster, false)
	return requeue, err
}

func (a *actuator) forceDeleteSeedRemedyControllerResources(ctx context.Context, log logr.Logger, namespace string) error {
	log.Info("Removing legacy remedy controller resources")
	for _, resource := range []struct {
		kind      string
		finalizer string
	}{
		{kind: publicIPAddressKind, finalizer: publicIpFinalizerString},
		{kind: virtualMachineKind, finalizer: virtualMachineFinalizerString},
	} {
		list := newRemedyResourceList(resource.kind)
		if err := a.client.List(ctx, list, client.InNamespace(namespace)); err != nil {
			if ignoreMissingRemedyAPI(err) == nil {
				continue
			}
			return fmt.Errorf("could not list legacy %s resources: %w", resource.kind, err)
		}
		for i := range list.Items {
			obj := &list.Items[i]
			if controllerutil.ContainsFinalizer(obj, resource.finalizer) {
				if err := controllerutils.RemoveFinalizers(ctx, a.client, obj, resource.finalizer); ignoreMissingRemedyAPI(err) != nil {
					return fmt.Errorf("could not remove finalizer from legacy %s: %w", resource.kind, err)
				}
			}
		}
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion(remedyAPIVersion)
		obj.SetKind(resource.kind)
		if err := a.client.DeleteAllOf(ctx, obj, client.InNamespace(namespace)); ignoreMissingRemedyAPI(err) != nil {
			return fmt.Errorf("could not delete legacy %s resources: %w", resource.kind, err)
		}
	}

	return client.IgnoreNotFound(a.client.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: remedyShootAccessSecretName, Namespace: namespace,
	}}))
}

func newRemedyResourceList(kind string) *unstructured.UnstructuredList {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.FromAPIVersionAndKind(remedyAPIVersion, kind+"List"))
	return list
}

func ignoreMissingRemedyAPI(err error) error {
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// During deletion, gardenlet can wake kube-apiserver without clearing the hibernation flags.
func (a *actuator) shootRemedyCleanupNeeded(ctx context.Context, namespace string, cluster *extensionscontroller.Cluster, deleting bool) (bool, error) {
	if !deleting {
		return !extensionscontroller.IsHibernated(cluster), nil
	}

	apiServer := &appsv1.Deployment{}
	if err := a.apiReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: v1beta1constants.DeploymentNameKubeAPIServer}, apiServer); err != nil {
		if apierrors.IsNotFound(err) {
			// Match gardenlet's deletion preflight: the API server was never deployed, or it
			// was already removed after shoot-side cleanup in a previous deletion attempt.
			return false, nil
		}
		return false, err
	}
	if apiServer.DeletionTimestamp != nil {
		return false, nil
	}
	if ptr.Deref(apiServer.Spec.Replicas, 1) == 0 || apiServer.Status.AvailableReplicas == 0 {
		// Do not open a shoot client while the API is down, or delegate to deletion that
		// could wait on uncleared finalizers. Seed cleanup still progresses on this retry.
		return false, &reconcilerutils.RequeueAfterError{RequeueAfter: 5 * time.Second}
	}
	return true, nil
}

func (a *actuator) forceDeleteShootRemedyControllerResources(ctx context.Context, log logr.Logger, namespace string, cluster *extensionscontroller.Cluster, deleting bool) (client.Client, error) {
	if needed, err := a.shootRemedyCleanupNeeded(ctx, namespace, cluster, deleting); err != nil || !needed {
		return nil, err
	}

	_, shootClient, err := util.NewClientForShoot(ctx, a.client, namespace, client.Options{}, extensionsconfigv1alpha1.RESTOptions{})
	if err != nil {
		log.Info("Could not create shoot client to check for existing remedy controller resources", "error", err.Error())
		return nil, err
	}

	// The seed CRDs may already have been removed by the extension chart upgrade.
	// Shoot finalizers must be cleaned up independently of the existence of seed resources.
	if err := a.forceDeleteRemedyServiceFinalizer(ctx, log, shootClient); err != nil {
		return shootClient, fmt.Errorf("could not remove remedy controller finalizers from services: %w", err)
	}

	if err := a.forceDeleteRemedyNodeFinalizer(ctx, log, shootClient); err != nil {
		return shootClient, fmt.Errorf("could not remove remedy controller finalizers from nodes: %w", err)
	}

	return shootClient, deleteRemedyShootRBAC(ctx, shootClient)
}

func deleteRemedyShootRBAC(ctx context.Context, shootClient client.Client) error {
	// Migration keeps shoot objects. Remove legacy RBAC explicitly so restore cannot orphan it.
	return errors.Join(
		client.IgnoreNotFound(shootClient.Delete(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: remedyShootRBACName}})),
		client.IgnoreNotFound(shootClient.Delete(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: remedyShootRBACName}})),
	)
}

func (a *actuator) cleanupRemedyController(ctx context.Context, log logr.Logger, namespace string, cluster *extensionscontroller.Cluster, deleting bool) (client.Client, error) {
	if err := a.ensureRemedyControllerStopped(ctx, namespace); err != nil {
		return nil, err
	}
	// Seed cleanup must also progress for hibernated shoots and when shoot access fails.
	seedErr := a.forceDeleteSeedRemedyControllerResources(ctx, log, namespace)
	shootClient, shootErr := a.forceDeleteShootRemedyControllerResources(ctx, log, namespace, cluster, deleting)
	if seedErr == nil {
		// The generic reconciler recognizes RequeueAfterError by a direct type assertion.
		return shootClient, shootErr
	}
	return shootClient, errors.Join(seedErr, shootErr)
}

func (a *actuator) forceDeleteRemedyNodeFinalizer(ctx context.Context, log logr.Logger, shootClient client.Client) error {
	nodes := &corev1.NodeList{}
	var errs error

	for {
		if err := shootClient.List(ctx, nodes, client.Limit(100), client.Continue(nodes.GetContinue())); err != nil {
			log.Info("Could not list nodes in shoot cluster to check for existing remedy controller resources", "error", err)
			return err
		}

		for _, node := range nodes.Items {
			if controllerutil.ContainsFinalizer(&node, nodeFinalizerName) {
				if retryErr := retry.RetryOnConflict(retry.DefaultRetry,
					func() error {
						err := shootClient.Get(ctx, client.ObjectKey{Name: node.Name}, &node)
						if err != nil {
							return client.IgnoreNotFound(err)
						}
						return controllerutils.RemoveFinalizers(ctx, shootClient, &node, nodeFinalizerName)
					}); retryErr != nil {
					log.Info("Could not remove remedy finalizer from node", "name", node.Name, "error", retryErr)
					errs = errors.Join(errs, retryErr)
					continue
				}
			}
		}
		if nodes.GetContinue() == "" {
			break
		}
	}
	return errs
}

func (a *actuator) forceDeleteRemedyServiceFinalizer(ctx context.Context, log logr.Logger, shootClient client.Client) error {
	services := &corev1.ServiceList{}
	var errs error

	for {
		if err := shootClient.List(ctx, services, client.Limit(100), client.Continue(services.GetContinue())); err != nil {
			log.Info("Could not list services in shoot cluster to check for existing remedy controller resources", "error", err)
			return err
		}

		for _, service := range services.Items {
			if controllerutil.ContainsFinalizer(&service, serviceFinalizerName) {
				if retryErr := retry.RetryOnConflict(retry.DefaultRetry,
					func() error {
						err := shootClient.Get(ctx, client.ObjectKeyFromObject(&service), &service)
						if err != nil {
							return client.IgnoreNotFound(err)
						}
						return controllerutils.RemoveFinalizers(ctx, shootClient, &service, serviceFinalizerName)
					}); retryErr != nil {
					log.Info("Could not remove remedy finalizer from service", "namespace", service.Namespace, "name", service.Name, "error", retryErr)
					errs = errors.Join(errs, retryErr)
					continue
				}
			}
		}
		if services.GetContinue() == "" {
			break
		}
	}
	return errs
}
