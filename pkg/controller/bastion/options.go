// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package bastion

import (
	"crypto/sha256"
	"fmt"
	"net"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v9"
	extensionsbastion "github.com/gardener/gardener/extensions/pkg/bastion"
	"github.com/gardener/gardener/extensions/pkg/controller"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"github.com/gardener/gardener-extension-provider-azure/pkg/apis/azure"
	"github.com/gardener/gardener-extension-provider-azure/pkg/apis/azure/helper"
)

// Maximum length for "base" name due to fact that we use this name to name other Azure resources,
// https://docs.microsoft.com/en-us/azure/azure-resource-manager/management/resource-name-rules
const maxLengthForBaseName = 33

// BaseOptions contain the information needed for deleting a Bastion on Azure.
type BaseOptions struct {
	BastionInstanceName string
	ResourceGroupName   string
	DiskName            string
	PublicIPName        string
	NicName             string
	SecurityGroupName   string
	// SecurityGroupResourceGroup is the resource group hosting SecurityGroupName. Empty when the
	// NSG lives in the shoot's cluster resource group (managed-mode default); populated in
	// BYO-subnet mode where the NSG may live in any resource group in the shoot's subscription.
	SecurityGroupResourceGroup string
	SecretReference            corev1.SecretReference
	Logr                       logr.Logger
}

// nsgResourceGroup returns the resource group hosting the network security group referenced by
// this BaseOptions. Falls back to the shoot's cluster resource group when the NSG lives there
// (managed-mode default). Populated with a foreign RG only in BYO-subnet mode.
func (o BaseOptions) nsgResourceGroup() string {
	if o.SecurityGroupResourceGroup != "" {
		return o.SecurityGroupResourceGroup
	}
	return o.ResourceGroupName
}

// Options contains provider-related information required for setting up
// a bastion instance. This struct combines precomputed values like the
// bastion instance name with the IDs of pre-existing cloud provider
// resources, like the VPC ID, subnet ID etc.
type Options struct {
	PrivateIPAddressV4 string
	PrivateIPAddressV6 string
	Location           string
	NicID              string
	WorkersCIDR        []string
	CIDRs              []string
	Tags               map[string]*string
	MachineType        string
	ImageRef           *armcompute.ImageReference
	// needed for creation and deletion
	BaseOptions
}

// NewBaseOpts determines base opts that are required for creating and deleting a Bastion. It
// requires a non-nil InfrastructureStatus — the callers (`getInfrastructureStatus` in
// `actuator_reconcile.go` and `actuator_delete.go`) already fail loudly when it is missing, so
// there is no meaningful fallback to return.
//
// The NSG name and its resource group are sourced from `InfrastructureStatus.SecurityGroups` (i.e.
// the discovered BYO NSG in user-managed-egress mode, or the Gardener-managed
// `<technicalName>-workers` NSG in managed mode). Falls back to the historical name convention
// `NSGName(clusterName)` and the cluster resource group only when no `PurposeNodes` entry is
// present in the status list (defensive; should not happen after the BYO-subnet feature landed).
func NewBaseOpts(bastion *extensionsv1alpha1.Bastion, cluster *controller.Cluster, infrastructureStatus *azure.InfrastructureStatus, log logr.Logger) (BaseOptions, error) {
	if infrastructureStatus == nil {
		return BaseOptions{}, fmt.Errorf("infrastructure status must not be nil")
	}

	clusterName := cluster.ObjectMeta.Name
	baseResourceName, err := generateBastionBaseResourceName(clusterName, bastion.Name)
	if err != nil {
		return BaseOptions{}, err
	}

	secretReference := corev1.SecretReference{
		Namespace: cluster.ObjectMeta.Name,
		Name:      v1beta1constants.SecretNameCloudProvider,
	}

	nsgName := NSGName(cluster.Shoot.Status.TechnicalID)
	var nsgResourceGroup string
	if sg, ferr := helper.FindSecurityGroupByPurpose(infrastructureStatus.SecurityGroups, azure.PurposeNodes); ferr == nil && sg != nil {
		nsgName = sg.Name
		if sg.ResourceGroup != nil {
			nsgResourceGroup = *sg.ResourceGroup
		}
	}

	return BaseOptions{
		BastionInstanceName:        baseResourceName,
		ResourceGroupName:          infrastructureStatus.ResourceGroup.Name,
		SecretReference:            secretReference,
		Logr:                       log,
		DiskName:                   DiskResourceName(baseResourceName),
		PublicIPName:               publicIPResourceName(baseResourceName),
		NicName:                    NicResourceName(baseResourceName),
		SecurityGroupName:          nsgName,
		SecurityGroupResourceGroup: nsgResourceGroup,
	}, nil
}

// NewOpts determines the information that is required to reconcile a Bastion.
func NewOpts(bastion *extensionsv1alpha1.Bastion, cluster *controller.Cluster, infrastructureStatus *azure.InfrastructureStatus, log logr.Logger) (Options, error) {
	baseOpts, err := NewBaseOpts(bastion, cluster, infrastructureStatus, log)
	if err != nil {
		return Options{}, err
	}

	cidrs, err := ingressPermissions(bastion)
	if err != nil {
		return Options{}, err
	}

	workersCidr, err := getWorkersCIDR(cluster, infrastructureStatus)
	if err != nil {
		return Options{}, err
	}

	tags := map[string]*string{
		"Name": &baseOpts.BastionInstanceName,
		"Type": ptr.To("gardenctl"),
	}

	machineSpec, err := extensionsbastion.GetMachineSpecFromCloudProfile(cluster.CloudProfile, bastion.Spec.Machine)
	if err != nil {
		return Options{}, fmt.Errorf("failed to determine VM details for bastion host: %w", err)
	}

	cloudProfileConfig, err := helper.CloudProfileConfigFromCluster(cluster)
	if err != nil {
		return Options{}, fmt.Errorf("failed to extract cloud provider config from cluster: %w", err)
	}

	imageRef, err := getProviderSpecificImage(cloudProfileConfig, machineSpec, cluster.CloudProfile.Spec.MachineCapabilities)
	if err != nil {
		return Options{}, fmt.Errorf("failed to extract image from provider config: %w", err)
	}

	return Options{
		CIDRs:       cidrs,
		WorkersCIDR: workersCidr,
		Location:    cluster.Shoot.Spec.Region,
		Tags:        tags,
		MachineType: machineSpec.MachineTypeName,
		ImageRef:    imageRef,
		BaseOptions: baseOpts,
	}, nil
}

func generateBastionBaseResourceName(clusterName string, bastionName string) (string, error) {
	if clusterName == "" {
		return "", fmt.Errorf("clusterName can't be empty")
	}
	if bastionName == "" {
		return "", fmt.Errorf("bastionName can't be empty")
	}

	staticName := clusterName + "-" + bastionName
	h := sha256.New()
	_, err := h.Write([]byte(staticName))
	if err != nil {
		return "", err
	}
	hash := fmt.Sprintf("%x", h.Sum(nil))
	if len([]rune(staticName)) > maxLengthForBaseName {
		staticName = staticName[:maxLengthForBaseName]
	}
	return fmt.Sprintf("%s-bastion-%s", staticName, hash[:5]), nil
}

func ingressPermissions(bastion *extensionsv1alpha1.Bastion) ([]string, error) {
	var cidrs []string
	for _, ingress := range bastion.Spec.Ingress {
		cidr := ingress.IPBlock.CIDR
		ip, ipNet, err := net.ParseCIDR(cidr)
		if err != nil {
			return nil, fmt.Errorf("invalid ingress CIDR %q: %w", cidr, err)
		}

		normalisedCIDR := ipNet.String()

		if ip.To4() == nil && ip.To16() == nil {
			return nil, fmt.Errorf("ip address %s is not valid: %w", normalisedCIDR, err)
		}

		cidrs = append(cidrs, normalisedCIDR)
	}

	return cidrs, nil
}

// getProviderSpecificImage returns the provider specific MachineImageVersion that matches with the given MachineSpec
func getProviderSpecificImage(
	cloudProfileConfig *azure.CloudProfileConfig,
	vm extensionsbastion.MachineSpec,
	capabilityDefinitions []gardencorev1beta1.CapabilityDefinition,
) (*armcompute.ImageReference, error) {
	// Normalize capability definitions and machine type capabilities to ensure
	// capability-based selection is always used, even for non-capabilities CloudProfiles
	normalizedCapabilityDefinitions := helper.NormalizeCapabilityDefinitions(capabilityDefinitions)
	machineTypeCapabilities := helper.NormalizeMachineTypeCapabilities(vm.MachineTypeCapabilities, &vm.Architecture, normalizedCapabilityDefinitions)

	imageFlavor, err := helper.FindImageInCloudProfile(cloudProfileConfig, vm.ImageBaseName, vm.ImageVersion, machineTypeCapabilities, normalizedCapabilityDefinitions)
	if err != nil {
		return nil, fmt.Errorf("failed to find machine image in CloudProfileConfig: %w", err)
	}

	image := imageFlavor.Image

	var (
		publisher *string
		offer     *string
		sku       *string
		version   *string
	)
	if image.URN != nil {
		urnSplit := strings.Split(*image.URN, ":")
		if len(urnSplit) == 4 {
			publisher = &urnSplit[0]
			offer = &urnSplit[1]
			sku = &urnSplit[2]
			version = &urnSplit[3]
		}
	}

	return &armcompute.ImageReference{
		CommunityGalleryImageID: image.CommunityGalleryImageID,
		ID:                      image.ID,
		Publisher:               publisher,
		Offer:                   offer,
		SKU:                     sku,
		Version:                 version,
		SharedGalleryImageID:    image.SharedGalleryImageID,
	}, nil
}

func nodesResourceName(baseName string) string {
	return fmt.Sprintf("%s-nodes", baseName)
}

func publicIPResourceName(baseName string) string {
	return fmt.Sprintf("%s-public-ip", baseName)
}

// NSGIngressAllowSSHResourceNameIPv4 is network security group ingress allow ssh resource name
func NSGIngressAllowSSHResourceNameIPv4(baseName string) string {
	return fmt.Sprintf("%s-allow-ssh-ipv4", baseName)
}

// NSGIngressAllowSSHResourceNameIPv6 is network security group ingress allow ssh resource name
func NSGIngressAllowSSHResourceNameIPv6(baseName string) string {
	return fmt.Sprintf("%s-allow-ssh-ipv6", baseName)
}

// NSGEgressAllowOnlyResourceName is network security group egress allow only rule name
func NSGEgressAllowOnlyResourceName(baseName string) string {
	return fmt.Sprintf("%s-egress-worker", baseName)
}

// NSGEgressDenyAllResourceName is network security group egress deny all rule name
func NSGEgressDenyAllResourceName(baseName string) string {
	return fmt.Sprintf("%s-deny-all", baseName)
}

// NSGName is network security group resource name
func NSGName(baseName string) string {
	return fmt.Sprintf("%s-workers", baseName)
}

// DiskResourceName is Disk resource name
func DiskResourceName(baseName string) string {
	return fmt.Sprintf("%s-disk", baseName)
}

// NicResourceName is Nic resource name
func NicResourceName(baseName string) string {
	return fmt.Sprintf("%s-nic", baseName)
}
