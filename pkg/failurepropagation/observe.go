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

// Package failurepropagation decides when a NutanixMachine failure should be
// copied onto a durable record, and builds that copy.
//
// The NutanixMachine controller is not modified. Callers pass the object they
// already observed and receive a status snapshot.
package failurepropagation

import (
	"strconv"
	"strings"
	"unicode/utf8"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	capiv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1" //nolint:staticcheck // condition severity still lives on the v1beta1 condition type
)

const (
	// VMCreateFailureCountAnnotation counts confirmed Prism CreateVm task failures.
	// It matches controllers.VMCreateFailureCountAnnotation. A test locks the two together.
	VMCreateFailureCountAnnotation = "capx.nutanix.com/vm-create-failure-count"

	// VMCreationTaskIDAnnotation holds the Prism task UUID of an in-flight VM create.
	// It matches controllers.VMCreationTaskIDAnnotation.
	VMCreationTaskIDAnnotation = "capx.nutanix.com/vm-creation-task-id"

	conditionSourceV1Beta1 = "v1beta1"
	conditionSourceV1Beta2 = "v1beta2"

	removedDuringVMCreateReason = "RemovedDuringVMCreate"
)

// Observation is what a caller should do with one NutanixMachine.
type Observation struct {
	// Status is the failure to store. Times and counters are left empty; the
	// caller preserves firstObservedTime and observationCount across updates.
	Status NutanixMachineFailureStatus

	// Record is true when Status should be created or updated.
	Record bool

	// Recovered is true when a previously stored failure is no longer present
	// and the machine itself still exists. Record is false in that case.
	Recovered bool
}

// Observe builds a failure snapshot from a NutanixMachine.
// deleted is true when the object is being or has been removed. A machine that
// is removed while a Prism VM create task is still in flight is recorded even
// though failureReason was never set, because that is the Machine Health Check
// window this layer exists to cover.
func Observe(nm *infrav1.NutanixMachine, deleted bool) Observation {
	if nm == nil {
		return Observation{}
	}

	conditions := failureConditions(nm)
	reason, message, source := failureText(nm, conditions)
	failed := classify(reason, message, conditions)
	if source == "" && deleted {
		if inProgress, ok := removedDuringVMCreate(nm); ok {
			return Observation{Status: inProgress, Record: true}
		}
		return Observation{}
	}
	if source == "" {
		// No failure to store. Ask the caller to mark an existing record recovered
		// when the machine still exists. A missing record makes that a no-op, so a
		// machine that has never failed does not create one.
		if !deleted && !hasFailureSignal(nm, conditions) {
			return Observation{Recovered: true}
		}
		return Observation{}
	}

	message, truncated := truncate(message, MaxFailureMessageLength)
	machineMessage, _ := truncate(deref(nm.Status.FailureMessage), MaxFailureMessageLength)
	status := NutanixMachineFailureStatus{
		FailureReason:            reason,
		FailureMessage:           message,
		FailureMessageTruncated:  truncated,
		FailureReasonSource:      source,
		MachineFailureReason:     deref(nm.Status.FailureReason),
		MachineFailureMessage:    machineMessage,
		FailedResources:          failed,
		InvolvedResources:        involvedResources(nm),
		Conditions:               conditions,
		ResourceContext:          resourceContext(nm),
		MachineDeleted:           deleted,
		FailurePresentAtDeletion: deleted,
	}
	return Observation{Status: status, Record: true}
}

func failureText(nm *infrav1.NutanixMachine, conditions []FailureConditionSnapshot) (reason, message, source string) {
	reason = deref(nm.Status.FailureReason)
	message = deref(nm.Status.FailureMessage)
	if reason != "" || message != "" {
		if reason == "" {
			reason = conditionReason(conditions)
		}
		if message == "" {
			message = longestMessage(conditions)
		}
		if reason == "" {
			reason = "CreateError"
		}
		return reason, message, FailureSourceMachineStatus
	}

	if msg := longestMessage(conditions); msg != "" || conditionReason(conditions) != "" {
		reason = conditionReason(conditions)
		if reason == "" {
			reason = "CreateError"
		}
		return reason, msg, FailureSourceCondition
	}

	if count := vmCreateFailureCount(nm); count > 0 {
		return "CreateError",
			"Prism VM create failed " + strconv.FormatInt(int64(count), 10) + " time(s); failureReason was not set on the NutanixMachine yet",
			FailureSourceAnnotation
	}
	return "", "", ""
}

func removedDuringVMCreate(nm *infrav1.NutanixMachine) (NutanixMachineFailureStatus, bool) {
	if nm.Status.Ready {
		return NutanixMachineFailureStatus{}, false
	}
	taskID := annotation(nm, VMCreationTaskIDAnnotation)
	if taskID == "" && vmCreateFailureCount(nm) == 0 {
		return NutanixMachineFailureStatus{}, false
	}
	message := "NutanixMachine " + nm.Namespace + "/" + nm.Name +
		" was removed while Prism VM creation had not finished."
	if taskID != "" {
		message += " Prism task " + taskID + " was still recorded on the machine."
	}
	message += " No NutanixMachine failureReason was set. The machine was removed before that status could be kept."
	return NutanixMachineFailureStatus{
		FailureReason:            removedDuringVMCreateReason,
		FailureMessage:           message,
		FailureReasonSource:      FailureSourceRemovedDuringVMCreate,
		FailedResources:          []string{FailureResourceVM},
		InvolvedResources:        involvedResources(nm),
		ResourceContext:          resourceContext(nm),
		MachineDeleted:           true,
		FailurePresentAtDeletion: true,
	}, true
}

func hasFailureSignal(nm *infrav1.NutanixMachine, conditions []FailureConditionSnapshot) bool {
	if deref(nm.Status.FailureReason) != "" || deref(nm.Status.FailureMessage) != "" {
		return true
	}
	if len(conditions) > 0 || vmCreateFailureCount(nm) > 0 {
		return true
	}
	return annotation(nm, VMCreationTaskIDAnnotation) != "" && !nm.Status.Ready
}

type messageRule struct {
	kind    string
	needles []string
}

// messageRules are ordered from the most specific resource to the generic VM
// create path. Phrases match the errors the NutanixMachine controller returns.
var messageRules = []messageRule{
	{FailureResourceGuestCustomization, []string{"guest customization"}},
	{FailureResourceBoot, []string{"boot type", "boottype"}},
	{FailureResourceCategory, []string{"category"}},
	{FailureResourceResourceGroup, []string{"resource group"}},
	{FailureResourceProject, []string{"project"}},
	{FailureResourceGPU, []string{"gpu"}},
	{FailureResourceStorageContainer, []string{"storage container"}},
	{FailureResourceDisk, []string{"data disk", "disk list", "systemdisksize", "system disk size", "system disk spec"}},
	{FailureResourceImage, []string{"image"}},
	{FailureResourceVMProfile, []string{"vm profile", "vmprofile", "from profile"}},
	{FailureResourceSubnet, []string{"subnet"}},
	{FailureResourceCluster, []string{"prism element", "cluster name or uuid"}},
	{FailureResourceFailureDomain, []string{"failure domain", "failuredomain", "nutanixmetro"}},
	{FailureResourceAddress, []string{"address"}},
	{FailureResourceVolumeGroup, []string{"volume group"}},
	{FailureResourcePrism, []string{"pc version", "credential", "unauthorized", "unauthenticated", "prism central", "prism client"}},
	{FailureResourceMachineConfig, []string{"memorysize", "vcpus per socket", "vcpu sockets"}},
	{FailureResourceVM, []string{
		"failed to create vm",
		"prism vm create",
		"powering on",
		"power on",
		"nil vm or extid",
		"custom attribute",
		"failed to deploy vm",
		"no vm returned",
	}},
}

func classify(reason, message string, conditions []FailureConditionSnapshot) []string {
	kinds := matchMessage(message)
	kinds = appendUnique(kinds, kindsFromConditions(conditions)...)
	kinds = appendUnique(kinds, kindsFromReason(reason)...)
	if len(kinds) == 0 {
		return []string{FailureResourceUnknown}
	}
	return kinds
}

func matchMessage(message string) []string {
	if message == "" {
		return nil
	}
	lower := strings.ToLower(message)
	var kinds []string
	for i := range messageRules {
		if containsAny(lower, messageRules[i].needles) {
			kinds = appendUnique(kinds, messageRules[i].kind)
		}
	}
	return kinds
}

func kindsFromReason(reason string) []string {
	switch reason {
	case "PowerOnError":
		return []string{FailureResourceVM}
	case removedDuringVMCreateReason:
		return []string{FailureResourceVM}
	default:
		return nil
	}
}

func kindsFromConditions(conditions []FailureConditionSnapshot) []string {
	var kinds []string
	for i := range conditions {
		switch conditions[i].Reason {
		case infrav1.VMProvisionedTaskFailed:
			kinds = appendUnique(kinds, FailureResourceVM)
		case infrav1.VMAddressesFailed:
			kinds = appendUnique(kinds, FailureResourceAddress)
		case infrav1.VMBootTypeInvalid:
			kinds = appendUnique(kinds, FailureResourceBoot)
		case infrav1.ProjectAssignationFailed:
			kinds = appendUnique(kinds, FailureResourceProject)
		case infrav1.VolumeGroupDetachFailed:
			kinds = appendUnique(kinds, FailureResourceVolumeGroup)
		case infrav1.ClusterCategoryCreationFailed:
			kinds = appendUnique(kinds, FailureResourceCategory)
		case infrav1.DeletionFailed:
			kinds = appendUnique(kinds, FailureResourceVM)
		}
	}
	return kinds
}

// progressReasons are conditions the machine controller sets while a machine is
// waiting on something else. They are not failures to preserve.
var progressReasons = map[string]struct{}{
	infrav1.ClusterInfrastructureNotReady: {},
	infrav1.BootstrapDataNotReady:         {},
	infrav1.ControlplaneNotInitialized:    {},
	capiv1beta1.DeletingReason:            {},
}

func failureConditions(nm *infrav1.NutanixMachine) []FailureConditionSnapshot {
	var out []FailureConditionSnapshot
	for i := range nm.Status.Conditions {
		c := nm.Status.Conditions[i]
		if _, skip := progressReasons[c.Reason]; skip {
			continue
		}
		if c.Severity != capiv1beta1.ConditionSeverityError && c.Severity != capiv1beta1.ConditionSeverityWarning {
			continue
		}
		if c.Status != corev1.ConditionFalse && c.Status != corev1.ConditionUnknown {
			continue
		}
		message, _ := truncate(c.Message, MaxConditionMessageLength)
		out = append(out, FailureConditionSnapshot{
			Source:   conditionSourceV1Beta1,
			Type:     string(c.Type),
			Status:   string(c.Status),
			Severity: string(c.Severity),
			Reason:   c.Reason,
			Message:  message,
		})
	}
	if nm.Status.V1Beta2 == nil {
		return out
	}
	for i := range nm.Status.V1Beta2.Conditions {
		c := nm.Status.V1Beta2.Conditions[i]
		if _, skip := progressReasons[c.Reason]; skip {
			continue
		}
		if c.Status != metav1.ConditionFalse || c.Message == "" {
			continue
		}
		message, _ := truncate(c.Message, MaxConditionMessageLength)
		out = append(out, FailureConditionSnapshot{
			Source:  conditionSourceV1Beta2,
			Type:    c.Type,
			Status:  string(c.Status),
			Reason:  c.Reason,
			Message: message,
		})
	}
	return out
}

func involvedResources(nm *infrav1.NutanixMachine) []string {
	var kinds []string
	kinds = appendUnique(kinds, FailureResourceVM)
	if nm.Spec.Image != nil || nm.Spec.ImageLookup != nil {
		kinds = appendUnique(kinds, FailureResourceImage)
	}
	if resourceRef(nm.Spec.Cluster) != nil {
		kinds = appendUnique(kinds, FailureResourceCluster)
	}
	if len(nm.Spec.Subnets) > 0 {
		kinds = appendUnique(kinds, FailureResourceSubnet)
	}
	if nm.Spec.Project != nil {
		kinds = appendUnique(kinds, FailureResourceProject)
	}
	if len(nm.Spec.AdditionalCategories) > 0 {
		kinds = appendUnique(kinds, FailureResourceCategory)
	}
	if len(nm.Spec.GPUs) > 0 {
		kinds = appendUnique(kinds, FailureResourceGPU)
	}
	if len(nm.Spec.DataDisks) > 0 {
		kinds = appendUnique(kinds, FailureResourceDisk)
	}
	if nm.Spec.VMProfile != nil {
		kinds = appendUnique(kinds, FailureResourceVMProfile)
	}
	if nm.Spec.BootType != "" {
		kinds = appendUnique(kinds, FailureResourceBoot)
	}
	if deref(nm.Status.FailureDomain) != "" {
		kinds = appendUnique(kinds, FailureResourceFailureDomain)
	}
	return kinds
}

func resourceContext(nm *infrav1.NutanixMachine) MachineResourceContext {
	ctx := MachineResourceContext{
		ProviderID:           nm.Spec.ProviderID,
		VmUUID:               nm.Status.VmUUID,
		FailureDomain:        deref(nm.Status.FailureDomain),
		Image:                resourceRefPtr(nm.Spec.Image),
		Cluster:              resourceRef(nm.Spec.Cluster),
		Project:              resourceRefPtr(nm.Spec.Project),
		VMProfile:            resourceRefPtr(nm.Spec.VMProfile),
		BootType:             string(nm.Spec.BootType),
		VCPUSockets:          nm.Spec.VCPUSockets,
		VCPUsPerSocket:       nm.Spec.VCPUsPerSocket,
		VMCreateTaskID:       annotation(nm, VMCreationTaskIDAnnotation),
		VMCreateFailureCount: vmCreateFailureCount(nm),
	}
	if !nm.Spec.SystemDiskSize.IsZero() {
		ctx.SystemDiskSize = nm.Spec.SystemDiskSize.String()
	}
	if !nm.Spec.MemorySize.IsZero() {
		ctx.MemorySize = nm.Spec.MemorySize.String()
	}
	ctx.ImageLookup = imageLookupRef(nm)
	ctx.Subnets = subnetRefs(nm)
	ctx.AdditionalCategories = categoryRefs(nm)
	ctx.DataDisks = dataDiskRefs(nm)
	ctx.GPUs = gpuRefs(nm)
	ctx.Addresses = addressSnapshots(nm)
	return ctx
}

func imageLookupRef(nm *infrav1.NutanixMachine) *FailureImageLookupRef {
	if nm.Spec.ImageLookup == nil {
		return nil
	}
	ref := &FailureImageLookupRef{BaseOS: nm.Spec.ImageLookup.BaseOS}
	if nm.Spec.ImageLookup.Format != nil {
		ref.Format = *nm.Spec.ImageLookup.Format
	}
	return ref
}

func subnetRefs(nm *infrav1.NutanixMachine) []FailureResourceRef {
	var refs []FailureResourceRef
	for i := range nm.Spec.Subnets {
		if ref := resourceRef(nm.Spec.Subnets[i]); ref != nil {
			refs = append(refs, *ref)
		}
	}
	return refs
}

func categoryRefs(nm *infrav1.NutanixMachine) []FailureCategoryRef {
	if len(nm.Spec.AdditionalCategories) == 0 {
		return nil
	}
	refs := make([]FailureCategoryRef, 0, len(nm.Spec.AdditionalCategories))
	for i := range nm.Spec.AdditionalCategories {
		refs = append(refs, FailureCategoryRef{
			Key:   nm.Spec.AdditionalCategories[i].Key,
			Value: nm.Spec.AdditionalCategories[i].Value,
		})
	}
	return refs
}

func dataDiskRefs(nm *infrav1.NutanixMachine) []FailureDiskRef {
	if len(nm.Spec.DataDisks) == 0 {
		return nil
	}
	refs := make([]FailureDiskRef, 0, len(nm.Spec.DataDisks))
	for i := range nm.Spec.DataDisks {
		disk := nm.Spec.DataDisks[i]
		ref := FailureDiskRef{DiskSize: disk.DiskSize.String()}
		if disk.DeviceProperties != nil {
			ref.DeviceType = string(disk.DeviceProperties.DeviceType)
			ref.AdapterType = string(disk.DeviceProperties.AdapterType)
			ref.DeviceIndex = ptr.To(disk.DeviceProperties.DeviceIndex)
		}
		if disk.StorageConfig != nil && disk.StorageConfig.StorageContainer != nil {
			ref.StorageContainer = resourceRefPtr(disk.StorageConfig.StorageContainer)
		}
		ref.DataSource = resourceRefPtr(disk.DataSource)
		refs = append(refs, ref)
	}
	return refs
}

func gpuRefs(nm *infrav1.NutanixMachine) []FailureResourceRef {
	if len(nm.Spec.GPUs) == 0 {
		return nil
	}
	refs := make([]FailureResourceRef, 0, len(nm.Spec.GPUs))
	for i := range nm.Spec.GPUs {
		gpu := nm.Spec.GPUs[i]
		ref := FailureResourceRef{Type: string(gpu.Type), DeviceID: gpu.DeviceID}
		if gpu.Name != nil {
			ref.Name = *gpu.Name
		}
		if gpu.Profile != nil {
			if profile := resourceRef(*gpu.Profile); profile != nil {
				if ref.Name == "" {
					ref.Name = profile.Name
				}
				if ref.UUID == "" {
					ref.UUID = profile.UUID
				}
			}
		}
		refs = append(refs, ref)
	}
	return refs
}

func addressSnapshots(nm *infrav1.NutanixMachine) []FailureAddressSnapshot {
	if len(nm.Status.Addresses) == 0 {
		return nil
	}
	snapshots := make([]FailureAddressSnapshot, 0, len(nm.Status.Addresses))
	for i := range nm.Status.Addresses {
		snapshots = append(snapshots, FailureAddressSnapshot{
			Type:    string(nm.Status.Addresses[i].Type),
			Address: nm.Status.Addresses[i].Address,
		})
	}
	return snapshots
}

func resourceRefPtr(in *infrav1.NutanixResourceIdentifier) *FailureResourceRef {
	if in == nil {
		return nil
	}
	return resourceRef(*in)
}

func resourceRef(in infrav1.NutanixResourceIdentifier) *FailureResourceRef {
	ref := &FailureResourceRef{Type: string(in.Type)}
	if in.Name != nil {
		ref.Name = *in.Name
	}
	if in.UUID != nil {
		ref.UUID = *in.UUID
	}
	if ref.Type == "" && ref.Name == "" && ref.UUID == "" {
		return nil
	}
	return ref
}

func conditionReason(conditions []FailureConditionSnapshot) string {
	for i := range conditions {
		if conditions[i].Reason != "" {
			return conditions[i].Reason
		}
	}
	return ""
}

func longestMessage(conditions []FailureConditionSnapshot) string {
	best := ""
	for i := range conditions {
		if len(conditions[i].Message) > len(best) {
			best = conditions[i].Message
		}
	}
	return best
}

func vmCreateFailureCount(nm *infrav1.NutanixMachine) int32 {
	raw := annotation(nm, VMCreateFailureCountAnnotation)
	if raw == "" {
		return 0
	}
	n, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || n < 0 {
		return 0
	}
	return int32(n)
}

func annotation(nm *infrav1.NutanixMachine, key string) string {
	if nm.Annotations == nil {
		return ""
	}
	return nm.Annotations[key]
}

func deref(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func containsAny(haystack string, needles []string) bool {
	for _, needle := range needles {
		if strings.Contains(haystack, needle) {
			return true
		}
	}
	return false
}

func appendUnique(dst []string, values ...string) []string {
	seen := make(map[string]struct{}, len(dst))
	for _, existing := range dst {
		seen[existing] = struct{}{}
	}
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		dst = append(dst, value)
	}
	return dst
}

func truncate(message string, maxLen int) (string, bool) {
	if maxLen <= 0 || len(message) <= maxLen {
		return message, false
	}
	const suffix = "…[truncated]"
	if maxLen <= len(suffix) {
		return suffix[:maxLen], true
	}
	cut := maxLen - len(suffix)
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut] + suffix, true
}
