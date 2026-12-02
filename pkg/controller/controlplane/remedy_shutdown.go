// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/gardener/gardener/extensions/pkg/controller/controlplane/genericactuator"
	v1beta1helper "github.com/gardener/gardener/pkg/api/core/v1beta1/helper"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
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
const (
	remedyDeploymentName     = "remedy-controller-azure"
	remedyWithdrawalPending  = "azure.provider.extensions.gardener.cloud/remedy-withdrawal-pending"
	remedyWithdrawalComplete = "azure.provider.extensions.gardener.cloud/remedy-withdrawal-complete"
)

// ensureRemedyControllerStopped uses only the seed API, including during deletion and force deletion.
// Withdraw the Deployment from its authoritative manifest before deleting it; otherwise resource-manager
// can recreate it. Wait for both resource-manager's acknowledgement and actual pod termination before
// removing any CRs or finalizers. Other control-plane components need not be healthy.
func (a *actuator) ensureRemedyControllerStopped(ctx context.Context, namespace string) error {
	mr, _, err := a.withdrawRemedyDeployment(ctx, namespace, false)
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

	if !remedyManagedResourceWithdrawn(mr) {
		return wait
	}
	return nil
}

func remedyManagedResourceWithdrawn(mr *resourcesv1alpha1.ManagedResource) bool {
	if mr == nil {
		return true
	}
	// A deletion timestamp does not stop a reconciliation that already read the old manifest.
	// Wait for actual MR disappearance, then check the Deployment and pods again on the next call.
	return mr.DeletionTimestamp == nil && mr.Annotations[remedyWithdrawalPending] == ""
}

func remedyAppliedConditionHash(mr *resourcesv1alpha1.ManagedResource) (string, error) {
	data, err := json.Marshal(v1beta1helper.GetCondition(mr.Status.Conditions, resourcesv1alpha1.ResourcesApplied))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func remedyOldResourcesCleaned(mr *resourcesv1alpha1.ManagedResource) bool {
	applied := v1beta1helper.GetCondition(mr.Status.Conditions, resourcesv1alpha1.ResourcesApplied)
	if applied == nil {
		return false
	}
	// GRM writes these terminal conditions only after cleanOldResources. In particular, an
	// unrelated apply failure is sufficient acknowledgement. Progressing can retain an old
	// ApplyFailed reason and is written before cleanup, so it must not acknowledge withdrawal.
	return (applied.Status == gardencorev1beta1.ConditionTrue && applied.Reason == resourcesv1alpha1.ConditionApplySucceeded) ||
		(applied.Status == gardencorev1beta1.ConditionFalse && (applied.Reason == resourcesv1alpha1.ConditionApplyFailed || applied.Reason == resourcesv1alpha1.ConditionDecodingFailed))
}

// withdrawRemedyDeployment replaces only manifests containing the old Deployment, retaining all other
// objects and ManagedResource settings. In particular, this does not require a full Reconcile (which
// may no longer be possible during deletion), nor does it tear down CCM or CSI before shoot cleanup.
func (a *actuator) withdrawRemedyDeployment(ctx context.Context, namespace string, allowUnknownManifests bool) (*resourcesv1alpha1.ManagedResource, bool, error) {
	return a.withdrawRemedyObjects(ctx, namespace, genericactuator.ControlPlaneSeedChartResourceName, func(obj client.Object) bool {
		return obj.GetObjectKind().GroupVersionKind().Group == appsv1.GroupName && obj.GetObjectKind().GroupVersionKind().Kind == "Deployment" && obj.GetName() == remedyDeploymentName && obj.GetNamespace() == namespace
	}, allowUnknownManifests)
}

func (a *actuator) withdrawRemedyObjects(ctx context.Context, namespace, name string, remove func(client.Object) bool, allowUnknownManifests bool) (*resourcesv1alpha1.ManagedResource, bool, error) {
	var (
		mr             *resourcesv1alpha1.ManagedResource
		changed        bool
		observedRemedy bool
	)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		changed = false
		mr = &resourcesv1alpha1.ManagedResource{}
		if err := a.apiReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, mr); err != nil {
			mr = nil
			return client.IgnoreNotFound(err)
		}
		if mr.DeletionTimestamp != nil {
			// Its immutable manifests can already be gone. Keep the gate closed until the MR
			// itself disappears; a previously started reconcile may still apply those manifests.
			return nil
		}

		originalRefs := slices.Clone(mr.Spec.SecretRefs)
		unknownManifest := false
		for i, ref := range mr.Spec.SecretRefs {
			secret := &corev1.Secret{}
			if err := a.apiReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, secret); err != nil {
				if allowUnknownManifests && apierrors.IsNotFound(err) {
					unknownManifest = true
					break
				}
				return err
			}
			objects, err := managedresources.ExtractObjectsFromSecret(yamlserializer.NewDecodingSerializer(unstructured.UnstructuredJSONScheme), secret)
			if err != nil {
				if allowUnknownManifests {
					unknownManifest = true
					break
				}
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
		if unknownManifest {
			// Pre-composed tracking must allow Reconcile/Restore to replace a broken old
			// manifest. Record uncertainty without altering any of its secret references.
			mr.Spec.SecretRefs = originalRefs
			changed = false
		}
		pending := mr.Annotations[remedyWithdrawalPending]
		hadRemedy := changed || unknownManifest
		if !hadRemedy && pending == "" && mr.Annotations[remedyWithdrawalComplete] != "true" {
			// Preserve evidence from a conflicted attempt even if a concurrent full chart
			// reconciliation has already replaced the original immutable manifest.
			hadRemedy = observedRemedy
			// This also handles upgrades from cleanup implementations that removed desired
			// Remedy objects without recording a pending withdrawal first.
			for _, ref := range mr.Status.Resources {
				obj := &unstructured.Unstructured{}
				obj.SetAPIVersion(ref.APIVersion)
				obj.SetKind(ref.Kind)
				obj.SetName(ref.Name)
				obj.SetNamespace(ref.Namespace)
				if remove(obj) {
					hadRemedy = true
					break
				}
			}
			if !hadRemedy && name == genericactuator.ControlPlaneSeedChartResourceName {
				deployment := &appsv1.Deployment{}
				if err := a.apiReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: remedyDeploymentName}, deployment); err == nil {
					hadRemedy = true
				} else if !apierrors.IsNotFound(err) {
					return err
				}
				if !hadRemedy {
					pods := &corev1.PodList{}
					if err := a.apiReader.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels{"app": remedyDeploymentName}); err != nil {
						return err
					}
					hadRemedy = len(pods.Items) != 0
				}
			}
		}
		observedRemedy = observedRemedy || hadRemedy
		hash, err := remedyAppliedConditionHash(mr)
		if err != nil {
			return err
		}
		switch {
		case hadRemedy:
			// Updating spec and this fingerprint atomically increments resourceVersion. GRM
			// uses Status().Update on its original object (without conflict retry), so an old
			// in-flight reconcile cannot publish a new applied condition after this update.
			metav1.SetMetaDataAnnotation(&mr.ObjectMeta, remedyWithdrawalPending, hash)
			delete(mr.Annotations, remedyWithdrawalComplete)
			if changed {
				if err := references.InjectAnnotations(mr); err != nil {
					return err
				}
			} else {
				// GRM does not watch arbitrary annotation changes. Trigger a fresh reconciliation
				// when only historical or live objects revealed a pending withdrawal.
				metav1.SetMetaDataAnnotation(&mr.ObjectMeta, v1beta1constants.GardenerOperation, v1beta1constants.GardenerOperationReconcile)
			}
		case pending != "" && pending != hash && remedyOldResourcesCleaned(mr):
			// Every conflict retry refetches and rescans the current manifests above. Never
			// acknowledge a concurrent reconciliation that reintroduced a Remedy object.
			metav1.SetMetaDataAnnotation(&mr.ObjectMeta, remedyWithdrawalComplete, "true")
			delete(mr.Annotations, remedyWithdrawalPending)
		default:
			return nil
		}
		return a.client.Update(ctx, mr)
	})
	return mr, changed, err
}
