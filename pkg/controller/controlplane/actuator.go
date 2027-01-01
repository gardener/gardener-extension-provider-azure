// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"

	extensionscontroller "github.com/gardener/gardener/extensions/pkg/controller"
	"github.com/gardener/gardener/extensions/pkg/controller/controlplane"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// NewActuator creates a new Actuator that acts upon and updates the status of ControlPlane resources.
// TODO(kon-angelo): Remove this actuator wrapper together with the remedy-controller cleanup in v1.70.0.
func NewActuator(mgr manager.Manager, a controlplane.Actuator) controlplane.Actuator {
	return &actuator{
		Actuator:       a,
		client:         mgr.GetClient(),
		apiReader:      mgr.GetAPIReader(),
		newShootClient: newShootClient,
	}
}

// actuator wraps the generic actuator and removes leftovers of the retired remedy-controller.
type actuator struct {
	controlplane.Actuator
	client         client.Client
	apiReader      client.Reader
	newShootClient func(ctx context.Context, c client.Client, namespace string) (client.Client, error)
}

// Reconcile reconciles the control plane and removes remedy-controller leftovers.
func (a *actuator) Reconcile(ctx context.Context, log logr.Logger, cp *extensionsv1alpha1.ControlPlane, cluster *extensionscontroller.Cluster) (bool, error) {
	requeue, err := a.Actuator.Reconcile(ctx, log, cp, cluster)
	if err != nil {
		return requeue, err
	}
	return a.cleanupRemedyController(ctx, log, cp, requeue)
}

// Restore restores the control plane and removes remedy-controller leftovers.
func (a *actuator) Restore(ctx context.Context, log logr.Logger, cp *extensionsv1alpha1.ControlPlane, cluster *extensionscontroller.Cluster) (bool, error) {
	requeue, err := a.Actuator.Restore(ctx, log, cp, cluster)
	if err != nil {
		return requeue, err
	}
	return a.cleanupRemedyController(ctx, log, cp, requeue)
}

// Delete removes remedy-controller finalizers from the shoot before deleting the control plane, and the
// remedy-controller seed resources afterwards.
func (a *actuator) Delete(ctx context.Context, log logr.Logger, cp *extensionsv1alpha1.ControlPlane, cluster *extensionscontroller.Cluster) error {
	if err := a.cleanupShootRemedyResources(ctx, log, cp); err != nil {
		return err
	}
	if err := a.Actuator.Delete(ctx, log, cp, cluster); err != nil {
		return err
	}
	return cleanupSeedRemedyResources(ctx, a.client, cp.Namespace)
}

// ForceDelete forcefully deletes the control plane and the remedy-controller seed resources. It requires neither
// shoot access nor waits for any remedy-controller state.
func (a *actuator) ForceDelete(ctx context.Context, log logr.Logger, cp *extensionsv1alpha1.ControlPlane, cluster *extensionscontroller.Cluster) error {
	if err := a.Actuator.ForceDelete(ctx, log, cp, cluster); err != nil {
		return err
	}
	return cleanupSeedRemedyResources(ctx, a.client, cp.Namespace)
}

// Migrate removes remedy-controller finalizers from the shoot while the source seed still has shoot access, and then
// migrates the control plane.
func (a *actuator) Migrate(ctx context.Context, log logr.Logger, cp *extensionsv1alpha1.ControlPlane, cluster *extensionscontroller.Cluster) error {
	if err := a.cleanupShootRemedyResources(ctx, log, cp); err != nil {
		return err
	}
	if err := a.Actuator.Migrate(ctx, log, cp, cluster); err != nil {
		return err
	}
	return cleanupSeedRemedyResources(ctx, a.client, cp.Namespace)
}

func (a *actuator) cleanupRemedyController(ctx context.Context, log logr.Logger, cp *extensionsv1alpha1.ControlPlane, requeue bool) (bool, error) {
	removed, err := remedyControllerRemoved(ctx, a.client, a.apiReader, cp.Namespace)
	if err != nil {
		return requeue, err
	}
	if !removed {
		// A still running remedy-controller could add finalizers again, hence clean up only after it is gone.
		log.Info("Waiting for remedy-controller deployment to be deleted")
		return true, nil
	}

	if err := cleanupSeedRemedyResources(ctx, a.client, cp.Namespace); err != nil {
		return requeue, err
	}
	return requeue, a.cleanupShootRemedyResources(ctx, log, cp)
}

// cleanupShootRemedyResources removes remedy-controller leftovers from the shoot if its API server is available and
// marks the ControlPlane once done. Hibernated shoots are cleaned up once they wake up.
func (a *actuator) cleanupShootRemedyResources(ctx context.Context, log logr.Logger, cp *extensionsv1alpha1.ControlPlane) error {
	if metav1.HasAnnotation(cp.ObjectMeta, remedyCleanupDoneAnnotation) {
		return nil
	}

	available, err := a.shootAPIServerAvailable(ctx, cp.Namespace)
	if err != nil {
		return err
	}
	if !available {
		log.Info("Skipping remedy-controller cleanup in shoot because its API server is not available")
		return nil
	}

	shootClient, err := a.newShootClient(ctx, a.client, cp.Namespace)
	if err != nil {
		return err
	}
	if err := cleanupShootRemedyResources(ctx, shootClient); err != nil {
		return fmt.Errorf("failed cleaning up remedy-controller resources in shoot: %w", err)
	}

	patch := client.MergeFrom(cp.DeepCopy())
	metav1.SetMetaDataAnnotation(&cp.ObjectMeta, remedyCleanupDoneAnnotation, "true")
	return a.client.Patch(ctx, cp, patch)
}

// shootAPIServerAvailable checks the kube-apiserver Deployment rather than the hibernation settings, because gardenlet
// wakes up the API server of hibernated shoots for deletion and migration without changing them.
func (a *actuator) shootAPIServerAvailable(ctx context.Context, namespace string) (bool, error) {
	deployment := &appsv1.Deployment{}
	if err := a.apiReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: v1beta1constants.DeploymentNameKubeAPIServer}, deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed reading kube-apiserver deployment: %w", err)
	}

	return deployment.DeletionTimestamp == nil &&
		ptr.Deref(deployment.Spec.Replicas, 1) > 0 &&
		deployment.Status.AvailableReplicas > 0, nil
}
