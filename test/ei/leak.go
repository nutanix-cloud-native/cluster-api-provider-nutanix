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

// leakKind is how an iteration is allowed to settle before delete.
// The check after delete is always the same: zero VMs with that name,
// and the VM count never went above one while the machine existed.
type leakKind int

const (
	// leakUp means the machine reaches Provisioned with one VM.
	leakUp leakKind = iota
	// leakDown means the machine reaches Failed with no VM.
	leakDown
	// leakVM means a VM exists (power-on or pool failure). Delete must remove it.
	leakVM
	// leakBackoff means CAPX armed the create retry or set failureReason, with no VM.
	leakBackoff
	// leakIdle means every attempt times out, CAPX keeps retrying, and no VM appears.
	leakIdle
)

// leakStep is one production failure, rotated across the sequential iterations.
type leakStep struct {
	title string
	kind  leakKind
	plan  simulator.FaultPlan
	image string
	seed  bool
	after string
}

// productionLeaks are the failures a user environment actually produces.
// The same shapes exist as catalog cases; this loop repeats them to look
// for a leaked or duplicated object.
func productionLeaks() []leakStep {
	return []leakStep{
		{title: "clean create", kind: leakUp},
		{title: "create HTTP 503 once", kind: leakUp, plan: httpPlan("POST", pathVMs, "$actions", 503, "SERVICE_UNAVAILABLE", "", 1)},
		{title: "create HTTP 429 once", kind: leakUp, plan: httpPlan("POST", pathVMs, "$actions", 429, "RATE_LIMIT_EXCEEDED", "", 1)},
		{title: "create HTTP 500 once", kind: leakUp, plan: httpPlan("POST", pathVMs, "$actions", 500, "INTERNAL_ERROR", "", 1)},
		{title: "create HTTP 504 once", kind: leakUp, plan: httpPlan("POST", pathVMs, "$actions", 504, "GATEWAY_TIMEOUT", "", 1)},
		{title: "create HTTP 408 once", kind: leakUp, plan: httpPlan("POST", pathVMs, "$actions", 408, "REQUEST_TIMEOUT", "", 1)},
		{title: "create HTTP 408 keeps timing out", kind: leakIdle, plan: httpPlan("POST", pathVMs, "$actions", 408, "REQUEST_TIMEOUT", "", 0)},
		{title: "create delayed two seconds", kind: leakUp, plan: simulator.FaultPlan{Rules: []simulator.HTTPFault{{
			Method: "POST", PathContains: pathVMs, PathExcludes: "$actions", Delay: 2 * time.Second, Times: 1,
		}}}},
		{title: "create response dropped after accept", kind: leakUp, plan: simulator.FaultPlan{Rules: []simulator.HTTPFault{{
			Method: "POST", PathContains: pathVMs, PathExcludes: "$actions", DropAfter: true, Times: 1,
		}}}},
		{title: "create connection dropped", kind: leakUp, plan: simulator.FaultPlan{Rules: []simulator.HTTPFault{{
			Method: "POST", PathContains: pathVMs, PathExcludes: "$actions", Drop: true, Times: 1,
		}}}},
		{title: "create HTTP 400", kind: leakDown, plan: httpPlan("POST", pathVMs, "$actions", 400, "VALIDATION_ERROR", "", 0)},
		{title: "create HTTP 403", kind: leakDown, plan: httpPlan("POST", pathVMs, "$actions", 403, "FORBIDDEN", "", 0)},
		{title: "create HTTP 404", kind: leakDown, plan: httpPlan("POST", pathVMs, "$actions", 404, "ENTITY_NOT_FOUND", "", 0)},
		{title: "image missing", kind: leakDown, image: "missing-image"},
		{title: "subnet missing", kind: leakDown, plan: simulator.FaultPlan{}},
		{title: "CreateVm task INTERNAL_ERROR", kind: leakBackoff, plan: simulator.FaultPlan{TaskRules: []simulator.TaskFault{{
			Operation: "kVmCreate", ErrorGroup: "INTERNAL_ERROR", Code: "VMM-10000", Message: "injected task failure",
		}}}},
		{title: "power-on HTTP 403", kind: leakVM, plan: httpPlan("POST", pathPowerOn, "", 403, "FORBIDDEN", "", 0)},
		{title: "power-on HTTP 503 once", kind: leakUp, plan: httpPlan("POST", pathPowerOn, "", 503, "SERVICE_UNAVAILABLE", "", 1)},
		{title: "address pool exhausted", kind: leakVM, plan: simulator.FaultPlan{ExhaustSubnet: "subnet-sim"}},
		{title: "category HTTP 503 once", kind: leakUp, plan: httpPlan("", pathCategories, "", 503, "SERVICE_UNAVAILABLE", "", 1)},
		{title: "category HTTP 403", kind: leakDown, plan: httpPlan("", pathCategories, "", 403, "FORBIDDEN", "", 0)},
		{title: "VM name already exists", kind: leakUp, seed: true},
		{title: "delete HTTP 503 once", kind: leakUp, after: "delete-503"},
		{title: "delete HTTP 504 once", kind: leakUp, after: "delete-504"},
		{title: "delete HTTP 429 once", kind: leakUp, after: "delete-429"},
	}
}

// runLeak creates clusters one at a time and, on each, runs a share of the
// iterations. iterations is the total, clusters is how many clusters share it.
// This is a leak and duplicate check, not a scale test: one machine at a time.
func runLeak(ctx context.Context, c client.Client, sim *simClient, iterations, clusters int) error {
	if clusters < 1 {
		clusters = 1
	}
	if iterations < clusters {
		return fmt.Errorf("leak iterations %d is smaller than clusters %d", iterations, clusters)
	}
	steps := productionLeaks()
	// The subnet-missing step needs the machine field, applied below.
	base, err := sim.inventory()
	if err != nil {
		return err
	}
	fmt.Printf("leak: %d iterations, %d clusters one at a time, inventory %+v\n", iterations, clusters, base)
	done := 0
	var categoryBaseline = -1
	for n := 0; n < clusters; n++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		clusterName = fmt.Sprintf("c%d", n+1)
		share := iterations / clusters
		if n < iterations%clusters {
			share++
		}
		if err := sim.clearFaults(); err != nil {
			return err
		}
		if err := ensureCluster(ctx, c); err != nil {
			return err
		}
		if err := waitCluster(ctx, c); err != nil {
			return err
		}
		var clusterCategories = -1
		for i := 0; i < share; i++ {
			step := steps[(done)%len(steps)]
			if step.title == "subnet missing" {
				step = leakStep{title: step.title, kind: leakDown}
			}
			name := fmt.Sprintf("%s-leak-%04d", clusterNow(), done)
			if err := runLeakIteration(ctx, c, sim, name, step); err != nil {
				return fmt.Errorf("cluster %s iteration %d %s: %w", clusterNow(), done, step.title, err)
			}
			inv, err := sim.inventory()
			if err != nil {
				return err
			}
			if inv.VMs != 0 || inv.ProtectionPolicies != 0 || inv.RecoveryPlans != 0 {
				return fmt.Errorf("cluster %s iteration %d %s left %+v", clusterNow(), done, step.title, inv)
			}
			if clusterCategories < 0 || (clusterCategories == 0 && inv.Categories > 0) {
				// The first machine can fail before CAPX creates categories.
				// The next machine may create the cluster's category set once.
				clusterCategories = inv.Categories
			} else if inv.Categories != clusterCategories {
				return fmt.Errorf("cluster %s category leak: holding %d, %d after %s",
					clusterNow(), clusterCategories, inv.Categories, step.title)
			}
			done++
			if done%20 == 0 {
				if err := compactAndCheck(sim, 0); err != nil {
					return err
				}
			}
			if done%10 == 0 || i == share-1 {
				fmt.Printf("leak %d/%d cluster %s categories %d\n", done, iterations, clusterNow(), inv.Categories)
			}
		}
		if err := deleteCluster(ctx, c); err != nil {
			return err
		}
		if err := compactAndCheck(sim, 0); err != nil {
			return err
		}
		inv, err := sim.inventory()
		if err != nil {
			return err
		}
		if inv.VMs != 0 {
			return fmt.Errorf("cluster %s left %d VM(s) after delete", clusterNow(), inv.VMs)
		}
		if categoryBaseline < 0 {
			categoryBaseline = inv.Categories
		}
		fmt.Printf("leak: deleted %s, compacted, categories %d\n", clusterNow(), inv.Categories)
	}
	clusterName = cluster
	inv, err := sim.inventory()
	if err != nil {
		return err
	}
	if inv.VMs != 0 || inv.ProtectionPolicies != 0 || inv.RecoveryPlans != 0 {
		return fmt.Errorf("leak run finished with %+v", inv)
	}
	fmt.Printf("leak: %d iterations, 0 leftover VMs, categories %d (first cluster left %d)\n",
		done, inv.Categories, categoryBaseline)
	return nil
}

func runLeakIteration(ctx context.Context, c client.Client, sim *simClient, name string, step leakStep) error {
	if err := sim.clearFaults(); err != nil {
		return err
	}
	if err := sim.putFaults(step.plan); err != nil {
		return err
	}
	defer func() { _ = sim.clearFaults() }()
	if step.seed {
		if err := sim.seedVM(name); err != nil {
			return err
		}
	}
	tc := Case{Image: step.image}
	if step.title == "subnet missing" {
		tc.Subnet = "missing-subnet"
	}
	if err := createMachine(ctx, c, name, tc); err != nil {
		return err
	}
	if _, err := waitLeak(ctx, c, sim, name, step.kind); err != nil {
		_ = deleteMachine(ctx, c, name)
		_ = waitGone(ctx, c, sim, name)
		return err
	}
	if err := cleanupAfter(ctx, c, sim, name, Case{After: step.after, Expect: Expect{Outcome: OutcomeProvisioned, VMs: 1}}); err != nil {
		return err
	}
	n, err := sim.vmsNamed(name)
	if err != nil {
		return err
	}
	if n != 0 {
		return fmt.Errorf("%d VM(s) named %s remain", n, name)
	}
	return nil
}

func waitLeak(ctx context.Context, c client.Client, sim *simClient, name string, kind leakKind) (observation, error) {
	started := time.Now()
	deadline := started.Add(40 * time.Second)
	var last observation
	var maxVMs int
	var vmSince time.Time
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		o, err := readObservation(ctx, c, sim, name)
		if err == nil {
			last = o
			if o.vmCount > maxVMs {
				maxVMs = o.vmCount
			}
			if maxVMs > 1 {
				return o, fmt.Errorf("duplicate VMs: %d", maxVMs)
			}
			if o.vmCount == 1 && vmSince.IsZero() {
				vmSince = time.Now()
			}
			if leakSettled(kind, o, vmSince, started) {
				return o, nil
			}
		}
		if time.Now().After(deadline) {
			return last, fmt.Errorf("not settled after 40s: %s", last)
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-tick.C:
		}
	}
}

func leakSettled(kind leakKind, o observation, vmSince, started time.Time) bool {
	switch kind {
	case leakUp:
		return o.failureReason == "" && o.phase == "Provisioned" && o.providerID != "" && o.vmCount == 1 && o.addresses > 0
	case leakDown:
		return o.failureReason != "" && o.vmCount == 0
	case leakBackoff:
		return o.vmCount == 0 && (o.failureReason != "" || o.retryAfter != "")
	case leakIdle:
		// A create that keeps returning 408 never stores a VM. CAPX does not
		// set failureReason, so the leak bar is "still zero VMs" after the
		// SDK has retried once.
		return o.vmCount == 0 && o.providerID == "" && time.Since(started) > 20*time.Second
	case leakVM:
		if o.vmCount != 1 {
			return false
		}
		if o.failureReason != "" {
			return true
		}
		return !vmSince.IsZero() && time.Since(vmSince) > 12*time.Second
	default:
		return false
	}
}

func compactAndCheck(sim *simClient, wantVMs int) error {
	before, err := sim.inventory()
	if err != nil {
		return err
	}
	result, err := sim.compact()
	if err != nil {
		return err
	}
	after, err := sim.inventory()
	if err != nil {
		return err
	}
	if after != before {
		return fmt.Errorf("compaction changed live inventory from %+v to %+v", before, after)
	}
	if after.VMs != wantVMs {
		return fmt.Errorf("compaction left %d VMs, want %d", after.VMs, wantVMs)
	}
	fmt.Printf("compact: tasks %d->%d creates %d->%d posts %d->%d vms %d categories %d\n",
		result.TasksBefore, result.TasksAfter, result.CreatesBefore, result.CreatesAfter,
		result.PostsBefore, result.PostsAfter, result.VMs, result.Categories)
	return nil
}
