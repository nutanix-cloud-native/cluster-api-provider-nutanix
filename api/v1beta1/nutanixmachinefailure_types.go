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

package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// NutanixMachineFailureKind is the Kind of NutanixMachineFailure.
	NutanixMachineFailureKind = "NutanixMachineFailure"

	// NutanixMachineFailureNameLabel selects failure records by NutanixMachine name.
	// The value stays after the NutanixMachine is deleted.
	NutanixMachineFailureNameLabel = "infrastructure.cluster.x-k8s.io/nutanixmachine-name"

	// NutanixMachineFailureUIDLabel selects the failure record for one NutanixMachine UID.
	NutanixMachineFailureUIDLabel = "infrastructure.cluster.x-k8s.io/nutanixmachine-uid"

	// MaxNutanixMachineFailuresPerCluster is how many deleted-machine failure
	// records are retained for one Cluster. Records for machines that still
	// exist are never removed to satisfy the cap.
	MaxNutanixMachineFailuresPerCluster = 50

	// MaxFailureMessageLength is the maximum failure message stored on a record.
	MaxFailureMessageLength = 8192
)

// Failure reason sources. The machine status fields are copied when CAPX has
// set them. Condition and annotation sources cover the window where Machine
// Health Check deletes the machine before failureReason is set.
const (
	FailureSourceMachineStatus         = "NutanixMachineStatus"
	FailureSourceCondition             = "Condition"
	FailureSourceAnnotation            = "Annotation"
	FailureSourceRemovedDuringVMCreate = "RemovedDuringVMCreate"
)

// Resource kinds recorded on a NutanixMachineFailure. FailedResources names the
// resource the error is about. InvolvedResources names every Prism resource
// referenced by the machine spec, so a deleted machine can still be diagnosed.
const (
	FailureResourceVM                 = "VM"
	FailureResourceImage              = "Image"
	FailureResourceSubnet             = "Subnet"
	FailureResourceProject            = "Project"
	FailureResourceResourceGroup      = "ResourceGroup"
	FailureResourceCategory           = "Category"
	FailureResourceGPU                = "GPU"
	FailureResourceDisk               = "Disk"
	FailureResourceStorageContainer   = "StorageContainer"
	FailureResourceGuestCustomization = "GuestCustomization"
	FailureResourceBoot               = "Boot"
	FailureResourceAddress            = "Address"
	FailureResourceVMProfile          = "VMProfile"
	FailureResourcePrism              = "Prism"
	FailureResourceFailureDomain      = "FailureDomain"
	FailureResourceVolumeGroup        = "VolumeGroup"
	FailureResourceMachineConfig      = "MachineConfig"
	FailureResourceCluster            = "Cluster"
	FailureResourceUnknown            = "Unknown"
)

// FailureObjectRef identifies an object that may already have been deleted.
type FailureObjectRef struct {
	// name is the object name.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// uid is the object UID at the time the failure was observed.
	// +optional
	UID types.UID `json:"uid,omitempty"`

	// kind is set for control-plane owners, whose kind is not fixed.
	// +optional
	Kind string `json:"kind,omitempty"`

	// apiVersion is set for control-plane owners.
	// +optional
	APIVersion string `json:"apiVersion,omitempty"`
}

// FailureResourceRef is a Prism resource named by the machine spec.
// Fields are optional strings so a partial identifier still round-trips after
// the NutanixMachine is gone.
type FailureResourceRef struct {
	// type is name or uuid when known.
	// +optional
	Type string `json:"type,omitempty"`

	// name is the Prism resource name.
	// +optional
	Name string `json:"name,omitempty"`

	// uuid is the Prism resource UUID.
	// +optional
	UUID string `json:"uuid,omitempty"`

	// deviceID is set for GPU resources identified by device ID.
	// +optional
	DeviceID *int64 `json:"deviceID,omitempty"`
}

// FailureCategoryRef is a Prism category key/value copied from the machine spec.
type FailureCategoryRef struct {
	// key is the category key.
	// +optional
	Key string `json:"key,omitempty"`

	// value is the category value.
	// +optional
	Value string `json:"value,omitempty"`
}

// FailureDiskRef is one data disk the machine was configured to attach.
type FailureDiskRef struct {
	// diskSize is the Quantity string from the machine spec.
	// +optional
	DiskSize string `json:"diskSize,omitempty"`

	// deviceType is Disk or CDRom.
	// +optional
	DeviceType string `json:"deviceType,omitempty"`

	// adapterType is the disk adapter.
	// +optional
	AdapterType string `json:"adapterType,omitempty"`

	// deviceIndex is the disk address index.
	// +optional
	DeviceIndex *int32 `json:"deviceIndex,omitempty"`

	// storageContainer is the Prism storage container, when set.
	// +optional
	StorageContainer *FailureResourceRef `json:"storageContainer,omitempty"`

	// dataSource is the image or source the disk was cloned from, when set.
	// +optional
	DataSource *FailureResourceRef `json:"dataSource,omitempty"`
}

// FailureImageLookupRef is the image lookup the machine was configured with.
type FailureImageLookupRef struct {
	// format is the image name template.
	// +optional
	Format string `json:"format,omitempty"`

	// baseOS is the base operating system used in the lookup.
	// +optional
	BaseOS string `json:"baseOS,omitempty"`
}

// FailureConditionSnapshot is a copy of one failure condition.
type FailureConditionSnapshot struct {
	// source is v1beta1 or v1beta2.
	Source string `json:"source"`

	// type is the condition type.
	Type string `json:"type"`

	// status is True, False, or Unknown.
	Status string `json:"status"`

	// severity is the v1beta1 condition severity.
	// +optional
	Severity string `json:"severity,omitempty"`

	// reason is the condition reason.
	// +optional
	Reason string `json:"reason,omitempty"`

	// message is the condition message.
	// +optional
	Message string `json:"message,omitempty"`
}

// FailureAddressSnapshot is one address copied from the machine status.
type FailureAddressSnapshot struct {
	// type is the address type.
	Type string `json:"type"`

	// address is the address value.
	Address string `json:"address"`
}

// MachineResourceContext is the Prism resource configuration copied from the
// NutanixMachine so it remains after that object is deleted.
type MachineResourceContext struct {
	// providerID is spec.providerID.
	// +optional
	ProviderID string `json:"providerID,omitempty"`

	// vmUUID is status.vmUUID.
	// +optional
	VmUUID string `json:"vmUUID,omitempty"`

	// failureDomain is status.failureDomain.
	// +optional
	FailureDomain string `json:"failureDomain,omitempty"`

	// image is spec.image.
	// +optional
	Image *FailureResourceRef `json:"image,omitempty"`

	// imageLookup is spec.imageLookup.
	// +optional
	ImageLookup *FailureImageLookupRef `json:"imageLookup,omitempty"`

	// cluster is the Prism Element cluster from spec.cluster.
	// +optional
	Cluster *FailureResourceRef `json:"cluster,omitempty"`

	// subnets are spec.subnet.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	Subnets []FailureResourceRef `json:"subnets,omitempty"`

	// project is spec.project.
	// +optional
	Project *FailureResourceRef `json:"project,omitempty"`

	// additionalCategories are spec.additionalCategories.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	AdditionalCategories []FailureCategoryRef `json:"additionalCategories,omitempty"`

	// bootType is spec.bootType.
	// +optional
	BootType string `json:"bootType,omitempty"`

	// systemDiskSize is spec.systemDiskSize.
	// +optional
	SystemDiskSize string `json:"systemDiskSize,omitempty"`

	// memorySize is spec.memorySize.
	// +optional
	MemorySize string `json:"memorySize,omitempty"`

	// vcpuSockets is spec.vcpuSockets.
	// +optional
	VCPUSockets int32 `json:"vcpuSockets,omitempty"`

	// vcpusPerSocket is spec.vcpusPerSocket.
	// +optional
	VCPUsPerSocket int32 `json:"vcpusPerSocket,omitempty"`

	// dataDisks are spec.dataDisks.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	DataDisks []FailureDiskRef `json:"dataDisks,omitempty"`

	// gpus are spec.gpus.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	GPUs []FailureResourceRef `json:"gpus,omitempty"`

	// vmProfile is spec.vmProfile.
	// +optional
	VMProfile *FailureResourceRef `json:"vmProfile,omitempty"`

	// addresses are status.addresses.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	Addresses []FailureAddressSnapshot `json:"addresses,omitempty"`

	// vmCreateTaskID is the Prism task id annotation, when a create was in flight.
	// +optional
	VMCreateTaskID string `json:"vmCreateTaskID,omitempty"`

	// vmCreateFailureCount is the Prism create failure counter annotation.
	// +optional
	VMCreateFailureCount int32 `json:"vmCreateFailureCount,omitempty"`
}

// NutanixMachineFailureSpec identifies the machine the record belongs to.
// The failure controller writes spec. Users do not author these objects.
type NutanixMachineFailureSpec struct {
	// clusterName is the Cluster that owns the machine.
	// +optional
	ClusterName string `json:"clusterName,omitempty"`

	// nutanixMachineRef is the NutanixMachine this record preserves.
	NutanixMachineRef FailureObjectRef `json:"nutanixMachineRef"`

	// machineRef is the Cluster API Machine, when it could be resolved.
	// +optional
	MachineRef *FailureObjectRef `json:"machineRef,omitempty"`

	// machineSetRef is the MachineSet above the Machine, when present.
	// +optional
	MachineSetRef *FailureObjectRef `json:"machineSetRef,omitempty"`

	// machineDeploymentRef is the MachineDeployment above worker machines.
	// The record is deliberately not owned by the MachineDeployment: control
	// plane machines have no MachineDeployment, and a future rollout of the
	// deployment must not delete the history.
	// +optional
	MachineDeploymentRef *FailureObjectRef `json:"machineDeploymentRef,omitempty"`

	// controlPlaneRef is the control plane object above control plane machines.
	// +optional
	ControlPlaneRef *FailureObjectRef `json:"controlPlaneRef,omitempty"`
}

// NutanixMachineFailureStatus is the preserved failure.
type NutanixMachineFailureStatus struct {
	// failureReason is the best known reason. See failureReasonSource.
	// +optional
	FailureReason string `json:"failureReason,omitempty"`

	// failureMessage is the best known error text.
	// +optional
	// +kubebuilder:validation:MaxLength=9000
	FailureMessage string `json:"failureMessage,omitempty"`

	// failureMessageTruncated is true when failureMessage was shortened.
	// +optional
	FailureMessageTruncated bool `json:"failureMessageTruncated,omitempty"`

	// failureReasonSource says where failureReason and failureMessage were copied from.
	// +optional
	FailureReasonSource string `json:"failureReasonSource,omitempty"`

	// machineFailureReason is status.failureReason of the NutanixMachine.
	// Empty when CAPX had not set it yet.
	// +optional
	MachineFailureReason string `json:"machineFailureReason,omitempty"`

	// machineFailureMessage is status.failureMessage of the NutanixMachine.
	// +optional
	// +kubebuilder:validation:MaxLength=9000
	MachineFailureMessage string `json:"machineFailureMessage,omitempty"`

	// failedResources are the Prism resource kinds the error is about, most
	// specific first.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	FailedResources []string `json:"failedResources,omitempty"`

	// involvedResources are the Prism resource kinds referenced by the machine.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	InvolvedResources []string `json:"involvedResources,omitempty"`

	// conditions are the failure conditions copied from the NutanixMachine.
	// Informational progress conditions are not copied.
	// +optional
	// +kubebuilder:validation:MaxItems=32
	Conditions []FailureConditionSnapshot `json:"conditions,omitempty"`

	// resourceContext is the machine configuration copied before deletion.
	// +optional
	ResourceContext MachineResourceContext `json:"resourceContext,omitzero"`

	// firstObservedTime is when this machine UID was first recorded as failing.
	// +optional
	FirstObservedTime metav1.Time `json:"firstObservedTime,omitempty"`

	// lastObservedTime is when the failure content or deletion state last changed.
	// +optional
	LastObservedTime metav1.Time `json:"lastObservedTime,omitempty"`

	// observationCount counts distinct failure-content updates for this machine UID.
	// +optional
	ObservationCount int32 `json:"observationCount,omitempty"`

	// machineDeleted is true after the NutanixMachine has been removed.
	// The record itself is kept.
	// +optional
	MachineDeleted bool `json:"machineDeleted,omitempty"`

	// machineDeletedTime is when the NutanixMachine removal was observed.
	// +optional
	MachineDeletedTime *metav1.Time `json:"machineDeletedTime,omitempty"`

	// failurePresentAtDeletion is true when the machine still had a failure
	// when it was removed. A recovered machine that is later deleted stays false.
	// +optional
	FailurePresentAtDeletion bool `json:"failurePresentAtDeletion,omitempty"`

	// recovered is true when a later observation found the failure cleared
	// while the NutanixMachine still existed.
	// +optional
	Recovered bool `json:"recovered,omitempty"`

	// recoveredTime is when the failure was observed cleared.
	// +optional
	RecoveredTime *metav1.Time `json:"recoveredTime,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:path=nutanixmachinefailures,shortName=nmfail,scope=Namespaced,categories=cluster-api
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:metadata:labels=clusterctl.cluster.x-k8s.io/move=
// +kubebuilder:printcolumn:name="Machine",type="string",JSONPath=".spec.nutanixMachineRef.name",description="NutanixMachine this record preserves"
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=".status.failureReason",description="Preserved failure reason"
// +kubebuilder:printcolumn:name="Resource",type="string",JSONPath=".status.failedResources[0]",description="Prism resource the error is about"
// +kubebuilder:printcolumn:name="Deleted",type="boolean",JSONPath=".status.machineDeleted",description="NutanixMachine has been removed"
// +kubebuilder:printcolumn:name="Recovered",type="boolean",JSONPath=".status.recovered",description="Failure cleared before deletion"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// NutanixMachineFailure preserves a NutanixMachine failure after Machine Health
// Check, or any other deleter, removes the Machine and its NutanixMachine.
// It is an extra record. It does not change NutanixMachine or Machine status.
type NutanixMachineFailure struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NutanixMachineFailureSpec   `json:"spec,omitempty"`
	Status NutanixMachineFailureStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NutanixMachineFailureList contains a list of NutanixMachineFailure.
type NutanixMachineFailureList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NutanixMachineFailure `json:"items"`
}

func init() {
	SchemeBuilder.Register(&NutanixMachineFailure{}, &NutanixMachineFailureList{})
}
