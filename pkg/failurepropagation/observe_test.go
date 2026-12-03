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

package failurepropagation

import (
	"strings"
	"testing"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	capiv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1" //nolint:staticcheck // v1beta1 conditions carry severity
)

func TestObserveNilAndHealthy(t *testing.T) {
	t.Parallel()

	assert.Equal(t, Observation{}, Observe(nil, false))
	assert.Equal(t, Observation{}, Observe(nil, true))

	healthy := &infrav1.NutanixMachine{Status: infrav1.NutanixMachineStatus{Ready: true}}
	got := Observe(healthy, false)
	assert.True(t, got.Recovered)
	assert.False(t, got.Record)

	waiting := &infrav1.NutanixMachine{}
	v1beta1Mark(&waiting.Status, infrav1.BootstrapDataNotReady, capiv1beta1.ConditionSeverityInfo, "")
	got = Observe(waiting, false)
	assert.True(t, got.Recovered, "informational progress is not a failure")
	assert.False(t, got.Record)

	inFlight := machineWithTask("task-1")
	got = Observe(inFlight, false)
	assert.False(t, got.Record, "an in-flight create is not a failure record yet")
	assert.False(t, got.Recovered, "an in-flight create must not clear an earlier failure")

	got = Observe(inFlight, true)
	require.True(t, got.Record)
	assert.Equal(t, infrav1.FailureSourceRemovedDuringVMCreate, got.Status.FailureReasonSource)
	assert.Equal(t, []string{infrav1.FailureResourceVM}, got.Status.FailedResources)
	assert.Contains(t, got.Status.FailureMessage, "task-1")
	assert.True(t, got.Status.MachineDeleted)
	assert.True(t, got.Status.FailurePresentAtDeletion)
	assert.Equal(t, "task-1", got.Status.ResourceContext.VMCreateTaskID)

	readyWithTask := machineWithTask("task-1")
	readyWithTask.Status.Ready = true
	assert.False(t, Observe(readyWithTask, true).Record, "a ready machine removed with a stale task id is not a create failure")
}

func TestObserveFailureMessages(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		message  string
		reason   string
		wantKind string
		also     []string
	}{
		{name: "category", message: "error occurred while creating category spec for vm worker-1: not found", wantKind: infrav1.FailureResourceCategory},
		{name: "category identifiers", message: "error occurred while getting category identifiers for vm worker-1: denied", wantKind: infrav1.FailureResourceCategory},
		{name: "project", message: "error occurred while trying to add VM worker-1 to project: quota", wantKind: infrav1.FailureResourceProject},
		{name: "project resolve", message: "error occurred while resolving project for VM worker-1: missing", wantKind: infrav1.FailureResourceProject},
		{name: "project policy", message: "project policy validation failed for VM worker-1: denied", wantKind: infrav1.FailureResourceProject},
		{name: "resource group", message: "failed to resolve resource group for VM worker-1: missing", wantKind: infrav1.FailureResourceResourceGroup},
		{name: "gpu", message: "failed to get the GPU list to create the VM worker-1: no device", wantKind: infrav1.FailureResourceGPU},
		{name: "disk list", message: "failed to get the disk list to create the VM worker-1: bad container", wantKind: infrav1.FailureResourceDisk},
		{name: "data disk", message: "data disks validation errors: minimum data disk size is 1", wantKind: infrav1.FailureResourceDisk},
		{name: "storage container", message: "name or uuid is required for storage container in data disk", wantKind: infrav1.FailureResourceStorageContainer},
		{name: "image", message: `failed to get system disk image "missing-image": not found`, wantKind: infrav1.FailureResourceImage},
		{name: "image required", message: "image must be specified for VM profile deploy", wantKind: infrav1.FailureResourceImage, also: []string{infrav1.FailureResourceVMProfile}},
		{name: "image deleting", message: "system disk image abc is being deleted", wantKind: infrav1.FailureResourceImage},
		{name: "vm profile", message: "failed to deploy VM worker-1 from profile profile-1. error: invalid", wantKind: infrav1.FailureResourceVMProfile},
		{name: "vm profile nics", message: "vmProfile has 2 NICs but 1 subnets provided", wantKind: infrav1.FailureResourceVMProfile, also: []string{infrav1.FailureResourceSubnet}},
		{name: "subnet", message: "at least one subnet is needed to create the VM worker-1", wantKind: infrav1.FailureResourceSubnet},
		{name: "cluster uuid", message: "cluster name or uuid are required to create the VM worker-1", wantKind: infrav1.FailureResourceUnknown},
		{name: "guest customization", message: "error occurred while adding guest customization to vm spec: cloud-init", wantKind: infrav1.FailureResourceGuestCustomization},
		{name: "boot", message: "error occurred while adding boot type to vm spec: uefi", wantKind: infrav1.FailureResourceBoot},
		{name: "address", message: "failed to assign addresses to VM worker-1 with UUID abc: no ip", wantKind: infrav1.FailureResourceAddress},
		{name: "volume group", message: "failed to detach volume groups from VM worker-1 with UUID abc: busy", wantKind: infrav1.FailureResourceVolumeGroup},
		{name: "prism", message: "failed to get the PC version for cluster prod: unauthorized", wantKind: infrav1.FailureResourcePrism},
		{name: "memory", message: "minimum memorySize is 2048Mib but given 1Mib", wantKind: infrav1.FailureResourceMachineConfig},
		{name: "vcpu", message: "minimum vcpus per socket is 1 but given 0", wantKind: infrav1.FailureResourceMachineConfig},
		{name: "sockets", message: "minimum vcpu sockets is 1 but given 0", wantKind: infrav1.FailureResourceMachineConfig},
		{name: "system disk size", message: "minimum systemDiskSize is 20Mib but given 1Mib", wantKind: infrav1.FailureResourceDisk},
		{name: "create vm", message: "failed to create VM worker-1: task failed", wantKind: infrav1.FailureResourceVM},
		{name: "prism retries", message: "prism VM create failed 4 times; not retrying: not enough cores", wantKind: infrav1.FailureResourceVM},
		{name: "power on", message: "error occured while powering on VM worker-1: timeout", reason: "PowerOnError", wantKind: infrav1.FailureResourceVM},
		{name: "nil extid", message: "created VM worker-1 returned a nil VM or ExtId; will retry to adopt it", wantKind: infrav1.FailureResourceVM},
		{name: "custom attributes", message: "failed to update custom attributes on VM worker-1 with UUID abc: conflict", wantKind: infrav1.FailureResourceVM},
		{name: "failure domain", message: "failed to fetch the referent failure domain object \"fd-1\": not found", wantKind: infrav1.FailureResourceFailureDomain},
		{name: "metro", message: "the NutanixMetro metro-1 has no failureDomains", wantKind: infrav1.FailureResourceFailureDomain},
		{name: "unknown", message: "something unexpected happened", wantKind: infrav1.FailureResourceUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			nm := &infrav1.NutanixMachine{}
			reason := tc.reason
			if reason == "" {
				reason = "CreateError"
			}
			nm.Status.FailureReason = &reason
			nm.Status.FailureMessage = &tc.message

			got := Observe(nm, false)
			require.True(t, got.Record)
			assert.Equal(t, infrav1.FailureSourceMachineStatus, got.Status.FailureReasonSource)
			assert.Equal(t, reason, got.Status.MachineFailureReason)
			assert.Equal(t, tc.message, got.Status.MachineFailureMessage)
			require.NotEmpty(t, got.Status.FailedResources)
			assert.Equal(t, tc.wantKind, got.Status.FailedResources[0], got.Status.FailedResources)
			for _, extra := range tc.also {
				assert.Contains(t, got.Status.FailedResources, extra)
			}
		})
	}
}

func TestObserveConditionAndAnnotationWithoutMachineStatus(t *testing.T) {
	t.Parallel()

	nm := &infrav1.NutanixMachine{}
	v1beta1Mark(&nm.Status, infrav1.VMProvisionedTaskFailed, capiv1beta1.ConditionSeverityError,
		"Prism VM create failed (attempt 2/4); will retry after 30m0s: not enough cores")
	nm.Annotations = map[string]string{VMCreateFailureCountAnnotation: "2"}

	got := Observe(nm, false)
	require.True(t, got.Record)
	assert.Empty(t, got.Status.MachineFailureReason, "machine status failureReason stays empty in the snapshot when CAPX has not set it")
	assert.Equal(t, infrav1.FailureSourceCondition, got.Status.FailureReasonSource)
	assert.Equal(t, infrav1.VMProvisionedTaskFailed, got.Status.FailureReason)
	assert.Contains(t, got.Status.FailureMessage, "not enough cores")
	assert.Equal(t, []string{infrav1.FailureResourceVM}, got.Status.FailedResources)
	assert.Equal(t, int32(2), got.Status.ResourceContext.VMCreateFailureCount)

	countOnly := &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		VMCreateFailureCountAnnotation: "3",
	}}}
	got = Observe(countOnly, false)
	require.True(t, got.Record)
	assert.Equal(t, infrav1.FailureSourceAnnotation, got.Status.FailureReasonSource)
	assert.Contains(t, got.Status.FailureMessage, "3 time")

	garbageCount := countOnly.DeepCopy()
	garbageCount.Annotations[VMCreateFailureCountAnnotation] = "nope"
	got = Observe(garbageCount, false)
	assert.False(t, got.Record)
	assert.True(t, got.Recovered)

	negative := countOnly.DeepCopy()
	negative.Annotations[VMCreateFailureCountAnnotation] = "-1"
	assert.False(t, Observe(negative, false).Record)
}

func TestObserveConditionReasons(t *testing.T) {
	t.Parallel()

	cases := []struct {
		reason string
		kind   string
	}{
		{infrav1.VMAddressesFailed, infrav1.FailureResourceAddress},
		{infrav1.VMBootTypeInvalid, infrav1.FailureResourceBoot},
		{infrav1.ProjectAssignationFailed, infrav1.FailureResourceProject},
		{infrav1.VolumeGroupDetachFailed, infrav1.FailureResourceVolumeGroup},
		{infrav1.ClusterCategoryCreationFailed, infrav1.FailureResourceCategory},
		{infrav1.DeletionFailed, infrav1.FailureResourceVM},
	}
	for _, tc := range cases {
		t.Run(tc.reason, func(t *testing.T) {
			t.Parallel()
			nm := &infrav1.NutanixMachine{}
			v1beta1Mark(&nm.Status, tc.reason, capiv1beta1.ConditionSeverityWarning, tc.reason+" failed")
			got := Observe(nm, false)
			require.True(t, got.Record)
			assert.Equal(t, []string{tc.kind}, got.Status.FailedResources)
		})
	}
}

func TestObserveV1Beta2ConditionAndIgnoresProgress(t *testing.T) {
	t.Parallel()

	nm := &infrav1.NutanixMachine{Status: infrav1.NutanixMachineStatus{
		V1Beta2: &infrav1.NutanixMachineV1Beta2Status{Conditions: []metav1.Condition{{
			Type:    string(infrav1.VMProvisionedCondition),
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.VMProvisionedTaskFailed,
			Message: "prism task failed: image not found",
		}, {
			Type:    string(infrav1.VMProvisionedCondition),
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.BootstrapDataNotReady,
			Message: "waiting for bootstrap",
		}}},
	}}
	got := Observe(nm, false)
	require.True(t, got.Record)
	require.Len(t, got.Status.Conditions, 1)
	assert.Equal(t, conditionSourceV1Beta2, got.Status.Conditions[0].Source)
	assert.Equal(t, infrav1.FailureResourceImage, got.Status.FailedResources[0])
	assert.Contains(t, got.Status.FailedResources, infrav1.FailureResourceVM)
}

func TestObserveCopiesResourceContext(t *testing.T) {
	t.Parallel()

	format := "capx-{{.BaseOS}}-{{.K8sVersion}}-*"
	nm := &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name: "worker-1",
			Annotations: map[string]string{
				VMCreationTaskIDAnnotation:     "task-9",
				VMCreateFailureCountAnnotation: "1",
			},
		},
		Spec: infrav1.NutanixMachineSpec{
			ProviderID:     "nutanix://vm-1",
			VCPUSockets:    2,
			VCPUsPerSocket: 1,
			MemorySize:     resource.MustParse("4Gi"),
			SystemDiskSize: resource.MustParse("40Gi"),
			BootType:       infrav1.NutanixBootTypeUEFI,
			Image:          &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To("missing-image")},
			ImageLookup:    &infrav1.NutanixImageLookup{Format: &format, BaseOS: "rhel-8.10"},
			Cluster:        infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierUUID, UUID: ptr.To("11111111-1111-1111-1111-111111111111")},
			Subnets: []infrav1.NutanixResourceIdentifier{
				{Type: infrav1.NutanixIdentifierName, Name: ptr.To("subnet-a")},
				{Type: infrav1.NutanixIdentifierName, Name: ptr.To("subnet-b")},
			},
			Project:              &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To("proj")},
			AdditionalCategories: []infrav1.NutanixCategoryIdentifier{{Key: "env", Value: "dev"}},
			VMProfile:            &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To("profile-1")},
			GPUs:                 []infrav1.NutanixGPU{{Type: infrav1.NutanixGPUIdentifierName, Name: ptr.To("gpu-a")}, {Type: infrav1.NutanixGPUIdentifierDeviceID, DeviceID: ptr.To(int64(42))}},
			DataDisks: []infrav1.NutanixMachineVMDisk{{
				DiskSize: resource.MustParse("10Gi"),
				DeviceProperties: &infrav1.NutanixMachineVMDiskDeviceProperties{
					DeviceType:  infrav1.NutanixMachineDiskDeviceTypeDisk,
					AdapterType: infrav1.NutanixMachineDiskAdapterTypeSCSI,
					DeviceIndex: 1,
				},
				StorageConfig: &infrav1.NutanixMachineVMStorageConfig{
					StorageContainer: &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To("container-1")},
				},
				DataSource: &infrav1.NutanixResourceIdentifier{Type: infrav1.NutanixIdentifierName, Name: ptr.To("data-image")},
			}},
		},
		Status: infrav1.NutanixMachineStatus{
			VmUUID:        "vm-uuid",
			FailureDomain: ptr.To("fd-1"),
			FailureReason: ptr.To("CreateError"),
			FailureMessage: ptr.To(
				"failed to get system disk image \"missing-image\": not found",
			),
			Addresses: []capiv1beta1.MachineAddress{{Type: capiv1beta1.MachineInternalIP, Address: "10.0.0.5"}},
		},
	}

	got := Observe(nm, true)
	require.True(t, got.Record)
	ctx := got.Status.ResourceContext
	assert.Equal(t, "nutanix://vm-1", ctx.ProviderID)
	assert.Equal(t, "vm-uuid", ctx.VmUUID)
	assert.Equal(t, "fd-1", ctx.FailureDomain)
	require.NotNil(t, ctx.Image)
	assert.Equal(t, "missing-image", ctx.Image.Name)
	require.NotNil(t, ctx.ImageLookup)
	assert.Equal(t, format, ctx.ImageLookup.Format)
	assert.Equal(t, "rhel-8.10", ctx.ImageLookup.BaseOS)
	require.NotNil(t, ctx.Cluster)
	assert.Equal(t, "11111111-1111-1111-1111-111111111111", ctx.Cluster.UUID)
	require.Len(t, ctx.Subnets, 2)
	require.NotNil(t, ctx.Project)
	assert.Equal(t, "proj", ctx.Project.Name)
	require.Len(t, ctx.AdditionalCategories, 1)
	assert.Equal(t, "env", ctx.AdditionalCategories[0].Key)
	assert.Equal(t, "uefi", ctx.BootType)
	assert.Equal(t, "4Gi", ctx.MemorySize)
	assert.Equal(t, "40Gi", ctx.SystemDiskSize)
	assert.Equal(t, int32(2), ctx.VCPUSockets)
	require.Len(t, ctx.DataDisks, 1)
	assert.Equal(t, "10Gi", ctx.DataDisks[0].DiskSize)
	assert.Equal(t, "SCSI", ctx.DataDisks[0].AdapterType)
	require.NotNil(t, ctx.DataDisks[0].StorageContainer)
	assert.Equal(t, "container-1", ctx.DataDisks[0].StorageContainer.Name)
	require.NotNil(t, ctx.DataDisks[0].DataSource)
	assert.Equal(t, "data-image", ctx.DataDisks[0].DataSource.Name)
	require.Len(t, ctx.GPUs, 2)
	assert.Equal(t, "gpu-a", ctx.GPUs[0].Name)
	require.NotNil(t, ctx.GPUs[1].DeviceID)
	assert.Equal(t, int64(42), *ctx.GPUs[1].DeviceID)
	require.NotNil(t, ctx.VMProfile)
	assert.Equal(t, "profile-1", ctx.VMProfile.Name)
	require.Len(t, ctx.Addresses, 1)
	assert.Equal(t, "10.0.0.5", ctx.Addresses[0].Address)
	assert.True(t, got.Status.FailurePresentAtDeletion)

	for _, kind := range []string{
		infrav1.FailureResourceVM,
		infrav1.FailureResourceImage,
		infrav1.FailureResourceCluster,
		infrav1.FailureResourceSubnet,
		infrav1.FailureResourceProject,
		infrav1.FailureResourceCategory,
		infrav1.FailureResourceGPU,
		infrav1.FailureResourceDisk,
		infrav1.FailureResourceVMProfile,
		infrav1.FailureResourceBoot,
		infrav1.FailureResourceFailureDomain,
	} {
		assert.Contains(t, got.Status.InvolvedResources, kind)
	}
}

func TestObserveTruncatesLongMessage(t *testing.T) {
	t.Parallel()

	message := strings.Repeat("err", infrav1.MaxFailureMessageLength)
	nm := &infrav1.NutanixMachine{Status: infrav1.NutanixMachineStatus{
		FailureReason:  ptr.To("CreateError"),
		FailureMessage: &message,
	}}
	got := Observe(nm, false)
	require.True(t, got.Record)
	assert.True(t, got.Status.FailureMessageTruncated)
	assert.LessOrEqual(t, len(got.Status.FailureMessage), infrav1.MaxFailureMessageLength+len("…[truncated]"))
	assert.Contains(t, got.Status.FailureMessage, "[truncated]")
	assert.Equal(t, message, got.Status.MachineFailureMessage, "the machine status copy keeps the original text")

	runeMessage := strings.Repeat("你", 10) + strings.Repeat("x", infrav1.MaxFailureMessageLength)
	nm.Status.FailureMessage = &runeMessage
	got = Observe(nm, false)
	assert.True(t, got.Status.FailureMessageTruncated)
	assert.True(t, strings.HasSuffix(got.Status.FailureMessage, "[truncated]"))
}

func TestObserveReasonWithoutMessageUsesCondition(t *testing.T) {
	t.Parallel()

	nm := &infrav1.NutanixMachine{Status: infrav1.NutanixMachineStatus{FailureReason: ptr.To("CreateError")}}
	v1beta1Mark(&nm.Status, infrav1.ProjectAssignationFailed, capiv1beta1.ConditionSeverityError, "project missing")
	got := Observe(nm, false)
	require.True(t, got.Record)
	assert.Equal(t, "CreateError", got.Status.FailureReason)
	assert.Equal(t, "project missing", got.Status.FailureMessage)
	assert.Equal(t, infrav1.FailureSourceMachineStatus, got.Status.FailureReasonSource)
	assert.Contains(t, got.Status.FailedResources, infrav1.FailureResourceProject)
}

func TestObserveMessageWithoutReason(t *testing.T) {
	t.Parallel()

	message := "failed to get the GPU list to create the VM worker-1: none"
	nm := &infrav1.NutanixMachine{Status: infrav1.NutanixMachineStatus{FailureMessage: &message}}
	got := Observe(nm, false)
	require.True(t, got.Record)
	assert.Equal(t, infrav1.FailureResourceGPU, got.Status.FailedResources[0])
	assert.NotEmpty(t, got.Status.FailureReason)
}

func TestObserveClearedFailureIsRecovery(t *testing.T) {
	t.Parallel()

	nm := &infrav1.NutanixMachine{Status: infrav1.NutanixMachineStatus{Ready: false}}
	got := Observe(nm, false)
	assert.True(t, got.Recovered)
	assert.False(t, got.Record)

	got = Observe(nm, true)
	assert.False(t, got.Record, "deleting a machine that is not failing and has no in-flight create stores nothing")
	assert.False(t, got.Recovered)
}

func machineWithTask(taskID string) *infrav1.NutanixMachine {
	return &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "worker-1",
			Namespace:   "ns",
			Annotations: map[string]string{VMCreationTaskIDAnnotation: taskID},
		},
	}
}

func v1beta1Mark(status *infrav1.NutanixMachineStatus, reason string, severity capiv1beta1.ConditionSeverity, message string) {
	status.Conditions = append(status.Conditions, capiv1beta1.Condition{
		Type:     infrav1.VMProvisionedCondition,
		Status:   corev1.ConditionFalse,
		Severity: severity,
		Reason:   reason,
		Message:  message,
	})
}
