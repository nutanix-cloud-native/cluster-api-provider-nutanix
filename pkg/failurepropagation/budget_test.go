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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestFitRecordsDropsOldestDeletedBeforeLive(t *testing.T) {
	t.Parallel()
	now := time.Now()
	live := sizedRecord("live", now, false)
	older := sizedRecord("old-deleted", now.Add(-2*time.Hour), true)
	newer := sizedRecord("new-deleted", now.Add(-time.Hour), true)
	records := []FailureRecord{live, newer, older}
	raw, err := json.Marshal(FailureDocument{Records: records[:2]})
	require.NoError(t, err)

	kept, dropped := fitRecords(records, len(raw), nil)
	require.Len(t, dropped, 1)
	assert.Equal(t, types.UID("old-deleted"), dropped[0].Spec.NutanixMachineRef.UID)
	require.Len(t, kept, 2)
	assert.Equal(t, types.UID("live"), kept[0].Spec.NutanixMachineRef.UID)
	assert.Equal(t, types.UID("new-deleted"), kept[1].Spec.NutanixMachineRef.UID)
	fitted, err := json.Marshal(FailureDocument{Records: kept})
	require.NoError(t, err)
	assert.LessOrEqual(t, len(fitted), len(raw))
}

func TestFitRecordsDropsOldestLiveWhenDeletesAreGone(t *testing.T) {
	t.Parallel()
	now := time.Now()
	older := sizedRecord("older-live", now.Add(-time.Hour), false)
	newer := sizedRecord("newer-live", now, false)
	records := []FailureRecord{newer, older}
	one, err := json.Marshal(FailureDocument{Records: records[:1]})
	require.NoError(t, err)

	kept, dropped := fitRecords(records, len(one), nil)
	require.Len(t, dropped, 1)
	assert.Equal(t, types.UID("older-live"), dropped[0].Spec.NutanixMachineRef.UID)
	require.Len(t, kept, 1)
	assert.Equal(t, types.UID("newer-live"), kept[0].Spec.NutanixMachineRef.UID)
}

func TestFitRecordsKeepsTheLastStoredRecord(t *testing.T) {
	t.Parallel()
	stored := sizedRecord("stored", time.Now(), false)
	olderIncoming := sizedRecord("incoming", time.Now().Add(-time.Hour), false)

	kept, dropped := fitRecords([]FailureRecord{stored, olderIncoming}, 1, storedUIDs([]FailureRecord{stored}))
	require.Len(t, dropped, 1)
	assert.Equal(t, types.UID("incoming"), dropped[0].Spec.NutanixMachineRef.UID)
	require.Len(t, kept, 1)
	assert.Equal(t, types.UID("stored"), kept[0].Spec.NutanixMachineRef.UID)

	kept, dropped = fitRecords([]FailureRecord{stored}, 1, storedUIDs([]FailureRecord{stored}))
	assert.Empty(t, dropped)
	require.Len(t, kept, 1)
	assert.Equal(t, types.UID("stored"), kept[0].Spec.NutanixMachineRef.UID)
}

func TestAnnotationBudgetShrinksForOtherAnnotations(t *testing.T) {
	t.Parallel()
	assert.Equal(t, MaxAnnotationBytes, AnnotationBudget(nil))
	annotations := map[string]string{"unrelated": strings.Repeat("a", 200*1024)}
	budget := AnnotationBudget(annotations)
	assert.Less(t, budget, MaxAnnotationBytes)
	assert.Equal(t, AnnotationSizeLimit-len(AnnotationKey)-len("unrelated")-200*1024-AnnotationMargin, budget)
	assert.Zero(t, AnnotationBudget(map[string]string{"unrelated": strings.Repeat("a", AnnotationSizeLimit)}))
}

func sizedRecord(uid string, when time.Time, deleted bool) FailureRecord {
	status := NutanixMachineFailureStatus{
		FailureReason:     "CreateError",
		FailureMessage:    strings.Repeat("x", 2048),
		FirstObservedTime: metav1.NewTime(when),
		LastObservedTime:  metav1.NewTime(when),
		MachineDeleted:    deleted,
	}
	if deleted {
		deletedAt := metav1.NewTime(when)
		status.MachineDeletedTime = &deletedAt
	}
	return FailureRecord{
		Spec:   NutanixMachineFailureSpec{NutanixMachineRef: FailureObjectRef{Name: uid, UID: types.UID(uid)}},
		Status: status,
	}
}
