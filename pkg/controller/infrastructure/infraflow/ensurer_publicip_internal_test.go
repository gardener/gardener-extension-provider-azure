// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package infraflow

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v11"
	"go.uber.org/mock/gomock"
	"k8s.io/utils/ptr"

	"github.com/gardener/gardener-extension-provider-azure/pkg/apis/azure"
	azureclient "github.com/gardener/gardener-extension-provider-azure/pkg/azure/client"
	azureclientmock "github.com/gardener/gardener-extension-provider-azure/pkg/azure/client/mock"
)

func publicIPFlowContext(t *testing.T, factory azureclient.Factory, sku string, refs []azure.PublicIPReference) *FlowContext {
	t.Helper()
	cfg := managedConfig.DeepCopy()
	cfg.Networks.NatGateway = &azure.NatGatewayConfig{Enabled: true, SKU: &sku, IPAddresses: refs}
	fctx := newTestFlowContext(t, cfg)
	fctx.infra.Namespace = "shoot--foo--bar"
	fctx.infra.Spec.Region = "westeurope"
	adapter, err := NewInfrastructureAdapter(fctx.infra, cfg, nil, &azure.CloudProfileConfig{}, fctx.cluster)
	if err != nil {
		t.Fatal(err)
	}
	fctx.adapter = adapter
	fctx.factory = factory
	fctx.inventory = NewSimpleInventory(fctx.whiteboard)
	return fctx
}

func TestEnsurePublicIpsValidatesReferencesBeforeMutations(t *testing.T) {
	for _, tc := range []struct {
		name      string
		targetSKU string
		ip        *armnetwork.PublicIPAddress
		getErr    error
		wantErr   string
	}{
		{
			name:      "Standard IP cannot be used with StandardV2",
			targetSKU: "StandardV2",
			ip:        &armnetwork.PublicIPAddress{SKU: &armnetwork.PublicIPAddressSKU{Name: ptr.To(armnetwork.PublicIPAddressSKUNameStandard)}},
			wantErr:   `requires "StandardV2"`,
		},
		{
			name:      "StandardV2 IP cannot be used with Standard",
			targetSKU: "Standard",
			ip:        &armnetwork.PublicIPAddress{SKU: &armnetwork.PublicIPAddressSKU{Name: ptr.To(armnetwork.PublicIPAddressSKUNameStandardV2)}},
			wantErr:   `requires "Standard"`,
		},
		{
			name:      "missing SKU",
			targetSKU: "StandardV2",
			ip:        &armnetwork.PublicIPAddress{},
			wantErr:   `has SKU ""`,
		},
		{
			name:      "missing SKU name",
			targetSKU: "StandardV2",
			ip:        &armnetwork.PublicIPAddress{SKU: &armnetwork.PublicIPAddressSKU{}},
			wantErr:   `has SKU ""`,
		},
		{
			name:      "missing IP",
			targetSKU: "StandardV2",
			wantErr:   "failed to locate user public IP",
		},
		{
			name:      "failed lookup",
			targetSKU: "StandardV2",
			getErr:    errors.New("access denied"),
			wantErr:   "access denied",
		},
		{
			name:      "missing resource ID",
			targetSKU: "StandardV2",
			ip:        &armnetwork.PublicIPAddress{SKU: &armnetwork.PublicIPAddressSKU{Name: ptr.To(armnetwork.PublicIPAddressSKUNameStandardV2)}},
			wantErr:   "has no resource ID",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			factory := azureclientmock.NewMockFactory(ctrl)
			ipClient := azureclientmock.NewMockPublicIP(ctrl)
			factory.EXPECT().PublicIP().Return(ipClient, nil)
			refs := []azure.PublicIPReference{
				{Name: "valid-ip", ResourceGroup: "external-rg"},
				{Name: "invalid-ip", ResourceGroup: "external-rg"},
			}
			gomock.InOrder(
				ipClient.EXPECT().Get(gomock.Any(), "external-rg", "valid-ip", nil).Return(&armnetwork.PublicIPAddress{
					ID:  ptr.To("valid-ip-id"),
					SKU: &armnetwork.PublicIPAddressSKU{Name: ptr.To(armnetwork.PublicIPAddressSKUName(tc.targetSKU))},
				}, nil),
				ipClient.EXPECT().Get(gomock.Any(), "external-rg", "invalid-ip", nil).Return(tc.ip, tc.getErr),
			)
			fctx := publicIPFlowContext(t, factory, tc.targetSKU, refs)

			// No mutating calls, or even a managed IP listing, may occur on validation failure.
			err := fctx.EnsurePublicIps(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			if tc.getErr != nil && !errors.Is(err, tc.getErr) {
				t.Fatalf("expected original lookup error to be preserved, got %v", err)
			}
		})
	}
}

func TestEnsurePublicIpsAcceptsCompatibleReferences(t *testing.T) {
	for _, sku := range []string{"Standard", "StandardV2"} {
		t.Run(sku, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			factory := azureclientmock.NewMockFactory(ctrl)
			ipClient := azureclientmock.NewMockPublicIP(ctrl)
			factory.EXPECT().PublicIP().Return(ipClient, nil).Times(2)
			fctx := publicIPFlowContext(t, factory, sku, []azure.PublicIPReference{{Name: "user-ip", ResourceGroup: "external-rg"}})
			gomock.InOrder(
				ipClient.EXPECT().Get(gomock.Any(), "external-rg", "user-ip", nil).Return(&armnetwork.PublicIPAddress{
					ID:  ptr.To("user-ip-id"),
					SKU: &armnetwork.PublicIPAddressSKU{Name: ptr.To(armnetwork.PublicIPAddressSKUName(sku))},
				}, nil),
				ipClient.EXPECT().List(gomock.Any(), fctx.adapter.ResourceGroupName()).Return(nil, nil),
			)
			if err := fctx.EnsurePublicIps(context.Background()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEnsurePublicIpsDoesNotPreflightManagedIPs(t *testing.T) {
	ctrl := gomock.NewController(t)
	factory := azureclientmock.NewMockFactory(ctrl)
	ipClient := azureclientmock.NewMockPublicIP(ctrl)
	factory.EXPECT().PublicIP().Return(ipClient, nil).Times(2)
	fctx := publicIPFlowContext(t, factory, "StandardV2", nil)
	ipCfg := fctx.adapter.IpConfigs()[0]
	gomock.InOrder(
		ipClient.EXPECT().List(gomock.Any(), fctx.adapter.ResourceGroupName()).Return(nil, nil),
		ipClient.EXPECT().CreateOrUpdate(gomock.Any(), ipCfg.ResourceGroup, ipCfg.Name, gomock.Any()).
			DoAndReturn(func(_ context.Context, _, _ string, target armnetwork.PublicIPAddress) (*armnetwork.PublicIPAddress, error) {
				if target.SKU == nil || ptr.Deref(target.SKU.Name, "") != armnetwork.PublicIPAddressSKUNameStandardV2 {
					t.Fatalf("expected a managed StandardV2 public IP, got %+v", target.SKU)
				}
				target.ID = ptr.To(GetIdFromTemplate(TemplatePublicIP, "subscription", ipCfg.ResourceGroup, ipCfg.Name))
				return &target, nil
			}),
	)
	if err := fctx.EnsurePublicIps(context.Background()); err != nil {
		t.Fatal(err)
	}
}
