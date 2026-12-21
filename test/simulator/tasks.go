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

package simulator

import (
	"time"

	"github.com/google/uuid"
	prismconfig "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/config"
	prismerror "github.com/nutanix/ntnx-api-golang-clients/prism-go-client/v4/models/prism/v4/error"
	"k8s.io/utils/ptr"
)

// Entity relationship strings used in task entitiesAffected, as Prism
// Central reports them.
const (
	relVM    = "vmm:ahv:config:vm"
	relImage = "vmm:content:image"
)

// Task operation names, as Prism Central reports them.
const (
	opVMCreate   = "kVmCreate"
	opVMPowerOn  = "kVmPowerOn"
	opVMPowerOff = "kVmPowerOff"
	opVMDelete   = "kVmDelete"
	opVMUpdate   = "kVmUpdate"
)

// taskRetention bounds how long completed tasks stay listable.
const taskRetention = 30 * time.Minute

type entityRef struct {
	extID string
	name  string
	rel   string
}

// newTask registers a RUNNING task. The store lock must be held.
func (s *Simulator) newTask(operation string, refs ...entityRef) *taskRecord {
	now := time.Now().UTC()
	task := prismconfig.NewTask()
	task.ExtId = ptr.To(taskExtID())
	task.Operation = ptr.To(operation)
	task.OperationDescription = ptr.To(operation)
	task.Status = ptr.To(prismconfig.TASKSTATUS_RUNNING)
	task.CreatedTime = ptr.To(now)
	task.StartedTime = ptr.To(now)
	task.LastUpdatedTime = ptr.To(now)
	task.ProgressPercentage = ptr.To(0)
	task.IsCancelable = ptr.To(false)
	task.IsBackgroundTask = ptr.To(false)
	task.NumberOfSubtasks = ptr.To(0)
	task.NumberOfEntitiesAffected = ptr.To(len(refs))
	for _, ref := range refs {
		er := prismconfig.NewEntityReference()
		er.ExtId = ptr.To(ref.extID)
		er.Rel = ptr.To(ref.rel)
		if ref.name != "" {
			er.Name = ptr.To(ref.name)
		}
		task.EntitiesAffected = append(task.EntitiesAffected, *er)
	}
	rec := &taskRecord{task: task}
	rec.doc.store(task)
	s.store.tasks[*task.ExtId] = rec
	s.pruneTasks(now)
	return rec
}

// taskExtID produces a Prism-style task identifier. Real task ids are
// "ZXJnb24=:<uuid>"; the SDK treats them as opaque strings.
func taskExtID() string { return "ZXJnb24=:" + uuid.NewString() }

func (s *Simulator) pruneTasks(now time.Time) {
	for id, rec := range s.store.tasks {
		if rec.task.CompletedTime != nil && now.Sub(*rec.task.CompletedTime) > taskRetention {
			delete(s.store.tasks, id)
		}
	}
}

// completeFn mutates the store when a task succeeds. It runs with the store
// lock held. A non-empty failMsg fails the task instead of marking it
// succeeded. The returned callback runs after the lock is released.
type completeFn func() (after func(), failMsg string)

type taskFailDecision struct {
	fail     bool
	leftover bool
	code     string
	message  string
}

// decideTaskFailure chooses whether this task should be injected as FAILED.
// FailNext* one-shots take precedence over TaskFailureEvery.
func (s *Simulator) decideTaskFailure(operation string) taskFailDecision {
	s.faultsMu.Lock()
	defer s.faultsMu.Unlock()
	f := &s.cfg.Faults
	code := f.TaskFailureCode
	if code == "" {
		code = "SIM-50000"
	}
	message := f.TaskFailureMessage
	if message == "" {
		message = "injected task failure"
	}
	switch operation {
	case opVMCreate:
		if f.FailNextCreates > 0 {
			f.FailNextCreates--
			return taskFailDecision{fail: true, leftover: f.LeftoverOnCreateFail, code: code, message: message}
		}
	case opVMDelete:
		if f.FailNextDeletes > 0 {
			f.FailNextDeletes--
			return taskFailDecision{fail: true, code: code, message: message}
		}
	case opVMPowerOn:
		if f.FailNextPowerOns > 0 {
			f.FailNextPowerOns--
			return taskFailDecision{fail: true, code: code, message: message}
		}
	}
	if f.TaskFailureEvery > 0 && s.taskSeq.Add(1)%uint64(f.TaskFailureEvery) == 0 {
		leftover := operation == opVMCreate && f.LeftoverOnCreateFail
		return taskFailDecision{fail: true, leftover: leftover, code: code, message: message}
	}
	return taskFailDecision{}
}

// scheduleTask completes rec after d, either by running complete or, when
// fault injection selects this task, by failing it.
func (s *Simulator) scheduleTask(rec *taskRecord, d time.Duration, complete completeFn) {
	op := ""
	if rec.task.Operation != nil {
		op = *rec.task.Operation
	}
	decision := s.decideTaskFailure(op)
	time.AfterFunc(d, func() {
		var after func()
		failed := decision.fail
		message := decision.message
		code := decision.code
		s.store.mu.Lock()
		now := time.Now().UTC()
		if decision.fail {
			if decision.leftover {
				// Materialize the entity (e.g. create VM) then mark the task failed
				// so CAPX can adopt the leftover by name/UUID.
				after, _ = complete()
				s.failTask(rec, now, message, code)
			} else {
				s.failTask(rec, now, message, code)
			}
		} else {
			var msg string
			after, msg = complete()
			if msg != "" {
				failed = true
				message = msg
				code = "SIM-50000"
				s.failTask(rec, now, msg, code)
			} else {
				rec.task.Status = ptr.To(prismconfig.TASKSTATUS_SUCCEEDED)
				rec.task.ProgressPercentage = ptr.To(100)
			}
		}
		rec.task.CompletedTime = ptr.To(now)
		rec.task.LastUpdatedTime = ptr.To(now)
		rec.doc.store(rec.task)
		if failed {
			s.markCreateFailed(*rec.task.ExtId, message)
		}
		s.store.mu.Unlock()
		s.stats.taskCompleted(op, failed)
		if decision.fail {
			s.stats.faultInjected("task_failure_" + op)
		}
		if after != nil && (!failed || decision.leftover) {
			after()
		}
	})
}

func (s *Simulator) rememberCreate(requestID string, attempt *createAttempt) {
	if requestID == "" {
		return
	}
	s.store.creates[requestID] = attempt
	s.store.createByTask[attempt.taskExtID] = requestID
}

func (s *Simulator) markCreateFailed(taskExtID, message string) {
	requestID, ok := s.store.createByTask[taskExtID]
	if !ok {
		return
	}
	attempt := s.store.creates[requestID]
	attempt.failed = true
	attempt.message = message
}

// ensureCreateTask puts attempt's task back if retention pruned it, so a
// replayed Ntnx-Request-Id can still be polled by Operation.Wait.
func (s *Simulator) ensureCreateTask(attempt *createAttempt) {
	if _, ok := s.store.tasks[attempt.taskExtID]; ok {
		return
	}
	task := prismconfig.NewTask()
	task.ExtId = ptr.To(attempt.taskExtID)
	task.Operation = ptr.To(opVMCreate)
	task.OperationDescription = ptr.To(opVMCreate)
	now := time.Now().UTC()
	task.CreatedTime = ptr.To(now)
	task.StartedTime = ptr.To(now)
	task.LastUpdatedTime = ptr.To(now)
	task.CompletedTime = ptr.To(now)
	task.IsCancelable = ptr.To(false)
	task.IsBackgroundTask = ptr.To(false)
	task.NumberOfSubtasks = ptr.To(0)
	task.NumberOfEntitiesAffected = ptr.To(1)
	ref := prismconfig.NewEntityReference()
	ref.ExtId = ptr.To(attempt.vmExtID)
	ref.Rel = ptr.To(relVM)
	task.EntitiesAffected = []prismconfig.EntityReference{*ref}
	rec := &taskRecord{task: task}
	if attempt.failed || s.store.vms[attempt.vmExtID] == nil {
		msg := attempt.message
		if msg == "" {
			msg = "vm create failed"
		}
		s.failTask(rec, now, msg, "SIM-50000")
	} else {
		task.Status = ptr.To(prismconfig.TASKSTATUS_SUCCEEDED)
		task.ProgressPercentage = ptr.To(100)
	}
	rec.doc.store(task)
	s.store.tasks[attempt.taskExtID] = rec
}

func (s *Simulator) failTask(rec *taskRecord, now time.Time, message, code string) {
	rec.task.Status = ptr.To(prismconfig.TASKSTATUS_FAILED)
	msg := prismerror.NewAppMessage()
	msg.Message = ptr.To(message)
	msg.ErrorGroup = ptr.To("INTERNAL_ERROR")
	if code == "" {
		code = "SIM-50000"
	}
	msg.Code = ptr.To(code)
	rec.task.ErrorMessages = []prismerror.AppMessage{*msg}
	rec.task.LegacyErrorMessage = ptr.To(message)
	rec.task.CompletedTime = ptr.To(now)
}
