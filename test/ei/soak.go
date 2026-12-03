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

package ei

import (
	"context"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/test/simulator"
)

// runSoak creates and deletes machines under one HTTP 503 on the first VM
// create of each machine. The retry must succeed. iterations is the machine
// count. 10000 is the controller-level qualification bar; the fast Prism-wide
// bar is TestNegativeRoundTrip (make test-ei-rounds).
func runSoak(ctx context.Context, c client.Client, sim *simClient, iterations int) error {
	if err := sim.clearFaults(); err != nil {
		return err
	}
	defer func() { _ = sim.clearFaults() }()
	const batch = 10
	baseline := -1
	for done := 0; done < iterations; {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		size := batch
		if done+size > iterations {
			size = iterations - done
		}
		if err := sim.putFaults(simulator.FaultPlan{Rules: []simulator.HTTPFault{{
			Name: "soak-503", Method: "POST", PathContains: pathVMs, PathExcludes: "$actions",
			Status: 503, ErrorGroup: "SERVICE_UNAVAILABLE", Times: size,
			Message: "soak transient 503",
		}}}); err != nil {
			return err
		}
		names := make([]string, 0, size)
		for i := 0; i < size; i++ {
			name := fmt.Sprintf("%s-soak-%05d", clusterNow(), done+i)
			if err := createMachine(ctx, c, name, Case{}); err != nil {
				return err
			}
			names = append(names, name)
		}
		tc := Case{Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1, Within: 3 * time.Minute}}
		for _, name := range names {
			if _, err := waitOutcome(ctx, c, sim, name, tc); err != nil {
				return fmt.Errorf("soak %s: %w", name, err)
			}
		}
		if err := sim.clearFaults(); err != nil {
			return err
		}
		for _, name := range names {
			if err := deleteMachine(ctx, c, name); err != nil {
				return err
			}
			if err := waitGone(ctx, c, sim, name); err != nil {
				return fmt.Errorf("soak orphan %s: %w", name, err)
			}
		}
		inv, err := sim.inventory()
		if err != nil {
			return err
		}
		if inv.VMs != 0 || inv.ProtectionPolicies != 0 || inv.RecoveryPlans != 0 {
			return fmt.Errorf("soak %d left %+v", done, inv)
		}
		if baseline < 0 {
			baseline = inv.Categories
		} else if inv.Categories != baseline {
			return fmt.Errorf("category leak: %d after the first batch, %d now", baseline, inv.Categories)
		}
		done += size
		fmt.Printf("soak %d/%d\n", done, iterations)
	}
	left, err := sim.vms()
	if err != nil {
		return err
	}
	if len(left) != 0 {
		return fmt.Errorf("%d VM(s) still present after soak", len(left))
	}
	return nil
}
