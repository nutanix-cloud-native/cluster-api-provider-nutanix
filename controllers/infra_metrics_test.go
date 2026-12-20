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
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nutanix-cloud-native/prism-go-client/converged"
	prismModels "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/config"
	vmmconfig "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/models/vmm/v4/ahv/config"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	capiv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	nctx "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/context"
	capxmetrics "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/metrics"
)

func TestNoteInfraAttemptSkipsLifecycleRequeues(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	rctx := &nctx.MachineContext{NutanixMachine: &infrav1.NutanixMachine{}}

	noteInfraAttempt(rctx, capxmetrics.OpVMCreate, errVMCreationInProgress, false)
	noteInfraAttempt(rctx, capxmetrics.OpVMCreate, &delayedReconcileError{after: time.Minute, err: errors.New("backoff")}, false)
	noteInfraAttempt(rctx, capxmetrics.OpAddressAssign, fmt.Errorf("waiting: %w", errAddressesPending), false)
	noteInfraAttempt(rctx, capxmetrics.OpCategory, fmt.Errorf("the vHADomain metro is not ready: %w", errVHADomainNotReady), false)
	noteInfraAttempt(rctx, capxmetrics.OpVMCreate, nil, true)

	families, err := reg.Gather()
	require.NoError(t, err)
	require.Empty(t, families)
}

func TestCreateAttemptBudgetRecordsRetryableThenTerminalOnce(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	machine := &infrav1.NutanixMachine{}
	capxmetrics.StampVMCreateStartedAt(machine, time.Now().Add(-20*time.Minute))
	rctx := &nctx.MachineContext{NutanixMachine: machine}
	taskErr := fmt.Errorf("create failed: %w", &converged.TaskFailedError{TaskUUID: "task-1"})

	for attempt := 1; attempt < maxFailedVMCreateAttempts; attempt++ {
		noteInfraAttempt(rctx, capxmetrics.OpVMCreate, taskErr, false)
	}
	setInfraFailure(rctx, capxmetrics.OpVMCreate, createErrorFailureReason, taskErr)
	setInfraFailure(rctx, capxmetrics.OpVMCreate, createErrorFailureReason, taskErr)
	require.NotNil(t, machine.Status.FailureReason)
	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "outcome": capxmetrics.OutcomeTerminal, "class": capxmetrics.ClassTaskFailed,
	}))
	commitPendingInfraFailure(rctx)

	require.NotNil(t, machine.Status.FailureReason)
	require.Equal(t, createErrorFailureReason, *machine.Status.FailureReason)
	require.Equal(t, float64(maxFailedVMCreateAttempts-1), metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "outcome": capxmetrics.OutcomeRetryable, "class": capxmetrics.ClassTaskFailed,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "outcome": capxmetrics.OutcomeTerminal, "class": capxmetrics.ClassTaskFailed,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_machine_provision_duration_seconds", map[string]string{
		"result": capxmetrics.ResultError,
	}))
}

func TestTerminalMetricWaitsForASuccessfulStatusPatch(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	machine := &infrav1.NutanixMachine{}
	rctx := &nctx.MachineContext{Context: context.Background(), NutanixMachine: machine}
	createErr := errors.New("prism VM create failed")

	setInfraFailure(rctx, capxmetrics.OpVMCreate, createErrorFailureReason, createErr)
	require.NotNil(t, machine.Status.FailureReason)
	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "outcome": capxmetrics.OutcomeTerminal,
	}))

	// The status patch failed, so the API object still has no FailureReason.
	// The next reconcile must record the failure once, not twice.
	retry := machine.DeepCopy()
	retry.Status.FailureReason = nil
	retry.Status.FailureMessage = nil
	retryCtx := &nctx.MachineContext{Context: context.Background(), NutanixMachine: retry}
	setInfraFailure(retryCtx, capxmetrics.OpVMCreate, createErrorFailureReason, createErr)
	commitPendingInfraFailure(retryCtx)
	commitPendingInfraFailure(retryCtx)

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "outcome": capxmetrics.OutcomeTerminal,
	}))
}

func TestTerminalCreateKeepsTaskWhenIdentityPatchFails(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)

	stored := &infrav1.NutanixMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "m",
			Namespace: "ns",
			Annotations: map[string]string{
				VMCreationTaskIDAnnotation: "task-1",
			},
		},
	}
	var blockPatch atomic.Bool
	blockPatch.Store(true)
	scheme := runtime.NewScheme()
	require.NoError(t, infrav1.AddToScheme(scheme))
	require.NoError(t, capiv1beta2.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(stored).
		WithStatusSubresource(stored).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, client client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if blockPatch.Load() {
					return errors.New("status patch failed")
				}
				return client.Patch(ctx, obj, patch, opts...)
			},
			SubResourcePatch: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if blockPatch.Load() {
					return errors.New("status patch failed")
				}
				return client.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	machine := stored.DeepCopy()
	rctx := &nctx.MachineContext{Context: context.Background(), NutanixMachine: machine}
	vm := &vmmconfig.Vm{ExtId: ptr.To("f47ac10b-58cc-4372-a567-0e02b2c3d479")}
	reconciler := &NutanixMachineReconciler{Client: c}
	pollErr := fmt.Errorf("task task-1 failed: %w", converged.ErrTaskFailed)

	err := reconciler.finishTerminalVMCreate(rctx, vm, pollErr)
	require.Error(t, err)
	require.Nil(t, machine.Status.FailureReason)
	require.Equal(t, "task-1", machine.Annotations[VMCreationTaskIDAnnotation])
	persisted := &infrav1.NutanixMachine{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(stored), persisted))
	require.Empty(t, persisted.Status.VmUUID)
	require.Nil(t, persisted.Status.FailureReason)
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpMachinePatch, "outcome": capxmetrics.OutcomeRetryable,
	}))
	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "outcome": capxmetrics.OutcomeTerminal,
	}))

	blockPatch.Store(false)
	// A later reconcile loads the object the failed patch did not update.
	machine.Status.VmUUID = ""
	machine.Spec.ProviderID = ""
	err = reconciler.finishTerminalVMCreate(rctx, vm, pollErr)
	require.Error(t, err)
	require.NotNil(t, machine.Status.FailureReason)
	require.Equal(t, "f47ac10b-58cc-4372-a567-0e02b2c3d479", machine.Status.VmUUID)
	require.Empty(t, machine.Annotations[VMCreationTaskIDAnnotation])
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(stored), persisted))
	require.Equal(t, "f47ac10b-58cc-4372-a567-0e02b2c3d479", persisted.Status.VmUUID)
	commitPendingInfraFailure(rctx)
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "outcome": capxmetrics.OutcomeTerminal,
	}))
}

func TestKubernetesConflictIsNotPrismStatus(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	rctx := &nctx.MachineContext{NutanixMachine: &infrav1.NutanixMachine{}}
	err := apierrors.NewConflict(schema.GroupResource{Group: "cluster.x-k8s.io", Resource: "machines"}, "m", errors.New("conflict"))

	noteInfraAttempt(rctx, capxmetrics.OpMachinePatch, fmt.Errorf("patch: %w", err), false)

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"operation": capxmetrics.OpMachinePatch, "outcome": capxmetrics.OutcomeRetryable,
		"class": capxmetrics.ClassK8sAPI, "http_status": capxmetrics.HTTPStatusNone,
	}))
}

func TestObserveTerminalPrismTaskUsesTaskTimestamps(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	created := time.Now().Add(-40 * time.Second)
	completed := time.Now()
	task := &prismModels.Task{
		Status:        ptr.To(prismModels.TASKSTATUS_FAILED),
		CreatedTime:   &created,
		CompletedTime: &completed,
	}

	observeTerminalPrismTask(capxmetrics.OpVMCreate, task, capxmetrics.ResultError)

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "state": capxmetrics.StateFailed,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_vm_create_duration_seconds", map[string]string{
		"result": capxmetrics.ResultError,
	}))
	// The task sample is not an operation completion. The caller records that.
	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "result": capxmetrics.ResultError,
	}))
}

func TestObserveTerminalPrismTaskIgnoresInProgressAndMissingCompletion(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	created := time.Now().Add(-time.Minute)
	running := &prismModels.Task{Status: ptr.To(prismModels.TASKSTATUS_RUNNING), CreatedTime: &created}
	succeededWithoutCompletion := &prismModels.Task{Status: ptr.To(prismModels.TASKSTATUS_SUCCEEDED), CreatedTime: &created}

	observeTerminalPrismTask(capxmetrics.OpVMCreate, running, capxmetrics.ResultSuccess)
	observeTerminalPrismTask(capxmetrics.OpVMCreate, succeededWithoutCompletion, capxmetrics.ResultSuccess)

	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "state": "running",
	}))
	// succeeded without CompletedTime still counts the result, but not the duration.
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "state": capxmetrics.StateSucceeded,
	}))
	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_vm_create_duration_seconds", map[string]string{
		"result": capxmetrics.ResultSuccess,
	}))
}

func TestFailedCreateTaskIsOneSampleWhenLookupFailsThenSettles(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	created := time.Now().Add(-50 * time.Second)
	completed := time.Now()
	task := &prismModels.Task{
		Status:        ptr.To(prismModels.TASKSTATUS_FAILED),
		CreatedTime:   &created,
		CompletedTime: &completed,
	}
	pollErr := withPrismTaskSample(fmt.Errorf("failed to create VM m: task task-1 failed: %w", converged.ErrTaskFailed), capxmetrics.OpVMCreate, capxmetrics.ResultError, task)

	// The VM lookup failed and the task annotation is still on the machine.
	// Re-polling the same task builds another sample and must not record it.
	_ = withPrismTaskSample(pollErr, capxmetrics.OpVMCreate, capxmetrics.ResultError, task)
	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "state": capxmetrics.StateFailed,
	}))
	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_vm_create_duration_seconds", map[string]string{
		"result": capxmetrics.ResultError,
	}))

	observeSettledPrismTask(pollErr)

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpVMCreate, "state": capxmetrics.StateFailed,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_vm_create_duration_seconds", map[string]string{
		"result": capxmetrics.ResultError,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_duration_seconds", map[string]string{
		"operation": capxmetrics.OpVMCreate, "state": capxmetrics.StateFailed,
	}))
}

func TestV3TaskWaitDoesNotInventATaskState(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)

	recordV3TaskWait(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, 2*time.Second, context.Canceled)
	recordV3TaskWait(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, time.Second, errors.New("failed to get task"))
	recordV3TaskWait(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, 3*time.Second, context.DeadlineExceeded)

	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpRecoveryPlan, "state": capxmetrics.StateFailed,
	}))
	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpRecoveryPlan, "state": capxmetrics.StateCanceled,
	}))
	require.Equal(t, 3.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"resource": capxmetrics.ResourceNutanixVirtualHADomain, "operation": capxmetrics.OpRecoveryPlan,
	}))

	recordV3TaskWait(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, 4*time.Second, nil)
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpRecoveryPlan, "state": capxmetrics.StateSucceeded,
	}))
}

func TestCreateStepSuccessSkipsInFlightAndExistingVM(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	building := &infrav1.NutanixMachine{}
	inFlight := &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		VMCreationTaskIDAnnotation: "task-1",
	}}}
	created := &infrav1.NutanixMachine{}
	created.Status.VmUUID = "vm-1"

	recordCreateStepSuccess(&nctx.MachineContext{NutanixMachine: building}, capxmetrics.OpPCVersion)
	recordCreateStepSuccess(&nctx.MachineContext{NutanixMachine: inFlight}, capxmetrics.OpPCVersion)
	recordCreateStepSuccess(&nctx.MachineContext{NutanixMachine: created}, capxmetrics.OpPCVersion)

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"operation": capxmetrics.OpPCVersion, "result": capxmetrics.ResultSuccess,
	}))
}

func TestCreateStepSuccessOncePerAttempt(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	machine := &infrav1.NutanixMachine{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default",
		Name:      "m-retry",
		UID:       "m-retry-uid",
	}}
	rctx := &nctx.MachineContext{NutanixMachine: machine}

	recordCreateStepSuccess(rctx, capxmetrics.OpPCVersion)
	recordCreateStepSuccess(rctx, capxmetrics.OpImage)
	// System disk and bootstrap image are two lookups of the same step.
	recordCreateStepSuccess(rctx, capxmetrics.OpImage)
	// A retryable error later in the attempt requeues. The next reconcile
	// repeats the earlier steps. They are not new samples.
	recordCreateStepSuccess(rctx, capxmetrics.OpPCVersion)

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"operation": capxmetrics.OpPCVersion, "result": capxmetrics.ResultSuccess,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"operation": capxmetrics.OpImage, "result": capxmetrics.ResultSuccess,
	}))

	machine.Annotations = map[string]string{VMCreateFailureCountAnnotation: "1"}
	recordCreateStepSuccess(rctx, capxmetrics.OpPCVersion)
	require.Equal(t, 2.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"operation": capxmetrics.OpPCVersion, "result": capxmetrics.ResultSuccess,
	}))
}

func TestPowerOnTaskStateUsesOperationStatusNotErrorText(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)
	// TaskFailedError.Error always contains "failed:". A child message can
	// also contain "was canceled". That text is not the task status.
	failed := fmt.Errorf("waiting: %w", &converged.TaskFailedError{
		TaskUUID: "task-1",
		Messages: []converged.PrismMessage{{Message: "child task was canceled"}},
	})

	observePowerOnTaskFailure(converged.TaskStatusFailed, time.Second, failed)
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpPowerOn, "state": capxmetrics.StateFailed,
	}))
	require.Equal(t, 0.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpPowerOn, "state": capxmetrics.StateCanceled,
	}))

	observePowerOnTaskFailure(converged.TaskStatusCanceled, time.Second, failed)
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpPowerOn, "state": capxmetrics.StateCanceled,
	}))

	// Wait does not return when the task is CANCELED. The reconcile context
	// ends the poll. That wall clock is not a task duration.
	observePowerOnTaskFailure(converged.TaskStatusCanceled, time.Minute, fmt.Errorf("task wait canceled: %w", context.Canceled))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"operation": capxmetrics.OpPowerOn, "state": capxmetrics.StateCanceled,
	}))
}

func metricValue(t *testing.T, reg prometheus.Gatherer, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			if !labelsMatch(metric, labels) {
				continue
			}
			switch {
			case metric.GetCounter() != nil:
				return metric.GetCounter().GetValue()
			case metric.GetHistogram() != nil:
				return float64(metric.GetHistogram().GetSampleCount())
			}
		}
	}
	return 0
}

func labelsMatch(metric *dto.Metric, want map[string]string) bool {
	have := map[string]string{}
	for _, label := range metric.GetLabel() {
		have[label.GetName()] = label.GetValue()
	}
	for key, value := range want {
		if have[key] != value {
			return false
		}
	}
	return true
}
