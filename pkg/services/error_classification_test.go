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

func TestClassifyError_ParentRetriableChildTerminalIsTerminal(t *testing.T) {
	err := &EnrichedTaskError{
		Err: &converged.TaskFailedError{
			TaskUUID: "task-1",
			Messages: []converged.PrismMessage{{Code: "VMM-10011", Message: "retryable"}},
		},
		Parent:   []converged.PrismMessage{{Code: "VMM-10011", Message: "retryable"}},
		Children: []converged.PrismMessage{{Code: "VMM-34418", Message: "no host"}},
	}
	assert.Equal(t, ClassTerminal, ClassifyError(err))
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
			{Code: "VMM-34418", Message: "no host"},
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
