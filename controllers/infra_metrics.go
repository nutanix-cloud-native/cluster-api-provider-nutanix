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
	"time"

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
// In-progress polls, create-retry backoff, and the initial address wait are ignored.
func noteInfraAttempt(rctx *nctx.MachineContext, operation string, err error, terminal bool) {
	if rctx == nil || rctx.NutanixMachine == nil || err == nil || isIgnoredInfraRequeue(err) {
		return
	}
	if terminal && failureReasonAlreadySet(rctx.NutanixMachine) {
		return
	}
	capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixMachine, operation, err, terminal)
	if terminal {
		observeMachineProvision(rctx.NutanixMachine, capxmetrics.ResultError)
	}
}

// setInfraFailure records a terminal attempt once, then stamps FailureReason.
func setInfraFailure(rctx *nctx.MachineContext, operation, reason string, err error) {
	noteInfraAttempt(rctx, operation, err, true)
	rctx.SetFailureStatus(reason, err)
}

func isIgnoredInfraRequeue(err error) bool {
	if isVMCreationInProgress(err) || errors.Is(err, errAddressesPending) {
		return true
	}
	var delayed *delayedReconcileError
	return errors.As(err, &delayed)
}

func failureReasonAlreadySet(machine *infrav1.NutanixMachine) bool {
	return machine.Status.FailureReason != nil && *machine.Status.FailureReason != ""
}

func observeMachineProvision(machine *infrav1.NutanixMachine, result string) {
	started, ok := capxmetrics.ProvisioningStartedAt(machine)
	if !ok {
		return
	}
	capxmetrics.Default().ObserveMachineProvision(result, time.Since(started))
}

// observeTerminalPrismTask records a task that has left the queue.
// Callers must not use this for QUEUED, RUNNING, CANCELING, or a 404.
func observeTerminalPrismTask(operation string, task *prismModels.Task, result string) {
	if task == nil || task.Status == nil {
		return
	}
	state, ok := prismMetricState(*task.Status)
	if !ok {
		return
	}
	duration, hasDuration := capxmetrics.DurationFromTaskTimes(task.CreatedTime, task.StartedTime, task.CompletedTime)
	capxmetrics.Default().ObservePrismTask(capxmetrics.ResourceNutanixMachine, operation, state, duration, hasDuration)
	if operation == capxmetrics.OpVMCreate && hasDuration {
		capxmetrics.Default().ObserveVMCreate(result, duration)
	}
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
