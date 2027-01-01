// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// remedyResourceSweeper removes remedy-controller custom resources in all namespaces of the seed. This also covers
// shoots whose ControlPlane is not reconciled anymore, e.g., failed shoots, so that the CRDs can be removed without
// remaining finalizers blocking their deletion.
// TODO(kon-angelo): Remove this sweeper together with the remedy-controller cleanup in v1.70.0.
type remedyResourceSweeper struct {
	log       logr.Logger
	client    client.Client
	apiReader client.Reader
	interval  time.Duration
}

// Start sweeps the remedy-controller custom resources periodically until none are left.
func (s *remedyResourceSweeper) Start(ctx context.Context) error {
	err := wait.PollUntilContextCancel(ctx, s.interval, true, func(ctx context.Context) (bool, error) {
		done, err := s.sweep(ctx)
		if err != nil {
			s.log.Error(err, "Failed sweeping remedy-controller resources, retrying later")
			return false, nil
		}
		return done, nil
	})
	if err != nil && ctx.Err() == nil {
		return err
	}
	s.log.Info("Finished sweeping remedy-controller resources")
	return nil
}

// sweep removes the remedy-controller custom resources in all namespaces without a running remedy-controller. It
// reports whether no resources are left.
func (s *remedyResourceSweeper) sweep(ctx context.Context) (bool, error) {
	namespaces := sets.New[string]()
	for _, resource := range remedyCustomResources {
		list := &metav1.PartialObjectMetadataList{}
		list.SetGroupVersionKind(resource.gvk.GroupVersion().WithKind(resource.gvk.Kind + "List"))
		if err := s.apiReader.List(ctx, list); err != nil {
			if isRemedyAPIMissing(err) {
				continue
			}
			return false, fmt.Errorf("failed listing %s resources: %w", resource.gvk.Kind, err)
		}
		for _, item := range list.Items {
			namespaces.Insert(item.Namespace)
		}
	}

	done := true
	for _, namespace := range sets.List(namespaces) {
		running, err := s.remedyControllerRunning(ctx, namespace)
		if err != nil {
			return false, err
		}
		if running {
			// A running remedy-controller handles its own finalizers. Its ControlPlane reconciliation removes it.
			done = false
			continue
		}

		s.log.Info("Removing remedy-controller resources", "namespace", namespace)
		if err := removeRemedyCustomResources(ctx, s.client, namespace); err != nil {
			return false, fmt.Errorf("failed removing remedy-controller resources in namespace %s: %w", namespace, err)
		}
	}
	return done, nil
}

func (s *remedyResourceSweeper) remedyControllerRunning(ctx context.Context, namespace string) (bool, error) {
	pods := &corev1.PodList{}
	if err := s.apiReader.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels{"app": remedyControllerName}); err != nil {
		return false, fmt.Errorf("failed listing remedy-controller pods in namespace %s: %w", namespace, err)
	}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp == nil {
			return true, nil
		}
	}
	return false, nil
}
