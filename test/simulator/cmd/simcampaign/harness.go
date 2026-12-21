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
	"os"
	"path/filepath"
	"time"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/test/simulator"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/test/simulator/simharness"
)

const (
	simUser = "admin"
	simPass = "sim-secret"
)

type harness struct {
	workdir    string
	repoRoot   string
	binDir     string
	assets     string
	concurrent int

	simAddr     string // host:port for ntnx-sim
	simPort     int
	capxHealth  string
	capiHealth  string
	capxWebhook int
	capiWebhook int
	capxMetrics int
	capiMetrics int

	kubeconfig string
	certDir    string
	restCfg    *rest.Config
	env        *envtest.Environment

	simProc  *simharness.Proc
	capiProc *simharness.Proc
	capxProc *simharness.Proc
}

func (h *harness) allocatePorts() error {
	ports := make([]int, 7)
	for i := range ports {
		p, err := simharness.FreePort()
		if err != nil {
			return err
		}
		ports[i] = p
	}
	h.simPort = ports[0]
	h.simAddr = fmt.Sprintf("127.0.0.1:%d", h.simPort)
	h.capxHealth = fmt.Sprintf("127.0.0.1:%d", ports[1])
	h.capiHealth = fmt.Sprintf("127.0.0.1:%d", ports[2])
	h.capxWebhook = ports[3]
	h.capiWebhook = ports[4]
	h.capxMetrics = ports[5]
	h.capiMetrics = ports[6]
	return nil
}

func (h *harness) startEnvtest() error {
	cfg, env, err := simharness.StartEnvtest(h.repoRoot, h.assets)
	if err != nil {
		return err
	}
	h.restCfg = cfg
	h.env = env
	fmt.Println("kube-apiserver:", cfg.Host)
	return nil
}

func (h *harness) stopEnvtest() {
	if h.env != nil {
		_ = h.env.Stop()
	}
}

func (h *harness) prepareDirs() error {
	h.certDir = filepath.Join(h.workdir, "webhook-certs")
	if err := os.MkdirAll(h.certDir, 0o755); err != nil {
		return err
	}
	certPEM, keyPEM, err := simulator.GenerateSelfSignedCert([]string{"localhost", "127.0.0.1"})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(h.certDir, "tls.crt"), certPEM, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(h.certDir, "tls.key"), keyPEM, 0o600); err != nil {
		return err
	}
	h.kubeconfig = filepath.Join(h.workdir, "kubeconfig")
	return simharness.WriteKubeconfig(h.restCfg, h.kubeconfig)
}

func (h *harness) startAll(ctx context.Context) error {
	if err := h.allocatePorts(); err != nil {
		return err
	}
	if err := h.startSim(); err != nil {
		return err
	}
	caPath := filepath.Join(h.workdir, "sim-ca.pem")
	if err := waitFile(ctx, caPath); err != nil {
		return err
	}
	if err := simharness.WaitHTTP(ctx, "https://"+h.simAddr+"/-/healthz", caPath); err != nil {
		return err
	}
	if err := h.startCAPI(); err != nil {
		return err
	}
	if err := h.startCAPX(); err != nil {
		return err
	}
	if err := simharness.WaitHTTP(ctx, "http://"+h.capiHealth+"/healthz"); err != nil {
		return fmt.Errorf("capi-manager: %w", err)
	}
	if err := simharness.WaitHTTP(ctx, "http://"+h.capxHealth+"/healthz"); err != nil {
		return fmt.Errorf("capx-manager: %w", err)
	}
	fmt.Println("all processes healthy")
	return nil
}

func (h *harness) startSim() error {
	bin, err := filepath.Abs(h.binDir)
	if err != nil {
		return err
	}
	p, err := simharness.StartProc("ntnx-sim", h.workdir, nil, filepath.Join(bin, "ntnx-sim"),
		"--listen", h.simAddr, "--username", simUser, "--password", simPass,
		"--tls-cert-out", filepath.Join(h.workdir, "sim-ca.pem"),
		"--vm-create-duration", "0s", "--vm-power-on-duration", "0s",
		"--vm-delete-duration", "0s", "--log-level", "info")
	if err != nil {
		return err
	}
	h.simProc = p
	return nil
}

func (h *harness) startCAPI() error {
	bin, err := filepath.Abs(h.binDir)
	if err != nil {
		return err
	}
	p, err := simharness.StartProc("capi-manager", h.workdir,
		[]string{"KUBECONFIG=" + h.kubeconfig},
		filepath.Join(bin, "capi-manager"),
		"--leader-elect=false",
		fmt.Sprintf("--webhook-port=%d", h.capiWebhook),
		"--webhook-cert-dir="+h.certDir,
		"--health-addr="+h.capiHealth,
		fmt.Sprintf("--diagnostics-address=127.0.0.1:%d", h.capiMetrics),
		"--insecure-diagnostics", "-v=2")
	if err != nil {
		return err
	}
	h.capiProc = p
	return nil
}

func (h *harness) startCAPX() error {
	bin, err := filepath.Abs(h.binDir)
	if err != nil {
		return err
	}
	p, err := simharness.StartProc("capx-manager", h.workdir,
		[]string{"KUBECONFIG=" + h.kubeconfig},
		filepath.Join(bin, "manager"),
		"--leader-elect=false",
		fmt.Sprintf("--webhook-port=%d", h.capxWebhook),
		"--webhook-cert-dir="+h.certDir,
		"--health-addr="+h.capxHealth,
		fmt.Sprintf("--diagnostics-address=127.0.0.1:%d", h.capxMetrics),
		"--insecure-diagnostics",
		fmt.Sprintf("--max-concurrent-reconciles=%d", h.concurrent))
	if err != nil {
		return err
	}
	h.capxProc = p
	return nil
}

func (h *harness) restartCAPX(ctx context.Context) error {
	if h.capxProc != nil {
		h.capxProc.Stop()
		h.capxProc = nil
	}
	if err := h.startCAPX(); err != nil {
		return err
	}
	return simharness.WaitHTTP(ctx, "http://"+h.capxHealth+"/healthz")
}

func (h *harness) stopAll() {
	if h.capxProc != nil {
		h.capxProc.Stop()
		h.capxProc = nil
	}
	if h.capiProc != nil {
		h.capiProc.Stop()
		h.capiProc = nil
	}
	if h.simProc != nil {
		h.simProc.Stop()
		h.simProc = nil
	}
}

func waitFile(ctx context.Context, path string) error {
	for {
		if st, err := os.Stat(path); err == nil && st.Size() > 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for %s", path)
		case <-time.After(50 * time.Millisecond):
		}
	}
}
