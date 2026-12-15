/*
Copyright 2026 Nutanix

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package services

import (
	"context"
	"fmt"

	dpModels "github.com/nutanix/ntnx-api-golang-clients/datapolicies-go-client/v4/models/datapolicies/v4/config"
	dpCommon "github.com/nutanix/ntnx-api-golang-clients/datapolicies-go-client/v4/models/dataprotection/v4/common"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	"github.com/nutanix-cloud-native/prism-go-client/converged"
	v4Converged "github.com/nutanix-cloud-native/prism-go-client/converged/v4"
	prismclientv3 "github.com/nutanix-cloud-native/prism-go-client/v3"
	v3models "github.com/nutanix-cloud-native/prism-go-client/v3/models"
)

// GetDomainManagerExtId returns the ExtId of the first Prism Central domain manager.
func GetDomainManagerExtId(ctx context.Context, client *v4Converged.Client) (string, error) {
	domainManagers, err := client.DomainManager.List(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to list domain managers: %w", err)
	}
	if len(domainManagers) == 0 {
		return "", fmt.Errorf("no domain managers found")
	}
	if domainManagers[0].ExtId == nil {
		return "", fmt.Errorf("domain manager has no ExtId")
	}
	return *domainManagers[0].ExtId, nil
}

// FindProtectionPolicyByName lists protection policies filtered by name and returns
// the exact name match, or nil when none exist.
func FindProtectionPolicyByName(ctx context.Context, client *v4Converged.Client, name string) (*dpModels.ProtectionPolicy, error) {
	policies, err := client.DataPolicies.ProtectionPolicies.List(
		ctx, converged.WithFilter(fmt.Sprintf("name eq '%s'", name)),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list protection policies: %w", err)
	}

	for i := range policies {
		if policies[i].Name != nil && *policies[i].Name == name {
			return &policies[i], nil
		}
	}
	return nil, nil
}

// FindRecoveryPlanByName lists recovery plans filtered by name and returns the
// exact name match, or nil when none exist.
func FindRecoveryPlanByName(ctx context.Context, v3Client prismclientv3.Service, name string) (*v3models.RecoveryPlanIntentResource, error) {
	resp, err := v3Client.ListAllRecoveryPlans(ctx, fmt.Sprintf("name==%s", name))
	if err != nil {
		return nil, fmt.Errorf("failed to list recovery plans: %w", err)
	}

	for _, rp := range resp.Entities {
		if rp.Spec != nil && rp.Spec.Name != nil && *rp.Spec.Name == name {
			return rp, nil
		}
	}
	return nil, nil
}

// BuildVHAProtectionPolicy builds a synchronous (RPO=0) bi-directional protection
// policy between the two Prism Elements, tagged with the given category ExtIds.
func BuildVHAProtectionPolicy(
	name, description, pcExtId string,
	peUUIDs, categoryExtIds []string,
) (*dpModels.ProtectionPolicy, error) {
	if len(peUUIDs) != 2 {
		return nil, fmt.Errorf("expected exactly 2 prism elements for the metro to create protection policy, got %d", len(peUUIDs))
	}

	subLoc0 := dpModels.NewNutanixCluster()
	subLoc0.ClusterExtIds = []string{peUUIDs[0]}
	loc0 := dpModels.NewReplicationLocation()
	loc0.Label = ptr.To("loc-0")
	loc0.DomainManagerExtId = ptr.To(pcExtId)
	loc0.IsPrimary = ptr.To(true)
	if err := loc0.SetReplicationSubLocation(*subLoc0); err != nil {
		return nil, fmt.Errorf("failed to set replication sub-location for loc-0: %w", err)
	}

	subLoc1 := dpModels.NewNutanixCluster()
	subLoc1.ClusterExtIds = []string{peUUIDs[1]}
	loc1 := dpModels.NewReplicationLocation()
	loc1.Label = ptr.To("loc-1")
	loc1.DomainManagerExtId = ptr.To(pcExtId)
	if err := loc1.SetReplicationSubLocation(*subLoc1); err != nil {
		return nil, fmt.Errorf("failed to set replication sub-location for loc-1: %w", err)
	}

	schedule0to1 := dpModels.NewSchedule()
	schedule0to1.RecoveryPointObjectiveTimeSeconds = ptr.To(0)
	schedule0to1.RecoveryPointType = dpCommon.RECOVERYPOINTTYPE_CRASH_CONSISTENT.Ref()

	schedule1to0 := dpModels.NewSchedule()
	schedule1to0.RecoveryPointObjectiveTimeSeconds = ptr.To(0)
	schedule1to0.RecoveryPointType = dpCommon.RECOVERYPOINTTYPE_CRASH_CONSISTENT.Ref()

	return &dpModels.ProtectionPolicy{
		Name:        ptr.To(name),
		Description: ptr.To(description),
		CategoryIds: categoryExtIds,
		ReplicationLocations: []dpModels.ReplicationLocation{
			*loc0,
			*loc1,
		},
		ReplicationConfigurations: []dpModels.ReplicationConfiguration{
			{
				SourceLocationLabel: ptr.To("loc-0"),
				RemoteLocationLabel: ptr.To("loc-1"),
				Schedule:            schedule0to1,
			},
			{
				SourceLocationLabel: ptr.To("loc-1"),
				RemoteLocationLabel: ptr.To("loc-0"),
				Schedule:            schedule1to0,
			},
		},
	}, nil
}

// VHARecoveryPlanNetworkMappings builds a single recovery plan's NetworkMappingList.
// One list entry is created per subnet index so every FD subnet is included in the
// same plan: subnet j of PE 0 maps to subnet j of PE 1.
func VHARecoveryPlanNetworkMappings(
	peUUIDs, peNames []string,
	subnetNames [][]string,
	azURL string,
) []*v3models.RecoveryPlanResourcesParametersNetworkMappingListItems0 {
	mappingCount := 1
	for _, names := range subnetNames {
		if len(names) > mappingCount {
			mappingCount = len(names)
		}
	}
	networkMappingList := make([]*v3models.RecoveryPlanResourcesParametersNetworkMappingListItems0, 0, mappingCount)
	for subnetIdx := 0; subnetIdx < mappingCount; subnetIdx++ {
		networkMappingAZList := make(
			[]*v3models.RecoveryPlanResourcesParametersNetworkMappingListItems0AvailabilityZoneNetworkMappingListItems0,
			0, len(peUUIDs),
		)
		for i := range peUUIDs {
			subnetName := ""
			if i < len(subnetNames) && subnetIdx < len(subnetNames[i]) {
				subnetName = subnetNames[i][subnetIdx]
			}
			networkMappingAZList = append(networkMappingAZList,
				&v3models.RecoveryPlanResourcesParametersNetworkMappingListItems0AvailabilityZoneNetworkMappingListItems0{
					AvailabilityZoneURL: ptr.To(azURL),
					ClusterReferenceList: []*v3models.ClusterReference{
						{Kind: "cluster", Name: peNames[i], UUID: ptr.To(peUUIDs[i])},
					},
					RecoveryNetwork: &v3models.RecoveryPlanNetwork{
						Name:       subnetName,
						SubnetList: []*v3models.RecoveryPlanSubnetConfig{},
					},
					RecoveryIPAssignmentList: []*v3models.RecoveryPlanVMIPAssignment{},
					TestIPAssignmentList:     []*v3models.RecoveryPlanVMIPAssignment{},
				},
			)
		}
		networkMappingList = append(networkMappingList, &v3models.RecoveryPlanResourcesParametersNetworkMappingListItems0{
			AvailabilityZoneNetworkMappingList: networkMappingAZList,
		})
	}
	return networkMappingList
}

// BuildVHARecoveryPlanIntentInput builds the v3 recovery plan create payload for a
// CAPX vHA domain movement group with the given primary Prism Element index.
func BuildVHARecoveryPlanIntentInput(
	rpName, description, categoryKey, categoryVal, azURL string,
	peUUIDs, peNames []string,
	subnetNames [][]string,
	primaryIndex int,
) *v3models.RecoveryPlanIntentInput {
	networkMappingList := VHARecoveryPlanNetworkMappings(peUUIDs, peNames, subnetNames, azURL)

	return &v3models.RecoveryPlanIntentInput{
		APIVersion: "3.1",
		Metadata: &v3models.RecoveryPlanMetadata{
			Kind: "recovery_plan",
		},
		Spec: &v3models.RecoveryPlan{
			Name:        ptr.To(rpName),
			Description: description,
			Resources: &v3models.RecoveryPlanResources{
				StageList: []*v3models.RecoveryPlanStage{
					{
						StageWork: &v3models.RecoveryPlanStageStageWork{
							RecoverEntities: &v3models.RecoverEntities{
								EntityInfoList: []*v3models.RecoverEntitiesEntityInfoListItems0{
									{
										Categories: map[string]string{
											categoryKey: categoryVal,
										},
										ScriptList:                []*v3models.RecoveryPlanScriptConfig{},
										VolumeGroupAttachmentList: []*v3models.RecoverEntitiesEntityInfoListItems0VolumeGroupAttachmentListItems0{},
									},
								},
							},
						},
						DelayTimeSecs: ptr.To(int64(0)),
					},
				},
				VolumeGroupRecoveryInfoList: []*v3models.RecoveryPlanVolumeGroupRecoveryInfo{
					{
						CategoryFilter: &v3models.CategoryFilter{
							Params: map[string][]string{
								categoryKey: {categoryVal},
							},
							Type:     ptr.To("CATEGORIES_MATCH_ANY"),
							KindList: []string{},
						},
						VolumeGroupConfigInfoList: []*v3models.RecoveryPlanVolumeGroupRecoveryInfoVolumeGroupConfigInfoListItems0{},
					},
				},
				Parameters: &v3models.RecoveryPlanResourcesParameters{
					PrimaryLocationIndex:     int64(primaryIndex),
					DataServiceIPMappingList: []*v3models.RecoveryPlanResourcesParametersDataServiceIPMappingListItems0{},
					FloatingIPAssignmentList: []*v3models.RecoveryPlanResourcesParametersFloatingIPAssignmentListItems0{},
					NetworkMappingList:       networkMappingList,
					WitnessConfigurationList: []*v3models.WitnessConfiguration{
						{
							WitnessAddress:             azURL,
							WitnessFailoverTimeoutSecs: 30,
						},
					},
					AvailabilityZoneList: []*v3models.AvailabilityZoneInformation{
						{
							AvailabilityZoneURL: ptr.To(azURL),
							ClusterReferenceList: []*v3models.ClusterReference{
								{Kind: "cluster", Name: peNames[0], UUID: ptr.To(peUUIDs[0])},
							},
						},
						{
							AvailabilityZoneURL: ptr.To(azURL),
							ClusterReferenceList: []*v3models.ClusterReference{
								{Kind: "cluster", Name: peNames[1], UUID: ptr.To(peUUIDs[1])},
							},
						},
					},
				},
			},
		},
	}
}

// PairVHADomainSubnetsByL2 pairs the two metro failure domains' subnets by L2
// network (network layer, VLAN ID/VNI and CIDR) via SubnetNetworkKeys. Prism
// names/UUIDs may differ between the two PEs, so subnets are matched on their L2
// key rather than by list position.
//
// Only subnets that have a matching peer on the other failure domain are kept.
// The returned slice is positionally aligned to failureDomains order:
// subnetNames[0][j] and subnetNames[1][j] describe the same L2 network on
// failureDomains[0] and failureDomains[1] respectively. It returns an error when
// no shared L2 network exists, since a metro vHA recovery plan requires at least
// one common network to map between the PEs.
func PairVHADomainSubnetsByL2(
	ctx context.Context,
	client *v4Converged.Client,
	failureDomains []*infrav1.NutanixFailureDomain,
) ([][]string, error) {
	if len(failureDomains) != 2 {
		return nil, fmt.Errorf("vHA domain requires a metro with exactly 2 failure domains, got %d", len(failureDomains))
	}
	fd0, fd1 := failureDomains[0], failureDomains[1]

	keys0, err := SubnetNetworkKeys(ctx, client, fd0.Spec.Subnets, fd0.Spec.PrismElementCluster)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve subnet network keys for failure domain %s: %w", fd0.Name, err)
	}
	keys1, err := SubnetNetworkKeys(ctx, client, fd1.Spec.Subnets, fd1.Spec.PrismElementCluster)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve subnet network keys for failure domain %s: %w", fd1.Name, err)
	}

	// Pair fd0's subnets against fd1's subnets by L2 key. Each fd1 subnet is
	// consumed at most once so duplicate L2 networks pair one-to-one.
	fd0Paired := make([]bool, len(keys0))
	fd1Used := make([]bool, len(keys1))
	names0 := make([]string, 0, len(keys0))
	names1 := make([]string, 0, len(keys0))
	for i, k0 := range keys0 {
		for j, k1 := range keys1 {
			if fd1Used[j] || k0 != k1 {
				continue
			}
			fd0Paired[i] = true
			fd1Used[j] = true
			names0 = append(names0, fd0.Spec.Subnets[i].String())
			names1 = append(names1, fd1.Spec.Subnets[j].String())
			break
		}
	}

	if len(names0) == 0 {
		return nil, fmt.Errorf(
			"vHA recovery plan requires the two failure domains to share at least one L2 network (layer, VLAN ID/VNI, CIDR): %s has %v, %s has %v",
			fd0.Name, keys0, fd1.Name, keys1,
		)
	}

	// Warn about any subnet that has no L2 peer on the other failure domain and is
	// therefore dropped from the recovery plan network mapping.
	log := ctrl.LoggerFrom(ctx)
	warnUnpaired := func(fd *infrav1.NutanixFailureDomain, keys []string, paired []bool) {
		for i, done := range paired {
			if done {
				continue
			}
			log.Info("Ignoring failure domain subnet with no matching L2 network on the peer failure domain; it will not be included in the vHA recovery plan network mapping",
				"warning", true,
				"failureDomain", fd.Name,
				"subnet", fd.Spec.Subnets[i].DisplayString(),
				"l2NetworkKey", keys[i])
		}
	}
	warnUnpaired(fd0, keys0, fd0Paired)
	warnUnpaired(fd1, keys1, fd1Used)

	return [][]string{names0, names1}, nil
}
