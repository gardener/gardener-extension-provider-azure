// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"time"

	extensionscontroller "github.com/gardener/gardener/extensions/pkg/controller"
	"github.com/gardener/gardener/extensions/pkg/controller/controlplane/genericactuator"
	mockcontrolplane "github.com/gardener/gardener/extensions/pkg/controller/controlplane/mock"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	resourcesv1alpha1 "github.com/gardener/gardener/pkg/apis/resources/v1alpha1"
	reconcilerutils "github.com/gardener/gardener/pkg/controllerutils/reconciler"
	"github.com/gardener/gardener/pkg/utils/managedresources"
	testutils "github.com/gardener/gardener/pkg/utils/test"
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
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/gardener/gardener-extension-provider-azure/pkg/features"
)

var _ = Describe("Actuator", func() {
	var (
		ctrl   *gomock.Controller
		ctx    = context.TODO()
		logger = log.Log.WithName("test")

		c      client.Client
		scheme *runtime.Scheme
		mgr    testutils.FakeManager
		a      *mockcontrolplane.MockActuator
		act    *actuator

		newControlPlane = func() *extensionsv1alpha1.ControlPlane {
			return &extensionsv1alpha1.ControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "control-plane", Namespace: namespace},
				Spec:       extensionsv1alpha1.ControlPlaneSpec{},
			}
		}
		newAPIServer = func() *appsv1.Deployment {
			return &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: v1beta1constants.DeploymentNameKubeAPIServer, Namespace: namespace},
				Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](1)},
				Status:     appsv1.DeploymentStatus{AvailableReplicas: 1},
			}
		}
		cluster  *extensionscontroller.Cluster
		newPubip = func() *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": remedyAPIVersion,
				"kind":       publicIPAddressKind,
				"metadata":   map[string]interface{}{"name": "foo-1.2.3.4", "namespace": namespace},
				"spec":       map[string]interface{}{"ipAddress": "1.2.3.4"},
			}}
		}

		newVirtualMachine = func() *unstructured.Unstructured {
			return &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": remedyAPIVersion,
				"kind":       virtualMachineKind,
				"metadata":   map[string]interface{}{"name": "node-name", "namespace": namespace},
			}}
		}
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		cluster = &extensionscontroller.Cluster{
			Shoot: &gardencorev1beta1.Shoot{
				Spec:   gardencorev1beta1.ShootSpec{Hibernation: &gardencorev1beta1.Hibernation{Enabled: ptr.To(true)}},
				Status: gardencorev1beta1.ShootStatus{IsHibernated: true},
			},
		}

		scheme = runtime.NewScheme()
		Expect(appsv1.AddToScheme(scheme)).To(Succeed())
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(rbacv1.AddToScheme(scheme)).To(Succeed())
		Expect(extensionsv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(resourcesv1alpha1.AddToScheme(scheme)).To(Succeed())

		c = fakeclient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&resourcesv1alpha1.ManagedResource{}).Build()
		mgr = testutils.FakeManager{Client: c, APIReader: c}

		a = mockcontrolplane.NewMockActuator(ctrl)
		act = NewActuator(mgr, a).(*actuator)
	})

	Describe("#Delete", func() {
		It("should return shoot cleanup errors before invoking the composed deletion", func() {
			cluster.Shoot.Spec.Hibernation = nil
			cluster.Shoot.Status.IsHibernated = false
			Expect(c.Create(ctx, newAPIServer())).To(Succeed())

			// No shoot credentials exist, and no composed Delete call is expected.
			Expect(act.Delete(ctx, logger, newControlPlane(), cluster)).To(MatchError(ContainSubstring("not found")))
		})

		DescribeTable("should clean up seed resources and delegate deletion when the API server is absent or terminating", func(terminating bool) {
			cp := newControlPlane()
			t := metav1.Now()
			cp.DeletionTimestamp = &t
			cluster.Shoot.Spec.Hibernation = nil
			cluster.Shoot.Status.IsHibernated = false
			if terminating {
				apiServer := newAPIServer()
				apiServer.Finalizers = []string{"test/hold-deletion"}
				Expect(c.Create(ctx, apiServer)).To(Succeed())
				Expect(c.Delete(ctx, apiServer)).To(Succeed())
			}
			pubip := newPubip()
			pubip.SetFinalizers([]string{publicIpFinalizerString})
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: remedyShootAccessSecretName, Namespace: namespace}}
			Expect(c.Create(ctx, pubip)).To(Succeed())
			Expect(c.Create(ctx, secret)).To(Succeed())

			a.EXPECT().Delete(ctx, logger, cp, cluster).DoAndReturn(func(context.Context, logr.Logger, *extensionsv1alpha1.ControlPlane, *extensionscontroller.Cluster) error {
				Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pubip), pubip))).To(BeTrue())
				Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(secret), secret))).To(BeTrue())
				return nil
			})
			err := act.Delete(ctx, logger, cp, cluster)
			Expect(err).NotTo(HaveOccurred())

			// Both DeleteAllOf calls must have run (store was already empty, remains empty).
			pubipList := newRemedyResourceList(publicIPAddressKind)
			Expect(c.List(ctx, pubipList, client.InNamespace(namespace))).To(Succeed())
			Expect(pubipList.Items).To(BeEmpty())

			vmList := newRemedyResourceList(virtualMachineKind)
			Expect(c.List(ctx, vmList, client.InNamespace(namespace))).To(Succeed())
			Expect(vmList.Items).To(BeEmpty())
		},
			Entry("failed provisioning before API server and credentials exist", false),
			Entry("API server already removed by a previous deletion attempt", true),
		)

		DescribeTable("should requeue deletion while the API server is down without accessing the shoot", func(replicas, available int32) {
			apiServer := newAPIServer()
			apiServer.Spec.Replicas = ptr.To(replicas)
			apiServer.Status.AvailableReplicas = available
			Expect(c.Create(ctx, apiServer)).To(Succeed())
			pubip := newPubip()
			pubip.SetFinalizers([]string{publicIpFinalizerString})
			Expect(c.Create(ctx, pubip)).To(Succeed())
			// No gardener credentials exist. Attempting shoot access would return NotFound.
			Expect(act.Delete(ctx, logger, newControlPlane(), cluster)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pubip), pubip))).To(BeTrue())
		},
			Entry("still scaled down for hibernation", int32(0), int32(0)),
			Entry("starting but not yet available", int32(1), int32(0)),
		)

		It("should preserve API-server lookup errors rather than treat them as an absent API", func() {
			act.apiReader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == v1beta1constants.DeploymentNameKubeAPIServer {
						return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, key.Name, fmt.Errorf("denied"))
					}
					return base.Get(ctx, key, obj, opts...)
				},
			})
			Expect(act.Delete(ctx, logger, newControlPlane(), cluster)).To(MatchError(ContainSubstring("denied")))
		})

		It("should clean up immediately even when the deprecated gate is false", func() {
			featuregatetesting.SetFeatureGateDuringTest(GinkgoT(), features.ExtensionFeatureGate, features.DisableRemedyController, false)
			cp := newControlPlane()
			t := metav1.Now()
			cp.DeletionTimestamp = &t

			pubipWithFinalizers := newPubip()
			pubipWithFinalizers.SetFinalizers([]string{publicIpFinalizerString})
			Expect(c.Create(ctx, pubipWithFinalizers)).To(Succeed())

			vmWithFinalizers := newVirtualMachine()
			vmWithFinalizers.SetFinalizers([]string{virtualMachineFinalizerString})
			Expect(c.Create(ctx, vmWithFinalizers)).To(Succeed())

			a.EXPECT().Delete(ctx, logger, cp, cluster).Return(nil)

			err := act.Delete(ctx, logger, cp, cluster)
			Expect(err).NotTo(HaveOccurred())

			// Finalizers removed and DeleteAllOf called — both objects must be gone.
			pubipList := newRemedyResourceList(publicIPAddressKind)
			Expect(c.List(ctx, pubipList, client.InNamespace(namespace))).To(Succeed())
			Expect(pubipList.Items).To(BeEmpty())

			vmList := newRemedyResourceList(virtualMachineKind)
			Expect(c.List(ctx, vmList, client.InNamespace(namespace))).To(Succeed())
			Expect(vmList.Items).To(BeEmpty())
		})
	})

	Describe("shutdown before cleanup", func() {
		DescribeTable("should let the composed actuator repair an unknown old manifest", func(restore, missing bool) {
			cp := newControlPlane()
			mr := &resourcesv1alpha1.ManagedResource{
				ObjectMeta: metav1.ObjectMeta{Name: genericactuator.ControlPlaneSeedChartResourceName, Namespace: namespace},
				Spec:       resourcesv1alpha1.ManagedResourceSpec{SecretRefs: []corev1.LocalObjectReference{{Name: "broken-manifest"}}},
			}
			Expect(c.Create(ctx, mr)).To(Succeed())
			if !missing {
				Expect(c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "broken-manifest", Namespace: namespace}, Data: map[string][]byte{"objects.yaml": []byte("kind: [invalid")}})).To(Succeed())
			}
			repairChart := func(context.Context, logr.Logger, *extensionsv1alpha1.ControlPlane, *extensionscontroller.Cluster) (bool, error) {
				Expect(c.Get(ctx, client.ObjectKeyFromObject(mr), mr)).To(Succeed())
				Expect(mr.Spec.SecretRefs).To(Equal([]corev1.LocalObjectReference{{Name: "broken-manifest"}}))
				Expect(mr.Annotations).To(HaveKey(remedyWithdrawalPending))
				Expect(mr.Annotations).To(HaveKeyWithValue(v1beta1constants.GardenerOperation, v1beta1constants.GardenerOperationReconcile))
				return false, managedresources.CreateForSeed(ctx, c, namespace, mr.Name, false, map[string][]byte{})
			}
			run := act.Reconcile
			if restore {
				a.EXPECT().Restore(ctx, logger, cp, cluster).DoAndReturn(repairChart)
				run = act.Restore
			} else {
				a.EXPECT().Reconcile(ctx, logger, cp, cluster).DoAndReturn(repairChart)
			}
			_, err := run(ctx, logger, cp, cluster)
			Expect(err).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
			Expect(c.Get(ctx, client.ObjectKeyFromObject(mr), mr)).To(Succeed())
			Expect(mr.Annotations).To(HaveKey(remedyWithdrawalPending))
			mr.Status.Conditions = []gardencorev1beta1.Condition{{Type: resourcesv1alpha1.ResourcesApplied, Status: gardencorev1beta1.ConditionTrue, Reason: resourcesv1alpha1.ConditionApplySucceeded}}
			Expect(c.Status().Update(ctx, mr)).To(Succeed())
			if restore {
				a.EXPECT().Restore(ctx, logger, cp, cluster).Return(false, nil)
			} else {
				a.EXPECT().Reconcile(ctx, logger, cp, cluster).Return(false, nil)
			}
			_, err = run(ctx, logger, cp, cluster)
			Expect(err).NotTo(HaveOccurred())
		},
			Entry("Reconcile with a missing Secret", false, true),
			Entry("Reconcile with malformed YAML", false, false),
			Entry("Restore with a missing Secret", true, true),
			Entry("Restore with malformed YAML", true, false),
		)

		DescribeTable("should preserve pre-composed API access errors", func(forbidSecret bool) {
			mr := &resourcesv1alpha1.ManagedResource{
				ObjectMeta: metav1.ObjectMeta{Name: genericactuator.ControlPlaneSeedChartResourceName, Namespace: namespace},
				Spec:       resourcesv1alpha1.ManagedResourceSpec{SecretRefs: []corev1.LocalObjectReference{{Name: "forbidden-manifest"}}},
			}
			Expect(c.Create(ctx, mr)).To(Succeed())
			act.apiReader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if (!forbidSecret && key.Name == mr.Name) || (forbidSecret && key.Name == "forbidden-manifest") {
						return apierrors.NewForbidden(schema.GroupResource{Resource: "test-resource"}, key.Name, fmt.Errorf("denied"))
					}
					return base.Get(ctx, key, obj, opts...)
				},
			})
			_, err := act.Reconcile(ctx, logger, newControlPlane(), cluster)
			Expect(err).To(MatchError(ContainSubstring("denied")))
		},
			Entry("ManagedResource lookup denied", false),
			Entry("manifest Secret lookup denied", true),
		)

		DescribeTable("should track withdrawal before a composed chart update can erase its history", func(restore bool) {
			cp := newControlPlane()
			manifest := fmt.Sprintf("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: %s\n  namespace: %s\n", remedyDeploymentName, namespace)
			mrName := genericactuator.ControlPlaneSeedChartResourceName
			Expect(managedresources.CreateForSeed(ctx, c, namespace, mrName, false, map[string][]byte{"deployment.yaml": []byte(manifest)})).To(Succeed())
			replaceChart := func(context.Context, logr.Logger, *extensionsv1alpha1.ControlPlane, *extensionscontroller.Cluster) (bool, error) {
				mr := &resourcesv1alpha1.ManagedResource{}
				Expect(c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: mrName}, mr)).To(Succeed())
				Expect(mr.Annotations).To(HaveKey(remedyWithdrawalPending))
				return false, managedresources.CreateForSeed(ctx, c, namespace, mrName, false, map[string][]byte{})
			}
			run := act.Reconcile
			if restore {
				a.EXPECT().Restore(ctx, logger, cp, cluster).DoAndReturn(replaceChart)
				run = act.Restore
			} else {
				a.EXPECT().Reconcile(ctx, logger, cp, cluster).DoAndReturn(replaceChart)
			}
			_, err := run(ctx, logger, cp, cluster)
			Expect(err).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
		},
			Entry("Reconcile", false),
			Entry("Restore", true),
		)

		It("should force-delete when an unrelated seed chart apply fails and no Remedy withdrawal is pending", func() {
			cluster.Shoot.Spec.Hibernation = nil
			cluster.Shoot.Status.IsHibernated = false
			cp := newControlPlane()
			mr := &resourcesv1alpha1.ManagedResource{
				ObjectMeta: metav1.ObjectMeta{Name: genericactuator.ControlPlaneSeedChartResourceName, Namespace: namespace, Generation: 2},
				Status:     resourcesv1alpha1.ManagedResourceStatus{ObservedGeneration: 1, Conditions: []gardencorev1beta1.Condition{{Type: resourcesv1alpha1.ResourcesApplied, Status: gardencorev1beta1.ConditionFalse, Reason: resourcesv1alpha1.ConditionApplyFailed, Message: "CCM update failed"}}},
			}
			pubip := newPubip()
			pubip.SetFinalizers([]string{publicIpFinalizerString})
			Expect(c.Create(ctx, mr)).To(Succeed())
			Expect(c.Create(ctx, pubip)).To(Succeed())
			a.EXPECT().ForceDelete(ctx, logger, cp, cluster).DoAndReturn(func(context.Context, logr.Logger, *extensionsv1alpha1.ControlPlane, *extensionscontroller.Cluster) error {
				Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pubip), pubip))).To(BeTrue())
				return nil
			})
			Expect(act.ForceDelete(ctx, logger, cp, cluster)).To(Succeed())
		})

		DescribeTable("should wait for the Deployment and pods before any finalizer cleanup", func(operation string) {
			cp := newControlPlane()
			deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: remedyDeploymentName, Namespace: namespace}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "remedy-pod", Namespace: namespace, Labels: map[string]string{"app": remedyDeploymentName}, Finalizers: []string{"test/hold-termination"}}}
			pubip := newPubip()
			pubip.SetFinalizers([]string{publicIpFinalizerString})
			for _, obj := range []client.Object{deployment, pod, pubip} {
				Expect(c.Create(ctx, obj)).To(Succeed())
			}
			var run func() error
			switch operation {
			case "Reconcile":
				a.EXPECT().Reconcile(ctx, logger, cp, cluster).Return(false, nil).Times(3)
				run = func() error { _, err := act.Reconcile(ctx, logger, cp, cluster); return err }
			case "Restore":
				a.EXPECT().Restore(ctx, logger, cp, cluster).Return(false, nil).Times(3)
				run = func() error { _, err := act.Restore(ctx, logger, cp, cluster); return err }
			case "Delete":
				run = func() error { return act.Delete(ctx, logger, cp, cluster) }
			case "ForceDelete":
				cluster.Shoot.Spec.Hibernation = nil
				cluster.Shoot.Status.IsHibernated = false
				run = func() error { return act.ForceDelete(ctx, logger, cp, cluster) }
			case "Migrate":
				run = func() error { return act.Migrate(ctx, logger, cp, cluster) }
			}

			Expect(run()).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(deployment), deployment))).To(BeTrue())
			Expect(run()).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
			Expect(c.Get(ctx, client.ObjectKeyFromObject(pubip), pubip)).To(Succeed())
			Expect(pubip.GetFinalizers()).To(ConsistOf(publicIpFinalizerString))
			Expect(c.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed())
			Expect(pod.DeletionTimestamp).NotTo(BeNil())
			pod.Finalizers = nil
			Expect(c.Update(ctx, pod)).To(Succeed())

			assertClean := func(context.Context, logr.Logger, *extensionsv1alpha1.ControlPlane, *extensionscontroller.Cluster) error {
				Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pubip), pubip))).To(BeTrue())
				return nil
			}
			switch operation {
			case "Delete":
				a.EXPECT().Delete(ctx, logger, cp, cluster).DoAndReturn(assertClean)
			case "ForceDelete":
				a.EXPECT().ForceDelete(ctx, logger, cp, cluster).DoAndReturn(assertClean)
			case "Migrate":
				a.EXPECT().Migrate(ctx, logger, cp, cluster).DoAndReturn(assertClean)
			}
			Expect(run()).To(Succeed())
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pubip), pubip))).To(BeTrue())
		},
			Entry("Reconcile", "Reconcile"),
			Entry("Restore", "Restore"),
			Entry("Delete without prior reconciliation", "Delete"),
			Entry("ForceDelete without shoot credentials", "ForceDelete"),
			Entry("Migrate without prior reconciliation", "Migrate"),
		)

		It("should finish seed cleanup even if normal deletion cannot contact the shoot", func() {
			cluster.Shoot.Spec.Hibernation = nil
			cluster.Shoot.Status.IsHibernated = false
			Expect(c.Create(ctx, newAPIServer())).To(Succeed())
			pubip := newPubip()
			pubip.SetFinalizers([]string{publicIpFinalizerString})
			Expect(c.Create(ctx, pubip)).To(Succeed())
			Expect(act.Delete(ctx, logger, newControlPlane(), cluster)).To(MatchError(ContainSubstring("not found")))
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(pubip), pubip))).To(BeTrue())
		})

		It("should run seed cleanup before propagating a composed force-deletion error", func() {
			cluster.Shoot.Spec.Hibernation = nil
			cluster.Shoot.Status.IsHibernated = false
			cp := newControlPlane()
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: remedyShootAccessSecretName, Namespace: namespace}}
			Expect(c.Create(ctx, secret)).To(Succeed())
			a.EXPECT().ForceDelete(ctx, logger, cp, cluster).Return(fmt.Errorf("force deletion failed"))
			Expect(act.ForceDelete(ctx, logger, cp, cluster)).To(MatchError("force deletion failed"))
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(secret), secret))).To(BeTrue())
		})
	})

	Describe("#Restore", func() {
		It("should preserve a composed error without running cleanup", func() {
			restoreErr := fmt.Errorf("restore failed")
			pubip := newPubip()
			pubip.SetFinalizers([]string{publicIpFinalizerString})
			Expect(c.Create(ctx, pubip)).To(Succeed())
			cp := newControlPlane()
			a.EXPECT().Restore(ctx, logger, cp, cluster).Return(true, restoreErr)

			requeue, err := act.Restore(ctx, logger, cp, cluster)
			Expect(requeue).To(BeTrue())
			Expect(err).To(MatchError(restoreErr))
			Expect(c.Get(ctx, client.ObjectKeyFromObject(pubip), pubip)).To(Succeed())
			Expect(pubip.GetFinalizers()).To(ConsistOf(publicIpFinalizerString))
		})

		It("should return cleanup errors and preserve the composed requeue result", func() {
			act.client = fakeclient.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return fmt.Errorf("cleanup failed")
				},
			}).Build()
			cp := newControlPlane()
			a.EXPECT().Restore(ctx, logger, cp, cluster).Return(true, nil)

			requeue, err := act.Restore(ctx, logger, cp, cluster)
			Expect(requeue).To(BeTrue())
			Expect(err).To(MatchError(ContainSubstring("cleanup failed")))
		})
	})

	Describe("legacy resource cleanup", func() {
		DescribeTable("should clean up seed resources even while the shoot is hibernated", func(restore bool, enabled bool) {
			featuregatetesting.SetFeatureGateDuringTest(GinkgoT(), features.ExtensionFeatureGate, features.DisableRemedyController, enabled)
			pubip := newPubip()
			pubip.SetFinalizers([]string{publicIpFinalizerString})
			vm := newVirtualMachine()
			vm.SetFinalizers([]string{virtualMachineFinalizerString})
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: remedyShootAccessSecretName, Namespace: namespace}}
			for _, obj := range []client.Object{pubip, vm, secret} {
				Expect(c.Create(ctx, obj)).To(Succeed())
			}
			cp := newControlPlane()
			reconcile := act.Reconcile
			if restore {
				a.EXPECT().Restore(ctx, logger, cp, cluster).Return(true, nil)
				reconcile = act.Restore
			} else {
				a.EXPECT().Reconcile(ctx, logger, cp, cluster).Return(true, nil)
			}

			requeue, err := reconcile(ctx, logger, cp, cluster)
			Expect(err).NotTo(HaveOccurred())
			Expect(requeue).To(BeTrue())
			for _, obj := range []client.Object{pubip, vm, secret} {
				Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(obj), obj))).To(BeTrue())
			}
		},
			Entry("during reconciliation with the deprecated gate true", false, true),
			Entry("during reconciliation with the deprecated gate false", false, false),
			Entry("during restore with the deprecated gate true", true, true),
			Entry("during restore with the deprecated gate false", true, false),
		)

		DescribeTable("should tolerate removed CRDs", func(apiErr error) {
			act.client = fakeclient.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return apiErr
				},
			}).Build()
			Expect(act.forceDeleteSeedRemedyControllerResources(ctx, logger, namespace)).To(Succeed())
		},
			Entry("no REST mapping", &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "azure.remedy.gardener.cloud", Kind: publicIPAddressKind}}),
			Entry("API endpoint removed", apierrors.NewNotFound(schema.GroupResource{Group: "azure.remedy.gardener.cloud", Resource: "publicipaddresses"}, "")),
		)

		It("should tolerate CRDs disappearing between listing and deletion", func() {
			act.client = fakeclient.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				DeleteAllOf: func(context.Context, client.WithWatch, client.Object, ...client.DeleteAllOfOption) error {
					return apierrors.NewNotFound(schema.GroupResource{Group: "azure.remedy.gardener.cloud", Resource: "publicipaddresses"}, "")
				},
			}).Build()
			Expect(act.forceDeleteSeedRemedyControllerResources(ctx, logger, namespace)).To(Succeed())
		})

		It("should preserve unrelated finalizers and resources in other namespaces", func() {
			pubip := newPubip()
			pubip.SetFinalizers([]string{publicIpFinalizerString, "example.com/other"})
			other := newVirtualMachine()
			other.SetNamespace("other")
			other.SetFinalizers([]string{virtualMachineFinalizerString})
			Expect(c.Create(ctx, pubip)).To(Succeed())
			Expect(c.Create(ctx, other)).To(Succeed())

			Expect(act.forceDeleteSeedRemedyControllerResources(ctx, logger, namespace)).To(Succeed())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(pubip), pubip)).To(Succeed())
			Expect(pubip.GetFinalizers()).To(ConsistOf("example.com/other"))
			Expect(c.Get(ctx, client.ObjectKeyFromObject(other), other)).To(Succeed())
			Expect(other.GetFinalizers()).To(ConsistOf(virtualMachineFinalizerString))
		})

		It("should propagate API errors other than missing CRDs", func() {
			apiErr := apierrors.NewForbidden(schema.GroupResource{Group: "azure.remedy.gardener.cloud", Resource: "publicipaddresses"}, "", fmt.Errorf("denied"))
			act.client = fakeclient.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return apiErr
				},
			}).Build()
			Expect(act.forceDeleteSeedRemedyControllerResources(ctx, logger, namespace)).To(MatchError(ContainSubstring("denied")))
		})

		It("should remove legacy finalizers from Services that are no longer LoadBalancers", func() {
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "former-lb", Namespace: namespace, Finalizers: []string{serviceFinalizerName, "example.com/other"}},
				Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP},
			}
			Expect(c.Create(ctx, service)).To(Succeed())

			Expect(act.forceDeleteRemedyServiceFinalizer(ctx, logger, c)).To(Succeed())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(service), service)).To(Succeed())
			Expect(service.Finalizers).To(ConsistOf("example.com/other"))
		})

		DescribeTable("should tolerate concurrent disappearance but propagate other get errors", func(node bool, missing bool) {
			var (
				obj client.Object = &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{Name: "lb", Namespace: namespace, Finalizers: []string{serviceFinalizerName}},
					Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
				}
				resource = schema.GroupResource{Resource: "services"}
				cleanup  = act.forceDeleteRemedyServiceFinalizer
			)
			if node {
				obj = &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Finalizers: []string{nodeFinalizerName}}}
				resource.Resource = "nodes"
				cleanup = act.forceDeleteRemedyNodeFinalizer
			}
			var apiErr error = apierrors.NewForbidden(resource, obj.GetName(), fmt.Errorf("denied"))
			if missing {
				apiErr = apierrors.NewNotFound(resource, obj.GetName())
			}
			shootClient := fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(obj).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return apiErr
				},
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					Fail("must not patch a stale listed object after Get failed")
					return nil
				},
			}).Build()

			err := cleanup(ctx, logger, shootClient)
			if missing {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(MatchError(ContainSubstring("denied")))
			}
		},
			Entry("Service disappears", false, true),
			Entry("Node disappears", true, true),
			Entry("Service access is forbidden", false, false),
			Entry("Node access is forbidden", true, false),
		)

		DescribeTable("should clean up shoot finalizers without seed CRDs", func(operation string) {
			cluster.Shoot.Spec.Hibernation = nil
			cluster.Shoot.Status.IsHibernated = false
			if operation == "Delete" || operation == "DeleteHibernated" {
				Expect(c.Create(ctx, newAPIServer())).To(Succeed())
			}
			if operation == "DeleteHibernated" {
				cluster.Shoot.Spec.Hibernation = &gardencorev1beta1.Hibernation{Enabled: ptr.To(true)}
				cluster.Shoot.Status.IsHibernated = true
			}
			patches := make(chan string, 2)
			var serviceFinalizersRemoved atomic.Bool
			var roleExists, roleBindingExists atomic.Bool
			var failRoleDeletion atomic.Bool
			roleExists.Store(true)
			roleBindingExists.Store(true)
			service := &corev1.Service{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
				ObjectMeta: metav1.ObjectMeta{Name: "lb", Namespace: "default", ResourceVersion: "1", Finalizers: []string{serviceFinalizerName, "example.com/other"}},
				Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
			}
			node := &corev1.Node{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Node"},
				ObjectMeta: metav1.ObjectMeta{Name: "node", ResourceVersion: "1", Finalizers: []string{nodeFinalizerName, "example.com/other"}},
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer GinkgoRecover()
				w.Header().Set("Content-Type", "application/json")
				var response interface{}
				switch r.URL.Path {
				case "/api":
					response = &metav1.APIVersions{Versions: []string{"v1"}}
				case "/apis":
					response = &metav1.APIGroupList{Groups: []metav1.APIGroup{{Name: "rbac.authorization.k8s.io", Versions: []metav1.GroupVersionForDiscovery{{GroupVersion: "rbac.authorization.k8s.io/v1", Version: "v1"}}, PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "rbac.authorization.k8s.io/v1", Version: "v1"}}}}
				case "/apis/rbac.authorization.k8s.io/v1":
					response = &metav1.APIResourceList{GroupVersion: "rbac.authorization.k8s.io/v1", APIResources: []metav1.APIResource{{Name: "clusterroles", Kind: "ClusterRole"}, {Name: "clusterrolebindings", Kind: "ClusterRoleBinding"}}}
				case "/apis/rbac.authorization.k8s.io/v1/clusterroles/" + remedyShootRBACName, "/apis/rbac.authorization.k8s.io/v1/clusterrolebindings/" + remedyShootRBACName:
					Expect(r.Method).To(Equal(http.MethodDelete))
					if r.URL.Path == "/apis/rbac.authorization.k8s.io/v1/clusterroles/"+remedyShootRBACName {
						if failRoleDeletion.Swap(false) {
							w.WriteHeader(http.StatusInternalServerError)
							Expect(json.NewEncoder(w).Encode(&metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Failure", Reason: metav1.StatusReasonInternalError, Code: http.StatusInternalServerError, Message: "temporary RBAC deletion failure"})).To(Succeed())
							return
						}
						roleExists.Store(false)
					} else {
						roleBindingExists.Store(false)
					}
					response = &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: "Success"}
				case "/api/v1":
					response = &metav1.APIResourceList{GroupVersion: "v1", APIResources: []metav1.APIResource{
						{Name: "services", Kind: "Service", Namespaced: true},
						{Name: "nodes", Kind: "Node"},
					}}
				case "/api/v1/services":
					response = &corev1.ServiceList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceList"}, Items: []corev1.Service{*service}}
				case "/api/v1/nodes":
					response = &corev1.NodeList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NodeList"}, Items: []corev1.Node{*node}}
				case "/api/v1/namespaces/default/services/lb":
					response = service
				case "/api/v1/nodes/node":
					response = node
				default:
					http.NotFound(w, r)
					return
				}
				if r.Method == http.MethodPatch {
					var patch map[string]interface{}
					Expect(json.NewDecoder(r.Body).Decode(&patch)).To(Succeed())
					Expect(patch["metadata"]).To(HaveKeyWithValue("finalizers", []interface{}{"example.com/other"}))
					if r.URL.Path == "/api/v1/namespaces/default/services/lb" {
						serviceFinalizersRemoved.Store(true)
						service.Finalizers = []string{"example.com/other"}
					} else {
						node.Finalizers = []string{"example.com/other"}
					}
					patches <- r.URL.Path
				}
				Expect(json.NewEncoder(w).Encode(response)).To(Succeed())
			}))
			DeferCleanup(server.Close)
			kubeconfig := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: shoot\n  cluster:\n    server: %s\ncontexts:\n- name: shoot\n  context:\n    cluster: shoot\ncurrent-context: shoot\n", server.URL)
			Expect(c.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "gardener", Namespace: namespace},
				Data:       map[string][]byte{"kubeconfig": []byte(kubeconfig)},
			})).To(Succeed())
			act.client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "azure.remedy.gardener.cloud", Kind: publicIPAddressKind}}
				},
			})
			cp := newControlPlane()
			switch operation {
			case "Reconcile":
				a.EXPECT().Reconcile(ctx, logger, cp, cluster).Return(false, nil)
				_, err := act.Reconcile(ctx, logger, cp, cluster)
				Expect(err).NotTo(HaveOccurred())
			case "Delete", "DeleteHibernated":
				mr := &resourcesv1alpha1.ManagedResource{ObjectMeta: metav1.ObjectMeta{
					Name: genericactuator.ControlPlaneShootChartResourceName, Namespace: namespace,
					Finalizers: []string{"resources.gardener.cloud/gardener-resource-manager"},
				}}
				Expect(c.Create(ctx, mr)).To(Succeed())
				// Model resource-manager withholding its finalizer while a managed Service still has
				// a Remedy finalizer, and exercise the same deletion wait as the generic actuator.
				seedClient := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if err := base.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						if _, ok := obj.(*resourcesv1alpha1.ManagedResource); ok && obj.GetDeletionTimestamp() != nil && serviceFinalizersRemoved.Load() {
							obj.SetFinalizers(nil)
							if err := base.Update(ctx, obj); err != nil {
								return err
							}
							return base.Get(ctx, key, obj, opts...)
						}
						return nil
					},
				})
				deleteCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				a.EXPECT().Delete(deleteCtx, logger, cp, cluster).DoAndReturn(func(ctx context.Context, _ logr.Logger, cp *extensionsv1alpha1.ControlPlane, _ *extensionscontroller.Cluster) error {
					if err := managedresources.Delete(ctx, seedClient, cp.Namespace, mr.Name, false); err != nil {
						return err
					}
					return managedresources.WaitUntilDeleted(ctx, seedClient, cp.Namespace, mr.Name)
				})
				Expect(act.Delete(deleteCtx, logger, cp, cluster)).To(Succeed())
				Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(mr), mr))).To(BeTrue())
			case "Migrate":
				mrName := genericactuator.ControlPlaneShootChartResourceName
				manifest := fmt.Sprintf("apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: %s\n---\napiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRoleBinding\nmetadata:\n  name: %s\n", remedyShootRBACName, remedyShootRBACName)
				Expect(managedresources.CreateForShoot(ctx, c, namespace, mrName, "provider-azure", false, map[string][]byte{"rbac.yaml": []byte(manifest)})).To(Succeed())
				a.EXPECT().Migrate(ctx, logger, cp, cluster).DoAndReturn(func(ctx context.Context, _ logr.Logger, cp *extensionsv1alpha1.ControlPlane, _ *extensionscontroller.Cluster) error {
					Expect(roleExists.Load()).To(BeFalse())
					Expect(roleBindingExists.Load()).To(BeFalse())
					// The authoritative manifest can no longer recreate RBAC when KeepObjects is set.
					objects, err := managedresources.GetObjects(ctx, c, cp.Namespace, mrName)
					Expect(err).NotTo(HaveOccurred())
					Expect(objects).To(BeEmpty())
					Expect(managedresources.SetKeepObjects(ctx, c, cp.Namespace, mrName, true)).To(Succeed())
					Expect(managedresources.Delete(ctx, c, cp.Namespace, mrName, false)).To(Succeed())
					Expect(managedresources.WaitUntilDeleted(ctx, c, cp.Namespace, mrName)).To(Succeed())
					// Cleanup is complete before source credentials disappear.
					return c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "gardener", Namespace: cp.Namespace}})
				})
				Expect(act.Migrate(ctx, logger, cp, cluster)).To(BeAssignableToTypeOf(&reconcilerutils.RequeueAfterError{}))
				// An in-flight reconciliation of the old manifest can still recreate RBAC until
				// resource-manager acknowledges withdrawal. A cleanup error must not start teardown.
				roleExists.Store(true)
				roleBindingExists.Store(true)
				failRoleDeletion.Store(true)
				Expect(act.Migrate(ctx, logger, cp, cluster)).To(MatchError(ContainSubstring("temporary RBAC deletion failure")))
				Expect(c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "gardener"}, &corev1.Secret{})).To(Succeed())
				mr := &resourcesv1alpha1.ManagedResource{}
				Expect(c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: mrName}, mr)).To(Succeed())
				mr.Status.ObservedGeneration = mr.Generation
				mr.Status.Conditions = []gardencorev1beta1.Condition{{Type: resourcesv1alpha1.ResourcesApplied, Status: gardencorev1beta1.ConditionTrue, Reason: resourcesv1alpha1.ConditionApplySucceeded}}
				Expect(c.Status().Update(ctx, mr)).To(Succeed())
				Expect(act.Migrate(ctx, logger, cp, cluster)).To(Succeed())
			case "Restore":
				a.EXPECT().Restore(ctx, logger, cp, cluster).Return(true, nil)
				requeue, err := act.Restore(ctx, logger, cp, cluster)
				Expect(err).NotTo(HaveOccurred())
				Expect(requeue).To(BeTrue())
			}
			Expect(patches).To(HaveLen(2))
			Expect(roleExists.Load()).To(BeFalse())
			Expect(roleBindingExists.Load()).To(BeFalse())
			Expect(patches).To(Receive(Equal("/api/v1/namespaces/default/services/lb")))
			Expect(patches).To(Receive(Equal("/api/v1/nodes/node")))
		},
			Entry("during reconciliation", "Reconcile"),
			Entry("before waiting for shoot ManagedResource deletion", "Delete"),
			Entry("during deletion after the API wakes but hibernation flags remain set", "DeleteHibernated"),
			Entry("during migration", "Migrate"),
			Entry("during restore", "Restore"),
		)
	})

	Describe("#Migrate", func() {
		It("should remove finalizers from remedy controller resources and then delete them", func() {
			cp := newControlPlane()
			a.EXPECT().Migrate(ctx, logger, cp, cluster).Return(nil)

			pubipWithFinalizers := newPubip()
			pubipWithFinalizers.SetFinalizers([]string{publicIpFinalizerString})
			Expect(c.Create(ctx, pubipWithFinalizers)).To(Succeed())

			vmWithFinalizers := newVirtualMachine()
			vmWithFinalizers.SetFinalizers([]string{virtualMachineFinalizerString})
			Expect(c.Create(ctx, vmWithFinalizers)).To(Succeed())

			err := act.Migrate(ctx, logger, cp, cluster)
			Expect(err).NotTo(HaveOccurred())

			// Finalizers removed and DeleteAllOf called — both objects must be gone.
			pubipList := newRemedyResourceList(publicIPAddressKind)
			Expect(c.List(ctx, pubipList, client.InNamespace(namespace))).To(Succeed())
			Expect(pubipList.Items).To(BeEmpty())

			vmList := newRemedyResourceList(virtualMachineKind)
			Expect(c.List(ctx, vmList, client.InNamespace(namespace))).To(Succeed())
			Expect(vmList.Items).To(BeEmpty())
		})
	})
})
