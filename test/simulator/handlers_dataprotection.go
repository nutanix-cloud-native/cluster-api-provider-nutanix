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
	"net/http"

	"github.com/google/uuid"
)

// Protection policies and recovery plans are created by the virtual HA
// controller, not by a plain NutanixMachine. The routes exist so fault
// injection and the leak/duplicate rounds can drive the same Prism APIs
// CAPX calls: v4 protection policies, v4 recovery plans, and the v3
// recovery plan API the controller still uses.

func (s *Simulator) registerDataPolicyRoutes() {
	m := s.mux
	m.HandleFunc("GET /api/datapolicies/{version}/config/protection-policies", s.handleListProtectionPolicies)
	m.HandleFunc("POST /api/datapolicies/{version}/config/protection-policies", s.handleCreateProtectionPolicy)
	m.HandleFunc("GET /api/datapolicies/{version}/config/protection-policies/{extId}", s.handleGetProtectionPolicy)
	m.HandleFunc("DELETE /api/datapolicies/{version}/config/protection-policies/{extId}", s.handleDeleteProtectionPolicy)
	m.HandleFunc("GET /api/datapolicies/{version}/config/recovery-plans", s.handleListRecoveryPlans)
	m.HandleFunc("POST /api/datapolicies/{version}/config/recovery-plans", s.handleCreateRecoveryPlan)
	m.HandleFunc("GET /api/datapolicies/{version}/config/recovery-plans/{extId}", s.handleGetRecoveryPlan)
	m.HandleFunc("DELETE /api/datapolicies/{version}/config/recovery-plans/{extId}", s.handleDeleteRecoveryPlan)
}

func (s *Simulator) registerV3RecoveryRoutes() {
	m := s.mux
	m.HandleFunc("POST /api/nutanix/v3/recovery_plans/list", s.handleV3ListRecoveryPlans)
	m.HandleFunc("POST /api/nutanix/v3/recovery_plans", s.handleV3CreateRecoveryPlan)
	m.HandleFunc("GET /api/nutanix/v3/recovery_plans/{uuid}", s.handleV3GetRecoveryPlan)
	m.HandleFunc("DELETE /api/nutanix/v3/recovery_plans/{uuid}", s.handleV3DeleteRecoveryPlan)
}

type namedBody struct {
	Name string `json:"name"`
	Spec struct {
		Name string `json:"name"`
	} `json:"spec"`
}

func (b namedBody) objectName() string {
	if b.Name != "" {
		return b.Name
	}
	return b.Spec.Name
}

func (s *Simulator) handleListProtectionPolicies(w http.ResponseWriter, _ *http.Request) {
	s.writeNamedList(w, s.copyNamed(s.store.protectionPolicies))
}

func (s *Simulator) handleCreateProtectionPolicy(w http.ResponseWriter, r *http.Request) {
	s.createNamed(w, r, "protection-policy", s.store.protectionPolicies, http.StatusCreated)
}

func (s *Simulator) handleGetProtectionPolicy(w http.ResponseWriter, r *http.Request) {
	s.writeNamed(w, "protection policy", s.lookupNamed(s.store.protectionPolicies, r.PathValue("extId")))
}

func (s *Simulator) handleDeleteProtectionPolicy(w http.ResponseWriter, r *http.Request) {
	s.deleteNamed(w, s.store.protectionPolicies, r.PathValue("extId"), "protection policy")
}

func (s *Simulator) handleListRecoveryPlans(w http.ResponseWriter, _ *http.Request) {
	s.writeNamedList(w, s.copyNamed(s.store.recoveryPlans))
}

func (s *Simulator) handleCreateRecoveryPlan(w http.ResponseWriter, r *http.Request) {
	s.createNamed(w, r, "recovery-plan", s.store.recoveryPlans, http.StatusCreated)
}

func (s *Simulator) handleGetRecoveryPlan(w http.ResponseWriter, r *http.Request) {
	s.writeNamed(w, "recovery plan", s.lookupNamed(s.store.recoveryPlans, r.PathValue("extId")))
}

func (s *Simulator) handleDeleteRecoveryPlan(w http.ResponseWriter, r *http.Request) {
	s.deleteNamed(w, s.store.recoveryPlans, r.PathValue("extId"), "recovery plan")
}

func (s *Simulator) handleV3ListRecoveryPlans(w http.ResponseWriter, _ *http.Request) {
	s.store.mu.RLock()
	entities := make([]map[string]any, 0, len(s.store.recoveryPlans))
	for _, obj := range s.store.recoveryPlans {
		entities = append(entities, v3RecoveryPlan(obj.ExtID, obj.Name))
	}
	s.store.mu.RUnlock()
	writeJSON(w, http.StatusOK, "", map[string]any{
		"api_version": "3.1",
		"entities":    entities,
		"metadata":    map[string]any{"total_matches": len(entities), "kind": "recovery_plan"},
	})
}

func (s *Simulator) handleV3CreateRecoveryPlan(w http.ResponseWriter, r *http.Request) {
	body := namedBody{}
	if !decodeBody(w, r, &body) {
		return
	}
	name := body.objectName()
	if name == "" {
		writeBadRequest(w, "recovery plan name is required")
		return
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	obj := s.upsertNamedLocked(r.Header.Get("NTNX-Request-Id"), "recovery-plan", name, s.store.recoveryPlans)
	writeJSON(w, http.StatusAccepted, "", v3RecoveryPlan(obj.ExtID, obj.Name))
}

func (s *Simulator) handleV3GetRecoveryPlan(w http.ResponseWriter, r *http.Request) {
	obj := s.lookupNamed(s.store.recoveryPlans, r.PathValue("uuid"))
	if obj == nil {
		writeNotFound(w, "recovery plan", r.PathValue("uuid"))
		return
	}
	writeJSON(w, http.StatusOK, "", v3RecoveryPlan(obj.ExtID, obj.Name))
}

func (s *Simulator) handleV3DeleteRecoveryPlan(w http.ResponseWriter, r *http.Request) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	id := r.PathValue("uuid")
	if _, ok := s.store.recoveryPlans[id]; !ok {
		writeNotFound(w, "recovery plan", id)
		return
	}
	delete(s.store.recoveryPlans, id)
	taskID := uuid.NewString()
	writeJSON(w, http.StatusAccepted, "", map[string]any{
		"status": map[string]any{
			"state":             "COMPLETE",
			"execution_context": map[string]any{"task_uuid": taskID},
		},
	})
}

func v3RecoveryPlan(extID, name string) map[string]any {
	return map[string]any{
		"api_version": "3.1",
		"metadata":    map[string]any{"kind": "recovery_plan", "uuid": extID},
		"spec":        map[string]any{"name": name},
		"status": map[string]any{
			"name":              name,
			"state":             "COMPLETE",
			"execution_context": map[string]any{"task_uuid": extID},
		},
	}
}

func (s *Simulator) copyNamed(objects map[string]*namedObject) []namedObject {
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	out := make([]namedObject, 0, len(objects))
	for _, obj := range objects {
		out = append(out, *obj)
	}
	return out
}

func (s *Simulator) lookupNamed(objects map[string]*namedObject, extID string) *namedObject {
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	obj := objects[extID]
	if obj == nil {
		return nil
	}
	copy := *obj
	return &copy
}

func (s *Simulator) writeNamedList(w http.ResponseWriter, objects []namedObject) {
	data := make([]map[string]string, 0, len(objects))
	for _, obj := range objects {
		data = append(data, map[string]string{"extId": obj.ExtID, "name": obj.Name})
	}
	writeJSON(w, http.StatusOK, "", map[string]any{
		"data":     data,
		"metadata": map[string]any{"totalAvailableResults": len(data)},
	})
}

func (s *Simulator) writeNamed(w http.ResponseWriter, kind string, obj *namedObject) {
	if obj == nil {
		writeNotFound(w, kind, "")
		return
	}
	writeJSON(w, http.StatusOK, "", map[string]any{"data": map[string]string{"extId": obj.ExtID, "name": obj.Name}})
}

func (s *Simulator) createNamed(w http.ResponseWriter, r *http.Request, kind string, objects map[string]*namedObject, status int) {
	body := namedBody{}
	if !decodeBody(w, r, &body) {
		return
	}
	name := body.objectName()
	if name == "" {
		writeBadRequest(w, kind+" name is required")
		return
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	obj := s.upsertNamedLocked(r.Header.Get("NTNX-Request-Id"), kind, name, objects)
	writeJSON(w, status, "", map[string]any{"data": map[string]string{"extId": obj.ExtID, "name": obj.Name}})
}

func (s *Simulator) deleteNamed(w http.ResponseWriter, objects map[string]*namedObject, extID, kind string) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if _, ok := objects[extID]; !ok {
		writeNotFound(w, kind, extID)
		return
	}
	delete(objects, extID)
	w.WriteHeader(http.StatusNoContent)
}

// upsertNamedLocked returns the object for this request id or name, creating
// it when neither has been seen. The store lock must be held.
func (s *Simulator) upsertNamedLocked(requestID, kind, name string, objects map[string]*namedObject) *namedObject {
	if requestID != "" {
		if prev, ok := s.store.posts[requestID]; ok {
			if obj := objects[prev.extID]; obj != nil {
				return obj
			}
		}
	}
	if existing := s.store.objectByName(objects, name); existing != nil {
		s.store.rememberPost(requestID, kind, existing.ExtID, existing.Name)
		return existing
	}
	obj := &namedObject{Name: name, ExtID: uuid.NewString()}
	objects[obj.ExtID] = obj
	s.store.rememberPost(requestID, kind, obj.ExtID, obj.Name)
	return obj
}
