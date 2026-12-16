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
	"errors"
	"testing"

	clustermgmtconfig "github.com/nutanix/ntnx-api-golang-clients/clustermgmt-go-client/v4/models/clustermgmt/v4/config"
	dpModels "github.com/nutanix/ntnx-api-golang-clients/datapolicies-go-client/v4/models/datapolicies/v4/config"
	dpCommon "github.com/nutanix/ntnx-api-golang-clients/datapolicies-go-client/v4/models/dataprotection/v4/common"
	subnetModels "github.com/nutanix/ntnx-api-golang-clients/networking-go-client/v4/models/networking/v4/config"
	prismModels "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	mocknutanixv3 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/mocks/nutanix"
	"github.com/nutanix-cloud-native/prism-go-client/converged"
	v3models "github.com/nutanix-cloud-native/prism-go-client/v3/models"
)

func TestGetDomainManagerExtId(t *testing.T) {
	ctx := context.Background()

	t.Run("returns first domain manager ExtId", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		client := NewMockConvergedClient(ctrl)
		client.MockDomainManager.EXPECT().List(ctx).Return([]prismModels.DomainManager{{
			ExtId: ptr.To("pc-ext-id"),
		}}, nil)

		got, err := GetDomainManagerExtId(ctx, client.Client)
		require.NoError(t, err)
		assert.Equal(t, "pc-ext-id", got)
	})

	t.Run("list error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		client := NewMockConvergedClient(ctrl)
		client.MockDomainManager.EXPECT().List(ctx).Return(nil, errors.New("list failed"))

		_, err := GetDomainManagerExtId(ctx, client.Client)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to list domain managers")
	})

	t.Run("no domain managers", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		client := NewMockConvergedClient(ctrl)
		client.MockDomainManager.EXPECT().List(ctx).Return([]prismModels.DomainManager{}, nil)

		_, err := GetDomainManagerExtId(ctx, client.Client)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no domain managers found")
	})

	t.Run("nil ExtId", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		client := NewMockConvergedClient(ctrl)
		client.MockDomainManager.EXPECT().List(ctx).Return([]prismModels.DomainManager{{}}, nil)

		_, err := GetDomainManagerExtId(ctx, client.Client)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "domain manager has no ExtId")
	})
}

func TestFindProtectionPolicyByName(t *testing.T) {
	ctx := context.Background()
	name := "k8s-vha-capx-d1"

	t.Run("returns exact name match", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		client := NewMockConvergedClient(ctrl)
		client.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{
			{ExtId: ptr.To("other"), Name: ptr.To("other-name")},
			{ExtId: ptr.To("pp-uuid"), Name: ptr.To(name)},
		}, nil)

		got, err := FindProtectionPolicyByName(ctx, client.Client, name)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "pp-uuid", *got.ExtId)
	})

	t.Run("returns nil when no match", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		client := NewMockConvergedClient(ctrl)
		client.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return([]dpModels.ProtectionPolicy{
			{ExtId: ptr.To("other"), Name: ptr.To("other-name")},
			{ExtId: ptr.To("nil-name"), Name: nil},
		}, nil)

		got, err := FindProtectionPolicyByName(ctx, client.Client, name)
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("list error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		client := NewMockConvergedClient(ctrl)
		client.MockProtectionPolicies.EXPECT().List(ctx, gomock.Any()).Return(nil, errors.New("list failed"))

		_, err := FindProtectionPolicyByName(ctx, client.Client, name)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to list protection policies")
	})
}

func TestFindRecoveryPlanByName(t *testing.T) {
	ctx := context.Background()
	name := "k8s-vha-capx-d1-default-0"

	t.Run("returns exact name match", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockV3 := mocknutanixv3.NewMockService(ctrl)
		mockV3.EXPECT().ListAllRecoveryPlans(ctx, "name=="+name).Return(&v3models.RecoveryPlanListIntentResponse{
			Entities: []*v3models.RecoveryPlanIntentResource{
				{Spec: &v3models.RecoveryPlan{Name: ptr.To("other")}},
				{
					Metadata: &v3models.RecoveryPlanMetadata{UUID: "rp-uuid"},
					Spec:     &v3models.RecoveryPlan{Name: ptr.To(name)},
				},
			},
		}, nil)

		got, err := FindRecoveryPlanByName(ctx, mockV3, name)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "rp-uuid", got.Metadata.UUID)
	})

	t.Run("returns nil when no match", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockV3 := mocknutanixv3.NewMockService(ctrl)
		mockV3.EXPECT().ListAllRecoveryPlans(ctx, "name=="+name).Return(&v3models.RecoveryPlanListIntentResponse{
			Entities: []*v3models.RecoveryPlanIntentResource{
				{Spec: nil},
				{Spec: &v3models.RecoveryPlan{Name: nil}},
				{Spec: &v3models.RecoveryPlan{Name: ptr.To("other")}},
			},
		}, nil)

		got, err := FindRecoveryPlanByName(ctx, mockV3, name)
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("list error", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockV3 := mocknutanixv3.NewMockService(ctrl)
		mockV3.EXPECT().ListAllRecoveryPlans(ctx, "name=="+name).Return(nil, errors.New("list failed"))

		_, err := FindRecoveryPlanByName(ctx, mockV3, name)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to list recovery plans")
	})
}

func TestBuildVHAProtectionPolicy(t *testing.T) {
	t.Run("builds bi-directional RPO-0 policy", func(t *testing.T) {
		pp, err := BuildVHAProtectionPolicy(
			"pp-name",
			"pp-desc",
			"pc-ext",
			[]string{"pe-0", "pe-1"},
			[]string{"cat-0", "cat-1"},
		)
		require.NoError(t, err)
		require.NotNil(t, pp)
		assert.Equal(t, "pp-name", *pp.Name)
		assert.Equal(t, "pp-desc", *pp.Description)
		assert.Equal(t, []string{"cat-0", "cat-1"}, pp.CategoryIds)
		require.Len(t, pp.ReplicationLocations, 2)
		assert.Equal(t, "loc-0", *pp.ReplicationLocations[0].Label)
		assert.True(t, *pp.ReplicationLocations[0].IsPrimary)
		assert.Equal(t, "pc-ext", *pp.ReplicationLocations[0].DomainManagerExtId)
		assert.Equal(t, "loc-1", *pp.ReplicationLocations[1].Label)
		require.Len(t, pp.ReplicationConfigurations, 2)
		assert.Equal(t, "loc-0", *pp.ReplicationConfigurations[0].SourceLocationLabel)
		assert.Equal(t, "loc-1", *pp.ReplicationConfigurations[0].RemoteLocationLabel)
		assert.Equal(t, 0, *pp.ReplicationConfigurations[0].Schedule.RecoveryPointObjectiveTimeSeconds)
		assert.Equal(t, dpCommon.RECOVERYPOINTTYPE_CRASH_CONSISTENT, *pp.ReplicationConfigurations[0].Schedule.RecoveryPointType)
		assert.Equal(t, "loc-1", *pp.ReplicationConfigurations[1].SourceLocationLabel)
		assert.Equal(t, "loc-0", *pp.ReplicationConfigurations[1].RemoteLocationLabel)
	})

	t.Run("rejects wrong PE count", func(t *testing.T) {
		_, err := BuildVHAProtectionPolicy("n", "d", "pc", []string{"only-one"}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expected exactly 2 prism elements")
	})
}

func TestVHARecoveryPlanNetworkMappings(t *testing.T) {
	peUUIDs := []string{"pe-uuid-0", "pe-uuid-1"}
	peNames := []string{"pe-0", "pe-1"}
	azURL := "az://local"

	t.Run("single subnet per PE keeps one mapping", func(t *testing.T) {
		mappings := VHARecoveryPlanNetworkMappings(peUUIDs, peNames, [][]string{
			{"site-a-net"},
			{"site-b-net"},
		}, azURL)
		require.Len(t, mappings, 1)
		require.Len(t, mappings[0].AvailabilityZoneNetworkMappingList, 2)
		assert.Equal(t, "site-a-net", mappings[0].AvailabilityZoneNetworkMappingList[0].RecoveryNetwork.Name)
		assert.Equal(t, "site-b-net", mappings[0].AvailabilityZoneNetworkMappingList[1].RecoveryNetwork.Name)
		assert.Equal(t, azURL, *mappings[0].AvailabilityZoneNetworkMappingList[0].AvailabilityZoneURL)
		assert.Equal(t, "pe-0", mappings[0].AvailabilityZoneNetworkMappingList[0].ClusterReferenceList[0].Name)
	})

	t.Run("two subnets per PE stay in one plan as two mappings", func(t *testing.T) {
		mappings := VHARecoveryPlanNetworkMappings(peUUIDs, peNames, [][]string{
			{"fd0-net0", "fd0-net1"},
			{"fd1-net0", "fd1-net1"},
		}, azURL)
		require.Len(t, mappings, 2)
		assert.Equal(t, "fd0-net0", mappings[0].AvailabilityZoneNetworkMappingList[0].RecoveryNetwork.Name)
		assert.Equal(t, "fd1-net0", mappings[0].AvailabilityZoneNetworkMappingList[1].RecoveryNetwork.Name)
		assert.Equal(t, "fd0-net1", mappings[1].AvailabilityZoneNetworkMappingList[0].RecoveryNetwork.Name)
		assert.Equal(t, "fd1-net1", mappings[1].AvailabilityZoneNetworkMappingList[1].RecoveryNetwork.Name)
		assert.Equal(t, "pe-uuid-0", *mappings[0].AvailabilityZoneNetworkMappingList[0].ClusterReferenceList[0].UUID)
		assert.Equal(t, "pe-uuid-1", *mappings[0].AvailabilityZoneNetworkMappingList[1].ClusterReferenceList[0].UUID)
	})

	t.Run("empty subnet lists still emit one mapping with empty names", func(t *testing.T) {
		mappings := VHARecoveryPlanNetworkMappings(peUUIDs, peNames, [][]string{nil, nil}, azURL)
		require.Len(t, mappings, 1)
		assert.Empty(t, mappings[0].AvailabilityZoneNetworkMappingList[0].RecoveryNetwork.Name)
		assert.Empty(t, mappings[0].AvailabilityZoneNetworkMappingList[1].RecoveryNetwork.Name)
	})

	t.Run("uneven subnet counts pad the shorter PE", func(t *testing.T) {
		mappings := VHARecoveryPlanNetworkMappings(peUUIDs, peNames, [][]string{
			{"fd0-net0", "fd0-net1"},
			{"fd1-net0"},
		}, azURL)
		require.Len(t, mappings, 2)
		assert.Equal(t, "fd0-net1", mappings[1].AvailabilityZoneNetworkMappingList[0].RecoveryNetwork.Name)
		assert.Empty(t, mappings[1].AvailabilityZoneNetworkMappingList[1].RecoveryNetwork.Name)
	})
}

func TestBuildVHARecoveryPlanIntentInput(t *testing.T) {
	peUUIDs := []string{"pe-uuid-0", "pe-uuid-1"}
	peNames := []string{"pe-0", "pe-1"}
	subnetNames := [][]string{{"net-a"}, {"net-b"}}
	azURL := "az://local"

	input := BuildVHARecoveryPlanIntentInput(
		"rp-name",
		"rp-desc",
		"cat-key",
		"cat-val",
		azURL,
		peUUIDs,
		peNames,
		subnetNames,
		1,
	)

	require.NotNil(t, input)
	assert.Equal(t, v3models.APIVersion("3.1"), input.APIVersion)
	assert.Equal(t, "recovery_plan", input.Metadata.Kind)
	assert.Equal(t, "rp-name", *input.Spec.Name)
	assert.Equal(t, "rp-desc", input.Spec.Description)
	require.NotNil(t, input.Spec.Resources)
	require.Len(t, input.Spec.Resources.StageList, 1)
	entities := input.Spec.Resources.StageList[0].StageWork.RecoverEntities.EntityInfoList
	require.Len(t, entities, 1)
	assert.Equal(t, map[string]string{"cat-key": "cat-val"}, entities[0].Categories)
	assert.Equal(t, int64(1), input.Spec.Resources.Parameters.PrimaryLocationIndex)
	require.Len(t, input.Spec.Resources.Parameters.WitnessConfigurationList, 1)
	assert.Equal(t, azURL, input.Spec.Resources.Parameters.WitnessConfigurationList[0].WitnessAddress)
	require.Len(t, input.Spec.Resources.Parameters.AvailabilityZoneList, 2)
	assert.Equal(t, "pe-uuid-0", *input.Spec.Resources.Parameters.AvailabilityZoneList[0].ClusterReferenceList[0].UUID)
	assert.Equal(t, "pe-uuid-1", *input.Spec.Resources.Parameters.AvailabilityZoneList[1].ClusterReferenceList[0].UUID)
	require.Len(t, input.Spec.Resources.Parameters.NetworkMappingList, 1)
	assert.Equal(t, "net-a", input.Spec.Resources.Parameters.NetworkMappingList[0].AvailabilityZoneNetworkMappingList[0].RecoveryNetwork.Name)
	require.Len(t, input.Spec.Resources.VolumeGroupRecoveryInfoList, 1)
	assert.Equal(t, []string{"cat-val"}, input.Spec.Resources.VolumeGroupRecoveryInfoList[0].CategoryFilter.Params["cat-key"])
}

func TestPairVHADomainSubnetsByL2(t *testing.T) {
	ctx := context.Background()
	pe0 := "00000000-0000-0000-0000-000000000010"
	pe1 := "00000000-0000-0000-0000-000000000011"
	subnet0a := "00000000-0000-0000-0000-0000000000a1"
	subnet0b := "00000000-0000-0000-0000-0000000000a2"
	subnet0c := "00000000-0000-0000-0000-0000000000a3"
	subnet1a := "00000000-0000-0000-0000-0000000000b1"
	subnet1b := "00000000-0000-0000-0000-0000000000b2"
	vlan := subnetModels.SUBNETTYPE_VLAN

	fd := func(name, peUUID string, subnetUUIDs ...string) *infrav1.NutanixFailureDomain {
		subnets := make([]infrav1.NutanixResourceIdentifier, len(subnetUUIDs))
		for i, u := range subnetUUIDs {
			subnets[i] = infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(u)}
		}
		return &infrav1.NutanixFailureDomain{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: infrav1.NutanixFailureDomainSpec{
				PrismElementCluster: infrav1.NutanixResourceIdentifier{
					Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To(peUUID),
				},
				Subnets: subnets,
			},
		}
	}

	type subnet struct {
		uuid string
		name string
		vlan int
		cidr string
	}
	setup := func(t *testing.T, subnets ...subnet) *MockConvergedClientWrapper {
		t.Helper()
		ctrl := gomock.NewController(t)
		client := NewMockConvergedClient(ctrl)
		client.MockClusters.EXPECT().Get(gomock.Any(), pe0).Return(&clustermgmtconfig.Cluster{ExtId: ptr.To(pe0)}, nil).AnyTimes()
		client.MockClusters.EXPECT().Get(gomock.Any(), pe1).Return(&clustermgmtconfig.Cluster{ExtId: ptr.To(pe1)}, nil).AnyTimes()
		for _, s := range subnets {
			s := s
			client.MockSubnets.EXPECT().Get(gomock.Any(), s.uuid).Return(&subnetModels.Subnet{
				ExtId: ptr.To(s.uuid), Name: ptr.To(s.name), SubnetType: &vlan, NetworkId: ptr.To(s.vlan), IpPrefix: ptr.To(s.cidr),
			}, nil)
		}
		return client
	}

	t.Run("pairs index-aligned L2 networks with different Prism names", func(t *testing.T) {
		client := setup(t,
			subnet{subnet0a, "vlan-100-site-a", 100, "10.0.0.0/24"},
			subnet{subnet0b, "vlan-200-site-a", 200, "10.0.1.0/24"},
			subnet{subnet1a, "vlan-100-site-b", 100, "10.0.0.0/24"},
			subnet{subnet1b, "vlan-200-site-b", 200, "10.0.1.0/24"},
		)

		names, err := PairVHADomainSubnetsByL2(ctx, client.Client, []*infrav1.NutanixFailureDomain{
			fd("fd-a", pe0, subnet0a, subnet0b),
			fd("fd-b", pe1, subnet1a, subnet1b),
		})
		require.NoError(t, err)
		require.Equal(t, [][]string{{subnet0a, subnet0b}, {subnet1a, subnet1b}}, names)
	})

	t.Run("pairs by L2 regardless of list order", func(t *testing.T) {
		client := setup(t,
			subnet{subnet0a, "vlan-100-site-a", 100, "10.0.0.0/24"},
			subnet{subnet0b, "vlan-200-site-a", 200, "10.0.1.0/24"},
			subnet{subnet1a, "vlan-200-site-b", 200, "10.0.1.0/24"},
			subnet{subnet1b, "vlan-100-site-b", 100, "10.0.0.0/24"},
		)

		names, err := PairVHADomainSubnetsByL2(ctx, client.Client, []*infrav1.NutanixFailureDomain{
			fd("fd-a", pe0, subnet0a, subnet0b),
			fd("fd-b", pe1, subnet1a, subnet1b),
		})
		require.NoError(t, err)
		require.Equal(t, [][]string{{subnet0a, subnet0b}, {subnet1b, subnet1a}}, names)
	})

	t.Run("ignores the extra unpaired subnet when counts differ", func(t *testing.T) {
		client := setup(t,
			subnet{subnet0a, "vlan-100-site-a", 100, "10.0.0.0/24"},
			subnet{subnet0b, "vlan-200-site-a", 200, "10.0.1.0/24"},
			subnet{subnet1a, "vlan-100-site-b", 100, "10.0.0.0/24"},
			subnet{subnet1b, "vlan-200-site-b", 200, "10.0.1.0/24"},
			subnet{subnet0c, "vlan-300-site-b", 300, "10.0.2.0/24"},
		)

		names, err := PairVHADomainSubnetsByL2(ctx, client.Client, []*infrav1.NutanixFailureDomain{
			fd("fd-a", pe0, subnet0a, subnet0b),
			fd("fd-b", pe1, subnet1a, subnet1b, subnet0c),
		})
		require.NoError(t, err)
		require.Equal(t, [][]string{{subnet0a, subnet0b}, {subnet1a, subnet1b}}, names)
	})

	t.Run("errors when the failure domains share no L2 network", func(t *testing.T) {
		client := setup(t,
			subnet{subnet0a, "vlan-100-site-a", 100, "10.0.0.0/24"},
			subnet{subnet1a, "vlan-999-site-b", 999, "10.9.9.0/24"},
		)

		_, err := PairVHADomainSubnetsByL2(ctx, client.Client, []*infrav1.NutanixFailureDomain{
			fd("fd-a", pe0, subnet0a),
			fd("fd-b", pe1, subnet1a),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "share at least one L2 network")
	})

	t.Run("errors when failure domain count is not 2", func(t *testing.T) {
		_, err := PairVHADomainSubnetsByL2(ctx, nil, []*infrav1.NutanixFailureDomain{fd("fd-a", pe0, subnet0a)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exactly 2 failure domains")
	})

	t.Run("propagates subnet lookup errors for first failure domain", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		client := NewMockConvergedClient(ctrl)
		client.MockClusters.EXPECT().Get(gomock.Any(), pe0).Return(&clustermgmtconfig.Cluster{ExtId: ptr.To(pe0)}, nil)
		client.MockSubnets.EXPECT().Get(gomock.Any(), subnet0a).Return(nil, &converged.APIError{
			Kind: converged.ErrNotFound, Message: "missing",
		})

		_, err := PairVHADomainSubnetsByL2(ctx, client.Client, []*infrav1.NutanixFailureDomain{
			fd("fd-a", pe0, subnet0a),
			fd("fd-b", pe1, subnet1a),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to resolve subnet network keys for failure domain fd-a")
	})

	t.Run("propagates subnet lookup errors for second failure domain", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		client := NewMockConvergedClient(ctrl)
		client.MockClusters.EXPECT().Get(gomock.Any(), pe0).Return(&clustermgmtconfig.Cluster{ExtId: ptr.To(pe0)}, nil)
		client.MockClusters.EXPECT().Get(gomock.Any(), pe1).Return(&clustermgmtconfig.Cluster{ExtId: ptr.To(pe1)}, nil)
		client.MockSubnets.EXPECT().Get(gomock.Any(), subnet0a).Return(&subnetModels.Subnet{
			ExtId: ptr.To(subnet0a), Name: ptr.To("vlan-100-site-a"), SubnetType: &vlan, NetworkId: ptr.To(100), IpPrefix: ptr.To("10.0.0.0/24"),
		}, nil)
		client.MockSubnets.EXPECT().Get(gomock.Any(), subnet1a).Return(nil, &converged.APIError{
			Kind: converged.ErrNotFound, Message: "missing",
		})

		_, err := PairVHADomainSubnetsByL2(ctx, client.Client, []*infrav1.NutanixFailureDomain{
			fd("fd-a", pe0, subnet0a),
			fd("fd-b", pe1, subnet1a),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to resolve subnet network keys for failure domain fd-b")
	})
}
