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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	capxmetrics "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/pkg/metrics"
)

func TestVirtualHADomainProtectionPolicyMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	capxmetrics.SwapForTest(t, reg)

	capxmetrics.Default().RecordSuccess(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy)
	capxmetrics.Default().RecordError(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, errors.New("create failed"), false)
	capxmetrics.Default().RecordIdempotent(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpProtectionPolicy, capxmetrics.ReasonAlreadyAbsent)
	capxmetrics.Default().RecordSuccess(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan)
	capxmetrics.Default().ObservePrismTask(capxmetrics.ResourceNutanixVirtualHADomain, capxmetrics.OpRecoveryPlan, capxmetrics.StateSucceeded, 12*time.Second, true)

	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operations_total", map[string]string{
		"resource":  capxmetrics.ResourceNutanixVirtualHADomain,
		"operation": capxmetrics.OpProtectionPolicy,
		"result":    capxmetrics.ResultSuccess,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_operation_errors_total", map[string]string{
		"resource":  capxmetrics.ResourceNutanixVirtualHADomain,
		"operation": capxmetrics.OpProtectionPolicy,
		"outcome":   capxmetrics.OutcomeRetryable,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_idempotent_accepts_total", map[string]string{
		"resource":  capxmetrics.ResourceNutanixVirtualHADomain,
		"operation": capxmetrics.OpProtectionPolicy,
		"reason":    capxmetrics.ReasonAlreadyAbsent,
	}))
	require.Equal(t, 1.0, metricValue(t, reg, "capx_infra_prism_task_results_total", map[string]string{
		"resource":  capxmetrics.ResourceNutanixVirtualHADomain,
		"operation": capxmetrics.OpRecoveryPlan,
		"state":     capxmetrics.StateSucceeded,
	}))
}
