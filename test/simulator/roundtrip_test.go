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
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestNegativeRoundTrip is the leak and duplicate bar. Every round injects
// each transient status once (the next call must succeed and leave one
// object) and each terminal status for good (nothing is stored), across VM
// create, categories, protection policies, and both recovery-plan APIs, plus
// the read APIs cluster create uses. One round runs by default. 10000 is the
// qualification run: make test-ei-rounds.
func TestNegativeRoundTrip(t *testing.T) {
	rounds := 1
	if raw := os.Getenv("EI_ROUNDS"); raw != "" {
		n, err := strconv.Atoi(raw)
		require.NoError(t, err)
		require.Positive(t, n)
		rounds = n
	}

	cfg := DefaultConfig()
	cfg.Auth = Auth{Username: testUser, Password: testPass}
	sim, err := New(cfg)
	require.NoError(t, err)
	server := httptest.NewServer(sim.Handler())
	t.Cleanup(server.Close)
	client := &prismHTTP{base: server.URL, http: server.Client()}

	sim.store.mu.RLock()
	clusterID := *sim.store.clusters[0].entity.ExtId
	subnetID := *sim.store.subnets[0].entity.ExtId
	sim.store.mu.RUnlock()
	start := sim.Inventory()

	transient := []int{408, 429, 500, 502, 503, 504}
	terminal := []int{400, 401, 403, 404, 405, 409, 412, 415, 422, 428}
	reads := []string{
		"/api/vmm/v4.2/content/images",
		"/api/networking/v4.2/config/subnets",
		"/api/clustermgmt/v4.2/config/clusters",
		"/api/clustermgmt/v4.2/config/storage-containers",
		"/api/prism/v4.2/config/tasks",
		"/api/prism/v4.2/config/domain-managers",
	}

	for round := 0; round < rounds; round++ {
		if round > 0 && round%1000 == 0 {
			t.Logf("round %d/%d", round, rounds)
		}
		for _, status := range transient {
			client.transientCreate(t, sim, round, status, "vm", http.MethodPost, "/api/vmm/v4.2/ahv/config/vms",
				vmBody(fmt.Sprintf("vm-%d-%d", round, status), clusterID, subnetID),
				func(name string) int { return sim.countVMs(name) },
				func(name string) { sim.deleteNamedVM(name) })
			key, value := fmt.Sprintf("k-%d-%d", round, status), "v"
			client.transientCreate(t, sim, round, status, "category", http.MethodPost, "/api/prism/v4.2/config/categories",
				map[string]string{"key": key, "value": value},
				func(string) int { return sim.countCategories(key, value) },
				func(string) { sim.deleteCategory(key, value) })
			client.transientNamed(t, sim, round, status, "protection-policy",
				"/api/datapolicies/v4.2/config/protection-policies", sim.store.protectionPolicies)
			client.transientNamed(t, sim, round, status, "recovery-plan",
				"/api/datapolicies/v4.2/config/recovery-plans", sim.store.recoveryPlans)
			client.transientNamed(t, sim, round, status, "recovery-plan-v3",
				"/api/nutanix/v3/recovery_plans", sim.store.recoveryPlans)
			for _, path := range reads {
				client.transientRead(t, sim, round, status, path)
			}
		}
		for _, status := range terminal {
			client.terminalCreate(t, sim, round, status, "vm", http.MethodPost, "/api/vmm/v4.2/ahv/config/vms",
				vmBody(fmt.Sprintf("vm-term-%d-%d", round, status), clusterID, subnetID),
				func(name string) int { return sim.countVMs(name) })
			key, value := fmt.Sprintf("kt-%d-%d", round, status), "v"
			client.terminalCreate(t, sim, round, status, "category", http.MethodPost, "/api/prism/v4.2/config/categories",
				map[string]string{"key": key, "value": value},
				func(string) int { return sim.countCategories(key, value) })
			client.terminalNamed(t, sim, round, status, "protection-policy",
				"/api/datapolicies/v4.2/config/protection-policies", sim.store.protectionPolicies)
			client.terminalNamed(t, sim, round, status, "recovery-plan",
				"/api/datapolicies/v4.2/config/recovery-plans", sim.store.recoveryPlans)
			client.terminalNamed(t, sim, round, status, "recovery-plan-v3",
				"/api/nutanix/v3/recovery_plans", sim.store.recoveryPlans)
			for _, path := range reads {
				client.terminalRead(t, sim, status, path)
			}
		}
		got := sim.Inventory()
		if got != start {
			t.Fatalf("round %d leaked resources: start %+v now %+v", round, start, got)
		}
	}
}

type prismHTTP struct {
	base string
	http *http.Client
}

func (c *prismHTTP) do(method, path, requestID string, body any) (int, []byte) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, []byte(err.Error())
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.base+path, reader)
	if err != nil {
		return 0, []byte(err.Error())
	}
	req.SetBasicAuth(testUser, testPass)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if requestID != "" {
		req.Header.Set("NTNX-Request-Id", requestID)
	}
	if method == http.MethodDelete {
		req.Header.Set("If-Match", "*")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return resp.StatusCode, raw
}

func (c *prismHTTP) transientCreate(t *testing.T, sim *Simulator, round, status int, kind, method, path string, body any, count func(string) int, remove func(string)) {
	t.Helper()
	name := fmt.Sprintf("%s-%d-%d", kind, round, status)
	sim.arm(method, path, status, 1)
	requestID := uuid.NewString()
	got, raw := c.do(method, path, requestID, body)
	if got != status {
		t.Fatalf("round %d %s first call HTTP %d, want %d: %s", round, kind, got, status, raw)
	}
	got, raw = c.do(method, path, requestID, body)
	if got < 200 || got >= 300 {
		t.Fatalf("round %d %s retry HTTP %d, want success: %s", round, kind, got, raw)
	}
	got, raw = c.do(method, path, requestID, body)
	if got < 200 || got >= 300 {
		t.Fatalf("round %d %s second retry HTTP %d, want the original object: %s", round, kind, got, raw)
	}
	sim.ClearFaultPlan()
	waitCount(t, 1, func() int { return count(name) })
	if count(name) != 1 {
		t.Fatalf("round %d %s created %d objects, want 1", round, kind, count(name))
	}
	remove(name)
	waitCount(t, 0, func() int { return count(name) })
}

func (c *prismHTTP) transientNamed(t *testing.T, sim *Simulator, round, status int, kind, path string, objects map[string]*namedObject) {
	t.Helper()
	name := fmt.Sprintf("%s-%d-%d", kind, round, status)
	c.transientCreate(t, sim, round, status, kind, http.MethodPost, path, map[string]string{"name": name},
		func(string) int { return sim.countObjects(objects, name) },
		func(string) {
			if id := sim.objectExtID(objects, name); id != "" {
				code, raw := c.do(http.MethodDelete, path+"/"+id, "", nil)
				if code != http.StatusNoContent && code != http.StatusAccepted && code != http.StatusOK {
					t.Fatalf("round %d delete %s: HTTP %d %s", round, kind, code, raw)
				}
			}
		})
}

func (c *prismHTTP) terminalCreate(t *testing.T, sim *Simulator, round, status int, kind, method, path string, body any, count func(string) int) {
	t.Helper()
	name := fmt.Sprintf("%s-term-%d-%d", kind, round, status)
	sim.arm(method, path, status, 0)
	defer sim.ClearFaultPlan()
	got, raw := c.do(method, path, uuid.NewString(), body)
	if got != status {
		t.Fatalf("round %d %s terminal HTTP %d, want %d: %s", round, kind, got, status, raw)
	}
	if n := count(name); n != 0 {
		t.Fatalf("round %d %s terminal HTTP %d stored %d objects", round, kind, status, n)
	}
}

func (c *prismHTTP) terminalNamed(t *testing.T, sim *Simulator, round, status int, kind, path string, objects map[string]*namedObject) {
	t.Helper()
	name := fmt.Sprintf("%s-term-%d-%d", kind, round, status)
	c.terminalCreate(t, sim, round, status, kind, http.MethodPost, path, map[string]string{"name": name},
		func(string) int { return sim.countObjects(objects, name) })
}

func (c *prismHTTP) transientRead(t *testing.T, sim *Simulator, round, status int, path string) {
	t.Helper()
	sim.arm(http.MethodGet, path, status, 1)
	defer sim.ClearFaultPlan()
	got, raw := c.do(http.MethodGet, path, "", nil)
	if got != status {
		t.Fatalf("round %d read %s first call HTTP %d, want %d: %s", round, path, got, status, raw)
	}
	got, raw = c.do(http.MethodGet, path, "", nil)
	if got != http.StatusOK {
		t.Fatalf("round %d read %s retry HTTP %d, want 200: %s", round, path, got, raw)
	}
}

func (c *prismHTTP) terminalRead(t *testing.T, sim *Simulator, status int, path string) {
	t.Helper()
	sim.arm(http.MethodGet, path, status, 0)
	defer sim.ClearFaultPlan()
	got, raw := c.do(http.MethodGet, path, "", nil)
	if got != status {
		t.Fatalf("read %s terminal HTTP %d, want %d: %s", path, got, status, raw)
	}
}

func (s *Simulator) arm(method, path string, status, times int) {
	s.SetFaultPlan(FaultPlan{Rules: []HTTPFault{{
		Method: method, PathContains: path, Status: status,
		ErrorGroup: "INJECTED", Message: "injected", Times: times,
	}}})
}

func vmBody(name, clusterID, subnetID string) map[string]any {
	return map[string]any{
		"name":    name,
		"cluster": map[string]any{"extId": clusterID},
		"nics": []any{map[string]any{
			"networkInfo": map[string]any{"subnet": map[string]any{"extId": subnetID}},
		}},
	}
}

func (s *Simulator) countVMs(name string) int {
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	n := 0
	for _, rec := range s.store.vms {
		if rec.vm.Name != nil && *rec.vm.Name == name {
			n++
		}
	}
	return n
}

func (s *Simulator) countCategories(key, value string) int {
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	if s.store.findCategory(key, value) == nil {
		return 0
	}
	return 1
}

func (s *Simulator) deleteCategory(key, value string) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if rec := s.store.findCategory(key, value); rec != nil && rec.category.ExtId != nil {
		delete(s.store.categories, *rec.category.ExtId)
	}
}

func (s *Simulator) countObjects(objects map[string]*namedObject, name string) int {
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	n := 0
	for _, obj := range objects {
		if obj.Name == name {
			n++
		}
	}
	return n
}

func (s *Simulator) objectExtID(objects map[string]*namedObject, name string) string {
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	if obj := s.store.objectByName(objects, name); obj != nil {
		return obj.ExtID
	}
	return ""
}

func waitCount(t *testing.T, want int, got func() int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if got() == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("count stayed at %d, want %d", got(), want)
		}
		time.Sleep(time.Millisecond)
	}
}
