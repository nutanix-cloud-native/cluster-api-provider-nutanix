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

import "fmt"

// Binding is the expected Machine ↔ NutanixMachine ↔ Prism VM association.
type Binding struct {
	MachineName        string `json:"machineName"`
	NutanixMachineName string `json:"nutanixMachineName"`
	Namespace          string `json:"namespace"`
	VMUUID             string `json:"vmUUID,omitempty"`
	ProviderID         string `json:"providerID,omitempty"`
	Ready              bool   `json:"ready"`
}

// VMInfo is a minimal Prism VM view used by asserts. JSON tags match
// simulator.VMListEntry so GET /-/vms can decode directly.
type VMInfo struct {
	ExtID      string `json:"extId"`
	Name       string `json:"name"`
	PowerState string `json:"powerState,omitempty"`
}

// Kind classifies a resource-correctness violation.
type Kind string

const (
	KindDuplicateByName    Kind = "duplicate_by_name"
	KindDuplicateUUID      Kind = "duplicate_uuid"
	KindOrphanVM           Kind = "orphan_vm"
	KindMissingVM          Kind = "missing_vm"
	KindBijectionBreak     Kind = "bijection_break"
	KindProviderIDMismatch Kind = "provider_id_mismatch"
	KindUnexpectedVMCount  Kind = "unexpected_vm_count"
)

// Violation is one failed invariant check.
type Violation struct {
	Kind    Kind   `json:"kind"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
}

func (v Violation) Error() string {
	if v.Detail == "" {
		return fmt.Sprintf("%s: %s", v.Kind, v.Message)
	}
	return fmt.Sprintf("%s: %s (%s)", v.Kind, v.Message, v.Detail)
}

// Result aggregates violations from one checkpoint.
type Result struct {
	Violations []Violation `json:"violations"`
}

func (r Result) OK() bool { return len(r.Violations) == 0 }

func (r Result) Error() string {
	if r.OK() {
		return ""
	}
	msgs := make([]string, 0, len(r.Violations))
	for _, v := range r.Violations {
		msgs = append(msgs, v.Error())
	}
	return fmt.Sprintf("%d violation(s): %v", len(r.Violations), msgs)
}

// HasResourceViolation reports whether any violation is an orphan/duplicate/
// bijection class (as opposed to a harness timeout).
func (r Result) HasResourceViolation() bool {
	for _, v := range r.Violations {
		switch v.Kind {
		case KindDuplicateByName, KindDuplicateUUID, KindOrphanVM, KindMissingVM,
			KindBijectionBreak, KindProviderIDMismatch, KindUnexpectedVMCount:
			return true
		}
	}
	return false
}
