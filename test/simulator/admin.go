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
	"encoding/json"
	"net/http"

	vmmconfig "github.com/nutanix/ntnx-api-golang-clients/vmm-go-client/v4/models/vmm/v4/ahv/config"
	"k8s.io/utils/ptr"
)

// VMInfo is one VM as reported by GET /-/vms.
type VMInfo struct {
	Name       string `json:"name"`
	ExtID      string `json:"extId"`
	PowerState string `json:"powerState,omitempty"`
}

func (s *Simulator) handlePutFaults(w http.ResponseWriter, r *http.Request) {
	var plan FaultPlan
	if err := json.NewDecoder(r.Body).Decode(&plan); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	s.SetFaultPlan(plan)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Simulator) handleDeleteFaults(w http.ResponseWriter, _ *http.Request) {
	s.ClearFaultPlan()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Simulator) handleAdminCalls(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, "", map[string]any{"calls": s.Calls()})
}

// Inventory is the resource count used by the leak checks.
type Inventory struct {
	VMs                int `json:"vms"`
	Categories         int `json:"categories"`
	ProtectionPolicies int `json:"protectionPolicies"`
	RecoveryPlans      int `json:"recoveryPlans"`
}

func (s *Simulator) handleAdminInventory(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, "", s.Inventory())
}

// Inventory counts the objects a cluster-create or vHA reconcile can leave behind.
func (s *Simulator) Inventory() Inventory {
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	return Inventory{
		VMs:                len(s.store.vms),
		Categories:         len(s.store.categories),
		ProtectionPolicies: len(s.store.protectionPolicies),
		RecoveryPlans:      len(s.store.recoveryPlans),
	}
}

func (s *Simulator) handleAdminCompact(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, "", s.Compact())
}

func (s *Simulator) handleAdminListVMs(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, "", map[string]any{"vms": s.listVMs()})
}

func (s *Simulator) handleAdminSeedVM(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "name is required")
		return
	}
	extID, err := s.seedNamedVM(body.Name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, "", map[string]string{"extId": extID, "name": body.Name})
}

func (s *Simulator) handleAdminDeleteVM(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if name == "" {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "name is required")
		return
	}
	n := s.deleteNamedVM(name)
	writeJSON(w, http.StatusOK, "", map[string]any{"deleted": n})
}

func (s *Simulator) listVMs() []VMInfo {
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	out := make([]VMInfo, 0, len(s.store.vms))
	for _, rec := range s.store.vms {
		info := VMInfo{ExtID: ptr.Deref(rec.vm.ExtId, ""), Name: ptr.Deref(rec.vm.Name, "")}
		if rec.vm.PowerState != nil {
			info.PowerState = rec.vm.PowerState.GetName()
		}
		out = append(out, info)
	}
	return out
}

func (s *Simulator) seedNamedVM(name string) (string, error) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	for _, rec := range s.store.vms {
		if rec.vm.Name != nil && *rec.vm.Name == name && rec.vm.ExtId != nil {
			return *rec.vm.ExtId, nil
		}
	}
	if len(s.store.clusters) == 0 || len(s.store.subnets) == 0 || len(s.store.images) == 0 {
		return "", errSeedIncomplete
	}
	vm := vmmconfig.NewVm()
	vm.Name = ptr.To(name)
	vm.MemorySizeBytes = ptr.To(int64(4 * 1024 * 1024 * 1024))
	vm.NumCoresPerSocket = ptr.To(2)
	vm.NumSockets = ptr.To(1)
	vm.Cluster = vmmconfig.NewClusterReference()
	vm.Cluster.ExtId = s.store.clusters[0].entity.ExtId
	nic := vmmconfig.NewNic()
	nic.NetworkInfo = vmmconfig.NewNicNetworkInfo()
	nic.NetworkInfo.Subnet = vmmconfig.NewSubnetReference()
	nic.NetworkInfo.Subnet.ExtId = s.store.subnets[0].entity.ExtId
	vm.Nics = []vmmconfig.Nic{*nic}
	s.initialiseVM(vm)
	rec := &vmRecord{vm: vm, version: 1, ips: map[string]allocatedIP{}}
	rec.doc.store(vm)
	s.store.vms[*vm.ExtId] = rec
	return *vm.ExtId, nil
}

func (s *Simulator) deleteNamedVM(name string) int {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	n := 0
	for id, rec := range s.store.vms {
		if rec.vm.Name != nil && *rec.vm.Name == name {
			s.releaseAddresses(rec)
			delete(s.store.vms, id)
			n++
		}
	}
	return n
}

var errSeedIncomplete = errString("simulator seed has no cluster, subnet or image")

type errString string

func (e errString) Error() string { return string(e) }
