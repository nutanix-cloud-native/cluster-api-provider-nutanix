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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	capiv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1" //nolint:staticcheck // status conditions are still v1beta1
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
)

func TestMachinesCollectorReadsCacheAtScrape(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	started := now.Add(-11 * time.Minute).Format(time.RFC3339)
	recent := now.Add(-time.Minute).Format(time.RFC3339)
	deleting := metav1.NewTime(now)

	machines := []runtime.Object{
		machine("ready", func(m *infrav1.NutanixMachine) {
			m.Status.Ready = true
		}),
		machine("create-failed", func(m *infrav1.NutanixMachine) {
			reason := failureReasonCreate
			m.Status.FailureReason = &reason
		}),
		machine("power-failed", func(m *infrav1.NutanixMachine) {
			reason := failureReasonPowerOn
			m.Status.FailureReason = &reason
		}),
		machine("other-failed", func(m *infrav1.NutanixMachine) {
			reason := "DeleteError"
			m.Status.FailureReason = &reason
		}),
		machine("stuck-in-backoff", func(m *infrav1.NutanixMachine) {
			m.Annotations = map[string]string{VMCreateStartedAtAnnotation: started}
		}),
		machine("still-working", func(m *infrav1.NutanixMachine) {
			m.Annotations = map[string]string{VMCreateStartedAtAnnotation: recent}
		}),
		machine("waiting-for-bootstrap", func(m *infrav1.NutanixMachine) {
			m.Annotations = map[string]string{VMCreateStartedAtAnnotation: started}
			m.Status.Conditions = capiv1beta1.Conditions{{
				Type:   infrav1.VMProvisionedCondition,
				Status: "False",
				Reason: infrav1.BootstrapDataNotReady,
			}}
		}),
		machine("no-clock", func(m *infrav1.NutanixMachine) {}),
		machine("deleting-failed", func(m *infrav1.NutanixMachine) {
			reason := failureReasonCreate
			m.Status.FailureReason = &reason
			m.DeletionTimestamp = &deleting
			m.Finalizers = []string{infrav1.NutanixMachineFinalizer}
		}),
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(NewMachinesCollector(fakeClient(t, machines...), func() time.Time { return now }))

	require.Equal(t, 1.0, gauge(t, reg, "capx_infra_machines_ready", nil))
	require.Equal(t, 1.0, gauge(t, reg, "capx_infra_machines_create_stuck", nil))
	require.Equal(t, 1.0, gauge(t, reg, "capx_infra_machines_failed", map[string]string{"failure_reason": failureReasonCreate}))
	require.Equal(t, 1.0, gauge(t, reg, "capx_infra_machines_failed", map[string]string{"failure_reason": failureReasonPowerOn}))
	require.Equal(t, 1.0, gauge(t, reg, "capx_infra_machines_failed", map[string]string{"failure_reason": failureReasonOther}))
}

func TestMachineCreateStuckExcludesPreInfraAndTerminal(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	old := now.Add(-30 * time.Minute).Format(time.RFC3339)

	cases := []struct {
		name string
		edit func(*infrav1.NutanixMachine)
		want bool
	}{
		{name: "no annotation", edit: func(*infrav1.NutanixMachine) {}, want: false},
		{
			name: "creation timestamp is not the clock",
			edit: func(m *infrav1.NutanixMachine) {
				m.CreationTimestamp = metav1.NewTime(now.Add(-time.Hour))
			},
			want: false,
		},
		{
			name: "backoff older than 8 minutes is stuck",
			edit: func(m *infrav1.NutanixMachine) {
				m.Annotations = map[string]string{VMCreateStartedAtAnnotation: old}
			},
			want: true,
		},
		{
			name: "just under 8 minutes is not stuck",
			edit: func(m *infrav1.NutanixMachine) {
				m.Annotations = map[string]string{
					VMCreateStartedAtAnnotation: now.Add(-7*time.Minute - 59*time.Second).Format(time.RFC3339),
				}
			},
			want: false,
		},
		{
			name: "exactly past 8 minutes is stuck before MHC at 10 minutes",
			edit: func(m *infrav1.NutanixMachine) {
				m.Annotations = map[string]string{
					VMCreateStartedAtAnnotation: now.Add(-8*time.Minute - time.Second).Format(time.RFC3339),
				}
			},
			want: true,
		},
		{
			name: "cluster infrastructure not ready",
			edit: func(m *infrav1.NutanixMachine) {
				m.Annotations = map[string]string{VMCreateStartedAtAnnotation: old}
				m.Status.Conditions = capiv1beta1.Conditions{{
					Type: infrav1.VMProvisionedCondition, Status: "False", Reason: infrav1.ClusterInfrastructureNotReady,
				}}
			},
		},
		{
			name: "control plane not initialized",
			edit: func(m *infrav1.NutanixMachine) {
				m.Annotations = map[string]string{VMCreateStartedAtAnnotation: old}
				m.Status.Conditions = capiv1beta1.Conditions{{
					Type: infrav1.VMProvisionedCondition, Status: "False", Reason: infrav1.ControlplaneNotInitialized,
				}}
			},
		},
		{
			// Live: a worker waited for bootstrap data, then failed at PC version
			// for 9 minutes with the stale reason still set.
			name: "stale bootstrap wait after bootstrapRef is set is stuck",
			edit: func(m *infrav1.NutanixMachine) {
				m.Annotations = map[string]string{VMCreateStartedAtAnnotation: old}
				m.Spec.BootstrapRef = &corev1.ObjectReference{Kind: "Secret", Name: "m"}
				m.Status.Conditions = capiv1beta1.Conditions{{
					Type: infrav1.VMProvisionedCondition, Status: "False", Reason: infrav1.BootstrapDataNotReady,
				}}
			},
			want: true,
		},
		{
			name: "stale control plane wait after bootstrapRef is set is stuck",
			edit: func(m *infrav1.NutanixMachine) {
				m.Annotations = map[string]string{VMCreateStartedAtAnnotation: old}
				m.Spec.BootstrapRef = &corev1.ObjectReference{Kind: "Secret", Name: "m"}
				m.Status.Conditions = capiv1beta1.Conditions{{
					Type: infrav1.VMProvisionedCondition, Status: "False", Reason: infrav1.ControlplaneNotInitialized,
				}}
			},
			want: true,
		},
		{
			name: "bootstrap wait without bootstrapRef is not stuck",
			edit: func(m *infrav1.NutanixMachine) {
				m.Annotations = map[string]string{VMCreateStartedAtAnnotation: old}
				m.Status.Conditions = capiv1beta1.Conditions{{
					Type: infrav1.VMProvisionedCondition, Status: "False", Reason: infrav1.BootstrapDataNotReady,
				}}
			},
		},
		{
			name: "cluster infrastructure not ready is a current wait even with bootstrapRef",
			edit: func(m *infrav1.NutanixMachine) {
				m.Annotations = map[string]string{VMCreateStartedAtAnnotation: old}
				m.Spec.BootstrapRef = &corev1.ObjectReference{Kind: "Secret", Name: "m"}
				m.Status.Conditions = capiv1beta1.Conditions{{
					Type: infrav1.VMProvisionedCondition, Status: "False", Reason: infrav1.ClusterInfrastructureNotReady,
				}}
			},
		},
		{
			name: "failure reason wins over the clock",
			edit: func(m *infrav1.NutanixMachine) {
				m.Annotations = map[string]string{VMCreateStartedAtAnnotation: old}
				reason := failureReasonCreate
				m.Status.FailureReason = &reason
			},
		},
		{
			name: "failure message wins over the clock",
			edit: func(m *infrav1.NutanixMachine) {
				m.Annotations = map[string]string{VMCreateStartedAtAnnotation: old}
				msg := "create failed"
				m.Status.FailureMessage = &msg
			},
		},
		{
			name: "ready",
			edit: func(m *infrav1.NutanixMachine) {
				m.Annotations = map[string]string{VMCreateStartedAtAnnotation: old}
				m.Status.Ready = true
			},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got := machine("m", tt.edit)
			require.Equal(t, tt.want, MachineCreateStuck(got, now))
		})
	}
}

func TestStampVMCreateStartedAtOnce(t *testing.T) {
	machine := &infrav1.NutanixMachine{}
	first := time.Date(2026, 12, 5, 1, 2, 3, 0, time.UTC)
	StampVMCreateStartedAt(machine, first)
	StampVMCreateStartedAt(machine, first.Add(time.Hour))

	got, ok := ProvisioningStartedAt(machine)
	require.True(t, ok)
	require.True(t, got.Equal(first))
}

// failingReader is a cache reader whose List fails, recording whether the
// context it received had a deadline.
type failingReader struct {
	client.Reader
	err         error
	hadDeadline bool
}

func (r *failingReader) List(ctx context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	_, r.hadDeadline = ctx.Deadline()
	return r.err
}

func TestMachinesCollectorListErrorKeepsOtherMetrics(t *testing.T) {
	reader := &failingReader{err: errors.New("cache not synced")}
	reg := prometheus.NewRegistry()
	reg.MustRegister(NewMachinesCollector(reader, time.Now))
	other := prometheus.NewCounter(prometheus.CounterOpts{Name: "other_total", Help: "unrelated"})
	reg.MustRegister(other)
	other.Inc()

	// Before the fix the collector emitted an invalid metric, which makes Gather
	// return an error and the controller-runtime handler fail the whole scrape.
	got, err := reg.Gather()
	require.NoError(t, err)
	require.True(t, reader.hadDeadline, "List must be bounded")

	names := map[string]float64{}
	for _, family := range got {
		for _, metric := range family.GetMetric() {
			if c := metric.GetCounter(); c != nil {
				names[family.GetName()] = c.GetValue()
			} else {
				names[family.GetName()] = metric.GetGauge().GetValue()
			}
		}
	}
	require.Equal(t, 1.0, names["other_total"])
	require.Equal(t, 1.0, names["capx_infra_machines_collector_errors_total"])
	require.NotContains(t, names, "capx_infra_machines_ready")
	require.NotContains(t, names, "capx_infra_machines_create_stuck")

	// Each failed scrape counts once (counterValue gathers a second time).
	require.Equal(t, 2.0, counterValue(t, reg, "capx_infra_machines_collector_errors_total"))
}

func TestMachinesCollectorReportsZeroErrorsOnSuccess(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(NewMachinesCollector(fakeClient(t), time.Now))
	require.Equal(t, 0.0, counterValue(t, reg, "capx_infra_machines_collector_errors_total"))
	require.Equal(t, 0.0, gauge(t, reg, "capx_infra_machines_ready", nil))
}

func counterValue(t *testing.T, reg prometheus.Gatherer, name string) float64 {
	t.Helper()
	for _, family := range families(t, reg) {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			return metric.GetCounter().GetValue()
		}
	}
	t.Fatalf("metric %s not found", name)
	return 0
}

func TestRegisterMachinesCollectorIsIdempotent(t *testing.T) {
	first := fakeClient(t)
	second := fakeClient(t, machine("ready", func(m *infrav1.NutanixMachine) {
		m.Status.Ready = true
	}))

	require.NoError(t, RegisterMachinesCollector(first))
	require.NoError(t, RegisterMachinesCollector(second))

	families, err := crmetrics.Registry.Gather()
	require.NoError(t, err)
	var ready float64
	for _, family := range families {
		if family.GetName() != "capx_infra_machines_ready" {
			continue
		}
		for _, metric := range family.GetMetric() {
			ready = metric.GetGauge().GetValue()
		}
	}
	require.Equal(t, 1.0, ready)
}

func machine(name string, edit func(*infrav1.NutanixMachine)) *infrav1.NutanixMachine {
	out := &infrav1.NutanixMachine{}
	out.Name = name
	out.Namespace = "ns"
	if edit != nil {
		edit(out)
	}
	return out
}

func fakeClient(t *testing.T, objects ...runtime.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, infrav1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objects...).Build()
}

func gauge(t *testing.T, reg prometheus.Gatherer, name string, labels map[string]string) float64 {
	t.Helper()
	for _, family := range families(t, reg) {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			if labelsMatch(metric, labels) && metric.GetGauge() != nil {
				return metric.GetGauge().GetValue()
			}
		}
	}
	return 0
}
