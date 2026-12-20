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
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
)

var machinesCollectorMu sync.Mutex

// collectorListTimeout bounds the cache List in Collect. It stays below the
// default Prometheus scrape timeout (10s) so a List that waits on an unsynced
// cache cannot hang the /metrics handler.
const collectorListTimeout = 5 * time.Second

const (
	failureReasonCreate  = "CreateError"
	failureReasonPowerOn = "PowerOnError"
	failureReasonOther   = "other"
)

// preInfraReasons are waits that happen before CAPX talks to Prism.
// They must not start the stuck clock.
var preInfraReasons = map[string]struct{}{
	infrav1.ClusterInfrastructureNotReady: {},
	infrav1.ControlplaneNotInitialized:    {},
	infrav1.BootstrapDataNotReady:         {},
}

// MachinesCollector lists NutanixMachines from the informer cache on each scrape.
// Reconcile does not increment or decrement these gauges, so a restart or a
// missed reconcile cannot leak a stuck or failed series.
type MachinesCollector struct {
	mu     sync.RWMutex
	reader client.Reader
	now    func() time.Time

	ready      *prometheus.Desc
	failed     *prometheus.Desc
	stuck      *prometheus.Desc
	listErrors *prometheus.Desc

	listErrorCount atomic.Uint64
}

// RegisterMachinesCollector registers the scrape-time gauge collector.
// reader must be the manager's cache client. A second call updates that reader
// and does not register another collector, so unit tests can call runManager more than once.
func RegisterMachinesCollector(reader client.Reader) error {
	machinesCollectorMu.Lock()
	defer machinesCollectorMu.Unlock()

	err := crmetrics.Registry.Register(NewMachinesCollector(reader, time.Now))
	if err == nil {
		return nil
	}
	var alreadyRegistered prometheus.AlreadyRegisteredError
	if errors.As(err, &alreadyRegistered) {
		if existing, ok := alreadyRegistered.ExistingCollector.(*MachinesCollector); ok {
			existing.mu.Lock()
			existing.reader = reader
			existing.mu.Unlock()
			return nil
		}
	}
	return err
}

// NewMachinesCollector builds a collector. now is injectable for tests.
func NewMachinesCollector(reader client.Reader, now func() time.Time) *MachinesCollector {
	if now == nil {
		now = time.Now
	}
	return &MachinesCollector{
		reader: reader,
		now:    now,
		ready: prometheus.NewDesc(
			"capx_infra_machines_ready",
			"NutanixMachines with status.ready true, excluding machines that are deleting.",
			nil, nil,
		),
		failed: prometheus.NewDesc(
			"capx_infra_machines_failed",
			"NutanixMachines with status.failureReason set, by that reason. Excludes machines that are deleting.",
			[]string{"failure_reason"}, nil,
		),
		stuck: prometheus.NewDesc(
			"capx_infra_machines_create_stuck",
			"NutanixMachines in infrastructure provisioning longer than 8 minutes, excluding pre-bootstrap waits and terminal failures.",
			nil, nil,
		),
		listErrors: prometheus.NewDesc(
			"capx_infra_machines_collector_errors_total",
			"Scrapes where listing NutanixMachines from the cache failed. The ready, failed and stuck gauges are omitted from those scrapes.",
			nil, nil,
		),
	}
}

// Describe implements prometheus.Collector.
func (c *MachinesCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.ready
	ch <- c.failed
	ch <- c.stuck
	ch <- c.listErrors
}

// Collect implements prometheus.Collector.
func (c *MachinesCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.RLock()
	reader := c.reader
	c.mu.RUnlock()

	list := &infrav1.NutanixMachineList{}
	ctx, cancel := context.WithTimeout(context.Background(), collectorListTimeout)
	defer cancel()
	if err := reader.List(ctx, list); err != nil {
		// Do not emit an invalid metric: the controller-runtime handler would then
		// fail the whole /metrics response, dropping every other metric too.
		c.listErrorCount.Add(1)
		ctrllog.Log.WithName("capx-metrics").Error(err, "failed to list NutanixMachines for scrape-time gauges")
		ch <- prometheus.MustNewConstMetric(c.listErrors, prometheus.CounterValue, float64(c.listErrorCount.Load()))
		return
	}
	ch <- prometheus.MustNewConstMetric(c.listErrors, prometheus.CounterValue, float64(c.listErrorCount.Load()))

	now := c.now()
	var ready, stuck float64
	failed := map[string]float64{}
	for i := range list.Items {
		machine := &list.Items[i]
		if !machine.DeletionTimestamp.IsZero() {
			continue
		}
		if machine.Status.Ready && !failureReasonSet(machine) {
			ready++
		}
		if reason, ok := FailureReasonLabel(machine); ok {
			failed[reason]++
		}
		if MachineCreateStuck(machine, now) {
			stuck++
		}
	}

	ch <- prometheus.MustNewConstMetric(c.ready, prometheus.GaugeValue, ready)
	ch <- prometheus.MustNewConstMetric(c.stuck, prometheus.GaugeValue, stuck)
	// Only reasons that are present. An empty vector is not pre-filled with zeros.
	for reason, count := range failed {
		ch <- prometheus.MustNewConstMetric(c.failed, prometheus.GaugeValue, count, reason)
	}
}

// FailureReasonLabel maps status.failureReason onto the closed label.
// ok is false when the machine is not failed.
func FailureReasonLabel(machine *infrav1.NutanixMachine) (string, bool) {
	if machine == nil || machine.Status.FailureReason == nil || *machine.Status.FailureReason == "" {
		return "", false
	}
	switch *machine.Status.FailureReason {
	case failureReasonCreate:
		return failureReasonCreate, true
	case failureReasonPowerOn:
		return failureReasonPowerOn, true
	default:
		return failureReasonOther, true
	}
}

// MachineCreateStuck reports whether machine counts toward the stuck gauge at now.
func MachineCreateStuck(machine *infrav1.NutanixMachine, now time.Time) bool {
	if machine == nil || !machine.DeletionTimestamp.IsZero() || machine.Status.Ready {
		return false
	}
	if failureReasonSet(machine) || failureMessageSet(machine) {
		return false
	}
	if waitingBeforeInfra(machine) {
		return false
	}
	started, ok := ProvisioningStartedAt(machine)
	if !ok {
		return false
	}
	return now.Sub(started) > MachineStuckAfter
}

// StampVMCreateStartedAt records the infrastructure-provisioning start once.
// A reconcile that reads the object from a stale cache, before the first stamp
// is visible, reuses the value this process already stamped instead of
// writing a later time over it.
func StampVMCreateStartedAt(obj metav1.Object, now time.Time) {
	if obj == nil {
		return
	}
	annotations := obj.GetAnnotations()
	if existing := annotations[VMCreateStartedAtAnnotation]; existing != "" {
		DefaultLedger().Remember(stampLedgerKey(obj), existing)
		return
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	stamp, _ := DefaultLedger().Remember(stampLedgerKey(obj), now.UTC().Format(time.RFC3339))
	annotations[VMCreateStartedAtAnnotation] = stamp
	obj.SetAnnotations(annotations)
}

func stampLedgerKey(obj metav1.Object) string {
	return "vm-create-started-at/" + ObjectKey(obj)
}

// ProvisioningStartedAt parses the start annotation.
func ProvisioningStartedAt(obj metav1.Object) (time.Time, bool) {
	if obj == nil {
		return time.Time{}, false
	}
	raw := obj.GetAnnotations()[VMCreateStartedAtAnnotation]
	if raw == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

func failureReasonSet(machine *infrav1.NutanixMachine) bool {
	return machine.Status.FailureReason != nil && *machine.Status.FailureReason != ""
}

func failureMessageSet(machine *infrav1.NutanixMachine) bool {
	return machine.Status.FailureMessage != nil && *machine.Status.FailureMessage != ""
}

// waitingBeforeInfra reports whether the VMProvisioned reason is a current
// pre-infrastructure wait.
//
// The controller writes BootstrapDataNotReady and ControlplaneNotInitialized
// only while spec.bootstrapRef is unset. Once it is set, ensureBootstrapRef
// returns early and nothing rewrites the condition until the VM is provisioned,
// so those reasons are stale. Treating them as waits would hide machines that
// fail later, before VM creation (Prism unreachable, PC version, project or
// image lookups). ClusterInfrastructureNotReady is checked on every reconcile
// before bootstrap data and stays current.
func waitingBeforeInfra(machine *infrav1.NutanixMachine) bool {
	reason := vmProvisionedReason(machine)
	if _, preInfra := preInfraReasons[reason]; !preInfra {
		return false
	}
	if reason == infrav1.ClusterInfrastructureNotReady {
		return true
	}
	return machine.Spec.BootstrapRef == nil
}

func vmProvisionedReason(machine *infrav1.NutanixMachine) string {
	for _, condition := range machine.Status.Conditions {
		if condition.Type == infrav1.VMProvisionedCondition {
			return condition.Reason
		}
	}
	return ""
}
