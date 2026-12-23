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
	"errors"
	"fmt"
	"testing"

	"github.com/nutanix-cloud-native/prism-go-client/converged"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClassifyError_HTTP500WithVMM10000IsRetriable(t *testing.T) {
	err := &converged.APIError{
		Kind:         converged.ErrInternal,
		StatusCode:   500,
		PrismMessage: []converged.PrismMessage{{Code: "VMM-10000", Message: "internal error"}},
	}
	assert.Equal(t, ClassRetriable, ClassifyError(err))
}

func TestClassifyError_HTTP400WithVMM10000IsTerminal(t *testing.T) {
	err := &converged.APIError{
		Kind:         nil,
		StatusCode:   400,
		PrismMessage: []converged.PrismMessage{{Code: "VMM-10000", Message: "internal error"}},
	}
	assert.Equal(t, ClassTerminal, ClassifyError(err))
}

func TestClassifyError_TaskOnlyVMM10000IsRetriable(t *testing.T) {
	err := &converged.TaskFailedError{
		TaskUUID: "task-1",
		Messages: []converged.PrismMessage{{Code: "VMM-10000", Message: "internal error"}},
	}
	assert.Equal(t, ClassRetriable, ClassifyError(err))
}

func TestIsGPUInsufficientResources(t *testing.T) {
	task := func(codes ...string) error {
		msgs := make([]converged.PrismMessage, 0, len(codes))
		for _, c := range codes {
			msgs = append(msgs, converged.PrismMessage{Code: c})
		}
		return &converged.TaskFailedError{TaskUUID: "task-1", Messages: msgs}
	}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "task with VMM-30804", err: task("VMM-30804"), want: true},
		{name: "sync 400 with VMM-30804", err: &converged.APIError{StatusCode: 400, PrismMessage: []converged.PrismMessage{{Code: "VMM-30804"}}}, want: true},
		{name: "VMM-30804 with VMM-10000", err: task("VMM-10000", "VMM-30804"), want: true},
		{name: "VMM-30804 on a child subtask", err: &EnrichedTaskError{
			Err:      task("VMM-10011"),
			Parent:   []converged.PrismMessage{{Code: "VMM-10011"}},
			Children: []converged.PrismMessage{{Code: "VMM-30804"}},
		}, want: true},
		{name: "power-on VMM-31304 insufficient PCIe devices", err: task("VMM-31304"), want: true},
		{name: "VMM-31304 on a child subtask", err: &EnrichedTaskError{
			Err:      task("VMM-10011"),
			Parent:   []converged.PrismMessage{{Code: "VMM-10011"}},
			Children: []converged.PrismMessage{{Code: "VMM-31304"}},
		}, want: true},
		{name: "another terminal code wins", err: task("VMM-30804", "VMM-30102"), want: false},
		{name: "another terminal code wins over VMM-31304", err: task("VMM-31304", "VMM-30102"), want: false},
		{name: "other RESOURCE_SHORTAGE_ERROR code", err: task("VMM-31306"), want: false},
		{name: "no GPU code", err: task("VMM-34418"), want: false},
		{name: "code in message text only", err: &converged.TaskFailedError{TaskUUID: "t", Messages: []converged.PrismMessage{{Message: "VMM-30804"}}}, want: false},
		{name: "nil", err: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsGPUInsufficientResources(tt.err))
		})
	}
}

func TestIsCapacityShortage(t *testing.T) {
	task := func(codes ...string) error {
		msgs := make([]converged.PrismMessage, 0, len(codes))
		for _, c := range codes {
			msgs = append(msgs, converged.PrismMessage{Code: c})
		}
		return &converged.TaskFailedError{TaskUUID: "task-1", Messages: msgs}
	}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "VMM-34418 no schedulable host", err: task("VMM-34418"), want: true},
		{name: "VMM-30118 insufficient resources", err: task("VMM-30118"), want: true},
		{name: "VMM-31304 resource shortage", err: task("VMM-31304"), want: true},
		{name: "VMM-30804 GPU insufficient", err: task("VMM-30804"), want: true},
		{name: "child VMM-34418", err: &EnrichedTaskError{
			Err:      task("VMM-10011"),
			Parent:   []converged.PrismMessage{{Code: "VMM-10011"}},
			Children: []converged.PrismMessage{{Code: "VMM-34418"}},
		}, want: true},
		{name: "another terminal code wins", err: task("VMM-34418", "VMM-30102"), want: false},
		{name: "VMM-34418 with VMM-10000", err: task("VMM-10000", "VMM-34418"), want: true},
		{name: "retriable non-capacity", err: task("VMM-10011"), want: false},
		{name: "ENTITY_MISMATCH not capacity", err: task("VMM-30710"), want: false},
		{name: "terminal invalid argument", err: task("VMM-30102"), want: false},
		{name: "nil", err: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsCapacityShortage(tt.err))
		})
	}
}

func TestCapacityShortageCodesAreRetriable(t *testing.T) {
	for code := range capacityShortageCodes {
		t.Run(code, func(t *testing.T) {
			class, ok := lookupCode(code)
			require.True(t, ok, "capacity code must be in the VMM code table")
			assert.Equal(t, ClassRetriable, class)
		})
	}
}

func TestClassifyError_TaskVMM10000OnParentAndChildIsRetriable(t *testing.T) {
	parent := []converged.PrismMessage{{Code: "VMM-10000", Message: "internal error"}}
	err := &EnrichedTaskError{
		Err:      &converged.TaskFailedError{TaskUUID: "task-1", Messages: parent},
		Parent:   parent,
		Children: []converged.PrismMessage{{Code: "VMM-10000", Message: "subtask internal error"}},
	}
	assert.Equal(t, ClassRetriable, ClassifyError(err))
}

func TestClassifyError_ParentRetriableChildTerminalIsTerminal(t *testing.T) {
	err := &EnrichedTaskError{
		Err: &converged.TaskFailedError{
			TaskUUID: "task-1",
			Messages: []converged.PrismMessage{{Code: "VMM-10011", Message: "retryable"}},
		},
		Parent:   []converged.PrismMessage{{Code: "VMM-10011", Message: "retryable"}},
		Children: []converged.PrismMessage{{Code: "VMM-30102", Message: "invalid"}},
	}
	assert.Equal(t, ClassTerminal, ClassifyError(err))
}

func TestClassifyError_ResourceShortageCodesAreRetriable(t *testing.T) {
	for _, code := range []string{
		"VMM-30118", "VMM-30128", "VMM-30129",
		"VMM-31304", "VMM-31306", "VMM-34400", "VMM-34401", "VMM-34402",
		"VMM-34403", "VMM-34404", "VMM-34416", "VMM-34417",
		"VMM-34418",
		"VMM-30132", "VMM-34405", "VMM-34406",
		"VMM-30804",
		"VMM-30710", "VMM-32804", "VMM-32813", "VMM-32815",
	} {
		t.Run(code, func(t *testing.T) {
			err := &converged.TaskFailedError{
				TaskUUID: "task-1",
				Messages: []converged.PrismMessage{{Code: code}},
			}
			assert.Equal(t, ClassRetriable, ClassifyError(err))
		})
	}
}

func TestClassifyError_EmptyParentChildTerminalIsTerminal(t *testing.T) {
	err := &EnrichedTaskError{
		Err:      &converged.TaskFailedError{TaskUUID: "task-1"},
		Children: []converged.PrismMessage{{Code: "VMM-30621", Message: "dhcp exhausted"}},
	}
	assert.Equal(t, ClassTerminal, ClassifyError(err))
}

func TestClassifyError_HTTP409Accepted(t *testing.T) {
	err := &converged.APIError{
		StatusCode:   409,
		PrismMessage: []converged.PrismMessage{{Code: "VMM-30101", Message: "VM already exists"}},
	}
	assert.Equal(t, ClassAccepted, ClassifyError(err))
}

func TestClassifyError_IgnoresCodeTextInsideMessage(t *testing.T) {
	err := &converged.APIError{
		StatusCode: 400,
		PrismMessage: []converged.PrismMessage{{
			Code:    "VMM-30102",
			Message: "invalid value VMM-10011-worker",
		}},
	}
	assert.Equal(t, ClassTerminal, ClassifyError(err))
}

func TestClassifyError_IgnoresCodeTextInCTGRSMessage(t *testing.T) {
	err := &converged.APIError{
		StatusCode: 400,
		PrismMessage: []converged.PrismMessage{{
			Code:    "CTGRS-50004",
			Message: "retry later; see VMM-10000",
		}},
	}
	assert.Equal(t, ClassRetriable, ClassifyError(err))
}

func TestClassifyError_TwoMessagesTerminalWins(t *testing.T) {
	err := &converged.APIError{
		StatusCode: 400,
		PrismMessage: []converged.PrismMessage{
			{Code: "VMM-10011", Message: "retry"},
			{Code: "VMM-30102", Message: "invalid"},
		},
	}
	assert.Equal(t, ClassTerminal, ClassifyError(err))
}

func TestClassifyError_VMM10000PlusOtherTerminalIsTerminal(t *testing.T) {
	err := &converged.TaskFailedError{
		TaskUUID: "task-1",
		Messages: []converged.PrismMessage{
			{Code: "VMM-10000", Message: "internal"},
			{Code: "VMM-30102", Message: "invalid"},
		},
	}
	assert.Equal(t, ClassTerminal, ClassifyError(err))
}

func TestClassifyError_DoesNotScanFmtErrorf(t *testing.T) {
	// Without structured codes, text alone must not classify.
	err := fmt.Errorf("task failed: VMM-30101 VM already exists")
	assert.Equal(t, ClassUnknown, ClassifyError(err))
}

func TestClassifyError_UnknownAPIErrorIsTerminal(t *testing.T) {
	err := &converged.APIError{Kind: nil, Cause: errors.New("400 Bad Request")}
	assert.Equal(t, ClassTerminal, ClassifyError(err))
}

func TestIsAcceptedError(t *testing.T) {
	err := &converged.APIError{
		PrismMessage: []converged.PrismMessage{{Code: "VMM-30101"}},
	}
	assert.True(t, IsAcceptedError(err))
	require.False(t, IsAcceptedError(&converged.APIError{
		PrismMessage: []converged.PrismMessage{{Code: "VMM-30102"}},
	}))
}
