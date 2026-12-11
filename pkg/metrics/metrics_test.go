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

package metrics

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/nutanix-cloud-native/prism-go-client/converged"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/services"
)

func TestRecordErrorDoesNotTreatRetryClassAsOutcome(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := mustRegister(reg)

	// HTTP 200 task failure. Retry vs terminal is the caller's decision, not Classify's.
	err := fmt.Errorf("create failed: %w", &converged.TaskFailedError{TaskUUID: "task-1"})
	m.RecordError(ResourceNutanixMachine, OpVMCreate, err, false)
	m.RecordError(ResourceNutanixMachine, OpVMCreate, err, true)

	require.Equal(t, 2.0, counter(t, reg, "capx_infra_operations_total", map[string]string{
		"resource": ResourceNutanixMachine, "operation": OpVMCreate, "result": ResultError,
	}))
	require.Equal(t, 1.0, counter(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"resource": ResourceNutanixMachine, "operation": OpVMCreate,
		"outcome": OutcomeRetryable, "class": ClassTaskFailed, "http_status": HTTPStatusNone,
	}))
	require.Equal(t, 1.0, counter(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"resource": ResourceNutanixMachine, "operation": OpVMCreate,
		"outcome": OutcomeTerminal, "class": ClassTaskFailed, "http_status": HTTPStatusNone,
	}))
}

func TestRecordSuccessAndIdempotentStaySeparate(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := mustRegister(reg)

	m.RecordSuccess(ResourceNutanixMachine, OpVMCreate)
	m.RecordIdempotent(ResourceNutanixMachine, OpVMLookup, ReasonExistingVM)
	m.RecordIdempotent(ResourceNutanixMachine, OpVMDelete, ReasonAlreadyAbsent)
	m.RecordIdempotent(ResourceNutanixMachine, OpVMLookup, "not-a-reason")

	require.Equal(t, 1.0, counter(t, reg, "capx_infra_operations_total", map[string]string{
		"resource": ResourceNutanixMachine, "operation": OpVMCreate, "result": ResultSuccess,
	}))
	require.Equal(t, 1.0, counter(t, reg, "capx_infra_idempotent_accepts_total", map[string]string{
		"resource": ResourceNutanixMachine, "operation": OpVMLookup, "reason": ReasonExistingVM,
	}))
	require.Equal(t, 1.0, counter(t, reg, "capx_infra_idempotent_accepts_total", map[string]string{
		"resource": ResourceNutanixMachine, "operation": OpVMDelete, "reason": ReasonAlreadyAbsent,
	}))
	require.Equal(t, 0.0, counter(t, reg, "capx_infra_operations_total", map[string]string{
		"resource": ResourceNutanixMachine, "operation": OpVMLookup, "result": ResultSuccess,
	}))
}

func TestObserveRejectsUnknownStateAndNegativeDuration(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := mustRegister(reg)

	m.ObservePrismTask(ResourceNutanixMachine, OpVMCreate, "error", time.Second, true)
	m.ObserveVMCreate(ResultSuccess, -time.Second)
	m.ObservePrismTask(ResourceNutanixMachine, OpPowerOn, StateSucceeded, 2*time.Second, true)
	m.ObservePrismTask(ResourceNutanixMachine, OpVMDelete, StateFailed, 0, false)

	require.Equal(t, 0.0, counter(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"resource": ResourceNutanixMachine, "operation": OpVMCreate, "state": "error",
	}))
	require.Equal(t, 1.0, counter(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"resource": ResourceNutanixMachine, "operation": OpPowerOn, "state": StateSucceeded,
	}))
	require.Equal(t, 1.0, histogramCount(t, reg, "capx_infra_prism_task_duration_seconds", map[string]string{
		"resource": ResourceNutanixMachine, "operation": OpPowerOn, "state": StateSucceeded,
	}))
	require.Equal(t, 1.0, counter(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"resource": ResourceNutanixMachine, "operation": OpVMDelete, "state": StateFailed,
	}))
	require.Equal(t, 0.0, histogramCount(t, reg, "capx_infra_prism_task_duration_seconds", map[string]string{
		"resource": ResourceNutanixMachine, "operation": OpVMDelete, "state": StateFailed,
	}))
	require.Equal(t, 0.0, histogramCount(t, reg, "capx_infra_vm_create_duration_seconds", map[string]string{
		"result": ResultSuccess,
	}))
}

func TestHistogramBucketsMatchCatalog(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := mustRegister(reg)
	m.ObserveVMCreate(ResultSuccess, 301*time.Second)
	m.ObserveMachineProvision(ResultError, 31*time.Second)
	m.ObservePrismTask(ResourceNutanixMachine, OpVMCreate, StateFailed, 121*time.Second, true)

	require.Equal(t, VMCreateBuckets, histogramBounds(t, reg, "capx_infra_vm_create_duration_seconds"))
	require.Equal(t, MachineProvisionBuckets, histogramBounds(t, reg, "capx_infra_machine_provision_duration_seconds"))
	require.Equal(t, PrismTaskBuckets, histogramBounds(t, reg, "capx_infra_prism_task_duration_seconds"))

	// 301s is above the 300 bucket and below 450, so a 300s threshold can see it.
	require.Equal(t, uint64(0), histogramBucket(t, reg, "capx_infra_vm_create_duration_seconds", 300))
	require.Equal(t, uint64(1), histogramBucket(t, reg, "capx_infra_vm_create_duration_seconds", 450))
}

func TestDurationFromTaskTimes(t *testing.T) {
	created := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	started := created.Add(2 * time.Second)
	completed := created.Add(40 * time.Second)

	d, ok := DurationFromTaskTimes(&created, &started, &completed)
	require.True(t, ok)
	require.Equal(t, 40*time.Second, d)

	d, ok = DurationFromTaskTimes(nil, &started, &completed)
	require.True(t, ok)
	require.Equal(t, 38*time.Second, d)

	_, ok = DurationFromTaskTimes(&created, &started, nil)
	require.False(t, ok)

	_, ok = DurationFromTaskTimes(nil, nil, &completed)
	require.False(t, ok)

	_, ok = DurationFromTaskTimes(&completed, nil, &created)
	require.False(t, ok)
}

func TestIdempotentPredicates(t *testing.T) {
	require.True(t, ShouldRecordExistingVM("", ""))
	require.False(t, ShouldRecordExistingVM("vm-uuid", ""))
	require.False(t, ShouldRecordExistingVM("", "task-id"))
	require.False(t, ShouldRecordExistingVM("vm-uuid", "task-id"))

	require.True(t, ShouldRecordAlreadyAbsent(true, false))
	require.False(t, ShouldRecordAlreadyAbsent(true, true))
	require.False(t, ShouldRecordAlreadyAbsent(false, false))
}

func TestClassifyClosedValues(t *testing.T) {
	k8sConflict := apierrors.NewConflict(schema.GroupResource{Group: "cluster.x-k8s.io", Resource: "machines"}, "m", errors.New("conflict"))

	tests := []struct {
		name       string
		err        error
		class      string
		httpStatus string
	}{
		{
			name:  "local validation",
			err:   services.NewTerminalError("subnet name is empty"),
			class: ClassValidation, httpStatus: HTTPStatusNone,
		},
		{
			name:  "kubernetes conflict is not a prism 409",
			err:   fmt.Errorf("patch machine: %w", k8sConflict),
			class: ClassK8sAPI, httpStatus: HTTPStatusNone,
		},
		{
			name:  "rate limit uses status code",
			err:   &converged.APIError{Kind: converged.ErrRateLimit, StatusCode: 429},
			class: ClassRateLimit, httpStatus: "429",
		},
		{
			name:  "internal",
			err:   &converged.APIError{Kind: converged.ErrInternal, StatusCode: 503},
			class: ClassInternal, httpStatus: "503",
		},
		{
			name:  "not found",
			err:   &converged.APIError{Kind: converged.ErrNotFound, StatusCode: 404},
			class: ClassNotFound, httpStatus: "404",
		},
		{
			name:  "unauthenticated",
			err:   &converged.APIError{StatusCode: 401},
			class: ClassUnauthenticated, httpStatus: "401",
		},
		{
			name:  "unauthorized",
			err:   &converged.APIError{StatusCode: 403},
			class: ClassUnauthorized, httpStatus: "403",
		},
		{
			name:  "other client status",
			err:   &converged.APIError{StatusCode: 409},
			class: ClassClient, httpStatus: "409",
		},
		{
			name:  "status outside the closed list",
			err:   &converged.APIError{StatusCode: 418},
			class: ClassClient, httpStatus: "other",
		},
		{
			name:  "task failed has no http status",
			err:   fmt.Errorf("failed to create VM: %w", &converged.TaskFailedError{TaskUUID: "task-1"}),
			class: ClassTaskFailed, httpStatus: HTTPStatusNone,
		},
		{
			name:  "transport",
			err:   errors.New("dial tcp: connection refused"),
			class: ClassTransport, httpStatus: HTTPStatusNone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			class, status := Classify(tt.err)
			require.Equal(t, tt.class, class)
			require.Equal(t, tt.httpStatus, status)
		})
	}
}

func counter(t *testing.T, reg prometheus.Gatherer, name string, labels map[string]string) float64 {
	t.Helper()
	for _, family := range families(t, reg) {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			if labelsMatch(metric, labels) && metric.GetCounter() != nil {
				return metric.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func histogramCount(t *testing.T, reg prometheus.Gatherer, name string, labels map[string]string) float64 {
	t.Helper()
	for _, family := range families(t, reg) {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			if labelsMatch(metric, labels) && metric.GetHistogram() != nil {
				return float64(metric.GetHistogram().GetSampleCount())
			}
		}
	}
	return 0
}

func histogramBounds(t *testing.T, reg prometheus.Gatherer, name string) []float64 {
	t.Helper()
	for _, family := range families(t, reg) {
		if family.GetName() != name || len(family.GetMetric()) == 0 {
			continue
		}
		buckets := family.GetMetric()[0].GetHistogram().GetBucket()
		bounds := make([]float64, 0, len(buckets))
		for _, bucket := range buckets {
			if bucket.GetUpperBound() > 1e300 {
				continue
			}
			bounds = append(bounds, bucket.GetUpperBound())
		}
		return bounds
	}
	t.Fatalf("histogram %s not found", name)
	return nil
}

func histogramBucket(t *testing.T, reg prometheus.Gatherer, name string, le float64) uint64 {
	t.Helper()
	for _, family := range families(t, reg) {
		if family.GetName() != name || len(family.GetMetric()) == 0 {
			continue
		}
		for _, bucket := range family.GetMetric()[0].GetHistogram().GetBucket() {
			if bucket.GetUpperBound() == le {
				return bucket.GetCumulativeCount()
			}
		}
	}
	t.Fatalf("bucket %v not found on %s", le, name)
	return 0
}

func families(t *testing.T, reg prometheus.Gatherer) []*dto.MetricFamily {
	t.Helper()
	got, err := reg.Gather()
	require.NoError(t, err)
	return got
}

func labelsMatch(metric *dto.Metric, want map[string]string) bool {
	if len(metric.GetLabel()) != len(want) {
		return false
	}
	for _, label := range metric.GetLabel() {
		if want[label.GetName()] != label.GetValue() {
			return false
		}
	}
	return true
}
