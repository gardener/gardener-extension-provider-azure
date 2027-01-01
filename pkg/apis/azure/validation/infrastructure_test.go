// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package validation_test

import (
	"github.com/gardener/gardener/pkg/apis/core"
	"github.com/gardener/gardener/pkg/apis/core/v1beta1"
	. "github.com/gardener/gardener/pkg/utils/test/matchers"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"

	apisazure "github.com/gardener/gardener-extension-provider-azure/pkg/apis/azure"
	. "github.com/gardener/gardener-extension-provider-azure/pkg/apis/azure/validation"
	"github.com/gardener/gardener-extension-provider-azure/pkg/azure"
)

var _ = Describe("InfrastructureConfig validation", func() {
	var (
		infrastructureConfig *apisazure.InfrastructureConfig
		nodes                string
		resourceGroup        = "shoot--test--foo"

		pods        = "100.96.0.0/11"
		services    = "100.64.0.0/13"
		vnetCIDR    = "10.0.0.0/8"
		invalidCIDR = "invalid-cidr"
		shoot       = core.Shoot{}
		networking  = core.Networking{}

		workers      = "10.250.3.0/24"
		providerPath *field.Path

		ddosProtectionPlanID string
	)

	BeforeEach(func() {
		nodes = "10.250.0.0/16"
		networking = core.Networking{
			Pods:     &pods,
			Services: &services,
			Nodes:    &nodes,
		}
		shoot.Spec.Networking = &networking
		infrastructureConfig = &apisazure.InfrastructureConfig{
			Networks: apisazure.NetworkConfig{
				Workers: &workers,
				VNet: apisazure.VNet{
					CIDR: &vnetCIDR,
				},
			},
		}
		ddosProtectionPlanID = "/subscriptions/11111111-2222-3333-4444-555555555555/resourceGroups/test/providers/Microsoft.Network/ddosProtectionPlans/test-ddos-protection-plan"
	})

	Describe("#ValidateInfrastructureConfig", func() {
		Describe("ValidateInput", func() {
			It("should allow the disable-default-outbound-access annotation in managed-subnet mode", func() {
				shootWithAnnotation := *shoot.DeepCopy()
				shootWithAnnotation.Annotations = map[string]string{
					azure.DisableDefaultOutboundAccessAnnotation: "true",
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shootWithAnnotation, providerPath)
				Expect(errorList).To(BeEmpty())
			})

			It("should forbid specifying an invalid resource group name", func() {
				infrastructureConfig.ResourceGroup = &apisazure.ResourceGroup{
					Name: "invalid-resource-group-name[[]]",
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras,
					Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("resourceGroup.name"),
						"Detail": ContainSubstring("does not match expected regex"),
					},
				))))
			})
			It("should forbid specifying an invalid vnet input", func() {
				infrastructureConfig.Networks.VNet = apisazure.VNet{
					Name:          ptr.To("invalid-vnet-name[[]]"),
					ResourceGroup: ptr.To("invalid-resource-group-name[[]]"),
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).To(ConsistOf(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.vnet.resourceGroup"),
					"Detail": ContainSubstring("does not match expected regex"),
				})), PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.vnet.name"),
					"Detail": ContainSubstring("does not match expected regex"),
				}))))
			})
			It("should forbid specifying a vnet with less characters", func() {
				infrastructureConfig.Networks.VNet = apisazure.VNet{
					Name:          ptr.To("v"),
					ResourceGroup: ptr.To("resource-group"),
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).To(ConsistOf(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.vnet.name"),
					"Detail": ContainSubstring("does not match expected regex"),
				})), PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.vnet.name"),
					"Detail": ContainSubstring("must not be fewer"),
				}))))
			})
			It("should forbid specifying an invalid vnet ddosProtectionPlan", func() {
				infrastructureConfig.Networks.VNet.DDosProtectionPlanID = ptr.To("invalid-ddos")
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).To(ConsistOfFields(
					Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("networks.vnet.ddosProtectionPlanID"),
						"Detail": ContainSubstring("invalid resource ID"),
					}))
			})
			It("should forbid specifying an invalid managed identity", func() {
				infrastructureConfig.Identity = &apisazure.IdentityConfig{
					Name:          "invalid-name{{}}",
					ResourceGroup: "invalid resource group name",
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("identity.resourceGroup"),
					"Detail": ContainSubstring("does not match expected regex"),
				}, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("identity.name"),
					"Detail": ContainSubstring("does not match expected regex"),
				}))
			})
			It("should forbid specifying invalid service endpoints", func() {
				infrastructureConfig.Networks.ServiceEndpoints = []string{
					"foo",
					"Microsoft.Storage",
					"GCP.Storage",
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).To(ConsistOf(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.serviceEndpoints[0]"),
					"Detail": ContainSubstring("does not match expected regex"),
				})), PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.serviceEndpoints[0]"),
					"Detail": ContainSubstring("must not be fewer"),
				})), PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.serviceEndpoints[2]"),
					"Detail": ContainSubstring("does not match expected regex"),
				}))))
			})
		})

		It("should forbid specifying a resource group configuration", func() {
			infrastructureConfig.ResourceGroup = &apisazure.ResourceGroup{
				Name: resourceGroup,
			}

			errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
			Expect(errorList).To(ConsistOfFields(
				Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("resourceGroup"),
					"Detail": ContainSubstring("specifying an existing resource group is not supported yet"),
				}))
		})

		Context("vnet", func() {
			It("should forbid specifying a vnet name without resource group", func() {
				vnetName := "existing-vnet"
				infrastructureConfig.Networks.VNet = apisazure.VNet{
					Name: &vnetName,
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(ConsistOfFields(
					Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("networks.vnet"),
						"Detail": Equal("vnet name and resource group need to be specified together"),
					}))
			})

			It("should forbid specifying a vnet resource group without name", func() {
				vnetGroup := "existing-vnet-rg"
				infrastructureConfig.Networks.VNet = apisazure.VNet{
					ResourceGroup: &vnetGroup,
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).To(ConsistOfFields(
					Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("networks.vnet"),
						"Detail": Equal("vnet name and resource group need to be specified together"),
					}))
			})

			It("should forbid specifying a vnet resource group with empty name or resource group", func() {
				infrastructureConfig.Networks.VNet = apisazure.VNet{
					Name:          ptr.To(""),
					ResourceGroup: ptr.To(""),
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(ContainElements(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeRequired),
					"Field":  Equal("networks.vnet.name"),
					"Detail": Equal("the vnet name must not be empty if specifying an existing vnet"),
				})), PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeRequired),
					"Field":  Equal("networks.vnet.resourceGroup"),
					"Detail": Equal("the vnet resource group must not be empty if specifying an existing vnet"),
				}))))
			})

			It("should forbid specifying existing vnet plus a vnet cidr", func() {
				name := "existing-vnet"
				vnetGroup := "existing-vnet-rg"
				infrastructureConfig.Networks.VNet = apisazure.VNet{
					Name:          &name,
					ResourceGroup: &vnetGroup,
					CIDR:          &vnetCIDR,
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(ConsistOfFields(
					Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("networks.vnet.cidr"),
						"Detail": Equal("specifying a cidr for an existing vnet is not possible"),
					}))
			})

			It("should forbid specifying existing vnet in same resource group", func() {
				name := "existing-vnet"
				infrastructureConfig.Networks.VNet = apisazure.VNet{
					Name:          &name,
					ResourceGroup: &resourceGroup,
				}
				infrastructureConfig.ResourceGroup = &apisazure.ResourceGroup{
					Name: resourceGroup,
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(ConsistOfFields(
					Fields{
						"Type":  Equal(field.ErrorTypeInvalid),
						"Field": Equal("resourceGroup"),
					},
					Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("networks.vnet.resourceGroup"),
						"Detail": Equal("the vnet resource group must not be the same as the cluster resource group"),
					}))
			})

			It("should pass if no vnet cidr is specified and default is applied", func() {
				networking.Nodes = ptr.To("10.250.3.0/24")
				infrastructureConfig.ResourceGroup = nil
				infrastructureConfig.Networks = apisazure.NetworkConfig{
					Workers: &workers,
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).To(BeEmpty())
			})

			It("should allow to provide a ddos protection plan for a managed vnet", func() {
				networking.Nodes = ptr.To("10.250.3.0/24")
				infrastructureConfig.ResourceGroup = nil
				infrastructureConfig.Networks.VNet.DDosProtectionPlanID = &ddosProtectionPlanID
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).To(BeEmpty())
			})

			It("should forbid providing an ddos protection plan to an existing vnet", func() {
				name := "existing-vnet"
				infrastructureConfig.Networks.VNet = apisazure.VNet{
					Name:                 &name,
					ResourceGroup:        &resourceGroup,
					DDosProtectionPlanID: &ddosProtectionPlanID,
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(ConsistOfFields(
					Fields{
						"Type":  Equal(field.ErrorTypeForbidden),
						"Field": Equal("networks.vnet.ddosProtectionPlanID"),
					}))
			})
		})

		Context("CIDR", func() {
			It("should forbid invalid VNet CIDRs", func() {
				infrastructureConfig.Networks.VNet.CIDR = &invalidCIDR

				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.vnet.cidr"),
					"Detail": Equal("invalid CIDR address: invalid-cidr"),
				}))
			})

			It("should forbid invalid workers CIDR", func() {
				infrastructureConfig.Networks.Workers = &invalidCIDR

				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.workers"),
					"Detail": Equal("invalid CIDR address: invalid-cidr"),
				}))
			})

			It("should forbid empty workers CIDR", func() {
				emptyStr := ""
				infrastructureConfig.Networks.Workers = &emptyStr

				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(ConsistOfFields(
					Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("networks.workers"),
						"Detail": Equal("invalid CIDR address: "),
					}))
			})

			It("should forbid nil workers CIDR", func() {
				infrastructureConfig.Networks.Workers = nil

				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(ConsistOfFields(
					Fields{
						"Type":   Equal(field.ErrorTypeForbidden),
						"Field":  Equal("networks.workers"),
						"Detail": Equal("either workers or zones must be specified"),
					}))
			})

			It("should forbid workers which are not in VNet and Nodes CIDR", func() {
				notOverlappingCIDR := "1.1.1.1/32"
				infrastructureConfig.Networks.Workers = &notOverlappingCIDR

				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.workers"),
					"Detail": Equal(`must be a subset of "networking.nodes" ("10.250.0.0/16")`),
				}, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.workers"),
					"Detail": Equal(`must be a subset of "networks.vnet.cidr" ("10.0.0.0/8")`),
				}))
			})

			It("should forbid Pod CIDR to overlap with VNet CIDR", func() {
				networking.Pods = ptr.To("10.0.0.1/32")

				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Detail": Equal(`must not overlap with "networks.vnet.cidr" ("10.0.0.0/8")`),
				}))
			})

			It("should forbid Services CIDR to overlap with VNet CIDR", func() {
				networking.Services = ptr.To("10.0.0.1/32")

				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Detail": Equal(`must not overlap with "networks.vnet.cidr" ("10.0.0.0/8")`),
				}))
			})

			It("should forbid non canonical CIDRs", func() {
				vpcCIDR := "10.0.0.3/8"
				networking.Nodes = ptr.To("10.250.0.3/16")
				networking.Pods = ptr.To("100.96.0.4/11")
				networking.Services = ptr.To("100.64.0.5/13")
				workers := "10.250.3.8/24"

				infrastructureConfig.Networks.Workers = &workers
				infrastructureConfig.Networks.VNet = apisazure.VNet{CIDR: &vpcCIDR}

				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).To(HaveLen(2))
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.vnet.cidr"),
					"Detail": Equal("must be valid canonical CIDR"),
				}, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.workers"),
					"Detail": Equal("must be valid canonical CIDR"),
				}))
			})
		})

		Context("Identity", func() {
			It("should return no errors for using an identity", func() {
				infrastructureConfig.Identity = &apisazure.IdentityConfig{
					Name:          "test-identiy",
					ResourceGroup: "identity-resource-group",
				}
				Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
			})

			It("should return errors because no name or resource group is given", func() {
				infrastructureConfig.Identity = &apisazure.IdentityConfig{
					Name: "test-identity",
				}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":  Equal(field.ErrorTypeRequired),
					"Field": Equal("identity.resourceGroup"),
				}))
			})
		})

		Context("NatGateway", func() {
			BeforeEach(func() {
				infrastructureConfig.Zoned = true
				infrastructureConfig.Networks.NatGateway = &apisazure.NatGatewayConfig{Enabled: true}
			})

			It("should pass as there is no NatGateway config is provided", func() {
				infrastructureConfig.Networks.NatGateway = nil
				Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
			})

			It("should pass as the NatGateway is disabled", func() {
				infrastructureConfig.Networks.NatGateway.Enabled = false
				Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
			})

			It("should fail as NatGatway is disabled but additional config for the NatGateway is supplied", func() {
				infrastructureConfig.Networks.NatGateway.Enabled = false
				infrastructureConfig.Networks.NatGateway.Zone = ptr.To[int32](2)

				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.natGateway"),
					"Detail": Equal("NatGateway is disabled but additional NatGateway config is passed"),
				}))
			})

			It("should pass as the NatGateway has a zone", func() {
				infrastructureConfig.Networks.NatGateway.Zone = ptr.To[int32](2)
				Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
			})

			Context("User provided public IP", func() {
				BeforeEach(func() {
					infrastructureConfig.Networks.NatGateway.Zone = ptr.To[int32](1)
					infrastructureConfig.Networks.NatGateway.IPAddresses = []apisazure.PublicIPReference{{
						Name:          "public-ip-name",
						ResourceGroup: "public-ip-resource-group",
						Zone:          ptr.To[int32](1),
					}}
				})

				It("should fail as NatGateway has no zone but an external public ip", func() {
					infrastructureConfig.Networks.NatGateway.Zone = nil
					errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
					Expect(errorList).To(ConsistOfFields(Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("networks.natGateway.zone"),
						"Detail": Equal("Public IPs can only be selected for zonal NatGateways"),
					}))
				})

				It("should fail as resource is in a different zone as the NatGateway", func() {
					infrastructureConfig.Networks.NatGateway.IPAddresses[0].Zone = ptr.To[int32](2)
					errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
					Expect(errorList).To(ConsistOfFields(Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("networks.natGateway.ipAddresses[0].zone"),
						"Detail": Equal("Public IP can't be used as it is not in the same zone as the NatGateway (zone 1)"),
					}))
				})

				It("should fail as name is empty", func() {
					infrastructureConfig.Networks.NatGateway.IPAddresses[0].Name = ""
					errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
					Expect(errorList).To(ConsistOfFields(Fields{
						"Type":   Equal(field.ErrorTypeRequired),
						"Field":  Equal("networks.natGateway.ipAddresses[0].name"),
						"Detail": Equal("must not be empty"),
					}))
				})

				It("should fail as resource group is empty", func() {
					infrastructureConfig.Networks.NatGateway.IPAddresses[0].ResourceGroup = ""
					errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
					Expect(errorList).To(ConsistOfFields(Fields{
						"Type":   Equal(field.ErrorTypeRequired),
						"Field":  Equal("networks.natGateway.ipAddresses[0].resourceGroup"),
						"Detail": Equal("must not be empty"),
					}))
				})
			})

			Context("SKU", func() {
				It("should pass with explicit Standard SKU and zone", func() {
					infrastructureConfig.Networks.NatGateway.SKU = ptr.To("Standard")
					infrastructureConfig.Networks.NatGateway.Zone = ptr.To[int32](2)
					Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
				})

				It("should pass with StandardV2 SKU without zone", func() {
					infrastructureConfig.Networks.NatGateway.SKU = ptr.To("StandardV2")
					Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
				})

				It("should pass with StandardV2 SKU and IP addresses without zones", func() {
					infrastructureConfig.Networks.NatGateway.SKU = ptr.To("StandardV2")
					infrastructureConfig.Networks.NatGateway.IPAddresses = []apisazure.PublicIPReference{
						{
							Name:          "public-ip-1",
							ResourceGroup: "ip-resource-group",
						},
						{
							Name:          "public-ip-2",
							ResourceGroup: "ip-resource-group",
						},
					}
					Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
				})

				It("should fail with StandardV2 SKU when zone is specified", func() {
					infrastructureConfig.Networks.NatGateway.SKU = ptr.To("StandardV2")
					infrastructureConfig.Networks.NatGateway.Zone = ptr.To[int32](1)
					errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
					Expect(errorList).To(ConsistOfFields(Fields{
						"Type":   Equal(field.ErrorTypeForbidden),
						"Field":  Equal("networks.natGateway.zone"),
						"Detail": ContainSubstring("zone cannot be specified when using StandardV2 SKU"),
					}))
				})

				It("should fail with StandardV2 SKU when IP addresses have zones", func() {
					infrastructureConfig.Networks.NatGateway.SKU = ptr.To("StandardV2")
					infrastructureConfig.Networks.NatGateway.IPAddresses = []apisazure.PublicIPReference{
						{
							Name:          "public-ip-1",
							ResourceGroup: "ip-resource-group",
							Zone:          ptr.To[int32](1),
						},
					}
					errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
					Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
						"Type":   Equal(field.ErrorTypeForbidden),
						"Field":  Equal("networks.natGateway.ipAddresses[0].zone"),
						"Detail": ContainSubstring("zone cannot be specified for IP addresses when using StandardV2 SKU"),
					}))))
				})

				It("should fail with an unsupported SKU value", func() {
					infrastructureConfig.Networks.NatGateway.SKU = ptr.To("Basic")
					errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
					Expect(errorList).To(ConsistOfFields(Fields{
						"Type":  Equal(field.ErrorTypeNotSupported),
						"Field": Equal("networks.natGateway.sku"),
					}))
				})

				It("should pass with nil SKU (defaults to Standard) and zone", func() {
					infrastructureConfig.Networks.NatGateway.SKU = nil
					infrastructureConfig.Networks.NatGateway.Zone = ptr.To[int32](2)
					Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
				})

				It("should fail when NatGateway is disabled but SKU is set", func() {
					infrastructureConfig.Networks.NatGateway.Enabled = false
					infrastructureConfig.Networks.NatGateway.SKU = ptr.To("StandardV2")
					errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
					Expect(errorList).To(ConsistOfFields(Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("networks.natGateway"),
						"Detail": Equal("NatGateway is disabled but additional NatGateway config is passed"),
					}))
				})
			})

			Context("IdleConnectionTimeoutMinutes", func() {
				It("should return an error when specifying lower than minimum values", func() {
					var timeoutValue int32 = 0
					infrastructureConfig.Zoned = true
					infrastructureConfig.Networks.NatGateway = &apisazure.NatGatewayConfig{Enabled: true, IdleConnectionTimeoutMinutes: &timeoutValue}
					errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
					Expect(errorList).To(HaveLen(1))
					Expect(errorList).To(ConsistOfFields(Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("networks.natGateway.idleConnectionTimeoutMinutes"),
						"Detail": Equal("idleConnectionTimeoutMinutes values must range between 4 and 120"),
					}))
				})

				It("should return an error when specifying greater than maximum values", func() {
					var timeoutValue int32 = 121
					infrastructureConfig.Zoned = true
					infrastructureConfig.Networks.NatGateway = &apisazure.NatGatewayConfig{Enabled: true, IdleConnectionTimeoutMinutes: &timeoutValue}
					errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
					Expect(errorList).To(HaveLen(1))
					Expect(errorList).To(ConsistOfFields(Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("networks.natGateway.idleConnectionTimeoutMinutes"),
						"Detail": Equal("idleConnectionTimeoutMinutes values must range between 4 and 120"),
					}))
				})

				It("should succeed for valid values", func() {
					var timeoutValue int32 = 120
					infrastructureConfig.Zoned = true
					infrastructureConfig.Networks.NatGateway = &apisazure.NatGatewayConfig{Enabled: true, IdleConnectionTimeoutMinutes: &timeoutValue}
					Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
				})
			})
		})

		Context("Zones", func() {
			var (
				zoneName  int32 = 1
				zoneName1 int32 = 2
				zoneCIDR        = "10.250.0.0/24"
				zoneCIDR1       = "10.250.1.0/24"
			)

			BeforeEach(func() {
				infrastructureConfig = &apisazure.InfrastructureConfig{
					Zoned: true,
					Networks: apisazure.NetworkConfig{
						VNet: apisazure.VNet{
							CIDR: &vnetCIDR,
						},
						Zones: []apisazure.Zone{
							{
								Name: zoneName,
								CIDR: zoneCIDR,
							},
							{
								Name: zoneName1,
								CIDR: zoneCIDR1,
							},
						},
					},
				}
			})

			It("should succeed", func() {
				Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
			})

			It("should succeed for nil service and pod CIDR", func() {
				networking.Pods = nil
				networking.Services = nil
				Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
			})

			It("should succeed with NAT Gateway", func() {
				infrastructureConfig.Networks.Zones[0].NatGateway = &apisazure.ZonedNatGatewayConfig{
					Enabled: true,
				}
				infrastructureConfig.Networks.Zones[1].NatGateway = &apisazure.ZonedNatGatewayConfig{
					Enabled: true,
				}
				Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
			})

			It("should succeed with NAT Gateway and  public IPs", func() {
				infrastructureConfig.Networks.Zones[0].NatGateway = &apisazure.ZonedNatGatewayConfig{
					Enabled: true,
					IPAddresses: []apisazure.ZonedPublicIPReference{
						{
							Name:          "public-ip-name",
							ResourceGroup: "public-ip-resource-group",
						},
					},
				}
				Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
			})

			It("should forbid non canonical CIDRs", func() {
				infrastructureConfig.Networks.Zones[0].CIDR = "10.250.0.1/24"
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).NotTo(BeEmpty())
				Expect(errorList).To(HaveLen(1))
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":  Equal(field.ErrorTypeInvalid),
					"Field": Equal("networks.zones[0].cidr"),
				}))
			})

			It("should forbid overlapping zone CIDRs", func() {
				infrastructureConfig.Networks.Zones[0].CIDR = zoneCIDR1
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).NotTo(BeEmpty())
				Expect(errorList).To(HaveLen(1))
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.zones[1].cidr"),
					"Detail": ContainSubstring("must not overlap"),
				}))
			})

			It("should forbid not specifying VNet when using Zones", func() {
				infrastructureConfig.Networks.VNet = apisazure.VNet{}
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).NotTo(BeEmpty())
				Expect(errorList).To(HaveLen(1))
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeForbidden),
					"Field":  Equal("networks.vnet.cidr"),
					"Detail": Equal("a vnet cidr or vnet reference must be specified when the workers field is not set"),
				}))
			})

			It("should forbid zone CIDRs which are not in Vnet and Nodes CIDR", func() {
				vpcCIDR := "10.0.0.0/8"
				networking.Nodes = ptr.To("10.150.0.0/16")

				infrastructureConfig.Networks.VNet.CIDR = &vpcCIDR
				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)

				Expect(errorList).NotTo(BeEmpty())
				Expect(errorList).To(HaveLen(2))
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.zones[0].cidr"),
					"Detail": ContainSubstring("subset of"),
				}, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.zones[1].cidr"),
					"Detail": ContainSubstring("subset of"),
				}))
			})

			It("should forbid specifying zone multiple times", func() {
				infrastructureConfig.Networks.Zones[0].Name = zoneName1

				errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
				Expect(errorList).NotTo(BeEmpty())
				Expect(errorList).To(HaveLen(1))
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.zones[1]"),
					"Detail": Equal("the same zone cannot be specified multiple times"),
				}))
			})

			Context("Zoned NatGateway SKU", func() {
				It("should pass with Standard SKU in zoned config", func() {
					infrastructureConfig.Networks.Zones[0].NatGateway = &apisazure.ZonedNatGatewayConfig{
						Enabled: true,
						SKU:     ptr.To("Standard"),
					}
					Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
				})

				It("should fail with StandardV2 SKU in zoned config", func() {
					infrastructureConfig.Networks.Zones[0].NatGateway = &apisazure.ZonedNatGatewayConfig{
						Enabled: true,
						SKU:     ptr.To("StandardV2"),
					}
					errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
					Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
						"Type":   Equal(field.ErrorTypeForbidden),
						"Field":  Equal("networks.zones[0].natGateway.sku"),
						"Detail": ContainSubstring("Only Standard SKU can be configured for multi-subnet layout"),
					}))))
				})

				It("should fail when zoned NatGateway is disabled but SKU is set", func() {
					infrastructureConfig.Networks.Zones[0].NatGateway = &apisazure.ZonedNatGatewayConfig{
						Enabled: false,
						SKU:     ptr.To("Standard"),
					}
					errorList := ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)
					Expect(errorList).To(ConsistOfFields(Fields{
						"Type":   Equal(field.ErrorTypeInvalid),
						"Field":  Equal("networks.zones[0].natGateway"),
						"Detail": Equal("NatGateway is disabled but additional NatGateway config is passed"),
					}))
				})

				It("should pass with nil SKU in zoned config (defaults to Standard)", func() {
					infrastructureConfig.Networks.Zones[0].NatGateway = &apisazure.ZonedNatGatewayConfig{
						Enabled: true,
						SKU:     nil,
					}
					Expect(ValidateInfrastructureConfig(infrastructureConfig, &shoot, providerPath)).To(BeEmpty())
				})

			})
		})
	})

	Describe("#ValidateInfrastructureConfigAgainstCloudProfile", func() {
		var (
			region          = "region"
			zoneName  int32 = 1
			zoneName1 int32 = 2
			cp        *v1beta1.CloudProfile
		)

		BeforeEach(func() {
			cp = &v1beta1.CloudProfile{
				Spec: v1beta1.CloudProfileSpec{
					Regions: []v1beta1.Region{
						{
							Name: region,
							Zones: []v1beta1.AvailabilityZone{
								{
									Name: "1",
								},
								{
									Name: "2",
								},
							},
						},
					},
				},
			}
			infrastructureConfig = &apisazure.InfrastructureConfig{
				Zoned: true,
				Networks: apisazure.NetworkConfig{
					VNet: apisazure.VNet{
						CIDR: &vnetCIDR,
					},
					Zones: []apisazure.Zone{
						{
							Name: zoneName,
						},
						{
							Name: zoneName1,
						},
					},
				},
			}
		})

		It("should deny zones not present in cloudprofile", func() {
			infrastructureConfig.Networks.Zones[0].Name = 5
			errorList := ValidateInfrastructureConfigAgainstCloudProfile(nil, infrastructureConfig, region, &cp.Spec, providerPath)
			Expect(errorList).NotTo(BeEmpty())
			Expect(errorList).To(HaveLen(1))
			Expect(errorList).To(ConsistOfFields(Fields{
				"Type":  Equal(field.ErrorTypeNotSupported),
				"Field": Equal("networks.zones[0].name"),
			}))
		})
		It("should allow zones removed from cloudprofile", func() {
			cp.Spec.Regions[0].Zones = cp.Spec.Regions[0].Zones[1:]
			errorList := ValidateInfrastructureConfigAgainstCloudProfile(infrastructureConfig, infrastructureConfig, region, &cp.Spec, providerPath)
			Expect(errorList).To(BeEmpty())
		})
	})

	Describe("#ValidateInfrastructureConfigUpdate", func() {
		var newInfrastructureConfig *apisazure.InfrastructureConfig

		BeforeEach(func() {
			newInfrastructureConfig = infrastructureConfig.DeepCopy()
			shoot = core.Shoot{}
		})

		It("should return no errors for an unchanged config", func() {
			Expect(ValidateInfrastructureConfigUpdate(infrastructureConfig, infrastructureConfig, &shoot, &shoot, providerPath)).To(BeEmpty())
		})

		It("should forbid changing the resource group section", func() {
			newInfrastructureConfig.ResourceGroup = &apisazure.ResourceGroup{}

			errorList := ValidateInfrastructureConfigUpdate(infrastructureConfig, newInfrastructureConfig, &shoot, &shoot, providerPath)

			Expect(errorList).To(ConsistOf(PointTo(MatchFields(IgnoreExtras, Fields{
				"Type":  Equal(field.ErrorTypeInvalid),
				"Field": Equal("resourceGroup"),
			}))))
		})

		It("should forbid changing the indentity config if there is worker with inplace update strategy", func() {
			shoot.Spec.Provider = core.Provider{
				Workers: []core.Worker{
					{
						UpdateStrategy: ptr.To(core.AutoInPlaceUpdate),
					},
				},
			}

			newInfrastructureConfig := infrastructureConfig.DeepCopy()
			newInfrastructureConfig.Identity = &apisazure.IdentityConfig{
				Name: "test-identity",
			}
			newShoot := shoot.DeepCopy()
			newShoot.Spec.Provider.Workers[0].UpdateStrategy = nil

			errorList := ValidateInfrastructureConfigUpdate(infrastructureConfig, newInfrastructureConfig, &shoot, newShoot, providerPath)
			Expect(errorList).To(ConsistOf(PointTo(MatchFields(IgnoreExtras, Fields{
				"Type":   Equal(field.ErrorTypeInvalid),
				"Field":  Equal("identity"),
				"Detail": Equal("field is immutable when there is a worker with in-place update strategy"),
			}))))
		})

		Context("vnet config update", func() {
			It("should allow to resize the vnet cidr", func() {
				newInfrastructureConfig := infrastructureConfig.DeepCopy()
				newInfrastructureConfig.Networks.VNet.CIDR = ptr.To("10.0.0.0/7")

				errorList := ValidateInfrastructureConfigUpdate(infrastructureConfig, newInfrastructureConfig, &shoot, &shoot, providerPath)
				Expect(errorList).Should(BeEmpty())
			})

			It("should forbid shrinking vnet cidr", func() {
				newInfrastructureConfig := infrastructureConfig.DeepCopy()
				newInfrastructureConfig.Networks.VNet.CIDR = ptr.To("10.0.0.0/9")

				errorList := ValidateInfrastructureConfigUpdate(infrastructureConfig, newInfrastructureConfig, &shoot, &shoot, providerPath)
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.vnet.cidr"),
					"Detail": Equal("VNet CIDR blocks can only be expanded"),
				}))
			})

			It("should forbid to modify the external vnet config", func() {
				infrastructureConfig.Networks.VNet.Name = ptr.To("external-vnet-name")
				infrastructureConfig.Networks.VNet.ResourceGroup = ptr.To("external-vnet-rg")

				newInfrastructureConfig := infrastructureConfig.DeepCopy()
				newInfrastructureConfig.Networks.VNet.Name = ptr.To("modified")
				newInfrastructureConfig.Networks.VNet.ResourceGroup = ptr.To("modified")

				errorList := ValidateInfrastructureConfigUpdate(infrastructureConfig, newInfrastructureConfig, &shoot, &shoot, providerPath)
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.vnet.name"),
					"Detail": Equal("field is immutable"),
				}, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.vnet.resourceGroup"),
					"Detail": Equal("field is immutable"),
				}))
			})

			It("should forbid to add external vnet config", func() {
				infrastructureConfig.Networks.VNet = apisazure.VNet{}

				newInfrastructureConfig := infrastructureConfig.DeepCopy()
				newInfrastructureConfig.Networks.VNet.Name = ptr.To("modified")
				newInfrastructureConfig.Networks.VNet.ResourceGroup = ptr.To("modified")

				errorList := ValidateInfrastructureConfigUpdate(infrastructureConfig, newInfrastructureConfig, &shoot, &shoot, providerPath)
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.vnet.name"),
					"Detail": Equal("field is immutable"),
				}, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.vnet.resourceGroup"),
					"Detail": Equal("field is immutable"),
				}))
			})
		})

		DescribeTable("Zoned",
			func(isOldZoned, isNewZoned, expectError bool) {
				newInfrastructureConfig := infrastructureConfig.DeepCopy()
				if isOldZoned {
					infrastructureConfig.Zoned = true
				}
				if isNewZoned {
					newInfrastructureConfig.Zoned = true
				}
				errorList := ValidateInfrastructureConfigUpdate(infrastructureConfig, newInfrastructureConfig, &shoot, &shoot, providerPath)
				if !expectError {
					Expect(errorList).To(BeEmpty())
					return
				}
				Expect(errorList).To(ConsistOf(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeInvalid),
					"Field": Equal("zoned"),
				}))))
			},
			Entry("should pass as old and new cluster are zoned", true, true, false),
			Entry("should pass as old and new cluster are non-zoned", false, false, false),
			Entry("should forbid moving a zoned cluster to a non-zoned cluster", false, true, true),
			Entry("should forbid moving a non-zoned cluster to a zoned cluster", true, false, true),
		)

		Context("Infrastructure Zones", func() {
			BeforeEach(func() {
				infrastructureConfig.Zoned = true
			})

			It("transition should succeed", func() {
				newCIDR := "10.250.250.0/24"
				newInfra := &apisazure.InfrastructureConfig{
					Zoned: true,
					Networks: apisazure.NetworkConfig{
						VNet: apisazure.VNet{
							CIDR: &vnetCIDR,
						},
						Zones: []apisazure.Zone{
							{
								Name: 1,
								CIDR: workers,
							},
							{
								Name: 2,
								CIDR: newCIDR,
							},
						},
					},
				}

				errorList := ValidateInfrastructureConfigUpdate(infrastructureConfig, newInfra, &shoot, &shoot, providerPath)
				Expect(errorList).To(BeEmpty())
			})

			It("should deny transition from multi-subnet to single subnet", func() {
				newInfra := infrastructureConfig
				oldInfra := &apisazure.InfrastructureConfig{
					Zoned: true,
					Networks: apisazure.NetworkConfig{
						VNet: apisazure.VNet{
							CIDR: &vnetCIDR,
						},
						Zones: []apisazure.Zone{
							{
								Name: 1,
								CIDR: "1.1.1.1/20",
							},
							{
								Name: 2,
								CIDR: "2.2.2.2/20",
							},
						},
					},
				}

				errorList := ValidateInfrastructureConfigUpdate(oldInfra, newInfra, &shoot, &shoot, providerPath)
				Expect(errorList).NotTo(BeEmpty())
				Expect(errorList).To(HaveLen(1))
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeForbidden),
					"Field":  Equal("networks.worker"),
					"Detail": Equal("updating the infrastructure configuration from using dedicated subnets per zone to using single subnet is not allowed"),
				}))
			})

			It("should deny transition to multi-subnet if the old workers CIDR is not used by any zone", func() {
				newCIDR := "10.250.250.0/24"
				newCIDR2 := "10.250.251.0/24"
				newInfra := &apisazure.InfrastructureConfig{
					Zoned: true,
					Networks: apisazure.NetworkConfig{
						VNet: apisazure.VNet{
							CIDR: &vnetCIDR,
						},
						Zones: []apisazure.Zone{
							{
								Name: 1,
								CIDR: newCIDR,
							},
							{
								Name: 2,
								CIDR: newCIDR2,
							},
						},
					},
				}

				errorList := ValidateInfrastructureConfigUpdate(infrastructureConfig, newInfra, &shoot, &shoot, providerPath)
				Expect(errorList).NotTo(BeEmpty())
				Expect(errorList).To(HaveLen(1))
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeForbidden),
					"Field":  Equal("networks.zones"),
					"Detail": Equal("when updating InfrastructureConfig to use dedicated subnets per zones, the CIDR for one of the zones must match that of the previous config.networks.workers"),
				}))
			})

			It("should deny changing zone CIDR", func() {
				zonedInfra := &apisazure.InfrastructureConfig{
					Zoned: true,
					Networks: apisazure.NetworkConfig{
						VNet: apisazure.VNet{
							CIDR: &vnetCIDR,
						},
						Zones: []apisazure.Zone{
							{
								Name: 1,
								CIDR: workers,
							},
							{
								Name: 2,
								CIDR: workers,
							},
						},
					},
				}

				newZonedInfra := zonedInfra.DeepCopy()
				newZonedInfra.Networks.Zones[0].CIDR = "10.0.0.0/24"

				errorList := ValidateInfrastructureConfigUpdate(zonedInfra, newZonedInfra, &shoot, &shoot, providerPath)
				Expect(errorList).NotTo(BeEmpty())
				Expect(errorList).To(HaveLen(1))
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":  Equal(field.ErrorTypeInvalid),
					"Field": Equal("networks.zones[0].cidr"),
				}))
			})

			It("should deny changing zone if there is worker pool with inplace update strategy", func() {
				shoot.Spec.Provider = core.Provider{
					Workers: []core.Worker{
						{
							UpdateStrategy: ptr.To(core.AutoInPlaceUpdate),
						},
					},
				}

				oldInfra := &apisazure.InfrastructureConfig{
					Zoned: true,
					Networks: apisazure.NetworkConfig{
						VNet: apisazure.VNet{
							CIDR: &vnetCIDR,
						},
						Zones: []apisazure.Zone{
							{
								Name: 1,
								CIDR: "1.1.1.1/20",
							},
							{
								Name: 2,
								CIDR: "2.2.2.2/20",
							},
						},
					},
				}

				newInfra := oldInfra.DeepCopy()
				newInfra.Networks.Zones = append(newInfra.Networks.Zones, apisazure.Zone{
					Name: 3,
					CIDR: "3.3.3./20",
				})

				errorList := ValidateInfrastructureConfigUpdate(oldInfra, newInfra, &shoot, &shoot, providerPath)
				Expect(errorList).NotTo(BeEmpty())
				Expect(errorList).To(ConsistOf(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.zones"),
					"Detail": Equal("field is immutable when there is a worker with in-place update strategy"),
				}))))
			})
		})

		Context("NatGateway SKU Update", func() {
			It("should forbid changing NAT Gateway SKU from Standard to StandardV2", func() {
				oldInfra := &apisazure.InfrastructureConfig{
					Networks: apisazure.NetworkConfig{
						Workers: &workers,
						VNet:    apisazure.VNet{CIDR: &vnetCIDR},
						NatGateway: &apisazure.NatGatewayConfig{
							Enabled: true,
							SKU:     ptr.To("Standard"),
						},
					},
				}
				newInfra := oldInfra.DeepCopy()
				newInfra.Networks.NatGateway.SKU = ptr.To("StandardV2")

				errorList := ValidateInfrastructureConfigUpdate(oldInfra, newInfra, &shoot, &shoot, providerPath)
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.natGateway.sku"),
					"Detail": ContainSubstring(azure.ShootConfirmNatGatewaySKURecreationAnnotation),
				}))
			})

			It("should allow changing the NAT Gateway SKU when recreation is confirmed", func() {
				oldInfra := &apisazure.InfrastructureConfig{
					Networks: apisazure.NetworkConfig{
						Workers: &workers,
						VNet:    apisazure.VNet{CIDR: &vnetCIDR},
						NatGateway: &apisazure.NatGatewayConfig{
							Enabled: true,
							SKU:     ptr.To("Standard"),
						},
					},
				}
				newInfra := oldInfra.DeepCopy()
				newInfra.Networks.NatGateway.SKU = ptr.To("StandardV2")
				shootWithAnnotation := *shoot.DeepCopy()
				shootWithAnnotation.Annotations = map[string]string{
					azure.ShootConfirmNatGatewaySKURecreationAnnotation: "true",
				}

				Expect(ValidateInfrastructureConfigUpdate(oldInfra, newInfra, &shoot, &shootWithAnnotation, providerPath)).To(BeEmpty())
			})

			It("should not allow changing the NAT Gateway SKU for a non-true confirmation value", func() {
				oldInfra := &apisazure.InfrastructureConfig{
					Networks: apisazure.NetworkConfig{
						Workers: &workers,
						VNet:    apisazure.VNet{CIDR: &vnetCIDR},
						NatGateway: &apisazure.NatGatewayConfig{
							Enabled: true,
							SKU:     ptr.To("Standard"),
						},
					},
				}
				newInfra := oldInfra.DeepCopy()
				newInfra.Networks.NatGateway.SKU = ptr.To("StandardV2")
				shootWithAnnotation := *shoot.DeepCopy()
				shootWithAnnotation.Annotations = map[string]string{
					azure.ShootConfirmNatGatewaySKURecreationAnnotation: "yes",
				}

				Expect(ValidateInfrastructureConfigUpdate(oldInfra, newInfra, &shoot, &shootWithAnnotation, providerPath)).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.natGateway.sku"),
					"Detail": ContainSubstring(azure.ShootConfirmNatGatewaySKURecreationAnnotation),
				}))))
			})

			It("should forbid changing NAT Gateway SKU from StandardV2 to Standard", func() {
				oldInfra := &apisazure.InfrastructureConfig{
					Networks: apisazure.NetworkConfig{
						Workers: &workers,
						VNet:    apisazure.VNet{CIDR: &vnetCIDR},
						NatGateway: &apisazure.NatGatewayConfig{
							Enabled: true,
							SKU:     ptr.To("StandardV2"),
						},
					},
				}
				newInfra := oldInfra.DeepCopy()
				newInfra.Networks.NatGateway.SKU = ptr.To("Standard")

				errorList := ValidateInfrastructureConfigUpdate(oldInfra, newInfra, &shoot, &shoot, providerPath)
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.natGateway.sku"),
					"Detail": ContainSubstring(azure.ShootConfirmNatGatewaySKURecreationAnnotation),
				}))
			})

			It("should forbid changing NAT Gateway SKU from nil (Standard default) to StandardV2", func() {
				oldInfra := &apisazure.InfrastructureConfig{
					Networks: apisazure.NetworkConfig{
						Workers: &workers,
						VNet:    apisazure.VNet{CIDR: &vnetCIDR},
						NatGateway: &apisazure.NatGatewayConfig{
							Enabled: true,
						},
					},
				}
				newInfra := oldInfra.DeepCopy()
				newInfra.Networks.NatGateway.SKU = ptr.To("StandardV2")

				errorList := ValidateInfrastructureConfigUpdate(oldInfra, newInfra, &shoot, &shoot, providerPath)
				Expect(errorList).To(ConsistOfFields(Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.natGateway.sku"),
					"Detail": ContainSubstring(azure.ShootConfirmNatGatewaySKURecreationAnnotation),
				}))
			})

			It("should allow keeping the same NAT Gateway SKU", func() {
				oldInfra := &apisazure.InfrastructureConfig{
					Networks: apisazure.NetworkConfig{
						Workers: &workers,
						VNet:    apisazure.VNet{CIDR: &vnetCIDR},
						NatGateway: &apisazure.NatGatewayConfig{
							Enabled: true,
							SKU:     ptr.To("StandardV2"),
						},
					},
				}
				newInfra := oldInfra.DeepCopy()

				errorList := ValidateInfrastructureConfigUpdate(oldInfra, newInfra, &shoot, &shoot, providerPath)
				Expect(errorList).To(BeEmpty())
			})

			It("should forbid changing zoned NAT Gateway SKU without confirmation", func() {
				oldInfra := &apisazure.InfrastructureConfig{
					Zoned: true,
					Networks: apisazure.NetworkConfig{
						VNet: apisazure.VNet{CIDR: &vnetCIDR},
						Zones: []apisazure.Zone{
							{
								Name: 1,
								CIDR: "10.250.0.0/24",
								NatGateway: &apisazure.ZonedNatGatewayConfig{
									Enabled: true,
									SKU:     ptr.To("Standard"),
								},
							},
						},
					},
				}
				newInfra := oldInfra.DeepCopy()
				newInfra.Networks.Zones[0].NatGateway.SKU = ptr.To("StandardV2")

				errorList := ValidateInfrastructureConfigUpdate(oldInfra, newInfra, &shoot, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.zones[0].natGateway.sku"),
					"Detail": ContainSubstring("confirmation annotation only applies to the network-level NAT Gateway"),
				}))))
			})

			It("should forbid changing zoned NAT Gateway SKU even when recreation is confirmed", func() {
				oldInfra := &apisazure.InfrastructureConfig{
					Zoned: true,
					Networks: apisazure.NetworkConfig{
						VNet: apisazure.VNet{CIDR: &vnetCIDR},
						Zones: []apisazure.Zone{
							{
								Name: 1,
								CIDR: "10.250.0.0/24",
								NatGateway: &apisazure.ZonedNatGatewayConfig{
									Enabled: true,
									SKU:     ptr.To("Standard"),
								},
							},
						},
					},
				}
				newInfra := oldInfra.DeepCopy()
				newInfra.Networks.Zones[0].NatGateway.SKU = ptr.To("StandardV2")
				shootWithAnnotation := *shoot.DeepCopy()
				shootWithAnnotation.Annotations = map[string]string{
					azure.ShootConfirmNatGatewaySKURecreationAnnotation: "true",
				}

				Expect(ValidateInfrastructureConfigUpdate(oldInfra, newInfra, &shoot, &shootWithAnnotation, providerPath)).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeInvalid),
					"Field":  Equal("networks.zones[0].natGateway.sku"),
					"Detail": ContainSubstring("confirmation annotation only applies to the network-level NAT Gateway"),
				}))))
			})
		})
	})

	Describe("BYO subnet (user-managed egress)", func() {
		var (
			byoConfig *apisazure.InfrastructureConfig
			byoVNetRG = "byo-network-rg"
			byoVNet   = "byo-vnet"
			byoSubnet = "byo-workers"
		)

		BeforeEach(func() {
			byoConfig = &apisazure.InfrastructureConfig{
				Networks: apisazure.NetworkConfig{
					VNet: apisazure.VNet{
						Name:          ptr.To(byoVNet),
						ResourceGroup: ptr.To(byoVNetRG),
					},
					Subnet: &apisazure.SubnetReference{
						Name: byoSubnet,
					},
				},
			}
		})

		Describe("#ValidateInfrastructureConfig", func() {
			It("should accept a minimal BYO-subnet config", func() {
				errorList := ValidateInfrastructureConfig(byoConfig, &shoot, providerPath)
				Expect(errorList).To(BeEmpty())
			})

			It("should reject BYO subnet without VNet name (C1)", func() {
				byoConfig.Networks.VNet.Name = nil
				errorList := ValidateInfrastructureConfig(byoConfig, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeRequired),
					"Field": Equal("networks.vnet.name"),
				}))))
			})

			It("should reject BYO subnet without VNet resource group (C1)", func() {
				byoConfig.Networks.VNet.ResourceGroup = nil
				errorList := ValidateInfrastructureConfig(byoConfig, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeRequired),
					"Field": Equal("networks.vnet.resourceGroup"),
				}))))
			})

			It("should reject the disable-default-outbound-access annotation in BYO mode", func() {
				shootWithAnnotation := *shoot.DeepCopy()
				shootWithAnnotation.Annotations = map[string]string{
					azure.DisableDefaultOutboundAccessAnnotation: "true",
				}
				errorList := ValidateInfrastructureConfig(byoConfig, &shootWithAnnotation, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeForbidden),
					"Field": Equal(`metadata.annotations[azure.provider.extensions.gardener.cloud/disable-default-outbound-access]`),
				}))))
			})

			It("should accept the disable-default-outbound-access annotation set to false in BYO mode", func() {
				shootWithAnnotation := *shoot.DeepCopy()
				shootWithAnnotation.Annotations = map[string]string{
					azure.DisableDefaultOutboundAccessAnnotation: "false",
				}
				errorList := ValidateInfrastructureConfig(byoConfig, &shootWithAnnotation, providerPath)
				Expect(errorList).To(BeEmpty())
			})

			It("should reject BYO subnet with zones set (C2)", func() {
				byoConfig.Networks.Zones = []apisazure.Zone{{Name: 1, CIDR: "10.250.0.0/24"}}
				errorList := ValidateInfrastructureConfig(byoConfig, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeForbidden),
					"Field": Equal("networks.zones"),
				}))))
			})

			It("should reject BYO subnet with workers CIDR set (C3)", func() {
				byoConfig.Networks.Workers = &workers
				errorList := ValidateInfrastructureConfig(byoConfig, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeForbidden),
					"Field": Equal("networks.workers"),
				}))))
			})

			It("should reject BYO subnet with NatGateway set (C4)", func() {
				byoConfig.Networks.NatGateway = &apisazure.NatGatewayConfig{Enabled: true}
				errorList := ValidateInfrastructureConfig(byoConfig, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeForbidden),
					"Field": Equal("networks.natGateway"),
				}))))
			})

			It("should reject BYO subnet with service endpoints (C5)", func() {
				byoConfig.Networks.ServiceEndpoints = []string{"Microsoft.Storage"}
				errorList := ValidateInfrastructureConfig(byoConfig, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeForbidden),
					"Field": Equal("networks.serviceEndpoints"),
				}))))
			})

			It("should reject BYO subnet with VNet CIDR set (C6)", func() {
				byoConfig.Networks.VNet.CIDR = ptr.To("10.0.0.0/8")
				errorList := ValidateInfrastructureConfig(byoConfig, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeForbidden),
					"Field": Equal("networks.vnet.cidr"),
				}))))
			})

			It("should reject BYO subnet with DDoS protection plan ID set (C7)", func() {
				byoConfig.Networks.VNet.DDosProtectionPlanID = ptr.To("/subscriptions/x/resourceGroups/y/providers/Microsoft.Network/ddosProtectionPlans/z")
				errorList := ValidateInfrastructureConfig(byoConfig, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeForbidden),
					"Field": Equal("networks.vnet.ddosProtectionPlanID"),
				}))))
			})

			It("should reject BYO subnet with empty subnet name", func() {
				byoConfig.Networks.Subnet.Name = ""
				errorList := ValidateInfrastructureConfig(byoConfig, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeRequired),
					"Field": Equal("networks.subnet.name"),
				}))))
			})
		})

		Describe("#ValidateInfrastructureConfigUpdate", func() {
			It("should reject adding networks.subnet on an existing shoot (D1)", func() {
				oldConfig := &apisazure.InfrastructureConfig{
					Networks: apisazure.NetworkConfig{
						Workers: &workers,
						VNet:    apisazure.VNet{CIDR: &vnetCIDR},
					},
				}
				errorList := ValidateInfrastructureConfigUpdate(oldConfig, byoConfig, &shoot, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeForbidden),
					"Field":  Equal("networks.subnet"),
					"Detail": ContainSubstring("cannot switch to user-managed-egress mode"),
				}))))
			})

			It("should reject removing networks.subnet from an existing BYO shoot (D2)", func() {
				newConfig := byoConfig.DeepCopy()
				newConfig.Networks.Subnet = nil
				newConfig.Networks.Workers = &workers
				errorList := ValidateInfrastructureConfigUpdate(byoConfig, newConfig, &shoot, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":   Equal(field.ErrorTypeForbidden),
					"Field":  Equal("networks.subnet"),
					"Detail": ContainSubstring("cannot switch away from user-managed-egress mode"),
				}))))
			})

			It("should reject renaming networks.subnet.name (D3)", func() {
				newConfig := byoConfig.DeepCopy()
				newConfig.Networks.Subnet.Name = "different-subnet"
				errorList := ValidateInfrastructureConfigUpdate(byoConfig, newConfig, &shoot, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeInvalid),
					"Field": Equal("networks.subnet.name"),
				}))))
			})

			It("should reject changing networks.vnet.name (D4)", func() {
				newConfig := byoConfig.DeepCopy()
				newConfig.Networks.VNet.Name = ptr.To("different-vnet")
				errorList := ValidateInfrastructureConfigUpdate(byoConfig, newConfig, &shoot, &shoot, providerPath)
				Expect(errorList).To(ContainElement(PointTo(MatchFields(IgnoreExtras, Fields{
					"Type":  Equal(field.ErrorTypeInvalid),
					"Field": Equal("networks.vnet.name"),
				}))))
			})

			It("should accept an unchanged BYO config", func() {
				errorList := ValidateInfrastructureConfigUpdate(byoConfig, byoConfig.DeepCopy(), &shoot, &shoot, providerPath)
				Expect(errorList).To(BeEmpty())
			})

			It("should not run managed-layout transition validation for a BYO config", func() {
				newConfig := byoConfig.DeepCopy()
				newConfig.Networks.Zones = []apisazure.Zone{{Name: 1, CIDR: "10.250.0.0/24"}}

				Expect(func() {
					_ = ValidateInfrastructureConfigUpdate(byoConfig, newConfig, &shoot, &shoot, providerPath)
				}).NotTo(Panic())
			})
		})
	})
})
