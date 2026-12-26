// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"fmt"

	extensionsconfigv1alpha1 "github.com/gardener/gardener/extensions/pkg/apis/config/v1alpha1"
	"github.com/gardener/gardener/extensions/pkg/util"
	"github.com/gardener/gardener/pkg/controllerutils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// TODO(kon-angelo): Remove all remedy-controller cleanup code in v1.70.0.
const (
	remedyControllerName        = "remedy-controller-azure"
	remedyShootAccessSecretName = "shoot-access-" + remedyControllerName
	remedyShootRBACName         = "extensions.gardener.cloud:provider-azure:" + remedyControllerName
	remedyServiceFinalizer      = "azure.remedy.gardener.cloud/service"
	remedyNodeFinalizer         = "azure.remedy.gardener.cloud/node"
	// remedyCleanupDoneAnnotation is set on the ControlPlane once all shoot-side remedy-controller leftovers are removed.
	remedyCleanupDoneAnnotation = "azure.provider.extensions.gardener.cloud/remedy-cleanup-done"
)

var remedyCustomResources = []struct {
	gvk       schema.GroupVersionKind
	finalizer string
}{
	{gvk: schema.GroupVersionKind{Group: "azure.remedy.gardener.cloud", Version: "v1alpha1", Kind: "PublicIPAddress"}, finalizer: "azure.remedy.gardener.cloud/publicipaddress"},
	{gvk: schema.GroupVersionKind{Group: "azure.remedy.gardener.cloud", Version: "v1alpha1", Kind: "VirtualMachine"}, finalizer: "azure.remedy.gardener.cloud/virtualmachine"},
}

// remedyControllerRemoved deletes a leftover remedy-controller Deployment and reports whether it is gone. The
// Deployment is deleted with foreground propagation, so it only disappears after its pods have terminated.
func remedyControllerRemoved(ctx context.Context, c client.Client, reader client.Reader, namespace string) (bool, error) {
	deployment := &appsv1.Deployment{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: remedyControllerName}, deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("failed reading remedy-controller deployment: %w", err)
	}

	if deployment.DeletionTimestamp == nil {
		if err := c.Delete(ctx, deployment, client.PropagationPolicy(metav1.DeletePropagationForeground)); client.IgnoreNotFound(err) != nil {
			return false, fmt.Errorf("failed deleting remedy-controller deployment: %w", err)
		}
	}
	return false, nil
}

// cleanupSeedRemedyResources removes the finalizers of all remedy-controller custom resources in the given namespace,
// deletes them, and deletes the remedy-controller shoot access secret. Missing CRDs are tolerated.
func cleanupSeedRemedyResources(ctx context.Context, c client.Client, namespace string) error {
	if err := removeRemedyCustomResources(ctx, c, namespace); err != nil {
		return err
	}

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: remedyShootAccessSecretName, Namespace: namespace}}
	if err := c.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed deleting remedy-controller shoot access secret: %w", err)
	}
	return nil
}

func removeRemedyCustomResources(ctx context.Context, c client.Client, namespace string) error {
	for _, resource := range remedyCustomResources {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(resource.gvk.GroupVersion().WithKind(resource.gvk.Kind + "List"))
		if err := c.List(ctx, list, client.InNamespace(namespace)); err != nil {
			if isRemedyAPIMissing(err) {
				continue
			}
			return fmt.Errorf("failed listing %s resources: %w", resource.gvk.Kind, err)
		}

		for _, item := range list.Items {
			if err := removeFinalizer(ctx, c, &item, resource.finalizer); err != nil && !isRemedyAPIMissing(err) {
				return fmt.Errorf("failed removing finalizer from %s %s: %w", resource.gvk.Kind, client.ObjectKeyFromObject(&item), err)
			}
		}

		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(resource.gvk)
		if err := c.DeleteAllOf(ctx, obj, client.InNamespace(namespace)); err != nil && !isRemedyAPIMissing(err) {
			return fmt.Errorf("failed deleting %s resources: %w", resource.gvk.Kind, err)
		}
	}
	return nil
}

func isRemedyAPIMissing(err error) bool {
	return meta.IsNoMatchError(err) || apierrors.IsNotFound(err)
}

// cleanupShootRemedyResources removes the remedy-controller finalizers from all Services and Nodes of the shoot and
// deletes the legacy remedy-controller RBAC. The shoot finalizers are removed independently of the seed custom
// resources, because those may already be gone, e.g., for shoots that were hibernated when the controller was disabled.
func cleanupShootRemedyResources(ctx context.Context, shootClient client.Client) error {
	var errs []error

	for _, cleanup := range []struct {
		list      client.ObjectList
		finalizer string
	}{
		{list: &corev1.ServiceList{}, finalizer: remedyServiceFinalizer},
		{list: &corev1.NodeList{}, finalizer: remedyNodeFinalizer},
	} {
		if err := removeFinalizerFromAll(ctx, shootClient, cleanup.list, cleanup.finalizer); err != nil {
			errs = append(errs, err)
		}
	}

	for _, obj := range []client.Object{
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: remedyShootRBACName}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: remedyShootRBACName}},
	} {
		if err := shootClient.Delete(ctx, obj); client.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Errorf("failed deleting remedy-controller %T: %w", obj, err))
		}
	}

	return errors.Join(errs...)
}

func removeFinalizerFromAll(ctx context.Context, c client.Client, list client.ObjectList, finalizer string) error {
	var errs []error

	for {
		if err := c.List(ctx, list, client.Limit(100), client.Continue(list.GetContinue())); err != nil {
			return fmt.Errorf("failed listing %T: %w", list, err)
		}

		if err := meta.EachListItem(list, func(o runtime.Object) error {
			obj := o.(client.Object)
			if !controllerutil.ContainsFinalizer(obj, finalizer) {
				return nil
			}
			if err := removeFinalizer(ctx, c, obj, finalizer); err != nil {
				errs = append(errs, fmt.Errorf("failed removing finalizer %s from %T %s: %w", finalizer, obj, client.ObjectKeyFromObject(obj), err))
			}
			return nil
		}); err != nil {
			return err
		}

		if list.GetContinue() == "" {
			return errors.Join(errs...)
		}
	}
}

// removeFinalizer removes the finalizer from the given object. On conflicts, the object is re-read and the removal is
// retried.
func removeFinalizer(ctx context.Context, c client.Client, obj client.Object, finalizer string) error {
	first := true
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if !first {
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
				return client.IgnoreNotFound(err)
			}
		}
		first = false

		if !controllerutil.ContainsFinalizer(obj, finalizer) {
			return nil
		}
		return controllerutils.RemoveFinalizers(ctx, c, obj, finalizer)
	})
}

func newShootClient(ctx context.Context, c client.Client, namespace string) (client.Client, error) {
	_, shootClient, err := util.NewClientForShoot(ctx, c, namespace, client.Options{}, extensionsconfigv1alpha1.RESTOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed creating shoot client: %w", err)
	}
	return shootClient, nil
}
