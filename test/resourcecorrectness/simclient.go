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
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// SimClient talks to ntnx-sim operational endpoints (/-/vms, /-/stats, /-/faults).
type SimClient struct {
	BaseURL    string
	HTTPClient *http.Client
}

// NewSimClient returns a client that skips TLS verify (ntnx-sim self-signed cert).
func NewSimClient(baseURL string) *SimClient {
	return &SimClient{
		BaseURL: baseURL,
		HTTPClient: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test-only sim
			},
		},
	}
}

// ListVMs returns every VM currently held by the simulator.
func (c *SimClient) ListVMs() ([]VMInfo, error) {
	resp, err := c.HTTPClient.Get(c.BaseURL + "/-/vms")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GET /-/vms: status %d: %s", resp.StatusCode, body)
	}
	var payload struct {
		VMs []VMInfo `json:"vms"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.VMs, nil
}

// StatsJSON fetches /-/stats raw JSON for evidence dumps.
func (c *SimClient) StatsJSON() ([]byte, error) {
	resp, err := c.HTTPClient.Get(c.BaseURL + "/-/stats")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return io.ReadAll(resp.Body)
}

// FaultConfig is the mutable fault injection document for PUT /-/faults.
type FaultConfig struct {
	TaskFailureEvery     int    `json:"taskFailureEvery,omitempty"`
	TaskFailureCode      string `json:"taskFailureCode,omitempty"`
	TaskFailureMessage   string `json:"taskFailureMessage,omitempty"`
	LeftoverOnCreateFail bool   `json:"leftoverOnCreateFail,omitempty"`
	FailNextCreates      int    `json:"failNextCreates,omitempty"`
	FailNextDeletes      int    `json:"failNextDeletes,omitempty"`
	FailNextPowerOns     int    `json:"failNextPowerOns,omitempty"`
}

// GetFaults reads the current fault configuration.
func (c *SimClient) GetFaults() (FaultConfig, error) {
	var cfg FaultConfig
	resp, err := c.HTTPClient.Get(c.BaseURL + "/-/faults")
	if err != nil {
		return cfg, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return cfg, fmt.Errorf("GET /-/faults: status %d: %s", resp.StatusCode, body)
	}
	err = json.NewDecoder(resp.Body).Decode(&cfg)
	return cfg, err
}

// PutFaults replaces the mutable fault configuration.
func (c *SimClient) PutFaults(cfg FaultConfig) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPut, c.BaseURL+"/-/faults", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("PUT /-/faults: status %d: %s", resp.StatusCode, body)
	}
	return nil
}

// ClearFaults disables all one-shot and periodic task faults.
func (c *SimClient) ClearFaults() error {
	return c.PutFaults(FaultConfig{})
}

// TimingConfig is the mutable task-duration document for PUT /-/timing.
type TimingConfig struct {
	VMCreate  string `json:"vmCreate,omitempty"`
	VMPowerOn string `json:"vmPowerOn,omitempty"`
	VMDelete  string `json:"vmDelete,omitempty"`
	VMUpdate  string `json:"vmUpdate,omitempty"`
}

// PutTiming updates simulator task durations.
func (c *SimClient) PutTiming(cfg TimingConfig) error {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPut, c.BaseURL+"/-/timing", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("PUT /-/timing: status %d: %s", resp.StatusCode, body)
	}
	return nil
}

// ResetTiming sets all task durations to zero (immediate completion).
func (c *SimClient) ResetTiming() error {
	return c.PutTiming(TimingConfig{
		VMCreate: "0s", VMPowerOn: "0s", VMDelete: "0s", VMUpdate: "0s",
	})
}
