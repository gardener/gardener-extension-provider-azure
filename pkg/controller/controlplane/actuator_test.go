// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"errors"
	"fmt"

	extensionscontroller "github.com/gardener/gardener/extensions/pkg/controller"
	mockcontrolplane "github.com/gardener/gardener/extensions/pkg/controller/controlplane/mock"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	testutils "github.com/gardener/gardener/pkg/utils/test"
	. "github.com/gardener/gardener/pkg/utils/test/matchers"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const unrelatedFinalizer = "example.com/keep"

var _ = Describe("Actuator", func() {
	var (
		ctrl   *gomock.Controller
		ctx    = context.Background()
		logger = log.Log.WithName("test")

		seedClient      client.Client
		shootClient     client.Client
		genericActuator *mockcontrolplane.MockActuator
		act             *actuator
		shootClientUsed bool

		cp      *extensionsv1alpha1.ControlPlane
		cluster *extensionscontroller.Cluster
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())

		seedClient = fakeclient.NewClientBuilder().WithScheme(newRemedyTestScheme()).Build()
		shootClient = fakeclient.NewClientBuilder().Build()
		shootClientUsed = false

		genericActuator = mockcontrolplane.NewMockActuator(ctrl)
		act = NewActuator(testutils.FakeManager{Client: seedClient, APIReader: seedClient}, genericActuator).(*actuator)
		act.newShootClient = func(context.Context, client.Client, string) (client.Client, error) {
			shootClientUsed = true
			return shootClient, nil
		}

		cp = &extensionsv1alpha1.ControlPlane{ObjectMeta: metav1.ObjectMeta{Name: "control-plane", Namespace: namespace}}
		Expect(seedClient.Create(ctx, cp)).To(Succeed())
		cluster = &extensionscontroller.Cluster{Shoot: &gardencorev1beta1.Shoot{}}

		createKubeAPIServer(ctx, seedClient, 1, 1)
		createRemedyLeftovers(ctx, seedClient, shootClient)
	})

	Describe("#Reconcile", func() {
		It("should remove all remedy-controller leftovers and mark the ControlPlane", func() {
			genericActuator.EXPECT().Reconcile(ctx, logger, cp, cluster).Return(false, nil)

			Expect(act.Reconcile(ctx, logger, cp, cluster)).To(BeFalse())

			expectSeedLeftoversRemoved(ctx, seedClient)
			expectShootLeftoversRemoved(ctx, shootClient)
			Expect(seedClient.Get(ctx, client.ObjectKeyFromObject(cp), cp)).To(Succeed())
			Expect(cp.Annotations).To(HaveKeyWithValue(remedyCleanupDoneAnnotation, "true"))
		})

		It("should delete a leftover remedy-controller deployment and requeue before cleaning up", func() {
			deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: remedyControllerName, Namespace: namespace}}
			Expect(seedClient.Create(ctx, deployment)).To(Succeed())
			genericActuator.EXPECT().Reconcile(ctx, logger, cp, cluster).Return(false, nil)

			Expect(act.Reconcile(ctx, logger, cp, cluster)).To(BeTrue())

			Expect(seedClient.Get(ctx, client.ObjectKeyFromObject(deployment), deployment)).To(BeNotFoundError())
			Expect(seedClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "pip"}, newRemedyObject("PublicIPAddress", "", ""))).To(Succeed())
			Expect(shootClientUsed).To(BeFalse())
		})

		It("should only clean up the seed while the shoot API server is not available", func() {
			Expect(seedClient.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: v1beta1constants.DeploymentNameKubeAPIServer, Namespace: namespace}})).To(Succeed())
			createKubeAPIServer(ctx, seedClient, 0, 0)
			genericActuator.EXPECT().Reconcile(ctx, logger, cp, cluster).Return(false, nil)

			Expect(act.Reconcile(ctx, logger, cp, cluster)).To(BeFalse())

			expectSeedLeftoversRemoved(ctx, seedClient)
			Expect(shootClientUsed).To(BeFalse())
			Expect(cp.Annotations).NotTo(HaveKey(remedyCleanupDoneAnnotation))
		})

		It("should not access the shoot again once the ControlPlane is marked", func() {
			metav1.SetMetaDataAnnotation(&cp.ObjectMeta, remedyCleanupDoneAnnotation, "true")
			genericActuator.EXPECT().Reconcile(ctx, logger, cp, cluster).Return(true, nil)

			Expect(act.Reconcile(ctx, logger, cp, cluster)).To(BeTrue())

			Expect(shootClientUsed).To(BeFalse())
		})

		It("should tolerate missing remedy-controller CRDs", func() {
			seedClient = interceptor.NewClient(seedClient.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*unstructured.UnstructuredList); ok {
						return &meta.NoKindMatchError{GroupKind: list.GetObjectKind().GroupVersionKind().GroupKind()}
					}
					return c.List(ctx, list, opts...)
				},
				DeleteAllOf: func(context.Context, client.WithWatch, client.Object, ...client.DeleteAllOfOption) error {
					return &meta.NoKindMatchError{}
				},
			})
			act.client = seedClient
			genericActuator.EXPECT().Reconcile(ctx, logger, cp, cluster).Return(false, nil)

			Expect(act.Reconcile(ctx, logger, cp, cluster)).To(BeFalse())

			expectShootLeftoversRemoved(ctx, shootClient)
		})

		It("should return shoot cleanup errors and not mark the ControlPlane", func() {
			act.newShootClient = func(context.Context, client.Client, string) (client.Client, error) {
				return interceptor.NewClient(shootClient.(client.WithWatch), interceptor.Funcs{
					List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						return errors.New("fake")
					},
				}), nil
			}
			genericActuator.EXPECT().Reconcile(ctx, logger, cp, cluster).Return(false, nil)

			_, err := act.Reconcile(ctx, logger, cp, cluster)
			Expect(err).To(MatchError(ContainSubstring("fake")))

			Expect(seedClient.Get(ctx, client.ObjectKeyFromObject(cp), cp)).To(Succeed())
			Expect(cp.Annotations).NotTo(HaveKey(remedyCleanupDoneAnnotation))
		})

		It("should not clean up if the generic reconciliation fails", func() {
			genericActuator.EXPECT().Reconcile(ctx, logger, cp, cluster).Return(false, errors.New("fake"))

			_, err := act.Reconcile(ctx, logger, cp, cluster)
			Expect(err).To(MatchError("fake"))

			Expect(shootClientUsed).To(BeFalse())
		})
	})

	Describe("#Restore", func() {
		It("should remove all remedy-controller leftovers", func() {
			genericActuator.EXPECT().Restore(ctx, logger, cp, cluster).Return(false, nil)

			Expect(act.Restore(ctx, logger, cp, cluster)).To(BeFalse())

			expectSeedLeftoversRemoved(ctx, seedClient)
			expectShootLeftoversRemoved(ctx, shootClient)
		})
	})

	Describe("#Delete", func() {
		It("should clean up the shoot before and the seed after the generic deletion", func() {
			genericActuator.EXPECT().Delete(ctx, logger, cp, cluster).DoAndReturn(func(context.Context, logr.Logger, *extensionsv1alpha1.ControlPlane, *extensionscontroller.Cluster) error {
				expectShootLeftoversRemoved(ctx, shootClient)
				return nil
			})

			Expect(act.Delete(ctx, logger, cp, cluster)).To(Succeed())

			expectSeedLeftoversRemoved(ctx, seedClient)
		})

		It("should clean up the shoot of a hibernated shoot whose API server was woken up", func() {
			cluster.Shoot.Spec.Hibernation = &gardencorev1beta1.Hibernation{Enabled: ptr.To(true)}
			cluster.Shoot.Status.IsHibernated = true
			genericActuator.EXPECT().Delete(ctx, logger, cp, cluster)

			Expect(act.Delete(ctx, logger, cp, cluster)).To(Succeed())

			expectShootLeftoversRemoved(ctx, shootClient)
		})

		It("should not access the shoot if its API server does not exist", func() {
			Expect(seedClient.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: v1beta1constants.DeploymentNameKubeAPIServer, Namespace: namespace}})).To(Succeed())
			genericActuator.EXPECT().Delete(ctx, logger, cp, cluster)

			Expect(act.Delete(ctx, logger, cp, cluster)).To(Succeed())

			Expect(shootClientUsed).To(BeFalse())
			expectSeedLeftoversRemoved(ctx, seedClient)
		})
	})

	Describe("#ForceDelete", func() {
		It("should clean up the seed without accessing the shoot", func() {
			genericActuator.EXPECT().ForceDelete(ctx, logger, cp, cluster)

			Expect(act.ForceDelete(ctx, logger, cp, cluster)).To(Succeed())

			expectSeedLeftoversRemoved(ctx, seedClient)
			Expect(shootClientUsed).To(BeFalse())
		})

		It("should not wait for a leftover remedy-controller deployment", func() {
			Expect(seedClient.Create(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: remedyControllerName, Namespace: namespace}})).To(Succeed())
			genericActuator.EXPECT().ForceDelete(ctx, logger, cp, cluster)

			Expect(act.ForceDelete(ctx, logger, cp, cluster)).To(Succeed())

			expectSeedLeftoversRemoved(ctx, seedClient)
		})
	})

	Describe("#Migrate", func() {
		It("should clean up the shoot before the generic migration", func() {
			genericActuator.EXPECT().Migrate(ctx, logger, cp, cluster).DoAndReturn(func(context.Context, logr.Logger, *extensionsv1alpha1.ControlPlane, *extensionscontroller.Cluster) error {
				expectShootLeftoversRemoved(ctx, shootClient)
				return nil
			})

			Expect(act.Migrate(ctx, logger, cp, cluster)).To(Succeed())

			expectSeedLeftoversRemoved(ctx, seedClient)
		})
	})
})

func newRemedyTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
	Expect(extensionsv1alpha1.AddToScheme(scheme)).To(Succeed())
	for _, resource := range remedyCustomResources {
		scheme.AddKnownTypeWithName(resource.gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(resource.gvk.GroupVersion().WithKind(resource.gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	metav1.AddToGroupVersion(scheme, schema.GroupVersion{Group: "azure.remedy.gardener.cloud", Version: "v1alpha1"})
	return scheme
}

func newRemedyObject(kind, name, finalizer string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("azure.remedy.gardener.cloud/v1alpha1")
	obj.SetKind(kind)
	obj.SetName(name)
	obj.SetNamespace(namespace)
	if finalizer != "" {
		obj.SetFinalizers([]string{finalizer, unrelatedFinalizer})
	}
	return obj
}

func createKubeAPIServer(ctx context.Context, c client.Client, replicas, available int32) {
	Expect(c.Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: v1beta1constants.DeploymentNameKubeAPIServer, Namespace: namespace},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(replicas)},
		Status:     appsv1.DeploymentStatus{AvailableReplicas: available},
	})).To(Succeed())
}

func createRemedyLeftovers(ctx context.Context, seedClient, shootClient client.Client) {
	for _, obj := range []client.Object{
		newRemedyObject("PublicIPAddress", "pip", "azure.remedy.gardener.cloud/publicipaddress"),
		newRemedyObject("VirtualMachine", "vm", "azure.remedy.gardener.cloud/virtualmachine"),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: remedyShootAccessSecretName, Namespace: namespace}},
	} {
		Expect(seedClient.Create(ctx, obj)).To(Succeed())
	}

	for _, obj := range []client.Object{
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "lb", Namespace: "default", Finalizers: []string{"azure.remedy.gardener.cloud/service", unrelatedFinalizer}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Finalizers: []string{"azure.remedy.gardener.cloud/node", unrelatedFinalizer}}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: remedyShootRBACName}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: remedyShootRBACName}},
	} {
		Expect(shootClient.Create(ctx, obj)).To(Succeed())
	}
}

func expectSeedLeftoversRemoved(ctx context.Context, c client.Client) {
	GinkgoHelper()
	for _, resource := range remedyCustomResources {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(resource.gvk.GroupVersion().WithKind(resource.gvk.Kind + "List"))
		Expect(c.List(ctx, list)).To(Succeed())
		for _, item := range list.Items {
			// The fake client keeps objects with remaining finalizers, so only unrelated finalizers may remain.
			Expect(item.GetFinalizers()).To(ConsistOf(unrelatedFinalizer), fmt.Sprintf("%s %s", resource.gvk.Kind, item.GetName()))
			Expect(item.GetDeletionTimestamp()).NotTo(BeNil())
		}
	}
	Expect(c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: remedyShootAccessSecretName}, &corev1.Secret{})).To(BeNotFoundError())
}

func expectShootLeftoversRemoved(ctx context.Context, c client.Client) {
	GinkgoHelper()
	service := &corev1.Service{}
	Expect(c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "lb"}, service)).To(Succeed())
	Expect(service.Finalizers).To(ConsistOf(unrelatedFinalizer))
	node := &corev1.Node{}
	Expect(c.Get(ctx, client.ObjectKey{Name: "node"}, node)).To(Succeed())
	Expect(node.Finalizers).To(ConsistOf(unrelatedFinalizer))
	Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Name: remedyShootRBACName}, &rbacv1.ClusterRole{}))).To(BeTrue())
	Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKey{Name: remedyShootRBACName}, &rbacv1.ClusterRoleBinding{}))).To(BeTrue())
}
