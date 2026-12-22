// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package infraflow

import (
	"context"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v12"
	extensionscontroller "github.com/gardener/gardener/extensions/pkg/controller"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/gardener/gardener-extension-provider-azure/pkg/apis/azure"
	azureclient "github.com/gardener/gardener-extension-provider-azure/pkg/azure/client"
	azureclientmock "github.com/gardener/gardener-extension-provider-azure/pkg/azure/client/mock"
	"github.com/gardener/gardener-extension-provider-azure/pkg/controller/infrastructure/infraflow/shared"
)

var _ = Describe("ensureNatGateways", func() {
	const (
		technicalName = "shoot--project--nat"
		subscription  = "aaaaaaaa-1111-2222-3333-444444444444"
		natName       = technicalName + "-nat-gateway"
	)

	var (
		ctx       context.Context
		ctrl      *gomock.Controller
		factory   *azureclientmock.MockFactory
		natClient *azureclientmock.MockNatGateway
		ipClient  *azureclientmock.MockPublicIP
	)

	BeforeEach(func() {
		ctx = context.Background()
		ctrl = gomock.NewController(GinkgoT())
		factory = azureclientmock.NewMockFactory(ctrl)
		natClient = azureclientmock.NewMockNatGateway(ctrl)
		ipClient = azureclientmock.NewMockPublicIP(ctrl)
		factory.EXPECT().NatGateway().Return(natClient, nil)
		factory.EXPECT().PublicIP().Return(ipClient, nil)
	})

	newFlowContext := func(ipAddresses []azure.PublicIPReference) *FlowContext {
		cfg := &azure.InfrastructureConfig{
			Networks: azure.NetworkConfig{
				Workers: ptr.To("10.250.0.0/24"),
				NatGateway: &azure.NatGatewayConfig{
					Enabled:     true,
					Zone:        ptr.To[int32](1),
					IPAddresses: ipAddresses,
				},
			},
			Zoned: true,
		}
		infra := &extensionsv1alpha1.Infrastructure{
			ObjectMeta: metav1.ObjectMeta{Namespace: technicalName},
			Spec:       extensionsv1alpha1.InfrastructureSpec{Region: "westeurope"},
		}
		cluster := &extensionscontroller.Cluster{Shoot: &gardencorev1beta1.Shoot{}}
		adapter, err := NewInfrastructureAdapter(infra, cfg, nil, nil, cluster)
		Expect(err).NotTo(HaveOccurred())

		wb := shared.NewWhiteboard()
		return &FlowContext{
			factory:    factory,
			auth:       &azureclient.ClientAuth{SubscriptionID: subscription},
			adapter:    adapter,
			whiteboard: wb,
			inventory:  NewSimpleInventory(wb),
		}
	}

	DescribeTable("should report the NAT gateway's public IPs as egress CIDRs",
		func(ipAddresses []azure.PublicIPReference, ipGroup, ipName, ipAddress string) {
			fctx := newFlowContext(ipAddresses)
			ipID := GetIdFromTemplate(TemplatePublicIP, subscription, ipGroup, ipName)

			natClient.EXPECT().List(gomock.Any(), technicalName).Return(nil, nil)
			natClient.EXPECT().CreateOrUpdate(gomock.Any(), technicalName, natName, gomock.Any()).
				DoAndReturn(func(_ context.Context, _, name string, nat armnetwork.NatGateway) (*armnetwork.NatGateway, error) {
					Expect(nat.Properties.PublicIPAddresses).To(HaveLen(1))
					Expect(*nat.Properties.PublicIPAddresses[0].ID).To(Equal(ipID))
					nat.ID = ptr.To(GetIdFromTemplate(TemplateNatGateway, subscription, technicalName, name))
					return &nat, nil
				})
			// The public IP must be looked up in the resource group it lives in, which is not necessarily the shoot's.
			ipClient.EXPECT().Get(gomock.Any(), ipGroup, ipName, nil).Return(&armnetwork.PublicIPAddress{
				ID:         ptr.To(ipID),
				Properties: &armnetwork.PublicIPAddressPropertiesFormat{IPAddress: ptr.To(ipAddress)},
			}, nil)

			Expect(fctx.ensureNatGateways(ctx)).To(Succeed())
			Expect(fctx.GetEgressIpCidrs()).To(ConsistOf(ipAddress + "/32"))
		},
		Entry("managed public IP in the shoot's resource group",
			nil, technicalName, natName+"-ip", "20.1.2.3"),
		Entry("user-provided public IP in a foreign resource group",
			[]azure.PublicIPReference{{Name: "user-ip", ResourceGroup: "user-ip-rg", Zone: ptr.To[int32](1)}},
			"user-ip-rg", "user-ip", "20.4.5.6"),
	)
})
