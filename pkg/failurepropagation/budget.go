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
	"encoding/json"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// AnnotationBudget is how many bytes of failure JSON the parent can take.
// It never exceeds MaxAnnotationBytes, and it shrinks by the bytes already
// used by the parent's other annotations.
func AnnotationBudget(annotations map[string]string) int {
	used := len(AnnotationKey)
	for key, value := range annotations {
		if key == AnnotationKey {
			continue
		}
		used += len(key) + len(value)
	}
	budget := AnnotationSizeLimit - used - AnnotationMargin
	if budget > MaxAnnotationBytes {
		budget = MaxAnnotationBytes
	}
	if budget < 0 {
		return 0
	}
	return budget
}

// FitRecords drops records until the JSON document fits in MaxAnnotationBytes.
// Oldest deleted records go first. If the document is still too big, oldest
// records are dropped even when the machine is still live. stored records are
// the ones already on the parent. The last of those is kept even when it does
// not fit, so a good annotation is not replaced by an empty document.
func FitRecords(records []FailureRecord, stored []FailureRecord) (kept, dropped []FailureRecord) {
	return fitRecords(records, MaxAnnotationBytes, storedUIDs(stored))
}

// FitRecordsWithin is FitRecords with the caller's byte budget.
func FitRecordsWithin(records []FailureRecord, budget int, stored []FailureRecord) (kept, dropped []FailureRecord) {
	return fitRecords(records, budget, storedUIDs(stored))
}

func fitRecords(records []FailureRecord, budget int, stored map[types.UID]struct{}) (kept, dropped []FailureRecord) {
	kept = records
	for {
		raw, err := json.Marshal(FailureDocument{Records: kept})
		if err != nil || len(raw) <= budget || len(kept) == 0 {
			return kept, dropped
		}
		idx := oldestBudgetIndex(kept)
		if lastStoredRecord(kept, idx, stored) {
			return kept, dropped
		}
		dropped = append(dropped, kept[idx])
		next := make([]FailureRecord, 0, len(kept)-1)
		next = append(next, kept[:idx]...)
		next = append(next, kept[idx+1:]...)
		kept = next
	}
}

func storedUIDs(records []FailureRecord) map[types.UID]struct{} {
	if len(records) == 0 {
		return nil
	}
	stored := make(map[types.UID]struct{}, len(records))
	for i := range records {
		if uid := records[i].Spec.NutanixMachineRef.UID; uid != "" {
			stored[uid] = struct{}{}
		}
	}
	return stored
}

func lastStoredRecord(records []FailureRecord, idx int, stored map[types.UID]struct{}) bool {
	uid := records[idx].Spec.NutanixMachineRef.UID
	if _, ok := stored[uid]; !ok {
		return false
	}
	for i := range records {
		if i == idx {
			continue
		}
		if _, ok := stored[records[i].Spec.NutanixMachineRef.UID]; ok {
			return false
		}
	}
	return true
}

func oldestBudgetIndex(records []FailureRecord) int {
	best := -1
	for i := range records {
		if !records[i].Status.MachineDeleted {
			continue
		}
		if best < 0 || budgetTime(records[i]).Before(budgetTime(records[best])) {
			best = i
		}
	}
	if best >= 0 {
		return best
	}
	best = 0
	for i := 1; i < len(records); i++ {
		if budgetTime(records[i]).Before(budgetTime(records[best])) {
			best = i
		}
	}
	return best
}

func budgetTime(record FailureRecord) time.Time {
	if record.Status.MachineDeletedTime != nil && !record.Status.MachineDeletedTime.IsZero() {
		return record.Status.MachineDeletedTime.Time
	}
	if !record.Status.LastObservedTime.IsZero() {
		return record.Status.LastObservedTime.Time
	}
	return record.Status.FirstObservedTime.Time
}
