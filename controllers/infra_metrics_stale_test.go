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
	vmmModels "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/models/vmm/v4/ahv/config"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	capiv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	nctx "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/context"
	capxmetrics "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/metrics"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/services"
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

// If the FailureReason patch fails, the terminal sample is not committed, but
// the spec-build step already recorded for this attempt is not a new sample.
// A new attempt is a higher vm-create-failure-count.
func TestPreSubmitTerminalWithFailedPatchDoesNotRecountTheStep(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	machine := staleTestMachine("m-patch-failed")
	retry := machine.DeepCopy()

	rctx := &nctx.MachineContext{NutanixMachine: machine}
	recordCreateStepSuccess(rctx, capxmetrics.OpPCVersion)
	setInfraFailure(rctx, capxmetrics.OpImage, createErrorFailureReason, fmt.Errorf("found no image"))
	// no commitPendingInfraFailure: the status patch failed

	recordCreateStepSuccess(&nctx.MachineContext{NutanixMachine: retry}, capxmetrics.OpPCVersion)
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"operation": capxmetrics.OpPCVersion, "result": capxmetrics.ResultSuccess,
	}))
	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpImage, "outcome": capxmetrics.OutcomeTerminal,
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

// A delete task that FAILED is re-polled by a reconcile that still sees the task
// annotation (stale cache, or the annotation-clearing patch failed). The retry
// alert counts operation errors, so that same Prism failure must count once.
func TestStaleDeleteTaskRepollCountsOneFailure(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	ctrl := gomock.NewController(t)
	const taskUUID = "delete-task-1"
	created := time.Now().Add(-20 * time.Second)
	completed := time.Now()

	mockConvergedClient := NewMockConvergedClient(ctrl)
	mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(&prismModels.Task{
		ExtId:         ptr.To(taskUUID),
		Status:        ptr.To(prismModels.TASKSTATUS_FAILED),
		CreatedTime:   &created,
		CompletedTime: &completed,
	}, nil).Times(2)
	mockConvergedClient.MockTasks.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()

	machine := staleTestMachine("m-delete")
	machine.Annotations = map[string]string{VMDeletionTaskIDAnnotation: taskUUID}
	stale := machine.DeepCopy()
	for _, m := range []*infrav1.NutanixMachine{machine, stale} {
		rctx := &nctx.MachineContext{Context: context.Background(), NutanixMachine: m, ConvergedClient: mockConvergedClient.Client}
		_, fallThrough, _, err := (&NutanixMachineReconciler{}).pollPendingVMDeletion(rctx, taskUUID)
		require.Error(t, err)
		require.False(t, fallThrough)
		require.Empty(t, m.Annotations[VMDeletionTaskIDAnnotation])
	}

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpVMDelete, "state": capxmetrics.StateFailed,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMDelete, "outcome": capxmetrics.OutcomeRetryable,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"operation": capxmetrics.OpVMDelete, "result": capxmetrics.ResultError,
	}))
}

// A task UUID Prism no longer has is a lookup fallback, not a retryable failure.
// A Get error that keeps the annotation still is.
func TestMissingPolledTaskIsNotAnOperationError(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	ctrl := gomock.NewController(t)
	const taskUUID = "gone-task"

	mockConvergedClient := NewMockConvergedClient(ctrl)
	mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), taskUUID).Return(nil, converged.ErrNotFound).Times(2)

	createMachine := staleTestMachine("m-create-404")
	createMachine.Annotations = map[string]string{VMCreationTaskIDAnnotation: taskUUID}
	_, err := (&NutanixMachineReconciler{}).pollPendingVMCreation(&nctx.MachineContext{
		Context:         context.Background(),
		Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: createMachine.Name}},
		NutanixMachine:  createMachine,
		ConvergedClient: mockConvergedClient.Client,
	}, taskUUID)
	require.Error(t, err)
	require.True(t, isVMCreationTaskNotFound(err))
	require.NotContains(t, createMachine.Annotations, VMCreationTaskIDAnnotation)

	deleteMachine := staleTestMachine("m-delete-404")
	deleteMachine.Annotations = map[string]string{VMDeletionTaskIDAnnotation: taskUUID}
	_, fallThrough, _, err := (&NutanixMachineReconciler{}).pollPendingVMDeletion(&nctx.MachineContext{
		Context:         context.Background(),
		Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: deleteMachine.Name}},
		NutanixMachine:  deleteMachine,
		ConvergedClient: mockConvergedClient.Client,
	}, taskUUID)
	require.NoError(t, err)
	require.True(t, fallThrough)
	require.NotContains(t, deleteMachine.Annotations, VMDeletionTaskIDAnnotation)

	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMCreate,
	}))
	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMDelete,
	}))

	const kept = "kept-task"
	mockConvergedClient.MockTasks.EXPECT().Get(gomock.Any(), kept).Return(nil, fmt.Errorf("connection reset"))
	keptMachine := staleTestMachine("m-delete-transport")
	keptMachine.Annotations = map[string]string{VMDeletionTaskIDAnnotation: kept}
	_, fallThrough, _, err = (&NutanixMachineReconciler{}).pollPendingVMDeletion(&nctx.MachineContext{
		Context:         context.Background(),
		NutanixMachine:  keptMachine,
		ConvergedClient: mockConvergedClient.Client,
	}, kept)
	require.NoError(t, err)
	require.False(t, fallThrough)
	require.Equal(t, kept, keptMachine.Annotations[VMDeletionTaskIDAnnotation])
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMDelete, "outcome": capxmetrics.OutcomeRetryable,
	}))
}

func gpuShortageCreateTaskErr(vmName, taskUUID string) error {
	created := time.Now().Add(-40 * time.Second)
	completed := time.Now()
	task := &prismModels.Task{
		ExtId:         ptr.To(taskUUID),
		Status:        ptr.To(prismModels.TASKSTATUS_FAILED),
		CreatedTime:   &created,
		CompletedTime: &completed,
	}
	err := fmt.Errorf("failed to create VM %s: %w", vmName, &converged.TaskFailedError{
		TaskUUID: taskUUID,
		Messages: []converged.PrismMessage{{Code: "VMM-30804", Message: "insufficient GPU resources"}},
	})
	return withPrismTaskSample(err, capxmetrics.OpVMCreate, capxmetrics.ResultError, task)
}

func gpuTestMachine(name, taskUUID string) *infrav1.NutanixMachine {
	return &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			UID:       types.UID(name + "-uid"),
			Annotations: map[string]string{
				VMCreationRequestIDAnnotation: "request-id",
				VMCreationTaskIDAnnotation:    taskUUID,
			},
		},
		Spec: infrav1.NutanixMachineSpec{
			GPUs: []infrav1.NutanixGPU{{Type: infrav1.NutanixGPUIdentifierDeviceID, DeviceID: ptr.To(int64(8757))}},
		},
	}
}

func gpuTestContext(m *infrav1.NutanixMachine, mock *MockConvergedClientWrapper) *nctx.MachineContext {
	return &nctx.MachineContext{
		Context:         context.Background(),
		Machine:         &capiv1beta2.Machine{ObjectMeta: metav1.ObjectMeta{Name: m.Name, Namespace: m.Namespace}},
		NutanixMachine:  m,
		NutanixCluster:  &infrav1.NutanixCluster{ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"}},
		ConvergedClient: mock.Client,
	}
}

// A CreateVm task that failed for GPU capacity drops its task id when the GPU
// wait is armed. It settles the Prism task sample like any other failed create,
// once, and a stale re-poll of the same task does not count another GPU attempt.
func TestGPUShortageCreateTaskSettlesOneSample(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	ctrl := gomock.NewController(t)
	const vmName, taskUUID = "m-gpu-wait", "create-task-gpu-wait"
	createErr := gpuShortageCreateTaskErr(vmName, taskUUID)

	machine := gpuTestMachine(vmName, taskUUID)
	stale := machine.DeepCopy()
	reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, machine)}
	mockConvergedClient := NewMockConvergedClient(ctrl)
	mockConvergedClient.MockVMs.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmName}).Return([]vmmModels.Vm{}, nil).Times(2)

	for _, m := range []*infrav1.NutanixMachine{machine, stale} {
		_, err := reconciler.handleFailedVMCreate(gpuTestContext(m, mockConvergedClient), createErr, nil)
		require.True(t, services.IsNoAvailableGPUs(err))
		require.NotContains(t, m.Annotations, VMCreationTaskIDAnnotation)
	}

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "state": capxmetrics.StateFailed,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_vm_create_duration_seconds", map[string]string{
		"result": capxmetrics.ResultError,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpGPU, "outcome": capxmetrics.OutcomeRetryable,
	}))
}

// The last GPU wait attempt on a failed CreateVm task is terminal. It still
// settles that task's sample.
func TestGPUShortageCreateTaskTerminalSettlesSample(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	ctrl := gomock.NewController(t)
	const vmName, taskUUID = "m-gpu-last", "create-task-gpu-last"

	machine := gpuTestMachine(vmName, taskUUID)
	machine.Annotations[GPUWaitFailureCountAnnotation] = strconv.Itoa(maxGPUWaitAttempts - 1)
	reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, machine)}
	mockConvergedClient := NewMockConvergedClient(ctrl)
	mockConvergedClient.MockVMs.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmName}).Return([]vmmModels.Vm{}, nil)

	_, err := reconciler.handleFailedVMCreate(gpuTestContext(machine, mockConvergedClient), gpuShortageCreateTaskErr(vmName, taskUUID), nil)
	require.Error(t, err)
	require.NotNil(t, machine.Status.FailureReason)

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "state": capxmetrics.StateFailed,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_vm_create_duration_seconds", map[string]string{
		"result": capxmetrics.ResultError,
	}))
}

// A GPU-shortage CreateVm task that still left a VM adopts it and settles the
// failed task sample, like the non-GPU adopt path.
func TestGPUShortageCreateTaskAdoptSettlesSample(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	ctrl := gomock.NewController(t)
	const vmName, taskUUID = "m-gpu-adopt", "create-task-gpu-adopt"
	const vmUUID = "f47ac10b-58cc-4372-a567-0e02b2c3d479"

	listedVM := vmmModels.NewVm()
	listedVM.Name = ptr.To(vmName)
	listedVM.ExtId = ptr.To(vmUUID)
	machine := gpuTestMachine(vmName, taskUUID)
	reconciler := &NutanixMachineReconciler{Client: newGetOrCreateVMFakeClient(t, machine)}
	mockConvergedClient := NewMockConvergedClient(ctrl)
	mockConvergedClient.MockVMs.EXPECT().List(gomock.Any(), FilterMatcher{ContainsExtId: vmName}).Return([]vmmModels.Vm{*listedVM}, nil)
	mockConvergedClient.MockVMs.EXPECT().Get(gomock.Any(), vmUUID).Return(listedVM, nil).AnyTimes()

	vm, err := reconciler.handleFailedVMCreate(gpuTestContext(machine, mockConvergedClient), gpuShortageCreateTaskErr(vmName, taskUUID), nil)
	require.NoError(t, err)
	require.NotNil(t, vm)
	require.Equal(t, vmUUID, machine.Status.VmUUID)

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "state": capxmetrics.StateFailed,
	}))
	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpGPU,
	}))
}
