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
	"sort"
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
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ids := byName[name]
		if len(ids) > 1 {
			sorted := append([]string(nil), ids...)
			sort.Strings(sorted)
			r.Violations = append(r.Violations, Violation{
				Kind:    KindDuplicateByName,
				Message: fmt.Sprintf("name %q maps to %d VMs", name, len(ids)),
				Detail:  strings.Join(sorted, ","),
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
			sort.Strings(names)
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

// AssertBijection checks 1:1 Machine/NutanixMachine ↔ Prism VM ownership.
// Bindings with a vmUUID must map to exactly one Prism VM; every Prism VM must
// either match a bound UUID or the Machine name of a binding that has not
// recorded a UUID yet.
func AssertBijection(bindings []Binding, vms []VMInfo) Result {
	var r Result
	r.Violations = append(r.Violations, AssertNoDuplicatesByName(vms).Violations...)

	byUUID := map[string]VMInfo{}
	for _, vm := range vms {
		if prev, ok := byUUID[vm.ExtID]; ok {
			r.Violations = append(r.Violations, Violation{
				Kind:    KindDuplicateUUID,
				Message: fmt.Sprintf("UUID %s appears more than once", vm.ExtID),
				Detail:  prev.Name + "," + vm.Name,
			})
		}
		byUUID[vm.ExtID] = vm
	}

	boundUUIDs := map[string]string{}   // uuid -> machine name
	pendingNames := map[string]string{} // machine name -> nutanixmachine (no uuid yet)
	for _, b := range bindings {
		expectedName := b.MachineName
		if expectedName == "" {
			expectedName = b.NutanixMachineName
		}
		if b.VMUUID == "" {
			if expectedName != "" {
				pendingNames[expectedName] = b.NutanixMachineName
			}
			continue
		}
		if other, ok := boundUUIDs[b.VMUUID]; ok {
			r.Violations = append(r.Violations, Violation{
				Kind:    KindDuplicateUUID,
				Message: fmt.Sprintf("machines %q and %q share vmUUID %s", other, b.MachineName, b.VMUUID),
			})
		}
		boundUUIDs[b.VMUUID] = b.MachineName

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
		if vm.Name != expectedName && vm.Name != b.NutanixMachineName {
			r.Violations = append(r.Violations, Violation{
				Kind:    KindBijectionBreak,
				Message: fmt.Sprintf("machine %q vmUUID %s has Prism name %q", b.MachineName, b.VMUUID, vm.Name),
			})
		}
	}

	// Reverse: every Prism VM must be claimed by a binding.
	for _, vm := range vms {
		if _, ok := boundUUIDs[vm.ExtID]; ok {
			continue
		}
		if _, ok := pendingNames[vm.Name]; ok {
			continue
		}
		r.Violations = append(r.Violations, Violation{
			Kind:    KindOrphanVM,
			Message: fmt.Sprintf("Prism VM %q (%s) is not referenced by any Machine/NutanixMachine", vm.Name, vm.ExtID),
		})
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
