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
	"errors"
	"strconv"
	"time"

	"github.com/nutanix-cloud-native/prism-go-client/converged"
	prismModels "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/config"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	nctx "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/context"
	capxmetrics "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/metrics"
)

// errAddressesPending is the initial post-boot wait for a NIC address.
// It is a lifecycle requeue, not an infrastructure operation failure.
var errAddressesPending = errors.New("vm addresses not available yet")

// noteInfraAttempt records one logical infrastructure attempt.
// terminal must be true only when the caller is about to set FailureReason.
// In-progress polls, create-retry backoff, the initial address wait, and the
// metro vHADomain Ready wait are ignored.
func noteInfraAttempt(rctx *nctx.MachineContext, operation string, err error, terminal bool) {
	if rctx == nil || rctx.NutanixMachine == nil || err == nil || isIgnoredInfraRequeue(err) {
		return
	}
	if terminal && (failureReasonAlreadySet(rctx.NutanixMachine) || !firstTerminalSample(rctx.NutanixMachine)) {
		return
	}
	capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixMachine, operation, err, terminal)
	if terminal {
		observeMachineProvision(rctx.NutanixMachine, capxmetrics.ResultError)
	}
}

// setInfraFailure stamps FailureReason when this reconcile is the one that sets it.
// The terminal sample is held on the context until commitPendingInfraFailure, which
// runs only after the status patch succeeds. A failed patch leaves the sample
// unrecorded, so the next reconcile records that same failure once.
func setInfraFailure(rctx *nctx.MachineContext, operation, reason string, err error) {
	if rctx == nil || rctx.NutanixMachine == nil || err == nil || isIgnoredInfraRequeue(err) {
		return
	}
	if failureReasonAlreadySet(rctx.NutanixMachine) || rctx.PendingInfraFailure != nil {
		return
	}
	rctx.SetFailureStatus(reason, err)
	if !failureReasonAlreadySet(rctx.NutanixMachine) {
		return
	}
	rctx.PendingInfraFailure = &nctx.PendingInfraFailure{Operation: operation, Err: err}
}

// commitPendingInfraFailure records the terminal sample for a FailureReason that was persisted.
func commitPendingInfraFailure(rctx *nctx.MachineContext) {
	if rctx == nil || rctx.PendingInfraFailure == nil {
		return
	}
	pending := rctx.PendingInfraFailure
	rctx.PendingInfraFailure = nil
	// A reconcile that read the machine from a stale cache, before this process's
	// own FailureReason patch was visible, sets the same FailureReason again.
	if !firstTerminalSample(rctx.NutanixMachine) {
		return
	}
	capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixMachine, pending.Operation, pending.Err, true)
	observeMachineProvision(rctx.NutanixMachine, capxmetrics.ResultError)
}

func isIgnoredInfraRequeue(err error) bool {
	if isVMCreationInProgress(err) ||
		errors.Is(err, errAddressesPending) ||
		errors.Is(err, errVHADomainNotReady) {
		return true
	}
	var delayed *delayedReconcileError
	return errors.As(err, &delayed)
}

func failureReasonAlreadySet(machine *infrav1.NutanixMachine) bool {
	return machine.Status.FailureReason != nil && *machine.Status.FailureReason != ""
}

// observeMachineProvision records end-to-end provisioning once per machine.
// A machine reaches Ready or FailureReason once. A second call comes from a
// reconcile that read the machine from a stale cache, and is dropped.
//
// A machine that already recorded a successful provision (the annotation is
// present) is being re-adopted after its status was lost, for example after a
// restart or clusterctl move. Measuring from the original stamp would record
// its whole age, so it is skipped.
func observeMachineProvision(machine *infrav1.NutanixMachine, result string) {
	if machine == nil {
		return
	}
	if machine.Annotations[capxmetrics.ProvisionRecordedAnnotation] != "" {
		return
	}
	started, ok := capxmetrics.ProvisioningStartedAt(machine)
	if !ok {
		return
	}
	first := capxmetrics.DefaultLedger().First("provision/" + capxmetrics.ObjectKey(machine))
	if result == capxmetrics.ResultSuccess {
		// Persisted by the end-of-reconcile patch. Set it on a stale second pass
		// too, so the marker lands even if the first pass's patch did not.
		markProvisionRecorded(machine)
	}
	if !first {
		return
	}
	capxmetrics.Default().ObserveMachineProvision(result, time.Since(started))
}

func markProvisionRecorded(machine *infrav1.NutanixMachine) {
	annotations := machine.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[capxmetrics.ProvisionRecordedAnnotation] = "true"
	machine.SetAnnotations(annotations)
}

// firstTerminalSample reports whether this process has not yet recorded a
// terminal sample for machine, and marks it. FailureReason is never cleared,
// so a machine has at most one terminal sample.
func firstTerminalSample(machine *infrav1.NutanixMachine) bool {
	return capxmetrics.DefaultLedger().First(terminalKey(machine))
}

func terminalKey(machine *infrav1.NutanixMachine) string {
	return "terminal/" + capxmetrics.ObjectKey(machine)
}

// createSubmittedKey names one create attempt of machine. The failure count
// advances after each failed Prism create task, so the next attempt has a new key.
func createSubmittedKey(machine *infrav1.NutanixMachine) string {
	return "create-submitted/" + capxmetrics.ObjectKey(machine) + "/" + strconv.Itoa(vmCreateFailureCount(machine))
}

// markCreateSubmitted records that this process submitted CreateVm for the
// current attempt. Spec-build steps that run again before the task annotation
// is visible in the cache are not new logical attempts.
func markCreateSubmitted(machine *infrav1.NutanixMachine) {
	capxmetrics.DefaultLedger().Mark(createSubmittedKey(machine))
}

// observeTerminalPrismTask records a task that has left the queue.
// Callers must not use this for QUEUED, RUNNING, CANCELING, or a 404.
// It returns false when the task is not terminal or this process already
// recorded it; callers use that to skip the matching operation sample.
func observeTerminalPrismTask(operation string, task *prismModels.Task, result string) bool {
	if task == nil || task.Status == nil {
		return false
	}
	state, ok := prismMetricState(*task.Status)
	if !ok {
		return false
	}
	// One Prism task reaches one terminal state. A reconcile that read a stale
	// machine polls, or resubmits with the same request id and gets back, the
	// same task: record it once.
	if task.ExtId != nil && *task.ExtId != "" &&
		!capxmetrics.DefaultLedger().First("prism-task/"+operation+"/"+*task.ExtId) {
		return false
	}
	duration, hasDuration := capxmetrics.DurationFromTaskTimes(task.CreatedTime, task.StartedTime, task.CompletedTime)
	capxmetrics.Default().ObservePrismTask(capxmetrics.ResourceNutanixMachine, operation, state, duration, hasDuration)
	if operation == capxmetrics.OpVMCreate && hasDuration {
		capxmetrics.Default().ObserveVMCreate(result, duration)
	}
	return true
}

func prismMetricState(status prismModels.TaskStatus) (string, bool) {
	switch status {
	case prismModels.TASKSTATUS_SUCCEEDED:
		return capxmetrics.StateSucceeded, true
	case prismModels.TASKSTATUS_FAILED:
		return capxmetrics.StateFailed, true
	case prismModels.TASKSTATUS_CANCELED:
		return capxmetrics.StateCanceled, true
	default:
		return "", false
	}
}

func recordInfraSuccess(operation string) {
	capxmetrics.Default().RecordSuccess(capxmetrics.ResourceNutanixMachine, operation)
}

// recordCreateStepSuccess counts one completed spec-build step for the current
// create attempt. The attempt is capx.nutanix.com/vm-create-failure-count.
// A later reconcile that repeats the step before CreateVm is submitted, and a
// second image lookup in the same pass (system disk and bootstrap image), are
// the same step.
//
// Steps that run again while a create task is in flight, or after the VM
// already exists, are not new logical attempts. The create-submitted check
// covers a reconcile that reads the machine from a stale cache, before the
// task annotation this process wrote is visible.
//
// A terminal failure before CreateVm is submitted (image, GPU, subnet, project,
// disk) leaves no task annotation or create-submitted key. A stale reconcile that
// does not yet see the persisted FailureReason would rebuild the spec and count
// every earlier step again, so the committed terminal sample also ends the attempt.
func recordCreateStepSuccess(rctx *nctx.MachineContext, operation string) {
	if rctx == nil || rctx.NutanixMachine == nil {
		return
	}
	if rctx.NutanixMachine.Status.VmUUID != "" {
		return
	}
	if rctx.NutanixMachine.Annotations[VMCreationTaskIDAnnotation] != "" {
		return
	}
	if capxmetrics.DefaultLedger().Seen(createSubmittedKey(rctx.NutanixMachine)) {
		return
	}
	if capxmetrics.DefaultLedger().Seen(terminalKey(rctx.NutanixMachine)) {
		return
	}
	if !capxmetrics.DefaultLedger().First(createStepKey(rctx.NutanixMachine, operation)) {
		return
	}
	recordInfraSuccess(operation)
}

// createStepKey names one spec-build operation of the current create attempt.
func createStepKey(machine *infrav1.NutanixMachine, operation string) string {
	return "create-step/" + capxmetrics.ObjectKey(machine) + "/" + strconv.Itoa(vmCreateFailureCount(machine)) + "/" + operation
}

// observePowerOnTaskFailure records a synchronous power-on Wait that returned a
// confirmed Prism task failure. Duration is wall clock: Wait does not return
// the task. Canceled versus failed comes from Operation.Status, which Wait sets
// from the Prism task status. The error text is not a status. TaskFailedError
// always says "failed:", and a child message can contain "was canceled".
// A context cancel ("task wait canceled") is not a task result, even when the
// last polled status was CANCELED: Wait does not return on that status, so the
// wall clock would be the reconcile timeout.
func observePowerOnTaskFailure(status converged.TaskStatus, waited time.Duration, err error) {
	if !isPrismTaskFailed(err) {
		return
	}
	state := capxmetrics.StateFailed
	if status == converged.TaskStatusCanceled {
		state = capxmetrics.StateCanceled
	}
	capxmetrics.Default().ObservePrismTask(capxmetrics.ResourceNutanixMachine, capxmetrics.OpPowerOn, state, waited, true)
}

// prismTaskSample carries a terminal Prism task until CAPX settles it.
// Observing inside the poll records the same FAILED task again when the next
// reconcile still has the task annotation.
type prismTaskSample struct {
	err       error
	task      *prismModels.Task
	operation string
	result    string
}

func (e *prismTaskSample) Error() string { return e.err.Error() }
func (e *prismTaskSample) Unwrap() error { return e.err }

func withPrismTaskSample(err error, operation, result string, task *prismModels.Task) error {
	if err == nil || task == nil || task.Status == nil {
		return err
	}
	return &prismTaskSample{err: err, task: task, operation: operation, result: result}
}

// observeSettledPrismTask records the terminal task carried by err, if any.
// It returns false only when err carries a task this process already recorded,
// so the caller can skip the matching retryable operation sample too.
func observeSettledPrismTask(err error) bool {
	var sample *prismTaskSample
	if !errors.As(err, &sample) {
		return true
	}
	return observeTerminalPrismTask(sample.operation, sample.task, sample.result)
}

// recordV3TaskWait records a v3 WaitForTaskToSucceed result.
// A nil error is the only signal that the task status was SUCCEEDED.
// Any error (task FAILED, transport, timeout, or context cancel) does not
// include the TaskStatus enum, so it is an operation error and not a task state.
// Callers record operation success themselves when the logical step completes.
func recordV3TaskWait(resource, operation string, waited time.Duration, err error) {
	if err == nil {
		capxmetrics.Default().ObservePrismTask(resource, operation, capxmetrics.StateSucceeded, waited, true)
		return
	}
	capxmetrics.Default().RecordError(resource, operation, err, false)
}
