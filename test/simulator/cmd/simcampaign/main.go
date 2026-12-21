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

// simcampaign runs the CAPX resource-correctness failure campaign against
// ntnx-sim: repeated create/delete/retry/restart scenarios with automated
// orphan and duplicate VM detection.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	rc "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/test/resourcecorrectness"
)

type scenarioSpec struct {
	ID       string
	Name     string
	Count    int
	Run      func(*campaignCtx) error
}

func defaultDistribution() []scenarioSpec {
	return []scenarioSpec{
		{ID: "S1", Name: "happy-path", Count: 200, Run: runS1},
		{ID: "S2", Name: "concurrent-10", Count: 100, Run: runS2},
		{ID: "S3", Name: "retriable-create", Count: 150, Run: runS3},
		{ID: "S4", Name: "terminal-leftover", Count: 100, Run: runS4},
		{ID: "S5", Name: "restart-mid-create", Count: 150, Run: runS5},
		{ID: "S6", Name: "restart-mid-delete", Count: 100, Run: runS6},
		{ID: "S7", Name: "async-create", Count: 100, Run: runS7},
		{ID: "S8", Name: "delete-fail-retry", Count: 100, Run: runS8},
	}
}

func main() {
	repoRoot := flag.String("repo", ".", "CAPX checkout")
	binDir := flag.String("bin", "bin", "binaries directory")
	assets := flag.String("assets", os.Getenv("KUBEBUILDER_ASSETS"), "envtest binaries")
	workdir := flag.String("workdir", "", "working directory for logs and evidence")
	timeout := flag.Duration("timeout", 12*time.Hour, "overall campaign timeout")
	concurrent := flag.Int("max-concurrent-reconciles", 20, "CAPX reconciler concurrency")
	failFast := flag.Bool("fail-fast", false, "stop on first failed iteration")
	scale := flag.Float64("scale", 1.0, "scale scenario iteration counts (1.0 = full 1000)")
	only := flag.String("only", "", "run only this scenario ID (e.g. S1); empty runs all")
	flag.Parse()

	if err := run(*repoRoot, *binDir, *assets, *workdir, *timeout, *concurrent, *failFast, *scale, *only); err != nil {
		fmt.Fprintln(os.Stderr, "simcampaign:", err)
		os.Exit(1)
	}
}

func run(repoRoot, binDir, assets, workdir string, timeout time.Duration, concurrent int, failFast bool, scale float64, only string) error {
	if assets == "" {
		return fmt.Errorf("--assets (or KUBEBUILDER_ASSETS) must point at envtest binaries")
	}
	if workdir == "" {
		workdir = filepath.Join(os.TempDir(), fmt.Sprintf("simcampaign-%d", time.Now().Unix()))
	}
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return err
	}
	fmt.Println("workdir:", workdir)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	h := &harness{
		workdir: workdir, repoRoot: repoRoot, binDir: binDir,
		assets: assets, concurrent: concurrent,
	}
	if err := h.startEnvtest(); err != nil {
		return err
	}
	defer h.stopEnvtest()
	if err := h.prepareDirs(); err != nil {
		return err
	}
	if err := h.startAll(ctx); err != nil {
		h.stopAll()
		return err
	}
	defer h.stopAll()

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = clusterv1.AddToScheme(scheme)
	_ = infrav1.AddToScheme(scheme)
	k8s, err := client.New(h.restCfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	sim := rc.NewSimClient("https://" + simAddr)

	dist := defaultDistribution()
	if only != "" {
		filtered := make([]scenarioSpec, 0, 1)
		for _, s := range dist {
			if s.ID == only {
				filtered = append(filtered, s)
			}
		}
		if len(filtered) == 0 {
			return fmt.Errorf("unknown scenario %q", only)
		}
		dist = filtered
	}
	if scale != 1.0 {
		for i := range dist {
			n := int(float64(dist[i].Count)*scale + 0.5)
			if n < 1 {
				n = 1
			}
			dist[i].Count = n
		}
	}

	resultsPath := filepath.Join(workdir, "results.jsonl")
	summary := map[string]any{
		"startedAt": time.Now().UTC().Format(time.RFC3339),
		"workdir":   workdir,
		"scale":     scale,
		"scenarios": map[string]int{},
	}
	for _, s := range dist {
		summary["scenarios"].(map[string]int)[s.ID] = s.Count
	}

	total, passed, failed := 0, 0, 0
	byScenario := map[string]map[string]int{}
	iter := 0
	for _, s := range dist {
		byScenario[s.ID] = map[string]int{"planned": s.Count, "passed": 0, "failed": 0}
		for i := 0; i < s.Count; i++ {
			iter++
			total++
			cc := &campaignCtx{
				ctx: ctx, k8s: k8s, sim: sim, h: h,
				workdir: workdir, iter: iter, scenario: s.ID, failFast: failFast,
			}
			start := time.Now()
			fmt.Printf("[%d] %s/%s iter %d/%d ...\n", iter, s.ID, s.Name, i+1, s.Count)
			runErr := s.Run(cc)
			_ = cleanupIteration(ctx, k8s)
			_ = sim.ClearFaults()
			_ = sim.ResetTiming()

			res := iterResult{
				Iteration: iter, Scenario: s.ID,
				OK: runErr == nil, DurationMS: time.Since(start).Milliseconds(),
			}
			if runErr != nil {
				failed++
				byScenario[s.ID]["failed"]++
				res.Error = runErr.Error()
				fmt.Printf("  FAIL (%s): %v\n", time.Since(start).Round(time.Millisecond), runErr)
				if failFast {
					_ = rc.AppendJSONL(resultsPath, res)
					return fmt.Errorf("fail-fast at iteration %d: %w", iter, runErr)
				}
			} else {
				passed++
				byScenario[s.ID]["passed"]++
				fmt.Printf("  OK (%s)\n", time.Since(start).Round(time.Millisecond))
			}
			if err := rc.AppendJSONL(resultsPath, res); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("campaign timed out after %d iterations", iter)
			default:
			}
		}
	}

	summary["finishedAt"] = time.Now().UTC().Format(time.RFC3339)
	summary["total"] = total
	summary["passed"] = passed
	summary["failed"] = failed
	summary["byScenario"] = byScenario
	summary["zeroDuplicatesAndOrphans"] = failed == 0
	raw, _ := json.MarshalIndent(summary, "", "  ")
	if err := os.WriteFile(filepath.Join(workdir, "summary.json"), append(raw, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("\nCAMPAIGN SUMMARY: total=%d passed=%d failed=%d workdir=%s\n", total, passed, failed, workdir)
	if failed > 0 {
		return fmt.Errorf("%d iteration(s) failed; see %s", failed, workdir)
	}
	return nil
}
