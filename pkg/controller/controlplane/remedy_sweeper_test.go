// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

var _ = Describe("remedyResourceSweeper", func() {
	var (
		ctx     = context.Background()
		c       client.Client
		sweeper *remedyResourceSweeper

		newPublicIPAddress = func(namespace string) *unstructured.Unstructured {
			obj := newRemedyObject("PublicIPAddress", "pip", "azure.remedy.gardener.cloud/publicipaddress")
			obj.SetNamespace(namespace)
			obj.SetFinalizers([]string{"azure.remedy.gardener.cloud/publicipaddress"})
			return obj
		}
		newRemedyPod = func(namespace string) *corev1.Pod {
			return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "remedy", Namespace: namespace, Labels: map[string]string{"app": remedyControllerName}}}
		}
		remainingPublicIPAddresses = func() []string {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(remedyCustomResources[0].gvk.GroupVersion().WithKind("PublicIPAddressList"))
			Expect(c.List(ctx, list)).To(Succeed())
			var namespaces []string
			for _, item := range list.Items {
				namespaces = append(namespaces, item.GetNamespace())
			}
			return namespaces
		}
	)

	BeforeEach(func() {
		c = fakeclient.NewClientBuilder().WithScheme(newRemedyTestScheme()).Build()
		sweeper = &remedyResourceSweeper{log: log.Log.WithName("test"), client: c, apiReader: c}
	})

	It("should remove the resources in all namespaces without a running remedy-controller", func() {
		for _, namespace := range []string{"shoot--failed", "shoot--running", "shoot--terminating"} {
			Expect(c.Create(ctx, newPublicIPAddress(namespace))).To(Succeed())
		}
		Expect(c.Create(ctx, newRemedyPod("shoot--running"))).To(Succeed())
		terminatingPod := newRemedyPod("shoot--terminating")
		terminatingPod.Finalizers = []string{"example.com/keep"}
		Expect(c.Create(ctx, terminatingPod)).To(Succeed())
		Expect(c.Delete(ctx, terminatingPod)).To(Succeed())

		Expect(sweeper.sweep(ctx)).To(BeFalse())
		Expect(remainingPublicIPAddresses()).To(ConsistOf("shoot--running"))

		Expect(c.Delete(ctx, newRemedyPod("shoot--running"))).To(Succeed())
		Expect(sweeper.sweep(ctx)).To(BeTrue())
		Expect(remainingPublicIPAddresses()).To(BeEmpty())
	})

	It("should be done if no resources are left", func() {
		Expect(sweeper.sweep(ctx)).To(BeTrue())
	})

	It("should be done if the CRDs are missing", func() {
		sweeper.apiReader = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return &meta.NoKindMatchError{}
			},
		})

		Expect(sweeper.sweep(ctx)).To(BeTrue())
	})
})
