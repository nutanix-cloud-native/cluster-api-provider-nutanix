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

// Package metrics records CAPX infrastructure telemetry on the
// controller-runtime Prometheus registry.
//
// Gauges are not updated from Reconcile. MachinesCollector reads
// NutanixMachine objects at scrape time. Counters count logical Prism
// attempts, not polls or lifecycle requeues. Callers decide outcome:
// terminal only after FailureReason is set, retryable for a real failed
// attempt that CAPX will try again.
package metrics

import (
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	// VMCreateStartedAtAnnotation is stamped once, when infrastructure
	// provisioning starts after bootstrap data is available. It is not
	// metadata.creationTimestamp.
	VMCreateStartedAtAnnotation = "capx.nutanix.com/vm-create-started-at"

	// ProvisionRecordedAnnotation is set in the reconcile that records a
	// successful machine_provision_duration sample. The dedupe ledger is per
	// process; this survives restarts and clusterctl move (which drops status
	// but keeps annotations), so re-adopting the VM does not record again.
	ProvisionRecordedAnnotation = "capx.nutanix.com/provision-recorded"

	// MachineStuckAfter is how long a machine may sit in infrastructure
	// provisioning before MachinesCollector reports it stuck.
	// Keep this below a typical MHC nodeStartupTimeout of 10 minutes so the stuck
	// gauge and CAPXInfraVMCreateStuck (for: 1m) can fire before MHC deletes the Machine.
	MachineStuckAfter = 8 * time.Minute

	ResourceNutanixMachine         = "nutanixmachine"
	ResourceNutanixCluster         = "nutanixcluster"
	ResourceNutanixMachineTemplate = "nutanixmachinetemplate"
	ResourceNutanixVirtualHADomain = "nutanixvirtualhadomain"

	OpPCVersion          = "pc_version"
	OpProject            = "project"
	OpProjectPolicy      = "project_policy"
	OpResourceGroup      = "resource_group"
	OpVMLookup           = "vm_lookup"
	OpRequestID          = "request_id"
	OpMachineConfig      = "machine_config"
	OpSubnetPE           = "subnet_pe"
	OpCategory           = "category"
	OpCategoryDelete     = "category_delete"
	OpProjectAssign      = "project_assign"
	OpGPU                = "gpu"
	OpDisk               = "disk"
	OpImage              = "image"
	OpGuestCustomization = "guest_customization"
	OpBootType           = "boot_type"
	OpVMCreate           = "vm_create"
	OpVMProfile          = "vm_profile"
	OpProfileNIC         = "profile_nic"
	OpMachinePatch       = "machine_patch"
	OpCustomAttributes   = "custom_attributes"
	OpPowerOn            = "power_on"
	OpVolumeGroupDetach  = "volume_group_detach"
	OpPCClientInit       = "pc_client_init"
	OpVMDelete           = "vm_delete"
	OpAddressAssign      = "address_assign"
	OpProtectionPolicy   = "protection_policy"
	OpRecoveryPlan       = "recovery_plan"

	ResultSuccess = "success"
	ResultError   = "error"

	OutcomeTerminal  = "terminal"
	OutcomeRetryable = "retryable"

	ReasonExistingVM    = "existing_vm"
	ReasonAlreadyAbsent = "already_absent"

	StateSucceeded = "succeeded"
	StateFailed    = "failed"
	StateCanceled  = "canceled"

	HTTPStatusNone = "none"
)

// VMCreateBuckets are the per-attempt create histogram bounds. The default
// Prometheus buckets stop at 10s, which makes a 300s p95 alert unable to fire.
var VMCreateBuckets = []float64{5, 10, 20, 30, 45, 60, 90, 120, 180, 240, 300, 450, 600, 900, 1200}

// MachineProvisionBuckets cover end-to-end provisioning until Ready or FailureReason.
var MachineProvisionBuckets = []float64{30, 60, 90, 120, 180, 240, 300, 450, 600, 900, 1200, 1800}

// PrismTaskBuckets cover one Prism task, from the task's own timestamps.
var PrismTaskBuckets = []float64{1, 2, 5, 10, 20, 30, 60, 90, 120, 180, 300, 600}

// Metrics is the set of CAPX infrastructure counters and histograms.
// Gauges live on MachinesCollector.
type Metrics struct {
	operations      *prometheus.CounterVec
	operationErrors *prometheus.CounterVec
	idempotent      *prometheus.CounterVec
	vmCreate        *prometheus.HistogramVec
	provision       *prometheus.HistogramVec
	prismDuration   *prometheus.HistogramVec
	prismResults    *prometheus.CounterVec
}

var current atomic.Pointer[Metrics]

func init() {
	current.Store(mustRegister(crmetrics.Registry))
}

// Default is the process-wide recorder used by controllers.
func Default() *Metrics {
	return current.Load()
}

// SwapForTest replaces the process recorder and its dedupe ledger until t finishes.
// Tests that call this must not use t.Parallel.
func SwapForTest(t testCleaner, reg prometheus.Registerer) *Metrics {
	t.Helper()
	replacement := mustRegister(reg)
	previous := current.Swap(replacement)
	previousLedger := currentLedger.Swap(NewLedger(time.Now, LedgerTTL))
	t.Cleanup(func() {
		current.Store(previous)
		currentLedger.Store(previousLedger)
	})
	return replacement
}

// testCleaner is the subset of *testing.T used here, so this file does not
// import testing in production builds' type graph beyond the method set.
type testCleaner interface {
	Helper()
	Cleanup(func())
}

func mustRegister(reg prometheus.Registerer) *Metrics {
	m := newMetrics()
	reg.MustRegister(
		m.operations,
		m.operationErrors,
		m.idempotent,
		m.vmCreate,
		m.provision,
		m.prismDuration,
		m.prismResults,
	)
	return m
}

func newMetrics() *Metrics {
	return &Metrics{
		operations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "capx_infra_operations_total",
			Help: "Logical CAPX infrastructure attempts by result. In-progress polls are not counted.",
		}, []string{"resource", "operation", "result"}),
		operationErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "capx_infra_operation_errors_total",
			Help: "Logical CAPX infrastructure failures. outcome=terminal only after FailureReason is set.",
		}, []string{"resource", "operation", "outcome", "class", "http_status"}),
		idempotent: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "capx_infra_idempotent_accepts_total",
			Help: "Operations accepted because the requested state already existed before CAPX started them.",
		}, []string{"resource", "operation", "reason"}),
		vmCreate: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "capx_infra_vm_create_duration_seconds",
			Help:    "One VM create attempt, excluding the 30-minute retry backoff. Completion is the Prism VM, not Status.Ready.",
			Buckets: VMCreateBuckets,
		}, []string{"result"}),
		provision: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "capx_infra_machine_provision_duration_seconds",
			Help:    "Time from infrastructure-provisioning start until Ready or FailureReason. Excludes pre-bootstrap waits.",
			Buckets: MachineProvisionBuckets,
		}, []string{"result"}),
		prismDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "capx_infra_prism_task_duration_seconds",
			Help:    "Prism task duration from task timestamps, or wall clock for a synchronous Wait. Not recorded for 404 or in-progress polls.",
			Buckets: PrismTaskBuckets,
		}, []string{"resource", "operation", "state"}),
		prismResults: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "capx_infra_prism_task_results_total",
			Help: "Terminal Prism task states. state is succeeded, failed, or canceled.",
		}, []string{"resource", "operation", "state"}),
	}
}

// RecordSuccess counts one completed logical attempt.
func (m *Metrics) RecordSuccess(resource, operation string) {
	if m == nil {
		return
	}
	m.operations.WithLabelValues(resource, operation, ResultSuccess).Inc()
}

// RecordError counts one failed logical attempt.
// terminal is true only when the caller has set FailureReason and will not retry.
func (m *Metrics) RecordError(resource, operation string, err error, terminal bool) {
	if m == nil || err == nil {
		return
	}
	outcome := OutcomeRetryable
	if terminal {
		outcome = OutcomeTerminal
	}
	class, httpStatus := Classify(err)
	m.operations.WithLabelValues(resource, operation, ResultError).Inc()
	m.operationErrors.WithLabelValues(resource, operation, outcome, class, httpStatus).Inc()
}

// RecordIdempotent counts a genuine pre-existing state. It does not count as an operation result.
func (m *Metrics) RecordIdempotent(resource, operation, reason string) {
	if m == nil {
		return
	}
	if reason != ReasonExistingVM && reason != ReasonAlreadyAbsent {
		return
	}
	m.idempotent.WithLabelValues(resource, operation, reason).Inc()
}

// ObserveVMCreate records one create attempt. d is the Prism task duration, not time spent in backoff.
func (m *Metrics) ObserveVMCreate(result string, d time.Duration) {
	if m == nil || !validResult(result) || d < 0 {
		return
	}
	m.vmCreate.WithLabelValues(result).Observe(d.Seconds())
}

// ObserveMachineProvision records end-to-end provisioning. d is measured from VMCreateStartedAtAnnotation.
func (m *Metrics) ObserveMachineProvision(result string, d time.Duration) {
	if m == nil || !validResult(result) || d < 0 {
		return
	}
	m.provision.WithLabelValues(result).Observe(d.Seconds())
}

// ObservePrismTask records a task that reached succeeded, failed, or canceled.
// hasDuration is false when the task did not carry timestamps; the result is still counted.
// Callers must not call this for an in-progress poll or a 404.
func (m *Metrics) ObservePrismTask(resource, operation, state string, d time.Duration, hasDuration bool) {
	if m == nil || !validTaskState(state) {
		return
	}
	m.prismResults.WithLabelValues(resource, operation, state).Inc()
	if hasDuration && d >= 0 {
		m.prismDuration.WithLabelValues(resource, operation, state).Observe(d.Seconds())
	}
}

func validResult(result string) bool {
	return result == ResultSuccess || result == ResultError
}

func validTaskState(state string) bool {
	switch state {
	case StateSucceeded, StateFailed, StateCanceled:
		return true
	default:
		return false
	}
}

// DurationFromTaskTimes returns CompletedTime minus CreatedTime, or StartedTime
// when CreatedTime is absent. ok is false when the task has not completed.
func DurationFromTaskTimes(created, started, completed *time.Time) (time.Duration, bool) {
	if completed == nil {
		return 0, false
	}
	start := created
	if start == nil {
		start = started
	}
	if start == nil {
		return 0, false
	}
	d := completed.Sub(*start)
	if d < 0 {
		return 0, false
	}
	return d, true
}

// ShouldRecordExistingVM reports whether FindVM hit a VM that CAPX did not create
// and is not still waiting on a create task.
func ShouldRecordExistingVM(vmUUID, creationTaskID string) bool {
	return vmUUID == "" && creationTaskID == ""
}

// ShouldRecordAlreadyAbsent reports whether this is the initial delete entry
// against a VM that was already gone, rather than the reconcile that just
// finished CAPX's own deletion task.
func ShouldRecordAlreadyAbsent(allowSubmit, justCompletedDeletion bool) bool {
	return allowSubmit && !justCompletedDeletion
}
