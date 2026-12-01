// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"

	"github.com/gardener/gardener/extensions/pkg/controller/controlplane/genericactuator"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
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
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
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
			{Type: resourcesv1alpha1.ResourcesApplied, Status: gardencorev1beta1.ConditionTrue},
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

	It("should not require manifests for a ManagedResource already being deleted", func() {
		mr.Finalizers = []string{"resources.gardener.cloud/gardener-resource-manager"}
		Expect(c.Create(ctx, mr)).To(Succeed())
		Expect(c.Delete(ctx, mr)).To(Succeed())
		Expect(a.ensureRemedyControllerStopped(ctx, namespace)).To(Succeed())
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
