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

package controllers

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/nutanix-cloud-native/prism-go-client/converged"
	prismModels "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/config"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	nctx "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/context"
	capxmetrics "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/metrics"
)

// These tests cover a reconcile that reads a NutanixMachine from the informer
// cache before this process's own patch is visible. Seen on a live cluster:
// the stale reconcile re-ran every spec-build step, re-observed provisioning
// after Ready, and set the same terminal FailureReason a second time.

func staleTestMachine(name string) *infrav1.NutanixMachine {
	return &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default",
		Name:      name,
		UID:       types.UID(name + "-uid"),
	}}
}

func TestStaleReconcileDoesNotRecordTerminalFailureTwice(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	machine := staleTestMachine("m-terminal")
	capxmetrics.StampVMCreateStartedAt(machine, time.Now().Add(-5*time.Second))
	stale := machine.DeepCopy() // the cache still holds this copy after the patch
	createErr := fmt.Errorf("create failed: %w", &converged.TaskFailedError{TaskUUID: "task-1"})

	rctx := &nctx.MachineContext{Context: context.Background(), NutanixMachine: machine}
	setInfraFailure(rctx, capxmetrics.OpVMCreate, createErrorFailureReason, createErr)
	commitPendingInfraFailure(rctx)

	staleCtx := &nctx.MachineContext{Context: context.Background(), NutanixMachine: stale}
	setInfraFailure(staleCtx, capxmetrics.OpVMCreate, createErrorFailureReason, createErr)
	require.NotNil(t, stale.Status.FailureReason, "the stale reconcile still sets FailureReason")
	commitPendingInfraFailure(staleCtx)
	noteInfraAttempt(staleCtx, capxmetrics.OpVMCreate, createErr, true)

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "outcome": capxmetrics.OutcomeTerminal,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "result": capxmetrics.ResultError,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_machine_provision_duration_seconds", map[string]string{
		"result": capxmetrics.ResultError,
	}))
}

func TestTerminalFailureIsRecordedPerMachine(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	createErr := fmt.Errorf("create failed: %w", &converged.TaskFailedError{TaskUUID: "task-1"})

	for _, name := range []string{"m-a", "m-b"} {
		rctx := &nctx.MachineContext{Context: context.Background(), NutanixMachine: staleTestMachine(name)}
		setInfraFailure(rctx, capxmetrics.OpVMCreate, createErrorFailureReason, createErr)
		commitPendingInfraFailure(rctx)
	}

	require.Equal(t, 2.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "outcome": capxmetrics.OutcomeTerminal,
	}))
}

func TestStaleReconcileDoesNotObserveProvisionTwice(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	machine := staleTestMachine("m-ready")
	capxmetrics.StampVMCreateStartedAt(machine, time.Now().Add(-12*time.Second))
	stale := machine.DeepCopy()

	observeMachineProvision(machine, capxmetrics.ResultSuccess)
	machine.Status.Ready = true
	// The next reconcile reads Ready=false from the cache and assigns addresses again.
	observeMachineProvision(stale, capxmetrics.ResultSuccess)

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_machine_provision_duration_seconds", map[string]string{
		"result": capxmetrics.ResultSuccess,
	}))
}

func TestStaleReconcileDoesNotRecountCreateSteps(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	machine := staleTestMachine("m-steps")
	stale := machine.DeepCopy()
	rctx := &nctx.MachineContext{NutanixMachine: machine}

	recordCreateStepSuccess(rctx, capxmetrics.OpPCVersion)
	setVMCreationTaskID(machine, "task-1")
	markCreateSubmitted(machine)

	// The stale copy has neither the task annotation nor a VM UUID.
	recordCreateStepSuccess(&nctx.MachineContext{NutanixMachine: stale}, capxmetrics.OpPCVersion)
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"operation": capxmetrics.OpPCVersion, "result": capxmetrics.ResultSuccess,
	}))

	// A failed Prism task arms the backoff and advances the failure count.
	// The next attempt is a new logical attempt and its steps count again.
	next := stale.DeepCopy()
	next.Annotations = map[string]string{VMCreateFailureCountAnnotation: strconv.Itoa(1)}
	recordCreateStepSuccess(&nctx.MachineContext{NutanixMachine: next}, capxmetrics.OpPCVersion)
	require.Equal(t, 2.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"operation": capxmetrics.OpPCVersion, "result": capxmetrics.ResultSuccess,
	}))
}

func TestSamePrismTaskIsRecordedOnce(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	created := time.Now().Add(-2 * time.Second)
	completed := time.Now()
	task := &prismModels.Task{
		ExtId:         ptr.To("ZXJnb24=:task-1"),
		Status:        ptr.To(prismModels.TASKSTATUS_FAILED),
		CreatedTime:   &created,
		CompletedTime: &completed,
	}
	pollErr := withPrismTaskSample(fmt.Errorf("failed to create VM m: %w", converged.ErrTaskFailed), capxmetrics.OpVMCreate, capxmetrics.ResultError, task)

	require.True(t, observeSettledPrismTask(pollErr))
	// A stale reconcile resubmits with the same request id and gets the same task back.
	require.False(t, observeSettledPrismTask(pollErr))
	require.False(t, observeTerminalPrismTask(capxmetrics.OpVMCreate, task, capxmetrics.ResultError))

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "state": capxmetrics.StateFailed,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_vm_create_duration_seconds", map[string]string{
		"result": capxmetrics.ResultError,
	}))

	// A different task is a different sample.
	other := *task
	other.ExtId = ptr.To("ZXJnb24=:task-2")
	require.True(t, observeTerminalPrismTask(capxmetrics.OpVMCreate, &other, capxmetrics.ResultError))
	require.Equal(t, 2.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "state": capxmetrics.StateFailed,
	}))
}

func TestErrorWithoutTaskSampleStillCountsAsFirst(t *testing.T) {
	capxmetrics.SwapForTest(t, prometheus.NewRegistry())
	require.True(t, observeSettledPrismTask(fmt.Errorf("sync create error")))
}

// A terminal failure before CreateVm is submitted leaves no task annotation or
// create-submitted key. Live (image not found), a stale reconcile then rebuilt
// the spec and counted pc_version..gpu twice for one machine.
func TestStaleReconcileAfterPreSubmitTerminalDoesNotRecountSteps(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	machine := staleTestMachine("m-presubmit")
	stale := machine.DeepCopy() // cache copy from before the FailureReason patch
	imageErr := fmt.Errorf("found no image with name x")

	rctx := &nctx.MachineContext{NutanixMachine: machine}
	recordCreateStepSuccess(rctx, capxmetrics.OpPCVersion)
	setInfraFailure(rctx, capxmetrics.OpImage, createErrorFailureReason, imageErr)
	commitPendingInfraFailure(rctx) // status patch succeeded

	srctx := &nctx.MachineContext{NutanixMachine: stale}
	recordCreateStepSuccess(srctx, capxmetrics.OpPCVersion)
	setInfraFailure(srctx, capxmetrics.OpImage, createErrorFailureReason, imageErr)
	commitPendingInfraFailure(srctx)

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"operation": capxmetrics.OpPCVersion, "result": capxmetrics.ResultSuccess,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpImage, "outcome": capxmetrics.OutcomeTerminal,
	}))
}

// If the FailureReason patch fails, nothing is committed and the next pass is a
// real new attempt: its steps count.
func TestPreSubmitTerminalWithFailedPatchStillCountsNextAttempt(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	machine := staleTestMachine("m-patch-failed")
	retry := machine.DeepCopy()

	rctx := &nctx.MachineContext{NutanixMachine: machine}
	recordCreateStepSuccess(rctx, capxmetrics.OpPCVersion)
	setInfraFailure(rctx, capxmetrics.OpImage, createErrorFailureReason, fmt.Errorf("found no image"))
	// no commitPendingInfraFailure: the status patch failed

	recordCreateStepSuccess(&nctx.MachineContext{NutanixMachine: retry}, capxmetrics.OpPCVersion)
	require.Equal(t, 2.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"operation": capxmetrics.OpPCVersion, "result": capxmetrics.ResultSuccess,
	}))
}

// Live: after a restart the VM was adopted (existing_vm) and provision was
// recorded again, 1,874 s from the original stamp. clusterctl move drops status
// and keeps annotations, so the marker must stop that in a new process.
func TestProvisionIsNotRecordedAgainAfterReadoptionInANewProcess(t *testing.T) {
	first := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, first)
	machine := staleTestMachine("m-readopt")
	capxmetrics.StampVMCreateStartedAt(machine, time.Now().Add(-30*time.Second))

	observeMachineProvision(machine, capxmetrics.ResultSuccess)
	require.Equal(t, 1.0, metricValue(t, first, "capx_infra_machine_provision_duration_seconds", map[string]string{
		"result": capxmetrics.ResultSuccess,
	}))
	require.Equal(t, "true", machine.Annotations[capxmetrics.ProvisionRecordedAnnotation])

	// New process (fresh ledger); status is gone, annotations survived.
	second := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, second)
	moved := machine.DeepCopy()
	moved.Status = infrav1.NutanixMachineStatus{}
	observeMachineProvision(moved, capxmetrics.ResultSuccess)
	observeMachineProvision(moved, capxmetrics.ResultError)
	require.Equal(t, 0.0, metricValue(t, second, "capx_infra_machine_provision_duration_seconds", map[string]string{
		"result": capxmetrics.ResultSuccess,
	}))
	require.Equal(t, 0.0, metricValue(t, second, "capx_infra_machine_provision_duration_seconds", map[string]string{
		"result": capxmetrics.ResultError,
	}))
}

func TestProvisionMarkerOnStalePassAndNotOnError(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)

	ok := staleTestMachine("m-marker")
	capxmetrics.StampVMCreateStartedAt(ok, time.Now().Add(-20*time.Second))
	stale := ok.DeepCopy()
	observeMachineProvision(ok, capxmetrics.ResultSuccess)
	observeMachineProvision(stale, capxmetrics.ResultSuccess)
	require.Equal(t, "true", stale.Annotations[capxmetrics.ProvisionRecordedAnnotation], "stale pass also persists the marker")
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_machine_provision_duration_seconds", map[string]string{
		"result": capxmetrics.ResultSuccess,
	}))

	failed := staleTestMachine("m-error")
	capxmetrics.StampVMCreateStartedAt(failed, time.Now().Add(-5*time.Second))
	observeMachineProvision(failed, capxmetrics.ResultError)
	require.NotContains(t, failed.Annotations, capxmetrics.ProvisionRecordedAnnotation)
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_machine_provision_duration_seconds", map[string]string{
		"result": capxmetrics.ResultError,
	}))
}
