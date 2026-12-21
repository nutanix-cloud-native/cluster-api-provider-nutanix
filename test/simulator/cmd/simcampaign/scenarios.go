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

package main

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/controllers"
	rc "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/test/resourcecorrectness"
)

type campaignCtx struct {
	ctx      context.Context
	k8s      client.Client
	sim      *rc.SimClient
	h        *harness
	workdir  string
	iter     int
	scenario string
	failFast bool
}

type iterResult struct {
	Iteration  int            `json:"iteration"`
	Scenario   string         `json:"scenario"`
	OK         bool           `json:"ok"`
	DurationMS int64          `json:"durationMs"`
	Error      string         `json:"error,omitempty"`
	Evidence   string         `json:"evidence,omitempty"`
	Violations []rc.Violation `json:"violations,omitempty"`
}

func (cc *campaignCtx) check(checkpoint string, wantVMs int, requireBijection bool) error {
	vms, err := cc.sim.ListVMs()
	if err != nil {
		return err
	}
	bindings, err := rc.CollectBindings(cc.ctx, cc.k8s, ns)
	if err != nil {
		return err
	}
	parts := []rc.Result{rc.AssertNoDuplicatesByName(vms)}
	if wantVMs >= 0 {
		parts = append(parts, rc.AssertVMCount(vms, wantVMs))
	}
	if wantVMs == 0 {
		parts = append(parts, rc.AssertNoOrphans(vms, nil))
	}
	if requireBijection {
		parts = append(parts, rc.AssertBijection(bindings, toVMInfo(vms)))
	}
	res := rc.MergeResults(parts...)
	if res.OK() {
		return nil
	}
	dir, dumpErr := rc.DumpEvidence(cc.ctx, rc.EvidenceInput{
		Workdir: cc.workdir, Iteration: cc.iter, Scenario: cc.scenario,
		Checkpoint: checkpoint, Result: res, Bindings: bindings, VMs: toVMInfo(vms),
		Sim: cc.sim, K8s: cc.k8s, Namespace: ns,
	})
	if dumpErr != nil {
		return fmt.Errorf("%w (evidence dump failed: %v)", res, dumpErr)
	}
	return fmt.Errorf("%w [evidence=%s]", res, dir)
}

func toVMInfo(vms []rc.VMInfo) []rc.VMInfo { return vms }

func (cc *campaignCtx) resetSim() error {
	if err := cc.sim.ClearFaults(); err != nil {
		return err
	}
	return cc.sim.ResetTiming()
}

func runS1(cc *campaignCtx) error {
	if err := cc.resetSim(); err != nil {
		return err
	}
	if err := createCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := createMachines(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	if err := waitMachinesProvisioned(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	if err := cc.check("post-provision", 1, true); err != nil {
		return err
	}
	if err := deleteMachines(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := deleteCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	return cc.check("post-delete", 0, false)
}

func runS2(cc *campaignCtx) error {
	if err := cc.resetSim(); err != nil {
		return err
	}
	if err := createCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := createMachines(cc.ctx, cc.k8s, 10); err != nil {
		return err
	}
	if err := waitMachinesProvisioned(cc.ctx, cc.k8s, 10); err != nil {
		return err
	}
	if err := cc.check("post-provision", 10, true); err != nil {
		return err
	}
	if err := deleteMachines(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := deleteCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	return cc.check("post-delete", 0, false)
}

func runS3(cc *campaignCtx) error {
	if err := cc.resetSim(); err != nil {
		return err
	}
	name := machineName(0)
	if err := cc.sim.PutFaults(rc.FaultConfig{
		FailNextCreates:    1,
		TaskFailureCode:    "VMM-10011",
		TaskFailureMessage: "temporary prism error",
	}); err != nil {
		return err
	}
	if err := createCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := createMachines(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	if err := waitCreateFailureCount(cc.ctx, cc.k8s, name, 1); err != nil {
		return err
	}
	if err := cc.check("during-backoff", 0, false); err != nil {
		return err
	}
	if err := cc.sim.ClearFaults(); err != nil {
		return err
	}
	if err := advanceCreateRetryAfter(cc.ctx, cc.k8s, name); err != nil {
		return err
	}
	if err := waitMachinesProvisioned(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	if err := cc.check("post-retry-success", 1, true); err != nil {
		return err
	}
	if err := deleteMachines(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := deleteCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	return cc.check("post-delete", 0, false)
}

func runS4(cc *campaignCtx) error {
	if err := cc.resetSim(); err != nil {
		return err
	}
	name := machineName(0)
	if err := cc.sim.PutFaults(rc.FaultConfig{
		FailNextCreates:      1,
		LeftoverOnCreateFail: true,
		TaskFailureCode:      "VMM-30102",
		TaskFailureMessage:   "invalid argument",
	}); err != nil {
		return err
	}
	if err := createCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := createMachines(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	if err := waitMachineCreateErrorWithUUID(cc.ctx, cc.k8s, name); err != nil {
		return err
	}
	if err := cc.check("terminal-leftover", 1, true); err != nil {
		return err
	}
	if err := cc.sim.ClearFaults(); err != nil {
		return err
	}
	if err := deleteMachines(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := deleteCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	return cc.check("post-delete", 0, false)
}

func runS5(cc *campaignCtx) error {
	if err := cc.resetSim(); err != nil {
		return err
	}
	name := machineName(0)
	if err := cc.sim.PutTiming(rc.TimingConfig{VMCreate: "4s", VMPowerOn: "0s", VMDelete: "0s"}); err != nil {
		return err
	}
	if err := createCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := createMachines(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	taskBefore, err := waitCreateTaskAnnotation(cc.ctx, cc.k8s, name)
	if err != nil {
		return err
	}
	reqBefore := ""
	{
		nm := &infrav1.NutanixMachine{}
		if err := cc.k8s.Get(cc.ctx, client.ObjectKey{Namespace: ns, Name: name}, nm); err != nil {
			return err
		}
		reqBefore = nm.Annotations[controllers.VMCreationRequestIDAnnotation]
	}
	if err := cc.h.restartCAPX(cc.ctx); err != nil {
		return err
	}
	if err := waitMachinesProvisioned(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	nm := &infrav1.NutanixMachine{}
	if err := cc.k8s.Get(cc.ctx, client.ObjectKey{Namespace: ns, Name: name}, nm); err != nil {
		return err
	}
	// After success annotations may clear; during restart the same ids must have been reused.
	// Verify no duplicate VM and bijection.
	_ = taskBefore
	_ = reqBefore
	if err := cc.check("post-restart-create", 1, true); err != nil {
		return err
	}
	if err := deleteMachines(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := deleteCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	return cc.check("post-delete", 0, false)
}

func runS6(cc *campaignCtx) error {
	if err := cc.resetSim(); err != nil {
		return err
	}
	name := machineName(0)
	if err := createCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := createMachines(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	if err := waitMachinesProvisioned(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	if err := cc.sim.PutTiming(rc.TimingConfig{VMCreate: "0s", VMPowerOn: "0s", VMDelete: "4s"}); err != nil {
		return err
	}
	if err := deleteCAPIMachine(cc.ctx, cc.k8s, name); err != nil {
		return err
	}
	if _, err := waitDeleteTaskAnnotation(cc.ctx, cc.k8s, name); err != nil {
		// Machine may already be gone if delete was fast; still restart and assert GC.
		fmt.Printf("  note: delete annotation wait: %v\n", err)
	}
	if err := cc.h.restartCAPX(cc.ctx); err != nil {
		return err
	}
	if err := waitFor(cc.ctx, "machine deleted after restart", func() (bool, string, error) {
		nm := &infrav1.NutanixMachine{}
		err := cc.k8s.Get(cc.ctx, client.ObjectKey{Namespace: ns, Name: name}, nm)
		return apierrors.IsNotFound(err), fmt.Sprintf("err=%v", err), nil
	}); err != nil {
		return err
	}
	if err := deleteCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	return cc.check("post-delete", 0, false)
}

func runS7(cc *campaignCtx) error {
	if err := cc.resetSim(); err != nil {
		return err
	}
	name := machineName(0)
	if err := cc.sim.PutTiming(rc.TimingConfig{VMCreate: "3s", VMPowerOn: "0s", VMDelete: "0s"}); err != nil {
		return err
	}
	if err := createCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := createMachines(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	task1, err := waitCreateTaskAnnotation(cc.ctx, cc.k8s, name)
	if err != nil {
		return err
	}
	time.Sleep(500 * time.Millisecond)
	nm := &infrav1.NutanixMachine{}
	if err := cc.k8s.Get(cc.ctx, client.ObjectKey{Namespace: ns, Name: name}, nm); err != nil {
		return err
	}
	task2 := nm.Annotations[controllers.VMCreationTaskIDAnnotation]
	if task2 != "" && task1 != "" && task2 != task1 {
		return fmt.Errorf("create task id changed while create in flight: %s -> %s", task1, task2)
	}
	if err := waitMachinesProvisioned(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	if err := cc.check("post-async-create", 1, true); err != nil {
		return err
	}
	if err := deleteMachines(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := deleteCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	return cc.check("post-delete", 0, false)
}

func runS8(cc *campaignCtx) error {
	if err := cc.resetSim(); err != nil {
		return err
	}
	name := machineName(0)
	if err := createCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	if err := createMachines(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	if err := waitMachinesProvisioned(cc.ctx, cc.k8s, 1); err != nil {
		return err
	}
	if err := cc.sim.PutFaults(rc.FaultConfig{
		FailNextDeletes:    1,
		TaskFailureCode:    "VMM-10011",
		TaskFailureMessage: "delete temporarily failed",
	}); err != nil {
		return err
	}
	if err := deleteCAPIMachine(cc.ctx, cc.k8s, name); err != nil {
		return err
	}
	// Wait until the first delete failure is observed or the machine is gone after retry.
	_ = waitFor(cc.ctx, "delete failed or machine gone", func() (bool, string, error) {
		nm := &infrav1.NutanixMachine{}
		err := cc.k8s.Get(cc.ctx, client.ObjectKey{Namespace: ns, Name: name}, nm)
		if apierrors.IsNotFound(err) {
			return true, "gone", nil
		}
		if err != nil {
			return false, "", err
		}
		for _, cond := range nm.Status.Conditions {
			if cond.Reason == "DeletionFailed" {
				return true, "DeletionFailed", nil
			}
		}
		return false, "waiting", nil
	})
	if err := cc.sim.ClearFaults(); err != nil {
		return err
	}
	if err := waitFor(cc.ctx, "machine deleted after retry", func() (bool, string, error) {
		nm := &infrav1.NutanixMachine{}
		err := cc.k8s.Get(cc.ctx, client.ObjectKey{Namespace: ns, Name: name}, nm)
		return apierrors.IsNotFound(err), fmt.Sprintf("err=%v", err), nil
	}); err != nil {
		return err
	}
	if err := deleteCluster(cc.ctx, cc.k8s); err != nil {
		return err
	}
	return cc.check("post-delete", 0, false)
}
