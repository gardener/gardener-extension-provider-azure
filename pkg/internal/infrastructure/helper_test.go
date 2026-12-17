// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package infrastructure_test

import (
	"context"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources/v4"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/gardener/gardener-extension-provider-azure/pkg/apis/azure"
	mockazureclient "github.com/gardener/gardener-extension-provider-azure/pkg/azure/client/mock"
	. "github.com/gardener/gardener-extension-provider-azure/pkg/internal/infrastructure"
)

const (
	infraName               = "azure-infra"
	cloudproviderSecretName = "cloudprovider"
)

var (
	azureClientFactory *mockazureclient.MockFactory
	clusterName        string
	ctrl               *gomock.Controller
	ctx                context.Context
	infra              *extensionsv1alpha1.Infrastructure
	infraConfig        *api.InfrastructureConfig
	infraNamespace     string
)

var _ = Describe("IsShootSubnetName", func() {
	const technicalName = "shoot--project--a"

	DescribeTable("matches only complete generated names", func(name *string, expected bool) {
		Expect(IsShootSubnetName(technicalName, name)).To(Equal(expected))
	},
		Entry("single-subnet or migrated layout", ptr.To(technicalName+"-nodes"), true),
		Entry("zonal layout", ptr.To(technicalName+"-nodes-z1"), true),
		Entry("another zone", ptr.To(technicalName+"-nodes-z3"), true),
		Entry("multi-digit zone", ptr.To(technicalName+"-nodes-z10"), true),
		Entry("largest int32 zone", ptr.To(technicalName+"-nodes-z2147483647"), true),
		Entry("nil name", nil, false),
		Entry("empty name", ptr.To(""), false),
		Entry("technical name alone", ptr.To(technicalName), false),
		Entry("unrelated subnet", ptr.To("unrelated-nodes"), false),
		Entry("sibling with a shared prefix", ptr.To(technicalName+"b-nodes"), false),
		Entry("sibling with a hyphenated suffix", ptr.To(technicalName+"-other-nodes"), false),
		Entry("sibling ending in nodes", ptr.To(technicalName+"-nodes-nodes"), false),
		Entry("sibling ending in a zone suffix", ptr.To(technicalName+"-nodes-z1-nodes"), false),
		Entry("zonal sibling ending in a zone suffix", ptr.To(technicalName+"-nodes-z1-nodes-z2"), false),
		Entry("missing zone number", ptr.To(technicalName+"-nodes-z"), false),
		Entry("zero zone", ptr.To(technicalName+"-nodes-z0"), false),
		Entry("negative zone", ptr.To(technicalName+"-nodes-z-1"), false),
		Entry("explicit positive sign", ptr.To(technicalName+"-nodes-z+1"), false),
		Entry("leading zero", ptr.To(technicalName+"-nodes-z01"), false),
		Entry("zone outside int32 range", ptr.To(technicalName+"-nodes-z2147483648"), false),
		Entry("trailing text", ptr.To(technicalName+"-nodes-z1extra"), false),
		Entry("trailing newline", ptr.To(technicalName+"-nodes-z1\n"), false),
	)

	It("rejects an empty technical name", func() {
		Expect(IsShootSubnetName("", ptr.To("-nodes"))).To(BeFalse())
	})
})

var _ = Describe("InfrastructureHelper", func() {
	BeforeEach(func() {
		ctx = context.TODO()
		ctrl = gomock.NewController(GinkgoT())
		azureClientFactory = mockazureclient.NewMockFactory(ctrl)

		clusterName = "shoot-test-az"
		infraNamespace = clusterName

		infraConfig = &api.InfrastructureConfig{}
		infra = &extensionsv1alpha1.Infrastructure{
			ObjectMeta: metav1.ObjectMeta{
				Name:      infraName,
				Namespace: infraNamespace,
			},
			Spec: extensionsv1alpha1.InfrastructureSpec{
				SecretRef: corev1.SecretReference{
					Name:      cloudproviderSecretName,
					Namespace: infraNamespace,
				},
			},
		}
	})

	Describe("#IsShootResourceGroupAvailable", func() {
		var azureGroupClient *mockazureclient.MockResourceGroup

		BeforeEach(func() {
			azureGroupClient = mockazureclient.NewMockResourceGroup(ctrl)
			infraConfig.ResourceGroup = nil
		})

		It("should return true as resource group is not managed", func() {
			infraConfig.ResourceGroup = &api.ResourceGroup{Name: "test"}
			resourceGroupAvailable, err := IsShootResourceGroupAvailable(ctx, azureClientFactory, infra, infraConfig)

			Expect(err).NotTo(HaveOccurred())
			Expect(resourceGroupAvailable).To(BeTrue())
		})

		It("should return true as resource group exists", func() {
			azureClientFactory.EXPECT().Group().Return(azureGroupClient, nil)
			azureGroupClient.EXPECT().Get(ctx, clusterName).Return(&armresources.ResourceGroup{Name: &clusterName}, nil)

			resourceGroupAvailable, err := IsShootResourceGroupAvailable(ctx, azureClientFactory, infra, infraConfig)

			Expect(err).NotTo(HaveOccurred())
			Expect(resourceGroupAvailable).To(BeTrue())
		})

		It("should return false as resource group does not exists", func() {
			azureClientFactory.EXPECT().Group().Return(azureGroupClient, nil)
			azureGroupClient.EXPECT().Get(ctx, clusterName).Return(nil, nil)

			resourceGroupAvailable, err := IsShootResourceGroupAvailable(ctx, azureClientFactory, infra, infraConfig)

			Expect(err).NotTo(HaveOccurred())
			Expect(resourceGroupAvailable).To(BeFalse())
		})
	})
})
