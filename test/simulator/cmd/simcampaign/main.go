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
	"errors"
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
	ID    string
	Name  string
	Count int
	Run   func(*campaignCtx) error
}

type campaignConfig struct {
	repoRoot    string
	binDir      string
	assets      string
	workdir     string
	timeout     time.Duration
	iterTimeout time.Duration
	concurrent  int
	failFast    bool
	scale       float64
	only        string
}

type campaignTotals struct {
	total              int
	passed             int
	failed             int
	resourceViolations int
	byScenario         map[string]map[string]int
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
	cfg := campaignConfig{}
	flag.StringVar(&cfg.repoRoot, "repo", ".", "CAPX checkout")
	flag.StringVar(&cfg.binDir, "bin", "bin", "binaries directory")
	flag.StringVar(&cfg.assets, "assets", os.Getenv("KUBEBUILDER_ASSETS"), "envtest binaries")
	flag.StringVar(&cfg.workdir, "workdir", "", "working directory for logs and evidence")
	flag.DurationVar(&cfg.timeout, "timeout", 12*time.Hour, "overall campaign timeout")
	flag.DurationVar(&cfg.iterTimeout, "iter-timeout", 5*time.Minute, "per-iteration timeout")
	flag.IntVar(&cfg.concurrent, "max-concurrent-reconciles", 20, "CAPX reconciler concurrency")
	flag.BoolVar(&cfg.failFast, "fail-fast", false, "stop on first failed iteration")
	flag.Float64Var(&cfg.scale, "scale", 1.0, "scale scenario iteration counts (1.0 = full 1000)")
	flag.StringVar(&cfg.only, "only", "", "run only this scenario ID (e.g. S1); empty runs all")
	flag.Parse()

	if err := run(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "simcampaign:", err)
		os.Exit(1)
	}
}

func run(cfg campaignConfig) error {
	if cfg.assets == "" {
		return fmt.Errorf("--assets (or KUBEBUILDER_ASSETS) must point at envtest binaries")
	}
	workdir, err := ensureWorkdir(cfg.workdir)
	if err != nil {
		return err
	}
	fmt.Println("workdir:", workdir)

	ctx, cancel := context.WithTimeout(context.Background(), cfg.timeout)
	defer cancel()

	h, k8s, sim, err := startStack(ctx, cfg, workdir)
	if err != nil {
		return err
	}
	defer h.stopEnvtest()
	defer h.stopAll()

	dist, err := selectScenarios(cfg.only, cfg.scale)
	if err != nil {
		return err
	}
	totals, err := runCampaign(ctx, cfg, workdir, h, k8s, sim, dist)
	if err != nil {
		return err
	}
	return writeSummary(workdir, cfg.scale, dist, totals)
}

func ensureWorkdir(workdir string) (string, error) {
	if workdir == "" {
		workdir = filepath.Join(os.TempDir(), fmt.Sprintf("simcampaign-%d", time.Now().Unix()))
	}
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return "", err
	}
	return workdir, nil
}

func startStack(ctx context.Context, cfg campaignConfig, workdir string) (*harness, client.Client, *rc.SimClient, error) {
	h := &harness{
		workdir: workdir, repoRoot: cfg.repoRoot, binDir: cfg.binDir,
		assets: cfg.assets, concurrent: cfg.concurrent,
	}
	if err := h.startEnvtest(); err != nil {
		return nil, nil, nil, err
	}
	if err := h.prepareDirs(); err != nil {
		h.stopEnvtest()
		return nil, nil, nil, err
	}
	if err := h.startAll(ctx); err != nil {
		h.stopAll()
		h.stopEnvtest()
		return nil, nil, nil, err
	}

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = clusterv1.AddToScheme(scheme)
	_ = infrav1.AddToScheme(scheme)
	k8s, err := client.New(h.restCfg, client.Options{Scheme: scheme})
	if err != nil {
		h.stopAll()
		h.stopEnvtest()
		return nil, nil, nil, err
	}
	sim, err := rc.NewSimClientWithCA("https://"+h.simAddr, filepath.Join(workdir, "sim-ca.pem"))
	if err != nil {
		h.stopAll()
		h.stopEnvtest()
		return nil, nil, nil, err
	}
	return h, k8s, sim, nil
}

func selectScenarios(only string, scale float64) ([]scenarioSpec, error) {
	dist := defaultDistribution()
	if only != "" {
		filtered := make([]scenarioSpec, 0, 1)
		for _, s := range dist {
			if s.ID == only {
				filtered = append(filtered, s)
			}
		}
		if len(filtered) == 0 {
			return nil, fmt.Errorf("unknown scenario %q", only)
		}
		dist = filtered
	}
	if scale == 1.0 {
		return dist, nil
	}
	for i := range dist {
		n := int(float64(dist[i].Count)*scale + 0.5)
		if n < 1 {
			n = 1
		}
		dist[i].Count = n
	}
	return dist, nil
}

func runCampaign(ctx context.Context, cfg campaignConfig, workdir string, h *harness, k8s client.Client, sim *rc.SimClient, dist []scenarioSpec) (campaignTotals, error) {
	resultsPath := filepath.Join(workdir, "results.jsonl")
	totals := campaignTotals{byScenario: map[string]map[string]int{}}
	iter := 0
	for _, s := range dist {
		totals.byScenario[s.ID] = map[string]int{"planned": s.Count, "passed": 0, "failed": 0}
		for i := 0; i < s.Count; i++ {
			iter++
			totals.total++
			res, err := runOneIteration(ctx, cfg, workdir, h, k8s, sim, s, i, iter)
			if err := rc.AppendJSONL(resultsPath, res); err != nil {
				return totals, err
			}
			if res.OK {
				totals.passed++
				totals.byScenario[s.ID]["passed"]++
			} else {
				totals.failed++
				totals.byScenario[s.ID]["failed"]++
				if len(res.Violations) > 0 {
					totals.resourceViolations++
				}
				if cfg.failFast {
					return totals, fmt.Errorf("fail-fast at iteration %d: %s", iter, res.Error)
				}
			}
			if err != nil {
				return totals, err
			}
			select {
			case <-ctx.Done():
				return totals, fmt.Errorf("campaign timed out after %d iterations", iter)
			default:
			}
		}
	}
	return totals, nil
}

func runOneIteration(ctx context.Context, cfg campaignConfig, workdir string, h *harness, k8s client.Client, sim *rc.SimClient, s scenarioSpec, scenarioIdx, iter int) (iterResult, error) {
	iterCtx, iterCancel := context.WithTimeout(ctx, cfg.iterTimeout)
	defer iterCancel()

	cc := &campaignCtx{
		ctx: iterCtx, k8s: k8s, sim: sim, h: h,
		workdir: workdir, iter: iter, scenario: s.ID,
	}
	start := time.Now()
	fmt.Printf("[%d] %s/%s iter %d/%d ...\n", iter, s.ID, s.Name, scenarioIdx+1, s.Count)

	runErr := s.Run(cc)
	cleanupErr := cleanupAfterIteration(iterCtx, k8s, sim)
	if runErr == nil && cleanupErr != nil {
		runErr = fmt.Errorf("cleanup: %w", cleanupErr)
	}

	res := iterResult{
		Iteration: iter, Scenario: s.ID,
		OK: runErr == nil, DurationMS: time.Since(start).Milliseconds(),
	}
	if runErr != nil {
		res.Error = runErr.Error()
		var ce *checkError
		if errors.As(runErr, &ce) {
			res.Evidence = ce.Evidence
			res.Violations = ce.Result.Violations
		}
		fmt.Printf("  FAIL (%s): %v\n", time.Since(start).Round(time.Millisecond), runErr)
		return res, nil
	}
	fmt.Printf("  OK (%s)\n", time.Since(start).Round(time.Millisecond))
	return res, nil
}

func cleanupAfterIteration(ctx context.Context, k8s client.Client, sim *rc.SimClient) error {
	cleanupErr := cleanupIteration(ctx, k8s)
	_ = sim.ClearFaults()
	_ = sim.ResetTiming()
	vms, lerr := sim.ListVMs()
	if lerr == nil && len(vms) > 0 {
		_ = sim.ResetVMs()
		if cleanupErr == nil {
			cleanupErr = fmt.Errorf("%d leftover Prism VM(s) after cleanup", len(vms))
		}
	}
	return cleanupErr
}

func writeSummary(workdir string, scale float64, dist []scenarioSpec, totals campaignTotals) error {
	scenarios := map[string]int{}
	for _, s := range dist {
		scenarios[s.ID] = s.Count
	}
	summary := map[string]any{
		"finishedAt":                  time.Now().UTC().Format(time.RFC3339),
		"workdir":                     workdir,
		"scale":                       scale,
		"scenarios":                   scenarios,
		"total":                       totals.total,
		"passed":                      totals.passed,
		"failed":                      totals.failed,
		"byScenario":                  totals.byScenario,
		"resourceViolationIterations": totals.resourceViolations,
		"zeroDuplicatesAndOrphans":    totals.resourceViolations == 0,
	}
	raw, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(workdir, "summary.json"), append(raw, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("\nCAMPAIGN SUMMARY: total=%d passed=%d failed=%d resourceViolations=%d workdir=%s\n",
		totals.total, totals.passed, totals.failed, totals.resourceViolations, workdir)
	if totals.failed > 0 {
		return fmt.Errorf("%d iteration(s) failed; see %s", totals.failed, workdir)
	}
	return nil
}
