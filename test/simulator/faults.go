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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"k8s.io/utils/ptr"
)

// HTTPFault injects one response for requests that match Method and path.
// Times is how many matches to inject; zero means every match.
// Status 0 with neither Drop nor DropAfter lets the real handler run, which
// is how a pure delay is expressed.
type HTTPFault struct {
	Name         string        `json:"name,omitempty"`
	Method       string        `json:"method,omitempty"`
	PathContains string        `json:"pathContains,omitempty"`
	PathExcludes string        `json:"pathExcludes,omitempty"`
	Status       int           `json:"status,omitempty"`
	ErrorGroup   string        `json:"errorGroup,omitempty"`
	Code         string        `json:"code,omitempty"`
	Message      string        `json:"message,omitempty"`
	Times        int           `json:"times,omitempty"`
	Delay        time.Duration `json:"delay,omitempty"`
	// Drop closes the connection before the handler runs.
	Drop bool `json:"drop,omitempty"`
	// DropAfter runs the handler (so the VM and request id are recorded) and
	// then closes the connection. The client sees a transport error and, on
	// retry with the same Ntnx-Request-Id, must get the original task.
	DropAfter bool `json:"dropAfter,omitempty"`
	// EmptyBody writes the status with no JSON envelope.
	EmptyBody bool `json:"emptyBody,omitempty"`
	// RawBody replaces the JSON envelope. Used for malformed responses.
	RawBody string `json:"rawBody,omitempty"`
}

// TaskFault fails the next matching async task.
// PublishVM runs the success mutation before failing the task, so the VM is
// visible to a later lookup. That is the adopt-after-failed-create path.
// Status "CANCELED" marks the task canceled; the default is FAILED.
type TaskFault struct {
	Name       string `json:"name,omitempty"`
	Operation  string `json:"operation,omitempty"`
	ErrorGroup string `json:"errorGroup,omitempty"`
	Code       string `json:"code,omitempty"`
	Message    string `json:"message,omitempty"`
	Times      int    `json:"times,omitempty"`
	PublishVM  bool   `json:"publishVM,omitempty"`
	Status     string `json:"status,omitempty"`
}

// FaultPlan is the script applied by PUT /-/faults. It replaces any previous
// plan. An empty plan, or DELETE /-/faults, restores normal responses.
type FaultPlan struct {
	Rules []HTTPFault `json:"rules,omitempty"`
	// TaskRules fail async tasks. Operation is kVmCreate, kVmPowerOn,
	// kVmDelete, kVmUpdate or kVmPowerOff. Empty matches every operation.
	TaskRules []TaskFault `json:"taskRules,omitempty"`
	// ExhaustSubnet makes that subnet's IP pool refuse new addresses.
	ExhaustSubnet string `json:"exhaustSubnet,omitempty"`
	// MaxVMs, when set, overrides Config.Limits.MaxVMs. Zero rejects every create.
	MaxVMs *int `json:"maxVMs,omitempty"`
	// PCVersion, when set, is reported by the domain manager until the plan is cleared.
	PCVersion string `json:"pcVersion,omitempty"`
}

func (f HTTPFault) matches(r *http.Request) bool {
	if f.Method != "" && !strings.EqualFold(f.Method, r.Method) {
		return false
	}
	if f.PathContains != "" && !strings.Contains(r.URL.Path, f.PathContains) {
		return false
	}
	if f.PathExcludes != "" && strings.Contains(r.URL.Path, f.PathExcludes) {
		return false
	}
	return true
}

func (f TaskFault) matches(operation string) bool {
	return f.Operation == "" || f.Operation == operation
}

// SetFaultPlan replaces the active fault plan and resets hit counters.
func (s *Simulator) SetFaultPlan(plan FaultPlan) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	s.faultMu.Lock()
	s.plan = plan
	s.httpHits = make([]int, len(plan.Rules))
	s.taskHits = make([]int, len(plan.TaskRules))
	s.faultMu.Unlock()
	s.clearCalls()
	s.applyPoolExhaustLocked(plan.ExhaustSubnet)
	s.setPCVersionLocked(plan.PCVersion)
}

// ClearFaultPlan removes injected faults and restores the seeded PC version.
func (s *Simulator) ClearFaultPlan() {
	s.SetFaultPlan(FaultPlan{})
}

func (s *Simulator) applyPoolExhaustLocked(name string) {
	for _, sn := range s.store.subnets {
		if sn.entity == nil || sn.entity.ExtId == nil {
			continue
		}
		pool := s.store.pools[*sn.entity.ExtId]
		if pool == nil {
			continue
		}
		pool.exhausted = name != "" && sn.entity.Name != nil && *sn.entity.Name == name
	}
}

func (s *Simulator) setPCVersionLocked(version string) {
	if s.store.domainManager == nil || s.store.domainManager.entity == nil {
		return
	}
	if version == "" {
		version = s.cfg.PCVersion
	}
	dm := s.store.domainManager.entity
	if dm.Config != nil && dm.Config.BuildInfo != nil {
		dm.Config.BuildInfo.Version = ptr.To(version)
	}
	s.store.domainManager.doc.store(dm)
}

func (s *Simulator) takeHTTPFault(r *http.Request) (HTTPFault, bool) {
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	for i := range s.plan.Rules {
		rule := s.plan.Rules[i]
		if !rule.matches(r) {
			continue
		}
		if rule.Times > 0 && s.httpHits[i] >= rule.Times {
			continue
		}
		s.httpHits[i]++
		return rule, true
	}
	return HTTPFault{}, false
}

func (s *Simulator) takeTaskFault(operation string) (TaskFault, bool) {
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	for i := range s.plan.TaskRules {
		rule := s.plan.TaskRules[i]
		if !rule.matches(operation) {
			continue
		}
		if rule.Times > 0 && s.taskHits[i] >= rule.Times {
			continue
		}
		s.taskHits[i]++
		return rule, true
	}
	return TaskFault{}, false
}

func (s *Simulator) vmLimit() int {
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	if s.plan.MaxVMs != nil {
		return *s.plan.MaxVMs
	}
	return s.cfg.Limits.MaxVMs
}

func (s *Simulator) serveHTTPFault(w http.ResponseWriter, r *http.Request, next http.Handler, rule HTTPFault) {
	name := rule.Name
	if name == "" {
		name = fmt.Sprintf("http-%d", rule.Status)
	}
	s.stats.faultInjected(name)
	if rule.Delay > 0 {
		select {
		case <-time.After(rule.Delay):
		case <-r.Context().Done():
			return
		}
	}
	if rule.DropAfter {
		next.ServeHTTP(httptest.NewRecorder(), r)
		hijackClose(w)
		return
	}
	if rule.Drop {
		hijackClose(w)
		return
	}
	if rule.Status == 0 {
		next.ServeHTTP(w, r)
		return
	}
	if rule.EmptyBody || rule.RawBody != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rule.Status)
		_, _ = w.Write([]byte(rule.RawBody))
		return
	}
	group := rule.ErrorGroup
	if group == "" {
		group = "INTERNAL_ERROR"
	}
	code := rule.Code
	if code == "" {
		code = fmt.Sprintf("SIM-%d", rule.Status)
	}
	message := rule.Message
	if message == "" {
		message = "injected fault " + name
	}
	writeAPIError(w, rule.Status, group, code, message)
}

func hijackClose(w http.ResponseWriter) {
	h, ok := w.(http.Hijacker)
	if !ok {
		writeAPIError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "SIM-503", "injected connection drop")
		return
	}
	conn, _, err := h.Hijack()
	if err != nil {
		return
	}
	_ = conn.Close()
}

func (s *Simulator) finishInjectedTask(rec *taskRecord, d time.Duration, complete completeFn, fault TaskFault) {
	name := fault.Name
	if name == "" {
		name = "task-" + ptrDeref(rec.task.Operation)
	}
	s.stats.faultInjected(name)
	time.AfterFunc(d, func() {
		s.store.mu.Lock()
		now := time.Now().UTC()
		if fault.PublishVM {
			_, _ = complete()
		}
		s.failTaskWith(rec, now, fault.ErrorGroup, fault.Code, fault.Message, fault.Status)
		rec.task.LastUpdatedTime = rec.task.CompletedTime
		rec.doc.store(rec.task)
		s.markCreateFailed(*rec.task.ExtId, ptrDeref(rec.task.LegacyErrorMessage))
		op := ptrDeref(rec.task.Operation)
		s.store.mu.Unlock()
		s.stats.taskCompleted(op, true)
	})
}

func ptrDeref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
