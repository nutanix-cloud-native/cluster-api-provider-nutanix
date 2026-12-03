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
	Status infrav1.NutanixMachineFailureStatus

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

	message, truncated := truncate(message, infrav1.MaxFailureMessageLength)
	status := infrav1.NutanixMachineFailureStatus{
		FailureReason:            reason,
		FailureMessage:           message,
		FailureMessageTruncated:  truncated,
		FailureReasonSource:      source,
		MachineFailureReason:     deref(nm.Status.FailureReason),
		MachineFailureMessage:    deref(nm.Status.FailureMessage),
		FailedResources:          failed,
		InvolvedResources:        involvedResources(nm),
		Conditions:               conditions,
		ResourceContext:          resourceContext(nm),
		MachineDeleted:           deleted,
		FailurePresentAtDeletion: deleted,
	}
	return Observation{Status: status, Record: true}
}

func failureText(nm *infrav1.NutanixMachine, conditions []infrav1.FailureConditionSnapshot) (reason, message, source string) {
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
		return reason, message, infrav1.FailureSourceMachineStatus
	}

	if msg := longestMessage(conditions); msg != "" || conditionReason(conditions) != "" {
		reason = conditionReason(conditions)
		if reason == "" {
			reason = "CreateError"
		}
		return reason, msg, infrav1.FailureSourceCondition
	}

	if count := vmCreateFailureCount(nm); count > 0 {
		return "CreateError",
			"Prism VM create failed " + strconv.Itoa(count) + " time(s); failureReason was not set on the NutanixMachine yet",
			infrav1.FailureSourceAnnotation
	}
	return "", "", ""
}

func removedDuringVMCreate(nm *infrav1.NutanixMachine) (infrav1.NutanixMachineFailureStatus, bool) {
	if nm.Status.Ready {
		return infrav1.NutanixMachineFailureStatus{}, false
	}
	taskID := annotation(nm, VMCreationTaskIDAnnotation)
	if taskID == "" && vmCreateFailureCount(nm) == 0 {
		return infrav1.NutanixMachineFailureStatus{}, false
	}
	message := "NutanixMachine " + nm.Namespace + "/" + nm.Name +
		" was removed while Prism VM creation had not finished."
	if taskID != "" {
		message += " Prism task " + taskID + " was still recorded on the machine."
	}
	message += " No NutanixMachine failureReason was set. The machine was removed before that status could be kept."
	return infrav1.NutanixMachineFailureStatus{
		FailureReason:            removedDuringVMCreateReason,
		FailureMessage:           message,
		FailureReasonSource:      infrav1.FailureSourceRemovedDuringVMCreate,
		FailedResources:          []string{infrav1.FailureResourceVM},
		InvolvedResources:        involvedResources(nm),
		ResourceContext:          resourceContext(nm),
		MachineDeleted:           true,
		FailurePresentAtDeletion: true,
	}, true
}

func hasFailureSignal(nm *infrav1.NutanixMachine, conditions []infrav1.FailureConditionSnapshot) bool {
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
	{infrav1.FailureResourceGuestCustomization, []string{"guest customization"}},
	{infrav1.FailureResourceBoot, []string{"boot type", "boottype"}},
	{infrav1.FailureResourceCategory, []string{"category"}},
	{infrav1.FailureResourceResourceGroup, []string{"resource group"}},
	{infrav1.FailureResourceProject, []string{"project"}},
	{infrav1.FailureResourceGPU, []string{"gpu"}},
	{infrav1.FailureResourceStorageContainer, []string{"storage container"}},
	{infrav1.FailureResourceDisk, []string{"data disk", "disk list", "systemdisksize"}},
	{infrav1.FailureResourceImage, []string{"image"}},
	{infrav1.FailureResourceVMProfile, []string{"vm profile", "vmprofile", "from profile"}},
	{infrav1.FailureResourceSubnet, []string{"subnet"}},
	{infrav1.FailureResourceFailureDomain, []string{"failure domain", "failuredomain", "nutanixmetro"}},
	{infrav1.FailureResourceAddress, []string{"address"}},
	{infrav1.FailureResourceVolumeGroup, []string{"volume group"}},
	{infrav1.FailureResourcePrism, []string{"pc version", "credential", "unauthorized", "unauthenticated", "prism central", "prism client"}},
	{infrav1.FailureResourceMachineConfig, []string{"memorysize", "vcpus per socket", "vcpu sockets"}},
	{infrav1.FailureResourceVM, []string{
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

func classify(reason, message string, conditions []infrav1.FailureConditionSnapshot) []string {
	kinds := matchMessage(message)
	kinds = appendUnique(kinds, kindsFromConditions(conditions)...)
	kinds = appendUnique(kinds, kindsFromReason(reason)...)
	if len(kinds) == 0 {
		return []string{infrav1.FailureResourceUnknown}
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
		return []string{infrav1.FailureResourceVM}
	case removedDuringVMCreateReason:
		return []string{infrav1.FailureResourceVM}
	default:
		return nil
	}
}

func kindsFromConditions(conditions []infrav1.FailureConditionSnapshot) []string {
	var kinds []string
	for i := range conditions {
		switch conditions[i].Reason {
		case infrav1.VMProvisionedTaskFailed:
			kinds = appendUnique(kinds, infrav1.FailureResourceVM)
		case infrav1.VMAddressesFailed:
			kinds = appendUnique(kinds, infrav1.FailureResourceAddress)
		case infrav1.VMBootTypeInvalid:
			kinds = appendUnique(kinds, infrav1.FailureResourceBoot)
		case infrav1.ProjectAssignationFailed:
			kinds = appendUnique(kinds, infrav1.FailureResourceProject)
		case infrav1.VolumeGroupDetachFailed:
			kinds = appendUnique(kinds, infrav1.FailureResourceVolumeGroup)
		case infrav1.ClusterCategoryCreationFailed:
			kinds = appendUnique(kinds, infrav1.FailureResourceCategory)
		case infrav1.DeletionFailed:
			kinds = appendUnique(kinds, infrav1.FailureResourceVM)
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

func failureConditions(nm *infrav1.NutanixMachine) []infrav1.FailureConditionSnapshot {
	var out []infrav1.FailureConditionSnapshot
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
		out = append(out, infrav1.FailureConditionSnapshot{
			Source:   conditionSourceV1Beta1,
			Type:     string(c.Type),
			Status:   string(c.Status),
			Severity: string(c.Severity),
			Reason:   c.Reason,
			Message:  c.Message,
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
		out = append(out, infrav1.FailureConditionSnapshot{
			Source:  conditionSourceV1Beta2,
			Type:    c.Type,
			Status:  string(c.Status),
			Reason:  c.Reason,
			Message: c.Message,
		})
	}
	return out
}

func involvedResources(nm *infrav1.NutanixMachine) []string {
	var kinds []string
	kinds = appendUnique(kinds, infrav1.FailureResourceVM)
	if nm.Spec.Image != nil || nm.Spec.ImageLookup != nil {
		kinds = appendUnique(kinds, infrav1.FailureResourceImage)
	}
	if resourceRef(nm.Spec.Cluster) != nil {
		kinds = appendUnique(kinds, infrav1.FailureResourceCluster)
	}
	if len(nm.Spec.Subnets) > 0 {
		kinds = appendUnique(kinds, infrav1.FailureResourceSubnet)
	}
	if nm.Spec.Project != nil {
		kinds = appendUnique(kinds, infrav1.FailureResourceProject)
	}
	if len(nm.Spec.AdditionalCategories) > 0 {
		kinds = appendUnique(kinds, infrav1.FailureResourceCategory)
	}
	if len(nm.Spec.GPUs) > 0 {
		kinds = appendUnique(kinds, infrav1.FailureResourceGPU)
	}
	if len(nm.Spec.DataDisks) > 0 {
		kinds = appendUnique(kinds, infrav1.FailureResourceDisk)
	}
	if nm.Spec.VMProfile != nil {
		kinds = appendUnique(kinds, infrav1.FailureResourceVMProfile)
	}
	if nm.Spec.BootType != "" {
		kinds = appendUnique(kinds, infrav1.FailureResourceBoot)
	}
	if deref(nm.Status.FailureDomain) != "" {
		kinds = appendUnique(kinds, infrav1.FailureResourceFailureDomain)
	}
	return kinds
}

func resourceContext(nm *infrav1.NutanixMachine) infrav1.MachineResourceContext {
	ctx := infrav1.MachineResourceContext{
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
		VMCreateFailureCount: int32(vmCreateFailureCount(nm)),
	}
	if !nm.Spec.SystemDiskSize.IsZero() {
		ctx.SystemDiskSize = nm.Spec.SystemDiskSize.String()
	}
	if !nm.Spec.MemorySize.IsZero() {
		ctx.MemorySize = nm.Spec.MemorySize.String()
	}
	if nm.Spec.ImageLookup != nil {
		ctx.ImageLookup = &infrav1.FailureImageLookupRef{BaseOS: nm.Spec.ImageLookup.BaseOS}
		if nm.Spec.ImageLookup.Format != nil {
			ctx.ImageLookup.Format = *nm.Spec.ImageLookup.Format
		}
	}
	for i := range nm.Spec.Subnets {
		if ref := resourceRef(nm.Spec.Subnets[i]); ref != nil {
			ctx.Subnets = append(ctx.Subnets, *ref)
		}
	}
	for i := range nm.Spec.AdditionalCategories {
		ctx.AdditionalCategories = append(ctx.AdditionalCategories, infrav1.FailureCategoryRef{
			Key:   nm.Spec.AdditionalCategories[i].Key,
			Value: nm.Spec.AdditionalCategories[i].Value,
		})
	}
	for i := range nm.Spec.DataDisks {
		disk := nm.Spec.DataDisks[i]
		ref := infrav1.FailureDiskRef{DiskSize: disk.DiskSize.String()}
		if disk.DeviceProperties != nil {
			ref.DeviceType = string(disk.DeviceProperties.DeviceType)
			ref.AdapterType = string(disk.DeviceProperties.AdapterType)
			ref.DeviceIndex = ptr.To(disk.DeviceProperties.DeviceIndex)
		}
		if disk.StorageConfig != nil && disk.StorageConfig.StorageContainer != nil {
			ref.StorageContainer = resourceRefPtr(disk.StorageConfig.StorageContainer)
		}
		ref.DataSource = resourceRefPtr(disk.DataSource)
		ctx.DataDisks = append(ctx.DataDisks, ref)
	}
	for i := range nm.Spec.GPUs {
		gpu := nm.Spec.GPUs[i]
		ref := infrav1.FailureResourceRef{Type: string(gpu.Type), DeviceID: gpu.DeviceID}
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
		ctx.GPUs = append(ctx.GPUs, ref)
	}
	for i := range nm.Status.Addresses {
		ctx.Addresses = append(ctx.Addresses, infrav1.FailureAddressSnapshot{
			Type:    string(nm.Status.Addresses[i].Type),
			Address: nm.Status.Addresses[i].Address,
		})
	}
	return ctx
}

func resourceRefPtr(in *infrav1.NutanixResourceIdentifier) *infrav1.FailureResourceRef {
	if in == nil {
		return nil
	}
	return resourceRef(*in)
}

func resourceRef(in infrav1.NutanixResourceIdentifier) *infrav1.FailureResourceRef {
	ref := &infrav1.FailureResourceRef{Type: string(in.Type)}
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

func conditionReason(conditions []infrav1.FailureConditionSnapshot) string {
	for i := range conditions {
		if conditions[i].Reason != "" {
			return conditions[i].Reason
		}
	}
	return ""
}

func longestMessage(conditions []infrav1.FailureConditionSnapshot) string {
	best := ""
	for i := range conditions {
		if len(conditions[i].Message) > len(best) {
			best = conditions[i].Message
		}
	}
	return best
}

func vmCreateFailureCount(nm *infrav1.NutanixMachine) int {
	raw := annotation(nm, VMCreateFailureCountAnnotation)
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0
	}
	return n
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
	cut := maxLen
	if cut > len(message) {
		cut = len(message)
	}
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut] + suffix, true
}
