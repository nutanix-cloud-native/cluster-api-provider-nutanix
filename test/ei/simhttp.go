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
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/test/simulator"
)

type simClient struct {
	base string
	http *http.Client
}

func newSimClient(base string) *simClient {
	return &simClient{
		base: base,
		http: &http.Client{
			Timeout: 20 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, // ntnx-sim serves a generated certificate
			}},
		},
	}
}

func (s *simClient) putFaults(plan simulator.FaultPlan) error {
	raw, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPut, s.base+"/-/faults", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("PUT /-/faults: %s: %s", resp.Status, body)
	}
	return nil
}

func (s *simClient) clearFaults() error {
	req, err := http.NewRequest(http.MethodDelete, s.base+"/-/faults", nil)
	if err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("DELETE /-/faults: %s", resp.Status)
	}
	return nil
}

func (s *simClient) calls() ([]simulator.APICall, error) {
	resp, err := s.http.Get(s.base + "/-/calls")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Calls []simulator.APICall `json:"calls"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	return body.Calls, nil
}

func (s *simClient) inventory() (simulator.Inventory, error) {
	resp, err := s.http.Get(s.base + "/-/inventory")
	if err != nil {
		return simulator.Inventory{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var body simulator.Inventory
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return simulator.Inventory{}, err
	}
	return body, nil
}

func (s *simClient) compact() (simulator.CompactResult, error) {
	req, err := http.NewRequest(http.MethodPost, s.base+"/-/admin/compact", nil)
	if err != nil {
		return simulator.CompactResult{}, err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return simulator.CompactResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var body simulator.CompactResult
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return simulator.CompactResult{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return body, fmt.Errorf("POST /-/admin/compact: %s", resp.Status)
	}
	return body, nil
}

func (s *simClient) vms() ([]simulator.VMInfo, error) {
	resp, err := s.http.Get(s.base + "/-/vms")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		VMs []simulator.VMInfo `json:"vms"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	return body.VMs, nil
}

func (s *simClient) vmsNamed(name string) (int, error) {
	all, err := s.vms()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, vm := range all {
		if vm.Name == name {
			n++
		}
	}
	return n, nil
}

func (s *simClient) seedVM(name string) error {
	raw, _ := json.Marshal(map[string]string{"name": name})
	resp, err := s.http.Post(s.base+"/-/admin/vms", "application/json", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("seed VM %s: %s: %s", name, resp.Status, body)
	}
	return nil
}

func (s *simClient) deleteVM(name string) error {
	req, err := http.NewRequest(http.MethodDelete, s.base+"/-/admin/vms?name="+url.QueryEscape(name), nil)
	if err != nil {
		return err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("delete VM %s: %s", name, resp.Status)
	}
	return nil
}
