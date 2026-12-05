// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"
	"time"

	"github.com/gardener/gardener/extensions/pkg/controller/controlplane/genericactuator"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	resourcesv1alpha1 "github.com/gardener/gardener/pkg/apis/resources/v1alpha1"
	reconcilerutils "github.com/gardener/gardener/pkg/controllerutils/reconciler"
	"github.com/gardener/gardener/pkg/utils/managedresources"
	testutils "github.com/gardener/gardener/pkg/utils/test"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("Remedy controller shutdown", func() {
	var (
		ctx = context.Background()
		c   client.Client
		a   *actuator
		mr  *resourcesv1alpha1.ManagedResource
	)

	BeforeEach(func() {
		scheme := runtime.NewScheme()
		Expect(appsv1.AddToScheme(scheme)).To(Succeed())
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(resourcesv1alpha1.AddToScheme(scheme)).To(Succeed())
		c = fakeclient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&resourcesv1alpha1.ManagedResource{}).Build()
		a = &actuator{client: c, apiReader: c}
		mr = &resourcesv1alpha1.ManagedResource{
			ObjectMeta: metav1.ObjectMeta{Name: genericactuator.ControlPlaneSeedChartResourceName, Namespace: namespace, Generation: 2, Labels: map[string]string{"keep": "label"}, Annotations: map[string]string{"keep": "annotation"}},
			Spec: resourcesv1alpha1.ManagedResourceSpec{
				Class: ptr.To("seed"), KeepObjects: ptr.To(false), InjectLabels: map[string]string{"keep": "injected"},
				ForceOverwriteAnnotations: ptr.To(true), DeletePersistentVolumeClaims: ptr.To(false),
				SecretRefs: []corev1.LocalObjectReference{{Name: "legacy-manifest"}, {Name: "other-manifest"}},
			},
			Status: resourcesv1alpha1.ManagedResourceStatus{ObservedGeneration: 1},
		}
	})

	DescribeTable("should withdraw only Remedy and wait for resource-manager acknowledgement", func(compressed bool) {
		manifest := fmt.Sprintf("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: %s\n  namespace: %s\n---\napiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: cloud-controller-manager\n  namespace: %s\nspec:\n  replicas: 2\n", remedyDeploymentName, namespace, namespace)
		key, data := "resources.yaml", []byte(manifest)
		if compressed {
			var err error
			data, err = testutils.BrotliCompression(data)
			Expect(err).NotTo(HaveOccurred())
			key += resourcesv1alpha1.BrotliCompressionSuffix
		}
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "legacy-manifest", Namespace: namespace}, Immutable: ptr.To(true), Data: map[string][]byte{key: data}}
		other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other-manifest", Namespace: namespace}, Data: map[string][]byte{"other.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: keep\n")}}
		for _, obj := range []client.Object{secret, other, mr} {
			Expect(c.Create(ctx, obj)).To(Succeed())
		}
		expectedSpec := mr.Spec.DeepCopy()
		staleReconcile := mr.DeepCopy()
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
		staleReconcile.Status.Conditions = []gardencorev1beta1.Condition{{Type: resourcesv1alpha1.ResourcesApplied, Status: gardencorev1beta1.ConditionFalse, Reason: resourcesv1alpha1.ConditionApplyFailed}}
		Expect(apierrors.IsConflict(c.Status().Update(ctx, staleReconcile))).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(mr), mr)).To(Succeed())
		Expect(mr.Spec.SecretRefs[0].Name).NotTo(Equal(secret.Name))
		expectedSpec.SecretRefs = mr.Spec.SecretRefs
		Expect(mr.Spec).To(Equal(*expectedSpec))
		Expect(mr.Labels).To(HaveKeyWithValue("keep", "label"))
		Expect(mr.Annotations).To(HaveKeyWithValue("keep", "annotation"))
		Expect(mr.Spec.SecretRefs[1].Name).To(Equal(other.Name))
		Expect(c.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
		Expect(secret.Data).To(Equal(map[string][]byte{key: data}))
		objects, err := managedresources.GetObjects(ctx, c, namespace, mr.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(objects).To(HaveLen(2))
		Expect(objects[0].GetName()).To(Equal("cloud-controller-manager"))
		Expect(objects[0].(*appsv1.Deployment).Spec.Replicas).To(Equal(ptr.To[int32](2)))

		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
		mr.Status.ObservedGeneration = mr.Generation
		mr.Status.Conditions = []gardencorev1beta1.Condition{
			{Type: resourcesv1alpha1.ResourcesApplied, Status: gardencorev1beta1.ConditionTrue, Reason: resourcesv1alpha1.ConditionApplySucceeded},
			{Type: resourcesv1alpha1.ResourcesHealthy, Status: gardencorev1beta1.ConditionFalse},
		}
		Expect(c.Status().Update(ctx, mr)).To(Succeed())
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(Succeed())
		// Unrelated control-plane health must not prevent deletion cleanup.
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(Succeed())
	},
		Entry("plain multi-object manifests", false),
		Entry("compressed manifests", true),
	)

	It("should remove an orphaned Deployment even when its ManagedResource is absent", func() {
		deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: remedyDeploymentName, Namespace: namespace}}
		Expect(c.Create(ctx, deployment)).To(Succeed())
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(deployment), deployment))).To(BeTrue())
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(Succeed())
	})

	It("should retain evidence of withdrawal when a concurrent chart update replaces the old manifest", func() {
		legacy := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: namespace}, Data: map[string][]byte{"deployment.yaml": []byte(fmt.Sprintf("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: %s\n  namespace: %s\n", remedyDeploymentName, namespace))}}
		current := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "current", Namespace: namespace}, Data: map[string][]byte{"config.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: newer-chart\n")}}
		mr.Spec.SecretRefs = []corev1.LocalObjectReference{{Name: legacy.Name}}
		for _, obj := range []client.Object{legacy, current, mr} {
			Expect(c.Create(ctx, obj)).To(Succeed())
		}
		conflicted := false
		a.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Update: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if candidate, ok := obj.(*resourcesv1alpha1.ManagedResource); ok && !conflicted {
					conflicted = true
					latest := &resourcesv1alpha1.ManagedResource{}
					Expect(base.Get(ctx, client.ObjectKeyFromObject(candidate), latest)).To(Succeed())
					latest.Spec.SecretRefs = []corev1.LocalObjectReference{{Name: current.Name}}
					Expect(base.Update(ctx, latest)).To(Succeed())
					return apierrors.NewConflict(schema.GroupResource{Group: resourcesv1alpha1.SchemeGroupVersion.Group, Resource: "managedresources"}, candidate.Name, fmt.Errorf("concurrent chart update"))
				}
				return base.Update(ctx, obj, opts...)
			},
		})
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
		Expect(conflicted).To(BeTrue())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(mr), mr)).To(Succeed())
		Expect(mr.Spec.SecretRefs).To(Equal([]corev1.LocalObjectReference{{Name: current.Name}}))
		Expect(mr.Annotations).To(HaveKey(remedyWithdrawalPending))
		Expect(mr.Annotations).To(HaveKeyWithValue(v1beta1constants.GardenerOperation, v1beta1constants.GardenerOperationReconcile))
		mr.Status.Conditions = []gardencorev1beta1.Condition{{Type: resourcesv1alpha1.ResourcesApplied, Status: gardencorev1beta1.ConditionFalse, Reason: resourcesv1alpha1.ConditionApplyFailed}}
		Expect(c.Status().Update(ctx, mr)).To(Succeed())
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(Succeed())
	})

	It("should wait for MR disappearance and recheck for a late apply after deletion started", func() {
		mr.Finalizers = []string{"resources.gardener.cloud/gardener-resource-manager"}
		Expect(c.Create(ctx, mr)).To(Succeed())
		Expect(c.Delete(ctx, mr)).To(Succeed())
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
		// Model the last apply of a reconcile that read the old manifest before deletion.
		deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: remedyDeploymentName, Namespace: namespace}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "late-remedy-pod", Namespace: namespace, Labels: map[string]string{"app": remedyDeploymentName}}}
		Expect(c.Create(ctx, deployment)).To(Succeed())
		Expect(c.Create(ctx, pod)).To(Succeed())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(mr), mr)).To(Succeed())
		mr.Finalizers = nil
		Expect(c.Update(ctx, mr)).To(Succeed())
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(deployment), deployment))).To(BeTrue())
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
		Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pod), pod))).To(BeTrue())
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(Succeed())
	})

	Describe("scoped withdrawal acknowledgement", func() {
		var acknowledge func(gardencorev1beta1.ConditionStatus, string)
		BeforeEach(func() {
			// The current manifest is already Remedy-free, but the last successful status
			// still records it. An unrelated failed apply must not hold cleanup indefinitely.
			mr.Spec.SecretRefs = nil
			mr.Status.Resources = []resourcesv1alpha1.ObjectReference{{ObjectReference: corev1.ObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: remedyDeploymentName, Namespace: namespace}}}
			mr.Status.Conditions = []gardencorev1beta1.Condition{{Type: resourcesv1alpha1.ResourcesApplied, Status: gardencorev1beta1.ConditionFalse, Reason: resourcesv1alpha1.ConditionApplyFailed, LastUpdateTime: metav1.NewTime(time.Unix(1, 0))}}
			Expect(c.Create(ctx, mr)).To(Succeed())
			acknowledge = func(status gardencorev1beta1.ConditionStatus, reason string) {
				Expect(c.Get(ctx, client.ObjectKeyFromObject(mr), mr)).To(Succeed())
				mr.Status.Conditions[0].Status = status
				mr.Status.Conditions[0].Reason = reason
				mr.Status.Conditions[0].LastUpdateTime = metav1.NewTime(mr.Status.Conditions[0].LastUpdateTime.Add(time.Second))
				Expect(c.Status().Update(ctx, mr)).To(Succeed())
			}
		})

		It("should acknowledge an unrelated apply failure and retain completion across later generations", func() {
			Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
			Expect(c.Get(ctx, client.ObjectKeyFromObject(mr), mr)).To(Succeed())
			Expect(mr.Annotations).To(HaveKey(remedyWithdrawalPending))
			Expect(mr.Annotations).To(HaveKeyWithValue(v1beta1constants.GardenerOperation, v1beta1constants.GardenerOperationReconcile))
			// The old ApplyFailed condition cannot acknowledge a new withdrawal.
			Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
			acknowledge(gardencorev1beta1.ConditionFalse, resourcesv1alpha1.ConditionApplyFailed)
			Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(Succeed())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(mr), mr)).To(Succeed())
			Expect(mr.Status.ObservedGeneration).To(BeNumerically("<", mr.Generation))
			Expect(mr.Status.Resources).To(HaveLen(1))
			Expect(mr.Annotations).To(HaveKeyWithValue(remedyWithdrawalComplete, "true"))
			Expect(mr.Annotations).NotTo(HaveKey(remedyWithdrawalPending))
			mr.Generation++
			Expect(c.Update(ctx, mr)).To(Succeed())
			acknowledge(gardencorev1beta1.ConditionFalse, "CannotReadSecret")
			Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(Succeed())

			// Completion is valid only while current desired manifests remain Remedy-free.
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "reintroduced", Namespace: namespace}, Data: map[string][]byte{"deployment.yaml": []byte(fmt.Sprintf("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: %s\n  namespace: %s\n", remedyDeploymentName, namespace))}}
			Expect(c.Create(ctx, secret)).To(Succeed())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(mr), mr)).To(Succeed())
			mr.Spec.SecretRefs = []corev1.LocalObjectReference{{Name: secret.Name}}
			Expect(c.Update(ctx, mr)).To(Succeed())
			Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
			Expect(c.Get(ctx, client.ObjectKeyFromObject(mr), mr)).To(Succeed())
			Expect(mr.Annotations).NotTo(HaveKey(remedyWithdrawalComplete))
			acknowledge(gardencorev1beta1.ConditionFalse, resourcesv1alpha1.ConditionDecodingFailed)
			Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(Succeed())
		})

		DescribeTable("should not accept pre-cleanup status updates", func(status gardencorev1beta1.ConditionStatus, reason string) {
			Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
			acknowledge(status, reason)
			Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
			acknowledge(gardencorev1beta1.ConditionFalse, resourcesv1alpha1.ConditionApplyFailed)
			Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(Succeed())
		},
			Entry("invalidation retaining the previous failure reason", gardencorev1beta1.ConditionProgressing, resourcesv1alpha1.ConditionApplyFailed),
			Entry("an unreadable manifest", gardencorev1beta1.ConditionFalse, "CannotReadSecret"),
			Entry("an ignored ManagedResource", gardencorev1beta1.ConditionTrue, resourcesv1alpha1.ConditionManagedResourceIgnored),
			Entry("deletion still pending", gardencorev1beta1.ConditionProgressing, resourcesv1alpha1.ConditionDeletionPending),
		)

		It("should rescan new manifests after a completion update conflicts", func() {
			Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
			acknowledge(gardencorev1beta1.ConditionFalse, resourcesv1alpha1.ConditionApplyFailed)
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "concurrent-manifest", Namespace: namespace}, Data: map[string][]byte{"objects.yaml": []byte(fmt.Sprintf("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: %s\n  namespace: %s\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: concurrent-object\n", remedyDeploymentName, namespace))}}
			Expect(c.Create(ctx, secret)).To(Succeed())
			conflicted := false
			a.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Update: func(ctx context.Context, base client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if candidate, ok := obj.(*resourcesv1alpha1.ManagedResource); ok && candidate.Annotations[remedyWithdrawalComplete] == "true" && !conflicted {
						conflicted = true
						current := &resourcesv1alpha1.ManagedResource{}
						Expect(base.Get(ctx, client.ObjectKeyFromObject(candidate), current)).To(Succeed())
						current.Spec.SecretRefs = []corev1.LocalObjectReference{{Name: secret.Name}}
						Expect(base.Update(ctx, current)).To(Succeed())
						return apierrors.NewConflict(schema.GroupResource{Group: resourcesv1alpha1.SchemeGroupVersion.Group, Resource: "managedresources"}, candidate.Name, fmt.Errorf("concurrent chart update"))
					}
					return base.Update(ctx, obj, opts...)
				},
			})
			Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
			Expect(conflicted).To(BeTrue())
			objects, err := managedresources.GetObjects(ctx, c, namespace, mr.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(objects).To(HaveLen(1))
			Expect(objects[0].GetName()).To(Equal("concurrent-object"))
			acknowledge(gardencorev1beta1.ConditionFalse, resourcesv1alpha1.ConditionApplyFailed)
			Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(Succeed())
		})
	})

	It("should propagate seed API failures instead of proceeding to cleanup", func() {
		a.apiReader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return fmt.Errorf("seed unavailable")
			},
		})
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(MatchError("seed unavailable"))
	})
})
