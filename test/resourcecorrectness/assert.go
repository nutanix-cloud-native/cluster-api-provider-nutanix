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

package resourcecorrectness

import (
	"fmt"
	"strings"
)

const providerIDPrefix = "nutanix://"

// AssertNoDuplicatesByName fails when more than one Prism VM shares a name.
func AssertNoDuplicatesByName(vms []VMInfo) Result {
	var r Result
	byName := map[string][]string{}
	for _, vm := range vms {
		byName[vm.Name] = append(byName[vm.Name], vm.ExtID)
	}
	for name, ids := range byName {
		if len(ids) > 1 {
			r.Violations = append(r.Violations, Violation{
				Kind:    KindDuplicateByName,
				Message: fmt.Sprintf("name %q maps to %d VMs", name, len(ids)),
				Detail:  strings.Join(ids, ","),
			})
		}
	}
	return r
}

// AssertNoOrphans fails when any VM remains after expected GC, or when a VM
// name is not in allowedNames (when allowedNames is non-nil).
func AssertNoOrphans(vms []VMInfo, allowedNames map[string]struct{}) Result {
	var r Result
	if allowedNames == nil {
		if len(vms) > 0 {
			names := make([]string, 0, len(vms))
			for _, vm := range vms {
				names = append(names, fmt.Sprintf("%s(%s)", vm.Name, vm.ExtID))
			}
			r.Violations = append(r.Violations, Violation{
				Kind:    KindOrphanVM,
				Message: fmt.Sprintf("%d orphan VM(s) remain after GC", len(vms)),
				Detail:  strings.Join(names, ","),
			})
		}
		return r
	}
	for _, vm := range vms {
		if _, ok := allowedNames[vm.Name]; !ok {
			r.Violations = append(r.Violations, Violation{
				Kind:    KindOrphanVM,
				Message: fmt.Sprintf("unexpected VM %q", vm.Name),
				Detail:  vm.ExtID,
			})
		}
	}
	return r
}

// AssertVMCount fails when the Prism VM count is not exactly want.
func AssertVMCount(vms []VMInfo, want int) Result {
	var r Result
	if len(vms) != want {
		r.Violations = append(r.Violations, Violation{
			Kind:    KindUnexpectedVMCount,
			Message: fmt.Sprintf("want %d Prism VM(s), got %d", want, len(vms)),
		})
	}
	return r
}

// AssertBijection checks 1:1 Machine/NutanixMachine ↔ Prism VM ownership for
// bindings that already have a vmUUID (provisioned / leftover-recorded).
func AssertBijection(bindings []Binding, vms []VMInfo) Result {
	var r Result
	r.Violations = append(r.Violations, AssertNoDuplicatesByName(vms).Violations...)

	byUUID := map[string]VMInfo{}
	byName := map[string][]VMInfo{}
	for _, vm := range vms {
		if prev, ok := byUUID[vm.ExtID]; ok {
			r.Violations = append(r.Violations, Violation{
				Kind:    KindDuplicateUUID,
				Message: fmt.Sprintf("UUID %s appears more than once", vm.ExtID),
				Detail:  prev.Name + "," + vm.Name,
			})
		}
		byUUID[vm.ExtID] = vm
		byName[vm.Name] = append(byName[vm.Name], vm)
	}

	seenUUID := map[string]string{} // uuid -> machine name
	for _, b := range bindings {
		if b.VMUUID == "" {
			continue
		}
		if other, ok := seenUUID[b.VMUUID]; ok {
			r.Violations = append(r.Violations, Violation{
				Kind:    KindDuplicateUUID,
				Message: fmt.Sprintf("machines %q and %q share vmUUID %s", other, b.MachineName, b.VMUUID),
			})
		}
		seenUUID[b.VMUUID] = b.MachineName

		wantProviderID := providerIDPrefix + b.VMUUID
		if b.ProviderID != "" && b.ProviderID != wantProviderID {
			r.Violations = append(r.Violations, Violation{
				Kind:    KindProviderIDMismatch,
				Message: fmt.Sprintf("machine %q providerID %q does not match vmUUID %s", b.MachineName, b.ProviderID, b.VMUUID),
			})
		}

		vm, ok := byUUID[b.VMUUID]
		if !ok {
			r.Violations = append(r.Violations, Violation{
				Kind:    KindMissingVM,
				Message: fmt.Sprintf("machine %q records vmUUID %s but Prism has no such VM", b.MachineName, b.VMUUID),
			})
			continue
		}
		expectedName := b.MachineName
		if expectedName == "" {
			expectedName = b.NutanixMachineName
		}
		if vm.Name != expectedName && vm.Name != b.NutanixMachineName {
			r.Violations = append(r.Violations, Violation{
				Kind:    KindBijectionBreak,
				Message: fmt.Sprintf("machine %q vmUUID %s has Prism name %q", b.MachineName, b.VMUUID, vm.Name),
			})
		}
	}
	return r
}

// MergeResults concatenates violations from multiple Results.
func MergeResults(parts ...Result) Result {
	var out Result
	for _, p := range parts {
		out.Violations = append(out.Violations, p.Violations...)
	}
	return out
}
