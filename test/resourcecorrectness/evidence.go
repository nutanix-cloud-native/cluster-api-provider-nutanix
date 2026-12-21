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

package resourcecorrectness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
)

// EvidenceInput is everything needed to dump a failed checkpoint.
type EvidenceInput struct {
	Workdir    string
	Iteration  int
	Scenario   string
	Checkpoint string
	Result     Result
	Bindings   []Binding
	VMs        []VMInfo
	Sim        *SimClient
	K8s        client.Client
	Namespace  string
	ExtraNotes map[string]any
}

// DumpEvidence writes a self-contained evidence directory and returns its path.
func DumpEvidence(ctx context.Context, in EvidenceInput) (string, error) {
	dir := filepath.Join(in.Workdir, "evidence",
		fmt.Sprintf("iter-%04d-%s-%s-%d", in.Iteration, in.Scenario, in.Checkpoint, time.Now().Unix()))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}

	record := map[string]any{
		"iteration":  in.Iteration,
		"scenario":   in.Scenario,
		"checkpoint": in.Checkpoint,
		"time":       time.Now().UTC().Format(time.RFC3339),
		"violations": in.Result.Violations,
		"bindings":   in.Bindings,
		"vms":        in.VMs,
		"notes":      in.ExtraNotes,
	}
	if err := writeJSON(filepath.Join(dir, "failure.json"), record); err != nil {
		return dir, err
	}
	if err := writeJSON(filepath.Join(dir, "vms.json"), in.VMs); err != nil {
		return dir, err
	}
	if in.Sim != nil {
		if stats, err := in.Sim.StatsJSON(); err == nil {
			_ = os.WriteFile(filepath.Join(dir, "stats.json"), stats, 0o644)
		}
	}
	if in.K8s != nil && in.Namespace != "" {
		list := &infrav1.NutanixMachineList{}
		if err := in.K8s.List(ctx, list, client.InNamespace(in.Namespace)); err == nil {
			raw, err := yaml.Marshal(list)
			if err == nil {
				_ = os.WriteFile(filepath.Join(dir, "nutanixmachines.yaml"), raw, 0o644)
			}
		}
	}
	return dir, nil
}

// AppendJSONL appends one JSON object as a line to path.
func AppendJSONL(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	enc := json.NewEncoder(f)
	return enc.Encode(v)
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}
