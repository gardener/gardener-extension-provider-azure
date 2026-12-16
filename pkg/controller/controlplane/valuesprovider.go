// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Masterminds/semver/v3"
	extensionscontroller "github.com/gardener/gardener/extensions/pkg/controller"
	"github.com/gardener/gardener/extensions/pkg/controller/controlplane/genericactuator"
	extensionssecretmanager "github.com/gardener/gardener/extensions/pkg/util/secret/manager"
	gardencorev1beta1helper "github.com/gardener/gardener/pkg/api/core/v1beta1/helper"
	"github.com/gardener/gardener/pkg/apis/core/v1beta1"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	securityv1alpha1constants "github.com/gardener/gardener/pkg/apis/security/v1alpha1/constants"
	"github.com/gardener/gardener/pkg/utils"
	"github.com/gardener/gardener/pkg/utils/chart"
	gutil "github.com/gardener/gardener/pkg/utils/gardener"
	kutil "github.com/gardener/gardener/pkg/utils/kubernetes"
	secretutils "github.com/gardener/gardener/pkg/utils/secrets"
	secretsmanager "github.com/gardener/gardener/pkg/utils/secrets/manager"
	versionutils "github.com/gardener/gardener/pkg/utils/version"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	vpaautoscalingv1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/utils/ptr"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/yaml"

	"github.com/gardener/gardener-extension-provider-azure/charts"
	apisazure "github.com/gardener/gardener-extension-provider-azure/pkg/apis/azure"
	azureapihelper "github.com/gardener/gardener-extension-provider-azure/pkg/apis/azure/helper"
	"github.com/gardener/gardener-extension-provider-azure/pkg/azure"
	azureclient "github.com/gardener/gardener-extension-provider-azure/pkg/azure/client"
	"github.com/gardener/gardener-extension-provider-azure/pkg/features"
)

// Object names

const (
	caNameControlPlane               = "ca-" + azure.Name + "-controlplane"
	cloudControllerManagerServerName = azure.CloudControllerManagerName + "-server"
	workloadIdentityTokenFile        = "/var/run/secrets/gardener.cloud/workload-identity/token" // #nosec G101 -- Fixed path to the workload identity token file, not a credential.
)

type azureCredentials struct {
	AADClientID                           string `json:"aadClientId"`
	AADClientSecret                       string `json:"aadClientSecret,omitempty"`
	AADFederatedTokenFile                 string `json:"aadFederatedTokenFile,omitempty"`
	UseFederatedWorkloadIdentityExtension bool   `json:"useFederatedWorkloadIdentityExtension,omitempty"`
}

type azureSubscriptionInfo struct {
	TenantID       string `json:"tenantId"`
	SubscriptionID string `json:"subscriptionId"`
}

type kubeletACRConfig struct {
	Cloud                       string `json:"cloud"`
	TenantID                    string `json:"tenantId"`
	SubscriptionID              string `json:"subscriptionId"`
	AADClientID                 string `json:"aadClientId"`
	AADClientSecret             string `json:"aadClientSecret"`
	UseManagedIdentityExtension bool   `json:"useManagedIdentityExtension"`
	UserAssignedIdentityID      string `json:"userAssignedIdentityID"`
	UseInstanceMetadata         bool   `json:"useInstanceMetadata"`
}

func secretConfigsFunc(namespace string) []extensionssecretmanager.SecretConfigWithOptions {
	return []extensionssecretmanager.SecretConfigWithOptions{
		{
			Config: &secretutils.CertificateSecretConfig{
				Name:       caNameControlPlane,
				CommonName: caNameControlPlane,
				CertType:   secretutils.CACert,
			},
			Options: []secretsmanager.GenerateOption{secretsmanager.Persist()},
		},
		{
			Config: &secretutils.CertificateSecretConfig{
				Name:                        cloudControllerManagerServerName,
				CommonName:                  azure.CloudControllerManagerName,
				DNSNames:                    kutil.DNSNamesForService(azure.CloudControllerManagerName, namespace),
				CertType:                    secretutils.ServerCert,
				SkipPublishingCACertificate: true,
			},
			Options: []secretsmanager.GenerateOption{secretsmanager.SignedByCA(caNameControlPlane)},
		}}
}

func shootAccessSecretsFunc(namespace string) []*gutil.AccessSecret {
	return []*gutil.AccessSecret{
		gutil.NewShootAccessSecret(azure.CloudControllerManagerName, namespace),
		gutil.NewShootAccessSecret(azure.CSIControllerDiskName, namespace),
		gutil.NewShootAccessSecret(azure.CSIControllerFileName, namespace),
		gutil.NewShootAccessSecret(azure.CSIProvisionerName, namespace),
		gutil.NewShootAccessSecret(azure.CSIAttacherName, namespace),
		gutil.NewShootAccessSecret(azure.CSISnapshotterName, namespace),
		gutil.NewShootAccessSecret(azure.CSIResizerName, namespace),
		gutil.NewShootAccessSecret(azure.CSISnapshotControllerName, namespace),
		gutil.NewShootAccessSecret(azure.RemedyControllerName, namespace),
	}
}

var (
	configChart = &chart.Chart{
		Name:       "cloud-provider-config",
		EmbeddedFS: charts.InternalChart,
		Path:       filepath.Join(charts.InternalChartsPath, "cloud-provider-config"),
		Objects: []*chart.Object{
			{
				Type: &corev1.Secret{},
				Name: azure.CloudProviderConfigName,
			},
			{
				Type: &corev1.Secret{},
				Name: azure.CloudProviderDiskConfigName,
			},
		},
	}

	controlPlaneChart = &chart.Chart{
		Name:       "seed-controlplane",
		EmbeddedFS: charts.InternalChart,
		Path:       filepath.Join(charts.InternalChartsPath, "seed-controlplane"),
		SubCharts: []*chart.Chart{
			{
				Name:   azure.CloudControllerManagerName,
				Images: []string{azure.CloudControllerManagerImageName},
				Objects: []*chart.Object{
					{Type: &corev1.Service{}, Name: azure.CloudControllerManagerName},
					{Type: &appsv1.Deployment{}, Name: azure.CloudControllerManagerName},
					{Type: &monitoringv1.ServiceMonitor{}, Name: "shoot-cloud-controller-manager"},
					{Type: &monitoringv1.PrometheusRule{}, Name: "shoot-cloud-controller-manager"},
					{Type: &vpaautoscalingv1.VerticalPodAutoscaler{}, Name: azure.CloudControllerManagerName + "-vpa"},
				},
			},
			{
				Name: azure.CSIControllerName,
				Images: []string{
					azure.CSIDriverDiskImageName,
					azure.CSIDriverFileImageName,
					azure.CSIProvisionerImageName,
					azure.CSIAttacherImageName,
					azure.CSISnapshotterImageName,
					azure.CSIResizerImageName,
					azure.CSILivenessProbeImageName,
					azure.CSISnapshotControllerImageName,
				},
				Objects: []*chart.Object{
					// csi-driver-controllers
					{Type: &appsv1.Deployment{}, Name: azure.CSIControllerDiskName},
					{Type: &appsv1.Deployment{}, Name: azure.CSIControllerFileName},
					{Type: &vpaautoscalingv1.VerticalPodAutoscaler{}, Name: azure.CSIControllerDiskName + "-vpa"},
					{Type: &vpaautoscalingv1.VerticalPodAutoscaler{}, Name: azure.CSIControllerFileName + "-vpa"},
					// csi-snapshot-controller
					{Type: &appsv1.Deployment{}, Name: azure.CSISnapshotControllerName},
					{Type: &vpaautoscalingv1.VerticalPodAutoscaler{}, Name: azure.CSISnapshotControllerName + "-vpa"},
				},
			},
			{
				Name:   azure.RemedyControllerName,
				Images: []string{azure.RemedyControllerImageName},
				Objects: []*chart.Object{
					{Type: &appsv1.Deployment{}, Name: azure.RemedyControllerName},
					{Type: &corev1.ConfigMap{}, Name: azure.RemedyControllerName + "-config"},
					{Type: &vpaautoscalingv1.VerticalPodAutoscaler{}, Name: azure.RemedyControllerName + "-vpa"},
					{Type: &rbacv1.Role{}, Name: azure.RemedyControllerName},
					{Type: &rbacv1.RoleBinding{}, Name: azure.RemedyControllerName},
					{Type: &corev1.ServiceAccount{}, Name: azure.RemedyControllerName},
				},
			},
		},
	}

	controlPlaneShootChart = &chart.Chart{
		Name:       "shoot-system-components",
		EmbeddedFS: charts.InternalChart,
		Path:       filepath.Join(charts.InternalChartsPath, "shoot-system-components"),
		SubCharts: []*chart.Chart{
			{
				Name: "allow-egress",
				Objects: []*chart.Object{
					{Type: &corev1.Service{}, Name: "allow-udp-egress"},
					{Type: &corev1.Service{}, Name: "allow-tcp-egress"},
				},
			},
			{
				Name: azure.CloudControllerManagerName,
				Images: []string{
					azure.CloudNodeManagerImageName,
				},
				Objects: []*chart.Object{
					{Type: &rbacv1.ClusterRole{}, Name: "system:controller:cloud-node-controller"},
					{Type: &rbacv1.ClusterRoleBinding{}, Name: "system:controller:cloud-node-controller"},
				},
			},
			{
				Name: azure.CSINodeName,
				Images: []string{
					azure.CSIDriverDiskImageName,
					azure.CSIDriverFileImageName,
					azure.CSINodeDriverRegistrarImageName,
					azure.CSILivenessProbeImageName,
				},
				Objects: []*chart.Object{
					// csi-driver
					{Type: &corev1.ConfigMap{}, Name: azure.CloudProviderDiskConfigName},
					{Type: &corev1.ServiceAccount{}, Name: azure.CSINodeDiskName},
					{Type: &corev1.ServiceAccount{}, Name: azure.CSINodeFileName},
					{Type: &appsv1.DaemonSet{}, Name: azure.CSINodeDiskName},
					{Type: &appsv1.DaemonSet{}, Name: azure.CSINodeFileName},
					{Type: &storagev1.CSIDriver{}, Name: "disk.csi.azure.com"},
					{Type: &storagev1.CSIDriver{}, Name: "file.csi.azure.com"},
					{Type: &rbacv1.ClusterRole{}, Name: azure.UsernamePrefix + azure.CSIDriverName},
					{Type: &rbacv1.ClusterRoleBinding{}, Name: azure.UsernamePrefix + azure.CSIDriverName},
					{Type: &rbacv1.ClusterRole{}, Name: azure.UsernamePrefix + azure.CSIControllerFileName},
					{Type: &rbacv1.ClusterRoleBinding{}, Name: azure.UsernamePrefix + azure.CSIControllerFileName},
					// csi-provisioner
					{Type: &rbacv1.ClusterRole{}, Name: azure.UsernamePrefix + azure.CSIProvisionerName},
					{Type: &rbacv1.ClusterRoleBinding{}, Name: azure.UsernamePrefix + azure.CSIProvisionerName},
					{Type: &rbacv1.Role{}, Name: azure.UsernamePrefix + azure.CSIProvisionerName},
					{Type: &rbacv1.RoleBinding{}, Name: azure.UsernamePrefix + azure.CSIProvisionerName},
					// csi-attacher
					{Type: &rbacv1.ClusterRole{}, Name: azure.UsernamePrefix + azure.CSIAttacherName},
					{Type: &rbacv1.ClusterRoleBinding{}, Name: azure.UsernamePrefix + azure.CSIAttacherName},
					{Type: &rbacv1.Role{}, Name: azure.UsernamePrefix + azure.CSIAttacherName},
					{Type: &rbacv1.RoleBinding{}, Name: azure.UsernamePrefix + azure.CSIAttacherName},
					// csi-snapshotter
					{Type: &rbacv1.ClusterRole{}, Name: azure.UsernamePrefix + azure.CSISnapshotterName},
					{Type: &rbacv1.ClusterRoleBinding{}, Name: azure.UsernamePrefix + azure.CSISnapshotterName},
					{Type: &rbacv1.Role{}, Name: azure.UsernamePrefix + azure.CSISnapshotterName},
					{Type: &rbacv1.RoleBinding{}, Name: azure.UsernamePrefix + azure.CSISnapshotterName},
					// csi-snapshot-controller
					{Type: &rbacv1.ClusterRole{}, Name: azure.UsernamePrefix + azure.CSISnapshotControllerName},
					{Type: &rbacv1.ClusterRoleBinding{}, Name: azure.UsernamePrefix + azure.CSISnapshotControllerName},
					{Type: &rbacv1.Role{}, Name: azure.UsernamePrefix + azure.CSISnapshotControllerName},
					{Type: &rbacv1.RoleBinding{}, Name: azure.UsernamePrefix + azure.CSISnapshotControllerName},
					// csi-resizer
					{Type: &rbacv1.ClusterRole{}, Name: azure.UsernamePrefix + azure.CSIResizerName},
					{Type: &rbacv1.ClusterRoleBinding{}, Name: azure.UsernamePrefix + azure.CSIResizerName},
					{Type: &rbacv1.Role{}, Name: azure.UsernamePrefix + azure.CSIResizerName},
					{Type: &rbacv1.RoleBinding{}, Name: azure.UsernamePrefix + azure.CSIResizerName},
				},
			},
			{
				Name: azure.RemedyControllerName,
				Objects: []*chart.Object{
					{Type: &rbacv1.ClusterRole{}, Name: azure.UsernamePrefix + azure.RemedyControllerName},
					{Type: &rbacv1.ClusterRoleBinding{}, Name: azure.UsernamePrefix + azure.RemedyControllerName},
				},
			},
		},
	}

	controlPlaneShootCRDsChart = &chart.Chart{
		Name:       "shoot-crds",
		EmbeddedFS: charts.InternalChart,
		Path:       filepath.Join(charts.InternalChartsPath, "shoot-crds"),
		SubCharts: []*chart.Chart{
			{
				Name: "volumesnapshots",
				Objects: []*chart.Object{
					{Type: &apiextensionsv1.CustomResourceDefinition{}, Name: "volumesnapshotclasses.snapshot.storage.k8s.io"},
					{Type: &apiextensionsv1.CustomResourceDefinition{}, Name: "volumesnapshotcontents.snapshot.storage.k8s.io"},
					{Type: &apiextensionsv1.CustomResourceDefinition{}, Name: "volumesnapshots.snapshot.storage.k8s.io"},
				},
			},
		},
	}

	storageClassChart = &chart.Chart{
		Name:       "shoot-storageclasses",
		EmbeddedFS: charts.InternalChart,
		Path:       filepath.Join(charts.InternalChartsPath, "shoot-storageclasses"),
	}
)

// NewValuesProvider creates a new ValuesProvider for the generic actuator.
func NewValuesProvider(mgr manager.Manager) genericactuator.ValuesProvider {
	return &valuesProvider{
		client:  mgr.GetClient(),
		decoder: serializer.NewCodecFactory(mgr.GetScheme(), serializer.EnableStrict).UniversalDecoder(),
	}
}

// valuesProvider is a ValuesProvider that provides azure-specific values for the 2 charts applied by the generic actuator.
type valuesProvider struct {
	genericactuator.NoopValuesProvider
	client  k8sclient.Client
	decoder runtime.Decoder
}

// GetConfigChartValues returns the values for the config chart applied by the generic actuator.
func (vp *valuesProvider) GetConfigChartValues(ctx context.Context, cp *extensionsv1alpha1.ControlPlane, cluster *extensionscontroller.Cluster) (map[string]interface{}, error) {
	// Decode providerConfig
	cpConfig := &apisazure.ControlPlaneConfig{}
	if cp.Spec.ProviderConfig != nil {
		if _, _, err := vp.decoder.Decode(cp.Spec.ProviderConfig.Raw, nil, cpConfig); err != nil {
			return nil, fmt.Errorf("could not decode providerConfig of controlplane '%s': %w", k8sclient.ObjectKeyFromObject(cp), err)
		}
	}

	// Decode infrastructureProviderStatus
	var (
		infraStatus = &apisazure.InfrastructureStatus{}
		err         error
	)
	if cp.Spec.InfrastructureProviderStatus != nil {
		if infraStatus, err = azureapihelper.InfrastructureStatusFromRaw(cp.Spec.InfrastructureProviderStatus); err != nil {
			return nil, fmt.Errorf("could not decode infrastructureProviderStatus of controlplane '%s': %w", k8sclient.ObjectKeyFromObject(cp), err)
		}
	}

	// Get client auth
	auth, _, err := azureclient.GetClientAuthData(ctx, vp.client, cp.Spec.SecretRef, false)
	if err != nil {
		return nil, fmt.Errorf("could not get service account from secret '%s/%s': %w", cp.Spec.SecretRef.Namespace, cp.Spec.SecretRef.Name, err)
	}

	// Check if the configmap for the acr access need to be removed.
	if infraStatus.Identity == nil || !infraStatus.Identity.ACRAccess {
		if err := vp.removeAcrConfig(ctx, cp.Namespace); err != nil {
			return nil, fmt.Errorf("could not remove acr config map: %w", err)
		}
	}

	// Get config chart values
	return getConfigChartValues(infraStatus, cp, cluster, auth)
}

// GetControlPlaneChartValues returns the values for the control plane chart applied by the generic actuator.
func (vp *valuesProvider) GetControlPlaneChartValues(
	ctx context.Context,
	cp *extensionsv1alpha1.ControlPlane,
	cluster *extensionscontroller.Cluster,
	secretsReader secretsmanager.Reader,
	checksums map[string]string,
	scaledDown bool,
) (map[string]interface{}, error) {
	// Decode providerConfig
	cpConfig := &apisazure.ControlPlaneConfig{}
	if cp.Spec.ProviderConfig != nil {
		if _, _, err := vp.decoder.Decode(cp.Spec.ProviderConfig.Raw, nil, cpConfig); err != nil {
			return nil, fmt.Errorf("could not decode providerConfig of controlplane '%s': %w", k8sclient.ObjectKeyFromObject(cp), err)
		}
	}
	cpConfigSecret := &corev1.Secret{}
	if err := vp.client.Get(ctx, k8sclient.ObjectKey{Namespace: cp.Namespace, Name: azure.CloudProviderConfigName}, cpConfigSecret); err != nil {
		return nil, err
	}
	checksums[azure.CloudProviderConfigName] = utils.ComputeChecksum(cpConfigSecret.Data)

	// Decode infrastructureProviderStatus
	var (
		infraStatus = &apisazure.InfrastructureStatus{}
		err         error
	)
	if cp.Spec.InfrastructureProviderStatus != nil {
		if infraStatus, err = azureapihelper.InfrastructureStatusFromRaw(cp.Spec.InfrastructureProviderStatus); err != nil {
			return nil, fmt.Errorf("could not decode infrastructureProviderStatus of controlplane '%s': %w", k8sclient.ObjectKeyFromObject(cp), err)
		}
	}

	// TODO(AndreasBurger): rm in future release.
	if err := cleanupSeedLegacyCSISnapshotValidation(ctx, vp.client, cp.Namespace); err != nil {
		return nil, err
	}

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: cp.Spec.SecretRef.Name, Namespace: cp.Spec.SecretRef.Namespace}}
	if err := vp.client.Get(ctx, k8sclient.ObjectKeyFromObject(secret), secret); err != nil {
		return nil, fmt.Errorf("failed getting controlplane secret: %w", err)
	}
	var useWorkloadIdentity bool
	if secret.Labels != nil && secret.Labels[securityv1alpha1constants.LabelPurpose] == securityv1alpha1constants.LabelPurposeWorkloadIdentityTokenRequestor {
		useWorkloadIdentity = true
	}

	return getControlPlaneChartValues(cpConfig, cp, cluster, secretsReader, checksums, scaledDown, infraStatus, useWorkloadIdentity)
}

// GetControlPlaneShootChartValues returns the values for the control plane shoot chart applied by the generic actuator.
func (vp *valuesProvider) GetControlPlaneShootChartValues(
	ctx context.Context,
	cp *extensionsv1alpha1.ControlPlane,
	cluster *extensionscontroller.Cluster,
	_ secretsmanager.Reader,
	_ map[string]string,
) (map[string]interface{}, error) {
	return getControlPlaneShootChartValues(ctx, cp, cluster, vp.client)
}

// GetControlPlaneShootCRDsChartValues returns the values for the control plane shoot CRDs chart applied by the generic actuator.
func (vp *valuesProvider) GetControlPlaneShootCRDsChartValues(
	_ context.Context,
	_ *extensionsv1alpha1.ControlPlane,
	_ *extensionscontroller.Cluster,
) (map[string]interface{}, error) {
	return map[string]interface{}{
		"volumesnapshots": map[string]interface{}{
			"enabled": true,
		},
	}, nil
}

// GetStorageClassesChartValues returns the values for the storage classes chart applied by the generic actuator.
func (vp *valuesProvider) GetStorageClassesChartValues(
	_ context.Context,
	cp *extensionsv1alpha1.ControlPlane,
	_ *extensionscontroller.Cluster,
) (map[string]interface{}, error) {
	// Decode providerConfig
	cpConfig := &apisazure.ControlPlaneConfig{}
	if cp.Spec.ProviderConfig != nil {
		if _, _, err := vp.decoder.Decode(cp.Spec.ProviderConfig.Raw, nil, cpConfig); err != nil {
			return nil, fmt.Errorf("could not decode providerConfig of controlplane '%s': %w", k8sclient.ObjectKeyFromObject(cp), err)
		}
	}

	values := map[string]interface{}{}
	if cpConfig.Storage != nil {
		values["managedDefaultStorageClass"] = ptr.Deref(cpConfig.Storage.ManagedDefaultStorageClass, true)
		values["managedDefaultVolumeSnapshotClass"] = ptr.Deref(cpConfig.Storage.ManagedDefaultVolumeSnapshotClass, true)
	}

	return values, nil
}

func (vp *valuesProvider) removeAcrConfig(ctx context.Context, namespace string) error {
	cm := corev1.ConfigMap{}
	cm.SetName(azure.CloudProviderAcrConfigName)
	cm.SetNamespace(namespace)
	return k8sclient.IgnoreNotFound(vp.client.Delete(ctx, &cm))
}

// getConfigChartValues collects and returns the configuration chart values.
func getConfigChartValues(infraStatus *apisazure.InfrastructureStatus, cp *extensionsv1alpha1.ControlPlane, cluster *extensionscontroller.Cluster, ca *azureclient.ClientAuth) (map[string]interface{}, error) {
	names, err := getInfraNames(infraStatus)
	if err != nil {
		return nil, fmt.Errorf("could not determine subnet, route table or security group name from infrastructureStatus of controlplane '%s': %w", k8sclient.ObjectKeyFromObject(cp), err)
	}

	var maxNodes int32
	for _, worker := range cluster.Shoot.Spec.Provider.Workers {
		maxNodes = maxNodes + worker.Maximum
	}

	var useWorkloadIdentity = false
	if ca.TokenRetriever != nil {
		useWorkloadIdentity = true
	}

	credentials := azureCredentials{AADClientID: ca.ClientID}
	if useWorkloadIdentity {
		credentials.AADFederatedTokenFile = workloadIdentityTokenFile
		credentials.UseFederatedWorkloadIdentityExtension = true
	} else {
		credentials.AADClientSecret = ca.ClientSecret
	}
	credentialsYAML, err := yaml.Marshal(credentials)
	if err != nil {
		return nil, fmt.Errorf("could not marshal Azure credentials: %w", err)
	}

	subscriptionInfoYAML, err := yaml.Marshal(azureSubscriptionInfo{
		TenantID:       ca.TenantID,
		SubscriptionID: ca.SubscriptionID,
	})
	if err != nil {
		return nil, fmt.Errorf("could not marshal Azure subscription information: %w", err)
	}

	// Collect config chart values.
	values := map[string]interface{}{
		"azureCredentials":      string(credentialsYAML),
		"azureSubscriptionInfo": string(subscriptionInfoYAML),
		"resourceGroup":         infraStatus.ResourceGroup.Name,
		"vnetName":              infraStatus.Networks.VNet.Name,
		"subnetName":            names.subnetName,
		"routeTableName":        names.routeTableName,
		"securityGroupName":     names.securityGroupName,
		"region":                cp.Spec.Region,
		"maxNodes":              maxNodes,
	}

	cloudConfiguration, err := azureclient.CloudConfiguration(nil, &cluster.Shoot.Spec.Region)
	if err != nil {
		return nil, err
	}

	cloud := cloudInstanceName(*cloudConfiguration)
	values["cloud"] = cloud

	if infraStatus.Networks.VNet.ResourceGroup != nil {
		values["vnetResourceGroup"] = *infraStatus.Networks.VNet.ResourceGroup
	}

	// BYO-subnet mode: emit foreign-RG overrides and disable outbound SNAT on any LB rules the CCM
	// creates so the SLB frontend does not become an accidental egress path.
	if names.routeTableResourceGroup != "" {
		values["routeTableResourceGroup"] = names.routeTableResourceGroup
	}
	if names.securityGroupResourceGroup != "" {
		values["securityGroupResourceGroup"] = names.securityGroupResourceGroup
	}
	if infraStatus.Networks.OutboundAccessType == apisazure.OutboundAccessTypeUserManaged {
		values["disableOutboundSNAT"] = true
	}

	if infraStatus.Identity != nil && infraStatus.Identity.ACRAccess {
		kubeletACRConfigYAML, err := yaml.Marshal(kubeletACRConfig{
			Cloud:                       cloud,
			TenantID:                    ca.TenantID,
			SubscriptionID:              ca.SubscriptionID,
			AADClientID:                 "msi",
			AADClientSecret:             "msi",
			UseManagedIdentityExtension: true,
			UserAssignedIdentityID:      infraStatus.Identity.ClientID,
			UseInstanceMetadata:         true,
		})
		if err != nil {
			return nil, fmt.Errorf("could not marshal kubelet ACR configuration: %w", err)
		}
		values["kubeletACRConfig"] = string(kubeletACRConfigYAML)
	}

	return appendMachineSetValues(values, infraStatus), nil
}

func cloudInstanceName(cloudConfiguration apisazure.CloudConfiguration) string {
	switch cloudConfiguration.Name {
	case apisazure.AzureChinaCloudName:
		return "AZURECHINACLOUD"
	case apisazure.AzureGovCloudName:
		return "AZUREUSGOVERNMENT"
	default:
		return "AZUREPUBLICCLOUD"
	}
}

func appendMachineSetValues(values map[string]interface{}, infraStatus *apisazure.InfrastructureStatus) map[string]interface{} {
	values["vmType"] = "standard"
	if azureapihelper.IsVmoRequired(infraStatus) {
		values["vmType"] = "vmss"
		return values
	}

	return values
}

// infraNames captures the identifiers that need to be threaded into azure.json. Route table and
// security group carry an optional resource group; a non-empty resource group is emitted only when
// the resource lives in a foreign RG (BYO-subnet mode).
type infraNames struct {
	subnetName                 string
	routeTableName             string
	routeTableResourceGroup    string
	securityGroupName          string
	securityGroupResourceGroup string
}

// getInfraNames determines the subnet, route table and security group names (and, in BYO-subnet
// mode, the foreign resource groups that host them) from the given infrastructure status.
func getInfraNames(infraStatus *apisazure.InfrastructureStatus) (infraNames, error) {
	names := infraNames{}
	_, nodesSubnet, err := azureapihelper.FindSubnetByPurposeAndZone(infraStatus.Networks.Subnets, apisazure.PurposeNodes, nil)
	if err != nil {
		return names, fmt.Errorf("could not determine subnet for purpose 'nodes': %w", err)
	}
	names.subnetName = nodesSubnet.Name

	nodesSecurityGroup, err := azureapihelper.FindSecurityGroupByPurpose(infraStatus.SecurityGroups, apisazure.PurposeNodes)
	if err != nil {
		return names, fmt.Errorf("could not determine security group for purpose 'nodes': %w", err)
	}
	names.securityGroupName = nodesSecurityGroup.Name
	if nodesSecurityGroup.ResourceGroup != nil {
		names.securityGroupResourceGroup = *nodesSecurityGroup.ResourceGroup
	}

	// Route table is optional in BYO-subnet mode when the shoot uses an overlay CNI (the seed CCM's
	// route controller is disabled in that case, so no per-node routes need to be written). Only
	// fail if we are not in that mode and the RT is missing.
	nodesRouteTable, rtErr := azureapihelper.FindRouteTableByPurpose(infraStatus.RouteTables, apisazure.PurposeNodes)
	if rtErr == nil {
		names.routeTableName = nodesRouteTable.Name
		if nodesRouteTable.ResourceGroup != nil {
			names.routeTableResourceGroup = *nodesRouteTable.ResourceGroup
		}
	} else if infraStatus.Networks.OutboundAccessType != apisazure.OutboundAccessTypeUserManaged {
		return names, fmt.Errorf("could not determine route table for purpose 'nodes': %w", rtErr)
	}

	return names, nil
}

// getControlPlaneChartValues collects and returns the control plane chart values.
func getControlPlaneChartValues(
	cpConfig *apisazure.ControlPlaneConfig,
	cp *extensionsv1alpha1.ControlPlane,
	cluster *extensionscontroller.Cluster,
	secretsReader secretsmanager.Reader,
	checksums map[string]string,
	scaledDown bool,
	infraStatus *apisazure.InfrastructureStatus,
	useWorkloadIdentity bool,
) (
	map[string]interface{},
	error,
) {
	ccm, err := getCCMChartValues(cpConfig, cp, cluster, secretsReader, checksums, scaledDown, useWorkloadIdentity)
	if err != nil {
		return nil, err
	}

	csi, err := getCSIControllerChartValues(cluster, scaledDown, infraStatus, checksums, useWorkloadIdentity)
	if err != nil {
		return nil, err
	}

	remedy := getRemedyControllerChartValues(cluster, checksums, scaledDown, useWorkloadIdentity)

	return map[string]interface{}{
		"global": map[string]interface{}{
			"genericTokenKubeconfigSecretName": extensionscontroller.GenericTokenKubeconfigSecretNameFromCluster(cluster),
		},
		azure.CloudControllerManagerName: ccm,
		azure.CSIControllerName:          csi,
		azure.RemedyControllerName:       remedy,
	}, nil
}

// getCCMChartValues collects and returns the CCM chart values.
func getCCMChartValues(
	cpConfig *apisazure.ControlPlaneConfig,
	cp *extensionsv1alpha1.ControlPlane,
	cluster *extensionscontroller.Cluster,
	secretsReader secretsmanager.Reader,
	checksums map[string]string,
	scaledDown bool,
	useWorkloadIdentity bool,
) (map[string]interface{}, error) {
	serverSecret, found := secretsReader.Get(cloudControllerManagerServerName)
	if !found {
		return nil, fmt.Errorf("secret %q not found", cloudControllerManagerServerName)
	}

	values := map[string]interface{}{
		"enabled":     true,
		"replicas":    extensionscontroller.GetControlPlaneReplicas(cluster, scaledDown, 1),
		"clusterName": cp.Namespace,
		"podNetwork":  strings.Join(extensionscontroller.GetPodNetwork(cluster), ","),
		"podAnnotations": map[string]interface{}{
			"checksum/secret-" + v1beta1constants.SecretNameCloudProvider: checksums[v1beta1constants.SecretNameCloudProvider],
			"checksum/secret-" + azure.CloudProviderConfigName:            checksums[azure.CloudProviderConfigName],
		},
		"podLabels": map[string]interface{}{
			v1beta1constants.LabelPodMaintenanceRestart: "true",
		},
		"tlsCipherSuites": kutil.TLSCipherSuites,
		"secrets": map[string]interface{}{
			"server": serverSecret.Name,
		},
		"useWorkloadIdentity": useWorkloadIdentity,
	}

	if cpConfig.CloudControllerManager != nil {
		values["featureGates"] = cpConfig.CloudControllerManager.FeatureGates
	}

	// Derive the CCM route-controller flag from the shoot's networking overlay setting. Overlay
	// CNIs (Cilium with VXLAN or Geneve) encapsulate pod-to-pod traffic at the node level
	// and do not need per-node pod-CIDR routes in the underlying VNet, so `--configure-cloud-routes`
	// can be turned off. This matches provider-gcp's behavior and is orthogonal to BYO subnet.
	overlayEnabled, err := azureapihelper.IsOverlayEnabled(cluster.Shoot.Spec.Networking)
	if err != nil {
		return nil, err
	}
	values["configureCloudRoutes"] = !overlayEnabled

	return values, nil
}

// getCSIControllerChartValues collects and returns the CSIController chart values.
func getCSIControllerChartValues(
	cluster *extensionscontroller.Cluster,
	scaledDown bool,
	infraStatus *apisazure.InfrastructureStatus,
	checksums map[string]string,
	useWorkloadIdentity bool,
) (map[string]any, error) {
	values := map[string]any{
		"enabled": true,
		"podAnnotations": map[string]any{
			"checksum/secret-" + azure.CloudProviderConfigName: checksums[azure.CloudProviderConfigName],
		},
		"replicas": extensionscontroller.GetControlPlaneReplicas(cluster, scaledDown, 1),
		"csiSnapshotController": map[string]any{
			"replicas": extensionscontroller.GetControlPlaneReplicas(cluster, scaledDown, 1),
		},
		"useWorkloadIdentity": useWorkloadIdentity,
	}
	convertRWCachingModeForInTreePV, _ := strconv.ParseBool(cluster.Shoot.Annotations[azure.ShootDiskConvertRWCachingModeAnnotation])
	if convertRWCachingModeForInTreePV {
		values["diskConfig"] = map[string]any{
			"convertRWCachingModeForInTreePV": convertRWCachingModeForInTreePV,
		}
	}

	k8sVersion, err := semver.NewVersion(cluster.Shoot.Spec.Kubernetes.Version)
	if err != nil {
		return nil, err
	}
	if versionutils.ConstraintK8sLess134.Check(k8sVersion) {
		if azure.VolumeAttributesClassBetaEnabled(cluster.Shoot) {
			values["csiResizer"] = map[string]any{
				"featureGates": map[string]string{
					"VolumeAttributesClass": "true",
				},
			}
			values["csiProvisioner"] = map[string]any{
				"featureGates": map[string]string{
					"VolumeAttributesClass": "true",
				},
			}
		}
	}

	if azureapihelper.IsVmoRequired(infraStatus) {
		values["vmType"] = "vmss"
	} else {
		values["vmType"] = "standard"
	}

	return values, nil
}

// getRemedyControllerChartValues collects and returns the remedy controller chart values.
func getRemedyControllerChartValues(
	cluster *extensionscontroller.Cluster,
	checksums map[string]string,
	scaledDown bool,
	useWorkloadIdentity bool,
) map[string]interface{} {
	if features.ExtensionFeatureGate.Enabled(features.DisableRemedyController) {
		return map[string]interface{}{"enabled": true, "replicas": 0}
	}

	// disable remedy controller for the shoot by annotation. In this case, only set the replicas to 0.
	disableRemedyController := cluster.Shoot.Annotations[azure.DisableRemedyControllerAnnotation] == "true"
	if disableRemedyController {
		return map[string]interface{}{"enabled": true, "replicas": 0}
	}
	return map[string]interface{}{
		"enabled":  true,
		"replicas": extensionscontroller.GetControlPlaneReplicas(cluster, scaledDown, 1),
		"podAnnotations": map[string]interface{}{
			"checksum/secret-" + azure.CloudProviderConfigName: checksums[azure.CloudProviderConfigName],
		},
		"useWorkloadIdentity": useWorkloadIdentity,
	}
}

// getControlPlaneShootChartValues collects and returns the control plane shoot chart values.
func getControlPlaneShootChartValues(
	ctx context.Context,
	cp *extensionsv1alpha1.ControlPlane,
	cluster *extensionscontroller.Cluster,
	client k8sclient.Client,
) (
	map[string]interface{},
	error,
) {
	var (
		infraStatus                     = &apisazure.InfrastructureStatus{}
		cloudProviderDiskConfig         string
		cloudProviderDiskConfigChecksum string
		err                             error
	)
	if cp.Spec.InfrastructureProviderStatus != nil {
		if infraStatus, err = azureapihelper.InfrastructureStatusFromRaw(cp.Spec.InfrastructureProviderStatus); err != nil {
			return nil, fmt.Errorf("could not decode infrastructureProviderStatus of controlplane '%s': %w", k8sclient.ObjectKeyFromObject(cp), err)
		}
	}

	secret := &corev1.Secret{}
	if err := client.Get(ctx, k8sclient.ObjectKey{Namespace: cp.Namespace, Name: azure.CloudProviderDiskConfigName}, secret); err != nil {
		return nil, err
	}

	cloudProviderDiskConfig = string(secret.Data[azure.CloudProviderConfigMapKey])
	cloudProviderDiskConfigChecksum = utils.ComputeChecksum(secret.Data)

	disableRemedyController := cluster.Shoot.Annotations[azure.DisableRemedyControllerAnnotation] == "true" ||
		features.ExtensionFeatureGate.Enabled(features.DisableRemedyController)

	// Keep cloud-node-manager's --wait-routes flag aligned with the seed CCM's --configure-cloud-routes.
	// Both are derived from the shoot's overlay networking setting (see getCCMChartValues); if they
	// disagree, nodes hang waiting for routes that never arrive.
	overlayEnabled, err := azureapihelper.IsOverlayEnabled(cluster.Shoot.Spec.Networking)
	if err != nil {
		return nil, err
	}
	configureCloudRoutes := !overlayEnabled

	driver := map[string]interface{}{}
	if value, ok := cluster.Shoot.Annotations[azure.VolumeAttachLimit]; ok {
		driver["volumeAttachLimit"] = value
	}
	if value, ok := cluster.Shoot.Annotations[azure.ReservedVolumeAttachments]; ok {
		driver["reservedDataDiskSlotNum"] = value
	}

	csiNodeConfig := map[string]interface{}{
		"enabled": true,
		"podAnnotations": map[string]interface{}{
			"checksum/configmap-" + azure.CloudProviderDiskConfigName: cloudProviderDiskConfigChecksum,
		},
		"cloudProviderConfig": cloudProviderDiskConfig,
	}

	if len(driver) != 0 {
		csiNodeConfig["driver"] = driver
	}

	// The allow-egress Services only exist to get outbound SNAT through the load balancer. Inbound traffic to them is
	// never needed, hence the inbound NSG rules created for them are restricted to the nodes CIDR instead of `Internet`.
	allowEgressConfig := map[string]interface{}{
		"enabled": deployAllowEgressChart(cluster.Shoot, infraStatus),
	}
	if cluster.Shoot.Spec.Networking != nil && cluster.Shoot.Spec.Networking.Nodes != nil {
		allowEgressConfig["nodesCIDR"] = *cluster.Shoot.Spec.Networking.Nodes
	}

	values := map[string]interface{}{
		// the allow-egress chart is enabled in all cases **except**:
		// - when the shoot is using AVSets due to using basic loadbalancers (see https://github.com/gardener/gardener-extension-provider-azure/issues/1).
		// - when the outbound connectivity is done via a NATGateway (currently meaning that all worker subnets have a NATGateway attached).
		azure.AllowEgressName: allowEgressConfig,
		azure.CloudControllerManagerName: map[string]interface{}{
			"enabled":              true,
			"vpaEnabled":           gardencorev1beta1helper.ShootWantsVerticalPodAutoscaler(cluster.Shoot),
			"configureCloudRoutes": configureCloudRoutes,
		},
		azure.CSINodeName: csiNodeConfig,
		azure.RemedyControllerName: map[string]interface{}{
			"enabled": !disableRemedyController,
		},
	}

	return values, err
}

func cleanupSeedLegacyCSISnapshotValidation(
	ctx context.Context,
	client k8sclient.Client,
	namespace string,
) error {
	if err := kutil.DeleteObjects(
		ctx,
		client,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: azure.CSISnapshotValidationName, Namespace: namespace}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: azure.CSISnapshotValidationName, Namespace: namespace}},
		&vpaautoscalingv1.VerticalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "csi-snapshot-webhook-vpa", Namespace: namespace}},
		&policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: azure.CSISnapshotValidationName, Namespace: namespace}},
	); err != nil {
		return fmt.Errorf("failed to delete legacy csi-snapshot-validation resources: %w", err)
	}

	return nil
}

func deployAllowEgressChart(shoot *v1beta1.Shoot, infraStatus *apisazure.InfrastructureStatus) bool {
	if v := shoot.GetAnnotations()[azure.ShootSkipAllowEgressDeployment]; v == "true" {
		return false
	}

	return (infraStatus.Zoned || azureapihelper.IsVmoRequired(infraStatus)) && infraStatus.Networks.OutboundAccessType == apisazure.OutboundAccessTypeLoadBalancer
}
