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
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	infrav1 "github.com/nutanix-cloud-native/cluster-api-provider-nutanix/api/v1beta1"
	"github.com/nutanix-cloud-native/cluster-api-provider-nutanix/test/simulator"
)

const (
	simAddr = "127.0.0.1:9440"
	simUser = "admin"
	simPass = "sim-secret"
)

type harness struct {
	workdir    string
	repoRoot   string
	binDir     string
	assets     string
	concurrent int
	kubeconfig string
	certDir    string
	restCfg    *rest.Config
	env        *envtest.Environment

	simCmd  *exec.Cmd
	capiCmd *exec.Cmd
	capxCmd *exec.Cmd
}

func (h *harness) startEnvtest() error {
	capiCRDs, err := capiCRDDir(h.repoRoot)
	if err != nil {
		return err
	}
	h.env = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join(h.repoRoot, "config/crd/bases"), capiCRDs},
		BinaryAssetsDirectory: h.assets,
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := h.env.Start()
	if err != nil {
		return fmt.Errorf("starting envtest: %w", err)
	}
	if err := labelCAPXCRDs(cfg); err != nil {
		_ = h.env.Stop()
		return err
	}
	h.restCfg = cfg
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
	return writeKubeconfig(h.restCfg, h.kubeconfig)
}

func (h *harness) startAll(ctx context.Context) error {
	if err := h.startSim(); err != nil {
		return err
	}
	if err := waitHTTP(ctx, "https://"+simAddr+"/-/healthz"); err != nil {
		return err
	}
	if err := h.startCAPI(); err != nil {
		return err
	}
	if err := h.startCAPX(); err != nil {
		return err
	}
	if err := waitHTTP(ctx, "http://127.0.0.1:29441/healthz"); err != nil {
		return fmt.Errorf("capi-manager: %w", err)
	}
	if err := waitHTTP(ctx, "http://127.0.0.1:19441/healthz"); err != nil {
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
	cmd := exec.Command(filepath.Join(bin, "ntnx-sim"),
		"--listen", simAddr, "--username", simUser, "--password", simPass,
		"--tls-cert-out", filepath.Join(h.workdir, "sim-ca.pem"),
		"--vm-create-duration", "0s", "--vm-power-on-duration", "0s",
		"--vm-delete-duration", "0s", "--log-level", "info")
	logf, err := os.Create(filepath.Join(h.workdir, "ntnx-sim.log"))
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.Dir = h.workdir
	if err := cmd.Start(); err != nil {
		return err
	}
	h.simCmd = cmd
	fmt.Printf("started ntnx-sim (pid %d)\n", cmd.Process.Pid)
	return nil
}

func (h *harness) startCAPI() error {
	bin, err := filepath.Abs(h.binDir)
	if err != nil {
		return err
	}
	cmd := exec.Command(filepath.Join(bin, "capi-manager"),
		"--leader-elect=false", "--webhook-port=29443", "--webhook-cert-dir="+h.certDir,
		"--health-addr=127.0.0.1:29441", "--diagnostics-address=127.0.0.1:28443",
		"--insecure-diagnostics", "-v=2")
	cmd.Env = append(os.Environ(), "KUBECONFIG="+h.kubeconfig)
	logf, err := os.Create(filepath.Join(h.workdir, "capi-manager.log"))
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		return err
	}
	h.capiCmd = cmd
	fmt.Printf("started capi-manager (pid %d)\n", cmd.Process.Pid)
	return nil
}

func (h *harness) startCAPX() error {
	bin, err := filepath.Abs(h.binDir)
	if err != nil {
		return err
	}
	cmd := exec.Command(filepath.Join(bin, "manager"),
		"--leader-elect=false", "--webhook-port=19443", "--webhook-cert-dir="+h.certDir,
		"--health-addr=127.0.0.1:19441", "--diagnostics-address=127.0.0.1:18443",
		"--insecure-diagnostics",
		fmt.Sprintf("--max-concurrent-reconciles=%d", h.concurrent))
	cmd.Env = append(os.Environ(), "KUBECONFIG="+h.kubeconfig)
	logf, err := os.OpenFile(filepath.Join(h.workdir, "capx-manager.log"),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		return err
	}
	h.capxCmd = cmd
	fmt.Printf("started capx-manager (pid %d)\n", cmd.Process.Pid)
	return nil
}

func (h *harness) restartCAPX(ctx context.Context) error {
	if h.capxCmd != nil && h.capxCmd.Process != nil {
		_ = h.capxCmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = h.capxCmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			_ = h.capxCmd.Process.Kill()
			<-done
		}
	}
	if err := h.startCAPX(); err != nil {
		return err
	}
	return waitHTTP(ctx, "http://127.0.0.1:19441/healthz")
}

func (h *harness) stopAll() {
	for _, cmd := range []*exec.Cmd{h.capxCmd, h.capiCmd, h.simCmd} {
		if cmd == nil || cmd.Process == nil {
			continue
		}
		_ = cmd.Process.Signal(os.Interrupt)
	}
	for _, cmd := range []*exec.Cmd{h.capxCmd, h.capiCmd, h.simCmd} {
		if cmd == nil {
			continue
		}
		done := make(chan struct{})
		go func(c *exec.Cmd) { _ = c.Wait(); close(done) }(cmd)
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
		}
	}
}

func waitHTTP(ctx context.Context, url string) error {
	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test-only
		},
	}
	for {
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s never became healthy: %v", url, err)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func capiCRDDir(repoRoot string) (string, error) {
	cmd := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/cluster-api")
	cmd.Dir = repoRoot
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("locating sigs.k8s.io/cluster-api module: %w", err)
	}
	dir := string(bytes.TrimSpace(out))
	// CAPI v1.14+ ships core CRDs under core/config/crd/bases; older trees
	// used config/crd/bases at the module root.
	candidates := []string{
		filepath.Join(dir, "core", "config", "crd", "bases"),
		filepath.Join(dir, "config", "crd", "bases"),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && st.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("CAPI CRD bases not found under %s", dir)
}

func labelCAPXCRDs(cfg *rest.Config) error {
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		return err
	}
	ctx := context.Background()
	crds := &apiextensionsv1.CustomResourceDefinitionList{}
	if err := c.List(ctx, crds); err != nil {
		return err
	}
	for i := range crds.Items {
		crd := &crds.Items[i]
		if crd.Spec.Group != infrav1.GroupVersion.Group {
			continue
		}
		if crd.Labels == nil {
			crd.Labels = map[string]string{}
		}
		crd.Labels["cluster.x-k8s.io/v1beta1"] = "v1beta1"
		if err := c.Update(ctx, crd); err != nil {
			return fmt.Errorf("labelling CRD %s: %w", crd.Name, err)
		}
	}
	return nil
}

func writeKubeconfig(cfg *rest.Config, path string) error {
	kc := clientcmdapi.NewConfig()
	kc.Clusters["envtest"] = &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	kc.AuthInfos["envtest"] = &clientcmdapi.AuthInfo{
		ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData, Token: cfg.BearerToken,
	}
	kc.Contexts["envtest"] = &clientcmdapi.Context{Cluster: "envtest", AuthInfo: "envtest"}
	kc.CurrentContext = "envtest"
	return clientcmd.WriteToFile(*kc, path)
}
