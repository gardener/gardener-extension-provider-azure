// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"
	"time"

	"github.com/gardener/gardener/extensions/pkg/controller/controlplane/genericactuator"
	v1beta1helper "github.com/gardener/gardener/pkg/api/core/v1beta1/helper"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	resourcesv1alpha1 "github.com/gardener/gardener/pkg/apis/resources/v1alpha1"
	reconcilerutils "github.com/gardener/gardener/pkg/controllerutils/reconciler"
	"github.com/gardener/gardener/pkg/resourcemanager/controller/garbagecollector/references"
	"github.com/gardener/gardener/pkg/utils/managedresources"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	yamlserializer "k8s.io/apimachinery/pkg/runtime/serializer/yaml"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TODO(kon-angelo): Remove the legacy controller shutdown preflight in v1.70.0.
const remedyDeploymentName = "remedy-controller-azure"

// ensureRemedyControllerStopped uses only the seed API, including during deletion and force deletion.
// Withdraw the Deployment from its authoritative manifest before deleting it; otherwise resource-manager
// can recreate it. Wait for both resource-manager's acknowledgement and actual pod termination before
// removing any CRs or finalizers. Other control-plane components need not be healthy.
func (a *actuator) ensureRemedyControllerStopped(ctx context.Context, namespace string) error {
	mr, changed, err := a.withdrawRemedyDeployment(ctx, namespace)
	if err != nil {
		return err
	}

	wait := &reconcilerutils.RequeueAfterError{
		RequeueAfter: 5 * time.Second,
	}
	deployment := &appsv1.Deployment{}
	if err := a.apiReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: remedyDeploymentName}, deployment); err == nil {
		if err := a.client.Delete(ctx, deployment, client.PropagationPolicy(metav1.DeletePropagationForeground)); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("could not delete legacy remedy controller deployment: %w", err)
		}
		return wait
	} else if !apierrors.IsNotFound(err) {
		return err
	}

	pods := &corev1.PodList{}
	if err := a.apiReader.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels{"app": remedyDeploymentName}); err != nil {
		return err
	}
	if len(pods.Items) != 0 {
		// Also retire orphaned pods if their Deployment has already disappeared.
		for i := range pods.Items {
			if err := a.client.Delete(ctx, &pods.Items[i]); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
		return wait
	}

	if !remedyManagedResourceApplied(mr, changed) {
		return wait
	}
	return nil
}

func remedyManagedResourceApplied(mr *resourcesv1alpha1.ManagedResource, changed bool) bool {
	if mr == nil || mr.DeletionTimestamp != nil {
		return true
	}
	applied := v1beta1helper.GetCondition(mr.Status.Conditions, resourcesv1alpha1.ResourcesApplied)
	return !changed && mr.Status.ObservedGeneration == mr.Generation && applied != nil && applied.Status == gardencorev1beta1.ConditionTrue
}

// withdrawRemedyDeployment replaces only manifests containing the old Deployment, retaining all other
// objects and ManagedResource settings. In particular, this does not require a full Reconcile (which
// may no longer be possible during deletion), nor does it tear down CCM or CSI before shoot cleanup.
func (a *actuator) withdrawRemedyDeployment(ctx context.Context, namespace string) (*resourcesv1alpha1.ManagedResource, bool, error) {
	return a.withdrawRemedyObjects(ctx, namespace, genericactuator.ControlPlaneSeedChartResourceName, func(obj client.Object) bool {
		return obj.GetObjectKind().GroupVersionKind().Group == appsv1.GroupName && obj.GetObjectKind().GroupVersionKind().Kind == "Deployment" && obj.GetName() == remedyDeploymentName && obj.GetNamespace() == namespace
	})
}

func (a *actuator) withdrawRemedyObjects(ctx context.Context, namespace, name string, remove func(client.Object) bool) (*resourcesv1alpha1.ManagedResource, bool, error) {
	var (
		mr      *resourcesv1alpha1.ManagedResource
		changed bool
	)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		changed = false
		mr = &resourcesv1alpha1.ManagedResource{}
		if err := a.apiReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, mr); err != nil {
			mr = nil
			return client.IgnoreNotFound(err)
		}
		if mr.DeletionTimestamp != nil {
			// A deleting ManagedResource no longer applies its desired objects.
			return nil
		}

		for i, ref := range mr.Spec.SecretRefs {
			secret := &corev1.Secret{}
			if err := a.apiReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, secret); err != nil {
				return err
			}
			objects, err := managedresources.ExtractObjectsFromSecret(yamlserializer.NewDecodingSerializer(unstructured.UnstructuredJSONScheme), secret)
			if err != nil {
				return fmt.Errorf("could not decode control-plane manifest %s: %w", ref.Name, err)
			}
			var (
				data    []byte
				removed bool
			)
			for _, obj := range objects {
				if remove(obj) {
					removed = true
					continue
				}
				encoded, err := obj.(*unstructured.Unstructured).MarshalJSON()
				if err != nil {
					return err
				}
				data = append(data, []byte("---\n")...)
				data = append(data, encoded...)
				data = append(data, '\n')
			}
			if !removed {
				continue
			}
			name, replacement := managedresources.NewSecret(a.client, namespace, "remedy-retirement", map[string][]byte{"resources.yaml": data}, true)
			if err := replacement.Reconcile(ctx); err != nil {
				return err
			}
			mr.Spec.SecretRefs[i].Name = name
			changed = true
		}
		if !changed {
			return nil
		}
		if err := references.InjectAnnotations(mr); err != nil {
			return err
		}
		return a.client.Update(ctx, mr)
	})
	return mr, changed, err
}
