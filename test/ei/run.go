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
	"os"
	"path/filepath"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/test/simulator"
)

// Options selects what the runner executes.
type Options struct {
	WorkDir string
	SimURL  string
	// Filter is "all", a class (http, group, task, power, lookup, category,
	// cluster, idempotency, delete, resource), or comma-separated case ids.
	Filter string
	// Soak is how many extra create/delete iterations to run after the catalog.
	// 5000 is the orphan and duplicate qualification bar. The nightly job uses
	// a small number so it finishes; raise it with EI_SOAK.
	Soak int
	// Leak is the sequential leak and duplicate iteration count. When set, the
	// catalog is skipped and iterations are spread across Clusters, one cluster
	// at a time.
	Leak     int
	Clusters int
	Client   client.Client
}

// Result is one case outcome, written to the work directory.
type Result struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Class    string `json:"class"`
	Passed   bool   `json:"passed"`
	Duration string `json:"duration"`
	Expected string `json:"expected"`
	Actual   string `json:"actual,omitempty"`
	Error    string `json:"error,omitempty"`
	Note     string `json:"note,omitempty"`
}

// Run creates one cluster, then runs each selected case and the optional soak.
func Run(ctx context.Context, opt Options) error {
	if opt.Filter == "" {
		opt.Filter = "all"
	}
	cases, err := Select(opt.Filter)
	if err != nil {
		return err
	}
	sim := newSimClient(opt.SimURL)
	if err := os.MkdirAll(filepath.Join(opt.WorkDir, "cases"), 0o755); err != nil {
		return err
	}
	if opt.Leak > 0 {
		fmt.Printf("ei: leak %d iterations across %d clusters, workdir %s\n", opt.Leak, opt.Clusters, opt.WorkDir)
		if err := runLeak(ctx, opt.Client, sim, opt.Leak, opt.Clusters); err != nil {
			return err
		}
		fmt.Printf("\nEI RESULT: leak passed, %d iterations, 0 leftover VMs\n", opt.Leak)
		return nil
	}
	fmt.Printf("ei: %d case(s), filter %q, soak %d, workdir %s\n", len(cases), opt.Filter, opt.Soak, opt.WorkDir)
	if err := sim.clearFaults(); err != nil {
		return fmt.Errorf("simulator faults: %w", err)
	}
	if err := ensureCluster(ctx, opt.Client); err != nil {
		return err
	}
	if err := waitCluster(ctx, opt.Client); err != nil {
		return err
	}

	var results []Result
	passed := 0
	for _, tc := range cases {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		res := runCase(ctx, opt.Client, sim, opt.WorkDir, tc)
		results = append(results, res)
		if res.Passed {
			passed++
			fmt.Printf("PASS %s %s (%s)\n", res.ID, res.Title, res.Duration)
			continue
		}
		fmt.Printf("FAIL %s %s (%s)\n  expected: %s\n  actual: %s\n  error: %s\n  note: %s\n  detail: %s\n",
			res.ID, res.Title, res.Duration, res.Expected, res.Actual, res.Error, res.Note,
			filepath.Join(opt.WorkDir, "cases", res.ID+".txt"))
	}
	if opt.Soak > 0 {
		results, passed = appendSoak(ctx, opt, sim, results, passed)
	}
	if err := writeReport(opt.WorkDir, results); err != nil {
		return err
	}
	failed := len(results) - passed
	fmt.Printf("\nEI RESULT: %d passed, %d failed, report %s\n", passed, failed, filepath.Join(opt.WorkDir, "junit.xml"))
	if failed > 0 {
		return fmt.Errorf("%d case(s) failed", failed)
	}
	return nil
}

func appendSoak(ctx context.Context, opt Options, sim *simClient, results []Result, passed int) ([]Result, int) {
	if err := runSoak(ctx, opt.Client, sim, opt.Soak); err != nil {
		fmt.Printf("FAIL SOAK %v\n", err)
		return append(results, Result{ID: "SOAK", Title: "transient create/delete iterations", Passed: false, Error: err.Error()}), passed
	}
	fmt.Printf("PASS SOAK %d iterations, zero orphans, zero duplicate VMs\n", opt.Soak)
	return append(results, Result{ID: "SOAK", Title: fmt.Sprintf("%d iterations", opt.Soak), Passed: true}), passed + 1
}

func runCase(ctx context.Context, c client.Client, sim *simClient, workDir string, tc Case) Result {
	start := time.Now()
	name := machineName(tc.ID)
	res := Result{ID: tc.ID, Title: tc.Title, Class: tc.Class, Expected: tc.Describe(), Note: tc.Note}
	cleaned := false

	finish := func(err error, actual string) Result {
		if !cleaned {
			_ = forceDelete(ctx, c, sim, name)
		}
		res.Duration = time.Since(start).Round(time.Millisecond).String()
		res.Actual = actual
		res.Passed = err == nil
		if err != nil {
			res.Error = err.Error()
			_ = os.WriteFile(filepath.Join(workDir, "cases", tc.ID+".txt"), []byte(debugDump(workDir, tc, name, actual, err)), 0o644)
		}
		_ = sim.clearFaults()
		return res
	}

	if err := sim.clearFaults(); err != nil {
		return finish(err, "")
	}
	if err := sim.putFaults(tc.Plan); err != nil {
		return finish(err, "")
	}
	if tc.SeedVM {
		if err := sim.seedVM(name); err != nil {
			return finish(err, "")
		}
	}
	if err := createMachine(ctx, c, name, tc); err != nil {
		return finish(err, "")
	}
	obs, err := waitOutcome(ctx, c, sim, name, tc)
	if err != nil {
		return finish(fmt.Errorf("%w\nlast: %s", err, obs), obs.String())
	}
	if err := assertNextCall(sim, tc); err != nil {
		return finish(err, obs.String())
	}
	if err := cleanupAfter(ctx, c, sim, name, tc); err != nil {
		return finish(err, obs.String())
	}
	cleaned = true
	return finish(nil, obs.String())
}

func cleanupAfter(ctx context.Context, c client.Client, sim *simClient, name string, tc Case) error {
	if err := sim.clearFaults(); err != nil {
		return err
	}
	plan, oob, err := afterPlan(tc.After)
	if err != nil {
		return err
	}
	if plan != nil {
		if err := sim.putFaults(*plan); err != nil {
			return err
		}
	}
	if oob {
		if err := sim.deleteVM(name); err != nil {
			return err
		}
	}
	if err := deleteMachine(ctx, c, name); err != nil {
		return err
	}
	if err := waitGone(ctx, c, sim, name); err != nil {
		return fmt.Errorf("orphaned resources: %w", err)
	}
	return nil
}

func forceDelete(ctx context.Context, c client.Client, sim *simClient, name string) error {
	_ = sim.clearFaults()
	if err := deleteMachine(ctx, c, name); err != nil {
		return err
	}
	return waitGone(context.Background(), c, sim, name)
}

func afterPlan(after string) (*simulator.FaultPlan, bool, error) {
	switch after {
	case "":
		return nil, false, nil
	case "delete-504":
		p := httpPlan("DELETE", pathVMs, "", 504, "GATEWAY_TIMEOUT", "", 1)
		return &p, false, nil
	case "delete-503":
		p := httpPlan("DELETE", pathVMs, "", 503, "SERVICE_UNAVAILABLE", "", 1)
		return &p, false, nil
	case "delete-500":
		p := httpPlan("DELETE", pathVMs, "", 500, "INTERNAL_ERROR", "", 1)
		return &p, false, nil
	case "delete-429":
		p := httpPlan("DELETE", pathVMs, "", 429, "RATE_LIMIT_EXCEEDED", "", 1)
		return &p, false, nil
	case "delete-oob":
		return nil, true, nil
	case "delete-task":
		p := simulator.FaultPlan{TaskRules: []simulator.TaskFault{{
			Operation: "kVmDelete", ErrorGroup: "INTERNAL_ERROR", Code: "SIM-50000",
			Message: "injected delete task failure", Times: 1,
		}}}
		return &p, false, nil
	default:
		return nil, false, fmt.Errorf("unknown cleanup %q", after)
	}
}

// assertNextCall checks a transient fault that is armed for exactly one
// response. The first matching Prism call must be that status, and a later
// call to the same path must succeed. That is the "next retry passes" contract.
func assertNextCall(sim *simClient, tc Case) error {
	if tc.Expect.Outcome != OutcomeProvisioned || len(tc.Plan.Rules) != 1 || len(tc.Plan.TaskRules) != 0 {
		return nil
	}
	rule := tc.Plan.Rules[0]
	if rule.Times != 1 || rule.Status < 400 || rule.Drop || rule.DropAfter || rule.RawBody != "" || rule.EmptyBody {
		return nil
	}
	calls, err := sim.calls()
	if err != nil {
		return err
	}
	sawFault := false
	for _, call := range calls {
		if rule.Method != "" && !strings.EqualFold(call.Method, rule.Method) {
			continue
		}
		if rule.PathContains != "" && !strings.Contains(call.Path, rule.PathContains) {
			continue
		}
		if rule.PathExcludes != "" && strings.Contains(call.Path, rule.PathExcludes) {
			continue
		}
		if !sawFault {
			if call.Status != rule.Status {
				return fmt.Errorf("first %s %s call was HTTP %d, want %d", rule.Method, rule.PathContains, call.Status, rule.Status)
			}
			sawFault = true
			continue
		}
		if call.Status >= 200 && call.Status < 300 {
			return nil
		}
	}
	if !sawFault {
		return fmt.Errorf("Prism never returned the injected HTTP %d on %s", rule.Status, rule.PathContains)
	}
	return fmt.Errorf("HTTP %d on %s was not followed by a successful retry", rule.Status, rule.PathContains)
}
